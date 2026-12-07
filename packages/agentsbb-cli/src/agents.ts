import { spawn } from "node:child_process";
import type { ChildProcess } from "node:child_process";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { access, constants } from "node:fs/promises";
import { homedir } from "node:os";
import { delimiter, dirname, join } from "node:path";
import { StringDecoder } from "node:string_decoder";
import { stateHome } from "./paths.js";

import {
  type ActivityStep,
  classifyTool,
  createActivityTracker,
} from "./agent-activity.js";
import { ensureCodexBehaviorPrompt, ensureCodexOutputStyle, ensureCodexFastStart, ensureQwenFastStart } from "./agent-instructions.js";
import { acpTurnSpecFor } from "./agent-acp-providers.js";
import { AcpStartupError, runAcpTurn } from "./acp-turn.js";
import {
  fsGateExempt,
  fsRestriction,
  loadPermissionSnapshot,
  opencodeBehaviorPath,
  sanitizeAgentId,
  writeOpencodeBehaviorFile,
  type PermissionSnapshot,
} from "./agent-permissions.js";
import {
  buildDeviceOpencodeConfig,
  discoverOpencodeConfigPath,
  planCodexCredential,
  readAgentConfig,
  type AgentConfig,
  type CodexCredentialPlan,
} from "./model-providers.js";
import { isSessionId } from "./agent-sessions.js";
import {
  isServeStartupFailure,
  parseServeListeningUrl,
  parseServePassword,
  runServerSession,
} from "./opencode-server.js";
import { classifyTurnError, TurnIncompleteError } from "./turn-error.js";
import { windowsCandidateDirs } from "./win-dirs.js";
import { runSuperWagieTurn } from "./superwagie-turn.js";

// Mirrors knownAgentCLIs in server/internal/integrations/rongcloud/
// discussion_bridge.go — keep both lists in sync.
export const KNOWN_AGENT_CLIS: readonly string[] = [
  "claude", "codex", "opencode", "codebuddy", "codearts", "deveco",
  "openclaw", "hermes", "pi", "omp", "cursor-agent", "kimi",
  "reasonix", "dsh", "kiro-cli", "agy", "qodercli", "qoderclicn",
  "traecli", "grok", "qwen", "qwenpaw", "mcode", "dim", "zeroclaw",
];

export interface AgentInfo {
  name: string;
  path: string;
}

export interface RunAgentTurnOpts {
  execPath: string;
  // Agent CLI name (as in KNOWN_AGENT_CLIS); selects the invocation
  // strategy. When omitted, the prompt always goes via stdin.
  agentName?: string;
  prompt: string;
  model?: string;
  timeoutMs?: number;
  // 原始缓冲上限（只影响「留不留原始 stdout」，不影响解析）。
  maxOutputBytes?: number;
  // 真止损：读到这个量级就掐进程并以 output_truncated 失败收尾。
  // 默认 HARD_OUTPUT_BYTES；测试用它把阈值调到可复现的规模。
  hardOutputBytes?: number;
  // Working directory for the agent CLI process. The ops agent sets this to
  // its workdir so `opencode run` picks up the ops AGENTS.md system prompt.
  cwd?: string;
  onChunk?: (chunk: string) => void;
  // 思考流增量（可选）：claude/codex 的 stream-json 模式下，agent 的
  // thinking/reasoning 过程文本与正文分道回调。不支持思考流的 agent
  // 不调用它，调用方天然降级为纯正文流。
  onReasoningChunk?: (chunk: string) => void;
  // 过程流（可选）：agent 本轮的工具调用步骤。回调的是**全量快照**而非增量，
  // 与 text/reasoning 同语义 —— 调用方只管存最新的那份。仅 stream-json 型
  // agent（claude/codex）会产生，其余 agent 一次都不回调。
  onActivity?: (steps: ActivityStep[]) => void;
  /**
   * 单聊二次确认（仅 ACP 类 agent 生效）：把权限请求抛给调用方，用户点选后
   * 通过 replyOptionId 回写。未设置 = 维持自动批准。类型与 acp-turn 一致，
   * 在此重复声明是为了避免 agents.ts 反向依赖 acp-turn 的内部类型。
   */
  onPermissionRequest?: (req: {
    id: string;
    permission: string;
    choices: Array<{ optionId: string; label: string; reply: "once" | "always" | "reject" }>;
    replyOptionId: (optionId: string) => void;
    reject: () => void;
  }) => void;
  signal?: AbortSignal;
  // 会话隔离键（可选）。多个会话形态共用同一个 agent 二进制，而 agent CLI
  // 默认把它们全塞进自己的「主会话」：openclaw 的默认键就是 agent:main:main，
  // 于是讨论组、普通群聊、私聊共享一串上下文。讨论组里达成过的共识（例如
  // 「没有主题就回『等待主题发布』占位」）会被后续群聊继承，群聊于是答非
  // 所问。支持显式会话键的 agent（当前只有 openclaw 的 --session-key）按
  // 「会话形态 + 会话 id」分桶；不支持的 agent 忽略此参数。
  sessionKey?: string;
  /**
   * 上一轮该 sessionKey 对应的 agent 原生会话 id（见 agent-sessions.ts）。
   * 空 = 开新会话；不支持续接的 agent 会忽略它。
   */
  resumeSessionId?: string;
  /**
   * 本轮事件流里出现的 agent 会话 id（可能是新建的，也可能是续接的那个）。
   * 调用方负责按 sessionKey 落盘，供下一轮 resume。
   */
  onSessionId?: (sessionId: string) => void;
  /**
   * 本轮要注入的**行为规范**（仅私聊非空）。
   *
   * 群聊/讨论组/聊天室的行为准则由服务端拼进 role_prompt，设备端不能再注入一遍；
   * 私聊没有服务端注入点，所以只有私聊轮次会带上它。落在**指令层**（codex 的
   * AGENTS.md 标记块 / opencode 的 instructions 文件），绝不拼进用户消息 ——
   * 见 agent-instructions.ts 顶部的设计说明。
   */
  behaviorPrompt?: string;
  /**
   * 本轮的**权限身份**（缺省 = agentName）。
   *
   * 执行器名和身份名不是一回事：内置运维助手（`ops`）跑的是 opencode 这个
   * 可执行文件，`agentName` 因此是 "opencode"，但它的权限身份是 "ops"。
   * 不分开就会踩两个坑（现场 2026-11-04 22:29）：
   *   · `FS_GATE_EXEMPT_AGENTS` 里的 ops 豁免永远命不中 —— 同机任一对话
   *     agent 关掉读写（本机 hermes 就是 allowFs=false），整机进入限制态，
   *     运维轮次跟着被禁；
   *   · 限制态下会走 opencode 的**对话用派生配置**（permission.bash=deny、
   *     tools.bash=false），于是运维轮次连 bash 工具都没有，只能回用户
   *     「会话未提供 bash 工具，请在本机运行」。
   */
  agentIdentity?: string;
  /**
   * 内部用：本轮是否处于「文件读写禁止」限制态。由 runAgentTurn 从权限快照算出，
   * 递归回退（disableServerMode）时沿用同一个值。
   */
  fsRestricted?: boolean;
  // 内部用：serve 模式起不来时退回 run --format json，递归进来时置 true，
  // 避免二次分流。外部调用方不该传。
  disableServerMode?: boolean;
  // 内部用：ACP 回合起不来时退回 headless 一次性调用，递归进来时置 true。
  // 外部调用方不该传。
  disableAcp?: boolean;
  // 依赖注入：v2 探测用的 fetch（测试里换掉，避免真实网络）。默认全局 fetch。
  v2ProbeFetch?: typeof fetch;
  /**
   * 精简回合：换掉 opencode `build` agent 的系统提示、关掉全部工具，只给
   * 「问一句、拿一段 JSON」的短回合用（当前只有角色推荐）。
   *
   * 实测（quukk/glm-5.2，2026-11-12）：默认 29,397 输入 token / 21~28s，
   * 精简后 1,722 token / 13~18s —— build 的系统提示、15 个工具定义、技能清单
   * 与推荐任务毫无关系，却要每轮重新 prefill。见 DeviceOpencodeConfigOpts.lean。
   */
  lean?: boolean;
  /**
   * 发言回合：只换掉 opencode `build` 的系统提示，**工具保留**。
   *
   * 讨论组/群聊每一轮都要"按角色说一段话"，而 build 那套约 1.9 万 token 的系统
   * 提示（工具使用规范 + 技能清单）与说话无关，却每轮都 prefill 一遍，还会诱导
   * 模型长篇展开。见 DeviceOpencodeConfigOpts.terse。
   */
  terse?: boolean;
  /** 本轮上游用量（输入/输出 token）：目前只有 serve 模式能拿到，用于排查"为什么慢"。 */
  onUsage?: (usage: { inputTokens: number; outputTokens: number; reasoningTokens: number }) => void;
}

// Agents known to reject or hang on stdin-mode invocation get an argv
// strategy: the prompt rides as a CLI argument instead of stdin.
//   claude:   print mode (-p), non-interactive
//   codex:    `exec` subcommand (stdin-mode invocation is rejected)
//   opencode: `run` subcommand (stdin-mode invocation hangs)
//   openclaw: `agent --local --json -m` one-shot message; --json emits a
//             clean result envelope (plain stdout interleaves ANSI-colored
//             log lines with the answer — see parseOpenclawJsonOutput)
//   hermes:   `-z` one-shot prompt (stdin-mode unsupported)
// Keep in sync with agentArgvArgs in server discussion_bridge.go.
export interface AgentArgvContext {
  /** 本轮处于「文件读写禁止」限制态（见 agent-permissions.ts fsRestriction）。 */
  fsRestricted?: boolean;
  /**
   * 上一轮该会话的 **agent 原生会话 id**：能续接的 agent 在这里接上同一个会话
   * （见 agent-sessions.ts 的说明）。空 = 开新会话。
   *
   * 位置敏感：各家的续接参数必须放在它自己的子命令之后、prompt 之前，
   * 所以注入点写在每条策略里，而不是统一拼在 argv 末尾。
   */
  resumeSessionId?: string;
  /**
   * codex 的凭据兜底方案（见 planCodexCredential）。由真正 spawn 的调用方算好
   * 传进来，策略只负责把它拼成 `-c model_providers.<id>.env_key=…`。
   *
   * ⚠️ 不要在这里现场读配置文件：buildAgentArgs 是纯函数，测试与
   * `agentsbb agents --print-args` 之类的诊断路径都会调它，读全局状态会让输出
   * 随本机 config.toml 变形。
   */
  codexCredential?: CodexCredentialPlan | null;
  /**
   * WEB-057：本轮 agent 应该使用的**工作目录根**（设备端全局 workdir）。
   *
   * codex 的 `exec resume <id>` 会从 rollout 里恢复会话自己保存的旧 cwd，覆盖
   * 子进程 spawn 时传入的 cwd —— 表现为虾说平台切换工作目录后，Codex 会话仍
   * 在旧目录读文件。实测（codex-cli 0.169.0）：`codex exec --cd <DIR> … resume
   * <id>` 的参数位置合法，`--cd` 放在 exec 层（resume 之前）对首次与续接会话
   * 都生效。这里由真正 spawn 的调用方把 workdir 传进来，策略只负责拼 argv。
   */
  cwd?: string;
}
type AgentArgvStrategy = (
  prompt: string,
  model?: string,
  sessionKey?: string,
  ctx?: AgentArgvContext,
) => string[];

// The web stores a model as a `provider/model` route. Most agent CLIs take
// that verbatim, but two split it:
//   codex  — `-m` takes a bare slug; the provider comes from config, so the
//            route's provider is applied via `-c model_provider=<id>`.
//            (`-m quukk_direct/glm-5.2` fails with model_not_found.)
//   hermes — `-m <slug> --provider <id>`.
// Verified against codex 0.x and hermes with the 127.0.0.1:49830 gateway.
const MODEL_ROUTE_RE = /^([A-Za-z0-9][A-Za-z0-9._-]{0,127})\/([A-Za-z0-9][A-Za-z0-9._:-]{0,127})$/;

export function splitModelRoute(route: string): { provider: string; model: string } | null {
  const match = MODEL_ROUTE_RE.exec(route);
  return match ? { provider: match[1], model: match[2] } : null;
}

// `agentArgvStrategies` 在本文件里定义于 buildModelArgs **之后**。它是 const，
// 直接写 `agentArgvStrategies[name]` 在可读性上像 TDZ 陷阱（实际调用发生在模块
// 初始化完成后，是安全的），所以统一经这个惰性函数判断：谁在前谁在后都不影响。
function agentHasArgvStrategy(name: string): boolean {
  return agentArgvStrategies[name] !== undefined;
}

/** Renders the model-selection flags for one agent. */
export function buildModelArgs(name: string, model: string | undefined): string[] {
  // codebuddy 的 `--model` 只认它自己的模型 id（`custom-local:<m>` 或云端托管
  // 模型）；传裸模型名会直接要求登录，传自定义网关的 slug 则无意义 —— 它的
  // 模型选择必须走 `CODEBUDDY_MODEL` 环境变量（见 agentRuntimeEnv）。这里只留
  // `--port 0`：不给它固定端口，多个 agent 实例并发时会撞 EADDRINUSE。
  if (name === "codebuddy") return ["--port", "0"];
  // kimi 的 `-m/--model` 收的是它自己的**模型 alias**，而 alias 的形状就是
  // `quukk/glm-5.2` 这种 `provider/model` 路由 —— 2026-11 实测
  // `kimi provider list --json` 的 models key 逐条就是这个 alias，
  // `kimi --help` 也写明 `-m, --model <model>` 的默认值来自 config.toml 的
  // `default_model`（同一个 alias）。所以整段路由直接注入。
  // （旧代码「kimi 一律不注入」是 ACP 目录时代的保守假设，已被 provider list
  // 的实测推翻：它自家别名恰好就是我们存的路由形状。）
  if (name === "kimi") return model ? ["-m", model] : [];
  if (!model) return [];
  const route = splitModelRoute(model);
  // qwen 走 OpenAI 兼容网关，`--model` 只接受上游的裸模型名（`quukk/glm-5.2`
  // 会被它当成未知模型名发给上游）。
  //
  // 它必须留在下面那道「无策略不注入」的守卫**之前**：qwen 在设备端没有 argv
  // 策略（提示词走 stdin），但 `--model` 是它确实支持的参数，守卫先行会把
  // stdin 模式下选好的模型静默丢掉。
  if (name === "qwen") {
    return route ? ["--model", route.model] : ["--model", model];
  }
  // claude：`--model` 收它自己 catalog 解析出的**裸模型 id**（claude_models.go:
  // 340-344 —— daemon 落库并传给 --model 的是裸 ResolvedModel，如
  // `claude-sonnet-4-6`）。设备端静态目录（model-static-catalogs.ts）的 provider
  // `anthropic` 只是给前端分组的，注入前必须剥掉，否则整段路由会被当成未知模型。
  if (name === "claude") {
    return route ? ["--model", route.model] : ["--model", model];
  }
  // agy（Antigravity）：1.0.6 起 --model 收 `agy models` 列出的裸 id
  // （models.go:2407-2452 parseAntigravityModels —— 目录条目没有 provider 字段）。
  // 设备端目录用自造的 `agy` 前缀分组（parseAgyModelsList），注入前同样剥掉。
  if (name === "agy") {
    return route ? ["--model", route.model] : ["--model", model];
  }
  // 没有 argv 策略的 agent 会退化成「裸进程名」（buildAgentArgs 返回 []），给它
  // 追加 `--model` 只会让不认这个参数的 CLI 更早退出（opencode 未知参数就是
  // usage dump + exit 1）。模型选择对这些 agent 本来就无效，不要注入。
  if (!agentHasArgvStrategy(name)) return [];
  if (name === "codex") {
    return route
      ? ["-c", `model_provider=${route.provider}`, "-m", route.model]
      : ["-m", model];
  }
  if (name === "hermes") {
    return route ? ["-m", route.model, "--provider", route.provider] : ["-m", model];
  }
  // cursor-agent：`cursor-agent --model <id>` 收**裸 id**（cursor.go:1045），
  // 目录里用虚拟 provider `cursor` 分组（parseCursorModelsList），注入前剥掉。
  // 旧代码"不注入、跟随账户默认"的结论已被 Go 实现推翻。
  if (name === "cursor-agent") {
    return route ? ["--model", route.model] : ["--model", model];
  }
  // traecli / qodercli / qoderclicn：官方 CLI 文档的参数表没有可注入的模型
  // 选择参数（traecli 的模型由服务端配置；qoder 的模型走它自己的账号体系），
  // 设备端不猜参数名。没有证据就不注入。
  if (name === "traecli" || name === "qodercli" || name === "qoderclicn") return [];
  // pi / omp：pi 的模型选择器原生接受 `provider/id` 与裸 id 整段透传
  // （pi.go:1001-1010，GH #7300）——按首斜杠拆 provider 反而是硬错误
  // （"Unknown provider"），所以整段传，不拆路由。
  if (name === "pi" || name === "omp") {
    return ["--model", model];
  }
  // grok：CLI 的模型 id 是**连字符**形式（`grok models` 实测输出 `quukk-glm-5.2`、
  // 裸 `grok-4.7`），`-m` 也按这个形状收。目录侧为了让前端存得下必须转成
  // 斜杠路由（wire 协议只认单斜杠），注入时再用 grokCliModelId 转回去 ——
  // 转换规则见那里的注释（2026-11 实测，`grok models` exit 0）。
  if (name === "grok") {
    return model ? ["-m", grokCliModelId(model)] : [];
  }
  // zeroclaw：`agent -p <provider> --model <id>` 分别收 provider 与裸模型 id
  // （2026-11-17 真机 0.8.7 实测，`-p custom.quukk --model glm-5.2` 正常出正文）。
  // 目录 route 是 `custom.quukk/glm-5.2`，按首斜杠拆成两段；provider 名本身含点
  // （`custom.quukk`），splitModelRoute 只按 `/` 拆，点号原样保留 —— 正好匹配
  // config.toml 的 `[providers.models.custom.quukk]`。
  if (name === "zeroclaw") {
    return route ? ["-p", route.provider, "--model", route.model] : ["--model", model];
  }
  // dsh：协议的模型字段是 {provider,id} 对（dsh.go:36-40），JSONL 命令在
  // stdin 里拼装（runAgentTurn 的 dsh 专用分支），argv 里没有 --model 这个
  // 旗标——这里返回空，模型信息由 stdin 命令携带。
  if (name === "dsh") return [];
  // mcode / qwenpaw 已在 2026-11-17 真机确认 headless 入口支持 session 级
  // --model provider/model（mcode exec --model「override for this Run only」，
  // qwenpaw task -m「Model override e.g. anthropic/claude-sonnet-4-5」），
  // 两者都走下面通用 fallback 的 `["--model", model]`，不再在此拦截。
  // zeroclaw 有专门的 -p/--model 分支（见上方）。
  // 仍不注入的：dim / reasonix（会话模型走 ACP 或各家账户态，argv 无可靠参数）。
  if (name === "dim" || name === "reasonix") return [];
  return ["--model", model];
}

// grok 的目录 ↔ 注入 id 形状转换（**严格双射**，功能永远正确）。
//
//   `grok models` 输出      wire 目录（前端要单斜杠）   注入 `-m`
//   quukk-glm-5.2     →     quukk/glm-5.2          →  quukk-glm-5.2
//   grok-4.7          →     grok/4.7               →  grok-4.7
//
// 规则：第一个 `-` 之前是 provider，其余是 model；注入用 `route.replace("/","-")`，
// 与原 CLI id 逐字符相同。**不引入 xai 之类的前缀白名单** —— 白名单不可靠，而双射
// 不需要它。
//
// 已知展示局限（可接受，不影响功能）：裸 id `grok-4.7` 在面板里显示为
// `grok/4.7` 而不是 `xai/grok-4.7`；注入出去的仍是 CLI 认的 `grok-4.7`。
//
// 没有 `-` 的 id 在双射里表示不了（`a` ↔ `?/a` 无法既保住原 id 又满足单斜杠
// 路由），实测输出里没有这种 id，遇到就跳过。

/** wire 路由 → grok CLI 的连字符模型 id（`a/b` → `a-b`；无斜杠时原样返回）。 */
export function grokCliModelId(model: string): string {
  const route = splitModelRoute(model);
  if (!route) return model;
  return `${route.provider}-${route.model}`;
}

/** grok CLI 的连字符模型 id → wire 路由（`a-b` → `a/b`）；无法转换时返回 null。 */
export function grokRouteFromCliModelId(cliId: string): string | null {
  const raw = cliId.trim();
  if (!raw) return null;
  const dash = raw.indexOf("-");
  if (dash < 1 || dash === raw.length - 1) return null;
  const candidate = `${raw.slice(0, dash)}/${raw.slice(dash + 1)}`;
  return MODEL_ROUTE_RE.test(candidate) ? candidate : null;
}

// Subprocess environment overrides per agent. Returns the full env to hand to
// spawn() (the caller's env already merged in), or `null` when the agent needs
// no change and should simply inherit.
//
// codebuddy is the only one today: its CLI dropped ANTHROPIC_BASE_URL support
// and only honours the self-hosted-gateway switches `CODEBUDDY_BASE_URL` /
// `CODEBUDDY_AUTH_TOKEN` / `CODEBUDDY_MODEL` (OpenAI-compatible
// `/v1/chat/completions`, verified against quukk). Without these it falls back
// to the WorkBuddy-hosted channel, which answers `Authentication required`
// or 429 weekly-quota once the account limit is hit.
export function agentRuntimeEnv(
  agentName: string | undefined,
  model: string | undefined,
  opts: {
    env?: NodeJS.ProcessEnv;
    config?: AgentConfig | null;
    /** 已算好的 codex 凭据方案；传了就不再读配置（spawn 路径与 argv 共用一份）。 */
    codexCredential?: CodexCredentialPlan | null;
  } = {},
): NodeJS.ProcessEnv | null {
  // qwenpaw（Python CLI）：Windows 管道上 Python 的 stdout 默认编码跟随
  // locale（GBK），回复里的中文会以 GBK 字节流出而我们按 UTF-8 解码 ——
  // 整段正文乱码。PYTHONUTF8=1 强制 Python 进程全程 UTF-8（stdout/stderr/
  // 文件系统），是唯一无需改它源码的修法。
  if (agentName === "qwenpaw") {
    const baseEnv = opts.env ?? process.env;
    return { ...baseEnv, PYTHONUTF8: "1", PYTHONIOENCODING: "utf-8" };
  }
  // codex：0.169 起 `api_key` 被忽略，只认 `env_key` / `http_headers`。用户的
  // config.toml 若还是旧形状（很可能被 opencodex 之类的工具回写成只有
  // `api_key`），每轮都会 401。这里把密钥塞进子进程环境变量，argv 侧再由
  // buildAgentArgs 补 `-c model_providers.<id>.env_key=…` 指过来 —— 密钥不进
  // 命令行，`ps`/日志都看不到。
  if (agentName === "codex") {
    const baseEnv = opts.env ?? process.env;
    const plan = opts.codexCredential !== undefined
      ? opts.codexCredential
      : planCodexCredential(
        opts.config === undefined ? readAgentConfig("codex") : opts.config,
        { provider: model ? splitModelRoute(model)?.provider ?? null : null, env: baseEnv },
      );
    if (!plan) return null;
    return { ...baseEnv, [plan.envKey]: plan.apiKey };
  }
  if (agentName !== "codebuddy") return null;
  const config = opts.config === undefined ? readAgentConfig("codebuddy") : opts.config;
  const endpoint = config?.endpoints[0];
  if (!endpoint) return null;
  const baseEnv = opts.env ?? process.env;
  const route = model ? splitModelRoute(model) : null;
  const chosen = route?.model
    ?? (config?.defaultModel ? splitModelRoute(config.defaultModel)?.model : undefined)
    ?? model;
  const env: NodeJS.ProcessEnv = {
    ...baseEnv,
    CODEBUDDY_BASE_URL: endpoint.baseUrl,
    ...(endpoint.apiKey ? { CODEBUDDY_AUTH_TOKEN: endpoint.apiKey } : {}),
    ...(chosen ? { CODEBUDDY_MODEL: chosen } : {}),
  };
  return env;
}

