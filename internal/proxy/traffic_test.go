// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/sharedcache"
	"github.com/soulteary/apt-proxy/internal/traffic"
	httpcache "github.com/soulteary/httpcache-kit/v4"
)

type trafficTotals struct {
	mu         sync.Mutex
	group      traffic.Group
	upstream   uint64
	requests   map[traffic.Outcome]int
	downstream map[traffic.Outcome]uint64
}

func newTrafficTotals() *trafficTotals {
	return &trafficTotals{requests: make(map[traffic.Outcome]int), downstream: make(map[traffic.Outcome]uint64)}
}

func (s *trafficTotals) RecordUpstream(group traffic.Group, n uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.group = group
	s.upstream += n
}

func (s *trafficTotals) RecordResponse(group traffic.Group, outcome traffic.Outcome, n uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.group = group
	s.requests[outcome]++
	s.downstream[outcome] += n
}

// Prime a package, wait for asynchronous publication, and fetch both a whole
// and a partial cached response. A mirror's own X-Cache must never affect the
// classification of this proxy's responses.
func TestTrafficColdWarmAndRange(t *testing.T) {
	const size = 10 << 20
	stats := newTrafficTotals()
	const tag = `"package-v1"`
	var validations atomic.Int64
	packageData := strings.Repeat("a", size)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", tag)
		if r.Header.Get("If-None-Match") == tag {
			validations.Add(1)
			w.Header().Set("Cache-Control", "public, max-age=3600")
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=0")
		w.Header().Set("Content-Length", strconv.Itoa(size))
		w.Header().Set("X-Cache", "HIT")
		_, _ = io.WriteString(w, packageData)
	}))
	t.Cleanup(origin.Close)
	st := newTestState()
	st.SetMirror(distro.TypeUbuntu, origin.URL+"/ubuntu/")
	ps, err := NewPackageStruct(Options{State: st, Registry: newTestRegistry(), Mode: distro.TypeUbuntu, Traffic: stats})
	if err != nil {
		t.Fatal(err)
	}
	cache, err := httpcache.NewDiskCacheWithConfig(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cached := httpcache.NewHandlerWithOptions(cache, ps.Handler, nil)
	cached.Shared = true
	ps.Handler = cached
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := cached.Shutdown(ctx); err != nil {
			t.Error(err)
		}
		if err := cache.Close(); err != nil {
			t.Error(err)
		}
	})
	for i, rangeHeader := range []string{"", "", "bytes=0-1048575"} {
		req := httptest.NewRequest(http.MethodGet, "http://proxy/ubuntu/pool/package.deb", nil)
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		rec := httptest.NewRecorder()
		ps.ServeHTTP(rec, req)
		sizeWant := size
		status := 200
		if rangeHeader != "" {
			sizeWant = 1 << 20
			status = 206
		}
		if rec.Code != status || rec.Body.Len() != sizeWant {
			t.Fatalf("response %d: status %d, bytes %d", i, rec.Code, rec.Body.Len())
		}
		if i == 0 {
			deadline := time.Now().Add(5 * time.Second)
			for cache.Stats().ItemCount == 0 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if cache.Stats().ItemCount == 0 {
				t.Fatal("cold response was not published")
			}
		}
	}
	// The first warm GET revalidated the stale entry with a bodyless 304.
	// Fresh client validators and HEAD then use the same cached object.
	for _, tc := range []struct {
		method string
		status int
	}{{http.MethodGet, http.StatusNotModified}, {http.MethodHead, http.StatusOK}} {
		req := httptest.NewRequest(tc.method, "http://proxy/ubuntu/pool/package.deb", nil)
		if tc.method == http.MethodGet {
			req.Header.Set("If-None-Match", tag)
		}
		rec := httptest.NewRecorder()
		ps.ServeHTTP(rec, req)
		if rec.Code != tc.status || rec.Body.Len() != 0 {
			t.Fatalf("%s: status %d, bytes %d", tc.method, rec.Code, rec.Body.Len())
		}
	}
	if got := validations.Load(); got != 1 {
		t.Fatalf("origin validations = %d, want 1", got)
	}
	if stats.group != (traffic.Group{Kind: "repository", ID: "ubuntu"}) || stats.upstream != size ||
		stats.requests[traffic.Hit] != 4 || stats.requests[traffic.Miss] != 1 || len(stats.requests) != 2 ||
		stats.downstream[traffic.Hit] != 11<<20 || stats.downstream[traffic.Miss] != size {
		t.Fatalf("group=%v upstream=%d requests=%v downstream=%v", stats.group, stats.upstream, stats.requests, stats.downstream)
	}
}

