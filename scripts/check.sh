#!/usr/bin/env bash
# 本地提交前检查：格式、vet、覆盖率门槛、测试、竞态与四平台交叉构建。
# RUN_E2E=1 时额外运行 netns/TUN e2e（blocked/skipped 退出 2 不在此处视为失败）。
set -euo pipefail
cd "$(dirname "$0")/.."

if ! command -v go >/dev/null 2>&1; then
  echo "check: go 未安装或不在 PATH" >&2
  exit 1
fi

unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
  echo "check: 以下文件未格式化：" >&2
  echo "$unformatted" >&2
  exit 1
fi

go vet ./...
bash scripts/coverage-gate.sh
go test -race ./... -count=1

for target in linux/amd64 linux/arm64 windows/amd64 android/arm64; do
  goos=${target%/*}
  goarch=${target#*/}
  echo "check: build ${goos}/${goarch}"
  GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 go build ./...
done

if [ "${RUN_E2E:-0}" = "1" ]; then
  set +e
  bash scripts/e2e-netns.sh
  rc=$?
  set -e
  if [ "$rc" -eq 1 ]; then
    echo "check: e2e-netns failed (exit 1)" >&2
    exit 1
  fi
  echo "check: e2e-netns exit=$rc (0=passed, 2=blocked/skipped; structured report 已写出)" >&2
fi
