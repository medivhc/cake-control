#!/usr/bin/env bash
# Linux netns + TUN e2e 入口（DESIGN §12.4）。
#
# 脚本执行真实的环境准备与可运行断言：创建 netns/veth/TUN、启动真实
# tun-cake、探测 tun-cake admin 协议与 fwdstack 转发能力、启动真实
# cake-control daemon 检查 /v1/healthz /v1/state /v1/stats /metrics。
# 上游尚未提供的能力（fwdstack 包转发、tun-cake admin apply 协议）或缺少
# root/ip/TUN 时，报告明确标记 blocked/skipped，不伪造 G1 全绿。
#
# 退出码：0 全部检查 passed；1 有断言 failed；2 仅 blocked/skipped。
set -uo pipefail
cd "$(dirname "$0")/.."
ROOT=$(pwd)

OUT_DIR="${E2E_OUT_DIR:-out}"
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
REPORT="$OUT_DIR/e2e-$STAMP.json"
mkdir -p "$OUT_DIR"

WORK=$(mktemp -d "${TMPDIR:-/tmp}/cake-e2e.XXXXXX")
CHECKS="$WORK/checks.tsv"
: >"$CHECKS"

add_check() {
  local status=$1 name=$2 detail=${3:-}
  detail=$(printf '%s' "$detail" | tr '\n\r\t' '   ' | cut -c1-900)
  printf '%s\t%s\t%s\n' "$status" "$name" "$detail" >>"$CHECKS"
}

NS="cake-e2e-$$"
VETH_HOST="ve2e$$"
VETH_NS="vn2e$$"
TUN_CAKE_PID=""
CTRL_PID=""
TUN_SOCK=""
CTRL_SOCK=""
NETNS_ADDED=0

cleanup() {
  if [ -n "$CTRL_PID" ]; then kill "$CTRL_PID" 2>/dev/null || true; wait "$CTRL_PID" 2>/dev/null || true; fi
  if [ -n "$TUN_CAKE_PID" ]; then kill "$TUN_CAKE_PID" 2>/dev/null || true; wait "$TUN_CAKE_PID" 2>/dev/null || true; fi
  if [ "$NETNS_ADDED" -eq 1 ]; then
    ip link del "$VETH_HOST" 2>/dev/null || true
    ip netns del "$NS" 2>/dev/null || true
  fi
  if [ "${E2E_KEEP:-0}" != "1" ]; then
    rm -rf "$WORK"
  else
    echo "e2e-netns: kept work dir $WORK" >&2
  fi
}
trap cleanup EXIT INT TERM

write_report() {
  local py="${PYTHON_BIN:-python3}"
  local env_json=""
  if command -v "$py" >/dev/null 2>&1; then
    "$py" - "$CHECKS" "$REPORT" "$STAMP" "$ROOT" <<'PY'
import json, os, platform, subprocess, sys
checks_path, report_path, stamp, root = sys.argv[1:5]
checks = []
for raw in open(checks_path, encoding="utf-8", errors="replace"):
    line = raw.rstrip("\n").split("\t", 2)
    if len(line) < 2:
        continue
    checks.append({"name": line[1], "status": line[0], "detail": line[2] if len(line) > 2 else ""})
statuses = {c["status"] for c in checks}
if "failed" in statuses:
    overall, code = "failed", 1
elif "blocked" in statuses:
    overall, code = "blocked", 2
elif "skipped" in statuses or not checks:
    overall, code = "skipped", 2
else:
    overall, code = "passed", 0
try:
    commit = subprocess.check_output(["git", "rev-parse", "--short", "HEAD"], cwd=root, text=True, stderr=subprocess.DEVNULL).strip()
    branch = subprocess.check_output(["git", "rev-parse", "--abbrev-ref", "HEAD"], cwd=root, text=True, stderr=subprocess.DEVNULL).strip()
except Exception:
    commit, branch = "", ""
report = {
    "schema": "cake-control/e2e-report/v1",
    "generated_at": stamp,
    "branch": branch,
    "commit": commit,
    "platform": platform.platform(),
    "uid": os.geteuid(),
    "overall": overall,
    "exit_code": code,
    "checks": checks,
    "boundaries": [
        "G1 数据面场景需要 fwdstack 实际包转发与 tun-cake cake-control admin 协议；任一缺失时对应场景显式 blocked/skipped，不伪报通过。",
        "本脚本不修改系统网络配置；所有 netns/veth/TUN 都在退出时清理。",
    ],
}
with open(report_path, "w", encoding="utf-8") as f:
    json.dump(report, f, ensure_ascii=False, indent=2)
    f.write("\n")
print(f"e2e-netns: overall={overall} exit={code} report={report_path}")
for c in checks:
    print(f"  [{c['status']}] {c['name']}: {c['detail']}")
sys.exit(code)
PY
  else
    echo "e2e-netns: python3 不可用，无法生成 JSON 报告；checks 在 $CHECKS" >&2
    exit 2
  fi
}

