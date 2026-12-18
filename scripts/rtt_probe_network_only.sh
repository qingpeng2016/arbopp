#!/usr/bin/env bash
# Pure network-ish latency from host (no HTTP body / minimal app work)
set -euo pipefail
N="${N:-10}"
pct() {
  local q="$1"; shift
  python3 - "$q" "$@" <<'PY'
import sys,math
q=float(sys.argv[1])
xs=sorted(float(x) for x in sys.argv[2:] if x and x!="na")
if not xs: print("—"); raise SystemExit
i=max(0,min(len(xs)-1,math.ceil(q/100*len(xs))-1))
print(f"{xs[i]:.2f}")
PY
}
ping_host() {
  local name="$1" host="$2"
  if ! ping -c "$N" -W 2 "$host" &>/dev/null; then
    echo "${name}_ping_p50=ICMP阻断"
    echo "${name}_ping_p95=ICMP阻断"
    return
  fi
  mapfile -t ms < <(ping -c "$N" -W 2 "$host" 2>/dev/null | awk -F'/' '/rtt|round-trip/ {print $5}')
  if [[ ${#ms[@]} -eq 0 ]]; then
    echo "${name}_ping_p50=—"
    echo "${name}_ping_p95=—"
  else
    echo "${name}_ping_p50=$(pct 50 "${ms[@]}")"
    echo "${name}_ping_p95=$(pct 95 "${ms[@]}")"
  fi
}
curl_phases() {
  local name="$1" url="$2"
  local conn=() app=()
  local i o c a
  for i in $(seq 1 "$N"); do
    o=$(curl -sS -o /dev/null --max-time 10 -w "%{time_connect} %{time_appconnect}" "$url" 2>/dev/null || echo "na na")
    read -r c a <<<"$o"
    [[ "$c" != na && "$c" != "0.000000" ]] && conn+=("$c")
    [[ "$a" != na && "$a" != "0.000000" ]] && app+=("$a")
  done
  # times in seconds -> ms in pct by *1000 inside python
  ms_conn=(); for x in "${conn[@]:-}"; do [[ -n "$x" ]] && ms_conn+=($(python3 -c "print(float('$x')*1000)")); done
  ms_app=(); for x in "${app[@]:-}"; do [[ -n "$x" ]] && ms_app+=($(python3 -c "print(float('$x')*1000)")); done
  echo "${name}_tcp_connect_ms_p50=$(pct 50 "${ms_conn[@]:-0}")"
  echo "${name}_tcp_connect_ms_p95=$(pct 95 "${ms_conn[@]:-0}")"
  echo "${name}_tls_handshake_ms_p50=$(pct 50 "${ms_app[@]:-0}")"
  echo "${name}_tls_handshake_ms_p95=$(pct 95 "${ms_app[@]:-0}")"
}
echo "egress=$(curl -sS --max-time 5 https://api.ipify.org 2>/dev/null || echo '?')"
# resolve for ping targets
GAMMA_HOST=$(getent ahosts gamma-api.polymarket.com 2>/dev/null | awk '{print $1; exit}' || echo gamma-api.polymarket.com)
CLOB_HOST=$(getent ahosts clob.polymarket.com 2>/dev/null | awk '{print $1; exit}' || echo clob.polymarket.com)
WS_HOST=$(getent ahosts ws-subscriptions-clob.polymarket.com 2>/dev/null | awk '{print $1; exit}' || echo ws-subscriptions-clob.polymarket.com)
FB_HOST=$(getent ahosts api.zz7z3.com 2>/dev/null | awk '{print $1; exit}' || echo api.zz7z3.com)
echo "resolve gamma=$GAMMA_HOST clob=$CLOB_HOST ws=$WS_HOST fb=$FB_HOST"
ping_host poly_gamma_ip "$GAMMA_HOST"
ping_host poly_clob_ip "$CLOB_HOST"
ping_host poly_ws_ip "$WS_HOST"
ping_host fb_api_ip "$FB_HOST"
# TLS only: HEAD/GET minimal - use clob /time small body; for gamma use same host TLS cost via clob-like
curl_phases poly_clob_tls "https://clob.polymarket.com/time"
curl_phases poly_gamma_tls "https://gamma-api.polymarket.com/"
# TCP to 443 without TLS (curl connect time to https still does TCP in time_connect)
curl_phases fb_api_tls "https://api.zz7z3.com/"
# raw TCP connect ms to :443 via bash /dev/tcp timing
tcp443() {
  local name="$1" host="$2"
  local arr=() i t0 t1 ms
  for i in $(seq 1 "$N"); do
    t0=$(python3 -c 'import time; print(time.time())')
    if timeout 3 bash -c "echo >/dev/tcp/$host/443" 2>/dev/null; then
      t1=$(python3 -c 'import time; print(time.time())')
      ms=$(python3 -c "print(int((float('$t1')-float('$t0'))*1000))")
      arr+=("$ms")
    fi
  done
  echo "${name}_tcp_syn_ms_p50=$(pct 50 "${arr[@]:-0}")"
  echo "${name}_tcp_syn_ms_p95=$(pct 95 "${arr[@]:-0}")"
}
tcp443 poly_clob "$CLOB_HOST"
tcp443 fb_api "$FB_HOST"
