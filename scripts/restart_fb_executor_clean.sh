#!/usr/bin/env bash
# 单机干净重启 FB executor（杀残留 Chrome + SingletonLock）。在 218 上 sudo 执行。
set -euo pipefail
APP="${FB_APP_DIR:-/www/wwwroot/arbopp/fb_browser_executor}"
PROFILE="${APP}/profile/default"
export DISPLAY="${DISPLAY:-:99}"

echo ">>> stop executor :18080"
systemctl stop fb-executor.service 2>/dev/null || true
# 避免 systemd Restart=always 和 nohup 抢同一份 Chrome profile
systemctl mask fb-executor.service 2>/dev/null || true
fuser -k 18080/tcp 2>/dev/null || true
pkill -f "tsx src/server.ts" 2>/dev/null || true
pkill -f "${APP}.*tsx src/server.ts" 2>/dev/null || true
pkill -f "fb_browser_executor.*tsx src/server.ts" 2>/dev/null || true
sleep 2
echo ">>> stop chrome using profile"
pkill -f "chrome.*user-data-dir=${PROFILE}" 2>/dev/null || true
sleep 2
rm -f "${PROFILE}/SingletonLock" "${PROFILE}/SingletonSocket" "${PROFILE}/SingletonCookie" 2>/dev/null || true

cd "$APP"
export FB_CHROME_CHANNEL="${FB_CHROME_CHANNEL:-chrome}"
export FB_HEADLESS="${FB_HEADLESS:-false}"
export FB_PORT="${FB_PORT:-18080}"
export FB_NO_SANDBOX="${FB_NO_SANDBOX:-true}"
# 单页下单：不再为每场比赛开 Chrome tab
export FB_MAX_MATCH_TABS="${FB_MAX_MATCH_TABS:-1}"

nohup npm run start >>/var/log/fb-executor.log 2>&1 &
echo ">>> waiting health"
for i in $(seq 1 45); do
  h=$(curl -sS --max-time 3 "http://127.0.0.1:${FB_PORT}/v1/fb/health" 2>/dev/null || true)
  if echo "$h" | grep -qE '"logged_in":\s*true'; then
    echo ">>> logged_in ok"
    echo "$h"
    exit 0
  fi
  if echo "$h" | grep -q '"state"'; then
    echo ">>> executor up (attempt $i), logged_in not yet: $h"
  fi
  sleep 2
done
echo ">>> health timeout"
curl -sS --max-time 5 "http://127.0.0.1:${FB_PORT}/v1/fb/health" || true
exit 1