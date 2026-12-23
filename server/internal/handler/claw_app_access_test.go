package handler

// 外部应用接入（犇马）的用例。
//
// 真实数据库部分只覆盖「建号幂等」这条不可回退的语义：同一 (appId, externalUserId)
// 反复 init 必须是同一个虾说一气账号，且显示名能更新。token 发放走融云，测试环境没有
// 融云凭据，所以不在端点层断言 —— 那一段复用既有登录策略（clawResolveLoginToken），
// 由登录用例覆盖。

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/integrations/rongcloud"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
)

func TestClawAppUserIDIsDeterministicAndSafe(t *testing.T) {
	first := clawAppUserID("benma", "user-1")
	second := clawAppUserID("benma", "user-1")
	if first != second {
		t.Fatalf("derivation not deterministic: %q vs %q", first, second)
	}
	// 外部 id 里有分隔符 / 大小写不同 / 很长时都不能撞车。
	cases := []struct{ app, ext string }{
		{"benma", "user_1"},
		{"benma", "user-2"},
		{"benma2", "user-1"},
		{"benma", "USER-1"},
		{"benma", string(make([]byte, 200))},
	}
	seen := map[string]string{first: "benma/user-1"}
	for _, c := range cases {
		id := clawAppUserID(c.app, c.ext)
		if len(id) > 64 {
			t.Fatalf("derived id too long for rongcloud: %d", len(id))
		}
		if !clawAppIDPattern.MatchString(c.app) {
			continue
		}
		key := c.app + "/" + c.ext
		if prev, ok := seen[id]; ok && prev != key {
			t.Fatalf("collision: %q and %q -> %q", prev, key, id)
		}
		seen[id] = key
	}
}

