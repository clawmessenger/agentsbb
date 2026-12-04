import { describe, expect, it, vi } from "vitest";

import {
  createOpenCodeRouteRepairer,
  matchAliasOpenCodeId,
  matchSuffixedOpenCodeId,
  normalizeOpenCodeModelKey,
  parseOpenCodeModelIds,
} from "./opencode-model-route.js";

const SAMPLE_MODELS_OUTPUT = [
  "opencode/grok-code",
  "agent-plan/step-5-preview · WorkBuddy-cn",
  "wb-proxy/glm-5.2 · WorkBuddy-cn",
  "wb-proxy/glm-5.3-flash · WorkBuddy-cn",
  "wb-proxy/route/auto",
  "quukk/glm-5.2",
  "",
  "PROVIDER/MODEL",
].join("\n");

describe("parseOpenCodeModelIds", () => {
  it("提取每行首个含斜杠的 token，跳过表头与重复", () => {
    expect(parseOpenCodeModelIds(SAMPLE_MODELS_OUTPUT)).toEqual([
      "opencode/grok-code",
      "agent-plan/step-5-preview · WorkBuddy-cn",
      "wb-proxy/glm-5.2 · WorkBuddy-cn",
      "wb-proxy/glm-5.3-flash · WorkBuddy-cn",
      "wb-proxy/route/auto",
      "quukk/glm-5.2",
    ]);
  });

  it("空输出给出空清单", () => {
    expect(parseOpenCodeModelIds("")).toEqual([]);
    expect(parseOpenCodeModelIds("  \n \n")).toEqual([]);
  });
});

describe("matchSuffixedOpenCodeId", () => {
  const ids = parseOpenCodeModelIds(SAMPLE_MODELS_OUTPUT);

  it("裸路由命中带展示后缀的真实 id", () => {
    expect(matchSuffixedOpenCodeId("wb-proxy/glm-5.3-flash", ids)).toBe(
      "wb-proxy/glm-5.3-flash · WorkBuddy-cn",
    );
    expect(matchSuffixedOpenCodeId("agent-plan/step-5-preview", ids)).toBe(
      "agent-plan/step-5-preview · WorkBuddy-cn",
    );
  });

  it("裸路由与真实 id 完全一致时返回 null（无需修复）", () => {
    expect(matchSuffixedOpenCodeId("wb-proxy/route/auto", ids)).toBeNull();
    expect(matchSuffixedOpenCodeId("quukk/glm-5.2", ids)).toBeNull();
  });

  it("前缀只匹配到一半的模型不命中（glm-5.3 ≠ glm-5.3-flash）", () => {
    expect(matchSuffixedOpenCodeId("wb-proxy/glm-5.3", ids)).toBeNull();
  });

  it("完全未知的路由返回 null", () => {
    expect(matchSuffixedOpenCodeId("nowhere/nope", ids)).toBeNull();
  });
});

describe("matchAliasOpenCodeId", () => {
  const ids = [
    "quukk/deepseek-v4-flash",
    "wb-proxy/deepseek-v4.1-flash · WorkBuddy-cn",
    "wb-proxy/route/auto",
  ];

  it("omp 的 -A 变体归一到 opencode 的真实模型 id", () => {
    expect(matchAliasOpenCodeId("quukk/DeepSeek-V4-Flash-A", ids)).toBe("quukk/deepseek-v4-flash");
  });

  it("池后缀 __wb-cn 归一到带展示后缀的真实 id", () => {
    expect(matchAliasOpenCodeId("wb-proxy/deepseek-v4.1-flash__wb-cn", ids)).toBe(
      "wb-proxy/deepseek-v4.1-flash · WorkBuddy-cn",
    );
  });

  it("比较键忽略大小写、展示后缀与下划线", () => {
    expect(normalizeOpenCodeModelKey("quukk/DeepSeek-V4-Flash-A")).toBe("quukk/deepseek-v4-flash");
    expect(normalizeOpenCodeModelKey("wb-proxy/deepseek-v4.1-flash · WorkBuddy-cn")).toBe(
      "wb-proxy/deepseek-v4.1-flash",
    );
    expect(matchAliasOpenCodeId("QUUKK/DEEPSEEK_V4_FLASH", ids)).toBe("quukk/deepseek-v4-flash");
  });

  it("真正没有对应模型时返回 null（交给兜底路由）", () => {
    expect(matchAliasOpenCodeId("nowhere/nope", ids)).toBeNull();
  });
});

