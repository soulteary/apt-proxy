// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

var epoch = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

type testClock struct{ delta atomic.Int64 }

func (c *testClock) now() time.Time      { return epoch.Add(time.Duration(c.delta.Load())) }
func (c *testClock) set(d time.Duration) { c.delta.Store(int64(d)) }

func TestHoursRankEachMetricAndMergeResiduals(t *testing.T) {
	var c testClock
	s := newStore(true, false, c.now)
	for hour, name := range []string{"debian/b", "debian/c"} {
		c.set(time.Duration(hour) * time.Hour)
		for range 10 {
			s.Add(Packages, "debian/a", 128)
		}
		for range 11 {
			s.Add(Packages, name, 1024)
		}
		s.Add(Packages, "", 2048)
	}
	c.set(2 * time.Hour)
	s.Add(Packages, "debian/open", 1<<20)
	for _, tt := range []struct {
		m            Metric
		key          string
		count, bytes uint64
	}{
		{Requests, "debian/a", 20, 2560}, {Bytes, "debian/b", 11, 11264},
	} {
		r := s.Report(Packages, tt.m, 24*time.Hour, 1)
		if len(r.Rows) != 1 || r.Rows[0] != (Row{tt.key, Bounds{tt.count, tt.count}, Bounds{tt.bytes, tt.bytes}}) ||
			r.Approximate || r.ErrorBound != 0 || r.Unattributed != 2 || r.Coverage.CoveredSeconds != 7200 || r.Coverage.Status != "partial" {
			t.Fatalf("metric %s: %+v", tt.m, r)
		}
		r.Rows[0].Key = "alias"
		if again := s.Report(Packages, tt.m, 24*time.Hour, 1); again.Rows[0].Key != tt.key {
			t.Fatal("caller changed cached rows")
		}
	}
	r := s.Report(Packages, Bytes, 24*time.Hour, MaxLimit)
	if len(r.Rows) != 3 || r.Rows[1].Key != "debian/c" {
		t.Fatal(r)
	}
	if r := s.Report(Clients, Requests, 24*time.Hour, 1); r.Status != "disabled" {
		t.Fatal(r)
	}
	for _, r := range []Report{s.Report(Packages, Requests, time.Hour, 1), s.Report("unknown", Bytes, retention, 1), s.Report(Packages, "hits", retention, 1), s.Report(Packages, Bytes, retention, 21)} {
		if r.Status != "invalid" {
			t.Fatal(r)
		}
	}
}

func TestWeightedSummaryAgainstExactCounts(t *testing.T) {
	var c testClock
	s := newStore(true, false, c.now)
	rng := rand.New(rand.NewPCG(42, 123))
	actual := map[string][2]uint64{}
	var total [2]uint64
	for hour := range 6 {
		c.set(time.Duration(hour) * time.Hour)
		for j := range 6000 {
			id := rng.IntN(400)
			if j%3 == 0 {
				id = rng.IntN(15)
			}
			n := uint64(rng.IntN(2000))
			k := strconv.Itoa(id)
			s.Add(Packages, k, n)
			a := actual[k]
			a[0]++
			a[1] += n
			actual[k] = a
			total[0]++
			total[1] += n
		}
	}
	c.set(6 * time.Hour)
	snapshots, _ := s.snapshotHours(epoch.Unix())
	hours := snapshots[Packages]
	for index, m := range []Metric{Requests, Bytes} {
		r := s.Report(Packages, m, 24*time.Hour, MaxLimit)
		if !r.Approximate || r.ErrorBound == 0 || r.ErrorBound > total[index]/(capacity+1) {
			t.Fatal(r)
		}
		for key, v := range actual {
			lo := lookup(hours, m, key)
			if v[index] < lo || v[index] > lo+r.ErrorBound {
				t.Fatalf("key=%s metric=%s exact=%d L=%d D=%d", key, m, v[index], lo, r.ErrorBound)
			}
		}
		for _, row := range r.Rows {
			v := actual[row.Key]
			if row.Requests.Lower > v[0] || v[0] > row.Requests.Upper || row.Bytes.Lower > v[1] || v[1] > row.Bytes.Upper {
				t.Fatal(row, v)
			}
		}
	}
}

