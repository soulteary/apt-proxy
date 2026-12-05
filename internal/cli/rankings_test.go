// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/soulteary/apt-proxy/internal/api"
	"github.com/soulteary/apt-proxy/internal/config"
	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/rankings"
	"github.com/soulteary/apt-proxy/internal/traffic"
)

func startRankingServer(t *testing.T, auth bool, mode string, opts config.RankingsConfig) *Server {
	t.Helper()
	cfg := withTestMirrors(&config.Config{CacheDir: t.TempDir(), Mode: distro.TypeUbuntu,
		Statistics: config.StatisticsConfig{Mode: mode, Rankings: opts},
		Security:   config.SecurityConfig{EnableAPIAuth: auth, APIKey: "rank-test"}})
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.shutdown(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestRankingRouteRequiresConfiguredAuthentication(t *testing.T) {
	opts := config.RankingsConfig{Packages: true, Clients: true}
	for _, tc := range []struct {
		name, mode string
		auth       bool
		opts       config.RankingsConfig
	}{
		{"auth disabled", "auto", false, opts}, {"statistics off", "off", true, opts}, {"default", "auto", true, config.RankingsConfig{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := startRankingServer(t, tc.auth, tc.mode, tc.opts)
			for _, kind := range []rankings.Kind{rankings.Packages, rankings.Clients} {
				if s.rankings.Enabled(kind) {
					t.Fatalf("collecting %s", kind)
				}
				w := trafficRequest(s, "GET", "/api/cache/rankings?kind="+string(kind), "rank-test")
				if w.Header().Get("Cache-Control") != "no-store" {
					t.Fatal(w.Header())
				}
				var report rankings.Report
				if !tc.auth && w.Code != 503 || tc.auth && (w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &report) != nil || report.Status != "disabled") {
					t.Fatalf("%d %s", w.Code, w.Body.String())
				}
			}
			dir := filepath.Join(s.config.StatisticsDir(), "rankings")
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected rank data: %v", err)
			}
		})
	}
}

func TestRankingRouteAccessAndParameters(t *testing.T) {
	s := startRankingServer(t, true, "memory", config.RankingsConfig{Clients: true})
	const endpoint = "/api/cache/rankings"
	for _, tc := range []struct {
		query, method, key string
		status             int
	}{
		{"", "GET", "", 401}, {"?kind=clients", "GET", "wrong", 401}, {"", "POST", "rank-test", 405},
		{"?kind=other", "GET", "rank-test", 400}, {"?sort=", "GET", "rank-test", 400}, {"?window=1h", "GET", "rank-test", 400},
		{"?limit=0", "GET", "rank-test", 400}, {"?limit=21", "GET", "rank-test", 400}, {"?limit=no", "GET", "rank-test", 400},
		{"?kind=clients&kind=packages", "GET", "rank-test", 400}, {"?id=alice", "GET", "rank-test", 400}, {"?sort=%zz", "GET", "rank-test", 400},
		{"?kind=packages", "GET", "rank-test", 200}, {"?kind=clients&sort=bytes&window=7d&limit=20", "GET", "rank-test", 200},
	} {
		w := trafficRequest(s, tc.method, endpoint+tc.query, tc.key)
		if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: %d %s", tc.method, tc.query, w.Code, w.Body.String())
		}
		if tc.status == 405 && w.Header().Get("Allow") != "GET" {
			t.Fatal(w.Header())
		}
	}
	s.rateLimitMiddleware = api.NewRateLimitMiddleware(1, nil)
	s.handler = s.newHandler()
	for _, want := range []int{200, 429} {
		w := trafficRequest(s, "GET", endpoint, "rank-test")
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
}

func TestRankingReportOrderingAndPublicSurfaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := startRankingServer(t, true, "memory", config.RankingsConfig{Packages: true, Clients: true})
		pkgA, pkgB := "ubuntu/example-small", "debian/example-large"
		ipA, ipB := "192.0.2.20", "192.0.2.21"
		a := traffic.ClientID(s.rankings.ClientKey(), netip.MustParseAddr(ipA))
		b := traffic.ClientID(s.rankings.ClientKey(), netip.MustParseAddr(ipB))
		for range 10 {
			s.rankings.Add(rankings.Packages, pkgA, 1024)
			s.rankings.Add(rankings.Clients, a, 1024)
		}
		for range 2 {
			s.rankings.Add(rankings.Packages, pkgB, 1<<20)
			s.rankings.Add(rankings.Clients, b, 1<<20)
		}
		time.Sleep(time.Hour)
		for _, tc := range []struct{ kind, sort, first, second string }{
			{"packages", "requests", pkgA, pkgB}, {"packages", "bytes", pkgB, pkgA}, {"clients", "requests", a, b}, {"clients", "bytes", b, a},
		} {
			for _, window := range []string{"24h", "7d", "30d"} {
				w := trafficRequest(s, "GET", "/api/cache/rankings?kind="+tc.kind+"&sort="+tc.sort+"&window="+window+"&limit=2", "rank-test")
				var report rankings.Report
				if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
					t.Fatal(err)
				}
				if w.Code != http.StatusOK || len(report.Rows) != 2 || report.Rows[0].Key != tc.first || report.Rows[1].Key != tc.second || report.Approximate || report.Coverage.CoveredSeconds != 3600 || report.Window != window || report.To.Minute() != 0 {
					t.Fatal(report)
				}
				row := report.Rows[0]
				if tc.sort == "requests" && (row.Requests != (rankings.Bounds{Lower: 10, Upper: 10}) || row.Bytes.Lower != 10240) || tc.sort == "bytes" && (row.Bytes != (rankings.Bounds{Lower: 2 << 20, Upper: 2 << 20}) || row.Requests.Lower != 2) {
					t.Fatal(row)
				}
				for _, rawIP := range []string{ipA, ipB} {
					if strings.Contains(w.Body.String(), rawIP) {
						t.Fatal("raw address in ranking response")
					}
				}
			}
		}
		for _, path := range []string{"/metrics", "/", "/traffic", "/rankings", "/api/cache/traffic"} {
			w := trafficRequest(s, "GET", path, "rank-test")
			if w.Code != 200 {
				t.Fatalf("%s: %d", path, w.Code)
			}
			for _, identity := range []string{pkgA, pkgB, a, b} {
				if strings.Contains(w.Body.String(), identity) {
					t.Fatalf("ranking key in %s", path)
				}
			}
		}
	})
}

func TestRankingsOfflineCommands(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rankings")
	open := func() *rankings.Store {
		s, err := rankings.Open(true, true, dir, "peer")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	defer func() { _ = s.Close() }()
	run := func(cmd, input string) (string, error) {
		var out bytes.Buffer
		err := RunRankings([]string{cmd, "--dir", dir}, strings.NewReader(input), &out)
		return strings.TrimSpace(out.String()), err
	}
	expected := traffic.ClientID(s.ClientKey(), netip.MustParseAddr("192.0.2.97"))
	got, err := run("identify", "::ffff:192.0.2.97\n")
	if err != nil || got != expected {
		t.Fatalf("identify %q, %v", got, err)
	}
	if _, err := run("clear-clients", ""); err == nil {
		t.Fatal("erased active client key")
	}
	for _, input := range []string{"192.0.2.97\n192.0.2.98", "fe80::1%zone", strings.Repeat("1", 129)} {
		out, err := run("identify", input)
		if err == nil || out != "" || strings.Contains(err.Error(), input) {
			t.Fatal("invalid identify input")
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := run("clear-clients", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := run("identify", "192.0.2.97"); err == nil {
		t.Fatal("read erased key")
	}
	s = open()
	if got, err := run("identify", "192.0.2.97"); err != nil || got == expected {
		t.Fatalf("key rotation failed: %s %v", got, err)
	}
	if _, err := run("unknown", ""); err == nil {
		t.Fatal("accepted unknown subcommand")
	}
}
