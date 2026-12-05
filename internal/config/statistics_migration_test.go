//go:build unix

// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"net/netip"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/soulteary/apt-proxy/internal/rankings"
	"github.com/soulteary/apt-proxy/internal/traffic"
)

func TestRankingTrustMigrationPreservesClientHistory(t *testing.T) {
	// The old writer persisted only the hash of this sorted, de-duplicated
	// list. It did not eliminate contained ranges or merge siblings.
	const oldPolicy = "trusted_proxy,10.0.0.0/9,10.1.0.0/16,10.128.0.0/9,2001:db8::/33,2001:db8:8000::/33,2001:db8:beef::/64"
	configured := []string{"10.128.0.0/9", "2001:db8:beef::/64", "10.1.0.0/16", "2001:db8::/33", "10.0.0.0/9", "2001:db8:8000::/33"}
	simplified := []string{"10.0.0.0/8", "2001:db8::/32"}
	for _, tc := range []struct {
		name                          string
		first, next                   []string
		firstPreserves, nextPreserves bool
	}{
		{"unchanged then equivalent shorthand", configured, simplified, true, true},
		{"unchanged then contained subnets", configured, []string{"10.0.0.0/8", "10.99.0.0/16", "2001:db8::/32", "2001:db8:1234::/48"}, true, true},
		{"narrower IPv4 range", configured, []string{"10.0.0.0/9", "2001:db8::/32"}, true, false},
		{"narrower IPv6 range", configured, []string{"10.0.0.0/8", "2001:db8::/33"}, true, false},
		{"unknown previous spelling", simplified, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "rankings")
				var original [32]byte
				truth := map[string]uint64{}
				for i, addr := range []string{"192.0.2.8", "2001:db8::8"} {
					s, err := rankings.Open(false, true, dir, oldPolicy)
					if err != nil {
						t.Fatal(err)
					}
					if i == 0 {
						original = s.ClientKey()
					} else if s.ClientKey() != original {
						t.Fatal("legacy key changed")
					}
					id := traffic.ClientID(original, netip.MustParseAddr(addr))
					n := uint64(10 + i)
					truth[id] = n
					s.Add(rankings.Clients, id, n)
					time.Sleep(2 * time.Second)
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Hour - 2*time.Second)
				}
				check := func(cidrs []string, keep bool) {
					t.Helper()
					cfg := Config{Statistics: StatisticsConfig{Rankings: RankingsConfig{ClientSource: "trusted_proxy"}}, Security: SecurityConfig{TrustedProxies: cidrs}}
					_, policy, err := cfg.RankingSources()
					if err != nil {
						t.Fatal(err)
					}
					s, err := rankings.Open(false, true, dir, policy.Canonical, policy.Legacy)
					if err != nil {
						t.Fatal(err)
					}
					defer func() {
						if err := s.Close(); err != nil {
							t.Error(err)
						}
					}()
					key, err := rankings.ReadClientKey(dir)
					if err != nil || key != s.ClientKey() || (key == original) != keep {
						t.Fatalf("unexpected persisted key, keep=%t, err=%v", keep, err)
					}
					r := s.Report(rankings.Clients, rankings.Bytes, 24*time.Hour, 10)
					if !keep {
						if len(r.Rows) != 0 {
							t.Fatalf("old clients survived a new identity epoch: %+v", r.Rows)
						}
						return
					}
					if len(r.Rows) != len(truth) || r.Coverage.CoveredSeconds != 4 {
						t.Fatalf("two-hour history: %+v", r)
					}
					for _, row := range r.Rows {
						if n, ok := truth[row.Key]; !ok || row.Bytes != (rankings.Bounds{Lower: n, Upper: n}) || row.Requests != (rankings.Bounds{Lower: 1, Upper: 1}) {
							t.Fatalf("restored row %+v", row)
						}
					}
				}
				check(tc.first, tc.firstPreserves)
				if tc.next != nil {
					check(tc.next, tc.nextPreserves)
				}
			})
		})
	}
}
