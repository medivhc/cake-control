# cake-control

**tun-cake/fwdstack 控制面（Go）。** 动态带宽策略、按应用分流规则、RTT 自适应
autorate（含 CAKE ingress 模式补全）。数据面（tun-cake）+ 转发面（fwdstack）的统一 API。

当前状态：**W-23 mTLS `tls_crl_file` 证书吊销**。在 W-18 远程 mTLS 与 W-20
传输凭证热轮换基础上，补齐客户端证书 CRL 吊销：可选配置 `tls_crl_file`
（PEM `X509 CRL`（可多个）或 DER），启动/重载时校验 CRL 由客户端 CA 签名且
处于有效期；mTLS 握手拒绝被吊销或未被 CRL 覆盖的客户端证书，已建立连接的下
一个 HTTP 请求按当前 CRL 复查并返回 `403 auth.client_revoked`；`SIGHUP` 可
原子轮换 CRL 文件，失败保留旧状态。OCSP 自动查询仍未实现。总覆盖率
76.76%（门槛 75%）。真实平台 FlowOwner、DNS 代理、`wintun`/Android
`FromFD`、Windows pipe deadline 仍未实现；OCSP、按路径 RBAC 未实现；
`fwdstack` 包转发未组装、`tun-cake` control socket 协议不兼容，G1 真实流量
e2e 继续诚实标记 blocked（不伪造全绿）。设计基线见
[docs/DESIGN.md](docs/DESIGN.md)，平台与 e2e 边界见
[docs/PLATFORMS.md](docs/PLATFORMS.md)、
[W-23 验收记录](docs/acceptance/w23-crl.md)、
[W-22 验收记录](docs/acceptance/w22-sse-resume.md)、
[W-21 验收记录](docs/acceptance/w21-migrate.md)、
[W-20 验收记录](docs/acceptance/w20-reload.md)、
[W-19 验收记录](docs/acceptance/w19-sse.md)、
[W-18 验收记录](docs/acceptance/w18-mtls.md)、
[W-17 验收记录](docs/acceptance/w17-lifecycle.md)、
[W-16 验收记录](docs/acceptance/w16-readyz.md) 与
[W-15 验收记录](docs/acceptance/w15-e2e.md)。

## 快速开始

```bash
# 要求 Go 1.23.x
go build ./...
go test ./...

# 竞态测试
go test -race ./...

# 格式/vet/覆盖率门槛（total ≥75%、telemetry ≥85%）/race/四目标构建
bash scripts/check.sh

# Linux netns + TUN e2e（需要 root、ip、/dev/net/tun；报告写入 out/）
sudo bash scripts/e2e-netns.sh

# 交叉构建门槛
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build ./...
GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...
GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...
```

e2e 脚本退出码：`0` 全部 passed、`1` 有 failed、`2` 仅 blocked/skipped；
当前上游缺少 G1 包转发与 admin 协议时会如实输出 `blocked` 与 JSON 报告。

运行本地 daemon（YAML 或 JSON 配置；默认本地 Unix socket / Windows pipe）：

```yaml
# config.yaml
db_path: /tmp/cake-control/state.db
socket: /tmp/cake-control/control.sock
dataplane_socket: ""      # 非空时连接 tun-cake admin socket
tick_ms: 250
apply_timeout_ms: 5000
require_dataplane: true   # /v1/readyz 是否要求至少一个数据面在线
log_level: info
```

```bash
go run ./cmd/cake-control -config config.yaml

# 本地 socket 默认权限即认证
go run ./cmd/cakectl --socket /tmp/cake-control/control.sock state
go run ./cmd/cakectl --socket /tmp/cake-control/control.sock stats --window 5m
go run ./cmd/cakectl --socket /tmp/cake-control/control.sock events --follow
go run ./cmd/cakectl --socket /tmp/cake-control/control.sock events --follow --last-event-id 42
go run ./cmd/cakectl --socket /tmp/cake-control/control.sock doctor
go run ./cmd/cakectl --socket /tmp/cake-control/control.sock policy apply -f home.json --activate
go run ./cmd/cakectl --socket /tmp/cake-control/control.sock db migrate

# Prometheus 文本指标（本地 socket 同样走权限认证）
curl --unix-socket /tmp/cake-control/control.sock http://localhost/metrics

# 显式 TCP 开发模式（配置 listen: 127.0.0.1:8080 + auth_token）
go run ./cmd/cakectl --server http://127.0.0.1:8080 --token "$TOKEN" state

# 远程 mTLS（服务端配置 listen + tls_cert_file/tls_key_file/
# tls_client_ca_file/tls_allowed_clients；可选 tls_crl_file 客户端证书 CRL；
# 客户端证书须被 CA 信任、未被 CRL 吊销且身份在 ACL 中）
go run ./cmd/cakectl --server https://control.example:8443 \
  --ca ca.pem --client-cert admin.crt --client-key admin.key state
go run ./cmd/cakectl version
```

