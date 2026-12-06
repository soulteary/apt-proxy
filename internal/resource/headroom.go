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
	sampling     bool
	remaining    int64 // maximum additional grants during the regular probe
	spool, cache diskWindow
}

type diskWindow struct {
	directory string
	credit    int64
	sequence  uint64
	until     time.Time
}

func (d *diskAdmission) invalidate() {
	d.spool.credit, d.cache.credit = 0, 0
	d.generation++
}

func (l *Lease) needsDisk() bool {
	return l.kind != StageS3Inline && l.kind != httpcache.StageHandlerBuffer && l.manager.cfg.MinFreeBytes > 0
}

// An empty directory selects the configured set of download spool paths.
func (l *Lease) diskDirectory() string {
	if l.directory != "" {
		return l.directory
	}
	if l.kind == httpcache.StageCacheBody || l.kind == httpcache.StageCacheHeader {
		return l.manager.cfg.CacheStagingDir
	}
	return ""
}

// The two staging paths may be separate mounts. Check the requested path,
// but charge each grant against both observations. Alternating writes can
// reuse their respective measurements without adding their allowances.
func (l *Lease) window() *diskWindow {
	if l.diskDirectory() != "" {
		return &l.manager.disk.cache
	}
	return &l.manager.disk.spool
}

func (d *diskAdmission) spend(n int64) {
	if d.sampling {
		d.remaining -= n
	}
	d.cache.credit = max(0, d.cache.credit-n)
	d.spool.credit = max(0, d.spool.credit-n)
}

// A new file must inspect its own destination before it can spend credit.
func (l *Lease) useCredit(n int64, minSequence uint64) bool {
	d := &l.manager.disk
	w := l.window()
	if l.manager.waitingForBody != 0 || w.directory != l.diskDirectory() || w.credit < n || w.sequence < minSequence || !time.Now().Before(w.until) {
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
func (m *Manager) diskHeld() int64 { return m.headroomHeld() - m.kinds[StageS3Inline] }

// Keep the existing conservative charge for inline S3 data that may spill.
// A native capture buffer is separately charged when its file write is queued.
func (m *Manager) headroomHeld() int64 { return m.used - m.kinds[httpcache.StageHandlerBuffer] }

func (l *Lease) reserveOnDisk(n int64, minSequence uint64, firstHandlerWrite bool) error {
	for {
		ownsProbe, err := l.claimProbe(firstHandlerWrite)
		if err != nil {
			return err
		}
		retry, err := l.reserveAgainstProbe(n, minSequence, ownsProbe)
		if !retry {
			return err
		}
		// A first-write sample that overlaps more grants than one batch must
		// join the regular probe. The regular probe reserves room for this write.
		firstHandlerWrite = false
	}
}

func (l *Lease) reserveAgainstProbe(n int64, minSequence uint64, ownsProbe bool) (retry bool, err error) {
	m := l.manager
	if ownsProbe {
		defer func() { <-m.disk.probe }()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return l.reserveAgainstProbeLocked(n, minSequence, ownsProbe)
}

func (l *Lease) reserveAgainstProbeLocked(n int64, minSequence uint64, ownsProbe bool) (retry bool, err error) {
	m := l.manager
	for {
		if err := l.check(n); err != nil {
			return false, err
		}
		if l.useCredit(n, minSequence) {
			l.charge(n)
			return false, nil
		}
		d := &m.disk
		batch := m.cfg.DiskProbeBatchBytes
		if ownsProbe {
			d.sequence++
			// Leave room for this reservation when other writers use existing credit.
			d.sampling = true
			d.remaining = max(0, batch-n)
			d.cache.credit = min(d.cache.credit, d.remaining)
			d.spool.credit = min(d.spool.credit, d.remaining)
		}
		generation, held, diskHeld := d.generation, m.headroomHeld(), m.diskHeld()
		start := time.Now()
		m.mu.Unlock()
		free, err := l.available()
		m.mu.Lock()
		if ownsProbe {
			d.sampling = false
		}
		if err != nil {
			d.invalidate()
			return false, fmt.Errorf("%w: inspect staging disk: %w", ErrAdmission, err)
		}
		if err := l.check(n); err != nil {
			d.invalidate()
			return false, err
		}
		room := free - m.cfg.MinFreeBytes
		current := m.headroomHeld()
		if free < m.cfg.MinFreeBytes || current > room || n > room-current {
			d.invalidate()
			return false, fmt.Errorf("%w: staging disk headroom", ErrAdmission)
		}
		// In batched mode every disk release or close invalidates a measurement.
		// Within one generation diskHeld can only grow. Keep all original holds,
		// plus disk grants made during the query even when inline memory was freed.
		during := max(0, m.diskHeld()-diskHeld)
		room = min(room-current, max(0, room-held)-during)
		stale := generation != d.generation
		if !stale && n > room {
			d.invalidate()
			return false, fmt.Errorf("%w: staging disk headroom", ErrAdmission)
		}
		nearWatermark := room < 2*batch
		if nearWatermark {
			// Waiting for another probe can be interrupted. Discard allowances
			// when the low reading arrives, even if this sample cannot be used.
			d.invalidate()
		}
		if stale {
			if !ownsProbe {
				return true, nil
			}
			continue
		}
		// Simultaneous first-write samples share the same bound as an
		// allowance. An oversized reservation must be the only grant since
		// its measurement. Leave room for a regular probe still in flight.
		if !ownsProbe && (during > max(0, batch-n) || d.sampling && n > d.remaining) {
			return true, nil
		}
		if ownsProbe && m.waitingForBody == 0 && n <= batch && !nearWatermark {
			w := l.window()
			w.credit = max(0, batch-during)
			w.directory = l.diskDirectory()
			w.sequence = d.sequence
			w.until = start.Add(diskProbeLifetime)
		} else if ownsProbe {
			d.cache.credit, d.spool.credit = 0, 0
		}
		d.spend(n)
		l.charge(n)
		return false, nil
	}
}

func (l *Lease) available() (int64, error) {
	m := l.manager
	if dir := l.diskDirectory(); dir != "" {
		return m.available(dir)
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
