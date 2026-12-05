// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package traffic

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// Measure replacement of one fully populated UTC day's shard on the local
// filesystem, including serialization, file sync, rename and directory sync.
func BenchmarkDailyTrafficCheckpoint(b *testing.B) {
	const repositories = 12
	midnight := beginning.Truncate(24 * time.Hour)
	var c clock
	c.set(midnight)
	dir := b.TempDir()
	s := newStore("auto", dir, c.now)
	b.Cleanup(func() {
		if err := s.Close(); err != nil {
			b.Error(err)
		}
	})
	groups := make([]Group, repositories)
	for i := range groups {
		groups[i] = Group{"repository", "repository-" + strconv.Itoa(i)}
	}
	for slot := 0; slot < 288; slot++ {
		c.set(midnight.Add(time.Duration(slot) * resolution))
		for _, g := range groups {
			s.RecordUpstream(g, 1<<20)
			for _, result := range []Outcome{Hit, Miss, Skip, Other} {
				s.RecordResponse(g, result, 1<<19)
			}
		}
	}
	if err := s.checkpoint(); err != nil {
		b.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, dayName(midnight.Unix())))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := s.checkpoint(); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(info.Size()), "bytes/shard")
}
