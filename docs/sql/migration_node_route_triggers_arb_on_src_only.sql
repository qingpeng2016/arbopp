-- Poly×Predict 双机：仅 PRED 发起 Fire，POLY 只 relay 推簿+HEDGE
UPDATE `node_route`
SET `route_json` = JSON_SET(
  COALESCE(`route_json`, JSON_OBJECT()),
  '$.triggers_arb_on_src_only', false
)
WHERE `src_node` = 'POLY' AND `dst_node` = 'PRED';

UPDATE `node_route`
SET `route_json` = JSON_SET(
  COALESCE(`route_json`, JSON_OBJECT()),
  '$.triggers_arb_on_src_only', true
)
WHERE `src_node` = 'PRED' AND `dst_node` = 'POLY';