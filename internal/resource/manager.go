// Package resource coordinates bounded per-process download and temporary-copy
// admission. It never waits for capacity held by another copy of a response.
package resource

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sync"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

const (
	DefaultMaxObjectBytes     int64               = 1 << 30
	DefaultTotalTempBytes     int64               = 4 << 30
	DefaultMaxActiveDownloads                     = 32
	DefaultMinFreeBytes       int64               = 128 << 20
	MaxDiskProbeBatchBytes    int64               = 4 << 20
	StageUnknownSpool         httpcache.StageKind = "unknown-spool"
	StageS3Inline             httpcache.StageKind = "s3-inline"
	StageS3Spill              httpcache.StageKind = "s3-spill"
)

var (
	ErrAdmission      = errors.New("temporary resource admission refused")
	ErrObjectTooLarge = errors.New("upstream object exceeds configured limit")
)

type Config struct {
	MaxObjectBytes, TotalTempBytes int64
	MaxActiveDownloads             int
	MinFreeBytes                   int64
	DiskProbeBatchBytes            int64
	// PrioritizeFinalDiskProbe alternates queued final body writes with other
	// writes when every reservation requires its own disk measurement.
	PrioritizeFinalDiskProbe bool
	// CacheStagingDir is the actual destination for native cache-body and header files.
	// When unset these stages use DiskDirs, like the other disk-backed stages.
	CacheStagingDir string
	// DiskDirs includes all temporary/cache staging volumes. Paths may not yet
	// exist at construction; admission examines the nearest existing ancestor.
	DiskDirs []string
}

type Manager struct {
	mu             sync.Mutex
	cfg            Config
	used, peak     int64
	active         int
	waitingForBody int
	kinds          map[httpcache.StageKind]int64
	available      func(string) (int64, error)
	disk           diskAdmission
	strictProbe    *strictProbeQueue
}

type Stats struct {
	TemporaryBytes, PeakTemporaryBytes int64
	ActiveDownloads                    int
	ByKind                             map[httpcache.StageKind]int64
}

func New(cfg Config) (*Manager, error) {
	if cfg.MaxObjectBytes <= 0 || cfg.TotalTempBytes <= 0 || cfg.MaxActiveDownloads <= 0 || cfg.MinFreeBytes < 0 {
		return nil, errors.New("resource limits must be positive and headroom nonnegative")
	}
	if cfg.DiskProbeBatchBytes < 0 || cfg.DiskProbeBatchBytes > MaxDiskProbeBatchBytes {
		return nil, errors.New("disk probe batch must be between 0 and 4096 KiB")
	}
	if cfg.CacheStagingDir != "" {
		path, err := filepath.Abs(cfg.CacheStagingDir)
		if err != nil {
			return nil, err
		}
		cfg.CacheStagingDir = path
	}
	cfg.DiskDirs = append([]string(nil), cfg.DiskDirs...)
	for i, dir := range cfg.DiskDirs {
		p, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		cfg.DiskDirs[i] = p
	}
	if cfg.MinFreeBytes > 0 && len(cfg.DiskDirs) == 0 {
		return nil, errors.New("disk headroom requires a staging directory")
	}
	m := &Manager{cfg: cfg, kinds: make(map[httpcache.StageKind]int64), available: availableBytes, disk: diskAdmission{probe: make(chan struct{}, 1)}}
	if cfg.PrioritizeFinalDiskProbe && cfg.DiskProbeBatchBytes == 0 && cfg.MinFreeBytes > 0 {
		m.strictProbe = &strictProbeQueue{}
	}
	return m, nil
}
func (m *Manager) MaxObjectBytes() int64 { return m.cfg.MaxObjectBytes }
func (m *Manager) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := Stats{TemporaryBytes: m.used, PeakTemporaryBytes: m.peak, ActiveDownloads: m.active, ByKind: make(map[httpcache.StageKind]int64, len(m.kinds))}
	for k, v := range m.kinds {
		s.ByKind[k] = v
	}
	return s
}
func (m *Manager) NewLease(ctx context.Context, kind httpcache.StageKind) (httpcache.StagingLease, error) {
	return m.newLease(ctx, kind, "")
}

