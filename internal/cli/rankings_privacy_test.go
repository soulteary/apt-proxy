// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/soulteary/apt-proxy/internal/config"
	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/rankings"
)

func TestRankingClientPrivacyAcrossRestart(t *testing.T) {
	const (
		client   = "2001:db8:f681:8c88:dacc:6b7d:bdbb:374b"
		peer     = "2001:db8:beef:12::45"
		hop      = "2001:db8:beef:12::46"
		payload  = "package data"
		endpoint = "/api/cache/rankings?kind=clients"
	)
	synctest.Test(t, func(t *testing.T) {
		open := func(root string) (*Server, func()) {
			t.Helper()
			cfg := withTestMirrors(&config.Config{
				CacheDir: root, Mode: distro.TypeUbuntu,
				Statistics: config.StatisticsConfig{Mode: "auto", Rankings: config.RankingsConfig{Clients: true, ClientSource: "trusted_proxy"}},
				Security:   config.SecurityConfig{EnableAPIAuth: true, APIKey: "rank-test", TrustedProxies: []string{"2001:db8:beef:12::/64"}},
			})
			s, err := NewServer(cfg)
			if err != nil {
				t.Fatal(err)
			}
			stop := sync.OnceFunc(func() {
				if err := s.shutdown(); err != nil {
					t.Error(err)
				}
			})
			t.Cleanup(stop)
			return s, stop
		}
		time.Sleep(time.Hour - time.Second)
		roots := []string{t.TempDir(), t.TempDir()}
		ids := make([]string, len(roots))
		for i, root := range roots {
			s, stop := open(root)
			// Exercise the daemon's repository route with a fixed mirror response.
			s.proxy.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Cache", "HIT")
				_, _ = io.WriteString(w, payload)
			})
			r := httptest.NewRequest(http.MethodGet, "/ubuntu/pool/main/d/demo/demo_1.0-1_amd64.deb", nil)
			r.RemoteAddr = net.JoinHostPort(peer, "49153")
			r.Header.Set("X-Forwarded-For", client+", "+hop)
			w := httptest.NewRecorder()
			s.handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK || w.Body.String() != payload {
				t.Fatalf("package download: %d %q", w.Code, w.Body.String())
			}
			stop()

			dir := filepath.Join(s.config.StatisticsDir(), "rankings")
			var out strings.Builder
			if err := RunRankings([]string{"identify", "--dir", dir}, strings.NewReader(client+"\n"), &out); err != nil {
				t.Fatal(err)
			}
			ids[i] = strings.TrimSpace(out.String())
			checkRankingFiles(t, dir, ids[i], client, peer, hop)
		}
		if ids[0] == ids[1] {
			t.Fatal("independent instances assigned the same identity")
		}

		// Reports include only sealed hours. Both daemons are stopped at rollover.
		time.Sleep(time.Second)
		for i, root := range roots {
			s, stop := open(root)
			w := trafficRequest(s, http.MethodGet, endpoint, "rank-test")
			var report rankings.Report
			if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusOK || len(report.Rows) != 1 || report.Rows[0].Key != ids[i] ||
				report.Rows[0].Requests != (rankings.Bounds{Lower: 1, Upper: 1}) ||
				report.Rows[0].Bytes != (rankings.Bounds{Lower: uint64(len(payload)), Upper: uint64(len(payload))}) {
				t.Fatalf("restored client ranking: %d %+v", w.Code, report)
			}
			for _, ip := range []string{client, peer, hop} {
				if strings.Contains(w.Body.String(), ip) {
					t.Fatalf("raw address in authenticated report")
				}
			}
			for path, status := range map[string]int{endpoint: http.StatusUnauthorized, "/metrics": http.StatusOK, "/rankings": http.StatusOK} {
				w := trafficRequest(s, http.MethodGet, path, "")
				if w.Code != status {
					t.Fatalf("unexpected public response from %s (HTTP %d)", path, w.Code)
				}
				reply, err := httputil.DumpResponse(w.Result(), true)
				if err != nil {
					t.Fatal(err)
				}
				for _, identity := range []string{ids[i], client, peer, hop} {
					if bytes.Contains(reply, []byte(identity)) {
						t.Fatalf("client identity in public response from %s", path)
					}
				}
			}
			stop()
		}
	})
}

func checkRankingFiles(t *testing.T, dir, id string, addresses ...string) {
	t.Helper()
	token, err := hex.DecodeString(id)
	if err != nil || len(token) != 16 {
		t.Fatalf("identify returned an invalid client ID: %q", id)
	}
	found := false
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, ip := range addresses {
			if strings.Contains(path, ip) || bytes.Contains(data, []byte(ip)) || bytes.Contains(data, netip.MustParseAddr(ip).AsSlice()) {
				t.Errorf("raw address in ranking file %s", entry.Name())
			}
		}
		found = found || bytes.Contains(data, token)
		return nil
	})
	if err != nil || !found {
		t.Fatalf("persisted client identity missing: %v", err)
	}
}