func TestClawAppIDPattern(t *testing.T) {
	valid := []string{"benma", "superwagie", "app1", "bm-2", "bm_3"}
	for _, id := range valid {
		if !clawAppIDPattern.MatchString(id) {
			t.Fatalf("%q should be a valid app id", id)
		}
	}
	// 大写、点号、空格、超长都拒 —— 这些会进 user_id 或日志，放开只会引来转义问题。
	invalid := []string{"Benma", "bm.app", "bm app", "a", "-bm", "bm!", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	for _, id := range invalid {
		if clawAppIDPattern.MatchString(id) {
			t.Fatalf("%q must be rejected", id)
		}
	}
}

func TestClawAppRateLimiterIsPerApp(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	limiter := newClawAppRateLimiter()
	limiter.now = func() time.Time { return clock }

	if !limiter.allow("app-a", 2) || !limiter.allow("app-a", 2) {
		t.Fatal("burst of 2 should pass")
	}
	if limiter.allow("app-a", 2) {
		t.Fatal("third call in the same second must be rejected")
	}
	// 另一个应用有自己的桶。
	if !limiter.allow("app-b", 2) {
		t.Fatal("buckets must be per app")
	}
	// rate_per_min <= 0 = 该应用不限流。
	if !limiter.allow("app-c", 0) {
		t.Fatal("perMinute<=0 must disable limiting for that app")
	}
	// 一分钟后回满。
	clock = clock.Add(time.Minute)
	if !limiter.allow("app-a", 2) {
		t.Fatal("tokens should refill after a minute")
	}
}

func TestClawAppRateLimiterFollowsRateChange(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	limiter := newClawAppRateLimiter()
	limiter.now = func() time.Time { return clock }

	// 先按 1/min 耗完。
	_ = limiter.allow("app-a", 1)
	if limiter.allow("app-a", 1) {
		t.Fatal("second call with rate 1 should be rejected")
	}
	// 管理端把速率调大后按新速率补充 —— 不是「立刻白送一桶」，而是下一秒就按
	// 120/min 补（1 秒 = 2 个令牌），不需要重启进程。
	clock = clock.Add(time.Second)
	if !limiter.allow("app-a", 120) {
		t.Fatal("rate change must take effect on the next refill")
	}
}

func TestClawAppWebBaseURLPrefersDedicatedEnv(t *testing.T) {
	t.Setenv("CLAW_APP_WEB_BASE_URL", "https://window.example/")
	t.Setenv("MULTICA_APP_URL", "https://app.example")
	if got := clawAppWebBaseURL(); got != "https://window.example" {
		t.Fatalf("got %q, want the dedicated base with trailing slash trimmed", got)
	}
	t.Setenv("CLAW_APP_WEB_BASE_URL", "")
	if got := clawAppWebBaseURL(); got != "https://app.example" {
		t.Fatalf("fallback got %q", got)
	}
}

// 建号幂等：同一个外部用户两次 init 只产生一个虾说一气账号，显示名以最后一次为准。
func TestClawAppEnsureUserIsIdempotent(t *testing.T) {
	if testHandler == nil || testHandler.DB == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	h := *testHandler
	appID := "testapp"
	externalID := "ext-" + time.Now().Format("150405.000000000")
	userID := clawAppUserID(appID, externalID)

	t.Cleanup(func() {
		dbfx.Exec(t, `DELETE FROM claw_app_identities WHERE app_id=$1 AND external_user_id=$2`, appID, externalID)
		dbfx.Exec(t, `DELETE FROM claw_im_users WHERE user_id=$1`, userID)
	})
	dbfx.Exec(t, `DELETE FROM claw_app_identities WHERE app_id=$1 AND external_user_id=$2`, appID, externalID)
	dbfx.Exec(t, `DELETE FROM claw_im_users WHERE user_id=$1`, userID)

	ctx := context.Background()
	first, err := h.clawAppEnsureUser(ctx, appID, externalID, "犇马-小张", "")
	if err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	if !first.IsNew {
		t.Fatal("first ensure must report a new account")
	}
	if first.UserID != userID {
		t.Fatalf("user id = %q, want derived %q", first.UserID, userID)
	}
	if first.Nickname != "犇马-小张" {
		t.Fatalf("nickname = %q", first.Nickname)
	}

	second, err := h.clawAppEnsureUser(ctx, appID, externalID, "犇马-张三", "")
	if err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if second.IsNew {
		t.Fatal("second ensure must hit the existing account")
	}
	if second.UserID != first.UserID {
		t.Fatalf("second ensure created a different account: %q vs %q", second.UserID, first.UserID)
	}
	if second.Nickname != "犇马-张三" {
		t.Fatalf("display name not updated: %q", second.Nickname)
	}

	// 空显示名不能把已有昵称抹掉（窗口重开时对方可能只传 externalUserId）。
	third, err := h.clawAppEnsureUser(ctx, appID, externalID, "", "")
	if err != nil {
		t.Fatalf("third ensure: %v", err)
	}
	if third.Nickname != "犇马-张三" {
		t.Fatalf("blank displayName wiped the nickname: %q", third.Nickname)
	}

	var identities int
	if err := h.DB.QueryRow(ctx,
		`SELECT count(*) FROM claw_app_identities WHERE app_id=$1 AND external_user_id=$2`,
		appID, externalID,
	).Scan(&identities); err != nil {
		t.Fatalf("count identities: %v", err)
	}
	if identities != 1 {
		t.Fatalf("identity rows = %d, want 1", identities)
	}
}

// 未在册的应用凭据必须 401，且不建任何账号。
func TestClawAppAuthRejectsUnknownApp(t *testing.T) {
	if testHandler == nil || testHandler.DB == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	h := *testHandler
	req := httptest.NewRequest(http.MethodPost, "/api/claw/app/session/init", strings.NewReader(`{}`))
	req.Header.Set("X-App-Id", "nosuchapp")
	req.Header.Set("X-App-Secret", "whatever")
	if _, err := h.clawAppAuth(req); err == nil {
		t.Fatal("unknown app must be rejected")
	}
	// 缺头同样拒绝。
	empty := httptest.NewRequest(http.MethodPost, "/api/claw/app/session/init", strings.NewReader(`{}`))
	if _, err := h.clawAppAuth(empty); err == nil {
		t.Fatal("missing headers must be rejected")
	}
}

// ---- session/init 契约测试 ------------------------------------------------

const clawAppTestSecret = "test-claw-app-secret"

func clawAppSecretHash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// seedClawAppClient 写一行 claw_app_clients 并在用例结束后清掉。
func seedClawAppClient(t *testing.T, appID, secret, status string, ratePerMin int) {
	t.Helper()
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	dbfx.Cleanup(t, `DELETE FROM claw_app_clients WHERE app_id=$1`, appID)
	dbfx.Exec(t, `DELETE FROM claw_app_clients WHERE app_id=$1`, appID)
	dbfx.Exec(t, `
		INSERT INTO claw_app_clients (app_id, app_secret_hash, name, status, rate_per_min)
		VALUES ($1, $2, 'claw-app-test', $3, $4)`,
		appID, clawAppSecretHash(secret), status, ratePerMin)
}

// cleanupClawAppIdentity 删除测试建出的外部身份及其账号，覆盖重复执行。
func cleanupClawAppIdentity(t *testing.T, appID, externalID string) {
	t.Helper()
	userID := clawAppUserID(appID, externalID)
	dbfx.Cleanup(t, `DELETE FROM claw_app_identities WHERE app_id=$1 AND external_user_id=$2`, appID, externalID)
	dbfx.Cleanup(t, `DELETE FROM claw_im_users WHERE user_id=$1`, userID)
	dbfx.Exec(t, `DELETE FROM claw_app_identities WHERE app_id=$1 AND external_user_id=$2`, appID, externalID)
	dbfx.Exec(t, `DELETE FROM claw_im_users WHERE user_id=$1`, userID)
}

func clawAppInitRequest(appID, secret string, body any) *http.Request {
	req := testutil.JSONRequest(http.MethodPost, "/api/claw/app/session/init", body)
	return testutil.WithHeaders(req, "X-App-Id", appID, "X-App-Secret", secret)
}

func wantClawAppNoStore(t *testing.T, resp *testutil.Response) {
	t.Helper()
	if got := resp.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("response status %d: Cache-Control = %q, want no-store", resp.Code, got)
	}
}

