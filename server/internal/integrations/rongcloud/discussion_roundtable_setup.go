package rongcloud

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/quota"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"golang.org/x/text/unicode/norm"
)

// 讨论组引导式创建（configuring 链路）的六个 action。
//
// 与旧五阶段 createRoundtable 并行存在、互不改写（uniapp 仍走旧链路）：
//   createRoundtableShell   空组直建：配额 Check → 建房 → 讨论行(configuring, step=topic)
//   submitSetupTopic        S1 提交议题：先 200 {accepted:true}，异步跑角色推荐
//   requestRoleRecommend    S2 换一批/重试：同样先 200，异步重跑推荐
//   confirmRoundtableSetup  S3 确认开始：ensureMembers + CAS configuring→planning + v3 开局
//   resumeSetup             断点续引：touch + 返回快照 + 重播当前步骤 prompt（不落新行）
//   touchSetup              心跳：仅刷新 last_interaction_at（GC 防误删）
//
// 所有状态推进都经 interactiveEmit（幂等键）落 v3 事件 + interactiveBroadcast 广播；
// 刷新/重进靠 REST 事件尾读重放恢复，服务端不持有内存态。

// setup 步骤与事件幂等键前缀（与 web 投影侧共用同一份字面量契约）。
const (
	setupStepTopic   = "topic"
	setupStepRoles   = "roles"
	setupStepConfirm = "confirm"

	setupEventPrompt          = "setup_prompt"
	setupEventStepCompleted   = "setup_step_completed"
	setupEventRecommendFailed = "setup_recommend_failed"

	setupPromptIdemPrefix  = "setup-prompt:"
	setupDoneIdemPrefix    = "setup-done:"
	setupRecFailIdemPrefix = "setup-recfail:"
)

// recommendRoleCountCap 讨论组推荐角色数上限：产品口径 3-5 个角色，
// 下限天然受「一个 agent 只能演一个角色」约束（候选节点数）。
const recommendRoleCountCap = 5

// recommendRolesFallbackTimeoutSeconds 是「主持配置里没给超时」时等设备端推荐
// 结果的兜底秒数，与管理端默认值同口径（handler 侧
// clawAdminDiscussionHostTimeoutInit = 120）：一次完整的设备端 LLM 回合十几秒到
// 100s+，兜底值比产品要求的一次推荐耗时还短，等于必然报超时。只影响
// timeout_seconds 为 0/缺失的配置（正常路径用配置值）。
//
// recommendRoleWaitCapSeconds 是单次角色推荐的**服务端**等待上限（秒）。
// main 侧曾以 recommendWaitCapSeconds=20 收紧该上限，后按线上实测并入下述
// 60s 口径 —— 两条分支的语义在此合流。
//
// 线上现场：主持超时配成 120s，配置向导「已等待 104s 还没出现下一批」。推荐
// 和讨论轮次不是一类请求 —— 它只要一份几行的 JSON，不该共享「长回合」的额度。
//
// 但额度也不能压得太狠。2026-10-30 线上实测（设备端 1.3.15、人设已收成一句话、
// 每次只要 3 个角色）同一台机器的单轮耗时：5.8s / 15.2s / 16.6s / 25.9s /
// 37.0s / 48.2s。波动来自上游模型网关（同一模型两次能差 6 倍），不是输出量 ——
// 提示词收短并没有把这一段压下来。先前的 20s 会把这些**本来能成功**的回合全部
// 判死：设备端 48.2s 给出了 3 个角色，服务端 20s 时已经放弃并报了超时。
//
// 取 60s：覆盖实测最慢的 48s 并留余量。真正的死局不会拖到这里 —— 设备没收到
// 命令时设备端会在自己的 stale 判定里退出；模型返回空时实测 1s 内就回错。
const recommendRoleWaitCapSeconds = 60

const recommendRolesFallbackTimeoutSeconds = 120

// setupPromptPayload 是 setup_prompt 事件的 data 形状（v3 契约，见 web
// lib/discussion-v3.ts 的 eventData.setup_prompt）。
func setupPromptPayload(step, prompt string) map[string]interface{} {
	return map[string]interface{}{"step": step, "prompt": prompt}
}

// emitSetupPrompt 幂等落一条 setup_prompt 并广播。fresh=false 表示同键事件已存在
// （重放），调用方通常只关心错误。
func (rt *discussionRuntime) emitSetupPrompt(ctx context.Context, d DiscussionRecord, step string, payload map[string]interface{}, idemKey string) error {
	rec, fresh, err := rt.interactiveEmit(ctx, d, interactiveEvent{
		EventType: setupEventPrompt,
		ActorID:   "system",
		Payload:   payload,
		Key:       idemKey,
		StateVer:  d.Version,
	})
	if err != nil {
		return err
	}
	if fresh {
		rt.interactiveBroadcast(ctx, d, rec)
	}
	return nil
}

// findConfiguringSetup 按 chatroom 定位半成品讨论并校验操作者是创建者本人。
// 返回 db 行（带 setup_step）与仓库层记录（事件写入用）。
func (rt *discussionRuntime) findConfiguringSetup(ctx context.Context, chatroomID, actorRcID string) (db.RongcloudDiscussion, DiscussionRecord, *RoundtableError) {
	row, err := rt.queries.GetConfiguringRongCloudDiscussionByChatroom(ctx, chatroomID)
	if err != nil {
		return db.RongcloudDiscussion{}, DiscussionRecord{}, roundtableErr("ROUNDTABLE_CREATE_REQUEST_NOT_FOUND")
	}
	if row.CreatedBy != actorRcID {
		// 不区分不存在与无权（与旧链路 create request 的 403 同语义）。
		return db.RongcloudDiscussion{}, DiscussionRecord{}, roundtableErr("ROUNDTABLE_CREATE_REQUEST_NOT_FOUND")
	}
	d, err := rt.repo.Get(ctx, row.DiscussionID)
	if err != nil {
		return db.RongcloudDiscussion{}, DiscussionRecord{}, roundtableErr("CREATE_ROUNDTABLE_RECOVERABLE")
	}
	return row, d, nil
}

// touchSetup 刷新半成品交互时间（GC 防误删）。best-effort。
func (rt *discussionRuntime) touchSetup(ctx context.Context, discussionID string) {
	_, _ = rt.queries.TouchRongCloudDiscussionSetup(ctx, discussionID)
}

// quotaCheckResult 把配额校验翻译成 commandResult；放行返回 ok=false。
func (rt *discussionRuntime) quotaExceededResult(ctx context.Context, userID string, kind quota.Kind) (commandResult, bool) {
	if rt.quota == nil {
		return commandResult{}, false
	}
	if qErr := rt.quota.Check(ctx, userID, kind); qErr != nil {
		return commandResult{code: 429, message: quota.CodeQuotaExceeded, data: qErr.Data()}, true
	}
	return commandResult{}, false
}

// ---- createRoundtableShell ------------------------------------------------

// actionCreateRoundtableShell 空组直建：claim（确定性 id）→ 配额 Check →
// 融云建房 + DB 行 → 讨论行(configuring, step=topic) → emit setup_prompt(topic)。
// 幂等：同 (user, client_request_id) 重放返回既有半成品快照，不重复建房。
func (rt *discussionRuntime) actionCreateRoundtableShell(ctx context.Context, cmd CommandContent, actor discussionActor) commandResult {
	if rt.roundtable == nil || !rt.interactiveReady() {
		return errResult(503, "discussion runtime not available")
	}
	clientRequestID := paramTrim(cmd, "client_request_id", "clientRequestId")
	if clientRequestID == "" || !roundtableSafeID.MatchString(clientRequestID) {
		return errResult(400, "INVALID_ROUNDTABLE_REQUEST")
	}
	name := paramTrim(cmd, "name", "chatroom_name", "chatroomName")
	if name == "" {
		name = "讨论组"
	}
	if len(name) > 128 {
		return errResult(400, "INVALID_ROUNDTABLE_REQUEST")
	}

	chatroomID := roundtableNewChatroomID(actor.RcID, clientRequestID)
	discussionID := roundtableNewDiscussionID(chatroomID)

	// 幂等重放：讨论行已存在 → 直接回快照（建房/建讨论/首卡都已做过）。
	if existing, err := rt.queries.GetRongCloudDiscussion(ctx, discussionID); err == nil {
		if existing.CreatedBy != actor.RcID {
			return errResult(409, "CREATE_ROUNDTABLE_CONFLICT")
		}
		return okResult(map[string]interface{}{
			"chatroom_id": chatroomID, "discussion_id": discussionID, "status": existing.Status,
		})
	}

	// 配额硬校验（超限：429 QUOTA_EXCEEDED{kind,limit,used}）。
	if result, blocked := rt.quotaExceededResult(ctx, actor.RcID, quota.KindDiscussion); blocked {
		return result
	}

	// 主持节点必须在场：房间要挂 host 成员，后续推荐也走它。
	host, hostErr := rt.roundtable.resolveHost(ctx)
	if hostErr != "" {
		return errResult(503, hostErr)
	}

	// 复用五阶段编排的 ensure 阶段：canonical 不带角色（确认时才定），
	// validated 只需要 host（ensureChatroom 不读 nodes）。
	canonical := roundtableCanonical{
		ClientRequestID: clientRequestID,
		ChatroomName:    name,
		RoundPolicy:     RoundPolicyUserConfirmed,
	}
	validated := roundtableValidated{host: host, nodes: map[string]db.RongcloudNode{}}
	s := rt.roundtable
	if cerr := s.ensureChatroom(ctx, db.RongcloudRoundtableCreateRequest{}, chatroomID, canonical, validated, actor.RcID); cerr != nil {
		return roundtableErrorResult(cerr)
	}
	if _, cerr := s.ensureDiscussion(ctx, db.RongcloudRoundtableCreateRequest{}, chatroomID, discussionID, canonical, validated, actor.RcID, DiscussionStatusConfiguring); cerr != nil {
		return roundtableErrorResult(cerr)
	}

	d, err := rt.repo.Get(ctx, discussionID)
	if err != nil {
		return errResult(500, "CREATE_ROUNDTABLE_RECOVERABLE")
	}
	// S1 欢迎卡：引导的第一步（议题输入）。幂等键保证重放只落一条。
	if err := rt.emitSetupPrompt(ctx, d, setupStepTopic,
		setupPromptPayload(setupStepTopic, "讨论组已创建。请输入本次讨论的议题："),
		setupPromptIdemPrefix+setupStepTopic+":"+discussionID); err != nil {
		rt.logger.Warn("discussion: setup_prompt(topic) emit failed", "discussionId", discussionID, "error", err)
	}
	return okResult(map[string]interface{}{
		"chatroom_id": chatroomID, "discussion_id": discussionID, "status": DiscussionStatusConfiguring,
	})
}

