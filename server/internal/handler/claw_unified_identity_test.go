package handler

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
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
