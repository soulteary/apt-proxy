// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package traffic

import (
	"errors"
	"syscall"
	"testing"
	"time"
)

func TestDiskHandoffUsesClockAtLockAcquisition(t *testing.T) {
	for _, delay := range []time.Duration{time.Second, 6 * time.Minute} {
		t.Run(delay.String(), func(t *testing.T) {
			dir := t.TempDir()
			var c clock
			c.set(beginning)
			old := startStore(t, &c, "auto", dir)
			g := Group{"repository", "debian"}
			old.RecordResponse(g, Hit, 7)

			// The next process can be scheduled out before acquiring the
			// directory lock. Let the retiring writer checkpoint in between.
			next := startStore(t, &c, "memory", "")
			c.set(beginning.Add(delay))
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			next.openDisk(dir)
			next.RecordResponse(g, Miss, 11)
			if err := next.Close(); err != nil {
				t.Fatal(err)
			}
			c.set(beginning.Add(2 * resolution))
			r := startStore(t, &c, "auto", dir).Report(retention)
			if r.Totals.Requests.Total != 2 || r.Totals.DownstreamBytes.Total != 18 {
				t.Fatalf("handoff lost history: %+v (new writer was %+v)", r.Totals, next.persistence)
			}
		})
	}
}

func TestRepeatedSameBucketRestartsAndRetry(t *testing.T) {
	dir := t.TempDir()
	var c clock
	c.set(beginning)
	g := Group{"repository", "debian"}
	for i := 1; i <= 3; i++ {
		s := startStore(t, &c, "auto", dir)
		s.RecordUpstream(g, 11)
		s.RecordResponse(g, Miss, 11)
		if err := s.checkpoint(); err != nil {
			t.Fatal(err)
		}
		s.RecordResponse(g, Hit, 7)
		if err := s.checkpointWith(func(string, shard) error { return syscall.ENOSPC }); !errors.Is(err, syscall.ENOSPC) {
			t.Fatal(err)
		}
		c.set(beginning.Add(time.Duration(i) * time.Minute))
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	c.set(beginning.Add(resolution))
	r := startStore(t, &c, "auto", dir).Report(retention)
	if r.Totals.Requests != (Counts{Hit: 3, Miss: 3, Total: 6}) ||
		r.Totals.UpstreamBytes != 33 || r.Totals.DownstreamBytes != (Counts{Hit: 21, Miss: 33, Total: 54}) {
		t.Fatalf("recovered %+v", r.Totals)
	}
}