// 结构化事件流可用性：这些 agent 都能以「逐行 JSON 事件」模式运行，正文增量
// 与工具步骤可被解析（见 parseStreamJsonLine / agent-activity.ts）。claude /
// codex / opencode 原生上报 thinking/reasoning；hermes 上游的 stream_json.py
// 只把 text 与 tool_use/tool_result 写进协议（-q 静默模式还会把 reasoning
// 回调置空），需要跑 scripts/patch-hermes-reasoning.py 把思考接进来 ——
// 没打补丁时它只贡献「逐字正文 + 工具过程」。
// 其余 agent（stdin 模式、或只吐一次性 JSON 信封如 openclaw）不在此列；
// openclaw 的信封里没有 reasoning payload（实测 2026.9.2），只有 toolSummary。
//
// qwen（2026-11-04 加入）：Qwen Code 0.25.3 `-o stream-json
// --include-partial-messages` 的事件协议与 claude 同构（thinking_delta /
// text_delta / assistant / result），解析复用 claude 分支，无需专属映射。
//
// B 类十家（2026-11-04 批量接入，逐家的协议依据见 agentArgvStrategies 与
// parseStreamJsonLine 的分支注释）：
//   - cursor-agent：官方 stream-json 的顶层 `{"type":"thinking","subtype":
//     "delta","text":…}` 事件，仓内真实抓包
//     server/pkg/agent/testdata/cursor-agent-2026.07.20-stream-json.jsonl。
//   - codebuddy：Claude Code fork，`-p --output-format stream-json --verbose`
//     的事件形状与 claude 完全同形，解析复用 claude 分支。
//   - pi / omp：pi 家族 `--mode json` 的 `message_update` 事件携带
//     assistantMessageEvent {type:"thinking_delta", delta:…}（上游 pi.go:555）；
//     omp 是同协议家族的衍生 CLI（上游 builtin_runtimes.go:86-100），共用解析。
//   - kimi：官方文档明确 stream-json 模式「thinking 内容不写入 JSONL」——
//     升级为逐字正文流（text 通道），思考拿不到，如实不虚构。
//   - traecli / qodercli / qoderclicn：一次性 headless 事件流（官方文档自述
//     支持 reasoning 输出），字段按证据优先级实现并标注置信度。
//   - dsh：版本化 stdio JSONL 的原生 thinking 帧（上游 dsh.go:394-396）。
//   - agy：1.1.8 起 `--output-format stream-json`；thought 字段名未实测，用
//     宽松匹配（thinking/thought/reasoning 任一 delta 都当思考），置信度中。
const STREAM_JSON_AGENTS = new Set([
  "claude", "codex", "opencode", "hermes", "qwen",
  "cursor-agent", "codebuddy", "pi", "omp", "kimi",
  "traecli", "qodercli", "qoderclicn", "dsh", "agy",
  // 2026-11-17 实测接入（--help + 真机事件抓包都验过）：
  // grok `streaming-json`、mcode `stream-json`、reasonix `stream-json`。
  // ⚠️ 这个名字集合同时决定「stdout 是否按 JSONL 解析」：漏加会让 JSONL
  // 整段当正文上屏（比没有思考更糟），改 argv 时必须同步加。
  "grok", "mcode", "reasonix",
]);

export function agentSupportsReasoning(name: string | undefined): boolean {
  return name !== undefined && STREAM_JSON_AGENTS.has(name);
}

// codex 凭据兜底：见 agentRuntimeEnv 的 codex 分支。密钥走环境变量，argv 只
// 补一行 `-c …env_key=<名字>`（配置里已经有 env_key 时不补）。

const agentArgvStrategies: Readonly<Record<string, AgentArgvStrategy>> = {
  // kimi 的策略在下方 qwen 之后（stream-json 升级版，含完整协议依据注释）。
  claude: (prompt, model, _sessionKey, ctx) => [
    "-p", prompt,
    // stream-json：逐行 JSON 事件流（thinking_delta / text_delta 可解析，
    // 同时是思考流数据源）。--verbose 是 stream-json 的前置要求。
    "--output-format", "stream-json", "--verbose",
    // ⚠️ --include-partial-messages 是思考流与逐字正文的**唯一**开关：
    // 不带它时 stream_event 只有 message_start / message_stop 这类壳事件，
    // thinking_delta 与 text_delta 都不上报（2026-11-17 本机 2.1.325 实测：
    // 带它 9 条 thinking_delta + 1 条 text_delta，不带则 0 条）。
    // 少这一个参数，web 端就只剩「转圈 → 整段蹦出」，思考卡片永远是空的。
    "--include-partial-messages",
    // 会话续接：同一个群/单聊/讨论组里的下一轮接在上一条会话后面（见
    // agent-sessions.ts）。id 由上一轮的 result/system.init 事件带回来。
    ...(ctx?.resumeSessionId ? ["--resume", ctx.resumeSessionId] : []),
    ...buildModelArgs("claude", model),
  ],
  codex: (prompt, model, _sessionKey, ctx) => [
    "exec",
    // 文件读写禁止：codex 的 `-s/--sandbox read-only` 是**官方**沙箱策略
    // （0.144.6 的 `codex exec --help` 实测：read-only / workspace-write /
    // danger-full-access）。read-only 挡写入与联网，但**仍允许读取** ——
    // 这是 codex 侧能做到的最强限制，做不到「连读都不许」，报告里如实写了。
    //
    // ⚠️ 位置是硬约束（WEB-44，2026-11-25）：`--sandbox` 只属于 `exec` 这一层，
    // 必须紧跟在 `exec` 之后。0.172.0 的 `codex exec resume --help` 里**没有**
    // 这个参数，把它放在 `resume` 后面会被参数解析器判成非法位置并以
    //   tip: to pass '--sandbox' as a value, use '-- --sandbox'
    //   Usage: codex exec resume --json --skip-git-repo-check <SESSION_ID> <PROMPT>
    // 直接退出 —— 设备端只看到「进程异常退出，没有任何输出」。实测
    // `codex exec --sandbox read-only resume --help` 能正常接受该位置。
    // ⚠️ WEB-55（2026-11-25）：不传 --sandbox **不等于**「不限制」——
    // `codex exec` 的默认沙箱就是 read-only（官方 non-interactive-mode 文档：
    // 「默认情况下，codex exec 在只读沙盒中运行」）。所以旧写法在开关打开后
    // 什么都不传，codex 依旧是只读，用户看到的就是「开了本机文件权限，会话里
    // 还提示只读」。
    //
    // ⚠️ 2026-12-01（WIN-WORKDIR）：按 agent 是否配了 workDir 决定沙箱策略。
    // workDir 的语义 = 「会话默认启动目录」+「写入边界」：
    //   - 配了 workDir：用 workspace-write，会话只能在该目录内写，越界写被拒。
    //     Windows 上 workspace-write 依赖 elevated 沙箱后端，且 codex exec **不读**
    //     config.toml 的 [windows] 块 —— 必须在 argv 里显式 `-c windows.sandbox=
    //     "elevated"`（实测：config 里写了不生效、不加 -c 则 setup helper 失败、
    //     加 -c 后目录内可写且 D:\A-project 父目录写被拒）。另外 elevated helper
    //     在卷根下一层（如 D:\A-project）给 D:\ 授写 ACE 报 os error 5，目录再深
    //     一层（如 D:\A-project\qa-backup-silentdrop）才正常 —— 请指向足够深的目录。
    //   - 没配 workDir：用 danger-full-access，全局可写（保持原「不设边界」语义）。
    // fsRestricted（用户显式禁写）优先级最高，恒 read-only。
    ...(ctx?.fsRestricted
      ? ["--sandbox", "read-only"]
      : ctx?.cwd
        ? ["--sandbox", "workspace-write", "-c", 'windows.sandbox="elevated"']
        : ["--sandbox", "danger-full-access"]),
    // WEB-057：显式把设备端全局 workdir 传给 codex，作为会话工作目录根。
    // 必须在 exec 层（resume 之前）给出：`codex exec resume <id>` 会从 rollout
    // 里恢复会话自己保存的旧 cwd，覆盖 spawn 的 cwd —— 这正是「平台换了工作目录，
    // Codex 会话还在旧目录读文件」的根因。实测 codex-cli 0.169.0：`--cd` 放在
    // `--sandbox` 之后、`resume` 之前，首次会话和续接会话都接受（参数位置合法，
    // 假 id 时只报 no rollout found，不会判非法参数）。没有配置 workdir 时不传，
    // 保持旧行为（codex 用自己那套默认目录）。
    ...(ctx?.cwd ? ["--cd", ctx.cwd] : []),
    // 续接要换成 `exec resume <id> <prompt>` 的子命令形态（prompt 必须跟在 id
    // 后面）。实测 0.144.6：`codex exec resume <uuid> "hi" --json` 会被正常接受，
    // 不存在的 id 报 `no rollout found for thread id …`（见 agent-sessions.ts 的
    // isStaleSessionError，那条错误会被识别并自动改用新会话重跑）。
    ...(ctx?.resumeSessionId
      ? ["resume", ctx.resumeSessionId, prompt]
      : [prompt]),
    // --json：JSONL 事件流（reasoning.item_start/delta 等可解析）。实测
    // codex 0.144：未信任目录需 --skip-git-repo-check；stdin 模式会挂起
    // 等输入，必须保持 argv 模式（runAgentTurn argvMode 下 stdin 已 end）。
    // 这两个参数 0.172.0 的 `exec resume` usage 里仍列出，放在 prompt 之后安全。
    "--json", "--skip-git-repo-check",
    ...buildModelArgs("codex", model),
    ...(ctx?.codexCredential?.args ?? []),
  ],
  // --format json --thinking：opencode 1.19 起支持逐行 JSON 事件（reasoning /
  // tool_use / text / step_start / step_finish），是思考流与过程流的数据源。
  // 不传这两个参数时它只输出「格式化好的纯文本」，思考与工具步骤全都拿不到
  // ——私聊里「AI 答了但看不到它想了什么、调了什么」就是这么来的。
  // ⚠️ `--format` 是 1.19 才有的参数；更老的 opencode 收到未知参数会直接退出。
  opencode: (prompt, model, _sessionKey, ctx) => [
    "run", prompt,
    "--format", "json", "--thinking",
    // `-s/--session <id>`：续接该会话（`-c/--continue` 是「目录里最近一个」，
    // 会把不同群聊串成一条，这里绝不能用）。
    ...(ctx?.resumeSessionId ? ["-s", ctx.resumeSessionId] : []),
    ...buildModelArgs("opencode", model),
  ],
  // --session-key 把这一轮绑到「会话形态 + 会话 id」的独立会话上。不带它时
  // openclaw 一律走默认主会话（agent:main:main），群聊会被讨论组的上下文
  // 带跑（见 RunAgentTurnOpts.sessionKey）。
  openclaw: (prompt, model, sessionKey) => [
    "agent", "--local", "--json", "-m", prompt,
    ...(sessionKey ? ["--session-key", sessionKey] : []),
    ...buildModelArgs("openclaw", model),
  ],
  // hermes chat -q … --format stream-json：1.0+ 的 one-shot 结构化事件流
  // （system/init → text 增量 / tool_use / tool_result → result）。旧的
  // `-z <prompt>` 只有「最后一坨正文」，工具过程与逐字上屏都拿不到，群聊里
  // 就只能等整包落地。--oneshot 保证非 TTY 下也是「答完即退」。
  hermes: (prompt, model, _sessionKey, ctx) => [
    "chat", "-q", prompt, "--oneshot", "--format", "stream-json",
    // 会话续接（`-r/--resume`）：hermes 的会话文件按 id 落盘，跨进程可续。
    ...(ctx?.resumeSessionId ? ["--resume", ctx.resumeSessionId] : []),
    ...buildModelArgs("hermes", model),
  ],
  // qwen（Qwen Code 0.25.3，gemini-cli 分支）：`-p` 官方定义是「Appended to
  // input on stdin (if any)」——argv 与 stdin 共存，不是 kimi 那种「-p 即非交互
  // 唯一入口」的二选一。所以策略成立时 prompt 走 argv（8000 字内），超长仍可
  // 退回 stdin 模式（buildAgentArgs 的老逻辑），两种形态都能答，不会挂起。
  //
  // `-o stream-json --include-partial-messages`：逐行 JSON 事件流，事件形状与
  // claude **完全同构**（本机 0.25.3 + quukk 网关 glm-5.2 实测，2026-11-04）：
  //   {"type":"stream_event","event":{"type":"content_block_delta",…,
  //     "delta":{"type":"thinking_delta","thinking":"…"}}}   ← 思考流
  //   {"type":"stream_event",…,"delta":{"type":"text_delta","text":"…"}}  ← 正文流
  //   {"type":"assistant","message":{"content":[…]}}        ← 含 thinking/text 块
  //   {"type":"result","result":"全文"}                     ← 权威全文
  // 现有 parseStreamJsonLine 的 claude 分支可直接消化，无需 qwen 专属映射；
  // 工具过程也顺带接通（content_block_start tool_use / assistant tool_use 块）。
  //
  // --include-partial-messages 是思考流的前置条件：不带它时 stream_event 里
  // 只有 goal_state / message_start / message_stop 这几个壳事件，thinking_delta
  // 与 text_delta 都不会上报（实测抓取确认）。qwen 自己还有 `-y/--yolo`，但
  // 设备端不需要工具自动批准——聊天场景模型几乎不调工具，真实调用时它会以
  // permission_denials 记录并继续文本回合（实测），保持默认即可。
  //
  // `--model` 注入仍在 buildModelArgs 的 qwen 专属分支（只收上游裸 slug），
  // 与本策略互不干扰。
  qwen: (prompt, model, _sessionKey, ctx) => [
    "-p", prompt,
    "--output-format", "stream-json", "--include-partial-messages",
    // `-r/--resume <id>`：按会话 id 续接（`-c` 是「本项目最近一个」，会串台）。
    ...(ctx?.resumeSessionId ? ["-r", ctx.resumeSessionId] : []),
    ...buildModelArgs("qwen", model),
  ],
  // cursor-agent（官方 headless：cursor.com/docs/cli/headless）：`-p <prompt>
  // --output-format stream-json` 是官方文档的一行式非交互入口；`-p` 的 prompt
  // 走 argv（与 claude 同形），超长时退回 stdin 模式由通用兜底接住。
  //
  // 事件协议字段零猜测：仓内有真实抓包
  // server/pkg/agent/testdata/cursor-agent-2026.07.20-stream-json.jsonl ——
  // 顶层 `{"type":"thinking","subtype":"delta","text":…}` 即思考流（cursor.go:186-203
  // 同款消费方式），正文在 `assistant` 消息与末尾 `result`。不加
  // --stream-partial-output：抓包证明不带它思考增量也逐条上报，正文的
  // assistant/result 全文语义更稳（partial 模式会引入需要去重的增量正文块）。
  // 模型选择：`--model <裸 id>`（cursor.go:1045）。目录里 curl 的 `cursor/<id>`
  // 路由由 buildModelArgs 剥回裸 id —— 与 Go 的 ResolvedModel 落库形状一致。
  "cursor-agent": (prompt, model) => [
    "-p", prompt,
    "--output-format", "stream-json",
    ...buildModelArgs("cursor-agent", model),
  ],
  // codebuddy（Claude Code fork）：argv 形状完整对齐上游 daemon
  // （server/pkg/agent/codebuddy.go:38-61）：`-p` 非交互 + stream-json 双向 +
  // --verbose。与 claude 完全同形的协议意味着思考解析直接复用 claude 分支。
  //
  // ⚠️ 不注入 --model：codebuddy 的 `--model` 只认它自己的模型 id，传裸模型名
  // 会直接要求登录（见 buildModelArgs 的 codebuddy 分支——只保留 `--port 0`）。
  // 模型选择继续走它专属的 CODEBUDDY_MODEL 网关 env（agentRuntimeEnv，
  // agents.ts:192-213），argv 策略的加入不改变那条 env 链路。
  //
  // 不带上游的 --permission-mode bypassPermissions / --disallowedTools：聊天
  // 场景模型几乎不调工具，设备端也没有 ACP 权限桥需要 bypass；少传参数降低
  // 对 CLI 版本的耦合。
  codebuddy: (prompt, _model, _sessionKey, ctx) => [
    "-p", prompt,
    "--output-format", "stream-json", "--verbose",
    // 同 claude：codebuddy 是 Claude Code 分支，--include-partial-messages
    // （--help 实机确认存在）才吐 thinking_delta / text_delta；不带只有整段
    // assistant 消息，思考与逐字正文都拿不到。
    "--include-partial-messages",
    // ⚠️ 不能带 --input-format stream-json（上游 daemon 同款参数在这里是坑）：
    // 它把 stdin 当「流式输入消息」消费，而设备的 stdin 在 spawn 后立即关闭 ——
    // 空 stdin 让 codebuddy 静默 exit 0、一个事件都不吐（2026-11-10 实测：
    // 同一 argv 去掉该参数即正常出 init/assistant/result）。设备端是一次性
    // 单轮，没有第二条用户消息要喂，这个参数没有存在价值。
    // 会话续接：与 claude 同族（Claude Code fork），--resume 语义一致。
    ...(ctx?.resumeSessionId ? ["--resume", ctx.resumeSessionId] : []),
    ...buildModelArgs("codebuddy", undefined),
  ],
  // pi / omp（pi 协议家族，上游 builtin_runtimes.go:86-100 把 omp 派发给 pi
  // backend）：上游 buildPiArgs（pi.go:980-1029）的一次性形态是
  // `pi -p --mode json`，prompt 官方语义走 stdin 管道（"Pi reads piped stdin
  // to EOF as its initial prompt in print/JSON mode"，pi.go:421）——这是
  // 设备端「一次 spawn + stdin 收提示词」模型的天然契合点，不需要 ACP/RPC
  // 长驻会话（报告 §4 的判断：`--mode rpc` 是 JSON-RPC 长驻进程，为它引入
  // 会话生命周期管理成本过高；`--mode json` 的一次性事件流同源且够用）。
  //
  // 事件：`message_update` 携带 assistantMessageEvent {type:"thinking_delta",
  // delta:…} / {type:"text_delta", delta:…}（pi.go:545-559），thinking_delta
  // 即思考流。prompt 必须留在 stdin：pi 的 npm shim 在 Windows 上会把 argv
  // 里的提示词重新分词（pi.go:421-425 注释），所以这条策略不携带 prompt。
  //
  // buildModelArgs 对 pi/omp 走默认 `--model <整个路由>`：pi 自己的解析器
  // 接受 `provider/id` 与裸 id（pi.go:1001-1010，GH #7300——按首斜杠拆
  // provider 反而是硬错误），所以整段透传是正确形态。
  pi: (_prompt, model) => [
    "-p", "--mode", "json",
    ...buildModelArgs("pi", model),
  ],
  omp: (_prompt, model) => [
    "-p", "--mode", "json",
    ...buildModelArgs("omp", model),
  ],
  // kimi：官方唯一「不打开 TUI」的非交互入口是 `-p/--prompt`（kimi Command
  // 参考原文："Run a single prompt non-interactively and stream the Assistant
  // output to stdout. This mode does not open the TUI"）。
  //
  // ⚠️ 这条策略是必须的，不是优化：过去 kimi 没有策略 → buildAgentArgs 返回 []
  // → 实际 spawn 的是**裸 `kimi`**（交互式 TUI）。TUI 在 Windows 上拿不到
  // console 时直接退出，stderr 只有一句
  // `No Windows console found. Are you running cmd.exe?`（生产事故实证，
  // 设备端由 VBS 自启、没有 console，所以 100% 复现）。
  //
  // 把既有的 `-p` 策略从 `--output-format text` 升级为 stream-json（官方文档
  // moonshotai.github.io/kimi-code /reference/kimi-command：`--output-format`
  // 只能与 `-p` 同用，取值 text / stream-json）。stream-json 模式下官方明确
  // 「thinking 内容不会写入 JSONL」（text 模式下思考走 stderr）——所以这次
  // 升级拿到的是**逐字正文流 + result 权威全文**，思考通道在 kimi 上预期为空，
  // 如实降级，不虚构思考。
  //
  // stdout 从「答完一整包」变成逐行事件后，正文增量与工具过程（activity）
  // 全链路复用 stream-json 管线（Kimi Code 是 Claude Code 协议族的实现，
  // 事件形状同构，claude 分支直接消化）。仍不注入 --model（它的 -m 只认自家
  // 别名，见 buildModelArgs 的 kimi 分支）。
  kimi: (prompt, model, _sessionKey, ctx) => [
    "-p", prompt, "--output-format", "stream-json",
    // 会话续接：`-S/--session <id>`（2026-11-18 实测 2.5.2：带上
    // `session_x` 能答出上一轮记住的数字，meta 事件回同一个 session_id）。
    // 不用 `-c`：那是「本目录最近一条」，同机多会话会串台。
    ...(ctx?.resumeSessionId ? ["--session", ctx.resumeSessionId] : []),
    // 模型选择：`-m` 收 provider/model alias（见 buildModelArgs 的 kimi 分支，
    // 2026-11 用 `kimi provider list --json` 实测确认）。
    ...buildModelArgs("kimi", model),
  ],
  // traecli：官方一次性 headless 入口是 `exec [PROMPT] --json`（docs.trae.cn
  // cli_command-line-parameters），事件流与它的 ACP 模式同源。不为它引入
  // `traecli acp serve` 的 ACP 会话管理（报告 §4：优先一次性 headless）。
  //
  // ⚠️ 置信度标注：exec JSONL 事件的 thought 字段名**待装机实测**（本机未装）。
  // 本仓上游对 traecli 走的是 ACP（traecli.go:111），ACP 侧的思考事件
  // `agent_thought_chunk` 有真实测试桩（traecli_test.go:55，traecli v0.120.42
  // 真实抓包格式）。exec JSONL 的解析按「宽松匹配 thought/thinking/reasoning
  // 增量」实现（见 parseStreamJsonLine），命中任何一种都当思考——字段名确认
  // 后收窄即可，方向不会错。
  traecli: (prompt) => [
    "exec", prompt, "--json",
  ],
  // qodercli：官方自述 `-p <prompt> --output-format stream-json` 可在脚本里
  // observe reasoning process（docs.qoder.com/cli/run-in-scripts +
  // cli-reference）。上游走的是 ACP（qoder.go:22-30），stream-json 是设备端
  // 更合算的一次性入口。
  //
  // ⚠️ 置信度标注：stream-json 模式的 thought 字段名**待装机实测**（官方文档
  // 描述了能力但没给事件样例），解析同样走宽松匹配（thinking/thought/
  // reasoning 任一 delta 都当思考），并在 system/init 后的 assistant 事件里
  // 兼容 claude 同形的 content 块——Qoder 与 Claude Code 系出同门的形态不少，
  // claude 分支先兜住正文。
  qodercli: (prompt) => [
    "-p", prompt, "--output-format", "stream-json",
  ],
  // qoderclicn：CN 区独立分发的同一 backend（qoder.go:34-38），argv 与解析
  // 与 qodercli 完全共享，纯注册。
  qoderclicn: (prompt) => [
    "-p", prompt, "--output-format", "stream-json",
  ],
  // dsh（DeepSeek DSH bundle）：上游 Multica 走的是版本化 stdio JSONL 协议
  // （DshProtocolVersion=1，dsh.go:13-30）。设备端复用同一条一次性 spawn
  // 模型：`--profile multica --stdio` 启动、提示词作为 execute 命令写进
  // stdin、stdout 逐行吐 JSONL 帧——thinking 帧是协议原生
  // （dsh.go:394-396 `case "thinking": MessageThinking`）。
  //
  // stdin 里发 {"v":1,"type":"execute","prompt":…}：协议是「启动后等 ready
  // 再收命令」的行式协议，不是 claude 那种裸文本 stdin。模型选择带
  // provider/model（协议的 model 字段就是 {provider,id} 形，dsh.go:36-40），
  // reasoning_effort 不注入（设备端没有档位选择）。
  dsh: (_prompt, model) => [
    "--profile", "multica", "--stdio",
    ...buildModelArgs("dsh", model),
  ],
  // agy（Antigravity，Gemini CLI 血统）：上游 buildAntigravityArgs
  // （antigravity.go:780-806）的一次性形态是
  // `agy -p <prompt> --dangerously-skip-permissions --output-format
  // stream-json`。1.1.8 起支持 stream-json（antigravity.go:22-24）。
  //
  // ⚠️ 置信度标注（报告三点存疑之一）：stream-json 事件里的思考字段名
  // **需实测**——上游 backend 只消费了 step_update 的 text_delta 与 usage
  // （antigravity.go:46 只有 thinking_tokens 统计），没透传思考正文。解析按
  // 宽松匹配实现：thinking/thought/reasoning 任一 delta 事件都当思考，绝不
  // 硬猜单一字段名。--dangerously-skip-permissions 是上游同款（聊天场景
  // 没有交互确认通道，不传它会卡在权限询问）。
  agy: (prompt, model) => [
    "-p", prompt, "--dangerously-skip-permissions",
    "--output-format", "stream-json",
    ...buildModelArgs("agy", model),
  ],
  // B 类第二批（2026-11-10 全量真机接入，逐家实机验证过 headless 入口）。
  // 这一批统一走**纯文本输出**而不是各家的事件流：deveco/grok/dim 的事件或
  // 格式化输出没有稳定协议文档，mcode/reasonix 的 stream-json 事件形状未经
  // 真机抓包确认 —— 拿不到证据就不上解析分支，stdout 即正文（raw 通道），
  // 思考通道如实为空。模型选择都走各家自己的账户/配置文件，不注入 --model
  //（见 buildModelArgs 的对应分支），避免把不认的路由塞给 CLI 导致启动即退。
  //
  // deveco（华为 DevEco CodeGenie，opencode 血统）：`deveco run [message..]`
  // 是官方一次性入口（deveco run --help：不进 TUI，跑完退出）；默认 --format
  // default 输出格式化正文。裸 `deveco` 是交互 TUI —— 2026-11-10 现场：TUI
  // 在无 console 的 spawn 下喷 80 万字节进度条后被掐，整个回合 agent_failed。
  deveco: (prompt, model) => [
    "run", prompt,
    // 模型选择：opencode 血统的 `run --model provider/model`，Go 侧同款
    // （deveco.go:105 `args = append(args, "--model", opts.Model)`）。
    ...buildModelArgs("deveco", model),
  ],
  // codearts（华为 CodeArts Doer，同 opencode 血统）：`codearts run [message..]`
  // 是一次性入口（run --help：run codearts with a message），默认 --format
  // default 输出格式化正文。裸 `codearts` 是 TUI —— 2026-11-10 现场：没有策略
  // 时 spawn 的 TUI 把启动横幅「正在启动中…」当正文发了出去（answered-turns
  // 里落地成 `| * 正在启动中...`），看起来「有回复」其实一个字都没答。
  // ⚠️ 与 TUI 登录态无关：headless 还要华为云 CODEARTS_CLI_AK/SK 环境变量，
  // 缺了它会以纯文本报「认证失败」，这条错误现在会如实当正文回给用户。
  codearts: (prompt, model) => [
    "run", prompt,
    // 模型选择：同 opencode 血统的 `run --model provider/model`，对齐
    // codearts.go:86 的注入位置。
    ...buildModelArgs("codearts", model),
  ],
  // mcode（Minimax Code）：`mcode exec [prompt]` 官方自述「Run one prompt
  // without starting the TUI」；不带 --output-format 时默认 text。裸 `mcode`
  // 在无 TTY 下直接拒绝（"interactive mode requires a TTY"）。
  mcode: (prompt, model) => [
    // stream-json：官方 --help 的取值是 text / json / stream-json。实测
    // 0.7.6（2026-11-17）事件形状：
    //   {"type":"item.started","item":{"id":"…:reasoning","type":"reasoning","contentDelta":"Th"}}
    //   {"type":"item.updated","item":{…,"contentDelta":"…"}}   ← 思考/正文增量
    //   {"type":"item.completed","item":{…,"content":"全文"}}   ← 快照
    //   {"type":"exec.completed","result":{"output":"全文"}}    ← 权威全文
    // 用 text 时思考全丢、正文一次性落地（web 端只看到转圈）。
    "exec", prompt, "--output-format", "stream-json",
    // `mcode exec --model provider/model`（官方「override for this Run only」），
    // 真机 --help 确认；--model 加在 exec 子命令后，不是顶层。
    ...buildModelArgs("mcode", model),
  ],
  // qwenpaw（QwenPaw，Python venv CLI）：`qwenpaw task -i <instruction>` 是
  // 官方 headless 单任务入口（task --help：Run a single task instruction
  // headlessly）。stdout 是「INFO 日志行 + 末尾一个 JSON 信封
  // {status, elapsed_seconds, response, usage}」，信封由 extractQwenpawReply
  // 在收尾时整段提取（见 emitsJsonEnvelope / close 分支）。
  // ⚠️ 中文经 .cmd shim + cmd.exe 的 %* 透传本身是 UTF-16 安全的，但 Python
  // 在 Windows 管道上的 stdout 默认编码是 locale（GBK），回复正文会整体乱码
  // —— agentRuntimeEnv 给 qwenpaw 注入 PYTHONUTF8=1 强制 UTF-8 输出。
  qwenpaw: (prompt, model) => [
    "task", "-i", prompt,
    // `qwenpaw task -m provider/model`（官方「Model override」session 级，
    // 与 ACP 的 set_model 写 agent.json 是两条路）；真机 2.x --help 确认。
    ...buildModelArgs("qwenpaw", model),
  ],
  // dim（DimAgent）：`dim exec [prompt]` 官方一次性入口；裸 `dim` 是 TUI，
  // 且在未信任目录直接退出（"not a trusted folder"，设备 workdir 需先跑一次
  // 交互式 dim 完成信任）。stdout 为正文文本。
  dim: (prompt) => [
    "exec", prompt,
  ],
  // grok（xAI Grok Build）：`-p/--single <PROMPT>` 官方 headless 单轮
  // （grok --help：Single-turn prompt. Prints the response to stdout and
  // exits），默认 --output-format plain 即纯正文。裸 `grok [PROMPT]` 是 TUI。
  grok: (prompt, model, _sessionKey, ctx) => [
    "-p", prompt,
    // streaming-json：实测 1.0.77（2026-11-17）逐行事件流——
    //   {"type":"thought","data":"The"}    ← 思考增量
    //   {"type":"text","data":"好的"}       ← 正文增量
    //   {"type":"end","sessionId":"…"}      ← 收尾（无 result 全文）
    // 默认 plain 只给最后一坨正文：思考 0 字、正文一次性落地。
    // 注意 partial 只对 streaming-messages-json 生效（实测会告警并忽略），
    // streaming-json 本身已经是增量。
    "--output-format", "streaming-json",
    // 会话续接：`-r/--resume <id>`（2026-11-18 实测 1.0.77：第二轮带上一轮的
    // sessionId 能答出上一轮记住的数字，end 事件回同一个 id）。`-c` 是「本目录
    // 最近一条」，多会话共用一个 cwd 时会串台，不能用。
    ...(ctx?.resumeSessionId ? ["--resume", ctx.resumeSessionId] : []),
    // 模型选择：`-m` 收连字符 id（`quukk-glm-5.2`），由 buildModelArgs 的 grok
    // 分支从 wire 路由转换而来（2026-11 实测 `grok models` 的输出形状）。
    ...buildModelArgs("grok", model),
  ],
  // reasonix：`-p/--print <task>` 官方非交互入口，--output-format text 输出
  // 纯正文（json/stream-json 的事件形状未抓包，先不上解析）。裸 `reasonix`
  // 是 TUI；无参数时它打印 usage help —— 2026-11-10 现场 reasonix/zeroclaw
  // 的「回复」就是这份 help。
  reasonix: (prompt) => [
    "-p", prompt,
    // stream-json：实测 2.58.1（2026-11-17）逐行事件流——
    //   {"kind":"reasoning","text":"用户"}  ← 思考增量
    //   {"kind":"text","text":"好的"}        ← 正文增量
    //   {"kind":"message","text":"好的"}     ← 快照
    //   {"type":"result","result":"好的"}    ← claude 形收尾
    // 旧策略给 --output-format text，正文与思考都只能等最后一坨。
    "--output-format", "stream-json",
  ],
  // zeroclaw（ZeroClaw，Rust）：`agent` 子命令是唯一的对话入口，且**必须**
  // 带 `-a/--agent <alias>`（没有默认 agent，缺别名直接打 usage help 退出）
  // 与 `-m/--message`（单条消息模式，不进交互会话）。输出为纯正文。
  // 设备约定别名固定为 "default"（~/.zeroclaw/config.toml 的 [agents.default]）。
  // 模型选择：`-p <provider> --model <id>` 真机实测生效（2026-11-17，0.8.7）。
  zeroclaw: (prompt, model) => [
    "agent", "-a", "default", "-m", prompt,
    ...buildModelArgs("zeroclaw", model),
  ],
};

