package storage

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

func TestVerifiedVaryLookupUsesPrivateBaseAndVariant(t *testing.T) {
	backend, err := httpcache.NewDiskCacheWithConfig(t.TempDir(), &httpcache.CacheConfig{Integrity: httpcache.IntegritySHA256})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = backend.Close() }()
	cache := &VerifiedCache{ExtendedCache: backend}
	request := httptest.NewRequest(http.MethodGet, "http://archive.test/package", nil)
	request.Header.Set("Accept-Language", "en")
	key := httpcache.NewRequestKey(request)
	base, variant := key.String(), key.Vary("Accept-Language", request).String()
	header := http.Header{"Vary": {"Accept-Language"}, "Content-Length": {"6"}}
	if err := backend.Store(httpcache.NewResourceBytes(200, []byte("legacy"), header), base, variant); err != nil {
		t.Fatal(err)
	}
	if meta, err := cache.ProbeVary(base); err != nil || meta != nil {
		t.Fatalf("discovered legacy key: %+v %v", meta, err)
	}
	if res, err := cache.RetrieveForRequest(base, httpcache.RequestLookupOptions{Recheck: true}); res != nil || !errors.Is(err, httpcache.ErrNotFoundInCache) {
		t.Fatalf("returned legacy base: %v %v", res, err)
	}
	if err := cache.Store(httpcache.NewResourceBytes(200, []byte("latest"), header), base, variant); err != nil {
		t.Fatal(err)
	}
	meta, err := cache.ProbeVary(base)
	if err != nil || meta == nil {
		t.Fatalf("namespaced discovery: %+v %v", meta, err)
	}
	for _, quiet := range []bool{true, false} {
		before := backend.Stats()
		res, err := cache.RetrieveVary(base, variant, meta, httpcache.RequestLookupOptions{Recheck: quiet, FullGET: true})
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(res)
		_ = res.Close()
		if err != nil || string(data) != "latest" {
			t.Fatalf("variant=%q %v", data, err)
		}
		after := backend.Stats()
		wantHits := int64(2)
		if quiet {
			wantHits = 0
		}
		if after.HitCount-before.HitCount != wantHits || after.MissCount != before.MissCount {
			t.Fatalf("unexpected accesses for quiet=%v: before=%+v after=%+v", quiet, before, after)
		}
	}
}

type lookupFixture struct {
	httpcache.ExtendedCache
	meta *httpcache.VaryMetadata
	res  *httpcache.Resource
	err  error
	opts httpcache.RequestLookupOptions
}

func (f *lookupFixture) ProbeVary(string) (*httpcache.VaryMetadata, error) { return f.meta, f.err }
func (f *lookupFixture) RetrieveForRequest(_ string, opts httpcache.RequestLookupOptions) (*httpcache.Resource, error) {
	f.opts = opts
	return f.res, f.err
}
func (f *lookupFixture) RetrieveVary(_, _ string, _ *httpcache.VaryMetadata, opts httpcache.RequestLookupOptions) (*httpcache.Resource, error) {
	f.opts = opts
	return f.res, f.err
}

func TestVerifiedDiscoveryEnforcesStoredPolicy(t *testing.T) {
	f := &lookupFixture{}
	cache := &VerifiedCache{ExtendedCache: f}
	good := httpcache.VaryMetadata{Vary: "Accept-Language", BodySize: 2, ContentLength: "2"}
	for _, tc := range []struct {
		name, key string
		meta      httpcache.VaryMetadata
		allow     bool
	}{
		{"cookie", "HEAD:pkg", httpcache.VaryMetadata{HasSetCookie: true}, false},
		{"negative", "GET:pkg", httpcache.VaryMetadata{ContentLength: "-1"}, false},
		{"invalid", "GET:pkg", httpcache.VaryMetadata{ContentLength: "unknown"}, false},
		{"mismatch", "GET:pkg", httpcache.VaryMetadata{BodySize: 1, ContentLength: "2"}, false},
		{"unknown length", "GET:pkg", httpcache.VaryMetadata{BodySize: 17}, true},
		{"complete", "GET:pkg", good, true},
		{"HEAD representation length", "HEAD:pkg", httpcache.VaryMetadata{ContentLength: "9876"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.meta = &tc.meta
			meta, err := cache.ProbeVary(tc.key)
			if err != nil || (meta != nil) != tc.allow {
				t.Fatalf("meta=%+v err=%v", meta, err)
			}
			if !tc.allow {
				if res, err := cache.RetrieveVary(tc.key, "variant", f.meta, httpcache.RequestLookupOptions{}); res != nil || !errors.Is(err, httpcache.ErrVaryChanged) {
					t.Fatal("ineligible metadata forwarded")
				}
			}
		})
	}
	opts := httpcache.RequestLookupOptions{FullGET: true, Discovery: true}
	variant := variedGETCacheKeyPrefix + "test"
	for _, read := range []func() (*httpcache.Resource, error){
		func() (*httpcache.Resource, error) { return cache.RetrieveForRequest(variant, opts) },
		func() (*httpcache.Resource, error) { return cache.RetrieveVary("GET:pkg", variant, &good, opts) },
	} {
		for _, h := range []http.Header{{"Set-Cookie": {"session=private"}}, {"Content-Length": {"100"}}} {
			body := &brokenSeekBody{failWhence: -1}
			f.res = httpcache.NewResource(200, body, h)
			if res, err := read(); res != nil || !errors.Is(err, httpcache.ErrNotFoundInCache) || f.opts != opts || !body.closed {
				t.Fatalf("selected policy lost: %v %v %+v", res, err, f.opts)
			}
		}
	}
	f.err = errors.New("metadata unavailable")
	if meta, err := cache.ProbeVary("GET:pkg"); meta != nil || !errors.Is(err, f.err) {
		t.Fatal("discarded discovery error")
	}
}

func TestVerifiedRequestFallsBackToLegacyCache(t *testing.T) {
	c := &VerifiedCache{ExtendedCache: &fixtureCache{resource: httpcache.NewResourceBytes(200, []byte("ok"), nil)}}
	if meta, err := c.ProbeVary("GET:pkg"); meta != nil || err != nil {
		t.Fatal("unexpected discovery")
	}
	if res, err := c.RetrieveVary("GET:pkg", "variant", nil, httpcache.RequestLookupOptions{}); res != nil || !errors.Is(err, httpcache.ErrVaryChanged) {
		t.Fatal("unexpected variant")
	}
	res, err := c.RetrieveForRequest("GET:pkg", httpcache.RequestLookupOptions{Recheck: true, FullGET: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }()
	b, err := io.ReadAll(res)
	if err != nil || string(b) != "ok" {
		t.Fatalf("legacy get: %q %v", b, err)
	}
}
