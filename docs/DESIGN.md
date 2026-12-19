# cake-control 总体设计（W-01）

> 状态：W-01 已验收（docs light-accept），W-02 起作为实现基线。
> 对应 issue：`medivhc/cake-control#1`（W-01 设计评审）。
> 日期：2026-12-12。
> 基线：
> - `medivhc/tun-cake` `main`（数据面，用户态 CAKE qdisc）；
> - `medivhc/fwdstack` `main`（转发面，TUN L3/L4 栈）；
> - Linux `net/sched/sch_cake.c` master（2026-12 拉取）中的
>   `CAKE_FLAG_INGRESS` / `CAKE_FLAG_AUTORATE_INGRESS`、`cake_ewma()`、
>   `cake_enqueue()` 的 autorate 块、`cake_advance_shaper()`、
>   `cobalt_should_drop()`；
> - RFC 8289（CoDel）、RFC 8290（FQ-CoDel）与 CoDel 原论文。
>
> 本文是阶段 0 的设计基线。W-02 骨架、W-10..W-23 实现以本文的接口、不变量
> 与验收口径为准。若实现时发现与 tun-cake / fwdstack 的真实语义冲突，以源码
> 语义为准，并在进度中提出修订，不得静默改变契约。

---

## 0. 结论摘要

1. **定位**：cake-control 是 tun-cake（数据面）与 fwdstack（转发面）的
   **统一控制面**，负责策略模型与存储、数据面热更新、RTT 自适应 autorate、
   按应用/域名分流，以及 Linux / Windows / Android 三平台的生命周期适配。
   它**不在包路径上**；控制面退出时数据面必须保持最后一版配置继续转发
   （fail-static）。
2. **形态**：同一份纯 Go 核心库有两种外壳：
   - Linux/路由器：`cake-control` daemon + Unix socket HTTP API；
   - Windows：Windows Service + named pipe；
   - Android：`gomobile bind` 生成的 AAR，在 VpnService 进程内运行，
     通过 Go 接口而不是 socket 控制数据面。
   核心库不依赖平台 API，平台差异集中在 `internal/platform/*` 与
   `internal/dataplane/*` 适配器；数据面契约与 DTO 放在公共 `dataplane/`。
3. **唯一真源**：SQLite 保存“用户意图”（policy revision）与审计；数据面只
   保存“已应用配置 + 运行时状态”。数据库提交后进入 `pending`，由 reconciler
   幂等地推到数据面；成功后才记为 `applied`。因此 API 是**最终一致**的，
   不会出现“API 成功、数据面没生效”却不被记录的静默失败。
4. **模块划分**：`api/v1 / config / clock / policy / rules / store / autorate /
   dataplane / reconcile / server / telemetry / platform / audit / testutil`。
   `policy` 只依赖纯类型，不依赖 store 或数据面；`reconcile` 是唯一把
   desired state 推到 data plane 的总装层。
5. **数据面接口**：定义版本化 `DataPlane` 接口（`Capabilities / Apply /
   Snapshot / Subscribe`；进程外 admin 协议另有 `describe` op），并给
   tun-cake 两条实现路径：
   - 进程内：导入 tun-cake 的公共 facade（Android/嵌入式）；
   - 进程外：Unix socket 上的 JSON-line admin 协议（Linux/路由器）。
   两条路径共用同一组请求/响应类型，避免“第二套 API”。
6. **热更新裁决**：速率、target、interval、per-tin 速率、`limit`、ECN、
   ACK filter、overhead/MPU（仅新入队包）等**运行期参数**在引擎内原地
   生效，不丢包；tin mode / flow mode / wash / 默认 FwMark/Priority /
   TUN-MTU 等**构造期参数**在 tun-cake 当前实现下不能无损迁移，MVP 返回
   `requires_restart`，由控制面显式标记 `pending_restart`，绝不假装成功。
   W-11 再把可热更子集补齐（依据 tun-cake `Engine.Reconfigure` 与
   `classify.New` 的真实字段捕获点）。
7. **autorate 裁决**：采用**双信号**：
   - **CAKE ingress 补全**：tun-cake 在 enqueue 路径严格复刻内核
     `AUTORATE_INGRESS` 的 packet-interval EWMA 与窗口峰值带宽，按 250ms
     节奏发布 `estimated_peak_bps`；控制面再施加 15/16 headroom，作为容量
     上界与冷启动；
   - **RTT/CoDel 控制器**：用 tun-cake 暴露的 `base_delay / peak_delay /
     avg_delay` 与 RTT 直方图，按 CoDel 的 target（5% RTT，钳制 1..20ms）与
     interval（100ms 量级）做延迟感知的 AIMD，抑制 bufferbloat。
   两者融合后仍受 `min/max/峰值×15/16` 三重钳制；速率更新最多 4 次/秒，
   默认 3% 死区 + 1s 增加驻留，避免抖动。
8. **分流裁决**：策略层支持 **app / domain / CIDR / port / DSCP / protocol**
   匹配；数据面只接受**已解析的 fwmark**（已按 `tin_order` 从 class 反解，
   1..N），不做字符串/域名匹配。
   app/domain 的解析发生在**流建立时**，由平台 `FlowOwner` 与 DNS observer
   完成；解析不到时按规则优先级继续匹配，并计入 `owner_miss / dns_miss`，
   绝不把未知应用误判成高优先级。
9. **存储**：SQLite + WAL，纯 Go 驱动（`modernc.org/sqlite`，无 cgo），
   单写者、`busy_timeout`、`BEGIN IMMEDIATE`、前向迁移、`VACUUM INTO`
   备份。`policy_versions.document_json` 是权威文档，`rules` 等表是同一事务
   内重建的查询索引；测试断言二者一致。
10. **测试**：虚拟时钟 + 合成流量 + 金样（golden）编译结果 + 数据面协议
    契约 + Linux netns/TUN e2e + Windows 服务冒烟 + Android 交叉构建/
    模拟器夜间 e2e。CI 矩阵至少覆盖 `linux/amd64`、`linux/arm64`、
    `windows/amd64`、`android/arm64`；核心包在四者上 `CGO_ENABLED=0` 可编译。
11. **D1-D3 复核**：D1（与 tun-cake 同仓演进接口，不造第二套）**维持**，
    但补充“公共 facade + 版本化 admin 协议”两条落地路径；D2（autorate 参考
    CAKE cobalt+estimator）**维持并细化**为“数据面测量、控制面决策”；总览
    **没有定义 D3**，本文提出候选 D3（纯 Go 核心 + 三平台同核，SQLite 为
    唯一真源），请协调者确认，详见 §13。
12. **MVP 默认值**：autorate 默认关闭（`off`）；显式开启后默认
    `mode=hybrid`。策略默认 `class=best_effort`；domain 规则默认只接受
    静态 CIDR，DNS observer 需显式开启；控制面 API 默认只监听本机 socket；
    fwdstack 在数据面尚未提供 admin 协议前沿用“渲染配置 + 受控重启”，
    并明确标记为 `render_only`。

---

## 1. 范围、部署模型与假设

### 1.1 范围

阶段 1（W-10..W-15）必须交付：

- **W-10 策略模型与存储**：版本化策略文档、校验、编译、SQLite schema、
  迁移、审计、备份；
- **W-11 数据面控制 API**：`DataPlane` 契约、tun-cake 进程内/进程外适配、
  热更新与代际（generation）、幂等/回滚、能力协商；
- **W-12 autorate-ingress**：CAKE ingress 测量补全、RTT/CoDel 控制器、
  双信号融合、速率安全钳制、可复现实验；
- **W-13 分流规则**：app/domain/CIDR/port 规则、平台 FlowOwner、DNS
  observer、规则编译与热替换；
- **W-14 平台对接**：Linux daemon、Windows Service、Android 库；路径、
  权限、生命周期、三平台构建；
- **W-15 e2e**：Linux netns 下 tun-cake + fwdstack + cake-control 的
  端到端用例，以及 Windows/Android 的冒烟/交叉构建门槛。

非目标（阶段 1 明确不做）：

- 自研新的数据面或第二套 CAKE/AQM 算法；
- 直接修改内核 qdisc、netlink qdisc 配置、内核模块；
- 完整 IDS/DPI、TLS 中间人、QUIC 解密；
- 多租户云端控制面、跨机集群、分布式一致性；
- 计费级流量统计、长期全量包日志；
- 在 Android 上运行独立 root daemon；
- 对 fwdstack 尚未实现的数据面做“假热更新”。

### 1.2 部署模型

#### A. Linux 路由器 / 主机（主形态）

```
            ┌────────────────────────────────────────────┐
            │              cake-control                  │
            │  HTTP/JSON (Unix socket)  ──► policy/store │
            │        │                         │         │
            │        └── reconcile ◄── autorate ◄── telemetry
            │                 │                            │
            └─────────────────┼────────────────────────────┘
                              │ Unix socket admin (JSON-line)
                              ▼
                    ┌──────────────────┐
                    │     tun-cake     │  userspace CAKE qdisc
                    │  TUN ◄─► Engine  │
                    └──────────────────┘
                              │ queue.Discipline（进程内或同机）
                              ▼
                    ┌──────────────────┐
                    │     fwdstack     │  TUN L3/L4 转发/NAT
                    └──────────────────┘
```

- tun-cake 与 fwdstack 可以由 systemd 独立拉起，cake-control 只连接它们的
  控制端点，**不做进程监管**（避免控制面变成 PID 1）。
- 也允许 cake-control 在同一进程中嵌入 tun-cake（测试、单机一体机）；
  `DataPlane` 适配器不区分两种形态。
- 数据面与控制面之间没有共享内存；跨进程只走版本化协议。

#### B. Windows

- cake-control 作为 Windows Service 运行，控制端点使用 named pipe
  `\\.\pipe\cake-control`；
- 数据面使用 wintun；tun-cake/fwdstack 的 Windows 适配由 W-14 补齐；
- 服务停止时数据面继续运行（fail-static），服务重启后从 SQLite 恢复并
  reconcile。

#### C. Android

- cake-control 编译为纯 Go 库，由 `gomobile bind` 生成 AAR，嵌入 VPN 应用；
- VpnService 返回的 fd 交给 fwdstack/tun-cake 的 `FromFD` 路径；
- 控制面与数据面在同一进程，`DataPlane` 使用进程内实现；
- SQLite 位于应用私有目录；不要求 root，不监听 Unix socket。

### 1.3 关键假设

1. **控制面不在包路径上**。任何控制面延迟、GC、DB 写锁都不得阻塞
   `Enqueue/Dequeue`；数据面必须能在控制面消失时继续按最后一版配置工作。
2. **单调时钟**。控制面所有超时、驻留、采样窗口使用 `clock.Clock`；
   测试注入 `VirtualClock`，不读墙钟、不 `Sleep`。SQLite 审计时间可以用
   墙钟，但只用于展示/排序，不参与控制律。
3. **配置有代际**。每次用户策略变更产生单调递增 `generation`；autorate
   的速率微调使用独立的 `runtime_epoch`，不写策略 revision，避免每 250ms
   写库。
4. **单位统一**：用户/API 速率用 **bit/s**；tun-cake 内部 shaper 用 **B/s**；
   duration 用 `time.Duration`/int64 ns。边界转换只允许发生在适配器。
5. **策略是声明式的**。用户提交完整期望状态（或对单个对象的 CRUD），
   控制面负责 diff/compile/apply；不接受“命令式改某一个内核字段”作为
   对外 API。
6. **平台能力可能缺失**。app 归属、DNS 观测、per-packet mark 在三个平台
   上并非等价；缺失时必须显式降级并在 `capabilities`/诊断中报告，不得
   静默套用高优先级。
7. **SQLite 单文件**。控制面同一时刻只有一个写者；多读者走 WAL。数据库
   文件不放在网络文件系统上（WAL 语义不可靠）。
8. **许可证**：cake-control 本仓库尚无 LICENSE；tun-cake / fwdstack 仓库也
   未找到 LICENSE 文件。本文建议 Apache-2.0 或 MIT，但**必须由协调者先确认
   上游许可证**再定；本文不复制任何 GPL-only 代码，新增文件保留 SPDX 头。

### 1.4 与 tun-cake / fwdstack 的边界

| 关注点 | tun-cake | fwdstack | cake-control |
|---|---|---|---|
| TUN 读写 | ✅ | ✅（多接口） | ❌ |
| 分类/五元组 | ✅ | ✅（解析） | 只做策略匹配与解析结果 |
| CAKE AQM/整形 | ✅ | 作为队列插件 | 下发 rate/target/interval |
| conntrack/NAT | ❌ | ✅ | 只读统计/规则 |
| 策略持久化 | ❌ | ❌ | ✅ SQLite |
| autorate 决策 | 提供测量信号 | 提供流/包统计 | ✅ 控制律 |
| app/domain 解析 | ❌ | 提供 FlowOwner 钩子 | ✅ 规则与平台适配 |
| 平台生命周期 | 各自 | 各自 | ✅ 统一入口（可选） |

**不允许**：cake-control 复制一份 tun-cake 的 `config.Config` 或重新实现
CAKE 算法；**允许**：在公共 `dataplane/` 中定义只用于协议传输的 DTO，
并在 `internal/dataplane/tuncake` 做映射，用契约测试锁定与 tun-cake 公共
类型的映射。

---

## 2. 总体架构

### 2.1 组件图

```
                 ┌─────────────────────────────────────────────┐
                 │                server (HTTP/JSON)           │
                 │  /v1/policies /v1/links /v1/state /v1/stats │
                 └───────────────┬─────────────────────────────┘
                                 │ 读写
                 ┌───────────────▼─────────────────────────────┐
                 │                 store (SQLite)               │
                 │ policies / revisions / rules / audit / state │
                 └───────────────┬─────────────────────────────┘
                                 │ 读 active desired
                 ┌───────────────▼─────────────────────────────┐
                 │                reconcile                    │
                 │  desired ──compile──► apply ──► applied      │
                 └───────┬───────────────────────┬─────────────┘
                         │                       │
             ┌───────────▼─────────┐   ┌─────────▼────────────┐
             │ dataplane/tuncake   │   │ dataplane/fwdstack   │
             │ inproc | unix admin │   │ render | admin       │
             └───────────┬─────────┘   └─────────┬────────────┘
                         │ snapshot              │ snapshot
                         └───────────┬───────────┘
                                     ▼
                         ┌───────────────────────┐
                         │ autorate controller    │
                         │ measurement + control  │
                         └───────────┬───────────┘
                                     │ runtime rate update
                                     └──► reconcile (runtime_epoch)
```

### 2.2 两条数据流

**控制流（用户意图）**：

```
API/CLI ──► validate ──► store.SaveRevision (tx) ──► generation N
                                                        │
                                                        ▼
                               reconcile: Compile(doc, capabilities)
                                                        │
                               ┌────────────────────────┴────────────┐
                               ▼                                     ▼
                     tuncake.Apply(gen N)                  fwdstack.Apply(gen N)
                               │                                     │
                               └──────────────► applied_hash ────────┘
                                                        │
                                                        ▼
                                             store.MarkApplied(gen N)
```

**反馈流（运行时）**：

```
tuncake/fwdstack Snapshot ──► telemetry (per 250ms/1s)
                                   │
                                   ▼
                        autorate.Decide(sample)
                                   │
                         ┌─────────┴──────────┐
                         ▼                    ▼
                  runtime rate update    metrics/events
                         │
                         ▼
                  tuncake.ApplyRuntime(epoch)
```

### 2.3 并发与所有权

- **store**：`*sql.DB` 写连接串行化（`SetMaxOpenConns(1)` 或专用写连接），
  读可用独立连接；所有写事务 `BEGIN IMMEDIATE`。控制面 QPS 低，不为写并发
  优化。
- **reconcile**：单 goroutine 拥有“desired → applied”状态；API 只提交
  desired 并唤醒它，不直接调用数据面。这样避免两个请求并发 apply 导致
  代际乱序。
- **telemetry**：每个数据面一个轮询 goroutine（或一个统一 ticker 顺序轮询），
  产出不可变 `Snapshot`；不持锁遍历数据面内部状态。
- **autorate**：每个 link 一个纯状态机（可单 goroutine 串行 tick），输入
  `Sample`，输出 `Decision`；不直接调用数据面，交给 reconcile 执行。
- **API**：`net/http` handler 只读 store/内存快照；写操作走 store +
  reconcile 唤醒。长耗时 apply 不在 handler 内阻塞超过 `apply_timeout`。
- **不可变快照**：`policy.Compiled`、`rules.Program`、`telemetry.Snapshot`
  通过 `atomic.Pointer` 发布，读者无锁。

### 2.4 失败模型

| 故障 | 行为 |
|---|---|
| 数据面 socket 断开 | reconcile 退避重试；数据面继续用最后一版配置；状态 `degraded` |
| apply 被数据面拒绝 | 保持上一 applied generation；记录诊断；不重试不可恢复错误（`invalid_argument`） |
| apply 超时 | 用 admin `describe`（进程内用 `Capabilities`）对账；若已生效则标记 applied，否则重试；幂等键防重复 |
| DB 写失败 | API 返回 5xx；内存 desired 不前进；不调用数据面 |
| DB 损坏/不可打开 | 进入 `degraded_readonly`，加载 `last_good.json`；写 API 返回 `503 server.degraded_readonly`；`/v1/readyz` 与 `doctor` 报错 |
| 控制面崩溃 | 数据面保持最后一版；重启后从 DB + last_good 恢复并 reconcile |
| 部分数据面成功 | 按逆序回滚已成功的数据面到上一 generation；回滚失败则 `failed`，需人工 |
| 时钟回拨 | 只用单调时钟；SQLite 墙钟仅展示；检测到负 elapsed 时丢弃该样本 |