type fakeRongCloudService struct {
	server *httptest.Server
	mu     sync.Mutex
	calls  int
	last   map[string][]string
	token  string
	vary   bool
}

func startFakeRongCloud(t *testing.T, token string) *fakeRongCloudService {
	t.Helper()
	return startFakeRongCloudWith(t, token, false)
}

// startVaryingFakeRongCloud returns a different token on every mint call, so a
// duplicate mint shows up as divergent tokens in concurrent responses.
func startVaryingFakeRongCloud(t *testing.T, prefix string) *fakeRongCloudService {
	t.Helper()
	return startFakeRongCloudWith(t, prefix, true)
}

func startFakeRongCloudWith(t *testing.T, token string, vary bool) *fakeRongCloudService {
	t.Helper()
	f := &fakeRongCloudService{token: token, vary: vary}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.calls++
		f.last = r.PostForm
		tok := f.token
		if f.vary {
			tok = fmt.Sprintf("%s-%d", f.token, f.calls)
		}
		f.mu.Unlock()
		if r.URL.Path != "/user/getToken.json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "token": tok})
	}))
	t.Cleanup(f.server.Close)
	t.Setenv("CLAW_RONG_API_BASE", f.server.URL)
	return f
}

func (f *fakeRongCloudService) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeRongCloudService) lastFormValue(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if vals := f.last[key]; len(vals) > 0 {
		return vals[0]
	}
	return ""
}

// wireTestRongCloudInstall 在测试库里装一条 active 的融云安装行，供 client_imed
// token mint 走到按 CLAW_RONG_API_BASE 启动的假融云服务。
func wireTestRongCloudInstall(t *testing.T, h *Handler, appKey, appSecret string) {
	t.Helper()
	box, err := secretbox.New(make([]byte, secretbox.KeySize))
	if err != nil {
		t.Fatalf("secretbox.New: %v", err)
	}
	sealed, err := box.Seal([]byte(appSecret))
	if err != nil {
		t.Fatalf("seal app secret: %v", err)
	}
	agentID := createHandlerTestAgent(t, "claw-app-rong-"+t.Name(), nil)
	config := fmt.Sprintf(`{"app_key":%q,"app_secret_encrypted":%q,"system_node_id":"test-node"}`,
		appKey, base64.StdEncoding.EncodeToString(sealed))
	var instID string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO channel_installation (workspace_id, agent_id, channel_type, config, status, installer_user_id)
		VALUES ($1, $2, 'rongcloud', $3::jsonb, 'active', $4)
		RETURNING id`,
		testWorkspaceID, agentID, config, testUserID).Scan(&instID); err != nil {
		t.Fatalf("create rongcloud installation: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM channel_installation WHERE id=$1`, instID)
	})
	h.RongCloudInstall = rongcloud.NewInstallService(testHandler.Queries, box, nil)
}

type clawAppInitEnvelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		UserID      string `json:"userId"`
		Username    string `json:"username"`
		Nickname    string `json:"nickname"`
		PortraitURI string `json:"portraitUri"`
		Token       string `json:"token"`
		Created     bool   `json:"created"`
	} `json:"data"`
}

