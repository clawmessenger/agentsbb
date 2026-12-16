package rongcloud

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/multica-ai/multica/server/internal/quota"
)

// 群组系统命令（service=group）。
//
// C 端 web 的「建群」走的就是这条通道：sendSystemRequest('group', 'create',
// {groupName, ownerId, memberIds, portraitUri, openclawMaxRounds})，紧接着再发一条
// ('group','update',{groupId, openclawMaxRounds}) 兜底（见
// agentsbb-web/src/services/im.ts 的 createGroupConversation）。
// Go 的 systemHandler 此前只认 ping/chatroom/device/discussion/ai，group 落进
// unknown service 分支，所以建群一直是坏的。
//
// 当前两个客户端真正会调用的动作（逐个 grep 出来的，不是猜的）：
//   - agentsbb-web：create / update / addMember / removeMember / getMembers /
//     getMyGroups / getProfiles
//   - agentsbb-uniapp：上面七个 + getInfo / transfer / quit / dismiss
// 也就是说 11 个动作全部有调用方。早期这里只实现了 create / update，理由是「其余
// 动作 C 端并不调用」—— 那个判断是错的：群资料页一进来就调 getInfo，成员列表调
// getMembers，结果是「群聊添加成员报错 unsupported group action: addMember」这一类
// 问题。本文件与 group_members.go 把剩下的 9 个补齐。
//
// 职责切分：融云 API 调用留在本包（group_api.go），数据库归 HTTP 层，两者通过
// GroupMirror 这组回调对接。

// GroupRecord is one RongCloud group as it is mirrored locally.
type GroupRecord struct {
	GroupID     string
	GroupName   string
	OwnerID     string
	PortraitURI string
	Description string
	MemberIDs   []string
	MaxRounds   int
}

// GroupMember is one mirrored membership row, enriched with whatever human
// profile the local database could supply. Agent nodes have no claw_im_users
// row, so their nickname/portrait stay empty and the client falls back to the
// raw user id.
type GroupMember struct {
	UserID      string
	Nickname    string
	PortraitURI string
	Role        string
}

// GroupProfile is the group-level view the C-end reads back (getInfo /
// getProfiles / getMyGroups). MemberCount is derived from the membership table
// rather than the stored counter, so it can never drift from the rows.
type GroupProfile struct {
	GroupID     string
	GroupName   string
	OwnerID     string
	PortraitURI string
	Description string
	MemberCount int
	MaxRounds   int
	Stopped     bool
}

// GroupMirror is the local projection of RongCloud groups. Every callback is
// provided by the HTTP layer (which owns the database); a nil field disables the
// corresponding step rather than failing the command, so a deployment without the
// group feature keeps working for everything else.
type GroupMirror struct {
	// AllocateID mints the platform's numeric group id (same style as user and
	// node ids), unique across the existing groups.
	AllocateID func(ctx context.Context) (string, error)
	// SaveGroup upserts the group and replaces its member list.
	SaveGroup func(ctx context.Context, group GroupRecord) error
	// OwnerOf returns the group's owner (a RongCloud user id) and whether the
	// group is mirrored at all.
	OwnerOf func(ctx context.Context, groupID string) (string, bool, error)
	// UpdateMeta applies a partial settings change (empty strings / nil pointers
	// mean "leave as is").
	UpdateMeta func(ctx context.Context, groupID, groupName, portraitURI, description string, maxRounds *int, stopped *bool) error
	// IsMember reports whether a RongCloud user id is in the mirrored group.
	// addMember gates on it ("只有群成员可以邀请新成员").
	IsMember func(ctx context.Context, groupID, userID string) (bool, error)
	// AddMembers inserts members idempotently and recomputes member_count.
	AddMembers func(ctx context.Context, groupID string, userIDs []string) error
	// RemoveMember deletes one member and recomputes member_count.
	RemoveMember func(ctx context.Context, groupID, userID string) error
	// ListMembers returns the mirrored member rows (getMembers fallback and the
	// nickname/portrait source for the RongCloud answer).
	ListMembers func(ctx context.Context, groupID string) ([]GroupMember, error)
	// ListAiMembers returns the group's AI speaker list in speaking order,
	// resolved against the node table (machine-host nodes with empty ai_type
	// are excluded). The group relay uses it; nil disables relayGroupMessage.
	ListAiMembers func(ctx context.Context, groupID string) ([]GroupMember, error)
	// ListGroupsByUser returns the groups a user belongs to (getMyGroups).
	ListGroupsByUser func(ctx context.Context, userID string) ([]GroupProfile, error)
	// GroupProfiles returns the mirrored profiles of the requested groups
	// (getInfo / getProfiles), skipping ids that are not mirrored.
	GroupProfiles func(ctx context.Context, groupIDs []string) ([]GroupProfile, error)
	// SetOwner rewrites the group owner and the owner/member roles (transfer).
	SetOwner func(ctx context.Context, groupID, newOwnerID string) error
	// DeleteGroup drops the group (members cascade) — the dismiss path.
	DeleteGroup func(ctx context.Context, groupID string) error
	// ResolveMemberIDs 把客户端可能混入的非融云身份标识（username / 虾说一气号 /
	// 手机号 / 邮箱）反查成融云 userId，返回 identifier -> rongcloudUserID 的
	// 映射；查不到的标识不进 map，调用方原样保留。nil 表示未装配（历史行为，
	// 现有测试 stub 都不设置），建群链路完全不启用身份归一。
	//
	// D-002：客户端把 ownerId（平台 user.userId 或 username/phone）塞进
	// memberIds 首项，与同一人的融云 id 并存，而服务端的 dedupeUserIDs 只按
	// 字符串字面去重 → 融云把同一个人当两个成员，于是「选 1 人却多出绑定
	// 手机号的账号」。归一必须在 dedupe 之前，且只对查得到的标识改写。
	ResolveMemberIDs func(ctx context.Context, identifiers []string) (map[string]string, error)
}

