package rongcloud

// 2026-12-03「群成员都算授权」回归。
//
// 线上现象（QA-1202-07 复盘项目，group 871269）：群主把 codex/opencode/dsh
// 三个 agent 拉进群，三台节点 claimed_by=群主、allow_group=false（迁移 607 的
// 默认值，后绑定节点没被 backfill）。群主自己说话有响应（命中主人豁免），
// 后进群的真人成员说话却一个都不响应 —— 服务端权限闸门把 agent 全滤掉，
// 返回 409，web 端只 console.warn，用户看到的就是「agent 不识别」。
//
// 修复口径：普通群聊里，发言人是群成员即构成授权（群主拉人进群 = 认可群内
// 成员可唤起它）。豁免只在普通群聊派发链路（group_relay.go）启用，聊天室/
// 讨论组与原有 allows 语义、既有红线测试一行不动。

import (
	"reflect"
	"testing"
)

func TestGroupMemberAuthority_AllowsWithGroupMember(t *testing.T) {
	// 三台被主人关掉群聊开关的 agent（allow_group=false），认领者各不相同。
	perms := agentPermissionSet{
		"agent_a":    {claimed: true, claimedBy: "owner_a", allowGroup: false},
		"agent_b":    {claimed: true, claimedBy: "owner_b", allowGroup: false},
		"agent_c":    {claimed: true, claimedBy: "owner_c", allowGroup: false},
		"agent_open": {claimed: false}, // 未认领：任何情况都放行
	}

	cases := []struct {
		name               string
		actor              string
		actorIsGroupMember bool
		want               []string
	}{
		{
			name:               "群成员发言：关掉开关的 agent 也放行",
			actor:              "member_x", // 不是任何 agent 的主人
			actorIsGroupMember: true,
			want:               []string{"agent_a", "agent_b", "agent_c", "agent_open"},
		},
		{
			name:               "非群成员发言：仍严格按开关，全被拦",
			actor:              "member_x",
			actorIsGroupMember: false,
			want:               []string{"agent_open"},
		},
		{
			name:               "拿不到发起人且非群成员：fail-closed",
			actor:              "",
			actorIsGroupMember: false,
			want:               []string{"agent_open"},
		},
	}

	members := []relayMember{
		{rcID: "agent_a"}, {rcID: "agent_b"}, {rcID: "agent_c"}, {rcID: "agent_open"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kept := filterMembersByPermissionWithGroupMember(members, perms, sceneGroup, tc.actor, tc.actorIsGroupMember)
			got := make([]string, 0, len(kept))
			for _, m := range kept {
				got = append(got, m.rcID)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("kept = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGroupMemberAuthority_ScopesOnlyToGroup(t *testing.T) {
	// 群成员豁免不得泄漏到聊天室/讨论组 —— 那两个场景没有可靠的「发言人是成员」
	// 信号，必须维持原判定。即便调用方误传 true，也只在 sceneGroup 生效。
	perms := agentPermissionSet{
		"agent_off": {claimed: true, claimedBy: "owner_z", allowGroup: false, allowChatroom: false, allowDiscussion: false},
	}
	if perms.allowsWithGroupMember("agent_off", sceneChatroom, "member_x", true) {
		t.Fatal("聊天室场景不该被群成员豁免放行")
	}
	if perms.allowsWithGroupMember("agent_off", sceneDiscussion, "member_x", true) {
		t.Fatal("讨论组场景不该被群成员豁免放行")
	}
	if !perms.allowsWithGroupMember("agent_off", sceneGroup, "member_x", true) {
		t.Fatal("群聊场景群成员应当放行")
	}
}

func TestGroupMemberAuthority_UnknownNodeStillFailClosed(t *testing.T) {
	// 查不到权限行的节点，即便发言人是群成员也不放行（fail-closed 底线不变）。
	perms := agentPermissionSet{}
	if perms.allowsWithGroupMember("unknown_agent", sceneGroup, "member_x", true) {
		t.Fatal("查不到权限行的节点不该被群成员豁免放行")
	}
}

func TestGroupMemberAuthority_ResolveDispatchFullAndTargeted(t *testing.T) {
	// 定向（@ 某成员）与全员两条路径都要带豁免信号，不能只在全员基线生效。
	perms := agentPermissionSet{
		"agent_a": {claimed: true, claimedBy: "owner_a", allowGroup: false},
		"agent_b": {claimed: true, claimedBy: "owner_b", allowGroup: false},
	}
	members := []relayMember{
		{rcID: "agent_a"}, {rcID: "agent_b"},
	}

	// 无定向 → 全员（两台都放行）
	full, fallback, targeted := resolveRelayDispatchWithGroupMember(
		members, nil, false, "下一步该做什么呢？", perms, sceneGroup, "member_x", true,
	)
	if fallback || targeted {
		t.Fatalf("无定向时 fallback=%v targeted=%v，都应为 false", fallback, targeted)
	}
	if len(full) != 2 {
		t.Fatalf("全员路径 kept = %d, want 2", len(full))
	}

	// 定向 @agent_b → 只派 b，且 b 同样享受群成员豁免
	only, fallback, targeted := resolveRelayDispatchWithGroupMember(
		members, []string{"agent_b"}, false, "@B 你说", perms, sceneGroup, "member_x", true,
	)
	if fallback || !targeted {
		t.Fatalf("定向路径 fallback=%v targeted=%v，want false/true", fallback, targeted)
	}
	if len(only) != 1 || only[0].rcID != "agent_b" {
		t.Fatalf("定向路径 kept = %+v, want [agent_b]", only)
	}
}