// 已有非空 token 时必须原样复用：即便完全不配置融云（mint 必然 500），
// 端点也要 200 返回库里的旧 token，且不回写/不重签。
func TestClawAppInitSessionReusesStoredTokenWithoutMint(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	h := *testHandler
	h.RongCloudInstall = nil
	appID := "test-claw-reuse"
	secret := clawAppTestSecret
	seedClawAppClient(t, appID, secret, "active", 0)
	externalID := strings.Repeat("u", 200) // 200 字节边界应放行
	cleanupClawAppIdentity(t, appID, externalID)
	displayName := strings.Repeat("字", 64) // 64 rune 边界应放行
	avatarURL := strings.Repeat("a", 2048) // 2048 字节边界应放行

	ctx := context.Background()
	if _, err := h.clawAppEnsureUser(ctx, appID, externalID, "", ""); err != nil {
		t.Fatalf("seed ensure user: %v", err)
	}
	const storedToken = "tok-stored-existing"
	dbfx.Exec(t, `UPDATE claw_im_users SET rongcloud_token=$1 WHERE user_id=$2`,
		storedToken, clawAppUserID(appID, externalID))

	env := testutil.Call(t, h.ClawAppInitSession,
		clawAppInitRequest(appID, secret, map[string]string{
			"externalUserId": externalID,
			"displayName":    displayName,
			"avatarUrl":      avatarURL,
		})).Want(http.StatusOK)
	wantClawAppNoStore(t, env)
	body := env.Map()
	if got, _ := body["code"].(float64); got != 200 {
		t.Fatalf("envelope code = %v, want 200; body=%s", body["code"], env.Text())
	}
	if got, _ := body["message"].(string); got != "ok" {
		t.Fatalf("envelope message = %q, want ok", got)
	}
	var out clawAppInitEnvelope
	env.JSON(&out)
	if out.Data.Token != storedToken {
		t.Fatalf("token = %q, want stored %q (must not re-mint)", out.Data.Token, storedToken)
	}
	wantUserID := clawAppUserID(appID, externalID)
	if out.Data.UserID != wantUserID || out.Data.Username != wantUserID {
		t.Fatalf("user identity = %+v, want userId/username %q", out.Data, wantUserID)
	}
	if out.Data.Nickname != displayName {
		t.Fatalf("nickname = %q, want 64-rune displayName", out.Data.Nickname)
	}
	if out.Data.PortraitURI != avatarURL {
		t.Fatal("2048-byte avatarUrl should be accepted and returned")
	}
	if out.Data.Created {
		t.Fatal("pre-seeded account must return created=false")
	}
	var after string
	if err := testPool.QueryRow(ctx,
		`SELECT COALESCE(rongcloud_token,'') FROM claw_im_users WHERE user_id=$1`,
		wantUserID).Scan(&after); err != nil {
		t.Fatalf("read token: %v", err)
	}
	if after != storedToken {
		t.Fatalf("stored token changed: %q -> %q", storedToken, after)
	}

	// 不传 displayName 的重复 init 不能抹掉刚更新的昵称，token 仍复用。
	env2 := testutil.Call(t, h.ClawAppInitSession,
		clawAppInitRequest(appID, secret, map[string]string{"externalUserId": "  " + externalID + "  "})).
		Want(http.StatusOK)
	wantClawAppNoStore(t, env2)
	var out2 clawAppInitEnvelope
	env2.JSON(&out2)
	if out2.Data.Token != storedToken || out2.Data.Nickname != displayName || out2.Data.Created {
		t.Fatalf("repeat init = %+v, want stored token/nickname and created=false", out2.Data)
	}
}

