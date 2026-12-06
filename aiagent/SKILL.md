---
name: arbopp-full-ops-self-iterate
description: >-
  Full-system monitoring & self-healing agent for arbopp (all scripts, bots,
  strategies, MySQL, WS, runtime snapshot). Monitors target server IP at
  configurable INTERVAL seconds, sends full-flow reports to Lark, audits issues
  and new fills, fixes high-confidence bugs, tests with -race, commits, pushes,
  deploys to target IP, notifies Lark, and repeats.
---

# arbopp 全流程监控 & 自迭代 Agent 作战手册

路径：仓库根目录 `aiagent/`。每次巡检 / 唤醒 tick **先读本文件**，再读 `prompts/loop_tick.md` 与对应 IP 的最新报告 `aiagent/state/latest_report_<IP_UNDERSCORE>.md`。

## 目标闭环

```text
定时全流程巡检(IP + INTERVAL秒)
  ├─ 远端 SSH 采集：主机负载/内存/磁盘 + 所有在跑脚本/进程 + 日志异常 + maker_arb 全内存快照
  ├─ 全库数据分析：bot_schedule_config + config_strategy_marker + orders + maker_arb_profit + market_order_book_ws + market
  ├─ 自动诊断定级：P0 / P1 / P2 / OK
  ├─ 全流程实时推送 Lark 群（aiagent/.env 中 LARK_WEBHOOK_URL）
  └─ 若触发 P0/P1 或新成交 → 深度根因分析 → 修改代码 → go test -race & go build → git commit & push → deploy 目标 IP → 发 Lark 闭环汇报 → 复检 → 下一轮循环
```

无问题且无新成交时：**不改代码、不部署**，静候下一轮巡检。

## 授权门禁与安全红线

| 动作 | 策略 |
|------|------|
| 读库 / 只读 SSH 采集 / 读代码 / 跑测 / 发巡检 Lark | 允许 |
| 修改业务代码（`maker_arb` / `strategy_entry` / `orderfillsync` 等） | 仅高置信 P0/P1 Bug（有数据证据或单测复现） |
| `git commit && git push origin <BRANCH>` | 需用户在启动指令中明确授权，且必须先通过 `go test -race` 与 `go build` |
| `./deploy/deploy-service.sh <BRANCH> deploy ALL <IP>` | 需用户在启动指令中明确授权；部署后必须立即补跑一次 `ONCE=1` 复检并发 Lark |

### 严禁红线
1. **绝不打印、落盘或发送任何密钥**（`MYSQL_DSN`、DB 密码、API Key、私钥、钱包地址、`LARK_WEBHOOK_URL`）。
2. **绝不触碰非 arbopp 进程**（尤其是 `18.176.194.218` 上的东京 Chrome 浏览器）。
3. **绝不 `git push --force`**，绝不提交 `aiagent/.env`、`deploy/.deploy.env` 或 `aiagent/state/*`。
4. **`go test -race` 未全绿，严禁 commit / push / deploy**。

## 核心脚本与文件

| 文件 | 作用 |
|------|------|
| `aiagent/.env` | 本地配置（含 `MYSQL_DSN`、`LARK_WEBHOOK_URL`，已 gitignore） |
| `aiagent/scripts/run_agent.sh` | 主入口：支持 `IP=<ip> INTERVAL=<正常秒> ALERT_INTERVAL=<异常复检秒>`（支持 `ONCE=1` / `BG=1` / `BRANCH=v3`） |
| `aiagent/scripts/collect_remote.sh` | 只读 SSH 采集目标 IP 的主机、所有在跑脚本/进程、日志报错计数、全内存快照 |
| `aiagent/scripts/inspect/main.go` | 全系统分析 + P0/P1/P2/OK 自动定级 + Lark 富文本卡片推送引擎 |
| `aiagent/scripts/notify_lark.sh` | 阶段闭环汇报脚本（开始排查 / 修复推送 / 部署完成） |
| `aiagent/scripts/mark_processed.sh` | 幂等标记已处理的 `arb_opp_no` 或问题指纹 |
| `aiagent/state/latest_report_<IP>.md` | 最新一轮紧凑 Markdown 报告（Cursor Agent 优先只读此文件，极省 token） |
| `aiagent/state/latest_report_<IP>.json` | 最新一轮完整结构化 JSON 报告 |
| `aiagent/state/notes.md` | 非阻塞 P2 优化备忘（不自动改代码） |

## 每次唤醒（Tick）标准执行流程

### 1. 快速读取本轮巡检报告 + 无成交必思考机制

