package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/quota"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// ---- 套餐配置（管理后台「系统配置 → 套餐配置」） ----

type clawPlanView struct {
	ID                   int    `json:"id"`
	Name                 string `json:"name"`
	TierID               string `json:"tier_id"`
	Description          string `json:"description"`
	DiscussionLimit      int    `json:"discussion_limit"`
	GroupLimit           int    `json:"group_limit"`
	ChatroomLimit        int    `json:"chatroom_limit"`
	MaxDevices           int    `json:"max_devices"`
	MaxRoundtableMembers int    `json:"max_roundtable_members"`
	Recommended          bool   `json:"recommended"`
	SortOrder            int    `json:"sort_order"`
	IsDefault            bool   `json:"is_default"`
	Status               string `json:"status"`
	UpdatedAt            string `json:"updated_at"`
}

type clawPlanPayload struct {
	Name                 string  `json:"name"`
	TierID               string  `json:"tier_id"`
	Description          string  `json:"description"`
	DiscussionLimit      *int    `json:"discussion_limit"`
	GroupLimit           *int    `json:"group_limit"`
	ChatroomLimit        *int    `json:"chatroom_limit"`
	MaxDevices           *int    `json:"max_devices"`
	MaxRoundtableMembers *int    `json:"max_roundtable_members"`
	Recommended          *bool   `json:"recommended"`
	SortOrder            *int    `json:"sort_order"`
	Status               *string `json:"status"`
}

func (p clawPlanPayload) validate(requireAll bool) string {
	if strings.TrimSpace(p.Name) == "" {
		return "name is required"
	}
	fields := []struct {
		name string
		v    *int
	}{
		{"discussion_limit", p.DiscussionLimit},
		{"group_limit", p.GroupLimit},
		{"chatroom_limit", p.ChatroomLimit},
		{"max_devices", p.MaxDevices},
		{"max_roundtable_members", p.MaxRoundtableMembers},
	}
	for _, f := range fields {
		if f.v == nil {
			if requireAll {
				return f.name + " is required"
			}
			continue
		}
		if *f.v < -1 || *f.v > 1000000 {
			return f.name + " must be -1 (unlimited), 0 (forbidden) or a positive integer"
		}
	}
	if p.Status != nil && *p.Status != "active" && *p.Status != "disabled" {
		return "status must be active or disabled"
	}
	return ""
}

func scanClawPlan(scanner interface{ Scan(...interface{}) error }) (clawPlanView, error) {
	var v clawPlanView
	var updatedAt time.Time
	err := scanner.Scan(
		&v.ID, &v.Name, &v.TierID, &v.Description,
		&v.DiscussionLimit, &v.GroupLimit, &v.ChatroomLimit,
		&v.MaxDevices, &v.MaxRoundtableMembers,
		&v.Recommended, &v.SortOrder, &v.IsDefault, &v.Status, &updatedAt,
	)
	if err == nil && !updatedAt.IsZero() {
		v.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	}
	return v, err
}

const clawPlanSelectColumns = "id, name, COALESCE(tier_id, ''), description, discussion_limit, group_limit, chatroom_limit, max_devices, max_roundtable_members, recommended, sort_order, is_default, status, updated_at"

// ClawAdminListPlans GET /api/admin/plans
func (h *Handler) ClawAdminListPlans(w http.ResponseWriter, r *http.Request) {
	if h.requireClawAdmin("system:read", w, r) == nil {
		return
	}
	if h.DB == nil {
		clawAdminFail(w, 503, "database is unavailable")
		return
	}
	rows, err := h.DB.Query(r.Context(), "SELECT "+clawPlanSelectColumns+" FROM claw_im_plan ORDER BY is_default DESC, sort_order ASC, id ASC")
	if err != nil {
		clawAdminFail(w, 500, "database error")
		return
	}
	defer rows.Close()
	items := make([]clawPlanView, 0, 8)
	for rows.Next() {
		v, err := scanClawPlan(rows)
		if err != nil {
			clawAdminFail(w, 500, "database error")
			return
		}
		items = append(items, v)
	}
	if rows.Err() != nil {
		clawAdminFail(w, 500, "database error")
		return
	}
	clawAdminOK(w, map[string]interface{}{"items": items})
}

