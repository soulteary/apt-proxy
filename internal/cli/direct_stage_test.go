//go:build linux || darwin

package cli

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/soulteary/apt-proxy/internal/config"
	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/sharedcache"
	httpcache "github.com/soulteary/httpcache-kit/v4"
)

func stageRepositoryConfig(t *testing.T, origin string, enabled *bool) *config.Config {
	t.Helper()
	cfg := withTestMirrors(&config.Config{
		CacheDir: t.TempDir(), Mode: distro.TypeUbuntu,
		Cache:      config.CacheConfig{DirectStage: enabled},
		Resources:  config.ResourceConfig{MaxObjectMB: 3, MaxActiveDownloads: 1, TotalTempMB: 1, MinFreeMB: 1},
		Statistics: config.StatisticsConfig{Mode: "memory"},
	})
	cfg.Mirrors.Ubuntu = origin + "/ubuntu/"
	cfg.SharedCache = &sharedcache.Config{Repositories: []sharedcache.Repository{{ID: "public", Bases: []string{cfg.Mirrors.Ubuntu}}}}
	return cfg
}

func stageURL(kind string, b []byte) string {
	if strings.HasPrefix(kind, "byhash") {
		return fmt.Sprintf("/ubuntu/dists/test/main/binary-amd64/by-hash/SHA256/%x", sha256.Sum256(b))
	}
	return "/ubuntu/pool/main/p/pkg/pkg_1_amd64.deb"
}

func stageHTTPServer(t *testing.T, cfg *config.Config) (*Server, *httptest.Server, func()) {
	t.Helper()
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(s.newHandler())
	web.Client().Timeout = 10 * time.Second
	stop := sync.OnceFunc(func() {
		web.Close()
		if err := s.shutdown(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	return s, web, stop
}

func stageGET(t *testing.T, web *httptest.Server, path string) *http.Response {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, web.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := web.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func assertStageGET(t *testing.T, s *Server, web *httptest.Server, path string, body []byte, label, trailer string) http.Header {
	t.Helper()
	res := stageGET(t, web, path) //nolint:bodyclose // assertRepositoryStagingResponse drains and closes the body.
	assertRepositoryStagingResponse(t, s, res, body, label, trailer)
	return res.Header
}

func writeStageRepresentation(w http.ResponseWriter, kind string, body []byte) {
	w.Header().Set("Cache-Control", "public, max-age=3600")
	if kind == "known" || kind == "byhash-fixed" {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	} else {
		if kind == "unknown" {
			w.Header().Set("Trailer", "X-Repository-Trailer")
		}
		w.(http.Flusher).Flush()
	}
	_, _ = w.Write(body)
	if kind == "unknown" {
		w.Header().Set("X-Repository-Trailer", "complete")
	}
}

// One file fits this application's 1 MiB cap, two do not. The cold request,
// warm hit and a hit after cache restart must all deliver the same entity.
func TestDirectStageAdmissionAndRestart(t *testing.T) {
	for _, name := range []string{"known", "unknown", "byhash", "byhash-fixed", "unknown-deferred", "byhash-deferred", "byhash-fixed-deferred"} {
		t.Run(name, func(t *testing.T) {
			kind, deferred := strings.CutSuffix(name, "-deferred")
			body := bytes.Repeat([]byte("0123456789abcdef"), 44<<10)
			var calls atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				writeStageRepresentation(w, kind, body)
			}))
			defer origin.Close()
			var peer string
			if strings.HasPrefix(kind, "byhash") {
				mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.WriteHeader(http.StatusBadGateway)
				}))
				defer mirror.Close()
				peer = mirror.URL + "/ubuntu/"
			}
			synctest.Test(t, func(t *testing.T) {
				on := true
				cfg := stageRepositoryConfig(t, origin.URL, &on)
				cfg.Cache.DeferUnknownSHA256 = &deferred
				if peer != "" {
					repo := &cfg.SharedCache.Repositories[0]
					repo.Bases = append(repo.Bases, peer)
				}
				path := stageURL(kind, body)
				s, web, stop := stageHTTPServer(t, cfg)
				header := assertStageGET(t, s, web, path, body, "MISS", "ADMITTED")
				if kind == "unknown" && header.Get("X-Repository-Trailer") != "complete" {
					t.Fatal("verified trailer lost")
				}
				usage, cache := s.resources.Stats(), s.cache.Stats()
				if cache.ItemCount != 1 || usage.PeakTemporaryBytes != cache.TotalSize || cache.TotalSize <= int64(len(body)) {
					t.Fatalf("one temporary body plus its serialized header: usage=%+v cache=%+v", usage, cache)
				}
				assertStageGET(t, s, web, path, body, "HIT", "")
				stop()
				if peer != "" {
					cfg.Mirrors.Ubuntu = peer
				}
				reopened, web, stopAgain := stageHTTPServer(t, cfg)
				assertStageGET(t, reopened, web, path, body, "HIT", "")
				stopAgain()
				if calls.Load() != 1 {
					t.Fatalf("origin requests: %d", calls.Load())
				}
				// All HTTP connections have closed. Rotate the statistics bucket on
				// the test clock so the ordinary report includes these transactions.
				time.Sleep(5 * time.Minute)
				before := s.traffic.Report(24 * time.Hour).Totals
				after := reopened.traffic.Report(24 * time.Hour).Totals
				n := uint64(len(body))
				if before == nil || after == nil || before.UpstreamBytes != n || before.DownstreamBytes.Miss != n || before.DownstreamBytes.Hit != n || before.Requests.Total != 2 ||
					after.UpstreamBytes != 0 || after.DownstreamBytes.Hit != n || after.Requests.Total != 1 {
					t.Fatalf("traffic across MISS/HIT/restart: before=%+v after=%+v", before, after)
				}
			})
		})
	}
}

