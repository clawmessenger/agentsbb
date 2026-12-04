import type { BaseMessage, IAReceivedMessage } from "@rongcloud/imlib-next";
import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { dirname } from "node:path";
import type { IMTransport, InboundIMMessage, TurnRunner } from "./im.js";
import { MessageDispatcher, planReadReceipt } from "./im.js";
import { runAgentTurn, runAgentCommand } from "./agents.js";
import { buildChatStreamFrame } from "./chat-stream.js";
import { createModelCatalogLoader, parseAgentDefaultModelRequest, parseModelCatalogRequest } from "./model-catalog.js";
import { createOpenCodeRouteRepairer } from "./opencode-model-route.js";
import { fetchSuperWagieCatalog, readSuperWagieConnection } from "./superwagie-client.js";
import { decodeCommandContent } from "./protocol.js";
import { ROLE_RECOMMEND_ACTION } from "./role-recommend.js";
import { createAnsweredTurnStore } from "./answered-turns.js";
import {
  createRuntimeProber,
  createSerialGate,
  parseRuntimeRecoveryRequest,
  type RuntimeRecoveryAction,
} from "./runtime-recovery.js";
import type { StoredCredentials } from "./keystore.js";
import type { XiachatApi } from "./api.js";
import { loadPermissionSnapshot, workDirFor } from "./agent-permissions.js";
import { opsScopeHeader, resolveOpsScope, withOpsScopeHeader, writeOpsScope } from "./ops-scope.js";
import { cliVersion } from "./version.js";
import { defaultUserModelsPath, FileUserModelStore } from "./user-models.js";
import { defaultAgentModelPath, FileAgentDefaultModelStore } from "./agent-default-model.js";
import {
  defaultAgentSessionsPath,
  FileAgentSessionStore,
  isStaleSessionError,
} from "./agent-sessions.js";

// Per-conversation FIFO. Same conversation serializes (agent busy -> queue,
// overflow -> onBusy); different conversations run in parallel. Cross-session
// concurrency safety is the agent platform's responsibility (spec 2.3.5).
export interface SessionQueueOpts {
  concurrencyPerConversation: number;
  queueDepth?: number;
  onBusy?: (conversationKey: string) => void;
}

interface PendingTask {
  key: string;
  run: () => Promise<void>;
  /**
   * 任务还在排队就被撤掉（chat_stop 清队列）时的回调：给这条从未开跑的
   * 消息补一个终态帧，否则 web 端的占位气泡会永远「正在思考」。
   */
  onDropped?: () => void;
}

export class SessionQueue {
  private readonly active = new Map<string, number>();
  private readonly waiting = new Map<string, PendingTask[]>();
  private readonly idleResolvers: Array<() => void> = [];
  private totalPending = 0;

  constructor(private readonly opts: SessionQueueOpts) {}

  /**
   * 返回 false 表示队列满（onBusy 已触发），这条任务被丢弃 —— 调用方需要
   * 据此给用户一个明确的终态（见 startRunLoop 的 agent_busy 失败帧），
   * 否则 web 端的「正在思考」占位气泡会永远转圈。
   */
  enqueue(conversationKey: string, task: () => Promise<void>, onDropped?: () => void): boolean {
    const activeCount = this.active.get(conversationKey) ?? 0;
    const waiting = this.waiting.get(conversationKey) ?? [];
    if (activeCount >= this.opts.concurrencyPerConversation) {
      const depth = this.opts.queueDepth ?? Number.MAX_SAFE_INTEGER;
      if (waiting.length >= depth) {
        this.opts.onBusy?.(conversationKey);
        return false;
      }
      waiting.push({ key: conversationKey, run: task, ...(onDropped ? { onDropped } : {}) });
      this.waiting.set(conversationKey, waiting);
      return true;
    }
    this.start(conversationKey, task);
    return true;
  }

  /**
   * 撤掉该会话所有还在排队的任务（chat_stop 用）：被撤任务逐个触发
   * onDropped 补终态帧。返回撤掉的数量。正在执行的任务不归这里管 ——
   * 它由 MessageDispatcher 的 activeStreams abort 掉。
   */
  dropWaiting(conversationKey: string): number {
    const waiting = this.waiting.get(conversationKey);
    if (!waiting || waiting.length === 0) return 0;
    this.waiting.delete(conversationKey);
    for (const task of waiting) {
      try {
        task.onDropped?.();
      } catch (err) {
        console.error("dropped-task notice failed:", err instanceof Error ? err.message : err);
      }
    }
    // 被撤的任务永远不会跑 finish，检查点必须在这里补 —— 否则 idle() 卡住。
    this.checkIdle();
    return waiting.length;
  }

  private start(conversationKey: string, task: () => Promise<void>): void {
    this.totalPending++;
    this.active.set(conversationKey, (this.active.get(conversationKey) ?? 0) + 1);
    let promise: Promise<void>;
    try {
      promise = task();
    } catch (err) {
      // A synchronously throwing task must not escape into the message
      // listener; treat it like a rejected task and keep draining.
      console.error("queued task failed:", err instanceof Error ? err.message : err);
      this.finish(conversationKey);
      return;
    }
    promise
      .catch((err: unknown) => {
        console.error("queued task failed:", err instanceof Error ? err.message : err);
      })
      .finally(() => {
        this.finish(conversationKey);
      });
  }

  private finish(conversationKey: string): void {
    this.totalPending--;
    const count = (this.active.get(conversationKey) ?? 1) - 1;
    if (count > 0) this.active.set(conversationKey, count);
    else this.active.delete(conversationKey);
    const waiting = this.waiting.get(conversationKey);
    const next = waiting?.shift();
    if (waiting && waiting.length === 0) this.waiting.delete(conversationKey);
    if (next) {
      this.start(conversationKey, next.run);
    } else {
      this.checkIdle();
    }
  }

  // Idle only when nothing is active, nothing is pending, and no waiting
  // queue holds a task; called after every completion so a momentary
  // totalPending === 0 never resolves idle while work is still queued.
  private checkIdle(): void {
    if (this.totalPending !== 0 || this.active.size !== 0 || this.waiting.size !== 0) {
      return;
    }
    this.idleResolvers.splice(0).forEach((r) => r());
  }

  async idle(): Promise<void> {
    if (this.totalPending === 0 && this.active.size === 0 && this.waiting.size === 0) {
      return;
    }
    await new Promise<void>((resolve) => this.idleResolvers.push(resolve));
  }
}

export function conversationKeyOf(msg: InboundIMMessage): string {
  return `${msg.conversationType}:${msg.targetId}`;
}

/**
 * 一轮该用哪个模型。优先级（高 → 低）：
 *
 *   1. `explicit`   —— 这一轮派发显式带的：圆桌角色模型（服务端按角色配的下发）、
 *                      私聊里该用户的 `/use-model`（im.ts 的 per-user 偏好）。
 *   2. `deviceDefault` —— 主人在通讯录 → 智能体详情 →「默认模型」里设的，落在设备上
 *                      （agent-default-model.ts），群聊 / 单聊 / 讨论组共用。
 *   3. `runModel`    —— 装机时 `agentsbb run --model X` 的启动参数。
 *   4. 都没有 → undefined，交给 agent CLI 自己的配置。
 *
 * 为什么 2 压过 3：面板上的设置是用户**此刻在界面上**做的动作，比装机时的参数新。
 * 反过来（`--model` 赢）会让「用 install-service --model 装的设备」在面板上改模型
 * 毫无反应 —— 这正是这次要修的那个「设了没用」。
 *
 * 抽成纯函数是为了能被钉住：这几档的先后顺序是用户可见行为，不是实现细节。
 */
