package handler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

const clawMCPTokenPrefix = "amcp_"

// clawMCPUserIDByToken resolves a /mcp Bearer token. Dedicated MCP tokens
// (claw_mcp_tokens, long-lived until rotated/revoked) take precedence; the
// legacy rongcloud login token remains accepted so already-copied prompts do
// not break immediately after deployment.
func (h *Handler) clawMCPUserIDByToken(ctx context.Context, token string) (string, error) {
	if h.DB != nil {
		var userID string
		err := h.DB.QueryRow(ctx, `
			SELECT t.user_id
			  FROM claw_mcp_tokens t
			  JOIN claw_im_users u ON u.user_id = t.user_id
			 WHERE t.token = $1 AND t.revoked_at IS NULL AND u.status = 'active'`, token,
		).Scan(&userID)
		if err == nil {
			_, _ = h.DB.Exec(ctx, `UPDATE claw_mcp_tokens SET last_used_at = now() WHERE token = $1`, token)
			return userID, nil
		}
	}
	return h.clawUserIDByToken(ctx, token)
}

func clawMCPNewToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return clawMCPTokenPrefix + hex.EncodeToString(buf), nil
}

func (h *Handler) clawMCPActiveToken(ctx context.Context, userID string) (string, time.Time, error) {
	var token string
	var createdAt time.Time
	err := h.DB.QueryRow(ctx, `
		SELECT token, created_at
		  FROM claw_mcp_tokens
		 WHERE user_id = $1 AND revoked_at IS NULL
		 ORDER BY created_at DESC
		 LIMIT 1`, userID,
	).Scan(&token, &createdAt)
	return token, createdAt, err
}

func (h *Handler) clawMCPCreateToken(ctx context.Context, userID string) (string, time.Time, error) {
	token, err := clawMCPNewToken()
	if err != nil {
		return "", time.Time{}, err
	}
	var createdAt time.Time
	err = h.DB.QueryRow(ctx, `
		INSERT INTO claw_mcp_tokens (token, user_id)
		VALUES ($1, $2)
		ON CONFLICT (user_id) WHERE revoked_at IS NULL DO NOTHING
		RETURNING created_at`, token, userID,
	).Scan(&createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return h.clawMCPActiveToken(ctx, userID)
	}
	if err != nil {
		return "", time.Time{}, err
	}
	return token, createdAt, nil
}

func (h *Handler) clawMCPEnsureToken(ctx context.Context, userID string) (string, time.Time, error) {
	if token, createdAt, err := h.clawMCPActiveToken(ctx, userID); err == nil {
		return token, createdAt, nil
	}
	return h.clawMCPCreateToken(ctx, userID)
}

// ClawMCPToken POST /api/claw/mcp/token: returns the caller's current
// dedicated MCP token, creating one on first use. Authenticated by the normal
// login Bearer token, so a leaked MCP token cannot mint more MCP tokens.
func (h *Handler) ClawMCPToken(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clawRequireClawUser(w, r)
	if !ok {
		return
	}
	if h.DB == nil {
		clawJSON(w, 503, 503, "数据库未初始化", nil)
		return
	}
	token, createdAt, err := h.clawMCPEnsureToken(r.Context(), userID)
	if err != nil {
		clawJSON(w, 500, 500, "获取 MCP 令牌失败", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	clawJSON(w, 200, 200, "ok", map[string]interface{}{
		"token":     token,
		"createdAt": createdAt.UTC().Format(time.RFC3339),
		"expiresAt": nil,
	})
}

// ClawMCPTokenRotate POST /api/claw/mcp/token/rotate: revokes all active MCP
// tokens for the caller and issues a fresh one, invalidating old prompts.
func (h *Handler) ClawMCPTokenRotate(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clawRequireClawUser(w, r)
	if !ok {
		return
	}
	if h.DB == nil {
		clawJSON(w, 503, 503, "数据库未初始化", nil)
		return
	}
	ctx := r.Context()
	if _, err := h.DB.Exec(ctx, `
		UPDATE claw_mcp_tokens SET revoked_at = now()
		 WHERE user_id = $1 AND revoked_at IS NULL`, userID); err != nil {
		clawJSON(w, 500, 500, "重置 MCP 令牌失败", nil)
		return
	}
	token, createdAt, err := h.clawMCPCreateToken(ctx, userID)
	if err != nil {
		clawJSON(w, 500, 500, "生成 MCP 令牌失败", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	clawJSON(w, 200, 200, "ok", map[string]interface{}{
		"token":     token,
		"createdAt": createdAt.UTC().Format(time.RFC3339),
		"expiresAt": nil,
	})
}
