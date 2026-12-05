// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package traffic

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/soulteary/apt-proxy/internal/rankings"
)

// A storage call returns just as the hour closes, as can happen when a
// request goroutine is descheduled between updates.
type hourEndRecorder struct{ store *rankings.Store }

func (r hourEndRecorder) RecordDownload(client, pkg rankings.Attribution, n uint64) {
	r.store.RecordDownload(client, pkg, n)
	time.Sleep(time.Nanosecond)
}

func TestRankedDownloadAtHourBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := rankings.New(true, true)
		defer func() { _ = s.Close() }()
		r := httptest.NewRequest(http.MethodGet, "/repo/pool/pkg_1_all.deb", nil)
		key := s.ClientKey()
		o := NewRankingObserver(hourEndRecorder{s}, true, &key, nil)
		time.Sleep(time.Until(time.Now().Truncate(time.Hour).Add(time.Hour)) - time.Nanosecond)
		o.record(r, &observation{group: Group{Kind: "repository", ID: "repo"}, packages: true, packagePath: r.URL.Path}, Hit, http.StatusOK, 17)
		for _, kind := range []rankings.Kind{rankings.Clients, rankings.Packages} {
			got := s.Report(kind, rankings.Requests, 24*time.Hour, 10)
			if len(got.Rows) != 1 || got.Rows[0].Requests.Lower != 1 || got.Rows[0].Bytes.Lower != 17 {
				t.Errorf("completed hour %s ranking: %+v", kind, got)
			}
		}
	})
}
