package rongcloud

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const (
	AgentMessageStatusPending   = "pending"
	AgentMessageStatusCompleted = "completed"
	AgentMessageStatusFailed    = "failed"
	AgentMessageStatusTimeout   = "timeout"
	AgentMessageStatusCancelled = "cancelled"

	agentMessageDefaultTimeout = 300 * time.Second
	agentMessageMaxTimeout     = 600 * time.Second
	agentMessageRetention      = 5 * time.Minute
)

// AgentMessageSender puts one RC:TxtMsg on the wire and returns its msgUID.
// The channel factory binds it with the system RongCloud account.
type AgentMessageSender func(ctx context.Context, toUserID, content string) (msgUID string, err error)

type AgentMessageStartParams struct {
	RequestID      string
	SourceNodeID   string
	SourceRole     AgentMessageRoute
	Target         AgentMessageRoute
	SessionID      string
	ReplySessionID string
	Content        string
	Envelope       string
	SignKey        string
	Timeout        time.Duration
}

type AgentMessageRecord struct {
	RequestID          string `json:"requestId"`
	Status             string `json:"status"`
	Reply              string `json:"reply,omitempty"`
	SessionID          string `json:"sessionId,omitempty"`
	ReplySessionID     string `json:"replySessionId,omitempty"`
	ResponderSessionID string `json:"responderSessionId,omitempty"`
	Error              string `json:"error,omitempty"`

	SourceNodeID    string    `json:"-"`
	TargetNodeID    string    `json:"-"`
	TargetTransport string    `json:"-"`
	TargetVirtual   string    `json:"-"`
	SignKey         string    `json:"-"`
	CreatedAt       time.Time `json:"-"`
	ExpiresAt       time.Time `json:"-"`
	SettledAt       time.Time `json:"-"`
}

// AgentMessageBroker holds pending agent-to-agent requests in memory (the
// same lifetime model as OpsChatBroker and NodeRequestBroker: the HTTP caller
// and the RongCloud webhook share one process). It correlates the reply by
// requestId, validates the sender transport and HMAC signature, and keeps
// settled results readable for a short retention window so a polling CLI can
// collect them.
type AgentMessageBroker struct {
	logger *slog.Logger

	mu      sync.Mutex
	now     func() time.Time
	send    AgentMessageSender
	records map[string]*AgentMessageRecord
}

func NewAgentMessageBroker(logger *slog.Logger) *AgentMessageBroker {
	if logger == nil {
		logger = slog.Default()
	}
	return &AgentMessageBroker{
		logger:  logger,
		now:     time.Now,
		records: make(map[string]*AgentMessageRecord),
	}
}

// BindSender wires the channel that can send RC:TxtMsg as the system node.
func (b *AgentMessageBroker) BindSender(send AgentMessageSender) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.send = send
}

func (b *AgentMessageBroker) sweepLocked(now time.Time) {
	for id, rec := range b.records {
		if rec.Status == AgentMessageStatusPending {
			if !now.Before(rec.ExpiresAt) {
				rec.Status = AgentMessageStatusTimeout
				rec.Error = "agent reply timed out"
				rec.SettledAt = now
			}
			continue
		}
		if !rec.SettledAt.IsZero() && now.Sub(rec.SettledAt) > agentMessageRetention {
			delete(b.records, id)
		}
	}
}

