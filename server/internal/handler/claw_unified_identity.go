// 统一身份登录（犇马 / unihub 为唯一身份源）。两条公开路由，都是「用户还没有
// 虾说凭据」时的入口，故放在 Auth 组外（与 web-qr 三件套、composio callback 同理）：
//
//	GET /api/auth/benma/assert       方案 A：验犇马宿主签发的 HMAC 身份断言
//	GET /api/auth/unihub/start       方案 B：OIDC 授权跳转（state HMAC + PKCE S256）
//	GET /api/auth/unihub/callback    方案 B：code 换 token → 验 id_token → 登录
//
// 路由用 /api/ 前缀是因为线上 nginx 只透传 /api/ 到后端，裸 /auth/ 会被 SPA
// 兜底成首页 HTML（见 agentsbb.conf）。OIDC redirect_uri 也应配 /api/auth/unihub/callback。
//
// 两条最终都归到同一个虾说账号：app_id 固定 "unihub"，external_user_id 用犇马
// 身份唯一标识 sub（user.id）。因此 A、B 两种方式进的是同一个账号，互不冲突。
// 账号建号/取号复用 clawAppEnsureUser，登录票据复用 im_web_login_sessions 的
// confirmed 票据 + 现成 exchange，前端 LoginTicketBootstrap 无需改动。
//
// 安全约定：
//   - A 断言：base64url(json).base64url(hmac_sha256) 形状，常量时间验签，exp 过期
//     拒绝，nonce 在 exp 窗口内去重防重放；共享密钥 BENMA_ASSERT_SECRET（不落库）。
//   - B OIDC：state HMAC 签名防 CSRF + PKCE S256 防 code 截获，cookie 存 verifier
//     （HttpOnly），id_token 用 JWKS RSA 公钥验签并核 iss/aud/exp。
//   - 票据一次性、库里只存 sha256、5 分钟过期，与扫码登录完全同源。
package handler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// unifiedAppID 是 A/B 两种登录共用的 app_id —— 都归到 unihub 身份空间。
const unifiedAppID = "unihub"

// 统一身份失败时跳回 web 的查询参数，前端可据此提示；不再往下走到 exchange。
func unifiedLoginFail(w http.ResponseWriter, r *http.Request, code string) {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("CLAW_APP_WEB_BASE_URL")), "/")
	if base == "" {
		for _, k := range []string{"MULTICA_APP_URL", "FRONTEND_ORIGIN", "MULTICA_PUBLIC_URL"} {
			if v := strings.TrimRight(strings.TrimSpace(os.Getenv(k)), "/"); v != "" {
				base = v
				break
			}
		}
	}
	target := "/?login_error=" + url.QueryEscape(code)
	if base != "" {
		target = base + target
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// unifiedSecret 读密钥：优先专用变量，否则由 JWT_SECRET 派生（不同用途用不同
// 域前缀隔离，避免 A 的断言被拿去当 B 的 state，反之亦然）。
func unifiedSecret(primaryEnv, domain string) []byte {
	if v := strings.TrimSpace(os.Getenv(primaryEnv)); v != "" {
		return []byte(v)
	}
	v := strings.TrimSpace(os.Getenv("JWT_SECRET"))
	if v == "" {
		v = "claw-unified-identity"
	}
	sum := sha256.Sum256([]byte(domain + ":" + v))
	return sum[:]
}

func benmaAssertSecret() []byte { return unifiedSecret("BENMA_ASSERT_SECRET", "benma-assert") }
func unihubStateSecret() []byte { return unifiedSecret("UNIHUB_OIDC_STATE_SECRET", "unihub-state") }

// unihubExchangeURL 与凭据走环境变量（UNIHUB_APP_ID / UNIHUB_CLIENT_SECRET /
// UNIHUB_EXCHANGE_URL）。clientSecret 仅在服务端用于 HTTP Basic 兑换，严禁下发前端。
func unihubExchangeConfig() (appID, clientSecret, exchangeURL string) {
	appID = strings.TrimSpace(os.Getenv("UNIHUB_APP_ID"))
	clientSecret = strings.TrimSpace(os.Getenv("UNIHUB_CLIENT_SECRET"))
	exchangeURL = strings.TrimSpace(os.Getenv("UNIHUB_EXCHANGE_URL"))
	if exchangeURL == "" && appID != "" && clientSecret != "" {
		exchangeURL = "https://unihub.quukk.com/api/apps/login/exchange"
	}
	return appID, clientSecret, exchangeURL
}

// ---- nonce 防重放 ---------------------------------------------------------
// 进程内表即可：单实例部署，exp 窗口 ≤ 10 分钟，重启后旧断言/state 也已过期。
// 大量 Handler 测试按值拷贝，故用包级变量 + mutex，不塞进 Handler 字段（copylocks）。
var (
	unifiedNonceMu sync.Mutex
	unifiedNonces  = map[string]time.Time{}
)

// unifiedNonceSeen 返回 true 表示已用过（应拒绝）。首次出现则记下过期时间，
// 到期后自然失效；顺带清理过期项避免无限增长。
func unifiedNonceSeen(key string, exp, now time.Time) bool {
	unifiedNonceMu.Lock()
	defer unifiedNonceMu.Unlock()
	for k, e := range unifiedNonces {
		if now.After(e) {
			delete(unifiedNonces, k)
		}
	}
	if _, ok := unifiedNonces[key]; ok {
		return true
	}
	unifiedNonces[key] = exp
	return false
}

// ---- 共用：ensure + 签票 + 302 -------------------------------------------
// unifiedLoginRedirect 把外部身份（sub/name/email）落到虾说账号并签一次性票据，
// 最后 302 到 web?login_ticket=... 让前端 LoginTicketBootstrap 自动兑换。
func (h *Handler) unifiedLoginRedirect(w http.ResponseWriter, r *http.Request, sub, name, email string) {
	sub = strings.TrimSpace(sub)
	if sub == "" || len(sub) > 200 {
		unifiedLoginFail(w, r, "invalid_identity")
		return
	}
	user, err := h.clawAppEnsureUser(r.Context(), unifiedAppID, sub, name, "")
	if err != nil {
		slog.Error("unified identity: ensure user", "sub", sub, "error", err)
		unifiedLoginFail(w, r, "user_init_failed")
		return
	}
	if user.Status != "active" {
		unifiedLoginFail(w, r, "account_disabled")
		return
	}
	ticket, err := clawNewWebLoginTicket()
	if err != nil {
		unifiedLoginFail(w, r, "ticket_failed")
		return
	}
	expiresAt := time.Now().UTC().Add(clawAppSessionTicketTTL)
	if _, err := h.DB.Exec(r.Context(),
		`INSERT INTO im_web_login_sessions (ticket_hash, status, expires_at, user_id)
		 VALUES ($1, 'confirmed', $2, $3)`,
		clawWebLoginTicketHash(ticket), expiresAt, user.UserID,
	); err != nil {
		slog.Error("unified identity: insert ticket", "sub", sub, "error", err)
		unifiedLoginFail(w, r, "ticket_failed")
		return
	}
	base := clawAppWebBaseURL()
	target := "/?login_ticket=" + ticket
	if base != "" {
		target = base + target
	}
	http.Redirect(w, r, target, http.StatusFound)
	_ = email // email 仅用于将来扩展（头像/资料），当前 ensure 只吃 name。
}

// ==========================================================================
// 方案 A：犇马签发身份断言 → 虾说验签登录
// ==========================================================================

// benmaAssertion 是犇马宿主签进断言的字段。v 预留版本，exp-leeway ≤ 5 分钟。
type benmaAssertion struct {
	V     string `json:"v"`
	Sub   string `json:"sub"`
	Email string `json:"email"`
	Name  string `json:"name"`
	Iat   int64  `json:"iat"`
	Exp   int64  `json:"exp"`
	Nonce string `json:"nonce"`
}

var (
	errAssertionMalformed = errors.New("assertion: malformed")
	errAssertionSignature = errors.New("assertion: signature mismatch")
	errAssertionExpired   = errors.New("assertion: expired")
	errAssertionVersion   = errors.New("assertion: unsupported version")
)

// verifyBenmaAssertion 验断言：形状 payload.sig，签名常量时间比较，exp 过期拒绝，
// iat 不能明显超前（容忍 5 分钟时钟偏移），有效期上限 10 分钟。
func verifyBenmaAssertion(secret []byte, assertion string, now time.Time) (benmaAssertion, error) {
	payload, sig, ok := strings.Cut(assertion, ".")
	if !ok || payload == "" || sig == "" {
		return benmaAssertion{}, errAssertionMalformed
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(payload))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return benmaAssertion{}, errAssertionSignature
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return benmaAssertion{}, errAssertionMalformed
	}
	var claims benmaAssertion
	if err := json.Unmarshal(raw, &claims); err != nil {
		return benmaAssertion{}, errAssertionMalformed
	}
	if claims.V != "1" {
		return benmaAssertion{}, errAssertionVersion
	}
	if claims.Sub == "" {
		return benmaAssertion{}, errAssertionMalformed
	}
	n := now.Unix()
	if n > claims.Exp || claims.Iat > n+300 || claims.Exp-claims.Iat > 600 {
		return benmaAssertion{}, errAssertionExpired
	}
	return claims, nil
}

