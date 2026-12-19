# W-20 TCP/mTLS 传输凭证在线热轮换验收记录

日期：2026-12-19
分支：`w20-next`（基于 `origin/main` `a0be4f4`）
范围说明：issue #1 仅记录 W-01 总体设计评审；W-20 选取仓库文档中明确标注
未实现的“在线证书/凭证热轮换”缺口（W-18 结束时 `README.md`、`docs/API.md`、
`docs/PLATFORMS.md`、`docs/DESIGN.md` 均记录 `auth_token`/TLS 变更需重启、
SIGHUP 显式拒绝）。本工作包补齐 TCP/mTLS 传输凭证的在线原子热轮换。

## 交付

- **可重载传输（`internal/server/transport.go`）**：
  - 新增 `ListenReloadable(cfg, handler) (*ReloadableTransport, error)`；
    既有 `server.Listen(cfg, handler)` 签名与启动期行为不变，内部委托
    `ListenReloadable`。
  - `ReloadableTransport` 保存 listener、mode（local/plain TCP/mTLS）、
    listen/socket 标识及一个 `atomic.Pointer[transportState]`，state 包含
    `tlsConfig` 与 `authToken`，两者成组原子切换。
  - mTLS listener 的 `GetConfigForClient` 在每次新 TLS 握手读取当前
    `tlsConfig`（包含服务端证书/私钥、断言客户端 CA、ACL 白名单与最低
    TLS 1.2）；明文 TCP 与 mTLS 可选 Bearer 改为 `dynamicBearer`，每个
    HTTP 请求读取当前 state 中的 token。
  - `Reload(next config.Config)`：
    - 校验传输模式、`listen` 地址与本地 socket 路径不可变；
    - TCP/mTLS 先完整调用 `serverTLSConfig` 加载并校验新证书、私钥、
      客户端 CA 与 ACL，成功后一次性替换 state；文件缺失/解析失败/证书
      与私钥不匹配/CA 无有效 PEM/ACL 为空均返回错误且不改变旧 state；
    - 明文 TCP 要求新 `auth_token` 非空，成功后原子替换；
    - 本地 socket 模式不接受 `auth_token` 热变更，返回错误；
    - nil receiver 显式报错。
  - 生效边界：新 TLS 握手使用新证书/CA/ACL，后续请求使用新 Bearer token；
    已建立的 TLS 连接/HTTP keep-alive 会话不强制断开，仍保持握手时身份
    直至连接关闭。
- **daemon 配置重载（`cmd/cake-control`）**：
  - `daemon` 持有当前 `*server.ReloadableTransport`；`serve` 改用
    `server.ListenReloadable`，并在启动日志中保持 `tls` 字段。
  - `reload()` 在锁内读取配置、执行 `checkReloadable` 与
    `transport.Reload(loaded)`；只有全部成功才更新 `d.cfg`、`log_level`
    与凭证，失败返回错误且不修改任何生效状态；成功轮换凭证时记录日志
    （仅记录 TLS 是否启用与 ACL 条目数）。
  - `checkReloadable`：TCP 模式下允许 `auth_token` 与
    `tls_cert_file`/`tls_key_file`/`tls_client_ca_file`/
    `tls_allowed_clients` 变更；仍拒绝 `db_path`/`socket`/`listen`/
    `dataplane_socket`、明文 TCP 与 mTLS 模式切换、本地模式修改
    `auth_token`/TLS 字段，以及 tick/apply_timeout/require_dataplane/
    retention 变更（显式 `require restart`）。
- **测试（确定性，无 `time.Sleep`）**：
  - `internal/server/transport_reload_test.go`：
    - 明文 TCP 轮换 `auth_token`：旧 token 由 200 变 401，新 token 200；
      空 token、`listen` 变更、传输模式切换、nil transport 均拒绝且旧
      token 继续有效。
    - mTLS 组合轮换：客户端 CA + 服务端证书 + ACL + 可选 Bearer 一并
      替换后，旧 CA 客户端握手失败、新客户端旧 Bearer 401/新 Bearer 200。
    - 仅服务端证书轮换：通过真实 TLS 握手比较叶证书 DER，确认新握手拿到
      新证书；仅 ACL 轮换：旧客户端被拒、新 ACL 客户端 200。
    - 失败重载保持旧凭证：不存在证书、空 ACL、缺失客户端 CA 均失败且
      上一份生效凭证继续工作；`badACL`/`badCA` 覆盖 `serverTLSConfig`
      失败分支。
  - `cmd/cake-control/main_test.go`：
    - 更新 `checkReloadable` 用例：本地模式仍拒绝 `auth_token`/TLS 变更；
      TCP 模式允许 token 与完整 mTLS 凭证/ACL 轮换；明文与 mTLS 模式切换
      被拒绝。
    - 新增 `TestDaemonHotReloadsTCPToken`：启动真实 daemon 与 TCP listener，
      原子轮换配置中的 Bearer token 后旧 token 401/新 token 200；变更
      `listen` 被拒绝且生效 token 不变。
