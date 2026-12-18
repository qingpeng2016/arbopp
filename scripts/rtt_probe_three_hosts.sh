#!/usr/bin/env bash
# Run ON target host. stdout: key=value lines for one host RTT probe.
set -euo pipefail
N="${N:-10}"
pct() {
  local q="$1"; shift
  python3 - "$q" "$@" <<'PY'
import sys,math
q=float(sys.argv[1]); xs=sorted(float(x)*1000 for x in sys.argv[2:] if x and x!="na")
xs=[x for x in xs if x < 20000]
if not xs: print("—"); raise SystemExit
i=max(0,min(len(xs)-1,math.ceil(q/100*len(xs))-1))
print(f"{xs[i]:.0f}")
PY
}
one() { curl -sS -o /dev/null -w "%{time_total}" --max-time 22 "$@" 2>/dev/null || echo "na"; }
sample_label() {
  local key="$1"; shift
  local arr=() v i
  for i in $(seq 1 "$N"); do v=$(one "$@"); [[ "$v" != na ]] && arr+=("$v"); done
  echo "${key}_ok=${#arr[@]}"
  echo "${key}_p50=$(pct 50 "${arr[@]}")"
  echo "${key}_p95=$(pct 95 "${arr[@]}")"
}
echo "egress=$(curl -sS --max-time 5 https://api.ipify.org 2>/dev/null || hostname -I | awk '{print $1}')"
sample_label poly_gamma "https://gamma-api.polymarket.com/markets?limit=1"
sample_label poly_clob "https://clob.polymarket.com/time"
ws=()
for _ in 1 2 3 4 5 6; do
  ms=$(python3 - <<'PY'
import ssl,socket,time,base64,os
t0=time.perf_counter()
try:
 ctx=ssl.create_default_context()
 s=socket.create_connection(("ws-subscriptions-clob.polymarket.com",443),15)
 ss=ctx.wrap_socket(s,server_hostname="ws-subscriptions-clob.polymarket.com")
 k=base64.b64encode(os.urandom(16)).decode()
 req=f"GET /ws/market HTTP/1.1\r\nHost: ws-subscriptions-clob.polymarket.com\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: {k}\r\nSec-WebSocket-Version: 13\r\n\r\n"
 ss.send(req.encode()); ss.settimeout(10); d=ss.recv(2048); ss.close()
 print(int((time.perf_counter()-t0)*1000) if b"101" in d.split(b"\r\n",1)[0] else -1)
except: print(-1)
PY
)
  [[ "$ms" -gt 0 ]] && ws+=("$ms")
done
echo "poly_ws_ok=${#ws[@]}"
if [[ ${#ws[@]} -gt 0 ]]; then
  echo "poly_ws_p50=$(python3 - "${ws[@]}" <<'PY'
import sys,math
xs=sorted(int(x) for x in sys.argv[1:])
i=max(0,min(len(xs)-1,math.ceil(50/100*len(xs))-1))
print(xs[i])
PY
)"
  echo "poly_ws_p95=$(python3 - "${ws[@]}" <<'PY'
import sys,math
xs=sorted(int(x) for x in sys.argv[1:])
i=max(0,min(len(xs)-1,math.ceil(95/100*len(xs))-1))
print(xs[i])
PY
)"
else
  echo "poly_ws_p50=—"
  echo "poly_ws_p95=—"
fi
sample_label fb_token "https://sptvapi.gaip.chk01.net/splive/app/getProdFbToken"
TOK_JSON=$(curl -sS --max-time 15 "https://sptvapi.gaip.chk01.net/splive/app/getProdFbToken")
read -r API AUTH MID <<<"$(echo "$TOK_JSON" | python3 -c "
import sys,json,re,urllib.request
d=json.load(sys.stdin); dd=d.get('data') or d
t=dd.get('token',''); u=dd.get('fbLaunchUrl','')
m=re.search(r'token=([^&]+)',u); t=t or (m.group(1) if m else '')
api=((dd.get('serverInfo') or {}).get('apiServerAddress')) or 'https://a.8iz3.com'
api=api.rstrip('/')
req=urllib.request.Request(api+'/v1/match/getList', data=json.dumps({'languageType':'ENG','oddsType':1,'sportId':1,'type':3,'current':1,'size':5}).encode(), headers={'Authorization':t,'Content-Type':'application/json'}, method='POST')
resp=json.load(urllib.request.urlopen(req, timeout=20))
recs=(resp.get('data') or {}).get('records') or []
mid=str(recs[0]['id']) if recs else ''
print(api, t, mid)
")"
echo "fb_api=$API"
echo "fb_match_id=$MID"
if [[ -n "$MID" ]]; then
  DET='{"matchId":'"$MID"',"languageType":"ENG","oddsType":1}'
  arr=()
  for _ in $(seq 1 "$N"); do
    v=$(one -X POST "$API/v1/match/getMatchDetail" -H "Authorization: $AUTH" -H "Content-Type: application/json" -d "$DET")
    [[ "$v" != na ]] && arr+=("$v")
  done
  echo "fb_detail_ok=${#arr[@]}"
  echo "fb_detail_p50=$(pct 50 "${arr[@]}")"
  echo "fb_detail_p95=$(pct 95 "${arr[@]}")"
else
  echo "fb_detail_ok=0"
  echo "fb_detail_p50=—"
  echo "fb_detail_p95=—"
fi