**last_good.json**：每次策略/对账 apply 成功后原子写入（同目录临时文件 +
fsync + rename + 目录 fsync；autorate rate-only apply 成功后同步更新对应
config），内容为 `{generation, hash, policy_id, revision, compiled_at,
configs:{"<plane>/<link>": dataplane.Config}}`。它不是第二真源，只用于 DB
不可用时的 fail-static 展示/降级启动：`control.New` 打开/迁移 DB 失败时读取
快照并构造只读 `LastGoodStore`（`/v1/state` 显示 `degraded_readonly`、
策略列表/events/audit 只读可用，写操作与备份返回 `503
server.degraded_readonly`，不连接或修改数据面）。

---

## 3. 模块划分与依赖

### 3.1 目录（W-02 骨架目标）

```
cmd/cake-control/             daemon/service 入口、flag、信号、platform.Run
cmd/cakectl/                  CLI：policy/link/autorate/state/doctor/db
api/v1/                       对外 JSON 类型、错误码、版本常量（纯类型）
control/                      公共库 facade（供 gomobile/嵌入式调用）
internal/config/              运行时配置（路径、监听、采样周期、保留策略）
internal/clock/               Clock/Timer；SystemClock；VirtualClock
internal/policy/              Document/Link/Rule/Class、默认值、校验
internal/policy/compile/      Compile(doc, caps) -> Compiled + Diagnostics
internal/rules/               domain suffix trie、CIDR trie、matcher、DNS observer
internal/store/               Store 接口、SQLite 实现、迁移、审计、备份
internal/store/migrations/     embed.FS 的 0001_init.sql ...（前向迁移）
internal/autorate/            Estimator、Controller、状态机、纯函数
dataplane/                    公共 DataPlane 接口、Capabilities/Apply/Snapshot DTO
internal/dataplane/            Registry、Supervisor、连接管理
internal/dataplane/tuncake/   进程内 facade + Unix socket admin 客户端
internal/dataplane/fwdstack/  配置渲染器 + 未来 admin 客户端
internal/reconcile/           desired/applied、apply 顺序、回滚、退避
internal/server/              HTTP/JSON、Unix socket/named pipe、auth、SSE
internal/telemetry/           Snapshot 聚合、Prometheus 文本、保留/降采样
internal/platform/            Capabilities、Paths、Service 抽象
internal/platform/linux/      systemd、netlink、/proc、TUN 权限
internal/platform/windows/    service、named pipe ACL、IP Helper
internal/platform/android/    VpnService/JNI/UID 查询（通过 build tag）
internal/audit/               审计条目、哈希链（可选）
internal/event/               进程内事件总线（apply/health/autorate）
internal/testutil/            FakeDataPlane、VirtualClock、pcap、fixtures
mobile/                       gomobile 导出（只依赖 control/ 与 api/v1）
scripts/                      e2e-netns.sh、android-build.sh、windows-smoke.ps1
docs/                         DESIGN.md、PLATFORMS.md、API.md、RUNBOOK.md
```

### 3.2 依赖方向

`A → B` 表示 A 依赖 B，禁止反向：

```
api/v1            → stdlib
config            → stdlib
clock             → stdlib
policy            → api/v1, clock
rules             → policy, clock
store             → policy, api/v1
autorate          → policy, clock
dataplane         → policy, api/v1
internal/dataplane/tuncake  → dataplane, policy
internal/dataplane/fwdstack → dataplane, policy
reconcile         → policy, store, dataplane, autorate, event
server            → api/v1, policy, store, reconcile, autorate, telemetry
telemetry         → dataplane, policy, clock
platform          → config
control           → store, reconcile, dataplane, autorate, api/v1
cmd/*             → 上述全部
```

> 实现注记（W-02）：§4.5 的 `Compiled.Program` 指向 `rules.Program`，与
> 本节 `rules → policy` 会形成 import 环；实现取 `rules → api/v1`、
> `policy → rules`，对外签名不变。详见 `docs/ENGINEERING.md` §3。

关键约束：

- `policy` 不 import `store`/`dataplane`，保证策略编译可单测、可复用；
- `dataplane` 不 import `reconcile`，适配器不知道重试/回滚；
- `autorate` 不 import `dataplane`，只吃 `Sample`，便于模拟测试；
- `server` 不直接调用数据面，只调用 store + reconcile；
- 平台代码只用 build tag 隔离，核心包不得出现 `syscall`/`windows`/`android`
  常量；
- 公共包（`api/v1`、`dataplane`、`control`）的**导出签名**不得出现
  `internal/*` 类型；内部类型只能作为实现细节。`dataplane` 可以 import
  `internal/policy` 做转换，但对外只用 `api/v1`/自有 DTO。

### 3.3 公共库 facade（`control/`）

供 Android/gomobile 与嵌入式使用，方法少、类型简单、无 context 以外的
平台依赖：

```go
package control

type Options struct {
    DBPath    string
    DataPlane dataplane.DataPlane // 进程内实现
    Autorate  bool
    // 测试/嵌入式需要注入虚拟时钟时，使用同包未导出的 newWithClock；
    // 公共 Options 不暴露 internal/clock 类型。
}

type Controller struct { /* ... */ }

func New(opts Options) (*Controller, error)
func (c *Controller) Start(ctx context.Context) error
func (c *Controller) Close(ctx context.Context) error

// 以下方法可由 UI/JNI 调用；内部仍走 store + reconcile。
func (c *Controller) ApplyPolicyJSON(doc []byte) (api.ApplyResult, error)
func (c *Controller) StateJSON() ([]byte, error)
func (c *Controller) SetAutorate(link string, mode string) error
```

`gomobile bind` 不支持泛型/复杂接口；`mobile/` 只暴露 string/[]byte 与
简单结构体，复杂类型在 Go 侧序列化为 JSON。

---

## 4. 策略模型（W-10）

### 4.1 文档与版本

策略文档是**不可变 revision**，带 `apiVersion`、`id`、`name`、`priority`。
用户编辑产生新 revision；激活（activate）把某个 revision 设为 active 并
产生新 `generation`。历史 revision 永不覆盖，用于审计/回滚。

**避免第二套模型**：`api/v1` 是对外 wire 类型，`policy` 内部使用同一组
字段（W-02 可用类型别名或共享嵌入）；序列化/校验以 `api/v1` 为准，
`policy` 只增加编译期字段。禁止出现“API 文档一套、编译器另一套”的字段语义。

```go
package policy

const APIVersion = "cake-control/v1"

type Document struct {
    APIVersion string        `json:"apiVersion"`
    ID         string        `json:"id"`
    Name       string        `json:"name"`
    Priority   int           `json:"priority"` // 多策略时的整档优先级
    Links      []LinkPolicy  `json:"links"`
    Rules      []Rule        `json:"rules"`
    Autorate   *AutorateDoc  `json:"autorate,omitempty"`
    Defaults   Defaults      `json:"defaults,omitempty"`
}

type LinkPolicy struct {
    Link      string     `json:"link"`      // 逻辑链路名，如 wan0
    Direction Direction  `json:"direction"` // ingress | egress
    Rate      RatePolicy `json:"rate"`
    Shaper    ShaperPolicy `json:"shaper"`
}

type Direction string
const (
    DirIngress Direction = "ingress"
    DirEgress  Direction = "egress"
)

type RatePolicy struct {
    MinBps     uint64 `json:"min_bps"`
    MaxBps     uint64 `json:"max_bps"`
    InitialBps uint64 `json:"initial_bps"`
    Autorate   string `json:"autorate"` // off | cake-ingress | codel | hybrid
    TargetMS   int    `json:"target_ms,omitempty"`
    IntervalMS int    `json:"interval_ms,omitempty"`
    PeakHold   bool   `json:"respect_peak,omitempty"` // 默认 true
}

type ShaperPolicy struct {
    TinMode   string `json:"tin_mode"`   // besteffort|diffserv3|diffserv4|diffserv8|precedence
    FlowMode  string `json:"flow_mode"`  // none|src|dst|hosts|flows|dual-src|dual-dst|triple
    ECN       bool   `json:"ecn"`
    Wash      bool   `json:"wash"`
    Overhead  int    `json:"overhead"`
    MPU       int    `json:"mpu"`
    ACKFilter string `json:"ack_filter"` // none|filter|aggressive
    Limit     int    `json:"limit,omitempty"`
}
```

### 4.2 规则模型

```go
type Rule struct {
    ID       string `json:"id"`
    Priority int    `json:"priority"` // 越大越先匹配
    // Enabled 用指针区分“省略”和“显式 false”；省略/nil 归一化为 true。
    Enabled *bool  `json:"enabled,omitempty"`
    Match   Match  `json:"match"`
    Action  Action `json:"action"`
}

type Match struct {
    Apps      []string   `json:"apps,omitempty"`      // 包名/可执行名，平台相关
    Domains   []string   `json:"domains,omitempty"`   // 后缀匹配，IDNA 规范化
    CIDRs     []string   `json:"cidrs,omitempty"`     // netip.Prefix
    Ports     []PortRange `json:"ports,omitempty"`
    Protocols []string   `json:"protocols,omitempty"` // tcp|udp|icmp|icmpv6
    DSCP      []uint8    `json:"dscp,omitempty"`      // 0..63
    Direction Direction  `json:"direction,omitempty"`
    Link      string     `json:"link,omitempty"`
}

type PortRange struct {
    Proto string `json:"proto"` // tcp|udp|any
    From  uint16 `json:"from"`
    To    uint16 `json:"to"`
}

type Action struct {
    Class  string `json:"class,omitempty"`  // voice|video|best_effort|bulk|<raw:N>
    Tin    *int   `json:"tin,omitempty"`    // 原始 tin，优先于 class
    RateBps *uint64 `json:"rate_bps,omitempty"` // 阶段 2：per-flow 限速，MVP 拒绝
    Mark   *uint32 `json:"mark,omitempty"`  // 阶段 2
    Drop   bool   `json:"drop,omitempty"`   // 阶段 2
}
```

**class 而不是裸 tin**：用户不应记住 diffserv 的 tin 布局。编译时先把
`class` 映射为**逻辑 tin**，再通过当前 `tin_order` 的**逆映射**得到 fwmark：

```
desiredTin = classTin[mode][class]
fwmark     = indexOf(tin_order, desiredTin) + 1
```

不能假设 `fwmark = tin + 1`：tun-cake 与内核一致，diffserv3/4 的
`tin_order` 是 `bulk_order = [1,0,2,3]` 的前缀，diffserv8/precedence 才是
`[0,1,2,3,4,5,6,7]`。`tin_order` 是 ABI（当前实现在 tun-cake
`internal/classify.TinOrder`，W-11 需由公共 facade 暴露），控制面必须用
契约测试锁定，不得硬编码。

逻辑 class → **逻辑 tin**：

| class | besteffort | diffserv3 | diffserv4 | diffserv8 |
|---|---:|---:|---:|---:|
| bulk | — | 1 | 1 | 1 |
| best_effort | 0 | 0 | 0 | 2 |
| video | — | — | 2 | 3 |
| voice | — | 2 | 3 | 6 |

`precedence` 模式不做 class 语义映射（不同 DSCP 表的“视频/语音”并不唯一），
只允许 `best_effort`（tin 0）与 `<raw:N>`；其他 class 返回 `unsupported`。

逻辑 class → 编译后下发的 **fwmark**（由 `indexOf(tin_order, tin)+1` 得出）：

| class | besteffort | diffserv3 | diffserv4 | diffserv8 |
|---|---:|---:|---:|---:|
| bulk | 拒绝 | 1 | 1 | 2 |
| best_effort | 1 | 2 | 2 | 3 |
| video | 拒绝 | 拒绝 | 3 | 4 |
| voice | 拒绝 | 3 | 4 | 7 |

`precedence` 模式只支持 `best_effort`（fwmark 1）和 `<raw:N>`。

说明：

- `best_effort` 在 diffserv3/4 中是 tin 0，在 diffserv8 是 tin 2；
- `voice` 在 diffserv3 是 tin 2、diffserv4 是 tin 3、diffserv8 是 tin 6
  （diffserv8 的 tin 7 是 CS6/CS7 网络控制，不是语音）；
- `<raw:N>` 表示**原始 fwmark**（不是 tin），只允许在 `diffserv8`/
  `precedence` 或高级模式下使用，且必须在 `[1,tinCount]` 内；下发前用
  `tin_order` 反查确认它落到预期 tin；`precedence` 的 `tin_order` 是
  `[0..7]`，因此 `raw:N` 落到 tin N-1；
- 编译器对不支持组合返回 `unsupported` 诊断，而不是静默落到 0；
- 契约测试对每个 mode 断言 `fwmark → tin_order[fwmark-1]` 等于目标 tin，
  且与 tun-cake `TinOrder` 金样一致。

### 4.3 校验规则

语法/语义校验在 `policy.Validate(doc, caps)` 中一次性收集全部诊断：

- `apiVersion` 必须精确匹配；`id` 为 `[a-z0-9][a-z0-9._-]{0,63}`；
- `links` 的 `(link,direction)` 唯一；`link` 必须存在于 `links` 表或
  数据面 `Capabilities` 的能力清单；
- 速率：`min_bps <= initial_bps <= max_bps`；`min_bps >= 8`；`max_bps <= 1e12`；
  `initial_bps` 为 0 表示由 autorate 决定；`max_bps=0` 仅在 `autorate=off`
  且允许 unlimited 时合法；
- `target_ms` 在 `[1,1000]`，`interval_ms` 在 `[1,10000]` 且
  `target_ms <= interval_ms/2`（与 CoDel 一致）；
- `tin_mode`/`flow_mode`/`ack_filter` 枚举合法；`tin_mode` 必须被数据面
  支持；`overhead` 在 `[-256,256]`，`mpu` 在 `[0,65535]`；
- 规则：`id` 文档内唯一；`priority` 在 `[-100000,100000]`；至少一个 match
  维度或显式 `default`；`ports.from <= ports.to`；CIDR 必须可解析且已
  canonicalize；domain 必须是合法 IDNA 后缀（无 `*`、无 `/`、长度 ≤253）；
  `apps` 长度/字符限制；`protocols` 只能是枚举；`enabled` 省略/nil 归一化为
  true，显式 false 才禁用；
- 动作：`class` 与 `tin` 互斥；`class` 必须在当前 `tin_mode` 下可映射；
  `Capabilities.TinOrder` 缺失/长度与 `Tins` 不符时，所有非 `best_effort`
  的 class 返回 `unsupported`（不能猜顺序）；
  `drop` 与 `RateBps`/`Mark` 在 MVP 返回 `unsupported`；
- 资源上限：单文档 ≤10k 规则、≤100k CIDR、≤100k domain、≤1MiB JSON；
- 安全：不使用用户正则（避免 ReDoS）；domain 只做后缀匹配；不做任意
  脚本/表达式。

诊断格式：

```go
type Diagnostic struct {
    Severity string `json:"severity"` // error|warning
    Code     string `json:"code"`     // policy.invalid_rate, rule.unknown_class, ...
    Path     string `json:"path"`     // /links/0/rate/min_bps
    Message  string `json:"message"`
}
```

`Compile` 只有在 `severity=error` 为 0 时才返回 `Compiled`；warning 可以
随 `ApplyResult.Warnings` 返回。

### 4.4 规则优先级与冲突裁决

1. **策略级**：同一时刻只有一个 active policy（MVP）。多策略选择由
   `priority` 决定；若未来支持叠加，按 `(priority DESC, id ASC)` 合并，后者
   不得覆盖前者同 key 规则。
2. **规则级**：`(priority DESC, specificity DESC, id ASC)` 排序，先匹配先赢。
3. **specificity** 定义（确定性整数）：
   - `apps`：1000 + 具体条目数；
   - `domains`：`100 * 标签数 + 字符长度/256`；
   - `cidrs`：`100 + prefixLen`（最长前缀更具体）；
   - `ports`：`50 + (16 - log2(范围大小))`；
   - `dscp`：10；
   - `protocol`/`direction`/`link`：5；
   - 空 match（default）：0。
4. **同一规则内**：不同维度 AND；同一维度多个值 OR；`protocols` 与
   `ports[].proto` 同时存在时必须兼容，否则 warning 并取交集。
5. **冲突检测**：编译时对规范化后的 match key 做哈希；完全相同 key 且
   action 不同，返回 `rule.duplicate_match` warning，并保留优先级高者；
   完全相同 key 且 action 相同则去重。
6. **shadow 检测**：若某规则被更高优先级且 match 为其超集的规则完全覆盖，
   返回 `rule.shadowed` warning（不阻止激活）。
7. **默认规则**：若没有匹配，使用 `Defaults.Class`（默认 `best_effort`）；
   若 `Defaults` 为空，使用数据面的默认 tin 0。

### 4.5 编译结果

```go
package policy

type Compiled struct {
    Generation uint64
    Hash       [32]byte // canonical JSON + capabilities 的 SHA-256
    PolicyID   string
    Revision   int64
    Links      map[string]CompiledLink
    Program    *rules.Program
    Autorate   map[string]AutorateConfig
    CreatedAt  time.Time
}

type CompiledLink struct {
    Link      string
    Direction Direction
    Rate      RatePolicy
    Shaper    ShaperPolicy
    Tuncake   TuncakeConfig // 只含数据面需要的字段
    Fwdstack  FwdstackConfig
}

type AutorateConfig struct {
    Mode       string
    MinBps     uint64
    MaxBps     uint64
    InitialBps uint64
    Target     time.Duration
    Interval   time.Duration
    RespectPeak bool
}
```

`Compile` 必须满足：

- **纯函数**：相同 `(Document, Capabilities)` 产生逐字节相同的 canonical
  JSON 与 `Hash`；canonical JSON 采用 RFC 8785（JCS）等价规则：map 键按
  UTF-8 字节序排序、数组保序、无多余空白、整数无前导零、禁止 NaN/Inf、
  UTF-8 输出；不依赖 `encoding/json` 的结构体字段顺序（先归一化为
  map/有序结构再编码）；
