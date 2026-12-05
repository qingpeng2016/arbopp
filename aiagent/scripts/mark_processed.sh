#!/usr/bin/env bash
# 标记已处理的 arb_opp_no，供幂等跳过。
# 用法: mark_processed.sh <arb_opp_no> <verdict> <note>
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
STATE="$ROOT/aiagent/state"
mkdir -p "$STATE"
OUT="$STATE/processed_opps.jsonl"

opp="${1:-}"
verdict="${2:-OK}"
note="${3:-}"

if [[ -z "$opp" ]]; then
  echo "usage: $0 <arb_opp_no> [verdict] [note]" >&2
  exit 1
fi

# 已存在则跳过重复追加
if [[ -f "$OUT" ]] && grep -F "\"arb_opp_no\":\"$opp\"" "$OUT" >/dev/null 2>&1; then
  echo "already processed: $opp"
  exit 0
fi

ts="$(date -u +"%Y-%m-%dT%H:%M:%SZ")"
# 简单 JSON 转义
note_esc="${note//\\/\\\\}"
note_esc="${note_esc//\"/\\\"}"
printf '{"ts":"%s","arb_opp_no":"%s","verdict":"%s","note":"%s"}\n' "$ts" "$opp" "$verdict" "$note_esc" >>"$OUT"
echo "marked: $opp ($verdict)"