export function resolveTurnModel(
  explicit: string | undefined,
  deviceDefault: string | undefined,
  runModel: string | undefined,
): string | undefined {
  return explicit ?? deviceDefault ?? runModel;
}

// RongCloud re-delivers the entire offline history on every reconnect and the
// Node shim has no IndexDB for the SDK to record what it already synced. Acting
// on each replay again re-runs agent turns for messages answered long ago — a
// send storm RongCloud then rejects with 20604 (SEND_FREQUENCY_TOO_FAST), which
// is what leaves the web's 默认模型 panel without an answer. This keeps the run
// loop to exactly one dispatch per message UID.
export interface InboundReplayDedupe {
  // true when this UID has already been dispatched. A missing UID is never a
  // duplicate, so an SDK that omits it degrades to the old behaviour.
  // Read-only: checking never records. Recording happens only in
  // markProcessed, after the message has actually been dispatched.
  isDuplicate(messageUId: string | undefined): boolean;
  // Record a UID as dispatched. Call this ONLY after a successful dispatch —
  // never for queue-rejected (agent_busy) or chat_stop-dropped messages: a
  // UID recorded before dispatch would make RongCloud's offline replay of the
  // never-executed message silently vanish (2026-11 replay bug).
  markProcessed(messageUId: string | undefined): void;
  // Persist immediately instead of waiting for the debounce (flush on shutdown).
  flush(): void;
  readonly size: number;
}

export interface InboundReplayDedupeOpts {
  // Where to keep the UID set between runs. Omitted -> pure in-memory (tests).
  path?: string;
  maxEntries?: number;
  // Debounce for disk writes; each reconnect can add hundreds of UIDs.
  flushDelayMs?: number;
}

export function createInboundReplayDedupe(
  opts: InboundReplayDedupeOpts | number = {},
): InboundReplayDedupe {
  const { path, maxEntries = 2000, flushDelayMs = 1_000 } =
    typeof opts === "number" ? { maxEntries: opts } : opts;
  const seen = new Set<string>(readProcessedUids(path));
  // Insertion order is the eviction order, so the oldest UIDs go first.
  const evict = (): void => {
    while (seen.size > maxEntries) {
      const oldest = seen.values().next().value;
      if (oldest === undefined) break;
      seen.delete(oldest);
    }
  };
  let timer: ReturnType<typeof setTimeout> | undefined;
  const flush = (): void => {
    if (timer) {
      clearTimeout(timer);
      timer = undefined;
    }
    if (!path) return;
    try {
      mkdirSync(dirname(path), { recursive: true });
      writeFileSync(path, JSON.stringify([...seen]), { mode: 0o600 });
    } catch (err) {
      // Best effort: losing the marker only costs a re-dispatch next connect.
      console.error("processed-uids write failed:", err instanceof Error ? err.message : err);
    }
  };
  return {
    isDuplicate(messageUId) {
      if (!messageUId) return false;
      return seen.has(messageUId);
    },
    markProcessed(messageUId) {
      if (!messageUId || seen.has(messageUId)) return;
      seen.add(messageUId);
      evict();
      if (path && !timer) timer = setTimeout(flush, flushDelayMs);
    },
    flush,
    get size() {
      return seen.size;
    },
  };
}

function readProcessedUids(path: string | undefined): string[] {
  if (!path) return [];
  try {
    const parsed: unknown = JSON.parse(readFileSync(path, "utf8"));
    return Array.isArray(parsed) ? parsed.filter((v): v is string => typeof v === "string") : [];
  } catch {
    // Missing or corrupt: start clean rather than refuse to run.
    return [];
  }
}

/**
 * 队列满丢弃一条私聊消息时，给发送方回一帧规范的 chat_stream failed 终帧
 * （error_code=agent_busy）。
 *
 * 为什么不用纯文本：旧实现的「正在思考中…」会被 web 端当成普通 AI 消息，
 * 原位替换掉用户提问时预埋的「正在思考」占位气泡；等排队的回合开始流式，
 * 又追加一条新气泡 —— 一条提问留下两个气泡，而且文案有歧义（读起来像
 * 「这条正在处理」，实际是被丢弃了）。failed 终帧走 web 的占位替换 +
 * 失败文案路径（chatStreamFailureText），一个气泡、一句明白话。
 *
 * 信封字段与 web 端 validStreamDelivery 的私聊校验逐条对齐：
 * node_id 必须等于发送账号（selfUserId），conversation_id/requester_id
 * 都是发消息的那个用户。selfUserId 缺失时无法通过校验，静默放弃（下一条
 * 正常回帧仍会顶掉占位气泡）。
 */
export function sendBusyDropNotice(
  transport: IMTransport,
  msg: InboundIMMessage,
  selfUserId: string | undefined,
): void {
  // 只有私聊有「占位气泡等替换」的问题；群/聊天室由协调者串行，不会溢出。
  if (msg.conversationType !== 1 || !selfUserId) return;
  const requestMessageId = msg.messageUId || `req-${Date.now()}`;
  const frame = buildChatStreamFrame({
    streamId: `stream-${requestMessageId}-busy`,
    requestMessageId,
    requesterId: msg.fromUserId,
    nodeId: selfUserId,
    conversationType: 1,
    conversationId: msg.fromUserId,
    seq: 0,
    status: "failed",
    text: "",
    errorCode: "agent_busy",
  });
  void transport.sendMessage(msg.fromUserId, "chat_stream", frame).catch(() => {});
}

/**
 * 「停止生成」把还在排队的消息撤掉时，给那条消息补的终态帧：cancelled。
 * 这条消息从未开跑、没有任何流帧，web 端只有一个等替换的占位气泡 ——
 * 不补这一帧它就永远「正在思考」，看起来像停止没生效（2026-10-20 现场：
 * 用户连发两条「上线」后点停止，第一条被中止，第二条照常排队开跑，
 * 用户看到的就是「停止无效、消息重复」）。
 */
export function sendStopDropNotice(
  transport: IMTransport,
  msg: InboundIMMessage,
  selfUserId: string | undefined,
): void {
  // 同 sendBusyDropNotice：只有私聊有占位气泡；群/聊天室没有排队等待位。
  if (msg.conversationType !== 1 || !selfUserId) return;
  const requestMessageId = msg.messageUId || `req-${Date.now()}`;
  const frame = buildChatStreamFrame({
    streamId: `stream-${requestMessageId}-stopped`,
    requestMessageId,
    requesterId: msg.fromUserId,
    nodeId: selfUserId,
    conversationType: 1,
    conversationId: msg.fromUserId,
    seq: 0,
    status: "cancelled",
    text: "",
  });
  void transport.sendMessage(msg.fromUserId, "chat_stream", frame).catch(() => {});
}

export interface ConnectTransportOpts {
  creds: StoredCredentials;
  api: XiachatApi;
  transport: IMTransport;
}

// （原 DEFAULT_TURN_TIMEOUT_MS = 300s 已删：常规对话轮不再有固定墙钟，
//  长任务只要还在推进（正文/思考/工具步骤任一路有增量）就一直跑；
//  卡死轮次的收尾由 im.ts 的无进展停滞守卫负责。只有角色推荐这类
//  「调用方在等」的短回合仍显式传 timeoutMs。）

