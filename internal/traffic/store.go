// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package traffic

import (
	"maps"
	"os"
	"sort"
	"sync"
	"time"
)

type bucket map[Group]counters

// Store owns a single mutable bucket. Once rotated, a bucket's map can be
// read by reporters and checkpoint writers after releasing mu.
type Store struct {
	mu          sync.Mutex
	now         func() time.Time
	started     time.Time
	clock       time.Time
	active      int64
	buckets     map[int64]bucket
	restored    []Interval
	dirty       map[int64]bool
	persistence Persistence

	dir       string
	lock      *os.File
	writeMu   sync.Mutex
	sampled   time.Time
	prunedDay int64
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func New(mode, dir string) *Store { return newStore(mode, dir, time.Now) }

func newStore(mode, dir string, now func() time.Time) *Store {
	s := &Store{now: now,
		buckets: make(map[int64]bucket), dirty: make(map[int64]bool),
		persistence: Persistence{Mode: "memory", Status: "ok"}}
	if mode == "off" {
		s.persistence = Persistence{Mode: "off", Status: "disabled"}
	}
	if mode != "off" && mode != "memory" && dir != "" {
		s.openDisk(dir)
	} else {
		s.startClock()
	}
	return s
}

func (s *Store) startClock() {
	begin := s.now().UTC()
	s.started, s.clock, s.sampled = begin, begin, begin
	s.active = begin.Truncate(resolution).Unix()
	s.prunedDay = utcDay(s.active)
}

func (s *Store) RecordUpstream(g Group, bytes uint64) {
	if bytes != 0 {
		s.record(g, bytes, -1)
	}
}

func (s *Store) RecordResponse(g Group, outcome Outcome, bytes uint64) {
	i := 3
	switch outcome {
	case Hit:
		i = 0
	case Miss:
		i = 1
	case Skip:
		i = 2
	}
	s.record(g, bytes, i)
}

func (s *Store) record(g Group, bytes uint64, outcome int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.persistence.Mode == "off" {
		return
	}
	s.advance()
	b := s.buckets[s.active]
	if b == nil {
		b = make(bucket)
		s.buckets[s.active] = b
	}
	value := b[g]
	if outcome < 0 {
		value.Upstream += bytes
	} else {
		value.Requests[outcome]++
		value.Bytes[outcome] += bytes
	}
	b[g] = value
	if s.lock != nil {
		s.dirty[utcDay(s.active)] = true
	}
}

func utcDay(t int64) int64 { return time.Unix(t, 0).UTC().Truncate(24 * time.Hour).Unix() }

// Do not reopen a sealed bucket when the local wall clock steps backwards.
func (s *Store) advance() {
	now := s.now().UTC()
	if now.Before(s.clock) {
		return
	}
	s.clock = now
	slot := now.Truncate(resolution).Unix()
	if slot == s.active {
		return
	}
	s.active = slot
	cutoff := slot - int64(retention/time.Second)
	for at := range s.buckets {
		if at < cutoff {
			delete(s.buckets, at)
		}
	}
	for day := range s.dirty {
		if day < utcDay(cutoff) {
			delete(s.dirty, day)
		}
	}
	// Restored coverage is sorted and coalesced at startup.
	cut := sort.Search(len(s.restored), func(i int) bool { return s.restored[i].To.Unix() >= cutoff })
	s.restored = s.restored[cut:]
}

func (s *Store) intervals() []Interval {
	spans := make([]Interval, 0, len(s.restored)+1)
	spans = append(spans, s.restored...)
	return append(spans, Interval{s.started, s.clock})
}

func (s *Store) Report(window time.Duration) Report {
	s.mu.Lock()
	s.advance()
	end := time.Unix(s.active, 0).UTC()
	r := Report{Window: "24h", From: end.Add(-window), To: end, ResolutionSeconds: int(resolution / time.Second),
		Persistence: s.persistence, Repositories: []Repository{}}
	switch window {
	case retention:
		r.Window = "30d"
	case 7 * 24 * time.Hour:
		r.Window = "7d"
	}
	if r.Persistence.Mode == "off" {
		s.mu.Unlock()
		r.Coverage = Coverage{Status: "disabled", Gaps: []Interval{}}
		return r
	}
	spans := s.intervals()
	var sealed []bucket
	for at, b := range s.buckets {
		if at >= r.From.Unix() && at < s.active {
			sealed = append(sealed, b)
		}
	}
	s.mu.Unlock()

	r.Coverage = coverage(r.From, r.To, spans)
	r.Totals = &Totals{}
	rows := make(map[Group]Totals)
	for _, b := range sealed {
		for key, c := range b {
			total := rows[key]
			total.add(c)
			rows[key] = total
			r.Totals.add(c)
		}
	}
	for key, total := range rows {
		r.Repositories = append(r.Repositories, Repository{key, total})
	}
	sort.Slice(r.Repositories, func(i, j int) bool {
		a, b := r.Repositories[i], r.Repositories[j]
		if a.Kind == b.Kind {
			return a.ID < b.ID
		}
		return a.Kind < b.Kind
	})
	return r
}

func (s *Store) snapshotBucket(at int64) bucket {
	if at == s.active {
		return maps.Clone(s.buckets[at])
	}
	return s.buckets[at]
}

func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		if s.stop != nil {
			close(s.stop)
			<-s.done
			s.closeErr = s.checkpoint()
			if err := s.lock.Close(); s.closeErr == nil {
				s.closeErr = err
			}
		}
	})
	return s.closeErr
}
