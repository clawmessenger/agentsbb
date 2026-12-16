// @vitest-environment node
import { describe, expect, it } from "vitest";
import { readFile, rm } from "node:fs/promises";
import { mkdirSync, writeFileSync } from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { EventEmitter } from "node:events";
import {
  agentNameFromRcUser,
  detectOpsShell,
  ensureOpencodeInstalled,
  resolveNpmInvocation,
  setupOpsWorkdir,
  windowsCandidateDirs,
} from "./ops.js";
import type { AgentInfo } from "./agents.js";

function agent(pathOverride: string): AgentInfo {
  return { name: "opencode", path: pathOverride };
}

describe("ensureOpencodeInstalled", () => {
  it("returns the discovered opencode without spawning npm when already installed", async () => {
    const spawnCalls: unknown[][] = [];
    const spawnFn = (...args: unknown[]): EventEmitter => {
      spawnCalls.push(args);
      return new EventEmitter();
    };
    const result = await ensureOpencodeInstalled({
      discover: async () => [agent("/usr/local/bin/opencode")],
      spawnFn: spawnFn as unknown as typeof import("node:child_process").spawn,
    });
    expect(result.path).toBe("/usr/local/bin/opencode");
    expect(spawnCalls).toHaveLength(0);
  });

  it("installs via npm when missing and re-discovers afterwards", async () => {
    const spawnCalls: { command: string; args: string[] }[] = [];
    const emitters: EventEmitter[] = [];
    const spawnFn = (command: string, args: string[]): EventEmitter => {
      spawnCalls.push({ command, args });
      const emitter = new EventEmitter();
      emitters.push(emitter);
      return emitter;
    };
    let discoverCount = 0;
    const discover = async (): Promise<AgentInfo[]> => {
      discoverCount += 1;
      return discoverCount === 1 ? [] : [agent("C:\\tools\\opencode.cmd")];
    };
    const promise = ensureOpencodeInstalled({
      discover,
      spawnFn: spawnFn as unknown as typeof import("node:child_process").spawn,
      resolveNpm: () => ({ file: "npm", args: [] }),
    });
    await new Promise((resolve) => setTimeout(resolve, 0));
    emitters[0].emit("close", 0);
    const result = await promise;
    expect(result.path).toBe("C:\\tools\\opencode.cmd");
    expect(spawnCalls).toEqual([{ command: "npm", args: ["install", "-g", "opencode-ai@latest"] }]);
    expect(discoverCount).toBe(2);
  });

  it("rejects with a clear error when npm cannot be resolved", async () => {
    const spawnCalls: unknown[][] = [];
    const spawnFn = (...args: unknown[]): EventEmitter => {
      spawnCalls.push(args);
      return new EventEmitter();
    };
    const promise = ensureOpencodeInstalled({
      discover: async () => [],
      spawnFn: spawnFn as unknown as typeof import("node:child_process").spawn,
      resolveNpm: () => null,
    });
    await expect(promise).rejects.toThrow(/npm is not available/);
    expect(spawnCalls).toHaveLength(0);
  });

  it("rejects when npm install exits non-zero", async () => {
    const spawnCalls: { command: string; args: string[] }[] = [];
    const emitters: EventEmitter[] = [];
    const spawnFn = (command: string, args: string[]): EventEmitter => {
      spawnCalls.push({ command, args });
      const emitter = new EventEmitter();
      emitters.push(emitter);
      return emitter;
    };
    const promise = ensureOpencodeInstalled({
      discover: async () => [],
      spawnFn: spawnFn as unknown as typeof import("node:child_process").spawn,
      resolveNpm: () => ({ file: "npm", args: [] }),
    });
    await new Promise((resolve) => setTimeout(resolve, 0));
    emitters[0].emit("close", 1);
    await expect(promise).rejects.toThrow(/exited with code 1/);
  });

  it("rejects when npm succeeds but opencode is still not discoverable", async () => {
    const emitters: EventEmitter[] = [];
    const spawnFn = (): EventEmitter => {
      const emitter = new EventEmitter();
      emitters.push(emitter);
      return emitter;
    };
    const promise = ensureOpencodeInstalled({
      discover: async () => [],
      spawnFn: spawnFn as unknown as typeof import("node:child_process").spawn,
      resolveNpm: () => ({ file: "npm", args: [] }),
    });
    await new Promise((resolve) => setTimeout(resolve, 0));
    emitters[0].emit("close", 0);
    await expect(promise).rejects.toThrow(/still not discoverable/);
  });
});

