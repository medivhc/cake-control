# HTTP/JSON API（W-11 控制面 + W-14 传输/认证/CLI + W-15 可观测性 + W-16 健康检查 + W-17 数据生命周期 + W-18 远程 mTLS + W-19 SSE 事件流 + W-20 传输凭证热轮换 + W-21 在线数据库迁移 + W-22 SSE 断点续传 + W-23 mTLS CRL 证书吊销）

传输、认证、幂等与错误形状以 [DESIGN.md §10](DESIGN.md#10-对外-api) 为准。
W-11 起业务端点返回真实数据或明确的 `409/422/503` 错误，不再返回
`501 server.not_implemented`。W-15 新增 `/metrics`、`/v1/metrics` 与
`/v1/stats?window=` 聚合字段，详见下方“可观测性（W-15）”；W-16 补齐
`/v1/readyz` 联合健康检查，详见“健康检查（W-16）”；W-17 接入保留清理、
备份校验端点与 `last_good.json` 只读降级，详见“数据生命周期（W-17）”；
W-18 接入远程 mTLS 与客户端证书 ACL，详见“远程 mTLS（W-18）”；W-19 接入事件 SSE 实时流与 `cakectl events --follow`，详见“事件 SSE 流（W-19）”；W-20 支持 TCP/mTLS 传输凭证 SIGHUP 原子热轮换，详见“传输凭证热轮换（W-20）”；W-21 接入显式在线前向迁移端点与 `cakectl db migrate`，详见“在线数据库迁移（W-21）”；W-22 补齐 SSE `Last-Event-ID` 断点续传，详见“事件 SSE 流（W-19）”与“SSE 断点续传（W-22）”；W-23 为 mTLS 增加可选客户端证书 CRL 吊销，详见“远程 mTLS（W-18）”与“CRL 证书吊销（W-23）”。

## 基础端点

| Method | Path | 行为 |
|---|---|---|
| GET | `/v1/healthz` | `200 {"status":"ok"}`，只表示进程存活 |
| GET | `/v1/readyz` | 联合健康检查全部通过 `200 {"status":"ready"}`；任一失败 `503 server.not_ready`（见“健康检查（W-16）”） |
| GET | `/v1/version` | `apiVersion/version/commit/proto` |
| GET | `/v1/state` | `generation/applied_generation/status/last_error/requires_restart`、active policy/revision、数据面能力 |
| GET | `/v1/links` | 当前 active revision 的链路配置与数据面能力 |

## 健康检查（W-16）

`GET /v1/readyz` 依次检查以下条件，全部通过返回 `200 {"status":"ready"}`；
任一失败返回 `503`，RFC 7807 形状保持
`type=https://cake-control.local/errors/not-ready`、`title=not ready`、`code=server.not_ready`、`instance=/v1/readyz`，
`detail` 给出首个失败原因：

- reconciler 已接线且状态为 `applied`（否则 `state=... applied=...`）；
- SQLite 就绪探针：嵌入迁移全部登记且 checksum 一致，并在
  `BEGIN IMMEDIATE` 写事务中验证可写后回滚（无持久副作用）；只读/关闭/未迁移
  数据库均失败；
- 当前 active policy 存在、可读取，并能按当前数据面能力重新编译且无 error
  诊断；
- `require_dataplane`（配置默认 `true`）开启时，数据面 registry 非空且至少
  一个数据面快照成功且 health 不是 `unavailable`；关闭时跳过本项；
- autorate 不存在连续 apply 失败或 fail-safe 关闭的链路。

## 策略

| Method | Path | 行为 |
|---|---|---|
| GET | `/v1/policies` | 列出策略（不含正文） |
| POST | `/v1/policies` | 校验并保存新 revision，`201` 返回 revision/hash/diagnostics |
| GET | `/v1/policies/{id}` | 返回最新 revision 的完整文档 |
| PUT | `/v1/policies/{id}` | 保存新 revision；`If-Match` 携带最新 revision 时做 CAS，冲突返回 `409 policy.revision_conflict` |
| GET | `/v1/policies/{id}/revisions` | 列出 revision 元数据 |
| POST | `/v1/policies/{id}/validate` | 空 body 校验最新 revision；`{"revision":N}` 校验指定 revision；带完整文档时校验该文档 |
| POST | `/v1/policies/{id}/activate` | 编译并 apply 指定/最新 revision；成功 `202`，失败按错误分类返回 `404/409/422/503` |
| POST | `/v1/policies/{id}/rollback` | 激活当前 active revision 之前最近的 revision |

`activate` 的 body 可省略，或为 `{"revision": 3}`。`If-Match` 可携带期望的
active generation；不符返回 `409`。控制器未接线时，激活只写入 `pending`
generation，并返回 warning，不伪造 `applied`。

## 可观测与运维

| Method | Path | 行为 |
|---|---|---|
| GET | `/v1/autorate` | 返回持久化的 autorate 状态；每项及顶层明确标注 `rtt_source=sojourn` |
| POST | `/v1/autorate/{link}` | `{"mode":"off\|cake-ingress\|codel\|hybrid"}` 切换模式并持久化；未接线时返回 `409 autorate.not_implemented`，不返回 501 |
| GET | `/v1/stats` | telemetry 最近快照/rollup/事件聚合；`available=false` 表示尚无样本 |
| GET | `/metrics`、`/v1/metrics` | Prometheus 文本指标（DESIGN §11.1 + `cake_control_events_total`） |
| GET | `/v1/events` | 最近事件，`?limit=` 默认 100、上限 1000；`?stream=1`（或 `Accept: text/event-stream`）进入 SSE 实时流（W-19） |
| GET | `/v1/audit` | 审计链，支持 `actor/action/object_type/object_id/since/until/limit` |
| POST | `/v1/db/backup` | `{"path":...}` 或使用 `db_path.backup-<unix>`；SQLite 在线备份并校验，返回 `schema_version/migrations/size_bytes/sha256` |
| POST | `/v1/db/verify` | `{"path":...}` 只读校验备份（integrity_check + 迁移 checksum），成功 `200`，无效 `422 backup.invalid` |
| POST | `/v1/db/migrate` | 在线幂等执行嵌入的前向迁移，返回 `schema_version/expected_schema_version/migrations/applied_migrations`（W-21） |
| POST | `/v1/dataplanes/{name}/reconnect` | `hello/describe` 重新协商并返回 capabilities |
| POST | `/v1/dataplanes/{name}/restart` | 控制面不自动重启数据面；返回 `409 dataplane.restart_requires_operator` |

## 可观测性（W-15）

- **`GET /metrics`（别名 `GET /v1/metrics`）**：
  - `200`，`Content-Type: text/plain; version=0.0.4; charset=utf-8`；
  - 输出 DESIGN §11.1 全部指标：`cake_control_build_info`、`cake_control_up`、
    `cake_control_dataplane_up`、`cake_control_apply_total{name,result}`、
    `cake_control_apply_duration_seconds`（histogram `_bucket{le}`/`_sum`/
    `_count`）、`cake_control_generation{scope}`、
    `cake_control_autorate_rate_bps`/`peak_bps`/`state`/`changes_total`、
    `cake_control_policy_rules`、`cake_control_owner_miss_total{platform}`、
    `cake_control_dns_entries{set}`、`cake_control_db_size_bytes`、
    `cake_control_api_requests_total{method,code}`；
  - 额外输出 `cake_control_events_total{kind,severity}` 事件聚合计数；
  - `apply_total` 的 `result`：`ok/rejected/conflict/unavailable/
    requires_restart/error/rollback_ok/rollback_failed`；所有指标按标签排序，
    标签值做 Prometheus 字符串转义；DB 大小在设置 `cfg.DBPath` 时读取文件。
- **`GET /v1/stats`**：
  - 响应含 `apiVersion`、`available`、`snapshot`（最近快照）、`rollups`
    （1 分钟桶增量，包括 `Bucket/Link/Tin/Bytes/Packets/Drops/ECNMarks/
    BaseDelayNS/PeakDelayNS/RateBps/Samples`）、`history`（ring 中样本数）、
    `event_count`（`Kind/Severity/Count/LastAt` 聚合数组）；
  - 可选 `?window=<正 duration>`（如 `1m`、`5m`）：只返回该时间窗内 rollup，
    并在响应中回显 `window`；缺失/非法/非正值返回
    `400 stats.invalid_window`（RFC 7807）；
  - telemetry 未接线返回 `503 server.unavailable`。
- **HTTP 计数**：server handler 外层中间件记录每个请求的 method 与实际首个
  HTTP status（含 400/404/503），写入 `cake_control_api_requests_total`；
  `PeerAllowed(nil)==false` 与 handler 单测免认证契约不变。
- **边界**：`/v1/readyz` 的联合检查已由 W-16 落地（见“健康检查（W-16）”与
  DESIGN §11.2）；minimal server 无 telemetry 时 `/metrics` 输出零值基础指标，
  `/v1/stats` 返回 `503`。

## autorate（W-12）

- 默认策略 `autorate=off`；只有显式开启或 POST 切换模式后控制器才修改速率。
- `POST /v1/autorate/{link}` 请求体 `{"mode":"off|cake-ingress|codel|hybrid"}`：
  - `200` 返回 `{"apiVersion","link","mode","rtt_source":"sojourn"}`，写入
    `autorate_state` 并追加 `autorate.mode` 事件；
  - 未知 mode `400 autorate.invalid_mode`；策略中无该链路
    `404 autorate.unknown_link`；控制器未接线 `409 autorate.not_implemented`。
- 模式语义：
  - `off`：不做任何速率修改；
  - `cake-ingress`：使用 CAKE ingress 峰值估计做容量上界/增加探测；
  - `codel`：使用延迟/丢包 CoDel 式降速与驻留；
  - `hybrid`：codel 状态机 + CAKE 峰值上界与 fallback。
- `GET /v1/autorate` 返回持久化链路状态（`link_id/mode/state/rate_bps/
  min_bps/max_bps/peak_bps/base_delay_ns/peak_delay_ns/target_ns/
  interval_ns/last_change/updated_at`）。
- **RTT 边界**：`base_delay/peak_delay/avg_delay` 来自 tun-cake 的
  enqueue→dequeue sojourn 代理，不是端到端 TCP RTT；当前无 `e2e-rtt`
  能力时，所有响应的 `rtt_source` 固定为 `sojourn`。若输入携带
  `E2EBase/E2EPeak`，控制律会融合 e2e queue，并在状态/RTT 源标注 `e2e`。
- 安全：速率钳制到 `[min_bps, max_bps]` 与 `respect_peak` 的
  `peak*15/16`；`autorate=off` 时不改速率；连续 5 次数据面 apply 失败
  自动关闭该链路 autorate（`disabled=true`），持久化 `state=fallback`
  并写 `autorate.apply_failed`/`autorate.disabled` 事件，之后等待人工处理。
- 缺少 `autorate-ingress` 能力或数据面不是 tun-cake 时返回明确的
  `ErrUnsupported` 与 `autorate.unsupported` 事件，不做假成功、不改速率。

## 分流规则（W-13）

W-13 不新增 HTTP 端点；规则在既有 `validate`/`activate` 流程中校验、编译并
随策略 revision 保存，网络 API 与认证边界不变。

- **规则全序**：按 `(priority DESC, specificity DESC, id ASC)` 排序，先匹配
  先赢；同一规则内不同维度 AND、同一维度多值 OR。specificity 由
  `internal/rules.Specificity` 与编译排序共用，避免两处公式漂移。
- **domain**：编译/校验时规范化为小写 ASCII/IDNA（非 ASCII 标签 RFC 3492
  punycode）、去掉单个末尾根点；只做标签边界后缀匹配（`example.com` 匹配
  `a.example.com`，不匹配 `notexample.com`）。无 `*`、`/`、空白或非法标签。
- **诊断**（warning 不阻断激活）：
  - `rule.duplicate_match`：归一化 match 相同且 action 不同；
  - `rule.shadowed`：被更高 priority 且 match 为超集的规则完全覆盖；
  - `rule.protocol_port_mismatch`：`protocols` 与 `ports[].proto` 无交集；
  - `domain.requires_dns_observer`：domain-only 规则且显式数据面能力未声明
    `dns-observer`。空 `Capabilities`（能力未知）保持既有零诊断契约，不告警；
    实际运行期无解析证据时跳过 domain 维度并计数 `dns_miss`。
- **降级与下发**：
  - 数据面未声明 `flow-rules`/`rules` 时，`activate` 返回 warning：编译后的
    规则仅保留在控制面，不宣称已在线执行；`fwdstack` 仍是
    `render-only`/`requires_restart`，不伪造运行期规则表热更新；
  - 平台 owner 不可用或查不到时跳过 app 维度（仅 app 的规则不命中），
    `owner_miss` 可观测，CIDR/domain/port 规则继续按优先级匹配；
  - `fwmark → tin` 使用编译时 `tin_order[fwmark-1]`；诊断/契约测试可经
    `rules.FwMarkToTin` 校验。
- **控制面内部接口**（非 HTTP）：`Controller.ObserveDNS`、
  `Controller.RulesEpoch`、`Controller.RuleMissCounts`；DNS TTL 钳制
  `[30s, 1h]`，每 set 100k / 全局 500k IP，LRU 淘汰，过期清理，NXDOMAIN
  清空绑定，映射变化推进 `rules_epoch`。

## 数据面控制协议（tun-cake）

- Unix socket `/run/tun-cake/admin.sock`，权限 `0600`；单行 JSON，最大 1 MiB；
- op：`hello` / `describe` / `apply` / `snapshot` / `subscribe` / `ping`；
- `proto=1` 冻结；不兼容变更升到 2 并由控制面拒绝；
- `apply` 携带 `generation`、`expected_generation`（0=不检查）、
  `idempotency_key`、`dry_run`、`config`；
- 幂等键重复返回上次结果；CAS 不符返回 `conflict`；
- 超时后控制面用 `describe` 对账，不盲目重试 `apply`；
- 错误码映射：`conflict/generation_conflict`→`ErrConflict`，
  `unavailable/timeout/busy/retryable`→`ErrUnavailable`，
  `unsupported/unknown_op/bad_proto`→`ErrUnsupported`，
  `requires_restart/structural_change`→`ErrRequiresRestart`。

## fwdstack（render-only）

- 只修改 `ifaces[].queue` / `queues[].queue` 受控子树，保留其余 YAML；
- 校验失败不落盘；`dry-run` 不写文件、不产生备份；
- 原子写（临时文件 + fsync + rename），保留最近 5 版 `.bak.1..5`；
- 成功返回 `requires_restart=true`，能力位仅 `config-render`，不宣称热更。

## 传输、认证与运行时配置（W-14）

- **本地端点**：`cake-control` 默认监听平台本地端点。
  - Linux/Android Unix socket 创建为 `0600`；Accept 时通过 `SO_PEERCRED`
    校验对端 UID 为服务 euid 或 root（`PeerAllowed`）。残留的失效 socket
    会被替换，仍被监听或无法探测的路径报错，不静默删除。
  - Windows 使用 `\\.\pipe\cake-control`；创建 named pipe 时附带 SDDL ACL，
    仅允许 `Administrators`、`LocalSystem` 以及服务未安装时回退的这两个组
    （服务已安装且可解析时额外允许 `NT SERVICE\cake-control`）。不引入
    `go-winio`，实现位于 `internal/pipe` + `internal/server`。
  - `PeerAllowed(nil)` 与非本地连接（TCP）恒为 `false`；handler 在 HTTP
    单测中仍可直接 `ServeHTTP`，认证在 listener/transport 层完成。
- **显式 TCP 开发模式**：未配置 TLS 时，`listen` 必须是 loopback
  （`127.0.0.1`/`localhost`/loopback IP 字面量）才通过配置校验，且
  `auth_token` 必填。`server.Listen` 用 `RequireBearer` 包装 handler：
  缺失/错误 token 返回 `401`；token 为空时无条件拒绝。非 loopback 地址在
  未启用 mTLS 时仍被配置校验拒绝（见 W-18）。
- **运行时配置**：`Config.Load` 按扩展名 `.yaml/.yml` 解析 YAML，其余按
  JSON 解析；字段名保持 snake_case。`cake-control -config` 指定文件，
  未指定且平台默认配置存在时加载默认路径。`--db/--listen/--socket/--dataplane`
  可覆盖对应字段。`tick_ms`/`apply_timeout_ms` 传入控制器后台循环与 apply
  超时；`require_dataplane`（默认 `true`）控制 `/v1/readyz` 是否要求至少一个
  数据面在线；`retention` 传入控制器保留清理任务（启动立即执行一次，之后每小时
  分批清理，字段 0 使用默认 180/30/7/90 天）；TCP/mTLS 模式下 `auth_token`
  与全部 `tls_*` 字段（含 `tls_crl_file`）可通过 SIGHUP 热轮换（见“传输凭证
  热轮换（W-20）”与“CRL 证书吊销（W-23）”）。
- **信号/服务生命周期**：
  - Linux：`SIGTERM/SIGINT` 优雅关闭（先停 HTTP server，再停后台循环、
    关闭数据面/DB）；`SIGHUP` 调用配置重载；`NOTIFY_SOCKET` 存在时在
    listener 就绪后发送 `READY=1`，重载发送 `RELOADING=1`/`READY=1`，
    关闭发送 `STOPPING=1`。`SIGHUP` 热更新 `log_level` 与 TCP/mTLS 传输凭证
    （`auth_token`/`tls_*`/`tls_allowed_clients`）；DB/端点/监听地址/传输模式/
    数据面/tick/retention/require_dataplane 变更显式返回 "require restart"，
    校验或加载失败时保持原生效配置，不伪造重载成功。
  - Windows：`svc.IsWindowsService()` 为真时通过 `svc.Run("cake-control", ...)`
    运行并响应 Stop/Shutdown；交互式控制台运行响应 `os.Interrupt`。
  - Android：`mobile.Start(dbPath)`/`mobile.Stop()` 提供嵌入式控制器
    生命周期（gomobile 只导出 string/error）；VpnService fd/`FromFD` 未接入。
- **启动后台循环**：`control.Controller.Start` 在数据面存在时先同步尝试
  reconcile pending/degraded 代际（数据面离线进入 `degraded` 不崩溃），
  随后后台按 tick 轮询 `Snapshot` 写入 telemetry，并对失败 reconcile 做
  指数退避重试；`Close` 按后台停止 → 数据面 → DB 顺序收尾。
- **数据面 registry/supervisor**：`internal/dataplane.Registry.Reconnect`
  执行 `Capabilities`（hello/describe）并发布
  `dataplane.reconnected`/`dataplane.reconnect_failed` 事件；`Supervisor`
  首次 hello 失败时按 1s→2s→…→30s 指数退避后台重连（VirtualClock 可测），
  `Stop` 取消后台重试并标记离线。server 的
  `POST /v1/dataplanes/{name}/reconnect` 走该路径，未知名字 `404`，失败 `503`。
- **在线迁移**：W-21 起 `POST /v1/db/migrate` 与 `cakectl db migrate` 可按需
  幂等执行嵌入的前向迁移（见下文“在线数据库迁移（W-21）”）；daemon 启动时
  仍会自动迁移到最新版本。`cakectl events --follow` 已在 W-19 接入 SSE
  （见下文“事件 SSE 流（W-19）”）。

## 事件 SSE 流（W-19）

- **端点**：`GET /v1/events?stream=1[&limit=N][&last_event_id=ID]`，或携带
  `Accept: text/event-stream` 且未显式 `?stream=0`。`?stream=0/false` 始终返回
  原有 JSON 形状；认证/传输（本地 socket/pipe、Bearer、mTLS）与普通端点一致。
  W-22 起支持标准 `Last-Event-ID` 请求头或 `?last_event_id=ID` 查询参数续传
  （见“SSE 断点续传（W-22）”）。
- **响应**：`200`，`Content-Type: text/event-stream`，
  `Cache-Control: no-cache`、`Connection: keep-alive`、
  `X-Accel-Buffering: no`；无 Store 时返回 `503 server.unavailable`，响应端不支持
  Flush 时返回 `500 server.streaming_unsupported`。
- **顺序与回放**：连接建立后先发送 `: connected` 注释，随后按时间正序
  （旧→新）回放最近 `limit` 条持久化事件（默认 100、上限 1000），每条带
  `id: <event_id>` 与 `data: <event JSON>`；
- **实时事件**：回放完成后转发进程内事件总线的实时事件（`Code=kind`、
  `Message`、`Severity`、`LinkID`、代际写入 `DetailJSON={"generation":N}`）；
  总线事件未持久化，不输出 `id` 字段（事件 JSON 中 `ID=0`）。订阅缓冲 64，
  慢订阅者按事件总线语义丢弃而不阻塞 apply。
- **心跳/结束**：每 15s 发送 `: keep-alive` 注释；客户端断开、事件总线关闭或
  写入失败时结束。SSE 事件 `data` 使用与 `GET /v1/events` 相同的事件 JSON
  字段形状；同一长连接中途不保证跨重放/实时去重。
- **CLI**：`cakectl events [--limit N] --follow [--last-event-id ID]` 以 GET
  `/v1/events?stream=1` 消费 SSE，每个事件的 `data` JSON 作为一行输出
  （NDJSON，保留原始事件 JSON）；非 2xx 按通用退出码映射，非 SSE
  `Content-Type` 返回 1，连接/流错误返回 3，服务端正常关闭返回 0。
  `--last-event-id N` 仅在 `--follow` 时允许，非负整数校验失败退出 2。

## SSE 断点续传（W-22）

- **游标来源**：优先读取 `Last-Event-ID` 请求头，缺失时回退到查询参数
  `last_event_id`；两者均为空表示无游标。游标必须是非负整数（十进制 int64），
  非法值在写 SSE 响应头前返回 `400` RFC 7807
  `code=events.invalid_last_event_id`。游标只影响 SSE 流，JSON
  `GET /v1/events` 行为不变。
- **回放语义**：带游标时只回放持久化事件 `id > cursor`，按 `id` 升序输出
  （旧→新），最多 `limit` 条（默认 100、上限 1000）；先发送 `: connected`
  注释，再接续实时总线事件。游标超过当前最大事件 id 时无回放，直接进入
  实时流。若断点之后超过 `limit` 条，只有最早的 `limit` 条被本次回放，
  客户端可用最后收到的 `id` 再次连接继续追平；无游标时仍回放最近 `limit`
  条。
- **实现/回退**：SQLite 实现可选 `store.EventResumer.ListEventsAfter(ctx,
  afterID, limit)`（`WHERE id > ? ORDER BY id ASC LIMIT ?`）；不实现该接口的
  Store 回退到 `ListEvents(ctx, limit)` 后过滤 `id > cursor`。查询失败在
  写 SSE 响应头前返回 `500 server.internal`。
- **边界**：实时总线事件未持久化、不带 `id`，不能断点续传或跨重连去重；
  同一长连接中持久化回放与实时事件仍不保证去重。`cakectl --last-event-id`
  发送请求头，不自动跨断开重连。

## 远程 mTLS（W-18）

- **服务端配置**：`listen` 非空且配置 `tls_cert_file`、`tls_key_file`、
  `tls_client_ca_file`、`tls_allowed_clients`（至少一个非空条目）时启用
  mTLS。四类 TLS 字段必须成组出现且与 `listen` 配套；可选
  `tls_crl_file` 配置客户端证书吊销列表（W-23，见下节）；非 loopback 监听
  必须启用 mTLS。mTLS 模式下 `auth_token` 可省略；若配置则作为额外因子继续
  要求 `Authorization: Bearer ...`。
- **TLS/ACL 语义**：`server.Listen` 使用最低 TLS 1.2，客户端证书强制
  `RequireAndVerifyClientCert`（由 `tls_client_ca_file` 验证链）；握手后
  客户端证书 Subject.CommonName 或任一 DNS SAN 必须精确命中
  `tls_allowed_clients`，否则握手失败。TLS 文件缺失/不可解析、CA 无有效
  PEM、ACL 为空均使监听启动失败，不降级为明文/免认证。配置
  `tls_crl_file` 时还按 W-23 校验 CRL，被吊销或未被 CRL 覆盖的证书同样失败。
- **CLI**：`cakectl` 全局参数新增 `--ca PATH`（私有根 CA，省略时用系统根）、
  `--client-cert PATH` 与 `--client-key PATH`（必须成对）。三者仅允许用于
  `--server https://...`；用于 `http://` 或本地 `--socket` 返回用法错误（退出 2）。
  客户端不提供跳过服务端证书/主机名校验的开关。示例：
  `cakectl --server https://host:8443 --ca ca.pem --client-cert admin.crt --client-key admin.key state`。
- **轮换/边界**：W-20 起证书/私钥/客户端 CA/ACL 与 `auth_token` 在
  TCP/mTLS 模式下可通过 SIGHUP 在线热轮换（见下节）；W-23 起可选
  `tls_crl_file` 提供 CRL 吊销，且已建立连接的下一个 HTTP 请求会按当前 CRL
  复查；OCSP、按路径/动作 RBAC 与多租户仍未实现。ACL 身份仍为握手时确认的
  连接级全局管理身份。

## CRL 证书吊销（W-23）

- **配置与格式**：`tls_crl_file` 可选，仅 mTLS 模式生效（参与
  `TLSConfigured`，未配置 `listen`/证书/密钥/客户端 CA/ACL 时使配置校验
  失败）。支持 PEM `X509 CRL`（一个文件可含多个 CRL，覆盖多个客户端 CA）
  或单个 DER CRL。
- **加载校验**：启动或重载时读取并解析 CRL，要求 CRL issuer 命中
  `tls_client_ca_file` 中的 CA 且签名通过该 CA 验证；要求存在 `nextUpdate`
  且当前时间位于 `[thisUpdate, nextUpdate)`；同一签发 CA 的重复 CRL 拒绝。
  文件缺失/不可解析/签名不符/未生效/已过期/非配置 CA 签发均使监听启动失败或
  `SIGHUP` 重载失败（重载失败保留旧 CRL 生效）。
- **校验语义**：握手 `VerifyConnection` 对通过证书链校验的客户端叶证书按
  签发 CA 证书指纹匹配 CRL；序列号被任一条目吊销则握手失败；若叶证书签发
  CA 未被任何已加载 CRL 覆盖，同样 fail-closed 拒绝握手。每个 HTTP 请求
  （包括已建立的 keep-alive 连接）按当前传输状态中的 CRL 复查
  `VerifiedChains`，被吊销/未覆盖或 CRL 已离开有效期时在业务 handler 前返回
  `403` RFC 7807：
  `type=https://cake-control.local/errors/client-revoked`、
  `code=auth.client_revoked`。
- **热轮换**：`SIGHUP` 可原子替换 `tls_crl_file`（见“传输凭证热轮换
  （W-20）”）。更新 CRL 文件并重载后，新 TLS 握手使用新 CRL；已建立连接
  不强制断开，但其下一个 HTTP 请求按新 CRL 拒绝或放行。重载校验失败时旧
  CRL 保持不变。
- **边界**：不自动从 CRL Distribution Point 拉取或定时刷新，不实现 OCSP
  查询，也不内置 CRL 签发工具；运维须在 `nextUpdate` 前更新文件并重载/
  重启，否则 CRL 过期后新握手与后续请求 fail-closed 拒绝。CRL 只覆盖客户端
  证书，服务端证书吊销不在范围内。

## 传输凭证热轮换（W-20）

- **可热轮换字段（TCP/mTLS 模式）**：`auth_token`、`tls_cert_file`、
  `tls_key_file`、`tls_client_ca_file`、`tls_crl_file`（W-23）、
  `tls_allowed_clients`（ACL 增删/重排）。
  通过 Linux daemon `SIGHUP` 重新读取配置文件；若同时修改 `log_level` 也会
  一并生效。本地 socket/named pipe 不受这些字段影响，本地模式配置它们仍返回
  `require restart`。
- **原子生效**：先完整校验 `Config.Validate` 并加载新证书/密钥/CA/CRL/ACL，
  成功后一次性替换传输状态；任一步失败（文件缺失/不可解析、证书与私钥不
  匹配、CA 无有效 PEM、CRL 签名/有效期错误、ACL 为空等）返回错误，旧凭证/
  旧配置继续生效，不出现半更新状态。
- **生效时机**：明文 TCP 的 `auth_token` 与 mTLS 可选 Bearer 在后续每个
  HTTP 请求按新值校验；服务端证书、客户端 CA、ACL 与 CRL 在后续新的 TLS
  握手生效。W-23 起当前 CRL 还在每个后续 HTTP 请求复查，因此已建立的
  TLS/keep-alive 连接在 CRL 轮换后下一个请求即被拒绝或放行；连接本身不会因
  其他凭证轮换被强制断开，非 CRL 的客户端身份仍使用握手时确认结果直至连接
  关闭。新握手拿到的服务端证书为轮换后证书。
- **仍需重启**：`listen`/`socket`/`db_path`/`dataplane_socket` 等端点或连接
  参数变更；明文 TCP 与 mTLS 之间切换传输模式；`tick_ms`/`apply_timeout_ms`/
  `require_dataplane`/`retention` 变更；本地模式修改 `auth_token` 或 `tls_*`。
  这些变更由 `checkReloadable` 显式返回 `require restart`，不伪造成功。
- **平台边界**：运行期重载入口当前为 Linux daemon 的 `SIGHUP`；Windows
  Service / Android 嵌入式路径共享 `server.ReloadableTransport` 的 Go 代码
  但未接入各自的重载信号/控制入口，运行期修改仍需重启。W-23 已实现持久化
  CRL 吊销与轮换；OCSP 查询、跨进程/多实例广播或按路径 RBAC 仍未实现；
  证书/CRL 文件权限与外部原子替换由运维负责。

## 数据生命周期（W-17）

- **retention 清理**：`control.Start` 启动时立即执行一次 `Prune`，随后每小时
  一次；`audit_log`/`events`/`autorate_samples`/`telemetry_rollup` 按配置天数
  （默认 180/30/7/90，0 使用默认）分批 1000 行删除，`policy_versions` 永久
  保留。删除事件写 `maintenance.prune`；每 7 天执行 `incremental_vacuum`。
- **备份**：`POST /v1/db/backup` 在 `VACUUM INTO` 后执行 fsync、只读
  integrity_check 与迁移 checksum 校验，再原子 rename；成功响应：
  `{"ok":true,"path":...,"schema_version":N,"migrations":N,"size_bytes":N,"sha256":"..."}`。
  `POST /v1/db/verify` 校验已有备份；恢复仍由运维停止服务、替换 DB 后启动。
- **last_good.json fail-static**：策略/对账 apply 成功后原子写入数据库同目录
  `last_good.json`（autorate 成功后更新 config）。SQLite 损坏/迁移失败且
  快照可读时，控制面进入 `degraded_readonly`：`GET /v1/state` 返回快照
  状态与 `status="degraded_readonly"`，策略列表/events/audit 只读可用，
  写 API 与备份返回 `503`（`code=server.degraded_readonly`），`/v1/readyz`
  返回 `503`（`detail` 含 `degraded_readonly`）；无快照时启动仍失败。

## 在线数据库迁移（W-21）

- **端点**：`POST /v1/db/migrate`（空 body；认证/传输与普通端点一致）按版本
  顺序执行嵌入的前向迁移，单迁移事务提交，重复调用幂等（已是最新时
  `applied_migrations=0`）；同一 SQLite 实例内并发调用串行化，跨进程仍依赖
  SQLite 锁与 `busy_timeout`。迁移完成后再执行就绪探针，确认迁移完整且可写。
- **成功响应**：`200`，`{"ok":true,"schema_version":N,"expected_schema_version":N,"migrations":N,"applied_migrations":N}`；
  `migrations` 为嵌入迁移总数，`applied_migrations` 只统计本次新应用的迁移。
- **错误**：未接线 `503 server.unavailable`；`degraded_readonly` 存储返回
  `503 server.degraded_readonly`；checksum 不符/迁移或迁移后就绪校验失败返回
  `500 db.migrate_failed`（`detail` 保留原因）。
- **边界**：只支持前向迁移，不提供 down 迁移、迁移历史列表或迁移前自动备份
  （建议先执行 `cakectl db backup`）；daemon 启动时仍会自动迁移到最新版本。

## cakectl CLI（W-14）

`cakectl` 已接线 `docs/DESIGN.md §10.4` 的子命令：

| 命令 | 行为 |
|---|---|
| `policy validate -f home.json` | 调 `/v1/policies/{id}/validate`；`valid=false` 或 HTTP 4xx/5xx 退出 1 |
| `policy apply -f home.json [--activate]` | 先 GET 判断存在：存在 PUT，不存在 POST；`--activate` 再激活最新 revision |
| `policy get <id> [--json]` | GET 策略最新 revision；输出完整 JSON 文档 |
| `policy revisions <id>` | GET revision 列表 |
| `policy rollback <id>` | POST rollback；响应 `requires_restart=true` 退出 4 |
| `state` / `link ls` | GET `/v1/state` / `/v1/links` |
| `autorate status [--link wan0]` | GET `/v1/autorate`，可按 `link_id` 过滤；找不到链路退出 1 |
| `autorate set --link wan0 --mode hybrid` | POST `/v1/autorate/{link}` |
| `stats [--window 5m]` | GET `/v1/stats`；`available=false` 时打印响应并退出 3 |
| `events [--limit N] [--follow [--last-event-id ID]]` | 默认 GET `/v1/events` 返回 JSON；`--follow` 消费 SSE 并逐行输出事件 JSON（W-19）；`--last-event-id N` 发送 `Last-Event-ID` 请求头续传（W-22） |
| `audit [--since 1h] [--limit N] [--action A] [--actor A]` | `--since` 支持 duration 或 RFC3339，转换为 `since` 查询参数 |
| `doctor` | 汇总 version/readyz/state/数据面能力/本地平台能力；readyz 非 200 退出 1，服务不可达退出 3 |
| `db backup --to PATH` | POST `/v1/db/backup`（文件由服务端写出，0600，返回校验摘要） |
| `db verify --file PATH` | POST `/v1/db/verify` 只读校验服务端主机上的备份文件 |
| `db migrate` | POST `/v1/db/migrate` 在线幂等执行前向迁移并输出结果（W-21）；失败退出 1，`degraded_readonly`/不可达退出 3 |
| `version` / `help` | 本地输出 |

全局参数（可放在子命令前后）：`--socket PATH` 覆盖本地端点；`--server URL
--token TOKEN` 使用显式 TCP 开发模式并发送 `Authorization: Bearer TOKEN`；
`--ca PATH`、`--client-cert PATH`、`--client-key PATH` 仅用于
`--server https://...` 的 mTLS（见“远程 mTLS（W-18）”）。
默认本地连接不带 Bearer（权限即认证）。HTTP 失败映射：`503` 或连接失败
退出 3；`400/409/422` 且含 `requires_restart` 或响应 `requires_restart=true`
退出 4；其余非 2xx 与校验失败退出 1；用法错误退出 2。

## 错误形状

业务错误统一为 RFC 7807 `application/problem+json`：

```json
{
  "type": "https://cake-control.local/errors/apply-failed",
  "title": "apply failed",
  "status": 409,
  "code": "dataplane.apply_failed",
  "detail": "dataplane: generation conflict",
  "instance": "/v1/policies/home/activate",
  "diagnostics": []
}
```

## cakectl 退出码

| 码 | 含义 |
|---|---|
| 0 | 成功 |
| 1 | 校验/应用失败 |
| 2 | 用法错误 |
| 3 | 数据面不可用（可重试） |
| 4 | 需要重启 |

## 按路径/方法 RBAC（W-24）

- **配置字段**：`tls_rbac`（YAML/JSON 数组），仅在 mTLS 模式可用，格式为
  `{client, methods, paths}`：
  - `client` 必须出现在 `tls_allowed_clients` 中，且每个 ACL 身份必须恰好有
    一条规则（不提供隐式放行）；
  - `methods` 非空，取合法 HTTP 方法 token 或 `*`（大小写不敏感，归一为
    大写）；
  - `paths` 非空，必须以 `/` 开头且不得包含查询串/片段；支持精确路径、
    以 `/*` 结尾的前缀（匹配 `<prefix>/...`，不含 `<prefix>` 本身的精确
    请求）以及全匹配 `*`/`/*`；
  - 配置校验失败或未配置 mTLS 时拒绝启动/重载，错误信息指出具体条目。
- **身份判定**：与 W-18 ACL 一致，先取客户端叶证书 `Subject.CommonName`，
  再按 DNS SAN 顺序取第一个命中 `tls_allowed_clients` 的名字；未知身份默认
  拒绝。
- **请求检查**：mTLS 传输在 Bearer token（若配置）与 W-23 CRL 请求级复查
  之后、业务 handler 之前运行 RBAC 中间件。请求路径先按 `path.Clean`
  规范化后匹配，避免 `..`/重复斜杠绕过；方法或路径未授权返回 `403`
  RFC 7807：

```json
{
  "type": "https://cake-control.local/errors/rbac-forbidden",
  "title": "forbidden",
  "status": 403,
  "code": "auth.rbac_forbidden",
  "detail": "client identity is not allowed to perform this action on this path",
  "instance": "/v1/state"
}
```

- **兼容性**：未配置 `tls_rbac` 时 `tls_allowed_clients` 中的 mTLS 客户端
  仍可访问全部路由，与 W-18 行为一致；配置后仅规则显式授权的方法/路径可达，
  被拒绝请求不会进入业务 handler。
- **热轮换**：`tls_rbac` 参与 W-20 传输凭证 `SIGHUP` 重载判定，按新规则
  完整校验并编译后与证书/CA/CRL/ACL 原子切换；重载失败保持旧规则生效。
  规则切换对已建立 keep-alive 连接的下一个 HTTP 请求生效；本地模式修改
  `tls_rbac` 仍返回 `require restart`。
- **边界**：不提供租户级数据隔离、按数据库行的权限、动态策略存储、反向
  代理后的路径重写识别或按路径 RBAC 之外的新认证方式；OCSP 仍未实现。
