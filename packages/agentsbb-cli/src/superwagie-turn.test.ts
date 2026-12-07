import { createServer, type Server } from "node:http";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { runSuperWagieTurn } from "./superwagie-turn.js";
import { encodeSuperWagieModel } from "./superwagie-client.js";

type RequestLog = { method: string; url: string; body: string };

function startFakeSuperWagie(opts: {
  chunkText?: string;
  extraSessionEvent?: boolean;
  wrapSessionResponse?: boolean;
  /** 按创建顺序返回的 session id（默认恒为 sess-1）。 */
  sessionIds?: string[];
  /** 让 prompt 返回 404 session not found，验证自愈信号。 */
  prompt404?: boolean;
  /** data=犇马 2.7.165 的事件结构（字段在 data 下 + execution.succeeded 结束）。 */
  eventShape?: "properties" | "data";
  /** 发一段思考流（reasoning.delta + reasoning.ended）。 */
  withReasoning?: boolean;
}): Promise<{ server: Server; port: number; log: RequestLog[] }> {
  const log: RequestLog[] = [];
  const sessionIds = opts.sessionIds || ["sess-1"];
  let sessionIdx = 0;
  let currentSid = sessionIds[0];
  const server = createServer((req, res) => {
    let body = "";
    req.on("data", (c) => { body += c; });
    req.on("end", () => {
      log.push({ method: req.method || "", url: req.url || "", body });
      if (req.url === "/health") {
        res.writeHead(200, { "Content-Type": "text/plain" });
        res.end("ok");
        return;
      }
      if (req.url === "/api/session" && req.method === "POST") {
        currentSid = sessionIds[Math.min(sessionIdx, sessionIds.length - 1)];
        sessionIdx += 1;
        res.writeHead(200, { "Content-Type": "application/json" });
        // 犇马桌面端把 opencode 响应包了一层 {data:{id}}，两种形状都要认。
        res.end(JSON.stringify(opts.wrapSessionResponse ? { data: { id: currentSid } } : { id: currentSid }));
        return;
      }
      if (req.url && req.url.startsWith("/api/event")) {
        res.writeHead(200, { "Content-Type": "text/event-stream" });
        const isData = opts.eventShape === "data";
        const field = (obj: Record<string, unknown>) => isData ? { data: obj } : { properties: obj };
        // 先发一条别的 session 的事件，验证被过滤掉。
        if (opts.extraSessionEvent) {
          res.write(`data: ${JSON.stringify({ type: "session.text.delta", ...field({ sessionID: "other", delta: "LEAK" }) })}\n\n`);
        }
        if (opts.withReasoning) {
          res.write(`data: ${JSON.stringify({ type: "session.reasoning.delta", ...field({ sessionID: currentSid, delta: "让我想想" }) })}\n\n`);
          res.write(`data: ${JSON.stringify({ type: "session.reasoning.delta", ...field({ sessionID: currentSid, delta: "怎么回" }) })}\n\n`);
        }
        res.write(`data: ${JSON.stringify({ type: "session.text.delta", ...field({ sessionID: currentSid, delta: "你好" }) })}\n\n`);
        res.write(`data: ${JSON.stringify({ type: "session.text.delta", ...field({ sessionID: currentSid, delta: "世界" }) })}\n\n`);
        setTimeout(() => {
          if (opts.withReasoning) {
            res.write(`data: ${JSON.stringify({ type: "session.reasoning.ended", ...field({ sessionID: currentSid, text: "让我想想怎么回" }) })}\n\n`);
          }
          res.write(`data: ${JSON.stringify({ type: "session.text.ended", ...field({ sessionID: currentSid, text: "你好世界" }) })}\n\n`);
          // 犇马 2.7.165 用 execution.succeeded 替代旧版 session.idle 作为回合结束信号。
          if (isData) res.write(`data: ${JSON.stringify({ type: "session.execution.succeeded", data: { sessionID: currentSid } })}\n\n`);
          else res.write(`data: ${JSON.stringify({ type: "session.idle", properties: { sessionID: currentSid } })}\n\n`);
          res.end();
        }, 50);
        return;
      }
      if (req.url && req.url.startsWith("/api/session/") && req.method === "POST") {
        if (opts.prompt404) {
          res.writeHead(404, { "Content-Type": "application/json" });
          res.end(JSON.stringify({ code: 404, message: "session not found" }));
          return;
        }
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end("{}");
        return;
      }
      res.writeHead(404);
      res.end();
    });
  });
  return new Promise((resolve) => {
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      const port = typeof addr === "object" && addr ? addr.port : 0;
      resolve({ server, port, log });
    });
  });
}

