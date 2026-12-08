#!/usr/bin/env python3
"""On 218: list FB legs in 240m window and verify executor prewarm + betslip readiness."""
import json
import re
import subprocess
import sys
import urllib.request
from pathlib import Path

CONF = Path("/www/wwwroot/arbopp/conf/test.conf.yaml")


def conf(k: str) -> str:
    t = CONF.read_text()
    m = re.search(rf"^\s*{k}:\s*\"?([^\"\n]+)\"?", t, re.M)
    return m.group(1).strip() if m else ""


def mysql_rows(sql: str):
    u, pw, h, db = conf("user"), conf("password"), conf("host"), conf("db_name")
    r = subprocess.run(
        ["mysql", "-N", "-B", "-h", h, "-u", u, f"-p{pw}", db],
        input=sql,
        capture_output=True,
        text=True,
    )
    if r.returncode != 0:
        print(r.stderr, file=sys.stderr)
        sys.exit(1)
    rows = []
    for line in r.stdout.strip().split("\n"):
        if line:
            rows.append(line.split("\t"))
    return rows


def running_map_keys_from_stat() -> list[str]:
    u, pw, h, db = conf("user"), conf("password"), conf("host"), conf("db_name")
    r = subprocess.run(
        [
            "mysql",
            "-N",
            "-B",
            "-h",
            h,
            "-u",
            u,
            f"-p{pw}",
            db,
            "-e",
            "SELECT description FROM stat_kv WHERE item_key='market_running_count_strategy' LIMIT 1",
        ],
        capture_output=True,
        text=True,
    )
    if not r.stdout.strip():
        return []
    try:
        payload = json.loads(r.stdout.strip())
        groups = payload.get("groups") or []
        return [g.get("map_key") for g in groups if g.get("map_key")]
    except json.JSONDecodeError:
        return []


def load_pre_event_minutes() -> int:
    u, pw, h, db = conf("user"), conf("password"), conf("host"), conf("db_name")
    r = subprocess.run(
        [
            "mysql",
            "-N",
            "-B",
            "-h",
            h,
            "-u",
            u,
            f"-p{pw}",
            db,
            "-e",
            "SELECT item_value FROM config_strategy WHERE group_name='strategy_entry' AND item_key='pre_event_scan_minutes' LIMIT 1",
        ],
        capture_output=True,
        text=True,
    )
    try:
        return max(1, int((r.stdout or "240").strip()))
    except ValueError:
        return 240


SQL_TEMPLATE = """
SELECT m.map_key,
  MIN(m.event_start_time),
  MAX(CASE WHEN m.platform='FB' THEN mo.outcome_name END),
  MAX(CASE WHEN m.platform='FB' THEN mo.market_name END),
  MAX(CASE WHEN m.platform='FB' THEN mo.competition END),
  MAX(CASE WHEN m.platform='FB' THEN JSON_UNQUOTE(JSON_EXTRACT(mo.config,'$.match_id')) END),
  MAX(CASE WHEN m.platform='FB' THEN JSON_UNQUOTE(JSON_EXTRACT(mo.config,'$.league_id')) END),
  MAX(CASE WHEN m.platform='FB' THEN JSON_UNQUOTE(JSON_EXTRACT(mo.config,'$.market_id')) END),
  MAX(CASE WHEN m.platform='FB' THEN JSON_UNQUOTE(JSON_EXTRACT(mo.config,'$.selection_type')) END),
  MAX(CASE WHEN m.platform='FB' THEN mo.platform_market_outcome_id END)
FROM market m
JOIN market_outcome mo ON mo.market_row_id = m.id
WHERE m.map_verified = 1 AND m.map_key IS NOT NULL
GROUP BY m.map_key
HAVING COUNT(DISTINCT m.platform) >= 2
  AND SUM(m.platform = 'FB') > 0
  AND MIN(m.event_start_time) <= UTC_TIMESTAMP() + INTERVAL {pre} MINUTE
  AND (MAX(m.event_end_time) IS NULL OR MAX(m.event_end_time) >= UTC_TIMESTAMP())
ORDER BY MIN(m.event_start_time);
"""


def http_json(url: str, method="GET", body=None, timeout=120):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read())