// Start records one request and sends its signed envelope to the target
// user's transport account.
func (b *AgentMessageBroker) Start(ctx context.Context, p AgentMessageStartParams) (AgentMessageRecord, error) {
	if b == nil {
		return AgentMessageRecord{}, errors.New("rongcloud: agent message broker unavailable")
	}
	if strings.TrimSpace(p.RequestID) == "" || strings.TrimSpace(p.Envelope) == "" {
		return AgentMessageRecord{}, errors.New("rongcloud: requestId and envelope are required")
	}
	if strings.TrimSpace(p.Target.TransportTargetID) == "" {
		return AgentMessageRecord{}, errors.New("rongcloud: target transport id is required")
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = agentMessageDefaultTimeout
	}
	if timeout > agentMessageMaxTimeout {
		timeout = agentMessageMaxTimeout
	}

	b.mu.Lock()
	if b.send == nil {
		b.mu.Unlock()
		return AgentMessageRecord{}, errors.New("rongcloud: agent message sender not bound")
	}
	now := b.now()
	b.sweepLocked(now)
	rec := &AgentMessageRecord{
		RequestID:       p.RequestID,
		Status:          AgentMessageStatusPending,
		SessionID:       p.SessionID,
		ReplySessionID:  p.ReplySessionID,
		SourceNodeID:    p.SourceNodeID,
		TargetNodeID:    p.Target.NodeID,
		TargetTransport: p.Target.TransportTargetID,
		TargetVirtual:   p.Target.VirtualTargetID,
		SignKey:         p.SignKey,
		CreatedAt:       now,
		ExpiresAt:       now.Add(timeout),
	}
	if prev := b.records[p.RequestID]; prev != nil {
		b.mu.Unlock()
		return AgentMessageRecord{}, errors.New("rongcloud: duplicate requestId")
	}
	b.records[p.RequestID] = rec
	send := b.send
	snapshot := *rec
	b.mu.Unlock()

	msgUID, err := send(ctx, p.Target.TransportTargetID, p.Envelope)
	if err != nil {
		b.mu.Lock()
		if current := b.records[p.RequestID]; current != nil && current.Status == AgentMessageStatusPending {
			current.Status = AgentMessageStatusFailed
			current.Error = "send failed"
			current.SettledAt = b.now()
		}
		b.mu.Unlock()
		b.logger.Warn("agent message: send failed", "request_id", p.RequestID, "target_node", p.Target.NodeID, "error", err)
		return AgentMessageRecord{}, err
	}
	b.logger.Info("agent message: request sent", "request_id", p.RequestID, "source_node", p.SourceNodeID, "target_node", p.Target.NodeID, "msg_uid", msgUID)
	return snapshot, nil
}

// Get returns the latest state of one request, expiring stale pending rows.
// The caller must verify that the authenticated source matches SourceNodeID.
func (b *AgentMessageBroker) Get(requestID string) (AgentMessageRecord, bool) {
	if b == nil {
		return AgentMessageRecord{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweepLocked(b.now())
	rec := b.records[strings.TrimSpace(requestID)]
	if rec == nil {
		return AgentMessageRecord{}, false
	}
	return *rec, true
}

// Accept claims an inbound agent_reply from the RongCloud webhook. It returns
// true whenever the message was an agent_reply envelope (even if rejected or
// duplicated) so the generic inbound pipeline never treats it as a human
// prompt.
func (b *AgentMessageBroker) Accept(msg NormalizedMessage) bool {
	if b == nil || msg.ObjectName != objectNameText {
		return false
	}
	env, err := DecodeAgentMessageEnvelope(msg.Content)
	if err != nil || env == nil {
		return false
	}
	if env.Kind == AgentMessageKindRequest {
		// RongCloud echoes server-published messages back to the webhook.
		// Swallow the agent_request copy so the generic channel pipeline never
		// treats it as a human message (and never writes it into chat history).
		return strings.TrimSpace(env.Auth) != ""
	}
	if env.Kind != AgentMessageKindReply {
		return false
	}
	if strings.TrimSpace(env.RequestID) == "" {
		return false
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	b.sweepLocked(now)
	rec := b.records[env.RequestID]
	if rec == nil {
		b.logger.Debug("agent message: reply for unknown/expired request", "request_id", env.RequestID)
		return true
	}
	if rec.Status != AgentMessageStatusPending {
		return true
	}
	senderID := strings.TrimSpace(msg.FromUserID)
	if senderID == "" || (senderID != rec.TargetTransport && senderID != rec.TargetVirtual) {
		b.logger.Warn("agent message: reply sender mismatch", "request_id", env.RequestID, "from", senderID)
		return true
	}
	if !VerifyAgentMessageSignature(env, rec.SignKey) {
		b.logger.Warn("agent message: reply signature invalid", "request_id", env.RequestID)
		return true
	}
	rec.ResponderSessionID = strings.TrimSpace(env.SessionID)
	if strings.TrimSpace(env.Error) != "" {
		rec.Status = AgentMessageStatusFailed
		rec.Error = strings.TrimSpace(env.Error)
	} else {
		rec.Status = AgentMessageStatusCompleted
		rec.Reply = env.Content
	}
	rec.SettledAt = now
	b.logger.Info("agent message: reply settled", "request_id", env.RequestID, "status", rec.Status, "responder_session", rec.ResponderSessionID)
	return true
}
