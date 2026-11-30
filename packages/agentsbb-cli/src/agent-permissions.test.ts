import { chmodSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import {
  behaviorPromptFor,
  clearPermissionCache,
  decidePrivateChat,
  fsRestriction,
  isPeerAgentUserId,
  loadPermissionSnapshot,
  mergePermissionSnapshot,
  parseControlPermissions,
  parsePermissionFile,
  permissionCachePath,
  permissionSignature,
  PERMISSION_FILE_ENV,
  sanitizeAgentId,
  workDirFor,
  writeOpencodeBehaviorFile,
  writePermissionSnapshot,
  type PermissionSnapshot,
} from "./agent-permissions.js";
import {
  CODEX_BEHAVIOR_BEGIN,
  CODEX_BEHAVIOR_END,
  CODEX_OUTPUT_STYLE_BEGIN,
  ensureCodexBehaviorPrompt,
  mergeCodexBehaviorPrompt,
} from "./agent-instructions.js";
import { buildDeviceOpencodeConfig } from "./model-providers.js";
import { buildAgentArgs, runAgentTurn, syncAgentPermissionConfig } from "./agents.js";
import { MessageDispatcher } from "./im.js";

const OWNER = "user-owner";

function snapshot(agents: Partial<PermissionSnapshot["agents"][number]>[], owner = OWNER): PermissionSnapshot {
  return {
    ownerUserId: owner,
    agents: agents.map((a, i) => ({
      agent: a.agent ?? `agent-${i}`,
      nodeId: a.nodeId ?? `node-${i}`,
      behaviorPrompt: a.behaviorPrompt ?? "",
      version: a.version ?? 0,
      allowPrivate: a.allowPrivate,
      allowGroup: a.allowGroup,
      allowDiscussion: a.allowDiscussion,
      allowChatroom: a.allowChatroom,
      allowFs: a.allowFs,
      workDir: a.workDir,
    })),
    updatedAt: 1_700_000_000_000,
  };
}

describe("parseControlPermissions", () => {
  it("解析 FROZEN CONTRACT 的字段名（camelCase，claw 信封）", () => {
    const parsed = parseControlPermissions({
      code: 0,
      data: {
        ownerUserId: OWNER,
        agents: [{
          agent: "codex",
          nodeId: "node-1",
          desiredState: "running",
          version: 3,
          allowPrivate: false,
          allowGroup: true,
          allowDiscussion: false,
          allowChatroom: true,
          allowFs: false,
          behaviorPrompt: "每句话都要简短。",
          workDir: "D:\\工作\\虾说",
        }],
      },
    }, 5);
    expect(parsed?.ownerUserId).toBe(OWNER);
    expect(parsed?.updatedAt).toBe(5);
    expect(parsed?.agents[0]).toMatchObject({
      agent: "codex",
      nodeId: "node-1",
      allowPrivate: false,
      allowGroup: true,
      allowDiscussion: false,
      allowChatroom: true,
      allowFs: false,
      behaviorPrompt: "每句话都要简短。",
      workDir: "D:\\工作\\虾说",
      version: 3,
    });
  });

  it("顶层直出与 snake_case 也认（服务端 tag 换风格不该整份失效）", () => {
    const parsed = parseControlPermissions({
      owner_user_id: OWNER,
      agents: [{ agent: "kimi", node_id: "n2", allow_private: false, allow_fs: true, work_dir: "/home/u/proj" }],
    });
    expect(parsed?.ownerUserId).toBe(OWNER);
    expect(parsed?.agents[0]?.nodeId).toBe("n2");
    expect(parsed?.agents[0]?.allowPrivate).toBe(false);
    expect(parsed?.agents[0]?.allowFs).toBe(true);
    expect(parsed?.agents[0]?.workDir).toBe("/home/u/proj");
  });

  it("旧服务端没有这些字段时保持 undefined —— 不能默认成 false 把老设备锁死", () => {
    const parsed = parseControlPermissions({
      data: { agents: [{ agent: "codex", nodeId: "n1", desiredState: "running", version: 0 }] },
    });
    expect(parsed?.ownerUserId).toBe("");
    expect(parsed?.agents[0]?.allowPrivate).toBeUndefined();
    expect(parsed?.agents[0]?.allowFs).toBeUndefined();
    expect(parsed?.agents[0]?.behaviorPrompt).toBe("");
  });

  it("没有 agents 数组返回 null（调用方按「没有快照」放行）", () => {
    expect(parseControlPermissions({ data: {} })).toBeNull();
    expect(parseControlPermissions(null)).toBeNull();
    expect(parseControlPermissions("nope")).toBeNull();
  });

  it("parsePermissionFile 对坏 JSON 返回 null，而不是抛错", () => {
    expect(parsePermissionFile("{not json")).toBeNull();
    expect(parsePermissionFile(JSON.stringify({ ownerUserId: OWNER }))).toBeNull();
  });
});

describe("decidePrivateChat —— 四条分支 + 唯一的 fail-open", () => {
  const snap = snapshot([{ agent: "codex", nodeId: "node-1", allowPrivate: false }]);

  it("allowPrivate=true：照旧执行", () => {
    const s = snapshot([{ agent: "codex", nodeId: "node-1", allowPrivate: true }]);
    expect(decidePrivateChat(s, { fromUserId: "stranger", nodeId: "node-1" })).toMatchObject({
      allow: true,
      reason: "unrestricted",
    });
  });

  it("allowPrivate=false + 陌生人：不执行", () => {
    expect(decidePrivateChat(snap, { fromUserId: "stranger", nodeId: "node-1" })).toMatchObject({
      allow: false,
      reason: "denied-stranger",
    });
  });

  it("allowPrivate=false + 主人本人：执行", () => {
    expect(decidePrivateChat(snap, { fromUserId: OWNER, nodeId: "node-1" })).toMatchObject({
      allow: true,
      reason: "owner",
    });
  });

  it("未认领（ownerUserId 为空）：降级放行，且原因可与其它分支区分", () => {
    const unclaimed = snapshot([{ agent: "codex", nodeId: "node-1", allowPrivate: false }], "");
    expect(decidePrivateChat(unclaimed, { fromUserId: "stranger", nodeId: "node-1" })).toMatchObject({
      allow: true,
      reason: "unclaimed-fail-open",
    });
  });

  it("没有快照：放行（旧服务端 / 尚未轮询成功）", () => {
    expect(decidePrivateChat(null, { fromUserId: "x", nodeId: "node-1" }).reason).toBe("no-snapshot");
  });

  it("有快照但快照里没有这个节点：陌生人拒绝（审查 S3：查不到不能放行）", () => {
    expect(decidePrivateChat(snap, { fromUserId: "x", nodeId: "other" })).toMatchObject({
      allow: false,
      reason: "no-agent-entry",
    });
  });

  it("有快照但缺这一行：主人仍放行（2026-11-05：快照被写坏把主人锁在门外）", () => {
    // 语义与 allowPrivate=false 时一致 —— 那时候主人本来就豁免。
    // 「查不到这一行」不该比「明确禁止」更严，否则快照一坏，主人自己都发不进话。
    expect(decidePrivateChat(snap, { fromUserId: OWNER, nodeId: "other" })).toMatchObject({
      allow: true,
      reason: "owner",
    });
    // 陌生人照旧不放行：S3 的口径不变。
    expect(decidePrivateChat(snap, { fromUserId: "stranger", nodeId: "other" }).allow).toBe(false);
  });

  it("nodeId 不在时按 agent 名兜底（服务端把 nodeId 换了也不至于全放行/全拦）", () => {
    expect(decidePrivateChat(snap, { fromUserId: "stranger", agent: "codex" })).toMatchObject({
      allow: false,
      reason: "denied-stranger",
    });
  });

  it("四种典型情形给出四个互不相同的原因串（日志可区分）", () => {
    const reasons = new Set([
      decidePrivateChat(snapshot([{ nodeId: "n", agent: "a", allowPrivate: true }]), { fromUserId: "s", nodeId: "n" }).reason,
      decidePrivateChat(snap, { fromUserId: "s", nodeId: "node-1" }).reason,
      decidePrivateChat(snap, { fromUserId: OWNER, nodeId: "node-1" }).reason,
      decidePrivateChat(snapshot([{ nodeId: "n", agent: "a", allowPrivate: false }], ""), { fromUserId: "s", nodeId: "n" }).reason,
    ]);
    expect(reasons.size).toBe(4);
  });
});

describe("agent ↔ agent 私聊回路保险（2026-11-10 无限互聊事故）", () => {
  const open = snapshot([{ agent: "codex", nodeId: "node-1", allowPrivate: true }]);
  const closed = snapshot([{ agent: "codex", nodeId: "node-1", allowPrivate: false }]);

  it("识别 agent 节点的三种 userId 形状", () => {
    expect(isPeerAgentUserId("codebuddy_3300776275")).toBe(true);
    expect(isPeerAgentUserId("rc_node_3300776275_hermes")).toBe(true);
    expect(isPeerAgentUserId("ops@codex_3300776275")).toBe(true);
    // 真人是纯数字；普通陌生人也别误判成 agent。
    expect(isPeerAgentUserId("143047")).toBe(false);
    expect(isPeerAgentUserId("stranger")).toBe(false);
    expect(isPeerAgentUserId("")).toBe(false);
  });

  it("权限全开时也要拦 —— 这才是最糟的组合（双方都放行，谁也不肯先闭嘴）", () => {
    expect(decidePrivateChat(open, { fromUserId: "codebuddy_3300776275", nodeId: "node-1" })).toMatchObject({
      allow: false,
      reason: "peer-agent",
    });
  });

  it("主人私聊不受影响（真人 userId 是纯数字）", () => {
    expect(decidePrivateChat(open, { fromUserId: OWNER, nodeId: "node-1" }).allow).toBe(true);
    expect(decidePrivateChat(closed, { fromUserId: OWNER, nodeId: "node-1" }).allow).toBe(true);
  });

  it("没有快照（独立 run / 旧服务端）同样拦：回路风险与权限无关", () => {
    expect(decidePrivateChat(null, { fromUserId: "claude_3300776275" }).reason).toBe("peer-agent");
  });
});

describe("空表快照（2026-11-05 现场：控制轮询停摆把快照写成空表）", () => {
  const emptyFrozen: PermissionSnapshot = {
    ownerUserId: OWNER,
    ownerUserIdPresent: true,
    agents: [],
    updatedAt: 1_793_844_078_189,
  };

  it("私聊闸门对空表 fail-open（主人不被自己的设备锁在门外，原因是 empty-agents）", () => {
    expect(decidePrivateChat(emptyFrozen, { fromUserId: OWNER, nodeId: "node-1" })).toMatchObject({
      allow: true,
      reason: "empty-agents",
    });
    expect(decidePrivateChat(emptyFrozen, { fromUserId: "stranger", nodeId: "node-1" }).allow).toBe(true);
  });

  it("空表 / 没有快照 / 有快照但没这行：三个分支互不相同（日志可区分）", () => {
    const reasons = new Set([
      decidePrivateChat(null, { fromUserId: OWNER, nodeId: "n" }).reason,
      decidePrivateChat(emptyFrozen, { fromUserId: OWNER, nodeId: "n" }).reason,
      decidePrivateChat(snapshot([{ agent: "codex", nodeId: "n1" }]), { fromUserId: OWNER, nodeId: "n" }).reason,
    ]);
    expect(reasons.size).toBe(3);
  });

  it("空表不覆盖上一份有效快照（写盘前挡住，磁盘上不会再出现空 agents）", () => {
    const previousFull = snapshot([
      { agent: "codex", nodeId: "n1", allowPrivate: true },
      { agent: "ops", nodeId: "n2", allowPrivate: true },
    ]);
    const merged = mergePermissionSnapshot(previousFull, {
      ownerUserId: OWNER,
      ownerUserIdPresent: true,
      agents: [],
      updatedAt: 2,
    });
    expect(merged.agents).toHaveLength(2);
    expect(merged.agents.map((a) => a.nodeId)).toEqual(["n1", "n2"]);
    expect(merged.updatedAt).toBe(2);
  });

  it("首次写入本就没有上一份：空表可以落地，由读侧 fail-open 兜底", () => {
    const merged = mergePermissionSnapshot(null, {
      ownerUserId: OWNER,
      ownerUserIdPresent: true,
      agents: [],
      updatedAt: 2,
    });
    expect(merged.agents).toHaveLength(0);
    expect(decidePrivateChat(merged, { fromUserId: OWNER, nodeId: "n" }).allow).toBe(true);
  });
});

describe("mergePermissionSnapshot —— 旧服务端/回滚不能把限制抹掉（审查 S4）", () => {
  const previous = snapshot([
    { agent: "codex", nodeId: "n1", allowPrivate: false, allowFs: false, behaviorPrompt: "旧规范", workDir: "D:\\旧目录" },
  ]);

  it("响应里整行没有权限字段：沿用上一份（不能被覆盖成不限制）", () => {
    const legacy = parseControlPermissions({
      data: { ownerUserId: OWNER, agents: [{ agent: "codex", nodeId: "n1", desiredState: "running", version: 1 }] },
    })!;
    const merged = mergePermissionSnapshot(previous, legacy);
    expect(merged.agents[0]).toMatchObject({
      allowPrivate: false,
      allowFs: false,
      behaviorPrompt: "旧规范",
      workDir: "D:\\旧目录",
    });
  });

  it("只有部分字段下发时按字段合并：下发的以服务端为准，缺的沿用", () => {
    const partial = parseControlPermissions({
      data: { ownerUserId: OWNER, agents: [{ agent: "codex", nodeId: "n1", allowFs: true }] },
    })!;
    const merged = mergePermissionSnapshot(previous, partial);
    expect(merged.agents[0]?.allowFs).toBe(true);      // 明确下发 → 更新
    expect(merged.agents[0]?.allowPrivate).toBe(false); // 没下发 → 沿用
    expect(merged.agents[0]?.behaviorPrompt).toBe("");  // 非旧形状 → 以服务端为准
  });

  it("ownerUserId 字段整体缺失时沿用上一份；明确为空串才判未认领", () => {
    const missingOwner = parseControlPermissions({ data: { agents: [] } })!;
    expect(mergePermissionSnapshot(previous, missingOwner).ownerUserId).toBe(OWNER);
    const unclaimed = parseControlPermissions({ data: { ownerUserId: "", agents: [] } })!;
    expect(mergePermissionSnapshot(previous, unclaimed).ownerUserId).toBe("");
  });

  it("没有上一份时直接用本轮结果", () => {
    const next = snapshot([{ agent: "codex", nodeId: "n1", allowFs: false }]);
    expect(mergePermissionSnapshot(null, next)).toMatchObject({ ownerUserId: OWNER, agents: next.agents });
  });

  it("workDir 没下发时沿用上一份；显式下发空串 = 主人清空", () => {
    const noWorkDir = parseControlPermissions({
      data: { ownerUserId: OWNER, agents: [{ agent: "codex", nodeId: "n1", allowFs: true }] },
    })!;
    expect(mergePermissionSnapshot(previous, noWorkDir).agents[0]?.workDir).toBe("D:\\旧目录");
    const cleared = parseControlPermissions({
      data: { ownerUserId: OWNER, agents: [{ agent: "codex", nodeId: "n1", allowFs: true, workDir: "" }] },
    })!;
    expect(mergePermissionSnapshot(previous, cleared).agents[0]?.workDir).toBe("");
  });
});

describe("fsRestriction —— 整机一份配置，取限制态（运维豁免）", () => {
  it("没有任何 allowFs=false 时不限制", () => {
    expect(fsRestriction(snapshot([{ allowFs: true }, { allowFs: undefined }]))).toMatchObject({
      restricted: false,
      because: [],
      participating: ["agent-0", "agent-1"],
      exempt: false,
    });
  });

  it("有一个人关，就都不给，并指出是谁触发的 + 谁参与了判定", () => {
    const r = fsRestriction(snapshot([
      { agent: "codex", nodeId: "n1", allowFs: true },
      { agent: "kimi", nodeId: "n2", allowFs: false },
    ]));
    expect(r.restricted).toBe(true);
    expect(r.because).toEqual(["kimi"]);
    expect(r.participating).toEqual(["codex", "kimi"]);
    expect(r.exempt).toBe(false);
  });

  it("没有快照 = 不限制（旧服务端兼容）", () => {
    expect(fsRestriction(null).restricted).toBe(false);
  });

  it("运维 agent 自身豁免：即便快照里它 allowFs=false 也不受限", () => {
    const r = fsRestriction(snapshot([{ agent: "ops", nodeId: "n-ops", allowFs: false }]), "ops");
    expect(r).toMatchObject({ restricted: false, because: [], exempt: true });
    // per-agent 运维子进程（ops@<agentRC>）同样豁免。
    expect(fsRestriction(snapshot([{ agent: "ops", allowFs: false }]), "ops@codex")).toMatchObject({
      restricted: false,
      exempt: true,
    });
  });

  it("运维 agent 的 allowFs=false 不参与「有一个人关就都不给」的判定（不连坐对话 agent）", () => {
    const onlyOps = snapshot([
      { agent: "ops", nodeId: "n-ops", allowFs: false },
      { agent: "codex", nodeId: "n1", allowFs: true },
    ]);
    const r = fsRestriction(onlyOps, "codex");
    expect(r.restricted).toBe(false);
    expect(r.because).toEqual([]);
    // 参与判定的列表里不应出现 ops —— 运维看日志要能一眼确认「不是限我」。
    expect(r.participating).toEqual(["codex"]);

    // 对话 agent 自己关了，仍然整机限制（运维不受影响，但在日志里记录触发者）。
    const chatOff = snapshot([
      { agent: "ops", nodeId: "n-ops", allowFs: false },
      { agent: "codex", nodeId: "n1", allowFs: false },
    ]);
    expect(fsRestriction(chatOff, "codex")).toMatchObject({ restricted: true, because: ["codex"] });
    expect(fsRestriction(chatOff, "codex").participating).toEqual(["codex"]);
  });
});

describe("buildDeviceOpencodeConfig —— 限制键与指令（配置内容快照）", () => {
  const raw = JSON.stringify({
    $schema: "https://opencode.ai/config.json",
    model: "quukk/glm-5.2",
    plugin: ["x"],
    mcp: { a: {} },
    instructions: ["/home/u/my-notes.md"],
  });

  it("allowFs=false 时派生配置含 permission 与 tools 两套限制键（1.x / 2.x 都覆盖）", () => {
    const built = buildDeviceOpencodeConfig(raw, { fsRestricted: true });
    expect(built).not.toBeNull();
    const config = JSON.parse(built!.text) as Record<string, any>;
    // 写入/读取/执行类工具都必须关掉。
    expect(config.permission).toMatchObject({
      read: "deny",
      edit: "deny",
      glob: "deny",
      grep: "deny",
      list: "deny",
      bash: "deny",
      task: "deny",
      external_directory: "deny",
    });
    expect(config.tools).toMatchObject({
      read: false,
      write: false,
      edit: false,
      patch: false,
      bash: false,
    });
    // 模型路由与 plugin/mcp 的剥离不受影响。
    expect(config.model).toBe("quukk/glm-5.2");
    expect(config.plugin).toBeUndefined();
    expect(config.mcp).toBeUndefined();
    expect(built!.dropped).toEqual(["plugin", "mcp"]);
  });

  it("不限制时不写 permission/tools（保持用户原配置）", () => {
    const built = buildDeviceOpencodeConfig(raw);
    const config = JSON.parse(built!.text) as Record<string, unknown>;
    expect(config.permission).toBeUndefined();
    expect(config.tools).toBeUndefined();
  });

  it("instructions 是追加而不是覆盖（用户自己的指令文件必须留着）", () => {
    const built = buildDeviceOpencodeConfig(raw, { instructions: ["/home/u/.agentsbb/agent-behavior/codex.md"] });
    const config = JSON.parse(built!.text) as { instructions: string[] };
    expect(config.instructions).toEqual([
      "/home/u/my-notes.md",
      "/home/u/.agentsbb/agent-behavior/codex.md",
    ]);
  });

  it("用户配置里已有 permission 时合并，不整段丢掉", () => {
    const withPerm = JSON.stringify({ permission: { webfetch: "allow", edit: "ask" } });
    const built = buildDeviceOpencodeConfig(withPerm, { fsRestricted: true });
    const config = JSON.parse(built!.text) as Record<string, any>;
    expect(config.permission.edit).toBe("deny");
    expect(config.permission.webfetch).toBe("deny");
    expect(config.permission.read).toBe("deny");
  });
});

describe("codex 的只读参数", () => {
  it("fsRestricted 时加 --sandbox read-only", () => {
    const args = buildAgentArgs("codex", "hi", undefined, undefined, { fsRestricted: true });
    expect(args).toEqual(expect.arrayContaining(["--sandbox", "read-only"]));
  });

  // WEB-55（2026-11-25）：`codex exec` 默认沙箱就是 read-only，不传参数**不等于**
  // 不限制。开关打开后必须显式 workspace-write，否则 codex 仍然只读。
  it("未限制时显式给 workspace-write（默认只读，不传等于限制）", () => {
    const args = buildAgentArgs("codex", "hi");
    expect(args).toEqual(expect.arrayContaining(["--sandbox", "workspace-write"]));
    expect(args).not.toContain("read-only");
  });

  // WEB-44（2026-11-25）：0.172.0 的 `codex exec resume` 不接受 --sandbox，
  // 放在 resume 之后会让参数解析失败、进程零输出退出。它只属于 exec 这一层，
  // 必须紧跟在 exec 后面、resume 之前。
  it("续接时 --sandbox 必须在 exec 之后、resume 之前", () => {
    const args = buildAgentArgs("codex", "你好", undefined, undefined, {
      fsRestricted: true,
      resumeSessionId: "11111111-2222-3333-4444-555555555555",
    });
    expect(args.slice(0, 4)).toEqual(["exec", "--sandbox", "read-only", "resume"]);
    expect(args.indexOf("--sandbox")).toBe(args.indexOf("exec") + 1);
    expect(args.indexOf("--sandbox")).toBeLessThan(args.indexOf("resume"));
    expect(args[args.indexOf("resume") + 1]).toBe("11111111-2222-3333-4444-555555555555");
    expect(args[args.indexOf("resume") + 2]).toBe("你好");
  });

  it("续接且未限制时也给 workspace-write，位置同样在 exec 之后、resume 之前", () => {
    const args = buildAgentArgs("codex", "你好", undefined, undefined, {
      resumeSessionId: "11111111-2222-3333-4444-555555555555",
    });
    expect(args.slice(0, 4)).toEqual(["exec", "--sandbox", "workspace-write", "resume"]);
    expect(args[args.indexOf("resume") + 1]).toBe("11111111-2222-3333-4444-555555555555");
    expect(args[args.indexOf("resume") + 2]).toBe("你好");
  });
});

describe("codex 行为规范标记块（与输出风格各用一套标记）", () => {
  it("没有标记段时追加，用户原有内容一个字不动", () => {
    const merged = mergeCodexBehaviorPrompt("# 我的规则\n\n- 用中文\n", "每句话都要简短。");
    expect(merged.startsWith("# 我的规则")).toBe(true);
    expect(merged).toContain("每句话都要简短。");
    expect(merged).toContain(CODEX_BEHAVIOR_BEGIN);
    expect(merged.indexOf(CODEX_BEHAVIOR_BEGIN)).toBeGreaterThan(merged.indexOf("- 用中文"));
  });

  it("已有标记段原地替换，不重复堆叠", () => {
    const first = mergeCodexBehaviorPrompt("head\n", "第一版");
    const second = mergeCodexBehaviorPrompt(first, "第二版");
    expect(second.match(new RegExp(CODEX_BEHAVIOR_BEGIN, "g"))).toHaveLength(1);
    expect(second).toContain("第二版");
    expect(second).not.toContain("第一版");
  });

  it("prompt 为空时整段摘掉（群聊轮次不与服务端 role_prompt 重复）", () => {
    const withBlock = mergeCodexBehaviorPrompt("head\n", "每句话都要简短。");
    const removed = mergeCodexBehaviorPrompt(withBlock, "");
    expect(removed).not.toContain(CODEX_BEHAVIOR_BEGIN);
    expect(removed).not.toContain(CODEX_BEHAVIOR_END);
    expect(removed.trim()).toBe("head");
  });

  it("不碰输出风格段（两套标记互不覆盖）", () => {
    const base = `<!-- agentsbb:output-style:begin -->\n风格\n<!-- agentsbb:output-style:end -->`;
    const merged = mergeCodexBehaviorPrompt(base, "行为");
    expect(merged).toContain(CODEX_OUTPUT_STYLE_BEGIN);
    expect(merged).toContain("风格");
  });

  it("ensureCodexBehaviorPrompt 幂等：同样内容不重复写", () => {
    let content: string | null = null;
    let writes = 0;
    const opts = {
      env: { CODEX_HOME: "/tmp/codex-home" },
      readFile: () => content,
      writeFile: (_p: string, next: string) => {
        writes += 1;
        content = next;
      },
    };
    expect(ensureCodexBehaviorPrompt("规范", opts)).toBe(true);
    expect(writes).toBe(1);
    expect(ensureCodexBehaviorPrompt("规范", opts)).toBe(false);
    expect(writes).toBe(1);
    expect(ensureCodexBehaviorPrompt("", opts)).toBe(true);
    expect(content).toBe("");
  });
});

describe("MessageDispatcher 接线：私聊闸门真的挡住了 agent", () => {
  const privateMsg = (fromUserId: string) => ({
    objectName: "RC:TxtMsg",
    fromUserId,
    toUserId: "me",
    targetId: "me",
    conversationType: 1,
    content: JSON.stringify({ content: "你好" }),
    messageUId: "uid-1",
  });

  function build(perms: PermissionSnapshot | null) {
    const sent: { to: string; objectName: string }[] = [];
    const ran: { prompt: string; opts?: unknown }[] = [];
    const dispatcher = new MessageDispatcher({
      send: async (toUserId, objectName) => {
        sent.push({ to: toUserId, objectName });
      },
      permissionSnapshot: () => perms,
      permissionNodeId: "node-1",
    });
    const turns = {
      runTurn: async (prompt: string, _model?: string, _sessionKey?: string, opts?: unknown) => {
        ran.push({ prompt, opts });
        return "好的";
      },
    };
    return { dispatcher, turns, sent, ran };
  }

  it("allowPrivate=false 时陌生人的私聊不执行，只回一条占位（2026-11-04 后的新契约：拒绝不能静默）", async () => {
    const { dispatcher, turns, sent, ran } = build(snapshot([{ agent: "codex", nodeId: "node-1", allowPrivate: false }]));
    await dispatcher.handle(privateMsg("stranger"), turns);
    expect(ran).toEqual([]);
    // 不再是「零回包」：占位私聊让发送方 UI 立刻落定（60s 节流在 im.test.ts 钉）。
    expect(sent).toHaveLength(1);
    expect(sent[0]).toMatchObject({ to: "stranger", objectName: "RC:TxtMsg" });
  });

  it("主人自己的私聊照常执行", async () => {
    const { dispatcher, turns, ran } = build(snapshot([{ agent: "codex", nodeId: "node-1", allowPrivate: false }]));
    await dispatcher.handle(privateMsg(OWNER), turns);
    expect(ran).toHaveLength(1);
  });

  it("未认领设备降级放行", async () => {
    const { dispatcher, turns, ran } = build(snapshot([{ agent: "codex", nodeId: "node-1", allowPrivate: false }], ""));
    await dispatcher.handle(privateMsg("stranger"), turns);
    expect(ran).toHaveLength(1);
  });

  it("行为规范走 turnOptions（指令层），不进用户 prompt", async () => {
    const { dispatcher, turns, ran } = build(snapshot([
      { agent: "codex", nodeId: "node-1", allowPrivate: true, behaviorPrompt: "每句话都要简短。" },
    ]));
    await dispatcher.handle(privateMsg(OWNER), turns);
    expect(ran[0]?.prompt).toBe("你好");
    expect(ran[0]?.opts).toMatchObject({ behaviorPrompt: "每句话都要简短。" });
  });

  it("有快照但快照里没有本节点：陌生人拒绝执行，但回占位（审查 S3 + 修复①占位契约）", async () => {
    const { dispatcher, turns, sent, ran } = build(
      snapshot([{ agent: "codex", nodeId: "other-node", allowPrivate: true }]),
    );
    await dispatcher.handle(privateMsg("stranger"), turns);
    expect(ran).toEqual([]);
    expect(sent).toHaveLength(1);
    expect(sent[0]).toMatchObject({ to: "stranger", objectName: "RC:TxtMsg" });
  });

  it("有快照但缺本节点这一行：主人照常执行（2026-11-05：快照写坏不能把主人锁在门外）", async () => {
    const { dispatcher, turns, ran } = build(
      snapshot([{ agent: "codex", nodeId: "other-node", allowPrivate: true }]),
    );
    await dispatcher.handle(privateMsg(OWNER), turns);
    expect(ran).toHaveLength(1);
  });

  it("无快照放行时每条都打 warn，且与「有快照且允许」的日志可区分", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    try {
      const noSnap = build(null);
      await noSnap.dispatcher.handle(privateMsg(OWNER), noSnap.turns);
      await noSnap.dispatcher.handle(privateMsg(OWNER), noSnap.turns);
      const failOpenLogs = warn.mock.calls.filter((args) => String(args[0]).includes("无权限快照"));
      expect(failOpenLogs).toHaveLength(2);

      warn.mockClear();
      const allowed = build(snapshot([{ agent: "codex", nodeId: "node-1", allowPrivate: true }]));
      await allowed.dispatcher.handle(privateMsg(OWNER), allowed.turns);
      const stillFailOpen = warn.mock.calls.filter((args) => String(args[0]).includes("无权限快照"));
      expect(stillFailOpen).toHaveLength(0);
    } finally {
      warn.mockRestore();
    }
  });
});

