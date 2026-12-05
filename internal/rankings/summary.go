// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

// Package rankings records bounded, per-instance package and client rankings.
package rankings

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"
)

type Kind string
type Metric string

const (
	Packages      Kind   = "packages"
	Clients       Kind   = "clients"
	Requests      Metric = "requests"
	Bytes         Metric = "bytes"
	MaxPackageKey        = 144
	DefaultLimit         = 10
	MaxLimit             = 20
	capacity             = 128
	retention            = 30 * 24 * time.Hour
)

type entry struct {
	Key   string
	Count uint64
}

// Total is the attributed weight. Every reduction of size d discards d from
// capacity existing keys and from the new key. Each key therefore loses at
// most Decrement and Total = sum(Entries) + (capacity+1)*Decrement.
type summary struct {
	Entries          []entry
	Decrement, Total uint64
}

type hourSnapshot struct {
	At              int64
	Requests, Bytes summary
	Covered         time.Duration
	Unattributed    uint64
}

func (h *hourSnapshot) metric(by Metric) *summary {
	if by == Bytes {
		return &h.Bytes
	}
	return &h.Requests
}

// Only the open hour uses maps. Sealed hours hold sorted, compact slices,
// so both queries and checkpointing can read them without the counter lock.
type sketch struct {
	counts           map[string]uint64
	decrement, total uint64
}

func plus(a, b uint64) uint64 {
	if math.MaxUint64-a < b {
		return math.MaxUint64
	}
	return a + b
}

func (s *sketch) add(key string, weight uint64) {
	if weight == 0 {
		return
	}
	s.total = plus(s.total, weight)
	if n, ok := s.counts[key]; ok {
		s.counts[key] = plus(n, weight)
		return
	}
	if len(s.counts) == capacity {
		d := weight
		for _, n := range s.counts {
			d = min(d, n)
		}
		for key, n := range s.counts {
			if n == d {
				delete(s.counts, key)
			} else {
				s.counts[key] = n - d
			}
		}
		s.decrement = plus(s.decrement, d)
		weight -= d
	}
	if weight != 0 {
		if s.counts == nil {
			s.counts = make(map[string]uint64)
		}
		// The caller may have sliced a long path to obtain a short key.
		s.counts[strings.Clone(key)] = weight
	}
}

func (s *sketch) freeze() summary {
	out := summary{Decrement: s.decrement, Total: s.total}
	if len(s.counts) != 0 {
		out.Entries = make([]entry, 0, len(s.counts))
		for key, n := range s.counts {
			out.Entries = append(out.Entries, entry{key, n})
		}
		slices.SortFunc(out.Entries, func(a, b entry) int { return cmp.Compare(a.Key, b.Key) })
	}
	return out
}

func thaw(s summary) sketch {
	out := sketch{decrement: s.Decrement, total: s.Total}
	if len(s.Entries) != 0 {
		out.counts = make(map[string]uint64, len(s.Entries))
		for _, e := range s.Entries {
			out.counts[e.Key] = e.Count
		}
	}
	return out
}
