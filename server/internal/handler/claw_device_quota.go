package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/integrations/rongcloud"
	"github.com/multica-ai/multica/server/internal/quota"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// clawMachineOwner 取机器当前归属人。机器主节点本身通常不写 claimed_by_user_id，
// 因此回落到同机任一已认领的非 ops 节点；口径与 NodeService.sharedUserToken 一致。
func (h *Handler) clawMachineOwner(ctx context.Context, machineNode db.RongcloudNode) string {
	if machineNode.ClaimedByUserID.Valid {
		if owner := strings.TrimSpace(machineNode.ClaimedByUserID.String); owner != "" {
			return owner
		}
	}
	if h.DB == nil {
		return ""
	}
	machineID := strings.TrimSpace(machineNode.MachineID)
	if machineID == "" {
		machineID = strings.TrimPrefix(machineNode.RongcloudUserID, "rc_node_")
	}
	if machineID == "" {
		return ""
	}
	var owner string
	if err := h.DB.QueryRow(ctx, `
		SELECT COALESCE(claimed_by_user_id, '')
		FROM rongcloud_node
		WHERE machine_id = $1
		  AND claimed_by_user_id IS NOT NULL AND btrim(claimed_by_user_id) <> ''
		ORDER BY updated_at DESC LIMIT 1`, machineID).Scan(&owner); err != nil {
		return ""
	}
	return strings.TrimSpace(owner)
}

// clawCheckDeviceBindAgentsLimit 给「设备凭据直绑智能体」入口补上套餐设备上限。
// 内置 ops 是机器运维基础设施、不计入设备数，因此只含 ops 的请求直接放行。
func (h *Handler) clawCheckDeviceBindAgentsLimit(ctx context.Context, machineNode db.RongcloudNode, agents []string) *quota.Error {
	if h == nil || h.ClawQuota == nil || h.RongCloudNode == nil {
		return nil
	}
	hasCountedAgent := false
	for _, agent := range agents {
		if name := strings.TrimSpace(agent); name != "" && name != rongcloud.OpsAgentType {
			hasCountedAgent = true
			break
		}
	}
	if !hasCountedAgent {
		return nil
	}
	owner := h.clawMachineOwner(ctx, machineNode)
	if owner == "" {
		return nil
	}
	machineID := strings.TrimSpace(machineNode.MachineID)
	if machineID == "" {
		machineID = strings.TrimPrefix(machineNode.RongcloudUserID, "rc_node_")
	}
	return h.ClawQuota.CheckDeviceBind(ctx, owner, machineID)
}

// clawCheckDeviceUsageLimit 在设备拉取连接凭据时校验：套餐降级后若已绑定设备
// 仍超出当前额度，先阻止设备继续接入，等用户在 Web 端手动选择保留哪些设备。
func (h *Handler) clawCheckDeviceUsageLimit(ctx context.Context, userID string) *quota.Error {
	if h == nil || h.ClawQuota == nil || userID == "" {
		return nil
	}
	limits, err := h.ClawQuota.Resolve(ctx, userID)
	if err != nil || limits.MaxDevices < 0 {
		return nil
	}
	used, err := h.ClawQuota.CountDevices(ctx, userID)
	if err != nil || used <= limits.MaxDevices {
		return nil
	}
	return &quota.Error{Kind: "device", Limit: limits.MaxDevices, Used: used}
}

func clawDeviceOverQuotaText() string {
	return "当前套餐的设备数量已超出额度，请在网页端设备额度处理中选择要保留的设备"
}

// ClawUnbindQuotaDevices POST /api/quota/devices/unbind
//
// 套餐降级 / 后台调低 max_devices 后，由用户手动选择要解除绑定的整台机器。
// 只允许解绑当前登录用户自己名下的设备；每台机器会解绑其全部非 ops 智能体节点。
func (h *Handler) ClawUnbindQuotaDevices(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clawRequireClawUser(w, r)
	if !ok {
		return
	}
	if h.ClawQuota == nil || h.DB == nil || h.Queries == nil || h.RongCloudNode == nil {
		clawJSON(w, 503, 503, "设备服务尚未初始化", nil)
		return
	}
	var body struct {
		MachineIDs []string `json:"machine_ids"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || len(body.MachineIDs) == 0 {
		clawJSON(w, 400, 400, "请选择要解除绑定的设备", nil)
		return
	}
	keys := make([]string, 0, len(body.MachineIDs))
	seenKeys := make(map[string]bool, len(body.MachineIDs))
	for _, raw := range body.MachineIDs {
		key := strings.TrimSpace(raw)
		if key == "" || seenKeys[key] {
			continue
		}
		seenKeys[key] = true
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		clawJSON(w, 400, 400, "请选择要解除绑定的设备", nil)
		return
	}
	if len(keys) > 500 {
		clawJSON(w, 400, 400, "一次最多解除绑定 500 台设备", nil)
		return
	}
	h.clawAttachNodeClaimDB()
	ctx := r.Context()
	unbound := 0
	failed := false
	for _, key := range keys {
		rows, err := h.DB.Query(ctx, `
			SELECT id FROM rongcloud_node
			WHERE claimed_by_user_id = $1
			  AND ai_type IS NOT NULL AND ai_type <> '' AND ai_type <> 'ops'
			  AND (CASE WHEN machine_id IS NOT NULL AND machine_id <> '' THEN machine_id ELSE rongcloud_user_id END) = $2`, userID, key)
		if err != nil {
			failed = true
			slog.Warn("claw: list nodes for manual device unbind failed", "user_id", userID, "machine_id", key, "error", err)
			continue
		}
		var nodeIDs []pgtype.UUID
		for rows.Next() {
			var id pgtype.UUID
			if scanErr := rows.Scan(&id); scanErr == nil {
				nodeIDs = append(nodeIDs, id)
			}
		}
		rows.Close()
		for _, id := range nodeIDs {
			node, getErr := h.Queries.GetRongCloudNodeByID(ctx, id)
			if getErr != nil {
				continue
			}
			if err := h.RongCloudNode.UnbindNode(ctx, node, userID); err != nil {
				failed = true
				slog.Warn("claw: manual device unbind failed", "user_id", userID, "machine_id", key, "node_id", node.NodeID, "error", err)
				continue
			}
			unbound++
		}
	}
	if unbound > 0 {
		h.RongCloudNode.InvalidateNodeClaimants()
	}
	if failed {
		clawJSON(w, 500, 500, "部分设备解除绑定失败，请重试", map[string]interface{}{"unbound": unbound})
		return
	}
	clawJSON(w, 200, 200, "已解除绑定", map[string]interface{}{
		"unbound": unbound, "machines": keys,
	})
}

// verifyDeviceCredentialForQuota 仅用于设备凭据已校验后的归属 / 配额读取。
func (h *Handler) verifyDeviceCredentialForQuota(ctx context.Context, nodeID, credentialID, secret string) (db.RongcloudNode, error) {
	if h == nil || h.RongCloudNode == nil {
		return db.RongcloudNode{}, errors.New("device service unavailable")
	}
	return h.RongCloudNode.VerifyMachineDeviceCredential(ctx, nodeID, credentialID, secret)
}
