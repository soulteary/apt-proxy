//go:build darwin || linux

package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/soulteary/apt-proxy/internal/storage"
	httpcache "github.com/soulteary/httpcache-kit/v4"
)

// Keep the native publisher and its leases intact while the request finishes.
type fixedStoreGate struct {
	httpcache.ExtendedCache
	httpcache.DirectStageProvider
	store    httpcache.ContextStore
	held     atomic.Bool
	storeCtx context.Context // Set before closing entered.
	entered  chan struct{}
	closed   chan struct{}
	release  chan struct{}
	resume   func()
}

func holdFirstFixedStore(t *testing.T, srv *Server) *fixedStoreGate {
	t.Helper()
	verified := srv.cache.(*storage.VerifiedCache)
	native := verified.ExtendedCache
	release := make(chan struct{})
	g := &fixedStoreGate{
		ExtendedCache: native, DirectStageProvider: native.(httpcache.DirectStageProvider), store: native.(httpcache.ContextStore),
		entered: make(chan struct{}), closed: make(chan struct{}), release: release,
		resume: sync.OnceFunc(func() { close(release) }),
	}
	verified.ExtendedCache = g
	t.Cleanup(g.resume)
	return g
}

func (g *fixedStoreGate) StoreContext(ctx context.Context, res *httpcache.Resource, keys ...string) error {
	if g.held.CompareAndSwap(false, true) {
		g.storeCtx = ctx
		close(g.entered)
		<-g.release
	}
	return g.store.StoreContext(ctx, res, keys...)
}

func (g *fixedStoreGate) Close() error {
	err := g.ExtendedCache.Close()
	close(g.closed)
	return err
}

func readFixedResponse(t *testing.T, res *http.Response, body []byte, label, trailer string) {
	t.Helper()
	got, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK || !bytes.Equal(got, body) ||
		res.Header.Get("X-Cache") != label || res.Trailer.Get("X-Cache-Staging") != trailer {
		t.Fatalf("status=%d bytes=%d error=%v headers=%v trailers=%v, want %s/%s", res.StatusCode, len(got), err, res.Header, res.Trailer, label, trailer)
	}
}

func TestFixedCloseRepositoryEligibility(t *testing.T) {
	body := bytes.Repeat([]byte("package"), 8192)
	for _, tc := range []struct {
		name, kind, trailer string
		h2, apt             bool
	}{
		{"ordinary", "known", "PENDING", false, false},
		{"unknown", "unknown", "ADMITTED", false, false},
		{"by-hash", "byhash-fixed", "ADMITTED", false, false},
		{"http2", "known", "ADMITTED", true, false},
		{"apt-http", "known", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var origins atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				origins.Add(1)
				writeStageRepresentation(w, tc.kind, body)
			}))
			defer origin.Close()
			cfg := stageRepositoryConfig(t, origin.URL, new(true))
			cfg.Cache.DeferFixedStageClose = new(true)
			cfg.Cache.DeferUnknownSHA256 = new(true)
			if tc.kind == "byhash-fixed" {
				peer := httptest.NewServer(http.NotFoundHandler())
				defer peer.Close()
				repo := &cfg.SharedCache.Repositories[0]
				repo.Bases = append(repo.Bases, peer.URL+"/ubuntu/")
			}
			srv, err := NewServer(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := srv.shutdown(); err != nil {
					t.Error(err)
				}
			}()
			web := httptest.NewUnstartedServer(srv.newHandler())
			if tc.h2 {
				web.EnableHTTP2 = true
				web.StartTLS()
			} else {
				web.Start()
			}
			defer web.Close()
			web.Client().Timeout = 10 * time.Second
			for _, label := range []string{"MISS", "HIT"} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, web.URL+stageURL(tc.kind, body), nil)
				if err != nil {
					t.Fatal(err)
				}
				if tc.apt {
					req.Header.Set("User-Agent", "Debian APT-HTTP/1.3 (3.3.7)")
				}
				res, err := web.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				trailer := ""
				if label == "MISS" {
					trailer = tc.trailer
				}
				readFixedResponse(t, res, body, label, trailer)
				if (res.ProtoMajor == 2) != tc.h2 {
					t.Fatalf("unexpected protocol %s", res.Proto)
				}
				if tc.apt {
					if _, declared := res.Trailer["X-Cache-Staging"]; declared {
						t.Fatal("APT client received a staging trailer declaration")
					}
				}
				httpcache.Writes.Wait()
			}
			if origins.Load() != 1 {
				t.Fatalf("origin calls=%d", origins.Load())
			}
		})
	}
}

