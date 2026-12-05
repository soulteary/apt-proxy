// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/soulteary/apt-proxy/internal/api"
	"github.com/soulteary/apt-proxy/internal/traffic"
)

func trafficRequest(s *Server, method, path, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, req)
	return w
}

func TestTrafficReportAccess(t *testing.T) {
	s := makeIsolationServer(t, "traffic-auth", "example-key", "http://127.0.0.1:1")
	for _, tc := range []struct {
		path, method, key string
		status            int
	}{
		{"/api/cache/traffic", "GET", "", 401},
		{"/api/cache/traffic", "GET", "wrong", 401},
		{"/api/cache/traffic", "POST", "example-key", 405},
		{"/api/cache/traffic?window=5m", "GET", "example-key", 400},
		{"/api/cache/traffic?window=", "GET", "example-key", 400},
		{"/api/cache/traffic?window=24h&window=7d", "GET", "example-key", 400},
		{"/api/cache/traffic?window=%zz", "GET", "example-key", 400},
		{"/api/cache/traffic", "GET", "example-key", 200},
	} {
		w := trafficRequest(s, tc.method, tc.path, tc.key)
		if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: %d, headers %v", tc.method, tc.path, w.Code, w.Header())
		}
		if tc.status == 405 && w.Header().Get("Allow") != "GET" {
			t.Fatalf("Allow = %q", w.Header().Get("Allow"))
		}
	}
	s.rateLimitMiddleware = api.NewRateLimitMiddleware(1, nil)
	s.handler = s.newHandler()
	for _, status := range []int{200, 429} {
		w := trafficRequest(s, "GET", "/api/cache/traffic", "example-key")
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("rate limit: %d, headers %v", w.Code, w.Header())
		}
	}
	for path, marker := range map[string]string{"/": `href="/traffic"`, "/traffic": `src="/static/traffic.js"`, "/static/traffic.js": "/api/cache/traffic"} {
		w := trafficRequest(s, "GET", path, "")
		if w.Code != 200 || !strings.Contains(w.Body.String(), marker) ||
			strings.Contains(w.Body.String(), "example-key") || strings.Contains(w.Body.String(), `"covered_seconds":`) {
			t.Fatalf("%s: expected public page or asset without credentials or report", path)
		}
	}
}

func TestTrafficReportWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := makeIsolationServer(t, "traffic-window", "", "http://127.0.0.1:1")
		group := traffic.Group{Kind: "repository", ID: "debian"}
		s.traffic.RecordUpstream(group, 100)
		s.traffic.RecordResponse(group, traffic.Hit, 64)
		s.traffic.RecordResponse(group, traffic.Miss, 100)
		for _, path := range []string{"/", "/metrics", "/readyz", "/traffic", "/static/traffic.js", "/api/cache/traffic"} {
			if w := trafficRequest(s, "GET", path, ""); w.Code != 200 {
				t.Fatalf("%s: %d", path, w.Code)
			}
		}
		time.Sleep(5 * time.Minute)
		for suffix, want := range map[string]string{"": "24h", "?window=24h": "24h", "?window=7d": "7d", "?window=30d": "30d"} {
			w := trafficRequest(s, "GET", "/api/cache/traffic"+suffix, "")
			var r traffic.Report
			if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
				t.Fatal(err)
			}
			if w.Code != 200 || r.Window != want || r.ResolutionSeconds != 300 || r.Coverage.CoveredSeconds != 300 ||
				len(r.Repositories) != 1 || r.Repositories[0].Group != group || r.Totals == nil ||
				*r.Totals != r.Repositories[0].Totals || r.Totals.Requests.Total != 2 || r.Totals.DownstreamBytes.Hit != 64 ||
				r.Totals.DownstreamBytes.Total != 164 || r.Totals.UpstreamBytes != 100 {
				t.Fatalf("window %s: %d %+v", want, w.Code, r)
			}
		}
	})
}
