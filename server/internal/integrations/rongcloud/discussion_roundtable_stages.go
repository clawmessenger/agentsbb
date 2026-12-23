package rongcloud

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// 圆桌创建编排的 ensure 三阶段（P5）。与 discussion_roundtable.go 的状态机
// 主体配套：每个阶段幂等（重放只补缺，不重复创建）。

// roundtableHostRoleName / roundtableHostInstructions 对齐 Python 的
// ROUNDTABLE_HOST_ROLE / ROUNDTABLE_HOST_INSTRUCTIONS。
//
// WEB-054 复测：主持人为了四段纪要「好看」，会把「没表示反对」写成「三方接受」，
// 而回看发言人原话根本找不到任何表态。这条失真比漏记更危险 —— 用户读到的结论
// 比现场强。所以把「共识只收明确表态」写进主持人常驻人设，纪要任务提示词
// （interactiveHostTask）里再压一遍，两条路径都堵住。
const (
	roundtableHostRoleName = "中立主持人"
	roundtableHostInstructions = "保持中立，控制讨论节奏；每轮汇总共识、分歧与开放问题，不替普通成员表达立场。" +
		"记录共识只认**明确表态**（成员明说接受 / 同意 / 认可某个结论，并写清是谁在哪一轮说的）；" +
		"只补充材料、继续论述、没有表态的，一律不算共识，按性质归入分歧或未决，必要时直接写「未明确表态」。" +
		"「没有反对」「未表异议」不等于同意，不得据此归纳共识；" +
		"同时区分「用户指定的讨论口径」与「成员实际达成的结论」，两者不能混写。"
)

// roundtableNewChatroomID 对齐 _new_chatroom_id：确定性 uuid5。
// 同一 (user, client_request_id) 重放生成同一个 chatroom id。
func roundtableNewChatroomID(userID, clientRequestID string) string {
	return "rt_" + uuid.NewSHA1(uuid.NameSpaceURL, []byte("roundtable:"+userID+":"+clientRequestID)).String()
}

// roundtableNewDiscussionID 对齐 _new_discussion_id。
func roundtableNewDiscussionID(chatroomID string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("discussion:"+chatroomID)).String()
}

// roundtableReadyResponse 对齐 _ready_response。
func roundtableReadyResponse(request db.RongcloudRoundtableCreateRequest) map[string]interface{} {
	return map[string]interface{}{
		"client_request_id": request.ClientRequestID,
		"recommendation_id": textStr(request.RecommendationID),
		"chatroom_id":       textStr(request.ChatroomID),
		"discussion_id":     textStr(request.DiscussionID),
		"status":            "ready",
	}
}

// ownedAndEligibleNodes 对齐 _owned_and_eligible_nodes。归属按融云好友边。
func (s *roundtableCreationService) ownedAndEligibleNodes(ctx context.Context, userID string, host roundtableHostConfig) (map[string]bool, map[string]db.RongcloudNode) {
	owned, eligible, _ := s.ownedAndEligibleNodesWithStats(ctx, userID, host)
	return owned, eligible
}

// nodePresenceStats 记录一次候选解析里「在线探测」那一段的观测值。
//
// 存在的理由只有一个：成功路径过去完全不打日志（只有失败打），一次 20 秒的
// 推荐事后无法判断时间花在 presence、broker 往返还是落库上。stats 由候选解析
// 一路带到 recommendForSetupBatch 的成功日志里，和总耗时、角色数打在同一行。
type nodePresenceStats struct {
	// nodes 是实际发起在线探测的设备数（已跳过 node_id 为空、能力不全和 host 自己）。
	nodes int
	// online 是探测结果为在线的设备数。
	online int
	// duration 是整段并发探测的墙钟耗时。
	duration time.Duration
}

// nodePresenceQueryConcurrency 限制一轮候选解析里同时在飞的 presence 请求数。
//
// 候选上限是 8 台（RecommendRolesMaxRoles），正常永远打不满；设一个上限是为了
// 兜住「一个用户名下几十台设备」的极端情况 —— 几十个并发打到融云
// /user/checkOnline.json 会被限流，反而比串行更慢。
const nodePresenceQueryConcurrency = 8