func TestDirectStageFallbackKeepsOverlappingCharges(t *testing.T) {
	body := bytes.Repeat([]byte("data"), 176<<10)
	for _, tc := range []struct {
		name, kind           string
		enabled, coordinated bool
	}{
		{"default", "unknown", false, false},
		{"coordinated", "byhash", true, true},
		{"unavailable-directory", "unknown", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				writeStageRepresentation(w, tc.kind, body)
			}))
			defer origin.Close()
			cfg := stageRepositoryConfig(t, origin.URL, nil)
			if tc.enabled {
				cfg.Cache.DirectStage = &tc.enabled
			}
			if tc.coordinated {
				cfg.SharedCache.CoordinationDir = t.TempDir()
			}
			s, web, _ := stageHTTPServer(t, cfg)
			if tc.name == "unavailable-directory" {
				staging := filepath.Join(cfg.CacheDir, "staging", "v1")
				if err := os.MkdirAll(staging, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(staging, "direct"), []byte("unavailable"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				assertStageGET(t, s, web, stageURL(tc.kind, body), body, "MISS", "SKIP")
			}
			if calls.Load() != 2 || s.cache.Stats().ItemCount != 0 || s.resources.Stats().PeakTemporaryBytes > 1<<20 {
				t.Fatalf("fallback admission: calls=%d cache=%+v usage=%+v", calls.Load(), s.cache.Stats(), s.resources.Stats())
			}
		})
	}
}

func TestDirectStageCoalescesVerification(t *testing.T) {
	const clients = 32
	for _, kind := range []string{"unknown", "byhash"} {
		t.Run(kind, func(t *testing.T) {
			payload := strings.Repeat("verified", 8<<10)
			var calls atomic.Int32
			release := make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				<-release
				writeStageRepresentation(w, kind, []byte(payload))
			}))
			defer origin.Close()
			defer resume()
			on := true
			s, _, _ := stageHTTPServer(t, stageRepositoryConfig(t, origin.URL, &on))
			metrics := &repositoryMissStatsMetrics{seen: make(chan struct{}, clients)}
			s.cacheProxy.SetMetrics(metrics)
			results := make(chan sharedResult, clients)
			for range clients {
				go func() { results <- getShared(s, stageURL(kind, []byte(payload))) }()
			}
			for range clients {
				awaitSharedSignal(t, metrics.seen, "not all clients observed the initial cold miss")
			}
			resume()
			for range clients {
				got := <-results
				if got.err != nil || got.status != 200 || got.body != payload {
					t.Fatalf("coalesced client got %d, %d bytes, %v", got.status, len(got.body), got.err)
				}
			}
			httpcache.Writes.Wait()
			usage := s.resources.Stats()
			if calls.Load() != 1 || s.cache.Stats().ItemCount != 1 || usage.ActiveDownloads != 0 ||
				usage.TemporaryBytes != 0 || usage.PeakTemporaryBytes != s.cache.Stats().TotalSize {
				t.Fatalf("coalesced fill origin=%d cache=%+v usage=%+v", calls.Load(), s.cache.Stats(), usage)
			}
		})
	}
}

