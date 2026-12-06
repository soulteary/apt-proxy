# 运维与管理

[项目首页](../README_CN.md) · [English](operations.md)

## 状态界面

`/` 接口提供状态页面，界面示例：

![APT Proxy 状态页面](../.github/assets/apt-proxy-webui-preview.jpg)

## API 端点

APT Proxy 提供 REST API 端点用于监控和管理：

### 健康检查与监控

| 端点 | 描述 |
|------|------|
| `GET /healthz` | 综合健康检查（缓存与依赖） |
| `GET /livez` | Kubernetes 存活探针（轻量、不依赖外部组件） |
| `GET /readyz` | Kubernetes 就绪探针（当前与 `/healthz` 共用同一聚合器） |
| `GET /version` | 版本信息（每个响应也会带 `X-Version` 头） |
| `GET /metrics` | Prometheus 指标 |
| `ALL /_/ping`、`ALL /_/ping/*` | 极简可达性探测，固定返回 `pong` |
| `GET /` | 内部状态页面（HTML），展示路由、镜像与缓存统计 |

### 缓存管理（受保护）

| 端点 | 方法 | 描述 |
|------|------|------|
| `/api/cache/stats` | GET | 缓存统计（大小、命中率、条目数） |
| `/api/cache/traffic` | GET | 按时段和仓库统计流量与缓存命中情况 |
| `/api/cache/rankings` | GET | 按已结束的 UTC 小时查询包榜或客户端榜，须管理鉴权 |
| `/api/cache/purge` | POST | 清除所有缓存 |
| `/api/cache/cleanup` | POST | 移除过期缓存条目 |

### 镜像管理（受保护）

| 端点 | 方法 | 描述 |
|------|------|------|
| `/api/mirrors/refresh` | POST | 重载发行版/镜像配置（distributions.yaml）并刷新镜像 |
| `/api/mirrors/status` | GET | 查看进程内的运行时镜像健康状态与选择结果 |

### API 认证

配置 API 密钥并启用认证后，所有 `/api/*` 端点都需要认证。设置 `--api-key`（或 `APT_PROXY_API_KEY`）会隐式启用鉴权，除非显式传入 `--enable-api-auth=false`。如果启用认证但没有配置非空密钥，程序会将其视为无效配置并拒绝启动。

认证关闭时，只读的 `/api/cache/stats` 与 `/api/mirrors/status` 仍可访问；`purge`、`cleanup` 和镜像 `refresh` 等修改类接口默认关闭并返回 HTTP 503，避免未认证的网络监听端口修改代理状态。可通过以下方式提供 API 密钥：

1. **X-API-Key Header**（推荐）：
   ```bash
   curl -H "X-API-Key: your-api-key" http://localhost:3142/api/cache/stats
   ```

2. **Authorization Bearer Token**：
   ```bash
   curl -H "Authorization: Bearer your-api-key" http://localhost:3142/api/cache/stats
   ```

### API 限流

所有 `/api/*` 端点都受**按 IP 限流**保护。默认配额是 **每 IP 每分钟 60 次**（1 分钟滑动窗口）；通过 `--api-rate-limit=0` 可关闭限流。当超出限制时，服务返回 HTTP `429 Too Many Requests`，错误码为 `ErrRateLimited`。

默认情况下客户端 IP 取自 `RemoteAddr`。如部署在 nginx、ALB 或云负载均衡之后，需要解析 `X-Forwarded-For` 时，请用 `--trusted-proxies=10.0.0.0/8,192.168.0.0/16`（或 `APT_PROXY_TRUSTED_PROXIES`）指定**受信任代理 CIDR 列表**。只有来源匹配该列表的请求才会解析 `X-Forwarded-For`，否则忽略以防伪造。

### 响应头

服务在所有响应上自动追加以下头：

- `X-Version`、`X-Build-*` — 版本与构建元信息（也可在 `GET /version` 查询）。
- 标准安全响应头（如 `X-Content-Type-Options`、`X-Frame-Options`、`Referrer-Policy`，启用 TLS 时还有 `Strict-Transport-Security`）。
- 代理响应附带 `X-Cache: HIT`/`MISS`/`SKIP`，用于访问日志按命中类型分类。
- 预算控制的可缓存 GET 可附带 `X-Cache-Staging` HTTP trailer：`ADMITTED` 表示响应暂存准入，`SKIP` 表示暂存被跳过。标识为 Debian APT-HTTP 的 HTTP/1.x 客户端可能在收到最后一个数据块后停止读取，因此代理对这类客户端省略该诊断字段。缓存准入和写入仍按相同规则处理。必须读完整响应体才能看到 trailer；`ADMITTED` 不承诺异步缓存已提交。HEAD、HTTP/1.0 等不支持该 trailer 的情况跳过预算控制的发布。
- 开启 `cache.defer_fixed_stage_close` 后，符合条件的定长 HTTP/1.1 下载可以返回 `PENDING`。客户端已收完响应，后台仍在关闭或发布暂存文件。此时发生的存储错误会阻止缓存发布。Debian APT HTTP/1.x 客户端仍省略该诊断尾标。

