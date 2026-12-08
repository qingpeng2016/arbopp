#!/usr/bin/env bash
# 本机仅 SSH；服务器：git checkout . → 拉分支 → go run 或 go build → 启停
#
# 用法: ./deploy-backend.sh <分支> [deploy|restart|stop|status] [user|bot]
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=deploy-common.sh
source "${SCRIPT_DIR}/deploy-common.sh"
deploy_common_init

usage_backend() {
  cat <<'EOF'
用法: ./deploy-backend.sh <分支> [动作] [模式]
  动作: deploy(默认) | restart | stop | status
  模式: user | api (HTTP) | bot | robot
EOF
  exit 1
}

BRANCH="${1:-}"
[[ -n "$BRANCH" ]] || usage_backend

parse_action_mode_args "${2:-deploy}" "${3:-user}"
MODE="$(resolve_backend_mode "$MODE")"
backend_run_vars "$MODE"

echo ">>> run_node=${RUN_NODE} ssh=${SSH_TARGET}"

REMOTE_LIB="$(deploy_remote_lib)"

read -r -d '' REMOTE_SCRIPT_BODY <<EOF || true
set -euo pipefail
trap 'echo ">>> [服务器] 脚本异常: line=\${LINENO} \${BASH_COMMAND}" >&2' ERR

APP_DIR="${APP_DIR}"
BRANCH="${BRANCH}"
ACTION="${ACTION}"
MODE="${MODE}"
RUN_CONF="${RUN_CONF}"
RUN_BOT="${RUN_BOT}"
RUN_NODE="${RUN_NODE}"
LISTEN_PORT="${LISTEN_PORT}"
MALL_BIN_NAME="${MALL_BIN_NAME}"
ARBOPP_USE_GO_RUN="${ARBOPP_USE_GO_RUN}"
PAPER_USE_GO_RUN="${PAPER_USE_GO_RUN}"
ARBOPP_GO_ROOT="${ARBOPP_GO_ROOT}"
PAPER_GO_ROOT="${PAPER_GO_ROOT}"
ARBOPP_GO_VERSION="${ARBOPP_GO_VERSION:-1.23.0}"
PAPER_GO_VERSION="${PAPER_GO_VERSION:-1.23.0}"
GIT_FETCH_TIMEOUT="${GIT_FETCH_TIMEOUT}"
GIT_REPO_URL="${GIT_REPO_URL}"
GIT_CLEAN_BIN="1"

LOG_DIR="\${APP_DIR}/logs"
BIN_DIR="\${APP_DIR}/bin"
PID_NAME="arbopp-\${MODE}"
PID_FILE="\${LOG_DIR}/\${PID_NAME}.pid"
LOG_FILE="\${LOG_DIR}/\${PID_NAME}-nohup.log"

mkdir -p "\${LOG_DIR}" 2>/dev/null || true

${REMOTE_LIB}

shopt -s nullglob

pid_is_deploy_guard() {
  local p="\$1"
  [[ "\${p}" == "\$\$" ]] && return 0
  [[ "\${p}" == "\${PPID}" ]] && return 0
  [[ -n "\${BASHPID:-}" && "\${p}" == "\${BASHPID}" ]] && return 0
  return 1
}

proc_cwd() {
  local pid="\$1"
  readlink -f "/proc/\${pid}/cwd" 2>/dev/null || true
}

read_proc_cmdline() {
  local pid="\$1"
  [[ -r "/proc/\${pid}/cmdline" ]] || return 1
  tr '\\0' ' ' <"/proc/\${pid}/cmdline" 2>/dev/null || true
}

is_mall_go_cmd() {
  local cmd="\$1"
  [[ "\${cmd}" == *"main.go"* || "\${cmd}" == *"/bin/\${MALL_BIN_NAME}"* || "\${cmd}" == *"\${MALL_BIN_NAME}"* || "\${cmd}" == *"arbopp"* || "\${cmd}" == *"--run_conf="* ]]
}

