package handler

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// TestClawAdminBoundAgentCountsExcludesHiddenNodes 锁住「绑定智能体数量」口径：
// 只统计 claimed_by_user_id 指向该用户的可见 agent 节点，机器主节点与 ops
// 运维节点即使也带认领投影也不能算进去。
func TestClawAdminBoundAgentCountsExcludesHiddenNodes(t *testing.T) {
	created := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	rec := func(nodeID, rcID, aiType, machineID, claimedBy string) clawAdminNodeRecord {
		return clawAdminNodeRecord{
			ID: pgtype.UUID{}, NodeID: nodeID, RongcloudUserID: rcID,
			AIType: aiType, MachineID: machineID, ClaimedByUserID: claimedBy,
			CreatedAt: created, UpdatedAt: created,
		}
	}
	records := []clawAdminNodeRecord{
		rec("node_codex", "codex_3300776275", "codex", "3300776275", "user-a"),
		rec("node_qwen", "qwen_3300776275", "qwen", "3300776275", "user-a"),
		rec("node_machine", "rc_node_3300776275", "opencode", "3300776275", "user-a"),
		rec("node_ops", "ops_3300776275", "ops", "3300776275", "user-a"),
		rec("node_other", "codex_9999999999", "codex", "9999999999", "user-b"),
	}
	counts := clawAdminBoundAgentCounts(records)
	if counts["user-a"] != 2 {
		t.Fatalf("user-a bound count = %d, want 2 (hidden machine+ops excluded)", counts["user-a"])
	}
	if counts["user-b"] != 1 {
		t.Fatalf("user-b bound count = %d, want 1", counts["user-b"])
	}
}

// TestClawAdminUserBoundAgentRCIDsMergesProjectionAndFriendClaims：
// 单账号绑定只写 claimed_by_user_id，旧数据仍可能只有好友边；
// 两侧并集都要能展示，且不能混入别人的节点。
func TestClawAdminUserBoundAgentRCIDsMergesProjectionAndFriendClaims(t *testing.T) {
	records := []clawAdminNodeRecord{
		{NodeID: "node_a", RongcloudUserID: "codex_1", ClaimedByUserID: "user-a"},
		{NodeID: "node_b", RongcloudUserID: "qwen_1", ClaimedByUserID: "user-b"},
	}
	claims := map[string]string{
		"codex_1":  "user-a",
		"legacy_1": "user-a",
		"qwen_1":   "user-b",
		"other_1":  "user-c",
	}
	owned := clawAdminUserBoundAgentRCIDs(records, claims, "user-a")
	for _, rcID := range []string{"codex_1", "legacy_1"} {
		if !owned[rcID] {
			t.Errorf("owned[%q] = false, want true", rcID)
		}
	}
	for _, rcID := range []string{"qwen_1", "other_1"} {
		if owned[rcID] {
			t.Errorf("owned[%q] = true, want false", rcID)
		}
	}
}
