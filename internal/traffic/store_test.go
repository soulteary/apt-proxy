// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package traffic

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type clock struct{ nanos atomic.Int64 }

func (c *clock) set(at time.Time) { c.nanos.Store(at.UnixNano()) }
func (c *clock) now() time.Time   { return time.Unix(0, c.nanos.Load()).UTC() }

var beginning = time.Date(2026, 11, 30, 23, 55, 0, 0, time.UTC)

func startStore(t *testing.T, c *clock, mode, dir string) *Store {
	t.Helper()
	s := newStore(mode, dir, c.now)
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestWindowTotalsCoverageAndExpiry(t *testing.T) {
	var c clock
	c.set(beginning)
	s := startStore(t, &c, "memory", "")
	a, b := Group{"repository", "debian"}, Group{"repository", "proxmox"}
	s.RecordUpstream(a, 10)
	s.RecordResponse(a, Hit, 4)
	s.RecordResponse(a, Miss, 10)
	s.RecordResponse(b, Skip, 3)
	s.RecordUpstream(b, 0)
	s.RecordResponse(b, "unknown", 1)
	if got := s.Report(24 * time.Hour); got.Totals.Requests.Total != 0 || got.Coverage.CoveredSeconds != 0 {
		t.Fatalf("included an open bucket: %+v", got)
	}
	c.set(beginning.Add(6 * time.Minute))
	got := s.Report(24 * time.Hour)
	if !got.To.Equal(beginning.Add(5*time.Minute)) || got.ResolutionSeconds != 300 ||
		got.Totals.UpstreamBytes != 10 || got.Totals.Requests != (Counts{1, 1, 1, 1, 4}) ||
		got.Totals.DownstreamBytes != (Counts{4, 10, 3, 1, 18}) || got.Repositories[0].Group != a ||
		got.Repositories[1].Group != b || got.Coverage.CoveredSeconds != 300 || len(got.Coverage.Gaps) != 1 {
		t.Fatalf("window: %+v, totals %+v", got, got.Totals)
	}
	s.RecordResponse(a, Hit, 9)
	c.set(beginning) // Point-in-time reports must not race reopened buckets.
	s.RecordResponse(a, Hit, 1)
	c.set(beginning.Add(7 * 24 * time.Hour))
	got = s.Report(7 * 24 * time.Hour)
	if got.Window != "7d" || got.Coverage.Status != "complete" || got.Totals.DownstreamBytes.Hit != 14 {
		t.Fatalf("week: %+v", got)
	}
	c.set(beginning.Add(retention + 2*resolution))
	got = s.Report(retention)
	if got.Window != "30d" || got.Coverage.Status != "complete" || got.Coverage.CoveredSeconds != int64(retention/time.Second) ||
		got.Totals.Requests.Total != 0 || len(s.buckets) != 0 {
		t.Fatalf("expired rows or missing idle coverage: %+v", got)
	}
}

func TestConcurrentReadAndRollover(t *testing.T) {
	var c clock
	c.set(beginning)
	s := startStore(t, &c, "memory", "")
	var wg sync.WaitGroup
	g := Group{"repository", "debian"}
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			for j := 0; j < 400; j++ {
				s.RecordResponse(g, Miss, 1)
				if j%20 == 0 {
					s.Report(retention)
				}
			}
		})
	}
	for j := 0; j < 80; j++ {
		c.set(beginning.Add(time.Duration(j) * resolution))
		s.Report(retention)
	}
	wg.Wait()
	c.set(beginning.Add(81 * resolution))
	if got := s.Report(retention).Totals.Requests.Total; got != 8*400 {
		t.Fatalf("lost concurrent responses: %d", got)
	}
}

func TestOffAndMemory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unused")
	for _, mode := range []string{"off", "memory"} {
		s := New(mode, path)
		s.RecordResponse(Group{"metalink", ""}, Hit, 3)
		r := s.Report(retention)
		if r.Persistence.Mode != mode || ((r.Totals == nil) != (mode == "off")) {
			t.Fatalf("%s: %+v", mode, r)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("created unused directory: %v", err)
	}
}

