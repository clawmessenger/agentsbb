package rongcloud

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// 移除成员成功后，必须给被移除者本人发一条私聊系统通知（他被踢后收不到群消息），
// 并给群内其余人发一条群系统通知。两条都带 __group_notice__ 信封。
func TestGroupRemoveMemberPublishesSystemNotices(t *testing.T) {
	rec, srv := newGroupTestServer(t)
	defer srv.Close()
	stub := newGroupMirrorStub()
	stub.owners["100001"] = "user-7"
	stub.member("100001", "user-8", "member")
	handler := newGroupCommandHandler(t, rec, srv, stub.mirror())

	if err := handler.handleCommand(context.Background(),
		groupCommand("removeMember", "user-7", `{"groupId":"100001","userId":"user-8"}`)); err != nil {
		t.Fatalf("handleCommand: %v", err)
	}

	// 私聊里应有 removed_self 通知（另一条是 command_result）。
	privateCalls := rec.calls("/message/private/publish.json")
	var selfNotice map[string]interface{}
	for _, call := range privateCalls {
		env := parseGroupNoticeEnvelope(t, call["content"])
		if env != nil && env["kind"] == "removed_self" {
			selfNotice = env
			if call["toUserId"] != "user-8" {
				t.Errorf("removed_self private notice toUserId = %q, want the removed member", call["toUserId"])
			}
			// 发送者用系统账号：web 会话列表会过滤 system，避免被移除者会话列表
			// 凭空多出一条「和群主的私聊」；通知靠消息里的信封认出并落回群会话。
			if call["fromUserId"] != "system" {
				t.Errorf("removed_self private notice fromUserId = %q, want system", call["fromUserId"])
			}
		}
	}
	if selfNotice == nil {
		t.Fatalf("no removed_self notice in private publishes: %#v", privateCalls)
	}
	if selfNotice["groupId"] != "100001" {
		t.Errorf("removed_self groupId = %v", selfNotice["groupId"])
	}
	// 文案以「你」的视角，老端当作普通文本也能读懂。
	if content := selfNotice["__text__"]; content == nil || !strings.Contains(content.(string), "移出群聊") {
		t.Errorf("removed_self text = %v, want a human-readable removal text", content)
	}

	// 群消息里应有 removed_other 通知。
	groupCalls := rec.calls("/message/group/publish.json")
	if len(groupCalls) != 1 {
		t.Fatalf("group publishes = %d, want 1", len(groupCalls))
	}
	otherEnv := parseGroupNoticeEnvelope(t, groupCalls[0]["content"])
	if otherEnv == nil || otherEnv["kind"] != "removed_other" {
		t.Fatalf("group notice envelope = %#v, want removed_other", otherEnv)
	}
	if otherEnv["groupId"] != "100001" {
		t.Errorf("removed_other groupId = %v", otherEnv["groupId"])
	}
}

// 通知发布失败不能把已经成功的移除变成失败（best-effort）。
func TestGroupRemoveMemberSucceedsWhenNoticeFails(t *testing.T) {
	rec, srv := newGroupTestServer(t)
	defer srv.Close()
	// 只让群通知失败；私聊路径还承载着 command_result，打挂它等于断掉回包。
	rec.failPaths["/message/group/publish.json"] = true
	stub := newGroupMirrorStub()
	stub.owners["100001"] = "user-7"
	stub.member("100001", "user-8", "member")
	handler := newGroupCommandHandler(t, rec, srv, stub.mirror())

	if err := handler.handleCommand(context.Background(),
		groupCommand("removeMember", "user-7", `{"groupId":"100001","userId":"user-8"}`)); err != nil {
		t.Fatalf("handleCommand: %v", err)
	}
	if len(stub.removed) != 1 {
		t.Fatalf("mirror removed = %v, want the member removed despite notice failure", stub.removed)
	}
	if got := rec.callCount("/group/quit.json"); got != 1 {
		t.Errorf("quit calls = %d, want 1", got)
	}
}

// 建群/加人的入群通知改成带信封的 invite（系统通知），老端仍把它当普通文本。
func TestGroupInviteNoticeCarriesSystemEnvelope(t *testing.T) {
	rec, srv := newGroupTestServer(t)
	defer srv.Close()
	stub := newGroupMirrorStub()
	stub.member("100001", "user-7", "member")
	handler := newGroupCommandHandler(t, rec, srv, stub.mirror())

	if err := handler.handleCommand(context.Background(),
		groupCommand("addMember", "user-7", `{"groupId":"100001","userIds":["user-8"]}`)); err != nil {
		t.Fatalf("handleCommand: %v", err)
	}
	publishes := rec.calls("/message/group/publish.json")
	if len(publishes) != 1 {
		t.Fatalf("group publishes = %d, want 1", len(publishes))
	}
	env := parseGroupNoticeEnvelope(t, publishes[0]["content"])
	if env == nil || env["kind"] != "invite" {
		t.Fatalf("invite notice envelope = %#v, want invite", env)
	}
	if env["groupId"] != "100001" {
		t.Errorf("invite groupId = %v", env["groupId"])
	}
}

// parseGroupNoticeEnvelope 从 RC:TxtMsg content 里取出 __group_notice__ 信封，
// 并把 content 文本放在 __text__ 里方便断言。
func parseGroupNoticeEnvelope(t *testing.T, raw string) map[string]interface{} {
	t.Helper()
	var obj map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatalf("unmarshal notice content %q: %v", raw, err)
	}
	env, ok := obj["__group_notice__"].(map[string]interface{})
	if !ok {
		return nil
	}
	if text, ok := obj["content"].(string); ok {
		env["__text__"] = text
	}
	return env
}
