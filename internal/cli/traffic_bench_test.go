package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/soulteary/apt-proxy/internal/config"
	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/rankings"
)

// The real cache serves and verifies a 1 MiB package. Only the client sink
// is synthetic, so the benchmark does not include network latency or buffer
// a second copy of the package in a response recorder.
func BenchmarkHotRepositoryTraffic(b *testing.B) {
	for _, mode := range []string{"off", "auto"} {
		b.Run(mode, func(b *testing.B) {
			benchmarkRepositoryTraffic(b, config.StatisticsConfig{Mode: mode}, config.SecurityConfig{})
		})
	}
}

func BenchmarkHotRepositoryRankings(b *testing.B) {
	for _, enabled := range []bool{false, true} {
		b.Run("enabled="+strconv.FormatBool(enabled), func(b *testing.B) {
			stats := config.StatisticsConfig{
				Mode:     "auto",
				Rankings: config.RankingsConfig{Packages: enabled, Clients: enabled},
			}
			benchmarkRepositoryTraffic(b, stats, config.SecurityConfig{EnableAPIAuth: true, APIKey: "benchmark"})
		})
	}
}

func benchmarkRepositoryTraffic(b *testing.B, stats config.StatisticsConfig, security config.SecurityConfig) {
	payload := bytes.Repeat([]byte{0x42}, 1<<20)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(payload)
	}))
	defer origin.Close()
	b.Setenv(config.EnvLogLevel, "error")
	cfg := withTestMirrors(&config.Config{
		CacheDir: b.TempDir(), Mode: distro.TypeUbuntu,
		Statistics: stats, Security: security,
	})
	cfg.Mirrors.Ubuntu = origin.URL + "/ubuntu/"
	s, err := NewServer(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.shutdown() }()
	if s.rankings.Enabled(rankings.Packages) != stats.Rankings.Packages || s.rankings.Enabled(rankings.Clients) != stats.Rankings.Clients {
		b.Fatal("rankings configuration did not reach the proxy")
	}
	req := httptest.NewRequest(http.MethodGet, "/ubuntu/pool/main/b/bench/bench_1.0-1_amd64.deb", nil)
	s.proxy.ServeHTTP(httptest.NewRecorder(), req)
	deadline := time.Now().Add(5 * time.Second)
	for s.cache.Stats().ItemCount == 0 {
		if time.Now().After(deadline) {
			b.Fatal("package did not reach the cache")
		}
		time.Sleep(time.Millisecond)
	}
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		w := &trafficBenchSink{header: make(http.Header)}
		s.proxy.ServeHTTP(w, req)
		if w.header.Get("X-Cache") != "HIT" || w.n != len(payload) {
			b.Fatalf("expected a complete cache hit, received %d bytes", w.n)
		}
	}
}

type trafficBenchSink struct {
	header http.Header
	n      int
}

func (w *trafficBenchSink) Header() http.Header { return w.header }
func (*trafficBenchSink) WriteHeader(int)       {}
func (w *trafficBenchSink) Write(p []byte) (int, error) {
	w.n += len(p)
	return len(p), nil
}
