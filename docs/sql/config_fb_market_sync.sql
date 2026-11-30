-- FB market_sync 示例。使用已存在的 platform.slug='FB' 记录，不写入玩家 Token。
-- 老配置可以保留 market_api_base_url 为完整 getProdFbToken 地址，再把经过渠道确认的
-- APP API 基址写入 extra_config.app_api_base_url。生产环境以渠道确认为准。
--
-- UPDATE platform
-- SET platform_type = 'ODDS', quote_style = 'DECIMAL_ODDS',
--     extra_config = JSON_SET(COALESCE(NULLIF(extra_config, ''), '{}'), '$.app_api_base_url', 'https://<渠道确认的APP域名>')
-- WHERE slug = 'FB';
--
-- 新配置可以用 market_api_base_url 存 APP API 基址，extra_config.token_url 存完整取 Token URL。
-- 改 platform 后重启服务，platform catalog 在启动时读取。
-- sport_id=1 为足球。match_types 中 1=滚球、3=今日、4=早盘。
-- 可在 config_json 的 items 中配置 FB league_id、name、name_en 来限制范围。

INSERT INTO market_category
  (sport_cn, sub_category, platform, concurrency, config_json, outcome_types_json, sort_no, is_enabled)
VALUES
  ('足球', 'Football', 'FB', 2, '{"sport_id":1,"match_types":[1,3,4]}', '[]', 1, 1)
ON DUPLICATE KEY UPDATE id = id;
