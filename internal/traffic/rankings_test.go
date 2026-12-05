// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package traffic

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/soulteary/apt-proxy/internal/rankings"
)

func TestRankedPackageNames(t *testing.T) {
	for _, tc := range []struct {
		path, key string
		candidate bool
	}{
		{"/pool/main/a/audit/libaudit1_1%3a2.3-1_amd64.deb", "repo/libaudit1", true},
		{"/other/libaudit1_2.4-2_arm64.deb", "repo/libaudit1", true},
		{"/debian/pbs-client/linux-image-amd64_6.1+3_all.deb", "repo/linux-image-amd64", true},
		{"/pkg/d-i_1.0_all.udeb", "repo/d-i", true},
		{"/extras/kernel-tools-6.2.1-1.el9.x86_64.rpm", "repo/kernel-tools", true},
		{"/main/x86_64/musl-dev-1.2.5_git20260101-r3.apk", "repo/musl-dev", true},
		{"/core/os/x86_64/linux-libc-dev-2%3A6.2.3-1.2-x86_64.pkg.tar.zst", "repo/linux-libc-dev", true},
		{"/pkg/a%2Bb_1.0_all.deb", "repo/a+b", true},
		{"/pkg/%2e%2e/audit_1.0_all.deb", "", true},
		{"/pkg%2fsub/audit_1.0_all.deb", "", true},
		{"/pkg/foo%252fsub_1_all.deb", "", true},
		{"/pkg/ab%00c_1_all.deb", "", true},
		{"/pkg/latest.deb", "", true},
		{"/pkg/" + strings.Repeat("a", 145) + "_1_all.deb", "", true},
		{"/pkg/unknown-1-x86_64.pkg.tar.xz", "", true},
		{"/pkg/kernel-tools-6.2.1-1.el9.src.rpm", "", false},
		{"/pkg/audit_1.0.dsc", "", false},
		{"/pool/by-hash/SHA256/abcdef", "", false},
		{"/pkg/audit-1-1-any.pkg.tar.zst.sig", "", false},
		{"/pkg/audit-1-1-any.pkg.tar.zst.part", "", false},
		{"/main/APKINDEX.tar.gz", "", false},
	} {
		if key, candidate := rankedPackage("repo", tc.path); key != tc.key || candidate != tc.candidate {
			t.Errorf("%q: got (%q,%t), want (%q,%t)", tc.path, key, candidate, tc.key, tc.candidate)
		}
	}
	for _, repo := range []string{"odd/id", "repo\nname", ""} {
		if key, _ := rankedPackage(repo, "/foo_1_all.deb"); key != "" {
			t.Errorf("accepted repository %q", repo)
		}
	}
}

func TestRankingClientAddress(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("2001:db8:1::/48")}
	for _, tc := range []struct {
		peer    string
		fields  []string
		trusted bool
		want    string
	}{
		{"192.0.2.5:10", []string{"192.0.2.99"}, false, "192.0.2.5"},
		{"192.0.2.5:10", []string{"192.0.2.99"}, true, "192.0.2.5"},
		{"[::ffff:192.0.2.5]:10", nil, true, "192.0.2.5"},
		{"[2001:db8::a]:443", nil, false, "2001:db8::a"},
		{"10.0.0.1:10", []string{"198.51.100.7, 192.0.2.4", " 2001:db8:1::5 , 10.1.2.3"}, true, "192.0.2.4"},
		{"10.0.0.1:10", []string{"forged, 192.0.2.4", "10.0.0.2"}, true, ""},
		{"10.0.0.1:10", []string{"192.0.2.4, invalid, 10.0.0.2"}, true, ""},
		{"10.0.0.1:10", []string{"192.0.2.4, "}, true, ""},
		{"10.0.0.1:10", []string{"10.0.0.2"}, true, ""},
		{"10.0.0.1:10", nil, true, ""},
		{"10.0.0.1:10", []string{strings.Repeat("10.0.0.1,", 31) + "192.0.2.4"}, true, "192.0.2.4"},
		{"10.0.0.1:10", []string{strings.Repeat("10.0.0.1,", 32) + "192.0.2.4"}, true, ""},
		{"10.0.0.1:10", []string{strings.Repeat(" ", 4090) + "192.0.2.4"}, true, ""},
		{"bad-peer", nil, true, ""},
		{"[fe80::1%eth0]:80", nil, true, ""},
	} {
		r := httptest.NewRequest("GET", "/package", nil)
		r.RemoteAddr = tc.peer
		for _, v := range tc.fields {
			r.Header.Add("X-Forwarded-For", v)
		}
		var cidrs []netip.Prefix
		if tc.trusted {
			cidrs = trusted
		}
		got := clientAddress(r, cidrs)
		if tc.want == "" && got.IsValid() || tc.want != "" && got.String() != tc.want {
			t.Errorf("%q %v: address %v, want %q", tc.peer, tc.fields, got, tc.want)
		}
	}
	var key [32]byte
	for i := range key {
		key[i] = byte(i)
	}
	const want = "3ef9ab6117f5d466a8c480cac218e6f9"
	for _, raw := range []string{"192.0.2.1", "::ffff:192.0.2.1"} {
		if got := ClientID(key, netip.MustParseAddr(raw)); got != want {
			t.Errorf("%s: id %q", raw, got)
		}
	}
	if ClientID(key, netip.Addr{}) != "" {
		t.Error("invalid address acquired an ID")
	}
}

