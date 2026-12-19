# 三平台支持（W-14 控制面平台集成 + W-15 e2e/CI/可观测性 + W-16 健康检查 + W-17 数据生命周期 + W-18 远程 mTLS + W-19 SSE 事件流 + W-20 传输凭证热轮换 + W-21 在线数据库迁移 + W-22 SSE 断点续传 + W-23 mTLS CRL 证书吊销）

状态：W-14 已交付**控制面侧**平台集成：daemon/CLI 接线、本地认证、服务
生命周期、配置加载与交叉构建；W-15 补齐 telemetry、Prometheus 指标、
覆盖率门槛、CI 矩阵与诚实报 blocked/skipped 的 Linux netns/TUN e2e；W-16
补齐 `/v1/readyz` 联合健康检查（含 SQLite 迁移/可写、策略重编译、数据面
在线与 autorate 失败探测）并收紧覆盖率门槛；W-17 补齐 retention 清理、
增量回收、备份校验（API/CLI）与 `last_good.json` 只读降级启动；W-18 补齐
TCP 远程 mTLS（客户端证书链 + CN/DNS SAN ACL，可选 Bearer 叠加）、`cakectl`
HTTPS 参数与 `auth_token`/TLS 重载保护；W-19 补齐控制面事件 SSE 实时流
（`GET /v1/events?stream=1`）与 `cakectl events --follow`，三种传输复用同一
handler/认证边界；W-20 补齐 TCP/mTLS 传输凭证（`auth_token`/TLS 证书/私钥/
客户端 CA/ACL）的 SIGHUP 原子热轮换（新握手/后续请求生效，失败保留旧凭证，
结构性变更仍需重启）；W-21 补齐控制面在线数据库迁移端点与 `cakectl db
migrate`（幂等前向迁移、进程内串行化、迁移后就绪校验与错误映射）；W-22
补齐事件 SSE `Last-Event-ID` 断点续传（请求头/查询游标、SQLite 按 id 游标
查询、非法游标 400 与 `cakectl events --last-event-id`）；W-23 补齐 mTLS
客户端证书 CRL 吊销（可选 `tls_crl_file` PEM/DER、签名/有效期校验、握手拒绝
被吊销/未覆盖证书、现有连接下一请求复查与 SIGHUP 原子轮换）。
**真实数据面平台适配与上游 G1 流量场景仍未实现/验证**（见下方
“未实现/未验证”）。设计能力矩阵以 [DESIGN.md §9](DESIGN.md#9-平台集成w-14)
为准，验收记录见 [acceptance/w14-platform.md](acceptance/w14-platform.md)、
[acceptance/w15-e2e.md](acceptance/w15-e2e.md)、
[acceptance/w16-readyz.md](acceptance/w16-readyz.md)、
[acceptance/w17-lifecycle.md](acceptance/w17-lifecycle.md)、
[acceptance/w18-mtls.md](acceptance/w18-mtls.md)、
[acceptance/w19-sse.md](acceptance/w19-sse.md)、
[acceptance/w20-reload.md](acceptance/w20-reload.md)、
[acceptance/w21-migrate.md](acceptance/w21-migrate.md)、
[acceptance/w22-sse-resume.md](acceptance/w22-sse-resume.md) 与
[acceptance/w23-crl.md](acceptance/w23-crl.md)。

## 构建矩阵

| 平台 | 目标 | 验证命令 | 本轮结果 |
|---|---|---|---|
| Linux/amd64 | daemon + Unix socket + 测试 | `go build ./...` / `go test ./...` | 通过（本机单测含 -race） |
| Linux/arm64 | 路由器/ARM | `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build ./...` | 通过（交叉构建） |
| Windows/amd64 | Service + named pipe | `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...` | 通过（交叉构建） |
| Android/arm64 | 嵌入式控制面 / gomobile | `GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...` | 通过（交叉构建） |

> `GOOS=android` 同时匹配 `linux` build tag；Linux 专属文件统一写成
> `//go:build linux && !android`，避免重复声明。交叉构建通过不等于对应平台
> 运行期冒烟已验证。

## 控制端点、路径与形态

| 平台 | 控制端点 | 默认 DB | 默认配置 |
|---|---|---|---|
| Linux | `/run/cake-control/control.sock`（0600，`SO_PEERCRED`） | `/var/lib/cake-control/state.db` | `/etc/cake-control/config.yaml` |
| Windows | `\\.\pipe\cake-control`（SDDL ACL） | `%ProgramData%\cake-control\state.db` | `%ProgramData%\cake-control\config.yaml` |
| Android | Go 接口（无 daemon socket） | 由宿主通过 `mobile.Start(dbPath)` 注入 | 无（由 `mobile.Start` 参数） |

Linux 默认路径可通过 `cake-control --db/--socket/--config` 覆盖；
Windows 端点由 `platform.DefaultPaths()` 给出，CLI/daemon 可通过 `--socket`
覆盖。`cakectl` 默认连接同名平台本地端点。

## 已实现（控制面）

| 能力 | Linux | Windows | Android | 说明 |
|---|---|---|---|---|
| 服务/生命周期 | systemd `sd_notify`（可选）+ `SIGHUP`/`SIGTERM`/`SIGINT` | `svc.Run("cake-control")` + Stop/Shutdown + Application 事件日志（尽力写入） | `mobile.Start/Stop` 进程内控制面 | Windows/Android 真机未运行验证 |
| 本地认证 | Unix socket 0600 + Accept 时 `SO_PEERCRED`（同 UID 或 root） | named pipe SDDL ACL（Administrators/LocalSystem/服务 SID） | 进程内调用，无 socket | `PeerAllowed(nil)`/TCP 恒拒绝 |
| 显式 TCP 开发模式 | loopback + `auth_token` + `RequireBearer` | 同 | 同 | 非 loopback 未启用 mTLS 被拒绝 |
| 远程 mTLS | TLS≥1.2 + 客户端证书链 + CN/DNS SAN ACL（+可选 Bearer）；`cakectl --server https --ca --client-cert --client-key` | 同（Go TLS） | 同（库/控制面 handler） | Linux 单测/端到端本地 TLS 验证；Windows/Android 仅交叉构建，未做远程网络真机验证 |
| 传输凭证热轮换 | SIGHUP 原子热更新 TCP/mTLS `auth_token`/服务端证书/客户端 CA/CRL/ACL；失败保留旧凭证 | `server.ReloadableTransport` 代码共享，但未接入 Windows 服务重载入口（需重启） | 代码共享，未接入库重载入口（需重启） | 新 TLS 握手/后续请求生效；CRL 变更对现有连接下一请求生效；其他凭证轮换不强制断开连接 |
| mTLS CRL 证书吊销（W-23） | 可选 `tls_crl_file`（PEM/DER），启动/重载校验签名与有效期，握手及每请求复查 CRL，`403 auth.client_revoked` | 代码共享（Go TLS/HTTP 实现），仅交叉构建，未接入服务重载入口 | 代码共享（库路径），仅交叉构建 | Linux loopback TLS 单测（真实握手、现有 keep-alive 连接、热重载）；Windows/Android 未做真机冒烟 |
| 配置 | YAML/JSON，`Config.Load` | 同 | 由 `mobile.Start` 注入 | 见 `internal/config` |
| 控制面 server | `control.Controller.Handler` + `server.Listen` | 同（named pipe listener） | 通过 Go handler | handler 在 httptest 可直接测；SSE 事件流（W-19）与 `Last-Event-ID` 断点续传（W-22）复用同一传输/认证，本地 socket/HTTP 单测覆盖 |
| 在线数据库迁移 | `POST /v1/db/migrate` + `cakectl db migrate`（SQLite 前向迁移） | 同（处理逻辑与纯 Go SQLite 驱动共享） | 代码共享（嵌入式控制器启动时自动迁移；HTTP 端点经 Handler 可用） | 幂等/并发串行化/checksum 拒绝/就绪校验与错误映射单测；Linux 本地实测，Windows/Android 仅交叉构建，未做真机在线迁移冒烟 |
| 数据面监督 | `internal/dataplane.Registry/Supervisor` 退避重连/事件 | 同 | 同 | 1s→30s 指数退避，VirtualClock 单测 |
| telemetry 轮询/指标 | `control.Start` 周期 `Snapshot`→`/v1/stats`、`/metrics` | 同 | 同 | ring/1m rollup/降采样/事件聚合与 §11.1 指标；无数据面时 `available=false` |
| CI/测试 | `scripts/check.sh` + GitHub Actions | `windows-test` job（交叉构建与单测） | `cross-build` matrix（Android/arm64） | 覆盖率门槛、race、四目标构建；Windows/Android 运行期冒烟未验证 |
| CLI | `cakectl` 本地 socket / `--server --token` / `https --ca --client-cert --client-key` | 本地 pipe / TCP 开发模式 / HTTPS | 不适用（库形态） | 见 `docs/API.md` |

### Linux systemd 示例（Type=notify 可选）

```ini
[Unit]
Description=cake-control
After=network-online.target tun-cake.service
Wants=tun-cake.service

[Service]
Type=notify
ExecStart=/usr/local/bin/cake-control --config /etc/cake-control/config.yaml
Restart=on-failure
AmbientCapabilities=CAP_NET_ADMIN CAP_NET_RAW
NoNewPrivileges=yes
ProtectSystem=strict
ReadWritePaths=/var/lib/cake-control /run/cake-control
# 可选：仅当需要绑定 53 端口时
# AmbientCapabilities=CAP_NET_BIND_SERVICE

[Install]
WantedBy=multi-user.target
```

`NOTIFY_SOCKET` 存在时，daemon 在控制端点 listener 就绪后发送 `READY=1`，
`SIGHUP` 发送 `RELOADING=1`/`READY=1`，关闭前发送 `STOPPING=1`。
`SIGHUP` 热更新 `log_level` 与 TCP/mTLS 传输凭证（`auth_token`/`tls_*`/
`tls_allowed_clients`，W-23 起含 `tls_crl_file`）；其他运行时字段（监听
地址/模式、`require_dataplane`、tick/retention 等）变更显式报错要求重启，
重载失败保持旧配置/旧凭证；CRL 轮换后现有连接的下一个 HTTP 请求即按新 CRL
复查。

### Windows Service/named pipe 说明

- 服务名固定 `cake-control`；`windows-service`、`named-pipe`、`pipe-acl`
  为已实现的能力位。named pipe 监听/拨号在 `internal/pipe` 内用
  `golang.org/x/sys/windows` 实现，未新增 `go-winio` 依赖。
- 管道 SDDL 仅授予 `Administrators`、`LocalSystem` 与可解析时的
  `NT SERVICE\cake-control`；服务未安装时回退为 Administrators+LocalSystem，
  不放开给普通用户/Everyone。
- `scripts/windows-smoke.ps1` 只执行构建并声明运行期服务安装/ACL 冒烟需要
  管理员与真实 Windows runner；本环境无法验证 `sc.exe create`、事件日志源
  注册与管道读写超时（`pipeConn` 的 deadline 方法当前为 no-op）。

### Android / gomobile 说明

- `mobile.Start(dbPath)` 打开 SQLite、装配 `control.Controller` 并启动后台
  循环；`mobile.Stop()` 幂等关闭控制器；`mobile.Version()` 返回版本。
- 导出签名仅使用 string/error，满足 gomobile 简单类型约束。
- `scripts/android-build.sh` 在交叉构建之外，仅当环境存在 `gomobile` 时
  尝试生成 AAR；真实 `VpnService`、`ParcelFileDescriptor` fd 注入、
  `protect()` 上游 socket 与 DNS 代理尚未接线。

## Linux netns/TUN e2e 与 CI（W-15）

- `scripts/e2e-netns.sh`：需要 root、`ip`、`/dev/net/tun`；真实创建 netns +
  veth + TUN，运行真实 `tun-cake` 并探测其 control socket，启动真实
  `cake-control` 验证 `/v1/healthz`、`/v1/version`、`/v1/state`、`/v1/stats`
  与 `/metrics`，输出结构化 JSON 报告 `out/e2e-<timestamp>.json`（退出码
  `0` 全部 passed、`1` 有 failed、`2` 仅 blocked/skipped）。
- 当前上游边界：`fwdstack` 明确 “packet forwarding is not assembled in this
  build”，`tun-cake` 1.2.0 的 control socket 是 `status`/`flows` 查询协议而
  非 cake-control `hello/describe/apply/snapshot` admin JSON-line 协议，因此
  G1 限速/autorate/分流/热更新/故障恢复流量检查显式 `blocked`；脚本仍会
  执行并通过可运行的环境/控制面冒烟，但整体退出 2，不伪报全绿。
- `scripts/coverage-gate.sh`：运行全量测试并输出逐包覆盖率；W-16 起非回归
  门槛收紧为总覆盖率 ≥75% 且 `internal/telemetry` ≥85%（当前总覆盖率
  76.44%；核心包 ≥85% 仍是阶段目标）。
- `.github/workflows/ci.yml`：`test`（gofmt/vet/覆盖率门槛/race/smoke）、
  `e2e-netns`（`sudo` 执行、归档报告，blocked/skipped 以 notice 标注但不
  失败，failed 失败）、`cross-build`（linux/amd64、linux/arm64、
  windows/amd64、android/arm64，`CGO_ENABLED=0`）、`windows-test`
  （`go test ./...` + `scripts/windows-smoke.ps1` 构建检查）。

## 未实现 / 明确限制

- **真实 FlowOwner**：Linux netlink diag + `/proc`、Windows IP Helper
  (`GetExtendedTcpTable`/`GetExtendedUdpTable`)、Android
  `getConnectionOwnerUid` 均未实现；控制面规则引擎保留接口/缓存，运行时
  缺 owner 时计 `owner_miss`。
- **DNS 观测/代理**：Linux/Windows 本地 DNS 代理与 Android VPN DNS 代理
  未实现；domain 规则依赖外部注入的 DNS 观测证据，缺失计 `dns_miss`。
- **数据面后端**：Windows `wintun` 与 Android `FromFD` 适配器未实现；
  当前仓库只有 `tuncake` in-process/Unix admin 与 `fwdstack` render-only
  适配器，不宣称 Windows/Android 具备完整数据面。
- **在线迁移边界**：W-21 只提供嵌入迁移的前向执行（daemon 启动仍自动迁移，
  `POST /v1/db/migrate` / `cakectl db migrate` 可按需幂等触发），不提供 down
  迁移、迁移历史列表或迁移前自动备份；checksum 不符/失败返回
  `500 db.migrate_failed`，`degraded_readonly` 返回 `503`；跨进程并发仍由
  SQLite 锁/busy_timeout 约束。Windows/Android 未做在线迁移运行期冒烟。
- **SSE 续传边界**：W-22 只续传持久化事件（id > 游标，最多 `limit` 条）；
  进程内实时总线事件未持久化、不带 `id`，重连后不补发也不跨重连去重；断点
  之后超过 `limit` 条时需客户端以最后收到的 id 再次连接继续追平；
  `cakectl --last-event-id` 只发一次请求，不自动重连。Windows/Android 未做
  真机 SSE 续传冒烟（代码共享、四目标交叉构建通过）。
- **last_good.json fail-static**：W-17 已实现控制面侧降级（同目录快照、
  `degraded_readonly` 只读状态、写 API 503、readyz 报错）；无快照时仍显式
  启动失败。降级模式不伪造策略正文/审计，也不自动修复或替换损坏 DB，
  恢复仍需人工/备份流程；平台服务包装器对降级状态的自动告警未在真机验证。
- **Windows 管道超时**：HTTP server 的 Read/WriteTimeout 依赖 `net.Conn`
  deadline；当前 `pipeConn.Set*Deadline` 为 no-op，请求体 1MiB 上限仍由
  handler 强制。需真实 Windows 测试后补齐。
- **mTLS/远程模式**：W-18 已实现控制面侧 mTLS（证书链 + CN/DNS SAN ACL，
  可选叠加 Bearer）与 `cakectl` HTTPS 客户端参数；W-20 在 Linux daemon
  通过 SIGHUP 支持 `auth_token`/TLS 服务端证书/客户端 CA/ACL 原子热轮换
  （新握手/后续请求生效，失败保留旧凭证，监听地址/模式切换仍需重启）；
  W-23 新增可选 `tls_crl_file` CRL 吊销（PEM/DER、签名与有效期校验、握手
  拒绝被吊销/未覆盖证书、现有连接下一 HTTP 请求按当前 CRL 复查返回
  `403 auth.client_revoked`、SIGHUP 原子轮换失败保留旧 CRL）。Windows
  Service/Android 未接入各自的重载入口，运行期修改仍需重启；未实现 OCSP、
  按路径/动作 RBAC 或多租户；除 CRL 复查外已建立 TLS 连接不会因热轮换被
  强制断开。未在真实跨主机网络/Windows/Android 运行期验证，本机只做 Linux
  loopback TLS 测试与四目标交叉构建。
- **CRL 边界**：`tls_crl_file` 仅使用本地文件，不自动从 CRL Distribution
  Point 拉取/定时刷新，不实现 OCSP 或内置 CRL 签发；CRL 须在 `nextUpdate`
  前人工更新并 SIGHUP/重启，否则过期后新握手与后续请求 fail-closed 拒绝。
  CRL 只覆盖客户端证书；Windows/Android 未做真机 CRL 冒烟，仅四目标交叉
  构建。
- **G1 真实流量 e2e**：`fwdstack` 包转发未组装、`tun-cake` admin 协议不兼容，
  限速/autorate/分流/热更新/故障恢复真实流量断言尚未运行；当前只验证
  netns/veth/TUN 准备、真实 `tun-cake` 启动与 status、真实
  `cake-control` 控制面/指标冒烟。
- **覆盖率目标**：当前总覆盖率约 76.76%，W-16 起 CI 门槛为总覆盖率 75%
  与 telemetry 85%；多个核心包（server/store/platform/tuncake 等）仍低于
  85%，未用排除文件或虚高阈值伪报达标。
- **run-time 验证**：本环境为 Linux/amd64，只完成了交叉构建与 Linux
  单测/竞态测试；Windows Service/named pipe、Android AAR/VpnService 与
  systemd 实际启动需在对应 runner/真机验证。

## W-24 按路径/方法 RBAC 平台说明（追加）

- **通用能力**：`tls_rbac` 由纯 Go 的 `internal/config` 与
  `internal/server` 实现，随 Linux/Windows/Android 交叉构建共享；mTLS 传输
  在认证/CRL 复查后按客户端身份校验 HTTP 方法与规范化路径，拒绝返回
  `403 auth.rbac_forbidden`（RFC 7807）。未配置规则时保持 W-18 全局 ACL
  行为。
- **热轮换**：Linux daemon 的 `SIGHUP` 可原子更新 `tls_rbac`，失败保留旧
  规则；成功切换后现有 keep-alive 连接下一请求即生效。Windows Service 与
  Android 嵌入式入口仍未接入各自的重载信号/控制入口，运行期修改规则仍需
  重启。`listen`/传输模式/本地 socket 等结构性变更仍需重启。
- **未改变的平台边界**：真实 FlowOwner、DNS 代理、`wintun`/Android
  `FromFD`、Windows pipe deadline、OCSP 查询与多租户隔离仍未实现；G1 真实
  流量 e2e 继续如实 `blocked`（退出码 2）。W-24 仅完成 Linux loopback
  mTLS 真实握手/现有连接测试与四目标交叉构建，未做 Windows/Android 真机
  RBAC 冒烟。
