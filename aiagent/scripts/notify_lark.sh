#!/usr/bin/env bash
# 向 aiagent/.env 配置的 Lark 群发送阶段性闭环通知（排查/修复/推送/部署）。
# 用法: ./aiagent/scripts/notify_lark.sh <IP> <阶段标题> <INFO|SUCCESS|WARN|ERROR> <Markdown正文或@文件路径>
set -euo pipefail

IP="${1:-}"
TITLE="${2:-}"
LEVEL="${3:-INFO}"
BODY="${4:-}"

if [[ -z "$IP" || -z "$TITLE" || -z "$BODY" ]]; then
  echo "usage: $0 <IP> <title> <INFO|SUCCESS|WARN|ERROR> <markdown_body|@file>" >&2
  exit 1
fi

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
AIAGENT="$ROOT/aiagent"
STATE="$AIAGENT/state"
INSPECT_BIN="$STATE/inspect.bin"

if [[ -f "$AIAGENT/.env" ]]; then
  set -a
  # shellcheck disable=SC1091
  source "$AIAGENT/.env"
  set +a
fi

if [[ ! -x "$INSPECT_BIN" || "$AIAGENT/scripts/inspect/main.go" -nt "$INSPECT_BIN" ]]; then
  mkdir -p "$STATE"
  (cd "$ROOT" && go build -o "$INSPECT_BIN" ./aiagent/scripts/inspect)
fi

"$INSPECT_BIN" -ip "$IP" -notify-stage "$TITLE" -notify-level "$LEVEL" -notify-body "$BODY"
