//go:build unix

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/soulteary/apt-proxy/internal/config"
	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/sharedcache"
	httpcache "github.com/soulteary/httpcache-kit/v4"
)

func TestBatchedHeadroomWhileMirrorBodyIsPending(t *testing.T) {
	const pool = "/ubuntu/pool/main/p/pkg/"
	const stalled = pool + "pkg_1_amd64.deb"
	const chunked = pool + "pkg_2_amd64.deb"
	body := bytes.Repeat([]byte("data"), 32<<10)
	byHash := fmt.Sprintf("/ubuntu/dists/test/main/binary-amd64/by-hash/SHA256/%x", sha256.Sum256(body))
	entered, canceled := make(chan struct{}), make(chan struct{})
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == stalled {
			close(entered)
			<-r.Context().Done()
			close(canceled)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=3600")
		if r.URL.Path == chunked {
			w.(http.Flusher).Flush()
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		}
		_, _ = w.Write(body)
	}))
	defer mirror.Close()
	batch := int64(1024)
	base := mirror.URL + "/ubuntu/"
	cfg := withTestMirrors(&config.Config{
		CacheDir: t.TempDir(), Mode: distro.TypeUbuntu,
		Resources:   config.ResourceConfig{MaxActiveDownloads: 2, DiskProbeBatchKiB: &batch},
		SharedCache: &sharedcache.Config{Repositories: []sharedcache.Repository{{ID: "ubuntu", Bases: []string{base}}}},
	})
	cfg.Mirrors.Ubuntu = base
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.shutdown() }()
	finished := make(chan struct{})
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == stalled {
			defer close(finished)
		}
		s.handler.ServeHTTP(w, r)
	}))
	defer web.Close()
	client := web.Client()
	client.Timeout = 5 * time.Second

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pending, err := http.NewRequestWithContext(ctx, http.MethodGet, web.URL+stalled, nil)
	if err != nil {
		t.Fatal(err)
	}
	pendingResult := make(chan error, 1)
	go func() {
		resp, err := client.Do(pending)
		if resp != nil {
			_ = resp.Body.Close()
		}
		pendingResult <- err
	}()
	awaitSharedSignal(t, entered, "request did not reach the mirror")
	get := func(path, label string) {
		t.Helper()
		resp, err := client.Get(web.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		got, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("X-Cache") != label || !bytes.Equal(got, body) {
			t.Fatalf("%s: status=%d cache=%q bytes=%d err=%v", path, resp.StatusCode, resp.Header.Get("X-Cache"), len(got), err)
		}
	}
	get(chunked, "MISS")
	get(byHash, "MISS")
	select {
	case <-canceled:
		t.Fatal("other downloads completed only after the pending request ended")
	default:
	}
	cancel()
	if err := <-pendingResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("pending client returned %v", err)
	}
	awaitSharedSignal(t, canceled, "cancellation did not reach the mirror")
	awaitSharedSignal(t, finished, "canceled proxy handler did not exit")
	httpcache.Writes.Wait()
	if stats := s.resources.Stats(); stats.ActiveDownloads != 0 || stats.TemporaryBytes != 0 {
		t.Fatalf("canceled request retained resources: %+v", stats)
	}
	get(pool+"pkg_3_amd64.deb", "MISS")
	get(byHash, "HIT")
}
