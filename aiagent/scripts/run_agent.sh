#!/usr/bin/env bash
# arbopp 全流程监控 & 自迭代巡检 Agent 主入口
#
# 支持参数：
#   IP=<服务器IP>          必选（或使用 aiagent/.env 的 DEFAULT_TARGET_IP）
#   INTERVAL=<秒>          正常无问题时的巡检间隔，单位：秒（默认 300 秒）
#   ALERT_INTERVAL=<秒>    上次发现问题时的快速复检间隔，单位：秒（默认 60 秒；兼容 ERR_INTERVAL）
#   TIME=<时间|now>        分析起点时间：所有日志/订单/盈亏/数据仅分析该时间点之后
#                          - TIME=now（或 time=now）：锁定为本脚本启动的精确时刻（UTC）
#                          - 指定时间：如 TIME="2026-12-06 16:30:00" 或 TIME="2026-12-07T00:30:00+08:00" 或 TIME="-30m"
#                          - 不传默认近 24 小时
#   BRANCH=<分支>          部署分支（默认 v3）
#   ONCE=1                 仅执行 1 轮全流程巡检并发送 Lark 群通知后退出
#   BG=1                   后台常驻启动，日志写入 aiagent/state/agent_<IP>.log
#   NO_LARK=1              本次不发送 Lark 通知（仅本地演练）
#
# 启动示例：
#   ./aiagent/scripts/run_agent.sh IP=54.170.28.253 INTERVAL=300 ALERT_INTERVAL=60 time=now
#   ./aiagent/scripts/run_agent.sh IP=54.170.28.253 INTERVAL=300 ALERT_INTERVAL=60 TIME="2026-12-06 16:30:00" BG=1
#   ./aiagent/scripts/run_agent.sh --ip 54.170.28.253 --interval 300 --alert-interval 60 --time now --once
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
AIAGENT="$ROOT/aiagent"
STATE="$AIAGENT/state"
ENV_FILE="$AIAGENT/.env"

mkdir -p "$STATE"

# 加载 aiagent/.env（绝不回显密钥）
if [[ -f "$ENV_FILE" ]]; then
  set -a
  # shellcheck disable=SC1090
  source "$ENV_FILE"
  set +a
fi

TARGET_IP="${IP:-${DEFAULT_TARGET_IP:-}}"
INTERVAL_SEC="${INTERVAL:-${DEFAULT_INTERVAL_SEC:-300}}"
ALERT_INTERVAL_SEC="${ALERT_INTERVAL:-${ERR_INTERVAL:-${DEFAULT_ALERT_INTERVAL_SEC:-60}}}"
TIME_RAW="${TIME:-${time:-${SINCE:-${DEFAULT_SINCE_TIME:-}}}}"
DEPLOY_BRANCH="${BRANCH:-${DEPLOY_BRANCH:-v3}}"
RUN_ONCE="${ONCE:-0}"
RUN_BG="${BG:-0}"
SKIP_LARK="${NO_LARK:-0}"

# 同时兼容 IP=xxx INTERVAL=xxx ALERT_INTERVAL=xxx time=now 和 --ip/--interval/--alert-interval/--time 写法
while [[ $# -gt 0 ]]; do
  case "$1" in
    IP=*|ip=*)
      TARGET_IP="${1#*=}"
      shift
      ;;
    INTERVAL=*|interval=*)
      INTERVAL_SEC="${1#*=}"
      shift
      ;;
    ALERT_INTERVAL=*|alert_interval=*|ERR_INTERVAL=*|err_interval=*)
      ALERT_INTERVAL_SEC="${1#*=}"
      shift
      ;;
    TIME=*|time=*|SINCE=*|since=*)
      TIME_RAW="${1#*=}"
      shift
      ;;
    BRANCH=*|branch=*)
      DEPLOY_BRANCH="${1#*=}"
      shift
      ;;
    ONCE=*|once=*)
      RUN_ONCE="${1#*=}"
      shift
      ;;
    BG=*|bg=*)
      RUN_BG="${1#*=}"
      shift
      ;;
    NO_LARK=*|no_lark=*)
      SKIP_LARK="${1#*=}"
      shift
      ;;
    --ip)
      TARGET_IP="${2:-}"
      shift 2
      ;;
    --interval)
      INTERVAL_SEC="${2:-300}"
      shift 2
      ;;
    --alert-interval|--err-interval)
      ALERT_INTERVAL_SEC="${2:-60}"
      shift 2
      ;;
    --time|--since)
      TIME_RAW="${2:-}"
      shift 2
      ;;
    --branch)
      DEPLOY_BRANCH="${2:-v3}"
      shift 2
      ;;
    --once)
      RUN_ONCE=1
      shift
      ;;
    --bg)
      RUN_BG=1
      shift
      ;;
    --no-lark)
      SKIP_LARK=1
      shift
      ;;
    -h|--help)
      sed -n '2,18p' "$0"
      exit 0
      ;;
    *)
      echo "未知参数: $1（支持 IP=<ip> INTERVAL=<秒> ONCE=1 BG=1）" >&2
      exit 2
      ;;
  esac
