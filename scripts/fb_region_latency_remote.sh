#!/bin/bash
# Run ON each probe host. Prints one line CSV: region_label,host,ipinfo_city,page_p50,page_p95,api_connect_p50,token_p50,detail_p50_or_na
set -euo pipefail

LABEL="${1:-host}"
PAGE_URL="${FB_PAGE_URL:-https://www.fb.vip/pc/index.html}"
API_BASE="${FB_API_BASE:-https://api.v4z22d.com}"
PC_PAGE_URL=""
TOKEN_URL="${FB_TOKEN_URL:-}"
DETAIL_PATH="/v1/match/getMatchDetail"
N="${FB_PROBE_N:-12}"

pub_ip() {
  curl -sS --max-time 5 https://api.ipify.org 2>/dev/null || hostname -I 2>/dev/null | awk '{print $1}'
}

ipinfo() {
  local ip="$1"
  curl -sS --max-time 8 "https://ipinfo.io/${ip}/json" 2>/dev/null | python3 -c "
import sys,json
try:
 d=json.load(sys.stdin)
 c=d.get('city') or '?'; co=d.get('country') or '?'; o=(d.get('org') or '?')[:36].replace('|','/')
 print(f\"{c}/{co}/{o}\")
except: print('?/?/?')
" 2>/dev/null || echo "?/?/?"
}

# curl total time seconds for one URL (GET)
time_curl_get() {
  curl -sS -o /dev/null -w "%{time_total}" --max-time 25 -H "Accept: text/html" "$1" 2>/dev/null || echo "25"
}

percentile() {
  python3 - "$@" <<'PY'
import sys
xs=sorted(float(x) for x in sys.argv[1:] if x and x!='25' and float(x)<24.9)
if not xs:
 print("na,na"); sys.exit()
import math
def pct(p):
 i=max(0,min(len(xs)-1,math.ceil(p/100*len(xs))-1))
 return xs[i]
print(f"{pct(50):.3f} {pct(95):.3f}")
PY
}

page_samples=()
for i in $(seq 1 "$N"); do
  page_samples+=("$(time_curl_get "$PAGE_URL")")
done
read -r page_p50 page_p95 <<<"$(percentile "${page_samples[@]}")"

api_p50="na"
api_p95="na"
token_p50="na"
token_p95="na"
detail_p50="na"
detail_p95="na"
api_srv="$API_BASE"
if [ -n "$TOKEN_URL" ]; then
  ts=()
  for i in $(seq 1 "$N"); do
    ts+=("$(curl -sS -o /dev/null -w "%{time_total}" --max-time 20 "$TOKEN_URL" 2>/dev/null || echo 20)")
  done
  read -r token_p50 token_p95 <<<"$(percentile "${ts[@]}")"

  tok_json=$(curl -sS --max-time 20 "$TOKEN_URL" 2>/dev/null || true)
  read -r token api_srv PC_PAGE_URL <<<"$(echo "$tok_json" | python3 -c "
import sys,json,urllib.parse,re
raw=sys.stdin.read()
try:
 d=json.loads(raw)
except: print('  '); sys.exit()
if 'data' in d and isinstance(d['data'], dict):
 d=d['data']
t=d.get('token') or ''
if not t:
 u=d.get('fbLaunchUrl') or ''
 m=re.search(r'[?&]token=([^&]+)',u)
 if m: t=m.group(1)
srv=((d.get('serverInfo') or {}).get('apiServerAddress')) or ''
pc=((d.get('serverInfo') or {}).get('pcAddress')) or ''
if pc and not pc.endswith('index.html'):
 pc=pc.rstrip('/')+'/index.html#/'
print(t, srv, pc)
" 2>/dev/null || echo "  ")"
  [ -z "$api_srv" ] && api_srv="$API_BASE"
  api_srv=${api_srv%/}

  if [ -n "$token" ]; then
    mid=$(curl -sS --max-time 20 -X POST "${api_srv}/v1/match/getList" \
      -H "Authorization: $token" -H "Content-Type: application/json" \
      -d '{"languageType":"ENG","oddsType":1,"sportId":1,"type":3,"current":1,"size":5}' 2>/dev/null | \
      python3 -c "import sys,json; d=json.load(sys.stdin); data=d.get('data') or {}; recs=data.get('records') or []; print(recs[0].get('id','') if recs else '')" 2>/dev/null || true)
    if [ -n "$mid" ]; then
      ds=()
      for i in $(seq 1 "$N"); do
        ds+=("$(curl -sS -o /dev/null -w "%{time_total}" --max-time 20 -X POST "${api_srv}${DETAIL_PATH}" \
          -H "Authorization: $token" -H "Content-Type: application/json" \
          -d "{\"matchId\":$mid,\"languageType\":\"ENG\",\"oddsType\":1}" 2>/dev/null || echo 20)")
      done
      read -r detail_p50 detail_p95 <<<"$(percentile "${ds[@]}")"
      api_p50="$detail_p50"
      api_p95="$detail_p95"
    fi
  fi
fi

ip=$(pub_ip)
geo=$(ipinfo "$ip")
pc_p50="na"
pc_p95="na"
if [ -n "$PC_PAGE_URL" ]; then
  pcs=()
  for i in $(seq 1 "$N"); do
    pcs+=("$(time_curl_get "$PC_PAGE_URL")")
  done
  read -r pc_p50 pc_p95 <<<"$(percentile "${pcs[@]}")"
fi

geo="${geo//|/_}"
echo "${LABEL}|${ip}|${geo}|${page_p50}|${page_p95}|${pc_p50}|${pc_p95}|${token_p50}|${token_p95}|${detail_p50}|${detail_p95}|${api_srv:-na}"