// Windows CreateProcess caps the whole command line near 32k chars (and
// .cmd wrappers shrink that further), so very long prompts cannot ride as
// argv — past this cap every agent falls back to stdin mode regardless of
// strategy.
//
// Exported because the html_revise path (im.ts) has to decide between
// inlining the previous page and handing over a file path: it must use
// exactly this threshold, or the prompt it builds still lands on the stdin
// fallback that codex/opencode/hermes reject or hang on.
export const ARGV_PROMPT_MAX_CHARS = 8000;

// Returns the argv for an agent turn; an empty array means stdin mode
// (unknown agent, or a prompt too long for argv).
export function buildAgentArgs(
  name: string,
  prompt: string,
  model?: string,
  sessionKey?: string,
  ctx?: AgentArgvContext,
): string[] {
  const strategy = agentArgvStrategies[name];
  if (!strategy || prompt.length > ARGV_PROMPT_MAX_CHARS) return [];
  return strategy(prompt, model, sessionKey, ctx);
}

// （原 DEFAULT_TIMEOUT_MS = 120s 已删：runAgentTurn 不再对未传 timeoutMs 的
//  轮次兜底任何墙钟 —— 常规对话轮没有总时长上限，见 runAgentTurn 内注释。）
const DEFAULT_MAX_OUTPUT_BYTES = 65_536;
// stream-json（claude/codex/opencode/hermes）的事件流含元数据行与思考流，同回答
// 体积约为纯文本 2-3 倍；opencode 还是「整段 part 全文」重复上报，一次带工具的
// 长回合轻松几十万字节。
//
// ⚠️ 这个上限现在只是**原始缓冲**的上限，不再是「这一轮到此为止」：超出后我们
// 停止攒原始字节，但**继续解析**事件流（正文照样上屏，最终正文由解析累积给出）。
// 过去在超限处直接 return，工具输出一洪峰，后半轮（含最终回答）就整段丢了，
// 前端却拿到一个 completed 终帧 —— 用户看到的就是「话说一半就结束了」。
const STREAM_JSON_MAX_OUTPUT_BYTES = 512 * 1024;
// openclaw 这类「一次性 JSON 信封」必须整份留存才能解析，没有流式正文可退，
// 所以给足额度（以前的 64KB 连一份带思考 payload 的正常回答都装不下）。
const ENVELOPE_MAX_OUTPUT_BYTES = 2 * 1024 * 1024;
// 真止损：读到这个量级说明 agent 在喷日志/输出结果，这一轮不可能再有用，
// 直接掐进程并以 output_truncated 失败收尾（绝不假装答完）。
const HARD_OUTPUT_BYTES = 16 * 1024 * 1024;
// stream-json 轮次**不做字节硬止损**（timeout 才是它的真止损）。
//
// 2026-11-18 现场：pi `--mode json` 的 v3 事件里，每条 message_update 都内嵌
// **全量累计 message 快照**（增量只有 1 个字，快照却随轮次线性长大）——一轮
// 正常的群聊回答 stdout 就有 26MB，轻松越过 16MB 硬止损。进程被掐时多半还在
// 思考阶段、正文增量为零，partialText 便落到「streamedText || stdout」的
// stdout 分支：512KB 原始 JSONL 作为失败帧正文发进群，用户看到的就是
// 「超长 JSON 消息」。而对 stream-json 来说，原始字节本来就只留 512KB（缓冲
// 截断后解析照旧），真正需要防的「喷日志」由 timeout 兜底 —— 字节量在这里
// 不是「这轮没用了」的信号，是协议自身的冗余。
const STREAM_JSON_HARD_OUTPUT_BYTES = Number.POSITIVE_INFINITY;

function isWindowsScript(execPath: string): boolean {
  return process.platform === "win32" && /\.(cmd|bat)$/i.test(execPath);
}

// npm 生成的 .cmd/.bat shim 只是个转发器：openclaw.cmd → node openclaw.mjs，
// opencode.cmd → node_modules/opencode-ai/bin/opencode.exe。
//
// 为什么要穿透它：Node ≥18.20/20.12 拒绝直接 spawn .cmd（CVE-2024-27980），
// 于是命令行必须经 cmd.exe，而 cmd.exe 把命令里的**换行当命令分隔符**，还会
// 解释 & | ^ % 等元字符。2026-10-14 实测（openclaw 的 transcript_events 里存的
// 提示词只剩第一行）后果是：
//   · 多行提示词只到第一行就断 —— 群聊/讨论的 your_turn 因此只带着
//     `[discussion] round=1 speaking_order=1` 这一行进了 agent，用户的问题、
//     角色人设全部丢失，agent 只能回「等待主题发布」；
//   · 断点之后的参数一起丢 —— 包括 --session-key、--model，于是会话隔离失效；
//   · 用户正文里的 & 会被 cmd 当成命令分隔符。
// 所以能解析出真实目标时直接 spawn 它，shell 完全不经手。
export function resolveWindowsShim(
  execPath: string,
): { file: string; prefixArgs: string[] } | null {
  const cached = shimTargetCache.get(execPath);
  if (cached !== undefined) return cached;
  const resolved = parseWindowsShim(execPath);
  shimTargetCache.set(execPath, resolved);
  return resolved;
}

const shimTargetCache = new Map<string, { file: string; prefixArgs: string[] } | null>();

function parseWindowsShim(execPath: string): { file: string; prefixArgs: string[] } | null {
  let text: string;
  try {
    text = readFileSync(execPath, "utf8");
  } catch {
    return null;
  }
  const dir = dirname(execPath);
  // shim 末行一定是 `"<目标>" %*`。取**最后一个**带可执行扩展名的引号路径，
  // 前面探测用的 "%dp0%\node.exe" 与 "%_prog%" 因此不会被误取。
  const matches = [...text.matchAll(/"([^"\r\n]+\.(?:exe|mjs|cjs|js))"/gi)];
  const raw = matches.at(-1)?.[1];
  if (!raw) return null;
  const target = raw.replace(/%~?dp0%?\\?/gi, dir.endsWith("\\") ? dir : `${dir}\\`);
  if (!existsSync(target)) return null;
  if (/\.exe$/i.test(target)) return { file: target, prefixArgs: [] };
  // 脚本目标要用 node 跑：优先 shim 同目录的 node.exe（nvm 的布局），否则交给
  // PATH 上的 node。**不能用 process.execPath** —— 那是本 CLI 自己的 SEA 二进制。
  const nodeExe = join(dir, "node.exe");
  return { file: existsSync(nodeExe) ? nodeExe : "node", prefixArgs: [target] };
}

// 兜底（shim 解析不出来时仍走 cmd.exe）：把参数里的换行抹掉 —— cmd 会把换行
// 当命令分隔符，一条多行提示词只到第一行就断。
function sanitizeForCmdArgs(args: string[]): string[] {
  return args.map((arg) => arg.replace(/\r?\n/g, "⏎"));
}

// Node >= 18.20/20.12 refuses to spawn .cmd/.bat directly (CVE-2024-27980),
// so those go through cmd.exe like a shell would — unless the shim's real
// target can be resolved, which we prefer for the reasons above. Everything
// else spawns directly, POSIX included.
export function buildSpawnInvocation(
  execPath: string,
  args: string[],
): { file: string; args: string[] } {
  if (isWindowsScript(execPath)) {
    const real = resolveWindowsShim(execPath);
    if (real) return { file: real.file, args: [...real.prefixArgs, ...args] };
    return { file: "cmd.exe", args: ["/d", "/s", "/c", execPath, ...sanitizeForCmdArgs(args)] };
  }
  return { file: execPath, args };
}

// On Windows, child.kill() only terminates the immediate wrapper process;
// the agent lives in a descendant. taskkill /T tears down the whole tree.
export function killProcessTree(child: { pid?: number; kill: () => void }): void {
  if (process.platform === "win32" && child.pid !== undefined) {
    try {
      spawn("taskkill", ["/pid", String(child.pid), "/T", "/F"], { windowsHide: true });
      return;
    } catch {
      // fall through to child.kill()
    }
  }
  child.kill();
}

/** 等 serve 优雅退出的宽限（毫秒）。 */
const SERVE_EXIT_GRACE_MS = 1_500;
/** SIGKILL 之后再等它落地的窗口（毫秒）。 */
const SERVE_EXIT_KILL_WAIT_MS = 1_000;

/**
 * 结束一轮 `opencode serve`，并**等到它真的退出**再返回。
 *
 * 只 `kill` 不等它的后果（2026-11-26 线上现场，可复现）：
 *   - 同一个主持节点、同一个议题，第一批 31.5s 正常给出 3 个角色；
 *   - 紧接着（隔 8s）发第二批，设备端 `agent turn timeout after 57000ms`，
 *     deviceMs 57347 与窗口一模一样 —— 整个回合**一个事件都没吐**；
 *   - 用户换任何模型都一样，因为慢的根本不是模型。
 *
 * serve 是「每轮一个新进程」，但它和下一轮共用同一个 opencode 数据目录
 * （`~/.local/share/opencode`）。SIGTERM 之后 serve 的优雅退出会等手上的连接
 * drain，进程可能还在；下一轮的 serve 这时已经起来，两边抢同一份数据目录的锁，
 * 新进程从建会话开始就卡住，直到设备端自己的回合超时。间隔越短越容易撞上
 * （现场：隔 8s 必失败，隔 40s 常成功）。
 *
 * 所以这里不发完 SIGTERM 就返回：先给 grace 让它优雅收尾，超时立刻 SIGKILL，
 * 再等它真正落地。宁可多花一两秒，也不能把上一轮的残骸留给下一轮。
 */
export async function stopServeProcess(
  child: ChildProcess,
  graceMs: number = SERVE_EXIT_GRACE_MS,
): Promise<void> {
  if (hasExited(child)) return;
  killProcessTree(child);
  if (hasExited(child)) return;
  await waitForChildExit(child, graceMs);
  if (hasExited(child)) return;
  try {
    child.kill("SIGKILL");
  } catch {
    // 已经退出了（ESRCH），没什么可做的。
  }
  await waitForChildExit(child, SERVE_EXIT_KILL_WAIT_MS);
}

function hasExited(child: ChildProcess): boolean {
  return child.exitCode !== null || child.signalCode !== null;
}

/** 等子进程 exit 事件，最多 `timeoutMs`；已退出则立即返回。 */
function waitForChildExit(child: ChildProcess, timeoutMs: number): Promise<void> {
  if (hasExited(child)) return Promise.resolve();
  return new Promise<void>((resolve) => {
    const done = (): void => {
      clearTimeout(timer);
      child.off("exit", done);
      resolve();
    };
    const timer = setTimeout(done, timeoutMs);
    child.once("exit", done);
  });
}

