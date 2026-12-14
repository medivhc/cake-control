# cake-control 协调者总览
阶段0：W-01 设计（策略模型/与数据面接口/autorate 算法）→W-02 骨架。
阶段1：W-10 策略模型与存储；W-11 数据面控制 API（tun-cake Engine 热更新接口对接）；W-12 autorate-ingress（RTT 采样→速率估计，CoDel 论文算法）；W-13 分流规则（应用/域名→tin 映射）；W-14 Windows/Android 平台对接（wintun/androidTUN 封装复用）；W-15 e2e。
D1：与 tun-cake 同仓演进接口（不造第二套）；D2：autorate 参考 CAKE cobalt+estimator。

## 当前进度

- W-01 已合入 `main`（`fa56205`）。
- W-02 骨架在 `w02-skeleton`（`7a6c0ab`），待验收合并。
- W-10..W-15 尚未开始；现状、风险与建议顺序见
  [2026-12-13 现状盘点与下一步计划](01-status-2026-12-13.md)。
