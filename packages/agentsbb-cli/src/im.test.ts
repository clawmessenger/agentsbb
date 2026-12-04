// @vitest-environment node
import { mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, expect, it, vi } from "vitest";

// WEB-079：图片下载在单测里替换为可控桩，避免真实网络请求。
vi.mock("./image-input.js", () => ({
  downloadImages: vi.fn(async (urls: string[], names: string[]) =>
    urls.map((url, i) => ({ url, name: names[i] || "", path: `/tmp/agentsbb-inbox-images/mock-${i}.png` }))),
  buildImagePrompt: vi.fn((images: Array<{ path: string; name: string }>) => images.length
    ? `【用户随消息发送的图片 · 系统注入】\n1. ${images[0].path}${images[0].name ? `（${images[0].name}）` : ""}`
    : ""),
}));
import { ARGV_PROMPT_MAX_CHARS } from "./agents.js";
import type { ActivityStep } from "./agent-activity.js";
import { isOpsTurn, MessageDispatcher, planReadReceipt, resolveTurnVenue, shouldAbortStalledTurn, turnNeedsHeartbeat, turnSessionKey } from "./im.js";
import type { PermissionSnapshot } from "./agent-permissions.js";
import { createAnsweredTurnStore } from "./answered-turns.js";
import { TurnIncompleteError } from "./turn-error.js";
import { MemoryUserModelStore } from "./user-models.js";

function makeDeps() {
  const sent: Array<{ to: string; objectName: string; content: string }> = [];
  return {
    sent,
    send: async (to: string, objectName: string, content: string) => {
      sent.push({ to, objectName, content });
    },
  };
}

describe("MessageDispatcher single chat", () => {
  it("observes group/chatroom broadcast RC:TxtMsg without replying (relay arbitrates)", async () => {
    for (const conversationType of [3, 4]) {
      const deps = makeDeps();
      const dispatcher = new MessageDispatcher({ send: deps.send });
      await dispatcher.handle({
        objectName: "RC:TxtMsg",
        fromUserId: "user-1",
        toUserId: "node-a",
        targetId: "room-1",
        conversationType,
        content: JSON.stringify({ content: "大家好" }),
      }, { runTurn: async () => {
        throw new Error("group broadcast must not run the agent");
      } });
      expect(deps.sent.length).toBe(0);
    }
  });

  it("observes RC:TxtMsg with unknown/missing conversationType (fail-closed: never answer privately)", async () => {
    for (const conversationType of [0, undefined, "3"] as Array<number | undefined | string>) {
      const deps = makeDeps();
      const dispatcher = new MessageDispatcher({ send: deps.send });
      await dispatcher.handle({
        objectName: "RC:TxtMsg",
        fromUserId: "user-1",
        toUserId: "node-a",
        targetId: "room-1",
        conversationType: conversationType as number,
        content: JSON.stringify({ content: "大家好" }),
      }, { runTurn: async () => {
        throw new Error("unknown conversation type must not run the agent");
      } });
      expect(deps.sent.length).toBe(0);
    }
  });

  it("replies to private RC:TxtMsg with conversationType=1", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle({
      objectName: "RC:TxtMsg",
      fromUserId: "user-1",
      toUserId: "node-a",
      targetId: "node-a",
      conversationType: 1,
      content: JSON.stringify({ content: "你好" }),
    }, { runTurn: async (prompt) => `echo:${prompt}` });
    expect(deps.sent.length).toBe(1);
    expect(deps.sent[0].objectName).toBe("RC:TxtMsg");
  });

  it("WEB-079: 私聊图文同发时，图片说明与用户原话一起进入 agent prompt", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    const seen: string[] = [];
    await dispatcher.handle({
      objectName: "RC:TxtMsg",
      fromUserId: "user-1",
      toUserId: "node-a",
      targetId: "node-a",
      conversationType: 1,
      content: JSON.stringify({
        content: "这个图片渲染了什么",
        imageUrl: "https://cdn.test/render.png",
        imageUrls: ["https://cdn.test/render.png"],
        imageNames: ["render.png"],
      }),
    }, { runTurn: async (prompt) => { seen.push(prompt); return "ok"; } });
    expect(seen.length).toBe(1);
    // 图片注入在前、用户原话在后，两者在同一轮 prompt 里。
    expect(seen[0]).toContain("【用户随消息发送的图片 · 系统注入】");
    expect(seen[0]).toContain("mock-0.png");
    expect(seen[0]).toContain("这个图片渲染了什么");
  });

  it("replies to RC:TxtMsg with agent output as RC:TxtMsg", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(
      {
        objectName: "RC:TxtMsg",
        fromUserId: "user_1",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({ content: "hi agent" }),
      },
      { runTurn: async (prompt) => `echo:${prompt}` },
    );
    expect(deps.sent).toHaveLength(1);
    expect(deps.sent[0].objectName).toBe("RC:TxtMsg");
    expect(deps.sent[0].to).toBe("user_1");
    const parsed = JSON.parse(deps.sent[0].content);
    expect(parsed.content).toContain("echo:hi agent");
  });

  // 收敛成一个共享 ops 账号后，同机所有智能体的运维入口都指向它 —— 本轮该动
  // 谁只能靠派发前注入的抬头（见 ops-scope.ts）。注入点必须在 im 的私聊文本
  // 分支上，否则模型看到的就是一句没有对象的「帮我重启一下」。
  it("injects the ops turn scope header into the private prompt", async () => {
    const deps = makeDeps();
    const seen: string[] = [];
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      scopeOpsTurnText: (text) => `【运维对象】qwen\n\n${text}`,
    });
    await dispatcher.handle(
      {
        objectName: "RC:TxtMsg",
        fromUserId: "user_1",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({ content: "帮我重启一下" }),
      },
      { runTurn: async (prompt) => { seen.push(prompt); return "ok"; } },
    );
    expect(seen).toHaveLength(1);
    expect(seen[0]).toBe("【运维对象】qwen\n\n帮我重启一下");
    // 用户自己看到的气泡仍是原话，抬头不会漏到聊天记录里。
    const parsed = JSON.parse(deps.sent[0].content);
    expect(parsed.content).toBe("ok");
  });

  it("passes the entry agent (content.opsAgent) to the ops scope hook", async () => {
    // C 端从「opencode - 运维」面板发消息时带上 opsAgent：同机所有运维入口
    // 共用一个 ops 账号，融云对端丢掉的入口信息只能靠这个消息字段补回来。
    const deps = makeDeps();
    const seen: Array<{ text: string; entry?: string }> = [];
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      scopeOpsTurnText: (text, entryAgent) => {
        seen.push({ text, entry: entryAgent });
        return `【运维对象】${entryAgent ?? "未指定"}\n\n${text}`;
      },
    });
    await dispatcher.handle(
      {
        objectName: "RC:TxtMsg",
        fromUserId: "user_1",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({ content: "获取版本号", opsAgent: "opencode" }),
      },
      { runTurn: async () => "ok" },
    );
    expect(seen).toEqual([{ text: "获取版本号", entry: "opencode" }]);
  });

  it("ignores a non-string opsAgent instead of failing the turn", async () => {
    const deps = makeDeps();
    const seen: Array<string | undefined> = [];
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      scopeOpsTurnText: (text, entryAgent) => { seen.push(entryAgent); return text; },
    });
    await dispatcher.handle(
      {
        objectName: "RC:TxtMsg",
        fromUserId: "user_1",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({ content: "获取版本号", opsAgent: 123 }),
      },
      { runTurn: async () => "ok" },
    );
    expect(seen).toEqual([undefined]);
  });

  it("leaves the prompt untouched when no ops scope hook is wired", async () => {
    const deps = makeDeps();
    const seen: string[] = [];
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(
      {
        objectName: "RC:TxtMsg",
        fromUserId: "user_1",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({ content: "普通提问" }),
      },
      { runTurn: async (prompt) => { seen.push(prompt); return "ok"; } },
    );
    expect(seen[0]).toBe("普通提问");
  });

  it("does not reply when agent turn fails (logs only)", async () => {    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(
      {
        objectName: "RC:TxtMsg",
        fromUserId: "user_1",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({ content: "q" }),
      },
      { runTurn: async () => { throw new Error("boom"); } },
    );
    expect(deps.sent).toHaveLength(0);
  });
});

