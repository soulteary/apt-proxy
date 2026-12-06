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
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	httpcache "github.com/soulteary/httpcache-kit/v4"
	logger "github.com/soulteary/logger-kit/v3"
	tracing "github.com/soulteary/tracing-kit/v2"

	"github.com/soulteary/apt-proxy/internal/access"
	"github.com/soulteary/apt-proxy/internal/benchmarks"
	"github.com/soulteary/apt-proxy/internal/distro"
	"github.com/soulteary/apt-proxy/internal/logsafe"
	"github.com/soulteary/apt-proxy/internal/metalink"
	"github.com/soulteary/apt-proxy/internal/mirrorhealth"
	"github.com/soulteary/apt-proxy/internal/passthrough"
	"github.com/soulteary/apt-proxy/internal/resource"
	"github.com/soulteary/apt-proxy/internal/sharedcache"
	"github.com/soulteary/apt-proxy/internal/state"
	"github.com/soulteary/apt-proxy/internal/traffic"
)

// Default transport timeouts and limits for upstream requests.
// Extract to constants for tuning and documentation.
const (
	DefaultResponseHeaderTimeout = 45 * time.Second
	DefaultIdleConnTimeout       = 90 * time.Second
	DefaultMaxIdleConns          = 100
)

// hostPatternEntry pairs a compiled URL pattern with its rules and is used
// instead of map[*regexp.Regexp][]Rule on the request hot path. A slice
// preserves insertion order so the rule selected for a request is
// deterministic across builds (Go map iteration is intentionally randomised).
type hostPatternEntry struct {
	repositoryID string
	pattern      *regexp.Regexp
	// hostPattern identifies an origin when its path overlaps another archive.
	// A host-and-path match takes priority over path-only matches. It also
	// supports host-root archives when no distribution path matches.
	hostPattern *regexp.Regexp
	// mirrorHosts holds the hostnames of the distribution's listed mirrors.
	// An allowlisted origin among them keeps distribution routing.
	mirrorHosts map[string]struct{}
	rules       []distro.Rule
}

// defaultHostPatterns is the compile-time fallback used when the
// supplied registry has no usable entries (e.g. tests that constructed
// a bare PackageStruct without registering distributions).
var defaultHostPatterns = []hostPatternEntry{
	{repositoryID: distro.DistroUbuntu, pattern: distro.UbuntuHostPattern, rules: distro.UbuntuDefaultCacheRules},
	{repositoryID: distro.DistroUbuntuPorts, pattern: distro.UbuntuPortsHostPattern, rules: distro.UbuntuPortsDefaultCacheRules},
	{repositoryID: distro.DistroDebian, pattern: distro.DebianHostPattern, hostPattern: distro.DebianSecurityHostPattern, rules: distro.DebianDefaultCacheRules},
	{repositoryID: distro.DistroCentOS, pattern: distro.CentosHostPattern, rules: distro.CentosDefaultCacheRules},
	{repositoryID: distro.DistroAlpine, pattern: distro.AlpineHostPattern, rules: distro.AlpineDefaultCacheRules},
}

// registryRoutes materialises the registry's pattern→rules map
// into a stable, ordered slice. Distros are walked via distroModesOrder so
// matching is deterministic for callers that have multiple overlapping rules.
//
// Only the distributions in enabled get an entry. A distribution outside the
// mode has no rewriter, so its entry could claim a request but never serve
// it: the request would be answered 404 even when an enabled distribution
// with an overlapping pattern, or an allowlisted origin, could serve it.
func (ap *PackageStruct) registryRoutes(enabled distro.ModeSet) ([]hostPatternEntry, bool) {
	if ap.registry == nil {
		return nil, false
	}
	all := ap.registry.GetAll()
	for id, d := range all {
		if !enabled.Has(d.Type) {
			delete(all, id)
		}
	}
	out := make([]hostPatternEntry, 0, len(all))
	seen := make(map[string]struct{}, len(all))
	for _, mode := range distroModesOrder {
		for id, d := range all {
			if d.Type != mode || d.URLPattern == nil || len(d.CacheRules) == 0 {
				continue
			}
			out = append(out, hostPatternEntry{repositoryID: id, pattern: d.URLPattern, hostPattern: d.HostPattern, mirrorHosts: mirrorHostSet(d.Mirrors), rules: d.CacheRules})
			seen[id] = struct{}{}
		}
	}
	// Custom distributions can overlap; their IDs provide an explicit, stable
	// tie-breaker after the built-in order instead of Go's random map order.
	ids := make([]string, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		d := all[id]
		if _, ok := seen[id]; ok {
			continue
		}
		if d.URLPattern == nil || len(d.CacheRules) == 0 {
			continue
		}
		out = append(out, hostPatternEntry{repositoryID: id, pattern: d.URLPattern, hostPattern: d.HostPattern, mirrorHosts: mirrorHostSet(d.Mirrors), rules: d.CacheRules})
	}
	debian := all[distro.DistroDebian]
	return out, ap.officialScope != "" && debian != nil && debian.Type == distro.TypeDebian
}