describe("syncAgentPermissionConfig —— 权限快照变化时重算落盘", () => {
  let home: string;
  let env: NodeJS.ProcessEnv;
  beforeEach(() => {
    home = mkdtempSync(join(tmpdir(), "cm-sync-"));
    const xdg = join(home, "xdg");
    mkdirSync(join(xdg, "opencode"), { recursive: true });
    writeFileSync(join(xdg, "opencode", "opencode.json"), JSON.stringify({ model: "quukk/glm-5.2" }), "utf8");
    env = { XDG_CONFIG_HOME: xdg };
  });
  afterEach(() => {
    rmSync(home, { recursive: true, force: true });
  });

  it("allowFs=false 时把限制写进「本 agent 专属」的派生配置", () => {
    const path = syncAgentPermissionConfig(
      "opencode",
      snapshot([{ agent: "opencode", nodeId: "n1", allowFs: false }]),
      { env, home },
    );
    expect(path).toBe(join(home, ".agentsbb", "opencode-device-opencode.json"));
    const config = JSON.parse(readFileSync(path!, "utf8")) as Record<string, any>;
    expect(config.permission.bash).toBe("deny");
    expect(config.tools.write).toBe(false);
  });

  it("未限制时不写限制键（保持用户原配置）", () => {
    const path = syncAgentPermissionConfig(
      "opencode",
      snapshot([{ agent: "opencode", nodeId: "n1", allowFs: true }]),
      { env, home },
    );
    const config = JSON.parse(readFileSync(path!, "utf8")) as Record<string, unknown>;
    expect(config.permission).toBeUndefined();
    expect(config.tools).toBeUndefined();
  });

  it("非 opencode 的 agent 没有落盘派生配置（限制靠 argv 表达）", () => {
    expect(syncAgentPermissionConfig("codex", snapshot([{ allowFs: false }]), { env, home })).toBeNull();
  });

  it("只有运维 agent 关了读写时，对话 agent 的派生配置不带限制键（运维不连坐）", () => {
    const path = syncAgentPermissionConfig(
      "opencode",
      snapshot([
        { agent: "ops", nodeId: "n-ops", allowFs: false },
        { agent: "opencode", nodeId: "n1", allowFs: true },
      ]),
      { env, home },
    );
    const config = JSON.parse(readFileSync(path!, "utf8")) as Record<string, unknown>;
    expect(config.permission).toBeUndefined();
    expect(config.tools).toBeUndefined();
  });

  it("重算限制时不能删掉既有行为规范文件（审查 G10：空串 ≠ 清空）", () => {
    const behaviorPath = writeOpencodeBehaviorFile("opencode", "每句话都要简短。", home);
    expect(behaviorPath).toBeTruthy();

    const path = syncAgentPermissionConfig(
      "opencode",
      snapshot([{ agent: "opencode", nodeId: "n1", allowFs: false }]),
      { env, home },
    );
    // 文件还在，且派生配置仍然指向它。
    expect(readFileSync(behaviorPath!, "utf8")).toContain("每句话都要简短。");
    const config = JSON.parse(readFileSync(path!, "utf8")) as { instructions: string[] };
    expect(config.instructions).toContain(behaviorPath);
    expect((config as unknown as Record<string, any>).permission.bash).toBe("deny");
  });
});