// 私聊闸门拒绝占位回执（2026-11-04 事故修复①）：拒绝不能静默 ——
// no-agent-entry / denied-stranger 必须回一条占位私聊，让发送方 UI 立刻落定；
// 同一发送者 60s 内只回一条（融云离线重放防刷屏）；发送失败只记日志。
describe("private gate reject notice", () => {
  const snapshotWith = (agents: PermissionSnapshot["agents"]): PermissionSnapshot => ({
    ownerUserId: "owner_1",
    ownerUserIdPresent: true,
    agents,
    updatedAt: Date.now(),
  });

  const inbound = (fromUserId: string): Parameters<MessageDispatcher["handle"]>[0] => ({
    objectName: "RC:TxtMsg",
    fromUserId,
    toUserId: "rc_node_x",
    targetId: "rc_node_x",
    conversationType: 1,
    content: JSON.stringify({ content: "你好" }),
  });

  // 快照里只有「别的节点」（agent 名也不能撞上本进程的 agentName，否则
  // findPermissionEntry 的 agent 名兜底会命中它、按 unrestricted 放行）。
  const noAgentEntrySnapshot = snapshotWith([
    { agent: "other_agent", nodeId: "node_other", allowPrivate: true, behaviorPrompt: "", version: 1 },
  ]);
  const deniedStrangerSnapshot = snapshotWith([
    { agent: "kimi", nodeId: "node_x", allowPrivate: false, behaviorPrompt: "", version: 1 },
  ]);

  it("no-agent-entry: replies one placeholder notice and never runs the agent", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      agentName: "kimi",
      permissionNodeId: "node_x",
      permissionSnapshot: () => noAgentEntrySnapshot,
    });
    await dispatcher.handle(inbound("user_9"), {
      runTurn: async () => { throw new Error("must not run"); },
    });
    expect(deps.sent).toHaveLength(1);
    expect(deps.sent[0].to).toBe("user_9");
    expect(deps.sent[0].objectName).toBe("RC:TxtMsg");
    const parsed = JSON.parse(deps.sent[0].content) as { content: string };
    expect(parsed.content).toContain("kimi");
    expect(parsed.content).toContain("无法响应");
    expect(parsed.content).toContain("管理后台");
  });

  it("denied-stranger: placeholder says private chat is not open", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      agentName: "kimi",
      permissionNodeId: "node_x",
      permissionSnapshot: () => deniedStrangerSnapshot,
    });
    await dispatcher.handle(inbound("stranger_1"), {
      runTurn: async () => { throw new Error("must not run"); },
    });
    expect(deps.sent).toHaveLength(1);
    const parsed = JSON.parse(deps.sent[0].content) as { content: string };
    expect(parsed.content).toContain("未开放");
  });

  it("throttles: a burst from the same sender gets exactly one notice", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      agentName: "kimi",
      permissionNodeId: "node_x",
      permissionSnapshot: () => noAgentEntrySnapshot,
    });
    for (let i = 0; i < 5; i += 1) {
      await dispatcher.handle(inbound("user_burst"), {
        runTurn: async () => { throw new Error("must not run"); },
      });
    }
    expect(deps.sent).toHaveLength(1);
  });

  it("different senders each get their own notice (throttle is per-sender)", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      agentName: "kimi",
      permissionNodeId: "node_x",
      permissionSnapshot: () => noAgentEntrySnapshot,
    });
    await dispatcher.handle(inbound("user_a"), { runTurn: async () => "x" });
    await dispatcher.handle(inbound("user_b"), { runTurn: async () => "x" });
    expect(deps.sent).toHaveLength(2);
    expect(deps.sent[0].to).toBe("user_a");
    expect(deps.sent[1].to).toBe("user_b");
  });

  it("throttle window expires: a later rejection gets a fresh notice", async () => {
    vi.useFakeTimers();
    try {
      const deps = makeDeps();
      const dispatcher = new MessageDispatcher({
        send: deps.send,
        agentName: "kimi",
        permissionNodeId: "node_x",
        permissionSnapshot: () => noAgentEntrySnapshot,
      });
      const turns = { runTurn: async () => { throw new Error("must not run"); } };
      await dispatcher.handle(inbound("user_later"), turns);
      expect(deps.sent).toHaveLength(1);
      vi.advanceTimersByTime(61_000);
      await dispatcher.handle(inbound("user_later"), turns);
      expect(deps.sent).toHaveLength(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it("a send failure never breaks the message loop (logged only)", async () => {
    const deps = makeDeps();
    let calls = 0;
    const dispatcher = new MessageDispatcher({
      send: async () => {
        calls += 1;
        throw new Error("rate limited 20604");
      },
      agentName: "kimi",
      permissionNodeId: "node_x",
      permissionSnapshot: () => noAgentEntrySnapshot,
    });
    // handle() 本身必须 resolve —— 回执失败只是记日志，绝不能往上抛。
    await expect(dispatcher.handle(inbound("user_fail"), {
      runTurn: async () => { throw new Error("must not run"); },
    })).resolves.toBeUndefined();
    expect(calls).toBe(1);
  });

  it("fail-open branches (no-snapshot / unclaimed) still run the agent, no notice", async () => {
    // no-snapshot：快照整份缺失 → 放行（旧行为不变，占位只属于拒绝分支）。
    const depsA = makeDeps();
    const dispatcherA = new MessageDispatcher({
      send: depsA.send,
      agentName: "kimi",
      permissionNodeId: "node_x",
      permissionSnapshot: () => null,
    });
    await dispatcherA.handle(inbound("user_ok"), { runTurn: async () => "answer" });
    expect(depsA.sent.some((f) => f.content.includes("无法响应"))).toBe(false);

    // unclaimed-fail-open：allowPrivate=false 但没有主人 → 放行。
    const depsB = makeDeps();
    const dispatcherB = new MessageDispatcher({
      send: depsB.send,
      agentName: "kimi",
      permissionNodeId: "node_x",
      permissionSnapshot: () => ({
        ownerUserId: "",
        ownerUserIdPresent: true,
        agents: [{ agent: "kimi", nodeId: "node_x", allowPrivate: false, behaviorPrompt: "", version: 1 }],
        updatedAt: Date.now(),
      }),
    });
    await dispatcherB.handle(inbound("user_ok2"), { runTurn: async () => "answer" });
    expect(depsB.sent.some((f) => f.content.includes("无法响应"))).toBe(false);
  });
});

// 私聊轮次超时兜底（2026-11-04 事故修复③）：群聊有服务端
// relayTurnTimeoutFloor=600s + relayTurnFailedNote 占位，私聊完全由设备端执行 ——
// 超时后必须回「（{agent} 本轮响应超时，请重试）」占位，否则发送方 UI 永远转圈。
describe("private turn timeout fallback", () => {
  const inbound = (fromUserId: string): Parameters<MessageDispatcher["handle"]>[0] => ({
    objectName: "RC:TxtMsg",
    fromUserId,
    toUserId: "rc_node_x",
    targetId: "rc_node_x",
    conversationType: 1,
    content: JSON.stringify({ content: "慢问题" }),
  });

  it("a turn_timeout failure (degraded path) sends the placeholder text to the sender", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send, agentName: "kimi" });
    await dispatcher.handle(inbound("user_slow"), {
      runTurn: async () => { throw new Error("agent turn timeout after 300000ms"); },
    });
    const notice = deps.sent.find((f) => f.objectName === "RC:TxtMsg");
    expect(notice).toBeDefined();
    expect(notice!.to).toBe("user_slow");
    const parsed = JSON.parse(notice!.content) as { content: string };
    expect(parsed.content).toBe("（kimi 本轮响应超时，请重试）");
  });

  it("other failures (quota/auth) do NOT get the timeout placeholder", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send, agentName: "kimi" });
    await dispatcher.handle(inbound("user_q"), {
      runTurn: async () => { throw new Error("HTTP 429: quota exceeded"); },
    });
    expect(deps.sent.some((f) => f.content.includes("响应超时"))).toBe(false);
  });

  it("the 600s guard fires when the inner timeout never does: failed frame + placeholder + abort", async () => {
    vi.useFakeTimers();
    try {
      const sent: Array<{ to: string; objectName: string; content: string }> = [];
      const streams: string[] = [];
      const deps = {
        send: async (to: string, objectName: string, content: string) => {
          sent.push({ to, objectName, content });
        },
        sendStream: async (_c: 1 | 3 | 4, _id: string, _o: string, content: string) => {
          streams.push(content);
        },
        agentName: "kimi",
      };
      const dispatcher = new MessageDispatcher(deps);
      let aborted = false;
      // runTurnStreamed 永不结束（模拟 opencode serve 悬挂、abort 才肯退）。
      const pending = dispatcher.handle(inbound("user_hang"), {
        runTurn: async () => "unused",
        runTurnStreamed: (_p, _m, _d, signal) =>
          new Promise<string>((_resolve, reject) => {
            signal?.addEventListener("abort", () => {
              aborted = true;
              reject(new Error("agent turn aborted"));
            }, { once: true });
          }),
      });
      // 处理帧（processing）先发出去；然后快进 600s：兜底墙钟必须到点。
      await vi.advanceTimersByTimeAsync(50);
      await vi.advanceTimersByTimeAsync(600_000);
      await pending;
      // 占位发送是 fire-and-forget（不阻塞收尾），刷一轮微任务再断言。
      await vi.advanceTimersByTimeAsync(10);
      expect(aborted).toBe(true);
      // failed 终帧（error_code=turn_timeout）。
      const failedFrame = streams.find((c) => c.includes("\"failed\"") && c.includes("turn_timeout"));
      expect(failedFrame).toBeDefined();
      // 文本占位。
      const notice = sent.find((f) => f.objectName === "RC:TxtMsg");
      expect(notice).toBeDefined();
      const parsed = JSON.parse(notice!.content) as { content: string };
      expect(parsed.content).toBe("（kimi 本轮响应超时，请重试）");
    } finally {
      vi.useRealTimers();
    }
  });

  it("WEB-039: an ops turn never times out even after 20 silent minutes", async () => {
    vi.useFakeTimers();
    try {
      const sent: Array<{ to: string; objectName: string; content: string }> = [];
      const streams: string[] = [];
      const dispatcher = new MessageDispatcher({
        send: async (to, objectName, content) => { sent.push({ to, objectName, content }); },
        sendStream: async (_c, _id, _o, content) => { streams.push(content); },
        agentName: "opencode",
      });
      let aborted = false;
      // 运维轮全程沉默（查版本/翻配置的长命令，activity=0），模拟悬挂。
      const pending = dispatcher.handle(
        {
          ...inbound("user_ops"),
          content: JSON.stringify({ content: "查 codex 版本", opsAgent: "codex" }),
        },
        {
          runTurn: async () => "unused",
          runTurnStreamed: (_p, _m, _d, signal) =>
            new Promise<string>((_resolve, reject) => {
              signal?.addEventListener("abort", () => {
                aborted = true;
                reject(new Error("agent turn aborted"));
              }, { once: true });
            }),
        },
      );
      await vi.advanceTimersByTimeAsync(50);
      await vi.advanceTimersByTimeAsync(1_200_000);
      await vi.advanceTimersByTimeAsync(10);
      expect(aborted).toBe(false);
      expect(streams.some((c) => c.includes("\"failed\"") && c.includes("turn_timeout"))).toBe(false);
      expect(sent.some((f) => f.objectName === "RC:TxtMsg" && f.content.includes("响应超时"))).toBe(false);
      // 轮次仍在跑是预期结果：运维长命令只能由用户「停止」或服务端取消收尾。
      void pending;
    } finally {
      vi.useRealTimers();
    }
  });

  it("guard never fires for non-private venues (no placeholder in group turns)", async () => {
    vi.useFakeTimers();
    try {
      const sent: Array<{ to: string; objectName: string; content: string }> = [];
      const streams: string[] = [];
      const dispatcher = new MessageDispatcher({
        send: async (to, objectName, content) => { sent.push({ to, objectName, content }); },
        sendStream: async (_c, _id, _o, content) => { streams.push(content); },
        agentName: "kimi",
      });
      // your_turn 群聊轮次（conversation_type=3），agent 悬挂 —— 兜底墙钟不该存在，
      // 轮次由 runAgentTurn 的 timeoutMs（测试外）与服务端超时负责。
      const pending = dispatcher.handle(
        {
          objectName: "command",
          fromUserId: "server_node",
          toUserId: "rc_node_x",
          targetId: "rc_node_x",
          conversationType: 1,
          content: JSON.stringify({
            service: "discussion",
            action: "your_turn",
            request_id: "req-g-1",
            params: { conversation_type: 3, chatroom_id: "group_1", requester_id: "user_g", role_prompt: "[group chat] x：用户刚在群里发言，请直接回应用户。" },
          }),
        },
        {
          runTurn: async () => "unused",
          runTurnStreamed: () => new Promise<string>(() => {}),
        },
      );
      await vi.advanceTimersByTimeAsync(50);
      await vi.advanceTimersByTimeAsync(700_000);
      // 悬挂的 promise 永不结束 —— pending 仍 pending 是预期；只要没有占位即可。
      const notice = sent.find((f) => f.objectName === "RC:TxtMsg" && f.content.includes("响应超时"));
      expect(notice).toBeUndefined();
      void pending;
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("MessageDispatcher html cards", () => {
  const REPLY_WITH_HTML = [
    "这是页面：",
    "",
    "```html",
    "<h1>v1</h1>",
    "```",
  ].join("\n");

  function txtMsg(content: string): Parameters<MessageDispatcher["handle"]>[0] {
    return {
      objectName: "RC:TxtMsg",
      fromUserId: "user_1",
      toUserId: "rc_node_x",
      targetId: "rc_node_x",
      conversationType: 1,
      content,
    };
  }

  function cardAction(cardId: string | undefined, payload: Record<string, unknown>): Parameters<MessageDispatcher["handle"]>[0] {
    return {
      objectName: "card_action",
      fromUserId: "user_1",
      toUserId: "rc_node_x",
      targetId: "rc_node_x",
      conversationType: 1,
      content: JSON.stringify({
        msg_type: "card_action",
        cardId,
        buttonId: "revise",
        action: { type: "custom", kind: "html_revise", payload },
      }),
    };
  }

  it("sends a card_message when the agent reply contains an ```html fence", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(txtMsg(JSON.stringify({ content: "做个页面" })), {
      runTurn: async () => REPLY_WITH_HTML,
    });
    expect(deps.sent).toHaveLength(1);
    const sent = deps.sent[0];
    expect(sent.objectName).toBe("card_message");
    expect(sent.to).toBe("user_1");
    const parsed = JSON.parse(sent.content);
    expect(parsed.msg_type).toBe("card_message");
    expect(parsed.card.id).toMatch(/^card-/);
    expect(parsed.card.sections.some((s: { kind: string }) => s.kind === "html")).toBe(true);
    const md = parsed.card.sections.find((s: { kind: string }) => s.kind === "markdown");
    expect(md.content).toContain("这是页面：");
  });

  it("replies as plain RC:TxtMsg when the reply has no html fence", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(txtMsg(JSON.stringify({ content: "你好" })), {
      runTurn: async () => "你好！有什么可以帮你？",
    });
    expect(deps.sent).toHaveLength(1);
    expect(deps.sent[0].objectName).toBe("RC:TxtMsg");
  });

  it("iterates via card_action: reruns the agent and card_update-replaces the same card", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(txtMsg(JSON.stringify({ content: "做个页面" })), {
      runTurn: async () => REPLY_WITH_HTML,
    });
    const first = JSON.parse(deps.sent[0].content);
    const cardId = first.card.id as string;

    const prompts: string[] = [];
    await dispatcher.handle(cardAction(cardId, { inputValue: "换成蓝色主题" }), {
      runTurn: async (prompt) => {
        prompts.push(prompt);
        return "```html\n<h1>v2 blue</h1>\n```";
      },
    });

    // The revise prompt embeds the previous html + the instruction.
    expect(prompts).toHaveLength(1);
    expect(prompts[0]).toContain("<h1>v1</h1>");
    expect(prompts[0]).toContain("换成蓝色主题");

    expect(deps.sent).toHaveLength(2);
    const update = deps.sent[1];
    expect(update.objectName).toBe("card_update");
    expect(update.to).toBe("user_1");
    const parsed = JSON.parse(update.content);
    expect(parsed.msg_type).toBe("card_update");
    expect(parsed.cardId).toBe(cardId);
    expect(parsed.mode).toBe("replace");
    expect(parsed.card.id).toBe(cardId);
    const html = parsed.card.sections.find((s: { kind: string }) => s.kind === "html");
    expect(html.content).toContain("<h1>v2 blue</h1>");
  });

  it("falls back to the user's latest card when cardId is unknown", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(txtMsg(JSON.stringify({ content: "做个页面" })), {
      runTurn: async () => REPLY_WITH_HTML,
    });
    await dispatcher.handle(cardAction("card-does-not-exist", { inputValue: "加个标题" }), {
      runTurn: async () => "```html\n<h1>v3</h1>\n```",
    });
    const update = deps.sent[1];
    expect(update.objectName).toBe("card_update");
    const parsed = JSON.parse(update.content);
    expect(parsed.cardId).toMatch(/^card-/);
    expect(parsed.cardId).not.toBe("card-does-not-exist");
  });

  it("ignores card_action without an instruction and other action kinds", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(txtMsg(JSON.stringify({ content: "做个页面" })), {
      runTurn: async () => REPLY_WITH_HTML,
    });
    const before = deps.sent.length;
    // Empty instruction
    await dispatcher.handle(cardAction(undefined, { inputValue: "  " }), { runTurn: async () => "x" });
    // Different action kind
    await dispatcher.handle(
      {
        objectName: "card_action",
        fromUserId: "user_1",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({
          msg_type: "card_action",
          cardId: "whatever",
          action: { type: "custom", kind: "other_kind", payload: { inputValue: "hi" } },
        }),
      },
      { runTurn: async () => "x" },
    );
    expect(deps.sent.length).toBe(before);
  });

  it("surfaces revise failures as a plain text error reply", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(txtMsg(JSON.stringify({ content: "做个页面" })), {
      runTurn: async () => REPLY_WITH_HTML,
    });
    const first = JSON.parse(deps.sent[0].content);
    await dispatcher.handle(cardAction(first.card.id, { inputValue: "再改" }), {
      runTurn: async () => { throw new Error("timeout"); },
    });
    const error = deps.sent[1];
    expect(error.objectName).toBe("RC:TxtMsg");
    const parsed = JSON.parse(error.content);
    expect(parsed.content).toContain("生成失败");
    expect(parsed.content).toContain("timeout");
  });

  it("replies as text when a revise turn returns no html fence", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(txtMsg(JSON.stringify({ content: "做个页面" })), {
      runTurn: async () => REPLY_WITH_HTML,
    });
    const first = JSON.parse(deps.sent[0].content);
    await dispatcher.handle(cardAction(first.card.id, { inputValue: "再改" }), {
      runTurn: async () => "抱歉，我无法生成 HTML。",
    });
    const reply = deps.sent[1];
    expect(reply.objectName).toBe("RC:TxtMsg");
    expect(JSON.parse(reply.content).content).toContain("抱歉");
  });

  // 长页面内嵌会撑破 agents.ts 的 argv 上限，整轮退化到 stdin（codex/opencode/
  // hermes 拒绝或挂起）→ 120s 超时 →「生成失败」。修法是落盘 + 只给路径。
  it("hands a too-long previous HTML over as a file path instead of inlining it", async () => {
    const dir = mkdtempSync(join(tmpdir(), "cm-revise-"));
    try {
      const deps = makeDeps();
      const dispatcher = new MessageDispatcher({ send: deps.send, reviseSourceDir: dir });
      const bigHtml = `<h1>v1</h1>${"x".repeat(9000)}`;
      await dispatcher.handle(txtMsg(JSON.stringify({ content: "做个页面" })), {
        runTurn: async () => `这是页面：\n\n\`\`\`html\n${bigHtml}\n\`\`\``,
      });
      const cardId = JSON.parse(deps.sent[0].content).card.id as string;

      let seenPrompt = "";
      let seenSessionKey: string | undefined;
      let fileDuringTurn = "";
      // 落盘文件名由 cardId 推出（writeReviseSource），路径可精确预期。
      const expectedPath = join(dir, `cm-revise-${cardId}.html`);
      await dispatcher.handle(cardAction(cardId, { inputValue: "换成蓝色主题" }), {
        runTurn: async (prompt, _model, sessionKey) => {
          seenPrompt = prompt;
          seenSessionKey = sessionKey;
          expect(prompt).toContain(expectedPath);
          fileDuringTurn = readFileSync(expectedPath, "utf8");
          return "```html\n<h1>v2 blue</h1>\n```";
        },
      });

      // 提示词缩回 argv 上限之内，且不再内嵌整页源码 —— 否则又落回 stdin。
      expect(seenPrompt.length).toBeLessThanOrEqual(ARGV_PROMPT_MAX_CHARS);
      expect(seenPrompt).not.toContain("x".repeat(200));
      expect(seenPrompt).toContain("换成蓝色主题");
      // revise 轮绑到该对端的私聊会话，不再落到共享的默认主会话。
      expect(seenSessionKey).toBe(turnSessionKey("private", "user_1"));
      // 文件里就是上一版 HTML，agent 读得到。
      expect(fileDuringTurn).toBe(bigHtml);
      // 用完即删。
      expect(readdirSync(dir)).toHaveLength(0);
      // 卡片照常原地替换。
      const update = JSON.parse(deps.sent[1].content);
      expect(deps.sent[1].objectName).toBe("card_update");
      expect(update.cardId).toBe(cardId);
      expect(update.card.sections.find((s: { kind: string }) => s.kind === "html").content).toContain("v2 blue");
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("keeps inlining a short previous HTML and writes no file", async () => {
    const dir = mkdtempSync(join(tmpdir(), "cm-revise-"));
    try {
      const deps = makeDeps();
      const dispatcher = new MessageDispatcher({ send: deps.send, reviseSourceDir: dir });
      await dispatcher.handle(txtMsg(JSON.stringify({ content: "做个页面" })), {
        runTurn: async () => REPLY_WITH_HTML,
      });
      const cardId = JSON.parse(deps.sent[0].content).card.id as string;

      let seenPrompt = "";
      await dispatcher.handle(cardAction(cardId, { inputValue: "加个标题" }), {
        runTurn: async (prompt) => {
          seenPrompt = prompt;
          return "```html\n<h1>v2</h1>\n```";
        },
      });

      expect(seenPrompt).toContain("<h1>v1</h1>");
      expect(readdirSync(dir)).toHaveLength(0);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("cleans the handed-off file up even when the revise turn fails", async () => {
    const dir = mkdtempSync(join(tmpdir(), "cm-revise-"));
    try {
      const deps = makeDeps();
      const dispatcher = new MessageDispatcher({ send: deps.send, reviseSourceDir: dir });
      const bigHtml = `<h1>v1</h1>${"x".repeat(9000)}`;
      await dispatcher.handle(txtMsg(JSON.stringify({ content: "做个页面" })), {
        runTurn: async () => `\`\`\`html\n${bigHtml}\n\`\`\``,
      });
      const cardId = JSON.parse(deps.sent[0].content).card.id as string;

      await dispatcher.handle(cardAction(cardId, { inputValue: "再改" }), {
        runTurn: async () => {
          expect(readdirSync(dir)).toHaveLength(1);
          throw new Error("agent turn timeout after 120000ms");
        },
      });

      const parsed = JSON.parse(deps.sent[1].content);
      expect(parsed.content).toContain("生成失败");
      expect(readdirSync(dir)).toHaveLength(0);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });
});

describe("MessageDispatcher discussion your_turn", () => {
  const CHATROOM_ID = "a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6";

  it("replies with command_result echoing request_id", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "host_node",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({
          request_id: "turn_1_1_20260929",
          service: "discussion",
          action: "your_turn",
          params: { round: 1, speaking_order: 1, role_name: "reviewer", model: "sonnet-4", chatroom_id: CHATROOM_ID },
        }),
      },
      { runTurn: async (prompt, model) => `out(${model}) ${prompt.length > 0 ? "prompt" : "noprompt"}` },
    );
    expect(deps.sent).toHaveLength(1);
    expect(deps.sent[0].objectName).toBe("command");
    expect(deps.sent[0].to).toBe(CHATROOM_ID);
    const parsed = JSON.parse(deps.sent[0].content);
    expect(parsed.request_id).toBe("turn_1_1_20260929");
    expect(parsed.msg_type).toBe("command_result");
    expect(parsed.payload.kind).toBe("text");
    expect(parsed.payload.content).toContain("out(sonnet-4)");
  });

  it("replies with error command_result when the turn throws", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "host_node",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({
          request_id: "r2",
          service: "discussion",
          action: "your_turn",
          params: { chatroom_id: CHATROOM_ID },
        }),
      },
      { runTurn: async () => { throw new Error("timeout"); } },
    );
    expect(deps.sent).toHaveLength(1);
    expect(deps.sent[0].to).toBe(CHATROOM_ID);
    const parsed = JSON.parse(deps.sent[0].content);
    expect(parsed.msg_type).toBe("command_result");
    expect(parsed.request_id).toBe("r2");
    expect(parsed.payload.kind).toBe("error");
    expect(parsed.payload.error).toBe("timeout");
  });

  it("ignores unknown commands and other objectNames", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    for (const objectName of ["RC:ImgMsg", "command"]) {
      await dispatcher.handle(
        {
          objectName,
          fromUserId: "u",
          toUserId: "rc_node_x",
          targetId: "rc_node_x",
          conversationType: 1,
          content: objectName === "command"
            ? JSON.stringify({ request_id: "r", service: "x", action: "other_action", params: {} })
            : "{}",
        },
        { runTurn: async () => "x" },
      );
    }
    expect(deps.sent).toHaveLength(0);
  });

  it("adopts the server-assembled persona for this turn", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let seenPrompt = "";
    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "host_node",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({
          request_id: "turn_1_1_persona",
          service: "discussion",
          action: "your_turn",
          params: {
            round: 1,
            speaking_order: 1,
            role_name: "架构师",
            chatroom_id: CHATROOM_ID,
            // The host sends the operator's 人设提示词 and the role's 角色人设
            // already joined by "\n\n"; the node must feed both to the agent
            // verbatim rather than picking one.
            role_prompt: "你是主持人，负责收敛分歧。\n\n你是架构师，先给结论再讲理由。",
          },
        }),
      },
      { runTurn: async (prompt) => { seenPrompt = prompt; return "ok"; } },
    );
    expect(seenPrompt).toContain("[discussion] round=1 speaking_order=1");
    expect(seenPrompt).toContain("role: 架构师");
    expect(seenPrompt).toContain("你是主持人，负责收敛分歧。");
    expect(seenPrompt).toContain("你是架构师，先给结论再讲理由。");
    expect(seenPrompt).toContain("Stay in character");
  });

  it("keeps the legacy prompt exactly when no persona is sent", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    // A coordinator older than the persona plumbing omits role_prompt
    // entirely; a hand-written one may send blanks. Both must degrade to the
    // prompt shape this node has always sent.
    for (const rolePrompt of [undefined, "", "   "]) {
      let seenPrompt = "";
      const params: Record<string, unknown> = {
        round: 1,
        speaking_order: 1,
        role_name: "reviewer",
        chatroom_id: CHATROOM_ID,
      };
      if (rolePrompt !== undefined) params.role_prompt = rolePrompt;
      await dispatcher.handle(
        {
          objectName: "command",
          fromUserId: "host_node",
          toUserId: "rc_node_x",
          targetId: "rc_node_x",
          conversationType: 1,
          content: JSON.stringify({ request_id: "r", service: "discussion", action: "your_turn", params }),
        },
        { runTurn: async (prompt) => { seenPrompt = prompt; return "ok"; } },
      );
      expect(seenPrompt.split("\n")).toEqual([
        "[discussion] round=1 speaking_order=1",
        "role: reviewer",
        "Answer as this node in the discussion.",
      ]);
    }
  });
});

