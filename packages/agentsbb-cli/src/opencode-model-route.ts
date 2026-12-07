import { modelListSpec } from "./model-catalog.js";

/**
 * opencode 的模型路由修复（provider.no-route 兜底）。
 *
 * 背景（2026-12-02 现场实测，本机 opencode 2.1.4 + wb-proxy 供应商）：
 *   `opencode models` 输出的真实模型 id 可以携带**展示后缀**——
 *     wb-proxy/glm-5.3-flash · WorkBuddy-cn
 *   而 wire 协议上的模型路由是裸 slug（`wb-proxy/glm-5.3-flash`）：目录侧的
 *   ROUTE_RE 与 web 端 normalizeCatalog 的 segment() 判据同源，都不容空白与
 *   `·`，所以带后缀的真实 id 根本存不进目录。目录于是退而求其次，把网关
 *   `/v1/models` 探测到的裸 slug 补进面板 —— 用户看到并保存的是裸路由，
 *   注入 `--model wb-proxy/glm-5.3-flash` 后 opencode 找不到这个模型，
 *   整轮报 `provider.no-route`（「Model unavailable」）。
 *
 * 修复思路：注入前拿 `opencode models` 的**原始 id 清单**做一次映射 ——
 * 裸路由精确命中就原样透传；命中不了就找「裸路由 + 展示后缀」形状的真实 id
 * （前缀相同、余下部分以 `·` 开头）替换。清单带 TTL 缓存，列举失败或找不到
 * 映射时一律原样透传，行为与修复前完全一致（不会引入新的失败面）。
 */

const DEFAULT_TTL_MS = 10 * 60_000;

export interface OpenCodeRouteRepairer {
  /**
   * 把将要注入的模型路由修成 opencode 真正认识的 id。
   * undefined / 无斜杠的路由原样返回；任何失败都透传，绝不抛错阻塞轮次。
   */
  repair(model: string | undefined): Promise<string | undefined>;
  /** 启动时后台预热清单，把首次对话的映射成本提前摊掉。 */
  warm(): void;
}

/**
 * 从 `opencode models` 的文本输出提取真实模型 id。
 *
 * ⚠️ 整行（去首尾空白）就是 id，不能按空格截断：wb-proxy 这类 provider 的
 * 模型 key 本身携带展示后缀（`wb-proxy/glm-5.3-flash · WorkBuddy-cn`，
 * 2026-12-02 真机实测：`--model wb-proxy/glm-5.3-flash · WorkBuddy-cn` 能跑，
 * 截断后的裸 slug 报 provider.no-route）。`opencode models` 的非 verbose 输出
 * 一行一条 id，没有独立的 label 列。
 */
export function parseOpenCodeModelIds(output: string): string[] {
  const ids: string[] = [];
  const seen = new Set<string>();
  for (const rawLine of output.split("\n")) {
    const line = rawLine.trim().replace(/\r$/, "");
    if (!line) continue;
    const firstToken = line.split(/\s+/)[0];
    if (!firstToken || !firstToken.includes("/")) continue;
    if (firstToken.startsWith('"') || firstToken.startsWith("{") || firstToken.startsWith("[")) continue;
    // 跳过 PROVIDER/MODEL 之类的表头行。
    if (firstToken === firstToken.toUpperCase()) continue;
    if (seen.has(line)) continue;
    seen.add(line);
    ids.push(line);
  }
  return ids;
}

/**
 * 裸路由 → 真实 id：真实 id 以裸路由为前缀，余下部分（去空白后）以 `·` 开头。
 * 多条命中取最短（后缀最短的最可能是同一模型的默认变体），仍并列取字典序，
 * 保证结果确定。
 */
export function matchSuffixedOpenCodeId(bareRoute: string, ids: readonly string[]): string | null {
  const hits = ids
    .filter((id) => id.startsWith(bareRoute) && id.slice(bareRoute.length).trimStart().startsWith("·"))
    .sort((a, b) => a.length - b.length || a.localeCompare(b));
  return hits[0] ?? null;
}

