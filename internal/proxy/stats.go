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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/soulteary/apt-proxy/internal/system"
	"golang.org/x/sync/singleflight"
)

const (
	InternalPageHome string = "/"
	InternalPagePing string = "/_/ping/"
)

const (
	TypeNotFound int = 0
	TypeHome     int = 1
	TypePing     int = 2
)

func IsInternalUrls(url string) bool {
	u := strings.ToLower(url)
	return !strings.Contains(u, "/ubuntu") && !strings.Contains(u, "/debian") && !strings.Contains(u, "/centos") && !strings.Contains(u, "/alpine")
}

func GetInternalResType(url string) int {
	if url == InternalPageHome {
		return TypeHome
	}

	if url == InternalPagePing {
		return TypePing
	}

	return TypeNotFound
}

const LabelNoValidValue = "N/A"

// homeStatsTTL is the freshness window for the cached home-page stats.
// The home page can be hit by liveness probes / dashboards on tight loops;
// re-walking the cache directory and statting filesystems on every request
// is expensive on a large cache, so we serve a short-lived snapshot.
const homeStatsTTL = 5 * time.Second

type homeStatsSnapshot struct {
	cacheDir         string
	statisticsDir    string
	cacheSizeLabel   string
	filesNumberLabel string
	diskAvailable    string
	memoryUsage      string
	goroutine        string
	expiresAt        time.Time
}

var (
	homeStatsCache atomic.Pointer[homeStatsSnapshot]
	homeStatsGroup singleflight.Group
)

func computeHomeStats(cacheDir, statisticsDir string) *homeStatsSnapshot {
	cacheSizeLabel := LabelNoValidValue
	if cacheSize, err := system.DirSizeExcept(cacheDir, statisticsDir); err == nil {
		cacheSizeLabel = system.ByteCountDecimal(cacheSize)
	}

	filesNumberLabel := LabelNoValidValue
	cacheMetaDir := filepath.Join(cacheDir, "header", "v1")
	if _, err := os.Stat(cacheMetaDir); !os.IsNotExist(err) {
		if files, err := os.ReadDir(cacheMetaDir); err == nil {
			filesNumberLabel = strconv.Itoa(len(files))
		}
	}

	diskAvailableLabel := LabelNoValidValue
	// Probe the volume hosting the cache directory. Fallback to the working
	// directory only when the cache directory cannot be statted (e.g. before
	// it has been created).
	probe := cacheDir
	if probe == "" {
		probe = "."
	}
	if available, err := system.DiskAvailable(probe); err == nil {
		diskAvailableLabel = system.ByteCountDecimal(available)
	}

	memoryUsage, goroutine := system.GetMemoryUsageAndGoroutine()
	memoryUsageLabel := system.ByteCountDecimal(memoryUsage)

	return &homeStatsSnapshot{
		cacheDir:         cacheDir,
		statisticsDir:    statisticsDir,
		cacheSizeLabel:   cacheSizeLabel,
		filesNumberLabel: filesNumberLabel,
		diskAvailable:    diskAvailableLabel,
		memoryUsage:      memoryUsageLabel,
		goroutine:        goroutine,
		expiresAt:        time.Now().Add(homeStatsTTL),
	}
}

// getHomeStats returns a (possibly cached) snapshot. Reads are lock-free; on
// expiry, singleflight collapses concurrent refreshes into a single FS walk.
func getHomeStats(cacheDir, statisticsDir string) *homeStatsSnapshot {
	valid := func(cur *homeStatsSnapshot) bool {
		return cur != nil && cur.cacheDir == cacheDir && cur.statisticsDir == statisticsDir && time.Now().Before(cur.expiresAt)
	}
	if cur := homeStatsCache.Load(); valid(cur) {
		return cur
	}
	v, _, _ := homeStatsGroup.Do(cacheDir+"\x00"+statisticsDir, func() (interface{}, error) {
		// Re-check after acquiring the singleflight slot in case another
		// goroutine just refreshed.
		if cur := homeStatsCache.Load(); valid(cur) {
			return cur, nil
		}
		s := computeHomeStats(cacheDir, statisticsDir)
		homeStatsCache.Store(s)
		return s, nil
	})
	return v.(*homeStatsSnapshot)
}

func RenderInternalUrls(url, cacheDir, statisticsDir string) (string, int) {
	switch GetInternalResType(url) {
	case TypeHome:
		s := getHomeStats(cacheDir, statisticsDir)
		return GetBaseTemplate(s.cacheSizeLabel, s.filesNumberLabel, s.diskAvailable, s.memoryUsage, s.goroutine), 200
	case TypePing:
		return "pong", http.StatusOK
	}
	return "Not Found", http.StatusNotFound
}