// NewUpstreamTransport constructs a fresh upstream *http.Transport with
// apt-proxy's tuned timeouts and connection-pool defaults.
//
// enableKeepAlive: true reuses connections to mirrors (recommended);
// false disables keep-alives.
func NewUpstreamTransport(enableKeepAlive bool) *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: DefaultResponseHeaderTimeout,
		DisableKeepAlives:     !enableKeepAlive,
		MaxIdleConns:          DefaultMaxIdleConns,
		IdleConnTimeout:       DefaultIdleConnTimeout,
		DisableCompression:    false,
	}
}

// PackageStruct is the main HTTP handler that routes requests to appropriate
// routing is the pair of registry-derived structures a request depends on:
// the host patterns it matches against, and the rewriters that turn a match
// into an upstream URL. They are published together because publishing them
// separately opens a window that 502s.
//
// The old code invalidated the host-pattern cache first and then rebuilt the
// rewriters synchronously, benchmarking mirrors as it went. For the length of
// that rebuild -- network-bound, so not short -- a request matched the *new*
// rules while RewriteRequestByMode still held the *old* rewriter set. A newly
// added distribution had no rewriter at all, and one whose url_pattern had
// changed matched on the new pattern but rewrote with the old one. Either way
// the URL stayed relative and the reverse proxy answered 502.
//
// Reversing the order only mirrors the window. The fix is to build both sides
// before either goes live, which is what RefreshMirrors now does.
type routing struct {
	officialDebian bool
	healthEpoch    uint64
	patterns       []hostPatternEntry
	rewriters      *URLRewriters
	// mode is the set of distributions that patterns and rewriters were
	// built for. It is part of the snapshot so that a refresh which fails
	// keeps the previous set together with the previous routing.
	mode distro.ModeSet
}

// distribution-specific handlers and applies caching rules. It owns all of
// the per-Server state previously held in package-level globals: the
// AppState, distro Registry, URL rewriters, and the host-pattern cache.
type PackageStruct struct {
	beginColdBody    func(context.Context) func()
	directStageFlush bool

	metalink     *metalink.Controller
	mirrorHealth *mirrorhealth.Controller
	Handler      http.Handler   // The underlying HTTP handler (typically a reverse proxy)
	Rules        []distro.Rule  // Caching rules for different package types
	CacheDir     string         // Cache directory path for statistics
	log          *logger.Logger // Structured logger

	state    *state.AppState
	registry *distro.Registry

	// passthrough is the allowlist of third-party origins served unrewritten.
	// Empty by default: apt-proxy is not an open forward proxy.
	passthrough   *passthrough.List
	officialScope string

	// routing holds the derived pair ServeHTTP reads: the host patterns a
	// request matches on, and the rewriters it is handed once matched. They
	// live behind one pointer because they must agree -- see the routing
	// type. Writers build a replacement and Store it under refreshMu;
	// readers Load once per request. The URLRewriters struct keeps its own
	// finer-grained lock for the async per-mirror pointer swap.
	routing atomic.Pointer[routing]

	// bench is this PackageStruct's private benchmark engine. Each Server
	// owns one so RefreshMirrors on Server A no longer flushes Server B's
	// mirror selection cache (the long-standing cross-Server coupling
	// previously pinned by tests/integration/multi_server_test.go).
	bench *benchmarks.Engine

	// transport is the upstream HTTP transport (with retry+tracing wrapping)
	// used by the underlying ReverseProxy.
	transport http.RoundTripper
	traffic   traffic.Recorder
	rankings  *traffic.RankingObserver

	// refreshMu serializes RefreshMirrors so two concurrent reload paths
	// (SIGHUP debounced reload + /api/mirrors/refresh) don't race when
	// rebuilding rewriters. Readers don't take this mutex.
	refreshMu sync.Mutex
}

