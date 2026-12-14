# W-10 策略模型、编译与存储验收记录

日期：2026-12-14
分支：`w10-policy-store`（基于 `origin/w02-skeleton` `7a6c0ab`）

> W-02 骨架尚未合入 `main`，因此本分支从 `w02-skeleton` 起，而不是
> `origin/main`；合并顺序应为 W-02 → W-10。

## 交付

- `api/v1` canonical JSON 编码（RFC 8785 风格）：
  - 对象键按 JSON 名排序、无多余空白；
  - 尊重 `omitempty`，nil slice 编码为 `null`；
  - 拒绝 NaN/Inf，浮点仅作为通用编码器的兜底；
  - `CanonicalDocument`/`EncodeDocument` 是策略哈希与 golden 的唯一入口。
- `api/v1.DecodeDocument`：1 MiB 上限、重复对象键拒绝、尾随 JSON 拒绝、
  空输入拒绝；避免两种不同 wire 写法归一化成同一策略后哈希漂移。
- `policy.Validate`：一次性收集全部诊断（不提前返回），覆盖
  apiVersion/id/name/priority、link 唯一性与枚举、速率区间与 CoDel 窗口、
  shaper 枚举/overhead/MPU/limit、tin_mode 与数据面能力、match 的
  app/domain/CIDR/port/protocol/DSCP/direction/link、动作互斥与未支持字段、
  规则/域名/CIDR/文档大小上限、重复 match 警告。
- `policy.Compile`：
  - `class → tin → fwmark` 逆映射，支持 `besteffort`/`diffserv3`/`diffserv4`/
    `diffserv8`/`precedence` 与 `<raw:N>`；
  - 优先使用数据面 `Capabilities.TinOrder`；缺失时按 DESIGN 默认序并产生
    `policy.capabilities_unknown` / `policy.tin_order_defaulted` 诊断；
  - 规则按 `(priority DESC, specificity DESC, id ASC)` 排序并去重；
  - 显式 `enabled=false` 的规则不进入 Program；
  - 哈希 = SHA-256(`cake-control-policy/v1` \0 canonical(doc) \0 canonical(caps))，
    纯函数、无时钟/文件/DNS 依赖。
- `store` 写侧：
  - `SaveRevision`：单事务更新 policies / policy_versions / rules 派生索引 /
    audit；`latest_revision` 单调递增，历史 revision 不覆盖；任一规则写入
    失败整体回滚。
  - `Activate`：`BEGIN IMMEDIATE` 内校验 policy/revision 存在且未删除，
    `generation = active_state.generation + 1`，写 desired_hash、`pending`
    和 `policy.activate` 审计；`rev=0` 表示最新 revision。
  - `MarkApplied`/`MarkDegraded`：只允许当前 generation；过期代际返回
    `ErrStaleGeneration`，并写 `policy.applied` / `policy.degraded` 审计。
  - 审计哈希链与写事务绑定；`audit.VerifyChain` 可离线校验导出链。
- 迁移 checksum 校验、WAL/foreign_keys/busy_timeout、`429` 设计保持 W-02 约定。

## 验证命令

```bash
gofmt -l .                    # 空
go vet ./...                  # 通过
go test ./... -count=1        # 全部通过
go test ./internal/policy ./internal/store ./api/v1 -cover
# policy 68.6% / store 61.6% / api/v1 73.5%
```

新增测试重点：

- canonical 编码稳定性、键序、重复键/超大/尾随输入；
- 多错误一次性收集、重复 match 警告、缺 tin_order 错误；
- 编译确定性、fwmark 映射、禁用规则、tincake 字段换算；
- revision 生命周期、激活代际单调、过期 apply 拒绝、审计链校验；
- 规则索引失败时 policies/versions/rules/audit 整体回滚。

## 明确不在 W-10 范围

- reconciler 唤醒与数据面 apply（W-11）；
- 规则程序的无锁运行时索引与匹配（W-13）；
- telemetry 聚合与 autorate 控制器闭环（W-12）；
- Web/CLI 全量接口（W-14/W-15）。

这些路径仍返回 `ErrNotImplemented` 或明确的 W-xx 错误，不返回假成功。
