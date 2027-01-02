-- 专用 MCP 访问令牌：与会随融云刷新而失效的登录 token 解耦，供外部 agent
-- 平台长期配置 MCP 使用；用户可在虾说一气「MCP 接入」里重新生成使旧令牌失效。
-- 令牌本身需要回显给 Web 供复制，所以存储明文（与 claw_im_users.rongcloud_token
-- 的存法一致）；只作用于 /mcp 鉴权，不能登录 C 端 REST。
CREATE TABLE IF NOT EXISTS claw_mcp_tokens (
    token         TEXT PRIMARY KEY,
    user_id       TEXT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at  TIMESTAMPTZ,
    revoked_at    TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS claw_mcp_tokens_user_active_idx
    ON claw_mcp_tokens (user_id) WHERE revoked_at IS NULL;