describe("runSuperWagieTurn", () => {
  const prevPort = process.env.SUPERWAGIE_PORT;
  const prevHome = process.env.AGENTSBB_HOME;
  let server: Server | undefined;
  let testHome: string;

  beforeEach(() => {
    // 会话-模型绑定写到 stateHome，测试隔离到临时目录，绝不碰本机 ~/.agentsbb。
    testHome = mkdtempSync(join(tmpdir(), "sw-session-test-"));
    process.env.AGENTSBB_HOME = testHome;
  });

  afterEach(() => {
    if (server) server.close();
    server = undefined;
    if (prevPort === undefined) delete process.env.SUPERWAGIE_PORT;
    else process.env.SUPERWAGIE_PORT = prevPort;
    if (prevHome === undefined) delete process.env.AGENTSBB_HOME;
    else process.env.AGENTSBB_HOME = prevHome;
    try { rmSync(testHome, { recursive: true, force: true }); } catch { /* ignore */ }
  });

  it("drives the HTTP protocol and returns the full text", async () => {
    const fake = await startFakeSuperWagie({});
    server = fake.server;
    process.env.SUPERWAGIE_PORT = String(fake.port);
    const chunks: string[] = [];
    const text = await runSuperWagieTurn({
      prompt: "讲个笑话",
      onChunk: (c) => chunks.push(c),
    });
    expect(text).toBe("你好世界");
    expect(chunks.join("")).toBe("你好世界");
    const promptLog = fake.log.find((l) => l.url.includes("/prompt"));
    expect(promptLog).toBeDefined();
    expect(JSON.parse(promptLog!.body).text).toBe("讲个笑话");
  });

  it("accepts the desktop {data:{id}} session response shape", async () => {
    const fake = await startFakeSuperWagie({ wrapSessionResponse: true });
    server = fake.server;
    process.env.SUPERWAGIE_PORT = String(fake.port);
    await expect(runSuperWagieTurn({ prompt: "hi" })).resolves.toBe("你好世界");
  });

  it("injects the selected model into POST /api/session only", async () => {
    const fake = await startFakeSuperWagie({});
    server = fake.server;
    process.env.SUPERWAGIE_PORT = String(fake.port);
    const route = `wb-proxy/${encodeSuperWagieModel("glm-5.3-flash · WorkBuddy-cn")}`;
    await runSuperWagieTurn({ prompt: "hi", model: route });
    const createLog = fake.log.find((l) => l.url === "/api/session" && l.method === "POST");
    expect(createLog).toBeDefined();
    expect(JSON.parse(createLog!.body).model).toEqual({
      providerID: "wb-proxy",
      id: "glm-5.3-flash · WorkBuddy-cn",
    });
    // prompt 请求不带 model（只在建会话时指定一次）。
    const promptLog = fake.log.find((l) => l.url.includes("/prompt"));
    expect(JSON.parse(promptLog!.body).model).toBeUndefined();
  });

  it("ignores events from other sessions", async () => {
    const fake = await startFakeSuperWagie({ extraSessionEvent: true });
    server = fake.server;
    process.env.SUPERWAGIE_PORT = String(fake.port);
    const chunks: string[] = [];
    const text = await runSuperWagieTurn({ prompt: "hi", onChunk: (c) => chunks.push(c) });
    expect(text).toBe("你好世界");
    expect(chunks.join("")).not.toContain("LEAK");
  });

  it("parses Benma 2.7.165 data-shaped events and execution.succeeded end signal", async () => {
    // 回归：犇马 2.7.165 把事件字段从 properties 改到 data，且不再发 session.idle，
    // 改发 session.execution.succeeded。旧解析器读不到 delta，会一直等 idle 到超时。
    const fake = await startFakeSuperWagie({ eventShape: "data" });
    server = fake.server;
    process.env.SUPERWAGIE_PORT = String(fake.port);
    const chunks: string[] = [];
    const text = await runSuperWagieTurn({ prompt: "hi", onChunk: (c) => chunks.push(c) });
    expect(text).toBe("你好世界");
    expect(chunks.join("")).toBe("你好世界");
  });

  it("streams reasoning deltas to onReasoningChunk", async () => {
    // 回归：犇马 GUI 显示「思考」块，但虾说此前只拿到正文 —— collectStream
    // 没处理 session.reasoning.delta，onReasoningChunk 也没在 superwagie 分支透传。
    const fake = await startFakeSuperWagie({ eventShape: "data", withReasoning: true });
    server = fake.server;
    process.env.SUPERWAGIE_PORT = String(fake.port);
    const reasoning: string[] = [];
    const text = await runSuperWagieTurn({
      prompt: "hi",
      onReasoningChunk: (c) => reasoning.push(c),
    });
    expect(text).toBe("你好世界");
    expect(reasoning.join("")).toBe("让我想想怎么回");
  });

  it("honors an aborted signal", async () => {
    const fake = await startFakeSuperWagie({});
    server = fake.server;
    process.env.SUPERWAGIE_PORT = String(fake.port);
    const controller = new AbortController();
    controller.abort();
    await expect(runSuperWagieTurn({ prompt: "hi", signal: controller.signal })).rejects.toThrow(/aborted/);
  });

  // ── 会话复用（修「每个消息都是一个新会话」）──────────────────────────────

  it("reuses the same session across turns when the model is unchanged", async () => {
    const fake = await startFakeSuperWagie({});
    server = fake.server;
    process.env.SUPERWAGIE_PORT = String(fake.port);
    const key = "cm-private-user-1";
    const seenIds: string[] = [];
    const onSessionId = (id: string) => { seenIds.push(id); };

    await runSuperWagieTurn({ prompt: "第一句", sessionKey: key, onSessionId });
    const resume = seenIds[0];
    expect(resume).toBe("sess-1");

    const text = await runSuperWagieTurn({
      prompt: "第二句",
      sessionKey: key,
      resumeSessionId: resume,
      onSessionId,
    });
    expect(text).toBe("你好世界");
    // 第二轮不再新建 session（关键的回归断言）。
    expect(fake.log.filter((l) => l.url === "/api/session" && l.method === "POST")).toHaveLength(1);
    expect(seenIds).toEqual(["sess-1"]);
    // 第二轮 prompt 打在同一个 session id 上。
    const prompts = fake.log.filter((l) => l.url.includes("/prompt"));
    expect(prompts).toHaveLength(2);
    expect(prompts[1]!.url).toContain(encodeURIComponent(resume));
  });

  it("opens a new session when the model changes", async () => {
    const fake = await startFakeSuperWagie({ sessionIds: ["sess-1", "sess-2"] });
    server = fake.server;
    process.env.SUPERWAGIE_PORT = String(fake.port);
    const key = "cm-private-user-2";
    const seenIds: string[] = [];
    const shared = { sessionKey: key, onSessionId: (id: string) => { seenIds.push(id); } };

    await runSuperWagieTurn({ prompt: "第一句", model: "wb-proxy/model-a", ...shared });
    await runSuperWagieTurn({
      prompt: "第二句",
      model: "wb-proxy/model-b",
      resumeSessionId: seenIds[0],
      ...shared,
    });
    expect(fake.log.filter((l) => l.url === "/api/session" && l.method === "POST")).toHaveLength(2);
    expect(seenIds).toEqual(["sess-1", "sess-2"]);
  });

  it("surfaces a stale session as not-found so the framework can self-heal", async () => {
    const fake = await startFakeSuperWagie({ prompt404: true });
    server = fake.server;
    process.env.SUPERWAGIE_PORT = String(fake.port);
    await expect(runSuperWagieTurn({
      prompt: "hi",
      sessionKey: "cm-private-user-3",
      resumeSessionId: "sess-dead",
    })).rejects.toThrow(/session not found/);
  });
});