// ---- submitSetupTopic -----------------------------------------------------

// actionSubmitSetupTopic S1 提交议题：CAS 写 topic 并把断点推到 roles，立即回
// {accepted:true}，角色推荐在后台异步跑完后以 setup_prompt(roles) 事件广播
// （推荐经 broker 往返设备可达 60s，不能卡在命令回调里）。
func (rt *discussionRuntime) actionSubmitSetupTopic(ctx context.Context, cmd CommandContent, actor discussionActor) commandResult {
	if rt.roundtable == nil || !rt.interactiveReady() {
		return errResult(503, "discussion runtime not available")
	}
	chatroomID := paramTrim(cmd, "chatroom_id", "chatroomId")
	topic := paramTrim(cmd, "topic")
	goal := paramTrim(cmd, "goal")
	if chatroomID == "" || topic == "" || len(topic) > 4000 || len(goal) > 8000 {
		return errResult(400, "INVALID_ROUNDTABLE_REQUEST")
	}
	row, _, rErr := rt.findConfiguringSetup(ctx, chatroomID, actor.RcID)
	if rErr != nil {
		return roundtableErrorResult(rErr)
	}
	_, err := rt.queries.SubmitRongCloudDiscussionSetupTopic(ctx, db.SubmitRongCloudDiscussionSetupTopicParams{
		DiscussionID: row.DiscussionID,
		Topic:        topic,
		Goal:         goal,
	})
	if err != nil {
		// CAS 未命中：不是「步骤已经走过 roles」—— WHERE 里**包含** 'roles'，允许从
		// roles 步重提议题（用户在 S2 回上一步改议题，是合法且常用的流程）。真正能
		// 让它未命中的只有「这个半成品已经不是 configuring 了」（被确认开始、被 GC
		// 回收）以及断点既非 topic 也非 roles（当前链路不会出现，纯防御）。
		//
		// 同 topic 的重复提交按幂等成功接受；其它回 409 让前端重同步。
		if row.SetupStep == setupStepRoles && row.Topic == topic {
			// 幂等重放也补一次名字：上一次可能在改名那步之前就断了。
			rt.nameDiscussionGroupAsync(ctx, chatroomID, topic)
			return okResult(map[string]interface{}{"accepted": true})
		}
		return errResult(409, "DISCUSSION_SETUP_STEP_CONFLICT")
	}
	rt.touchSetup(ctx, row.DiscussionID)
	// 有了议题才有名字：建房（createRoundtableShell）时还什么都不知道，只能先落
	// 占位「讨论组」，于是会话列表整排同名、根本分不出哪个是哪个。
	// 先用议题截断名兜底（会话列表立刻可读），再异步让主持 AI 总结一句更短的
	// 标题覆盖它 —— AI 往返慢且可能失败，绝不能卡在建组回调里。
	rt.nameDiscussionGroupAsync(ctx, chatroomID, topic)
	// 异步推荐：detached context（命令回调结束不取消后台管线）。attempt 取
	// 「已发出的 roles 卡数 + 1」，与换一批同一口径 —— 用户在 S2 回上一步改题
	// 重提时，新推荐卡的幂等键才不会撞上旧卡（撞键会被当重放丢弃，前端永远
	// 等不到新角色）。
	attempt := rt.setupRecommendAttempt(ctx, row.DiscussionID) + 1
	// 首推也占同一把在途闸门：S1 的批次还在跑时，用户在 S2 点「换一批 / 重试」会被
	// actionRequestRoleRecommend 挡住，不会叠第二批设备端回合。
	//
	// 「占不到门」是**真能走到的**，不是死分支：CAS 的 WHERE 允许从 'roles' 步重提，
	// 所以在途期间再提交一次议题照样 UPDATE 成功、照样落在这里。既然走到了，就得
	// 区分「议题没变」和「议题变了」：
	//   - 没变：同一次提交又发了一遍（刷新页面丢掉 pending、多端同时提交），按幂等
	//     成功回 {accepted:true}，前端继续等那批正在跑的结果，语义完全正确；
	//   - 变了：用户以为新议题已经生效，但**在跑的这批是按旧议题产出的**。什么都不
	//     说的话，前端会照常进等待态、最后上屏一批和新议题不相干的角色，而回包看
	//     上去一切正常 —— 这就是必须显式回包的原因。
	//
	// 判据用「提交前」那一行的 topic（row.Topic），它正是在跑这批所用的议题；
	// row.Topic 为空说明此前根本没定过议题，在跑的只可能是同议题的并发提交，
	// 这种情况宁可当幂等也不算「变了」，避免误报。
	if !rt.dispatchSetupRecommend(row.DiscussionID, attempt, setupRecommendRequest{}) {
		if row.Topic != "" && row.Topic != topic {
			if rt.logger != nil {
				rt.logger.Info("discussion: 议题在推荐在途期间被改，本批仍按旧议题产出，新议题等下一批",
					"discussionId", row.DiscussionID,
					"runningTopic", row.Topic, "submittedTopic", topic, "attempt", attempt)
			}
			// 单独一个 code，不复用 ROLE_RECOMMEND_IN_PROGRESS：那个是「这次没生效，
			// 等就行」，这个还额外意味着「等到的结果也不是新议题的」。
			return okResult(map[string]interface{}{
				"accepted":        true,
				"already_running": true,
				"code":            setupTopicChangedWhileRecommendingCode,
			})
		}
		if rt.logger != nil {
			rt.logger.Info("discussion: setup 首推已在途，同议题重提，按幂等接受不再派发",
				"discussionId", row.DiscussionID, "attempt", attempt)
		}
	}
	return okResult(map[string]interface{}{"accepted": true})
}

// ---- 讨论组名字：建房时只能占位，拿到议题后补 ----------------------------

// 占位名 = 建房时唯一能落的值（createRoundtableShell 的默认 name）。这些名字出现在
// 会话/聊天室列表里是纯噪音：一排「讨论组」，用户认不出哪个对应哪场讨论。
var discussionGroupPlaceholderNames = map[string]bool{
	"": true, "讨论组": true, "聊天室": true, "未命名讨论": true,
}

// discussionGroupNameFromTopic 由议题派生组名，沿用旧链路的既有约定
// 「议题前缀 + 讨论组」（线上的历史房间全是这个形态，改名不能改成另一种长相）。
//
// 只取首行、折叠空白，再按 **rune**（不是字节）截 24 字：能从分句处断开就断在
// 分句处（「如何让ai自主开发小游戏，并发布到对应平台，不需要…」截成「…对应平台」
// 读得通），断不开才硬截，然后削掉结尾标点 —— 列表一行放不下整段议题。
func discussionGroupNameFromTopic(topic string) string {
	line := strings.TrimSpace(strings.SplitN(topic, "\n", 2)[0])
	line = strings.Join(strings.Fields(line), " ")
	if line == "" {
		return ""
	}
	const maxPrefix = 24
	prefix := line
	if runes := []rune(prefix); len(runes) > maxPrefix {
		pool := string(runes[:maxPrefix])
		// 优先在分句处断：留太短的片段（< 8 字）没有信息量，不如硬截。
		if idx := strings.LastIndexAny(pool, "，。！？；：、,.;!?: "); idx >= 0 {
			if head := pool[:idx]; len([]rune(head)) >= 8 {
				pool = head
			}
		}
		prefix = pool
	}
	name := strings.TrimRight(strings.TrimSpace(prefix), "，。！？、；：,.!?;: ")
	if name == "" {
		return ""
	}
	if strings.HasSuffix(name, "讨论组") {
		return name
	}
	return name + "讨论组"
}

