#!/usr/bin/env bash
# 在 54.95.66.116 宝塔终端粘贴执行（root）。临时让 Mac SSH 通，再定位宝塔 IN_BT。
set -euo pipefail
MYIP="${1:-219.79.225.7}"

echo ">>> IP=$MYIP"
ufw allow from "$MYIP" to any port 22 proto tcp comment 'mac-ssh' 2>/dev/null || true
ufw reload 2>/dev/null || true

for chain in IN_BT IN_BT_user_ip IN_BT_ip; do
  iptables -C "$chain" -s "$MYIP" -j ACCEPT 2>/dev/null || \
    iptables -I "$chain" 1 -s "$MYIP" -j ACCEPT 2>/dev/null || true
done

# 宝塔 INPUT 全走 IN_BT；临时在第一跳前插入「该 IP 全部 ACCEPT」（仅诊断，约 5 分钟可见）
iptables -I INPUT 1 -s "$MYIP" -j ACCEPT

echo ">>> 已从 INPUT 最前放行 $MYIP（测试用）"
echo ">>> Mac 立刻试: ssh -4 -i ~/.ssh/id_rsa ubuntu@54.95.66.116"
echo ">>> 同时在看: tail -f /var/log/auth.log"
echo ">>> 若仍不通，99% 是 AWS 安全组未放行 $MYIP —— 须在 EC2 控制台添加入站 SSH"