func TestWindowBoundariesExpiryAndCoverage(t *testing.T) {
	var c testClock
	c.set(30 * time.Minute)
	s := newStore(true, true, c.now)
	const client = "0123456789abcdef0123456789abcdef"
	for _, h := range []int{0, 24, 24 * 7, 24 * 30} {
		c.set(time.Duration(h)*time.Hour + 30*time.Minute)
		s.Add(Clients, client, 1)
	}
	for _, tc := range []struct {
		w       time.Duration
		n       uint64
		covered time.Duration
	}{
		{24 * time.Hour, 0, 24 * time.Hour}, {7 * 24 * time.Hour, 0, 7 * 24 * time.Hour}, {retention, 3, retention - 30*time.Minute},
	} {
		r := s.Report(Clients, Requests, tc.w, 1)
		if len(r.Rows) > 1 || (tc.n == 0) != (len(r.Rows) == 0) || (tc.n > 0 && r.Rows[0].Requests.Lower != tc.n) ||
			r.Coverage.CoveredSeconds != int64(tc.covered/time.Second) || (r.Coverage.Status == "complete") != (tc.w == tc.covered) {
			t.Fatal(r)
		}
	}
	c.set(retention + time.Hour)
	first := s.Report(Clients, Requests, retention, 1)
	if first.Rows[0].Requests.Lower != 3 || first.Coverage.Status != "complete" {
		t.Fatal(first)
	}
	c.set(retention)
	if again := s.Report(Clients, Requests, retention, 1); !reflect.DeepEqual(first, again) {
		t.Fatal("clock rollback reopened an hour")
	}
	c.set(retention * 3)
	if r := s.Report(Clients, Requests, retention, 1); len(r.Rows) != 0 || r.Coverage.Status != "complete" {
		t.Fatal(r)
	}
	if len(s.series[Clients].sealed) != 720 {
		t.Fatal("incorrect retained hours")
	}
}

func TestRestoreOpenHourAndIndependentClientCoverage(t *testing.T) {
	var c testClock
	c.set(10 * time.Minute)
	s := newStore(true, true, c.now)
	s.Add(Packages, "debian/deb", 3)
	c.set(20 * time.Minute)
	snapshots, at := s.snapshotHours(epoch.Unix())
	h := snapshots[Packages]
	if len(h) != 1 || h[0].Covered != 10*time.Minute || !at.Equal(c.now()) {
		t.Fatal(h, at)
	}
	c.set(40 * time.Minute)
	s = newStore(true, true, c.now)
	s.restoreHours(Packages, h)
	s.restoreHours(Packages, h)
	s.Add(Packages, "debian/deb", 4)
	c.set(50 * time.Minute)
	const client = "0123456789abcdef0123456789abcdef"
	s.Add(Clients, client, 42)
	c.set(time.Hour)
	r := s.Report(Packages, Requests, 24*time.Hour, 1)
	if len(r.Rows) != 1 || r.Rows[0].Requests.Lower != 2 || r.Rows[0].Bytes.Lower != 7 || r.Coverage.CoveredSeconds != 1800 {
		t.Fatal(r)
	}
	clients := s.Report(Clients, Requests, 24*time.Hour, 1)
	if len(clients.Rows) != 1 || clients.Coverage.CoveredSeconds != 1200 {
		t.Fatal(clients)
	}
}