finish() {
  write_report
  exit $?
}

# ---- 工具与权限 ----
PYTHON_BIN="${PYTHON_BIN:-python3}"
if ! command -v "$PYTHON_BIN" >/dev/null 2>&1; then
  echo "e2e-netns: python3 is required for structured report" >&2
  exit 2
fi

if ! command -v ip >/dev/null 2>&1; then
  add_check skipped prerequisites "ip command not found"
fi
if [ ! -c /dev/net/tun ]; then
  add_check skipped prerequisites "/dev/net/tun is not a character device"
fi
if [ "$(id -u)" -ne 0 ]; then
  add_check skipped prerequisites "root is required for ip netns/veth/TUN (uid=$(id -u))"
else
  add_check passed prerequisites "root uid=0; ip=$(command -v ip 2>/dev/null || echo missing); /dev/net/tun=$([ -c /dev/net/tun ] && echo present || echo missing)"
fi

# ---- 构建本仓库二进制 ----
mkdir -p "$WORK/bin"
if command -v go >/dev/null 2>&1; then
  if go build -o "$WORK/bin/cake-control" ./cmd/cake-control >"$WORK/build-control.log" 2>&1; then
    add_check passed build_cake_control "built cmd/cake-control"
  else
    add_check failed build_cake_control "$(tail -c 500 "$WORK/build-control.log")"
  fi
else
  add_check failed build_cake_control "go toolchain not found in PATH"
fi

# ---- 上游二进制发现 ----
find_binary() {
  local envval=$1; shift
  if [ -n "${!envval:-}" ] && [ -x "${!envval}" ]; then
    printf '%s' "${!envval}"
    return 0
  fi
  local cand
  for cand in "$@"; do
    if [ -n "$cand" ] && [ -x "$cand" ]; then
      printf '%s' "$cand"
      return 0
    fi
  done
  return 1
}

TUN_CAKE_BIN=$(find_binary TUN_CAKE_BIN \
  "$(command -v tun-cake 2>/dev/null || true)" \
  "../tun-cake/bin/tun-cake" "../tun-cake/tun-cake" || true)
if [ -z "$TUN_CAKE_BIN" ] && [ -d "../tun-cake" ] && command -v go >/dev/null 2>&1; then
  if (cd ../tun-cake && go build -o "$WORK/bin/tun-cake" ./cmd/tun-cake) >"$WORK/build-tuncake.log" 2>&1; then
    TUN_CAKE_BIN="$WORK/bin/tun-cake"
  fi
fi
if [ -n "$TUN_CAKE_BIN" ]; then
  TK_VER=$("$TUN_CAKE_BIN" version 2>/dev/null || "$TUN_CAKE_BIN" -version 2>/dev/null || true)
  add_check passed tuncake_binary "binary=$TUN_CAKE_BIN version=${TK_VER:-unknown}"
else
  add_check skipped tuncake_binary "tun-cake binary not found (set TUN_CAKE_BIN or sibling ../tun-cake/bin/tun-cake)"
fi

