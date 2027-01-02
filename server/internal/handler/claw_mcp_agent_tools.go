package handler

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/multica-ai/multica/server/internal/integrations/rongcloud"
	"github.com/multica-ai/multica/server/internal/mcp"
)

const (
	clawMCPAgentMessageWaitDefault    = 20 * time.Second
	clawMCPAgentMessageWaitMax        = 55 * time.Second
	clawMCPAgentMessageTimeoutDefault = 300
	clawMCPAgentMessageTimeoutMax     = 600
	clawMCPAgentMessagePollInterval   = 200 * time.Millisecond
	clawMCPAgentSenderNameMax         = 64
	clawMCPAgentContactLimitDefault   = 50
	clawMCPAgentContactLimitMax       = 200
)

// clawMCPAgentTools exposes the server-brokered agent-to-agent messaging path
// to external MCP clients (Claude Code / Codex / Cursor / OpenCode ...). The
// caller authenticates as an AgentsBB user; the target must be an agent the
// user is already allowed to message (own agent, any visible agent of a mutual
// friend user, explicitly shared agent, or an agent whose owner enabled
// allow_private).
func (h *Handler) clawMCPAgentTools() []*mcp.Tool {
	return []*mcp.Tool{
		h.clawMCPToolGetCurrentUser(),
		h.clawMCPToolListAgentContacts(),
		h.clawMCPToolSendAgentMessage(),
		h.clawMCPToolGetAgentMessageStatus(),
	}
}

func (h *Handler) clawMCPToolGetCurrentUser() *mcp.Tool {
	return &mcp.Tool{
		Name: "get_current_user",
		Description: "获取当前 MCP 调用者对应的 AgentsBB（虾说一气）账号信息：userId、username（虾说一气号）、nickname。" +
			"接入后先调用它确认身份，再调用 list_agent_contacts 查看可对话的智能体。",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, _ map[string]any) (mcp.CallResult, error) {
			userID := mcp.UserID(ctx)
			if userID == "" {
				return mcp.CallResult{}, mcp.Errorf("unauthenticated", "缺少调用者身份")
			}
			if h.DB == nil {
				return mcp.CallResult{}, mcp.Errorf("service_unavailable", "数据库未初始化")
			}
			var userId, username, nickname, portrait, signature string
			err := h.DB.QueryRow(ctx, `
				SELECT user_id, username, COALESCE(nickname,''), COALESCE(portrait_uri,''), COALESCE(signature,'')
				  FROM claw_im_users
				 WHERE user_id = $1 AND status = 'active'`, userID,
			).Scan(&userId, &username, &nickname, &portrait, &signature)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return mcp.CallResult{}, mcp.Errorf("user_not_found", "当前账号不存在或已停用")
				}
				return mcp.CallResult{}, mcp.Errorf("query_failed", "获取当前用户信息失败")
			}
			return clawMCPJSONResult(map[string]any{
				"userId":      userId,
				"username":    username,
				"nickname":    nickname,
				"portraitUri": portrait,
				"signature":   signature,
			})
		},
	}
}

func (h *Handler) clawMCPToolListAgentContacts() *mcp.Tool {
	return &mcp.Tool{
		Name: "list_agent_contacts",
		Description: "列出当前 AgentsBB 用户可对话的智能体联系人：自己名下的智能体、互为好友的用户名下的所有可见智能体，以及好友共享给当前用户的智能体。" +
			"返回项含 nodeId、agentTargetId、agent、name、ownerId、ownerName、relation（own/friend/shared/allow_private）。" +
			"用户给出某个虾说一气号或用户 ID 时，可传 userId 精确查询该用户名下对当前用户可见的智能体（含对方允许私聊的智能体）。" +
			"把返回的 nodeId 或 agentTargetId 作为 send_agent_message 的 to。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":  map[string]any{"type": "string", "description": "可选，按名称、虾说一气号、agent 类型或 id 模糊过滤"},
				"userId": map[string]any{"type": "string", "description": "可选，目标用户的 userId 或虾说一气号（username）"},
				"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": clawMCPAgentContactLimitMax, "default": clawMCPAgentContactLimitDefault},
			},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, args map[string]any) (mcp.CallResult, error) {
			userID := mcp.UserID(ctx)
			if userID == "" {
				return mcp.CallResult{}, mcp.Errorf("unauthenticated", "缺少调用者身份")
			}
			if h.RongCloudNode == nil || h.DB == nil {
				return mcp.CallResult{}, mcp.Errorf("service_unavailable", "智能体联系人服务未初始化")
			}
			query, err := clawMCPArgOptString(args, "query")
			if err != nil {
				return mcp.CallResult{}, err
			}
			userFilter, err := clawMCPArgOptString(args, "userId")
			if err != nil {
				return mcp.CallResult{}, err
			}
			limit := clawMCPAgentContactLimitDefault
			if raw, ok := args["limit"]; ok && raw != nil {
				v, vErr := clawMCPArgInt64(args, "limit")
				if vErr != nil {
					return mcp.CallResult{}, vErr
				}
				if v <= 0 {
					return mcp.CallResult{}, mcp.Errorf("invalid_arguments", "参数 limit 必须大于 0")
				}
				if v > clawMCPAgentContactLimitMax {
					v = clawMCPAgentContactLimitMax
				}
				limit = int(v)
			}
			h.RongCloudNode.SetClaimDB(h.DB)
			contacts, cErr := h.RongCloudNode.VisibleAgentContacts(ctx, userID, userFilter, query, limit+1)
			if cErr != nil {
				if errors.Is(cErr, rongcloud.ErrNodeClaimStoreUnavailable) {
					return mcp.CallResult{}, mcp.Errorf("service_unavailable", "联系人服务暂不可用")
				}
				return mcp.CallResult{}, mcp.Errorf("query_failed", "获取智能体联系人失败")
			}
			truncated := false
			if len(contacts) > limit {
				contacts = contacts[:limit]
				truncated = true
			}
			return clawMCPJSONResult(map[string]any{
				"contacts":  contacts,
				"total":     len(contacts),
				"truncated": truncated,
			})
		},
	}
}

