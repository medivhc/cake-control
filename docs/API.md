# HTTP/JSON API（W-11 数据面控制面）

传输、认证、幂等与错误形状以 [DESIGN.md §10](DESIGN.md#10-对外-api) 为准。
W-11 起业务端点返回真实数据或明确的 `409/422/503` 错误，不再返回
`501 server.not_implemented`。

## 基础端点

| Method | Path | 行为 |
|---|---|---|
| GET | `/v1/healthz` | `200 {"status":"ok"}`，只表示进程存活 |
| GET | `/v1/readyz` | reconciler 未接入或未 applied 时 `503 server.not_ready` |
| GET | `/v1/version` | `apiVersion/version/commit/proto` |
| GET | `/v1/state` | `generation/applied_generation/status/last_error/requires_restart`、active policy/revision、数据面能力 |
| GET | `/v1/links` | 当前 active revision 的链路配置与数据面能力 |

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
| GET | `/v1/stats` | telemetry 最近快照；`available=false` 表示尚无样本 |
| GET | `/v1/events` | 最近事件，`?limit=` 默认 100、上限 1000 |
| GET | `/v1/audit` | 审计链，支持 `actor/action/object_type/object_id/since/until/limit` |
| POST | `/v1/db/backup` | `{"path":...}` 或使用 `db_path.backup-<unix>`；SQLite 在线备份 |
| POST | `/v1/dataplanes/{name}/reconnect` | `hello/describe` 重新协商并返回 capabilities |
| POST | `/v1/dataplanes/{name}/restart` | 控制面不自动重启数据面；返回 `409 dataplane.restart_requires_operator` |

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

## 认证

- 本地 Unix socket / named pipe：权限即认证（W-14 补 SO_PEERCRED / ACL）。
- `PeerAllowed` 在 W-14 前**默认拒绝**；不得把未认证连接当作可信来源。
- 显式 TCP 开发模式：`RequireBearer` 中间件；未配置 token 时同样默认拒绝，
  避免"未启用认证"被误当成"已认证"。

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
