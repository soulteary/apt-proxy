package cli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/soulteary/apt-proxy/internal/config"
	"github.com/soulteary/apt-proxy/internal/distro"
	httpcache "github.com/soulteary/httpcache-kit/v4"
	"github.com/soulteary/logger-kit/v3"
)

func TestProductionChecksumRejectsUnknownMode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-created")
	_, err := NewServer(&config.Config{CacheDir: dir, Cache: config.CacheConfig{Integrity: "sha257"}})
	if err == nil || !strings.Contains(err.Error(), "integrity") {
		t.Fatalf("unknown integrity policy accepted: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("invalid policy initialized storage before being rejected")
	}
}

func checksumServer(t *testing.T, dir, mirror, mode string) *Server {
	t.Helper()
	s, err := NewServer(&config.Config{CacheDir: dir, Mode: distro.TypeUbuntu, Listen: "127.0.0.1:0", Mirrors: config.MirrorConfig{Ubuntu: mirror + "/ubuntu/"}, Cache: config.CacheConfig{Integrity: mode}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.shutdown() })
	return s
}
func checksumRequest(t *testing.T, s *Server, want, cacheLabel string) {
	t.Helper()
	res, err := s.testRequest(httptest.NewRequest("GET", "/ubuntu/pool/integrity.deb", nil))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	httpcache.Writes.Wait()
	if err != nil || res.StatusCode != 200 || string(body) != want || res.Header.Get("X-Cache") != cacheLabel {
		t.Fatalf("response=%d label=%q body=%q err=%v", res.StatusCode, res.Header.Get("X-Cache"), body, err)
	}
}
func TestProductionChecksumRefetchesSameLengthTampering(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "live", true: "restart"}[restart], func(t *testing.T) {
			var calls atomic.Int32
			const original, updated = "package-original", "package-updated!"
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				payload := original
				if calls.Add(1) > 1 {
					payload = updated
				}
				w.Header().Set("Content-Length", "16")
				w.Header().Set("Cache-Control", "max-age=3600")
				_, _ = io.WriteString(w, payload)
			}))
			defer upstream.Close()
			dir := t.TempDir()
			s := checksumServer(t, dir, upstream.URL, "")
			checksumRequest(t, s, original, "MISS")
			paths, err := filepath.Glob(filepath.Join(dir, "body", "v1", "*"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("body entries=%v %v", paths, err)
			}
			if err := os.WriteFile(paths[0], bytes.Repeat([]byte("x"), len(original)), 0600); err != nil {
				t.Fatal(err)
			}
			if restart {
				if err := s.shutdown(); err != nil {
					t.Fatal(err)
				}
				s = checksumServer(t, dir, upstream.URL, "")
			}
			checksumRequest(t, s, updated, "MISS")
			checksumRequest(t, s, updated, "HIT")
			if calls.Load() != 2 {
				t.Fatalf("checksum refetch origin count=%d", calls.Load())
			}
		})
	}
}
func TestProductionChecksumLegacyMigrationAndExplicitOptOut(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Length", "16")
		w.Header().Set("Cache-Control", "max-age=3600")
		_, _ = io.WriteString(w, "package-original")
	}))
	defer upstream.Close()
	dir := t.TempDir()
	legacy := checksumServer(t, dir, upstream.URL, "none")
	checksumRequest(t, legacy, "package-original", "MISS")
	checksumRequest(t, legacy, "package-original", "HIT")
	headers, err := filepath.Glob(filepath.Join(dir, "header", "v1", "*"))
	if err != nil || len(headers) != 1 {
		t.Fatal("missing legacy entry")
	}
	raw, err := os.ReadFile(headers[0])
	if err != nil || !bytes.HasPrefix(raw, []byte("HTTPCACHE/1 ")) {
		t.Fatalf("explicit opt-out not honored: %q %v", raw, err)
	}
	if err := legacy.shutdown(); err != nil {
		t.Fatal(err)
	}
	verified := checksumServer(t, dir, upstream.URL, "")
	checksumRequest(t, verified, "package-original", "MISS")
	checksumRequest(t, verified, "package-original", "HIT")
	if calls.Load() != 2 {
		t.Fatalf("unverified legacy entry reused after upgrade: upstream=%d", calls.Load())
	}
	raw, err = os.ReadFile(headers[0])
	if err != nil || !bytes.HasPrefix(raw, []byte("HTTPCACHE/2 ")) {
		t.Fatalf("private digest missing after migration: %q %v", raw, err)
	}
}