// 库内 token 为空才 mint；mint 一次后回写，后续 init 复用且不再请求融云。
func TestClawAppInitSessionMintsOnlyWhenTokenMissing(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	h := *testHandler
	fake := startFakeRongCloud(t, "tok-fresh-minted")
	wireTestRongCloudInstall(t, &h, "test-rong-key", "test-rong-secret")
	appID := "test-claw-mint"
	secret := clawAppTestSecret
	seedClawAppClient(t, appID, secret, "active", 0)
	externalID := "ext-mint-" + time.Now().Format("150405.000000000")
	cleanupClawAppIdentity(t, appID, externalID)

	first := testutil.Call(t, h.ClawAppInitSession,
		clawAppInitRequest(appID, secret, map[string]string{
			"externalUserId": externalID,
			"displayName":    "小英",
			"avatarUrl":      "https://example.test/a.png",
		})).Want(http.StatusOK)
	wantClawAppNoStore(t, first)
	var firstOut clawAppInitEnvelope
	first.JSON(&firstOut)
	if firstOut.Code != 200 || firstOut.Message != "ok" {
		t.Fatalf("first envelope = %+v", firstOut)
	}
	wantUserID := clawAppUserID(appID, externalID)
	if firstOut.Data.UserID != wantUserID || firstOut.Data.Token != "tok-fresh-minted" || !firstOut.Data.Created {
		t.Fatalf("first data = %+v", firstOut.Data)
	}
	if firstOut.Data.Nickname != "小英" || firstOut.Data.PortraitURI != "https://example.test/a.png" {
		t.Fatalf("first profile = %+v", firstOut.Data)
	}
	if got := fake.callCount(); got != 1 {
		t.Fatalf("rongcloud mint calls = %d, want 1", got)
	}
	if fake.lastFormValue("userId") != wantUserID {
		t.Fatalf("mint userId = %q, want %q", fake.lastFormValue("userId"), wantUserID)
	}
	if fake.lastFormValue("name") != "小英" || fake.lastFormValue("portraitUri") != "https://example.test/a.png" {
		t.Fatalf("mint form name=%q portrait=%q", fake.lastFormValue("name"), fake.lastFormValue("portraitUri"))
	}

	second := testutil.Call(t, h.ClawAppInitSession,
		clawAppInitRequest(appID, secret, map[string]string{"externalUserId": externalID})).
		Want(http.StatusOK)
	wantClawAppNoStore(t, second)
	var secondOut clawAppInitEnvelope
	second.JSON(&secondOut)
	if secondOut.Data.Token != "tok-fresh-minted" || secondOut.Data.Created {
		t.Fatalf("second data = %+v, want reused token and created=false", secondOut.Data)
	}
	if got := fake.callCount(); got != 1 {
		t.Fatalf("repeat init re-minted: rongcloud calls = %d, want 1", got)
	}
	var stored string
	if err := testPool.QueryRow(context.Background(),
		`SELECT COALESCE(rongcloud_token,'') FROM claw_im_users WHERE user_id=$1`, wantUserID).Scan(&stored); err != nil {
		t.Fatalf("read stored token: %v", err)
	}
	if stored != "tok-fresh-minted" {
		t.Fatalf("stored token = %q, want tok-fresh-minted", stored)
	}
}

func TestClawAppInitSessionValidationContract(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	h := *testHandler
	appID := "test-claw-params"
	secret := clawAppTestSecret
	seedClawAppClient(t, appID, secret, "active", 0)
	tooLongExt := strings.Repeat("x", 201)
	cleanupClawAppIdentity(t, appID, tooLongExt)
	displayNameExt := "ext-bad-displayname-" + time.Now().Format("150405.000000000")
	cleanupClawAppIdentity(t, appID, displayNameExt)
	avatarExt := "ext-bad-avatar-" + time.Now().Format("150405.000000000")
	cleanupClawAppIdentity(t, appID, avatarExt)

	cases := []struct {
		name     string
		body     any
		wantMsg  string
		external string
	}{
		{name: "malformed json", body: `{`, wantMsg: "请求参数错误"},
		{name: "empty body", body: ``, wantMsg: "请求参数错误"},
		{name: "missing externalUserId", body: `{}`, wantMsg: "externalUserId 不能为空且不超过 200 字符"},
		{name: "blank externalUserId", body: map[string]string{"externalUserId": "   "}, wantMsg: "externalUserId 不能为空且不超过 200 字符"},
		{name: "externalUserId over 200 bytes", body: map[string]string{"externalUserId": tooLongExt}, wantMsg: "externalUserId 不能为空且不超过 200 字符", external: tooLongExt},
		{name: "displayName over 64 runes", body: map[string]string{"externalUserId": displayNameExt, "displayName": strings.Repeat("字", 65)}, wantMsg: "displayName 不超过 64 字", external: displayNameExt},
		{name: "avatarUrl over 2048 bytes", body: map[string]string{"externalUserId": avatarExt, "avatarUrl": strings.Repeat("a", 2049)}, wantMsg: "avatarUrl 不超过 2048 字符", external: avatarExt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := testutil.Call(t, h.ClawAppInitSession, clawAppInitRequest(appID, secret, tc.body)).Want(http.StatusBadRequest)
			wantClawAppNoStore(t, resp)
			body := resp.Map()
			if got, _ := body["code"].(float64); got != 400 {
				t.Fatalf("envelope code = %v, want 400; body=%s", body["code"], resp.Text())
			}
			if got, _ := body["message"].(string); got != tc.wantMsg {
				t.Fatalf("message = %q, want %q", got, tc.wantMsg)
			}
			if tc.external != "" {
				n := dbfx.Count(t, `SELECT count(*) FROM claw_app_identities WHERE app_id=$1 AND external_user_id=$2`, appID, tc.external)
				if n != 0 {
					t.Fatalf("invalid request created %d identity rows", n)
				}
			}
		})
	}
}