export interface StartRunLoopOpts extends ConnectTransportOpts {
  agentExecPath: string;
  // Selects the per-agent invocation strategy (argv vs stdin); see
  // agents.ts buildAgentArgs.
  agentName?: string;
  /**
   * 本轮权限判定的**身份**（缺省 = agentName）。
   *
   * 内置运维助手（ops）跑的是 opencode 可执行文件，agentName 是 "opencode"；
   * 但它的权限身份是 "ops" —— 只有分开，FS_GATE_EXEMPT_AGENTS 的豁免才生效，
   * 运维才不会因为别的 agent 关掉读写而连 bash 工具都拿不到。
   */
  agentIdentity?: string;
  /**
   * 机器级运维助手（每机一个 ops 账号）的可运维对象集合。
   *
   * 传了（哪怕是空数组）就代表「这是共享的机器级 ops」：每轮消息前注入
   * `【运维对象】` 抬头、写 scope.json，让命令层知道该放行哪一个智能体。
   * 省略 = per-agent ops 或普通 agent，不启用（per-agent 有进程级的
   * AGENTSBB_OPS_SCOPE，用不到这套）。见 ops-scope.ts。
   */
  opsBoundAgents?: string[];
  model?: string;
  stdout: NodeJS.WriteStream;
  turnTimeoutMs?: number;
  // Working directory for agent turns; see RunAgentTurnOpts.cwd.
  cwd?: string;
  // Where to persist the processed-message markers (see
  // createInboundReplayDedupe). Omitted -> in-memory only.
  processedUidsPath?: string;
  // 已答轮次台账落盘位置（见 answered-turns.ts）。这两份去重互补：
  // processed-uids 按融云 messageUId 拦「同一条消息被重放」，answered-turns
  // 按服务端 request_id 拦「同一轮被重新派发」—— 后者在融云里是新消息，前者
  // 拦不住。省略 -> 纯内存，重启后回到「重跑一遍」的旧行为。
  answeredTurnsPath?: string;
  // 按用户的模型偏好落盘位置（见 user-models.ts）。省略 -> 用默认位置
  // （~/.agentsbb/user-models-<nodeId>.json）。
  userModelsPath?: string;
  // 主人给这台 agent 设置的默认模型（覆盖默认路径，测试注入用）。
  agentDefaultModelPath?: string;
  // 「会话形态 + 会话 id」→ agent 原生会话 id 的落盘位置（见 agent-sessions.ts）。
  agentSessionsPath?: string;
  // Idempotent local repair for action="recover" (main.ts passes
  // ensureOpencodeInstalled for opencode nodes). Omitted -> recover can only
  // diagnose, never install.
  ensureRuntime?: () => Promise<void>;
}

// Two recovers closer together than this would re-run the (installing)
// ensureRuntime and pile up agent spawns; queued requests still get answered,
// they just wait their turn.
const RUNTIME_RECOVERY_MIN_INTERVAL_MS = 5_000;

