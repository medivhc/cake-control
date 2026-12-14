#!/usr/bin/env bash
# Linux netns + TUN e2e 入口。W-02 只占位，W-15 实现。
set -euo pipefail
cd "$(dirname "$0")/.."

echo "e2e-netns: W-15 尚未实现（需要 root + ip netns + tun-cake/fwdstack）" >&2
exit 0
