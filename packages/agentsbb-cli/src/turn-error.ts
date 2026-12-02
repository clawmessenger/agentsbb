// 本轮失败分类：把 agent 进程的失败原因（`agent exited with code N: <stderr 尾巴>`）
// 归一成一个**稳定、可枚举、可传输**的短码，随 chat_stream 失败终帧的
// error_code 发给 web，由前端翻成一句用户看得懂的话。
//
// 为什么必须归一成短码、不能直接透传 stderr：
//   1. web 端 parseChatStreamEvent 把 error_code 当**标识符**校验（无控制字符、
//      无首尾空白、≤256 字节）。stderr 里一个换行就让整帧判为无效被丢弃 ——
//      前端于是只剩「正在思考」永远转圈，这正是「模型额度用完也一直转圈」的
//      根因之一（0.2.37 之前还把 errMsg.slice(0,120) 直接塞进 error_code）。
//   2. 同一种失败在各家运行时措辞不同（hermes/opencode 走 quukk 上游，
//      claude 走 Anthropic，openclaw 自成一派），前端不该认识二十种错误串。
//
// 判定顺序按「用户能采取的动作」排：额度/余额（换模型或充值）> 鉴权（换 key）
// > 超时（重试）> 限流（等一会）> 兜底。1308 必须先于 429 判 —— 上游把
// 5 小时额度耗尽也回 429，只是 body 里带 [1308]。

/**
 * 失败终帧上的 error_code 取值。**只增不改**：web 端按字面量分支渲染文案，
 * 改一个已发布的值等于让线上旧前端丢文案。新增语义就新增枚举。
 */
export type TurnErrorCode =
  /** 模型额度用完（5 小时/每日限额、配额上限）：等额度重置或换模型。 */
  | "model_quota_exhausted"
  /** 账户余额不足：需要充值，换模型没用。 */
  | "model_balance_exhausted"
  /** 鉴权失败（key 无效/过期/无权访问该模型）：去设备端换 key。 */
  | "model_auth_failed"
  /** 被限流（429 且不是额度耗尽）：稍后重试即可。 */
  | "model_rate_limited"
  /** 上游没有这个模型的可用服务：网关没给它配渠道，或服务方临时过载（503）。
   *  动作是**换模型**（或稍后重试），换 key、充值都没用。 */
  | "model_unavailable"
  /** 上游供应商内容安全拦截了这轮响应（AI SDK 的 finishReason=content-filter，
   *  opencode 抛 "Provider blocked the response"）。进程没崩、重试同一段内容
   *  大概率还是被拦：动作是**换个说法重试或换模型**。
   *  2026-11-18 现场：群聊「暗号」游戏一轮，opencode(big-pickle) 整轮零输出失败，
   *  误被兜底成 agent_failed，前端文案误导成「进程异常退出」。 */
  | "provider_blocked"
  /** 本轮跑超时被我们自己掐掉。 */
  | "turn_timeout"
  /** 会话队列满（1 在执行 + 1 排队），这条消息被直接丢弃。
   *  由 run.ts 的 SessionQueue 在忙碌时发出，不经过 classifyTurnError。 */
  | "agent_busy"
  /** 设备端读到的 stdout 超出硬上限，后半轮（含最终回答）没拿到：
   *  这不是「模型答完了」，必须让用户知道还要重试。 */
  | "output_truncated"
  /** agent 进程正常退出，但这一轮没有正常收尾（运行时自己 abort、
   *  finishReason 是 length/content_filter/error）：正文只有半句话。 */
  | "agent_incomplete"
  /** 其余一切失败（进程崩溃、输出解析失败、未知错误）。 */
  | "agent_failed";

const QUOTA_PATTERNS: readonly RegExp[] = [
  // quukk / 智谱系上游的 5 小时额度：`HTTP 429: [1308][已达到 5 小时的使用上限…]`
  /\[1308\]/,
  /使用上限/,
  /额度(?:已|不足|用完|用尽|耗尽)/,
  /配额(?:已|不足|用完|用尽|耗尽|超出)/,
  /insufficient_?quota/i,
  /exceeded your current quota/i,
  /out of credits/i,
];

const BALANCE_PATTERNS: readonly RegExp[] = [
  // 402 + insufficient balance：换模型也许还有别的余额，但当前这个模型付不起。
  /insufficient balance/i,
  /余额不足/,
  /欠费/,
  /\b402\b/,
  /payment required/i,
];