// ownedAndEligibleNodesWithStats 是 ownedAndEligibleNodes 的观测版：
// 除了归属表和可用表，还回一段 presence 耗时统计。
//
// 三件事按「纯内存判断 → 并发探测 → 顺序落表」拆开：
//  1. 归属（融云好友边）来自 nodeOwner，一次查询；
//  2. 能力位、host 排除都是内存判断，先做完，**只对真的还需要探测的设备**发
//     presence 请求（原始实现是「先探测再判能力」，host 自己和能力不全的设备也
//     白问一次）；
//  3. presence 探测并发执行，结果写进与设备列表等长的切片、按索引定位 ——
//     **顺序天然稳定**，候选顺序不会因为并发而随机化（roleCandidateNodes 依赖
//     这个顺序来做「没给 node_ids 时排序截断」）。
func (s *roundtableCreationService) ownedAndEligibleNodesWithStats(ctx context.Context, userID string, host roundtableHostConfig) (map[string]bool, map[string]db.RongcloudNode, nodePresenceStats) {
	owned := map[string]bool{}
	eligible := map[string]db.RongcloudNode{}
	var stats nodePresenceStats
	if s.nodeOwner == nil {
		return owned, eligible, stats
	}
	nodes, err := s.nodeOwner(ctx, userID)
	if err != nil {
		return owned, eligible, stats
	}
	probe := make([]db.RongcloudNode, 0, len(nodes))
	for _, node := range nodes {
		if node.NodeID == "" {
			continue
		}
		owned[node.NodeID] = true
		// 在线判定走融云 presence（见 node_presence.go），不能读 deploy_status：
		// 那列在 Go 侧无人写入，恒为 offline，会让可选设备永远为空。
		if len(missingCapabilities(node.Capabilities, roundtableRequiredRoleCaps)) != 0 {
			continue
		}
		if node.NodeID == host.nodeID {
			continue
		}
		probe = append(probe, node)
	}
	online := make([]bool, len(probe))
	startedAt := time.Now()
	var wg sync.WaitGroup
	sem := make(chan struct{}, nodePresenceQueryConcurrency)
	for index := range probe {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			// 信号量放在 goroutine 里而不是发射前：发射侧阻塞会让整个循环变成
			// 半串行（一次只能起 8 个），这里让 wg 统一等全部完成。
			sem <- struct{}{}
			defer func() { <-sem }()
			online[index] = nodeIsOnlineWithRoute(ctx, s.client, s.routeFor, probe[index])
		}(index)
	}
	wg.Wait()
	stats.duration = time.Since(startedAt)
	stats.nodes = len(probe)
	for index, node := range probe {
		if !online[index] {
			continue
		}
		stats.online++
		eligible[node.NodeID] = node
	}
	return owned, eligible, stats
}

// roleCandidateNodes 解析本轮角色推荐的候选设备，对齐 Python
// _handle_discussion_recommendRoles 的两句话：
//
//	devices = eligible(requester) ∩ requested_node_ids
//	max_roles = min(8, len(devices))
//
// 候选集同时也是角色分配的设备池：C 端（RoundtableSetupDialog / uniapp flow.js）
// 在拿到推荐后硬校验「角色数 ≤ min(8, 所选设备数)」「每个角色的 node_id 互不相同
// 且都在所选设备内」，所以角色数上限必须由候选数推出，而不是某个固定默认值 ——
// 固定 3 会让「运营提示词要求 4-6 个角色」的部署必然产出超量角色而整份被否。
//
// 与 Python 的一处有意差别：Python 的候选集不过滤在线（只过滤 enabled /
// system_reserved / 能力位），在线性只在下发模型目录时用到。Go 侧没有服务端模型
// 目录，于是直接复用创建阶段那套 eligible（在线 + 能力齐备 + 非 host），好处是
// 推荐出来的角色一定能通过 create 的校验，不会「推荐成功、创建必失败」。
func roleCandidateNodes(eligible map[string]db.RongcloudNode, requested []string, requestedGiven bool) ([]string, string) {
	if requestedGiven {
		out := make([]string, 0, len(requested))
		seen := make(map[string]bool, len(requested))
		for _, nodeID := range requested {
			if seen[nodeID] {
				continue
			}
			seen[nodeID] = true
			if _, ok := eligible[nodeID]; !ok {
				continue
			}
			out = append(out, nodeID)
			if len(out) >= RecommendRolesMaxRoles {
				break
			}
		}
		if len(out) == 0 {
			return nil, codeNoEligibleUserDevices
		}
		return out, ""
	}
	ids := make([]string, 0, len(eligible))
	for nodeID := range eligible {
		ids = append(ids, nodeID)
	}
	if len(ids) == 0 {
		return nil, codeNoEligibleUserDevices
	}
	// 没给 node_ids 时集合来自 map，必须排序：同一份配置两次调用要给出同一份推荐。
	sort.Strings(ids)
	if len(ids) > RecommendRolesMaxRoles {
		ids = ids[:RecommendRolesMaxRoles]
	}
	return ids, ""
}

