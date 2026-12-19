# W-17 数据生命周期与 fail-static 恢复验收记录

日期：2026-12-19
分支：`w17-next`（基于 `origin/main` `26b324e`）

## 交付

- **保留清理任务** `internal/store/retention.go` / `control/retention.go`：
  - `store.RetentionPruner` 可选接口（不改变既有 `store.Store`）新增
    `SQLite.Prune(ctx, now, policy)`：按 `audit_log`/`events`/
    `autorate_samples`/`telemetry_rollup` 分别保留 180/30/7/90 天（配置
    `retention` 覆盖，0=默认，负数在配置校验拒绝），按 `rowid` 每批最多
    1000 行独立删除；`policy_versions`/`active_state` 永久保留；拒绝零时间
    与已取消 context。
  - `control.Options.Retention` 与 `RetentionPolicy` 接线；`Start`（即使无
    数据面）立即同步清理一次并按小时后台调度，记录 `maintenance.prune` 或
    `maintenance.prune_failed` 事件，`Close` 停止循环；daemon 把 YAML/JSON
    `retention` 配置传入控制器，配置热重载仍拒绝 retention 变更。
  - `SQLite.Migrate` 幂等切换 `auto_vacuum=INCREMENTAL`（旧库执行一次
    `VACUUM`）；`SQLite.IncrementalVacuum` 每 7 天由维护循环调用
    `PRAGMA incremental_vacuum(64)`，失败记录 `maintenance.vacuum_failed`。
- **备份强化与校验** `internal/store/verify.go` / `sqlite.go` / `internal/server` / `cmd/cakectl`：
  - `Backup` 在 `VACUUM INTO '<tmp>'` 后设置 0600、fsync、只读校验
    `PRAGMA integrity_check` 与嵌入迁移版本/checksum，再原子 rename 并
    fsync 父目录；校验失败清理临时文件。
  - `store.VerifyBackup` 返回 `path/size_bytes/sha256/schema_version/migrations`；
    拒绝空路径/缺失/非普通文件/空文件/损坏文件/篡改 checksum。
  - `POST /v1/db/backup` 成功响应在保留 `ok/path` 基础上新增校验摘要字段；
    新增 `POST /v1/db/verify`（缺失路径 400 `backup.path_required`，
    无效备份 422 `backup.invalid`）。
  - `cakectl` 新增 `db verify --file PATH`；usage/帮助同步。
  - 只读 `store.Open` 不再设置 WAL/写 PRAGMA，确保备份只读校验可用。
- **last_good.json fail-static** `internal/store/lastgood.go` / `control/lastgood.go`：
  - 策略/对账 apply 成功并持久化后（reconcile `SetOnApplied` 回调）原子写入
    数据目录 `last_good.json`（临时文件 + 0600 + fsync + rename + 目录
    fsync），含 `{generation,hash,policy_id,revision,compiled_at,configs}`；
    autorate rate-only apply 成功后同步更新对应 config；写入失败记录
    `last_good.write_failed` 事件但不回滚已生效数据面配置。
  - `store.LastGoodStore` 实现只读降级 `store.Store`：读 active/策略摘要/
    空 events/audit/autorate，所有写操作返回 `ErrReadOnly`。
  - `control.New` 在 SQLite 打开/迁移失败且 `last_good.json` 可读时进入
    `degraded_readonly`：不连接/修改数据面、`GET /v1/state` 与 reconciler
    status 返回 `degraded_readonly`、`/v1/readyz` 503 detail 含原因；写 API
    与备份返回 `503 server.degraded_readonly`。无快照或快照损坏时仍显式启动
    失败（不伪造降级）。
