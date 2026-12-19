# W-23 mTLS `tls_crl_file` 客户端证书吊销验收记录

日期：2026-12-20
分支：`w23-next`（基于 `origin/main` `8204fbc`）
范围说明：issue #1 仅记录 W-01 总体设计评审；W-23 选取仓库文档中明确标注
未实现的 mTLS 证书吊销缺口（W-18/W-20 结束时 `docs/DESIGN.md`、`docs/API.md`、
`docs/PLATFORMS.md` 与验收记录均记录“CRL/OCSP 未实现”）。本工作包补齐基于
本地 CRL 文件的客户端证书吊销，OCSP 仍明确未实现。

## 交付

- **配置（`internal/config/config.go`）**：
  - 新增可选字段 `tls_crl_file`（YAML/JSON `tls_crl_file`），参与
    `TLSConfigured()`；未同时配置 `listen` 与 mTLS 证书/密钥/客户端 CA/ACL
    时配置校验失败。
- **CRL 加载与校验（`internal/server/transport.go`）**：
  - 解析 PEM `X509 CRL`（同一文件可含多个 CRL，覆盖多个客户端 CA）或单个
    DER CRL；文件缺失/损坏/无 CRL 解析失败。
  - 要求 CRL issuer 命中 `tls_client_ca_file` 中 CA 且签名由该 CA 验证通过；
    要求 `nextUpdate` 存在且当前时间位于 `[thisUpdate, nextUpdate)`；同一
    签发 CA 的重复 CRL 拒绝。
  - 以签发 CA 证书指纹（SHA-256）索引 CRL，避免同 Subject 不同 CA 混淆 CRL
    覆盖范围；启动/重载校验失败返回明确错误，不降级放行。
  - `VerifyConnection` 在证书链与 ACL 之外检查客户端叶证书：序列号命中 CRL
    则握手失败；叶证书签发 CA 未被任何已加载 CRL 覆盖时同样 fail-closed
    拒绝；CRL 有效性在握手时按当前时间再次检查。
  - 新增 `enforceCRL` 请求中间件：TLS 模式下每个 HTTP 请求（含已建立
    keep-alive 连接）用 `r.TLS.VerifiedChains` 与当前传输状态中的 CRL 复查，
    被吊销/未覆盖/CRL 失效在业务 handler 前返回 `403` RFC 7807
    `type=https://cake-control.local/errors/client-revoked`、
    `code=auth.client_revoked`。
- **热轮换（`internal/server/transport.go`、`cmd/cake-control/main.go`）**：
  - `serverTLSConfig` 同时返回解析后的 TLS 配置与 CRL 映射；构造与
    `Reload` 均原子替换 `transportState`（含 `crls`），任一步失败保持旧
    证书/CA/ACL/CRL 不变。
  - daemon `checkReloadable`/`credentialsChanged` 将 `tls_crl_file` 纳入
    TLS 字段：TCP/mTLS 模式允许 SIGHUP 热轮换，本地模式/模式切换仍要求重启。
- **测试（确定性，无 `time.Sleep`）**：
  - `internal/server/w23_crl_test.go`：
    - PEM 与 DER CRL：吊销序列号 10 的客户端握手/请求被拒绝，未吊销客户端
      200 通过（真实 TLS listener + HTTP 客户端）。
    - 多 CA 覆盖：客户端 CA 文件包含两个 CA、CRL 只覆盖其中一个时，未覆盖
      CA 签发的客户端证书被拒绝，覆盖 CA 的未吊销证书通过。
    - 非法 CRL 配置：缺失文件、损坏数据、过期、未生效、非配置 CA 签名均在
      监听构造失败，错误信息可定位；合法 CRL 正常启动。
    - 热重载与现有连接：先建立真实 TLS keep-alive 连接并请求 200；写入吊销
      CRL 后 `Reload`，同一连接下一请求返回 `403 auth.client_revoked`，新连接
      无法被服务；未吊销客户端继续 200；再次重载空 CRL 后同连接恢复 200；
      损坏 CRL 重载失败且旧 CRL 继续生效。
    - 单元覆盖：`checkClientCert` 被吊销、CRL 过期/未生效、未覆盖、同
      Subject 不同 CA（证书指纹区分）与 nil issuer 分支。
  - `internal/config/w23_test.go`：`tls_crl_file` 参与 `TLSConfigured`、
    缺少 mTLS 材料被拒绝、YAML 加载字段。
  - `cmd/cake-control/w23_test.go`：`checkReloadable` 允许添加/轮换
    `tls_crl_file`，本地模式修改仍要求重启。
