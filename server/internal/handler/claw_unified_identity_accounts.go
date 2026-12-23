package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
)

// ==========================================================================
// UniHub 统一账号扩展：身份（付款账户）选择 / 切换 / 邮箱手机号绑定 / 套餐
// ==========================================================================

// unihubAccount 是 unihub 的付款账户（kind: personal | enterprise），
// 也就是登录时用户要选择的「身份」。
type unihubAccount struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// unihubDeviceAuthOutcome 是 unihub native/login 或 code/verify 的 200 响应。
type unihubDeviceAuthOutcome struct {
	Status          string                `json:"status"`
	AccessToken     string                `json:"accessToken"`
	ExpiresAt       string                `json:"expiresAt"`
	AuthorizationID string                `json:"authorizationId"`
	Accounts        []unihubDeviceAccount `json:"accounts"`
	User            *struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Email string `json:"email"`
		Phone string `json:"phone"`
	} `json:"user"`
}

func parseUnihubAuthOutcome(raw []byte) (unihubDeviceAuthOutcome, error) {
	var out unihubDeviceAuthOutcome
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	return out, nil
}

// unihubDeviceLoginOutcome 用账密调 unihub 原生设备登录，返回 200 响应解析结果
// （issued 直接登录；account_required 需要前端选择身份后再调 authorize）。
func unihubDeviceLoginOutcome(appID, identifier, password string) (unihubDeviceAuthOutcome, error) {
	identifierType := "username"
	if strings.Contains(identifier, "@") {
		identifierType = "email"
	} else if len(identifier) >= 11 && strings.HasPrefix(identifier, "1") && isAllDigits(identifier) {
		identifierType = "phone"
	}
	status, raw, err := unihubDevicePost("/api/device/native/login", map[string]interface{}{
		"appId": appID, "identifierType": identifierType, "identifier": identifier, "password": password,
	})
	if err != nil {
		return unihubDeviceAuthOutcome{}, err
	}
	if status != http.StatusOK {
		return unihubDeviceAuthOutcome{}, fmt.Errorf("unihub device login status %d", status)
	}
	return parseUnihubAuthOutcome(raw)
}

// unihubDeviceGet 带可选 Device Bearer 的 GET。
func unihubDeviceGet(path, accessToken string) (int, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, unihubDeviceBase()+path, nil)
	if err != nil {
		return 0, nil, err
	}
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	resp, err := oidcHTTPClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, err
}

// unihubDeviceBearerPost 带 Device Bearer 的 POST（contact/* 与 device/checkout 等）。
func unihubDeviceBearerPost(path, accessToken string, payload map[string]interface{}) (int, []byte, error) {
	buf, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest(http.MethodPost, unihubDeviceBase()+path, bytes.NewReader(buf))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := oidcHTTPClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, err
}

// unihubSession 是本地保存的 unihub 设备会话（accessToken 库内加密）。
type unihubSession struct {
	ClawUserID   string
	UnihubUserID string
	AccountID    string
	AccountKind  string
	AccountName  string
	Accounts     []unihubAccount
	AccessToken  string
	ExpiresAt    time.Time
}

var (
	unihubBoxMu  sync.Mutex
	unihubBoxVal *secretbox.Box
)

// unihubTokenBox 复用融云凭据加密用的主密钥对设备 accessToken 做 AES-256-GCM 加密，
// 保证库中不出现明文设备令牌。
func unihubTokenBox() *secretbox.Box {
	unihubBoxMu.Lock()
	defer unihubBoxMu.Unlock()
	if unihubBoxVal != nil {
		return unihubBoxVal
	}
	key, err := secretbox.LoadKey("MULTICA_RONGCLOUD_SECRET_KEY")
	if err != nil {
		slog.Warn("unified account: secretbox key unavailable", "error", err)
		return nil
	}
	box, err := secretbox.New(key)
	if err != nil {
		slog.Warn("unified account: secretbox init failed", "error", err)
		return nil
	}
	unihubBoxVal = box
	return box
}

func (h *Handler) saveUnihubSession(ctx context.Context, s unihubSession) error {
	var enc []byte
	if s.AccessToken != "" {
		box := unihubTokenBox()
		if box == nil {
			return errors.New("unihub token box unavailable")
		}
		sealed, err := box.Seal([]byte(s.AccessToken))
		if err != nil {
			return err
		}
		enc = sealed
	}
	accounts := s.Accounts
	if accounts == nil {
		accounts = []unihubAccount{}
	}
	accountsJSON, err := json.Marshal(accounts)
	if err != nil {
		return err
	}
	_, err = h.DB.Exec(ctx, `
		INSERT INTO claw_unihub_sessions
			(claw_user_id, unihub_user_id, account_id, account_kind, account_name, accounts_json, access_token_enc, expires_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, now())
		ON CONFLICT (claw_user_id) DO UPDATE SET
			unihub_user_id = EXCLUDED.unihub_user_id,
			account_id = EXCLUDED.account_id,
			account_kind = EXCLUDED.account_kind,
			account_name = EXCLUDED.account_name,
			accounts_json = EXCLUDED.accounts_json,
			access_token_enc = EXCLUDED.access_token_enc,
			expires_at = EXCLUDED.expires_at,
			updated_at = now()`,
		s.ClawUserID, s.UnihubUserID, s.AccountID, s.AccountKind, s.AccountName, string(accountsJSON), enc, s.ExpiresAt)
	return err
}

