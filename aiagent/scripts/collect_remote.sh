#!/usr/bin/env bash
# 只读 SSH 采集目标服务器的主机资源、全系统在跑脚本/进程、日志报错计数与 maker_arb_runtime_snapshot.json。
# 绝不修改/重启任何进程，绝不打印任何密钥/DSN/私钥。
#
# 用法: ./aiagent/scripts/collect_remote.sh <IP> [输出JSON路径] [SINCE_UTC]
set -euo pipefail

IP="${1:-}"
OUT_FILE="${2:-}"
SINCE_UTC="${3:-}"

if [[ -z "$IP" ]]; then
  echo "usage: $0 <IP> [out_json]" >&2
  exit 1
fi

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"

# 优先复用 deploy/.deploy.env 中的主机与密钥映射（只读加载，绝不回显）
SSH_USER_RES="${SSH_USER:-ubuntu}"
SSH_KEY_RES="${SSH_KEY:-}"
APP_DIR_RES="${MALL_APP_DIR:-/home/ubuntu/arbopp}"

if [[ -f "$ROOT/deploy/.deploy.env" ]]; then
  # shellcheck disable=SC1091
  set +u
  source "$ROOT/deploy/.deploy.env" >/dev/null 2>&1 || true
  set -u
  SSH_USER_RES="${SSH_USER:-ubuntu}"
  APP_DIR_RES="${MALL_APP_DIR:-/home/ubuntu/arbopp}"
  for pair in \
    "NODE_ALL_HOST:NODE_ALL_SSH_KEY" \
    "NODE_PRED_HOST:NODE_PRED_SSH_KEY" \
    "NODE_POLY_HOST:NODE_POLY_SSH_KEY" \
    "NODE_SXBET_HOST:NODE_SXBET_SSH_KEY"; do
    hvar="${pair%%:*}"
    kvar="${pair##*:}"
    if [[ "${!hvar:-}" == "$IP" && -n "${!kvar:-}" ]]; then
      SSH_KEY_RES="${!kvar}"
      break
    fi
  done
fi

# 兜底已知服务器密钥路径
if [[ -z "$SSH_KEY_RES" ]]; then
  case "$IP" in
    54.170.28.253) SSH_KEY_RES="$HOME/.ssh/id_rsa" ;;
    18.176.194.218) SSH_KEY_RES="/Users/qing/aws/arb-aws-key-jd.pem" ;;
    *) SSH_KEY_RES="$HOME/.ssh/id_rsa" ;;
  esac
fi
SSH_KEY_RES="${SSH_KEY_RES/#\~/$HOME}"

SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=accept-new -o LogLevel=ERROR)
if [[ -n "$SSH_KEY_RES" && -f "$SSH_KEY_RES" ]]; then
  SSH_OPTS+=(-i "$SSH_KEY_RES")
fi

# 远端执行纯只读 python3 采集脚本，输出严格 JSON（绝不读 .env / conf 密钥文件）
REMOTE_PY="$(cat <<'PY'
import json, os, re, subprocess, sys, time

ip = sys.argv[1]
app_dir = sys.argv[2]
since_utc = sys.argv[3] if len(sys.argv) > 3 else ""

def parse_ts_epoch(s):
    if not s:
        return None
    s = s.strip()
    m = re.search(r"(\d{4})[-/](\d{2})[-/](\d{2})[T ](\d{2}):(\d{2}):(\d{2})", s)
    if not m:
        return None
    try:
        t = time.strptime(f"{m.group(1)}-{m.group(2)}-{m.group(3)} {m.group(4)}:{m.group(5)}:{m.group(6)}", "%Y-%m-%d %H:%M:%S")
        import calendar
        return calendar.timegm(t)
    except Exception:
        return None

since_epoch = parse_ts_epoch(since_utc)

def run(cmd):
    try:
        return subprocess.check_output(cmd, shell=True, stderr=subprocess.DEVNULL, timeout=6).decode("utf-8", "ignore").strip()
    except Exception:
        return ""

def pid_alive(pid_str):
    if not pid_str or not pid_str.isdigit():
        return False
    try:
        os.kill(int(pid_str), 0)
        return True
    except PermissionError:
        # EPERM 表示进程存在且属于其他用户（如 root），明确存活
        return True
    except ProcessLookupError:
        return False
    except Exception:
        return os.path.isdir(f"/proc/{pid_str}")

def read_first_line(path):
    try:
        with open(path, "r", encoding="utf-8", errors="ignore") as f:
            return f.readline().strip()
    except Exception:
        return ""