describe("createOpenCodeRouteRepairer", () => {
  const makeRepairer = (stdout: string, opts?: { fail?: boolean }) => {
    const listModels = opts?.fail
      ? vi.fn().mockRejectedValue(new Error("boom"))
      : vi.fn().mockResolvedValue(stdout);
    const repairer = createOpenCodeRouteRepairer({ listModels, logger: () => {} });
    return { listModels, repairer };
  };

  it("裸路由被映射成带后缀的真实 id", async () => {
    const { repairer } = makeRepairer(SAMPLE_MODELS_OUTPUT);
    expect(await repairer.repair("wb-proxy/glm-5.3-flash")).toBe(
      "wb-proxy/glm-5.3-flash · WorkBuddy-cn",
    );
  });

  it("真实 id 精确命中时原样透传且不重复列举", async () => {
    const { listModels, repairer } = makeRepairer(SAMPLE_MODELS_OUTPUT);
    expect(await repairer.repair("quukk/glm-5.2")).toBe("quukk/glm-5.2");
    expect(await repairer.repair("wb-proxy/route/auto")).toBe("wb-proxy/route/auto");
    expect(listModels).toHaveBeenCalledTimes(1);
  });

  it("跨运行时别名被换成 opencode 自己清单里的 id", async () => {
    const stdout = [
      "quukk/deepseek-v4-flash",
      "wb-proxy/glm-5.3-flash · WorkBuddy-cn",
      "wb-proxy/route/auto",
    ].join("\n");
    const { repairer } = makeRepairer(stdout);
    expect(await repairer.repair("quukk/DeepSeek-V4-Flash-A")).toBe("quukk/deepseek-v4-flash");
  });

  it("目录里完全没有的路由落到通用兜底，不让整轮失败", async () => {
    const { repairer } = makeRepairer(SAMPLE_MODELS_OUTPUT);
    expect(await repairer.repair("nowhere/nope")).toBe("wb-proxy/route/auto");
  });

  it("清单里没有 wb-proxy/route/auto 时退到第一条 WorkBuddy-cn 变体", async () => {
    const { repairer } = makeRepairer("wb-proxy/glm-5.3-flash · WorkBuddy-cn\nquukk/glm-5.2");
    expect(await repairer.repair("nowhere/nope")).toBe("wb-proxy/glm-5.3-flash · WorkBuddy-cn");
  });

  it("undefined / 无斜杠 / 含空白的值直接透传", async () => {
    const { listModels, repairer } = makeRepairer(SAMPLE_MODELS_OUTPUT);
    expect(await repairer.repair(undefined)).toBeUndefined();
    expect(await repairer.repair("glm-5.3-flash")).toBe("glm-5.3-flash");
    expect(await repairer.repair("wb-proxy/glm 5.3")).toBe("wb-proxy/glm 5.3");
    expect(listModels).not.toHaveBeenCalled();
  });

  it("列举失败时透传且不抛错", async () => {
    const { repairer } = makeRepairer("", { fail: true });
    expect(await repairer.repair("wb-proxy/glm-5.3-flash")).toBe("wb-proxy/glm-5.3-flash");
  });

  it("空清单同样透传", async () => {
    const { repairer } = makeRepairer("");
    expect(await repairer.repair("wb-proxy/glm-5.3-flash")).toBe("wb-proxy/glm-5.3-flash");
  });
});
