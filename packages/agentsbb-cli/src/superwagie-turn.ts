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

import { existsSync, readFileSync } from "node:fs";
import { spawn } from "node:child_process";
import { join } from "node:path";
import { homedir } from "node:os";
import { stateHome } from "./paths.js";

export interface SuperWagieTurnOpts {
  prompt: string;
  cwd?: string;
  onChunk?: (chunk: string) => void;
  signal?: AbortSignal;
}

interface SuperWagieConfig {
  port?: string;
  dir?: string;
  token?: string;
  exe?: string;
}

const DEFAULT_PORT = "60502";
const READY_TIMEOUT_MS = 90_000;
const POLL_INTERVAL_MS = 500;

function readConfig(): SuperWagieConfig {
  let file: SuperWagieConfig = {};
  for (const p of [join(stateHome(), "superwagie.json"), join(homedir(), ".agentsbb", "superwagie.json")]) {
    try {
      if (!existsSync(p)) continue;
      file = JSON.parse(readFileSync(p, "utf8")) as SuperWagieConfig;
      break;
    } catch {
      // 配置坏了就当没有，回退到环境变量/默认值。
    }
  }
  const env = process.env;
  return {
    port: env.SUPERWAGIE_PORT || file.port || DEFAULT_PORT,
    dir: env.SUPERWAGIE_DIR || file.dir || "",
    token: env.SUPERWAGIE_TOKEN || file.token || "",
    exe: env.SUPERWAGIE_EXE || file.exe || "",
  };
}

function baseURL(port: string): string {
  return `http://127.0.0.1:${port}`;
}

function authHeaders(token: string): Record<string, string> {
  return token ? { Authorization: `Bearer ${token}` } : {};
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
  cfg: SuperWagieConfig,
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
}

interface StreamEvent {
  type?: string;
  properties?: {
    sessionID?: string;
    delta?: string;
    text?: string;
    error?: string;
  };
}

/**
 * SSE 是长连接，绝不能套固定墙钟超时（长回合会被截断）；生命周期由 signal
 * 与 `session.idle` 共同界定。用 fetch + ReadableStream 逐块解码，按行解析
 * `data:` 帧。
 */
async function collectStream(
  resp: Response,
  sessionID: string,
  onChunk: ((chunk: string) => void) | undefined,
  signal: AbortSignal | undefined,
): Promise<string> {
  let fullText = "";
  const reader = resp.body?.getReader();
  if (!reader) throw new Error("superwagie /api/event: no response body");
  const decoder = new TextDecoder();
  let buffer = "";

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
    const props = ev.properties ?? {};
    const eventSession = (props.sessionID || "").trim();
    if (eventSession && eventSession !== sessionID) return;
    switch (ev.type) {
      case "session.text.delta":
        if (props.delta) {
          fullText += props.delta;
          onChunk?.(props.delta);
        }
        break;
      case "session.text.ended":
        // 全文权威，防 delta 丢失；但不再 onChunk，避免重复渲染。
        if (props.text) fullText = props.text;
        break;
      case "session.error":
        throw new Error(`superwagie session error: ${props.error || ""}`);
      case "session.idle":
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
  const base = baseURL(cfg.port || DEFAULT_PORT);
  const headers = authHeaders(cfg.token || "");

  await ensureServer(base, headers, cfg, opts.signal);

  const directory = (cfg.dir || opts.cwd || "").trim();
  const createBody: Record<string, unknown> = {};
  if (directory) createBody.location = { directory };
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
  const sessionID = (created.id || "").trim();
  if (!sessionID) throw new Error("superwagie create session: empty id");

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
    throw new Error(`superwagie prompt -> HTTP ${promptResp.status}: ${await promptResp.text()}`);
  }

  const text = (await collectStream(eventResp, sessionID, opts.onChunk, opts.signal)).trim();
  if (!text) throw new Error("superwagie returned no text");
  return text;
}
