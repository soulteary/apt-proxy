# Changelog

## [Unreleased]

## v0.22.1 - 2026-12-30

- Update ten shared Go kits, including httpcache-kit v4.4.5, http-kit v2.1.5 and tracing-kit v2.0.10.
- Refresh the Go dependency graph and the Go 1.27.5 builder image.
- Update GoReleaser, golangci-lint, CodeQL and the Go report tools.

[Full changes](https://github.com/soulteary/apt-proxy/compare/v0.22.0...v0.22.1)

## v0.22.0 - 2026-12-11

- Add opt-in background staging-file close for eligible fixed-length HTTP/1.1 downloads. The response can finish before the file closes. Temporary quota remains reserved through cleanup, and the cache entry is published only after a successful close.
- Add opt-in priority for the final staging write when strict disk headroom checks are enabled. Both settings default to false. Benchmark results vary by workload. Validate performance on the target host before enabling either option.
- Update httpcache-kit to v4.4.2, Go to 1.27.5, and x/net to v0.64.0 for security fixes.

See the [configuration reference](docs/configuration-reference.md) and the [full comparison](https://github.com/soulteary/apt-proxy/compare/v0.21.0...v0.22.0).

## v0.21.0 - 2026-12-06

- Report per-repository traffic and cache outcomes over 24 hours, 7 days or 30 days. Add optional authenticated rankings for cached packages and pseudonymous clients.
- Add opt-in verified read buffers and Vary metadata lookup for native disk cache hits.
- Allow bounded batches of disk headroom checks. The default is a fresh check for each disk write.
- Allow a single-instance native disk cache to publish an eligible cold download from its temporary file. Ordinary unknown-length downloads can also verify the staged file during delivery. Shared by-hash downloads continue to verify their URL digest before delivery. Both new settings default to off.

See the [upgrade notes and measured tradeoffs](docs/releases/v0.21.0.md) and the [full comparison](https://github.com/soulteary/apt-proxy/compare/v0.20.3...v0.21.0).

## v0.20.3 - 2026-12-05

Update the Go dependencies used by the HTTP cache, request tracing, health endpoints and middleware. Mirror configuration and cache files use the same format as v0.20.2.

## [0.20.2] - 2026-12-01

- Accept anonymous `HTTPS///` requests for the official Debian main and security archives when Debian is enabled. These requests use the named HTTPS origin, including on installations with a pinned mirror. Set `official_https_markers: false` and restart to retain explicit-only authorization. Remove the new key before rolling back to a release that does not recognize it. See [repository configuration](docs/repository-configuration.md#official-debian-https-markers).
- Fix cold package downloads that stalled for HTTP/1.x clients using the standard Debian APT user agent.
- Refresh official Debian marker eligibility when the distribution registry is populated after startup.

See the [upgrade notes](docs/releases/v0.20.2.md).

## [0.20.1] - 2026-11-26

### Dependencies

- `github.com/soulteary/health-kit/v4`: `v4.0.9` → `v4.0.10`.
- `github.com/soulteary/metrics-kit/v3`: `v3.0.7` → `v3.0.8`.
- `github.com/soulteary/middleware-kit/v3`: `v3.0.7` → `v3.0.8`.
- `github.com/soulteary/logger-kit/v3`: `v3.0.7` → `v3.0.8`.
- `github.com/soulteary/version-kit/v4`: `v4.0.6` → `v4.0.7`.

The proxy continues to use net/http. Configuration keys and cache/snapshot formats are unchanged by this dependency refresh. Go remains 1.27.4. middleware-kit v3.0.8 includes the Fiber rate-limit key ownership fix; request-buffer reuse no longer changes retained limiter keys. This does not change the net/http adapter API.

See [upgrade and rollback notes](docs/releases/v0.20.1.md).

## v0.20.0 - 2026-11-14

- Follow redirects from passthrough origins inside the proxy and cache the file under the requested URL (`passthrough_follow_redirects`, on by default).
- Add `mirrors.election` to turn mirror election off and use each distribution's official address. With election on, the official address is the first candidate, the mirror before the first election has finished and the fallback after a failed one.
- Accept a set of distribution IDs for `mode`, including the IDs from `distributions.yaml`, and reject an unknown value at startup.
- Serve all routes with `net/http` and stream responses; Fiber and fasthttp are removed.
- Cache by-hash indexes for APT and serve immutable artifacts while the mirror is unreachable.
- Probe every mirror candidate without following redirects, prefer https, and keep a distribution's mirror when its election fails.
- Complete `repository prefetch` against the official Debian and Ubuntu archives, and serve percent-encoded paths from a snapshot.
- Fetch an allowlisted origin from the origin for paths that look like a distribution's, and keep a proxy client's credentials away from other hosts.
- Read `apt-proxy.yaml` strictly: an unknown key, a second document or an unresolved `${VAR}` reference stops startup.
- Fix `upstream_access` for HTTPS upstreams that negotiate HTTP/2.
- Go 1.27.4, which fixes GO-2026-6859.

Several defaults and error cases change. See [upgrade notes](docs/releases/v0.20.0.md) and the [full comparison](https://github.com/soulteary/apt-proxy/compare/v0.19.5...v0.20.0).

## v0.19.5 - 2026-11-02

- Refresh cli, health, HTTP, HTTP cache, logging, metrics, middleware, tracing and version kit dependencies with their compatible transitive requirements.
- Adopt http-kit/v2 v2.1.0 while retaining the existing retry API and request replay, cancellation, status handling and cache semantics.
- Refresh bilingual entry points, dependency acknowledgments and deployment examples.
- Go remains 1.27.3; no configuration or cache migration is required from v0.19.4.

See [upgrade notes](docs/releases/v0.19.5.md) and the [full comparison](https://github.com/soulteary/apt-proxy/compare/v0.19.4...v0.19.5). Earlier release notes remain in [docs/releases](docs/releases/).
