-- relay：关定时全量推书、BBO 增量（代码）、风控周期与 RTT 阈值（双节点各执行一次）
UPDATE `config_strategy_threshold`
SET `config_value` = 60.00000000,
    `description` = '风控整轮周期（秒）：读阈值+PING+evaluate'
WHERE `config_key` = 'risk_relay_check_interval_sec';

UPDATE `config_strategy_threshold`
SET `config_value` = 0.00000000,
    `description` = '定时全量簿 TCP 推送间隔（秒）；0=关闭，仅 WS 增量 BBO relay'
WHERE `config_key` = 'risk_relay_book_push_interval_sec';

UPDATE `config_strategy_threshold`
SET `config_value` = 120.00000000,
    `description` = '镜像 quote 超过该时长未收到则熔断（秒）'
WHERE `config_key` = 'risk_relay_book_stale_sec';

UPDATE `config_strategy_threshold`
SET `config_value` = 600.00000000,
    `description` = '内网 PING-PONG RTT 上限（毫秒）；跨区私网 ~200ms，留 ctrl 专线余量'
WHERE `config_key` = 'risk_relay_max_rtt_ms';