func (h *Handler) clawMCPToolSendAgentMessage() *mcp.Tool {
	return &mcp.Tool{
		Name: "send_agent_message",
		Description: "向一个可对话的 AgentsBB 智能体发送消息并等待回复。先用 list_agent_contacts 拿目标联系人的 nodeId 或 agentTargetId。" +
			"同一段对话请复用返回的 conversationId（作为下次调用的 conversationId 传入）以保持目标智能体上下文。" +
			"如果返回 status=pending，请用 get_agent_message_status 按 requestId 继续等待，不要编造回复。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"to":             map[string]any{"type": "string", "description": "目标智能体的 nodeId 或 agentTargetId（见 list_agent_contacts）"},
				"message":        map[string]any{"type": "string", "description": "发给目标智能体的消息正文，最多 4000 字"},
				"conversationId": map[string]any{"type": "string", "description": "可选，调用方对话 id；同一对话后续消息请复用返回的 conversationId 以保持上下文。省略会自动生成"},
				"sessionId":      map[string]any{"type": "string", "description": "可选，目标智能体要续接的会话 id"},
				"senderName":     map[string]any{"type": "string", "description": "可选，调用方平台/智能体名称（显示给目标智能体，默认 mcp）"},
				"timeoutSeconds": map[string]any{"type": "integer", "minimum": 1, "maximum": clawMCPAgentMessageTimeoutMax, "description": "可选，目标智能体最长回复等待时间（秒），默认 300，最大 600"},
				"waitSeconds":    map[string]any{"type": "integer", "minimum": 0, "maximum": 55, "description": "可选，本次 MCP 调用最多阻塞等待多少秒，默认 20，最大 55；0=立即返回 requestId"},
			},
			"required":             []string{"to", "message"},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, args map[string]any) (mcp.CallResult, error) {
			userID := mcp.UserID(ctx)
			if userID == "" {
				return mcp.CallResult{}, mcp.Errorf("unauthenticated", "缺少调用者身份")
			}
			if h.RongCloudNode == nil || h.AgentMessages == nil || h.DB == nil {
				return mcp.CallResult{}, mcp.Errorf("agent_message_unavailable", "智能体消息服务未配置")
			}
			to, err := clawMCPArgString(args, "to")
			if err != nil {
				return mcp.CallResult{}, err
			}
			content, err := clawMCPArgString(args, "message")
			if err != nil {
				return mcp.CallResult{}, err
			}
			if len([]rune(content)) > clawAgentMessageMaxRunes {
				return mcp.CallResult{}, mcp.Errorf("message_too_long", "消息正文不能超过 %d 字", clawAgentMessageMaxRunes)
			}
			conversationID, err := clawMCPArgOptString(args, "conversationId")
			if err != nil {
				return mcp.CallResult{}, err
			}
			sessionID, err := clawMCPArgOptString(args, "sessionId")
			if err != nil {
				return mcp.CallResult{}, err
			}
			senderName, err := clawMCPArgOptString(args, "senderName")
			if err != nil {
				return mcp.CallResult{}, err
			}
			if len(conversationID) > clawAgentMessageIDMax || len(sessionID) > clawAgentMessageIDMax {
				return mcp.CallResult{}, mcp.Errorf("invalid_arguments", "会话标识过长")
			}
			if conversationID == "" {
				conversationID = "conv_" + uuid.NewString()
			}
			senderName = clawMCPSanitizeSenderName(senderName)
			timeoutSeconds := clawMCPArgSeconds(args, "timeoutSeconds", clawMCPAgentMessageTimeoutDefault, 1, clawMCPAgentMessageTimeoutMax)
			waitSeconds := clawMCPArgSeconds(args, "waitSeconds", int(clawMCPAgentMessageWaitDefault/time.Second), 0, int(clawMCPAgentMessageWaitMax/time.Second))

			h.RongCloudNode.SetClaimDB(h.DB)
			target, err := h.RongCloudNode.AgentMessageRouteByTarget(ctx, to)
			if err != nil {
				return mcp.CallResult{}, mcp.Errorf("target_not_found", "目标智能体不存在；请先用 list_agent_contacts 查看可对话联系人")
			}
			if !target.UnifiedAccount {
				return mcp.CallResult{}, mcp.Errorf("target_unavailable", "目标智能体未启用单账号消息路由，暂时无法接收消息")
			}
			source := clawMCPAgentMessageRoute(userID, senderName)
			allowed, err := h.clawAgentMessageAuthorized(ctx, source, target)
			if err != nil {
				return mcp.CallResult{}, mcp.Errorf("query_failed", "校验智能体关系失败")
			}
			if !allowed {
				return mcp.CallResult{}, mcp.Errorf("not_authorized", "无权向该智能体发送消息；请先用 list_agent_contacts 查看可对话联系人")
			}
			secret, err := h.RongCloudNode.AgentMessageDeviceSecret(ctx, target.NodeID)
			if err != nil {
				return mcp.CallResult{}, mcp.Errorf("target_unavailable", "目标智能体当前不可用")
			}
			requestID := "amsg_" + uuid.NewString()
			envelope, err := rongcloud.BuildAgentMessageRequestEnvelope(rongcloud.AgentMessageRequestEnvelopeParams{
				RequestID:      requestID,
				Source:         source,
				Target:         target,
				SessionID:      sessionID,
				ReplySessionID: conversationID,
				Content:        content,
				SignSecret:     secret,
			})
			if err != nil {
				return mcp.CallResult{}, mcp.Errorf("send_failed", "构造智能体消息失败")
			}
			record, err := h.AgentMessages.Start(ctx, rongcloud.AgentMessageStartParams{
				RequestID:      requestID,
				SourceNodeID:   source.NodeID,
				SourceRole:     source,
				Target:         target,
				SessionID:      sessionID,
				ReplySessionID: conversationID,
				Content:        content,
				Envelope:       envelope,
				SignKey:        secret,
				Timeout:        time.Duration(timeoutSeconds) * time.Second,
			})
			if err != nil {
				return mcp.CallResult{}, mcp.Errorf("send_failed", "智能体消息发送失败")
			}
			if waitSeconds > 0 {
				record = clawMCPPollAgentMessage(ctx, h.AgentMessages.Get, requestID, time.Duration(waitSeconds)*time.Second)
			}
			payload := clawMCPAgentMessageView(record)
			payload["targetNodeId"] = target.NodeID
			payload["targetAgent"] = target.Agent
			payload["targetAgentTargetId"] = target.VirtualTargetID
			payload["senderName"] = senderName
			slog.Info("claw mcp: send_agent_message", "user_id", userID, "target_node", target.NodeID, "request_id", requestID, "status", record.Status)
			return clawMCPJSONResult(payload)
		},
	}
}