// ClawPublicListPlans GET /api/claw/plans —— 公开的启用中套餐配置列表，
// 前端套餐卡片据此展示后台维护的说明、额度与主推排序。
func (h *Handler) ClawPublicListPlans(w http.ResponseWriter, r *http.Request) {
	if h.DB == nil {
		clawJSON(w, 503, 503, "服务暂不可用", nil)
		return
	}
	rows, err := h.DB.Query(r.Context(),
		"SELECT "+clawPlanSelectColumns+" FROM claw_im_plan WHERE status = 'active' AND tier_id IS NOT NULL AND tier_id <> '' ORDER BY sort_order ASC, id ASC")
	if err != nil {
		clawJSON(w, 500, 500, "读取套餐配置失败", nil)
		return
	}
	defer rows.Close()
	items := make([]clawPlanView, 0, 8)
	for rows.Next() {
		v, err := scanClawPlan(rows)
		if err != nil {
			clawJSON(w, 500, 500, "读取套餐配置失败", nil)
			return
		}
		items = append(items, v)
	}
	if rows.Err() != nil {
		clawJSON(w, 500, 500, "读取套餐配置失败", nil)
		return
	}
	clawJSON(w, 200, 200, "ok", map[string]interface{}{"items": items})
}

// ClawAdminCreatePlan POST /api/admin/plans
func (h *Handler) ClawAdminCreatePlan(w http.ResponseWriter, r *http.Request) {
	ident := h.requireClawAdmin("system:write", w, r)
	if ident == nil {
		return
	}
	if h.DB == nil {
		clawAdminFail(w, 503, "database is unavailable")
		return
	}
	var body clawPlanPayload
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		clawAdminFail(w, 400, "invalid json body")
		return
	}
	if msg := body.validate(false); msg != "" {
		clawAdminFail(w, 400, msg)
		return
	}
	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		clawAdminFail(w, 500, "database error")
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	recommended := body.Recommended != nil && *body.Recommended
	if recommended {
		if _, err = tx.Exec(ctx, "UPDATE claw_im_plan SET recommended = false WHERE recommended"); err != nil {
			clawAdminFail(w, 500, "database error")
			return
		}
	}
	status := "active"
	if body.Status != nil && *body.Status != "" {
		status = *body.Status
	}
	sortOrder := 0
	if body.SortOrder != nil {
		sortOrder = *body.SortOrder
	}
	var id int
	err = tx.QueryRow(ctx, `
		INSERT INTO claw_im_plan (
			name, tier_id, description, discussion_limit, group_limit, chatroom_limit,
			max_devices, max_roundtable_members, recommended, sort_order, is_default, status
		) VALUES ($1, NULLIF($2, ''), $3, $4, $5, $6, $7, $8, $9, $10, false, $11)
		RETURNING id`,
		strings.TrimSpace(body.Name), strings.TrimSpace(body.TierID), strings.TrimSpace(body.Description),
		intOr(body.DiscussionLimit, quota.DefaultDiscussionLimit),
		intOr(body.GroupLimit, quota.DefaultGroupLimit),
		intOr(body.ChatroomLimit, quota.DefaultChatroomLimit),
		intOr(body.MaxDevices, quota.DefaultMaxDevices),
		intOr(body.MaxRoundtableMembers, quota.DefaultMaxRoundtableMembers),
		recommended, sortOrder, status).Scan(&id)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			clawAdminFail(w, 409, "plan name or tier_id already exists")
			return
		}
		clawAdminFail(w, 500, "database error")
		return
	}
	if err = tx.Commit(ctx); err != nil {
		clawAdminFail(w, 500, "database error")
		return
	}
	view, err := h.readClawPlan(r, id)
	if err != nil {
		clawAdminFail(w, 500, "database error")
		return
	}
	h.clawAdminAudit(r, ident, "admin_plan_create", "plan", strconv.Itoa(id), map[string]interface{}{
		"name": view.Name, "tier_id": view.TierID,
	})
	clawAdminOK(w, view)
}