# go run 编译后的子进程 cmdline 常无 --run_bot；用 cwd=APP_DIR + go-build/main 识别
cmdline_matches_mode() {
  local pid="\$1" cmd cwd
  cmd=\$(read_proc_cmdline "\${pid}" 2>/dev/null || true)
  cwd=\$(proc_cwd "\${pid}")
  if [[ -n "\${cmd}" ]] && is_mall_go_cmd "\${cmd}"; then
    case "\${MODE}" in
      user|api)
        [[ "\${cmd}" == *"--run_bot=false"* || "\${cmd}" == *"--run_bot=0"* ]] || return 1
        [[ "\${cmd}" == *"--run_conf=\${RUN_CONF}"* ]] || return 1
        ;;
      bot|robot)
        if [[ "\${cmd}" == *"--run_bot=true"* || "\${cmd}" == *"--run_bot=1"* ]]; then
          [[ "\${cmd}" == *"--run_conf=\${RUN_CONF}"* ]] || return 1
          if [[ "\${RUN_NODE}" != "ALL" && -n "\${RUN_NODE}" ]]; then
            [[ "\${cmd}" == *"--node=\${RUN_NODE}"* ]] || return 1
          fi
          return 0
        fi
        return 1
        ;;
    esac
    return 0
  fi
  if [[ "\${RUN_BOT}" == "true" && "\${cwd}" == "\${APP_DIR}" ]]; then
    if [[ "\${cmd}" == *"\${MALL_BIN_NAME}"* || "\${cmd}" == *go-build* || "\${cmd}" == *"/exe/main"* ]]; then
      return 0
    fi
  fi
  return 1
}

mall_bot_ready() {
  local pid
  pid="\$(find_matching_pid 2>/dev/null || true)"
  if [[ -n "\${pid}" ]] && kill -0 "\${pid}" 2>/dev/null; then
    return 0
  fi
  if [[ -f "\${LOG_FILE}" ]] && grep -qE 'strategy-started|scheduler-Started' "\${LOG_FILE}" 2>/dev/null; then
    if [[ -f "\${PID_FILE}" ]]; then
      pid=\$(tr -d '[:space:]' <"\${PID_FILE}" 2>/dev/null || true)
      [[ -n "\${pid}" ]] && kill -0 "\${pid}" 2>/dev/null && return 0
    fi
    pid="\$(find_matching_pid 2>/dev/null || true)"
    [[ -n "\${pid}" ]] && return 0
  fi
  return 1
}

pids_on_port() {
  local port="\$1"
  local pids=""
  if command -v ss >/dev/null 2>&1; then
    pids=\$(ss -lptn "sport = :\${port}" 2>/dev/null | grep -o 'pid=[0-9]*' | cut -d= -f2 | sort -u || true)
  elif command -v lsof >/dev/null 2>&1; then
    pids=\$(lsof -ti ":\${port}" 2>/dev/null | sort -u || true)
  fi
  echo "\${pids}"
}

kill_port_listeners() {
  local port="\$1" sig="\${2:-TERM}" pid
  [[ -n "\${port}" ]] || return 0
  for pid in \$(pids_on_port "\${port}"); do
    [[ -n "\${pid}" ]] || continue
    kill "-\${sig}" "\${pid}" 2>/dev/null || true
  done
}

port_in_use() {
  local port="\$1"
  [[ -n "\$(pids_on_port "\${port}" | tr -d '[:space:]')" ]]
}

build_mall_binary() {
  ensure_go
  cd "\${APP_DIR}"
  mkdir -p "\${BIN_DIR}"
  local bin_path="\${BIN_DIR}/\${MALL_BIN_NAME}"
  export GO111MODULE=on
  export GOPROXY="\${GOPROXY:-https://goproxy.cn,direct}"
  echo ">>> [服务器] \${GO_BIN} build -o \${bin_path} ."
  "\${GO_BIN}" build -o "\${bin_path}" .
}

