import { Command } from "commander";
import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import { createHash } from "node:crypto";
import { closeSync, existsSync, mkdirSync, openSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { createServer as createNetServer } from "node:net";
import * as os from "node:os";
import * as path from "node:path";
import { Keystore, migrateServerUrl, type StoredCredentials } from "./keystore.js";
import { envCompat } from "./env-compat.js";
import {
  XiachatApi,
  type DeviceUpgradeIntent,
  type DeviceUpgradeStatus,
  type MachineAgentCredential,
  type ObservedAgentState,
} from "./api.js";
import { discoverAgents, syncAgentPermissionConfig, type AgentInfo } from "./agents.js";
import { AgentCliInfoProbe } from "./agent-runtime-info.js";
import {
  findPermissionEntry,
  loadPermissionSnapshot,
  mergePermissionSnapshot,
  parseControlPermissions,
  permissionSignature,
  writePermissionSnapshot,
  type PermissionSnapshot,
} from "./agent-permissions.js";
import { DEFAULT_SERVER_URL, machineId, defaultAnsweredTurnsPath, defaultProcessedUidsPath, defaultUpgradeInflightPath } from "./config.js";
import { stateHome } from "./paths.js";
import { agentNameFromRcUser, ensureOpencodeInstalled, opsScopeAgentName, OPS_AGENT_NAME, setupOpsWorkdir } from "./ops.js";
import { readOpsScopeSync } from "./ops-scope.js";
import {
  ALLOW_DUPLICATE_SUPERVISOR_ENV,
  clearSupervisorLock,
  clearSupervisorState,
  createDaemon,
  defaultDaemonPaths,
  findLiveSupervisor,
  formatDaemonStatus,
  readSupervisorLockOwner,
  readSupervisorState,
  supervisorSpawnArgv,
  WATCHDOG_INTERVAL_MINUTES,
  WATCHDOG_TASK_NAME,
  writeSupervisorLock,
  writeSupervisorState,
  type Daemon,
  type DaemonPaths,
} from "./daemon.js";
import { installPaths, isSeaExecutable, upgradeTargetPath } from "./install.js";
import {
  applyStagedUpdate,
  assetNameForPlatform,
  checkForUpdate,
  compareVersions,
  healInstall,
  stageUpdate,
  stageUpdateFromMirrors,
  type FetchLike,
} from "./self-update.js";
import { cliVersion } from "./version.js";

// Deterministic per (ticket, machine): a retried claim after a lost
// response reuses the same key, so the server deduplicates instead of
// answering a misleading 409 "another device". Different machines derive
// different keys.
export function pairIdempotencyKey(ticket: string, mid: string): string {
  return `idem-${createHash("sha256").update(`${ticket}:${mid}`).digest("hex").slice(0, 24)}`;
}

/**
 * Dual-read of a renamed variable: the new (`AGENTSBB_*`) name wins, the legacy
 * (`CLAWMESSENGER_*`) name answers when the new one is absent.
 *
 * A legacy supervisor / watchdog spawned by an old install passes only the old
 * names, so every read has to fall back.
 * TODO(rebrand-retire): 双读过渡，移除于 v1.6+
 */
function envVal(env: NodeJS.ProcessEnv, name: string): string | undefined {
  return envCompat(name.replace(/^AGENTSBB_/, ""), env);
}

/**
 * 是否允许并排跑第二份 supervisor（见 ALLOW_DUPLICATE_SUPERVISOR_ENV）。
 * 默认不允许 —— 两份 supervisor 会派生完全相同的融云节点 id。
 */
export function allowDuplicateSupervisor(env: NodeJS.ProcessEnv = process.env): boolean {
  const raw = (envVal(env, ALLOW_DUPLICATE_SUPERVISOR_ENV) ?? "").trim().toLowerCase();
  return raw === "1" || raw === "true" || raw === "yes" || raw === "on";
}

/**
 * per-agent 运维子进程的作用域（supervisor 拉起 ops@<agentRC> 时注入）。
 *
 * 为什么要有它：运维子进程和它服务的 agent 由同一个 supervisor 拉起，但它
 * **不是**这台机器的主人 —— 同一台机器上还挂着别的账号的智能体。运维助手
 * 通过 `agentsbb` 命令操作设备，如果允许它跑整机级的 stop/restart，
 * 一次「帮我上下线」就会把别人的智能体一起拉下来。作用域存在即代表「只准
 * 动自己那一个账号」，CLI 因此在命令层直接拒绝连坐整机的动作。
 */
// TODO(rebrand-retire): 双读过渡，旧名 CLAWMESSENGER_OPS_SCOPE 移除于 v1.6+
export const OPS_SCOPE_ENV = "AGENTSBB_OPS_SCOPE";

/**
 * 「我是 supervisor 拉起来的子进程」标记（supervisor 的 launch() 注入）。
 *
 * 为什么需要：`agentsbb stop` 停的是 supervisor —— 而 agent 子进程就是
 * supervisor 的孩子。子进程自己执行 stop，等于当场把自己的父进程连根拔掉：
 * 命令还没返回，承载这一轮的进程已经没了，于是**失败/取消终帧永远发不出去**，
 * 前端只看到「正在思考」一直转圈（2026-10-20 11:33 的现场：运维助手执行
 * `agentsbb stop`，整台设备的智能体全部下线，气泡卡在 3m42s）。
 *
 * 这个标记只在 supervisor 拉起的子进程里存在：用户在终端手敲 stop 不受影响。
 */
// TODO(rebrand-retire): 双读过渡，旧名 CLAWMESSENGER_SUPERVISED 移除于 v1.6+
export const SUPERVISED_ENV = "AGENTSBB_SUPERVISED";

export function isSupervisedChild(env: NodeJS.ProcessEnv = process.env): boolean {
  return (envVal(env, SUPERVISED_ENV) ?? "").trim() === "1";
}

/**
 * 「我是运维子进程」标记（supervisor 对内置 ops agent 注入）。
 *
 * 与 OPS_SCOPE_ENV 的分工：per-agent ops 的作用域是**进程级**（启动参数
 * `--ops-suffix` 派生），机器级 ops 没有固定对象，作用域按**轮次**落盘
 * （见 ops-scope.ts）。命令层需要区分这两种情况 —— 只有确认自己是 ops 子
 * 进程，才去读那份逐轮变化的 scope.json；用户在终端手敲 `agentsbb stop`
 * 时不能被上一轮运维的作用域连坐。
 */
// TODO(rebrand-retire): 双读过渡，旧名 CLAWMESSENGER_OPS_AGENT 移除于 v1.6+
export const OPS_AGENT_ENV = "AGENTSBB_OPS_AGENT";

export function isOpsChild(env: NodeJS.ProcessEnv = process.env): boolean {
  return (envVal(env, OPS_AGENT_ENV) ?? "").trim() === "1";
}

/**
 * 托管子进程里执行整机 stop/restart 的拒绝文案。
 *
 * 与运维作用域（OPS_SCOPE_ENV）不同，这条**对所有 agent 都成立**：不管是不是
 * 运维助手，只要这一轮正跑在被 stop 的那个 supervisor 下面，命令一执行就会
 * 杀掉自己。宁可让模型拿到一句明确的拒绝，也不要让用户对着转圈的气泡等。
 */
export function supervisedSelfKillRejection(
  action: "stop" | "restart" | "update",
  env: NodeJS.ProcessEnv = process.env,
): string | null {
  if (!isSupervisedChild(env)) return null;
  if (action === "update") {
    // update 与 stop/restart 不同：它可以只交换不重启，所以这里不是「拒绝」，
    // 而是「把重启这一步交给设备下次启动」—— 新版仍然会到位，这一轮也还能回话。
    return "\n`agentsbb update` 在智能体进程里执行时不重启 supervisor（重启会把这一轮连同回复一起杀掉）。"
      + "\n新版已换到磁盘上，设备下次启动 / 看门狗拉起时就跑新版；"
      + "要立刻生效，请在设备本机的终端执行 `agentsbb restart`。";
  }
  return `\`agentsbb ${action}\` 不能在智能体自己的进程里执行：它会停掉拉起本轮的 supervisor，`
    + "把这一轮连同回复一起杀掉（前端将一直停在「正在思考」）。\n"
    + "要停整台设备，请在设备本机的终端（不在智能体会话里）执行；只想让某个智能体上下线，"
    + "用 `agentsbb agent stop|start <name>`。";
}

export function opsScope(env: NodeJS.ProcessEnv = process.env): string {
  // per-agent ops：进程级作用域，启动参数派生，优先级最高。
  const fromEnv = (envVal(env, OPS_SCOPE_ENV) ?? "").trim();
  if (fromEnv) return fromEnv;
  // 机器级 ops：作用域按轮次写进 scope.json（见 ops-scope.ts），只有确认
  // 自己是 ops 子进程才读 —— 否则终端里手敲命令会被上一轮运维的 scope 连坐。
  if (isOpsChild(env)) return readOpsScopeSync();
  return "";
}

/**
 * 整机级动作（stop / restart）在运维作用域内要给的拒绝文案；不在作用域内
 * 返回 null（普通用户与管理员不受影响）。
 */
export function wholeMachineActionRejection(
  action: "stop" | "restart",
  env: NodeJS.ProcessEnv = process.env,
): string | null {
  const scope = opsScope(env);
  if (!scope) return null;
  if (action === "stop") {
    return `运维助手只负责本账号（${scope}），不能整机下线：\`agentsbb stop\` 会把本机所有智能体一起停掉。\n`
      + "恢复本账号在线请用 `agentsbb start`（幂等，不会动已运行的智能体）；确实要整机下线，请在虾说设备页操作。";
  }
  return `运维助手只负责本账号（${scope}），不能整机重启：\`agentsbb restart\` 会连本机其他智能体一起重启。\n`
    + "确实需要整机重启时，先用 `agentsbb restart --all-agents`，并先向用户确认影响范围。";
}

/** 运维作用域内要求操作别的智能体时的拒绝文案（本地拦一道，服务端还有一道）。 */
export function opsScopeTargetRejection(scopeAgent: string, target: string): string {
  return `运维助手只负责 ${scopeAgent} 这一个账号，不能操作 ${target}。\n`
    + "其他智能体的启停请在对应账号的运维会话里处理。";
}

/**
 * 运维作用域内的 `status` 只暴露本账号那一条。
 *
 * 模型的回复常常是直接抄命令输出 —— 只要它看得见别的 agent，就迟早会顺着
 * 名单去「顺手检查/修一下」。这台机器上还有谁的智能体在跑，不归它知道，
 * 所以清单在命令层就砍掉，而不是靠提示词劝。
 */
export function scopeDaemonReport<T extends { agents: string[] }>(report: T, scope: string): T {
  const scopedId = scope.trim();
  if (!scopedId) return report;
  // 作用域可能是 per-agent ops 的融云 id，也可能是机器级 ops 逐轮落盘的
  // agent 名（见 ops-scope.ts）：两者都要能收敛到「只看得到自己」。
  const agentName = opsScopeAgentName(scopedId);
  const own = new Set<string>([`ops@${scopedId}`]);
  if (agentName) {
    own.add(agentName);
    own.add(`ops@${agentName}`);
  }
  return { ...report, agents: report.agents.filter((agent) => own.has(agent)) };
}

export interface BuildProgramOpts {
  keystore: Keystore;
  apiFactory: (serverUrl: string) => XiachatApi;
  stdout: NodeJS.WriteStream;
  // Injectable for tests; defaults to the machine-id minted next to the
  // keystore (see config.ts machineId).
  machineId?: () => string;
  // Injectable for tests; defaults to ensureOpencodeInstalled. Called on bind
  // (pair) and at supervisor start so a device that lacks opencode installs it.
  ensureOpencode?: () => Promise<unknown>;
  // Injectable for tests; defaults to child_process.spawn.
  spawnChild?: typeof spawn;
  // Injectable for tests; defaults to discoverAgents (a real PATH scan). The
  // supervisor skips any bound agent whose CLI is not installed, so a test
  // exercising a bound agent set must not depend on what the host happens to
  // have on PATH — on a bare CI runner nothing is installed and every agent is
  // skipped, ending in "none of the bound agent CLIs is available".
  discoverAgents?: (opts: { extraPath?: string }) => Promise<AgentInfo[]>;
  // Injectable for tests; defaults to registering the supervisor's shutdown on
  // process SIGINT/SIGTERM.
  onSupervisorSignal?: (shutdown: () => void) => void;
  // Injectable for tests; the supervisor's start/stop poll cadence. Tests need
  // it short because the interval is registered before they install fake
  // timers, so advancing the fake clock would never fire it.
  supervisorControlPollMs?: number;
  // Injectable for tests; how long `pair` waits between device-authorization
  // polls. Defaults to the interval the server returned (2s). Tests must not
  // wait on a real clock.
  devicePollMs?: number;
  // Injectable for tests; defaults to setTimeout-backed sleep. Same reason as
  // devicePollMs: the device-code poll loop is a real-time wait.
  sleep?: (ms: number) => Promise<void>;
  // Injectable for tests; defaults to a real cross-platform supervisor daemon.
  daemon?: Daemon;
  // Injectable for tests; the state/pid files the supervisor writes about itself
  // (default: ~/.agentsbb). Must agree with whatever `daemon` above uses.
  daemonPaths?: DaemonPaths;
  // Injectable for tests; defaults to acquireSupervisorLock (loopback port
  // singleton). Tests substitute an in-memory fake so parallel test processes
  // don't collide on the real port.
  acquireLock?: (port: number, paths?: DaemonPaths) => Promise<SupervisorLock | null>;
  /**
   * Injectable for tests; how `__relaunch`硬杀一个不肯退出的旧 supervisor
   * （默认 taskkill /T /F 或 SIGKILL）。测试里绝不能碰真实进程。
   */
  killPid?: (pid: number) => { ok: boolean; detail?: string };
  /** Injectable for tests; 「这个 pid 还活着吗」（默认 processAlive）。 */
  pidAlive?: (pid: number) => boolean;
  /**
   * Injectable for tests; shutdown 之后多久强退（默认在安装版 exe 里是
   * SHUTDOWN_HARD_EXIT_MS，测试与 `node bin.ts run` 下是 0 = 不装兜底）。
   */
  shutdownGraceMs?: number;
  // Injectable for tests; overrides the CLI version the supervisor reports for
  // itself (defaults to cliVersion(), which is the build-time injected value).
  version?: string;
  // Injectable for tests; the platform/arch the upgrade branch decides for.
  platform?: string;
  arch?: string;
  // Injectable for tests; how long the device must have been quiet before an
  // upgrade may restart it (see SUPERVISOR_UPGRADE_IDLE_MS).
  upgradeIdleMs?: number;
  // Injectable for tests; how many consecutive quiet polls are required
  // (see SUPERVISOR_UPGRADE_QUIET_POLLS).
  upgradeQuietPolls?: number;
  // Injectable for tests; the fetch used to pull a release asset from the
  // mirrors handed out by the server (supervisor-driven upgrades).
  upgradeFetch?: UpgradeFetch;
  /**
   * Injectable for tests; the fetch the manual `update` command uses for both the
   * release lookup and the asset download. 与上面的 upgradeFetch 分开：一个是
   * supervisor 按服务端指令升级，一个是人工敲命令，测试要分别断言。
   */
  updateFetch?: FetchLike;
  // Injectable for tests; replaces the detached `__relaunch` helper spawn.
  relaunch?: (target: string, waitPid: number, passthroughArgs?: string[]) => void;
  // Injectable for tests; where the in-flight upgrade bookkeeping file lives.
  upgradeInflightPath?: string;
  // Injectable for tests; the installed exe path the upgrade swaps in place
  // (defaults to installPaths(...).target for the current platform).
  upgradeTarget?: string;
  /**
   * supervisor 自己的启动参数里要原样交给新 supervisor 的部分（`--model x`）。
   * 默认从 `process.argv.slice(2)` 剥出 `run` 之后的那一段。
   */
  passthroughArgs?: string[];
  /**
   * `__relaunch` 放锁之后等新 supervisor 报「锁到手」的上限。真实值 10s；
   * 测试注入一个很小的值，否则「永远不 ready」的用例会真的等 10 秒。
   */
  relaunchReadyMs?: number;
  /** 见 RELAUNCH_ALIVE_MS；测试注入很小的值以免每条用例真等 1 秒。 */
  relaunchAliveMs?: number;
  /**
   * 注入登录自启脚本的模板刷新（`Daemon.refreshStartupScript`）。
   *
   * 生产路径由真 exe 自己调（见 run 分支里的 isSeaExecutable 判据）；测试注入一个
   * 桩函数，既不用碰真实 APPDATA，也能断言「启动时确实检查过」。
   */
  refreshStartupScript?: () => Promise<{ updated: boolean; path: string; reason?: string } | null>;
  /**
   * 确保崩溃看门狗就位（`Daemon.ensureWatchdog`）。与上一个注入点同理：只有真的
   * 安装版 exe 才该去动系统计划任务，`node bin.ts run` 不该碰用户机器。
   */
  ensureWatchdog?: () => Promise<{ created: boolean; reason?: string }> | null;
  /**
   * 常驻自愈是否就位（`Daemon.serviceHealth`）。生产路径由真 exe 自己调；
   * `node bin.ts run` 与测试注入桩函数 —— 这个探测会起 `schtasks` 子进程，
   * 测试里不该碰用户机器。
   */
  serviceHealth?: () => { ready: boolean; detail: string } | null;
  /**
   * 各 agent CLI 的路径/版本探测器（见 agent-runtime-info.ts）。默认按 6 小时
   * TTL 落盘缓存、后台刷新；测试注入以便断言上报字段而不真的起 `--version`。
   */
  agentCliInfoProbe?: AgentCliInfoProbeLike;
}

/** AgentCliInfoProbe 的结构子集（注入用，避免测试依赖具体实现类）。 */
export interface AgentCliInfoProbeLike {
  snapshot: () => Map<string, { agent: string; cliPath: string; cliVersion: string }>;
  refresh: (agents: string[], opts?: { force?: boolean }) => void;
}

/** 升级资产下载用的 fetch（self-update.ts 的 FetchLike，测试可替换）。 */
export type UpgradeFetch = FetchLike;

/**
 * supervisor 单例锁：一个监听中的回环端口，随进程生死由 OS 释放。
 */
export interface SupervisorLock {
  release(): void;
}

/**
 * 第二道单例防线（第一道是 daemon 的 pid 文件检查 findLiveSupervisor）。
 *
 * pid 文件防线拦不住「活着但没登记」的孤儿 supervisor：强杀、沙箱回收
 * 拉起方进程等场景会让 pid 文件指向死进程，而真正的旧 supervisor 还活着
 * （2026-10-20 现场：13:23 的后台树与 18:38 的前台 `run` 并存两小时，同一
 * 条私聊被两套 ops 子进程各答一遍，chat_stop 只能停掉其中一套）。端口锁
 * 不依赖任何文件状态的准确性：绑不上 127.0.0.1:port 就是有另一份在跑。
 *
 * 只在 supervisor 模式（不带 --agent）获取；agent 子进程由 supervisor
 * 拉起，天然共享租约。EADDRINUSE 之外的绑定失败（如权限）只告警不放行
 * 拦截 —— 可用性优先，pid 文件防线仍在。
 */
export const SUPERVISOR_LOCK_PORT = 41307;

/**
 * `__relaunch` 强杀旧 supervisor 之后，再给它多久消失。
 *
 * SIGKILL/TerminateProcess 是**异步**生效的：返回成功不等于进程已经不在。
 * 这段时间太短会在旧进程还占着端口时抢锁失败（升级变成失败），太长则拖慢
 * 一次本来十几秒就该完成的升级。10 秒足够 OS 回收一个已被 SIGKILL 的进程。
 */
export const RELAUNCH_FORCE_KILL_GRACE_MS = 10_000;

/**
 * shutdown 之后允许进程自然退出的宽限；到点还没退就强退。
 *
 * 8 秒是个折中：够子进程收完 SIGTERM、够 keep-alive socket 走完关闭握手，
 * 又远小于 `__relaunch` 的 60 秒等待窗口 —— 强退必须发生在接力判定超时之前，
 * 否则兜底就没有意义了。
 */
export const SHUTDOWN_HARD_EXIT_MS = 8_000;

/**
 * 升级接力时，新 supervisor 等父进程放掉端口锁的上限（毫秒）。
 *
 * 为什么需要：__relaunch 现在是「拿锁 → spawn → 确认站起来 → 放锁」。父进程握着
 * 锁的那几毫秒里，新进程去绑 127.0.0.1:41307 必然 EADDRINUSE，而
 * acquireSupervisorLock **不做重试** —— 于是它一启动就自杀（静默离线）。反过来
 * 先放锁再 spawn，release 与 spawn 之间又会留出窗口让第三份进程抢先。
 * 这个环境变量只由 __relaunch 传给子进程，其余入口一律 0（保持原来的严格语义）。
 */
// TODO(rebrand-retire): 双读过渡，旧名 CLAWMESSENGER_LOCK_WAIT_MS 移除于 v1.6+
export const RELAUNCH_LOCK_WAIT_ENV = "AGENTSBB_LOCK_WAIT_MS";

/** __relaunch 交给新进程的等待窗口。 */
export const RELAUNCH_LOCK_WAIT_MS = 15_000;

/**
 * `__relaunch` 放锁之后等新 supervisor 交回「锁已到手」的上限。
 *
 * 必须大于 {@link RELAUNCH_LOCK_WAIT_MS} 的一半、且给子进程留出启动时间：子进程
 * 启动本身要几百毫秒（SEA 解包 + 读凭据），它在锁上的重试预算另有 15s。10s 是
 * 「够长到不会误判、够短到父进程不留垃圾」的折中。
 */
export const RELAUNCH_READY_MS = 10_000;

/**
 * spawn 之后观察「有没有立刻死掉」的窗口。
 *
 * 只需要抓住「exe 起不来就退」这类瞬时失败：进程在 spawn 成功那一刻就已经存在，
 * 真正的存活证据是子进程自己交回的 ready（{@link RELAUNCH_READY_MS}）。窗口给
 * 1s —— 足够覆盖慢机器的启动抖动，又不至于让父进程一直捏着端口锁。
 */
export const RELAUNCH_ALIVE_MS = 1_000;

/**
 * 新 supervisor 拿到端口锁之后写这个文件，`__relaunch` 用它当**交接成功的正向证据**。
 *
 * 为什么不能只看「子进程还活着」：活着只说明进程没崩，不说明它绑上了端口。父进程
 * 在自己还握着锁的时候看到「活着」就放锁并宣告成功，等于宣告了一件没发生的事 ——
 * 一旦子进程其实还在等锁或者稍后才死，设备就是「磁盘已换新、但没有 supervisor」，
 * 而且没有任何痕迹（审查报告 B1）。所以判据改成子进程自己写出来的「我持有锁」。
 */
// TODO(rebrand-retire): 双读过渡，旧名 CLAWMESSENGER_RELAUNCH_READY 移除于 v1.6+
export const RELAUNCH_READY_ENV = "AGENTSBB_RELAUNCH_READY";

/** 解析 {@link RELAUNCH_LOCK_WAIT_ENV}；非正整数一律当作 0（不放宽）。 */
export function relaunchLockWaitMs(
  raw: string | undefined = envVal(process.env, RELAUNCH_LOCK_WAIT_ENV),
): number {
  const parsed = Number.parseInt(raw ?? "", 10);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : 0;
}

export async function acquireSupervisorLock(
  port: number = SUPERVISOR_LOCK_PORT,
  paths?: DaemonPaths,
): Promise<SupervisorLock | null> {
  const server = createNetServer();
  return await new Promise<SupervisorLock | null>((resolve, reject) => {
    server.once("error", (err: NodeJS.ErrnoException) => {
      if (err.code === "EADDRINUSE") {
        resolve(null);
        return;
      }
      reject(err);
    });
    server.listen(port, "127.0.0.1", () => {
      server.removeAllListeners("error");
      // 监听 socket 只作租约，不接收连接。
      // 拿到锁的同时登记持有者 PID：这份登记只由持锁进程写、随 release 删，
      // start 的失败路径不会碰它（pid/state 会被清）。stop/status 靠它发现
      // 「有锁无登记」的孤儿 supervisor（见 daemon.readSupervisorLockOwner）。
      if (paths) writeSupervisorLock(paths, process.pid);
      resolve({
        release: () => {
          server.close();
          if (paths) clearSupervisorLock(paths, process.pid);
        },
      });
    });
  });
}

/**
 * 进程是否还活着（跨平台）：`kill(pid, 0)` 只做存在性与权限检查，不真的发信号。
 * EPERM 表示「存在但没权限」，对升级接力来说等于还活着（保守：宁可不启动）。
 */
export function processAlive(pid: number): boolean {
  if (!Number.isFinite(pid) || pid <= 0) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch (err) {
    return (err as NodeJS.ErrnoException).code === "EPERM";
  }
}

/**
 * 强杀一个「收到 shutdown 却不退出」的旧 supervisor。
 *
 * 为什么需要它 —— 优雅退出的前提是「事件循环能空」。历史上它并不总能空
 * （1.3.22/1.3.23 的端口锁只 listen 不 close，见 run 里的 release），于是
 * SIGTERM 之后子进程停了、定时器清了、状态文件也写了，进程本身却一直在。
 * 升级接力那边等满 60 秒就**放弃启动新版**，设备从此变成「跑着已被删除的
 * inode、不再轮询、页面永远 pending」的僵尸 —— 比直接失败更难查。
 *
 * 此刻旧进程已经在 stopping 状态、不再派发，强杀是安全的；真正的风险是留下
 * 两份 supervisor 同时登录同一批融云节点互相踢线，所以调用方必须先确认它
 * 真的没了才拉起新版。
 */
export function forceKillPid(
  pid: number,
  platform: NodeJS.Platform = process.platform,
): { ok: boolean; detail?: string } {
  if (!Number.isFinite(pid) || pid <= 0) return { ok: false, detail: `invalid pid ${pid}` };
  try {
    if (platform === "win32") {
      // /T 收整棵进程树；Node 的 process.kill 在 Windows 上做不到这一点。
      const res = spawnSync("taskkill", ["/PID", String(pid), "/T", "/F"], {
        stdio: "ignore",
        windowsHide: true,
      });
      if (res.error) return { ok: false, detail: res.error.message };
      // taskkill 对「已经没了」的 pid 返回非 0；那不是失败，交给调用方用
      // processAlive 复核（这里只报真正执行不下去的情况）。
      return { ok: true };
    }
    process.kill(pid, "SIGKILL");
    return { ok: true };
  } catch (err) {
    const code = (err as NodeJS.ErrnoException).code;
    // ESRCH = 已经在退出路上/已经没了，按成功处理。
    if (code === "ESRCH") return { ok: true };
    return { ok: false, detail: err instanceof Error ? err.message : String(err) };
  }
}

/**
 * 从 supervisor 自己的 argv 里取出要原样交给新 supervisor 的部分。
 *
 * `process.argv` 在 SEA 与 `node bin.ts` 下都是 `[execPath, (entry), ...cliArgs]`，
 * cliArgs 的第一个是子命令 `run`；helper 自己会补 `run`，所以剥掉它再透传
 * （`--model x` 必须活下来，否则升级一次就静默换了模型，见审查报告 M3）。
 */
export function supervisorPassthroughArgs(cliArgs: string[]): string[] {
  const rest = cliArgs[0] === "run" ? cliArgs.slice(1) : [...cliArgs];
  return rest.filter((arg) => typeof arg === "string" && arg.length > 0);
}

/** 解析 `__relaunch --args` 里的 JSON 数组；坏输入当作「没有额外参数」。 */
export function parsePassthroughArgs(raw: string | undefined): string[] {
  if (!raw) return [];
  try {
    const parsed: unknown = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    return parsed.filter((item): item is string => typeof item === "string");
  } catch {
    return [];
  }
}

/**
 * 等一个刚 spawn 的子进程「没有立刻死掉」。
 *
 * 参数名带 `Ms` 是刻意的：这里曾经是 `(pid, sleep, attempts = 15, intervalMs = 200)`，
 * 调用方写了 `3_000` 想表达「3 秒」，实际是 3000 次 × 200ms = 10 分钟，于是父进程
 * 一直握着端口锁等子进程、子进程在等锁超时后自杀，每次远程升级都以「设备离线」收尾
 * （审查报告 B1）。**不要再引入位置参数语义靠记的接口。**
 *
 * 语义：进程立刻死 → 立刻返回 false（不空等）；活满整个窗口 → true。注意 true 只
 * 代表「没崩」，不代表它拿到了端口锁 —— 那个判据在 {@link waitForRelaunchReady}。
 */
export async function waitForAliveFor(
  pid: number | undefined,
  sleep: (ms: number) => Promise<void>,
  timeoutMs: number,
  intervalMs = 200,
): Promise<boolean> {
  if (!pid) return false;
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    if (!processAlive(pid)) return false;
    if (Date.now() >= deadline) return true;
    await sleep(intervalMs);
  }
}

