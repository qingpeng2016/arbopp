#!/usr/bin/env python3
"""Run on 218: patch config_strategy_threshold from local db section in test.conf.yaml."""
import re
import subprocess
import sys

CONF = "/www/wwwroot/arbopp/conf/test.conf.yaml"
text = open(CONF).read()


def pick(key: str) -> str:
    m = re.search(rf'^\s*{key}:\s*"?([^"\n]+)"?', text, re.M)
    return m.group(1).strip() if m else ""


user, pw, host, db = pick("user"), pick("password"), pick("host"), pick("db_name")
if not all([user, pw, host, db]):
    sys.exit("db config incomplete")

sql = """
UPDATE config_strategy_threshold SET config_value = 50.00000000, updated_at = NOW()
WHERE config_key IN ('min_amount', 'max_amount');

INSERT INTO config_strategy_threshold (config_key, config_value, value_type, description, status)
VALUES ('fb_min_stake', 10.00000000, 'DECIMAL', 'FB 最小投注本金', 1)
ON DUPLICATE KEY UPDATE config_value = 10.00000000, status = 1, updated_at = NOW();

SELECT config_key, config_value FROM config_strategy_threshold
WHERE config_key IN (
  'min_amount','max_amount','fb_min_stake',
  'strategy_sim_orders_enabled','strategy_global_fire_lock_enabled','strategy_fire_min_interval_sec'
)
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