// roleCandidateNodesFor 取候选设备的运行时封装（查归属 + 在线判定 + 权限闸门）。
//
// 权限闸门放在**候选池**这一层，而不是只在 confirm 拦：写进推荐卡的角色必须是
// 用户真能确认的。只拦 confirm 的后果是「推荐成功 → 点开始 → 整单 400」，用户
// 只会一路重试，且界面上没有任何东西显示哪台设备有问题。
//
// 闸门剔空之后还必须说清「为什么空」：候选池有两种空法 —— 设备都不在线，或者
// 有设备但主人关了讨论组权限。两者的下一步动作完全相反（去启动设备 vs 去让
// 主人开开关），过去都折进 NO_ELIGIBLE_USER_DEVICES 的「没有可用的在线设备」，
// 于是一个明明在线、只是没权限的 agent 会把用户引去反复重启设备。
func (s *roundtableCreationService) roleCandidateNodesFor(ctx context.Context, userID string, host roundtableHostConfig, requested []string, requestedGiven bool) ([]string, string) {
	ids, code, _ := s.roleCandidateNodesForWithStats(ctx, userID, host, requested, requestedGiven)
	return ids, code
}

// roleCandidateNodesForWithStats 同 roleCandidateNodesFor，额外回一段 presence
// 耗时统计，给推荐成功日志用（见 recommendForSetupBatch）。
func (s *roundtableCreationService) roleCandidateNodesForWithStats(ctx context.Context, userID string, host roundtableHostConfig, requested []string, requestedGiven bool) ([]string, string, nodePresenceStats) {
	_, eligible, stats := s.ownedAndEligibleNodesWithStats(ctx, userID, host)
	allowed, blocked := filterDiscussionJoinNodes(eligible, userID)
	ids, code := roleCandidateNodes(allowed, requested, requestedGiven)
	if code == codeNoEligibleUserDevices && permissionExplainsEmpty(eligible, blocked, requested, requestedGiven) {
		return nil, codeNoPermittedUserDevices, stats
	}
	return ids, code, stats
}

// roleCandidateNodesObservation 是形态 A（前端不传 node_ids）专用的观测口径：
// 角色池形态下候选探测不是致命条件（角色不绑设备），但成功/失败日志仍要带
// presence 观测值（节点数 / 在线数 / 耗时），否则「推荐慢」没有锚点。它永远
// 不返回失败码 —— 调用方拿到零值也照常继续。
func (s *roundtableCreationService) roleCandidateNodesObservation(ctx context.Context, userID string, host roundtableHostConfig) nodePresenceStats {
	_, _, stats := s.ownedAndEligibleNodesWithStats(ctx, userID, host)
	return stats
}

// 候选池为空的两种原因码。字面量集中在这里，避免同一串在三处拼错。
const (
	codeNoEligibleUserDevices  = "NO_ELIGIBLE_USER_DEVICES"
	codeNoPermittedUserDevices = "NO_PERMITTED_USER_DEVICES"
)

// permissionExplainsEmpty 判断「候选池空」是不是权限造成的。
//
// 只在 roleCandidateNodes 已经返回「没有可用设备」之后调用，所以这里只需回答
// 一个问题：被闸门拦下的那批，是否**就是**本该被考虑的每一个候选。
//
//   - 前端给了 node_ids（选 agent / 续推）：只看交集的判定，交集里只要有一台
//     没被拦，空集就另有原因（那台是离线/能力不足），仍按「没有在线设备」报；
//     交集为空说明这些设备连 eligible 都没进，也与权限无关。
//   - 前端没给 node_ids（首推，服务端自选）：eligible 全被拦才算权限问题。
//
// 两处都要求 blocked 非空：没有拦过任何一台就不可能怪到权限头上。
func permissionExplainsEmpty(eligible, blocked map[string]db.RongcloudNode, requested []string, requestedGiven bool) bool {
	if len(blocked) == 0 {
		return false
	}
	if requestedGiven {
		sawEligible := false
		for _, nodeID := range requested {
			if _, ok := eligible[nodeID]; !ok {
				continue
			}
			sawEligible = true
			if _, denied := blocked[nodeID]; !denied {
				return false
			}
		}
		return sawEligible
	}
	return len(eligible) > 0 && len(blocked) == len(eligible)
}