- **文档**：更新 `README.md`、`docs/API.md`（远程 mTLS、新增“CRL 证书吊销
  （W-23）”、W-20 热轮换字段/生效时机/边界）、`docs/DESIGN.md`（§10.1、
  §10.5、§12 变更注记、§15 映射）、`docs/PLATFORMS.md`（状态、能力表、
  SIGHUP 说明、mTLS/CRL 边界、覆盖率）与本记录；未创建 `LICENSE`。

## 依赖与兼容性

- `go.mod`/`go.sum` 无变更，仅使用 Go 标准库与既有依赖。
- 未配置 `tls_crl_file` 时 mTLS 行为与 W-18/W-20 完全一致；配置后仅增加对
  客户端证书吊销/覆盖/CRL 有效期的 fail-closed 校验。
- 不修改 `Store`/DataPlane/CLI 契约；不改变 SSE/政策/迁移端点。
- 已建立连接不强制断开；CRL 轮换后其下一 HTTP 请求按新 CRL 复查，其他
  证书/CA/ACL 轮换仍在后续 TLS 握手生效。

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

- 覆盖率门槛：**总覆盖率 76.76%（最低 75%）**；**`internal/telemetry`
  98.39%（最低 85%）**；`internal/server` 74.72%、`internal/store` 69.66%、
  `cmd/cakectl` 75.70%、`control` 75.43%、`cmd/cake-control` 59.35%。
- 四目标 `CGO_ENABLED=0 go build ./...` 全部通过：`linux/amd64`、
  `linux/arm64`、`windows/amd64`、`android/arm64`。
- e2e 实测：`overall=blocked`、退出码 2（与 W-15..W-22 相同：上游
  `fwdstack` 包转发未组装、`tun-cake` 1.2.0 control socket 协议不兼容），
  不伪报通过。
- `git diff --check` 通过；`go.mod`/`go.sum` 无 diff；无 `LICENSE`。

## 明确未实现 / 未验证（不伪报）

- **OCSP 未实现**：不发起 OCSP 查询/装订；仅支持本地 CRL 文件。
- **不自动刷新 CRL**：不解析 CRL Distribution Point、不后台拉取或定期重载；
  CRL 过期后新握手与后续 HTTP 请求 fail-closed 拒绝，需运维在 `nextUpdate`
  前更新文件并 `SIGHUP`/重启。
- **不提供 CRL 签发工具**：CRL 由外部 CA/运维签发后放入
  `tls_crl_file`；文件权限与原子替换由运维负责。
- **覆盖范围**：只吊销客户端证书；服务端证书吊销/客户端证书透明日志等不在
  本工作包内；同 Subject 的不同 CA 通过签名验证与证书指纹区分。
- **平台验证**：Linux/amd64 完成单测、race、真实 TLS 握手、真实 HTTP
  keep-alive 连接复查与传输热重载测试；Windows/Android 仅四目标交叉构建，
  未做真机 CRL 冒烟，也未接入各自运行期重载入口。
- **其余既有边界**：真实 FlowOwner、DNS 代理、`wintun`/Android `FromFD`、
  Windows pipe deadline、按路径 RBAC、SSE 续传的实时事件边界等仍未实现；
  `fwdstack` 包转发未组装、`tun-cake` admin 协议不兼容，G1 真实流量断言仍
  blocked。
- **覆盖率 ≥85% 阶段目标未全部达成**：总覆盖率 76.76% 高于非回归门槛 75%，
  多个核心包仍低于 85%，未用排除文件或虚高阈值伪造达标。
- D12 未裁决，未创建 `LICENSE`。