func TestClawAppInitSessionAuthContract(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	h := *testHandler
	appID := "test-claw-auth"
	disabledAppID := "test-claw-disabled"
	secret := clawAppTestSecret
	seedClawAppClient(t, appID, secret, "active", 0)
	seedClawAppClient(t, disabledAppID, secret, "disabled", 0)
	externalID := "ext-should-not-exist-" + time.Now().Format("150405.000000000")
	cleanupClawAppIdentity(t, appID, externalID)
	cleanupClawAppIdentity(t, disabledAppID, externalID)

	req := func(app, sec string) *http.Request {
		return clawAppInitRequest(app, sec, map[string]string{"externalUserId": externalID})
	}

	t.Run("missing headers 401", func(t *testing.T) {
		r := testutil.Call(t, h.ClawAppInitSession,
			testutil.JSONRequest(http.MethodPost, "/api/claw/app/session/init", map[string]string{"externalUserId": externalID})).
			Want(http.StatusUnauthorized)
		wantClawAppNoStore(t, r)
		if got := r.Header().Get("WWW-Authenticate"); got != `X-App-Id realm="agentsbb"` {
			t.Fatalf("WWW-Authenticate = %q", got)
		}
		body := r.Map()
		if code, _ := body["code"].(float64); code != 401 || body["message"] != "应用凭据无效" {
			t.Fatalf("envelope = %v", body)
		}
	})

	t.Run("unknown app 401", func(t *testing.T) {
		r := testutil.Call(t, h.ClawAppInitSession, req("nosuchapp", "whatever")).Want(http.StatusUnauthorized)
		wantClawAppNoStore(t, r)
		if got := r.Header().Get("WWW-Authenticate"); got != `X-App-Id realm="agentsbb"` {
			t.Fatalf("WWW-Authenticate = %q", got)
		}
		if body := r.Map(); body["code"] != float64(401) || body["message"] != "应用凭据无效" {
			t.Fatalf("envelope = %v", body)
		}
	})

	t.Run("malformed app id 401", func(t *testing.T) {
		r := testutil.Call(t, h.ClawAppInitSession, req("BadApp", secret)).Want(http.StatusUnauthorized)
		wantClawAppNoStore(t, r)
		if body := r.Map(); body["message"] != "应用凭据无效" {
			t.Fatalf("envelope = %v", body)
		}
	})

	t.Run("wrong secret 401", func(t *testing.T) {
		r := testutil.Call(t, h.ClawAppInitSession, req(appID, "wrong-secret")).Want(http.StatusUnauthorized)
		wantClawAppNoStore(t, r)
		if body := r.Map(); body["message"] != "应用凭据无效" {
			t.Fatalf("envelope = %v", body)
		}
	})

	t.Run("disabled app 403 even with wrong secret", func(t *testing.T) {
		r := testutil.Call(t, h.ClawAppInitSession, req(disabledAppID, "wrong-secret")).Want(http.StatusForbidden)
		wantClawAppNoStore(t, r)
		if got := r.Header().Get("WWW-Authenticate"); got != "" {
			t.Fatalf("disabled app must not send WWW-Authenticate, got %q", got)
		}
		body := r.Map()
		if body["code"] != float64(403) || body["message"] != "应用凭据已停用" {
			t.Fatalf("envelope = %v", body)
		}
	})

	for _, id := range []string{appID, disabledAppID} {
		if n := dbfx.Count(t, `SELECT count(*) FROM claw_app_identities WHERE app_id=$1 AND external_user_id=$2`, id, externalID); n != 0 {
			t.Fatalf("rejected auth created %d identities for app %s", n, id)
		}
	}
}