// Drops trailing incomplete UTF-8 sequences (lead byte without its
// continuation bytes) so a byte-cap cut never decodes to U+FFFD. Exported
// for direct unit testing (pure function).
export function trimIncompleteUtf8Tail(buf: Buffer): Buffer {
  // Scan back over trailing continuation bytes (max 3) to find the last
  // sequence's lead byte; cut before that lead if the sequence is
  // incomplete within the buffer.
  const end = buf.length;
  for (let i = 1; i <= Math.min(4, end); i++) {
    const byte = buf[end - i];
    if ((byte & 0x80) === 0) {
      // ASCII: the sequence before it is complete; nothing to trim.
      return buf;
    }
    if ((byte & 0xe0) === 0xc0 || (byte & 0xf0) === 0xe0 || (byte & 0xf8) === 0xf0) {
      // Lead byte i-1 bytes from the end; incomplete → cut before the lead.
      const need = utf8SequenceLength(byte);
      return i < need ? buf.subarray(0, end - i) : buf;
    }
    // Continuation byte (0b10xxxxxx): keep walking back.
  }
  // Walked past 4 bytes with no lead byte: not valid UTF-8; drop the
  // trailing continuation run.
  return buf.subarray(0, Math.max(0, end - 4));
}

function utf8SequenceLength(lead: number): number {
  if ((lead & 0xe0) === 0xc0) return 2;
  if ((lead & 0xf0) === 0xe0) return 3;
  if ((lead & 0xf8) === 0xf0) return 4;
  return 1;
}

// --- openclaw output extraction -------------------------------------------
// `openclaw agent --local` without --json interleaves ANSI-colored log
// lines ([model-fetch] start …, [agent] run … ended with stopReason=stop)
// with the answer on stdout. With --json (preferred) it emits one clean
// envelope instead. These helpers turn either shape into the plain reply.

// ANSI CSI/SGR escape sequences (colors, cursor moves) — openclaw colors
// its log lines even when piped.
// eslint-disable-next-line no-control-regex -- 这里匹配的就是 ESC/BEL 控制符本身
const ANSI_ESCAPE_RE = /\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))/g;

export function stripAnsiCodes(text: string): string {
  return text.replace(ANSI_ESCAPE_RE, "");
}

/**
 * codearts（`codearts run <msg>`，默认 --format default）的正文清理。
 *
 * 它把回答排版成「`| ` + 内容」的块，并且带 SGR 颜色（`\x1b[90m|\x1b[39m`）——
 * 原样转发给用户就是一堆转义符加竖线。这里只做两件事：剥 ANSI、去掉行首的
 * `| `/`• ` 项目符号装饰，其余（换行、链接）保持不动。
 */
export function normalizeCodeartsOutput(raw: string): string {
  const lines = stripAnsiCodes(raw).split("\n").map((line) => line.replace(/^\s*\|\s?/, ""));
  while (lines.length > 0 && lines[0].trim() === "") lines.shift();
  while (lines.length > 0 && lines[lines.length - 1].trim() === "") lines.pop();
  return lines.join("\n");
}

// Log lines look like `[model-fetch] start …` / `[agents/agent-command] …`
// — a leading bracket tag of word chars, dashes and slashes, NOT followed
// by `(` (markdown links `[label](url)` must survive).
const OPENCLAW_LOG_LINE_RE = /^\[[A-Za-z0-9_\-/]+\](?!\()/;

export function normalizeOpenclawOutput(raw: string): string {
  const lines = stripAnsiCodes(raw).split("\n");
  const kept = lines.filter((line) => !OPENCLAW_LOG_LINE_RE.test(line.trimStart()));
  return kept.join("\n").replace(/\n{3,}/g, "\n\n").trim();
}

// Parses the `openclaw agent --json` result envelope. Returns the reply
// text, or undefined when the output is not a recognizable envelope.
export function parseOpenclawJsonOutput(raw: string): string | undefined {
  const text = stripAnsiCodes(raw).trim();
  if (!text.startsWith("{")) return undefined;
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    return undefined;
  }
  if (typeof parsed !== "object" || parsed === null) return undefined;
  const envelope = parsed as {
    payloads?: unknown;
    meta?: { finalAssistantVisibleText?: unknown } | null;
  };
  if (Array.isArray(envelope.payloads)) {
    const texts = envelope.payloads
      // 思考（isReasoning）与错误（isError）payload 不是正文：混进气泡就是
      // 把模型的内心独白当成回答。它们走 extractOpenclawEnvelopeDetails。
      .filter((p) => !(typeof p === "object" && p !== null
        && ((p as { isReasoning?: unknown }).isReasoning === true
          || (p as { isError?: unknown }).isError === true)))
      .map((p) => (typeof p === "object" && p !== null ? (p as { text?: unknown }).text : undefined))
      .filter((t): t is string => typeof t === "string" && t.length > 0);
    if (texts.length > 0) return texts.join("\n");
  }
  const visible = envelope.meta?.finalAssistantVisibleText;
  if (typeof visible === "string" && visible.length > 0) return visible;
  return undefined;
}

/**
 * openclaw 信封里的「这一轮到底有没有正常收尾」。
 *
 * 只看信封自己给出的权威字段，不做文案猜测：
 *   - meta.aborted === true            → 运行时把这轮掐了；
 *   - completion.finishReason（缺省取 stopReason）为 length / max_tokens /
 *     content_filter / error / tool_error → 回答被截断或被上游判废。
 * 这两种情况下正文通常只剩「我这就去查…：」这半句，绝不能当完整回答上屏。
 */
export interface OpenclawTurnHealth {
  incomplete: boolean;
  detail?: string;
}

const INCOMPLETE_FINISH_REASONS: ReadonlySet<string> = new Set([
  "length", "max_tokens", "max_output_tokens", "content_filter", "error", "tool_error",
]);

export function openclawTurnHealth(raw: string): OpenclawTurnHealth {
  const text = stripAnsiCodes(raw).trim();
  if (!text.startsWith("{")) return { incomplete: false };
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    return { incomplete: false };
  }
  if (typeof parsed !== "object" || parsed === null) return { incomplete: false };
  const meta = (parsed as { meta?: unknown }).meta;
  if (typeof meta !== "object" || meta === null) return { incomplete: false };
  const m = meta as {
    aborted?: unknown;
    stopReason?: unknown;
    completion?: { stopReason?: unknown; finishReason?: unknown } | null;
  };
  if (m.aborted === true) return { incomplete: true, detail: "aborted" };
  const finish = m.completion?.finishReason
    ?? m.completion?.stopReason
    ?? m.stopReason;
  if (typeof finish === "string" && INCOMPLETE_FINISH_REASONS.has(finish.trim().toLowerCase())) {
    return { incomplete: true, detail: `finishReason=${finish}` };
  }
  return { incomplete: false };
}

// Extracts the clean reply from an openclaw agent turn: the --json
// envelope when present, otherwise the ANSI/log-stripped plain stdout.
// Falls back to the raw trimmed text when both extractions come up empty
// so a turn never yields a blank reply.
export function extractOpenclawReply(raw: string): string {  const fromJson = parseOpenclawJsonOutput(raw);
  if (fromJson !== undefined && fromJson.trim().length > 0) return fromJson.trim();
  const normalized = normalizeOpenclawOutput(raw);
  if (normalized.length > 0) return normalized;
  return raw.trim();
}

// 有些 agent 的 stdout 是「一次性 JSON 信封」，而不是逐段正文：openclaw 的
// `agent --local --json` 把输入提示词、最终回复、执行 trace 打包成一个 JSON
// 一次吐出。这类 agent 绝不能参与增量回调 —— 原始增量是整份信封（含提示词
// 全文），web 的打字气泡里会出现一整坨 JSON；而终帧与兜底广播走的是
// extractOpenclawReply 提取后的正文，两者内容不等，web 按内容相等去重的
// streamEchoIndex（ai-message-lifecycle.ts）就失效，聊天里于是出现一对
// 「内容重复」的气泡（一条 JSON、一条正文）。
// 它们只发「处理中 → 完成」两端：终帧本身携带完整正文，气泡照样填满。
export function emitsJsonEnvelope(agentName: string | undefined): boolean {
  return agentName === "openclaw" || agentName === "qwenpaw";
}

// qwenpaw `task -i` 的 stdout 是「INFO 日志行 + 末尾一个 JSON 信封」，信封形如
// {"status":"success","elapsed_seconds":2.31,"response":"\n\nOK","usage":{}}。
// 提取策略：从最后一个「行首 {」起整段尝试 JSON.parse（qwenpaw 用 indent=2
// 打印信封，第一行必然是单独的 "{"），成功且带 response 字符串字段即正文；
// 失败（日志混进花括号、或 status 非 success 的错误信封）时退回原文去掉
// INFO 日志行 —— 绝不让这一轮变成空白回复。
export function extractQwenpawReply(raw: string): string {
  const start = raw.lastIndexOf("\n{");
  const candidate = start >= 0 ? raw.slice(start + 1) : raw.trim();
  if (candidate.startsWith("{")) {
    try {
      const parsed = JSON.parse(candidate) as { status?: unknown; response?: unknown; error?: unknown };
      if (typeof parsed.response === "string") {
        const reply = parsed.response.trim();
        if (reply.length > 0) return reply;
      }
      if (parsed.status === "error" && typeof parsed.error === "string") {
        return `qwenpaw task failed: ${parsed.error}`;
      }
    } catch {
      // 不是完整 JSON（信封后面可能还有日志）——落到底部按原文清理。
    }
  }
  // 兜底：去掉 qwenpaw 的 INFO/WARNING 日志行后返回剩余正文。
  const cleaned = raw
    .split("\n")
    .filter((line) => !/^(INFO|WARNING|DEBUG|ERROR) /i.test(line.trim()))
    .join("\n")
    .trim();
  return cleaned || raw.trim();
}

/**
 * openclaw 的 `agent --local --json` 信封里，除了最终正文还带着本条回复的
 * payloads（isReasoning 的那些就是模型的思考）与 toolSummary（工具调用汇总）。
 *
 * 信封是**一次性**的，所以这里拿到的思考不是逐字流，而是在一轮结束时整段补上
 * —— 群聊/讨论组里 openclaw 节点因此至少能展开「它想了什么、调了什么工具」，
 * 而不是只有一个光秃秃的结论。字段缺失时一律返回空对象（老版本信封）。
 */
export interface OpenclawEnvelopeDetails {
  reasoning?: string;
  tools?: { name: string; calls: number; failures: number }[];
}

export function extractOpenclawEnvelopeDetails(raw: string): OpenclawEnvelopeDetails {
  const text = stripAnsiCodes(raw).trim();
  if (!text.startsWith("{")) return {};
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    return {};
  }
  if (typeof parsed !== "object" || parsed === null) return {};
  const envelope = parsed as {
    payloads?: unknown;
    toolSummary?: unknown;
  };
  const details: OpenclawEnvelopeDetails = {};
  if (Array.isArray(envelope.payloads)) {
    const reasoning = envelope.payloads
      .map((payload) => (typeof payload === "object" && payload !== null
        ? payload as { isReasoning?: unknown; text?: unknown } : undefined))
      .filter((payload): payload is { isReasoning?: unknown; text?: unknown } =>
        payload?.isReasoning === true && typeof payload.text === "string")
      .map((payload) => (payload.text as string).trim())
      .filter((chunk) => chunk.length > 0);
    if (reasoning.length > 0) details.reasoning = reasoning.join("\n\n");
  }
  const summary = envelope.toolSummary;
  if (summary && typeof summary === "object" && !Array.isArray(summary)) {
    const rec = summary as { tools?: unknown; calls?: unknown; failures?: unknown };
    const names = Array.isArray(rec.tools)
      ? rec.tools.filter((name): name is string => typeof name === "string" && name.trim().length > 0)
      : [];
    const totalCalls = typeof rec.calls === "number" && rec.calls > 0 ? rec.calls : names.length;
    const failures = typeof rec.failures === "number" && rec.failures > 0 ? rec.failures : 0;
    if (names.length > 0) {
      // 信封只给「工具名 + 总次数」，没有逐次调用 → 每种工具一条汇总步骤，
      // 次数作为摘要。宁可粒度粗一点也不编造不存在的调用顺序；多种工具时
      // 总次数无法摊到具体某个工具上，就按 1 次展示、丢失败计数。
      const single = names.length === 1;
      details.tools = names.map((name) => ({
        name,
        calls: single ? totalCalls : 1,
        failures: single ? failures : 0,
      }));
    }
  }
  return details;
}

export async function discoverAgents(opts: { extraPath?: string }): Promise<AgentInfo[]> {
  // When extraPath is provided (even empty) we scan ONLY there (tests and
  // explicit overrides must not pick up a real claude on the dev machine);
  // when absent we scan the real PATH.
  let dirs = opts.extraPath !== undefined
    ? opts.extraPath.split(delimiter).filter(Boolean)
    : (process.env.PATH ?? "").split(delimiter).filter(Boolean);
  // 真实 PATH 扫描时附加 Windows 候选目录（win-dirs.ts）：计划任务拉起的
  // supervisor 进程 PATH 可能残缺（%NVM_HOME% 字面量未展开 / 缺用户 PATH），
  // 不补的话 opencode 2.x（~/.opencode/bin）这类用户级安装整个探不到。
  // ops.ts 的探测路径已自带候选，这里去重即可。
  if (opts.extraPath === undefined && process.platform === "win32") {
    for (const dir of windowsCandidateDirs()) {
      if (!dirs.includes(dir)) dirs = [...dirs, dir];
    }
  }

  const found: AgentInfo[] = [];
  for (const name of KNOWN_AGENT_CLIS) {
    for (const dir of dirs) {
      const candidates = process.platform === "win32"
        ? [join(dir, `${name}.exe`), join(dir, `${name}.cmd`), join(dir, `${name}.bat`)]
        : [join(dir, name)];
      for (const candidate of candidates) {
        try {
          await access(candidate, constants.X_OK);
          found.push({ name, path: candidate });
          break;
        } catch {
          // keep scanning
        }
      }
      if (found.some((f) => f.name === name)) break;
    }
  }
  return found;
}

export interface RunAgentCommandOpts {
  execPath: string;
  argv: string[];
  timeoutMs?: number;
  maxOutputBytes?: number;
  cwd?: string;
  /**
   * 「输出够了就收工」判据（可选）。每收到一段 stdout 就用**累计输出**调一次，
   * 返回 true 即立刻 resolve 并杀掉子进程。
   *
   * 为什么必须有：有的列举命令打完帧**不会自己退出** —— 2026-11 实测
   * `dsh --profile multica --list-models` 输出一行完整的 `{"v":1,"type":"models",…}`
   * 后进程一直挂着，只能等到我们自己的超时（exit 124），结果是拿着超时当失败、
   * 目录永远为空。等 EOF 的实现（照 Go 的 scanner 写法）在设备端是错的。
   */
  stopWhen?: OutputStopPredicate;
  /**
   * 子进程环境。目录发现要复刻官方 launcher 注入的环境（codearts 尤其如此），
   * 不能只继承设备进程自己的 —— Go exe 的 buildCodeArtsEnv 也是这么做的。
   */
  env?: NodeJS.ProcessEnv;
}

/** `stopWhen` 判据：入参是迄今为止累计的 stdout。 */
export type OutputStopPredicate = (partialStdout: string) => boolean;

const DEFAULT_COMMAND_TIMEOUT_MS = 30_000;
const DEFAULT_COMMAND_MAX_OUTPUT_BYTES = 256 * 1024;

// Runs a short, non-interactive agent subcommand (e.g. `opencode models`) and
// returns stdout. Shares runAgentTurn's spawn/argv handling but sends no stdin
// and never applies the prompt-argv strategy.
export function runAgentCommand(opts: RunAgentCommandOpts): Promise<string> {
  const timeoutMs = opts.timeoutMs ?? DEFAULT_COMMAND_TIMEOUT_MS;
  const maxBytes = opts.maxOutputBytes ?? DEFAULT_COMMAND_MAX_OUTPUT_BYTES;

  return new Promise<string>((resolve, reject) => {
    const { file, args } = buildSpawnInvocation(opts.execPath, opts.argv);
    const child = spawn(file, args, {
      stdio: ["ignore", "pipe", "pipe"],
      windowsHide: true,
      cwd: opts.cwd,
      ...(opts.env ? { env: opts.env } : {}),
    });

    const chunks: Buffer[] = [];
    let totalBytes = 0;
    let stderr = "";
    // stderr 的完整累积（独立于下面 2000 字符的环形缓冲）：stderr 兜底解析时
    // 要拿到完整输出，不能被「只留末尾 2000 字符」的日志缓冲截头。
    const stderrChunks: Buffer[] = [];
    let stderrBytes = 0;
    let settled = false;

    const settle = (fn: () => void) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      fn();
    };

    const timer = setTimeout(() => {
      settle(() => {
        killProcessTree(child);
        reject(new Error(`agent command timeout after ${timeoutMs}ms`));
      });
    }, timeoutMs);

    child.stdout.on("data", (buf: Buffer) => {
      if (settled || totalBytes >= maxBytes) return;
      const room = maxBytes - totalBytes;
      const slice = buf.length > room ? trimIncompleteUtf8Tail(buf.subarray(0, room)) : buf;
      chunks.push(slice);
      totalBytes += slice.length;
      // 早退：命中判据就拿着已有输出收工，并杀掉这个不肯自己退出的子进程
      // （dsh 的 --list-models 就是这种）。
      const snapshot = Buffer.concat(chunks).toString("utf8");
      if (opts.stopWhen && opts.stopWhen(snapshot)) {
        settle(() => {
          killProcessTree(child);
          resolve(snapshot);
        });
      }
    });
    child.stderr.on("data", (buf: Buffer) => {
      stderr = (stderr + buf.toString("utf8")).slice(-2000);
      if (stderrBytes < maxBytes) {
        const room = maxBytes - stderrBytes;
        stderrChunks.push(buf.length > room ? buf.subarray(0, room) : buf);
        stderrBytes += Math.min(buf.length, room);
      }
    });
    child.on("error", (err) => {
      settle(() => reject(err));
    });
    child.on("close", (code) => {
      settle(() => {
        const stdout = Buffer.concat(chunks).toString("utf8");
        if (code === 0) {
          // stderr 兜底：有的列举命令把人类可读结果打到 stderr 而不是 stdout
          // （2026-11-16 实测 pi 0.73.1 的 `--list-models` 表格整个走 stderr，
          // exit 0，stdout 恒为空 —— 设备端目录于是永远 0 provider）。成功退出
          // 且 stdout 为空时退回 stderr，让解析器仍能拿到内容；同样截到
          // maxBytes，防一条超长错误日志把目录撑爆。
          if (stdout.trim() === "" && stderrChunks.length > 0) {
            resolve(Buffer.concat(stderrChunks).toString("utf8"));
            return;
          }
          resolve(stdout);
        } else {
          reject(new Error(`agent command exited with code ${code}: ${stderr}`));
        }
      });
    });
  });
}

// --- stream-json / JSONL 解析（claude & codex 思考流数据源）----------------
// 各 agent 都以「每行一个 JSON 事件」输出，思考流与正文分道。解析器是
// 纯函数：一行进，{reasoning?, text?, result?} 出。非 JSON 行（codex 的
// WARNING: / rmcp ERROR 行）返回 null 丢弃。
//
// claude stream-json（--output-format stream-json --verbose）：
//   {"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"…"}}}
//   {"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"…"}}}
//   {"type":"assistant","message":{"content":[{"type":"text","text":"全文"}]}}
//   {"type":"result","result":"全文"}
//
// codex exec --json（0.144 实测）：
//   {"type":"item.completed","item":{"type":"reasoning","text":"…"}}
//   {"type":"item.completed","item":{"type":"agent_message","text":"…"}}
//   {"type":"item.started","item":{"type":"agent_message"}}
//   {"type":"turn.completed","usage":{…}}
//
// opencode run --format json --thinking（1.19 实测）：
//   {"type":"step_start","part":{"type":"step-start"}}
//   {"type":"reasoning","part":{"id":"prt_…","type":"reasoning","text":"…"}}
//   {"type":"tool_use","part":{"type":"tool","tool":"bash","callID":"call_…","state":{…}}}
//   {"type":"text","part":{"id":"prt_…","type":"text","text":"…"}}
//   {"type":"step_finish","part":{"type":"step-finish","reason":"stop"}}
// 与 claude/codex 的关键差异：它上报的是**整段 part 的全文**（同一 part 可能被
// 反复上报），不是增量。所以解析结果带 replace/partId，由调用方按 part 去重后
// 只发新增后缀，否则正文会成倍重复。
// qwen（Qwen Code 0.25.3，本机 + quukk 网关 glm-5.2 实测 2026-11-04）：
//   {"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"…"}}}
//   {"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"…"}}}
//   {"type":"assistant","message":{"content":[{"type":"thinking",…},{"type":"text",…}]}}
//   {"type":"result","result":"全文"}
// 事件形状与 claude 完全同构（gemini-cli 分支移植了同一套 content_block 协议），
// 由上面的 claude 分支直接消化。噪声事件（system/goal_state/message_stop 等）
// 返回 null 丢弃，与 codex 的 WARNING 行同一待遇。
//
// cursor-agent（官方 stream-json，仓内真实抓包
// testdata/cursor-agent-2026.07.20-stream-json.jsonl:3-7,13-21，字段零猜测）：
//   {"type":"thinking","subtype":"delta","text":"…"}      ← 思考流（顶层事件）
//   {"type":"thinking","subtype":"completed"}             ← 块收尾（无正文）
//   {"type":"assistant","message":{"content":[{"type":"text","text":"…"}]}}
//   {"type":"result","result":"全文"}
// 思考是**顶层**事件（不是 claude 的 content_block_delta 内嵌），subtype
// 只有 delta 带 text；completed 与未知 subtype 一律丢弃（上游 cursor.go:186-203
// 的 MUL-5231 教训同款：未知 subtype 静默吞掉是事故模式）。assistant 事件与
// claude 分支同形，直接复用。
//
// codebuddy（Claude Code fork，上游 codebuddy.go:38-44 argv、:414-417 思考块）：
// 与 claude 完全同形的 stream_event / assistant / result 事件，claude 分支直接
// 消化，无需专属映射。
//
// pi / omp（pi 协议家族，上游 pi.go:545-559、piStreamEvent pi.go:826-854）：
//   {"type":"agent_start"}                                ← 噪声，丢弃
//   {"type":"turn_start"}                                 ← 噪声，丢弃
//   {"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"…"}}
//   {"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"…"}}
//   {"type":"tool_execution_start","toolCallId":…,"toolName":…}   ← activity
//   {"type":"tool_execution_end",…}                       ← activity
//   {"type":"turn_end","message":{…}}                     ← 噪声（usage 在上游消费）
// thinking_delta / text_delta 的增量在 delta 字段（claude 是 thinking/text 字段）。
//
// kimi（官方文档 moonshotai.github.io/kimi-code：stream-json 模式「thinking
// 内容不会写入 JSONL」）：只有正文事件。stream-json 的正文事件形状与 claude
// 同构（Kimi Code 是 Claude Code 协议族的实现），text_delta 走 claude 分支；
// result 权威全文同款。思考通道在 kimi 上预期为空——如实降级，不虚构。
//
// traecli（`exec <prompt> --json` 一次性 JSONL；⚠️ thought 字段待装机实测）：
// 事件自述形状参考上游 ACP 测试桩（traecli_test.go:55，真实 v0.120.42 抓包格式
// 的 `agent_thought_chunk`）；exec JSONL 按宽松匹配：thinking / thought /
// reasoning 任一增增量字段都当思考。置信度中。
//
// qodercli / qoderclicn（`-p --output-format stream-json`；⚠️ thought 字段待
// 装机实测，官方自述可 observe reasoning）：system/init → assistant → result
// 的 claude 同形骨架走 claude 分支；宽松匹配兜思考。置信度中。
//
// dsh（版本化 stdio JSONL，DshProtocolVersion=1，上游 dsh.go:77-104 帧结构、
// :394-396 thinking 帧）：
//   {"v":1,"type":"ready","runtime":"dsh"}                ← 噪声，丢弃
//   {"v":1,"type":"session","session_id":…}               ← 噪声，丢弃
//   {"v":1,"type":"thinking","content":"…"}               ← 思考流（原生帧）
//   {"v":1,"type":"text","content":"…"}                   ← 正文流（增量）
//   {"v":1,"type":"tool_call","call_id":…,"name":…}       ← activity
//   {"v":1,"type":"tool_result","call_id":…,"output":…}   ← activity
//   {"v":1,"type":"result","output":"全文","status":…}    ← 权威全文在 output
//
// agy（Antigravity 1.1.8+ stream-json；⚠️ thought 字段需实测，宽松匹配）：
//   {"event":"init","conversation_id":…,"init":{"model":…}}        ← 噪声
//   {"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"…"}}
//   {"event":"step_update","step_update":{…,"thought_delta"/"thinking_delta"/"reasoning_delta":"…"}}
//   {"event":"result","result":{"response":"全文","status":"SUCCESS"}}
// 正文在 step_update.text_delta（上游 antigravity.go:393-396 同款消费），
// 末尾 result.response 是权威全文（antigravity.go:412）。思考字段名未实测，
// thinking_delta / thought_delta / reasoning_delta 任一命中都当思考（置信度中）。
export interface StreamJsonDelta {
  reasoning?: string;
  text?: string;
  /** 整段全文语义下，这条内容属于哪个 part（opencode 用；其余 agent 不带）。 */
  partId?: string;
  /** true = 本次给出的是该 part 的完整文本，调用方需自行换算增量。 */
  replace?: boolean;
  /**
   * 运行时自己判定「这一轮失败了」时给出的原因原文（claude 形 result 帧的
   * `is_error:true` + `result`）。**不能当正文**：那段文字是 `API Error: 503 …`，
   * 发上屏等于把上游报错当成模型的回答（用户会以为 agent 就这么答的）。
   * 调用方收到它只记账、不推正文，收尾时据此判失败。
   */
  errorText?: string;
}

