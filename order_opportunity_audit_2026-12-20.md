# FB / Polymarket 实盘订单与机会拦截分析

统计截至北京时间 **2026-12-21 00:00**。数据来自 `orders`、`arb_binary_opportunity` 和 `arb_binary_opportunity_blocked`。订单按 `arb_opp_no` 合并成组，机会按策略快照计数。同场比赛的一次盘口变化可能产生多条机会快照。

## 实盘订单结果

| 统计窗口 | 订单记录 | 下单组 | 双腿成交 | 仅一腿成交 | 两腿均零成交 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 24 小时 | 40 | 20 | 1 | 0 | 19 |
| 2 小时 | 22 | 11 | 1 | 0 | 10 |

| FB 最终结果 | 24 小时 | 2 小时 | FB 订单 ID |
| --- | ---: | ---: | --- |
| 盘口已关闭 | 8 | 3 | `99`、`101`、`103`、`105`、`107`、`115`、`121`、`125` |
| `order status 2` 危险事件 | 7 | 7 | `109`、`111`、`113`、`117`、`119`、`123`、`129` |
| `sale status 0` | 3 | 0 | `91`、`93`、`97` |
| 账号已登出 | 1 | 0 | `95` |

19 组零成交的机会都记录了 `serial_execution.poly_sent=false`。对应的 19 条 POLY `ERROR` 记录是策略写入的跳过记录。危险事件的 7 条 FB 订单均有平台订单号，最终成交量为零。订单 `111` 在机会表先记录待确认，订单表同步后终态为危险事件。`sale status 0` 的 3 条记录缺少 FB 平台订单号，证据只覆盖 FB 执行路径返回的错误。

## 报价达标后被拦截的机会

| 拦截原因 | 24 小时快照 | 2 小时快照 | 含义 |
| --- | ---: | ---: | --- |
| `non_terminal_orders` | 134 | 7 | 同场保护。这个标签涵盖订单未终态、内存占位、短冷却和仍待补齐的单腿 |
| `size_check_failed` | 41 | 6 | 下单份额、金额限制或盘口深度检查失败。具体原因在机会 `ext_data.fail_reason` |
| `max_order_count_reached` | 15 | 0 | 达到当时的订单数上限，24 小时内的记录集中在同一场 |
| `fb_order_failed_poly_not_sent` | 19 | 10 | 已进入 FB 执行路径，FB 未成功，按串行策略跳过 POLY |
| **合计** | **209** | **23** | **其中发单前拦截 190 / 13 条，FB 执行阶段失败 19 / 10 条** |

最近 2 小时，主机会表和独立拦截表按原因汇总一致。另有 1 条机会记录 `ordered=true`，对应双腿成交。41 条份额检查失败中，本次逐项核对了弗赖堡这条，其余 40 条的细分失败原因未逐条核实。

相关逻辑见 [数量与金额区间](application/strategy/scripts/strategy_entry/strategy/yesno/order_amount_bounds.go#L139)、[策略拦截原因](application/strategy/scripts/strategy_entry/strategy/yesno/grab.go#L400)、[同场冷却检查](application/strategy/scripts/strategy_entry/watch.go#L217) 和 [订单保护查询](infrastructure/mysql/arb_binary_order.go#L216)。

## 弗赖堡 vs 斯图加特

两次策略快照的 FB 价格均为 `0.390625`，POLY 卖一均为 `0.53`，策略成本均为 `0.94498186`，低于入场阈值 `0.95`。

| 机会 ID | 北京时间（12 月 20 日） | POLY 卖一份额 | 结果 |
| --- | --- | ---: | --- |
| `16393` | 23:44:05.961 | 5 | `platform_depth_below_min_qty`，未发单 |
| `16394` | 23:44:05.967 | 10 | 通过数量检查并发单，订单 `127` 和 `128` 最终均为 `FILLED` |

`16393` 的 FB 报价标记为 `price_only=true`，因此参与判断的深度来自 POLY。按当时 FB 最低本金 `$2` 和价格 `0.390625`，策略要求共同下单量至少为 `2 ÷ 0.390625 = 5.12` 份。告警里的 `size_platform_min_qty=5` 是有数量的腿中最浅的卖一深度，`size_qty_low=5.12` 是合规下限，`size_qty_high≈18.88679` 是金额规则推导的上限。卖一少了 **0.12 份**，于是这次快照的计划下单量记为 `0`。6 毫秒后，同价深度升到 10 份，策略选中 10 份下单。

| 订单 | 平台 | 实际成交份额 | 成交单价 | 成交金额 |
| --- | --- | ---: | ---: | ---: |
| `127` | FB | 10 | 0.390625 | 3.90625000 |
| `128` | POLY | 10.344828 | 0.58 | 6.00000024 |

机会表记录的双腿成交测算利润为 `0.09374976`，结算结果未核对。现行数量检查只取卖一。有更深档位时，是否能在成本门槛内补足这类小缺口，要用当时的全量卖盘核算。该次拦截后，已确认发生的是同价深度增加。

## 报价时延与串行执行

- 19 组 FB 失败中，17 组由 POLY 更新触发，2 组由 FB 更新触发。触发时 FB 报价年龄中位数 `2,500 ms`，范围 `0–4,814 ms`。POLY 报价年龄中位数 `153 ms`，范围 `108–924 ms`。
- FB 报价年龄使用策略记录的本地观测时间。POLY 报价年龄覆盖盘口时间戳到触发的整段间隔。现有字段无法单独拆出 POLY WS 网络传输时间，也缺少 FB 实际封盘的时间戳，因果关系尚未确认。
- 弗赖堡成功单在触发后的同一毫秒记录 FB 请求前时间，FB 回报中的终态时间为 `+54 ms`，策略在 `+4,129 ms` 知道 FB 终态，POLY 在 `+4,384 ms` 进入下单请求，策略在 `+6,235 ms` 得到 POLY 终态。该次触发使用的 FB 报价年龄为 `3,705 ms`。
- 最近的失败样本是萨格勒布迪纳摩 vs 哈伊杜克。机会 `16395` 对应 FB `129` 和 POLY `130`。FB 报价年龄 `2,503 ms`，POLY 报价年龄 `165 ms`，触发后 `572 ms` 记录串行拦截，FB 最终为危险事件。后续两条快照 `16396` 和 `16397` 分别记录数量检查失败和同场订单保护。前一组的执行失败可以和后续入场拦截同时出现。
- 19 组串行失败的 `orders.time_list` 为空。现有机会时间只能计算触发到串行拦截的总间隔，失败单的本地处理、网络请求和平台确认耗时仍待分段核实。

本报告记录现有行为和已核对的样本。此次未修改策略、数据库配置或线上部署。

## 查询新版拦截原因

新版机会继续按 `skip_order_reason` 汇总，具体触发条件和中文说明分别保存在 `ext_data.skip_order_detail` 和 `ext_data.skip_order_reason_desc`。拦截明细表保留相同的 JSON。历史行仍可使用原有中文说明。

```sql
SELECT opportunity_id, map_key, skip_order_reason,
       ext_data->>'$.skip_order_detail' AS detail,
       COALESCE(ext_data->>'$.skip_order_reason_desc', skip_order_reason_desc) AS reason,
       ext_data->>'$.order_block_source' AS order_block_source
FROM arb_binary_opportunity_blocked
ORDER BY blocked_at_ms DESC
LIMIT 100;
```