// Options configures NewPackageStruct.
type Options struct {
	DirectStages                *sharedcache.DirectStages
	DeferUnknownSHA256          bool
	Traffic                     traffic.Recorder
	Rankings                    *traffic.RankingObserver
	DisableOfficialHTTPSMarkers bool
	Metalink                    *metalink.Config
	Resources                   *resource.Manager
	MirrorHealth                *mirrorhealth.Config
	UpstreamAccess              *access.UpstreamConfig
	State                       *state.AppState
	Registry                    *distro.Registry
	CacheDir                    string
	DownloadMaxBytes            int64
	DownloadTotalBytes          int64
	DownloadTimeout             time.Duration
	DownloadTempDir             string // directory for unknown-length download spools; empty uses os.TempDir()
	Logger                      *logger.Logger
	Mode                        int            // one distribution type, or distro.TypeAllDistros for all; applies when ModeSet is the zero value
	ModeSet                     distro.ModeSet // the distributions to serve; the zero value defers to Mode
	EnableKeepAlive             bool
	Async                       bool                                      // when true, use async (non-blocking) benchmarks during construction
	TransportWrapper            func(http.RoundTripper) http.RoundTripper // trusted verification after policy and mirror selection
	TransportOverride           http.RoundTripper                         // optional: caller-supplied transport (mainly for tests)
	Passthrough                 *passthrough.List                         // optional: allowlisted third-party origins
	FollowRedirects             bool                                      // follow the redirects of allowlisted origins instead of passing them to the client
}

// NewPackageStruct constructs a fully wired PackageStruct using the
// supplied state/registry. State and Registry are required; Logger
// defaults to logger.Default() when nil.
func NewPackageStruct(opts Options) (*PackageStruct, error) {
	if opts.State == nil {
		return nil, errors.New("proxy: Options.State is required")
	}
	if opts.Registry == nil {
		return nil, errors.New("proxy: Options.Registry is required")
	}

	log := opts.Logger
	if log == nil {
		log = logger.Default()
	}

	policy, err := access.NewUpstream(opts.UpstreamAccess)
	if err != nil {
		return nil, err
	}
	metalinks, err := metalink.New(opts.Metalink, opts.UpstreamAccess, opts.Resources)
	if err != nil {
		return nil, err
	}
	if policy != nil && opts.TransportOverride != nil {
		return nil, errors.New("proxy: upstream policy cannot use an overridden transport")
	}
	var probeTransport http.RoundTripper
	transport := opts.TransportOverride
	var base *http.Transport
	if transport == nil {
		base = NewUpstreamTransport(opts.EnableKeepAlive)
		var upstream http.RoundTripper = base
		if policy != nil {
			upstream = policy.Transport(base)
		}
		probeTransport = traffic.UpstreamTransport{RoundTripper: upstream}
		transport = NewRetryableTransport(probeTransport)
	} else {
		transport = traffic.UpstreamTransport{RoundTripper: transport}
		probeTransport = transport
	}
	if !opts.DisableOfficialHTTPSMarkers || (opts.FollowRedirects && !opts.Passthrough.Empty()) {
		// Innermost of the wrappers below, so that they see one response per
		// client request: the one at the end of the redirect chain.
		follower := newRedirectFollower(transport, base, policy, opts.Passthrough, log)
		follower.follow = opts.FollowRedirects
		transport = follower
	}
	if opts.MirrorHealth != nil && opts.MirrorHealth.Enabled {
		for _, repo := range opts.MirrorHealth.Repositories {
			if _, ok := opts.Registry.GetByID(repo.ID); !ok {
				return nil, fmt.Errorf("mirror_health: unknown distribution %s", repo.ID)
			}
		}
	}
	health, err := mirrorhealth.New(opts.MirrorHealth, transport, probeTransport, log)
	if err != nil {
		return nil, err
	}
	if health != nil {
		transport = &mirrorHealthTransport{controller: health, base: transport}
	}

	if opts.DownloadMaxBytes < 0 || opts.DownloadTotalBytes < 0 || opts.DownloadTimeout < 0 {
		return nil, errors.New("proxy: download limits cannot be negative")
	}
	totalBytes := opts.DownloadTotalBytes
	if totalBytes == 0 {
		totalBytes = DefaultTotalSpoolBytes
	}
	// Options.Mode is the single-type form of the setting. The set wins
	// when it names distributions; both zero values mean all of them.
	mode := opts.ModeSet
	if mode.All() {
		mode = distro.ModeOf(opts.Mode)
	}
	if opts.Resources.BatchesDiskProbes() {
		// Observe the mirror body before by-hash verification can spool it.
		transport = firstMirrorBodyTransport{transport}
	}
	if opts.TransportWrapper != nil {
		transport = opts.TransportWrapper(transport)
	}
	if metalinks != nil {
		transport = metalinks.WrapTransport(transport)
	}
	bench := benchmarks.NewEngineWithPolicy(policy)
	rewriters := newRewriters(mode, opts.State, opts.Registry, opts.Async, bench)

	ps := &PackageStruct{
		directStageFlush: opts.DirectStages != nil,
		traffic:          opts.Traffic,
		rankings:         opts.Rankings,
		metalink:         metalinks,
		mirrorHealth:     health,
		Rules:            rulesForMode(opts.Registry, mode),
		CacheDir:         opts.CacheDir,
		log:              log,
		state:            opts.State,
		registry:         opts.Registry,
		passthrough:      opts.Passthrough,
		bench:            bench,
		transport:        transport,
		Handler: &abortSafeHandler{handler: &httputil.ReverseProxy{
			BufferPool: opts.DirectStages.BufferPool(),
			Rewrite:    func(*httputil.ProxyRequest) {},
			Transport: &immutableFallbackTransport{RoundTripper: &completeUnknownBodyTransport{
				RoundTripper: transport, tempDir: opts.DownloadTempDir, maxBytes: opts.DownloadMaxBytes,
				timeout: opts.DownloadTimeout, budget: &spoolBudget{limit: totalBytes}, resources: opts.Resources,
				stages: opts.DirectStages, deferSHA256: opts.DeferUnknownSHA256,
			}, log: log},
			ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
				if sharedcache.OfficialMarkerScope(req) != "" {
					w.Header().Set("Cache-Control", "no-store")
				}
				log.Error().Err(logsafe.Error(err)).Msg("upstream request failed")
				if errors.Is(err, resource.ErrAdmission) {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(http.StatusServiceUnavailable)
				} else {
					w.WriteHeader(http.StatusBadGateway)
				}
			},
			ModifyResponse: func(resp *http.Response) error {
				if !validUpstreamStatus(resp.StatusCode) {
					return fmt.Errorf("upstream answered with invalid status code %d", resp.StatusCode)
				}
				// X-Cache describes this proxy. A mirror can itself be behind a cache.
				resp.Header.Del(httpcache.CacheHeader)
				trackUpstreamBody(resp)
				protectPrivateRepositoryResponse(resp)
				rule, _ := resp.Request.Context().Value(cacheRuleKey{}).(*distro.Rule)
				applyRepositoryCachePolicy(resp.Header, resp.StatusCode, rule)
				if opts.DirectStages != nil {
					httpcache.SelectResponseStage(resp.Request.Context(), resp)
				}
				return nil
			},
		}},
	}
	if opts.Resources.BatchesDiskProbes() {
		ps.beginColdBody = opts.Resources.BeginClientBody
	}
	if !opts.DisableOfficialHTTPSMarkers {
		ps.officialScope = officialCacheScope(opts.FollowRedirects, opts.UpstreamAccess)
	}
	patterns, officialDebian := ps.registryRoutes(mode)
	ps.routing.Store(&routing{
		officialDebian: officialDebian,
		healthEpoch:    health.Epoch(),
		mode:           mode,
		patterns:       patterns,
		rewriters:      rewriters,
	})
	return ps, nil
}

