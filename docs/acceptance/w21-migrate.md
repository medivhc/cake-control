# W-21 在线数据库迁移验收记录

日期：2026-12-19
分支：`w21-next`（基于 `origin/main` `cc4329c`）
范围说明：issue #1 仅记录 W-01 总体设计评审；W-21 选取仓库文档中明确标注
未实现的“在线数据库迁移”缺口（W-20 结束时 `docs/API.md` 与 `cakectl` 均明确
记录 `db migrate` 不支持在线迁移、固定报错退出 1，迁移只在 daemon 启动时
自动执行；`docs/PLATFORMS.md` 验收记录亦列为未实现）。本工作包补齐在线
前向迁移端点与 CLI。

## 交付

- **存储层（`internal/store/sqlite.go`）**：
  - 新增 `MigrationReport{SchemaVersion, ExpectedSchemaVersion, Migrations,
    AppliedMigrations}` 与可选接口 `MigrationReporter`（不加入 `Store` 接口，
    保持既有 Store 替身兼容）。
  - `SQLite.MigrateWithReport(ctx)` 复用原有前向迁移逻辑：单迁移事务、幂等、
    checksum 不符拒绝；额外统计本次新应用迁移数、嵌入迁移数与迁移后的
    `schema_migrations` 最大版本；保留 `ensureIncrementalAutoVacuum`。
  - `SQLite.Migrate(ctx)` 委托 `MigrateWithReport`，启动期行为与返回值不变。
  - 通过 `migrateMu` 串行化同一进程内并发在线迁移，避免并发请求重复执行
    `0001` 等非幂等 DDL；跨进程并发仍由 SQLite 锁与 `busy_timeout` 约束。
- **HTTP API（`internal/server`）**：
  - 注册 `POST /v1/db/migrate`（`handleMigrate`），复用现有传输/认证/错误
    边界。
  - 优先通过 `MigrationReporter` 获取精确计数，其他 Store 回退到
    `Migrate(ctx)`；迁移完成后调用可选 `ReadyChecker.CheckReady`，确认迁移
    完整/可写，不伪造成功。
  - 成功返回 `200`：
    `{"ok":true,"schema_version":N,"expected_schema_version":N,"migrations":N,"applied_migrations":N}`。
  - 错误：Store 未接线 `503 server.unavailable`；只读降级 Store
    `503 server.degraded_readonly`；checksum 不符、迁移或迁移后就绪校验失败
    `500 db.migrate_failed`（`detail` 保留原因）。
  - 不提供 down 迁移、迁移历史列表或迁移前自动备份；文档继续建议迁移前
    先备份。
- **CLI（`cmd/cakectl`）**：
  - `cakectl db migrate` 改为解析空参数后调用 `POST /v1/db/migrate` 并输出
    响应；多余位置参数/未知 flag 返回用法错误退出 2；服务端
    `degraded_readonly`/不可达由既有映射返回退出 3，其余失败退出 1。
  - 删除固定“不可用”错误提示；`usage` 已包含该命令。
- **测试（确定性，无 `time.Sleep`）**：
  - `internal/store/w21_test.go`：空库首次迁移报告
    `schema_version=expected_schema_version=migrations=applied_migrations=1`
    且 `CheckReady` 完整可写；重复迁移 `applied_migrations=0`；两个 goroutine
    并发迁移串行化且总应用数为 1；篡改 `schema_migrations.checksum` 后拒绝并
    保留部分报告。
  - `internal/server/w21_test.go`：HTTP 首次迁移应用/就绪，重复调用幂等；
    非 Reporter Store 回退 `Migrate` + `ReadyChecker` 报告版本；错误分支覆盖
    nil Store、`LastGoodStore` 只读降级、Reporter 失败、普通 Store 回退失败、
    迁移后 `CheckReady` 失败。
  - `control/w21_test.go`：通过 `control.Controller.Handler` 经真实 HTTP
    调用 `/v1/db/migrate`，确认嵌入式控制器装配可在线迁移且重复调用不重复
    应用。
  - `cmd/cakectl/w21_test.go`：`db migrate` 发送 POST 空 body 至
    `/v1/db/migrate` 并输出结果；验证 500 退出 1、`degraded_readonly` 503
    退出 3、额外参数退出 2 且不请求服务端、不可达服务端不返回成功。
- **文档**：同步更新 `README.md`、`docs/API.md`（新增在线迁移端点/响应/
  错误说明并移除“明确未实现”）、`docs/DESIGN.md`（§5.2 迁移策略、§10.2
  路由表、§10.4 CLI、§12/§15 映射）、`docs/PLATFORMS.md`（平台状态、
  能力表、未实现边界）及本记录；未创建 `LICENSE`。

## 依赖与兼容性

- `go.mod`/`go.sum` 无变更；仅使用标准库 `sync` 与既有依赖。
- `Store` 接口不变，新增能力通过可选 `MigrationReporter` 暴露；既有 Store
  实现与测试替身无需改动。
- 启动期自动迁移语义不变；新增的是运行期显式触发同一套前向迁移的能力。
- 迁移本身保持幂等与只前向；checksum 校验、事务边界与 `auto_vacuum`
  处理沿用 W-17 行为。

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

- 覆盖率门槛：**总覆盖率 76.44%（最低 75%）**；**`internal/telemetry`
  98.39%（最低 85%）**；`internal/server` 71.63%、`internal/store` 69.18%、
  `cmd/cakectl` 75.10%、`control` 75.43%、`cmd/cake-control` 59.35%。
- 四目标 `CGO_ENABLED=0 go build ./...` 全部通过：`linux/amd64`、
  `linux/arm64`、`windows/amd64`、`android/arm64`。
- e2e 实测：`overall=blocked`、退出码 2（与 W-15..W-20 相同：上游
  `fwdstack` 包转发未组装、`tun-cake` 1.2.0 control socket 协议不兼容），
  不伪报通过。
- `git diff --check` 通过；`go.mod`/`go.sum` 无 diff；无 `LICENSE`。

## 明确未实现 / 未验证（不伪报）

- **只前向**：不提供 down 迁移、回滚工具或迁移历史查询 API；checksum 不符
  仍拒绝执行而不是覆盖修复。
- **无自动备份/无跨进程协调**：迁移前不自动创建备份，需运维先执行
  `cakectl db backup`；进程内并发由 `migrateMu` 串行化，跨进程并发只依赖
  SQLite 锁与 `busy_timeout`，多实例同时在线迁移未作为支持场景。
- **平台验证**：Linux/amd64 做了单测、race 与真实 HTTP handler 测试；
  Windows/Android 仅完成四目标交叉构建，未做真机在线迁移冒烟。
- **其余既有边界**：真实 FlowOwner、DNS 代理、`wintun`/Android `FromFD`、
  Windows pipe deadline、CRL/OCSP、按路径 RBAC 仍未实现；`fwdstack` 包转发
  未组装、`tun-cake` admin 协议不兼容，G1 真实流量断言仍 blocked。
- **覆盖率 ≥85% 阶段目标未全部达成**：总覆盖率 76.44% 高于非回归门槛 75%，
  多个核心包仍低于 85%，未用排除文件或虚高阈值伪造达标。
- D12 未裁决，未创建 `LICENSE`。
