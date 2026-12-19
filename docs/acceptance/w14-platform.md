# W-14 平台集成验收记录

日期：2026-12-19
分支：`w14-platform`（基于 `origin/main` `780c027`）

## 交付

- **传输与本地认证** `internal/server` / `internal/pipe`：
  - `server.Listen(cfg, handler)` 按配置选择本地 Unix socket、Windows named
    pipe 或显式 loopback TCP 开发模式；`control.Controller.Handler(version,
    commit)` 装配内部 server，导出签名不泄漏 `internal/*`。
  - Linux/Android Unix socket 创建权限 `0600`；`Accept` 时通过
    `SO_PEERCRED` 仅接受同 UID 或 root 对端（`PeerAllowed`）。残留且连接
    被拒（`ECONNREFUSED`/`ENOENT`）的失效 socket 被替换；仍在监听或无法
    探测的路径显式报错，不静默删除。
  - Windows named pipe 基于 `golang.org/x/sys/windows` 自实现
    `CreateNamedPipe`/`ConnectNamedPipe`/`CreateFile`/`WaitNamedPipeW` 与
    SDDL ACL（Administrators / LocalSystem / 可解析时的服务 SID），未引入
    `go-winio`。`server.ListenNamedPipe`/`internal/pipe` 保持兼容。
  - `PeerAllowed(nil)` 与非本地连接恒为 `false`；TCP 模式强制
    `RequireBearer`，`auth_token` 为空时配置校验拒绝且中间件拒绝所有请求；
    handler 单测仍可直接 `ServeHTTP` 免认证。
- **配置** `internal/config`：`Load` 支持 `.yaml/.yml`（`gopkg.in/yaml.v3`）
  与既有 JSON；默认值合并；`Validate` 校验 db 路径、tick/timeout、log_level、
  retention 与 TCP loopback+token 约束。
- **平台生命周期与能力** `internal/platform`：
  - Linux：systemd 风格 `SIGTERM/SIGINT` 优雅关闭、`SIGHUP` 配置重载、
    `NOTIFY_SOCKET` sd_notify（listener 就绪后 `READY=1`、重载
    `RELOADING=1`/`READY=1`、退出 `STOPPING=1`）；`RunWithReload` 响应父
    context 取消。`SIGHUP` 仅热更新 `log_level`，其余运行时字段变更显式
    返回需重启错误。
  - Windows：`svc.IsWindowsService()` 检测后经 `svc.Run("cake-control", ...)`
    运行并响应 Stop/Shutdown，交互式控制台响应 `os.Interrupt`；注册表/事件
    日志写入为尽力而为。
  - Android：`service_android.go` 提供嵌入式生命周期适配。
  - 平台能力列表只声明真实已实现项（`systemd-notify`、`unix-socket`、
    `so-peercred`、`sighup-reload`、`windows-service`、`named-pipe`、
    `pipe-acl`、`gomobile`、`embedded-controller`）；未实现的 netlink /
    IP Helper / VpnService 等不再出现在能力列表。
- **daemon 入口** `cmd/cake-control`：`-config/-db/-listen/-socket/-dataplane/-version`
  与平台默认路径；YAML/JSON 配置加载；`slog.LevelVar` 支持运行时日志级别；
  `dataplane_socket` 非空时构造 `tuncake.NewUnix`；`tick_ms`/`apply_timeout_ms`
  传入 `control.Options.Tick`/`ApplyTimeout`；daemon 启用
  `Options.Autorate=true`（策略级 autorate 仍默认 off）；启动 `control.Start`、
  `server.Listen`、HTTP server 超时与优雅关闭；`reload` 热更日志并拒绝需重启
  变更（含 tick/timeout/retention/端点/DB）；关闭时清理本地 socket。
- **嵌入式 facade**：`mobile.Start(dbPath)`/`Stop()`/`Version()` 真实装配
  `control.New`+`Start`+`Close`；重复 Start 报错，Stop 幂等，关闭后可重启。
  `control.Options.Clock` 改为公共 `control.Clock` 接口（仅标准库类型），
  不泄漏 `internal/clock`。
- **控制器后台循环** `control.Controller`：`Start` 同步尝试 reconcile
  pending/degraded，数据面离线标记 degraded 不崩溃并指数退避；后台按 tick
  轮询数据面 `Snapshot` 写入 telemetry；仅 `Options.Autorate=true` 时启动
  autorate tick；`Close` 停止后台循环并关闭数据面/DB。
- **数据面注册/监督** `internal/dataplane`：`Registry.SetEventBus` 与
  `Registry.Reconnect(ctx,name)`（执行 hello/describe 即 `Capabilities`，
  发布 `dataplane.reconnected`/`dataplane.reconnect_failed`）；`Supervisor`
  首次 hello 失败后 1s→2s→…→30s 指数退避重连，可 `Stop` 取消并发布状态事件；
  依赖 `internal/clock.VirtualClock` 确定性测试，无 `time.Sleep`。server 的
  `POST /v1/dataplanes/{name}/reconnect` 走该路径。
