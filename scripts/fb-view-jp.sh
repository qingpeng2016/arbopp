#!/usr/bin/env bash
# Mac：SSH 隧道 + 查看东京 FB 机 fb.vip Chrome（Xvfb :99）
# 默认新机 54.95.66.116；旧 218：FB_VIEW_HOST=18.176.194.218 FB_VIEW_SSH_KEY=~/aws/arb-aws-key-jd.pem
set -euo pipefail

HOST="${FB_VIEW_HOST:-54.95.66.116}"
USER="${FB_VIEW_USER:-ubuntu}"
KEY="${FB_VIEW_SSH_KEY:-$HOME/.ssh/id_rsa}"
LOCAL_NOVNC_PORT="${FB_VIEW_NOVNC_PORT:-16080}"
LOCAL_VNC_PORT="${FB_VIEW_VNC_PORT:-15900}"
LOCAL_EXECUTOR_PORT="${FB_VIEW_EXECUTOR_PORT:-18080}"

if [[ ! -f "$KEY" ]]; then
  echo "找不到 SSH 密钥: $KEY" >&2
  echo "新机默认 ~/.ssh/id_rsa；旧 218 请: FB_VIEW_HOST=18.176.194.218 FB_VIEW_SSH_KEY=\$HOME/aws/arb-aws-key-jd.pem $0" >&2
  exit 1
fi

kill_port() {
  local port=$1
  local pids
  pids=$(lsof -t -iTCP:"${port}" -sTCP:LISTEN 2>/dev/null || true)
  if [[ -n "${pids}" ]]; then
    kill ${pids} 2>/dev/null || true
    sleep 0.3
  fi
}

# 多个半死不活的 ssh -L 会直接导致 noVNC「无法连接到服务器」
kill_port "${LOCAL_NOVNC_PORT}"
kill_port "${LOCAL_VNC_PORT}"
kill_port "${LOCAL_EXECUTOR_PORT}"
pkill -f "127.0.0.1:${LOCAL_NOVNC_PORT}:127.0.0.1:6080" 2>/dev/null || true
pkill -f "127.0.0.1:${LOCAL_VNC_PORT}:127.0.0.1:5900" 2>/dev/null || true

SSH_OPTS=(-i "$KEY" -o ConnectTimeout=15 -o ExitOnForwardFailure=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=3 -o TCPKeepAlive=yes)

echo "建立 SSH 隧道 → ${USER}@${HOST} （noVNC 本地端口 ${LOCAL_NOVNC_PORT}）..."
ssh -N -f "${SSH_OPTS[@]}" \
  -L "127.0.0.1:${LOCAL_VNC_PORT}:127.0.0.1:5900" \
  -L "127.0.0.1:${LOCAL_NOVNC_PORT}:127.0.0.1:6080" \
  -L "127.0.0.1:${LOCAL_EXECUTOR_PORT}:127.0.0.1:18080" \
  "${USER}@${HOST}"

for _ in $(seq 1 40); do
  nc -z 127.0.0.1 "${LOCAL_VNC_PORT}" 2>/dev/null && nc -z 127.0.0.1 "${LOCAL_NOVNC_PORT}" 2>/dev/null && break
  sleep 0.15
done

if ! nc -z 127.0.0.1 "${LOCAL_VNC_PORT}" 2>/dev/null; then
  echo "VNC 隧道未就绪。" >&2
  exit 1
fi

# 远端 5900 必须真有 x11vnc（否则屏幕共享 / noVNC 都会失败）
if ! ssh "${SSH_OPTS[@]}" "${USER}@${HOST}" 'ss -lntp | grep -q "127.0.0.1:5900"'; then
  echo "服务器上 x11vnc 未监听 5900，请: sudo systemctl restart fb-x11vnc" >&2
  exit 1
fi

# x11vnc 仅本机 + SSH 隧道：当前使用 -nopw，noVNC 不要带 password 参数
open "vnc://127.0.0.1:${LOCAL_VNC_PORT}"
sleep 0.5
open "http://127.0.0.1:${LOCAL_NOVNC_PORT}/vnc_lite.html?path=websockify&scale=1"

echo "已打开 noVNC（无需 VNC 密码）与屏幕共享 127.0.0.1:${LOCAL_VNC_PORT}"
echo "请在浏览器使用: http://127.0.0.1:${LOCAL_NOVNC_PORT}/vnc_lite.html?path=websockify&scale=1"