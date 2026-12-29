import fs from "node:fs";
import path from "node:path";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { HostContextProvider } from "./bridge/host-context";
import { SharedMediaPane } from "./components/SharedMediaPane";
import type {
  Channel,
  Message,
  PeerProfile,
  Session,
} from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");

// Valid synthetic Telegram stripped thumbnail bytes: [0x01, h=14, w=40, ...scan]
const SAMPLE_STRIPPED_B64 = btoa(
  String.fromCharCode(
    0x01, 0x0e, 0x28, 0xa3, 0x9e, 0x05, 0x26, 0x78, 0xa5, 0x03, 0x8e, 0xb4, 0xd2, 0x31, 0x40, 0x06,
    0x7d, 0x85, 0x19, 0xa4, 0xe2, 0x8e, 0x28, 0x00, 0xa2, 0x8a, 0x28, 0x03,
  ),
);

interface Batch3EnvOptions {
  sessions: Session[];
  messagesBySession: Record<string, Message[]>;
  fromBackup?: boolean;
  peerProfileImpl?: (args: Record<string, unknown>) => Promise<PeerProfile>;
  sharedCountsImpl?: (args: Record<string, unknown>) => Promise<{ counts: Record<string, { count: number }>; scope: string }>;
  sharedMediaImpl?: (args: Record<string, unknown>) => Promise<{ items: Message[]; hasMore: boolean; scope: string }>;
  initialContext?: Partial<MorningViewContext>;
}

function setupBatch3Env(opts: Batch3EnvOptions) {
  Object.defineProperty(window, "innerWidth", {
    configurable: true,
    writable: true,
    value: 1440,
  });

  const baseChannel: Channel = {
    ...channelUserFixture,
    payload: {
      telegram: {
        ...channelUserFixture.payload!.telegram!,
        connectionState: "connected",
      },
    },
  };

  const currentContext: MorningViewContext = {
    slot: "page",
    channelID: baseChannel.accountID || "user:987654321",
    locale: "zh-CN",
    canWrite: true,
    isAdmin: true,
    subnav: { docked: true, open: true },
    ...opts.initialContext,
  };

  const contextListeners = new Set<(ctx: MorningViewContext) => void>();
  const actionListeners = new Set<(ev: MorningViewActionEvent) => void>();
  const eventListeners = new Set<(ev: MorningViewEvent<Record<string, unknown>>) => void>();
  const source = opts.fromBackup ? ("backup" as const) : undefined;

  const apiGet = vi.fn(
    async (
      reqPath: string,
      options?: MorningChannelApiGetOptions,
    ): Promise<MorningChannelApiGetResult<unknown>> => {
      if (reqPath === "") return { data: baseChannel, source };
      if (reqPath === "/sessions") {
        return { data: { items: opts.sessions.map((s) => ({ ...s })) }, source };
      }
      if (reqPath === "/sessions/{sessionID}") {
        const sid = options?.path?.sessionID ?? "";
        const found = opts.sessions.find((s) => s.id === sid);
        if (!found) throw Object.assign(new Error("Not found"), { status: 404 });
        return { data: { ...found }, source };
      }
      if (reqPath === "/sessions/{sessionID}/messages") {
        const sid = options?.path?.sessionID ?? "";
        return { data: { items: [...(opts.messagesBySession[sid] ?? [])] }, source };
      }
      if (reqPath === "/contacts" || reqPath === "/groups") return { data: { items: [] }, source };
      return { data: {}, source };
    },
  );

  const call = vi.fn(async (name: string, args?: Record<string, unknown>) => {
    const a = args ?? {};
    if (name === "folder.list") return { items: [] };
    if (name === "topic.list") return { items: [] };
    if (name === "session.mark_read") return { ok: true };
    if (name === "peer.presence") return { items: {} };
    if (name === "peer.boosts") return { level: 0, currentLevelBoosts: 0, boosts: 0, nextLevelBoosts: 0 };
    if (name === "peer.common_groups") return { groups: [], hasMore: false };
    if (name === "group.members") return { members: [], totalCount: 0, hasMore: false };
    if (name === "message.pinned") return { items: [], totalCount: 0 };
    if (name === "peer.online_count") return { onlineCount: 12 };
    if (name === "peer.profile") {
      if (opts.peerProfileImpl) return opts.peerProfileImpl(a);
      return {
        peerID: String(a.peerID ?? ""),
        peerKind: "supergroup",
        title: "Synthetic Media Chat",
        muted: false,
      };
    }
    if (name === "peer.shared_counts") {
      if (opts.sharedCountsImpl) return opts.sharedCountsImpl(a);
      return { counts: {}, scope: "upstream" };
    }
    if (name === "peer.shared_media") {
      if (opts.sharedMediaImpl) return opts.sharedMediaImpl(a);
      return { items: [], hasMore: false, scope: "upstream" };
    }
    return {};
  });

  const fileUrl = vi.fn((ref: string) => `/api/v1/files/${ref.replace(/^media:\/\//, "")}`);
  const fileSave = vi.fn().mockResolvedValue(undefined);

  const bridge: MorningViewBridge = {
    has: () => true,
    call: call as MorningViewBridge["call"],
    openMessage: vi.fn().mockResolvedValue(undefined),
    openEntity: vi.fn().mockResolvedValue(undefined),
    openPage: vi.fn().mockResolvedValue(undefined),
    openExternal: vi.fn().mockResolvedValue(undefined),
    api: {
      get: apiGet as MorningViewAPI["get"],
      post: vi.fn().mockResolvedValue({ data: {} }),
    },
    files: {
      url: fileUrl,
      get: vi.fn().mockResolvedValue(new Blob()),
      choose: vi.fn().mockResolvedValue([]),
      upload: vi.fn().mockResolvedValue({ uploadID: "up_1", name: "a.bin", size: 1 }),
      cancel: vi.fn().mockResolvedValue(undefined),
      onUpload: () => () => {},
      save: fileSave,
    },
    ui: {
      setHeader: vi.fn().mockResolvedValue(undefined),
      onAction: (fn) => {
        actionListeners.add(fn);
        return () => actionListeners.delete(fn);
      },
      setRoute: vi.fn().mockResolvedValue(undefined),
      setSubnavOpen: vi.fn().mockResolvedValue(undefined),
      setHeight: vi.fn().mockResolvedValue(undefined),
      toast: vi.fn().mockResolvedValue(undefined),
      copyText: vi.fn().mockResolvedValue(undefined),
      insertDraft: vi.fn().mockResolvedValue(undefined),
      invokeAction: vi.fn().mockResolvedValue(undefined),
      openPage: vi.fn().mockResolvedValue(undefined),
      askAssistant: vi.fn().mockResolvedValue(undefined),
      onDraftInsert: () => () => {},
    },
    kv: {
      get: vi.fn().mockResolvedValue({ items: [] }) as unknown as MorningViewKV["get"],
      list: vi.fn().mockResolvedValue({ items: [] }),
      set: vi.fn().mockResolvedValue({ key: "", value: "", revision: 1 }),
      patch: vi.fn().mockResolvedValue({ items: [] }),
      delete: vi.fn().mockResolvedValue(undefined),
    },
    table: {
      getSchema: vi.fn().mockResolvedValue({}),
      queryWindow: vi.fn().mockResolvedValue({}),
      queryStats: vi.fn().mockResolvedValue({}),
      mutateRows: vi.fn().mockResolvedValue({}),
      openRecord: vi.fn().mockResolvedValue(undefined),
    },
    publishContext: vi.fn().mockResolvedValue(undefined),
    onDraftInsert: () => () => {},
    onEvent: (fn) => {
      eventListeners.add(fn as (ev: MorningViewEvent<Record<string, unknown>>) => void);
      return () => eventListeners.delete(fn as (ev: MorningViewEvent<Record<string, unknown>>) => void);
    },
    theme: { colorScheme: "light" },
    onTheme: () => () => {},
    get context() {
      return currentContext;
    },
    onContext: (fn) => {
      contextListeners.add(fn);
      return () => contextListeners.delete(fn);
    },
    visibility: "visible",
    onVisibility: () => () => {},
  };

  const client: MorningClient = Object.assign(Object.create(bridge), {
    available: true,
    onEvents: ({ onEvent }: { onEvent: (ev: MorningViewEvent) => void }) =>
      bridge.onEvent(onEvent),
    toast: {
      show: vi.fn().mockResolvedValue(undefined),
      info: vi.fn().mockResolvedValue(undefined),
      success: vi.fn().mockResolvedValue(undefined),
      error: vi.fn().mockResolvedValue(undefined),
    },
  });

  Object.defineProperty(window, "morning", { configurable: true, writable: true, value: bridge });
  Object.defineProperty(window, "morningKit", {
    configurable: true,
    writable: true,
    value: {
      build: "test",
      elements: [
        "mk-avatar",
        "mk-composer",
        "mk-drawer",
        "mk-icon",
        "mk-lightbox",
        "mk-markdown",
        "mk-media",
        "mk-menu",
        "mk-popover",
        "mk-scroll-view",
        "mk-split-pane",
        "mk-time",
      ],
      has: () => true,
      client,
      chart: vi.fn(),
      openLightbox: vi.fn(),
      bindDialog: vi.fn(),
      pauseAllMedia: vi.fn(() => 0),
      sanitizeHTML: (h: string) => h,
      formatTime: (v: string | number | undefined) => String(v ?? ""),
    },
  });

  const renderApp = () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 } },
    });
    return render(<App queryClient={qc} />);
  };

  return {
    apiGet,
    call,
    fileUrl,
    fileSave,
    renderApp,
    emitAction: (ev: MorningViewActionEvent) => {
      act(() => {
        for (const fn of actionListeners) fn(ev);
      });
    },
  };
}

