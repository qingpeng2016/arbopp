#!/usr/bin/env bash
# 远端重启 fb_browser_executor（npm run start / :18080）
#
# 用法:
#   ./restart-fb-executor.sh [POLY|PRED|SXBET|ALL] [部署IP]
# 例: ./restart-fb-executor.sh ALL 54.95.66.116
#     ./restart-fb-executor.sh ALL
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=deploy-common.sh
source "${SCRIPT_DIR}/deploy-common.sh"

DEPLOY_NODE="${1:-ALL}"
DEPLOY_HOST="${2:-}"
export DEPLOY_NODE
if [[ -n "$DEPLOY_HOST" ]]; then
  export DEPLOY_HOST
fi

deploy_common_init

echo ">>> restart fb_browser_executor on ${SSH_TARGET}"
if run_ssh "test -x ${APP_DIR}/scripts/restart_fb_executor_clean.sh"; then
  run_ssh "sudo bash ${APP_DIR}/scripts/restart_fb_executor_clean.sh"
else
  run_ssh "sudo systemctl restart fb-executor.service && sleep 2 && curl -sS --max-time 5 http://127.0.0.1:18080/v1/fb/health || true"
fi