- **文档**：同步更新 `README.md`、`docs/API.md`（新增“传输凭证热轮换
  （W-20）”并更新 W-18 轮换边界与运行时配置说明）、`docs/DESIGN.md`
  （§10.1/§10.5/§12/§15）、`docs/PLATFORMS.md`（能力表、平台边界与覆盖率）
  及本记录；未创建 `LICENSE`。

## 依赖与兼容性

- `go.mod`/`go.sum` 无变更，仅使用标准库 `crypto/tls`/`crypto/subtle`/
  `sync/atomic` 与既有依赖；四目标 `CGO_ENABLED=0` 交叉构建通过。
- `server.Listen` 返回类型/签名与原有启动期语义保持不变；新增
  `ListenReloadable` 为 `internal/server` 内部类型，无公共包签名泄漏。
- 明文 TCP 与 mTLS 的握手/认证语义保持 W-18 契约；唯一行为变化是 TCP 模式
  下凭证变更由 SIGHUP 原子生效，而非返回 require restart（本地模式与结构性
  字段仍拒绝并要求重启，符合文档边界更新）。
- `cakectl` 客户端无需改动；热轮换对客户端透明（新握手/新请求使用新凭证）。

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

- 覆盖率门槛：**总覆盖率 76.30%（最低 75%）**；**`internal/telemetry`
  98.39%（最低 85%）**；`internal/server` 70.6%、`cmd/cake-control` 59.4%。
- 四目标 `CGO_ENABLED=0 go build ./...` 全部通过：`linux/amd64`、
  `linux/arm64`、`windows/amd64`、`android/arm64`。
- e2e 实测：`overall=blocked`、退出码 2（与 W-15..W-19 相同：上游
  `fwdstack` 包转发未组装、`tun-cake` 1.2.0 control socket 协议不兼容），
  不伪报通过。
- `git diff --check` 通过；`go.mod`/`go.sum` 无 diff；无 `LICENSE`。

## 明确未实现 / 未验证（不伪报）

- **吊销与连接失效**：未实现 CRL/OCSP 即时吊销；已建立 TLS 连接/HTTP
  keep-alive 会话不会因 SIGHUP 热轮换被强制断开，旧客户端身份保持到连接
  关闭；需要立即撤销现有会话时仍应重启服务或断开连接。
- **平台重载入口**：运行期热重载仅由 Linux daemon 的 `SIGHUP` 触发；
  Windows Service 与 Android 嵌入式路径共用 `ReloadableTransport` 的 Go
  代码但未接入服务控制/库重载入口，运行期修改仍要求重启。仅在本机
  Linux/amd64 做真实 listener/TCP/TLS 测试，未做 Windows/Android 真机验证。
- **结构性变更**：`listen`/`socket`/传输模式切换/DB/数据面地址/tick/
  apply_timeout/require_dataplane/retention 仍需重启；本地 socket/named pipe
  的 `auth_token`/TLS 字段不支持热更新（本地模式本身不启用这些凭证）。
- **mTLS 高级能力**：CRL/OCSP、按路径/动作 RBAC、多租户、多实例/跨进程
  凭证广播未实现；ACL 仍为连接级全局管理客户端身份，不支持按路径授权。
- **G1 真实流量场景未运行**：`fwdstack` 包转发尚未组装；`tun-cake` 1.2.0
  admin socket 协议不兼容；限速/autorate/分流/热更新/故障恢复真实流量断言
  仍 blocked，由确定性单测 + fake 数据面失败注入覆盖控制面逻辑。
- **其余既有边界**：真实 FlowOwner、DNS 代理、`wintun`/Android `FromFD`、
  Windows pipe deadline、在线 `db migrate` 仍未实现（与 W-14..W-19 相同）。
- **覆盖率 ≥85% 阶段目标未全部达成**：总覆盖率 76.30% 高于非回归门槛 75%，
  多个核心包仍低于 85%，未用排除文件或虚高阈值伪造达标。
- D12 未裁决，未创建 `LICENSE`。