/** `__relaunch` 与新版 supervisor 之间的交接凭据。 */
export interface RelaunchReady {
  pid: number;
  /** 新 supervisor 是否真的持有端口锁（false 只在绑定异常被放宽时出现）。 */
  locked: boolean;
  at: string;
}

/**
 * 新 supervisor 在**拿到端口锁之后**调用：往通道文件里写「我持有锁」。
 *
 * 没有指定通道（普通启动、开机自启、人手 `run`）时是零开销的空操作 —— 这个协议
 * 只为升级接力存在。
 */
export function signalRelaunchReady(locked: boolean, env: NodeJS.ProcessEnv = process.env): boolean {
  const target = envVal(env, RELAUNCH_READY_ENV);
  if (!target) return false;
  try {
    mkdirSync(path.dirname(target), { recursive: true });
    const payload: RelaunchReady = { pid: process.pid, locked, at: new Date().toISOString() };
    writeFileSync(target, `${JSON.stringify(payload)}\n`, { mode: 0o600 });
    return true;
  } catch {
    // 写不进通道文件不能影响 supervisor 本体运行。
    return false;
  }
}

/**
 * 等新 supervisor 交回「锁已到手」。返回 null 表示窗口内没等到。
 *
 * 必须校验 `pid`：通道文件是上一轮可能残留的，父进程 spawn 之前已经删过一次，
 * 这里再按 pid 兜一遍，避免把「上一轮的 ready」当成本轮的成功。
 */
export async function waitForRelaunchReady(
  readyPath: string,
  pid: number | undefined,
  sleep: (ms: number) => Promise<void>,
  timeoutMs: number,
  intervalMs = 100,
): Promise<RelaunchReady | null> {
  if (!pid) return null;
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    try {
      const parsed = JSON.parse(readFileSync(readyPath, "utf8")) as Partial<RelaunchReady>;
      if (parsed.pid === pid) {
        return { pid, locked: parsed.locked !== false, at: String(parsed.at ?? "") };
      }
    } catch {
      // 还没写 / 写了一半：下一轮再读。
    }
    if (Date.now() >= deadline) return null;
    await sleep(intervalMs);
  }
}

/** `__relaunch` 的各种失败都要留痕：设备离线且零痕迹是最难查的那种故障。 */
export interface RelaunchFailure {
  target: string;
  args: string[];
  /** 哪个分支失败的（pid_timeout / port_held / target_missing / not_started）。 */
  reason: string;
  detail?: string;
  at: string;
}

/** 交接通道文件放在安装目录旁（与 target 同处，测试里就是临时目录）。 */
export function relaunchReadyPath(target: string): string {
  return path.join(path.dirname(target), "relaunch-ready.json");
}

/**
 * helper 的 stdout/stderr 落到 `<安装目录>/relaunch.log`，返回 fd（失败返回 null）。
 *
 * 这是「新 supervisor 起来后到底报了什么」唯一的落地处：原来 helper 用
 * `stdio: "ignore"`，子进程一死就什么都不剩，运维只能看到「设备离线」。
 */
export function openRelaunchLog(target: string): number | null {
  try {
    const file = path.join(path.dirname(target), "relaunch.log");
    mkdirSync(path.dirname(file), { recursive: true });
    return openSync(file, "a");
  } catch {
    return null;
  }
}

/** 失败标记文件放在 state 目录（`~/.agentsbb`），与 supervisor 状态同处。 */
export function relaunchFailureMarkerPath(): string {
  // 与 daemon 的 state 目录同一个约定：CLAWMESSENGER_HOME 可以整体挪走（测试、
  // 多实例调试）。marker 必须跟着走，否则测试会往真实家目录里写文件。
  // 与 daemon 的 state 目录同一个约定：AGENTSBB_HOME 可以整体挪走（测试、
  // 运维），双读兜住旧 supervisor 传旧名的过渡期。
  // TODO(rebrand-retire): 双读过渡，移除 CLAWMESSENGER_HOME 于 v1.6+
  const stateDir = process.env.AGENTSBB_HOME
    ?? ((process.env.CLAWMESSENGER_HOME || stateHome()) || path.dirname(defaultUpgradeInflightPath()));
  return path.join(stateDir, "relaunch-failed.json");
}

/**
 * 留一个失败标记，别让设备静默离线且无人知晓。
 *
 * 写入点覆盖**所有**失败分支（原来只有一支写了），读取点在 supervisor 下次启动时
 * （{@link consumeRelaunchFailureMarker}）—— 只有写没有读的标记等于没留痕迹。
 */
export function writeRelaunchFailureMarker(
  target: string,
  args: string[],
  reason: string,
  detail?: string,
): void {
  try {
    const marker = relaunchFailureMarkerPath();
    mkdirSync(path.dirname(marker), { recursive: true });
    const payload: RelaunchFailure = {
      target,
      args,
      reason,
      ...(detail ? { detail } : {}),
      at: new Date().toISOString(),
    };
    writeFileSync(marker, `${JSON.stringify(payload)}\n`, { mode: 0o600 });
  } catch {
    // 写标记失败不能反过来把 helper 弄崩。
  }
}

/**
 * supervisor 启动时把上一轮留下的失败标记读出来（打到 stderr，进 supervisor.log）
 * 然后删掉。闭环：`__relaunch` 写 → 下次启动读 → 人工/日志能看到「上次接力失败在
 * 哪一步」，而不是只剩一句「设备怎么离线了」。
 */
export function consumeRelaunchFailureMarker(
  onFound: (failure: RelaunchFailure) => void,
  markerPath: string = relaunchFailureMarkerPath(),
): RelaunchFailure | null {
  let failure: RelaunchFailure | null = null;
  try {
    failure = JSON.parse(readFileSync(markerPath, "utf8")) as RelaunchFailure;
  } catch {
    return null;
  }
  try {
    onFound(failure);
  } finally {
    try {
      rmSync(markerPath, { force: true });
    } catch {
      // 删不掉就留着，下次启动还会打一遍（可接受）。
    }
  }
  return failure;
}

/**
 * 把 commander 的「控制流异常」翻译成退出码；不是 commander 抛的返回 null。
 *
 * `buildProgram` 里调了 `.exitOverride()`：测试要在同一进程里 parse，commander 不能
 * 直接 `process.exit`。代价是它改用抛 `CommanderError` 来表达「版本/帮助已打印、该
 * 正常退出了」。生产入口（bin.ts）必须把它翻译回去 —— 漏了这一步的表现是
 * `agentsbb --version` 打印正确版本却 **exit 1**，还把版本号往 stderr 再打一遍，
 * 于是发布流水线里那条 `--version == tag` 的校验永远失败（B1 修复轮发现）。
 */
export function commanderExit(err: unknown): { exitCode: number; printMessage: boolean } | null {
  const candidate = err as { code?: unknown; exitCode?: unknown; message?: unknown };
  if (typeof candidate?.code !== "string" || !candidate.code.startsWith("commander.")) return null;
  // 版本/帮助是成功路径：commander 已经把内容写进 stdout 了，再打一遍就是重复。
  const informational = candidate.code === "commander.version"
    || candidate.code === "commander.help"
    || candidate.code === "commander.helpDisplayed";
  const exitCode = typeof candidate.exitCode === "number" ? candidate.exitCode : informational ? 0 : 1;
  return { exitCode: informational ? 0 : exitCode, printMessage: !informational };
}