FWDSTACK_BIN=$(find_binary FWDSTACK_BIN \
  "$(command -v fwdstack 2>/dev/null || true)" \
  "../fwdstack/bin/fwdstack" "../fwdstack/fwdstack" || true)
if [ -z "$FWDSTACK_BIN" ] && [ -d "../fwdstack" ] && command -v go >/dev/null 2>&1; then
  if (cd ../fwdstack && go build -o "$WORK/bin/fwdstack" ./cmd/fwdstack) >"$WORK/build-fwdstack.log" 2>&1; then
    FWDSTACK_BIN="$WORK/bin/fwdstack"
  fi
fi
FWDSTACK_BLOCKED=""
if [ -n "$FWDSTACK_BIN" ]; then
  FS_VER=$("$FWDSTACK_BIN" -version 2>&1 || true)
  FS_HELP=$("$FWDSTACK_BIN" -h 2>&1 || "$FWDSTACK_BIN" --help 2>&1 || true)
  if printf '%s\n%s\n' "$FS_VER" "$FS_HELP" | grep -qiE 'not assembled|尚未组装|not yet'; then
    FWDSTACK_BLOCKED=1
    add_check blocked fwdstack_forwarding "binary=$FWDSTACK_BIN version=${FS_VER:-unknown}; help states packet forwarding is not assembled in this build"
  else
    add_check skipped fwdstack_forwarding "binary=$FWDSTACK_BIN version=${FS_VER:-unknown}; no forwarding-disabled marker found, but G1 traffic assertions are not executed by this script revision"
  fi
else
  add_check skipped fwdstack_binary "fwdstack binary not found (set FWDSTACK_BIN or sibling ../fwdstack/fwdstack)"
fi

# ---- netns / veth / TUN ----
NETNS_READY=0
if [ "$(id -u)" -eq 0 ] && command -v ip >/dev/null 2>&1 && [ -c /dev/net/tun ]; then
  if ip netns add "$NS" >"$WORK/netns.log" 2>&1; then
    NETNS_ADDED=1
    if ip netns exec "$NS" ip link set lo up >>"$WORK/netns.log" 2>&1 &&
       ip link add "$VETH_HOST" type veth peer name "$VETH_NS" >>"$WORK/netns.log" 2>&1 &&
       ip link set "$VETH_NS" netns "$NS" >>"$WORK/netns.log" 2>&1 &&
       ip addr add 10.250.0.1/24 dev "$VETH_HOST" >>"$WORK/netns.log" 2>&1 &&
       ip link set "$VETH_HOST" up >>"$WORK/netns.log" 2>&1 &&
       ip netns exec "$NS" ip addr add 10.250.0.2/24 dev "$VETH_NS" >>"$WORK/netns.log" 2>&1 &&
       ip netns exec "$NS" ip link set "$VETH_NS" up >>"$WORK/netns.log" 2>&1; then
      if ip netns exec "$NS" ip tuntap add dev e2e-probe0 mode tun >>"$WORK/netns.log" 2>&1 &&
         ip netns exec "$NS" ip link show e2e-probe0 >>"$WORK/netns.log" 2>&1; then
        ip netns exec "$NS" ip link del e2e-probe0 >>"$WORK/netns.log" 2>&1 || true
        add_check passed netns_tun "netns=$NS veth=$VETH_HOST/$VETH_NS; TUN create/show/delete succeeded"
        NETNS_READY=1
      else
        add_check failed netns_tun "TUN creation in netns failed: $(tail -c 500 "$WORK/netns.log")"
      fi
    else
      add_check failed netns_veth "veth setup failed: $(tail -c 500 "$WORK/netns.log")"
    fi
  else
    add_check failed netns "ip netns add failed: $(tail -c 500 "$WORK/netns.log")"
  fi
else
  add_check skipped netns_tun "netns/veth/TUN not attempted (requires root + ip + /dev/net/tun)"
fi

