package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/integrations/rongcloud"
)

const (
	clawAgentMessageMaxRunes = 4000
	clawAgentMessageIDMax    = 256
	clawAgentMessageTimeout  = 300
)

// ClawAgentMessageSend POST /api/claw/agent-messages
//
// Authenticated with the calling agent's device credential (nodeId +
// credentialId + secret — the same credential the supervised `agentsbb run
// --agent` child inherits as AGENTSBB_AGENT_CREDS). The server resolves the
// target agent by node id or virtual RongCloud id, checks that the two users
// are allowed to talk to each other's agents (same owner, an approved
// im_friend_request share, or the target owner allowing private messages),
// signs an agent_request envelope with the target device secret and delivers
// it over RongCloud. The CLI command polls /status for the reply.
func (h *Handler) ClawAgentMessageSend(w http.ResponseWriter, r *http.Request) {
	if h.RongCloudNode == nil || h.AgentMessages == nil {
		clawJSON(w, 503, 503, "智能体消息服务未配置", nil)
		return
	}
	var req struct {
		NodeID         string `json:"nodeId"`
		CredentialID   string `json:"credentialId"`
		Secret         string `json:"secret"`
		To             string `json:"to"`
		SessionID      string `json:"sessionId"`
		ReplySessionID string `json:"replySessionId"`
		Content        string `json:"content"`
		TimeoutSeconds int    `json:"timeoutSeconds"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求体无法解析", nil)
		return
	}
	req.NodeID = strings.TrimSpace(req.NodeID)
	req.CredentialID = strings.TrimSpace(req.CredentialID)
	req.Secret = strings.TrimSpace(req.Secret)
	req.To = strings.TrimSpace(req.To)
	req.SessionID = strings.TrimSpace(req.SessionID)
	req.ReplySessionID = strings.TrimSpace(req.ReplySessionID)
	if req.NodeID == "" || req.CredentialID == "" || req.Secret == "" {
		clawJSON(w, 400, 400, "缺少设备凭据", nil)
		return
	}
	if req.To == "" {
		clawJSON(w, 400, 400, "缺少目标智能体", nil)
		return
	}
	if strings.TrimSpace(req.Content) == "" {
		clawJSON(w, 400, 400, "消息内容不能为空", nil)
		return
	}
	if len([]rune(req.Content)) > clawAgentMessageMaxRunes {
		clawJSON(w, 400, 400, "消息内容过长", nil)
		return
	}
	if len(req.SessionID) > clawAgentMessageIDMax || len(req.ReplySessionID) > clawAgentMessageIDMax {
		clawJSON(w, 400, 400, "会话标识过长", nil)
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
		slog.Warn("claw: agent message authorize device failed", "nodeId", req.NodeID, "error", err)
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
	if !target.UnifiedAccount {
		clawJSON(w, 409, 409, "目标智能体未启用单账号消息路由", nil)
		return
	}
	allowed, err := h.clawAgentMessageAuthorized(ctx, source, target)
	if err != nil {
		slog.Warn("claw: agent message authorization check failed", "source", source.NodeID, "target", target.NodeID, "error", err)
		clawJSON(w, 500, 500, "校验智能体关系失败", nil)
		return
	}
	if !allowed {
		clawJSON(w, 403, 403, "无权向该智能体发送消息", nil)
		return
	}

	secret, err := h.RongCloudNode.AgentMessageDeviceSecret(ctx, target.NodeID)
	if err != nil {
		slog.Warn("claw: agent message target device secret unavailable", "target", target.NodeID, "error", err)
		clawJSON(w, 503, 503, "目标智能体会话凭据不可用", nil)
		return
	}
	requestID := "amsg_" + uuid.NewString()
	payload, err := rongcloud.BuildAgentMessageRequestEnvelope(rongcloud.AgentMessageRequestEnvelopeParams{
		RequestID: requestID, Source: source, Target: target,
		SessionID: req.SessionID, ReplySessionID: req.ReplySessionID,
		Content: req.Content, SignSecret: secret,
	})
	if err != nil {
		slog.Warn("claw: agent message envelope build failed", "requestId", requestID, "error", err)
		clawJSON(w, 500, 500, "构造智能体消息失败", nil)
		return
	}
	timeoutSeconds := req.TimeoutSeconds
	if timeoutSeconds <= 0 {
		timeoutSeconds = clawAgentMessageTimeout
	}
	if timeoutSeconds > 600 {
		timeoutSeconds = 600
	}
	record, err := h.AgentMessages.Start(ctx, rongcloud.AgentMessageStartParams{
		RequestID: requestID, SourceNodeID: source.NodeID, SourceRole: source, Target: target,
		SessionID: req.SessionID, ReplySessionID: req.ReplySessionID, Content: req.Content,
		Envelope: payload, SignKey: secret, Timeout: time.Duration(timeoutSeconds) * time.Second,
	})
	if err != nil {
		slog.Warn("claw: agent message send failed", "requestId", requestID, "target", target.NodeID, "error", err)
		clawJSON(w, 502, 502, "智能体消息发送失败", nil)
		return
	}
	clawJSON(w, 200, 200, "ok", map[string]interface{}{
		"requestId": record.RequestID, "status": record.Status,
		"sessionId": record.SessionID, "replySessionId": record.ReplySessionID,
		"targetNodeId": target.NodeID, "targetAgent": target.Agent,
	})
}

// ClawAgentMessageStatus POST /api/claw/agent-messages/status
//
// Polls one request. Authenticated with the same source device credential,
// and the caller must be the node that started the request.
func (h *Handler) ClawAgentMessageStatus(w http.ResponseWriter, r *http.Request) {
	if h.RongCloudNode == nil || h.AgentMessages == nil {
		clawJSON(w, 503, 503, "智能体消息服务未配置", nil)
		return
	}
	var req struct {
		NodeID       string `json:"nodeId"`
		CredentialID string `json:"credentialId"`
		Secret       string `json:"secret"`
		RequestID    string `json:"requestId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		clawJSON(w, 400, 400, "请求体无法解析", nil)
		return
	}
	if strings.TrimSpace(req.NodeID) == "" || strings.TrimSpace(req.CredentialID) == "" || strings.TrimSpace(req.Secret) == "" {
		clawJSON(w, 400, 400, "缺少设备凭据", nil)
		return
	}
	if strings.TrimSpace(req.RequestID) == "" {
		clawJSON(w, 400, 400, "缺少请求编号", nil)
		return
	}
	ctx := r.Context()
	sourceNode, err := h.RongCloudNode.AuthorizeDevice(ctx, strings.TrimSpace(req.NodeID), strings.TrimSpace(req.CredentialID), strings.TrimSpace(req.Secret))
	if err != nil {
		if errors.Is(err, rongcloud.ErrInvalidDeviceCredential) {
			clawJSON(w, 401, 401, "设备凭据无效", nil)
			return
		}
		clawJSON(w, 500, 500, "校验设备凭据失败", nil)
		return
	}
	record, ok := h.AgentMessages.Get(strings.TrimSpace(req.RequestID))
	if !ok || record.SourceNodeID != sourceNode.NodeID {
		clawJSON(w, 404, 404, "请求不存在或已过期", nil)
		return
	}
	clawJSON(w, 200, 200, "ok", map[string]interface{}{
		"requestId": record.RequestID, "status": record.Status, "reply": record.Reply,
		"sessionId": record.SessionID, "replySessionId": record.ReplySessionID,
		"responderSessionId": record.ResponderSessionID, "error": record.Error,
	})
}

