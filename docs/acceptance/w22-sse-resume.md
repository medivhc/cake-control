# W-22 SSE Last-Event-ID 断点续传验收记录

日期：2026-12-20
分支：`w22-next`（基于 `origin/main` `534a5bf`）
范围说明：issue #1 仅记录 W-01 总体设计评审；W-22 选取仓库文档中明确标注
未实现的 SSE 续传缺口（W-19 结束时 `docs/DESIGN.md`、`docs/API.md`、
`docs/PLATFORMS.md` 与 W-19 验收记录均记录“暂不支持 `Last-Event-ID`
断点续传”）。本工作包补齐 SSE 持久化事件游标续传与 `cakectl` 对应参数。

## 交付

- **存储层（`internal/store`）**：
  - 新增可选接口 `EventResumer{ListEventsAfter(ctx, afterID, limit)}`，不加入
    `Store` 接口以保持既有 Store 替身兼容。
  - `SQLite.ListEventsAfter` 按 `id > afterID ORDER BY id ASC LIMIT ?` 返回
    游标之后的持久化事件（升序），限制统一为 `limit<=0` 默认 100、上限 1000；
    负游标按 0 处理；`ListEvents` 复用同一 `normalizeEventLimit`。
- **HTTP SSE（`internal/server/events_sse.go`）**：
  - 新增 `parseLastEventID`：优先解析标准 `Last-Event-ID` 请求头，缺失时回退
    `?last_event_id=`；空值视为无游标；必须为非负十进制 int64，否则在写 SSE
    响应头前返回 `400` RFC 7807 `code=events.invalid_last_event_id`
    （`type=https://cake-control.local/errors/invalid-last-event-id`）。
  - 带游标时只回放 `id > cursor` 的持久化事件（id 升序，最多 `limit` 条），
    游标超过最新事件时无回放并直接进入实时流；无游标保持 W-19 语义（最近
    `limit` 条、时间正序）。合法请求头优先于查询参数别名。
  - SQLite 通过可选 `EventResumer` 直接查询；其他 Store 回退到
    `ListEvents(ctx, limit)` 后过滤 `id > cursor` 并按升序输出；查询失败在写
    SSE 响应头前返回 `500 server.internal`。
  - 仍先订阅实时总线再查询回放，避免丢实时事件窗口；实时事件不带 `id`，
    仍按 W-19 规则转发，不能跨重连续传/去重。
- **CLI（`cmd/cakectl`）**：
  - `events` 新增 `--last-event-id ID`：仅在 `--follow` 时允许；校验为非负
    整数，非法值或未搭配 `--follow` 返回用法错误（退出 2）且不请求服务端；
    合法时通过 `apiClient.stream` 发送 `Last-Event-ID` 请求头。
  - `apiClient.stream` 接受附加请求头映射，保留原有 Accept/Bearer 行为。
  - 更新 `usage` 与 `usageLine` 帮助文本。
- **测试（确定性，无 `time.Sleep`）**：
  - `internal/store/w22_test.go`：SQLite 满足 `EventResumer`；游标 0 返回全部
    升序事件；游标 1 + limit 2 返回 id 2/3；游标超过最新返回空；负游标按 0。
  - `internal/server/w22_test.go`：`Last-Event-ID: 2` 回放 3/4 且跳过 1/2；
    `?last_event_id=1&limit=2` 回放 2/3；游标 99 无回放并在真实 HTTP 流上
    接续实时总线事件（帧无 id）；关闭总线时游标 99 无 data 帧；非法游标
    （非数字、负数、小数、坏查询）返回 400；合法请求头优先于坏查询；不带
    `EventResumer` 的 Store 回退过滤；`ListEventsAfter` 错误返回 500 且不写
    SSE 头。
  - `control/w22_test.go`：通过 `control.Controller.Handler` 真实 HTTP 请求
    携带 `Last-Event-ID: 1`，只收到第二条持久化事件的帧。
  - `cmd/cakectl/w22_test.go`：`events --follow --last-event-id 7` 发送
    `Last-Event-ID: 7` 请求头并输出续传帧；非数字、负数与缺少 `--follow`
    退出 2 且不触达服务端。