// nameDiscussionGroupFromTopic 把会话名从占位替换成「议题前缀 + 讨论组」。
//
// 只在名字仍是占位时改：用户自己起过名（旧创建链路 / 后台改名）一律不覆盖。
// 改名失败只记日志 —— 名字是锦上添花，不能让它把建组主流程带崩（此刻讨论行已经
// CAS 成功，回错误会让前端以为议题没提交、反复重试）。
func (rt *discussionRuntime) nameDiscussionGroupFromTopic(ctx context.Context, chatroomID, topic string) {
	rt.writeDiscussionGroupName(ctx, chatroomID, discussionGroupNameFromTopic(topic))
}

// writeDiscussionGroupName 把会话名从占位替换成 name。只在名字仍是占位时改：
// 用户自己起过名（旧创建链路 / 后台改名 / AI 标题已写入）一律不覆盖。
// 改名失败只记日志 —— 名字是锦上添花，不能把建组主流程带崩。
//
// AI 标题写入也走这里，靠「占位名闸门」保证截断名 → AI 名的覆盖顺序天然成立：
// 截断名先写入后名字已非占位，AI 名到达时会被闸门挡掉 —— 所以 AI 写入必须先
// 用一个特殊放行参数绕过闸门（见 nameDiscussionGroupAsync 里的 force 分支）。
func (rt *discussionRuntime) writeDiscussionGroupName(ctx context.Context, chatroomID, name string) {
	if rt == nil || rt.queries == nil || chatroomID == "" || strings.TrimSpace(name) == "" {
		return
	}
	view, err := rt.queries.GetActiveRongCloudChatroomViewByRongCloudID(ctx, chatroomID)
	if err != nil {
		return
	}
	current := strings.TrimSpace(view.Name)
	if !discussionGroupPlaceholderNames[current] {
		return
	}
	if name == current {
		return
	}
	// 复用现有 profile 更新：需要把头像/轮数原值带回去（该 UPDATE 是整行写）。
	if _, err := rt.queries.UpdateRongCloudChatroomProfileByRongCloudID(ctx, db.UpdateRongCloudChatroomProfileByRongCloudIDParams{
		RongcloudChatroomID: chatroomID,
		Name:                name,
		PortraitUri:         view.PortraitUri,
		MaxRounds:           view.MaxRounds,
	}); err != nil {
		if rt.logger != nil {
			rt.logger.Warn("discussion: rename chatroom failed",
				"chatroomId", chatroomID, "name", name, "error", err)
		}
	}
}

// forceWriteDiscussionGroupName 覆盖写入 AI 标题：仅当当前名字是「议题截断名」
// 或占位名时才写，避免覆盖用户手改的名字。用当前讨论的议题重建截断名做比对。
func (rt *discussionRuntime) forceWriteDiscussionGroupName(ctx context.Context, chatroomID, topic, aiTitle string) {
	if rt == nil || rt.queries == nil || chatroomID == "" {
		return
	}
	title := normalizeDiscussionTitle(aiTitle)
	if title == "" {
		return
	}
	view, err := rt.queries.GetActiveRongCloudChatroomViewByRongCloudID(ctx, chatroomID)
	if err != nil {
		return
	}
	current := strings.TrimSpace(view.Name)
	truncated := discussionGroupNameFromTopic(topic)
	// 只在名字仍是占位或「我们刚写下的截断名」时覆盖；用户/后台改过的名字不动。
	if !discussionGroupPlaceholderNames[current] && current != truncated {
		return
	}
	if _, err := rt.queries.UpdateRongCloudChatroomProfileByRongCloudID(ctx, db.UpdateRongCloudChatroomProfileByRongCloudIDParams{
		RongcloudChatroomID: chatroomID,
		Name:                title,
		PortraitUri:         view.PortraitUri,
		MaxRounds:           view.MaxRounds,
	}); err != nil {
		if rt.logger != nil {
			rt.logger.Warn("discussion: ai title rename failed",
				"chatroomId", chatroomID, "title", title, "error", err)
		}
	}
}

// nameDiscussionGroupAsync 先落议题截断名兜底，再异步让主持 AI 把议题总结成
// 一句 ≤10 字标题覆盖它。AI 往返慢（十几秒）且可能失败，全部在 detached
// goroutine 里完成，建组回调立即返回，成功覆盖、失败静默保留截断名。
func (rt *discussionRuntime) nameDiscussionGroupAsync(ctx context.Context, chatroomID, topic string) {
	// 1) 兜底：立即给一个可读的名字。
	rt.nameDiscussionGroupFromTopic(ctx, chatroomID, topic)
	if rt == nil || rt.nodeRequests == nil || rt.roundtable == nil || chatroomID == "" {
		return
	}
	// 2) 异步 AI 标题。detached context：命令回调结束不取消后台管线。
	go func() {
		defer func() {
			if rec := recover(); rec != nil && rt.logger != nil {
				rt.logger.Warn("discussion: ai title generation panicked", "panic", rec)
			}
		}()
		host, hostErr := rt.roundtable.resolveHost(context.Background())
		if hostErr != "" {
			return // 主持离线/未配置：静默保留截断名
		}
		bctx, cancel := context.WithTimeout(context.Background(), time.Duration(titleWaitCapSeconds+5)*time.Second)
		defer cancel()
		title, code := rt.nodeRequests.SummarizeTitle(bctx, NodeRequestHost{
			AIUserID:       host.aiUserID,
			DisplayName:    host.displayName,
			Avatar:         host.avatar,
			TimeoutSeconds: titleWaitCapSeconds,
			Model:          host.model,
		}, topic, "")
		if code != "" || title == "" {
			if rt.logger != nil {
				rt.logger.Info("discussion: ai title skipped, keeping truncated name",
					"chatroomId", chatroomID, "code", code)
			}
			return
		}
		rt.forceWriteDiscussionGroupName(context.Background(), chatroomID, topic, title)
	}()
}

// ---- requestRoleRecommend --------------------------------------------------

// actionRequestRoleRecommend S2 换一批/失败重试/继续推荐：异步重跑推荐，attempt 递增
// （幂等键带 attempt，多次推荐各自落一条 setup_prompt 事件，前端取最新一条）。
//
// 两个可选参数，老前端不传时行为与「换一批」完全一致：
//   - node_ids（nodeIds）本批允许作为候选的设备 —— 前端传「剩余未参与」的那批；
//   - append（append_mode / appendMode）续推：新角色追加进**当前**推荐行，
//     recommendationId 保持不变，用户已添加的角色继续有效。
func (rt *discussionRuntime) actionRequestRoleRecommend(ctx context.Context, cmd CommandContent, actor discussionActor) commandResult {
	if rt.roundtable == nil || !rt.interactiveReady() {
		return errResult(503, "discussion runtime not available")
	}
	chatroomID := paramTrim(cmd, "chatroom_id", "chatroomId")
	if chatroomID == "" {
		return errResult(400, "INVALID_ROUNDTABLE_REQUEST")
	}
	// 候选列表沿用既有解析：给了空数组 / 超过上限的形态直接判非法，不做宽松兜底
	// （见 paramStringList 的注释）。
	requested, requestedGiven, listOK := paramStringList(cmd, "node_ids", "nodeIds")
	if !listOK {
		return errResult(400, "INVALID_ROUNDTABLE_REQUEST")
	}
	req := setupRecommendRequest{
		nodeIDs:      requested,
		nodeIDsGiven: requestedGiven,
		appendMode:   paramBool(cmd, "append", "append_mode", "appendMode"),
	}
	row, _, rErr := rt.findConfiguringSetup(ctx, chatroomID, actor.RcID)
	if rErr != nil {
		return roundtableErrorResult(rErr)
	}
	if row.SetupStep != setupStepRoles || row.Topic == "" {
		// 议题还没提交就请求推荐是乱序操作。
		return errResult(409, "DISCUSSION_SETUP_STEP_CONFLICT")
	}
	rt.touchSetup(ctx, row.DiscussionID)
	attempt := rt.setupRecommendAttempt(ctx, row.DiscussionID) + 1
	// 在途去重：这个 discussion 已经有一批在跑（用户在「比通常慢」的软提示里点了
	// 重试 / 换一批 / 自动续推），**不再派发新命令**。叠加派发不会更快 —— 设备端是
	// 单槽串行队列，只会多排一整轮 LLM，角色还可能翻倍。
	//
	// 注意 appendMode 一样受这层约束：续推叠加同样是双批。回包的 code 与失败码
	// 严格区分，前端据此保持等待态，不切失败卡、不诱导再次重试。
	if !rt.dispatchSetupRecommend(row.DiscussionID, attempt, req) {
		if rt.logger != nil {
			rt.logger.Info("discussion: setup 推荐已在进行中，忽略本次派发",
				"discussionId", row.DiscussionID, "attempt", attempt, "append", req.appendMode)
		}
		return okResult(map[string]interface{}{
			"accepted":        true,
			"already_running": true,
			"code":            setupRecommendInProgressCode,
		})
	}
	return okResult(map[string]interface{}{"accepted": true})
}

