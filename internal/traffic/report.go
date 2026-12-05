// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

// Package traffic records per-instance repository traffic over fixed windows.
package traffic

import (
	"sort"
	"time"
)

const (
	resolution = 5 * time.Minute
	retention  = 30 * 24 * time.Hour
)

type Group struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type Outcome string

const (
	Hit   Outcome = "hit"
	Miss  Outcome = "miss"
	Skip  Outcome = "skip"
	Other Outcome = "other"
)

type Recorder interface {
	RecordUpstream(Group, uint64)
	RecordResponse(Group, Outcome, uint64)
}

type Counts struct {
	Hit   uint64 `json:"hit"`
	Miss  uint64 `json:"miss"`
	Skip  uint64 `json:"skip"`
	Other uint64 `json:"other"`
	Total uint64 `json:"total"`
}

type Totals struct {
	UpstreamBytes   uint64 `json:"upstream_bytes"`
	Requests        Counts `json:"requests"`
	DownstreamBytes Counts `json:"downstream_bytes"`
}

type Repository struct {
	Group
	Totals
}

type Interval struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

type Coverage struct {
	Status         string     `json:"status"`
	CoveredSeconds int64      `json:"covered_seconds"`
	Gaps           []Interval `json:"gaps"`
}

type Persistence struct {
	Mode            string     `json:"mode"`
	Status          string     `json:"status"`
	LastPersistedAt *time.Time `json:"last_persisted_at,omitempty"`
}

type Report struct {
	Window            string       `json:"window"`
	From              time.Time    `json:"from"`
	To                time.Time    `json:"to"`
	ResolutionSeconds int          `json:"resolution_seconds"`
	Coverage          Coverage     `json:"coverage"`
	Persistence       Persistence  `json:"persistence"`
	Repositories      []Repository `json:"repositories"`
	Totals            *Totals      `json:"totals"`
}

// Buckets retain only the nine independent counters. The public totals are
// derived at query time from the same closed buckets as the per-group rows.
type counters struct {
	Upstream uint64    `json:"up"`
	Requests [4]uint64 `json:"requests"`
	Bytes    [4]uint64 `json:"bytes"`
}

func (c *Counts) add(v [4]uint64) {
	c.Hit += v[0]
	c.Miss += v[1]
	c.Skip += v[2]
	c.Other += v[3]
	c.Total += v[0] + v[1] + v[2] + v[3]
}

func (t *Totals) add(c counters) {
	t.UpstreamBytes += c.Upstream
	t.Requests.add(c.Requests)
	t.DownstreamBytes.add(c.Bytes)
}

func intersect(span Interval, from, to time.Time) (Interval, bool) {
	if span.From.Before(from) {
		span.From = from
	}
	if span.To.After(to) {
		span.To = to
	}
	return span, span.From.Before(span.To)
}

// mergeIntervals also coalesces adjacent intervals split across UTC days.
func mergeIntervals(spans []Interval) []Interval {
	sort.Slice(spans, func(i, j int) bool { return spans[i].From.Before(spans[j].From) })
	out := spans[:0]
	for _, span := range spans {
		if !span.From.Before(span.To) {
			continue
		}
		if len(out) != 0 && !span.From.After(out[len(out)-1].To) {
			if last := &out[len(out)-1]; last.To.Before(span.To) {
				last.To = span.To
			}
			continue
		}
		out = append(out, span)
	}
	return out
}

func coverage(from, to time.Time, observed []Interval) Coverage {
	result := Coverage{Status: "complete", Gaps: []Interval{}}
	cursor := from
	var dur time.Duration
	for _, span := range mergeIntervals(observed) {
		if span, ok := intersect(span, from, to); ok {
			if cursor.Before(span.From) {
				result.Gaps = append(result.Gaps, Interval{cursor, span.From})
			}
			dur += span.To.Sub(span.From)
			cursor = span.To
		}
	}
	if cursor.Before(to) {
		result.Gaps = append(result.Gaps, Interval{cursor, to})
	}
	if len(result.Gaps) != 0 {
		result.Status = "partial"
	}
	result.CoveredSeconds = int64(dur / time.Second)
	return result
}
