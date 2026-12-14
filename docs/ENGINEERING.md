# 工程规范（W-02 起）

本文把 [tun-cake AGENTS.md](https://github.com/medivhc/tun-cake/blob/main/AGENTS.md) 的
协作约定落到 cake-control，并补充本仓库的 Go/平台/测试约束。与 `AGENTS.md` 冲突时，
以协调者的最新裁决为准。

## 1. 分支、提交与汇报

- 每个工作项（W-xx）一个分支 `wNN-<slug>`，从 `origin/main` 新建。
- **只推自己的分支，绝不 push main**；合并由协调者验收后 squash，标题必须带 `W-xx`。
- 提交信息以 `W-xx:` 开头；一次提交只做一件事（一个功能、一次文档修订或一次契约调整）。
- 汇报格式：`【进度】<worker> · W-xx · 时间 · 一句话状态`。
- 实现与设计冲突时停下来，在进度中提出并等裁决；不得静默改变契约。

## 2. 技术基线

- Go 1.23.x；`go.mod` 的 `go` 指令为 `1.23.1`，与 tun-cake 对齐。
- 依赖最小化：当前只允许 `modernc.org/sqlite`（纯 Go SQLite）与
  `golang.org/x/sys`（Windows Service/平台 API）。新增依赖必须在进度中说明理由。
- 默认 `CGO_ENABLED=0`；`modernc.org/sqlite` 不得被替换为 cgo 驱动。
- 平台差异只允许出现在 `internal/platform/*` 与 build tag 文件；核心包不得出现
  `syscall`、`windows`、`android` 常量。
- 公共包（`api/v1`、`dataplane`、`control`、`mobile`）的导出签名不得出现
  `internal/*` 类型。

## 3. 分层与依赖

依赖方向以 `docs/DESIGN.md` §3.2 为准，关键约束：

- `policy` 不依赖 store/数据面；`autorate` 只吃纯样本；`reconcile` 是唯一把
  desired state 推到数据面的总装层。
- `server` 不直接调用数据面，只调用 store + reconcile。
- `dataplane` 不依赖 `reconcile`。

W-02 记录一个对 §3.2 的工程修正：

> §4.5 的 `policy.Compiled.Program` 指向 `rules.Program`，而 §3.2 同时要求
> `rules → policy`，会形成 import 环。W-02 选择 `rules` 只依赖 `api/v1`、
> `policy → rules`；对外签名不变。若 W-13 需要反向依赖，再拆出纯类型包。

## 4. 测试

- 全部使用 `go test ./...`；核心包目标覆盖率 ≥85%（W-15 起在 CI 报告）。
- 控制律/超时/驻留一律使用 `internal/clock.VirtualClock`，禁止 `time.Sleep`。
- 数据面行为用 `internal/testutil.FakeDataPlane`；不得在单测里起真实 TUN。
- golden/协议测试的更新必须显式执行（例如 `-update`），CI 不允许自动改写。
- 失败注入要覆盖：Apply 拒绝/超时/冲突、无 RTT 样本、DB 迁移失败。
- 未实现的能力用编译期接口 + 返回 `ErrNotImplemented`/`errors.New("W-xx: ...")`，
  不要返回看似成功的占位值。

## 5. 跨平台门槛

每个 PR/分支至少通过：

```bash
gofmt -l .            # 输出必须为空
go vet ./...
go test ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...
GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...
GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build ./...
```

说明：`GOOS=android` 也会匹配 `linux` build tag，Linux 专属文件必须写成
`//go:build linux && !android`。

完整矩阵与 runner 说明见 [PLATFORMS.md](PLATFORMS.md)、`.github/workflows/ci.yml`。

## 6. 文档与可追溯性

- 行为变更同步更新 `docs/DESIGN.md`、`docs/API.md`、`docs/PLATFORMS.md`
  与 `README.md`；实现细节不要写进 `FEATURES.md`（本仓库当前以 DESIGN 为规格）。
- 每个导出接口的 doc comment 标注对应 DESIGN 小节（W-02 起执行）。
- 迁移文件只前向；已发布迁移的 checksum 不得手改。

## 7. 待裁决事项（不阻塞 W-02）

- **D12 许可证**：W-01 建议 Apache-2.0 或 MIT，但上游 LICENSE 尚未确认；
  W-02 暂不创建 `LICENSE`，等协调者裁决。
- D3（三平台同核 + SQLite 唯一真源）与 D7（默认 autorate=off）按 W-01 候选执行；
  若协调者改用其他方案，先改 DESIGN 再改代码。
