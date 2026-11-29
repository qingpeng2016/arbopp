-- 业务主库：node_config 标记主库节点 + 内网连接地址（各节点 app 读主库用 shared_mysql_host）
SET NAMES utf8mb4;

ALTER TABLE `node_config`
  ADD COLUMN `shared_mysql_host` varchar(64) NOT NULL DEFAULT '' COMMENT '业务 MySQL 内网 host（非本机主库时连此地址）' AFTER `peer_ip`,
  ADD COLUMN `is_mysql_primary` tinyint(1) NOT NULL DEFAULT 0 COMMENT '1=本机承载主库 MySQL' AFTER `shared_mysql_host`;

-- 双机私网联调：主库在爱尔兰 POLY（46.51.144.94 / 10.249.16.56）
UPDATE `node_config` SET `is_mysql_primary` = 1, `shared_mysql_host` = '10.249.16.56' WHERE `node_code` = 'POLY';
UPDATE `node_config` SET `is_mysql_primary` = 0, `shared_mysql_host` = '10.249.16.56' WHERE `node_code` = 'PRED';