# W-19 事件 SSE 实时流与 cakectl events --follow 验收记录

日期：2026-12-19
分支：`w19-next`（基于 `origin/main` `8d2a4ea`）
范围说明：issue #1 仅记录 W-01 总体设计评审；`docs/DESIGN.md §10.2` 已声明
`GET /v1/events` 支持 SSE `?stream=1`，但 W-18 结束时仍明确标注未实现
（`README.md`、`docs/API.md`、`internal/server` 无流式端点、`cakectl events
--follow` 固定报错）。W-19 补齐该文档化缺口。

## 交付

- **服务端 SSE 端点（`internal/server/events_sse.go` / `server.go`）**：
  - `GET /v1/events?stream=1`（`true/yes` 同义）或未显式关闭时
    `Accept: text/event-stream` 进入 SSE；`?stream=0/false/no` 强制保持原有
    JSON 响应，非流式响应形状/`limit` 语义不变。
  - 响应头 `Content-Type: text/event-stream`、`Cache-Control: no-cache`、
    `Connection: keep-alive`、`X-Accel-Buffering: no`；连接后立即写入并
    Flush `: connected` 注释。
  - 先订阅 `event.Bus`（缓冲 64）再查询 `ListEvents`，避免查询与订阅之间
    的丢事件窗口；持久化事件按时间正序（旧→新）回放，带 `id: <ID>` 与
    `data: <event JSON>`；实时总线事件映射为相同事件 JSON 形状
    （`Code=Kind`、`Message`、`Severity`、`LinkID`、代际写入
    `DetailJSON={"generation":N}`），无持久化 ID 时不输出 `id`。
  - 默认 15s 发送 `: keep-alive` 注释心跳（`Deps.SSEKeepAlive` 可覆盖）；
    客户端断开、写入失败或事件总线关闭时结束；慢订阅者按总线语义丢弃而不
    阻塞 apply。
  - 无 Store 的 `?stream=1` 返回 `503 server.unavailable`；响应端不支持
    Flush 时返回 `500 server.streaming_unsupported`（不开始写 SSE 头）。
  - `statusRecorder` 增加 `Flush()` 透传 `http.Flusher`，外层 API 指标中间件
    继续工作；`control.Controller.Handler` 把控制器事件总线注入 `Deps.Events`。
  - 认证/传输完全复用既有本地 socket/pipe、Bearer 与 mTLS 边界。
- **CLI（`cmd/cakectl`）**：
  - 新增 `apiClient.stream`：禁用整体 HTTP timeout，保留与普通请求相同的
    本地 socket/TCP/mTLS 传输配置，并发送 `Accept: text/event-stream` 与可选
    Bearer。
  - `events --follow [--limit N]` 请求 `/v1/events?stream=1[&limit=N]`，
    解析 SSE（注释/`id`/`event`/`data` 多行、CRLF），把每个事件的 `data`
    JSON 作为一行输出（NDJSON）；非 2xx 走通用退出码映射，非 SSE
    `Content-Type` 返回 1，流/连接错误返回 3，服务端正常关闭返回 0。
  - usage/帮助保持原有 `events [--limit N] [--follow]` 形式；不再输出
    “server does not expose an SSE stream endpoint”错误。
- **测试（确定性，无 `time.Sleep`）**：
  - `internal/server/events_sse_test.go`：持久化回放按时间正序且带 id、
    实时总线事件无 id 且代际写入 `DetailJSON`、客户端取消断开、
    `stream=0` 强制 JSON、`Accept` 触发 SSE、无 Store 503、无 Flusher 500、
    心跳注释（1ms 覆盖间隔配合 context timeout）。
  - `control/w19_test.go`：经 `control.Controller.Handler` 的 SSE 收到
    `publishEvent` 实时事件，验证事件总线接线。
  - `cmd/cakectl/w19_test.go`：`events --follow` 查询参数/Accept 头、注释与
    多行/CRLF SSE 解析、逐行 NDJSON 输出、非 2xx（503→3）与非 SSE
    Content-Type（→1）错误映射。
  - `cmd/cakectl/unix_test.go`：经真实 Unix socket 的 `events --follow`
    端到端成功。
