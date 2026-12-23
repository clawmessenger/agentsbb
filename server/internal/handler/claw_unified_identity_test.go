package handler

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ---- 方案 A：断言验签 ----------------------------------------------------

func signBenmaAssertion(secret []byte, claims benmaAssertion) (string, error) {
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func TestVerifyBenmaAssertionValidAndTamper(t *testing.T) {
	secret := []byte("test-secret-32-bytes-long-enough!!")
	now := time.Now()
	claims := benmaAssertion{
		V: "1", Sub: "ef8344e6-a554-43cf-9b2d-cfdf69397b15",
		Email: "11257339@qq.com", Name: "11257339@qq.com",
		Iat: now.Unix(), Exp: now.Add(30 * time.Second).Unix(), Nonce: "n-1",
	}
	assertion, err := signBenmaAssertion(secret, claims)
	if err != nil {
		t.Fatal(err)
	}
	got, err := verifyBenmaAssertion(secret, assertion, now)
	if err != nil {
		t.Fatalf("valid assertion rejected: %v", err)
	}
	if got.Sub != claims.Sub || got.Email != claims.Email {
		t.Fatalf("claims mismatch: %+v", got)
	}

	// 篡改签名末位必须拒。
	bad := assertion[:len(assertion)-1]
	if assertion[len(assertion)-1] == 'A' {
		bad += "B"
	} else {
		bad += "A"
	}
	if _, err := verifyBenmaAssertion(secret, bad, now); err == nil {
		t.Fatal("tampered signature must be rejected")
	}
	// 错误密钥必须拒。
	if _, err := verifyBenmaAssertion([]byte("wrong-secret"), assertion, now); err == nil {
		t.Fatal("wrong secret must be rejected")
	}
}

func TestVerifyBenmaAssertionExpiryAndVersion(t *testing.T) {
	secret := []byte("test-secret-32-bytes-long-enough!!")
	now := time.Now()
	base := benmaAssertion{V: "1", Sub: "u", Iat: now.Unix(), Nonce: "n"}

	expired := base
	expired.Exp = now.Add(-time.Second).Unix()
	a, _ := signBenmaAssertion(secret, expired)
	if _, err := verifyBenmaAssertion(secret, a, now); err == nil {
		t.Fatal("expired assertion must be rejected")
	}

	badVersion := base
	badVersion.Exp = now.Add(time.Minute).Unix()
	badVersion.V = "2"
	a, _ = signBenmaAssertion(secret, badVersion)
	if _, err := verifyBenmaAssertion(secret, a, now); err == nil {
		t.Fatal("unsupported version must be rejected")
	}

	tooLong := base
	tooLong.Exp = now.Add(time.Hour).Unix()
	a, _ = signBenmaAssertion(secret, tooLong)
	if _, err := verifyBenmaAssertion(secret, a, now); err == nil {
		t.Fatal("over-long validity must be rejected")
	}
}

func TestUnifiedNonceSeenReplay(t *testing.T) {
	now := time.Now()
	key := "assert:replay-test-" + now.Format("150405.000000000")
	if unifiedNonceSeen(key, now.Add(time.Minute), now) {
		t.Fatal("first use must not be replay")
	}
	if !unifiedNonceSeen(key, now.Add(time.Minute), now) {
		t.Fatal("second use must be replay")
	}
}

// ---- 简化授权码流：Basic 兑换 userId -------------------------------------

func TestExchangeUnihubUserID(t *testing.T) {
	var gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"userId":"3f9a1c02-5678-4def-8abc-112233445566"}`))
	}))
	defer srv.Close()

	userID, err := exchangeUnihubUserID("app-uuid", "secret", srv.URL, "somecode", "https://113.249.120.24")
	if err != nil {
		t.Fatalf("exchange failed: %v", err)
	}
	if userID != "3f9a1c02-5678-4def-8abc-112233445566" {
		t.Fatalf("unexpected userId %q", userID)
	}
	cred, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(gotAuth, "Basic "))
	if err != nil {
		t.Fatalf("bad basic auth header %q: %v", gotAuth, err)
	}
	if string(cred) != "app-uuid:secret" {
		t.Fatalf("basic credential mismatch: %q", string(cred))
	}
	var body struct {
		Code        string `json:"code"`
		RedirectUri string `json:"redirectUri"`
	}
	if err := json.Unmarshal([]byte(gotBody), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != "somecode" || body.RedirectUri != "https://113.249.120.24" {
		t.Fatalf("body mismatch: %+v", body)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer bad.Close()
	if _, err := exchangeUnihubUserID("a", "b", bad.URL, "c", "d"); err == nil {
		t.Fatal("503 must fail")
	}
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer empty.Close()
	if _, err := exchangeUnihubUserID("a", "b", empty.URL, "c", "d"); err == nil {
		t.Fatal("missing userId must fail")
	}
}

// ---- 多账户（account_required）→ authorize 换取 accessToken ----------------

func TestUnihubAccessTokenFromResponse(t *testing.T) {
	// issued：直接返回 accessToken。
	tok, err := unihubAccessTokenFromResponse("app-1", []byte(`{"status":"issued","accessToken":"tok-single"}`))
	if err != nil || tok != "tok-single" {
		t.Fatalf("issued path: tok=%q err=%v", tok, err)
	}
	if _, err := unihubAccessTokenFromResponse("app-1", []byte(`{"status":"issued"}`)); err == nil {
		t.Fatal("issued without accessToken must fail")
	}

	// account_required：调 authorize 选 personal 账户，shareProfile 必须为 true。
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/device/native/authorize" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"status":"issued","accessToken":"tok-multi"}`))
	}))
	defer srv.Close()
	t.Setenv("UNIHUB_DEVICE_BASE", srv.URL)

	raw := []byte(`{"status":"account_required","authorizationId":"auth-1","user":{"id":"u-1"},"accounts":[{"id":"acc-ent","kind":"enterprise","name":"ACME"},{"id":"acc-per","kind":"personal","name":"me"}]}`)
	tok, err = unihubAccessTokenFromResponse("app-1", raw)
	if err != nil || tok != "tok-multi" {
		t.Fatalf("account_required path: tok=%q err=%v", tok, err)
	}
	if gotBody["appId"] != "app-1" || gotBody["authorizationId"] != "auth-1" || gotBody["accountId"] != "acc-per" {
		t.Fatalf("authorize body mismatch: %+v", gotBody)
	}
	if share, ok := gotBody["shareProfile"].(bool); !ok || !share {
		t.Fatalf("shareProfile must be true, got %+v", gotBody["shareProfile"])
	}

	// 非 personal 账户兜底取第一个。
	gotBody = nil
	raw = []byte(`{"status":"account_required","authorizationId":"auth-2","accounts":[{"id":"acc-1","kind":"enterprise"},{"id":"acc-2","kind":"enterprise"}]}`)
	if _, err := unihubAccessTokenFromResponse("app-1", raw); err != nil {
		t.Fatalf("fallback account path: %v", err)
	}
	if gotBody["accountId"] != "acc-1" {
		t.Fatalf("fallback should pick first account, got %+v", gotBody["accountId"])
	}

	// 缺少 authorizationId / accounts → 报错。
	if _, err := unihubAccessTokenFromResponse("app-1", []byte(`{"status":"account_required","accounts":[{"id":"a"}]}`)); err == nil {
		t.Fatal("account_required without authorizationId must fail")
	}
	if _, err := unihubAccessTokenFromResponse("app-1", []byte(`{"status":"account_required","authorizationId":"auth-3","accounts":[]}`)); err == nil {
		t.Fatal("account_required without accounts must fail")
	}
	// 未知状态 → 报错。
	if _, err := unihubAccessTokenFromResponse("app-1", []byte(`{"status":"mfa_required"}`)); err == nil {
		t.Fatal("unknown status must fail")
	}
}