func TestFixedCloseHoldsQuotaAndMissLeadership(t *testing.T) {
	const owner, contender = "/ubuntu/pool/owner.deb", "/ubuntu/pool/contender.deb"
	const headroom = 32 << 10
	body := bytes.Repeat([]byte{'x'}, (1<<20)-headroom)
	var fills atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == contender {
			writeStageRepresentation(w, "unknown", body[:headroom+1])
			return
		}
		fills.Add(1)
		writeStageRepresentation(w, "known", body)
	}))
	defer origin.Close()
	cfg := stageRepositoryConfig(t, origin.URL, new(true))
	cfg.Cache.DeferFixedStageClose = new(true)
	srv, web, _ := stageHTTPServer(t, cfg)
	gate := holdFirstFixedStore(t, srv)
	metrics := &repositoryMissStatsMetrics{seen: make(chan struct{}, 3)}
	srv.cacheProxy.SetMetrics(metrics)

	res := stageGET(t, web, owner) //nolint:bodyclose // readFixedResponse closes it after EOF.
	readFixedResponse(t, res, body, "MISS", "PENDING")
	awaitSharedSignal(t, gate.entered, "publisher never entered StoreContext")
	awaitSharedSignal(t, metrics.seen, "leader did not observe the cold miss")
	usage := srv.resources.Stats()
	if usage.ActiveDownloads != 0 || usage.ByKind[httpcache.StageHandlerBody] != int64(len(body)) || srv.cache.Stats().ItemCount != 0 {
		t.Fatalf("pending fill: usage=%+v cache=%+v", usage, srv.cache.Stats())
	}

	follower := make(chan sharedResult, 1)
	go func() { follower <- getShared(srv, owner) }()
	awaitSharedSignal(t, metrics.seen, "follower did not join the cold miss")
	other := stageGET(t, web, contender)
	denied, readErr := io.ReadAll(other.Body)
	_ = other.Body.Close()
	if readErr != nil || other.StatusCode != http.StatusServiceUnavailable || other.Header.Get("Retry-After") != "1" || len(denied) != 0 {
		t.Fatalf("contender: status=%d bytes=%d err=%v", other.StatusCode, len(denied), readErr)
	}
	select {
	case result := <-follower:
		t.Fatalf("same-key request finished during pending publication: %+v", result)
	default:
	}
	gate.resume()
	select {
	case result := <-follower:
		if result.err != nil || result.status != http.StatusOK || result.label != "HIT" || result.body != string(body) {
			t.Fatalf("follower status=%d label=%q bytes=%d err=%v", result.status, result.label, len(result.body), result.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("same-key follower stayed blocked after publication")
	}
	assertStageGET(t, srv, web, contender, body[:headroom+1], "MISS", "ADMITTED")
	if fills.Load() != 1 || srv.resources.Stats().PeakTemporaryBytes > 1<<20 {
		t.Fatalf("origin fills=%d usage=%+v", fills.Load(), srv.resources.Stats())
	}
}

func TestFixedCloseShutdownRevokesPendingPublication(t *testing.T) {
	body := []byte("fixed package contents")
	var fills atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fills.Add(1)
		writeStageRepresentation(w, "known", body)
	}))
	defer origin.Close()
	cfg := stageRepositoryConfig(t, origin.URL, new(true))
	cfg.Cache.DeferFixedStageClose = new(true)
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	gate := holdFirstFixedStore(t, srv)
	stop := sync.OnceValue(srv.shutdown)
	t.Cleanup(func() {
		gate.resume()
		_ = stop()
		awaitSharedSignal(t, gate.closed, "backend did not close")
	})
	web := httptest.NewServer(srv.newHandler())
	web.Client().Timeout = 10 * time.Second
	defer web.Close()
	path := stageURL("known", body)
	res := stageGET(t, web, path) //nolint:bodyclose // readFixedResponse closes it after EOF.
	readFixedResponse(t, res, body, "MISS", "PENDING")
	awaitSharedSignal(t, gate.entered, "publisher never entered StoreContext")

	if err := stop(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown with blocked store returned %v", err)
	}
	if err := gate.storeCtx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("pending store context after shutdown returned: %v", err)
	}
	select {
	case <-gate.closed:
		t.Fatal("backend closed before the blocked publisher returned")
	default:
	}
	if got := srv.resources.Stats().TemporaryBytes; got != int64(len(body)) {
		t.Fatalf("pending bytes after shutdown timeout=%d", got)
	}
	dir, err := os.Open(filepath.Join(cfg.CacheDir, "staging", "v1", "direct"))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	lock := func() error { return syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }
	if err := lock(); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("recovery lock while publisher owns the file: %v", err)
	}
	gate.resume()
	awaitSharedSignal(t, gate.closed, "backend did not close after finalizer returned")
	if err := lock(); err != nil {
		t.Fatalf("recovery lock after shutdown: %v", err)
	}
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if got := srv.resources.Stats().TemporaryBytes; got != 0 {
		t.Fatalf("temporary bytes after cleanup=%d", got)
	}
	reopened, web2, _ := stageHTTPServer(t, cfg)
	assertStageGET(t, reopened, web2, path, body, "MISS", "PENDING")
	assertStageGET(t, reopened, web2, path, body, "HIT", "")
	if fills.Load() != 2 {
		t.Fatalf("origin calls after revoked publication=%d", fills.Load())
	}
}

