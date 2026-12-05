# maker_arb 自迭代 Agent

本目录是 **Cursor Agent 自迭代闭环** 的全部资产：作战手册、订单哨兵、唤醒提示词、幂等状态。

不需要另写一套独立 AI 产品；在 Cursor 会话里用 `/loop` + 本目录即可。

## 目录

```
aiagent/
├── README.md                 # 本说明
├── SKILL.md                  # Agent 作战手册（每次 tick 必读）
├── config.example.env        # 环境变量模板
├── .env                      # 本地机密（勿提交）
├── prompts/
│   └── loop_tick.md          # 唤醒后执行的提示词正文
├── scripts/
│   ├── watch_orders.sh       # 订单哨兵：新套利对 → 打印 wake 哨兵
│   ├── snapshot.go           # 拉取最近订单/配置/WS 摘要（给 Agent 用）
│   └── mark_processed.sh     # 标记已处理的 arb_opp_no（幂等）
└── state/                    # 运行时状态（勿提交）
    ├── last_order_id
    └── processed_opps.jsonl
```

## 一次性配置

```bash
cp aiagent/config.example.env aiagent/.env
# 编辑 aiagent/.env，填入 MYSQL_DSN
```

## 启动自迭代（Cursor 会话）

对 Agent 说：

> 读取 `aiagent/SKILL.md`，启动 maker_arb 自迭代 loop。  
> 允许：自动改代码、跑测、commit；部署执行 `./deploy/deploy-service.sh v3 deploy ALL`。  
> 没有问题就等下一笔成交。

Agent 会：

1. 按 `SKILL.md` 立刻跑一轮审计（或确认基线）
2. 后台启动 `scripts/watch_orders.sh`（新 `arb_opp` 才唤醒）
3. 每次唤醒执行 `prompts/loop_tick.md`
4. 有高置信 bug → 改代码 → test → commit → deploy → 继续监控
5. 无问题 → `mark_processed` → 等下一笔

停止：对 Agent 说「停止 maker_arb 自迭代」，它会杀掉哨兵 PID。

## 手动试跑哨兵

```bash
# 前台看一眼（Ctrl+C 停）
./aiagent/scripts/watch_orders.sh

# 拉一份只读快照
go run ./aiagent/scripts/snapshot.go
```

## 护栏（写死在 SKILL 里）

- 仅高置信问题才改代码（有复现数据或单测能钉死）
- `go test -race ./application/strategy/scripts/maker_arb/...` 不过 → 禁止 commit/deploy
- 同一 `arb_opp_no` / 同一问题指纹只处理一次
- 「可能优化」只记 `aiagent/state/notes.md`，不自动改
- 省 token：空心跳零工具；有单才 snapshot；回复短