// Cross-contract suite: pins the envelope the Go webhook gate requires
// (server/internal/integrations/rongcloud): a "command"-objectName message
// whose content carries the LITERAL msg_type "command_result"
// (channel.go isCommandResult gate), and whose webhook targetId — the
// private-message receiver — is the chatroom UUID from params.chatroom_id
// so dispatchToCoordinator can parse it (pgx accepts the 32-hex form
// emitted by chatroomKey). Mirrors rongcloud_test.go
// TestCommandResultContentMarshal expectations.
describe("MessageDispatcher Go-server envelope contract", () => {
  const CHATROOM_ID = "a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6";

  function yourTurnContent(): string {
    return JSON.stringify({
      request_id: "turn_1_1_20260929120000",
      service: "discussion",
      action: "your_turn",
      params: { round: 1, speaking_order: 1, chatroom_id: CHATROOM_ID },
    });
  }

  it("sends the exact JSON envelope the Go gate requires (success)", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "host_node",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: yourTurnContent(),
      },
      { runTurn: async () => "final answer" },
    );
    expect(deps.sent).toHaveLength(1);
    const sent = deps.sent[0];
    // Gate: objectName must be the literal "command".
    expect(sent.objectName).toBe("command");
    // Addressing: private message TO the chatroom id -> webhook targetId
    // becomes the chatroom UUID the coordinator dispatches on.
    expect(sent.to).toBe(CHATROOM_ID);
    // Content: parses as JSON with the literal msg_type the gate checks
    // BEFORE any CommandContent interpretation.
    const content = JSON.parse(sent.content);
    expect(content.msg_type).toBe("command_result");
    expect(content.request_id).toBe("turn_1_1_20260929120000");
    // Server handleCommandResult extracts only payload.content (string).
    expect(content.payload.content).toBe("final answer");
    expect(content.payload.kind).toBe("text");
  });

  it("sends the exact JSON envelope the Go gate requires (failure)", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "host_node",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: yourTurnContent(),
      },
      { runTurn: async () => { throw new Error("agent crash"); } },
    );
    const sent = deps.sent[0];
    expect(sent.objectName).toBe("command");
    expect(sent.to).toBe(CHATROOM_ID);
    const content = JSON.parse(sent.content);
    expect(content.msg_type).toBe("command_result");
    expect(content.request_id).toBe("turn_1_1_20260929120000");
    expect(content.payload.error).toBe("agent crash");
    expect(content.payload.kind).toBe("error");
  });

  it("still completes a discussion reply when params.chatroom_id is missing", async () => {
    // Defensive: older coordinators may omit chatroom_id; the reply must
    // still carry the command_result envelope (fall back to the sender).
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "host_node",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({
          request_id: "r_no_room",
          service: "discussion",
          action: "your_turn",
          params: {},
        }),
      },
      { runTurn: async () => "ok" },
    );
    const sent = deps.sent[0];
    expect(sent.objectName).toBe("command");
    expect(sent.to).toBe("host_node");
    const content = JSON.parse(sent.content);
    expect(content.msg_type).toBe("command_result");
    expect(content.request_id).toBe("r_no_room");
  });
});

describe("MessageDispatcher self-echo loop guard", () => {
  // 融云会把本端自己发出的消息同步回本端；Node 环境没有 IndexDB，SDK 无法
  // 去重。若节点把自己的回复当用户提问，就会无限自问自答，并把会话队列占满，
  // 使真实的模型目录请求被丢弃（设备管理 → 默认模型 一直转圈）。
  it("ignores text messages sent by this node itself", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send, selfUserId: "rc_node_self" });
    let turns = 0;
    await dispatcher.handle(
      {
        objectName: "RC:TxtMsg",
        fromUserId: "rc_node_self",
        toUserId: "",
        targetId: "rc_node_self",
        conversationType: 1,
        content: JSON.stringify({ content: "好的，我在。请发需求。" }),
      },
      { runTurn: async () => { turns += 1; return "should not run"; } },
    );
    expect(turns).toBe(0);
    expect(deps.sent).toHaveLength(0);
  });

  it("still answers the same text when it comes from a real user", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send, selfUserId: "rc_node_self" });
    await dispatcher.handle(
      {
        objectName: "RC:TxtMsg",
        fromUserId: "user_1",
        toUserId: "",
        targetId: "user_1",
        conversationType: 1,
        content: JSON.stringify({ content: "在吗" }),
      },
      { runTurn: async () => "在的" },
    );
    expect(deps.sent).toHaveLength(1);
    expect(deps.sent[0].to).toBe("user_1");
  });

  it("answers a model catalog request from a real user even with the guard on", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      selfUserId: "rc_node_self",
      loadModelCatalog: async () => ({
        defaultModel: null,
        providers: [{ id: "prov", name: "prov", models: [{ id: "m", name: "m" }] }],
      }),
    });
    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "user_1",
        toUserId: "",
        targetId: "user_1",
        conversationType: 1,
        content: JSON.stringify({
          msg_type: "discussion_model_catalog_request",
          protocolVersion: 2,
          requestId: "req-1",
          timestamp: Date.now(),
        }),
      },
      { runTurn: async () => "unused" },
    );
    expect(deps.sent).toHaveLength(1);
    expect(deps.sent[0].to).toBe("user_1");
    const body = JSON.parse(deps.sent[0].content);
    expect(body.msg_type).toBe("discussion_model_catalog_response");
    expect(body.requestId).toBe("req-1");
    expect(body.providers).toHaveLength(1);
  });

  it("passes refresh=true through to the catalog loader", async () => {
    const deps = makeDeps();
    const loadModelCatalog = vi.fn(async () => ({
      defaultModel: null,
      providers: [{ id: "prov", name: "prov", models: [{ id: "m", name: "m" }] }],
    }));
    const dispatcher = new MessageDispatcher({ send: deps.send, selfUserId: "rc_node_self", loadModelCatalog });
    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "user_1",
        toUserId: "",
        targetId: "user_1",
        conversationType: 1,
        content: JSON.stringify({
          msg_type: "discussion_model_catalog_request",
          protocolVersion: 2,
          requestId: "req-refresh",
          timestamp: Date.now(),
          refresh: true,
        }),
      },
      { runTurn: async () => "unused" },
    );
    expect(loadModelCatalog).toHaveBeenCalledWith(true);
  });
});

describe("MessageDispatcher model catalog replay guards", () => {
  // 融云在每次重连时会把整段离线消息重放一遍（Node 端没有 IndexDB，SDK 无法
  // 去重）。若不设防，一次重连就会在同一个 tick 内发出几十条应答，被融云的
  // 发送频率限制（20604）整体拒绝 —— web 的「默认模型」面板因此永远拿不到目录。
  function requestContent(requestId: string, timestamp?: number): string {
    return JSON.stringify({
      msg_type: "discussion_model_catalog_request",
      protocolVersion: 2,
      requestId,
      ...(timestamp === undefined ? {} : { timestamp }),
    });
  }

  function requestMessage(requestId: string, timestamp?: number) {
    return {
      objectName: "command",
      fromUserId: "user_1",
      toUserId: "",
      targetId: "user_1",
      conversationType: 1,
      content: requestContent(requestId, timestamp),
    };
  }

  const catalog = {
    defaultModel: null,
    providers: [{ id: "prov", name: "prov", models: [{ id: "m", name: "m" }] }],
  };

  it("does not answer a request the web has already timed out on", async () => {
    const deps = makeDeps();
    let loads = 0;
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      loadModelCatalog: async () => { loads += 1; return catalog; },
    });
    await dispatcher.handle(requestMessage("req-old", Date.now() - 5 * 60_000), {
      runTurn: async () => "unused",
    });
    expect(loads).toBe(0);
    expect(deps.sent).toHaveLength(0);
  });

  it("answers each requestId at most once, however many times it is replayed", async () => {
    const deps = makeDeps();
    let loads = 0;
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      loadModelCatalog: async () => { loads += 1; return catalog; },
    });
    const turns = { runTurn: async () => "unused" };
    for (let i = 0; i < 3; i += 1) {
      await dispatcher.handle(requestMessage("req-dup", Date.now()), turns);
    }
    expect(loads).toBe(1);
    expect(deps.sent).toHaveLength(1);
    expect(JSON.parse(deps.sent[0].content).requestId).toBe("req-dup");
  });

  it("keeps a requestId retryable when the response never left the node", async () => {
    const sent: string[] = [];
    let attempts = 0;
    const dispatcher = new MessageDispatcher({
      send: async (_to, _objectName, content) => {
        attempts += 1;
        if (attempts === 1) throw new Error("imlib sendMessage failed: 20604");
        sent.push(content);
      },
      loadModelCatalog: async () => catalog,
    });
    const turns = { runTurn: async () => "unused" };
    await expect(dispatcher.handle(requestMessage("req-retry", Date.now()), turns)).rejects.toThrow();
    await dispatcher.handle(requestMessage("req-retry", Date.now()), turns);
    expect(sent).toHaveLength(1);
    expect(JSON.parse(sent[0]).requestId).toBe("req-retry");
  });
});

describe("MessageDispatcher runtime recovery (一键唤醒)", () => {
  function recoveryMessage(requestId: string, action = "recover", timestamp = Date.now()) {
    return {
      objectName: "command",
      fromUserId: "user_1",
      toUserId: "",
      targetId: "user_1",
      conversationType: 1,
      content: JSON.stringify({
        msg_type: "claw_runtime_recovery_request",
        protocolVersion: 1,
        requestId,
        timestamp,
        action,
      }),
    };
  }

  it("answers over the same command channel, echoing the requestId", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      agentName: "opencode",
      probeRuntime: async () => ({ code: "ready", message: "runtime ready" }),
    });
    await dispatcher.handle(recoveryMessage("rec-1"), { runTurn: async () => "unused" });
    expect(deps.sent).toHaveLength(1);
    expect(deps.sent[0].objectName).toBe("command");
    expect(deps.sent[0].to).toBe("user_1");
    const frame = JSON.parse(deps.sent[0].content);
    expect(frame.msg_type).toBe("claw_runtime_recovery_response");
    expect(frame.requestId).toBe("rec-1");
    expect(frame.code).toBe("ready");
    expect(frame.data).toEqual({ runtime: "ready", worker: "online", agent: "opencode" });
  });

  it("passes the requested action through to the prober", async () => {
    const deps = makeDeps();
    const seen: string[] = [];
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      probeRuntime: async (action) => { seen.push(action); return { code: "ready", message: "ok" } },
    });
    await dispatcher.handle(recoveryMessage("rec-probe", "probe"), { runTurn: async () => "unused" });
    await dispatcher.handle(recoveryMessage("rec-recover", "recover"), { runTurn: async () => "unused" });
    expect(seen).toEqual(["probe", "recover"]);
  });

  it("runs the probe once per requestId even when 融云 replays the backlog", async () => {
    const deps = makeDeps();
    let probes = 0;
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      probeRuntime: async () => { probes += 1; return { code: "ready", message: "ok" } },
    });
    const msg = recoveryMessage("rec-dup");
    for (let i = 0; i < 3; i += 1) {
      await dispatcher.handle(msg, { runTurn: async () => "unused" });
    }
    expect(probes).toBe(1);
    expect(deps.sent).toHaveLength(1);
  });

  it("skips a request the web has already timed out on", async () => {
    const deps = makeDeps();
    let probes = 0;
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      probeRuntime: async () => { probes += 1; return { code: "ready", message: "ok" } },
    });
    await dispatcher.handle(
      recoveryMessage("rec-old", "recover", Date.now() - 5 * 60_000),
      { runTurn: async () => "unused" },
    );
    expect(probes).toBe(0);
    expect(deps.sent).toHaveLength(0);
  });

  it("still answers when this node has no prober wired up, so the browser never hangs", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(recoveryMessage("rec-none"), { runTurn: async () => "unused" });
    expect(deps.sent).toHaveLength(1);
    expect(JSON.parse(deps.sent[0].content).code).toBe("probe_failed");
  });

  it("degrades a throwing prober into probe_failed instead of dropping the answer", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      probeRuntime: async () => { throw new Error("EPERM") },
    });
    await dispatcher.handle(recoveryMessage("rec-boom"), { runTurn: async () => "unused" });
    expect(deps.sent).toHaveLength(1);
    expect(JSON.parse(deps.sent[0].content).code).toBe("probe_failed");
  });

  it("never answers its own echoed message", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      selfUserId: "user_1",
      probeRuntime: async () => ({ code: "ready", message: "ok" }),
    });
    await dispatcher.handle(recoveryMessage("rec-self"), { runTurn: async () => "unused" });
    expect(deps.sent).toHaveLength(0);
  });

  it("keeps a requestId retryable when the response never left the node", async () => {
    const sent: string[] = [];
    let attempts = 0;
    const dispatcher = new MessageDispatcher({
      send: async (_to, _objectName, content) => {
        attempts += 1;
        if (attempts === 1) throw new Error("imlib sendMessage failed: 20604");
        sent.push(content);
      },
      probeRuntime: async () => ({ code: "ready", message: "ok" }),
    });
    const turns = { runTurn: async () => "unused" };
    await expect(dispatcher.handle(recoveryMessage("rec-retry"), turns)).rejects.toThrow();
    await dispatcher.handle(recoveryMessage("rec-retry"), turns);
    expect(sent).toHaveLength(1);
    expect(JSON.parse(sent[0]).requestId).toBe("rec-retry");
  });
});

describe("MessageDispatcher discussion recommend_roles", () => {
  const roleRequest = (
    requestId: string,
    params: Record<string, unknown> = {},
    fromUserId = "system",
  ) => ({
    objectName: "command",
    fromUserId,
    toUserId: "rc_node_host",
    targetId: "rc_node_host",
    conversationType: 1,
    content: JSON.stringify({
      request_id: requestId,
      service: "discussion",
      action: "recommend_roles",
      params: { topic: "AI 与就业", max_roles: 3, ...params },
    }),
  });

  it("runs the agent and replies with roles as a command_result", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    const roles = [
      { role_name: "主持人", role_prompt: "引导", speaking_order: 0 },
      { role_name: "质疑者", role_prompt: "反驳", speaking_order: 1 },
    ];
    let seenPrompt = "";
    await dispatcher.handle(roleRequest("roles_1"), {
      runTurn: async (prompt) => {
        seenPrompt = prompt;
        return JSON.stringify({ roles });
      },
    });

    expect(seenPrompt).toContain("Topic: AI 与就业");
    expect(deps.sent).toHaveLength(1);
    expect(deps.sent[0].to).toBe("system");
    expect(deps.sent[0].objectName).toBe("command");
    const parsed = JSON.parse(deps.sent[0].content);
    expect(parsed.request_id).toBe("roles_1");
    expect(parsed.msg_type).toBe("command_result");
    expect(parsed.payload.kind).toBe("text");
    expect(parsed.payload.roles).toEqual(roles);
  });

  it("aborts the superseded recommendation instead of stacking agent turns", async () => {
    // 服务端只等 60s 就把这一批作废，而推荐绕过会话队列并发执行。用户点重试时
    // 上一轮往往还在跑，两轮一起抢上游额度 —— 越点越慢、越慢越超时。
    // 新请求必须 kill 掉被顶替的那一轮，且被顶替的那轮不再回话。
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let firstSignal: AbortSignal | undefined;
    const first = dispatcher.handle(roleRequest("roles_slow"), {
      runTurn: (_prompt, _model, _sessionKey, opts) =>
        new Promise<string>((_resolve, reject) => {
          firstSignal = opts?.signal;
          opts?.signal?.addEventListener(
            "abort",
            () => reject(new Error("agent turn aborted")),
            { once: true },
          );
        }),
    });

    await dispatcher.handle(roleRequest("roles_fast"), {
      runTurn: async () => JSON.stringify({
        roles: [{ role_name: "A", role_prompt: "p", speaking_order: 0 }],
      }),
    });
    await first;

    expect(firstSignal?.aborted).toBe(true);
    expect(deps.sent).toHaveLength(1);
    expect(JSON.parse(deps.sent[0].content).request_id).toBe("roles_fast");
  });

  it("bounds the turn to the server's wait window instead of the 300s default", async () => {
    // 服务端 60s 就把这一批作废，设备端默认却是 300s：慢回合会在服务端放弃后
    // 继续烧 4 分钟，跟用户重试起的新回合抢上游额度（第一批 17s、第二批超时、
    // 第三批更差）。设备端必须按 timeout_seconds 提前收手。
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let seenTimeout: number | undefined;
    await dispatcher.handle(roleRequest("roles_1", { timeout_seconds: 60 }), {
      runTurn: async (_prompt, _model, _sessionKey, opts) => {
        seenTimeout = opts?.timeoutMs;
        return JSON.stringify({ roles: [{ role_name: "A", role_prompt: "p", speaking_order: 0 }] });
      },
    });
    expect(seenTimeout).toBe(57_000);

    // 旧服务端不发这个键：兜底仍要短于 60s 窗口。
    let fallback: number | undefined;
    await dispatcher.handle(roleRequest("roles_2"), {
      runTurn: async (_prompt, _model, _sessionKey, opts) => {
        fallback = opts?.timeoutMs;
        return JSON.stringify({ roles: [{ role_name: "B", role_prompt: "p", speaking_order: 0 }] });
      },
    });
    expect(fallback).toBe(55_000);
  });

  it("reports how long the device spent so the server can split the wait", async () => {
    // 成功路径过去一行日志都没有，「服务端等了 70s」到底慢在设备回合还是慢在
    // 融云往返，事后无从判断。
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(roleRequest("roles_1"), {
      runTurn: async () => JSON.stringify({ roles: [{ role_name: "A", role_prompt: "p", speaking_order: 0 }] }),
    });
    const payload = JSON.parse(deps.sent[0].content).payload;
    expect(typeof payload.elapsed_ms).toBe("number");
    expect(payload.elapsed_ms).toBeGreaterThanOrEqual(0);
  });

  it("forwards the admin host model (params.model) to the agent turn", async () => {
    // 讨论轮次那条链路早就尊重 params.model 了，唯独推荐把它丢掉、永远落在
    // 节点默认模型 —— 管理端换主持模型对推荐毫无效果。
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let seenModel: string | undefined = "sentinel";
    await dispatcher.handle(
      roleRequest("roles_model", { model: "opencode/minimax-m2.1-flash-free" }),
      {
        runTurn: async (_prompt, model) => {
          seenModel = model;
          return JSON.stringify({
            roles: [{ role_name: "A", role_prompt: "p", speaking_order: 0 }],
          });
        },
      },
    );
    expect(seenModel).toBe("opencode/minimax-m2.1-flash-free");
    expect(deps.sent).toHaveLength(1);
  });

  it("falls back to the node default model when params.model is absent", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let seenModel: string | undefined = "sentinel";
    await dispatcher.handle(roleRequest("roles_nomodel"), {
      runTurn: async (_prompt, model) => {
        seenModel = model;
        return JSON.stringify({
          roles: [{ role_name: "A", role_prompt: "p", speaking_order: 0 }],
        });
      },
    });
    expect(seenModel).toBeUndefined();
  });

  it("replies with an error command_result when the answer has no valid roles", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(roleRequest("roles_bad"), {
      runTurn: async () => "I would rather not.",
    });

    const parsed = JSON.parse(deps.sent[0].content);
    expect(parsed.request_id).toBe("roles_bad");
    expect(parsed.payload.kind).toBe("error");
  });

  it("answers a replayed requestId exactly once", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let runs = 0;
    const turns = {
      runTurn: async () => {
        runs += 1;
        return JSON.stringify({
          roles: [{ role_name: "A", role_prompt: "p", speaking_order: 0 }],
        });
      },
    };
    await dispatcher.handle(roleRequest("roles_replay"), turns);
    await dispatcher.handle(roleRequest("roles_replay"), turns);

    expect(runs).toBe(1);
    expect(deps.sent).toHaveLength(1);
  });

  it("skips a request whose timestamp is already too old", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let runs = 0;
    await dispatcher.handle(
      roleRequest("roles_stale", { timestamp: Date.now() - 61 * 60 * 1000 }),
      {
        runTurn: async () => {
          runs += 1;
          return "{}";
        },
      },
    );
    expect(runs).toBe(0);
    expect(deps.sent).toHaveLength(0);
  });

  it("ignores a recommend_roles request with an unusable param set", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let runs = 0;
    await dispatcher.handle(roleRequest("roles_nomax", { max_roles: 99 }), {
      runTurn: async () => {
        runs += 1;
        return "{}";
      },
    });
    expect(runs).toBe(0);
    expect(deps.sent).toHaveLength(0);
  });
});

