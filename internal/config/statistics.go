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

// RankingSources returns the canonical trust policy used for client identities.
// Changes to this policy start a new client history on disk.
func (c *Config) RankingSources() ([]netip.Prefix, string, error) {
	switch c.Statistics.Rankings.ClientSource {
	case "", "peer":
		return nil, "peer", nil
	case "trusted_proxy":
	default:
		return nil, "", fmt.Errorf("statistics.rankings.client_source must be peer or trusted_proxy")
	}
	if len(c.Security.TrustedProxies) == 0 {
		return nil, "", fmt.Errorf("trusted_proxy rankings require security.trusted_proxies")
	}
	prefixes := make([]netip.Prefix, 0, len(c.Security.TrustedProxies))
	for _, value := range c.Security.TrustedProxies {
		p, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err != nil {
			return nil, "", fmt.Errorf("invalid ranking proxy CIDR %q", value)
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
	var policy strings.Builder
	policy.WriteString("trusted_proxy")
	for _, p := range prefixes {
		policy.WriteByte(',')
		policy.WriteString(p.String())
	}
	return prefixes, policy.String(), nil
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