// clawAgentMessageAuthorized decides whether two agent nodes may exchange
// messages. Same-owner agents always may; cross-user agents may talk when the
// two owners are mutual RongCloud friends (all agents under a friend's account
// become reachable), when the target owner opted into private chat
// (allow_private), or when an approved im_friend_request explicitly shares
// that target node with the source owner.
func (h *Handler) clawAgentMessageAuthorized(ctx context.Context, source, target rongcloud.AgentMessageRoute) (bool, error) {
	if source.OwnerUserID != "" && source.OwnerUserID == target.OwnerUserID {
		return true, nil
	}
	if target.AllowPrivate {
		return true, nil
	}
	if h.RongCloudNode != nil && source.OwnerUserID != "" && target.OwnerUserID != "" {
		friends, friendErr := h.RongCloudNode.UsersAreMutualFriends(ctx, source.OwnerUserID, target.OwnerUserID)
		if friendErr != nil {
			slog.Warn("claw: agent message friend relation check failed", "source", source.OwnerUserID, "target", target.OwnerUserID, "error", friendErr)
		} else if friends {
			return true, nil
		}
	}
	if h.DB == nil || source.OwnerUserID == "" || target.OwnerUserID == "" || target.VirtualTargetID == "" {
		return false, nil
	}
	var allowed bool
	err := h.DB.QueryRow(ctx, `
		SELECT EXISTS (
		  SELECT 1 FROM im_friend_request
		   WHERE from_user_id = $1
		     AND device_node_id = $2
		     AND to_user_id = $3
		     AND status = 1
		)`, source.OwnerUserID, target.VirtualTargetID, target.OwnerUserID).Scan(&allowed)
	if err != nil {
		return false, err
	}
	return allowed, nil
}