// rulesForMode lists the caching rules of the enabled distributions, in the
// order their rewriters are built.
func rulesForMode(reg *distro.Registry, mode distro.ModeSet) []distro.Rule {
	if mode.All() {
		return GetRewriteRulesByMode(reg, distro.TypeAllDistros)
	}
	var rules []distro.Rule
	for _, m := range modesToInit(mode, reg) {
		rules = append(rules, GetRewriteRulesByMode(reg, m)...)
	}
	return rules
}

// defaultPatternsFor returns the entries of defaultHostPatterns that belong
// to the enabled distributions.
func defaultPatternsFor(enabled distro.ModeSet) []hostPatternEntry {
	if enabled.All() {
		return defaultHostPatterns
	}
	var out []hostPatternEntry
	for _, entry := range defaultHostPatterns {
		// Every rule of an entry carries the type of its distribution.
		if enabled.Has(entry.rules[0].OS) {
			out = append(out, entry)
		}
	}
	return out
}

// newRewriters chooses the sync/async constructor based on opts.Async.
func newRewriters(mode distro.ModeSet, st *state.AppState, reg *distro.Registry, async bool, bench *benchmarks.Engine) *URLRewriters {
	if async {
		return CreateNewRewritersAsyncWithEngine(mode, st, reg, bench)
	}
	return CreateNewRewritersWithEngine(mode, st, reg, bench)
}