// ensureChatroom 对齐 _ensure_chatroom：融云侧建房 + DB 行 + owner/host 成员行。
func (s *roundtableCreationService) ensureChatroom(ctx context.Context, request db.RongcloudRoundtableCreateRequest, chatroomID string, canonical roundtableCanonical, validated roundtableValidated, userID string) *RoundtableError {
	if s.client != nil {
		if err := s.client.createChatroom(ctx, chatroomID); err != nil {
			return roundtableErr("CREATE_ROUNDTABLE_RECOVERABLE")
		}
	}
	ownerMirror, err := s.queries.GetRongCloudUserByRongCloudID(ctx, userID)
	if err != nil {
		return roundtableErr("CREATE_ROUNDTABLE_RECOVERABLE")
	}
	hostNode, err := s.queries.GetRongCloudNodeByNodeID(ctx, validated.host.nodeID)
	if err != nil {
		return roundtableErr("CREATE_ROUNDTABLE_RECOVERABLE")
	}
	maxRounds := int32(0)
	if canonical.MaxRounds != nil {
		maxRounds = int32(*canonical.MaxRounds)
	}
	room, err := s.queries.CreateRongCloudChatroom(ctx, db.CreateRongCloudChatroomParams{
		WorkspaceID:         ownerMirror.WorkspaceID,
		RongcloudChatroomID: chatroomID,
		OwnerUserID:         ownerMirror.ID,
		HostNodeID:          hostNode.ID,
		MaxRounds:           maxRounds,
		ConversationKind:    pgtype.Text{String: "discussion", Valid: true},
		Config:              []byte("{}"),
		Status:              "active",
		Name:                canonical.ChatroomName,
		// 融云聊天室 API 没有头像字段，讨论组头像纯本地数据；不写就会恒为空串，
		// 各端只能各显各的兜底图。按类型落「圆桌三席」，与群聊 / 聊天室区分开。
		PortraitUri: GroupPortraitURI(GroupPortraitKindDiscussion),
	})
	if err != nil {
		// 重复到达（chatroom 行已存在）→ 幂等继续；融云侧房间无需重建。
		if existing, gErr := s.queries.GetRongCloudChatroomViewByRongCloudID(ctx, chatroomID); gErr == nil && existing.ID.Valid {
			room = db.RongcloudChatroom{ID: existing.ID, WorkspaceID: existing.WorkspaceID}
		} else {
			if s.client != nil {
				_ = s.client.destroyChatroom(ctx, chatroomID)
			}
			return roundtableErr("CREATE_ROUNDTABLE_RECOVERABLE")
		}
	}
	nickname := ownerMirror.Name.String
	if !ownerMirror.Name.Valid || nickname == "" {
		nickname = userID
	}
	_, _ = s.queries.UpsertRongCloudChatroomMemberByMemberID(ctx, db.UpsertRongCloudChatroomMemberByMemberIDParams{
		ChatroomID:   room.ID,
		MemberType:   "user",
		Capabilities: []byte("[]"),
		Enabled:      true,
		MemberID:     pgtype.Text{String: userID, Valid: true},
		Nickname:     nickname,
		// 所有者头像取镜像行的实际值，空则统一默认图（成员列表直接读这一列）。
		PortraitUri: DefaultPortraitIfEmpty(ownerMirror.PortraitUri.String),
	})
	hostCapsJSON, _ := json.Marshal(roundtableRequiredHostCaps)
	_, _ = s.queries.UpsertRongCloudChatroomMemberByMemberID(ctx, db.UpsertRongCloudChatroomMemberByMemberIDParams{
		ChatroomID:       room.ID,
		MemberType:       "ai",
		NodeID:           hostNode.ID,
		Capabilities:     hostCapsJSON,
		Enabled:          true,
		MemberID:         pgtype.Text{String: validated.host.aiUserID, Valid: true},
		Nickname:         validated.host.displayName,
		RoleName:         pgtype.Text{String: roundtableHostRoleName, Valid: true},
		RoleInstructions: pgtype.Text{String: roundtableHostInstructions, Valid: true},
		PortraitUri:      s.memberPortraitFor(ctx, validated.host.aiUserID),
	})
	return nil
}

