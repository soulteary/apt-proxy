# Operations and management

[Project README](../README.md) · [中文](operations.zh-CN.md)

## Status UI

The `/` endpoint serves the status page. Example UI:

![APT Proxy status page](../.github/assets/apt-proxy-webui-preview.jpg)

## API Endpoints

APT Proxy provides REST API endpoints for monitoring and management:

### Health & Monitoring

| Endpoint | Description |
|----------|-------------|
| `GET /healthz` | Aggregated health check (cache, dependencies) |
| `GET /livez` | Kubernetes liveness probe (lightweight, no dependencies) |
| `GET /readyz` | Kubernetes readiness probe (currently shares the same aggregator as `/healthz`) |
| `GET /version` | Version information (also available via `X-Version` response header on every response) |
| `GET /metrics` | Prometheus metrics |
| `ALL /_/ping`, `ALL /_/ping/*` | Cheap reachability probe; always returns `pong` |
| `GET /` | Internal status page (HTML) showing routes, mirrors, and cache stats |

### Cache Management (Protected)

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/api/cache/stats` | GET | Cache statistics (size, hit rate, item count) |
| `/api/cache/traffic` | GET | Repository traffic and cache outcomes for a selected window |
| `/api/cache/rankings` | GET | Authenticated package or client ranking for completed UTC hours |
| `/api/cache/purge` | POST | Purge all cached items |
| `/api/cache/cleanup` | POST | Remove stale cache entries |

### Mirror Management (Protected)

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/api/mirrors/refresh` | POST | Reload distributions/mirrors config (distributions.yaml) and refresh mirrors |
| `/api/mirrors/status` | GET | Inspect process-local runtime mirror health and selection decisions |

### API Authentication

When an API key is configured and authentication is enabled, all `/api/*` endpoints require authentication. Setting `--api-key` (or `APT_PROXY_API_KEY`) implicitly enables auth unless `--enable-api-auth=false` is explicitly supplied. Enabling authentication without a non-empty key is rejected as an invalid configuration.

The read-only `/api/cache/stats` and `/api/mirrors/status` endpoints remain available when authentication is disabled. Mutating endpoints (`purge`, `cleanup`, and mirror `refresh`) fail closed with HTTP 503 until API authentication is configured; an unauthenticated network listener can therefore not modify proxy state. Provide the API key using one of these methods:

1. **X-API-Key Header** (recommended):
   ```bash
   curl -H "X-API-Key: your-api-key" http://localhost:3142/api/cache/stats
   ```

2. **Authorization Bearer Token**:
   ```bash
   curl -H "Authorization: Bearer your-api-key" http://localhost:3142/api/cache/stats
   ```

### API Rate Limiting

All `/api/*` endpoints are subject to per-IP rate limiting. The default budget is **60 requests per IP per minute** (sliding 1-minute window); set `--api-rate-limit=0` to disable. When the limit is exceeded the server responds with HTTP `429 Too Many Requests` and a JSON body whose error code is `ErrRateLimited`.

By default the client IP is taken from `RemoteAddr`. To honor `X-Forwarded-For` (e.g. behind nginx, ALB, or a cloud LB), pass the **trusted proxy CIDRs** via `--trusted-proxies=10.0.0.0/8,192.168.0.0/16` (or `APT_PROXY_TRUSTED_PROXIES`). Only requests originating from those CIDRs will have their `X-Forwarded-For` parsed; otherwise it is ignored to prevent spoofing.

### Response Headers

The server attaches the following headers to every response:

- `X-Version`, `X-Build-*` — version and build metadata (also available at `GET /version`).
- Standard security headers (e.g. `X-Content-Type-Options`, `X-Frame-Options`, `Referrer-Policy`, `Strict-Transport-Security` when TLS is on).
- `X-Cache: HIT` / `MISS` / `SKIP` on proxy responses (used by the request logger to classify traffic).
- Budget-controlled cacheable GET responses can carry the `X-Cache-Staging` HTTP trailer: `ADMITTED` means response staging was admitted; `SKIP` means it was skipped. Read the entire body to observe the trailer. For HTTP/1.x clients identifying themselves as Debian APT-HTTP, the proxy omits this diagnostic trailer because APT can stall after the final chunk. Cache admission and publication still follow the same rules. `ADMITTED` does not promise background publication has committed. HEAD, HTTP/1.0 and other responses without trailer support skip budget-controlled publication.
- When `cache.defer_fixed_stage_close` is enabled, an eligible fixed-length HTTP/1.1 download can report `PENDING`. The client has finished receiving the response while the file is awaiting close or publication. A late storage error prevents the cache write. Debian APT HTTP/1.x clients omit this trailer as usual.

**Example: Get Cache Statistics (with authentication)**

```bash
curl -H "X-API-Key: your-api-key" http://localhost:3142/api/cache/stats
```

Response:

```json
{
  "total_size_bytes": 1073741824,
  "total_size_human": "1.00 GB",
  "item_count": 150,
  "stale_count": 5,
  "hit_count": 1250,
  "miss_count": 150,
  "hit_rate": 0.893
}
```

## Hot Reload

APT Proxy supports hot reloading of **distributions and mirror config only** (including `distributions.yaml`) without restart. Changes to the **main configuration** (e.g. `apt-proxy.yaml`: server host/port, cache limits, TLS, security, API key) **do not** hot-reload and require a process restart.

To reload distributions and mirrors:

```bash
# Send SIGHUP to reload config and refresh mirrors
kill -HUP $(pgrep apt-proxy)
```

Or use the API with authentication enabled and the configured API key
(mutating API requests return 503 while authentication is disabled):

```bash
curl -X POST -H "X-API-Key: YOUR_API_KEY" \
  http://localhost:3142/api/mirrors/refresh
```

Both paths are equivalent: they reload `distributions.yaml` and re-run mirror selection. A distribution with a pinned mirror is not re-elected, and with mirror election off (`--mirror-election=false`) no mirror is probed. SIGHUP signals are debounced (consecutive signals within ~500ms are coalesced) and queued (at most one extra reload is scheduled while a reload is in progress), so it is safe to invoke them rapidly from scripts.

A reload does not interrupt serving. Mirror re-election is network-bound and can take a while, and for that whole window requests continue to be answered from the previous configuration; the new distributions and their mirrors become visible together, in one step, once the election finishes. A distribution added by the reload is simply not routable until then, rather than matching a rule whose mirror does not exist yet.

## Observability

### Repository traffic

Open **Cache traffic** from the status page or fetch `GET /api/cache/traffic?window=7d`.
The available windows are `24h` (default), `7d` and `30d`. Each ends at the last completed
five-minute UTC boundary. The response includes per-repository rows, their totals, the
observed duration and any gaps. The endpoint uses the management API's authentication
and rate limit. The page requests a key when the server requires one.

Upstream bytes count HTTP response bodies read by the proxy, including reads made for
request-driven retries, redirects and mirror validation. When the HTTP transport
negotiates gzip automatically, the count uses the decompressed body it returns.
When the client requests gzip explicitly and the origin sends it, the count uses
the compressed body. Downstream bytes count the body written for each repository
request. A range hit contributes only the bytes served. HEAD and 304 responses
contribute a request and zero downstream bytes.
Upstream attempts and client requests enter their respective buckets when they finish.
Background mirror election, storage backend I/O and offline snapshot commands are excluded.

The proxy counts each client request once, using its committed cache outcome.
`SKIP` covers a bypass and `OTHER` covers requests without a local cache decision.
Hit rates use `HIT / (HIT + MISS)` in requests or downstream bytes. Totals include all
four outcomes. Configured repositories use their routing IDs. Allowlisted passthrough
and dynamic Metalink sources have separate aggregate rows.

Traffic history belongs to one proxy instance. By default, a standalone disk cache
checkpoints it every minute under `<cachedir>/.apt-proxy-stats`. Purging packages
preserves this directory. S3 and coordinated shared-disk instances collect in memory
unless given a dedicated volume through `statistics.dir`. Use `statistics.mode: memory`
for volatile collection or `off` to disable it. A failed periodic checkpoint leaves
the proxy serving requests and marks persistence as degraded. The proxy attempts a
final checkpoint on shutdown or listener failure and reports an error if it fails.
An abrupt exit can lose counts and in-flight transfers since the last successful checkpoint.

### Popular packages and active clients

Enable `statistics.rankings.packages` and/or `statistics.rankings.clients` and configure management API authentication. Both settings default to false. Open **Cache rankings** from the traffic page or send an authenticated GET to `/api/cache/rankings?kind=packages&sort=requests&window=24h&limit=10`. These are the default parameters. Other values are `kind=clients`, `sort=bytes`, `window=7d|30d` and `limit=1` through `20`. The API returns `Cache-Control: no-store`. When authentication is disabled the daemon skips collection and the endpoint returns 503.

A package earns one hit for a local cached GET with status 200 or 206 that wrote at least one byte. A partial write contributes the bytes delivered. Versions, architectures and mirror aliases count under the repository ID and binary package name. The parser recognizes conventional DEB, binary RPM, APK and Arch filenames. Unrecognized binary filenames increment `unattributed`. Metadata, signatures, source RPMs and dynamic or passthrough origins are excluded. A client earns one request for each completed, attributed repository, passthrough or Metalink request, including a HEAD, 304 or cancellation. Origin retries do not create additional client requests.

