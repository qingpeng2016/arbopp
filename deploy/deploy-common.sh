# shellcheck shell=bash
# 本机只做 SSH 跳板；git / build / 启停均在服务器 MALL_APP_DIR 执行。
# SSH：SSH_KEY 密钥登录；否则 sshpass / expect 密码登录

# 按节点选 SSH 目标与 main --node（POLY|PRED|SXBET|ALL）
deploy_apply_node_host() {
  local raw="${1:-}"
  raw="$(printf '%s' "$raw" | tr '[:lower:]' '[:upper:]')"
  case "$raw" in
    ""|ALL)
      RUN_NODE="ALL"
      if [[ -n "${NODE_ALL_HOST:-}" ]]; then
        SSH_HOST="$NODE_ALL_HOST"
      else
        : "${SSH_HOST:?请在 .deploy.env 设置 NODE_ALL_HOST 或 SSH_HOST}"
      fi
      ;;
    POLY)
      RUN_NODE="POLY"
      SSH_HOST="${NODE_POLY_HOST:-}"
      [[ -n "$SSH_HOST" ]] || {
        echo "ERROR: 未设置 NODE_POLY_HOST（.deploy.env）" >&2
        exit 1
      }
      ;;
    PRED)
      RUN_NODE="PRED"
      SSH_HOST="${NODE_PRED_HOST:-}"
      [[ -n "$SSH_HOST" ]] || {
        echo "ERROR: 未设置 NODE_PRED_HOST（.deploy.env）" >&2
        exit 1
      }
      ;;
    SXBET|SX)
      RUN_NODE="SXBET"
      SSH_HOST="${NODE_SXBET_HOST:-}"
      [[ -n "$SSH_HOST" ]] || {
        echo "ERROR: 未设置 NODE_SXBET_HOST（.deploy.env）" >&2
        exit 1
      }
      ;;
    *)
      echo "ERROR: 未知节点 ${raw}，可选: ALL | POLY | PRED | SXBET" >&2
      exit 1
      ;;
  esac
  echo ">>> 部署节点: ${RUN_NODE} → SSH ${SSH_USER}@${SSH_HOST}"
}

# node=ALL 时可另指定公网 IP。已知机器沿用 .deploy.env 里对应的密钥。
deploy_ssh_key_for_host() {
  local host="$1"
  local pair name value
  for pair in \
    "NODE_ALL_HOST:NODE_ALL_SSH_KEY" \
    "NODE_PRED_HOST:NODE_PRED_SSH_KEY" \
    "NODE_POLY_HOST:NODE_POLY_SSH_KEY" \
    "NODE_SXBET_HOST:NODE_SXBET_SSH_KEY"; do
    name="${pair%%:*}"
    value="${pair##*:}"
    if [[ -n "${!name:-}" && "$host" == "${!name}" && -n "${!value:-}" ]]; then
      printf '%s' "${!value}"
      return 0
    fi
  done
  return 1
}

deploy_apply_host_override() {
  [[ -n "${DEPLOY_HOST:-}" ]] || return 0
  if [[ "${RUN_NODE:-ALL}" != "ALL" ]]; then
    echo "ERROR: 部署 IP 只在 node=ALL 时使用，当前节点 ${RUN_NODE}" >&2
    exit 1
  fi
  if [[ ! "$DEPLOY_HOST" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]]; then
    echo "ERROR: 部署 IP 格式不对: ${DEPLOY_HOST}" >&2
    exit 1
  fi
  SSH_HOST="$DEPLOY_HOST"
  local key=""
  if key="$(deploy_ssh_key_for_host "$DEPLOY_HOST")"; then
    SSH_KEY="$key"
  fi
  echo ">>> 指定部署 IP: ${SSH_USER}@${SSH_HOST}"
}

# 按节点覆盖 SSH_KEY（如 AWS 爱尔兰/东京各一把 pem）
deploy_resolve_node_ssh_key() {
  local node_key=""
  case "${RUN_NODE:-ALL}" in
    ALL) node_key="${NODE_ALL_SSH_KEY:-}" ;;
    POLY) node_key="${NODE_POLY_SSH_KEY:-}" ;;
    PRED) node_key="${NODE_PRED_SSH_KEY:-}" ;;
    SXBET|SX) node_key="${NODE_SXBET_SSH_KEY:-}" ;;
  esac
  if [[ -n "$node_key" ]]; then
    SSH_KEY="$node_key"
  fi
}

