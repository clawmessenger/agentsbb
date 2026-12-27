package rongcloud

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/multica-ai/multica/server/internal/integrations/channel"
	"github.com/multica-ai/multica/server/internal/quota"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type ChannelDeps struct {
	Registrar  WebhookRegistrar
	Decrypt    Decrypter
	Logger     *slog.Logger
	APIBase    string
	HTTPClient *http.Client
	Queries    *db.Queries
	Registry   *DiscussionRegistry
	// NodeRequests brokers server-initiated requests answered by a device over
	// the command channel (currently the admin role-recommendation preview). The
	// same instance is held by the HTTP layer, which starts requests from the
	// admin API; the channel binds the sender and routes the answers in. Nil
	// disables the feature.
	NodeRequests *NodeRequestBroker
	// OpsChat 代理管理端「运维对话」的一次 RC:TxtMsg 往返：HTTP 侧发起/轮询，
	// channel 侧绑定发送者并把设备回包认领回来。Nil 关闭该功能。
	// 与 NodeRequests 一样是「一个实例、两端持有」，不能各建一个。
	OpsChat *OpsChatBroker
	// RouteResolver maps a virtual agent/node RongCloud id to its unified
	// shared-account delivery route. Nil keeps legacy per-node account sends.
	RouteResolver func(ctx context.Context, rcID string) DeliveryRoute
	// UnifiedAccount mirrors CLAW_UNIFIED_ACCOUNT for handler-side projections.
	UnifiedAccount bool
	// AgentMessages brokers cross-agent requests/replies (unified-account
	// RC:TxtMsg envelopes). HTTP starts/status-polls; the channel binds the
	// sender and claims agent_reply webhooks. Nil disables the feature.
	AgentMessages *AgentMessageBroker
	// GroupMirror supplies the database side of the `service=group` commands
	// (the RongCloud group APIs live in this package, the tables in the HTTP
	// layer). Nil disables the group commands.
	GroupMirror *GroupMirror
	// DiscussionRepository is the roundtable persistence layer (P2). The
	// service=discussion lifecycle actions (P4) drive it. Nil disables those
	// actions.
	DiscussionRepository *DiscussionRepository
	// SystemHostConfig loads the admin-configured discussion system host
	// (display name / avatar / node). Nil falls back to NOT_CONFIGURED.
	SystemHostConfig func(ctx context.Context) (DiscussionSystemHostConfig, bool, error)
	// Quota 是讨论组/群/聊天室的创建配额服务（T01 internal/quota）。挂在
	// discussionRuntime 上供 createRoundtableShell 硬校验；Nil 表示不启用
	// 配额（全部放行，不引入新的失败面）。
	Quota *quota.Service
	// DiscussionControlSink 在讨论运行时装配完成时被调用一次，把进程内控制门面
	// 交给 HTTP 侧（MCP 的 create/confirm/control 工具靠它驱动 v3 引擎，不走
	// 融云消息往返）。Nil 表示不暴露该能力。
	DiscussionControlSink func(*DiscussionControl)
	// DB 供 service=lobster / friend / user 的本地表读写（claw_lobster、
	// claw_im_users.wechat_openid、好友边归属反查）。这三块没有现成的 sqlc
	// 查询（新表 / 新列），因此直接在集成层用参数化 SQL 走 DBTX。
	// Nil 时三个 store 保持 nil，对应 service 回 503 而不是 panic。
	DB db.DBTX
	// AsrVoiceGate 是语音转写路径（ai/recognizeVoice）的开关闸门，HTTP 侧
	// 实时读 rongcloud_system_config 的 config_key='asr' 行（fail-closed：
	// 行不存在/损坏/读取失败一律按关闭）。返回 nil 放行，返回任意 error 拒绝
	// （回 4501 asr_disabled，见 asr_voice_gate.go）。Nil 表示未装配 = 不设闸
	// （行为与闸门引入前完全一致）。
	AsrVoiceGate func(ctx context.Context) error
}

func RegisterRongCloud(reg *channel.Registry, deps ChannelDeps) {
	reg.Register(TypeRongCloud, newRongCloudFactory(deps))
}

