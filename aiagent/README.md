# arbopp 全流程监控 & 自迭代 Agent (`aiagent/`)

覆盖整套 `arbopp` 系统的 **全流程巡检 → 数据分析 → Lark 群实时汇报 → 发现问题 → 修改代码 → 跑测 → 推送代码 → 部署上目标 IP 服务器 → 复检循环**。

## 目录结构

```text
aiagent/
├── README.md                      # 使用与启动指南
├── SKILL.md                       # AI Agent 作战手册（含权限门禁与安全红线）
├── config.example.env             # 环境变量模板
├── .env                           # 本地配置（含 MYSQL_DSN / LARK_WEBHOOK_URL，已 gitignore）
├── prompts/
│   └── loop_tick.md               # 每轮巡检/自愈闭环提示词
├── scripts/
│   ├── run_agent.sh               # 主启动入口（参数：IP=<ip> INTERVAL=<秒>）
│   ├── collect_remote.sh          # 只读 SSH 采集远端主机/全系统进程/日志/全内存快照
│   ├── inspect/main.go            # 全库+远端分析、P0/P1/P2/OK 定级、Lark 卡片推送
│   ├── notify_lark.sh             # 阶段汇报（开始修复 / 推送部署完成）到同一 Lark 群
│   ├── snapshot.go                # MySQL 订单与配置只读摘要
│   ├── watch_orders.sh            # 轻量订单哨兵
│   └── mark_processed.sh          # 幂等去重标记
└── state/                         # 运行态文件（已 gitignore）
    ├── latest_report_<IP>.md      # 最新全流程巡检报告（Markdown）
    ├── latest_report_<IP>.json    # 最新全流程巡检报告（JSON）
    ├── agent_<IP>.log / .pid      # 后台巡检日志与 PID
    └── notes.md                   # 非阻塞 P2 优化备忘
```

## 监控范围（每轮巡检全量覆盖）

1. **服务器主机 & 所有在跑脚本/进程（SSH 只读）**：CPU 负载、内存、磁盘、`arbopp-bot` / `arbopp-api` / `go-build` 等所有进程状态、Git 分支与 Commit、最近日志 `ERROR`/`PANIC`/`RECONNECT` 统计。
2. **`maker_arb` 全内存实时体检（零热路径耗时）**：拉取远端 `maker_arb_runtime_snapshot.json`，汇总 8 项自动自检（WS 3 路、费率缓存、盘口新鲜度、PostOnly 校验、数学不等式校验、动态账本守恒、策略覆盖率、熔断防毒流）与 8 大套利策略矩阵。
3. **数据库全系统脚本与数据**：`bot_schedule_config` 全部调度脚本活跃度、`config_strategy_marker` 策略开关、`orders` 24h 按 `strategy_mode`×`strategy_type`×`status` 分布与新成交检测、`maker_arb_profit` 盈亏汇总、`market_order_book_ws` 落库活跃度、`market` 同步鲜活度。
4. **全流程 Lark 群通知**：每轮巡检自动向 `aiagent/.env` 中的 `LARK_WEBHOOK_URL` 推送富文本卡片（🔴 P0 / 🟠 P1 / 🟡 P2 / 🟢 OK）；修复/推送/部署各阶段也同步推送到同一个群。

---

## 启动方式

### 方式一：终端一键启动全流程巡检 + Lark 群持续汇报（支持 `IP=`、`INTERVAL=`、`ALERT_INTERVAL=`、`time=`）

```bash
# 前台运行（从启动此刻开始分析；正常每 300 秒巡检，发现问题自动加速为每 60 秒复检）
./aiagent/scripts/run_agent.sh IP=54.170.28.253 INTERVAL=300 ALERT_INTERVAL=60 time=now

# 后台常驻运行（BG=1，从启动此刻锁定时间起点，关掉终端也不会停）
./aiagent/scripts/run_agent.sh IP=54.170.28.253 INTERVAL=300 ALERT_INTERVAL=60 time=now BG=1

# 指定精确起点时间（支持 UTC、带时区如 +08:00、或相对时间 -30m / -2h）
./aiagent/scripts/run_agent.sh IP=54.170.28.253 INTERVAL=300 ALERT_INTERVAL=60 TIME="2026-12-07T00:30:00+08:00" BG=1

# 先手动跑 1 轮立即看 Lark 群通知效果
./aiagent/scripts/run_agent.sh IP=54.170.28.253 INTERVAL=300 ALERT_INTERVAL=60 time=now ONCE=1

# 停止后台巡检（按 IP 对应 PID）
kill $(cat aiagent/state/agent_54_170_28_253.pid)
```

> 兼容写法：`time=now` / `TIME=now` / `SINCE=now` / `--time now` 均可；`ERR_INTERVAL=60` 等同 `ALERT_INTERVAL=60`。

### 方式二：Cursor 内启动「监控 → 发现问题 → 改代码 → 推送 → 部署 → 循环」全自动自愈 Agent

在 Cursor 对话框里直接发下面这条 `/loop` 指令（把 `5m` 和 `IP` / `INTERVAL` 按需要改即可，例如 `300s` 对应 `5m`，`180s` 对应 `3m`）：

```text
/loop 5m 读取 aiagent/SKILL.md 和 aiagent/prompts/loop_tick.md，执行全流程巡检闭环（IP=54.170.28.253 INTERVAL=300 BRANCH=v3）：运行 ./aiagent/scripts/run_agent.sh IP=54.170.28.253 INTERVAL=300 ONCE=1 将全流程信息发到 Lark 群；读 aiagent/state/latest_report_54_170_28_253.md，如有 P0/P1 问题或新成交单，授权你直接分析根因、修改代码、跑 go test -race 与 go build、git commit && git push origin v3、执行 ./deploy/deploy-service.sh v3 deploy ALL 54.170.28.253 部署上线并复检，同时把修复与部署结果推送到 Lark 群；无问题则简短汇报等待下一轮。
```

> 监控另一台服务器（如 `18.176.194.218`）只需把 `IP=18.176.194.218` 替换即可；若该机连独立数据库，在 `aiagent/.env` 增加 `MYSQL_DSN_18_176_194_218='...'` 即可自动切换。
