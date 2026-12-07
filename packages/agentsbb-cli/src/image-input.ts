/**
 * WEB-079：把用户随文字一起发的图片下载到设备本地，转成 agent 能「看到」的输入。
 *
 * 为什么下载到本地而不是塞进 prompt 文本：
 *  - 设备端 agent 全是 headless CLI（claude -p / codex exec / opencode serve /
 *    ACP 各家），**没有**统一的 --image 参数，也没有统一的 image content block
 *    （只有部分 ACP agent 支持，改动面大且不确定各家是否消费）。
 *  - 但它们普遍带**文件读取工具**（Read / view_image 等），把图片落到本地绝对路径、
 *    在 prompt 里明确要求「先查看这张图片」是对所有 agent 都生效的最小公分母。
 *
 * 安全约束：
 *  - 只允许 http/https（拒绝 file:、data: 等），避免借图片 URL 读本地文件或 SSRF 到内网元数据地址。
 *  - 限制单张大小（默认 12MB）与总张数，超限跳过并记日志，绝不让一张坏图拖垮整轮。
 *  - 下载失败不抛到 handle 主流程之外：返回 []，文字仍照常进 agent，退化成「无图」。
 */
import { mkdirSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, join } from "node:path";
import { createHash } from "node:crypto";

export type FetchLike = (
  url: string,
  init?: { headers?: Record<string, string>; signal?: AbortSignal },
) => Promise<{ ok: boolean; status: number; arrayBuffer: () => Promise<ArrayBuffer> }>;

const MAX_BYTES = 12 * 1024 * 1024;
const MAX_IMAGES = 6;

export interface DownloadedImage {
  /** 本地绝对路径，直接写进 prompt 让 agent 读。 */
  path: string;
  /** 用户给的文件名（可空），用于 prompt 描述。 */
  name: string;
  /** 原 URL，便于日志追溯。 */
  url: string;
  /** 是否被安全策略跳过以及原因。 */
  skipped?: string;
}

function safeUrl(raw: string): string | null {
  if (typeof raw !== "string" || !raw.trim()) return null;
  try {
    const parsed = new URL(raw.trim());
    if (parsed.protocol !== "http:" && parsed.protocol !== "https:") return null;
    return parsed.toString();
  } catch {
    return null;
  }
}

function fileExt(url: string, name: string): string {
  const candidate = name || basename(new URL(url).pathname) || "image";
  const dot = candidate.lastIndexOf(".");
  const ext = dot > 0 ? candidate.slice(dot).toLowerCase() : ".png";
  return /^\.[a-z0-9]{1,5}$/.test(ext) ? ext : ".png";
}

/**
 * 下载图片到本地临时目录，返回可供 prompt 引用的绝对路径列表。
 * 任何单张失败都只跳过该张，不影响其它张与整轮对话。
 */
export async function downloadImages(
  urls: string[],
  names: string[] = [],
  fetchImpl: FetchLike = fetch as unknown as FetchLike,
): Promise<DownloadedImage[]> {
  const out: DownloadedImage[] = [];
  const dir = join(tmpdir(), "agentsbb-inbox-images");
  mkdirSync(dir, { recursive: true });

  for (const [i, raw] of urls.slice(0, MAX_IMAGES).entries()) {
    const url = safeUrl(raw);
    if (!url) {
      out.push({ path: "", name: names[i] || "", url: raw, skipped: "unsafe-url" });
      continue;
    }
    try {
      const res = await fetchImpl(url, { headers: { "User-Agent": "agentsbb-cli" } });
      if (!res.ok) {
        out.push({ path: "", name: names[i] || "", url, skipped: `http-${res.status}` });
        continue;
      }
      const buf = Buffer.from(await res.arrayBuffer());
      if (!buf.length || buf.length > MAX_BYTES) {
        out.push({ path: "", name: names[i] || "", url, skipped: buf.length ? "too-large" : "empty" });
        continue;
      }
      const hash = createHash("sha256").update(buf).digest("hex").slice(0, 16);
      const path = join(dir, `${hash}${fileExt(url, names[i] || "")}`);
      writeFileSync(path, buf);
      out.push({ path, name: names[i] || "", url });
    } catch (err) {
      out.push({ path: "", name: names[i] || "", url, skipped: err instanceof Error ? err.message : "download-failed" });
    }
  }
  return out;
}

/**
 * 把下载好的图片路径拼成一段注入 prompt 的说明文本。
 * 只用「系统注入」抬头，不动用户原话；agent 被明确要求先查看图片再回答。
 */
export function buildImagePrompt(images: DownloadedImage[]): string {
  const usable = images.filter((image) => image.path);
  if (usable.length === 0) return "";
  const lines = usable.map((image, i) => {
    const label = image.name ? `（${image.name}）` : "";
    return `${i + 1}. ${image.path}${label}`;
  });
  return [
    "【用户随消息发送的图片 · 系统注入】",
    "以下是用户随本条消息一起发送的图片，已下载到本机。请先用你的文件读取/看图能力逐张查看这些图片的实际内容，再结合用户的问题回答（不要只根据文件名或路径猜测）：",
    ...lines,
    "（图片路径到此为止。用户原话见下方。）",
  ].join("\n");
}