Each window ends at the last completed UTC hour. The report includes its exact bounds, observed seconds and separate request and byte intervals. Each hour retains up to 128 candidates per ranking and metric. Rows are ordered by the selected metric’s lower bound, with ties resolved by key. An untracked key can account for at most `error_bound` of that metric in the observed period. Zero means exact for the selected ordering. A candidate retained by the summaries can still fall outside the requested top rows. `omitted_upper_bound` bounds the selected metric for every attributed entry outside the returned list. An approximate report can be empty if all candidates were cancelled during compression. Overlapping intervals can leave the true order uncertain. Time before collection started, downtime and lost hours reduce coverage. The repository traffic report has five-minute buckets; align cutoffs before comparing reports.

Client IDs are derived from the normalized TCP peer with an instance-specific HMAC-SHA-256 key and truncated to 128 bits. Clients sharing a NAT address may share a row. Set `statistics.rankings.client_source: trusted_proxy` to use `security.trusted_proxies`: the immediate peer must be trusted and the first untrusted address from the right identifies the client. A missing, invalid, oversized (over 32 addresses or 4 KiB of field values) or entirely trusted chain from a trusted peer counts as unattributed. Identifiers can be linked within one key's lifetime. Rankings store no IP address, request URL or client-to-package association. Access logs and traces may independently record peer addresses. Use HTTPS for remote access to the management API to protect the report and API key in transit.

Disk history uses the private `rankings` subdirectory of the instance’s statistics directory, with a 64 MiB file budget including checkpoint replacements. It retains 720 completed hours and the current hour.

Checkpoints run every minute and on graceful shutdown. Both rankings use one cutoff per checkpoint. When both boards record the same hour, the proxy first commits a private recovery record for that hour. A restart finishes the two absolute-value replacements before restoring counts or clearing client history. Work recorded after the last committed cutoff can be lost on an abrupt exit.

Memory mode uses a new client key on each start. Switching to memory clears the previous on-disk client identity in the configured directory. Equivalent trusted CIDR sets preserve the client key. Changing the effective trust policy, removing the key or disabling the client ranking starts a new client history. For an existing key from a pre-release build, start once with the original CIDR list before rewriting it. Older files contain only a policy digest. Disabling a board removes its local history on startup. With statistics or management authentication off, both boards are disabled. Memory-only observations last for the lifetime of the process. Treat the key and any backups as private.

To compare one known address with an ID, run the first command on the proxy host as the proxy’s OS account. Enter the address on standard input, then send EOF. To erase the saved client history and key, stop the instance and run the second command as the same OS account. Set the directory to the existing ranking directory. Package rankings and repository totals are preserved by the erasure command.

```sh
apt-proxy rankings identify --dir /var/lib/apt-proxy/traffic/rankings
apt-proxy rankings clear-clients --dir /var/lib/apt-proxy/traffic/rankings
```

### Metrics

The `/metrics` endpoint exposes Prometheus metrics. Key metrics and suggested alerts:

| Metric / area | Description | Suggested alert |
|---------------|-------------|-----------------|
| `apt_proxy_cache_hits_total` / `apt_proxy_cache_misses_total` | Cache hits and misses | Hit ratio drops sharply |
| `apt_proxy_cache_size_bytes` / `apt_proxy_cache_items` | Current cache footprint | Cache size near `--cache-max-size` limit |
| `apt_proxy_cache_evictions_total` | LRU evictions due to size limit | Sustained eviction rate (cache too small) |
| `apt_proxy_cache_cleanup_duration_seconds` | Periodic cleanup duration | Cleanup taking too long |
| `apt_proxy_cache_upstream_request_duration_seconds{method,status}` | Upstream request latency by method/status | P99 above threshold |
| `apt_proxy_cache_upstream_errors_total` | Upstream fetch errors | Error rate spike |
| Health (`/healthz`, `/readyz`) | Service and dependency health | Probes failing |

Exact labels and additional series are emitted by the underlying [httpcache-kit](https://github.com/soulteary/httpcache-kit); scrape `/metrics` to enumerate them.

### Logging

Logging is structured (JSON or console) and configured purely via environment variables:

- `APT_PROXY_LOG_LEVEL` — `debug` / `info` / `warn` / `error` (default `info`). `LOG_LEVEL` is honored as a legacy fallback.
- `APT_PROXY_LOG_FORMAT` — `json` / `console` / `auto` (default `auto`, picks `console` when stdout is a TTY). `LOG_FORMAT` is honored as a legacy fallback.
- `--debug` / `APT_PROXY_DEBUG=true` forces `debug` level **and** dumps request headers and bodies into access logs — use only for troubleshooting.

Each request log carries `request_id`, `cache` (`HIT`/`MISS`/`SKIP`/empty), and the response `size`. The probe paths `/healthz`, `/livez`, and `/readyz` are excluded from access logs to keep them quiet.

### Distributed Tracing (OpenTelemetry)

Set `OTEL_EXPORTER_OTLP_ENDPOINT` to your OTLP collector (e.g. `http://otel-collector:4317`) to enable OpenTelemetry tracing. The exporter is wired up automatically; spans are flushed during graceful shutdown. Tracing is disabled when the variable is unset.
