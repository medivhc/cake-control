# W-12 autorate-ingress 验收记录

日期：2026-12-19
分支：`w12-autorate`（基于 `origin/main` `71e2c72`）

## 交付

- **纯控制律** `internal/autorate`（不 import `dataplane`，可由上层映射样本）：
  - `Policy` 默认值与校验：默认 `autorate=off`、`min_bps=1M`、
    `max_bps=1G`、`target_ms=5`、`interval_ms=100`、`respect_peak=true`；
  - 输入 `Sample`/`CapacitySample`、输出 `Decision`/`State`；支持
    `off|cake-ingress|codel|hybrid` 四种模式；
  - 状态机 `init/probe/stable/congested/hold/drain/fallback`：
    - `init` 用 `initial_bps` → `peak*15/16` → `max/2`；首个 tick 同步累计计数器，
      不把历史计数当窗口丢包；
    - `probe` 在低延迟 + 丢包 <0.1% 下累计 4 窗并受 1s 增加间隔、25% 单步上限约束；
    - `stable` 在 `target ≤ qdelay ≤ 2*target` 保持，连续 4 窗低于 target 回 `probe`；
    - `congested` 在 `qdelay > 2*target` 连续 2 窗或丢包触发时降速
      （`15/16`，`qdelay > 4*target` 为 `7/8`），随后 `hold` 2 窗；
    - `drain` 在 `qdelay > 8*target` 或 `backlog > 2*BDP` 时一次性减半再 `hold`；
    - `fallback` 在连续 3 窗无 RTT 样本时使用 `min(max, peak*15/16)`，
      RTT 恢复后回到 `init/probe`；
  - 双信号融合：`qdelay = max(peak_delay, e2e_peak - e2e_base)`（有 e2e 样本时），
    `target` 可由 e2e base 自动计算；无 e2e 时 `rtt_source=sojourn`，
    不把 sojourn 宣传为端到端 RTT；
  - 安全钳制：`[min_bps, max_bps]`、`respect_peak` 下 `peak*15/16`
    精确整除余数（`floor(peak*15/16)`，避免乘法溢出）、每 tick 峰值硬钳制、
    1 kbit/s 量化、3% 死区、25% 单步上限（drain 除外）、连续两次 <10s 降速后
    下一次 probe 步长减半（foldback）；
  - 空闲优先于 fallback/congestion：无包/无丢包增量且 backlog=0 时保持速率；
  - 乱序/陈旧 `CapacitySample.Seq` 忽略，不覆盖最近有效峰值；
  - apply 失败：连续 5 次自动关闭 autorate（`Disabled`/`fallback`），
    失败时回滚到上一 apply 成功速率；成功清零失败计数。
- **控制面接线** `control.Controller`：
  - `SetAutorate(link, mode)` 校验模式、更新纯状态机策略、持久化
    `autorate_state` 并写 `autorate.mode` 事件；未知链路返回
    `autorate.ErrUnknownLink`，非法模式返回 `ErrInvalidAutorateMode`；
  - `Options.Autorate` 默认 false；`Start` 仅在显式开启且数据面存在时启动
    后台 tick（默认 250ms），`Close` 先停后台循环再关闭数据面/存储；
  - `TickAutorate`/后台 tick 从 active 策略编译结果 + 数据面快照采样，
    以当前 generation 做 rate-only tun-cake `Apply`（幂等键 `autorate:<link>:...`）；
    apply 失败记录 `autorate.apply_failed`，第 5 次追加 `autorate.disabled`，
    持久化 `state=fallback`；成功后 `RecordApplySuccess`；
  - 数据面不是 tun-cake 或能力列表明确缺少 `autorate-ingress` 时返回
    `ErrUnsupported` 并写 `autorate.unsupported` 事件，不假装成功、不改速；
  - 每次 tick 持久化状态与样本（`SaveAutorate`/`AppendSample`），状态变化写
    `autorate.state` 事件。
- **数据面快照字段**：`dataplane.LinkStats` 增加
  `base_delay_ns/peak_delay_ns/avg_delay_ns`（sojourn 代理），旧数据面缺失时
  为零并走无 RTT fallback 路径。
- **存储**：`SaveRevision` 同步 upsert `links` 行，满足 `autorate_state.link_id`
  外键；`policy` 归一化使 `respect_peak` 默认 true，并允许策略级
  `autorate.respect_peak=false` 全局关闭。
- **HTTP API**：
  - `POST /v1/autorate/{link}` 解析 `{"mode":"off|cake-ingress|codel|hybrid"}`，
    经新增可选 `AutorateSetter` 接口调用控制器（不改动既有 `Activator`），
    成功 `200`；非法模式 `400 autorate.invalid_mode`；未知链路
    `404 autorate.unknown_link`；控制器未接线保持 `409 autorate.not_implemented`；
  - `GET /v1/autorate` 返回 snake_case 状态项并明确标注
    `rtt_source=sojourn`；
  - 更新 `docs/API.md`。

