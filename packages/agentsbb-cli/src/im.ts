import { writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { ARGV_PROMPT_MAX_CHARS } from "./agents.js";
import { acpTurnSpecFor } from "./agent-acp-providers.js";
import { collectProducedArtifacts, snapshotWorkdir, type ProducedArtifact, type WorkdirSnapshot } from "./artifacts.js";
import type { ActivityStep } from "./agent-activity.js";
import type { AnsweredTurn, AnsweredTurnStore } from "./answered-turns.js";
import { decodeCommandContent, encodeCommandResult } from "./protocol.js";
// WEB-079：用户随文字一起发的图片，下载到本地后把路径注入 prompt。
import { buildImagePrompt, downloadImages } from "./image-input.js";
import {
  buildDiscussionCancelAck,
  parseDiscussionCancelRequest,
  type DiscussionCancelRequest,
} from "./discussion-cancel.js";
import { buildChatStreamFrame, encodeChatStreamWireFrames, parseChatStopRequest, type ChatStreamStatus, type ChatStreamTimelineEntry } from "./chat-stream.js";
import { buildHtmlCard, extractHtmlFence, htmlReviseFromFilePrompt, htmlRevisePrompt } from "./cards.js";
import {
  buildPermissionCard,
  buildQuestionCard,
  mapAcpOptionsToChoices,
  parseNativeQuestionToolInput,
  parsePermissionMarkers,
  parseQuestionMarkers,
  PERMISSION_PROTOCOL_INSTRUCTION,
  QUESTION_PROTOCOL_INSTRUCTION,
  type ParsedPermission,
  resolvePermissionOptionId,
  stripPermissionMarkers,
  stripQuestionMarkers,
  type InteractionReply,
  type PendingInteraction,
  type PermissionInteractionRequest,
  type QuestionInteractionRequest,
} from "./interaction.js";
import { buildAutoContinuationPrompt, classifyTurnError, describeTurnError, TurnIncompleteError } from "./turn-error.js";
import {
  buildModelCatalogResponse,
  buildAgentDefaultModelResponse,
  EMPTY_MODEL_CATALOG,
  parseAgentDefaultModelRequest,
  parseModelCatalogRequest,
  type AgentDefaultModelRequest,
  type DiscussionModelCatalog,
  type ModelCatalogRequest,
} from "./model-catalog.js";
import {
  buildDeviceStatusReport,
  buildRuntimeDiagnostics,
  isStaleDeviceStatusRequest,
  parseDeviceStatusRequest,
  sessionsFromTable,
  type DeviceStatusRequest,
} from "./device-status.js";
import {
  buildRuntimeRecoveryResponse,
  parseRuntimeRecoveryRequest,
  type RuntimeRecoveryAction,
  type RuntimeRecoveryRequest,
  type RuntimeRecoveryResult,
} from "./runtime-recovery.js";
import {
  buildRoleRecommendPrompt,
  buildRoleRecommendationError,
  buildRoleRecommendationResponse,
  parseRoleRecommendRequest,
  parseRoleRecommendationOutput,
  ROLE_RECOMMEND_ACTION,
  ROLE_RECOMMEND_TURN_TIMEOUT_MS,
  STALE_ROLE_RECOMMEND_REQUEST_MS,
} from "./role-recommend.js";
import {
  buildTitleSummarizeError,
  buildTitleSummarizePrompt,
  buildTitleSummarizeResponse,
  parseTitleOutput,
  parseTitleSummarizeRequest,
  STALE_TITLE_SUMMARIZE_REQUEST_MS,
  SUMMARIZE_TITLE_ACTION,
} from "./title-summarize.js";
import { formatUseModelAck, parseUseModelCommand, routeInCatalog, type UseModelCommand } from "./use-model.js";
import { isNewSessionCommand, newSessionAck } from "./session-command.js";
import type { UserModelStore } from "./user-models.js";
import type { AgentDefaultModelStore } from "./agent-default-model.js";
import {
  behaviorPromptFor,
  decidePrivateChat,
  type PermissionSnapshot,
  type PrivateGateReason,
} from "./agent-permissions.js";

// Inbound message shape normalized from the IM SDK listener.
export interface InboundIMMessage {
  objectName: string;
  fromUserId: string;
  toUserId: string;
  targetId: string;
  conversationType: number;
  content: string;
  // RongCloud's per-message UID, when the SDK provides one. 融云 re-delivers the
  // full offline history on every reconnect (the Node shim has no IndexDB, so
  // the SDK cannot record what it already synced), so the run loop uses this to
  // act on each message exactly once.
  messageUId?: string;
}

// 已读回执的「该不该回、回给谁、走哪条通道」判定。
//
// 融云不替客户端回执：web 端发单聊/群聊消息时带 needReceipt，人类气泡要等
// 收件端回调回执接口才会从「未读」翻成「已读」。一个只收不回的 AI 节点，会让
// 每次提问都永远停在「未读」——这正是本次要修的问题。
//
// 抽成纯函数是为了能脱离 imlib 单测（imlib 只在浏览器/Node 运行时可用）。
// 返回 null 表示不回执。
export type ReadReceiptPlan =
  | { channel: "private"; targetId: string; messageUId: string; sentTime: number }
  | { channel: "group"; conversationType: 3; targetId: string; messageUId: string };

export interface ReadReceiptCandidate {
  messageUId?: string;
  /** 发送方是否要求回执（web 端单聊/群聊发送时置 true）。 */
  needReceipt?: boolean;
  /** 融云 MessageDirection：1=己方发送，2=接收。 */
  messageDirection?: number;
  senderUserId?: string;
  targetId?: string;
  conversationType?: number;
  sentTime?: number;
}

export function planReadReceipt(
  msg: ReadReceiptCandidate,
  selfUserId?: string,
): ReadReceiptPlan | null {
  // 没有 needReceipt 就不回。融云只在单聊/群聊允许该标记（聊天室本就没有
  // 已读能力），而 AI 节点之间的 relay / chat_stream 帧也不带它——顺势把
  // 群内「每个节点对彼此的每一帧都回一次回执」的 N² 回执风暴挡在门外。
  if (!msg.messageUId || msg.needReceipt !== true) return null;
  // 多端同步会把本端发出的消息回推；给自己的消息回执没有意义。
  if (msg.messageDirection === 1) return null;
  if (selfUserId && msg.senderUserId === selfUserId) return null;
  if (!msg.senderUserId || !msg.targetId) return null;
  if (msg.conversationType === 1) {
    return {
      channel: "private",
      targetId: msg.senderUserId,
      messageUId: msg.messageUId,
      sentTime: Number(msg.sentTime || 0),
    };
  }
  if (msg.conversationType === 3) {
    return {
      channel: "group",
      conversationType: 3,
      targetId: msg.targetId,
      messageUId: msg.messageUId,
    };
  }
  return null;
}

// Thin transport over @rongcloud/imlib-next so the dispatcher stays testable.
// The production adapter is wired in run.ts (Task 8); tests use an in-memory fake.
export interface IMTransport {
  connect(appKey: string, token: string): Promise<void>;
  sendMessage(toUserId: string, objectName: string, content: string): Promise<void>;
  // Sends into an arbitrary conversation (1 private / 3 group / 4 chatroom).
  // chat_stream frames for group/chatroom relay turns ride this; private
  // streams keep using sendMessage (conversationId === peer user id).
  sendMessageTo?: (
    conversationType: 1 | 3 | 4,
    targetId: string,
    objectName: string,
    content: string,
  ) => Promise<void>;
  onMessage(cb: (msg: InboundIMMessage) => void): void;
  disconnect(): Promise<void>;
  // The IM user this transport is connected as, once connected. Needed to
  // drop the node's own echoed messages (see MessageDispatcher.handle).
  getSelfUserId?: () => string | undefined;
}

export interface DispatcherDeps {
  send: (toUserId: string, objectName: string, content: string) => Promise<void>;
  // This node's own RongCloud user id. 融云会把客户端自己发出的消息同步回本端
  // （多端同步），而 Node 环境没有 IndexDB，SDK 无法去重：节点于是把自己的回复
  // 当成新的用户提问，无限自问自答，把该会话的队列（每会话并发 1、队列深 1）
  // 长期占满，真实请求（含模型目录请求）被挤掉或丢弃。
  selfUserId?: string;
  // Enumerates this node's model catalog for the web's 设备管理 → 默认模型 panel.
  // Omitted (or resolving to an empty catalog) still answers the request, so
  // the panel degrades to "use the node default model" instead of hanging.
  loadModelCatalog?: (force?: boolean) => Promise<DiscussionModelCatalog>;
  // 按用户持久化的模型偏好（见 user-models.ts）。用户在私聊里发
  // `/use-model <provider>/<model>` 时写进来的就是它，下一轮该用户的 turn
  // 从它取模型。省略时 `/use-model` 只回一句「本节点不支持」，不会静默吞掉
  // 命令、也不会把命令当提问送进 agent。
  userModels?: UserModelStore;
  // 主人给这台 agent 设置的**默认对话模型**（见 agent-default-model.ts）。
  // web 的通讯录 → 智能体详情 →「默认模型」通过 protocol v2 的
  // discussion_agent_default_model_request 写到这里；群聊 / 单聊 / 讨论组
  // 三条路径在轮次没显式带 model 时都用它。省略时该请求回 error，不静默吞。
  agentDefaultModel?: AgentDefaultModelStore;
  // 默认模型刚被改写：让模型目录缓存失效，面板保存后立刻回显新值。
  onDefaultModelChanged?: () => void;
  // Probes / repairs this node's local agent runtime for the web's
  // 设备详情 → 一键唤醒 (see runtime-recovery.ts). Omitted -> the request is
  // still answered, with an honest probe_failed, so the browser never hangs.
  probeRuntime?: (action: RuntimeRecoveryAction) => Promise<RuntimeRecoveryResult>;
  // Echoed back in the response's data.agent so the web can show which runtime
  // it was talking to. Purely informational.
  agentName?: string;
  /**
   * 机器级运维助手（每机一个 ops 账号）的「本轮运维对象」注入。
   *
   * 为什么需要：per-agent 运维账号退役后，同机所有智能体的运维入口都指向
   * 同一个 ops 账号 —— 融云私聊的对端只有一个，入口信息在 IM 层就丢了。
   * 模型只能从这一轮的消息里知道「现在该动谁」，所以由 run.ts 在派发前注入
   * `【运维对象】X` 抬头并落盘作用域（见 ops-scope.ts）。
   *
   * 返回注入后的 prompt；返回 null 表示本轮跳过（不加抬头）。省略 = 不是
   * 机器级 ops，行为与之前完全一致。
   */
  scopeOpsTurnText?: (text: string, entryAgent?: string) => string | null;
  // 设备详情页「系统健康状态 / 会话列表」的数据来源（见 device-status.ts）。
  // 会话表来自 agent-sessions：sessionKey → agent 会话 id。用**函数**而不是对象，
  // 因为 dispatcher 在 run.ts 里先于 agentSessions 构造（同一份快照要等它建好）。
  loadAgentSessions?: () => Record<string, string>;
  // 面板上显示的设备端版本号。省略时回空串（面板会隐藏那一行），
  // 由 run.ts 传 CLI 自身版本 —— im.ts 不该自己读 package.json。
  nodeVersion?: string;
  // Streams a chat_stream frame into a conversation (1 private / 3 group /
  // 4 chatroom). The web renders these incrementally (chat-stream.ts there);
  // when omitted the dispatcher degrades to the old single-shot reply.
  sendStream?: (
    conversationType: 1 | 3 | 4,
    conversationId: string,
    objectName: string,
    content: string,
  ) => Promise<void>;
  // The RongCloud user id of THIS node (stream frames carry node_id = self).
  // Falls back to selfUserId when omitted.
  nodeId?: string;
  // Directory for the html_revise scratch file (see writeReviseSource). Wired
  // by run.ts to the agent's working directory so the file lands inside the
  // workspace the agent may read; falls back to the OS temp dir when omitted.
  reviseSourceDir?: string;
  // agent 的工作目录。设了它才会做「本轮产出了哪些文件」的采集（见
  // artifacts.ts）：一轮开始前拍快照、结束后取差集。省略即不采集。
  artifactDir?: string;
  // 把采集到的文件送上服务端，返回可被 web 引用的地址。省略、抛错或返回
  // undefined 都只意味着「这个文件没上去」，绝不影响正常回合。
  uploadArtifact?: (artifact: ProducedArtifact) => Promise<UploadedArtifact | undefined>;
  // 已答轮次台账（见 answered-turns.ts）。服务端按 request_id 重派时，命中
  // 台账就只补帧、不再跑一遍 agent —— 融云重连重放的是**新消息**（新
  // messageUId），run.ts 的 UID 去重拦不住它。省略 -> 退化成旧行为（重跑）。
  answeredTurns?: AnsweredTurnStore;
  // 权限快照读取（supervisor 轮询落盘的那份，见 agent-permissions.ts）。
  // 省略 -> 不做私聊闸门，行为与升级前完全一致（旧版 CLI / 测试）。
  permissionSnapshot?: () => PermissionSnapshot | null;
  // 本节点在**服务端**的 node_id —— 权限快照按它索引。注意不要和上面的
  // `nodeId`（= 本节点的融云 user id，用于流帧）混用，两者不是同一个 id。
  permissionNodeId?: string;
}

/** 一个已经落到服务端的产出文件。 */
export interface UploadedArtifact {
  /** 站点相对的 API 路径（/api/claw/files/<key>），由 web 端补自己的前缀。 */
  url: string;
  name: string;
  size: number;
  /** MIME，web 据此决定用 iframe / 图片 / 下载哪种方式打开。 */
  type: string;
}

/** 一轮 turn 的附加指令（目前只有行为规范 + 中止信号）。 */
export interface TurnOptions {
  /**
   * 本轮要注入到**指令层**的行为规范。只有私聊会带：群聊/讨论组/聊天室的行为
   * 准则由服务端拼进 role_prompt，设备端重复注入会白烧上下文还可能被复述。
   */
  behaviorPrompt?: string;
  /**
   * 中止本轮（kill 掉 agent 子进程）。目前只有角色推荐用：
   * 同一节点上「新的推荐请求覆盖旧的」—— 旧的即使跑完，服务端也早就放弃，
   * 白占一份上游额度还会拖慢新的那一轮（见 handleRoleRecommend）。
   */
  signal?: AbortSignal;
  /**
   * 本轮 agent 回合的墙钟超时（毫秒）。**可选**：常规对话轮不传 —— 单轮没有
   * 总时长上限，收尾由无进展停滞守卫负责（见 PRIVATE_TURN_STALL_MS /
   * PRIVATE_TURN_SILENT_STALL_MS）。角色推荐必须传：服务端只等 60s 就作废
   * 这一批，设备端久跑只会留下僵尸回合跟下一轮抢额度（见 roleRecommendTurnTimeoutMs）。
   */
  timeoutMs?: number;
  /**
   * 精简回合：把 opencode `build` agent 的系统提示换成"只输出 JSON"、工具全关。
   *
   * 只给「问一句、拿一段 JSON」的短回合用（角色推荐）。默认 build agent 的系统
   * 提示 + 15 个工具定义 + 技能清单共 2.9 万 token，与本任务毫无关系却每轮都要
   * prefill 一遍 —— 上游越慢，这笔固定开销越致命（2026-11-12 实测：29,397 →
   * 1,722 输入 token，单轮 27s → 14s）。
   */
  lean?: boolean;
  /**
   * 发言回合的精简提示（讨论组 / 群聊 / 聊天室）：只替换 opencode `build` 的
   * 系统提示，工具照旧。见 DeviceOpencodeConfigOpts.terse。
   *
   * 与 `lean` 分开是因为这两类回合的产品语义不同：推荐回合只要一段 JSON（可以
   * 关工具），讨论/群聊回合要"按角色说话"但用户仍可能让它动手做事（不能关工具）。
   */
  terse?: boolean;
  /** 上游用量回调（只有 serve 模式能拿到），用于把「为什么慢」写进日志。 */
  onUsage?: (usage: { inputTokens: number; outputTokens: number; reasoningTokens: number }) => void;
  /**
   * 单聊二次确认：ACP agent 收到权限请求时通过此回调抛出。由 runStreamedTurn
   * 设置，向用户发 permission 卡片并在点选后经 replyOptionId 回写。未设置 =
   * 维持自动批准（群聊/讨论组/运维）。
   */
  onPermissionRequest?: (req: {
    id: string;
    permission: string;
    choices: Array<{ optionId: string; label: string; reply: "once" | "always" | "reject" }>;
    replyOptionId: (optionId: string) => void;
    reject: () => void;
  }) => void;
}

export interface TurnRunner {
  runTurn: (prompt: string, model?: string, sessionKey?: string, opts?: TurnOptions) => Promise<string>;
  // Streaming variant: same contract as runTurn plus per-chunk deltas of the
  // answer as the agent produces them. Optional: dispatchers fall back to
  // runTurn when absent (tests / agents without stdout streaming).
  runTurnStreamed?: (
    prompt: string,
    model: string | undefined,
    // 三个参数都是「最新全量的一部分」：正文增量、思考流增量、过程流快照。
    // 分开传而不是合成一个对象，是为了让调用方（run.ts 的 onChunk /
    // onReasoningChunk / onActivity）各自只需管自己那一摊。
    onDelta: (delta: string, reasoningDelta?: string, activity?: ActivityStep[]) => void,
    signal?: AbortSignal,
    sessionKey?: string,
    opts?: TurnOptions,
  ) => Promise<string>;
  /**
   * 忘掉某个会话键的 agent 会话 id：下一轮从新会话开始（用户发「新开会话」时用）。
   *
   * 只清映射、不删 agent 自己的会话文件 —— 各家把会话存在自己的目录里，删了
   * 就再也找不回来，而用户要的是「这段对话从这里重新开始」，不是「销毁历史」。
   * 可选：测试里的假 TurnRunner 不实现也不影响其它路径。
   */
  clearSession?: (sessionKey: string) => void;
  /**
   * 忘掉**同一个会话 id** 在所有形态（单聊/群聊/聊天室/讨论组）下的会话，
   * 返回清掉的条数。
   *
   * 群聊/讨论组里用户发「新开会话」时由服务端下发：房间里既有闲聊中继的
   * cm-chatroom-<id>，也有正式圆桌的 cm-discussion-<id>，只清一种会出现
   * 「闲聊是新的、讨论还记着旧的」。
   */
  clearSessionsForConversation?: (conversationId: string) => number;
}

// 一轮 your_turn 的会话形态。三种场合共用同一条 IM 命令：//   - group    普通群组（融云 group）闲聊的按序中继，服务端提示词就是
//              「这是普通群聊的一次自由对话…」；
//   - chatroom 聊天室（讨论组的非讨论态）闲聊的按序中继，提示词同构；
//   - discussion v3 圆桌讨论的正式轮次，role_prompt 是角色人设。
// 三者的提示词必须分开：旧版本一律盖上「[discussion] … Answer as this node
// in the discussion.」抬头，agent 于是在普通群聊里也当自己是圆桌成员等主持
// 人发题，把群里的问题答成「等待主题发布」。
export type TurnVenue = "private" | "group" | "chatroom" | "discussion";

// 服务端闲聊中继的提示词恒以这个抬头开头（server chatroom_relay.go 的
// buildPrompt：普通群聊与聊天室用同一段格式，"[group chat] <scope>：…"）。
// v3 圆桌讨论的 role_prompt 是操作者的 人设提示词 + 角色人设，不带它。
// conversation_type 区分不开中继与讨论（都是 4），只能看提示词本身。
const RELAY_PROMPT_PREFIX = "[group chat] ";

export function resolveTurnVenue(
  conversationType: number | undefined,
  rolePrompt: string,
): TurnVenue {
  const isRelayPrompt = rolePrompt.trimStart().startsWith(RELAY_PROMPT_PREFIX);
  if (conversationType === 1) return "private";
  if (conversationType === 3) return "group";
  if (conversationType === 4) return isRelayPrompt ? "chatroom" : "discussion";
  // 缺 conversation_type 的老协调器：只剩提示词可判。
  return isRelayPrompt ? "chatroom" : "discussion";
}

// 一轮发言绑定的 agent 会话键：同一形态 + 同一会话 id 才共享上下文。
// 不带键时（openclaw）所有形态挤在同一个主会话里，讨论组的共识会被群聊继承。
export function turnSessionKey(venue: TurnVenue, conversationId: string): string {
  return `cm-${venue}-${conversationId}`;
}

/**
 * 服务端**按序派发**的轮次需要流式心跳：服务端每收到一条 relay_ping_<requestId>
 * 就把该轮的 deadline 推到「现在 + 空闲窗口」，心跳在就永不超时。
 *
 * 讨论组与群聊/聊天室中继都按序推进，一个人没说完不该让下一位开跑，所以都要
 * 心跳；私聊是即时应答，没有别人排队等它。
 *
 * ⚠️ 判据**不能**写成 requestId.startsWith("relay_")：闲聊中继的轮次 id 以
 * relay_ 开头，讨论组的轮次 id 是服务端生成的 UUID。按前者判会让讨论组整场
 * 不发心跳，服务端只剩派发时定死的墙钟 —— 设备还在流式产出也被判「响应超时」，
 * 重试、跳过，最后主持人汇总同样超时，整场讨论以 summary_failed 收场
 * （线上 2026-10-22）。
 */
export function turnNeedsHeartbeat(venue: TurnVenue): boolean {
  return venue !== "private";
}

// html_revise 要把上一版 HTML 交给 agent。内嵌进提示词最省事，但页面一大就超过
// agents.ts 的 argv 上限，整轮退化到 stdin —— codex/opencode/hermes 对 stdin
// 一律拒绝或挂起，只能空转到 120s 超时，用户看到「生成失败: agent turn timeout
// after 120000ms」。所以超限时改成落盘：提示词只留路径，agent 自己去读。
// 落在 reviseSourceDir（run.ts 接的是 agent 的工作目录，保证在它可读范围内），
// 缺省退到系统临时目录。用完即删 —— 交给调用方 cleanup()。
export function writeReviseSource(
  dir: string | undefined,
  cardId: string,
  html: string,
): { path: string; cleanup: () => void } {
  // cardId 目前只可能是本进程生成的 `card-<ts>-<rand>`，但仍按不可信输入处理：
  // 它要参与文件名，绝不能让 `..` / 分隔符把文件写出目标目录。
  const safeId = cardId.replace(/[^A-Za-z0-9_-]/g, "_");
  const path = join(dir ?? tmpdir(), `cm-revise-${safeId}.html`);
  writeFileSync(path, html, "utf8");
  return {
    path,
    cleanup: () => {
      try {
        rmSync(path, { force: true });
      } catch {
        // 删不掉就算了：临时文件残留无害，不能因此打断这一轮。
      }
    },
  };
}

// The web's 默认模型 panel aborts after 8s (15s while the node looks offline),
// so an answer sent later than this can only be wasted — and answering a whole
// replayed offline backlog at once is what trips RongCloud's send rate limit.
const STALE_MODEL_CATALOG_REQUEST_MS = 30_000;

// The web waits 8s for a probe and 20s for a recover, so a replay older than
// this can no longer be delivered to anyone waiting — skip it instead of
// spending an install + a 20s agent spawn on it.
const STALE_RUNTIME_RECOVERY_REQUEST_MS = 60_000;

// chat_stream 帧的最小发送间隔：融云自定义消息有每秒条数限频（20604
// SEND_FREQUENCY_TOO_FAST），逐 token 发帧必然触发；快照帧按此间隔节流，
// 攒下的内容由下一帧或终帧补全（快照语义使丢帧无害）。
// ⚠️ 实测：500ms（2 条/秒）在同一账号还发卡片/命令回包时仍被全量 23406 拒绝。
// 放宽到 900ms，并把失败重试放进 emit —— 帧是全量快照，少发一帧只影响流畅度，
// 但终帧发不出去前端就会永远停在「正在思考」。
const STREAM_FRAME_INTERVAL_MS = 900;
// 正文增量帧的间隔。上面那个 900ms 是给**全量快照**定的：思考流一帧要重发
// 整段 reasoning（实测 glm-5.2 单轮 4~20k 字），5 帧/秒既会撞融云限频，也会
// 把消息体放大几十倍。正文不是这样：它只在最后几秒密集生成，且这一档帧**不带**
// 思考/过程流（见 sendDelta 的 sideChannels），单帧只有正文本身，几百字节。
// 所以正文可以单独走短窗口 —— 这是「agent 吐什么就实时输出什么」，不是伪流式
// 回放：帧里是真增量，只是把合并粒度从 900ms 收到 200ms（≈5 帧/秒）。
const STREAM_TEXT_FRAME_INTERVAL_MS = 200;
// 终帧补发前的间隔：足够让第一份走完 IM 链路，又不至于让用户多等。
const TERMINAL_RESEND_GAP_MS = 600;
// 私聊轮次**不再有固定墙钟**（2026-11-19：取消单轮超时限制）——原 600s 兜底
// 墙钟（PRIVATE_TURN_TIMEOUT_MS，对齐服务端 relayTurnTimeoutFloor）已删除：
// 长任务（深思考、装依赖、多步工具链）只要还在推进就不该被总时长掐掉。
// 现在唯一的收尾判据是下面的「无进展停滞守卫」，分两档窗口：
/**
 * 「说了话之后停滞」窗口：**已经产出过正文**之后，连续这么久没有任何新进展
 * （正文增量 / 思考增量 / 工具步骤都算进展），就判定这一轮卡死了。
 *
 * 最常见的卡死形态是**模型说了半句之后彻底不动**（2026-11-17 现场：运维回了
 * 一句「要操作哪个智能体」就挂住）——这个窗口要明显短于下一档，让用户尽早
 * 看到终态而不是继续转圈。
 */
export const PRIVATE_TURN_STALL_MS = 240_000;
/**
 * 「全程无产出停滞」窗口：一个字都还没输出、且连续这么久没有任何进展
 * （没有正文、没有思考、没有工具步骤），才判定这一轮挂死。取 600s 与服务端
 * 群聊中继保底（relayTurnTimeoutFloor）同一量级：真正完全沉默的挂死轮次，
 * 最坏也只比原墙钟多等一会；而工具步骤 / 思考流任一路还在上报的轮次，
 * 现在可以无限跑下去（装依赖、长命令、深思考不再被误杀）。
 */
export const PRIVATE_TURN_SILENT_STALL_MS = 600_000;
/**
 * 「工具有明确在跑」窗口（WEB-39，2026-11-25）。
 *
 * 停滞守卫只认识「增量」：正文 / 思考 / 工具步骤有新事件才算进展。可工具一旦
 * 开始执行，**在它返回之前本来就不会有任何增量** —— codex 的 exec 命令、装依赖、
 * 跑构建这类动辄几分钟的步骤，中途一个字都不吐。于是「运维查 codex 版本/配置」
 * 这种正常长命令会被判成卡死：240s 一到就中止，前端看到的是
 * 「本轮执行超时，已中止。请重试，或把问题拆小一点。」
 *
 * 判据改为用工具自己的 `startedAt`：只要还有一步处于 running（有明确的
 * 「开工了、还没结束」证据），就按这个长窗口算，而不是按增量窗口。
 * 彻底挂死（命令等 stdin 之类）由用户 chat_stop / 服务端取消收拾 —— 宁可让
 * 长任务跑完，也不要在用户正等结果时把它掐掉。
 */
export const PRIVATE_TURN_TOOL_RUNNING_STALL_MS = 1_800_000;

/** 机器级运维轮在 prompt 前注入的作用域抬头（见 ops-scope.ts 的 opsScopeHeader）。 */
const OPS_SCOPE_PROMPT_PREFIX = "【运维对象】";

/**
 * 运维轮**不再受无进展停滞守卫自动中止**（WEB-039 第三次修复，2026-11-26）。
 *
 * 前两轮先后加了「工具有 running 步骤时 30 分钟」和「运维轮 15 分钟」两档窗口，
 * 回归仍报「运维老是超时」。原因是识别链路不可靠：私聊守卫拿到的
 * `conversationId` 是**发送方用户 id**，不是 ops 节点 id，`_ops/ops_/om_` 兜底
 * 恒不命中；一旦消息没带 `opsAgent`（老会话、会话名被改、服务端代理链路），
 * 运维轮就退回 240s/600s 被掐，哪怕它正在跑一条几分钟的命令。
 *
 * 与其继续调窗口，直接让运维轮豁免停滞守卫：运维本来就是几分钟级的重活
 * （装依赖、跑构建、批量检查），长命令期间没有增量是常态；它的「停不下来」
 * 风险由用户显式「停止」和服务端取消兜住 —— 等错了只是慢，掐早了要用户
 * 重跑那几分钟的命令。
 */
export function isOpsTurn(input: {
  opsAgent?: string | null;
  conversationId?: string;
  /** 本轮实际交给 agent 的 prompt；机器级 ops 会带作用域抬头。 */
  prompt?: string;
  /** 私聊会话键；运维入口带 entryAgent 时会按 `#<agent>` 分桶。 */
  sessionKey?: string;
}): boolean {
  if (input.opsAgent && input.opsAgent.trim() !== "") return true;
  if (input.prompt?.trimStart().startsWith(OPS_SCOPE_PROMPT_PREFIX)) return true;
  // privateSessionKey 只有运维入口才带 `#<agent>` 分桶后缀；普通私聊不带。
  if (/#[^#]+$/.test(input.sessionKey ?? "")) return true;
  const id = input.conversationId ?? "";
  return /_ops$/.test(id) || id.startsWith("ops_") || id.startsWith("om_");
}

/**
 * 停滞守卫的判定（纯函数，便于单测）。
 *
 * 判据只看「有没有进展」，不看总时长：
 *   - 运维轮（`opsTurn`）：**永不自动中止**，收尾只认用户停止 / 服务端取消（见上）；
 *   - 有工具正在跑（`runningToolMs` > 0）：按 PRIVATE_TURN_TOOL_RUNNING_STALL_MS
 *     判，工具执行期间没有增量是常态（见上）；
 *   - 已产出过正文：连续 stallMs（默认 PRIVATE_TURN_STALL_MS）无进展 → 掐；
 *   - 全程无产出：连续 PRIVATE_TURN_SILENT_STALL_MS 无进展 → 掐（serve 悬挂、
 *     HTTP 挂死这类「零输出僵死」的兜底；工具步骤 / 思考流任一路在动就不算停滞）。
 */
export function shouldAbortStalledTurn(input: {
  aborted: boolean;
  terminalSent: boolean;
  producedText: boolean;
  idleMs: number;
  stallMs?: number;
  /** 仍在运行的工具已经跑了多久（ms）；undefined/0 = 当前没有跑着的工具。 */
  runningToolMs?: number;
  /** 运维轮：豁免停滞守卫，不会被自动判超时。 */
  opsTurn?: boolean;
}): boolean {
  if (input.aborted || input.terminalSent) return false;
  // WEB-039：运维轮豁免。放在 runningToolMs 分支之前，确保 activity=0 的
  // 运维轮和长工具步骤都不会再被任何时间窗口掐断。
  if (input.opsTurn) return false;
  if (input.runningToolMs !== undefined && input.runningToolMs > 0) {
    return input.runningToolMs >= PRIVATE_TURN_TOOL_RUNNING_STALL_MS;
  }
  const windowMs = input.producedText
    ? (input.stallMs ?? PRIVATE_TURN_STALL_MS)
    : PRIVATE_TURN_SILENT_STALL_MS;
  return input.idleMs >= windowMs;
}

/**
 * 私聊超时占位文案（修复③）：群聊有服务端 relayTurnFailedNote 兜底，私聊
 * 完全由设备端执行 —— 超时后必须回一条明确占位，发送方 UI 才能落定。
 */
export function privateTurnTimeoutNotice(agent: string): string {
  return `（${agent} 本轮响应超时，请重试）`;
}
// 流式心跳间隔：比服务端轮次超时（默认 60s）短一个量级，服务端每收到一次
// 心跳就把该轮 deadline 重置成完整超时 —— 只要流还在动就永不超时。
const STREAM_PING_INTERVAL_MS = 15_000;

/** 一个在飞的流式轮次。见 MessageDispatcher.activeStreams。 */
interface ActiveStream {
  controller: AbortController;
  requestMessageId: string;
  conversationType: 1 | 3 | 4;
  conversationId: string;
  /**
   * 「安静中止」：被服务端 `discussion_cancel` 掐掉的轮次不再回 command_result。
   *
   * chat_stop 要回 onError 的结果帧（前端靠它落定气泡），但讨论取消相反 ——
   * 房间已经进入 cancelled 终态，此时再补一条 error 回执只会被服务端当成
   * 「这一轮失败」记进时间线，用户看到的就是「已停止」下面又冒一条红色失败。
   */
  quietAbort?: boolean;
}

// 私聊闸门拒绝占位回执：同一发送者的节流窗口。窗口内多条被拒只回一条，
// 防止融云离线重放（每次重连全量重发）把占位刷成消息风暴，也堵住「靠被拒
// 消息触发回包」的放大攻击面。60s 对齐一次轮询周期，权限恢复后放行即止。
const GATE_NOTICE_THROTTLE_MS = 60_000;

// 占位文案：让发送方立刻知道「消息没被处理、为什么」，而不是 UI 永远转圈。
// 按拒绝原因分两档：no-agent-entry 是本节点没在服务端权限快照里（绑定关系
// 不同步 / 快照被写成空表），denied-stranger 是管理员显式关了私聊。
function gateRejectNotice(reason: PrivateGateReason, agent: string): string {
  if (reason === "no-agent-entry") {
    return `（${agent} 本轮无法响应：本节点未获得私聊授权，请在管理后台检查权限配置）`;
  }
  return `（${agent} 本轮无法响应：管理员未开放该节点的私聊权限）`;
}

export class MessageDispatcher {
  // cardId -> latest html for cards this bridge produced, so card_action
  // iteration (html_revise) can rebuild context. Bounded: evicts oldest.
  private readonly htmlCards = new Map<string, { html: string; fromUserId: string }>();
  // 单聊二次确认：permissionId/questionId -> 待决交互。用户点 card_action 时
  // 反查并回灌给正在阻塞等待的 agent。带 TTL 超时兜底；消费后即从表里删除。
  private readonly pendingInteractions = new Map<string, PendingInteraction>();
  // requestIds already answered, so 融云's per-reconnect offline replay is a
  // no-op instead of a response burst. Bounded: evicts oldest.
  private readonly answeredCatalogRequests = new Set<string>();
  // Same guard for the runtime-recovery exchange: a replayed recover must not
  // re-run the install + agent spawn. Bounded: evicts oldest.
  private readonly answeredRecoveryRequests = new Set<string>();
  // Same guard for the admin role-recommendation preview: a replayed request
  // must not spend a whole agent turn again. Bounded: evicts oldest.
  private readonly answeredRoleRecommendRequests = new Set<string>();
  // Same guard for the discussion-title summary exchange: a replayed request
  // must not spend another agent turn. Bounded: evicts oldest.
  private readonly answeredTitleSummarizeRequests = new Set<string>();
  // 当前在飞的那一轮角色推荐（同一节点同时只允许一个）。
  //
  // 推荐绕过会话队列并发执行，服务端却只等 60s 就作废这一批：用户点重试时，
  // 上一个回合往往还在跑。并存会一起抢上游额度，越点越慢、越慢越超时
  // （2026-11-12 现场）。新请求到达即 abort 旧的，这里记的就是被 abort 的对象。
  private activeRoleRecommend: { requestId: string; controller: AbortController } | undefined;
  // streamId -> 在飞轮次。除了 AbortController，还要记住这一轮挂在哪会话、
  // 哪个 request_message_id 上：chat_stop 的 stream_id 一旦对不上（帧丢了、
  // web 从占位气泡取到了别的 id），就得靠后两个字段把它找回来 —— 否则停止
  // 静默失效，用户看到的就是「点了停止仍在跑」+「新消息被判『上一个任务还在
  // 执行中』」。条目正好活一轮。
  private readonly activeStreams = new Map<string, ActiveStream>();

  constructor(private readonly deps: DispatcherDeps) {}

  /** 一次性提示的记账：同一原因只记一行，避免每条消息刷屏。 */
  private readonly loggedPrivateGateReasons = new Set<string>();

  /**
   * 占位回执的节流账本：fromUserId -> 上次发出占位的时间。
   * Map 保序，超过上限就丢最老的（与 htmlCards / answeredCatalogRequests 同款）。
   */
  private readonly gateNoticeLastSentAt = new Map<string, number>();

  /**
   * 私聊闸门 + 该 agent 的行为规范。
   *
   * 快照由 supervisor 的 10s 轮询落盘（agent-permissions.ts 里有 5s 内存缓存 +
   * mtime 失效），这里不做任何网络请求，也不会每条消息都读盘。
   */
  private privateGate(fromUserId: string): {
    allow: boolean;
    reason: PrivateGateReason;
    behaviorPrompt: string;
  } {
    const snapshot = this.deps.permissionSnapshot?.() ?? null;
    const query = {
      fromUserId,
      ...(this.deps.permissionNodeId ? { nodeId: this.deps.permissionNodeId } : {}),
      ...(this.deps.agentName ? { agent: this.deps.agentName } : {}),
    };
    const decision = decidePrivateChat(snapshot, query);
    return {
      allow: decision.allow,
      reason: decision.reason,
      behaviorPrompt: behaviorPromptFor(snapshot, query),
    };
  }

  /**
   * 私聊闸门的日志：每条分支必须一眼可分（任务书 success_criteria #2）。
   *
   * 规则（队长 2026-10-27 裁决 + 审查 S3）：
   *  · `unrestricted`（有快照且 allowPrivate 不是 false）不记 —— 正常路径不刷屏；
   *  · `no-snapshot`（整份快照都没有）**每条 warn** —— fail-open，必须与
   *    「有快照且允许」一眼可分；
   *  · `empty-agents`（快照在但一条都没有）**每条 warn** —— 同为 fail-open，
   *    且几乎总是「控制轮询停摆把快照写成空表」的信号（2026-11-05）；
   *  · `no-agent-entry`（有快照但没这个节点）**每条 warn** —— 现在是**拒绝**，
   *    不放行，但仍要留痕，否则现场只看到「不回私聊」查不到原因；
   *  · `denied-stranger` **每条 warn** —— 安全事件，宁多勿少；
   *  · `owner` / `unclaimed-fail-open` 每进程只记一次（不会变成刷屏）。
   */
  private logPrivateGate(reason: PrivateGateReason, fromUserId: string): void {
    const node = this.deps.permissionNodeId || this.deps.agentName || "?";
    if (reason === "unrestricted") return;
    if (reason === "no-snapshot") {
      console.warn(
        "im in: 私聊闸门无权限快照，降级放行（fail-open，不是 allowPrivate=true）"
        + ` from=${fromUserId} node=${node} — supervisor 尚未落盘快照，或本机是独立 run 模式`,
      );
      return;
    }
    if (reason === "empty-agents") {
      // 快照在、内容却是空的：几乎总是 supervisor 控制轮询停摆后写坏的产物。
      // 每条都 warn（同 no-snapshot 的理由）：现场必须先看到这一行，才知道
      // 「不是设备没收到消息，是权限快照坏了」。
      console.warn(
        "im in: 权限快照为空表，私聊闸门降级放行（empty-agents）"
        + ` from=${fromUserId} node=${node} — 检查 supervisor 的 10s 控制轮询是否还在跑`,
      );
      return;
    }
    if (reason === "denied-stranger") {
      console.warn(
        `im in: private chat dropped (allowPrivate=false, denied-stranger) from=${fromUserId} node=${node}`,
      );
      return;
    }
    if (reason === "peer-agent") {
      // 每条都 warn：一旦刷屏就说明有 agent 在给别的 agent 发消息（回路保险
      // 正在生效），现场必须一眼看到是谁，否则只会看到「对方不回我」。
      console.warn(
        "im in: private chat dropped (peer-agent, 对方是另一个 agent 节点，不自动续轮)"
        + ` from=${fromUserId} node=${node}`,
      );
      return;
    }
    if (reason === "no-agent-entry") {
      console.warn(
        "im in: private chat dropped (no-agent-entry) — 权限快照里没有本节点；"
        + "有快照就说明服务端已在管权限，查不到不能放行"
        + ` from=${fromUserId} node=${node}`,
      );
      return;
    }
    if (this.loggedPrivateGateReasons.has(reason)) return;
    this.loggedPrivateGateReasons.add(reason);
    if (reason === "unclaimed-fail-open") {
      console.warn(
        "未认领设备，私聊闸门降级放行：allowPrivate=false 但 ownerUserId 为空，"
        + `无法判定谁是主人（from=${fromUserId}）—— 这是唯一允许的 fail-open 点`,
      );
      return;
    }
    if (reason === "owner") {
      console.log(`im in: private chat allowed for device owner (from=${fromUserId})`);
    }
  }

  /**
   * 私聊闸门拒绝后的占位回执（2026-11-04 事故修复①）。
   *
   * 以前拒绝分支只丢消息不回包：发送方的 UI 永远停在「正在思考」（用户等了
   * 40 分钟无人察觉）。现在回一条占位私聊，让用户**立刻**知道消息没被处理。
   *
   * 三条硬约束：
   *  · **节流**：同一发送者 60s 窗口内只回一条（融云离线重放会一次重发整段
   *    历史，不节流就是自己刷自己；也是对「触发回包」攻击面的收敛）；
   *  · **绝不抛错**：发送失败只记日志 —— 回执是善意提示，不能反过来打断
   *    消息循环；
   *  · 只覆盖两个「确定拒绝」的分支（no-agent-entry / denied-stranger）；
   *    fail-open 分支（no-snapshot / empty-agents / unclaimed-fail-open）本来就会继续执行，
   *    无需占位。
   */
  private async sendGateRejectNotice(reason: PrivateGateReason, fromUserId: string): Promise<void> {
    if (reason !== "no-agent-entry" && reason !== "denied-stranger") return;
    const now = Date.now();
    const lastSentAt = this.gateNoticeLastSentAt.get(fromUserId) ?? 0;
    if (now - lastSentAt < GATE_NOTICE_THROTTLE_MS) return;
    this.gateNoticeLastSentAt.set(fromUserId, now);
    while (this.gateNoticeLastSentAt.size > 256) {
      const oldest = this.gateNoticeLastSentAt.keys().next().value;
      if (oldest === undefined) break;
      this.gateNoticeLastSentAt.delete(oldest);
    }
    const agent = this.deps.agentName || this.deps.permissionNodeId || "agent";
    const notice = gateRejectNotice(reason, agent);
    console.log(
      `im out: 私聊闸门拒绝占位已回执 from=${fromUserId} reason=${reason}`
      + ` node=${this.deps.permissionNodeId || this.deps.agentName || "?"}`,
    );
    try {
      await this.deps.send(fromUserId, "RC:TxtMsg", JSON.stringify({ content: notice }));
    } catch (err) {
      console.error(
        "private gate notice send failed:",
        err instanceof Error ? err.message : err,
      );
    }
  }

  async handle(msg: InboundIMMessage, turns: TurnRunner): Promise<void> {
    // Never answer our own messages: see DispatcherDeps.selfUserId.
    if (this.isOwnMessage(msg)) {
      console.log(`im in: dropping own message type=${msg.objectName} (loop guard)`);
      return;
    }
    if (msg.objectName === "RC:TxtMsg") {
      // 融云会话类型（@rongcloud/engine ConversationType）：1 私聊、3 普通群组、
      // 4 聊天室。只有私聊的 RC:TxtMsg 才是「对着我说话」；群组/聊天室广播是
      // 「对着房间里所有人说话」——多节点场景下每个成员都会收到，若各跑一轮
      // agent 就是全员抢答。群聊发言权改由服务端按序中继派发（your_turn
      // command），这里只观察不抢答。
      //
      // fail-closed：判定条件是「不是私聊就观察」，而不是「是群/聊天室才观察」。
      // 0.2.5 及更早的二进制不看 conversationType，任何 RC:TxtMsg 都当私聊提问
      // 并私发回答，于是群聊/讨论组里的广播被当成私聊问题，回答被私发给提问者
      // ——房间里的话串进私聊（消息串联）。未知/缺失/异常类型（0、undefined、
      // 字符串）同样一律按广播处理，宁可漏答也不串会话。
      if (msg.conversationType !== 1) {
        const kind = msg.conversationType === 3 ? "group"
          : msg.conversationType === 4 ? "chatroom"
          : `unknown(${String(msg.conversationType)})`;
        // 「新开会话」在群聊/讨论组里是**广播**，不是私聊提问：每个成员节点都会
        // 收到同一条，各自清掉自己在**这个房间**的会话，正好是我们要的语义。
        //
        // 为什么不交给服务端统一下发（服务端确实也会发 reset_session）：
        // 讨论进行中（可插话态）用户消息不走 relayMessage/relayGroupMessage，
        // 服务端那两条入口根本拦不到 —— 只有设备侧的广播是**所有路径都会经过**的
        // 那一处。两条路都留着：服务端清自己的中继历史，设备清 agent 会话。
        //
        // 静默处理、不回执：N 个成员各回一句「已开新会话」会把房间刷屏。
        const broadcastText = (() => {
          try {
            const parsed = JSON.parse(msg.content) as { content?: unknown };
            return typeof parsed.content === "string" ? parsed.content : "";
          } catch {
            return "";
          }
        })();
        if (broadcastText && isNewSessionCommand(broadcastText)) {
          const cleared = turns.clearSessionsForConversation?.(msg.targetId) ?? 0;
          console.log(`im in: ${kind} new-session command room=${msg.targetId} cleared=${cleared}`);
          return;
        }
        console.log(`im in: observing ${kind} broadcast (only private messages are prompts)`);
        return;
      }
      let text = "";
      // 入口提示：C 端从「<agent> - 运维」那个入口发的消息会带上它
      // （见 ops-scope.ts 的 resolveOpsScope entryAgent）。per-agent 运维账号
      // 退役后同机所有入口共用一个 ops 账号，融云对端信息丢了，只有这个消息
      // 字段还记得「用户是从谁的运维面板进来的」。管理端运维对话（服务端
      // 代理）从 2026-11-18 起也带同一字段（`{content, opsAgent}` 信封）。
      let entryAgent: string | undefined;
      // WEB-079：图文同发时，imageUrls / imageNames 与正文在同一个 content JSON 信封里。
      let imageUrls: string[] = [];
      let imageNames: string[] = [];
      try {
        const parsed = JSON.parse(msg.content) as {
          content?: unknown; opsAgent?: unknown; imageUrl?: unknown;
          imageUrls?: unknown; imageNames?: unknown;
        };
        text = typeof parsed.content === "string" ? parsed.content : "";
        entryAgent = typeof parsed.opsAgent === "string" ? parsed.opsAgent : undefined;
        const asStrings = (value: unknown): string[] =>
          Array.isArray(value) ? value.filter((v): v is string => typeof v === "string" && v.trim().length > 0) : [];
        imageUrls = asStrings(parsed.imageUrls);
        if (typeof parsed.imageUrl === "string" && parsed.imageUrl.trim()) {
          imageUrls = [parsed.imageUrl, ...imageUrls.filter((u) => u !== parsed.imageUrl)];
        }
        imageNames = asStrings(parsed.imageNames);
      } catch {
        return;
      }
      // 纯文字（无正文、无图）不是提问，忽略。
      if (!text && imageUrls.length === 0) return;
      // 运维会话按入口 agent 分桶：`cm-private-<对端>#<agent>`。同机所有 agent
      // 共用一个机器级 ops 账号，若都挤在 `cm-private-<对端>` 一条会话里，
      // 「codearts - 运维」和「opencode - 运维」会互相看见对方的诊断上下文
      // （2026-11-18 现场实锤）。分桶只在带了入口提示时生效 —— 普通私聊
      // 没有 opsAgent，键保持原样，存量会话不受影响。
      const privateSessionKey = entryAgent && entryAgent.trim()
        ? `${turnSessionKey("private", msg.fromUserId)}#${entryAgent.trim().toLowerCase()}`
        : turnSessionKey("private", msg.fromUserId);
      // 私聊闸门（allowPrivate）。
      //
      // 为什么必须在设备端：服务端**没有私聊派发点**，私聊这条 RC:TxtMsg 是 CLI
      // 收到就直接跑 agent 的（本函数下面就是 runStreamedTurn）。服务端 webhook
      // 也收到同一条消息，但那是另一条链路，拦它不影响这一条。
      const gate = this.privateGate(msg.fromUserId);
      this.logPrivateGate(gate.reason, msg.fromUserId);
      if (!gate.allow) {
        // 拒绝不能静默：占位回执让发送方的 UI 立刻落定（2026-11-04 事故里
        // 8 条 `private chat dropped (no-agent-entry)` 换来用户 40 分钟转圈）。
        // 占位本身带 60s 节流、失败只记日志（见 sendGateRejectNotice）。
        // 注意这仍然不是「对话能力」：占位只说明本轮没被处理，不执行 agent。
        await this.sendGateRejectNotice(gate.reason, msg.fromUserId);
        return;
      }
      // `/use-model` 是 web 切模型发的**文本命令**（设备管理里选模型、圆桌里
      // 给某个角色换模型，都是给目标节点的 AI 账号私发这一条）。必须在进
      // agent 之前截住：以前没有这个分支，命令会变成用户提问，agent 要么回
      // 「没有这个命令」，要么真去执行一个叫 use-model 的任务。
      const useModel = parseUseModelCommand(text);
      if (useModel) {
        await this.handleUseModelCommand(msg.fromUserId, useModel);
        return;
      }
      // 「新开会话」：用户要这段私聊从新会话重新开始。
      //
      // 必须在进 agent 之前截住 —— 放行的话这句会被当成问题问给 agent，
      // 而 agent 正好带着它该忘掉的那段上下文，答一句「好的我记住了」，
      // 会话却一点没变（用户视角：说了没用）。
      // 只清「这个私聊对端」这一条键（运维入口带 opsAgent 时是该 agent 的
      // 分桶键）：用户 A 让 agent 重开，不该影响用户 B，也不该影响同机
      // 其他 agent 的运维会话。
      if (isNewSessionCommand(text)) {
        turns.clearSession?.(privateSessionKey);
        const agent = this.deps.agentName || this.deps.permissionNodeId || "agent";
        await this.deps.send(
          msg.fromUserId,
          "RC:TxtMsg",
          JSON.stringify({ content: newSessionAck("private", agent) }),
        );
        return;
      }
      // 机器级运维助手：把「本轮运维对象」钉在消息上（见 ops-scope.ts）。
      //
      // 这里确实拼进了 prompt —— 与「行为规范只走指令层」的惯例不同，因为
      // 作用域不是行为规范而是**本轮上下文**：同一个 ops 账号服务同机所有
      // 智能体，没有这条抬头，模型根本无从判断用户说的是哪一个。抬头格式
      // 明确标注「系统注入」，用户原话原样跟在后面，不会被改写。
      // useModel 等命令分支已在上面截走，不会走到这里。
      let scopedPrompt = this.deps.scopeOpsTurnText?.(text, entryAgent) ?? null;
      // WEB-079：把随文字一起发的图片下载到本地并注入 prompt。下载失败只退化成
      // 「无图」，绝不挡住文字提问；整段标成系统注入，用户原话原样保留在后。
      if (imageUrls.length > 0) {
        try {
          const downloaded = await downloadImages(imageUrls, imageNames);
          const imagePrompt = buildImagePrompt(downloaded);
          const skipped = downloaded.filter((image) => image.skipped);
          if (skipped.length > 0) {
            console.warn(`im in: skipped ${skipped.length} image(s): ${skipped.map((s) => s.skipped).join(",")}`);
          }
          if (imagePrompt) {
            const userText = scopedPrompt ?? text;
            scopedPrompt = `${imagePrompt}\n\n${userText}`;
          }
        } catch (err) {
          console.warn(`im in: image download failed, continuing without images: ${err instanceof Error ? err.message : String(err)}`);
        }
      }
      // 私聊也走流式：web 端 chat_stream 帧先逐帧渲染，完成后 command_result
      // / 卡片兜底。sendStream 缺失（测试）时退回整包回复。
      await this.runStreamedTurn({
        conversationType: 1,
        conversationId: msg.fromUserId,
        requestMessageId: msg.messageUId || `req-${Date.now()}`,
        requesterId: msg.fromUserId,
        prompt: scopedPrompt ?? text,
        // per-user 模型：这个人自己选过的就用他的，没选过则跟随节点默认；
        // 选过但已失效（provider 下架 / 旧客户端写进内部名）会被清掉并回退。
        model: await this.resolveTurnModel(msg.fromUserId),
        // 私聊按对端分桶；运维入口再按入口 agent 细分（privateSessionKey）。
        // 不给键的话 openclaw 会把私聊也塞进主会话，和群聊、讨论组共享一串
        // 上下文。
        sessionKey: privateSessionKey,
        // 行为规范只走指令层（codex 的 AGENTS.md 标记块 / opencode 的
        // instructions 文件），**绝不拼进 text** —— 那会污染用户原话。
        // 协议注入按 agent 类型分流：
        //   · headless（无 ACP 双向通道）：注入完整协议（操作确认 + 提问）；
        //   · ACP（走真权限协议）：只注入【提问协议】—— ACP 没有 question 事件，
        //     原生 question/ask_user 工具也无人应答；behaviorPrompt 会被拼进
        //     userText（agents.ts runAcpTurn 分支），文本标记协议对 ACP 同样生效。
        //   · agentName 缺省（测试夹具/未指定执行器）：不注入，避免误伤既有契约。
        turnOptions: (() => {
          const behaviorPrompt = gate.behaviorPrompt || "";
          const agentName = this.deps.agentName;
          if (!agentName) return behaviorPrompt ? { behaviorPrompt } : {};
          const isAcp = Boolean(acpTurnSpecFor(agentName));
          const protocol = isAcp ? QUESTION_PROTOCOL_INSTRUCTION : PERMISSION_PROTOCOL_INSTRUCTION;
          const withProtocol = [behaviorPrompt, protocol].filter(Boolean).join("\n\n---\n\n");
          return { behaviorPrompt: withProtocol };
        })(),
        // 运维入口 agent：随流帧与整包回包带回去，web 端据此把回复归属到
        // 对应 agent 的运维面板（会话按入口 agent 分桶的另一半）。
        opsAgent: entryAgent,
        turns,
        fallback: (out) => this.deliverAgentReply(msg.fromUserId, out, entryAgent),
      });
      return;
    }

    // chat_stop：web 的「停止生成」。取消本轮活动流（runStreamedTurn 的
    // AbortController），并按协议回 chat_stop_result。
    if (msg.objectName === "chat_stop") {
      const stop = parseChatStopRequest(msg.content);
      if (stop) await this.handleChatStop(msg, stop.requestId, stop.streamId, stop.requestMessageId);
      return;
    }

    if (msg.objectName === "card_action") {
      await this.handleCardAction(msg, turns);
      return;
    }

    if (msg.objectName === "command") {
      // 设备运行状态（设备详情页的「系统健康状态 / 会话列表 / 任务队列」）。
      // 必须排在 decodeCommandContent 之前：请求体是空对象，既没有 service 也没有
      // action，走到下面只会被当成「不是讨论指令」静默丢掉 —— 前端就干等 15 秒
      // 再报「设备可能离线」，而设备其实一直在线（2026-11-05 现场）。
      const statusRequest = parseDeviceStatusRequest(msg.content);
      if (statusRequest) {
        await this.handleDeviceStatusRequest(msg, statusRequest);
        return;
      }
      // The model catalog request carries no request_id/action (web protocol
      // v2), so it can never decode as a discussion command — match it first.
      const catalogRequest = parseModelCatalogRequest(msg.content);
      if (catalogRequest) {
        await this.handleModelCatalogRequest(msg, catalogRequest);
        return;
      }
      // 写「默认模型」：同样是 protocol v2 的 command 消息，形状与目录请求同族，
      // 也必须排在 decodeCommandContent 之前（它没有 request_id/action）。
      const defaultModelRequest = parseAgentDefaultModelRequest(msg.content);
      if (defaultModelRequest) {
        await this.handleAgentDefaultModelRequest(msg, defaultModelRequest);
        return;
      }
      // Same shape, same reason to match before decodeCommandContent: the
      // v1 recovery packet carries requestId/action, not request_id/params.
      const recoveryRequest = parseRuntimeRecoveryRequest(msg.content);
      if (recoveryRequest) {
        await this.handleRuntimeRecovery(msg, recoveryRequest);
        return;
      }
      // 服务端「停止讨论」：msg_type 判别，**没有** request_id/action 那套信封，
      // 所以必须排在 decodeCommandContent 之前。落地见 discussion-cancel.ts。
      const cancelRequest = parseDiscussionCancelRequest(msg.content);
      if (cancelRequest) {
        await this.handleDiscussionCancel(msg, cancelRequest);
        return;
      }
      const cmd = decodeCommandContent(msg.content);
      if (!cmd || cmd.service !== "discussion") {
        return;
      }
      if (cmd.action === ROLE_RECOMMEND_ACTION) {
        await this.handleRoleRecommend(msg, cmd, turns);
        return;
      }
      if (cmd.action === SUMMARIZE_TITLE_ACTION) {
        await this.handleTitleSummarize(msg, cmd, turns);
        return;
      }
      // 服务端下发的「新开会话」：群聊/讨论组里用户发的指令由服务端识别，
      // 它清完自己的中继历史后给每个成员节点私发这一条，负责 agent 侧那一半。
      //
      // 清的是「这个会话 id 下的所有形态」（cm-chatroom-<id> 与
      // cm-discussion-<id> 一起），否则会出现「群里闲聊是新的、圆桌讨论还
      // 记着旧的」。幂等：没有记录时清 0 条，不报错。
      if (cmd.action === "reset_session") {
        const p = (cmd.params ?? {}) as Record<string, unknown>;
        const convId = ["conversation_id", "chatroom_id", "chatroomId", "group_id", "groupId"]
          .map((key) => p[key])
          .find((value): value is string => typeof value === "string" && value.length > 0) ?? "";
        if (!convId) {
          console.warn("im in: reset_session without conversation id, ignored");
          return;
        }
        const cleared = turns.clearSessionsForConversation?.(convId) ?? 0;
        console.log(`im in: reset_session conversation=${convId} cleared=${cleared}`);
        return;
      }
      if (cmd.action !== "your_turn") {
        return;
      }
      const params = (cmd.params ?? {}) as {
        round?: number; speaking_order?: number; role_name?: string; model?: string;
        chatroom_id?: string; role_prompt?: string;
        conversation_type?: number; requester_id?: string;
      };
      // Address the reply to the discussion chatroom: the server's webhook
      // sets targetId to the private-message receiver, and the coordinator
      // dispatches on that targetId parsed as the chatroom UUID. Replying
      // to msg.fromUserId (the host node) would never parse. Without a
      // chatroom_id in params, fall back to the sender.
      const replyTo = params.chatroom_id || msg.fromUserId;
      // The server sends the persona it already assembled — the operator's
      // 人设提示词 for the host node, and/or this member's 角色人设. Older
      // coordinators omit it, so an absent/blank value keeps the old prompt.
      const persona = typeof params.role_prompt === "string" ? params.role_prompt.trim() : "";
      const venue = resolveTurnVenue(params.conversation_type, persona);
      const isRelayChat = venue === "group" || venue === "chatroom";
      // 闲聊中继（群聊/聊天室）：服务端的提示词本身就是完整指令（「[group chat]
      // 这是普通群聊的一次自由对话。用户刚在群里发言：<原话>…请以「X」的身份
      // 回应用户」），原样喂给 agent 即可。**不要**再补 round / speaking_order /
      // 「Answer as this node in the discussion.」这类圆桌词汇 —— 旧版对群聊也
      // 盖这层抬头，agent 于是当自己是圆桌成员等主持人发题，把群聊问题答成
      // 「等待主题发布」。普通群聊就是闲聊，没有轮次、没有主题、没有主持。
      const prompt = isRelayChat
        ? (persona
          || `[${venue === "group" ? "group chat" : "chatroom"}] 用户刚在${venue === "group" ? "群里" : "聊天室"}发言，请直接回应用户。`)
        : [
          `[discussion] round=${params.round ?? "?"} speaking_order=${params.speaking_order ?? "?"}`,
          params.role_name ? `role: ${params.role_name}` : "",
          "Answer as this node in the discussion.",
          persona ? `\n${persona}` : "",
          persona ? "Stay in character. Do not repeat or summarise these instructions." : "",
        ].filter(Boolean).join("\n");
      // 群/聊天室闲聊中继轮次：回答同时以 chat_stream 流帧广播进房间，
      // 完成帧之后仍回 command_result（中继据此推进下一位发言人）。
      const hasConvType = params.conversation_type === 3 || params.conversation_type === 4
        || params.conversation_type === 1;
      const convType: 1 | 3 | 4 = !hasConvType ? 1
        : params.conversation_type === 3 ? 3
        : params.conversation_type === 4 ? 4 : 1;
      const requesterId = typeof params.requester_id === "string" && params.requester_id
        ? params.requester_id
        : msg.fromUserId;
      // 服务端按 request_id 重派（设备重启/重连后必现）：命中台账就只补帧，
      // 绝不再跑一遍 agent。重派在融云里是**一条新消息**（新 messageUId），
      // run.ts 的 UID 去重拦不住它 —— 2026-10-26 现场同一轮 codex 被跑了三次，
      // 正文三份各不相同（276/326/282 字），web 上就是同一角色说了三遍。
      const answeredTurn = this.deps.answeredTurns?.get(cmd.request_id);
      if (answeredTurn) {
        await this.replayAnsweredTurn(cmd.request_id, answeredTurn, replyTo);
        return;
      }
      await this.runStreamedTurn({
        conversationType: convType,
        conversationId: replyTo,
        requestMessageId: cmd.request_id,
        requesterId,
        prompt,
        // 轮次模型：用户自己 `/use-model` 选过的优先 —— 那是运行期的最新意图
        // （web 的圆桌「角色模型」就是给该角色节点私发这条命令，不写服务端
        // 角色配置）；没选过才用服务端按角色下发的 params.model；两者都没有
        // 则交给 run.ts 回落到节点的 --model。选过但已失效的会被清掉并回退。
        model: await this.resolveTurnModel(requesterId, params.model),
        // 讨论组/群聊/聊天室各按自己的会话 id 分桶，讨论组里聊出来的共识
        // 不会顺着 agent 的共享会话爬进普通群聊。
        sessionKey: turnSessionKey(venue, replyTo),
        turns,
        // 流式心跳收件人 = 轮次派发者（服务端系统节点私聊下发 your_turn）。
        yourTurnFrom: msg.fromUserId,
        // 服务端对**所有**按序轮次都要心跳续期，不只是闲聊中继（relay_*）：
        // 讨论组的轮次 id 是 UUID，此前心跳条件写死了 startsWith("relay_")，
        // 讨论组于是永远不发心跳，服务端只有派发时定死的墙钟 —— 设备还在流式
        // 产出也会被判「响应超时」，重试后跳过，最后主持人汇总超时 → 讨论失败
        // summary_failed（线上 2026-10-22）。私聊轮次不是按序派发，不需要心跳。
        heartbeat: turnNeedsHeartbeat(venue),
        // 讨论组 / 群聊 / 聊天室都是「按角色说一段话」：换掉 build 那套约 1.9 万
        // token 的工具规范提示，只留一句"直接说结论、别复述指令"。私聊不套用 ——
        // 那里用户会真的让它干活，build 原有提示还有用。
        turnOptions: venue === "private" ? {} : { terse: true },
        fallback: async (out) => {
          await this.deps.send(
            replyTo,
            "command",
            encodeCommandResult(cmd.request_id, "text", { content: out }),
          );
        },
        onError: async (errMsg) => {
          await this.deps.send(
            replyTo,
            "command",
            encodeCommandResult(cmd.request_id, "error", {
              error: errMsg,
            }),
          );
        },
      });
    }
  }

  /**
   * 服务端把同一个 request_id 又派了一次：把上一轮已经发出去的东西原样再发
   * 一遍，**不跑 agent**。
   *
   * 为什么两条都要重发：
   *  - 终帧让 web 端的气泡落定。复用原 stream_id + 原 seq，web 侧
   *    mergeChatStreamMessage 对「已是终态 + 同 seq」直接返回原列表，不会多一条
   *    气泡；从没收到过这条消息的新端则能正常渲染出来。
   *  - command_result 才是服务端推进下一位发言人的依据。只补终帧不补它，整场
   *    讨论会干等到轮次超时，用户看到的是「卡住」。
   *
   * 失败都只记日志：这一轮的内容上一轮已经交付过，补发是幂等修复，不该反过来
   * 把这轮弄成失败。
   */
  private async replayAnsweredTurn(
    requestId: string,
    prior: AnsweredTurn,
    replyTo: string,
  ): Promise<void> {
    const sendStream = this.deps.sendStream;
    if (sendStream) {
      const serialized = buildChatStreamFrame({
        streamId: prior.streamId,
        requestMessageId: requestId,
        requesterId: prior.requesterId,
        nodeId: this.deps.nodeId || this.deps.selfUserId || "",
        conversationType: prior.conversationType,
        conversationId: prior.conversationId,
        seq: prior.seq,
        status: "completed",
        text: prior.text,
      });
      const payload = JSON.parse(serialized) as Record<string, unknown>;
      for (const wire of encodeChatStreamWireFrames(payload)) {
        await sendStream(prior.conversationType, prior.conversationId, wire.objectName, wire.content)
          .catch((err: unknown) => {
            console.error(
              "answered turn replay frame failed:",
              err instanceof Error ? err.message : err,
            );
          });
      }
    }
    await this.deps
      .send(replyTo, "command", encodeCommandResult(requestId, "text", { content: prior.text }))
      .catch((err: unknown) => {
        console.error(
          "answered turn replay result failed:",
          err instanceof Error ? err.message : err,
        );
      });
    console.log(
      `im in: replaying answered turn req=${requestId}`
      + ` (answered ${Math.round((Date.now() - prior.at) / 1000)}s ago,`
      + ` text=${prior.text.length}) — agent not re-run`,
    );
  }

  // runStreamedTurn 是所有会话形态共用的流式回合执行器：
  //  1. 先发 status=processing 的 0 号帧（web 立刻出现打字气泡）；
  //  2. runTurnStreamed 可用时逐 chunk 发 status=streaming 全量快照帧；
  //  3. 结束发 completed 终帧；异常发 failed 帧；被停止发 cancelled 帧；
  //  4. 终帧之后仍回调 fallback（command_result / 卡片），保持中继推进与
  //     旧消费方兼容——旧 web 不解析 chat_stream 也照常工作。
  // 帧节流：融云自定义消息限频，**带思考/过程流的帧**间隔至少
  // STREAM_FRAME_INTERVAL_MS（900ms，全量快照太重）；只有正文的增量帧走
  // STREAM_TEXT_FRAME_INTERVAL_MS（200ms），见 sendDelta 里的 textOnly 分支；
  // 帧超限时由 encodeChatStreamWireFrames 自动切 wire 分块。
  private async runStreamedTurn(opts: {
    conversationType: 1 | 3 | 4;
    conversationId: string;
    requestMessageId: string;
    requesterId: string;
    prompt: string;
    model: string | undefined;
    turns: TurnRunner;
    /** 见 turnSessionKey：把这一轮绑到本会话独立的 agent 会话上。 */
    sessionKey?: string;
    /**
     * 传给 agent 的附加指令（目前只有行为规范）。**只有私聊会带** —— 群聊/讨论组
     * 的行为准则由服务端拼进 role_prompt，设备端不重复注入。
     */
    turnOptions?: TurnOptions;
    /** your_turn 轮的派发者（服务端系统节点）：流式心跳的收件人。 */
    yourTurnFrom?: string;
    /**
     * 运维入口 agent（可选）：随流帧 `ops_agent` 与整包回包信封带回去，web 端
     * 据此把回复归属到对应 agent 的运维面板（同机所有面板共用一条融云私聊，
     * 不带标记的话回复没法归属）。缺省 = 非运维轮。
     */
    opsAgent?: string;
    /**
     * 是否为这一轮发流式心跳。true 用于服务端**按序派发**的轮次（闲聊中继与
     * 讨论组）：服务端按心跳续期该轮 deadline，缺了它长思考轮会被固定墙钟判超时。
     */
    heartbeat?: boolean;
    fallback: (out: string) => Promise<void>;
    onError?: (errMsg: string) => Promise<void>;
  }): Promise<void> {
    const ctx = {
      streamId: `stream-${opts.requestMessageId}-${Math.random().toString(36).slice(2, 8)}`,
      requestMessageId: opts.requestMessageId,
      requesterId: opts.requesterId,
      conversationType: opts.conversationType,
      conversationId: opts.conversationId,
    };
    const frame = (
      seq: number,
      status: ChatStreamStatus,
      text: string,
      reasoning?: string,
      errorCode?: string,
      activity?: ActivityStep[],
      timeline?: ChatStreamTimelineEntry[],
    ) => {
      const serialized = buildChatStreamFrame({
        streamId: ctx.streamId,
        requestMessageId: ctx.requestMessageId,
        requesterId: ctx.requesterId,
        nodeId: this.deps.nodeId || this.deps.selfUserId || "",
        conversationType: ctx.conversationType,
        conversationId: ctx.conversationId,
        seq,
        status,
        text,
        ...(reasoning ? { reasoning } : {}),
        ...(activity && activity.length > 0 ? { activity } : {}),
        ...(timeline && timeline.length > 0 ? { timeline } : {}),
        ...(errorCode ? { errorCode } : {}),
        ...(opts.opsAgent ? { opsAgent: opts.opsAgent } : {}),
      });
      // 融云单条消息 ~9KB 上限：超限帧切 wire 分块（web 端重组器还原）。
      // 帧是全量快照（text+reasoning 同帧），不再按 1800 字符切片多帧。
      const payload = JSON.parse(serialized) as Record<string, unknown>;
      return encodeChatStreamWireFrames(payload);
    };
    const emit = async (
      seq: number,
      status: ChatStreamStatus,
      text: string,
      reasoning?: string,
      errorCode?: string,
      activity?: ActivityStep[],
      timeline?: ChatStreamTimelineEntry[],
    ) => {
      const sendStream = this.deps.sendStream;
      if (!sendStream) return;
      // 终态帧只发一次：内层分支（超时/没答完/取消）已经发过终帧时，外层
      // catch 不能再补一帧把 code/正文顶掉 —— web 端「首个终帧不可变」能挡
      // 一部分，但设备端日志会因此说谎（记成 agent_failed、正文为空）。
      if (status === "completed" || status === "failed" || status === "cancelled") {
        terminalSent = true;
      }
      const isTerminal = status === "completed" || status === "failed" || status === "cancelled";
      // 退避重试：融云 20604/23406 是发送频率限频，等一会儿再发通常就能过。
      //
      // ⚠️ 普通帧只给 1 次短退避：sendDelta 是**同步 await** 的，重试期间
      // agent 的 token 流会被背压住（模型输出/工具执行都变慢），而帧是全量
      // 快照 —— 丢一帧下一帧就带全了，不值得为它拖慢整轮。
      // 终帧不一样：丢了前端永远停在「正在思考…」，所以给足 5 次（最长 ~11s）。
      const delays = isTerminal ? [400, 900, 1800, 3000, 5000] : [200];
      try {
        for (const wire of frame(seq, status, text, reasoning, errorCode, activity, timeline)) {
          for (let attempt = 0; ; attempt += 1) {
            try {
              await sendStream(ctx.conversationType, ctx.conversationId, wire.objectName, wire.content);
              break;
            } catch (sendErr) {
              if (attempt >= delays.length) throw sendErr;
              await new Promise<void>((resolve) => setTimeout(resolve, delays[attempt]!));
            }
          }
        }
      } catch (err) {
        // 单帧失败不打断回答：流帧只是 UI 加速，权威内容走 fallback。
        console.error(
          `stream frame send failed${isTerminal ? " (terminal)" : ""}:`,
          err instanceof Error ? err.message : err,
        );
      }
    };
    const canStream = Boolean(this.deps.sendStream) && Boolean(opts.turns.runTurnStreamed);
    // 产物采集的第一张快照：必须在 agent 真正开跑之前拍，否则「本轮新建的文件」
    // 会被算成「本来就有的文件」。目录很大时这一步也要花时间，所以只在真的
    // 配了 artifactDir + uploadArtifact 时才拍。
    const artifactSnapshot = this.deps.artifactDir && this.deps.uploadArtifact
      ? snapshotWorkdir(this.deps.artifactDir)
      : undefined;
    // Active-stream registry keyed by streamId for chat_stop cancellation.
    const controller = new AbortController();
    this.activeStreams.set(ctx.streamId, {
      controller,
      requestMessageId: ctx.requestMessageId,
      conversationType: ctx.conversationType,
      conversationId: ctx.conversationId,
    });
    // 过程流的补偿帧定时器：声明在 try 之外，finally 才能把它撤掉（见文件末尾）。
    let pendingActivityFlush: ReturnType<typeof setTimeout> | null = null;
    // 流式心跳定时器：同理，finally 撤。
    let pingTimer: ReturnType<typeof setInterval> | null = null;
    /** 本轮心跳失败次数（0 = 链路健康），用于收尾时汇总。 */
    let pingFailures = 0;
    /** 帧序号。声明在 try 之外：失败收尾也要发一帧，catch 里得看得见它。 */
    let seq = 0;
    /** 是否已经发过终态帧（completed/failed/cancelled）：防止外层 catch 重复收尾。 */
    let terminalSent = false;

    // 单聊二次确认（仅 convType=1）：构造注入 agent 的交互回调。等待用户决策期间
    // 没有正文/chunk，停滞守卫会误杀 —— 这里用 decision Watcher 周期性推进
    // lastProgressAt，并让有 pending 交互时跳过停滞判定。
    let awaitingInteraction = false;
    const interactiveTurnOptions: TurnOptions = {
      ...(opts.turnOptions ?? {}),
      ...(ctx.conversationType === 1 ? {
        onPermissionRequest: (req) => {
          awaitingInteraction = true;
          lastProgressAt = Date.now();
          this.registerPermissionInteraction(req, {
            requesterId: ctx.requesterId,
            sessionKey: opts.sessionKey ?? turnSessionKey("private", ctx.requesterId),
            onDecision: () => { awaitingInteraction = false; lastProgressAt = Date.now(); },
          });
        },
      } : {}),
    };

    /** 轮次开始时刻：日志里打 elapsed，用来回答「这一轮到底跑了多久」。 */
    const turnStartedAt = Date.now();
    /** 最近一次「有进展」的时刻（正文/思考/工具步骤都算）。见 PRIVATE_TURN_STALL_MS。 */
    let lastProgressAt = turnStartedAt;
    /** 本轮是否已经产出过正文：停滞守卫只在这种「说了话之后」才生效。 */
    let producedText = false;
    /**
     * 最近一份工具步骤快照（见 ActivityStep）。停滞守卫要用它判断「现在是不是
     * 有一步正跑着」—— 有的话不能按增量窗口判卡死（WEB-39）。
     * 声明在 try 之外：定时器闭包要看得见它。
     */
    let latestActivity: ActivityStep[] = [];
    /** 最新正文快照：停滞守卫收尾时要把已经输出的内容一起带走（不能吞掉）。 */
    let latestText = "";
    /** 超时占位只发一次（内层失败路径与外层兜底都可能触发）。 */
    let timeoutNoticeSent = false;
    /**
     * 私聊超时占位（修复③）：任何路径把本轮判成 turn_timeout（停滞守卫掐掉的
     * 卡死轮次）都向发送者回一条文本占位 —— 群聊有服务端 relayTurnFailedNote
     * 兜底，私聊没有，不补这条用户就只能靠 web 端解析 failed 终帧（旧 web /
     * 降级链路收不到帧 = 永远转圈）。
     * 发送失败只记日志；只在私聊会话生效。
     */
    const sendTimeoutNoticeIfPrivate = (errorCode: string): void => {
      if (ctx.conversationType !== 1 || errorCode !== "turn_timeout") return;
      if (timeoutNoticeSent) return;
      timeoutNoticeSent = true;
      const agent = this.deps.agentName || this.deps.nodeId || this.deps.selfUserId || "agent";
      console.error(
        `private turn timeout notice: conv=${ctx.conversationId} req=${ctx.requestMessageId}`
        + ` elapsed=${Math.round((Date.now() - turnStartedAt) / 1000)}s`,
      );
      void this.deps
        .send(ctx.conversationId, "RC:TxtMsg", JSON.stringify({ content: privateTurnTimeoutNotice(agent) }))
        .catch((err: unknown) => {
          console.error(
            "private turn timeout notice send failed:",
            err instanceof Error ? err.message : err,
          );
        });
    };
    // （原「私聊外层兜底墙钟 600s」已删：固定墙钟会掐掉还在推进的长任务。
    //  零输出僵死的兜底由下面的停滞守卫第二档 PRIVATE_TURN_SILENT_STALL_MS 承担。）
    // 停滞守卫（仅私聊）：判据只看「有没有进展」，不看总时长 —— 正文产出后的
    // 停滞用短窗口（PRIVATE_TURN_STALL_MS），全程无产出的僵死用长窗口
    // （PRIVATE_TURN_SILENT_STALL_MS）。运维轮直接豁免（WEB-039）：长命令期间
    // 没有增量是常态，窗口怎么调都挡不住入口标记缺失时的误杀，收尾交给用户
    // 「停止」和服务端取消。
    const stallTimer: ReturnType<typeof setInterval> | null = ctx.conversationType === 1
      ? setInterval(() => {
          try {
            if (controller.signal.aborted || terminalSent) return;
            // 等待用户二次确认期间 agent 正常阻塞（无正文增量），不能按停滞掐掉；
            // 该等待由交互自己的 TTL（INTERACTION_TTL_MS）兜底。
            if (awaitingInteraction) return;
            const idleMs = Date.now() - lastProgressAt;
            // 工具还在跑的时候没有增量是正常的（长命令/构建/装依赖）。用步骤
            // 自己的 startedAt 算「这一跑已经多久」，交给纯函数按长窗口判。
            const runningStep = latestActivity.find((step) => step.status === "running");
            const runningToolMs = runningStep?.startedAt
              ? Date.now() - runningStep.startedAt
              : 0;
            if (!shouldAbortStalledTurn({
              aborted: controller.signal.aborted,
              terminalSent,
              producedText,
              idleMs,
              runningToolMs,
              opsTurn: isOpsTurn({
                opsAgent: opts.opsAgent,
                conversationId: ctx.conversationId,
                prompt: opts.prompt,
                sessionKey: opts.sessionKey,
              }),
            })) return;
            terminalSent = true;
            console.error(
              `private turn stall guard fired: conv=${ctx.conversationId} req=${ctx.requestMessageId}`
              + ` idle=${Math.round(idleMs / 1000)}s elapsed=`
              + `${Math.round((Date.now() - turnStartedAt) / 1000)}s — aborting`,
            );
            // 已经输出的正文一起带走：用户至少能看到模型说到哪了。
            void emit(seq, "failed", latestText, undefined, "turn_timeout");
            sendTimeoutNoticeIfPrivate("turn_timeout");
            controller.abort();
          } catch (err) {
            console.error(
              "private turn stall guard failed:",
              err instanceof Error ? err.message : err,
            );
          }
        }, 15_000)
      : null;
    try {
      // 流式心跳：**所有服务端按序派发的轮次**都从轮次一开始发，不分流式/降级
      // 路径 —— openclaw 这类不流式的运行时全程沉默、只在结束时发一帧，若只挂在
      // 流式分支，它长跑超 60s 照样被服务端轮次超时掐掉（15:36 实测）。
      // 只要轮还没完成，心跳就证明「这位还活着」，服务端持续续期。
      //
      // 判据不是「id 以 relay_ 开头」：讨论组的轮次 id 是服务端生成的 UUID，
      // 旧判据让讨论组整场不发心跳，服务端只有派发时定死的墙钟，于是出现
      // 「设备还在输出 → 响应超时 → 跳过 → 主持人汇总也超时 → summary_failed」。
      if (opts.heartbeat && opts.yourTurnFrom && this.deps.send) {
        const pingRequestId = `relay_ping_${ctx.requestMessageId}`;
        const pingTarget = opts.yourTurnFrom;
        // 心跳失败不能静默：它是服务端唯一的「还在产出」信号，融云限流
        // （20604）或网络抖动都会让长轮悄悄失去续期，症状是「上一位还在
        // 思考、下一位已经开跑」。首次失败与每 8 次失败各留一行，收尾时
        // 再打一条汇总，便于现场判断那条链路断在哪。
        pingFailures = 0;
        pingTimer = setInterval(() => {
          if (controller.signal.aborted) return;
          const beat = () => this.deps.send!(
            pingTarget,
            "command",
            encodeCommandResult(pingRequestId, "text", { content: "" }),
          );
          // 心跳是服务端唯一的「还在产出」信号：单次失败（融云限流/抖动）就
          // 立刻补一次，别让 120s 的空闲窗口被一次丢包吃掉。
          void beat().catch(() => setTimeout(() => {
            void beat().catch((err) => {
              pingFailures += 1;
              if (pingFailures === 1 || pingFailures % 8 === 0) {
                console.error(
                  `relay ping failed (${pingFailures}) req=${ctx.requestMessageId}:`,
                  err instanceof Error ? err.message : err,
                );
              }
            });
          }, 1_000));
        }, STREAM_PING_INTERVAL_MS);
      }
      if (!canStream) {
        // Degraded path (tests, or an agent without streamed stdout): the
        // old single-shot reply is the whole turn — including the old error
        // semantics (single chat: log only; your_turn: error command_result).
        try {
          const out = await opts.turns.runTurn(opts.prompt, opts.model, opts.sessionKey, interactiveTurnOptions);
          const uploaded = await this.collectArtifacts(artifactSnapshot);
          let plainText = this.ensureVisibleReply(out, uploaded);
          if (ctx.conversationType === 1) {
            plainText = this.emitInteractionCardsFromText(plainText, {
              requesterId: ctx.requesterId,
              sessionKey: opts.sessionKey ?? turnSessionKey("private", ctx.requesterId),
            });
          }
          await opts.fallback(plainText);
          await this.sendArtifactMessages(ctx, uploaded);
        } catch (err) {
          const errMsg = err instanceof Error ? err.message : String(err);
          const incomplete = err instanceof TurnIncompleteError ? err : undefined;
          const errorCode = incomplete ? incomplete.code : classifyTurnError(errMsg);
          // 与流式路径同一原则：中继轮失败也要有日志（原来只在私聊分支打）。
          console.error(
            `turn failed: conv=${ctx.conversationType}/${ctx.conversationId}`
            + ` req=${ctx.requestMessageId}`
            + ` elapsed=${Math.round((Date.now() - turnStartedAt) / 1000)}s`
            + ` code=${errorCode}(${describeTurnError(errorCode)})`
            + ` err=${errMsg}`,
          );
          // 兜底路径整轮没发过任何流帧，失败时同样要给前端一个终态：否则气泡
          // 里连打字气泡都没有，用户只看到一条永远空着的 AI 消息。seq 用 0
          // 即可（这条流不会有别的帧）。老 web 不认 error_code 也能看到
          // 「生成失败」。「没答完」时把已产出的正文一起带走。
          await emit(0, "failed", incomplete?.partialText ?? "", undefined, errorCode);
          if (ctx.conversationType === 1 && errorCode === "turn_timeout") {
            sendTimeoutNoticeIfPrivate(errorCode);
          }
          if (opts.onError) {
            await opts.onError(errMsg);
            return;
          }
          // Single-chat failure: do not reply; the user can retry.
        }
        return;
      }
      await emit(0, "processing", "");
      seq = 1;
      let snapshot = "";
      // 思考流快照：与正文快照同帧携带（reasoning 字段），同 seq 递增。
      let reasoningSnapshot = "";
      // 过程流快照：agent 本轮的工具调用步骤（联网搜索/执行命令/读写文件…）。
      let activitySnapshot: ActivityStep[] = [];
      // 过程时间线：思考段与工具调用的真实顺序。思考增量接到最后一个思考段
      // （新的一段思考——工具之后又思考——新开条目）；工具步骤只存 id 引用
      // （内容在 activitySnapshot 里），这样同一份信息不会在帧里存两遍。
      // web 端按它渲染「思考卡片 ↔ 工具卡片」交错的流式时间线。
      const timeline: ChatStreamTimelineEntry[] = [];
      // 原生 question 工具兜底只做一次：中止后中止帧还会带最后一次 activity，
      // 没有这个闸门就会重复发卡片、重复 abort。
      let nativeQuestionHandled = false;
      const activeReasoningEntry = (): number | null => {
        const last = timeline[timeline.length - 1];
        return last && last[0] === "r" ? timeline.length - 1 : null;
      };
      let lastSent = 0;
      // 节流窗口内到达的过程流更新需要一次补偿帧：长工具阶段正文久久不来，
      // 若完全等下一个 chunk，用户就看不到「正在联网搜索」这一步。
      // sideChannels=false 只发正文：高频正文帧（200ms）省掉每帧重发的思考
      // 快照与时间线。web 端 merge 对这三个字段是 `incoming.X ?? current.X`
      // （chat-stream.ts:253-255），缺字段等于「保留已上屏的那份」，不会清空。
      const emitStreamingFrame = async (sideChannels = true) => {
        const frameSeq = seq;
        seq += 1;
        lastSent = Date.now();
        await emit(
          frameSeq,
          "streaming",
          snapshot,
          sideChannels ? reasoningSnapshot || undefined : undefined,
          undefined,
          sideChannels ? activitySnapshot : undefined,
          sideChannels ? timeline : undefined,
        );
      };
      const sendDelta = async (delta: string, reasoningDelta?: string, activity?: ActivityStep[]) => {
        // 任何一路增量都算「这一轮还在推进」（见 PRIVATE_TURN_STALL_MS）。
        if (delta || reasoningDelta || (activity && activity.length > 0)) {
          lastProgressAt = Date.now();
        }
        if (controller.signal.aborted) return;
        snapshot += delta;
        latestText = snapshot;
        if (snapshot.trim().length > 0) producedText = true;
        if (reasoningDelta) {
          reasoningSnapshot += reasoningDelta;
          const at = activeReasoningEntry();
          if (at !== null) timeline[at]![1] += reasoningDelta;
          else timeline.push(["r", reasoningDelta]);
        }
        if (activity) {
          // 工具步骤按 activity 快照里的顺序补进时间线：新步骤（id 没出现过）
          // 追加 ["s", id]；已有的只更新快照，时间线不动。claude/opencode 的
          // 工具在思考之后出现，顺序天然正确。
          const seen = new Set(timeline.filter((e): e is ["s", string] => e[0] === "s").map((e) => e[1]));
          for (const step of activity) {
            if (!seen.has(step.id)) timeline.push(["s", step.id]);
          }
          activitySnapshot = activity;
          // 同一份快照交给停滞守卫：它只看「有没有 running 的步骤」，不落盘。
          latestActivity = activity;
          // headless 的原生 question 工具没有应答方：立刻换成卡片交互并中止轮次。
          if (ctx.conversationType === 1 && !nativeQuestionHandled
            && this.handleNativeQuestionActivity(activity, {
              requesterId: ctx.requesterId,
              sessionKey: opts.sessionKey ?? turnSessionKey("private", ctx.requesterId),
            }, () => controller.abort())) {
            nativeQuestionHandled = true;
            return;
          }
        }
        const now = Date.now();
        // 只有「纯正文增量」才走短窗口，并且这一帧不带思考/过程流（见上）。
        // 带思考或带步骤的帧仍是全量快照，维持 900ms —— 降它会把消息体放大几十倍。
        const textOnly = delta.length > 0 && !reasoningDelta && !activity;
        const interval = textOnly ? STREAM_TEXT_FRAME_INTERVAL_MS : STREAM_FRAME_INTERVAL_MS;
        // 节流：距上一帧不足间隔时只攒不动，由下个 chunk 或终帧冲刷。
        if (now - lastSent < interval) {
          if (activity && pendingActivityFlush === null) {
            pendingActivityFlush = setTimeout(() => {
              pendingActivityFlush = null;
              void emitStreamingFrame(true);
            }, interval - (now - lastSent));
          }
          return;
        }
        await emitStreamingFrame(!textOnly);
      };
      let finalText = "";
      // 自动补跑：「撞在失败的工具上就没下文」（agent_incomplete + failedStep）
      // 时把失败原因回喂，让 agent 换写法接着答完 —— 用户看到它继续干活，而不是
      // 半句话加一行错误。只补一次：补跑仍失败就按原样发 failed 终帧。
      // （2026-10-20 现场：运维助手把 PowerShell 塞进 git-bash，command not found
      // 之后一声不吭，用户每问一句运维都要手动重发一次。）
      let continuationUsed = false;
      let turnPrompt = opts.prompt;
      for (;;) {
        try {
          finalText = await opts.turns.runTurnStreamed!(
            turnPrompt,
            opts.model,
            sendDelta,
            controller.signal,
            opts.sessionKey,
            interactiveTurnOptions,
          );
          break;
        } catch (err) {
        if (controller.signal.aborted) {
          // 兜底墙钟已经发过 failed 终帧时不再补 cancelled 帧（首终帧不可变，
          // 补了也会被 web 丢弃，徒增日志噪音）。
          if (!terminalSent) {
            await emit(seq, "cancelled", snapshot, reasoningSnapshot || undefined, undefined, activitySnapshot, timeline);
          }
          return;
        }
        const incomplete = err instanceof TurnIncompleteError ? err : undefined;
        if (!continuationUsed && incomplete?.code === "agent_incomplete" && incomplete.failedStep) {
          continuationUsed = true;
          console.warn(
            `auto-continue: conv=${ctx.conversationType}/${ctx.conversationId}`
            + ` req=${ctx.requestMessageId} step=${incomplete.failedStep.label}`
            + (incomplete.failedStep.command ? ` cmd=${incomplete.failedStep.command}` : ""),
          );
          turnPrompt = buildAutoContinuationPrompt(opts.prompt, incomplete);
          continue;
        }
        const errMsg = err instanceof Error ? err.message : String(err);
        const errorCode = incomplete ? incomplete.code : classifyTurnError(errMsg);
        // 「没答完」这一类失败带着已经产出的正文：终帧必须把它带上，否则用户
        // 刚在气泡里看到的半句话会凭空消失，只剩一行错误提示。
        const failedText = incomplete?.partialText ? incomplete.partialText : snapshot;
        // error_code 必须是标识符（无控制字符/无首尾空白/≤256 字节）：web 端
        // parseChatStreamEvent 校验不过就整帧丢弃。以前这里塞的是
        // errMsg.slice(0, 120)，stderr 一带换行整帧就没了 —— 前端于是永远
        // 「正在思考」。分类短码同时解决「帧被丢」和「前端该显示什么」。
        console.error(
          `stream turn failed: conv=${ctx.conversationType}/${ctx.conversationId}`
          + ` req=${ctx.requestMessageId} code=${errorCode}(${describeTurnError(errorCode)})`
          + ` text=${failedText.length} err=${errMsg}`,
        );
        await emit(seq, "failed", failedText, reasoningSnapshot || undefined, errorCode, activitySnapshot, timeline);
        if (ctx.conversationType === 1 && errorCode === "turn_timeout") {
          // 私聊超时占位（修复③）：群聊有服务端占位，私聊这条只能设备端补。
          sendTimeoutNoticeIfPrivate(errorCode);
        }
        if (opts.onError) {
          await opts.onError(errMsg);
          return;
        }
        throw err;
        }
      }
      // 已被 chat_stop 中止：不再发任何终帧（cancelled 帧只在 agent 轮
      // 因 abort 抛错时由 catch 分支发出；这里 turn 已正常返回，沉默即止）。
      if (controller.signal.aborted) {
        return;
      }
      // 上传本轮产出的文件，拿到 web 可引用的地址。必须在发终帧之前做：
      // web 端把「流式终帧」与「随后广播的兜底整包文本」按内容相等去重
      // （lib/ai-message-lifecycle.ts 的 streamEchoIndex），两者正文一旦不同，
      // 群里就会出现一对重复气泡。
      const uploaded = await this.collectArtifacts(artifactSnapshot);
      // 单聊二次确认：agent 正文里的 permission / question 标记解析成交互卡片，
      // 并把协议原文从正文剥掉（不把标记上屏）。
      let visibleText = this.ensureVisibleReply(finalText || snapshot, uploaded);
      if (ctx.conversationType === 1) {
        visibleText = this.emitInteractionCardsFromText(visibleText, {
          requesterId: ctx.requesterId,
          sessionKey: opts.sessionKey ?? turnSessionKey("private", ctx.requesterId),
        });
      }
      // 每轮一行诊断（不含正文）：排查「某个会话看不到思考/过程」时先看这里
      // —— 设备端唯一一处把三路快照的长度写进日志的地方。reasoning=0 说明
      // 这一轮的 agent 根本没吐思考文本（或它的结构化输出没开），不是 web 丢帧。
      console.log(
        `stream: conv=${ctx.conversationType}/${ctx.conversationId} req=${ctx.requestMessageId}`
        + ` text=${visibleText.length} reasoning=${reasoningSnapshot.length}`
        + ` activity=${activitySnapshot.length} frames=${seq}`
        // 这一轮的真实墙钟耗时。群聊越序排查时先看它：超过服务端空闲窗口
        // （120s）而心跳全绿 → 服务端在等，是 agent 本身慢；耗时正常却越序
        // → 心跳断了（见 relay ping 日志）。
        + ` elapsed=${Math.round((Date.now() - turnStartedAt) / 1000)}s`,
      );
      // 伪流式回放：本轮**几乎没发出正文**时（agent 一次性吐全文），客户端
      // 全程只收到开头那个空帧，于是「转圈几分钟 → 全文一次性蹦出」。
      // 已知会这样的：openclaw（`agent --local --json` 只给一次性信封）、
      // 以及部分 opencode 版本在 `--format json` 下整段缓冲（2026-10-23 实测
      // 70s 内零字节输出）。正文已经在手上，分片回放成 streaming 帧，观感与
      // 真流式一致，也比「白等」诚实。
      //
      // 只补「客户端还没看到的那一段」：帧是全量快照，客户端按 seq 覆盖，
      // 回放比当前快照更短的正文会让气泡里的字倒退。snapshot 是单调增长的，
      // 任何已发出的帧都不超过它，所以从 snapshot.length 开始分片是安全的。
      const replayFrom = snapshot.length;
      if (!controller.signal.aborted
        && visibleText.startsWith(snapshot)
        && visibleText.length - replayFrom >= 80) {
        const total = visibleText.length;
        // 4~24 片；总时长控制在 ~4s 以内（片多则间隔自动缩短）。
        const slices = Math.min(24, Math.max(4, Math.ceil((total - replayFrom) / 120)));
        const size = Math.ceil((total - replayFrom) / slices);
        const gap = Math.min(220, Math.floor(4000 / slices));
        console.log(
          `stream replay: conv=${ctx.conversationType}/${ctx.conversationId}`
          + ` from=${replayFrom} to=${total} frames=${slices}`,
        );
        for (let end = replayFrom; end < total; end += size) {
          if (controller.signal.aborted) break;
          const sliceEnd = Math.min(total, end + size);
          await emit(
            seq,
            "streaming",
            visibleText.slice(0, sliceEnd),
            reasoningSnapshot || undefined,
            undefined,
            activitySnapshot,
            timeline,
          );
          seq += 1;
          if (sliceEnd < total) await new Promise<void>((resolve) => setTimeout(resolve, gap));
        }
      }
      await emit(seq, "completed", visibleText, reasoningSnapshot || undefined, undefined, activitySnapshot, timeline);
      // 终帧补发一次（同 seq、同内容）。它是唯一让气泡收尾的帧：一旦没落地，
      // 前端就一直转圈（还在显示「停止生成」），随后这条兜底整包文本会被
      // 当成第二条回复追加 —— 界面上就是两条一模一样的回答（2026-10-26 现场，
      // 一条终帧实测被切成 16 块，任何一块丢失都会重演）。
      //
      // 重复终帧在两端都是幂等的：web 端 mergeChatStreamMessage 对「已是终态 +
      // 同 seq」直接返回原列表；分块路径按 messageId(=wire_sha) 命中 completed
      // 缓存，判为 replay 后丢弃。所以这里只花一次冗余流量，换「至少送达一次」。
      if (!controller.signal.aborted) {
        await new Promise<void>((resolve) => setTimeout(resolve, TERMINAL_RESEND_GAP_MS));
        await emit(seq, "completed", visibleText, reasoningSnapshot || undefined, undefined, activitySnapshot, timeline);
      }
      await opts.fallback(visibleText);
      // 记账只认**成功收尾**的轮次（终帧与 command_result 都已发出）。中止、
      // 超时、失败的轮次不记账 —— 那种情况服务端重派是合理的，应该真跑一遍。
      this.deps.answeredTurns?.remember(ctx.requestMessageId, {
        at: Date.now(),
        streamId: ctx.streamId,
        seq,
        text: visibleText,
        requesterId: ctx.requesterId,
        conversationType: ctx.conversationType,
        conversationId: ctx.conversationId,
      });
      await this.sendArtifactMessages(ctx, uploaded);
    } catch (err) {
      // 失败必须留痕 + 发终帧。原来这条路径只有 finally：异常冒泡出去，
      // 前端收不到任何终态（「正在思考」永远转圈），设备端也没有一行日志
      // —— 18:13 的现场就是 hermes 的模型 429 每轮静默失败，服务端照常派
      // 下一位，看起来像「上一位卡住、下一位抢话」。
      const errMsg = err instanceof Error ? err.message : String(err);
      const incomplete = err instanceof TurnIncompleteError ? err : undefined;
      const errorCode = incomplete ? incomplete.code : classifyTurnError(errMsg);
      console.error(
        `stream failed: conv=${ctx.conversationType}/${ctx.conversationId}`
        + ` req=${ctx.requestMessageId}`
        + ` elapsed=${Math.round((Date.now() - turnStartedAt) / 1000)}s`
        + ` code=${errorCode}(${describeTurnError(errorCode)})`
        + ` err=${errMsg}`,
      );
      // chat_stop 的收尾由 handleChatStop 负责，别在这里抢发帧；内层分支已经
      // 发过终帧时也不再补发（否则会把「没答完」的短码和半截正文顶成空）。
      if (!controller.signal.aborted && !terminalSent) {
        await emit(seq, "failed", incomplete?.partialText ?? "", undefined, errorCode);
      }
      if (ctx.conversationType === 1 && errorCode === "turn_timeout") {
        sendTimeoutNoticeIfPrivate(errorCode);
      }
      // 中继轮（your_turn）必须回 command_result：服务端靠它推进下一位，
      // 不回就只能干等超时。重复回包由服务端按 requestID 吞掉，安全。
      //
      // 但被 `discussion_cancel` 安静掐掉的轮次例外（见 ActiveStream.quietAbort）：
      // 房间已进入 cancelled 终态，再回一条 error 只会在时间线上多一个失败气泡。
      const quietAbort = this.activeStreams.get(ctx.streamId)?.quietAbort === true;
      if (opts.onError && !quietAbort) {
        await opts.onError(errMsg).catch(() => {});
      }
    } finally {
      // 停滞守卫随轮次结束撤掉：晚到的一次检查只会重复收尾。
      if (stallTimer !== null) {
        clearInterval(stallTimer);
      }
      // 心跳随轮次结束：终帧/取消/失败之后都不再发。
      if (pingTimer !== null) {
        clearInterval(pingTimer);
        pingTimer = null;
      }
      if (pingFailures > 0) {
        console.error(`relay ping summary: ${pingFailures} failure(s) req=${ctx.requestMessageId}`);
      }
      // 补偿帧还在等就别再发了：这一轮已经收尾，晚到的帧只会顶掉终帧。
      if (pendingActivityFlush !== null) {
        clearTimeout(pendingActivityFlush);
        pendingActivityFlush = null;
      }
      this.activeStreams.delete(ctx.streamId);
    }
  }

  /**
   * 采集本轮 agent 产出的文件并上传。任何一步失败都只是「这一轮没有附件」，
   * 绝不能把正常回复带崩 —— 采集是锦上添花，不是回复的必经环节。
   */
  private async collectArtifacts(snapshot: WorkdirSnapshot | undefined): Promise<UploadedArtifact[]> {
    const dir = this.deps.artifactDir;
    const upload = this.deps.uploadArtifact;
    if (!dir || !snapshot || !upload) return [];
    let produced: ProducedArtifact[];
    try {
      produced = collectProducedArtifacts(dir, snapshot);
    } catch (err) {
      console.error("artifact scan failed:", err instanceof Error ? err.message : err);
      return [];
    }
    const uploaded: UploadedArtifact[] = [];
    for (const artifact of produced) {
      try {
        const result = await upload(artifact);
        if (result) uploaded.push(result);
      } catch (err) {
        console.error(
          `artifact upload failed (${artifact.name}):`,
          err instanceof Error ? err.message : err,
        );
      }
    }
    if (uploaded.length > 0) {
      console.log(`artifacts: uploaded ${uploaded.length} file(s) for this turn`);
    }
    return uploaded;
  }

  /** 把产出文件作为可点击的气泡发进本轮会话（私聊/群/聊天室/讨论组同一条路）。 */
  private async sendArtifactMessages(
    ctx: { conversationType: 1 | 3 | 4; conversationId: string },
    uploaded: UploadedArtifact[],
  ): Promise<void> {
    const sendStream = this.deps.sendStream;
    if (!sendStream || uploaded.length === 0) return;
    for (const file of uploaded) {
      const payload = JSON.stringify({
        msg_type: "file_message",
        protocol_version: 1,
        node_id: this.deps.nodeId || this.deps.selfUserId || "",
        file,
      });
      try {
        await sendStream(ctx.conversationType, ctx.conversationId, "file_message", payload);
      } catch (err) {
        console.error("artifact message send failed:", err instanceof Error ? err.message : err);
      }
    }
  }

  /**
   * 正文兜底：agent 写盘不打印是常态（尤其被要求「生成个文件」时），此时
   * stdout 为空。空正文在中继那边会被当成「该成员没有产出」，在私聊里则表现
   * 为一个永远填不满的气泡 —— 两种都是用户眼里的「没有任何回复」。所以这里
   * 用「已生成哪些文件」或一句明确的说明把空正文补上。
   *
   * 注意只补空正文：agent 用 ```html 代码块作答时正文非空，得原样交给
   * deliverAgentReply 走卡片，不能被这里改写。
   */
  private ensureVisibleReply(text: string, uploaded: UploadedArtifact[]): string {
    if (text.trim()) return text;
    if (uploaded.length > 0) {
      return `已生成 ${uploaded.length} 个文件：${uploaded.map((file) => file.name).join("、")}`;
    }
    return "（本轮没有产出内容）";
  }

  /**
   * 本节点的模型目录；取不到 / 为空一律返回 null（= 「不知道有哪些模型」）。
   *
   * loader 自带 TTL 缓存与 inflight 去重，正常路径上这次调用是内存命中。
   */
  private async loadCatalogOrNull(): Promise<DiscussionModelCatalog | null> {
    try {
      const catalog = await this.deps.loadModelCatalog?.();
      if (!catalog || !Array.isArray(catalog.providers) || catalog.providers.length === 0) return null;
      return catalog;
    } catch {
      return null;
    }
  }

  /**
   * 这一轮实际用于 agent 的模型。
   *
   * 优先级不变（per-user `/use-model` 优先，其次服务端下发的角色模型），但多一步
   * **自愈**：per-user 偏好指向一个本节点已经没有的 route 时，清掉它并回退 ——
   * 否则这个人之后每一轮 agent 都起不来（2026-11-05：设备上存着
   * `quukk_direct/glm-5.2`，目录里只有 `quukk`，用户看到的就是「发什么都不回」）。
   *
   * 目录取不到时不校验也不清除：枚举失败是设备的问题，不该顺手丢掉用户的选择。
   */
  private async resolveTurnModel(requesterId: string, fallback?: string): Promise<string | undefined> {
    const store = this.deps.userModels;
    const route = store?.get(requesterId);
    if (!route) return fallback;
    const catalog = await this.loadCatalogOrNull();
    if (!catalog) return route;
    if (routeInCatalog(catalog, route)) return route;
    store?.set(requesterId, null);
    console.warn(
      `turn model: dropped stale per-user route=${route} user=${requesterId}`
      + ` (not in this node's catalog) — falling back to ${fallback ?? "node default"}`,
    );
    return fallback;
  }

  // `/use-model`：改「这个人」在本节点上用的模型，并立即回执。
  //
  // 刻意不进 agent、也不占用会话队列：用户点一下模型下拉就在等一个响应，spawn
  // 一个 agent 冷启动好几秒，还会把队列里真正的提问挤到后面。
  private async handleUseModelCommand(fromUserId: string, command: UseModelCommand): Promise<void> {
    const store = this.deps.userModels;
    if (!store) {
      await this.deps.send(
        fromUserId,
        "RC:TxtMsg",
        JSON.stringify({
          content: "本节点不支持按用户切换模型，请在设备管理里调整默认模型。",
        }),
      ).catch(() => { });
      return;
    }

    if (command.kind === "set") {
      // 只接受节点上真的有的 route。写进来的值会被无限期沿用，写错一个就
      // 等于给这个人按了「以后每轮都别回」的开关（见 routeInCatalog 注释）。
      const catalog = await this.loadCatalogOrNull();
      if (catalog && !routeInCatalog(catalog, command.route)) {
        console.log(
          `use-model: rejected unknown route=${command.route} user=${fromUserId}`,
        );
        await this.deps.send(
          fromUserId,
          "RC:TxtMsg",
          JSON.stringify({
            content: `节点上没有 ${command.route} 这个模型，未切换。发送 /use-model 查看当前模型。`,
          }),
        ).catch(() => { });
        return;
      }
      store.set(fromUserId, command.route);
    } else if (command.kind === "clear") {
      store.set(fromUserId, null);
    }

    const current = store.get(fromUserId);
    const ack = formatUseModelAck(command, current);
    console.log(
      `use-model: user=${fromUserId} action=${command.kind}` +
      `${command.kind === "set" ? ` route=${command.route}` : ""} -> ${current ?? "(node default)"}`,
    );
    await this.deps.send(fromUserId, "RC:TxtMsg", JSON.stringify({ content: ack })).catch(() => { });
  }

  // chat_stop 处理：取消活动流并回执。
  //
  // 三级定位（精确 → 轮次 → 会话）：
  //  1. stream_id 精确命中：正常路径，web 回传的就是我们发出去的那个 id。
  //  2. request_message_id 命中：帧上那个 id 与本地 key 对不上（web 拿到的是
  //     占位气泡、或帧在途丢了），但轮次是同一轮。
  //  3. 同会话唯一在飞轮次：私聊/群聊每会话并发恒为 1（queueDepth 1），所以
  //     「这个会话里只有一轮在跑」是确定的事实，不是猜测。
  // 三级都不中才 reject —— 并且在 reject 之前把「注册了几条」打进日志，
  // 否则又是「点了停止没反应，日志里也看不出为什么」。
  private async handleChatStop(
    msg: InboundIMMessage,
    requestId: string,
    streamId: string,
    requestMessageId: string,
  ): Promise<void> {
    const found = this.locateActiveStream(msg, streamId, requestMessageId);
    if (!found) {
      console.log(
        `chat_stop: rejected no_active_task stream=${streamId}`
        + ` request_message_id=${requestMessageId || "-"}`
        + ` active=${this.activeStreams.size}`,
      );
      await this.sendStopResult(msg, requestId, streamId, "rejected", "no_active_task");
      return;
    }
    const { streamKey, stream, matchedBy } = found;
    const wasAborted = stream.controller.signal.aborted;
    stream.controller.abort();
    this.activeStreams.delete(streamKey);
    console.log(
      `chat_stop: accepted stream=${streamKey} match=${matchedBy}`
      + ` req=${stream.requestMessageId} requester_aborted=${wasAborted}`,
    );
    await this.sendStopResult(msg, requestId, streamId, "accepted", "stop_requested");
  }

  /**
   * 服务端「停止讨论」：掐掉本地在飞的讨论轮次，并按 v3 契约回
   * `discussion_cancel_ack`。
   *
   * 定位顺序：
   *   1. `targetRequestId`（v3 交互轮带）—— 精确到某一轮，同房间其他节点不受
   *      影响；
   *   2. `chatroomId`（v2 只带这个）—— 命中该房间所有在飞轮次。讨论房间本来
   *      就只有本节点在跑自己的轮次，一起掐是正确语义；
   *   3. 两个都没有 —— 退到「非私聊轮次」，绝不误伤单聊（单聊没有讨论的概念，
   *      一条脏包不该把用户正在等的普通回复掐掉）。
   *
   * 无论有没有命中都要回 ack：服务端在 v3 链路里就是靠它判断「节点已确认
   * 中断」，不回会让这一轮等到超时才失败。
   */
  private async handleDiscussionCancel(
    msg: InboundIMMessage,
    cancel: DiscussionCancelRequest,
  ): Promise<void> {
    const candidates = [...this.activeStreams.entries()].filter(([, stream]) => {
      if (cancel.targetRequestId) return stream.requestMessageId === cancel.targetRequestId;
      if (cancel.chatroomId) return stream.conversationId === cancel.chatroomId;
      return stream.conversationType !== 1;
    });
    // 不复用答案台账判 already_terminal 之前的顺序：先看有没有在飞的轮次，
    // 有就是 cancelled；没有再看台账（这一轮早就答完，通知来晚了）。
    let alreadyTerminal = false;
    if (candidates.length === 0 && cancel.targetRequestId) {
      alreadyTerminal = Boolean(this.deps.answeredTurns?.get(cancel.targetRequestId));
    }
    for (const [, stream] of candidates) {
      stream.quietAbort = true;
      stream.controller.abort();
    }
    const result = candidates.length > 0
      ? "cancelled"
      : alreadyTerminal ? "already_terminal" : "not_started";
    console.log(
      `discussion_cancel: result=${result} discussion=${cancel.discussionId || "-"}`
      + ` room=${cancel.chatroomId || "-"} target_req=${cancel.targetRequestId || "-"}`
      + ` aborted=${candidates.map(([, stream]) => stream.requestMessageId).join(",") || "-"}`,
    );
    const ack = buildDiscussionCancelAck(cancel, {
      selfUserId: this.deps.selfUserId,
      abortedRequestId: candidates[0]?.[1].requestMessageId,
      result,
    });
    await this.deps.send(msg.fromUserId, "command", ack).catch((err: unknown) => {
      // 回执失败只记日志：本地该停已经停了，回执丢了最多让服务端多等一轮超时，
      // 不能反过来把「停止」算成失败。
      console.warn("discussion_cancel: ack send failed", err);
    });
  }

  /** 见 handleChatStop 的三级定位。返回命中的 key 与「靠哪一级命中」。 */
  private locateActiveStream(
    msg: InboundIMMessage,
    streamId: string,
    requestMessageId: string,
  ): { streamKey: string; stream: ActiveStream; matchedBy: "stream" | "request" | "conversation" } | undefined {
    const exact = this.activeStreams.get(streamId);
    if (exact) return { streamKey: streamId, stream: exact, matchedBy: "stream" };
    if (requestMessageId) {
      for (const [key, stream] of this.activeStreams) {
        if (stream.requestMessageId === requestMessageId) {
          return { streamKey: key, stream, matchedBy: "request" };
        }
      }
    }
    // 停止请求是从请求者那一侧发来的；私聊轮的 conversationId 就是请求者，
    // 群/聊天室轮则是房间 id（web 不会替别人的房间点停止，这里仍要求同发送者）。
    const sameConversation = [...this.activeStreams].filter(([, stream]) => (
      stream.conversationType === msg.conversationType
      && stream.conversationId === msg.fromUserId
    ));
    if (sameConversation.length === 1) {
      const [key, stream] = sameConversation[0]!;
      return { streamKey: key, stream, matchedBy: "conversation" };
    }
    return undefined;
  }

  private async sendStopResult(
    msg: InboundIMMessage,
    requestId: string,
    streamId: string,
    status: "accepted" | "rejected",
    code: string,
  ): Promise<void> {
    const frame = JSON.stringify({
      msg_type: "chat_stop_result",
      protocol_version: 1,
      request_id: requestId,
      stream_id: streamId,
      node_id: this.deps.nodeId || this.deps.selfUserId || "",
      status,
      code,
    });
    await this.deps.send(msg.fromUserId, "chat_stop_result", frame).catch(() => {});
  }

  // A node must never treat its own message as a user prompt. 融云 echoes a
  // client's own outgoing messages back to that same client (multi-device
  // sync) and the Node shim runs without IndexDB, so the SDK cannot dedupe
  // them — every reply would come back as a new prompt, forever. That loop
  // keeps the conversation queue busy (1 slot per conversation) and starves
  // real traffic: the web's 默认模型 panel then never gets an answer.
  private isOwnMessage(msg: InboundIMMessage): boolean {
    const self = this.deps.selfUserId;
    return Boolean(self) && msg.fromUserId === self;
  }

  // Answers the web's 设备管理 → 默认模型 panel. A fetch failure or an agent
  // with no model-list command still gets a well-formed (empty) catalog back,
  // so the panel settles on "使用节点默认模型" rather than timing out.
  //
  // Two guards keep the replay storm from destroying the answer:
  //  - the web aborts after 8s (15s while offline), so a request older than
  //    STALE_MODEL_CATALOG_REQUEST_MS is already unanswerable — skip it;
  //  - 融云 replays the whole offline history on every reconnect, so the same
  //    requestId arrives again and again — answer each id at most once.
  // Without these, a single reconnect fires dozens of responses in one tick
  // and RongCloud rejects them all with 20604 (SEND_FREQUENCY_TOO_FAST).
  /**
   * 设备运行状态（`device_status_request` → `device_status_report`）。
   *
   * 面板的「系统健康状态 / 会话列表 / 任务队列」全靠这一条。以前 CLI 根本没接，
   * 三端详情页固定等满 15 秒超时，再报「设备可能离线」—— 而设备一直在线，
   * 这条误导文案让排查方向整体跑偏（2026-11-05 现场）。
   *
   * 只读、无副作用：面板每展开一次就请求一次，绝不写盘。
   */
  private async handleDeviceStatusRequest(
    msg: InboundIMMessage,
    request: DeviceStatusRequest,
  ): Promise<void> {
    if (isStaleDeviceStatusRequest(request)) {
      console.log(`device status: skipping stale request ${request.requestId}`);
      return;
    }
    const sessions = sessionsFromTable(this.deps.loadAgentSessions?.() ?? {});
    const report = buildDeviceStatusReport(request, {
      version: this.deps.nodeVersion ?? "",
      ...(this.deps.agentName ? { agentName: this.deps.agentName } : {}),
      sessions,
      diagnostics: buildRuntimeDiagnostics({
        pid: process.pid,
        uptimeSec: process.uptime(),
        rssBytes: process.memoryUsage().rss,
        ...(this.deps.agentName ? { agentName: this.deps.agentName } : {}),
        sessionCount: sessions.length,
      }),
    });
    // 回给请求方本人：面板只关心自己那台设备的快照。
    await this.deps.send(msg.fromUserId, "command", report);
    console.log(
      `device status: answered ${request.requestId} (${sessions.length} session(s), ${process.uptime().toFixed(0)}s up)`,
    );
  }

  private async handleModelCatalogRequest(
    msg: InboundIMMessage,
    request: ModelCatalogRequest,
  ): Promise<void> {
    if (request.timestamp !== undefined) {
      const ageMs = Date.now() - request.timestamp;
      if (ageMs > STALE_MODEL_CATALOG_REQUEST_MS) {
        console.log(`model catalog: skipping stale request ${request.requestId} (${ageMs}ms old)`);
        return;
      }
    }
    if (this.answeredCatalogRequests.has(request.requestId)) {
      console.log(`model catalog: skipping replayed request ${request.requestId} (already answered)`);
      return;
    }
    let catalog = EMPTY_MODEL_CATALOG;
    const startedAt = Date.now();
    console.log(`model catalog: request ${request.requestId} from ${msg.fromUserId}`);
    try {
      catalog = (await this.deps.loadModelCatalog?.(request.refresh === true)) ?? EMPTY_MODEL_CATALOG;
    } catch (err) {
      console.error("model catalog lookup failed:", err instanceof Error ? err.message : err);
    }
    const providers = catalog.providers.length;
    const models = catalog.providers.reduce((n, p) => n + p.models.length, 0);
    await this.deps.send(msg.fromUserId, "command", buildModelCatalogResponse(request, catalog));
    // Only remember it once the response is actually on the wire; a failed send
    // must stay retryable (the transport retries rate-limited sends itself).
    this.rememberAnsweredCatalogRequest(request.requestId);
    console.log(
      `model catalog: answered ${request.requestId} in ${Date.now() - startedAt}ms (${providers} provider(s), ${models} model(s))`,
    );
  }

  /**
   * 写「这台 agent 的默认对话模型」（通讯录 → 智能体详情 →「默认模型」）。
   *
   * 为什么需要单独一条协议：面板过去只把值存进浏览器 localStorage，再由 web 在
   * 「打开与该设备的单聊」时补发 `/use-model`。于是换浏览器就丢，而群聊 / 讨论组
   * 的轮次由服务端派发、根本不经过那条补发 —— 用户设了模型却什么都看不见，
   * 这就是「设置默认模型好像无用」的真身。
   *
   * 回执里带的是**落盘后**的真实值（null = 已清除），不是请求里的值：写失败时
   * （只读 home / 磁盘满）面板要能显示"还是老值"，而不是假装改成功。
   */
  async handleAgentDefaultModelRequest(
    msg: InboundIMMessage,
    request: AgentDefaultModelRequest,
  ): Promise<void> {
    const store = this.deps.agentDefaultModel;
    const reply = async (model: string | null, error: string | null): Promise<void> => {
      await this.deps.send(msg.fromUserId, "command", buildAgentDefaultModelResponse(request, model, error));
    };
    if (!store) {
      // 老节点 / 独立 run 模式没有这个 store：如实回一句，别让面板等到超时。
      await reply(null, "本节点不支持设置默认模型");
      return;
    }
    if (this.answeredCatalogRequests.has(request.requestId)) {
      console.log(`default model: skipping replayed request ${request.requestId} (already answered)`);
      return;
    }
    let error: string | null = null;
    try {
      store.set(request.model);
      // 让目录缓存失效：面板保存完会立刻重拉目录回显，5 分钟旧缓存会把刚写进去
      // 的值打回去，用户看到的就是"设了没生效"。
      this.deps.onDefaultModelChanged?.();
    } catch (err) {
      error = err instanceof Error ? err.message : String(err);
    }
    await reply(store.get() ?? null, error);
    this.rememberAnsweredCatalogRequest(request.requestId);
    console.log(
      `default model: ${request.model === null ? "cleared" : request.model} by ${msg.fromUserId}` +
      (error ? ` (error: ${error})` : ""),
    );
  }

  /**
   * Answers the web's 设备详情 → 一键唤醒.
   *
   * Always answers, even when the probe itself blows up: a well-formed
   * probe_failed settles the browser's promise in milliseconds, whereas a
   * dropped packet leaves it waiting out the full timeout (the exact failure
   * mode this whole exchange replaces).
   */
  async handleRuntimeRecovery(
    msg: InboundIMMessage,
    request: RuntimeRecoveryRequest,
  ): Promise<void> {
    if (request.timestamp !== undefined) {
      const ageMs = Date.now() - request.timestamp;
      if (ageMs > STALE_RUNTIME_RECOVERY_REQUEST_MS) {
        console.log(`runtime recovery: skipping stale request ${request.requestId} (${ageMs}ms old)`);
        return;
      }
    }
    if (this.answeredRecoveryRequests.has(request.requestId)) {
      console.log(`runtime recovery: skipping replayed request ${request.requestId} (already answered)`);
      return;
    }
    const startedAt = Date.now();
    console.log(
      `runtime recovery: action=${request.action} id=${request.requestId} from ${msg.fromUserId}`,
    );
    let result: RuntimeRecoveryResult = {
      code: "probe_failed",
      message: "runtime probe unavailable on this node",
    };
    try {
      result = (await this.deps.probeRuntime?.(request.action)) ?? result;
    } catch (err) {
      console.error("runtime recovery failed:", err instanceof Error ? err.message : err);
    }
    await this.deps.send(
      msg.fromUserId,
      "command",
      buildRuntimeRecoveryResponse(request, result, this.deps.agentName),
    );
    // Remembered only once the response is actually on the wire, so a failed
    // send stays retryable (the transport retries rate-limited sends itself).
    this.rememberAnsweredRecoveryRequest(request.requestId);
    console.log(
      `runtime recovery: action=${request.action} code=${result.code} in ${Date.now() - startedAt}ms`,
    );
  }

  private rememberAnsweredRecoveryRequest(requestId: string): void {
    this.answeredRecoveryRequests.add(requestId);
    // Bounded: Set keeps insertion order, so drop the oldest entries.
    while (this.answeredRecoveryRequests.size > 256) {
      const oldest = this.answeredRecoveryRequests.values().next().value;
      if (oldest === undefined) break;
      this.answeredRecoveryRequests.delete(oldest);
    }
  }

  /**
   * Answers the admin 「测试角色推荐」 button.
   *
   * Asks this node's agent to propose the discussion roles for a topic, then
   * replies with a command_result carrying them. Always replies — even on a bad
   * model answer — because a silent drop leaves the admin waiting out its whole
   * timeout, which is indistinguishable from a dead node.
   *
   * Two guards, same reasoning as the model-catalog exchange: the admin's wait
   * is bounded, so a replay older than STALE_ROLE_RECOMMEND_REQUEST_MS is
   * already unanswerable; and 融云 replays the offline history on every
   * reconnect, so each requestId is answered at most once.
   */
  async handleRoleRecommend(
    msg: InboundIMMessage,
    cmd: { request_id: string; params?: Record<string, unknown> },
    turns: TurnRunner,
  ): Promise<void> {
    // The caller has already matched service/action; re-parse for the params.
    const request = parseRoleRecommendRequest({
      request_id: cmd.request_id,
      service: "discussion",
      action: ROLE_RECOMMEND_ACTION,
      params: cmd.params,
    });
    if (!request) {
      return;
    }
    if (request.timestamp !== undefined) {
      const ageMs = Date.now() - request.timestamp;
      if (ageMs > STALE_ROLE_RECOMMEND_REQUEST_MS) {
        console.log(
          `role recommend: skipping stale request ${request.requestId} (${ageMs}ms old)`,
        );
        return;
      }
    }
    if (this.answeredRoleRecommendRequests.has(request.requestId)) {
      console.log(`role recommend: skipping replayed request ${request.requestId} (already answered)`);
      return;
    }

    // 最新覆盖：同一节点同时只跑一个推荐回合。
    //
    // 推荐请求是绕过会话队列直接并发的（见 run.ts），而服务端只等 60s 就放弃
    // 并把这一批作废。于是「服务端超时 → 用户点重试 → 设备端那个回合还在跑」
    // 会越叠越多：每个残留回合都占一份上游额度，新回合要跟它们抢，越点越慢、
    // 越慢越超时（2026-11-12 现场：第一批 17s，紧接着的第二批 64s，第三第四更差）。
    // 用户在向导里点「换一批 / 重试」的真实意图就是「上一个不要了」，所以这里
    // 直接 kill 掉被顶替的那一轮，绝不并存。
    const superseded = this.activeRoleRecommend;
    if (superseded) {
      superseded.controller.abort();
      console.log(
        `role recommend: aborting superseded request ${superseded.requestId} (new ${request.requestId})`,
      );
    }
    const controller = new AbortController();
    this.activeRoleRecommend = { requestId: request.requestId, controller };

    const startedAt = Date.now();
    console.log(
      `role recommend: request ${request.requestId} max_roles=${request.maxRoles} from ${msg.fromUserId}`,
    );
    let reply: string;
    // 上游用量（本回合的输入/输出 token）：只有 serve 模式拿得到，拼在 answered
    // 日志尾部 —— 下一轮排查「为什么这轮 90 秒」先看这里，而不是从慢猜起。
    let usageText = "";
    try {
      // 管理端「讨论主持 AI」配的模型优先（params.model）：讨论轮次那条链路
      // （your_turn → resolveTurnModel(params.model)）早就尊重它了，唯独推荐
      // 把它丢掉、永远落在节点默认模型上 —— 2026-11-12 现场：主持节点默认是
      // 一个额度用尽的 OpenCode 免费模型，终端里 MiniMax 明明能用，推荐却
      // 每次都回「Free usage limit reached」。request.model 为空时行为与
      // 过去完全一致（回落节点默认）。
      const output = await turns.runTurn(buildRoleRecommendPrompt(request), request.model, undefined, {
        signal: controller.signal,
        // 设备端必须在服务端放弃之前收手：服务端 60s 就作废这一批，而 runTurn
        // 默认 300s —— 差了 5 倍，一个慢回合会在服务端超时后还继续烧 4 分钟，
        // 跟用户重试起的新回合抢同一份上游额度，越点越慢。
        timeoutMs: request.timeoutMs ?? ROLE_RECOMMEND_TURN_TIMEOUT_MS,
        // 推荐只是"问一句、拿一段 JSON"：用精简回合（换掉 build 系统提示 + 关
        // 全部工具），把每轮的 2.9 万输入 token 压到 1.7 千 —— 这是这一轮"变快"
        // 的主要来源，与超时窗口无关。
        lean: true,
        onUsage: (usage) => {
          usageText = ` in=${usage.inputTokens} out=${usage.outputTokens} reason=${usage.reasoningTokens}`;
        },
      });
      const roles = parseRoleRecommendationOutput(output, request.maxRoles);
      const turnElapsedMs = Date.now() - startedAt;
      reply = roles
        ? buildRoleRecommendationResponse(request.requestId, roles, turnElapsedMs)
        : buildRoleRecommendationError(
            request.requestId,
            "role recommendation invalid",
            turnElapsedMs,
          );
      if (roles) {
        console.log(
          `role recommend: answered ${request.requestId} with ${roles.length} role(s) in ${turnElapsedMs}ms${usageText}`,
        );
      } else {
        console.error(`role recommend: could not parse an answer for ${request.requestId}`);
      }
    } catch (err) {
      if (controller.signal.aborted) {
        // 被更新的推荐请求顶替：服务端那一批早已作废，回话没有意义（还会多占
        // 一条命令发送额度）。记进 answered 集，让融云重放时不再白跑一遍。
        console.log(
          `role recommend: superseded request ${request.requestId} aborted after ${Date.now() - startedAt}ms`,
        );
        this.answeredRoleRecommendRequests.add(request.requestId);
        return;
      }
      const message = err instanceof Error ? err.message : "agent turn failed";
      console.error(`role recommend: agent turn failed for ${request.requestId}: ${message}`);
      reply = buildRoleRecommendationError(request.requestId, message, Date.now() - startedAt);
    } finally {
      // 只清理自己那一个：被顶替时 activeRoleRecommend 已经指向新请求了。
      if (this.activeRoleRecommend?.requestId === request.requestId) {
        this.activeRoleRecommend = undefined;
      }
    }

    await this.deps.send(msg.fromUserId, "command", reply);
    // Remembered only once the reply is on the wire, so a failed send stays
    // retryable (the transport retries rate-limited sends itself).
    this.answeredRoleRecommendRequests.add(request.requestId);
    while (this.answeredRoleRecommendRequests.size > 256) {
      const oldest = this.answeredRoleRecommendRequests.values().next().value;
      if (oldest === undefined) break;
      this.answeredRoleRecommendRequests.delete(oldest);
    }
  }

  /**
   * 讨论组标题总结：主持节点跑一个精简回合，把议题压成 ≤10 字的一句话标题。
   * 与角色推荐同族（command 往返 + 精简回合），但更短、更轻，失败只影响标题。
   */
  async handleTitleSummarize(
    msg: InboundIMMessage,
    cmd: { request_id: string; params?: Record<string, unknown> },
    turns: TurnRunner,
  ): Promise<void> {
    const request = parseTitleSummarizeRequest({
      request_id: cmd.request_id,
      service: "discussion",
      action: SUMMARIZE_TITLE_ACTION,
      params: cmd.params,
    });
    if (!request) return;
    if (request.timestamp !== undefined) {
      const ageMs = Date.now() - request.timestamp;
      if (ageMs > STALE_TITLE_SUMMARIZE_REQUEST_MS) {
        console.log(`title summarize: skipping stale request ${request.requestId} (${ageMs}ms old)`);
        return;
      }
    }
    if (this.answeredTitleSummarizeRequests.has(request.requestId)) {
      console.log(`title summarize: skipping replayed request ${request.requestId}`);
      return;
    }

    const startedAt = Date.now();
    let reply: string;
    try {
      const output = await turns.runTurn(buildTitleSummarizePrompt(request), request.model, undefined, {
        timeoutMs: request.timeoutMs,
        lean: true,
      });
      const title = parseTitleOutput(output);
      reply = title
        ? buildTitleSummarizeResponse(request.requestId, title, Date.now() - startedAt)
        : buildTitleSummarizeError(request.requestId, "title summary invalid", Date.now() - startedAt);
      if (title) {
        console.log(`title summarize: answered ${request.requestId} with "${title}" in ${Date.now() - startedAt}ms`);
      }
    } catch (err) {
      const message = err instanceof Error ? err.message : "agent turn failed";
      console.error(`title summarize: agent turn failed for ${request.requestId}: ${message}`);
      reply = buildTitleSummarizeError(request.requestId, message, Date.now() - startedAt);
    }

    await this.deps.send(msg.fromUserId, "command", reply);
    this.answeredTitleSummarizeRequests.add(request.requestId);
    while (this.answeredTitleSummarizeRequests.size > 256) {
      const oldest = this.answeredTitleSummarizeRequests.values().next().value;
      if (oldest === undefined) break;
      this.answeredTitleSummarizeRequests.delete(oldest);
    }
  }

  private rememberAnsweredCatalogRequest(requestId: string): void {
    this.answeredCatalogRequests.add(requestId);
    // Bounded: Set keeps insertion order, so drop the oldest entries.
    while (this.answeredCatalogRequests.size > 256) {
      const oldest = this.answeredCatalogRequests.values().next().value;
      if (oldest === undefined) break;
      this.answeredCatalogRequests.delete(oldest);
    }
  }

  // Agent replies containing fenced ```html blocks become preview cards;
  // plain text goes out as the usual RC:TxtMsg bubble.
  private async deliverAgentReply(toUserId: string, out: string, opsAgent?: string): Promise<void> {
    const { blocks, rest } = extractHtmlFence(out);
    if (blocks.length === 0) {
      // opsAgent：运维轮的回复信封带上入口 agent（web 端按它归属面板）。
      await this.deps.send(toUserId, "RC:TxtMsg", JSON.stringify(
        opsAgent ? { content: out, opsAgent } : { content: out },
      ));
      return;
    }
    const cardId = `card-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
    const html = blocks.join("\n");
    this.rememberHtmlCard(cardId, { html, fromUserId: toUserId });
    await this.deps.send(
      toUserId,
      "card_message",
      JSON.stringify({ msg_type: "card_message", card: buildHtmlCard({ cardId, markdown: rest, html }) }),
    );
  }

  // ---- 单聊二次确认：pending 交互的登记 / 回灌 / 超时 -----------------------

  /** 交互等待上限：超时自动按「拒绝/空选项」回灌，避免 agent 永久挂起。 */
  private static readonly INTERACTION_TTL_MS = 5 * 60 * 1000;

  /**
   * 注册一个权限请求：登记 pending + 发 permission 卡片 + TTL 兜底。
   * replyOptionId / reject 来自 acp-turn 的延后 write 闭包。
   */
  private registerPermissionInteraction(
    req: {
      id: string;
      permission: string;
      choices: Array<{ optionId: string; label: string; reply: "once" | "always" | "reject" }>;
      replyOptionId: (optionId: string) => void;
      reject: () => void;
    },
    ctx: { requesterId: string; sessionKey: string; onDecision?: () => void },
  ): string {
    const permissionId = `perm-${ctx.sessionKey}-${req.id}`;
    const request: PermissionInteractionRequest = {
      kind: "permission",
      permissionId,
      permission: req.permission,
      choices: req.choices,
      requesterId: ctx.requesterId,
      sessionKey: ctx.sessionKey,
    };
    const finalize = (reply: InteractionReply): void => {
      const pending = this.pendingInteractions.get(permissionId);
      if (!pending || pending.consumed) return;
      pending.consumed = true;
      clearTimeout(pending.timer);
      this.pendingInteractions.delete(permissionId);
      if (reply.kind === "permission") {
        const optionId = resolvePermissionOptionId(req.choices, reply.reply);
        if (optionId) req.replyOptionId(optionId);
        else req.reject();
      }
      ctx.onDecision?.();
    };
    const timer = setTimeout(() => {
      finalize({ kind: "permission", reply: "reject" });
      void this.sendInteractionCardUpdate(ctx.requesterId, permissionId, "已超时，按「拒绝」处理。");
    }, MessageDispatcher.INTERACTION_TTL_MS);
    timer.unref?.();
    this.pendingInteractions.set(permissionId, {
      request,
      reply: (reply) => finalize(reply),
      expiresAt: Date.now() + MessageDispatcher.INTERACTION_TTL_MS,
      timer,
      consumed: false,
      permissionMode: "protocol",
    });
    void this.deps.send(
      ctx.requesterId,
      "card_message",
      JSON.stringify({ msg_type: "card_message", card: buildPermissionCard(request) }),
    );
    return permissionId;
  }

  /**
   * 从 agent 正文中解析 permission / question 标记并注册交互卡片，返回剥掉
   * 标记后的正文。仅单聊调用；流式与非流式降级路径共用。
   */
  private emitInteractionCardsFromText(
    text: string,
    ctx: { requesterId: string; sessionKey: string },
  ): string {
    let out = text;
    const permissions = parsePermissionMarkers(out);
    if (permissions.length > 0) {
      out = stripPermissionMarkers(out);
      for (const p of permissions) this.registerSoftPermissionInteraction(p, ctx);
    }
    const questions = parseQuestionMarkers(out);
    if (questions.length > 0) {
      out = stripQuestionMarkers(out);
      for (const q of questions) this.registerQuestionInteraction(q, ctx);
    }
    return out;
  }

  /**
   * headless 软确认：agent 在正文里输出 permission 标记并停下，本轮结束后
   * 发卡片；用户点选作为新一轮用户输入续流（无协议级回写通道）。
   */
  private registerSoftPermissionInteraction(
    req: ParsedPermission,
    ctx: { requesterId: string; sessionKey: string },
  ): string {
    const permissionId = `perm-soft-${ctx.sessionKey}-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
    const request: PermissionInteractionRequest = {
      kind: "permission",
      permissionId,
      permission: req.permission,
      choices: req.choices,
      requesterId: ctx.requesterId,
      sessionKey: ctx.sessionKey,
    };
    const timer = setTimeout(() => {
      const pending = this.pendingInteractions.get(permissionId);
      if (!pending || pending.consumed) return;
      pending.consumed = true;
      this.pendingInteractions.delete(permissionId);
      void this.sendInteractionCardUpdate(ctx.requesterId, permissionId, "已超时，操作已取消。");
    }, MessageDispatcher.INTERACTION_TTL_MS);
    timer.unref?.();
    this.pendingInteractions.set(permissionId, {
      request,
      reply: () => { /* 软确认的续流在 handleInteractionAction 里处理 */ },
      expiresAt: Date.now() + MessageDispatcher.INTERACTION_TTL_MS,
      timer,
      consumed: false,
      permissionMode: "soft",
    });
    void this.deps.send(
      ctx.requesterId,
      "card_message",
      JSON.stringify({ msg_type: "card_message", card: buildPermissionCard(request) }),
    );
    return permissionId;
  }

  /**
   * 注册一个选项提问：登记 pending + 发 question 卡片。用户选项作为「新一轮
   * 用户输入」续流（与 OpenClaw 插件 question_asked 同语义，不是协议级回写）。
   */
  private registerQuestionInteraction(
    req: { question: string; options: string[]; multiple: boolean },
    ctx: { requesterId: string; sessionKey: string },
  ): string {
    const questionId = `q-${ctx.sessionKey}-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
    const request: QuestionInteractionRequest = {
      kind: "question",
      questionId,
      question: req.question,
      options: req.options,
      multiple: req.multiple,
      requesterId: ctx.requesterId,
      sessionKey: ctx.sessionKey,
    };
    const timer = setTimeout(() => {
      const pending = this.pendingInteractions.get(questionId);
      if (!pending || pending.consumed) return;
      pending.consumed = true;
      this.pendingInteractions.delete(questionId);
      void this.sendInteractionCardUpdate(ctx.requesterId, questionId, "已超时，未收到选择。");
    }, MessageDispatcher.INTERACTION_TTL_MS);
    timer.unref?.();
    // question 的 reply 由 handleCardAction 直接读 request 做续流，这里不持有闭包。
    this.pendingInteractions.set(questionId, {
      request,
      reply: () => { /* 选项续流在 handleCardAction 里处理 */ },
      expiresAt: Date.now() + MessageDispatcher.INTERACTION_TTL_MS,
      timer,
      consumed: false,
    });
    void this.deps.send(
      ctx.requesterId,
      "card_message",
      JSON.stringify({ msg_type: "card_message", card: buildQuestionCard(request) }),
    );
    return questionId;
  }

  /**
   * 兜底：agent 直接调用了原生 question / ask_user 交互工具。
   *
   * headless serve 没有 TUI 应答方，工具会永远停在 running，用户只看到「正在
   * question」转圈（2026-11-26 现场）。这里把工具入参转成可点击卡片，并中止
   * 卡住的轮次；用户点选后沿用 question 语义作为新一轮输入续流。
   * 返回 true 表示这一轮已改成卡片交互，调用方应停止继续上屏正文。
   */
  private handleNativeQuestionActivity(
    steps: ActivityStep[] | undefined,
    ctx: { requesterId: string; sessionKey: string },
    abortTurn: () => void,
  ): boolean {
    if (!steps) return false;
    const step = steps.find((item) =>
      /^(question|ask_user)$/i.test(item.label)
      && item.status === "running"
      && Boolean(item.inputDetail || item.detail),
    );
    if (!step) return false;
    const questions = parseNativeQuestionToolInput(step.inputDetail ?? step.detail);
    if (questions.length > 0) {
      for (const question of questions) this.registerQuestionInteraction(question, ctx);
    } else {
      // 入参解析不出来也别让它永远挂着：中止并提示用户用文字回答。
      void this.deps.send(
        ctx.requesterId,
        "RC:TxtMsg",
        JSON.stringify({
          content: "检测到智能体使用了本设备不支持的原生提问工具，已中止这一轮。请直接用文字告诉我你的选择，我会继续。",
        }),
      );
    }
    abortTurn();
    return true;
  }

  /** 把交互卡片替换成「已决策/已超时」的只读态。 */
  private async sendInteractionCardUpdate(toUserId: string, cardId: string, text: string): Promise<void> {
    await this.deps.send(
      toUserId,
      "card_update",
      JSON.stringify({
        msg_type: "card_update",
        cardId,
        mode: "replace",
        card: { schema: "1.0.0", id: cardId, header: { title: "已处理", icon: "✓" }, sections: [{ kind: "markdown", content: text }] },
      }),
    );
  }

  // card_action from the web: html_revise / permission / answer three kinds.
  private async handleCardAction(msg: InboundIMMessage, turns: TurnRunner): Promise<void> {
    let action: { cardId?: string; action?: { type?: string; kind?: string; permissionId?: string; reply?: string; questionId?: string; value?: string[]; payload?: Record<string, unknown> } };
    try {
      action = JSON.parse(msg.content);
    } catch {
      return;
    }
    const actionType = action.action?.type;
    // 单聊二次确认：权限回灌与选项回灌。两者都只认单聊（conversationType=1），
    // 群聊/讨论组不接这个分支 —— 与产品范围一致。
    if (actionType === "permission" || actionType === "answer") {
      if (msg.conversationType !== 1) return;
      await this.handleInteractionAction(msg, action.action!, turns);
      return;
    }
    const kind = action.action?.kind;
    if (kind !== "html_revise") return;
    const instruction =
      (typeof action.action?.payload?.inputValue === "string" && action.action.payload.inputValue.trim()) ||
      (typeof action.action?.payload?.instruction === "string" && action.action.payload.instruction.trim()) ||
      "";
    if (!instruction) return;

    const entry = this.findHtmlCard(action.cardId, msg.fromUserId);
    if (!entry) {
      await this.deps.send(msg.fromUserId, "RC:TxtMsg", JSON.stringify({ content: "未找到对应的 HTML 卡片，请重新生成。" }));
      return;
    }

    let source: { path: string; cleanup: () => void } | undefined;
    try {
      // 上一版 HTML 内嵌进提示词，长页面会超过 argv 上限并退化到 stdin
      // （见 writeReviseSource）：超限时改成落盘 + 只给路径。
      const inlinePrompt = htmlRevisePrompt(entry.html, instruction);
      let prompt = inlinePrompt;
      if (inlinePrompt.length > ARGV_PROMPT_MAX_CHARS) {
        try {
          source = writeReviseSource(this.deps.reviseSourceDir, entry.cardId, entry.html);
          prompt = htmlReviseFromFilePrompt(source.path, instruction, entry.html.length);
        } catch {
          // 落盘失败（目录只读等）：退回内嵌，行为与修前一致，不额外报错。
          prompt = inlinePrompt;
          source = undefined;
        }
      }
      // 与私聊/群聊轮次一致地绑会话：不带 sessionKey 时 openclaw 会把 revise 轮
      // 塞进所有会话共享的默认主会话，和别的会话串味。
      const out = await turns.runTurn(prompt, undefined, turnSessionKey("private", msg.fromUserId));
      const { blocks, rest } = extractHtmlFence(out);
      if (blocks.length === 0) {
        // Model replied without a fence; surface it as text so nothing is lost.
        await this.deps.send(msg.fromUserId, "RC:TxtMsg", JSON.stringify({ content: out }));
        return;
      }
      const html = blocks.join("\n");
      this.rememberHtmlCard(entry.cardId, { html, fromUserId: entry.fromUserId });
      await this.deps.send(
        entry.fromUserId,
        "card_update",
        JSON.stringify({
          msg_type: "card_update",
          cardId: entry.cardId,
          mode: "replace",
          card: buildHtmlCard({ cardId: entry.cardId, markdown: rest, html }),
        }),
      );
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      await this.deps.send(msg.fromUserId, "RC:TxtMsg", JSON.stringify({ content: `生成失败: ${message}` }));
    } finally {
      source?.cleanup();
    }
  }

  /**
   * 单聊二次确认的 card_action 处理。
   *  - permission：反查 pending，校验身份，把 once/always/reject 回灌给 agent 的延后 write；
   *  - answer：选项作为「新一轮用户输入」续流（question 语义）。
   */
  private async handleInteractionAction(
    msg: InboundIMMessage,
    action: { type?: string; permissionId?: string; reply?: string; questionId?: string; value?: string[]; payload?: Record<string, unknown> },
    turns: TurnRunner,
  ): Promise<void> {
    if (action.type === "permission") {
      const permissionId = action.permissionId;
      const reply = action.reply;
      if (!permissionId || (reply !== "once" && reply !== "always" && reply !== "reject")) return;
      const pending = this.pendingInteractions.get(permissionId);
      if (!pending || pending.consumed) return; // 幂等：重复点击/离线重放不二次回灌
      if (pending.request.kind !== "permission") return;
      // 身份校验：只有发起该请求的单聊用户能决策。
      if (pending.request.requesterId !== msg.fromUserId) {
        console.warn(`interaction: permission ${permissionId} from wrong user ${msg.fromUserId}`);
        return;
      }
      const replyLabel = reply === "reject" ? "拒绝" : reply === "always" ? "始终允许" : "允许一次";
      if (pending.permissionMode === "soft") {
        // headless 软确认：消费 pending，把用户决定作为新一轮输入续流。
        pending.consumed = true;
        clearTimeout(pending.timer);
        this.pendingInteractions.delete(permissionId);
        await this.sendInteractionCardUpdate(msg.fromUserId, permissionId, `已处理：${replyLabel}`);
        // 回灌带上原操作描述：续流靠 session resume 恢复上下文，resume 失效时
        // agent 是全新会话，只看到「用户选择了允许」会不知道刚才确认的是哪件事。
        const decisionText = reply === "reject"
          ? `你之前请求用户确认的操作：${pending.request.permission}\n用户选择了「拒绝」。请取消该操作并说明。`
          : `你之前请求用户确认的操作：${pending.request.permission}\n用户选择了「${replyLabel}」。请继续执行该操作。`;
        try {
          const out = await turns.runTurn(decisionText, undefined, pending.request.sessionKey);
          await this.deps.send(msg.fromUserId, "RC:TxtMsg", JSON.stringify({ content: out }));
        } catch (err) {
          const message = err instanceof Error ? err.message : String(err);
          await this.deps.send(msg.fromUserId, "RC:TxtMsg", JSON.stringify({ content: `继续执行失败: ${message}` }));
        }
        return;
      }
      // ACP 真协议：回写 optionId 给阻塞中的 agent。
      pending.reply({ kind: "permission", reply });
      await this.sendInteractionCardUpdate(msg.fromUserId, permissionId, `已处理：${replyLabel}`);
      return;
    }

    if (action.type === "answer") {
      const questionId = action.questionId;
      const value = Array.isArray(action.value) ? action.value.filter((v) => typeof v === "string" && v.trim()) : [];
      if (!questionId || value.length === 0) return;
      const pending = this.pendingInteractions.get(questionId);
      if (!pending || pending.consumed) return;
      if (pending.request.kind !== "question") return;
      if (pending.request.requesterId !== msg.fromUserId) {
        console.warn(`interaction: question ${questionId} from wrong user ${msg.fromUserId}`);
        return;
      }
      pending.consumed = true;
      clearTimeout(pending.timer);
      this.pendingInteractions.delete(questionId);
      await this.sendInteractionCardUpdate(msg.fromUserId, questionId, `已收到你的选择：${value.join("、")}`);
      // 选项作为新一轮用户输入续流，绑回同一会话键。
      // 必须把「原问题 + 所有选项」一起回灌：续流靠 session resume 恢复上下文，
      // 而 resume 在 agent 不支持续接 / 会话过期 / CLI 重启时会失效 —— 那时 agent
      // 是全新会话，只收到「我选择：番茄炒蛋盖饭」就会答「没看到之前的上下文」。
      const request = pending.request;
      const choiceText = [
        `你之前向用户提问：${request.question}`,
        `给出的选项：${request.options.join("、")}`,
        `用户选择了：${value.join("、")}`,
        "请基于用户的选择继续完成任务。",
      ].join("\n");
      try {
        const out = await turns.runTurn(choiceText, undefined, request.sessionKey);
        await this.deps.send(msg.fromUserId, "RC:TxtMsg", JSON.stringify({ content: out }));
      } catch (err) {
        const message = err instanceof Error ? err.message : String(err);
        await this.deps.send(msg.fromUserId, "RC:TxtMsg", JSON.stringify({ content: `回答失败: ${message}` }));
      }
    }
  }

  private rememberHtmlCard(cardId: string, entry: { html: string; fromUserId: string }): void {
    this.htmlCards.set(cardId, entry);
    // Bound the registry; Map keeps insertion order, drop the oldest.
    while (this.htmlCards.size > 64) {
      const oldest = this.htmlCards.keys().next().value;
      if (oldest === undefined) break;
      this.htmlCards.delete(oldest);
    }
  }

  private findHtmlCard(cardId: string | undefined, fromUserId: string): { cardId: string; html: string; fromUserId: string } | undefined {
    if (cardId && this.htmlCards.has(cardId)) {
      const hit = this.htmlCards.get(cardId)!;
      return { cardId, html: hit.html, fromUserId: hit.fromUserId };
    }
    // Fallback: the most recent card this user owns (Map order = insertion).
    let found: { cardId: string; html: string; fromUserId: string } | undefined;
    for (const [id, entry] of this.htmlCards) {
      if (entry.fromUserId === fromUserId) found = { cardId: id, ...entry };
    }
    return found;
  }
}