- **无 I/O**：不读文件、不读时钟、不查 DNS；
- **全量诊断**：不因第一个错误提前返回；
- **稳定排序**：links/rules 输出按 `(priority DESC, id ASC)` 排序，便于
  golden 测试与 diff。

---

## 5. 存储（W-10）

### 5.1 选型

| 方案 | 结论 | 理由 |
|---|---|---|
| `modernc.org/sqlite` | **选用** | 纯 Go、无 cgo、`database/sql` 驱动、与舰队 agent-runtime 一致；WAL/事务/备份能力完整 |
| `ncruces/go-sqlite3` | 备选 | 无 cgo、WASM 实现、平台覆盖更广；若 modernc 在 Android 构建受阻可切换 |
| CGO SQLite (`mattn`) | 淘汰 | 三平台交叉编译/Android 构建成本高 |
| BoltDB/JSON 文件 | 淘汰 | 无 SQL、审计/查询/迁移弱；与 issue 要求不符 |

驱动固定版本并 pin 在 `go.mod`；`go.sum` 纳入审计。SQLite 版本随驱动，
迁移测试必须在 CI 的四个平台上跑。

连接参数：

```
file:<path>?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)
            &_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)
            &_pragma=wal_autocheckpoint(1000)
```

- 写连接 `SetMaxOpenConns(1)`；读连接可独立，但为简化 MVP 也可共用 1 个；
- 所有写事务以 `BEGIN IMMEDIATE` 开始（驱动若支持 `_txlock=immediate` 则用
  DSN 参数，否则在 `*sql.Conn` 上显式执行），避免读事务升级导致
  `SQLITE_BUSY`；
- 不在 NFS/SMB 上运行；检测到 `journal_mode` 非 `wal` 时 `doctor` 报错；
- Android 上 `synchronous=NORMAL`，并接受掉电丢最后若干事务（策略可重放）。

### 5.2 Schema（0001_init.sql）

以下 DDL 是 W-02 的起点；列名/类型在 W-10 可以加列，但不得删除/改变
语义，除非新增迁移。时间统一为 **Unix epoch 毫秒（INTEGER）**，duration
为 **纳秒（INTEGER）**，速率 **bit/s（INTEGER）**。

```sql
PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;

CREATE TABLE schema_migrations (
    version     INTEGER PRIMARY KEY,
    name        TEXT    NOT NULL,
    checksum    TEXT    NOT NULL,
    applied_at_ms INTEGER NOT NULL
);

CREATE TABLE settings (
    key           TEXT PRIMARY KEY,
    value_json    TEXT NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE TABLE policies (
    id              TEXT PRIMARY KEY,
    name            TEXT NOT NULL,
    description     TEXT NOT NULL DEFAULT '',
    priority        INTEGER NOT NULL DEFAULT 0,
    enabled         INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0,1)),
    latest_revision INTEGER NOT NULL DEFAULT 0,
    created_at_ms   INTEGER NOT NULL,
    updated_at_ms   INTEGER NOT NULL,
    deleted_at_ms   INTEGER
);
CREATE UNIQUE INDEX policies_name_uq
    ON policies(name) WHERE deleted_at_ms IS NULL;

CREATE TABLE policy_versions (
    policy_id      TEXT    NOT NULL REFERENCES policies(id) ON DELETE CASCADE,
    revision       INTEGER NOT NULL,
    schema_version INTEGER NOT NULL,
    document_json  TEXT    NOT NULL, -- canonical JSON，权威真源
    document_hash  TEXT    NOT NULL, -- SHA-256(canonical JSON)
    created_at_ms  INTEGER NOT NULL,
    created_by     TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (policy_id, revision)
);

-- 派生索引：与 policy_versions 在同一事务内重建。
CREATE TABLE rules (
    policy_id   TEXT    NOT NULL,
    revision    INTEGER NOT NULL,
    seq         INTEGER NOT NULL,
    rule_id     TEXT    NOT NULL,
    priority    INTEGER NOT NULL,
    enabled     INTEGER NOT NULL CHECK (enabled IN (0,1)),
    match_kind  TEXT    NOT NULL, -- app|domain|cidr|port|dscp|default
    match_json  TEXT    NOT NULL,
    action_json TEXT    NOT NULL,
    PRIMARY KEY (policy_id, revision, rule_id),
    FOREIGN KEY (policy_id, revision)
        REFERENCES policy_versions(policy_id, revision) ON DELETE CASCADE
);
CREATE INDEX rules_order_idx
    ON rules(policy_id, revision, priority DESC, seq);

CREATE TABLE active_state (
    singleton          INTEGER PRIMARY KEY CHECK (singleton = 1),
    generation         INTEGER NOT NULL,
    policy_id          TEXT    REFERENCES policies(id),
    revision           INTEGER,
    desired_hash       TEXT    NOT NULL,
    applied_hash       TEXT    NOT NULL DEFAULT '',
    applied_generation INTEGER NOT NULL DEFAULT 0,
    status             TEXT    NOT NULL, -- pending|applied|degraded|failed|pending_restart
    last_error         TEXT    NOT NULL DEFAULT '',
    updated_at_ms      INTEGER NOT NULL
);
INSERT INTO active_state
    (singleton, generation, desired_hash, applied_hash, applied_generation,
     status, updated_at_ms)
VALUES (1, 0, '', '', 0, 'pending', 0);

CREATE TABLE links (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL,
    role          TEXT NOT NULL, -- wan|lan|tun
    direction     TEXT NOT NULL, -- ingress|egress
    platform      TEXT NOT NULL, -- linux|windows|android
    iface         TEXT NOT NULL DEFAULT '',
    mtu           INTEGER NOT NULL DEFAULT 1500,
    overhead      INTEGER NOT NULL DEFAULT 0,
    mpu           INTEGER NOT NULL DEFAULT 0,
    enabled       INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0,1)),
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE TABLE domain_sets (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE TABLE domain_entries (
    set_id        TEXT NOT NULL REFERENCES domain_sets(id) ON DELETE CASCADE,
    pattern       TEXT NOT NULL, -- 规范化 IDNA 后缀，无前导点
    source        TEXT NOT NULL, -- static|dns
    expires_at_ms INTEGER NOT NULL DEFAULT 0, -- 0=永不过期
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (set_id, pattern)
);
CREATE INDEX domain_entries_expiry_idx
    ON domain_entries(expires_at_ms) WHERE expires_at_ms > 0;

CREATE TABLE ip_entries (
    set_id        TEXT NOT NULL REFERENCES domain_sets(id) ON DELETE CASCADE,
    prefix        TEXT NOT NULL, -- canonical CIDR
    family        INTEGER NOT NULL CHECK (family IN (4,6)),
    source        TEXT NOT NULL, -- static|dns
    expires_at_ms INTEGER NOT NULL DEFAULT 0,
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (set_id, prefix)
);
CREATE INDEX ip_entries_expiry_idx
    ON ip_entries(expires_at_ms) WHERE expires_at_ms > 0;

CREATE TABLE autorate_state (
    link_id       TEXT PRIMARY KEY REFERENCES links(id) ON DELETE CASCADE,
    tin           INTEGER NOT NULL DEFAULT 0,
    mode          TEXT NOT NULL, -- off|cake-ingress|codel|hybrid
    state         TEXT NOT NULL, -- init|probe|stable|congested|hold|fallback
    rate_bps      INTEGER NOT NULL,
    min_bps       INTEGER NOT NULL,
    max_bps       INTEGER NOT NULL,
    peak_bps      INTEGER NOT NULL DEFAULT 0,
    base_delay_ns INTEGER NOT NULL DEFAULT 0,
    peak_delay_ns INTEGER NOT NULL DEFAULT 0,
    target_ns     INTEGER NOT NULL DEFAULT 0,
    interval_ns   INTEGER NOT NULL DEFAULT 0,
    last_change_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE TABLE autorate_samples (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    link_id       TEXT NOT NULL,
    ts_ms         INTEGER NOT NULL,
    rate_bps      INTEGER NOT NULL,
    peak_bps      INTEGER NOT NULL,
    base_delay_ns INTEGER NOT NULL,
    peak_delay_ns INTEGER NOT NULL,
    drops         INTEGER NOT NULL,
    ecn_marks     INTEGER NOT NULL,
    backlog_bytes INTEGER NOT NULL,
    state         TEXT NOT NULL
);
CREATE INDEX autorate_samples_link_ts_idx
    ON autorate_samples(link_id, ts_ms);

CREATE TABLE telemetry_rollup (
    bucket_ms     INTEGER NOT NULL,
    link_id       TEXT NOT NULL,
    tin           INTEGER NOT NULL,
    bytes         INTEGER NOT NULL,
    packets       INTEGER NOT NULL,
    drops         INTEGER NOT NULL,
    ecn_marks     INTEGER NOT NULL,
    base_delay_ns INTEGER NOT NULL,
    peak_delay_ns INTEGER NOT NULL,
    rate_bps      INTEGER NOT NULL,
    PRIMARY KEY (bucket_ms, link_id, tin)
);

CREATE TABLE audit_log (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    ts_ms        INTEGER NOT NULL,
    actor        TEXT NOT NULL,
    action       TEXT NOT NULL,
    object_type  TEXT NOT NULL,
    object_id    TEXT NOT NULL,
    revision     INTEGER NOT NULL DEFAULT 0,
    generation   INTEGER NOT NULL DEFAULT 0,
    request_id   TEXT NOT NULL DEFAULT '',
    result       TEXT NOT NULL, -- ok|rejected|failed
    detail_json  TEXT NOT NULL DEFAULT '{}',
    prev_hash    TEXT NOT NULL DEFAULT '',
    hash         TEXT NOT NULL
);
CREATE INDEX audit_log_ts_idx ON audit_log(ts_ms);

CREATE TABLE events (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    ts_ms       INTEGER NOT NULL,
    severity    TEXT NOT NULL, -- info|warn|error
    code        TEXT NOT NULL,
    message     TEXT NOT NULL,
    link_id     TEXT,
    detail_json TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX events_ts_idx ON events(ts_ms);
```

**迁移策略**：`embed.FS` + `schema_migrations`；只前向，不提供 down
迁移。每个迁移在单事务内执行（SQLite 的 DDL 可事务化）。CI 从空库迁移到
最新、从上一版本迁移到最新、重复执行幂等。迁移文件 checksum 不符时拒绝
启动（防止手改）。W-21 起 daemon 启动仍自动迁移，同时提供
`POST /v1/db/migrate` 与 `cakectl db migrate` 按需执行同一套前向迁移：
进程内串行化，重复调用幂等（只统计本次新应用的迁移），返回
`schema_version/expected_schema_version/migrations/applied_migrations`，
迁移后执行就绪探针确认完整/可写；失败返回 `500 db.migrate_failed`，
只读降级返回 `503 server.degraded_readonly`；不提供 down 迁移，也不在迁移
前自动备份。

**保留策略**（默认，可由运行时配置 `retention` 覆盖，0=使用内置默认）：

| 表 | 保留 |
|---|---|
| `audit_log` | 180 天 |
| `events` | 30 天 |
| `autorate_samples` | 7 天（1/10 降采样后长期保留） |
| `telemetry_rollup` | 90 天（1 分钟桶） |
| `policy_versions` | 永久（策略历史小） |

W-17 已接入后台清理：`control.Start`（即使无数据面）立即执行一次并按小时
调度，按 `rowid` 分批 `DELETE ... LIMIT 1000`（每批独立提交，避免长事务），
删除行数写入 `maintenance.prune` 事件；失败写 `maintenance.prune_failed`
不崩溃。迁移时把新/旧库切换为 `auto_vacuum=INCREMENTAL`（旧库执行一次
`VACUUM`），此后每 7 天执行 `PRAGMA incremental_vacuum(64)`，失败记录
`maintenance.vacuum_failed`。

**备份**：`VACUUM INTO '<tmp>'` → 0600 → fsync → 只读校验（`PRAGMA
integrity_check` + 嵌入迁移版本/checksum）→ 原子 rename + 目录 fsync。
备份包含 schema 版本与 checksum；`POST /v1/db/backup` 返回 `path`、
`schema_version`、`migrations`、`size_bytes`、`sha256`；`POST /v1/db/verify`
（`{"path":...}`）只读校验已有备份，故障返回 `422 backup.invalid`。
恢复仍为人工流程：停止服务 → `cakectl db verify --file PATH`（或
`POST /v1/db/verify`）→ 替换 DB → 启动 reconcile。CLI 另提供
`cakectl db backup --to PATH`。

### 5.3 Store 接口

```go
package store

type Store interface {
    Migrate(ctx context.Context) error
    Close() error

    // 读
    Active(ctx context.Context) (ActiveState, error)
    ListPolicies(ctx context.Context, includeDeleted bool) ([]PolicySummary, error)
    GetPolicy(ctx context.Context, id string) (PolicyRecord, error)
    GetRevision(ctx context.Context, id string, rev int64) (policy.Document, error)
    ListRevisions(ctx context.Context, id string) ([]RevisionSummary, error)
    Audit(ctx context.Context, filter AuditFilter) ([]AuditEntry, error)

    // 写（单事务内更新 policy_versions/rules/audit/active_state）
    SaveRevision(ctx context.Context, doc policy.Document, actor string) (Revision, error)
    Activate(ctx context.Context, id string, rev int64, actor string) (Generation, error)
    MarkApplied(ctx context.Context, gen uint64, hash string, status Status, errMsg string) error
    MarkDegraded(ctx context.Context, gen uint64, errMsg string) error

    // 运行时
    SaveAutorate(ctx context.Context, st AutorateState) error
    AppendSample(ctx context.Context, s Sample) error
    AppendAudit(ctx context.Context, e AuditEntry) error
    AppendEvent(ctx context.Context, e Event) error

    Backup(ctx context.Context, dst string) error
}
```

**激活事务**（`Activate`）：

1. 读 policy + revision，校验存在且未删除；
2. `Compile(doc, caps)`（只读，事务外或事务内均可；建议事务外先编译）；
3. `BEGIN IMMEDIATE`；
4. `generation = active_state.generation + 1`（单调递增，回滚也不复用）；
5. 更新 `active_state`（status=`pending`，desired_hash）；
6. 写 `audit_log`（action=`policy.activate`）；
7. `COMMIT`；
8. 唤醒 reconciler（异步）。

`MarkApplied` 只更新 `applied_hash/applied_generation/status`，并写一条
`policy.applied` 审计；不修改用户 revision。

---

## 6. 数据面控制 API（W-11）

### 6.1 `DataPlane` 契约

```go
package dataplane

type Capabilities struct {
    Name        string   `json:"name"`        // tun-cake | fwdstack
    Version     string   `json:"version"`
    Proto       int      `json:"proto"`       // 控制协议版本，当前 1
    Generation  uint64   `json:"generation"`  // 数据面当前代际
    Features    []string `json:"features"`    // hot-rate, hot-structural, flow-stats, autorate-ingress, per-packet-mark
    Tins        int      `json:"tins"`
    TinOrder    []uint8  `json:"tin_order,omitempty"` // fwmark→tin 的 ABI；class 编译必需
    MaxRateBps  uint64   `json:"max_rate_bps,omitempty"`
    Limitations []string `json:"limitations,omitempty"`
}

type ApplyRequest struct {
    Generation       uint64            `json:"generation"`
    ExpectedGeneration uint64          `json:"expected_generation,omitempty"` // 0=不检查
    IdempotencyKey   string            `json:"idempotency_key"`
    DryRun           bool              `json:"dry_run,omitempty"`
    Config           Config            `json:"config"`
}

type ApplyResult struct {
    Accepted          bool         `json:"accepted"`
    AppliedGeneration uint64       `json:"applied_generation"`
    RequiresRestart   bool         `json:"requires_restart,omitempty"`
    Warnings          []string     `json:"warnings,omitempty"`
    Diagnostics       []Diagnostic `json:"diagnostics,omitempty"`
}

type Config struct {
    Link      string          `json:"link"`
    Direction string          `json:"direction"`
    Tuncake   *TuncakeConfig  `json:"tuncake,omitempty"`
    Fwdstack  *FwdstackConfig `json:"fwdstack,omitempty"`
}

// TuncakeConfig 只承载控制面拥有的字段；字段名与 tun-cake 公共配置一致，
// 速率统一 bit/s，时长统一 ns。未知/未设置字段由数据面保持原值。
type TuncakeConfig struct {
    RateBits        uint64 `json:"rate_bits"`
    TargetNS        int64  `json:"target_ns"`
    IntervalNS      int64  `json:"interval_ns"`
    TinMode         string `json:"tin_mode,omitempty"`
    FlowMode        string `json:"flow_mode,omitempty"`
    ECN             *bool  `json:"ecn,omitempty"`
    Wash            *bool  `json:"wash,omitempty"`
    Overhead        *int   `json:"overhead,omitempty"`
    MPU             *int   `json:"mpu,omitempty"`
    ACKFilter       string `json:"ack_filter,omitempty"`
    Limit           *int   `json:"limit,omitempty"`
    AutorateIngress *bool  `json:"autorate_ingress,omitempty"`
}

// FwdstackConfig 是“合并到现有 YAML”的部分配置，不是完整替换。
type FwdstackConfig struct {
    QueueKind  string            `json:"queue_kind,omitempty"`
    QueueLimit int               `json:"queue_limit,omitempty"`
    Raw        map[string]string `json:"raw,omitempty"`
}

type Snapshot struct {
    Name       string                 `json:"name"`
    Generation uint64                 `json:"generation"`
    At         time.Time              `json:"at"`
    Health     Health                 `json:"health"`
    Links      map[string]LinkStats   `json:"links"`
    Tins       []TinStats             `json:"tins,omitempty"`
    Flows      []FlowStats            `json:"flows,omitempty"`
    Capacity   *CapacitySample        `json:"capacity,omitempty"`
}

type DataPlane interface {
    Name() string
    Capabilities(ctx context.Context) (Capabilities, error)
    Apply(ctx context.Context, req ApplyRequest) (ApplyResult, error)
    Snapshot(ctx context.Context) (Snapshot, error)
    // Subscribe 可选；不支持时返回 ErrUnsupported，调用方退回轮询。
    Subscribe(ctx context.Context) (<-chan Event, error)
    Close() error
}
```