func (h *Handler) loadUnihubSession(ctx context.Context, clawUserID string) (*unihubSession, error) {
	var s unihubSession
	var accountsRaw string
	var enc []byte
	err := h.DB.QueryRow(ctx, `
		SELECT unihub_user_id, account_id, account_kind, account_name,
		       COALESCE(accounts_json::text, '[]'), access_token_enc,
		       COALESCE(expires_at, to_timestamp(0))
		  FROM claw_unihub_sessions WHERE claw_user_id = $1`, clawUserID).
		Scan(&s.UnihubUserID, &s.AccountID, &s.AccountKind, &s.AccountName, &accountsRaw, &enc, &s.ExpiresAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	s.ClawUserID = clawUserID
	_ = json.Unmarshal([]byte(accountsRaw), &s.Accounts)
	if len(enc) > 0 {
		if box := unihubTokenBox(); box != nil {
			if raw, err := box.Open(enc); err == nil {
				s.AccessToken = string(raw)
			}
		}
	}
	return &s, nil
}

type unihubDeviceSessionInfo struct {
	UserID    string
	AccountID string
	Email     string
	Phone     string
	ExpiresAt time.Time
}

// unihubDeviceSession 用设备 Bearer 查当前会话：用户、当前付款账户与到期时间。
func unihubDeviceSession(accessToken string) (unihubDeviceSessionInfo, error) {
	status, raw, err := unihubDeviceGet("/api/device/session", accessToken)
	if err != nil {
		return unihubDeviceSessionInfo{}, err
	}
	if status != http.StatusOK {
		return unihubDeviceSessionInfo{}, fmt.Errorf("unihub device session status %d", status)
	}
	var out struct {
		User struct {
			ID    string `json:"id"`
			Email string `json:"email"`
			Phone string `json:"phone"`
		} `json:"user"`
		AccountID string `json:"accountId"`
		ExpiresAt string `json:"expiresAt"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return unihubDeviceSessionInfo{}, err
	}
	if out.User.ID == "" {
		return unihubDeviceSessionInfo{}, errors.New("unihub device session missing user id")
	}
	exp := time.Now().Add(8 * time.Hour)
	if t, err := time.Parse(time.RFC3339, out.ExpiresAt); err == nil {
		exp = t
	}
	return unihubDeviceSessionInfo{
		UserID: out.User.ID, AccountID: out.AccountID,
		Email: out.User.Email, Phone: out.User.Phone, ExpiresAt: exp,
	}, nil
}

// unihubDeviceStoreAccount 从 device store 取当前付款账户的 kind/name（best-effort）。
func unihubDeviceStoreAccount(accessToken string) (unihubAccount, bool) {
	status, raw, err := unihubDeviceGet("/api/device/store", accessToken)
	if err != nil || status != http.StatusOK {
		return unihubAccount{}, false
	}
	var out struct {
		Account unihubAccount `json:"account"`
	}
	if json.Unmarshal(raw, &out) != nil || out.Account.ID == "" {
		return unihubAccount{}, false
	}
	return out.Account, true
}

func normalizeUnihubAccounts(in []unihubDeviceAccount) []unihubAccount {
	out := make([]unihubAccount, 0, len(in))
	seen := map[string]bool{}
	for _, a := range in {
		id := strings.TrimSpace(a.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, unihubAccount{ID: id, Kind: a.Kind, Name: a.Name})
	}
	return out
}

func normalizeAccountList(in []unihubAccount) []unihubAccount {
	out := make([]unihubAccount, 0, len(in))
	seen := map[string]bool{}
	for _, a := range in {
		if a.ID == "" || seen[a.ID] {
			continue
		}
		seen[a.ID] = true
		out = append(out, a)
	}
	return out
}

func mergeUnihubAccounts(accounts []unihubAccount, add unihubAccount) []unihubAccount {
	if add.ID == "" {
		return accounts
	}
	out := make([]unihubAccount, 0, len(accounts)+1)
	replaced := false
	for _, a := range accounts {
		if a.ID == add.ID {
			out = append(out, add)
			replaced = true
			continue
		}
		out = append(out, a)
	}
	if !replaced {
		out = append(out, add)
	}
	return out
}

// ---- 多身份设备令牌缓存（一键切换身份） -------------------------------------
//
// unihub Device API 没有"切换付款账户"接口：设备令牌与账户绑定，换账户必须
// 重新拿一次 authorize。为了做到点击即切、不让用户重新登录，密码登录时由
// 服务端用同一账密为账号的全部身份分别换取设备令牌（加密存 DB，TTL ≤ 8h）；
// 切换时直接复用对应身份的令牌，无需密码/验证码。

type unifiedPendingLogin struct {
	Accounts  []unihubAccount
	Tokens    map[string]string
	ExpiresAt time.Time
}

var (
	unifiedPendingMu  sync.Mutex
	unifiedPendingMap = map[string]unifiedPendingLogin{}
)

func putUnifiedPendingLogin(accounts []unihubAccount, tokens map[string]string) (string, error) {
	id, err := unifiedRandomURLSafe(24)
	if err != nil {
		return "", err
	}
	now := time.Now()
	unifiedPendingMu.Lock()
	defer unifiedPendingMu.Unlock()
	for k, v := range unifiedPendingMap {
		if now.After(v.ExpiresAt) {
			delete(unifiedPendingMap, k)
		}
	}
	unifiedPendingMap[id] = unifiedPendingLogin{Accounts: accounts, Tokens: tokens, ExpiresAt: now.Add(10 * time.Minute)}
	return id, nil
}

func takeUnifiedPendingLogin(id string) (unifiedPendingLogin, bool) {
	unifiedPendingMu.Lock()
	defer unifiedPendingMu.Unlock()
	p, ok := unifiedPendingMap[id]
	if !ok {
		return unifiedPendingLogin{}, false
	}
	delete(unifiedPendingMap, id)
	if time.Now().After(p.ExpiresAt) {
		return unifiedPendingLogin{}, false
	}
	return p, true
}

// peekUnifiedPendingLogin 只读待确认登录，不消费；配合 deleteUnifiedPendingLogin
// 在 completeUnifiedDeviceLogin 成功后才删除，让登录失败（如换 userId 重试、
// 融云瞬时失败）时用户还能用同一 authorizationId 重试或切换另一个身份。
func peekUnifiedPendingLogin(id string) (unifiedPendingLogin, bool) {
	unifiedPendingMu.Lock()
	defer unifiedPendingMu.Unlock()
	p, ok := unifiedPendingMap[id]
	if !ok {
		return unifiedPendingLogin{}, false
	}
	if time.Now().After(p.ExpiresAt) {
		delete(unifiedPendingMap, id)
		return unifiedPendingLogin{}, false
	}
	return p, true
}

func deleteUnifiedPendingLogin(id string) {
	unifiedPendingMu.Lock()
	defer unifiedPendingMu.Unlock()
	delete(unifiedPendingMap, id)
}

func (h *Handler) saveUnihubAccountToken(ctx context.Context, clawUserID, accountID, accessToken string, expiresAt time.Time) error {
	box := unihubTokenBox()
	if box == nil {
		return errors.New("unihub token box unavailable")
	}
	sealed, err := box.Seal([]byte(accessToken))
	if err != nil {
		return err
	}
	_, err = h.DB.Exec(ctx, `
		INSERT INTO claw_unihub_account_tokens (claw_user_id, account_id, access_token_enc, expires_at, updated_at)
		VALUES ($1, $2, $3, $4, now())
		ON CONFLICT (claw_user_id, account_id) DO UPDATE SET
			access_token_enc = EXCLUDED.access_token_enc,
			expires_at = EXCLUDED.expires_at,
			updated_at = now()`, clawUserID, accountID, sealed, expiresAt)
	return err
}

func (h *Handler) loadUnihubAccountToken(ctx context.Context, clawUserID, accountID string) (string, time.Time, bool) {
	var enc []byte
	var expiresAt time.Time
	err := h.DB.QueryRow(ctx, `
		SELECT access_token_enc, expires_at FROM claw_unihub_account_tokens
		 WHERE claw_user_id = $1 AND account_id = $2`, clawUserID, accountID).Scan(&enc, &expiresAt)
	if err != nil {
		return "", time.Time{}, false
	}
	box := unihubTokenBox()
	if box == nil || len(enc) == 0 {
		return "", time.Time{}, false
	}
	raw, err := box.Open(enc)
	if err != nil {
		return "", time.Time{}, false
	}
	return string(raw), expiresAt, true
}

func (h *Handler) deleteUnihubAccountToken(ctx context.Context, clawUserID, accountID string) {
	_, _ = h.DB.Exec(ctx, `DELETE FROM claw_unihub_account_tokens WHERE claw_user_id = $1 AND account_id = $2`, clawUserID, accountID)
}

// unihubAuthorizeChosenAccount 调 unihub authorize 选定付款账户换取设备令牌。
func unihubAuthorizeChosenAccount(appID, authorizationID, accountID string) (string, error) {
	status, raw, err := unihubDevicePost("/api/device/native/authorize", map[string]interface{}{
		"appId": appID, "authorizationId": authorizationID, "accountId": accountID, "shareProfile": true,
	})
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("unihub authorize status %d", status)
	}
	var issued struct {
		Status      string `json:"status"`
		AccessToken string `json:"accessToken"`
	}
	if err := json.Unmarshal(raw, &issued); err != nil {
		return "", err
	}
	if issued.Status != "issued" || issued.AccessToken == "" {
		return "", fmt.Errorf("unihub authorize status %s", issued.Status)
	}
	return issued.AccessToken, nil
}

// prefetchUnifiedAccountTokens 在密码登录阶段一次性为账号的全部身份换取设备
// 令牌：首个身份复用本次登录返回的 authorizationId，其余身份用同一账密重新
// 向 unihub 登录领取新的 authorizationId。全程服务端完成，不保存密码。
func prefetchUnifiedAccountTokens(appID, identifier, password string, initial unihubDeviceAuthOutcome, accounts []unihubAccount) (map[string]string, bool) {
	tokens := map[string]string{}
	if len(accounts) == 0 || initial.AuthorizationID == "" {
		return tokens, false
	}
	for i, acc := range accounts {
		authID := initial.AuthorizationID
		if i > 0 {
			o, err := unihubDeviceLoginOutcome(appID, identifier, password)
			if err != nil {
				slog.Warn("unified login: prefetch re-login failed", "accountId", acc.ID, "error", err)
				continue
			}
			if o.Status != "account_required" || o.AuthorizationID == "" {
				continue
			}
			authID = o.AuthorizationID
		}
		tok, err := unihubAuthorizeChosenAccount(appID, authID, acc.ID)
		if err != nil {
			slog.Warn("unified login: prefetch authorize failed", "accountId", acc.ID, "error", err)
			continue
		}
		tokens[acc.ID] = tok
	}
	return tokens, len(tokens) > 0
}

// respondUnifiedAccountChoice 把 unihub 的 account_required 结果回给前端，
// 由用户选择身份后调 POST /api/auth/unified/authorize 完成登录。
func respondUnifiedAccountChoice(w http.ResponseWriter, out unihubDeviceAuthOutcome) {
	respondUnifiedAccountChoiceWithAuthID(w, out, out.AuthorizationID)
}

func respondUnifiedAccountChoiceWithAuthID(w http.ResponseWriter, out unihubDeviceAuthOutcome, authID string) {
	accounts := normalizeUnihubAccounts(out.Accounts)
	clawJSON(w, 200, 200, "account_required", map[string]interface{}{
		"status":          "account_required",
		"authorizationId": authID,
		"accounts":        accounts,
		"user":            out.User,
	})
}

// completeUnifiedDeviceLogin 在拿到设备 accessToken 后完成本地登录：
// 查 unihub 用户 → 本地幂等建号/取号 → 保存身份与加密令牌 → 签融云 token。
func (h *Handler) completeUnifiedDeviceLogin(w http.ResponseWriter, r *http.Request, accessToken string, accountsHint []unihubAccount, extraTokens map[string]string) bool {
	ctx := r.Context()
	info, err := unihubDeviceSession(accessToken)
	if err != nil {
		slog.Warn("unified login: device session lookup", "error", err)
		clawJSON(w, 502, 502, "登录失败，请稍后重试", nil)
		return false
	}
	user, err := h.clawAppEnsureUser(ctx, unifiedAppID, info.UserID, "", "")
	if err != nil {
		slog.Error("unified login: ensure user", "unihubUserID", info.UserID, "error", err)
		clawJSON(w, 500, 500, "登录失败，请稍后重试", nil)
		return false
	}
	if user.Status != "active" {
		clawJSON(w, 403, 403, "账户已被禁用", nil)
		return false
	}
	// 先取 IM token：若旧 userId 在融云侧已被注销（管理员删除账号过），这里
	// 会自动换发下一代 userId 并迁移映射再重试。成功后再把会话/令牌落到最终
	// user_id 上，失败时不写半截会话。
	user, token := h.clawUnifiedRongToken(ctx, user)
	if token == "" {
		clawJSON(w, 500, 500, "登录成功，但获取IM Token失败", nil)
		return false
	}
	accounts := normalizeAccountList(accountsHint)
	kind, name := "personal", "个人账户"
	if info.AccountID != "" {
		found := false
		for _, a := range accounts {
			if a.ID == info.AccountID {
				if a.Kind != "" {
					kind = a.Kind
				}
				if a.Name != "" {
					name = a.Name
				}
				found = true
				break
			}
		}
		if !found {
			if fromStore, ok := unihubDeviceStoreAccount(accessToken); ok && fromStore.ID == info.AccountID {
				if fromStore.Kind != "" {
					kind = fromStore.Kind
				}
				if fromStore.Name != "" {
					name = fromStore.Name
				}
				accounts = mergeUnihubAccounts(accounts, fromStore)
			}
		}
	}
	if prev, perr := h.loadUnihubSession(ctx, user.UserID); perr == nil && prev != nil && len(accounts) == 0 {
		accounts = prev.Accounts
	}
	if info.AccountID != "" {
		accounts = mergeUnihubAccounts(accounts, unihubAccount{ID: info.AccountID, Kind: kind, Name: name})
	}
	if err := h.saveUnihubSession(ctx, unihubSession{
		ClawUserID: user.UserID, UnihubUserID: info.UserID,
		AccountID: info.AccountID, AccountKind: kind, AccountName: name,
		Accounts: accounts, AccessToken: accessToken, ExpiresAt: info.ExpiresAt,
	}); err != nil {
		slog.Warn("unified login: save unihub session", "userId", user.UserID, "error", err)
	}
	// 缓存各身份的设备令牌，供后续一键切换身份复用。
	if info.AccountID != "" {
		if err := h.saveUnihubAccountToken(ctx, user.UserID, info.AccountID, accessToken, info.ExpiresAt); err != nil {
			slog.Warn("unified login: save account token", "userId", user.UserID, "error", err)
		}
	}
	for accID, tok := range extraTokens {
		if accID == "" || accID == info.AccountID || tok == "" {
			continue
		}
		if err := h.saveUnihubAccountToken(ctx, user.UserID, accID, tok, time.Now().Add(8*time.Hour)); err != nil {
			slog.Warn("unified login: save extra account token", "userId", user.UserID, "accountId", accID, "error", err)
		}
	}
	// 登录即同步 unihub 资料：本地用户表的邮箱/手机号始终以 unihub 为准。
	syncUnihubContacts(ctx, h, user.UserID, strings.ToLower(strings.TrimSpace(info.Email)), strings.TrimSpace(info.Phone))
	// 同步当前生效会员套餐到本地套餐配置（用于设备数、圆桌成员数等配额限制）。
	if snap, ok := unihubDeviceStoreSnapshot(accessToken); ok {
		h.syncUnifiedPlanTier(ctx, user.UserID, snap.TierID)
	}
	clawJSON(w, 200, 200, "登录成功", map[string]interface{}{
		"username":    user.Username,
		"nickname":    user.Nickname,
		"portraitUri": user.PortraitURI,
		"token":       token,
		"userId":      user.UserID,
		"identity": map[string]interface{}{
			"accountId": info.AccountID, "accountKind": kind, "accountName": name,
		},
	})
	return true
}

// ClawUnifiedAuthorize POST /api/auth/unified/authorize
// body {authorizationId, accountId, accounts?} —— 多账户用户在登录响应里选好
// 身份后调用：服务端以 appId:clientSecret 身份调 unihub authorize（shareProfile:true）
// 换取设备令牌并完成登录。已在登录态时调它等同于「切换身份」。
func (h *Handler) ClawUnifiedAuthorize(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AuthorizationID string                `json:"authorizationId"`
		AccountID       string                `json:"accountId"`
		Accounts        []unihubDeviceAccount `json:"accounts"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	authID := strings.TrimSpace(req.AuthorizationID)
	accountID := strings.TrimSpace(req.AccountID)
	if authID == "" || accountID == "" {
		clawJSON(w, 400, 400, "请选择登录身份", nil)
		return
	}
	appID, _, _ := unihubExchangeConfig()
	if appID == "" {
		clawJSON(w, 503, 503, "统一登录未配置", nil)
		return
	}
	// 密码登录阶段已为全部身份预取令牌（transactionId 即 authorizationId）：
	// 直接取所选身份的令牌完成登录，并保存全部身份令牌。
	if pending, ok := peekUnifiedPendingLogin(authID); ok {
		found := false
		for _, a := range pending.Accounts {
			if a.ID == accountID {
				found = true
				break
			}
		}
		tok := ""
		if found {
			tok = pending.Tokens[accountID]
		}
		if tok == "" {
			clawJSON(w, 409, 409, "unihub_relogin_required", nil)
			return
		}
		if h.completeUnifiedDeviceLogin(w, r, tok, pending.Accounts, pending.Tokens) {
			deleteUnifiedPendingLogin(authID)
		}
		return
	}
	status, raw, err := unihubDevicePost("/api/device/native/authorize", map[string]interface{}{
		"appId": appID, "authorizationId": authID, "accountId": accountID, "shareProfile": true,
	})
	if err != nil {
		slog.Warn("unified authorize: request failed", "error", err)
		clawJSON(w, 502, 502, "登录失败，请稍后重试", nil)
		return
	}
	if status != http.StatusOK {
		slog.Warn("unified authorize: rejected", "status", status)
		clawRawJSON(w, status, raw)
		return
	}
	var issued struct {
		Status      string `json:"status"`
		AccessToken string `json:"accessToken"`
	}
	if err := json.Unmarshal(raw, &issued); err != nil || issued.Status != "issued" || issued.AccessToken == "" {
		slog.Warn("unified authorize: unexpected response")
		clawJSON(w, 502, 502, "登录失败，请稍后重试", nil)
		return
	}
	h.completeUnifiedDeviceLogin(w, r, issued.AccessToken, normalizeUnihubAccounts(req.Accounts), nil)
}

// ClawUnifiedSwitch POST /api/auth/unified/switch
// body {accountId} —— 已在登录态下直接切换身份（付款账户）：读取登录时预取的该
// 身份设备令牌，校验 unihub 会话仍有效且属于同一用户后更新本地会话（不改变
// 虾说登录态），无需退出或重新登录。令牌缺失/过期时返回 409
// unihub_switch_requires_verify，由前端引导重新验证。
func (h *Handler) ClawUnifiedSwitch(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clawRequireClawUser(w, r)
	if !ok {
		return
	}
	var req struct {
		AccountID string `json:"accountId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	accountID := strings.TrimSpace(req.AccountID)
	if accountID == "" {
		clawJSON(w, 400, 400, "请选择要切换的身份", nil)
		return
	}
	ctx := r.Context()
	sess, err := h.loadUnihubSession(ctx, userID)
	if err != nil {
		slog.Warn("unified switch: load session", "error", err)
		clawJSON(w, 500, 500, "读取账号信息失败", nil)
		return
	}
	if sess == nil {
		clawJSON(w, 409, 409, "unihub_relogin_required", nil)
		return
	}
	if accountID == sess.AccountID {
		clawJSON(w, 200, 200, "ok", map[string]interface{}{
			"identity": map[string]interface{}{
				"connected": true, "unihubUserId": sess.UnihubUserID,
				"accountId": sess.AccountID, "accountKind": sess.AccountKind, "accountName": sess.AccountName,
				"accounts": normalizeAccountList(sess.Accounts), "tokenValid": true,
				"expiresAt": sess.ExpiresAt.UTC().Format(time.RFC3339),
			},
		})
		return
	}
	acc := unihubAccount{ID: accountID}
	found := false
	for _, a := range sess.Accounts {
		if a.ID == accountID {
			acc = a
			found = true
			break
		}
	}
	if !found {
		clawJSON(w, 404, 404, "identity_not_found", nil)
		return
	}
	tok, exp, hasTok := h.loadUnihubAccountToken(ctx, userID, accountID)
	if !hasTok || time.Now().After(exp) {
		clawJSON(w, 409, 409, "unihub_switch_requires_verify", nil)
		return
	}
	info, err := unihubDeviceSession(tok)
	if err != nil || info.UserID != sess.UnihubUserID || (info.AccountID != "" && info.AccountID != accountID) {
		slog.Warn("unified switch: cached token invalid", "accountId", accountID, "error", err)
		h.deleteUnihubAccountToken(ctx, userID, accountID)
		clawJSON(w, 409, 409, "unihub_switch_requires_verify", nil)
		return
	}
	kind, name := acc.Kind, acc.Name
	var activeTier string
	if snap, ok := unihubDeviceStoreSnapshot(tok); ok && snap.Account.ID == accountID {
		if snap.Account.Kind != "" {
			kind = snap.Account.Kind
		}
		if snap.Account.Name != "" {
			name = snap.Account.Name
		}
		activeTier = snap.TierID
	}
	if kind == "" {
		kind = "personal"
	}
	if name == "" {
		name = "个人账户"
	}
	sess.AccountID = accountID
	sess.AccountKind = kind
	sess.AccountName = name
	sess.AccessToken = tok
	sess.ExpiresAt = info.ExpiresAt
	sess.Accounts = mergeUnihubAccounts(sess.Accounts, unihubAccount{ID: accountID, Kind: kind, Name: name})
	if err := h.saveUnihubSession(ctx, *sess); err != nil {
		slog.Warn("unified switch: save session", "userId", userID, "error", err)
		clawJSON(w, 500, 500, "切换身份失败", nil)
		return
	}
	h.syncUnifiedPlanTier(ctx, userID, activeTier)
	clawJSON(w, 200, 200, "ok", map[string]interface{}{
		"identity": map[string]interface{}{
			"connected": true, "unihubUserId": sess.UnihubUserID,
			"accountId": accountID, "accountKind": kind, "accountName": name,
			"accounts": normalizeAccountList(sess.Accounts), "tokenValid": true,
			"expiresAt": sess.ExpiresAt.UTC().Format(time.RFC3339),
		},
	})
}

// ClawUnifiedIdentity GET /api/auth/unified/identity —— 当前登录用户的 unihub
// 身份（付款账户）与可选身份列表，用于账号中心展示与切换身份入口。
func (h *Handler) ClawUnifiedIdentity(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clawRequireClawUser(w, r)
	if !ok {
		return
	}
	sess, err := h.loadUnihubSession(r.Context(), userID)
	if err != nil {
		slog.Warn("unified identity: load session", "error", err)
		clawJSON(w, 500, 500, "读取账号信息失败", nil)
		return
	}
	if sess == nil {
		clawJSON(w, 200, 200, "ok", map[string]interface{}{"connected": false})
		return
	}
	// 时刻与 unihub 同步：每次读取身份都向 unihub 校验设备会话，实时刷新当前
	// 付款账户、到期时间与邮箱/手机号（不依赖本地缓存）；令牌过期/失效时标记
	// tokenValid=false，由前端引导重新验证身份。
	ctx := r.Context()
	tokenValid := sess.AccessToken != "" && time.Now().Before(sess.ExpiresAt)
	if sess.AccessToken != "" {
		if info, err := unihubDeviceSession(sess.AccessToken); err == nil {
			tokenValid = true
			changed := false
			if info.AccountID != "" && info.AccountID != sess.AccountID {
				sess.AccountID = info.AccountID
				changed = true
			}
			if !info.ExpiresAt.Equal(sess.ExpiresAt) {
				sess.ExpiresAt = info.ExpiresAt
				changed = true
			}
			if snap, ok := unihubDeviceStoreSnapshot(sess.AccessToken); ok && snap.Account.ID == sess.AccountID {
				acct := snap.Account
				if acct.Kind != "" && acct.Kind != sess.AccountKind {
					sess.AccountKind = acct.Kind
					changed = true
				}
				if acct.Name != "" && acct.Name != sess.AccountName {
					sess.AccountName = acct.Name
					changed = true
				}
				sess.Accounts = mergeUnihubAccounts(sess.Accounts, acct)
				h.syncUnifiedPlanTier(ctx, sess.ClawUserID, snap.TierID)
			}
			syncUnihubContacts(ctx, h, sess.ClawUserID, strings.ToLower(strings.TrimSpace(info.Email)), strings.TrimSpace(info.Phone))
			if changed {
				_ = h.saveUnihubSession(ctx, *sess)
			}
		} else {
			tokenValid = false
		}
	}
	data := map[string]interface{}{
		"connected": true, "unihubUserId": sess.UnihubUserID,
		"accountId": sess.AccountID, "accountKind": sess.AccountKind, "accountName": sess.AccountName,
		"accounts":   normalizeAccountList(sess.Accounts),
		"tokenValid": tokenValid,
	}
	if !sess.ExpiresAt.IsZero() {
		data["expiresAt"] = sess.ExpiresAt.UTC().Format(time.RFC3339)
	}
	clawJSON(w, 200, 200, "ok", data)
}

// requireUnihubSession 校验虾说登录态并取出仍未过期的 unihub 设备会话；
// 过期或缺失时返回 409 unihub_relogin_required，由前端引导重新验证身份。
func (h *Handler) requireUnihubSession(w http.ResponseWriter, r *http.Request) (*unihubSession, bool) {
	userID, ok := h.clawRequireClawUser(w, r)
	if !ok {
		return nil, false
	}
	sess, err := h.loadUnihubSession(r.Context(), userID)
	if err != nil {
		slog.Warn("unified account: load session", "error", err)
		clawJSON(w, 500, 500, "读取账号信息失败", nil)
		return nil, false
	}
	if sess == nil || sess.AccessToken == "" || time.Now().After(sess.ExpiresAt) {
		clawJSON(w, 409, 409, "unihub_relogin_required", nil)
		return nil, false
	}
	return sess, true
}

func writeUnihubProxy(w http.ResponseWriter, status int, raw []byte, err error, action string) {
	if err != nil {
		slog.Warn("unified account: unihub call failed", "action", action, "error", err)
		clawJSON(w, 502, 502, "统一账号服务暂时不可用，请稍后重试", nil)
		return
	}
	if status == http.StatusUnauthorized {
		clawJSON(w, 409, 409, "unihub_relogin_required", nil)
		return
	}
	clawRawJSON(w, status, raw)
}

func syncUnihubContacts(ctx context.Context, h *Handler, clawUserID, email, phone string) {
	if email == "" && phone == "" {
		return
	}
	_, err := h.DB.Exec(ctx, `
		UPDATE claw_im_users
		   SET email = CASE WHEN $1 <> '' THEN $1 ELSE email END,
		       phone = CASE WHEN $2 <> '' THEN $2 ELSE phone END,
		       updated_at = now()
		 WHERE user_id = $3`, email, phone, clawUserID)
	if err != nil {
		slog.Warn("unified account: sync contacts failed", "userId", clawUserID, "error", err)
	}
}

// ClawUnifiedContactOptions GET /api/auth/unified/contact/options
func (h *Handler) ClawUnifiedContactOptions(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireUnihubSession(w, r)
	if !ok {
		return
	}
	status, raw, err := unihubDeviceGet("/api/device/profile/contact/options", sess.AccessToken)
	if err == nil && status == http.StatusOK {
		var opts struct {
			Email struct {
				Value string `json:"value"`
			} `json:"email"`
			Phone struct {
				Value string `json:"value"`
			} `json:"phone"`
		}
		if json.Unmarshal(raw, &opts) == nil {
			syncUnihubContacts(r.Context(), h, sess.ClawUserID, strings.ToLower(strings.TrimSpace(opts.Email.Value)), strings.TrimSpace(opts.Phone.Value))
		}
	}
	writeUnihubProxy(w, status, raw, err, "contact/options")
}

// ClawUnifiedContactVerifySendCode POST /api/auth/unified/contact/verify-identity/send-code
func (h *Handler) ClawUnifiedContactVerifySendCode(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireUnihubSession(w, r)
	if !ok {
		return
	}
	var req struct {
		Channel string `json:"channel"`
		FlowID  string `json:"flowId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	payload := map[string]interface{}{"channel": strings.TrimSpace(req.Channel)}
	if v := strings.TrimSpace(req.FlowID); v != "" {
		payload["flowId"] = v
	}
	status, raw, err := unihubDeviceBearerPost("/api/device/profile/contact/verify-identity/send-code", sess.AccessToken, payload)
	writeUnihubProxy(w, status, raw, err, "contact/verify-identity/send-code")
}

// ClawUnifiedContactVerifyIdentity POST /api/auth/unified/contact/verify-identity
// 按 unihub 的精确字段白名单组装请求（多余字段会 400）。
func (h *Handler) ClawUnifiedContactVerifyIdentity(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireUnihubSession(w, r)
	if !ok {
		return
	}
	var req struct {
		Method   string `json:"method"`
		Password string `json:"password"`
		FlowID   string `json:"flowId"`
		Code     string `json:"code"`
		Factor   string `json:"factor"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	var payload map[string]interface{}
	switch req.Method {
	case "password":
		payload = map[string]interface{}{"method": "password", "password": req.Password}
	case "code":
		payload = map[string]interface{}{"method": "code", "flowId": req.FlowID, "code": req.Code}
	case "mfa":
		payload = map[string]interface{}{"method": "mfa", "flowId": req.FlowID, "factor": req.Factor, "code": req.Code}
	default:
		clawJSON(w, 400, 400, "不支持的核验方式", nil)
		return
	}
	status, raw, err := unihubDeviceBearerPost("/api/device/profile/contact/verify-identity", sess.AccessToken, payload)
	writeUnihubProxy(w, status, raw, err, "contact/verify-identity")
}

// ClawUnifiedContactBindSendCode POST /api/auth/unified/contact/bind/send-code
func (h *Handler) ClawUnifiedContactBindSendCode(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireUnihubSession(w, r)
	if !ok {
		return
	}
	var req struct {
		FlowID         string `json:"flowId"`
		IdentifierType string `json:"identifierType"`
		Identifier     string `json:"identifier"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	status, raw, err := unihubDeviceBearerPost("/api/device/profile/contact/bind/send-code", sess.AccessToken, map[string]interface{}{
		"flowId": req.FlowID, "identifierType": req.IdentifierType, "identifier": req.Identifier,
	})
	writeUnihubProxy(w, status, raw, err, "contact/bind/send-code")
}

// ClawUnifiedContactBindConfirm POST /api/auth/unified/contact/bind/confirm
func (h *Handler) ClawUnifiedContactBindConfirm(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireUnihubSession(w, r)
	if !ok {
		return
	}
	var req struct {
		FlowID string `json:"flowId"`
		Code   string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	status, raw, err := unihubDeviceBearerPost("/api/device/profile/contact/bind/confirm", sess.AccessToken, map[string]interface{}{
		"flowId": req.FlowID, "code": req.Code,
	})
	if err == nil && status == http.StatusOK {
		var profile struct {
			Email string `json:"email"`
			Phone string `json:"phone"`
		}
		if json.Unmarshal(raw, &profile) == nil {
			syncUnihubContacts(r.Context(), h, sess.ClawUserID, strings.ToLower(strings.TrimSpace(profile.Email)), strings.TrimSpace(profile.Phone))
		}
	}
	writeUnihubProxy(w, status, raw, err, "contact/bind/confirm")
}

// ClawUnifiedStorePublic GET /api/auth/unified/store/public —— 无需登录即可查看
// AgentsBB 的商品卡与套餐（走 unihub 公共目录接口 /api/device/public-store）。
func (h *Handler) ClawUnifiedStorePublic(w http.ResponseWriter, r *http.Request) {
	appID, _, _ := unihubExchangeConfig()
	if appID == "" {
		clawJSON(w, 503, 503, "统一登录未配置", nil)
		return
	}
	status, raw, err := unihubDeviceGet("/api/device/public-store?appId="+url.QueryEscape(appID), "")
	writeUnihubProxy(w, status, raw, err, "store/public")
}

// ClawUnifiedStore GET /api/auth/unified/store —— 当前身份的商店：套餐卡、钱包、
// 积分、订阅、订单等（unihub /api/device/store）。
func (h *Handler) ClawUnifiedStore(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireUnihubSession(w, r)
	if !ok {
		return
	}
	status, raw, err := unihubDeviceGet("/api/device/store", sess.AccessToken)
	if err == nil && status == http.StatusOK {
		if tierID, ok := unihubActiveTierFromStoreRaw(raw); ok {
			h.syncUnifiedPlanTier(r.Context(), sess.ClawUserID, tierID)
		}
		var store struct {
			Account unihubAccount `json:"account"`
		}
		if json.Unmarshal(raw, &store) == nil && store.Account.ID != "" && store.Account.ID == sess.AccountID {
			kind, name := store.Account.Kind, store.Account.Name
			if kind == "" {
				kind = sess.AccountKind
			}
			if name == "" {
				name = sess.AccountName
			}
			if kind != sess.AccountKind || name != sess.AccountName {
				sess.AccountKind, sess.AccountName = kind, name
				sess.Accounts = mergeUnihubAccounts(sess.Accounts, unihubAccount{ID: store.Account.ID, Kind: kind, Name: name})
				_ = h.saveUnihubSession(r.Context(), *sess)
			}
		}
	}
	writeUnihubProxy(w, status, raw, err, "store")
}

// ClawUnifiedStoreCheckout POST /api/auth/unified/store/checkout
// body:
//   - {versionId, tierId, idempotencyKey, quantity?, autoRenew?} 普通购买
//   - {operation:"quote", versionId, tierId, autoRenew?} 查询个人套餐升级报价
//   - {versionId, tierId, idempotencyKey, autoRenew?, upgrade:{oldSubscriptionId, estimatedReturnMinor}}
//     执行个人套餐升级（按报价折抵旧套餐剩余价值）。
func (h *Handler) ClawUnifiedStoreCheckout(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireUnihubSession(w, r)
	if !ok {
		return
	}
	var req struct {
		VersionID      string `json:"versionId"`
		TierID         string `json:"tierId"`
		IdempotencyKey string `json:"idempotencyKey"`
		Quantity       *int   `json:"quantity"`
		AutoRenew      *bool  `json:"autoRenew"`
		Operation      string `json:"operation"`
		Upgrade        *struct {
			OldSubscriptionID    string      `json:"oldSubscriptionId"`
			EstimatedReturnMinor interface{} `json:"estimatedReturnMinor"`
		} `json:"upgrade"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	versionID := strings.TrimSpace(req.VersionID)
	tierID := strings.TrimSpace(req.TierID)
	if strings.TrimSpace(req.Operation) == "quote" {
		if versionID == "" || tierID == "" {
			clawJSON(w, 400, 400, "请求参数错误", nil)
			return
		}
		payload := map[string]interface{}{
			"operation": "quote", "versionId": versionID, "tierId": tierID,
		}
		if req.AutoRenew != nil {
			payload["autoRenew"] = *req.AutoRenew
		}
		status, raw, err := unihubDeviceBearerPost("/api/device/checkout", sess.AccessToken, payload)
		writeUnihubProxy(w, status, raw, err, "store/checkout/quote")
		return
	}
	if versionID == "" || tierID == "" || strings.TrimSpace(req.IdempotencyKey) == "" {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	payload := map[string]interface{}{
		"versionId": versionID, "tierId": tierID,
		"idempotencyKey": strings.TrimSpace(req.IdempotencyKey),
	}
	if req.Upgrade != nil {
		oldSubID := strings.TrimSpace(req.Upgrade.OldSubscriptionID)
		if oldSubID == "" || req.Upgrade.EstimatedReturnMinor == nil {
			clawJSON(w, 400, 400, "请求参数错误", nil)
			return
		}
		payload["upgrade"] = map[string]interface{}{
			"oldSubscriptionId":    oldSubID,
			"estimatedReturnMinor": req.Upgrade.EstimatedReturnMinor,
		}
	} else if req.Quantity != nil {
		payload["quantity"] = *req.Quantity
	}
	if req.AutoRenew != nil {
		payload["autoRenew"] = *req.AutoRenew
	}
	status, raw, err := unihubDeviceBearerPost("/api/device/checkout", sess.AccessToken, payload)
	writeUnihubProxy(w, status, raw, err, "store/checkout")
}

// ClawUnifiedStoreTopup POST /api/auth/unified/store/topups
// body {provider, amountMinor, idempotencyKey} —— 微信/支付宝扫码充值。
func (h *Handler) ClawUnifiedStoreTopup(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireUnihubSession(w, r)
	if !ok {
		return
	}
	var req struct {
		Provider       string      `json:"provider"`
		AmountMinor    interface{} `json:"amountMinor"`
		IdempotencyKey string      `json:"idempotencyKey"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	payload := map[string]interface{}{
		"provider": strings.TrimSpace(req.Provider), "amountMinor": req.AmountMinor,
		"idempotencyKey": strings.TrimSpace(req.IdempotencyKey),
	}
	status, raw, err := unihubDeviceBearerPost("/api/device/topups", sess.AccessToken, payload)
	writeUnihubProxy(w, status, raw, err, "store/topups")
}

// ClawUnifiedStoreTopupStatus GET /api/auth/unified/store/topups/:id
func (h *Handler) ClawUnifiedStoreTopupStatus(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireUnihubSession(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	status, raw, err := unihubDeviceGet("/api/device/topups/"+url.PathEscape(id), sess.AccessToken)
	writeUnihubProxy(w, status, raw, err, "store/topups/status")
}

// ClawUnifiedStoreActivity GET /api/auth/unified/store/activity
// 当前身份的 AI 模型积分消费明细（unihub /api/device/activity）。
func (h *Handler) ClawUnifiedStoreActivity(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireUnihubSession(w, r)
	if !ok {
		return
	}
	status, raw, err := unihubDeviceGet("/api/device/activity", sess.AccessToken)
	writeUnihubProxy(w, status, raw, err, "store/activity")
}