deploy_build_ssh_scp_opts() {
  SSH_KEY_FILE=""
  if [[ -n "${SSH_KEY:-}" ]]; then
    SSH_KEY_FILE="${SSH_KEY/#\~/$HOME}"
    [[ -f "$SSH_KEY_FILE" ]] || {
      echo "SSH_KEY 文件不存在: ${SSH_KEY_FILE}（RUN_NODE=${RUN_NODE} SSH_KEY=${SSH_KEY}）" >&2
      exit 1
    }
  else
    : "${SSH_PASS:?请在 .deploy.env 设置 SSH_PASS，或设置 SSH_KEY / NODE_*_SSH_KEY 使用密钥登录}"
  fi

  if [[ -n "$SSH_KEY_FILE" ]]; then
    SSH_OPTS=(
      -o StrictHostKeyChecking=accept-new
      -o IdentitiesOnly=yes
      -i "$SSH_KEY_FILE"
      -p "$SSH_PORT"
    )
    SCP_OPTS=(
      -o StrictHostKeyChecking=accept-new
      -o IdentitiesOnly=yes
      -i "$SSH_KEY_FILE"
      -P "$SSH_PORT"
    )
  else
    SSH_OPTS=(
      -o StrictHostKeyChecking=accept-new
      -o PreferredAuthentications=password
      -o PubkeyAuthentication=no
      -p "$SSH_PORT"
    )
    SCP_OPTS=(
      -o StrictHostKeyChecking=accept-new
      -o PreferredAuthentications=password
      -o PubkeyAuthentication=no
      -P "$SSH_PORT"
    )
  fi
}

