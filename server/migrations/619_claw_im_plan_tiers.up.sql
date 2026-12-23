-- 套餐可配置项：把虾说套餐与 unihub 的 tierId 关联，并补充设备数、圆桌成员数、
-- 说明、主推与排序等运营配置。所有数值均由管理后台「系统配置 → 套餐配置」维护，
-- 保存后实时生效（quota.Resolve 每次查库，无进程内缓存）。
--
-- 取值语义与既有配额一致：-1 不限 / 0 禁止 / N 上限。

ALTER TABLE claw_im_plan
    ADD COLUMN IF NOT EXISTS tier_id TEXT,
    ADD COLUMN IF NOT EXISTS description TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS max_devices INTEGER NOT NULL DEFAULT -1,
    ADD COLUMN IF NOT EXISTS max_roundtable_members INTEGER NOT NULL DEFAULT -1,
    ADD COLUMN IF NOT EXISTS recommended BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS sort_order INTEGER NOT NULL DEFAULT 0;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'claw_im_plan_max_devices_check'
    ) THEN
        ALTER TABLE claw_im_plan
            ADD CONSTRAINT claw_im_plan_max_devices_check CHECK (max_devices >= -1);
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'claw_im_plan_max_roundtable_members_check'
    ) THEN
        ALTER TABLE claw_im_plan
            ADD CONSTRAINT claw_im_plan_max_roundtable_members_check CHECK (max_roundtable_members >= -1);
    END IF;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS claw_im_plan_tier_id_unique
    ON claw_im_plan (tier_id)
    WHERE tier_id IS NOT NULL AND tier_id <> '';

-- 默认套餐（免费版）补一句说明；数值保持原有 3/5/1，设备数与圆桌角色数默认不限（-1），
-- 避免对存量用户产生未配置前的意外限制，运营可在后台按需设置。
UPDATE claw_im_plan
SET description = '免费体验基础对话与讨论能力'
WHERE description = '' AND name = '免费版';

UPDATE claw_im_plan
SET sort_order = 0
WHERE is_default AND sort_order = 0;

-- 预置 unihub 四个付费套餐的配置行；运营可在后台继续调整说明、数值与主推。
INSERT INTO claw_im_plan (
    name, tier_id, description, discussion_limit, group_limit, chatroom_limit,
    max_devices, max_roundtable_members, recommended, sort_order, is_default, status
)
SELECT v.name, v.tier_id, v.description, v.discussion_limit, v.group_limit, v.chatroom_limit,
       v.max_devices, v.max_roundtable_members, v.recommended, v.sort_order, false, 'active'
FROM (VALUES
    ('虾说 Plus 月卡', 'plus_monthly', '适合个人开发者多设备远程对话与日常圆桌讨论，Web 与微信小程序实时三流同步', 20, 5, 1, 3, 5, false, 10),
    ('虾说 Plus 年卡', 'plus_yearly', '分 12 期按月发放 500 编排积分，高性价比常驻你的多设备 AI 圆桌与随身小程序驾驶舱', 20, 5, 1, 3, 5, false, 20),
    ('虾说 Pro 月卡', 'pro_monthly', '主推方案：解锁满配 8 角色大圆桌、10 台设备矩阵与永久历史归档，把复杂架构与技术决策彻底聊透', 100, 10, 1, 10, 8, true, 30),
    ('虾说 Pro 年卡', 'pro_yearly', '架构师与技术负责人长期主力方案，分 12 期按月发放 1,600 积分，全年满配 8 角色圆桌无限复盘', 100, 10, 1, 10, 8, false, 40)
) AS v(
    name, tier_id, description, discussion_limit, group_limit, chatroom_limit,
    max_devices, max_roundtable_members, recommended, sort_order
)
WHERE NOT EXISTS (
    SELECT 1 FROM claw_im_plan p
    WHERE p.tier_id = v.tier_id OR p.name = v.name
);