// memberPortraitFor 取成员的融云头像（设备/账号真实头像，形如
// agent-avatars/<kind>-256.png），查不到或为空时回退统一默认图。
//
// 历史行为是把每个讨论成员头像写死成 DefaultUserPortrait()，导致成员表的
// portrait_uri 全是一张默认图；前端 ChatAvatar 判为默认图后丢弃，只能按 kind
// 出品牌图，而角色板补齐路径又把 kind 写死 opencode —— 整墙成员便都成了同一
// 枚黑色 opencode 图标。写入真实头像后，成员表与融云用户表一致，各端都能拿到
// 正确头像。查询失败只回退默认图，不阻断建组主流程。
func (s *roundtableCreationService) memberPortraitFor(ctx context.Context, rongcloudUserID string) string {
	if s == nil || s.queries == nil || rongcloudUserID == "" {
		return DefaultUserPortrait()
	}
	user, err := s.queries.GetRongCloudUserByRongCloudID(ctx, rongcloudUserID)
	if err != nil {
		return DefaultUserPortrait()
	}
	return DefaultPortraitIfEmpty(user.PortraitUri.String)
}

// ensureMembers 对齐 _ensure_members：把推荐的角色落成 AI 成员行。
func (s *roundtableCreationService) ensureMembers(ctx context.Context, chatroomID string, canonical roundtableCanonical, validated roundtableValidated) *RoundtableError {
	room, err := s.queries.GetRongCloudChatroomViewByRongCloudID(ctx, chatroomID)
	if err != nil {
		return roundtableErr("CREATE_ROUNDTABLE_RECOVERABLE")
	}
	memberCapsJSON, _ := json.Marshal(roundtableRequiredRoleCaps)
	for _, role := range canonical.Roles {
		node, ok := validated.nodes[role.NodeID]
		if !ok {
			return roundtableRoleErr("ROLE_DEVICE_UNAVAILABLE", role.SpeakingOrder)
		}
		var model pgtype.Text
		if role.Model != nil && *role.Model != "" {
			model = pgtype.Text{String: *role.Model, Valid: true}
		}
		_, err := s.queries.UpsertRongCloudChatroomMemberByMemberID(ctx, db.UpsertRongCloudChatroomMemberByMemberIDParams{
			ChatroomID:       room.ID,
			MemberType:       "ai",
			MemberID:         pgtype.Text{String: node.RongcloudUserID, Valid: true},
			NodeID:           node.ID,
			Nickname:         role.RoleName,
			RoleName:         pgtype.Text{String: role.RoleName, Valid: true},
			RoleInstructions: pgtype.Text{String: role.RolePrompt, Valid: true},
			Capabilities:     memberCapsJSON,
			Enabled:          true,
			DiscussionModel:  model,
			SpeakingOrder:    pgtype.Int4{Int32: int32(role.SpeakingOrder), Valid: true},
			PortraitUri:      s.memberPortraitFor(ctx, node.RongcloudUserID),
		})
		if err != nil {
			return roundtableErr("CREATE_ROUNDTABLE_RECOVERABLE")
		}
	}
	return nil
}

