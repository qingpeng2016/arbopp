-- orders：标记写单行所属策略节点（--node=POLY|PRED|…）
ALTER TABLE `orders`
  ADD COLUMN `node` varchar(16) NOT NULL DEFAULT ''
    COMMENT '写单节点，同 conf.GetRunNode()'
    AFTER `is_sim`;

ALTER TABLE `orders`
  ADD KEY `idx_orders_node` (`node`, `sent_at`);