// dispatchSetupRecommend 是角色推荐的唯一派发口：先占「在途」位，占不到就返回
// false（调用方回「已在进行中」），占到了才起后台 goroutine。
//
// 释放放在 goroutine 的 defer 里，因此**所有**出口都会清标记：8 条早退分支、
// 成功、以及每一种 fail(code)（setup_recommend_failed 落事件后照样清）。失败后
// 用户点重试必须立刻能重新派发 —— 一个清不掉的标记比现在的重复派发更糟。
func (rt *discussionRuntime) dispatchSetupRecommend(discussionID string, attempt int, req setupRecommendRequest) bool {
	acquiredAt, ok := rt.recommendGate.tryAcquire(discussionID)
	if !ok {
		return false
	}
	go func() {
		// detached context：命令回调早已 200，后台管线不随回调取消。
		defer rt.recommendGate.release(discussionID, acquiredAt)
		rt.recommendForSetupBatch(context.Background(), discussionID, attempt, req)
	}()
	return true
}

// setupRecommendAttempt 数已发出的 roles 推荐卡条数（含失败卡），得出当前 attempt。
func (rt *discussionRuntime) setupRecommendAttempt(ctx context.Context, discussionID string) int {
	events, err := rt.repo.ListEventsAfter(ctx, discussionID, 0)
	if err != nil {
		return 0
	}
	attempt := 0
	for _, e := range events {
		if e.EventType != setupEventPrompt && e.EventType != setupEventRecommendFailed {
			continue
		}
		var payload map[string]interface{}
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			continue
		}
		if step, _ := payload["step"].(string); step == setupStepRoles {
			attempt++
		}
	}
	return attempt
}

// setupRecommendFailureMessage 把失败码翻成一句人能读懂、能据以行动的话。
//
// 「主持设备在线」和「主持设备能产出推荐」是两回事：进程连着融云只说明
// command 发得出去，agent 卡住 / 模型网关不通 / 应答不合协议都会在往返阶段
// 失败，而它们对用户意味着完全不同的下一步（等、去查设备、点重试）。
func setupRecommendFailureMessage(code string) string {
	switch code {
	case "ROLE_RECOMMENDATION_TIMEOUT":
		return "主持设备在限定时间内没有返回推荐结果，请确认主持设备上的智能体与模型可用后重试"
	case "ROLE_RECOMMENDATION_INVALID":
		return "主持设备返回的推荐结果无法解析，请重试"
	case "ROLE_RECOMMENDATION_EMPTY":
		// 与上一条分开：空产出不是「格式不对」，是这个模型当前根本不出字。
		// 让用户去点重试只会重复同一个结果，动作应该是换主持模型。
		return "主持设备上的模型这一轮没有返回任何内容，请换一个主持模型后重试"
	case "ROLE_RECOMMENDATION_MODEL_UNAVAILABLE":
		// 设备端 agent 已明确报出上游错误（额度用尽 / 限流 / 鉴权失败 / 模型不存在）。
		// 这一档同样不是「格式不对」：重试不会变好，动作是换主持模型。
		// 原文留在服务端日志（role recommendation: node reported an error）。
		return "主持设备上的模型当前不可用（额度用尽、限流或鉴权失败），请更换主持模型后重试"
	case "SYSTEM_HOST_OFFLINE", "SYSTEM_HOST_NOT_CONFIGURED", "SYSTEM_HOST_DISABLED":
		// 面向用户的句子用显示名 AgentsBB（大小写规范：exe/bin/目录 = agentsbb，
		// 常量 = AGENTSBB，显示 = AgentsBB），与 web / uniapp 的本地文案逐字一致。
		return "系统主持 AI 当前不可用，请确认主持设备上的 AgentsBB 正在运行"
	case "NO_ELIGIBLE_USER_DEVICES":
		return "没有可用于讨论的在线设备"
	case "ROLE_LIMIT_REACHED":
		return "当前套餐的圆桌角色数量已达上限，请升级套餐或减少角色后开始讨论"
	case "NO_PERMITTED_USER_DEVICES":
		// 与上一句必须分开：设备是在线的，缺的是**主人**的开关。混成一句会把用户
		// 引去反复重启设备，而真正要做的动作在另一个人的账号里。
		return "所选智能体的主人没有开启讨论组权限，请换一个智能体，或让对方在权限设置里开启后重试"
	}
	return "角色推荐失败，请重试"
}

// setupRecommendRequest 是一次后台推荐的入参（S1 首推 / S2 换一批 / S2 续推共用）。
//
// 零值等价于历史行为：候选由服务端自动挑、新建一条推荐行。
type setupRecommendRequest struct {
	// nodeIDs / nodeIDsGiven 是本批允许作为候选的设备（前端传「剩余未参与」的那批）。
	// 未给出时沿用「自动选候选」的老路径。
	nodeIDs      []string
	nodeIDsGiven bool
	// appendMode 为 true 表示续推：本批角色追加进当前推荐行，recommendationId 不变。
	appendMode bool
}

// recommendForSetupAsync 是首推（S1）形状的入口：没有候选收敛/续推参数，等价于
// 零值 setupRecommendRequest。S1 现在统一走 dispatchSetupRecommend（要先占在途闸门），
// 这里保留下来给用例**同步**驱动整条管线（异步版本在用例里不好断言顺序）。
func (rt *discussionRuntime) recommendForSetupAsync(ctx context.Context, discussionID string, attempt int) {
	rt.recommendForSetupBatch(ctx, discussionID, attempt, setupRecommendRequest{})
}

