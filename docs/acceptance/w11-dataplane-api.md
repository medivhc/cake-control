# W-11 数据面控制 API 验收记录

日期：2026-12-14
分支：`w11-dataplane-api`（基于 `origin/main` `a1f96ea`，含 W-02/W-03/W-10）

## 交付

### 1. 冻结的数据面 DTO 与协议

- `dataplane/protocol.go`：`ProtoVersion=1`、单条消息 1 MiB 上限、
  `ApplyRequest.Validate()`（generation>0、幂等键必填且 ≤200B、
  config.link/config 互斥校验）。
- `api/v1.Capabilities.Validate()`：proto 必须为 1、`tin_order` 必须是
  `0..tins-1` 的排列；`HasFeature` 只按能力位判断。
- `internal/dataplane/tuncake/protocol.go`：admin `proto=1` 的
  `hello/describe/apply/snapshot/subscribe/ping` 请求/响应 wire 字段。
- `dataplane/protocol_test.go` 用 golden JSON 锁定字段名与 `omitempty`
  行为；重命名/删除字段必须升 `proto=2`。

### 2. tun-cake Unix admin 客户端

`internal/dataplane/tuncake/unix.go`：

- 单行 JSON、Unix socket、请求/响应各 1 MiB 上限；
- `hello` 协商 capabilities，校验 proto/tin_order；
- `apply` 透传 generation / expected_generation / idempotency_key / dry_run；
- `conflict`→`ErrConflict`、`unavailable/timeout/busy/retryable`→
  `ErrUnavailable`、`unsupported/unknown_op/bad_proto`→`ErrUnsupported`、
  `requires_restart/structural_change`→`ErrRequiresRestart`；
- apply 超时/响应丢失后**只**用 `describe` 对账：generation 等于目标→成功，
  等于旧代际/0→不可用，其他→冲突；不盲目重发 apply；
- 响应 id 不匹配、proto 不兼容、超限响应均显式失败。

`internal/dataplane/tuncake/inproc.go` 同步校验 capabilities 与 apply 结果，
不再接受“未接受但无错误”的假成功。

### 3. fwdstack render-only

`internal/dataplane/fwdstack/render.go`：

- 只合并 `ifaces[].queue` / `queues[].queue` 的 `kind/limit/raw` 受控子树，
  保留注释、路由、NAT 与未知键；
- YAML 解析失败、目标 link 不存在、未知 queue kind 均拒绝且不落盘；
- 支持注入宿主校验器（对应 fwdstack `config.Load`），校验失败不落盘；
- 临时文件 + `fsync` + `rename` 原子写；保留 `.bak.1..5` 最近 5 版；
- `dry_run` 不写文件、不产生备份、不进入幂等缓存；
- 成功固定返回 `RequiresRestart=true`；能力位只有 `config-render`，
  limitations 明确 `render-only`/`requires-restart`；
- 相同幂等键重放返回上次结果（最多缓存 16 条）；CAS 不符返回 `ErrConflict`。

### 4. reconcile 对账、回滚与状态持久化

`internal/reconcile/reconcile.go`：

- 每个数据面 apply 有独立超时；超时/`ErrUnavailable` 后用
  `Capabilities(describe)` 对账，避免重复应用；
- 可重试错误按 1s→2s→4s→…→30s 退避，`ErrRejected`/`ErrConflict` 不重试；
- 失败时按逆序回滚本代已成功的数据面到各自 last-applied 请求；
- 回滚成功→`degraded`，回滚失败→`failed` 并停止自动重试；
- 成功 apply 写 `MarkApplied`；失败写 `MarkDegraded`/`MarkFailed`；
- `RequiresRestart` 映射为 `pending_restart`；
- 同一 generation 的 apply 串行（`applyMu`）。

### 5. server 业务端点

`internal/server/server.go` 不再有 501：

- 策略：list/create/get/put/revisions/validate/activate/rollback；
  `If-Match` 做 revision/generation CAS，冲突返回 `409`；
- `/v1/links`、`/v1/state`：active revision + 数据面 capabilities；
- `/v1/events`、`/v1/audit`、`/v1/db/backup`：读 store / 在线备份；
- `/v1/stats`：telemetry 最近快照，无样本返回 `available=false`；
- `/v1/autorate`：返回持久化状态；POST 在 W-12 闭环前返回
  `409 autorate.not_implemented`；
- `/v1/dataplanes/{name}/reconnect`：重新 hello/describe；未知名字 `404`，
  数据面不可用 `503`；
- `/v1/dataplanes/{name}/restart`：按 DESIGN §6.6 返回
  `409 dataplane.restart_requires_operator`，控制面不自动重启数据面。

`control.Controller.ActivatePolicy/RollbackPolicy` 接入 compile → activate →
reconcile.apply；编译失败发生在 `store.Activate` 之前，不产生无效 desired。

### 6. 认证

- `PeerAllowed` 改为默认拒绝；W-14 完成 SO_PEERCRED/pipe ACL 前不暴露
  本地 socket；
- `RequireBearer` 在未配置 token 时同样默认拒绝，避免把“未启用认证”
  当作“已认证”。

## 验证

```bash
gofmt -l .                       # 空
go vet ./...                     # 通过
go test ./... -count=1           # 全部通过
go test -race ./... -count=1     # 全部通过
GOOS=linux   GOARCH=arm64  CGO_ENABLED=0 go build ./...
GOOS=windows GOARCH=amd64  CGO_ENABLED=0 go build ./...
GOOS=android GOARCH=arm64  CGO_ENABLED=0 go build ./...
```

新增/修改包覆盖率：

| 包 | 覆盖率 |
|---|---|
| `dataplane` | 92.3% |
| `internal/dataplane/tuncake` | 57.6% |
| `internal/dataplane/fwdstack` | 71.6% |
| `internal/reconcile` | 80.6% |
| `internal/server` | 51.0% |
| `control` | 59.5% |

新增测试重点：

- wire golden、proto/tin_order 校验、无效 apply 参数；
- Unix 假服务端 hello/apply/snapshot、冲突/requires_restart 映射、
  超时后 describe 对账、1 MiB 超限响应；
- fwdstack 保留用户子树、备份轮换/仅 5 版、dry-run、校验失败不落盘、
  幂等重放、CAS 冲突；
- reconcile 回滚、回滚失败→failed、超时对账、不重试 rejected/conflict、
  pending_restart 持久化、退避上限；
- server 策略 CRUD/If-Match/activate/rollback、events/audit/backup、
  reconnect、无 501、PeerAllowed 默认拒绝；
- control 激活→apply→持久化、无效 revision 不激活、rollback 选择上一版。

## 明确不在 W-11 范围

- 真实 tun-cake 侧 admin server / 公共 facade：本仓库只冻结并测试协议 DTO，
  端到端联调需 tun-cake 侧实现同一 `proto=1`；
- W-12 autorate 控制闭环：POST `/v1/autorate/{link}` 返回明确 409；
- W-13 分流规则运行时；
- W-14 本地 socket 监听、SO_PEERCRED/named pipe ACL 与 daemon 装配；
- Supervisor 后台重连循环（`TODO(W-14)`）。

这些路径不会返回 501 或假成功。