func TestConcurrentAddsAndQueryAdmission(t *testing.T) {
	var c testClock
	s := newStore(true, true, c.now)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 1000 {
				s.Add(Packages, "debian/a", 3)
			}
		})
	}
	wg.Wait()
	c.set(time.Hour)
	r := s.Report(Packages, Requests, 24*time.Hour, 1)
	if r.Rows[0].Requests.Lower != 16000 || r.Rows[0].Bytes.Lower != 48000 {
		t.Fatal(r)
	}

	// Hold a builder at the publication point to check admission without
	// depending on how long a real 30-day merge takes on this machine.
	b := &build{q: query{Clients, Requests, retention}, generation: s.generation, done: make(chan struct{}), report: Report{Status: "ok", Rows: []Row{{Key: "shared"}}}}
	s.building = b
	if got := s.Report(Clients, Bytes, retention, 1); got.Status != "busy" {
		t.Fatal(got)
	}
	wg.Go(func() {
		if got := s.Report(Clients, Requests, retention, 1); len(got.Rows) != 1 || got.Rows[0].Key != "shared" {
			t.Error(got)
		}
	})
	close(b.done)
	wg.Wait()
}

func TestMillionDistinctKeysStayBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("million key retention test")
	}
	var c testClock
	s := newStore(true, false, c.now)
	for i := range 1000000 {
		if i%1000 == 0 {
			c.set(time.Duration(i/1000) * time.Hour)
		}
		s.Add(Packages, strconv.Itoa(i), uint64(i%7))
	}
	snapshots, _ := s.snapshotHours(0)
	hours := snapshots[Packages]
	if len(hours) != 721 {
		t.Fatal(len(hours))
	}
	for _, h := range hours {
		if len(h.Requests.Entries) > capacity || len(h.Bytes.Entries) > capacity {
			t.Fatal("hour exceeds candidate cap")
		}
	}
	r := s.Report(Packages, Requests, retention, MaxLimit)
	if !r.Approximate || len(r.Rows) > MaxLimit || r.Coverage.Status != "complete" {
		t.Fatal(r)
	}
}

func BenchmarkAdd(b *testing.B) {
	for _, k := range []Kind{Packages, Clients} {
		for _, size := range []int{1, 1024} {
			b.Run(fmt.Sprintf("%s/%d-keys", k, size), func(b *testing.B) {
				var c testClock
				s := newStore(true, true, c.now)
				keys := make([]string, size)
				for i := range keys {
					keys[i] = fmt.Sprintf("%032x", i)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					s.Add(k, keys[i%size], 4096)
				}
			})
		}
	}
}

func BenchmarkFullMonthReport(b *testing.B) {
	var c testClock
	runtime.GC()
	var base, populated runtime.MemStats
	runtime.ReadMemStats(&base)
	s := newStore(true, true, c.now)
	prefix := strings.Repeat("p", MaxPackageKey-8)
	for hour := range 721 {
		c.set(time.Duration(hour) * time.Hour)
		for id := range capacity {
			// Interleave keys across hours so the merge revisits every cursor.
			suffix := fmt.Sprintf("%08x", id*721+hour)
			s.Add(Packages, prefix+suffix, uint64(id+1))
			s.Add(Clients, "0123456789abcdef01234567"+suffix, uint64(id+1))
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&populated)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(s.cache) // measure the initial query at a new hour
		r := s.Report(Packages, Bytes, retention, MaxLimit)
		if len(r.Rows) != MaxLimit {
			b.Fatal(r)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(populated.HeapAlloc-base.HeapAlloc)/(1<<20), "MiB/retained")
	runtime.KeepAlive(s)
}

func TestIdleMemoryStoreExpiresHourlyKeysAndCachedRows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(false, true)
		defer func() {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		}()
		start := time.Now().UTC().Truncate(time.Hour)
		s.Add(Clients, "0123456789abcdef0123456789abcdef", 100)
		time.Sleep(time.Until(start.Add(time.Hour)))
		if r := s.Report(Clients, Requests, retention, 1); len(r.Rows) != 1 {
			t.Fatal(r)
		}
		// No report, checkpoint or traffic touches the store during retention.
		time.Sleep(retention + time.Hour)
		synctest.Wait()
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.series[Clients].sealed[start.Unix()]; ok || len(s.cache) != 0 {
			t.Fatal("an idle in-memory store retained expired identifiers")
		}
	})
}