func TestDiskRestoreAtMidnightAndDirectoryOwnership(t *testing.T) {
	dir := t.TempDir()
	var c clock
	c.set(beginning)
	a, b := Group{"repository", "debian"}, Group{"passthrough", ""}
	s := startStore(t, &c, "auto", dir)
	s.RecordResponse(a, Hit, 8)
	peer := startStore(t, &c, "auto", dir)
	peer.RecordResponse(b, Skip, 400)
	if p := peer.Report(retention).Persistence; p.Mode != "memory" || p.Status != "degraded" {
		t.Fatalf("peer should use private memory: %+v", p)
	}
	c.set(beginning.Add(6 * time.Minute))
	s.RecordUpstream(b, 3)
	s.RecordResponse(b, Miss, 3)
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	s.RecordResponse(b, Other, 2)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	c.set(beginning.Add(8 * time.Minute))
	reopened := startStore(t, &c, "auto", dir)
	c.set(beginning.Add(10 * time.Minute))
	r := reopened.Report(retention)
	if len(r.Repositories) != 2 || r.Repositories[0].Group != b || r.Totals.UpstreamBytes != 3 ||
		r.Totals.DownstreamBytes.Total != 13 || r.Coverage.CoveredSeconds != 8*60 ||
		len(r.Coverage.Gaps) != 2 || r.Persistence.LastPersistedAt == nil || r.Persistence.Mode != "disk" {
		t.Fatalf("restart: %+v, totals %+v", r, r.Totals)
	}
}

func TestDiskFullRetainsDirtySnapshotAndConcurrentAdds(t *testing.T) {
	dir := t.TempDir()
	var c clock
	c.set(beginning)
	s := startStore(t, &c, "auto", dir)
	g := Group{"repository", "alpine"}
	s.RecordResponse(g, Hit, 2)
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	s.RecordResponse(g, Hit, 1)
	writeFailed := func(string, shard) error {
		// This record races the checkpoint snapshot, but neither a successful
		// nor an unsuccessful disk write may clear its dirty state.
		s.RecordResponse(g, Hit, 4)
		return syscall.ENOSPC
	}
	if err := s.checkpointWith(writeFailed); !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	c.set(beginning.Add(resolution))
	r := s.Report(retention)
	if r.Persistence.Status != "degraded" || r.Totals.DownstreamBytes.Total != 7 {
		t.Fatalf("degraded report %+v", r)
	}
	d := filepath.Join(dir, dayName(utcDay(beginning.Unix())))
	prev, err := os.ReadFile(d)
	var sh shard
	if err != nil || json.Unmarshal(prev, &sh) != nil || len(sh.Entries) != 1 || sh.Entries[0].Value.Bytes[0] != 2 {
		t.Fatalf("old checkpoint changed: %s, %v", prev, err)
	}
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = startStore(t, &c, "auto", dir)
	if r := s.Report(retention); r.Persistence.Status != "ok" || r.Totals.DownstreamBytes.Total != 7 || r.Totals.Requests.Total != 3 {
		t.Fatalf("retry duplicated or dropped counts: %+v", r)
	}
}

func TestAbruptExitLosesOnlyUncheckpointedCountsAndCoverage(t *testing.T) {
	var c clock
	g := Group{"metalink", ""}
	const crashChild = "APT_PROXY_TEST_TRAFFIC_CRASH_CHILD"
	const crashExit = 23
	if os.Getenv(crashChild) == "1" {
		c.set(beginning)
		s := newStore("auto", ".", c.now)
		s.RecordResponse(g, Skip, 100)
		c.set(beginning.Add(time.Minute))
		if err := s.checkpoint(); err != nil {
			t.Fatal(err)
		}
		s.RecordResponse(g, Skip, 10)
		os.Exit(crashExit) // Skip Close and let the OS release the directory lock.
	}
	dir := t.TempDir()
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAbruptExitLosesOnlyUncheckpointedCountsAndCoverage$")
	child.Dir = dir
	child.Env = append(os.Environ(), crashChild+"=1")
	output, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != crashExit {
		t.Fatalf("writer did not reach simulated crash: %v\n%s", err, output)
	}
	c.set(beginning.Add(3 * time.Minute))
	s := startStore(t, &c, "auto", dir)
	s.RecordResponse(g, Skip, 2)
	c.set(beginning.Add(resolution))
	r := s.Report(retention)
	if r.Persistence.Mode != "disk" || r.Totals.Requests.Total != 2 || r.Totals.DownstreamBytes.Total != 102 ||
		r.Coverage.CoveredSeconds != 180 || len(r.Coverage.Gaps) != 2 {
		t.Fatalf("unexpected restored time/counters: %+v", r)
	}
}