// recommendForSetupBatch 是 S1/S2 共用的后台推荐管线：host 校验 → 候选设备 →
// broker 往返 → 角色绑定设备 → 落 recommendation（TTL 7 天）→ emit
// setup_prompt(roles)。任何一步失败都落 setup_recommend_failed（前端据以展示
// 重试入口），不再回写命令回调（它早已 200）。
func (rt *discussionRuntime) recommendForSetupBatch(ctx context.Context, discussionID string, attempt int, req setupRecommendRequest) {
	logger := rt.logger
	// 整条管线的墙钟起点：成功与失败日志都要带总耗时 —— 过去只有失败打日志、
	// 且没有耗时，用户报「点了很久没反应」时无法判断慢在 presence、broker 往返
	// 还是设备端模型回合。
	startedAt := time.Now()
	// 候选池的观测值随失败日志一起打出来。外面对「没有可用设备」只有一句文案，
	// 但内因有三种、下一步动作完全相反：presenceNodes=0 说明没有设备过能力位那一关
	// （去查设备注册时上报的 capabilities）；presenceOnline=0 说明能力齐备但融云判
	// 离线（去启动设备）；两者都非 0 而 candidates=0 说明在线设备被续推的历史角色
	// 占完了（去换设备池）。没有这三个数就只能靠猜。
	var observed nodePresenceStats
	candidatesSeen := -1
	// code 是唯一权威，文案由它派生：主持设备「在线但跑不出推荐」有三种完全
	// 不同的内因（设备端轮次超时 / 应答无法解析 / 通道未装配），过去全部落在
	// 同一句「角色推荐失败，请重试」上，用户只能反复点重试。见
	// setupRecommendFailureMessage。
	fail := func(code string) {
		message := setupRecommendFailureMessage(code)
		d, err := rt.repo.Get(ctx, discussionID)
		if err != nil || d.Status != DiscussionStatusConfiguring {
			return
		}
		rec, fresh, err := rt.interactiveEmit(ctx, d, interactiveEvent{
			EventType: setupEventRecommendFailed,
			ActorID:   "system",
			Payload:   map[string]interface{}{"step": setupStepRoles, "code": code, "message": message},
			Key:       setupRecFailIdemPrefix + discussionID + ":" + intStr(attempt),
			StateVer:  d.Version,
		})
		if err == nil && fresh {
			rt.interactiveBroadcast(ctx, d, rec)
		}
		logger.Warn("discussion: setup 角色推荐失败",
			"discussionId", discussionID, "attempt", attempt, "code", code, "message", message,
			"elapsedMs", time.Since(startedAt).Milliseconds(),
			"presenceNodes", observed.nodes, "presenceOnline", observed.online,
			"presenceMs", observed.duration.Milliseconds(), "candidates", candidatesSeen)
	}

	d, err := rt.repo.Get(ctx, discussionID)
	if err != nil {
		return
	}
	// 用户可能已确认开始或半成品已被 GC 回收：推荐不再有意义。
	if d.Status != DiscussionStatusConfiguring {
		return
	}
	host, hostErr := rt.roundtable.resolveHost(ctx)
	if hostErr != "" {
		fail(hostErr)
		return
	}
	// 角色池（形态 A）与候选设备（形态 B）是两条不同的口径：
	//   · 形态 A（引导页，前端不传 node_ids）：角色只由议题决定，候选设备既不
	//     决定数量也不参与分配。候选探测因此**不是**致命条件 —— 用户完全可以先
	//     攒一批角色，之后再把它们分配给陆续加进来的 agent。
	//   · 形态 B（小程序 / 显式传 node_ids）：沿用「候选设备 = 角色数上限」，
	//     推荐结果直接绑设备，对外契约不变。
	// WithStats 返回的是候选池 presence 观测值（并发探测 + 4s 短路缓存），
	// 失败与成功日志都要带它（见下）。
	var candidates []string
	if req.nodeIDsGiven {
		c, candCode, candStats := rt.roundtable.roleCandidateNodesForWithStats(ctx, d.CreatedBy, host, req.nodeIDs, true)
		// 观测值要在 fail 之前落进去：candCode 非空时 fail(candCode) 就在下面两行。
		observed, candidatesSeen = candStats, len(c)
		if candCode != "" {
			fail(candCode)
			return
		}
		candidates = c
	} else {
		// 形态 A 的候选探测不是致命条件，但观测值仍要记录进日志口径。
		candStats := rt.roundtable.roleCandidateNodesObservation(ctx, d.CreatedBy, host)
		observed, candidatesSeen = candStats, 0
	}
	// 续推：把上一批的角色内容取出来，拼进提示词让模型避开重复（见
	// withExistingRolesHint）。设备剔除只在形态 B 下还有意义 —— 形态 A 的角色
	// 不绑设备，也就不存在「已被占用的设备」。
	var appendRec db.RongcloudRoleRecommendation
	appendOK := false
	if req.appendMode {
		if rec, ok := rt.currentSetupRecommendation(ctx, discussionID); ok {
			appendRec, appendOK = rec, true
			// 续推候选收敛只在形态 B（绑设备）下有意义：给 node_ids 直接信任（前端
			// 已算好「剩余未参与」）；形态 A 的角色不绑设备，没有「历史设备占用」
			// 可言 —— 防重复交给提示词（见 withExistingRolesHint）。
			if req.nodeIDsGiven {
				candidates = appendCandidateNodes(candidates, rec.Roles, true)
				if len(candidates) == 0 {
					// 形态 B 下续推候选被历史角色排完：这时候「没有可用于讨论的在线
					// 设备」是误导 —— 设备在线，只是这一行推荐里的角色已经把它们占满
					// 了。单独打一行，candidatesBeforeExclude 是排除前的候选数（0 说明
					// 本来就空，与续推无关）。
					logger.Warn("discussion: setup 续推候选被历史角色排完",
						"discussionId", discussionID, "attempt", attempt,
						"candidatesBeforeExclude", candidatesSeen, "trustNodeIDs", req.nodeIDsGiven)
					fail("NO_ELIGIBLE_USER_DEVICES")
					return
				}
			}
		} else {
			// 没有当前推荐行（比如首推就失败了）：没有可延续的 recommendationId，
			// 退化成普通推荐，前端从最新一张卡里取新的 recommendationId。
			logger.Warn("discussion: setup 续推找不到当前推荐行，退化为普通推荐",
				"discussionId", discussionID)
		}
	}
	if rt.nodeRequests == nil {
		logger.Warn("discussion: setup 推荐无法下发 —— node request broker 未装配")
		fail("SYSTEM_HOST_OFFLINE")
		return
	}
	// 主持设备的超时配置是给**讨论轮次**用的（长思考回合可以跑几分钟）。拿它当
	// 推荐上限就等于让配置向导干等：线上配成 120s 时用户实测「已等待 104s 还没
	// 出现」，而设备端那一个回合早就结束了。推荐提示词已收成「一句话人设」，
	// 但实测耗时由上游网关决定（5.8s～48.2s），recommendRoleWaitCapSeconds 按这个
	// 分布取值；超过才按超时失败。设备端拿到的是**压过之后**的值，两端上限一致，
	// 不会出现「服务端已放弃、设备还在跑」的空转。
	timeout := host.timeoutSeconds
	if timeout <= 0 || timeout > recommendRoleWaitCapSeconds {
		timeout = recommendRoleWaitCapSeconds
	}
	// 形态 A 的角色数与候选设备无关：产品口径是「每批 3–5 个角色」，由常量
	// 直接给；形态 B 才按候选收敛（否则 8 台设备会推 8 个角色，向导一次只能
	// 配一个，用户要滑 8 轮）。
	maxRoles := recommendRoleCountCap
	if req.nodeIDsGiven {
		maxRoles = min(recommendRoleCountCap, len(candidates))
	}
	if limit := rt.roundtable.maxRoleLimit(ctx, d.CreatedBy); limit >= 0 {
		if limit < maxRoles {
			maxRoles = limit
		}
		if appendOK {
			existing := 0
			var prev []map[string]interface{}
			if json.Unmarshal(appendRec.Roles, &prev) == nil {
				existing = len(prev)
			}
			if remaining := limit - existing; remaining < maxRoles {
				maxRoles = remaining
			}
		}
		if maxRoles < 1 {
			fail("ROLE_LIMIT_REACHED")
			return
		}
	}
	recommendPrompt := rt.roundtable.recommendationPrompt(ctx)
	if appendOK {
		// main 侧：续推把上一批角色内容拼进提示词，让模型避开重复推荐。
		recommendPrompt = withExistingRolesHint(recommendPrompt, appendRec.Roles)
	}
	bctx, cancel := context.WithTimeout(ctx, time.Duration(timeout+5)*time.Second)
	defer cancel()
	payload, code := rt.nodeRequests.RecommendRoles(bctx, NodeRequestHost{
		AIUserID:             host.aiUserID,
		DisplayName:          host.displayName,
		Avatar:               host.avatar,
		RecommendationPrompt: recommendPrompt,
		TimeoutSeconds:       timeout,
		ConfigVersion:        configVersionInt(host.configVersion),
		// 与 roundtable_actions 同一口径：推荐用主持配的模型，配置为空则沿用
		// 节点默认模型。
		Model: host.model,
	}, d.Topic, d.Goal, maxRoles, "")
	if code != "" {
		fail(code)
		return
	}
	// 推荐回来时讨论可能已推进/回收：落事件前再确认一次。
	d, err = rt.repo.Get(ctx, discussionID)
	if err != nil || d.Status != DiscussionStatusConfiguring {
		return
	}
	// 只有形态 B 的调用方带了「这些角色给哪台设备」的意图；形态 A 的角色属于
	// 角色池，由前端在确认前分配（未分配的角色在 confirm 时被忽略）。
	if req.nodeIDsGiven {
		assignRoleNodes(payloadRoles(payload), candidates)
	}

	rolesJSON, _ := json.Marshal(payload["roles"])
	expiresAt := time.Now().Add(recommendRolesTTL)
	// 落库：一次推荐的收尾只有两种落法 —— 新建一行（首推/换一批），或追加进
	// 当前行（续推）。追加的意义就是 recommendation_id 保持不变：上一批已经下发给
	// 前端的 role_id 全部继续有效，confirm 的校验因此零改动。
	recID := ""
	if appendOK {
		recID = appendRec.RecommendationID
		updated, aErr := rt.queries.AppendRongCloudRoleRecommendationRoles(ctx, db.AppendRongCloudRoleRecommendationRolesParams{
			RecommendationID: recID,
			Column2:          rolesJSON,
			ExpiresAt:        pgtype.Timestamptz{Time: expiresAt, Valid: true},
		})
		if aErr != nil {
			// 推荐行已被清理（或并发删除）：退化成新建一行，并把上一批角色一并带上 ——
			// 否则用户已经添加的角色在新行里查不到，confirm 会被整单拒绝。
			logger.Warn("discussion: setup 续推追加失败，退化为新建推荐行",
				"discussionId", discussionID, "recommendationId", recID, "error", aErr)
			recID, _ = payload["recommendation_id"].(string)
			rolesJSON = mergeRecommendationRolesJSON(appendRec.Roles, rolesJSON)
			recID = rt.insertSetupRecommendation(ctx, d, host, recID, rolesJSON, expiresAt)
		} else {
			recID = updated.RecommendationID
		}
	} else {
		recID, _ = payload["recommendation_id"].(string)
		recID = rt.insertSetupRecommendation(ctx, d, host, recID, rolesJSON, expiresAt)
	}

	// 事件契约里的角色形状（RecommendedRole）：roleName/roleInstructions/nodeId/
	// selected（默认全选，客户端勾选是暂态不落库）+ role_id（确认时回传校验用）。
	// 只发**本批**角色：续推时库里那一行已经是好几批的合集，把全集再发一次
	// 会让前端把上一批角色重复插进清单。
	roles := make([]map[string]interface{}, 0)
	for _, role := range payloadRoles(payload) {
		roles = append(roles, map[string]interface{}{
			"role_id":          stringValue(role["role_id"]),
			"roleName":         stringValue(role["role_name"]),
			"roleInstructions": stringValue(role["role_prompt"]),
			"nodeId":           stringValue(role["node_id"]),
			"selected":         true,
		})
	}
	if err := rt.emitSetupPrompt(ctx, d, setupStepRoles, map[string]interface{}{
		"step":             setupStepRoles,
		"prompt":           "我为这个议题推荐了这些角色，勾选要参与讨论的角色并分配伙伴：",
		"roles":            roles,
		"recommendationId": recID,
		"expiresAt":        expiresAt.UnixMilli(),
		"attempt":          attempt,
	}, setupPromptIdemPrefix+setupStepRoles+":"+discussionID+":"+intStr(attempt)); err != nil {
		logger.Warn("discussion: setup_prompt(roles) emit failed", "discussionId", discussionID, "error", err)
	}
	// 成功路径的唯一一行日志。过去成功完全静默（只有失败打日志），于是「推荐慢」
	// 这件用户最直观的抱怨在服务端没有任何锚点。presenceMs 是候选在线探测那一段
	// 的墙钟耗时（并发后已从 N × 1-4s 压到 ≈1-4s），totalMs 是整条管线的墙钟
	// 耗时 —— 两者之差基本就是持久化 + broker 往返 + 设备端模型回合。
	logger.Info("discussion: setup 角色推荐成功",
		"discussionId", discussionID,
		"attempt", attempt,
		"append", req.appendMode,
		"roles", len(roles),
		"candidates", len(candidates),
		"presenceNodes", observed.nodes,
		"presenceOnline", observed.online,
		"presenceMs", observed.duration.Milliseconds(),
		"totalMs", time.Since(startedAt).Milliseconds())
	rt.touchSetup(ctx, discussionID)
}