// ClawBenmaAssertLogin GET /auth/benma/assert?assertion=...
func (h *Handler) ClawBenmaAssertLogin(w http.ResponseWriter, r *http.Request) {
	assertion := strings.TrimSpace(r.URL.Query().Get("assertion"))
	if assertion == "" {
		unifiedLoginFail(w, r, "missing_assertion")
		return
	}
	claims, err := verifyBenmaAssertion(benmaAssertSecret(), assertion, time.Now())
	if err != nil {
		slog.Warn("unified identity: assertion rejected", "error", err)
		unifiedLoginFail(w, r, "invalid_assertion")
		return
	}
	if claims.Nonce == "" || unifiedNonceSeen("assert:"+claims.Nonce, time.Unix(claims.Exp, 0), time.Now()) {
		unifiedLoginFail(w, r, "replayed_assertion")
		return
	}
	h.unifiedLoginRedirect(w, r, claims.Sub, claims.Name, claims.Email)
}

// clawRequireClawUserOrAssertion 解析请求身份：带 X-Benma-Assertion 头时
// 走犇马本地 service 签的断言（与 /auth/benma/assert 同源：验签 + exp +
// nonce 去重，用户经 clawAppEnsureUser 映射到同一个虾说账号）；否则回落
// Bearer 登录态（web 页面）。供配对授权页在犇马面板内直接使用。
func (h *Handler) clawRequireClawUserOrAssertion(w http.ResponseWriter, r *http.Request) (string, bool) {
	assertion := strings.TrimSpace(r.Header.Get("X-Benma-Assertion"))
	if assertion == "" {
		return h.clawRequireClawUser(w, r)
	}
	now := time.Now()
	claims, err := verifyBenmaAssertion(benmaAssertSecret(), assertion, now)
	if err != nil {
		slog.Warn("claw: benma assertion rejected", "error", err)
		clawJSON(w, 401, 401, "身份断言无效", nil)
		return "", false
	}
	if claims.Nonce == "" || unifiedNonceSeen("benma-pair:"+claims.Nonce, time.Unix(claims.Exp, 0), now) {
		clawJSON(w, 401, 401, "身份断言已失效，请重试", nil)
		return "", false
	}
	user, err := h.clawAppEnsureUser(r.Context(), unifiedAppID, claims.Sub, claims.Name, "")
	if err != nil {
		slog.Error("claw: ensure user from benma assertion", "error", err)
		clawJSON(w, 500, 500, "账号初始化失败", nil)
		return "", false
	}
	if user.Status != "active" {
		clawJSON(w, 403, 403, "账号已停用", nil)
		return "", false
	}
	return user.UserID, true
}

