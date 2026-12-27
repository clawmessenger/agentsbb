package rongcloud

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Agent-to-agent message protocol.
//
// Both directions ride the existing unified-account RC:TxtMsg transport
// between the source and target owners' shared accounts, matching the direct
// CLI-to-CLI path. The request envelope is signed with the target node's
// device credential secret, so a device can verify that this is an authorized
// agent request rather than an arbitrary RongCloud peer. The target agent
// answers with an agent_reply envelope back to the source shared account; the
// server broker matches it by requestId and returns the content to the waiting
// caller, while RongCloud retains the P2P exchange for the web chat history.
//
// Keep the signing string byte-for-byte in sync with the CLI's
// server/internal/devicecli/envelope.SigningString.

const (
	AgentMessageKindRequest = "agent_request"
	AgentMessageKindReply   = "agent_reply"
	AgentMessageKindAgent   = "agent"

	AgentMessageWebMirrorPrefix = "mcpweb_"
)

type AgentMessageEnvelope struct {
	Kind           string `json:"kind,omitempty"`
	MachineID      string `json:"machineId,omitempty"`
	Agent          string `json:"agent,omitempty"`
	SessionID      string `json:"sessionId,omitempty"`
	TargetID       string `json:"targetId,omitempty"`
	AgentTargetID  string `json:"agentTargetId,omitempty"`
	Content        string `json:"content"`
	RequestID      string `json:"requestId,omitempty"`
	ReplySessionID string `json:"replySessionId,omitempty"`
	FromMachineID  string `json:"fromMachineId,omitempty"`
	FromAgent      string `json:"fromAgent,omitempty"`
	FromTargetID   string `json:"fromTargetId,omitempty"`
	Auth           string `json:"auth,omitempty"`
	Error          string `json:"error,omitempty"`
}

func AgentMessageSigningString(e AgentMessageEnvelope) string {
	return strings.Join([]string{
		e.Kind, e.RequestID, e.MachineID, e.Agent, e.SessionID, e.ReplySessionID,
		e.FromMachineID, e.FromAgent, e.FromTargetID, e.TargetID, e.AgentTargetID,
		e.Content, e.Error,
	}, "\n")
}

func SignAgentMessageEnvelope(e AgentMessageEnvelope, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(AgentMessageSigningString(e)))
	return hex.EncodeToString(mac.Sum(nil))
}

func VerifyAgentMessageSignature(e *AgentMessageEnvelope, secret string) bool {
	if e == nil || strings.TrimSpace(e.Auth) == "" || strings.TrimSpace(secret) == "" {
		return false
	}
	expected := SignAgentMessageEnvelope(*e, secret)
	return hmac.Equal([]byte(expected), []byte(strings.ToLower(strings.TrimSpace(e.Auth))))
}

// AgentPeerAuthPayload is the canonical string for a short-lived peer
// capability token. The server signs it with the target node's device secret
// when a source agent resolves a route; the target CLI verifies it locally
// before executing a direct CLI-to-CLI agent_request.
func AgentPeerAuthPayload(sourceNodeID, targetNodeID, sourceTransportID string, expiresAt int64) string {
	return strings.Join([]string{
		"peer_auth", sourceNodeID, targetNodeID, sourceTransportID, strconv.FormatInt(expiresAt, 10),
	}, "\n")
}

func SignAgentPeerAuth(secret, sourceNodeID, targetNodeID, sourceTransportID string, expiresAt int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(AgentPeerAuthPayload(sourceNodeID, targetNodeID, sourceTransportID, expiresAt)))
	return hex.EncodeToString(mac.Sum(nil))
}

func DecodeAgentMessageEnvelope(raw string) (*AgentMessageEnvelope, error) {
	var e AgentMessageEnvelope
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		return nil, err
	}
	if e.Kind == "" || e.RequestID == "" {
		return nil, errors.New("rongcloud: not an agent message envelope")
	}
	return &e, nil
}

// AgentMessageRoute is the server-side view of one agent target.
// VirtualTargetID is the agent's virtual node RongCloud id (the conversation
// identity shown to users, e.g. codex_3312...). TransportTargetID is where the
// RongCloud message must actually be delivered: the owner's shared user id in
// unified-account mode, otherwise the virtual node account itself.
type AgentMessageRoute struct {
	NodeID            string
	MachineID         string
	Agent             string
	VirtualTargetID   string
	TransportTargetID string
	OwnerUserID       string
	UnifiedAccount    bool
	AllowPrivate      bool
}