// 「这个模型上游没有可用服务」。两种现场：网关没给该模型配渠道（one-api 系
// 的 `分组 default 下模型 X 无可用渠道`），或服务方临时过载（`503` /
// `service unavailable`）。动作都是**换模型或稍后重试** —— 与鉴权失败（换 key）、
// 额度耗尽（等重置）必须分开，否则用户照着文案去改 key 只会白折腾。
// 2026-11-16 现场：claude 2.1.325 的活目录列出了 `claude-opus-5-5`（CLI 自带清单
// 里有），但网关分组没有它的渠道，选中即 503 —— 而当时归类落到 agent_failed，
// 前端只说「这一轮没跑起来」。这类「目录里能选、选了就失败」的情况必须自己说出来。
const UNAVAILABLE_PATTERNS: readonly RegExp[] = [
  /无可用渠道/,
  /no available channel/i,
  /no available provider(?:s)?/i,
  /\bno such model\b/i,
  /model not found/i,
  /model (?:_not_available|unavailable)/i,
  /api error: ?503/i,
  /api error: ?5\d\d/i,
  /service unavailable/i,
  /\b503\b.*\b(?:upstream|gateway|distributor)\b/i,
  // 上游 5xx（2026-12-02 现场）：codex 上游报 "high demand"（服务过载）与
  // `internal_server_error`（HTTP 500）——都落到 agent_failed 被说成「进程异常
  // 退出」，用户被误导去折腾模型配置。这些是上游临时故障，动作是稍后重试或
  // 换模型，必须归 model_unavailable。
  /internal[_ ]server[_ ]error/i,
  /high demand/i,
  /unexpected status 5\d\d/i,
];

// 上游供应商的内容安全拦截。opencode（AI SDK）在 finishReason 归一为
// content-filter 时抛 "Provider blocked the response"（opencode.exe 内实测：
// `ue.reason.normalized==="content-filter"` → fN("Provider blocked the response")）；
// 其他运行时可能透出 "content_filter" / "content filtered" 字样。这类失败
// **重试同一段内容没用**，文案要指向「换个说法或换模型」。
const PROVIDER_BLOCKED_PATTERNS: readonly RegExp[] = [
  /provider blocked/i,
  /content[_ -]?filte(?:r|red)/i,
];

const AUTH_PATTERNS: readonly RegExp[] = [
  /invalid api key/i,
  /incorrect api key/i,
  /invalid[_ ]?x-api-key/i,
  /unauthorized/i,
  /\b401\b/,
  /authentication(?:_error| failed| error)/i,
  // `no such model` / `model not found` 原本在这里，现归 UNAVAILABLE：那是
  // 「这个模型不存在」，动作是换模型；让用户去换 key 是错的动作。
  // 「需要登录 / 未登录」：kimi 的 `Tip: send /login to use Kimi for Code`、
  // Claude Code 的 `Please run /login` / `Invalid API key · Please run /login`。
  // 归到已有的 model_auth_failed：web 已发布文案（「去设备端换 key」），不需要
  // 改前端，也不必新增枚举值（新增码会让线上旧前端丢文案）。
  /\/login\b/i,
  /login required/i,
  /not logged in/i,
  /please (?:run |re-?)?login/i,
  /authentication required/i,
  /请先登录|未登录|需要登录/,
];

// 只认**我们自己**的超时措辞（agents.ts 的 `agent turn timeout after Nms`）。
// 不认泛化的 "timed out"：agent 的 stderr 里工具级超时很常见，那属于「这一轮
// 跑了但某步失败」，不该被说成「本轮执行超时」。
const TIMEOUT_PATTERNS: readonly RegExp[] = [
  /agent turn timeout/i,
  /turn timeout after/i,
];

const RATE_LIMIT_PATTERNS: readonly RegExp[] = [
  /\b429\b/,
  /rate[_ -]?limit(?:ed)?/i,
  /too many requests/i,
];

function matchesAny(text: string, patterns: readonly RegExp[]): boolean {
  return patterns.some((pattern) => pattern.test(text));
}

/**
 * 把一轮失败的原始错误串归类。**永不抛错、永不返回空**：分类只影响文案，
 * 不能因为它自己出错就把失败终帧也弄丢。
 */
export function classifyTurnError(raw: string): TurnErrorCode {
  const text = (raw ?? "").slice(0, 4000);
  // 用户主动停止（chat_stop）会把 agent 进程杀掉，错误串长得像崩溃。它不该
  // 被归成「模型额度用完」—— 调用方另有 aborted 分支，这里只是别误报。
  if (/agent turn aborted/i.test(text)) return "agent_failed";
  if (matchesAny(text, QUOTA_PATTERNS)) return "model_quota_exhausted";
  if (matchesAny(text, BALANCE_PATTERNS)) return "model_balance_exhausted";
  if (matchesAny(text, PROVIDER_BLOCKED_PATTERNS)) return "provider_blocked";
  if (matchesAny(text, UNAVAILABLE_PATTERNS)) return "model_unavailable";
  if (matchesAny(text, AUTH_PATTERNS)) return "model_auth_failed";
  if (matchesAny(text, TIMEOUT_PATTERNS)) return "turn_timeout";
  if (matchesAny(text, RATE_LIMIT_PATTERNS)) return "model_rate_limited";
  return "agent_failed";
}

