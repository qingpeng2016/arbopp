#!/usr/bin/env python3
"""Apply migration_min_max_order_qty on remote host (reads DB creds from conf)."""
import re
import subprocess
import sys

CONF = sys.argv[1] if len(sys.argv) > 1 else "/www/wwwroot/arbopp/conf/test.conf.yaml"
MIN_QTY = float(sys.argv[2]) if len(sys.argv) > 2 else 10.0
MAX_QTY = float(sys.argv[3]) if len(sys.argv) > 3 else MIN_QTY
FB_MIN_STAKE = float(sys.argv[4]) if len(sys.argv) > 4 else 10.0

text = open(CONF).read()


def pick(key: str) -> str:
    m = re.search(rf'^\s*{key}:\s*"?([^"\n]+)"?', text, re.M)
    return m.group(1).strip() if m else ""


user, pw, host, db = pick("user"), pick("password"), pick("host"), pick("db_name")
if not all([user, pw, host, db]):
    sys.exit("db config incomplete")

sql = f"""
INSERT INTO config_strategy_threshold (config_key, config_value, value_type, description, status)
VALUES
  ('min_order_qty', {MIN_QTY:.8f}, 'DECIMAL', '最小下单份额（净兑付，两腿对齐）', 1),
  ('max_order_qty', {MAX_QTY:.8f}, 'DECIMAL', '最大下单份额（卖一不足时截断）', 1)
ON DUPLICATE KEY UPDATE
  config_value = VALUES(config_value),
  description = VALUES(description),
  status = VALUES(status),
  updated_at = NOW();

DELETE FROM config_strategy_threshold WHERE config_key IN ('min_amount', 'max_amount');

INSERT INTO config_strategy_threshold (config_key, config_value, value_type, description, status)
VALUES ('fb_min_stake', {FB_MIN_STAKE:.8f}, 'DECIMAL', 'FB 最小投注本金', 1)
ON DUPLICATE KEY UPDATE
  config_value = VALUES(config_value),
  description = VALUES(description),
  status = VALUES(status),
  updated_at = NOW();

INSERT INTO config_strategy_threshold (config_key, config_value, value_type, description, status)
VALUES
  ('fb_max_stake', 0, 'DECIMAL', 'FB 最大投注本金（0=不限制）', 1),
  ('poly_min_buy_usdc', 1, 'DECIMAL', 'Poly 买单最小名义 USDC', 1),
  ('poly_max_buy_usdc', 0, 'DECIMAL', 'Poly 买单最大名义 USDC（0=不限制）', 1)
ON DUPLICATE KEY UPDATE
  config_value = VALUES(config_value),
  description = VALUES(description),
  status = VALUES(status),
  updated_at = NOW();

SELECT config_key, config_value FROM config_strategy_threshold
WHERE config_key IN ('min_order_qty', 'max_order_qty', 'fb_min_stake', 'fb_max_stake', 'poly_min_buy_usdc', 'poly_max_buy_usdc')
ORDER BY config_key;
"""

r = subprocess.run(
    ["mysql", f"-h{host}", f"-u{user}", f"-p{pw}", db],
    input=sql.encode(),
    capture_output=True,
)
sys.stdout.buffer.write(r.stdout)
if r.stderr:
    sys.stderr.buffer.write(r.stderr)
sys.exit(r.returncode)