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

func finalProbeLease(ctx context.Context, t *testing.T, m *Manager, kind httpcache.StageKind, dir string) *Lease {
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
		lease := func(name string) *Lease { return finalProbeLease(ctx, t, m, httpcache.StageHandlerBody, name) }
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
		queue(finalProbeLease(ctx, t, m, httpcache.StageCacheHeader, "header").ReserveFinal)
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
		owner := finalProbeLease(t.Context(), t, m, StageUnknownSpool, "owner")
		tail := finalProbeLease(ctx, t, m, httpcache.StageHandlerBody, "tail")
		next := finalProbeLease(t.Context(), t, m, StageUnknownSpool, "next")
		ownerStarted, ownerResume := make(chan struct{}), make(chan struct{})
		tailStarted, tailResume := make(chan struct{}), make(chan struct{})
		var calls []string
		m.available = func(dir string) (int64, error) {
			name := filepath.Base(dir)
			calls = append(calls, name)
			switch name {
			case "owner":
				close(ownerStarted)
				<-ownerResume
			case "tail":
				close(tailStarted)
				<-tailResume
			}
			return 1024, nil
		}
		ownerErr, tailErr, nextErr := make(chan error, 1), make(chan error, 1), make(chan error, 1)
		go func() { ownerErr <- owner.Reserve(1) }()
		<-ownerStarted
		go func() { tailErr <- tail.ReserveFinal(100) }()
		go func() { nextErr <- next.Reserve(1) }()
		synctest.Wait()
		close(ownerResume)
		<-tailStarted
		if err := <-ownerErr; err != nil {
			t.Fatal(err)
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-tailErr:
			t.Fatalf("in-flight reserve returned before statfs: %v", err)
		default:
		}
		if m.Stats().TemporaryBytes != 1 || !slices.Equal(calls, []string{"owner", "tail"}) {
			t.Fatalf("slot released during probe: %v %+v", calls, m.Stats())
		}
		close(tailResume)
		if err := <-tailErr; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if err := <-nextErr; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(calls, []string{"owner", "tail", "next"}) || m.Stats().TemporaryBytes != 2 || m.strictProbe.busy {
			t.Fatalf("probes %v, stats %+v, busy %t", calls, m.Stats(), m.strictProbe.busy)
		}
	})
}

