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

// unihubIDClaims 从 id_token 取身份字段；内嵌 JWT 标准注册声明用于核 exp/iss/aud。
type unihubIDClaims struct {
	Sub            string `json:"sub"`
	Email          string `json:"email"`
	Name           string `json:"name"`
	PreferredName  string `json:"preferred_username"`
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
