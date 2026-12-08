#!/usr/bin/env bash
# 在目标机上本机执行：FB 网页 + Poly HTTP 延迟（curl 总耗时，近似首包/页面加载）
# 用法: bash scripts/probe_fb_poly_on_host.sh [样本次数默认12]
set -euo pipefail
N="${1:-12}"
percentile() {
  python3 - "$@" <<'PY'
import sys, math
xs = sorted(float(x) for x in sys.argv[1:] if x and float(x) < 60)
if not xs:
    print("na na na")
    raise SystemExit
def pct(p):
    i = max(0, min(len(xs) - 1, math.ceil(p / 100 * len(xs)) - 1))
    return xs[i]
print(f"{pct(50):.3f} {pct(95):.3f} {xs[-1]:.3f}")
PY
}
sample() {
  local url="$1"
  shift || true
  curl -sS -o /dev/null -w "%{time_total}" --max-time 30 "$@" "$url" 2>/dev/null || echo "30"
}
probe() {
  local name="$1" url="$2"
  shift 2
  local arr=() i
  for i in $(seq 1 "$N"); do arr+=("$(sample "$url" "$@")"); done
  read -r p50 p95 mx <<<"$(percentile "${arr[@]}")"
  printf "%-26s  p50=%6ss  p95=%6ss  max=%6ss\n" "$name" "$p50" "$p95" "$mx"
}
IP=$(curl -sS --max-time 5 https://api.ipify.org 2>/dev/null || echo "?")
echo "=== probe host egress=$IP samples=$N ==="
echo "--- FB (browser page proxy) ---"
probe "www.fb.vip/pc/index" "https://www.fb.vip/pc/index.html" -H "Accept: text/html"
export FB_TOKEN_URL="${FB_TOKEN_URL:-https://sptvapi.gaip.chk01.net/splive/app/getProdFbToken}"
probe "getProdFbToken" "$FB_TOKEN_URL"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
if [[ -f "$SCRIPT_DIR/fb_region_latency_remote.sh" ]]; then
  echo "--- FB full (token + PC + getMatchDetail) ---"
  FB_PROBE_N="$N" bash "$SCRIPT_DIR/fb_region_latency_remote.sh" "this_host" | tr '|' ' '
fi
echo "--- Polymarket HTTP ---"
probe "gamma-api /markets" "https://gamma-api.polymarket.com/markets?limit=1"
probe "clob /time" "https://clob.polymarket.com/time"
probe "polymarket.com home" "https://polymarket.com/" -H "Accept: text/html"