// ---- 服务端重派同一 request_id：只补帧，不再跑一遍 agent ----
//
// 2026-10-26 现场：讨论组里同一轮 `req=74f0de2a-…` 被 codex 跑了三次（正文
// 276 / 326 / 282 字各不相同），三次分别落在三次设备重启之后。原因是服务端
// 重派在融云里是一条**新消息**（新 messageUId），run.ts 的 UID 去重拦不住。

describe("MessageDispatcher 已答轮次台账（重派不重跑）", () => {
  interface SentItem { to: string; type: string; content: string }

  function buildDeps() {
    const sent: SentItem[] = []
    const streams: Array<{ conversationType: number; conversationId: string; content: string }> = []
    const answeredTurns = createAnsweredTurnStore()
    const deps = {
      sent,
      streams,
      answeredTurns,
      send: async (to: string, type: string, content: string) => { sent.push({ to, type, content }) },
      sendStream: async (
        conversationType: 1 | 3 | 4,
        conversationId: string,
        _objectName: string,
        content: string,
      ) => { streams.push({ conversationType, conversationId, content }) },
      selfUserId: "node_self",
      nodeId: "node_self",
    }
    return { deps, sent, streams, answeredTurns }
  }

  const yourTurn = (requestId: string) => ({
    objectName: "command",
    fromUserId: "host_node",
    toUserId: "rc_node_x",
    targetId: "rc_node_x",
    conversationType: 1 as const,
    content: JSON.stringify({
      request_id: requestId,
      service: "discussion",
      action: "your_turn",
      params: { round: 1, speaking_order: 1, role_name: "reviewer", chatroom_id: "rt_1" },
    }),
  })

  it("重派时 agent 只跑一次，补发的终帧复用原 stream_id 与 seq", async () => {
    const { deps, streams, sent } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    let runs = 0
    const turns = {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async () => { runs += 1; return "圆桌唯一答案" },
    }

    await dispatcher.handle(yourTurn("rt-turn-uuid-1"), turns)
    expect(runs).toBe(1)
    const firstCompleted = JSON.parse(streams.at(-1)!.content) as Record<string, unknown>
    expect(firstCompleted.status).toBe("completed")
    const streamsBefore = streams.length
    const sentBefore = sent.length

    // 设备重连：服务端把同一个 request_id 又派了一次。
    await dispatcher.handle(yourTurn("rt-turn-uuid-1"), turns)

    expect(runs).toBe(1)
    expect(streams.length).toBe(streamsBefore + 1)
    const replayed = JSON.parse(streams.at(-1)!.content) as Record<string, unknown>
    // 复用原 stream_id + 原 seq：web 端 mergeChatStreamMessage 对「已是终态 +
    // 同 seq」直接返回原列表，不会多出一条气泡；换新 id 就会多一条。
    expect(replayed.stream_id).toBe(firstCompleted.stream_id)
    expect(replayed.seq).toBe(firstCompleted.seq)
    expect(replayed.text).toBe("圆桌唯一答案")
    expect(replayed.status).toBe("completed")

    // command_result 必须一起补：服务端靠它推进下一位，缺了整场讨论干等超时。
    expect(sent.length).toBe(sentBefore + 1)
    const result = JSON.parse(sent.at(-1)!.content) as Record<string, unknown>
    expect(result.request_id).toBe("rt-turn-uuid-1")
    expect((result.payload as Record<string, unknown>).content).toBe("圆桌唯一答案")
  })

  it("失败的轮次不记账：服务端重派时应该真跑一遍", async () => {
    const { deps } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    let runs = 0
    const failing = {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async () => { runs += 1; throw new Error("model 429") },
    }
    await dispatcher.handle(yourTurn("rt-turn-fail"), failing)
    expect(runs).toBe(1)
    expect(deps.answeredTurns.get("rt-turn-fail")).toBeUndefined()

    // 重派时上一轮没成功 ⇒ 必须重跑，否则这一轮永远没有答案。
    const ok = {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async () => { runs += 1; return "第二次成功" },
    }
    await dispatcher.handle(yourTurn("rt-turn-fail"), ok)
    expect(runs).toBe(2)
    expect(deps.answeredTurns.get("rt-turn-fail")?.text).toBe("第二次成功")
  })

  it("没配台账时保持旧行为（重派就重跑），老部署不至于卡住", async () => {
    const sent: SentItem[] = []
    const dispatcher = new MessageDispatcher({
      send: async (to: string, type: string, content: string) => { sent.push({ to, type, content }) },
      selfUserId: "node_self",
    })
    let runs = 0
    // 没有 sendStream 时走降级路径（runTurn），同样要把「没配台账」这件事
    // 说清楚：去重是增强，不是前置条件。
    const turns = { runTurn: async () => { runs += 1; return "答案" } }
    await dispatcher.handle(yourTurn("rt-no-store"), turns)
    await dispatcher.handle(yourTurn("rt-no-store"), turns)
    expect(runs).toBe(2)
  })
});

// ---- chat_stream 流式输出（所有会话形态共用 runStreamedTurn）----

