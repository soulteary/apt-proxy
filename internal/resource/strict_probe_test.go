package resource

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

func finalProbeManager(t *testing.T, enabled bool, minimum, batch int64) *Manager {
	t.Helper()
	m, err := New(Config{
		MaxObjectBytes: 1 << 20, TotalTempBytes: 1 << 20, MaxActiveDownloads: 32,
		MinFreeBytes: minimum, DiskProbeBatchBytes: batch, PrioritizeFinalDiskProbe: enabled,
		DiskDirs: []string{t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func finalProbeLease(t *testing.T, m *Manager, ctx context.Context, kind httpcache.StageKind, dir string) *Lease {
	t.Helper()
	l, err := m.NewLeaseInDirectory(ctx, kind, filepath.Join(m.cfg.DiskDirs[0], dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l.(*Lease)
}

func TestStrictProbeAlternatesFIFOAndHonorsOneHintPerBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := finalProbeManager(t, true, 1, 0)
		start, resume := make(chan struct{}), make(chan struct{})
		var calls []string
		m.available = func(dir string) (int64, error) {
			name := filepath.Base(dir)
			calls = append(calls, name)
			if name == "owner" {
				close(start)
				<-resume
			}
			return 1 << 20, nil
		}
		ctx := t.Context()
		lease := func(name string) *Lease { return finalProbeLease(t, m, ctx, httpcache.StageHandlerBody, name) }
		owner := lease("owner")
		errs := make(chan error, 8)
		go func() { errs <- owner.Reserve(1) }()
		<-start
		queue := func(reserve func(int64) error) {
			go func() { errs <- reserve(1) }()
			synctest.Wait()
		}
		first := lease("final1")
		queue(lease("ordinary1").Reserve)
		queue(first.ReserveFinal)
		queue(finalProbeLease(t, m, ctx, httpcache.StageCacheHeader, "header").ReserveFinal)
		queue(lease("final2").ReserveFinal)
		queue(first.ReserveFinal) // Repeated hint joins the ordinary FIFO.
		queue(lease("final3").ReserveFinal)
		queue(lease("ordinary3").Reserve)
		close(resume)
		for range 8 {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		want := []string{"owner", "final1", "ordinary1", "final2", "header", "final3", "final1", "ordinary3"}
		if !slices.Equal(calls, want) || m.Stats().TemporaryBytes != 8 || m.strictProbe.busy {
			t.Fatalf("probes %v, stats %+v, busy %t", calls, m.Stats(), m.strictProbe.busy)
		}
	})
}

func TestStrictProbeCanceledAfterHandoffPassesPermitOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := finalProbeManager(t, true, 1, 0)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tail := finalProbeLease(t, m, ctx, httpcache.StageHandlerBody, "canceled")
		next := finalProbeLease(t, m, t.Context(), StageUnknownSpool, "next")
		var calls []string
		m.available = func(dir string) (int64, error) {
			calls = append(calls, filepath.Base(dir))
			return 1024, nil
		}
		// Hold the first slot, then cancel the selected successor before it
		// can re-enter admission under the manager lock.
		m.mu.Lock()
		err := m.strictProbe.acquireLocked(next, false)
		m.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		firstErr, nextErr := make(chan error, 1), make(chan error, 1)
		go func() { firstErr <- tail.ReserveFinal(100) }()
		go func() { nextErr <- next.Reserve(1) }()
		synctest.Wait()
		m.mu.Lock()
		m.strictProbe.releaseLocked()
		cancel()
		m.mu.Unlock()
		if err := <-firstErr; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if err := <-nextErr; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(calls, []string{"next"}) || m.Stats().TemporaryBytes != 1 || m.strictProbe.busy {
			t.Fatalf("probes %v, stats %+v, busy %t", calls, m.Stats(), m.strictProbe.busy)
		}
	})
}

func TestStrictProbeCancellationAndLeaseCloseWhileQueuedOrSampling(t *testing.T) {
	for _, closeLease := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			m := finalProbeManager(t, true, 1, 0)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			owner := finalProbeLease(t, m, ctx, httpcache.StageHandlerBody, "owner")
			queued := finalProbeLease(t, m, ctx, httpcache.StageHandlerBody, "waiting")
			next := finalProbeLease(t, m, t.Context(), StageUnknownSpool, "next")
			start, resume := make(chan struct{}), make(chan struct{})
			var calls []string
			m.available = func(dir string) (int64, error) {
				name := filepath.Base(dir)
				calls = append(calls, name)
				if name == "owner" {
					close(start)
					<-resume
				}
				return 1024, nil
			}
			ownerErr, queuedErr, nextErr := make(chan error, 1), make(chan error, 1), make(chan error, 1)
			go func() { ownerErr <- owner.ReserveFinal(100) }()
			<-start
			go func() { queuedErr <- queued.ReserveFinal(100) }()
			go func() { nextErr <- next.Reserve(1) }()
			synctest.Wait()
			wantErr := error(context.Canceled)
			if closeLease {
				owner.Close()
				queued.Close()
				wantErr = ErrAdmission
			} else {
				cancel()
			}
			if err := <-queuedErr; !errors.Is(err, wantErr) {
				t.Fatal(err)
			}
			synctest.Wait()
			if !slices.Equal(calls, []string{"owner"}) || m.Stats().TemporaryBytes != 0 {
				t.Fatalf("premature handoff or charge: %v, %+v", calls, m.Stats())
			}
			close(resume)
			if err := <-ownerErr; !errors.Is(err, wantErr) {
				t.Fatal(err)
			}
			if err := <-nextErr; err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(calls, []string{"owner", "next"}) || m.Stats().TemporaryBytes != 1 {
				t.Fatalf("probes %v, stats %+v", calls, m.Stats())
			}
		})
	}
}