func TestFixedCloseCrashAfterClientEOF(t *testing.T) {
	const rootEnv = "APT_PROXY_TEST_FIXED_CLOSE_CRASH_DIR"
	const originEnv = "APT_PROXY_TEST_FIXED_CLOSE_CRASH_ORIGIN"
	const path = "/ubuntu/pool/pending.deb"
	body := bytes.Repeat([]byte("package"), 8192)

	if root := os.Getenv(rootEnv); root != "" {
		cfg := stageRepositoryConfig(t, os.Getenv(originEnv), new(true))
		cfg.CacheDir, cfg.Cache.DeferFixedStageClose = root, new(true)
		srv, web, _ := stageHTTPServer(t, cfg)
		gate := holdFirstFixedStore(t, srv)
		res := stageGET(t, web, path) //nolint:bodyclose // readFixedResponse closes it after EOF.
		readFixedResponse(t, res, body, "MISS", "PENDING")
		awaitSharedSignal(t, gate.entered, "publisher never entered StoreContext")
		if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		return
	}

	var fills atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fills.Add(1)
		writeStageRepresentation(w, "known", body)
	}))
	defer origin.Close()
	cfg := stageRepositoryConfig(t, origin.URL, new(true))
	cfg.Cache.DeferFixedStageClose = new(true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFixedCloseCrashAfterClientEOF$")
	cmd.Env = append(os.Environ(), rootEnv+"="+cfg.CacheDir, originEnv+"="+origin.URL)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("child did not reach EOF and pending publication: %v, %s", err, out)
	}
	stageNames := func() []string {
		names, err := filepath.Glob(filepath.Join(cfg.CacheDir, "staging", "v1", "direct", "body-*"))
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	if names := stageNames(); len(names) != 1 {
		t.Fatalf("expected one orphan after killing the server: %v", names)
	}
	for _, label := range []string{"MISS", "HIT"} {
		srv, web, stop := stageHTTPServer(t, cfg)
		if names := stageNames(); len(names) != 0 {
			t.Fatalf("orphan stages after restart: %v", names)
		}
		trailer := ""
		if label == "MISS" {
			trailer = "PENDING"
		}
		assertStageGET(t, srv, web, path, body, label, trailer)
		if srv.cache.Stats().ItemCount != 1 || srv.resources.Stats().TemporaryBytes != 0 {
			t.Fatalf("recovered cache=%+v usage=%+v", srv.cache.Stats(), srv.resources.Stats())
		}
		stop()
	}
	if fills.Load() != 2 {
		t.Fatalf("origin fills after two restarts=%d", fills.Load())
	}
}
