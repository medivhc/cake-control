# W-18 远程 mTLS 与控制面传输加固验收记录

日期：2026-12-19
分支：`w18-next`（基于 `origin/main` `11d10ec`）
范围说明：issue #1 仅记录 W-01 总体设计评审；W-18 依据仓库文档中明确标注
“mTLS/远程模式未实现”的缺口（`README.md`、`docs/API.md`、`docs/PLATFORMS.md`、
`docs/DESIGN.md §10.1/§10.5`）确定工作包。

## 交付

- **配置（`internal/config`）**：
  - 新增 `tls_cert_file`、`tls_key_file`、`tls_client_ca_file`、
    `tls_allowed_clients`（JSON/YAML snake_case）。`Config.TLSConfigured()`
    表示任一 TLS 字段非空。
  - 校验规则：TLS 字段必须成组出现且要求非空 `listen`；四个 TLS 字段
    缺一即拒绝；ACL 必须非空且条目不能为空白；非 loopback `listen` 未启用
    mTLS 仍拒绝；loopback 无 TLS 仍要求 `auth_token`；mTLS 模式可不配置
    `auth_token`，配置后作为额外 Bearer 因子；原有 loopback TCP 开发模式
    与本地 socket 配置保持兼容。
- **服务端传输（`internal/server/transport.go`）**：
  - `server.Listen` 在 `TLSConfigured()` 时加载服务端 cert/key 与客户端 CA，
    构造最低 TLS 1.2 的 `tls.Config`：`RequireAndVerifyClientCert` 强制校验证书
    链，`VerifyConnection` 校验客户端 leaf 的 Subject.CommonName 或任一
    DNS SAN 是否精确命中 `tls_allowed_clients`；不匹配/无证书/错误 CA 在握手
    阶段拒绝。返回 `tls.Listener`，handler 在配置了 `auth_token` 时额外套用
    `RequireBearer`。
  - TLS 文件缺失、cert/key 不匹配、CA 无有效 PEM、ACL 为空、TLS 无 `listen`、
    对本地 socket 配置 TLS 字段均显式失败，不降级为明文或免认证。
  - 未配置 TLS 的 loopback TCP 开发模式与本地 Unix socket/named pipe 行为
    不变（`RequireBearer`/`SO_PEERCRED`/ACL 原测试继续通过）。
- **CLI（`cmd/cakectl`）**：
  - 全局参数新增 `--ca PATH`、`--client-cert PATH`、`--client-key PATH`
    （允许子命令前后任意位置），仅允许与 `--server https://...` 搭配；
    用于 `http://` 或本地 `--socket` 返回用法错误退出 2；`--client-cert` 与
    `--client-key` 必须成对。
  - HTTPS 客户端使用独立 `http.Transport` + 最低 TLS 1.2；`--ca` 加载私有
    根 CA，客户端证书由 `tls.LoadX509KeyPair` 加载；不提供跳过服务端校验的
    开关；错误 CA/缺失证书错误映射为用法错误并输出原因。
- **daemon 配置重载（`cmd/cake-control`）**：
  - `serve` 日志增加 `tls` 字段。
  - `checkReloadable` 新增 `auth_token` 与全部 `tls_*` 字段（含 ACL 顺序/
    内容）变更检查，SIGHUP 时显式返回 require restart，避免旧 listener 继续
    使用旧凭证而伪造重载成功；`log_level` 热更新保持不变。
- **测试辅助与测试**：
  - `internal/testutil/pki.go`：仅测试用 ECDSA P-256 一次性 CA/服务端/客户端
    证书生成辅助，无外部依赖。
  - `internal/config/config_test.go`：TLS 缺 listen/部分字段/缺 CA/空 ACL
    拒绝；非 loopback 远程 mTLS 无 token 通过；loopback mTLS+token 通过；
    YAML 加载 TLS 字段；默认不启用 TLS。
  - `internal/server/transport_tls_test.go`：真实 TLS listener 下允许的 CN
    客户端与 DNS SAN 客户端成功；未列入 ACL 的 CN、无客户端证书、非受信 CA
    均握手拒绝；mTLS+Bearer 组合缺 Bearer 返回 401、带正确 Bearer 返回 200；
    缺 cert/key、缺 CA、部分 TLS、空/空白 ACL、TLS 无 listen、非法 CA PEM、
    nil handler 全部启动失败。
  - `cmd/cakectl/w18_test.go`：经真实 `server.Listen` mTLS 端点用
    `--ca/--client-cert/--client-key` 成功访问；缺客户端证书失败；TLS 参数
    用于 http/local socket/缺成对 cert/key 返回用法错误；非法 CA/不存在证书
    返回用法错误；全局参数提取覆盖新参数与缺值分支。
  - `cmd/cake-control/main_test.go`：`auth_token`、TLS 证书路径、ACL 变更
    重载被拒绝；`log_level` 热更新仍允许。既有配置加载/TCP 测试继续通过。
  - 新增测试均为本地临时证书与内存 listener，无 `time.Sleep`。