func TestStrictProbeCompetingReservationsAndRefund(t *testing.T) {
	const chunk = 64 << 10
	for _, finalFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			m := finalProbeManager(t, true, 1024, 0)
			body := finalProbeLease(t, m, t.Context(), httpcache.StageHandlerBody, "body")
			header := finalProbeLease(t, m, t.Context(), httpcache.StageCacheHeader, "header")
			first, second := header, body
			reserveFirst, reserveSecond := header.Reserve, body.ReserveFinal
			if finalFirst {
				first, second = body, header
				reserveFirst, reserveSecond = body.ReserveFinal, header.Reserve
			}
			start, resume := make(chan struct{}), make(chan struct{})
			calls := 0
			m.available = func(string) (int64, error) {
				calls++
				if calls == 1 {
					close(start)
					<-resume
				}
				return m.cfg.MinFreeBytes + 96<<10, nil
			}
			firstErr, secondErr := make(chan error, 1), make(chan error, 1)
			go func() { firstErr <- reserveFirst(chunk) }()
			<-start
			go func() { secondErr <- reserveSecond(chunk) }()
			synctest.Wait()
			close(resume)
			if err := <-firstErr; err != nil {
				t.Fatal(err)
			}
			if err := <-secondErr; !errors.Is(err, ErrAdmission) {
				t.Fatal(err)
			}
			stats := m.Stats()
			if calls != 2 || stats.TemporaryBytes != chunk || stats.ByKind[first.kind] != chunk || stats.ByKind[second.kind] != 0 {
				t.Fatalf("initial probes %d, stats %+v", calls, stats)
			}
			first.Release(48 << 10) // Short write retained exactly 16 KiB.
			if err := reserveSecond(chunk); err != nil {
				t.Fatal(err)
			}
			stats = m.Stats()
			if calls != 3 || stats.PeakTemporaryBytes != 80<<10 || stats.ByKind[first.kind] != 16<<10 || stats.ByKind[second.kind] != chunk {
				t.Fatalf("after refund, probes %d, stats %+v", calls, stats)
			}
			first.Close()
			second.Close()
			if s := m.Stats(); s.TemporaryBytes != 0 || len(s.ByKind) != 0 {
				t.Fatal(s)
			}
		})
	}
}

func TestFinalProbeHintOutsideStrictScheduler(t *testing.T) {
	for _, tt := range []struct {
		name           string
		enabled        bool
		minimum, batch int64
		wantCalls      int
	}{
		{"disabled", false, 1, 0, 2},
		{"batched", true, 1, 1024, 1},
		{"no-headroom", true, 0, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := finalProbeManager(t, tt.enabled, tt.minimum, tt.batch)
			l := finalProbeLease(t, m, t.Context(), httpcache.StageHandlerBody, "body")
			calls := 0
			m.available = func(string) (int64, error) { calls++; return 1 << 20, nil }
			for _, n := range []int64{0, 2, 1} {
				if err := l.ReserveFinal(n); err != nil {
					t.Fatal(err)
				}
			}
			if m.strictProbe != nil || l.finalHintUsed || calls != tt.wantCalls || m.Stats().TemporaryBytes != 3 {
				t.Fatalf("queue %p, hint %t, calls %d, stats %+v", m.strictProbe, l.finalHintUsed, calls, m.Stats())
			}
		})
	}
}

func TestStrictProbeRechecksTotalBudgetAfterDiskQuery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := finalProbeManager(t, true, 1, 0)
		body := finalProbeLease(t, m, t.Context(), httpcache.StageHandlerBody, "body")
		memory := newProbeLease(t, m, httpcache.StageHandlerBuffer)
		start, resume := make(chan struct{}), make(chan struct{})
		calls := 0
		m.available = func(string) (int64, error) {
			calls++
			if calls == 1 {
				close(start)
				<-resume
			}
			return 1 << 30, nil
		}
		done := make(chan error, 1)
		go func() { done <- body.ReserveFinal(64 << 10) }()
		<-start
		if err := memory.Reserve(m.cfg.TotalTempBytes - 32<<10); err != nil {
			t.Fatal(err)
		}
		close(resume)
		if err := <-done; !errors.Is(err, ErrAdmission) || m.Stats().ByKind[httpcache.StageHandlerBody] != 0 {
			t.Fatalf("concurrent memory charge missed: %v, %+v", err, m.Stats())
		}
		memory.Close()
		if err := body.Reserve(64 << 10); err != nil || calls != 2 {
			t.Fatalf("probe stuck after refusal: %v, calls %d", err, calls)
		}
	})
}
