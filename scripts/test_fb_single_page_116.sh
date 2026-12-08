#!/usr/bin/env bash
# 单页模式验收：1 个 Chrome tab；两场依次切场点盘但不提交
set -euo pipefail
HOST="${FB_TEST_HOST:-127.0.0.1}"
PORT="${FB_TEST_PORT:-18080}"
export FB_TEST_BASE="http://${HOST}:${PORT}"
python3 - <<'PY'
import json, os, sys, time, urllib.request

base = os.environ["FB_TEST_BASE"]
fail = 0

def req(method, path, body=None, timeout=90):
    data = None if body is None else json.dumps(body).encode()
    r = urllib.request.Request(
        base + path,
        data=data,
        method=method,
        headers={"Content-Type": "application/json"} if data else {},
    )
    with urllib.request.urlopen(r, timeout=timeout) as resp:
        return json.loads(resp.read().decode())

def health():
    return req("GET", "/v1/fb/health", timeout=8)

h = health()
print("=== health before ===")
print(json.dumps(h, ensure_ascii=False, indent=2))
if not h.get("logged_in") or h.get("match_tabs") != 1:
    print("FAIL: expected logged_in + match_tabs=1")
    fail = 1

print("=== prewarm keep-alive ===")
for mid in (6147169, 6147190):
    out = req("POST", "/v1/fb/prewarm", {"match_id": mid, "league_id": 10904, "pin_selection": True}, timeout=45)
    print(mid, out)
    if not out.get("ok"):
        print("FAIL: prewarm", mid)
        fail = 1

h = health()
print("tabs after prewarm", h.get("match_tabs"))
if h.get("match_tabs") != 1:
    print("FAIL: prewarm opened extra tabs")
    fail = 1

cases = [
    (6147169, "PSM Makassar vs Persik Kediri", "PSM Makassar", 1),
    (6147190, "Isenmulang Kalteng FC vs Persija Jakarta", "Persija Jakarta", 2),
]
for mid, name, outcome, sel in cases:
    print(f"--- place-bet stop_before_submit match_id={mid} ---")
    body = {
        "client_order_id": f"test_single_{mid}_{int(time.time())}",
        "match_id": mid,
        "league_id": 10904,
        "market_id": 0,
        "market_type": 1005,
        "period": 1001,
        "selection_type": sel,
        "stake": 10,
        "expected_odds": 1.01,
        "min_odds": 0,
        "dry_run": True,
        "stop_before_submit": True,
        "match_name": name,
        "outcome_name": outcome,
        "league_name": "印尼联",
        "deadline_ms": 80000,
    }
    t0 = time.time()
    out = req("POST", "/v1/fb/place-bet", body, timeout=95)
    elapsed = int((time.time() - t0) * 1000)
    print(json.dumps({k: out.get(k) for k in ("status", "reject_code", "reject_reason", "betslip_verify", "timing", "screenshot_path")}, ensure_ascii=False, indent=2))
    print("elapsed_ms", elapsed)
    if out.get("status") != "DRY_RUN_READY":
        print("FAIL: expected DRY_RUN_READY for", mid)
        fail = 1

h = health()
print("=== health after ===")
print(json.dumps(h, ensure_ascii=False, indent=2))
if h.get("match_tabs") != 1 or not h.get("logged_in"):
    print("FAIL: expected still 1 tab + logged_in")
    fail = 1

if fail:
    print("=== RESULT FAIL ===")
    sys.exit(1)
print("=== RESULT OK: single page, both matches switched, no extra tabs ===")
PY
