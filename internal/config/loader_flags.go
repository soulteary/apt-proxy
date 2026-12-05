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

// Package config CLI flag definitions and CLI/ENV resolution helpers.
package config

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/mirrors"
	"github.com/soulteary/cli-kit/configutil"
)

// defineFlags defines all command-line flags for the application.
// This function is shared between ParseFlags and ParseFlagsWithConfigFile.
func defineFlags(flags *flag.FlagSet) {
	flags.String("host", DefaultHost, "the host to bind to")
	flags.String("port", DefaultPort, "the port to bind to")
	flags.String("mode", distro.DistroAll,
		"comma-separated distributions to serve: all, or any of ubuntu / ubuntu-ports / debian / centos / alpine and the IDs in distributions.yaml")
	flags.Bool("debug", false, "whether to output debugging logging")
	flags.String("cachedir", DefaultCacheDir, "the dir to store cache data in")
	flags.String("statistics-mode", "auto", "repository traffic history: auto, memory or off")
	flags.Bool("ranking-packages", false, "collect popular cached packages for authenticated reports")
	flags.Bool("ranking-clients", false, "collect pseudonymous client rankings for authenticated reports")
	flags.String("ranking-client-source", "peer", "client ranking address source: peer or trusted_proxy")
	flags.String("statistics-dir", "", "instance-local directory for repository traffic history")
	flags.String("ubuntu", "", "the ubuntu mirror for fetching packages")
	flags.String("ubuntu-ports", "", "the ubuntu ports mirror for fetching packages")
	flags.String("debian", "", "the debian mirror for fetching packages")
	flags.String("debian-security", "", "the Debian security mirror for fetching security updates")
	flags.String("centos", "", "the centos mirror for fetching packages")
	flags.String("alpine", "", "the alpine mirror for fetching packages")
	flags.Bool("mirror-election", true,
		"elect the fastest mirror for a distribution without a specified mirror; false uses its official address")
	flags.String("distributions-config", "", "path to distributions YAML (distributions.yaml)")
	flags.String("passthrough", "",
		"comma-separated third-party origins to fetch and cache unrewritten (e.g. ppa.launchpad.net,https://download.docker.com)")

	// Cache configuration flags
	flags.Int64("cache-max-size", DefaultCacheMaxSizeGB,
		"maximum cache size in GB (0 to disable size limit)")
	flags.Int("cache-ttl", DefaultCacheTTLHours,
		"cache TTL in hours (0 to disable TTL-based eviction)")
	flags.Int("cache-cleanup-interval", DefaultCacheCleanupIntervalMin,
		"cache cleanup interval in minutes (0 to disable automatic cleanup)")

	// TLS configuration flags
	flags.Bool("tls", false, "enable TLS/HTTPS")
	flags.String("tls-cert", "", "path to TLS certificate file")
	flags.String("tls-key", "", "path to TLS private key file")

	// Security: API rate limit (0 = disabled)
	flags.Int("api-rate-limit", DefaultAPIRateLimitPerMinute, "API requests per IP per minute (0=disabled)")
	// Security: explicit toggle for API authentication.
	// If APIKey is set this is auto-enabled; flag/ENV lets users force it off
	// or enable a placeholder for forward-compatible deployments.
	flags.Bool("enable-api-auth", false, "explicitly enable API authentication middleware")
	// Security: API key for protected endpoints (also auto-enables auth)
	flags.String("api-key", "", "API key for protected endpoints")
	// Security: trusted proxies for honoring X-Forwarded-For (comma-separated CIDRs)
	flags.String("trusted-proxies", "", "comma-separated CIDRs whose X-Forwarded-For is trusted by the API rate-limiter")
	// Configuration file (only honored by ParseFlagsWithConfigFile)
	flags.String("config", "", "path to YAML configuration file")

	// Passthrough: follow the redirects of allowlisted origins (default true)
	flags.Bool("passthrough-follow-redirects", true, "follow redirects from passthrough origins, including to public hosts outside the allowlist")
	flags.Bool("official-https-markers", true, "accept HTTPS rewrite markers for official Debian archives when Debian is enabled")

	// Upstream: keep-alive to mirrors (default true)
	flags.Bool("upstream-keep-alive", true, "enable HTTP keep-alive to upstream mirrors")

	// Storage backend selection (disk | s3). Empty/disk = local filesystem.
	flags.String("storage-backend", DefaultStorageBackend, "cache storage backend: disk | s3")

	// S3 storage backend flags (only honored when storage-backend=s3).
	flags.String("s3-endpoint", "", "S3 endpoint host[:port], e.g. s3.amazonaws.com or minio.local:9000")
	flags.String("s3-region", "", "S3 region (required for AWS S3, ignored by most MinIO services)")
	flags.String("s3-bucket", "", "S3 bucket name (must already exist)")
	flags.String("s3-prefix", DefaultS3Prefix, "S3 object key prefix (default apt-proxy/)")
	flags.String("s3-access-key", "", "S3 access key ID")
	flags.String("s3-secret-key", "", "S3 secret access key")
	flags.String("s3-session-token", "", "optional S3 STS session token")
	flags.Bool("s3-use-ssl", true, "use HTTPS to talk to the S3 endpoint")
	flags.Bool("s3-use-path-style", false, "force path-style URLs (needed for MinIO/Ceph)")
	flags.Int64("s3-inline-max-mb", DefaultS3InlineMaxMB, "in-memory write threshold (MiB) before spilling to TempDir")
	flags.String("s3-temp-dir", "", "directory for spilled writes (default os.TempDir())")
}