describe("MessageDispatcher chat_stream streaming", () => {
  interface SentItem { to: string; type: string; content: string }

  function buildDeps() {
    const sent: SentItem[] = []
    const streams: Array<{ conversationType: number; conversationId: string; content: string }> = []
    const deps = {
      sent,
      streams,
      send: async (to: string, type: string, content: string) => { sent.push({ to, type, content }) },
      sendStream: async (conversationType: 1 | 3 | 4, conversationId: string, _objectName: string, content: string) => {
        streams.push({ conversationType, conversationId, content })
      },
      selfUserId: "node_self",
    }
    return { deps, sent, streams }
  }

  function parseFrame(raw: string) {
    return JSON.parse(raw) as Record<string, unknown>
  }

  it("single chat streams processing -> streaming -> completed then card fallback", async () => {
    const { deps, streams, sent } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    const turns = {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async (_p: string, _m: string | undefined, onDelta: (d: string) => void) => {
        onDelta("你好")
        onDelta("，世界")
        return "你好，世界"
      },
    }
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "hi" }),
    }, turns)

    // 帧序列：processing(0) → streaming ≥1 → completed 终帧
    const frames = streams.map((s) => parseFrame(s.content))
    expect(frames[0].status).toBe("processing")
    expect(frames[0].seq).toBe(0)
    expect(frames[0].text).toBe("")
    expect(frames[0].node_id).toBe("node_self")
    expect(frames[0].conversation_type).toBe(1)
    expect(frames[0].conversation_id).toBe("user_a")
    expect(frames.at(-1)!.status).toBe("completed")
    expect(frames.at(-1)!.text).toContain("你好，世界")
    // seq 单调不减
    for (let i = 1; i < frames.length; i += 1) {
      expect(Number(frames[i].seq)).toBeGreaterThanOrEqual(Number(frames[i - 1].seq))
    }
    // 会话路由正确（私聊帧发给对端）
    expect(streams.every((s) => s.conversationType === 1 && s.conversationId === "user_a")).toBe(true)
    // 完成后仍有兜底回复（deliverAgentReply 的文本/卡片路径）
    expect(sent.length).toBeGreaterThanOrEqual(1)
  })

  it("agent 整轮不吐增量时，把全文分片回放成 streaming 帧", async () => {
    const { deps, streams } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    // 200 字左右：足够分 4 片，远小于 9000 字节直发上限
    const answer = "这是一段比较长的回答，用来验证设备端在 agent 一次性吐全文时会把正文分片回放成流式帧，"
      + "而不是让客户端一直停在空白的加载态、直到最后一刻才一次性蹦出全文。"
      + "回放必须从第一片就带正文，且每一片都是上一片的延续，客户端才能按 seq 单调覆盖；"
      + "中途若出现比上一帧更短的正文，气泡里的字会肉眼可见地倒退。"
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "hi" }),
    }, {
      runTurn: async () => { throw new Error("unused") },
      // 关键：整轮一次 onDelta 都不调（openclaw / 整段缓冲的 opencode）
      runTurnStreamed: async () => answer,
    })

    const frames = streams.map((s) => parseFrame(s.content));
    const streaming = frames.filter((f) => f.status === "streaming");
    // 至少 4 片，且正文逐片增长、每片都是上一片的延续
    expect(streaming.length).toBeGreaterThanOrEqual(4);
    for (let i = 1; i < streaming.length; i += 1) {
      expect(String(streaming[i]!.text).length).toBeGreaterThan(String(streaming[i - 1]!.text).length);
      expect(String(streaming[i]!.text).startsWith(String(streaming[i - 1]!.text))).toBe(true);
    }
    // 首片就带正文：客户端气泡的「正在思考」判据是 streaming && !content，
    // 前几片为空会让它继续停在加载态
    expect(String(streaming[0]!.text).length).toBeGreaterThan(0);
    expect(frames.at(-1)!.status).toBe("completed");
    expect(String(frames.at(-1)!.text)).toBe(answer);
  });

  it("relay your_turn streams into the chatroom conversation", async () => {
    const { deps, streams, sent } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    const turns = {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async () => "正式回答",
    }
    await dispatcher.handle({
      objectName: "command", fromUserId: "host_node", toUserId: "", targetId: "node_self",
      conversationType: 1,
      content: JSON.stringify({
        request_id: "turn_1_1_x", service: "discussion", action: "your_turn",
        params: {
          round: 1, speaking_order: 1, role_name: "顾问",
          chatroom_id: "room_rc", conversation_type: 4, requester_id: "user_b",
        },
      }),
    }, turns)

    const frames = streams.map((s) => parseFrame(s.content))
    expect(frames.length).toBeGreaterThanOrEqual(2)
    expect(frames[0].status).toBe("processing")
    expect(frames.at(-1)!.status).toBe("completed")
    // 帧进聊天室会话（type 4, id room_rc），requester_id 来自 params
    expect(streams.every((s) => s.conversationType === 4 && s.conversationId === "room_rc")).toBe(true)
    expect(frames[0].requester_id).toBe("user_b")
    expect(frames[0].role_name ?? true).toBeTruthy()
    // 中继推进依赖的 command_result 兜底仍在
    const result = sent.find((s) => s.type === "command")
    expect(result).toBeDefined()
    expect(JSON.parse(result!.content).payload.kind).toBe("text")
  })

  it("过程流快照随帧上屏，长工具阶段也有补偿帧", async () => {
    const { deps, streams } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    const turns = {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async (
        _p: string,
        _m: string | undefined,
        onDelta: (d: string, r?: string, a?: ActivityStep[]) => void,
      ) => {
        // 先只报工具调用、正文久久不来：过程流必须靠补偿帧自己上屏。
        onDelta("", undefined, [{ id: "t1", kind: "search", label: "联网搜索", detail: "虾说", status: "running" }])
        await new Promise((r) => setTimeout(r, 700))
        onDelta("答案")
        return "答案"
      },
    }
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "hi" }),
    }, turns)

    const frames = streams.map((s) => parseFrame(s.content))
    const withActivity = frames.filter((f) => Array.isArray(f.activity))
    expect(withActivity.length).toBeGreaterThanOrEqual(1)
    // 正文到达之前就已经有一帧把「正在联网搜索」推上去了
    expect(Number(withActivity[0].seq)).toBeGreaterThan(0)
    expect((withActivity[0].activity as Array<Record<string, unknown>>)[0]).toMatchObject({ label: "联网搜索" })
    // 终帧携带完整过程流
    expect((frames.at(-1)!.activity as Array<Record<string, unknown>>)[0]).toMatchObject({ label: "联网搜索" })
  })

  it("chat_stop cancels the active stream and acks accepted", async () => {
    const { deps, streams, sent } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    let rejectTurn!: (e: Error) => void
    const turnDone = new Promise<string>((_resolve, reject) => { rejectTurn = reject })
    const handleDone = dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "hi" }),
    }, {
      runTurn: async () => { throw new Error("unused") },
      // 模拟 runAgentTurn(signal) 的真实行为：abort 时 reject。
      runTurnStreamed: async (_p: string, _m: string | undefined, onDelta: (d: string) => void, signal?: AbortSignal) => {
        onDelta("部分内容")
        return new Promise<string>((_resolve, reject) => {
          signal?.addEventListener("abort", () => reject(new Error("agent turn aborted")), { once: true })
          rejectTurn = reject
        })
      },
    })
    // 等首帧落地（activeStreams 已注册）
    await new Promise((r) => setTimeout(r, 30))
    const streamId = (JSON.parse(streams[0].content) as { stream_id: string }).stream_id
    await dispatcher.handle({
      objectName: "chat_stop", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1,
      content: JSON.stringify({
        msg_type: "chat_stop", protocol_version: 1, request_id: "stop-1",
        stream_id: streamId, node_id: "node_self",
        conversation_type: 1, conversation_id: "user_a",
      }),
    }, { runTurn: async () => "" })
    rejectTurn(new Error("agent turn aborted"))
    await handleDone

    const stopResult = sent.find((s) => s.type === "chat_stop_result")
    expect(stopResult).toBeDefined()
    const parsed = JSON.parse(stopResult!.content) as Record<string, unknown>
    expect(parsed.status).toBe("accepted")
    expect(parsed.code).toBe("stop_requested")
    // 取消后不再发 completed 终帧
    const frames = streams.map((s) => parseFrame(s.content))
    expect(frames.at(-1)!.status).toBe("cancelled")
  })

  // 2026-10-26 现场：点「停止生成」后气泡显示「已停止」，但那轮其实还在跑
  // （两分钟后发新消息还被判「上一个任务还在执行中」），全日志里**一次
  // `agent turn aborted` 都没有**。根因是 activeStreams 只按本地生成的
  // streamId 精确匹配，一旦对不上就静默 reject —— 而 reject 分支原来连日志
  // 都不打。下面两条锁住后两级兜底。
  function hangingTurn() {
    let rejectTurn!: (e: Error) => void
    const turns = {
      runTurn: async () => { throw new Error("unused") },
      runTurnStreamed: async (
        _p: string,
        _m: string | undefined,
        onDelta: (d: string) => void,
        signal?: AbortSignal,
      ) => {
        onDelta("部分内容")
        return new Promise<string>((_resolve, reject) => {
          signal?.addEventListener("abort", () => reject(new Error("agent turn aborted")), { once: true })
          rejectTurn = reject
        })
      },
    }
    return { turns, abort: (e: Error) => rejectTurn(e) }
  }

  // QA4-DEF-07：「停止讨论」后设备侧那一轮必须真的停。服务端两条通道都会私发
  // discussion_cancel（v2 无 targetRequestId，只有 chatroomId），CLI 以前不认识
  // 这个 msg_type，被判成「不是讨论指令」静默丢包 —— 界面上已停止，agent 还在跑。
  it("discussion_cancel 掐掉房间在飞的轮次、回 ack，且不补 error 回执", async () => {
    const { deps, sent, streams } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    const { turns, abort } = hangingTurn()
    const handleDone = dispatcher.handle({
      objectName: "command", fromUserId: "host_node", toUserId: "", targetId: "node_self",
      conversationType: 1,
      content: JSON.stringify({
        request_id: "turn_9_1", service: "discussion", action: "your_turn",
        params: { round: 1, speaking_order: 1, role_name: "顾问", chatroom_id: "room_rc", conversation_type: 3 },
      }),
    }, turns)
    await new Promise((r) => setTimeout(r, 30))

    await dispatcher.handle({
      objectName: "command", fromUserId: "host_node", toUserId: "", targetId: "node_self",
      conversationType: 1,
      content: JSON.stringify({
        msg_type: "discussion_cancel", protocolVersion: 2, discussionId: "d-1",
        chatroomId: "room_rc", requestId: "cancel-1", stateVersion: 4, round: 1,
        timestamp: 1, reason: "cancelled",
      }),
    }, { runTurn: async () => "" })

    abort(new Error("agent turn aborted"))
    await handleDone

    const parsed = sent.map((s) => JSON.parse(s.content) as Record<string, unknown>)
    const ack = parsed.find((p) => p.msg_type === "discussion_cancel_ack")
    expect(ack).toBeDefined()
    expect(ack).toMatchObject({
      result: "cancelled",
      // v2 信封没有这两个字段，回执必须用本地命中的轮次与自身 id 补齐
      targetRequestId: "turn_9_1",
      targetMemberId: "node_self",
      discussionId: "d-1",
      chatroomId: "room_rc",
    })
    // 安静中止：房间已 cancelled，再回 command_result 会在时间线多一个失败气泡
    expect(parsed.some((p) => p.msg_type === "command_result")).toBe(false)
    expect(streams.map((s) => JSON.parse(s.content) as Record<string, unknown>)
      .every((f) => f.status !== "failed")).toBe(true)
  })

  it("discussion_cancel 没有在飞轮次时回 not_started，不误伤单聊", async () => {
    const { deps, sent } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    await dispatcher.handle({
      objectName: "command", fromUserId: "host_node", toUserId: "", targetId: "node_self",
      conversationType: 1,
      content: JSON.stringify({
        msg_type: "discussion_cancel", protocolVersion: 2, discussionId: "d-2",
        chatroomId: "room_none", requestId: "cancel-2", stateVersion: 1, round: 0,
        timestamp: 1, reason: "cancelled",
      }),
    }, { runTurn: async () => "" })
    const ack = sent.map((s) => JSON.parse(s.content) as Record<string, unknown>)
      .find((p) => p.msg_type === "discussion_cancel_ack")
    expect(ack).toMatchObject({ result: "not_started" })
  })

  it("chat_stop 的 stream_id 对不上时按 request_message_id 兜底命中，真的中止", async () => {
    const { deps, sent } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    const { turns, abort } = hangingTurn()
    const handleDone = dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, messageUId: "U-STOP-REQUEST", content: JSON.stringify({ content: "hi" }),
    }, turns)
    await new Promise((r) => setTimeout(r, 30))

    await dispatcher.handle({
      objectName: "chat_stop", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1,
      content: JSON.stringify({
        msg_type: "chat_stop", protocol_version: 1, request_id: "stop-x",
        stream_id: "stream-does-not-match", request_message_id: "U-STOP-REQUEST",
        node_id: "node_self", conversation_type: 1, conversation_id: "user_a",
      }),
    }, { runTurn: async () => "" })

    const result = JSON.parse(sent.find((s) => s.type === "chat_stop_result")!.content) as Record<string, unknown>
    expect(result.status).toBe("accepted")
    abort(new Error("agent turn aborted"))
    // handle 真的返回 = 队列槽位释放；不返回的话下一条消息会一直被丢成 busy。
    await handleDone
  })

  it("两个 id 都对不上、但同会话只有一轮在飞时按会话兜底，不让停止静默失效", async () => {
    const { deps, sent } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    const { turns, abort } = hangingTurn()
    const handleDone = dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "hi" }),
    }, turns)
    await new Promise((r) => setTimeout(r, 30))

    await dispatcher.handle({
      objectName: "chat_stop", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1,
      content: JSON.stringify({
        msg_type: "chat_stop", protocol_version: 1, request_id: "stop-y",
        stream_id: "stream-unknown",
        node_id: "node_self", conversation_type: 1, conversation_id: "user_a",
      }),
    }, { runTurn: async () => "" })

    const result = JSON.parse(sent.find((s) => s.type === "chat_stop_result")!.content) as Record<string, unknown>
    expect(result.status).toBe("accepted")
    abort(new Error("agent turn aborted"))
    await handleDone
  })

  it("chat_stop for an unknown stream is rejected with no_active_task", async () => {
    const { deps, sent } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    await dispatcher.handle({
      objectName: "chat_stop", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1,
      content: JSON.stringify({
        msg_type: "chat_stop", protocol_version: 1, request_id: "stop-2",
        stream_id: "stream-none", node_id: "node_self",
        conversation_type: 1, conversation_id: "user_a",
      }),
    }, { runTurn: async () => "" })
    const parsed = JSON.parse(sent[0].content) as Record<string, unknown>
    expect(parsed.status).toBe("rejected")
    expect(parsed.code).toBe("no_active_task")
  })

  // 线上 18:13 的现场：hermes 的模型额度耗尽（HTTP 429 [1308]），agent 进程
  // 二十秒就退出，web 端却永远显示「正在思考」。两个根因都锁在这里：
  //   1) 失败终帧必须真的发出去（0.2.37 之前流式路径连 catch 都没有）；
  //   2) error_code 必须是**标识符**——把 stderr 原样塞进去，一个换行就让
  //      web 端 parseChatStreamEvent 判整帧无效，等于没发。
  it("agent 额度耗尽时发 failed 终帧，error_code 是带语义的标识符而不是 stderr", async () => {
    const { deps, streams } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    const stderr = [
      "HTTP 429: [1308][已达到 5 小时的使用上限。您的限额将在 2026-10-19 19:40:03 重置。]",
      "  at request (llmapi.quukk.com:443)",
    ].join("\n")
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "hi" }),
    }, {
      runTurn: async () => { throw new Error("unused") },
      runTurnStreamed: async () => { throw new Error(`agent exited with code 1: ${stderr}`) },
    })

    const failed = streams.map((s) => parseFrame(s.content)).filter((f) => f.status === "failed")
    expect(failed.length).toBeGreaterThanOrEqual(1)
    const code = failed.at(-1)!.error_code
    expect(code).toBe("model_quota_exhausted")
    // 与 web 端 validChatIdentifier 同一套约束：无控制字符、首尾无空白。
    expect(typeof code).toBe("string")
    expect((code as string).trim()).toBe(code)
    expect(/[\p{Cc}\p{Cf}]/u.test(code as string)).toBe(false)
    expect((code as string).length).toBeLessThanOrEqual(256)
  })

  // 「话说一半就结束了」的现场：运维助手（opencode）跑到第 7 个工具时输出超了
  // 设备端缓冲，后半轮（含最终回答）没读到，前端却收到一个 completed 终帧，
  // 气泡里只剩「…拉取模型列表：」。这类失败必须走 failed，并且**保住已产出的
  // 正文**——否则用户刚看到的那半句话会凭空消失，只剩一句错误提示。
  it("本轮没答完时发 failed 终帧，并保住已经产出的半截正文", async () => {
    const { deps, streams } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    const partial = "使用 arkcli-models 技能来列出可用模型。先检查认证状态，再拉取模型列表。已登录。拉取模型列表："
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "列出可用模型列表" }),
    }, {
      runTurn: async () => { throw new Error("unused") },
      runTurnStreamed: async (
        _p: string, _m: string | undefined, onDelta: (d: string, r?: string) => void,
      ) => {
        onDelta(partial)
        throw new TurnIncompleteError("output_truncated", partial)
      },
    })

    const failed = streams.map((s) => parseFrame(s.content)).filter((f) => f.status === "failed")
    expect(failed.length).toBeGreaterThanOrEqual(1)
    const last = failed.at(-1)!
    expect(last.error_code).toBe("output_truncated")
    expect(String(last.text)).toContain("拉取模型列表：")
  })

  // 2026-10-20 运维现场：opencode 把 PowerShell 塞进 git-bash，command not found
  // 之后一声不吭，用户看到半句话。现在设备端自动补跑一轮（把失败原因回喂），
  // 用户应看到一次完整回答，而不是手动重发。
  it("撞失败工具没下文时自动补跑一轮：补跑成功则发 completed，不发 failed", async () => {
    const { deps, streams } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    const prompts: string[] = []
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "设备上线" }),
    }, {
      runTurn: async () => { throw new Error("unused") },
      runTurnStreamed: async (prompt: string, _m: string | undefined, onDelta: (d: string) => void) => {
        prompts.push(prompt)
        if (prompts.length === 1) {
          onDelta("……")
          throw new TurnIncompleteError(
            "agent_incomplete", "……",
            "turn ended on a failed 执行命令 with no follow-up text",
            { label: "执行命令", command: "Get-Content x -Tail 50", output: "Get-Content: command not found" },
          )
        }
        onDelta("刚才读日志的命令写法不兼容，已换写法。")
        return "刚才读日志的命令写法不兼容，已换写法。本账号已上线。"
      },
    })

    // 补跑过一次，且补跑提示词带着失败命令与错误。
    expect(prompts).toHaveLength(2)
    expect(prompts[1]).toContain("设备上线")
    expect(prompts[1]).toContain("Get-Content x -Tail 50")
    expect(prompts[1]).toContain("command not found")
    const frames = streams.map((s) => parseFrame(s.content))
    expect(frames.filter((f) => f.status === "failed")).toHaveLength(0)
    const completed = frames.at(-1)!
    expect(completed.status).toBe("completed")
    expect(String(completed.text)).toContain("已上线")
  })

  it("补跑仍失败才发 failed 终帧，且只补一次", async () => {
    const { deps, streams } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    let calls = 0
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "hi" }),
    }, {
      runTurn: async () => { throw new Error("unused") },
      runTurnStreamed: async () => {
        calls += 1
        throw new TurnIncompleteError(
          "agent_incomplete", "半句", "turn ended on a failed 执行命令 with no follow-up text",
          { label: "执行命令", command: "bad-cmd", output: "command not found" },
        )
      },
    })

    expect(calls).toBe(2) // 首轮 + 一次补跑，不再多
    const failed = streams.map((s) => parseFrame(s.content)).filter((f) => f.status === "failed")
    expect(failed.length).toBeGreaterThanOrEqual(1)
    expect(failed.at(-1)!.error_code).toBe("agent_incomplete")
  })

  it("openclaw 运行时自己 abort（无 failedStep）不补跑，直接报 failed", async () => {
    const { deps, streams } = buildDeps()
    const dispatcher = new MessageDispatcher(deps)
    let calls = 0
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "hi" }),
    }, {
      runTurn: async () => { throw new Error("unused") },
      runTurnStreamed: async () => {
        calls += 1
        throw new TurnIncompleteError("agent_incomplete", "半句", "openclaw turn did not finish: aborted")
      },
    })

    expect(calls).toBe(1)
    const failed = streams.map((s) => parseFrame(s.content)).filter((f) => f.status === "failed")
    expect(failed.at(-1)!.error_code).toBe("agent_incomplete")
  })
})

describe("chat_stream timeline（思考段与工具调用交错）", () => {
  function buildStreams() {
    const streams: Array<{ conversationType: number; conversationId: string; content: string }> = []
    const deps = {
      sent: [],
      send: async () => {},
      sendStream: async (conversationType: 1 | 3 | 4, conversationId: string, _o: string, content: string) => {
        streams.push({ conversationType, conversationId, content })
      },
      selfUserId: "node_self",
    }
    return { deps, streams }
  }

  it("思考增量接到同段；工具调用新开条目；思考再续新开段", async () => {
    const { deps, streams } = buildStreams()
    const dispatcher = new MessageDispatcher(deps)
    const turns = {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async (_p: string, _m: string | undefined, onDelta: (d: string, r?: string, a?: ActivityStep[]) => void) => {
        onDelta("", "先想想");               // 段1 开始
        onDelta("", " 用户要什么");          // 段1 续
        onDelta("", undefined, [
          { id: "call_1", kind: "search", label: "联网搜索", status: "running", startedAt: 1 },
        ]);
        onDelta("", "再想想细节");            // 工具之后 → 新段
        return "答案";
      },
    }
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "hi" }),
    }, turns)

    const terminal = streams
      .map((s) => JSON.parse(s.content) as Record<string, unknown>)
      .at(-1)!;
    const timeline = terminal.timeline as Array<[string, string]>;
    expect(timeline).toEqual([
      ["r", "先想想 用户要什么"],
      ["s", "call_1"],
      ["r", "再想想细节"],
    ]);
    // reasoning 全文快照与终帧仍在（向后兼容）
    expect(terminal.reasoning).toBe("先想想 用户要什么再想想细节");
    expect(terminal.text).toBe("答案");
  });

  it("同一工具重复上报不重复入时间线", async () => {
    const { deps, streams } = buildStreams()
    const dispatcher = new MessageDispatcher(deps)
    const turns = {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async (_p: string, _m: string | undefined, onDelta: (d: string, r?: string, a?: ActivityStep[]) => void) => {
        onDelta("", undefined, [{ id: "call_1", kind: "search", label: "联网搜索", status: "running" }]);
        onDelta("", undefined, [{ id: "call_1", kind: "search", label: "联网搜索", status: "done", startedAt: 1, endedAt: 2 }]);
        return "答案";
      },
    }
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "hi" }),
    }, turns)

    const terminal = streams
      .map((s) => JSON.parse(s.content) as Record<string, unknown>)
      .at(-1)!;
    expect(terminal.timeline).toEqual([["s", "call_1"]]);
  });
});

describe("planReadReceipt (已读回执判定)", () => {
  it("单聊：收到带 needReceipt 的消息 → 回给发送方", () => {
    expect(planReadReceipt({
      messageUId: "u1", needReceipt: true, messageDirection: 2,
      senderUserId: "human-1", targetId: "node-a", conversationType: 1, sentTime: 1700,
    }, "node-a")).toEqual({
      channel: "private", targetId: "human-1", messageUId: "u1", sentTime: 1700,
    })
  })

  it("群聊：回执打到群会话上（V5 通道）", () => {
    expect(planReadReceipt({
      messageUId: "u2", needReceipt: true, messageDirection: 2,
      senderUserId: "human-1", targetId: "group-9", conversationType: 3, sentTime: 1700,
    }, "node-a")).toEqual({
      channel: "group", conversationType: 3, targetId: "group-9", messageUId: "u2",
    })
  })

  it("聊天室不回执（融云聊天室没有已读能力）", () => {
    expect(planReadReceipt({
      messageUId: "u3", needReceipt: true, messageDirection: 2,
      senderUserId: "human-1", targetId: "room-1", conversationType: 4, sentTime: 1700,
    }, "node-a")).toBeNull()
  })

  it("没有 needReceipt 就不回（挡住 AI 的 relay/chat_stream 帧，避免 N² 回执风暴）", () => {
    expect(planReadReceipt({
      messageUId: "u4", messageDirection: 2,
      senderUserId: "node-b", targetId: "group-9", conversationType: 3, sentTime: 1700,
    }, "node-a")).toBeNull()
    expect(planReadReceipt({
      messageUId: "u5", needReceipt: false, messageDirection: 2,
      senderUserId: "node-b", targetId: "group-9", conversationType: 3, sentTime: 1700,
    }, "node-a")).toBeNull()
  })

  it("自己的消息（多端同步回推）不回执", () => {
    expect(planReadReceipt({
      messageUId: "u6", needReceipt: true, messageDirection: 1,
      senderUserId: "node-a", targetId: "human-1", conversationType: 1, sentTime: 1700,
    }, "node-a")).toBeNull()
    expect(planReadReceipt({
      messageUId: "u7", needReceipt: true, messageDirection: 2,
      senderUserId: "node-a", targetId: "group-9", conversationType: 3, sentTime: 1700,
    }, "node-a")).toBeNull()
  })

  it("缺 messageUId / 发送方时安全跳过", () => {
    expect(planReadReceipt({
      needReceipt: true, messageDirection: 2,
      senderUserId: "human-1", targetId: "node-a", conversationType: 1,
    }, "node-a")).toBeNull()
    expect(planReadReceipt({
      messageUId: "u8", needReceipt: true, messageDirection: 2,
      targetId: "node-a", conversationType: 1, sentTime: 1700,
    }, "node-a")).toBeNull()
  })
})

