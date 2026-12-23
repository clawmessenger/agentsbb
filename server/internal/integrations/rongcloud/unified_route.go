package rongcloud

// Unified-account delivery routing helpers.
//
// In the one-account model every agent/ops process on a machine connects to
// RongCloud with the user's shared account. Server-originated private traffic
// therefore goes to the owner's shared RongCloud user id and carries the
// routing metadata (machineId/agent/agentTargetId) in the message body.

import (
	"context"
	"encoding/json"
	"strings"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// DeliveryRoute describes how to deliver a private message to one agent (or
// legacy virtual node) target. When Enabled is false the caller keeps the
// pre-unified behavior (send straight to VirtualTargetID / RongCloudID).
type DeliveryRoute struct {
	Enabled           bool
	NodeID            string
	VirtualTargetID   string // legacy agent/node RongCloud id (conversation identity)
	MachineID         string
	Agent             string
	TransportTargetID string // actual RongCloud recipient (shared user id when Enabled)
}

// DeliveryRouteForNode resolves the delivery route for a node row. The
// machine-level claim is the source of truth for the owner/shared account;
// sibling claims on the same machine cover ops rows whose own projection is
// empty.
func (s *NodeService) DeliveryRouteForNode(ctx context.Context, node db.RongcloudNode) DeliveryRoute {
	route := DeliveryRoute{
		NodeID:            node.NodeID,
		VirtualTargetID:   strings.TrimSpace(node.RongcloudUserID),
		MachineID:         strings.TrimSpace(node.MachineID),
		Agent:             strings.TrimSpace(node.AiType.String),
		TransportTargetID: strings.TrimSpace(node.RongcloudUserID),
	}
	if s == nil || !s.unifiedAccount.Load() {
		return route
	}
	if route.MachineID == "" {
		route.MachineID = machineKeyFromRcID(route.VirtualTargetID)
	}
	userID, _, ok := s.sharedUserToken(ctx, node)
	if !ok || strings.TrimSpace(userID) == "" {
		return route
	}
	route.Enabled = true
	route.TransportTargetID = strings.TrimSpace(userID)
	return route
}

// DeliveryRouteByRongCloudID looks up a node by its virtual RongCloud id (or
// by the om_-prefixed ops alias clients use). Unknown ids keep the legacy
// direct-send route.
func (s *NodeService) DeliveryRouteByRongCloudID(ctx context.Context, rcID string) DeliveryRoute {
	original := strings.TrimSpace(rcID)
	route := DeliveryRoute{VirtualTargetID: original, TransportTargetID: original}
	if s == nil || !s.unifiedAccount.Load() || s.queries == nil || original == "" {
		return route
	}
	candidates := []string{original}
	if trimmed := strings.TrimPrefix(original, "om_"); trimmed != original && trimmed != "" {
		candidates = append(candidates, trimmed)
	}
	for _, candidate := range candidates {
		node, err := s.queries.GetRongCloudNodeByRongCloudUserID(ctx, candidate)
		if err != nil {
			continue
		}
		resolved := s.DeliveryRouteForNode(ctx, node)
		resolved.VirtualTargetID = original
		if strings.HasPrefix(original, "om_") && resolved.Agent == "" {
			resolved.Agent = "ops"
		}
		return resolved
	}
	return route
}

// DeliveryRouteByNodeID resolves a route by the business node id (node_xxx).
func (s *NodeService) DeliveryRouteByNodeID(ctx context.Context, nodeID string) DeliveryRoute {
	nodeID = strings.TrimSpace(nodeID)
	if s != nil && s.unifiedAccount.Load() && s.queries != nil && nodeID != "" {
		if node, err := s.queries.GetRongCloudNodeByNodeID(ctx, nodeID); err == nil {
			return s.DeliveryRouteForNode(ctx, node)
		}
	}
	return DeliveryRoute{NodeID: nodeID}
}

// machineKeyFromRcID extracts the machine key from the standard virtual ids.
func machineKeyFromRcID(rcID string) string {
	id := strings.TrimSpace(rcID)
	if id == "" {
		return ""
	}
	if strings.HasPrefix(id, "om_") {
		id = strings.TrimPrefix(id, "om_")
	}
	if strings.HasPrefix(id, "rc_node_") {
		rest := strings.TrimPrefix(id, "rc_node_")
		if idx := strings.LastIndex(rest, "_"); idx > 0 {
			suffix := rest[idx+1:]
			if suffix == OpsAgentType || isKnownAgentName(suffix) {
				return rest[:idx]
			}
		}
		return rest
	}
	if strings.HasPrefix(id, "ops_") {
		return strings.TrimPrefix(id, "ops_")
	}
	if strings.HasSuffix(id, "_ops") {
		return machineKeyFromRcID(strings.TrimSuffix(id, "_ops"))
	}
	if idx := strings.Index(id, "_"); idx > 0 {
		return id[idx+1:]
	}
	return id
}

func isKnownAgentName(name string) bool {
	switch name {
	case "openclaw", "opencode", "codearts", "codex", "hermes", "claude", "kimi", "cursor",
		"qwen", "qwenpaw", "grok", "pi", "copilot", "codebuddy", "deveco", "reasonix",
		"dsh", "kiro", "antigravity", "qoder", "qoderclicn", "traecli", "mcode", "dim",
		"zeroclaw", "superwagie", "ops":
		return true
	}
	return false
}

// AgentTargetIDForRoute returns the virtual target id that clients display.
func (r DeliveryRoute) AgentTargetIDForRoute() string {
	if r.VirtualTargetID != "" {
		return r.VirtualTargetID
	}
	return r.TransportTargetID
}

// InjectCommandRoute adds routing metadata to a command JSON payload. Extra
// top-level fields are ignored by the device parser, while unified CLIs use
// them to drop traffic addressed to another agent on the same shared account.
func InjectCommandRoute(content []byte, route DeliveryRoute) []byte {
	if !route.Enabled || len(content) == 0 {
		return content
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(content, &payload); err != nil || payload == nil {
		return content
	}
	opts := map[string]string{
		"machineId": route.MachineID,
		"agent":     route.Agent,
		"targetId":  route.TransportTargetID,
	}
	if target := route.AgentTargetIDForRoute(); target != "" {
		opts["agentTargetId"] = target
	}
	for key, value := range opts {
		if value != "" {
			payload[key] = value
		}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return content
	}
	return encoded
}

// EncodeUnifiedUserTextEnvelope builds the RC:TxtMsg content for a
// server-originated instruction to an agent. Legacy routes keep the old
// {content, opsAgent} shape.
func EncodeUnifiedUserTextEnvelope(content string, route DeliveryRoute, opsAgent string, extras map[string]interface{}) (string, error) {
	if !route.Enabled {
		if opsAgent != "" {
			return encodeOpsTextContent(content, opsAgent), nil
		}
		return encodeTextContent(content), nil
	}
	payload := map[string]interface{}{
		"kind":      "user",
		"machineId": route.MachineID,
		"agent":     route.Agent,
		"targetId":  route.TransportTargetID,
		"content":   content,
	}
	if target := route.AgentTargetIDForRoute(); target != "" {
		payload["agentTargetId"] = target
	}
	if opsAgent != "" {
		payload["opsAgent"] = opsAgent
	}
	for key, value := range extras {
		if key == "" || key == "kind" || key == "machineId" || key == "agent" || key == "targetId" || key == "content" {
			continue
		}
		payload[key] = value
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// unifiedFriendNodeRecords returns the virtual agent contacts visible to one
// user in unified-account mode: their own claimed agents plus agents shared
// with them through an approved im_friend_request row. The list shape matches
// ListUserFriends / friend getList records so both HTTP and command clients
// receive the route metadata they need.
func unifiedFriendNodeRecords(ctx context.Context, dbtx db.DBTX, viewerID string) []map[string]interface{} {
	if dbtx == nil || strings.TrimSpace(viewerID) == "" {
		return nil
	}
	seen := make(map[string]bool)
	out := make([]map[string]interface{}, 0, 8)
	ownerName := ""
	_ = dbtx.QueryRow(ctx,
		`SELECT COALESCE(NULLIF(nickname,''), NULLIF(username,''), '') FROM claw_im_users WHERE user_id = $1`,
		viewerID).Scan(&ownerName)
	appendRows := func(rows interface {
		Next() bool
		Scan(...interface{}) error
		Close()
		Err() error
	}, shared bool) {
		defer rows.Close()
		for rows.Next() {
			var rcID, name, portrait, aiType, machineID, nodeID, ownerID, ownerDisplay string
			var err error
			if shared {
				err = rows.Scan(&rcID, &name, &portrait, &aiType, &machineID, &nodeID, &ownerID, &ownerDisplay)
			} else {
				err = rows.Scan(&rcID, &name, &portrait, &aiType, &machineID, &nodeID)
				ownerID, ownerDisplay = viewerID, ownerName
			}
			if err != nil || rcID == "" || seen[rcID] || strings.EqualFold(aiType, OpsAgentType) {
				continue
			}
			if machineID != "" && rcID == "rc_node_"+machineIdentityKey(machineID) {
				continue
			}
			seen[rcID] = true
			if name == "" {
				name = rcID
			}
			record := map[string]interface{}{
				"userId":         rcID,
				"username":       rcID,
				"nickname":       name,
				"portraitUri":    portrait,
				"ownerId":        ownerID,
				"nodeId":         nodeID,
				"machineId":      machineID,
				"agent":          aiType,
				"imTargetId":     ownerID,
				"unifiedAccount": true,
			}
			if ownerDisplay != "" {
				record["ownerName"] = ownerDisplay
			}
			out = append(out, record)
		}
	}
	if rows, err := dbtx.Query(ctx, `
		SELECT n.rongcloud_user_id, COALESCE(u.name,''), COALESCE(u.portrait_uri,''),
		       COALESCE(n.ai_type,''), COALESCE(n.machine_id,''), COALESCE(n.node_id,'')
		  FROM rongcloud_node n
		  LEFT JOIN rongcloud_user u ON u.rongcloud_user_id = n.rongcloud_user_id
		 WHERE n.claimed_by_user_id = $1
		 ORDER BY n.created_at ASC`, viewerID); err == nil {
		appendRows(rows, false)
	}
	if rows, err := dbtx.Query(ctx, `
		SELECT n.rongcloud_user_id, COALESCE(u.name,''), COALESCE(u.portrait_uri,''),
		       COALESCE(n.ai_type,''), COALESCE(n.machine_id,''), COALESCE(n.node_id,''),
		       r.to_user_id,
		       COALESCE(NULLIF(o.nickname,''), NULLIF(o.username,''), r.to_user_id)
		  FROM im_friend_request r
		  JOIN rongcloud_node n ON n.rongcloud_user_id = r.device_node_id
		  LEFT JOIN rongcloud_user u ON u.rongcloud_user_id = n.rongcloud_user_id
		  LEFT JOIN claw_im_users o ON o.user_id = r.to_user_id
		 WHERE r.from_user_id = $1 AND r.status = 1
		   AND n.claimed_by_user_id = r.to_user_id
		 ORDER BY r.decided_at ASC`, viewerID); err == nil {
		appendRows(rows, true)
	}
	return out
}
