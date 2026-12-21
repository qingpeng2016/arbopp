# less_one 策略脚本（整套需求，对照套利文档）

> 调度：`Entry` 调 `Scheduler`，任务名与周期在库表 `bot_schedule_config`（`module=less_one`）。

| 阶段 | 任务名 | 建议周期 | 功能 | 主要读写 |
|------|--------|----------|------|----------|
| 二 | market_sync | 5–30m | 各平台拉**体育单场**：场次写 `market`，盘口写 `market_outcome`；盘口类型由 `sync_outcome_types` 按运动分组（足球：`moneyline` / `handicap` / `total`） | `market`、`market_outcome`、`config_strategy` |
| 二 | market_map | 定时 | 重新核对全部活跃场次，跨平台匹配成功写 `map_key` 并 **`map_verified=1`**，同步子盘口 | `market`、`market_outcome` |
| 二 | orderbook_sync | 10–60s | `config_strategy.strategy_entry.watch_map_keys` 指定场次；`orderbook_fetch` 控制每批条数与批间并发（默认 Poly 500×3、Kalshi 100×3、Predict 100×1），**BatchUpsert** `market_order_book` | `market`、`market_outcome`、`market_order_book`、`config_strategy` |
| 二 | history_data_sync | 按需 | `ingest_source=pmdata`：**只看 `params`**（必填 `fixture_slug`、`utc_dates` 等）；`map_key` 留空；用 `market.slug=fixture_slug` 找平台 | 同上 + **`data_history_market_event`**（PMData 原始 WS 行：Poly book+price_change，Predict orderbook）；**`data_history_order_book`** 仍为降采样全簿（回测用） |
| 二 | synthetic_history_sync | 按需 | `ingest_source=synthetic`：**只看 `map_key`**（`v1|联赛|场次`） | `data_task`、`data_platform(synthetic)`、`data_history_order_book` |
| 二 | backtest_replay | 按需 | `backtest_task.status=pending`：按 `snapshot_at_ms` 重放 `data_history_order_book`，驱动 `yesno`+`onextwo`（不发真实单）；机会 `backtest_arb_binary_opportunity`，订单 `backtest_orders` | `backtest_task`、`data_history_order_book`、`backtest_arb_binary_opportunity`、`backtest_orders` |
| 三 | strategy_entry | 20s | `watch_map_keys` 配置 map_key（每场 Poly+Kalshi 两条 market）；`max_groups`（默认 50）按成交额取前 N 组；`ws_connect_stagger_ms`（默认 `{"min_ms":0,"max_ms":2000}`）首场建连错峰。WebSocket 比较卖一后发两笔 FAK；一腿成交会反向平掉。落库 `market_order_book`、`arb_binary_opportunity`、`arb_binary_order` | `market`、`market_outcome`、`config_strategy`、`config_strategy_threshold`、`account` |
| 五–六 | trade_execute | 事件/5s | 下单（FAK 两腿/三腿）+ **内嵌敞口处理**：部分成交/单腿失败在同一执行上下文里补腿、反向平仓、记台账，避免与另一定时任务并发改同一笔执行 | `account`、`arb_binary_opportunity`、执行/敞口表（规划） |
| — | task_alert | 1–5m | 机会、敞口、拒单率等告警 | 日志、通知 |
| — | report_daily | 1d | 机会数、成交率、滑点、复盘报表 | 各业务表 |

**合计：7 个业务任务**（无独立 `fair_price`、`risk_filter`、`exposure_manage`）。已实现：**market_sync**、**market_map**（写 `map_key`）、**strategy_entry**（5.1 二元套利、5.2 二元全覆盖检测、5.3 One-X-Two 互补套利）、**orderbook** 探针。回测优先读取 `data_history_order_book`，无数据时回退到 `market_order_book_ws`。

`market_sync` 代码目录：`application/strategy/scripts/marketsync/`（根目录编排 + 落库）、`polymarket/`、`kalshi/` 各平台拉数；一次同步写 **`market`（场次）** 与 **`market_outcome`（盘口）** 两张表。

### market_map 规则（自动）

1. 扫描全部 `status=ACTIVE` 的场次，包括已核对的场次。
2. 按 `category + sub_category + competition_en` 分组；FB 联赛名称由 `market_category.config_json.league_aliases` 统一。
3. 非 FB 平台沿用场次 slug、队名及开赛时间匹配；FB 在相同联赛内核对两支球队和开赛时间（误差最多 5 分钟），完整队名别名限定在已核对的联赛内。
4. 每个场次组至少两个平台、每个平台最多一条场次，且同一 `map_key` 只能属于一个场次组。存在歧义时跳过匹配。
5. 生成父场次 `v1|{联赛}|{场次slug}` 映射，同一事务内写 `market.map_key`、`map_verified=1` 及全部子盘口的 `market_outcome.map_key`。后续同步的盘口继承父场次当前的映射。
6. 重核时解除冲突或失效的活跃映射，保留另一平台已经结束的单场历史映射。已核对的有效场次也检查并修复子盘口。

### 空库重建（含配置）

库被删或新环境时，在仓库根目录：

```bash
export MYSQL_HOST=... MYSQL_USER=... MYSQL_PWD=...
./docs/sql/rebuild_database.sh your_database_name
```

或分步执行：

1. `docs/sql/rebuild_database_full.sql` — 表结构 + 阈值 + platform/bot/data 种子  
2. `docs/sql/config_market_category_install.sql` — **market_sync 联赛 JSON**（必跑）  
3. `docs/sql/config_strategy_fee.sql` — **手续费**（`config_strategy_fee`：Poly 0.05 / Kalshi 0.07 各运动）  
4. `docs/sql/predict_market_sync.sql` — Predict 平台 + **PREDICT 手续费 0.02** 占位（可选）

然后：`account` 凭据、`platform`（PREDICT 改 ACTIVE）→ **market_sync** → **market_map** → **strategy_entry**。