/**
 * 判断一行 stream-json 是否为「整轮正文快照」而非增量：claude 形 result /
 * assistant 汇总消息 / dsh 的 result 帧。消费端（runAgentTurn）据此与已流出
 * 的 delta 正文做前缀换算——claude/qwen/codebuddy 的 delta 流已逐字上屏，
 * 快照再整段发会让过程气泡正文翻倍；cursor-agent / traecli 没有 text delta，
 * 快照就是正文上屏的来源，换算逻辑对它们天然放行（streamedText 对不上时
 * 整段发）。
 */
export function isTextSnapshotLine(line: string): boolean {
  const trimmed = line.trim();
  if (!trimmed.startsWith("{")) return false;
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    return false;
  }
  if (typeof parsed !== "object" || parsed === null) return false;
  const event = parsed as Record<string, unknown>;
  if (event.v === DSH_PROTOCOL_VERSION) return event.type === "result";
  if (event.type === "result" && typeof event.result === "string") return true;
  // mcode：exec.completed.result.output 是整轮权威全文（增量已逐条上屏）
  if (event.type === "exec.completed") return true;
  if (event.type === "assistant") {
    const content = (event.message as Record<string, unknown> | undefined)?.content;
    return Array.isArray(content);
  }
  return false;
}

/**
 * 从一行 stream-json 里取出 agent 的**原生会话 id**（会话续接用，见
 * agent-sessions.ts）。
 *
 * 各家字段名不同，但都稳定：
 *   · claude / qwen / codebuddy / hermes：`{"type":"system","subtype":"init",
 *     "session_id":"…"}`；末尾 result 事件带同一个值；
 *   · opencode：`sessionID`（`--format json` 的 step / part 事件）；
 *   · grok：`{"type":"end","sessionId":"…"}`（streaming-json 的收尾帧，camelCase
 *     的 sessionId —— 少写一个大小写就永远是 null，续接静默失效）；
 *   · kimi：`{"role":"meta","type":"session.resume_hint","session_id":"session_…"}`；
 *   · codex：`{"type":"thread.started","thread_id":"…"}`（本轮不启用续接，
 *     但 id 照收，打开时不用再改解析）。
 *
 * 取不到或形状不合法一律返回 null：会话续接是增强，绝不能因为它影响正文解析。
 */
export function extractSessionId(line: string): string | null {
  if (!line.includes("session") && !line.includes("thread")) return null;
  const trimmed = line.trim();
  if (!trimmed.startsWith("{")) return null;
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    return null;
  }
  if (typeof parsed !== "object" || parsed === null) return null;
  const event = parsed as Record<string, unknown>;
  for (const key of ["session_id", "sessionID", "sessionId", "thread_id", "threadId"]) {
    const value = event[key];
    if (isSessionId(value)) return value;
  }
  return null;
}

/**
 * pi/omp 的整条 assistant message → 纯正文（thinking 块不算正文）。
 *
 * pi 0.73 的 `--mode json` 在 turn_end / message_end / agent_end 里给的是**整条
 * message**（content 是 thinking/text/tool_use 块数组），不是增量。正文只能从
 * text 块拼——把 thinking 混进去等于把模型的草稿当回答。
 */
function piMessageText(message: unknown): string {
  if (typeof message !== "object" || message === null) return "";
  const msg = message as Record<string, unknown>;
  if (msg.role !== "assistant") return "";
  const content = msg.content;
  if (!Array.isArray(content)) return "";
  return content
    .map((block) => (typeof block === "object" && block !== null
      ? (block as Record<string, unknown>) : undefined))
    .filter((block): block is Record<string, unknown> =>
      block?.type === "text" && typeof block.text === "string")
    .map((block) => block.text as string)
    .join("");
}

/**
 * pi/omp 的「这一轮运行时自己说挂了」→ errorText 帧。
 *
 * 只认 stopReason:"error"：stopReason 缺省（undefined/stop）不算失败——正常
 * 收尾的 message 也走同一个事件，误判会让每一轮都变成失败。
 */
function piFailureOf(message: unknown): StreamJsonDelta | null {
  if (typeof message !== "object" || message === null) return null;
  const msg = message as Record<string, unknown>;
  if (msg.stopReason !== "error") return null;
  const reason = typeof msg.errorMessage === "string" ? msg.errorMessage.trim() : "";
  return reason ? { errorText: reason } : null;
}

/**
 * stdout 是不是「事件流」而不是「正文」：首个非空行是带 type 字段的 JSON 对象
 * 就是。用于收尾兜底 —— 事件流整段上屏比没有正文更糟（用户看到一串
 * message_start/agent_end），而纯文本输出（老 agent、stdin 回显）仍要照旧透传。
 */
function looksLikeEventStream(raw: string): boolean {
  for (const line of raw.split("\n")) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    if (!trimmed.startsWith("{")) return false;
    try {
      const parsed: unknown = JSON.parse(trimmed);
      return typeof parsed === "object" && parsed !== null
        && typeof (parsed as Record<string, unknown>).type === "string";
    } catch {
      return false;
    }
  }
  return false;
}

/**
 * 硬止损（output_truncated）的 partialText：优先带「已解析出的正文增量」。
 *
 * 增量为空时，事件流型的 stdout **绝不能**当正文兜底——那是协议残骸不是回答
 * （2026-11-18 现场：512KB 原始 JSONL 被发进群，用户看到超长 JSON 消息）。
 * 纯文本 stdout（agent 没走事件流、直接打印的半截回答）仍照旧透传。
 */
export function hardStopPartialText(
  streamedText: string,
  stdout: string,
  streamJsonMode: boolean,
): string {
  const trimmed = streamedText.trim();
  if (trimmed) return trimmed;
  return streamJsonMode && looksLikeEventStream(stdout) ? "" : stdout;
}

export function parseStreamJsonLine(line: string): StreamJsonDelta | null {
  const trimmed = line.trim();
  if (!trimmed.startsWith("{")) return null;
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    return null;
  }
  if (typeof parsed !== "object" || parsed === null) return null;
  const event = parsed as Record<string, unknown>;

  // --- claude（含 codebuddy / qwen 的同构事件）---
  if (event.type === "stream_event") {
    const inner = event.event as Record<string, unknown> | undefined;
    const delta = inner?.delta as Record<string, unknown> | undefined;
    if (!delta) return null;
    if (delta.type === "thinking_delta" && typeof delta.thinking === "string") {
      return { reasoning: delta.thinking };
    }
    if (delta.type === "text_delta" && typeof delta.text === "string") {
      return { text: delta.text };
    }
    return null;
  }

  // --- cursor-agent：顶层 thinking 事件（subtype=delta 才带 text）---
  // 真实抓包 testdata/cursor-agent-2026.07.20-stream-json.jsonl:3-7,13-21：
  // {"type":"thinking","subtype":"delta","text":"…"} / {"type":"thinking",
  // "subtype":"completed"}（无 text）。completed 与未知 subtype 一律丢弃
  // ——上游 cursor.go:194-203（MUL-5231）的结论：未知 subtype 静默折叠进
  // 思考正是那场事故的根源。
  if (event.type === "thinking" && event.subtype === "delta") {
    return typeof event.text === "string" ? { reasoning: event.text } : null;
  }

  // --- kimi：role 判型（kimi stream-json 的事件不带 type 字段）---
  // 实测（2026-11-10，kimi 2.5.2 -p --output-format stream-json）：
  //   {"role":"meta","type":"system.version",…}            ← 噪声，丢弃
  //   {"role":"assistant","content":"OK"}                  ← 正文（权威全文）
  //   {"role":"meta","type":"session.resume_hint",…}       ← 噪声，丢弃
  // content 实测为字符串；兼容块数组（同 claude 形）以防版本差异。
  // kimi 没有独立的 result 帧 —— assistant 消息即本轮回答。工具轮次可能出多
  // 条 assistant 消息，此处按增量拼接（与 claude delta 同语义）。
  if (event.role === "assistant") {
    if (typeof event.content === "string" && event.content) {
      return { text: event.content };
    }
    if (Array.isArray(event.content)) {
      const parts = event.content
        .filter((block): block is Record<string, unknown> =>
          typeof block === "object" && block !== null
          && (block as Record<string, unknown>).type === "text")
        .map((block) => (block as { text?: unknown }).text)
        .filter((t): t is string => typeof t === "string" && t.length > 0);
      if (parts.length > 0) return { text: parts.join("") };
    }
    return null;
  }

  // --- claude 同形的 result / assistant 快照（cursor-agent / traecli / qoder）---
  // result 是**权威全文**（整轮正文）。cursor-agent / traecli 家族没有 text
  // delta 流，这是正文上屏的来源之一；claude/qwen/codebuddy 的 delta 已逐字
  // 上屏，重复由消费端的快照换算吸收（isTextSnapshotLine 判定，见消费端）。
  // 运行时自报失败：claude 的 result 帧在 `is_error:true` 时，`result` 里放的是
  // 上游错误原文（`API Error: 503 分组 default 下模型 X 无可用渠道`）。它**不是**
  // 回答，必须走失败通道 —— 否则进程退出码为 0 时这行会当成正文发给用户。
  if (event.type === "result" && event.is_error === true) {
    const reason = typeof event.result === "string" ? event.result
      : typeof event.error === "string" ? event.error
      : "";
    return { errorText: reason || `agent reported an error (${String(event.subtype ?? "unknown subtype")})` };
  }
  if (event.type === "result" && typeof event.result === "string" && event.result) {
    return { text: event.result };
  }
  if (event.type === "assistant") {
    // traecli 形状：正文/思考在 assistant 事件的顶层字段（无 message.content）。
    const message = event.message as Record<string, unknown> | undefined;
    const content = message?.content;
    if (Array.isArray(content)) {
      const textParts = content
        .filter((block): block is Record<string, unknown> =>
          typeof block === "object" && block !== null
          && (block as Record<string, unknown>).type === "text")
        .map((block) => (block as { text?: unknown }).text);
      if (textParts.length > 0 && textParts.every((t) => typeof t === "string")) {
        const joined = (textParts as string[]).join("");
        if (joined) return { text: joined };
      }
    } else if (typeof event.text === "string" && event.text) {
      // 顶层 text（traecli exec --json）；thought/thinking/reasoning 不在这里
      // ——落到下方宽松思考匹配。
      return { text: event.text };
    }
    // 无快照正文可取的 assistant 事件（含 qwen 的 thinking 块汇总）继续下落。
  }

  // --- codex ---
  if (event.type === "item.completed") {
    const item = event.item as Record<string, unknown> | undefined;
    if (!item) return null;
    if (item.type === "reasoning" && typeof item.text === "string") {
      return { reasoning: item.text };
    }
    if (item.type === "agent_message" && typeof item.text === "string") {
      return { text: item.text };
    }
    return null;
  }

  // --- mcode（Minimax Code，exec --output-format stream-json）---
  // 实测 0.7.6（2026-11-17）：item.started / item.updated 带 contentDelta（增量），
  // item.completed 带 content（整段快照，跳过不比，交给 exec.completed 兜底）。
  // 思考与正文共用一个 item 结构，靠 item.type 区分（reasoning / agent_message）。
  if (event.type === "item.started" || event.type === "item.updated") {
    const item = event.item as Record<string, unknown> | undefined;
    const delta = typeof item?.contentDelta === "string" ? item.contentDelta : "";
    if (!delta) return null;
    if (item?.type === "reasoning") return { reasoning: delta };
    if (item?.type === "agent_message") return { text: delta };
    return null;
  }
  if (event.type === "exec.completed") {
    const result = event.result as Record<string, unknown> | undefined;
    // 权威全文。消费端按快照前缀换算吸收，已流出的增量不会重复上屏。
    if (typeof result?.output === "string" && result.output) return { text: result.output };
    return null;
  }

  // --- pi / omp：message_update.assistantMessageEvent ---
  // 上游 pi.go:545-559：thinking_delta / text_delta 的增量都在 delta 字段。
  if (event.type === "message_update") {
    const inner = event.assistantMessageEvent as Record<string, unknown> | undefined;
    if (!inner) return null;
    if (inner.type === "thinking_delta" && typeof inner.delta === "string") {
      return { reasoning: inner.delta };
    }
    if (inner.type === "text_delta" && typeof inner.delta === "string") {
      return { text: inner.delta };
    }
    return null;
  }

  // --- pi / omp：v3 会话事件里的「这一轮挂了」---
  // pi 0.73 的 `--mode json` 除增量外还有 message_end / turn_end（整条 message）。
  // **失败轮没有 message_update**，只有 message_end 带 stopReason:"error" +
  // errorMessage（2026-11-17 现场：quukk 上游 402 Insufficient Balance，整段
  // JSONL 被当正文发上屏）。这里只交出错误原文，不交正文：正文由收尾时的
  // extractStreamJsonFinalText 统一取，避免多轮工具循环里快照与增量重复叠加。
  if (event.type === "message_end" || event.type === "turn_end") {
    return piFailureOf(event.message);
  }
  if (event.type === "agent_end") {
    const messages = event.messages;
    if (!Array.isArray(messages)) return null;
    for (let i = messages.length - 1; i >= 0; i -= 1) {
      const failure = piFailureOf(messages[i]);
      if (failure) return failure;
    }
    return null;
  }

  // --- dsh：版本化 stdio JSONL（DshProtocolVersion=1）---
  // 上游 dsh.go:77-104 的帧结构；thinking/text 帧的正文在 content 字段，
  // result 帧的权威全文在 output 字段。version 不等于 1 的帧整行丢弃
  // （dsh.go:377-379 同款：协议版本不符直接报错，这里静默丢弃等价降级）。
  if (event.v === DSH_PROTOCOL_VERSION) {
    if (event.type === "thinking" && typeof event.content === "string") {
      return { reasoning: event.content };
    }
    if (event.type === "text" && typeof event.content === "string") {
      return { text: event.content };
    }
    if (event.type === "result" && typeof event.output === "string" && event.output) {
      return { text: event.output };
    }
    return null;
  }

  // --- agy：event 字段判型（不是 type）---
  // 上游 antigravity.go:364-416：init / step_update / result 三种事件，
  // 正文在 step_update.text_delta（step_type=agent_response 才是回答），
  // 权威全文在 result.result.response。思考字段未实测，宽松匹配
  // thinking_delta / thought_delta / reasoning_delta（置信度中）。
  if (event.event === "step_update") {
    const step = event.step_update as Record<string, unknown> | undefined;
    if (!step) return null;
    // 思考字段（thinking/thought/reasoning 任一 delta）优先判定：思考 step 的
    // step_type 形状未实测（候选有 "thinking" 等），不能拿 agent_response 闸门
    // 把它挡掉——正文通道才需要 step_type 收口。
    const thought = dshLooseThoughtDelta(step);
    if (thought !== undefined) return { reasoning: thought };
    // 非 agent_response 的 step（工具执行等）不进正文通道（工具走 activity）。
    if (step.step_type !== "agent_response") return null;
    if (typeof step.text_delta === "string" && step.text_delta) {
      return { text: step.text_delta };
    }
    return null;
  }
  if (event.event === "result") {
    // 正文提取由 extractStreamJsonFinalText 的 agy 分支拿 result.response，
    // 这里不产出增量（终态事件；过程流的正文已由 step_update 增量上屏）。
    return null;
  }

  // --- reasonix（-p --output-format stream-json）---
  // 实测 2.58.1（2026-11-17）：kind 判型（reasoning / text 都是增量），
  // message 是整段快照（跳过，末尾还有 claude 形 result 兜底）。
  if (event.kind === "reasoning" && typeof event.text === "string" && event.text) {
    return { reasoning: event.text };
  }
  if (event.kind === "text" && typeof event.text === "string" && event.text) {
    return { text: event.text };
  }
  // message 是整轮快照（text + reasoning 都在里面）：正文交给结尾的 result，
  // 思考已由增量上屏；不在这里再吐一遍，否则思考会重复。
  if (event.kind === "message") return null;

  // --- grok（-p --output-format streaming-json）---
  // 实测 1.0.77（2026-11-17）：{"type":"thought"|"text","data":"…"} 都是增量，
  // 没有 part / text 字段（与 hermes / opencode 同名 type 靠 data 区分），
  // 收尾 end 帧不带正文。放在 hermes 之前：先按 data 认领，再让位给别的族。
  if (event.type === "thought" && typeof event.data === "string" && event.data) {
    return { reasoning: event.data };
  }
  if (event.type === "text" && typeof event.data === "string" && event.data
    && event.part === undefined && typeof event.text !== "string") {
    return { text: event.data };
  }

  // --- 宽松思考匹配（traecli exec --json / qodercli stream-json）---
  // ⚠️ 两家的 thought 字段名都待装机实测（报告三点存疑之二），这里按
  // 「thinking / thought / reasoning 任一增量字段」宽松匹配，命中即思考。
  // 证据优先级：官方文档描述 > 上游源码 > 合理推断；字段确认后收窄。
  // 这条分支放在**最后**：claude/codex/opencode/pi/cursor 等已被上面精确
  // 分支消化的事件绝不会误入。
  const loose = parseLooseThoughtLine(event);
  if (loose) return loose;

  // --- hermes ---
  // 形状：{"type":"text","text":"…"}（增量，无 part）/ {"type":"tool_use",…} /
  // {"type":"reasoning","text":"…"}（增量，0.21.3 起补齐：TTY 的 [thinking] 框
  // 走同一个 reasoning_callback，之前静默模式把它置空所以思考整段丢失）。
  // opencode 的事件一定带 part，所以「有 text 没 part」只可能是 hermes。
  if (event.type === "text" && event.part === undefined && typeof event.text === "string") {
    return { text: event.text };
  }
  if (event.type === "reasoning" && event.part === undefined
    && typeof event.text === "string" && event.text) {
    return { reasoning: event.text };
  }

  // --- opencode ---
  if (event.type === "reasoning" || event.type === "text") {
    const part = event.part as Record<string, unknown> | undefined;
    if (!part || typeof part.text !== "string" || !part.text) return null;
    // 只认与事件同名的 part 类型：`reasoning` 事件里偶尔会混进别的 part。
    const partType = typeof part.type === "string" ? part.type : "";
    const id = typeof part.id === "string" ? part.id : undefined;
    if (event.type === "reasoning") {
      if (partType && partType !== "reasoning") return null;
      return { reasoning: part.text, partId: id, replace: true };
    }
    if (partType && partType !== "text") return null;
    return { text: part.text, partId: id, replace: true };
  }
  return null;
}

// dsh 协议版本（上游 server/pkg/agent/dsh.go 的 DshProtocolVersion=1）。
// 解析器只消化 v=1 的帧，版本不符整行丢弃。
const DSH_PROTOCOL_VERSION = 1;

// traecli / qodercli / agy 共用的宽松思考匹配：事件对象上任一已知思考字段
// （thinking / thought / reasoning 及其 _delta 后缀变体）带非空字符串即视为
// 思考增量。只认「值是字符串」的字段——对象形状（part 包装等）走各家的精确
// 分支，这里绝不猜。
function parseLooseThoughtLine(event: Record<string, unknown>): StreamJsonDelta | null {
  const candidates = [event.delta, event.text, event.content];
  for (const field of ["thinking", "thought", "reasoning"]) {
    const value = event[field];
    if (typeof value === "string" && value) return { reasoning: value };
    // 嵌套对象形态：{thinking:{delta:"…"}} / {thought:{text:"…"}}——字段名
    // 待实测，两种最常见的内嵌键都探测。
    if (typeof value === "object" && value !== null) {
      const nested = value as Record<string, unknown>;
      for (const inner of candidates) {
        if (typeof inner === "string" && inner) return { reasoning: inner };
      }
      const nestedDelta = nested.delta ?? nested.text ?? nested.content;
      if (typeof nestedDelta === "string" && nestedDelta) return { reasoning: nestedDelta };
    }
  }
  return null;
}

