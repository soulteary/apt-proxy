// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/rankings"
	"github.com/soulteary/apt-proxy/internal/traffic"
)

type rankingCounts struct{ requests, bytes uint64 }
type collectedRankings struct {
	mu   sync.Mutex
	rows map[rankings.Kind]map[string]rankingCounts
}

func newCollectedRankings() *collectedRankings {
	return &collectedRankings{rows: map[rankings.Kind]map[string]rankingCounts{rankings.Packages: {}, rankings.Clients: {}}}
}

func (s *collectedRankings) RecordDownload(client, pkg rankings.Attribution, n uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if client.Eligible {
		s.add(rankings.Clients, client.Key, n)
	}
	if pkg.Eligible {
		s.add(rankings.Packages, pkg.Key, n)
	}
}

func (s *collectedRankings) add(kind rankings.Kind, key string, n uint64) {
	row := s.rows[kind][key]
	row.requests++
	row.bytes += n
	s.rows[kind][key] = row
}

func TestConcurrentRepositoryRankings(t *testing.T) {
	const clients = 16
	const data = "package data"
	var calls atomic.Int64
	release := make(chan struct{})
	originArrived := make(chan struct{}, 1)
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case originArrived <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = io.WriteString(w, data)
	}))
	t.Cleanup(origin.Close)
	hits := newCollectedRankings()
	key := [32]byte{42}
	backend, _ := budgetedProxyServer(t, func(o *Options) {
		o.State.SetMirror(distro.TypeUbuntu, origin.URL+"/ubuntu/")
		o.Rankings = traffic.NewRankingObserver(hits, true, &key, nil)
	})
	entered := make(chan struct{}, clients+3)
	cancelDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		if r.Header.Get("X-Test-Cancel") != "" {
			defer close(cancelDone)
		}
		backend.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 10 * time.Second
	url := server.URL + immutableTestPackage
	type result struct {
		outcome       string
		status, bytes int
		err           error
	}
	request := func(ctx context.Context, method string, headers http.Header) result {
		r, err := http.NewRequestWithContext(ctx, method, url, nil)
		if err != nil {
			return result{err: err}
		}
		r.Header = headers
		res, err := client.Do(r)
		if err != nil {
			return result{err: err}
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		return result{res.Header.Get("X-Cache"), res.StatusCode, len(b), err}
	}
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for request")
		}
	}
	results := make(chan result, clients)
	for range clients {
		go func() { results <- request(t.Context(), "GET", nil) }()
	}
	for range clients {
		wait(entered)
	}
	wait(originArrived)
	// Cancel one more client while the cold leader is still awaiting its origin.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := make(chan result, 1)
	go func() { canceled <- request(ctx, "GET", http.Header{"X-Test-Cancel": {"1"}}) }()
	wait(entered)
	cancel()
	if got := <-canceled; got.err == nil {
		t.Fatalf("canceled request succeeded: %+v", got)
	}
	wait(cancelDone)
	unblock()
	var miss, hit int
	for range clients {
		got := <-results
		if got.err != nil || got.status != 200 || got.bytes != len(data) {
			t.Fatalf("GET: %+v", got)
		}
		switch got.outcome {
		case "HIT":
			hit++
		case "MISS":
			miss++
		default:
			t.Fatalf("GET cache outcome %q", got.outcome)
		}
	}
	if miss != 1 || hit != clients-1 {
		t.Fatalf("concurrent GETs: MISS=%d HIT=%d", miss, hit)
	}
	if got := request(t.Context(), "GET", http.Header{"Range": {"bytes=1-3"}}); got.err != nil || got.status != 206 || got.bytes != 3 || got.outcome != "HIT" {
		t.Fatalf("Range: %+v", got)
	}
	if got := request(t.Context(), "HEAD", nil); got.err != nil || got.status != 200 || got.bytes != 0 || got.outcome != "HIT" {
		t.Fatalf("HEAD: %+v", got)
	}
	server.Close()
	peer := netip.MustParseAddrPort(server.Listener.Addr().String()).Addr()
	clientID := traffic.ClientID(key, peer)
	if calls.Load() != 1 || len(hits.rows[rankings.Packages]) != 1 || len(hits.rows[rankings.Clients]) != 1 ||
		hits.rows[rankings.Packages]["ubuntu/demo"] != (rankingCounts{clients, (clients-1)*uint64(len(data)) + 3}) ||
		hits.rows[rankings.Clients][clientID] != (rankingCounts{clients + 3, clients*uint64(len(data)) + 3}) {
		t.Fatalf("origin calls %d, rankings %v", calls.Load(), hits.rows)
	}
}

