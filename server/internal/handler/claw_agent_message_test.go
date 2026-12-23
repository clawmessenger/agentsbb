package handler

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/multica-ai/multica/server/internal/integrations/rongcloud"
)

type fakeAgentMsgRow struct{ allowed *bool }

func (r fakeAgentMsgRow) Scan(dest ...any) error {
	if len(dest) == 1 && r.allowed != nil {
		if p, ok := dest[0].(*bool); ok {
			*p = *r.allowed
		}
	}
	return nil
}

type fakeAgentMsgDB struct {
	allowed bool
	calls   int
}

func (f *fakeAgentMsgDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (f *fakeAgentMsgDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, nil
}
func (f *fakeAgentMsgDB) QueryRow(context.Context, string, ...any) pgx.Row {
	f.calls++
	return fakeAgentMsgRow{allowed: &f.allowed}
}

func TestClawAgentMessageAuthorized(t *testing.T) {
	ctx := context.Background()
	source := rongcloud.AgentMessageRoute{NodeID: "node-src", VirtualTargetID: "opencode_330", OwnerUserID: "user-a"}
	target := rongcloud.AgentMessageRoute{NodeID: "node-dst", VirtualTargetID: "codex_330", OwnerUserID: "user-b"}

	// Same owner always allowed, even with no DB.
	h := &Handler{}
	same := source
	if ok, err := h.clawAgentMessageAuthorized(ctx, same, rongcloud.AgentMessageRoute{NodeID: "node-other", OwnerUserID: "user-a"}); err != nil || !ok {
		t.Fatalf("same owner = %v, %v", ok, err)
	}
	// Owner opt-in allow_private permits cross-user messages without a friend row.
	optIn := target
	optIn.AllowPrivate = true
	if ok, err := h.clawAgentMessageAuthorized(ctx, source, optIn); err != nil || !ok {
		t.Fatalf("allow_private target = %v, %v", ok, err)
	}
	// Without DB or opt-in, cross-user is denied closed.
	if ok, err := h.clawAgentMessageAuthorized(ctx, source, target); err != nil || ok {
		t.Fatalf("no DB cross-user = %v, %v", ok, err)
	}
	// Approved im_friend_request row allows it.
	db := &fakeAgentMsgDB{allowed: true}
	h = &Handler{DB: db}
	if ok, err := h.clawAgentMessageAuthorized(ctx, source, target); err != nil || !ok {
		t.Fatalf("approved friend cross-user = %v, %v", ok, err)
	}
	if db.calls != 1 {
		t.Fatalf("authorization queries = %d, want 1", db.calls)
	}
	// Unapproved friend request is denied.
	db2 := &fakeAgentMsgDB{allowed: false}
	h = &Handler{DB: db2}
	if ok, err := h.clawAgentMessageAuthorized(ctx, source, target); err != nil || ok {
		t.Fatalf("unapproved friend cross-user = %v, %v", ok, err)
	}
}
