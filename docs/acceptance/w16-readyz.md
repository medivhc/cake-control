# W-16 readyz 联合健康检查 / 覆盖率加固验收记录

日期：2026-12-19
分支：`w16-readyz-coverage`（基于 `origin/main` `3840675`）

## 交付

- **`/v1/readyz` 联合健康检查** `internal/server/server.go`：
  - 保留既有的 `503 server.not_ready` RFC 7807 形状与成功响应
    `200 {"status":"ready"}`；`detail` 返回首个失败原因（不再只说 reconciler 未 applied）。
  - 检查顺序：reconciler 已接线且 `applied` → SQLite 迁移完整且可写 →
    active policy 可读取并能按当前数据面能力重新编译（无 error 诊断）→
    `require_dataplane` 开启时至少一个数据面快照成功且未报告 unavailable →
    autorate 无连续 apply 失败。
  - `require_dataplane` 默认 `true`，可在 YAML/JSON 配置或
    `control.Options.RequireDataPlane` 显式关闭（嵌入式/无数据面模式）；
    SIGHUP 重载时变更该字段按 require restart 拒绝。
  - `store.ReadyChecker` 为可选探针接口，未修改既有 `store.Store` 接口，
    保持既有替身/契约兼容；不支持探针的 store 返回明确 503。
- **SQLite 就绪探针** `internal/store/ready.go`：
  - 读取嵌入迁移文件及 `schema_migrations`，核对所有预期版本、名称/checksum，
    并检测缺失或多余版本；
  - 通过 `BEGIN IMMEDIATE` + 对 `active_state` 的无副作用 UPDATE + ROLLBACK
    验证数据库可写，不改变任何持久状态、不留下事件；
  - 只读、关闭、未迁移、checksum 被篡改或存在未知版本的数据库均显式失败。
- **autorate 健康快照** `internal/autorate/controller.go` /
  `control/control.go`：新增 `ConsecutiveApplyFailures`/
  `AutorateConsecutiveFailures` 返回失败链路计数副本；存在连续 apply 失败或
  fail-safe 关闭时 readyz 返回 503。
- **测试（全部确定性，无新增 `time.Sleep`）**：
  - `internal/server/w16_test.go`：readyz 成功、reconciler 缺失/pending、
    store 不支持探针、DB 未迁移、active policy 编译失败、数据面 registry
    缺失/为空/不可用、关闭 `require_dataplane` 后跳过、autorate 连续失败；
  - `internal/store/ready_test.go`：探针成功且无副作用、未迁移/缺行、
    checksum 篡改、未知版本、关闭/只读数据库；
  - `internal/autorate/ready_test.go` 与 `control/w15_test.go` 增补：
    连续失败计数/副本语义、autorate fail-safe 后 readyz 503；
  - `internal/config/config_test.go`、`cmd/cake-control/main_test.go`：
    `require_dataplane` 默认值/显式关闭与重载拒绝；
  - 覆盖率加固：补强 `internal/event`（100%）、`internal/pipe`（100%，非
    Windows 显式拒绝）、`internal/clock`（88.3%）、`internal/platform/linux`
    （100%）、`internal/platform` Linux 路径/本地拨号/服务取消、以及
    `internal/dataplane/tuncake` InProc 适配器（74.6%）。
- **覆盖率门槛** `scripts/coverage-gate.sh`：总覆盖率非回归门槛从 W-15 的
  72% 收紧为 **75%**；`internal/telemetry` 维持 ≥85%。核心包 ≥85% 仍是
  阶段目标，未排除文件或虚报。
- **文档**：同步 `docs/DESIGN.md`（§11.2 联合检查、§12 覆盖/G1 边界、§15
  映射）、`docs/API.md`（健康检查章节、配置与 observability 边界）、
  `docs/PLATFORMS.md`、`README.md` 与本记录。未创建 `LICENSE`。

## 依赖与兼容性

- `go.mod`/`go.sum` 未变更，未新增依赖。
- 既有 wire JSON/错误形状、`PeerAllowed(nil)==false`、handler 单测免认证、
  W-13 rules/policy 行为与 autorate/telemetry 接口保持兼容。
- 未修改 `main`，仅工作于 `w16-*` 分支。

## 验证命令与实测结果（Linux/amd64）