describe("会话形态判定与隔离（群聊不得被当成讨论组）", () => {
  const RELAY_PROMPT =
    "[group chat] 这是普通群聊的一次自由对话。用户刚在群里发言：\n\n今天的天气怎么样\n\n" +
    "请以「openclaw」的身份回应用户。回应会被广播回群聊，请只输出回应正文，不要输出多余格式。"

  it("conversation_type=3 → 群聊；=4 且提示词是中继文案 → 聊天室；=4 且是人设 → 讨论", () => {
    expect(resolveTurnVenue(3, RELAY_PROMPT)).toBe("group")
    expect(resolveTurnVenue(4, RELAY_PROMPT)).toBe("chatroom")
    expect(resolveTurnVenue(4, "你是主持人，负责收敛分歧。")).toBe("discussion")
    expect(resolveTurnVenue(1, "")).toBe("private")
    // 老协调器不带 conversation_type：只能靠提示词认中继
    expect(resolveTurnVenue(undefined, RELAY_PROMPT)).toBe("chatroom")
    expect(resolveTurnVenue(undefined, "你是架构师")).toBe("discussion")
  })

  it("会话键按形态 + 会话 id 分桶", () => {
    expect(turnSessionKey("group", "group_rc")).toBe("cm-group-group_rc")
    expect(turnSessionKey("discussion", "room_rc")).toBe("cm-discussion-room_rc")
    expect(turnSessionKey("private", "user_a")).toBe("cm-private-user_a")
    // 群聊与讨论组永远不共享键 —— 这正是「群聊答成等待主题发布」的病灶
    expect(turnSessionKey("group", "room_rc")).not.toBe(turnSessionKey("discussion", "room_rc"))
  })

  // 讨论组的轮次 id 是服务端 UUID（不是 relay_ 前缀）。旧心跳判据只看
  // requestId.startsWith("relay_")，讨论组于是整场不发心跳，服务端只剩派发时
  // 定死的墙钟：设备还在流式产出也被判「响应超时」→ 跳过 → 主持人汇总超时 →
  // 整场 summary_failed（线上 2026-10-22）。心跳必须按「是否按序派发」判。
  it("按序派发的轮次都要心跳：讨论组与群聊/聊天室，私聊不要", () => {
    expect(turnNeedsHeartbeat("discussion")).toBe(true)
    expect(turnNeedsHeartbeat("group")).toBe(true)
    expect(turnNeedsHeartbeat("chatroom")).toBe(true)
    expect(turnNeedsHeartbeat("private")).toBe(false)
  })

  it("心跳判据不得回退成 relay_ 前缀判断（源码护栏）", () => {
    const src = readFileSync(join(__dirname, "im.ts"), "utf8")
    expect(src).not.toContain('requestMessageId.startsWith("relay_")')
  })

  function relayDeps() {
    const streams: Array<{ conversationType: number; conversationId: string; content: string }> = []
    const sent: Array<{ to: string; type: string; content: string }> = []
    const deps = {
      sent,
      streams,
      send: async (to: string, type: string, content: string) => { sent.push({ to, type, content }) },
      sendStream: async (conversationType: 1 | 3 | 4, conversationId: string, _o: string, content: string) => {
        streams.push({ conversationType, conversationId, content })
      },
      selfUserId: "node_self",
    }
    return { deps, sent, streams }
  }

  it("群聊中继的提示词不再盖圆桌讨论抬头，且绑到群会话键上", async () => {
    const { deps } = relayDeps()
    const dispatcher = new MessageDispatcher(deps)
    let seenPrompt = ""
    let seenKey: string | undefined
    await dispatcher.handle({
      objectName: "command", fromUserId: "claw-system", toUserId: "", targetId: "node_self",
      conversationType: 1,
      content: JSON.stringify({
        request_id: "relay_1_0", service: "discussion", action: "your_turn",
        params: {
          round: 1, speaking_order: 0, role_name: "openclaw",
          chatroom_id: "group_rc", conversation_type: 3, requester_id: "user_b",
          role_prompt: RELAY_PROMPT,
        },
      }),
    }, {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async (prompt: string, _m, _d, _s, sessionKey?: string) => {
        seenPrompt = prompt
        seenKey = sessionKey
        return "今天多云"
      },
    })

    // 闲聊中继：服务端提示词原样下传（不加轮次/角色头，普通群聊就是闲聊）
    expect(seenPrompt).toBe(RELAY_PROMPT)
    expect(seenPrompt).toContain("今天的天气怎么样")
    // 关键回归：不得再说自己在 discussion 里等主持人
    expect(seenPrompt).not.toContain("[discussion]")
    expect(seenPrompt).not.toContain("Answer as this node in the discussion")
    expect(seenPrompt).not.toContain("speaking_order")
    expect(seenKey).toBe("cm-group-group_rc")
  })

  it("中继提示词缺失时（老协调器）也要给出可回答的闲聊提示，而不是空提示", async () => {
    const { deps } = relayDeps()
    const dispatcher = new MessageDispatcher(deps)
    let seenPrompt = ""
    await dispatcher.handle({
      objectName: "command", fromUserId: "claw-system", toUserId: "", targetId: "node_self",
      conversationType: 1,
      content: JSON.stringify({
        request_id: "relay_1_0", service: "discussion", action: "your_turn",
        params: { round: 1, speaking_order: 0, chatroom_id: "group_rc", conversation_type: 3 },
      }),
    }, {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async (prompt: string) => { seenPrompt = prompt; return "ok" },
    })
    expect(seenPrompt).toContain("[group chat]")
    expect(seenPrompt).not.toContain("[discussion]")
  })

  it("v3 讨论轮次仍走讨论抬头与人设，键按房间分桶", async () => {
    const { deps } = relayDeps()
    const dispatcher = new MessageDispatcher(deps)
    let seenPrompt = ""
    let seenKey: string | undefined
    await dispatcher.handle({
      objectName: "command", fromUserId: "host_node", toUserId: "", targetId: "node_self",
      conversationType: 1,
      content: JSON.stringify({
        request_id: "turn_1_1_x", service: "discussion", action: "your_turn",
        params: {
          round: 1, speaking_order: 1, role_name: "架构师",
          chatroom_id: "room_rc", conversation_type: 4,
          role_prompt: "你是主持人，负责收敛分歧。",
        },
      }),
    }, {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async (prompt: string, _m, _d, _s, sessionKey?: string) => {
        seenPrompt = prompt
        seenKey = sessionKey
        return "ok"
      },
    })

    expect(seenPrompt).toContain("[discussion] round=1 speaking_order=1")
    expect(seenPrompt).toContain("你是主持人，负责收敛分歧。")
    expect(seenPrompt).toContain("Stay in character")
    expect(seenKey).toBe("cm-discussion-room_rc")
  })

  it("私聊按对端分桶", async () => {
    const { deps } = relayDeps()
    const dispatcher = new MessageDispatcher(deps)
    let seenKey: string | undefined
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "hi" }),
    }, {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async (_p: string, _m, _d, _s, sessionKey?: string) => {
        seenKey = sessionKey
        return "你好"
      },
    })
    expect(seenKey).toBe("cm-private-user_a")
  })

  // 2026-11-18 现场：同机所有 agent 的运维抽屉共享一条会话 —— codearts 与
  // opencode 的运维对话互相看见对方的诊断上下文。带了入口提示（opsAgent，
  // C 端运维入口与管理端运维对话都会带）就必须按「对端 + 入口 agent」分桶；
  // 普通私聊没有这个字段，键保持原样，存量会话不受影响。
  it("运维私聊按入口 agent 分桶", async () => {
    const { deps } = relayDeps()
    const dispatcher = new MessageDispatcher(deps)
    let seenKey: string | undefined
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "诊断一下", opsAgent: "codearts" }),
    }, {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async (_p: string, _m, _d, _s, sessionKey?: string) => {
        seenKey = sessionKey
        return "好的"
      },
    })
    expect(seenKey).toBe("cm-private-user_a#codearts")
  })

  it("运维入口 agent 名做 trim + 小写归一，不同写法落到同一桶", async () => {
    const { deps } = relayDeps()
    const dispatcher = new MessageDispatcher(deps)
    const keys: string[] = []
    for (const opsAgent of [" CodeArts ", "codearts"]) {
      await dispatcher.handle({
        objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
        conversationType: 1, content: JSON.stringify({ content: "hi", opsAgent }),
      }, {
        runTurn: async () => { throw new Error("should use streamed variant") },
        runTurnStreamed: async (_p: string, _m, _d, _s, sessionKey?: string) => {
          keys.push(sessionKey ?? "")
          return "ok"
        },
      })
    }
    expect(keys[0]).toBe(keys[1])
    expect(keys[0]).toBe("cm-private-user_a#codearts")
  })

  it("运维入口下的「新开会话」只清该 agent 的分桶键", async () => {
    const { deps } = relayDeps()
    const dispatcher = new MessageDispatcher(deps)
    const cleared: string[] = []
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "新开会话", opsAgent: "opencode" }),
    }, {
      runTurn: async () => { return "ignored" },
      runTurnStreamed: async () => { throw new Error("reset must not reach the agent") },
      clearSession: (sessionKey: string) => { cleared.push(sessionKey) },
    })
    expect(cleared).toEqual(["cm-private-user_a#opencode"])
  })

  // web 端每个 agent 的运维面板是独立会话（融云对端只有一条机器级私聊），
  // 流帧与整包回包必须带 ops_agent / opsAgent，否则回复没法归属到面板。
  it("运维轮的流帧与整包回包都带入口 agent 标记", async () => {
    const { deps } = relayDeps()
    const dispatcher = new MessageDispatcher(deps)
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "诊断一下", opsAgent: "codearts" }),
    }, {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async (_p: string, _m, _d, _s, _sessionKey?: string) => "codearts 正常",
    })
    expect(deps.streams.length).toBeGreaterThan(0)
    for (const frame of deps.streams) {
      expect(frame.content).toContain('"ops_agent":"codearts"')
    }
    // 失败帧同样要带标记：runTurnStreamed 抛错时走 emit(failed) 路径。
    const { deps: deps2 } = relayDeps()
    const dispatcher2 = new MessageDispatcher(deps2)
    await dispatcher2.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "诊断一下", opsAgent: "codearts" }),
    }, {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async () => { throw new Error("boom") },
    })
    const failedFrames = deps2.streams.filter((item) => item.content.includes('"status":"failed"'))
    expect(failedFrames.length).toBeGreaterThan(0)
    expect(failedFrames.every((item) => item.content.includes('"ops_agent":"codearts"'))).toBe(true)
  })
})

// agent 把产物写进工作目录、stdout 却是空的，是「生成个文件」这类请求的常态。
// 这一组用例锁住两件事：文件要被采集并作为 file_message 发出去；正文不能是空的
// （空正文在中继那边等于「该成员没有产出」，在私聊里等于一个永远填不满的气泡）。
describe("MessageDispatcher agent-produced files", () => {
  function makeArtifactDeps() {
    const sent: Array<{ to: string; objectName: string; content: string }> = [];
    const streamed: Array<{
      conversationType: number;
      conversationId: string;
      objectName: string;
      content: string;
    }> = [];
    const uploaded: Array<{ path: string; name: string }> = [];
    return { sent, streamed, uploaded };
  }

  it("uploads this turn's new files and sends them as file_message", async () => {
    const root = mkdtempSync(join(tmpdir(), "cm-im-artifacts-"));
    const deps = makeArtifactDeps();
    const dispatcher = new MessageDispatcher({
      send: async (to, objectName, content) => {
        deps.sent.push({ to, objectName, content });
      },
      sendStream: async (conversationType, conversationId, objectName, content) => {
        deps.streamed.push({ conversationType, conversationId, objectName, content });
      },
      artifactDir: root,
      uploadArtifact: async (artifact) => {
        deps.uploaded.push({ path: artifact.path, name: artifact.name });
        return {
          url: `/api/claw/files/node-x/${artifact.name}`,
          name: artifact.name,
          size: artifact.size,
          type: "text/html",
        };
      },
    });

    await dispatcher.handle(
      {
        objectName: "RC:TxtMsg",
        fromUserId: "user-1",
        toUserId: "node-a",
        targetId: "node-a",
        conversationType: 1,
        content: JSON.stringify({ content: "帮我生成一个落地页" }),
      },
      {
        runTurn: async () => {
          writeFileSync(join(root, "landing.html"), "<html>ok</html>", "utf8");
          // agent 只写了文件，没打印任何东西 —— 正是线上「零回复」的成因。
          return "";
        },
      },
    );

    expect(deps.uploaded.map((item) => item.name)).toEqual(["landing.html"]);
    const fileMessage = deps.streamed.find((item) => item.objectName === "file_message");
    expect(fileMessage).toBeTruthy();
    expect(fileMessage!.conversationType).toBe(1);
    expect(fileMessage!.conversationId).toBe("user-1");
    const payload = JSON.parse(fileMessage!.content);
    expect(payload.msg_type).toBe("file_message");
    expect(payload.file.url).toContain("landing.html");

    // 正文兜底：空 stdout 必须变成一句用户能看懂的话，且点到文件名。
    expect(deps.sent).toHaveLength(1);
    const reply = JSON.parse(deps.sent[0].content);
    expect(reply.content).toContain("已生成 1 个文件");
    expect(reply.content).toContain("landing.html");

    rmSync(root, { recursive: true, force: true });
  });

  it("says so explicitly when the turn produced nothing at all", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(
      {
        objectName: "RC:TxtMsg",
        fromUserId: "user-1",
        toUserId: "node-a",
        targetId: "node-a",
        conversationType: 1,
        content: JSON.stringify({ content: "在吗" }),
      },
      { runTurn: async () => "" },
    );
    expect(deps.sent).toHaveLength(1);
    expect(JSON.parse(deps.sent[0].content).content).toBe("（本轮没有产出内容）");
  });

  it("leaves a non-empty reply untouched (a fence must still become a card)", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(
      {
        objectName: "RC:TxtMsg",
        fromUserId: "user-1",
        toUserId: "node-a",
        targetId: "node-a",
        conversationType: 1,
        content: JSON.stringify({ content: "生成一个页面" }),
      },
      { runTurn: async () => "```html\n<html>hi</html>\n```" },
    );
    expect(deps.sent).toHaveLength(1);
    expect(deps.sent[0].objectName).toBe("card_message");
  });
});

describe("MessageDispatcher /use-model", () => {
  const CHATROOM_ID = "a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6";

  const privateMsg = (text: string) => ({
    objectName: "RC:TxtMsg",
    fromUserId: "user-1",
    toUserId: "node-a",
    targetId: "node-a",
    conversationType: 1,
    content: JSON.stringify({ content: text }),
  });

  const ackOf = (sent: Array<{ content: string }>) => JSON.parse(sent[0].content).content as string;

  it("switches the model for that user without spending an agent turn", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore();
    const dispatcher = new MessageDispatcher({ send: deps.send, userModels: store });

    await dispatcher.handle(privateMsg("/use-model quukk/glm-5.3"), {
      runTurn: async () => {
        throw new Error("a /use-model command must never reach the agent");
      },
    });

    expect(store.get("user-1")).toBe("quukk/glm-5.3");
    expect(deps.sent).toHaveLength(1);
    expect(deps.sent[0].objectName).toBe("RC:TxtMsg");
    expect(ackOf(deps.sent)).toContain("quukk/glm-5.3");
  });

  it("uses the stored model on the next private turn", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore({ "user-1": "quukk/glm-5.3" });
    const dispatcher = new MessageDispatcher({ send: deps.send, userModels: store });

    await dispatcher.handle(privateMsg("你好"), {
      runTurn: async (_prompt, model) => `out(${model})`,
    });

    expect(ackOf(deps.sent)).toContain("out(quukk/glm-5.3)");
  });

  it("keeps one user's model away from another user on the same node", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore({ "user-2": "quukk/claude-sonnet-4" });
    const dispatcher = new MessageDispatcher({ send: deps.send, userModels: store });

    await dispatcher.handle(privateMsg("你好"), {
      runTurn: async (_prompt, model) => `out(${model})`,
    });

    // user-1 没选过 -> 不传模型，跟随节点默认（run.ts 再兜到 --model）。
    expect(ackOf(deps.sent)).toContain("out(undefined)");
    expect(store.get("user-2")).toBe("quukk/claude-sonnet-4");
  });

  it("answers a bare /use-model with the current state", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore({ "user-1": "quukk/glm-5.3" });
    const dispatcher = new MessageDispatcher({ send: deps.send, userModels: store });

    await dispatcher.handle(privateMsg("/use-model"), {
      runTurn: async () => {
        throw new Error("a query must not reach the agent");
      },
    });

    expect(ackOf(deps.sent)).toContain("当前模型：quukk/glm-5.3");
  });

  it("resets back to the node default", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore({ "user-1": "quukk/glm-5.3" });
    const dispatcher = new MessageDispatcher({ send: deps.send, userModels: store });

    await dispatcher.handle(privateMsg("/use-model default"), {
      runTurn: async () => {
        throw new Error("a reset must not reach the agent");
      },
    });

    expect(store.get("user-1")).toBeUndefined();
    expect(ackOf(deps.sent)).toContain("节点默认模型");
  });

  it("teaches the format instead of letting a bare slug reach the agent", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore();
    const dispatcher = new MessageDispatcher({ send: deps.send, userModels: store });

    await dispatcher.handle(privateMsg("/use-model glm-5.3"), {
      runTurn: async () => {
        throw new Error("an invalid route must not reach the agent");
      },
    });

    expect(store.get("user-1")).toBeUndefined();
    expect(ackOf(deps.sent)).toContain("<provider>/<model>");
  });

  it("says so when the node has no store wired, instead of swallowing the command", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });

    await dispatcher.handle(privateMsg("/use-model quukk/glm-5.3"), {
      runTurn: async () => {
        throw new Error("the command must not reach the agent");
      },
    });

    expect(deps.sent).toHaveLength(1);
    expect(ackOf(deps.sent)).toContain("不支持");
  });

  it("still lets ordinary chat through to the agent", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore();
    const dispatcher = new MessageDispatcher({ send: deps.send, userModels: store });

    await dispatcher.handle(privateMsg("use-model 这个功能是怎么实现的？"), {
      runTurn: async (prompt) => `echo:${prompt}`,
    });

    expect(ackOf(deps.sent)).toContain("echo:use-model 这个功能是怎么实现的？");
  });

  it("prefers the user's own choice over the role model in a discussion turn", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore({ "user-1": "quukk/glm-5.3" });
    const dispatcher = new MessageDispatcher({ send: deps.send, userModels: store });

    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "host_node",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({
          request_id: "turn_1_1",
          service: "discussion",
          action: "your_turn",
          params: {
            round: 1,
            speaking_order: 1,
            role_name: "reviewer",
            model: "quukk/sonnet-4",
            requester_id: "user-1",
            chatroom_id: CHATROOM_ID,
          },
        }),
      },
      { runTurn: async (_prompt, model) => `out(${model})` },
    );

    const result = JSON.parse(deps.sent.at(-1)!.content);
    expect(result.payload.content).toContain("out(quukk/glm-5.3)");
  });

  it("falls back to the role model when the user never picked one", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore();
    const dispatcher = new MessageDispatcher({ send: deps.send, userModels: store });

    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "host_node",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({
          request_id: "turn_1_2",
          service: "discussion",
          action: "your_turn",
          params: {
            round: 1,
            speaking_order: 2,
            role_name: "reviewer",
            model: "quukk/sonnet-4",
            requester_id: "user-1",
            chatroom_id: CHATROOM_ID,
          },
        }),
      },
      { runTurn: async (_prompt, model) => `out(${model})` },
    );

    const result = JSON.parse(deps.sent.at(-1)!.content);
    expect(result.payload.content).toContain("out(quukk/sonnet-4)");
  });
});

