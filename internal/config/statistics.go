package config

import (
	"fmt"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
)

type StatisticsConfig struct {
	Mode     string         `yaml:"mode"`
	Dir      string         `yaml:"dir"`
	Rankings RankingsConfig `yaml:"rankings"`
}

type RankingsConfig struct {
	Packages     bool   `yaml:"packages"`
	Clients      bool   `yaml:"clients"`
	ClientSource string `yaml:"client_source"`
}

type RankingPolicy struct {
	Canonical string
	// Legacy is the previous encoding of this exact configuration. Older key
	// files store only its hash, so other spellings cannot be proved equivalent.
	Legacy string
}

// RankingSources returns the canonical trust policy used for client identities.
// Changes to this policy start a new client history on disk.
func (c *Config) RankingSources() ([]netip.Prefix, RankingPolicy, error) {
	switch c.Statistics.Rankings.ClientSource {
	case "", "peer":
		return nil, RankingPolicy{Canonical: "peer"}, nil
	case "trusted_proxy":
	default:
		return nil, RankingPolicy{}, fmt.Errorf("statistics.rankings.client_source must be peer or trusted_proxy")
	}
	if len(c.Security.TrustedProxies) == 0 {
		return nil, RankingPolicy{}, fmt.Errorf("trusted_proxy rankings require security.trusted_proxies")
	}
	prefixes := make([]netip.Prefix, 0, len(c.Security.TrustedProxies))
	for _, value := range c.Security.TrustedProxies {
		p, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err != nil {
			return nil, RankingPolicy{}, fmt.Errorf("invalid ranking proxy CIDR %q", value)
		}
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		prefixes = append(prefixes, p.Masked())
	}
	slices.SortFunc(prefixes, func(a, b netip.Prefix) int {
		if n := a.Addr().Compare(b.Addr()); n != 0 {
			return n
		}
		return a.Bits() - b.Bits()
	})
	prefixes = slices.Compact(prefixes)
	legacy := encodeRankingPolicy(prefixes)
	union := mergeRankingPrefixes(prefixes)
	return union, RankingPolicy{Canonical: encodeRankingPolicy(union), Legacy: legacy}, nil
}

// Client attribution unmaps IPv4-mapped peers before checking these ranges.
// Trusting the IPv6 sibling of the mapped /96 is therefore equivalent to
// trusting the enclosing /95. Neither spelling grants trust to native IPv4.
var mappedSibling = netip.MustParsePrefix("::fffe:0:0/96")

// Input prefixes are masked, sorted by address and then by prefix length.
// After contained ranges are skipped, only the last two can form siblings.
func mergeRankingPrefixes(prefixes []netip.Prefix) []netip.Prefix {
	out := prefixes[:0]
	for _, p := range prefixes {
		if len(out) > 0 && out[len(out)-1].Contains(p.Addr()) {
			continue
		}
		for {
			if p == mappedSibling {
				p = netip.PrefixFrom(p.Addr(), p.Bits()-1)
			}
			if len(out) == 0 || p.Bits() == 0 {
				break
			}
			last := out[len(out)-1]
			parent := netip.PrefixFrom(p.Addr(), p.Bits()-1).Masked()
			if last.Bits() != p.Bits() || !parent.Contains(last.Addr()) {
				break
			}
			out = out[:len(out)-1]
			p = parent
		}
		out = append(out, p)
	}
	return out
}

func encodeRankingPolicy(prefixes []netip.Prefix) string {
	var policy strings.Builder
	policy.WriteString("trusted_proxy")
	for _, p := range prefixes {
		policy.WriteByte(',')
		policy.WriteString(p.String())
	}
	return policy.String()
}

func (s StatisticsConfig) Validate() error {
	switch s.Mode {
	case "", "auto", "memory", "off":
		return nil
	default:
		return fmt.Errorf("statistics.mode must be auto, memory or off, got %q", s.Mode)
	}
}

// StatisticsDir returns the instance's history directory. Shared cache and S3
// deployments need an explicit directory to persist their local counters.
func (c *Config) StatisticsDir() string {
	if c.Statistics.Dir != "" {
		return c.Statistics.Dir
	}
	if c.CacheDir == "" || c.Storage.Backend == StorageBackendS3 ||
		(c.SharedCache != nil && c.SharedCache.CoordinationDir != "") {
		return ""
	}
	return filepath.Join(c.CacheDir, ".apt-proxy-stats")
}