// flagGroups defines the visual grouping used when rendering -h output.
// The order here is the order users see; flags omitted from any group fall
// back to a final "Other" section so we never silently hide options.
var flagGroups = []struct {
	title string
	flags []string
}{
	{
		title: "Server / Mode",
		flags: []string{"host", "port", "mode", "debug", "config", "distributions-config"},
	},
	{
		title: "Traffic statistics",
		flags: []string{"statistics-mode", "statistics-dir", "ranking-packages", "ranking-clients", "ranking-client-source"},
	},
	{
		title: "Cache (used when storage backend is \"disk\")",
		flags: []string{"cachedir", "cache-max-size", "cache-ttl", "cache-cleanup-interval"},
	},
	{
		title: "Mirrors",
		flags: []string{"ubuntu", "ubuntu-ports", "debian", "debian-security", "centos", "alpine", "mirror-election", "passthrough", "passthrough-follow-redirects", "official-https-markers"},
	},
	{
		title: "TLS",
		flags: []string{"tls", "tls-cert", "tls-key"},
	},
	{
		title: "Security (API)",
		flags: []string{"api-key", "enable-api-auth", "api-rate-limit", "trusted-proxies"},
	},
	{
		title: "Upstream",
		flags: []string{"upstream-keep-alive"},
	},
	{
		title: "Storage backend (disk | s3)",
		flags: []string{
			"storage-backend",
			"s3-endpoint", "s3-region", "s3-bucket", "s3-prefix",
			"s3-access-key", "s3-secret-key", "s3-session-token",
			"s3-use-ssl", "s3-use-path-style",
			"s3-inline-max-mb", "s3-temp-dir",
		},
	},
}

