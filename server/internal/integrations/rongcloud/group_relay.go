package rongcloud

import (
	"context"
	"strings"

	"github.com/multica-ai/multica/server/internal/quota"
)

// 普通群组（融云 group，conversationType=3）的「按序发言」中继。
//
// 背景：群里的 AI 节点都是群成员，用户发一条群消息每个节点都会收到。
// 设备端 CLI 旧版对任何 RC:TxtMsg 都直接跑 agent 并私聊回复（不看
// conversationType），于是 N 个节点同时抢答。CLI 修复后群广播只观察不抢答，
// 由 web 在发出群消息后调用 discussion/relayGroupMessage，服务端按群成员
// 的加入顺序依次给每个 AI 节点私发 your_turn，回包以该节点自己的融云账号
// 经 /message/group/publish.json 广播回群（正常群聊气泡），再派下一位。
//
// 与讨论组中继（chatroom_relay.go）共享同一个 chatroomRelayHub 状态机：
// session.isGroup=true 切换广播端点与提示词。群没有角色板，顺序即成员行
// created_at 顺序，AI 身份由 rongcloud_node 表反查（ai_type 非空；机器主
// 节点 ai_type 为空天然排除 —— 见红线 #6）。

// StartGroupRelay 是 web 走 IM 命令（discussion/relayGroupMessage）进来的
// 入口：校验发起者是群成员，取 AI 节点列表，然后按加入顺序依次派发。
// allMembers 用于发起者校验（真人/节点都算群成员）；aiMembers 是经节点表
// ai_type 过滤后的发言列表（机器主节点天然排除，现行 <agent>_ 与旧 rc_node_
// 两代 id 都不受前缀影响 —— 前缀判定在这里不可靠）。
//
// mentions / mentionAll 是可选定向信号（「@ 某人」），语义与聊天室一致：只在
// speakers 里挑子集、保持原顺序、筛空即回退全员。缺省时行为与老版本完全相同。
// StartGroupRelay 是旧签名入口（不带触发消息 id）：老调用方与测试用它，
// 行为与引入「撤回中止接龙」之前完全一致。
func (h *chatroomRelayHub) StartGroupRelay(ctx context.Context, groupID, requesterRCID, text string, allMembers, aiMembers []GroupMember, mentions []string, mentionAll bool) commandResult {
	return h.startGroupRelay(ctx, groupID, requesterRCID, text, allMembers, aiMembers, mentions, mentionAll, "")
}

// StartGroupRelayWithTrigger 供 IM 命令层调用：额外记下触发消息的 messageUId，
// 用户在 web 撤回它时可通过 abortRelayGroupMessage 精确中止（QA5-DEF-06）。
func (h *chatroomRelayHub) StartGroupRelayWithTrigger(ctx context.Context, groupID, requesterRCID, text string, allMembers, aiMembers []GroupMember, mentions []string, mentionAll bool, triggerMessageUID string) commandResult {
	return h.startGroupRelay(ctx, groupID, requesterRCID, text, allMembers, aiMembers, mentions, mentionAll, triggerMessageUID)
}