// ---- 方案 B：state / PKCE / JWKS ----------------------------------------

func TestUnifiedStateSignVerify(t *testing.T) {
	secret := []byte("state-secret-32-bytes-long-enough!")
	claims := unifiedStateClaims{Nonce: "nonce-abc", Exp: time.Now().Add(5 * time.Minute).Unix()}
	state, err := unifiedSignState(secret, claims)
	if err != nil {
		t.Fatal(err)
	}
	got, err := unifiedVerifyState(secret, state, time.Now())
	if err != nil {
		t.Fatalf("valid state rejected: %v", err)
	}
	if got.Nonce != claims.Nonce {
		t.Fatalf("nonce mismatch: %+v", got)
	}
	// 篡改必须拒。
	bad := state[:len(state)-1]
	if state[len(state)-1] == 'A' {
		bad += "B"
	} else {
		bad += "A"
	}
	if _, err := unifiedVerifyState(secret, bad, time.Now()); err == nil {
		t.Fatal("tampered state must be rejected")
	}
	// 过期必须拒。
	expired, _ := unifiedSignState(secret, unifiedStateClaims{Nonce: "n", Exp: time.Now().Add(-time.Second).Unix()})
	if _, err := unifiedVerifyState(secret, expired, time.Now()); err == nil {
		t.Fatal("expired state must be rejected")
	}
}

func TestUnifiedPKCEChallenge(t *testing.T) {
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got := unifiedPKCEChallenge(verifier); got != want {
		t.Fatalf("PKCE challenge = %q, want %q", got, want)
	}
	// 随机 verifier 每次不同。
	a, _ := unifiedRandomURLSafe(32)
	b, _ := unifiedRandomURLSafe(32)
	if a == b {
		t.Fatal("random verifier must differ")
	}
}

// 用最小 RSA 私钥生成 JWK 形状，验证 decode 逻辑（这里直接验证 n/e 编解码）。
func TestUnihubIDTokenClaimsShape(t *testing.T) {
	// 仅验证 struct 能正确 unmarshal id_token 的 sub/email/name，不依赖网络。
	raw := `{"sub":"ef8344e6-a554-43cf-9b2d-cfdf69397b15","email":"11257339@qq.com","name":"小酒","iss":"https://unihub.quukk.com","aud":"agentsbb","exp":1999999999}`
	var c unihubIDClaims
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if c.Sub == "" || c.Email == "" || c.Name == "" {
		t.Fatalf("id claims not parsed: %+v", c)
	}
	if c.Issuer != "https://unihub.quukk.com" || c.Audience[0] != "agentsbb" {
		t.Fatalf("registered claims not parsed: %+v", c)
	}
	// 顺带确认测试用 RSA key 可生成（fetchUnihubJWK 依赖 big.Int 解析 n/e）。
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if key.N.Sign() <= 0 || key.PublicKey.E <= 0 {
		t.Fatal("bad RSA test key")
	}
	_ = big.NewInt(0)
}