func TestClawAppInitSessionRateLimitContract(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	h := *testHandler
	appID := "test-claw-rate"
	secret := clawAppTestSecret
	seedClawAppClient(t, appID, secret, "active", 1)
	fixed := time.Unix(1_700_000_000, 0)
	limiter := newClawAppRateLimiter()
	limiter.now = func() time.Time { return fixed }
	h.ClawAppLimiter = limiter

	// 限流在解析 body 之前扣令牌，所以第一条非法 body 请求也会消耗每分钟额度。
	badBody := testutil.Call(t, h.ClawAppInitSession, clawAppInitRequest(appID, secret, `{`)).Want(http.StatusBadRequest)
	wantClawAppNoStore(t, badBody)

	limited := testutil.Call(t, h.ClawAppInitSession,
		clawAppInitRequest(appID, secret, map[string]string{"externalUserId": "never-reached"})).
		Want(http.StatusTooManyRequests)
	wantClawAppNoStore(t, limited)
	if got := limited.Header().Get("Retry-After"); got != "60" {
		t.Fatalf("Retry-After = %q, want 60", got)
	}
	body := limited.Map()
	if body["code"] != float64(429) || body["message"] != "应用调用过于频繁，请稍后重试" {
		t.Fatalf("envelope = %v", body)
	}

	// 另一个应用有独立桶，不会被动 429。
	unlimitedApp := "test-claw-rate-zero"
	seedClawAppClient(t, unlimitedApp, secret, "active", 0)
	testutil.Call(t, h.ClawAppInitSession, clawAppInitRequest(unlimitedApp, secret, `{`)).Want(http.StatusBadRequest)
	testutil.Call(t, h.ClawAppInitSession, clawAppInitRequest(unlimitedApp, secret, `{`)).Want(http.StatusBadRequest)
}