// HandleHomePage serves the home page with statistics
func HandleHomePage(rw http.ResponseWriter, r *http.Request, cacheDir, statisticsDir string) {
	tpl, status := RenderInternalUrls("/", cacheDir, statisticsDir)
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.WriteHeader(status)
	if _, err := io.WriteString(rw, tpl); err != nil {
		logger.Default().Error().Err(err).Msg("Error rendering home page")
	}
}

// Transport returns the upstream HTTP transport. Exposed mainly so the
// caller can wrap it (e.g. with httpcache) when constructing the final
// handler chain.
func (ap *PackageStruct) Transport() http.RoundTripper {
	if ap == nil {
		return nil
	}
	return ap.transport
}

// State returns the AppState backing this PackageStruct (read-only access
// for callers that need to inspect or mutate mirror configuration).
func (ap *PackageStruct) State() *state.AppState {
	if ap == nil {
		return nil
	}
	return ap.state
}

// Registry returns the distribution registry backing this PackageStruct.
func (ap *PackageStruct) Registry() *distro.Registry {
	if ap == nil {
		return nil
	}
	return ap.registry
}

// tlsRewriteMarker is apt-cacher-ng's "tell-me-what-you-need" marker. A client
// writes the upstream as http://HTTPS///<host>/... and the proxy is expected to
// fetch https://<host>/... on its behalf.
const tlsRewriteMarker = "HTTPS//"

// parseTLSRewriteMarker pulls the origin and upstream path out of a marker URL,
// in either spelling apt-cacher-ng documents:
//
//	deb http://HTTPS///get.docker.com/ubuntu ...           -> Host "HTTPS", path "///get.docker.com/..."
//	deb http://proxy:3142/HTTPS///get.docker.com/ubuntu ... -> path "/HTTPS///get.docker.com/..."
//
// Recognising it is not optional even when it will be refused: such a path
// still contains a distribution segment (".../ubuntu/dists/..."), so letting it
// reach pattern matching would rewrite a request meant for a third-party host
// onto a Ubuntu/Debian mirror.
//
// found reports that the request carries a marker at all, which is what
// separates "not a marker request" from "a marker request we could not parse".
func parseTLSRewriteMarker(r *http.Request) (origin, upstreamPath string, found bool) {
	if r == nil || r.URL == nil {
		return "", "", false
	}

	escaped := r.URL.EscapedPath()
	var rest string

	// An absolute-form request line (a client using apt-proxy as its HTTP
	// proxy) puts the authority in URL.Host; an origin-form request only has
	// the Host header. Check both.
	for _, authority := range [2]string{r.URL.Host, r.Host} {
		if authority == "" {
			continue
		}
		host := authority
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if strings.EqualFold(host, "HTTPS") {
			rest = escaped
			found = true
			break
		}
	}

	if !found {
		upper := strings.ToUpper(escaped)
		marker := "/" + tlsRewriteMarker
		if idx := strings.Index(upper, marker); idx >= 0 {
			rest = escaped[idx+len(marker):]
			found = true
		}
	}
	if !found {
		return "", "", false
	}

	// Whatever spelling got us here, the origin is the first path segment left.
	rest = strings.TrimLeft(rest, "/")
	if rest == "" {
		return "", "", true
	}
	origin = rest
	upstreamPath = "/"
	if cut := strings.IndexByte(rest, '/'); cut >= 0 {
		origin, upstreamPath = rest[:cut], rest[cut:]
	}
	if unescaped, err := url.PathUnescape(origin); err == nil {
		origin = unescaped
	}
	return origin, upstreamPath, true
}

