package handler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/integrations/rongcloud"
	"github.com/multica-ai/multica/server/internal/mcp"
)

func TestClawMCPAgentToolsDeclareSchemas(t *testing.T) {
	h := &Handler{}
	tools := h.clawMCPAgentTools()
	if len(tools) != 4 {
		t.Fatalf("agent tool count = %d, want 4", len(tools))
	}
	byName := map[string]*mcp.Tool{}
	for _, tool := range tools {
		byName[tool.Name] = tool
		if strings.TrimSpace(tool.Description) == "" {
			t.Fatalf("tool %q has no description", tool.Name)
		}
		if tool.InputSchema["type"] != "object" {
			t.Fatalf("tool %q schema is not an object schema", tool.Name)
		}
	}
	for _, name := range []string{"get_current_user", "list_agent_contacts", "send_agent_message", "get_agent_message_status"} {
		if byName[name] == nil {
			t.Fatalf("agent tool %q not registered", name)
		}
	}
	required, ok := byName["send_agent_message"].InputSchema["required"].([]string)
	if !ok || len(required) != 2 || required[0] != "to" || required[1] != "message" {
		t.Fatalf("send_agent_message required = %#v", byName["send_agent_message"].InputSchema["required"])
	}
	statusRequired, ok := byName["get_agent_message_status"].InputSchema["required"].([]string)
	if !ok || len(statusRequired) != 1 || statusRequired[0] != "requestId" {
		t.Fatalf("get_agent_message_status required = %#v", byName["get_agent_message_status"].InputSchema["required"])
	}
}

func TestClawMCPAgentMessageSourceIsUserScoped(t *testing.T) {
	if got := clawMCPAgentMessageSource("u1"); got != "mcp:u1" {
		t.Fatalf("source = %q", got)
	}
	if clawMCPAgentMessageSource("u1") == clawMCPAgentMessageSource("u2") {
		t.Fatal("different users must get different source ids")
	}
}

func TestClawMCPAgentMessageRouteUsesCallerSharedAccount(t *testing.T) {
	route := clawMCPAgentMessageRoute("u1", "Codex")
	if route.NodeID != "mcp:u1" || route.VirtualTargetID != "mcp:u1" || route.MachineID != "mcp" || route.Agent != "Codex" {
		t.Fatalf("virtual source route = %+v", route)
	}
	if route.TransportTargetID != "u1" || route.OwnerUserID != "u1" || !route.UnifiedAccount {
		t.Fatalf("transport route = %+v, want caller shared account u1", route)
	}
}

func TestClawMCPSanitizeSenderName(t *testing.T) {
	cases := map[string]string{
		"":                  "mcp",
		"  \n\t ":           "mcp",
		"Claude\nCode":      "Claude Code",
		"  cursor   agent ": "cursor agent",
	}
	for in, want := range cases {
		if got := clawMCPSanitizeSenderName(in); got != want {
			t.Fatalf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("虾", clawMCPAgentSenderNameMax+10)
	if got := clawMCPSanitizeSenderName(long); len([]rune(got)) != clawMCPAgentSenderNameMax {
		t.Fatalf("long sender name runes = %d, want %d", len([]rune(got)), clawMCPAgentSenderNameMax)
	}
}

func TestClawMCPArgSecondsDefaultsAndClamps(t *testing.T) {
	if got := clawMCPArgSeconds(map[string]any{}, "waitSeconds", 20, 0, 55); got != 20 {
		t.Fatalf("default = %d, want 20", got)
	}
	if got := clawMCPArgSeconds(map[string]any{"waitSeconds": float64(999)}, "waitSeconds", 20, 0, 55); got != 55 {
		t.Fatalf("clamped max = %d, want 55", got)
	}
	if got := clawMCPArgSeconds(map[string]any{"waitSeconds": float64(0)}, "waitSeconds", 20, 0, 55); got != 0 {
		t.Fatalf("explicit zero = %d, want 0", got)
	}
}

func TestClawMCPPollAgentMessage(t *testing.T) {
	ctx := context.Background()
	pending := rongcloud.AgentMessageRecord{RequestID: "r1", Status: rongcloud.AgentMessageStatusPending}
	completed := rongcloud.AgentMessageRecord{RequestID: "r1", Status: rongcloud.AgentMessageStatusCompleted, Reply: "ok"}

	// Immediate mode does not loop.
	if got := clawMCPPollAgentMessage(ctx, func(string) (rongcloud.AgentMessageRecord, bool) {
		return pending, true
	}, "r1", 0); got.Status != rongcloud.AgentMessageStatusPending {
		t.Fatalf("zero wait status = %q", got.Status)
	}

	// Transitions from pending to completed within the wait budget.
	calls := 0
	got := clawMCPPollAgentMessage(ctx, func(string) (rongcloud.AgentMessageRecord, bool) {
		calls++
		if calls >= 3 {
			return completed, true
		}
		return pending, true
	}, "r1", time.Second)
	if got.Status != rongcloud.AgentMessageStatusCompleted || got.Reply != "ok" {
		t.Fatalf("completed poll = %#v", got)
	}

	// Missing record returns a shell carrying the request id.
	if got := clawMCPPollAgentMessage(ctx, func(string) (rongcloud.AgentMessageRecord, bool) {
		return rongcloud.AgentMessageRecord{}, false
	}, "r2", time.Second); got.RequestID != "r2" || got.Status != "" {
		t.Fatalf("missing poll = %#v", got)
	}
}

func TestClawMCPAgentMessageView(t *testing.T) {
	pending := clawMCPAgentMessageView(rongcloud.AgentMessageRecord{
		RequestID: "r1", Status: rongcloud.AgentMessageStatusPending, ReplySessionID: "conv_1",
	})
	if pending["conversationId"] != "conv_1" || pending["nextStep"] == nil {
		t.Fatalf("pending view = %#v", pending)
	}
	completed := clawMCPAgentMessageView(rongcloud.AgentMessageRecord{
		RequestID: "r1", Status: rongcloud.AgentMessageStatusCompleted, Reply: "你好", ReplySessionID: "conv_1",
	})
	if completed["reply"] != "你好" || completed["nextStep"] != nil {
		t.Fatalf("completed view = %#v", completed)
	}
}
