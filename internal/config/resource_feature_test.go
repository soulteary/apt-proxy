package config

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestDiskProbeBatchConfiguration(t *testing.T) {
	omitted := loadResourceYAML(t, "resources: {}\n")
	if omitted.Resources.DiskProbeBatchKiB != nil {
		t.Fatal("omitted batch was set")
	}
	active := loadResourceYAML(t, "resources:\n  disk_probe_batch_kib: 1024\n")
	for _, n := range []int64{0, 1, 4096} {
		override := loadResourceYAML(t, fmt.Sprintf("resources:\n  disk_probe_batch_kib: %d\n", n))
		merged := MergeConfigsWithExplicit(active, override, &cliExplicit{})
		if merged.Resources.DiskProbeBatchKiB == nil || *merged.Resources.DiskProbeBatchKiB != n {
			t.Fatalf("batch override %d lost", n)
		}
	}
	merged := MergeConfigsWithExplicit(active, omitted, &cliExplicit{})
	if merged.Resources.DiskProbeBatchKiB == nil || *merged.Resources.DiskProbeBatchKiB != 1024 {
		t.Fatal("omitted override erased configured batch")
	}
	for _, n := range []int64{-1, 4097, math.MaxInt64} {
		if err := ValidateResourceConfig(ResourceConfig{DiskProbeBatchKiB: &n}); err == nil {
			t.Fatalf("accepted %d KiB", n)
		}
	}
}

func loadResourceYAML(t *testing.T, yaml string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "resources.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestFinalDiskProbePriorityConfiguration(t *testing.T) {
	omitted := loadResourceYAML(t, "resources: {}\n")
	enabled := loadResourceYAML(t, "resources:\n  prioritize_final_disk_probe: true\n")
	disabled := loadResourceYAML(t, "resources:\n  prioritize_final_disk_probe: false\n")
	if omitted.Resources.PrioritizeFinalDiskProbe != nil {
		t.Fatal("omitting the option set a final disk probe priority")
	}
	for _, ex := range []*cliExplicit{nil, {}} {
		for _, tc := range []struct {
			override *Config
			want     bool
		}{{omitted, true}, {disabled, false}} {
			got := MergeConfigsWithExplicit(enabled, tc.override, ex).Resources.PrioritizeFinalDiskProbe
			if got == nil || *got != tc.want {
				t.Fatalf("merged final disk probe priority = %v, want %t", got, tc.want)
			}
		}
	}
}

func TestResourcesYAMLMergeAndValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resources.yaml")
	if err := os.WriteFile(path, []byte("resources:\n  max_object_mb: 512\n  total_temp_mb: 2048\n  max_active_downloads: 8\n  min_free_mb: 64\n"), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := ResourceConfig{MaxObjectMB: 512, TotalTempMB: 2048, MaxActiveDownloads: 8, MinFreeMB: 64}
	if loaded.Resources != want {
		t.Fatalf("YAML resources=%+v", loaded.Resources)
	}
	for _, explicit := range []bool{false, true} {
		var ex *cliExplicit
		if explicit {
			ex = &cliExplicit{}
		}
		merged := MergeConfigsWithExplicit(loaded, &Config{Resources: ResourceConfig{MaxActiveDownloads: 4}}, ex)
		if merged.Resources.MaxActiveDownloads != 4 || merged.Resources.TotalTempMB != 2048 {
			t.Fatalf("resource merge=%+v", merged.Resources)
		}
	}
	for _, invalid := range []ResourceConfig{{MaxObjectMB: -1}, {TotalTempMB: -1}, {MaxActiveDownloads: -1}, {MinFreeMB: -1}, {TotalTempMB: math.MaxInt64}, {MinFreeMB: math.MaxInt64}} {
		if ValidateResourceConfig(invalid) == nil {
			t.Fatalf("invalid resources accepted: %+v", invalid)
		}
	}
}

func TestResourceSinglePutCapOnlyAppliesToS3(t *testing.T) {
	if err := ValidateResourceBackend(ResourceConfig{MaxObjectMB: 5120}, StorageBackendS3); err != nil {
		t.Fatal(err)
	}
	if err := ValidateResourceBackend(ResourceConfig{MaxObjectMB: 5121}, StorageBackendS3); err == nil {
		t.Fatal("S3 multipart-sized object limit accepted")
	}
	if err := ValidateResourceBackend(ResourceConfig{MaxObjectMB: 5121}, StorageBackendDisk); err != nil {
		t.Fatal(err)
	}
}