deploy_common_init() {
  SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
  ENV_FILE="${SCRIPT_DIR}/.deploy.env"
  REMOTE_LIB_FILE="${SCRIPT_DIR}/remote-lib.sh"

  [[ -f "$ENV_FILE" ]] || {
    echo "缺少 ${ENV_FILE}，请先: cp .deploy.env.example .deploy.env" >&2
    exit 1
  }
  [[ -f "$REMOTE_LIB_FILE" ]] || {
    echo "缺少 ${REMOTE_LIB_FILE}" >&2
    exit 1
  }

  # shellcheck source=/dev/null
  source "$ENV_FILE"

  : "${SSH_USER:?请在 .deploy.env 设置 SSH_USER}"

  SSH_PORT="${SSH_PORT:-22}"
  MALL_APP_DIR="${MALL_APP_DIR:-/www/wwwroot/arbopp}"
  MALL_USER_RUN_CONF="${MALL_USER_RUN_CONF:-test}"
  MALL_BOT_RUN_CONF="${MALL_BOT_RUN_CONF:-test}"
  MALL_USER_PORT="${MALL_USER_PORT:-8886}"
  # 1=服务器 go run main.go；0=服务器 go build 后跑 bin（deploy-service.sh 会强制为 1）
  ARBOPP_USE_GO_RUN="${ARBOPP_USE_GO_RUN:-${PAPER_USE_GO_RUN:-1}}"
  PAPER_USE_GO_RUN="$ARBOPP_USE_GO_RUN"
  ARBOPP_GO_ROOT="${ARBOPP_GO_ROOT:-${PAPER_GO_ROOT:-}}"
  PAPER_GO_ROOT="$ARBOPP_GO_ROOT"
  ARBOPP_GO_VERSION="${ARBOPP_GO_VERSION:-${PAPER_GO_VERSION:-1.23.0}}"
  PAPER_GO_VERSION="$ARBOPP_GO_VERSION"
  DEPLOY_UPLOAD_CONF="${DEPLOY_UPLOAD_CONF:-0}"
  MALL_BIN_NAME="${MALL_BIN_NAME:-arbopp}"
  GIT_FETCH_TIMEOUT="${GIT_FETCH_TIMEOUT:-120}"
  LOCAL_REPO_DIR="${LOCAL_REPO_DIR:-$(cd "$SCRIPT_DIR/.." && pwd)}"
  GIT_REPO_URL="${GIT_REPO_URL:-git@github.com:qingpeng2016/arbopp.git}"
  # SSH 为非 root 且代码目录属主 root（宝塔常见）时设为 1：远程用 sudo -i 执行 git / 启停
  REMOTE_SUDO="${REMOTE_SUDO:-0}"

  # 分布式：SSH 用公网 IP；可选每节点独立 pem（NODE_*_SSH_KEY）
  NODE_ALL_HOST="${NODE_ALL_HOST:-54.170.28.253}"
  DEPLOY_HOST="${DEPLOY_HOST:-}"
  NODE_ALL_SSH_KEY="${NODE_ALL_SSH_KEY:-}"
  NODE_POLY_HOST="${NODE_POLY_HOST:-}"
  NODE_POLY_SSH_KEY="${NODE_POLY_SSH_KEY:-}"
  NODE_PRED_HOST="${NODE_PRED_HOST:-}"
  NODE_PRED_SSH_KEY="${NODE_PRED_SSH_KEY:-}"
  NODE_SXBET_HOST="${NODE_SXBET_HOST:-}"
  NODE_SXBET_SSH_KEY="${NODE_SXBET_SSH_KEY:-}"
  DEPLOY_NODE="${DEPLOY_NODE:-}"
  RUN_NODE="${RUN_NODE:-ALL}"

  APP_DIR="$MALL_APP_DIR"
  if [[ -n "$DEPLOY_NODE" ]]; then
    deploy_apply_node_host "$DEPLOY_NODE"
  else
    RUN_NODE="ALL"
    if [[ -n "${NODE_ALL_HOST:-}" ]]; then
      SSH_HOST="$NODE_ALL_HOST"
    else
      : "${SSH_HOST:?请在 .deploy.env 设置 NODE_ALL_HOST 或 SSH_HOST，或 deploy 第三参指定 POLY/PRED/SXBET}"
    fi
  fi
  deploy_resolve_node_ssh_key
  deploy_apply_host_override
  deploy_build_ssh_scp_opts
  SSH_TARGET="${SSH_USER}@${SSH_HOST}"
}

deploy_remote_lib() {
  cat "${SCRIPT_DIR}/remote-lib.sh"
}

# 单条远程命令包一层 root（需 ubuntu 等用户 NOPASSWD sudo）
_deploy_ssh_wrap() {
  local remote_cmd="$1"
  if [[ "${REMOTE_SUDO}" == "1" ]]; then
    printf 'sudo -i bash -lc %q' "$remote_cmd"
  else
    printf '%s' "$remote_cmd"
  fi
}

# 远程执行一条 shell 命令（已拼好、由调用方转义）；第 2 参为 1 时不包 sudo（脚本体已 pipe 到 sudo -i bash）
_deploy_ssh_run() {
  local remote_cmd="$1"
  local skip_wrap="${2:-0}"
  local rc=0
  if [[ "$skip_wrap" != "1" ]]; then
    remote_cmd="$(_deploy_ssh_wrap "$remote_cmd")"
  fi

  if [[ -n "$SSH_KEY_FILE" ]]; then
    ssh "${SSH_OPTS[@]}" "$SSH_TARGET" "$remote_cmd"
    return $?
  fi

  if command -v sshpass >/dev/null 2>&1; then
    sshpass -p "$SSH_PASS" ssh "${SSH_OPTS[@]}" "$SSH_TARGET" "$remote_cmd"
    rc=$?
  elif command -v expect >/dev/null 2>&1; then
    # shellcheck disable=SC2016
    expect <<EOF
set timeout 600
log_user 1
spawn ssh -o StrictHostKeyChecking=accept-new -o PreferredAuthentications=password -o PubkeyAuthentication=no -p ${SSH_PORT} ${SSH_TARGET} "${remote_cmd}"
expect {
  -re "(?i)password:" {
    send "${SSH_PASS}\r"
    exp_continue
  }
  eof
}
set wait_result [wait]
set exit_code [lindex \$wait_result 3]
if {\$exit_code eq ""} { set exit_code 0 }
exit \$exit_code
EOF
    rc=$?
  else
    echo "未找到 sshpass 或 expect。Mac 一般自带 expect；或: brew install hudochenkov/sshpass/sshpass" >&2
    return 1
  fi
  return "$rc"
}