// ==========================================================================
// 方案 B：标准 OIDC（授权码 + PKCE S256 + JWKS 验签）
// ==========================================================================

// unihubOIDCConfig 全部来自环境变量；端点可由 discovery 补齐（公网 discovery
// 可能 404，此时直接配 UNIHUB_OIDC_AUTHORIZE_URL / TOKEN_URL / JWKS_URL 三个）。
type unihubOIDCConfig struct {
	Issuer       string
	ClientID     string
	ClientSecret string // public client 留空
	RedirectURI  string
	AuthorizeURL string
	TokenURL     string
	JWKSURL      string
}

type unihubDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

var oidcHTTPClient = &http.Client{Timeout: 10 * time.Second}

func loadUnihubOIDCConfig() (unihubOIDCConfig, error) {
	c := unihubOIDCConfig{
		Issuer:       strings.TrimRight(strings.TrimSpace(os.Getenv("UNIHUB_OIDC_ISSUER")), "/"),
		ClientID:     strings.TrimSpace(os.Getenv("UNIHUB_OIDC_CLIENT_ID")),
		ClientSecret: strings.TrimSpace(os.Getenv("UNIHUB_OIDC_CLIENT_SECRET")),
		RedirectURI:  strings.TrimSpace(os.Getenv("UNIHUB_OIDC_REDIRECT_URI")),
		AuthorizeURL: strings.TrimSpace(os.Getenv("UNIHUB_OIDC_AUTHORIZE_URL")),
		TokenURL:     strings.TrimSpace(os.Getenv("UNIHUB_OIDC_TOKEN_URL")),
		JWKSURL:      strings.TrimSpace(os.Getenv("UNIHUB_OIDC_JWKS_URL")),
	}
	if c.Issuer == "" || c.ClientID == "" || c.RedirectURI == "" {
		return c, errors.New("unihub OIDC not configured (issuer/client_id/redirect_uri required)")
	}
	if c.AuthorizeURL == "" || c.TokenURL == "" || c.JWKSURL == "" {
		resp, err := oidcHTTPClient.Get(c.Issuer + "/.well-known/openid-configuration")
		if err != nil {
			return c, fmt.Errorf("oidc discovery: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return c, fmt.Errorf("oidc discovery status %d", resp.StatusCode)
		}
		var d unihubDiscovery
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d); err != nil {
			return c, fmt.Errorf("oidc discovery decode: %w", err)
		}
		if c.AuthorizeURL == "" {
			c.AuthorizeURL = d.AuthorizationEndpoint
		}
		if c.TokenURL == "" {
			c.TokenURL = d.TokenEndpoint
		}
		if c.JWKSURL == "" {
			c.JWKSURL = d.JWKSURI
		}
	}
	if c.AuthorizeURL == "" || c.TokenURL == "" || c.JWKSURL == "" {
		return c, errors.New("oidc endpoints incomplete")
	}
	return c, nil
}