func TestOfficialPackageRankingUsesAcceptedRoute(t *testing.T) {
	for _, tc := range []struct {
		name        string
		allowlist   []string
		wantPackage bool
	}{
		{"official Debian archive", nil, true},
		{"explicit passthrough", []string{"deb.debian.org"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ps, _ := passthroughProxy(t, tc.allowlist...)
			rows := newCollectedRankings()
			ps.rankings = traffic.NewRankingObserver(rows, true, nil, nil)
			ps.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Cache", "HIT")
				_, _ = io.WriteString(w, "package")
			})
			w := requestThrough(ps, "GET", "http://HTTPS///deb.debian.org/debian/pool/main/a/audit/libaudit1_2.3-1_amd64.deb", nil)
			if w.Code != 200 || w.Body.String() != "package" {
				t.Fatalf("response %d %q", w.Code, w.Body)
			}
			row, found := rows.rows[rankings.Packages]["debian/libaudit1"]
			if found != tc.wantPackage || found && row != (rankingCounts{1, 7}) || !found && len(rows.rows[rankings.Packages]) != 0 {
				t.Fatalf("package rows for %s: %v", tc.name, rows.rows[rankings.Packages])
			}
		})
	}
}

func TestPackageRankingsCombineVersionsAndArchitecturesWithinRepository(t *testing.T) {
	const size = 1 << 20
	payload := strings.Repeat("p", size)
	var calls atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("Content-Length", strconv.Itoa(size))
		w.Header().Set("ETag", `"package"`)
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(origin.Close)
	rows := newCollectedRankings()
	server, _ := budgetedProxyServer(t, func(o *Options) {
		o.ModeSet = distro.ModeOf(distro.TypeUbuntu, distro.TypeDebian)
		o.State.SetMirror(distro.TypeUbuntu, origin.URL+"/ubuntu/")
		o.State.SetMirror(distro.TypeDebian, origin.URL+"/debian/")
		o.Rankings = traffic.NewRankingObserver(rows, true, nil, nil)
	})
	const (
		old    = "/ubuntu/pool/main/d/demo/demo_1.0-1_amd64.deb"
		newer  = "/ubuntu/pool/updates/main/d/demo/demo_2.0-2_arm64.deb"
		debian = "/debian/pool/main/d/demo/demo_1.0-1_amd64.deb"
	)
	for _, tc := range []struct {
		method, path, cache string
		headers             http.Header
		status              int
		bytes               int64
	}{
		{"GET", old, "MISS", nil, 200, size},
		{"GET", newer, "MISS", nil, 200, size},
		{"GET", debian, "MISS", nil, 200, size},
		{"GET", old, "HIT", nil, 200, size},
		{"GET", newer, "HIT", http.Header{"Range": {"bytes=0-65535"}}, 206, 64 << 10},
		{"HEAD", newer, "HIT", nil, 200, 0},
		{"GET", newer, "HIT", http.Header{"If-None-Match": {`"package"`}}, 304, 0},
		{"GET", debian, "HIT", nil, 200, size},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, server.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header = tc.headers
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if err != nil || res.StatusCode != tc.status || res.Header.Get("X-Cache") != tc.cache || n != tc.bytes {
			t.Fatalf("%s %s: status %d, cache %q, bytes %d, error %v", tc.method, tc.path, res.StatusCode, res.Header.Get("X-Cache"), n, err)
		}
	}
	server.Close()
	packages := rows.rows[rankings.Packages]
	if calls.Load() != 3 || len(packages) != 2 || packages["ubuntu/demo"] != (rankingCounts{2, size + (64 << 10)}) ||
		packages["debian/demo"] != (rankingCounts{1, size}) {
		t.Fatalf("origin calls %d, package rows %v", calls.Load(), packages)
	}
}