// AgentMessageRouteByNodeID resolves a bound agent node by its business node
// id (the value stored on rongcloud_node.node_id).
func (s *NodeService) AgentMessageRouteByNodeID(ctx context.Context, nodeID string) (AgentMessageRoute, error) {
	nodeID = strings.TrimSpace(nodeID)
	if s == nil || s.queries == nil || nodeID == "" {
		return AgentMessageRoute{}, errors.New("rongcloud: agent node not found")
	}
	node, err := s.queries.GetRongCloudNodeByNodeID(ctx, nodeID)
	if err != nil {
		return AgentMessageRoute{}, err
	}
	return s.agentMessageRouteForNode(ctx, node)
}

// AgentMessageRouteByTarget accepts either a business node id (node_...) or a
// virtual agent RongCloud id (e.g. codex_3312...).
func (s *NodeService) AgentMessageRouteByTarget(ctx context.Context, target string) (AgentMessageRoute, error) {
	target = strings.TrimSpace(target)
	if s == nil || s.queries == nil || target == "" {
		return AgentMessageRoute{}, errors.New("rongcloud: agent target not found")
	}
	if node, err := s.queries.GetRongCloudNodeByNodeID(ctx, target); err == nil {
		if route, routeErr := s.agentMessageRouteForNode(ctx, node); routeErr == nil {
			return route, nil
		}
	}
	node, err := s.queries.GetRongCloudNodeByRongCloudUserID(ctx, target)
	if err != nil {
		return AgentMessageRoute{}, err
	}
	return s.agentMessageRouteForNode(ctx, node)
}

func (s *NodeService) agentMessageRouteForNode(ctx context.Context, node db.RongcloudNode) (AgentMessageRoute, error) {
	if !node.AiType.Valid || strings.TrimSpace(node.AiType.String) == "" || strings.TrimSpace(node.NodeID) == "" {
		return AgentMessageRoute{}, errors.New("rongcloud: target is not an agent node")
	}
	route := AgentMessageRoute{
		NodeID:            node.NodeID,
		MachineID:         strings.TrimSpace(node.MachineID),
		Agent:             strings.TrimSpace(node.AiType.String),
		VirtualTargetID:   strings.TrimSpace(node.RongcloudUserID),
		TransportTargetID: strings.TrimSpace(node.RongcloudUserID),
		AllowPrivate:      node.AllowPrivate,
	}
	route.OwnerUserID = s.agentMessageOwner(ctx, node)
	if s.unifiedAccount.Load() {
		if userID, _, ok := s.sharedUserToken(ctx, node); ok && strings.TrimSpace(userID) != "" {
			route.TransportTargetID = strings.TrimSpace(userID)
			route.UnifiedAccount = true
		}
	}
	return route, nil
}

// agentMessageOwner returns the claw_im_users id projected on rongcloud_node.
// If the node row has no projection yet, fall back to a sibling claimed node on
// the same machine (same order as sharedUserToken).
func (s *NodeService) agentMessageOwner(ctx context.Context, node db.RongcloudNode) string {
	if node.ClaimedByUserID.Valid {
		if owner := strings.TrimSpace(node.ClaimedByUserID.String); owner != "" {
			return owner
		}
	}
	dbtx := s.claimStore()
	if dbtx == nil {
		return ""
	}
	machineID := strings.TrimSpace(node.MachineID)
	if machineID == "" {
		return ""
	}
	var owner string
	if err := dbtx.QueryRow(ctx,
		`SELECT COALESCE(claimed_by_user_id, '') FROM rongcloud_node
		  WHERE machine_id = $1 AND claimed_by_user_id IS NOT NULL AND btrim(claimed_by_user_id) <> ''
		  ORDER BY updated_at DESC LIMIT 1`, machineID).Scan(&owner); err != nil {
		return ""
	}
	return strings.TrimSpace(owner)
}

