//go:build linux || darwin

package sharedcache

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

type cancelAfterRead struct {
	io.Reader
	cancel context.CancelFunc
}

func (b cancelAfterRead) Close() error { b.cancel(); return nil }

func TestByHashDeliveryAfterUpstreamClosesContext(t *testing.T) {
	const payload = "complete representation"
	dir := t.TempDir()
	c, err := httpcache.NewDiskCacheWithConfig(dir, &httpcache.CacheConfig{Integrity: httpcache.IntegritySHA256, DirectStage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	policy, err := New(&Config{Repositories: []Repository{{ID: "repo", Bases: []string{"http://mirror.example/ubuntu/"}}}})
	if err != nil {
		t.Fatal(err)
	}
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		tr := policy.WrapTransportWithDirectStage(edgeRoundTripper(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: cancelAfterRead{strings.NewReader(payload), cancel}, ContentLength: -1}, nil
		}), dir, nil, NewDirectStages(), false)
		res, err := tr.RoundTrip(r.WithContext(ctx))
		if err != nil {
			t.Errorf("verified response lost when closing upstream: %v", err)
			w.WriteHeader(502)
			return
		}
		defer func() { _ = res.Body.Close() }()
		httpcache.SelectResponseStage(r.Context(), res)
		w.Header().Set("Cache-Control", "max-age=3600")
		_, _ = io.Copy(w, res.Body)
	})
	h := httpcache.NewHandlerWithOptions(c, upstream, &httpcache.HandlerOptions{DirectStage: true, TempDir: dir})
	target := fmt.Sprintf("http://mirror.example/ubuntu/dists/test/main/binary-amd64/by-hash/SHA256/%x", sha256.Sum256([]byte(payload)))
	for _, label := range []string{"MISS", "HIT"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
		httpcache.Writes.Wait()
		if rec.Code != 200 || rec.Body.String() != payload || rec.Header().Get(httpcache.CacheHeader) != label {
			t.Fatalf("status=%d body=%q headers=%v", rec.Code, rec.Body.String(), rec.Header())
		}
	}
}
