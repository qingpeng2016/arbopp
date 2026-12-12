#!/usr/bin/env python3
"""Apply two-key order config on remote host (reads DB creds from conf)."""
import re
import subprocess
import sys

CONF = sys.argv[1] if len(sys.argv) > 1 else "/www/wwwroot/arbopp/conf/test.conf.yaml"
MAX_QTY = float(sys.argv[2]) if len(sys.argv) > 2 else 200.0
FB_MIN_STAKE = float(sys.argv[3]) if len(sys.argv) > 3 else 10.0

text = open(CONF).read()


def pick(key: str) -> str:
    m = re.search(rf'^\s*{key}:\s*"?([^"\n]+)"?', text, re.M)
    return m.group(1).strip() if m else ""


user, pw, host, db = pick("user"), pick("password"), pick("host"), pick("db_name")
if not all([user, pw, host, db]):
    sys.exit("db config incomplete")

sql = f"""
DELETE FROM config_strategy_threshold
WHERE config_key IN (
  'min_order_qty', 'fb_max_stake', 'poly_min_buy_usdc', 'poly_max_buy_usdc'
);

INSERT INTO config_strategy_threshold (config_key, config_value, value_type, description, status)
VALUES
  ('max_order_qty', {MAX_QTY:.8f}, 'DECIMAL', '最大下单净兑付份额（各腿相同）', 1),
  ('fb_min_stake', {FB_MIN_STAKE:.8f}, 'DECIMAL', 'FB 最小投注本金', 1)
ON DUPLICATE KEY UPDATE
  config_value = VALUES(config_value),
  description = VALUES(description),
  status = VALUES(status),
  updated_at = NOW();

UPDATE config_strategy_threshold
SET status = 1, updated_at = NOW()
WHERE config_key = '1x2_no_triple_max_cost';

SELECT config_key, config_value, status FROM config_strategy_threshold
WHERE config_key IN ('max_order_qty', 'fb_min_stake', '1x2_no_triple_max_cost')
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