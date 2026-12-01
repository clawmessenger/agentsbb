-- 绑定智能体的工作目录（每个 agent 一台本机上的 cwd，决定 workspace-write 沙箱可写范围）。
--
-- 为什么落库：web 端「权限与行为设置」面板要能主人自己维护这个路径，保存后经
-- /api/claw/device/control 下发到设备端，agent 子进程用它作为 cwd。这样 codex 的
-- `--sandbox workspace-write` 沙箱范围就跟着主人配置走，不再由设备启动目录决定。
--
-- 空串 = 没配置，设备端回退到原来的 supervisor 工作目录（不传 cwd），保持存量行为不变。
-- 不做 backfill：存量节点一律空串，避免上线后把正在跑的 agent 工作目录突然改掉。

ALTER TABLE rongcloud_node
  ADD COLUMN IF NOT EXISTS work_dir TEXT NOT NULL DEFAULT '';

COMMENT ON COLUMN rongcloud_node.work_dir IS
  '该智能体的工作目录（设备端 agent 子进程的 cwd，决定文件写入沙箱范围）；空串 = 回退到设备启动目录。';