export function buildProgram(opts: BuildProgramOpts): Command {
  const program = new Command();
  const version = opts.version ?? cliVersion();
  program
    .name("agentsbb")
    .description("User-device agent CLI over RongCloud IM")
    // 版本号来自 version.ts：构建期由 scripts/build-exe.mjs 用 esbuild
    // --define 注入（等价于 Go 的 -ldflags -X），没注入时退回与 package.json
    // 手工同步的字面量（version.test.ts 盯着两者一致）。SEA 打包后读不到外部
    // package.json，所以不能靠读文件。
    // 这个值会被 supervisor 上报给服务端，管理端「exe 版本」列与「是否可升级」
    // 都以它为准 —— 报错了设备就会永远显示「可升级」或永远升不上去。
    .version(version)
    // Tests parse this program in-process; commander would otherwise
    // process.exit on missing options and kill the vitest runner.
    .exitOverride();

  const daemon = opts.daemon ?? createDaemon();
  const daemonPaths = opts.daemonPaths ?? defaultDaemonPaths();

  program
    .command("register")
    .description("Register this device as a RongCloud AI node")
    .requiredOption("--name <name>", "node display name")
    .requiredOption("--ai-type <type>", "agent platform (claude, codex, opencode, ...)")
    .requiredOption("--server <url>", "Quukk server base URL")
    .option("--pairing-ticket <ticket>", "attribute the node to a workspace via pairing ticket")
    .action(async (cmdOpts: { name: string; aiType: string; server: string; pairingTicket?: string }) => {
      const api = opts.apiFactory(cmdOpts.server);
      try {
        const result = await api.register({
          name: cmdOpts.name,
          aiType: cmdOpts.aiType,
          nodeType: "ai",
          // Stable per-machine id: keeps rc_user_id (and thus node_id)
          // consistent across re-registers on one machine.
          macAddress: (opts.machineId ?? machineId)(),
          pairingTicket: cmdOpts.pairingTicket,
        });
        const creds: StoredCredentials = {
          nodeId: result.nodeId,
          token: result.token,
          credentialId: result.deviceCredentialTicket,
          serverUrl: cmdOpts.server,
        };
        opts.keystore.save(creds);
        opts.stdout.write(`registered ${result.nodeId}\n`);
      } catch (err) {
        const message = err instanceof Error ? err.message : String(err);
        if (message.includes("attribution")) {
          throw new Error(`${message}\nhint: provide --pairing-ticket (get one from your workspace admin)`);
        }
        throw err;
      }
    });

  // Shared by both pairing paths: register the machine node against the
  // session (the server attributes it to the session's workspace and
  // backfills the candidate list), then claim it for device credentials. The
  // reported agent list rides on register so the browser page can offer
  // exactly what this machine actually has.
  const registerAndClaim = async (
    api: XiachatApi,
    args: { ticket: string; server: string; name?: string; aiType: string; agents: string[] },
  ): Promise<string> => {
    try {
      const reg = await api.register({
        name: args.name ?? `${os.hostname()} ${args.aiType}`,
        aiType: args.aiType,
        nodeType: "ai",
        macAddress: (opts.machineId ?? machineId)(),
        pairingTicket: args.ticket,
        agents: args.agents,
      });
      opts.keystore.save({
        nodeId: reg.nodeId,
        token: reg.token,
        credentialId: reg.deviceCredentialTicket,
        serverUrl: args.server,
      });
      opts.stdout.write(`registered ${reg.nodeId}\n`);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      if (message.includes("attribution")) {
        throw new Error(`${message}\nhint: provide --pairing-ticket (get one from your workspace admin)`);
      }
      throw err;
    }
    const idemKey = pairIdempotencyKey(args.ticket, (opts.machineId ?? machineId)());
    const result = await api.claimPairing(args.ticket, "", idemKey);
    if (result.session?.status === "claimed" && !result.deviceSecret) {
      throw new Error("ticket already claimed by another device");
    }
    opts.keystore.save({
      nodeId: result.nodeId,
      token: "",
      credentialId: result.deviceCredentialId,
      deviceSecret: result.deviceSecret,
      serverUrl: args.server,
    });
    return result.nodeId;
  };

  program
    .command("pair")
    .description(
      "Pair this device. By default it prints a URL for browser authorization; --ticket keeps the manual ticket flow",
    )
    .option("--ticket <ticket>", "manual pairing ticket (pt_...) from the web app instead of browser authorization")
    .option("--server <url>", "Quukk server base URL", DEFAULT_SERVER_URL)
    .option("--name <name>", "node display name")
    .option("--ai-type <type>", "agent platform (claude, codex, opencode, ...)", "opencode")
    .option("--no-start", "do not start the background supervisor after authorization")
    .action(
      async (cmdOpts: {
        ticket?: string;
        server: string;
        name?: string;
        aiType: string;
        start: boolean;
      }) => {
        const api = opts.apiFactory(cmdOpts.server);
        const ensureOpencode = opts.ensureOpencode ?? ensureOpencodeInstalled;
        // opencode is the default runtime for the built-in ops (运维) agent and
        // a common default agent. Install it up front on devices that lack it
        // so it is available to bind and shows up in the reported agent list.
        // Best effort: an install failure must not block pairing.
        try {
          await ensureOpencode();
        } catch (err) {
          console.warn("opencode install failed:", err instanceof Error ? err.message : String(err));
        }
        const foundAgents = await discoverAgents({});
        const agentNames = foundAgents.map((a) => a.name);
        const pairing = {
          server: cmdOpts.server,
          name: cmdOpts.name,
          aiType: cmdOpts.aiType,
          agents: agentNames,
        };

        // Manual path: a ticket someone copied out of the web app. Unchanged
        // behaviour, including not starting the supervisor.
        if (cmdOpts.ticket) {
          const nodeId = await registerAndClaim(api, { ...pairing, ticket: cmdOpts.ticket });
          opts.stdout.write(`paired as ${nodeId}\n`);
          return;
        }

        // Device-code path: the terminal asks for a one-time session and the
        // human authorizes it in a browser. No ticket ever reaches the user.
        const device = await api.startDevicePairing({
          machineId: (opts.machineId ?? machineId)(),
          hostname: os.hostname(),
          platform: process.platform,
          agents: agentNames,
        });
        opts.stdout.write(
          [
            "",
            "请在浏览器打开以下链接，完成这台设备的接入授权：",
            "",
            `  ${device.verifyUrl}`,
            "",
            `如果页面要求输入配对码，请输入：${device.userCode}`,
            "（链接 15 分钟内有效，等待授权中…）",
            "",
          ].join("\n"),
        );
        const nodeId = await registerAndClaim(api, { ...pairing, ticket: device.ticket });
        opts.stdout.write(`paired as ${nodeId}\n`);

        const sleep = opts.sleep ?? ((ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms)));
        const intervalMs = opts.devicePollMs ?? device.intervalSeconds * 1000;
        const parsedDeadline = Date.parse(device.expiresAt);
        const deadline = Number.isFinite(parsedDeadline) ? parsedDeadline : Date.now() + 15 * 60 * 1000;
        let bound: { agent: string; nodeId: string }[] = [];
        for (;;) {
          const state = await api.pollDevicePairing(device.ticket);
          if (state.boundAgents.length > 0) {
            bound = state.boundAgents;
            break;
          }
          if (state.status === "expired" || state.status === "cancelled") {
            throw new Error("授权已过期或被拒绝，请重新运行 agentsbb pair");
          }
          if (Date.now() >= deadline) {
            throw new Error("授权已过期，请重新运行 agentsbb pair");
          }
          await sleep(intervalMs);
        }
        opts.stdout.write(`授权完成，已接入：${bound.map((b) => b.agent).join(", ")}\n`);
        if (cmdOpts.start) {
          // daemon.start is idempotent: an already-running supervisor only
          // reports itself, so re-pairing a live device is safe.
          await daemon.start({});
        }
      },
    );

  program
    .command("login")
    .description("Refresh the IM token for the stored node")
    .action(async () => {
      const creds = opts.keystore.load();
      if (!creds) throw new Error("no credentials; run agentsbb register or pair first");
      const api = opts.apiFactory(creds.serverUrl);
      const { token } = await api.refreshToken(creds.nodeId);
      opts.keystore.save({ ...creds, token });
      opts.stdout.write("token refreshed\n");
    });

  program
    .command("agents")
    .description("List agent CLIs discoverable on this machine's PATH")
    .action(async () => {
      const found = await discoverAgents({});
      // 运维作用域内只看得到自己那一个智能体：同一台机器上还有谁装了 CLI，
      // 不归它知道（见 scopeDaemonReport 的注释）。
      const scope = opsScope();
      const visible = scope ? found.filter((a) => a.name === opsScopeAgentName(scope)) : found;
      if (visible.length === 0) {
        opts.stdout.write(scope
          ? `no agent CLI found for this ops scope (${scope})\n`
          : "no agent CLIs found on PATH\n");
        return;
      }
      for (const a of visible) opts.stdout.write(`${a.name}\t${a.path}\n`);
    });

  // 按账号启停：运维助手唯一需要的「上下线」动作，不影响同机其他智能体。
  // 服务端写进与管理端同一张 control 表，supervisor 下一次轮询收敛。
  program
    .command("agent <action> [name]")
    .description("Start / stop / restart ONE agent on this device, leaving the others alone")
    .action(async (action: string, name?: string) => {
      const normalized = action.trim().toLowerCase();
      if (normalized !== "start" && normalized !== "stop" && normalized !== "restart") {
        opts.stdout.write(`unknown action '${action}'; try: start | stop | restart\n`);
        process.exitCode = 1;
        return;
      }
      // 运维子进程带着自己的节点凭据（AGENTSBB_AGENT_CREDS），普通用户
      // 走 keystore；两者都能过服务端的设备凭据校验。
      // TODO(rebrand-retire): 双读过渡，旧名 AGENTSBB_AGENT_CREDS 移除于 v1.6+
      const envCreds = process.env.AGENTSBB_AGENT_CREDS ?? process.env.AGENTSBB_AGENT_CREDS;
      // 环境凭据**不经过** Keystore.load（supervisor 派生时直接塞进 env），
      // 所以旧主域名的归一化要在这里再做一次，否则子进程会拿旧域名去连。
      const creds = (envCreds ? migrateServerUrl(JSON.parse(envCreds) as StoredCredentials) : undefined)
        ?? opts.keystore.load();
      if (!creds) {
        opts.stdout.write("not registered; run agentsbb pair first\n");
        process.exitCode = 1;
        return;
      }
      if (!creds.credentialId || !creds.deviceSecret) {
        opts.stdout.write("no device credential; run agentsbb pair on this device first\n");
        process.exitCode = 1;
        return;
      }
      const scope = opsScope();
      const scopeAgent = scope ? opsScopeAgentName(scope) : "";
      const target = (name ?? scopeAgent).trim();
      if (!target) {
        opts.stdout.write("which agent? e.g. agentsbb agent restart opencode\n");
        process.exitCode = 1;
        return;
      }
      // 本地先拦一道（服务端还会再校验一次）：per-agent 运维只能动自己那一个。
      if (scopeAgent && target !== scopeAgent) {
        opts.stdout.write(opsScopeTargetRejection(scopeAgent, target));
        process.exitCode = 1;
        return;
      }
      // 机器级 ops 且本轮还没确定对象（用户没点名、scope.json 也是空的）：
      // 不许猜。这时正确的动作是回头问用户，而不是自己挑一个目标执行 ——
      // 同机几个智能体共用这一个 ops 账号，猜错就是动了别人的东西。
      if (!scopeAgent && isOpsChild()) {
        opts.stdout.write(
          "本轮还没确定要操作哪个智能体（用户没有点名）。\n"
          + "先用一句话问用户要操作哪一个，得到明确答复后再执行 "
          + "`agentsbb agent <start|stop|restart> <name>`。\n",
        );
        process.exitCode = 1;
        return;
      }
      const api = opts.apiFactory(creds.serverUrl);
      try {
        const result = await api.setDeviceControl(
          creds.nodeId ?? "",
          creds.credentialId,
          creds.deviceSecret,
          target,
          normalized,
        );
        const verb = normalized === "stop" ? "停止" : normalized === "restart" ? "重启" : "启动";
        opts.stdout.write(
          `${result.agent}：${verb}指令已下发（version ${result.version}）。`
            + "supervisor 每 10 秒同步一次，可用 `agentsbb status` 复核。\n",
        );
      } catch (err) {
        const message = err instanceof Error ? err.message : String(err);
        // 404 有两种，别混成一句话：
        //   1) 路由根本不存在（旧服务端 / nginx），响应体不是 JSON，我们拿不到
        //      message，报错里只有 "HTTP 404"；
        //   2) 路由在，但服务端按名字找不到这个智能体（「本机没有这个智能体」），
        //      响应体带 message，报错里是 "HTTP 404: ..."。
        // 以前一律按 (1) 播报「接口未上线」，2026-10-20 12:43 那次运维就把
        // 「target 名字算错了」当成「服务端要升级」，白等了一轮。
        const serverSaid = /HTTP \d{3}: /.test(message);
        if (message.includes("HTTP 404") && !serverSaid) {
          // 服务端还没上 control/set：别让运维助手退回整机 stop（会连坐别的账号）。
          opts.stdout.write(
            "服务端还不支持按账号启停（/api/claw/device/control/set 未上线）。"
              + "请先升级服务端；临时恢复本账号在线可用 `agentsbb start`，不要用整机 stop。\n",
          );
        } else if (message.includes("HTTP 404")) {
          opts.stdout.write(
            `服务端没有找到智能体 \`${target}\`（它不在本机已绑定的清单里）。`
              + `本账号对应的名字是 \`${scopeAgent || "?"}\`；`
              + "可先用 `agentsbb agents` 核对可用名字。\n",
          );
        } else {
          opts.stdout.write(`${message}\n`);
        }
        process.exitCode = 1;
      }
    });

  program
    .command("run")
    .description(
      "Connect to RongCloud IM and dispatch agent turns. Without --agent, run every agent bound to this device (supervisor mode).",
    )
    .option("--agent <name>", "agent CLI name; must be discoverable on PATH (see agentsbb agents)")
    .option("--model <model>", "model override passed to the agent CLI")
    .option("--ops-suffix <suffix>", "ops agent only: per-agent workdir suffix (supervisor passes the served agent's RongCloud id)")
    .option("--ops-agents <list>", "ops agent only: comma-separated bound agent names; each turn is scoped to the one the user names")
    .action(async (cmdOpts: { agent?: string; model?: string; opsSuffix?: string; opsAgents?: string }) => {
      // Supervisor-spawned children carry their agent-specific credentials
      // in the environment; a plain `agentsbb run` never sees them otherwise
      // because each child overwrites nothing in the shared keystore.
      // TODO(rebrand-retire): 双读过渡，旧名 AGENTSBB_AGENT_CREDS 移除于 v1.6+
      const envCreds = process.env.AGENTSBB_AGENT_CREDS ?? process.env.AGENTSBB_AGENT_CREDS;
      // 同 agent 命令：env 凭据是旁路，旧的 `serverUrl` 在这里就地归一化（不落盘）。
      const parsedEnvCreds = envCreds ? migrateServerUrl(JSON.parse(envCreds) as StoredCredentials) : undefined;
      const creds = parsedEnvCreds ?? opts.keystore.load();
      if (!creds) throw new Error("no credentials; run agentsbb register or pair first");
      const api = opts.apiFactory(creds.serverUrl);
      if (!cmdOpts.agent) {
        // `start` 已经会拒绝重复启动，但 supervisor 还会被别的入口直接拉起：
        // 开机自启的 .vbs、守护脚本的 `-Action run`、用户在终端里手敲
        // `agentsbb run`。这些入口全部绕过 start，于是能在已有一份在跑时
        // 再起一份 —— 两份 supervisor 派生**完全相同**的融云节点 id，互相踢线
        // （设备列表一会在线一会离线），同一条私聊还会被两套各答一次
        // （重复回复）。所以 supervisor 自己必须再拦一道。
        const conflict = findLiveSupervisor(daemonPaths);
        if (conflict && conflict.pid !== process.pid && !allowDuplicateSupervisor()) {
          const agents = conflict.state?.agents.length ? `, agents: ${conflict.state.agents.join(", ")}` : "";
          opts.stdout.write(
            `another agentsbb supervisor is already running (PID ${conflict.pid}${agents}).\n` +
              "refusing to start a second one: both would log in as the same RongCloud nodes, so the\n" +
              "device would flip online/offline and every private message would be answered twice.\n\n" +
              "  stop it       : agentsbb stop\n" +
              "  or restart it : agentsbb restart\n" +
              `  start anyway  : set ${ALLOW_DUPLICATE_SUPERVISOR_ENV}=1\n`,
          );
          process.exitCode = 1;
          return;
        }
        // pid 文件查不到不等于没有：孤儿 supervisor（pid 文件被后来者覆盖指向
        // 死进程）还活着时会放行出第二套进程树。端口锁与进程同生死，兜底这道缝。
        // 是否真的拿到单例锁（__relaunch 的交接凭据要看这个值）。
        let lockHeld = false;
        // 端口锁也在这里留一份引用：**它必须跟着 shutdown 一起放掉**，见下面
        // runSupervisor 返回处的注释。以前它只进不出，于是进程永远退不掉。
        let singletonLock: SupervisorLock | null = null;
        if (!allowDuplicateSupervisor()) {
          const acquire = opts.acquireLock ?? acquireSupervisorLock;
          const lockSleep = opts.sleep ?? ((ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms)));
          let lock: SupervisorLock | null = null;
          let lockCheckError = false;
          // 升级接力出来的新 supervisor 会撞见「父进程还差几毫秒才放锁」：父进程
          // 刻意先 spawn 再 release（见 __relaunch）。这里给一段有限等待，等待期间
          // 仍按 200ms 间隔重试；普通启动（环境变量为空）走的是原来的「一次定生死」。
          const lockWaitMs = relaunchLockWaitMs();
          const lockDeadline = Date.now() + lockWaitMs;
          for (;;) {
            try {
              lock = await acquire(SUPERVISOR_LOCK_PORT, daemonPaths);
            } catch (err) {
              // 非 EADDRINUSE 的绑定失败（端口段被策略占掉、权限不足……）。
              //
              // 这条路径以前是「告警后静默放行」，而放行的代价恰恰是端口锁存在的
              // 理由：**pid 文件查不到不等于没有**（见上面 906 行的孤儿 supervisor），
              // 端口锁是唯一能证明「没有第二棵进程树」的东西。跳过它 = 同一条私聊
              // 被两套各答一遍。所以不再静默：把「没有端口锁」和后果直接写出来，
              // 让运维自己决定要不要用显式逃生阀（审查报告 R4）。
              lockCheckError = true;
              const reason = err instanceof Error ? err.message : String(err);
              console.warn("supervisor lock check failed:", reason);
              opts.stdout.write(
                `supervisor: 端口锁探测失败（${reason}）。\n` +
                  "将会在**没有**端口锁的情况下继续启动：如果另一棵进程树里还活着一份孤儿\n" +
                  "supervisor（它的 pid 文件已经指向死进程，所以上面的检查查不出来），同一条私聊\n" +
                  "会被回答两次，设备也会反复上下线。\n\n" +
                  "  find and stop it: agentsbb stop (or kill the stale agentsbb.exe processes)\n" +
                  `  start anyway     : set ${ALLOW_DUPLICATE_SUPERVISOR_ENV}=1\n`,
              );
              break;
            }
            if (lock || lockWaitMs <= 0 || Date.now() >= lockDeadline) break;
            await lockSleep(200);
          }
          lockHeld = lock !== null;
          singletonLock = lock;
          if (!lock && !lockCheckError) {
            // 端口锁被占但 pid/state 查不到活进程 —— 这正是「有锁无登记」的孤儿。
            // lock 文件只有持锁者写，把它的 PID 直接报出来，用户就不用再手工
            // netstat + taskkill 猜哪个进程（原来那句提示只能让人对着任务管理器发呆）。
            const orphanPid = readSupervisorLockOwner(daemonPaths, opts.pidAlive ?? processAlive);
            const who = orphanPid !== null ? ` (PID ${orphanPid})` : "";
            opts.stdout.write(
              `another agentsbb supervisor is already running${who} (singleton lock held, no live pid file —\n` +
                "an orphaned supervisor from an earlier start is still alive). Refusing a second one: both\n" +
                "would log in as the same RongCloud nodes and answer every private message twice.\n\n" +
                `  stop it          : agentsbb stop${orphanPid !== null ? ` (finds PID ${orphanPid} via the port lock)` : ""}\n` +
                "  or force-kill    : taskkill /PID " + (orphanPid ?? "<pid>") + " /T /F\n" +
                `  start anyway     : set ${ALLOW_DUPLICATE_SUPERVISOR_ENV}=1\n`,
            );
            process.exitCode = 1;
            return;
          }
        }
        // 上一轮升级接力的失败标记：__relaunch 写、这里读，然后删掉。只写不读的
        // 标记等于没留痕迹 —— 设备离线时运维至少能看到「上次接力卡在哪一步」。
        // 放在守护检查之后：抢锁失败被拒的那次启动不该把证据吃掉。
        consumeRelaunchFailureMarker((failure) => {
          console.error(
            `supervisor: the previous relaunch failed (reason=${failure.reason}): ${failure.detail ?? "no detail"} ` +
              `[target=${failure.target} at=${failure.at}]`,
          );
        });
        // 存量设备磁盘上的登录脚本是**旧模板**（没有自愈块），而远程升级走的是
        // spawn `target run`，不会重写 VBS —— 不在这里补一刀的话，S4 对被远程升级
        // 的那批设备等于没修（审查报告 M3a）。只在真的安装版 exe 里做：`node
        // bin.ts run` 不该去动用户的开机自启脚本。
        const refreshStartup =
          opts.refreshStartupScript ??
          (isSeaExecutable(process.argv[1]) ? () => daemon.refreshStartupScript() : null);
        if (refreshStartup) {
          try {
            const refreshed = await refreshStartup();
            if (refreshed?.updated) {
              opts.stdout.write(`supervisor: refreshed ${refreshed.path} (added the self-heal block)\n`);
            }
          } catch (err) {
            // 补脚本失败不能挡住 supervisor 起来。
            console.warn("startup script refresh failed:", err instanceof Error ? err.message : String(err));
          }
        }
        // 崩溃看门狗同理：存量 Windows 设备是被**远程升级**升上来的，升级路径只
        // spawn `target run`，不会注册计划任务 —— 不在这里补一刀，自愈就只对新装
        // 设备生效，而现场离线的那批恰恰都是存量设备。
        //
        // 与 refreshStartup 一样只在安装版 exe 里做：`node bin.ts run` 或测试跑起来
        // 时绝不该去创建用户机器上的计划任务。
        const ensureWatchdogFn =
          opts.ensureWatchdog ?? (isSeaExecutable(process.argv[1]) ? () => daemon.ensureWatchdog() : null);
        if (ensureWatchdogFn) {
          try {
            const wd = await ensureWatchdogFn();
            if (wd?.created) {
              opts.stdout.write(
                `supervisor: installed the crash watchdog (${WATCHDOG_TASK_NAME}, every ${WATCHDOG_INTERVAL_MINUTES} min)\n`,
              );
            } else if (wd?.reason && !["not-windows", "no-logon-autostart", "already-installed"].includes(wd.reason)) {
              // 只报「本该装却没装成」的那几种，别在非 Windows 上每次启动刷一行。
              console.warn(`watchdog ensure skipped: ${wd.reason}`);
            }
          } catch (err) {
            // 补看门狗失败不能挡住 supervisor 起来。
            console.warn("watchdog ensure failed:", err instanceof Error ? err.message : String(err));
          }
        }
        // 交接凭据必须是「锁已到手」之后才写：__relaunch 用它当成功判据，
        // 提前写等于又回到「活着就算成功」的老问题（审查报告 B1）。
        // 常驻自愈的判据（安装版 exe 才有意义：`node bin.ts run` 不该去查系统计划任务）。
        const serviceHealthFn =
          opts.serviceHealth ?? (isSeaExecutable(process.argv[1]) ? () => daemon.serviceHealth() : null);
        signalRelaunchReady(lockHeld);
        await runSupervisor({
          opts,
          creds,
          api,
          model: cmdOpts.model,
          // supervisor 是唯一上报 exe 版本的进程（它是机器级进程，exe 也是
          // 机器级安装物），版本号必须从 buildProgram 传进来 —— 它自己读不到
          // commander 的 version。
          version,
          ...(opts.platform !== undefined ? { platform: opts.platform } : {}),
          ...(opts.arch !== undefined ? { arch: opts.arch } : {}),
          ...(opts.upgradeIdleMs !== undefined ? { upgradeIdleMs: opts.upgradeIdleMs } : {}),
          ...(opts.upgradeQuietPolls !== undefined ? { upgradeQuietPolls: opts.upgradeQuietPolls } : {}),
          ...(opts.upgradeFetch !== undefined ? { upgradeFetch: opts.upgradeFetch } : {}),
          ...(opts.relaunch !== undefined ? { relaunch: opts.relaunch } : {}),
          ...(opts.passthroughArgs !== undefined
            ? { passthroughArgs: opts.passthroughArgs }
            : { passthroughArgs: supervisorPassthroughArgs(process.argv.slice(2)) }),
          ...(opts.upgradeInflightPath !== undefined
            ? { upgradeInflightPath: opts.upgradeInflightPath }
            : {}),
          ...(opts.upgradeTarget !== undefined ? { upgradeTarget: opts.upgradeTarget } : {}),
          ...(opts.supervisorControlPollMs !== undefined
            ? { controlPollIntervalMs: opts.supervisorControlPollMs }
            : {}),
          ...(serviceHealthFn ? { serviceHealth: serviceHealthFn } : {}),
          // agent CLI 的路径/版本探测器：默认由 supervisor 自建（6 小时 TTL 落盘
          // 缓存），测试注入空表以避免依赖开发机装了什么。
          ...(opts.agentCliInfoProbe !== undefined
            ? { agentCliInfoProbe: opts.agentCliInfoProbe }
            : {}),
          // 不管是 `agentsbb start` 拉起的，还是用户在终端里直接 `run`，
          // supervisor 都把自己的运行状态写下来 —— 于是 status / stop 都能看到它，
          // 顺带实现「前台跑着时 start 会拒绝，避免两份 supervisor 抢同一批 agent」。
          onStarted: (agents) => {
            writeSupervisorState(
              {
                pid: process.pid,
                startedAt: Date.now(),
                execPath: process.execPath,
                cwd: process.cwd(),
                ...(cmdOpts.model ? { model: cmdOpts.model } : {}),
                agents,
              },
              daemonPaths,
            );
          },
          onStopped: () => clearSupervisorState(daemonPaths),
        });
        // 端口锁是 net.Server：**只要还 listen 着就一直占着事件循环**。
        // 不释放的话，supervisor 收完 SIGTERM、子进程全停、定时器全清、状态文件
        // 也写了，进程却永远退不掉 —— 升级接力那边等满超时判定 pid_timeout 后
        // 放弃启动新版，设备就变成「跑着已被删除的 inode、不再轮询、页面永远
        // pending」的僵尸（1.3.22 / 1.3.23 在 Windows 与 Linux 各复现一次）。
        // 关闭监听后事件循环才可能变空，正常的优雅退出才真的会退出。
        singletonLock?.release();
        singletonLock = null;
        return;
      }
      // The built-in ops agent runs on the local opencode CLI (auto-installed
      // when missing); it is never skipped by PATH discovery and runs with
      // its own ops workdir (AGENTS.md system prompt). No wall-clock turn
      // timeout: long maintenance commands run until the stall guard fires.
      let agentExecPath: string;
      let agentName: string;
      let cwd: string | undefined;
      let ensureRuntime: (() => Promise<void>) | undefined;
      // 机器级 ops 的可运维对象（见下方 --ops-agents）；非 ops 或 per-agent
      // ops 保持 undefined —— run loop 据此决定要不要启用逐轮作用域。
      let opsBoundAgents: string[] | undefined;
      if (cmdOpts.agent === OPS_AGENT_NAME) {
        const opencode = await ensureOpencodeInstalled();
        // per-agent 运维子进程（supervisor 传 --ops-suffix <agentRC>）用独立
        // workdir：opencode 的会话状态按目录隔离，共享目录会让多个 ops
        // 子进程互相踩会话文件。suffix 只能是 rc id 字符集，防目录穿越。
        let workdirOverride: string | undefined;
        if (cmdOpts.opsSuffix) {
          if (!/^[A-Za-z0-9_-]+$/.test(cmdOpts.opsSuffix)) {
            throw new Error(`invalid --ops-suffix ${JSON.stringify(cmdOpts.opsSuffix)}: only [A-Za-z0-9_-] allowed`);
          }
          workdirOverride = path.join(stateHome(), "ops", cmdOpts.opsSuffix);
        }
        // 机器级 ops 的合法运维对象集合（supervisor 从本次凭据里挑出非 ops 的
        // agent 名传进来）。per-agent ops 用不到它：它的作用域就是 opsSuffix。
        // 空数组也算「机器级」—— 那就是「一个名字都没读到」，提示词与命令层
        // 都要按「未指定对象」处理，而不是退回全机视野。
        opsBoundAgents = cmdOpts.opsSuffix
          ? undefined
          : (cmdOpts.opsAgents ?? "").split(",").map((s) => s.trim()).filter(Boolean);
        const workdir = await setupOpsWorkdir(
          workdirOverride,
          cmdOpts.opsSuffix
            ? { opsFor: cmdOpts.opsSuffix, agentName: agentNameFromRcUser(cmdOpts.opsSuffix) }
            : { boundAgents: opsBoundAgents },
        );
        agentExecPath = opencode.path;
        agentName = "opencode";
        cwd = workdir;
        // opencode is the one runtime this CLI knows how to install, so it is
        // the one that can be repaired by 「一键唤醒」 (see runtime-recovery.ts).
        ensureRuntime = async () => { await ensureOpencodeInstalled() };
      } else {
        const found = await discoverAgents({});
        const agent = found.find((a) => a.name === cmdOpts.agent);
        if (!agent) throw new Error(`agent CLI ${cmdOpts.agent} not found on PATH; run agentsbb agents`);
        agentExecPath = agent.path;
        agentName = agent.name;
        if (agent.name === "opencode") {
          ensureRuntime = async () => { await (opts.ensureOpencode ?? ensureOpencodeInstalled)() };
        }
      }
      const { startRunLoop, createImlibTransport } = await import("./run.js");
      const transport = await createImlibTransport();
      const hb = setInterval(() => {
        void api
          .heartbeat(creds.nodeId ?? "", creds.credentialId ?? "", creds.deviceSecret ?? "")
          .catch(() => {});
      }, 30_000);
      try {
        await startRunLoop({
          creds,
          api,
          transport,
          agentExecPath,
          agentName,
          // 权限身份：ops 用 opencode 执行，但豁免判定只认 "ops"（见
          // FS_GATE_EXEMPT_AGENTS）。不传就退化成执行器名，运维会被
          // 别的 agent 的 allowFs=false 连坐。
          agentIdentity: cmdOpts.agent,
          model: cmdOpts.model,
          stdout: opts.stdout,
          cwd,
          processedUidsPath: defaultProcessedUidsPath(creds.nodeId),
          answeredTurnsPath: defaultAnsweredTurnsPath(creds.nodeId),
          // 机器级 ops 的单目标作用域（见 ops-scope.ts）：每轮从消息里点名
          // 的 agent 解析出本轮对象，注入抬头并写 scope.json。per-agent ops
          // 有自己的进程级作用域（AGENTSBB_OPS_SCOPE），不传这个。
          opsBoundAgents: cmdOpts.agent === OPS_AGENT_NAME && !cmdOpts.opsSuffix ? opsBoundAgents : undefined,
          ensureRuntime,
        });
      } finally {
        clearInterval(hb);
      }
    });

  program
    .command("status")
    .description("Show stored identity and whether the supervisor is running in the background")
    .action(async () => {
      const creds = opts.keystore.load();
      if (!creds) {
        // 单独一个 "not registered" 会被读成「服务没装上」——用户在现场就是这么
        // 理解的，然后去重跑 install-service。这里直接把下一步动作写出来。
        opts.stdout.write("not registered; run agentsbb register or pair first\n");
      } else {
        opts.stdout.write(`node: ${creds.nodeId}\nserver: ${creds.serverUrl}\ntoken: ${creds.token ? "present" : "missing"}\n`);
      }
      const report = daemon.status();
      const scope = opsScope();
      opts.stdout.write(formatDaemonStatus(scope ? scopeDaemonReport(report, scope) : report, daemonPaths));
    });

  // 自更新：下载 + 校验 + 换上去 + 重启，一条命令干完。
  //
  // 为什么要拆「stage → apply → restart」三步而不是直接覆盖：运行中的 exe 在
  // Windows 上无法被覆盖（EBUSY），只能改名。所以顺序必须是
  //   1. stage：把新 exe 落到 `<target>.new-<version>`，校验 SHA256；
  //   2. apply：target → `.old-<ts>`、staged → target（两步 rename；此刻磁盘上是
  //      新版，本进程仍在跑已经映射的旧镜像）；
  //   3. restart：停 supervisor 再起 —— 新起的进程读的就是新 exe。
  // 少了第 3 步，用户看到的仍然是旧版本在干活（旧进程不会自己换镜像），
  // 以前的 `update` 就停在这里，要求人工再敲一次 `restart`。
  //
  // `--no-restart` 保留旧语义：只暂存，由 bin.ts 在下次启动时交换。
  program
    .command("update")
    .description("Download the latest build, verify it, and restart the supervisor into it")
    .option("--check", "only report whether a newer version is available")
    .option("--force", "install even when the release is not newer than this build")
    .option("--no-restart", "download and stage only; take effect on the next start")
    .action(async (cmdOpts: { check?: boolean; force?: boolean; restart?: boolean }) => {
      const current = program.version() ?? "0.0.0";
      const platform = opts.platform ?? process.platform;
      const arch = opts.arch ?? process.arch;
      const fetchImpl = opts.updateFetch ?? (fetch as unknown as FetchLike);
      const wantRestart = cmdOpts.restart !== false;
      // 暂存到**正在运行的自己**旁边，而不是 installPaths 猜出来的安装位 ——
      // 两者在 Linux 上经常不同（systemd 的 unit 指向 /usr/local/bin，installPaths
      // 指向 ~/.local/bin）。猜错的话，`update` 会兴高采烈地报「staged 1.3.x」，
      // 而每次启动去另一个目录找暂存、永远找不到，升级静默失效；下一次 update
      // 又会去改同一个错文件，问题自己不会暴露。
      // `opts.upgradeTarget` 只给测试用（生产不注入），否则单测会去改真实安装位。
      const target = opts.upgradeTarget ?? upgradeTargetPath(
        process.platform,
        process.argv[1],
        process.execPath,
        os.homedir(),
      );

      /**
       * 服务端下发的升级指令（control 轮询里的 `upgrade`）。
       *
       * 为什么需要这条兜底：正常的升级通道本来就是它 —— mirrors 里除了 GitHub
       * 直连，还有一条服务端自己的相对路径（`/api/agent/upgrade/download?...`）。
       * 国内设备连不上 GitHub 时，Release 通道必然失败，而服务端镜像一直是通的。
       * 没注册 / 服务端还没排期升级时拿不到 intent，返回 null 继续走 Release。
       */
      const serverIntent = async (): Promise<{ intent: DeviceUpgradeIntent; serverUrl: string } | null> => {
        const creds = opts.keystore.load();
        if (!creds?.credentialId || !creds.deviceSecret) return null;
        try {
          const api = opts.apiFactory(creds.serverUrl);
          const snap = await api.fetchDeviceControl(creds.nodeId, creds.credentialId, creds.deviceSecret, {
            version: current,
            platform,
          });
          return snap.upgrade ? { intent: snap.upgrade, serverUrl: creds.serverUrl } : null;
        } catch {
          return null;
        }
      };

      let staged: { version: string; asset: string; bytes: number };
      let planError: unknown = null;
      try {
        const plan = await checkForUpdate(current, platform, arch, fetchImpl);
        opts.stdout.write(`current: ${plan.currentVersion}\nlatest:  ${plan.latestVersion}\n`);
        if (plan.release.source === "cdn") {
          opts.stdout.write(
            "note: GitHub's API was unavailable (rate limit?), so the version came from the release CDN.\n" +
            "      set AGENTSBB_UPDATE_TOKEN to raise the API quota.\n",
          );
        }
        if (!plan.updateAvailable && !cmdOpts.force) {
          opts.stdout.write("already up to date\n");
          return;
        }
        if (cmdOpts.check) {
          opts.stdout.write("update available\n");
          return;
        }
        staged = await stageUpdate(plan.release, target, platform, arch, fetchImpl);
      } catch (err) {
        planError = err;
        const remote = await serverIntent();
        if (!remote) {
          throw new Error(
            `update check failed: ${err instanceof Error ? err.message : String(err)}\n` +
            "hint: no upgrade was scheduled for this device on the server either — " +
            "ask the admin page to schedule one, or set AGENTSBB_UPDATE_API / _WEB to a reachable mirror.",
          );
        }
        const { intent } = remote;
        const newer = compareVersions(intent.targetVersion, current) > 0;
        opts.stdout.write(
          `release lookup failed (${err instanceof Error ? err.message : String(err)})\n` +
          `using the server's upgrade intent: ${intent.targetVersion}\n`,
        );
        if (!newer && !cmdOpts.force) {
          opts.stdout.write("already up to date\n");
          return;
        }
        if (cmdOpts.check) {
          opts.stdout.write("update available\n");
          return;
        }
        staged = await stageUpdateFromMirrors(
          {
            version: intent.targetVersion,
            assetName: intent.assetName,
            sha256: intent.sha256,
            mirrors: intent.mirrors ?? [],
          },
          target,
          remote.serverUrl,
          fetchImpl,
        );
      }
      opts.stdout.write(`staged ${staged.version} (${staged.asset}, ${staged.bytes} bytes)\n`);
      if (planError) {
        opts.stdout.write("note: the version above came from the server, not from the release channel.\n");
      }

      if (!wantRestart) {
        opts.stdout.write("it takes effect on the next start — run `agentsbb restart`\n");
        return;
      }

      // 在智能体自己的进程里执行 = 重启会把这轮连同回复一起杀掉（同 stop/restart）。
      // 这时**只交换、不重启**：磁盘上已经是新版，设备下一次启动（或看门狗拉起）
      // 就跑新版，这一轮回复还能发出去。
      const selfKill = supervisedSelfKillRejection("update");
      const applied = applyStagedUpdate(target, process.platform);
      if (!applied.applied) {
        // 交换失败有可能把 target 弄没了（第一步 rename 成功、第二步失败且回滚
        // 也失败）。此刻还能自愈，等到下次启动就晚了 —— 登录自启的 VBS 会找不到
        // exe 而静默失败，设备从此离线。
        const healed = healInstall(target);
        throw new Error(
          `could not swap in ${staged.version}: ${applied.reason ?? "unknown reason"}` +
          (healed.healed ? `\nrestored ${target} from ${healed.staged ?? healed.from ?? "a backup"}` : ""),
        );
      }
      opts.stdout.write(`applied ${staged.version} to ${target}\n`);
      if (selfKill) {
        opts.stdout.write(`${selfKill}\n`);
        return;
      }
      const running = findLiveSupervisor(daemonPaths);
      if (!running) {
        opts.stdout.write("no supervisor is running — the new build starts with the next start\n");
        return;
      }
      // 模型/工作目录是启动参数，重启不带过去就会静默回落默认值（用户只会觉得
      // 「回答变了」）。状态文件里两个都有，照抄。
      const state = running.state ?? readSupervisorState(daemonPaths);
      opts.stdout.write(`restarting supervisor PID ${running.pid} into ${staged.version}...\n`);
      await daemon.restart({
        ...(state?.model ? { model: state.model } : {}),
        ...(state?.cwd ? { workdir: state.cwd } : {}),
      });
      opts.stdout.write(`updated to ${staged.version} and restarted\n`);
    });

  // 隐藏命令：升级后把 supervisor 重新拉起来的接力进程（不出现在 help 里）。
  //
  // 为什么需要它 —— 「立即生效」的关键在顺序：
  //   1. 旧 supervisor 在**退出前**先做 rename 交换（Windows 允许改名运行中的
  //      exe，只拒绝覆盖），此刻磁盘上的 target 已是新 exe，跑着的仍是旧镜像；
  //   2. 旧 supervisor 优雅退出；
  //   3. 这个 helper 等旧 pid 消失、回环端口释放，然后拉起 target。
  // 如果反过来「先退出、下次启动再交换」（bin.ts 的兜底路径），执行交换的仍是
  // 旧镜像，于是只有它 spawn 的子进程是新版，supervisor 自己的代码永远落后一代
  // （下一版修的是升级逻辑本身时，就永远用旧逻辑）。
  //
  // 自愈：交换是「旧 → backup」「新 → target」两步 rename，中间有一个 target
  // 不存在的窗口。断电停在那里的话，登录自启的 VBS 直指 target，会静默找不到
  // exe —— 设备从此离线且无人知晓。所以拉起前必须先 healInstall。
  program
    .command("__relaunch", { hidden: true })
    .description("internal: relaunch the supervisor after an in-place exe swap")
    .requiredOption("--wait-pid <pid>", "pid of the supervisor that is exiting")
    .option("--target <path>", "installed exe path (default: this platform's install path)")
    .option("--timeout <ms>", "how long to wait for the old pid to disappear", "60000")
    // 透传旧 supervisor 的启动参数（`run --model x` 里的 `--model x`）。丢了这个
    // 参数，`install-service --model x` 装的设备在升级一次之后就静默回落到默认
    // 模型 —— 用户能感觉到「回答变了」，而日志里没有任何痕迹（审查报告 M3）。
    .option("--args <json>", "JSON array of supervisor args to pass through", "[]")
    .action(async (cmdOpts: { waitPid: string; target?: string; timeout: string; args?: string }) => {
      const waitPid = Number.parseInt(cmdOpts.waitPid, 10);
      const timeoutMs = Number.parseInt(cmdOpts.timeout, 10) || 60_000;
      const target = cmdOpts.target ?? installPaths(process.platform, os.homedir()).target;
      const sleep = opts.sleep ?? ((ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms)));
      const spawnFn = opts.spawnChild ?? spawn;
      const passthroughArgs = parsePassthroughArgs(cmdOpts.args);

      let deadline = Date.now() + timeoutMs;
      // 旧 supervisor 死不肯退是**已知形态**（收到 shutdown 但事件循环没空），
      // 不是理论风险：1.3.22 与 1.3.23 在 Windows、Linux 各复现一次，每次都
      // 把设备变成「活着但不上报」的僵尸。所以超时不再直接放弃。
      const killFn = opts.killPid ?? ((pid: number) => forceKillPid(pid, process.platform));
      const aliveFn = opts.pidAlive ?? processAlive;
      let forceKilled = false;
      // 所有失败分支都留痕：设备「磁盘是新版、但没有 supervisor」是最难查的故障，
      // 而原来只有一支写了标记、标记还没人读、helper 的 stdout 又被整个丢掉。
      const fail = (reason: string, detail: string): void => {
        writeRelaunchFailureMarker(target, passthroughArgs, reason, detail);
        opts.stdout.write(`relaunch: ${detail}\n`);
        opts.stdout.write(`relaunch: wrote ${relaunchFailureMarkerPath()} (reason=${reason})\n`);
        process.exitCode = 1;
      };
      while (Number.isFinite(waitPid) && waitPid > 0 && aliveFn(waitPid)) {
        if (Date.now() > deadline) {
          if (!forceKilled) {
            // 它已经在 stopping 状态、不再派发（子进程早停了），强杀不会丢正在
            // 进行的一轮对话；而「放弃启动」会让设备永久停在僵尸态 —— 两害相权
            // 强杀更轻。真正不能做的是**留两份** supervisor 同时登录互相踢线，
            // 所以杀完还得复核它确实没了，才继续往下拉起新版。
            forceKilled = true;
            const outcome = killFn(waitPid);
            opts.stdout.write(
              `relaunch: pid ${waitPid} did not exit within ${timeoutMs}ms`
                + (outcome.ok
                  ? "; force-killing it so the new build can start\n"
                  : `; force-kill failed (${outcome.detail ?? "unknown"}); not starting\n`),
            );
            if (!outcome.ok) {
              fail(
                "pid_kill_failed",
                `pid ${waitPid} ignored shutdown for ${timeoutMs}ms and could not be killed: `
                  + `${outcome.detail ?? "unknown reason"}; not starting`,
              );
              return;
            }
            deadline = Date.now() + RELAUNCH_FORCE_KILL_GRACE_MS;
            continue;
          }
          // 连强杀都没收走（D 状态卡在 I/O、或 Windows 上句柄释放不了）。这时
          // 再拉起第二份就是两份 supervisor 抢同一批融云节点，宁可失败留痕。
          fail(
            "pid_timeout",
            `pid ${waitPid} survived a force kill for ${RELAUNCH_FORCE_KILL_GRACE_MS}ms; not starting`,
          );
          return;
        }
        await sleep(200);
      }
      // 端口锁也等一等：旧 supervisor 可能已经退出但 socket 还没被 OS 回收。
      const acquire = opts.acquireLock ?? acquireSupervisorLock;
      const healed = healInstall(target);
      if (healed.healed) {
        opts.stdout.write(
          `relaunch: restored ${target} from ${healed.staged ?? healed.from ?? "a backup"}\n`,
        );
      }
      if (!existsSync(target)) {
        fail("target_missing", `${target} is missing and no backup could be restored`);
        return;
      }
      // 拿到锁 = 旧 supervisor 的端口确实已经放开。锁**先留着不放**：
      // release 与 spawn 之间那几毫秒里，登录自启的 VBS 或人手敲的 `start` 可能
      // 抢先起一份，我们这份就绑不上端口而自杀 —— 升级把设备弄成离线，这是最坏的
      // 失败方式。所以顺序是「拿锁 → spawn → 放锁 → 等子进程宣告锁到手」。
      let heldLock: SupervisorLock | null = null;
      let probeError: string | null = null;
      for (;;) {
        try {
          heldLock = await acquire(SUPERVISOR_LOCK_PORT, daemonPaths);
          probeError = null;
        } catch (err) {
          // 区分「端口被别人占着」和「探测本身报错」：两者的处置完全不同，写进
          // marker 的 reason 必须能分辨（否则运维只会看到 port_held 去杀进程）。
          heldLock = null;
          probeError = err instanceof Error ? err.message : String(err);
        }
        if (heldLock) break;
        if (Date.now() > deadline) {
          if (probeError) {
            fail("lock_probe_failed", `supervisor lock probe failed: ${probeError}; not starting`);
          } else {
            fail("port_held", "supervisor port is still held; not starting");
          }
          return;
        }
        await sleep(200);
      }
      // 交接通道：spawn 之前先删掉上一轮可能残留的 ready，避免把旧证据当新成功。
      const readyPath = relaunchReadyPath(target);
      try {
        rmSync(readyPath, { force: true });
      } catch {
        // 删不掉也要继续：readiness 还按 pid 校验。
      }
      const readyMs = opts.relaunchReadyMs ?? RELAUNCH_READY_MS;
      const aliveMs = opts.relaunchAliveMs ?? RELAUNCH_ALIVE_MS;
      const logFd = openRelaunchLog(target);
      let started: ChildProcess | null = null;
      try {
        for (let attempt = 0; attempt < 2 && !started; attempt += 1) {
          const child = spawnFn(target, ["run", ...passthroughArgs], {
            detached: true,
            // helper 的 stdout/stderr 必须能落盘：`stdio: "ignore"` 让「为什么没起来」
            // 永远只有一句「设备离线」。日志写在安装目录旁的 relaunch.log。
            stdio: logFd === null ? "ignore" : ["ignore", logFd, logFd],
            windowsHide: true,
            env: {
              ...process.env,
              // 只给接力出来的这一个进程放宽锁等待；其它启动入口不受影响。
              [RELAUNCH_LOCK_WAIT_ENV]: String(RELAUNCH_LOCK_WAIT_MS),
              [RELAUNCH_READY_ENV]: readyPath,
            },
          });
          child.unref();
          // 阶段一：只排除「起来就死」。它活着**不算**交接成功（见 RELAUNCH_READY_ENV）。
          if (!(await waitForAliveFor(child.pid, sleep, aliveMs))) {
            opts.stdout.write(`relaunch: ${target} exited right after spawn (attempt ${attempt + 1})\n`);
            continue;
          }
          started = child;
        }
      } finally {
        // 无论成败都放锁：我们退出后端口由 OS 归还，但不能让子进程白等满 15s。
        heldLock.release();
        if (logFd !== null) {
          try {
            closeSync(logFd);
          } catch {
            // 已经关了/从未打开，忽略。
          }
        }
      }
      if (!started) {
        fail("not_started", `could not keep ${target} alive after two spawns`);
        return;
      }
      // 阶段二：判据是**子进程自己写的「我持有锁」**，不是「它还活着」。
      const ready = await waitForRelaunchReady(readyPath, started.pid, sleep, readyMs);
      if (!ready) {
        fail(
          "lock_handover_timeout",
          `pid ${started.pid ?? "?"} never reported holding the supervisor lock within ${readyMs}ms ` +
            "(process alive but not serving — device would look upgraded and be offline)",
        );
        return;
      }
      if (!ready.locked) {
        // 子进程活着、也写了 ready，但自报**没有拿到**端口锁（它自己的锁探测报错，
        // 走了「没有端口锁也继续启动」那条路）。这时不能宣告交接成功 —— 宣告成功
        // 等于向自己确认了一件没发生的事：两台 supervisor 会各答一遍同一条私聊，
        // 而父进程已经 exit 0，没人会去收拾（审查报告 R4）。
        fail(
          "lock_not_held",
          `pid ${started.pid ?? "?"} started but reported no singleton lock (its lock probe failed); ` +
            "two supervisors may answer the same message twice",
        );
        return;
      }
      opts.stdout.write(`relaunch: started ${target} run (pid ${started.pid ?? "?"}), lock handed over\n`);
      // 成功就把上一轮的失败标记清掉，避免下次启动读到过期证据。
      try {
        rmSync(relaunchFailureMarkerPath(), { force: true });
      } catch {
        // 删不掉不影响本次成功。
      }
    });

  // --- 后台常驻 -------------------------------------------------------------
  // `agentsbb run` 只有前台模式，关掉终端整台设备的智能体就全下线。这几个
  // 动作把 supervisor 托管起来，命令名与随 Release 分发的守护脚本一一对应，但
  // 直接编进 exe —— 不用再去下载 / chmod 任何脚本。
  const daemonOpts = (cmd: Command): Command =>
    cmd
      .option("--model <model>", "model override passed through to the agent CLI")
      .option("--workdir <dir>", "working directory for agent turns (default: your home directory)");

  daemonOpts(
    program
      .command("start")
      .description("Start the supervisor in the background — every bound agent stays online after the terminal closes"),
  ).action(async (cmdOpts: { model?: string; workdir?: string }) => {
    await daemon.start(cmdOpts);
  });

  program
    .command("stop")
    .description("Stop the background supervisor and the agent processes it started")
    .action(async () => {
      // 托管子进程里执行 stop = 杀掉拉起自己的 supervisor，本轮回复永远发不出去：
      // 失败/取消终帧还没发，承载它的进程已经没了（前端一直转圈）。
      const selfKill = supervisedSelfKillRejection("stop");
      if (selfKill) {
        opts.stdout.write(`${selfKill}\n`);
        process.exitCode = 1;
        return;
      }
      // per-agent 运维子进程：整机 stop 会连其他账号的智能体一起下线，越权。
      const rejection = wholeMachineActionRejection("stop");
      if (rejection) {
        opts.stdout.write(`${rejection}\n`);
        process.exitCode = 1;
        return;
      }
      await daemon.stop();
    });

  daemonOpts(
    program
      .command("restart")
      .description("Stop the background supervisor, then start it again")
      .option("--all-agents", "整机重启：连同本机其他智能体一起重启（仅用户明确要求时使用）"),
  ).action(async (cmdOpts: { model?: string; workdir?: string; allAgents?: boolean }) => {
    // 同 stop：在托管子进程里重启整机，等于在命令执行途中把自己换掉。
    // --all-agents 也不例外 —— 那只是「范围更大」，并没有改变自杀这件事。
    const selfKill = supervisedSelfKillRejection("restart");
    if (selfKill) {
      opts.stdout.write(`${selfKill}\n`);
      process.exitCode = 1;
      return;
    }
    const rejection = wholeMachineActionRejection("restart");
    if (rejection && !cmdOpts.allAgents) {
      opts.stdout.write(`${rejection}\n`);
      process.exitCode = 1;
      return;
    }
    await daemon.restart({ model: cmdOpts.model, workdir: cmdOpts.workdir });
  });

  program
    .command("logs")
    .description("Show the tail of the background supervisor's log")
    .option("--lines <n>", "how many lines to show", "40")
    .action((cmdOpts: { lines: string }) => {
      const n = Number.parseInt(cmdOpts.lines, 10);
      daemon.logs({ lines: Number.isFinite(n) && n > 0 ? n : 40 });
    });

  /**
   * 看门狗：计划任务每 N 分钟调一次，supervisor 不在就拉起来。
   *
   * 单独做成子命令（而不是把判断写进 .cmd）是为了升级后自动跟着新版走 ——
   * 登录自启那份 VBS 就因为只在 install-service 时落盘，远程升级永远改不动它。
   *
   * --loop 是降级形态：schtasks 被安全策略拦掉的机器装不上计划任务，改由登录
   * 自启 VBS 拉起这个常驻进程，每 30 秒自己检查一次（见 daemon.watchdogLoop）。
   */
  daemonOpts(
    program
      .command("watchdog")
      .description("Start the supervisor only if it is not running (called by the Windows scheduled task)")
      .option("--loop", "resident mode: keep running and re-check every 30s (fallback when schtasks is blocked)"),
  ).action(async (cmdOpts: { model?: string; workdir?: string; loop?: boolean }) => {
    if (cmdOpts.loop) {
      await daemon.watchdogLoop();
      return;
    }
    await daemon.watchdog(cmdOpts);
  });

  daemonOpts(
    program
      .command("install-service")
      .description("Install autostart so the supervisor comes back after a reboot (systemd / launchd / Windows logon)"),
  ).action(async (cmdOpts: { model?: string; workdir?: string }) => {
    await daemon.installService(cmdOpts);
  });

  program
    .command("uninstall")
    .description("Remove the autostart entry (leaves the binary and the logs alone)")
    .action(async () => {
      await daemon.uninstall();
    });

  // 显式命名空间，等价于上面那些顶层命令，给「不想让 6 个动词混在命令列表里」的人用。
  program
    .command("daemon <action>")
    .description("Background-supervisor actions: start | stop | restart | status | logs | watchdog | install-service | uninstall")
    .option("--model <model>", "model override passed through to the agent CLI")
    .option("--workdir <dir>", "working directory for agent turns (default: your home directory)")
    .option("--lines <n>", "lines to show for `daemon logs`", "40")
    .option("--all-agents", "整机重启：连同本机其他智能体一起重启（仅用户明确要求时使用）")
    .option("--loop", "watchdog 专用：常驻模式（schtasks 不可用时的降级兜底）")
    .action(async (action: string, cmdOpts: { model?: string; workdir?: string; lines: string; allAgents?: boolean; loop?: boolean }) => {
      // --lines 只在 logs 有意义，别把它混进 start / restart / install-service 的选项里。
      const passthrough = { model: cmdOpts.model, workdir: cmdOpts.workdir };
      switch (action) {
        case "start":
          await daemon.start(passthrough);
          return;
        case "stop": {
          const rejection = wholeMachineActionRejection("stop");
          if (rejection) {
            opts.stdout.write(`${rejection}\n`);
            process.exitCode = 1;
            return;
          }
          await daemon.stop();
          return;
        }
        case "restart": {
          const rejection = wholeMachineActionRejection("restart");
          if (rejection && !cmdOpts.allAgents) {
            opts.stdout.write(`${rejection}\n`);
            process.exitCode = 1;
            return;
          }
          await daemon.restart(passthrough);
          return;
        }
        case "status": {
          const report = daemon.status();
          const scope = opsScope();
          opts.stdout.write(formatDaemonStatus(scope ? scopeDaemonReport(report, scope) : report, daemonPaths));
          return;
        }
        case "logs": {
          const n = Number.parseInt(cmdOpts.lines, 10);
          daemon.logs({ lines: Number.isFinite(n) && n > 0 ? n : 40 });
          return;
        }
        case "watchdog":
          if (cmdOpts.loop) {
            await daemon.watchdogLoop();
          } else {
            await daemon.watchdog(passthrough);
          }
          return;
        case "install-service":
          await daemon.installService(passthrough);
          return;
        case "uninstall":
          await daemon.uninstall();
          return;
        default:
          throw new Error(`unknown daemon action '${action}'; try: start | stop | restart | status | logs | watchdog | install-service | uninstall`);
      }
    });

  return program;
}

