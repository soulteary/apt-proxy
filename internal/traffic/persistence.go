// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package traffic

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	daySeconds = int64(24 * time.Hour / time.Second)
	step       = int64(resolution / time.Second)
)

type entry struct {
	At int64 `json:"at"`
	Group
	Value counters `json:"value"`
}

type shard struct {
	Version  int        `json:"version"`
	Day      int64      `json:"day"`
	Saved    time.Time  `json:"saved"`
	Coverage []Interval `json:"coverage"`
	Entries  []entry    `json:"entries"`
}

func dayName(day int64) string {
	return "traffic-" + time.Unix(day, 0).UTC().Format(time.DateOnly) + ".json"
}

func (s *Store) openDisk(dir string) {
	s.dir = dir
	err := os.MkdirAll(dir, 0700)
	if err == nil {
		s.lock, err = lockDirectory(filepath.Join(dir, ".traffic.lock"))
	}
	// The previous writer may have committed its last shard while we were
	// opening the directory. Use a clock sample taken after the handoff to
	// select the restore window and check for clock rollback.
	s.startClock()
	if err == nil {
		err = s.restore()
		if err != nil {
			_ = s.lock.Close()
			s.lock = nil
		}
	}
	if err != nil {
		s.persistence.Status = "degraded"
		slog.Warn("traffic history unavailable; using memory", "err", err)
		return
	}
	s.persistence.Mode = "disk"
	s.stop, s.done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_ = s.checkpoint() // updates health; retries dirty days on the next tick
			case <-s.stop:
				return
			}
		}
	}()
}

func (s *Store) restore() error {
	// Only inspect the 31 filenames owned by this instance's retention window.
	// Restore into temporary maps so one filesystem error cannot publish a
	// partially restored history as memory-only data.
	minimum := s.active - int64(retention/time.Second)
	buckets := make(map[int64]bucket)
	var spans []Interval
	var latest time.Time
	for day := utcDay(minimum); day <= utcDay(s.active); day += daySeconds {
		path := filepath.Join(s.dir, dayName(day))
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("traffic history shard %s must be a regular file", dayName(day))
		}
		b, err := os.ReadFile(path) // #nosec G304 -- generated day filename under the configured statistics directory.
		if err != nil {
			return err
		}
		var sh shard
		var header struct {
			Version int `json:"version"`
		}
		err = json.Unmarshal(b, &header)
		if err == nil {
			switch {
			case header.Version > 1:
				// A downgrade must preserve a newer file even if its field
				// types can no longer be decoded by the current schema.
				return fmt.Errorf("unsupported traffic history version %d", header.Version)
			case header.Version != 1:
				err = errors.New("missing traffic history version")
			default:
				err = json.Unmarshal(b, &sh)
				if err == nil {
					err = sh.validate(day)
				}
			}
		}
		// When the clock goes backwards across a restart, a checkpoint
		// for the same day could replace valid future data with an earlier
		// snapshot. Leave the existing files untouched.
		if err == nil && sh.Saved.After(s.started) {
			return fmt.Errorf("traffic history checkpoint %s is ahead of the local clock", sh.Saved)
		}
		if err != nil {
			// Keep the damaged file for inspection and start an empty day. Its
			// missing coverage remains visible even after new traffic arrives.
			if renameErr := os.Rename(path, path+".bad"); renameErr != nil {
				return renameErr
			}
			slog.Warn("corrupt traffic history shard", "day", dayName(day), "err", err)
			continue
		}
		for _, row := range sh.Entries {
			if row.At < minimum {
				continue
			}
			b := buckets[row.At]
			if b == nil {
				b = make(bucket)
				buckets[row.At] = b
			}
			b[row.Group] = row.Value
		}
		spans = append(spans, sh.Coverage...)
		if latest.Before(sh.Saved) {
			latest = sh.Saved
		}
	}
	if err := s.pruneFiles(utcDay(minimum), utcDay(s.active)); err != nil {
		return err
	}
	s.buckets, s.restored = buckets, mergeIntervals(spans)
	if !latest.IsZero() {
		s.persistence.LastPersistedAt = &latest
	}
	return nil
}

func (sh shard) validate(day int64) error {
	if sh.Day != day || sh.Saved.Before(time.Unix(day, 0)) || sh.Saved.IsZero() {
		return errors.New("invalid traffic history date")
	}
	for _, interval := range sh.Coverage {
		if !interval.From.Before(interval.To) || interval.From.Before(time.Unix(day, 0)) || interval.To.After(time.Unix(day+daySeconds, 0)) || interval.To.After(sh.Saved) {
			return errors.New("invalid traffic coverage interval")
		}
	}
	for _, row := range sh.Entries {
		if row.At < day || row.At >= day+daySeconds || row.At%step != 0 || row.At > sh.Saved.Unix() || !row.valid() {
			return errors.New("invalid traffic bucket")
		}
	}
	return nil
}

