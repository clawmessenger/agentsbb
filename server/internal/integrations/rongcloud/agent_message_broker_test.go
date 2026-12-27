package rongcloud

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func testAgentRoute(nodeID, machineID, agent, virtual, transport, owner string) AgentMessageRoute {
	return AgentMessageRoute{
		NodeID: nodeID, MachineID: machineID, Agent: agent,
		VirtualTargetID: virtual, TransportTargetID: transport,
		OwnerUserID: owner, UnifiedAccount: true,
	}
}

func signedReplyEnvelope(t *testing.T, requestID, content, errMsg, sessionID, replySessionID, secret string) string {
	t.Helper()
	env := AgentMessageEnvelope{
		Kind: AgentMessageKindReply, RequestID: requestID,
		MachineID: "machine-2", Agent: "codex", SessionID: sessionID,
		ReplySessionID: replySessionID, TargetID: "shared-user", AgentTargetID: "codex_3300776275",
		FromMachineID: "machine-2", FromAgent: "codex", FromTargetID: "codex_3300776275",
		Content: content, Error: errMsg,
	}
	env.Auth = SignAgentMessageEnvelope(env, secret)
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestBuildAgentMessageRequestEnvelopeSignsAndRoutes(t *testing.T) {
	source := testAgentRoute("node-src", "machine-1", "opencode", "opencode_3300776275", "user-cui", "user-cui")
	target := testAgentRoute("node-dst", "machine-2", "codex", "codex_3300776275", "user-xiao", "user-xiao")
	raw, err := BuildAgentMessageRequestEnvelope(AgentMessageRequestEnvelopeParams{
		RequestID: "amt_1", Source: source, Target: target,
		SessionID: "codex-sess", ReplySessionID: "opencode-sess",
		Content: "hello codex", SignSecret: "secret-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	env, err := DecodeAgentMessageEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	if env.Kind != AgentMessageKindRequest || env.RequestID != "amt_1" {
		t.Fatalf("envelope = %+v", env)
	}
	if env.MachineID != "machine-2" || env.Agent != "codex" {
		t.Fatalf("recipient routing = %s/%s, want machine-2/codex", env.MachineID, env.Agent)
	}
	if env.FromMachineID != "machine-1" || env.FromAgent != "opencode" || env.FromTargetID != "opencode_3300776275" {
		t.Fatalf("sender routing = %+v", env)
	}
	if env.SessionID != "codex-sess" || env.ReplySessionID != "opencode-sess" {
		t.Fatalf("session routing = %q/%q", env.SessionID, env.ReplySessionID)
	}
	if env.TargetID != "user-xiao" || env.AgentTargetID != "codex_3300776275" {
		t.Fatalf("target tags = %q/%q", env.TargetID, env.AgentTargetID)
	}
	if !VerifyAgentMessageSignature(env, "secret-1") {
		t.Fatal("request envelope signature did not verify")
	}
	if VerifyAgentMessageSignature(env, "other-secret") {
		t.Fatal("request envelope verified under the wrong secret")
	}
	if got, want := env.Auth, "a744dae6fddf54bfac71093ebbaae0ddf8acdbea315a7a190fa522a41a8e23fa"; got != want {
		t.Fatalf("signature = %s, want %s (must match CLI envelope.Sign)", got, want)
	}
	// Signing string compatibility vector shared with the CLI package.
	if got, want := AgentMessageSigningString(*env), strings.Join([]string{
		"agent_request", "amt_1", "machine-2", "codex", "codex-sess", "opencode-sess",
		"machine-1", "opencode", "opencode_3300776275", "user-xiao", "codex_3300776275",
		"hello codex", "",
	}, "\n"); got != want {
		t.Fatalf("signing string mismatch:\n got=%q\nwant=%q", got, want)
	}
}

func TestAgentPeerAuthSignatureVectorSharedWithCLI(t *testing.T) {
	const want = "6363569a06bf26989a1b433aa2b90d19df9763f8edd1f6c1e6804921fcfc5860"
	if got := SignAgentPeerAuth("secret-1", "node-src", "node-dst", "owner-cui", 1893456000); got != want {
		t.Fatalf("peer auth signature = %s, want %s", got, want)
	}
}

func TestAgentMessageBrokerStartAndAcceptReply(t *testing.T) {
	b := NewAgentMessageBroker(nil)
	now := time.Unix(1700000000, 0)
	b.now = func() time.Time { return now }
	var sentFrom, sentTo, sentContent string
	b.BindSender(func(_ context.Context, fromUserID, toUserID, content string) (string, error) {
		sentFrom, sentTo, sentContent = fromUserID, toUserID, content
		return "msg-uid-1", nil
	})
	mirrorCalled := false
	b.BindMirror(func(context.Context, string, string, string) (string, error) {
		mirrorCalled = true
		return "mirror-uid", nil
	})
	source := testAgentRoute("node-src", "machine-1", "opencode", "opencode_3300776275", "user-cui", "user-cui")
	target := testAgentRoute("node-dst", "machine-2", "codex", "codex_3300776275", "user-xiao", "user-xiao")
	envelope, err := BuildAgentMessageRequestEnvelope(AgentMessageRequestEnvelopeParams{
		RequestID: "amt_1", Source: source, Target: target, SessionID: "codex-sess",
		ReplySessionID: "opencode-sess", Content: "hello", SignSecret: "secret-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := b.Start(context.Background(), AgentMessageStartParams{
		RequestID: "amt_1", SourceNodeID: "node-src", SourceRole: source, Target: target,
		SessionID: "codex-sess", ReplySessionID: "opencode-sess", Content: "hello",
		Envelope: envelope, SignKey: "secret-1", Timeout: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != AgentMessageStatusPending || sentFrom != "user-cui" || sentTo != "user-xiao" || sentContent != envelope {
		t.Fatalf("start rec=%+v sentFrom=%q sentTo=%q", rec, sentFrom, sentTo)
	}
	if mirrorCalled {
		t.Fatal("cross-owner request must not duplicate into a web mirror")
	}
	// The RongCloud webhook echoes the published agent_request back to us; it
	// must be swallowed before the generic inbound pipeline so it is not treated
	// as a human prompt. The original P2P message remains in RongCloud history
	// for the web client.
	if !b.Accept(context.Background(), NormalizedMessage{ObjectName: objectNameText, FromUserID: "user-cui", Content: envelope}) {
		t.Fatal("outbound agent_request echo was not swallowed")
	}
	if got, _ := b.Get("amt_1"); got.Status != AgentMessageStatusPending {
		t.Fatalf("request echo settled the request: %+v", got)
	}

	// Wrong sender or bad signature must not settle the request.
	if !b.Accept(context.Background(), NormalizedMessage{ObjectName: objectNameText, FromUserID: "other-user", Content: signedReplyEnvelope(t, "amt_1", "spoof", "", "codex-actual", "opencode-sess", "secret-1")}) {
		t.Fatal("agent_reply envelope should always be claimed (even when rejected)")
	}
	if got, _ := b.Get("amt_1"); got.Status != AgentMessageStatusPending {
		t.Fatalf("spoofed reply settled the request: %+v", got)
	}
	if !b.Accept(context.Background(), NormalizedMessage{ObjectName: objectNameText, FromUserID: "user-xiao", Content: signedReplyEnvelope(t, "amt_1", "spoof", "", "codex-actual", "opencode-sess", "wrong-secret")}) {
		t.Fatal("bad-signature agent_reply should be claimed")
	}
	if got, _ := b.Get("amt_1"); got.Status != AgentMessageStatusPending {
		t.Fatalf("bad-signature reply settled the request: %+v", got)
	}

	// Real reply: verify correlation, content, actual session and reply session.
	if !b.Accept(context.Background(), NormalizedMessage{ObjectName: objectNameText, FromUserID: "user-xiao", Content: signedReplyEnvelope(t, "amt_1", "hello from codex", "", "codex-actual-9", "opencode-sess", "secret-1")}) {
		t.Fatal("valid agent_reply was not claimed")
	}
	got, ok := b.Get("amt_1")
	if !ok || got.Status != AgentMessageStatusCompleted || got.Reply != "hello from codex" {
		t.Fatalf("settled record = %+v, ok=%v", got, ok)
	}
	if got.ResponderSessionID != "codex-actual-9" || got.ReplySessionID != "opencode-sess" || got.SessionID != "codex-sess" {
		t.Fatalf("session fields = %+v", got)
	}
	// Duplicate delivery is swallowed and leaves the settled record untouched.
	if !b.Accept(context.Background(), NormalizedMessage{ObjectName: objectNameText, FromUserID: "user-xiao", Content: signedReplyEnvelope(t, "amt_1", "duplicate", "", "codex-actual-9", "opencode-sess", "secret-1")}) {
		t.Fatal("duplicate agent_reply should be claimed")
	}
	if again, _ := b.Get("amt_1"); again.Reply != "hello from codex" {
		t.Fatalf("duplicate overwrote settled reply: %+v", again)
	}
	// Retention expires old settled rows.
	now = now.Add(agentMessageRetention + time.Second)
	b.Get("amt_1")
	if _, ok := b.Get("amt_1"); ok {
		t.Fatal("settled record should expire after retention")
	}
}

func TestAgentMessageBrokerFailureReplyAndTimeout(t *testing.T) {
	b := NewAgentMessageBroker(nil)
	now := time.Unix(1700000000, 0)
	b.now = func() time.Time { return now }
	b.BindSender(func(context.Context, string, string, string) (string, error) { return "uid", nil })
	target := testAgentRoute("node-dst", "machine-2", "codex", "codex_3300776275", "user-xiao", "user-xiao")
	for _, id := range []string{"amt_fail", "amt_timeout"} {
		if _, err := b.Start(context.Background(), AgentMessageStartParams{
			RequestID: id, SourceNodeID: "node-src", Target: target, Envelope: "{}", SignKey: "secret-1", Timeout: time.Minute,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !b.Accept(context.Background(), NormalizedMessage{ObjectName: objectNameText, FromUserID: "user-xiao", Content: signedReplyEnvelope(t, "amt_fail", "", "指定的会话 missing 无法续接", "", "", "secret-1")}) {
		t.Fatal("failure agent_reply was not claimed")
	}
	failed, _ := b.Get("amt_fail")
	if failed.Status != AgentMessageStatusFailed || !strings.Contains(failed.Error, "missing") {
		t.Fatalf("failed record = %+v", failed)
	}
	now = now.Add(2 * time.Minute)
	timedOut, _ := b.Get("amt_timeout")
	if timedOut.Status != AgentMessageStatusTimeout {
		t.Fatalf("timed out record = %+v", timedOut)
	}
}

func TestAgentMessageBrokerSameOwnerDeliversViaSystemAndMirrorsWebHistory(t *testing.T) {
	b := NewAgentMessageBroker(nil)
	now := time.Unix(1700000000, 0)
	b.now = func() time.Time { return now }
	ownerID := "app_unihub_owner"
	var sentFrom, sentTo, mirroredFrom, mirroredTo, mirroredContent string
	b.BindSender(func(_ context.Context, fromUserID, toUserID, _ string) (string, error) {
		sentFrom, sentTo = fromUserID, toUserID
		return "uid-self", nil
	})
	b.BindMirror(func(_ context.Context, fromUserID, toUserID, content string) (string, error) {
		mirroredFrom, mirroredTo, mirroredContent = fromUserID, toUserID, content
		return "mirror-self", nil
	})
	source := testAgentRoute("mcp:"+ownerID, "mcp", "Codex", "mcp:"+ownerID, ownerID, ownerID)
	target := testAgentRoute("node-opencode", "2703355371", "opencode", "opencode_2703355371", ownerID, ownerID)
	envelope, err := BuildAgentMessageRequestEnvelope(AgentMessageRequestEnvelopeParams{
		RequestID: "amt_self", Source: source, Target: target, ReplySessionID: "conv-1",
		Content: "hello", SignSecret: "secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Start(context.Background(), AgentMessageStartParams{
		RequestID: "amt_self", SourceNodeID: source.NodeID, SourceRole: source, Target: target,
		ReplySessionID: "conv-1", Envelope: envelope, SignKey: "secret", Timeout: time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	if sentFrom != "" || sentTo != ownerID {
		t.Fatalf("same-owner delivery = %q -> %q, want system fallback -> %q", sentFrom, sentTo, ownerID)
	}
	if mirroredFrom != ownerID || mirroredTo != ownerID || mirroredContent != envelope {
		t.Fatalf("request web mirror = %q -> %q, want shared self conversation %q", mirroredFrom, mirroredTo, ownerID)
	}
	mirroredContent = ""
	reply := signedReplyEnvelope(t, "amt_self", "web visible reply", "", "opencode-session", "conv-1", "secret")
	if !b.Accept(context.Background(), NormalizedMessage{ObjectName: objectNameText, FromUserID: ownerID, Content: reply}) {
		t.Fatal("same-owner reply was not claimed")
	}
	got, _ := b.Get("amt_self")
	if got.Status != AgentMessageStatusCompleted || got.Reply != "web visible reply" {
		t.Fatalf("settled = %+v", got)
	}
	if mirroredFrom != ownerID || mirroredTo != ownerID || mirroredContent == "" {
		t.Fatalf("reply web mirror = %q -> %q content=%q", mirroredFrom, mirroredTo, mirroredContent)
	}
	env, err := DecodeAgentMessageEnvelope(mirroredContent)
	if err != nil {
		t.Fatal(err)
	}
	if env.Kind != AgentMessageKindAgent || env.MachineID != target.MachineID || env.Agent != target.Agent ||
		env.AgentTargetID != target.VirtualTargetID || env.Content != "web visible reply" ||
		!strings.HasPrefix(env.RequestID, AgentMessageWebMirrorPrefix) {
		t.Fatalf("web reply envelope = %+v", env)
	}
	if !b.Accept(context.Background(), NormalizedMessage{ObjectName: objectNameText, FromUserID: ownerID, Content: mirroredContent}) {
		t.Fatal("web reply mirror echo was not swallowed")
	}
}

func TestAgentMessageBrokerSendFailureSettlesFailed(t *testing.T) {
	b := NewAgentMessageBroker(nil)
	b.BindSender(func(context.Context, string, string, string) (string, error) { return "", errors.New("rongcloud down") })
	target := testAgentRoute("node-dst", "machine-2", "codex", "codex_3300776275", "user-xiao", "user-xiao")
	if _, err := b.Start(context.Background(), AgentMessageStartParams{
		RequestID: "amt_send_fail", SourceNodeID: "node-src", Target: target, Envelope: "{}", SignKey: "s", Timeout: time.Minute,
	}); err == nil {
		t.Fatal("expected send error")
	}
	got, ok := b.Get("amt_send_fail")
	if !ok || got.Status != AgentMessageStatusFailed {
		t.Fatalf("record after send failure = %+v, ok=%v", got, ok)
	}
}

type routeFakeRow struct{ token string }

func (r routeFakeRow) Scan(dest ...any) error {
	if len(dest) == 1 && r.token != "" {
		if p, ok := dest[0].(*string); ok {
			*p = r.token
		}
	}
	return nil
}

type routeFakeDB struct{ token string }

func (f routeFakeDB) Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (f routeFakeDB) Query(context.Context, string, ...interface{}) (pgx.Rows, error) {
	return nil, nil
}
func (f routeFakeDB) QueryRow(context.Context, string, ...interface{}) pgx.Row {
	return routeFakeRow{token: f.token}
}

func TestAgentMessageRouteForNodeUsesSharedAccountWhenUnified(t *testing.T) {
	svc := &NodeService{claimDB: routeFakeDB{token: "shared-token"}}
	svc.unifiedAccount.Store(true)
	node := db.RongcloudNode{
		NodeID: "node-codex", RongcloudUserID: "codex_3300776275",
		AiType: pgtype.Text{String: "codex", Valid: true}, MachineID: "machine-2",
		ClaimedByUserID: pgtype.Text{String: "owner-xiao", Valid: true}, AllowPrivate: true,
	}
	route, err := svc.agentMessageRouteForNode(context.Background(), node)
	if err != nil {
		t.Fatal(err)
	}
	if !route.UnifiedAccount || route.TransportTargetID != "owner-xiao" {
		t.Fatalf("unified route = %+v", route)
	}
	if route.VirtualTargetID != "codex_3300776275" || route.OwnerUserID != "owner-xiao" || route.Agent != "codex" || route.MachineID != "machine-2" || !route.AllowPrivate {
		t.Fatalf("route metadata = %+v", route)
	}

	legacy := &NodeService{claimDB: routeFakeDB{token: "shared-token"}}
	legacyRoute, err := legacy.agentMessageRouteForNode(context.Background(), node)
	if err != nil {
		t.Fatal(err)
	}
	if legacyRoute.UnifiedAccount || legacyRoute.TransportTargetID != "codex_3300776275" {
		t.Fatalf("legacy route = %+v", legacyRoute)
	}

	machine := db.RongcloudNode{NodeID: "node-machine", RongcloudUserID: "rc_node_3300776275"}
	if _, err := svc.agentMessageRouteForNode(context.Background(), machine); err == nil {
		t.Fatal("machine node without ai_type must not be an agent message target")
	}
}