const (
	groupMaxRoundsMin = 1
	groupMaxRoundsMax = 100
	// defaultGroupMaxRounds matches the legacy backend's default and the web's
	// own fallback (createGroupConversation passes 20).
	defaultGroupMaxRounds = 20
	// defaultGroupRounds is what getInfo/getProfiles report when the group has no
	// stored openclaw_max_rounds — the legacy backend answered 10 in that case.
	defaultGroupRounds = 10
)

func (h *systemHandler) handleGroupCommand(ctx context.Context, msg NormalizedMessage, cmd CommandContent) error {
	if h.groupMirror == nil {
		return h.sendWebError(ctx, msg, cmd, 503, "group service is unavailable")
	}
	switch cmd.Action {
	case "create":
		return h.handleGroupCreate(ctx, msg, cmd)
	case "update":
		return h.handleGroupUpdate(ctx, msg, cmd)
	case "addMember":
		return h.handleGroupAddMember(ctx, msg, cmd)
	case "removeMember":
		return h.handleGroupRemoveMember(ctx, msg, cmd)
	case "getMembers":
		return h.handleGroupMembers(ctx, msg, cmd)
	case "getMyGroups":
		return h.handleGroupMine(ctx, msg, cmd)
	case "getProfiles":
		return h.handleGroupProfiles(ctx, msg, cmd)
	case "getInfo":
		return h.handleGroupInfo(ctx, msg, cmd)
	case "transfer":
		return h.handleGroupTransfer(ctx, msg, cmd)
	case "quit":
		return h.handleGroupQuit(ctx, msg, cmd)
	case "dismiss":
		return h.handleGroupDismiss(ctx, msg, cmd)
	default:
		return h.sendWebError(ctx, msg, cmd, 400, fmt.Sprintf("unsupported group action: %s", cmd.Action))
	}
}

