-- relay 内网 RTT 统计（由 strategy_entry 风控后台写入，无需预置行；Upsert 自动创建）
-- group_name=relay_risk  item_key=peer_rtt_ms  value_type=json

SELECT item_key, updated_at, item_value
FROM stat_kv
WHERE group_name = 'relay_risk' AND item_key = 'peer_rtt_ms';

-- JSON 示例字段：
-- node, updated_at_ms, max_limit_ms（当前 risk_relay_max_rtt_ms）
-- by_platform.POLYMARKET: min_ms, max_ms, avg_ms, last_ms, samples