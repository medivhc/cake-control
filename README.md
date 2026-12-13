# cake-control
**tun-cake/fwdstack 控制面（Go）。** 动态带宽策略、按应用分流规则、RTT 自适应 autorate（含 CAKE ingress 模式补全）。数据面（tun-cake）+转发面（fwdstack）的统一 API。

## 当前状态

- W-01 总体设计已合入 `main`（`fa56205`）。
- W-02 模块骨架在 `w02-skeleton`（`7a6c0ab`），待协调者验收合并。
- W-10..W-15 实现尚未开始。现状、风险与下一步顺序见
  [现状盘点与下一步计划](docs/coordinator/01-status-2026-12-13.md)。

## 文档

- [总体设计](docs/DESIGN.md)
- [协调者总览](docs/coordinator/00-overview.md)
