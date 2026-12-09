#!/usr/bin/env bash
# 在 54.95.66.116 上执行（AWS 控制台 EC2 Instance Connect / 串口），恢复 Mac 公网 SSH。
# 用法: sudo bash server-unban-ssh-mac.sh [要放行的公网 IP，默认 219.79.225.7]
set -euo pipefail

IP="${1:-219.79.225.7}"

echo ">>> 放行 SSH 来源: ${IP}"

if command -v fail2ban-client >/dev/null 2>&1; then
  for jail in sshd ssh sshd-ddos; do
    fail2ban-client status "$jail" >/dev/null 2>&1 &&
      fail2ban-client set "$jail" unbanip "$IP" 2>/dev/null || true
  done
fi

# 宝塔面板若装了「SSH 加固」，需在面板里加白名单；这里只做系统层兜底
if [[ -f /etc/hosts.deny ]]; then
  sed -i.bak "/${IP//./\\.}/d" /etc/hosts.deny 2>/dev/null || true
fi

# UFW（你机器 INPUT policy DROP，必须显式放行 SSH 来源）
if command -v ufw >/dev/null 2>&1; then
  ufw allow from "$IP" to any port 22 proto tcp comment 'mac-ssh' 2>/dev/null || true
  ufw reload 2>/dev/null || true
fi

# 宝塔 IN_BT 链（面板「系统防火墙」不等于这条链全都放行你的 IP）
if iptables -L IN_BT -n >/dev/null 2>&1; then
  iptables -I IN_BT 1 -s "$IP" -p tcp --dport 22 -j ACCEPT 2>/dev/null || true
fi

systemctl restart ssh 2>/dev/null || systemctl restart sshd 2>/dev/null || service ssh restart 2>/dev/null || true

echo ">>> sshd 监听:"
ss -lntp | grep ':22 ' || true
echo ">>> 在 Mac 重试: FB_VIEW_SSH_KEY=~/.ssh/id_rsa ./scripts/fb-view-jp.sh"