// ClawAdminUpdatePlan PUT /api/admin/plans/{id}
func (h *Handler) ClawAdminUpdatePlan(w http.ResponseWriter, r *http.Request) {
	ident := h.requireClawAdmin("system:write", w, r)
	if ident == nil {
		return
	}
	if h.DB == nil {
		clawAdminFail(w, 503, "database is unavailable")
		return
	}
	id, err := strconv.Atoi(chi.URLParam(r, "id"))
	if err != nil || id <= 0 {
		clawAdminFail(w, 400, "invalid plan id")
		return
	}
	before, err := h.readClawPlan(r, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			clawAdminFail(w, 404, "plan not found")
			return
		}
		clawAdminFail(w, 500, "database error")
		return
	}
	var body clawPlanPayload
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		clawAdminFail(w, 400, "invalid json body")
		return
	}
	if msg := body.validate(true); msg != "" {
		clawAdminFail(w, 400, msg)
		return
	}
	status := "active"
	if body.Status != nil && *body.Status != "" {
		status = *body.Status
	}
	if before.IsDefault && status != "active" {
		clawAdminFail(w, 400, "default plan must stay active")
		return
	}
	sortOrder := 0
	if body.SortOrder != nil {
		sortOrder = *body.SortOrder
	}
	recommended := body.Recommended != nil && *body.Recommended
	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		clawAdminFail(w, 500, "database error")
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if recommended {
		if _, err = tx.Exec(ctx, "UPDATE claw_im_plan SET recommended = false WHERE recommended AND id <> $1", id); err != nil {
			clawAdminFail(w, 500, "database error")
			return
		}
	}
	tag, err := tx.Exec(ctx, `
		UPDATE claw_im_plan
		SET name = $1, tier_id = NULLIF($2, ''), description = $3,
		    discussion_limit = $4, group_limit = $5, chatroom_limit = $6,
		    max_devices = $7, max_roundtable_members = $8,
		    recommended = $9, sort_order = $10, status = $11, updated_at = now()
		WHERE id = $12`,
		strings.TrimSpace(body.Name), strings.TrimSpace(body.TierID), strings.TrimSpace(body.Description),
		*body.DiscussionLimit, *body.GroupLimit, *body.ChatroomLimit,
		*body.MaxDevices, *body.MaxRoundtableMembers,
		recommended, sortOrder, status, id)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			clawAdminFail(w, 409, "plan name or tier_id already exists")
			return
		}
		clawAdminFail(w, 500, "database error")
		return
	}
	if tag.RowsAffected() == 0 {
		clawAdminFail(w, 404, "plan not found")
		return
	}
	if err = tx.Commit(ctx); err != nil {
		clawAdminFail(w, 500, "database error")
		return
	}
	view, err := h.readClawPlan(r, id)
	if err != nil {
		clawAdminFail(w, 500, "database error")
		return
	}
	h.clawAdminAudit(r, ident, "admin_plan_update", "plan", strconv.Itoa(id), map[string]interface{}{
		"before": before, "after": view,
	})
	clawAdminOK(w, view)
}

func (h *Handler) readClawPlan(r *http.Request, id int) (clawPlanView, error) {
	row := h.DB.QueryRow(r.Context(), "SELECT "+clawPlanSelectColumns+" FROM claw_im_plan WHERE id = $1", id)
	return scanClawPlan(row)
}

func intOr(v *int, fallback int) int {
	if v == nil {
		return fallback
	}
	return *v
}

// ---- 实时同步：unihub 当前会员套餐 → 本地 claw_im_users.plan_id ----

type unihubMembershipTier struct {
	TierID    string `json:"tierId"`
	TierRank  int    `json:"tierRank"`
	Status    string `json:"status"`
	Current   bool   `json:"current"`
	PeriodEnd string `json:"periodEnd"`
}

type unihubStoreSnapshot struct {
	Account unihubAccount
	TierID  string
}

func activeUnihubTier(memberships []unihubMembershipTier) string {
	tier := ""
	bestRank := -1 << 30
	for _, m := range memberships {
		if !m.Current || strings.TrimSpace(m.TierID) == "" {
			continue
		}
		if m.TierRank >= bestRank {
			bestRank = m.TierRank
			tier = strings.TrimSpace(m.TierID)
		}
	}
	return tier
}

