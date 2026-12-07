/**
 * SuperWagie (犇马) 本地 HTTP 客户端 —— 连接配置与模型目录的单一事实源。
 *
 * superwagie-turn.ts（回合执行）与 model-catalog.ts（模型目录发现）都要访问
 * 本机犇马的 HTTP 服务（opencode v2 API），且都要同一套连接配置与鉴权。放在
 * 这里避免两边各自读配置导致行为漂移，也不让 turn 与 catalog 互相 import。
 *
 * 连接配置的优先级（与 superwagie-turn.ts 原有语义一致，新增 settings.json 兜底）：
 *   1. 环境变量 SUPERWAGIE_PORT / SUPERWAGIE_TOKEN
 *   2. ~/.agentsbb/superwagie.json（显式配置）
 *   3. ~/.config/openchamber/settings.json 的 desktopLocalPort /
 *      desktopLocalClientToken（犇马桌面端真实写入的位置，实测可用）
 *   4. 默认值 60502 / 无 token
 *
 * 为什么必须有 (3)：本机实测 GET /api/model、POST /api/session、control 动作
 * 全部返回 401（需要 Bearer token），而升级后的本机并没有 superwagie.json。
 * 只读 (1)(2) 会让 superwagie 的每一轮对话和每一次目录请求都 401 失败。
 */

import { existsSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { homedir } from "node:os";
import { stateHome } from "./paths.js";

export interface SuperWagieConnection {
  port: string;
  token: string;
  dir: string;
  exe: string;
}

interface SettingsFile {
  desktopLocalPort?: number | string;
  desktopLocalClientToken?: string;
}

function readJSON<T>(path: string): T | null {
  try {
    if (!existsSync(path)) return null;
    return JSON.parse(readFileSync(path, "utf8")) as T;
  } catch {
    return null;
  }
}

/** 读犇马桌面端 settings.json（desktopLocalPort / desktopLocalClientToken）。 */
export function readDesktopSettings(): SettingsFile | null {
  return readJSON<SettingsFile>(join(homedir(), ".config", "openchamber", "settings.json"));
}

export function readSuperWagieConnection(): SuperWagieConnection {
  let explicit: Record<string, string | undefined> = {};
  for (const p of [join(stateHome(), "superwagie.json"), join(homedir(), ".agentsbb", "superwagie.json")]) {
    const parsed = readJSON<Record<string, string | undefined>>(p);
    if (parsed) { explicit = parsed; break; }
  }
  const settings = readDesktopSettings() ?? {};
  const env = process.env;
  return {
    port: env.SUPERWAGIE_PORT || explicit.port || String(settings.desktopLocalPort || "") || "60502",
    token: env.SUPERWAGIE_TOKEN || explicit.token || settings.desktopLocalClientToken || "",
    dir: env.SUPERWAGIE_DIR || explicit.dir || "",
    exe: env.SUPERWAGIE_EXE || explicit.exe || "",
  };
}

export function superWagieBaseURL(port: string): string {
  return `http://127.0.0.1:${port}`;
}

export function superWagieHeaders(token: string, json = false): Record<string, string> {
  return {
    ...(json ? { "Content-Type": "application/json" } : {}),
    ...(token ? { Authorization: `Bearer ${token}` } : {}),
  };
}

// ---- 模型路由编解码 --------------------------------------------------------
//
// 虾说的模型路由契约是严格单斜杠 `provider/model`，且每段只允许
// [A-Za-z0-9][A-Za-z0-9._:-]*（见 model-catalog.ts 的 ROUTE_RE）。犇马
// models.search 返回的 id 形如 `wb-proxy/glm-5.3-flash · WorkBuddy-cn`、
// `wb-proxy/route/auto` —— 含空格、中点、中文、多斜杠，裸用会被前端整包判非法。
// 因此目录里对外暴露的 model 段是 base64url 编码后的 modelID（前缀 `m` 保证
// 首字符合法），注入时再解码回原始 modelID 传给 session.create。

const ENCODED_PREFIX = "m";

export function encodeSuperWagieModel(modelID: string): string {
  return ENCODED_PREFIX + Buffer.from(modelID, "utf8").toString("base64url");
}

export function decodeSuperWagieModel(segment: string): string | null {
  if (!segment.startsWith(ENCODED_PREFIX) || segment.length <= ENCODED_PREFIX.length) return null;
  try {
    return Buffer.from(segment.slice(ENCODED_PREFIX.length), "base64url").toString("utf8");
  } catch {
    return null;
  }
}

/** 把一个 `provider/<encoded-model>` 路由解成犇马 session.create 的 model 字段。 */
export function superWagieModelRef(route: string): { providerID: string; id: string } | null {
  const slash = route.indexOf("/");
  if (slash <= 0) return null;
  const providerID = route.slice(0, slash);
  const id = decodeSuperWagieModel(route.slice(slash + 1));
  if (!providerID || !id) return null;
  return { providerID, id };
}

// ---- 模型目录 --------------------------------------------------------------

interface ModelsSearchResult {
  models?: Array<{ id?: string; name?: string; provider?: string }>;
  defaultModel?: string | null;
}

export interface SuperWagieCatalog {
  providers: Array<{ id: string; name: string; models: Array<{ id: string; name: string }> }>;
  defaultModel: string | null;
}

/**
 * 通过 control 动作 models.search 拿当前账号/目录的活模型清单，转成虾说目录。
 * 失败时抛出，由调用方（loader）降级为空目录 —— 与 CLI/probe 分支一致。
 */
export async function fetchSuperWagieCatalog(
  conn: SuperWagieConnection,
  signal?: AbortSignal,
): Promise<SuperWagieCatalog> {
  const base = superWagieBaseURL(conn.port);
  const resp = await fetch(`${base}/api/openchamber/control`, {
    method: "POST",
    headers: superWagieHeaders(conn.token, true),
    body: JSON.stringify({ action: "models.search", input: {} }),
    signal,
  });
  if (!resp.ok) throw new Error(`superwagie models.search -> HTTP ${resp.status}`);
  const data = (await resp.json()) as ModelsSearchResult;
  const providers = new Map<string, { id: string; name: string; models: Map<string, string> }>();
  for (const item of data.models ?? []) {
    const raw = (item.id ?? "").trim();
    const slash = raw.indexOf("/");
    if (slash <= 0) continue;
    const providerID = raw.slice(0, slash);
    const modelID = raw.slice(slash + 1);
    if (!providerID || !modelID) continue;
    const encoded = encodeSuperWagieModel(modelID);
    let group = providers.get(providerID);
    if (!group) {
      group = { id: providerID, name: item.provider || providerID, models: new Map() };
      providers.set(providerID, group);
    }
    group.models.set(encoded, item.name || modelID);
  }
  const out: SuperWagieCatalog = {
    providers: [...providers.values()].map((g) => ({
      id: g.id,
      name: g.name,
      models: [...g.models.entries()].map(([id, name]) => ({ id, name })),
    })),
    defaultModel: null,
  };
  // defaultModel 也用同一套编码，保证能通过 finalizeCatalog 的「在目录内」校验。
  const defRaw = (data.defaultModel ?? "").trim();
  const defSlash = defRaw.indexOf("/");
  if (defSlash > 0) {
    const route = `${defRaw.slice(0, defSlash)}/${encodeSuperWagieModel(defRaw.slice(defSlash + 1))}`;
    const [pid, mid] = route.split("/");
    if (out.providers.some((p) => p.id === pid && p.models.some((m) => m.id === mid))) {
      out.defaultModel = route;
    }
  }
  return out;
}