**示例：获取缓存统计（带认证）**

```bash
curl -H "X-API-Key: your-api-key" http://localhost:3142/api/cache/stats
```

响应：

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

## 热重载

APT Proxy 仅支持对**发行版与镜像配置**（含 `distributions.yaml`）热重载，无需重启。**主配置**（如 `apt-proxy.yaml`：服务 host/port、缓存限制、TLS、安全、API Key 等）**不会**热重载，修改后需重启进程。

重载发行版与镜像：

```bash
# 发送 SIGHUP 信号重载配置并刷新镜像
kill -HUP $(pgrep apt-proxy)
```

或启用 API 认证，并使用已配置的密钥调用 API（认证关闭时，修改类接口返回 503）：

```bash
curl -X POST -H "X-API-Key: YOUR_API_KEY" \
  http://localhost:3142/api/mirrors/refresh
```

两种方式效果等价：都会重载 `distributions.yaml` 并重新选择镜像。已固定镜像的发行版不会重新选优；关闭镜像选优（`--mirror-election=false`）时不探测任何镜像。SIGHUP 信号会被防抖（约 500ms 内的连续信号合并）并排队（重载进行中最多再调度一次），可以放心从脚本批量发送。

重载不会中断服务。镜像重新选举受网络影响、耗时可能较长，在整个窗口期内请求仍由重载前的配置响应；新的发行版及其镜像会在选举完成后**一并**生效，而不是分两步。在此之前，本次重载新增的发行版只是暂不可路由，而不会匹配到一条镜像尚未就绪的规则。

## 可观测性

### 仓库流量统计

从首页进入 **Cache traffic**，或查询 `GET /api/cache/traffic?window=7d`。
可选窗口为 `24h`（默认）、`7d` 和 `30d`，截止到最近结束的 UTC 五分钟区间。
报表给出每个仓库及全局的合计、实际覆盖时长和采集缺口，沿用管理 API 的鉴权与限流。

回源量累计代理实际读到的 HTTP 响应正文，包括本次请求触发的重试、重定向和镜像验证。
HTTP 传输层自动协商 gzip 时，按解压后读到的字节计数。客户端显式请求 gzip 且上游返回
gzip 时，按压缩后的字节计数。
下发量累计代理写给客户端的正文。Range 只计返回的字节，HEAD 和 304 只增加请求数。
上游按每次读取结束的时间入账，下游按客户端请求结束的时间入账。
后台镜像测速、存储后端读写和离线快照命令均排除。

每个仓库请求按最终响应只计一次。主动绕过缓存归入 `SKIP`，缺少本地缓存判定的请求归入
`OTHER`。请求命中率和字节命中率都按 `HIT / (HIT + MISS)` 计算，合计包含四类。
按路由配置的仓库 ID 分组，白名单透传来源和动态 Metalink 来源各自汇总。

历史数据按实例保存。普通磁盘部署默认每分钟写入 `<cachedir>/.apt-proxy-stats`，
清理软件包缓存时保留历史。S3 和协调共享磁盘默认使用内存；为实例配置独占的
`statistics.dir` 后可跨重启恢复。也可用 `statistics.mode: memory` 仅保存在内存，
或用 `off` 关闭采集。定期写盘失败时代理继续服务，页面会标明状态。代理关闭或监听器出错时
会尝试最后一次写盘，写入失败会返回错误。进程被强制终止时，可能丢失上次成功落盘后的计数和未完成的传输。

### 热门缓存包与活跃客户端

启用管理 API 鉴权后，可分别开启 `statistics.rankings.packages` 和 `statistics.rankings.clients`，两者默认关闭。从流量页进入 **Cache rankings**，或带管理凭据请求 `GET /api/cache/rankings?kind=packages&sort=requests&window=24h&limit=10`。示例中的值均为默认值，也支持 `kind=clients`、`sort=bytes`、`window=7d|30d` 和 1 至 20 行。接口响应设为 `no-store`。关闭管理鉴权时不采集排名，接口返回 503。

包榜只计最终从本地缓存下发、状态为 200 或 206 且实际写出正文的 GET。传输中断时计已写出的字节。同一仓库的不同版本、架构和镜像别名按二进制包名合并。支持常规 DEB、二进制 RPM、APK 和 Arch 文件名。疑似二进制包但名称无法解析时，增加未归属次数。索引、签名、源码 RPM、透传和动态来源不进包榜。客户端榜按已归属的仓库、透传和 Metalink 请求各计一次，包括 HEAD、304 和取消请求。回源重试不增加客户端次数。

窗口截至最近结束的 UTC 整点，页面显示起止时间、实际覆盖时长和缺失时长。每个小时、每个榜单的次数和字节指标各保留最多 128 个候选。按所选指标的下界降序，同值按键名升序。`error_bound` 是观测时段内未记录候选在所选指标上的上限，为零表示所选指标排序精确。摘要保留的键也可能排在请求的行数以外；`omitted_upper_bound` 给出所有未显示的已归属条目在所选指标上的上界。有流量但所有候选在压缩时抵消，也可能返回空榜。区间重叠时，真实次序可能不同。首次启用前、停机或历史文件缺失的时段会降低覆盖率。与五分钟仓库流量报表对账时请先对齐截止时间。