- **文档**：同步更新 `README.md`、`docs/API.md`（新增“SSE 断点续传
  （W-22）”、更新端点/CLI/错误说明）、`docs/DESIGN.md`（§10.2 SSE 语义、
  §10.4 CLI、§12/§15 映射）、`docs/PLATFORMS.md`（状态、能力表、未实现
  边界、覆盖率）及本记录；未创建 `LICENSE`。

## 依赖与兼容性

- `go.mod`/`go.sum` 无变更，仅使用标准库与既有依赖。
- `Store` 接口不变；新增能力通过可选 `EventResumer` 暴露，既有 Store 实现
  与测试替身无需改动，缺少接口时由 server 回退过滤。
- W-19 无游标 SSE 行为、JSON `GET /v1/events`、实时事件形状、心跳与认证/
  传输边界均保持不变；新增仅是可选的游标查询/请求头与 CLI 参数。
- 非法游标在建立 SSE 前失败，不会产生半开流；查询错误同样在写响应头前
  返回 RFC 7807。

## 验证命令与实测结果（Linux/amd64）

```bash
gofmt -l .                              # 空（通过）
go vet ./...                            # 通过
go test ./... -count=1                  # 全部通过
go test -race ./... -count=1            # 通过（scripts/check.sh 内执行）
bash scripts/check.sh                   # 退出码 0（覆盖率门槛/race/四目标构建）
TUN_CAKE_BIN=... FWDSTACK_BIN=... bash scripts/e2e-netns.sh
                                        # exit 2：overall=blocked（不伪报通过）
```

- 覆盖率门槛：**总覆盖率 76.62%（最低 75%）**；**`internal/telemetry`
  98.39%（最低 85%）**；`internal/server` 72.60%、`internal/store` 69.66%、
  `cmd/cakectl` 75.70%、`control` 75.43%、`cmd/cake-control` 59.35%。
- 四目标 `CGO_ENABLED=0 go build ./...` 全部通过：`linux/amd64`、
  `linux/arm64`、`windows/amd64`、`android/arm64`。
- e2e 实测：`overall=blocked`、退出码 2（与 W-15..W-21 相同：上游
  `fwdstack` 包转发未组装、`tun-cake` 1.2.0 control socket 协议不兼容），
  不伪报通过。
- `git diff --check` 通过；`go.mod`/`go.sum` 无 diff；无 `LICENSE`。

## 明确未实现 / 未验证（不伪报）

- **实时事件不可续传**：进程内事件总线事件未持久化、不带 `id`，重连后不
  补发，也不能跨重连续传/去重；同一长连接中回放与实时事件不保证去重。
- **limit 截断**：断点之后超过 `limit` 条时只回放最早的 `limit` 条，需
  客户端用最后收到的 id 再次连接继续追平；`cakectl --last-event-id` 只发
  一次请求，不自动跨断开重连。
- **平台验证**：Linux/amd64 完成单测、race、真实 HTTP handler 与控制面
  handler 测试；Windows/Android 仅四目标交叉构建，未做真机 SSE 续传冒烟。
- **其余既有边界**：真实 FlowOwner、DNS 代理、`wintun`/Android `FromFD`、
  Windows pipe deadline、CRL/OCSP、按路径 RBAC 仍未实现；`fwdstack` 包转发
  未组装、`tun-cake` admin 协议不兼容，G1 真实流量断言仍 blocked。
- **覆盖率 ≥85% 阶段目标未全部达成**：总覆盖率 76.62% 高于非回归门槛 75%，
  多个核心包仍低于 85%，未用排除文件或虚高阈值伪造达标。
- D12 未裁决，未创建 `LICENSE`。