done

if [[ -z "$TARGET_IP" ]]; then
  echo "错误：必须指定监控服务器 IP，例如：" >&2
  echo "  ./aiagent/scripts/run_agent.sh IP=54.170.28.253 INTERVAL=300" >&2
  exit 2
fi

if ! [[ "$INTERVAL_SEC" =~ ^[0-9]+$ ]] || [[ "$INTERVAL_SEC" -lt 10 ]]; then
  echo "错误：INTERVAL 必须是 >=10 的整数（单位：秒），当前值: $INTERVAL_SEC" >&2
  exit 2
fi

if ! [[ "$ALERT_INTERVAL_SEC" =~ ^[0-9]+$ ]] || [[ "$ALERT_INTERVAL_SEC" -lt 10 ]]; then
  echo "错误：ALERT_INTERVAL 必须是 >=10 的整数（单位：秒），当前值: $ALERT_INTERVAL_SEC" >&2
  exit 2
fi

# 解析分析起点时间 TIME：若是 now 则在此刻一次性锁定为 UTC YYYY-MM-DD HH:MM:SS，整个循环会话沿用同一时间起点
SINCE_UTC=""
if [[ -n "$TIME_RAW" ]]; then
  SINCE_UTC="$(python3 - "$TIME_RAW" <<'PY'
import datetime, re, sys

raw = sys.argv[1].strip()
now = datetime.datetime.now(datetime.timezone.utc)

if raw.lower() == "now":
    print(now.strftime("%Y-%m-%d %H:%M:%S"))
    sys.exit(0)

# 相对时间如 -30m / 30m / -2h / -1d
m = re.fullmatch(r"-?(\d+)([smhdSMHD])", raw)
if m:
    val = int(m.group(1))
    unit = m.group(2).lower()
    mult = {"s": 1, "m": 60, "h": 3600, "d": 86400}[unit]
    t = now - datetime.timedelta(seconds=val * mult)
    print(t.strftime("%Y-%m-%d %H:%M:%S"))
    sys.exit(0)

# ISO8601 / RFC3339（含时区偏移如 +08:00 或 Z）
iso = raw.replace("Z", "+00:00").replace(" ", "T")
try:
    dt = datetime.datetime.fromisoformat(iso)
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=datetime.timezone.utc)
    else:
        dt = dt.astimezone(datetime.timezone.utc)
    print(dt.strftime("%Y-%m-%d %H:%M:%S"))
    sys.exit(0)
except Exception:
    pass

sys.stderr.write(f"错误：无法解析 TIME 参数 '{raw}'（支持 now / -30m / '2026-12-06 16:30:00' / '2026-12-07T00:30:00+08:00'）\n")
sys.exit(2)
PY
  )"
fi