- 每次巡检后先读 `aiagent/state/latest_report_<IP_UNDERSCORE>.md`。
- **【强制规则】若本轮既没有发现 `P0/P1` 异常，也没有新的成交（`new_opps == []`）**：
  - **禁止直接敷衍「一切正常」就跳过**，必须至少完成一次「**无成交原因与合理性思考**」：
    1. 检查 `无成交原因与合理性思考` 区块：在挂单数量、距 SX 卖一价差分布（`<=1%` / `1~3%` / `>3%`）、离成交最近 Top3 挂单。
    2. 检查未挂单 Top 原因与资金利用率（是否存在 `poly_cash_low` 导致高概率盘口被远价单挤占、是否 `live_poly_delay` 过多、是否 `max_poly_spread` / `target_margin` 偏严）。
    3. 检查策略矩阵（8 大策略中哪些有路由但 0 挂单，是数学无优势的合理现象，还是配对/估价逻辑存在隐性 Bug）。
    4. 检查模拟盘/实盘撮合路径（WS 公共盘口是否在持续更新、挂单是否真的可能被触发）。
  - **给出明确两段结论**：
    - **原因 + 是否合理**：若确认是市场正常等待（例如有多单贴近 SX 卖一且无阻塞），明确写清依据，不盲改代码。
    - **若发现不合理或隐性问题**：
      - 属于**明确代码 Bug（P1）**（如撮合条件写错、配对漏盘、资金释放泄漏导致死锁）→ 立即进入修复 → `go test -race` → 推送 → 部署 → 发 Lark 汇报闭环。
      - 属于**资金分配/参数结构性瓶颈（P2）**（例如远价单占满 Poly 现金导致好盘口 `poly_cash_low`）→ 写入 `aiagent/state/notes.md` 并在 Lark 群（通过 `notify_lark.sh`）提出具体可落地的优化建议。
- 若存在 `P0/P1` 或 `new_opps`：
  1. 对新成交 `arb_opp_no` 做 8 项核查：
     - 腿数与份额对齐、`strategy_mode` / `strategy_type`、`price` vs `trade_price`、`err_msg`
     - SX 与 Poly 方向是否严格互补（含 2 腿 / 3 腿路由）
     - `maker_arb_profit` 的 `cost / fee / min_profit / max_profit` 账务一致性
     - `market_order_book_ws` 盘口新鲜度、PostOnly 交叉校验、防毒流表现
     - `bot_schedule_config` 所有调度脚本是否均按间隔活跃

### 2. 定级判定

| 级别 | 定义 | 动作 |
|------|------|------|
| **P0** | 进程崩溃、WS 断流、PostOnly 越界、账本负余额、全局熔断、严重错账/裸露 | 立即修复 → 测 → 推 → 部署 → 复检 |
| **P1** | 调度脚本停摆、高频报错、单测可复现的逻辑/对冲/配对 Bug | 最小修复 → 测 → 推 → 部署 → 复检 |
| **P2** | 参数可优化、性能微调、非阻塞改进 | 写入 `aiagent/state/notes.md`，不自动改代码 |
| **OK** | 全链路健康 | `mark_processed.sh` 标记，等待下轮 |

一次 tick **最多修一类 P0/P1**，保持改动小、可回滚、单测可钉死。

### 3. 修改代码 → 验证 → 推送 → 部署 → 汇报闭环（仅 P0/P1 且已授权）

1. **阶段汇报（开始修复）**：
   ```bash
   ./aiagent/scripts/notify_lark.sh "$IP" "发现问题，开始自动修复" WARN "根因：...；计划修复：..."
   ```
2. **最小修复 + 补单测**，并运行验证门禁：
   ```bash
   go test -race -count=1 ./application/strategy/scripts/maker_arb/... ./application/strategy/scripts/orderfillsync/... ./application/strategy/scripts/strategy_entry/...
   go build ./cmd/maker_arb/...
   ```
3. **Commit & Push**（验证全绿后）：
   ```bash
   git add <具体修改文件>
   git commit -m "fix(...): <why>"
   git push origin "${BRANCH:-v3}"
   ```
4. **部署到目标服务器 `IP`**：
   ```bash
   ./deploy/deploy-service.sh "${BRANCH:-v3}" deploy ALL "$IP"
   ```
5. **部署后立即复检 + 发送 Lark 成功闭环卡片**：
   ```bash
   sleep 8
   ./aiagent/scripts/run_agent.sh IP="$IP" INTERVAL="$INTERVAL" ONCE=1
   ./aiagent/scripts/notify_lark.sh "$IP" "修复推送并部署完成" SUCCESS "Commit: $(git rev-parse --short HEAD)\n修复内容: ...\n验证: go test -race 全绿\n已部署至 $IP 并完成复检"
   ```
6. **幂等标记**：
   ```bash
   ./aiagent/scripts/mark_processed.sh "<arb_opp_no或问题指纹>" "<P0|P1|OK>" "<一句话摘要>"
   ```

## Cursor 内启动全自动闭环的方法

用户只需在 Cursor 对话里运行 `/loop`（或发送启动指令）：

```text
/loop 5m 读取 aiagent/SKILL.md 和 aiagent/prompts/loop_tick.md，执行一次全流程巡检（IP=54.170.28.253 INTERVAL=300）：先运行 ./aiagent/scripts/run_agent.sh IP=54.170.28.253 INTERVAL=300 ONCE=1 发送全流程报告到 Lark 群；若发现 P0/P1 问题或新成交单，立即深度分析、修改代码、跑 go test -race、git commit && git push origin v3、部署 ./deploy/deploy-service.sh v3 deploy ALL 54.170.28.253 并复检汇报 Lark 群；无问题则简洁汇报并等待下一轮。
```