// insertSetupRecommendation 落一行新的推荐（首推/换一批）。幂等：同 request_id
// 已落过（重放）时读回既存推荐 id，返回最终生效的 recommendation_id。
func (rt *discussionRuntime) insertSetupRecommendation(ctx context.Context, d DiscussionRecord, host roundtableHostConfig, recID string, rolesJSON []byte, expiresAt time.Time) string {
	if _, err := rt.queries.InsertRongCloudRoleRecommendation(ctx, db.InsertRongCloudRoleRecommendationParams{
		RecommendationID: recID,
		RequestID:        "c2c_" + recID,
		UserID:           d.CreatedBy,
		HostNodeID:       host.nodeID,
		HostAiUserID:     host.aiUserID,
		ConfigVersion:    host.configVersion,
		Topic:            d.Topic,
		Goal:             d.Goal,
		Roles:            rolesJSON,
		ExpiresAt:        pgtype.Timestamptz{Time: expiresAt, Valid: true},
	}); err != nil {
		if existing, gErr := rt.queries.GetRongCloudRoleRecommendationByRequest(ctx, "c2c_"+recID); gErr == nil {
			return existing.RecommendationID
		}
	}
	return recID
}

// currentSetupRecommendation 取当前正在展示的那行推荐（最近一条 roles 引导卡里的
// recommendationId）。续推要复用同一个 recommendation_id，而 configuring 阶段的
// 讨论行还没写 recommendation_id（confirm 时才落），事件里的这张卡才是唯一的锚点。
func (rt *discussionRuntime) currentSetupRecommendation(ctx context.Context, discussionID string) (db.RongcloudRoleRecommendation, bool) {
	events, err := rt.repo.ListEventsAfter(ctx, discussionID, 0)
	if err != nil {
		return db.RongcloudRoleRecommendation{}, false
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].EventType != setupEventPrompt {
			continue
		}
		var payload map[string]interface{}
		if err := json.Unmarshal(events[i].Payload, &payload); err != nil {
			continue
		}
		if step, _ := payload["step"].(string); step != setupStepRoles {
			continue
		}
		recID, _ := payload["recommendationId"].(string)
		if recID == "" {
			return db.RongcloudRoleRecommendation{}, false
		}
		rec, err := rt.queries.GetRongCloudRoleRecommendation(ctx, recID)
		if err != nil {
			return db.RongcloudRoleRecommendation{}, false
		}
		return rec, true
	}
	return db.RongcloudRoleRecommendation{}, false
}

// appendCandidateNodes 计算续推这一轮的候选设备。
//
// 前端给了 node_ids（trustNodeIDs）时直接信任它：那份列表已经是「剩余未参与」
// 的精确集合。因为一轮推荐会给出 3-5 个角色（各绑一台设备），而用户每轮只采纳
// 1 个角色 —— 若这里再按**整行历史所有批次**的角色设备排除，上一批没被采纳的
// 那几台设备会被永久排除，三五轮之后候选清零，用户会看到「没有可用于讨论的在线
// 设备」而设备明明都在线。这是本次修掉的缺陷。
//
// 没给 node_ids 时（老前端 / 服务端自动选候选）保留原来的整行排除兜底：那条路径
// 下候选由服务端自己从全部 eligible 设备里挑，不排除就有机会挑中历史角色已占用的
// 设备，confirm 会以 ROLE_DEVICE_DUPLICATED 整单拒绝。
func appendCandidateNodes(candidates []string, recRoles []byte, trustNodeIDs bool) []string {
	if trustNodeIDs {
		return candidates
	}
	return excludeNodeIDs(candidates, recommendationRoleNodeIDs(recRoles))
}

// recommendationRoleNodeIDs 取出推荐行里各角色已绑定的设备（续推时要避开）。
func recommendationRoleNodeIDs(raw []byte) map[string]bool {
	var roles []map[string]interface{}
	_ = json.Unmarshal(raw, &roles)
	used := make(map[string]bool, len(roles))
	for _, role := range roles {
		if nodeID, _ := role["node_id"].(string); nodeID != "" {
			used[nodeID] = true
		}
	}
	return used
}

// excludeNodeIDs 从候选里剔掉已占用的设备，保持原有顺序。
func excludeNodeIDs(candidates []string, exclude map[string]bool) []string {
	if len(candidates) == 0 || len(exclude) == 0 {
		return candidates
	}
	out := make([]string, 0, len(candidates))
	for _, nodeID := range candidates {
		if exclude[nodeID] {
			continue
		}
		out = append(out, nodeID)
	}
	return out
}

// mergeRecommendationRolesJSON 把本批角色拼到既有角色数组后面（续推退化路径用）。
func mergeRecommendationRolesJSON(existing, batch []byte) []byte {
	var merged []interface{}
	_ = json.Unmarshal(existing, &merged)
	var incoming []interface{}
	if err := json.Unmarshal(batch, &incoming); err == nil {
		merged = append(merged, incoming...)
	}
	out, _ := json.Marshal(merged)
	return out
}

func stringValue(v interface{}) string {
	s, _ := v.(string)
	return s
}

func intStr(n int) string {
	return strconv.Itoa(n)
}

// ---- confirmRoundtableSetup ------------------------------------------------