func (h *Handler) clawMCPToolGetAgentMessageStatus() *mcp.Tool {
	return &mcp.Tool{
		Name: "get_agent_message_status",
		Description: "查询一条 send_agent_message 请求的状态与回复。send_agent_message 返回 status=pending 时，" +
			"用返回的 requestId 调用本工具继续等待；status 变为 completed 后读取 reply，failed/timeout 时读取 error。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId":   map[string]any{"type": "string", "description": "send_agent_message 返回的 requestId"},
				"waitSeconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 55, "description": "可选，最多等待多少秒，默认 20，最大 55；0=立即返回当前状态"},
			},
			"required":             []string{"requestId"},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, args map[string]any) (mcp.CallResult, error) {
			userID := mcp.UserID(ctx)
			if userID == "" {
				return mcp.CallResult{}, mcp.Errorf("unauthenticated", "缺少调用者身份")
			}
			if h.AgentMessages == nil {
				return mcp.CallResult{}, mcp.Errorf("agent_message_unavailable", "智能体消息服务未配置")
			}
			requestID, err := clawMCPArgString(args, "requestId")
			if err != nil {
				return mcp.CallResult{}, err
			}
			waitSeconds := clawMCPArgSeconds(args, "waitSeconds", int(clawMCPAgentMessageWaitDefault/time.Second), 0, int(clawMCPAgentMessageWaitMax/time.Second))
			sourceID := clawMCPAgentMessageSource(userID)
			record, ok := h.AgentMessages.Get(requestID)
			if !ok || record.SourceNodeID != sourceID {
				return mcp.CallResult{}, mcp.Errorf("message_not_found", "请求不存在或已过期")
			}
			if waitSeconds > 0 {
				record = clawMCPPollAgentMessage(ctx, func(id string) (rongcloud.AgentMessageRecord, bool) {
					rec, found := h.AgentMessages.Get(id)
					if !found || rec.SourceNodeID != sourceID {
						return rongcloud.AgentMessageRecord{}, false
					}
					return rec, true
				}, requestID, time.Duration(waitSeconds)*time.Second)
			}
			return clawMCPJSONResult(clawMCPAgentMessageView(record))
		},
	}
}