out = {
    "ip": ip,
    "ssh_ok": True,
    "collected_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
    "hostname": run("hostname"),
    "git_branch": run(f"git -c safe.directory='*' -C '{app_dir}' rev-parse --abbrev-ref HEAD"),
    "git_commit": run(f"git -c safe.directory='*' -C '{app_dir}' rev-parse --short HEAD"),
    "uptime": run("uptime -p"),
    "load_avg": run("awk '{print $1\" \"$2\" \"$3}' /proc/loadavg"),
    "mem_summary": run("free -m | awk '/Mem:/{printf \"%dMi/%dMi (%.0f%%)\", $3, $2, $3*100/$2}'"),
    "disk_summary": run("df -h / | awk 'NR==2{printf \"%s/%s (%s)\", $3, $2, $5}'"),
    "disk_used_pct": 0,
    "bot_pid_file": "",
    "bot_pid_alive": False,
    "api_pid_file": "",
    "api_pid_alive": False,
    "processes": [],
    "log_error_count": 0,
    "log_panic_count": 0,
    "log_reconnect_count": 0,
    "log_recent_errors": [],
    "snapshot_exists": False,
    "snapshot_age_sec": -1,
    "runtime_snapshot": None,
}

pct_s = run("df -P / | awk 'NR==2{gsub(/%/,\"\",$5); print $5}'")
if pct_s.isdigit():
    out["disk_used_pct"] = int(pct_s)

bot_pid = read_first_line(os.path.join(app_dir, "logs", "arbopp-bot.pid"))
api_pid = read_first_line(os.path.join(app_dir, "logs", "arbopp-api.pid"))
out["bot_pid_file"] = bot_pid
out["bot_pid_alive"] = pid_alive(bot_pid)
out["api_pid_file"] = api_pid
out["api_pid_alive"] = pid_alive(api_pid)

# 扫描全部与 arbopp / 策略脚本相关的在跑进程（排除自身与 Chrome 子进程）
my_pid = str(os.getpid())
ps_out = run("ps -eo pid,pcpu,pmem,etime,args --no-headers")
procs = []
for line in ps_out.splitlines():
    parts = line.strip().split(None, 4)
    if len(parts) < 5:
        continue
    pid, cpu, mem, etime, cmd = parts
    if pid == my_pid:
        continue
    low = cmd.lower()
    if "collect_remote" in low or "python3 -c" in low or "python3 - " in low or "sshd:" in low:
        continue
    if "/opt/google/chrome/" in low and "--type=" in low:
        continue
    matched = any(k in low for k in ["arbopp", "maker_arb", "strategy_entry", "run_bot", "run_conf", "go-build", "stat_collect", "ws_book"])
    if not matched:
        continue
    role = "arbopp-proc"
    if "--run_bot=true" in low or "--run_bot=1" in low:
        role = "arbopp-bot"
        out["bot_pid_alive"] = True
        if not out["bot_pid_file"]:
            out["bot_pid_file"] = pid
    elif "--run_bot=false" in low or "--run_bot=0" in low:
        role = "arbopp-api"
        out["api_pid_alive"] = True
    elif "s122_browser_executor" in low:
        role = "s122-executor"
    elif "chrome" in low:
        role = "s122-chrome"
    elif "maker_arb" in low:
        role = "maker_arb"
    elif "go-build" in low or "/exe/main" in low:
        role = "arbopp-go-bin"
        if not out["bot_pid_alive"]:
            try:
                cwd = os.readlink(f"/proc/{pid}/cwd")
                if os.path.realpath(cwd) == os.path.realpath(app_dir):
                    out["bot_pid_alive"] = True
                    if not out["bot_pid_file"]:
                        out["bot_pid_file"] = pid
            except Exception:
                pass
    safe_cmd = re.sub(r"(?i)(password|passwd|secret|token|key|dsn)\s*[:=]\s*\S+", r"\1=[REDACTED]", cmd)
    procs.append({"pid": pid, "cpu": cpu, "mem": mem, "elapsed": etime, "role": role, "cmd": safe_cmd[:160]})
# 让 arbopp-bot / arbopp-api / maker_arb 排在最前面
prio = {"arbopp-bot": 0, "arbopp-api": 1, "maker_arb": 2, "arbopp-go-bin": 3, "s122-executor": 4, "s122-chrome": 5}
procs.sort(key=lambda x: (prio.get(x["role"], 9), x["pid"]))
out["processes"] = procs

# 统计最近 2000 行 bot 日志中 >= since_utc 的错误/panic/重连次数（绝不泄露任何敏感串）
log_path = os.path.join(app_dir, "logs", "arbopp-bot-nohup.log")
if os.path.isfile(log_path):
    tail_txt = run(f"tail -n 2000 '{log_path}'")
    recent_errs = []
    last_line_epoch = None
    for ln in tail_txt.splitlines():
        line_epoch = parse_ts_epoch(ln)
        if line_epoch is not None:
            last_line_epoch = line_epoch
        if since_epoch is not None:
            eff_epoch = line_epoch if line_epoch is not None else last_line_epoch
            if eff_epoch is None or eff_epoch < since_epoch:
                continue
        up = ln.upper()
        if "PANIC" in up or "FATAL" in up:
            out["log_panic_count"] += 1
            recent_errs.append(ln)
        elif '"LEVEL":"ERROR"' in up or " ERROR " in up or "\tERROR\t" in up:
            out["log_error_count"] += 1
            recent_errs.append(ln)
        if "RECONNECT" in up or "TRIP" in up:
            out["log_reconnect_count"] += 1
    out["log_recent_errors"] = [
        re.sub(r"(?i)(password|passwd|secret|token|key|dsn)\s*[:=]\s*\S+", r"\1=[REDACTED]", x)[:200]
        for x in recent_errs[-5:]
    ]

