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

package proxy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	logger "github.com/soulteary/logger-kit/v3"

	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/state"
)

// newTestPackageStruct constructs a fully-wired *PackageStruct backed by
// a freshly-built AppState/Registry, so individual tests don't have to
// repeat the boilerplate.
func newTestPackageStruct(t *testing.T, cacheDir string, mode int) *PackageStruct {
	t.Helper()
	st := newTestState()
	st.SetProxyMode(mode)
	reg := newTestRegistry()
	ps, err := NewPackageStruct(Options{
		State:    st,
		Registry: reg,
		CacheDir: cacheDir,
		Logger:   logger.Default(),
		Mode:     mode,
	})
	if err != nil {
		t.Fatalf("NewPackageStruct: %v", err)
	}
	return ps
}

func TestNewPackageStruct(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "apt-proxy-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	ps := newTestPackageStruct(t, tmpDir, distro.TypeAllDistros)

	if ps == nil {
		t.Fatal("NewPackageStruct() returned nil")
	}
	if ps.Handler == nil {
		t.Error("PackageStruct.Handler is nil")
	}
	if ps.CacheDir != tmpDir {
		t.Errorf("PackageStruct.CacheDir = %q, want %q", ps.CacheDir, tmpDir)
	}
}

func TestNewPackageStructRequiresStateAndRegistry(t *testing.T) {
	if _, err := NewPackageStruct(Options{}); err == nil {
		t.Error("NewPackageStruct({}) should error when State and Registry are nil")
	}
	if _, err := NewPackageStruct(Options{State: state.NewAppState()}); err == nil {
		t.Error("NewPackageStruct without Registry should error")
	}
}

func TestPackageStructServeHTTP(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "apt-proxy-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	ps := newTestPackageStruct(t, tmpDir, distro.TypeAllDistros)

	tests := []struct {
		name       string
		path       string
		wantStatus int
	}{
		{"unknown path returns 404", "/unknown/path", http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", tt.path, nil)
			rr := httptest.NewRecorder()
			ps.ServeHTTP(rr, req)

			if rr.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rr.Code, tt.wantStatus)
			}
		})
	}
}

func TestHandleHomePage(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "apt-proxy-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	req := httptest.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()

	HandleHomePage(rr, req, tmpDir, "")

	if rr.Code != http.StatusOK {
		t.Errorf("HandleHomePage status = %d, want %d", rr.Code, http.StatusOK)
	}

	body := rr.Body.String()
	if len(body) == 0 {
		t.Error("HandleHomePage returned empty body")
	}
}

func TestRenderInternalUrls(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "apt-proxy-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	tests := []struct {
		url        string
		wantStatus int
	}{
		{"/", http.StatusOK},
		{"/_/ping/", http.StatusOK},
		{"/unknown", http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			_, status := RenderInternalUrls(tt.url, tmpDir, "")
			if status != tt.wantStatus {
				t.Errorf("RenderInternalUrls(%q) status = %d, want %d", tt.url, status, tt.wantStatus)
			}
		})
	}
}

func TestGetInternalResType(t *testing.T) {
	tests := []struct {
		url      string
		wantType int
	}{
		{"/", TypeHome},
		{"/_/ping/", TypePing},
		{"/unknown", TypeNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			resType := GetInternalResType(tt.url)
			if resType != tt.wantType {
				t.Errorf("GetInternalResType(%q) = %d, want %d", tt.url, resType, tt.wantType)
			}
		})
	}
}

func TestIsInternalUrls(t *testing.T) {
	tests := []struct {
		url      string
		wantBool bool
	}{
		{"/", true},
		{"/_/ping/", true},
		{"/ubuntu/dists/jammy/Release", false},
		{"/debian/pool/main/a/apt/apt.deb", false},
		{"/centos/7/os/x86_64/", false},
		{"/alpine/v3.18/main/", false},
	}

	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			result := IsInternalUrls(tt.url)
			if result != tt.wantBool {
				t.Errorf("IsInternalUrls(%q) = %v, want %v", tt.url, result, tt.wantBool)
			}
		})
	}
}

func TestGetBaseTemplate(t *testing.T) {
	tpl := GetBaseTemplate("100MB", "50", "10GB", "32MB", "10")

	if len(tpl) == 0 {
		t.Error("GetBaseTemplate returned empty string")
	}

	// Verify placeholders are replaced
	if contains(tpl, "$APT_PROXY_CACHE_SIZE") {
		t.Error("Template still contains $APT_PROXY_CACHE_SIZE placeholder")
	}
	if contains(tpl, "$APT_PROXY_FILE_NUMBER") {
		t.Error("Template still contains $APT_PROXY_FILE_NUMBER placeholder")
	}
}

func contains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestRefreshMirrors(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "apt-proxy-test-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	ps := newTestPackageStruct(t, tmpDir, distro.TypeAllDistros)

	// Should not panic
	ps.RefreshMirrors()
}