错误分类：

```go
var (
    ErrUnavailable   = errors.New("dataplane: unavailable")
    ErrUnsupported   = errors.New("dataplane: unsupported")
    ErrConflict      = errors.New("dataplane: generation conflict")
    ErrRejected      = errors.New("dataplane: rejected")
    ErrRequiresRestart = errors.New("dataplane: requires restart")
)
```

`Apply` 的语义：

- **幂等**：相同 `IdempotencyKey` 重试返回上次结果（数据面缓存最近 16 个）；
- **CAS**：`ExpectedGeneration != 0` 且与当前不符 → `ErrConflict`；
- **全有或全无**：要么整份 config 生效，要么保持原配置；不允许“部分字段
  生效但返回成功”；
- **DryRun**：只校验不生效，返回与真实 apply 相同的诊断；
- **超时**：调用方 `context.WithTimeout(2s)`；超时后必须用 admin
  `describe`（进程内用 `Capabilities`）对账，不能盲目重试导致重复应用。

### 6.2 tun-cake 适配

#### 路径 A：进程内公共 facade

tun-cake 需导出（或 cake-control 依赖其公开包）：

```go
package tuncake // github.com/medivhc/tun-cake/tuncake（公共包）

type Engine interface {
    Config() Config
    Snapshot() Snapshot
    Reconfigure(cfg Config) error
    Close() error
}

// New 由 tun-cake 构造引擎；cake-control 只持有 Engine 接口。
func New(cfg Config, opts Options) (Engine, error)
```

cake-control 不 import tun-cake 的 `internal/*`，也不接受 `*engine.Engine`
这种内部类型（否则公共 facade 无法被外部使用）。若宿主（如 fwdstack）已经
创建了引擎，由宿主把它作为 `tuncake.Engine` 注入 cake-control 适配器。
若 tun-cake 暂未导出，W-11 先在 tun-cake 侧加一个薄公共包；这符合 D1
“同仓演进接口”，不是第二套。

#### 路径 B：Unix socket admin 协议

在 tun-cake 现有 `internal/control`（只读 `status/flows`）之上增加
`admin` 子协议，默认与只读 socket 同一路径或独立
`/run/tun-cake/admin.sock`（权限 0600）。消息为 **单行 JSON**，请求/响应
以 `\n` 分隔，最大 1 MiB：

```json
{"id":"01J...","proto":1,"op":"hello"}
{"id":"01J...","proto":1,"op":"describe"}
{"id":"01J...","proto":1,"op":"apply","generation":42,"expected_generation":41,
 "idempotency_key":"policy:home:rev7:42","dry_run":false,
 "config":{"link":"wan0","direction":"egress","tuncake":{...}}}
{"id":"01J...","proto":1,"op":"snapshot"}
```

响应：

```json
{"id":"01J...","ok":true,"proto":1,"applied_generation":42,
 "warnings":[]}
{"id":"01J...","ok":false,"proto":1,
 "error":{"code":"conflict","message":"generation 41 != 43","retryable":true},
 "applied_generation":41}
```

op 列表：

| op | 说明 |
|---|---|
| `hello` | 协商 proto/version/features，返回 capabilities |
| `describe` | 当前 generation、配置摘要、能力、限制 |
| `apply` | 应用整份 config（CAS + 幂等 + dry-run） |
| `snapshot` | 统计/运行时快照（可带 `since`） |
| `subscribe` | 可选，事件流（apply 结果/health/autorate 窗口） |
| `ping` | 存活探测 |

认证：

- Linux/Unix：socket 文件 `0600`，父目录 `0700`；服务端用 `SO_PEERCRED`
  校验 UID 为 root 或同一服务账号；
- Windows：named pipe ACL 只允许 `Administrators` + `NT SERVICE\cake-control`；
- Android：不暴露 socket，只用进程内接口。

#### 需要 tun-cake 配合的改动（W-11 契约）

1. 公共 facade/包导出（或稳定 admin 协议），版本号 `proto=1`；
2. `Engine.Reconfigure` 扩展为“可热更字段 + 结构性字段检测”：
   - 可热更（`Reconfigure` 已支持或只需读新 `e.cfg`）：`rate_bits`、
     `target`、`interval`、由它们派生的 per-tin rate/quantum、
     `limit`（bufferLimit）、`ecn`（CParams）、`rtt_auto`、`ack_filter`、
     `overhead/mpu`（只影响新入队包；已入队包按原计费）；
   - 结构性（在 `classify.New`/`New` 时捕获，`Reconfigure` 不会重建）：
     `tin_mode`、`flow_mode`、`wash`、默认 `fwmark/priority`、`tun/mtu`。
     结构性变更返回 `ErrRequiresRestart`，控制面记录 `pending_restart`；
3. `Snapshot` 增加 `generation`、`base_delay_ns/peak_delay_ns/avg_delay_ns`、
   `rtt_histogram`、`tin_bytes/packets/drops/ecn`、`window`（见 §7）；
4. 若支持 `autorate-ingress` 测量，增加 `CapacitySample`（见 §7.2）；
5. 所有新增字段向后兼容；旧控制面忽略未知字段，旧数据面缺字段时用零值。

### 6.3 fwdstack 适配

fwdstack 当前只有 `config.Load/Validate` 与 CLI，没有运行期 admin 协议。
MVP 分两级：

| 级别 | 行为 | 状态 |
|---|---|---|
| `render_only` | 控制面把 fwdstack 期望配置渲染为 YAML（原子写 + 备份），返回 `requires_restart`；由外部 systemd/脚本重启 | W-11 可用 |
| `admin` | fwdstack 暴露与 tun-cake 同形的 admin socket，支持 `apply`/`snapshot` | W-15 之后，若 fwdstack 提供 |

渲染规则：

- 只渲染 cake-control 拥有的子树（`ifaces[].queue`、`queues[]`、与
  tun-cake 相关的 `raw` 参数）；不动 `routes/nat/port_map` 等用户字段；
- 使用 fwdstack 的 `config.Load` 校验渲染结果（作为库依赖或独立进程
  `fwdstack -check-config`），校验失败不写文件；
- 写文件：`tmp` + fsync + rename；保留最近 5 个版本；
- 返回 `Capabilities.Features` 包含 `config-render`，不含 `hot-rate`。

fwdstack 的 `queue/tuncake` 适配器（其 W-15）负责把 `pkt.Meta.Mark`
映射到 tun-cake 的 `pkt.Meta.FwMark`；cake-control 只下发编译后的 fwmark
（1..N），不直接操作队列内部。

### 6.4 版本协商与兼容

- `proto` 为整数，当前 `1`；不兼容变更升 `2`，旧控制面拒绝连接并给出
  明确错误；
- 新增字段/op 属于兼容变更，旧端忽略未知 JSON 字段；
- `Capabilities.Features` 是能力位，控制面必须按能力降级，不得假设；
- 控制面启动时对每个数据面 `hello`，把 `proto`/`features` 写入
  `links`/`state`，并在 `/v1/state` 展示；
- 契约测试：固定 JSON 金样 + 双向兼容（旧数据面 + 新控制面，新数据面 +
  旧控制面）。

### 6.5 应用顺序与回滚

1. **fwdstack 先、tun-cake 后**：分流/mark 先就位，整形后生效，避免短时间
   把未分类流量按默认 tin 处理；
2. 每个 `Apply` 带 `generation`；成功后记录 `applied_hash`；
3. 若 tun-cake 失败：
   - reconcile 在内存中保留每个数据面的上一份成功 `ApplyRequest`
     （即 last-applied config），对已成功的 fwdstack 用该 config 重新
     `Apply(previous_generation)` 回滚；
   - 回滚成功 → `degraded`，保留上一 applied；
   - 回滚失败 → `failed`，停止自动重试，发 `error` 事件，要求人工；
4. 自动重试只针对 `ErrUnavailable`/超时/`retryable=true`；退避
   1s→2s→4s→…→30s，带 jitter；`ErrRejected` 不重试；
5. 同一 `generation` 的 apply 串行；不同 generation 不并发。

### 6.6 结构性变更与重启

- API 返回 `ApplyResult.RequiresRestart=true` + `pending_restart`；
- `state.status=pending_restart`，`/v1/state` 明确展示“需重启数据面”；
- 控制面不自动重启数据面（避免中断）；提供 `cakectl restart --dataplane
  tuncake` 需显式确认；后续 W-11 若实现 shadow engine/无损迁移，再把
  能力位改为 `hot-structural`；
- 重启后 reconciler 用同一 generation 重新 apply，幂等键保证不重复。

---

## 7. autorate-ingress（W-12）

### 7.1 信号、单位与来源

| 信号 | 来源 | 单位 | 用途 |
|---|---|---|---|
| `base_delay` | tun-cake（CAKE `base_delay` EWMA） | ns | 估计链路基线 RTT |
| `peak_delay` | tun-cake（CAKE `peak_delay` EWMA） | ns | 检测 standing queue |
| `avg_delay` | tun-cake（CAKE `avge_delay` EWMA） | ns | CoDel target 判定 |
| RTT 直方图 | tun-cake stats | ns | p50/p95/p99 展示与告警 |
| `tin_bytes/packets` | tun-cake stats | B / count | 吞吐、丢包率 |
| `estimated_peak_bps` | tun-cake autorate 测量（CAKE EWMA） | bit/s | 容量上界、冷启动 |
| `window_bytes/duration` | tun-cake autorate 测量 | B / ns | 诊断与契约测试 |
| `e2e_rtt` | 可选 TCP timestamp/seq 采样 | ns | 端到端 RTT（阶段 2/能力可选） |
| `backlog_bytes` | tun-cake/fwdstack | B | 队列/BDP 判定 |
| `rate_bps` | 当前配置 | bit/s | 控制器状态 |

**关键约定**：数据面测量、控制面决策。tun-cake 只维护廉价 EWMA/窗口
计数；不在数据面跑 AIMD，也不因控制面慢而阻塞包路径。表中的
`bytes/packets/drops/ecn` 都是**单调累计计数器**；控制器保存上一 tick 计算
增量 `Δ`，窗口样本（`CapacitySample`）是离散事件，不参与累计。

**per-tin 聚合**：延迟信号按 tin 上报；MVP 控制器取
`base = min(base_delay[tin])`、`peak = max(peak_delay[tin])`（最保守），
`tin` 级独立速率控制留到阶段 2。若某 tin 无样本，忽略该 tin 而不是当 0。

**RTT 代理的边界（必须写进文档/状态）**：

- `base_delay / peak_delay / avg_delay` 是引擎内 **enqueue→dequeue 的
  sojourn**，是 RTT 代理，不是端到端 TCP RTT；
- 在 ingress 整形场景，真正的 bufferbloat 可能发生在下游瓶颈，本机
  sojourn 只反映“我们自己的队列”。因此 sojourn 不能单独证明下游不排队；
- W-12 可选实现 `e2e-rtt` 能力：在 TCP timestamp echo 或 `seq→ACK`
  映射上采样端到端 RTT（见 §7.3），并把它与 sojourn 融合；
- 没有 e2e 样本时，控制器降低 RTT 信号权重、提高 CAKE 峰值权重，并在
  `/v1/autorate` 明确标注 `rtt_source=sojourn`，不得宣称“端到端 RTT”。

### 7.2 CAKE ingress 补全（内核等价测量）

内核 `sch_cake.c` 的 `CAKE_FLAG_AUTORATE_INGRESS` 逻辑（`cake_enqueue()`
末尾）是这个测量的参考实现。**该测量在 tun-cake 的 enqueue 路径内完成**
（每包 O(1)），因为 packet-interval 只有数据面看得到：

```
packet_interval = min(now - last_packet_time, 1s)
avg_packet_interval = ewma(avg_packet_interval, packet_interval,
                          shift = packet_interval > avg ? 2 : 8)
last_packet_time = now

if packet_interval > avg_packet_interval:
    window_interval = now - window_begin
    b = window_bytes * 1e9 / window_interval          // B/s
    avg_peak_bandwidth = ewma(avg_peak_bandwidth, b,
                              shift = b > avg_peak ? 2 : 8)
    window_bytes = 0
    window_begin = now
    // 注意：tun-cake 不在这里改自己的 rate；
    // 它只把 avg_peak_bandwidth 作为信号暴露给控制面。
else:
    window_bytes = 0
    last_packet_time = now
```

其中 `ewma(avg, sample, shift) = avg - avg>>shift + sample>>shift`
（即 alpha=1/4 当 shift=2，alpha=1/256 当 shift=8），与内核
`cake_ewma()` 完全一致。250ms 门控只用于**发布样本**（避免控制面
每包都被唤醒），不再触发数据面自改速率：

```
if now > last_publish_time + 250ms:
    publish CapacitySample{EstimatedPeakBps: avg_peak_bandwidth * 8}
    last_publish_time = now
```

tun-cake 暴露：

```go
type CapacitySample struct {
    Seq                 uint64    `json:"seq"`      // 单调递增，便于检测丢样
    At                  time.Time `json:"at"`
    WindowBytes         uint64    `json:"window_bytes"`      // 最近一次关闭的窗口
    WindowDurationNS    int64     `json:"window_duration_ns"`
    PacketIntervalNS    int64     `json:"packet_interval_ns"`
    AvgPacketIntervalNS int64     `json:"avg_packet_interval_ns"`
    // EstimatedPeakBps 是内核等价 EWMA 的结果（bit/s），控制面的权威输入。
    EstimatedPeakBps    uint64    `json:"estimated_peak_bps"`
    WindowsClosed       uint64    `json:"windows_closed"`
    LastWindowAt        time.Time `json:"last_window_at"`
}
```

控制面每个 tick（默认 250ms）读取最近样本，把
`EstimatedPeakBps` 作为容量上界/冷启动信号；`WindowBytes/
WindowDurationNS`、`Seq`、`WindowsClosed` 只用于诊断和契约测试。
控制面**不重复做峰值 EWMA**（避免二次平滑），也不回写数据面速率，
除非它自己的 RTT 状态机决定要改。

**为什么这样分**：峰值估计需要每包信息，必须在数据面；RTT/丢包/
min-max/用户开关需要跨信号融合与可回放，放在控制面。数据面不做 AIMD，
控制面不做每包测量。

**验收归属**：内核等价性由 tun-cake 的参考实现测试保证（固定包时序
trace → `EstimatedPeakBps` 与 `cake_ewma` 金样一致）；cake-control 在
契约/e2e 中校验样本 `Seq` 单调、单位正确、估算在合理区间，并用录制
样本驱动自己的控制律。

### 7.3 RTT / CoDel 控制器

CoDel 的两个核心量：

- `target = 5% × RTT`（论文取 5%，常实现为 5ms）；
- `interval = 100ms`（控制律窗口）。

本项目把它们用于**速率**而不是丢包：

```
if e2e_available:
    base   = min(base_delay, e2e_base)
    target = clamp(e2e_base * 5/100, 1ms, 20ms)
    qdelay = max(peak_delay, e2e_peak - e2e_base)
else:
    base   = base_delay（无样本时用配置 target）
    target = clamp(base * 5/100, 1ms, 20ms)
    qdelay = peak_delay
if policy.target_ms > 0: target = policy.target_ms
interval = clamp(max(100ms, 8*target), 100ms, 1s)
```

**可选 e2e RTT 采样**（`e2e-rtt` 能力，W-12 之后/W-14 之前可后置）：

- 只对 TCP 采样，且只采样已建立连接；采样率默认 1/16 流或 1/64 包，
  避免热路径成本/内存放大；
- 两种实现任选：
  - **TCP timestamp echo**：数据包带 TSval，返回 ACK 带 TSEcr；按
    `(flow, TSval) → 本地到达时刻` 建一个小 map（每流最多 4 项），
    ACK 到达时 `rtt = now - arrival`；
  - **seq→ACK**：记录 `(flow, seq) → arrival`（每流最多 4 个未确认段），
    ACK 覆盖 `seq` 时计算 RTT；只取最早未确认段，忽略重传歧义；
- 每个 flow 的 map 有上限（4 项）；全局 map 上限（默认 64k flow）；
  满了 LRU 淘汰并计数 `e2e_rtt_miss`；不记录 payload；
- 排除 SYN/FIN/RST、DSACK、时间戳回退；样本为负时丢弃并计数；
- 结果用与 CAKE 相同的 EWMA（shift 2/8）得到 `e2e_base/e2e_peak`，
  并进入 RTT 直方图；
- 没有 `e2e-rtt` 能力时，状态标注 `rtt_source=sojourn`，控制器不得把
  sojourn 当作端到端 RTT 宣传。

每 250ms 一个 tick，读取窗口内增量：

```
qdelay   = peak_delay                    // standing queue 的峰值代理
avg      = avg_delay
drops    = Δdrops / max(Δpackets,1)
standing = (avg > target) || (qdelay > 2*target)
```

状态机：

