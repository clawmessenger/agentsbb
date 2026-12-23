package handler

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/integrations/rongcloud"
)

const clawAgentPeerAuthTTL = 10 * time.Minute

// ClawAgentMessageRoute POST /api/claw/agent-messages/route
//
// Lightweight directory/authorization lookup for direct CLI-to-CLI agent
// messaging. No message content is relayed or stored here: the caller runtime
// resolves the target agent's shared-account transport route and receives a
// short-lived peer authorization token signed with the target device secret,
// then sends and receives the actual RC:TxtMsg directly over its own RongCloud
// connection. The target CLI verifies the token locally before executing.
func (h *Handler) ClawAgentMessageRoute(w http.ResponseWriter, r *http.Request) {
	if h.RongCloudNode == nil {
		clawJSON(w, 503, 503, "RongCloud 集成未配置", nil)
		return
	}
	var req struct {
		NodeID       string `json:"nodeId"`
		CredentialID string `json:"credentialId"`
		Secret       string `json:"secret"`
		To           string `json:"to"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求体无法解析", nil)
		return
	}
	req.NodeID = strings.TrimSpace(req.NodeID)
	req.CredentialID = strings.TrimSpace(req.CredentialID)
	req.Secret = strings.TrimSpace(req.Secret)
	req.To = strings.TrimSpace(req.To)
	if req.NodeID == "" || req.CredentialID == "" || req.Secret == "" {
		clawJSON(w, 400, 400, "缺少设备凭据", nil)
		return
	}
	if req.To == "" {
		clawJSON(w, 400, 400, "缺少目标智能体", nil)
		return
	}
	if h.DB != nil {
		h.RongCloudNode.SetClaimDB(h.DB)
	}
	ctx := r.Context()
	sourceNode, err := h.RongCloudNode.AuthorizeDevice(ctx, req.NodeID, req.CredentialID, req.Secret)
	if err != nil {
		if errors.Is(err, rongcloud.ErrInvalidDeviceCredential) {
			clawJSON(w, 401, 401, "设备凭据无效", nil)
			return
		}
		slog.Warn("claw: agent route authorize device failed", "nodeId", req.NodeID, "error", err)
		clawJSON(w, 500, 500, "校验设备凭据失败", nil)
		return
	}
	source, err := h.RongCloudNode.AgentMessageRouteByNodeID(ctx, sourceNode.NodeID)
	if err != nil {
		clawJSON(w, 403, 403, "只有已绑定的智能体节点可以发起智能体消息", nil)
		return
	}
	target, err := h.RongCloudNode.AgentMessageRouteByTarget(ctx, req.To)
	if err != nil {
		clawJSON(w, 404, 404, "目标智能体不存在", nil)
		return
	}
	if !source.UnifiedAccount || !target.UnifiedAccount {
		clawJSON(w, 409, 409, "智能体直连需要双方均启用单账号消息路由", nil)
		return
	}
	allowed, err := h.clawAgentMessageAuthorized(ctx, source, target)
	if err != nil {
		slog.Warn("claw: agent route authorization check failed", "source", source.NodeID, "target", target.NodeID, "error", err)
		clawJSON(w, 500, 500, "校验智能体关系失败", nil)
		return
	}
	if !allowed {
		clawJSON(w, 403, 403, "无权向该智能体发送消息", nil)
		return
	}
	secret, err := h.RongCloudNode.AgentMessageDeviceSecret(ctx, target.NodeID)
	if err != nil {
		slog.Warn("claw: agent route target device secret unavailable", "target", target.NodeID, "error", err)
		clawJSON(w, 503, 503, "目标智能体会话凭据不可用", nil)
		return
	}
	expiresAt := time.Now().Add(clawAgentPeerAuthTTL).Unix()
	peerAuth := rongcloud.SignAgentPeerAuth(secret, source.NodeID, target.NodeID, source.TransportTargetID, expiresAt)
	clawJSON(w, 200, 200, "ok", map[string]interface{}{
		"target": map[string]interface{}{
			"nodeId":            target.NodeID,
			"machineId":         target.MachineID,
			"agent":             target.Agent,
			"virtualTargetId":   target.VirtualTargetID,
			"transportTargetId": target.TransportTargetID,
			"unifiedAccount":    target.UnifiedAccount,
		},
		"sourceTransportId": source.TransportTargetID,
		"peerAuth":          peerAuth,
		"peerAuthExpiresAt": expiresAt,
	})
}