describe("B1 接线：serve 默认路径必须真正带上 allowFs 限制（审查阻断项验收）", () => {
  const isWin = process.platform === "win32";

  /**
   * 一个「假的 opencode」：把本次 spawn 实际收到的 argv 与
   * `process.env.OPENCODE_CONFIG` 指向的**文件内容**追加到 dump 文件，然后退出 1。
   *
   * 为什么不用 mock：`node:child_process` 是被 vitest externalize 的内置模块，
   * vi.mock 拦不住，真机上一跑就会启动真实 opencode。用一个真实的可执行文件走
   * 完整 spawn 链路，测到的才是「子进程实际拿到什么」，而不是我们算出来的变量。
   */
  function createFakeOpencode(dir: string): { execPath: string; dumpPath: string } {
    const dumpPath = join(dir, "spawns.jsonl");
    const scriptPath = join(dir, "fake-opencode.cjs");
    writeFileSync(scriptPath, [
      "const fs = require('node:fs');",
      `const out = ${JSON.stringify(dumpPath)};`,
      "let content = null;",
      "try { content = process.env.OPENCODE_CONFIG ? fs.readFileSync(process.env.OPENCODE_CONFIG, 'utf8') : null; } catch {}",
      "fs.appendFileSync(out, JSON.stringify({ argv: process.argv.slice(2), configPath: process.env.OPENCODE_CONFIG || '', content }) + '\\n');",
      "process.exit(1);",
    ].join("\n"), "utf8");
    const execPath = join(dir, isWin ? "opencode.cmd" : "opencode");
    writeFileSync(
      execPath,
      isWin ? `@echo off\r\nnode "${scriptPath}" %*\r\n` : `#!/bin/sh\nexec node "${scriptPath}" "$@"\n`,
      { mode: 0o755 },
    );
    if (!isWin) chmodSync(execPath, 0o755);
    return { execPath, dumpPath };
  }

  it("serve 子进程能读到的 OPENCODE_CONFIG 里有 permission/tools 拒绝键", async () => {
    const dir = mkdtempSync(join(tmpdir(), "cm-serve-"));
    const permPath = join(dir, "agent-permissions.json");
    const xdg = join(dir, "xdg");
    mkdirSync(join(xdg, "opencode"), { recursive: true });
    writeFileSync(join(xdg, "opencode", "opencode.json"), JSON.stringify({ model: "quukk/glm-5.2" }), "utf8");
    // 快照里这台设备的 opencode 关了读写 —— 走真实的
    // loadPermissionSnapshot() → fsRestriction()，而不是直接塞 opts.fsRestricted，
    // 否则测不到「局部值没合并进 opts」这个 bug（Ray 的 B1 就漏在这）。
    writePermissionSnapshot(
      snapshot([{ agent: "opencode", nodeId: "n1", allowFs: false }]),
      { path: permPath },
    );
    clearPermissionCache();

    const prevPerm = process.env[PERMISSION_FILE_ENV];
    const prevXdg = process.env.XDG_CONFIG_HOME;
    const prevServer = process.env.CLAWMESSENGER_OPENCODE_SERVER;
    process.env[PERMISSION_FILE_ENV] = permPath;
    process.env.XDG_CONFIG_HOME = xdg;
    delete process.env.CLAWMESSENGER_OPENCODE_SERVER;

    // 派生配置落在真实 home（生产路径），测完恢复原样，别污染开发机。
    const deviceConfigPath = join(homedir(), ".agentsbb", "opencode-device-opencode.json");
    const previousConfig = (() => {
      try {
        return readFileSync(deviceConfigPath, "utf8");
      } catch {
        return null;
      }
    })();
    const fake = createFakeOpencode(dir);

    try {
      // 假 opencode 立刻退出 1 → serve 启动失败 → 回退 run（同样失败）。这里只关心
      // 子进程实际收到的 env，所以吞掉拒绝。
      await runAgentTurn({ execPath: fake.execPath, agentName: "opencode", prompt: "你好" }).catch(() => {});

      const spawns = readFileSync(fake.dumpPath, "utf8")
        .trim()
        .split("\n")
        .filter(Boolean)
        .map((line) => JSON.parse(line) as { argv: string[]; configPath: string; content: string | null });

      const serve = spawns.find((call) => call.argv.includes("serve"));
      expect(serve, "serve 路径必须被走到（否则本用例测不到接线）").toBeTruthy();
      // 关键断言：这是子进程**实际读到**的配置，不是我们算出来的变量。
      expect(serve!.configPath).toBe(deviceConfigPath);
      expect(serve!.content).toBeTruthy();

      const config = JSON.parse(serve!.content!) as Record<string, any>;
      expect(config.permission).toMatchObject({
        read: "deny",
        edit: "deny",
        bash: "deny",
        task: "deny",
      });
      expect(config.tools).toMatchObject({ read: false, write: false, bash: false });
    } finally {
      if (prevPerm === undefined) delete process.env[PERMISSION_FILE_ENV];
      else process.env[PERMISSION_FILE_ENV] = prevPerm;
      if (prevXdg === undefined) delete process.env.XDG_CONFIG_HOME;
      else process.env.XDG_CONFIG_HOME = prevXdg;
      if (prevServer !== undefined) process.env.CLAWMESSENGER_OPENCODE_SERVER = prevServer;
      clearPermissionCache();
      if (previousConfig === null) rmSync(deviceConfigPath, { force: true });
      else writeFileSync(deviceConfigPath, previousConfig, "utf8");
      rmSync(dir, { recursive: true, force: true });
    }
  });

  /**
   * 现场回归（2026-11-04 22:29）：运维轮次回「本轮无法直接执行 shell（会话未
   * 提供 bash 工具），请在本机运行」，磁盘上的 opencode-device-opencode.json
   * 是 permission.bash=deny。
   *
   * 成因：ops 用 opencode 这个执行器，agentName 也是 "opencode"，于是
   *   · fsRestriction 拿 "opencode" 判 → FS_GATE_EXEMPT_AGENTS 的 ops 豁免命不中；
   *   · 同机 hermes 的 allowFs=false 把整机拖进限制态 → 运维跟着受限；
   *   · 并且复用对话 agent 的派生配置，连 bash 工具都被摘掉。
   * 修法是给轮次加「权限身份」agentIdentity=ops，配置也独立成一份。
   */
  it("运维轮次（agentIdentity=ops）不被别的 agent 关了读写连坐，且配置里没有 bash 拒绝键", async () => {
    const dir = mkdtempSync(join(tmpdir(), "cm-serve-ops-"));
    const permPath = join(dir, "agent-permissions.json");
    const xdg = join(dir, "xdg");
    mkdirSync(join(xdg, "opencode"), { recursive: true });
    writeFileSync(join(xdg, "opencode", "opencode.json"), JSON.stringify({ model: "quukk/glm-5.2" }), "utf8");
    writePermissionSnapshot(
      snapshot([
        { agent: "hermes", nodeId: "n-hermes", allowFs: false },
        { agent: "opencode", nodeId: "n-open", allowFs: true },
        { agent: "ops", nodeId: "n-ops", allowFs: true },
      ]),
      { path: permPath },
    );
    clearPermissionCache();

    const prevPerm = process.env[PERMISSION_FILE_ENV];
    const prevXdg = process.env.XDG_CONFIG_HOME;
    const prevServer = process.env.CLAWMESSENGER_OPENCODE_SERVER;
    const prevOpencodeConfig = process.env.OPENCODE_CONFIG;
    process.env[PERMISSION_FILE_ENV] = permPath;
    process.env.XDG_CONFIG_HOME = xdg;
    delete process.env.CLAWMESSENGER_OPENCODE_SERVER;
    // OPENCODE_CONFIG 非空时 opencodeServeEnv 直接跳过派生（用户自管配置），
    // 那样测不到本用例要断言的东西。
    delete process.env.OPENCODE_CONFIG;

    const opsConfigPath = join(homedir(), ".agentsbb", "opencode-device-ops.json");
    const previousOpsConfig = (() => {
      try {
        return readFileSync(opsConfigPath, "utf8");
      } catch {
        return null;
      }
    })();
    const fake = createFakeOpencode(dir);

    try {
      await runAgentTurn({
        execPath: fake.execPath,
        agentName: "opencode",
        agentIdentity: "ops",
        prompt: "获取本机的 opencode 版本号以及公网 ip",
      }).catch(() => {});

      const spawns = readFileSync(fake.dumpPath, "utf8")
        .trim()
        .split("\n")
        .filter(Boolean)
        .map((line) => JSON.parse(line) as { argv: string[]; configPath: string; content: string | null });

      const serve = spawns.find((call) => call.argv.includes("serve"));
      expect(serve, "ops 轮次也必须走 serve（否则测不到接线）").toBeTruthy();
      // 独立一份配置：不能和对话 agent 的 opencode-device-opencode.json 共用。
      expect(serve!.configPath).toBe(opsConfigPath);
      expect(serve!.content).toBeTruthy();

      const config = JSON.parse(serve!.content!) as Record<string, any>;
      expect(config.permission).toBeUndefined();
      expect(config.tools).toBeUndefined();
    } finally {
      if (prevPerm === undefined) delete process.env[PERMISSION_FILE_ENV];
      else process.env[PERMISSION_FILE_ENV] = prevPerm;
      if (prevXdg === undefined) delete process.env.XDG_CONFIG_HOME;
      else process.env.XDG_CONFIG_HOME = prevXdg;
      if (prevServer !== undefined) process.env.CLAWMESSENGER_OPENCODE_SERVER = prevServer;
      if (prevOpencodeConfig !== undefined) process.env.OPENCODE_CONFIG = prevOpencodeConfig;
      clearPermissionCache();
      if (previousOpsConfig === null) rmSync(opsConfigPath, { force: true });
      else writeFileSync(opsConfigPath, previousOpsConfig, "utf8");
      rmSync(dir, { recursive: true, force: true });
    }
  });
});