客户端假名使用实例独立密钥，对规范化的 TCP 对端地址计算 HMAC-SHA-256，取前 128 位。共用 NAT 地址的客户端可能合并为一行。启用 `statistics.rankings.client_source: trusted_proxy` 后，只有直接对端在 `security.trusted_proxies` 中时才采用转发链，从右向左取首个非受信地址。受信对端缺少转发头、链畸形、超过 32 个地址或字段值总计超过 4 KiB、或链中全部为受信代理时，只增加未归属次数。同一密钥时期的标识可关联。排名不保存原始 IP、请求 URL 或客户端到包的映射。现有访问日志和追踪仍可能独立记录对端 IP。远程访问管理 API 时使用 HTTPS，可保护传输中的报表和 API 密钥。

磁盘模式使用实例统计目录下的私有 `rankings` 子目录，最多保留 720 个已结束小时和当前小时。排名文件总额上限为 64 MiB，含恢复记录及临时替换文件。

每分钟及正常退出时，两榜按同一时刻取快照。当同一小时有两张分片时，代理先提交私有恢复记录，再替换两张分片。重启时先完成已提交的替换，再加载计数或清除客户端历史。异常退出可能丢失上一次已提交截点之后的观测。

内存模式每次启动都生成新的客户端密钥；切入内存模式会清除所配置目录中原有的磁盘客户端身份。等价的可信 CIDR 集合沿用原密钥。实际信任范围改变、移除密钥或停用客户端榜时，客户端历史重新开始。若使用过本功能的预发布版本，先用原 CIDR 配置启动一次，再改写等价网段；旧密钥文件只保存策略摘要。停用某个榜单会在启动时清除该榜的磁盘历史。关闭统计或管理鉴权会同时停用两榜。内存模式期间的观测随进程结束而释放。密钥和备份应限制访问。

在本机以运行代理并拥有排名目录的系统账号执行第一条命令，从标准输入键入一个已知地址并发送 EOF，可核对其标识。需要清除磁盘中的客户端历史和密钥时，先停止实例，再以同一系统账号运行第二条命令。请将示例目录替换为该实例的排名目录。单独清除客户端会保留包榜及仓库流量总表。

```sh
apt-proxy rankings identify --dir /var/lib/apt-proxy/traffic/rankings
apt-proxy rankings clear-clients --dir /var/lib/apt-proxy/traffic/rankings
```

### 指标

`/metrics` 端点暴露 Prometheus 指标。主要指标与建议告警：

| 指标 / 范围 | 说明 | 建议告警 |
|------------|------|----------|
| `apt_proxy_cache_hits_total` / `apt_proxy_cache_misses_total` | 缓存命中与未命中 | 命中率骤降 |
| `apt_proxy_cache_size_bytes` / `apt_proxy_cache_items` | 当前缓存容量 / 条目数 | 接近 `--cache-max-size` 上限 |
| `apt_proxy_cache_evictions_total` | 因容量限制触发的 LRU 驱逐数 | 持续高频驱逐（缓存过小） |
| `apt_proxy_cache_cleanup_duration_seconds` | 周期清理耗时 | 清理耗时过长 |
| `apt_proxy_cache_upstream_request_duration_seconds{method,status}` | 上游请求耗时（按 method/status） | P99 超阈值 |
| `apt_proxy_cache_upstream_errors_total` | 上游获取错误数 | 错误率突增 |
| 健康检查（`/healthz`、`/readyz`） | 服务与依赖健康 | 探针失败 |

具体的标签集合与额外序列由依赖库 [httpcache-kit](https://github.com/soulteary/httpcache-kit) 暴露；可直接抓取 `/metrics` 查看完整列表。

### 日志

日志为结构化（JSON 或 console），仅通过环境变量配置：

- `APT_PROXY_LOG_LEVEL` — `debug` / `info` / `warn` / `error`（默认 `info`）。`LOG_LEVEL` 作为旧版别名兜底。
- `APT_PROXY_LOG_FORMAT` — `json` / `console` / `auto`（默认 `auto`，stdout 是 TTY 时使用 `console`）。`LOG_FORMAT` 作为旧版别名兜底。
- `--debug` / `APT_PROXY_DEBUG=true` 强制 `debug` 级别，**并**会把请求 header 与 body 打入访问日志，仅排障时使用。

每条请求日志都带有 `request_id`、`cache`（`HIT`/`MISS`/`SKIP`/空）以及响应 `size`。`/healthz`、`/livez`、`/readyz` 这三个探针路径默认从访问日志中跳过，避免噪音。

### 分布式追踪（OpenTelemetry）

设置 `OTEL_EXPORTER_OTLP_ENDPOINT` 指向 OTLP 收集器（如 `http://otel-collector:4317`），即可启用 OpenTelemetry 追踪。导出器会自动接入；优雅退出时 spans 会被 flush。未设置时不启用追踪。