# ---- 真实 tun-cake 运行与协议探测 ----
ADMIN_INCOMPATIBLE=0
if [ -n "$TUN_CAKE_BIN" ] && [ "$NETNS_READY" -eq 1 ]; then
  TUN_SOCK="$WORK/tun-cake.sock"
  mkdir -p "$WORK/trace"
  ip netns exec "$NS" "$TUN_CAKE_BIN" -run -tun cakee2e0 -rate 100000000 \
    -socket "$TUN_SOCK" -trace-dir "$WORK/trace" -metrics-listen "" \
    >"$WORK/tuncake.log" 2>&1 &
  TUN_CAKE_PID=$!
  for _ in $(seq 1 50); do
    [ -S "$TUN_SOCK" ] && break
    kill -0 "$TUN_CAKE_PID" 2>/dev/null || break
    sleep 0.1
  done
  if kill -0 "$TUN_CAKE_PID" 2>/dev/null && [ -S "$TUN_SOCK" ]; then
    add_check passed tuncake_start "real tun-cake running in netns=$NS; socket=$TUN_SOCK"
    STATUS_OUT=$("$TUN_CAKE_BIN" status -socket "$TUN_SOCK" -format json 2>&1 || true)
    if printf '%s' "$STATUS_OUT" | grep -q '"snapshot_at"\|"global"\|"snapshot"'; then
      add_check passed tuncake_runtime "status query returned snapshot: $(printf '%s' "$STATUS_OUT" | cut -c1-240)"
    else
      add_check failed tuncake_runtime "status query did not return snapshot JSON: $(printf '%s' "$STATUS_OUT" | cut -c1-400)"
    fi
    PROBE_RESULT=$(python3 - "$TUN_SOCK" <<'PY'
import json, socket, sys
sock_path = sys.argv[1]
try:
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(2)
    s.connect(sock_path)
    s.sendall(b'{"id":"e2e-hello","proto":1,"op":"hello"}\n')
    raw = s.recv(65536).decode("utf-8", "replace").strip()
    s.close()
    print("response=" + raw)
    try:
        obj = json.loads(raw)
    except Exception:
        print("class=error")
        raise SystemExit(0)
    if isinstance(obj, dict) and (obj.get("capabilities") is not None or obj.get("ok") is True or obj.get("proto") is not None):
        print("class=compatible")
    else:
        print("class=incompatible")
except Exception as exc:
    print(f"class=error error={exc}")
PY
)
    if printf '%s\n' "$PROBE_RESULT" | grep -q '^class=compatible$'; then
      add_check passed tuncake_admin_protocol "hello probe accepted: $(printf '%s' "$PROBE_RESULT" | tr '\n' ' ' | cut -c1-400)"
    elif printf '%s\n' "$PROBE_RESULT" | grep -q '^class=incompatible$'; then
      ADMIN_INCOMPATIBLE=1
      add_check blocked tuncake_admin_protocol "control socket does not implement cake-control admin hello/describe/apply/snapshot: $(printf '%s' "$PROBE_RESULT" | tr '\n' ' ' | cut -c1-500)"
    else
      add_check failed tuncake_admin_protocol "hello probe failed: $(printf '%s' "$PROBE_RESULT" | tr '\n' ' ' | cut -c1-500)"
    fi
  else
    wait "$TUN_CAKE_PID" 2>/dev/null || true
    TUN_CAKE_PID=""
    add_check failed tuncake_start "tun-cake did not create socket in netns: $(tail -c 600 "$WORK/tuncake.log")"
  fi
else
  add_check skipped tuncake_start "skipped: needs tun-cake binary and working netns/TUN"
  add_check skipped tuncake_admin_protocol "skipped: tun-cake daemon not running"
fi

# ---- 真实 cake-control daemon + HTTP API/可观测性冒烟 ----
if [ -x "$WORK/bin/cake-control" ]; then
  CTRL_SOCK="$WORK/control.sock"
  cat >"$WORK/config.yaml" <<EOF
