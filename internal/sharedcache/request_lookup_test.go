//go:build unix

package sharedcache

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

func sharedVaryEntry(t *testing.T, c *LockedCache, body string) (string, string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "http://archive.test/Packages", nil)
	r.Header.Set("Accept-Language", "en")
	k := httpcache.NewRequestKey(r)
	base, variant := k.String(), k.Vary("Accept-Language", r).String()
	res := httpcache.NewResourceBytes(200, []byte(body), http.Header{"Vary": {"Accept-Language"}, "Cache-Control": {"max-age=3600"}})
	res.RequestTime = httpcache.Clock()
	if err := c.Store(res, base, variant); err != nil {
		t.Fatal(err)
	}
	return base, variant
}

func TestSharedRequestReadsHoldDataLocks(t *testing.T) {
	peers, _, _ := newSharedPair(t)
	base, variant := sharedVaryEntry(t, peers[0], "English")
	meta, err := peers[1].ProbeVary(base)
	if err != nil || meta == nil {
		t.Fatalf("probe: %+v %v", meta, err)
	}
	opts := httpcache.RequestLookupOptions{Recheck: true, FullGET: true}
	closeResult := func(res *httpcache.Resource, err error) error {
		if res != nil {
			_ = res.Close()
		}
		return err
	}
	selectVariant := func() error { return closeResult(peers[1].RetrieveVary(base, variant, meta, opts)) }
	for _, tc := range []struct {
		name, key string
		read      func() error
	}{
		{"probe/base", base, func() error { _, err := peers[1].ProbeVary(base); return err }},
		{"selection/base", base, selectVariant},
		{"selection/variant", variant, selectVariant},
		{"request/variant", variant, func() error { return closeResult(peers[1].RetrieveForRequest(variant, opts)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release, err := peers[0].hold(context.Background(), []string{tc.key})
			if err != nil {
				t.Fatal(err)
			}
			unlock := sync.OnceFunc(release)
			defer unlock()
			started := make(chan struct{})
			result := make(chan error, 1)
			go func() { close(started); result <- tc.read() }()
			<-started
			select {
			case err := <-result:
				t.Fatalf("read passed a held data lock: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			unlock()
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("read did not finish after publication")
			}
		})
	}
	if s := peers[1].Stats(); s.HitCount != 0 || s.MissCount != 0 {
		t.Fatalf("quiet reads counted: %+v", s)
	}
}

func TestSharedVarySelectionChecksPeerMarkers(t *testing.T) {
	for _, target := range []string{"base", "variant"} {
		t.Run(target, func(t *testing.T) {
			peers, _, _ := newSharedPair(t)
			base, variant := sharedVaryEntry(t, peers[0], "English")
			meta, err := peers[1].ProbeVary(base)
			if err != nil || meta == nil {
				t.Fatalf("probe: %v", err)
			}
			invalidated := base
			if target == "variant" {
				invalidated = variant
			}
			peers[0].Invalidate(invalidated)
			res, err := peers[1].RetrieveVary(base, variant, meta, httpcache.RequestLookupOptions{Recheck: true})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Close() }()
			if !res.IsStale() {
				t.Fatalf("%s invalidation lost", target)
			}
			if s := peers[1].Stats(); s.HitCount != 0 || s.MissCount != 0 {
				t.Fatal("recheck counted")
			}
			direct, err := peers[1].RetrieveForRequest(invalidated, httpcache.RequestLookupOptions{FullGET: true})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = direct.Close() }()
			if !direct.IsStale() {
				t.Fatal("ordinary request lookup lost peer marker")
			}
		})
	}
}

func TestSharedVarySelectionRejectsReplacedGeneration(t *testing.T) {
	peers, _, _ := newSharedPair(t)
	base, variant := sharedVaryEntry(t, peers[0], "version 1")
	meta, err := peers[1].ProbeVary(base)
	if err != nil || meta == nil {
		t.Fatalf("probe: %v", err)
	}
	sharedVaryEntry(t, peers[0], "version 2")
	before := peers[1].Stats()
	res, err := peers[1].RetrieveVary(base, variant, meta, httpcache.RequestLookupOptions{})
	if res != nil || !errors.Is(err, httpcache.ErrVaryChanged) {
		t.Fatalf("served replaced generation: %v %v", res, err)
	}
	if after := peers[1].Stats(); after.HitCount != before.HitCount || after.MissCount != before.MissCount {
		t.Fatal("obsolete proof counted")
	}
	meta, err = peers[1].ProbeVary(base)
	if err != nil || meta == nil {
		t.Fatalf("new probe: %v", err)
	}
	res, err = peers[1].RetrieveVary(base, variant, meta, httpcache.RequestLookupOptions{FullGET: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }()
	data, err := io.ReadAll(res)
	if err != nil || string(data) != "version 2" {
		t.Fatalf("new generation %q: %v", data, err)
	}
}

func TestSharedRequestFallbackToOpaqueCache(t *testing.T) {
	peers, _, _ := newSharedPair(t)
	c := peers[0]
	// Embedding only ExtendedCache hides all optional lookup methods.
	c.ExtendedCache = struct{ httpcache.ExtendedCache }{c.ExtendedCache}
	base, variant := sharedVaryEntry(t, c, "opaque")
	if meta, err := c.ProbeVary(base); meta != nil || err != nil {
		t.Fatal("opaque probe")
	}
	if res, err := c.RetrieveVary(base, variant, nil, httpcache.RequestLookupOptions{}); res != nil || !errors.Is(err, httpcache.ErrVaryChanged) {
		t.Fatal("opaque selection")
	}
	res, err := c.RetrieveForRequest(base, httpcache.RequestLookupOptions{Recheck: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }()
	b, err := io.ReadAll(res)
	if err != nil || string(b) != "opaque" {
		t.Fatalf("legacy lookup %q %v", b, err)
	}
}
