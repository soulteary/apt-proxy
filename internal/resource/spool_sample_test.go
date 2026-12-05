package resource

import (
	"sync/atomic"
	"testing"
	"testing/synctest"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

func TestOverlappingSpoolWritersShareTheNextMeasurement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := probeManager(t, 1024)
		spool := newProbeLease(t, m, httpcache.StageHandlerBody)
		entered2, entered3 := make(chan struct{}), make(chan struct{})
		finish2, finish3 := make(chan struct{}), make(chan struct{})
		var calls atomic.Int64
		m.available = func(string) (int64, error) {
			switch calls.Add(1) {
			case 2:
				close(entered2)
				<-finish2
			case 3:
				close(entered3)
				<-finish3
			}
			return 1 << 30, nil
		}
		if err := spool.Reserve(1); err != nil {
			t.Fatal(err)
		}
		slots := make([]*DownloadLease, 2)
		for i := range slots {
			l, e := m.AcquireDownload(t.Context())
			if e != nil {
				t.Fatal(e)
			}
			slots[i] = l
			defer l.Close()
		}
		// Hold the regular probe while three writers arrive on the same existing
		// lease. All three are eligible to spend the next observation.
		m.disk.probe <- struct{}{}
		before := make(chan error, 3)
		for range 3 {
			go func() { before <- spool.Reserve(1) }()
		}
		synctest.Wait()
		early := len(before)
		<-m.disk.probe
		if early != 0 {
			t.Fatalf("%d spool writes spent credit from before they arrived", early)
		}
		<-entered2
		late := make(chan error, 1)
		go func() { late <- spool.Reserve(1) }()
		synctest.Wait()
		close(finish2)
		<-entered3
		synctest.Wait()
		completed := len(before)
		close(finish3)
		for range 3 {
			if e := <-before; e != nil {
				t.Fatal(e)
			}
		}
		if e := <-late; e != nil {
			t.Fatal(e)
		}
		if completed != 3 || calls.Load() != 3 {
			t.Fatalf("writers that predate sample completed=%d, actual probes=%d", completed, calls.Load())
		}
		if err := spool.Reserve(1); err != nil || calls.Load() != 4 {
			t.Fatalf("later call reused an earlier sample: calls=%d err=%v", calls.Load(), err)
		}
		slots[1].Close()
		if err := spool.Reserve(1); err != nil || calls.Load() != 4 {
			t.Fatalf("single active writer could not spend credit: %d %v", calls.Load(), err)
		}
	})
}

func TestOverlappingDownloadsStillReuseCachePublicationCredit(t *testing.T) {
	m := probeManager(t, 1024)
	for range 2 {
		l, e := m.AcquireDownload(t.Context())
		if e != nil {
			t.Fatal(e)
		}
		defer l.Close()
	}
	var calls atomic.Int64
	m.available = func(string) (int64, error) { calls.Add(1); return 1 << 30, nil }
	cache := newProbeLease(t, m, httpcache.StageCacheBody)
	for range 3 {
		if err := cache.Reserve(32); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("publication made %d probes, want one", calls.Load())
	}
}
