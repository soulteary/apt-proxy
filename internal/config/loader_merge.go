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

// Package config configuration merging logic between file/CLI/ENV sources.
package config

import "slices"

// MergeConfigsWithExplicit is like MergeConfigs but uses the explicit mask to
// decide whether a zero/empty value in `override` should overwrite `base`.
// Pass nil to fall back to MergeConfigs' permissive zero-value handling.
func MergeConfigsWithExplicit(base, override *Config, ex *cliExplicit) *Config {
	if ex == nil {
		return MergeConfigs(base, override)
	}
	if base == nil {
		return override
	}
	if override == nil {
		return base
	}

	result := *base
	if override.Metalink != nil {
		result.Metalink = override.Metalink
	}
	if override.SharedCache != nil {
		result.SharedCache = override.SharedCache
	}
	mergeResourceConfig(&result.Resources, override.Resources)
	mergeCacheReadSettings(&result.Cache, override.Cache)
	if override.MirrorHealth != nil {
		result.MirrorHealth = override.MirrorHealth
	}
	if override.UpstreamAccess != nil {
		result.UpstreamAccess = override.UpstreamAccess
	}

	if ex.Debug {
		result.Debug = override.Debug
	}
	if ex.RankingPackages {
		result.Statistics.Rankings.Packages = override.Statistics.Rankings.Packages
	}
	if ex.RankingClients {
		result.Statistics.Rankings.Clients = override.Statistics.Rankings.Clients
	}
	if ex.RankingClientSource {
		result.Statistics.Rankings.ClientSource = override.Statistics.Rankings.ClientSource
	}
	if ex.StatisticsMode {
		result.Statistics.Mode = override.Statistics.Mode
	}
	if ex.StatisticsDir {
		result.Statistics.Dir = override.Statistics.Dir
	}
	if ex.CacheDir && override.CacheDir != "" {
		result.CacheDir = override.CacheDir
	}
	if ex.Mode {
		// Mode and Modes are two forms of one setting. Both are replaced, so
		// that the form the override does not use cannot keep its value from
		// base and decide the mode.
		result.Mode = override.Mode
		result.Modes = slices.Clone(override.Modes)
	}
	if ex.Listen && override.Listen != "" {
		result.Listen = override.Listen
	}

	if ex.UbuntuMirror {
		result.Mirrors.Ubuntu = override.Mirrors.Ubuntu
	}
	if ex.UbuntuPortsMirror {
		result.Mirrors.UbuntuPorts = override.Mirrors.UbuntuPorts
	}
	if ex.DebianMirror {
		result.Mirrors.Debian = override.Mirrors.Debian
	}
	if ex.DebianSecurityMirror {
		result.Mirrors.DebianSecurity = override.Mirrors.DebianSecurity
	}
	if ex.CentOSMirror {
		result.Mirrors.CentOS = override.Mirrors.CentOS
	}
	if ex.AlpineMirror {
		result.Mirrors.Alpine = override.Mirrors.Alpine
	}
	if ex.MirrorElection {
		result.Mirrors.DisableElection = override.Mirrors.DisableElection
	}

	if ex.CacheMaxSize {
		result.Cache.MaxSize = override.Cache.MaxSize
	}
	if ex.CacheTTL {
		result.Cache.TTL = override.Cache.TTL
	}
	if ex.CacheCleanupInterval {
		result.Cache.CleanupInterval = override.Cache.CleanupInterval
	}

	if ex.TLSEnabled {
		result.TLS.Enabled = override.TLS.Enabled
	}
	if ex.TLSCertFile && override.TLS.CertFile != "" {
		result.TLS.CertFile = override.TLS.CertFile
	}
	if ex.TLSKeyFile && override.TLS.KeyFile != "" {
		result.TLS.KeyFile = override.TLS.KeyFile
	}

	if ex.APIKey && override.Security.APIKey != "" {
		result.Security.APIKey = override.Security.APIKey
	}
	if ex.EnableAPIAuth || (ex.APIKey && override.Security.APIKey != "") {
		// Setting an API key implies enabling auth (preserves legacy behaviour).
		// An explicitly empty key is not a key: only the explicit toggle may
		// turn off authentication that the config file enabled.
		result.Security.EnableAPIAuth = override.Security.EnableAPIAuth
	}
	if ex.APIRateLimitPerMinute {
		result.Security.APIRateLimitPerMinute = override.Security.APIRateLimitPerMinute
	}
	if ex.TrustedProxies {
		result.Security.TrustedProxies = append([]string(nil), override.Security.TrustedProxies...)
	}
	if ex.UpstreamKeepAlive {
		result.UpstreamKeepAlive = override.UpstreamKeepAlive
	}
	if ex.Passthrough {
		result.Passthrough = append([]string(nil), override.Passthrough...)
	}
	if ex.PassthroughRedirects {
		result.PassthroughFollowRedirects = override.PassthroughFollowRedirects
	}
	if ex.OfficialHTTPSMarkers {
		result.OfficialHTTPSMarkers = override.OfficialHTTPSMarkers
	}
	if ex.DistributionsConfig && override.DistributionsConfigPath != "" {
		result.DistributionsConfigPath = override.DistributionsConfigPath
	}

	if ex.StorageBackend && override.Storage.Backend != "" {
		result.Storage.Backend = override.Storage.Backend
	}
	if ex.S3Endpoint && override.Storage.S3.Endpoint != "" {
		result.Storage.S3.Endpoint = override.Storage.S3.Endpoint
	}
	if ex.S3Region && override.Storage.S3.Region != "" {
		result.Storage.S3.Region = override.Storage.S3.Region
	}
	if ex.S3Bucket && override.Storage.S3.Bucket != "" {
		result.Storage.S3.Bucket = override.Storage.S3.Bucket
	}
	if ex.S3Prefix && override.Storage.S3.Prefix != "" {
		result.Storage.S3.Prefix = override.Storage.S3.Prefix
	}
	if ex.S3AccessKey && override.Storage.S3.AccessKey != "" {
		result.Storage.S3.AccessKey = override.Storage.S3.AccessKey
	}
	if ex.S3SecretKey && override.Storage.S3.SecretKey != "" {
		result.Storage.S3.SecretKey = override.Storage.S3.SecretKey
	}
	if ex.S3SessionToken && override.Storage.S3.SessionToken != "" {
		result.Storage.S3.SessionToken = override.Storage.S3.SessionToken
	}
	if ex.S3UseSSL {
		result.Storage.S3.UseSSL = override.Storage.S3.UseSSL
	}
	if ex.S3UsePathStyle {
		result.Storage.S3.UsePathStyle = override.Storage.S3.UsePathStyle
	}
	if ex.S3InlineMaxMB {
		result.Storage.S3.InlineMaxMB = override.Storage.S3.InlineMaxMB
	}
	if ex.S3TempDir && override.Storage.S3.TempDir != "" {
		result.Storage.S3.TempDir = override.Storage.S3.TempDir
	}

	return &result
}