describe("resolveNpmInvocation / windowsCandidateDirs", () => {
  it("puts the official opencode install dir ahead of the npm global dir (win32)", () => {
    if (process.platform !== "win32") return;
    // npm 包 opencode-ai 版本滞后于官方安装器：两者并存时官方版必须优先，
    // 否则兜底/探测都会长期报 npm 的旧版本（2026-11-16 现场实测）。
    const dirs = windowsCandidateDirs({
      USERPROFILE: "C:\\Users\\demo",
      APPDATA: "C:\\Users\\demo\\AppData\\Roaming",
    });
    const official = dirs.findIndex((d) => d.toLowerCase().endsWith(".opencode\\bin"));
    const npmGlobal = dirs.findIndex((d) => d.toLowerCase().endsWith("appdata\\roaming\\npm"));
    expect(official).toBeGreaterThanOrEqual(0);
    expect(npmGlobal).toBeGreaterThan(official);
  });

  it("returns plain npm on posix", () => {
    if (process.platform === "win32") return;
    expect(resolveNpmInvocation({ PATH: "" })).toEqual({ file: "npm", args: [] });
    expect(windowsCandidateDirs({})).toEqual([]);
  });

  it("resolves npm.cmd from candidate dirs when the process PATH is broken (win32)", () => {
    if (process.platform !== "win32") return;
    // 现场复现：supervisor 由计划任务拉起，PATH 里 %NVM_HOME% 以字面量形式
    // 挂着、从未展开 —— PATH 扫描一无所获，只能靠候选目录兜底。
    const dir = path.join(os.tmpdir(), `agentsbb-npm-test-${Date.now()}`);
    mkdirSync(dir, { recursive: true });
    writeFileSync(path.join(dir, "npm.cmd"), "@echo off\r\n");
    try {
      const inv = resolveNpmInvocation({ PATH: "" }, [dir]);
      expect(inv).not.toBeNull();
      const flat = [inv!.file, ...inv!.args].join(" ");
      expect(flat).toContain(dir);
    } finally {
      rm(dir, { recursive: true, force: true });
    }
  });

  it("returns null when neither PATH nor candidate dirs contain npm (win32)", () => {
    if (process.platform !== "win32") return;
    const empty = path.join(os.tmpdir(), `agentsbb-npm-empty-${Date.now()}`);
    mkdirSync(empty, { recursive: true });
    writeFileSync(path.join(empty, "placeholder.txt"), "x");
    try {
      expect(resolveNpmInvocation({ PATH: "" }, [empty])).toBeNull();
    } finally {
      rm(empty, { recursive: true, force: true });
    }
  });
});

