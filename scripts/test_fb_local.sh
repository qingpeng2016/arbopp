#!/usr/bin/env bash
# 本机 FB executor：prewarm 钉注单 → place-bet 快路径（先开 fb_browser_executor: npm run start）
set -euo pipefail
BASE="${FB_TEST_BASE:-http://127.0.0.1:18080}"
MATCH_ID="${FB_TEST_MATCH_ID:-6155186}"
SEL="${FB_TEST_SEL:-3}"

echo "=== health ==="
H=$(curl -sS --max-time 3 "$BASE/v1/fb/health")
echo "$H" | python3 -m json.tool
echo "$H" | grep -q '"logged_in":true' || {
  echo "FAIL: 先在本机启动 executor 并登录 fb.vip（logged_in 必须为 true）" >&2
  exit 1
}

PREWARM=$(cat <<EOF
{
  "match_id": $MATCH_ID,
  "league_id": 10432,
  "match_name": "Amarante FC vs AVS",
  "league_name": "葡甲",
  "market_id": 408082073,
  "selection_type": $SEL,
  "pin_selection": true
}
EOF
)

echo "=== prewarm (导航+点1X2，可能较慢) ==="
curl -sS --max-time 120 -X POST "$BASE/v1/fb/prewarm" \
  -H 'Content-Type: application/json' -d "$PREWARM" | python3 -m json.tool

CID="local-$(date +%s)"
PLACE=$(cat <<EOF
{
  "client_order_id": "$CID",
  "match_id": $MATCH_ID,
  "market_id": 408082073,
  "market_type": 1005,
  "period": 1001,
  "selection_type": $SEL,
  "stake": 10,
  "expected_odds": 3.36,
  "min_odds": 3.2,
  "dry_run": true,
  "deadline_ms": 5000,
  "league_name": "葡甲",
  "match_name": "Amarante FC vs AVS"
}
EOF
)

echo "=== place-bet (快路径，client_order_id=$CID) ==="
curl -sS --max-time 8 -X POST "$BASE/v1/fb/place-bet" \
  -H 'Content-Type: application/json' -d "$PLACE" | python3 -m json.tool