-- FB market_sync：降 detail 频率、保热场新鲜度。在 test/prod 业务库执行后重启 bot。
-- 依赖：market_category 已有 FB Football 行；config_strategy 表存在。

INSERT INTO config_strategy (group_name, item_key, item_value, value_type, description, sort_no, is_enabled)
VALUES
  ('market_sync', 'fb_detail_ttl_hot_sec', '90', 'DECIMAL', '已对盘/近开赛 FB 场：getMatchDetail 最短间隔（秒）', 20, 1),
  ('market_sync', 'fb_detail_ttl_cold_sec', '300', 'DECIMAL', '其他 ACTIVE FB 场：detail 最短间隔（秒）', 21, 1),
  ('market_sync', 'fb_detail_min_interval_ms', '100', 'DECIMAL', '每次 getMatchDetail 前间隔（毫秒）', 22, 1),
  ('market_sync', 'fb_cold_detail_max_per_round', '250', 'DECIMAL', '每轮非优先场 detail 上限（0=用默认 250）', 23, 1),
  ('market_sync', 'fb_pre_event_priority_minutes', '60', 'DECIMAL', '近开赛纳入优先刷新（分钟，UTC event_start_time）', 24, 1)
ON DUPLICATE KEY UPDATE
  item_value = VALUES(item_value),
  description = VALUES(description),
  is_enabled = VALUES(is_enabled);

-- 仅同步 league_aliases 中的联赛；去掉滚球 type=1，降低列表与 detail 基数。
UPDATE market_category
SET concurrency = 1,
    config_json = JSON_SET(
      JSON_SET(
        COALESCE(NULLIF(config_json, ''), '{"sport_id":1,"match_types":[3,4]}'),
        '$.match_types', CAST('[3,4]' AS JSON)
      ),
      '$.items', COALESCE(
        JSON_EXTRACT(COALESCE(NULLIF(config_json, ''), '{}'), '$.league_aliases'),
        JSON_ARRAY()
      )
    )
WHERE platform = 'FB' AND sub_category = 'Football';

-- 保持与 Poly 同轮 market_sync；靠 TTL/优先队列减 FB HTTP，不拉长全任务间隔。
-- 若需单独调慢全任务：UPDATE bot_schedule_config SET interval_seconds = 180 WHERE task_name = 'market_sync';