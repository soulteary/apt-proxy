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

// Package config provides configuration management for apt-proxy.
package config

import (
	"time"

	"github.com/soulteary/apt-proxy/internal/access"
	"github.com/soulteary/apt-proxy/internal/metalink"
	"github.com/soulteary/apt-proxy/internal/mirrorhealth"
	"github.com/soulteary/apt-proxy/internal/sharedcache"
)

// Storage backend identifiers used by StorageConfig.Backend.
const (
	StorageBackendDisk = "disk"
	StorageBackendS3   = "s3"
)

// Config holds all application configuration
type Config struct {
	Statistics              StatisticsConfig       `yaml:"statistics"`
	Metalink                *metalink.Config       `yaml:"metalink"`
	SharedCache             *sharedcache.Config    `yaml:"shared_cache"`
	MirrorHealth            *mirrorhealth.Config   `yaml:"mirror_health"`
	UpstreamAccess          *access.UpstreamConfig `yaml:"upstream_access"`
	Resources               ResourceConfig         `yaml:"resources"`
	Download                DownloadConfig         `yaml:"download"`
	Debug                   bool                   `yaml:"debug"`
	CacheDir                string                 `yaml:"cache_dir"`
	Mode                    int                    `yaml:"mode"`
	Listen                  string                 `yaml:"listen"`
	Mirrors                 MirrorConfig           `yaml:"mirrors"`
	Cache                   CacheConfig            `yaml:"cache"`
	Storage                 StorageConfig          `yaml:"storage"`
	TLS                     TLSConfig              `yaml:"tls"`
	Security                SecurityConfig         `yaml:"security"`
	DistributionsConfigPath string                 `yaml:"distributions_config"`
	// Passthrough lists third-party origins apt-proxy may fetch and cache
	// unrewritten, e.g. "ppa.launchpad.net" or "https://download.docker.com".
	// Empty (the default) means apt-proxy serves only the distributions it is
	// configured for; it is never an open forward proxy.
	Passthrough []string `yaml:"passthrough"`
	// PassthroughFollowRedirects makes apt-proxy follow the redirects that
	// passthrough origins answer with (default true). A redirect target does
	// not have to be listed in Passthrough, but it must have public addresses.
	// False passes every redirect to the client and keeps upstream fetches
	// within Passthrough.
	PassthroughFollowRedirects bool `yaml:"passthrough_follow_redirects"`
	OfficialHTTPSMarkers       bool `yaml:"official_https_markers"`
	// Modes is the mode setting as written in --mode, APT_PROXY_MODE or the
	// config file: "all", or the IDs of the distributions to serve. The IDs
	// are not checked by the loaders, because those from distributions.yaml
	// are unknown until the distribution registry is loaded; ResolveMode
	// checks them.
	//
	// When Modes is not empty it takes precedence over Mode. Mode is the form
	// for code that builds a Config directly: one distribution type
	// (distro.Type*), or distro.TypeAllDistros for every distribution.
	Modes []string `yaml:"-"`
	// UpstreamKeepAlive enables HTTP keep-alive to upstream mirrors (default true).
	UpstreamKeepAlive bool `yaml:"upstream_keep_alive"`
}

// StorageConfig selects and configures the cache storage backend.
// "disk" (default) keeps the cache on the local filesystem under CacheDir;
// "s3" puts every cached body/header into an S3-compatible bucket so that
// many apt-proxy instances can share a single cache pool.
type StorageConfig struct {
	// Backend selects which storage implementation to use.
	// Empty defaults to "disk" for backward compatibility.
	Backend string   `yaml:"backend"`
	S3      S3Config `yaml:"s3"`
}

// S3Config holds the S3-compatible-storage credentials and tunables.
// Endpoint, Bucket, AccessKey and SecretKey are required when Backend == "s3";
// the rest of the fields have sensible defaults.
type S3Config struct {
	// Endpoint is the host[:port] of the S3 service, e.g. "s3.amazonaws.com"
	// or "minio.example.com:9000".
	Endpoint string `yaml:"endpoint"`
	// Region is the AWS-style region; required for AWS S3, ignored by most
	// MinIO-flavoured services.
	Region string `yaml:"region"`
	// Bucket is the destination bucket. It must already exist.
	Bucket string `yaml:"bucket"`
	// Prefix is an optional sub-path inside the bucket (e.g. "apt-proxy/")
	// allowing several deployments to share one bucket safely.
	Prefix string `yaml:"prefix"`
	// AccessKey / SecretKey are the static IAM credentials.
	AccessKey string `yaml:"access_key"`
	SecretKey string `yaml:"secret_key"`
	// SessionToken is the optional STS session token.
	SessionToken string `yaml:"session_token"`
	// UseSSL enables HTTPS to the endpoint. Defaults to true.
	UseSSL bool `yaml:"use_ssl"`
	// UsePathStyle forces path-style URLs. MinIO/Ceph generally need this.
	UsePathStyle bool `yaml:"use_path_style"`
	// InlineMaxMB is the in-memory write-buffer threshold in mebibytes.
	// Writes whose total size exceeds this value spill to a temp file before
	// being uploaded. Zero falls back to the package default (32).
	InlineMaxMB int64 `yaml:"inline_max_mb"`
	// TempDir is where spilled writes are staged. Empty means os.TempDir().
	TempDir string `yaml:"temp_dir"`
}