func TestDirectStageCrashRecovery(t *testing.T) {
	const rootEnv = "APT_PROXY_TEST_DIRECT_STAGE_ROOT"
	const originEnv = "APT_PROXY_TEST_DIRECT_STAGE_ORIGIN"
	const partialPath = "/ubuntu/pool/interrupted.deb"
	const warmPath = "/ubuntu/pool/previous.deb"
	on := true
	if root := os.Getenv(rootEnv); root != "" {
		cfg := stageRepositoryConfig(t, os.Getenv(originEnv), &on)
		cfg.CacheDir = root
		_, web, _ := stageHTTPServer(t, cfg)
		r := stageGET(t, web, partialPath)
		_ = r.Body.Close()
		t.Fatal("incomplete download exposed headers")
	}
	complete := bytes.Repeat([]byte("body"), 32<<10)
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == partialPath && hits.Add(1) == 1 {
			writeStageRepresentation(w, "unknown", complete[:len(complete)/2])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		writeStageRepresentation(w, "unknown", complete)
	}))
	defer origin.Close()
	cfg := stageRepositoryConfig(t, origin.URL, &on)
	s, web, stop := stageHTTPServer(t, cfg)
	assertStageGET(t, s, web, warmPath, complete, "MISS", "ADMITTED")
	stop()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDirectStageCrashRecovery$")
	cmd.Env = append(os.Environ(), rootEnv+"="+cfg.CacheDir, originEnv+"="+origin.URL)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	pattern := filepath.Join(cfg.CacheDir, "staging", "v1", "direct", "body-*")
	deadline := time.Now().Add(10 * time.Second)
	for {
		files, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 1 {
			if info, err := os.Stat(files[0]); err == nil && info.Size() == int64(len(complete)/2) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("child never staged the partial mirror response")
		}
		time.Sleep(time.Millisecond)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("child exited normally")
	}
	s, web, _ = stageHTTPServer(t, cfg)
	if files, err := filepath.Glob(pattern); err != nil || len(files) != 0 {
		t.Fatalf("orphan after startup: %v %v", files, err)
	}
	assertStageGET(t, s, web, warmPath, complete, "HIT", "")
	assertStageGET(t, s, web, partialPath, complete, "MISS", "ADMITTED")
	assertStageGET(t, s, web, partialPath, complete, "HIT", "")
	if hits.Load() != 2 {
		t.Fatalf("interrupted package reached mirror %d times", hits.Load())
	}
}

func TestDirectStagePreverificationFailure(t *testing.T) {
	const good = "verified bytes"
	data := []byte(good)
	for _, tc := range []struct {
		name, kind string
		status     int
	}{
		{"wrong-digest", "byhash", 502}, {"short-declared-body", "byhash", 502}, {"encoded", "byhash", 502},
		{"incomplete-chunk", "unknown", 502}, {"legacy-spool-limit", "unknown", 502},
		{"headroom-unknown", "unknown", 503}, {"headroom-byhash", "byhash", 503},
		{"wrong-digest-deferred", "byhash", 502}, {"wrong-digest-fixed-deferred", "byhash-fixed", 502},
		{"incomplete-chunk-deferred", "unknown", 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, deferred := strings.CutSuffix(tc.name, "-deferred")
			var calls atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Cache-Control", "public, max-age=3600")
				switch name {
				case "wrong-digest", "wrong-digest-fixed":
					writeStageRepresentation(w, tc.kind, []byte("verified byte!"))
				case "short-declared-body":
					w.Header().Set("Content-Length", strconv.Itoa(len(data)+1))
					_, _ = w.Write(data)
				case "encoded":
					w.Header().Set("Content-Encoding", "gzip")
					writeStageRepresentation(w, tc.kind, data)
				case "incomplete-chunk":
					w.(http.Flusher).Flush()
					_, _ = w.Write(data)
					w.(http.Flusher).Flush()
					panic(http.ErrAbortHandler)
				case "legacy-spool-limit":
					writeStageRepresentation(w, tc.kind, bytes.Repeat([]byte{'z'}, (1<<20)+1))
				default:
					writeStageRepresentation(w, tc.kind, data)
				}
			}))
			defer origin.Close()
			on := true
			cfg := stageRepositoryConfig(t, origin.URL, &on)
			cfg.Cache.DeferUnknownSHA256 = &deferred
			cfg.Resources.TotalTempMB = 3
			if tc.status == 503 {
				cfg.Resources.MinFreeMB = 1 << 40
			}
			if tc.name == "legacy-spool-limit" {
				cfg.Download.MaxSpoolMB = 1
			}
			s, web, _ := stageHTTPServer(t, cfg)
			for range 2 {
				res := stageGET(t, web, stageURL(tc.kind, data))
				b, err := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if err != nil || res.StatusCode != tc.status || len(b) != 0 {
					t.Fatalf("failure exposed body: status=%d n=%d err=%v", res.StatusCode, len(b), err)
				}
				if tc.status == 503 && res.Header.Get("Retry-After") != "1" {
					t.Fatalf("missing Retry-After: %v", res.Header)
				}
				httpcache.Writes.Wait()
				usage := s.resources.Stats()
				if usage.ActiveDownloads != 0 || usage.TemporaryBytes != 0 || s.cache.Stats().ItemCount != 0 {
					t.Fatalf("failed verification left state: %+v %+v", usage, s.cache.Stats())
				}
				if files, err := filepath.Glob(filepath.Join(cfg.CacheDir, "staging", "v1", "direct", "body-*")); err != nil || len(files) != 0 {
					t.Fatalf("unpublished bodies after error: %v %v", files, err)
				}
			}
			if calls.Load() != 2 {
				t.Fatalf("failed response reused: %d origin requests", calls.Load())
			}
		})
	}
}

