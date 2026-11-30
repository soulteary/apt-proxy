package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/sharedcache"
	httpcache "github.com/soulteary/httpcache-kit/v4"
)

func TestOfficialMarkerOrigin(t *testing.T) {
	for _, tc := range []struct{ target, host, path string }{
		{"http://HTTPS///deb.debian.org/debian/dists/forky/InRelease", "deb.debian.org", "/debian/dists/forky/InRelease"},
		{"http://HTTPS///deb.debian.org/debian-security/dists/forky-security/InRelease", "deb.debian.org", "/debian-security/dists/forky-security/InRelease"},
		{"/HTTPS///Security.Debian.Org.:443/debian-security/pool/p%2B1.deb", "security.debian.org", "/debian-security/pool/p%2B1.deb"},
		{"http://HTTPS///deb.debian.org/debian", "deb.debian.org", "/debian/"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			ps, seen := passthroughProxy(t)
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				r := httptest.NewRequest(method, tc.target+"?b=2&a=1", nil)
				r.Header.Set("Range", "bytes=0-99")
				r.Header.Set("X-Api-Key", "private")
				r.Header.Set("Proxy-Authorization", "private")
				w := httptest.NewRecorder()
				GuardRequestPath(ps).ServeHTTP(w, r)
				if w.Code != 200 || seen.scheme != "https" || seen.host != tc.host || seen.path != tc.path || seen.query != "b=2&a=1" || seen.method != method {
					t.Fatalf("%s: status %d, upstream %+v", method, w.Code, seen)
				}
				if seen.header.Get("Range") != "bytes=0-99" || seen.header.Get("X-Api-Key") != "" || seen.header.Get("Proxy-Authorization") != "" {
					t.Fatal(seen.header)
				}
			}
		})
	}
}

func TestOfficialMarkerRefusal(t *testing.T) {
	ps, seen := passthroughProxy(t)
	for _, target := range []string{
		"http://HTTPS///unlisted.example/debian/dists/forky/InRelease",
		"http://HTTPS///deb.debian.org.example/debian/file",
		"http://HTTPS///deb.debian.org:8443/debian/file",
		"http://HTTPS///deb.debian.org:80/debian/file",
		"http://HTTPS///deb.debian.org/debian-debug/file",
		"http://HTTPS///security.debian.org/debian/file",
		"http://HTTPS///cdn-fastly.deb.debian.org/debian/file",
		"/unrelated/HTTPS///deb.debian.org/debian/file",
		"http://other.example/HTTPS///deb.debian.org/debian/file",
		"http://HTTPS///deb.debian.org/debian/%2E%2E/file",
		"http://HTTPS///deb.debian.org/debian/pool%2Ffile",
		"http://HTTPS///deb.debian.org/debian//file",
		"http://HTTPS///deb.debian.org/debian/%252Ffile",
	} {
		w := requestThrough(ps, "GET", target, nil)
		if w.Code != 403 || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %v", target, w.Code, w.Header())
		}
	}
	for _, header := range []string{"Authorization", "Cookie"} {
		w := requestThrough(ps, "GET", "http://HTTPS///deb.debian.org/debian/file", http.Header{header: {"private"}})
		if w.Code != 403 {
			t.Errorf("%s: %d", header, w.Code)
		}
	}
	if seen.count != 0 {
		t.Fatalf("refused requests reached upstream %d times", seen.count)
	}
}

func TestOfficialMarkerModeAndExplicitRule(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		var entries []string
		if explicit {
			entries = []string{"deb.debian.org"}
		}
		ps, seen := passthroughProxy(t, entries...)
		if err := ps.RefreshMirrorsWithMode(distro.ModeOf(distro.TypeUbuntu)); err != nil {
			t.Fatal(err)
		}
		w := requestThrough(ps, "GET", "http://HTTPS///deb.debian.org/debian/file", nil)
		if explicit {
			if w.Code != 200 || seen.count != 1 {
				t.Fatalf("explicit rule: %d hits %d", w.Code, seen.count)
			}
		} else if w.Code != 403 || seen.count != 0 {
			t.Fatalf("disabled Debian: %d hits %d", w.Code, seen.count)
		}
	}
}

func TestOfficialMarkerRedirects(t *testing.T) {
	const origin = "https://deb.debian.org/debian/dists/forky/InRelease"
	const marker = "http://HTTPS///deb.debian.org/debian/dists/forky/InRelease"
	const cdn = "https://cdn-fastly.deb.debian.org/debian/file"
	for _, tc := range []struct {
		name, location, final string
		follow                bool
	}{
		{"CDN", cdn, cdn, true}, {"same archive", "next", "https://deb.debian.org/debian/dists/forky/next", true},
		{"disabled", cdn, "", false}, {"outside root", "/debian-security/file", "", true}, {"unlisted", "https://other.example/debian/file", "", true}, {"downgrade", "http://deb.debian.org/debian/file", "", true}, {"missing location", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			network := newScriptedNetwork().on(origin, redirectTo(302, tc.location))
			want := []string{origin}
			status := 502
			if tc.final != "" {
				network.on(tc.final, scriptedAnswer{status: 200, header: http.Header{}, body: "signed index"})
				want = append(want, tc.final)
				status = 200
			}
			ps := redirectProxy(t, network, tc.follow, "other.example")
			w := requestThrough(ps, "GET", marker, nil)
			if w.Code != status || !slices.Equal(network.urls(), want) {
				t.Fatalf("status %d, upstream %v", w.Code, network.urls())
			}
			if status == 502 && (w.Header().Get("Location") != "" || w.Header().Get("Cache-Control") != "no-store") {
				t.Fatal(w.Header())
			}
		})
	}
	network := newScriptedNetwork().on(origin, redirectTo(302, cdn)).on(cdn, scriptedAnswer{status: 200, header: http.Header{}, body: "signed index"})
	ps := redirectProxy(t, network, true)
	req, _ := http.NewRequestWithContext(context.Background(), "GET", marker, nil)
	res := wireResponse(t, ps, req)
	defer res.Body.Close()
	if res.StatusCode != 200 || !slices.Equal(network.urls(), []string{origin, cdn}) {
		t.Fatalf("empty allowlist: %d %v", res.StatusCode, network.urls())
	}
}

