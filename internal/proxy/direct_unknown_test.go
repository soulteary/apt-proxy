//go:build linux || darwin

package proxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/soulteary/apt-proxy/internal/sharedcache"
	httpcache "github.com/soulteary/httpcache-kit/v4"
)

type unknownCloseError struct {
	io.Reader
	err error
}

func (b unknownCloseError) Close() error { return b.err }

type waitingMirrorBody struct {
	io.Reader
	closeStarted chan struct{}
	releaseClose chan struct{}
}

func (b waitingMirrorBody) Close() error {
	close(b.closeStarted)
	<-b.releaseClose
	return nil
}

func TestDeferredUnknownWaitsForMirrorEOFAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		c, err := httpcache.NewDiskCacheWithConfig(dir, &httpcache.CacheConfig{DirectStage: true, Integrity: httpcache.IntegritySHA256})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		input, mirror := io.Pipe()
		body := waitingMirrorBody{Reader: input, closeStarted: make(chan struct{}), releaseClose: make(chan struct{})}
		tr := budgetTestTransport(dir, 1024, 1024)
		tr.stages = sharedcache.NewDirectStages()
		tr.deferSHA256 = true
		tr.RoundTripper = roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, ContentLength: -1, Body: body, Header: make(http.Header)}, nil
		})
		responseReady := make(chan struct{})
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			res, err := tr.RoundTrip(r)
			close(responseReady)
			if err != nil {
				t.Errorf("mirror response: %v", err)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer func() { _ = res.Body.Close() }()
			httpcache.SelectResponseStage(r.Context(), res)
			w.Header().Set("Cache-Control", "max-age=3600")
			_, _ = io.Copy(w, res.Body)
		})
		cache := httpcache.NewHandlerWithOptions(c, upstream, &httpcache.HandlerOptions{DirectStage: true, TempDir: dir})
		client := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			cache.ServeHTTP(client, httptest.NewRequest("GET", "http://mirror.example/pkg.deb", nil))
			close(done)
		}()
		const data = "first and last data"
		if _, err := io.WriteString(mirror, data); err != nil {
			t.Fatal(err)
		}
		assertWaiting := func(phase string) {
			t.Helper()
			synctest.Wait()
			select {
			case <-responseReady:
				t.Fatalf("transport exposed the response before %s", phase)
			default:
			}
		}
		assertWaiting("EOF")
		_ = mirror.Close()
		<-body.closeStarted
		assertWaiting("Close returned")
		close(body.releaseClose)
		<-done
		httpcache.Writes.Wait()
		if client.Code != http.StatusOK || client.Body.String() != data || c.Stats().ItemCount != 1 {
			t.Fatalf("completed response: HTTP %d, body %q, entries %d", client.Code, client.Body.String(), c.Stats().ItemCount)
		}
	})
}

func TestDirectUnknownCloseAndSharedSpoolLimit(t *testing.T) {
	t.Run("synchronous", func(t *testing.T) { testDirectUnknownCloseAndSharedSpoolLimit(t, false) })
	t.Run("deferred", func(t *testing.T) { testDirectUnknownCloseAndSharedSpoolLimit(t, true) })
}

