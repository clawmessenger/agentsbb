/**
 * SuperWagie (犇马) HTTP turn runner.
 *
 * 和其他 agent 不同，superwagie 没有可被 spawn 的 CLI：它是一台 GUI 应用，
 * 在本机暴露 Web UI HTTP 服务（opencode v2 API）。一个回合 = 建 session →
 * 先连 SSE 事件流 → POST prompt → 收 `session.text.delta`，以 `session.idle`
 * 结束。协议逐条对齐 Go 侧 `server/pkg/agent/superwagie.go`。
 *
 * 为什么必须先连 SSE 再 POST prompt：事件流是机器级的，prompt 一发出去 delta
 * 就可能立刻到达；先订阅再发可以避免丢开头。所有事件按 sessionID 过滤，
 * 否则本机其他会话的文本会串进本回合。
 *
 * 配置从 `~/.agentsbb/superwagie.json`（可选）与进程环境读取：
 *   port  / SUPERWAGIE_PORT  默认 60502（犇马 desktopLocalPort）
 *   dir   / SUPERWAGIE_DIR   opencode 工作目录（默认 opts.cwd）
 *   token / SUPERWAGIE_TOKEN 设了桌面 UI 密码时的 Bearer token
 *   exe   / SUPERWAGIE_EXE  犇马可执行文件，服务未起时尝试拉起
 */

import { existsSync, mkdirSync, readFileSync, renameSync, writeFileSync } from "node:fs";
import { spawn } from "node:child_process";
import { dirname, join } from "node:path";
import { stateHome } from "./paths.js";
import {
  readSuperWagieConnection,
  superWagieBaseURL,
  superWagieHeaders,
  superWagieModelRef,
  type SuperWagieConnection,
} from "./superwagie-client.js";

export interface SuperWagieTurnOpts {
  prompt: string;
  cwd?: string;
  /** 用户选中的模型路由 `provider/<encoded-model>`；只影响本次会话。 */
  model?: string;
  onChunk?: (chunk: string) => void;
  /** 思考流增量（可选）：犇马 SSE 的 session.reasoning.delta，累积后随流帧上屏。 */
  onReasoningChunk?: (chunk: string) => void;
  signal?: AbortSignal;
  /**
   * 框架 agent-sessions 表里该会话键上一轮用过的犇马 session id（run.ts 的
   * withSessionResume 读出并透传）。存在且模型未变时直接复用，不再新建 session
   * —— 否则同一个虾说会话每句话都开新 session，上下文完全不连续。
   */
  resumeSessionId?: string;
  /** 本轮实际使用的 session id（新建或复用），交给框架按 sessionKey 落盘。 */
  onSessionId?: (sessionId: string) => void;
  /** 会话隔离键（im.ts 的 turnSessionKey），用于记录 session 绑定的模型。 */
  sessionKey?: string;
}

const READY_TIMEOUT_MS = 90_000;
const POLL_INTERVAL_MS = 500;

