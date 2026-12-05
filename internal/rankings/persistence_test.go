//go:build unix

// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

type diskClock struct{ value atomic.Int64 }

func (c *diskClock) set(v time.Time) { c.value.Store(v.UnixNano()) }
func (c *diskClock) now() time.Time  { return time.Unix(0, c.value.Load()).UTC() }

var epochStart = time.Date(2026, time.January, 10, 3, 0, 0, 0, time.UTC)

const clientFixture = "00112233445566778899aabbccddeeff"

func openDiskTest(t *testing.T, c *diskClock, dir, policy string, pkg, client bool) *Store {
	t.Helper()
	s, err := openStore(pkg, client, dir, policy, c.now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestRankingAbsoluteCheckpointAndRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	var c diskClock
	c.set(epochStart)
	s := openDiskTest(t, &c, dir, "peer", true, true)
	key := s.ClientKey()
	if key == ([32]byte{}) {
		t.Fatal("missing client key")
	}
	s.Add(Packages, "repo/a", 31)
	s.Add(Clients, clientFixture, 31)
	c.set(epochStart.Add(7 * time.Minute))
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	s.Add(Packages, "repo/a", 19)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	c.set(epochStart.Add(20 * time.Minute))
	s = openDiskTest(t, &c, dir, "peer", true, true)
	if got, err := ReadClientKey(dir); err != nil || got != key || s.ClientKey() != key {
		t.Fatal("restart changed key", err)
	}
	s.Add(Packages, "repo/a", 17)
	s.Add(Clients, clientFixture, 17)
	c.set(epochStart.Add(time.Hour))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openDiskTest(t, &c, dir, "peer", true, true)
	p := s.Report(Packages, Requests, 24*time.Hour, 10)
	cl := s.Report(Clients, Bytes, 24*time.Hour, 10)
	if len(p.Rows) != 1 || p.Rows[0].Requests.Lower != 3 || p.Rows[0].Bytes.Lower != 67 || p.Coverage.CoveredSeconds != 47*60 {
		t.Fatalf("package counts after two restarts: %+v", p)
	}
	if len(cl.Rows) != 1 || cl.Rows[0].Requests.Lower != 2 || cl.Rows[0].Bytes.Lower != 48 {
		t.Fatalf("client counts after two restarts: %+v", cl)
	}
	b, err := os.ReadFile(filepath.Join(dir, hourName(Clients, epochStart.Unix())))
	if err != nil || bytes.Contains(b, []byte(clientFixture)) {
		t.Fatal("client identifiers must be encoded as 16 bytes", err)
	}
	info, err := os.Stat(filepath.Join(dir, clientKeyFile))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("client key is not private", err)
	}
}