def main():
    health = http_json("http://127.0.0.1:18080/v1/fb/health")
    print("=== executor health ===")
    print(json.dumps(health, ensure_ascii=False, indent=2))

    pre = load_pre_event_minutes()
    rows = mysql_rows(SQL_TEMPLATE.format(pre=pre))
    want_keys = running_map_keys_from_stat()
    if want_keys:
        key_set = set(want_keys)
        rows = [r for r in rows if r[0] in key_set]
        if not rows:
            rows = mysql_rows(
                SQL_TEMPLATE.format(pre=pre).replace(
                    "ORDER BY MIN(m.event_start_time);",
                    f"AND m.map_key IN ({','.join(repr(k) for k in want_keys)}) ORDER BY MIN(m.event_start_time);",
                )
            )
    print(f"\n=== DB FB windows (count={len(rows)}, stat_keys={len(want_keys)}) ===")
    if not rows:
        print("(none)")
        return

    results = []
    limit = 4 if not want_keys else min(4, len(want_keys))
    for r in rows[:limit]:
        (
            map_key,
            kickoff,
            outcome_name,
            market_name,
            competition,
            match_id,
            league_id,
            market_id,
            sel_type,
            fb_outcome_id,
        ) = (r + [""] * 10)[:10]
        match_id = int(match_id or 0)
        league_id = int(league_id or 0)
        market_id = int(market_id or 0)
        try:
            sel_type = int(sel_type) if sel_type and sel_type.upper() != "NULL" else 1
        except ValueError:
            sel_type = 1
        if sel_type < 1 or sel_type > 3:
            sel_type = 1

        pre = {"ok": False, "reason": "skipped"}
        if match_id > 0:
            try:
                pre = http_json(
                    "http://127.0.0.1:18080/v1/fb/prewarm",
                    "POST",
                    {
                        "match_id": match_id,
                        "league_id": league_id,
                        "match_name": market_name or "",
                        "outcome_name": outcome_name or "",
                        "league_name": competition or "",
                        "market_id": market_id,
                        "selection_type": sel_type,
                        "pin_selection": True,
                    },
                )
            except Exception as e:
                pre = {"ok": False, "reason": str(e)}

        slip = {"ready": False}
        if pre.get("ok"):
            try:
                slip = http_json(
                    "http://127.0.0.1:18080/v1/fb/place-bet",
                    "POST",
                    {
                        "client_order_id": f"probe_{match_id}_{sel_type}",
                        "match_id": match_id,
                        "league_id": league_id,
                        "market_id": market_id,
                        "market_type": 1005,
                        "period": 1001,
                        "selection_type": sel_type,
                        "stake": 10,
                        "expected_odds": 1.01,
                        "min_odds": 0,
                        "dry_run": True,
                        "deadline_ms": 20000,
                        "match_name": market_name or "",
                        "outcome_name": outcome_name or "",
                        "league_name": competition or "",
                    },
                )
            except Exception as e:
                slip = {"status": "ERROR", "reject_reason": str(e)}

        ready = slip.get("status") in ("DRY_RUN_READY", "CONFIRMED") and (slip.get("betslip_verify") or {}).get(
            "item_count", 0
        ) == 1
        results.append(
            {
                "map_key": map_key,
                "kickoff": kickoff,
                "match_id": match_id,
                "league_id": league_id,
                "sel_type": sel_type,
                "prewarm_ok": pre.get("ok"),
                "prewarm_url": pre.get("url", "")[:80],
                "prewarm_reason": pre.get("reason"),
                "dry_run_status": slip.get("status"),
                "betslip_ready": ready,
                "reject": slip.get("reject_reason") or slip.get("reject_code"),
            }
        )

    health2 = http_json("http://127.0.0.1:18080/v1/fb/health")
    print(f"\n=== after prewarm: match_tabs={health2.get('match_tabs')} active_match={health2.get('active_match_id')} ===\n")
    for x in results:
        flag = "OK" if x["prewarm_ok"] and x["betslip_ready"] else "FAIL"
        print(f"[{flag}] {x['map_key']}")
        print(f"  match={x['match_id']} league={x['league_id']} sel={x['sel_type']} kickoff={x['kickoff']}")
        print(f"  prewarm={x['prewarm_ok']} url={x['prewarm_url']}")
        if x["prewarm_reason"]:
            print(f"  prewarm_reason={x['prewarm_reason']}")
        print(f"  dry_run={x['dry_run_status']} betslip_ready={x['betslip_ready']} reject={x['reject']}")
        print()

    ok_n = sum(1 for x in results if x["prewarm_ok"] and x["betslip_ready"])
    print(f"SUMMARY ready_for_orders: {ok_n}/{len(results)}")


if __name__ == "__main__":
    main()