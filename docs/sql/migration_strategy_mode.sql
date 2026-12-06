-- 增量迁移：orders 与 maker_arb_profit 新增 strategy_mode 字段，区分执行模式（WS_TAKER / MAKER_ARB）与具体必然事件套利策略类型（strategy_type）
-- 1. orders 新增 strategy_mode 并建联合索引
ALTER TABLE `orders`
  ADD COLUMN `strategy_mode` varchar(32) NOT NULL DEFAULT 'WS_TAKER' COMMENT '执行模式：WS_TAKER|MAKER_ARB' AFTER `strategy_type`,
  ADD KEY `idx_orders_mode_strategy` (`strategy_mode`, `strategy_type`, `sent_at`);

-- 2. maker_arb_profit 新增 strategy_mode，默认 strategy_type 改为 BINARY_YES_NO
ALTER TABLE `maker_arb_profit`
  ADD COLUMN `strategy_mode` varchar(32) NOT NULL DEFAULT 'MAKER_ARB' COMMENT '执行模式：MAKER_ARB|WS_TAKER' AFTER `arb_opp_no`,
  MODIFY COLUMN `strategy_type` varchar(32) NOT NULL DEFAULT 'BINARY_YES_NO' COMMENT '必然事件套利策略常量';

-- 3. 历史数据回填：原 strategy_type='maker_arb' 拆分为 strategy_mode='MAKER_ARB' + strategy_type='BINARY_YES_NO'
UPDATE `orders`
SET `strategy_mode` = 'MAKER_ARB',
    `strategy_type` = 'BINARY_YES_NO'
WHERE `strategy_type` = 'maker_arb';

UPDATE `maker_arb_profit`
SET `strategy_mode` = 'MAKER_ARB',
    `strategy_type` = 'BINARY_YES_NO'
WHERE `strategy_type` = 'maker_arb' OR `strategy_type` = '';
