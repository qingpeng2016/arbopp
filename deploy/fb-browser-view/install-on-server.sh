#!/usr/bin/env bash
# 在 FB 执行机（如 18.176.194.218）安装/启用：Xvfb :99 + x11vnc + noVNC（均只监听 127.0.0.1）
# 用法（在服务器上）：sudo bash install-on-server.sh
set -euo pipefail

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y xvfb x11vnc novnc websockify

install -d -m 700 /root/.vnc
PASS_FILE=/root/.vnc/fbview.pass
PLAIN_HINT=/home/ubuntu/.fb-browser-vnc.password
if [[ ! -f "$PASS_FILE" ]]; then
  # tightvnc vncpasswd / macOS 屏幕共享：有效密码最多 8 位
  VNC_PASS="$(openssl rand -base64 12 | tr -dc 'A-Za-z0-9' | head -c 8)"
  printf "%s\n%s\nn\n" "$VNC_PASS" "$VNC_PASS" | vncpasswd "$PASS_FILE" >/dev/null
  echo "$VNC_PASS" >"$PLAIN_HINT"
  chown ubuntu:ubuntu "$PLAIN_HINT"
  chmod 600 "$PLAIN_HINT"
  echo "已生成 VNC 密码，ubuntu 用户可读: $PLAIN_HINT"
elif [[ ! -f "$PLAIN_HINT" ]]; then
  echo "注意: 已有 $PASS_FILE，但未找到明文密码文件 $PLAIN_HINT"
  echo "如需重置: sudo rm $PASS_FILE && 重新运行本脚本"
fi

cat >/etc/systemd/system/fb-xvfb.service <<'EOF'
[Unit]
Description=Virtual framebuffer for fb_browser_executor (display :99)
After=network.target

[Service]
Type=simple
ExecStart=/usr/bin/Xvfb :99 -screen 0 1600x1000x24 -ac +extension GLX +render -noreset
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF

cat >/etc/systemd/system/fb-x11vnc.service <<'EOF'
[Unit]
Description=VNC export for display :99 (localhost only)
After=network.target

[Service]
Type=simple
# VNC 仅 127.0.0.1；Mac「屏幕共享」需要非空密码，见 ubuntu:~/.fb-browser-vnc.password
ExecStart=/usr/bin/x11vnc -display :99 -localhost -forever -shared -rfbport 5900 -rfbauth /root/.vnc/fbview.pass -noxdamage -alwaysshared
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF

cat >/etc/systemd/system/fb-novnc.service <<'EOF'
[Unit]
Description=noVNC websockify to localhost VNC (browser viewer for Mac SSH tunnel)
After=fb-x11vnc.service
Requires=fb-x11vnc.service

[Service]
Type=simple
ExecStart=/usr/bin/websockify --web=/usr/share/novnc/ 127.0.0.1:6080 127.0.0.1:5900
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
# 若已有手工 Xvfb :99（常见于先启 fb_browser_executor），避免 systemd 与旧进程抢 display
if pgrep -f "Xvfb :99" >/dev/null 2>&1; then
  systemctl disable --now fb-xvfb.service 2>/dev/null || true
else
  systemctl enable --now fb-xvfb.service
fi
systemctl enable --now fb-x11vnc.service fb-novnc.service
systemctl --no-pager --full status fb-xvfb.service fb-x11vnc.service fb-novnc.service | head -40

ss -lntp | grep -E '5900|6080' || true
echo "OK: Mac 上运行仓库 scripts/fb-view-jp.sh 即可在浏览器看 :99 上的 Chrome。"