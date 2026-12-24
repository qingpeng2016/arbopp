-- FB market_sync 示例。使用已存在的 platform.slug='FB' 记录，不写入玩家 Token。
-- 老配置可以保留 market_api_base_url 为完整 getProdFbToken 地址，再把经过渠道确认的
-- APP API 基址写入 extra_config.app_api_base_url。生产环境以渠道确认为准。
--
-- UPDATE platform
-- SET platform_type = 'ODDS', quote_style = 'DECIMAL_ODDS',
--     extra_config = JSON_SET(COALESCE(NULLIF(extra_config, ''), '{}'), '$.app_api_base_url', 'https://<渠道确认的APP域名>')
-- WHERE slug = 'FB';
--
-- extra_config.app_api_base_urls 可追加渠道确认的 HTTPS 基址，客户端使用会话返回且匹配的地址。
-- 仅在渠道确认对应域名后执行配置示例。单地址配置仍可使用。
--
-- UPDATE platform
-- SET extra_config = JSON_SET(COALESCE(NULLIF(extra_config, ''), '{}'),
--     '$.app_api_base_urls', JSON_ARRAY('https://<渠道确认的主APP域名>', 'https://<渠道确认的备用APP域名>'))
-- WHERE slug = 'FB';
--
-- 进程复用会话，APP HTTP 401 后下轮刷新 Token。HTTP 429 遵守 Retry-After。
-- 缺少有效 Retry-After 时，从 1 分钟起退避，最长 15 分钟。Token 与 APP 分别计时。
--
-- 新配置可以用 market_api_base_url 存 APP API 基址，extra_config.token_url 存完整取 Token URL。
-- 改 platform 后重启服务，platform catalog 在启动时读取。
-- FB 策略通过 HTTP 查询已对齐的足球全场胜平负。含 FB 的组合整组模拟。
-- 默认从赛事详情读取赔率。可在 platform.extra_config.currency_id 配置 FB 币种 ID 以查询投注额限额。
-- sport_id=1 为足球。match_types 中 1=滚球、3=今日、4=早盘。
-- league_aliases 统一已核对联赛的中英文名，同时保留全量足球同步。
-- items 可选，配置后只同步所列联赛。改完本配置后依次运行 market_sync 和 market_map。
-- 部署支持 league_aliases 的版本后执行，对既有行只更新 league_aliases。
-- items 为空表示同步全部足球；重复执行时保留数据库原有 items 配置。