- **测试（全部确定性，无新增 `time.Sleep`）**：
  - `internal/store/retention_test.go`：过期/未过期行、策略历史保留、1205
    行跨批删除、zero/负 days、零时间与取消 context。
  - `internal/store/w17_test.go`：auto_vacuum=INCREMENTAL、增量回收、
    备份 0600/校验摘要/恢复读取、损坏 checksum/空文件拒绝、last_good 原子
    写入（无临时残留）/invalid/损坏 JSON、LastGoodStore 读写行为。
  - `control/w17_test.go`：配置 retention 清理与事件、每周 vacuum 调度、
    apply 写 last_good、autorate 更新快照、DB 损坏降级只读（state/policies/
    events/写拒绝/readyz/不触碰数据面）、无 last_good 启动失败、无数据面
    `Start` 立即清理。
  - `internal/server/w17_test.go`：备份响应对照/verify 成功/缺路径/缺失文件/
    损坏文件/非法 JSON、只读降级 store 状态与写拒绝。
  - `cmd/cakectl/main_test.go`：`db verify --file` 调用与请求体。
- **文档**：同步 `README.md`、`docs/DESIGN.md`、`docs/API.md`、
  `docs/PLATFORMS.md` 与本记录；未创建 `LICENSE`。

## 依赖与兼容性

- `go.mod`/`go.sum` 未变更（仍仅 `modernc.org/sqlite`、`golang.org/x/sys
  v0.22.0`、`gopkg.in/yaml.v3`）。
- 公共包导出仅新增 `control.RetentionPolicy`/`Options.Retention`、
  `LastVacuumAt`/`DegradedReadonly`（只使用标准库类型，不泄漏
  `internal/*`）；既有签名与 wire JSON 保持兼容。
- `store.Store` 接口未改；新能力通过可选接口/扩展方法提供，既有替身兼容。
- 只读 SQLite 打开不再写 WAL 相关 PRAGMA；写连接行为不变。
- 未新增 `time.Sleep` 测试；既有测试全部通过。

## 验证命令与实测结果（Linux/amd64）

```bash
gofmt -l .                              # 空（通过）
go vet ./...                            # 通过
go test ./... -count=1                  # 全部通过
go test -race ./... -count=1            # 全部通过
bash scripts/check.sh                   # 通过（覆盖率门槛/race/四目标构建）
bash scripts/e2e-netns.sh               # exit 2：overall=blocked（不伪报通过）
```

- 覆盖率门槛：**总覆盖率 76.06%（5037/6622，最低 75%）**；
  **`internal/telemetry` 98.39%（429/436，最低 85%）**。
- 四目标交叉构建均为 `CGO_ENABLED=0 go build ./...` 通过：
  `linux/amd64`、`linux/arm64`、`windows/amd64`、`android/arm64`。
- e2e 实测报告：`overall=blocked`、`exit_code=2`（7 passed / 7 blocked /
  0 failed）；G1 真实流量场景仍 blocked，详见 W-15/W-16 记录。
- `git diff --check` 通过；无 `LICENSE`；`go.mod`/`go.sum` 无 diff。

## 明确未实现 / 未验证（不伪报）

- **G1 真实流量场景未运行**：`fwdstack` 包转发尚未组装；`tun-cake` 1.2.0
  admin socket 协议不兼容；限速/autorate/分流/热更新/故障恢复真实流量断言
  仍 blocked，由确定性单测 + fake 数据面失败注入覆盖控制面逻辑。
- **last_good 降级边界**：降级模式只提供快照只读展示，不保存策略正文/审计，
  不自动修复或替换损坏 DB；恢复仍需人工/备份流程（`db verify` + 替换 +
  启动 reconcile）。平台服务包装器对 `degraded_readonly` 的自动告警未在
  真机/runner 验证。
- **真实平台能力**：FlowOwner（netlink/`/proc`、IP Helper、
  `getConnectionOwnerUid`）、DNS 代理、`wintun`/Android `FromFD`、
  Windows pipe deadline、mTLS/远程模式仍未实现/未验证；Windows/Android
  仅交叉构建。
- **覆盖率 ≥85% 阶段目标未全部达成**：总覆盖率 76.06% 高于非回归门槛
  75%，多个核心包仍低于 85%，没有用排除文件或虚高阈值伪造达标。
- D12 未裁决，未创建 `LICENSE`。
