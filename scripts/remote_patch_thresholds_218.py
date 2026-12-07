#!/usr/bin/env python3
"""Run on 218: set min_order_qty / max_order_qty (default 50/50) and drop min_amount / max_amount."""
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
CONF = "/www/wwwroot/arbopp/conf/test.conf.yaml"

r = subprocess.run(
    [sys.executable, str(ROOT / "scripts/remote_migrate_order_qty.py"), CONF, "50", "50"],
)
sys.exit(r.returncode)