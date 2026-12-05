//go:build darwin || linux

package storage

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/soulteary/apt-proxy/internal/resource"
	httpcache "github.com/soulteary/httpcache-kit/v4"
)

func TestDirectStageRollbackBlocksCompetingDownloadUntilReaderCloses(t *testing.T) {
	const block = 64 << 10
	dir := t.TempDir()
	manager, err := resource.New(resource.Config{
		MaxObjectBytes: block, TotalTempBytes: block + block/2, MaxActiveDownloads: 2,
		DiskDirs: []string{dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	disk, err := httpcache.NewDiskCacheWithConfig(dir, &httpcache.CacheConfig{
		Integrity: httpcache.IntegritySHA256, DirectStage: true, StagingBudget: manager,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	cache := &VerifiedCache{ExtendedCache: disk}
	const key = "GET:http://mirror.example/pool/package.deb"
	seed := httpcache.NewResourceBytes(http.StatusOK, []byte("old"), nil)
	defer seed.Close()
	if err := cache.Store(seed, key); err != nil {
		t.Fatal(err)
	}
	// A directory in place of the old header lets the next body rename
	// succeed but forces its header rename to fail.
	headers, err := filepath.Glob(filepath.Join(dir, "header", "v1", "*"))
	if err != nil || len(headers) != 1 {
		t.Fatalf("expected one header file, got %v (%v)", headers, err)
	}
	if err := os.Remove(headers[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(headers[0], 0700); err != nil {
		t.Fatal(err)
	}
	stage, err := cache.NewDirectStage(t.Context(), dir, resource.StageUnknownSpool, manager)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	payload := bytes.Repeat([]byte{'x'}, block)
	if _, err := stage.Write(payload); err != nil {
		t.Fatal(err)
	}
	body, err := stage.Seal()
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	reader, err := body.OpenReader()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	res := httpcache.NewResource(http.StatusOK, body, nil)
	var rename *os.LinkError
	if err := cache.StoreContext(t.Context(), res, key); !errors.As(err, &rename) || rename.New != headers[0] {
		t.Fatalf("expected header rename failure, got %v", err)
	}
	if err := res.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("retained reader returned %d bytes (%v)", len(got), err)
	}
	other, err := manager.NewLease(t.Context(), resource.StageUnknownSpool)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.Reserve(block); !errors.Is(err, resource.ErrAdmission) {
		t.Fatalf("second download admitted while rolled-back body was open: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := other.Reserve(block); err != nil {
		t.Fatalf("second download still refused after last reader closed: %v", err)
	}
}
