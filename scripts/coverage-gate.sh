#!/usr/bin/env bash
# 覆盖率门槛（DESIGN §12.1 / ENGINEERING §4）。
#
# W-16 门禁（W-15 基线 72% 上收紧）：
#   - 全局语句覆盖率 >= COVERAGE_MIN_PERCENT（默认 75，非回归下限）
#   - internal/telemetry >= TELEMETRY_MIN_PERCENT（默认 85）
# 设计文档中所有核心包 >=85% 仍是阶段目标；本脚本每次输出逐包覆盖率，
# 未达到的包保持可见，不用虚高阈值伪造通过。
set -euo pipefail
cd "$(dirname "$0")/.."

OVERALL_MIN="${COVERAGE_MIN_PERCENT:-75}"
TELEMETRY_MIN="${TELEMETRY_MIN_PERCENT:-85}"
PROFILE="${COVERAGE_PROFILE:-$(mktemp "${TMPDIR:-/tmp}/cake-cover.XXXXXX.out")}"
if [ -z "${COVERAGE_PROFILE:-}" ]; then
  trap 'rm -f "$PROFILE"' EXIT
fi

go test ./... -count=1 -coverprofile="$PROFILE"

summary=$(awk -v mod="github.com/medivhc/cake-control/" '
NR == 1 && $1 == "mode:" { next }
{
  file = $1
  sub(/:.*/, "", file)
  sub(mod, "", file)
  pkg = file
  sub(/\/[^\/]+$/, "", pkg)
  if (pkg == file) pkg = "(root)"
  stmts = $2 + 0
  count = $3 + 0
  total[pkg] += stmts
  if (count > 0) covered[pkg] += stmts
  allTotal += stmts
  if (count > 0) allCovered += stmts
}
END {
  printf "TOTAL\t%.2f\t%d/%d\n", (allTotal ? allCovered * 100 / allTotal : 0), allCovered, allTotal
  for (p in total) {
    printf "%s\t%.2f\t%d/%d\n", p, covered[p] * 100 / total[p], covered[p], total[p]
  }
}' "$PROFILE")

total_pct=$(printf '%s\n' "$summary" | awk -F'\t' '$1 == "TOTAL" { print $2; exit }')
telemetry_pct=$(printf '%s\n' "$summary" | awk -F'\t' '$1 == "internal/telemetry" { print $2; exit }')
total_pct="${total_pct:-0}"
telemetry_pct="${telemetry_pct:-0}"

echo "coverage-gate: total=${total_pct}% (min ${OVERALL_MIN}%) telemetry=${telemetry_pct}% (min ${TELEMETRY_MIN}%)"
printf '%s\n' "$summary" | awk -F'\t' '$1 == "TOTAL" { printf "  %-38s %6s%%  %s\n", $1, $2, $3 }'
printf '%s\n' "$summary" | awk -F'\t' '$1 != "TOTAL"' | sort -t $'\t' -k2,2n | awk -F'\t' '{ printf "  %-38s %6s%%  %s\n", $1, $2, $3 }'

fail=0
if ! awk -v got="$total_pct" -v min="$OVERALL_MIN" 'BEGIN { exit !(got + 0 >= min + 0) }'; then
  echo "coverage-gate: FAIL total ${total_pct}% < ${OVERALL_MIN}%" >&2
  fail=1
fi
if ! awk -v got="$telemetry_pct" -v min="$TELEMETRY_MIN" 'BEGIN { exit !(got + 0 >= min + 0) }'; then
  echo "coverage-gate: FAIL internal/telemetry ${telemetry_pct}% < ${TELEMETRY_MIN}%" >&2
  fail=1
fi
exit "$fail"