/**
 * 跨运行时别名归一：把不同来源的 id 折成同一个比较键，只用于查找，不改写配置。
 *
 * 现场（2026-12-04）：设备目录是**多运行时合并**的，omp 的
 * `quukk/DeepSeek-V4-Flash-A` 能被面板选中并存成默认模型，但 opencode 的目录里
 * 只有 `quukk/deepseek-v4-flash`，于是每一轮都被判 `Model unavailable`。
 * 归一忽略大小写、展示后缀（` · ...`）、池后缀（`__wb-cn` 等）与 omp 的
 * agent 变体标记（末尾 `-A`）；命中后换成 opencode 自己清单里的真实 id。
 */
export function normalizeOpenCodeModelKey(id: string): string {
  return id
    .split("·")[0]
    .trim()
    .toLowerCase()
    .replace(/__wb-[a-z]+$/, "")
    .replace(/-a$/, "")
    .replace(/_/g, "-");
}

export function matchAliasOpenCodeId(route: string, ids: readonly string[]): string | null {
  const key = normalizeOpenCodeModelKey(route);
  if (!key) return null;
  const hits = ids
    .filter((id) => normalizeOpenCodeModelKey(id) === key)
    // 带展示后缀的真实 id 优先（更可能是当前供应商实际可用的那一个）。
    .sort((a, b) => b.length - a.length || a.localeCompare(b));
  return hits[0] ?? null;
}

/**
 * 彻底认不出来的 route 不能让整轮失败：挑一个 opencode 自己清单里的通用路由
 * 兜底。优先 `wb-proxy/route/auto`（本机实测可用），其次第一个 WorkBuddy-cn
 * 变体，最后退到清单第一条；清单为空时由调用方原样透传。
 */
function fallbackOpenCodeId(ids: readonly string[]): string | null {
  return ids.find((id) => id === "wb-proxy/route/auto")
    ?? ids.find((id) => id.includes("· WorkBuddy-cn"))
    ?? ids[0]
    ?? null;
}

export function createOpenCodeRouteRepairer(opts: {
  /** 执行 `opencode models` 并返回原始 stdout（由调用方负责超时与字节上限）。 */
  listModels: () => Promise<string>;
  ttlMs?: number;
  logger?: (message: string) => void;
}): OpenCodeRouteRepairer {
  const ttlMs = opts.ttlMs ?? DEFAULT_TTL_MS;
  const logger = opts.logger;
  let cached: string[] | null = null;
  let cachedAt = 0;
  let inflight: Promise<string[] | null> | null = null;

  const describe = (err: unknown): string => (err instanceof Error ? err.message : String(err));

  const loadIds = async (force: boolean): Promise<string[] | null> => {
    if (!force && cached && Date.now() - cachedAt < ttlMs) return cached;
    if (!inflight) {
      inflight = opts
        .listModels()
        .then((stdout) => {
          const ids = parseOpenCodeModelIds(stdout);
          if (ids.length === 0) {
            logger?.("opencode route repair: `opencode models` produced no ids; leaving routes untouched");
            return cached;
          }
          cached = ids;
          cachedAt = Date.now();
          return ids;
        })
        .catch((err) => {
          logger?.(`opencode route repair: listing failed, routes pass through (${describe(err)})`);
          return cached;
        })
        .finally(() => {
          inflight = null;
        });
    }
    return inflight;
  };

  return {
    async repair(model) {
      if (!model || !model.includes("/") || /\s/.test(model)) return model;
      const ids = await loadIds(false);
      if (!ids) return model;
      if (ids.includes(model)) return model;
      const hit = matchSuffixedOpenCodeId(model, ids);
      if (hit) {
        logger?.(`opencode route repair: ${model} -> ${hit}`);
        return hit;
      }
      const alias = matchAliasOpenCodeId(model, ids);
      if (alias && alias !== model) {
        logger?.(`opencode route repair (alias): ${model} -> ${alias}`);
        return alias;
      }
      const fallback = fallbackOpenCodeId(ids);
      if (fallback && fallback !== model) {
        logger?.(`opencode route repair: ${model} is not an opencode model id; falling back to ${fallback}`);
        return fallback;
      }
      return model;
    },
    warm() {
      if (modelListSpec("opencode")) void loadIds(false);
    },
  };
}
