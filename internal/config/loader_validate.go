// Copyright 2022 Su Yang
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package config configuration validation and state hand-off.
package config

import (
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/soulteary/apt-proxy/internal/access"
	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/metalink"
	"github.com/soulteary/apt-proxy/internal/passthrough"
	"github.com/soulteary/apt-proxy/internal/sharedcache"
	"github.com/soulteary/apt-proxy/internal/state"
)

// ResolveMode returns the distributions that config enables.
//
// The IDs in config.Modes are resolved against reg, which must already hold
// the distributions from distributions.yaml: an ID is valid only if it is
// registered there. A nil reg knows the built-in distributions. An unknown ID
// is an error; see distro.ResolveModeSet for the rules. Without Modes, the
// single-type config.Mode applies.
func ResolveMode(config *Config, reg *distro.Registry) (distro.ModeSet, error) {
	if len(config.Modes) == 0 {
		return distro.ModeOf(config.Mode), nil
	}
	return distro.ResolveModeSet(config.Modes, reg)
}

// ApplyToState writes the proxy mode, the mirror election setting and the
// per-distro mirror URLs from config into the supplied AppState. Aliases are
// resolved against reg when reg is non-nil, and so are the distribution IDs
// of the mode.
//
// A mode that names an unknown distribution is an error, and st is then left
// unchanged. Callers run this after the registry has been loaded or reloaded,
// which makes it the place where a mode is checked against the distributions
// that exist.
//
// This replaces the previous package-global UpdateGlobalState helper:
// callers must now own (and supply) the AppState explicitly so that
// multiple Servers in the same process can each configure their own
// state without collision.
func ApplyToState(config *Config, st *state.AppState, reg *distro.Registry) error {
	if config == nil {
		return fmt.Errorf("config: ApplyToState called with nil Config")
	}
	if st == nil {
		return fmt.Errorf("config: ApplyToState called with nil AppState")
	}

	mode, err := ResolveMode(config, reg)
	if err != nil {
		return err
	}
	st.SetProxyModeSet(mode)
	st.SetMirrorElection(!config.Mirrors.DisableElection)
	st.SetMirrorWithRegistry(distro.TypeUbuntu, config.Mirrors.Ubuntu, reg)
	st.SetMirrorWithRegistry(distro.TypeUbuntuPorts, config.Mirrors.UbuntuPorts, reg)
	st.SetMirrorWithRegistry(distro.TypeDebian, config.Mirrors.Debian, reg)
	st.SetDebianSecurityMirrorWithRegistry(config.Mirrors.DebianSecurity, reg)
	st.SetMirrorWithRegistry(distro.TypeCentOS, config.Mirrors.CentOS, reg)
	st.SetMirrorWithRegistry(distro.TypeAlpine, config.Mirrors.Alpine, reg)
	return nil
}