db_path: $WORK/control.db
socket: $CTRL_SOCK
dataplane_socket: ${TUN_SOCK}
tick_ms: 100
apply_timeout_ms: 1000
log_level: info
EOF
  "$WORK/bin/cake-control" -config "$WORK/config.yaml" >"$WORK/control.log" 2>&1 &
  CTRL_PID=$!
  for _ in $(seq 1 50); do
    [ -S "$CTRL_SOCK" ] && break
    kill -0 "$CTRL_PID" 2>/dev/null || break
    sleep 0.1
  done
  if [ -S "$CTRL_SOCK" ] && kill -0 "$CTRL_PID" 2>/dev/null; then
    CTRL_PROBE=$(python3 - "$CTRL_SOCK" <<'PY'
import json, socket, sys
sock_path = sys.argv[1]
def get(path):
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(3)
    s.connect(sock_path)
    s.sendall(f"GET {path} HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n".encode())
    chunks = []
    while True:
        b = s.recv(65536)
        if not b:
            break
        chunks.append(b)
    s.close()
    raw = b"".join(chunks)
    head, _, body = raw.partition(b"\r\n\r\n")
    status = int(head.split(b" ")[1]) if head else 0
    return status, body.decode("utf-8", "replace")
try:
    st_h, _ = get("/v1/healthz")
    st_v, body_v = get("/v1/version")
    st_s, body_s = get("/v1/state")
    st_t, body_t = get("/v1/stats")
    st_m, body_m = get("/metrics")
    ok = (st_h == 200 and st_v == 200 and st_s == 200 and st_t == 200 and st_m == 200
          and "version" in body_v and '"available":false' in body_t
          and "cake_control_up 1" in body_m and "cake_control_build_info" in body_m)
    print("ok=" + ("true" if ok else "false"))
    print(f"statuses healthz={st_h} version={st_v} state={st_s} stats={st_t} metrics={st_m}")
    if not ok:
        print("version=" + body_v[:200])
        print("stats=" + body_t[:200])
except Exception as exc:
    print("ok=false")
    print(f"error={exc}")
PY
)
    if printf '%s\n' "$CTRL_PROBE" | grep -q '^ok=true$'; then
      add_check passed control_plane_smoke "$(printf '%s' "$CTRL_PROBE" | tr '\n' ' ' | cut -c1-400)"
    else
      add_check failed control_plane_smoke "$(printf '%s' "$CTRL_PROBE" | tr '\n' ' ' | cut -c1-500)"
    fi
    kill "$CTRL_PID" 2>/dev/null || true
    wait "$CTRL_PID" 2>/dev/null || true
    CTRL_PID=""
  else
    wait "$CTRL_PID" 2>/dev/null || true
    CTRL_PID=""
    add_check failed control_plane_smoke "cake-control did not serve Unix socket: $(tail -c 600 "$WORK/control.log")"
  fi
else
  add_check skipped control_plane_smoke "skipped: cake-control binary not built"
fi

# ---- G1 场景（数据面全链路） ----
G1_REASON=""
if [ -n "$FWDSTACK_BLOCKED" ]; then
  G1_REASON="fwdstack packet forwarding is not assembled"
fi
if [ "$ADMIN_INCOMPATIBLE" -eq 1 ]; then
  [ -n "$G1_REASON" ] && G1_REASON="$G1_REASON; "
  G1_REASON="${G1_REASON}tun-cake control socket lacks cake-control admin hello/describe/apply/snapshot"
fi
if [ -n "$G1_REASON" ]; then
  for check in g1_rate_limit g1_autorate g1_rules g1_hot_update g1_failure_recovery; do
    add_check blocked "$check" "G1 data-plane scenario blocked: $G1_REASON"
  done
elif [ "$NETNS_READY" -ne 1 ]; then
  for check in g1_rate_limit g1_autorate g1_rules g1_hot_update g1_failure_recovery; do
    add_check skipped "$check" "netns/TUN prerequisites unavailable"
  done
else
  for check in g1_rate_limit g1_autorate g1_rules g1_hot_update g1_failure_recovery; do
    add_check skipped "$check" "upstream probes passed but G1 traffic assertions are not implemented in this script revision"
  done
fi

finish