```bash
gofmt -l .                              # 空（通过）
go vet ./...                            # 通过
bash scripts/check.sh                   # 通过（覆盖率门槛、race、四目标构建）
bash scripts/e2e-netns.sh               # exit 2：overall=blocked（不伪报通过）
```

- `go test ./... -count=1`：全部通过。
- `go test -race ./... -count=1`：全部通过（无 race）。
- 覆盖率门槛：**总覆盖率 75.45%（4675/6196，最低 75%）**；
  **`internal/telemetry` 98.39%（429/436，最低 85%）**。
- 四目标交叉构建均为 `CGO_ENABLED=0 go build ./...` 通过：
  `linux/amd64`、`linux/arm64`、`windows/amd64`、`android/arm64`。
- e2e 实测报告 `out/e2e-20261219T084255Z.json`：
  `overall=blocked`、`exit_code=2`，**7 passed / 7 blocked / 0 skipped /
  0 failed**：
  - passed：prerequisites、build_cake_control、tuncake_binary（1.2.0）、
    netns_tun（真实 netns/veth/TUN 创建删除）、tuncake_start（真实
    tun-cake 运行）、tuncake_runtime（status 返回 snapshot）、
    control_plane_smoke（真实 cake-control：healthz/version/state/stats/
    metrics 均 200）；
  - blocked：fwdstack_forwarding（构建声明 “packet forwarding is not
    assembled in this build”）、tuncake_admin_protocol（真实 socket 返回
    `unknown op "hello" (want status|flows)`）、g1_rate_limit /
    g1_autorate / g1_rules / g1_hot_update / g1_failure_recovery。
- 清理检查：脚本退出后无残留本脚本创建的 netns/daemon/tun-cake 进程。

### 逐包覆盖率（同一 coverprofile 统计，仅列低于 85% 的包）

| 包 | 覆盖率 |
|---|---|
| `internal/testutil` | 43.1% |
| `internal/platform` | 54.8% |
| `cmd/cake-control` | 56.1% |
| `internal/store` | 60.2% |
| `internal/server` | 65.2% |
| `api/v1` | 67.2% |
| `cmd/cakectl` | 71.0% |
| `internal/dataplane/fwdstack` | 71.6% |
| `control` | 73.4% |
| `internal/dataplane/tuncake` | 74.6% |
| `mobile` | 75.0% |
| `internal/autorate` | 76.3% |
| `internal/policy` | 76.9% |
| `internal/reconcile` | 78.1% |
| `internal/dataplane` | 83.7% |
| `internal/rules` | 84.5% |
| `internal/config` | 84.6% |

达到 85% 的包：`internal/clock` 88.3%、`dataplane` 92.3%、
`internal/telemetry` 98.4%，以及 100% 的 `internal/audit`、`internal/event`、
`internal/pipe`、`internal/platform/linux`。

## 明确未实现 / 未验证（不伪报）

- **G1 真实流量场景未运行**：`fwdstack` 包转发尚未组装；`tun-cake` 1.2.0
  自带 control socket 是 `status`/`flows` 查询协议，不是 cake-control
  `hello/describe/apply/snapshot` admin JSON-line 协议。因此限速、autorate、
  分流、热更新、故障恢复真实数据面流量断言继续 blocked；控制面健康检查/
  可观测性由确定性单测 + fake 数据面失败注入验证，e2e 只验证真实环境准备、
  tun-cake 启动/status 与 cake-control 冒烟。未构造虚假 G1 通过结论。
- **覆盖率 ≥85% 阶段目标未全部达成**：总覆盖率 75.45% 高于收紧后的 75%
  门槛，但上表多个核心包仍低于 85%；未用虚高阈值或排除文件伪造达标。
- **Windows/Android 运行期**：本环境仅 Linux/amd64；Windows Service/SCM 与
  named pipe ACL 实际读写、Android gomobile AAR/VpnService 仍需对应 runner/
  真机。`scripts/windows-smoke.ps1` 仅做构建检查。
- **延续 W-14/W-15 边界**：真实 platform FlowOwner、DNS 代理、
  `wintun`/Android `FromFD` 数据面后端、`last_good.json` fail-static、
  mTLS/远程模式、Windows pipe deadline 仍未实现；D12 未裁决，未创建
  `LICENSE`。