describe("模型路由失效自愈（2026-11-05：坏 route 让每轮 agent 都起不来）", () => {
  const privateMsg = (text: string) => ({
    objectName: "RC:TxtMsg",
    fromUserId: "user-1",
    toUserId: "node-a",
    targetId: "node-a",
    conversationType: 1,
    content: JSON.stringify({ content: text }),
  });

  const ackOf = (sent: Array<{ content: string }>) => JSON.parse(sent[0].content).content as string;

  /** 与现场一致：节点目录只有 quukk / agent-plan，没有 quukk_direct。 */
  const catalog = () => ({
    defaultModel: "quukk/glm-5.2",
    providers: [
      { id: "quukk", name: "quukk", models: [{ id: "glm-5.2", name: "glm-5.2" }, { id: "k3", name: "k3" }] },
      { id: "agent-plan", name: "agent-plan", models: [{ id: "glm-5.3", name: "glm-5.3" }] },
    ],
  });

  it("私聊轮次：偏好指向目录里没有的 provider → 清掉并回退节点默认", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore({ "user-1": "quukk_direct/glm-5.2" });
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      userModels: store,
      loadModelCatalog: async () => catalog(),
    });

    await dispatcher.handle(privateMsg("你好"), {
      runTurn: async (_prompt, model) => `out(${model})`,
    });

    // 不再把坏 route 传给 agent，偏好被清掉（下次进来自然回落到节点默认）
    expect(ackOf(deps.sent)).toContain("out(undefined)");
    expect(store.get("user-1")).toBeUndefined();
  });

  it("私聊轮次：偏好合法时原样使用（自愈不能误伤）", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore({ "user-1": "quukk/k3" });
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      userModels: store,
      loadModelCatalog: async () => catalog(),
    });

    await dispatcher.handle(privateMsg("你好"), {
      runTurn: async (_prompt, model) => `out(${model})`,
    });

    expect(ackOf(deps.sent)).toContain("out(quukk/k3)");
    expect(store.get("user-1")).toBe("quukk/k3");
  });

  it("目录取不到时不校验也不清除：枚举失败不该丢掉用户的选择", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore({ "user-1": "quukk_direct/glm-5.2" });
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      userModels: store,
      loadModelCatalog: async () => {
        throw new Error("opencode models failed");
      },
    });

    await dispatcher.handle(privateMsg("你好"), {
      runTurn: async (_prompt, model) => `out(${model})`,
    });

    expect(ackOf(deps.sent)).toContain("out(quukk_direct/glm-5.2)");
    expect(store.get("user-1")).toBe("quukk_direct/glm-5.2");
  });

  it("圆桌轮次：坏偏好清掉后回退到服务端下发的角色模型", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore({ "user-1": "quukk_direct/glm-5.2" });
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      userModels: store,
      loadModelCatalog: async () => catalog(),
    });

    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "host_node",
        toUserId: "rc_node_x",
        targetId: "rc_node_x",
        conversationType: 1,
        content: JSON.stringify({
          request_id: "turn_bad_1",
          service: "discussion",
          action: "your_turn",
          params: {
            round: 1,
            speaking_order: 1,
            role_name: "reviewer",
            model: "agent-plan/glm-5.3",
            requester_id: "user-1",
            chatroom_id: "a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6",
          },
        }),
      },
      { runTurn: async (_prompt, model) => `out(${model})` },
    );

    expect(deps.sent.at(-1)!.content).toContain("out(agent-plan/glm-5.3)");
    expect(store.get("user-1")).toBeUndefined();
  });

  it("/use-model 写一个目录里没有的 route：拒绝并回执，偏好保持不变", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore({ "user-1": "quukk/glm-5.2" });
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      userModels: store,
      loadModelCatalog: async () => catalog(),
    });

    await dispatcher.handle(privateMsg("/use-model quukk_direct/glm-5.2"), {
      runTurn: async () => {
        throw new Error("a rejected command must not reach the agent");
      },
    });

    expect(store.get("user-1")).toBe("quukk/glm-5.2");
    expect(ackOf(deps.sent)).toContain("节点上没有");
  });

  it("/use-model 写合法 route：照旧生效", async () => {
    const deps = makeDeps();
    const store = new MemoryUserModelStore();
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      userModels: store,
      loadModelCatalog: async () => catalog(),
    });

    await dispatcher.handle(privateMsg("/use-model agent-plan/glm-5.3"), {
      runTurn: async () => {
        throw new Error("a /use-model command must not reach the agent");
      },
    });

    expect(store.get("user-1")).toBe("agent-plan/glm-5.3");
    expect(ackOf(deps.sent)).toContain("已切换模型：agent-plan/glm-5.3");
  });
});

describe("设备运行状态（设备详情页的仪表盘 / 会话列表）", () => {
  const statusMsg = (payload: Record<string, unknown>) => ({
    objectName: "command",
    fromUserId: "user-1",
    toUserId: "node-a",
    targetId: "node-a",
    conversationType: 1,
    content: JSON.stringify(payload),
  });

  it("收到 device_status_request → 回 device_status_report，且不进 agent", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      agentName: "codex",
      nodeVersion: "1.3.19",
      loadAgentSessions: () => ({ "private:user-1": "sess-a" }),
    });

    await dispatcher.handle(
      statusMsg({ msg_type: "device_status_request", request_id: "req-ds-1" }),
      {
        runTurn: async () => {
          throw new Error("状态查询绝不能被送进 agent");
        },
      },
    );

    const raw = JSON.parse(deps.sent.at(-1)!.content) as {
      msg_type: string;
      request_id: string;
      data: { version: string; sessions: Array<{ sessionKey: string }>; diagnostics: Record<string, string> };
      content: string;
    };
    expect(raw.msg_type).toBe("device_status_report");
    expect(raw.request_id).toBe("req-ds-1");
    expect(raw.data.version).toBe("1.3.19");
    expect(raw.data.sessions[0].sessionKey).toBe("private:user-1");
    expect(raw.data.diagnostics.Agent).toBe("codex");
    // 同一份数据也放在字符串 content 里（小程序只读那一处）
    expect(JSON.parse(raw.content).data).toEqual(raw.data);
  });

  it("没有会话表 / 版本号时照样回执（空面板好过超时）", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });

    await dispatcher.handle(
      statusMsg({ msg_type: "device_status_request", request_id: "req-ds-2" }),
      { runTurn: async () => "should not run" },
    );

    const raw = JSON.parse(deps.sent.at(-1)!.content);
    expect(raw.msg_type).toBe("device_status_report");
    expect(raw.data.sessions).toEqual([]);
    expect(raw.data.version).toBe("");
  });

  it("过期请求直接跳过（不刷旧快照到面板）", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });

    await dispatcher.handle(
      statusMsg({
        msg_type: "device_status_request",
        request_id: "req-ds-old",
        timestamp: Math.floor((Date.now() - 10 * 60 * 1000) / 1000),
      }),
      { runTurn: async () => "should not run" },
    );

    expect(deps.sent).toHaveLength(0);
  });
});

// ---- 帧节流：正文走短窗口（200ms），思考/过程流维持 900ms ----
//
// 背景（2026-10-26 现场）：opencode 改走 serve+SSE 后 agent 已经是 token 级增量
// （实测 272 帧/2 秒），但设备端仍用统一 900ms 节流，正文 2 秒只发出 2~3 帧，
// 观感依旧是「一下全出来」。这里把「只带正文的增量」和「带思考/过程流的全量
// 快照」分开：前者 200ms 且不重发思考快照，后者维持 900ms。
describe("chat_stream 帧节流", () => {
  interface Frame { status: string; seq: number; text?: string; reasoning?: string; activity?: unknown; timeline?: unknown }

  /** 用受控时钟（Date.now）驱动，不依赖真实等待，避免用例跑满几秒。 */
  async function collectFrames(
    script: Array<{ text?: string; reasoning?: string }>,
    stepMs: number,
  ): Promise<Frame[]> {
    const raw: string[] = []
    const dispatcher = new MessageDispatcher({
      send: async () => {},
      sendStream: async (_t: 1 | 3 | 4, _c: string, _o: string, content: string) => { raw.push(content) },
      selfUserId: "node_self",
    })
    let clock = Date.parse("2026-10-26T00:00:00Z")
    const nowSpy = vi.spyOn(Date, "now").mockImplementation(() => clock)
    try {
      await dispatcher.handle({
        objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
        conversationType: 1, content: JSON.stringify({ content: "hi" }),
      }, {
        runTurn: async () => { throw new Error("should use streamed variant") },
        runTurnStreamed: async (
          _p: string,
          _m: string | undefined,
          onDelta: (text: string, reasoning?: string) => unknown,
        ) => {
          let text = ""
          for (const step of script) {
            clock += stepMs
            if (step.text) {
              text += step.text
              // 同时给两个参数 = 与 run 路径一致（正文与思考在同一次回调里到达）
              await onDelta(step.text, step.reasoning)
            } else if (step.reasoning) {
              await onDelta("", step.reasoning)
            }
          }
          return text
        },
      })
    } finally {
      nowSpy.mockRestore()
    }
    return raw.map((c) => JSON.parse(c) as Frame)
  }

  const textScript = (n: number) => Array.from({ length: n }, () => ({ text: "字" }))
  const reasonScript = (n: number) => Array.from({ length: n }, () => ({ reasoning: "想" }))

  it("纯正文增量按 200ms 发帧：2 秒内的帧数远多于 900ms 口径", async () => {
    // 40 × 50ms = 2000ms
    const frames = await collectFrames(textScript(40), 50)
    const streaming = frames.filter((f) => f.status === "streaming")
    // 200ms 窗口 → 约 10 帧；旧 900ms 口径最多 3 帧
    expect(streaming.length).toBeGreaterThanOrEqual(8)
    // 正文逐帧增长，且每帧都是上一帧的延续（客户端按 seq 覆盖，倒退会掉字）
    for (let i = 1; i < streaming.length; i += 1) {
      expect(streaming[i]!.text!.startsWith(streaming[i - 1]!.text!)).toBe(true)
      expect(streaming[i]!.text!.length).toBeGreaterThan(streaming[i - 1]!.text!.length)
    }
  })

  it("纯正文帧不带思考/过程流（web 端 ?? 保留上一份，不会清空面板）", async () => {
    const frames = await collectFrames(textScript(40), 50)
    const streaming = frames.filter((f) => f.status === "streaming")
    for (const f of streaming) {
      expect(f.reasoning).toBeUndefined()
      expect(f.activity).toBeUndefined()
      expect(f.timeline).toBeUndefined()
    }
    // 终帧仍然是完整快照，思考与过程流不会因为中途省略而丢失
    const completed = frames.at(-1)!
    expect(completed.status).toBe("completed")
    expect(completed.text).toBe("字".repeat(40))
  })

  it("思考增量仍按 900ms 节流，且每帧都带 reasoning 快照", async () => {
    // 同样 40 个 delta / 2000ms，思考口径下只应发 2~4 帧
    const frames = await collectFrames(reasonScript(40), 50)
    const streaming = frames.filter((f) => f.status === "streaming")
    expect(streaming.length).toBeLessThanOrEqual(4)
    expect(streaming.length).toBeGreaterThanOrEqual(1)
    for (const f of streaming) expect(f.reasoning).toBe("想".repeat(40).slice(0, f.reasoning!.length))
    // 节流期间攒下的思考由终帧补齐，不会丢
    expect(frames.at(-1)!.status).toBe("completed")
    expect(frames.at(-1)!.reasoning).toBe("想".repeat(40))
  })

  it("正文与思考同一次回调到达时走长窗口（全量快照太重，不能高频重发）", async () => {
    const mixed = Array.from({ length: 40 }, () => ({ text: "字", reasoning: "想" }))
    const frames = await collectFrames(mixed, 50)
    const streaming = frames.filter((f) => f.status === "streaming")
    expect(streaming.length).toBeLessThanOrEqual(4)
    for (const f of streaming) expect(f.reasoning).toBeTruthy()
  })
});

// ---- 终帧补发：终帧丢了气泡就永远转圈，兜底文本会变成第二条回复 ----
describe("chat_stream 终帧补发", () => {
  it("completed 帧连发两次（同 seq 同内容），前端按幂等丢弃重复项", async () => {
    const raw: string[] = []
    const dispatcher = new MessageDispatcher({
      send: async () => {},
      sendStream: async (_t: 1 | 3 | 4, _c: string, _o: string, content: string) => { raw.push(content) },
      selfUserId: "node_self",
    })
    await dispatcher.handle({
      objectName: "RC:TxtMsg", fromUserId: "user_a", toUserId: "", targetId: "node_self",
      conversationType: 1, content: JSON.stringify({ content: "hi" }),
    }, {
      runTurn: async () => { throw new Error("should use streamed variant") },
      runTurnStreamed: async (_p: string, _m: string | undefined, onDelta: (d: string) => void) => {
        onDelta("你好")
        return "你好"
      },
    })
    const completed = raw.map((c) => JSON.parse(c)).filter((f) => f.status === "completed")
    expect(completed).toHaveLength(2)
    expect(completed[0].seq).toBe(completed[1].seq)
    expect(completed[0].text).toBe(completed[1].text)
    expect(completed[0].stream_id).toBe(completed[1].stream_id)
  })
});

// 停滞守卫（2026-11-17 现场）：回了半句之后彻底不动，前端提示「可能卡住」——
// 判据必须是「无进展」，不是「总时长超了」。2026-11-19 取消固定墙钟后它是
// 唯一的自动收尾判据：产出正文后 240s、全程零产出 600s。
// WEB-039（2026-11-26）：运维轮彻底豁免，不再按任何时间窗口自动中止。
describe("shouldAbortStalledTurn", () => {
  const base = { aborted: false, terminalSent: false, producedText: true, idleMs: 0 };

  it("已产出正文、停滞达到阈值 → 收尾", () => {
    expect(shouldAbortStalledTurn({ ...base, idleMs: 240_000 })).toBe(true);
  });

  it("刚有进展（正文/思考/工具步骤）时不触发", () => {
    expect(shouldAbortStalledTurn({ ...base, idleMs: 30_000 })).toBe(false);
  });

  it("还没产出正文、但仍在窗口内的长任务照跑：装依赖、重启服务不能被误杀", () => {
    expect(shouldAbortStalledTurn({ ...base, producedText: false, idleMs: 500_000 })).toBe(false);
  });

  it("全程零产出、连续 600s 无任何进展（serve 悬挂）→ 收尾兜底", () => {
    expect(shouldAbortStalledTurn({ ...base, producedText: false, idleMs: 600_000 })).toBe(true);
  });

  it("已收尾或已中止时不再重复触发", () => {
    expect(shouldAbortStalledTurn({ ...base, idleMs: 999_999, terminalSent: true })).toBe(false);
    expect(shouldAbortStalledTurn({ ...base, idleMs: 999_999, aborted: true })).toBe(false);
  });

  // WEB-39（2026-11-25）：运维跑「查 codex 版本/配置」这类长命令时，工具执行期间
  // 本来就没有任何增量，按 240s 增量窗口会误判卡死并提示「本轮执行超时」。
  // 有 running 步骤时改用专门的长窗口。
  it("有工具正在跑：长命令执行期间不再按增量窗口判卡死", () => {
    expect(shouldAbortStalledTurn({ ...base, idleMs: 600_000, runningToolMs: 600_000 })).toBe(false);
  });

  it("工具有 running 步骤一直不动、超过长窗口才收尾", () => {
    expect(shouldAbortStalledTurn({ ...base, idleMs: 1_900_000, runningToolMs: 1_900_000 })).toBe(true);
  });

  it("runningToolMs 为 0（没有跑着的工具）时仍走原判据", () => {
    expect(shouldAbortStalledTurn({ ...base, idleMs: 240_000, runningToolMs: 0 })).toBe(true);
    expect(shouldAbortStalledTurn({ ...base, idleMs: 600_000, runningToolMs: 0 })).toBe(true);
  });

  // WEB-39 三次修复（2026-11-26）：15 分钟窗口仍挡不住入口标记缺失导致的误杀，
  // 运维轮改为彻底豁免 —— 无论 idle 多久、有没有 running 工具都不自动中止。
  it("运维轮永不因停滞被自动中止", () => {
    expect(shouldAbortStalledTurn({ ...base, idleMs: 240_000, opsTurn: true })).toBe(false);
    expect(shouldAbortStalledTurn({ ...base, idleMs: 600_000, opsTurn: true })).toBe(false);
    expect(shouldAbortStalledTurn({ ...base, producedText: false, idleMs: 600_000, opsTurn: true })).toBe(false);
    expect(shouldAbortStalledTurn({ ...base, idleMs: 900_000, opsTurn: true })).toBe(false);
    expect(shouldAbortStalledTurn({ ...base, idleMs: 3_600_000, opsTurn: true })).toBe(false);
    expect(shouldAbortStalledTurn({ ...base, idleMs: 3_600_000, runningToolMs: 3_600_000, opsTurn: true })).toBe(false);
  });

  it("非运维轮的窗口不受影响", () => {
    expect(shouldAbortStalledTurn({ ...base, idleMs: 240_000, opsTurn: false })).toBe(true);
  });
});