func unifiedRandomURLSafe(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func unifiedPKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// exchangeUnihubUserID 调 unihub 的 HTTP Basic 兑换接口：一次性授权码（2 分钟
// 有效）换稳定 userId。授权码是身份凭据，失败时不回传响应体细节，避免泄露。
func exchangeUnihubUserID(appID, clientSecret, exchangeURL, code, redirectURI string) (string, error) {
	body := struct {
		Code        string `json:"code"`
		RedirectUri string `json:"redirectUri"`
	}{Code: code, RedirectUri: redirectURI}
	buf, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequest(http.MethodPost, exchangeURL, bytes.NewReader(buf))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(appID, clientSecret)
	resp, err := oidcHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unihub exchange status %d", resp.StatusCode)
	}
	var out struct {
		UserID string `json:"userId"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if strings.TrimSpace(out.UserID) == "" {
		return "", errors.New("unihub exchange response missing userId")
	}
	return out.UserID, nil
}

// ---- Device API：账密/验证码登录（server-to-server 代理 unihub 认证） -----

// unihubDeviceBase 是 unihub Device API 根地址，默认同域；可 env 覆盖便于联调。
func unihubDeviceBase() string {
	if v := strings.TrimSpace(os.Getenv("UNIHUB_DEVICE_BASE")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "https://unihub.quukk.com"
}

// unihubDeviceLogin 用账密调 unihub 原生设备登录，成功返回 unihub userId。
// 服务端只透传认证结果，不落任何 unihub 凭据。
func unihubDeviceLogin(appID, identifier, password string) (string, error) {
	identifierType := "username"
	if strings.Contains(identifier, "@") {
		identifierType = "email"
	} else if len(identifier) >= 11 && strings.HasPrefix(identifier, "1") && isAllDigits(identifier) {
		identifierType = "phone"
	}
	body := struct {
		AppID          string `json:"appId"`
		IdentifierType string `json:"identifierType"`
		Identifier     string `json:"identifier"`
		Password       string `json:"password"`
	}{AppID: appID, IdentifierType: identifierType, Identifier: identifier, Password: password}
	buf, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequest(http.MethodPost, unihubDeviceBase()+"/api/device/native/login", bytes.NewReader(buf))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := oidcHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unihub device login status %d", resp.StatusCode)
	}
	// issued 路径不带 user 字段（sessionResponse 只回 status/accessToken），
	// userId 要拿 accessToken 再查 /api/device/session；多账户（个人+企业）会
	// 返回 account_required，由 unihubAccessTokenFromResponse 调 authorize 换取。
	accessToken, err := unihubAccessTokenFromResponse(appID, raw)
	if err != nil {
		return "", err
	}
	return unihubDeviceUserID(accessToken)
}

// unihubDeviceAccount 是 account_required 响应里可选的付款账户。
type unihubDeviceAccount struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// unihubAccessTokenFromResponse 把 native 登录 / 验证码校验返回的会话结果解析成
// 设备 accessToken。单账户直接 issued；多账户（加入了企业账户）返回
// account_required，按《UniHub 多账号绑定规范》再调 /api/device/native/authorize
// 换取（必须显式传 shareProfile:true，否则后续补绑/换绑接口会 403）。
// 账户选择：优先个人账户（kind=personal），否则取 unihub 返回的第一个；
// 虾说只用该令牌换 userId 做身份映射，不消费模型额度，故选定哪个付款账户不影响身份。
func unihubAccessTokenFromResponse(appID string, raw []byte) (string, error) {
	var out struct {
		Status          string                `json:"status"`
		AccessToken     string                `json:"accessToken"`
		AuthorizationID string                `json:"authorizationId"`
		Accounts        []unihubDeviceAccount `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	switch out.Status {
	case "issued":
		if out.AccessToken == "" {
			return "", errors.New("unihub device response missing accessToken")
		}
		return out.AccessToken, nil
	case "account_required":
		if out.AuthorizationID == "" || len(out.Accounts) == 0 {
			return "", errors.New("unihub account_required missing authorizationId/accounts")
		}
		chosen := out.Accounts[0]
		for _, a := range out.Accounts {
			if a.Kind == "personal" {
				chosen = a
				break
			}
		}
		status, authRaw, err := unihubDevicePost("/api/device/native/authorize", map[string]interface{}{
			"appId": appID, "authorizationId": out.AuthorizationID,
			"accountId": chosen.ID, "shareProfile": true,
		})
		if err != nil {
			return "", err
		}
		if status != http.StatusOK {
			return "", fmt.Errorf("unihub authorize status %d", status)
		}
		var authorized struct {
			Status      string `json:"status"`
			AccessToken string `json:"accessToken"`
		}
		if err := json.Unmarshal(authRaw, &authorized); err != nil {
			return "", err
		}
		if authorized.Status != "issued" || authorized.AccessToken == "" {
			return "", fmt.Errorf("unihub authorize status %s", authorized.Status)
		}
		return authorized.AccessToken, nil
	default:
		return "", fmt.Errorf("unihub device login status %s", out.Status)
	}
}

// unihubDeviceUserID 用设备 Bearer 查当前 unihub userId。
func unihubDeviceUserID(accessToken string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, unihubDeviceBase()+"/api/device/session", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := oidcHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unihub device session status %d", resp.StatusCode)
	}
	var out struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if out.User.ID == "" {
		return "", errors.New("unihub device session missing user id")
	}
	return out.User.ID, nil
}

// clawUnifiedRongToken 为目标本地用户取融云 token：优先复用库内已存值（多端
// 共享登录态）；缺失才向融云申请并回写。
// 融云接口偶发超时/5xx 时单次请求加 8s 超时、重试一次。若融云明确返回
// 「user is logout.」（该 userId 已被注销，常见于管理员删除账号之后再次登录），
// 重试同一 id 没有意义：为该外部身份换发下一代本地 user_id（=新融云 userId）
// 并迁移映射，再用新 id 取 token。返回的 user 可能是换发后的新用户。
func (h *Handler) clawUnifiedRongToken(ctx context.Context, user clawAppUser) (clawAppUser, string) {
	if existing := strings.TrimSpace(user.RCToken); existing != "" {
		return user, existing
	}
	token, err := h.mintClawUnifiedRongToken(ctx, user)
	if token != "" {
		user.RCToken = token
		return user, token
	}
	if errors.Is(err, errClawRongUserDeactivated) {
		rotated, rErr := h.rotateClawUserAfterDeactivatedIM(ctx, user)
		if rErr != nil {
			slog.Error("unified login: rotate user id after rongcloud deactivation failed", "userId", user.UserID, "error", rErr)
			return user, ""
		}
		slog.Warn("unified login: rotated user id for deactivated rongcloud account",
			"oldUserId", user.UserID, "newUserId", rotated.UserID)
		token, err = h.mintClawUnifiedRongToken(ctx, rotated)
		if token != "" {
			rotated.RCToken = token
			return rotated, token
		}
		return rotated, ""
	}
	return user, ""
}

// mintClawUnifiedRongToken 单次取 token（含瞬时失败重试）；错误原样返回给
// clawUnifiedRongToken 判断是否需要换发 userId。
func (h *Handler) mintClawUnifiedRongToken(ctx context.Context, user clawAppUser) (string, error) {
	rc := h.clawRong(ctx)
	if rc == nil {
		slog.Warn("unified login: rongcloud not configured", "userId", user.UserID)
		return "", errors.New("rongcloud not configured")
	}
	name := clawRongDisplayName(user.Nickname, user.Username)
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		token, err := rc.getUserToken(callCtx, user.UserID, name, user.PortraitURI)
		cancel()
		token = strings.TrimSpace(token)
		if err == nil && token != "" {
			if _, dbErr := h.DB.Exec(ctx, "UPDATE claw_im_users SET rongcloud_token=$1 WHERE user_id=$2", token, user.UserID); dbErr != nil {
				slog.Warn("unified login: persist rongcloud token failed", "userId", user.UserID, "error", dbErr)
			}
			return token, nil
		}
		if err == nil {
			err = errors.New("rongcloud returned empty token")
		}
		lastErr = err
		slog.Warn("unified login: mint rongcloud token failed", "userId", user.UserID, "attempt", attempt, "error", err)
		if errors.Is(err, errClawRongUserDeactivated) {
			break
		}
	}
	slog.Error("unified login: rongcloud token unavailable after retries", "userId", user.UserID, "error", lastErr)
	return "", lastErr
}

