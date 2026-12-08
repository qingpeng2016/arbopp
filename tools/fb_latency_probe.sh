#!/usr/bin/env bash
# Usage: TOKEN_URL=... APP_BASE=... MATCH_ID=... ./fb_latency_probe.sh
set -euo pipefail
TOKEN_URL="${TOKEN_URL:?}"
APP_BASE="${APP_BASE:?}"
MATCH_ID="${MATCH_ID:-0}"
N="${N:-12}"

session_json="$(curl -sS --connect-timeout 5 --max-time 15 -G "$TOKEN_URL" 2>/dev/null || true)"
token="$(printf '%s' "$session_json" | python3 -c "import sys,json; d=json.load(sys.stdin); print(d.get('token',''))" 2>/dev/null || true)"
api="$(printf '%s' "$session_json" | python3 -c "import sys,json; d=json.load(sys.stdin); print((d.get('serverInfo') or {}).get('apiServerAddress',''))" 2>/dev/null || true)"
if [[ -z "$api" ]]; then api="$APP_BASE"; fi
api="${api%/}"

echo "probe_host=$(hostname -s 2>/dev/null || echo unknown)"
echo "api_base=$api"
echo "token_ok=$([[ -n "$token" ]] && echo 1 || echo 0)"

tok_ms="$(curl -sS -o /dev/null -w '%{time_total}' --connect-timeout 5 --max-time 15 -G "$TOKEN_URL" 2>/dev/null || echo 999)"
printf 'token_sec=%s\n' "$tok_ms"

if [[ -z "$token" ]]; then
  echo "detail_skip=1"
  exit 0
fi

if [[ "$MATCH_ID" == "0" ]]; then
  list_body='{"languageType":"ENG","oddsType":1,"current":1,"size":3,"orderBy":0}'
  list_json="$(curl -sS --connect-timeout 5 --max-time 20 \
    -X POST "${api}/v1/match/getList" \
    -H "Content-Type: application/json" \
    -H "Authorization: ${token}" \
    -d "$list_body" 2>/dev/null || true)"
  MATCH_ID="$(printf '%s' "$list_json" | python3 -c "
import sys,json
try:
 d=json.load(sys.stdin)
 recs=((d.get('data') or {}).get('records') or [])
 print(recs[0]['id'] if recs else 0)
except Exception:
 print(0)
" 2>/dev/null || echo 0)"
fi

if [[ "$MATCH_ID" == "0" ]]; then
  echo "detail_skip=1"
  exit 0
fi

body=$(printf '{"matchId":%s,"languageType":"ENG","oddsType":1}' "$MATCH_ID")
times=""
ok=0
for ((i=1;i<=N;i++)); do
  t="$(curl -sS -o /dev/null -w '%{time_total}' --connect-timeout 5 --max-time 20 \
    -X POST "${api}/v1/match/getMatchDetail" \
    -H "Content-Type: application/json" \
    -H "Authorization: ${token}" \
    -d "$body" 2>/dev/null || echo 999)"
  times="$times $t"
  if awk "BEGIN{exit !($t<20)}"; then ok=$((ok+1)); fi
done

python3 - "$times" "$ok" "$N" <<'PY'
import sys, statistics
parts=[float(x) for x in sys.argv[1].split()]
ok,n=int(sys.argv[2]),int(sys.argv[3])
parts=[x for x in parts if x<900]
if not parts:
    print("detail_ok=0"); sys.exit(0)
parts.sort()
def pct(p):
    i=int(round((len(parts)-1)*p))
    return parts[i]
print(f"detail_n={len(parts)} detail_ok_rate={ok}/{n}")
print(f"detail_min={parts[0]:.3f} detail_p50={pct(0.5):.3f} detail_p95={pct(0.95):.3f} detail_max={parts[-1]:.3f}")
PY