type rankEvent struct {
	kind rankings.Kind
	key  string
	n    uint64
}
type rankEvents []rankEvent

func (s *rankEvents) RecordDownload(client, pkg rankings.Attribution, n uint64) {
	if client.Eligible {
		*s = append(*s, rankEvent{rankings.Clients, client.Key, n})
	}
	if pkg.Eligible {
		*s = append(*s, rankEvent{rankings.Packages, pkg.Key, n})
	}
}

func TestRankingResponseEligibility(t *testing.T) {
	key := [32]byte{1}
	for _, tc := range []struct {
		name, method, group, out string
		status                   int
		body                     string
		cancel, fail, pkg        bool
		wantBytes                uint64
	}{
		{"full", "GET", "repository", "HIT", 200, "whole", false, false, true, 5},
		{"partial content", "GET", "repository", "HIT", 206, "pa", false, false, true, 2},
		{"empty hit", "GET", "repository", "HIT", 200, "", false, false, false, 0},
		{"failed write", "GET", "repository", "HIT", 200, "abcdef", false, true, true, 3},
		{"canceled after partial write", "GET", "repository", "HIT", 200, "abc", true, false, true, 3},
		{"canceled before headers", "GET", "repository", "", 0, "", true, false, false, 0},
		{"head", "HEAD", "repository", "HIT", 200, "whole", false, false, false, 0},
		{"not modified", "GET", "repository", "HIT", 304, "", false, false, false, 0},
		{"cached not found", "GET", "repository", "HIT", 404, "missing", false, false, false, 7},
		{"miss", "GET", "repository", "MISS", 200, "abc", false, false, false, 3},
		{"bypass", "GET", "repository", "SKIP", 200, "abc", false, false, false, 3},
		{"no cache outcome", "GET", "repository", "", 200, "abc", false, false, false, 3},
		{"passthrough", "GET", "passthrough", "HIT", 200, "abc", false, false, false, 3},
		{"metalink", "GET", "metalink", "HIT", 200, "abc", false, false, false, 3},
		{"no route", "GET", "", "", 404, "missing", false, false, false, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events rankEvents
			obs := NewRankingObserver(&events, true, &key, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := httptest.NewRequestWithContext(ctx, tc.method, "/pool/demo_1_all.deb?token=sensitive", nil)
			r.RemoteAddr = "192.0.2.1:1234"
			var client http.ResponseWriter = httptest.NewRecorder()
			if tc.fail {
				client = partialTestWriter{httptest.NewRecorder()}
			}
			ctx, w, done := ObserveRepositoryRequest(r, client, nil, obs)
			if tc.group == "repository" {
				AttributeRepository(r.WithContext(ctx), "repo")
			} else if tc.group != "" {
				Attribute(ctx, Group{Kind: tc.group})
			}
			w.Header().Set("X-Cache", tc.out)
			if tc.status != 0 {
				w.WriteHeader(tc.status)
			}
			if tc.body != "" {
				_, _ = w.Write([]byte(tc.body))
			}
			if tc.cancel {
				cancel()
			}
			done()
			if tc.group == "" {
				if len(events) != 0 {
					t.Fatalf("unmatched request recorded: %v", events)
				}
				return
			}
			if len(events) == 0 || events[0] != (rankEvent{rankings.Clients, ClientID(key, netip.MustParseAddr("192.0.2.1")), tc.wantBytes}) {
				t.Fatalf("client event: %v", events)
			}
			if tc.pkg {
				if len(events) != 2 || events[1] != (rankEvent{rankings.Packages, "repo/demo", tc.wantBytes}) {
					t.Fatalf("package event: %v", events)
				}
			} else if len(events) != 1 {
				t.Fatalf("unexpected package event: %v", events)
			}
		})
	}
}

func TestRankingsIndependentlyDisabled(t *testing.T) {
	var events rankEvents
	key := [32]byte{1}
	if NewRankingObserver(&events, false, nil, nil) != nil {
		t.Fatal("both rankings disabled")
	}
	for _, clients := range []bool{false, true} {
		var secret *[32]byte
		if clients {
			secret = &key
		}
		obs := NewRankingObserver(&events, !clients, secret, nil)
		r := httptest.NewRequest("GET", "/foo_1_all.deb", nil)
		ctx, w, done := ObserveRepositoryRequest(r, httptest.NewRecorder(), nil, obs)
		AttributeRepository(r.WithContext(ctx), "repo")
		w.Header().Set("X-Cache", "HIT")
		_, _ = io.WriteString(w, "test")
		done()
	}
	if len(events) != 2 || events[0].kind != rankings.Packages || events[1].kind != rankings.Clients {
		t.Fatalf("events: %v", events)
	}
}
