// @vitest-environment node
import { describe, expect, it } from "vitest";
import { buildAutoContinuationPrompt, classifyTurnError, describeTurnError, TurnIncompleteError } from "./turn-error.js";

/** web 端 validChatIdentifier 的同款约束：无控制/格式字符、首尾无空白、≤256。 */
function isWireSafe(code: string): boolean {
  return code.length > 0 && code.length <= 256 && code.trim() === code && !/[\p{Cc}\p{Cf}]/u.test(code);
}

describe("classifyTurnError", () => {
  it("把 quukk 的 5 小时额度耗尽认成额度用完（429 不能先判成限流）", () => {
    // 线上 hermes 的真实 stderr（2026-10-19 18:13）
    const raw = "agent exited with code 1: HTTP 429: [1308][已达到 5 小时的使用上限。"
      + "您的限额将在 2026-10-19 19:40:03 重置。]\n  at request (llmapi.quukk.com:443)";
    expect(classifyTurnError(raw)).toBe("model_quota_exhausted");
  });

  it("各家措辞的额度问题都归到同一码", () => {
    const cases = [
      "Error: insufficient_quota: You exceeded your current quota, please check your plan",
      "OpenAI 400: 配额已用尽",
      "上游返回：模型额度已用完",
      "HTTP 429 rate_limit_exceeded: out of credits",
    ];
    for (const raw of cases) expect(classifyTurnError(raw)).toBe("model_quota_exhausted");
  });

  it("402 / 余额不足是「余额」而不是「额度」：补救方式不同", () => {
    const cases = [
      "openai error 402: Insufficient Balance",
      "HTTP 402 payment required",
      "账户余额不足，请充值",
    ];
    for (const raw of cases) expect(classifyTurnError(raw)).toBe("model_balance_exhausted");
  });

  it("鉴权与超时各归各码", () => {
    expect(classifyTurnError("401 Unauthorized: Invalid API key")).toBe("model_auth_failed");
    // 「模型不存在」不是鉴权问题（改 key 没用），归 model_unavailable。
    expect(classifyTurnError("{\"error\":{\"message\":\"no such model glm-9\"}}")).toBe("model_unavailable");
    expect(classifyTurnError("agent turn timeout after 300000ms")).toBe("turn_timeout");
  });

  // 现场（2026-11-16，claude 2.1.325 + 网关 llmapi.quukk.com）：活目录里列出了
  // claude-opus-5-5（CLI 自带清单带出来的），选中让网关转发时分组里没有它的渠道。
  // 当时归到 agent_failed，前端只说「这一轮没跑起来」，用户不知道是模型的事。
  it("上游没有该模型的可用渠道（503 / 无可用渠道）不归鉴权、也不归额度", () => {
    const cases = [
      "API Error: 503 分组 default 下模型 claude-opus-5-5 无可用渠道（distributor） (request id: 2026…)",
      "HTTP 503 Service Unavailable",
      "{\"error\":{\"message\":\"model not found: claude-opus-5-5\"}}",
      "no available providers for this model",
    ];
    for (const raw of cases) expect(classifyTurnError(raw)).toBe("model_unavailable");
  });

  // 现场（2026-12-02，codex）：上游过载报 "high demand"、HTTP 500 报
  // internal_server_error —— 都被兜底成 agent_failed，前端说「进程异常退出」，
  // 用户被误导去折腾模型配置。这些是上游临时故障，动作是稍后重试或换模型。
  it("上游 5xx（high demand / internal_server_error）归 model_unavailable", () => {
    const cases = [
      "codex exited with code 1: stream error: high demand on this model, please retry",
      "agent exited with code 1: {\"error\":{\"type\":\"internal_server_error\",\"message\":\"\"}}",
      "unexpected status 500 Internal Server Error: upstream reset",
    ];
    for (const raw of cases) expect(classifyTurnError(raw)).toBe("model_unavailable");
  });

  // 现场（2026-11-18，群聊「暗号」一轮，opencode/big-pickle）：上游供应商内容
  // 安全拦截，opencode 抛 "Provider blocked the response"（AI SDK finishReason
  // 归一为 content-filter），整轮零输出。误被兜底成 agent_failed，前端文案
  // 误导成「进程异常退出」。真实含义是供应商拦截 —— 换说法/换模型，不是查设备。
  it("供应商内容安全拦截归 provider_blocked，不落 agent_failed 兜底", () => {
    const cases = [
      "opencode session failed: Provider blocked the response",
      "provider blocked the response",
      "{\"finishReason\":\"content_filter\"}",
      "response was content filtered by the provider",
    ];
    for (const raw of cases) expect(classifyTurnError(raw)).toBe("provider_blocked");
  });

  it("纯限流（429 但不含额度语义）", () => {
    expect(classifyTurnError("HTTP 429 Too Many Requests")).toBe("model_rate_limited");
  });

  // 现场（2026-10-25 私聊）：用户自有设备的 kimi 只把 `Tip: send /login …` 打在
  // stdout 上就 exit 1，stderr 为空。这条消息就是「没配 key / 没登录」，
  // 前端该说的是「去设备端换 key」，不是「进程异常退出」。
  it("kimi / claude 的「去登录」提示归到鉴权失败", () => {
    const cases = [
      "agent exited with code 1:\n[stdout tail]\nTip: send /login to use Kimi for Code",
      "Invalid API key · Please run /login",
      "Please run /login",
      "Authentication required",
    ];
    for (const raw of cases) expect(classifyTurnError(raw)).toBe("model_auth_failed");
  });

  it("中文的「未登录」措辞同样归到鉴权失败", () => {
    for (const raw of ["请先登录", "未登录", "需要登录后再试"]) {
      expect(classifyTurnError(raw)).toBe("model_auth_failed");
    }
  });

  it("用户主动停止不该被说成额度问题", () => {
    expect(classifyTurnError("agent turn aborted")).toBe("agent_failed");
  });

  it("空串/垃圾输入兜底成 agent_failed，永不抛错", () => {
    expect(classifyTurnError("")).toBe("agent_failed");
    expect(classifyTurnError(undefined as unknown as string)).toBe("agent_failed");
    expect(classifyTurnError("\u0000\u0007")).toBe("agent_failed");
  });

  it("每个码都能翻成一句中文，且都能安全过 web 端标识符校验", () => {
    const codes = [
      classifyTurnError("[1308] 使用上限"),
      classifyTurnError("insufficient balance"),
      classifyTurnError("401"),
      classifyTurnError("429 too many requests"),
      classifyTurnError("503 无可用渠道"),
      classifyTurnError("agent turn timeout after 1ms"),
      classifyTurnError("boom"),
    ];
    for (const code of codes) {
      expect(isWireSafe(code)).toBe(true);
      expect(describeTurnError(code).length).toBeGreaterThan(0);
    }
  });
});

