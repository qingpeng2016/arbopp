#!/usr/bin/env bash
# 深度重启：清 Chrome SingletonLock。116 等 systemd 机优先 systemctl，不用 mask+nohup。
set -euo pipefail
APP="${FB_APP_DIR:-/www/wwwroot/arbopp/fb_browser_executor}"
PROFILE="${APP}/profile/default"
export DISPLAY="${DISPLAY:-:99}"

echo ">>> stop executor :18080"
systemctl stop fb-executor.service 2>/dev/null || true
fuser -k 18080/tcp 2>/dev/null || true
pkill -f "tsx src/server.ts" 2>/dev/null || true
pkill -f "${APP}.*tsx src/server.ts" 2>/dev/null || true
sleep 2
echo ">>> stop chrome using profile"
pkill -f "chrome.*user-data-dir=${PROFILE}" 2>/dev/null || true
sleep 2
rm -f "${PROFILE}/SingletonLock" "${PROFILE}/SingletonSocket" "${PROFILE}/SingletonCookie" 2>/dev/null || true

if systemctl list-unit-files fb-executor.service 2>/dev/null | grep -q fb-executor.service; then
  echo ">>> systemctl restart fb-executor.service"
  systemctl unmask fb-executor.service 2>/dev/null || true
  systemctl restart fb-executor.service
  exit 0
fi

cd "$APP"
export FB_CHROME_CHANNEL="${FB_CHROME_CHANNEL:-chrome}"
export FB_HEADLESS="${FB_HEADLESS:-false}"
export FB_PORT="${FB_PORT:-18080}"
export FB_NO_SANDBOX="${FB_NO_SANDBOX:-true}"
export FB_MAX_MATCH_TABS="${FB_MAX_MATCH_TABS:-1}"
nohup npm run start >>/var/log/fb-executor.log 2>&1 &
echo ">>> started npm (no systemd unit)"