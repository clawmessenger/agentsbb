-- 回滚每个 agent 的工作目录配置：只删列，不做反向 backfill（默认空串随列消失）。
-- 回滚顺序必须是先回滚代码、再 down 迁移，否则旧代码读不到列会报 SQL 错误。

ALTER TABLE rongcloud_node
  DROP COLUMN IF EXISTS work_dir;
