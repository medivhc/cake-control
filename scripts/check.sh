#!/usr/bin/env bash
# 本地提交前检查：格式、vet、测试与四平台交叉构建。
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
go test ./...

for target in linux/amd64 linux/arm64 windows/amd64 android/arm64; do
  goos=${target%/*}
  goarch=${target#*/}
  echo "check: build ${goos}/${goarch}"
  GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 go build ./...
done