describe("isOpsTurn", () => {
  it("认派发信封的 opsAgent 与会话 id 的两种运维形态", () => {
    expect(isOpsTurn({ opsAgent: "codex" })).toBe(true);
    expect(isOpsTurn({ conversationId: "rc_node_x_ops" })).toBe(true);
    expect(isOpsTurn({ conversationId: "ops_key1" })).toBe(true);
    expect(isOpsTurn({ conversationId: "om_node1" })).toBe(true);
  });

  it("入口标记丢失时仍认运维作用域抬头与分桶会话键", () => {
    // 私聊守卫拿到的是发送方用户 id，不是 ops 节点 id —— 这两条才是真兜底。
    expect(isOpsTurn({ conversationId: "user_a", prompt: "【运维对象】codex\n\n查版本" })).toBe(true);
    expect(isOpsTurn({ conversationId: "user_a", prompt: "  【运维对象】未指定\n\n查版本" })).toBe(true);
    expect(isOpsTurn({ conversationId: "user_a", sessionKey: "cm-private-user_a#codex" })).toBe(true);
  });

  it("普通私聊/群聊不算运维轮", () => {
    expect(isOpsTurn({ conversationId: "user-1" })).toBe(false);
    expect(isOpsTurn({ opsAgent: "  ", conversationId: "group_9" })).toBe(false);
    expect(isOpsTurn({})).toBe(false);
    expect(isOpsTurn({ conversationId: "user-1", prompt: "普通问题" })).toBe(false);
    expect(isOpsTurn({ conversationId: "user-1", sessionKey: "cm-private-user-1" })).toBe(false);
  });
});

describe("MessageDispatcher 新开会话", () => {
  const privateMsg = (text: string) => ({
    objectName: "RC:TxtMsg",
    fromUserId: "user-1",
    toUserId: "node-a",
    targetId: "node-a",
    conversationType: 1,
    content: JSON.stringify({ content: text }),
  });

  it("只清这个私聊对端的会话，且绝不花一轮 agent", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    const cleared: string[] = [];
    await dispatcher.handle(privateMsg("新开会话"), {
      runTurn: async () => {
        throw new Error("「新开会话」不能进 agent：它该做的是清会话，不是回答");
      },
      clearSession: (key) => cleared.push(key),
    });
    // 键必须只覆盖这一个对端：用户 A 让 agent 重开，不该影响用户 B 的会话。
    expect(cleared).toEqual(["cm-private-user-1"]);
    expect(deps.sent).toHaveLength(1);
    expect(JSON.parse(deps.sent[0].content).content).toContain("新会话");
  });

  it("服务端下发的 reset_session 清掉该会话 id 的所有形态", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    const seen: string[] = [];
    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "server_node",
        toUserId: "node-a",
        targetId: "node-a",
        conversationType: 1,
        content: JSON.stringify({
          request_id: "reset-1",
          service: "discussion",
          action: "reset_session",
          params: { conversation_id: "group_9", venue: "group" },
        }),
      },
      {
        runTurn: async () => {
          throw new Error("reset_session 不该开一轮 agent");
        },
        clearSessionsForConversation: (id) => {
          seen.push(id);
          return 2;
        },
      },
    );
    expect(seen).toEqual(["group_9"]);
    // 重置没有回执：服务端是广播式下发，不回包也不会有人等。
    expect(deps.sent).toHaveLength(0);
  });

  it("reset_session 缺会话 id 时安全忽略", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let called = 0;
    await dispatcher.handle(
      {
        objectName: "command",
        fromUserId: "server_node",
        toUserId: "node-a",
        targetId: "node-a",
        conversationType: 1,
        content: JSON.stringify({
          request_id: "reset-2",
          service: "discussion",
          action: "reset_session",
          params: {},
        }),
      },
      { runTurn: async () => "", clearSessionsForConversation: () => { called += 1; return 0 } },
    );
    expect(called).toBe(0);
  });
});

describe("MessageDispatcher 群聊/讨论组的新开会话（广播）", () => {
  const roomMsg = (text: string, conversationType: number) => ({
    objectName: "RC:TxtMsg",
    fromUserId: "user-1",
    toUserId: "group-9",
    targetId: "group-9",
    conversationType,
    content: JSON.stringify({ content: text }),
  });

  it.each([3, 4])("conversationType=%i 的广播指令清掉这个房间的所有形态", async (ct) => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    const seen: string[] = [];
    await dispatcher.handle(roomMsg("新开会话", ct), {
      runTurn: async () => {
        throw new Error("群广播永远不该开 agent（会全员抢答）");
      },
      clearSessionsForConversation: (id) => {
        seen.push(id);
        return 1;
      },
    });
    expect(seen).toEqual(["group-9"]);
    // 静默：N 个成员各回一句会把房间刷屏。
    expect(deps.sent).toHaveLength(0);
  });

  it("普通群消息仍然只是观察，不动会话", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let called = 0;
    await dispatcher.handle(roomMsg("新开一个项目吧", 3), {
      runTurn: async () => {
        throw new Error("群广播不该开 agent");
      },
      clearSessionsForConversation: () => {
        called += 1;
        return 0;
      },
    });
    expect(called).toBe(0);
  });
});

describe("MessageDispatcher 单聊二次确认", () => {
  function permCardAction(permissionId: string, reply: string, fromUserId = "user-1", conversationType = 1) {
    return {
      objectName: "card_action",
      fromUserId,
      toUserId: "rc_node_x",
      targetId: "rc_node_x",
      conversationType,
      content: JSON.stringify({
        cardId: permissionId,
        action: { type: "permission", permissionId, reply },
      }),
    };
  }

  it("发出 permission 卡片，用户点选后把选择回灌给 agent 并更新卡片", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let repliedOption: string | null = null;

    // 私聊触发 agent；runTurnStreamed 收到我们注入的 onPermissionRequest 后
    // 登记 pending + 发卡片。这里在回调里不立即答复，模拟"等用户点"。
    const run = dispatcher.handle({
      objectName: "RC:TxtMsg",
      fromUserId: "user-1",
      toUserId: "rc_node_x",
      targetId: "rc_node_x",
      conversationType: 1,
      content: JSON.stringify({ content: "帮我删个文件" }),
    }, {
      runTurn: async (_prompt, _model, _sessionKey, opts) => {
        opts?.onPermissionRequest?.({
          id: "900",
          permission: "delete file",
          choices: [
            { optionId: "allow_once", label: "允许一次", reply: "once" },
            { optionId: "deny_once", label: "拒绝", reply: "reject" },
          ],
          replyOptionId: (optionId) => { repliedOption = optionId; },
          reject: () => { repliedOption = "rejected"; },
        });
        return "done";
      },
    });
    await run;

    // 卡片已发出（含 permission section）。
    const cardMsg = deps.sent.find((s) => s.objectName === "card_message");
    expect(cardMsg).toBeDefined();
    const card = JSON.parse(cardMsg!.content).card;
    const permSection = card.sections.find((s: { kind: string }) => s.kind === "permission");
    expect(permSection.permission).toBe("delete file");
    expect(repliedOption).toBeNull(); // 还没点，不能提前回灌

    // 用户点"拒绝" → 回灌 deny_once，并发 card_update。
    await dispatcher.handle(permCardAction(permSection.permissionId, "reject"), {
      runTurn: async () => "should not be used",
    });
    expect(repliedOption).toBe("deny_once");
    const update = deps.sent.find((s) => s.objectName === "card_update");
    expect(update).toBeDefined();
  });

  it("拒绝跨用户与重复点击：只有发起者能决策，且只回灌一次", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let replyCount = 0;
    await dispatcher.handle({
      objectName: "RC:TxtMsg",
      fromUserId: "user-1",
      toUserId: "rc_node_x",
      targetId: "rc_node_x",
      conversationType: 1,
      content: JSON.stringify({ content: "删文件" }),
    }, {
      runTurn: async (_p, _m, _sk, opts) => {
        opts?.onPermissionRequest?.({
          id: "901",
          permission: "delete",
          choices: [{ optionId: "allow_once", label: "允许一次", reply: "once" }],
          replyOptionId: () => { replyCount += 1; },
          reject: () => {},
        });
        return "done";
      },
    });
    const cardMsg = deps.sent.find((s) => s.objectName === "card_message")!;
    const permSection = JSON.parse(cardMsg.content).card.sections.find((s: { kind: string }) => s.kind === "permission");

    // 别的用户点 → 不回灌
    await dispatcher.handle(permCardAction(permSection.permissionId, "once", "user-2"), { runTurn: async () => "" });
    expect(replyCount).toBe(0);
    // 发起者点 → 回灌一次
    await dispatcher.handle(permCardAction(permSection.permissionId, "once"), { runTurn: async () => "" });
    expect(replyCount).toBe(1);
    // 重复点（离线重放）→ 不二次回灌
    await dispatcher.handle(permCardAction(permSection.permissionId, "once"), { runTurn: async () => "" });
    expect(replyCount).toBe(1);
  });

  it("群聊的 permission card_action 被忽略（范围仅限单聊）", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    await dispatcher.handle(permCardAction("perm-x", "once", "user-1", 3), {
      runTurn: async () => "",
    });
    expect(deps.sent.length).toBe(0);
  });

  it("原生 question 工具卡住时换成选择卡片，并中止这一轮", async () => {
    const sent: Array<{ to: string; objectName: string; content: string }> = [];
    const dispatcher = new MessageDispatcher({
      send: async (to, objectName, content) => { sent.push({ to, objectName, content }); },
      sendStream: async () => {},
      agentName: "opencode",
    });
    let aborted = false;
    const step: ActivityStep = {
      id: "call-q",
      kind: "tool",
      label: "question",
      status: "running",
      inputDetail: JSON.stringify({
        questions: [{ question: "晚饭吃什么？", options: ["番茄炒蛋", "可乐鸡翅"], multiple: false }],
      }),
    };
    const pending = dispatcher.handle({
      objectName: "RC:TxtMsg",
      fromUserId: "user-1",
      toUserId: "rc_node_x",
      targetId: "rc_node_x",
      conversationType: 1,
      content: JSON.stringify({ content: "帮我选个晚饭" }),
    }, {
      runTurn: async () => "unused",
      runTurnStreamed: (_p, _m, onDelta, signal) => new Promise<string>((_resolve, reject) => {
        signal?.addEventListener("abort", () => {
          aborted = true;
          reject(new Error("agent turn aborted"));
        }, { once: true });
        void onDelta("", undefined, [step]);
      }),
    });
    await pending;
    expect(aborted).toBe(true);
    const cardMsg = sent.find((s) => s.objectName === "card_message");
    expect(cardMsg).toBeDefined();
    const card = JSON.parse(cardMsg!.content).card;
    const q = card.sections.find((s: { kind: string }) => s.kind === "question");
    expect(q.question).toBe("晚饭吃什么？");
    expect(q.options.map((o: { label: string }) => o.label)).toEqual(["番茄炒蛋", "可乐鸡翅"]);

    // 点选后沿用 question 语义：作为新一轮用户输入续流。
    const prompts: string[] = [];
    await dispatcher.handle({
      objectName: "card_action",
      fromUserId: "user-1",
      toUserId: "rc_node_x",
      targetId: "rc_node_x",
      conversationType: 1,
      content: JSON.stringify({
        action: { type: "answer", questionId: q.questionId, value: ["可乐鸡翅"] },
      }),
    }, {
      runTurn: async (prompt) => { prompts.push(prompt); return "好，就这个。"; },
    });
    expect(prompts[0]).toContain("晚饭吃什么？");
    expect(prompts[0]).toContain("番茄炒蛋");
    expect(prompts[0]).toContain("可乐鸡翅");
    expect(prompts[0]).not.toBe("我选择：可乐鸡翅");
  });
});

describe("MessageDispatcher headless 软确认", () => {
  it("agent 输出 permission 标记时发卡片，用户点允许后续流继续执行", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    const prompts: string[] = [];

    const marker = '[interaction:permission] {"permission":"删除 /tmp/a.txt","options":[{"reply":"once","label":"允许一次"},{"reply":"reject","label":"拒绝"}]} [/interaction]';
    // 降级路径（无 sendStream）：runTurn 返回带标记的正文。
    await dispatcher.handle({
      objectName: "RC:TxtMsg",
      fromUserId: "user-1",
      toUserId: "rc_node_x",
      targetId: "rc_node_x",
      conversationType: 1,
      content: JSON.stringify({ content: "删掉临时文件" }),
    }, {
      runTurn: async () => `我准备删除该文件。\n${marker}`,
    });

    // 卡片已发出，且标记未上屏（fallback 的整包文本被剥掉标记）。
    const cardMsg = deps.sent.find((s) => s.objectName === "card_message");
    expect(cardMsg).toBeDefined();
    const card = JSON.parse(cardMsg!.content).card;
    const permSection = card.sections.find((s: { kind: string }) => s.kind === "permission");
    expect(permSection.permission).toBe("删除 /tmp/a.txt");
    const delivered = deps.sent.find((s) => s.objectName === "RC:TxtMsg");
    expect(delivered?.content).not.toContain("interaction:permission");

    // 用户点「允许一次」→ 续流，续流提示词含用户决定。
    await dispatcher.handle({
      objectName: "card_action",
      fromUserId: "user-1",
      toUserId: "rc_node_x",
      targetId: "rc_node_x",
      conversationType: 1,
      content: JSON.stringify({
        action: { type: "permission", permissionId: permSection.permissionId, reply: "once" },
      }),
    }, {
      runTurn: async (prompt) => { prompts.push(prompt); return "已删除。"; },
    });
    expect(prompts.length).toBe(1);
    expect(prompts[0]).toContain("允许一次");
    expect(prompts[0]).toContain("继续执行");
    // 续流必须自带原操作描述：resume 失效时 agent 是全新会话，不知道确认的是哪件事。
    expect(prompts[0]).toContain("删除 /tmp/a.txt");
  });

  it("agent 输出 question 标记后，用户点选续流带上原问题和全部选项", async () => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    const prompts: string[] = [];

    const marker = '[interaction:question] {"question":"晚饭三选一，选哪个？","options":["番茄炒蛋盖饭","蒜香黄焖鸡","麻婆豆腐盖饭"]} [/interaction]';
    // 降级路径（无 sendStream）：runTurn 返回带标记的正文 → 解析成 question 卡片。
    await dispatcher.handle({
      objectName: "RC:TxtMsg",
      fromUserId: "user-1",
      toUserId: "rc_node_x",
      targetId: "rc_node_x",
      conversationType: 1,
      content: JSON.stringify({ content: "你说我三个菜吗？" }),
    }, {
      runTurn: async () => `晚晚三选一，先给你三个方向：\n${marker}`,
    });

    const cardMsg = deps.sent.find((s) => s.objectName === "card_message");
    expect(cardMsg).toBeDefined();
    const card = JSON.parse(cardMsg!.content).card;
    const questionSection = card.sections.find((s: { kind: string }) => s.kind === "question");
    expect(questionSection.question).toBe("晚饭三选一，选哪个？");
    expect(questionSection.options).toHaveLength(3);

    // 用户点选 → 续流提示词必须自带上下文，不能只发「我选择：…」。
    await dispatcher.handle({
      objectName: "card_action",
      fromUserId: "user-1",
      toUserId: "rc_node_x",
      targetId: "rc_node_x",
      conversationType: 1,
      content: JSON.stringify({
        action: { type: "answer", questionId: questionSection.questionId, value: ["番茄炒蛋盖饭"] },
      }),
    }, {
      runTurn: async (prompt) => { prompts.push(prompt); return "好的，做法是……"; },
    });

    expect(prompts.length).toBe(1);
    expect(prompts[0]).toContain("晚饭三选一，选哪个？");
    expect(prompts[0]).toContain("番茄炒蛋盖饭");
    expect(prompts[0]).toContain("蒜香黄焖鸡");
    expect(prompts[0]).toContain("麻婆豆腐盖饭");
    expect(prompts[0]).not.toContain("interaction:question");
  });
});

// 全平台提问协议注入：headless 注入完整协议（操作确认+提问），ACP 只注入提问协议。
// ACP 的 behaviorPrompt 会被拼进 userText（agents.ts runAcpTurn 分支），所以提问
// 标记协议对 ACP 同样生效——这是 ACP 6 家能弹 question 卡片的关键。
describe("private question protocol injection by agent type", () => {
  const snapshotWith = (agent: string, behaviorPrompt: string): PermissionSnapshot => ({
    ownerUserId: "owner_1",
    ownerUserIdPresent: true,
    agents: [{ agent, nodeId: "node_x", allowPrivate: true, behaviorPrompt, version: 1 }],
    updatedAt: Date.now(),
  });
  const inbound = (): Parameters<MessageDispatcher["handle"]>[0] => ({
    objectName: "RC:TxtMsg",
    fromUserId: "user_q",
    toUserId: "rc_node_x",
    targetId: "rc_node_x",
    conversationType: 1,
    content: JSON.stringify({ content: "你好" }),
  });

  const captureBehaviorPrompt = async (agentName: string): Promise<string | undefined> => {
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({
      send: deps.send,
      agentName,
      permissionNodeId: "node_x",
      permissionSnapshot: () => snapshotWith(agentName, "用户自定义行为"),
    });
    let seen: string | undefined;
    await dispatcher.handle(inbound(), {
      runTurn: async (_prompt, _model, _sessionKey, opts) => {
        seen = opts?.behaviorPrompt;
        return "ok";
      },
    });
    return seen;
  };

  it("headless agent gets both the operation-confirm and the question protocol", async () => {
    const prompt = await captureBehaviorPrompt("kimi");
    expect(prompt).toContain("用户自定义行为");
    expect(prompt).toContain("[interaction:permission]");
    expect(prompt).toContain("[interaction:question]");
    expect(prompt).toContain("不要调用内置的 question");
  });

  it("ACP agent gets only the question protocol, not the operation-confirm one", async () => {
    const prompt = await captureBehaviorPrompt("kiro-cli");
    expect(prompt).toContain("用户自定义行为");
    expect(prompt).toContain("[interaction:question]");
    expect(prompt).toContain("不要调用内置的 question");
    expect(prompt).not.toContain("[interaction:permission]");
  });

  it("agentName missing keeps the old contract (no protocol injected)", async () => {
    // agentName 缺省（未指定执行器的测试夹具）不注入，避免误伤既有行为契约。
    const deps = makeDeps();
    const dispatcher = new MessageDispatcher({ send: deps.send });
    let seen: string | undefined;
    await dispatcher.handle(inbound(), {
      runTurn: async (_p, _m, _sk, opts) => { seen = opts?.behaviorPrompt; return "ok"; },
    });
    expect(seen).toBeUndefined();
  });
});
