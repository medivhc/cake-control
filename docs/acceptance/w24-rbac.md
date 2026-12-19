# W-24 mTLS 按路径/方法 RBAC 验收记录

日期：2026-12-20
分支：`w24-next`（基于 `origin/main` `788e03f`）
范围说明：W-23 结束后，`README.md`、`docs/API.md`、`docs/DESIGN.md` 与
`docs/PLATFORMS.md` 均明确记录“按路径 RBAC 仍未实现”；本工作包补齐 mTLS
客户端按 HTTP 方法/路径授权，并纳入既有 SIGHUP 原子热轮换。文档同步严格
采用追加新分节/新条目方式，未改既有编号或重写主线章节；OCSP、多租户等
其余边界仍未实现。

## 交付

- **配置与规则编译（`internal/config/rbac.go`、`internal/config/config.go`）**：
  - 新增 `Config.TLSRBAC []RBACRule`（YAML/JSON `tls_rbac`），字段
    `client`/`methods`/`paths`；参与 `tls_rbac` 配置校验。
  - `CompileTLSRBAC` 要求 mTLS 已启用、每个 `tls_allowed_clients` 身份恰有
    一条规则、规则 client 在 ACL 中且不重复；methods 非空且为 HTTP token
    或 `*`（归一为大写）；paths 非空、以 `/` 开头、不含查询/片段，支持
    精确路径、`<prefix>/*` 前缀、`*`/`/*`；非法规则返回可定位错误。
  - `TLSRBAC.Allowed` 对请求路径执行 `path.Clean` 后匹配，未知/空客户端与
    nil 规则表默认拒绝；`<prefix>/*` 不匹配前缀本身。
- **请求级授权（`internal/server/rbac.go`、`internal/server/problems.go`）**：
  - `clientIdentity` 按 W-18 ACL 相同顺序从 `r.TLS.VerifiedChains` 叶证书
    选身份：Subject.CommonName 优先，其次 DNS SAN 命中的 ACL 名。
  - `enforceRBAC` 在 mTLS handler 链中位于 Bearer 与 CRL 复查之后、业务
    handler 之前；未配置 `tls_rbac` 直接放行；配置后未知身份或未授权方法/
    路径返回 `403` RFC 7807 `type=https://cake-control.local/errors/rbac-forbidden`、
    `code=auth.rbac_forbidden`，不调用业务 handler。
- **状态与热轮换（`internal/server/transport.go`、`cmd/cake-control/main.go`）**：
  - `transportState` 保存归一化 ACL 集合与编译后的 `*config.TLSRBAC`；
    `ListenReloadable` 与 `Reload` 先校验/编译再原子替换状态，失败保持旧
    规则/凭证不变。
  - daemon 的 `credentialsChanged` 与 `checkReloadable` 将 `TLSRBAC` 纳入
    TLS 凭证变更比较（`sameTLSRBAC`），TCP/mTLS 模式允许 SIGHUP 热轮换，
    本地模式或模式/监听地址变更仍要求重启。
  - mTLS handler 链更新为
    `dynamicBearer(enforceCRL(enforceRBAC(handler)))`；已建立 keep-alive
    连接的下一个请求按最新规则检查，移除 `tls_rbac` 恢复 W-18 全局 ACL。
- **测试（确定性，无 `time.Sleep`）**：
  - `internal/config/w24_rbac_test.go`：YAML/JSON 加载、合法规则与
    methods/paths/`/*`/`*` 匹配、路径规范化与 `..` 防绕过、nil/未知客户端
    拒绝，以及所有校验错误分支（缺 mTLS、空/未知/重复 client、缺少 ACL
    规则、空/非法 method、路径格式/查询/片段/通配符、空规则/空 ACL）。
  - `internal/server/w24_rbac_test.go`：
    - 真实 mTLS listener + HTTP 客户端：alice/bob/dave 不同方法与路径组合
      200/403 断言，403 响应含 `auth.rbac_forbidden` 且业务 handler 未被
      调用；未配置 RBAC 时全部放行。
    - Bearer 可选叠加 + 有效 CRL：缺 Bearer 401、Bearer 通过后被 RBAC 拒绝
      403、授权请求 200。
    - `ListenReloadable` 真实 TLS keep-alive 连接：初始 200；热重载收窄
      alice 路径后同一连接下一请求 403、另一路径 200；非法规则重载失败旧
      规则保留；清空 `tls_rbac` 后恢复全局通过。
    - `enforceRBAC` 直接分支：允许/路径清理/穿越拒绝/方法拒绝/未知身份/
      缺失 TLS/无规则 state；非 mTLS 模式配置/重载 `tls_rbac` 被拒绝。
  - `cmd/cake-control/w24_test.go`：mTLS 模式允许 `tls_rbac` 方法/路径变更
    与移除热重载，本地模式修改返回 `require restart`，`sameTLSRBAC` 各差异
    分支。
- **文档（仅追加）**：`README.md`、`docs/API.md`、`docs/DESIGN.md`、
  `docs/PLATFORMS.md` 末尾追加 W-24 新分节/条目；新增本验收记录；未修改
  既有编号或重写主线新增章节，未创建 `LICENSE`。

## 依赖与兼容性

- `go.mod`/`go.sum` 无变更，仅使用 Go 标准库与既有依赖。
- 未配置 `tls_rbac` 时 mTLS 行为与 W-18/W-23 完全一致；配置后对授权请求
  透明放行，未授权请求 fail-closed 返回 403。
- 不修改 Store/DataPlane/SSE/迁移/CLI 契约；不改变 `tls_allowed_clients`
  身份选择、CRL 复查与 Bearer 校验顺序。

## 验证命令与实测结果（Linux/amd64）

```bash
gofmt -l .                              # 空（通过）
go vet ./...                            # 通过
go test ./... -count=1                  # 全部通过
bash scripts/check.sh                   # 退出码 0（覆盖率门槛/race/四目标构建）
TUN_CAKE_BIN=... FWDSTACK_BIN=... bash scripts/e2e-netns.sh
                                        # exit 2：overall=blocked（不伪报通过）
```

实测结果（Linux/amd64）：`scripts/check.sh` 退出码 0，覆盖率门槛通过：
总覆盖率 77.12%（门槛 75%）、`internal/telemetry` 98.39%（门槛 85%）、
`internal/config` 91.41%、`internal/server` 75.56%、`cmd/cake-control`
60.87%；race 测试通过；linux/amd64、linux/arm64、windows/amd64、
android/arm64 四目标 `CGO_ENABLED=0` 交叉构建通过。`e2e-netns.sh` 退出码 2
（`overall=blocked`）：prerequisites/netns/TUN/tuncake_start/runtime 与
`control_plane_smoke`（healthz/version/state/stats/metrics 200）通过，
`fwdstack_forwarding`、`tuncake_admin_protocol` 不兼容与 G1 场景如实
`blocked`，未伪报全绿。`go.mod`/`go.sum` 无变更，未创建 `LICENSE`。
