// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package rankings

import (
	"testing"
	"time"
)

func TestDownloadSamplesHourOnce(t *testing.T) {
	start := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	samples := 0
	s := newStore(true, true, func() time.Time {
		samples++
		switch samples {
		case 1: // Store initialization.
			return start
		case 2: // The download finishes in the last nanosecond of the hour.
			return end.Add(-time.Nanosecond)
		default:
			return end
		}
	})
	s.RecordDownload(Attribution{Key: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Eligible: true},
		Attribution{Key: "repo/pkg", Eligible: true}, 17)
	if samples != 2 {
		t.Fatalf("download sampled the clock %d times, want one", samples-1)
	}
	for _, kind := range []Kind{Clients, Packages} {
		got := s.Report(kind, Requests, 24*time.Hour, 1)
		if len(got.Rows) != 1 || got.Rows[0].Requests.Lower != 1 || got.Rows[0].Bytes.Lower != 17 {
			t.Errorf("download missing from the completed hour: %+v", got)
		}
	}
}
