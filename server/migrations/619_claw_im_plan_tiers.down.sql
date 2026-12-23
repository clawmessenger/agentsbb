DROP INDEX IF EXISTS claw_im_plan_tier_id_unique;

ALTER TABLE claw_im_plan
    DROP COLUMN IF EXISTS sort_order,
    DROP COLUMN IF EXISTS recommended,
    DROP COLUMN IF EXISTS max_roundtable_members,
    DROP COLUMN IF EXISTS max_devices,
    DROP COLUMN IF EXISTS description,
    DROP COLUMN IF EXISTS tier_id;