// unihubDeviceStoreSnapshot 一次读取 device store，拿到当前付款账户与生效会员 tierId。
func unihubDeviceStoreSnapshot(accessToken string) (unihubStoreSnapshot, bool) {
	status, raw, err := unihubDeviceGet("/api/device/store", accessToken)
	if err != nil || status != http.StatusOK {
		return unihubStoreSnapshot{}, false
	}
	var out struct {
		Account     unihubAccount          `json:"account"`
		Memberships []unihubMembershipTier `json:"memberships"`
	}
	if json.Unmarshal(raw, &out) != nil || out.Account.ID == "" {
		return unihubStoreSnapshot{}, false
	}
	return unihubStoreSnapshot{Account: out.Account, TierID: activeUnihubTier(out.Memberships)}, true
}

// unihubActiveTierFromStoreRaw 从已经拿到的 /api/device/store 原始响应解析生效套餐。
func unihubActiveTierFromStoreRaw(raw []byte) (string, bool) {
	var out struct {
		Memberships []unihubMembershipTier `json:"memberships"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return "", false
	}
	return activeUnihubTier(out.Memberships), true
}

// syncUnifiedPlanTier 把 unihub 当前生效会员映射到本地套餐行并写入
// claw_im_users.plan_id；无会员或映射不存在时回到 NULL（跟随默认套餐）。
func (h *Handler) syncUnifiedPlanTier(ctx context.Context, clawUserID, tierID string) {
	if h.DB == nil || clawUserID == "" {
		return
	}
	tierID = strings.TrimSpace(tierID)
	var target pgtype.Int4
	if tierID != "" {
		var id int32
		err := h.DB.QueryRow(ctx,
			"SELECT id FROM claw_im_plan WHERE tier_id = $1 AND status = 'active' LIMIT 1", tierID).Scan(&id)
		if err == nil {
			target = pgtype.Int4{Int32: id, Valid: true}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("unified plan sync: lookup tier", "tier_id", tierID, "error", err)
			return
		} else {
			slog.Debug("unified plan sync: tier not configured", "tier_id", tierID)
		}
	}
	if _, err := h.DB.Exec(ctx,
		"UPDATE claw_im_users SET plan_id = $1 WHERE user_id = $2 AND plan_id IS DISTINCT FROM $1",
		target, clawUserID); err != nil {
		slog.Warn("unified plan sync: update user plan", "user_id", clawUserID, "tier_id", tierID, "error", err)
	}
}

// ---- 设备接入数限制（绑定设备前调用） ----

// clawCheckDeviceBindLimit 在用户绑定新设备前检查套餐 max_devices 上限。
// 同一台机器重绑 / 补绑 agent 直接放行；返回 nil 表示放行。
func (h *Handler) clawCheckDeviceBindLimit(ctx context.Context, userID string, session db.RongcloudPairingSession) *quota.Error {
	if h.ClawQuota == nil || h.Queries == nil {
		return nil
	}
	var ids []pgtype.UUID
	if err := json.Unmarshal(session.CandidateNodeIds, &ids); err != nil || len(ids) == 0 {
		return nil
	}
	seen := map[string]bool{}
	for _, id := range ids {
		node, err := h.Queries.GetRongCloudNodeByID(ctx, id)
		if err != nil {
			continue
		}
		machineID := strings.TrimSpace(node.MachineID)
		if machineID == "" {
			machineID = strings.TrimPrefix(node.RongcloudUserID, "rc_node_")
		}
		if machineID == "" || seen[machineID] {
			continue
		}
		seen[machineID] = true
		if qErr := h.ClawQuota.CheckDeviceBind(ctx, userID, machineID); qErr != nil {
			return qErr
		}
	}
	return nil
}

func clawDeviceLimitText(qErr *quota.Error) string {
	if qErr == nil {
		return "设备数量已达当前套餐上限"
	}
	return "当前套餐最多接入 " + strconv.Itoa(qErr.Limit) + " 台设备（已接入 " + strconv.Itoa(qErr.Used) + " 台），请升级套餐或解绑旧设备"
}
