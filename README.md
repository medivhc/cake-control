# cake-control

**tun-cake/fwdstack 控制面（Go）。** 动态带宽策略、按应用分流规则、RTT 自适应
autorate（含 CAKE ingress 模式补全）。数据面（tun-cake）+ 转发面（fwdstack）的统一 API。

当前状态：**W-02 模块骨架**（接口/迁移/测试脚手架已就位，算法与平台适配待
W-10..W-15）。设计基线见 [docs/DESIGN.md](docs/DESIGN.md)。

## 快速开始

```bash
# 要求 Go 1.23.x
go build ./...
go test ./...

# 交叉构建门槛
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...
GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...
GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build ./...
```

运行（W-02 只完成装配，server/reconcile 循环尚未接线）：

```bash
go run ./cmd/cake-control --db /tmp/cake-control/state.db
go run ./cmd/cakectl version
```

## 模块

| 路径 | 职责 |
|---|---|
| `api/v1` | 对外 JSON 类型、错误形状、版本常量 |
| `dataplane` | 版本化 `DataPlane` 契约与 DTO |
| `control` | 嵌入式/gomobile 公共 facade |
| `internal/policy` | 策略模型、默认值、校验/编译 |
| `internal/rules` | app/domain/CIDR/port 规则与 FlowOwner/DNS |
| `internal/store` | SQLite 唯一真源、迁移、审计 |
| `internal/autorate` | CAKE 峰值 + RTT/CoDel 控制律 |
| `internal/reconcile` | desired → applied、回滚与退避 |
| `internal/server` | HTTP/JSON、本地 socket/pipe |
| `internal/platform` | 三平台能力、路径、生命周期 |
| `cmd/*` | daemon 与 `cakectl` |

## 文档

- [总体设计](docs/DESIGN.md)
- [工程规范](docs/ENGINEERING.md)
- [平台支持](docs/PLATFORMS.md)
- [HTTP API](docs/API.md)
- [W-02 验收记录](docs/acceptance/w02-skeleton.md)

## 协作

每个 W-xx 一个分支 `wNN-<slug>`，只推自己的分支；合并由协调者验收后 squash。
提交带 `W-xx` 前缀；汇报格式 `【进度】<worker> · W-xx · 时间 · 状态`。