# 读取 maker_arb_runtime_snapshot.json（零热路径全内存快照）
snap_candidates = [
    os.path.join(app_dir, "maker_arb_runtime_snapshot.json"),
    os.path.join(app_dir, "logs", "maker_arb_runtime_snapshot.json"),
]
for sp in snap_candidates:
    if os.path.isfile(sp):
        out["snapshot_exists"] = True
        out["snapshot_age_sec"] = max(0, int(time.time() - os.path.getmtime(sp)))
        try:
            with open(sp, "r", encoding="utf-8") as f:
                data = json.load(f)
            # 在裁剪 markets 前，先统计所有在挂单的盘口竞争力（距 SX 卖一价差 & 最近 3 单），用于无成交合理性分析
            markets = data.get("markets") or []
            gaps = []
            rois = []
            nearest = []
            gap_le_1 = 0
            gap_1_3 = 0
            gap_gt_3 = 0
            sx_unknown = 0
            for m in markets:
                for side_key, sx_ask_key in (("yes_slot", "yes_ask"), ("no_slot", "no_ask")):
                    slot = m.get(side_key) or {}
                    if not slot.get("active"):
                        continue
                    roi = float(slot.get("expected_roi") or 0)
                    if roi > 0:
                        rois.append(roi)
                    sx_ask = float((m.get("sx_book") or {}).get(sx_ask_key) or 0)
                    q_px = float(slot.get("price") or 0)
                    if sx_ask > 0 and sx_ask < 1 and q_px > 0:
                        g = round(sx_ask - q_px, 4)
                        gaps.append(g)
                        if g <= 0.01 + 1e-9:
                            gap_le_1 += 1
                        elif g <= 0.03 + 1e-9:
                            gap_1_3 += 1
                        else:
                            gap_gt_3 += 1
                        nearest.append({
                            "map_key": m.get("map_key", ""),
                            "outcome": m.get("outcome_name", ""),
                            "side": "YES" if side_key == "yes_slot" else "NO",
                            "strategy": slot.get("bound_strategy", ""),
                            "price": q_px,
                            "sx_ask": sx_ask,
                            "gap": g,
                            "roi": roi,
                        })
                    else:
                        sx_unknown += 1
            gaps.sort()
            nearest.sort(key=lambda x: x["gap"])
            data["quote_competitiveness"] = {
                "with_sx_ask": len(gaps),
                "sx_ask_unknown": sx_unknown,
                "gap_le_1pct": gap_le_1,
                "gap_1_to_3pct": gap_1_3,
                "gap_gt_3pct": gap_gt_3,
                "min_gap": gaps[0] if gaps else -1,
                "median_gap": gaps[len(gaps) // 2] if gaps else -1,
                "max_gap": gaps[-1] if gaps else -1,
                "avg_roi": round(sum(rois) / len(rois), 4) if rois else 0,
                "nearest_quotes": nearest[:3],
            }
            # 裁剪 markets 列表避免大 JSON 拖慢网络，仅保留体检、矩阵与竞争力摘要给 inspect
            data.pop("markets", None)
            out["runtime_snapshot"] = data
        except Exception:
            pass
        break

print(json.dumps(out, ensure_ascii=False))
PY
)"

TMP_ERR="$(mktemp)"
trap 'rm -f "$TMP_ERR"' EXIT

if RESULT="$(ssh "${SSH_OPTS[@]}" "${SSH_USER_RES}@${IP}" python3 - "$IP" "$APP_DIR_RES" "$SINCE_UTC" <<<"$REMOTE_PY" 2>"$TMP_ERR")"; then
  if [[ -n "$OUT_FILE" ]]; then
    mkdir -p "$(dirname "$OUT_FILE")"
    printf '%s\n' "$RESULT" >"$OUT_FILE"
  else
    printf '%s\n' "$RESULT"
  fi
else
  ERR_MSG="$(tr '\n' ' ' <"$TMP_ERR" | cut -c1-180)"
  FAIL_JSON="$(python3 -c 'import json,sys,time; print(json.dumps({"ip":sys.argv[1],"ssh_ok":False,"ssh_error":sys.argv[2],"collected_at":time.strftime("%Y-%m-%dT%H:%M:%SZ",time.gmtime())}, ensure_ascii=False))' "$IP" "$ERR_MSG")"
  if [[ -n "$OUT_FILE" ]]; then
    mkdir -p "$(dirname "$OUT_FILE")"
    printf '%s\n' "$FAIL_JSON" >"$OUT_FILE"
  else
    printf '%s\n' "$FAIL_JSON"
  fi
fi