修改 `config.yaml` 中的 `auth_token`/`tls_*`（含 `tls_crl_file`）/
`tls_allowed_clients` 后，向 Linux daemon 发送 `SIGHUP` 即可原子热轮换传输
凭证（无需重启）；CRL 轮换后已建立连接的下一个 HTTP 请求即按新 CRL 复查。
`listen`、传输模式、DB/端点等结构性字段变更仍需重启。


## 模块

| 路径 | 职责 |
|---|---|
| `api/v1` | 对外 JSON 类型、错误形状、版本常量 |
| `dataplane` | 版本化 `DataPlane` 契约与 DTO |
| `control` | 嵌入式/gomobile 公共 facade（含 HTTP handler 装配） |
| `mobile` | gomobile 嵌入式生命周期导出（Start/Stop/Version） |
| `internal/policy` | 策略模型、默认值、校验/编译 |
| `internal/rules` | app/domain/CIDR/port 规则与 FlowOwner/DNS |
| `internal/store` | SQLite 唯一真源、迁移、审计、保留清理、备份校验、last_good 降级存储 |
| `internal/autorate` | CAKE 峰值 + RTT/CoDel 控制律 |
| `internal/reconcile` | desired → applied、回滚、退避与 apply/rollback 指标 |
| `internal/telemetry` | 快照 ring/1m rollup/降采样、事件聚合、`/metrics` 指标 |
| `internal/event` | 带 severity 的进程内事件总线与 telemetry 观察者 |
| `internal/server` | HTTP/JSON/Prometheus/SSE、Unix socket/pipe、peercred/ACL/Bearer 认证 |
| `internal/audit` | 审计哈希链 |
| `internal/platform` | 三平台能力、路径、服务生命周期、本地拨号 |
| `internal/pipe` | 无额外依赖的 Windows named pipe（x/sys/windows） |
| `cmd/cake-control` | daemon / Windows Service 入口 |
| `cmd/cakectl` | 本地/TCP CLI 客户端 |

## 文档

- [总体设计](docs/DESIGN.md)
- [工程规范](docs/ENGINEERING.md)
- [平台支持](docs/PLATFORMS.md)
- [HTTP API 与 CLI](docs/API.md)
- [W-23 mTLS CRL 证书吊销验收记录](docs/acceptance/w23-crl.md)
- [W-22 SSE Last-Event-ID 断点续传验收记录](docs/acceptance/w22-sse-resume.md)
- [W-21 在线数据库迁移验收记录](docs/acceptance/w21-migrate.md)
- [W-20 传输凭证热轮换验收记录](docs/acceptance/w20-reload.md)
- [W-19 事件 SSE 实时流验收记录](docs/acceptance/w19-sse.md)
- [W-18 远程 mTLS 验收记录](docs/acceptance/w18-mtls.md)
- [W-17 数据生命周期/fail-static 验收记录](docs/acceptance/w17-lifecycle.md)
- [W-16 readyz/覆盖率验收记录](docs/acceptance/w16-readyz.md)
- [W-15 e2e/可观测性验收记录](docs/acceptance/w15-e2e.md)
- [W-14 验收记录](docs/acceptance/w14-platform.md)
- [W-02 验收记录](docs/acceptance/w02-skeleton.md)

## 协作

每个 W-xx 一个分支 `wNN-<slug>`，只推自己的分支；合并由协调者验收后 squash。
提交带 `W-xx` 前缀；汇报格式 `【进度】<worker> · W-xx · 时间 · 状态`。

## W-24 mTLS 按路径/方法 RBAC（追加）

- 在 W-18 客户端证书 ACL 与 W-23 CRL 基础上新增可选 `tls_rbac` 配置：为
  `tls_allowed_clients` 中的每个 mTLS 身份声明允许的 HTTP 方法与路径
  （精确路径或 `/*` 前缀，方法支持 `*`）；未配置时保持 ACL 全局管理权限。
- 规则在 Bearer（若启用）与 CRL 复查之后、业务 handler 之前按请求检查，
  客户端未知或方法/路径未授予时返回 `403` RFC 7807
  `type=https://cake-control.local/errors/rbac-forbidden`、
  `code=auth.rbac_forbidden`；路径先做 `path.Clean` 规范化。
- `tls_rbac` 纳入 Linux daemon `SIGHUP` 原子热轮换：校验或编译失败保留旧
  规则，成功切换后已建立 keep-alive 连接的下一个请求即按新规则复查。
- 仍未实现：OCSP、按路径 RBAC 以外的多租户隔离、真实平台 FlowOwner、
  DNS 代理、`wintun`/Android `FromFD`、Windows pipe deadline；G1 真实流量
  e2e 仍诚实标记 blocked。
- 验收记录：[W-24 mTLS 按路径/方法 RBAC](docs/acceptance/w24-rbac.md)。