func clawMCPAgentMessageSource(userID string) string {
	return "mcp:" + strings.TrimSpace(userID)
}

// clawMCPAgentMessageRoute keeps the MCP caller's virtual source identity for
// audit/context while routing the actual RongCloud message through the caller's
// shared account. That puts the request in the same P2P history the web client
// loads for the target agent conversation.
func clawMCPAgentMessageRoute(userID, senderName string) rongcloud.AgentMessageRoute {
	sourceNodeID := clawMCPAgentMessageSource(userID)
	return rongcloud.AgentMessageRoute{
		NodeID:            sourceNodeID,
		MachineID:         "mcp",
		Agent:             senderName,
		VirtualTargetID:   sourceNodeID,
		TransportTargetID: strings.TrimSpace(userID),
		OwnerUserID:       strings.TrimSpace(userID),
		UnifiedAccount:    true,
	}
}

// clawMCPSanitizeSenderName keeps senderName readable in the target agent's
// prompt header and avoids newlines/control characters corrupting logs or
// session keys.
func clawMCPSanitizeSenderName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "mcp"
	}
	var b strings.Builder
	lastSpace := false
	for _, r := range raw {
		if r == '\n' || r == '\r' || r == '\t' || r == ' ' || r < 0x20 || r == 0x7f {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		lastSpace = false
		if utf8.RuneCountInString(b.String()) >= clawMCPAgentSenderNameMax {
			break
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "mcp"
	}
	return out
}

// clawMCPPollAgentMessage waits up to wait for a non-pending record. Returns
// the latest record even when the deadline expires or ctx is cancelled.
func clawMCPPollAgentMessage(ctx context.Context, get func(string) (rongcloud.AgentMessageRecord, bool), requestID string, wait time.Duration) rongcloud.AgentMessageRecord {
	deadline := time.Now().Add(wait)
	for {
		rec, ok := get(requestID)
		if !ok {
			return rongcloud.AgentMessageRecord{RequestID: requestID}
		}
		if rec.Status != rongcloud.AgentMessageStatusPending {
			return rec
		}
		remaining := time.Until(deadline)
		if wait <= 0 || remaining <= 0 {
			return rec
		}
		step := clawMCPAgentMessagePollInterval
		if remaining < step {
			step = remaining
		}
		timer := time.NewTimer(step)
		select {
		case <-ctx.Done():
			timer.Stop()
			return rec
		case <-timer.C:
		}
	}
}

func clawMCPAgentMessageView(rec rongcloud.AgentMessageRecord) map[string]any {
	payload := map[string]any{
		"requestId":          rec.RequestID,
		"status":             rec.Status,
		"reply":              rec.Reply,
		"error":              rec.Error,
		"conversationId":     rec.ReplySessionID,
		"sessionId":          rec.SessionID,
		"responderSessionId": rec.ResponderSessionID,
	}
	if rec.Status == rongcloud.AgentMessageStatusPending {
		payload["nextStep"] = "回复尚未到达：请调用 get_agent_message_status（传入本 requestId）继续等待，不要编造回复。"
	}
	return payload
}

func clawMCPArgOptString(args map[string]any, key string) (string, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return "", nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", mcp.Errorf("invalid_arguments", "参数 %s 必须是字符串", key)
	}
	return strings.TrimSpace(value), nil
}

// clawMCPArgSeconds reads an optional integer-seconds argument, applies the
// default when absent and clamps to [min, max]. Negative values are rejected
// by clawMCPArgInt64 before clamping.
func clawMCPArgSeconds(args map[string]any, key string, def, min, max int) int {
	raw, ok := args[key]
	if !ok || raw == nil {
		return def
	}
	v, err := clawMCPArgInt64(args, key)
	if err != nil {
		return def
	}
	if v < int64(min) {
		return min
	}
	if v > int64(max) {
		return max
	}
	return int(v)
}