// actionConfirmRoundtableSetup S3 确认开始：校验推荐与勾选角色 → ensureMembers
// （复用五阶段实现）→ CAS configuring→planning → emit setup_step_completed(confirm)
// → v3 引擎开局（后续 running/awaiting_user/… 全部走既有链路）。
func (rt *discussionRuntime) actionConfirmRoundtableSetup(ctx context.Context, cmd CommandContent, actor discussionActor) commandResult {
	if rt.roundtable == nil || !rt.interactiveReady() {
		return errResult(503, "discussion runtime not available")
	}
	chatroomID := paramTrim(cmd, "chatroom_id", "chatroomId")
	recommendationID := paramTrim(cmd, "recommendation_id", "recommendationId")
	if chatroomID == "" || recommendationID == "" {
		return errResult(400, "INVALID_ROUNDTABLE_REQUEST")
	}
	row, d, rErr := rt.findConfiguringSetup(ctx, chatroomID, actor.RcID)
	if rErr != nil {
		// 幂等重放：半成品已确认（configuring 行不存在）时，若该房间活跃讨论
		// 确属本人，直接回当前状态 —— 网络重试/双击不产生第二轮配置。
		if active, aErr := rt.queries.GetActiveRongCloudDiscussionByChatroom(ctx, chatroomID); aErr == nil && active.CreatedBy == actor.RcID {
			return okResult(map[string]interface{}{
				"chatroom_id": chatroomID, "discussion_id": active.DiscussionID, "status": active.Status,
			})
		}
		return roundtableErrorResult(rErr)
	}
	roles, rErr := parseSetupConfirmRoles(cmd)
	if rErr != nil {
		return roundtableErrorResult(rErr)
	}

	// 推荐必须属于本人、未过期、与当前 host 一致（与旧链路 validateCurrent 同语义，
	// 但允许勾选子集 —— 用户可以在 S2 取消勾选部分角色）。
	rec, err := rt.queries.GetRongCloudRoleRecommendation(ctx, recommendationID)
	if err != nil || rec.UserID != actor.RcID {
		return errResult(410, "RECOMMENDATION_EXPIRED")
	}
	if rec.ExpiresAt.Valid && rec.ExpiresAt.Time.Before(time.Now()) {
		return errResult(410, "RECOMMENDATION_EXPIRED")
	}
	host, hostErr := rt.roundtable.resolveHost(ctx)
	if hostErr != "" {
		return errResult(503, hostErr)
	}
	if rec.HostNodeID != host.nodeID || rec.HostAiUserID != host.aiUserID || rec.ConfigVersion != host.configVersion {
		// 同 discussion_roundtable.go 的 validateCurrent：这是「推荐批次的主持配置基线过期」，
		// 不是设备掉线。管理端改一次主持配置就会顶版本，旧角色立刻作废；过去复用
		// SYSTEM_HOST_OFFLINE 且静默返回，把用户和排查都引到「设备在线状态」上。
		slog.Warn("discussion: setup 确认时推荐记录与当前主持配置不一致，需重新推荐",
			"discussionId", row.DiscussionID, "recommendationId", recommendationID,
			"rec_host_node_id", rec.HostNodeID, "host_node_id", host.nodeID,
			"rec_host_ai_user_id", rec.HostAiUserID, "host_ai_user_id", host.aiUserID,
			"rec_config_version", rec.ConfigVersion, "host_config_version", host.configVersion)
		return errResult(410, "SYSTEM_HOST_CONFIG_CHANGED")
	}
	recommendedIDs := map[string]bool{}
	var recommended []map[string]interface{}
	_ = json.Unmarshal(rec.Roles, &recommended)
	for _, r := range recommended {
		if id, ok := r["role_id"].(string); ok {
			recommendedIDs[id] = true
		}
	}
	owned, eligible := rt.roundtable.ownedAndEligibleNodes(ctx, actor.RcID, host)
	// 加入侧权限闸门（discussion_join_gate.go）：owned 是按融云好友边算的，里面
	// 既有自己的 agent，也有别人分享过来的 —— 后者可能已经被主人关掉了讨论组
	// 权限。不在这里拦，它会照常被写进成员表，然后派发侧 fail-closed 不吭声。
	allowed, blocked := filterDiscussionJoinNodes(eligible, actor.RcID)
	for i, role := range roles {
		if !recommendedIDs[role.RoleID] {
			return commandResult{code: 400, message: "INVALID_ROUNDTABLE_REQUEST", data: map[string]interface{}{"role_index": i}}
		}
		if role.NodeID == host.nodeID || !owned[role.NodeID] {
			return commandResult{code: 400, message: "ROLE_DEVICE_NOT_OWNED", data: map[string]interface{}{"role_index": i}}
		}
		// 先判权限再判可用：两者的用户动作完全不同（前者去开开关，后者去启动设备），
		// 混成一句「设备当前不可用」会把人引到错误的排查方向。
		if _, ok := blocked[role.NodeID]; ok {
			return commandResult{code: 400, message: "ROLE_DEVICE_PERMISSION_DENIED", data: map[string]interface{}{"role_index": i}}
		}
		if _, ok := allowed[role.NodeID]; !ok {
			return commandResult{code: 400, message: "ROLE_DEVICE_UNAVAILABLE", data: map[string]interface{}{"role_index": i}}
		}
	}

	canonical := roundtableCanonical{
		ClientRequestID:  textValue(row.ClientRequestID),
		RecommendationID: recommendationID,
		Topic:            row.Topic,
		Goal:             row.Goal,
		RoundPolicy:      RoundPolicyUserConfirmed,
		Roles:            roles,
	}
	// nodes 只带**过闸的**那些：ensureMembers 从这里取节点行落成员，多带一个
	// 被权限拒的节点就等于把它写进成员表，而上面的循环已经保证没有这种角色。
	if qErr := rt.roundtable.checkRoleLimit(ctx, actor.RcID, len(roles)); qErr != nil {
		return commandResult{code: 429, message: "QUOTA_EXCEEDED", data: qErr.Data()}
	}
	validated := roundtableValidated{host: host, nodes: allowed}
	if cerr := rt.roundtable.ensureMembers(ctx, chatroomID, canonical, validated); cerr != nil {
		return roundtableErrorResult(cerr)
	}

	// 角色板 + 主持快照：与 ensureDiscussion 的写形状逐字一致（v3 引擎按它派发）。
	roleSnapshot, hostSnapshot := setupRoleSnapshots(canonical, validated)
	confirmed, err := rt.queries.ConfirmRongCloudDiscussionSetup(ctx, db.ConfirmRongCloudDiscussionSetupParams{
		DiscussionID:       row.DiscussionID,
		ExpectedVersion:    row.Version,
		RoleSnapshot:       roleSnapshot,
		HostConfigSnapshot: hostSnapshot,
		RecommendationID:   textOrNull(recommendationID),
	})
	if err != nil {
		// CAS 失败：并发确认已推进（幂等接受）或 GC 已回收（诚实报冲突）。
		latest, gErr := rt.queries.GetRongCloudDiscussion(ctx, row.DiscussionID)
		if gErr == nil && latest.Status == DiscussionStatusPlanning && textValue(latest.RecommendationID) == recommendationID {
			d = discussionRecordFromRow(latest)
			return rt.finishSetupConfirm(ctx, d, chatroomID, row.DiscussionID, row.Topic)
		}
		return errResult(409, "DISCUSSION_SETUP_STEP_CONFLICT")
	}
	d = discussionRecordFromRow(confirmed)
	return rt.finishSetupConfirm(ctx, d, chatroomID, row.DiscussionID, row.Topic)
}

// finishSetupConfirm 确认成功后的公共收尾：落完成卡 + 广播 + v3 开局 + 回包。
func (rt *discussionRuntime) finishSetupConfirm(ctx context.Context, d DiscussionRecord, chatroomID, discussionID, topic string) commandResult {
	rec, fresh, err := rt.interactiveEmit(ctx, d, interactiveEvent{
		EventType: setupEventStepCompleted,
		ActorID:   "system",
		Payload:   map[string]interface{}{"step": setupStepConfirm, "topic": topic},
		Key:       setupDoneIdemPrefix + setupStepConfirm + ":" + discussionID,
		StateVer:  d.Version,
	})
	if err != nil {
		rt.logger.Warn("discussion: setup_step_completed emit failed", "discussionId", discussionID, "error", err)
	} else if fresh {
		rt.interactiveBroadcast(ctx, d, rec)
	}
	rt.beginInteractiveSafe(ctx, map[string]interface{}{"discussion_id": discussionID})
	return okResult(map[string]interface{}{
		"chatroom_id": chatroomID, "discussion_id": discussionID, "status": DiscussionStatusPlanning,
	})
}

// setupRoleSnapshots 生成确认时的角色板与主持快照（字段形状对齐 ensureDiscussion）。
func setupRoleSnapshots(canonical roundtableCanonical, validated roundtableValidated) ([]byte, []byte) {
	roles := map[string]interface{}{}
	for _, role := range canonical.Roles {
		node := validated.nodes[role.NodeID]
		roles[node.RongcloudUserID] = map[string]interface{}{
			"memberId":         node.RongcloudUserID,
			"nodeId":           role.NodeID,
			"nickname":         role.RoleName,
			"portraitUri":      "",
			"roleName":         role.RoleName,
			"roleInstructions": role.RolePrompt,
			"capabilities":     roundtableRequiredRoleCaps,
			"isHost":           false,
			"speakingOrder":    role.SpeakingOrder,
		}
		if role.Model != nil && *role.Model != "" {
			roles[node.RongcloudUserID].(map[string]interface{})["model"] = *role.Model
		}
	}
	// host 条目（含 model）与 host_config_snapshot 由同一个函数唯一地拼装，
	// 三个写入点共用 —— 见 roundtableHostSnapshots 的注释。
	return roundtableHostSnapshots(validated.host, roles)
}

// parseSetupConfirmRoles 解析确认时提交的勾选角色（snake_case/camelCase 字段双读）。
// speaking_order 按数组顺序重排（客户端勾选顺序即发言顺序），并做基本限长校验。
//
// 两条口径必须和推荐侧（`parseRecommendedRoles`）一致，否则会出现「推荐能过、
// 确认被拒」的死结，而用户看到的只是一句「请检查角色名称、提示词、设备和模型」：
//   - 限长按**字符数**（rune）计。以前用 len(string) 即 UTF-8 字节数 ——
//     「80」实际只够 26 个汉字、「8000」只够 2666 个汉字，中文角色名/设定
//     一长就整单拒绝；而 broker 解析推荐时用的是 rune，两边差了三倍。
//   - 角色名判重也要按 NFKC + 小写归一化（与 canonicalizeRoundtablePayload 同口径），
//     并给出专门的错误码，让客户端能直说「名字重了」而不是笼统的 400。
// setupConfirmMaxRoles 是确认时一次能提交的角色条数上限。它限制的是「这次提交
// 带了几个角色」，不是「讨论组能有多少成员」—— 用户可以把讨论组加到很多个
// agent，分多批提交即可。取 32 是因为再多就说明客户端在构造异常请求了。
const setupConfirmMaxRoles = 32

