// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"cmp"
	"container/heap"
	"slices"
	"time"
)

type Bounds struct {
	Lower uint64 `json:"lower"`
	Upper uint64 `json:"upper"`
}

type Row struct {
	Key      string `json:"key"`
	Requests Bounds `json:"requests"`
	Bytes    Bounds `json:"bytes"`
}

type Coverage struct {
	Status         string `json:"status"`
	CoveredSeconds int64  `json:"covered_seconds"`
}

type Report struct {
	Kind     Kind      `json:"kind"`
	Metric   Metric    `json:"metric"`
	Window   string    `json:"window"`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Status   string    `json:"status"`
	Coverage Coverage  `json:"coverage"`
	// ErrorBound bounds the loss per key, including keys with no residual.
	ErrorBound uint64 `json:"error_bound"`
	// OmittedUpperBound also accounts for candidates below the requested limit.
	OmittedUpperBound uint64 `json:"omitted_upper_bound"`
	RequestError      uint64 `json:"request_error"`
	ByteError         uint64 `json:"byte_error"`
	Approximate       bool   `json:"approximate"`
	Unattributed      uint64 `json:"unattributed"`
	Rows              []Row  `json:"rows"`
}

type query struct {
	k Kind
	m Metric
	w time.Duration
}

type build struct {
	q          query
	generation uint64
	done       chan struct{}
	report     Report
}

func windowName(w time.Duration) string {
	switch w {
	case 24 * time.Hour:
		return "24h"
	case 7 * 24 * time.Hour:
		return "7d"
	case retention:
		return "30d"
	}
	return ""
}

func limitRows(r Report, limit int) Report {
	r.OmittedUpperBound = r.ErrorBound
	if limit < len(r.Rows) {
		next := r.Rows[limit]
		r.OmittedUpperBound = next.Requests.Upper
		if r.Metric == Bytes {
			r.OmittedUpperBound = next.Bytes.Upper
		}
	}
	// The cache owns its slice. Callers may marshal or modify their copy.
	r.Rows = append(make([]Row, 0, min(limit, len(r.Rows))), r.Rows[:min(limit, len(r.Rows))]...)
	return r
}

func (s *Store) Report(kind Kind, metric Metric, window time.Duration, limit int) Report {
	q := query{kind, metric, window}
	r := Report{Kind: kind, Metric: metric, Window: windowName(window), Rows: []Row{}}
	if (kind != Packages && kind != Clients) || (metric != Bytes && metric != Requests) || r.Window == "" || limit < 1 || limit > MaxLimit {
		r.Status = "invalid"
		return r
	}
	s.mu.Lock()
	s.advance()
	r.To = time.Unix(s.active, 0).UTC()
	r.From = r.To.Add(-window)
	if !s.Enabled(kind) {
		s.mu.Unlock()
		r.Status, r.Coverage.Status = "disabled", "disabled"
		return r
	}
	if previous, ok := s.cache[q]; ok {
		s.mu.Unlock()
		return limitRows(previous, limit)
	}
	if b := s.building; b != nil {
		same := b.q == q && b.generation == s.generation
		s.mu.Unlock()
		if !same {
			r.Status = "busy"
			return r
		}
		<-b.done
		return limitRows(b.report, limit)
	}
	b := &build{q: q, generation: s.generation, done: make(chan struct{})}
	s.building = b
	hours := make([]hourSnapshot, 0, int(window/time.Hour))
	for at := r.From.Unix(); at < s.active; at += hourSeconds {
		if h, ok := s.series[kind].sealed[at]; ok {
			hours = append(hours, h)
		}
	}
	s.mu.Unlock()

	r.aggregate(hours)
	s.mu.Lock()
	if s.generation == b.generation {
		s.cache[q] = r
	}
	b.report = r
	s.building = nil
	close(b.done)
	s.mu.Unlock()
	return limitRows(r, limit)
}

type cursor []entry
type cursors []cursor

func (h cursors) Len() int           { return len(h) }
func (h cursors) Less(i, j int) bool { return h[i][0].Key < h[j][0].Key }
func (h cursors) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *cursors) Push(x any)        { *h = append(*h, x.(cursor)) }
func (h *cursors) Pop() any {
	last := len(*h) - 1
	out := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	return out
}

func (h *cursors) next() entry {
	var e entry
	e.Key = (*h)[0][0].Key
	for len(*h) > 0 && (*h)[0][0].Key == e.Key {
		c := (*h)[0]
		e.Count = plus(e.Count, c[0].Count)
		if len(c) == 1 {
			heap.Pop(h)
		} else {
			(*h)[0] = c[1:]
			heap.Fix(h, 0)
		}
	}
	return e
}

func better(a, b entry) int {
	if a.Count != b.Count {
		return cmp.Compare(b.Count, a.Count)
	}
	return cmp.Compare(a.Key, b.Key)
}

// Retain a runner-up for the omitted bound even at the maximum API limit.
const retainedRows = MaxLimit + 1

func keep(top []entry, e entry) []entry {
	if len(top) == retainedRows {
		if better(e, top[len(top)-1]) >= 0 {
			return top
		}
		top = top[:len(top)-1]
	}
	i, _ := slices.BinarySearchFunc(top, e, better)
	return slices.Insert(top, i, e)
}

func bound(lower, err, total uint64) Bounds {
	return Bounds{Lower: lower, Upper: min(plus(lower, err), total)}
}

func lookup(hours []hourSnapshot, m Metric, key string) uint64 {
	var count uint64
	for i := range hours {
		entries := hours[i].metric(m).Entries
		idx, ok := slices.BinarySearchFunc(entries, key, func(e entry, k string) int { return cmp.Compare(e.Key, k) })
		if ok {
			count = plus(count, entries[idx].Count)
		}
	}
	return count
}

func (r *Report) aggregate(hours []hourSnapshot) {
	var totalRequests, totalBytes uint64
	var covered time.Duration
	h := make(cursors, 0, len(hours))
	for i := range hours {
		b := &hours[i]
		covered += b.Covered
		r.RequestError = plus(r.RequestError, b.Requests.Decrement)
		r.ByteError = plus(r.ByteError, b.Bytes.Decrement)
		totalRequests = plus(totalRequests, b.Requests.Total)
		totalBytes = plus(totalBytes, b.Bytes.Total)
		r.Unattributed = plus(r.Unattributed, b.Unattributed)
		if e := b.metric(r.Metric).Entries; len(e) > 0 {
			h = append(h, cursor(e))
		}
	}
	r.Status = "ok"
	r.Coverage = Coverage{Status: "partial", CoveredSeconds: int64(covered / time.Second)}
	if covered == r.To.Sub(r.From) {
		r.Coverage.Status = "complete"
	}
	r.ErrorBound = r.RequestError
	if r.Metric == Bytes {
		r.ErrorBound = r.ByteError
	}
	r.Approximate = r.ErrorBound != 0

	// Merge the residuals without compressing a second time. Unseen keys
	// remain bounded by the sum of the hourly decrements, for any window.
	heap.Init(&h)
	top := make([]entry, 0, retainedRows)
	for len(h) > 0 {
		top = keep(top, h.next())
	}
	for _, e := range top {
		var req, bytes uint64
		if r.Metric == Requests {
			req = e.Count
			bytes = lookup(hours, Bytes, e.Key)
		} else {
			bytes = e.Count
			req = lookup(hours, Requests, e.Key)
		}
		r.Rows = append(r.Rows, Row{Key: e.Key, Requests: bound(req, r.RequestError, totalRequests), Bytes: bound(bytes, r.ByteError, totalBytes)})
	}
}
