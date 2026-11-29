-- 业务库地址改由各节点 conf/db.host 配置，移除 node_config 主库标记列
SET NAMES utf8mb4;

ALTER TABLE `node_config` DROP COLUMN `is_mysql_primary`;
ALTER TABLE `node_config` DROP COLUMN `shared_mysql_host`;