describe("buildAutoContinuationPrompt（撞失败工具后的自动补跑提示词）", () => {
  const err = new TurnIncompleteError(
    "agent_incomplete",
    "……",
    "turn ended on a failed 执行命令 with no follow-up text",
    { label: "执行命令", command: "Get-Content x -Tail 50", output: "Get-Content: command not found" },
  );

  it("带上原请求、失败步骤、命令与错误输出", () => {
    const prompt = buildAutoContinuationPrompt("设备上线", err);
    expect(prompt).toContain("设备上线");
    expect(prompt).toContain("执行命令");
    expect(prompt).toContain("Get-Content x -Tail 50");
    expect(prompt).toContain("command not found");
    // 必须提醒「别再猜 shell 种类」—— 0.2.47 写死 git-bash 的教训：真实 shell
    // 可能是 PowerShell，提示词只能给 shell 无关的通用指引。
    expect(prompt).toContain("shell 语法不兼容");
    expect(prompt).toContain("agentsbb 子命令");
  });

  it("没有 failedStep 时也能给出通用提示（不崩）", () => {
    const bare = new TurnIncompleteError("agent_incomplete", "半句", "aborted");
    const prompt = buildAutoContinuationPrompt("原问题", bare);
    expect(prompt).toContain("原问题");
    expect(prompt).toContain("没有答完");
  });
});
