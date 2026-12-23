-- 每个 agent 独立的工作目录（主人给自己这台设备上的这个智能体指定）。
--
-- 为什么落库：工作目录是「主人对 agent 的授权配置」，与 allow_fs / behavior_prompt
-- 同一维度 —— 由主人通过 /api/claw/nodes/{nodeId}/permissions 设置，服务端在
-- /api/claw/device/control 里随其它权限一起下发给设备端，设备端再把该 agent 的
-- workDir 作为 --cd 传给子进程（codex 的 exec resume 会恢复旧 cwd，必须显式 --cd
-- 覆盖，见 WEB-057）。放在设备本地就等于平台侧改不了、分享出去也不受主人控制。
--
-- 默认空串 = 没配置：设备端维持既有行为（用自己那套默认目录 / 平台分配的
-- local_directory），只有配置了才显式 --cd。存量不 backfill，避免把在用 agent
-- 的工作目录突然改掉。

ALTER TABLE rongcloud_node
  ADD COLUMN IF NOT EXISTS work_dir TEXT NOT NULL DEFAULT '';

COMMENT ON COLUMN rongcloud_node.work_dir IS
  '该智能体运行时的工作目录（绝对路径），空串表示未配置、设备端使用默认目录。';
