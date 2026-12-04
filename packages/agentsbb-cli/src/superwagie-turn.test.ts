import { createServer, type Server } from "node:http";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { runSuperWagieTurn } from "./superwagie-turn.js";
import { encodeSuperWagieModel } from "./superwagie-client.js";

type RequestLog = { method: string; url: string; body: string };

function startFakeSuperWagie(opts: {
  chunkText?: string;
  extraSessionEvent?: boolean;
  wrapSessionResponse?: boolean;
}): Promise<{ server: Server; port: number; log: RequestLog[] }> {
  const log: RequestLog[] = [];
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
        res.writeHead(200, { "Content-Type": "application/json" });
        // 犇马桌面端把 opencode 响应包了一层 {data:{id}}，两种形状都要认。
        res.end(JSON.stringify(opts.wrapSessionResponse ? { data: { id: "sess-1" } } : { id: "sess-1" }));
        return;
      }
      if (req.url && req.url.startsWith("/api/event")) {
        res.writeHead(200, { "Content-Type": "text/event-stream" });
        // 先发一条别的 session 的事件，验证被过滤掉。
        if (opts.extraSessionEvent) {
          res.write(`data: ${JSON.stringify({ type: "session.text.delta", properties: { sessionID: "other", delta: "LEAK" } })}\n\n`);
        }
        res.write(`data: ${JSON.stringify({ type: "session.text.delta", properties: { sessionID: "sess-1", delta: "你好" } })}\n\n`);
        res.write(`data: ${JSON.stringify({ type: "session.text.delta", properties: { sessionID: "sess-1", delta: "世界" } })}\n\n`);
        setTimeout(() => {
          res.write(`data: ${JSON.stringify({ type: "session.text.ended", properties: { sessionID: "sess-1", text: "你好世界" } })}\n\n`);
          res.write(`data: ${JSON.stringify({ type: "session.idle", properties: { sessionID: "sess-1" } })}\n\n`);
          res.end();
        }, 50);
        return;
      }
      if (req.url && req.url.startsWith("/api/session/") && req.method === "POST") {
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
  let server: Server | undefined;

  afterEach(() => {
    if (server) server.close();
    server = undefined;
    if (prevPort === undefined) delete process.env.SUPERWAGIE_PORT;
    else process.env.SUPERWAGIE_PORT = prevPort;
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

  it("honors an aborted signal", async () => {
    const fake = await startFakeSuperWagie({});
    server = fake.server;
    process.env.SUPERWAGIE_PORT = String(fake.port);
    const controller = new AbortController();
    controller.abort();
    await expect(runSuperWagieTurn({ prompt: "hi", signal: controller.signal })).rejects.toThrow(/aborted/);
  });
});
