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
	"strings"
)

// GuardRequestPath answers 404 for repository requests whose path could be
// read differently by this proxy and by an upstream server: empty segments,
// dot segments and escaped slashes. Package managers do not send such paths,
// and net/http's server passes them to handlers unchanged.
//
// apt-cacher-ng's HTTPS/// marker contains empty segments by design and is
// exempt. The marker handler checks the passthrough allowlist or validates
// the named official archive and its escaped path before routing.
func GuardRequestPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ambiguousRequestPath(r) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func ambiguousRequestPath(r *http.Request) bool {
	if r.URL == nil {
		return true
	}
	if _, _, marker := parseTLSRewriteMarker(r); marker {
		return false
	}
	escaped := strings.ToLower(r.URL.EscapedPath())
	if strings.Contains(escaped, "//") || strings.Contains(escaped, "%2f") {
		return true
	}
	for _, segment := range strings.Split(r.URL.Path, "/") {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}
