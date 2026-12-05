package config

import (
	"fmt"
	"path/filepath"
)

type StatisticsConfig struct {
	Mode string `yaml:"mode"`
	Dir  string `yaml:"dir"`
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
