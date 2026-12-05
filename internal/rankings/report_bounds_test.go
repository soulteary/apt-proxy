// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"
)

func omittedBound(t *testing.T, r Report) uint64 {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Omitted *uint64 `json:"omitted_upper_bound"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Omitted == nil {
		t.Fatal("report is missing omitted_upper_bound")
	}
	return *wire.Omitted
}

func TestExactReportBoundsTopKTruncation(t *testing.T) {
	var c testClock
	s := newStore(true, false, c.now)
	for i := range 29 {
		for range 29 - i {
			s.Add(Packages, fmt.Sprintf("pkg-%02d", i), uint64(i+1))
		}
	}
	c.set(time.Hour)
	for _, limit := range []int{1, MaxLimit, 10, 1} {
		r := s.Report(Packages, Requests, 24*time.Hour, limit)
		// D=0 even when some omitted keys have substantial exact counts.
		if r.ErrorBound != 0 || r.Approximate || len(r.Rows) != limit || omittedBound(t, r) != uint64(29-limit) {
			t.Fatalf("limit=%d: %+v", limit, r)
		}
	}
}

func TestFullyCancelledReportBounds(t *testing.T) {
	var c testClock
	s := newStore(true, false, c.now)
	for h := range 2 {
		c.set(time.Duration(h) * time.Hour)
		for i := range capacity + 1 {
			s.Add(Packages, fmt.Sprintf("pkg-%03d", i), 17)
		}
	}
	c.set(2 * time.Hour)
	for _, tt := range []struct {
		metric Metric
		d      uint64
	}{{Requests, 2}, {Bytes, 34}} {
		r := s.Report(Packages, tt.metric, 24*time.Hour, 1)
		if len(r.Rows) != 0 || !r.Approximate || r.ErrorBound != tt.d || omittedBound(t, r) != tt.d {
			t.Fatalf("fully cancelled %s: %+v", tt.metric, r)
		}
	}
	c.set(retention + 3*time.Hour)
	r := s.Report(Packages, Bytes, retention, 1)
	if len(r.Rows) != 0 || r.Approximate || r.ErrorBound != 0 || omittedBound(t, r) != 0 {
		t.Fatalf("idle covered window: %+v", r)
	}
}

type oracleWeights struct{ requests, bytes uint64 }

func (w oracleWeights) value(m Metric) uint64 {
	if m == Bytes {
		return w.bytes
	}
	return w.requests
}

func TestRankedAndOmittedKeysAgainstExactWindows(t *testing.T) {
	var c testClock
	s := newStore(true, false, c.now)
	type hour struct {
		at              int
		exact, residual map[string]oracleWeights
		loss            oracleWeights
	}
	var hours []hour
	// Each hour starts with one complete cancellation of equally weighted
	// keys. All subsequent events fit. This gives independently known
	// residuals and loss for both metrics, even for keys in both phases.
	for h, at := range []int{1, 560, 715, 719} {
		c.set(time.Duration(at) * time.Hour)
		sh := hour{at: at, exact: make(map[string]oracleWeights), residual: make(map[string]oracleWeights), loss: oracleWeights{1, uint64(3 + h)}}
		add := func(key string, n uint64, retained bool) {
			s.Add(Packages, key, n)
			v := sh.exact[key]
			v.requests++
			v.bytes += n
			sh.exact[key] = v
			if retained {
				v = sh.residual[key]
				v.requests++
				v.bytes += n
				sh.residual[key] = v
			}
		}
		for i := range capacity + 1 {
			add(fmt.Sprintf("pkg-%03d", i), sh.loss.bytes, false)
		}
		for i := range 36 {
			for range 1 + (i+h)%7 {
				add(fmt.Sprintf("pkg-%03d", i), uint64((35-i)*(h+1)), true)
			}
		}
		hours = append(hours, sh)
	}
	c.set(retention)
	s.Add(Packages, "open-hour", 1234567)
	for _, w := range []time.Duration{24 * time.Hour, 7 * 24 * time.Hour, retention} {
		exact, residual := make(map[string]oracleWeights), make(map[string]oracleWeights)
		var loss oracleWeights
		for _, h := range hours {
			if time.Duration(h.at)*time.Hour < retention-w {
				continue
			}
			loss.requests += h.loss.requests
			loss.bytes += h.loss.bytes
			for key, v := range h.exact {
				a := exact[key]
				exact[key] = oracleWeights{a.requests + v.requests, a.bytes + v.bytes}
			}
			for key, v := range h.residual {
				a := residual[key]
				residual[key] = oracleWeights{a.requests + v.requests, a.bytes + v.bytes}
			}
		}
		for _, m := range []Metric{Requests, Bytes} {
			var ordered []string
			for key, v := range residual {
				if v.value(m) > 0 {
					ordered = append(ordered, key)
				}
			}
			slices.SortFunc(ordered, func(a, b string) int {
				if d := cmp.Compare(residual[b].value(m), residual[a].value(m)); d != 0 {
					return d
				}
				return cmp.Compare(a, b)
			})
			for _, limit := range []int{1, MaxLimit, 10} {
				r := s.Report(Packages, m, w, limit)
				if len(r.Rows) != limit || r.ErrorBound != loss.value(m) || r.RequestError != loss.requests || r.ByteError != loss.bytes {
					t.Fatalf("%s %s K=%d: %+v", w, m, limit, r)
				}
				omitted := omittedBound(t, r)
				if want := residual[ordered[limit]].value(m) + loss.value(m); omitted != want {
					t.Fatalf("%s %s K=%d omitted bound %d, want %d", w, m, limit, omitted, want)
				}
				shown := make(map[string]bool)
				for i, row := range r.Rows {
					lo, truth := residual[row.Key], exact[row.Key]
					if row.Key != ordered[i] || row.Requests != (Bounds{lo.requests, lo.requests + loss.requests}) || row.Bytes != (Bounds{lo.bytes, lo.bytes + loss.bytes}) ||
						truth.requests < row.Requests.Lower || truth.requests > row.Requests.Upper || truth.bytes < row.Bytes.Lower || truth.bytes > row.Bytes.Upper {
						t.Fatalf("%s %s K=%d row %d: %+v vs residual %+v / true %+v", w, m, limit, i, row, lo, truth)
					}
					shown[row.Key] = true
				}
				for key, v := range exact {
					if !shown[key] && v.value(m) > omitted {
						t.Fatalf("omitted %q weighs %d, bound %d", key, v.value(m), omitted)
					}
					if residual[key].value(m) == 0 && v.value(m) > r.ErrorBound {
						t.Fatalf("untracked %q weighs %d, D=%d", key, v.value(m), r.ErrorBound)
					}
				}
			}
		}
	}
}