describe("setupOpsWorkdir", () => {
  it("creates the workdir with an AGENTS.md ops system prompt", async () => {
    const dir = path.join(os.tmpdir(), `agentsbb-ops-test-${Date.now()}`);
    try {
      const returned = await setupOpsWorkdir(dir);
      expect(returned).toBe(dir);
      const md = await readFile(path.join(dir, "AGENTS.md"), "utf8");
      expect(md).toContain("虾说一气运维助手");
      expect(md).toContain("opencode");
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });

  it("scopes a per-agent ops prompt to its own account", async () => {
    const dir = path.join(os.tmpdir(), `agentsbb-ops-test-${Date.now()}`);
    try {
      await setupOpsWorkdir(dir, { opsFor: "opencode_330076275" });
      const md = await readFile(path.join(dir, "AGENTS.md"), "utf8");
      expect(md).toContain("服务范围");
      expect(md).toContain("opencode_330076275");
      expect(md).toContain("不准操作其他智能体");
      // 整机级 stop 会连坐别的账号：提示词必须把它换成按账号的命令。
      expect(md).toContain("agentsbb agent start|stop|restart");
      expect(md).toContain("agentsbb stop");
      expect(md).toContain("--all-agents");
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });

  it("keeps a machine-level ops prompt without a per-agent scope, but makes it strictly single-target", async () => {
    const dir = path.join(os.tmpdir(), `agentsbb-ops-test-${Date.now()}`);
    try {
      await setupOpsWorkdir(dir, { boundAgents: ["opencode", "openclaw", "qwen"] });
      const md = await readFile(path.join(dir, "AGENTS.md"), "utf8");
      expect(md).toContain("服务范围");
      expect(md).not.toContain("你只服务本机智能体账号");
      // 收敛成一个共享 ops 账号后，隔离完全靠提示词：必须写清「一次只服务
      // 一个」「没点名就先问」「禁止批量/整机」。缺任何一条，模型就可能顺手
      // 把同机别的智能体一起动了。
      expect(md).toContain("一次只服务一个");
      expect(md).toContain("`opencode`");
      expect(md).toContain("`openclaw`");
      expect(md).toContain("`qwen`");
      expect(md).toContain("先反问");
      expect(md).toContain("不执行任何操作");
      expect(md).toContain("--all-agents");
      expect(md).toContain("批量");
      // 共享段（意图理解/路径）两种模式复用。机器级下「本账号」指代不明，
      // 容易被理解成「全机都是我的账号」，必须改成本轮对象的口径。
      expect(md).not.toContain("只汇报本账号");
      expect(md).toContain("只汇报本轮指定的这一个智能体");
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });

  // 现场（2026-10-20 13:07）：模型把 PowerShell 的 Get-Content 塞进 bash，报
  // command not found 之后一声不吭，这一轮被判「没有正常收尾」。提示词得先说清
  // 命令工具是什么 shell，并给出等价写法。
  // 0.2.47 的教训：提示词写死 git-bash 是猜的，opencode 在 Windows 上默认用
  // PowerShell —— 提示词必须按探测结果生成，两种形态各自自洽。
  it("tells the ops agent which shell its command tool really is (git-bash)", async () => {
    const dir = path.join(os.tmpdir(), `agentsbb-ops-test-${Date.now()}`);
    try {
      await setupOpsWorkdir(dir, {
        opsFor: "rc_node_3300776275_openclaw",
        agentName: "openclaw",
        shell: { kind: "git-bash", bashPath: "C:\\Program Files\\Git\\bin\\bash.exe" },
      });
      const md = await readFile(path.join(dir, "AGENTS.md"), "utf8");
      expect(md).toContain("git-bash");
      expect(md).toContain("Get-Content");
      expect(md).toContain("$env:USERPROFILE");
      expect(md).toContain("必须先用一句话说明失败原因");
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });

  it("tells the ops agent the truth when the shell is PowerShell", async () => {
    const dir = path.join(os.tmpdir(), `agentsbb-ops-test-${Date.now()}`);
    try {
      await setupOpsWorkdir(dir, { shell: { kind: "powershell" } });
      const md = await readFile(path.join(dir, "AGENTS.md"), "utf8");
      expect(md).toContain("Windows PowerShell");
      expect(md).toContain("Get-Content");
      expect(md).toContain("Select-String");
      expect(md).toContain("必须先用一句话说明失败原因");
      // PowerShell 形态下绝不能再出现「已被固定为 git-bash」的说法。
      expect(md).not.toContain("已被固定为 **git-bash**");
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });

  it("pins git-bash into opencode.json when detected, preserving other keys", async () => {
    const dir = path.join(os.tmpdir(), `agentsbb-ops-test-${Date.now()}`);
    try {
      await setupOpsWorkdir(dir);
      const { writeFile } = await import("node:fs/promises");
      await writeFile(path.join(dir, "opencode.json"), JSON.stringify({ model: "quukk/glm-5.2" }), "utf8");
      await setupOpsWorkdir(dir, { shell: { kind: "git-bash", bashPath: "C:\\Program Files\\Git\\bin\\bash.exe" } });
      const cfg = JSON.parse(await readFile(path.join(dir, "opencode.json"), "utf8")) as Record<string, unknown>;
      expect(cfg.shell).toBe("C:\\Program Files\\Git\\bin\\bash.exe");
      expect(cfg.model).toBe("quukk/glm-5.2");
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });

  it("does not write opencode.json when no git-bash is available", async () => {
    const dir = path.join(os.tmpdir(), `agentsbb-ops-test-${Date.now()}`);
    try {
      await setupOpsWorkdir(dir, { shell: { kind: "powershell" } });
      const { existsSync } = await import("node:fs");
      expect(existsSync(path.join(dir, "opencode.json"))).toBe(false);
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });

  it("rewrites AGENTS.md idempotently", async () => {
    const dir = path.join(os.tmpdir(), `agentsbb-ops-test-${Date.now()}`);
    try {
      await setupOpsWorkdir(dir);
      await setupOpsWorkdir(dir);
      const md = await readFile(path.join(dir, "AGENTS.md"), "utf8");
      expect(md).toContain("虾说一气运维助手");
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  });
});

describe("agentNameFromRcUser", () => {
  it("reads the agent out of the current <agent>_<machineKey> scheme", () => {
    expect(agentNameFromRcUser("opencode_330076275")).toBe("opencode");
    expect(agentNameFromRcUser("hermes_330076275")).toBe("hermes");
  });

  // 旧方案 rc_node_<machineKey>_<agent> 的节点还在服务端跑着，设备上经常新旧混着。
  // 只按新方案切尾巴会返回 rc_node_<machineKey>，拿它当 agent 名去启停就成了
  // 「服务端没有这个智能体」。
  it("reads the agent out of the legacy rc_node_<machineKey>_<agent> scheme", () => {
    expect(agentNameFromRcUser("rc_node_3300776275_hermes")).toBe("hermes");
    expect(agentNameFromRcUser("rc_node_3300776275_opencode")).toBe("opencode");
  });

  it("strips the _ops suffix before parsing", () => {
    expect(agentNameFromRcUser("rc_node_3300776275_hermes_ops")).toBe("hermes");
    expect(agentNameFromRcUser("hermes_330076275_ops")).toBe("hermes");
  });

  it("returns empty for a machine node, which has no agent segment", () => {
    expect(agentNameFromRcUser("rc_node_3300776275")).toBe("");
    expect(agentNameFromRcUser("rc_node_3300776275_ops")).toBe("");
    expect(agentNameFromRcUser("")).toBe("");
    expect(agentNameFromRcUser("   ")).toBe("");
  });
});

describe("detectOpsShell", () => {
  it("returns posix off Windows", () => {
    expect(detectOpsShell({ platform: "linux", exists: () => false }).kind).toBe("posix");
    expect(detectOpsShell({ platform: "darwin", exists: () => false }).kind).toBe("posix");
  });

  it("pins git-bash when a known Git for Windows bash exists", () => {
    const shell = detectOpsShell({
      platform: "win32",
      env: {},
      exists: (p) => p === "C:\\Program Files\\Git\\bin\\bash.exe",
    });
    expect(shell).toEqual({ kind: "git-bash", bashPath: "C:\\Program Files\\Git\\bin\\bash.exe" });
  });

  it("honours the CLAWMESSENGER_OPS_BASH override first", () => {
    const shell = detectOpsShell({
      platform: "win32",
      env: { CLAWMESSENGER_OPS_BASH: "D:\\tools\\bash.exe" },
      exists: (p) => p === "D:\\tools\\bash.exe",
    });
    expect(shell).toEqual({ kind: "git-bash", bashPath: "D:\\tools\\bash.exe" });
  });

  it("falls back to the truth (powershell) when no git-bash is found", () => {
    expect(detectOpsShell({ platform: "win32", env: {}, exists: () => false }).kind).toBe("powershell");
  });
});