// AgentMessageDeviceSecret decrypts the device credential secret for a node.
// It is the HMAC key used to authenticate agent_request envelopes sent to that
// node (and agent_reply envelopes sent back by it).
func (s *NodeService) AgentMessageDeviceSecret(ctx context.Context, nodeID string) (string, error) {
	if s == nil || s.queries == nil || s.box == nil {
		return "", errors.New("rongcloud: device credential store unavailable")
	}
	node, err := s.queries.GetRongCloudNodeByNodeID(ctx, strings.TrimSpace(nodeID))
	if err != nil {
		return "", fmt.Errorf("rongcloud: load node for device secret: %w", err)
	}
	device, err := s.queries.GetRongCloudDeviceByNodeID(ctx, node.ID)
	if err != nil {
		return "", fmt.Errorf("rongcloud: load device credential: %w", err)
	}
	if !device.CredentialSecretEncrypted.Valid {
		return "", errors.New("rongcloud: device credential secret missing")
	}
	sealed, err := base64.StdEncoding.DecodeString(device.CredentialSecretEncrypted.String)
	if err != nil {
		return "", fmt.Errorf("rongcloud: device secret encoding: %w", err)
	}
	plain, err := s.box.Open(sealed)
	if err != nil {
		return "", fmt.Errorf("rongcloud: decrypt device secret: %w", err)
	}
	return string(plain), nil
}

type AgentMessageRequestEnvelopeParams struct {
	RequestID      string
	Source         AgentMessageRoute
	Target         AgentMessageRoute
	SessionID      string
	ReplySessionID string
	Content        string
	SignSecret     string
}

// BuildAgentMessageRequestEnvelope builds and signs the RC:TxtMsg content sent
// to the target agent. machineId/agent always describe the recipient so the
// target CLI can filter shared-account traffic; from* describe the requesting
// agent for prompt attribution and diagnostics.
func BuildAgentMessageRequestEnvelope(p AgentMessageRequestEnvelopeParams) (string, error) {
	if strings.TrimSpace(p.RequestID) == "" || strings.TrimSpace(p.Content) == "" {
		return "", errors.New("rongcloud: requestId and content are required")
	}
	if strings.TrimSpace(p.Target.MachineID) == "" || strings.TrimSpace(p.Target.Agent) == "" || strings.TrimSpace(p.Target.TransportTargetID) == "" {
		return "", errors.New("rongcloud: target route is incomplete")
	}
	env := AgentMessageEnvelope{
		Kind:           AgentMessageKindRequest,
		RequestID:      p.RequestID,
		MachineID:      p.Target.MachineID,
		Agent:          p.Target.Agent,
		SessionID:      strings.TrimSpace(p.SessionID),
		ReplySessionID: strings.TrimSpace(p.ReplySessionID),
		TargetID:       p.Target.TransportTargetID,
		AgentTargetID:  p.Target.VirtualTargetID,
		FromMachineID:  p.Source.MachineID,
		FromAgent:      p.Source.Agent,
		FromTargetID:   p.Source.VirtualTargetID,
		Content:        p.Content,
	}
	env.Auth = SignAgentMessageEnvelope(env, p.SignSecret)
	raw, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// BuildAgentMessageWebReplyEnvelope builds a display-only agent bubble for
// the source owner's web history. KindAgent makes the web client render it as
// an AI message; the mcpweb_ request id lets the server webhook swallow its
// echo and keeps every device runtime from mistaking it for an instruction.
func BuildAgentMessageWebReplyEnvelope(requestID string, target AgentMessageRoute, sourceTransportID, content string) (string, error) {
	requestID = strings.TrimSpace(requestID)
	content = strings.TrimSpace(content)
	sourceTransportID = strings.TrimSpace(sourceTransportID)
	if requestID == "" || content == "" || sourceTransportID == "" {
		return "", errors.New("rongcloud: requestId, content and source transport are required")
	}
	if strings.TrimSpace(target.MachineID) == "" || strings.TrimSpace(target.Agent) == "" || strings.TrimSpace(target.VirtualTargetID) == "" {
		return "", errors.New("rongcloud: target route is incomplete")
	}
	env := AgentMessageEnvelope{
		Kind:          AgentMessageKindAgent,
		RequestID:     AgentMessageWebMirrorPrefix + "reply_" + requestID,
		MachineID:     target.MachineID,
		Agent:         target.Agent,
		TargetID:      sourceTransportID,
		AgentTargetID: target.VirtualTargetID,
		FromMachineID: target.MachineID,
		FromAgent:     target.Agent,
		FromTargetID:  target.VirtualTargetID,
		Content:       content,
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
