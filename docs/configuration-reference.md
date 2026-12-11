# Configuration reference

[Project README](../README.md) · [中文](configuration-reference.zh-CN.md)

## Configuration Options

View all available options:

```bash
./apt-proxy -h
```

**Available options:** the tables below list flags and environment equivalents.
YAML also exposes policies without CLI flags; see the YAML section and the
[annotated template](../examples/config-template/apt-proxy.yaml).

| Option | Description | Default |
|--------|-------------|---------|
| `-host` | Network interface to bind to | `0.0.0.0` |
| `-port` | Port to listen on | `3142` |
| `-mode` | Distributions to serve: `all`, or a comma-separated list of distribution IDs (see [Mode](#mode)) | `all` |
| `-cachedir` | Directory to store cached packages | `./.aptcache` |
| `-statistics-mode` | Repository traffic history (`auto`, `memory`, `off`) | `auto` |
| `-statistics-dir` | Instance-local history directory. See [repository traffic](operations.md#repository-traffic). | Automatic |
| `-ranking-packages` | Rank cached package hits (requires management authentication) | `false` |
| `-ranking-clients` | Rank pseudonymous clients (requires management authentication) | `false` |
| `-ranking-client-source` | Client address source (`peer` or `trusted_proxy`) | `peer` |
| `-ubuntu` | Ubuntu mirror URL or shortcut | (auto-select) |
| `-ubuntu-ports` | Ubuntu Ports mirror URL or shortcut | (auto-select) |
| `-debian` | Debian mirror URL or shortcut | (auto-select) |
| `-debian-security` | Dedicated Debian Security mirror URL or shortcut | (derived from `-debian`) |
| `-centos` | CentOS mirror URL or shortcut | (auto-select) |
| `-alpine` | Alpine mirror URL or shortcut | (auto-select) |
| `-mirror-election` | Elect the fastest mirror for each distribution without a mirror option; `false` uses its official address and probes nothing (see [mirror selection](repository-configuration.md#custom-mirror-selection)) | `true` |
| `-distributions-config` | Path to distributions/mirrors YAML (distributions.yaml) | (optional) |
| `-passthrough` | Comma-separated third-party origins to fetch and cache unrewritten | (empty) |
| `-passthrough-follow-redirects` | Follow redirects from passthrough origins, including to public hosts outside the allowlist | `true` |
| `-official-https-markers` | Accept anonymous HTTPS markers for official Debian archives when Debian is enabled | `true` |
| `-cache-max-size` | Maximum cache size in GB (0 to disable) | `10` |
| `-cache-ttl` | Cache TTL in hours (0 to disable) | `168` (7 days) |
| `-cache-cleanup-interval` | Cache cleanup interval in minutes (0 to disable) | `60` |
| `-tls` | Enable TLS/HTTPS (requires `-tls-cert` and `-tls-key`) | `false` |
| `-tls-cert` | Path to TLS certificate file | |
| `-tls-key` | Path to TLS private key file | |
| `-api-key` | API key for protected endpoints (auto-enables auth when set) | |
| `-enable-api-auth` | Explicitly enable/disable API authentication middleware | `false` (auto `true` when `-api-key` is set) |
| `-api-rate-limit` | API requests per IP per minute (`0` to disable) | `60` |
| `-trusted-proxies` | Comma-separated CIDRs whose `X-Forwarded-For` is honored by rate limiter and auth | |
| `-upstream-keep-alive` | Enable HTTP keep-alive to upstream mirrors | `true` |
| `-storage-backend` | Cache storage backend: `disk` or `s3` (see [S3 Storage Backend](cache-storage.md#s3-storage-backend)) | `disk` |
| `-s3-endpoint` | S3 endpoint host[:port] (required when backend is `s3`) | |
| `-s3-region` | S3 region (required for AWS S3, ignored by most MinIO services) | |
| `-s3-bucket` | S3 bucket name (must already exist) | |
| `-s3-prefix` | S3 object key prefix | `apt-proxy/` |
| `-s3-access-key` / `-s3-secret-key` | S3 IAM credentials | |
| `-s3-session-token` | Optional STS session token | |
| `-s3-use-ssl` | Use HTTPS to talk to the S3 endpoint | `true` |
| `-s3-use-path-style` | Force path-style URLs (needed for MinIO/Ceph) | `false` |
| `-s3-inline-max-mb` | In-memory write threshold in MiB before spilling to TempDir | `32` |
| `-s3-temp-dir` | Directory for spilled writes (default `os.TempDir()`) | |
| `-config` | Path to YAML configuration file | |
| `-debug` | Enable verbose debug logging (also dumps request headers/body to logs) | `false` |

A mirror option (`-ubuntu`, `-ubuntu-ports`, `-debian`, `-centos`, `-alpine`)
pins the mirror of its distribution and disables election for it. "Auto-select"
is the mirror election, or with `-mirror-election=false` the official address.

**Example with Custom Configuration:**

```bash
./apt-proxy \
  --host=0.0.0.0 \
  --port=3142 \
  --cachedir=/var/cache/apt-proxy \
  --mode=ubuntu \
  --ubuntu=cn:tsinghua \
  --cache-max-size=20 \
  --debug
```

### Environment Variables

Every CLI flag has an equivalent environment variable. Plus a few extras for logging and tracing.

**Server / Mode**

| Variable | Equivalent flag | Description |
|----------|-----------------|-------------|
| `APT_PROXY_HOST` | `-host` | Network interface to bind to |
| `APT_PROXY_PORT` | `-port` | Port to listen on |
| `APT_PROXY_MODE` | `-mode` | Distributions to serve: `all`, or a comma-separated list of distribution IDs (see [Mode](#mode)) |
| `APT_PROXY_DEBUG` | `-debug` | Enable verbose debug logging |
| `APT_PROXY_UBUNTU` | `-ubuntu` | Ubuntu mirror URL or shortcut |
| `APT_PROXY_UBUNTU_PORTS` | `-ubuntu-ports` | Ubuntu Ports mirror URL or shortcut |
| `APT_PROXY_DEBIAN` | `-debian` | Debian mirror URL or shortcut |
| `APT_PROXY_DEBIAN_SECURITY` | `-debian-security` | Dedicated Debian Security mirror URL or shortcut |
| `APT_PROXY_CENTOS` | `-centos` | CentOS mirror URL or shortcut |
| `APT_PROXY_ALPINE` | `-alpine` | Alpine mirror URL or shortcut |
| `APT_PROXY_MIRROR_ELECTION` | `-mirror-election` | Mirror election, `true` or `false` |
| `APT_PROXY_UPSTREAM_KEEP_ALIVE` | `-upstream-keep-alive` | HTTP keep-alive to upstream mirrors |

**Cache**

| Variable | Equivalent flag | Description |
|----------|-----------------|-------------|
| `APT_PROXY_CACHEDIR` | `-cachedir` | Cache directory |
| `APT_PROXY_STATISTICS_MODE` | `-statistics-mode` | YAML setting `statistics.mode` |
| `APT_PROXY_STATISTICS_DIR` | `-statistics-dir` | YAML setting `statistics.dir` |
| `APT_PROXY_RANKING_PACKAGES` | `-ranking-packages` | YAML setting `statistics.rankings.packages` |
| `APT_PROXY_RANKING_CLIENTS` | `-ranking-clients` | YAML setting `statistics.rankings.clients` |
| `APT_PROXY_RANKING_CLIENT_SOURCE` | `-ranking-client-source` | YAML setting `statistics.rankings.client_source` |
| `APT_PROXY_CACHE_MAX_SIZE` | `-cache-max-size` | Maximum cache size in GB (`0` disables) |
| `APT_PROXY_CACHE_TTL` | `-cache-ttl` | Cache TTL in hours (`0` disables) |
| `APT_PROXY_CACHE_CLEANUP_INTERVAL` | `-cache-cleanup-interval` | Cache cleanup interval in minutes (`0` disables) |

**TLS**

| Variable | Equivalent flag | Description |
|----------|-----------------|-------------|
| `APT_PROXY_TLS_ENABLED` | `-tls` | Enable TLS/HTTPS |
| `APT_PROXY_TLS_CERT` | `-tls-cert` | Path to TLS certificate |
| `APT_PROXY_TLS_KEY` | `-tls-key` | Path to TLS private key |

**Security (API)**

| Variable | Equivalent flag | Description |
|----------|-----------------|-------------|
| `APT_PROXY_API_KEY` | `-api-key` | API key for protected endpoints |
| `APT_PROXY_ENABLE_API_AUTH` | `-enable-api-auth` | Explicit toggle for API auth middleware |
| `APT_PROXY_API_RATE_LIMIT_PER_MINUTE` | `-api-rate-limit` | API requests per IP per minute (`0` disables) |
| `APT_PROXY_TRUSTED_PROXIES` | `-trusted-proxies` | Comma-separated trusted proxy CIDRs |

**Upstream Network** (standard variables, no equivalent flag)

| Variable | Description |
|----------|-------------|
| `HTTP_PROXY` / `http_proxy` | Forward proxy for `http://` requests to mirrors |
| `HTTPS_PROXY` / `https_proxy` | Forward proxy for `https://` requests to mirrors (`socks5h://` accepted) |
| `NO_PROXY` / `no_proxy` | Hosts, domain suffixes and CIDRs that bypass the forward proxy |

**Storage Backend**

| Variable | Equivalent flag | Description |
|----------|-----------------|-------------|
| `APT_PROXY_STORAGE_BACKEND` | `-storage-backend` | `disk` (default) or `s3` |
| `APT_PROXY_S3_ENDPOINT` | `-s3-endpoint` | S3 endpoint host[:port] |
| `APT_PROXY_S3_REGION` | `-s3-region` | S3 region |
| `APT_PROXY_S3_BUCKET` | `-s3-bucket` | S3 bucket name |
| `APT_PROXY_S3_PREFIX` | `-s3-prefix` | S3 object key prefix |
| `APT_PROXY_S3_ACCESS_KEY` | `-s3-access-key` | S3 access key ID |
| `APT_PROXY_S3_SECRET_KEY` | `-s3-secret-key` | S3 secret access key |
| `APT_PROXY_S3_SESSION_TOKEN` | `-s3-session-token` | Optional STS session token |
| `APT_PROXY_S3_USE_SSL` | `-s3-use-ssl` | Use HTTPS to talk to the S3 endpoint |
| `APT_PROXY_S3_USE_PATH_STYLE` | `-s3-use-path-style` | Force path-style URLs |
| `APT_PROXY_S3_INLINE_MAX_MB` | `-s3-inline-max-mb` | Memory write threshold in MiB before spilling |
| `APT_PROXY_S3_TEMP_DIR` | `-s3-temp-dir` | Directory for spilled writes |

**Configuration files**

| Variable | Equivalent flag | Description |
|----------|-----------------|-------------|
| `APT_PROXY_CONFIG_FILE` | `-config` | Path to `apt-proxy.yaml` |
| `APT_PROXY_DISTRIBUTIONS_CONFIG` | `-distributions-config` | Path to `distributions.yaml` |
| `APT_PROXY_PASSTHROUGH` | `-passthrough` | Allowlisted third-party origins |
| `APT_PROXY_PASSTHROUGH_FOLLOW_REDIRECTS` | `-passthrough-follow-redirects` | Follow redirects from passthrough origins |
| `APT_PROXY_OFFICIAL_HTTPS_MARKERS` | `-official-https-markers` | Enable official Debian HTTPS markers |

**Logging & Tracing** (no CLI equivalent)

| Variable | Description |
|----------|-------------|
| `APT_PROXY_LOG_LEVEL` | Log level: `debug` / `info` / `warn` / `error`. `--debug` forces `debug`. |
| `APT_PROXY_LOG_FORMAT` | Log format: `json` / `console` / `auto` (auto-detects based on TTY). |
| `LOG_LEVEL` | Legacy alias; only used when `APT_PROXY_LOG_LEVEL` is unset. |
| `LOG_FORMAT` | Legacy alias; only used when `APT_PROXY_LOG_FORMAT` is unset. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | When set, enables OpenTelemetry tracing and exports spans via OTLP to this endpoint. Spans are flushed on graceful shutdown. |

**Configuration Priority:** CLI flags > Environment variables > Config file > Default values

### YAML Configuration File

APT Proxy supports YAML configuration files for more complex setups. Create a file named `apt-proxy.yaml`:

```yaml
server:
  host: 0.0.0.0
  port: 3142
  debug: false

cache:
  dir: /var/cache/apt-proxy
  max_size_gb: 20
  ttl_hours: 168
  cleanup_interval_min: 60
  integrity: sha256          # default; optional none, see cache integrity
  verified_snapshots: false   # native disk, 8 MiB/object and 32 MiB total
  vary_metadata_lookup: false # verify the selected variant before delivery
  direct_stage: false         # publish an eligible single-instance disk download from its temporary file
  defer_unknown_sha256: false # with direct_stage, verify ordinary unknown-length files during delivery
  defer_fixed_stage_close: false # with direct_stage, let fixed-length HTTP/1.1 downloads finish before file close

# YAML-only shared download/copy budget; zero selects the defaults.
resources:
  max_object_mb: 1024
  total_temp_mb: 4096
  max_active_downloads: 32
  min_free_mb: 128
  disk_probe_batch_kib: 0    # 0 checks every disk write; 1–4096 KiB batches probes for up to 100 ms
  prioritize_final_disk_probe: false # Alternate final and ordinary staging writes on the strict disk probe

# YAML-only download bounds; zero selects these defaults, not unlimited values.
download:
  max_spool_mb: 1024        # per unknown-length response, MiB
  total_spool_mb: 4096      # shared unknown-length spool budget, MiB
  timeout_seconds: 1200     # total upstream fetch time

# Optional: switch the cache to an S3-compatible object store.
# When backend is "disk" (the default) only the cache.dir field above matters.
storage:
  backend: disk        # "disk" (default) or "s3"
  s3:
    endpoint: ""
    region: ""
    bucket: ""
    prefix: apt-proxy/
    access_key: ""
    secret_key: ""
    use_ssl: true
    use_path_style: false
    inline_max_mb: 32
    temp_dir: ""

mirrors:
  ubuntu: cn:tsinghua
  ubuntu_ports: ""
  debian: cn:ustc
  debian_security: https://mirrors.ustc.edu.cn/debian-security/
  centos: ""
  alpine: ""
  election: true       # false: distributions without a mirror above use their official address

tls:
  enabled: false
  cert_file: /etc/ssl/certs/apt-proxy.crt
  key_file: /etc/ssl/private/apt-proxy.key

security:
  download_allow_cidrs: []             # connection-peer ACL, YAML-only
  download_deny_cidrs: []              # deny takes precedence; empty lists allow all
  api_key: ${APT_PROXY_API_KEY}        # supports ${VAR} and ${VAR:-default} expansion
  enable_api_auth: true
  api_rate_limit_per_minute: 60        # 0 disables; default 60
  trusted_proxies:                     # CIDRs whose X-Forwarded-For is trusted
    - 10.0.0.0/8
    - 192.168.0.0/16

mode: all                              # or distribution IDs, e.g. [debian, proxmox-pbs-client]

# Optional repository connection policy (YAML-only; restart after changes).
# Lists must be empty while disabled. Enabling this ignores environment proxies.
upstream_access:
  enabled: false
  allowed_hosts: []
  allowed_ports: []       # empty means 80/443 when enabled
  allow_cidrs: []         # explicit trusted private-network exceptions

# Upstream transport
upstream_keep_alive: true

# Third-party origins, and whether apt-proxy follows their redirects
# passthrough:
#   - https://pkgs.k8s.io
passthrough_follow_redirects: true
official_https_markers: true

# Optional: external distributions/mirrors config (hot-reloadable)
distributions_config: ./config/distributions.yaml
```

**Environment variable expansion in YAML:** values support `${VAR}` and `${VAR:-default}` forms. Bare `$VAR` is **not** expanded. A `${VAR}` whose variable is unset stops startup with an error that names the variable; its literal text is never used as the value. Write `${VAR:-default}`, or `${VAR:-}` for an empty value, when the variable is optional. References that appear only in YAML comments are ignored.

**Strict parsing:** the file must be a single YAML document that uses the documented field names. Unknown fields, such as `download_allow_cidr` instead of `download_allow_cidrs`, are rejected with a line number and field name rather than ignored. An empty file is valid and selects the defaults. Anchors and merges within recognized fields are supported; extra top-level anchor-helper keys are not.

**Note:** the cache section uses the human-friendly fields shown above (`dir`, `max_size_gb`, `ttl_hours`, `cleanup_interval_min`, `integrity`, `verified_snapshots`, `vary_metadata_lookup`, `direct_stage`, `defer_unknown_sha256`, `defer_fixed_stage_close`); the raw byte/duration fields (`max_size`, `ttl`, `cleanup_interval`) are internal representations and are **not** read from YAML.

For the three cache size/TTL/cleanup fields, omitted or nonpositive YAML values
retain the normal defaults (10 GiB, 168 hours and 60 minutes). Explicit CLI or
environment values of `0` disable the corresponding backend control. This
differs from the YAML-only `download`/`resources` limits, where `0` always selects
a bounded default.

Omitted `security.api_rate_limit_per_minute`, `storage.s3.use_ssl` and
`mirrors.election` keep the defaults of their flags (`60`, `true` and `true`); an
explicit `0` or `false` in YAML is honored. An empty `-api-key` or `APT_PROXY_API_KEY` neither replaces
`security.api_key` nor turns off authentication that the file enables; use
`-enable-api-auth=false` or `APT_PROXY_ENABLE_API_AUTH=false` for that.

An environment variable that is set to an empty value carries no value for a
boolean, numeric or `mode` option: the config file's setting, or the default,
stays in place. For example, `APT_PROXY_CACHE_MAX_SIZE=` does not turn off the
cache size limit; `APT_PROXY_CACHE_MAX_SIZE=0` does.

**Config file search paths (in order):**
1. Path specified via `-config` flag or `APT_PROXY_CONFIG_FILE` environment variable
2. `./apt-proxy.yaml` (current directory)
3. `/etc/apt-proxy/apt-proxy.yaml`
4. `~/.config/apt-proxy/apt-proxy.yaml`
5. `~/.apt-proxy.yaml`

### Mode

`mode` selects the distributions apt-proxy serves. Its value is `all`, the
default, or a set of distribution IDs: the built-in `ubuntu`, `ubuntu-ports`,
`debian`, `centos` and `alpine`, and every `id` defined in
[`distributions.yaml`](repository-configuration.md#distributions-and-mirrors-config-distributionsyaml).

| Source | Form | Example |
|--------|------|---------|
| `-mode` | comma-separated | `--mode=debian,proxmox-pbs-client` |
| `APT_PROXY_MODE` | comma-separated | `APT_PROXY_MODE=debian,proxmox-pbs-client` |
| YAML `mode` | one ID, a comma-separated value, or a list | `mode: [debian, proxmox-pbs-client]` |

- `all` serves every registered distribution, including one that a later
  reload of `distributions.yaml` adds. It cannot be combined with other
  values: `all,debian` is an error.
- IDs are compared without regard to letter case. Spaces around a value are
  ignored, an empty value is skipped and a repeated value counts once.
- The set from the source with the highest priority replaces the others as a
  whole; a flag does not add to the set in the config file. A flag or variable
  that is empty, or holds nothing but separators, counts as not set.
- The value is checked at startup, after `distributions.yaml` has been loaded.
  A value that is neither `all` nor a registered ID stops startup with an
  error that names the value and lists the registered IDs, so a misspelled ID
  is reported instead of serving a different set of distributions:

  ```text
  invalid mode: unknown distribution "debain"; accepted values are "all" and the registered distribution IDs: alpine, centos, debian, ubuntu, ubuntu-ports
  ```

  An unknown `-mode` is an error as well; it does not fall back to
  `APT_PROXY_MODE` or the config file. An ID from a `distributions.yaml` that
  was not found or was rejected is unknown too: check the
  `distributions registered` line of the startup log.
- A distribution outside the mode takes no part in request routing. Its paths
  answer `404` in every request form, no mirror is elected for it, and its
  mirror setting (`-ubuntu`, `mirrors.debian`, ...) has no effect. The startup
  log lists the distributions in effect (`distributions enabled mode=[...]`).
- `SIGHUP` and `POST /api/mirrors/refresh` reload `distributions.yaml` and
  resolve the IDs again. If the file no longer defines an enabled ID, the
  reload fails with an error that names it (the API answers `400` with code
  `CONFIG_INVALID`) and the previous routing stays in effect. `mode` itself is
  read at startup only; restart apt-proxy to change it.