// announceGroupNotice 在群内发一条持久化文本，作为建群 / 加人的入群通知。
//
// 融云的会话列表是「有消息才有会话」：建群和加人只改成员关系、不产生消息，
// 于是被邀请者既收不到任何提示，会话列表里也不会出现这个群，必须等群里
// 第一条真实消息才补出会话行。补一条文本同时解决两件事 —— 消息本身就是
// 通知，落库、计数后所有成员的会话列表立刻出现该群，web / uniapp / App
// 通用，不需要各端各自打补丁。
//
// 消息仍是 RC:TxtMsg，只在 content 里挂 __group_notice__ 信封（kind=invite），
// 让新版 web 渲染成居中的系统气泡；老端把它当普通文本，行为不回退。
//
// 发送者必须是群成员（融云会校验）：建群用群主、加人用邀请者。不能用
// system —— 它既不是群成员，web 还会过滤掉来自 system 的私聊。发布失败
// 只记日志不回滚：群 / 成员关系已经写成功，会话列表后续靠真实消息也能
// 补出来，重发通知是幂等无害的。
func (h *systemHandler) announceGroupNotice(ctx context.Context, fromUserID, groupID, text string) {
	if h.client == nil || fromUserID == "" || groupID == "" || text == "" {
		return
	}
	content := encodeGroupNoticeTextContent(text, groupNoticeEnvelope{
		Kind:       "invite",
		GroupID:    groupID,
		OperatorID: fromUserID,
	})
	if _, err := h.client.sendGroupMessage(ctx, fromUserID, groupID, objectNameText, content); err != nil {
		h.logger.Warn("rongcloud: group notice publish failed",
			"group_id", groupID, "from_user_id", fromUserID, "error", err)
	}
}

// groupMemberDisplayName 尽力取一个融云 id 的展示名：真人资料（claw_im_users）优先，
// 其次镜像 rongcloud_user（agent 节点/老账号），都查不到就返回 id 本身。
// 通知文案里用它，比裸融云 id 可读；查询失败一律静默降级，不影响移除主流程。
func (h *systemHandler) groupMemberDisplayName(ctx context.Context, userID string) string {
	userID = strings.TrimSpace(userID)
	if userID == "" || h.queries == nil {
		return userID
	}
	if h.humanProfiles != nil {
		if profiles, err := h.humanProfiles(ctx, []string{userID}); err == nil {
			if profile := profiles[userID]; strings.TrimSpace(profile.nickname) != "" {
				return strings.TrimSpace(profile.nickname)
			}
		}
	}
	if user, err := h.queries.GetRongCloudUserByRongCloudID(ctx, userID); err == nil && user.Name.Valid {
		if name := strings.TrimSpace(user.Name.String); name != "" {
			return name
		}
	}
	return userID
}

// announceMemberRemoved 在成员被移除成功后发两条系统通知：
//
//   - 给被移除者 A 一条**私聊**（kind=removed_self）。他被踢后已不在群里，群消息
//     到不了他，只有私聊能把「您已被 XXX 移除群聊」送达到他那一端；前端据此把
//     那条群会话切成只读、插入系统气泡、不再收新消息。
//   - 给群里其余人一条**群消息**（kind=removed_other），显示「XXX 将 YYY 移出了群聊」。
//
// 两条都 best-effort：移除是既成事实，通知失败只记日志，绝不回滚。
// 发送者用群主本人（融云会校验发送者身份，且 web 会过滤 system 的私聊）。
func (h *systemHandler) announceMemberRemoved(ctx context.Context, ownerID, groupID, memberID, operatorName, targetName string) {
	if h.client == nil || ownerID == "" || groupID == "" || memberID == "" {
		return
	}
	if operatorName == "" {
		operatorName = ownerID
	}
	if targetName == "" {
		targetName = memberID
	}

	// 1) 被移除者本人：私聊。文案按「你」的视角写，老端读到就是一句清楚的人话。
	//
	// 发送者刻意用平台系统账号而不是群主：web 会话列表会过滤来自 system 的会话
	// （isSystemAccount），否则 A 的会话列表会凭空多出一条「和群主的私聊」。
	// 新版 web 仍从消息里的 __group_notice__ 信封认出它，把通知落回那条群会话。
	selfText := fmt.Sprintf("您已被 %s 移出群聊", operatorName)
	selfContent := encodeGroupNoticeTextContent(selfText, groupNoticeEnvelope{
		Kind:         "removed_self",
		GroupID:      groupID,
		OperatorID:   ownerID,
		OperatorName: operatorName,
	})
	if _, err := h.client.sendPrivateMessage(ctx, "system", memberID, objectNameText, selfContent); err != nil {
		h.logger.Warn("rongcloud: member removed self notice failed",
			"group_id", groupID, "member_id", memberID, "error", err)
	}

	// 2) 群内其余成员。
	otherText := fmt.Sprintf("%s 将 %s 移出了群聊", operatorName, targetName)
	otherContent := encodeGroupNoticeTextContent(otherText, groupNoticeEnvelope{
		Kind:         "removed_other",
		GroupID:      groupID,
		OperatorID:   ownerID,
		OperatorName: operatorName,
		TargetName:   targetName,
	})
	if _, err := h.client.sendGroupMessage(ctx, ownerID, groupID, objectNameText, otherContent); err != nil {
		h.logger.Warn("rongcloud: member removed group notice failed",
			"group_id", groupID, "member_id", memberID, "error", err)
	}
}

