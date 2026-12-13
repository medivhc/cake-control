#!/usr/bin/env bash
# Android 交叉构建门槛；有 gomobile 时额外生成 AAR（W-14 起启用）。
set -euo pipefail
cd "$(dirname "$0")/.."

GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build ./...

if command -v gomobile >/dev/null 2>&1; then
  mkdir -p dist
  gomobile bind -target=android -o dist/cake-control.aar ./mobile
else
  echo "android-build: 未找到 gomobile，跳过 AAR 绑定（W-14 门槛）" >&2
fi
