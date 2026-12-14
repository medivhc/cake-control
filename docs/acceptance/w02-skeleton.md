# W-02 骨架验收记录

日期：2026-12-13
分支：`w02-skeleton`（基于 `origin/main` `fa56205`）

## 交付

- 按 DESIGN §3.1 建立模块骨架：`api/v1`、`control`、`cmd/*`、
  `internal/{config,clock,policy,rules,store,autorate,dataplane,reconcile,server,telemetry,platform,audit,event,testutil}`、
  `dataplane/`、`mobile/`。
- 所有跨模块接口有 doc comment 并标注 DESIGN 小节；未实现处返回
  `ErrNotImplemented` 或 `errors.New("W-xx: ...")`，不返回假成功。
- 构建/测试脚手架：`scripts/check.sh`、`scripts/android-build.sh`、
  `scripts/e2e-netns.sh`、`scripts/windows-smoke.ps1`、`.github/workflows/ci.yml`。
- 工程规范：`docs/ENGINEERING.md`（参考 tun-cake AGENTS 约定），并在 `AGENTS.md` 链接。
- `docs/PLATFORMS.md`、`docs/API.md`、`README.md` 同步当前真实状态。

## 验证命令

```bash
gofmt -l .          # 空
go vet ./...
go test ./...
GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...
GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...
```

结果：全部通过；`go test ./...` 覆盖 api/control/store 迁移/clock/autorate/
reconcile/server/rules 等最小行为，含“VirtualClock + FakeDataPlane 最小 apply”。

## 已知未决

- D12 许可证未创建，等协调者裁决。
- Windows Service、named pipe ACL、Android AAR/VpnService、真实 tun-cake/fwdstack
  适配不在 W-02 范围。
- 对 DESIGN §3.2 的 `rules ↔ policy` 依赖环做了一处工程修正，见
  `docs/ENGINEERING.md` §3。