// SecurityConfig holds security-related configuration
type SecurityConfig struct {
	// DownloadAllowCIDRs restricts package downloads by connection peer. Empty allows all.
	DownloadAllowCIDRs []string `yaml:"download_allow_cidrs"`
	// DownloadDenyCIDRs takes precedence over the allow list.
	DownloadDenyCIDRs []string `yaml:"download_deny_cidrs"`
	// APIKey is the key required for accessing protected API endpoints.
	// If empty, API authentication is disabled.
	APIKey string `yaml:"api_key"`
	// EnableAPIAuth enables API authentication when APIKey is set.
	EnableAPIAuth bool `yaml:"enable_api_auth"`
	// APIRateLimitPerMinute limits API requests per IP per minute (0 = disabled). Default 60.
	APIRateLimitPerMinute int `yaml:"api_rate_limit_per_minute"`
	// TrustedProxies is the list of CIDR networks (e.g. "10.0.0.0/8") whose
	// X-Forwarded-For header is honored for the API rate-limit / IP-based
	// audit fields. Leave empty to ignore XFF entirely (default secure).
	TrustedProxies []string `yaml:"trusted_proxies"`
}

// TLSConfig holds TLS/HTTPS configuration
type TLSConfig struct {
	// Enabled indicates whether TLS is enabled
	Enabled bool `yaml:"enabled"`
	// CertFile is the path to the TLS certificate file
	CertFile string `yaml:"cert_file"`
	// KeyFile is the path to the TLS private key file
	KeyFile string `yaml:"key_file"`
}

// MirrorConfig holds mirror-specific configuration
type MirrorConfig struct {
	Ubuntu         string `yaml:"ubuntu"`
	UbuntuPorts    string `yaml:"ubuntu_ports"`
	Debian         string `yaml:"debian"`
	DebianSecurity string `yaml:"debian_security"`
	CentOS         string `yaml:"centos"`
	Alpine         string `yaml:"alpine"`
	// DisableElection turns mirror election off: a distribution without a
	// pinned mirror then uses its official address and nothing is probed. The
	// user-facing option is the positive mirrors.election / -mirror-election,
	// default true. The field holds its negation so that a Config built
	// without the loader keeps election on.
	DisableElection bool `yaml:"-"`
}

// CacheConfig holds cache-specific configuration.
//
// Only the *GB / *Hours / *Min fields are user-facing in YAML (via the
// human-friendly YAMLConfig.Cache.* schema). The raw byte / time.Duration
// fields are internal representations populated by the loader; they carry
// `yaml:"-"` so the struct does not falsely advertise YAML support for
// "max_size" / "ttl" / "cleanup_interval" etc.
type CacheConfig struct {
	// Integrity is sha256 (default) or none, configured via YAML.
	Integrity string `yaml:"-"`
	// Nil inherits the base YAML setting. These options default to off.
	VerifiedSnapshots    *bool `yaml:"-"`
	VaryMetadataLookup   *bool `yaml:"-"`
	DirectStage          *bool `yaml:"-"`
	DeferUnknownSHA256   *bool `yaml:"-"`
	DeferFixedStageClose *bool `yaml:"-"`
	// MaxSize is the maximum cache size in bytes (default: 10GB).
	// Internal representation; not read from YAML.
	MaxSize int64 `yaml:"-"`
	// MaxSizeGB is an alternative way to specify max size in GB for YAML config.
	// Not read from the top-level Config YAML; YAMLConfig.Cache.MaxSizeGB
	// is the user-facing knob.
	MaxSizeGB int64 `yaml:"-"`
	// TTL is the time-to-live for cached items (default: 7 days).
	// Internal representation; not read from YAML.
	TTL time.Duration `yaml:"-"`
	// TTLHours is an alternative way to specify TTL in hours for YAML config.
	// Not read from the top-level Config YAML; YAMLConfig.Cache.TTLHours
	// is the user-facing knob.
	TTLHours int `yaml:"-"`
	// CleanupInterval is the interval between cleanup runs (default: 1 hour).
	// Internal representation; not read from YAML.
	CleanupInterval time.Duration `yaml:"-"`
	// CleanupIntervalMin is an alternative way to specify cleanup interval in minutes for YAML config.
	// Not read from the top-level Config YAML; YAMLConfig.Cache.CleanupIntervalMin
	// is the user-facing knob.
	CleanupIntervalMin int `yaml:"-"`
}

// DownloadConfig limits upstream fetch time and unknown-length temporary bodies.
// Zero fields select bounded defaults; these settings are configured via YAML.
type DownloadConfig struct {
	MaxSpoolMB     int64 `yaml:"max_spool_mb"`
	TotalSpoolMB   int64 `yaml:"total_spool_mb"`
	TimeoutSeconds int64 `yaml:"timeout_seconds"`
}