func TestDeferredUnknownSharesNetworkBufferPool(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available bool
	}{{"last slot", true}, {"exhausted", false}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c, err := httpcache.NewDiskCacheWithConfig(dir, &httpcache.CacheConfig{DirectStage: true, Integrity: httpcache.IntegritySHA256})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			tr := budgetTestTransport(dir, 8, 8)
			tr.deferSHA256 = true
			tr.stages = sharedcache.NewDirectStages()
			pool := tr.stages.BufferPool()
			var held [][]byte
			for b := pool.Get(); b != nil; b = pool.Get() {
				held = append(held, b)
			}
			if tc.available {
				pool.Put(held[0])
				held = held[1:]
			}
			defer func() {
				for _, b := range held {
					pool.Put(b)
				}
			}()
			up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				res, err := tr.RoundTrip(r)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = res.Body.Close() }()
				httpcache.SelectResponseStage(r.Context(), res)
				w.Header().Set("Cache-Control", "max-age=3600")
				// Wait for the cache to select and admit the delivery reader.
				if _, err := w.Write(nil); err != nil {
					t.Error(err)
					return
				}
				if _, err := io.CopyN(w, res.Body, 1); err != nil {
					t.Error(err)
					return
				}
				if b := pool.Get(); b != nil {
					pool.Put(b)
					t.Error("file verifier did not borrow the last network buffer")
				}
				if _, err := io.Copy(w, res.Body); err != nil {
					t.Error(err)
				}
			})
			h := httpcache.NewHandlerWithOptions(c, up, &httpcache.HandlerOptions{DirectStage: true, TempDir: dir})
			resp := httptest.NewRecorder()
			h.ServeHTTP(resp, httptest.NewRequest("GET", "http://mirror.example/package.deb", nil))
			httpcache.Writes.Wait()
			if resp.Code != 200 || resp.Body.String() != "12345678" || c.Stats().ItemCount != 1 {
				t.Fatalf("HTTP %d, body %q, cache entries %d", resp.Code, resp.Body.String(), c.Stats().ItemCount)
			}
			if b := pool.Get(); b != nil {
				pool.Put(b)
				if !tc.available {
					t.Error("exhausted pool gained a buffer")
				}
			} else if tc.available {
				t.Error("delivery did not return the borrowed buffer")
			}
		})
	}
}

func testDirectUnknownCloseAndSharedSpoolLimit(t *testing.T, deferred bool) {
	t.Helper()
	const payload = "12345678"
	dir := t.TempDir()
	c, err := httpcache.NewDiskCacheWithConfig(dir, &httpcache.CacheConfig{DirectStage: true, Integrity: httpcache.IntegritySHA256})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	size := int64(len(payload))
	tr := budgetTestTransport(dir, size, size)
	tr.stages = sharedcache.NewDirectStages()
	tr.deferSHA256 = deferred
	closeErr := errors.New("mirror close failed")
	tr.RoundTripper = roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, ContentLength: -1, Header: make(http.Header), Body: unknownCloseError{strings.NewReader(payload), closeErr}}, nil
	})
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res, err := tr.RoundTrip(r)
		if res != nil {
			_ = res.Body.Close()
		}
		if res != nil || !errors.Is(err, closeErr) || tr.budget.used != 0 {
			t.Errorf("close failure: response=%v err=%v held=%d", res != nil, err, tr.budget.used)
			return
		}
		closeErr = nil
		first, err := tr.RoundTrip(r)
		if err != nil {
			t.Error(err)
			return
		}
		if _, ok := first.Body.(*verifiedDownload); !ok {
			t.Error("direct stage was unavailable")
		}
		rejected, err := tr.RoundTrip(r)
		if rejected != nil {
			_ = rejected.Body.Close()
		}
		if rejected != nil || err == nil || !strings.Contains(err.Error(), "shared spool budget") || tr.budget.used != size {
			t.Errorf("held reader: response=%v err=%v held=%d", rejected != nil, err, tr.budget.used)
		}
		_ = first.Body.Close()
		if tr.budget.used != 0 {
			t.Error("delivery close retained unknown-length allowance")
		}
		res, err = tr.RoundTrip(r)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = res.Body.Close() }()
		httpcache.SelectResponseStage(r.Context(), res)
		w.Header().Set("Cache-Control", "max-age=3600")
		_, _ = io.Copy(w, res.Body)
	})
	h := httpcache.NewHandlerWithOptions(c, upstream, &httpcache.HandlerOptions{DirectStage: true, TempDir: dir})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://mirror.example/pkg.deb", nil))
	httpcache.Writes.Wait()
	if rec.Code != 200 || rec.Body.String() != payload || c.Stats().ItemCount != 1 || tr.budget.used != 0 {
		t.Fatalf("retry: status=%d body=%q cache=%+v spool=%d", rec.Code, rec.Body.String(), c.Stats(), tr.budget.used)
	}
}