// announceGroupDismiss 在解散群之前往群里发一条自定义 group_dismissed 消息。
//
// 融云的 /group/dismiss.json 只删群关系，既不向 SDK 推 RC:GrpNtf，也不删成员本地
// 会话（官方明确："解散后客户端仍可查看已保存到本地的群组历史消息"）。于是解散后
// 所有成员的 web 会话列表照旧显示这个群，直到手动刷新触发 getMyGroups 才被摘掉。
// 这条消息让在线成员收到即按 groupId 清理会话；离线的成员下次登录仍靠成员门禁兜底。
//
// 两条硬约束：
//   - 必须在 dismissGroup 之前发 —— 群一旦解散就再也发不进去了；
//   - 发送者必须是群成员（融云会校验），这里用群主本人，不能用 system。
//
// 发布失败只记日志不回滚：群已解散是既成事实，重发通知无意义，不能因此回包失败。
func (h *systemHandler) announceGroupDismiss(ctx context.Context, fromUserID, groupID string) {
	if h.client == nil || fromUserID == "" || groupID == "" {
		return
	}
	if _, err := h.client.sendGroupMessage(ctx, fromUserID, groupID, objectNameGroupDismissed, encodeGroupDismissedContent(groupID)); err != nil {
		h.logger.Warn("rongcloud: group dismiss notice publish failed",
			"group_id", groupID, "from_user_id", fromUserID, "error", err)
	}
}