func TestProductionVaryLookupAcrossRestart(t *testing.T) {
	const path = "/ubuntu/pool/main/v/vary/vary_1_amd64.deb"
	const en, fr = "english", "fr-body"
	var calls atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("Vary", "Accept-Language")
		if r.Header.Get("Accept-Language") == "fr" {
			_, _ = io.WriteString(w, fr)
			return
		}
		_, _ = io.WriteString(w, en)
	}))
	defer origin.Close()
	for _, tc := range []struct {
		name  string
		fast  *bool
		label string
	}{{"strict", nil, "MISS"}, {"metadata", new(true), "HIT"}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			start := func() *Server {
				cfg := withTestMirrors(&config.Config{CacheDir: dir, Mode: distro.TypeUbuntu, Cache: config.CacheConfig{VerifiedSnapshots: new(true), VaryMetadataLookup: tc.fast}})
				cfg.Mirrors.Ubuntu = origin.URL + "/ubuntu/"
				srv, err := NewServer(cfg)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = srv.shutdown() })
				return srv
			}
			issue := func(srv *Server, lang, want, label string) {
				t.Helper()
				req := httptest.NewRequest("GET", path, nil)
				req.Header.Set("Accept-Language", lang)
				res, err := srv.testRequest(req)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(res.Body)
				_ = res.Body.Close()
				httpcache.Writes.Wait()
				if err != nil || res.StatusCode != 200 || res.Header.Get("X-Cache") != label || string(body) != want {
					t.Fatalf("language %s: status=%d cache=%s body=%q err=%v", lang, res.StatusCode, res.Header.Get("X-Cache"), body, err)
				}
			}
			srv := start()
			issue(srv, "en", en, "MISS")
			issue(srv, "fr", fr, "MISS")
			issue(srv, "en", en, "HIT")
			if err := srv.shutdown(); err != nil {
				t.Fatal(err)
			}
			files, err := os.ReadDir(filepath.Join(dir, "body", "v1"))
			if err != nil {
				t.Fatal(err)
			}
			damaged := 0
			for _, file := range files {
				p := filepath.Join(dir, "body", "v1", file.Name())
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				if string(b) == fr {
					if err = os.WriteFile(p, []byte("damaged"), 0600); err != nil {
						t.Fatal(err)
					}
					damaged++
				}
			}
			if damaged != 2 {
				t.Fatalf("expected the base and French bodies to match, found %d", damaged)
			}
			srv = start()
			before := calls.Load()
			issue(srv, "en", en, tc.label)
			got := calls.Load() - before
			if (tc.label == "HIT" && got != 0) || (tc.label == "MISS" && got != 1) {
				t.Fatalf("English request reached origin %d times", got)
			}
			issue(srv, "fr", fr, "MISS")
		})
	}
}

func TestDirectStageConfiguration(t *testing.T) {
	native := runtime.GOOS == "linux" || runtime.GOOS == "darwin"
	for _, tc := range []struct {
		name, backend                   string
		option                          *bool
		coordination, noIntegrity, want bool
	}{
		{name: "omitted"},
		{name: "off", option: new(false)},
		{name: "default backend", option: new(true), want: native},
		{name: "disk", backend: config.StorageBackendDisk, option: new(true), want: native},
		{name: "s3", backend: config.StorageBackendS3, option: new(true)},
		{name: "coordinated", option: new(true), coordination: true},
		{name: "unverified", option: new(true), noIntegrity: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{config: &config.Config{
				Cache:   config.CacheConfig{DirectStage: tc.option},
				Storage: config.StorageConfig{Backend: tc.backend},
			}}
			cache := &httpcache.CacheConfig{Integrity: httpcache.IntegritySHA256, DisableStagingSweep: tc.coordination}
			if tc.noIntegrity {
				cache.Integrity = httpcache.IntegrityDisabled
			}
			s.directStage = s.directStageEnabled(cache)
			if s.directStage != tc.want {
				t.Fatalf("direct staging enabled = %t, want %t", s.directStage, tc.want)
			}
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec := httptest.NewRecorder()
				var logs bytes.Buffer
				s.log = logger.New(logger.Config{Level: logger.InfoLevel, Output: &logs, Format: logger.FormatJSON})
				var flushErr error
				s.accessLog(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusAccepted)
					flushErr = http.NewResponseController(w).Flush()
					if method == http.MethodGet {
						_, _ = io.WriteString(w, "chunk")
					}
				})).ServeHTTP(rec, httptest.NewRequest(method, "/package.deb", nil))
				wantFlush := tc.want && method == http.MethodGet
				if rec.Code != http.StatusAccepted || rec.Flushed != wantFlush ||
					(wantFlush && flushErr != nil) || (!wantFlush && !errors.Is(flushErr, http.ErrNotSupported)) {
					t.Fatalf("%s: status %d, flushed %t, error %v", method, rec.Code, rec.Flushed, flushErr)
				}
				if method == http.MethodGet && (rec.Body.String() != "chunk" || !strings.Contains(logs.String(), `"size":5`)) {
					t.Fatalf("logged body: %q, log: %s", rec.Body, logs.String())
				}
			}
		})
	}
}
