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

SSH_OPTS=(-4 -i "$KEY" -o ConnectTimeout=15 -o ExitOnForwardFailure=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=3 -o TCPKeepAlive=yes)

MY_IP="$(curl -sS --max-time 5 ifconfig.me 2>/dev/null || true)"
echo "建立 SSH 隧道 → ${USER}@${HOST} （noVNC 本地端口 ${LOCAL_NOVNC_PORT}）..."
if ! ssh "${SSH_OPTS[@]}" "${USER}@${HOST}" "echo ok" </dev/null 2>/dev/null; then
  echo "" >&2
  echo "SSH 在密钥校验之前就断了（kex_exchange_identification / Connection closed）。" >&2
  echo "多为服务器 fail2ban / 宝塔 SSH 加固封了你的公网 IP，不是 fb-view 脚本问题。" >&2
  [[ -n "$MY_IP" ]] && echo "你当前公网 IP 大概是: ${MY_IP}" >&2
  echo "" >&2
  echo "修复步骤:" >&2
  echo "  1) AWS 控制台 → EC2 → 选中 ${HOST} → 连接 → EC2 Instance Connect 进机子" >&2
  echo "  2) 把本仓库 scripts/server-unban-ssh-mac.sh 拷上去执行，或一行:" >&2
  [[ -n "$MY_IP" ]] && echo "     curl -sS ... | sudo bash -s -- ${MY_IP}" >&2
  echo "     或: sudo fail2ban-client set sshd unbanip ${MY_IP:-你的公网IP}" >&2
  echo "  3) Mac 换手机热点再试（换 IP）" >&2
  echo "  4) 安全组 Inbound 放行 TCP 22 来源 ${MY_IP:-你的公网IP}/32" >&2
  exit 1
fi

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