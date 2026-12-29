import { getMorningBridge, getMorningClient } from "./kit";

export function isMediaRef(url?: string): boolean {
  return typeof url === "string" && url.startsWith("media://");
}

export function isDirectHttpUrl(url?: string): boolean {
  return typeof url === "string" && /^https?:\/\//i.test(url);
}

/**
 * Resolves media:// references through window.morning.files.url and preserves direct http(s):// URLs.
 * Never allows javascript: or path traversal references.
 */
export function resolveMediaUrl(rawUrl?: string): string | undefined {
  if (!rawUrl) return undefined;
  if (isDirectHttpUrl(rawUrl)) return rawUrl;
  if (!isMediaRef(rawUrl)) return undefined;
  const urlFn = getMorningBridge()?.files?.url ?? getMorningClient().files?.url;
  if (typeof urlFn !== "function") return undefined;
  try {
    const resolved = urlFn(rawUrl);
    return typeof resolved === "string" && resolved.length > 0 ? resolved : undefined;
  } catch {
    return undefined;
  }
}

export function chooseFiles(options?: MorningFileChooseOptions): Promise<MorningViewUploadInfo[]> {
  return getMorningClient().files.choose(options);
}

/**
 * Channel views MUST NOT pass channelID to files.upload (Morning only permits { name } for kind="channel").
 */
export function uploadFile(
  blob: Blob,
  options?: Pick<MorningFileUploadOptions, "name">,
): Promise<MorningViewUploadInfo> {
  const safeOptions = options?.name ? { name: options.name } : undefined;
  return getMorningClient().files.upload(blob, safeOptions);
}

export async function cancelUpload(uploadID: string): Promise<void> {
  await getMorningClient().files.cancel(uploadID);
}

export function subscribeUploads(fn: (frame: MorningViewUploadFrame) => void): () => void {
  return getMorningClient().files.onUpload(fn);
}

export async function saveFile(options: Pick<MorningFileSaveOptions, "ref" | "blob" | "name">): Promise<void> {
  await getMorningClient().files.save(options);
}
