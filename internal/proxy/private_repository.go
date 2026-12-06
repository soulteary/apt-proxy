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
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/soulteary/apt-proxy/internal/distro"
	httpcache "github.com/soulteary/httpcache-kit/v4"
)

func privateRepositoryRequest(r *http.Request) bool {
	return len(r.Header.Values("Authorization")) > 0 || len(r.Header.Values("Cookie")) > 0 || r.URL.User != nil
}

// Convert URL credentials before cache lookup and logging. Explicit request
// Authorization retains precedence, matching net/http's transport behavior.
func normalizeRepositoryCredentials(r *http.Request) {
	if r.URL.User == nil {
		return
	}
	if r.Header == nil {
		r.Header = make(http.Header)
	}
	if r.Header.Get("Authorization") == "" {
		password, _ := r.URL.User.Password()
		r.SetBasicAuth(r.URL.User.Username(), password)
	}
	r.URL.User = nil
}
func addNoStore(h http.Header) {
	// Keep the bypass directive in the first field value. Some cache consumers
	// read Header.Get instead of combining repeated Cache-Control fields.
	directives := strings.Join(h.Values("Cache-Control"), ", ")
	if directives == "" {
		directives = "no-store"
	} else {
		directives = "no-store, " + directives
	}
	h.Set("Cache-Control", directives)
}

func hasCacheDirective(cc httpcache.CacheControl, name string) bool {
	for directive := range cc {
		if strings.EqualFold(directive, name) {
			return true
		}
	}
	return false
}

func protectPrivateRepositoryResponse(res *http.Response) {
	if privateRepositoryRequest(res.Request) || len(res.Header.Values("Set-Cookie")) > 0 {
		addNoStore(res.Header)
	}
}

// Authentication and cookies are deliberately outside apt-proxy's shared
// cache, even when the upstream declares a response public. Cache-only requests
// must fail without contacting upstream rather than falling through bypass.
func (ap *PackageStruct) serveMatchedRepository(w http.ResponseWriter, r *http.Request, rule *distro.Rule) {
	normalizeRepositoryCredentials(r)
	if privateRepositoryRequest(r) {
		cc, err := httpcache.ParseCacheControlHeaders(r.Header)
		if err != nil {
			http.Error(w, "invalid Cache-Control", http.StatusBadRequest)
			return
		}
		if hasCacheDirective(cc, "only-if-cached") {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "authenticated or cookie-bearing requests cannot use the shared cache", http.StatusGatewayTimeout)
			return
		}
		addNoStore(r.Header)
	} else if immutableRule(rule) {
		// A routine revalidation hint for content that cannot change would
		// only keep the request out of the cache.
		dropZeroMaxAge(r.Header)
	}
	rw := &responseWriter{
		ResponseWriter:     w,
		rule:               rule,
		omitStagingTrailer: r.ProtoMajor == 1 && strings.HasPrefix(r.UserAgent(), "Debian APT-HTTP/"),
	}
	var downstream http.ResponseWriter = rw
	if ap.beginColdBody != nil && r.Method == http.MethodGet {
		writer := &coldBodyWriter{responseWriter: rw, startBody: ap.beginColdBody, ctx: r.Context()}
		defer writer.endStartup()
		downstream = writer
	}
	if ap.directStageFlush && r.Method == http.MethodGet {
		downstream = directStageResponseWriter{ResponseWriter: downstream, client: w}
	}
	ap.Handler.ServeHTTP(downstream, r.WithContext(context.WithValue(r.Context(), cacheRuleKey{}, rule)))
}

// Carry the client's flush capability through repository header rewriting.
type directStageResponseWriter struct {
	http.ResponseWriter
	client http.ResponseWriter
}

func (w directStageResponseWriter) FlushError() error {
	return http.NewResponseController(w.client).Flush()
}

func (w directStageResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// coldBodyWriter sends the first staged body bytes without waiting for the
// next mirror read and cache staging write to fill the HTTP server's buffer.
type coldBodyWriter struct {
	ctx        context.Context
	startBody  func(context.Context) func()
	finishBody func()
	*responseWriter
	finalHeader bool
	flushBody   bool
}

func (w *coldBodyWriter) WriteHeader(status int) {
	if !w.finalHeader && (status >= http.StatusOK || status == http.StatusSwitchingProtocols) {
		w.finalHeader = true
		// Check the cache's staging decision before responseWriter removes
		// its diagnostic trailer for APT clients using HTTP/1.1.
		w.flushBody = status == http.StatusOK && w.Header().Get(httpcache.CacheHeader) == "MISS" &&
			slices.ContainsFunc(w.Header().Values("Trailer"), func(v string) bool {
				return strings.EqualFold(v, httpcache.CacheStagingHeader)
			})
		if w.flushBody && w.startBody != nil {
			w.finishBody = w.startBody(w.ctx)
		}
	}
	w.responseWriter.WriteHeader(status)
}

func (w *coldBodyWriter) endStartup() {
	if w.finishBody != nil {
		w.finishBody()
		w.finishBody = nil
	}
}

func (w *coldBodyWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		w.flushBody = false
		w.endStartup()
		return n, err
	}
	if n == 0 || !w.flushBody {
		return n, err
	}
	w.flushBody = false
	defer w.endStartup()
	err = http.NewResponseController(w.ResponseWriter).Flush()
	if errors.Is(err, http.ErrNotSupported) {
		return n, nil
	}
	return n, err
}