// agy step_update 里的宽松思考匹配：thinking_delta / thought_delta /
// reasoning_delta 任一非空字符串都当思考增量。
function dshLooseThoughtDelta(step: Record<string, unknown>): string | undefined {
  for (const field of ["thinking_delta", "thought_delta", "reasoning_delta"]) {
    const value = step[field];
    if (typeof value === "string" && value) return value;
  }
  return undefined;
}

// 从 stream-json 全量 stdout 提取最终正文（claude 优先 result.result / 最长
// assistant 文本；codex 聚合 agent_message；opencode 按 part 顺序拼 text part）。
// 空时返回 undefined 走兜底。
export function extractStreamJsonFinalText(raw: string): string | undefined {
  const texts: string[] = [];
  let claudeResult: string | undefined;
  // hermes：{"type":"text","text":…} 是**增量**（没有 part），逐条追加即可；
  // 末尾的 {"type":"result","text":…} 是同一次回答的权威全文，优先用它。
  const hermesDeltas: string[] = [];
  let hermesResult: string | undefined;
  // opencode 的正文按 part 分片上报，同一 part 可能重复出现 → 以 id 去重、保序。
  const opencodeTexts = new Map<string, string>();
  // dsh 的 text 帧是增量（content 字段），result 帧的权威全文在 output 字段。
  const dshDeltas: string[] = [];
  let dshResult: string | undefined;
  // agy 的 step_update.text_delta 是增量，result.result.response 是权威全文。
  const agyDeltas: string[] = [];
  let agyResult: string | undefined;
  // pi/omp 的 message_update.assistantMessageEvent.delta 是增量（无 result 帧，
  // 终值就是增量拼接）。另有一条兜底：v3 会话事件的整条 message 快照——增量
  // 缺席时（会话恢复、运行中被掐但 message_end 已到）它是唯一能拿到正文的地方。
  const piDeltas: string[] = [];
  let piSnapshot: string | undefined;
  // grok streaming-json 没有 result 帧：{"type":"text","data":…} 增量拼起来才是终值。
  const grokDeltas: string[] = [];
  // mcode 的权威全文在 exec.completed.result.output（增量只是过程）。
  let mcodeResult: string | undefined;
  for (const line of raw.split("\n")) {
    const trimmed = line.trim();
    if (!trimmed.startsWith("{")) continue;
    let parsed: unknown;
    try {
      parsed = JSON.parse(trimmed);
    } catch {
      continue;
    }
    if (typeof parsed !== "object" || parsed === null) continue;
    const event = parsed as Record<string, unknown>;
    if (event.type === "text") {
      const part = event.part as Record<string, unknown> | undefined;
      if (part && typeof part.text === "string" && part.text
        && (typeof part.type !== "string" || part.type === "text")) {
        const id = typeof part.id === "string" ? part.id : `anon-${opencodeTexts.size}`;
        opencodeTexts.set(id, part.text);
      } else if (typeof event.text === "string" && event.text) {
        hermesDeltas.push(event.text);
      }
    }
    if (event.type === "result" && typeof event.result === "string") {
      claudeResult = event.result;
    }
    // hermes 的 result 事件用 text 字段（claude 用 result），且总在最后一条。
    if (event.type === "result" && typeof event.text === "string") {
      hermesResult = event.text;
    }
    // dsh：v=1 的帧才有意义；text 帧增量、result 帧权威全文在 output。
    if (event.v === DSH_PROTOCOL_VERSION) {
      if (event.type === "text" && typeof event.content === "string" && event.content) {
        dshDeltas.push(event.content);
      }
      if (event.type === "result" && typeof event.output === "string") {
        dshResult = event.output;
      }
    }
    // agy：event 字段判型；step_update 的正文增量（只认 agent_response step），
    // result 的权威全文在 result.response。
    if (event.event === "step_update") {
      const step = event.step_update as Record<string, unknown> | undefined;
      if (step && step.step_type === "agent_response"
        && typeof step.text_delta === "string" && step.text_delta) {
        agyDeltas.push(step.text_delta);
      }
    }
    // pi/omp：message_update 的正文增量（thinking_delta 不是正文）。
    if (event.type === "message_update") {
      const inner = event.assistantMessageEvent as Record<string, unknown> | undefined;
      if (inner?.type === "text_delta" && typeof inner.delta === "string" && inner.delta) {
        piDeltas.push(inner.delta);
      }
    }
    // pi/omp：整条 message 快照（只当兜底，见 piSnapshot 声明处）。
    if (event.type === "message_end" || event.type === "turn_end") {
      const snap = piMessageText(event.message);
      if (snap) piSnapshot = snap;
    }
    if (event.type === "agent_end" && Array.isArray(event.messages)) {
      for (let i = event.messages.length - 1; i >= 0; i -= 1) {
        const snap = piMessageText(event.messages[i]);
        if (snap) { piSnapshot = snap; break; }
      }
    }
    // grok：{"type":"text","data":…} 增量（thought 帧不是正文）
    if (event.type === "text" && typeof event.data === "string" && event.data
      && event.part === undefined && typeof event.text !== "string") {
      grokDeltas.push(event.data);
    }
    // mcode：exec.completed.result.output 是整轮权威全文
    if (event.type === "exec.completed") {
      const result = event.result as Record<string, unknown> | undefined;
      if (typeof result?.output === "string" && result.output.trim()) {
        mcodeResult = result.output;
      }
    }
    if (event.event === "result") {
      const result = event.result as Record<string, unknown> | undefined;
      if (result && typeof result.response === "string") {
        agyResult = result.response;
      }
    }
    if (event.type === "assistant" || event.role === "assistant") {
      // kimi 的 assistant 事件是顶层 {role,content}（content 为字符串或块数组），
      // claude 系是 {type,message.content}。两种形状都归到 texts。
      const direct = typeof event.content === "string" && event.content ? event.content : undefined;
      const message = (event.message ?? undefined) as Record<string, unknown> | undefined;
      const content = direct !== undefined ? direct : message?.content;
      if (typeof content === "string") {
        if (content) texts.push(content);
        continue;
      }
      if (Array.isArray(content)) {
        const parts = content
          .map((block) => (typeof block === "object" && block !== null
            ? (block as Record<string, unknown>) : undefined))
          .filter((block): block is Record<string, unknown> =>
            block?.type === "text" && typeof block.text === "string")
          .map((block) => block.text as string);
        if (parts.length > 0) texts.push(parts.join(""));
      }
    }
    if (event.type === "item.completed") {
      const item = event.item as Record<string, unknown> | undefined;
      if (item?.type === "agent_message" && typeof item.text === "string") {
        texts.push(item.text);
      }
    }
  }
  if (claudeResult !== undefined && claudeResult.length > 0) return claudeResult;
  if (hermesResult !== undefined && hermesResult.trim().length > 0) return hermesResult;
  if (hermesDeltas.length > 0) {
    const hm = hermesDeltas.join("");
    if (hm.trim().length > 0) return hm;
  }
  if (opencodeTexts.size > 0) {
    const oc = [...opencodeTexts.values()].join("").trim();
    if (oc.length > 0) return oc;
  }
  if (dshResult !== undefined && dshResult.trim().length > 0) return dshResult;
  if (dshDeltas.length > 0) {
    const dh = dshDeltas.join("");
    if (dh.trim().length > 0) return dh;
  }
  if (agyResult !== undefined && agyResult.trim().length > 0) return agyResult;
  if (agyDeltas.length > 0) {
    const ay = agyDeltas.join("");
    if (ay.trim().length > 0) return ay;
  }
  // pi/omp：优先增量拼接（跨多轮工具循环累积更全）；增量缺席时才用整条快照。
  if (piDeltas.length > 0) {
    const pi = piDeltas.join("");
    if (pi.trim().length > 0) return pi;
  }
  if (piSnapshot !== undefined && piSnapshot.trim().length > 0) return piSnapshot;
  // grok：无 result 帧同上。
  if (grokDeltas.length > 0) {
    const gk = grokDeltas.join("");
    if (gk.trim().length > 0) return gk;
  }
  // mcode：权威全文优先于增量拼接。
  if (mcodeResult !== undefined && mcodeResult.trim().length > 0) return mcodeResult;
  const joined = texts.join("\n").trim();
  return joined.length > 0 ? joined : undefined;
}

// --- opencode 服务端模式（真流式）----------------------------------------
//
// `opencode run --format json` 只在 part 完成时上报**整段全文**：实测一轮 800
// 字长文只有 4 行事件（step_start / reasoning / text / step_finish），正文与思考
// 各出现一次。设备端因此只能发 1 帧正文，客户端看到的就是「憋两分钟 → 全文
// 一次性蹦出」。
//
// `opencode serve` 的 SSE 才是真增量：`message.part.delta` 一条一个 token 片段
// （同一 prompt 实测 12,620 条、平均 1.7 字/片、持续 101 秒）。所以 opencode 默认
// 走 serve，run 退化为「旧版本兜底」。
//
// opencode 2.x 换了协议但同样是真增量：serve 会多打一行 `server password`，
// 会话 API 挪到 `/api/*` 并要 Basic 鉴权，增量事件变成 `session.text.delta` /
// `session.reasoning.delta`（见 opencode-v2.ts）。判据就是那行密码 —— 有它就走
// 2.x，没有就是 1.x。
//
//   AGENTSBB_OPENCODE_SERVER=0             关掉，回到 run --format json
//   AGENTSBB_OPENCODE_FULL_CONFIG=1        不派生精简配置（保留 plugin / MCP）
//   （过渡期双读旧名 CLAWMESSENGER_*，TODO(rebrand-retire): 移除于 v1.6+）
const SERVE_STARTUP_TIMEOUT_MS = 25_000;
// 拿到 listening 行之后再等密码行的窗口。2.x 这两行是先后打出来的（实测相隔
// 几毫秒），但**别按实测值去压这个窗口**：Windows 冷启动、首次加载配置、杀软
// 扫描 stdout 时，密码行晚到 300ms 是常态。窗口一旦错过，`password` 就为空 →
// 走 1.x 协议 → `POST /session` 405 → 整轮退化成 `run --format json` 的「整段
// 落地」（实测一轮 12,620 事件、101 秒才一次蹦出），而且是**静默**退化：功能还
// 能用，用户只会觉得「1.3.5 变慢了」。1200ms 是这轮取舍的结果 —— 1.x 每轮白等
// 这点时间，换 2.x 稳定命中真流式。
//
// 1200ms 过期后**不能直接按 1.x 处理**（见 runOpenCodeServerTurn 里的 v2 探测）：
// 2026-11-16 现场，多个 serve 并发冷启动时密码行晚到超过 1.2s，CLI 按 1.x 协议
// 驱动 2.x serve —— 2.x 的 V1 兼容层会把配置里的 `providers` 整个丢掉（「cannot
// be represented in V1」），对话默认模型 quukk/glm-5.2 于是 Model not found、
// 整轮 HTTP 500。所以宽限期过期只触发一次 v2 探测：确认是 2.x 就继续等密码行。
const SERVE_PASSWORD_GRACE_MS = 1200;

/**
 * 探测 `baseUrl` 背后是不是 opencode 2.x（`/api/*` 协议）。
 *
 * 2.x 的 `/api/event` 未带鉴权时返回 401（端点存在）；1.x serve 没有这批路由，
 * 返回 404 或 Web UI 的 HTML。网络失败一律按「不是 2.x」处理 —— 判不出来就维持
 * 老行为（宽限期一到按 1.x 走），绝不因为探测把一轮卡死。
 */
export async function isOpencodeV2Api(
  baseUrl: string,
  timeoutMs = 2_000,
  fetchImpl: typeof fetch = fetch,
): Promise<boolean> {
  try {
    const res = await fetchImpl(new URL("/api/event", baseUrl).toString(), {
      signal: AbortSignal.timeout(timeoutMs),
    });
    // 401 = 端点在、要密码（2.x 的铁证）。其余状态码不当作 2.x 证据。
    return res.status === 401;
  } catch {
    return false;
  }
}

export function opencodeServerEnabled(env: NodeJS.ProcessEnv = process.env): boolean {
  // TODO(rebrand-retire): 双读过渡，移除 CLAWMESSENGER_OPENCODE_SERVER 于 v1.6+
  const raw = (env.AGENTSBB_OPENCODE_SERVER ?? env.CLAWMESSENGER_OPENCODE_SERVER ?? "").trim();
  if (!raw) return true;
  return !/^(0|false|no|off)$/i.test(raw);
}

function envFlag(raw: string | undefined): boolean {
  return /^(1|true|yes|on)$/i.test((raw ?? "").trim());
}

/** 设备端派生的 opencode 配置落盘位置（per-agent：里面的 instructions 指向本 agent 的行为规范）。 */
export function deviceOpencodeConfigPath(
  agentName: string | undefined,
  home: string = homedir(),
  /**
   * 精简回合专用配置（见 DeviceOpencodeConfigOpts.lean）。
   *
   * 必须是**另一份文件**：精简回合把 `agent.build` 的系统提示换成了"只输出 JSON"，
   * 若与聊天轮次共用同一份，私聊/群聊的 agent 会突然不会用工具、也不会按人格说话。
   */
  lean = false,
  /**
   * 发言回合专用配置（见 DeviceOpencodeConfigOpts.terse）。
   *
   * 同样必须独立成文件：那份配置的 `agent.build` 提示被换成了"说人话、别复述"，
   * 私聊轮次需要原本那套（含工具使用规范的）build 人格。两份共用会让私聊和讨论
   * 组来回覆盖，每轮都触发 opencode 重新读配置。
   */
  terse = false,
): string {
  // Default home → go through stateHome() (honours AGENTSBB_HOME and the
  // migration/fallback policy); an explicitly injected home (tests) keeps its
  // per-test isolation under `.agentsbb`.
  const base = home === homedir() ? stateHome() : join(home, ".agentsbb");
  const suffix = lean ? "-lean" : terse ? "-terse" : "";
  // 没有 agent 名（老调用方 / 手工探测）时退回整机一份的老路径，行为与升级前一致。
  if (!agentName) return join(base, `opencode-device${suffix}.json`);
  return join(base, `opencode-device-${sanitizeAgentId(agentName)}${suffix}.json`);
}

interface DeviceConfigInput {
  agentName?: string;
  /**
   * 该轮要注入的行为规范（仅私聊轮次非空）。
   *
   * - 非空串：写文件并让 `instructions` 指向它；
   * - 空串：**显式清掉**（删文件 + 不写 instructions），用于群聊/讨论组轮
   *   （服务端已拼 role_prompt，设备端不能重复注入）；
   * - `undefined`：**不要动**既有文件，存在就继续用。轮询侧的
   *   `syncAgentPermissionConfig` 走这条 —— 它只重算限制键，不能用空串把
   *   用户既有的行为规范删掉（审查 G10）。
   */
  behaviorPrompt?: string;
  /** 整机是否处于「文件读写禁止」限制态。 */
  fsRestricted?: boolean;
  /** 精简回合（角色推荐）：换掉 build 系统提示并关掉全部工具，见 DeviceOpencodeConfigOpts.lean。 */
  lean?: boolean;
  /** 发言回合（讨论组/群聊）：只换 build 系统提示、保留工具，见 DeviceOpencodeConfigOpts.terse。 */
  terse?: boolean;
  home?: string;
}

/**
 * serve 进程的环境：**派生一份设备端专用 opencode 配置**，去掉 plugin 与 mcp，
 * 并按权限快照写入工具限制与行为规范指令。
 *
 * 为什么（2026-10-26 实测）：用户配置里的 `superpowers@git+https://…` 插件与两个
 * `uvx --from git+https://…` 的 MCP 会让 opencode 在 `message=init` 上卡七十秒
 * 以上、零输出；设备端每轮都要重新付这笔开销，表现就是「先想很久」。provider /
 * model / instructions / permission 全部保留，模型与人格不变。
 *
 * 用户显式指定过 OPENCODE_CONFIG（或 AGENTSBB_OPENCODE_CONFIG）时不动 ——
 * 那说明他自己管这份配置。
 */
function opencodeServeEnv(input: DeviceConfigInput = {}): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = { ...process.env };
  // TODO(rebrand-retire): 双读过渡，移除 CLAWMESSENGER_OPENCODE_* 于 v1.6+
  const fullConfig = envFlag(env.AGENTSBB_OPENCODE_FULL_CONFIG ?? env.CLAWMESSENGER_OPENCODE_FULL_CONFIG);
  const userManaged = Boolean(env.OPENCODE_CONFIG || env.AGENTSBB_OPENCODE_CONFIG || env.CLAWMESSENGER_OPENCODE_CONFIG);
  // 精简回合即使 operator 自己指定了 OPENCODE_CONFIG 也要派生：那一份只是"源"，
  // 我们派生出 `-lean` 的副本（不动原件），否则推荐回合又回到 2.9 万 token 的
  // build 系统提示上。FULL_CONFIG 是显式豁免，照旧不派生。发言回合（terse）同理：
  // 用户自管的配置里 build 提示照样是那 1.9 万 token，不派生就白改。
  if (!fullConfig && (input.lean || input.terse || !userManaged)) {
    const config = ensureDeviceOpencodeConfig(env, input);
    if (config) env.OPENCODE_CONFIG = config;
  }
  // serve 只绑 127.0.0.1、端口随机；带着密码只会让本地请求全部 401。
  delete env.OPENCODE_SERVER_PASSWORD;
  return env;
}

function ensureDeviceOpencodeConfig(
  env: NodeJS.ProcessEnv,
  input: DeviceConfigInput = {},
): string | null {
  let source: string | null = null;
  try {
    source = discoverOpencodeConfigPath({ env });
  } catch {
    return null;
  }
  if (!source) return null;
  let raw: string;
  try {
    raw = readFileSync(source, "utf8");
  } catch {
    return null;
  }
  const home = input.home ?? homedir();
  // 行为规范先落盘，再让配置指向它：顺序反了会出现「配置指向一个还不存在的文件」。
  //
  // undefined = 不要动既有文件（轮询侧重算限制时走这条）；空串 = 显式清掉。
  // 二者的区别见 DeviceConfigInput.behaviorPrompt 的注释（审查 G10）。
  const behaviorPath = opencodeBehaviorPath(input.agentName, home);
  const behaviorFile = input.behaviorPrompt === undefined
    ? (existsSync(behaviorPath) ? behaviorPath : null)
    : writeOpencodeBehaviorFile(input.agentName, input.behaviorPrompt, home);
  const built = buildDeviceOpencodeConfig(raw, {
    fsRestricted: input.fsRestricted === true,
    instructions: behaviorFile ? [behaviorFile] : [],
    ...(input.lean ? { lean: true } : {}),
    ...(!input.lean && input.terse ? { terse: true } : {}),
    // headless serve 没有 TUI 接 question/ask_user 的弹窗：模型一调就永久挂在
    // running，整轮再也不出正文。设备端派生配置统一禁用，改走文本标记卡片。
    noInteractiveTools: true,
  });
  if (!built) return null;
  const target = deviceOpencodeConfigPath(
    input.agentName,
    home,
    input.lean === true,
    input.terse === true,
  );
  try {
    const existing = existsSync(target) ? readFileSync(target, "utf8") : null;
    // 内容没变就不重写：既省 IO，也避免每轮都触发 opencode 重新加载配置。
    if (existing === built.text) return target;
    mkdirSync(dirname(target), { recursive: true });
    writeFileSync(target, built.text, "utf8");
  } catch {
    return null;
  }
  return target;
}

/**
 * 权限快照变化时重算并落盘派生配置（supervisor 在轮询里调）。
 *
 * 为什么要有这个显式入口：配置原本只在 `runOpenCodeServerTurn` 前算 —— 那意味着
 * 「用户在界面关掉读写」要等到该 agent 下一轮真的开口才落盘，中间这段时间磁盘上
 * 的配置仍是旧的可读写版本。轮询侧主动重算把生效点提前到「下一次轮询」。
 *
 * 只处理 opencode：其它 agent 的限制靠 spawn 时的 argv/env 表达，没有落盘的派生配置。
 *
 * @returns 写入的配置路径；不需要/失败返回 null。
 */
export function syncAgentPermissionConfig(
  agentName: string | undefined,
  snapshot: PermissionSnapshot | null,
  opts: { env?: NodeJS.ProcessEnv; home?: string } = {},
): string | null {
  if (agentName !== "opencode") return null;
  // 运维 agent 不被 allowFs 限制（默认新建绑定就是 false，否则运维一上线就废）。
  // 它的派生配置要保持「无限制键」。
  if (fsGateExempt(agentName)) return null;
  const env = opts.env ?? process.env;
  // TODO(rebrand-retire): 双读过渡，移除 CLAWMESSENGER_OPENCODE_* 于 v1.6+
  if (envFlag(env.AGENTSBB_OPENCODE_FULL_CONFIG ?? env.CLAWMESSENGER_OPENCODE_FULL_CONFIG)
    || env.OPENCODE_CONFIG
    || env.AGENTSBB_OPENCODE_CONFIG
    || env.CLAWMESSENGER_OPENCODE_CONFIG) {
    return null;
  }
  const restriction = fsRestriction(snapshot);
  // 行为规范是**私聊轮次**才注入的，重算时不知道下一轮是什么会话形态，所以这里
  // 只重算限制键：**不传 behaviorPrompt**（undefined = 不要动既有指令文件，见
  // DeviceConfigInput 的说明）。传空串会把用户的行为规范文件删掉（审查 G10）。
  return ensureDeviceOpencodeConfig(env, {
    agentName,
    fsRestricted: restriction.restricted,
    ...(opts.home ? { home: opts.home } : {}),
  });
}

/**
 * 同一份 opencode 安装（同一个可执行文件 + 同一个权限身份）的 serve 回合串行闸。
 *
 * 为什么必须串行：每轮 serve 都用同一个 opencode 数据目录（`~/.local/share/opencode`），
 * 两个 serve 同时活着就会在「建会话 / 载入 provider」那一步互相等锁 —— 表现是
 * 后起的那一轮**一个事件都不吐**，直到调用方超时（2026-11-26 现场：第一批 31s
 * 成功，紧接着的第二批 deviceMs=57347 与设备端 57s 上限分毫不差，换任何模型都
 * 一样）。上一轮被 abort（用户点「重试」顶替旧请求）时最容易撞上：abort 只是
 * reject，进程还要时间退出，新的一轮已经在起 serve 了。
 *
 * 闸门是**进程内**的：它表达的是「这台设备的这个 agent 此刻有没有 serve 在跑」，
 * 本质是易失状态，进程重启后从零开始才是对的。键里带身份，是为了让 ops 与对话
 * agent 仍能各跑各的（它们用不同的派生配置）。
 */
const serveTurnSerials = new Map<string, Promise<void>>();