func (h *chatroomRelayHub) startGroupRelay(ctx context.Context, groupID, requesterRCID, text string, allMembers, aiMembers []GroupMember, mentions []string, mentionAll bool, triggerMessageUID string) commandResult {
	if h.rt == nil || !h.rt.interactiveReady() {
		return errRelayResult(503, "讨论服务尚未初始化")
	}
	if strings.TrimSpace(text) == "" {
		return errRelayResult(400, "消息内容不能为空")
	}
	if len([]rune(text)) > relayMaxTextLength {
		return errRelayResult(400, "消息内容过长")
	}
	if !groupHasMember(allMembers, requesterRCID) {
		return errRelayResult(403, "仅群成员可以发起对话")
	}
	speakers := relayMembersFromGroup(aiMembers)
	// 「新开会话」：同上（聊天室路径），在权限闸门之前拦 —— 重置是「清记忆」，
	// 不是「发言」，没有 allow_group 的成员也该被清（它以后可能被打开）。
	if isNewSessionCommandText(text) {
		return h.resetRoomSessions(ctx, groupID, "group", speakers)
	}
	// 降级后的群聊不可用闸门：群主名下群聊仍超套餐上限时，不再派发 AI。
	if h.rt.quota != nil && h.groupMirror != nil && h.groupMirror.OwnerOf != nil {
		if owner, found, ownerErr := h.groupMirror.OwnerOf(ctx, groupID); ownerErr == nil && found && owner != "" {
			if qErr := h.rt.quota.CheckRoomAccess(ctx, owner, quota.KindGroup, ""); qErr != nil {
				return commandResult{code: 429, message: quota.CodeQuotaExceeded, data: qErr.Data()}
			}
		}
	}
	// 权限闸门（迁移 607）：allow_group=false 的 agent 不参与群聊接力。
	// 一次批量查询就够（按 rc id），不按成员逐个查 —— 群成员数 × 每条消息都查
	// 一次会把「有人说话」变成一串 N+1。
	//
	// 按**全集**查而不是按定向子集查：定向目标被筛空时要回退全员，回退必须
	// 复用同一份权限快照。
	//
	// 全被过滤时走下面现成的 409：群还在、成员也在，只是没人有权限说话。
	//
	// actor = requesterRCID（发这条群消息的人）：群聊闸门同样有主人豁免 —— 主人
	// 在自己发的消息里不该被自己关掉的开关挡住，与设备端私聊的 owner 口径一致。
	perms := h.rt.agentPermissions(ctx, relayMemberIDs(speakers))
	// 定向选择 + 权限过滤 + 回退全员与聊天室共用同一个实现。
	// resolveRelayDispatch 内部同时完成 filterMembersByPermission（hotfix 的
	// sceneGroup 权限闸门 + 主人豁免）与 applyBehaviorPrompts（行为准则注入），
	// 并在定向目标被筛空时回退全员（mentionFallback=true）。
	//
	// 2026-12-03：这里传 actorIsGroupMember=true —— 入口上面的 groupHasMember
	// 已确认 requesterRCID 是群成员。群成员身份本身构成授权（群主拉 agent 进群
	// 即认可群内成员可唤起它），不再被 allow_group=false 的默认闸门挡住。
	speakers, mentionFallback, targeted := resolveRelayDispatchWithGroupMember(
		speakers, mentions, mentionAll, text, perms, sceneGroup, requesterRCID, true,
	)
	if len(speakers) == 0 {
		return errRelayResult(409, "该群没有可发言的 AI 成员")
	}
	bgCtx := context.WithoutCancel(ctx)
	// 群主点了「暂停 OpenClaw」：这条消息不派发。
	//
	// 暂停的语义是**优雅停止**（2026-11-06 拍板）：点击时正在发言的那一位把话
	// 说完，之后谁都不再开口；恢复也一样，不会把暂停期间攒下的消息补跑一遍。
	// 所以这里拒绝的是「新的起头」，进行中的那段由 pump 自己在派下一位前收尾
	// （见 pump 里的 groupPaused 检查）。
	//
	// 放在权限校验之后：不是群成员的人不该通过这条例外文字探到群设置。
	rounds, paused := h.groupOpenclawSettings(ctx, groupID)
	if paused {
		return errRelayResult(409, "本群 AI 对话已暂停，恢复后才会继续发言")
	}
	// 定向即唯一（方案 A）：@ 谁=谁说一轮，AI 对话轮数收口为 1，
	// 不再自动接力 —— 这是本次拍板语义与旧「定向只影响先手」的核心差异。
	if targeted {
		rounds = 1
	}
	// WEB-050：群聊这条路径此前**根本不传议题**（StartGroupOrQueue 没有 topic
	// 参数，session.topic 恒为空），于是群里的提示词只有「用户起的头」这一句，
	// 拿不到整场讨论的主题。用户说「你来总结一下」时，模型看到的最近几段全是
	// 临时决定 / 续期 / 追责，就不会回头答群名里那个原始问题 —— 这正是 QA 在
	// 「先有鸡还是先有蛋」群里复测到的现象。议题取群名（群名通常就是议题），
	// 群名为空时退回群简介。
	started, queued := h.StartGroupOrQueue(bgCtx, groupID, speakers, text, requesterRCID, rounds, targeted)
	// 记下触发消息 id：用户撤回它时按这个 id 精确中止（QA5-DEF-06 尾巴）。
	if started || queued {
		h.tagGroupRelayTrigger(groupID, triggerMessageUID)
	}
	if !started && !queued {
		return errRelayResult(409, "当前无法发起对话，请稍后重试")
	}
	return commandResult{code: 200, data: map[string]interface{}{
		"ok":       true,
		"groupId":  groupID,
		"speakers": len(speakers),
		// queued=true：上一条消息的中继还在跑，这条已排队，跑完自动接上
		// （web 不用特别处理，但要能区分「已开始」和「已排队」）。
		"queued": queued,
		// mentionFallback=true：带了 @ 定向但目标没能递出去（@ 的是真人、被 @
		// 的 agent 无群聊发言权、或 id 不存在），已回退全员接力。纯诊断信号。
		"mentionFallback": mentionFallback,
	}}
}