## DESIGN §7 内部张力的取舍（已记录）

1. **probe 步长与 30s 收敛**：§7.3 表写“每 4 窗 `rate += max(rate/32,64k)` 且增加
   间隔 ≥1s”，若按 4 窗只加一次 `rate/32`，20Mbps 经 30s 仅约 50Mbps，无法满足
   §7.7 的 30s 收敛到 90–100Mbps。实现把 4 个 probe 窗累计为一次增加
   `4 * max(rate/32,64k)`（约每秒 +12.5%），仍由 1s 间隔与 25% 单步上限约束；
   VirtualClock 仿真验证 20Mbps 在 30s 内收敛到 `peak*15/16=93.75Mbps`、不超
   105Mbps、p95 队列延迟 <20ms。
2. **丢包阈值与验收向量**：§7.3 表写 `drops > 0.5%` 进入 congested，§7.7 又要求
   1% 随机丢包不导致速率 <50%、5% 丢包降速不振荡。实现取：
   - `>2%` 立即反应；`0.5%~2%` 仅在同时存在排队延迟（`qdelay > target`）时反应；
   - 因此 1% 无排队随机丢包不降速，5% 持续丢包单调降速到 `min_bps` 且不回升，
     满足两条验收指标。
3. **`StateCongested` 入口**：延迟触发要求 `qdelay > 2*target` 连续 2 窗；状态机在
   降速 tick 返回 `congested` 并进入 2 窗 `hold`，hold 到期回 `probe`。

## 验证命令

```bash
gofmt -l .                                  # 空
go vet ./...                                # 通过
go test ./... -count=1                      # 全部通过
go test -race ./... -count=1                # 全部通过
GOOS=linux   GOARCH=arm64  CGO_ENABLED=0 go build ./...  # 通过
GOOS=windows GOARCH=amd64  CGO_ENABLED=0 go build ./...  # 通过
GOOS=android GOARCH=arm64  CGO_ENABLED=0 go build ./...  # 通过
```

覆盖率（`go test ... -cover`）：`internal/autorate` 75.4%、
`control` 72.8%、`internal/server` 54.1%、`internal/policy` 78.9%。

## 新增测试重点

- **VirtualClock 确定性仿真**（`internal/autorate/controller_test.go`）：
  100Mbps/20ms/1ms 从 20Mbps 收敛到 90–100Mbps、不超 105Mbps、p95 <20ms；
  注入 500ms 排队 2s 内降速 ≥25%，回落后 30s 恢复 ≥80%；
  空闲 5s 保持（含陈旧延迟信号）且恢复不超调 >10%；
  1% 丢包不跌破 50%、5% 丢包单调降速不振荡；
  3 窗无 RTT fallback 到峰值且速率不为 0、有样本回 probe；
  乱序 Seq 忽略与峰值下调立即钳制；
  drain/连续 2 窗 congested/hold 状态机；e2e 融合与 sojourn 标注；
  3% 死区、25% 单步、1k 量化、1s 增加门控、foldback 步长减半；
  连续 5 次 apply 失败 disable/回滚。
- **控制面**（`control/autorate_test.go`）：SetAutorate 模式切换/持久化/事件、
  未知链路与非法模式、tick 热更 tun-cake rate-only（`AutorateIngress`）、
  状态与样本落库、5 次 apply 失败关闭链路且事件/状态可见、无 `autorate-ingress`
  能力显式 `ErrUnsupported` 且不 apply。
- **HTTP**（`internal/server/autorate_test.go`）：POST 接线调用、非法模式/非法
  JSON/未知链路/内部错误映射、未接线仍 409 非 501；GET 返回 snake_case 与
  `rtt_source=sojourn`。
- **策略**（`internal/policy/respect_peak_test.go`）：`respect_peak` 默认 true，
  策略级 false/true 覆盖生效。

## 明确未验证/不在范围

- 真实 tun-cake 内核等价 CAKE ingress 测量（固定包时序 trace、`cake_ewma`
  金样、250ms 发布门控）由 tun-cake 数据面侧实现与测试保证；本仓库以
  `CapacitySample` 契约样本/乱序 Seq/峰值钳制测试消费该信号，未在本地运行
  内核或真实 tun-cake 引擎。
- 可选 e2e RTT 采样（TCP timestamp/seq→ACK、LRU、重传/DSACK 过滤）未实现；
  当前无 `e2e-rtt` 能力，对外固定 `rtt_source=sojourn`；控制律仅保留
  `E2EBase/E2EPeak` 融合入口并用单元测试覆盖。
- CAKE 峰值数据面的实时窗口测量与平台侧接线属 tun-cake；本仓库控制面用
  FakeDataPlane 快照验证映射与热更请求。
- W-13 FlowOwner/DNS observer、W-14 本地 socket/认证/平台服务未改动；认证前
  仍不暴露本地 socket。
- D12 许可证未裁决，未新增 `LICENSE`。
