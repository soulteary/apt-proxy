// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	_ "embed"
	"net/http"
	"strings"
	"time"
)

//go:embed templates/traffic.html
var trafficHTML string

//go:embed templates/traffic.js
var trafficJS string

// ServeTrafficPage serves a public shell. The browser requests report data from the
// management API using that endpoint's authentication and rate limit.
func ServeTrafficPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; img-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	http.ServeContent(w, r, "traffic.html", time.Time{}, strings.NewReader(trafficHTML))
}

// ServeTrafficScript serves the embedded report client from the same origin.
func ServeTrafficScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	http.ServeContent(w, r, "traffic.js", time.Time{}, strings.NewReader(trafficJS))
}

//go:embed templates/rankings.html
var rankingsHTML string

//go:embed templates/rankings.js
var rankingsJS string

func ServeRankingsPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	http.ServeContent(w, r, "rankings.html", time.Time{}, strings.NewReader(rankingsHTML))
}

func ServeRankingsScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	http.ServeContent(w, r, "rankings.js", time.Time{}, strings.NewReader(rankingsJS))
}