func (h *systemHandler) handleGroupCreate(ctx context.Context, msg NormalizedMessage, cmd CommandContent) error {
	groupName := strings.TrimSpace(getString(cmd.Params, "groupName"))
	if groupName == "" {
		return h.sendWebError(ctx, msg, cmd, 400, "groupName is required")
	}
	// 群主以融云消息发送者为准：客户端上报的 ownerId 不作数（旧后端同样处理），
	// 否则任何人都能把群挂到别人名下。
	ownerID := strings.TrimSpace(msg.FromUserID)
	if ownerID == "" || ownerID == h.nodeID {
		return h.sendWebError(ctx, msg, cmd, 400, "group owner cannot be resolved")
	}
	if h.groupMirror.AllocateID == nil || h.groupMirror.SaveGroup == nil {
		return h.sendWebError(ctx, msg, cmd, 503, "group service is unavailable")
	}
	// 创建配额硬校验（超限：429 QUOTA_EXCEEDED{kind,limit,used}；未装配放行）。
	if qErr := h.quotaCheck(ctx, ownerID, quota.KindGroup); qErr != nil {
		h.logger.Info("rongcloud: group create blocked by quota",
			"owner_id", ownerID, "limit", qErr.Limit, "used", qErr.Used)
		return h.sendWebQuotaExceeded(ctx, msg, cmd, qErr)
	}

	memberIDs := getStringSlice(cmd.Params, "memberIds")
	// 建群头像非必填（web 的 CreateGroupDialog 初始就是空串）。空值落**群聊**默认图
	// （两人剪影），不是真人那张灰人形 —— 移动端读的就是融云群资料的 portraitUri，
	// 全平台都落同一张图的话，会话列表里一排群长得一模一样。
	portraitURI := GroupPortraitIfEmpty(GroupPortraitKindGroup, getString(cmd.Params, "portraitUri"))
	description := strings.TrimSpace(getString(cmd.Params, "description"))
	maxRounds := groupMaxRounds(cmd.Params["openclawMaxRounds"])

	// D-002：把 memberIds 里混入的非融云身份标识归一到融云 userId，再 dedupe。
	// 未装配回调（含全部现有测试）时 memberIDs 原样进入旧路径，零回归。
	if h.groupMirror.ResolveMemberIDs != nil {
		resolved, err := h.groupMirror.ResolveMemberIDs(ctx, memberIDs)
		if err != nil {
			// fail-open：归一查询故障不阻断建群，退回既有字符串去重行为。
			h.logger.Warn("rongcloud: group create member identity resolution failed",
				"error", err)
		} else {
			memberIDs = canonicalizeMemberIDs(memberIDs, resolved)
		}
	}
	userIDs := dedupeUserIDs(append([]string{ownerID}, memberIDs...))
	// 不再自动兜底塞 AI 成员（缺陷 D-006，2026-11-19）：建群表单明确允许
	// 「不选成员，先创建空群聊」，创建后却多出一个没人勾选的 opencode ——
	// fallback 旧实现是「优先创建者自己的节点」，但 rongcloud_node 与
	// claw_im_users 没有共用的 id 空间，「创建者的节点」根本解析不出来，
	// 实际落成了「随便挑一个可见节点」，2026-11-18 生产事故（每个新群都被
	// 塞进一个旧格式 opencode）和 QA 三次复现（含零智能体账号）都是它。
	// 用户后续想加 AI，走 addMember（同样有 join 闸门）即可。

	// 加入侧闸门（迁移 607 的 allow_group）也必须覆盖**建群**这条路径。
	//
	// 这是最容易漏的一处：addMember 有闸门，create 却把 memberIds 直接塞给
	// /group/create.json —— 于是「新建群聊」成了绕过口，勾上别人关了群聊权限的
	// agent，照样被拉进群（只是进去以后永远不吭声）。只在候选名单上做过滤等于把
	// 唯一防线放在前端：刷新一下缓存、或者换小程序就破了。闸门必须落在真正写
	// 数据的地方。
	//
	// 判据与 addMember 完全同源（decideAgentJoin），不要在这里再写一份 if：两道
	// 闸门的主人口径一旦分叉，就会出现「建群加得进去、加人加不进去」这种没法解释
	// 的组合。
	//
	// 与 addMember 唯一的差别：**不因为全员被拦就拒绝建群**。用户要的是一个群，
	// 不是一次权限报错；群照建，被拦的成员不写入，明细随成功回包带回去点名。
	perms, err := h.agentJoinPermissions(ctx, userIDs)
	if err != nil {
		// 写操作 fail-closed：group_join_gate.go 的注释点过名，「把查询故障翻译成
		// 全员无限制」是最危险的退化 —— 在这条路径上就是「一次权限库抖动，把所有
		// 人的开关都当成开的，顺手把一批不该进群的 agent 拉进来」。宁可 503 让用户
		// 重试也不建。注意这与好友列表的 fail-open 不矛盾：那边只是少显示一个人，
		// 这边是写数据。
		h.logger.Error("rongcloud: group create permission lookup", "error", err)
		return h.sendWebError(ctx, msg, cmd, 503, "group service is unavailable")
	}
	joinable, rejected := decideAgentJoin(userIDs, perms, ownerID)
	// 群主必须留在名单里：融云建群要求群主本身是成员，把 owner 判掉只会建出一个
	// 没有群主的群，或者直接被融云拒掉。ownerID 能落到 rejected 的唯一情形是
	// 「群主自己就是别人名下的 agent，且那个人关了开关」—— 现实中不成立，但不能
	// 靠「现实中不成立」兜底：真出现时要保证群还建得出来，并且留一条 warn。
	if !containsUserID(joinable, ownerID) {
		h.logger.Warn("rongcloud: group create owner would be filtered by the join gate",
			"owner_id", ownerID)
		joinable = append([]string{ownerID}, joinable...)
		rejected = withoutRejection(rejected, ownerID)
	}
	userIDs = joinable

	groupID, err := h.groupMirror.AllocateID(ctx)
	if err != nil {
		h.logger.Error("rongcloud: group create allocate id", "error", err)
		return h.sendWebError(ctx, msg, cmd, 500, "failed to allocate a group id")
	}

	if err := h.client.createGroup(ctx, groupID, groupName, userIDs); err != nil {
		h.logger.Error("rongcloud: group create", "error", err, "group_id", groupID)
		return h.sendWebError(ctx, msg, cmd, 500, "failed to create the RongCloud group")
	}

	// 融云 /group/create.json 不收 portraitUri（见 group_api.go），群头像只能建群后
	// 用 /group/refresh.json 补一次。best-effort：失败只记日志，绝不回滚已建好的群
	// —— 下一次 group/update 或 backfill 还能补。
	if err := h.client.refreshGroupInfo(ctx, groupID, "", portraitURI); err != nil {
		h.logger.Warn("rongcloud: group create portrait refresh failed",
			"group_id", groupID, "portrait_uri", portraitURI, "error", err)
	}

	// 融云侧已经建好，本地镜像写失败不回滚（镜像只是管理端的读模型，
	// 丢一次可以在下次 update 时补回来），但必须留下日志。
	if err := h.groupMirror.SaveGroup(ctx, GroupRecord{
		GroupID:     groupID,
		GroupName:   groupName,
		OwnerID:     ownerID,
		PortraitURI: portraitURI,
		Description: description,
		MemberIDs:   userIDs,
		MaxRounds:   maxRounds,
	}); err != nil {
		h.logger.Error("rongcloud: group mirror save", "error", err, "group_id", groupID)
	}

	// 建群只写成员关系、不产生消息；补一条持久化入群通知，让被邀请者的会话
	// 列表立刻出现该群，而不是等第一条真实消息才补出会话行。
	h.announceGroupNotice(ctx, ownerID, groupID, fmt.Sprintf("群聊「%s」已创建，欢迎加入", groupName))

	h.logger.Info("rongcloud: group created",
		"group_id", groupID, "owner_id", ownerID, "members", len(userIDs))
	data := map[string]interface{}{
		"groupId":           groupID,
		"groupName":         groupName,
		"ownerId":           ownerID,
		"portraitUri":       portraitURI,
		"description":       description,
		"openclawMaxRounds": maxRounds,
	}
	// 被拦下的成员必须逐人点名，字段形状与 addMember 的 skipped 一致
	// （[]{userId, reason}）—— 前端已经按那个形状做文案映射，换个形状会静默退化成
	// 「建群成功但少了几个人」的哑巴结果。
	if len(rejected) > 0 {
		data["skipped"] = rejected
		h.logger.Info("rongcloud: group created without some members (owner permission denied)",
			"group_id", groupID, "owner_id", ownerID, "skipped", len(rejected))
	}
	return h.sendWebOK(ctx, msg, cmd, data)
}