// NewLeaseInDirectory keeps the charge associated with the foreground role
// while checking the directory where the native cache created the file.
func (m *Manager) NewLeaseInDirectory(ctx context.Context, kind httpcache.StageKind, dir string) (httpcache.StagingLease, error) {
	if kind == httpcache.StageHandlerBuffer || kind == StageS3Inline {
		return nil, fmt.Errorf("%w: %s is not a disk staging kind", ErrAdmission, kind)
	}
	if dir == "" {
		return nil, fmt.Errorf("%w: missing staging directory", ErrAdmission)
	}
	path, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: staging directory: %w", ErrAdmission, err)
	}
	return m.newLease(ctx, kind, path)
}

func (m *Manager) newLease(ctx context.Context, kind httpcache.StageKind, dir string) (httpcache.StagingLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &Lease{manager: m, ctx: ctx, kind: kind, directory: dir}, nil
}

type Lease struct {
	manager       *Manager
	ctx           context.Context
	kind          httpcache.StageKind
	directory     string
	held          int64
	closed        bool
	firstProbe    uint64
	finalHintUsed bool
	waitClosed    chan struct{} // allocated only when queued at the strict probe
}

func (l *Lease) Reserve(n int64) error {
	return l.reserve(n, false)
}

// ReserveFinal admits the last write of a known-length response. Its hint can
// affect queue order once per handler-body lease. All limits apply as usual.
func (l *Lease) ReserveFinal(n int64) error {
	return l.reserve(n, true)
}

func (l *Lease) reserve(n int64, final bool) error {
	m := l.manager
	m.mu.Lock()
	if err := l.check(n); err != nil {
		m.mu.Unlock()
		return err
	}
	// A shared probe counts for this file only if it starts after its first
	// write attempt. The file may not yet exist when its lease is created.
	firstWrite := n > 0 && l.needsDisk() && l.firstProbe == 0
	if firstWrite {
		l.firstProbe = m.disk.sequence + 1
	}
	minSequence := l.firstProbe
	if m.active > 1 && m.cfg.DiskProbeBatchBytes > 0 && l.kind == httpcache.StageHandlerBody {
		// Concurrent spool writes can share a measurement that begins after they
		// arrive. Later calls need a newer measurement while downloads overlap.
		minSequence = m.disk.sequence + 1
	}
	if n == 0 || !l.needsDisk() || l.useCredit(n, minSequence) {
		l.charge(n)
		m.mu.Unlock()
		return nil
	}
	if q := m.strictProbe; q != nil {
		final = final && l.kind == httpcache.StageHandlerBody && !l.finalHintUsed
		if final {
			l.finalHintUsed = true
		}
		err := q.acquireLocked(l, final)
		if err == nil {
			// The sole strict probe always owns its sample, including on retry.
			_, err = l.reserveAgainstProbeLocked(n, minSequence, true)
			q.releaseLocked()
		}
		m.mu.Unlock()
		return err
	}
	m.mu.Unlock()
	return l.reserveOnDisk(n, minSequence, firstWrite && m.cfg.DiskProbeBatchBytes > 0 && l.kind == httpcache.StageHandlerBody)
}

// check and charge run with manager.mu held.
func (l *Lease) check(n int64) error {
	if err := l.ctx.Err(); err != nil {
		return err
	}
	if l.closed || n < 0 || n > l.manager.cfg.TotalTempBytes-l.manager.used {
		return fmt.Errorf("%w: temporary byte limit", ErrAdmission)
	}
	return nil
}