// 连接配置统一委托给 superwagie-client：新增 settings.json.desktopLocalClientToken
// 兜底（本机实测所有 API 都需要 Bearer token，而升级后没有 superwagie.json）。
function readConfig(): SuperWagieConnection {
  return readSuperWagieConnection();
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(abortError());
    const timer = setTimeout(done, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(abortError());
    };
    function done() {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

function abortError(): Error {
  const e = new Error("superwagie turn aborted");
  e.name = "AbortError";
  return e;
}

async function serverAlive(base: string, headers: Record<string, string>, signal?: AbortSignal): Promise<boolean> {
  try {
    const resp = await fetch(`${base}/health`, { headers, signal });
    await resp.arrayBuffer();
    return resp.status < 500;
  } catch {
    return false;
  }
}

/** 服务未起时尝试拉起犇马 GUI（detached，不随本进程结束）。 */
function startDetached(exe: string): void {
  if (process.platform === "win32") {
    const child = spawn("cmd", ["/c", "start", `""`, `"${exe}"`], {
      cwd: join(exe, ".."),
      detached: true,
      stdio: "ignore",
      windowsHide: true,
    });
    child.on("error", () => {});
    child.unref();
  } else {
    const child = spawn("sh", ["-c", `"${exe}" >/dev/null 2>&1 &`], {
      cwd: join(exe, ".."),
      detached: true,
      stdio: "ignore",
    });
    child.on("error", () => {});
    child.unref();
  }
}

async function ensureServer(
  base: string,
  headers: Record<string, string>,
  cfg: SuperWagieConnection,
  signal?: AbortSignal,
): Promise<void> {
  if (await serverAlive(base, headers, signal)) return;
  const exe = cfg.exe || "";
  if (!exe || !existsSync(exe)) {
    throw new Error(
      `superwagie server unreachable at ${base} and no executable configured; set exe in ~/.agentsbb/superwagie.json or SUPERWAGIE_EXE`,
    );
  }
  console.warn(`superwagie: starting desktop app at ${exe}`);
  startDetached(exe);
  const deadline = Date.now() + READY_TIMEOUT_MS;
  while (Date.now() < deadline) {
    await sleep(POLL_INTERVAL_MS, signal);
    if (await serverAlive(base, headers, signal)) return;
  }
  throw new Error(`superwagie server did not become ready within ${READY_TIMEOUT_MS}ms`);
}

interface CreateSessionResp {
  id?: string;
  /** 犇马桌面端 2.7.x 把 opencode 响应包了一层 {data:{id,...}}。 */
  data?: { id?: string };
}

// ── 会话复用：sessionKey → { sessionId, model } ──────────────────────────────
//
// 框架的 agent-sessions 表只存 sessionId（string），但犇马/opencode 的 model 在
// 创建 session 时就绑死了，prompt 阶段改不了。用户一旦换模型（面板选中或默认
// 模型变化），复用旧 session 会让新模型静默失效 —— 与「模型切换只影响本轮会话」
// 的既定语义冲突。所以这里额外按 sessionKey 记住「这条 session 当时用的模型」：
//   · 模型没变 → 复用，上下文连续（修掉「每句都是新会话」）；
//   · 模型变了 → 新建 session，新模型生效，通过 onSessionId 覆盖表的 id。
//
// 文件按 stateHome 隔离（supervisor 一节点一子进程共用 home，但 superwagie 只有
// 一个节点，且 sessionKey 里已含 conversationId，不会跨会话串台）。
interface SessionModelBinding {
  sessionId: string;
  model: string;
}
type SessionModelTable = Record<string, SessionModelBinding>;

function sessionModelBindingsPath(): string {
  return join(stateHome(), "superwagie-session-models.json");
}

function readSessionModelBindings(): SessionModelTable {
  const table: SessionModelTable = {};
  try {
    const path = sessionModelBindingsPath();
    if (!existsSync(path)) return table;
    const parsed = JSON.parse(readFileSync(path, "utf8")) as unknown;
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return table;
    for (const [key, value] of Object.entries(parsed as Record<string, unknown>)) {
      if (!value || typeof value !== "object") continue;
      const v = value as Record<string, unknown>;
      if (typeof v.sessionId === "string" && v.sessionId && typeof v.model === "string") {
        table[key] = { sessionId: v.sessionId, model: v.model };
      }
    }
  } catch {
    // 半截 JSON / 权限问题：当空表处理。丢绑定最多导致新开一个 session。
  }
  return table;
}

function writeSessionModelBindings(table: SessionModelTable): void {
  const path = sessionModelBindingsPath();
  try {
    mkdirSync(dirname(path), { recursive: true });
    // 先写临时文件再 rename，避免进程被杀时留下半截 JSON（与 agent-sessions 一致）。
    const tmp = `${path}.tmp`;
    writeFileSync(tmp, JSON.stringify(table, null, 2), { mode: 0o600 });
    renameSync(tmp, path);
  } catch {
    // 只读 home / 磁盘满：内存里本轮已生效，重启后回退成新会话。不打断回合。
  }
}

interface StreamEvent {
  type?: string;
  // 犇马 2.7.165（opencode v2）把事件字段放在 `data` 下；旧版/Go 侧契约是
  // `properties`。两种都要认，否则新版事件里 sessionID/delta 全读不到 ——
  // 表现就是「犇马秒回，虾说一直转圈到 stall guard」。
  data?: Record<string, unknown>;
  properties?: {
    sessionID?: string;
    delta?: string;
    text?: string;
    error?: string;
  };
  // 新版 error 对象：{name, data:{message}}
  error?: { name?: string; data?: { message?: string }; message?: string };
}

/**
 * SSE 是长连接，绝不能套固定墙钟超时（长回合会被截断）；生命周期由 signal
 * 与「回合结束事件」共同界定。用 fetch + ReadableStream 逐块解码，按行解析
 * `data:` 帧。
 *
 * 回合结束信号（按优先级）：
 *   · 旧版 opencode/Go 契约：`session.idle` / `session.error`；
 *   · 犇马 2.7.165：`session.execution.succeeded` / `session.execution.failed`
 *     / `session.error`，另有权威全文 `session.text.ended`。
 * 流被服务端关闭（done）也视为结束，用已收全文兜底。
 */
async function collectStream(
  resp: Response,
  sessionID: string,
  onChunk: ((chunk: string) => void) | undefined,
  onReasoningChunk: ((chunk: string) => void) | undefined,
  signal: AbortSignal | undefined,
): Promise<string> {
  let fullText = "";
  const reader = resp.body?.getReader();
  if (!reader) throw new Error("superwagie /api/event: no response body");
  const decoder = new TextDecoder();
  let buffer = "";
  // 思考流 delta 的累计长度：用于 ended 带权威全文时补齐未发过的尾部。
  let reasoningSent = 0;

  const processLine = (line: string): "idle" | undefined => {
    if (!line.startsWith("data:")) return;
    const payload = line.slice(5).trim();
    if (!payload || payload === "[DONE]") return;
    let ev: StreamEvent;
    try {
      ev = JSON.parse(payload) as StreamEvent;
    } catch {
      return;
    }
    // 新结构 data 优先，旧结构 properties 兜底。
    const src = (ev.data && typeof ev.data === "object" ? ev.data : ev.properties ?? {}) as Record<string, unknown>;
    const str = (v: unknown): string => (typeof v === "string" ? v : "");
    const eventSession = str(src.sessionID).trim();
    if (eventSession && eventSession !== sessionID) return;
    const delta = str(src.delta);
    const text = str(src.text);
    const errMsg = str(src.error) || str(ev.error?.data?.message) || str(ev.error?.message);
    switch (ev.type) {
      case "session.reasoning.delta":
        // 犇马 2.7.x 的思考流：增量回传，im 层累积成 reasoningSnapshot 上屏。
        // 没有订阅方时静默丢弃（与框架其他 agent 一致）。
        if (delta) {
          onReasoningChunk?.(delta);
          reasoningSent += delta.length;
        }
        break;
      case "session.reasoning.ended":
        // 权威全文兜底：delta 若丢了一部分，用 ended 的 text 补齐剩余增量。
        // 只回调「尚未发过的前缀差值」，避免面板重复渲染。
        if (text && onReasoningChunk && text.length > reasoningSent) {
          onReasoningChunk(text.slice(reasoningSent));
          reasoningSent = text.length;
        }
        break;
      case "session.text.delta":
        if (delta) {
          fullText += delta;
          onChunk?.(delta);
        }
        break;
      case "session.text.ended":
        // 全文权威，防 delta 丢失；但不再 onChunk，避免重复渲染。
        if (text) fullText = text;
        break;
      case "session.error":
      case "session.execution.failed":
        throw new Error(`superwagie session error: ${errMsg || "execution failed"}`);
      case "session.idle":
      case "session.execution.succeeded":
        return "idle";
    }
  };

  try {
    while (true) {
      if (signal?.aborted) throw abortError();
      const { done, value } = await reader.read();
      if (done) break;
      buffer += decoder.decode(value, { stream: true });
      let idx: number;
      while ((idx = buffer.indexOf("\n")) >= 0) {
        const line = buffer.slice(0, idx).replace(/\r$/, "");
        buffer = buffer.slice(idx + 1);
        if (processLine(line) === "idle") {
          try { reader.cancel(); } catch { /* ignore */ }
          return fullText;
        }
      }
    }
  } finally {
    try { reader.releaseLock(); } catch { /* ignore */ }
  }
  return fullText;
}

export async function runSuperWagieTurn(opts: SuperWagieTurnOpts): Promise<string> {
  if (opts.signal?.aborted) throw abortError();
  const cfg = readConfig();
  const base = superWagieBaseURL(cfg.port);
  const headers = superWagieHeaders(cfg.token);

  await ensureServer(base, headers, cfg, opts.signal);

  const directory = (cfg.dir || opts.cwd || "").trim();
  const modelKey = (opts.model || "").trim();
  const bindingKey = (opts.sessionKey || "").trim();

  // 复用判定：框架带来的 resumeSessionId 必须与本会话键记住的那条一致，且
  // 模型没变。任一不满足就开新 session —— 换模型必须生效，不能复用旧上下文。
  const bindings = bindingKey ? readSessionModelBindings() : null;
  const prior = bindingKey && bindings ? bindings[bindingKey] : undefined;
  const reusable = opts.resumeSessionId
    && prior
    && prior.sessionId === opts.resumeSessionId
    && prior.model === modelKey
    ? opts.resumeSessionId
    : "";

  let sessionID = reusable;
  if (!sessionID) {
    const createBody: Record<string, unknown> = {};
    if (directory) createBody.location = { directory };
    // 用户选中的模型：与犇马 UI 的 createSession({model}) 同构（opencode v2），
    // 只作用于本次 session，不改 settings.json.defaultModel（虾说与犇马互不干扰）。
    const modelRef = modelKey ? superWagieModelRef(modelKey) : null;
    if (modelRef) createBody.model = modelRef;
    const createResp = await fetch(`${base}/api/session`, {
      method: "POST",
      headers: { "Content-Type": "application/json", ...headers },
      body: JSON.stringify(createBody),
      signal: opts.signal,
    });
    if (!createResp.ok) {
      throw new Error(`superwagie create session -> HTTP ${createResp.status}: ${await createResp.text()}`);
    }
    const created = (await createResp.json()) as CreateSessionResp;
    // 兼容两种形状：opencode v2 裸响应 {id}；犇马桌面端包装层 {data:{id}}。
    sessionID = (created.id || created.data?.id || "").trim();
    if (!sessionID) throw new Error("superwagie create session: empty id");

    // 回传给框架（run.ts 的 onSessionId → agent-sessions 表），下一轮读回续接。
    opts.onSessionId?.(sessionID);
    if (bindings && bindingKey) {
      bindings[bindingKey] = { sessionId: sessionID, model: modelKey };
      writeSessionModelBindings(bindings);
    }
    console.log(`[superwagie] new session ${sessionID} key=${bindingKey || "-"} model=${modelKey || "-"}`);
  } else {
    console.log(`[superwagie] reuse session ${sessionID} key=${bindingKey || "-"} model=${modelKey || "-"}`);
  }

  // 先连 SSE 事件流，再 POST prompt（见文件头注释）。
  const eventURL = `${base}/api/event${directory ? `?directory=${encodeURIComponent(directory)}` : ""}`;
  const eventResp = await fetch(eventURL, {
    headers: { Accept: "text/event-stream", ...headers },
    signal: opts.signal,
  });
  if (!eventResp.ok) throw new Error(`superwagie /api/event -> HTTP ${eventResp.status}`);

  // 给 SSE handler 一点时间建立连接。
  await sleep(150, opts.signal);

  const msgID = `msg_${Date.now()}`;
  const promptResp = await fetch(`${base}/api/session/${encodeURIComponent(sessionID)}/prompt`, {
    method: "POST",
    headers: { "Content-Type": "application/json", ...headers },
    body: JSON.stringify({ id: msgID, text: opts.prompt, files: [] }),
    signal: opts.signal,
  });
  if (!promptResp.ok) {
    const detail = await promptResp.text();
    // 续接的 session 已被犇马清掉 → 抛一个能被 isStaleSessionError 认出的错误，
    // 让框架清掉记录、当场用新会话重跑（run.ts withSessionResume 的自愈路径）。
    // 「session not found」命中 agent-sessions.ts 里既有的正则，无需改那边。
    if (promptResp.status === 404) {
      throw new Error(`superwagie session not found: ${sessionID}: HTTP 404: ${detail}`);
    }
    throw new Error(`superwagie prompt -> HTTP ${promptResp.status}: ${detail}`);
  }

  const text = (await collectStream(eventResp, sessionID, opts.onChunk, opts.onReasoningChunk, opts.signal)).trim();
  if (!text) throw new Error("superwagie returned no text");
  return text;
}