func TestStrictProbeCompletedGrantSurvivesCancellationBeforeCallerReceives(t *testing.T) {
	m := finalProbeManager(t, true, 1, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	l := finalProbeLease(ctx, t, m, httpcache.StageHandlerBody, "tail")
	m.available = func(string) (int64, error) { return 1024, nil }
	w := &probeRequest{lease: l, bytes: 17, result: make(chan probeResult, 1)}
	// Enqueue a real reservation but delay its caller until the worker exits.
	m.mu.Lock()
	m.strictProbe.busy = true
	w.element = m.strictProbe.final.PushBack(w)
	m.mu.Unlock()
	m.strictProbe.drain(m)
	cancel()
	if err := w.wait(&m.strictProbe.final, nil); err != nil || m.Stats().TemporaryBytes != 17 {
		t.Fatalf("committed reservation: err %v, stats %+v", err, m.Stats())
	}
	l.Release(7)
	if m.Stats().TemporaryBytes != 10 {
		t.Fatal(m.Stats())
	}
	l.Close()
	if m.Stats().TemporaryBytes != 0 || m.strictProbe.busy {
		t.Fatalf("cleanup: stats %+v, busy %v", m.Stats(), m.strictProbe.busy)
	}
}

func TestStrictProbeCancellationAndLeaseCloseWhileQueuedOrSampling(t *testing.T) {
	for _, closeLease := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			m := finalProbeManager(t, true, 1, 0)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			owner := finalProbeLease(ctx, t, m, httpcache.StageHandlerBody, "owner")
			queued := finalProbeLease(ctx, t, m, httpcache.StageHandlerBody, "waiting")
			next := finalProbeLease(t.Context(), t, m, StageUnknownSpool, "next")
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
			wantErr := context.Canceled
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
			body := finalProbeLease(t.Context(), t, m, httpcache.StageHandlerBody, "body")
			header := finalProbeLease(t.Context(), t, m, httpcache.StageCacheHeader, "header")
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
			l := finalProbeLease(t.Context(), t, m, httpcache.StageHandlerBody, "body")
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
		body := finalProbeLease(t.Context(), t, m, httpcache.StageHandlerBody, "body")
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

func queuedProbeForTest(q *strictProbeQueue, l *Lease, final bool) *probeRequest {
	lane := &q.ordinary
	if final {
		lane = &q.final
	}
	w := &probeRequest{lease: l, bytes: 1, result: make(chan probeResult, 1)}
	w.element = lane.PushBack(w)
	return w
}

func TestStrictProbeOrdinaryHandoffMakesNoGrantUntilCallerRuns(t *testing.T) {
	m := finalProbeManager(t, true, 1, 0)
	var calls []string
	m.available = func(dir string) (int64, error) {
		calls = append(calls, filepath.Base(dir))
		return 1024, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	owner := finalProbeLease(t.Context(), t, m, StageUnknownSpool, "owner")
	next := finalProbeLease(t.Context(), t, m, StageUnknownSpool, "next")
	tail := finalProbeLease(ctx, t, m, httpcache.StageHandlerBody, "cancelled")
	q := m.strictProbe
	m.mu.Lock()
	q.busy = true
	w := queuedProbeForTest(q, next, false)
	dropped := queuedProbeForTest(q, tail, true)
	cancel()
	err := q.checkInCallerLocked(owner, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := <-dropped.result; !errors.Is(got.err, context.Canceled) {
		t.Fatal(got)
	}
	if !slices.Equal(calls, []string{"owner"}) || !q.busy || m.Stats().TemporaryBytes != 1 {
		t.Fatalf("ordinary slot checked ahead of receiver: %v, %+v", calls, m.Stats())
	}
	grant := <-w.result
	if !grant.checkInCaller || grant.err != nil {
		t.Fatal(grant)
	}
	if err := w.finish(grant); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"owner", "next"}) || q.busy || m.Stats().TemporaryBytes != 2 {
		t.Fatalf("ordinary handoff did not drain: %v, %+v", calls, m.Stats())
	}
}

func TestStrictProbeWorkerServesOrdinaryTurnOnlyWithLiveFinal(t *testing.T) {
	m := finalProbeManager(t, true, 1, 0)
	var calls []string
	m.available = func(dir string) (int64, error) {
		calls = append(calls, filepath.Base(dir))
		return 1024, nil
	}
	ctx := t.Context()
	first := finalProbeLease(ctx, t, m, StageUnknownSpool, "ordinary1")
	last := finalProbeLease(ctx, t, m, StageUnknownSpool, "ordinary2")
	tail := finalProbeLease(ctx, t, m, httpcache.StageHandlerBody, "final")
	q := m.strictProbe
	m.mu.Lock()
	q.busy, q.lastFinal = true, true
	n1 := queuedProbeForTest(q, first, false)
	n2 := queuedProbeForTest(q, last, false)
	f := queuedProbeForTest(q, tail, true)
	m.mu.Unlock()
	// The worker must service the ordinary FIFO head to honor alternation.
	// After the final grant the remaining ordinary writer must take its turn.
	q.drain(m)
	for _, w := range []*probeRequest{n1, f} {
		if r := <-w.result; r.checkInCaller || r.err != nil {
			t.Fatal(r)
		}
	}
	if !slices.Equal(calls, []string{"ordinary1", "final"}) || m.Stats().TemporaryBytes != 2 || !q.busy {
		t.Fatalf("worker crossed final queue boundary: %v %+v", calls, m.Stats())
	}
	r := <-n2.result
	if !r.checkInCaller || r.err != nil {
		t.Fatal(r)
	}
	if err := n2.finish(r); err != nil || q.busy || m.Stats().TemporaryBytes != 3 {
		t.Fatalf("ordinary handoff: %v, %+v", err, m.Stats())
	}
}

func TestStrictProbeOrdinaryHandoffRechecksCancellationCloseAndQuota(t *testing.T) {
	for _, cause := range []string{"cancel", "close", "quota"} {
		t.Run(cause, func(t *testing.T) {
			m := finalProbeManager(t, true, 1, 0)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			first := finalProbeLease(ctx, t, m, StageUnknownSpool, "first")
			next := finalProbeLease(t.Context(), t, m, StageUnknownSpool, "next")
			memory := newProbeLease(t, m, httpcache.StageHandlerBuffer)
			var calls []string
			m.available = func(dir string) (int64, error) {
				calls = append(calls, filepath.Base(dir))
				return 1024, nil
			}
			q := m.strictProbe
			m.mu.Lock()
			q.busy = true
			w := queuedProbeForTest(q, first, false)
			w2 := queuedProbeForTest(q, next, false)
			q.passOrdinaryLocked()
			m.mu.Unlock()
			wantErr := ErrAdmission
			switch cause {
			case "cancel":
				cancel()
				wantErr = context.Canceled
			case "close":
				first.Close()
			case "quota":
				if err := memory.Reserve(m.cfg.TotalTempBytes); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.wait(&q.ordinary, first.waitClosed); !errors.Is(err, wantErr) {
				t.Fatalf("expected %v, got %v", wantErr, err)
			}
			memory.Close()
			if len(calls) != 0 || m.Stats().TemporaryBytes != 0 || !q.busy {
				t.Fatalf("failed handoff performed I/O or charged: %v %+v", calls, m.Stats())
			}
			if err := w2.wait(&q.ordinary, nil); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(calls, []string{"next"}) || q.busy || m.Stats().TemporaryBytes != 1 {
				t.Fatalf("next waiter not served: %v %+v", calls, m.Stats())
			}
		})
	}
}