func TestRankingPrivateOwnershipPolicyAndClear(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	var c diskClock
	c.set(epochStart)
	s := openDiskTest(t, &c, dir, "peer", true, true)
	old := s.ClientKey()
	s.Add(Clients, clientFixture, 10)
	s.Add(Packages, "r/p", 10)
	c.set(epochStart.Add(time.Hour))
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	other, err := openStore(true, true, dir, "new", c.now)
	if err == nil || other.Persistence() != "degraded" || other.ClientKey() == old || len(other.Report(Packages, Requests, 24*time.Hour, 10).Rows) != 0 {
		t.Fatal("second process reused private history", err)
	}
	if err := ClearClients(dir); err == nil {
		t.Fatal("cleared data while writer owns the directory")
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openDiskTest(t, &c, dir, "trusted-proxy", true, true)
	if s.ClientKey() == old || len(s.Report(Clients, Requests, 24*time.Hour, 10).Rows) != 0 || len(s.Report(Packages, Requests, 24*time.Hour, 10).Rows) != 1 {
		t.Fatal("policy change did not isolate client epoch")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ClearClients(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadClientKey(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("client key survived clear", err)
	}
	s = openDiskTest(t, &c, dir, "trusted-proxy", true, false)
	if len(s.Report(Packages, Requests, 24*time.Hour, 10).Rows) != 1 {
		t.Fatal("clear removed packages")
	}
	if _, err := ReadClientKey(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("disabled clients created key", err)
	}
}

func TestRankingQuotaIncludesAtomicReplacement(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	var c diskClock
	c.set(epochStart)
	s := openDiskTest(t, &c, dir, "", true, false)
	s.Add(Packages, "r/p", 30)
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, hourName(Packages, epochStart.Unix()))
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	used, err := s.disk.folder.bytes()
	if err != nil {
		t.Fatal(err)
	}
	pressure := filepath.Join(dir, "reserved")
	if err := os.WriteFile(pressure, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(pressure, diskLimit-used-int64(len(before))+1); err != nil {
		t.Fatal(err)
	}
	s.Add(Packages, "r/p", 4)
	if err := s.checkpoint(); err == nil || s.Persistence() != "degraded" {
		t.Fatal("quota was ignored")
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(before, got) {
		t.Fatal("failed checkpoint replaced previous data", err)
	}
	if err := os.Remove(pressure); err != nil {
		t.Fatal(err)
	}
	if err := s.checkpoint(); err != nil || s.Persistence() != "disk" {
		t.Fatal("checkpoint did not retry", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	c.set(epochStart.Add(time.Hour))
	s = openDiskTest(t, &c, dir, "", true, false)
	r := s.Report(Packages, Requests, 24*time.Hour, 10)
	if len(r.Rows) != 1 || r.Rows[0].Bytes.Lower != 34 || r.Rows[0].Requests.Lower != 2 {
		t.Fatal("retry lost or doubled data", r)
	}
}

func TestRankingRetentionAndCorruption(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	var c diskClock
	c.set(epochStart)
	s := openDiskTest(t, &c, dir, "peer", true, true)
	s.Add(Packages, "too-old", 1)
	c.set(epochStart.Add(time.Hour))
	s.Add(Packages, "first", 4)
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	c.set(epochStart.Add(721 * time.Hour))
	s.Add(Packages, "current", 6)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{hourName(Packages, epochStart.Unix()), hourName(Clients, epochStart.Unix())} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("expired hour survived", name, err)
		}
	}
	for _, name := range []string{tempPrefix + "interrupted", hourName(Clients, epochStart.Unix()) + ".bad"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("interrupted"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	bad := filepath.Join(dir, hourName(Clients, epochStart.Add(time.Hour).Unix()))
	if err := os.WriteFile(bad, []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	s = openDiskTest(t, &c, dir, "peer", true, true)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var p, cl int
	for _, e := range entries {
		k, _, ok := parseHour(e.Name())
		if ok && k == Packages {
			p++
		}
		if ok && k == Clients {
			cl++
		}
		if strings.HasPrefix(e.Name(), tempPrefix) || strings.HasSuffix(e.Name(), ".bad") {
			t.Error("orphan", e.Name())
		}
	}
	if p != 721 || cl != 720 {
		t.Fatalf("persisted hours packages=%d clients=%d", p, cl)
	}
	r := s.Report(Packages, Requests, retention, 10)
	if len(r.Rows) != 1 || r.Rows[0].Key != "first" || r.Coverage.CoveredSeconds != int64(retention/time.Second) {
		t.Fatal("wrong 720 closed hours", r)
	}
	r = s.Report(Clients, Requests, retention, 10)
	if r.Coverage.CoveredSeconds != int64(retention/time.Second)-3600 {
		t.Fatal("corruption did not leave one uncovered hour", r)
	}
}

func TestRankingMaxEncodedHistoryFitsDiskBudget(t *testing.T) {
	for _, kind := range []Kind{Packages, Clients} {
		h := hourSnapshot{At: epochStart.Unix(), Covered: time.Hour}
		for i := 0; i < capacity; i++ {
			k := fmt.Sprintf("%03d%s", i, strings.Repeat("x", MaxPackageKey-3))
			if kind == Clients {
				k = fmt.Sprintf("%032x", i)
			}
			e := entry{k, 30}
			h.Requests.Entries = append(h.Requests.Entries, e)
			h.Bytes.Entries = append(h.Bytes.Entries, e)
		}
		h.Requests.Total = capacity * 30
		h.Bytes.Total = h.Requests.Total
		wire, err := encodeHour(kind, h, epochStart.Add(time.Hour), [16]byte{})
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := decodeHour(wire, kind, h.At, [16]byte{})
		if err != nil || len(got.Requests.Entries) != capacity {
			t.Fatal("max-sized round trip", err)
		}
		budget := 40 << 20
		if kind == Clients {
			budget = 6 << 20
		}
		if len(wire)*722 > budget {
			t.Fatalf("%s worst-case encoding exceeds %d bytes", kind, budget)
		}
	}
}

func TestRankingCrashLosesOnlyUncheckpointedUpdates(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	var c diskClock
	c.set(epochStart)
	s, err := openStore(true, false, dir, "", c.now)
	if err != nil {
		t.Fatal(err)
	}
	s.Add(Packages, "pkg", 22)
	c.set(epochStart.Add(3 * time.Minute))
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	s.Add(Packages, "pkg", 90)
	// Release the process's OS resources without executing its final checkpoint.
	close(s.disk.stop)
	<-s.disk.done
	if err := errors.Join(s.disk.lock.Close(), s.disk.folder.close()); err != nil {
		t.Fatal(err)
	}
	c.set(epochStart.Add(15 * time.Minute))
	s = openDiskTest(t, &c, dir, "", true, false)
	c.set(epochStart.Add(time.Hour))
	r := s.Report(Packages, Requests, 24*time.Hour, 10)
	if len(r.Rows) != 1 || r.Rows[0].Bytes.Lower != 22 || r.Rows[0].Requests.Lower != 1 || r.Coverage.CoveredSeconds != 48*60 {
		t.Fatal("crash recovery", r)
	}
}

func TestRankingClockRollbackPreservesShards(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	var c diskClock
	c.set(epochStart.Add(35 * time.Minute))
	s := openDiskTest(t, &c, dir, "peer", true, true)
	s.Add(Packages, "pkg", 11)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, earlier := range []time.Time{epochStart, epochStart.Add(-time.Hour)} {
		c.set(earlier)
		m, err := openStore(true, true, dir, "peer", c.now)
		if err == nil || m.Persistence() != "degraded" {
			t.Fatal("clock rollback enabled disk writer")
		}
		m.Add(Packages, "pkg", 100)
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
	}
	c.set(epochStart.Add(time.Hour))
	s = openDiskTest(t, &c, dir, "peer", true, true)
	r := s.Report(Packages, Requests, 24*time.Hour, 10)
	if len(r.Rows) != 1 || r.Rows[0].Bytes.Lower != 11 || r.Rows[0].Requests.Lower != 1 {
		t.Fatal("rollback touched original history", r)
	}
}

func TestRankingKeyLossAndDisabledStartup(t *testing.T) {
	var c diskClock
	c.set(epochStart)
	dir := filepath.Join(t.TempDir(), "rankings")
	m := openDiskTest(t, &c, dir, "", false, false)
	if m.Persistence() != "memory" {
		t.Fatal("disabled store opened disk")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("disabled startup created files", err)
	}
	s := openDiskTest(t, &c, dir, "peer", true, true)
	key := s.ClientKey()
	s.Add(Packages, "pkg", 55)
	s.Add(Clients, clientFixture, 55)
	c.set(epochStart.Add(time.Hour))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, clientKeyFile)
	if err := os.Chmod(keyPath, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadClientKey(dir); err == nil {
		t.Fatal("accepted readable client key")
	}
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	s = openDiskTest(t, &c, dir, "peer", true, true)
	if s.ClientKey() == key || len(s.Report(Clients, Requests, retention, 10).Rows) != 0 || len(s.Report(Packages, Bytes, retention, 10).Rows) != 1 {
		t.Fatal("missing key mixed identities")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	openDiskTest(t, &c, dir, "", false, false)
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Name() != lockFile {
			t.Fatalf("disabled feature retained %s", f.Name())
		}
	}
}

func TestRankingConcurrentCheckpointsKeepAbsoluteCounts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	var c diskClock
	c.set(epochStart)
	s := openDiskTest(t, &c, dir, "", true, false)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			<-start
			for range 32 {
				s.Add(Packages, "pkg", 2)
			}
		})
	}
	for range 2 {
		workers.Go(func() {
			<-start
			for range 4 {
				if err := s.checkpoint(); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	close(start)
	workers.Wait()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	c.set(epochStart.Add(time.Hour))
	s = openDiskTest(t, &c, dir, "", true, false)
	r := s.Report(Packages, Requests, retention, 10)
	if len(r.Rows) != 1 || r.Rows[0].Requests.Lower != 256 || r.Rows[0].Bytes.Lower != 512 {
		t.Fatal("concurrent checkpoints changed totals", r)
	}
}

func TestRankingsDiskMemoryDiskStartsNewClientEpoch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	var c diskClock
	c.set(epochStart)
	disk := openDiskTest(t, &c, dir, "peer", true, true)
	oldKey := disk.ClientKey()
	disk.Add(Packages, "pkg", 2)
	disk.Add(Clients, clientFixture, 2)
	c.set(epochStart.Add(time.Hour))
	if err := disk.Close(); err != nil {
		t.Fatal(err)
	}
	memory, err := openMemory(true, true, dir, c.now)
	if err != nil || memory.Persistence() != "memory" || memory.ClientKey() == oldKey {
		t.Fatalf("memory epoch: persistence=%s err=%v", memory.Persistence(), err)
	}
	memory.Add(Packages, "pkg", 1024)
	memory.Add(Clients, clientFixture, 1024)
	if err := memory.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadClientKey(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("durable client identity survived a switch to memory", err)
	}
	c.set(epochStart.Add(3 * time.Hour))
	disk = openDiskTest(t, &c, dir, "peer", true, true)
	newKey := disk.ClientKey()
	if newKey == oldKey || newKey == memory.ClientKey() {
		t.Fatal("resuming disk reused an old client identity")
	}
	disk.Add(Packages, "pkg", 3)
	disk.Add(Clients, clientFixture, 3)
	c.set(epochStart.Add(4 * time.Hour))
	p := disk.Report(Packages, Requests, retention, 10)
	if len(p.Rows) != 1 || p.Rows[0].Bytes.Lower != 5 || p.Rows[0].Requests.Lower != 2 || p.Coverage.CoveredSeconds != 2*3600 {
		t.Fatalf("package history did not preserve the gap: %+v", p)
	}
	cl := disk.Report(Clients, Requests, retention, 10)
	if len(cl.Rows) != 1 || cl.Rows[0].Bytes.Lower != 3 || cl.Rows[0].Requests.Lower != 1 || cl.Coverage.CoveredSeconds != 3600 {
		t.Fatalf("client history spans two epochs: %+v", cl)
	}
}

func TestRankingsMemoryRespectsActiveOwnerAndDisabledPackages(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	m, err := OpenMemory(true, true, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("memory startup created statistics directory", err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	var c diskClock
	c.set(epochStart)
	disk := openDiskTest(t, &c, dir, "peer", true, true)
	owner := disk.ClientKey()
	disk.Add(Packages, "pkg", 9)
	c.set(epochStart.Add(time.Hour))
	if err := disk.checkpoint(); err != nil {
		t.Fatal(err)
	}
	m, err = OpenMemory(false, true, dir)
	if err == nil || m.Persistence() != "degraded" || m.ClientKey() == owner {
		t.Fatal("memory transition ignored active writer")
	}
	if got, err := ReadClientKey(dir); err != nil || got != owner {
		t.Fatal("memory mode removed another writer's key", err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := disk.Close(); err != nil {
		t.Fatal(err)
	}
	m, err = OpenMemory(false, true, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Name() != lockFile {
			t.Fatalf("memory transition retained disabled package files or client data: %s", f.Name())
		}
	}
}

// The default statistics directory lives inside the package cache volume. Test
// both storage scans and Purge so the cache cannot adopt or remove rank files.
func TestRankingFilesSurvivePackageCachePurge(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".apt-proxy-stats", "rankings")
	var c diskClock
	c.set(epochStart)
	ranks := openDiskTest(t, &c, dir, "peer", true, true)
	key := ranks.ClientKey()
	ranks.Add(Packages, "pkg", 9)
	ranks.Add(Clients, clientFixture, 9)
	c.set(epochStart.Add(time.Hour))
	if err := ranks.Close(); err != nil {
		t.Fatal(err)
	}
	cache, err := httpcache.NewDiskCacheWithConfig(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	obj := httpcache.NewResourceBytes(http.StatusOK, []byte("hello"), http.Header{"Content-Length": {"5"}})
	if err := cache.Store(obj, "GET:http://mirror.example/package.deb"); err != nil {
		t.Fatal(err)
	}
	_ = obj.Close()
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	cache, err = httpcache.NewDiskCacheWithConfig(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	if n := cache.Stats().ItemCount; n != 1 {
		t.Fatalf("cache indexed %d items, want one package", n)
	}
	if err := cache.Purge(); err != nil {
		t.Fatal(err)
	}
	if n := cache.Stats().ItemCount; n != 0 {
		t.Fatalf("purge left %d package objects", n)
	}
	ranks = openDiskTest(t, &c, dir, "peer", true, true)
	if ranks.ClientKey() != key {
		t.Fatal("purge changed client key")
	}
	for _, kind := range []Kind{Packages, Clients} {
		report := ranks.Report(kind, Requests, retention, 10)
		if len(report.Rows) != 1 || report.Rows[0].Requests.Lower != 1 || report.Rows[0].Bytes.Lower != 9 {
			t.Fatalf("purge changed %s history: %+v", kind, report)
		}
	}
}

func TestRankingDowngradePreservesFutureFiles(t *testing.T) {
	for _, target := range []string{"hour", "key"} {
		t.Run(target, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "rankings")
			var c diskClock
			c.set(epochStart)
			s := openDiskTest(t, &c, dir, "peer", true, true)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			name := clientKeyFile
			future := append([]byte("ARK2"), make([]byte, 128)...)
			if target == "hour" {
				name = hourName(Packages, epochStart.Unix())
				future = append([]byte("ARH2"), make([]byte, maxShardBytes+8)...)
			}
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, future, 0600); err != nil {
				t.Fatal(err)
			}
			fallback, err := openStore(true, true, dir, "peer", c.now)
			defer func() { _ = fallback.Close() }()
			if err == nil || fallback.Persistence() != "degraded" {
				t.Fatal("downgrade did not release directory")
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, future) {
				t.Fatal("downgrade replaced newer file", err)
			}
		})
	}
}

func TestRankingRestoreValidatesResidualsAndTotal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sketch summary
		valid  bool
	}{
		{"missing_residuals", summary{Total: 1}, false},
		{"wrong_decrement", summary{Decrement: 2, Total: capacity + 1}, false},
		{"all_weights_reduced", summary{Decrement: 1, Total: capacity + 1}, true},
		{"saturated", summary{Decrement: ^uint64(0), Total: ^uint64(0)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := hourSnapshot{At: epochStart.Unix(), Requests: tc.sketch}
			sealed, err := encodeHour(Packages, h, epochStart, [16]byte{})
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = decodeHour(sealed, Packages, h.At, [16]byte{})
			if (err == nil) != tc.valid {
				t.Fatalf("decoded valid=%t err=%v", err == nil, err)
			}
		})
	}
}

func TestRankingMemoryExpiresDormantPackageHours(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	var c diskClock
	c.set(epochStart)
	disk := openDiskTest(t, &c, dir, "", true, false)
	disk.Add(Packages, "pkg", 5)
	c.set(epochStart.Add(time.Hour))
	if err := disk.Close(); err != nil {
		t.Fatal(err)
	}
	earliest := filepath.Join(dir, hourName(Packages, epochStart.Unix()))
	expired := filepath.Join(dir, hourName(Packages, epochStart.Add(-retention).Unix()))
	if err := os.WriteFile(expired, []byte("expired"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := openMemory(true, true, dir, c.now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if _, err := os.Stat(expired); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("memory startup retained expired package hour", err)
	}
	if _, err := os.Stat(earliest); err != nil {
		t.Fatal("premature expiry", err)
	}
	c.set(epochStart.Add(retention + time.Hour))
	m.expireMemory()
	if _, err := os.Stat(earliest); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("idle memory mode retained expired disk history", err)
	}
	if _, err := os.Stat(filepath.Join(dir, hourName(Packages, epochStart.Add(time.Hour).Unix()))); err != nil {
		t.Fatal("removed oldest in-window hour", err)
	}
}

func TestRankingCheckpointsOnUTCMinute(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(15 * time.Second)
		s, err := Open(true, false, dir, "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		}()
		s.Add(Packages, "pkg", 7)
		synctest.Wait()
		file := filepath.Join(dir, hourName(Packages, time.Now().Truncate(time.Hour).Unix()))
		time.Sleep(44 * time.Second)
		if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("checkpoint outside minute boundary", err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if _, err := os.Stat(file); err != nil {
			t.Fatal("missing checkpoint at next UTC minute", err)
		}
	})
}

func TestOpenRankingDirRequiresDirectoryDescriptor(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, link} {
		if d, err := openRankingDir(path); err == nil {
			_ = d.close()
			t.Errorf("accepted %s", path)
		}
	}
	if d, err := openRankingDir(dir); err != nil {
		t.Fatal(err)
	} else {
		_ = d.close()
	}
}

// A checkpoint beginning just before UTC rollover must publish a single
// cut of the counters even if disk I/O runs into the following hour.
func TestRankingCheckpointUsesOneCutForBothBoards(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	var c diskClock
	c.set(epochStart)
	s := openDiskTest(t, &c, dir, "peer", true, true)
	s.Add(Clients, clientFixture, 5)
	s.Add(Packages, "repo/test", 5)
	cutoff := epochStart.Add(time.Hour - time.Nanosecond)
	var samples int
	s.mu.Lock()
	s.now = func() time.Time {
		samples++
		if samples == 1 {
			return cutoff
		}
		return cutoff.Add(time.Nanosecond)
	}
	s.mu.Unlock()
	if err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []Kind{Packages, Clients} {
		var epoch [16]byte
		if kind == Clients {
			epoch = s.disk.epoch
		}
		b, err := os.ReadFile(filepath.Join(dir, hourName(kind, epochStart.Unix())))
		if err != nil {
			t.Fatal(err)
		}
		h, saved, err := decodeHour(b, kind, epochStart.Unix(), epoch)
		if err != nil || !saved.Equal(cutoff) || h.Covered != time.Hour-time.Nanosecond || h.Bytes.Total != 5 {
			t.Fatalf("%s: saved %s, coverage %v, bytes %d, error %v", kind, saved, h.Covered, h.Bytes.Total, err)
		}
	}
}

func TestCompressedHistorySurvivesRestartsAndMemoryMode(t *testing.T) {
	var c diskClock
	c.set(epochStart)
	dir := filepath.Join(t.TempDir(), "rankings")
	s := openDiskTest(t, &c, dir, "peer", true, true)
	for hour := range 2 {
		c.set(epochStart.Add(time.Duration(hour) * time.Hour))
		for i := range capacity + 1 {
			key := fmt.Sprintf("%032x", i+1)
			s.Add(Clients, key, uint64(i+1))
			s.Add(Packages, "repo/pkg"+key, uint64(i+1))
		}
		for range 4 {
			s.Add(Clients, clientFixture, 1300)
			s.Add(Packages, "repo/hot", 1300)
		}
	}
	c.set(epochStart.Add(2 * time.Hour))
	type reports [2][2]Report
	read := func(s *Store) reports {
		var out reports
		for i, k := range []Kind{Packages, Clients} {
			for j, m := range []Metric{Requests, Bytes} {
				out[i][j] = s.Report(k, m, 24*time.Hour, 1)
			}
		}
		return out
	}
	want := read(s)
	for _, board := range want {
		for _, r := range board {
			if len(r.Rows) != 1 || r.ErrorBound == 0 || r.OmittedUpperBound == 0 || r.Coverage.CoveredSeconds != 7200 {
				t.Fatal(r)
			}
		}
	}
	for range 2 {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s = openDiskTest(t, &c, dir, "peer", true, true)
		if got := read(s); !reflect.DeepEqual(got, want) {
			t.Fatal("counts, bounds or coverage changed after restart", got)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	m, err := openMemory(true, true, dir, c.now)
	if err != nil {
		t.Fatal(err)
	}
	m.Add(Packages, "repo/memory-only", 99999)
	if err = m.Close(); err != nil {
		t.Fatal(err)
	}
	s = openDiskTest(t, &c, dir, "peer", true, true)
	got := read(s)
	if !reflect.DeepEqual(got[0], want[0]) {
		t.Fatal("durable package history changed", got[0])
	}
	for _, r := range got[1] {
		if len(r.Rows) != 0 || r.Coverage.CoveredSeconds != 0 || r.ErrorBound != 0 {
			t.Fatal("client history survived memory transition", r)
		}
	}
}