- **文档**：同步更新 `README.md`、`docs/API.md`（新增“事件 SSE 流（W-19）”
  与 CLI 表）、`docs/DESIGN.md`（§10.2/§10.4/§12/§15）、`docs/PLATFORMS.md`
  及本记录；未创建 `LICENSE`。

## 依赖与兼容性

- `go.mod`/`go.sum` 无变更，仅使用标准库（`bufio`/`net/http`/`encoding/json`
  等）；四目标 `CGO_ENABLED=0` 构建通过。
- 非流式 `GET /v1/events` JSON 形状与 `?limit=` 行为不变；既有 `events`
  非 `--follow` 命令输出不变（原测试继续通过）。
- 公共包签名未变：`control.Controller.Handler` 仍为
  `func(version, commit string) http.Handler`；`server.Deps` 为 `internal`
  类型，仅新增可选 `Events`/`SSEKeepAlive` 字段，不泄漏 `internal/*`。
- 既有 SSE 客户端无需额外握手：纯 HTTP/1.1 chunked 流 + 标准 `text/event-stream`。

## 验证命令与实测结果（Linux/amd64）

```bash
gofmt -l .                              # 空（通过）
go vet ./...                            # 通过
go test ./... -count=1                  # 全部通过
go test -race ./... -count=1            # 全部通过
bash scripts/check.sh                   # 退出码 0（覆盖率门槛/race/四目标构建）
bash scripts/e2e-netns.sh               # exit 2：overall=blocked（不伪报通过）
```

- 覆盖率门槛：**总覆盖率 76.29%（最低 75%）**；**`internal/telemetry`
  98.39%（最低 85%）**。
- 四目标 `CGO_ENABLED=0 go build ./...` 全部通过：`linux/amd64`、
  `linux/arm64`、`windows/amd64`、`android/arm64`。
- e2e 实测：`overall=blocked`、退出码 2（上游 `fwdstack` 包转发未组装、
  `tun-cake` admin 协议不兼容，与 W-15..W-18 相同，不伪报通过）。
- `git diff --check` 通过；`go.mod`/`go.sum` 无 diff；无 `LICENSE`。

## 明确未实现 / 未验证（不伪报）

- **SSE 断点续传**：未实现基于 `Last-Event-ID` 的干净续传/跨重连去重；实时
  总线事件未持久化，重连只能重新回放最近持久化事件（可能重复已显示的
  持久化事件）。未实现过滤（按 severity/code/link）与压缩。
- **SSE 交付语义**：慢订阅者按既有进程内事件总线语义丢弃事件，不提供
  每客户端重放队列或持久化游标；未实现跨进程/多实例事件 fan-out。
- **运行期验证边界**：SSE 仅在 Linux/amd64 上通过 httptest/Unix socket 与
  真实 HTTP 客户端验证；Windows named pipe/Android 仅共用 Go 代码路径与
  交叉构建，未做真机长连接/超时验证。
- **G1 真实流量场景未运行**：`fwdstack` 包转发尚未组装；`tun-cake` 1.2.0
  admin socket 协议不兼容；限速/autorate/分流/热更新/故障恢复真实流量断言
  仍 blocked，由确定性单测 + fake 数据面失败注入覆盖控制面逻辑。
- **其余既有边界**：mTLS 证书热轮换/CRL/OCSP/按路径 RBAC、真实 FlowOwner、
  DNS 代理、`wintun`/Android `FromFD`、Windows pipe deadline、在线
  `db migrate` 仍未实现；与 W-14..W-18 相同。
- **覆盖率 ≥85% 阶段目标未全部达成**：总覆盖率 76.29% 高于非回归门槛 75%，
  多个核心包仍低于 85%，未用排除文件或虚高阈值伪造达标。
- D12 未裁决，未创建 `LICENSE`。