run_ssh() {
  local remote_cmd="$*"
  _deploy_ssh_run "$remote_cmd"
}

run_remote_bash() {
  local script_body="$1"
  echo ">>> SSH ${SSH_TARGET} — 以下在服务器 ${APP_DIR} 执行"
  local b64 one_liner
  b64=$(printf '%s' "$script_body" | base64 | tr -d '\n')
  local pipe_shell="bash"
  [[ "${REMOTE_SUDO}" == "1" ]] && pipe_shell="sudo -i bash"
  one_liner="echo ${b64} | base64 -d | ${pipe_shell}"
  local skip=0
  [[ "${REMOTE_SUDO}" == "1" ]] && skip=1
  _deploy_ssh_run "$one_liner" "$skip"
}

resolve_backend_mode() {
  local mode="$1"
  case "$mode" in
    user|api) echo "user" ;;
    bot|robot) echo "bot" ;;
    *)
      echo "ERROR: 模式只能是 user/api 或 bot/robot，当前: ${mode}" >&2
      exit 1
      ;;
  esac
}

backend_run_vars() {
  local mode="$1"
  case "$mode" in
    user|api)
      RUN_CONF="$MALL_USER_RUN_CONF"
      RUN_BOT="false"
      LISTEN_PORT="$MALL_USER_PORT"
      ;;
    bot|robot)
      RUN_CONF="$MALL_BOT_RUN_CONF"
      RUN_BOT="true"
      LISTEN_PORT=""
      ;;
  esac
}

parse_action_mode_args() {
  ACTION="${1:-deploy}"
  MODE="${2:-user}"
  case "$ACTION" in
    user|api|bot|robot)
      MODE="$ACTION"
      ACTION="deploy"
      ;;
  esac
}

# conf/<run_conf>.conf.yaml：默认随 git；local 或 DEPLOY_UPLOAD_CONF=1 时从本机上传
deploy_sync_run_conf() {
  local run_conf="${1:-}"
  [[ -n "$run_conf" ]] || return 0
  local upload=0
  if [[ "$run_conf" == "local" ]]; then
    upload=1
  elif [[ "${DEPLOY_UPLOAD_CONF}" == "1" ]]; then
    upload=1
  fi
  [[ "$upload" -eq 1 ]] || return 0
  local src="${LOCAL_REPO_DIR}/conf/${run_conf}.conf.yaml"
  local node="${DEPLOY_NODE:-}"
  if [[ -n "$node" && "$node" != "ALL" ]]; then
    local node_lc
    node_lc=$(echo "$node" | tr '[:upper:]' '[:lower:]')
    local node_src="${LOCAL_REPO_DIR}/conf/${run_conf}.${node_lc}.conf.yaml"
    if [[ -f "$node_src" ]]; then
      src="$node_src"
    fi
  fi
  [[ -f "$src" ]] || {
    echo "ERROR: 缺少 ${src}（run_conf=${run_conf} 需要本机配置文件）" >&2
    exit 1
  }
  echo ">>> [本机] 上传 $(basename "$src") → ${APP_DIR}/conf/${run_conf}.conf.yaml"
  run_ssh "mkdir -p '${APP_DIR}/conf'"
  local b64
  b64=$(base64 <"$src" | tr -d '\n')
  if [[ ${#b64} -gt 120000 ]]; then
    echo "ERROR: ${run_conf}.conf.yaml 过大，请改用 scp 手动上传" >&2
    exit 1
  fi
  run_ssh "echo '${b64}' | base64 -d > '${APP_DIR}/conf/${run_conf}.conf.yaml'"
}

deploy_sync_local_conf() {
  deploy_sync_run_conf "$@"
}
