-- 已存在审计表的一次性迁移。历史记录自动生成描述，后续所有写入路径自动填充。
ALTER TABLE arb_binary_opportunity_blocked
  ADD COLUMN skip_order_reason_desc VARCHAR(255) GENERATED ALWAYS AS (
    CASE skip_order_reason
      WHEN 'fb_sale_check_failed' THEN 'FB 开盘状态查询失败'
      WHEN 'fb_sale_closed' THEN 'FB 已封盘'
      WHEN 'fb_order_failed_poly_not_sent' THEN 'FB 下单未成功，未继续下 POLY'
      WHEN 'fb_poly_serial_price_limit' THEN 'FB 成交价与 POLY 最新卖一相加达到串行阈值，未下 POLY'
      WHEN 'fb_poly_jump_short_window' THEN 'Poly 卖一短周期价格突变，冷却中'
      WHEN 'fb_poly_jump_long_window' THEN 'Poly 卖一长周期价格突变，冷却中'
      WHEN 'fb_poly_jump_rest_difference' THEN 'Poly REST 卖一与发现机会时价格差异过大'
      WHEN 'fb_poly_jump_warming_up' THEN 'Poly 行情历史尚未积累完整窗口'
      WHEN 'fb_poly_jump_history_overflow' THEN 'Poly 突变检测窗口内历史记录不足'
      WHEN 'fb_poly_jump_book_unavailable' THEN 'Poly 盘口不可用或行情中断'
      WHEN 'fb_poly_jump_token_missing' THEN '缺少实际买入方向的 Poly token'
      WHEN 'fb_poly_jump_invalid_config' THEN '突变风控参数无效'
      WHEN 'fb_poly_jump_unavailable' THEN '突变风控不可用'
      WHEN 'fb_poly_rest_invalid_config' THEN 'REST 复核参数无效'
      WHEN 'fb_poly_rest_unavailable' THEN 'REST 复核接口或下单标的不可用'
      WHEN 'fb_poly_rest_quote_failed' THEN 'FB 或 Poly REST 行情查询失败或超时'
      WHEN 'fb_poly_rest_invalid_quote' THEN 'REST 行情或原下单参数无效'
      WHEN 'fb_poly_rest_stale_book' THEN 'Poly REST 盘口过期'
      WHEN 'fb_poly_rest_fb_odds_changed' THEN 'FB 实时赔率低于允许下单赔率'
      WHEN 'fb_poly_rest_fb_stake_limit' THEN 'FB 实时本金限额不足或不满足最小本金'
      WHEN 'fb_poly_rest_poly_tick_changed' THEN 'Poly 实时价格精度不符合限价'
      WHEN 'fb_poly_rest_poly_min_order' THEN 'Poly 不满足最小金额或份额'
      WHEN 'fb_poly_rest_poly_price_invalid' THEN 'Poly 含滑点及签名取整后的限价无效'
      WHEN 'fb_poly_rest_poly_depth' THEN 'Poly 当前限价范围内盘口深度不足'
      WHEN 'fb_poly_rest_amount_limit' THEN '重新计算后的订单金额超过上限'
      WHEN 'fb_poly_rest_qty_limit' THEN '计划下单份额超过当前上限'
      WHEN 'fb_poly_rest_invalid_fee' THEN '复核手续费参数或预期兑付无效'
      WHEN 'fb_poly_rest_cost_limit' THEN '按实时盘口及最差可接受赔率重算后成本超限'
      ELSE CONCAT('其他下单前风控拦截：', skip_order_reason)
    END
  ) STORED COMMENT '风控拦截原因中文描述' AFTER skip_order_reason;