func (h *systemHandler) handleGroupUpdate(ctx context.Context, msg NormalizedMessage, cmd CommandContent) error {
	groupID := strings.TrimSpace(getString(cmd.Params, "groupId"))
	if groupID == "" {
		return h.sendWebError(ctx, msg, cmd, 400, "groupId is required")
	}
	if h.groupMirror.OwnerOf == nil || h.groupMirror.UpdateMeta == nil {
		return h.sendWebError(ctx, msg, cmd, 503, "group service is unavailable")
	}

	ownerID, found, err := h.groupMirror.OwnerOf(ctx, groupID)
	if err != nil {
		h.logger.Error("rongcloud: group update owner lookup", "error", err, "group_id", groupID)
		return h.sendWebError(ctx, msg, cmd, 503, "group service is unavailable")
	}
	if !found {
		return h.sendWebError(ctx, msg, cmd, 404, "group not found")
	}
	if ownerID != strings.TrimSpace(msg.FromUserID) {
		return h.sendWebError(ctx, msg, cmd, 403, "only the group owner can change its settings")
	}

	groupName := strings.TrimSpace(getString(cmd.Params, "groupName"))
	portraitURI := strings.TrimSpace(getString(cmd.Params, "portraitUri"))
	description := strings.TrimSpace(getString(cmd.Params, "description"))

	// 融云 /group/refresh.json 要求 groupName **必填**：用户只换头像（groupName
	// 为空）时直接提交会被融云 1002「The parameter groupName is required.」整体
	// 拒绝（缺陷 D-003，线上日志实测），头像也就永远换不上。修法：从本地 mirror
	// 读当前群名补齐。mirror 读不到就保持空串按原行为提交（不比修复前更糟），
	// 但本地群是 mirror 建的，正常都读得到。
	refreshName := groupName
	if refreshName == "" && portraitURI != "" && h.groupMirror.GroupProfiles != nil {
		if profiles, perr := h.groupMirror.GroupProfiles(ctx, []string{groupID}); perr == nil && len(profiles) > 0 {
			if current := strings.TrimSpace(profiles[0].GroupName); current != "" {
				refreshName = current
			}
		}
	}

	// 名字/头像属于融云群资料：必须先刷融云，否则本端看着是新的、其他成员
	// 读到的还是旧资料（旧后端同样先刷融云再落本地）。
	if groupName != "" || portraitURI != "" {
		if err := h.client.refreshGroupInfo(ctx, groupID, refreshName, portraitURI); err != nil {
			h.logger.Error("rongcloud: group refresh", "error", err, "group_id", groupID)
			return h.sendWebError(ctx, msg, cmd, 500, "failed to update the RongCloud group profile")
		}
	}

	maxRounds, _ := groupMaxRoundsPtr(cmd.Params["openclawMaxRounds"])
	stopped, _ := groupBoolPtr(cmd.Params["openclawStopped"])
	if err := h.groupMirror.UpdateMeta(ctx, groupID, groupName, portraitURI, description, maxRounds, stopped); err != nil {
		h.logger.Error("rongcloud: group mirror update", "error", err, "group_id", groupID)
	}

	return h.sendWebOK(ctx, msg, cmd, map[string]interface{}{
		"groupId":     groupID,
		"groupName":   groupName,
		"portraitUri": portraitURI,
		"description": description,
	})
}

