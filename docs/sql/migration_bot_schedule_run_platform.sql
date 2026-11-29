-- bot_schedule_config：按节点控制脚本是否在本机调度（JSON 数组，如 ["POLY","PRED"]，NULL/[] 表示任意节点）
SET NAMES utf8mb4;

ALTER TABLE `bot_schedule_config`
  ADD COLUMN `run_platform` json DEFAULT NULL COMMENT '允许运行的节点列表 JSON，空表示全部' AFTER `is_primary_machine_run`;