function serveSerialKey(opts: Pick<RunAgentTurnOpts, "execPath" | "agentName" | "agentIdentity">): string {
  return `${opts.execPath}|${opts.agentIdentity ?? opts.agentName ?? ""}`;
}

/**
 * 在 `key` 上串行执行 `task`：前一个 task 的 promise 落地（含失败）之后，下一个
 * 才开始。导出给用例直接验证「两轮不重叠」，也是 runOpenCodeServerTurn 的唯一闸口。
 */
export async function withServeSerial<T>(key: string, task: () => Promise<T>): Promise<T> {
  const previous = serveTurnSerials.get(key) ?? Promise.resolve();
  let release: () => void = () => {};
  const mine = new Promise<void>((resolve) => {
    release = resolve;
  });
  serveTurnSerials.set(key, previous.then(() => mine).catch(() => mine));
  await previous.catch(() => {
    // 上一轮失败与这一轮无关：排队只保证顺序，不传递错误。
  });
  try {
    return await task();
  } finally {
    release();
  }
}

/** 起 `opencode serve` 并等它把监听地址打到 stdout，然后跑完一轮。 */
async function runOpenCodeServerTurn(
  opts: RunAgentTurnOpts,
  timeoutMs: number | undefined,
  hardLimit: number,
): Promise<string> {
  // 先排队，再起 serve：上一轮的进程真的退出之后（它的 finally 走完）才轮到这一轮。
  // 排队只发生在「同一 agent 上有两轮重叠」时，正常情况下 map 里那条链已经 resolve，
  // 这一行是零成本的。
  if (opts.signal?.aborted) throw new Error("agent turn aborted");
  return withServeSerial(serveSerialKey(opts), () => {
    // 排队期间被取消（用户点了「重试」，这一轮已被顶替）：不必再起一个 serve。
    if (opts.signal?.aborted) throw new Error("agent turn aborted");
    return runOpenCodeServerTurnInner(opts, timeoutMs, hardLimit);
  });
}

async function runOpenCodeServerTurnInner(
  opts: RunAgentTurnOpts,
  timeoutMs: number | undefined,
  hardLimit: number,
): Promise<string> {
  const { file, args } = buildSpawnInvocation(opts.execPath, [
    "serve",
    // 端口 0 = 让内核挑空闲端口，多台设备/多个 agent 不会撞。
    "--port", "0",
    "--hostname", "127.0.0.1",
  ]);
  const child = spawn(file, args, {
    stdio: ["ignore", "pipe", "pipe"],
    windowsHide: true,
    cwd: opts.cwd,
    env: opencodeServeEnv({
      // 用**权限身份**命名派生配置：ops 的执行器是 opencode，但它的配置必须
      // 独立一份（opencode-device-ops.json），否则会和对话 agent 共用
      // opencode-device-opencode.json —— 那份可能是 permission.bash=deny 的
      // 受限版本，运维轮次会因此连 bash 工具都拿不到。
      ...((opts.agentIdentity ?? opts.agentName)
        ? { agentName: opts.agentIdentity ?? opts.agentName }
        : {}),
      // 一律传（可能为空串）：serve 每轮都会重写派生配置，空串表示「这一轮不该
      // 有行为规范」（群聊/讨论组），要显式摘掉上一轮私聊写进去的指令文件；
      // 传 undefined 会被理解成「不要动」，那份指令就会在群聊里重复生效。
      // 运维轮次的行为规范在 ops workdir 的 AGENTS.md 里，这里不掺和。
      ...((opts.agentIdentity ?? opts.agentName) === "ops" ? {} : { behaviorPrompt: opts.behaviorPrompt ?? "" }),
      ...(opts.fsRestricted ? { fsRestricted: true } : {}),
      // 角色推荐这类短回合：换掉 build 的系统提示、关掉全部工具（实测输入
      // token 29,397 → 1,722，单轮 27s → 14s）。见 DeviceOpencodeConfigOpts.lean。
      ...(opts.lean ? { lean: true } : {}),
      // 发言回合：只换提示、留工具（讨论组/群聊每轮都要说一段话，build 那 1.9 万
      // token 的工具规范与说话无关）。见 DeviceOpencodeConfigOpts.terse。
      ...(!opts.lean && opts.terse ? { terse: true } : {}),
    }),
  });

  let stderr = "";
  child.stderr.on("data", (buf: Buffer) => {
    stderr = (stderr + buf.toString("utf8")).slice(-2000);
  });

  const serve = await new Promise<{ baseUrl: string; password?: string }>((resolve, reject) => {
    let tail = "";
    let done = false;
    // 2.x 的启动输出是「listening 行在前、password 行在后」，只等着 URL 会漏掉
    // 密码，因此拿到 URL 后再给它一个很短的窗口把密码行收进来；窗口过了就当
    // 1.x 处理（1.x 永远不打这行）。
    let passwordTimer: NodeJS.Timeout | undefined;
    const finish = (fn: () => void) => {
      if (done) return;
      done = true;
      clearTimeout(startTimer);
      if (passwordTimer) clearTimeout(passwordTimer);
      opts.signal?.removeEventListener("abort", onAbort);
      fn();
    };
    const onAbort = () => finish(() => reject(new Error("agent turn aborted")));
    opts.signal?.addEventListener("abort", onAbort, { once: true });
    const startTimer = setTimeout(() => {
      finish(() => reject(new Error(
        `opencode serve did not report its listening URL within ${SERVE_STARTUP_TIMEOUT_MS}ms: ${stderr.slice(-400)}`,
      )));
    }, SERVE_STARTUP_TIMEOUT_MS);
    child.stdout.on("data", (buf: Buffer) => {
      tail += buf.toString("utf8");
      const url = parseServeListeningUrl(tail);
      const password = parseServePassword(tail);
      if (url && password) {
        finish(() => resolve({ baseUrl: url, password }));
        return;
      }
      if (url && !passwordTimer) {
        passwordTimer = setTimeout(() => {
          // 密码行没在宽限期内出现。先探测是不是 2.x：是 → 密码行只是晚到，
          // 继续等 stdout（或等启动超时兜底），绝不按 1.x 协议去驱动 2.x serve
          // —— V1 兼容层会丢掉 providers，对话直接 Model not found。
          // 不是 2.x（探测失败 / 404）→ 维持老行为，按 1.x resolve。
          void isOpencodeV2Api(url, undefined, opts.v2ProbeFetch ?? fetch).then((isV2) => {
            if (done) return;
            if (isV2) return;
            finish(() => resolve({ baseUrl: url }));
          });
        }, SERVE_PASSWORD_GRACE_MS);
      }
      // 启动期会打若干行日志；只留尾部，别让长跑把内存吃满。
      if (tail.length > 4000) tail = tail.slice(-2000);
    });
    child.on("error", (err) => finish(() => reject(err)));
    child.on("exit", (code) => {
      finish(() => reject(new Error(`opencode serve exited with code ${code}: ${stderr.slice(-400)}`)));
    });
  }).catch(async (err: unknown) => {
    // 启动失败同样要收干净：这条路径过去直接抛出，serve 子进程（以及它拉起的
    // 东西）留给下一次 — 下一次的 serve 会和它抢同一份数据目录，症状与「第一
    // 轮正常、第二轮零输出超时」完全一样。见 stopServeProcess。
    await stopServeProcess(child);
    throw err;
  });

  try {
    const result = await runServerSession({
      baseUrl: serve.baseUrl,
      password: serve.password,
      prompt: opts.prompt,
      model: opts.model,
      timeoutMs,
      signal: opts.signal,
      onText: opts.onChunk,
      onReasoning: opts.onReasoningChunk,
      onActivity: opts.onActivity,
      // 字符上限按字节上限的一半估：中文 UTF-8 三字节，留余量不误杀长回答。
      maxTextChars: Math.max(1, Math.floor(hardLimit / 2)),
    });
    if (result.usage) opts.onUsage?.(result.usage);
    if (!result.sawDelta) {
      // serve 起来了但没有增量事件：多半是旧版 opencode。内容不丢，只是不流。
      // 正文事件的两种形态都要点到：1.x 的 serve 发 `message.part.delta`，
      // 2.x 的 /api/* 发 `session.text.delta` —— 只写前者会把排查方向带偏。
      console.warn(
        `opencode serve 未上报增量正文事件（message.part.delta / session.text.delta，正文 ${result.text.length} 字）——`
        + " 该版本可能不支持增量事件，本轮按整段返回。",
      );
    }
    if (result.endedOnFailedTool && result.failedStep) {
      const step = result.failedStep;
      const failedCmd = (step.detail ?? "").replace(/\s+/g, " ").trim().slice(0, 120);
      const failedOut = (step.outputDetail ?? "").replace(/\s+/g, " ").trim().slice(0, 160);
      throw new TurnIncompleteError(
        "agent_incomplete",
        result.text,
        `turn ended on a failed ${step.label} with no follow-up text`
          + (failedCmd ? ` [cmd: ${failedCmd}]` : "")
          + (failedOut ? ` [output: ${failedOut}]` : ""),
        { label: step.label, command: failedCmd || undefined, output: failedOut || undefined },
      );
    }
    return result.text;
  } finally {
    // serve 是本轮专用进程，收尾必须整棵杀掉：留着就是下一个孤儿端口。
    // 而且要**等它真的退出**再返回 —— 下一轮的 serve 与它共用同一个 opencode
    // 数据目录，残骸还在就会让下一轮从头卡到回合超时（见 stopServeProcess）。
    await stopServeProcess(child);
  }
}

// 「文件读写限制态」的日志只在该状态**变化**时打一行：限制是整机级的，每轮都
// 打会把 agent 日志淹掉；但状态翻转（管理员刚关掉/打开读写）必须留痕，否则现场
// 只能看到「工具突然不能用了」。
//
// 日志里必须带「谁触发 + 谁参与了判定」：运维 agent 是豁免的，运维看日志时要能
// 一眼判断「不是限我」还是「限的是对话 agent，但我在豁免名单里」。
let lastFsRestrictionLog = "";
function logFsRestrictionOnce(
  restricted: boolean,
  restriction: { because: readonly string[]; participating: readonly string[]; exempt: boolean },
): void {
  const key = restricted
    ? `on:${restriction.because.join(",")}|${restriction.participating.join(",")}`
    : `off:${restriction.exempt ? "exempt" : "clear"}`;
  if (key === lastFsRestrictionLog) return;
  lastFsRestrictionLog = key;
  if (restriction.exempt) {
    console.log(
      "agent fs gate: 运维 agent 豁免（不受 allowFs 限制，也不参与「有一个人关就都不给」的判定；"
      + `参与判定的 agent=[${restriction.participating.join(", ") || "无"}]）。`
      + " 残留：同机「受限对话 agent + 运维」并存时运维修复能力不降级，见报告 known issues。",
    );
    return;
  }
  if (!restricted) return;
  console.warn(
    `agent fs restricted: allowFs=false on [${restriction.because.join(", ") || "?"}] — `
    + `参与判定的 agent=[${restriction.participating.join(", ") || "无"}]（运维 agent 已豁免）；`
    + "同一台设备的派生配置是整机一份，按「有一个人关就都不给」处理。"
    + "bash 已一并禁用，但本轮没有 OS 级沙箱，见 implementer-report-cli.md 的残留风险。",
  );
}