SAFE_IP="${TARGET_IP//./_}"
PID_FILE="$STATE/agent_${SAFE_IP}.pid"
LOG_FILE="$STATE/agent_${SAFE_IP}.log"
LAST_ID_FILE="$STATE/last_order_id_${SAFE_IP}"
HOST_JSON="$STATE/host_${SAFE_IP}.json"
REPORT_JSON="$STATE/latest_report_${SAFE_IP}.json"
REPORT_MD="$STATE/latest_report_${SAFE_IP}.md"
INSPECT_BIN="$STATE/inspect.bin"

# 后台常驻模式
if [[ "$RUN_BG" == "1" ]]; then
  if [[ -f "$PID_FILE" ]]; then
    old_pid="$(tr -d '[:space:]' <"$PID_FILE" || true)"
    if [[ -n "$old_pid" ]] && kill -0 "$old_pid" 2>/dev/null; then
      echo "aiagent 已在后台运行: IP=$TARGET_IP PID=$old_pid LOG=$LOG_FILE"
      exit 0
    fi
  fi
  nohup "$0" IP="$TARGET_IP" INTERVAL="$INTERVAL_SEC" ALERT_INTERVAL="$ALERT_INTERVAL_SEC" TIME="$SINCE_UTC" BRANCH="$DEPLOY_BRANCH" ONCE="$RUN_ONCE" NO_LARK="$SKIP_LARK" BG=0 \
    >>"$LOG_FILE" 2>&1 &
  echo $! >"$PID_FILE"
  echo "已启动全流程巡检 Agent: IP=$TARGET_IP INTERVAL=${INTERVAL_SEC}s ALERT_INTERVAL=${ALERT_INTERVAL_SEC}s SINCE_UTC=${SINCE_UTC:-last_24h} PID=$(cat "$PID_FILE")"
  echo "日志文件: $LOG_FILE"
  echo "最新报告: $REPORT_MD"
  echo "停止命令: kill \$(cat $PID_FILE)"
  exit 0
fi

# 预编译 inspect 二进制（每次巡检毫秒级启动，不重复 go run 编译）
inspect_src_newest="$(find "$AIAGENT/scripts/inspect" -name '*.go' -print0 2>/dev/null | xargs -0 stat -f '%m' 2>/dev/null | sort -n | tail -1)"
inspect_bin_mtime="$(stat -f '%m' "$INSPECT_BIN" 2>/dev/null || echo 0)"
if [[ ! -x "$INSPECT_BIN" || -z "$inspect_src_newest" || "$inspect_src_newest" -gt "$inspect_bin_mtime" ]]; then
  echo "[aiagent] 编译巡检引擎 -> $INSPECT_BIN"
  (cd "$ROOT" && go build -o "$INSPECT_BIN" ./aiagent/scripts/inspect)
fi

chmod +x "$AIAGENT/scripts/collect_remote.sh" "$AIAGENT/scripts/mark_processed.sh" "$AIAGENT/scripts/notify_lark.sh" 2>/dev/null || true

if [[ ! -f "$LAST_ID_FILE" || -n "$SINCE_UTC" ]]; then
  echo "0" >"$LAST_ID_FILE"
fi

echo "[aiagent] 启动全流程巡检循环: IP=$TARGET_IP INTERVAL=${INTERVAL_SEC}s ALERT_INTERVAL=${ALERT_INTERVAL_SEC}s SINCE_UTC=${SINCE_UTC:-last_24h} BRANCH=$DEPLOY_BRANCH LARK=$([[ "$SKIP_LARK" == "1" ]] && echo OFF || echo ON)"

