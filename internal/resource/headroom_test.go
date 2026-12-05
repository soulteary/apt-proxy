package resource

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

func probeManager(t testing.TB, batch int64) *Manager {
	t.Helper()
	m, err := New(Config{MaxObjectBytes: 1 << 30, TotalTempBytes: 1 << 30, MaxActiveDownloads: 32,
		MinFreeBytes: 128 << 20, DiskProbeBatchBytes: batch, DiskDirs: []string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func newProbeLease(t *testing.T, m *Manager, kind httpcache.StageKind) httpcache.StagingLease {
	t.Helper()
	l, err := m.NewLease(t.Context(), kind)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l
}

func TestDiskProbeLifetimeAndHeadroom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const batch = 1024
		m := probeManager(t, batch)
		l := newProbeLease(t, m, StageUnknownSpool)
		free, calls := m.cfg.MinFreeBytes+8*batch, 0
		var fault error
		m.available = func(string) (int64, error) { calls++; return free, fault }
		check := func(n int64, wantCalls int, allowed bool) {
			t.Helper()
			err := l.Reserve(n)
			if calls != wantCalls || allowed && err != nil || !allowed && !errors.Is(err, ErrAdmission) {
				t.Fatalf("reserve %d: calls=%d, error=%v", n, calls, err)
			}
		}
		check(512, 1, true)
		l.Release(0)
		time.Sleep(99 * time.Millisecond)
		check(256, 1, true)
		time.Sleep(time.Millisecond)
		free = m.cfg.MinFreeBytes + 768 + 16
		check(17, 2, false)
		check(16, 3, true) // the available tail is smaller than a full batch
		check(1, 4, false)
		free += 10 * batch
		check(batch+1, 5, true)
		check(1, 6, true) // a large individual reservation left no credit
		l.Release(1)
		fault = errors.New("cannot inspect destination")
		check(1, 7, false)
		fault = nil
		free = 0
		check(1, 8, false)
	})
}

func TestProbeDoesNotBlockAccountingOrReviveOldSpace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := probeManager(t, 1024)
		prior := newProbeLease(t, m, StageUnknownSpool)
		target := newProbeLease(t, m, httpcache.StageCacheBody)
		mem := newProbeLease(t, m, StageS3Inline)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		waiter, err := m.NewLease(ctx, StageS3Spill)
		if err != nil {
			t.Fatal(err)
		}
		defer waiter.Close()
		started, resume := make(chan struct{}), make(chan struct{})
		calls := 0
		m.available = func(string) (int64, error) {
			calls++
			switch calls {
			case 1:
				return 1 << 30, nil
			case 2:
				close(started)
				<-resume
				return 1 << 30, nil // measurement taken before prior was published
			default:
				return m.cfg.MinFreeBytes, nil
			}
		}
		if err := prior.Reserve(50); err != nil {
			t.Fatal(err)
		}
		diskErr := make(chan error, 1)
		go func() { diskErr <- target.Reserve(1) }()
		<-started
		waitErr := make(chan error, 1)
		go func() { waitErr <- waiter.Reserve(1) }()
		synctest.Wait()
		cancel()
		if err := <-waitErr; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		prior.Close()
		if err := mem.Reserve(24); err != nil || m.Stats().TemporaryBytes != 24 {
			t.Fatal(err, m.Stats())
		}
		close(resume)
		if err := <-diskErr; !errors.Is(err, ErrAdmission) || calls != 3 || m.Stats().TemporaryBytes != 24 {
			t.Fatalf("late measurement reused: error=%v, calls=%d, stats=%+v", err, calls, m.Stats())
		}
	})
}