// unihubDevicePost 调 unihub Device API 的 POST 接口，回传原始 JSON 与状态码。
// 注册流（code/send → code/verify）的 verificationId 是平台侧的会话句柄，
// 服务端只透传不解析，敏感信息（jar/flow）全部留在 unihub 侧。
func unihubDevicePost(path string, payload map[string]interface{}) (int, []byte, error) {
	buf, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest(http.MethodPost, unihubDeviceBase()+path, bytes.NewReader(buf))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := oidcHTTPClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, err
}

// clawRawJSON 把 unihub 的原始 JSON 原样透传给前端（Data 字段承载其结构），
// envelope 外壳与其它 /api/* 一致。error 键提到 message（前端按 message 判错）。
func clawRawJSON(w http.ResponseWriter, status int, raw []byte) {
	var data interface{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &data)
	}
	message := ""
	if m, ok := data.(map[string]interface{}); ok {
		if e, ok := m["error"].(string); ok {
			message = e
			delete(m, "error")
		}
	}
	code := status
	if status >= http.StatusOK && status < http.StatusMultipleChoices {
		// 2xx 一律按成功业务码 200 返回：unihub 的 checkout 等接口会返回 201 Created，
		// 前端统一以 envelope.code === 200 判成功，直接透传 201 会被误判成失败。
		code = http.StatusOK
		message = ""
	} else if message == "" {
		message = "request_failed"
	}
	clawJSON(w, status, code, message, data)
}

// ClawUnifiedRegisterStart POST /api/auth/unified/register/send
// body {identifierType: "email"|"phone", identifier}。注册验证码发送。
func (h *Handler) ClawUnifiedRegisterSend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IdentifierType string `json:"identifierType"`
		Identifier     string `json:"identifier"`
		ReferralCode   string `json:"referralCode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	identifierType := strings.TrimSpace(req.IdentifierType)
	identifier := strings.TrimSpace(req.Identifier)
	if (identifierType != "email" && identifierType != "phone") || identifier == "" {
		clawJSON(w, 400, 400, "请填写正确的邮箱或手机号", nil)
		return
	}
	appID, _, _ := unihubExchangeConfig()
	if appID == "" {
		clawJSON(w, 503, 503, "统一登录未配置", nil)
		return
	}
	payload := map[string]interface{}{
		"appId": appID, "intent": "register", "identifierType": identifierType, "identifier": identifier,
	}
	if rc := strings.TrimSpace(req.ReferralCode); rc != "" {
		payload["referralCode"] = rc
	}
	status, raw, err := unihubDevicePost("/api/device/native/code/send", payload)
	if err != nil {
		slog.Warn("unified register: code send", "error", err)
		clawJSON(w, 502, 502, "验证码发送失败，请稍后重试", nil)
		return
	}
	// 透传 unihub 的响应（verificationId / requirePassword / resendAfter）与错误。
	clawRawJSON(w, status, raw)
}

// ClawUnifiedRegisterResend POST /api/auth/unified/register/resend
func (h *Handler) ClawUnifiedRegisterResend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VerificationID string `json:"verificationId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	if strings.TrimSpace(req.VerificationID) == "" {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	appID, _, _ := unihubExchangeConfig()
	if appID == "" {
		clawJSON(w, 503, 503, "统一登录未配置", nil)
		return
	}
	status, raw, err := unihubDevicePost("/api/device/native/code/resend", map[string]interface{}{
		"appId": appID, "verificationId": req.VerificationID,
	})
	if err != nil {
		slog.Warn("unified register: code resend", "error", err)
		clawJSON(w, 502, 502, "验证码重发失败，请稍后重试", nil)
		return
	}
	clawRawJSON(w, status, raw)
}

// ClawUnifiedRegisterVerify POST /api/auth/unified/register/verify
// body {verificationId, code, password}。验证通过即注册完成并直接登录：
// unihub 侧返回 issued accessToken，我们换取 userId 建号/取号 + 签融云 token，
// 返回标准 LoginResult（与登录接口同形状），用户注册完直接进站。
func (h *Handler) ClawUnifiedRegisterVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VerificationID string `json:"verificationId"`
		Code           string `json:"code"`
		Password       string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	if strings.TrimSpace(req.VerificationID) == "" || strings.TrimSpace(req.Code) == "" || req.Password == "" {
		clawJSON(w, 400, 400, "请填写验证码和密码", nil)
		return
	}
	appID, _, _ := unihubExchangeConfig()
	if appID == "" {
		clawJSON(w, 503, 503, "统一登录未配置", nil)
		return
	}
	status, raw, err := unihubDevicePost("/api/device/native/code/verify", map[string]interface{}{
		"appId": appID, "verificationId": req.VerificationID, "code": req.Code, "password": req.Password,
	})
	if err != nil {
		slog.Warn("unified register: verify", "error", err)
		clawJSON(w, 502, 502, "注册失败，请稍后重试", nil)
		return
	}
	if status != http.StatusOK {
		// 验证码错误/密码不合策略等：透传 unihub 的错误码与字段（如 password_issues）。
		clawRawJSON(w, status, raw)
		return
	}
	outcome, err := parseUnihubAuthOutcome(raw)
	if err != nil {
		slog.Warn("unified register: unexpected verify response", "error", err)
		clawJSON(w, 502, 502, "注册失败，请稍后重试", nil)
		return
	}
	switch outcome.Status {
	case "issued":
		h.completeUnifiedDeviceLogin(w, r, outcome.AccessToken, nil, nil)
	case "account_required":
		respondUnifiedAccountChoice(w, outcome)
	default:
		slog.Warn("unified register: unexpected verify status", "status", outcome.Status)
		clawJSON(w, 502, 502, "注册失败，请稍后重试", nil)
	}
}