func (l *Lease) charge(n int64) {
	if n == 0 {
		return
	}
	m := l.manager
	m.used += n
	l.held += n
	m.kinds[l.kind] += n
	if m.used > m.peak {
		m.peak = m.used
	}
}
func (l *Lease) Release(n int64) {
	m := l.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	if n < 0 || n > l.held {
		panic("resource: invalid lease refund")
	}
	if n > 0 && m.cfg.DiskProbeBatchBytes > 0 && l.needsDisk() {
		m.disk.invalidate()
	}
	l.held -= n
	m.used -= n
	m.kinds[l.kind] -= n
	if m.kinds[l.kind] == 0 {
		delete(m.kinds, l.kind)
	}
}
func (l *Lease) Close() {
	m := l.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	if l.closed {
		return
	}
	l.closed = true
	if l.waitClosed != nil {
		close(l.waitClosed)
	}
	if m.cfg.DiskProbeBatchBytes > 0 && l.needsDisk() {
		m.disk.invalidate()
	}
	m.used -= l.held
	m.kinds[l.kind] -= l.held
	if m.kinds[l.kind] == 0 {
		delete(m.kinds, l.kind)
	}
	l.held = 0
}

type DownloadLease struct {
	manager   *Manager
	once      sync.Once
	firstBody *sync.Once
}

func (m *Manager) AcquireDownload(ctx context.Context) (*DownloadLease, error) {
	return m.acquireDownload(ctx, false)
}

// AcquireRepositoryDownload also tracks the wait for the first mirror body
// bytes when batched probes are enabled. Other download slots only count capacity.
func (m *Manager) AcquireRepositoryDownload(ctx context.Context) (*DownloadLease, error) {
	return m.acquireDownload(ctx, m.BatchesDiskProbes())
}

func (m *Manager) BatchesDiskProbes() bool {
	return m != nil && m.cfg.DiskProbeBatchBytes > 0
}

func (m *Manager) acquireDownload(ctx context.Context, trackBody bool) (*DownloadLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active >= m.cfg.MaxActiveDownloads {
		return nil, fmt.Errorf("%w: active download limit", ErrAdmission)
	}
	m.active++
	l := &DownloadLease{manager: m}
	if trackBody {
		l.firstBody = new(sync.Once)
		m.waitingForBody++
	}
	return l, nil
}

// BeginClientBody tracks a staged response between accepting its headers and
// flushing the first body bytes. Other writers can continue with direct disk
// checks during this interval. Cancellation releases the marker independently.
func (m *Manager) BeginClientBody(ctx context.Context) func() {
	m.mu.Lock()
	m.waitingForBody++
	m.mu.Unlock()
	finish := sync.OnceFunc(func() {
		m.mu.Lock()
		m.waitingForBody--
		m.mu.Unlock()
	})
	stop := context.AfterFunc(ctx, finish)
	return func() {
		stop()
		finish()
	}
}

// FirstBodyReceived ends the startup interval on data, a terminal response,
// or cancellation. A transfer may report progress through multiple wrappers.
func (l *DownloadLease) FirstBodyReceived() {
	if l == nil || l.firstBody == nil {
		return
	}
	l.firstBody.Do(func() {
		m := l.manager
		m.mu.Lock()
		m.waitingForBody--
		m.mu.Unlock()
	})
}

func (l *DownloadLease) Close() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		l.FirstBodyReceived()
		m := l.manager
		m.mu.Lock()
		m.active--
		m.mu.Unlock()
	})
}
func (m *Manager) CheckObjectSize(n int64) error {
	if n > m.cfg.MaxObjectBytes {
		return fmt.Errorf("%w: %d bytes (maximum %d)", ErrObjectTooLarge, n, m.cfg.MaxObjectBytes)
	}
	return nil
}

func saturatingFree(blocks, size uint64) int64 {
	if size == 0 {
		return 0
	}
	if blocks > math.MaxInt64/size {
		return math.MaxInt64
	}
	// The division guard proves this product is at most MaxInt64.
	return int64(blocks * size) // #nosec G115 -- multiplication bounded above before conversion.
}

var _ httpcache.DirectoryStagingBudget = (*Manager)(nil)
var _ httpcache.FinalStagingLease = (*Lease)(nil)