func TestDirectStageFixedLengthTruncation(t *testing.T) {
	part := bytes.Repeat([]byte{'a'}, 64<<10)
	full := append(bytes.Clone(part), 'z')
	paused := make(chan struct{})
	resume := sync.OnceFunc(func() { close(paused) })
	var calls atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			writeStageRepresentation(w, "known", full)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("Content-Length", strconv.Itoa(len(full)))
		_, _ = w.Write(part)
		w.(http.Flusher).Flush()
		<-paused
	}))
	defer origin.Close()
	defer resume()
	on := true
	cfg := stageRepositoryConfig(t, origin.URL, &on)
	s, web, _ := stageHTTPServer(t, cfg)
	path := stageURL("known", full)
	r := stageGET(t, web, path)
	defer func() { _ = r.Body.Close() }()
	var first [1]byte
	if _, err := io.ReadFull(r.Body, first[:]); err != nil || first[0] != part[0] {
		t.Fatalf("first byte before mirror completion: %q, %v", first, err)
	}
	resume()
	sent, err := io.ReadAll(r.Body)
	if err == nil || r.StatusCode != http.StatusOK || !bytes.HasPrefix(part[1:], sent) {
		t.Fatalf("truncated transfer status=%d, bytes=%d, err=%v", r.StatusCode, 1+len(sent), err)
	}
	httpcache.Writes.Wait()
	if usage := s.resources.Stats(); usage.ActiveDownloads != 0 || usage.TemporaryBytes != 0 || s.cache.Stats().ItemCount != 0 {
		t.Fatalf("truncated fill: usage=%+v cache=%+v", usage, s.cache.Stats())
	}
	assertStageGET(t, s, web, path, full, "MISS", "ADMITTED")
	assertStageGET(t, s, web, path, full, "HIT", "")
	if calls.Load() != 2 {
		t.Fatalf("origin requests=%d", calls.Load())
	}
}

func TestDirectStageConcurrentVerificationBudget(t *testing.T) {
	body := bytes.Repeat([]byte{'b'}, 704<<10)
	firstPath, secondPath := stageURL("byhash", body), stageURL("unknown", body)
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	var firstCalls, secondCalls atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == firstPath {
			firstCalls.Add(1)
			writeStageRepresentation(w, "byhash", body)
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		secondCalls.Add(1)
		writeStageRepresentation(w, "unknown", body)
	}))
	defer origin.Close()
	defer resume()
	on := true
	cfg := stageRepositoryConfig(t, origin.URL, &on)
	cfg.Resources.MaxActiveDownloads = 2
	s, web, _ := stageHTTPServer(t, cfg)
	type response struct {
		res *http.Response
		err error
	}
	result := make(chan response)
	done := make(chan struct{})
	defer close(done)
	go func() {
		r, err := web.Client().Get(web.URL + firstPath)
		select {
		case result <- response{r, err}:
		case <-done:
			if r != nil {
				_ = r.Body.Close()
			}
		}
	}()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for s.resources.Stats().ByKind[sharedcache.StageByHash] != int64(len(body)) {
		select {
		case <-deadline.C:
			t.Fatal("by-hash did not reserve its verification file")
		case <-tick.C:
		case got := <-result:
			if got.res != nil {
				_ = got.res.Body.Close()
			}
			t.Fatalf("by-hash responded before verification: %v", got.err)
		}
	}
	rejected := stageGET(t, web, secondPath)
	b, err := io.ReadAll(rejected.Body)
	_ = rejected.Body.Close()
	if err != nil || len(b) != 0 || rejected.StatusCode != 503 || rejected.Header.Get("Retry-After") != "1" {
		t.Fatalf("contending spool: status=%d bytes=%d err=%v", rejected.StatusCode, len(b), err)
	}
	if usage := s.resources.Stats(); usage.ActiveDownloads != 1 || usage.TemporaryBytes != int64(len(body)) || usage.PeakTemporaryBytes > 1<<20 {
		t.Fatalf("incorrect charge after refusal: %+v", usage)
	}
	resume()
	first := <-result
	if first.err != nil {
		t.Fatal(first.err)
	}
	assertRepositoryStagingResponse(t, s, first.res, body, "MISS", "ADMITTED")
	assertStageGET(t, s, web, secondPath, body, "MISS", "ADMITTED")
	assertStageGET(t, s, web, secondPath, body, "HIT", "")
	if firstCalls.Load() != 1 || secondCalls.Load() != 2 {
		t.Fatalf("mirror requests by-hash=%d ordinary=%d", firstCalls.Load(), secondCalls.Load())
	}
}