// ---- 验证码登录：手机号在 unihub 侧只开了验证码（密码登录已放开，但保留
// 验证码登录作为无密码入口），邮箱同样可用。与注册流同形：send → verify。

// ClawUnifiedCodeSend POST /api/auth/unified/code/send
// body {identifierType: "email"|"phone", identifier}。登录验证码发送（intent=login）。
func (h *Handler) ClawUnifiedCodeSend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IdentifierType string `json:"identifierType"`
		Identifier     string `json:"identifier"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	identifierType := strings.TrimSpace(req.IdentifierType)
	identifier := strings.TrimSpace(req.Identifier)
	if (identifierType != "email" && identifierType != "phone") || identifier == "" {
		clawJSON(w, 400, 400, "请填写正确的邮箱或手机号", nil)
		return
	}
	appID, _, _ := unihubExchangeConfig()
	if appID == "" {
		clawJSON(w, 503, 503, "统一登录未配置", nil)
		return
	}
	status, raw, err := unihubDevicePost("/api/device/native/code/send", map[string]interface{}{
		"appId": appID, "intent": "login", "identifierType": identifierType, "identifier": identifier,
	})
	if err != nil {
		slog.Warn("unified code login: send", "error", err)
		clawJSON(w, 502, 502, "验证码发送失败，请稍后重试", nil)
		return
	}
	clawRawJSON(w, status, raw)
}

// ClawUnifiedCodeLogin POST /api/auth/unified/code/login
// body {verificationId, code}。校验通过即登录（账号不存在时由 unihub 侧拒绝，
// 我们不做静默注册——注册走注册流），返回标准 LoginResult。
func (h *Handler) ClawUnifiedCodeLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		VerificationID string `json:"verificationId"`
		Code           string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	if strings.TrimSpace(req.VerificationID) == "" || strings.TrimSpace(req.Code) == "" {
		clawJSON(w, 400, 400, "请填写验证码", nil)
		return
	}
	appID, _, _ := unihubExchangeConfig()
	if appID == "" {
		clawJSON(w, 503, 503, "统一登录未配置", nil)
		return
	}
	status, raw, err := unihubDevicePost("/api/device/native/code/verify", map[string]interface{}{
		"appId": appID, "verificationId": req.VerificationID, "code": req.Code,
	})
	if err != nil {
		slog.Warn("unified code login: verify", "error", err)
		clawJSON(w, 502, 502, "登录失败，请稍后重试", nil)
		return
	}
	if status != http.StatusOK {
		clawRawJSON(w, status, raw)
		return
	}
	outcome, err := parseUnihubAuthOutcome(raw)
	if err != nil {
		slog.Warn("unified code login: unexpected verify response", "error", err)
		clawJSON(w, 502, 502, "登录失败，请稍后重试", nil)
		return
	}
	switch outcome.Status {
	case "issued":
		h.completeUnifiedDeviceLogin(w, r, outcome.AccessToken, nil, nil)
	case "account_required":
		respondUnifiedAccountChoice(w, outcome)
	default:
		slog.Warn("unified code login: unexpected verify status", "status", outcome.Status)
		clawJSON(w, 502, 502, "登录失败，请稍后重试", nil)
	}
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// unifiedStateClaims 是 OIDC state 的载荷：一次性 nonce + 过期时间，整体 HMAC 签名。
type unifiedStateClaims struct {
	Nonce string `json:"n"`
	Exp   int64  `json:"e"`
}

func unifiedSignState(secret []byte, claims unifiedStateClaims) (string, error) {
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func unifiedVerifyState(secret []byte, token string, now time.Time) (unifiedStateClaims, error) {
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || payload == "" || sig == "" {
		return unifiedStateClaims{}, errAssertionMalformed
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(payload))
	if !hmac.Equal([]byte(sig), []byte(base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))) {
		return unifiedStateClaims{}, errAssertionSignature
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return unifiedStateClaims{}, errAssertionMalformed
	}
	var claims unifiedStateClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return unifiedStateClaims{}, errAssertionMalformed
	}
	if now.Unix() > claims.Exp || claims.Nonce == "" {
		return unifiedStateClaims{}, errAssertionExpired
	}
	return claims, nil
}

// ClawUnihubOIDCStart GET /auth/unihub/start —— 生成 state + PKCE verifier，
// verifier 放 HttpOnly cookie，302 到 unihub authorize。
func (h *Handler) ClawUnihubOIDCStart(w http.ResponseWriter, r *http.Request) {
	// 简化授权码流（unihub /login + Basic 兑换）已配置时优先走它；否则落到
	// 标准 OIDC。两者回调同路径 /api/auth/unihub/callback，code 处理互斥。
	if appID, clientSecret, exchangeURL := unihubExchangeConfig(); appID != "" && clientSecret != "" {
		h.clawUnihubSimpleStart(w, r, exchangeURL)
		return
	}
	cfg, err := loadUnihubOIDCConfig()
	if err != nil {
		slog.Warn("unified identity: oidc start config", "error", err)
		unifiedLoginFail(w, r, "oidc_not_configured")
		return
	}
	verifier, err := unifiedRandomURLSafe(32)
	if err != nil {
		unifiedLoginFail(w, r, "oidc_start_failed")
		return
	}
	nonce, err := unifiedRandomURLSafe(16)
	if err != nil {
		unifiedLoginFail(w, r, "oidc_start_failed")
		return
	}
	state, err := unifiedSignState(unihubStateSecret(), unifiedStateClaims{
		Nonce: nonce,
		Exp:   time.Now().Add(10 * time.Minute).Unix(),
	})
	if err != nil {
		unifiedLoginFail(w, r, "oidc_start_failed")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "unihub_oidc_pkce",
		Value:    verifier,
		Path:     "/auth/unihub",
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600,
	})
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", cfg.RedirectURI)
	q.Set("scope", "openid profile email")
	q.Set("state", state)
	q.Set("code_challenge", unifiedPKCEChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	sep := "?"
	if strings.Contains(cfg.AuthorizeURL, "?") {
		sep = "&"
	}
	http.Redirect(w, r, cfg.AuthorizeURL+sep+q.Encode(), http.StatusFound)
}

// ==========================================================================
// 简化授权码流：unihub /login 302 → 回调 code → HTTP Basic 兑换 userId。
// 回调地址用站点域名（agentsbb.quukk.com）：裸 IP 443 无公网入站（域名走
// 47.108.85.222 的 CLB 按 SNI 分流），IP 直连 TLS 会被运营商/NAT 掐断。
// ==========================================================================

// clawUnihubSimpleStart 生成 HMAC state（302 一次性）并跳转 unihub /login。
// redirect_uri 必须与 unihub 应用登记白名单逐字一致。
func (h *Handler) clawUnihubSimpleStart(w http.ResponseWriter, r *http.Request, exchangeURL string) {
	redirectURI := strings.TrimSpace(os.Getenv("UNIHUB_OIDC_REDIRECT_URI"))
	if redirectURI == "" {
		slog.Warn("unified identity: simple flow missing redirect uri")
		unifiedLoginFail(w, r, "oidc_not_configured")
		return
	}
	nonce, err := unifiedRandomURLSafe(16)
	if err != nil {
		unifiedLoginFail(w, r, "oidc_start_failed")
		return
	}
	state, err := unifiedSignState(unihubStateSecret(), unifiedStateClaims{
		Nonce: nonce,
		Exp:   time.Now().Add(10 * time.Minute).Unix(),
	})
	if err != nil {
		unifiedLoginFail(w, r, "oidc_start_failed")
		return
	}
	loginURL := strings.TrimRight(strings.TrimSpace(os.Getenv("UNIHUB_LOGIN_URL")), "/")
	if loginURL == "" {
		loginURL = "https://unihub.quukk.com/login"
	}
	q := url.Values{}
	q.Set("app_id", strings.TrimSpace(os.Getenv("UNIHUB_APP_ID")))
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	http.Redirect(w, r, loginURL+"?"+q.Encode(), http.StatusFound)
}

// unihubIDClaims 从 id_token 取身份字段；内嵌 JWT 标准注册声明用于核 exp/iss/aud。
type unihubIDClaims struct {
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	Name          string `json:"name"`
	PreferredName string `json:"preferred_username"`
	jwt.RegisteredClaims
}

// jwksCache 缓存 JWKS 公钥 5 分钟，避免每次回调都拉一遍。
var (
	jwksMu        sync.Mutex
	jwksKeys      = map[string]*rsa.PublicKey{}
	jwksFetchedAt time.Time
)

func fetchUnihubJWK(jwksURL, kid string) (*rsa.PublicKey, error) {
	jwksMu.Lock()
	defer jwksMu.Unlock()
	if time.Since(jwksFetchedAt) > 5*time.Minute || len(jwksKeys) == 0 {
		resp, err := oidcHTTPClient.Get(jwksURL)
		if err != nil {
			return nil, fmt.Errorf("jwks fetch: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("jwks status %d", resp.StatusCode)
		}
		var doc struct {
			Keys []struct {
				Kty string `json:"kty"`
				Kid string `json:"kid"`
				N   string `json:"n"`
				E   string `json:"e"`
				Use string `json:"use"`
			} `json:"keys"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
			return nil, fmt.Errorf("jwks decode: %w", err)
		}
		fresh := map[string]*rsa.PublicKey{}
		for _, k := range doc.Keys {
			if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") {
				continue
			}
			nb, err := base64.RawURLEncoding.DecodeString(k.N)
			if err != nil {
				continue
			}
			eb, err := base64.RawURLEncoding.DecodeString(k.E)
			if err != nil || len(eb) == 0 || len(eb) > 4 {
				continue
			}
			var e uint64
			for _, b := range eb {
				e = e<<8 | uint64(b)
			}
			fresh[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: int(e)}
		}
		jwksKeys = fresh
		jwksFetchedAt = time.Now()
	}
	key := jwksKeys[kid]
	if key == nil {
		return nil, fmt.Errorf("jwks kid %q not found", kid)
	}
	return key, nil
}

