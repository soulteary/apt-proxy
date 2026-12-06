package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCacheIntegrityYAMLAndExplicitOptOut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "integrity.yaml")
	if err := os.WriteFile(path, []byte("cache:\n  integrity: none\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Cache.Integrity != "none" {
		t.Fatalf("integrity opt-out lost: %+v", c.Cache)
	}
	for _, ex := range []*cliExplicit{nil, {}} {
		merged := MergeConfigsWithExplicit(&Config{Cache: CacheConfig{Integrity: "sha256"}}, c, ex)
		if merged.Cache.Integrity != "none" {
			t.Fatal("merge silently re-enabled integrity")
		}
	}
	for _, valid := range []string{"", "sha256", "none"} {
		if err := ValidateCacheIntegrity(valid); err != nil {
			t.Fatal(err)
		}
	}
	if ValidateCacheIntegrity("sha257") == nil {
		t.Fatal("unknown checksum policy accepted")
	}
}

func TestDiskCacheOptionsMerge(t *testing.T) {
	for _, tc := range []struct {
		name, yaml                                       string
		wantVerified, wantVary, wantDirect, wantDeferred bool
	}{
		{"absent", "cache: {}\n", true, true, true, true},
		{"disabled", "cache: {verified_snapshots: false, vary_metadata_lookup: false, direct_stage: false, defer_unknown_sha256: false}\n", false, false, false, false},
		{"independent", "cache: {verified_snapshots: false, vary_metadata_lookup: true, direct_stage: true, defer_unknown_sha256: false}\n", false, true, true, false},
		{"deferred", "cache: {direct_stage: true, defer_unknown_sha256: true}\n", true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "proxy.yaml")
			if err := os.WriteFile(p, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			file, err := LoadConfigFile(p)
			if err != nil {
				t.Fatal(err)
			}
			on := true
			for _, mask := range []*cliExplicit{nil, {}} {
				merged := MergeConfigsWithExplicit(&Config{Cache: CacheConfig{VerifiedSnapshots: &on, VaryMetadataLookup: &on, DirectStage: &on, DeferUnknownSHA256: &on}}, file, mask)
				if merged.Cache.VerifiedSnapshots == nil || *merged.Cache.VerifiedSnapshots != tc.wantVerified || merged.Cache.VaryMetadataLookup == nil || *merged.Cache.VaryMetadataLookup != tc.wantVary ||
					merged.Cache.DirectStage == nil || *merged.Cache.DirectStage != tc.wantDirect || merged.Cache.DeferUnknownSHA256 == nil || *merged.Cache.DeferUnknownSHA256 != tc.wantDeferred {
					t.Fatalf("disk cache options lost in merge: %+v", merged.Cache)
				}
			}
		})
	}
}

func TestDeferFixedStageCloseYAML(t *testing.T) {
	for _, tc := range []struct {
		name, yaml          string
		configured, enabled bool
	}{
		{"omitted", "cache: {}", false, false},
		{"enabled", "cache: {defer_fixed_stage_close: true}", true, true},
		{"disabled", "cache: {defer_fixed_stage_close: false}", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "apt-proxy.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			file, err := LoadConfigFile(path)
			if err != nil {
				t.Fatal(err)
			}
			got := file.Cache.DeferFixedStageClose
			if (got != nil) != tc.configured || (got != nil && *got != tc.enabled) {
				t.Fatalf("loaded option = %v", got)
			}
			on := true
			base := &Config{Cache: CacheConfig{DeferFixedStageClose: &on}}
			merged := MergeConfigsWithExplicit(base, file, nil)
			if option := merged.Cache.DeferFixedStageClose; option == nil || *option != (!tc.configured || tc.enabled) {
				t.Fatalf("merged option = %v", option)
			}
		})
	}
}