- **文档**：同步更新 `README.md`、`docs/DESIGN.md`（§10.1/§10.5/§12/§15）、
  `docs/API.md`（W-18 章节与 CLI 全局参数）、`docs/PLATFORMS.md`（能力表、
  边界与覆盖率）及本记录；未创建 `LICENSE`。

## 依赖与兼容性

- `go.mod`/`go.sum` 无变更，仅使用 Go 标准库 `crypto/tls`、`crypto/x509`
  与既有依赖；四目标 `CGO_ENABLED=0` 构建通过。
- 既有 HTTP/JSON wire 协议与本地 socket/Windows pipe 认证不变；TCP dev mode
  仍要求 loopback + `auth_token`。新增配置字段采用 snake_case，旧配置文件
  不受影响。
- 新增代码均位于 `internal/*` 与 CLI 参数，无 `internal/*` 类型泄漏到公共包。
- 热重载行为收紧：此前 `auth_token` 变更会被接受但 listener 不生效，现在
  显式 require restart（安全修复）。

## 验证命令与实测结果（Linux/amd64）

```bash
gofmt -l .                              # 空（通过）
go vet ./...                            # 通过
go test ./... -count=1                  # 全部通过
go test -race ./... -count=1            # 全部通过
bash scripts/check.sh                   # 退出码 0（覆盖率门槛/race/四目标构建）
bash scripts/e2e-netns.sh               # exit 2：overall=blocked（不伪报通过）
```

- 覆盖率门槛：**总覆盖率 76.10%（最低 75%）**；**`internal/telemetry`
  98.39%（最低 85%）**；`internal/config` 88.46%、`internal/server` 68.38%、
  `cmd/cakectl` 73.59%、`cmd/cake-control` 57.64%。
- 四目标 `CGO_ENABLED=0 go build ./...` 全部通过：`linux/amd64`、
  `linux/arm64`、`windows/amd64`、`android/arm64`。
- e2e 实测：`overall=blocked`、退出码 2（7 passed / 7 blocked / 0 failed）；
  `control_plane_smoke` 通过，5 个 G1 真实流量场景仍 blocked。
- `git diff --check` 通过；`go.mod`/`go.sum` 无 diff；无 `LICENSE`。

## 明确未实现 / 未验证（不伪报）

- **mTLS 高级能力**：未实现在线证书/ACL 热轮换（变更需重启）、CRL/OCSP、
  按路径/动作 RBAC、多租户或客户端证书吊销列表；ACL 身份是连接级全局管理
  身份，不区分读写权限。
- **运行期验证边界**：仅在 Linux/amd64 上完成 loopback TLS/mTLS 单测与
  `cakectl` 客户端端到端测试；未验证真实跨主机网络、代理/防火墙场景，
  Windows/Android 仅完成交叉构建与共用 Go TLS 代码路径，不等同真机运行
  验证。
- **G1 真实流量场景未运行**：`fwdstack` 包转发尚未组装；`tun-cake` 1.2.0
  admin socket 协议不兼容；限速/autorate/分流/热更新/故障恢复真实流量断言
  仍 blocked，由确定性单测 + fake 数据面失败注入覆盖控制面逻辑。
- **其余既有平台边界**：真实 FlowOwner、DNS 代理、`wintun`/Android
  `FromFD`、Windows pipe deadline 仍未实现/未验证（与 W-14..W-17 相同）。
- **覆盖率 ≥85% 阶段目标未全部达成**：总覆盖率 76.10% 高于非回归门槛 75%，
  多个核心包仍低于 85%，未用排除文件或虚高阈值伪造达标。
- D12 未裁决，未创建 `LICENSE`。
