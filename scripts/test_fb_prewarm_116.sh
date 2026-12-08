#!/usr/bin/env bash
# 在 116（或本机隧道 18080）对两场监控赛预热并检查注单条数
set -euo pipefail
HOST="${FB_TEST_HOST:-127.0.0.1}"
PORT="${FB_TEST_PORT:-18080}"
BASE="http://${HOST}:${PORT}"

prewarm_one() {
  local json=$1
  local mid
  mid=$(echo "$json" | python3 -c "import sys,json; print(json.load(sys.stdin)['match_id'])")
  echo "--- prewarm match_id=${mid} ---"
  curl -sS -m 90 -X POST "${BASE}/v1/fb/prewarm" -H 'Content-Type: application/json' -d "$json"
  echo
}

M1='{"match_id":6147169,"league_id":10904,"match_name":"PSM Makassar vs Persik Kediri","outcome_name":"PSM Makassar","league_name":"印尼联","market_id":0,"selection_type":1,"pin_selection":true}'
M2='{"match_id":6147190,"league_id":10904,"match_name":"Isenmulang Kalteng FC vs Persija Jakarta","outcome_name":"Persija Jakarta","league_name":"印尼联","market_id":0,"selection_type":2,"pin_selection":true}'

curl -sS -m 5 "${BASE}/v1/fb/health" | python3 -m json.tool
prewarm_one "$M1"
prewarm_one "$M2"
curl -sS -m 5 "${BASE}/v1/fb/health" | python3 -m json.tool