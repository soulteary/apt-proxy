// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"net/netip"
	"slices"
	"testing"
)

func TestRankingTrustIsTheUnionOfCIDRs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cidrs, want []string
	}{
		{"contained", []string{"10.0.0.0/8", "10.18.7.1/16", "2001:db8::/32", "2001:db8:1234::/48"}, []string{"10.0.0.0/8", "2001:db8::/32"}},
		{"siblings", []string{"10.128.0.0/9", "10.0.0.0/9", "2001:db8::/33", "2001:db8:8000::/33"}, []string{"10.0.0.0/8", "2001:db8::/32"}},
		{"recursive", []string{"10.0.0.0/10", "10.64.0.0/10", "::ffff:10.128.0.0/105", "2001:db8::/34", "2001:db8:4000::/34", "2001:db8:8000::/33"}, []string{"10.0.0.0/8", "2001:db8::/32"}},
		{"incomplete", []string{"10.64.0.0/10", "10.128.0.0/10", "2001:db8:4000::/34", "2001:db8:8000::/34"}, []string{"10.64.0.0/10", "10.128.0.0/10", "2001:db8:4000::/34", "2001:db8:8000::/34"}},
		{"adjacent to mapped addresses", []string{"::fffe:0:0/97", "::fffe:8000:0/97"}, []string{"::fffe:0:0/95"}},
		{"mapped IPv4 stays IPv4", []string{"::ffff:192.0.2.1/120", "::fffe:0:0/95"}, []string{"192.0.2.0/24", "::fffe:0:0/95"}},
		{"default routes", []string{"0.0.0.0/1", "128.0.0.0/1", "::/1", "8000::/1"}, []string{"0.0.0.0/0", "::/0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Statistics: StatisticsConfig{Rankings: RankingsConfig{ClientSource: "trusted_proxy"}}, Security: SecurityConfig{TrustedProxies: tc.cidrs}}
			p, _, err := cfg.RankingSources()
			var want []netip.Prefix
			for _, v := range tc.want {
				want = append(want, netip.MustParsePrefix(v))
			}
			if err != nil || !slices.Equal(p, want) {
				t.Fatalf("got %v, want %v: %v", p, want, err)
			}
		})
	}
}
