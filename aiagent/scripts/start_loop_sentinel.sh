#!/usr/bin/env bash
# 后台启动订单哨兵；供 Cursor Agent /loop 使用。
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
AIAGENT="$ROOT/aiagent"
STATE="$AIAGENT/state"
mkdir -p "$STATE"

if [[ ! -f "$AIAGENT/.env" ]]; then
  echo "missing $AIAGENT/.env — copy config.example.env and set MYSQL_DSN" >&2
  exit 1
fi

if [[ -f "$STATE/watch.pid" ]]; then
  old="$(tr -d '[:space:]' <"$STATE/watch.pid" || true)"
  if [[ -n "$old" ]] && kill -0 "$old" 2>/dev/null; then
    echo "sentinel already running pid=$old"
    exit 0
  fi
fi

chmod +x "$AIAGENT/scripts/watch_orders.sh" "$AIAGENT/scripts/mark_processed.sh"
nohup "$AIAGENT/scripts/watch_orders.sh" >>"$STATE/watch.log" 2>&1 &
echo $! >"$STATE/watch.pid"
echo "started sentinel pid=$(cat "$STATE/watch.pid") log=$STATE/watch.log"
echo "wake regex: ^AGENT_LOOP_WAKE_maker_arb"
