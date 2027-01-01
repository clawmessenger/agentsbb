package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClawUnihubHandoffStartRejectsMissingToken(t *testing.T) {
	h := &Handler{}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/unihub/seamless/device-handoff", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	h.ClawUnihubDeviceHandoffStart(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

func TestClawUnihubHandoffExchangeRejectsInvalidCodeWithoutDB(t *testing.T) {
	h := &Handler{}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/unihub/seamless/device-handoff/exchange", strings.NewReader(`{"handoffCode":"bad"}`))
	rec := httptest.NewRecorder()
	h.ClawUnihubDeviceHandoffExchange(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
}

func TestUnihubDeviceExchangeForAppMirrorsAgentWikiContract(t *testing.T) {
	const appID = "12345678-1234-4567-89ab-123456789abc"
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/device/exchange" {
			t.Errorf("path = %q, want /api/device/exchange", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer source-device-token" {
			t.Errorf("authorization = %q", got)
		}
		var body struct {
			AppID string `json:"appId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if body.AppID != appID {
			t.Errorf("appId = %q, want %q", body.AppID, appID)
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status":      "issued",
			"appId":       appID,
			"accessToken": "xiaoshuo-app-token",
			"expiresAt":   "2030-01-01T00:00:00Z",
		})
	}))
	defer fake.Close()
	t.Setenv("UNIHUB_DEVICE_BASE", fake.URL)
	t.Setenv("UNIHUB_APP_ID", appID)
	t.Setenv("UNIHUB_CLIENT_SECRET", "test-secret")

	token, status, err := unihubDeviceExchangeForApp("source-device-token")
	if err != nil || status != http.StatusOK {
		t.Fatalf("exchange failed: status=%d err=%v", status, err)
	}
	if token != "xiaoshuo-app-token" {
		t.Fatalf("token = %q", token)
	}
}
