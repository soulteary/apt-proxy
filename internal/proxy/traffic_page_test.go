// Copyright 2026 Su Yang
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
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
		{"/rankings", "text/html", ServeRankingsPage},
		{"/static/rankings.js", "text/javascript", ServeRankingsScript},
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
			if tc.mime == "text/html" && !strings.Contains(get.Header().Get("Content-Security-Policy"), "connect-src 'self'") {
				t.Fatal("report page must restrict API requests to the same origin")
			}
		})
	}
}

// Run the embedded script with the platform's JSON parser, then emulate a
// browser without reviver source access. Neither path may display a rounded
// uint64 as an exact count.
func TestRankingsCounterPrecision(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("requires Node.js to exercise the browser script")
	}
	const test = `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const noop = { addEventListener() {} };
const elements = new Map();
function byID(id) {
    if (!elements.has(id)) elements.set(id, { ...noop });
    return elements.get(id);
}
const env = vm.createContext({document:{getElementById:byID}, window:noop});

vm.runInContext(require("node:fs").readFileSync(0, "utf8"), env);
const range = '{"lower":9007199254740992,"upper":9007199254740993}';
const hasSource = vm.runInContext('JSON.parse("1", (k, v, c) => !!c && c.source === "1")', env);
if (hasSource) {
    const bounds = env.parseReport(range);
    assert.equal(bounds.lower, 9007199254740992n);
    assert.equal(bounds.upper, 9007199254740993n);
    const num = new Intl.NumberFormat();
    assert.equal(env.formatBounds(bounds), num.format(bounds.lower) + "–" + num.format(bounds.upper));
}
const report = {kind:"clients", metric:"requests", rows:[], approximate:true, error_bound:2,
    omitted_upper_bound:2, unattributed:0, from:"2026-01-01T00:00:00Z", to:"2026-01-02T00:00:00Z",
    coverage:{covered_seconds:3600}, persistence:"disk"};
env.render(report);
assert.match(byID("status").textContent, /Activity was observed/);
assert.match(byID("precision").textContent, /outside this list has at most 2 requests/);
env.render({ ...report, approximate:false, error_bound:0, omitted_upper_bound:0 });
assert.match(byID("status").textContent, /No ranked entries/);
assert.doesNotMatch(byID("precision").textContent, /outside this list/);
vm.runInContext("const original = JSON.parse; JSON.parse = (text, revive) => original(text, (k,v) => revive(k,v));", env);
assert.throws(() => env.parseReport(range), vm.runInContext("CounterPrecisionError", env));
assert.equal(env.formatBounds(env.parseReport('{"lower":10,"upper":10}')), "10");
`
	cmd := exec.Command(node, "-e", test)
	cmd.Stdin = strings.NewReader(rankingsJS)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("rankings counter handling: %v\n%s", err, out)
	}
}
