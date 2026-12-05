#!/usr/bin/env bash
# 轮询 orders 表：发现新的 maker_arb arb_opp_no 时打印 wake 哨兵供 Cursor /loop 捕获。
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
AIAGENT="$ROOT/aiagent"
STATE="$AIAGENT/state"
ENV_FILE="$AIAGENT/.env"

mkdir -p "$STATE"

if [[ -f "$ENV_FILE" ]]; then
  # MYSQL_DSN 必须在 .env 里用单引号包住（含 &）
  # shellcheck disable=SC1090
  set -a
  # shellcheck disable=SC1091
  source "$ENV_FILE"
  set +a
fi

if [[ -z "${MYSQL_DSN:-}" ]]; then
  echo "watch_orders: MYSQL_DSN missing (copy aiagent/config.example.env → aiagent/.env)" >&2
  exit 1
fi

INTERVAL="${WATCH_INTERVAL_SEC:-20}"
STRATEGY="${WATCH_STRATEGY_TYPE:-maker_arb}"
IS_SIM_MODE="${WATCH_IS_SIM:-all}"

LAST_FILE="$STATE/last_order_id"
PROCESSED="$STATE/processed_opps.jsonl"
touch "$PROCESSED"
if [[ ! -f "$LAST_FILE" ]]; then
  echo "0" >"$LAST_FILE"
fi

echo "watch_orders: start interval=${INTERVAL}s strategy=${STRATEGY} is_sim=${IS_SIM_MODE}" >&2

while true; do
  last="$(tr -d '[:space:]' <"$LAST_FILE" || echo 0)"
  [[ -z "$last" ]] && last=0

  # 用 go 小工具查出 last 之后的新 opp（避免本机 mysql CLI 兼容问题）
  out="$(
    cd "$ROOT" && MYSQL_DSN="$MYSQL_DSN" WATCH_STRATEGY_TYPE="$STRATEGY" WATCH_IS_SIM="$IS_SIM_MODE" \
      LAST_ORDER_ID="$last" go run ./aiagent/scripts/snapshot.go -watch 2>/dev/null || true
  )"

  if [[ -n "$out" && "$out" != "NO_NEW" ]]; then
    max_id="$(echo "$out" | sed -n 's/^MAX_ID=//p' | tail -n1)"
    opps_json="$(echo "$out" | sed -n 's/^NEW_OPPS=//p' | tail -n1)"
    if [[ -n "$max_id" && "$max_id" =~ ^[0-9]+$ ]]; then
      echo "$max_id" >"$LAST_FILE"
    fi
    # 过滤已处理 opp：把 NEW_OPPS 交给 Agent，由其再查 processed 文件
    payload=$(printf '%s' "{\"prompt\":\"Read aiagent/SKILL.md and aiagent/prompts/loop_tick.md then audit new maker_arb fills.\",\"new_opps\":$opps_json,\"max_order_id\":${max_id:-0}}")
    echo "AGENT_LOOP_WAKE_maker_arb $payload"
  fi

  sleep "$INTERVAL"
done
