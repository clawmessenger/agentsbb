package rongcloud

import (
	"context"
	"strings"
)

// 聊天室里真人发的普通文本消息自动落成 v3 插话（用户「讨论中插话 agent 读不到」的服务端兜底）。
//
// 背景：前端的发言有两条路径。
//   1. 插话模式（activeDiscussion 已加载、状态在受理窗口）→ sendSystemRequest('discussion',
//      'interject')，落 user_interjection 事件，下一位发言的 agent 能读到；
//   2. 普通融云群消息 → 服务端 normalizeInbound 给群消息置 AddressedToBot=false，
//      既不会触发 agent，也不落插话 —— 消息对用户可见，对 agent 完全不存在。
//
// 讨论活跃期一旦前端状态滞后（未拉到最新讨论详情 / IM 事件没及时投影），
// 输入框退化成「发送」，用户以为自己插了话，实际走的是路径 2，agent 读不到，
// 且没有任何报错。线上 2026-12-04「讨论赚钱」那次就是这么丢的。
//
// 兜底策略：webhook 收到聊天室真人文本消息时，查该聊天室是否有活跃的 v3 讨论，
// 有就复用同一套 interactiveInterject 落一条 user_interjection 事件。关键是幂等键
// 用**融云 msgUID** —— 前端 acceptsInterjectionAppend 那条支路提交的插话也用
// sent.messageUId 作 messageUid，两者幂等键相同（interactive-opinion:<msgUID>），
// 天然去重：无论前端走哪条路，同一条聊天消息只会落成一条插话。
//
// 只处理真人成员/房主发的、非命令的纯文本；节点账号发言、系统账号、斜杠命令、
// 非活跃讨论一律跳过。全程异步 + 独立超时，不阻塞融云 webhook 的 ACK。

// chatroomInterjectHook 是 webhook 与讨论引擎之间的窄接口。由 registration 在
// discussionRuntime 装配完成后注入；nil 表示未装配（融云未配置 / 无讨论仓库）。
type chatroomInterjectHook func(ctx context.Context, chatroomID, actorRCID, messageUID, content string)

// chatroomInterjectEligible 是纯函数：判断一条聊天室文本消息是否值得尝试兜底插话。
// 抽出来是为了表驱动单测能覆盖所有「不该进」的输入，不必搭真实 runtime。
func chatroomInterjectEligible(chatroomID, actorRCID, messageUID, content string) (string, string, string, string, bool) {
	content = strings.TrimSpace(content)
	// 命令、空文本不进讨论上下文（与前端 handleSend 的 startsWith('/') 排除对齐）
	if content == "" || strings.HasPrefix(content, "/") {
		return "", "", "", "", false
	}
	chatroomID = strings.TrimSpace(chatroomID)
	actorRCID = strings.TrimSpace(actorRCID)
	messageUID = strings.TrimSpace(messageUID)
	if chatroomID == "" || actorRCID == "" || messageUID == "" {
		return "", "", "", "", false
	}
	return chatroomID, actorRCID, messageUID, content, true
}

// newChatroomInterjectHook 用讨论运行时构造兜底 hook。
func newChatroomInterjectHook(rt *discussionRuntime) chatroomInterjectHook {
	return func(ctx context.Context, chatroomID, actorRCID, messageUID, content string) {
		if rt == nil || !rt.interactiveReady() {
			return
		}
		chatroomID, actorRCID, messageUID, content, ok := chatroomInterjectEligible(chatroomID, actorRCID, messageUID, content)
		if !ok {
			return
		}

		cmd := CommandContent{Params: map[string]interface{}{"chatroom_id": chatroomID}}
		d, ok := rt.activeInteractiveDiscussion(ctx, cmd)
		if !ok || !IsLiveDiscussionStatus(d.Status) {
			return
		}
		ownerRCID, roomID, err := rt.roomOwner(ctx, d.ChatroomID)
		if err != nil {
			return
		}
		// 只有房主或启用的人类成员可以插话，与 C 端 command 路径的闸门完全一致。
		if !canControl(d, ownerRCID, actorRCID) && !rt.isHumanMember(ctx, roomID, actorRCID) {
			return
		}

		interjectCmd := CommandContent{Params: map[string]interface{}{
			"content":    content,
			"messageUid": messageUID,
		}}
		result := rt.interactiveInterject(ctx, interjectCmd, d, roomID, ownerRCID, actorRCID)
		if result.code != 200 {
			// 幂等命中（interjection_applied / 已存在同 uid 事件）会返回 200，
			// 这里只记非成功的码，避免刷屏。
			rt.logger.Debug("chatroom interject skipped",
				"chatroomId", chatroomID, "discussionId", d.DiscussionID,
				"actor", actorRCID, "code", result.code, "message", result.message)
		}
	}
}