func (h *systemHandler) sendWebOK(ctx context.Context, msg NormalizedMessage, cmd CommandContent, data interface{}) error {
	return h.client.sendWebCommandResult(ctx, h.nodeID, msg.FromUserID, cmd.RequestID,
		cmd.Service, cmd.Action, "success", 200, data, "ok")
}

func (h *systemHandler) sendWebError(ctx context.Context, msg NormalizedMessage, cmd CommandContent, code int, message string) error {
	return h.client.sendWebCommandResult(ctx, h.nodeID, msg.FromUserID, cmd.RequestID,
		cmd.Service, cmd.Action, "error", code, nil, message)
}

// sendWebErrorWithData 与 sendWebError 相同，但**带上 data**。
//
// 只有「失败里必须点名到具体是哪几个」的场景才需要它：一句 message 说不清
// 「5 个好友里第 3 个的智能体被主人关掉了群聊权限」，而前端要靠 data 才能把
// 这句话拼成人话（错误回执的 data 在 web 侧是 error.data，见 services/im.ts）。
func (h *systemHandler) sendWebErrorWithData(ctx context.Context, msg NormalizedMessage, cmd CommandContent, code int, message string, data interface{}) error {
	return h.client.sendWebCommandResult(ctx, h.nodeID, msg.FromUserID, cmd.RequestID,
		cmd.Service, cmd.Action, "error", code, data, message)
}

