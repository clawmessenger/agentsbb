package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseUnihubAuthOutcomeAndAccounts(t *testing.T) {
	raw := []byte(`{"status":"account_required","authorizationId":"auth-9","user":{"id":"u-1","email":"a@b.com"},"accounts":[{"id":"acc-1","kind":"personal","name":"个人账户"},{"id":"acc-2","kind":"enterprise","name":"ACME"}]}`)
	out, err := parseUnihubAuthOutcome(raw)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != "account_required" || out.AuthorizationID != "auth-9" || len(out.Accounts) != 2 {
		t.Fatalf("unexpected outcome: %+v", out)
	}
	accounts := normalizeUnihubAccounts(out.Accounts)
	if len(accounts) != 2 || accounts[0].Kind != "personal" || accounts[1].Name != "ACME" {
		t.Fatalf("normalize mismatch: %+v", accounts)
	}
	// 重复 ID 去重 / 空 ID 丢弃
	dedup := normalizeAccountList([]unihubAccount{{ID: "a", Kind: "personal", Name: "me"}, {ID: "a", Name: "dup"}, {ID: ""}})
	if len(dedup) != 1 || dedup[0].Name != "me" {
		t.Fatalf("dedup mismatch: %+v", dedup)
	}
	// merge 替换同一 ID 并追加新 ID
	merged := mergeUnihubAccounts(accounts, unihubAccount{ID: "acc-2", Kind: "enterprise", Name: "ACME 2"})
	if len(merged) != 2 || merged[1].Name != "ACME 2" {
		t.Fatalf("merge replace mismatch: %+v", merged)
	}
	merged = mergeUnihubAccounts(merged, unihubAccount{ID: "acc-3", Kind: "enterprise", Name: "New"})
	if len(merged) != 3 {
		t.Fatalf("merge append mismatch: %+v", merged)
	}
}

func TestUnifiedPendingLoginSingleUse(t *testing.T) {
	id, err := putUnifiedPendingLogin(
		[]unihubAccount{{ID: "acc-1", Kind: "personal", Name: "me"}},
		map[string]string{"acc-1": "tok-1"},
	)
	if err != nil || id == "" {
		t.Fatalf("put pending: id=%q err=%v", id, err)
	}
	p, ok := takeUnifiedPendingLogin(id)
	if !ok || p.Tokens["acc-1"] != "tok-1" || len(p.Accounts) != 1 {
		t.Fatalf("take pending mismatch: ok=%v p=%+v", ok, p)
	}
	if _, ok := takeUnifiedPendingLogin(id); ok {
		t.Fatal("pending login must be single-use")
	}
	if _, ok := takeUnifiedPendingLogin("not-exist"); ok {
		t.Fatal("unknown pending id must fail")
	}
}

func TestUnihubDeviceSessionAndBearerPost(t *testing.T) {
	var gotAuth, gotPath string
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/api/device/session":
			_, _ = w.Write([]byte(`{"user":{"id":"u-1","email":"a@b.com","phone":"8613800138000"},"accountId":"acc-1","expiresAt":"2030-01-01T00:00:00Z"}`))
		case "/api/device/native/authorize":
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &gotBody)
			_, _ = w.Write([]byte(`{"status":"issued","accessToken":"tok-1","expiresAt":"2030-01-01T00:00:00Z"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("UNIHUB_DEVICE_BASE", srv.URL)

	info, err := unihubDeviceSession("tok-device")
	if err != nil {
		t.Fatal(err)
	}
	if info.UserID != "u-1" || info.AccountID != "acc-1" || info.Email != "a@b.com" || gotAuth != "Bearer tok-device" {
		t.Fatalf("session mismatch: %+v auth=%q", info, gotAuth)
	}
	if info.ExpiresAt.Year() != 2030 {
		t.Fatalf("expiresAt mismatch: %v", info.ExpiresAt)
	}

	status, raw, err := unihubDeviceBearerPost("/api/device/native/authorize", "tok-device", map[string]interface{}{
		"appId": "app-1", "authorizationId": "auth-9", "accountId": "acc-2", "shareProfile": true,
	})
	if err != nil || status != http.StatusOK {
		t.Fatalf("bearer post: status=%d err=%v", status, err)
	}
	if gotPath != "/api/device/native/authorize" || gotAuth != "Bearer tok-device" {
		t.Fatalf("request mismatch: path=%s auth=%s", gotPath, gotAuth)
	}
	if gotBody["accountId"] != "acc-2" || gotBody["shareProfile"] != true {
		t.Fatalf("body mismatch: %+v", gotBody)
	}
	if out, err := parseUnihubAuthOutcome(raw); err != nil || out.AccessToken != "tok-1" {
		t.Fatalf("authorize response parse: %+v err=%v", out, err)
	}
}

func TestUnihubDeviceLoginOutcome(t *testing.T) {
	var got map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/device/native/login" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		_, _ = w.Write([]byte(`{"status":"account_required","authorizationId":"auth-1","accounts":[{"id":"acc-1","kind":"personal","name":"me"},{"id":"acc-2","kind":"enterprise","name":"ACME"}]}`))
	}))
	defer srv.Close()
	t.Setenv("UNIHUB_DEVICE_BASE", srv.URL)

	out, err := unihubDeviceLoginOutcome("app-1", "user@example.com", "password123")
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != "account_required" || len(out.Accounts) != 2 || out.AuthorizationID != "auth-1" {
		t.Fatalf("outcome mismatch: %+v", out)
	}
	if got["appId"] != "app-1" || got["identifierType"] != "email" || got["identifier"] != "user@example.com" || got["password"] != "password123" {
		t.Fatalf("login payload mismatch: %+v", got)
	}

	// phone 识别
	_, _ = unihubDeviceLoginOutcome("app-1", "13800138000", "password123")
	if got["identifierType"] != "phone" {
		t.Fatalf("phone identifierType mismatch: %+v", got)
	}

	// 非 200 → 错误
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer badSrv.Close()
	t.Setenv("UNIHUB_DEVICE_BASE", badSrv.URL)
	if _, err := unihubDeviceLoginOutcome("app-1", "u", "p"); err == nil {
		t.Fatal("401 must return error")
	}
}