ROUND=0
while true; do
  ROUND=$((ROUND + 1))
  TS="$(date -u +"%Y-%m-%dT%H:%M:%SZ")"
  LAST_ID="$(tr -d '[:space:]' <"$LAST_ID_FILE" || echo 0)"
  [[ -z "$LAST_ID" ]] && LAST_ID=0

  echo "[aiagent] [$TS] === 第 ${ROUND} 轮巡检开始 (IP=$TARGET_IP SINCE=${SINCE_UTC:-last_24h}) ==="

  # 1. 只读 SSH 采集远端主机、进程、起点后日志与全内存快照
  "$AIAGENT/scripts/collect_remote.sh" "$TARGET_IP" "$HOST_JSON" "$SINCE_UTC" || true

  # 2. 全库 + 远端综合分析 + 生成报告 + 发送全流程 Lark 群卡片
  LARK_ARGS=()
  if [[ "$SKIP_LARK" != "1" ]]; then
    LARK_ARGS+=(-send-lark)
  fi
  if [[ -n "$SINCE_UTC" ]]; then
    LARK_ARGS+=(-since "$SINCE_UTC")
  fi

  OUT="$(
    "$INSPECT_BIN" \
      -ip "$TARGET_IP" \
      -round "$ROUND" \
      -interval "$INTERVAL_SEC" \
      -alert-interval "$ALERT_INTERVAL_SEC" \
      -host-json "$HOST_JSON" \
      -last-order-id "$LAST_ID" \
      -report-json "$REPORT_JSON" \
      -report-md "$REPORT_MD" \
      "${LARK_ARGS[@]+"${LARK_ARGS[@]}"}" 2>&1 || true
  )"
  echo "$OUT"

  SEV="$(echo "$OUT" | sed -n 's/^OVERALL_SEVERITY=//p' | tail -n1)"
  NEEDS_WAKE="$(echo "$OUT" | sed -n 's/^NEEDS_WAKE=//p' | tail -n1)"
  MAX_ID="$(echo "$OUT" | sed -n 's/^MAX_ORDER_ID=//p' | tail -n1)"
  NEW_OPPS="$(echo "$OUT" | sed -n 's/^NEW_OPPS=//p' | tail -n1)"
  WAKE_REASONS="$(echo "$OUT" | sed -n 's/^WAKE_REASONS=//p' | tail -n1)"

  if [[ -n "$MAX_ID" && "$MAX_ID" =~ ^[0-9]+$ && "$MAX_ID" -gt "$LAST_ID" ]]; then
    echo "$MAX_ID" >"$LAST_ID_FILE"
  fi

  # 3. 发现 P0/P1 问题或新套利成交时，打印标准唤醒哨兵供 Cursor Agent /loop 立即接管修复→推送→部署闭环
  if [[ "$NEEDS_WAKE" == "true" ]]; then
    PAYLOAD="$(python3 -c 'import json,sys; print(json.dumps({
      "prompt": f"Read aiagent/SKILL.md, aiagent/prompts/loop_tick.md and {sys.argv[4]}, diagnose issues on IP={sys.argv[1]}, fix high-confidence bugs, test, commit+push {sys.argv[2]}, deploy to {sys.argv[1]}, and notify Lark.",
      "ip": sys.argv[1],
      "branch": sys.argv[2],
      "round": int(sys.argv[3]),
      "report_md": sys.argv[4],
      "severity": sys.argv[5],
      "new_opps": json.loads(sys.argv[6] or "[]"),
      "wake_reasons": json.loads(sys.argv[7] or "[]"),
    }, ensure_ascii=False))' "$TARGET_IP" "$DEPLOY_BRANCH" "$ROUND" "$REPORT_MD" "${SEV:-P1}" "${NEW_OPPS:-[]}" "${WAKE_REASONS:-[]}")"
    echo "AGENT_LOOP_WAKE_arbopp_ops $PAYLOAD"
  fi

  if [[ "$RUN_ONCE" == "1" ]]; then
    echo "[aiagent] ONCE=1 单轮巡检完成，报告已保存至 $REPORT_MD"
    break
  fi

  if [[ "$NEEDS_WAKE" == "true" || ( -n "$SEV" && "$SEV" != "OK" ) ]]; then
    NEXT_SLEEP="$ALERT_INTERVAL_SEC"
    echo "[aiagent] 第 ${ROUND} 轮发现问题 (severity=${SEV:-P1})，加速 ${NEXT_SLEEP}s 后进入下一轮复检..."
  else
    NEXT_SLEEP="$INTERVAL_SEC"
    echo "[aiagent] 第 ${ROUND} 轮全链路正常 (severity=OK)，${NEXT_SLEEP}s 后进入下一轮巡检..."
  fi
  sleep "$NEXT_SLEEP"
done