export async function startRunLoop(opts: StartRunLoopOpts): Promise<void> {
  await connectTransport(opts);

  // 产出文件上传的「凭据缺失」告警只打一次（见 uploadArtifact）。
  let artifactUploadWarned = false;

  /**
   * 工作目录：主人可在通讯录 → 智能体详情 → 权限区给这个 agent 单独配一个工作目录，
   * 服务端随权限快照下发，这里读出来覆盖进程级的 opts.cwd。没配置（空串/旧服务端）
   * 就用既有 opts.cwd —— 行为与升级前完全一致。
   *
   * 与默认模型等快照配置同口径：启动时读一次，改配置后随 agent 重启生效。
   * 快照读失败/损坏时 workDirFor 返回空串，自动回落到 opts.cwd，不会把 agent 甩到
   * 一个不存在的目录。
   */
  const snapshotWorkDir = workDirFor(loadPermissionSnapshot(), {
    nodeId: opts.creds.nodeId,
    agent: opts.agentName,
  });
  const effectiveCwd = snapshotWorkDir || opts.cwd;
  if (snapshotWorkDir && snapshotWorkDir !== opts.cwd) {
    console.log(`agent work dir: using configured directory ${snapshotWorkDir}`);
  }

  // 主人给这台 agent 设置的默认对话模型（通讯录 → 智能体详情 →「默认模型」）。
  // 群聊 / 单聊 / 讨论组三条路径共用：轮次没显式带 model 时用它兜底。
  const agentDefaultModel = new FileAgentDefaultModelStore(
    opts.agentDefaultModelPath ?? defaultAgentModelPath(opts.transport.getSelfUserId?.()),
  );

  // Catalogue the bound agent's models up front: the web's 设备管理 → 默认模型
  // panel aborts after 8s, and `openclaw models list` alone takes ~10s cold.
  // Warm-up runs in the background so it never delays message dispatch.
  const catalogLoader = createModelCatalogLoader({
    agentName: opts.agentName,
    // deveco 等项目级配置在 <cwd>/.deveco 下，必须与 agent 实际执行目录一致。
    cwd: effectiveCwd,
    // ACP 目录发现要直接 spawn 二进制（JSON-RPC 双向），runCommand 的一次性
    // stdout 语义不够用，所以把路径单独交给 loader。
    execPath: opts.agentExecPath,
    runCommand: (argv, timeoutMs, maxOutputBytes, stopWhen, env) =>
      runAgentCommand({
        execPath: opts.agentExecPath,
        argv,
        timeoutMs,
        maxOutputBytes,
        cwd: effectiveCwd,
        // dsh 的 --list-models 打完帧不退出（2026-11 实测）：命中判据就收工，
        // 不能等 EOF，否则只能等到超时、拿到一个空目录。
        ...(stopWhen ? { stopWhen } : {}),
        // codearts 需要复刻官方 launcher 的环境才能读到已登录的账号配置。
        ...(env ? { env } : {}),
      }),
    // 面板上的"当前默认"必须显示主人设的那个值（而不是 agent CLI 自己配置里的），
    // 否则用户改完再打开面板又看到旧值，等于告诉他"没生效"。
    readAgentDefaultModel: () => agentDefaultModel.get(),
    // superwagie（犇马）没有 CLI/本地配置，目录只能从它本机 HTTP API 拿。
    // 连接配置（含 settings.json.desktopLocalClientToken 兜底）统一由
    // superwagie-client 读，与回合执行共用同一套鉴权。
    ...(opts.agentName === "superwagie"
      ? {
          discoverHttp: async () => {
            const catalog = await fetchSuperWagieCatalog(readSuperWagieConnection());
            return {
              providers: catalog.providers,
              defaultModel: catalog.defaultModel,
            };
          },
        }
      : {}),
    logger: (message) => console.error(message),
  });
  catalogLoader.warm();

  // 「一键唤醒」: the probe runs locally on this device and the answer rides
  // back over the same browser<->node "command" channel the model catalog uses.
  // Serialized with a 5s floor so a burst of wake requests cannot stack up
  // agent spawns; a successful recover also warms the catalog, which is the
  // exact query the user's next action would otherwise ask for cold.
  const prober = createRuntimeProber({
    agentName: opts.agentName,
    execPath: opts.agentExecPath,
    runCommand: (argv, timeoutMs, maxOutputBytes) =>
      runAgentCommand({
        execPath: opts.agentExecPath,
        argv,
        timeoutMs,
        maxOutputBytes,
        cwd: effectiveCwd,
      }),
    ensureRuntime: opts.ensureRuntime,
    logger: (message) => console.error(message),
  });
  const recoveryGate = createSerialGate({ minIntervalMs: RUNTIME_RECOVERY_MIN_INTERVAL_MS });
  const probeRuntime = (action: RuntimeRecoveryAction) =>
    recoveryGate(async () => {
      const result = await prober.probe(action);
      if (action === "recover" && result.code === "ready") catalogLoader.warm();
      return result;
    });

  // 按用户切模型（`/use-model`）：落在 home 目录，重启不丢。节点 id 参与文件
  // 名，supervisor 并行起的多个 agent 子进程不会互相覆盖。
  const userModels = new FileUserModelStore(
    opts.userModelsPath ?? defaultUserModelsPath(opts.transport.getSelfUserId?.()),
  );

  // 已答轮次台账：在 dispatcher 构造之前就要有，deps 直接引用它。
  const answeredTurns = createAnsweredTurnStore({ path: opts.answeredTurnsPath });
  if (opts.answeredTurnsPath) {
    // 与 processed-uids 同理：写入是防抖的，正常停机不能丢掉最后一批 ——
    // 丢掉的那批正好是「停机前最后答完的几轮」，也正是重启后最容易被重派的。
    process.once("exit", () => answeredTurns.flush());
    process.once("SIGINT", () => answeredTurns.flush());
    process.once("SIGTERM", () => answeredTurns.flush());
  }
  const dispatcher = new MessageDispatcher({
    send: (toUserId, objectName, content) => opts.transport.sendMessage(toUserId, objectName, content),
    answeredTurns,
    loadModelCatalog: (force) => catalogLoader.load(force),
    userModels,
    agentDefaultModel,
    onDefaultModelChanged: () => catalogLoader.invalidate(),
    probeRuntime,
    agentName: opts.agentName,
    // 机器级 ops 的单目标作用域：每轮解析「用户点名的那个智能体」，注入抬头
    // 并落盘给命令层（agentsbb agent 的 scope 拦截读同一份文件）。per-agent
    // ops 不传，仍以进程级 AGENTSBB_OPS_SCOPE 为准。
    ...(opts.opsBoundAgents
      ? {
          scopeOpsTurnText: (text: string, entryAgent?: string): string => {
            const resolution = resolveOpsScope(text, opts.opsBoundAgents ?? [], entryAgent);
            // 命令层在模型执行 `agentsbb agent ...` 时读这份文件；写失败只降级
            // 为「命令层不知道本轮对象」（会拒绝启停），不会放行越权。
            void writeOpsScope(resolution.target ?? "").catch((err: unknown) => {
              console.error("ops scope: write failed:", err instanceof Error ? err.message : err);
            });
            return withOpsScopeHeader(text, opsScopeHeader(resolution, opts.opsBoundAgents ?? []));
          },
        }
      : {}),
    // 设备详情页「系统健康状态 / 会话列表」的数据源（见 device-status.ts）。
    // 会话表在下面才构造，这里用闭包延迟读取 —— dispatcher 的生命周期比它长。
    loadAgentSessions: () => agentSessions.snapshot(),
    // 面板上显示的设备端版本号（沿用面板既有的「OpenClaw版本」一行）。
    nodeVersion: cliVersion(),
    selfUserId: opts.transport.getSelfUserId?.(),
    nodeId: opts.transport.getSelfUserId?.(),
    // 私聊闸门的权限来源：supervisor 轮询落盘的那份快照（带 5s 缓存）。
    // permissionNodeId 是**服务端**的 node_id（快照按它索引），与上面的
    // nodeId（本节点的融云 user id，用于流帧）不是同一个 id。
    permissionSnapshot: () => loadPermissionSnapshot(),
    ...(opts.creds.nodeId ? { permissionNodeId: opts.creds.nodeId } : {}),
    // html_revise 的上一版 HTML 落盘目录：放 agent 的工作目录里，读它不需要
    // 越出工作区（见 im.ts writeReviseSource）。
    reviseSourceDir: effectiveCwd,
    // agent 的工作目录：产物采集（artifacts.ts）在这里找本轮新写出的文件。
    artifactDir: effectiveCwd,
    // 把产出文件送上服务端。设备凭据是这里的门槛：standalone `run` 模式
    // （没走配对/注册换出的 credentialId+deviceSecret）拿不到它，只能放弃
    // 上传 —— 回复本身照发，只是少一个文件气泡。这种情况只提示一次，免得
    // 每个回合都刷一行日志。
    uploadArtifact: async (artifact) => {
      const { nodeId, credentialId, deviceSecret } = opts.creds;
      if (!nodeId || !credentialId || !deviceSecret) {
        if (!artifactUploadWarned) {
          artifactUploadWarned = true;
          console.error(
            "artifact upload disabled: this node has no device credential (pair/register first); agent-produced files cannot be attached",
          );
        }
        return undefined;
      }
      const data = new Uint8Array(readFileSync(artifact.path));
      const result = await opts.api.uploadNodeFile(nodeId, credentialId, deviceSecret, {
        data,
        name: artifact.name,
      });
      return {
        url: result.url,
        name: result.filename || artifact.name,
        size: result.size,
        type: result.type || "application/octet-stream",
      };
    },
    // chat_stream 帧按会话类型路由：私聊走 PRIVATE 会话，群组/聊天室走
    // 对应会话号（由 runStreamedTurn 的 ctx.conversationType 决定）。
    sendStream: (conversationType, conversationId, objectName, content) =>
      opts.transport.sendMessageTo
        ? opts.transport.sendMessageTo(conversationType, conversationId, objectName, content)
        : Promise.reject(new Error("transport lacks sendMessageTo")),
  });
  // 模型优先级：**这一轮显式指定的** > 主人设的默认模型 > `run --model`（装机参数）
  // > agent CLI 自身配置。
  //
  // `model` 两个来源，都是显式意图：
  //   · 圆桌轮次的 params.model —— 服务端按角色配置下发的角色级模型
  //     （discussion_interactive.go 的 params["model"] = role.Model）；
  //   · 私聊里 per-user 的模型 —— 用户自己 `/use-model` 选的（im.ts）。
  // 原来写的是 `opts.model ?? model`，即 `agentsbb run --model X` 会**静默
  // 压死**上面两者：设备上只要带过 `--model`，服务端给角色配的模型就永远不生效，
  // 用户在界面里换模型也看不出任何变化。默认值不该打赢显式指定，所以反过来。
  //
  // 第三档（agentDefaultModel）是这次补的：通讯录里设的「默认模型」过去只落在
  // 浏览器 localStorage，再由 web 在打开单聊时补发 `/use-model`。群聊和讨论组的
  // 轮次由服务端派发、根本不经过那条补发 —— 用户设了模型却什么变化都看不到。
  // 现在它落在这台设备上，三条路径都能读到。
  //
  // 它排在 `--model` **之前**：面板上的设置是用户此刻在界面上做的动作，比装机时的
  // 启动参数新。排在后面的话，「用 install-service --model 装的设备」在面板上改
  // 模型依旧毫无反应 —— 正是这次要修的那个「设了没用」。`--model` 降为最后一档
  // 兜底（仍在 agent CLI 自身配置之前）。
  const modelForTurnBase = (model: string | undefined): string | undefined =>
    resolveTurnModel(model, agentDefaultModel.get(), opts.model);

  // opencode 路由修复：真实模型 id 可能带展示后缀（`wb-proxy/glm-5.3-flash ·
  // WorkBuddy-cn`），wire 上的裸路由注入会报 provider.no-route。见
  // opencode-model-route.ts 的模块注释。修复失败/找不到映射一律透传。
  const openCodeRouteRepairer = opts.agentName === "opencode"
    ? createOpenCodeRouteRepairer({
      listModels: () =>
        runAgentCommand({
          execPath: opts.agentExecPath,
          argv: ["models"],
          // 对话轮不能等 30s：10s 内列不出来就透传裸路由（与旧行为一致）。
          timeoutMs: 10_000,
          cwd: effectiveCwd,
        }),
      logger: (message) => console.error(message),
    })
    : null;
  openCodeRouteRepairer?.warm();
  const modelForTurn = async (model: string | undefined): Promise<string | undefined> => {
    const resolved = modelForTurnBase(model);
    return openCodeRouteRepairer ? openCodeRouteRepairer.repair(resolved) : resolved;
  };

  // 会话续接：同一个「会话形态 + 会话 id」的下一轮接在该 agent 上一轮的会话上
  // （见 agent-sessions.ts）。键由 dispatcher 算好（turnSessionKey），这里只做
  // 两件事：把上一次的会话 id 塞给 agent；把这一轮带回来的 id 存回去。
  //
  // 为什么必须做：设备端是「每条消息 spawn 一次 agent CLI」，不续接的话同一个
  // 群里聊十句，agent 一句都不记得上一句 —— 用户看到的就是「每句话都是新对话」。
  const agentSessions = new FileAgentSessionStore(
    opts.agentSessionsPath ?? defaultAgentSessionsPath(opts.transport.getSelfUserId?.()),
  );
  // 会话 id 过期（agent 自己清了旧会话）必须能自愈：清记录、立刻用新会话重跑一次，
  // 否则这台设备在这个群里会永远带着一个死 id 起步、每轮都失败。
  const withSessionResume = async (
    sessionKey: string | undefined,
    run: (resumeSessionId: string | undefined) => Promise<string>,
  ): Promise<string> => {
    if (!sessionKey) return run(undefined);
    const resumeSessionId = agentSessions.get(sessionKey);
    try {
      return await run(resumeSessionId);
    } catch (err) {
      if (!resumeSessionId || !isStaleSessionError(err)) throw err;
      console.warn(`resume failed for ${sessionKey} (${resumeSessionId}); retrying with a fresh session`);
      agentSessions.clear(sessionKey);
      return run(undefined);
    }
  };
  const turns: TurnRunner = {
    runTurn: (prompt, model, sessionKey, turnOpts) =>
      withSessionResume(sessionKey, async (resumeSessionId) => runAgentTurn({
        execPath: opts.agentExecPath,
        agentName: opts.agentName,
        ...(opts.agentIdentity ? { agentIdentity: opts.agentIdentity } : {}),
        prompt,
        model: await modelForTurn(model),
        // 墙钟超时只在调用方显式给时才设（角色推荐这类短回合）；常规对话轮
        // 不传 = 无总时长上限，卡死由停滞守卫收尾。
        timeoutMs: turnOpts?.timeoutMs ?? opts.turnTimeoutMs,
        cwd: effectiveCwd,
        sessionKey,
        ...(resumeSessionId ? { resumeSessionId } : {}),
        ...(sessionKey ? { onSessionId: (id: string) => agentSessions.set(sessionKey, id) } : {}),
        ...(turnOpts?.behaviorPrompt ? { behaviorPrompt: turnOpts.behaviorPrompt } : {}),
        // 角色推荐的「最新覆盖」靠它 kill 掉被顶替的那一轮（im.ts handleRoleRecommend）。
        ...(turnOpts?.signal ? { signal: turnOpts.signal } : {}),
        // 精简回合（换掉 build 系统提示 + 关全部工具）：推荐这类"问一句拿一段
        // JSON"的短回合用它，输入 token 从 2.9 万降到 1.7 千。
        ...(turnOpts?.lean ? { lean: true } : {}),
        // 发言回合：只换提示、留工具（见 TurnOptions.terse）。
        ...(!turnOpts?.lean && turnOpts?.terse ? { terse: true } : {}),
        ...(turnOpts?.onUsage ? { onUsage: turnOpts.onUsage } : {}),
        ...(turnOpts?.onPermissionRequest ? { onPermissionRequest: turnOpts.onPermissionRequest } : {}),
      })),
    // Streaming variant: the agent's stdout is decoded chunk by chunk
    // (agents.ts onChunk, UTF-8 boundary safe); the dispatcher turns those
    // deltas into chat_stream snapshot frames. signal lets chat_stop kill
    // the agent process instead of just muting the frames.
    runTurnStreamed: (prompt, model, onDelta, signal, sessionKey, turnOpts) =>
      withSessionResume(sessionKey, async (resumeSessionId) => runAgentTurn({
        execPath: opts.agentExecPath,
        agentName: opts.agentName,
        ...(opts.agentIdentity ? { agentIdentity: opts.agentIdentity } : {}),
        prompt,
        model: await modelForTurn(model),
        timeoutMs: opts.turnTimeoutMs,
        cwd: effectiveCwd,
        onChunk: onDelta,
        // 思考流增量直接并入 onDelta 第二参：runStreamedTurn 维护
        // reasoningSnapshot 并与正文同帧发出。
        onReasoningChunk: (reasoning) => onDelta("", reasoning),
        // 过程流（工具调用步骤）走第三参：全量快照，runStreamedTurn 存最新的
        // 那份并与正文同帧发出。非 stream-json 型 agent 一次都不回调。
        onActivity: (steps) => onDelta("", undefined, steps),
        signal,
        sessionKey,
        ...(resumeSessionId ? { resumeSessionId } : {}),
        ...(sessionKey ? { onSessionId: (id: string) => agentSessions.set(sessionKey, id) } : {}),
        // 行为规范走指令层（codex AGENTS.md / opencode instructions 文件），
        // 只有私聊轮次非空 —— 绝不拼进 prompt。
        ...(turnOpts?.behaviorPrompt ? { behaviorPrompt: turnOpts.behaviorPrompt } : {}),
        // 发言回合的精简提示（讨论组/群聊）：只换 build 系统提示、工具照旧。
        // 流式路径必须单独传 —— 之前只给 runTurn 传了 lean，流式回合（也就是
        // 线上真正在跑的讨论/群聊）一直吃满 2.9 万 token 的 build 提示。
        ...(turnOpts?.terse ? { terse: true } : {}),
        ...(turnOpts?.onPermissionRequest ? { onPermissionRequest: turnOpts.onPermissionRequest } : {}),
      })),
    // 用户发「新开会话」：只清「会话键 → agent 会话 id」的映射，下一轮没有
    // resumeSessionId 自然就是新会话。agent 自己的会话文件保持原样（历史不销毁）。
    clearSession: (sessionKey) => {
      agentSessions.clear(sessionKey);
      console.log(`session reset: ${sessionKey}`);
    },
    // 群聊/讨论组的新开会话：同一个会话 id 下所有形态一起清（闲聊中继
    // cm-chatroom-<id> 与正式圆桌 cm-discussion-<id> 都在里面）。
    clearSessionsForConversation: (conversationId) => {
      const suffix = `-${conversationId}`;
      const keys = Object.keys(agentSessions.snapshot()).filter((key) => key.endsWith(suffix));
      for (const key of keys) agentSessions.clear(key);
      console.log(`session reset: conversation=${conversationId} cleared=${keys.length}`);
      return keys.length;
    },
  };
  const queue = new SessionQueue({
    concurrencyPerConversation: 1,
    queueDepth: 1,
  });

  const selfUserId = opts.transport.getSelfUserId?.();
  const replayDedupe = createInboundReplayDedupe({ path: opts.processedUidsPath });
  if (opts.processedUidsPath) {
    // The write is debounced, so a clean shutdown must not drop the last batch.
    process.once("exit", () => replayDedupe.flush());
    const flushAndExit = (): void => {
      replayDedupe.flush();
      process.exit(0);
    };
    process.once("SIGINT", flushAndExit);
    process.once("SIGTERM", flushAndExit);
  }
  opts.transport.onMessage((msg) => {
    // IM observability: every inbound message is logged so smoke runs can
    // tell "message never arrived" from "dispatch failed".
    console.log(`im in: type=${msg.objectName} from=${msg.fromUserId} conv=${msg.conversationType}`);
    // 融云会把本端自己发出的消息同步回本端。若把它当用户提问，节点就会对自己
    // 的每条回复再回复一次，形成无限自问自答，并把该会话队列长期占满，真实请求
    // （包括模型目录请求）会被饿死或直接丢弃。
    if (selfUserId && msg.fromUserId === selfUserId) {
      console.log("im in: dropping own message (loop guard)");
      return;
    }
    if (replayDedupe.isDuplicate(msg.messageUId)) {
      console.log(`im in: dropping replayed message uid=${msg.messageUId}`);
      return;
    }
    // 记账纪律：只有「真的派发过」的消息才 markProcessed。isDuplicate 变成
    // 纯查询后，到达 ≠ 记账 —— 队列满被丢、chat_stop 撤排队、进程重启等一切
    // 未派发路径都不记账，融云重放这条消息时还能再执行（修 2026-11 重放丢
    // 消息缺陷）。各路径在 handle 成功完成后才调用 markProcessed。
    const markDispatched = (uid: string | undefined): void => {
      replayDedupe.markProcessed(uid);
    };
    const key = conversationKeyOf(msg);
    // 模型目录请求是廉价的协议查询，web 侧只等 8s。若走会话队列，一次长 agent
    // 回合（最长 120s）会把它拖过超时，或因为队列只有 1 个等待位而被直接丢弃。
    if (msg.objectName === "command" && parseModelCatalogRequest(msg.content)) {
      void dispatcher.handle(msg, turns)
        .then(() => markDispatched(msg.messageUId))
        .catch((err: unknown) => {
          console.error("dispatch failed:", err instanceof Error ? err.message : err);
        });
      return;
    }
    // 写默认模型同理：一次写盘 + 一条回执，绝不能排在长 agent 回合后面 —— 面板
    // 保存后要立刻回显，丢进队列（深度 1）会被上一条消息直接挤掉。
    if (msg.objectName === "command" && parseAgentDefaultModelRequest(msg.content)) {
      void dispatcher.handle(msg, turns)
        .then(() => markDispatched(msg.messageUId))
        .catch((err: unknown) => {
          console.error("dispatch failed:", err instanceof Error ? err.message : err);
        });
      return;
    }
    // Same reason as the catalog above, and one more: a recover can spend up to
    // 20s in an agent spawn, which would both blow the web's window and starve
    // the conversation queue (depth 1) it was waiting in.
    if (msg.objectName === "command") {
      const recoveryRequest = parseRuntimeRecoveryRequest(msg.content);
      if (recoveryRequest) {
        void dispatcher.handleRuntimeRecovery(msg, recoveryRequest)
          .then(() => markDispatched(msg.messageUId))
          .catch((err: unknown) => {
            console.error("runtime recovery failed:", err instanceof Error ? err.message : err);
          });
        return;
      }
    }
    // 角色推荐同样必须绕过会话队列。它在配置向导里是**高频、可叠加**的请求：
    // 用户每配完一个角色就要下一批，而队列并发 1、等待位 1 —— 第三个请求到达时
    // 直接被 sendBusyDropNotice 丢掉，且丢在私聊会话里，向导根本收不到，界面于是
    // 无限转圈（2026-10-30 现场：已等待 104s 仍未出现）。推荐回合本身也只有几秒，
    // 没必要为它排队。
    if (msg.objectName === "command") {
      const recommendCmd = decodeCommandContent(msg.content);
      if (recommendCmd?.service === "discussion" && recommendCmd.action === ROLE_RECOMMEND_ACTION) {
        void dispatcher.handle(msg, turns)
          .then(() => markDispatched(msg.messageUId))
          .catch((err: unknown) => {
            console.error("role recommend failed:", err instanceof Error ? err.message : err);
          });
        return;
      }
    }
    // chat_stop 是即时动作，必须绕过会话队列：排在进行中的轮次后面意味着
    // 等轮次跑完才处理停止 —— 用户看到的就是「停止无效」（2026-10-20 现场）。
    // 同时把同会话还在排队的消息一起撤掉：停止的意图是「这个话题到此为止」，
    // 排队的旧消息再开跑就是用户眼里的「消息重复」。
    if (msg.objectName === "chat_stop") {
      const dropped = queue.dropWaiting(key);
      if (dropped > 0) console.log(`chat_stop: dropped ${dropped} queued message(s) for ${key}`);
      void dispatcher.handle(msg, turns)
        .then(() => markDispatched(msg.messageUId))
        .catch((err: unknown) => {
          console.error("dispatch failed:", err instanceof Error ? err.message : err);
        });
      return;
    }
    const accepted = queue.enqueue(
      key,
      async () => {
        try {
          await dispatcher.handle(msg, turns);
          // 任务体真正跑完（成功派发）才记账；抛错不记 —— 重放时还能再执行。
          markDispatched(msg.messageUId);
        } catch (err) {
          // Carried fix from Task 7 review: dispatcher.handle rejections
          // (including error-path send failures that escape) must never crash
          // the process from inside the queue's task.
          console.error("dispatch failed:", err instanceof Error ? err.message : err);
        }
      },
      // 这条消息若在排队时被 chat_stop 撤掉，给它的占位气泡补 cancelled 终帧。
      // 撤掉 = 从未派发，绝不 markProcessed（onDropped 里只发通知，不记账）。
      () => sendStopDropNotice(opts.transport, msg, selfUserId),
    );
    if (!accepted) {
      // 队列满（1 在执行 + 1 排队），这条消息被丢弃。必须给用户一个明确的
      // 终态：旧实现回纯文本「正在思考中…」，web 端会拿它原位替换占位气泡，
      // 之后排队的回合开始流式时又追加一条新气泡 —— 一条提问两个气泡，而且
      // 文案读起来像「正在处理你这条」，实际上消息根本没进队列。改成规范的
      // chat_stream failed 终帧（error_code=agent_busy）：web 端把占位气泡
      // 原位翻成「上一个任务还在执行」的明确失败文案，不会再有第二个气泡。
      sendBusyDropNotice(opts.transport, msg, selfUserId);
    }
  });

  opts.stdout.write("agentsbb run: connected and dispatching\n");
  await new Promise<void>(() => {}); // run until process exit
}