afterEach(() => {
  Reflect.deleteProperty(window, "morning");
  Reflect.deleteProperty(window, "morningKit");
  vi.restoreAllMocks();
});

const baseSession: Session = {
  id: "-1009910001",
  name: "Synthetic Media Lab",
  content: "media",
  payload: {
    telegram: {
      chatType: "supergroup",
      canPost: true,
      historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
    },
  },
};

describe("SPEC v2.1-r3 Batch 3B (§3.1–§3.4) Media, Video Cards & VoicePlayer", () => {
  it("§3.1 Online 3-tier photo rendering: uses preview.thumb + stripped backdrop, falls back silently to media.url on error, and passes src + previewSrc to <mk-lightbox>", async () => {
    const msgs: Message[] = [
      {
        id: "301",
        sessionID: baseSession.id,
        senderID: "2001",
        senderName: "Alice",
        time: "2026-12-28T10:00:00Z",
        type: "image",
        content: "",
        media: [
          {
            type: "image",
            url: "media://file_photo_full_301",
            name: "sunset.jpg",
            width: 1200,
            height: 800,
          },
        ],
        payload: {
          telegram: {
            mediaPreviews: [
              {
                thumb: "media://file_photo_thumb_301",
                stripped: SAMPLE_STRIPPED_B64,
              },
            ],
          },
        },
      },
      {
        id: "302",
        sessionID: baseSession.id,
        senderID: "2002",
        senderName: "Bob",
        time: "2026-12-28T10:01:00Z",
        type: "file",
        content: "",
        media: [
          {
            type: "file",
            url: "media://file_imgdoc_full_302",
            name: "blueprint.png",
            mimeType: "image/png",
            size: 2_400_000,
            width: 2400,
            height: 1600,
          },
        ],
        payload: {
          telegram: {
            mediaPreviews: [
              {
                thumb: "media://file_imgdoc_thumb_302",
                stripped: SAMPLE_STRIPPED_B64,
              },
            ],
          },
        },
      },
    ];

    const env = setupBatch3Env({
      sessions: [baseSession],
      messagesBySession: { [baseSession.id]: msgs },
      initialContext: { sessionID: baseSession.id },
    });

    const { container } = env.renderApp();
    await screen.findByText("Alice");

    // 1. Single photo renders stripped backdrop + medium thumb initially
    const row301 = container.querySelector('article[data-message-id="301"]') as HTMLElement;
    const strippedBackdrop = within(row301).getByTestId("media-stripped-backdrop") as HTMLImageElement;
    expect(strippedBackdrop.getAttribute("src")?.startsWith("data:image/jpeg;base64,")).toBe(true);

    const primaryImg = within(row301).getByAltText("sunset.jpg") as HTMLImageElement;
    expect(primaryImg.getAttribute("src")).toBe("/api/v1/files/file_photo_thumb_301");

    // Clicking opens <mk-lightbox> with full src + previewSrc
    fireEvent.click(within(row301).getByRole("button", { name: "sunset.jpg" }));
    await waitFor(() => {
      const lb = container.querySelector("mk-lightbox") as MkLightboxElement | null;
      expect(lb?.open).toBe(true);
      expect(lb?.items?.[0]?.src).toBe("media://file_photo_full_301");
      expect(lb?.items?.[0]?.previewSrc).toBe("media://file_photo_thumb_301");
    });

    // If medium thumb fails (onError), silently fall back to full media.url without showing error banner
    fireEvent.error(primaryImg);
    expect(within(row301).queryByTestId("media-image-error")).toBeNull();
    expect(within(row301).getByAltText("sunset.jpg").getAttribute("src")).toBe(
      "/api/v1/files/file_photo_full_301",
    );

    // 2. Image-document (kind="file", image/png) renders preview.thumb cleanly and opens lightbox with src + previewSrc
    const row302 = container.querySelector('article[data-message-id="302"]') as HTMLElement;
    const docPreviewImg = within(row302).getByAltText("blueprint.png") as HTMLImageElement;
    expect(docPreviewImg.getAttribute("src")).toBe("/api/v1/files/file_imgdoc_thumb_302");
    fireEvent.click(within(row302).getByTestId("file-image-preview-btn"));
    await waitFor(() => {
      const lb = container.querySelector("mk-lightbox") as MkLightboxElement | null;
      expect(lb?.open).toBe(true);
      expect(lb?.items?.[0]?.src).toBe("media://file_imgdoc_full_302");
      expect(lb?.items?.[0]?.previewSrc).toBe("media://file_imgdoc_thumb_302");
    });
  });

  it("§3.1 Offline backup mode (fromBackup=true): uses media.url directly and NEVER requests preview.thumb or passes previewSrc", async () => {
    const msgs: Message[] = [
      {
        id: "311",
        sessionID: baseSession.id,
        senderID: "2001",
        senderName: "Alice",
        time: "2026-12-28T10:00:00Z",
        type: "image",
        content: "",
        media: [{ type: "image", url: "media://file_backup_full_311", name: "archive.jpg" }],
        payload: {
          telegram: {
            mediaPreviews: [
              {
                thumb: "media://file_backup_thumb_311",
                stripped: SAMPLE_STRIPPED_B64,
              },
            ],
          },
        },
      },
    ];

    const env = setupBatch3Env({
      sessions: [baseSession],
      messagesBySession: { [baseSession.id]: msgs },
      fromBackup: true,
      initialContext: { sessionID: baseSession.id },
    });

    const { container } = env.renderApp();
    await screen.findByText("Alice");

    const row311 = container.querySelector('article[data-message-id="311"]') as HTMLElement;
    const img = within(row311).getByAltText("archive.jpg") as HTMLImageElement;
    expect(img.getAttribute("src")).toBe("/api/v1/files/file_backup_full_311");
    expect(env.fileUrl).not.toHaveBeenCalledWith("media://file_backup_thumb_311");

    fireEvent.click(within(row311).getByRole("button", { name: "archive.jpg" }));
    await waitFor(() => {
      const lb = container.querySelector("mk-lightbox") as MkLightboxElement | null;
      expect(lb?.open).toBe(true);
      expect(lb?.items?.[0]?.src).toBe("media://file_backup_full_311");
      expect(lb?.items?.[0]?.previewSrc).toBeUndefined();
    });
  });

  it("§3.2 WebPage link preview reads link.thumbnail and falls back to link.image", async () => {
    const msgs: Message[] = [
      {
        id: "321",
        sessionID: baseSession.id,
        senderID: "2001",
        senderName: "Alice",
        time: "2026-12-28T10:00:00Z",
        type: "text",
        content: "Check thumbnail field",
        payload: {
          link: {
            url: "https://example.org/spec",
            source: "Example",
            title: "Spec Thumbnail",
            thumbnail: "media://file_link_thumb_321",
          },
        },
      },
      {
        id: "322",
        sessionID: baseSession.id,
        senderID: "2002",
        senderName: "Bob",
        time: "2026-12-28T10:01:00Z",
        type: "text",
        content: "Check legacy image field",
        payload: {
          link: {
            url: "https://example.org/legacy",
            source: "Example",
            title: "Legacy Image",
            image: "media://file_link_legacy_322",
          },
        },
      },
    ];

    const env = setupBatch3Env({
      sessions: [baseSession],
      messagesBySession: { [baseSession.id]: msgs },
      initialContext: { sessionID: baseSession.id },
    });

    const { container } = env.renderApp();
    await screen.findByText("Spec Thumbnail");

    const row321 = container.querySelector('article[data-message-id="321"]') as HTMLElement;
    const thumb321 = within(row321).getByTestId("link-preview-card").querySelector("img");
    expect(thumb321?.getAttribute("src")).toBe("/api/v1/files/file_link_thumb_321");

    const row322 = container.querySelector('article[data-message-id="322"]') as HTMLElement;
    const thumb322 = within(row322).getByTestId("link-preview-card").querySelector("img");
    expect(thumb322?.getAttribute("src")).toBe("/api/v1/files/file_link_legacy_322");
  });

  it("§3.2 Static video cards in message feed & SharedMediaPane mount ZERO <video> nodes (with or without poster) and open <mk-lightbox> kind='video'", async () => {
    const msgs: Message[] = [
      {
        id: "331",
        sessionID: baseSession.id,
        senderID: "2001",
        senderName: "Alice",
        time: "2026-12-28T10:00:00Z",
        type: "video",
        content: "",
        media: [
          {
            type: "video",
            url: "media://file_vid_poster_331",
            thumbnail: "media://file_vid_thumb_331",
            name: "demo.mp4",
            durationMs: 65000,
            size: 5_242_880,
            width: 1280,
            height: 720,
          },
        ],
        payload: {
          telegram: {
            mediaPreviews: [{ stripped: SAMPLE_STRIPPED_B64 }],
          },
        },
      },
      {
        id: "332",
        sessionID: baseSession.id,
        senderID: "2002",
        senderName: "Bob",
        time: "2026-12-28T10:01:00Z",
        type: "video",
        content: "",
        media: [
          {
            type: "video",
            url: "media://file_vid_noposter_332",
            name: "recording-2026.mov",
            durationMs: 125000,
            size: 14_680_064,
          },
        ],
      },
    ];

    const sharedPhoto: Message = {
      id: "401",
      sessionID: baseSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-28T10:02:00Z",
      type: "image",
      content: "",
      media: [{ type: "image", url: "media://file_shared_full_401", name: "shared.jpg" }],
      payload: {
        telegram: {
          mediaPreviews: [{ thumb: "media://file_shared_thumb_401", stripped: SAMPLE_STRIPPED_B64 }],
        },
      },
    };
    const sharedVideoNoPoster: Message = {
      id: "402",
      sessionID: baseSession.id,
      senderID: "2002",
      senderName: "Bob",
      time: "2026-12-28T10:03:00Z",
      type: "video",
      content: "",
      media: [
        {
          type: "video",
          url: "media://file_shared_vid_402",
          name: "clip.mp4",
          durationMs: 32000,
          size: 3_145_728,
        },
      ],
    };

    const env = setupBatch3Env({
      sessions: [baseSession],
      messagesBySession: { [baseSession.id]: msgs },
      sharedCountsImpl: async () => ({
        counts: { media: { count: 2 } },
        scope: "upstream",
      }),
      sharedMediaImpl: async () => ({
        items: [sharedPhoto, sharedVideoNoPoster],
        hasMore: false,
        scope: "upstream",
      }),
      initialContext: { sessionID: baseSession.id },
    });

    const { container } = env.renderApp();
    await screen.findByText("Bob");

    // Regular video WITH poster: static <img> + stripped backdrop + play icon + duration, ZERO <video>
    const row331 = container.querySelector('article[data-message-id="331"]') as HTMLElement;
    expect(row331.querySelectorAll("video")).toHaveLength(0);
    const posterImg = within(row331).getByAltText("demo.mp4") as HTMLImageElement;
    expect(posterImg.getAttribute("src")).toBe("/api/v1/files/file_vid_thumb_331");
    expect(within(row331).getByTestId("media-stripped-backdrop")).toBeInTheDocument();
    expect(within(row331).getByTestId("media-video-play-icon")).toBeInTheDocument();
    expect(within(row331).getByTestId("media-video-duration")).toHaveTextContent("1:05");

    // Clicking opens <mk-lightbox> with kind="video"
    fireEvent.click(within(row331).getByRole("button", { name: "demo.mp4" }));
    await waitFor(() => {
      const lb = container.querySelector("mk-lightbox") as MkLightboxElement | null;
      expect(lb?.open).toBe(true);
      expect(lb?.items?.[0]?.kind).toBe("video");
      expect(lb?.items?.[0]?.src).toBe("media://file_vid_poster_331");
      expect(lb?.items?.[0]?.poster).toBe("media://file_vid_thumb_331");
    });

    // Regular video WITHOUT poster: clean dark info card (filename + duration + size + play icon), ZERO <video>
    const row332 = container.querySelector('article[data-message-id="332"]') as HTMLElement;
    expect(row332.querySelectorAll("video")).toHaveLength(0);
    const fallbackCard = within(row332).getByTestId("media-video-fallback-card");
    expect(fallbackCard).toHaveTextContent("recording-2026.mov");
    expect(fallbackCard).toHaveTextContent("2:05");
    expect(fallbackCard).toHaveTextContent("14 MB");
    expect(within(row332).getByTestId("media-video-play-icon")).toBeInTheDocument();

    // SharedMediaPane: photo uses preview.thumb + stripped backdrop; video has ZERO <video>
    env.emitAction({ kind: "action", id: "info" });
    const drawer = await screen.findByTestId("detail-drawer");
    fireEvent.click(await within(drawer).findByTestId("inspector-tab-media"));

    const photoTile = await within(drawer).findByTestId("shared-item-401");
    expect(within(photoTile).getByAltText("shared.jpg").getAttribute("src")).toBe(
      "/api/v1/files/file_shared_thumb_401",
    );
    expect(within(photoTile).getByTestId("media-stripped-backdrop")).toBeInTheDocument();

    const videoTile = await within(drawer).findByTestId("shared-item-402");
    expect(videoTile.querySelectorAll("video")).toHaveLength(0);
    expect(within(videoTile).getByTestId("shared-video-fallback-card")).toBeInTheDocument();

    fireEvent.click(within(videoTile).getByTestId("shared-media-preview-402"));
    await waitFor(() => {
      const lb = container.querySelector("mk-lightbox") as MkLightboxElement | null;
      expect(lb?.open).toBe(true);
      expect(lb?.items?.[1]?.kind).toBe("video");
      expect(lb?.items?.[1]?.src).toBe("media://file_shared_vid_402");
    });
  });

  it("§3.2 VideoNoteBubble removes native controls and exposes custom play/pause + mute controls; GIF/Sticker reserve explicit dimensions", async () => {
    const playSpy = vi
      .spyOn(HTMLMediaElement.prototype, "play")
      .mockImplementation(function (this: HTMLMediaElement) {
        Object.defineProperty(this, "paused", { configurable: true, value: false });
        this.dispatchEvent(new Event("play"));
        return Promise.resolve();
      });
    const pauseSpy = vi
      .spyOn(HTMLMediaElement.prototype, "pause")
      .mockImplementation(function (this: HTMLMediaElement) {
        Object.defineProperty(this, "paused", { configurable: true, value: true });
        this.dispatchEvent(new Event("pause"));
      });

    const msgs: Message[] = [
      {
        id: "341",
        sessionID: baseSession.id,
        senderID: "2001",
        senderName: "Alice",
        time: "2026-12-28T10:00:00Z",
        type: "video",
        content: "",
        media: [
          {
            type: "video",
            url: "media://file_vnote_341",
            thumbnail: "media://file_vnote_poster_341",
            durationMs: 18000,
          },
        ],
        payload: { telegram: { isVideoNote: true } },
      },
      {
        id: "342",
        sessionID: baseSession.id,
        senderID: "2002",
        senderName: "Bob",
        time: "2026-12-28T10:01:00Z",
        type: "video",
        content: "",
        media: [{ type: "video", url: "media://file_gif_342.mp4", mimeType: "video/mp4" }],
        payload: { telegram: { isAnimation: true } },
      },
      {
        id: "343",
        sessionID: baseSession.id,
        senderID: "2003",
        senderName: "Carol",
        time: "2026-12-28T10:02:00Z",
        type: "sticker",
        content: "🔥",
        media: [{ type: "sticker", url: "media://file_sticker_343.webp", mimeType: "image/webp" }],
      },
    ];

    const env = setupBatch3Env({
      sessions: [baseSession],
      messagesBySession: { [baseSession.id]: msgs },
      initialContext: { sessionID: baseSession.id },
    });

    const { container } = env.renderApp();
    await screen.findByText("Carol");

    // VideoNoteBubble: NO native controls attribute, custom play/pause & mute/unmute buttons
    const vnote = screen.getByTestId("video-note");
    const vnoteVideo = vnote.querySelector("video") as HTMLVideoElement;
    expect(vnoteVideo).not.toBeNull();
    expect(vnoteVideo.hasAttribute("controls")).toBe(false);
    expect(vnoteVideo.playsInline).toBe(true);

    const playBtn = within(vnote).getByTestId("video-note-play-btn");
    const muteBtn = within(vnote).getByTestId("video-note-mute-btn");
    expect(within(vnote).getByTestId("video-note-duration")).toHaveTextContent("0:18");

    fireEvent.click(playBtn);
    expect(playSpy).toHaveBeenCalledTimes(1);
    fireEvent.click(playBtn);
    expect(pauseSpy).toHaveBeenCalled();

    expect(vnoteVideo.muted).toBe(false);
    fireEvent.click(muteBtn);
    expect(vnoteVideo.muted).toBe(true);
    fireEvent.click(muteBtn);
    expect(vnoteVideo.muted).toBe(false);

    // GIF & Sticker reserve explicit aspectRatio/dimensions even when width/height are missing
    const row342 = container.querySelector('article[data-message-id="342"]') as HTMLElement;
    const gifBox = within(row342).getByTestId("media-gif-box");
    expect(gifBox.style.aspectRatio).toBeTruthy();

    const row343 = container.querySelector('article[data-message-id="343"]') as HTMLElement;
    const stickerBox = within(row343).getByTestId("media-sticker-box");
    expect(stickerBox.style.aspectRatio).toBeTruthy();
  });

  it("§3.4 VoicePlayer: uses native Ogg when supported, switches to voiceCafRef on legacy macOS, surfaces readable error + Retry, and enforces single-playback coordination", async () => {
    const warnSpy = vi.spyOn(console, "warn").mockImplementation(() => {});

    // Case A: Native Ogg/Opus supported (Chrome / WebView2 / macOS 15.4+)
    const canPlaySpy = vi
      .spyOn(HTMLMediaElement.prototype, "canPlayType")
      .mockImplementation((type: string) =>
        type.includes("audio/ogg") ? "probably" : "",
      );

    const playSpy = vi
      .spyOn(HTMLMediaElement.prototype, "play")
      .mockImplementation(function (this: HTMLMediaElement) {
        Object.defineProperty(this, "paused", { configurable: true, value: false });
        this.dispatchEvent(new Event("play"));
        return Promise.resolve();
      });
    const pauseSpy = vi
      .spyOn(HTMLMediaElement.prototype, "pause")
      .mockImplementation(function (this: HTMLMediaElement) {
        Object.defineProperty(this, "paused", { configurable: true, value: true });
        this.dispatchEvent(new Event("pause"));
      });

    const msgs: Message[] = [
      {
        id: "351",
        sessionID: baseSession.id,
        senderID: "2001",
        senderName: "Alice",
        time: "2026-12-28T10:00:00Z",
        type: "voice",
        content: "",
        media: [{ type: "voice", url: "media://file_voice_351.ogg", mimeType: "audio/ogg", durationMs: 12000 }],
        payload: {
          telegram: {
            voiceCafRef: "media://file_voice_351.caf",
            waveform: [8, 16, 24, 12],
          },
        },
      },
      {
        id: "352",
        sessionID: baseSession.id,
        senderID: "2002",
        senderName: "Bob",
        time: "2026-12-28T10:01:00Z",
        type: "voice",
        content: "",
        media: [{ type: "voice", url: "media://file_voice_352.ogg", mimeType: "audio/ogg", durationMs: 9000 }],
        payload: {
          telegram: {
            waveform: [12, 20, 14, 10],
          },
        },
      },
    ];

    {
      const env = setupBatch3Env({
        sessions: [baseSession],
        messagesBySession: { [baseSession.id]: msgs },
        initialContext: { sessionID: baseSession.id },
      });
      const { container, unmount } = env.renderApp();
      await screen.findByText("Bob");

      const row351 = container.querySelector('article[data-message-id="351"]') as HTMLElement;
      const row352 = container.querySelector('article[data-message-id="352"]') as HTMLElement;
      const audio351 = row351.querySelector("audio") as HTMLAudioElement;
      const audio352 = row352.querySelector("audio") as HTMLAudioElement;

      // Primary path uses native Ogg directly (zero transcode)
      expect(audio351.getAttribute("src")).toBe("/api/v1/files/file_voice_351.ogg");
      expect(audio352.getAttribute("src")).toBe("/api/v1/files/file_voice_352.ogg");

      // Play Voice A -> then Play Voice B -> Voice A is automatically paused!
      fireEvent.click(within(row351).getByRole("button", { name: /Play voice message/i }));
      expect(playSpy).toHaveBeenCalledTimes(1);
      expect(within(row351).getByRole("button", { name: /Pause voice message/i })).toBeInTheDocument();

      fireEvent.click(within(row352).getByRole("button", { name: /Play voice message/i }));
      expect(pauseSpy).toHaveBeenCalled();
      expect(within(row351).getByRole("button", { name: /Play voice message/i })).toBeInTheDocument();
      expect(within(row352).getByRole("button", { name: /Pause voice message/i })).toBeInTheDocument();

      // Play() rejection (non-AbortError) shows readable error + Retry and logs structured diagnostics
      playSpy.mockRejectedValueOnce(Object.assign(new Error("Audio decode failed"), { name: "NotAllowedError" }));
      fireEvent.click(within(row351).getByRole("button", { name: /Play voice message/i }));
      const errBanner = await within(row351).findByTestId("voice-error-351");
      expect(errBanner).toBeInTheDocument();
      expect(warnSpy).toHaveBeenCalled();
      const retryBtn = within(row351).getByTestId("voice-retry-351");
      fireEvent.click(retryBtn);
      await waitFor(() => {
        expect(within(row351).queryByTestId("voice-error-351")).toBeNull();
      });

      unmount();
    }

    // Case B: Legacy macOS 13.0–15.3 (canPlayType('audio/ogg; codecs="opus"') === "")
    canPlaySpy.mockImplementation(() => "");
    {
      const env = setupBatch3Env({
        sessions: [baseSession],
        messagesBySession: { [baseSession.id]: msgs },
        initialContext: { sessionID: baseSession.id },
      });
      const { container, unmount } = env.renderApp();
      await screen.findByText("Bob");

      const row351 = container.querySelector('article[data-message-id="351"]') as HTMLElement;
      const row352 = container.querySelector('article[data-message-id="352"]') as HTMLElement;
      const audio351 = row351.querySelector("audio") as HTMLAudioElement;

      // Voice 351 HAS voiceCafRef -> switches automatically to CAF fallback
      expect(audio351.getAttribute("src")).toBe("/api/v1/files/file_voice_351.caf");

      // Voice 352 has NO voiceCafRef (legacy historical voice, C-7) -> clicking Play shows readable unsupported error
      fireEvent.click(within(row352).getByRole("button", { name: /Play voice message/i }));
      const unsupportedErr = await within(row352).findByTestId("voice-error-352");
      expect(unsupportedErr).toHaveTextContent(/Ogg/i);
      expect(within(row352).getByTestId("voice-retry-352")).toBeInTheDocument();

      unmount();
    }

    // Case C: Reactive CAF fallback on MEDIA_ERR_SRC_NOT_SUPPORTED (code 4) + benign AbortError ignored
    canPlaySpy.mockImplementation((type: string) =>
      type.includes("audio/ogg") ? "probably" : "",
    );
    {
      const env = setupBatch3Env({
        sessions: [baseSession],
        messagesBySession: { [baseSession.id]: msgs },
        initialContext: { sessionID: baseSession.id },
      });
      const { container, unmount } = env.renderApp();
      await screen.findByText("Bob");

      const row351 = container.querySelector('article[data-message-id="351"]') as HTMLElement;
      const audio351 = row351.querySelector("audio") as HTMLAudioElement;
      expect(audio351.getAttribute("src")).toBe("/api/v1/files/file_voice_351.ogg");

      // Benign AbortError on play() must NOT show an error banner
      playSpy.mockRejectedValueOnce(Object.assign(new Error("aborted"), { name: "AbortError" }));
      fireEvent.click(within(row351).getByRole("button", { name: /Play voice message/i }));
      await waitFor(() => {
        expect(within(row351).queryByTestId("voice-error-351")).toBeNull();
      });

      // Emit MEDIA_ERR_SRC_NOT_SUPPORTED (code 4) -> transparently switches to voiceCafRef and retries once
      Object.defineProperty(audio351, "error", {
        configurable: true,
        value: { code: 4, message: "Format not supported" },
      });
      fireEvent.error(audio351);
      await waitFor(() => {
        expect(audio351.getAttribute("src")).toBe("/api/v1/files/file_voice_351.caf");
      });
      expect(within(row351).queryByTestId("voice-error-351")).toBeNull();

      unmount();
    }
  });

  it("§3.1 & §3.4 edge cases: album 3-tier fallback, SharedMediaPane backup mode never requests thumb, and VideoNote pauses active VoicePlayer", async () => {
    const canPlaySpy = vi
      .spyOn(HTMLMediaElement.prototype, "canPlayType")
      .mockImplementation((type: string) => (type.includes("audio/ogg") ? "probably" : ""));
    vi.spyOn(HTMLMediaElement.prototype, "play").mockImplementation(function (this: HTMLMediaElement) {
      Object.defineProperty(this, "paused", { configurable: true, value: false });
      this.dispatchEvent(new Event("play"));
      return Promise.resolve();
    });
    const pauseSpy = vi
      .spyOn(HTMLMediaElement.prototype, "pause")
      .mockImplementation(function (this: HTMLMediaElement) {
        Object.defineProperty(this, "paused", { configurable: true, value: true });
        this.dispatchEvent(new Event("pause"));
      });

    // Part 1: Album 3-tier + VoicePlayer <-> VideoNote cross-component single-playback
    {
      const msgs: Message[] = [
        {
          id: "361",
          sessionID: baseSession.id,
          senderID: "2001",
          senderName: "Alice",
          time: "2026-12-28T10:00:00Z",
          type: "image",
          content: "",
          media: [{ type: "image", url: "media://file_alb_1_full", name: "a1.jpg" }],
          payload: {
            telegram: {
              groupedId: "grp-361",
              mediaPreviews: [{ thumb: "media://file_alb_1_thumb", stripped: SAMPLE_STRIPPED_B64 }],
            },
          },
        },
        {
          id: "362",
          sessionID: baseSession.id,
          senderID: "2001",
          senderName: "Alice",
          time: "2026-12-28T10:00:01Z",
          type: "image",
          content: "",
          media: [{ type: "image", url: "media://file_alb_2_full", name: "a2.jpg" }],
          payload: {
            telegram: {
              groupedId: "grp-361",
              mediaPreviews: [{ thumb: "media://file_alb_2_thumb" }],
            },
          },
        },
        {
          id: "363",
          sessionID: baseSession.id,
          senderID: "2002",
          senderName: "Bob",
          time: "2026-12-28T10:01:00Z",
          type: "voice",
          content: "",
          media: [{ type: "voice", url: "media://file_voice_363.ogg", mimeType: "audio/ogg", durationMs: 8000 }],
        },
        {
          id: "364",
          sessionID: baseSession.id,
          senderID: "2003",
          senderName: "Carol",
          time: "2026-12-28T10:02:00Z",
          type: "video",
          content: "",
          media: [{ type: "video", url: "media://file_vnote_364.mp4", durationMs: 11000 }],
          payload: { telegram: { isVideoNote: true } },
        },
      ];

      const env = setupBatch3Env({
        sessions: [baseSession],
        messagesBySession: { [baseSession.id]: msgs },
        initialContext: { sessionID: baseSession.id },
      });
      const { container, unmount } = env.renderApp();
      await screen.findByText("Carol");

      const albumGrid = screen.getByTestId("album-grid");
      const a1 = within(albumGrid).getByAltText("a1.jpg") as HTMLImageElement;
      expect(a1.getAttribute("src")).toBe("/api/v1/files/file_alb_1_thumb");
      fireEvent.click(within(albumGrid).getByRole("button", { name: "a1.jpg" }));
      await waitFor(() => {
        const lb = container.querySelector("mk-lightbox") as MkLightboxElement | null;
        expect(lb?.items?.length).toBe(2);
        expect(lb?.items?.[0]?.previewSrc).toBe("media://file_alb_1_thumb");
        expect(lb?.items?.[1]?.previewSrc).toBe("media://file_alb_2_thumb");
      });

      // Start voice -> start video note -> voice pauses automatically
      const row363 = container.querySelector('article[data-message-id="363"]') as HTMLElement;
      fireEvent.click(within(row363).getByRole("button", { name: /Play voice message/i }));
      expect(within(row363).getByRole("button", { name: /Pause voice message/i })).toBeInTheDocument();

      fireEvent.click(screen.getByTestId("video-note-play-btn"));
      expect(pauseSpy).toHaveBeenCalled();
      expect(within(row363).getByRole("button", { name: /Play voice message/i })).toBeInTheDocument();

      unmount();
    }

    // Part 2: SharedMediaPane in offline backup mode (fromBackup=true) never requests preview.thumb
    canPlaySpy.mockRestore();
    {
      const sharedBackupPhoto: Message = {
        id: "411",
        sessionID: baseSession.id,
        senderID: "2001",
        senderName: "Alice",
        time: "2026-12-28T10:02:00Z",
        type: "image",
        content: "",
        media: [{ type: "image", url: "media://file_shared_bak_full_411", name: "bak.jpg" }],
        payload: {
          telegram: {
            mediaPreviews: [{ thumb: "media://file_shared_bak_thumb_411" }],
          },
        },
      };

      const env = setupBatch3Env({
        sessions: [baseSession],
        messagesBySession: { [baseSession.id]: [] },
        fromBackup: true,
        sharedMediaImpl: async () => ({
          items: [sharedBackupPhoto],
          hasMore: false,
          scope: "local_cached",
        }),
        initialContext: { sessionID: baseSession.id },
      });

      const onOpenLightbox = vi.fn();
      const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
      const { unmount } = render(
        <QueryClientProvider client={qc}>
          <HostContextProvider>
            <SharedMediaPane
              sessionID={baseSession.id}
              bucket="media"
              expanded={false}
              fromBackup
              onOpenLightbox={onOpenLightbox}
            />
          </HostContextProvider>
        </QueryClientProvider>,
      );

      const tile = await screen.findByTestId("shared-item-411");
      expect(within(tile).getByAltText("bak.jpg").getAttribute("src")).toBe(
        "/api/v1/files/file_shared_bak_full_411",
      );
      expect(env.fileUrl).not.toHaveBeenCalledWith("media://file_shared_bak_thumb_411");

      fireEvent.click(within(tile).getByTestId("shared-media-preview-411"));
      expect(onOpenLightbox).toHaveBeenCalledWith(
        [
          expect.objectContaining({
            src: "media://file_shared_bak_full_411",
            kind: "image",
          }),
        ],
        0,
      );
      expect(onOpenLightbox.mock.calls[0][0][0].previewSrc).toBeUndefined();

      unmount();
    }
  });

  it("§3.4 M2 regression: paused or taken-over voice NEVER auto-resumes via CAF fallback or steals focus on late error.code=4 or late play() settle", async () => {
    vi.spyOn(console, "warn").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockImplementation((type: string) =>
      type.includes("audio/ogg") ? "probably" : "",
    );

    const pendingPlays: Array<{
      el: HTMLMediaElement;
      resolve: () => void;
      reject: (err: unknown) => void;
    }> = [];

    const playSpy = vi
      .spyOn(HTMLMediaElement.prototype, "play")
      .mockImplementation(function (this: HTMLMediaElement) {
        Object.defineProperty(this, "paused", { configurable: true, value: false });
        this.dispatchEvent(new Event("play"));
        if (this.getAttribute("src")?.includes("file_voice_351")) {
          this.dispatchEvent(new Event("waiting"));
          return new Promise<void>((resolve, reject) => {
            pendingPlays.push({ el: this, resolve, reject });
          });
        }
        return Promise.resolve();
      });

    const pauseSpy = vi
      .spyOn(HTMLMediaElement.prototype, "pause")
      .mockImplementation(function (this: HTMLMediaElement) {
        Object.defineProperty(this, "paused", { configurable: true, value: true });
        this.dispatchEvent(new Event("pause"));
      });

    const msgs: Message[] = [
      {
        id: "351",
        sessionID: baseSession.id,
        senderID: "2001",
        senderName: "Alice",
        time: "2026-12-28T10:00:00Z",
        type: "voice",
        content: "",
        media: [{ type: "voice", url: "media://file_voice_351.ogg", mimeType: "audio/ogg", durationMs: 12000 }],
        payload: { telegram: { voiceCafRef: "media://file_voice_351.caf" } },
      },
      {
        id: "352",
        sessionID: baseSession.id,
        senderID: "2002",
        senderName: "Bob",
        time: "2026-12-28T10:01:00Z",
        type: "voice",
        content: "",
        media: [{ type: "voice", url: "media://file_voice_352.ogg", mimeType: "audio/ogg", durationMs: 9000 }],
      },
    ];

    // Part A: Takeover by Voice B + late error.code=4 + late NotSupportedError rejection on Voice A
    {
      const env = setupBatch3Env({
        sessions: [baseSession],
        messagesBySession: { [baseSession.id]: msgs },
        initialContext: { sessionID: baseSession.id },
      });
      const { container, unmount } = env.renderApp();
      await screen.findByText("Bob");

      const row351 = container.querySelector('article[data-message-id="351"]') as HTMLElement;
      const row352 = container.querySelector('article[data-message-id="352"]') as HTMLElement;
      const audio351 = row351.querySelector("audio") as HTMLAudioElement;
      const audio352 = row352.querySelector("audio") as HTMLAudioElement;

      // 1. Play Voice 351 -> stays pending after emitting play + waiting
      fireEvent.click(within(row351).getByRole("button", { name: /Play voice message/i }));
      expect(playSpy).toHaveBeenCalledTimes(1);
      expect(pendingPlays).toHaveLength(1);

      // 2. Play Voice 352 -> takes over exclusive playback, pausing 351
      fireEvent.click(within(row352).getByRole("button", { name: /Play voice message/i }));
      expect(playSpy).toHaveBeenCalledTimes(2);
      expect(audio351.paused).toBe(true);
      expect(audio352.paused).toBe(false);

      // 3. Late error.code=4 on 351 MUST NOT trigger CAF auto-replay or pause 352
      Object.defineProperty(audio351, "error", {
        configurable: true,
        value: { code: 4, message: "Format not supported" },
      });
      fireEvent.error(audio351);

      // 4. Late rejection on 351's stale play() Promise MUST NOT trigger CAF auto-replay or show error
      await act(async () => {
        pendingPlays[0].reject(Object.assign(new Error("Not supported"), { name: "NotSupportedError" }));
        await Promise.resolve();
      });

      expect(playSpy).toHaveBeenCalledTimes(2);
      expect(audio351.paused).toBe(true);
      expect(audio352.paused).toBe(false);
      expect(within(row351).queryByTestId("voice-error-351")).toBeNull();
      expect(within(row352).getByRole("button", { name: /Pause voice message/i })).toBeInTheDocument();

      unmount();
    }

    // Part B: Manual pause on Voice 351 while pending + late error.code=4 + late play() resolution
    pendingPlays.length = 0;
    playSpy.mockClear();
    pauseSpy.mockClear();
    {
      const env = setupBatch3Env({
        sessions: [baseSession],
        messagesBySession: { [baseSession.id]: msgs },
        initialContext: { sessionID: baseSession.id },
      });
      const { container, unmount } = env.renderApp();
      await screen.findByText("Bob");

      const row351 = container.querySelector('article[data-message-id="351"]') as HTMLElement;
      const audio351 = row351.querySelector("audio") as HTMLAudioElement;

      // Start playing 351 (stays pending/loading), then manually pause 351
      fireEvent.click(within(row351).getByRole("button", { name: /Play voice message/i }));
      expect(playSpy).toHaveBeenCalledTimes(1);
      expect(pendingPlays).toHaveLength(1);

      fireEvent.click(within(row351).getByRole("button", { name: /Pause voice message/i }));
      expect(audio351.paused).toBe(true);

      // Late error.code=4 MUST NOT auto-resume 351
      Object.defineProperty(audio351, "error", {
        configurable: true,
        value: { code: 4, message: "Format not supported" },
      });
      fireEvent.error(audio351);
      expect(playSpy).toHaveBeenCalledTimes(1);
      expect(audio351.paused).toBe(true);

      // Late resolution of stale play() Promise MUST ensure audio stays paused
      Object.defineProperty(audio351, "paused", { configurable: true, value: false });
      await act(async () => {
        pendingPlays[0].resolve();
        await Promise.resolve();
      });
      expect(audio351.paused).toBe(true);
      expect(playSpy).toHaveBeenCalledTimes(1);

      unmount();
    }

    // Part C (R2 M4): Play 351 (attempt 1 pending) -> pause -> play 351 again (attempt 2 active) ->
    // late resolution of attempt 1 MUST NOT pause the active attempt 2 playback!
    pendingPlays.length = 0;
    playSpy.mockClear();
    pauseSpy.mockClear();
    {
      const env = setupBatch3Env({
        sessions: [baseSession],
        messagesBySession: { [baseSession.id]: msgs },
        initialContext: { sessionID: baseSession.id },
      });
      const { container, unmount } = env.renderApp();
      await screen.findByText("Bob");

      const row351 = container.querySelector('article[data-message-id="351"]') as HTMLElement;
      const audio351 = row351.querySelector("audio") as HTMLAudioElement;

      // Attempt 1: pending
      fireEvent.click(within(row351).getByRole("button", { name: /Play voice message/i }));
      expect(playSpy).toHaveBeenCalledTimes(1);
      expect(pendingPlays).toHaveLength(1);

      // Pause
      fireEvent.click(within(row351).getByRole("button", { name: /Pause voice message/i }));
      expect(pauseSpy).toHaveBeenCalledTimes(1);
      expect(audio351.paused).toBe(true);

      // Attempt 2: active playback
      fireEvent.click(within(row351).getByRole("button", { name: /Play voice message/i }));
      expect(playSpy).toHaveBeenCalledTimes(2);
      expect(audio351.paused).toBe(false);

      // Late resolution of attempt 1's stale Promise MUST NOT pause attempt 2
      await act(async () => {
        pendingPlays[0].resolve();
        await Promise.resolve();
      });
      expect(playSpy).toHaveBeenCalledTimes(2);
      expect(pauseSpy).toHaveBeenCalledTimes(1);
      expect(audio351.paused).toBe(false);
      expect(within(row351).getByRole("button", { name: /Pause voice message/i })).toBeInTheDocument();

      unmount();
    }
  });
});
