#!/usr/bin/env bash
# 新机 54.95.66.116 一站式环境（宝塔 + MySQL 导入 + Go/Node/Chrome + arbopp + FB executor）
# 在 ubuntu@54.95.66.116 上: sudo bash migrate_setup_116.sh
set -euo pipefail

export DEBIAN_FRONTEND=noninteractive
APP_DIR="/www/wwwroot/arbopp"
DB_USER="mm"
DB_PASS="2kHjniEMBGh7rRWz"
DB_NAME="fgmm_strategy_less_one"
DUMP="/home/ubuntu/fgmm_strategy_less_one.sql.gz"
GIT_REPO="${GIT_REPO:-https://github.com/qingpeng2016/arbopp.git}"
GIT_BRANCH="${GIT_BRANCH:-v3}"
GO_VER="${GO_VER:-1.23.4}"

echo ">>> [1/8] base packages"
apt-get update -qq
apt-get install -y curl wget git unzip redis-server \
  xvfb x11vnc novnc websockify \
  fonts-liberation libnss3 libatk-bridge2.0-0 libdrm2 libxkbcommon0 libgbm1

echo ">>> [2/8] MySQL (apt first for fast import; Baota after)"
apt-get install -y mysql-server || true
MYSQL_BIN="/www/server/mysql/bin/mysql"
if [[ ! -x "$MYSQL_BIN" ]]; then
  MYSQL_BIN="mysql"
fi

echo ">>> [2b] Baota panel background (10-20 min, log /var/log/baota-install.log)"
if [[ ! -f /www/server/panel/class/panelPlugin.py ]]; then
  (
    cd /root
    wget -q -O install_panel.sh https://download.bt.cn/install/install-ubuntu_6.0.sh
    yes | bash install_panel.sh ed8484bec
    bt default > /var/log/baota-default.txt 2>&1 || true
  ) >>/var/log/baota-install.log 2>&1 &
else
  echo "baota already installed"
fi

echo ">>> [3/8] MySQL user/db + import"
sleep 3
mysql_root() { mysql "$@" 2>/dev/null || sudo mysql "$@"; }
mysql_root -e "CREATE DATABASE IF NOT EXISTS ${DB_NAME} CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;"
mysql_root -e "CREATE USER IF NOT EXISTS '${DB_USER}'@'localhost' IDENTIFIED BY '${DB_PASS}'; GRANT ALL ON ${DB_NAME}.* TO '${DB_USER}'@'localhost'; FLUSH PRIVILEGES;"
mysql_root -e "ALTER USER '${DB_USER}'@'localhost' IDENTIFIED WITH mysql_native_password BY '${DB_PASS}';" 2>/dev/null || true

if [[ -f "$DUMP" ]]; then
  echo "importing dump..."
  gunzip -c "$DUMP" | mysql -u"$DB_USER" -p"$DB_PASS" "$DB_NAME"
fi

echo ">>> [4/8] Go ${GO_VER}"
if [[ ! -x /usr/local/go/bin/go ]]; then
  cd /tmp
  wget -q "https://go.dev/dl/go${GO_VER}.linux-amd64.tar.gz"
  rm -rf /usr/local/go && tar -C /usr/local -xzf "go${GO_VER}.linux-amd64.tar.gz"
fi
ln -sf /usr/local/go/bin/go /usr/local/bin/go

echo ">>> [5/8] Google Chrome"
if ! command -v google-chrome >/dev/null 2>&1; then
  wget -q -O /tmp/chrome.deb https://dl.google.com/linux/direct/google-chrome-stable_current_amd64.deb
  apt-get install -y /tmp/chrome.deb || apt-get -f install -y
fi

echo ">>> [6/8] clone arbopp ${GIT_BRANCH}"
mkdir -p /www/wwwroot
if [[ ! -d "$APP_DIR/.git" ]]; then
  git clone --branch "$GIT_BRANCH" --depth 1 "$GIT_REPO" "$APP_DIR"
else
  cd "$APP_DIR" && git fetch origin "$GIT_BRANCH" && git checkout "$GIT_BRANCH" && git pull --ff-only origin "$GIT_BRANCH"
fi
chown -R ubuntu:ubuntu "$APP_DIR" 2>/dev/null || true

echo ">>> [7/8] npm fb_browser_executor"
cd "$APP_DIR/fb_browser_executor"
sudo -u ubuntu npm install --no-fund --no-audit

echo ">>> [8/8] Xvfb/noVNC systemd + FB executor env"
if [[ -f "$APP_DIR/deploy/fb-browser-view/install-on-server.sh" ]]; then
  bash "$APP_DIR/deploy/fb-browser-view/install-on-server.sh"
fi

mkdir -p /www/wwwroot/arbopp/logs
cat >/etc/systemd/system/fb-executor.service <<EOF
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

systemctl daemon-reload
systemctl enable fb-executor.service
systemctl restart fb-executor.service || true

mkdir -p "$APP_DIR/conf"
cp -f /home/ubuntu/test.conf.yaml "$APP_DIR/conf/test.conf.yaml" 2>/dev/null || true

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
systemctl enable prediction-arbitrage.service
systemctl restart prediction-arbitrage.service || true

echo ">>> Baota default (if ready):"
bt default 2>/dev/null || cat /var/log/baota-default.txt 2>/dev/null || echo "Baota still installing — see /var/log/baota-install.log"
echo ">>> health:"
curl -sS -m 3 http://127.0.0.1:18080/v1/fb/health 2>/dev/null || echo "executor starting..."
echo ">>> DONE"