func newRongCloudFactory(deps ChannelDeps) channel.Factory {
	return func(cfg channel.Config) (channel.Channel, error) {
		creds, err := decodeCredentials(cfg.Raw, deps.Decrypt)
		if err != nil {
			return nil, err
		}
		logger := deps.Logger
		if logger == nil {
			logger = slog.Default()
		}
		client := newRongCloudAPIClient(creds.AppKey, creds.AppSecret, deps.APIBase, deps.HTTPClient, logger)
		routeFor := func(ctx context.Context, rcID string) DeliveryRoute {
			if deps.RouteResolver != nil {
				return deps.RouteResolver(ctx, rcID)
			}
			return DeliveryRoute{VirtualTargetID: rcID, TransportTargetID: rcID}
		}
		// The broker needs the credential-resolved system node id to send, which
		// only exists here — hence the bind rather than a constructor argument.
		if deps.NodeRequests != nil {
			systemNodeID := creds.SystemNodeID
			deps.NodeRequests.BindRouteResolver(routeFor)
			deps.NodeRequests.BindSender(func(ctx context.Context, toUserID, content string) error {
				route := routeFor(ctx, toUserID)
				target := toUserID
				if route.Enabled {
					if route.TransportTargetID != "" {
						target = route.TransportTargetID
					}
					content = string(InjectCommandRoute([]byte(content), route))
				}
				_, err := client.sendPrivateMessage(ctx, systemNodeID, target, objectNameCommand, content)
				return err
			})
		}
		// 运维对话走的是普通文本私聊，不是 command 通道：设备端 CLI 的
		// handle() 认 RC:TxtMsg，runStreamedTurn 收尾必回一条全文文本。
		// msgUID 要留下来和 chat_stream 帧的 request_message_id 对上。
		// 内容用 {content, opsAgent} 信封：opsAgent 让设备端把运维会话按
		// 「对端 + 入口 agent」分桶，并注入【运维对象】抬头（同机所有 agent
		// 共用一个 ops 账号，没有它设备端无从知道这轮在替谁运维）。
		if deps.OpsChat != nil {
			systemNodeID := creds.SystemNodeID
			deps.OpsChat.BindSender(func(ctx context.Context, toUserID, text, opsAgent string) (string, error) {
				return client.sendPrivateMessage(ctx, systemNodeID, toUserID, objectNameText, encodeOpsTextContent(text, opsAgent))
			})
			deps.OpsChat.BindUnifiedSender(func(ctx context.Context, delivery OpsChatUnifiedDelivery) (string, error) {
				return client.sendPrivateMessage(ctx, systemNodeID, delivery.ToUserID, delivery.ObjectName, delivery.Content)
			})
		}
		if deps.AgentMessages != nil {
			systemNodeID := creds.SystemNodeID
			deps.AgentMessages.BindSender(func(ctx context.Context, fromUserID, toUserID, content string) (string, error) {
				// Keep the request on the source owner's shared account so Web
				// clients read it from the normal RongCloud P2P history. Legacy
				// callers without a source transport keep the system-node fallback.
				from := fromUserID
				if from == "" {
					from = systemNodeID
				}
				return client.sendPrivateMessage(ctx, from, toUserID, objectNameText, content)
			})
			deps.AgentMessages.BindMirror(func(ctx context.Context, fromUserID, toUserID, content string) (string, error) {
				return client.sendPrivateMessage(ctx, fromUserID, toUserID, objectNameText, content)
			})
		}
		var discussionRuntime *discussionRuntime
		if deps.DiscussionRepository != nil {
			discussionRuntime = newDiscussionRuntime(deps.Queries, deps.DiscussionRepository, client, creds.SystemNodeID, logger)
			discussionRuntime.routeFor = routeFor
			discussionRuntime.systemHostLoader = deps.SystemHostConfig
			// P5：创建编排与 recommendRoles 的 broker 都挂在 runtime 上。
			// nodeOwner 按「融云好友边」列用户归属节点（node_claim 语义的反向）：
			// 好友列表里的 rc 账号经 GetRongCloudNodeByRongCloudUserID 映射回
			// 节点行。机器主节点 ai_type 为空 → 无讨论能力位，天然不进 eligible。
			creation := newRoundtableCreationService(deps.Queries, client)
			creation.hostLoader = deps.SystemHostConfig
			if deps.UnifiedAccount && deps.DB != nil {
				creation.nodeOwner = unifiedNodeOwner(deps.Queries, deps.DB)
			} else {
				creation.nodeOwner = friendEdgeNodeOwner(deps.Queries, client, logger)
			}
			creation.routeFor = routeFor
			discussionRuntime.attachRoundtable(creation, deps.NodeRequests)
			// P7：v3 交互轮次引擎就绪。interactiveEnabled 是 getWorkflowCapabilities
			// 翻到 [2,3] 的唯一开关；workflowAvailable 让创建编排用同一个开关判定
			// user_confirmed 是否可跑 —— 二者必须同源，否则会出现「能力已宣告但
			// 创建被拒」或反过来「创建放行但前端不敢用」的错位。
			discussionRuntime.interactiveEnabled = true
			creation.workflowAvailable = discussionRuntime.roundtablePolicyAvailable
			// 配额服务（Nil 放行）：空组直建 / 群创建 / 聊天室创建三入口共用。
			discussionRuntime.quota = deps.Quota
			creation.quota = deps.Quota
			// 进程内控制门面：MCP 侧建组/确认/推进都走它，与 C 端同一套 action。
			if deps.DiscussionControlSink != nil {
				deps.DiscussionControlSink(newDiscussionControl(discussionRuntime, logger))
			}
		}
		// 讨论组闲聊与普通群组的「按序发言」中继（服务端仲裁，替代客户端扇出）。
		// groupMirror 由 HTTP 层注入，群中继用它读成员镜像。
		var relayHub *chatroomRelayHub
		if discussionRuntime != nil {
			relayHub = newChatroomRelayHub(discussionRuntime)
			relayHub.groupMirror = deps.GroupMirror
		}
		// service=user/friend/lobster 的本地表读写（*_command.go 里的 store）。
		// 没配 DB 时三者保持 nil，对应 service 回 503 —— 与 group/discussion
		// 「未装配即降级」的语义一致。
		systemHandler := newSystemHandler(client, creds.SystemNodeID, logger, deps.Queries, deps.Registry, deps.NodeRequests, deps.GroupMirror, discussionRuntime, relayHub)
		systemHandler.unifiedAccount = deps.UnifiedAccount
		systemHandler.dbtx = deps.DB
		systemHandler.routeFor = routeFor
		// ASR 语音转写闸门（ai/recognizeVoice）：nil = 未装配不设闸。
		systemHandler.voiceGate = deps.AsrVoiceGate
		if deps.DB != nil {
			systemHandler.lobsterStore = NewLobsterStore(deps.DB)
			systemHandler.friendStore = NewFriendStore(deps.DB, client, logger)
			// 「加 AI 节点为好友」的审批表（migrations/603）。与 friendStore
			// 分开装配：friendStore 只服务好友边归属投影，审批状态在这张表里。
			systemHandler.friendRequests = NewFriendRequestStore(deps.DB, logger)
			systemHandler.userStore = NewUserStore(deps.DB)
			// 真人资料的权威来源（claw_im_users）：getProfiles 优先读它，镜像只兜
			// 节点账号。见 user_profiles_command.go 文件头的 2026-11-20 修订。
			systemHandler.humanProfiles = loadHumanProfiles(deps.DB)
			// Web 扫码登录的确认表（migrations/604）。签发/兑换在 HTTP 侧
			// （internal/handler/claw_web_qr_login.go），移动端确认走这里。
			systemHandler.webLoginSessions = NewWebLoginSessionStore(deps.DB, logger)
			// 融云会话号映射（migrations/605）。客户端「个人资料 → 发消息」会
			// 先 save 一次，没有它每次都 404（见 conversation_command.go）。
			systemHandler.conversations = NewConversationStore(deps.DB)
			// 运行时可观测的装配证据：这一行出现，才说明 service=user/friend/
			// lobster/conversation 走的是真表而不是 503 兜底（见
			// im_service_commands_test.go 的 TestFactoryAttachesTheLocalStoresOnlyWhenDBIsProvided）。
			logger.Info("rongcloud: local IM services enabled (service=user/friend/lobster/conversation)")
		} else {
			logger.Warn("rongcloud: local IM services disabled (ChannelDeps.DB is nil) — service=user/friend/lobster/conversation will reply 503")
		}
		var chatroomInterject chatroomInterjectHook
		if discussionRuntime != nil {
			chatroomInterject = newChatroomInterjectHook(discussionRuntime)
		}
		return &rongcloudChannel{
			cfg:               cfg,
			creds:             creds,
			client:            client,
			systemHandler:     systemHandler,
			registrar:         deps.Registrar,
			handler:           cfg.Handler,
			opsChat:           deps.OpsChat,
			chatroomInterject: chatroomInterject,
			agentMessages:     deps.AgentMessages,
			logger:            logger,
		}, nil
	}
}