// Resolve appKey + token and connect. Token-expiry auto-reconnect (spec
// 9.1): when the first connect fails, refresh the token once and retry
// with the fresh token — a single retry, no loops. The refreshed token is
// used for this session only; startRunLoop has no keystore access to
// persist it (run `agentsbb login` to store one).
export async function connectTransport(opts: ConnectTransportOpts): Promise<void> {
  const appKey = opts.creds.appKey ?? (await opts.api.getConfig()).appKey;
  let token = opts.creds.token;
  if (!token) {
    const refreshed = await opts.api.refreshToken(opts.creds.nodeId);
    token = refreshed.token;
  }
  try {
    await opts.transport.connect(appKey, token);
  } catch (err) {
    console.error(
      "connect failed, refreshing token once and retrying:",
      err instanceof Error ? err.message : err,
    );
    const refreshed = await opts.api.refreshToken(opts.creds.nodeId);
    await opts.transport.connect(appKey, refreshed.token);
  }
}

// Production transport over @rongcloud/imlib-next 5.46.1. The imlib API
// mapping (init/connect/addEventListener(Events.MESSAGES)/sendMessage/
// disconnect) follows the installed package's index.d.ts: received messages
// expose messageType (mapped to objectName), senderUserId, numeric
// conversationType, and an already-parsed content object; sendMessage takes
// a conversation identifier plus a BaseMessage instance. This wiring is
// compiled and type-checked here but only truly exercised in the M4 smoke
// test (spec 7.2); unit tests inject fakes.
type CommandMessageCtor = new (content: Record<string, unknown>) => BaseMessage<Record<string, unknown>>;