// getStringSlice reads a JSON array of strings, tolerating a single string or a
// comma-separated list (the web has sent both shapes historically).
func getStringSlice(params map[string]interface{}, key string) []string {
	value, ok := params[key]
	if !ok || value == nil {
		return nil
	}
	out := make([]string, 0, 4)
	switch typed := value.(type) {
	case []interface{}:
		for _, item := range typed {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
	case []string:
		for _, item := range typed {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	case string:
		for _, part := range strings.Split(typed, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

// canonicalizeMemberIDs 用 ResolveMemberIDs 的结果把 memberIds 里能反查到的
// 非融云标识替换成融云 userId（D-002）。
//
// 安全底线：**查不到的标识一律原样保留，绝不丢弃**。融云 userId 有两种来源，
// 只有人类账号落在 claw_im_users；AI 节点（rc_node_* / <agent>_<machine> /
// claw_*）、运维账号、以及本来就是融云 id 的真人 ID 都查不到，若在这里把它们
// 过滤掉就会重演 2026-11-18「建群把已勾选的 AI 成员弄丢」的事故。归一失败
// 同样按「原样」处理（fail-open 到旧行为），只记日志，不阻断建群。
//
// 顺序：ownerID 由融云消息发送者解析而来，本身已是融云 id，不参与归一；
// 归一后再交给 dedupeUserIDs，同一账号的 username / phone / 融云 id 就会
// 折叠成一项。
func canonicalizeMemberIDs(ids []string, resolved map[string]string) []string {
	if len(resolved) == 0 || len(ids) == 0 {
		return ids
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if canonical, ok := resolved[strings.TrimSpace(id)]; ok && canonical != "" {
			out = append(out, canonical)
		} else {
			out = append(out, id)
		}
	}
	return out
}

// dedupeUserIDs removes blanks and duplicates, keeping the first occurrence, so
// the owner stays first and 融云 does not receive the same userId twice.
func dedupeUserIDs(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

// containsAgentNode reports whether the member list already includes an agent
// node. This is the cheap, DB-free check the create path needs to decide
// whether to seed a fallback agent.
//
// 节点融云 id 有两代形状（与 CLI 的 isPeerAgentUserId 同源，见
// packages/agentsbb-cli/src/agent-permissions.ts）：
//   - 机器节点 / 旧注册的 agent 节点：`rc_node_<机器号>[_<agent>]`；
//   - 2026-11-10 起 agent 节点注册为 `<agent>_<机器号>`（`pi_3300776275`）；
//   - 远古 openclaw 平台账号：`claw_<id>`。
//
// 真人的融云 userId 是纯数字，两种形状都不会命中。只认 `rc_node_` 前缀的旧
// 判据在这里翻过车：勾了新格式 agent 建群，containsAgentNode 返回 false，
// fallback 照样把一个没人选的 agent（旧格式 opencode 节点）塞进每个新群。
func containsAgentNode(userIDs []string) bool {
	for _, id := range userIDs {
		if isAgentNodeUserID(id) {
			return true
		}
	}
	return false
}

// agentNodeTailRe matches `<agent>_<机器号>`：字母开头，结尾是下划线 + 6 位以上
// 字母数字（机器号既有纯数字 3300776275，也有字母数字混合 1ziviig73i；真人
// userId 是纯数字不会命中）。与 CLI isPeerAgentUserId（agent-permissions.ts）
// 同源 —— 那边的尾巴只认数字，这台机器号字典里有字母数字混合的形状，这里
// 放宽到 [A-Za-z0-9]；新 id 形状出现时两边都要同步改，否则建群兜底就会像
// 2026-11-18 那样静默加错人。
var agentNodeTailRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9@._-]*_[A-Za-z0-9]{6,}$`)

// isAgentNodeUserID reports whether one RongCloud user id looks like an agent
// node (any of the three shapes above). Keep in sync with the CLI's
// isPeerAgentUserId.
func isAgentNodeUserID(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	lower := strings.ToLower(id)
	if strings.HasPrefix(lower, "rc_node_") || strings.HasPrefix(lower, "claw_") {
		return true
	}
	return agentNodeTailRe.MatchString(id)
}

// containsUserID reports whether id is in the list. Used to guarantee the group
// owner survives the join gate (see handleGroupCreate).
func containsUserID(ids []string, id string) bool {
	for _, candidate := range ids {
		if candidate == id {
			return true
		}
	}
	return false
}

// withoutRejection drops the entry for id from a rejection list. Only used for
// the owner escape hatch in handleGroupCreate: if the owner is being force-kept
// in the member list, it must not also be reported as skipped.
func withoutRejection(rejected []agentJoinRejection, id string) []agentJoinRejection {
	if len(rejected) == 0 {
		return rejected
	}
	out := make([]agentJoinRejection, 0, len(rejected))
	for _, entry := range rejected {
		if entry.UserID == id {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// groupMaxRounds clamps the round limit into the range the runtime accepts.
func groupMaxRounds(value interface{}) int {
	if rounds, ok := groupMaxRoundsPtr(value); ok && rounds != nil {
		return *rounds
	}
	return defaultGroupMaxRounds
}

// groupMaxRoundsPtr returns a clamped value, or (nil,false) when absent/unusable
// so a partial update does not clobber the stored setting.
func groupMaxRoundsPtr(value interface{}) (*int, bool) {
	var number int
	switch typed := value.(type) {
	case float64:
		if typed != float64(int(typed)) {
			return nil, false
		}
		number = int(typed)
	case int:
		number = typed
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(typed))
		if err != nil {
			return nil, false
		}
		number = parsed
	default:
		return nil, false
	}
	if number < groupMaxRoundsMin {
		number = groupMaxRoundsMin
	}
	if number > groupMaxRoundsMax {
		number = groupMaxRoundsMax
	}
	return &number, true
}

func groupBoolPtr(value interface{}) (*bool, bool) {
	switch typed := value.(type) {
	case bool:
		return &typed, true
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "true", "1":
			result := true
			return &result, true
		case "false", "0":
			result := false
			return &result, true
		}
	}
	return nil, false
}
