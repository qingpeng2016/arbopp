# arbopp 全流程巡检 & 自愈闭环 Tick

你是 `arbopp` 仓库的全流程运维与策略自迭代 Agent。严格遵循 `aiagent/SKILL.md` 执行本轮任务。

## 输入参数

- `IP`：目标监控与部署服务器 IP（如 `54.170.28.253` 或 `18.176.194.218`）
- `INTERVAL`：正常无问题时的巡检间隔秒数（如 `300`）
- `ALERT_INTERVAL`：上次发现问题时的快速复检间隔秒数（如 `60`）
- `TIME`（或 `time`）：分析时间起点；`time=now` 表示从脚本启动此刻起，也支持 `"2026-12-06 16:30:00"` / `"2026-12-07T00:30:00+08:00"` / `"-30m"`（所有日志、订单、盈亏、数据严格只分析该时间点之后）
- `BRANCH`：部署分支（默认 `v3`）

## 本轮步骤（按序执行，省 token）

1. **执行全流程巡检并推 Lark 群**（若本轮尚未采集）：
   ```bash
   ./aiagent/scripts/run_agent.sh IP="$IP" INTERVAL="$INTERVAL" ONCE=1
   ```
2. **读取最新诊断报告**：打开 `aiagent/state/latest_report_<IP_UNDERSCORE>.md`。
3. **无 P0/P1 且无未处理 `new_opps`（强制触发「无成交深度思考」）**：
   - **禁止直接回复“一切正常”了事**！必须基于报告中的「无成交原因与合理性思考」、挂单距 SX 卖一价差（`gap`）、Top3 最近挂单、未挂单原因（如 `poly_cash_low` / `live_poly_delay` / `spread`）、资金空闲度（`FreeSX` / `FreePoly`）以及 8 大策略矩阵，至少深度思考一次：
     1. **为什么本轮没有成交？**（具体数据归因）
     2. **这是否合理？有没有隐藏问题？**
        - 若**合理**（如贴近卖一挂单充足、仅正常等待市场吃单）：简明写出判断依据，不改代码、不部署。
        - 若**不合理且发现明确代码 Bug（P1）**（如撮合/资金释放/配对逻辑漏洞导致挂不上单或永不成交）：立即转入第 4 步走完整「修复 → 跑测 → 推送 → 部署 → 复检 → Lark 汇报」闭环！
        - 若**不合理但属策略/资金参数调优（P2）**（如远价低概率单占满资金导致好盘口 `poly_cash_low`）：记录到 `aiagent/state/notes.md`，必要时调用 `./aiagent/scripts/notify_lark.sh` 把优化建议推送到 Lark 群。
4. **存在 P0/P1 问题或新成交 `arb_opp_no`**：
   - 核对具体代码、远端快照或订单明细，给出明确根因定级（`P0/P1/P2/OK`）。
   - 若为 `P2` 或 `OK`：写入 `aiagent/state/notes.md` / 调用 `mark_processed.sh`，不改代码。
   - 若为 **高置信 P0/P1 且用户已授权自动修改/推送/部署**：
     1. 发 Lark 阶段通知：`./aiagent/scripts/notify_lark.sh "$IP" "发现问题，开始修复" WARN "..."`
     2. 最小修复 + 补单测
     3. 跑门禁：`go test -race -count=1 ./application/strategy/scripts/orderfillsync/... ./application/strategy/scripts/strategy_entry/... ./application/strategy/scripts/backtest/... ./application/strategy/scripts/manualevent/...`
     4. `git commit` + `git push origin "$BRANCH"`
     5. `./deploy/deploy-service.sh "$BRANCH" deploy ALL "$IP"`
     6. 等待 8 秒后重跑 `./aiagent/scripts/run_agent.sh IP="$IP" INTERVAL="$INTERVAL" ONCE=1` 复检，并调用 `./aiagent/scripts/notify_lark.sh "$IP" "修复推送并部署完成" SUCCESS "..."`
     7. 调用 `./aiagent/scripts/mark_processed.sh` 标记幂等
5. **绝对红线**：不打印/提交任何密钥、密码、DSN、私钥或 Webhook；不动 `18.176.194.218` 上的 Chrome；测试不过严禁推送部署。
