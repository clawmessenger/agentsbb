// @vitest-environment node
import { existsSync, readFileSync, rmSync } from "node:fs";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { describe, expect, it } from "vitest";
import { buildImagePrompt, downloadImages, type FetchLike } from "./image-input.js";

function fakeFetch(bytesMap: Record<string, { ok: boolean; status: number; bytes: Buffer }>): FetchLike {
  return async (url) => {
    const entry = bytesMap[url];
    if (!entry) return { ok: false, status: 404, arrayBuffer: async () => new ArrayBuffer(0) };
    return { ok: entry.ok, status: entry.status, arrayBuffer: async () => entry.bytes.buffer.slice(entry.bytes.byteOffset, entry.bytes.byteOffset + entry.bytes.byteLength) as ArrayBuffer };
  };
}

describe("image-input (WEB-079)", () => {
  it("下载 http(s) 图片到本地绝对路径，路径可引用", async () => {
    const png = Buffer.from([0x89, 0x50, 0x4e, 0x47, 1, 2, 3]);
    const fetchImpl = fakeFetch({ "https://cdn.test/a.png": { ok: true, status: 200, bytes: png } });
    const result = await downloadImages(["https://cdn.test/a.png"], ["a.png"], fetchImpl);
    expect(result).toHaveLength(1);
    expect(result[0].path).toMatch(/agentsbb-inbox-images/);
    expect(result[0].skipped).toBeUndefined();
    expect(existsSync(result[0].path)).toBe(true);
    expect(readFileSync(result[0].path)).toEqual(png);
    rmSync(result[0].path, { force: true });
  });

  it("拒绝 file:/data: 等非 http(s) URL，绝不让图片 URL 变成读本地文件的入口", async () => {
    const fetchImpl = fakeFetch({});
    const result = await downloadImages(["file:///etc/passwd", "data:image/png;base64,AAAA"], [], fetchImpl);
    expect(result).toHaveLength(2);
    expect(result.every((item) => item.skipped === "unsafe-url" && item.path === "")).toBe(true);
  });

  it("下载失败/超限时只跳过该张，不影响其余图片", async () => {
    const big = Buffer.alloc(13 * 1024 * 1024, 1);
    const fetchImpl = fakeFetch({
      "https://cdn.test/ok.png": { ok: true, status: 200, bytes: Buffer.from([1, 2, 3]) },
      "https://cdn.test/big.png": { ok: true, status: 200, bytes: big },
      "https://cdn.test/404.png": { ok: false, status: 404, bytes: Buffer.alloc(0) },
    });
    const result = await downloadImages(
      ["https://cdn.test/ok.png", "https://cdn.test/big.png", "https://cdn.test/404.png"],
      [], fetchImpl,
    );
    expect(result[0].skipped).toBeUndefined();
    expect(result[1].skipped).toBe("too-large");
    expect(result[2].skipped).toBe("http-404");
    rmSync(result[0].path, { force: true });
  });

  it("buildImagePrompt 输出系统注入抬头、绝对路径，且不可用时返回空串", () => {
    const text = buildImagePrompt([{ path: "/tmp/a.png", name: "截图.png", url: "u" }]);
    expect(text).toContain("系统注入");
    expect(text).toContain("/tmp/a.png");
    expect(text).toContain("截图.png");
    expect(buildImagePrompt([{ path: "", name: "", url: "u", skipped: "unsafe-url" }])).toBe("");
  });
});