| 状态 | 进入 | 行为 |
|---|---|---|
| `init` | 启动/链路变更 | `rate = initial`（0 时用 `peak*15/16`，再不行用 `max/2`）；等待 2 个窗口 |
| `probe` | 空闲/低延迟 | 每 `probe_windows=4` 且 `qdelay < target`、`drops < 0.1%`，`rate += max(rate/32, 64kbit/s)`，不超过 ceiling |
| `stable` | `target ≤ qdelay ≤ 2*target` | 保持；连续 4 个窗口低于 target 回到 `probe` |
| `congested` | `qdelay > 2*target` 连续 2 窗，或 `drops > 0.5%` | `rate = max(rate*15/16, min)`；`qdelay > 4*target` 时 `rate*7/8`；进入 `hold` 2 窗 |
| `hold` | 刚降速 | 不增；等 2 窗确认 |
| `drain` | `backlog > 2*BDP` 或 `qdelay > 8*target` | 一次性 `rate = max(rate/2, min)`，再 `hold` |
| `fallback` | 连续 3 窗无 RTT 样本 | 只用 CAKE 峰值：`rate = min(max, peak*15/16)`；有样本后回 `init` |

`ceiling`：

```
ceiling = max_bps
if respect_peak && peak_bps > 0:
    ceiling = min(ceiling, peak_bps * 15 / 16)
```

**增加/减少速率**：

- 减少立即生效；增加必须满足 `now - last_increase >= 1s`；
- 单 tick 变化不超过 `25%`（drain 除外）；
- 新速率与当前差异 `< 3%` 时跳过（死区）；
- 量化为 1 kbit/s；
- 速率下限 `min_bps`，上限 `max_bps`，且 `rate` 不能为 0（除非
  `autorate=off` 且用户显式 unlimited）；
- 连续两次降速且间隔 <10s，下一次 probe 步长减半（foldback，防振荡）。

### 7.4 双信号融合

```
func Decide(s Sample, st State) Decision {
    // 1) CAKE 峰值（数据面已经做过内核等价 EWMA，此处不再平滑）
    if s.Capacity.Valid && s.Capacity.EstimatedPeakBps > 0 {
        peak = s.Capacity.EstimatedPeakBps
        ceiling = min(policy.Max, peak*15/16)
    } else {
        peak = st.Peak // 沿用上一有效值
        ceiling = policy.Max
    }
    // 2) 初始速率
    if st.State == Init {
        rate = pickInitial(policy.Initial, ceiling, policy.Max)
        return Decision{Rate: rate, State: Probe}
    }
    // 3) RTT 状态机（§7.3）
    rate = rttStep(st, s, ceiling)
    // 4) 峰值钳制（可配置）
    if policy.RespectPeak && peak > 0 {
        rate = min(rate, peak*15/16)
    }
    rate = clamp(rate, policy.Min, policy.Max)
    return Decision{Rate: rate, State: nextState}
}
```

**优先级**：`drain`/`congested` 的降速优先于峰值增加；峰值只作为上界，
不单独把速率推高（避免峰值估计偏高导致 bufferbloat）。

### 7.5 默认值与安全钳制

| 参数 | 默认 | 说明 |
|---|---|---|
| `autorate` | `off` | MVP 默认关闭；显式开启才动速率 |
| `mode` | `hybrid`（开启时） | cake-ingress + codel |
| `min_bps` | 1 Mbit/s | 低于此无意义；可配置 |
| `max_bps` | 1 Gbit/s | 防止误配；可配置 |
| `initial_bps` | 0 | 自动：`peak*15/16` 或 `max/2` |
| `respect_peak` | true | 不超过峰值估计的 15/16 |
| `target_ms` | 5 | 无 RTT 样本时 |
| `interval_ms` | 100 | CoDel 默认 |
| tick | 250ms | 与内核重配置节奏一致 |
| `probe_windows` | 4 | 1s |
| `hold_windows` | 2 | 500ms |
| 死区 | 3% | 抑制抖动 |
| 最大单步 | 25% | 抑制振荡 |

**安全**：任何情况下不得把速率设到 0 导致断网（除非用户显式 `off` +
`rate_bits=0`）；配置 `min_bps` 优先于控制器；数据面拒绝时保留上一速率并
告警；连续 5 次 apply 失败自动关闭 autorate（fail-safe），进入 `fallback`
并等待人工。

### 7.6 伪代码（完整 tick）

```
func (c *Controller) Tick(now, snap) Decision {
    s := extract(snap)
    st := c.state[s.Link]

    // 1) 读取数据面峰值估计（已由 tun-cake 做内核等价 EWMA）
    if s.Capacity != nil && s.Capacity.EstimatedPeakBps > 0 {
        st.Peak = s.Capacity.EstimatedPeakBps
        st.PeakAt = now
    }
    if st.Peak == 0 {
        st.Peak = s.CurrentRate
    }

    // 2) 无样本/过期 → fallback
    if now.Sub(st.LastRTTAt) > 3*c.tick {
        return c.fallback(st)
    }

    // 3) 状态机
    qdelay := computeQDelay(s) // §7.3：max(peak_delay, e2e_peak-e2e_base)
    switch st.State {
    case Init:
        st.Rate = pickInitial(...)
        st.State = Probe
    case Probe:
        if qdelay > 2*target || s.DropRate > 0.005 {
            st.Rate = dec(st.Rate, 15, 16); st.State = Hold
        } else if now.Sub(st.LastIncrease) >= time.Second {
            st.Rate = inc(st.Rate, 1, 32); st.LastIncrease = now
        }
    case Stable:
        if qdelay > 2*target { st.Rate = dec(st.Rate,15,16); st.State=Hold }
        else if qdelay < target && s.DropRate < 0.001 { st.ProbeCount++ }
        if st.ProbeCount >= 4 { st.State=Probe; st.ProbeCount=0 }
    case Hold:
        if now.Sub(st.HoldUntil) >= 0 { st.State=Probe }
    }
    // 4) 钳制 + 量化 + 死区
    rate := quantize(clamp(st.Rate, min, min(max, ceiling)))
    if abs(rate-st.Rate) < st.Rate*3/100 { rate = st.Rate }
    if rate == st.Rate { return Decision{NoChange:true} }
    return Decision{Rate:rate, State:st.State, Reason:...}
}
```

### 7.7 验收指标与测试向量

- **内核等价**：固定包时序 trace、相同窗口关闭顺序与 250ms 发布门控下，
  tun-cake 估计器输出的 `estimated_peak_bps` 与内核整数结果一致
  （±1 bit/s，B/s×8 后比较）；`cake_ewma` 移位实现做 golden。cake-control
  消费同一份 trace 的录制样本，断言单位换算与钳制正确。
- **收敛**：100 Mbit/s、base RTT 20ms、target 1ms；从 20 Mbit/s 起步，
  30s 内进入 `[90,100] Mbit/s`；不超 105 Mbit/s；p95 队列延迟 < 20ms。
- **抗 bufferbloat**：注入 500ms 额外延迟，2s 内速率下降 ≥25%，延迟回落
  后 30s 内恢复 ≥80% 初始值。
- **空闲**：无包 5s，速率保持（不因 0 样本降速）；恢复后不超调 >10%。
- **丢包**：1% 随机丢包不导致速率 <50%；5% 丢包允许降速但不振荡。
- **Wi-Fi 聚合突发**：峰值估计不被单次聚合拉高 >10%（tun-cake 估计器
  单元测试 + cake-control 契约样本）。
- **无 RTT 样本**：3 窗后 fallback 到峰值，且不把速率降到 0。
- **e2e RTT 采样**：合成 TCP timestamp/seq→ACK 轨迹得到预期 RTT；
  重传/DSACK/时间戳回退不产生样本；map 满时 LRU 淘汰且计数；无
  `e2e-rtt` 能力时明确回退到 sojourn。
- **apply 失败**：连续 5 次失败关闭 autorate，状态/事件可见。

---

## 8. 分流规则（W-13）

### 8.1 匹配维度与解析时机

| 维度 | 解析时机 | 数据面需要 | 平台依赖 |
|---|---|---|---|
| app | 流建立时 | `fwmark = class+1` | FlowOwner（UID/PID/包名） |
| domain | DNS 应答时 → IP 集 | `fwmark = class+1` | DNS observer 或静态 CIDR |
| CIDR | 编译时 | `fwmark = class+1` | 无 |
| port/proto | 编译时 | `fwmark = class+1` | 无 |
| DSCP | 包内 | 现有 DSCP / 或 wash+mark | 无 |
| direction/link | 编译时 | 选择数据面 | 无 |

**核心原则**：数据面不做域名/应用字符串匹配，只接受“这个流用哪个
class”。这样：

- 数据面热路径零字符串/零 DNS；
- 规则可以在控制面完整测试；
- 平台能力缺失时只影响对应维度，不影响 CIDR/port 规则。

### 8.2 FlowOwner（应用归属）

```go
package rules

type FlowOwner interface {
    // Lookup 返回应用标识；found=false 表示平台不支持或查不到。
    Lookup(ctx context.Context, flow FlowKey) (Owner, bool, error)
}

type Owner struct {
    UID     uint32
    PID     uint32
    Package string // Android 包名 / Windows 包族名 / Linux 可执行名
    Source  string // uid|pid|package|unknown
}
```

平台实现：

- **Android 10+**：`ConnectivityManager.getConnectionOwnerUid(protocol,
  local, remote)` → UID → `PackageManager.getPackagesForUid`；需要
  `ACCESS_NETWORK_STATE`；在 VpnService 内调用；缓存 TTL 30s。
- **Linux**：`NETLINK_SOCK_DIAG`（`SOCK_DIAG_BY_FAMILY`）查 socket
  inode/cookie，再扫 `/proc/<pid>/fd` 映射到 PID/UID；需要 root 或
  `CAP_NET_ADMIN`；可选 eBPF `bpf_get_socket_uid`（W-14 优化）；缓存 TTL
  10s；查不到时返回 `found=false`。
- **Windows**：`GetExtendedTcpTable(TCP_TABLE_OWNER_PID_ALL)` /
  `GetExtendedUdpTable` 按五元组查 PID → `QueryFullProcessImageName` /
  `GetPackageFullName`；需要管理员权限才能看全部进程；缓存 TTL 10s。
- **兜底**：`found=false`，规则继续匹配 domain/CIDR/port；计数
  `owner_miss`；若规则只有 app 维度则跳过该规则（不命中默认高优先级）。

**缓存键**：`(proto, src, sport, dst, dport)`；TCP 在 FIN/RST 后延迟删除；
UDP 使用 idle timeout 30s。缓存有上限（默认 64k），LRU 淘汰。

### 8.3 DNS / domain → IP 生命周期

```go
type DNSObserver interface {
    // Observe 在收到 DNS 应答时调用；addrs 可能为空（NXDOMAIN）。
    Observe(qname string, addrs []netip.Addr, ttl time.Duration)
    Close() error
}
```

实现层次：

1. **静态 CIDR**（默认）：domain 规则必须同时提供 `cidrs`，或返回
   `domain.requires_dns_observer` warning 并跳过；
2. **DNS 代理**（可选）：在 127.0.0.1:53（Linux/Windows）或 VPN DNS
   （Android）监听，转发到上游，记录 `qname → addrs` 与 TTL；只观察，
   不修改应答；对 DoH/DoT 不可见；
3. **系统事件**（可选）：Windows ETW DNS Client / Linux nftables log；
   阶段 2。

规则编译时：

- `domain` 规范化为小写、IDNA ASCII、去掉末尾点；只允许后缀匹配
  （`example.com` 匹配 `a.example.com`，不匹配 `notexample.com`）；
- 编译时为**每个唯一 domain pattern** 建一个 `domain_set`；`domain_entries`
  存 pattern，`ip_entries` 存解析结果 + 过期时间；规则引用 set；
- DNS 应答到达时，对 `qname` 做后缀匹配，找到所有命中的 pattern，
  把应答 IP 写入各 pattern 对应 set 的 `ip_entries`；一个 IP 可属于多个
  set；
- DNS 应答 TTL 最小 30s、最大 1h；过期后从内存 trie 删除；SQLite 保留
  历史用于冷启动（过期记录不加载）；
- 集合上限：每 set 100k IP、全局 500k；超限 LRU 淘汰并告警；
- 域名/IP 变更不重写用户策略 revision，只更新 `domain_sets` 并触发
  `rules.Program` 重新编译（`rules_epoch++`），数据面无需感知。

### 8.4 规则编译与匹配

```go
package rules

type Program struct {
    Epoch   uint64
    PolicyID string
    Revision int64
    Rules   []CompiledRule // 已按优先级排序
    Apps    map[string]int // package -> first rule index
    Domains *suffixTrie
    CIDRs   *cidrTrie
    Default Action
}

type CompiledRule struct {
    RuleID   string
    Priority int
    Match    CompiledMatch
    Action   Action
}

func (p *Program) Match(ctx MatchContext) (Action, bool)
```

`MatchContext` 由数据面在流建立时构造：

```go
type MatchContext struct {
    Link      string
    Direction Direction
    Proto     uint8
    Src, Dst  netip.Addr
    SPort, DPort uint16
    DSCP      uint8
    Owner     Owner
    DomainIPs []netip.Addr // 可选：反向 DNS 缓存，MVP 不做
}
```

匹配顺序（与 §4.4 一致）：`app → domain → CIDR → port → DSCP → default`，
但实现上按排序后的规则数组逐条匹配，保证“高优先级跨维度”优先。域名后缀
trie 与 CIDR trie 只用于快速排除，不改变顺序。

**流建立时缓存**：fwdstack 在 conntrack 新 entry 上保存 `Mark`；后续包
直接复用，不重复查 trie/owner。TCP 重传/乱序不重新分类；UDP 每个 flow
一次。规则变更后：

- 新流立即用新 Program；
- 旧流保持旧 mark（避免中断）；API 可选 `flush_flows=true` 清空
  conntrack（默认 false）；
- `program_epoch` 随 snapshot 上报，便于排查。

### 8.5 下发到数据面

- 控制面把规则解析成每个 link 的 **fwmark 选择表**。编译阶段已经用
  `tin_order` 把逻辑 class 转成 fwmark（§4.2），数据面不再做 class→tin
  映射：
  ```json
  {"rules":[{"match":{"cidr":"203.0.113.0/24"},"fwmark":2}, ...],
   "default_fwmark":2,"epoch":7,"tin_order":[1,0,2,3]}
  ```
- fwdstack 侧在 conntrack 新流上查表，设置 `pkt.Meta.Mark = fwmark`
  （1..N）；`queue/tuncake` 适配器把它映射为 `pkt.Meta.FwMark`；
- `tin_order` 随表下发仅用于诊断/契约校验；若数据面 `tin_order` 与编译时
  不一致（数据面升级/模式变更），apply 必须拒绝并提示重新编译，不得
  用旧 fwmark 继续；
- tun-cake 的 `selectTin()` 已经支持 `fwmark ∈ [1,tinCount]` →
  `tin_order[fwmark-1]`，无需新增算法；
- 若 fwdstack 不在路径上（独立 tun-cake），只能设置全局 `FwMark`；
  per-app/domain 规则返回 `unsupported`，不静默忽略；
- DSCP 规则：默认保留原 DSCP；若 `wash=true`，先按原 DSCP 分类再清空，
  与 tun-cake 语义一致。

### 8.6 局限与明确不做

- 不解析 TLS SNI/QUIC Initial（阶段 2 可加，需谨慎）；
- 不做 DoH/DoT 内容解析；
- 不保证 CDN 共享 IP 的域名归属；
- 不做 IPv6 隐私地址的反向 DNS；
- app 归属依赖平台 API，查不到时降级，不猜；
- 不做 per-flow 限速（`Action.RateBps` 在 MVP 返回 `unsupported`）。

---

## 9. 平台集成（W-14）

> **W-14 实现边界（2026-12-19）**：控制面侧已落地 Linux systemd
> notify/信号与 SIGHUP 重载、Unix socket 0600 + `SO_PEERCRED`、Windows
> Service runner + named pipe ACL（基于 `golang.org/x/sys/windows`，未引入
> `go-winio`）、YAML/JSON 配置、daemon/cakectl 接线、dataplane supervisor
> 退避重连、telemetry 轮询与 Android 嵌入式生命周期。真实平台 FlowOwner
> （netlink+/proc、IP Helper、`getConnectionOwnerUid`）、DNS 代理、
> `wintun`/Android `FromFD` 数据面后端尚未实现；`last_good.json` fail-static
> 由 W-17 补齐（见 §2.4/§5.2）；Windows/Android 运行期行为未在对应真机/
> runner 验证。详见 [PLATFORMS.md](PLATFORMS.md) 与
> [W-14 验收记录](acceptance/w14-platform.md)。

### 9.1 能力矩阵

| 能力 | Linux | Windows | Android |
|---|---|---|---|
| 数据面 | tun-cake + fwdstack | tun-cake + fwdstack（wintun） | tun-cake + fwdstack（VpnService fd） |
| 控制面形态 | daemon | Windows Service | 进程内库（AAR） |
| 控制端点 | Unix socket | named pipe | Go interface |
| 热速率 | ✅ | ✅ | ✅ |
| 结构性热更 | 需重启（MVP） | 需重启 | 需重启 |
| per-packet mark | fwdstack 进程内 | fwdstack 进程内 | fwdstack 进程内 |
| app 归属 | netlink + /proc（root） | IP Helper（admin） | getConnectionOwnerUid（API 29+） |
| DNS 观测 | 可选本地代理 | 可选本地代理 | VPN DNS 代理 |
| SQLite | `modernc.org/sqlite` | 同 | 同（纯 Go） |
| 交叉构建 | native | `GOOS=windows` | `GOOS=android GOARCH=arm64` |
| CI | 原生 + netns | windows runner | 交叉构建 + 模拟器夜间 |

### 9.2 Linux

- **服务**：systemd unit，`Type=notify` 可选；`Restart=on-failure`；
  `AmbientCapabilities=CAP_NET_ADMIN CAP_NET_RAW`；`NoNewPrivileges=yes`；
  `ProtectSystem=strict`，只允许写 `/var/lib/cake-control` 与
  `/run/cake-control`。