func TestRestoreQuarantinesOnlyTheDamagedDay(t *testing.T) {
	var c clock
	c.set(beginning)
	dir := t.TempDir()
	s := startStore(t, &c, "auto", dir)
	g := Group{"repository", "alpine"}
	s.RecordResponse(g, Hit, 3)
	c.set(beginning.Add(2 * resolution))
	s.RecordResponse(g, Miss, 5)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	damaged := filepath.Join(dir, dayName(utcDay(beginning.Unix())))
	if err := os.WriteFile(damaged, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	s = startStore(t, &c, "auto", dir)
	c.set(beginning.Add(3 * resolution))
	r := s.Report(24 * time.Hour)
	if r.Totals.DownstreamBytes.Total != 5 || r.Coverage.CoveredSeconds != 10*60 || r.Persistence.Mode != "disk" {
		t.Fatalf("corrupt shard disturbed good day: %+v", r)
	}
	if _, err := os.Stat(damaged + ".bad"); err != nil {
		t.Fatal(err)
	}
}

func TestIdleRetentionAndAncientFileEviction(t *testing.T) {
	var c clock
	c.set(beginning)
	dir := t.TempDir()
	foreign := filepath.Join(dir, "other.json")
	if err := os.WriteFile(foreign, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	interrupted := filepath.Join(dir, ".traffic-checkpoint-12345")
	if err := os.WriteFile(interrupted, []byte("interrupted"), 0600); err != nil {
		t.Fatal(err)
	}
	s := startStore(t, &c, "auto", dir)
	if _, err := os.Stat(interrupted); !os.IsNotExist(err) {
		t.Fatalf("interrupted checkpoint survived startup: %v", err)
	}
	s.RecordResponse(Group{"repository", "a"}, Miss, 5)
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, dayName(utcDay(beginning.Unix())))
	if err := os.WriteFile(old+".bad", []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	// Leave an uncheckpointed old day past retention. Eviction must release
	// its dirty entry too, even if no reports or requests occurred meanwhile.
	s.RecordResponse(Group{"repository", "a"}, Miss, 2)
	c.set(beginning.Add(retention + 48*time.Hour))
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("obsolete shard retained: %v", err)
	}
	if _, err := os.Stat(old + ".bad"); !os.IsNotExist(err) {
		t.Fatalf("obsolete quarantine retained: %v", err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatal(err)
	}
	r := s.Report(retention)
	if r.Coverage.Status != "complete" || r.Totals.Requests.Total != 0 {
		t.Fatalf("idle retention: %+v", r)
	}
}

func TestCheckpointFailureDuringRealFileReplacement(t *testing.T) {
	var c clock
	c.set(beginning)
	dir := t.TempDir()
	s := startStore(t, &c, "auto", dir)
	g := Group{"repository", "x"}
	s.RecordResponse(g, Hit, 4)
	path := filepath.Join(dir, dayName(utcDay(beginning.Unix())))
	// Simulate an unavailable destination without relying on filesystem permissions.
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.checkpoint(); err == nil {
		t.Fatal("replaced a directory with a shard")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	sh := shard{Day: utcDay(beginning.Unix()), Version: 1, Saved: beginning}
	sh.Entries = []entry{
		{At: beginning.Unix(), Group: Group{"repository", "x"}},
		{At: beginning.Unix(), Group: Group{"repository", "a"}},
		{At: beginning.Unix(), Group: Group{"metalink", ""}},
		{At: beginning.Unix() - step, Group: Group{"metalink", ""}},
	}
	if err := writeShard(dir, sh); err != nil {
		t.Fatal(err)
	}
	if err := writeShard(filepath.Join(dir, "absent"), sh); err == nil {
		t.Fatal("created shard without directory")
	}
	sh.Saved = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := writeShard(dir, sh); err == nil {
		t.Fatal("failed to reject unencodable timestamp")
	}
}

func TestUnsupportedOrUnreadableHistoryUsesMemory(t *testing.T) {
	var c clock
	c.set(beginning)
	path := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if s := startStore(t, &c, "auto", path); s.persistence.Status != "degraded" {
		t.Fatal(s.persistence)
	}
	dir := t.TempDir()
	path = filepath.Join(dir, dayName(utcDay(beginning.Unix())))
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if s := startStore(t, &c, "auto", dir); s.persistence.Status != "degraded" {
		t.Fatal(s.persistence)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"saved":"future schema timestamp","version":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	s := startStore(t, &c, "auto", dir)
	if p := s.Report(retention).Persistence; p.Mode != "memory" || p.Status != "degraded" {
		t.Fatal(p)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != `{"saved":"future schema timestamp","version":2}` {
		t.Fatalf("incompatible history overwritten: %s %v", got, err)
	}
	if err := os.WriteFile(path, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	// A failed quarantine must not let the writer overwrite a damaged shard.
	if err := os.Mkdir(path+".bad", 0700); err != nil {
		t.Fatal(err)
	}
	s = startStore(t, &c, "auto", dir)
	if p := s.Report(retention).Persistence; p.Mode != "memory" || p.Status != "degraded" {
		t.Fatal(p)
	}
}

func TestShardValidationAndPartialDayRestoration(t *testing.T) {
	var c clock
	c.set(beginning)
	day := utcDay(beginning.Unix())
	valid := shard{Day: day, Saved: beginning, Version: 1}
	for _, sh := range []shard{
		{}, {Day: day, Saved: beginning, Coverage: []Interval{{beginning.Add(time.Hour), beginning}}},
		{Day: day, Saved: beginning, Entries: []entry{{At: day + 1, Group: Group{"repository", "a"}}}},
	} {
		if sh.validate(day) == nil {
			t.Fatal("accepted invalid shard", sh)
		}
	}
	dir := t.TempDir()
	valid.Entries = []entry{{At: day, Group: Group{"repository", "a"}}}
	if err := writeShard(dir, valid); err != nil {
		t.Fatal(err)
	}
	c.set(beginning.Add(retention))
	s := startStore(t, &c, "auto", dir)
	if got := s.Report(retention); len(got.Repositories) != 0 || got.Coverage.Status != "partial" {
		t.Fatalf("included expired portion of first day %+v", got)
	}
	if err := s.pruneFiles(day, day+int64(retention/time.Second)); err != nil {
		t.Fatal(err)
	}
	w := &Store{dir: filepath.Join(dir, "missing")}
	if err := w.pruneFiles(day, day+int64(retention/time.Second)); err == nil {
		t.Fatal("pruned an unavailable directory")
	}
}

func TestClockRollbackPreservesLastCheckpoint(t *testing.T) {
	var c clock
	c.set(beginning)
	dir := t.TempDir()
	s := startStore(t, &c, "auto", dir)
	g := Group{"repository", "debian"}
	c.set(beginning.Add(2 * time.Minute))
	s.RecordResponse(g, Hit, 50)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, dayName(utcDay(beginning.Unix())))
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c.set(beginning)
	rolled := startStore(t, &c, "auto", dir)
	if got := rolled.Report(retention).Persistence; got.Mode != "memory" || got.Status != "degraded" {
		t.Fatalf("expected volatile fallback while clock is behind: %+v", got)
	}
	rolled.RecordResponse(g, Other, 200)
	if err := rolled.Close(); err != nil {
		t.Fatal(err)
	}
	if saved, err := os.ReadFile(path); err != nil || string(saved) != string(original) {
		t.Fatalf("rollback changed the existing shard: %v", err)
	}
	c.set(beginning.Add(resolution))
	resumed := startStore(t, &c, "auto", dir)
	r := resumed.Report(retention)
	if r.Persistence.Mode != "disk" || r.Totals.DownstreamBytes.Total != 50 {
		t.Fatalf("did not recover original statistics: %+v", r)
	}
}

func TestClockRollbackAcrossUTCDayDoesNotOverwriteUnloadedHistory(t *testing.T) {
	var c clock
	c.set(beginning.Add(6 * time.Minute))
	dir := t.TempDir()
	first := startStore(t, &c, "auto", dir)
	g := Group{"repository", "debian"}
	first.RecordResponse(g, Hit, 1)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	c.set(beginning)
	rolled := startStore(t, &c, "auto", dir)
	if r := rolled.Report(retention); r.Persistence.Status != "degraded" || r.Persistence.Mode != "memory" {
		t.Fatal("disk writer acquired while a later UTC day's shard existed", r)
	}
	c.set(beginning.Add(10 * time.Minute))
	resumed := startStore(t, &c, "auto", dir)
	if r := resumed.Report(retention); r.Totals.Requests.Hit != 1 || r.Persistence.Mode != "disk" {
		t.Fatal("future day lost after clock caught up", r)
	}
}
