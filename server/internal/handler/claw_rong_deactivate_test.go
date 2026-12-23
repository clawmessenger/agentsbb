package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestClawRongGetUserTokenMarksDeactivated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":1002,"errorMessage":"user is logout."}`))
	}))
	defer srv.Close()
	t.Setenv("CLAW_RONG_API_BASE", srv.URL)
	c := &clawRongClient{appKey: "k", appSecret: "s"}
	if _, err := c.getUserToken(context.Background(), "app_unihub_x", "n", ""); !errors.Is(err, errClawRongUserDeactivated) {
		t.Fatalf("err = %v, want errClawRongUserDeactivated", err)
	}
}

func TestClawRongGetUserTokenOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"token":"tok-1"}`))
	}))
	defer srv.Close()
	t.Setenv("CLAW_RONG_API_BASE", srv.URL)
	c := &clawRongClient{appKey: "k", appSecret: "s"}
	token, err := c.getUserToken(context.Background(), "u1", "n", "")
	if err != nil || token != "tok-1" {
		t.Fatalf("token=%q err=%v", token, err)
	}
}

func TestClawAppRotateAndRecreateAfterDelete(t *testing.T) {
	if testHandler == nil || testHandler.DB == nil {
		t.Skip("handler test fixture not initialised (database unavailable)")
	}
	h := *testHandler
	ctx := context.Background()
	appID := "testgen"
	externalID := "ext-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	base := clawAppUserID(appID, externalID)
	r2 := base + "_r2"
	r3 := base + "_r3"
	cleanup := func() {
		for _, id := range []string{base, r2, r3} {
			_, _ = h.DB.Exec(ctx, `DELETE FROM claw_unihub_account_tokens WHERE claw_user_id = $1`, id)
			_, _ = h.DB.Exec(ctx, `DELETE FROM claw_unihub_sessions WHERE claw_user_id = $1`, id)
			_, _ = h.DB.Exec(ctx, `DELETE FROM claw_im_user_quota WHERE user_id = $1`, id)
			_, _ = h.DB.Exec(ctx, `DELETE FROM claw_lobster WHERE user_id = $1`, id)
			_, _ = h.DB.Exec(ctx, `DELETE FROM claw_im_users WHERE user_id = $1`, id)
		}
		_, _ = h.DB.Exec(ctx, `DELETE FROM claw_app_identities WHERE app_id = $1 AND external_user_id = $2`, appID, externalID)
	}
	cleanup()
	t.Cleanup(cleanup)

	first, err := h.clawAppEnsureUser(ctx, appID, externalID, "", "")
	if err != nil {
		t.Fatalf("ensure first: %v", err)
	}
	if first.UserID != base {
		t.Fatalf("first user id = %q, want %q", first.UserID, base)
	}

	// 模拟管理员删除本地账号行（身份映射保留）：再次登录必须换发下一代 id，
	// 不能复用已在融云侧注销的旧 userId。
	if _, err := h.DB.Exec(ctx, `DELETE FROM claw_im_users WHERE user_id = $1`, base); err != nil {
		t.Fatal(err)
	}
	second, err := h.clawAppEnsureUser(ctx, appID, externalID, "", "")
	if err != nil {
		t.Fatalf("ensure after delete: %v", err)
	}
	if second.UserID != r2 {
		t.Fatalf("recreated user id = %q, want %q", second.UserID, r2)
	}
	var mapped string
	if err := h.DB.QueryRow(ctx,
		`SELECT claw_user_id FROM claw_app_identities WHERE app_id = $1 AND external_user_id = $2`,
		appID, externalID).Scan(&mapped); err != nil || mapped != r2 {
		t.Fatalf("mapping = %q err=%v, want %q", mapped, err, r2)
	}

	// 融云侧注销旧 userId 的兜底恢复：为现存账号换发下一代 id 并迁移引用。
	rotated, err := h.rotateClawUserAfterDeactivatedIM(ctx, second)
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if rotated.UserID != r3 || rotated.Username != r3 {
		t.Fatalf("rotated = %+v, want user id %q", rotated, r3)
	}
	var oldExists, newExists bool
	_ = h.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM claw_im_users WHERE user_id = $1)`, r2).Scan(&oldExists)
	_ = h.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM claw_im_users WHERE user_id = $1)`, r3).Scan(&newExists)
	if oldExists || !newExists {
		t.Fatalf("oldExists=%v newExists=%v, want old gone / new present", oldExists, newExists)
	}
	if err := h.DB.QueryRow(ctx,
		`SELECT claw_user_id FROM claw_app_identities WHERE app_id = $1 AND external_user_id = $2`,
		appID, externalID).Scan(&mapped); err != nil || mapped != r3 {
		t.Fatalf("mapping after rotate = %q err=%v, want %q", mapped, err, r3)
	}
}

func TestUnifiedPendingLoginPeekRetainsUntilDeleted(t *testing.T) {
	id, err := putUnifiedPendingLogin(
		[]unihubAccount{{ID: "acc-1", Kind: "personal", Name: "me"}},
		map[string]string{"acc-1": "tok-1"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := peekUnifiedPendingLogin(id); !ok {
		t.Fatal("peek should find pending login")
	}
	if _, ok := peekUnifiedPendingLogin(id); !ok {
		t.Fatal("peek must not consume pending login")
	}
	deleteUnifiedPendingLogin(id)
	if _, ok := peekUnifiedPendingLogin(id); ok {
		t.Fatal("deleted pending login must be gone")
	}
}