func (g Group) valid() bool {
	return (g.Kind == "repository" && g.ID != "") || ((g.Kind == "metalink" || g.Kind == "passthrough") && g.ID == "")
}

func (s *Store) pruneFiles(minDay, currentDay int64) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, file := range entries {
		name := file.Name()
		// A hard exit may leave the last temporary file in this dedicated
		// directory. Only the process holding the lock can create another.
		if file.Type().IsRegular() && strings.HasPrefix(name, ".traffic-checkpoint-") {
			if err := os.Remove(filepath.Join(s.dir, name)); err != nil {
				return err
			}
			continue
		}
		date := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(name, ".bad"), "traffic-"), ".json")
		t, err := time.Parse(time.DateOnly, date)
		if err != nil || (name != dayName(t.Unix()) && name != dayName(t.Unix())+".bad") {
			continue
		}
		if t.Unix() > currentDay && name == dayName(t.Unix()) {
			return fmt.Errorf("traffic history shard %s is ahead of the local clock", name)
		}
		if t.Unix() < minDay {
			if err := os.Remove(filepath.Join(s.dir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

type daySnapshot struct {
	day     int64
	buckets map[int64]bucket
}

// checkpoint runs on a single writer. Only the open bucket is mutable while
// snapshots are serialized. Both dirty flags and absolute shard totals survive
// a failed write, so retries need neither a journal nor duplicate suppression.
func (s *Store) checkpoint() error { return s.checkpointWith(writeShard) }

func (s *Store) checkpointWith(write func(string, shard) error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	s.advance()
	now := s.clock
	minDay := utcDay(s.active - int64(retention/time.Second))
	first := max(minDay, utcDay(s.sampled.Unix()))
	for day := first; day <= utcDay(now.Unix()); day += daySeconds {
		s.dirty[day] = true // checkpoint continuous coverage even on an idle day
	}
	spans := s.intervals()
	s.sampled = now
	work := make([]daySnapshot, 0, len(s.dirty))
	for day := range s.dirty {
		d := daySnapshot{day: day, buckets: make(map[int64]bucket)}
		for at := day; at < day+daySeconds; at += step {
			if b := s.snapshotBucket(at); len(b) > 0 {
				d.buckets[at] = b
			}
		}
		work = append(work, d)
		delete(s.dirty, day)
	}
	s.mu.Unlock()

	var failure error
	for _, d := range work {
		sh := shard{Version: 1, Day: d.day, Saved: now}
		for _, span := range spans {
			if interval, ok := intersect(span, time.Unix(d.day, 0).UTC(), time.Unix(d.day+daySeconds, 0).UTC()); ok {
				sh.Coverage = append(sh.Coverage, interval)
			}
		}
		for at, b := range d.buckets {
			for group, value := range b {
				sh.Entries = append(sh.Entries, entry{at, group, value})
			}
		}
		if err := write(s.dir, sh); err != nil {
			s.mu.Lock()
			s.dirty[d.day] = true
			s.mu.Unlock()
			failure = err
		}
	}
	if failure == nil && s.prunedDay != utcDay(now.Unix()) {
		failure = s.pruneFiles(minDay, utcDay(now.Unix()))
		if failure == nil {
			s.prunedDay = utcDay(now.Unix())
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if failure != nil {
		if s.persistence.Status != "degraded" {
			slog.Warn("traffic history checkpoint failed", "err", failure)
		}
		s.persistence.Status = "degraded"
		return failure
	}
	s.persistence.LastPersistedAt = &now
	s.persistence.Status = "ok"
	return nil
}

func writeShard(dir string, sh shard) error {
	// A stable order keeps successive snapshots comparable when inspecting
	// one day's file after a restart.
	sort.Slice(sh.Entries, func(i, j int) bool {
		a, b := sh.Entries[i], sh.Entries[j]
		if a.At != b.At {
			return a.At < b.At
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.ID < b.ID
	})
	file, err := os.CreateTemp(dir, ".traffic-checkpoint-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if err := json.NewEncoder(file).Encode(sh); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(dir, dayName(sh.Day))); err != nil {
		return err
	}
	parent, err := os.Open(dir) // #nosec G304 -- configured directory containing the shard just renamed.
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	return parent.Sync()
}