func verifyUnihubIDToken(cfg unihubOIDCConfig, raw string) (unihubIDClaims, error) {
	var claims unihubIDClaims
	keyfunc := func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, fmt.Errorf("unexpected signing method %v", t.Header["alg"])
		}
		kid, _ := t.Header["kid"].(string)
		return fetchUnihubJWK(cfg.JWKSURL, kid)
	}
	_, err := jwt.ParseWithClaims(raw, &claims, keyfunc,
		jwt.WithIssuer(cfg.Issuer),
		jwt.WithAudience(cfg.ClientID),
		jwt.WithValidMethods([]string{"RS256"}),
	)
	if err != nil {
		return unihubIDClaims{}, err
	}
	if claims.Sub == "" {
		return unihubIDClaims{}, errors.New("id_token missing sub")
	}
	return claims, nil
}

func exchangeUnihubCode(cfg unihubOIDCConfig, code, verifier string) (string, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", cfg.RedirectURI)
	form.Set("client_id", cfg.ClientID)
	form.Set("code_verifier", verifier)
	if cfg.ClientSecret != "" {
		form.Set("client_secret", cfg.ClientSecret)
	}
	resp, err := oidcHTTPClient.PostForm(cfg.TokenURL, form)
	if err != nil {
		return "", fmt.Errorf("token exchange: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<12))
		return "", fmt.Errorf("token exchange status %d: %s", resp.StatusCode, string(b))
	}
	var tr struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return "", fmt.Errorf("token decode: %w", err)
	}
	if tr.IDToken == "" {
		return "", errors.New("token response missing id_token")
	}
	return tr.IDToken, nil
}

