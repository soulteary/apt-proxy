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
		m := probeManager(t, 16)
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
