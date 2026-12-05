---
name: maker-arb-self-iterate
description: >-
  Monitor maker_arb orders in MySQL, audit fills against WS/config/code, fix
  high-confidence bugs, test, commit, deploy v3 ALL, then wait for the next fill.
  Use when user starts aiagent loop / maker_arb 自迭代.
---

# maker_arb 自迭代作战手册

路径：仓库根目录 `aiagent/`。每次 loop tick **先读本文件**，再读 `prompts/loop_tick.md`。

## 目标

闭环：

`新套利订单 → 全库+代码审计 →（可选）改代码 → test → commit → deploy ALL → 继续监控`

无问题时：**不改代码、不部署**，只标记已处理并等待下一笔成交。

## 授权门禁

启动前用户必须明确授权范围。默认假设：

| 动作 | 默认 |
|------|------|
| 读库 / 读代码 / 跑测 | 允许 |
| 改 `application/strategy/scripts/maker_arb/**` | 仅高置信 bug |
| `git commit` | 需用户说过「允许自动 commit」 |
| `./deploy/deploy-service.sh v3 deploy ALL` | 需用户说过「允许自动 deploy」 |

未授权的动作：**做完分析后停下请示**，不要自行 commit/deploy。

## Token 省着用（软约束）

Cursor 账单%无法自动读，不做硬停门禁。每拍自行节制：

- 无新 `arb_opp`：**零工具**，只回「无新成交，继续等待」
- 有新单：优先 `snapshot.go`；不要整表 dump / 大段 SQL / 贴原始 JSON
- 一次 tick 最多审 **1** 个未处理 opp；代码只开相关文件
- 回复 ≤5 句；空心跳勿 1m 空转（15–30m 兜底即可）

## 环境

- 工作目录：仓库根 `arbopp`
- 分支：`v3`（deploy 脚本参数）
- DB：`aiagent/.env` 里的 `MYSQL_DSN`（参考 `config.example.env`）
- Go：与仓库一致的 toolchain（可用 `GOMODCACHE` + toolchain 路径）
- 部署：`./deploy/deploy-service.sh v3 deploy ALL`

## 哨兵与状态

| 文件 | 用途 |
|------|------|
| `scripts/watch_orders.sh` | 轮询新 `arb_opp_no`，打印 `AGENT_LOOP_WAKE_maker_arb` |
| `state/last_order_id` | 已看到的最大 orders.id |
| `state/processed_opps.jsonl` | 已完整处理过的 arb_opp（幂等） |
| `state/notes.md` | 非阻塞优化备忘（不自动改代码） |
| `state/watch.pid` | 哨兵 PID |

**幂等**：若 `arb_opp_no` 已在 `processed_opps.jsonl`，tick 内只刷新笔记，不重复改代码/部署。

## 每个 tick 步骤

### 0. 读状态

```bash
test -f aiagent/.env || { echo "missing aiagent/.env"; exit 1; }
# 仅当哨兵带来新 opp、或尚无基线时才跑 snapshot；空心跳勿跑
go run ./aiagent/scripts/snapshot.go
```

确认是否有 **未处理** 的新 `arb_opp_no`。没有 → 结束本 tick（等哨兵）。

### 1. 审计清单（必须查）

对每个新 `arb_opp_no`：

1. **订单腿**：`orders` 两腿是否齐全、`is_sim`、份额是否对齐、`status`
2. **方向**：SX YES/NO 与 Poly YES/NO 是否互补（对照 `market_outcome` token）
3. **PnL**：`sx_cost + poly_cost + fees` vs 兑付份额；边是否合理
4. **WS**：`market_order_book_ws` 成交前后 ±2min 顶层价；是否 PostOnly 会交叉
5. **配置**：`config_strategy_marker` margin / shares / exposure / sim 开关
6. **代码**：对应路径 `pricing.go` / `engine.go` / `hedger.go` / `runner.go`
7. **实盘差异**：sim 是否消耗深度、PostOnly、敞口限额、心跳、FAK 滑点
8. **耗时/架构**：热路径是否同步阻塞、是否同秒连打

### 2. 判定

| 级别 | 定义 | 动作 |
|------|------|------|
| P0 | 实盘会错账/拒单/连环爆单，有数据证据 | 改代码 |
| P1 | 明显 bug，单测可钉 | 改代码 |
| P2 | 优化/风格/可能更好 | 只写 `state/notes.md` |
| OK | 逻辑与数据一致 | `mark_processed`，不改 |

一次 tick **最多修一类 P0/P1**，避免大爆炸 PR。

### 3. 改代码（仅 P0/P1）

- 范围尽量限制在 `application/strategy/scripts/maker_arb/`
- 补/改单测覆盖复现
- 禁止无关重构

### 4. 验证

```bash
go test -race -count=1 ./application/strategy/scripts/maker_arb/...
```

失败 → **禁止 commit/deploy**，修复或回滚本地改动并报告。

### 5. Commit（若已授权）

遵循仓库 commit 规则：heredoc message、不amend 乱推、不提交 `.env`/密钥。

消息聚焦 why，例如：`fix maker_arb post-only cross so sim fills match live rejects`

### 6. Deploy（若已授权）

```bash
./deploy/deploy-service.sh v3 deploy ALL
```

记录输出摘要到本 tick 回复。失败 → 报告，不要假装成功。

### 7. 收尾

```bash
./aiagent/scripts/mark_processed.sh "<arb_opp_no>" "<verdict>" "<one_line_note>"
```

回复用户要短：本 tick 处理了哪些 opp、判定、是否改代码/部署、下一笔等什么。

## 启动 loop（本地 IDE）

1. 确认 `aiagent/.env` 存在  
2. 跑一轮精简基线 tick（能省则省）  
3. 启动哨兵（background + `notify_on_output` 匹配 `^AGENT_LOOP_WAKE_maker_arb`）：

```bash
chmod +x aiagent/scripts/*.sh
nohup ./aiagent/scripts/watch_orders.sh >> aiagent/state/watch.log 2>&1 &
echo $! > aiagent/state/watch.pid
```

4. 动态心跳：无事件时 **15–30m** 兜底即可（勿 1m 空转烧 token）；有订单以哨兵为主  
5. 停止：`kill $(cat aiagent/state/watch.pid)` 且不再 arm 下一拍

## 禁止事项

- 不把 DB 密码写进 git
- 不强制 push；deploy 脚本若需远程 pull，按其现有流程
- 不在模拟盘「看起来赚」但实盘 PostOnly 会拒时当成成功而不记录
- 不自动改 `deploy/`、`conf/` 密钥、或无关模块
- 不为空心跳烧工具调用