// ValidateConfig performs validation on the configuration to ensure all required
// fields are set and valid. Returns an error if validation fails.
func ValidateConfig(config *Config) error {
	if config == nil {
		return fmt.Errorf("configuration cannot be nil")
	}
	if err := config.MirrorHealth.Validate(); err != nil {
		return err
	}
	if err := config.Statistics.Validate(); err != nil {
		return err
	}

	if _, _, err := config.RankingSources(); err != nil {
		return err
	}

	if _, err := access.NewClients(config.Security.DownloadAllowCIDRs, config.Security.DownloadDenyCIDRs); err != nil {
		return err
	}
	if _, err := access.NewUpstream(config.UpstreamAccess); err != nil {
		return err
	}
	if _, err := metalink.New(config.Metalink, config.UpstreamAccess); err != nil {
		return err
	}
	if config.Download.MaxSpoolMB < 0 || config.Download.TotalSpoolMB < 0 || config.Download.TimeoutSeconds < 0 {
		return fmt.Errorf("download limits cannot be negative")
	}
	if config.Download.MaxSpoolMB > math.MaxInt64/(1<<20) || config.Download.TotalSpoolMB > math.MaxInt64/(1<<20) || config.Download.TimeoutSeconds > math.MaxInt64/int64(time.Second) {
		return fmt.Errorf("download limits overflow internal units")
	}
	if err := ValidateResourceBackend(config.Resources, config.Storage.Backend); err != nil {
		return err
	}
	if err := ValidateCacheIntegrity(config.Cache.Integrity); err != nil {
		return err
	}
	if _, err := sharedcache.New(config.SharedCache); err != nil {
		return err
	}
	if config.SharedCache != nil && config.SharedCache.CoordinationDir != "" {
		if config.Storage.Backend != "" && config.Storage.Backend != StorageBackendDisk {
			return fmt.Errorf("shared disk coordination requires disk storage")
		}
		if _, err := sharedcache.NewFileCoordinator(config.SharedCache.CoordinationDir); err != nil {
			return err
		}
	}
	if config.Listen == "" {
		return fmt.Errorf("listen address must be specified")
	}

	// Validate listen address format (host:port or :port)
	if _, _, err := net.SplitHostPort(config.Listen); err != nil {
		return fmt.Errorf("invalid listen address %q: %w", config.Listen, err)
	}
	if config.Security.EnableAPIAuth && strings.TrimSpace(config.Security.APIKey) == "" {
		return fmt.Errorf("API authentication is enabled but api_key is empty")
	}

	// The passthrough allowlist widens what apt-proxy will fetch, so a typo in
	// it must not be tolerated: refuse to start rather than silently allow
	// less (or more) than the operator wrote.
	if _, err := passthrough.Parse(config.Passthrough); err != nil {
		return fmt.Errorf("invalid passthrough configuration: %w", err)
	}

	// Validate storage backend selection and corresponding fields. The
	// CacheDir checks below only apply to the local-disk backend; S3 uses
	// remote object storage and shouldn't be tied to a writable local path.
	switch config.Storage.Backend {
	case "", StorageBackendDisk:
		if config.CacheDir == "" {
			return fmt.Errorf("cache directory must be specified")
		}
		// Ensure cache directory exists and is writable
		if err := os.MkdirAll(config.CacheDir, 0750); err != nil {
			return fmt.Errorf("cache directory %q cannot be created: %w", config.CacheDir, err)
		}
		// Check writable by creating a temp file
		testFile := filepath.Join(config.CacheDir, ".apt-proxy-write-test")
		if err := os.WriteFile(testFile, nil, 0600); err != nil {
			return fmt.Errorf("cache directory %q is not writable: %w", config.CacheDir, err)
		}
		_ = os.Remove(testFile)
	case StorageBackendS3:
		if config.Storage.S3.Endpoint == "" {
			return fmt.Errorf("S3 endpoint must be specified when storage backend is %q", StorageBackendS3)
		}
		if config.Storage.S3.Bucket == "" {
			return fmt.Errorf("S3 bucket must be specified when storage backend is %q", StorageBackendS3)
		}
		// Allow anonymous credentials for fully-public/shared buckets, but
		// loudly require both keys when one is supplied: an empty secret
		// against a populated access key almost always means a misconfig.
		if (config.Storage.S3.AccessKey != "") != (config.Storage.S3.SecretKey != "") {
			return fmt.Errorf("S3 access_key and secret_key must be set together")
		}
		// Surface the historical "S3 ignores cache.dir" rule. We previously
		// silently dropped the value; emit a one-line stderr warning when the
		// operator supplied a non-default cache directory so the special case
		// is observable instead of buried in README.
		if config.CacheDir != "" && config.CacheDir != DefaultCacheDir {
			fmt.Fprintf(os.Stderr,
				"warning: storage backend is %q; ignoring cache.dir=%q (cache.dir/--cachedir/APT_PROXY_CACHEDIR only apply when backend is %q)\n",
				StorageBackendS3, config.CacheDir, StorageBackendDisk)
		}
	default:
		return fmt.Errorf("unknown storage backend %q (expected %q or %q)",
			config.Storage.Backend, StorageBackendDisk, StorageBackendS3)
	}

	// Validate TLS configuration
	if config.TLS.Enabled {
		if config.TLS.CertFile == "" {
			return fmt.Errorf("TLS certificate file must be specified when TLS is enabled")
		}
		if config.TLS.KeyFile == "" {
			return fmt.Errorf("TLS key file must be specified when TLS is enabled")
		}
		// Check if certificate file exists
		if _, err := os.Stat(config.TLS.CertFile); os.IsNotExist(err) {
			return fmt.Errorf("TLS certificate file not found: %s", config.TLS.CertFile)
		}
		// Check if key file exists
		if _, err := os.Stat(config.TLS.KeyFile); os.IsNotExist(err) {
			return fmt.Errorf("TLS key file not found: %s", config.TLS.KeyFile)
		}
	}

	return nil
}
