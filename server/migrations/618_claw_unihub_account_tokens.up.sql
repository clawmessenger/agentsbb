-- 多身份（付款账户）设备令牌缓存：密码登录时一次性为账号的全部身份换取
-- unihub 设备令牌并加密保存（TTL ≤ 8 小时），切换身份时直接复用、一键切换，
-- 无需重新输入密码/验证码。令牌仅在服务端使用，严禁下发前端。
CREATE TABLE IF NOT EXISTS claw_unihub_account_tokens (
    claw_user_id     text NOT NULL,
    account_id       text NOT NULL,
    access_token_enc bytea NOT NULL,
    expires_at       timestamptz NOT NULL,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (claw_user_id, account_id)
);