// ServeHTTP implements http.Handler interface. It processes incoming requests,
// matches them against caching rules, and routes them to the appropriate handler.
// If a matching rule is found, the request is processed with cache control headers.
func (ap *PackageStruct) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if rejectRepositoryMethod(rw, r) {
		return
	}
	ctx := r.Context()
	if ap.traffic != nil || ap.rankings != nil {
		var finish func()
		ctx, rw, finish = traffic.ObserveRepositoryRequest(r, rw, ap.traffic, ap.rankings)
		defer finish()
	}
	ctx, abort := trackUpstreamAbort(ctx)
	defer abort.propagate()

	spanCtx, span := tracing.StartSpan(ctx, "proxy.request")
	defer span.End()

	tracing.SetSpanAttributesFromMap(span, map[string]interface{}{
		"http.method":      r.Method,
		"http.url":         logsafe.URL(r.URL.String()),
		"http.path":        r.URL.Path,
		"http.scheme":      r.URL.Scheme,
		"http.host":        r.Host,
		"http.user_agent":  r.UserAgent(),
		"http.remote_addr": r.RemoteAddr,
	})

	// Routing rewrites the URL and headers in place. Work on a copy so the
	// caller's request, which the access log reads afterwards, stays as sent.
	r = r.Clone(spanCtx)
	// An absolute-form request line names the origin the client wants. An
	// origin-form request addresses apt-proxy itself and leaves this empty.
	namedOrigin := r.URL.Host
	normalizeRepositoryCredentials(r)
	if ap.metalink != nil && ap.metalink.Handle(rw, r, ap.Handler) {
		return
	}

	// apt-cacher-ng's HTTPS/// marker names a third-party origin inside the
	// path. Handle it here rather than letting it reach pattern matching,
	// which would rewrite it onto a distribution mirror.
	if origin, upstreamPath, found := parseTLSRewriteMarker(r); found {
		rule := ap.acceptTLSRewriteMarker(rw, r, origin, upstreamPath, span)
		if rule == nil {
			return // the refusal has been written
		}
		if ap.Handler == nil {
			tracing.RecordError(span, http.ErrAbortHandler)
			http.Error(rw, "Internal Server Error: handler not initialized", http.StatusInternalServerError)
			return
		}
		ap.serveMatchedRepository(rw, r, rule)
		return
	}

	rule := ap.handleExternalURLs(r)
	if rule != nil {
		ap.withholdForeignCredentials(r, namedOrigin)
		if name := distro.DistributionName(rule.OS); name != "" {
			tracing.SetSpanAttributes(span, map[string]string{
				"proxy.distribution": name,
			})
		}

		if ap.Handler != nil {
			ap.serveMatchedRepository(rw, r, rule)
		} else {
			tracing.RecordError(span, http.ErrAbortHandler)
			http.Error(rw, "Internal Server Error: handler not initialized", http.StatusInternalServerError)
		}
	} else {
		tracing.SetSpanAttributes(span, map[string]string{
			"http.status_code": "404",
		})
		http.NotFound(rw, r)
	}
}

// responseWriter wraps http.ResponseWriter to inject cache control headers
// based on the matched caching rule.
type responseWriter struct {
	http.ResponseWriter
	rule               *distro.Rule // The matched caching rule for this request
	omitStagingTrailer bool
}

// currentRouting returns the snapshot a single request should serve from.
// Callers Load once and thread the result through matching and rewriting, so
// a refresh landing mid-request cannot hand them a pattern from one snapshot
// and a rewriter from the next.
//
// The registry can still be empty here -- a PackageStruct built before its
// registry was populated -- so an empty snapshot re-derives the patterns and
// republishes them against the same rewriters. CompareAndSwap makes that
// retry lose to a concurrent RefreshMirrors rather than overwrite it.
func (ap *PackageStruct) currentRouting() *routing {
	cur := ap.routing.Load()
	if cur == nil {
		return &routing{patterns: defaultHostPatterns}
	}
	if len(cur.patterns) > 0 {
		return cur
	}

	next := *cur
	next.patterns, next.officialDebian = ap.registryRoutes(cur.mode)
	if len(next.patterns) == 0 {
		next.patterns = defaultPatternsFor(cur.mode)
		return &next
	}
	if ap.routing.CompareAndSwap(cur, &next) {
		return &next
	}
	return ap.routing.Load()
}