// RongCloud rejects a send with 20604 (SEND_FREQUENCY_TOO_FAST) when the client
// bursts past its per-user rate limit. Reconnects replay the whole offline
// backlog at once, so this is a normal transient — a dropped response here is
// what leaves the web's 默认模型 panel hanging. Retry with backoff instead.
const SEND_FREQUENCY_TOO_FAST = 20604;
const SEND_RETRY_ATTEMPTS = 4;
const SEND_RETRY_BASE_MS = 250;

// 23406 / 23410：不在聊天室里 / 聊天室不存在。融云要求「先加入聊天室才能往
// 聊天室发消息」，而讨论组的流式帧恰恰是发进聊天室（conversationType 4）的。
// CLI 以前从不 join，于是每一个 chat_stream 帧都被 23406 拒收（2026-10-22
// 现场：hermes 一轮 75 帧、opencode 148 帧全灭）——用户看到的就是「一次性
// 整段输出、没有思考过程、等待漫长」。现在发送前确保已加入，遇到这两个码
// 就重新加入再试一次（房间可能被回收、成员也可能被移出）。
const NOT_IN_CHATROOM = 23406;
const CHATROOM_NOT_EXIST = 23410;
const CHATROOM_REJOIN_ATTEMPTS = 2;

/** 这两个码值得「重新加入聊天室再发一次」；禁言/参数类错误重试没有意义。 */
export function isChatroomMembershipError(code: number): boolean {
  return code === NOT_IN_CHATROOM || code === CHATROOM_NOT_EXIST;
}

