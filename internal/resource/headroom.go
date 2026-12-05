package resource

import (
	"fmt"
	"math"
	"time"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

const diskProbeLifetime = 100 * time.Millisecond

// probe serializes filesystem queries. All other fields are protected by
// Manager.mu, which remains available to releases and memory-only writers.
type diskAdmission struct {
	probe        chan struct{}
	generation   uint64
	sequence     uint64
	duringProbe  int64
	refreshing   bool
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
	if d.refreshing {
		d.duringProbe += n
	}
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

func (l *Lease) reserveOnDisk(n int64) error {
	m := l.manager
	select {
	case m.disk.probe <- struct{}{}:
		defer func() { <-m.disk.probe }()
	case <-l.ctx.Done():
		return l.ctx.Err()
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
		d.refreshing = true
		d.sequence++
		d.duringProbe = 0
		// Existing writers can use already unspent bytes during statfs.
		// Keep room for this caller within the same process-wide batch.
		batch := m.cfg.DiskProbeBatchBytes
		room := max(0, batch-n)
		d.cache.credit = min(d.cache.credit, room)
		d.spool.credit = min(d.spool.credit, room)
		w := l.window()
		generation, held := d.generation, m.used
		start := time.Now()
		m.mu.Unlock()
		free, err := l.available()
		m.mu.Lock()
		d.refreshing = false
		if err != nil {
			d.invalidate()
			return fmt.Errorf("%w: inspect staging disk: %w", ErrAdmission, err)
		}
		if err := l.check(n); err != nil {
			// This caller cannot use the sample. Drop earlier allowances too:
			// the latest measurement may already be below the watermark.
			d.invalidate()
			return err
		}
		if d.generation != generation {
			// A file was closed or partially written during the
			// query. Its old sample cannot grant bytes to another stage.
			continue
		}
		// Previously admitted writes may reach the disk after statfs returns.
		// Account for both the initial reservations and the current total.
		held = max(held, m.used)
		if free < m.cfg.MinFreeBytes || held > free-m.cfg.MinFreeBytes || n > free-m.cfg.MinFreeBytes-held {
			d.invalidate()
			return fmt.Errorf("%w: staging disk headroom", ErrAdmission)
		}
		if m.waitingForBody == 0 && n <= batch && free-m.cfg.MinFreeBytes-held >= 2*batch {
			w.credit = batch - d.duringProbe
			w.sequence = d.sequence
			w.until = start.Add(diskProbeLifetime)
		} else {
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