find_matching_pid() {
  local pid
  for pid_path in /proc/[0-9]*; do
    [[ -e "\${pid_path}" ]] || continue
    pid=\${pid_path#/proc/}
    [[ "\${pid}" =~ ^[0-9]+\$ ]] || continue
    pid_is_deploy_guard "\${pid}" && continue
    cmdline_matches_mode "\${pid}" || continue
    echo "\${pid}"
    return 0
  done
  return 1
}

kill_matching() {
  local sig="\${1:-TERM}" pid
  for pid_path in /proc/[0-9]*; do
    [[ -e "\${pid_path}" ]] || continue
    pid=\${pid_path#/proc/}
    [[ "\${pid}" =~ ^[0-9]+\$ ]] || continue
    pid_is_deploy_guard "\${pid}" && continue
    cmdline_matches_mode "\${pid}" || continue
    kill "-\${sig}" "\${pid}" 2>/dev/null || true
  done
}

# 启动前务必清掉所有 run_bot=true（含 go run 子进程；不限 run_conf）
proc_is_app_run_bot() {
  local pid="\$1" cmd cwd
  cmd=\$(read_proc_cmdline "\${pid}" 2>/dev/null || true)
  cwd=\$(proc_cwd "\${pid}")
  [[ -n "\${cmd}" ]] || return 1
  if [[ "\${cmd}" == *"--run_bot=false"* || "\${cmd}" == *"--run_bot=0"* ]]; then
    return 1
  fi
  if [[ "\${cmd}" == *"--run_bot=true"* || "\${cmd}" == *"--run_bot=1"* ]]; then
    if [[ "\${cwd}" == "\${APP_DIR}" ]]; then
      return 0
    fi
    if [[ "\${cmd}" == *"main.go"* || "\${cmd}" == *"\${MALL_BIN_NAME}"* || "\${cmd}" == *"arbopp"* ]]; then
      return 0
    fi
  fi
  if [[ "\${cwd}" == "\${APP_DIR}" ]]; then
    if [[ "\${cmd}" == *go-build* || "\${cmd}" == *"/exe/main"* ]]; then
      return 0
    fi
    if [[ "\${cmd}" == *"/bin/\${MALL_BIN_NAME}"* || "\${cmd}" == *"\${MALL_BIN_NAME}"* ]]; then
      [[ "\${cmd}" == *"--run_bot=true"* || "\${cmd}" == *"--run_bot=1"* ]] && return 0
    fi
  fi
  return 1
}

proc_is_app_run_user() {
  local pid="\$1" cmd cwd
  cmd=\$(read_proc_cmdline "\${pid}" 2>/dev/null || true)
  cwd=\$(proc_cwd "\${pid}")
  [[ -n "\${cmd}" ]] || return 1
  if [[ "\${cmd}" == *"--run_bot=true"* || "\${cmd}" == *"--run_bot=1"* ]]; then
    return 1
  fi
  if [[ "\${cmd}" == *"--run_bot=false"* || "\${cmd}" == *"--run_bot=0"* ]]; then
    if [[ "\${cwd}" == "\${APP_DIR}" ]]; then
      return 0
    fi
    if [[ "\${cmd}" == *"main.go"* || "\${cmd}" == *"\${MALL_BIN_NAME}"* || "\${cmd}" == *"arbopp"* ]]; then
      return 0
    fi
  fi
  if [[ "\${cwd}" == "\${APP_DIR}" ]]; then
    if [[ "\${cmd}" == *"/bin/\${MALL_BIN_NAME}"* || "\${cmd}" == *"\${MALL_BIN_NAME}"* ]]; then
      [[ "\${cmd}" == *"--run_bot=false"* || "\${cmd}" == *"--run_bot=0"* ]] && return 0
    fi
  fi
  return 1
}

kill_all_run_user_processes() {
  local sig="\${1:-TERM}" pid cmd
  echo ">>> [服务器] 清理 run_bot=false 进程（\${APP_DIR}）"
  if [[ -f "\${PID_FILE}" ]]; then
    pid=\$(tr -d '[:space:]' <"\${PID_FILE}" 2>/dev/null || true)
    if [[ -n "\${pid}" ]]; then
      kill "-\${sig}" "\${pid}" 2>/dev/null || true
    fi
    rm -f "\${PID_FILE}"
  fi
  for pid_path in /proc/[0-9]*; do
    [[ -e "\${pid_path}" ]] || continue
    pid=\${pid_path#/proc/}
    [[ "\${pid}" =~ ^[0-9]+\$ ]] || continue
    pid_is_deploy_guard "\${pid}" && continue
    proc_is_app_run_user "\${pid}" || continue
    cmd=\$(read_proc_cmdline "\${pid}" 2>/dev/null || true)
    echo ">>> [服务器] kill -\${sig} pid=\${pid} \${cmd}"
    kill "-\${sig}" "\${pid}" 2>/dev/null || true
  done
  if [[ -n "\${LISTEN_PORT}" ]]; then
    kill_port_listeners "\${LISTEN_PORT}" "\${sig}"
  fi
  return 0
}

# 116 等机器若装过 migrate_setup_116，会与 deploy 各起一套 go run，必须停掉并 disable。
stop_systemd_managed_bot() {
  local unit="prediction-arbitrage.service"
  if ! command -v systemctl >/dev/null 2>&1; then
    return 0
  fi
  if systemctl list-unit-files "\${unit}" 2>/dev/null | grep -q "\${unit}"; then
    echo ">>> [服务器] 停用 systemd bot（避免与 deploy 双开）: \${unit}"
    systemctl stop "\${unit}" 2>/dev/null || true
    systemctl disable "\${unit}" 2>/dev/null || true
  fi
}

kill_all_run_bot_processes() {
  local sig="\${1:-TERM}" pid cmd
  echo ">>> [服务器] 清理 run_bot=true 进程（\${APP_DIR}）"
  stop_systemd_managed_bot
  if [[ -f "\${PID_FILE}" ]]; then
    pid=\$(tr -d '[:space:]' <"\${PID_FILE}" 2>/dev/null || true)
    if [[ -n "\${pid}" ]]; then
      kill "-\${sig}" "\${pid}" 2>/dev/null || true
    fi
    rm -f "\${PID_FILE}"
  fi
  for pid_path in /proc/[0-9]*; do
    [[ -e "\${pid_path}" ]] || continue
    pid=\${pid_path#/proc/}
    [[ "\${pid}" =~ ^[0-9]+\$ ]] || continue
    pid_is_deploy_guard "\${pid}" && continue
    proc_is_app_run_bot "\${pid}" || continue
    cmd=\$(read_proc_cmdline "\${pid}" 2>/dev/null || true)
    case "\${cmd}" in *bash*|*sudo*|*deploy*|*sshd*) continue ;; esac
    echo ">>> [服务器] kill -\${sig} pid=\${pid} \${cmd}"
    kill "-\${sig}" "\${pid}" 2>/dev/null || true
  done
  return 0
}

stop_mall() {
  echo ">>> [服务器] 停止 arbopp/\${MODE}"
  if [[ "\${RUN_BOT}" == "true" ]]; then
    kill_all_run_bot_processes TERM || true
  else
    kill_all_run_user_processes TERM || true
  fi
  sleep 2
  if [[ "\${RUN_BOT}" == "true" ]]; then
    kill_all_run_bot_processes KILL || true
  else
    kill_all_run_user_processes KILL || true
  fi
  if [[ "\${RUN_BOT}" == "false" && -n "\${LISTEN_PORT}" ]]; then
    sleep 1
    if port_in_use "\${LISTEN_PORT}"; then
      echo "ERROR: [服务器] 端口 \${LISTEN_PORT} 仍被占用，无法启动 API：" >&2
      ss -lptn "sport = :\${LISTEN_PORT}" 2>/dev/null >&2 || lsof -i ":\${LISTEN_PORT}" 2>/dev/null >&2 || true
      echo "ERROR: 请 SSH 登录后执行: kill \$(lsof -ti:\${LISTEN_PORT}) 或改 .deploy.env 的 MALL_USER_PORT" >&2
      exit 1
    fi
    echo ">>> [服务器] 端口 \${LISTEN_PORT} 已释放"
  fi
}

mall_any_running() {
  local pid_path pid
  for pid_path in /proc/[0-9]*; do
    [[ -e "\${pid_path}" ]] || continue
    pid=\${pid_path#/proc/}
    [[ "\${pid}" =~ ^[0-9]+\$ ]] || continue
    pid_is_deploy_guard "\${pid}" && continue
    cmdline_matches_mode "\${pid}" || continue
    return 0
  done
  return 1
}

show_mall_status() {
  local found=0 pid cmd cwd
  for pid_path in /proc/[0-9]*; do
    [[ -e "\${pid_path}" ]] || continue
    pid=\${pid_path#/proc/}
    [[ "\${pid}" =~ ^[0-9]+\$ ]] || continue
    cmdline_matches_mode "\${pid}" || continue
    found=1
    cmd=\$(read_proc_cmdline "\${pid}" 2>/dev/null || true)
    cwd=\$(proc_cwd "\${pid}")
    echo ">>> RUNNING pid=\${pid} cwd=\${cwd}"
    echo ">>>   \${cmd}"
  done
  if [[ -f "\${LOG_FILE}" ]]; then
    echo ">>> 日志: \${LOG_FILE}"
  fi
  if [[ "\${found}" -eq 0 ]]; then
    echo ">>> 无匹配进程"
  fi
  if [[ -f "\${PID_FILE}" ]]; then
    local pf
    pf=\$(tr -d '[:space:]' <"\${PID_FILE}" 2>/dev/null || true)
    [[ -n "\${pf}" ]] && echo ">>> pid 文件 \${PID_FILE}: \${pf}"
  fi
  return 0
}

deploy_report_pids() {
  echo ">>> [服务器] === 部署结果（PID）==="
  show_mall_status
}

wait_for_mall() {
  local i pid wait_sec=30
  if [[ "\${PAPER_USE_GO_RUN}" == "1" ]]; then
    wait_sec=120
  fi
  echo ">>> [服务器] 等待进程就绪（最多 \${wait_sec}s）..."
  for i in \$(seq 1 "\${wait_sec}"); do
    if [[ "\${RUN_BOT}" == "true" ]]; then
      if mall_bot_ready; then
        deploy_report_pids
        return 0
      fi
    else
      pid="\$(find_matching_pid 2>/dev/null || true)"
      if [[ -n "\${pid}" ]] && kill -0 "\${pid}" 2>/dev/null && port_in_use "\${LISTEN_PORT}"; then
        show_mall_status
        return 0
      fi
    fi
    if [[ -f "\${LOG_FILE}" ]] && grep -qE 'panic:|FATAL|run_conf parameter is required| imported and not used|is not a type|build failed|cannot find package' "\${LOG_FILE}"; then
      echo "ERROR: [服务器] 启动失败，日志:" >&2
      tail -n 50 "\${LOG_FILE}" >&2
      exit 1
    fi
    sleep 1
  done
  if [[ "\${RUN_BOT}" == "true" ]]; then
    echo "ERROR: [服务器] bot 启动超时，请查看 \${LOG_FILE}（go 未安装或 go run 编译失败？）" >&2
  else
    echo "ERROR: [服务器] 启动超时（端口 \${LISTEN_PORT} 未监听？检查 conf 的 server.port）" >&2
  fi
  tail -n 40 "\${LOG_FILE}" 2>/dev/null >&2 || true
  exit 1
}

start_mall() {
  local bin_path="\${BIN_DIR}/\${MALL_BIN_NAME}"
  local node_args=()
  cd "\${APP_DIR}" || { echo "ERROR: 无法 cd \${APP_DIR}" >&2; exit 1; }
  mkdir -p "\${BIN_DIR}" "\${LOG_DIR}"
  if [[ -n "\${RUN_NODE}" ]]; then
    node_args=(--node="\${RUN_NODE}")
    export RUN_NODE="\${RUN_NODE}"
  fi
  echo ">>> [服务器] start_mall: cwd=\$(pwd) node=\${RUN_NODE:-ALL}"
  : >"\${LOG_FILE}" || { echo "ERROR: 无法写 \${LOG_FILE}" >&2; exit 1; }
  echo ">>> [服务器] 日志已清空: \${LOG_FILE}"
  export GO111MODULE=on
  export GOPROXY="\${GOPROXY:-https://goproxy.cn,direct}"
  if [[ "\${PAPER_USE_GO_RUN}" == "1" ]]; then
    ensure_go || { echo "ERROR: ensure_go 失败" >&2; exit 1; }
    echo ">>> [服务器] 启动 \${GO_BIN} run main.go --run_conf=\${RUN_CONF} --run_bot=\${RUN_BOT} \${node_args[*]}"
    nohup "\${GO_BIN}" run main.go --run_conf="\${RUN_CONF}" --run_bot="\${RUN_BOT}" "\${node_args[@]}" >>"\${LOG_FILE}" 2>&1 &
    echo ">>> [服务器] nohup 父进程 PID=\$!"
  else
    [[ -x "\${bin_path}" ]] || build_mall_binary
    echo ">>> [服务器] 启动 \${bin_path} --run_conf=\${RUN_CONF} --run_bot=\${RUN_BOT} \${node_args[*]}"
    nohup "\${bin_path}" --run_conf="\${RUN_CONF}" --run_bot="\${RUN_BOT}" "\${node_args[@]}" >>"\${LOG_FILE}" 2>&1 &
    echo ">>> [服务器] nohup PID=\$!"
  fi
  echo \$! >"\${PID_FILE}"
  wait_for_mall
}

case "\${ACTION}" in
  deploy)
    git_sync_branch
    if [[ "\${PAPER_USE_GO_RUN}" != "1" ]]; then
      build_mall_binary
    fi
    stop_mall
    start_mall
    deploy_report_pids
    if [[ "\${RUN_BOT}" == "true" ]] && ! mall_any_running; then
      echo "ERROR: [服务器] bot 未在运行（无匹配进程），见 \${LOG_FILE}" >&2
      tail -n 40 "\${LOG_FILE}" 2>/dev/null >&2 || true
      exit 1
    fi
    ;;
  restart)
    cd "\${APP_DIR}" && select_node_run_conf 2>/dev/null || true
    if [[ "\${PAPER_USE_GO_RUN}" != "1" ]]; then
      build_mall_binary
    fi
    stop_mall
    start_mall
    deploy_report_pids
    if [[ "\${RUN_BOT}" == "true" ]] && ! mall_any_running; then
      echo "ERROR: [服务器] bot 未在运行（无匹配进程），见 \${LOG_FILE}" >&2
      tail -n 40 "\${LOG_FILE}" 2>/dev/null >&2 || true
      exit 1
    fi
    ;;
  stop) stop_mall ;;
  status) show_mall_status ;;
  *) exit 1 ;;
esac
EOF

echo ">>> 后端 分支=${BRANCH} 动作=${ACTION} 模式=${MODE} run_conf=${RUN_CONF} go_run=${PAPER_USE_GO_RUN}"
run_ssh "mkdir -p '${APP_DIR}'"
deploy_sync_run_conf "$RUN_CONF"
if ! run_remote_bash "$REMOTE_SCRIPT_BODY"; then
  echo ">>> 远程脚本返回非 0" >&2
  echo ">>> 服务器日志: ${APP_DIR}/logs/arbopp-${MODE}-nohup.log" >&2
  echo ">>> 若上方已有 RUNNING，可: ./deploy-service.sh ${BRANCH} status" >&2
  exit 1
fi
if [[ "$ACTION" == "deploy" || "$ACTION" == "restart" ]]; then
  echo ">>> 部署成功（远端 PID 见上方 RUNNING / pid 文件 行）"
  echo ">>> 查状态: ./deploy/deploy-service.sh ${BRANCH} status"
fi
echo ">>> 后端完成"
