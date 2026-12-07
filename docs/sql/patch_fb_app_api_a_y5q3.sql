-- FB Token 会话返回的 apiServerAddress 变为 https://a.y5q3.com 时，
-- market_sync 报错: APP API address is not allowed (returned host a.y5q3.com)
-- 将渠道确认的 APP 基址加入 platform.slug='FB' 白名单后重启 prediction-arbitrage。

-- 方式 A：若新域名为唯一主域，直接改主基址
-- UPDATE platform
-- SET extra_config = JSON_SET(COALESCE(NULLIF(TRIM(extra_config), ''), '{}'),
--     '$.app_api_base_url', 'https://a.y5q3.com')
-- WHERE slug = 'FB';

-- 方式 B：在保留原有 app_api_base_urls 的同时追加（推荐，便于渠道多域轮换）
UPDATE platform
SET extra_config = JSON_SET(
    COALESCE(NULLIF(TRIM(extra_config), ''), '{}'),
    '$.app_api_base_urls',
    JSON_ARRAY_APPEND(
        COALESCE(JSON_EXTRACT(extra_config, '$.app_api_base_urls'), JSON_ARRAY()),
        '$',
        'https://a.y5q3.com'
    )
)
WHERE slug = 'FB'
  AND NOT JSON_CONTAINS(
    COALESCE(JSON_EXTRACT(extra_config, '$.app_api_base_urls'), JSON_ARRAY()),
    '"https://a.y5q3.com"',
    '$'
  );