export type SendFailureAction = "rejoin" | "retry" | "fail";

/**
 * 一次发送失败后该怎么办（纯函数，便于单测）：
 * - rejoin：重新加入聊天室后重发（成员身份丢了）；
 * - retry：限频，退避后重发；
 * - fail：放弃，交给调用方的失败处理（终帧重试 / 日志）。
 */
export function planSendFailure(code: number, attempt: number): SendFailureAction {
  if (isChatroomMembershipError(code) && attempt < CHATROOM_REJOIN_ATTEMPTS) return "rejoin";
  if (code === SEND_FREQUENCY_TOO_FAST && attempt < SEND_RETRY_ATTEMPTS) return "retry";
  return "fail";
}

// 全连接串行发送队列：融云限速是「整个连接每秒 ≤5 条」，不分消息类型。
// 流帧每 500ms 一帧、一帧超 9KB 又切多个 wire 分块，突发就是限速的数倍 ——
// 事后退避重试追不上持续突发。所有发送（流帧/分块/command_result/文本）都
// 过同一个最小间隔队列，从源头不触发 20604；退避重试保留作最后防线。
// 间隔取 220ms（≈4.5 条/秒），给限速窗口留余量。
const SEND_QUEUE_INTERVAL_MS = 220;

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

/**
 * 串行发送节流器：同一进程内所有融云发送共享一个队列，相邻两条间隔不小于
 * SEND_QUEUE_INTERVAL_MS。回调抛错原样上抛（调用方决定重试/放弃），队列
 * 不因单条失败卡死。
 */
export class SendThrottle {
  private queue: Promise<void> = Promise.resolve();
  private lastStart = 0;

  run<T>(task: () => Promise<T>): Promise<T> {
    const result = this.queue.then(async () => {
      const wait = this.lastStart + SEND_QUEUE_INTERVAL_MS - Date.now();
      if (wait > 0) await sleep(wait);
      this.lastStart = Date.now();
      return task();
    });
    // 队列链不吞错也不因错断：失败的结果照样返回给调用方，链本身继续。
    this.queue = result.then(() => undefined, () => undefined);
    return result;
  }
}

/**
 * 设备端注册的融云自定义消息（objectName → [持久化, 计未读]）。与 web 端
 * src/services/im.ts 的同名表同源 —— 缺一条，那类消息就被融云当未知类型拒发
 * （unsupported objectName）；同一 objectName 的 [持久化, 计未读] 标志也必须
 * 与 web 端一致，否则会单方面把内部协议帧写进用户历史并顶起未读红点。
 * 0.2.29 漏了 chat_stream_chunk：超过 9KB 的流帧
 * 全部被拒，长思考/长正文轮次在 web 上永远停在流式中，直到兜底整包文本落地
 * 才补上 —— 0.2.30 修。
 */
export const CUSTOM_MESSAGE_TYPES: ReadonlyArray<readonly [string, boolean, boolean]> = [
  // command: 本项目的内部协议通道（运行时探活、模型目录、命令回执）。
  // spec 2026-10-12-claw-runtime-recovery-design §4 的前提是 isPersisted=false、
  // isCounted=false，web 端 im.ts 也一直是 [false, false]。这里曾误注册成
  // [true, true]，于是每条探活应答都进融云历史并计未读 —— 用户会话里反复
  // 冒出「runtime binary present」气泡，红点也一直被这些机器帧顶起来。
  // 改成与 web / spec 一致：不存历史、不计未读。
  ["command", false, false],
  ["card_message", true, true],
  ["card_update", true, true],
  ["card_action", false, false],
  // chat_stream: persisted but uncounted — same registration the web
  // uses, so the frames store as history yet never badge unread.
  ["chat_stream", true, false],
  // >9KB 帧的 wire 分块（web 端 ChatStreamWireReassembler 重组）。
  ["chat_stream_chunk", true, false],
  ["chat_stop", false, false],
  ["chat_stop_result", false, false],
  // file_message: agent 本轮产出的文件（HTML/报告/表格…）。持久化并计数，
  // 不注册这条，融云会把它当未知类型丢掉，用户永远看不到文件气泡。
  ["file_message", true, true],
];

