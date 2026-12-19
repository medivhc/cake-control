# W-13 分流规则验收记录

日期：2026-12-19
分支：`w13-rules`（基于 `origin/main` `fcd086a`）

## 交付

- **规则程序** `internal/rules`（只依赖 `api/v1` 与 `clock`，不反向依赖 `policy`）：
  - `Program` 按 `(priority DESC, specificity DESC, ruleID ASC)` 排序；
    同一规则内不同维度 AND、同维度多值 OR；未命中返回 `Default`，`ok=true`；
  - `MatchRule` 返回命中的编译规则（含 `RuleID`/`FwMark`/`Action`）；
  - `Apps`、`Domains`（后缀 trie）、`CIDRs`（IPv4/IPv6 双栈最长前缀 trie）
    索引仅用于快速路径/诊断，不改变逐条排序匹配语义；
  - specificity 与 `policy` 编译排序共用同一实现（apps→domains→cidrs→
    ports→dscp→protocols→direction→link）；
  - 缺 owner 时跳过 app 维度并计入 `owner_miss`（仅 app 的规则不命中、
    不会误落高优先级），无域名解析证据时跳过 domain 维度并计入
    `dns_miss`；CIDR/port/协议/DSCP/方向/链路维度继续匹配。
- **IDNA 与域名后缀**：
  - `NormalizeDomain` 小写、去单个末尾根点、全角/表意句点折叠、非 ASCII
    标签按 RFC 3492 punycode 编码为 `xn--` ASCII；
  - 标签 1..63 字节、总长 ≤253、禁止空标签/路径符号/空白/控制字符/首尾 `-`；
  - 后缀匹配严格按标签边界（`example.com` 命中 `a.example.com`，不命中
    `notexample.com`）；无外部依赖；
  - `policy.normalizeMatch` 与 `validate.validDomain` 复用同一规范化。
- **双栈 trie**：
  - `suffixTrie` 从 TLD 向主机标签建树，支持后缀命中；
  - `cidrTrie` 分离 IPv4/IPv6 根，IPv4-mapped 地址归一化，返回最长前缀优先。
- **FlowOwner / OwnerCache**：
  - `FlowOwner` 接口与 `Owner{UID,PID,Package,Source}`；
  - `OwnerCache` 默认容量 65536，TCP 10s / UDP 30s TTL（可通过 options 覆盖），
    LRU 淘汰、过期清理、失效、关闭；负结果缓存；下游 error 不缓存并返回；
    底层 owner 缺失/`found=false` 显式降级并统计 `OwnerMiss`；
  - 依赖方向保持 `rules → clock/api/v1`，真实平台 owner 由 W-14 实现。
- **DNS observer / domain→IP 生命周期**：
  - `DomainTable` 实现 `DNSObserver`（`Program` 也实现）；每个唯一 pattern
    一个 set，qname 后缀命中全部匹配 pattern；
  - 应答 TTL 钳制到 `[30s, 1h]`（含边界统计）；同一 qname 新应答替换旧绑定；
    NXDOMAIN/空地址清空该 qname 绑定；一个 IP 可属于多个 set；
  - 每 set 100k、全局 500k 上限并 LRU 淘汰，带 `OnEvict` 回调与统计；
  - 过期条目从内存删除并推进 `Epoch`，`RulesEpoch = program epoch + DNS
    epoch`；`Export`/`Load` 支持冷启动记录（过期记录不加载）。
- **策略校验与编译** `internal/policy`：
  - `rule.shadowed` warning：更高 priority 且 match 为超集的规则完全覆盖；
  - `rule.protocol_port_mismatch` warning：`protocols` 与 `ports[].proto`
    无交集（运行期取交集语义）；
  - `domain.requires_dns_observer` warning：domain-only 无 CIDR 且显式数据面
    能力未声明 `dns-observer`；空 `Capabilities` 保持既有零诊断契约；
  - 去重键使用规范 match+action 的 canonical JSON，相同 key+action 去重、
    不同 action 给 `rule.duplicate_match`，保留更高优先级；
  - 编译注入 `rules.Program`，`FwMark` 继续按 `tin_order` 逆映射；IDNA
    域名编译为小写 punycode。
- **控制面接线** `control.Controller`：
  - `ActivatePolicy` 更新当前 `rules.Program`；数据面未声明
    `flow-rules`/`rules` 时追加显式 warning，不声称规则已在线执行；
  - 新增非 HTTP 的 `ObserveDNS`、`RulesEpoch`、`RuleMissCounts`，供 DNS
    observer/诊断使用；fwdstack 仍保持 `render-only`/`requires_restart`。
