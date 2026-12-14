# HTTP/JSON API（W-02 骨架）

传输、认证、幂等与错误形状以 [DESIGN.md §10](DESIGN.md#10-对外-api) 为准。
W-02 只注册路由并返回 RFC 7807 `application/problem+json`，业务端点返回 501。

## 已完成

| Method | Path | 行为 |
|---|---|---|
| GET | `/v1/healthz` | `200 {"status":"ok"}`，只表示进程存活 |
| GET | `/v1/readyz` | reconciler 未接入或未 applied 时 `503 server.not_ready` |
| GET | `/v1/version` | `apiVersion/version/commit/proto` |
| GET | `/v1/state` | `generation/applied_generation/status/last_error/requires_restart` |

## 待实现（W-11 起）

策略 CRUD/validate/activate/rollback、`/v1/links`、`/v1/autorate`、
`/v1/stats`、`/v1/events`、`/v1/audit`、`/v1/db/backup`、
`/v1/dataplanes/{name}/reconnect|restart`。当前统一返回：

```json
{
  "type": "https://cake-control.local/errors/not-implemented",
  "title": "not implemented",
  "status": 501,
  "code": "server.not_implemented",
  "detail": "W-11: endpoint is not implemented yet",
  "instance": "/v1/policies"
}
```

## 认证

- 本地 Unix socket / named pipe：权限即认证（W-14 补 SO_PEERCRED / ACL）。
- 显式 TCP 开发模式：`RequireBearer` 中间件；未配置 token 时不启用。
- W-02 的 `PeerAllowed` 恒为 true，仅作占位，**不得据此宣称已认证**。

## cakectl 退出码

| 码 | 含义 |
|---|---|
| 0 | 成功 |
| 1 | 校验/应用失败 |
| 2 | 用法错误 |
| 3 | 数据面不可用（可重试） |
| 4 | 需要重启 |