// installGroupedUsage replaces the FlagSet's default Usage with a topic-
// grouped renderer. The 30+ flags are visually compressed into 7 sections,
// matching the README's "Configuration Options" table, so the surface no
// longer feels like a wall of text. Every flag still appears verbatim;
// stragglers (flags missing from flagGroups) land in a trailing "Other"
// group so adding a new flag without updating the groups can't hide it.
func installGroupedUsage(flags *flag.FlagSet) {
	flags.Usage = func() {
		out := flags.Output()
		name := flags.Name()
		if name == "" {
			name = "apt-proxy"
		}
		// Usage output goes to a best-effort writer (typically os.Stderr);
		// surfacing transient write errors here would only obscure the help
		// text the user actually asked for, so we deliberately ignore them.
		_, _ = fmt.Fprintf(out, "Usage of %s:\n", name)
		_, _ = fmt.Fprintln(out, "Every flag has a 1:1 ENV (APT_PROXY_*) and YAML equivalent; see README for the full schema.")

		seen := map[string]bool{}
		for _, g := range flagGroups {
			_, _ = fmt.Fprintf(out, "\n# %s\n", g.title)
			for _, name := range g.flags {
				f := flags.Lookup(name)
				if f == nil {
					continue
				}
				printFlag(out, f)
				seen[name] = true
			}
		}

		var leftovers []*flag.Flag
		flags.VisitAll(func(f *flag.Flag) {
			if !seen[f.Name] {
				leftovers = append(leftovers, f)
			}
		})
		if len(leftovers) > 0 {
			_, _ = fmt.Fprintln(out, "\n# Other")
			for _, f := range leftovers {
				printFlag(out, f)
			}
		}
	}
}

// printFlag mirrors the layout of flag.PrintDefaults closely enough that
// users used to the standard help output recognise each entry, while
// keeping our renderer self-contained (PrintDefaults sorts globally and
// does not honour group ordering).
func printFlag(out io.Writer, f *flag.Flag) {
	// See installGroupedUsage: write errors on the help stream are not
	// actionable, so we discard them rather than half-render the output.
	_, _ = fmt.Fprintf(out, "  -%s", f.Name)
	if typeName, _ := flag.UnquoteUsage(f); typeName != "" {
		_, _ = fmt.Fprintf(out, " %s", typeName)
	}
	_, _ = fmt.Fprintln(out)
	if f.Usage != "" {
		_, _ = fmt.Fprintf(out, "    \t%s", f.Usage)
		if f.DefValue != "" {
			_, _ = fmt.Fprintf(out, " (default %q)", f.DefValue)
		}
		_, _ = fmt.Fprintln(out)
	} else if f.DefValue != "" {
		_, _ = fmt.Fprintf(out, "    \t(default %q)\n", f.DefValue)
	}
}