// MergeConfigs merges two configurations, with values from 'override' taking precedence.
// Zero values in 'override' do not override values in 'base'.
//
// Deprecated: prefer MergeConfigsWithExplicit, which can distinguish "user
// wrote false/0" from "field defaulted". UpstreamKeepAlive in particular is
// a bool whose zero value (false) cannot be safely overridden here without
// the explicit-set mask.
func MergeConfigs(base, override *Config) *Config {
	if base == nil {
		return override
	}
	if override == nil {
		return base
	}

	result := *base
	if override.Metalink != nil {
		result.Metalink = override.Metalink
	}
	if override.SharedCache != nil {
		result.SharedCache = override.SharedCache
	}
	mergeResourceConfig(&result.Resources, override.Resources)
	mergeCacheReadSettings(&result.Cache, override.Cache)
	if override.MirrorHealth != nil {
		result.MirrorHealth = override.MirrorHealth
	}
	if override.UpstreamAccess != nil {
		result.UpstreamAccess = override.UpstreamAccess
	}

	// Override non-zero values
	if override.Statistics.Rankings.Packages {
		result.Statistics.Rankings.Packages = true
	}
	if override.Statistics.Rankings.Clients {
		result.Statistics.Rankings.Clients = true
	}
	if override.Statistics.Rankings.ClientSource != "" {
		result.Statistics.Rankings.ClientSource = override.Statistics.Rankings.ClientSource
	}
	if override.Statistics.Mode != "" {
		result.Statistics.Mode = override.Statistics.Mode
	}
	if override.Statistics.Dir != "" {
		result.Statistics.Dir = override.Statistics.Dir
	}
	if override.Debug {
		result.Debug = override.Debug
	}
	if override.CacheDir != "" {
		result.CacheDir = override.CacheDir
	}
	if override.Mode != 0 || len(override.Modes) > 0 {
		// Both forms are replaced, as in MergeConfigsWithExplicit.
		result.Mode = override.Mode
		result.Modes = slices.Clone(override.Modes)
	}
	if override.Listen != "" {
		result.Listen = override.Listen
	}

	// Merge MirrorConfig
	if override.Mirrors.Ubuntu != "" {
		result.Mirrors.Ubuntu = override.Mirrors.Ubuntu
	}
	if override.Mirrors.UbuntuPorts != "" {
		result.Mirrors.UbuntuPorts = override.Mirrors.UbuntuPorts
	}
	if override.Mirrors.Debian != "" {
		result.Mirrors.Debian = override.Mirrors.Debian
	}
	if override.Mirrors.DebianSecurity != "" {
		result.Mirrors.DebianSecurity = override.Mirrors.DebianSecurity
	}
	if override.Mirrors.CentOS != "" {
		result.Mirrors.CentOS = override.Mirrors.CentOS
	}
	if override.Mirrors.Alpine != "" {
		result.Mirrors.Alpine = override.Mirrors.Alpine
	}
	if override.Mirrors.DisableElection {
		result.Mirrors.DisableElection = override.Mirrors.DisableElection
	}

	// Merge CacheConfig
	if override.Cache.MaxSize > 0 {
		result.Cache.MaxSize = override.Cache.MaxSize
	}
	if override.Cache.TTL > 0 {
		result.Cache.TTL = override.Cache.TTL
	}
	if override.Cache.CleanupInterval > 0 {
		result.Cache.CleanupInterval = override.Cache.CleanupInterval
	}

	// Preserve zero fields from the base; retain nonzero values for validation.
	if override.Download.MaxSpoolMB != 0 {
		result.Download.MaxSpoolMB = override.Download.MaxSpoolMB
	}
	if override.Download.TotalSpoolMB != 0 {
		result.Download.TotalSpoolMB = override.Download.TotalSpoolMB
	}
	if override.Download.TimeoutSeconds != 0 {
		result.Download.TimeoutSeconds = override.Download.TimeoutSeconds
	}

	// Merge TLSConfig
	if override.TLS.Enabled {
		result.TLS.Enabled = override.TLS.Enabled
	}
	if override.TLS.CertFile != "" {
		result.TLS.CertFile = override.TLS.CertFile
	}
	if override.TLS.KeyFile != "" {
		result.TLS.KeyFile = override.TLS.KeyFile
	}

	if override.Security.DownloadAllowCIDRs != nil {
		result.Security.DownloadAllowCIDRs = slices.Clone(override.Security.DownloadAllowCIDRs)
	}
	if override.Security.DownloadDenyCIDRs != nil {
		result.Security.DownloadDenyCIDRs = slices.Clone(override.Security.DownloadDenyCIDRs)
	}
	// Merge SecurityConfig
	if override.Security.APIKey != "" {
		result.Security.APIKey = override.Security.APIKey
	}
	if override.Security.EnableAPIAuth {
		result.Security.EnableAPIAuth = override.Security.EnableAPIAuth
	}
	if override.Security.APIRateLimitPerMinute > 0 {
		result.Security.APIRateLimitPerMinute = override.Security.APIRateLimitPerMinute
	}
	if len(override.Security.TrustedProxies) > 0 {
		result.Security.TrustedProxies = append([]string(nil), override.Security.TrustedProxies...)
	}
	if len(override.Passthrough) > 0 {
		result.Passthrough = append([]string(nil), override.Passthrough...)
	}
	if override.DistributionsConfigPath != "" {
		result.DistributionsConfigPath = override.DistributionsConfigPath
	}
	// As with UpstreamKeepAlive below, only a true value can be taken from
	// override here.
	if override.PassthroughFollowRedirects {
		result.PassthroughFollowRedirects = true
	}
	if override.OfficialHTTPSMarkers {
		result.OfficialHTTPSMarkers = true
	}
	// UpstreamKeepAlive: override only when override is true (its non-zero
	// value). The legacy non-explicit merge cannot tell "user wrote false"
	// from "default false", so the safe behaviour is to never silently drop
	// a true value from base.
	if override.UpstreamKeepAlive {
		result.UpstreamKeepAlive = override.UpstreamKeepAlive
	}

	// Storage backend: override only when non-empty/non-zero values are
	// supplied. Same rationale as UpstreamKeepAlive applies to UseSSL et al.
	if override.Storage.Backend != "" {
		result.Storage.Backend = override.Storage.Backend
	}
	if override.Storage.S3.Endpoint != "" {
		result.Storage.S3.Endpoint = override.Storage.S3.Endpoint
	}
	if override.Storage.S3.Region != "" {
		result.Storage.S3.Region = override.Storage.S3.Region
	}
	if override.Storage.S3.Bucket != "" {
		result.Storage.S3.Bucket = override.Storage.S3.Bucket
	}
	if override.Storage.S3.Prefix != "" {
		result.Storage.S3.Prefix = override.Storage.S3.Prefix
	}
	if override.Storage.S3.AccessKey != "" {
		result.Storage.S3.AccessKey = override.Storage.S3.AccessKey
	}
	if override.Storage.S3.SecretKey != "" {
		result.Storage.S3.SecretKey = override.Storage.S3.SecretKey
	}
	if override.Storage.S3.SessionToken != "" {
		result.Storage.S3.SessionToken = override.Storage.S3.SessionToken
	}
	if override.Storage.S3.UseSSL {
		result.Storage.S3.UseSSL = override.Storage.S3.UseSSL
	}
	if override.Storage.S3.UsePathStyle {
		result.Storage.S3.UsePathStyle = override.Storage.S3.UsePathStyle
	}
	if override.Storage.S3.InlineMaxMB > 0 {
		result.Storage.S3.InlineMaxMB = override.Storage.S3.InlineMaxMB
	}
	if override.Storage.S3.TempDir != "" {
		result.Storage.S3.TempDir = override.Storage.S3.TempDir
	}

	return &result
}

func mergeCacheReadSettings(dst *CacheConfig, src CacheConfig) {
	if src.Integrity != "" {
		dst.Integrity = src.Integrity
	}
	if src.VerifiedSnapshots != nil {
		dst.VerifiedSnapshots = src.VerifiedSnapshots
	}
	if src.VaryMetadataLookup != nil {
		dst.VaryMetadataLookup = src.VaryMetadataLookup
	}
	if src.DirectStage != nil {
		dst.DirectStage = src.DirectStage
	}
	if src.DeferUnknownSHA256 != nil {
		dst.DeferUnknownSHA256 = src.DeferUnknownSHA256
	}
	if src.DeferFixedStageClose != nil {
		dst.DeferFixedStageClose = src.DeferFixedStageClose
	}
}
