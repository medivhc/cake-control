# AGENTS.md — cake-control

本仓库是 tun-cake/fwdstack 的控制面（Go）。动手前先读
[docs/DESIGN.md](docs/DESIGN.md) 与 [docs/ENGINEERING.md](docs/ENGINEERING.md)。

## 协作硬规则

- 每个工作项（W-xx）一个分支 `wNN-<slug>`，从 `origin/main` 新建；
  **只推自己的分支，绝不 push main**。合并由协调者验收后 squash，标题带 `W-xx`。
- 提交信息以 `W-xx:` 开头；一次提交只做一件事。
- 汇报格式：`【进度】<worker> · W-xx · 时间 · 一句话状态`。
- 设计冲突：停下，在进度中提出，等协调者裁决；不得静默改变契约。

## 技术约定

- Go 1.23.x；依赖最小化（当前仅 `modernc.org/sqlite`、`golang.org/x/sys`）。
- 默认 `CGO_ENABLED=0`；核心包不得出现平台常量，平台差异用 build tag。
- 公共包（`api/v1`、`dataplane`、`control`、`mobile`）不得泄漏 `internal/*` 类型。
- 控制律/超时测试用 `internal/clock.VirtualClock`，禁止 `time.Sleep`；
  数据面用 `internal/testutil.FakeDataPlane`。
- 未实现的能力返回明确的 `ErrNotImplemented`/`W-xx` 错误，不返回假成功。

## 每次提交前

```bash
gofmt -l .          # 输出必须为空
go vet ./...
go test ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...
GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...
GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build ./...
```

## 文档

行为/契约变更同步更新 `docs/DESIGN.md`、`docs/API.md`、`docs/PLATFORMS.md`
与 README。许可证（D12）待协调者裁决，暂不创建 `LICENSE`。
