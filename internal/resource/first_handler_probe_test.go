package resource

import (
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

func TestIndependentFirstHandlerSample(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := probeManager(t, 1024)
		m.cfg.CacheStagingDir = filepath.Join(m.cfg.DiskDirs[0], "staging")
		entered, resume := make(chan struct{}), make(chan struct{})
		m.available = func(p string) (int64, error) {
			if p == m.cfg.CacheStagingDir {
				close(entered)
				<-resume
			}
			return m.cfg.MinFreeBytes + 1<<20, nil
		}
		existing := newProbeLease(t, m, httpcache.StageCacheBody)
		first := newProbeLease(t, m, httpcache.StageHandlerBody)
		serial := make(chan error, 1)
		go func() { serial <- existing.Reserve(64) }()
		<-entered
		if e := first.Reserve(128); e != nil {
			t.Fatal(e)
		}
		if m.disk.spool.credit != 0 || m.disk.cache.credit != 0 || m.Stats().TemporaryBytes != 128 {
			t.Fatal("unbacked first-write credit", m.Stats())
		}
		close(resume)
		if e := <-serial; e != nil {
			t.Fatal(e)
		}
		if got := m.disk.cache.credit; got != 1024-128-64 {
			t.Fatalf("overlapping grant not subtracted, credit=%d", got)
		}
	})
}

func TestDetachedFirstSampleCannotRestoreAfterLowWater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := probeManager(t, 1024)
		m.cfg.CacheStagingDir = filepath.Join(m.cfg.DiskDirs[0], "staging")
		cache := newProbeLease(t, m, httpcache.StageCacheBody)
		handler := newProbeLease(t, m, httpcache.StageHandlerBody)
		headEnter, handlerEnter := make(chan struct{}), make(chan struct{})
		headDone, handlerDone := make(chan struct{}), make(chan struct{})
		var spoolCalls atomic.Int64
		m.available = func(p string) (int64, error) {
			if p == m.cfg.CacheStagingDir {
				close(headEnter)
				<-headDone
				return m.cfg.MinFreeBytes, nil
			}
			if spoolCalls.Add(1) == 1 {
				close(handlerEnter)
				<-handlerDone
				return m.cfg.MinFreeBytes + 1<<20, nil
			}
			return m.cfg.MinFreeBytes, nil
		}
		cacheResult, handlerResult := make(chan error, 1), make(chan error, 1)
		go func() { cacheResult <- cache.Reserve(64) }()
		<-headEnter
		go func() { handlerResult <- handler.Reserve(128) }()
		<-handlerEnter
		close(headDone)
		if !errors.Is(<-cacheResult, ErrAdmission) {
			t.Fatal("accepted low-space cache reserve")
		}
		close(handlerDone)
		if !errors.Is(<-handlerResult, ErrAdmission) {
			t.Fatal("restored stale allowance")
		}
		if m.Stats().TemporaryBytes != 0 || spoolCalls.Load() != 2 {
			t.Fatalf("used=%d calls=%d", m.Stats().TemporaryBytes, spoolCalls.Load())
		}
	})
}

func TestConcurrentFirstSamplesRetainDiskGrantsAcrossInlineRefund(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := probeManager(t, 1024)
		m.cfg.CacheStagingDir = filepath.Join(m.cfg.DiskDirs[0], "staging")
		cache := newProbeLease(t, m, httpcache.StageCacheBody)
		first := newProbeLease(t, m, httpcache.StageHandlerBody)
		other := newProbeLease(t, m, httpcache.StageHandlerBody)
		mem := newProbeLease(t, m, StageS3Inline)
		if err := mem.Reserve(100); err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		waiting, resume := make(chan struct{}), make(chan struct{})
		var cacheCalls, spoolCalls atomic.Int64
		m.available = func(dir string) (int64, error) {
			if dir == m.cfg.CacheStagingDir {
				if cacheCalls.Add(1) == 1 {
					close(entered)
					<-release
				}
			} else if spoolCalls.Add(1) == 1 {
				close(waiting)
				<-resume
				return m.cfg.MinFreeBytes + 300, nil
			}
			return m.cfg.MinFreeBytes + 4096, nil
		}
		cacheResult, firstResult := make(chan error, 1), make(chan error, 1)
		go func() { cacheResult <- cache.Reserve(1) }()
		<-entered
		go func() { firstResult <- first.Reserve(150) }()
		<-waiting // old headroom sees 100 bytes already reserved
		mem.Release(100)
		if err := other.Reserve(80); err != nil {
			t.Fatal(err)
		}
		close(resume)
		// The first sample must cover the initial 100, later 80 and own 150.
		// max(start total=100,end total=80) loses the intervening disk grant.
		err := <-firstResult
		remaining := m.Stats().TemporaryBytes
		close(release)
		cacheErr := <-cacheResult
		if !errors.Is(err, ErrAdmission) {
			t.Fatalf("earlier sample granted 150 after an intervening 80-byte disk grant: %v", err)
		}
		if remaining != 80 {
			t.Fatalf("reserved %d bytes after failure, want 80", remaining)
		}
		if cacheErr != nil {
			t.Fatal(cacheErr)
		}
	})
}