// cliExplicit tracks which fields were explicitly set on the CLI / via ENV.
// This lets MergeConfigsWithExplicit distinguish "user wrote false/0" from
// "field defaulted to false/0", which the legacy MergeConfigs cannot.
// splitCommaList turns a comma-separated flag/env value into a trimmed slice,
// dropping empties. Shared by every list-shaped option so they behave alike.
func splitCommaList(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

type cliExplicit struct {
	StatisticsMode        bool
	StatisticsDir         bool
	RankingPackages       bool
	RankingClients        bool
	RankingClientSource   bool
	Debug                 bool
	CacheDir              bool
	Mode                  bool
	Listen                bool
	UbuntuMirror          bool
	UbuntuPortsMirror     bool
	DebianMirror          bool
	DebianSecurityMirror  bool
	CentOSMirror          bool
	AlpineMirror          bool
	MirrorElection        bool
	CacheMaxSize          bool
	CacheTTL              bool
	CacheCleanupInterval  bool
	TLSEnabled            bool
	TLSCertFile           bool
	TLSKeyFile            bool
	APIKey                bool
	EnableAPIAuth         bool
	APIRateLimitPerMinute bool
	TrustedProxies        bool
	Passthrough           bool
	PassthroughRedirects  bool
	OfficialHTTPSMarkers  bool
	UpstreamKeepAlive     bool
	DistributionsConfig   bool

	StorageBackend bool
	S3Endpoint     bool
	S3Region       bool
	S3Bucket       bool
	S3Prefix       bool
	S3AccessKey    bool
	S3SecretKey    bool
	S3SessionToken bool
	S3UseSSL       bool
	S3UsePathStyle bool
	S3InlineMaxMB  bool
	S3TempDir      bool
}

// flagOrEnvSet reports whether a CLI flag or its environment variable was
// explicitly provided. We can't simply consult flag.Visit because the
// configutil.Resolve* helpers fall back to ENV without flagging the flag
// as visited; checking both sources mirrors what the resolver does.
func flagOrEnvSet(flags *flag.FlagSet, name, env string) bool {
	if flagVisited(flags, name) {
		return true
	}
	if env != "" {
		if _, ok := os.LookupEnv(env); ok {
			return true
		}
	}
	return false
}

// flagOrEnvValueSet is flagOrEnvSet for options whose value cannot be empty:
// booleans and numbers. The resolvers ignore an environment
// variable that is set to the empty string and return the built-in default,
// so such a variable does not count as explicit. Container tooling passes
// empty variables for unset host variables; counting them would replace the
// config file's value with the default, for example turning off
// authentication the file enables.
func flagOrEnvValueSet(flags *flag.FlagSet, name, env string) bool {
	if flagVisited(flags, name) {
		return true
	}
	return env != "" && strings.TrimSpace(os.Getenv(env)) != ""
}

// resolveModes returns the distributions named by --mode or, when the flag
// names none, by APT_PROXY_MODE. The value is a comma-separated list. An empty
// value is the same as an unset one at both levels, for the reason given at
// flagOrEnvValueSet.
func resolveModes(flags *flag.FlagSet) []string {
	if flagVisited(flags, "mode") {
		if modes := splitCommaList(flags.Lookup("mode").Value.String()); len(modes) > 0 {
			return modes
		}
	}
	return splitCommaList(os.Getenv(EnvMode))
}

func flagVisited(flags *flag.FlagSet, name string) bool {
	if flags == nil {
		return false
	}
	var seen bool
	flags.Visit(func(f *flag.Flag) {
		if f.Name == name {
			seen = true
		}
	})
	return seen
}

// buildCLIConfig builds a Config from CLI flags and environment variables.
// Default values are used when flags/env vars are not set.
// The returned cliExplicit mask records which fields were explicitly set
// (CLI flag or ENV) so MergeConfigsWithExplicit can honor false/0 overrides.
func buildCLIConfig(flags *flag.FlagSet, defaultHost, defaultPort, defaultCacheDir string, defaultCacheMaxSizeGB int64, defaultCacheTTLHours, defaultCacheCleanupIntervalMin int) (*Config, *cliExplicit) {
	ex := &cliExplicit{
		StatisticsMode:        flagOrEnvSet(flags, "statistics-mode", EnvStatisticsMode),
		RankingPackages:       flagOrEnvSet(flags, "ranking-packages", EnvRankingPackages),
		RankingClients:        flagOrEnvSet(flags, "ranking-clients", EnvRankingClients),
		RankingClientSource:   flagOrEnvSet(flags, "ranking-client-source", EnvRankingClientSource),
		StatisticsDir:         flagOrEnvSet(flags, "statistics-dir", EnvStatisticsDir),
		Debug:                 flagOrEnvValueSet(flags, "debug", EnvDebug),
		CacheDir:              flagOrEnvSet(flags, "cachedir", EnvCacheDir),
		UbuntuMirror:          flagOrEnvSet(flags, "ubuntu", EnvUbuntu),
		UbuntuPortsMirror:     flagOrEnvSet(flags, "ubuntu-ports", EnvUbuntuPorts),
		DebianMirror:          flagOrEnvSet(flags, "debian", EnvDebian),
		DebianSecurityMirror:  flagOrEnvSet(flags, "debian-security", EnvDebianSecurity),
		CentOSMirror:          flagOrEnvSet(flags, "centos", EnvCentOS),
		AlpineMirror:          flagOrEnvSet(flags, "alpine", EnvAlpine),
		MirrorElection:        flagOrEnvValueSet(flags, "mirror-election", EnvMirrorElection),
		CacheMaxSize:          flagOrEnvValueSet(flags, "cache-max-size", EnvCacheMaxSize),
		CacheTTL:              flagOrEnvValueSet(flags, "cache-ttl", EnvCacheTTL),
		CacheCleanupInterval:  flagOrEnvValueSet(flags, "cache-cleanup-interval", EnvCacheCleanupInterval),
		TLSEnabled:            flagOrEnvValueSet(flags, "tls", EnvTLSEnabled),
		TLSCertFile:           flagOrEnvSet(flags, "tls-cert", EnvTLSCertFile),
		TLSKeyFile:            flagOrEnvSet(flags, "tls-key", EnvTLSKeyFile),
		APIKey:                flagOrEnvSet(flags, "api-key", EnvAPIKey),
		EnableAPIAuth:         flagOrEnvValueSet(flags, "enable-api-auth", EnvEnableAPIAuth),
		APIRateLimitPerMinute: flagOrEnvValueSet(flags, "api-rate-limit", EnvAPIRateLimitPerMinute),
		TrustedProxies:        flagOrEnvSet(flags, "trusted-proxies", EnvTrustedProxies),
		Passthrough:           flagOrEnvSet(flags, "passthrough", EnvPassthrough),
		PassthroughRedirects:  flagOrEnvValueSet(flags, "passthrough-follow-redirects", EnvPassthroughFollowRedirects),
		OfficialHTTPSMarkers:  flagOrEnvValueSet(flags, "official-https-markers", EnvOfficialHTTPSMarkers),
		UpstreamKeepAlive:     flagOrEnvValueSet(flags, "upstream-keep-alive", EnvUpstreamKeepAlive),
		DistributionsConfig:   flagOrEnvSet(flags, "distributions-config", EnvDistributionsConfig),

		StorageBackend: flagOrEnvSet(flags, "storage-backend", EnvStorageBackend),
		S3Endpoint:     flagOrEnvSet(flags, "s3-endpoint", EnvS3Endpoint),
		S3Region:       flagOrEnvSet(flags, "s3-region", EnvS3Region),
		S3Bucket:       flagOrEnvSet(flags, "s3-bucket", EnvS3Bucket),
		S3Prefix:       flagOrEnvSet(flags, "s3-prefix", EnvS3Prefix),
		S3AccessKey:    flagOrEnvSet(flags, "s3-access-key", EnvS3AccessKey),
		S3SecretKey:    flagOrEnvSet(flags, "s3-secret-key", EnvS3SecretKey),
		S3SessionToken: flagOrEnvSet(flags, "s3-session-token", EnvS3SessionToken),
		S3UseSSL:       flagOrEnvValueSet(flags, "s3-use-ssl", EnvS3UseSSL),
		S3UsePathStyle: flagOrEnvValueSet(flags, "s3-use-path-style", EnvS3UsePathStyle),
		S3InlineMaxMB:  flagOrEnvValueSet(flags, "s3-inline-max-mb", EnvS3InlineMaxMB),
		S3TempDir:      flagOrEnvSet(flags, "s3-temp-dir", EnvS3TempDir),
	}
	hostSet := flagOrEnvSet(flags, "host", EnvHost)
	portSet := flagOrEnvSet(flags, "port", EnvPort)
	ex.Listen = hostSet || portSet

	host := configutil.ResolveString(flags, "host", EnvHost, defaultHost, true)
	port := configutil.ResolveString(flags, "port", EnvPort, defaultPort, true)
	debug := configutil.ResolveBool(flags, "debug", EnvDebug, false)
	cacheDir := configutil.ResolveString(flags, "cachedir", EnvCacheDir, defaultCacheDir, true)

	// Resolve mode. The values are kept as written: an ID defined in
	// distributions.yaml cannot be checked before that file is loaded, so
	// ResolveMode validates them against the registry at startup.
	modes := resolveModes(flags)
	// A flag or variable that names no distribution is not explicit. It must
	// not replace the config file's mode with the default.
	ex.Mode = len(modes) > 0

	// Resolve distributions config path
	distributionsConfig := configutil.ResolveString(flags, "distributions-config", EnvDistributionsConfig, "", true)

	// Resolve mirror configurations
	ubuntu := configutil.ResolveString(flags, "ubuntu", EnvUbuntu, "", true)
	ubuntuPorts := configutil.ResolveString(flags, "ubuntu-ports", EnvUbuntuPorts, "", true)
	debian := configutil.ResolveString(flags, "debian", EnvDebian, "", true)
	debianSecurity := configutil.ResolveString(flags, "debian-security", EnvDebianSecurity, "", true)
	centos := configutil.ResolveString(flags, "centos", EnvCentOS, "", true)
	alpine := configutil.ResolveString(flags, "alpine", EnvAlpine, "", true)
	mirrorElection := configutil.ResolveBool(flags, "mirror-election", EnvMirrorElection, true)

	// Resolve cache configurations
	cacheMaxSizeGB := configutil.ResolveInt64(flags, "cache-max-size", EnvCacheMaxSize, defaultCacheMaxSizeGB, true)
	cacheTTLHours := configutil.ResolveInt(flags, "cache-ttl", EnvCacheTTL, defaultCacheTTLHours, true)
	cacheCleanupIntervalMin := configutil.ResolveInt(flags, "cache-cleanup-interval", EnvCacheCleanupInterval, defaultCacheCleanupIntervalMin, true)

	// Resolve TLS configurations
	tlsEnabled := configutil.ResolveBool(flags, "tls", EnvTLSEnabled, false)
	tlsCertFile := configutil.ResolveString(flags, "tls-cert", EnvTLSCertFile, "", true)
	tlsKeyFile := configutil.ResolveString(flags, "tls-key", EnvTLSKeyFile, "", true)

	// Resolve security configurations
	apiKey := configutil.ResolveString(flags, "api-key", EnvAPIKey, "", true)
	// Use the dedicated bool flag/ENV for explicit toggle; previously this
	// erroneously reused the "api-key" String flag name which never produced
	// a usable bool value. Setting APIKey only auto-enables auth when the
	// user did NOT explicitly pass --enable-api-auth (CLI/ENV); an explicit
	// `--enable-api-auth=false` must win even with --api-key set.
	enableAPIAuth := configutil.ResolveBool(flags, "enable-api-auth", EnvEnableAPIAuth, false)
	enableAPIAuthExplicit := flagOrEnvValueSet(flags, "enable-api-auth", EnvEnableAPIAuth)
	if apiKey != "" && !enableAPIAuthExplicit {
		enableAPIAuth = true
	}
	apiRateLimitPerMinute := configutil.ResolveInt(flags, "api-rate-limit", EnvAPIRateLimitPerMinute, DefaultAPIRateLimitPerMinute, true)
	upstreamKeepAlive := configutil.ResolveBool(flags, "upstream-keep-alive", EnvUpstreamKeepAlive, true)
	trustedProxiesRaw := configutil.ResolveString(flags, "trusted-proxies", EnvTrustedProxies, "", true)
	trustedProxies := splitCommaList(trustedProxiesRaw)
	passthrough := splitCommaList(
		configutil.ResolveString(flags, "passthrough", EnvPassthrough, "", true))
	passthroughFollowRedirects := configutil.ResolveBool(flags, "passthrough-follow-redirects", EnvPassthroughFollowRedirects, true)
	officialHTTPSMarkers := configutil.ResolveBool(flags, "official-https-markers", EnvOfficialHTTPSMarkers, true)

	// Resolve storage backend configuration
	storageBackend := configutil.ResolveString(flags, "storage-backend", EnvStorageBackend, DefaultStorageBackend, true)
	s3Endpoint := configutil.ResolveString(flags, "s3-endpoint", EnvS3Endpoint, "", true)
	s3Region := configutil.ResolveString(flags, "s3-region", EnvS3Region, "", true)
	s3Bucket := configutil.ResolveString(flags, "s3-bucket", EnvS3Bucket, "", true)
	s3Prefix := configutil.ResolveString(flags, "s3-prefix", EnvS3Prefix, DefaultS3Prefix, true)
	s3AccessKey := configutil.ResolveString(flags, "s3-access-key", EnvS3AccessKey, "", true)
	s3SecretKey := configutil.ResolveString(flags, "s3-secret-key", EnvS3SecretKey, "", true)
	s3SessionToken := configutil.ResolveString(flags, "s3-session-token", EnvS3SessionToken, "", true)
	s3UseSSL := configutil.ResolveBool(flags, "s3-use-ssl", EnvS3UseSSL, true)
	s3UsePathStyle := configutil.ResolveBool(flags, "s3-use-path-style", EnvS3UsePathStyle, false)
	s3InlineMaxMB := configutil.ResolveInt64(flags, "s3-inline-max-mb", EnvS3InlineMaxMB, DefaultS3InlineMaxMB, true)
	s3TempDir := configutil.ResolveString(flags, "s3-temp-dir", EnvS3TempDir, "", true)

	config := &Config{
		Statistics: StatisticsConfig{
			Rankings: RankingsConfig{
				Packages:     configutil.ResolveBool(flags, "ranking-packages", EnvRankingPackages, false),
				Clients:      configutil.ResolveBool(flags, "ranking-clients", EnvRankingClients, false),
				ClientSource: configutil.ResolveString(flags, "ranking-client-source", EnvRankingClientSource, "", true),
			},
			Mode: configutil.ResolveString(flags, "statistics-mode", EnvStatisticsMode, "auto", true),
			Dir:  configutil.ResolveString(flags, "statistics-dir", EnvStatisticsDir, "", true),
		},
		Debug:             debug,
		CacheDir:          cacheDir,
		UpstreamKeepAlive: upstreamKeepAlive,
		Mirrors: MirrorConfig{
			Ubuntu:         ubuntu,
			UbuntuPorts:    ubuntuPorts,
			Debian:         debian,
			DebianSecurity: debianSecurity,
			CentOS:         centos,
			Alpine:         alpine,
			// The option is positive and the field its negation; see MirrorConfig.
			DisableElection: !mirrorElection,
		},
		Cache: CacheConfig{
			MaxSize:         cacheMaxSizeGB * 1024 * 1024 * 1024,
			TTL:             time.Duration(cacheTTLHours) * time.Hour,
			CleanupInterval: time.Duration(cacheCleanupIntervalMin) * time.Minute,
		},
		TLS: TLSConfig{
			Enabled:  tlsEnabled,
			CertFile: tlsCertFile,
			KeyFile:  tlsKeyFile,
		},
		Security: SecurityConfig{
			APIKey:                apiKey,
			EnableAPIAuth:         enableAPIAuth,
			APIRateLimitPerMinute: apiRateLimitPerMinute,
			TrustedProxies:        trustedProxies,
		},
		Storage: StorageConfig{
			Backend: storageBackend,
			S3: S3Config{
				Endpoint:     s3Endpoint,
				Region:       s3Region,
				Bucket:       s3Bucket,
				Prefix:       s3Prefix,
				AccessKey:    s3AccessKey,
				SecretKey:    s3SecretKey,
				SessionToken: s3SessionToken,
				UseSSL:       s3UseSSL,
				UsePathStyle: s3UsePathStyle,
				InlineMaxMB:  s3InlineMaxMB,
				TempDir:      s3TempDir,
			},
		},
		DistributionsConfigPath:    distributionsConfig,
		Passthrough:                passthrough,
		PassthroughFollowRedirects: passthroughFollowRedirects,
		OfficialHTTPSMarkers:       officialHTTPSMarkers,
	}

	// Set mode if specified
	config.Modes = modes

	// Set listen address if host or port specified
	if host != "" || port != "" {
		if host == "" {
			host = defaultHost
		}
		if port == "" {
			port = defaultPort
		}
		config.Listen = mirrors.BuildListenAddress(host, port)
	}

	return config, ex
}
