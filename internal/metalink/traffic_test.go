package metalink

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/soulteary/apt-proxy/internal/traffic"
)

type metalinkTraffic struct {
	upstream  uint64
	responses int
	group     traffic.Group
	outcome   traffic.Outcome
	bytes     uint64
}

func (s *metalinkTraffic) RecordUpstream(_ traffic.Group, n uint64) { s.upstream += n }
func (s *metalinkTraffic) RecordResponse(g traffic.Group, o traffic.Outcome, n uint64) {
	s.responses++
	s.group, s.outcome, s.bytes = g, o, n
}

func TestMetalinkTrafficIncludesDiscoveryAndFallback(t *testing.T) {
	const manifest, badManifest, rpm = "verified-repomd", "wrong", "package"
	var origin *httptest.Server
	var serveArtifact atomic.Bool
	documentXML := func() string {
		return document(manifest, resourceURL(origin.URL+"/primary", 100)+resourceURL(origin.URL+"/secondary", 90))
	}
	origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := manifest
		switch {
		case r.URL.Path == "/source":
			body = documentXML()
		case strings.HasPrefix(r.URL.Path, "/primary/") && serveArtifact.Load():
			body = badManifest
		case strings.HasSuffix(r.URL.Path, "pkg.rpm"):
			body = rpm
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(origin.Close)
	c := localController(t, origin)
	stats := &metalinkTraffic{}
	serve := func(path string, next http.Handler) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		rec := httptest.NewRecorder()
		ctx, w, done := traffic.ObserveRequest(req.Context(), rec, req.Method, stats)
		defer done()
		if !c.Handle(w, req.WithContext(ctx), next) {
			t.Fatal("no Metalink route")
		}
		return rec
	}
	discovery := serve("/metalink?repo=r&arch=x", nil)
	if discovery.Code != 200 || stats.responses != 1 || stats.group != (traffic.Group{Kind: "metalink"}) || stats.outcome != traffic.Skip ||
		stats.bytes != uint64(discovery.Body.Len()) || stats.upstream != uint64(len(documentXML())+len(manifest)) {
		t.Fatalf("discovery %+v status %d", stats, discovery.Code)
	}
	var token string
	for token = range c.snapshots {
		break
	}
	serveArtifact.Store(true)
	rt := c.WrapTransport(nil)
	rec := serve("/metalink/repos/"+token+"/Packages/pkg.rpm", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res, err := rt.RoundTrip(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		w.Header().Set("X-Cache", "MISS")
		_, _ = io.Copy(w, res.Body)
	}))
	wantUp := len(documentXML()) + 2*len(manifest) + len(badManifest) + len(rpm)
	if rec.Code != 200 || rec.Body.String() != rpm || stats.responses != 2 || stats.outcome != traffic.Miss || stats.bytes != uint64(len(rpm)) || stats.upstream != uint64(wantUp) {
		t.Fatalf("fallback %+v body %q, want %d upstream bytes", stats, rec.Body.String(), wantUp)
	}
}
