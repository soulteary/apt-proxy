// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestTrafficAssets(t *testing.T) {
	for _, tc := range []struct {
		path, mime string
		serve      http.HandlerFunc
	}{
		{"/traffic", "text/html", ServeTrafficPage},
		{"/static/traffic.js", "text/javascript", ServeTrafficScript},
	} {
		t.Run(tc.path, func(t *testing.T) {
			get := httptest.NewRecorder()
			tc.serve(get, httptest.NewRequest("GET", tc.path, nil))
			head := httptest.NewRecorder()
			tc.serve(head, httptest.NewRequest("HEAD", tc.path, nil))
			if get.Code != 200 || head.Code != 200 || get.Body.Len() == 0 || head.Body.Len() != 0 ||
				!strings.HasPrefix(get.Header().Get("Content-Type"), tc.mime) ||
				head.Header().Get("Content-Length") != strconv.Itoa(get.Body.Len()) {
				t.Fatalf("GET: %d %v; HEAD: %d %v", get.Code, get.Header(), head.Code, head.Header())
			}
			if tc.path == "/traffic" && !strings.Contains(get.Header().Get("Content-Security-Policy"), "connect-src 'self'") {
				t.Fatal("report page must restrict API requests to the same origin")
			}
		})
	}
}
