// Package handler —— 犇马内嵌虾说面板的无缝登录（对照 AgentWiki 的 device-handoff 方案）。
//
// 流程：
//
//  1. 犇马后端用当前 UniHub 平台会话的 accessToken 调本文件 POST
//     /api/auth/unihub/seamless/device-handoff；
//  2. 本服务用 UniHub /api/device/session 校验 accessToken，按统一身份映射
//     建号/取号（与 /api/auth/benma/assert 同一个 app_id=unihub 账号），生成
//     90 秒有效的一次性 handoffCode，保存到 im_web_login_sessions（只存 sha256）；
//  3. 内嵌 webview 打开 /unihub?seamless_handoff=<code>&returnTo=/app，由
//     AgentsBB web 调 POST /api/auth/unihub/seamless/device-handoff/exchange
//     消费 handoffCode 获取登录 token，完成自动登录。
//
// 该入口只接受本机/同源后端调用；handoffCode 一次性、短过期，避免把长期
// 凭据放进 URL。
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const clawUnifiedHandoffTTL = 90 * time.Second

var clawHandoffCodePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)

func writeClawHandoffJSON(w http.ResponseWriter, status int, payload map[string]interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeClawHandoffError(w http.ResponseWriter, status int, code, message string) {
	writeClawHandoffJSON(w, status, map[string]interface{}{"status": "error", "code": code, "message": message})
}

// unihubDeviceExchangeForApp 把犇马宿主传来的 UniHub device access token 换成
// 虾说应用专属的设备 token（对齐 AgentWiki 的 exchangeBearerForThisApp）。
// 返回 exchangedToken 与上游状态码；状态码用于上层区分“凭证无效(401)”与
// “上游暂不可用(502)”。
func unihubDeviceExchangeForApp(sourceAccessToken string) (string, int, error) {
	appID, _, _ := unihubExchangeConfig()
	appID = strings.ToLower(strings.TrimSpace(appID))
	if appID == "" {
		return "", 0, errors.New("UNIHUB_APP_ID is not configured")
	}
	status, raw, err := unihubDeviceBearerPost("/api/device/exchange", sourceAccessToken, map[string]interface{}{"appId": appID})
	if err != nil {
		return "", 0, err
	}
	if status != http.StatusOK {
		return "", status, fmt.Errorf("unihub device exchange status %d", status)
	}
	var out struct {
		Status      string `json:"status"`
		AppID       string `json:"appId"`
		AccessToken string `json:"accessToken"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", status, err
	}
	if strings.TrimSpace(out.AccessToken) == "" || !strings.EqualFold(strings.TrimSpace(out.AppID), appID) {
		return "", status, fmt.Errorf("unihub device exchange invalid response (status=%s error=%s)", out.Status, out.Error)
	}
	return strings.TrimSpace(out.AccessToken), status, nil
}

// ClawUnihubDeviceHandoffStart POST /api/auth/unihub/seamless/device-handoff
//
// body: {"accessToken":"<unihub device access token>"}
// 返回顶层 JSON：{"status":"ready","handoffCode":"...","expiresIn":90}
// （与 AgentWiki 的 seamless/device-handoff 契约一致，犇马后端按顶层字段解析）。
func (h *Handler) ClawUnihubDeviceHandoffStart(w http.ResponseWriter, r *http.Request) {
	var input struct {
		AccessToken string `json:"accessToken"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&input); err != nil {
		writeClawHandoffError(w, http.StatusBadRequest, "invalid_request", "请求格式无效")
		return
	}
	accessToken := strings.TrimSpace(input.AccessToken)
	if accessToken == "" || len(accessToken) > 4096 {
		writeClawHandoffError(w, http.StatusBadRequest, "access_token_required", "缺少 UniHub 会话凭证")
		return
	}

	exchangedToken, upstreamStatus, err := unihubDeviceExchangeForApp(accessToken)
	if err != nil {
		slog.Warn("unihub handoff: device exchange failed", "error", err, "upstreamStatus", upstreamStatus)
		if upstreamStatus == http.StatusUnauthorized || upstreamStatus == http.StatusForbidden {
			writeClawHandoffError(w, http.StatusUnauthorized, "invalid_access_token", "UniHub 会话凭证无效或已过期")
			return
		}
		writeClawHandoffError(w, http.StatusBadGateway, "unihub_unavailable", "无法兑换 UniHub 会话")
		return
	}
	info, err := unihubDeviceSession(exchangedToken)
	if err != nil {
		slog.Warn("unihub handoff: device session lookup failed", "error", err)
		if strings.Contains(err.Error(), "status 401") || strings.Contains(err.Error(), "status 403") {
			writeClawHandoffError(w, http.StatusUnauthorized, "invalid_access_token", "UniHub 会话凭证无效或已过期")
			return
		}
		writeClawHandoffError(w, http.StatusBadGateway, "unihub_unavailable", "无法校验 UniHub 会话")
		return
	}

	ctx := r.Context()
	user, err := h.clawAppEnsureUser(ctx, unifiedAppID, info.UserID, "", "")
	if err != nil {
		slog.Error("unihub handoff: ensure user", "unihubUserId", info.UserID, "error", err)
		writeClawHandoffError(w, http.StatusInternalServerError, "user_init_failed", "账号初始化失败")
		return
	}
	if user.Status != "active" {
		writeClawHandoffError(w, http.StatusForbidden, "account_disabled", "账户已停用")
		return
	}

	h.recordUnihubHandoffSession(ctx, user.UserID, info, exchangedToken)

	handoffCode, err := clawNewWebLoginTicket()
	if err != nil {
		writeClawHandoffError(w, http.StatusInternalServerError, "handoff_code_failed", "创建登录交接凭证失败")
		return
	}
	expiresAt := time.Now().UTC().Add(clawUnifiedHandoffTTL)
	// 顺手清理一天前的过期票据，避免表无限增长；失败不影响本次登录。
	if _, err := h.DB.Exec(ctx,
		"DELETE FROM im_web_login_sessions WHERE expires_at < $1",
		time.Now().UTC().Add(-24*time.Hour),
	); err != nil {
		slog.Warn("unihub handoff: cleanup old tickets failed", "error", err)
	}
	if _, err := h.DB.Exec(ctx,
		"INSERT INTO im_web_login_sessions (ticket_hash, status, expires_at, user_id) VALUES ($1, 'confirmed', $2, $3)",
		clawWebLoginTicketHash(handoffCode), expiresAt, user.UserID,
	); err != nil {
		slog.Error("unihub handoff: insert ticket", "error", err)
		writeClawHandoffError(w, http.StatusInternalServerError, "handoff_store_failed", "保存登录交接凭证失败")
		return
	}

	writeClawHandoffJSON(w, http.StatusOK, map[string]interface{}{
		"status":      "ready",
		"handoffCode": handoffCode,
		"expiresIn":   int(clawUnifiedHandoffTTL / time.Second),
	})
}

// ClawUnihubDeviceHandoffExchange POST /api/auth/unihub/seamless/device-handoff/exchange
// body: {"handoffCode":"..."}；返回 AgentWiki 兼容结构：
// {"status":"issued","access_token":"...","user":{"id":"...",...}}
func (h *Handler) ClawUnihubDeviceHandoffExchange(w http.ResponseWriter, r *http.Request) {
	var input struct {
		HandoffCode string `json:"handoffCode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&input); err != nil {
		writeClawHandoffError(w, http.StatusBadRequest, "invalid_request", "请求格式无效")
		return
	}
	code := strings.TrimSpace(input.HandoffCode)
	if !clawHandoffCodePattern.MatchString(code) {
		writeClawHandoffError(w, http.StatusUnauthorized, "handoff_invalid", "登录交接凭证无效或已过期")
		return
	}

	ctx := r.Context()
	hash := clawWebLoginTicketHash(code)
	var userID string
	var expiresAt time.Time
	err := h.DB.QueryRow(ctx,
		"SELECT COALESCE(user_id, ''), expires_at FROM im_web_login_sessions WHERE ticket_hash = $1 AND status = 'confirmed'",
		hash,
	).Scan(&userID, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeClawHandoffError(w, http.StatusUnauthorized, "handoff_invalid", "登录交接凭证无效或已过期")
		return
	}
	if err != nil {
		slog.Error("unihub handoff: read ticket", "error", err)
		writeClawHandoffError(w, http.StatusInternalServerError, "handoff_read_failed", "读取登录交接凭证失败")
		return
	}
	if !expiresAt.After(time.Now()) || userID == "" {
		writeClawHandoffError(w, http.StatusUnauthorized, "handoff_expired", "登录交接凭证无效或已过期")
		return
	}

	// 先 CAS 消费，保证一张交接码最多签发一次登录态（同 web-qr exchange 的约束）。
	tag, err := h.DB.Exec(ctx,
		"UPDATE im_web_login_sessions SET status = 'consumed', consumed_at = now() "+
			"WHERE ticket_hash = $1 AND user_id = $2 AND status = 'confirmed' AND expires_at > now()",
		hash, userID,
	)
	if err != nil {
		slog.Error("unihub handoff: consume ticket", "error", err)
		writeClawHandoffError(w, http.StatusInternalServerError, "handoff_consume_failed", "登录交接失败")
		return
	}
	if tag.RowsAffected() != 1 {
		writeClawHandoffError(w, http.StatusUnauthorized, "handoff_used", "登录交接凭证已被使用或已过期")
		return
	}

	u, err := h.clawQueryUser(ctx, "user_id", userID)
	if err != nil || u.Status != "active" {
		writeClawHandoffError(w, http.StatusForbidden, "account_disabled", "用户不存在或已被禁用")
		return
	}
	user, token := h.clawUnifiedRongToken(ctx, clawAppUser{
		UserID:      u.UserID,
		Username:    u.Username,
		Nickname:    u.Nickname,
		PortraitURI: u.PortraitURI,
		Status:      u.Status,
		// 必须带上库内存量 token，否则 clawUnifiedRongToken 会重新向融云换发并
		// 覆盖 claw_im_users.rongcloud_token，导致其它已登录端（浏览器标签页 /
		// 嵌入面板）手里的 Bearer 令牌立刻失效，所有登录接口一起 401。
		RCToken: u.RCStored.String,
	})
	if token == "" {
		writeClawHandoffError(w, http.StatusInternalServerError, "im_token_failed", "登录成功，但获取IM Token失败")
		return
	}

	writeClawHandoffJSON(w, http.StatusOK, map[string]interface{}{
		"status":       "issued",
		"access_token": token,
		"user": map[string]interface{}{
			"id":          user.UserID,
			"username":    user.Username,
			"nickname":    user.Nickname,
			"portraitUri": user.PortraitURI,
		},
	})
}

// recordUnihubHandoffSession 把当前 UniHub 设备会话同步到本地账号，保持与
// 常规统一登录一致的账号资料、套餐与凭据缓存（失败只记日志，不阻断登录）。
func (h *Handler) recordUnihubHandoffSession(ctx context.Context, clawUserID string, info unihubDeviceSessionInfo, accessToken string) {
	accounts := []unihubAccount{}
	kind, name := "personal", "个人账户"
	if info.AccountID != "" {
		if prev, perr := h.loadUnihubSession(ctx, clawUserID); perr == nil && prev != nil {
			accounts = prev.Accounts
		}
		if fromStore, ok := unihubDeviceStoreAccount(accessToken); ok && fromStore.ID == info.AccountID {
			if fromStore.Kind != "" {
				kind = fromStore.Kind
			}
			if fromStore.Name != "" {
				name = fromStore.Name
			}
			accounts = mergeUnihubAccounts(accounts, fromStore)
		}
		accounts = mergeUnihubAccounts(accounts, unihubAccount{ID: info.AccountID, Kind: kind, Name: name})
	}
	if err := h.saveUnihubSession(ctx, unihubSession{
		ClawUserID: clawUserID, UnihubUserID: info.UserID,
		AccountID: info.AccountID, AccountKind: kind, AccountName: name,
		Accounts: accounts, AccessToken: accessToken, ExpiresAt: info.ExpiresAt,
	}); err != nil {
		slog.Warn("unihub handoff: save session", "userId", clawUserID, "error", err)
	}
	if info.AccountID != "" {
		if err := h.saveUnihubAccountToken(ctx, clawUserID, info.AccountID, accessToken, info.ExpiresAt); err != nil {
			slog.Warn("unihub handoff: save account token", "userId", clawUserID, "error", err)
		}
	}
	syncUnihubContacts(ctx, h, clawUserID, strings.ToLower(strings.TrimSpace(info.Email)), strings.TrimSpace(info.Phone))
	if snap, ok := unihubDeviceStoreSnapshot(accessToken); ok {
		h.syncUnifiedPlanTier(ctx, clawUserID, snap.TierID)
	}
}