describe("快照落盘与读取", () => {
  let dir: string;
  beforeEach(() => {
    dir = mkdtempSync(join(tmpdir(), "cm-perm-"));
    clearPermissionCache();
  });
  afterEach(() => {
    clearPermissionCache();
    rmSync(dir, { recursive: true, force: true });
  });

  it("permissionCachePath 认环境变量覆盖，缺省落在 ~/.agentsbb", () => {
    expect(permissionCachePath({ [PERMISSION_FILE_ENV]: "/tmp/x.json" }, "/home/u")).toBe("/tmp/x.json");
    expect(permissionCachePath({}, "/home/u")).toBe(join("/home/u", ".agentsbb", "agent-permissions.json"));
  });

  it("写盘后能按 nodeId 读回", () => {
    const path = join(dir, "agent-permissions.json");
    const snap = snapshot([{ agent: "codex", nodeId: "n1", allowPrivate: false }]);
    expect(writePermissionSnapshot(snap, { path })).toBe(path);
    const loaded = loadPermissionSnapshot({ path, now: 1 });
    expect(loaded?.agents[0]?.nodeId).toBe("n1");
  });

  it("文件不存在时返回 null（不抛错）", () => {
    expect(loadPermissionSnapshot({ path: join(dir, "missing.json") })).toBeNull();
  });

  it("5s 内走内存缓存；mtime 变化后立即重读（管理员改权限不用等 10s 轮询）", () => {
    const path = join(dir, "agent-permissions.json");
    writePermissionSnapshot(snapshot([{ nodeId: "n1", allowPrivate: true }]), { path });
    expect(loadPermissionSnapshot({ path, now: 1_000 })?.agents[0]?.allowPrivate).toBe(true);
    // 缓存窗口内即便文件被改也读缓存（证明真的没打盘）。
    writeFileSync(path, JSON.stringify(snapshot([{ nodeId: "n1", allowPrivate: false }])), "utf8");
    expect(loadPermissionSnapshot({ path, now: 2_000 })?.agents[0]?.allowPrivate).toBe(true);
    // 过期后 stat 发现 mtime/size 变了 → 立刻重读。
    const loaded = loadPermissionSnapshot({ path, now: 1_000 + 60_000 });
    expect(loaded?.agents[0]?.allowPrivate).toBe(false);
  });

  it("坏文件不影响判定：读作「没有快照」", () => {
    const path = join(dir, "agent-permissions.json");
    writeFileSync(path, "{broken", "utf8");
    expect(loadPermissionSnapshot({ path })).toBeNull();
  });

  it("permissionSignature 忽略 updatedAt，只看权限与行为规范", () => {
    const a = { ...snapshot([{ nodeId: "n1", allowPrivate: false }]), updatedAt: 1 };
    const b = { ...snapshot([{ nodeId: "n1", allowPrivate: false }]), updatedAt: 999 };
    expect(permissionSignature(a)).toBe(permissionSignature(b));
    const c = snapshot([{ nodeId: "n1", allowPrivate: false, behaviorPrompt: "新规范" }]);
    expect(permissionSignature(c)).not.toBe(permissionSignature(a));
  });
});