// Supervisor mode: `agentsbb run` with no --agent. Exchanges the machine
// node's device credential for every bound agent's IM credentials, then
// spawns one child `agentsbb run --agent <name>` per agent. Each child gets
// its agent-specific credentials via AGENTSBB_AGENT_CREDS (imlib-next is a
// module-level singleton, so one OS process per IM user is required).
interface RunSupervisorOpts {
  opts: BuildProgramOpts;
  creds: StoredCredentials;
  api: XiachatApi;
  model?: string;
  /** 本进程的 exe 版本（buildProgram 的 --version），上报给服务端并用于判断
   * 「这台机器现在到底是什么版本」。 */
  version: string;
  /** 平台/架构，决定要不要接受升级指令（本期只做 win32-x64）。 */
  platform?: string;
  arch?: string;
  /** 轮询间隔覆盖，测试用。 */
  controlPollIntervalMs?: number;
  /** 「空闲」判定阈值覆盖，测试用（见 SUPERVISOR_UPGRADE_IDLE_MS）。 */
  upgradeIdleMs?: number;
  /** 连续多少轮安静才动手，测试用（见 SUPERVISOR_UPGRADE_QUIET_POLLS）。 */
  upgradeQuietPolls?: number;
  /** 资产下载的 fetch 覆盖，测试用。 */
  upgradeFetch?: UpgradeFetch;
  /** 重启接力的实现覆盖，测试用（默认 spawn `__relaunch`）。 */
  relaunch?: (target: string, waitPid: number, passthroughArgs?: string[]) => void;
  /** 透传给新 supervisor 的参数（默认取本进程的 `run ...` 之后那一段）。 */
  passthroughArgs?: string[];
  /** 升级在途账本路径覆盖，测试用。 */
  upgradeInflightPath?: string;
  /** 被替换的 exe 路径覆盖，测试用（默认本平台的安装路径）。 */
  upgradeTarget?: string;
  /** Called once the agent set is known, so the caller can publish the
   * supervisor's runtime state for `agentsbb status`. Best-effort. */
  onStarted?: (agents: string[]) => void;
  /** Called when the supervisor is shutting down, so the caller can clear that
   * state. Must fire exactly once. */
  onStopped?: () => void;
  /**
   * 常驻自愈是否就位（见 Daemon.serviceHealth）。只在 supervisor 启动时调一次：
   * 它要起 `schtasks` 子进程，不能塞进 10 秒轮询。返回 null = 本进程判断不了
   * （`node bin.ts run` / 测试），此时不上报该字段，服务端按「未知」处理。
   */
  serviceHealth?: () => { ready: boolean; detail: string } | null;
  /**
   * 各 agent CLI 的路径/版本探测器（见 agent-runtime-info.ts）。默认 6 小时 TTL
   * 落盘缓存 + 后台刷新；测试注入以便断言上报字段而不真的起 `--version`。
   */
  agentCliInfoProbe?: AgentCliInfoProbeLike;
}