- **路径**：`/etc/cake-control/config.yaml`、`/var/lib/cake-control/state.db`、
  `/run/cake-control/control.sock`（0600）、`/var/log/cake-control/`（可选）。
- **网络命名空间**：e2e 用 `ip netns` + veth + TUN；脚本需 root；
  普通单测不需要。
- **FlowOwner**：netlink diag + `/proc`；生产建议 eBPF（阶段 2）；
  没有权限时 `owner_miss` 可见。
- **DNS 代理**：默认关闭；开启时监听 `127.0.0.1:53`，需要 `CAP_NET_BIND_SERVICE`
  或 root；与 systemd-resolved 冲突时改用 `127.0.0.53:5353` 并显式配置。
- **信号**：`SIGHUP` 重新加载运行时配置（不是策略；策略走 API）；
  `SIGTERM` 优雅关闭（停止 reconcile、关闭 socket、flush last_good）。

### 9.3 Windows

- **服务**：`golang.org/x/sys/windows/svc`；服务名 `cake-control`；
  启动类型 auto；失败恢复策略；事件日志写入 `Application`。
- **命名管道**：`\\.\pipe\cake-control`；ACL 仅 `Administrators` +
  `NT SERVICE\cake-control`；用 `github.com/Microsoft/go-winio` 的
  `ListenPipe` 得到 `net.Listener`，在其上跑同一 `http.Handler`；请求体
  ≤1MiB，读写超时 5s。
- **路径**：`%ProgramData%\cake-control\state.db`、
  `%ProgramData%\cake-control\config.yaml`、`%ProgramData%\cake-control\logs\`。
- **FlowOwner**：`iphlpapi.dll` 的 `GetExtendedTcpTable`/`GetExtendedUdpTable`；
  PID → 进程路径/包名；需要管理员；缓存。
- **wintun**：由 fwdstack/tun-cake 的 Windows 后端负责；控制面只通过
  `DataPlane` 接口，不直接加载驱动。
- **CI**：`windows-latest` 上 `go build ./...`、`go test ./...`（跳过
  TUN 集成）；服务安装/管道冒烟用 PowerShell 脚本，需管理员时标记
  `continue-on-error` 或仅在 nightly 跑。

### 9.4 Android

- **库**：`gomobile bind -target=android` 生成 AAR；导出 `mobile` 包的
  简单类型；`mobile` 只依赖 `control/` 与 `api/v1`。
- **VpnService**：`Builder.addAddress/addRoute/addDnsServer`；fd 通过
  `ParcelFileDescriptor` 交给 Go；`protect()` 上游 socket；生命周期由
  `Service` 控制。
- **FlowOwner**：`ConnectivityManager.getConnectionOwnerUid`（API 29+）；
  低版本返回 `found=false`；UID→包名用 `PackageManager`；缓存 30s。
- **DNS**：VPN DNS 指向控制面在 TUN 内的代理地址（如 `10.0.0.2:53`）；
  代理转发到上游并观察 TTL；DoH/DoT 不可见，降级到 CIDR。
- **存储**：`Context.getFilesDir()/cake-control/state.db`；WAL；应用卸载
  即删除；备份由 Android Auto Backup 控制（建议排除，避免策略泄漏）。
- **电量**：默认 tick 250ms；`PowerManager.isDeviceIdleMode()` 时降到 1s；
  Doze 下停止 autorate 增长，只允许降速。
- **CI**：`GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...`；
  `gomobile bind`；模拟器（API 30+）夜间跑 VpnService 冒烟；不要求
  root。

### 9.5 生命周期

```
启动 → 读运行时配置 → 打开 DB → 迁移 → 加载 active_state/last_good
     → 连接数据面（hello/describe）→ 编译 active policy
     → reconcile（若 pending）→ 启动 server → 启动 telemetry/autorate
关闭 → 停止接受写 → 等待 reconcile/apply 完成（有 deadline）
     → flush last_good → 关闭 autorate/telemetry → 关闭 DB → 关闭 socket
```

- 启动顺序：数据面先起（外部 systemd 依赖），控制面后起；控制面启动时
  数据面不在线不应崩溃，进入 `degraded` 并重试。
- 关闭顺序：先停止 API 写，再停止 autorate，最后关闭数据面连接；不主动
  关闭数据面进程。
- Android：`onDestroy`/`onRevoke` 走同一关闭路径；VpnService 被系统杀死
  时数据面随之停止，重启后从 last_good 恢复。

---

## 10. 对外 API

### 10.1 传输、版本与认证

- **传输**：HTTP/1.1 + JSON；Linux/Windows 用本地 socket/pipe（无 TCP）；
  可选 `--listen 127.0.0.1:8080` 用于开发；远程/非 loopback 访问必须显式
  开启 mTLS（W-18）。
- **版本**：URL `/v1/...`；响应含 `apiVersion`；不兼容变更开 `/v2`。
- **认证**：本地 socket 权限即认证；loopback TCP 开发模式用 `auth_token`
  Bearer；mTLS 模式要求由 `tls_client_ca_file` 验证的客户端证书（最低
  TLS 1.2），并要求证书 Subject.CommonName 或任一 DNS SAN 精确命中
  `tls_allowed_clients` ACL；若同时配置 `auth_token` 则 Bearer 为额外因子。
  不做 cookie/session。TCP/mTLS 模式下 TLS 证书/私钥/客户端 CA/CRL/ACL 与
  `auth_token` 可通过 SIGHUP 原子热轮换（W-20/W-23）：先完整校验/加载新凭证
  再一次性切换，失败保留旧凭证；变更在后续 TLS 握手/HTTP 请求生效，已建立
  TLS 会话不强制断开；传输模式/监听地址等结构性变更仍需重启。W-23 起可选
  `tls_crl_file`（PEM `X509 CRL`（可多个）或 DER）提供客户端证书吊销：CRL
  须由 `tls_client_ca_file` 中的 CA 签发且处于 `[thisUpdate, nextUpdate)`；
  握手拒绝已吊销或未被 CRL 覆盖的客户端证书，已建立连接的下一个 HTTP 请求
  按当前 CRL 复查失败返回 `403 auth.client_revoked`。不支持跳过证书校验的
  开关；OCSP 与按路径 RBAC 未实现。
- **限额**：请求体 ≤1MiB；规则 ≤10k；超时：读 5s、apply 5s、list 2s。
- **幂等**：写请求支持 `Idempotency-Key`；并发写用 `If-Match:
  "<generation>"`（等价于 `expected_generation`）。
- **错误**：RFC 7807 `application/problem+json`：

```json
{
  "type": "https://cake-control.local/errors/invalid-policy",
  "title": "invalid policy",
  "status": 422,
  "code": "policy.invalid_rate",
  "detail": "min_bps must be <= initial_bps",
  "instance": "/v1/policies/home/activate",
  "diagnostics": [{"severity":"error","code":"policy.invalid_rate","path":"/links/0/rate/min_bps","message":"..."}]
}
```

### 10.2 端点

| Method | Path | 说明 |
|---|---|---|
| GET | `/v1/healthz` | 进程存活 |
| GET | `/v1/readyz` | DB/数据面/编译就绪；degraded 时 503 |
| GET | `/v1/version` | 版本、commit、proto |
| GET | `/v1/state` | active generation、applied、status、capabilities |
| GET | `/v1/links` | link 列表与能力 |
| GET | `/v1/policies` | 策略摘要 |
| POST | `/v1/policies` | 新建策略 + revision 1（不激活） |
| GET | `/v1/policies/{id}` | 最新 revision |
| PUT | `/v1/policies/{id}` | 新 revision（乐观锁 `If-Match`） |
| GET | `/v1/policies/{id}/revisions` | 历史 |
| POST | `/v1/policies/{id}/validate` | 只编译，返回诊断 |
| POST | `/v1/policies/{id}/activate` | 激活某 revision，产生 generation |
| POST | `/v1/policies/{id}/rollback` | 回滚到上一 applied |
| GET | `/v1/autorate` | 各 link 状态/速率/状态机 |
| POST | `/v1/autorate/{link}` | `{"mode":"off / cake-ingress / codel / hybrid"}` |
| GET | `/v1/stats` | 聚合统计（可 `?window=1m`；非法/非正 duration 返回 `400 stats.invalid_window`） |
| GET | `/metrics`、`/v1/metrics` | Prometheus 文本指标（`text/plain; version=0.0.4`；设计 §11.1） |
| GET | `/v1/events` | 最近事件（`?limit=` 默认 100/上限 1000）；`?stream=1` 或 `Accept: text/event-stream` 为 SSE 实时流（W-19）；`Last-Event-ID`/`?last_event_id=` 断点续传（W-22） |
| GET | `/v1/audit` | 审计（分页/过滤） |
| POST | `/v1/db/backup` | 备份（本机管理员） |
| POST | `/v1/db/verify` | 只读校验已有备份（`422 backup.invalid`） |
| POST | `/v1/db/migrate` | 在线幂等执行嵌入的前向迁移（W-21） |
| POST | `/v1/dataplanes/{name}/reconnect` | 重连数据面 |
| POST | `/v1/dataplanes/{name}/restart` | 显式重启（需确认 token） |

SSE 事件流（W-19）：`GET /v1/events?stream=1` 先按时间正序回放最近持久化事件
（每条带 `id:` + `data:`），随后推送进程内事件总线实时事件（无持久化 `id`，
代际写入 `DetailJSON`）；每 15s 发 `: keep-alive` 注释心跳，慢订阅者丢弃而
不阻塞 apply；认证/传输与普通端点一致。`cakectl events --follow` 消费该流并
逐行输出事件 JSON（NDJSON）。未持久化的总线事件不在重连后补发。

SSE 断点续传（W-22）：`Last-Event-ID` 请求头（或 `?last_event_id=` 查询参数）
提供非负 int64 游标；非法游标返回 `400 events.invalid_last_event_id`。带游标
时只回放 `id > cursor` 的持久化事件（id 升序，最多 `limit` 条，默认 100/上限
1000）后接续实时事件；无游标仍回放最近 `limit` 条。SQLite 通过可选
`store.EventResumer.ListEventsAfter` 直接按游标查询，其他 Store 回退到
`ListEvents` 过滤；实时总线事件无 `id`，不可续传/去重。`cakectl events
--follow --last-event-id N` 发送续传请求头。

### 10.3 示例

**创建并激活**：

```http
POST /v1/policies
Content-Type: application/json
Idempotency-Key: 0f3c...

{"apiVersion":"cake-control/v1","id":"home","name":"home","priority":100,
 "links":[{"link":"wan0","direction":"ingress",
   "rate":{"min_bps":8000000,"max_bps":1000000000,"initial_bps":50000000,
           "autorate":"hybrid","target_ms":5,"interval_ms":100},
   "shaper":{"tin_mode":"diffserv4","flow_mode":"triple","ecn":true,
             "overhead":-14,"mpu":64,"ack_filter":"filter"}}],
 "rules":[
   {"id":"work","priority":100,"enabled":true,
    "match":{"apps":["com.example.work"]},"action":{"class":"best_effort"}},
   {"id":"bulk","priority":50,"enabled":true,
    "match":{"domains":["example.com"],"protocols":["tcp"]},"action":{"class":"bulk"}}
 ]}
```

响应 `201`：

```json
{"apiVersion":"cake-control/v1","id":"home","revision":1,
 "hash":"sha256:...","diagnostics":[]}
```

**激活**：

```http
POST /v1/policies/home/activate
Content-Type: application/json
If-Match: "1"

{"revision":1}
```

响应 `202`：

```json
{"generation":7,"status":"pending","applied_generation":6,
 "requires_restart":false,"warnings":[]}
```

**查询状态**：

```json
{"generation":7,"applied_generation":7,"status":"applied",
 "policy_id":"home","revision":1,"capabilities":{
   "tuncake":{"proto":1,"features":["hot-rate","flow-stats","autorate-ingress"],"tins":4},
   "fwdstack":{"proto":1,"features":["config-render"],"tins":0}},
 "autorate":{"wan0":{"mode":"hybrid","state":"stable","rate_bps":94200000,
                      "peak_bps":100000000,"base_delay_ns":18000000}}}