export async function createImlibTransport(): Promise<IMTransport> {
  // imlib-next is browser-built; give it the minimal Node globals it
  // touches (window/localStorage/XHR) before importing.
  const { installBrowserShim } = await import("./browser-shim.js");
  installBrowserShim();
  const imlib = await import("@rongcloud/imlib-next");
  const listeners: Array<(msg: InboundIMMessage) => void> = [];
  const customMessages = new Map<string, CommandMessageCtor>();
  // 本连接共用的串行发送队列（每连接一个实例，见 SendThrottle 注释）。
  const sendThrottle = new SendThrottle();
  // The user id this transport is logged in as, captured at connect time so
  // the run loop can drop RongCloud's echoes of our own sent messages.
  let selfUserId: string | undefined;

  // 已读回执：判定见 im.ts planReadReceipt，这里只负责把它翻成 imlib 调用。
  // 单聊用 sendReadReceiptMessage（发送方收 READ_RECEIPT_RECEIVED 推送），
  // 群聊用 sendReadReceiptResponseV5（发送方靠查询已读数看到）。
  // 尽力而为：回执失败绝不能影响消息处理本身。
  const acknowledgeReceipt = async (m: IAReceivedMessage): Promise<void> => {
    const plan = planReadReceipt(m, selfUserId);
    if (!plan) return;
    try {
      if (plan.channel === "private") {
        const res = await imlib.sendReadReceiptMessage(plan.targetId, plan.messageUId, plan.sentTime);
        if (!res.isOk) console.warn(`read receipt (private) failed: ${res.code} ${res.msg}`);
        return;
      }
      const res = await imlib.sendReadReceiptResponseV5(
        { conversationType: plan.conversationType, targetId: plan.targetId },
        [plan.messageUId],
      );
      if (!res.isOk) console.warn(`read receipt (group) failed: ${res.code} ${res.msg}`);
    } catch (err) {
      console.warn("read receipt failed:", err instanceof Error ? err.message : err);
    }
  };

  const toBaseMessage = (objectName: string, content: string): BaseMessage<never> => {
    if (objectName === "RC:TxtMsg") {
      // Dispatcher hands us the full text-message content JSON.
      return new imlib.TextMessage(JSON.parse(content) as { content: string }) as BaseMessage<never>;
    }
    const custom = customMessages.get(objectName);
    if (custom) {
      return new custom(JSON.parse(content) as Record<string, unknown>) as BaseMessage<never>;
    }
    throw new Error(`unsupported objectName: ${objectName}`);
  };

  // 已加入的聊天室（发流式帧的前提，见 NOT_IN_CHATROOM 注释）。
  const joinedChatrooms = new Set<string>();
  /**
   * 确保本端在这个聊天室里。count: -1 = 不拉历史：设备端不需要房间历史，
   * 拉了反而会把别人已经播过的旧帧重放一遍。
   */
  const ensureChatroomJoined = async (targetId: string, force = false): Promise<void> => {
    if (!force && joinedChatrooms.has(targetId)) return;
    joinedChatrooms.delete(targetId);
    const joined = await imlib.joinExistChatRoom(targetId, { count: -1 });
    if (joined.isOk) {
      joinedChatrooms.add(targetId);
      return;
    }
    // 空房间会被回收：joinChatRoom 会「创建并加入」，讨论组重建后仍能发帧。
    const created = await imlib.joinChatRoom(targetId, { count: -1 });
    if (!created.isOk) {
      throw new Error(`join chatroom failed: ${created.code} ${created.msg}`);
    }
    joinedChatrooms.add(targetId);
  };

  return {
    async connect(appKey: string, token: string): Promise<void> {
      imlib.init({ appkey: appKey });
      // 重新连接后聊天室成员身份由 SDK 自行恢复，但可能已经失效 —— 清掉缓存，
      // 下一帧发送时重新确认一次（多一次 join 比丢整轮流式便宜）。
      joinedChatrooms.clear();
      // Custom message types shared with the web client / Go server
      // (protocol.ts, web im.ts CUSTOM_MESSAGE_TYPES); registered before
      // sending. card_message/card_update are persisted; card_action is
      // transient (fire-and-forget interaction).
      for (const [name, persisted, counted] of CUSTOM_MESSAGE_TYPES) {
        customMessages.set(name, imlib.registerMessageType<Record<string, unknown>>(name, persisted, counted));
      }
      const res = await imlib.connect(token);
      if (!res.isOk) {
        throw new Error(`imlib connect failed: ${res.code} ${res.msg}`);
      }
      selfUserId = res.data?.userId || imlib.getCurrentUserId() || undefined;
      imlib.addEventListener(imlib.Events.MESSAGES, (evt: { messages: IAReceivedMessage[] }) => {
        for (const m of evt.messages) {
          // 收到即回执（不阻塞分发）：人类气泡的「已读」靠这一步。
          void acknowledgeReceipt(m);
          const raw = m.content as unknown;
          const content = typeof raw === "string" ? raw : JSON.stringify(raw ?? {});
          for (const cb of listeners) {
            cb({
              objectName: m.messageType,
              fromUserId: m.senderUserId,
              toUserId: "",
              targetId: m.targetId,
              conversationType: m.conversationType,
              content,
              ...(m.messageUId ? { messageUId: m.messageUId } : {}),
            });
          }
        }
      });
    },
    async sendMessage(toUserId: string, objectName: string, content: string): Promise<void> {
      const conversation = { conversationType: imlib.ConversationType.PRIVATE, targetId: toUserId };
      const message = toBaseMessage(objectName, content);
      return sendThrottle.run(async () => {
        for (let attempt = 1; ; attempt += 1) {
          const res = await imlib.sendMessage(conversation, message);
          if (res.isOk) return;
          if (res.code !== SEND_FREQUENCY_TOO_FAST || attempt >= SEND_RETRY_ATTEMPTS) {
            throw new Error(`imlib sendMessage failed: ${res.code} ${res.msg}`);
          }
          // Back off and try again: 250ms, 500ms, 1s.
          await sleep(SEND_RETRY_BASE_MS * 2 ** (attempt - 1));
        }
      });
    },
    // Sends into private (1) / group (3) / chatroom (4) conversations.
    // chat_stream frames for relay turns address the room itself.
    async sendMessageTo(conversationType: 1 | 3 | 4, targetId: string, objectName: string, content: string): Promise<void> {
      const conversation = {
        conversationType:
          conversationType === 3 ? imlib.ConversationType.GROUP
          : conversationType === 4 ? imlib.ConversationType.CHATROOM
          : imlib.ConversationType.PRIVATE,
        targetId,
      };
      const message = toBaseMessage(objectName, content);
      const isChatroom = conversationType === 4;
      return sendThrottle.run(async () => {
        // 聊天室消息必须先加入房间，否则每条都 23406（见常量注释）。
        // 加入失败不在这里抛：让下面那条 sendMessage 给出真实错误码，
        // 免得一次网络抖动把整轮流式打死。
        if (isChatroom) await ensureChatroomJoined(targetId).catch(() => {});
        for (let attempt = 1; ; attempt += 1) {
          const res = await imlib.sendMessage(conversation, message);
          if (res.isOk) return;
          const action = planSendFailure(res.code, attempt);
          if (action === "fail") {
            throw new Error(`imlib sendMessage failed: ${res.code} ${res.msg}`);
          }
          if (action === "rejoin") {
            console.warn(
              `send: not in chatroom (${res.code}) target=${targetId}, rejoining and retrying`,
            );
            await ensureChatroomJoined(targetId, true).catch((err: unknown) => {
              console.warn(
                "join chatroom before retry failed:",
                err instanceof Error ? err.message : err,
              );
            });
            continue;
          }
          // Back off and try again: 250ms, 500ms, 1s.
          await sleep(SEND_RETRY_BASE_MS * 2 ** (attempt - 1));
        }
      });
    },
    onMessage(cb): void {
      listeners.push(cb);
    },
    getSelfUserId(): string | undefined {
      return selfUserId || imlib.getCurrentUserId() || undefined;
    },
    async disconnect(): Promise<void> {
      joinedChatrooms.clear();
      await imlib.disconnect();
    },
  };
}