- **CLI** `cmd/cakectl`：本地 Unix socket / Windows named pipe / 显式
  `--server`+`--token` HTTP；`policy validate/apply/get/revisions/rollback`、
  `state`、`link ls`、`autorate status/set`、`stats`、`events`、`audit`、
  `doctor`、`db backup/migrate`、`version/help`；退出码 0/1/2/3/4（`stats`
  `available=false` 与连接/服务不可用为 3，需重启为 4）。`events --follow`
  与在线 `db migrate` 无服务端能力，显式报错退出 1，不伪造成功。
- **文档**：同步 `docs/DESIGN.md`（§9 W-14 实现边界）、`docs/API.md`、
  `docs/PLATFORMS.md`、`README.md` 与本验收记录；更新
  `scripts/windows-smoke.ps1` 如实说明仅执行构建检查。未创建 `LICENSE`。

## 依赖与兼容性

- `go.mod` 未新增外部依赖：仍仅 `modernc.org/sqlite`、`golang.org/x/sys
  v0.22.0`、`gopkg.in/yaml.v3`；未引入 `go-winio`。
- 公共包（`api/v1`、`dataplane`、`control`、`mobile`）导出签名不泄漏
  `internal/*`；平台常量仅存在于 `internal/platform` / `internal/pipe` /
  `internal/server` 的 build-tag 文件。
- W-13 `rules`/`policy` 行为与既有测试保持；`PeerAllowed(nil)==false`、
  handler 单测免认证、既有数据面 wire JSON 未改。
- 测试未新增 `time.Sleep`（既有 `internal/dataplane/tuncake/unix_test.go`
  旧用例保留，未改动）。

## 验证命令

```bash
gofmt -l .                                  # 空
go vet ./...
go test ./... -count=1                      # 全部通过
go test -race ./... -count=1                # 全部通过
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build ./...
GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...
GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...
```

本环境为 Linux/amd64：全部命令结果见提交前运行记录（通过）。

## 新增测试重点

- `internal/config/config_test.go`：YAML/JSON 加载、默认合并、非法字段/
  TCP 非 loopback/缺 token 拒绝。
- `internal/platform/notify_linux_test.go`：真实 unixgram 接收 `READY=1`。
- `internal/server/transport_test.go`、`transport_unix_test.go`：
  `Listen` 传输选择、Unix socket 0600 权限与 `SO_PEERCRED`（同用户成功/
  拒绝不可信 peer）、残留 socket 处理、TCP Bearer 缺失/错误拒绝；
  `PeerAllowed(nil)==false`。
- `internal/dataplane/w14_test.go`：VirtualClock 下 Supervisor 退避重连
  （1s/2s）、事件序列、Stop 取消、Registry Reconnect 事件与未知名称。
- `control/w14_test.go`：Handler 端到端、Start reconcile+telemetry 轮询、
  数据面离线 degraded 后重试恢复。
- `mobile/mobile_test.go`：Start/Stop/Version、重复 Start 报错、Stop 幂等、
  重启可用。
- `cmd/cake-control/main_test.go`：daemon 本地启动、`/v1/version` 与
  `/v1/state`、reload 热更日志、关闭清理 socket、TCP 无 token 拒绝。
- `cmd/cakectl/main_test.go`、`unix_test.go`：策略/autorate/stats/events/
  audit/doctor/backup 子命令、退出码映射、错误映射、本地 Unix socket 传输、
  `events --follow`/`db migrate` 显式不支持。

## 明确未实现 / 未验证

- **真实平台 FlowOwner**：Linux netlink diag + `/proc`、Windows IP Helper
  (`GetExtendedTcpTable`/`GetExtendedUdpTable`)、Android
  `getConnectionOwnerUid` 未实现；控制面保留接口/缓存，运行期缺 owner 计
  `owner_miss`。
- **DNS 代理**：Linux/Windows 本地 DNS 代理与 Android VPN DNS 代理未实现。
- **数据面后端**：Windows `wintun`、Android `VpnService`/`FromFD` fd 注入与
  `protect()`、gomobile AAR 运行期未实现/未接线；当前仅控制面与服务骨架。
- **`last_good.json` fail-static**：未实现；DB 损坏时 `control.New` 显式
  返回错误，无只读降级。
- **Windows named pipe deadline**：`pipeConn.Set*Deadline` 为 no-op，HTTP
  server 的 Read/WriteTimeout 在 pipe 上不生效（请求体 1MiB 上限仍由 handler
  强制）；需真实 Windows 环境补齐并验证。
- **真实平台运行期验证**：本环境仅验证 Linux 单测/竞态与四个目标交叉构建；
  Windows Service 安装/SCM、named pipe ACL 实际读写、Android gomobile AAR/
  VpnService、systemd 接入真实 PID 1 未在本机验证，需对应 runner/真机。
- **远程 mTLS**：仅允许 loopback TCP 开发模式，远程访问与 mTLS 未实现。
- D12 许可证未裁决，未创建 `LICENSE`。