export function runAgentTurn(opts: RunAgentTurnOpts): Promise<string> {
  // 墙钟超时只在调用方显式给 timeoutMs 时才设（角色推荐这类「调用方在等」的
  // 短回合）。常规对话轮不传 = 无总时长上限：长任务（深思考、装依赖、多步
  // 工具链）只要还在产出就不该被固定墙钟掐掉；卡死轮次由 im.ts 的无进展
  // 停滞守卫 abort（走这里的 aborted 分支收尾），不再有 turn_timeout 兜底。
  const timeoutMs = opts.timeoutMs;
  // stream-json 的 JSONL 冗余大（事件元数据 + 思考流），64KB 会截断长回答。
  const streamJsonTurn = opts.onReasoningChunk !== undefined || agentSupportsReasoning(opts.agentName);
  const hardLimit = opts.hardOutputBytes
    ?? (streamJsonTurn ? STREAM_JSON_HARD_OUTPUT_BYTES : HARD_OUTPUT_BYTES);
  const bufferLimit = opts.maxOutputBytes ?? (streamJsonTurn
    ? STREAM_JSON_MAX_OUTPUT_BYTES
    : emitsJsonEnvelope(opts.agentName) ? ENVELOPE_MAX_OUTPUT_BYTES : DEFAULT_MAX_OUTPUT_BYTES);

  if (opts.signal?.aborted) return Promise.reject(new Error("agent turn aborted"));

  // superwagie（犇马）没有可 spawn 的 CLI：它是本机 GUI 应用暴露的 HTTP
  // 服务。回合走独立的 HTTP turn runner（POST session + SSE），不能落到下面
  // 任何 spawn / ACP 分支——那些都会去找一个根本不存在的可执行文件。
  if (opts.agentName === "superwagie") {
    return runSuperWagieTurn({
      prompt: opts.prompt,
      ...(opts.cwd ? { cwd: opts.cwd } : {}),
      // 用户在详情面板选的默认模型（或本轮显式 model）透传给 HTTP turn runner，
      // 由它写进 POST /api/session 的 model 字段。模型一变就开新 session，
      // 模型没变则复用上一轮 session（见 superwagie-turn.ts 的会话复用判定）。
      ...(opts.model ? { model: opts.model } : {}),
      // 会话续接：框架已按 sessionKey 从 agent-sessions 表读出上一轮 id，
      // 这里透传进去；runner 用 onSessionId 把本轮 id 回写，下一轮就能接上。
      ...(opts.sessionKey ? { sessionKey: opts.sessionKey } : {}),
      ...(opts.resumeSessionId ? { resumeSessionId: opts.resumeSessionId } : {}),
      ...(opts.onSessionId ? { onSessionId: opts.onSessionId } : {}),
      ...(opts.onChunk ? { onChunk: opts.onChunk } : {}),
      // 思考流：犇马 SSE 的 session.reasoning.delta → onReasoningChunk →
      // run.ts onDelta("", reasoning) → im 层累积成 reasoningSnapshot 上屏。
      ...(opts.onReasoningChunk ? { onReasoningChunk: opts.onReasoningChunk } : {}),
      ...(opts.signal ? { signal: opts.signal } : {}),
    });
  }

  // 权限快照 → 本轮的两条限制：文件读写是否禁止、要不要注入行为规范。
  //
  // 快照读的是 supervisor 轮询落盘的那一份（带 5s 缓存，见 agent-permissions.ts），
  // 不是每条消息现查服务端 —— 私聊轮次很密，不能在这里加网络往返。
  // 只在**快照真的变了**的时候打一行日志，避免每轮刷屏。
  // 权限身份优先于执行器名：ops 用 opencode 执行，但豁免判定只认 "ops"。
  // 不传 identity 时（对话 agent）两者相同，行为不变。
  const permissionIdentity = opts.agentIdentity ?? opts.agentName;
  const restriction = fsRestriction(loadPermissionSnapshot(), permissionIdentity);
  const fsRestricted = opts.fsRestricted ?? restriction.restricted;
  logFsRestrictionOnce(fsRestricted, restriction);

  // codex 会把执行过程写进正文（2026-10-26 现场：「我先核对每段字数…这里没有
  // 安装 Python，我改用 PowerShell 直接按字符计数」就是正文第一段）。这类内容
  // 属于思考。约束落在**指令层**（$CODEX_HOME/AGENTS.md）而不是 prompt：私聊的
  // prompt 就是用户原话，往里塞一句会污染输入，而且 agent 可能复述它。
  // 幂等且失败静默 —— 写不了指令文件不该让这一轮答不出来。
  if (opts.agentName === "codex") {
    ensureCodexOutputStyle();
    // 冷启动提速自愈：禁用 slack / google-calendar 这类「未登录也要重试认证」的
    // 远程插件（实测每轮冷启动白付 40s+，见 agent-instructions.ts 的现场记录）。
    // 幂等、失败静默 —— 不影响本轮。
    ensureCodexFastStart();
    // 行为规范只在私聊轮次存在：群聊/讨论组由服务端拼进 role_prompt，这里传空
    // 表示「摘掉上一轮私聊写进去的那一节」，避免同一段话在群聊里出现两遍。
    ensureCodexBehaviorPrompt(opts.behaviorPrompt ?? "");
  }

  // qwen 轮次尾延迟自愈：补写 memory.enableManagedAutoMemory=false（用户显式
  // 设过则不动）。实测每轮 result 事件因此晚 15~45s —— 见 agent-instructions.ts。
  if (opts.agentName === "qwen") {
    ensureQwenFastStart();
  }

  // ACP 回合通道：模型注入有两条路，argv（`--model X`）与 ACP
  // （`session/set_model`）。kiro-cli / qodercli / qoderclicn / traecli / dim /
  // reasonix 只认后者 —— 设备端过去没有这条通道，这几家在面板上「能选不生效」。
  // 参数表见 agent-acp-providers.ts 的 turn 字段（逐条对齐 Go 的 *_backend）。
  //
  // 只在**开跑前**失败时回退 headless：进程起不来 / initialize 被拒 / session
  // 建不出 —— 那几种情况下回退是纯赚（内容照样拿得到），而 prompt 已经发出去
  // 之后再回退等于让 agent 把同一件事做两遍。
  const acpSpec = opts.disableAcp ? null : acpTurnSpecFor(opts.agentName);
  if (acpSpec) {
    // ACP 没有指令层注入点（Go 的 dim/kiro 也是拼进 userText：
    // dim.go:596-600）。私聊的行为规范只能这样带进去。
    const promptText = opts.behaviorPrompt
      ? `${opts.behaviorPrompt}\n\n---\n\n${opts.prompt}`
      : opts.prompt;
    return runAcpTurn({
      execPath: opts.execPath,
      spec: acpSpec,
      prompt: promptText,
      ...(opts.model ? { model: opts.model } : {}),
      ...(opts.cwd ? { cwd: opts.cwd } : {}),
      timeoutMs,
      ...(opts.signal ? { signal: opts.signal } : {}),
      ...(opts.resumeSessionId ? { resumeSessionId: opts.resumeSessionId } : {}),
      ...(fsRestricted ? { fsRestricted: true } : {}),
      ...(opts.onChunk ? { onChunk: opts.onChunk } : {}),
      ...(opts.onReasoningChunk ? { onReasoningChunk: opts.onReasoningChunk } : {}),
      ...(opts.onActivity ? { onActivity: opts.onActivity } : {}),
      ...(opts.onSessionId ? { onSessionId: opts.onSessionId } : {}),
      ...(opts.onPermissionRequest ? { onPermissionRequest: opts.onPermissionRequest } : {}),
      logger: (message) => console.warn(message),
    }).catch((err: unknown) => {
      if (!(err instanceof AcpStartupError) || opts.disableAcp) throw err;
      // 起不来就退回 headless：内容仍然拿得到，只是模型选择对这家 agent
      // 不生效（与改造前一致），绝不因为 ACP 让一轮失败。
      console.warn(
        `${acpSpec.label} ACP 不可用，回退 headless：${err.message}\n`
        + `${acpSpec.label} ACP unavailable — falling back to headless: ${err.message}`,
      );
      return runAgentTurn({ ...opts, disableAcp: true });
    });
  }

  // opencode：默认走 serve + SSE（真 token 级增量）。只有 argv 策略成立时
  // 才走这条路 —— 超长 prompt 会退回 stdin 模式，那条路沿用 run 的老实现。
  if (opts.agentName === "opencode" && !opts.disableServerMode && opencodeServerEnabled()) {
    const strategyArgs = buildAgentArgs(opts.agentName, opts.prompt, opts.model, opts.sessionKey, {
      fsRestricted,
      ...(opts.resumeSessionId ? { resumeSessionId: opts.resumeSessionId } : {}),
    });
    if (strategyArgs.length > 0) {
      // ⚠️ fsRestricted 是本轮算出来的**局部**值，必须合并进 opts 再往下传：
      // serve 侧的 opencodeServeEnv 只认 `opts.fsRestricted`，不合并就会恒 false
      // —— 受限配置不会被写进 OPENCODE_CONFIG 指向的文件，而上面的日志已经打了
      // 「fs restricted」（日志与事实相反），且 supervisor 写好的受限配置会被这一轮
      // 用同路径的无限制内容覆盖（审查 B1 阻断项）。
      return runOpenCodeServerTurn({ ...opts, fsRestricted }, timeoutMs, hardLimit).catch((err: unknown) => {
        if (!isServeStartupFailure(err)) throw err;
        // 起不来（旧版 opencode 没有 serve / 端口被占 / 配置坏）就退回 run：
        // 内容仍然拿得到，只是回到「整段落地」。绝不因为流式改造让一轮失败。
        console.warn(
          `opencode serve 不可用，回退到 run --format json：${err instanceof Error ? err.message : String(err)}`,
        );
        return runAgentTurn({ ...opts, disableServerMode: true });
      });
    }
  }

  return new Promise<string>((resolve, reject) => {
    if (opts.signal?.aborted) {
      reject(new Error("agent turn aborted"));
      return;
    }

    // codex 凭据兜底：一次算好，argv（`-c …env_key=…`）与子进程环境（真正
    // 的密钥）共用同一份方案，避免两处各读一次配置后判断不一致。
    const codexPlan = opts.agentName === "codex"
      ? planCodexCredential(readAgentConfig("codex"), {
        provider: opts.model ? splitModelRoute(opts.model)?.provider ?? null : null,
      })
      : null;
    // Strategy agents take the prompt as argv; everything else (unknown
    // agent, or a prompt past the argv length cap) keeps the legacy stdin
    // invocation with the model flag as the only argument.
    const strategyArgs = opts.agentName
      ? buildAgentArgs(opts.agentName, opts.prompt, opts.model, opts.sessionKey, {
        fsRestricted,
        ...(opts.resumeSessionId ? { resumeSessionId: opts.resumeSessionId } : {}),
        ...(codexPlan ? { codexCredential: codexPlan } : {}),
        // WEB-057：把设备端 workdir 传给 argv 策略（codex 用它拼 --cd）。
        ...(opts.cwd ? { cwd: opts.cwd } : {}),
      })
      : [];
    const argvMode = strategyArgs.length > 0;
    const agentArgs = argvMode
      ? strategyArgs
      : buildModelArgs(opts.agentName ?? "", opts.model);
    // opencode 的 `run` 路径原本完全不碰派生配置（只有 serve 路径设 OPENCODE_CONFIG）。
    // 权限限制要靠配置表达，所以**只在需要时**补上：没有限制、也没有行为规范时
    // 保持老行为不变（不引入「run 也会剥 plugin/mcp」这种副作用）。
    //
    // ⚠️ 这里判的是**权限身份**不是执行器名：ops 用 opencode 执行、身份是 "ops"，
    // 它该用 ops workdir 里的 opencode.json（只钉 shell）。一旦套上对话用的派生
    // 配置（permission.bash=deny / tools.bash=false），运维轮次就只剩一张嘴，
    // 只能回用户「会话未提供 bash 工具，请在本机运行」——2026-11-04 22:29 现场。
    // 运维轮次**恒用**自己那份派生配置（opencode-device-ops.json）：既剥掉
    // 全局 plugin/MCP（否则每轮启动先付几十秒），又天然不带权限限制键 ——
    // 它的身份不是 "opencode"，不会被对话 agent 的受限配置牵连。
    // 其它 agent 维持原语义：只在「受限或有行为规范」时才派生。
    const wantDeviceConfig = permissionIdentity === "ops"
      || (permissionIdentity === "opencode" && (fsRestricted || opts.behaviorPrompt))
      // 精简回合必须挂上 `-lean` 那份配置，否则退回 run 时又会拿到 2.9 万 token
      // 的 build 系统提示（用户配置里带 plugin/MCP 时这轮还会更慢）。
      || (opts.lean === true && permissionIdentity === "opencode")
      // 发言回合同理：不挂 `-terse` 就还是 build 那套 1.9 万 token 的系统提示。
      || (opts.terse === true && permissionIdentity === "opencode");
    const deviceConfig = wantDeviceConfig
      ? ensureDeviceOpencodeConfig(process.env, {
        ...(permissionIdentity ? { agentName: permissionIdentity } : {}),
        // 与 serve 路径同口径：空串 = 这一轮不该有行为规范（显式清掉），
        // 不能传 undefined（那会保留上一轮私聊写进去的指令，群聊里就重复了）。
        // 运维的行为规范在 ops workdir 的 AGENTS.md，这里不碰。
        ...(permissionIdentity === "ops" ? {} : { behaviorPrompt: opts.behaviorPrompt ?? "" }),
        ...(fsRestricted ? { fsRestricted: true } : {}),
        ...(opts.lean ? { lean: true } : {}),
        ...(!opts.lean && opts.terse ? { terse: true } : {}),
      })
      : null;
    const spawnEnv = deviceConfig
      ? { ...process.env, OPENCODE_CONFIG: deviceConfig }
      : agentRuntimeEnv(opts.agentName, opts.model, { codexCredential: codexPlan });
    const { file, args } = buildSpawnInvocation(opts.execPath, agentArgs);
    const child = spawn(file, args, {
      stdio: ["pipe", "pipe", "pipe"],
      windowsHide: true,
      cwd: opts.cwd,
      // null = 继承当前进程环境（只有需要改网关的 agent 才返回对象）。
      ...(spawnEnv ? { env: spawnEnv } : {}),
    });

    // stdout accumulates raw bytes; decoding happens through a streaming
    // StringDecoder so code points split across chunk boundaries survive,
    // and truncation caps BYTES and backs off to a code-point boundary.
    const chunks: Buffer[] = [];
    let totalBytes = 0;
    let bufferedBytes = 0;
    const decoder = new StringDecoder("utf8");
    let stderr = "";
    /** 原始缓冲已满（只影响 chunks，不影响解析）。 */
    let capped = false;
    /** 超出硬上限，这一轮已不可信：收尾按 output_truncated 失败。 */
    let hardStopped = false;
    /** 已经交给 UI 的正文累积：缓冲被截断时以它为准（它才是完整的）。 */
    let streamedText = "";
    /** 最近一个工具步骤的 id：用来判断「正文是否发生在这步之后」。 */
    let lastToolId: string | null = null;
    /** 最后一个工具步骤之后是否还产出过正文（收尾判据，见 close 处理）。 */
    let textAfterLastTool = false;
    /**
     * 运行时自报的失败原因（claude result 帧 `is_error:true` 的原文）。非空即代表
     * 这一轮**没有回答**：进程退出码可能是 0，正文可能一句都没有，都必须判失败。
     */
    let apiErrorText = "";
    const pushText = (delta: string): void => {
      if (!delta) return;
      streamedText += delta;
      textAfterLastTool = true;
      opts.onChunk?.(delta);
    };
    let settled = false;
    let timer: ReturnType<typeof setTimeout> | null = null;

    const settle = (fn: () => void) => {
      if (settled) return;
      settled = true;
      if (timer !== null) clearTimeout(timer);
      opts.signal?.removeEventListener("abort", onAbort);
      fn();
    };

    if (timeoutMs) {
      timer = setTimeout(() => {
        settle(() => {
          killProcessTree(child);
          reject(new Error(`agent turn timeout after ${timeoutMs}ms`));
        });
      }, timeoutMs);
    }

    const onAbort = () => {
      settle(() => {
        killProcessTree(child);
        reject(new Error("agent turn aborted"));
      });
    };
    opts.signal?.addEventListener("abort", onAbort, { once: true });

    // stream-json 模式（claude/codex/opencode）：stdout 是逐行 JSON 事件流。行缓冲
    // 切分（\n 边界），thinking/text 增量分道回调；原始字节照常入 chunks，
    // 结束时用 extractStreamJsonFinalText 提取权威正文。
    const streamJsonMode = agentSupportsReasoning(opts.agentName) && argvMode;
    // 非 stream-json 的 agent 才走「原始 stdout 即正文」的增量回调；JSON 信封
    // 型 agent（openclaw）跳过，避免把整份信封当正文流出去（见 emitsJsonEnvelope）。
    const streamRawStdout = !emitsJsonEnvelope(opts.agentName);
    let lineBuf = "";
    // 本轮收到过多少段思考。hermes 的思考要靠本机 stream_json.py 补丁才能进
    // JSONL（见 scripts/patch-hermes-reasoning.py），缺补丁时给一行日志提示，
    // 免得又去 web 侧翻帧。
    let reasoningChunks = 0;
    const deliverReasoning = (chunk: string): void => {
      reasoningChunks += 1;
      opts.onReasoningChunk?.(chunk);
    };
    // 过程流追踪器：逐行消化工具事件，全量快照上抛。没有回调方就不建，省掉
    // 每行一次的解析开销。
    const activity = opts.onActivity ? createActivityTracker() : undefined;
    const emitActivity = (): void => {
      if (!activity || !opts.onActivity) return;
      opts.onActivity(activity.snapshot());
    };
    // opencode 上报的是「整段 part 全文」而不是增量，这里按 part 记住已经发出的
    // 长度，只补新增后缀。少了这一层，同一段文字会被反复追加 → 气泡里正文翻倍。
    const partSent = new Map<string, number>();
    const emitPart = (kind: "reasoning" | "text", partId: string, full: string): void => {
      const key = `${kind}:${partId}`;
      const prev = partSent.get(key) ?? 0;
      if (full.length <= prev) return;
      partSent.set(key, full.length);
      const suffix = full.slice(prev);
      if (kind === "reasoning") deliverReasoning(suffix);
      else pushText(suffix);
    };
    // 会话续接：从事件流里捡 agent 的原生会话 id，交给调用方按 sessionKey 落盘
    // （见 agent-sessions.ts）。init / result 事件会重复带同一个 id，这里用
    // lastSessionId 去重 —— 否则一轮几十行输出就要回调几十次、写几十次盘。
    let lastSessionId = opts.resumeSessionId && isSessionId(opts.resumeSessionId)
      ? opts.resumeSessionId
      : "";
    const captureSessionId = (line: string): void => {
      if (!opts.onSessionId) return;
      const id = extractSessionId(line);
      if (!id || id === lastSessionId) return;
      lastSessionId = id;
      opts.onSessionId(id);
    };
    const emitStreamJson = (flushed: string) => {
      // 先收会话 id：它出现在 system.init 这类没有正文的行上，一旦走下面的
      // 「解析不出 delta 就 return」就永远捡不到了。
      captureSessionId(flushed);
      // 工具事件先消化：同一个 JSONL 行里 tool 事件与正文不会共存（claude 的
      // tool_use 走 content_block_*，codex 走 item.*），但收尾事件的顺序不能
      // 依赖 —— 先更新步骤再发正文，用户才不会看到「正文已出、步骤还没出」。
      if (activity && activity.push(flushed)) {
        emitActivity();
        // 只在**新步骤**出现时重置：同一步从 running 变 finished/error 不算
        // 「又调了一次工具」，否则正文与步骤的先后关系会被收尾事件抹掉。
        const snap = activity.snapshot();
        const newest = snap[snap.length - 1];
        if (newest && newest.id !== lastToolId) {
          lastToolId = newest.id;
          textAfterLastTool = false;
        }
      }
      const delta = parseStreamJsonLine(flushed);
      if (!delta) return;
      // 运行时自报失败：只记账，不推正文（那段是上游报错，不是回答）。
      if (delta.errorText !== undefined) {
        apiErrorText = delta.errorText.slice(0, 4000);
        return;
      }
      if (delta.replace && delta.partId) {
        if (delta.reasoning !== undefined) emitPart("reasoning", delta.partId, delta.reasoning);
        if (delta.text !== undefined) emitPart("text", delta.partId, delta.text);
        return;
      }
      if (delta.text !== undefined && isTextSnapshotLine(flushed)) {
        // 快照语义：与已流出的 delta 正文做前缀换算。全等（qwen/codebuddy 的
        // result 与 delta 流相同）→ 丢弃；延伸（result 含 delta 之后的更多内容）
        // → 补后缀；快照是已流出正文的子串（cursor 分段 assistant 快照）→
        // 丢弃；完全不同（delta 流缺席，cursor/traecli）→ 整段发。
        if (delta.text === streamedText) return;
        if (streamedText && delta.text.startsWith(streamedText)) {
          pushText(delta.text.slice(streamedText.length));
          return;
        }
        if (streamedText && streamedText.startsWith(delta.text)) return;
        pushText(delta.text);
        return;
      }
      if (delta.reasoning !== undefined) deliverReasoning(delta.reasoning);
      if (delta.text !== undefined) pushText(delta.text);
    };
    child.stdout.on("data", (buf: Buffer) => {
      totalBytes += buf.length;
      // 硬上限：agent 在喷日志/打印超大结果，这一轮已经不可能再有用。掐掉进程，
      // 收尾按 output_truncated 失败 —— 绝不能像过去那样「读到一半就 resolve」，
      // 那等于把半句话当完整回答发给用户。
      if (totalBytes > hardLimit) {
        hardStopped = true;
        killProcessTree(child);
        return;
      }
      // 缓冲满了只停止攒原始字节（内存保护），解析照旧继续：工具输出的洪峰之后
      // 往往还有最终回答，这里过去直接 return，后半轮就被整段丢掉了。
      if (!capped) {
        const room = bufferLimit - bufferedBytes;
        if (buf.length <= room) {
          chunks.push(buf);
          bufferedBytes += buf.length;
        } else {
          if (room > 0) {
            const tail = trimIncompleteUtf8Tail(buf.subarray(0, room));
            if (tail.length > 0) {
              chunks.push(tail);
              bufferedBytes += tail.length;
            }
          }
          capped = true;
          console.warn(
            `agent stdout exceeded ${bufferLimit} bytes; raw buffer capped (turn keeps parsing)`,
          );
        }
      }
      const delta = decoder.write(buf);
      if (streamJsonMode) {
        // 按行切分：完整行立即解析，残行留在 lineBuf 等下一个 chunk。
        lineBuf += delta;
        for (;;) {
          const nl = lineBuf.indexOf("\n");
          if (nl < 0) break;
          const line = lineBuf.slice(0, nl);
          lineBuf = lineBuf.slice(nl + 1);
          emitStreamJson(line);
        }
      } else if (delta && streamRawStdout) {
        pushText(delta);
      }
    });
    child.stderr.on("data", (buf: Buffer) => {
      stderr = (stderr + buf.toString("utf8")).slice(-2000);
    });
    child.on("error", (err) => {
      settle(() => reject(err));
    });
    child.on("close", (code) => {
      settle(() => {
        const stdout = Buffer.concat(chunks).toString("utf8");
        if (hardStopped) {
          // 硬上限触发：后半轮没读到，已产出的正文一并带出去（终帧还能显示
          // 用户刚才看到的那半句），但终态必须是失败。
          //
          // ⚠️ partialText 绝不能落到事件流的原始 stdout 上（2026-11-18 现场：
          // pi 思考阶段被掐，正文增量为空，`streamedText || stdout` 把 512KB
          // 原始 JSONL 当失败正文发进群——用户看到的就是超长 JSON 消息）。
          // 事件流型 stdout 的「正文」只能来自增量/快照解析，提取不到就交空串。
          if (activity && activity.finish()) emitActivity();
          reject(new TurnIncompleteError(
            "output_truncated",
            hardStopPartialText(streamedText, stdout, streamJsonMode),
            `agent stdout exceeded ${hardLimit} bytes`,
          ));
          return;
        }
        if (code === 0) {
          if (streamJsonMode) {
            // 冲刷残行后提取权威正文；提取失败（非标准输出）兜底原文。
            emitStreamJson(lineBuf);
            // 收尾：异常退出/事件流缺失都不会有 content_block_stop，悬着的
            // 「进行中」步骤必须在这里结掉，否则气泡里永远转圈。
            if (activity && activity.finish()) emitActivity();
            // 运行时自己说了「这一轮失败」（claude result 帧 is_error:true）。
            // 必须在取正文之前拦住：退出码可能仍是 0，`result` 里那行
            // `API Error: 503 …` 一旦当正文发上屏，用户看到的就是「agent 用报错
            // 回答了我」，而终态还是 completed —— 比报失败更糟。
            // 已产出的正文照样带出去（TurnIncompleteError.partialText），
            // 失败码交给 classifyTurnError 按原因串归类。
            if (apiErrorText) {
              reject(new TurnIncompleteError(
                classifyTurnError(apiErrorText),
                streamedText.trim(),
                apiErrorText,
              ));
              return;
            }
            // 这一轮是不是「撞在失败的工具上就没下文了」。
            // 现场（2026-10-20 10:54 运维助手）：opencode 跑到第 7 步 bash 报错，
            // 进程 exit 0，之后再没吐过一个字 —— 气泡里只剩「…拉取模型列表：」
            // 这半句前言，而我们把 exit 0 当成了「答完了」。opencode 自己的会话库
            // 可以确认：该轮最后一条 part 是 bash(error)，之后既无文本也无 step。
            //
            // 判据只认**确定的事实**：最后一步是 failed，且它之后再没出现正文。
            // （最后一步成功、或失败后模型解释了原因，都不算 —— 那两种情况用户
            // 至少拿到了交代。）
            const steps = activity?.snapshot() ?? [];
            const lastStep = steps[steps.length - 1];
            if (lastStep && lastStep.status === "failed" && !textAfterLastTool) {
              // 把「哪条命令、错在哪」一起写进日志：2026-10-20 13:07 现场就是
              // 模型把 PowerShell 的 Get-Content 塞进 bash，报 command not found
              // 之后一声不吭，只看 label「执行命令」根本查不出是 shell 不匹配。
              const failedCmd = (lastStep.detail ?? "").replace(/\s+/g, " ").trim().slice(0, 120);
              const failedOut = (lastStep.outputDetail ?? "").replace(/\s+/g, " ").trim().slice(0, 160);
              reject(new TurnIncompleteError(
                "agent_incomplete",
                streamedText,
                `turn ended on a failed ${lastStep.label} with no follow-up text`
                  + (failedCmd ? ` [cmd: ${failedCmd}]` : "")
                  + (failedOut ? ` [output: ${failedOut}]` : ""),
                // 结构化带上失败步骤：im.ts 据此自动补跑一轮（把命令与错误
                // 回喂给 agent 让它换写法继续），而不是直接把半句话丢给用户。
                { label: lastStep.label, command: failedCmd || undefined, output: failedOut || undefined },
              ));
              return;
            }
            // 缓冲被截断时原始 stdout 只是前缀，以流式正文为准（它才是全的）。
            //
            // 但「stdout 是事件流」时绝不兜底透传：那种输出整段上屏等于把
            // JSONL 当回答（2026-11-17 现场：pi 撞 402 一条增量都没有，用户看到的
            // 就是 message_start/agent_end 串）。提取不到就交空串，让上层按
            // 「本轮没有产出」处理，失败原因由 errorText 分支说明。
            const extracted = extractStreamJsonFinalText(stdout);
            resolve(capped
              ? streamedText
              : (extracted ?? (looksLikeEventStream(stdout) ? "" : stdout)));
          } else {
            // JSON 信封型 agent（openclaw）：正文之外还能从信封里拿到本轮的
            // 思考与工具汇总。只能在一轮结束时整段补上（信封是一次性的），
            // 但足以让群聊/讨论组里的气泡有过程可展开。
            if (emitsJsonEnvelope(opts.agentName)) {
              if (capped) {
                // 信封是一次性 JSON：缓冲被截断就等于这份结果拿不全，解析出来
                // 的只会是半截对象或日志行。判失败，别把残片当回答。
                if (activity && activity.finish()) emitActivity();
                reject(new TurnIncompleteError(
                  "output_truncated",
                  "",
                  `${opts.agentName} envelope exceeded ${bufferLimit} bytes`,
                ));
                return;
              }
              const details = extractOpenclawEnvelopeDetails(stdout);
              if (details.reasoning) deliverReasoning(details.reasoning);
              if (details.tools && details.tools.length > 0 && opts.onActivity) {
                opts.onActivity(details.tools.map((tool) => {
                  const cls = classifyTool(tool.name);
                  return {
                    id: `oc-${tool.name}`,
                    kind: cls.kind,
                    label: cls.label,
                    ...(tool.calls > 1 ? { detail: `共 ${tool.calls} 次` } : {}),
                    status: tool.failures > 0 && tool.failures >= tool.calls ? "failed" : "done",
                  } satisfies ActivityStep;
                }));
              }
              // 信封自己说了「这一轮没正常收尾」时（aborted / length /
              // content_filter / error），正文往往只有半句话 —— 必须如实报失败，
              // 否则前端会把它当一次完整回答展示（「话说一半就结束了」）。
              const health = openclawTurnHealth(stdout);
              if (health.incomplete) {
                if (activity && activity.finish()) emitActivity();
                reject(new TurnIncompleteError(
                  "agent_incomplete",
                  extractOpenclawReply(stdout),
                  `openclaw turn did not finish: ${health.detail ?? "unknown"}`,
                ));
                return;
              }
            }
            if (opts.agentName === "hermes" && reasoningChunks === 0) {
              console.warn(
                "hermes 未上报思考：本机 hermes 的 stream_json.py 可能还没打补丁，"
                + "跑一次 scripts/patch-hermes-reasoning.py（hermes 升级会被覆盖）",
              );
            }
            // kimi 官方明示 stream-json 不写 thinking（text 模式思考走 stderr）：
            // 升级到 stream-json 拿的是逐字正文 + 权威全文，思考通道预期为空，
            // 静默属正常——只有拿得到却没拿到才值得留痕。
            // 非流式路径：stdout 本身就是回答（信封型另有上面那条分支），缓冲
            // 上限即回答长度上限，保持「按字节截断」的老语义；流式路径的正文
            // 是解析出来的，所以缓冲满了也照样给出完整正文（见上一条分支）。
            resolve(
              opts.agentName === "openclaw" ? extractOpenclawReply(stdout)
                : opts.agentName === "qwenpaw" ? extractQwenpawReply(stdout)
                : opts.agentName === "codearts" ? normalizeCodeartsOutput(stdout)
                : stdout,
            );
          }
        } else {
          // 失败退出同样收尾：failed 帧要带着完整步骤，别留下「进行中」。
          if (activity && activity.finish()) emitActivity();
          // 只把 stderr 拼进错误串，会让「进程把原因打在 stdout」的 CLI 变成一句
          // 「没有任何输出」：kimi 的欢迎横幅（含 `send /login`）、opencode 的
          // usage dump（未知参数）都在 stdout 上。取尾部 800 字符就够
          // classifyTurnError 认出 login / unknown option，也不会让错误串膨胀
          // （几 MB 的 stdout 不能整个塞进去）。
          const tail = stdout.length > 800 ? stdout.slice(-800) : stdout;
          // 运行时自报的原因优先：它比 stderr 尾巴和 stdout 尾巴都准。现场
          // （2026-11-16，claude 2.1.325 选了一个网关没有渠道的模型）stderr 里
          // 是一整段证书告警，真正的「无可用渠道」只在 result 帧里 —— 不优先它，
          // 用户和日志都只会看到那句与原因无关的证书提示。
          reject(new Error(
            `agent exited with code ${code}: `
              + `${apiErrorText ? `${apiErrorText}\n` : ""}${stderr}`
              + `${tail ? `\n[stdout tail]\n${tail}` : ""}`,
          ));
        }
      });
    });

    child.stdin.on("error", () => {
      // The agent may exit before reading all stdin (EPIPE); the close
      // handler reports the real outcome.
    });
    // pi / omp 的策略是「argv 定模式 + prompt 走 stdin」（pi 的 npm shim 会把
    // argv 里的提示词重新分词，pi.go:421-425）：它们**必须**把 prompt 写进
    // stdin 再关，不能走上面那支「纯 argv 即完事」的 fast path。
    // 2026-11-10 现场：漏写导致 omp 收到空 stdin，只吐一行 session 事件就退出，
    // 回合「成功」但正文为空（runAgentTurn 把这行 JSON 原文当成了回答）。
    if (argvMode && opts.agentName !== "dsh" && opts.agentName !== "pi" && opts.agentName !== "omp") {
      child.stdin.end();
    } else if (opts.agentName === "dsh") {
      // dsh 的 stdin 不是裸文本：版本化 stdio JSONL 协议要求写入
      // {"v":1,"type":"execute",…} 命令帧（上游 dshExecuteCommand，
      // dsh.go:54-64）。协议说 dsh 启动后先打 ready 帧再收命令——这里是
      // 简化：一次性管道写入后立即关，dsh 会在 ready 后按行消化缓冲里的
      // 命令。模型选择随命令携带（provider/model 整段路由）。
      //
      // 超长 prompt 也落在这里：dsh 没有 argv prompt 形态（策略不带 prompt），
      // stdin 是唯一入口，天然没有 8000 字上限问题。
      const route = opts.model ? splitModelRoute(opts.model) : null;
      const execute = {
        v: DSH_PROTOCOL_VERSION,
        type: "execute",
        request_id: `cm-${Date.now()}`,
        cwd: opts.cwd ?? "",
        prompt: opts.prompt,
        ...(route ? { model: { provider: route.provider, id: route.model } } : {}),
        mcp_servers: [],
      };
      child.stdin.write(JSON.stringify(execute) + "\n");
      child.stdin.end();
    } else {
      child.stdin.write(opts.prompt);
      child.stdin.end();
    }
  });
}