func parseSetupConfirmRoles(cmd CommandContent) ([]roundtableRoleInput, *RoundtableError) {
	raw, ok := cmd.Params["roles"].([]interface{})
	if !ok || len(raw) < 1 || len(raw) > setupConfirmMaxRoles {
		return nil, roundtableErr("INVALID_ROUNDTABLE_REQUEST")
	}
	roles := make([]roundtableRoleInput, 0, len(raw))
	nodes := map[string]bool{}
	names := map[string]bool{}
	for i, item := range raw {
		m, ok := item.(map[string]interface{})
		if !ok {
			return nil, roundtableRoleErr("INVALID_ROUNDTABLE_REQUEST", i)
		}
		roleID := strings.TrimSpace(getStringAny(m, "role_id", "roleId"))
		roleName := strings.TrimSpace(getStringAny(m, "role_name", "roleName"))
		prompt := strings.TrimSpace(getStringAny(m, "role_prompt", "rolePrompt", "role_instructions", "roleInstructions"))
		nodeID := strings.TrimSpace(getStringAny(m, "node_id", "nodeId"))
		if roleID == "" || !roundtableSafeID.MatchString(roleID) || roleName == "" ||
			utf8.RuneCountInString(roleName) > 80 ||
			prompt == "" || utf8.RuneCountInString(prompt) > 8000 ||
			utf8.RuneCountInString(nodeID) > 128 {
			return nil, roundtableRoleErr("INVALID_ROUNDTABLE_REQUEST", i)
		}
		nameKey := strings.ToLower(norm.NFKC.String(roleName))
		if names[nameKey] {
			return nil, roundtableRoleErr("ROLE_NAME_DUPLICATED", i)
		}
		names[nameKey] = true
		// 没分配 agent 的角色直接跳过：角色池里的角色可以先存着不参与讨论，
		// 这是「先出角色、后绑 agent」的核心 —— 若在这里强制要求 node_id，
		// 用户只要有一个角色没分配就整单提交不了。
		if nodeID == "" {
			continue
		}
		if nodes[nodeID] {
			return nil, roundtableRoleErr("ROLE_DEVICE_DUPLICATED", i)
		}
		nodes[nodeID] = true
		var model *string
		if ms := strings.TrimSpace(getStringAny(m, "model")); ms != "" {
			if utf8.RuneCountInString(ms) > 256 || !strings.Contains(ms, "/") {
				return nil, roundtableRoleErr("MODEL_NOT_AVAILABLE", i)
			}
			model = &ms
		}
		// speaking_order 按「已分配角色的出现顺序」重排：跳过的未分配角色不能
		// 在序号里留洞，下游要求它是恰好 0..n-1 的排列。
		roles = append(roles, roundtableRoleInput{
			RoleID: roleID, RoleName: roleName, RolePrompt: prompt,
			NodeID: nodeID, Model: model, SpeakingOrder: len(roles),
		})
	}
	if len(roles) == 0 {
		// 一个都没分配就确认：没有任何成员可参与讨论，按请求无效处理。
		return nil, roundtableRoleErr("INVALID_ROUNDTABLE_REQUEST", 0)
	}
	return roles, nil
}

// ---- resumeSetup / touchSetup ----------------------------------------------

// actionResumeSetup 断点续引：刷新交互时间、重播当前步骤的引导卡（重播既有事件，
// 不落新行），返回断点快照。US-4：回收截止前回到半成品组，从上次中断的步骤继续。
func (rt *discussionRuntime) actionResumeSetup(ctx context.Context, cmd CommandContent, actor discussionActor) commandResult {
	if rt.roundtable == nil || !rt.interactiveReady() {
		return errResult(503, "discussion runtime not available")
	}
	chatroomID := paramTrim(cmd, "chatroom_id", "chatroomId")
	if chatroomID == "" {
		return errResult(400, "INVALID_ROUNDTABLE_REQUEST")
	}
	row, d, rErr := rt.findConfiguringSetup(ctx, chatroomID, actor.RcID)
	if rErr != nil {
		return roundtableErrorResult(rErr)
	}
	rt.touchSetup(ctx, row.DiscussionID)
	// 重播最近一次 setup_prompt（当前步骤的引导卡）：事件已在库里，广播本身幂等。
	if latest, ok := rt.latestSetupPrompt(ctx, row.DiscussionID); ok {
		rt.interactiveBroadcast(ctx, d, latest)
	}
	return okResult(map[string]interface{}{
		"chatroom_id": chatroomID, "discussion_id": row.DiscussionID,
		"status": row.Status, "step": row.SetupStep, "topic": row.Topic,
	})
}

// latestSetupPrompt 取该讨论最近一条 setup_prompt 事件（断点续引重播用）。
func (rt *discussionRuntime) latestSetupPrompt(ctx context.Context, discussionID string) (DiscussionEventRecord, bool) {
	events, err := rt.repo.ListEventsAfter(ctx, discussionID, 0)
	if err != nil {
		return DiscussionEventRecord{}, false
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].EventType == setupEventPrompt {
			return events[i], true
		}
	}
	return DiscussionEventRecord{}, false
}

// actionTouchSetup 心跳：仅刷新 last_interaction_at。非半成品（已确认/已回收）
// 也回 ok —— 心跳不该把「讨论已正常开始」报成错误。
func (rt *discussionRuntime) actionTouchSetup(ctx context.Context, cmd CommandContent, actor discussionActor) commandResult {
	chatroomID := paramTrim(cmd, "chatroom_id", "chatroomId")
	if chatroomID == "" {
		return errResult(400, "INVALID_ROUNDTABLE_REQUEST")
	}
	row, err := rt.queries.GetConfiguringRongCloudDiscussionByChatroom(ctx, chatroomID)
	if err != nil || row.CreatedBy != actor.RcID {
		return okResult(map[string]interface{}{"ok": true, "active": false})
	}
	rt.touchSetup(ctx, row.DiscussionID)
	return okResult(map[string]interface{}{"ok": true, "active": true})
}

// existingRolesHintBudget 是已有角色摘要的字符预算。推荐提示词整体要过 CLI 的
// argv 硬上限（见 CLI 的 8000 字约束），而管理端配置的推荐提示词本身可能已经占
// 掉大半，摘要必须自觉克制。
const existingRolesHintBudget = 1200

// withExistingRolesHint 把「上一批已经确定的角色」拼进推荐提示词。
//
// 角色池（形态 A）下角色不绑设备，续推时不能再靠「把已占用的设备从候选里剔掉」
// 来避免重复：模型看不到任何已有信息，只会把同一批人设再写一遍。这里直接把角色
// 摘要交给它，并要求新一批与已有角色互补。
func withExistingRolesHint(base string, rolesJSON []byte) string {
	hint := existingRolesHint(rolesJSON)
	if hint == "" {
		return base
	}
	if strings.TrimSpace(base) == "" {
		return hint
	}
	return base + "\n\n" + hint
}

// existingRolesHint 生成角色摘要文本；没有任何具名角色时返回空串（调用方保持
// 原提示词，不追加空标题）。
func existingRolesHint(rolesJSON []byte) string {
	var roles []map[string]interface{}
	if err := json.Unmarshal(rolesJSON, &roles); err != nil || len(roles) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## 已经确定的角色（必须避开，不要重复推荐）\n")
	b.WriteString("下面这些角色已经在这个讨论组里用掉了。新一批角色要和它们**互补**：")
	b.WriteString("不要换名字重复同一类视角，也不要换个说法讲同一个关注点。\n\n")
	written := 0
	for _, role := range roles {
		name, _ := role["role_name"].(string)
		if name == "" {
			continue
		}
		line := "- " + name
		if prompt, _ := role["role_prompt"].(string); prompt != "" {
			line += "：" + summarizeRolePrompt(prompt, 60)
		}
		if b.Len()+len(line) > existingRolesHintBudget {
			b.WriteString("- …（其余角色略；判断标准不变：不复用同名，也不重复同一个关注点）\n")
			break
		}
		b.WriteString(line + "\n")
		written++
	}
	if written == 0 {
		return ""
	}
	return b.String()
}

// summarizeRolePrompt 按 rune 截断：role_prompt 上限是 8000 字，整段搬进提示词
// 会把推荐请求本身撑爆。
func summarizeRolePrompt(prompt string, limit int) string {
	runes := []rune(strings.TrimSpace(prompt))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit]) + "…"
}