// --- supervised child restarts --------------------------------------------
// The old supervisor only logged `agent X exited with code N`. That is the most
// common way a device goes dark: the agent child dies, its heartbeat stops, the
// node shows up offline in the web's device list, and the user has to walk back
// to that machine and re-run `agentsbb run` by hand.
//
// Backoff: 1s -> 2s -> 4s -> 8s -> 16s for the first five consecutive failures,
// then a slow lane of one attempt every five minutes. The slow lane exists so a
// permanently broken agent (an uninstalled CLI, a corrupted config) cannot spin
// the CPU forever; it still recovers by itself once the user fixes the machine.
export const SUPERVISOR_RESTART_BASE_MS = 1_000;
export const SUPERVISOR_RESTART_MAX_MS = 60_000;
/** Consecutive fast retries before switching to the slow lane. */
export const SUPERVISOR_RESTART_BACKOFF_AFTER = 5;
export const SUPERVISOR_RESTART_BACKOFF_MS = 5 * 60_000;
/** A child that stayed up this long is treated as healthy; its next exit is a
 * fresh failure (backoff restarts from 1s), not the continuation of a crash loop. */
export const SUPERVISOR_HEALTHY_UPTIME_MS = 60_000;
/** How often the supervisor asks the server for operator-desired run-states. */
export const SUPERVISOR_CONTROL_POLL_MS = 10_000;

