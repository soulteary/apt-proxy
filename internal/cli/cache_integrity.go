package cli

import (
	"runtime"

	"github.com/soulteary/apt-proxy/internal/config"
	httpcache "github.com/soulteary/httpcache-kit/v4"
)

// New server caches require private SHA256 metadata by default. An explicit
// opt-out retains legacy performance when the operator accepts that tradeoff.
func applyCacheIntegrity(cache *httpcache.CacheConfig, mode string) {
	cache.Integrity = httpcache.IntegritySHA256
	if mode == "none" {
		cache.Integrity = httpcache.IntegrityDisabled
	}
}

func (s *Server) diskCacheOption(enabled *bool) bool {
	return enabled != nil && *enabled && (s.config.Storage.Backend == "" || s.config.Storage.Backend == config.StorageBackendDisk)
}

func (s *Server) directStageEnabled(cfg *httpcache.CacheConfig) bool {
	return s.diskCacheOption(s.config.Cache.DirectStage) && cfg.Integrity == httpcache.IntegritySHA256 &&
		!cfg.DisableStagingSweep && (runtime.GOOS == "linux" || runtime.GOOS == "darwin")
}
