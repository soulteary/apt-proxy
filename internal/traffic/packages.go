// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package traffic

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/soulteary/apt-proxy/internal/rankings"
)

var (
	repoName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	debFile  = regexp.MustCompile(`^([a-z0-9][a-z0-9+.-]+)_(?:[0-9]+:)?[0-9][A-Za-z0-9.+:~-]*_[a-z0-9][a-z0-9-]*\.(?:deb|udeb)$`)
	rpmFile  = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9+._-]*)-[A-Za-z0-9][A-Za-z0-9._+~^]*-[A-Za-z0-9][A-Za-z0-9._+~^]*\.[A-Za-z0-9_]+\.rpm$`)
	apkFile  = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9+._-]*)-[0-9][A-Za-z0-9._+~]*-r[0-9]+\.apk$`)
	archFile = regexp.MustCompile(`^([A-Za-z0-9@_+][A-Za-z0-9@._+-]*)-(?:[0-9]+:)?[A-Za-z0-9][A-Za-z0-9._+~]*-[1-9][0-9]*(?:\.[0-9]+)?-[A-Za-z0-9_]+\.pkg\.tar(?:\.(?:zst|xz|gz|bz2|lz4|lzo|lz|lrz|Z))?$`)
)

// rankedPackage only retains a repository ID and a validated binary package
// name. An unrecognizable binary filename is eligible but unattributed.
func rankedPackage(repo, path string) (key string, candidate bool) {
	if path == "" {
		return "", false
	}
	base, err := url.PathUnescape(path[strings.LastIndexByte(path, '/')+1:])
	if err != nil {
		return "", false
	}
	var format *regexp.Regexp
	switch {
	case strings.HasSuffix(base, ".deb"), strings.HasSuffix(base, ".udeb"):
		format = debFile
	case strings.HasSuffix(base, ".src.rpm"), strings.HasSuffix(base, ".nosrc.rpm"), strings.HasSuffix(base, ".sig"):
		return "", false
	case strings.HasSuffix(base, ".rpm"):
		format = rpmFile
	case strings.HasSuffix(base, ".apk"):
		format = apkFile
	case hasArchSuffix(base):
		format = archFile
	default:
		return "", false
	}
	if len(base) > 255 || len(repo) >= rankings.MaxPackageKey || !repoName.MatchString(repo) {
		return "", true
	}
	for segment := range strings.SplitSeq(path, "/") {
		s, err := url.PathUnescape(segment)
		if err != nil || s == "." || s == ".." || strings.ContainsAny(s, "/\\%") ||
			strings.IndexFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f }) >= 0 {
			return "", true
		}
	}
	match := format.FindStringSubmatch(base)
	if match == nil || len(repo)+1+len(match[1]) > rankings.MaxPackageKey {
		return "", true
	}
	return repo + "/" + match[1], true
}

func hasArchSuffix(filename string) bool {
	pos := strings.LastIndex(filename, ".pkg.tar")
	if pos < 0 {
		return false
	}
	switch filename[pos+len(".pkg.tar"):] {
	case "", ".zst", ".xz", ".gz", ".bz2", ".lz4", ".lzo", ".lz", ".lrz", ".Z":
		return true
	default:
		return false
	}
}