// ensureDiscussion 对齐 _ensure_started：落讨论实例（幂等 by discussion_id）。
// initialStatus 允许引导式链路落 configuring（draft 语义）；旧五阶段链路恒传
// planning，行为与改造前逐字一致。
func (s *roundtableCreationService) ensureDiscussion(ctx context.Context, request db.RongcloudRoundtableCreateRequest, chatroomID, discussionID string, canonical roundtableCanonical, validated roundtableValidated, userID string, initialStatus string) (string, *RoundtableError) {
	if initialStatus != DiscussionStatusConfiguring {
		initialStatus = DiscussionStatusPlanning
	}
	// 引导式链路的断点从 topic 起步；旧链路恒为空（列默认语义）。
	setupStep := ""
	if initialStatus == DiscussionStatusConfiguring {
		setupStep = setupStepTopic
	}
	room, err := s.queries.GetRongCloudChatroomViewByRongCloudID(ctx, chatroomID)
	if err != nil {
		return "", roundtableErr("CREATE_ROUNDTABLE_RECOVERABLE")
	}
	if existing, err := s.queries.GetRongCloudDiscussion(ctx, discussionID); err == nil {
		if existing.ChatroomID != chatroomID || existing.CreatedBy != userID {
			return "", roundtableErr("CREATE_ROUNDTABLE_RECOVERABLE")
		}
		return discussionID, nil
	}
	roles := map[string]interface{}{}
	// 成员级模型：这是「引导式确认创建」路径，历史上**不写 model**，设备端于是
	// 回落到各自的默认模型 —— 而各设备的默认模型互不相同（有的还是
	// opencode/big-pickle 这类免费小模型），同一场讨论里角色快慢不一，运营在成员
	// 设置里配的模型等于没配（2026-11-24 线上：25 场活跃讨论的角色板 110 个条目
	// 全无 model 键）。这里按成员表补齐，口径与 roundtableRoleEntryFromMember 一致：
	// 讨论模型优先，没有才退回节点级 model，都空则不写键（保持与改造前逐字节一致）。
	modelByAiUser := map[string]string{}
	if memberRows, err := s.queries.ListRongCloudChatroomMembersWithNode(ctx, room.ID); err == nil {
		for _, row := range memberRows {
			if row.MemberType != "ai" || !row.NodeRcUserID.Valid || row.NodeRcUserID.String == "" {
				continue
			}
			model := row.DiscussionModel.String
			if !row.DiscussionModel.Valid || model == "" {
				model = row.Model.String
			}
			if model != "" {
				modelByAiUser[row.NodeRcUserID.String] = model
			}
		}
	}
	for _, role := range canonical.Roles {
		node := validated.nodes[role.NodeID]
		entry := map[string]interface{}{
			"memberId":         node.RongcloudUserID,
			"nodeId":           role.NodeID,
			"nickname":         role.RoleName,
			"portraitUri":      "",
			"roleName":         role.RoleName,
			"roleInstructions": role.RolePrompt,
			"capabilities":     roundtableRequiredRoleCaps,
			"isHost":           false,
			// speakingOrder 是 v3 轮次引擎（P7）的派发顺序来源：interactiveRoles
			// 按它排序依次点名。缺了它所有角色会归到 0 号位，发言顺序退化成
			// map 遍历顺序（不确定）。legacy_capped 不读它，但两模式共用同一份
			// 快照，所以这里无条件写入。
			"speakingOrder": role.SpeakingOrder,
		}
		if model := modelByAiUser[node.RongcloudUserID]; model != "" {
			entry["model"] = model
		}
		roles[node.RongcloudUserID] = entry
	}
	// host 条目（含 model）与 host_config_snapshot 由同一个函数唯一地拼装，
	// 三个写入点共用 —— 见 roundtableHostSnapshots 的注释。
	roleJSON, hostSnapshot := roundtableHostSnapshots(validated.host, roles)
	var maxRounds pgtype.Int4
	if canonical.MaxRounds != nil {
		maxRounds = pgtype.Int4{Int32: int32(*canonical.MaxRounds), Valid: true}
	}
	_, err = s.queries.CreateRongCloudDiscussion(ctx, db.CreateRongCloudDiscussionParams{
		DiscussionID:       discussionID,
		ChatroomID:         chatroomID,
		WorkspaceID:        room.WorkspaceID,
		CreatedBy:          userID,
		Topic:              canonical.Topic,
		Goal:               canonical.Goal,
		MaxRounds:          maxRounds,
		Mode:               "roundtable",
		Status:             initialStatus,
		RoleSnapshot:       roleJSON,
		HostConfigSnapshot: hostSnapshot,
		RecommendationID:   textOrNull(canonical.RecommendationID),
		ClientRequestID:    textOrNull(canonical.ClientRequestID),
		RoundPolicy:        canonical.RoundPolicy,
		SetupStep:          setupStep,
	})
	if err != nil {
		// 并发/重放：行已存在 → 幂等接受。
		if _, gErr := s.queries.GetRongCloudDiscussion(ctx, discussionID); gErr == nil {
			return discussionID, nil
		}
		return "", roundtableErr("CREATE_ROUNDTABLE_RECOVERABLE")
	}
	return discussionID, nil
}

// recordError 对齐 record_error：错误落表 + 返回公共错误码。
// P5 阶段做最小实现（错误码直接透传）；完整恢复由 P6 的 outbox worker 接管。
func (s *roundtableCreationService) recordError(ctx context.Context, userID, clientRequestID string, request db.RongcloudRoundtableCreateRequest, cause *RoundtableError, chatroomID, discussionID string) *RoundtableError {
	return cause
}