/**
 * 看门狗节奏（修复②）：检测周期与「心跳陈旧」阈值。
 *
 * 周期 = 轮询间隔 × 3（生产 10s → 30s 查一次），下限 1s 防 0/负值；
 * 阈值 = 轮询间隔 × 5（生产 50s）：比「一个轮询周期 + 网络余量」宽，
 * 慢网络下一次失败的轮询不会误报；真断了则最迟 ~80s（周期+阈值余量）
 * 内告警并重建定时器。
 */
export function controlWatchdogSpec(controlPollMs: number): { periodMs: number; staleMs: number } {
  return {
    periodMs: Math.max(controlPollMs * 3, 1_000),
    staleMs: Math.max(controlPollMs * 5, 1_000),
  };
}
/**
 * 设备要「安静」多久才允许自动升级重启。
 *
 * 300 秒（5 分钟）不是拍出来的：误判的两个方向不对称 —— 误判「忙」只是晚点升
 * （无害），误判「闲」会把一条正在生成的回答连根拔掉（用户丢一次对话，还可能留下
 * 一个永久转圈的气泡）。推理模型的首 token 超过 30 秒很常见，一个跑 5 分钟的
 * 工具调用更是全程静默，所以原来的 30s 明显偏短（审查报告 M7）。真正的修法是
 * 让子进程写 busy 标记（已排下期）；在那之前宁可让管理员多等几分钟，因为他随时
 * 可以点「强制升级」。
 */
export const SUPERVISOR_UPGRADE_IDLE_MS = 300_000;

/**
 * 还要**连续这么多轮**轮询都判定安静才动手。
 *
 * 单点采样会抖（一次 GC 停顿、一个短暂的 CPU 饥饿都能造出空窗），要求连续 3 轮
 * 都安静（10s 一轮 → 再多等 20s），代价可以忽略。
 */
export const SUPERVISOR_UPGRADE_QUIET_POLLS = 3;

/** 一条升级回传最多重投几轮 —— 再多就认了（网络长期不通时不要无限骚扰服务端）。 */
export const SUPERVISOR_UPGRADE_REPORT_ATTEMPTS = 5;

/** Delay before the `restarts`-th consecutive restart (1-based). */
export function supervisorRestartDelayMs(restarts: number): number {
  if (restarts > SUPERVISOR_RESTART_BACKOFF_AFTER) return SUPERVISOR_RESTART_BACKOFF_MS;
  return Math.min(SUPERVISOR_RESTART_MAX_MS, SUPERVISOR_RESTART_BASE_MS * 2 ** (Math.max(1, restarts) - 1));
}

/** 服务端下发的期望状态；version 用来区分「保持运行」与「重启一次」。 */
type ControlIntent = { state: "running" | "stopped"; version: number };

interface SupervisedAgent {
  agent: string;
  runArgs: string[];
  childCreds: StoredCredentials;
  child?: ChildProcess;
  /** Consecutive failures; reset when the previous run looked healthy. */
  restarts: number;
  startedAt: number;
  lastExitCode: number | null;
  state: "running" | "restarting" | "stopped";
  /** Operator intent, as last seen from the server. A child that exits while
   * this is "stopped" was stopped on purpose and must not be resurrected. */
  desired: "running" | "stopped";
  /** per-agent 运维子进程专属服务的 agent 融云 id；机器级 agent 为 undefined。 */
  opsScope?: string;
  /**
   * owner 在 web 配置的工作目录根（权限快照下发）。launch 时作为子进程 cwd；
   * undefined / 目录不存在 = 沿用 supervisor 自己的启动目录（旧行为）。
   */
  workDir?: string;
  /**
   * 上次看到的 control 版本号。版本变了但状态仍是 running = 明确要求「重启
   * 这一个 agent」（服务端 action=restart 时强制推进版本，见 control/set）。
   */
  seenVersion?: number;
  /** restart 已发起、正等子进程退出；exit 回调据此直接重拉而不是走退避。 */
  pendingRestart?: boolean;
  timer?: NodeJS.Timeout;
}

// per-agent 运维节点（opsFor 非空）在 supervisor 里以 "ops@<agentRC>" 为键，
// 与机器级 ops（键 "ops"）并存 —— 否则多台 ops 行在同一个 Map 键上互相覆盖，
// 只有最后一台会被拉起。
function supervisedKey(agent: MachineAgentCredential): string {
  return agent.agent === OPS_AGENT_NAME && agent.opsFor ? `ops@${agent.opsFor}` : agent.agent;
}

// 控制状态（/api/claw/device/control 的键是 ai_type）对所有 ops 子进程共享
// 同一个 "ops" 键：停 ops 即停全部运维子进程，与机型粒度的运维语义一致。
function controlKeyFor(supervisedKeyName: string): string {
  return supervisedKeyName.startsWith("ops@") ? OPS_AGENT_NAME : supervisedKeyName;
}

/** supervisor 内部一个受管 agent 的运行时快照（只取回执需要的字段）。 */
export interface SupervisedSnapshotEntry {
  /** managed 的键：机器级用 ai_type，per-agent 运维子进程用 `ops@<agentRC>`。 */
  key: string;
  state: "running" | "restarting" | "stopped";
  desired: "running" | "stopped";
  restarts: number;
  lastExitCode: number | null;
  /** 已收敛到的期望状态版本；未见过任何指令时为空。 */
  seenVersion?: number;
}

/**
 * 把 supervisor 的运行时快照翻成**设备回执**（随 10 秒轮询上报）。
 *
 * 这是「后台点启动到底有没有真的启动」的另一半答案：服务端只有期望状态，没有
 * 设备侧事实，于是按钮点完之后的每一秒它都只能显示「待执行」。这里把三件事说清楚：
 *
 *   1. 真在跑的 → running（带上收敛到的版本号，服务端据此判定「已生效」）；
 *   2. 起过就崩的 → failed + 原因（退出码/连续失败次数），页面直接显示，不用上机；
 *   3. 绑定了但本机根本没有这个 CLI 的 → missing。**这一条最值钱**：过去点启动
 *      毫无反应、又找不到任何日志，十有八九就是这种。
 *
 * 纯函数（不碰进程/网络），因为这条映射一旦写错，页面会把「没起来」显示成
 * 「已生效」—— 正是这次要消灭的东西。
 */
export function observedAgentStates(
  entries: SupervisedSnapshotEntry[],
  boundAgents: string[],
): ObservedAgentState[] {
  const byAgent = new Map<string, ObservedAgentState>();
  // 同机多个 per-agent 运维子进程映射到同一个 "ops" 控制键，必须合并成一条：
  // 服务端按 agent 名匹配控制行，重复项会让后一条覆盖前一条（状态来回跳）。
  const rank = (state: string): number => (state === "running" ? 3 : state === "starting" ? 2 : 1);
  for (const entry of entries) {
    const agent = controlKeyFor(entry.key);
    let state: ObservedAgentState["state"];
    let error: string | undefined;
    if (entry.state === "running") {
      state = "running";
    } else if (entry.state === "restarting") {
      state = "starting";
    } else if (entry.desired === "running" && entry.restarts > 0) {
      // 期望在跑却被停着，且已经失败过：这是崩溃退避中，不是「按指令停着」。
      state = "failed";
      error = `已连续失败 ${entry.restarts} 次${entry.lastExitCode !== null ? `，最近退出码 ${entry.lastExitCode}` : ""}`;
    } else {
      state = "stopped";
    }
    const next: ObservedAgentState = {
      agent,
      state,
      version: entry.seenVersion ?? 0,
      ...(error ? { error } : {}),
    };
    const prev = byAgent.get(agent);
    if (!prev || rank(next.state) > rank(prev.state)) byAgent.set(agent, next);
  }
  // 绑定过、supervisor 却管不到的 agent：本机没有这个命令行。服务端把它显示成
  // 「执行失败：本机 PATH 上没有 xxx 命令」，运维才知道该装东西而不是继续点按钮。
  for (const agent of boundAgents) {
    if (byAgent.has(agent)) continue;
    byAgent.set(agent, {
      agent,
      state: "missing",
      version: 0,
      error: `本机 PATH 上没有 ${agent} 命令，supervisor 无法拉起`,
    });
  }
  return [...byAgent.values()];
}

