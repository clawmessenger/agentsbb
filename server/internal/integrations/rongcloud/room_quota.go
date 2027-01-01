package rongcloud

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/multica-ai/multica/server/internal/quota"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func discussionActionRequiresUsableRoom(action string) bool {
	switch action {
	case "start", "continue", "interject", "retry", "restartRoundtable",
		"submitSetupTopic", "requestRoleRecommend", "confirmRoundtableSetup",
		"resumeSetup", "touchSetup":
		return true
	default:
		return false
	}
}

// quotaBlockedForDiscussionCommand 检查已有讨论组是否仍处于套餐超额状态。
// 只拦会导致讨论继续推进/发言的动作；cancel/finish/stop/getActive 仍可用，
// 让用户能收尾或查看历史，也避免把待清理的组锁死。
func (rt *discussionRuntime) quotaBlockedForDiscussionCommand(ctx context.Context, cmd CommandContent) *quota.Error {
	if rt == nil || rt.quota == nil {
		return nil
	}
	chatroomID := paramTrim(cmd, "chatroom_id", "chatroomId")
	if chatroomID == "" {
		if discussionID := paramTrim(cmd, "discussion_id", "discussionId"); discussionID != "" && rt.repo != nil {
			if d, err := rt.repo.Get(ctx, discussionID); err == nil {
				chatroomID = d.ChatroomID
			}
		}
	}
	if chatroomID == "" || rt.queries == nil {
		return nil
	}
	room, err := rt.queries.GetRongCloudChatroomViewByRongCloudID(ctx, chatroomID)
	if err != nil || !room.OwnerRcUserID.Valid {
		return nil
	}
	owner := strings.TrimSpace(room.OwnerRcUserID.String)
	if owner == "" {
		return nil
	}
	return rt.quota.CheckRoomAccess(ctx, owner, quota.KindDiscussion, chatroomID)
}

// quotaCheckRoundtableMembers 是圆桌普通角色数的配额校验（主持人另计）。
func (h *systemHandler) quotaCheckRoundtableMembers(ctx context.Context, userID string, count int) *quota.Error {
	if h == nil || h.discussionRuntime == nil || h.discussionRuntime.quota == nil {
		return nil
	}
	return h.discussionRuntime.quota.CheckRoundtableMembers(ctx, userID, count)
}

// quotaCheckRoleEnable 在启用某个 AI 角色前算出「启用后」的普通角色数，
// 避免把已有超限讨论组通过改备注/保存模型继续扩容。
func (h *systemHandler) quotaCheckRoleEnable(ctx context.Context, userID string, room db.GetActiveRongCloudChatroomViewByRongCloudIDRow, node db.RongcloudNode) *quota.Error {
	if h == nil || h.discussionRuntime == nil || h.discussionRuntime.quota == nil {
		return nil
	}
	rows, err := h.queries.ListRongCloudChatroomMembersWithNode(ctx, room.ID)
	if err != nil {
		return nil
	}
	count := 0
	for _, m := range rows {
		if m.MemberType != "ai" || !m.Enabled || !m.NodeRcUserID.Valid || m.NodeRcUserID.String == "" {
			continue
		}
		if room.HostNodeID.Valid && m.NodeID.Valid && room.HostNodeID.Bytes == m.NodeID.Bytes {
			continue
		}
		if node.ID.Valid && m.NodeID.Valid && node.ID.Bytes == m.NodeID.Bytes {
			continue
		}
		count++
	}
	count++ // 当前角色将被启用
	return h.discussionRuntime.quota.CheckRoundtableMembers(ctx, userID, count)
}

// removeMemberFromRoleSnapshot 从角色板（role_snapshot）里删掉被移出的成员。
// 删除后不重排 speakingOrder：下一次轮边界 syncDiscussionRoles 会按成员表
// 重新压实；当前只需保证引擎不再把它当活跃角色即可。
func removeMemberFromRoleSnapshot(raw []byte, memberID string) ([]byte, bool) {
	if len(raw) == 0 || memberID == "" {
		return nil, false
	}
	var snapshot map[string]map[string]interface{}
	if json.Unmarshal(raw, &snapshot) != nil {
		return nil, false
	}
	if _, ok := snapshot[memberID]; !ok {
		return nil, false
	}
	delete(snapshot, memberID)
	next, err := json.Marshal(snapshot)
	if err != nil {
		return nil, false
	}
	return next, true
}

// syncDiscussionRoleRemoval 把成员移除立刻同步进活跃讨论的角色板，
// 避免降级用户移除超额角色后，讨论仍按旧快照把该角色算进去。
func (h *systemHandler) syncDiscussionRoleRemoval(ctx context.Context, chatroomRCID, memberID string) {
	if h == nil || h.discussionRuntime == nil || h.discussionRuntime.repo == nil || chatroomRCID == "" || memberID == "" {
		return
	}
	record, err := h.discussionRuntime.repo.GetActiveByChatroom(ctx, chatroomRCID)
	if err != nil {
		return
	}
	next, ok := removeMemberFromRoleSnapshot(record.RoleSnapshot, memberID)
	if !ok {
		return
	}
	if _, err := h.discussionRuntime.repo.UpdateRoleSnapshot(ctx, record.DiscussionID, next); err != nil {
		h.logger.Warn("chatroom: remove role from discussion snapshot failed",
			"chatroomId", chatroomRCID, "discussionId", record.DiscussionID,
			"memberId", memberID, "error", err)
	}
}