SET @fb_football_league_aliases = '[
  {"league_id":11062,"name":"英超","name_en":"Premier League"},
  {"league_id":11030,"name":"英冠","name_en":"EFL Championship"},
  {"league_id":11091,"name":"英甲","name_en":"League One"},
  {"league_id":11064,"name":"英乙","name_en":"League Two"},
  {"league_id":10840,"name":"英格兰足总杯","name_en":"FA Cup"},
  {"league_id":11140,"name":"欧冠","name_en":"UEFA Champions League"},
  {"league_id":20957,"name":"亚冠","name_en":"AFC Champions League Elite"},
  {"league_id":10815,"name":"西甲","name_en":"LaLiga"},
  {"league_id":11616,"name":"西乙","name_en":"LaLiga2"},
  {"league_id":10781,"name":"国王杯","name_en":"Copa del Rey"},
  {"league_id":11018,"name":"意甲","name_en":"Serie A"},
  {"league_id":11006,"name":"意乙","name_en":"Serie B"},
  {"league_id":11708,"name":"意丙","name_en":"Serie C"},
  {"league_id":11065,"name":"意大利杯","name_en":"Coppa Italia"},
  {"league_id":10807,"name":"德甲","name_en":"Bundesliga"},
  {"league_id":11460,"name":"德乙","name_en":"2. Bundesliga"},
  {"league_id":10804,"name":"德丙","name_en":"3. Liga"},
  {"league_id":10836,"name":"德国杯","name_en":"DFB-Pokal"},
  {"league_id":10983,"name":"法甲","name_en":"Ligue 1"},
  {"league_id":10392,"name":"葡超","name_en":"Primeira Liga"},
  {"league_id":10432,"name":"葡甲","name_en":"Liga Portugal 2"},
  {"league_id":10528,"name":"荷甲","name_en":"Eredivisie"},
  {"league_id":10584,"name":"荷乙","name_en":"Eerste Divisie"},
  {"league_id":10698,"name":"苏超","name_en":"Scottish Premiership"},
  {"league_id":11162,"name":"土超","name_en":"Süper Lig"},
  {"league_id":10328,"name":"乌克兰超","name_en":"Ukrainian Premier League"},
  {"league_id":11118,"name":"俄超","name_en":"Russian Premier League"},
  {"league_id":10540,"name":"波兰超","name_en":"Ekstraklasa"},
  {"league_id":10489,"name":"挪超","name_en":"Eliteserien"},
  {"league_id":10744,"name":"丹超","name_en":"Danish Superliga"},
  {"league_id":11002,"name":"捷克联赛","name_en":"Chance Liga"},
  {"league_id":11610,"name":"罗马尼亚超","name_en":"SuperLiga"},
  {"league_id":10882,"name":"保加利亚超","name_en":"efbet Liga"},
  {"league_id":10483,"name":"克罗地亚甲","name_en":"Prva Liga"},
  {"league_id":10706,"name":"J1","name_en":"J1 League"},
  {"league_id":10712,"name":"J2","name_en":"J2 League"},
  {"league_id":10640,"name":"K联赛","name_en":"K League 1"},
  {"league_id":11145,"name":"印度超","name_en":"Indian Super League"},
  {"league_id":10904,"name":"印尼联","name_en":"Indonesia Liga 1"},
  {"league_id":10406,"name":"澳超","name_en":"A-League Men"},
  {"league_id":10527,"name":"沙特联","name_en":"Saudi Pro League"},
  {"league_id":10398,"name":"阿联酋超","name_en":"UAE Pro League"},
  {"league_id":10580,"name":"巴甲","name_en":"Brasileirão Série A"},
  {"league_id":11024,"name":"美职联","name_en":"MLS"},
  {"league_id":11035,"name":"哥伦甲","name_en":"Categoría Primera A"},
  {"league_id":10674,"name":"玻利维亚甲","name_en":"Bolivian Primera División"},
  {"league_id":11112,"name":"阿根廷杯","name_en":"Copa Argentina"},
  {"league_id":11054,"name":"法国杯","name_en":"Coupe de France"},
  {"league_id":16138,"name":"西协甲","name_en":"Primera Federación"},
  {"league_id":11128,"name":"比甲","name_en":"Belgium Pro League"},
  {"league_id":11107,"name":"阿根廷全国联赛","name_en":"Primera Nacional"},
  {"league_id":11137,"name":"俱乐部友谊赛","name_en":"Club Friendlies"},
  {"league_id":11190,"name":"英格兰女足超","name_en":"Women''s Super League"},
  {"league_id":11138,"name":"埃及超","name_en":"Egyptian Premier League"},
  {"league_id":16222,"name":"英格兰女足甲级","name_en":"Women''s Super League 2"}
]';

INSERT INTO market_category
  (sport_cn, sub_category, platform, concurrency, config_json, outcome_types_json, sort_no, is_enabled)
VALUES
  ('足球', 'Football', 'FB', 1,
   JSON_SET('{"sport_id":1,"match_types":[3,4],"items":[]}',
            '$.league_aliases', CAST(@fb_football_league_aliases AS JSON)),
   '[]', 1, 1)
ON DUPLICATE KEY UPDATE
  concurrency = 1,
  config_json = JSON_SET(COALESCE(NULLIF(config_json, ''), '{"sport_id":1,"match_types":[3,4],"items":[]}'),
             '$.league_aliases', CAST(@fb_football_league_aliases AS JSON));

-- FB Basketball/NBA market_sync。FB sport_id=3，NBA league_id=11274。
-- 仅同步 NBA，包含滚球、今日和早盘，便于与 POLYMARKET NBA 场次对齐。
INSERT INTO market_category
  (sport_cn, sub_category, platform, concurrency, config_json, outcome_types_json, sort_no, is_enabled)
VALUES
  ('篮球', 'Basketball', 'FB', 2,
   '{"sport_id":3,"match_types":[1,3,4],"items":[{"league_id":11274,"name":"NBA","name_en":"NBA"}]}',
   '[]', 2, 1)
ON DUPLICATE KEY UPDATE
  concurrency = 2,
  config_json = VALUES(config_json),
  outcome_types_json = VALUES(outcome_types_json),
  sort_no = VALUES(sort_no),
  is_enabled = 1;