func TestOfficialAndExplicitMarkerCacheFills(t *testing.T) {
	const marker = "http://HTTPS///deb.debian.org/debian/dists/forky/InRelease"
	auto, _ := passthroughProxy(t)
	explicit, _ := passthroughProxy(t, "deb.debian.org")
	cache, err := httpcache.NewDiskCacheWithConfig(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan string, 4)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var policy *sharedcache.Policy
	cached := httpcache.NewHandlerWithOptions(cache, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		label := "explicit"
		if sharedcache.OfficialMarkerScope(r) != "" {
			label = "official"
		}
		started <- label
		<-release
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = w.Write([]byte(label))
	}), &httpcache.HandlerOptions{RequestKey: policy.RequestKey})
	cached.Shared = true
	t.Cleanup(func() {
		unblock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := cached.Shutdown(ctx); err != nil {
			t.Error(err)
		}
		if err := cache.Close(); err != nil {
			t.Error(err)
		}
	})
	auto.Handler, explicit.Handler = cached, cached
	responses := make(chan string, 2)
	for _, ps := range []*PackageStruct{auto, explicit} {
		go func() { responses <- requestThrough(ps, "GET", marker, nil).Body.String() }()
	}
	// Neither fill may wait behind a fill admitted by the other policy.
	for range 2 {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("cache coalesced distinct policies")
		}
	}
	unblock()
	for range 2 {
		<-responses
	}
	for name, ps := range map[string]*PackageStruct{"official": auto, "explicit": explicit} {
		deadline := time.Now().Add(3 * time.Second)
		for {
			w := requestThrough(ps, "GET", marker, http.Header{"Cache-Control": {"only-if-cached"}})
			if w.Code == 200 && w.Body.String() == name {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s cached: %d %q", name, w.Code, w.Body.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err := auto.RefreshMirrorsWithMode(distro.ModeOf(distro.TypeUbuntu)); err != nil {
		t.Fatal(err)
	}
	if got := requestThrough(auto, "GET", marker, nil).Code; got != 403 {
		t.Fatalf("disabled Debian returned %d from a warm cache", got)
	}
}

func TestOfficialMarkerSwitch(t *testing.T) {
	const target = "http://HTTPS///deb.debian.org/debian/InRelease"
	const upstream = "https://deb.debian.org/debian/InRelease"
	for _, tc := range []struct {
		name             string
		disabled, listed bool
		status           int
	}{
		{"enabled", false, false, 200}, {"disabled", true, false, 403}, {"explicit", true, true, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hosts []string
			if tc.listed {
				hosts = []string{"deb.debian.org"}
			}
			n := newScriptedNetwork().on(upstream, scriptedAnswer{status: 200, header: http.Header{}, body: "index"})
			ps, err := NewPackageStruct(Options{State: newTestState(), Registry: newTestRegistry(), CacheDir: t.TempDir(), TransportOverride: n, Passthrough: redirectAllowlist(t, hosts...), DisableOfficialHTTPSMarkers: tc.disabled})
			if err != nil {
				t.Fatal(err)
			}
			w := requestThrough(ps, "GET", target, nil)
			wantCalls := 0
			if tc.status == 200 {
				wantCalls = 1
			}
			if w.Code != tc.status || len(n.requests()) != wantCalls {
				t.Fatalf("status %d, upstream %v", w.Code, n.urls())
			}
		})
	}
}

func TestOfficialMarkerRejectsBodiesAndConnectionHeaders(t *testing.T) {
	ps, seen := passthroughProxy(t)
	const target = "http://HTTPS///deb.debian.org/debian/file"
	req := httptest.NewRequest("GET", target, strings.NewReader("body"))
	w := httptest.NewRecorder()
	ps.ServeHTTP(w, req)
	if w.Code != 400 || seen.count != 0 {
		t.Fatalf("request with body: %d, upstream %d", w.Code, seen.count)
	}
	w = requestThrough(ps, "GET", target, http.Header{"Connection": {"If-Range"}, "If-Range": {"private"}, "Range": {"bytes=0-5"}})
	if w.Code != 200 || seen.header.Get("If-Range") != "" || seen.header.Get("Range") != "bytes=0-5" {
		t.Fatalf("upstream headers: %d %v", w.Code, seen.header)
	}
}