func TestProbeChecksDestinationAndOutstandingWrites(t *testing.T) {
	m := probeManager(t, 1024)
	base := m.cfg.DiskDirs[0]
	nested := filepath.Join(base, "staging", "v1")
	m.cfg.CacheStagingDir = nested
	m.cfg.DiskDirs = append(m.cfg.DiskDirs, base) // aliases cannot double available space
	m.available = func(path string) (int64, error) {
		if path == nested {
			return m.cfg.MinFreeBytes, nil
		}
		return m.cfg.MinFreeBytes + 2048, nil
	}
	if err := newProbeLease(t, m, httpcache.StageCacheHeader).Reserve(1); !errors.Is(err, ErrAdmission) {
		t.Fatal("ignored the cache staging mount", err)
	}
	leases := make([]httpcache.StagingLease, 32)
	for i := range leases {
		leases[i] = newProbeLease(t, m, StageUnknownSpool)
	}
	var successes atomic.Int64
	var group sync.WaitGroup
	for _, l := range leases {
		group.Go(func() {
			if err := l.Reserve(256); err == nil {
				successes.Add(1)
			} else if !errors.Is(err, ErrAdmission) {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if successes.Load() != 8 || m.Stats().PeakTemporaryBytes != 2048 {
		t.Fatal(successes.Load(), m.Stats())
	}
}

func TestActiveWritersCheckDiskWhileMirrorDownloadsStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := probeManager(t, 1024)
		calls := 0
		m.available = func(string) (int64, error) { calls++; return 1 << 30, nil }
		l := newProbeLease(t, m, httpcache.StageHandlerBody)
		check := func(wantCalls int) {
			t.Helper()
			if err := l.Reserve(1); err != nil || wantCalls != calls {
				t.Fatalf("calls=%d want=%d error=%v", calls, wantCalls, err)
			}
		}
		check(1)
		check(1)
		first, err := m.AcquireRepositoryDownload(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		second, err := m.AcquireRepositoryDownload(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		check(2) // the writer continues while two responses are outstanding
		first.FirstBodyReceived()
		first.FirstBodyReceived()
		check(3)
		second.Close() // an upstream error or a canceled request before any body
		second.FirstBodyReceived()
		second.Close()
		check(4)
		check(4)
		if n := m.Stats().ActiveDownloads; n != 1 {
			t.Fatalf("body progress released an active slot: active=%d", n)
		}
		first.Close()
		if n := m.Stats().ActiveDownloads; n != 0 {
			t.Fatal(n)
		}
	})
}

func TestAbandonedRefreshDiscardsEarlierDiskCredit(t *testing.T) {
	for _, abandoned := range []string{"canceled", "capacity exhausted"} {
		t.Run(abandoned, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := probeManager(t, 1024)
				m.cfg.TotalTempBytes = 100
				prior := newProbeLease(t, m, httpcache.StageHandlerBody)
				inline := newProbeLease(t, m, StageS3Inline)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				fresh, err := m.NewLease(ctx, httpcache.StageHandlerBody)
				if err != nil {
					t.Fatal(err)
				}
				defer fresh.Close()
				started, resume := make(chan struct{}), make(chan struct{})
				calls := 0
				m.available = func(string) (int64, error) {
					calls++
					if calls == 1 {
						return 1 << 30, nil
					}
					if calls == 2 {
						close(started)
						<-resume
					}
					return m.cfg.MinFreeBytes, nil
				}
				if err := prior.Reserve(1); err != nil {
					t.Fatal(err)
				}
				result := make(chan error, 1)
				go func() { result <- fresh.Reserve(10) }()
				<-started
				want := ErrAdmission
				if abandoned == "canceled" {
					cancel()
					want = context.Canceled
				} else if err := inline.Reserve(95); err != nil {
					t.Fatal(err)
				}
				close(resume)
				if err := <-result; !errors.Is(err, want) {
					t.Fatal(err)
				}
				if err := prior.Reserve(1); !errors.Is(err, ErrAdmission) || calls != 3 {
					t.Fatalf("earlier credit survived a low-space measurement: calls=%d error=%v", calls, err)
				}
			})
		})
	}
}

func TestPublishedFileCannotReturnDiskCredit(t *testing.T) {
	const batch = 1 << 20
	m := probeManager(t, batch)
	dir := m.cfg.DiskDirs[0]
	stage, final := filepath.Join(dir, "stage"), filepath.Join(dir, "entry")
	m.available = func(string) (int64, error) {
		if _, err := os.Stat(final); err == nil {
			return m.cfg.MinFreeBytes + 64<<10, nil
		}
		return 1 << 30, nil
	}
	l := newProbeLease(t, m, httpcache.StageCacheBody)
	if err := l.Reserve(batch / 2); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stage, make([]byte, batch/2), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(stage, final); err != nil {
		t.Fatal(err)
	}
	l.Close()
	l.Close()
	if err := newProbeLease(t, m, httpcache.StageCacheBody).Reserve(128 << 10); !errors.Is(err, ErrAdmission) {
		t.Fatal("published bytes reused as free space", err)
	}
}

func TestAlternatingStagesShareOneAllowance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chunk, batch = 32 << 10, 1 << 20
		m := probeManager(t, batch)
		m.cfg.CacheStagingDir = filepath.Join(m.cfg.DiskDirs[0], "staging", "v1")
		calls := 0
		m.available = func(string) (int64, error) { calls++; return 4 << 30, nil }
		spool := newProbeLease(t, m, httpcache.StageHandlerBody)
		cache := newProbeLease(t, m, httpcache.StageCacheBody)
		check := func(l httpcache.StagingLease) {
			t.Helper()
			if err := l.Reserve(chunk); err != nil {
				t.Fatal(err)
			}
		}
		for range batch / chunk / 2 {
			check(spool)
			check(cache)
		}
		if calls != 2 {
			t.Fatalf("alternating 32 chunks required %d probes", calls)
		}
		check(spool)
		if calls != 3 {
			t.Fatal("spent credit from both paths as independent allowances")
		}
	})
}

