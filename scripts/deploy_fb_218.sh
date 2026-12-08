#!/usr/bin/env bash
set -euo pipefail
KEY="${FB_DEPLOY_KEY:-$HOME/aws/arb-aws-key-jd.pem}"
HOST="${FB_DEPLOY_HOST:-ubuntu@18.176.194.218}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"

for attempt in 1 2 3 4 5 6 7 8 9 10; do
  if scp -i "$KEY" -o ConnectTimeout=25 -o BatchMode=yes \
    "$ROOT/fb_browser_executor/src/fb_worker.ts" \
    "$ROOT/fb_browser_executor/src/server.ts" \
    "$ROOT/fb_browser_executor/src/types.ts" \
    "$ROOT/scripts/check_fb_4_matches_218.py" \
    "$ROOT/infrastructure/http/crypto/prediction/fb/client.go" \
    "$ROOT/domain/http/entity/fb.go" \
    "$ROOT/application/strategy/scripts/strategy_entry/fb_feed.go" \
    "$ROOT/application/strategy/scripts/strategy_entry/watch.go" \
    "$HOST:/tmp/"; then
    break
  fi
  echo "scp retry $attempt..."
  sleep 8
done

ssh -i "$KEY" -o ConnectTimeout=30 -o ServerAliveInterval=20 "$HOST" bash <<'EOS'
set -e
sudo cp /tmp/fb_worker.ts /tmp/server.ts /tmp/types.ts /www/wwwroot/arbopp/fb_browser_executor/src/
sudo mkdir -p /www/wwwroot/arbopp/scripts
sudo cp /tmp/check_fb_4_matches_218.py /www/wwwroot/arbopp/scripts/
sudo cp /tmp/client.go /www/wwwroot/arbopp/infrastructure/http/crypto/prediction/fb/client.go
sudo cp /tmp/fb.go /www/wwwroot/arbopp/domain/http/entity/fb.go
sudo cp /tmp/fb_feed.go /www/wwwroot/arbopp/application/strategy/scripts/strategy_entry/fb_feed.go
sudo cp /tmp/watch.go /www/wwwroot/arbopp/application/strategy/scripts/strategy_entry/watch.go
sudo chmod +x /www/wwwroot/arbopp/scripts/check_fb_4_matches_218.py
sudo fuser -k 18080/tcp 2>/dev/null || true
sleep 2
cd /www/wwwroot/arbopp/fb_browser_executor
sudo bash -c 'export DISPLAY=:99 FB_CHROME_CHANNEL=chrome FB_HEADLESS=false FB_PORT=18080 FB_NO_SANDBOX=true FB_MAX_MATCH_TABS=8
nohup npm run start >>/var/log/fb-executor.log 2>&1 &'
for i in $(seq 1 40); do
  curl -sS --max-time 3 http://127.0.0.1:18080/v1/fb/health | grep -q logged_in && break
  sleep 2
done
curl -sS -X POST --max-time 90 http://127.0.0.1:18080/v1/fb/go-home
echo
# rebuild strategy if binary exists
if [ -d /www/wwwroot/arbopp ]; then
  if command -v go >/dev/null 2>&1; then
    cd /www/wwwroot/arbopp && sudo go build -o /tmp/prediction-arbitrage . 2>/var/log/arbopp-build.log || true
    if [ -f /tmp/prediction-arbitrage ]; then
      sudo install -m 755 /tmp/prediction-arbitrage /www/wwwroot/arbopp/prediction-arbitrage 2>/dev/null || sudo cp /tmp/prediction-arbitrage /www/wwwroot/arbopp/
      sudo systemctl restart prediction-arbitrage 2>/dev/null || sudo supervisorctl restart prediction-arbitrage 2>/dev/null || true
    fi
  fi
fi
python3 /www/wwwroot/arbopp/scripts/check_fb_4_matches_218.py 2>&1 | tail -40
EOS