describe("opencode 行为规范文件", () => {
  it("写内容后返回路径，清空时删文件（否则改了不生效）", () => {
    const home = mkdtempSync(join(tmpdir(), "cm-behavior-"));
    try {
      const path = writeOpencodeBehaviorFile("codex", "  每句话都要简短。  ", home);
      expect(path).toBeTruthy();
      const text = readFileSync(path!, "utf8");
      expect(text).toContain("每句话都要简短。");
      expect(writeOpencodeBehaviorFile("codex", "   ", home)).toBeNull();
      expect(() => readFileSync(path!, "utf8")).toThrow();
    } finally {
      rmSync(home, { recursive: true, force: true });
    }
  });

  it("sanitizeAgentId 挡住路径穿越", () => {
    expect(sanitizeAgentId("../../etc/passwd")).not.toContain("/");
    expect(sanitizeAgentId("a/b")).toBe("a_b");
    expect(sanitizeAgentId(undefined)).toBe("_");
  });

  it("behaviorPromptFor 按 nodeId 取，取不到按 agent 名兜底", () => {
    const snap = snapshot([{ agent: "codex", nodeId: "n1", behaviorPrompt: "规则A" }]);
    expect(behaviorPromptFor(snap, { nodeId: "n1" })).toBe("规则A");
    expect(behaviorPromptFor(snap, { agent: "codex" })).toBe("规则A");
    expect(behaviorPromptFor(snap, { nodeId: "zzz" })).toBe("");
    expect(behaviorPromptFor(null, { nodeId: "n1" })).toBe("");
  });

  it("workDirFor 取工作目录：nodeId 优先、agent 名兜底，未配置/无快照返回空串", () => {
    const snap = snapshot([
      { agent: "codex", nodeId: "n1", workDir: "D:\\工作\\虾说" },
      { agent: "opencode", nodeId: "n2", workDir: "" },
    ]);
    expect(workDirFor(snap, { nodeId: "n1" })).toBe("D:\\工作\\虾说");
    expect(workDirFor(snap, { agent: "codex" })).toBe("D:\\工作\\虾说");
    expect(workDirFor(snap, { nodeId: "n2" })).toBe("");
    expect(workDirFor(snap, { nodeId: "zzz" })).toBe("");
    expect(workDirFor(null, { nodeId: "n1" })).toBe("");
  });
});