// tagGroupRelayTrigger 把「触发消息 messageUId」写到当前群中继会话上。
//
// 只在该群确实有进行中/排队中的中继时才需要，`AbortGroupRelay` 会按它精确
// 匹配；空 id 视为老客户端，不写。
func (h *chatroomRelayHub) tagGroupRelayTrigger(groupID, messageUID string) {
	if strings.TrimSpace(groupID) == "" || strings.TrimSpace(messageUID) == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.sessions[groupID]; s != nil && s.isGroup {
		s.triggerMessageUID = messageUID
	}
}

// AbortGroupRelay 按「被撤回的触发消息」中止群接龙（QA5-DEF-06）。
//
// 语义与群主「暂停 OpenClaw」一致：不打断正在发言的那一位，它说完之后不再
// 派下一位；**还没开口**的那位直接作废本轮（见 pump 的等待循环），排队中的
// 用户消息一并丢弃 —— 撤回就是「这段对话不算数」，不该在撤回后又续上。
//
// 只匹配 triggerMessageUID：撤回群里任意一条旧消息不会误停正在进行的接龙。
// 返回值 aborted=本次调用是否真的置了中止标记，matched=是否存在匹配的会话。
func (h *chatroomRelayHub) AbortGroupRelay(groupID, messageUID string) (aborted bool, matched bool) {
	if strings.TrimSpace(groupID) == "" || strings.TrimSpace(messageUID) == "" {
		return false, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[groupID]
	if s == nil || !s.isGroup || s.triggerMessageUID != messageUID {
		return false, false
	}
	matched = true
	if s.stopped {
		return false, true
	}
	s.stopped = true
	s.pending = nil
	return true, true
}

// groupRelayRounds 读群设置里的「AI 对话轮数」（rongcloud_group.
// openclaw_max_rounds）：用户发一条消息后，AI 成员之间最多接力讨论几轮。
// 群镜像没配或查不到时回落默认值 —— 这个设置项取不到不该让整次发言失败。
func (h *chatroomRelayHub) groupRelayRounds(ctx context.Context, groupID string) int {
	rounds, _ := h.groupOpenclawSettings(ctx, groupID)
	return rounds
}

// groupOpenclawSettings 一次读出群的两个 OpenClaw 开关：接力轮数 + 是否暂停。
//
// 两件事每次都从同一行取，因为它们的真值都只有一处：rongcloud_group 的
// openclaw_max_rounds / openclaw_stopped（群主在会话页点暂停 → group/update
// → 服务端写这两列）。客户端传参、本地缓存都不作数 —— 多端（web / 小程序 /
// App）必须看到同一个结论。
//
// 查询失败按「未暂停 + 默认轮数」处理：数据库抖一下不该让全群的 AI 永久闭嘴，
// 那比「暂停晚生效一轮」严重得多。失败留 warn，便于事后核对。
func (h *chatroomRelayHub) groupOpenclawSettings(ctx context.Context, groupID string) (rounds int, stopped bool) {
	rounds = defaultGroupRelayRounds
	if h.groupMirror == nil || h.groupMirror.GroupProfiles == nil {
		return rounds, false
	}
	profiles, err := h.groupMirror.GroupProfiles(ctx, []string{groupID})
	if err != nil {
		h.rt.logger.Warn("relay: group settings lookup",
			"group", groupID, "error", err)
		return rounds, false
	}
	for _, profile := range profiles {
		if profile.GroupID != groupID {
			continue
		}
		if profile.MaxRounds > 0 {
			rounds = profile.MaxRounds
		}
		return rounds, profile.Stopped
	}
	return rounds, false
}

// groupPaused 报告本群的 OpenClaw 对话是否被群主暂停。pump 在每次派发下一位
// 成员之前调它 —— 这就是「正在发言的说完、其他人都别开口」的唯一闸门。
func (h *chatroomRelayHub) groupPaused(ctx context.Context, groupID string) bool {
	_, stopped := h.groupOpenclawSettings(ctx, groupID)
	return stopped
}

// groupTopic 返回群聊的议题文案（群名优先，群名为空退回群简介）。
//
// 为什么群聊也需要议题：群里的接龙提示词靠 `session.topic` 注入「本群的议题：
// X」，它是整场讨论的锚点。群聊路径过去一直传空串，模型只能看到「用户起的头」
// 和最近几段接龙，话题一旦漂移就再也拉不回来（WEB-050）。
//
// 查询失败 / 群已解散时返回空串：议题只是提示词里的加分项，缺了照样能聊。
func (h *chatroomRelayHub) groupTopic(ctx context.Context, groupID string) string {
	if h.groupMirror == nil || h.groupMirror.GroupProfiles == nil {
		return ""
	}
	profiles, err := h.groupMirror.GroupProfiles(ctx, []string{groupID})
	if err != nil {
		h.rt.logger.Warn("relay: group topic lookup", "group", groupID, "error", err)
		return ""
	}
	for _, profile := range profiles {
		if profile.GroupID != groupID {
			continue
		}
		if name := strings.TrimSpace(profile.GroupName); name != "" {
			return name
		}
		return strings.TrimSpace(profile.Description)
	}
	return ""
}

// StartGroup 发起一次群中继（复用 hub 的 sessions 表，键即群 id）。
// rounds 是该群的「AI 对话轮数」设置：一次中继要跑几轮全员发言。
func (h *chatroomRelayHub) StartGroup(ctx context.Context, groupID string, members []relayMember, userText, requesterRCID string, rounds int) bool {
	started, _ := h.StartGroupOrQueue(ctx, groupID, members, userText, requesterRCID, rounds, false)
	return started
}

// StartGroupOrQueue 与 StartGroup 相同，差别只在群已有中继在跑时不拒绝，
// 而是把用户消息排进当前会话的待办（pump 收尾后自动接着跑）。见
// chatroomRelayHub.StartOrQueue 的说明。
// targeted=true：定向派发（方案 A —— 轮数收口 1 + 失败不代答），随会话
// 与排队消息一起传递。
func (h *chatroomRelayHub) StartGroupOrQueue(ctx context.Context, groupID string, members []relayMember, userText, requesterRCID string, rounds int, targeted bool) (bool, bool) {
	if len(members) == 0 {
		return false, false
	}
	// 按入口解析后的实际可发言成员数收敛轮数：单智能体群不跑多轮自问自答。
	// contextRounds 仍用原 rounds（那是历史窗口长度，语义不同，不能一并收口）。
	total := effectiveGroupRelayRounds(rounds, len(members))
	// WEB-050：群聊这条路径此前**根本不设议题**（session.topic 恒为空），提示词
	// 里只剩「用户起的头」这一句，模型拿不到整场讨论的主题。用户说「你来总结
	// 一下」时，它看到的最近几段全是临时决定 / 续期 / 追责，就不会回头答群名
	// 里那个原始问题 —— 这正是 QA 在「先有鸡还是先有蛋」群里复测到的现象。
	topic := h.groupTopic(ctx, groupID)
	h.mu.Lock()
	if existing, busy := h.sessions[groupID]; busy {
		enqueueLocked(existing, userText, requesterRCID, total, normalizeContextRounds(rounds), members, targeted)
		h.mu.Unlock()
		return false, true
	}
	session := &relaySession{
		chatroomRCID:  groupID,
		members:       members,
		userText:      userText,
		isGroup:       true,
		topic:         topic,
		requesterRCID: requesterRCID,
		contextRounds: normalizeContextRounds(rounds),
		totalRounds:   total,
		targeted:      targeted,
	}
	h.attachContextLocked(session)
	h.sessions[groupID] = session
	h.mu.Unlock()

	go h.pump(ctx, session)
	return true, false
}

// groupHasMember 报告 requesterRCID 是否在群成员行里。
func groupHasMember(members []GroupMember, requesterRCID string) bool {
	for _, m := range members {
		if m.UserID == requesterRCID {
			return true
		}
	}
	return false
}

// relayMembersFromGroup 把（已按节点表 ai_type 过滤的）群 AI 成员行折叠成
// 按序发言列表。顺序即成员行 created_at 顺序；不做 id 前缀判定 —— 现行
// agent 节点是 <agent>_<machineKey>，机器主节点是 rc_node_<machineKey>，
// 前缀无法区分，AI 身份只能信 rongcloud_node.ai_type。
func relayMembersFromGroup(members []GroupMember) []relayMember {
	out := make([]relayMember, 0, len(members))
	order := 0
	for _, m := range members {
		out = append(out, relayMember{
			rcID:     m.UserID,
			roleName: groupSpeakerName(m),
			order:    order,
		})
		order++
	}
	return out
}

// groupSpeakerName 展示名：成员行昵称 > user id。
func groupSpeakerName(m GroupMember) string {
	if m.Nickname != "" {
		return m.Nickname
	}
	return m.UserID
}