func TestProbeSubtractsConcurrentGrants(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := probeManager(t, 1024)
		m.cfg.CacheStagingDir = filepath.Join(m.cfg.DiskDirs[0], "staging", "v1")
		spool := newProbeLease(t, m, httpcache.StageHandlerBody)
		cache := newProbeLease(t, m, httpcache.StageCacheBody)
		started, resume := make(chan struct{}), make(chan struct{})
		calls := 0
		m.available = func(string) (int64, error) {
			calls++
			if calls == 2 {
				close(started)
				<-resume
			}
			if calls > 2 {
				return 0, nil
			}
			return 1 << 30, nil
		}
		if err := spool.Reserve(128); err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() { result <- cache.Reserve(128) }()
		<-started
		if err := spool.Reserve(768); err != nil {
			t.Fatal(err)
		}
		close(resume)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		// 768 + 128 were granted since the cache query started.
		if err := cache.Reserve(129); !errors.Is(err, ErrAdmission) || calls != 3 {
			t.Fatalf("spent the same batch twice: calls=%d error=%v", calls, err)
		}
	})
}

func TestDiskProbeCountForColdCopies(t *testing.T) {
	const chunk, size = 32 << 10, 16 << 20
	for _, pre := range []httpcache.StageKind{"", StageUnknownSpool, "shared-byhash"} {
		for _, batch := range []int64{0, 1 << 20} {
			t.Run(fmt.Sprintf("%s/%d", pre, batch), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					m := probeManager(t, batch)
					count := 0
					m.available = func(string) (int64, error) { count++; return 4 << 30, nil }
					write := func(kind httpcache.StageKind) httpcache.StagingLease {
						l := newProbeLease(t, m, kind)
						for range size / chunk {
							if err := l.Reserve(chunk); err != nil {
								t.Fatal(err)
							}
						}
						return l
					}
					var spool httpcache.StagingLease
					if pre != "" {
						spool = write(pre)
					}
					handler := write(httpcache.StageHandlerBody)
					if spool != nil {
						spool.Close()
					}
					body := write(httpcache.StageCacheBody)
					header := newProbeLease(t, m, httpcache.StageCacheHeader)
					if err := header.Reserve(600); err != nil {
						t.Fatal(err)
					}
					header.Close()
					body.Close()
					handler.Close()
					strict, batched := 1025, 40
					if pre != "" {
						strict, batched = 1537, 60
					}
					if batch == 0 && count != strict || batch > 0 && count > batched ||
						m.Stats().PeakTemporaryBytes != 2*size+600 || m.Stats().TemporaryBytes != 0 {
						t.Fatalf("probes=%d, stats=%+v", count, m.Stats())
					}
					t.Logf("%d disk probes", count)
				})
			})
		}
	}
}

// Measure admission and actual statfs calls independently of writes to the disk.
func BenchmarkDiskProbeReservations(b *testing.B) {
	const chunk, size = 32 << 10, 16 << 20
	for _, batch := range []int64{0, 1 << 20} {
		b.Run(fmt.Sprintf("batchKiB=%d", batch>>10), func(b *testing.B) {
			m := probeManager(b, batch)
			var calls atomic.Int64
			m.available = func(path string) (int64, error) {
				calls.Add(1)
				return availableBytes(path)
			}
			b.SetBytes(size)
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					l, err := m.NewLease(b.Context(), httpcache.StageHandlerBody)
					if err != nil {
						b.Error(err)
						return
					}
					for range size / chunk {
						if err := l.Reserve(chunk); err != nil {
							l.Close()
							b.Error(err)
							return
						}
					}
					l.Close()
				}
			})
			b.ReportMetric(float64(calls.Load())/float64(b.N), "statfs/op")
		})
	}
}

func TestClientDeliveryPendingForcesDirectChecksAndReleasesOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := probeManager(t, 1024)
		spool := newProbeLease(t, m, httpcache.StageHandlerBody)
		calls := 0
		m.available = func(string) (int64, error) { calls++; return 1 << 30, nil }
		check := func(want int) {
			t.Helper()
			if err := spool.Reserve(100); err != nil || calls != want {
				t.Fatalf("calls=%d want=%d err=%v", calls, want, err)
			}
		}
		check(1)
		check(1)
		ctx, cancel := context.WithCancel(t.Context())
		finish := m.BeginClientBody(ctx)
		check(2)
		check(3)
		cancel()
		synctest.Wait()
		finish()
		finish()
		check(4)
		check(4)
		if m.waitingForBody != 0 {
			t.Fatal(m.waitingForBody)
		}
	})
}