func TestConcurrentFirstSamplesDoNotSpendBeyondBatchWithoutAnotherMeasurement(t *testing.T) {
	const size = 600
	synctest.Test(t, func(t *testing.T) {
		m := probeManager(t, 1024)
		m.cfg.CacheStagingDir = filepath.Join(m.cfg.DiskDirs[0], "staging")
		cache := newProbeLease(t, m, httpcache.StageCacheBody)
		first := newProbeLease(t, m, httpcache.StageHandlerBody)
		second := newProbeLease(t, m, httpcache.StageHandlerBody)
		cacheStarted, cacheFinish := make(chan struct{}), make(chan struct{})
		firstStarted, firstFinish := make(chan struct{}), make(chan struct{})
		secondStarted, secondFinish := make(chan struct{}), make(chan struct{})
		var cacheCalls, spoolCalls atomic.Int64
		m.available = func(dir string) (int64, error) {
			if dir == m.cfg.CacheStagingDir {
				if cacheCalls.Add(1) == 1 {
					close(cacheStarted)
					<-cacheFinish
				}
			} else {
				switch spoolCalls.Add(1) {
				case 1:
					close(firstStarted)
					<-firstFinish
				case 2:
					close(secondStarted)
					<-secondFinish
				}
			}
			return m.cfg.MinFreeBytes + 4096, nil
		}
		cacheResult, firstResult, secondResult := make(chan error, 1), make(chan error, 1), make(chan error, 1)
		go func() { cacheResult <- cache.Reserve(1) }()
		<-cacheStarted
		go func() { firstResult <- first.Reserve(size) }()
		<-firstStarted
		go func() { secondResult <- second.Reserve(size) }()
		<-secondStarted
		// All three measurements overlap before either first write is admitted.
		close(firstFinish)
		err1 := <-firstResult
		close(secondFinish)
		synctest.Wait()
		close(cacheFinish)
		err2 := <-secondResult
		calls := spoolCalls.Load()
		errCache := <-cacheResult
		if err1 != nil || err2 != nil || errCache != nil {
			t.Fatal(err1, err2, errCache)
		}
		if calls < 3 || cacheCalls.Load() != 1 {
			t.Fatalf("two first writes of %d bytes each spent the same 1024-byte batch: spool probes=%d, cache probes=%d", size, calls, cacheCalls.Load())
		}
	})
}

func TestOversizedFirstWriteRequiresANewMeasurementWhenAnotherGrantIsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := probeManager(t, 1024)
		m.cfg.CacheStagingDir = filepath.Join(m.cfg.DiskDirs[0], "staging")
		cache := newProbeLease(t, m, httpcache.StageCacheBody)
		handler := newProbeLease(t, m, httpcache.StageHandlerBody)
		entered, resume := make(chan struct{}), make(chan struct{})
		var spoolCalls atomic.Int64
		m.available = func(dir string) (int64, error) {
			if dir == m.cfg.CacheStagingDir {
				close(entered)
				<-resume
			} else {
				spoolCalls.Add(1)
			}
			return m.cfg.MinFreeBytes + 8192, nil
		}
		cacheResult, handlerResult := make(chan error, 1), make(chan error, 1)
		go func() { cacheResult <- cache.Reserve(1) }()
		<-entered
		go func() { handlerResult <- handler.Reserve(1500) }()
		synctest.Wait()
		usedBefore := m.Stats().TemporaryBytes
		close(resume)
		cacheErr, handlerErr := <-cacheResult, <-handlerResult
		if usedBefore != 0 || cacheErr != nil || handlerErr != nil || spoolCalls.Load() != 2 {
			t.Fatalf("reserved before regular probe returned=%d, cache=%v handler=%v handler probes=%d", usedBefore, cacheErr, handlerErr, spoolCalls.Load())
		}
	})
}
