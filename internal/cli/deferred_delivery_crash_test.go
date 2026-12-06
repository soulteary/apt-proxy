//go:build darwin || linux

package cli

import (
	"bytes"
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

	"github.com/soulteary/apt-proxy/internal/resource"
)

// Hold the server inside its first real downstream write, after the client
// can read it. The remaining body is much larger than the delivery buffers.
type heldFirstBody struct {
	http.ResponseWriter
	release <-chan struct{}
	held    bool
}

func (w *heldFirstBody) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *heldFirstBody) Flush() { w.ResponseWriter.(http.Flusher).Flush() }

func (w *heldFirstBody) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 && !w.held {
		w.held = true
		w.Flush()
		<-w.release
	}
	return n, err
}

func TestDeferredUnknownCrashDuringDelivery(t *testing.T) {
	const rootEnv = "APT_PROXY_TEST_DEFERRED_CRASH_ROOT"
	const originEnv = "APT_PROXY_TEST_DEFERRED_CRASH_ORIGIN"
	const interrupted = "/ubuntu/pool/interrupted.deb"
	const contender = "/ubuntu/pool/contender.deb"
	const warm = "/ubuntu/pool/previous.deb"
	const remaining = 32 << 10
	payload := bytes.Repeat([]byte{'p'}, (1<<20)-remaining)
	on := true

	if root := os.Getenv(rootEnv); root != "" {
		cfg := stageRepositoryConfig(t, os.Getenv(originEnv), &on)
		cfg.CacheDir = root
		cfg.Cache.DeferUnknownSHA256 = &on
		s, err := NewServer(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.shutdown() }()
		handler := s.newHandler()
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == interrupted {
				w = &heldFirstBody{ResponseWriter: w, release: release}
			}
			handler.ServeHTTP(w, r)
		}))
		defer web.Close()
		defer unblock()
		web.Client().Timeout = 10 * time.Second

		response := stageGET(t, web, interrupted)
		defer func() { _ = response.Body.Close() }()
		var first [1]byte
		if _, err := io.ReadFull(response.Body, first[:]); err != nil || first[0] != payload[0] {
			t.Fatalf("first byte = %q, err = %v", first, err)
		}
		usage := s.resources.Stats()
		if usage.ActiveDownloads != 0 || usage.ByKind[resource.StageUnknownSpool] != int64(len(payload)) {
			t.Fatalf("mirror finished, delivery in progress: %+v", usage)
		}
		other := stageGET(t, web, contender)
		denied, readErr := io.ReadAll(other.Body)
		_ = other.Body.Close()
		if readErr != nil || other.StatusCode != http.StatusServiceUnavailable || other.Header.Get("Retry-After") != "1" || len(denied) != 0 {
			t.Fatalf("competing download: status=%d bytes=%d err=%v", other.StatusCode, len(denied), readErr)
		}
		signal := os.NewFile(3, "first-body-delivered")
		if _, err := signal.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
		_ = signal.Close()
		<-t.Context().Done()
		return
	}

	var fills atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case interrupted:
			fills.Add(1)
			writeStageRepresentation(w, "unknown", payload)
		case contender:
			writeStageRepresentation(w, "unknown", payload[:remaining+1])
		case warm:
			writeStageRepresentation(w, "known", payload[:1024])
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()
	cfg := stageRepositoryConfig(t, origin.URL, &on)
	cfg.Cache.DeferUnknownSHA256 = &on
	s, web, stop := stageHTTPServer(t, cfg)
	assertStageGET(t, s, web, warm, payload[:1024], "MISS", "ADMITTED")
	stop()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDeferredUnknownCrashDuringDelivery$")
	cmd.Env = append(os.Environ(), rootEnv+"="+cfg.CacheDir, originEnv+"="+origin.URL)
	cmd.ExtraFiles = []*os.File{w}
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	_ = w.Close()
	if err := r.SetReadDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var signal [1]byte
	if _, err := io.ReadFull(r, signal[:]); err != nil || signal[0] != 1 {
		t.Fatalf("child did not reach the pending delivery: signal=%d err=%v", signal[0], err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected SIGKILL: %v", err)
	}
	for _, expected := range []string{"MISS", "HIT"} {
		s, web, stop := stageHTTPServer(t, cfg)
		names, err := filepath.Glob(filepath.Join(cfg.CacheDir, "staging", "v1", "direct", "body-*"))
		if err != nil || len(names) != 0 {
			t.Fatalf("orphaned stage after restart: %v, %v", names, err)
		}
		assertStageGET(t, s, web, warm, payload[:1024], "HIT", "")
		trailer := ""
		if expected == "MISS" {
			trailer = "ADMITTED"
		}
		assertStageGET(t, s, web, interrupted, payload, expected, trailer)
		if s.resources.Stats().TemporaryBytes != 0 || s.cache.Stats().ItemCount != 2 {
			t.Fatalf("unexpected state after recovery: cache=%+v usage=%+v", s.cache.Stats(), s.resources.Stats())
		}
		stop()
	}
	if fills.Load() != 2 {
		t.Fatalf("interrupted object had %d origin fills", fills.Load())
	}
}
