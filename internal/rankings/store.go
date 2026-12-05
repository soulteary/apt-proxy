// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"sync"
	"time"
)

type liveHour struct {
	requests, bytes sketch
	covered         time.Duration // coverage restored for this hour before this run
	unattributed    uint64
}

type series struct {
	enabled bool
	from    time.Time // start of this run's observation of the active hour
	live    liveHour
	sealed  map[int64]hourSnapshot
}

type Store struct {
	mu         sync.Mutex
	now        func() time.Time
	clock      time.Time
	active     int64
	series     map[Kind]*series
	generation uint64
	cache      map[query]Report
	building   *build
	disk       *diskStore
	expiry     *time.Timer
}

// New creates an in-memory store with an instance-local client key. Call
// Close to stop its expiry timer.
func New(packages, clients bool) *Store {
	s, _ := Open(packages, clients, "", "")
	return s
}

func newStore(packages, clients bool, now func() time.Time) *Store {
	start := now().UTC()
	return &Store{now: now, clock: start, active: start.Truncate(time.Hour).Unix(),
		series: map[Kind]*series{
			Packages: {enabled: packages, from: start, sealed: make(map[int64]hourSnapshot)},
			Clients:  {enabled: clients, from: start, sealed: make(map[int64]hourSnapshot)},
		}, cache: make(map[query]Report)}
}

func (s *Store) Enabled(k Kind) bool {
	if s == nil {
		return false
	}
	v := s.series[k]
	return v != nil && v.enabled
}

func validKey(kind Kind, key string) bool {
	if kind == Packages {
		return len(key) > 0 && len(key) <= MaxPackageKey
	}
	if len(key) != 32 {
		return false
	}
	for i := range len(key) {
		c := key[i]
		if c < '0' || (c > '9' && c < 'a') || c > 'f' {
			return false
		}
	}
	return true
}

func (s *Store) Add(kind Kind, key string, n uint64) {
	if !s.Enabled(kind) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.advance()
	h := &s.series[kind].live
	if !validKey(kind, key) {
		h.unattributed = plus(h.unattributed, 1)
		return
	}
	h.requests.add(key, 1)
	h.bytes.add(key, n)
}

const hourSeconds = int64(time.Hour / time.Second)

func (v *series) snapshot(at int64, end time.Time) hourSnapshot {
	return hourSnapshot{At: at, Requests: v.live.requests.freeze(), Bytes: v.live.bytes.freeze(),
		Covered: v.live.covered + end.Sub(v.from), Unattributed: v.live.unattributed}
}

func (s *Store) advance() {
	now := s.now().UTC()
	if !now.After(s.clock) {
		return
	}
	s.clock = now
	at := now.Truncate(time.Hour).Unix()
	if at == s.active {
		return
	}
	first := at - int64(retention/time.Second)
	for _, v := range s.series {
		if !v.enabled {
			continue
		}
		for t := range v.sealed {
			if t < first {
				delete(v.sealed, t)
			}
		}
		if s.active >= first {
			v.sealed[s.active] = v.snapshot(s.active, time.Unix(s.active+hourSeconds, 0))
		}
		for t := max(first, s.active+hourSeconds); t < at; t += hourSeconds {
			v.sealed[t] = hourSnapshot{At: t, Covered: time.Hour}
		}
		v.live = liveHour{}
		v.from = time.Unix(at, 0).UTC()
	}
	s.active = at
	s.invalidate()
}

func (s *Store) invalidate() {
	s.generation++
	clear(s.cache)
}

func (s *Store) snapshotHours(k Kind, since int64) ([]hourSnapshot, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.advance()
	v := s.series[k]
	if v == nil || !v.enabled {
		return nil, s.clock
	}
	first := max(since, s.active-int64(retention/time.Second))
	first -= first % hourSeconds
	var hours []hourSnapshot
	for at := first; at < s.active; at += hourSeconds {
		if h, ok := v.sealed[at]; ok && at >= since {
			hours = append(hours, h)
		}
	}
	if s.active >= since {
		hours = append(hours, v.snapshot(s.active, s.clock))
	}
	return hours, s.clock
}

func (s *Store) restoreHours(k Kind, hours []hourSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.series[k]
	if v == nil || !v.enabled {
		return
	}
	for _, h := range hours {
		switch {
		case h.At == s.active:
			v.live = liveHour{requests: thaw(h.Requests), bytes: thaw(h.Bytes), covered: h.Covered, unattributed: h.Unattributed}
		case h.At >= s.active-int64(retention/time.Second) && h.At < s.active:
			v.sealed[h.At] = h
		}
	}
	s.invalidate()
}

// A disk checkpoint advances the ring even without traffic. Memory stores
// also need to release expired identifiers and cached rows while idle.
func (s *Store) startMemoryExpiry() {
	if !s.Enabled(Packages) && !s.Enabled(Clients) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expiry = time.AfterFunc(s.untilNextHour(), s.expireMemory)
}

func (s *Store) untilNextHour() time.Duration {
	now := s.now().UTC()
	return now.Truncate(time.Hour).Add(time.Hour).Sub(now)
}

func (s *Store) expireMemory() {
	s.mu.Lock()
	if s.expiry == nil {
		s.mu.Unlock()
		return
	}
	s.advance()
	s.expiry.Reset(s.untilNextHour())
	now := s.clock
	s.mu.Unlock()
	s.pruneDormantPackages(now)
}

func (s *Store) stopMemoryExpiry() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.expiry != nil {
		s.expiry.Stop()
		s.expiry = nil
	}
}
