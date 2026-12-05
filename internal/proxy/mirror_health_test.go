package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/mirrorhealth"
)

func TestRuntimeMirrorHealthConcurrentRefresh(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "metadata") }))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "metadata") }))
	defer secondary.Close()
	st := newTestState()
	st.SetMirror(distro.TypeUbuntu, primary.URL+"/ubuntu/")
	ps, err := NewPackageStruct(Options{State: st, Registry: newTestRegistry(), Mode: distro.TypeUbuntu,
		MirrorHealth: &mirrorhealth.Config{Enabled: true, Repositories: []mirrorhealth.Repository{{ID: "ubuntu", Mirrors: []string{primary.URL + "/ubuntu/", secondary.URL + "/ubuntu/"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for worker := 0; worker < 6; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				rec := httptest.NewRecorder()
				ps.ServeHTTP(rec, httptest.NewRequest("GET", "/ubuntu/dists/jammy/InRelease", nil))
				if rec.Code != 200 || rec.Body.String() != "metadata" {
					t.Errorf("request while refreshing: %d %q", rec.Code, rec.Body.String())
					return
				}
				_ = ps.MirrorHealthStatus()
			}
		}()
	}
	for i := 0; i < 20; i++ {
		if err := ps.RefreshMirrors(); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}

func TestTrafficMirrorRetryAndCandidateVerification(t *testing.T) {
	const manifest = "same signed metadata"
	const payload = "complete package"
	var failures atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ubuntu/pool/test.deb" {
			failures.Add(1)
			http.Error(w, "unread retry body", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, manifest)
	}))
	t.Cleanup(primary.Close)
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/archive/dists/jammy/InRelease" {
			_, _ = io.WriteString(w, manifest)
			return
		}
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(secondary.Close)
	stats := newTrafficTotals()
	st := newTestState()
	st.SetMirror(distro.TypeUbuntu, primary.URL+"/ubuntu/")
	proxy, err := NewPackageStruct(Options{State: st, Registry: newTestRegistry(), Mode: distro.TypeUbuntu, Traffic: stats,
		MirrorHealth: &mirrorhealth.Config{Enabled: true, FailureThreshold: 1, Repositories: []mirrorhealth.Repository{{ID: "ubuntu", Mirrors: []string{primary.URL + "/ubuntu/", secondary.URL + "/archive/"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []struct{ path, body string }{
		{"/ubuntu/dists/jammy/InRelease", manifest},
		{"/ubuntu/pool/test.deb", payload},
	} {
		res := requestThrough(proxy, "GET", req.path, nil)
		if res.Code != 200 || res.Body.String() != req.body {
			t.Fatalf("%s: status %d, body %q", req.path, res.Code, res.Body)
		}
	}
	// The source manifest, candidate verification and replay body were read.
	// All failed attempts were closed before reading their body.
	if failures.Load() != 4 || stats.upstream != uint64(2*len(manifest)+len(payload)) {
		t.Fatalf("%d mirror attempts, %d upstream bytes", failures.Load(), stats.upstream)
	}
}
