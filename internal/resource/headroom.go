package resource

import (
	"fmt"
	"math"
	"time"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

const diskProbeLifetime = 100 * time.Millisecond

// probe serializes queries that can replenish shared credit. First handler
// writes may query independently. Manager.mu protects both windows and their
// generations and is released while a filesystem query runs.
type diskAdmission struct {
	probe        chan struct{}
	generation   uint64
	sequence     uint64
	spool, cache diskWindow
}

type diskWindow struct {
	credit   int64
	sequence uint64
	until    time.Time
}

func (d *diskAdmission) invalidate() {
	d.spool.credit, d.cache.credit = 0, 0
	d.generation++
}

func (l *Lease) needsDisk() bool {
	return l.kind != StageS3Inline && l.manager.cfg.MinFreeBytes > 0
}

func (l *Lease) cacheStage() bool {
	return l.manager.cfg.CacheStagingDir != "" && (l.kind == httpcache.StageCacheBody || l.kind == httpcache.StageCacheHeader)
}

// The two staging paths may be separate mounts. Check the requested path,
// but charge each grant against both observations. Alternating writes can
// reuse their respective measurements without adding their allowances.
func (l *Lease) window() *diskWindow {
	if l.cacheStage() {
		return &l.manager.disk.cache
	}
	return &l.manager.disk.spool
}

func (d *diskAdmission) spend(n int64) {
	d.cache.credit = max(0, d.cache.credit-n)
	d.spool.credit = max(0, d.spool.credit-n)
}

// A new file must inspect its own destination before it can spend credit.
func (l *Lease) useCredit(n int64) bool {
	d := &l.manager.disk
	w := l.window()
	if l.manager.waitingForBody != 0 || w.credit < n || w.sequence < l.firstProbe || !time.Now().Before(w.until) {
		return false
	}
	d.spend(n)
	return true
}

// A new handler spool must measure its destination on its first write. If a
// query is already running, it can take its own measurement for this write.
// The regular probe is the only one allowed to replenish shared credit.
func (l *Lease) claimProbe(firstHandlerWrite bool) (bool, error) {
	gate := l.manager.disk.probe
	if firstHandlerWrite {
		select {
		case gate <- struct{}{}:
			return true, nil
		default:
			return false, nil
		}
	}
	select {
	case gate <- struct{}{}:
		return true, nil
	case <-l.ctx.Done():
		return false, l.ctx.Err()
	}
}

// diskHeld returns outstanding reservations for disk-backed stages with m.mu held.
func (m *Manager) diskHeld() int64 { return m.used - m.kinds[StageS3Inline] }

func (l *Lease) reserveOnDisk(n int64, firstHandlerWrite bool) error {
	m := l.manager
	ownsProbe, err := l.claimProbe(firstHandlerWrite)
	if err != nil {
		return err
	}
	if ownsProbe {
		defer func() { <-m.disk.probe }()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for {
		if err := l.check(n); err != nil {
			return err
		}
		if l.useCredit(n) {
			l.charge(n)
			return nil
		}
		d := &m.disk
		batch := m.cfg.DiskProbeBatchBytes
		if ownsProbe {
			d.sequence++
			// Leave room for this reservation when other writers use existing credit.
			room := max(0, batch-n)
			d.cache.credit = min(d.cache.credit, room)
			d.spool.credit = min(d.spool.credit, room)
		}
		generation, held, diskHeld := d.generation, m.used, m.diskHeld()
		start := time.Now()
		m.mu.Unlock()
		free, err := l.available()
		m.mu.Lock()
		if err != nil {
			d.invalidate()
			return fmt.Errorf("%w: inspect staging disk: %w", ErrAdmission, err)
		}
		if err := l.check(n); err != nil {
			d.invalidate()
			return err
		}
		room := free - m.cfg.MinFreeBytes
		if free < m.cfg.MinFreeBytes || m.used > room || n > room-m.used {
			d.invalidate()
			return fmt.Errorf("%w: staging disk headroom", ErrAdmission)
		}
		if generation != d.generation {
			// A publication, refund or more recent failure invalidated this sample.
			continue
		}
		// In batched mode every disk release or close invalidates a measurement.
		// Within one generation diskHeld can only grow. Keep all original holds,
		// plus disk grants made during the query even when inline memory was freed.
		during := max(0, m.diskHeld()-diskHeld)
		if held > room || during > room-held || n > room-held-during {
			d.invalidate()
			return fmt.Errorf("%w: staging disk headroom", ErrAdmission)
		}
		room = min(room-m.used, room-held-during)
		if ownsProbe && m.waitingForBody == 0 && n <= batch && room >= 2*batch {
			w := l.window()
			w.credit = max(0, batch-during)
			w.sequence = d.sequence
			w.until = start.Add(diskProbeLifetime)
		} else if room < 2*batch {
			// A newer low reading also invalidates concurrent independent samples.
			d.invalidate()
		} else if ownsProbe {
			d.cache.credit, d.spool.credit = 0, 0
		}
		d.spend(n)
		l.charge(n)
		return nil
	}
}

func (l *Lease) available() (int64, error) {
	m := l.manager
	if l.cacheStage() {
		return m.available(m.cfg.CacheStagingDir)
	}
	free := int64(math.MaxInt64)
	for _, dir := range m.cfg.DiskDirs {
		available, err := m.available(dir)
		if err != nil {
			return 0, err
		}
		free = min(free, available)
	}
	return free, nil
}