// handleExternalURLs processes requests for external package repositories.
// It matches the request path against known distribution patterns and returns
// the appropriate caching rule if a match is found.
func (ap *PackageStruct) handleExternalURLs(r *http.Request) *distro.Rule {
	path := r.URL.Path

	// One Load for the whole request. Matching on this snapshot's patterns
	// and rewriting with its rewriters is what keeps the two consistent
	// while a refresh publishes a replacement underneath us.
	rt := ap.currentRouting()
	entries := rt.patterns

	// An explicit origin and path together are more specific than a generic
	// distribution path. For example, download.proxmox.com/debian/pbs-client
	// must use its configured Proxmox mirror instead of the built-in Debian
	// route. Requiring both matches preserves path routing when a different
	// archive on the same host has its own path.
	host := requestHost(r)
	if host != "" {
		for _, entry := range entries {
			if entry.hostPattern != nil && entry.hostPattern.MatchString(host) &&
				matchesDistroPath(entry.pattern, path) {
				return ap.processMatchingRule(r, rt, entry)
			}
		}
	}

	// An origin the operator allowlisted is fetched from that origin. The
	// path-only match below ignores the host, so without this check an
	// archive such as packages.microsoft.com/ubuntu/... would be rewritten
	// onto the Ubuntu mirror and its allowlist entry could never take effect.
	// A host that belongs to a distribution keeps that distribution's routing
	// and cache rules.
	if host != "" && !ap.passthrough.Empty() && !distributionHost(rt, host, path) {
		if rule := ap.matchPassthrough(r); rule != nil {
			return rule
		}
	}

	// Preserve path-only routes, including local proxy aliases whose Host is
	// the proxy rather than the original archive. matchesDistroPath rejects
	// matches hidden behind a prefix that is not a mirror host (hostprefix.go).
	for _, entry := range entries {
		if matchesDistroPath(entry.pattern, path) {
			return ap.processMatchingRule(r, rt, entry)
		}
	}

	// Fall back to the Host header for archives served from the host root,
	// where no path prefix exists for the URL pattern to match.
	if host == "" {
		return nil
	}
	for _, entry := range entries {
		if entry.hostPattern != nil && entry.hostPattern.MatchString(host) {
			return ap.processMatchingRule(r, rt, entry)
		}
	}

	// Last: an allowlisted origin that also belongs to a distribution, for the
	// paths no distribution route claimed.
	return ap.matchPassthrough(r)
}

// requestHost returns the host the client addressed, lower-cased. net/http
// moves the Host header into r.Host and leaves r.URL.Host empty for server
// requests, but a proxied absolute-form request populates r.URL.Host, so
// prefer that. DNS names are case-insensitive, so the result is normalised and
// host patterns are written in lower case.
func requestHost(r *http.Request) string {
	if r == nil {
		return ""
	}
	if r.URL != nil && r.URL.Host != "" {
		return strings.ToLower(r.URL.Host)
	}
	return strings.ToLower(r.Host)
}

// processMatchingRule processes a request that matches a distribution pattern.
// It finds the specific caching rule and points the request at the
// distribution's mirror. It returns nil when no rule matches or when the
// request cannot be pointed at a mirror.
func (ap *PackageStruct) processMatchingRule(r *http.Request, rt *routing, entry hostPatternEntry) *distro.Rule {
	rule, match := MatchingRule(r.URL.Path, entry.rules)
	if !match {
		return nil
	}
	if ap.mirrorHealth != nil {
		*r = *r.WithContext(context.WithValue(r.Context(), mirrorHealthKey{}, mirrorHealthScope{entry.repositoryID, rt.healthEpoch}))
	}

	// A distribution request is fetched from the mirror apt-proxy selected
	// and from nowhere else. Without the rewrite the upstream would be the
	// authority the client put in the request line, so such a request is not
	// served. That covers a distribution without a mirror, a rule with
	// rewrite disabled, and a path that matches only after percent-decoding.
	// A distribution the mode does not enable is not matched in the first
	// place (registryRoutes), and would be refused here as well.
	if !rule.Rewrite || !ap.rewriteRequest(r, rt, rule, entry.repositoryID) {
		ap.log.Debug().
			Str("distribution", entry.repositoryID).
			Str("path", r.URL.Path).
			Msg("request matches a distribution rule but has no mirror to be fetched from")
		return nil
	}
	traffic.AttributeRepository(r, entry.repositoryID)
	return rule
}

// rewriteRequest rewrites the request URL to point to the configured mirror
// for the distribution. This enables transparent proxying to different mirrors
// while maintaining the original request path structure. It reports whether
// the request now points at a mirror.
func (ap *PackageStruct) rewriteRequest(r *http.Request, rt *routing, rule *distro.Rule, repositoryID string) bool {
	if r.URL == nil {
		ap.log.Error().Msg("request URL is nil, cannot rewrite")
		return false
	}
	before := logsafe.URL(r.URL.String())
	if !rewriteToMirror(r, rt.rewriters, rule.OS) {
		return false
	}
	r.Host = r.URL.Host
	ap.log.Debug().
		Str("distribution", repositoryID).
		Str("from", before).
		Str("to", logsafe.URL(r.URL.String())).
		Msg("rewrote request URL")
	return true
}

