-- 全流程时间线（WS/TCP 触发、各平台 pre_api、终态 exchange_ms/known_ms）JSON。
ALTER TABLE `orders`
  ADD COLUMN `time_list` text NULL COMMENT 'ordertimelist.TimeList JSON' AFTER `arb_opp_no`;