export async function runSupervisor(supervisor: RunSupervisorOpts): Promise<void> {
  const { opts, creds, api } = supervisor;
  if (!creds.credentialId || !creds.deviceSecret) {
    throw new Error("no machine device credential; run agentsbb pair on this device first");
  }
  // Ensure the default opencode runtime is present before spawning children so
  // both the built-in ops agent and any bound opencode agent can run on a
  // device that has never installed it. Best effort: a failed install must not
  // stop the other agents from starting.
  const ensureOpencode = opts.ensureOpencode ?? ensureOpencodeInstalled;
  try {
    await ensureOpencode();
  } catch (err) {
    console.warn("opencode install failed:", err instanceof Error ? err.message : String(err));
  }
  // Best-effort auto-bind of the built-in ops agent so every device gets ops
  // capability; server-side binding is idempotent, so this is safe every start.
  try {
    await api.bindDeviceAgents(creds.nodeId, creds.credentialId, creds.deviceSecret, [OPS_AGENT_NAME]);
  } catch (err) {
    console.warn("ops auto-bind failed:", err instanceof Error ? err.message : String(err));
  }
  const bound = await api.fetchDeviceNodes(creds.nodeId, creds.credentialId, creds.deviceSecret);
  if (bound.length === 0) {
    throw new Error("no agents bound to this device; select and bind agents in the web binding dialog first");
  }
  const found = await (opts.discoverAgents ?? discoverAgents)({});
  // SEA single-file exe: re-invoke the exe itself. Node script mode: re-run
  // the bundle entry so argv keeps the [execPath, script, ...] shape.
  const spawnArgvPrefix = supervisorSpawnArgv();
  const spawnChild = opts.spawnChild ?? spawn;
  const managed = new Map<string, SupervisedAgent>();
  // Set by shutdown so a SIGTERM'd child is never resurrected by its own exit
  // handler — the previous supervisor had no such guard and would have kept
  // (re)starting agents after being told to stop.
  let stopping = false;
  let resolveStopped: () => void = () => {};
  const stopped = new Promise<void>((resolve) => { resolveStopped = resolve; });

  // --- 「空闲」判定 -----------------------------------------------------------
  // 升级最后一步是重启整台设备（supervisor 连带所有 agent 子进程）。正在跑的
  // turn 会被 SIGTERM 打断，而子进程的 SIGTERM 处理是「立刻退出」，不会补一条
  // 失败终帧 —— 前端气泡就会一直转圈（历史上的「气泡卡死」就是这个成因）。
  // 所以默认**等设备安静下来再升**，由管理员用「强制升级」显式跳过这一步。
  //
  // 信号来源：子进程的 stdout/stderr。supervisor 不持有 agent 的会话状态
  // （SessionQueue 在子进程里），run.ts 也不在这次改动的范围内；而 agent turn
  // 的产出本来就会流经 supervisor 的管道，所以「最近有没有输出」是唯一现成的、
  // 跨进程的忙碌信号。
  // 已知局限（见实现报告）：长时间静默的工具调用（比如跑 5 分钟测试）看起来
  // 和空闲一样，可能被误判为空闲。这是「不新增跨进程协议」的代价，用「强制升级」
  // 与 300s 静默窗口 + 连续多轮采样兜住 —— 误判「忙」只是晚点升（无害），误判
  // 「闲」会让用户丢一次回答（不可接受），所以宁可等久一点。
  let lastActivityAt = Date.now();
  const markActivity = (): void => { lastActivityAt = Date.now(); };
  const upgradeIdleMs = supervisor.upgradeIdleMs ?? SUPERVISOR_UPGRADE_IDLE_MS;
  const quietPollGoal = supervisor.upgradeQuietPolls ?? SUPERVISOR_UPGRADE_QUIET_POLLS;
  /** 连续多少轮轮询都判定安静（中断一次就清零）。 */
  let quietPolls = 0;
  const deviceQuiet = (): boolean => {
    if (Date.now() - lastActivityAt < upgradeIdleMs) {
      quietPolls = 0;
      return false;
    }
    quietPolls += 1;
    // 单点采样会抖：一次 CPU 抖动导致的空窗就重启设备太草率，要求连续 N 轮都
    // 安静（10s 一轮 → 再多等 20s，代价可忽略）。
    return quietPolls >= quietPollGoal;
  };

  // shutdown 在本函数后段才定义；升级流程要在轮询回调里触发它，用一个可变量
  // 转发，避免把整个初始化顺序倒过来。
  let triggerShutdown: (() => void) | null = null;

  /**
   * 读这个 agent 当前生效的工作目录根（权限快照下发），目录不存在时按未配置
   * 处理：owner 填了一个盘上没有的路径，回退默认目录远比 spawn 直接 ENOENT
   * 友好 —— 后者表现为 agent 反复崩溃重启、页面上只有「进程异常退出」。
   */
  const agentWorkDir = (agentName: string): string | undefined => {
    const dir = findPermissionEntry(loadPermissionSnapshot(), { agent: agentName })?.workDir?.trim();
    if (!dir) return undefined;
    if (!existsSync(dir) || !statSync(dir).isDirectory()) {
      console.error(`agent ${agentName} workdir not found on disk, falling back to default: ${dir}`);
      return undefined;
    }
    return dir;
  };

  const launch = (entry: SupervisedAgent): void => {
    if (stopping) return;
    const workDir = agentWorkDir(entry.agent);
    const child = spawnChild(
      process.execPath,
      [...spawnArgvPrefix, ...entry.runArgs],
      {
        env: {
          ...process.env,
          // 新代码只写新名；双读在子进程侧兜住旧 supervisor 的交接。
          AGENTSBB_AGENT_CREDS: JSON.stringify(entry.childCreds),
          // 标记「我是 supervisor 的子进程」：这类进程执行整机 stop/restart 会
          // 把自己的父进程（连同本轮）杀掉，命令层直接拒绝（见
          // supervisedSelfKillRejection）。
          [SUPERVISED_ENV]: "1",
          // per-agent 运维子进程带上服务范围：CLI 据此拒绝整机级 stop/restart，
          // 也把同一个值写进 AGENTS.md 的「服务范围」，让模型自己守住边界。
          ...(entry.opsScope ? { [OPS_SCOPE_ENV]: entry.opsScope } : {}),
          // 运维子进程标记（per-agent 与机器级都要）：命令层据此判断「要不要
          // 读逐轮作用域 scope.json」。终端里手敲命令没有这个标记，不受连坐。
          ...(entry.agent === OPS_AGENT_NAME || entry.agent.startsWith(`${OPS_AGENT_NAME}@`)
            ? { [OPS_AGENT_ENV]: "1" }
            : {}),
        },
        // WEB-057 续：owner 配置的工作目录根。ops 子进程有自己的 workdir 语义
        //（stateHome/ops），不套用这里；非 ops agent 有配置且目录存在才覆盖，
        // undefined 时 spawn 继承 supervisor 的 cwd（与旧行为一致）。
        cwd: entry.agent !== OPS_AGENT_NAME && !entry.agent.startsWith(`${OPS_AGENT_NAME}@`) ? workDir : undefined,
        // supervisor 是 detached + windowsHide 拉起的，自己没有控制台；这里的子进程
        // 若不带 windowsHide，Windows 会为每个 console 子进程**新分配一个可见的
        // 控制台窗口**——绑了几个 agent 就弹几个黑窗。用户点 X 关窗只杀掉该 agent
        // 子进程，下方的退避重启（1s→2s→4s…）马上又把它拉回来，看起来就是
        // 「窗口关都关不掉」。stdio 走默认管道，输出仍进 supervisor 日志，不受影响。
        windowsHide: true,
      },
    );
    entry.child = child;
    entry.startedAt = Date.now();
    entry.state = "running";
    markActivity();
    child.stdout?.on("data", (chunk: Buffer) => {
      markActivity();
      opts.stdout.write(`[${entry.agent}] ${chunk}`);
    });
    child.stderr?.on("data", (chunk: Buffer) => {
      markActivity();
      process.stderr.write(`[${entry.agent}] ${chunk}`);
    });
    child.on("exit", (code) => {
      entry.child = undefined;
      entry.lastExitCode = code;
      // restart：这次退出是计划内的，立刻用全新预算重拉 —— 不进退避、不累计失败。
      if (entry.pendingRestart) {
        entry.pendingRestart = false;
        entry.state = "stopped";
        if (!stopping) {
          entry.timer = setTimeout(() => {
            entry.timer = undefined;
            launch(entry);
          }, SUPERVISOR_RESTART_BASE_MS);
        }
        return;
      }
      // `desired === "stopped"` covers a child the operator stopped: its exit is
      // the point, not a crash, so it must not enter the backoff path.
      if (stopping || entry.desired === "stopped") {
        entry.state = "stopped";
        return;
      }
      const uptimeMs = Date.now() - entry.startedAt;
      entry.restarts = uptimeMs >= SUPERVISOR_HEALTHY_UPTIME_MS ? 1 : entry.restarts + 1;
      const delayMs = supervisorRestartDelayMs(entry.restarts);
      entry.state = "restarting";
      console.error(
        `agent ${entry.agent} exited (code=${code}) after ${uptimeMs}ms, restarting in ${delayMs}ms (attempt ${entry.restarts})`,
      );
      entry.timer = setTimeout(() => {
        entry.timer = undefined;
        launch(entry);
      }, delayMs);
    });
  };

  // --- operator-driven start/stop ------------------------------------------
  // The server owns the desired state; this process owns the processes. A poll
  // reconciles them. IM cannot carry this: only this supervisor can start or
  // stop an agent, and it holds no RongCloud connection — and a stopped agent
  // has no process left to receive a "start". So we ask, rather than listen.
  const nodeID = creds.nodeId ?? "";
  const credentialID = creds.credentialId ?? "";
  const deviceSecret = creds.deviceSecret ?? "";

  // --- 设备 exe 升级 ---------------------------------------------------------
  // 与启停共用这一次轮询：请求体带上本机版本/平台，响应体可能带回一条升级
  // 指令（generation/targetVersion/sha256/mirrors/force）。服务端按 generation
  // 防抖，设备按 generation 只执行一次。
  const currentVersion = supervisor.version;
  const devicePlatform = supervisor.platform ?? process.platform;
  const deviceArch = supervisor.arch ?? process.arch;
  const platformTag = `${devicePlatform}-${deviceArch}`;
  // CLI 安装目录（exe 所在文件夹）：后台详情页/C 端面板据此给出「去哪个目录找
  // 日志/换 exe」的指引。启动时算一次 —— self-update 只交换文件不换目录，运行期
  // 不变。SEA 单文件下 process.execPath 即 exe 自身绝对路径。
  const installDir = path.dirname(process.execPath);
  // 能不能升级，取决于发布矩阵里有没有这个平台的产物 —— 与资产名映射同源，
  // 与服务端的 clawUpgradeAssetForPlatform 也必须一致。平台未知/未构建的组合
  // 仍然拒绝：收下了也只会去下一个不存在的资产（404）。
  const platformSupportsUpgrade = assetNameForPlatform(devicePlatform, deviceArch) !== "";
  // 升级目标必须是**正在运行的这个文件**，不是按平台猜出来的安装路径 ——
  // Linux 上 systemd 的 unit 指向 /usr/local/bin，而 installPaths 指向
  // ~/.local/bin，换错文件会变成「unit 跑旧版 / 另一个副本是新版」的三角谜题。
  // 判定细节与理由见 install.ts 的 upgradeTargetPath。
  const upgradeTarget = supervisor.upgradeTarget
    ?? upgradeTargetPath(devicePlatform, process.argv[1], process.execPath, os.homedir());
  const inflightPath = supervisor.upgradeInflightPath ?? defaultUpgradeInflightPath();
  const upgradeFetch: UpgradeFetch = supervisor.upgradeFetch
    ?? ((url) => fetch(url, { headers: { "User-Agent": "agentsbb-cli" } }) as unknown as ReturnType<FetchLike>);
  const relaunch = supervisor.relaunch ?? ((target: string, waitPid: number, passthroughArgs: string[] = []) => {
    // helper 是**新** exe：交换已经完成，process.execPath 现在指向新镜像。
    // `--args` 用 JSON 数组而不是把它摊成多个 argv：参数里可能有以 `-` 开头的
    // 值（`--model -x`），摊平后 commander 会把它们当成自己的选项。
    const child = spawnChild(
      process.execPath,
      [
        ...spawnArgvPrefix,
        "__relaunch",
        "--wait-pid", String(waitPid),
        "--target", target,
        "--args", JSON.stringify(passthroughArgs),
      ],
      { detached: true, stdio: "ignore", windowsHide: true },
    );
    child.unref();
  });
  const passthroughArgs = supervisor.passthroughArgs ?? [];

  /** 已开始执行（下载/交换）的代次：同一代次只执行一次，绝不重下 88MB。 */
  let claimedGeneration = 0;
  /** 已上报过「等待空闲」的代次，避免每 10 秒刷同一条状态。 */
  let waitingGeneration = 0;
  /** 正在升级：轮询回调不重入。 */
  let upgrading = false;
  /** 已上报过的阶段，避免同一阶段反复打扰服务端。 */
  let lastReportedStage = "";

  type InflightUpgrade = { generation: number; targetVersion: string; phase: "applying" | "restarting" };

  const readInflight = (): InflightUpgrade | null => {
    try {
      const parsed = JSON.parse(readFileSync(inflightPath, "utf8")) as Partial<InflightUpgrade>;
      if (typeof parsed.generation === "number" && typeof parsed.targetVersion === "string") {
        return {
          generation: parsed.generation,
          targetVersion: parsed.targetVersion,
          phase: parsed.phase === "restarting" ? "restarting" : "applying",
        };
      }
    } catch {
      // 不存在 / 损坏都当作「没有在途升级」
    }
    return null;
  };
  const writeInflight = (record: InflightUpgrade): void => {
    try {
      mkdirSync(path.dirname(inflightPath), { recursive: true });
      writeFileSync(inflightPath, `${JSON.stringify(record)}\n`, { mode: 0o600 });
    } catch (err) {
      // 写不进去不影响升级本身，只是重启后无法自证「我刚升过」。
      console.error("supervisor: could not record in-flight upgrade:", err instanceof Error ? err.message : String(err));
    }
  };
  const clearInflight = (): void => {
    try {
      rmSync(inflightPath, { force: true });
    } catch {
      // 删不掉就留着，下次启动再判一次（幂等）。
    }
  };
  /** 只清「这一代次」的账本，避免把管理员后来又下发的一轮抹掉。 */
  const clearInflightIfMatches = (generation: number): void => {
    const inflight = readInflight();
    if (inflight && inflight.generation === generation) clearInflight();
  };

  /**
   * 还没送达的升级回传。键是代次，值是最近一次想报的状态。
   *
   * 为什么需要队列：回传失败过去会被永久丢弃（代次已置位、账本已删），于是服务端
   * 停在 waiting_idle/restarting 直到下次管理员下发 —— 而登录自启时 Wi-Fi 还没
   * 起来恰恰是最容易失败的时机（审查报告 M1）。现在每轮轮询顺带重投一次。
   */
  const pendingReports = new Map<
    number,
    { status: DeviceUpgradeStatus; attempts: number; errorCode?: string; errorDetail?: string }
  >();

  const reportUpgrade = async (
    generation: number,
    status: DeviceUpgradeStatus,
    extra?: { errorCode?: string; errorDetail?: string },
  ): Promise<boolean> => {
    try {
      await api.reportDeviceUpgrade(nodeID, credentialID, deviceSecret, {
        generation,
        status,
        reportedVersion: currentVersion,
        reportedPlatform: platformTag,
        reportedHostname: os.hostname(),
        // 目录与版本/主机名一样是环境事实，顺同一条回传上报；老服务端忽略。
        installDir,
        ...(extra?.errorCode ? { errorCode: extra.errorCode } : {}),
        ...(extra?.errorDetail ? { errorDetail: extra.errorDetail.slice(0, 800) } : {}),
      });
      pendingReports.delete(generation);
      // 终态真的送到了才清账本：账本是「我已经换过盘、但还没告诉服务端」的唯一
      // 证据，提前删掉就等于把这次升级的状态永久丢了。
      if (status === "succeeded" || status === "failed") clearInflightIfMatches(generation);
      return true;
    } catch (err) {
      // 进度回传失败不能让升级中断（服务端下一轮轮询仍能看到版本）。但也不能就
      // 此丢掉这条回传：登录自启时 Wi-Fi 还没起来是最常见的场景，丢了它服务端
      // 就会停在 waiting_idle/restarting 直到管理员再点一次（审查报告 M1）。
      console.error("supervisor: upgrade report failed:", err instanceof Error ? err.message : String(err));
      const previous = pendingReports.get(generation);
      pendingReports.set(generation, {
        status,
        attempts: (previous?.attempts ?? 0) + 1,
        ...(extra?.errorCode ? { errorCode: extra.errorCode } : {}),
        ...(extra?.errorDetail ? { errorDetail: extra.errorDetail } : {}),
      });
      return false;
    }
  };

  /** 重投失败的回传。每轮轮询顺带跑一次，成功或收到 409（视为已过期）即出队。 */
  const flushPendingReports = async (): Promise<void> => {
    if (pendingReports.size === 0) return;
    for (const [generation, entry] of [...pendingReports]) {
      if (entry.attempts >= SUPERVISOR_UPGRADE_REPORT_ATTEMPTS) {
        pendingReports.delete(generation);
        console.error(
          `supervisor: giving up on upgrade report ${generation}/${entry.status} after ${entry.attempts} attempts`,
        );
        continue;
      }
      await reportUpgrade(generation, entry.status, {
        ...(entry.errorCode ? { errorCode: entry.errorCode } : {}),
        ...(entry.errorDetail ? { errorDetail: entry.errorDetail } : {}),
      });
    }
  };

  /**
   * 收尾上一轮升级：进程刚启动时先看有没有「交换完但还没回报」的账。
   *
   * 为什么必须由**新进程**来判：版本号编译进镜像，只有它自己知道现在跑的是新版
   * 还是旧版。旧进程报不了（它已经退出），服务端也猜不出来（它只看到 restarting）。
   * 没有这一步，页面会永远停在「重启中」。
   */
  const finishInflightUpgrade = async (): Promise<void> => {
    const inflight = readInflight();
    if (!inflight) return;
    // 回传成功才清账本：失败时账本留着，下一轮轮询重投（flushPendingReports），
    // 下次启动也会再判一次 —— 否则服务端永远停在「重启中」。
    if (inflight.targetVersion === currentVersion) {
      await reportUpgrade(inflight.generation, "succeeded");
      return;
    }
    await reportUpgrade(inflight.generation, "failed", {
      errorCode: "restart_failed",
      errorDetail: `expected ${inflight.targetVersion} on disk but this process runs ${currentVersion}`,
    });
  };

  const executeUpgrade = async (intent: DeviceUpgradeIntent): Promise<void> => {
    upgrading = true;
    try {
      if (intent.targetVersion === currentVersion) {
        // 服务端与设备版本判断有竞态时的兜底：已经在目标版本上了，直接报成功。
        await reportUpgrade(intent.generation, "succeeded");
        return;
      }
      writeInflight({ generation: intent.generation, targetVersion: intent.targetVersion, phase: "applying" });
      lastReportedStage = "";
      const staged = await stageUpdateFromMirrors(
        {
          version: intent.targetVersion,
          assetName: intent.assetName,
          sha256: intent.sha256,
          mirrors: intent.mirrors ?? [],
        },
        upgradeTarget,
        creds.serverUrl,
        upgradeFetch,
        (stage) => {
          // 只在阶段变化时回传：页面的进度条不需要每毫秒一条。
          if (stage === lastReportedStage) return;
          lastReportedStage = stage;
          void reportUpgrade(intent.generation, stage);
        },
      );
      console.error(
        `supervisor: staged ${staged.version} from ${staged.source} (${staged.bytes} bytes), swapping in place`,
      );
      // 退出前交换：Windows 允许改名运行中的 exe，于是磁盘上立刻是新版；本进程
      // 继续跑已经映射的旧镜像，直到 shutdown。
      const applied = applyStagedUpdate(upgradeTarget, devicePlatform);
      if (!applied.applied) {
        // 交换失败有可能把 target 弄没了（第一步 rename 成功、第二步失败且回滚
        // 也失败）。此刻本进程还活着，是**唯一**能修回来的时机 —— 等下一次启动
        // 就晚了：登录自启的 VBS 会发现 target 不存在而静默失败，设备从此离线
        // （审查报告 S4）。
        const healed = healInstall(upgradeTarget);
        if (healed.healed) {
          console.error(
            `supervisor: swap failed, restored ${upgradeTarget} from ${healed.staged ?? healed.from ?? "a backup"}`,
          );
        }
        await reportUpgrade(intent.generation, "failed", {
          errorCode: "swap_failed",
          errorDetail: applied.reason ?? "applyStagedUpdate refused the swap",
        });
        return;
      }
      writeInflight({ generation: intent.generation, targetVersion: intent.targetVersion, phase: "restarting" });
      await reportUpgrade(intent.generation, "restarting");
      try {
        relaunch(upgradeTarget, process.pid, passthroughArgs);
      } catch (err) {
        await reportUpgrade(intent.generation, "failed", {
          errorCode: "restart_failed",
          errorDetail: err instanceof Error ? err.message : String(err),
        });
        // 不 clearInflight：磁盘上已经是新版，下次任何启动都会自证成功。
        return;
      }
      triggerShutdown?.();
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      const errorCode = /checksum mismatch/i.test(message) ? "checksum_mismatch" : "download_failed";
      // 下载/校验失败时磁盘上的旧 exe 一个字节都没动，账本没有存在意义；成功送达
      // 之后由 reportUpgrade 的终态分支清掉。这里显式清是因为「失败」这条也要让
      // 下次启动老实重来（否则新进程会拿旧账本自证一个根本没发生的升级）。
      await reportUpgrade(intent.generation, "failed", { errorCode, errorDetail: message });
      clearInflightIfMatches(intent.generation);
    } finally {
      upgrading = false;
    }
  };

  const handleUpgradeIntent = (intent: DeviceUpgradeIntent | undefined): void => {
    if (!intent || upgrading) return;
    if (intent.generation <= claimedGeneration) return;
    if (!platformSupportsUpgrade) {
      // 服务端也会按上报平台拦一道；这里是「万一收到了」的兜底：明确报失败，
      // 而不是静默丢掉让页面一直排队。
      claimedGeneration = intent.generation;
      void reportUpgrade(intent.generation, "failed", {
        errorCode: "platform_unsupported",
        errorDetail: `本机平台 ${platformTag} 不在发布矩阵里（支持 win32-x64 / linux-x64 / linux-arm64 / darwin-arm64）`,
      });
      return;
    }
    if (!intent.force && !deviceQuiet()) {
      if (waitingGeneration !== intent.generation) {
        waitingGeneration = intent.generation;
        void reportUpgrade(intent.generation, "waiting_idle");
      }
      return;
    }
    claimedGeneration = intent.generation;
    void executeUpgrade(intent);
  };

  /** 上一份权限快照的签名：只有变了才重写配置，避免每 10s 都动派生配置。 */
  let lastPermissionSignature = "";

  /**
   * 把轮询结果里的权限快照落盘，并在签名变化时重算派生配置。
   *
   * 为什么要落盘：私聊闸门与文件读写闸门都在**子进程**里判定（supervisor 不跑
   * agent），子进程读不到 supervisor 的内存，只能读文件 —— 见
   * agent-permissions.ts 顶部对这条设计的说明。
   *
   * 为什么要「签名变了才写」：轮询 10s 一次，无脑写盘既是无谓 IO，也会让
   * opencode 每轮都重载配置。签名只含权限与行为规范，不含 desiredState。
   */
  const applyPermissionSnapshot = (snapshot: unknown): void => {
    const parsed: PermissionSnapshot | null = parseControlPermissions(snapshot);
    // 整份响应里连 agents 数组都没有（非预期形状）→ 保留磁盘上那一份，绝不主动
    // 删除：删了等于把上一轮管理员设的限制悄悄打开。
    if (!parsed) return;
    // 再合并一层（审查 S4）：服务端回滚到旧版本时，响应里的每一行都**没有权限
    // 字段**。直接覆盖会把这些字段写成 undefined —— 等于一次回滚把所有限制抹掉。
    // 合并规则是「只有明确 true/false 才更新」，详见 mergePermissionSnapshot。
    const merged = mergePermissionSnapshot(loadPermissionSnapshot(), parsed);
    const signature = permissionSignature(merged);
    if (signature === lastPermissionSignature) return;
    lastPermissionSignature = signature;
    if (!writePermissionSnapshot(merged)) {
      console.error("supervisor: 权限快照落盘失败，闸门将沿用上一份");
      return;
    }
    // 权限变了就重算派生配置：原本配置只在 agent 开口那一轮前算，管理员关掉
    // 读写后要等该 agent 下一次发言才落盘，这段窗口里磁盘上仍是可读写版本。
    for (const agent of bound) {
      syncAgentPermissionConfig(agent.agent, merged);
    }
    // 工作目录变了 → 热重启这个 agent：cwd 是子进程 spawn 时的属性，改配置
    // 不重启永远不生效 —— 这正是「保存完工作目录，CLI 没自动重启」的设备端
    // 补偿。web 保存后会 POST /restart 推进 control 版本，那条路也会重启；
    // 这里兜住「版本没推进但目录确实变了」的窗口，两条路幂等（重启两次的
    // 代价是几秒空窗，比「配置存了但一直不生效」便宜得多）。
    for (const agent of bound) {
      const entry = managed.get(supervisedKey(agent));
      if (!entry) continue;
      const dir = findPermissionEntry(merged, { agent: agent.agent })?.workDir?.trim();
      if ((entry.workDir ?? "") === (dir ?? "")) continue;
      entry.workDir = dir;
      if (entry.desired === "running" && entry.state === "running") {
        console.error(`agent ${entry.agent} workdir changed, restarting to apply: ${dir || "(default)"}`);
        restartAgent(entry);
      }
    }
  };

  /**
   * 本机常驻自愈是否就位。**只在这里算一次**：`serviceHealth()` 会起一个
   * `schtasks /Query` 子进程，放进制 10 秒的轮询里就是每 10 秒一个进程。
   * 结论随每轮轮询上报，装/卸自愈后重启 supervisor 即刷新。
   */
  const serviceHealth = supervisor.serviceHealth?.() ?? null;

  /**
   * 各 agent CLI 的路径/版本。**只读内存快照**，绝不在这里起子进程：轮询 10 秒
   * 一拍，探测一次 `--version` 就要几百毫秒到数秒。首次运行为空表，后台探完
   * 下一轮自然带上；TTL（6 小时）到了或新绑了 agent 才重探。
   */
  const cliInfoProbe = supervisor.agentCliInfoProbe ?? new AgentCliInfoProbe();

  /** 当前各 agent 的实际状态（启停回执），每轮轮询上报。 */
  const observedNow = (): ObservedAgentState[] => {
    const cliInfo = cliInfoProbe.snapshot();
    return observedAgentStates(
      [...managed].map(([key, entry]) => ({
        key,
        state: entry.state,
        desired: entry.desired,
        restarts: entry.restarts,
        lastExitCode: entry.lastExitCode,
        ...(entry.seenVersion !== undefined ? { seenVersion: entry.seenVersion } : {}),
      })),
      bound.map((agent) => agent.agent),
    ).map((state) => {
      const info = cliInfo.get(state.agent);
      if (!info) return state;
      // 只补探测到的字段：没探到就别带空串，服务端按「缺省=保留旧值」处理。
      return {
        ...state,
        ...(info.cliPath ? { cliPath: info.cliPath } : {}),
        ...(info.cliVersion ? { cliVersion: info.cliVersion } : {}),
      };
    });
  };

  /** 上次看到的期望状态与版本。失败时返回空 Map，applyControlStates 读作
   * 「什么都别改」—— 服务端抖动绝不能把操作员留着运行的 agent 停掉。 */
  const fetchControlSnapshot = async (): Promise<{
    desired: Map<string, ControlIntent>;
    upgrade?: DeviceUpgradeIntent;
  }> => {
    const desired = new Map<string, ControlIntent>();
    try {
      // 后台刷一次 agent CLI 的路径/版本（TTL 内/正在探时是空操作）。放这里是
      // 因为它天然是「每 10 秒一次」的心跳点：探测失败只影响版本号晚几轮才有，
      // 完全不影响下面的启停与升级。
      cliInfoProbe.refresh(bound.map((agent) => agent.agent));
      const snapshot = await api.fetchDeviceControl(nodeID, credentialID, deviceSecret, {
        version: currentVersion,
        platform: platformTag,
        // 后台「机器名称」在机器昵称为空时用它兜底。同一次 10 秒轮询顺带上报，
        // 不额外开通道；老服务端会忽略这个字段。
        hostname: os.hostname(),
        // 安装目录同理：详情页据此给精确到路径的排查指引，老服务端忽略。
        installDir,
        // 常驻自愈是否就位：没就位时「后台点启动」永远不会生效，页面要能说出来。
        ...(serviceHealth
          ? { serviceReady: serviceHealth.ready, serviceDetail: serviceHealth.detail }
          : {}),
        // 启停回执：本机各 agent 现在实际是什么状态。服务端据此把「已下发」升级成
        // 「已生效 / 执行失败（原因）」。老服务端忽略这个字段。
        //
        // **spawn 之前那次拉取不能带**：那时 managed 还是空表，observedAgentStates
        // 会把每一个绑定过的 agent 都判成 missing，服务端当场落库成「执行失败：本机
        // PATH 上没有 xxx 命令」—— 每次开机都假报警 10 秒（下一次轮询才纠正）；
        // 万一进程在这 10 秒里退出，这条假结论就永久留在页面上了。
        ...(managed.size > 0 ? { observed: observedNow() } : {}),
      });
      // 权限快照：先落盘，再收敛启停 —— 闸门依赖它，落盘失败只记日志（最坏
      // 结果是沿用上一份，不能因为写不了文件就把轮询判失败）。
      applyPermissionSnapshot(snapshot);
      for (const state of snapshot.agents) {
        if (!state.agent) continue;
        // 只认识 running / stopped 两个动作；其它值（服务端以后新增的动作）
        // **静默忽略**。这条前向兼容是有代价换来的：旧设备遇到不认识的
        // desiredState 若按「非 stopped 即 running」处理，会在新服务端推出
        // 「drain」这类动作时反手把 agent 拉起来；若按「不认识就报错」处理，
        // 旧设备会在轮询时崩掉/退出，等于升级一次服务端就下线所有老设备。
        if (state.desiredState !== "running" && state.desiredState !== "stopped") continue;
        desired.set(state.agent, {
          state: state.desiredState,
          version: typeof state.version === "number" ? state.version : 0,
        });
      }
      return snapshot.upgrade ? { desired, upgrade: snapshot.upgrade } : { desired };
    } catch (err) {
      console.error("supervisor: control poll failed:", err instanceof Error ? err.message : String(err));
      // 轮询失败 = 什么都不改：既不收敛启停，也不碰升级。
      return { desired };
    }
  };

  const fetchControlStates = async (): Promise<Map<string, ControlIntent>> =>
    (await fetchControlSnapshot()).desired;

  const stopAgent = (entry: SupervisedAgent): void => {
    if (entry.desired === "stopped") return;
    entry.desired = "stopped";
    if (entry.timer) {
      clearTimeout(entry.timer);
      entry.timer = undefined;
    }
    entry.state = "stopped";
    entry.child?.kill("SIGTERM");
  };

  const startAgent = (entry: SupervisedAgent): void => {
    if (entry.desired === "running") return;
    entry.desired = "running";
    if (entry.timer) {
      clearTimeout(entry.timer);
      entry.timer = undefined;
    }
    // Fresh budget: an operator-stopped-then-started agent must not inherit the
    // backoff tier of a crash that predated the stop.
    entry.restarts = 0;
    launch(entry);
  };

  /**
   * 只重启这一个 agent（服务端 restart 指令）。杀进程 → exit 回调里立刻重拉，
   * 同机其他 agent 不受影响 —— 这正是它相对 `agentsbb restart` 的意义。
   */
  const restartAgent = (entry: SupervisedAgent): void => {
    entry.restarts = 0;
    entry.desired = "running";
    if (entry.timer) {
      clearTimeout(entry.timer);
      entry.timer = undefined;
    }
    if (!entry.child) {
      launch(entry);
      return;
    }
    entry.pendingRestart = true;
    entry.child.kill("SIGTERM");
  };

  const applyControlStates = (desired: Map<string, ControlIntent>): void => {
    for (const [key, entry] of managed) {
      // per-agent 运维子进程（ops@<agentRC>）共享 "ops" 的控制状态。
      const intent = desired.get(controlKeyFor(key));
      // An agent the supervisor never started (its CLI is not on PATH) is not
      // ours to converge; the server still lists it because the node is bound.
      if (!entry || !intent) continue;
      // 第一次同步只记录版本，不当成「刚被要求重启」—— 否则每次 supervisor
      // 启动都会把已经在跑的 agent 停一遍。
      const versionChanged = entry.seenVersion !== undefined && entry.seenVersion !== intent.version;
      entry.seenVersion = intent.version;
      if (intent.state === "stopped") {
        stopAgent(entry);
        continue;
      }
      if (versionChanged && entry.desired === "running" && entry.state === "running") {
        restartAgent(entry);
        continue;
      }
      startAgent(entry);
    }
  };

  // Ask once before spawning: without this, rebooting a machine would briefly
  // start every agent the operator had stopped, then kill them again on the
  // first poll — visible as a spurious online blip on the admin page.
  const initialDesired = await fetchControlStates();

  for (const agent of bound) {
    // The built-in ops agent has no PATH-installed CLI of its own; the child
    // (`agentsbb run --agent ops`) installs opencode itself before connecting.
    if (agent.agent !== OPS_AGENT_NAME) {
      const local = found.find((f) => f.name === agent.agent);
      if (!local) {
        console.error(`agent CLI ${agent.agent} not found on PATH; skipping`);
        continue;
      }
    }
    const key = supervisedKey(agent);
    const runArgs = ["run", "--agent", agent.agent];
    if (supervisor.model) runArgs.push("--model", supervisor.model);
    // per-agent 运维子进程用独立 workdir（opencode 会话状态按目录隔离，
    // 共享目录会让多个 ops 子进程互相踩会话文件）。
    if (agent.agent === OPS_AGENT_NAME && agent.opsFor) {
      runArgs.push("--ops-suffix", agent.opsFor);
    }
    // 机器级 ops：把本机绑定的智能体名带过去。它没有进程级作用域，每轮靠
    // 用户消息里点名的那个名字定对象（见 ops-scope.ts）—— 没有这份清单，
    // 提示词只能让模型去猜「本机有哪些智能体」。
    if (agent.agent === OPS_AGENT_NAME && !agent.opsFor) {
      const names = [...new Set(bound.map((b) => b.agent).filter((n) => n && n !== OPS_AGENT_NAME))];
      if (names.length > 0) runArgs.push("--ops-agents", names.join(","));
    }
    const intent = initialDesired.get(agent.agent);
    const desired = intent?.state ?? "running";
    const entry: SupervisedAgent = {
      agent: key,
      runArgs,
      childCreds: {
        nodeId: agent.nodeId,
        token: agent.token,
        credentialId: agent.credentialId,
        deviceSecret: agent.deviceSecret,
        serverUrl: creds.serverUrl,
      },
      restarts: 0,
      startedAt: Date.now(),
      lastExitCode: null,
      state: desired === "running" ? "running" : "stopped",
      desired,
      ...(intent ? { seenVersion: intent.version } : {}),
      ...(agent.agent === OPS_AGENT_NAME && agent.opsFor ? { opsScope: agent.opsFor } : {}),
    };
    managed.set(key, entry);
    // 初始 workDir 取快照里的**原始值**（不做存在性校验，校验在 launch 里做）：
    // 这样后续轮询的变更检测比较的是同一语义的值，不会在启动后误判一次变更。
    if (agent.agent !== OPS_AGENT_NAME && !agent.opsFor) {
      const snapDir = findPermissionEntry(loadPermissionSnapshot(), { agent: agent.agent })?.workDir?.trim();
      if (snapDir) entry.workDir = snapDir;
    }
    if (desired === "running") {
      launch(entry);
    } else {
      console.error(`agent ${agent.agent} is stopped by the operator; leaving it down`);
    }
  }
  if (managed.size === 0) {
    throw new Error("none of the bound agent CLIs is available on this machine's PATH");
  }
  const runningCount = [...managed.values()].filter((entry) => entry.desired === "running").length;
  opts.stdout.write(`agentsbb supervisor: ${runningCount} of ${managed.size} agent(s) online\n`);
  // Publish the runtime state now that the agent set is final: this is what
  // `agentsbb status` reads back, so it must happen after the map is built
  // (and not before, or it would report zero agents).
  try {
    supervisor.onStarted?.([...managed.values()].map((entry) => entry.agent));
  } catch (err) {
    console.error("supervisor: could not record runtime state:", err instanceof Error ? err.message : String(err));
  }

  // 上一轮升级的收尾（交换已做、重启已发生）：由**新进程**自证版本并回报。
  void finishInflightUpgrade();

  const controlPollMs = supervisor.controlPollIntervalMs ?? SUPERVISOR_CONTROL_POLL_MS;
  // 轮询心跳 + 看门狗（2026-11-04 事故修复②）。
  //
  // 事故形态：supervisor 的 setInterval 定时器链断裂后进程仍活着（子进程照常
  // 收发 IM），但轮询静默停止 —— 权限快照被写成空表、启停/升级意图再也收不到，
  // 没有任何日志能暴露它。marker 实验（手写一个 updatedAt 很旧的 marker 快照，
  // 35s 不被恢复）才确认定时器已死。
  //
  // 兜底分两层：
  //  1. lastControlPollAt：每次轮询回调（无论成功失败）都刷新的时间戳；
  //  2. 独立看门狗定时器：发现时间戳陈旧（> poll*5，留足余量）就告警并
  //     **重建** controlTimer —— 重新 setInterval 即可修复定时器链断裂类故障。
  // 看门狗自身不能成为新故障源：检测与重建全部 try/catch 包裹。
  let lastControlPollAt = Date.now();
  const runControlPoll = (): void => {
    lastControlPollAt = Date.now();
    void fetchControlSnapshot().then(({ desired, upgrade }) => {
      applyControlStates(desired);
      handleUpgradeIntent(upgrade);
      // 顺手重投之前没送达的进度回传（网络刚恢复时最先该做的事）。
      void flushPendingReports();
    });
  };
  let controlTimer: NodeJS.Timeout = setInterval(runControlPoll, controlPollMs);
  const armControlTimer = (): void => {
    controlTimer = setInterval(runControlPoll, controlPollMs);
    if (typeof controlTimer.unref === "function") controlTimer.unref();
  };
  // The poll must never be the reason the process stays alive; `await stopped`
  // is what holds the supervisor open.
  if (typeof controlTimer.unref === "function") controlTimer.unref();

  // 看门狗节奏见 controlWatchdogSpec：周期 = 轮询 × 3，阈值 = 轮询 × 5。
  const { periodMs: watchdogPeriodMs, staleMs: watchdogStaleMs } = controlWatchdogSpec(controlPollMs);
  const controlWatchdog: NodeJS.Timeout = setInterval(() => {
    try {
      const stalledMs = Date.now() - lastControlPollAt;
      if (stalledMs <= watchdogStaleMs) return;
      console.error(
        `supervisor: CONTROL POLL STALLED for ${Math.round(stalledMs / 1000)}s`
        + ` (threshold ${Math.round(watchdogStaleMs / 1000)}s) — rebuilding the poll timer`
        + " (permissions/start-stop/upgrade intents were not being received)",
      );
      clearInterval(controlTimer);
      // 重建即修复：新的 setInterval 重新挂上完整定时器链。立即先跑一次，
      // 别等下一个完整周期（权限快照可能已经陈旧很久了）。
      runControlPoll();
      armControlTimer();
    } catch (err) {
      // 看门狗绝不能把 supervisor 弄挂：它只是兜底，检测失败就等下一轮再试。
      console.error(
        "supervisor: control poll watchdog check failed:",
        err instanceof Error ? err.message : String(err),
      );
    }
  }, watchdogPeriodMs);
  if (typeof controlWatchdog.unref === "function") controlWatchdog.unref();

  const shutdown = (): void => {
    const first = !stopping;
    stopping = true;
    clearInterval(controlTimer);
    clearInterval(controlWatchdog);
    for (const entry of managed.values()) {
      if (entry.timer) {
        clearTimeout(entry.timer);
        entry.timer = undefined;
      }
      entry.state = "stopped";
      entry.child?.kill("SIGTERM");
    }
    // 只通知一次：SIGINT 之后往往还会来一个 SIGTERM。
    if (first) {
      try {
        supervisor.onStopped?.();
      } catch {
        // 清不掉状态文件不影响退出。
      }
    }
    // Returning instead of looping forever lets the process exit once the
    // children are gone; `process.on` below replaces Node's default SIGTERM
    // behaviour, so without this the supervisor would outlive its agents.
    resolveStopped();
    // 兜底强退：主路径是「放掉端口锁 → 事件循环变空 → 自然退出」，但只要有
    // 任何一处还拖着句柄（第三方 SDK 的 keep-alive socket、库内部 timer），
    // 进程就会停在「已经停止却不退出」的状态，升级接力只能判定 pid_timeout，
    // 最后把设备留在僵尸态。宽限期到点直接 exit —— 此刻定时器全清、子进程全停、
    // 状态文件已写，强退不丢任何东西。
    // 默认只在安装版 exe 里生效：测试会把 shutdown 当普通函数调用，一个真的
    // 8 秒后 exit 的定时器会把 vitest worker 带走。
    const hardExitMs =
      opts.shutdownGraceMs ?? (isSeaExecutable(process.argv[1]) ? SHUTDOWN_HARD_EXIT_MS : 0);
    if (hardExitMs > 0) {
      const hardExit = setTimeout(() => {
        console.error(`supervisor: still alive ${hardExitMs}ms after shutdown — forcing exit`);
        process.exit(0);
      }, hardExitMs);
      if (typeof hardExit.unref === "function") hardExit.unref();
    }
  };
  // 升级流程在轮询回调里触发退出（交换完成之后），这里把 shutdown 交出去。
  triggerShutdown = shutdown;
  if (opts.onSupervisorSignal) {
    opts.onSupervisorSignal(shutdown);
  } else {
    process.on("SIGINT", shutdown);
    process.on("SIGTERM", shutdown);
  }
  await stopped; // supervise until told to stop
}