```

### 10.4 CLI（`cakectl`）

```
cakectl policy validate -f home.json
cakectl policy apply -f home.json --activate
cakectl policy get home
cakectl policy revisions home
cakectl policy rollback home
cakectl state
cakectl link ls
cakectl autorate status [--link wan0]
cakectl autorate set --link wan0 --mode hybrid
cakectl stats [--window 5m]
cakectl events --follow [--last-event-id ID]
cakectl audit --since 1h
cakectl doctor
cakectl db backup --to /var/backups/cake-control.db
cakectl db verify --file /var/backups/cake-control.db
cakectl db migrate
```

`cakectl events --follow --last-event-id ID`（W-22）校验 ID 为非负整数并发送
`Last-Event-ID` 请求头续传；`--last-event-id` 未搭配 `--follow` 或 ID 非法时
返回用法错误（退出 2）。

`cakectl db migrate`（W-21）调用 `POST /v1/db/migrate` 并输出服务端 JSON；
服务端 `degraded_readonly` 或不可达映射为退出 3，其余迁移/校验失败退出 1，
不接受额外位置参数（退出 2）。

退出码：0 成功；1 校验/应用失败；2 用法错误；3 数据面不可用（可重试）；
4 需要重启。

### 10.5 安全

- 默认只监听本地；不默认开 TCP。
- socket/pipe 权限最小化；服务账号非 root（Linux 用 capabilities）。
- 不记录包 payload、域名以外的用户数据；日志脱敏。
- 策略文档大小/规则数/域名数有硬上限；domain 不使用正则。
- SQLite 不做应用层加密（MVP）；依赖磁盘加密；备份文件 0600。
- 远程 API 必须 mTLS + ACL；拒绝无认证写。W-18 已落地控制面/CLI 侧：
  `server.Listen` 在 TLS 模式下强制 `RequireAndVerifyClientCert` +
  `VerifyConnection` 白名单校验；`cakectl` 仅通过 `--ca`/`--client-cert`/
  `--client-key` 建立 HTTPS，不提供跳过校验开关。W-20 的 SIGHUP 重载先完整
  校验/加载新凭证再原子切换，失败保留旧状态；旧 TLS 连接不会因证书/CA/ACL
  轮换被强制断开。W-23 起可选 `tls_crl_file` 提供 CRL 吊销：新握手拒绝被
  吊销/未覆盖的客户端证书，已建立连接的下一个 HTTP 请求按当前 CRL 复查并
  返回 `403 auth.client_revoked`；CRL 缺失/损坏/签名不符/不在有效期会使启动
  或重载失败。不自动拉取 CRL 或查询 OCSP，运维须在 `nextUpdate` 前轮换。
- 审计记录 actor/request_id/前后 hash；可选哈希链。

---

## 11. 可观测性与运维

### 11.1 指标（Prometheus 文本）

| 指标 | 类型 | 标签 |
|---|---|---|
| `cake_control_build_info` | gauge | version, commit |
| `cake_control_up` | gauge | — |
| `cake_control_dataplane_up` | gauge | name |
| `cake_control_apply_total` | counter | name, result |
| `cake_control_apply_duration_seconds` | histogram | name |
| `cake_control_generation` | gauge | scope=desired / applied |
| `cake_control_autorate_rate_bps` | gauge | link |
| `cake_control_autorate_peak_bps` | gauge | link |
| `cake_control_autorate_state` | gauge | link, state |
| `cake_control_autorate_changes_total` | counter | link, direction=up / down |
| `cake_control_policy_rules` | gauge | policy |
| `cake_control_owner_miss_total` | counter | platform |
| `cake_control_dns_entries` | gauge | set |
| `cake_control_db_size_bytes` | gauge | — |
| `cake_control_api_requests_total` | counter | method, code |

数据面既有指标（tun-cake `tun_cake_*`、fwdstack）继续由各自暴露；控制面
不重复抓取，只在 `/v1/stats` 聚合展示。

**W-15 实现（2026-12-19）**：`internal/telemetry.Collector` 提供有界 ring
（默认 240 点）、1 分钟桶 rollup（默认 1440 桶/24h）、按窗口读取/降采样、
`(kind,severity)` 事件聚合；`control.Controller` 后台轮询快照并同步
generation、policy rules、owner miss、DNS 条目与 autorate 状态；reconcile
记录 apply/rollback 结果与耗时。`/metrics`（及别名 `/v1/metrics`）输出上表
全部指标，并额外输出事件聚合 `cake_control_events_total{kind,severity}`；
`cake_control_apply_total` 的 `result` 取值包括 `ok/rejected/conflict/
unavailable/requires_restart/error/rollback_ok/rollback_failed`，histogram
带 `_bucket{le=...}`/`_sum`/`_count`。HTTP middleware 统计所有经 handler 的
请求（含 404/400/503）到 `cake_control_api_requests_total{method,code}`。

### 11.2 健康与 doctor

`/v1/readyz` 检查：DB 可写、迁移完成、active policy 可编译、至少一个
数据面在线（可配置为不要求）、autorate 无连续失败。`cakectl doctor` 输出：

> **W-16 实现（2026-12-19）**：`/v1/readyz` 已落地上述联合检查，任一失败
> 返回既有的 `503 server.not_ready`（`instance=/v1/readyz`，`detail` 给出
> 首个失败原因），全部通过返回 `200 {"status":"ready"}`：
> 1) reconciler 已接线且状态为 `applied`（pending/degraded/failed/
>    pending_restart 均 503）；
> 2) SQLite 可选就绪探针 `CheckReady` 读取迁移版本与 checksum，确认嵌入迁移
>    全部登记且一致，再用 `BEGIN IMMEDIATE` 对 `active_state` 执行无副作用
>    UPDATE 后 ROLLBACK 验证可写（不落地任何数据）；只读/已关闭 DB 失败；
> 3) active policy 存在且可按当前数据面能力重新编译，无 error 诊断；
> 4) `require_dataplane=true`（配置默认值）时 registry 非空且至少一个数据面
>    `Snapshot` 成功且未报告 `unavailable`；显式 `false` 时跳过本项（变更需
>    重启）；
> 5) `autorate.Controller` 无任何链路存在连续 apply 失败或 fail-safe 关闭。
>
> `store.ReadyChecker` 是可选接口，不改变既有 `store.Store` 接口与替身；
> 不支持探针的 store 明确返回 503。W-17 起 DB 损坏/迁移失败时若存在
> `last_good.json`，`control.New` 进入 `degraded_readonly`，`/v1/readyz`
> 返回 `503`（`state=degraded_readonly`），无快照时仍显式启动失败；详见
> §2.4/§5.2。

```
[ok]   db: /var/lib/cake-control/state.db (wal, schema=3, size=1.2MiB)
[ok]   tuncake: proto=1 version=1.3.0 generation=7
[warn] fwdstack: config-render only; no admin protocol
[ok]   policy: home rev1 hash=...
[warn] autorate wan0: fallback (no RTT samples for 3 windows)
[ok]   platform: linux/amd64, CAP_NET_ADMIN
```

### 11.3 日志与 trace

- `slog` JSON/text；级别 debug/info/warn/error；不打印包内容。
- 结构化字段：`component`, `link`, `generation`, `policy_id`, `revision`,
  `request_id`, `err`.
- 可选接入 tracekit（舰队标准）：apply/reconcile/autorate 事件；
  热路径不接（控制面 QPS 低）。
- 审计与运行事件分表：`audit_log`（谁改了什么）与 `events`（系统发生了什么）。

### 11.4 备份/恢复/升级

- 升级：先备份 DB；启动时自动迁移；迁移失败回滚二进制并保留 DB 备份。
- 回滚策略：策略 revision 可回滚；二进制升级失败用上一版本 + 旧 schema
  （因此迁移必须向后兼容一个版本，或提供显式降级工具）。
- 备份：`VACUUM INTO`；恢复：停止服务 → 校验 schema/checksum → 替换 →
  启动 → reconcile。
- 数据导出：`cakectl policy get --json` 可导出为文档，便于重建。

---

## 12. 测试策略（W-15 + 三平台 CI）

> **W-15 实现边界（2026-12-19）**：已落地 telemetry ring/rollup/降采样/事件
> 聚合、§11.1 完整 Prometheus 指标、apply/rollback 指标与事件 severity、
> `/metrics`/`/v1/metrics`、`/v1/stats?window=`；新增基于
> `VirtualClock`/`FakeDataPlane` 的确定性测试（无 `time.Sleep`）。CI 补齐
> gofmt/vet/覆盖率门槛/race/四目标交叉构建/Windows 测试，并有显式
> blocked/skipped 的 Linux netns/TUN e2e job。`scripts/e2e-netns.sh` 真实
> 创建 netns/veth/TUN、运行真实 tun-cake 并探测其协议、启动真实
> cake-control 检查 HTTP/指标；但上游 `fwdstack` 仍声明 packet forwarding
> not assembled，且 `tun-cake` 1.2.0 自带 control socket 是 status/flows
> 查询协议而非 cake-control admin JSON-line 协议，因此 G1 限速/autorate/
> 分流/热更新/故障恢复流量断言当前显式 `blocked`（退出码 2），不伪造全绿。
> **W-16 覆盖加固（2026-12-19）**：新增 `/v1/readyz` 各失败分支与
> `store.CheckReady`（迁移缺失/checksum/额外版本/只读/关闭/无副作用）的
> 确定性测试，并补强 clock/event/pipe/platform/tuncake inproc 单测；
> 覆盖率门槛从 W-15 的 72% 收紧为总覆盖率 **75%**、`internal/telemetry` 85%
> （当前总覆盖率 75.45%）。“核心包 ≥85%”仍是阶段目标而非已全部达成；
> G1 真实流量仍因上游 `fwdstack` 未组装转发与 `tun-cake` admin 协议不兼容
> 而 `blocked`（退出码 2）。逐包结果见
> [W-16 验收记录](acceptance/w16-readyz.md) 与
> [W-15 验收记录](acceptance/w15-e2e.md)。
>
> **W-17 数据生命周期与 fail-static（2026-12-19）**：保留清理任务、
> `incremental_vacuum`、备份 fsync/校验/verify API/CLI、`last_good.json`
> 原子写入与 `degraded_readonly` 降级启动已完成并有确定性单测覆盖；数据面
> 真实流量与平台运行期边界仍与 W-14/W-15/W-16 相同（G1 blocked）。
> 详见 [W-17 验收记录](acceptance/w17-lifecycle.md)。
>
> **W-18 远程 mTLS 与传输加固（2026-12-19）**：配置 `tls_cert_file`/
> `tls_key_file`/`tls_client_ca_file`/`tls_allowed_clients` 启用远程 mTLS；
> `server.Listen` 强制客户端证书链 + ACL（CN 或 DNS SAN 精确匹配，可选
> Bearer 叠加）；`cakectl` 支持 `--ca`/`--client-cert`/`--client-key`；
> `auth_token`/TLS 字段热重载显式 require restart。已有确定性测试覆盖
> 允许/拒绝客户端、错误 CA、无证书、ACL 拒绝、组合 Bearer 与 CLI HTTPS；
> 未实现在线证书热轮换/CRL/OCSP 与按路径 RBAC（在线证书/凭证热轮换已由
> W-20 补齐，CRL 已由 W-23 补齐）。G1 真实流量仍 blocked。
> 详见 [W-18 验收记录](acceptance/w18-mtls.md)。
>
> **W-19 事件 SSE 实时流（2026-12-19）**：`GET /v1/events?stream=1`（或
> `Accept: text/event-stream`）按时间正序回放持久化事件后推送事件总线实时
> 事件并发送心跳；`cakectl events --follow` 通过本地 socket/TCP/mTLS 消费
> 并逐行输出事件 JSON。已覆盖回放顺序、实时事件、心跳、强制 JSON、无 store/
> 无 Flusher 拒绝、CLI SSE 解析/错误映射/本地 socket。详见
> [W-19 验收记录](acceptance/w19-sse.md)。
>
> **W-20 传输凭证在线热轮换（2026-12-19）**：`server.ReloadableTransport`
> 支持 TCP/mTLS 的 `auth_token`、服务端证书/私钥、客户端 CA 与 ACL 原子
> 热更新；daemon `SIGHUP` 重新加载配置并接入 `Reload`，校验/加载失败保持
> 旧凭证且不改 `d.cfg`。已覆盖明文 token 轮换、mTLS 证书/CA/ACL/可选 Bearer
> 组合轮换、仅服务端证书/仅 ACL 轮换、失败回滚、监听地址/模式切换拒绝与
> daemon 真实 TCP token 热重载。W-20 时未实现 CRL/OCSP、按路径 RBAC（CRL
> 已由 W-23 补齐）；已建立 TLS 连接不强制断开；Windows/Android 未接入运行期
> 重载信号入口。详见 [W-20 验收记录](acceptance/w20-reload.md)。
>
> **W-21 在线数据库迁移（2026-12-19）**：`POST /v1/db/migrate` 与
> `cakectl db migrate` 可在线幂等执行嵌入的前向迁移，返回
> `schema_version/expected_schema_version/migrations/applied_migrations`；
> 迁移后执行就绪探针确认 schema 完整且可写。SQLite 通过可选
> `MigrationReporter` 返回精确计数并串行化进程内并发调用，其他 Store 回退
> 到 `Migrate`。已覆盖空库/重复/并发迁移、checksum 篡改、就绪校验失败、
> 只读降级/未接线/迁移失败错误与 CLI 退出码。仅支持前向迁移，不提供 down，
> 不自动备份。详见 [W-21 验收记录](acceptance/w21-migrate.md)。
>
> **W-22 SSE `Last-Event-ID` 断点续传（2026-12-20）**：`Last-Event-ID` 请求头
> 或 `?last_event_id=` 查询参数提供持久化事件游标，只回放 `id > cursor` 的
> 事件（id 升序、受 limit 限制），非法游标返回 `400
> events.invalid_last_event_id`；SQLite 通过可选 `EventResumer.ListEventsAfter`
> 查询，其他 Store 回退 `ListEvents` 过滤；`cakectl events --follow
> --last-event-id N` 发送续传头并校验参数。已覆盖游标过滤/顺序/limit、查询
> 参数别名、游标超过最新事件后进入实时流、非法游标/坏查询、回退与查询错误、
> controller handler 接线与 CLI 请求头/参数校验。实时总线事件仍无 id，不
> 可跨重连续传/去重；超过 limit 的断点只回放最早 limit 条。详见
> [W-22 验收记录](acceptance/w22-sse-resume.md)。
>
> **W-23 mTLS CRL 证书吊销（2026-12-20）**：新增可选配置 `tls_crl_file`
> （PEM `X509 CRL`（可多个）或 DER）。启动/重载时解析并校验 CRL 由
> `tls_client_ca_file` 中的 CA 签名、issuer 匹配、当前时间在
> `[thisUpdate, nextUpdate)` 且 `nextUpdate` 存在；按签发 CA 证书指纹索引
> 避免同 Subject 的不同 CA 混淆覆盖范围。`VerifyConnection` 在证书链与 ACL
> 之外拒绝被吊销或未被 CRL 覆盖的客户端叶证书；每个 HTTP 请求（含已建立
> keep-alive 连接）按当前传输状态复查 `VerifiedChains`，失败返回 `403
> auth.client_revoked`，使 SIGHUP 原子轮换 CRL 对现有连接下一请求生效，
> 失败重载保留旧 CRL。已覆盖 PEM/DER CRL、吊销/未吊销/未覆盖 CA、过期/
> 未生效/错误签名/损坏/缺失 CRL、现有连接吊销与解除、失败重载保持状态与
> 配置/daemon 重载保护。OCSP、CRL 自动拉取/刷新、CRL 签发工具及多实例广播
> 未实现。详见 [W-23 验收记录](acceptance/w23-crl.md)。

### 12.1 测试金字塔

| 层 | 范围 | 工具/方法 | 门槛 |
|---|---|---|---|
| 单元 | policy 校验/编译、autorate 数学、store、server | `go test`，表驱动 | 核心包覆盖 ≥85% |
| 属性 | 编译确定性、generation 单调、规则全序、幂等 | `testing/quick`/自写生成器 | 1000 组随机文档不 panic |
| 金样 | 编译结果、apply 请求、autorate trace | `testdata/*.golden` | 逐字节一致 |
| 契约 | 控制面 ↔ tun-cake/fwdstack 协议 | fake server + JSON 金样 | 双向兼容 |
| 集成 | SQLite + fake dataplane + HTTP | 临时目录、`httptest` | 覆盖 apply/rollback/degraded |
| e2e | Linux netns + TUN + 真实 tun-cake/fwdstack | `scripts/e2e-netns.sh` | G1 场景全绿 |
| 平台 | Windows 服务/管道、Android AAR | runner/模拟器 | 冒烟通过 |
| 竞态/长稳 | `-race`、24h soak、autorate 开关 | CI nightly | 无 race/泄漏/漂移 |
| 模糊 | 策略 JSON、协议帧、DNS 名 | `go test -fuzz` | 30s 无 crash |

### 12.2 确定性测试

- 所有控制律测试用 `clock.VirtualClock`，禁止 `time.Sleep`；
- 数据面用 `FakeDataPlane`：可编程 `Capabilities`、`Apply` 失败/超时/
  拒绝、`Snapshot` 序列；
- autorate 用录制/合成的 `[]Sample`，断言每个 tick 的
  `(state, rate, reason)`；
- SQLite 用 `t.TempDir()`；固定 `PRAGMA`；测试结束 `Close`；
- 时间/随机：autorate 不使用随机（dither 只在数据面 quantum），若需要
  固定 seed；
- golden 更新必须显式 `-update`，禁止 CI 自动改。

### 12.3 数据面契约测试

Fake tun-cake admin server：

- 校验 `hello/describe/apply/snapshot` 的 JSON schema、proto、id；
- 模拟 generation 冲突、超时、重复幂等键、未知字段、超大消息；
- 与真实 tun-cake 的公共类型做 round-trip：控制面 DTO → JSON →
  tun-cake 解码 → 再编码，字段不丢；
- 旧数据面（缺 `autorate-ingress` feature）→ 控制面降级；
- 新数据面（多未知字段）→ 旧控制面忽略。

fwdstack 渲染：

- 用 fwdstack 的 `config.LoadBytes` 校验渲染结果（依赖其公开包或
  `-check-config`）；
- 断言只改 cake-control 拥有的字段，其他字段逐字节不变；
- 原子写/备份/权限测试。

### 12.4 Linux e2e（G1）

`scripts/e2e-netns.sh`：

1. 创建 netns + veth + TUN；
2. 启动 tun-cake（真实 Engine）和 fwdstack（或 fake queue）；
3. 启动 cake-control，加载策略；
4. 用 `iperf3`/合成包生成：
   - 限速：配置 100 Mbit/s，实测 ±20%；
   - autorate：人为加 delay/loss，验证速率收敛与 RTT；
   - 分流：app/domain/CIDR 规则命中，`tin` 统计符合预期；
   - 热更新：改速率不丢包，改结构性配置返回 `requires_restart`；
   - 故障：杀数据面，控制面 `degraded`；重启后 reconcile；
5. 输出 JSON 报告到 `out/e2e-<timestamp>.json`。

当前脚本状态（W-15）：第 1、3 步与第 5 步真实执行；第 2 步探测上游二进制/
能力，`fwdstack` 转发未组装或 `tun-cake` 协议不兼容时第 2、4 步对应检查
标记 `blocked`；退出码 `0`=全部 passed，`1`=有 failed，`2`=仅
blocked/skipped。报告字段与限制见 `docs/acceptance/w15-e2e.md`。

### 12.5 CI 矩阵

| Job | Runner | 命令 | 说明 |
|---|---|---|---|
| `linux-amd64` | ubuntu-latest | `gofmt -l`, `go vet`, `go test -race ./...`, `go test -run TestE2E`（可选） | 主门禁 |
| `linux-arm64` | ubuntu-24.04-arm 或 QEMU | `go build ./...`, `go test ./...` | 交叉/原生 |
| `windows-amd64` | windows-latest | `go build ./...`, `go test ./...`, PowerShell 服务冒烟 | 跳过 TUN e2e |
| `android-arm64` | ubuntu-latest | `GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...`；`gomobile bind` | 交叉构建 |
| `android-emulator` | nightly | API 30+ AVD，安装 AAR demo，VpnService 冒烟 | 非阻塞/夜间 |
| `darwin-arm64` | macos-latest（可选） | `go build ./...` | 只构建 |
| `sqlite-platform` | 四平台 | 迁移 + 读写 + 备份测试 | 验证驱动 |
| `fuzz` | nightly | `go test -fuzz=FuzzPolicy -fuzztime=60s` | 非阻塞 |

统一环境：

- Go 1.23.x（tun-cake 要求 1.23.1；cake-control 用 `go 1.23`）；
- 当前 `.github/workflows/ci.yml` 实际 job：`test`（gofmt/vet/覆盖率门槛/
  race/smoke）、`e2e-netns`（`sudo` 运行脚本并归档 JSON 报告；blocked/
  skipped 不失败，failed 失败）、`cross-build`（四目标矩阵）、`windows-test`
  （`go test` + `scripts/windows-smoke.ps1` 构建检查）。arm64 原生测试、
  Android 模拟器夜间与 fuzz 尚未接入；
- 默认 `CGO_ENABLED=0`；只有 `linux-amd64` 的 `go test -race` 需要
  `CGO_ENABLED=1`（race runtime 依赖 cgo），其余构建/测试保持 0；
- Windows/Android 不使用 cgo；若某依赖强制 cgo，视为阻断问题；
- `GOPROXY=https://goproxy.cn,direct`（中国 CI 可选，锁定 `go.sum`）；
- 缓存 `~/go/pkg/mod`；不使用 `go get` 改依赖。

### 12.6 性能/门槛

| 指标 | 目标 |
|---|---|
| 控制面常驻 CPU（10k pps 数据面） | <1% 单核 |
| 控制面内存 | <64 MiB |
| API p99（本地 socket） | <50ms |
| rate-only apply p99 | <100ms |
| 结构性 apply | 返回 `requires_restart` <10ms |
| autorate tick | <1ms |
| apply 不丢包 | rate-only 路径 0 丢包 |
| SQLite 写事务 | <10ms（正常） |
| 启动到 ready | <1s（不含数据面） |
| 24h soak | RSS 增长 <5%，无 fd/goroutine 泄漏 |

### 12.7 失败注入/长稳

- FakeDataPlane：随机断开/超时/拒绝/重复响应；
- 文件系统：只读、磁盘满、rename 失败、DB 锁；
- 时钟：虚拟时钟跳跃/回拨（负 elapsed）；
- 数据面：apply 中途被杀、generation 回退、feature 缺失；
- 长稳：24h 每 5min 切换 autorate 开关/策略 revision，检查 DB 增长、
  goroutine、fd、内存、apply 成功率；
- 恢复：DB 损坏 → last_good 降级启动；备份恢复 → 人工确认。

---

## 13. 决策记录复核（D1–D3）

### 13.1 D1：与 tun-cake 同仓演进接口（不造第二套）—— **维持，补充落地方式**

**原决策**：与 tun-cake 同仓演进接口，不造第二套。

**复核**：

- cake-control 是独立仓库/模块，不能 import tun-cake 的 `internal/*`；
  但可以依赖其**公共 facade** 或 admin 协议。协议类型与公共包应定义在
  **tun-cake 仓库**（如 `github.com/medivhc/tun-cake/tuncake`），
  cake-control 只做客户端；两者都不复制算法或配置模型，符合“不造第二套”。
- 进程内路径用于 Android/嵌入式/测试；进程外路径用于 Linux/Windows；
  两者共用 `DataPlane` DTO 与协议版本，避免分叉。
- 风险：tun-cake 公共 API 漂移。缓解：pin release/tag；契约测试；
  适配器层隔离；tun-cake 侧新增字段保持向后兼容。
- **结论：维持 D1**，并在 W-11 明确要求 tun-cake 导出公共 facade 或
  admin 协议（二者至少一个）。

### 13.2 D2：autorate 参考 CAKE cobalt + estimator —— **维持，细化为“测量/决策分离”**

**原决策**：autorate 参考 CAKE cobalt + estimator。

**复核**：

- 内核 `AUTORATE_INGRESS` 是**数据面内**的峰值带宽估计 + 15/16 headroom，
  不含 RTT 控制；它适合作为容量上界/冷启动，但不能单独解决 bufferbloat。
- CAKE 的 `base_delay/peak_delay/avg_delay` 与 CoDel target/interval 是
  延迟信号；用它们做延迟感知 AIMD，能把“队列时延”纳入决策。
- 因此采用双信号：数据面做 O(1) 测量（窗口/EWMA），控制面做状态机与
  融合。这样算法可单测/可回放，数据面热路径不变重。
- 不直接移植 `cobalt_should_drop()` 的丢包控制律到速率控制；只复用其
  target/interval 语义与 `cake_ewma` 的整数滤波。
- **结论：维持 D2**，新增 D5（测量/决策分离）与 D6（双信号融合）。

### 13.3 D3：总览缺失 —— **提出候选，请协调者确认**

**事实**：`docs/coordinator/00-overview.md` 只列了 D1、D2，没有 D3；issue
要求“复核总览 D1-D3”。本文不擅自替协调者定案，提出候选：

> **D3（候选）：纯 Go 核心 + 三平台同核；SQLite 为唯一真源，控制面
> 与数据面进程解耦（fail-static）。**

理由：

- cake-control 的核心是策略/控制律/存储，天然适合纯 Go；
- Windows/Android 不能依赖 cgo/本地 SQLite，纯 Go 驱动可交叉编译；
- 控制面崩溃不能断网，必须 fail-static；数据面不持久化策略；
- 三平台共享同一 schema、同一编译器和同一测试向量，降低分叉。

备选 D3（若协调者更倾向）：

- **D3-alt：三平台 CI 矩阵（windows/amd64 + android/arm64）是硬门槛，
  平台适配允许分阶段。** 这与候选 D3 不冲突，可作为验收条款。

**请协调者裁决**：采用候选 D3、D3-alt，还是另有定义。本文按候选 D3
继续；它不影响 W-02 的接口签名。

### 13.4 新增设计取舍（D4–D12，供确认）

| ID | 取舍 | 推荐 | 理由 | 影响 |
|---|---|---|---|---|
| D4 | 策略文档格式 | JSON（canonical） | 与 API/Go 类型一致；SQLite 存文本；易 golden | 需 canonical 编码器 |
| D5 | 测量/决策分离 | 数据面测量、控制面决策 | 热路径轻；算法可测/可回放 | tun-cake 需暴露信号 |
| D6 | autorate 信号 | 双信号（峰值+RTT） | 兼顾容量与 bufferbloat | 复杂度上升，需仿真 |
| D7 | 默认 autorate | `off` | 避免默认改用户速率；显式开启 | 首版体验保守 |
| D8 | app 归属 | 平台 API + 缓存；查不到降级 | 不猜、不误伤 | 需要平台权限 |
| D9 | domain 解析 | 静态 CIDR 默认；DNS 代理可选 | DoH/DoT 不可见；避免默认侵入 | 域名规则需显式开启 |
| D10 | 结构性热更 | MVP 返回 `requires_restart` | tun-cake 当前无法无损迁移 | 需协调重启 |
| D11 | fwdstack 集成 | `config-render` 起步，admin 后置 | fwdstack 尚无运行期 API | 先可用后热更 |
| D12 | 许可证 | Apache-2.0 或 MIT | 与上游兼容；上游 LICENSE 待确认 | 待协调者定 |

**需要协调者裁决的最小集合**：D3（缺失）、D7（默认 autorate）、D12
（许可证）。其余为工程选择，不阻塞 W-02。

---

## 14. W-02 骨架落地清单

W-02 必须能在**不实现算法**的情况下 `go build ./...`、`go vet ./...`、
`go test ./...` 通过（未实现部分用 `t.Skip("W-xx: ...")` 或返回
`ErrNotImplemented`），并让每个 W-10..W-15 只需填实现。

```
go.mod                          module github.com/medivhc/cake-control; go 1.23
LICENSE                         Apache-2.0 或 MIT（待 D12）
api/v1/types.go                 Document/Link/Rule/Action/ApplyResult/Error
api/v1/codec.go                 解码/编码、JSON 错误形状（语义校验只在 policy）
internal/clock/clock.go         Clock/Timer/SystemClock
internal/clock/virtual.go       VirtualClock（测试）
internal/policy/model.go        Document/Link/Rule/Class/Defaults
internal/policy/validate.go     全量诊断（§4.3）
internal/policy/compile.go      Compile(doc,caps) -> Compiled（§4.5）
internal/rules/program.go       Program/Match/CompiledRule
internal/rules/trie.go          domain suffix trie / CIDR trie（W-13 填）
internal/rules/owner.go         FlowOwner/Owner/缓存骨架
internal/rules/dns.go           DNSObserver 接口（W-13 填）
internal/store/store.go         Store 接口（§5.3）
internal/store/sqlite.go        SQLite 打开/PRAGMA/迁移骨架
internal/store/migrations/      0001_init.sql（§5.2）
internal/store/repo.go          SaveRevision/Activate/MarkApplied（W-10 填）
internal/autorate/estimator.go  EWMA/峰值/CoDel 参数（W-12 填）
internal/autorate/controller.go 状态机骨架（W-12 填）
dataplane/dataplane.go         公共 DataPlane/Capabilities/Apply/Snapshot（§6.1）
dataplane/registry.go          Registry/Supervisor 接口（W-11 填）
internal/dataplane/tuncake/    inproc + unix client 骨架（W-11 填）
internal/dataplane/fwdstack/   render 骨架（W-11 填）
internal/reconcile/reconcile.go desired/applied/rollback（W-11 填）
internal/server/server.go       HTTP 路由/Unix socket（W-11/W-15 填）
internal/server/auth.go         peercred/pipe ACL（W-14 填）
internal/telemetry/telemetry.go Snapshot 聚合/Prometheus（W-15 填）
internal/platform/platform.go   Capabilities/Paths/Service 接口
internal/platform/linux/        build tag linux
internal/platform/windows/      build tag windows
internal/platform/android/      build tag android
internal/audit/audit.go         审计条目/哈希链（W-10 填）
internal/event/event.go         进程内事件总线
internal/testutil/fake_dp.go    FakeDataPlane
internal/testutil/fixtures.go   策略/样本/DNS fixtures
cmd/cake-control/main.go        flag -> control.New -> Start
cmd/cakectl/main.go             CLI 骨架
mobile/mobile.go                gomobile 导出（W-14 填）
scripts/e2e-netns.sh            Linux e2e（W-15 填）
scripts/android-build.sh        GOOS=android 构建
.github/workflows/ci.yml        四平台矩阵（§12.5）
docs/PLATFORMS.md               三平台差异（W-14）
docs/API.md                     API 参考（W-11）
```

W-02 验收自检：

- [ ] `go build ./...`、`go vet ./...`、`gofmt -l` 干净；
- [ ] `go test ./...` 通过（skip 的用例带 W-xx 标签）；
- [ ] 每个接口有 doc comment，标注对应本文小节；
- [ ] `go.mod` 只有 stdlib + `modernc.org/sqlite` + `golang.org/x/sys`
      （平台适配/Windows service）+ `github.com/Microsoft/go-winio`
      （仅 Windows 命名管道；build tag 隔离；+ 必要间接依赖）；
- [ ] 公共类型无 `internal` 泄漏；`api/v1` 可被外部 import；
- [ ] `VirtualClock` + `FakeDataPlane` 可跑通一个最小 apply；
- [ ] SQLite 0001 迁移在四平台可执行；
- [ ] `GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...` 通过；
      若 `modernc.org/sqlite` 在 Android 构建失败，按 §5.1 备选切
      `ncruces/go-sqlite3` 并记录决策；
- [ ] CI 矩阵至少 `go build` 全绿；
- [ ] `docs/DESIGN.md` 的默认值出现在 `policy.Default()`，并有单测锁定。

---

## 15. 工作项到本文映射

| W | 内容 | 本文 | 关键验收 |
|---|---|---|---|
| W-10 | 策略模型、校验、SQLite schema、迁移、审计 | §4, §5 | 编译确定性；迁移四平台；激活事务 |
| W-11 | DataPlane 契约、tun-cake 热更新、generation、回滚 | §6 | 契约测试；rate-only 不丢包；结构性返回 restart |
| W-12 | CAKE ingress 测量、RTT/CoDel 控制器、双信号 | §7 | 内核等价；收敛/抗 bufferbloat 仿真 |
| W-13 | app/domain/CIDR 规则、FlowOwner、DNS observer | §8 | 规则全序/冲突；平台降级；mark→tin 命中 |
| W-14 | Linux/Windows/Android 适配、路径/权限/服务 | §9 | 三平台构建；Windows 服务冒烟；Android AAR |
| W-15 | e2e、故障注入、性能、CI | §10, §11, §12 | G1 场景全绿；指标门槛 |
| W-16 | readyz 联合健康、覆盖率加固、诚实 G1 边界 | §10, §11.2, §12 | 联合检查失败分支确定性验证；门槛收紧不伪报 G1 |
| W-17 | 保留清理、备份校验、last_good fail-static | §2.4, §5.2, §11.4 | 清理/备份/降级只读确定性验证；不伪造 G1 |
| W-18 | 远程 mTLS、客户端证书 ACL、CLI HTTPS、重载保护 | §10.1, §10.5, §12 | 证书链/ACL/Bearer 组合与拒绝分支确定性验证；不伪造 G1 |
| W-19 | 事件 SSE 实时流、cakectl events --follow | §10.2, §10.4, §12 | 回放顺序/实时事件/心跳/拒绝分支与 CLI SSE 确定性验证；不伪造 G1 |
| W-20 | TCP/mTLS 传输凭证 SIGHUP 原子热轮换 | §10.1, §10.5, §12 | token/TLS 证书/CA/ACL 轮换、失败保持旧凭证、结构性变更拒绝确定性验证；不伪造 G1 |
| W-21 | 在线数据库迁移端点与 `cakectl db migrate` | §5.2, §10.2, §10.4, §12 | 前向迁移幂等/并发串行化/checksum 拒绝/就绪与错误映射确定性验证；不伪造 G1 |
| W-22 | SSE `Last-Event-ID` 断点续传与 `cakectl events --last-event-id` | §10.2, §10.4, §12 | 游标过滤/顺序/limit、非法游标拒绝、回退/错误分支、实时接续与 CLI 确定性验证；不伪造 G1 |
| W-23 | mTLS 客户端证书 CRL 吊销（`tls_crl_file` + 请求级复查 + SIGHUP） | §10.1, §10.5, §12 | PEM/DER CRL、签名/有效期/未覆盖/吊销拒绝、现有连接拒绝与解除、失败重载保持状态确定性验证；不伪造 G1 |

---

## 16. 风险与开放问题

| 风险 | 影响 | 缓解 |
|---|---|---|
| tun-cake 公共 facade 迟迟不导出 | W-11 阻塞 | 先走 Unix admin 协议；W-02 定义 DTO；必要时在 tun-cake 加薄公共包 |
| 结构性热更无法无损 | 用户改 tin/flow 需重启 | 明确 `requires_restart`；W-11 后再评估 shadow engine |
| fwdstack 无运行期 API | 分流规则无法即时生效 | `config-render` + 受控重启；W-15 后补 admin |
| app 归属权限/API 不可用 | per-app 规则失效 | 显式降级 + `owner_miss`；CIDR/domain 兜底 |
| DNS/DoH/DoT 不可见 | domain 规则不准 | 静态 CIDR 默认；DNS 代理可选；文档说明 |
| autorate 振荡/误降速 | 用户体验差 | 死区/驻留/foldback/峰值钳制；默认 off；仿真门槛 |
| SQLite 在 Android/Windows 的驱动差异 | 构建/行为不一致 | 纯 Go 驱动；四平台迁移测试；备选 ncruces |
| WAL 在网络文件系统不可用 | DB 损坏 | 检测并拒绝；文档要求本地盘 |
| 控制面与数据面代际不一致 | 配置漂移 | generation + applied_hash + 对账 + last_good |
| tun-cake/fwdstack 尚无 Windows wintun 后端 | Windows 形态无法真正运行 | W-14 先做 wintun spike；失败则 Windows 仅交付控制面/服务与渲染配置，不宣称完整数据面 |
| 三平台 CI runner 不可得 | 平台回归漏检 | 交叉构建必跑；模拟器/Windows 冒烟夜间；本地脚本 |
| 规则语义过复杂 | 用户误配/性能 | 限制维度/数量；无正则；golden + 诊断 |
| 许可证不兼容 | 合规 | D12 裁决；不复制 GPL-only 代码；保留 SPDX |
| 时钟/整数溢出 | 控制律错误 | 单调时钟；int64 ns；乘法上界检查；虚拟时钟极端值测试 |

**开放问题（需协调者/后续裁决）**：

1. D3 是否采用候选“纯 Go 核心 + 三平台同核 + SQLite 唯一真源”？
2. 默认 `autorate` 是否保持 `off`，还是首发即 `hybrid`（更激进）？
3. fwdstack 的 admin 协议是否在阶段 1 就做，还是接受 `config-render`？
4. Android 是否接受 `gomobile` AAR，还是需要独立进程/其他绑定方式？
5. 是否需要多策略叠加（当前 MVP 单 active policy）？
6. 许可证选 Apache-2.0 还是 MIT？上游 tun-cake/fwdstack 的 LICENSE 是什么？
7. Windows/Android 的 CI runner 预算与夜间频率。

---

## 17. 参考

- Linux `net/sched/sch_cake.c`（master, 2026-12）：
  `CAKE_FLAG_INGRESS`、`CAKE_FLAG_AUTORATE_INGRESS`、`cake_ewma()`、
  `cake_enqueue()` autorate 块、`cake_advance_shaper()`、
  `cobalt_should_drop()`、`cake_drop()`。
- RFC 8289（CoDel）、RFC 8290（FQ-CoDel）、Nichols & Jacobson,
  “Controlling Queue Delay”, ACM Queue 2012。
- `medivhc/tun-cake` `docs/DESIGN.md`：Cobalt/DRR/整形/ingress 语义。
- `medivhc/fwdstack` `docs/DESIGN.md`：队列插件、conntrack/NAT、
  平台边界。
- `medivhc/agent-runtime` `docs/DESIGN.md`：SQLite/迁移/审计的舰队实践。

## W-24 追加：mTLS 按路径/方法 RBAC

- **缺口与范围**：W-18 的 `tls_allowed_clients` 是连接级全局 ACL，通过握手
  的 mTLS 客户端可调用任意 HTTP 路由；W-20/W-23 只覆盖凭证与 CRL 热轮换。
  W-24 在传输层认证之后、业务 handler 之前增加可选的按客户端身份的
  HTTP 方法/路径授权，并纳入既有 `SIGHUP` 原子重载。
- **配置模型**：`config.Config.TLSRBAC []RBACRule`（`tls_rbac`），每条规则
  绑定 `tls_allowed_clients` 中的一个 `client`，声明允许的 `methods` 与
  `paths`；配置校验要求 mTLS 已启用、每个 ACL 身份恰有一条规则、方法/路径
  非空且合法。方法支持 `*` 或 HTTP token；路径支持精确值、`<prefix>/*`
  前缀和 `*`/`/*`，拒绝查询串/片段与中间通配符。
- **规则编译与判定**：`config.CompileTLSRBAC` 归一化并编译规则，
  `TLSRBAC.Allowed(client, method, reqPath)` 在执行 `path.Clean` 后匹配，
  nil/未知客户端默认拒绝。身份选择顺序与 W-18 ACL 相同（CommonName 优先，
  然后 DNS SAN 命中 `tls_allowed_clients`），`server.clientIdentity` 与
  握手 ACL 语义保持一致。
- **中间件顺序**：mTLS handler 链为
  `dynamicBearer -> enforceCRL -> enforceRBAC -> 业务 handler`。Bearer 与
  CRL 仍按 W-20/W-23 规则先检查；RBAC 拒绝返回 `403`
  `https://cake-control.local/errors/rbac-forbidden` / `auth.rbac_forbidden`。
  未配置 `tls_rbac` 时中间件直接放行，保持 W-18 兼容。
- **状态与重载**：`transportState` 保存归一化 ACL 集合与编译后的 RBAC；
  `ListenReloadable` 与 `Reload` 都先完整校验/编译再原子替换状态，任一
  TLS 材料或 RBAC 错误均保留旧状态。`cmd/cake-control` 将 `TLSRBAC` 纳入
  `credentialsChanged` 与 `checkReloadable`，TCP/mTLS 可 SIGHUP 热更新，
  本地模式或传输模式/监听地址变更仍要求重启。已建立 keep-alive 连接的下一
  请求按新状态检查。
- **明确未实现**：OCSP、多租户/行级权限、动态策略库、代理重写路径识别及
  真实 Windows/Android 运行期重载入口；不改变 SSE/策略/数据库契约。