func TestTrafficRedirectAndPrivateBypass(t *testing.T) {
	const body = "redirected package"
	net := newScriptedNetwork().
		on(redirectOriginURL, redirectTo(302, redirectCDNURL)).
		on(redirectCDNURL, content(body, "X-Cache", "HIT"))
	ps := redirectProxy(t, net, true, "https://"+redirectOrigin)
	stats := newTrafficTotals()
	ps.traffic = stats
	if w := requestThrough(ps, "GET", redirectOriginURL, nil); w.Code != 200 || w.Body.String() != body || w.Header().Get("X-Cache") != "" {
		t.Fatalf("uncached proxy response: %d %q %v", w.Code, w.Body, w.Header())
	}
	if stats.group != (traffic.Group{Kind: "passthrough"}) || stats.upstream != uint64(len("moved")+len(body)) || stats.requests[traffic.Other] != 1 || stats.downstream[traffic.Other] != uint64(len(body)) {
		t.Fatalf("redirect traffic %v %d %v %v", stats.group, stats.upstream, stats.requests, stats.downstream)
	}

	policy, err := sharedcache.New(&sharedcache.Config{Repositories: []sharedcache.Repository{{ID: "archive", Bases: []string{"https://" + redirectOrigin + "/"}}}})
	if err != nil {
		t.Fatal(err)
	}
	ps.Handler = policy.WrapHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("private request reached shared cache") }), ps.Handler)
	w := requestThrough(ps, "GET", redirectOriginURL, http.Header{"Authorization": {"Bearer test"}})
	if w.Code != 200 || stats.requests[traffic.Skip] != 1 || stats.downstream[traffic.Skip] != uint64(len(body)) {
		t.Fatalf("private bypass %d %v %v", w.Code, stats.requests, stats.downstream)
	}

	previous := stats.upstream
	w = requestThrough(ps, "GET", redirectOriginURL, http.Header{"Authorization": {"Bearer test"}, "Cache-Control": {"only-if-cached"}})
	if w.Code != 504 || stats.requests[traffic.Other] != 2 || stats.upstream != previous {
		t.Fatalf("cache-only outcome %d %v %d", w.Code, stats.requests, stats.upstream)
	}
}

func TestTrafficOfficialAndExplicitMarkers(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		entries := []string{}
		want := traffic.Group{Kind: "repository", ID: "debian"}
		if explicit {
			entries = append(entries, "deb.debian.org")
			want = traffic.Group{Kind: "passthrough"}
		}
		ps, _ := passthroughProxy(t, entries...)
		stats := newTrafficTotals()
		ps.traffic = stats
		w := requestThrough(ps, "GET", "http://HTTPS///deb.debian.org/debian/dists/forky/InRelease", nil)
		if w.Code != 200 || stats.group != want || stats.upstream == 0 {
			t.Fatalf("marker explicit=%t: %d %v %d", explicit, w.Code, stats.group, stats.upstream)
		}
		requestThrough(ps, "GET", "http://HTTPS///unmatched.example/path", nil)
		requestThrough(ps, "POST", "http://HTTPS///deb.debian.org/debian/dists/forky/InRelease", nil)
		if stats.requests[traffic.Other] != 1 {
			t.Fatal("refusals entered repository totals")
		}
	}
}

func TestTrafficGzipBodies(t *testing.T) {
	body := strings.Repeat("package metadata", 256)
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := io.WriteString(gz, body); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "gzip" {
			t.Errorf("origin received Accept-Encoding %q", r.Header.Get("Accept-Encoding"))
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(compressed.Len()))
		_, _ = w.Write(compressed.Bytes())
	}))
	t.Cleanup(origin.Close)
	for _, tc := range []struct {
		name, encoding, wantBody string
	}{
		{"automatic", "", body},
		{"explicit", "gzip", compressed.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stats := newTrafficTotals()
			st := newTestState()
			st.SetMirror(distro.TypeUbuntu, origin.URL+"/ubuntu/")
			ps, err := NewPackageStruct(Options{State: st, Registry: newTestRegistry(), Mode: distro.TypeUbuntu, Traffic: stats})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodGet, mutableTestIndex, nil)
			if tc.encoding != "" {
				r.Header.Set("Accept-Encoding", tc.encoding)
			}
			w := httptest.NewRecorder()
			ps.ServeHTTP(w, r)
			if w.Code != 200 || w.Body.String() != tc.wantBody || w.Header().Get("Content-Encoding") != tc.encoding {
				t.Fatalf("status %d, encoding %q, body length %d", w.Code, w.Header().Get("Content-Encoding"), w.Body.Len())
			}
			want := uint64(len(tc.wantBody))
			if stats.upstream != want || stats.downstream[traffic.Other] != want || stats.requests[traffic.Other] != 1 {
				t.Fatalf("upstream %d, downstream %v, requests %v", stats.upstream, stats.downstream, stats.requests)
			}
		})
	}
}

func TestTrafficEarlyHintsUsesFinalResponse(t *testing.T) {
	const body = "package"
	var originCalls atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originCalls.Add(1)
		w.Header().Set("Link", "</metadata>; rel=preload")
		w.Header().Set("X-Cache", "HIT")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		w.Header().Del("X-Cache")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(origin.Close)
	stats := newTrafficTotals()
	server, _ := budgetedProxyServer(t, func(o *Options) {
		o.State.SetMirror(distro.TypeUbuntu, origin.URL+"/ubuntu/")
		o.Traffic = stats
	})
	var hints atomic.Int64
	trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
		if code == http.StatusEarlyHints && h.Get("Link") != "" {
			hints.Add(1)
		}
		return nil
	}}
	for _, want := range []string{"MISS", "HIT"} {
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, server.URL+immutableTestPackage, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK || string(got) != body ||
			res.Header.Get("X-Cache") != want || res.Header.Get("Link") != "" || hints.Load() != 1 {
			t.Fatalf("want %s, status %d, headers %v, body %q, hints %d, error %v", want, res.StatusCode, res.Header, got, hints.Load(), err)
		}
	}
	server.Close() // Wait for the deferred request accounting.
	if originCalls.Load() != 1 || stats.upstream != uint64(len(body)) || len(stats.requests) != 2 ||
		stats.requests[traffic.Miss] != 1 || stats.requests[traffic.Hit] != 1 ||
		stats.downstream[traffic.Miss] != uint64(len(body)) || stats.downstream[traffic.Hit] != uint64(len(body)) {
		t.Fatalf("origin calls %d, upstream %d, requests %v, downstream %v", originCalls.Load(), stats.upstream, stats.requests, stats.downstream)
	}
}