// 同一 externalUserId 并发 init：必须收敛到同一个账号与同一条映射，且返回同一
// token。并发首建时 created 不保证只有一方为 true，契约不依赖它做唯一性判断。
func TestClawAppInitSessionConcurrentIdempotency(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	h := *testHandler
	fake := startVaryingFakeRongCloud(t, "tok-concurrent")
	wireTestRongCloudInstall(t, &h, "test-rong-key", "test-rong-secret")
	appID := "test-claw-concurrent"
	secret := clawAppTestSecret
	seedClawAppClient(t, appID, secret, "active", 0)
	externalID := "ext-concurrent-" + time.Now().Format("150405.000000000")
	cleanupClawAppIdentity(t, appID, externalID)

	const n = 6
	start := make(chan struct{})
	type outcome struct {
		status       int
		body         string
		cacheControl string
	}
	results := make(chan outcome, n)
	var wg sync.WaitGroup
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			req := clawAppInitRequest(appID, secret, map[string]string{"externalUserId": externalID}).WithContext(ctx)
			rec := httptest.NewRecorder()
			h.ClawAppInitSession(rec, req)
			results <- outcome{status: rec.Code, body: rec.Body.String(), cacheControl: rec.Header().Get("Cache-Control")}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	wantUserID := clawAppUserID(appID, externalID)
	for r := range results {
		if r.status != http.StatusOK {
			t.Fatalf("concurrent init status = %d, body=%s", r.status, r.body)
		}
		if r.cacheControl != "no-store" {
			t.Fatalf("concurrent Cache-Control = %q, want no-store", r.cacheControl)
		}
		var env clawAppInitEnvelope
		if err := json.Unmarshal([]byte(r.body), &env); err != nil {
			t.Fatalf("decode concurrent response: %v body=%s", err, r.body)
		}
		if env.Data.UserID != wantUserID || env.Data.Token != "tok-concurrent-1" {
			t.Fatalf("concurrent response = %+v, want userId=%q token=tok-concurrent-1", env.Data, wantUserID)
		}
	}
	if got := fake.callCount(); got != 1 {
		t.Fatalf("concurrent mint calls = %d, want exactly 1", got)
	}
	var stored string
	if err := testPool.QueryRow(ctx,
		`SELECT COALESCE(rongcloud_token,'') FROM claw_im_users WHERE user_id=$1`, wantUserID).Scan(&stored); err != nil {
		t.Fatalf("read stored token: %v", err)
	}
	if stored != "tok-concurrent-1" {
		t.Fatalf("stored token = %q, want tok-concurrent-1", stored)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM claw_app_identities WHERE app_id=$1 AND external_user_id=$2`, appID, externalID); got != 1 {
		t.Fatalf("identity rows = %d, want 1", got)
	}
	if got := dbfx.Count(t, `SELECT count(*) FROM claw_im_users WHERE user_id=$1`, wantUserID); got != 1 {
		t.Fatalf("claw_im_users rows = %d, want 1", got)
	}
}

// 已禁用的账号 init 必须 403，且在 mint 之前拦截（不能向融云申请或回写 token）。
func TestClawAppInitSessionRejectsDisabledUserBeforeMint(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	h := *testHandler
	fake := startFakeRongCloud(t, "tok-must-not-exist")
	wireTestRongCloudInstall(t, &h, "test-rong-key", "test-rong-secret")
	appID := "test-claw-disabled-user"
	secret := clawAppTestSecret
	seedClawAppClient(t, appID, secret, "active", 0)
	externalID := "ext-disabled-user-" + time.Now().Format("150405.000000000")
	cleanupClawAppIdentity(t, appID, externalID)
	ctx := context.Background()
	if _, err := h.clawAppEnsureUser(ctx, appID, externalID, "", ""); err != nil {
		t.Fatalf("seed ensure user: %v", err)
	}
	userID := clawAppUserID(appID, externalID)
	dbfx.Exec(t, `UPDATE claw_im_users SET status='disabled' WHERE user_id=$1`, userID)

	resp := testutil.Call(t, h.ClawAppInitSession,
		clawAppInitRequest(appID, secret, map[string]string{"externalUserId": externalID})).
		Want(http.StatusForbidden)
	wantClawAppNoStore(t, resp)
	body := resp.Map()
	if body["code"] != float64(403) || body["message"] != "账号已被禁用" {
		t.Fatalf("envelope = %v", body)
	}
	if got := fake.callCount(); got != 0 {
		t.Fatalf("disabled user triggered %d rongcloud mint calls, want 0", got)
	}
	var stored string
	if err := testPool.QueryRow(ctx,
		`SELECT COALESCE(rongcloud_token,'') FROM claw_im_users WHERE user_id=$1`, userID).Scan(&stored); err != nil {
		t.Fatalf("read stored token: %v", err)
	}
	if stored != "" {
		t.Fatalf("disabled user token written: %q", stored)
	}
}

func TestClawAppWebLoginTicketRejectsDisabledUser(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	h := *testHandler
	appID := "test-claw-ticket"
	secret := clawAppTestSecret
	seedClawAppClient(t, appID, secret, "active", 0)
	externalID := "ext-ticket-disabled-" + time.Now().Format("150405.000000000")
	cleanupClawAppIdentity(t, appID, externalID)
	ctx := context.Background()
	if _, err := h.clawAppEnsureUser(ctx, appID, externalID, "", ""); err != nil {
		t.Fatalf("seed ensure user: %v", err)
	}
	dbfx.Exec(t, `UPDATE claw_im_users SET status='disabled' WHERE user_id=$1`, clawAppUserID(appID, externalID))

	resp := testutil.Call(t, h.ClawAppWebLoginTicket,
		testutil.WithHeaders(
			testutil.JSONRequest(http.MethodPost, "/api/claw/app/web-login-ticket", map[string]string{"externalUserId": externalID}),
			"X-App-Id", appID, "X-App-Secret", secret,
		)).Want(http.StatusForbidden)
	wantClawAppNoStore(t, resp)
	body := resp.Map()
	if body["code"] != float64(403) || body["message"] != "账号已被禁用" {
		t.Fatalf("envelope = %v", body)
	}
}

func TestClawAppWebLoginTicketSetsNoStoreOnSuccess(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	h := *testHandler
	t.Setenv("CLAW_APP_WEB_BASE_URL", "https://window.example/")
	appID := "test-claw-ticket-ok"
	secret := clawAppTestSecret
	seedClawAppClient(t, appID, secret, "active", 0)
	externalID := "ext-ticket-ok-" + time.Now().Format("150405.000000000")
	cleanupClawAppIdentity(t, appID, externalID)
	if _, err := h.clawAppEnsureUser(context.Background(), appID, externalID, "", ""); err != nil {
		t.Fatalf("seed ensure user: %v", err)
	}

	resp := testutil.Call(t, h.ClawAppWebLoginTicket,
		testutil.WithHeaders(
			testutil.JSONRequest(http.MethodPost, "/api/claw/app/web-login-ticket", map[string]string{"externalUserId": externalID}),
			"X-App-Id", appID, "X-App-Secret", secret,
		)).Want(http.StatusOK)
	wantClawAppNoStore(t, resp)
	body := resp.Map()
	data, _ := body["data"].(map[string]any)
	ticket, _ := data["ticket"].(string)
	if ticket == "" {
		t.Fatalf("ticket response has no ticket: %s", resp.Text())
	}
	ticketHash := clawWebLoginTicketHash(ticket)
	dbfx.Cleanup(t, `DELETE FROM im_web_login_sessions WHERE ticket_hash=$1`, ticketHash)
	dbfx.Exec(t, `DELETE FROM im_web_login_sessions WHERE ticket_hash=$1`, ticketHash)
	if got, _ := data["exchangeUrl"].(string); got != "/api/auth/web-qr/sessions/"+ticket+"/exchange" {
		t.Fatalf("exchangeUrl = %q", got)
	}
	if got, _ := data["loginUrl"].(string); got != "https://window.example/?login_ticket="+ticket {
		t.Fatalf("loginUrl = %q", got)
	}
}