// ClawUnihubOIDCCallback GET /auth/unihub/callback?code=...&state=...
func (h *Handler) ClawUnihubOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if e := r.URL.Query().Get("error"); e != "" {
		unifiedLoginFail(w, r, "oidc_"+e)
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if code == "" || state == "" {
		unifiedLoginFail(w, r, "oidc_bad_callback")
		return
	}
	sc, err := unifiedVerifyState(unihubStateSecret(), state, time.Now())
	if err != nil {
		slog.Warn("unified identity: oidc state rejected", "error", err)
		unifiedLoginFail(w, r, "oidc_bad_state")
		return
	}
	if unifiedNonceSeen("state:"+sc.Nonce, time.Unix(sc.Exp, 0), time.Now()) {
		unifiedLoginFail(w, r, "oidc_replayed_state")
		return
	}
	// 简化流：配置了 Basic 兑换凭据时走它，无需 PKCE cookie / id_token。
	if appID, clientSecret, exchangeURL := unihubExchangeConfig(); appID != "" && clientSecret != "" {
		userID, err := exchangeUnihubUserID(appID, clientSecret, exchangeURL, code, strings.TrimSpace(os.Getenv("UNIHUB_OIDC_REDIRECT_URI")))
		if err != nil {
			slog.Warn("unified identity: unihub code exchange", "error", err)
			unifiedLoginFail(w, r, "oidc_token_failed")
			return
		}
		h.unifiedLoginRedirect(w, r, userID, "", "")
		return
	}
	cookie, err := r.Cookie("unihub_oidc_pkce")
	if err != nil || cookie.Value == "" {
		unifiedLoginFail(w, r, "oidc_missing_pkce")
		return
	}
	cfg, err := loadUnihubOIDCConfig()
	if err != nil {
		unifiedLoginFail(w, r, "oidc_not_configured")
		return
	}
	idToken, err := exchangeUnihubCode(cfg, code, cookie.Value)
	if err != nil {
		slog.Warn("unified identity: oidc token exchange", "error", err)
		unifiedLoginFail(w, r, "oidc_token_failed")
		return
	}
	claims, err := verifyUnihubIDToken(cfg, idToken)
	if err != nil {
		slog.Warn("unified identity: id_token rejected", "error", err)
		unifiedLoginFail(w, r, "oidc_bad_id_token")
		return
	}
	name := claims.Name
	if name == "" {
		name = claims.PreferredName
	}
	if name == "" {
		name = claims.Email
	}
	h.unifiedLoginRedirect(w, r, claims.Sub, name, claims.Email)
}

// ==========================================================================
// 统一身份账密登录：认证在 unihub 完成，本地只做账号映射与权限
// ==========================================================================

// ClawUnifiedLogin POST /api/auth/unified/login
// body {identifier, password} —— 前端登录框的账密原样转发。认证在 unihub
// （Device API）完成，本地按 unihub userId 幂等建号/取号后签发融云 token，
// 返回与 /api/login 完全相同的 LoginResult 形状，前端零改动接入。
// 注意：账号归属 app_id=unihub（与 OIDC/断言登录同一空间），密码不落本地库
// （claw_im_users 里是随机占位哈希），改密码走 unihub 找回密码页。
func (h *Handler) ClawUnifiedLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Identifier string `json:"identifier"`
		Password   string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求参数错误", nil)
		return
	}
	identifier := strings.TrimSpace(req.Identifier)
	if identifier == "" || req.Password == "" {
		clawJSON(w, 400, 400, "账号和密码不能为空", nil)
		return
	}
	appID, _, _ := unihubExchangeConfig()
	if appID == "" {
		clawJSON(w, 503, 503, "统一登录未配置", nil)
		return
	}
	outcome, err := unihubDeviceLoginOutcome(appID, identifier, req.Password)
	if err != nil {
		// 认证失败统一报「账号或密码错误」，不区分 unihub 侧的具体原因，
		// 避免向调用方泄露平台内部状态。
		slog.Warn("unified login: unihub auth failed", "identifier", identifier, "error", err)
		clawJSON(w, 401, 401, "账号或密码错误", nil)
		return
	}
	switch outcome.Status {
	case "issued":
		h.completeUnifiedDeviceLogin(w, r, outcome.AccessToken, nil, nil)
	case "account_required":
		// 多账户（个人 + 企业）：密码登录阶段顺手为全部身份预取设备令牌，
		// authorizationId 用一次性事务号承载预取令牌；前端选择后调 authorize
		// 完成登录，之后切换身份可直接复用令牌实现一键切换。
		accounts := normalizeUnihubAccounts(outcome.Accounts)
		if tokens, ok := prefetchUnifiedAccountTokens(appID, identifier, req.Password, outcome, accounts); ok {
			if txnID, err := putUnifiedPendingLogin(accounts, tokens); err == nil {
				respondUnifiedAccountChoiceWithAuthID(w, outcome, txnID)
				return
			}
		}
		respondUnifiedAccountChoice(w, outcome)
	default:
		slog.Warn("unified login: unexpected auth status", "status", outcome.Status)
		clawJSON(w, 401, 401, "账号或密码错误", nil)
	}
}
