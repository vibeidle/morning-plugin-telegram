import { afterEach, describe, expect, it, vi } from "vitest";
import { openTelegramAdminPage, TELEGRAM_ADMIN_PAGE_ID } from "./api";
import { cancelUpload, chooseFiles, resolveMediaUrl, saveFile, subscribeUploads, uploadFile } from "./files";

const SAMPLE_FILE_ID = "file_01mat7ydh5exr98xxzp33e38ph";

function installMockKit(overrides: Partial<MorningClient> = {}) {
  const client = {
    available: true,
    context: { slot: "page" as const },
    files: {
      url: vi.fn((ref: string) => {
        if (ref.includes("..") || ref.includes("%2e") || !ref.includes("file_")) {
          throw new Error("invalid media ref");
        }
        return `https://morning.local/files/${ref.slice("media://".length)}`;
      }),
      choose: vi.fn(async () => []),
      upload: vi.fn(async () => ({ uploadID: "up_1", name: "a.png", size: 10 })),
      cancel: vi.fn(async () => undefined),
      onUpload: vi.fn(() => () => {}),
      save: vi.fn(async () => undefined),
    },
    ui: {
      openPage: vi.fn(async () => undefined),
    },
    ...overrides,
  } as unknown as MorningClient;

  Object.defineProperty(window, "morning", { configurable: true, writable: true, value: client });
  Object.defineProperty(window, "morningKit", {
    configurable: true,
    writable: true,
    value: { client, elements: [], has: () => true },
  });
  return client;
}

describe("Bridge v1 file and navigation contracts", () => {
  afterEach(() => {
    Reflect.deleteProperty(window, "morning");
    Reflect.deleteProperty(window, "morningKit");
    vi.restoreAllMocks();
  });

  it("resolveMediaUrl resolves valid media:// refs via files.url and rejects unsafe schemes/paths", () => {
    installMockKit();
    expect(resolveMediaUrl(`media://${SAMPLE_FILE_ID}.jpg`)).toBe(
      `https://morning.local/files/${SAMPLE_FILE_ID}.jpg`,
    );
    expect(resolveMediaUrl("https://cdn.example.com/a.jpg")).toBe("https://cdn.example.com/a.jpg");
    expect(resolveMediaUrl("javascript:alert(1)")).toBeUndefined();
    expect(resolveMediaUrl(`media://${SAMPLE_FILE_ID}/../secret`)).toBeUndefined();
    expect(resolveMediaUrl("media://not-valid.jpg")).toBeUndefined();
    expect(resolveMediaUrl(undefined)).toBeUndefined();
  });

  it("uploadFile NEVER forwards channelID to bridge files.upload", async () => {
    const client = installMockKit();
    const blob = new Blob(["hello"], { type: "image/png" });

    await uploadFile(blob, { name: "photo.png" });
    expect(client.files.upload).toHaveBeenCalledWith(blob, { name: "photo.png" });

    await uploadFile(blob, {
      name: "strip.png",
      channelID: "ch_forbidden",
    } as unknown as Pick<MorningFileUploadOptions, "name">);
    const secondCallOptions = (client.files.upload as ReturnType<typeof vi.fn>).mock.calls[1]?.[1];
    expect(secondCallOptions).toEqual({ name: "strip.png" });
    expect(secondCallOptions).not.toHaveProperty("channelID");

    await chooseFiles({ accept: "image/*", multiple: true });
    expect(client.files.choose).toHaveBeenCalledWith({ accept: "image/*", multiple: true });

    await cancelUpload("up_1");
    expect(client.files.cancel).toHaveBeenCalledWith("up_1");

    const listener = vi.fn();
    subscribeUploads(listener);
    expect(client.files.onUpload).toHaveBeenCalledWith(listener);

    await saveFile({ ref: `media://${SAMPLE_FILE_ID}.pdf`, name: "doc.pdf" });
    expect(client.files.save).toHaveBeenCalledWith({ ref: `media://${SAMPLE_FILE_ID}.pdf`, name: "doc.pdf" });
  });

  it("openTelegramAdminPage routes to plugin:telegram/main", async () => {
    const client = installMockKit();
    await openTelegramAdminPage();
    expect(TELEGRAM_ADMIN_PAGE_ID).toBe("plugin:telegram/main");
    expect(client.ui.openPage).toHaveBeenCalledWith("plugin:telegram/main");
  });
});
