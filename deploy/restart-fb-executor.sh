#!/usr/bin/env bash
# 重启远端 fb_browser_executor。一条 SSH，不搞 deploy 那套。
#
#   ./restart-fb-executor.sh
#   ./restart-fb-executor.sh 54.95.66.116
#   FB_RESTART_NPM=1 ./restart-fb-executor.sh          # git pull 后补依赖
#   FB_RESTART_KEY=~/aws/xxx.pem ./restart-fb-executor.sh 18.176.194.218
set -euo pipefail

HOST="${1:-54.95.66.116}"
USER="${FB_RESTART_USER:-ubuntu}"
KEY="${FB_RESTART_KEY:-$HOME/.ssh/id_rsa}"
KEY="${KEY/#\~/$HOME}"
WITH_NPM="${FB_RESTART_NPM:-0}"

if [[ ! -f "$KEY" ]]; then
  echo "找不到密钥: $KEY" >&2
  exit 1
fi

echo ">>> restart fb executor @ ${USER}@${HOST}"
ssh -i "$KEY" -o ConnectTimeout=25 -o ServerAliveInterval=15 "${USER}@${HOST}" \
  "set -e
if [[ '${WITH_NPM}' == '1' ]]; then
  cd /www/wwwroot/arbopp/fb_browser_executor && sudo npm install --no-fund --no-audit
fi
sudo systemctl restart fb-executor.service
sleep 10
curl -sS --max-time 5 http://127.0.0.1:18080/v1/fb/health"