package cli

import (
	"os"
	"path/filepath"

	"github.com/soulteary/apt-proxy/internal/config"
	"github.com/soulteary/apt-proxy/internal/resource"
)

func (s *Server) buildResourceManager() (*resource.Manager, error) {
	cfg := resource.Config{MaxObjectBytes: resource.DefaultMaxObjectBytes, TotalTempBytes: resource.DefaultTotalTempBytes, MaxActiveDownloads: resource.DefaultMaxActiveDownloads, MinFreeBytes: resource.DefaultMinFreeBytes}
	limits := s.config.Resources
	if limits.MaxObjectMB > 0 {
		cfg.MaxObjectBytes = limits.MaxObjectMB * (1 << 20)
	}
	if limits.TotalTempMB > 0 {
		cfg.TotalTempBytes = limits.TotalTempMB * (1 << 20)
	} else if s.config.Download.TotalSpoolMB > 0 {
		cfg.TotalTempBytes = s.config.Download.TotalSpoolMB * (1 << 20)
	}
	if limits.MaxActiveDownloads > 0 {
		cfg.MaxActiveDownloads = limits.MaxActiveDownloads
	}
	if limits.MinFreeMB > 0 {
		cfg.MinFreeBytes = limits.MinFreeMB * (1 << 20)
	}
	dir := s.downloadTempDir()
	if dir == "" {
		dir = os.TempDir()
	}
	cfg.DiskDirs = []string{dir}
	if limits.DiskProbeBatchKiB != nil {
		cfg.DiskProbeBatchBytes = *limits.DiskProbeBatchKiB * 1024
	}
	cfg.PrioritizeFinalDiskProbe = limits.PrioritizeFinalDiskProbe != nil && *limits.PrioritizeFinalDiskProbe
	if s.config.Storage.Backend != config.StorageBackendS3 {
		// Native httpcache-kit stages entries here before renaming into place.
		cfg.CacheStagingDir = filepath.Join(s.config.CacheDir, "staging", "v1")
	}
	return resource.New(cfg)
}
