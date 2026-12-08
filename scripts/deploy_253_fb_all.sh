#!/usr/bin/env bash
# One-shot 253: sync code, DB (from laptop), executor + bot rebuild. Run from repo root on a machine that can SSH 253.
set -euo pipefail
KEY="${DEPLOY_SSH_KEY:-$HOME/aws/arb-aws-key-jd.pem}"
HOST="${DEPLOY_HOST:-ubuntu@54.170.28.253}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"

if [[ -f "$ROOT/aiagent/.env" ]]; then set -a; source "$ROOT/aiagent/.env"; set +a; fi
go run "$ROOT/tools/apply_db_253.go"
go run "$ROOT/tools/patch_fb_platform_db.go"

for a in 1 2 3 4 5 6 7 8 9 10; do
  ssh -i "$KEY" -o ConnectTimeout=25 -o BatchMode=yes "$HOST" 'echo ok' && break
  sleep 10
done

rsync -avz -e "ssh -i $KEY -o StrictHostKeyChecking=no" \
  --exclude node_modules --exclude profile --exclude forensics \
  "$ROOT/fb_browser_executor/" "$HOST:/www/wwwroot/arbopp/fb_browser_executor/"

rsync -avz -e "ssh -i $KEY -o StrictHostKeyChecking=no" \
  "$ROOT/infrastructure/http/crypto/prediction/fb/" \
  "$HOST:/www/wwwroot/arbopp/infrastructure/http/crypto/prediction/fb/"

rsync -avz -e "ssh -i $KEY -o StrictHostKeyChecking=no" \
  "$ROOT/domain/http/entity/fb.go" \
  "$HOST:/www/wwwroot/arbopp/domain/http/entity/fb.go"

rsync -avz -e "ssh -i $KEY -o StrictHostKeyChecking=no" \
  "$ROOT/application/strategy/scripts/strategy_entry/fb_feed.go" \
  "$ROOT/application/strategy/scripts/strategy_entry/watch.go" \
  "$ROOT/application/strategy/scripts/strategy_entry/fb_prewarm.go" \
  "$HOST:/www/wwwroot/arbopp/application/strategy/scripts/strategy_entry/"

scp -i "$KEY" "$ROOT/scripts/check_fb_4_matches_218.py" "$HOST:/www/wwwroot/arbopp/scripts/"

ssh -i "$KEY" -o ServerAliveInterval=15 "$HOST" bash <<'EOS'
set -e
sudo apt-get install -y xvfb 2>/dev/null || true
grep -q install-on-server /tmp/fb-view-done 2>/dev/null || sudo bash /www/wwwroot/arbopp/deploy/fb-browser-view/install-on-server.sh && touch /tmp/fb-view-done || true

cd /www/wwwroot/arbopp/fb_browser_executor
npm install
pkill -f check_fb_4_matches || true
sudo fuser -k 18080/tcp 2>/dev/null || true
sleep 2
sudo bash -c 'export DISPLAY=:99 FB_CHROME_CHANNEL=chrome FB_HEADLESS=false FB_PORT=18080 FB_NO_SANDBOX=true FB_MAX_MATCH_TABS=8
cd /www/wwwroot/arbopp/fb_browser_executor && nohup npm run start >>/var/log/fb-executor.log 2>&1 &'
for i in $(seq 1 40); do curl -sS --max-time 2 http://127.0.0.1:18080/v1/fb/health | grep -q logged_in && break; sleep 2; done
curl -sS -X POST --max-time 60 http://127.0.0.1:18080/v1/fb/go-home || true

cd /www/wwwroot/arbopp
sudo go build -o prediction-arbitrage . 2>/var/log/arbopp-build.log || tail -20 /var/log/arbopp-build.log
sudo systemctl restart prediction-arbitrage 2>/dev/null || true
sleep 8
export PYTHONUNBUFFERED=1
timeout 600 python3 /www/wwwroot/arbopp/scripts/check_fb_4_matches_218.py | tee /tmp/fb-check-253.log | tail -40
curl -sS http://127.0.0.1:18080/v1/fb/health | python3 -m json.tool
EOS