//go:build linux || darwin

package proxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/soulteary/apt-proxy/internal/sharedcache"
	httpcache "github.com/soulteary/httpcache-kit/v4"
)

type unknownCloseError struct {
	io.Reader
	err error
}

func (b unknownCloseError) Close() error { return b.err }

func TestDirectUnknownCloseAndSharedSpoolLimit(t *testing.T) {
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