- **文档**：更新 `docs/API.md`（W-13 诊断/降级语义）；未新增 HTTP 端点，
  未改变既有数据面 wire JSON，未创建 `LICENSE`。

## DESIGN 内部张力与取舍（已记录）

1. **domain-only 规则与既有校验契约**：DESIGN §8.3 要求静态 CIDR 默认下
   domain 规则无 `cidrs` 时给 `domain.requires_dns_observer` warning；
   既有 `validDoc()`/`TestValidateAcceptsValidDocument` 使用 domain-only
   规则且要求零诊断。实现取：能力未知（空 `Capabilities`）不告警以保持
   既有契约；显式命名数据面未声明 `dns-observer` 能力时给 warning（非
   阻断），运行期无解析证据则跳过并计 `dns_miss`。
2. **OwnerCache TTL 的平台差异**：DESIGN §8.2 一方面写 Android 30s、
   Linux/Windows 10s，另一方面写统一缓存键/TCP 10s、UDP idle 30s。实现以
   协议维度默认 TCP 10s / UDP 30s，并允许平台通过 `OwnerCacheOptions`
   覆盖 TTL/容量；平台特定策略留待 W-14 适配。
3. **fwdstack 无运行期规则表 API**：不新增无效的 `ApplyRequest` 规则字段
   （避免 wire JSON 变化与假成功）；`activate` 明确 warning 说明规则未在线
   执行，fwdstack 继续返回 `requires_restart`。真实数据面查表/热更由后续
   数据面工作实现。
4. **SQLite domain_set 持久化**：本仓库 Store 接口（W-10）尚无 domain
   方法；本轮提供 `DomainTable.Export/Load` 的确定性冷启动记录逻辑与测试，
   不改动既有 Store 接口/迁移，真实 SQLite 历史表写入可在数据面接入时扩展。

## 验证命令

```bash
gofmt -l .                                  # 空
go vet ./...                                # 通过
go test ./... -count=1                      # 全部通过
go test -race ./... -count=1                # 全部通过
GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build ./...  # 通过
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...  # 通过
GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...  # 通过
```

## 新增测试重点

- `internal/rules/idna_test.go`：大小写/末尾点/全角句点、德文/日文 IDNA
  punycode、非法标签拒绝、标签边界后缀匹配；
- `internal/rules/trie_test.go`：后缀 trie 去重与边界，CIDR 双栈最长前缀、
  IPv4-mapped 归一化；
- `internal/rules/owner_test.go`：VirtualClock 下 TCP 10s / UDP 30s 过期、
  容量 LRU 淘汰、负缓存/错误不缓存/失效、nil 底层降级与统计；
- `internal/rules/dns_test.go`：TTL 30s/1h 钳制、NXDOMAIN 清空、同 IP 多 set、
  LRU set/global 上限、过期清理、Export/Load 冷启动、关闭后拒绝写入；
- `internal/rules/program_more_test.go`：排序与同优先级 specificity/id
  tie-break、跨维度 AND/OR、owner 缺失降级与 `owner_miss`、DNS 运行期命中
  与过期 `dns_miss`、IPv6 CIDR/端口/协议/DSCP/方向/链路、`fwmark→tin`；
- `internal/policy/w13_test.go`：shadow warning、IDNA 编译与校验、协议端口
  不兼容、domain observer warning、编译后 Program `FwMark→tin` 命中；
- `control/w13_test.go`：激活后 Program/DNS 观测接线、`RulesEpoch`、
  缺少 `flow-rules` 数据面的显式 warning。

## 明确未验证/不在范围

- 真实平台 FlowOwner（Linux netlink diag+/proc、Windows IP Helper、Android
  `getConnectionOwnerUid`）与真实 DNS 代理/系统事件属 W-14；本轮以接口、
  fake 与 VirtualClock 单元测试验证依赖方向、缓存/TTL/降级逻辑，未宣称
  真实平台归属已验证。
- 真实 fwdstack/tun-cake 流量路径上的 per-flow 规则表执行与热更新不在
  本轮范围；当前控制面编译/匹配逻辑完整可测，下发给未声明能力的适配器
  时显式 warning/降级。
- SQLite `domain_sets`/`domain_entries`/`ip_entries` 历史持久化未接入现有
  Store 接口，仅实现内存表与 Export/Load 冷启动记录。
- 未实现需求中的 per-flow 限速/drop/SNI/DoH/DoT 等 DESIGN §8.6 明确不做项。
- D12 许可证未裁决，未新增 `LICENSE`。
