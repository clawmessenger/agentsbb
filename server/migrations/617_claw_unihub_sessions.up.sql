-- UniHub 登录会话扩展：设备 accessToken（服务端加密保存，TTL <= 8 小时）、
-- 当前所选身份（付款账户）以及最近一次登录返回的可选身份列表（切换身份 UI 用）。
CREATE TABLE IF NOT EXISTS claw_unihub_sessions (
    claw_user_id      text PRIMARY KEY,
    unihub_user_id    text NOT NULL,
    account_id        text NOT NULL DEFAULT '',
    account_kind      text NOT NULL DEFAULT '',
    account_name      text NOT NULL DEFAULT '',
    accounts_json     jsonb NOT NULL DEFAULT '[]'::jsonb,
    access_token_enc  bytea,
    expires_at        timestamptz,
    updated_at        timestamptz NOT NULL DEFAULT now()
);