// RefreshMirrors refreshes this PackageStruct's mirror configuration.
// Triggered by SIGHUP and POST /api/mirrors/refresh. The mutex serializes
// concurrent refreshes (the rewriter pointer swap inside RefreshRewriters
// has its own finer-grained lock; this outer lock prevents two refresh
// runs from racing to clear the benchmark cache and re-elect mirrors at
// the same time).
//
// Cache-isolation note: this clears only this PackageStruct's private
// benchmarks.Engine cache, so a refresh on one Server no longer affects
// any other Server's mirror selection. (Historically the engine was a
// package-level singleton; that coupling was removed in favour of the
// per-Server engine field above.)
//
// The set of enabled distributions stays the one in effect. The reload that
// SIGHUP and the API run goes through RefreshMirrorsWithMode instead, because
// it reloads distributions.yaml first.
func (ap *PackageStruct) RefreshMirrors() error {
	return ap.refreshMirrors(nil)
}

// RefreshMirrorsWithMode is RefreshMirrors for a mode that was resolved
// against the registry again. Reloading distributions.yaml can give an
// enabled ID another type, so the set built at startup may no longer name the
// distributions the operator enabled. The set takes effect together with the
// new routing; when the refresh fails, both stay as they were.
func (ap *PackageStruct) RefreshMirrorsWithMode(mode distro.ModeSet) error {
	return ap.refreshMirrors(&mode)
}

// refreshMirrors rebuilds the routing for newMode, or for the mode in effect
// when newMode is nil.
func (ap *PackageStruct) refreshMirrors(newMode *distro.ModeSet) error {
	if ap == nil {
		return nil
	}
	ap.refreshMu.Lock()
	defer ap.refreshMu.Unlock()

	// Build both halves against the reloaded registry before either is
	// visible. buildRewriters is the slow part -- it re-elects mirrors --
	// and for its whole duration requests keep serving the previous
	// snapshot, matching and rewriting consistently with each other.
	//
	// The previous snapshot's rewriters go in as well: a distribution whose
	// election fails keeps the mirror it is being served from.
	var previous *URLRewriters
	var mode distro.ModeSet
	if current := ap.routing.Load(); current != nil {
		previous = current.rewriters
		mode = current.mode
	}
	if newMode != nil {
		mode = *newMode
	}
	rewriters, err := buildRewriters(previous, mode, ap.state, ap.registry, ap.bench)
	if err != nil {
		return err // Keep the complete old routing, including its match patterns.
	}
	if ap.metalink != nil {
		ap.metalink.Refresh()
	}
	patterns, officialDebian := ap.registryRoutes(mode)
	next := &routing{
		officialDebian: officialDebian,
		healthEpoch:    ap.mirrorHealth.Reset(),
		mode:           mode,
		patterns:       patterns,
		rewriters:      rewriters,
	}
	ap.routing.Store(next)
	return nil
}

// BenchmarkEngine exposes this PackageStruct's private benchmark engine.
// Callers (tests, debug endpoints) should prefer this over
// benchmarks.Default() so they observe the same cache the Server uses.
func (ap *PackageStruct) BenchmarkEngine() *benchmarks.Engine {
	if ap == nil {
		return nil
	}
	return ap.bench
}

// WriteHeader implements http.ResponseWriter interface. It injects cache control
// headers based on the matched rule before writing the status code.
func (rw *responseWriter) WriteHeader(status int) {
	h := rw.Header()
	if rw.omitStagingTrailer {
		// The cache appends its diagnostic as a separate Trailer field. APT
		// can stall at the end of a chunked HTTP/1.1 response carrying it.
		if trailers := h.Values("Trailer"); len(trailers) > 0 {
			kept := slices.DeleteFunc(trailers, func(v string) bool {
				return strings.EqualFold(v, httpcache.CacheStagingHeader)
			})
			if len(kept) == 0 {
				h.Del("Trailer")
			} else {
				h["Trailer"] = kept
			}
		}
	}
	applyRepositoryCachePolicy(h, status, rw.rule)
	rw.ResponseWriter.WriteHeader(status)
}

// cacheRuleKey carries the matched rule into the reverse proxy, inside the cache.
type cacheRuleKey struct{}

// Explicit upstream freshness and privacy directives take precedence over local
// defaults. Applying defaults in ModifyResponse lets the cache store the same
// policy that the client receives, including the short negative-cache lifetime.
func applyRepositoryCachePolicy(header http.Header, status int, rule *distro.Rule) {
	if rule == nil || rule == passthroughRule || len(header.Values("Cache-Control")) != 0 || len(header.Values("Expires")) != 0 {
		return
	}
	switch status {
	case http.StatusOK:
		if rule.CacheControl != "" {
			header.Set("Cache-Control", rule.CacheControl)
		}
	case http.StatusNotFound:
		header.Set("Cache-Control", "public, max-age=30")
	}
}
