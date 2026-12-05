package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/soulteary/apt-proxy/internal/sharedcache"
)

func TestStatisticsConfiguration(t *testing.T) {
	path := writeConfigFile(t, "statistics:\n  mode: memory\n  dir: /var/lib/history\n")
	previous := os.Args
	t.Cleanup(func() { os.Args = previous })
	os.Args = []string{"apt-proxy", "--config", path}
	load := func(mode, dir string) {
		t.Helper()
		cfg, err := ParseFlagsWithConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Statistics != (StatisticsConfig{Mode: mode, Dir: dir}) {
			t.Fatalf("statistics = %+v, want %s, %s", cfg.Statistics, mode, dir)
		}
	}
	load("memory", "/var/lib/history")
	t.Setenv(EnvStatisticsMode, "off")
	t.Setenv(EnvStatisticsDir, "/tmp/history")
	load("off", "/tmp/history")
	os.Args = append(os.Args, "--statistics-mode=auto", "--statistics-dir=")
	load("auto", "")
	if err := (StatisticsConfig{Mode: "other"}).Validate(); err == nil {
		t.Fatal("accepted an unknown statistics mode")
	}
}

func TestStatisticsStorageDefaults(t *testing.T) {
	cfg := &Config{CacheDir: t.TempDir()}
	if got := cfg.StatisticsDir(); got != filepath.Join(cfg.CacheDir, ".apt-proxy-stats") {
		t.Fatalf("disk statistics dir = %q", got)
	}
	cfg.Storage.Backend = StorageBackendS3
	if cfg.StatisticsDir() != "" {
		t.Fatal("S3 requires a local statistics volume for persistence")
	}
	cfg.Storage.Backend = StorageBackendDisk
	cfg.SharedCache = &sharedcache.Config{CoordinationDir: t.TempDir()}
	if cfg.StatisticsDir() != "" {
		t.Fatal("shared disk selected a shared statistics directory")
	}
	cfg.Statistics.Dir = "/var/lib/instance"
	if cfg.StatisticsDir() != cfg.Statistics.Dir {
		t.Fatal("ignored instance-local directory")
	}
	merged := MergeConfigs(&Config{}, &Config{Statistics: StatisticsConfig{Mode: "auto", Dir: "/data"}})
	if merged.Statistics.Mode != "auto" || merged.Statistics.Dir != "/data" {
		t.Fatal("lost statistics settings during merge")
	}
}

func TestRankingConfigPrecedenceAndTrustPolicy(t *testing.T) {
	clearConfigEnv(t)
	path := writeConfigFile(t, "statistics:\n  rankings:\n    packages: true\n    clients: true\n    client_source: trusted_proxy\nsecurity:\n  trusted_proxies: [192.0.2.1/24, '2001:db8::/32', '::ffff:192.0.2.0/120', 192.0.2.0/24]\n")
	old := os.Args
	t.Cleanup(func() { os.Args = old })
	os.Args = []string{"apt-proxy", "--config", path}
	load := func() *Config {
		cfg, err := ParseFlagsWithConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := load()
	if !cfg.Statistics.Rankings.Clients || !cfg.Statistics.Rankings.Packages {
		t.Fatal(cfg.Statistics)
	}
	p, policy, err := cfg.RankingSources()
	if err != nil || len(p) != 2 || policy.Canonical != "trusted_proxy,192.0.2.0/24,2001:db8::/32" {
		t.Fatalf("policy=%q, err=%v", policy, err)
	}
	t.Setenv(EnvRankingPackages, "false")
	t.Setenv(EnvRankingClients, "false")
	t.Setenv(EnvRankingClientSource, "peer")
	os.Args = append(os.Args, "--ranking-clients=true")
	cfg = load()
	p, policy, err = cfg.RankingSources()
	if cfg.Statistics.Rankings.Packages || !cfg.Statistics.Rankings.Clients || policy.Canonical != "peer" || len(p) != 0 || err != nil {
		t.Fatal(cfg.Statistics, policy, err)
	}
	for _, tc := range []struct {
		source string
		cidrs  []string
	}{{"invalid", nil}, {"trusted_proxy", nil}, {"trusted_proxy", []string{"not-a-cidr"}}} {
		cfg.Statistics.Rankings.ClientSource = tc.source
		cfg.Security.TrustedProxies = tc.cidrs
		if err := ValidateConfig(cfg); err == nil {
			t.Fatal("accepted invalid policy", tc)
		}
	}
}
