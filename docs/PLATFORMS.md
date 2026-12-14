# 三平台支持（W-02 骨架）

状态：W-02 只保证**交叉构建**与平台接口存在；运行期能力由 W-14 补齐。
完整能力矩阵以 [DESIGN.md §9](DESIGN.md#9-平台集成w-14) 为准。

## 构建矩阵

| 平台 | 目标 | W-02 验证命令 | 状态 |
|---|---|---|---|
| Linux/amd64 | daemon + Unix socket | `go build ./...` / `go test ./...` | 通过 |
| Linux/arm64 | 路由器/ARM | `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build ./...` | 通过 |
| Windows/amd64 | Service + named pipe | `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...` | 通过（服务/管道 W-14） |
| Android/arm64 | gomobile AAR | `GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...` | 通过（AAR/VpnService W-14） |

> `GOOS=android` 同时匹配 `linux` build tag；Linux 专属文件统一写成
> `//go:build linux && !android`，避免重复声明。

## 路径与形态

| 平台 | 控制端点 | 默认 DB | 默认配置 |
|---|---|---|---|
| Linux | `/run/cake-control/control.sock` | `/var/lib/cake-control/state.db` | `/etc/cake-control/config.yaml` |
| Windows | `\\.\pipe\cake-control` | `%ProgramData%\cake-control\state.db` | `%ProgramData%\cake-control\config.yaml` |
| Android | Go 接口（无 socket） | 应用私有目录 `files/cake-control/state.db` | 由 `mobile.Start` 注入 |

## 平台能力

| 能力 | Linux | Windows | Android |
|---|---|---|---|
| 热速率 | W-11 | W-11 | W-11 |
| 结构性热更 | `requires_restart` | 同 | 同 |
| app 归属 | netlink + `/proc`（W-13） | IP Helper（W-13） | `getConnectionOwnerUid`（W-13） |
| DNS 观测 | 本地代理（默认关） | 同 | VPN DNS 代理 |
| SQLite | `modernc.org/sqlite` | 同 | 同 |
| 服务形态 | systemd | Windows Service | VpnService 进程内 |

## 已知限制（W-02）

- `internal/platform/windows` 只固定 Service 名与控制命令，`svc.Run` 与
  named pipe ACL 在 W-14。
- `internal/platform/android` 只提供包内默认路径；真实路径需要 VpnService
  通过 `mobile` 注入。
- `cakectl`/daemon 的 server、telemetry、reconcile 循环尚未接线（W-11/W-15）。
- 不宣称 Windows/Android 已具备完整数据面；wintun/FromFD 由 W-14 spike 决定。
