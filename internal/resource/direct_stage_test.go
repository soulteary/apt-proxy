package resource

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

func directLease(t *testing.T, m *Manager, kind httpcache.StageKind, dir string) httpcache.StagingLease {
	t.Helper()
	l, err := m.NewLeaseInDirectory(t.Context(), kind, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l
}

func TestDirectFileRejectsMemoryOnlyKinds(t *testing.T) {
	m := probeManager(t, 0)
	for _, kind := range []httpcache.StageKind{httpcache.StageHandlerBuffer, StageS3Inline} {
		l, err := m.NewLeaseInDirectory(t.Context(), kind, t.TempDir())
		if l != nil || !errors.Is(err, ErrAdmission) {
			t.Fatalf("%s direct lease = %v, %v", kind, l, err)
		}
	}
}

func TestDirectStageAndMemoryCompeteForLastBlock(t *testing.T) {
	const block = 32 << 10
	for _, batch := range []int64{0, 1 << 20} {
		m := probeManager(t, batch)
		m.cfg.TotalTempBytes = 2 * block
		dir := filepath.Join(m.cfg.DiskDirs[0], "staging", "v1", "direct")
		var probes atomic.Int32
		m.available = func(path string) (int64, error) {
			if path != dir {
				t.Errorf("statfs path = %q, want %q", path, dir)
			}
			probes.Add(1)
			// There is room only for the file. Held capture memory does not
			// consume the filesystem observation.
			return m.cfg.MinFreeBytes + block, nil
		}
		memory := newProbeLease(t, m, httpcache.StageHandlerBuffer)
		if err := memory.Reserve(block); err != nil || probes.Load() != 0 {
			t.Fatalf("memory reserve = %v, probes = %d", err, probes.Load())
		}
		var admitted atomic.Int32
		leases := make([]httpcache.StagingLease, 32)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range leases {
			l := directLease(t, m, StageUnknownSpool, dir)
			leases[i] = l
			wg.Go(func() {
				<-start
				if err := l.Reserve(block); err == nil {
					admitted.Add(1)
				} else if !errors.Is(err, ErrAdmission) {
					t.Errorf("reserve: %v", err)
				}
			})
		}
		close(start)
		wg.Wait()
		s := m.Stats()
		if admitted.Load() != 1 || s.TemporaryBytes != 2*block || s.PeakTemporaryBytes != 2*block || s.ByKind[StageUnknownSpool] != block || s.ByKind[httpcache.StageHandlerBuffer] != block {
			t.Fatalf("admitted = %d, stats = %+v", admitted.Load(), s)
		}
		for _, l := range leases {
			l.Close()
		}
		memory.Close()
		if m.Stats().TemporaryBytes != 0 {
			t.Fatalf("leaked bytes: %+v", m.Stats())
		}
	}
}

func TestDirectStageCreditIsBoundToMeasuredDirectory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const batch = 1 << 20
		m := probeManager(t, batch)
		m.cfg.CacheStagingDir = filepath.Join(m.cfg.DiskDirs[0], "staging", "v1")
		direct := filepath.Join(m.cfg.CacheStagingDir, "direct")
		low := false
		var paths []string
		m.available = func(path string) (int64, error) {
			paths = append(paths, path)
			if low && path == direct {
				return m.cfg.MinFreeBytes, nil
			}
			return 1 << 30, nil
		}
		early := directLease(t, m, StageUnknownSpool, direct)
		if err := early.Reserve(1); err != nil {
			t.Fatal(err)
		}
		header := newProbeLease(t, m, httpcache.StageCacheHeader)
		if err := header.Reserve(1); err != nil {
			t.Fatal(err)
		}
		low = true
		// The existing lease has already satisfied its first-probe condition.
		// Credit observed in the parent cannot authorize its next write.
		if err := early.Reserve(1); !errors.Is(err, ErrAdmission) {
			t.Fatalf("borrowed credit on another directory: %v", err)
		}
		if len(paths) != 3 || paths[0] != direct || paths[1] != m.cfg.CacheStagingDir || paths[2] != direct {
			t.Fatalf("statfs paths: %v", paths)
		}
	})
}

func TestDirectHandlerKeepsForegroundScheduling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := probeManager(t, 1<<20)
		for range 2 {
			l, err := m.AcquireDownload(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(l.Close)
		}
		dir := filepath.Join(m.cfg.DiskDirs[0], "staging", "v1", "direct")
		calls := 0
		m.available = func(path string) (int64, error) {
			if path != dir {
				t.Errorf("statfs measured %q", path)
			}
			calls++
			return 1 << 30, nil
		}
		for _, tc := range []struct {
			kind httpcache.StageKind
			want int
		}{
			{httpcache.StageHandlerBody, 2},
			{StageUnknownSpool, 1},
			{"shared-byhash", 1},
		} {
			start := calls
			l := directLease(t, m, tc.kind, dir)
			for range 2 {
				if err := l.Reserve(32 << 10); err != nil {
					t.Fatal(err)
				}
			}
			if calls-start != tc.want {
				t.Fatalf("%s: statfs calls = %d, want %d", tc.kind, calls-start, tc.want)
			}
		}
	})
}

func TestDirectPublicationInvalidatesOutstandingAllowance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const batch = 1 << 20
		m := probeManager(t, batch)
		dir := t.TempDir()
		stage, published := filepath.Join(dir, "candidate"), filepath.Join(dir, "final")
		m.available = func(path string) (int64, error) {
			if path != dir {
				t.Errorf("statfs path = %q", path)
			}
			if _, err := os.Stat(published); err == nil {
				return m.cfg.MinFreeBytes + 64<<10, nil
			}
			return 1 << 30, nil
		}
		peer := directLease(t, m, StageUnknownSpool, dir)
		if err := peer.Reserve(1); err != nil {
			t.Fatal(err)
		}
		publisher := directLease(t, m, httpcache.StageHandlerBody, dir)
		if err := publisher.Reserve(batch / 2); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stage, make([]byte, batch/2), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(stage, published); err != nil {
			t.Fatal(err)
		}
		publisher.Close()
		publisher.Close()
		if err := peer.Reserve(128 << 10); !errors.Is(err, ErrAdmission) {
			t.Fatalf("published bytes granted again: %v", err)
		}
	})
}

func TestDirectLeaseRejectsMissingDirectoryAndCanceledRequest(t *testing.T) {
	m := probeManager(t, 0)
	if _, err := m.NewLeaseInDirectory(t.Context(), StageUnknownSpool, ""); !errors.Is(err, ErrAdmission) {
		t.Fatalf("empty directory: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := m.NewLeaseInDirectory(ctx, StageUnknownSpool, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled lease: %v", err)
	}
}
