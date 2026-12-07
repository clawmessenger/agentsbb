import { describe, expect, it } from "vitest";
import {
  decodeSuperWagieModel,
  encodeSuperWagieModel,
  superWagieModelRef,
} from "./superwagie-client.js";

describe("superwagie 模型路由编解码", () => {
  it("普通 model id 往返无损", () => {
    const encoded = encodeSuperWagieModel("big-pickle");
    expect(encoded).toMatch(/^[A-Za-z0-9][A-Za-z0-9._-]*$/);
    expect(decodeSuperWagieModel(encoded)).toBe("big-pickle");
  });

  it("含空格/中点/中文/多斜杠的 model id 往返无损", () => {
    for (const raw of [
      "glm-5.3-flash · WorkBuddy-cn",
      "route/auto",
      "deepseek-v4.1-flash · WorkBuddy-cn",
    ]) {
      const encoded = encodeSuperWagieModel(raw);
      // 编码结果必须能拼成虾说的单斜杠路由（ROUTE_RE）。
      expect(`${"wb-proxy"}/${encoded}`).toMatch(/^[A-Za-z0-9][A-Za-z0-9._-]*\/[A-Za-z0-9][A-Za-z0-9._:-]*$/);
      expect(decodeSuperWagieModel(encoded)).toBe(raw);
    }
  });

  it("superWagieModelRef 把路由解成 {providerID,id}", () => {
    const route = `wb-proxy/${encodeSuperWagieModel("glm-5.3-flash · WorkBuddy-cn")}`;
    expect(superWagieModelRef(route)).toEqual({
      providerID: "wb-proxy",
      id: "glm-5.3-flash · WorkBuddy-cn",
    });
  });

  it("非法路由返回 null", () => {
    expect(superWagieModelRef("nonsense")).toBeNull();
    expect(superWagieModelRef("/x")).toBeNull();
    expect(superWagieModelRef("opencode/notencoded")).toBeNull();
  });
});
