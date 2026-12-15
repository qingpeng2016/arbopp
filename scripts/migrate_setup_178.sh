#!/usr/bin/env bash
# 爱尔兰 52.17.235.178 对齐 54.95.66.116
# 在 178 上: sudo SSH_KEY=/home/ubuntu/.ssh/id_rsa_from_mac bash migrate_setup_178.sh
set -euo pipefail

export DEBIAN_FRONTEND=noninteractive
APP_DIR="/www/wwwroot/arbopp"
SOURCE_HOST="${SOURCE_HOST:-54.95.66.116}"
DB_USER="mm"
DB_PASS="2kHjniEMBGh7rRWz"
DB_NAME="fgmm_strategy_less_one"
GO_VER="${GO_VER:-1.23.4}"
NODE_MAJOR="${NODE_MAJOR:-20}"
BT_PASS="${BT_PASS:-ArbBt178#Ireland}"
SSH_KEY="${SSH_KEY:-/home/ubuntu/.ssh/id_rsa_from_mac}"

echo ">>> [1/9] packages"
apt-get update -qq
apt-get install -y curl wget git unzip redis-server openssh-client \
  xvfb x11vnc novnc websockify rsync \
  fonts-liberation libnss3 libatk-bridge2.0-0 libdrm2 libxkbcommon0 libgbm1 \
  mysql-client mysql-server

echo ">>> [2/9] Node ${NODE_MAJOR}"
if ! command -v node >/dev/null 2>&1; then
  curl -fsSL "https://deb.nodesource.com/setup_${NODE_MAJOR}.x" | bash -
  apt-get install -y nodejs
fi

echo ">>> [3/9] Baota (force when MySQL already installed)"
if [[ ! -f /www/server/panel/class/panelPlugin.py ]]; then
  cd /root
  wget -q -O install_panel.sh https://download.bt.cn/install/install-ubuntu_6.0.sh
  yes yes | bash install_panel.sh ed8484bec | tee /var/log/baota-install.log
fi
if command -v bt >/dev/null 2>&1; then
  printf '%s\n%s\n' "$BT_PASS" "$BT_PASS" | bt 5 2>/dev/null || true
  bt default | tee /var/log/baota-default.txt
fi

echo ">>> [4/9] MySQL"
mysql_root() { mysql "$@" 2>/dev/null || sudo mysql "$@"; }
mysql_root -e "CREATE DATABASE IF NOT EXISTS ${DB_NAME} CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;"
mysql_root -e "CREATE USER IF NOT EXISTS '${DB_USER}'@'localhost' IDENTIFIED BY '${DB_PASS}'; GRANT ALL ON ${DB_NAME}.* TO '${DB_USER}'@'localhost'; FLUSH PRIVILEGES;"
mysql_root -e "ALTER USER '${DB_USER}'@'localhost' IDENTIFIED WITH mysql_native_password BY '${DB_PASS}';" 2>/dev/null || true
systemctl enable --now redis-server mysql

echo ">>> [5/9] Go ${GO_VER} + Chrome"
if [[ ! -x /usr/local/go/bin/go ]]; then
  cd /tmp
  wget -q "https://go.dev/dl/go${GO_VER}.linux-amd64.tar.gz"
  rm -rf /usr/local/go && tar -C /usr/local -xzf "go${GO_VER}.linux-amd64.tar.gz"
fi
ln -sf /usr/local/go/bin/go /usr/local/bin/go
if ! command -v google-chrome >/dev/null 2>&1; then
  wget -q -O /tmp/chrome.deb https://dl.google.com/linux/direct/google-chrome-stable_current_amd64.deb
  apt-get install -y /tmp/chrome.deb || apt-get -f install -y
fi

echo ">>> [6/9] rsync arbopp from ${SOURCE_HOST}"
mkdir -p /www/wwwroot
chown ubuntu:ubuntu /www/wwwroot
sudo -u ubuntu rsync -az --delete \
  -e "ssh -i ${SSH_KEY} -o StrictHostKeyChecking=accept-new" \
  "ubuntu@${SOURCE_HOST}:${APP_DIR}/" "${APP_DIR}/"

echo ">>> [7/9] npm + fb-browser-view"
cd "${APP_DIR}/fb_browser_executor"
sudo -u ubuntu npm install --no-fund --no-audit
if [[ -f "${APP_DIR}/deploy/fb-browser-view/install-on-server.sh" ]]; then
  bash "${APP_DIR}/deploy/fb-browser-view/install-on-server.sh"
fi
scp -i "${SSH_KEY}" -o StrictHostKeyChecking=accept-new \
  "ubuntu@${SOURCE_HOST}:${APP_DIR}/conf/test.conf.yaml" "${APP_DIR}/conf/test.conf.yaml"
chown ubuntu:ubuntu "${APP_DIR}/conf/test.conf.yaml"

echo ">>> [8/9] DB migrate (no data: market, market_outcome, market_order_book_ws)"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
if [[ -f "${SCRIPT_DIR}/migrate_db_116_to_178.sh" ]]; then
  SSH_KEY="${SSH_KEY}" bash "${SCRIPT_DIR}/migrate_db_116_to_178.sh"
elif [[ -f /home/ubuntu/migrate_db_116_to_178.sh ]]; then
  SSH_KEY="${SSH_KEY}" bash /home/ubuntu/migrate_db_116_to_178.sh
fi

echo ">>> [9/9] systemd"
mkdir -p "${APP_DIR}/logs"
cat >/etc/systemd/system/fb-executor.service <<'EOF'
[Unit]
Description=FB browser executor
After=network.target fb-xvfb.service
Wants=fb-xvfb.service

[Service]
Type=simple
User=root
WorkingDirectory=/www/wwwroot/arbopp/fb_browser_executor
Environment=DISPLAY=:99
Environment=FB_MAX_MATCH_TABS=4
Environment=FB_CHROME_CHANNEL=chrome
Environment=FB_HEADLESS=false
Environment=FB_PORT=18080
Environment=FB_NO_SANDBOX=true
ExecStart=/usr/bin/npm run start
Restart=always
RestartSec=5
StandardOutput=append:/var/log/fb-executor.log
StandardError=append:/var/log/fb-executor.log

[Install]
WantedBy=multi-user.target
EOF

cat >/etc/systemd/system/prediction-arbitrage.service <<EOF
[Unit]
Description=arbopp strategy bot (node=ALL)
After=network.target mysql.service redis-server.service

[Service]
Type=simple
User=root
WorkingDirectory=${APP_DIR}
Environment=PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin
ExecStart=/usr/local/go/bin/go run main.go --run_conf=test --run_bot=true --node=ALL
Restart=always
RestartSec=10
StandardOutput=append:${APP_DIR}/logs/arbopp-bot-nohup.log
StandardError=append:${APP_DIR}/logs/arbopp-bot-nohup.log

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable fb-executor prediction-arbitrage
systemctl restart fb-executor prediction-arbitrage

echo ">>> Baota:"
bt default 2>/dev/null || cat /var/log/baota-default.txt 2>/dev/null || true
curl -sS -m 3 http://127.0.0.1:18080/v1/fb/health || true
echo ">>> DONE"