/**
 * 一行给人看的中文说明，仅用于设备端日志（web 端有自己的一份文案表，
 * 两边按 TurnErrorCode 对齐而不是按字符串对齐）。
 */
export function describeTurnError(code: TurnErrorCode): string {
  switch (code) {
    case "model_quota_exhausted": return "模型额度已用完";
    case "model_balance_exhausted": return "模型账户余额不足";
    case "model_auth_failed": return "模型鉴权失败（key 无效/无权限）";
    case "model_rate_limited": return "模型请求被限流";
    case "model_unavailable": return "该模型在上游没有可用的服务渠道（未开通或临时过载）";
    case "provider_blocked": return "上游供应商内容安全拦截了这轮响应";
    case "turn_timeout": return "本轮执行超时";
    case "agent_busy": return "上一个任务还在执行，本条消息被丢弃";
    case "output_truncated": return "设备端输出超出上限被截断，本轮没有答完";
    case "agent_incomplete": return "运行时没有正常收尾，本轮没有答完";
    case "agent_failed": return "agent 执行失败";
  }
}

/**
 * 「没答完」时最后撞上的那步失败工具：自动补跑（buildAutoContinuationPrompt）
 * 靠它告诉 agent 上一轮卡在哪、错在哪。字段已在抛出点截断（cmd≤120、
 * output≤160 字符），不会再膨胀。
 */
export interface TurnFailedStep {
  /** 步骤名（如「执行命令」）。 */
  label: string;
  /** 失败的命令/入参摘要。 */
  command?: string;
  /** 工具的错误输出摘要。 */
  output?: string;
}

/**
 * 「这一轮没答完」的失败：进程可能 exit 0，但我们知道它不是一次完整的回答。
 *
 * 与普通 Error 的区别是带着**已经产出的正文**（partialText）——终帧必须把它
 * 一并带上，否则用户刚在气泡里看到的半句话会凭空消失，只剩一句「生成失败」。
 *
 * 什么时候抛它（都必须是**确定的不完整**，不能靠猜）：
 *   - stdout 超出硬上限，后半轮没读进来（output_truncated）；
 *   - 运行时自己说 abort / finishReason=length|content_filter|error（agent_incomplete）。
 */
export class TurnIncompleteError extends Error {
  readonly code: TurnErrorCode;
  readonly partialText: string;
  /** 仅 agent_incomplete 的「撞失败工具没下文」场景携带：供自动补跑。 */
  readonly failedStep?: TurnFailedStep;

  constructor(code: TurnErrorCode, partialText: string, detail?: string, failedStep?: TurnFailedStep) {
    super(detail ?? `turn incomplete: ${code}`);
    this.name = "TurnIncompleteError";
    this.code = code;
    this.partialText = partialText;
    if (failedStep) this.failedStep = failedStep;
  }
}

/**
 * 自动补跑的提示词：agent 上一轮「撞在失败的工具上就没下文」时，把失败原因
 * 回喂，让它先向用户交代一句、再换个写法把原来的请求办完。
 *
 * 为什么不续会话而是自包含提示词：opencode 每轮 `opencode run` 是新会话，
 * 续不上；自包含提示词对所有运行时（opencode/openclaw/hermes）一视同仁。
 * 原请求全文带上，失败的命令与错误输出带上，模型不需要任何上一轮的记忆。
 */
export function buildAutoContinuationPrompt(originalPrompt: string, incomplete: TurnIncompleteError): string {
  const step = incomplete.failedStep;
  const lines = [
    originalPrompt,
    "",
    "---",
    `系统提示（不要原样复述给用户）：你上一轮处理这个请求时没有答完——最后一步「${step?.label ?? "工具调用"}」失败了，之后你就停住了，用户只看到了半句话。`,
  ];
  if (step?.command) lines.push(`失败命令：${step.command}`);
  if (step?.output) lines.push(`错误输出：${step.output}`);
  lines.push(
    "请先用一句话向用户说明刚才那步为什么失败，然后换一种可行的写法继续把用户上面的请求办完。"
      + "如果失败原因是 shell 语法不兼容（command not found、不是 cmdlet、重定向报错等），"
      + "不要再猜 shell 种类：改用与 shell 无关的写法——读文件用内置文件工具、"
      + "运维动作用 agentsbb 子命令（status / logs / agent start|stop|restart）。",
  );
  return lines.join("\n");
}
