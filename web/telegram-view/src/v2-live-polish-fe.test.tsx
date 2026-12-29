import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import type {
  Channel,
  Contact,
  ForumTopic,
  Group,
  Message,
  MessageContextResponse,
  OnlineCountResponse,
  Page,
  PeerProfile,
  PinnedMessagesResponse,
  Session,
  UserPresence,
} from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");
const channelBotFixture = loadContract<Channel>("channel_bot.json");

interface PolishEnvOptions {
  channel?: Channel;
  sessions: Session[];
  messagesBySession?: Record<string, Message[]>;
  messagesByKey?: Record<string, Message[]>;
  topicsImpl?: (args: Record<string, unknown>) => Promise<{ items: ForumTopic[] }>;
  searchMessagesImpl?: (query?: Record<string, unknown>) => { groups: Array<{ items: Message[] }> };
  contactsImpl?: (query?: Record<string, unknown>) => Page<Contact>;
  groupsImpl?: (query?: Record<string, unknown>) => Page<Group>;
  presenceByUser?: Record<string, UserPresence>;
  pinnedMessagesImpl?: (args: Record<string, unknown>) => Promise<PinnedMessagesResponse>;
  peerProfileImpl?: (args: Record<string, unknown>) => Promise<PeerProfile>;
  onlineCountImpl?: (args: Record<string, unknown>) => Promise<OnlineCountResponse>;
  messageContextImpl?: (args: Record<string, unknown>) => Promise<MessageContextResponse>;
  syncConversationImpl?: (args: Record<string, unknown>) => Promise<{
    fetchedMessages: number;
    oldestCoveredMsgID?: string;
    historyExhausted: boolean;
  }>;
  fromBackup?: boolean;
  initialContext?: Partial<MorningViewContext>;
}

function setupPolishEnv(opts: PolishEnvOptions) {
  Object.defineProperty(window, "innerWidth", {
    configurable: true,
    writable: true,
    value: 1440,
  });

  const baseChannel: Channel = opts.channel ?? {
    ...channelUserFixture,
    payload: {
      telegram: {
        ...channelUserFixture.payload!.telegram!,
        connectionState: "connected",
      },
    },
  };

  let currentContext: MorningViewContext = {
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
  const sessions = [...opts.sessions];
  const mutableMessagesBySession: Record<string, Message[]> = { ...(opts.messagesBySession ?? {}) };
  const mutableMessagesByKey: Record<string, Message[]> = { ...(opts.messagesByKey ?? {}) };

  const apiGet = vi.fn(
    async (
      reqPath: string,
      options?: MorningChannelApiGetOptions,
    ): Promise<MorningChannelApiGetResult<unknown>> => {
      const source = opts.fromBackup ? ("backup" as const) : undefined;
      if (reqPath === "") return { data: baseChannel, source };
      if (reqPath === "/sessions") return { data: { items: sessions.map((s) => ({ ...s })) }, source };
      if (reqPath === "/sessions/{sessionID}") {
        const sid = options?.path?.sessionID ?? "";
        const found = sessions.find((s) => s.id === sid);
        if (!found) throw Object.assign(new Error("Not found"), { status: 404 });
        return { data: { ...found }, source };
      }
      if (reqPath === "/sessions/{sessionID}/messages") {
        const sid = options?.path?.sessionID ?? "";
        const subID =
          typeof options?.query?.subsessionID === "string" ? options.query.subsessionID : "";
        const scoped = subID ? mutableMessagesByKey[`${sid}:${subID}`] : undefined;
        return { data: { items: [...(scoped ?? mutableMessagesBySession[sid] ?? [])] }, source };
      }
      if (reqPath === "/contacts") {
        const data = opts.contactsImpl
          ? opts.contactsImpl(options?.query as Record<string, unknown> | undefined)
          : { items: [] };
        return { data, source };
      }
      if (reqPath === "/contacts/{contactID}") {
        throw Object.assign(new Error("Not found"), { status: 404 });
      }
      if (reqPath === "/groups") {
        const data = opts.groupsImpl
          ? opts.groupsImpl(options?.query as Record<string, unknown> | undefined)
          : { items: [] };
        return { data, source };
      }
      if (reqPath === "/messages/search") {
        const data = opts.searchMessagesImpl
          ? opts.searchMessagesImpl(options?.query as Record<string, unknown> | undefined)
          : { groups: [{ items: [] }] };
        return { data, source };
      }
      return { data: {}, source };
    },
  );

  const apiPost = vi.fn(async () => ({ data: { messages: [] } }));
  const copyText = vi.fn(async () => {});
  const toastSuccess = vi.fn(async () => {});
  const toastInfo = vi.fn(async () => {});
  const toastError = vi.fn(async () => {});

  const call = vi.fn(async (name: string, args?: Record<string, unknown>) => {
    const a = args ?? {};
    if (name === "folder.list") return { items: [] };
    if (name === "topic.list") {
      if (opts.topicsImpl) return opts.topicsImpl(a);
      return { items: [] };
    }
    if (name === "session.mark_read") return { ok: true };
    if (name === "sync.conversation") {
      if (opts.syncConversationImpl) return opts.syncConversationImpl(a);
      return { fetchedMessages: 0, historyExhausted: true };
    }
    if (name === "peer.presence") return { items: opts.presenceByUser ?? {} };
    if (name === "peer.boosts") return { level: 1, currentLevelBoosts: 2, boosts: 5, nextLevelBoosts: 10 };
    if (name === "peer.common_groups") return { groups: [], hasMore: false };
    if (name === "peer.online_count") {
      if (opts.onlineCountImpl) return opts.onlineCountImpl(a);
      return { onlineCount: 128 };
    }
    if (name === "message.pinned") {
      if (opts.pinnedMessagesImpl) return opts.pinnedMessagesImpl(a);
      return { items: [], totalCount: 0 };
    }
    if (name === "peer.profile") {
      if (opts.peerProfileImpl) return opts.peerProfileImpl(a);
      return {
        peerID: String(a.peerID ?? ""),
        peerKind: "user",
        title: "Resolved User",
        muted: false,
      };
    }
    if (name === "message.context") {
      if (opts.messageContextImpl) return opts.messageContextImpl(a);
      return {
        items: [],
        targetFound: false,
        hasOlder: false,
        hasNewer: false,
        source: "local",
      };
    }
    if (name === "group.members") return { members: [], totalCount: 0, hasMore: false };
    if (name === "peer.shared_counts") return { counts: {}, scope: "upstream" };
    if (name === "peer.shared_media") return { items: [], hasMore: false, scope: "upstream" };
    return {};
  });

  const setHeader = vi.fn(async (_spec: MorningViewHeaderSpec) => undefined);
  const setSubnavOpen = vi.fn(async (open: boolean) => {
    currentContext = {
      ...currentContext,
      subnav: { docked: currentContext.subnav?.docked ?? true, open },
    };
    contextListeners.forEach((fn) => fn(currentContext));
  });
  const setRoute = vi.fn(async (nextRoute?: MorningViewRoute) => {
    const params: Record<string, string> = {};
    if (nextRoute?.params) {
      for (const [k, v] of Object.entries(nextRoute.params)) {
        if (v !== undefined && v !== null) params[k] = String(v);
      }
    }
    currentContext = {
      ...currentContext,
      view: nextRoute?.view,
      sessionID: nextRoute?.sessionID,
      messageID: nextRoute?.messageID,
      params: Object.keys(params).length > 0 ? params : undefined,
    };
    contextListeners.forEach((fn) => fn(currentContext));
  });

  const client = {
    available: true,
    get context() {
      return currentContext;
    },
    onContext(fn: (ctx: MorningViewContext) => void) {
      contextListeners.add(fn);
      return () => contextListeners.delete(fn);
    },
    onEvents: vi.fn((handlers: { onEvent?: (ev: MorningViewEvent<Record<string, unknown>>) => void }) => {
      const fn = handlers?.onEvent;
      if (typeof fn !== "function") return () => {};
      eventListeners.add(fn);
      return () => eventListeners.delete(fn);
    }),
    api: { get: apiGet, post: apiPost },
    call,
    openExternal: vi.fn(async () => undefined),
    openPage: vi.fn(async () => undefined),
    askAssistant: vi.fn(async () => undefined),
    insertDraft: vi.fn(async () => undefined),
    invokeAction: vi.fn(async () => undefined),
    files: {
      url: (ref: string) =>
        ref.startsWith("http")
          ? ref
          : `/api/v1/files/${ref.replace(/^media:\/\//, "")}`,
      get: vi.fn(async () => ({ url: "" })),
      choose: vi.fn(async () => []),
      upload: vi.fn(async () => ({ uploadID: "u1", name: "u.png", size: 1 })),
      cancel: vi.fn(async () => undefined),
      onUpload: vi.fn(() => () => {}),
      save: vi.fn(async () => undefined),
    },
    ui: {
      setHeader,
      setRoute,
      setSubnavOpen,
      setHeight: vi.fn(async () => undefined),
      openPage: vi.fn(async () => undefined),
      copyText,
      toast: vi.fn(async () => undefined),
      onDraftInsert: vi.fn(() => () => {}),
      onAction(fn: (ev: MorningViewActionEvent) => void) {
        actionListeners.add(fn);
        return () => actionListeners.delete(fn);
      },
    },
    toast: {
      show: vi.fn(async () => undefined),
      info: toastInfo,
      success: toastSuccess,
      error: toastError,
    },
    kv: {
      get: vi.fn(async () => null),
      set: vi.fn(async () => ({ key: "", value: "", revision: 1 })),
      delete: vi.fn(async () => undefined),
      list: vi.fn(async () => ({ items: [] })),
      patch: vi.fn(async () => ({ results: [] })),
    },
  };

  Object.defineProperty(window, "morning", {
    configurable: true,
    writable: true,
    value: client,
  });
  Object.defineProperty(window, "morningKit", {
    configurable: true,
    writable: true,
    value: { client, elements: [], has: () => true },
  });

  const renderApp = (useDefaultQueryClient = false) => {
    if (useDefaultQueryClient) {
      return render(<App />);
    }
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 } },
    });
    return render(<App queryClient={qc} />);
  };

  return {
    apiGet,
    apiPost,
    call,
    setHeader,
    setRoute,
    toastInfo,
    toastSuccess,
    toastError,
    sessions,
    messagesBySession: mutableMessagesBySession,
    messagesByKey: mutableMessagesByKey,
    emitAction: (ev: MorningViewActionEvent) => {
      act(() => {
        actionListeners.forEach((fn) => fn(ev));
      });
    },
    emitEvent: (ev: MorningViewEvent<Record<string, unknown>>) => {
      act(() => {
        eventListeners.forEach((fn) => fn(ev));
      });
    },
    renderApp,
  };
}

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("Wave B Frontend Live Polish (Items 1-7)", () => {
  it("Item 1 (P1+B2): renders video stickers, Lottie stickers (thumb & fallback), static stickers (no redundant emoji), GIFs, videos with play/duration, and uncropped single images", async () => {
    const groupSession: Session = {
      id: "-1009900001001",
      name: "Media Showcase",
      content: "Latest",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 20, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    const msgs: Message[] = [
      // 1. Video sticker (.webm)
      {
        id: "101",
        sessionID: groupSession.id,
        senderID: "1001",
        senderName: "Alice",
        time: "2026-12-28T10:00:00Z",
        type: "sticker",
        content: "🌟",
        media: [
          {
            type: "sticker",
            url: "media://sticker_video.webm",
            mimeType: "video/webm",
            name: "sticker.webm",
            thumbnail: "media://sticker_video_thumb.jpg",
          },
        ],
      },
      // 2. Lottie sticker WITH thumbnail (.tgs)
      {
        id: "102",
        sessionID: groupSession.id,
        senderID: "1002",
        senderName: "Bob",
        time: "2026-12-28T10:01:00Z",
        type: "sticker",
        content: "🎉",
        media: [
          {
            type: "sticker",
            url: "media://animated.tgs",
            mimeType: "application/x-tgsticker",
            name: "animated.tgs",
            thumbnail: "media://lottie_thumb.webp",
          },
        ],
      },
      // 3. Lottie sticker WITHOUT thumbnail (.tgs) -> emoji fallback card
      {
        id: "103",
        sessionID: groupSession.id,
        senderID: "1003",
        senderName: "Carol",
        time: "2026-12-28T10:02:00Z",
        type: "sticker",
        content: "🦊",
        media: [
          {
            type: "sticker",
            url: "media://no_thumb.tgs",
            mimeType: "application/x-tgsticker",
            name: "no_thumb.tgs",
          },
        ],
      },
      // 4. Static WebP sticker -> transparent container, object-contain, NO standalone 🌿 line
      {
        id: "104",
        sessionID: groupSession.id,
        senderID: "1004",
        senderName: "Dave",
        time: "2026-12-28T10:03:00Z",
        type: "sticker",
        content: "🌿",
        media: [
          {
            type: "sticker",
            url: "media://static.webp",
            mimeType: "image/webp",
            name: "static.webp",
          },
        ],
      },
      // 5. GIF animation (video/mp4 + isAnimation: true)
      {
        id: "105",
        sessionID: groupSession.id,
        senderID: "1005",
        senderName: "Eve",
        time: "2026-12-28T10:04:00Z",
        type: "video",
        content: "",
        media: [
          {
            type: "video",
            url: "media://anim.mp4",
            mimeType: "video/mp4",
            name: "animation.gif.mp4",
            thumbnail: "media://anim_poster.jpg",
          },
        ],
        payload: { telegram: { isAnimation: true } },
      },
      // 6. Regular video (preload="none", poster, play icon, duration badge)
      {
        id: "106",
        sessionID: groupSession.id,
        senderID: "1006",
        senderName: "Frank",
        time: "2026-12-28T10:05:00Z",
        type: "video",
        content: "",
        media: [
          {
            type: "video",
            url: "media://clip.mp4",
            mimeType: "video/mp4",
            name: "clip.mp4",
            thumbnail: "media://clip_poster.jpg",
            durationMs: 95000,
            width: 1280,
            height: 720,
          },
        ],
      },
      // 7. Single wide screenshot (749x227) -> natural aspect ratio, NO aspect-[16/11], NO object-cover
      {
        id: "107",
        sessionID: groupSession.id,
        senderID: "1007",
        senderName: "Grace",
        time: "2026-12-28T10:06:00Z",
        type: "image",
        content: "",
        media: [
          {
            type: "image",
            url: "media://wide_shot.png",
            mimeType: "image/png",
            name: "wide_shot.png",
            width: 749,
            height: 227,
          },
        ],
      },
    ];

    const env = setupPolishEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: msgs },
      initialContext: { sessionID: groupSession.id },
    });

    const { container } = env.renderApp();
    await screen.findByText("Alice");

    // 1. Video sticker
    const row101 = container.querySelector('article[data-message-id="101"]') as HTMLElement;
    const vid101 = row101.querySelector("video") as HTMLVideoElement;
    expect(vid101).not.toBeNull();
    expect(vid101.getAttribute("src")).toBe("/api/v1/files/sticker_video.webm");
    expect(vid101.getAttribute("poster")).toBe("/api/v1/files/sticker_video_thumb.jpg");
    expect(vid101.getAttribute("preload")).toBe("metadata");
    expect(vid101.autoplay).toBe(true);
    expect(vid101.loop).toBe(true);
    expect(vid101.muted).toBe(true);
    expect(vid101.playsInline).toBe(true);
    expect(vid101.className).toContain("max-h-[180px]");
    expect(vid101.className).toContain("max-w-[180px]");
    expect(vid101.className).toContain("object-contain");
    expect(row101.querySelector("img")).toBeNull();
    expect(within(row101).queryByTestId("media-image-error")).toBeNull();
    expect(row101.querySelector('[data-msg-text-body="101"]')).toBeNull();

    // 2. Lottie sticker with thumbnail -> renders thumbnail in <img>, NOT .tgs
    const row102 = container.querySelector('article[data-message-id="102"]') as HTMLElement;
    const img102 = row102.querySelector("img") as HTMLImageElement;
    expect(img102).not.toBeNull();
    expect(img102.getAttribute("src")).toBe("/api/v1/files/lottie_thumb.webp");
    expect(img102.className).toContain("object-contain");
    expect(row102.querySelector('[data-msg-text-body="102"]')).toBeNull();
    // If thumbnail fails -> degrades to emoji fallback, NOT "图片不可用"
    fireEvent.error(img102);
    expect(within(row102).getByTestId("sticker-lottie-fallback")).toHaveTextContent("🎉");
    expect(within(row102).getByTestId("sticker-lottie-fallback")).toHaveTextContent("动态贴纸");
    expect(within(row102).queryByTestId("media-image-error")).toBeNull();

    // 3. Lottie sticker without thumbnail -> direct emoji fallback, zero <img>
    const row103 = container.querySelector('article[data-message-id="103"]') as HTMLElement;
    expect(row103.querySelector("img")).toBeNull();
    const fallback103 = within(row103).getByTestId("sticker-lottie-fallback");
    expect(fallback103).toHaveTextContent("🦊");
    expect(fallback103).toHaveTextContent("动态贴纸");
    expect(row103.querySelector('[data-msg-text-body="103"]')).toBeNull();

    // 4. Static WebP sticker -> transparent container, object-contain, no bg-muted, no aspect-[16/11], no redundant 🌿
    const row104 = container.querySelector('article[data-message-id="104"]') as HTMLElement;
    const img104 = row104.querySelector("img") as HTMLImageElement;
    expect(img104).not.toBeNull();
    expect(img104.className).toContain("max-h-[180px]");
    expect(img104.className).toContain("max-w-[180px]");
    expect(img104.className).toContain("object-contain");
    expect(img104.className).not.toContain("object-cover");
    const single104 = within(row104).getByTestId("single-media");
    expect(single104.className).not.toContain("bg-muted");
    expect(row104.innerHTML).not.toContain("aspect-[16/11]");
    expect(row104.querySelector('[data-msg-text-body="104"]')).toBeNull();

    // 5. GIF animation -> autoplay loop muted playsInline preload=metadata + GIF badge
    const row105 = container.querySelector('article[data-message-id="105"]') as HTMLElement;
    const vid105 = row105.querySelector("video") as HTMLVideoElement;
    expect(vid105).not.toBeNull();
    expect(vid105.autoplay).toBe(true);
    expect(vid105.loop).toBe(true);
    expect(vid105.muted).toBe(true);
    expect(vid105.playsInline).toBe(true);
    expect(vid105.getAttribute("preload")).toBe("metadata");
    expect(vid105.getAttribute("poster")).toBe("/api/v1/files/anim_poster.jpg");
    expect(vid105.className).toContain("max-h-[260px]");
    expect(vid105.className).toContain("max-w-[280px]");
    expect(vid105.className).toContain("object-contain");
    expect(within(row105).getByTestId("media-gif-badge")).toHaveTextContent("GIF");

    // 6. Regular video -> static <img> poster (ZERO <video> nodes, SPEC §3.2 S-8), play icon, duration badge 1:35
    const row106 = container.querySelector('article[data-message-id="106"]') as HTMLElement;
    expect(row106.querySelectorAll("video")).toHaveLength(0);
    const poster106 = row106.querySelector("img") as HTMLImageElement;
    expect(poster106).not.toBeNull();
    expect(poster106.getAttribute("src")).toBe("/api/v1/files/clip_poster.jpg");
    expect(within(row106).getByTestId("media-video-play-icon")).toBeInTheDocument();
    expect(within(row106).getByTestId("media-video-duration")).toHaveTextContent("1:35");

    // 7. Single wide image (749x227) -> uncropped object-contain, max-w-[360px] max-h-[320px], no aspect-[16/11]
    const row107 = container.querySelector('article[data-message-id="107"]') as HTMLElement;
    const img107 = row107.querySelector("img") as HTMLImageElement;
    expect(img107).not.toBeNull();
    expect(img107.className).toContain("object-contain");
    expect(img107.className).not.toContain("object-cover");
    expect(img107.className).toContain("max-w-[360px]");
    expect(img107.className).toContain("max-h-[320px]");
    expect(row107.innerHTML).not.toContain("aspect-[16/11]");
  });

  it("Item 2 (P2): fetches peer.online_count immediately on entering a group without opening InspectorPanel and deduplicates with InspectorPanel", async () => {
    const groupSession: Session = {
      id: "-1009900001001",
      name: "Synthetic Chat Group",
      content: "hi",
      payload: {
        telegram: {
          chatType: "supergroup",
          membership: "joined",
          memberCount: 2450,
          onlineCount: 95,
          canPost: true,
          historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    const env = setupPolishEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: [] },
      onlineCountImpl: async () => ({ onlineCount: 128 }),
      initialContext: { sessionID: groupSession.id },
    });

    env.renderApp();

    // Immediately calls peer.online_count without opening InspectorPanel!
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.online_count", { sessionID: groupSession.id });
    });
    await waitFor(() => {
      const lastHeader = env.setHeader.mock.calls.at(-1)?.[0];
      const badgeText = (lastHeader?.badges ?? []).map((b) => b.label).join(" ");
      expect(badgeText).toContain("2,450 位成员");
      expect(badgeText).toContain("128 人在线");
    });

    // Opening InspectorPanel shares the same 60s query cache (still 1 call total!)
    env.emitAction({ kind: "action", id: "info" });
    await screen.findByTestId("detail-drawer");
    const onlineCalls = env.call.mock.calls.filter(([name]) => name === "peer.online_count");
    expect(onlineCalls).toHaveLength(1);
  });

  it("Item 2 (P2): does NOT query peer.online_count in Bot mode", async () => {
    const groupSession: Session = {
      id: "-100999",
      name: "Bot Group",
      content: "hi",
      payload: {
        telegram: {
          chatType: "supergroup",
          memberCount: 50,
        },
      },
    };
    const env = setupPolishEnv({
      channel: channelBotFixture,
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: [] },
      initialContext: { sessionID: groupSession.id },
    });
    env.renderApp();
    await waitFor(() => {
      expect(env.setHeader).toHaveBeenCalledWith(expect.objectContaining({ title: "Bot Group" }));
    });
    expect(env.call).not.toHaveBeenCalledWith("peer.online_count", expect.anything());
  });

  it("Item 3 (P4): resolving peer.profile via UserProfilePopover remounts chat stream and sidebar <mk-avatar> to heal failedSrc lock", async () => {
    const peerID = "990001001";
    const sameAvatarRef = "media://file_synth_user.jpg";
    const groupSession: Session = {
      id: "-1009900001001",
      name: "Synthetic Group",
      content: "Hello",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const dmSession: Session = {
      id: peerID,
      contactID: peerID,
      name: "Synthetic User",
      avatarURL: sameAvatarRef,
      content: "DM",
      payload: { telegram: { chatType: "private", canPost: true } },
    };
    const msg: Message = {
      id: "5001",
      sessionID: groupSession.id,
      senderID: peerID,
      senderName: "Synthetic User",
      time: "2026-12-28T11:00:00Z",
      type: "text",
      content: "My avatar previously 502d",
      payload: {
        telegram: {
          senderAvatarURL: sameAvatarRef,
        },
      },
    };

    const env = setupPolishEnv({
      sessions: [groupSession, dmSession],
      messagesBySession: { [groupSession.id]: [msg] },
      peerProfileImpl: async () => ({
        peerID,
        peerKind: "user",
        title: "Synthetic User",
        avatarURL: sameAvatarRef,
        muted: false,
      }),
      initialContext: { sessionID: groupSession.id },
    });

    env.renderApp();
    await screen.findByText("My avatar previously 502d");

    const avatarBtn = screen.getByTestId("sender-avatar-btn-5001");
    const msgAvatarBefore = avatarBtn.querySelector("mk-avatar");
    const sidebarRow = screen.getByTestId(`session-item-${peerID}`);
    const sidebarAvatarBefore = sidebarRow.querySelector("mk-avatar");
    expect(msgAvatarBefore).not.toBeNull();
    expect(sidebarAvatarBefore).not.toBeNull();

    // Click sender avatar -> UserProfilePopover calls peer.profile -> notifies AvatarOverrides -> remounts <mk-avatar>
    fireEvent.click(avatarBtn);
    await screen.findByTestId("user-profile-popover");

    await waitFor(() => {
      const msgAvatarAfter = screen.getByTestId("sender-avatar-btn-5001").querySelector("mk-avatar");
      const sidebarAvatarAfter = screen.getByTestId(`session-item-${peerID}`).querySelector("mk-avatar");
      expect(msgAvatarAfter).not.toBeNull();
      expect(msgAvatarAfter).not.toBe(msgAvatarBefore);
      expect(msgAvatarAfter?.getAttribute("src")).toBe(sameAvatarRef);
      expect(sidebarAvatarAfter).not.toBe(sidebarAvatarBefore);
    });
  });

  it("Item 4 (P3 Case A + scroll mark_read + Opus M1): docks at unread divider without clearing all unread on entry, advances mark_read on scroll & FAB click, and preserves Opus M1 zero-interaction guard", async () => {
    const unreadGroup: Session = {
      id: "-100500",
      name: "Unread Group",
      content: "Msg 105",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 3,
          readInboxMaxID: 102,
          historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msgs: Message[] = [
      { id: "101", sessionID: unreadGroup.id, senderID: "1", senderName: "A", time: "2026-12-28T10:01:00Z", type: "text", content: "Read 101" },
      { id: "102", sessionID: unreadGroup.id, senderID: "1", senderName: "A", time: "2026-12-28T10:02:00Z", type: "text", content: "Read 102" },
      { id: "103", sessionID: unreadGroup.id, senderID: "2", senderName: "B", time: "2026-12-28T10:03:00Z", type: "text", content: "Unread 103" },
      { id: "104", sessionID: unreadGroup.id, senderID: "2", senderName: "B", time: "2026-12-28T10:04:00Z", type: "text", content: "Unread 104" },
      { id: "105", sessionID: unreadGroup.id, senderID: "2", senderName: "B", time: "2026-12-28T10:05:00Z", type: "text", content: "Unread 105" },
    ];

    // Part 1: Auto-selected first session (no sessionID in route) -> 0 mark_read calls (Opus M1)
    {
      const env = setupPolishEnv({
        sessions: [unreadGroup],
        messagesBySession: { [unreadGroup.id]: msgs },
      });
      const rendered = env.renderApp();
      await screen.findByText("Unread 103");
      expect(screen.getByTestId("unread-divider")).toHaveTextContent("以下为新消息");
      await act(async () => {
        await Promise.resolve();
      });
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
      rendered.unmount();
    }

    // Part 2: Explicit open -> shows unread divider before 103, does NOT mark 105 read on entry,
    // scroll advances mark_read incrementally to 104, clicking ↓ FAB marks 105 read!
    {
      const env = setupPolishEnv({
        sessions: [unreadGroup],
        messagesBySession: { [unreadGroup.id]: msgs },
        initialContext: { sessionID: unreadGroup.id },
      });
      const { container } = env.renderApp();
      await screen.findByText("Unread 103");

      const divider = screen.getByTestId("unread-divider");
      expect(divider).toHaveTextContent("以下为新消息");
      // Divider sits right before message 103
      const nextSibling = divider.nextElementSibling;
      expect(nextSibling?.getAttribute("data-message-id")).toBe("103");

      // Should NOT have marked 105 read upon entering at unread position
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

      // FAB shows ↓ with unread count badge "3"
      const fab = screen.getByTestId("scroll-to-bottom-fab");
      expect(fab).toHaveTextContent("3");

      // Mock geometry so 101..104 are within viewport bottom (y <= 500), 105 is below viewport (y = 700)
      const scrollEl = container.querySelector("mk-scroll-view") as HTMLElement;
      vi.spyOn(scrollEl, "getBoundingClientRect").mockReturnValue({
        top: 0,
        bottom: 500,
        left: 0,
        right: 800,
        width: 800,
        height: 500,
        x: 0,
        y: 0,
        toJSON: () => {},
      });
      const positions: Record<string, number> = {
        "101": 50,
        "102": 150,
        "103": 250,
        "104": 420,
        "105": 700,
      };
      for (const [id, top] of Object.entries(positions)) {
        const row = container.querySelector(`article[data-message-id="${id}"]`) as HTMLElement;
        vi.spyOn(row, "getBoundingClientRect").mockReturnValue({
          top,
          bottom: top + 60,
          left: 0,
          right: 800,
          width: 800,
          height: 60,
          x: 0,
          y: top,
          toJSON: () => {},
        });
      }

      fireEvent.wheel(scrollEl, { deltaY: 120 });
      scrollEl.scrollTop = 120;
      fireEvent.scroll(scrollEl);
      await waitFor(
        () => {
          expect(env.call).toHaveBeenCalledWith("session.mark_read", {
            sessionID: unreadGroup.id,
            maxMessageID: "104",
          });
        },
        { timeout: 2000 },
      );

      // Clicking ↓ FAB jumps to latest and marks 105 read
      fireEvent.click(fab);
      await waitFor(() => {
        expect(env.call).toHaveBeenCalledWith("session.mark_read", {
          sessionID: unreadGroup.id,
          maxMessageID: "105",
        });
      });
    }
  });

  it("Item 4 (P3 Case B): opens unread context window when readInboxMaxID is older than first loaded page, and ↓ FAB jumps to latest & marks read", async () => {
    const bigUnreadGroup: Session = {
      id: "-100777",
      name: "Big Unread Group",
      content: "Latest 505",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 405,
          readInboxMaxID: 100,
          historySync: { state: "idle", syncedCount: 50, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const latestMsgs: Message[] = [
      { id: "504", sessionID: bigUnreadGroup.id, senderID: "2", senderName: "B", time: "2026-12-28T12:00:00Z", type: "text", content: "Latest 504" },
      { id: "505", sessionID: bigUnreadGroup.id, senderID: "2", senderName: "B", time: "2026-12-28T12:01:00Z", type: "text", content: "Latest 505" },
    ];
    const unreadCtxMsgs: Message[] = [
      { id: "100", sessionID: bigUnreadGroup.id, senderID: "1", senderName: "A", time: "2026-12-20T10:00:00Z", type: "text", content: "Last read 100" },
      { id: "101", sessionID: bigUnreadGroup.id, senderID: "2", senderName: "B", time: "2026-12-20T10:01:00Z", type: "text", content: "First unread 101" },
    ];

    const env = setupPolishEnv({
      sessions: [bigUnreadGroup],
      messagesBySession: { [bigUnreadGroup.id]: latestMsgs },
      messageContextImpl: async (args) => {
        if (args.messageID === "101") {
          return {
            items: unreadCtxMsgs,
            targetFound: true,
            hasOlder: true,
            hasNewer: true,
            oldestID: "100",
            newestID: "101",
            source: "remote_context",
          };
        }
        return { items: [], targetFound: false, hasOlder: false, hasNewer: false, source: "local" };
      },
      initialContext: { sessionID: bigUnreadGroup.id },
    });

    const { container } = env.renderApp();

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.context", {
        sessionID: bigUnreadGroup.id,
        messageID: "101",
        direction: "around",
        limit: 30,
      });
    });

    const stream = await screen.findByTestId("message-scroll-view");
    expect(await within(stream).findByText("First unread 101")).toBeInTheDocument();
    expect(stream).toHaveAttribute("data-anchor-mode", "around");
    expect(within(stream).getByTestId("unread-divider")).toHaveTextContent("以下为新消息");
    expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

    // Click ↓ FAB -> switches to latest mode and marks 505 read
    const fab = screen.getByTestId("scroll-to-bottom-fab");
    expect(fab).toHaveTextContent("405");
    fireEvent.click(fab);

    await waitFor(() => {
      expect(screen.getByTestId("message-scroll-view")).toHaveAttribute("data-anchor-mode", "latest");
      expect(container.querySelector('article[data-message-id="505"]')).not.toBeNull();
      expect(env.call).toHaveBeenCalledWith("session.mark_read", {
        sessionID: bigUnreadGroup.id,
        maxMessageID: "505",
      });
    });
  });

  it("Item 5 (P7): removes jumpWindow banner/manual buttons, auto-loads older/newer on scroll edge with scrollHeight compensation, shows retry on error, and auto-backfills main timeline on reach-start", async () => {
    const groupSession: Session = {
      id: "-100888",
      name: "Seamless Scroll Group",
      content: "Msg 900",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "idle", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const mainMsgs: Message[] = [
      { id: "895", sessionID: groupSession.id, senderID: "1", senderName: "A", time: "2026-12-28T11:00:00Z", type: "text", content: "Main 895" },
      { id: "896", sessionID: groupSession.id, senderID: "1", senderName: "A", time: "2026-12-28T11:01:00Z", type: "text", content: "Main 896" },
      { id: "897", sessionID: groupSession.id, senderID: "1", senderName: "A", time: "2026-12-28T11:02:00Z", type: "text", content: "Main 897" },
      { id: "898", sessionID: groupSession.id, senderID: "1", senderName: "A", time: "2026-12-28T11:03:00Z", type: "text", content: "Main 898" },
      { id: "899", sessionID: groupSession.id, senderID: "1", senderName: "A", time: "2026-12-28T11:04:00Z", type: "text", content: "Main 899" },
      {
        id: "900",
        sessionID: groupSession.id,
        senderID: "2",
        senderName: "B",
        time: "2026-12-28T11:05:00Z",
        type: "text",
        content: "Main 900 replying to 50",
        replyTo: "50",
        payload: {
          telegram: { reply: { messageID: "50", senderName: "A", snippet: "Old 50" } },
        },
      },
    ];
    const msg49: Message = { id: "49", sessionID: groupSession.id, senderID: "1", senderName: "A", time: "2026-12-20T09:59:00Z", type: "text", content: "Older 49" };
    const msg50: Message = { id: "50", sessionID: groupSession.id, senderID: "1", senderName: "A", time: "2026-12-20T10:00:00Z", type: "text", content: "Old 50" };
    const msg51: Message = { id: "51", sessionID: groupSession.id, senderID: "1", senderName: "A", time: "2026-12-20T10:01:00Z", type: "text", content: "Newer 51" };

    let failNewerOnce = true;
    const env = setupPolishEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: mainMsgs },
      messageContextImpl: async (args) => {
        if (args.direction === "around") {
          return {
            items: [msg50],
            targetFound: true,
            hasOlder: true,
            hasNewer: true,
            oldestID: "50",
            newestID: "50",
            source: "remote_context",
          };
        }
        if (args.direction === "older") {
          return {
            items: [msg49],
            targetFound: true,
            hasOlder: false,
            hasNewer: true,
            oldestID: "49",
            newestID: "49",
            source: "remote_context",
          };
        }
        if (failNewerOnce) {
          failNewerOnce = false;
          throw new Error("Transient context failure");
        }
        return {
          items: [msg51],
          targetFound: true,
          hasOlder: true,
          hasNewer: false,
          oldestID: "51",
          newestID: "51",
          source: "remote_context",
        };
      },
      initialContext: { sessionID: groupSession.id },
    });

    const { container } = env.renderApp();
    await screen.findByText("Main 900 replying to 50");

    // Reach-start on main timeline triggers throttled lazy sync.conversation(maxPages: 1)
    const mainScroll = container.querySelector("mk-scroll-view") as HTMLElement;
    fireEvent(mainScroll, new CustomEvent("mk-reach-start", { bubbles: true }));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("sync.conversation", {
        sessionID: groupSession.id,
        maxPages: 1,
      });
    });

    // Click reply to enter unified around mode
    fireEvent.click(screen.getByTestId("quote-block"));
    const stream = await screen.findByTestId("message-scroll-view");
    expect(await within(stream).findByText("Old 50")).toBeInTheDocument();
    expect(stream).toHaveAttribute("data-anchor-mode", "around");

    // Banner and manual load buttons are GONE
    expect(screen.queryByText("正在查看历史定位上下文")).toBeNull();
    expect(screen.queryByTestId("jump-window-load-older")).toBeNull();
    expect(screen.queryByTestId("jump-window-load-newer")).toBeNull();

    // Scroll near top -> auto-loads older & compensates scrollTop by scrollHeight delta once DOM renders Older 49
    Object.defineProperty(stream, "scrollHeight", {
      configurable: true,
      get: () => (stream.querySelector('[data-message-id="49"]') ? 1320 : 1000),
    });
    Object.defineProperty(stream, "clientHeight", {
      configurable: true,
      get: () => 500,
    });
    stream.scrollTop = 100;

    fireEvent.scroll(stream);
    expect(await within(stream).findByText("Older 49")).toBeInTheDocument();
    await waitFor(() => {
      expect(stream.scrollTop).toBe(420);
    });

    // Scroll near bottom -> first attempt fails -> shows inline retry button -> clicking retry loads newer 51
    stream.scrollTop = 700; // 1320 - 700 - 500 = 120 < 240
    fireEvent.scroll(stream);
    const retryBtn = await within(stream).findByTestId("jump-window-retry");
    fireEvent.click(retryBtn);
    expect(await within(stream).findByText("Newer 51")).toBeInTheDocument();
  });

  it("Item 6 (P6+B3): aligns typography (13px body, 13px/1.6 RichText, 500 sender, 45% hover), removes permanent ReplyBlock gray bg, and deduplicates [图片] [image] in PinnedBar & ReplyBlock", async () => {
    const css = fs.readFileSync(path.resolve(__dirname, "index.css"), "utf8");
    expect(css).toContain("text-sm");
    expect(css).toContain(".tg-msg-hover:hover");
    expect(css).toContain("45%");

    const groupSession: Session = {
      id: "-100666",
      name: "Typography Group",
      content: "Hi",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msgs: Message[] = [
      {
        id: "601",
        sessionID: groupSession.id,
        senderID: "2001",
        senderName: "Alice",
        time: "2026-12-28T10:00:00Z",
        type: "text",
        content: "Regular reply to image",
        payload: {
          telegram: {
            reply: {
              messageID: "600",
              senderName: "Synthetic Broadcast",
              mediaType: "image",
              snippet: "[image]",
            },
          },
        },
      },
      {
        id: "602",
        sessionID: groupSession.id,
        senderID: "2002",
        senderName: "Bob",
        time: "2026-12-28T10:01:00Z",
        type: "text",
        content: "Quote reply",
        payload: {
          telegram: {
            reply: {
              messageID: "601",
              senderName: "Alice",
              snippet: "Partial excerpt",
              isQuote: true,
            },
          },
        },
      },
    ];

    const env = setupPolishEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: msgs },
      pinnedMessagesImpl: async () => ({
        items: [
          {
            messageID: "600",
            senderName: "Synthetic Broadcast",
            mediaType: "image",
            snippet: "[image]",
          },
        ],
        totalCount: 1,
      }),
      initialContext: { sessionID: groupSession.id },
    });

    const { container } = env.renderApp();
    await screen.findByText("Regular reply to image");

    // PinnedBar deduplicates "[图片] [image]" -> "[图片]"
    const pinnedSnippet = await screen.findByTestId("pinned-bar-snippet");
    expect(pinnedSnippet.textContent?.trim()).toBe("[图片]");
    expect(pinnedSnippet.textContent).not.toContain("[image]");

    // Message row styling: tg-msg-hover, sender font-medium, RichText text-sm leading-[1.6]
    const row601 = container.querySelector('article[data-message-id="601"]') as HTMLElement;
    expect(row601.className).toContain("tg-msg-hover");
    expect(row601.className).not.toContain("hover:bg-hover");
    const senderBtn = within(row601).getByTestId("sender-name-btn-601");
    expect(senderBtn.className).toContain("font-medium");
    expect(senderBtn.className).not.toContain("font-semibold");
    const textBody = row601.querySelector('[data-msg-text-body="601"] > div') as HTMLElement;
    expect(textBody.className).toContain("text-sm");
    expect(textBody.className).toContain("leading-[1.6]");

    // 1-line ReplyBlock has transparent bg (no permanent bg-muted/60), hover:bg-muted/60, and localized "[图片]"
    const reply601 = within(row601).getByTestId("quote-block");
    expect(reply601.className).not.toMatch(/(^|\s)bg-muted\/60(\s|$)/);
    expect(reply601.className).toContain("hover:bg-muted/60");
    expect(reply601).toHaveTextContent("[图片]");
    expect(reply601).not.toHaveTextContent("[image]");

    // Quote ReplyBlock keeps tg-reply-quote styling
    const row602 = container.querySelector('article[data-message-id="602"]') as HTMLElement;
    const reply602 = within(row602).getByTestId("quote-block");
    expect(reply602.className).toContain("tg-reply-quote");
  });

  it("Item 7 (P5+B5): DirectorySidebar restores Groups & Channels, fixes 0-online label to '联系人', supports filter pills + collapse/expand + pagination", async () => {
    const groupSession: Session = {
      id: "-1009901",
      name: "Telegram Devs",
      content: "hi",
      payload: { telegram: { chatType: "supergroup", memberCount: 420 } },
    };

    const env = setupPolishEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: [] },
      presenceByUser: {}, // 0 online!
      contactsImpl: (query) => {
        if (query?.after === "c-page-2") {
          return {
            items: [
              { id: "102", displayName: "Contact Page 2", payload: { telegram: { username: "p2user" } } },
            ],
            pagination: { has_more_after: false },
          };
        }
        return {
          items: [
            { id: "101", displayName: "Offline Alice", payload: { telegram: { username: "alice" } } },
            { id: "901", displayName: "HelperBot", payload: { telegram: { username: "helper_bot", isBot: true } } },
          ],
          pagination: { has_more_after: true, after_cursor: "c-page-2" },
        };
      },
      groupsImpl: (query) => {
        if (query?.after === "g-page-2") {
          return {
            items: [
              { id: "-1009902", displayName: "Channel Page 2", payload: { telegram: { chatType: "channel", memberCount: 900 } } },
            ],
            pagination: { has_more_after: false },
          };
        }
        return {
          items: [
            { id: "-1009901", displayName: "Telegram Devs", payload: { telegram: { chatType: "supergroup", username: "tg_devs", memberCount: 420 } } },
          ],
          pagination: { has_more_after: true, after_cursor: "g-page-2" },
        };
      },
      initialContext: { view: "directory" },
    });

    env.renderApp();

    const dir = await screen.findByTestId("directory-sidebar");
    // Filter pills exist
    expect(within(dir).getByTestId("directory-filter-all")).toBeInTheDocument();
    expect(within(dir).getByTestId("directory-filter-contacts")).toBeInTheDocument();
    expect(within(dir).getByTestId("directory-filter-groups")).toBeInTheDocument();
    expect(within(dir).getByTestId("directory-filter-bots")).toBeInTheDocument();

    // 0 online -> human contacts section says "联系人 (1)" NOT "其他联系人"
    const contactsSec = await within(dir).findByTestId("directory-section-other");
    expect(contactsSec).toHaveTextContent("联系人");
    expect(contactsSec).not.toHaveTextContent("其他联系人");
    expect(contactsSec).toHaveTextContent("Offline Alice");

    // Groups & Channels section is restored and clickable
    const groupsSec = await within(dir).findByTestId("directory-section-groups");
    expect(groupsSec).toHaveTextContent("Telegram Devs");

    // Collapsing groups section hides its items, clicking again expands
    const groupsHeaderBtn = within(groupsSec).getByRole("button", { name: /群组与频道/ });
    fireEvent.click(groupsHeaderBtn);
    expect(within(groupsSec).queryByTestId("directory-group--1009901")).toBeNull();
    fireEvent.click(groupsHeaderBtn);
    expect(within(groupsSec).getByTestId("directory-group--1009901")).toBeInTheDocument();

    // Load more contacts -> appends page 2 (eliminating 100-item truncation)
    const loadMoreContactsBtn = within(dir).getByTestId("directory-contacts-load-more");
    fireEvent.click(loadMoreContactsBtn);
    expect(await within(dir).findByText("Contact Page 2")).toBeInTheDocument();

    // Filter to Groups -> shows only groups, load more groups appends page 2, clicking group opens session
    fireEvent.click(within(dir).getByTestId("directory-filter-groups"));
    expect(within(dir).queryByTestId("directory-section-other")).toBeNull();
    expect(within(dir).queryByTestId("directory-section-bots")).toBeNull();
    const loadMoreGroupsBtn = within(dir).getByTestId("directory-groups-load-more");
    fireEvent.click(loadMoreGroupsBtn);
    expect(await within(dir).findByText("Channel Page 2")).toBeInTheDocument();

    fireEvent.click(within(dir).getByTestId("directory-group--1009901"));
    await waitFor(() => {
      expect(env.setRoute).toHaveBeenCalledWith({ sessionID: "-1009901" }, { replace: false });
    });
  });
});

describe("Wave B R1 Review Must-Fixes (M1-M8)", () => {
  it("M1: programmatic dock & scrollHeight compensation NEVER unlock Opus M1 or trigger session.mark_read (auto-selected & explicit main list)", async () => {
    // Part A: Auto-selected first session (no route sessionID), unread 100->505, dock to divider + older prepend compensation after >400ms
    {
      const bigUnreadGroup: Session = {
        id: "-100111",
        name: "Auto Unread Group",
        content: "Latest 505",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            unreadCount: 405,
            readInboxMaxID: 100,
            historySync: { state: "idle", syncedCount: 50, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const latestMsgs: Message[] = [
        { id: "504", sessionID: bigUnreadGroup.id, senderID: "2", senderName: "B", time: "2026-12-28T12:00:00Z", type: "text", content: "Latest 504" },
        { id: "505", sessionID: bigUnreadGroup.id, senderID: "2", senderName: "B", time: "2026-12-28T12:01:00Z", type: "text", content: "Latest 505" },
      ];
      const aroundMsgs: Message[] = Array.from({ length: 12 }, (_, idx) => {
        const id = String(99 + idx);
        return {
          id,
          sessionID: bigUnreadGroup.id,
          senderID: "2",
          senderName: "B",
          time: `2026-12-20T10:${String(idx).padStart(2, "0")}:00Z`,
          type: "text",
          content: `Msg ${id}`,
        };
      });
      const olderMsgs: Message[] = [
        { id: "90", sessionID: bigUnreadGroup.id, senderID: "1", senderName: "A", time: "2026-12-20T09:00:00Z", type: "text", content: "Older 90" },
      ];

      let resolveOlder: ((res: MessageContextResponse) => void) | null = null;
      const env = setupPolishEnv({
        sessions: [bigUnreadGroup],
        messagesBySession: { [bigUnreadGroup.id]: latestMsgs },
        messageContextImpl: async (args) => {
          if (args.direction === "around") {
            return {
              items: aroundMsgs,
              targetFound: true,
              hasOlder: true,
              hasNewer: true,
              oldestID: "99",
              newestID: "110",
              source: "remote_context",
            };
          }
          if (args.direction === "older") {
            return new Promise<MessageContextResponse>((resolve) => {
              resolveOlder = resolve;
            });
          }
          return { items: [], targetFound: false, hasOlder: false, hasNewer: false, source: "local" };
        },
      });

      const offsetSpy = vi
        .spyOn(HTMLElement.prototype, "offsetTop", "get")
        .mockImplementation(function (this: HTMLElement) {
          return this.getAttribute("data-testid") === "unread-divider" ? 200 : 0;
        });

      const rendered = env.renderApp();
      await screen.findByTestId("unread-divider");
      const stream = screen.getByTestId("message-scroll-view");
      expect(stream).toHaveAttribute("data-anchor-mode", "around");

      Object.defineProperty(stream, "clientHeight", { configurable: true, get: () => 500 });
      Object.defineProperty(stream, "scrollHeight", {
        configurable: true,
        get: () => (stream.querySelector('[data-message-id="90"]') ? 1700 : 1000),
      });
      vi.spyOn(stream, "getBoundingClientRect").mockReturnValue({
        top: 0,
        bottom: 500,
        left: 0,
        right: 800,
        width: 800,
        height: 500,
        x: 0,
        y: 0,
        toJSON: () => {},
      });
      for (const id of ["101", "102", "103", "104"]) {
        const row = stream.querySelector(`article[data-message-id="${id}"]`) as HTMLElement;
        vi.spyOn(row, "getBoundingClientRect").mockReturnValue({
          top: 100,
          bottom: 160,
          left: 0,
          right: 800,
          width: 800,
          height: 60,
          x: 0,
          y: 100,
          toJSON: () => {},
        });
      }

      // Atomic useLayoutEffect docked to 120; dispatch browser scroll corresponding to programmatic scrollTop=120
      await waitFor(() => {
        expect(stream.scrollTop).toBe(120);
      });
      fireEvent.scroll(stream);

      await waitFor(() => {
        expect(resolveOlder).not.toBeNull();
      });

      // Wait past the 400ms timer, then resolve older so scrollHeight increases by 700 when msg 90 mounts and compensates to 820
      await new Promise((r) => setTimeout(r, 450));
      await act(async () => {
        resolveOlder?.({
          items: olderMsgs,
          targetFound: true,
          hasOlder: false,
          hasNewer: true,
          oldestID: "90",
          newestID: "90",
          source: "remote_context",
        });
      });

      await waitFor(() => {
        expect(stream.scrollTop).toBe(820);
      });
      fireEvent.scroll(stream);
      await new Promise((r) => setTimeout(r, 450));

      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
      offsetSpy.mockRestore();
      rendered.unmount();
    }

    // Part B: Explicitly opened unread session in normal main list -> programmatic dock to 800 + scroll event -> ZERO mark_read
    {
      const mainUnread: Session = {
        id: "-100112",
        name: "Explicit Main Unread",
        content: "Msg 104",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            unreadCount: 4,
            readInboxMaxID: 100,
            historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const msgs: Message[] = [
        { id: "99", sessionID: mainUnread.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Read 99" },
        { id: "100", sessionID: mainUnread.id, senderID: "1", senderName: "A", time: "2026-12-28T10:01:00Z", type: "text", content: "Read 100" },
        { id: "101", sessionID: mainUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:02:00Z", type: "text", content: "Unread 101" },
        { id: "104", sessionID: mainUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:05:00Z", type: "text", content: "Unread 104" },
      ];
      const env = setupPolishEnv({
        sessions: [mainUnread],
        messagesBySession: { [mainUnread.id]: msgs },
        initialContext: { sessionID: mainUnread.id },
      });

      const offsetSpy = vi
        .spyOn(HTMLElement.prototype, "offsetTop", "get")
        .mockImplementation(function (this: HTMLElement) {
          return this.getAttribute("data-testid") === "unread-divider" ? 880 : 0;
        });

      const rendered = env.renderApp();
      await screen.findByTestId("unread-divider");
      const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
      Object.defineProperty(scrollEl, "clientHeight", { configurable: true, get: () => 500 });
      Object.defineProperty(scrollEl, "scrollHeight", { configurable: true, get: () => 1500 });
      vi.spyOn(scrollEl, "getBoundingClientRect").mockReturnValue({
        top: 0,
        bottom: 500,
        left: 0,
        right: 800,
        width: 800,
        height: 500,
        x: 0,
        y: 0,
        toJSON: () => {},
      });
      for (const id of ["101", "104"]) {
        const row = rendered.container.querySelector(`article[data-message-id="${id}"]`) as HTMLElement;
        vi.spyOn(row, "getBoundingClientRect").mockReturnValue({
          top: 100,
          bottom: 160,
          left: 0,
          right: 800,
          width: 800,
          height: 60,
          x: 0,
          y: 100,
          toJSON: () => {},
        });
      }

      await waitFor(() => {
        expect(scrollEl.scrollTop).toBe(800);
      });
      // Browser dispatches scroll right after programmatic dock to 800 — NO user input
      fireEvent.scroll(scrollEl);
      await new Promise((r) => setTimeout(r, 450));
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

      // Now simulate real user scroll -> marks visible read
      fireEvent.wheel(scrollEl, { deltaY: 120 });
      scrollEl.scrollTop = 950;
      fireEvent.scroll(scrollEl);
      await waitFor(
        () => {
          expect(env.call).toHaveBeenCalledWith("session.mark_read", {
            sessionID: mainUnread.id,
            maxMessageID: "104",
          });
        },
        { timeout: 2000 },
      );
      offsetSpy.mockRestore();
      rendered.unmount();
    }
  });

  it("M2: suppresses main-list auto mark_read while message.context(around) is pending, empty, or failed", async () => {
    const bigUnread: Session = {
      id: "-100222",
      name: "Pending Context Group",
      content: "Latest 505",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 405,
          readInboxMaxID: 100,
          historySync: { state: "idle", syncedCount: 50, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const latestMsgs: Message[] = [
      { id: "504", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T12:00:00Z", type: "text", content: "Latest 504" },
      { id: "505", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T12:01:00Z", type: "text", content: "Latest 505" },
    ];

    let resolveAround: ((res: MessageContextResponse) => void) | null = null;
    const env = setupPolishEnv({
      sessions: [bigUnread],
      messagesBySession: { [bigUnread.id]: latestMsgs },
      messageContextImpl: async () =>
        new Promise<MessageContextResponse>((resolve) => {
          resolveAround = resolve;
        }),
      initialContext: { sessionID: bigUnread.id },
    });

    env.renderApp();
    await waitFor(() => {
      expect(resolveAround).not.toBeNull();
    });

    // While around(101) is pending, unified stream stays in `around` loading state (no Latest 505 flash, 0 mark_read).
    const loadingStream = await screen.findByTestId("message-scroll-view");
    expect(loadingStream).toHaveAttribute("data-anchor-mode", "around");
    expect(within(loadingStream).queryByText("Latest 505")).toBeNull();
    env.messagesBySession[bigUnread.id] = [
      ...latestMsgs,
      { id: "506", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T12:02:00Z", type: "text", content: "Live 506" },
    ];
    env.emitEvent({ type: "message.created", data: { sessionID: bigUnread.id } });
    await new Promise((r) => setTimeout(r, 60));

    // MUST NOT have wiped unread up to 506!
    expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

    // If around returns empty [], unified stream falls back to latest (still unread-protected!) with Live 506!
    await act(async () => {
      resolveAround?.({ items: [], targetFound: false, hasOlder: false, hasNewer: false, source: "local" });
    });
    expect(await screen.findByText("Live 506")).toBeInTheDocument();
    env.messagesBySession[bigUnread.id] = [
      ...env.messagesBySession[bigUnread.id],
      { id: "507", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T12:03:00Z", type: "text", content: "Live 507" },
    ];
    env.emitEvent({ type: "message.created", data: { sessionID: bigUnread.id } });
    await screen.findByText("Live 507");
    expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

    // Explicit ↓ FAB click DOES mark 507 read!
    fireEvent.click(screen.getByTestId("scroll-to-bottom-fab"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("session.mark_read", {
        sessionID: bigUnread.id,
        maxMessageID: "507",
      });
    });
  });

  it("M3: protects forum topic unread while topic.list is pending and docks at topic readInboxMaxID once loaded", async () => {
    const forumSession: Session = {
      id: "-100333",
      name: "Forum Group",
      content: "Topic msg",
      payload: {
        telegram: {
          chatType: "supergroup",
          isForum: true,
          canPost: true,
          unreadCount: 4,
          readInboxMaxID: 100,
          historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const topicMsgs: Message[] = [
      { id: "102", sessionID: forumSession.id, subsessionID: "topic:10", senderID: "2", senderName: "Bob", time: "2026-12-28T10:02:00Z", type: "text", content: "Topic unread 102" },
      { id: "104", sessionID: forumSession.id, subsessionID: "topic:10", senderID: "2", senderName: "Bob", time: "2026-12-28T10:04:00Z", type: "text", content: "Topic unread 104" },
    ];

    let resolveTopics: ((res: { items: ForumTopic[] }) => void) | null = null;
    const env = setupPolishEnv({
      sessions: [forumSession],
      messagesByKey: { [`${forumSession.id}:topic:10`]: topicMsgs },
      topicsImpl: async () =>
        new Promise<{ items: ForumTopic[] }>((resolve) => {
          resolveTopics = resolve;
        }),
      initialContext: { sessionID: forumSession.id, params: { subsessionID: "topic:10" } },
    });

    env.renderApp();
    await screen.findByText("Topic unread 102");
    // While topicsQuery is pending, MUST NOT auto mark_read!
    expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

    // Resolve topic.list with backend-provided readInboxMaxID: 100 and unreadCount: 2
    await act(async () => {
      resolveTopics?.({
        items: [
          {
            subsessionID: "topic:10",
            anchorMessageID: "10",
            title: "Topic A",
            unreadCount: 2,
            readInboxMaxID: 100,
            replyCount: 2,
          },
        ],
      });
    });

    const divider = await screen.findByTestId("unread-divider");
    expect(divider.nextElementSibling?.getAttribute("data-message-id")).toBe("102");
    expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
    expect(await screen.findByTestId("scroll-to-bottom-fab")).toHaveTextContent("2");
  });

  it("M4: renders literal 'constructor', 'toString', and '__proto__' reply & pinned snippets verbatim without prototype crash", async () => {
    const groupSession: Session = {
      id: "-100444",
      name: "Proto Safety Group",
      content: "hi",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msgs: Message[] = [
      {
        id: "401",
        sessionID: groupSession.id,
        senderID: "1",
        senderName: "Alice",
        time: "2026-12-28T10:00:00Z",
        type: "text",
        content: "Replying to constructor",
        payload: {
          telegram: {
            reply: { messageID: "400", senderName: "Bob", snippet: "constructor" },
          },
        },
      },
      {
        id: "402",
        sessionID: groupSession.id,
        senderID: "1",
        senderName: "Alice",
        time: "2026-12-28T10:01:00Z",
        type: "text",
        content: "Replying to toString",
        payload: {
          telegram: {
            reply: { messageID: "399", senderName: "Bob", snippet: "toString" },
          },
        },
      },
      {
        id: "403",
        sessionID: groupSession.id,
        senderID: "1",
        senderName: "Alice",
        time: "2026-12-28T10:02:00Z",
        type: "text",
        content: "Replying to __proto__",
        payload: {
          telegram: {
            reply: { messageID: "398", senderName: "Bob", snippet: "__proto__" },
          },
        },
      },
    ];

    const env = setupPolishEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: msgs },
      pinnedMessagesImpl: async () => ({
        items: [{ messageID: "400", senderName: "Bob", snippet: "constructor" }],
        totalCount: 1,
      }),
      initialContext: { sessionID: groupSession.id },
    });

    const { container } = env.renderApp();
    await screen.findByText("Replying to constructor");
    expect(within(container.querySelector('article[data-message-id="401"]')!).getByTestId("quote-block")).toHaveTextContent("constructor");
    expect(within(container.querySelector('article[data-message-id="402"]')!).getByTestId("quote-block")).toHaveTextContent("toString");
    expect(within(container.querySelector('article[data-message-id="403"]')!).getByTestId("quote-block")).toHaveTextContent("__proto__");
    expect(await screen.findByTestId("pinned-bar-snippet")).toHaveTextContent("constructor");
  });

  it("M5: stale externalJumpRequest from session A does NOT suppress unread docking on session B", async () => {
    const sessA: Session = {
      id: "-100501",
      name: "Session A",
      content: "Hit 77",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const sessB: Session = {
      id: "-100502",
      name: "Session B",
      content: "Latest 505",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 405,
          readInboxMaxID: 100,
          historySync: { state: "idle", syncedCount: 50, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const hit77: Message = {
      id: "77",
      sessionID: sessA.id,
      senderID: "1",
      senderName: "Alice",
      time: "2026-12-28T09:00:00Z",
      type: "text",
      content: "Needle 77",
    };

    const env = setupPolishEnv({
      sessions: [sessA, sessB],
      messagesBySession: {
        [sessA.id]: [hit77],
        [sessB.id]: [
          { id: "504", sessionID: sessB.id, senderID: "2", senderName: "Bob", time: "2026-12-28T12:00:00Z", type: "text", content: "B 504" },
          { id: "505", sessionID: sessB.id, senderID: "2", senderName: "Bob", time: "2026-12-28T12:01:00Z", type: "text", content: "B 505" },
        ],
      },
      searchMessagesImpl: () => ({ groups: [{ items: [hit77] }] }),
      messageContextImpl: async (args) => {
        if (args.sessionID === sessB.id && args.messageID === "101") {
          return {
            items: [
              { id: "100", sessionID: sessB.id, senderID: "1", senderName: "A", time: "2026-12-20T10:00:00Z", type: "text", content: "B 100" },
              { id: "101", sessionID: sessB.id, senderID: "2", senderName: "B", time: "2026-12-20T10:01:00Z", type: "text", content: "B 101" },
            ],
            targetFound: true,
            hasOlder: true,
            hasNewer: true,
            oldestID: "100",
            newestID: "101",
            source: "remote_context",
          };
        }
        return { items: [], targetFound: false, hasOlder: false, hasNewer: false, source: "local" };
      },
      initialContext: { sessionID: sessA.id },
    });

    env.renderApp();
    await screen.findByText("Needle 77");

    // Global search and click hit 77 in session A (sets externalJumpRequest in App)
    const searchInput = screen.getByTestId("global-search-input");
    fireEvent.change(searchInput, { target: { value: "Needle" } });
    const searchResults = await screen.findByTestId("global-search-messages");
    const hitRow = await within(searchResults).findByRole("button");
    fireEvent.click(hitRow);

    // Now click Session B in sidebar
    const rowB = await screen.findByTestId(`session-item-${sessB.id}`);
    fireEvent.click(rowB);

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.context", {
        sessionID: sessB.id,
        messageID: "101",
        direction: "around",
        limit: 30,
      });
    });
    expect(await screen.findByTestId("scroll-to-bottom-fab")).toHaveTextContent("405");
  });

  it("M6: handles read_inbox event + updates caches on mark_read success so sidebar badge zeros and switching back has no stale divider or badge", async () => {
    const sessA: Session = {
      id: "-100601",
      name: "Session A",
      content: "Latest preview",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 4,
          readInboxMaxID: 100,
          historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const sessB: Session = {
      id: "-100602",
      name: "Session B",
      content: "B msg",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 0,
          readInboxMaxID: 10,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msgsA: Message[] = [
      { id: "100", sessionID: sessA.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Read 100" },
      { id: "101", sessionID: sessA.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Unread 101" },
      { id: "104", sessionID: sessA.id, senderID: "2", senderName: "B", time: "2026-12-28T10:04:00Z", type: "text", content: "Unread 104" },
    ];
    const msgsB: Message[] = [
      { id: "10", sessionID: sessB.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Hello B" },
    ];

    const env = setupPolishEnv({
      sessions: [sessA, sessB],
      messagesBySession: { [sessA.id]: msgsA, [sessB.id]: msgsB },
      initialContext: { sessionID: sessA.id },
    });

    // Render with App's default QueryClient (exact M6 condition!)
    env.renderApp(true);
    await screen.findByText("Unread 104");
    expect(screen.getByTestId("unread-divider")).toBeInTheDocument();
    expect(screen.getByTestId(`session-item-${sessA.id}`)).toHaveTextContent("4");

    // Click ↓ FAB -> marks 104 read
    fireEvent.click(screen.getByTestId("scroll-to-bottom-fab"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("session.mark_read", {
        sessionID: sessA.id,
        maxMessageID: "104",
      });
    });

    // Update backend responses to readInboxMaxID=104, unreadCount=0 and emit read_inbox event
    env.sessions[0] = {
      ...sessA,
      payload: {
        telegram: {
          ...sessA.payload!.telegram!,
          readInboxMaxID: 104,
          unreadCount: 0,
        },
      },
    };
    const sessionsGetsBefore = env.apiGet.mock.calls.filter(([p]) => p === "/sessions").length;
    env.emitEvent({
      type: "telegram.session_state.updated",
      data: {
        sessionID: sessA.id,
        changed: ["read_inbox"],
        readInboxMaxID: 104,
        unreadCount: 0,
      },
    });

    // SPEC §2.4 (MF-9): read_inbox patches caches in-place with ZERO GET /sessions storm and clears sidebar badge
    await new Promise((r) => setTimeout(r, 600));
    expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions").length).toBe(sessionsGetsBefore);
    expect(screen.getByTestId(`session-item-${sessA.id}`)).not.toHaveTextContent("4");

    // Switch to Session B and back to Session A -> NO stale unread divider or badge 4!
    fireEvent.click(screen.getByTestId(`session-item-${sessB.id}`));
    await screen.findByText("Hello B");
    fireEvent.click(screen.getByTestId(`session-item-${sessA.id}`));
    await screen.findByText("Unread 104");
    expect(screen.queryByTestId("unread-divider")).toBeNull();
    expect(screen.queryByTestId("scroll-to-bottom-unread-badge")).toBeNull();
  });

  it("M7: grouped album exposes data-max-msg-id so visible mark_read advances to max item (102) and unread-divider detects mid-album watermark", async () => {
    const albumSession: Session = {
      id: "-100701",
      name: "Album Unread Group",
      content: "Photo",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 2,
          readInboxMaxID: 100,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msgs: Message[] = [
      { id: "100", sessionID: albumSession.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Read 100" },
      {
        id: "101",
        sessionID: albumSession.id,
        senderID: "2",
        senderName: "B",
        time: "2026-12-28T10:01:00Z",
        type: "image",
        content: "",
        media: [{ type: "image", url: "media://p1.jpg", mimeType: "image/jpeg" }],
        payload: { telegram: { groupedId: "42" } },
      },
      {
        id: "102",
        sessionID: albumSession.id,
        senderID: "2",
        senderName: "B",
        time: "2026-12-28T10:01:00Z",
        type: "image",
        content: "",
        media: [{ type: "image", url: "media://p2.jpg", mimeType: "image/jpeg" }],
        payload: { telegram: { groupedId: "42" } },
      },
    ];

    const env = setupPolishEnv({
      sessions: [albumSession],
      messagesBySession: { [albumSession.id]: msgs },
      initialContext: { sessionID: albumSession.id },
    });

    const { container, unmount } = env.renderApp();
    await screen.findByText("Read 100");

    const albumRow = container.querySelector('article[data-message-id="101"]') as HTMLElement;
    expect(albumRow).not.toBeNull();
    expect(albumRow.getAttribute("data-max-msg-id")).toBe("102");

    const scrollEl = container.querySelector("mk-scroll-view") as HTMLElement;
    vi.spyOn(scrollEl, "getBoundingClientRect").mockReturnValue({
      top: 0,
      bottom: 500,
      left: 0,
      right: 800,
      width: 800,
      height: 500,
      x: 0,
      y: 0,
      toJSON: () => {},
    });
    vi.spyOn(albumRow, "getBoundingClientRect").mockReturnValue({
      top: 120,
      bottom: 320,
      left: 0,
      right: 800,
      width: 800,
      height: 200,
      x: 0,
      y: 120,
      toJSON: () => {},
    });

    // User scrolls to bottom so album [101, 102] is fully visible -> marks 102 read and clears ↓ FAB!
    fireEvent.wheel(scrollEl, { deltaY: 120 });
    scrollEl.scrollTop = 200;
    fireEvent.scroll(scrollEl);

    await waitFor(
      () => {
        expect(env.call).toHaveBeenCalledWith("session.mark_read", {
          sessionID: albumSession.id,
          maxMessageID: "102",
        });
      },
      { timeout: 2000 },
    );
    await waitFor(() => {
      expect(screen.queryByTestId("scroll-to-bottom-fab")).toBeNull();
    });
    unmount();

    // Mid-album watermark (readInboxMaxID=101 inside album [101, 102]) still renders unread-divider before album!
    const midAlbumSession: Session = {
      ...albumSession,
      payload: {
        telegram: {
          ...albumSession.payload!.telegram!,
          readInboxMaxID: 101,
          unreadCount: 1,
        },
      },
    };
    const env2 = setupPolishEnv({
      sessions: [midAlbumSession],
      messagesBySession: { [midAlbumSession.id]: msgs },
      initialContext: { sessionID: midAlbumSession.id },
    });
    env2.renderApp();
    const divider2 = await screen.findByTestId("unread-divider");
    expect(divider2.nextElementSibling?.getAttribute("data-message-id")).toBe("101");
  });

  it("M8: underfilled jumpWindow auto-paginates using backend scan cursors (30/69) on wheel/mount and stops on no-progress cursor", async () => {
    const groupSession: Session = {
      id: "-100801",
      name: "Sparse Context Group",
      content: "Main 900",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const mainMsgs: Message[] = [
      {
        id: "900",
        sessionID: groupSession.id,
        senderID: "2",
        senderName: "B",
        time: "2026-12-28T11:05:00Z",
        type: "text",
        content: "Main 900 replying to 50",
        replyTo: "50",
        payload: {
          telegram: { reply: { messageID: "50", senderName: "A", snippet: "Target 50" } },
        },
      },
    ];
    const msg50: Message = { id: "50", sessionID: groupSession.id, senderID: "1", senderName: "A", time: "2026-12-20T10:00:00Z", type: "text", content: "Target 50" };
    const msg75: Message = { id: "75", sessionID: groupSession.id, senderID: "1", senderName: "A", time: "2026-12-20T10:05:00Z", type: "text", content: "Newer 75" };

    const contextCalls: Array<Record<string, unknown>> = [];
    const env = setupPolishEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: mainMsgs },
      messageContextImpl: async (args) => {
        contextCalls.push(args);
        if (args.direction === "around") {
          return {
            items: [msg50],
            targetFound: true,
            hasOlder: true,
            hasNewer: true,
            oldestID: "30",
            newestID: "69",
            source: "remote_context",
          };
        }
        if (args.direction === "newer" && args.messageID === "69") {
          // Empty filtered page whose scan cursor advances to 89
          return {
            items: [],
            targetFound: false,
            hasOlder: true,
            hasNewer: true,
            oldestID: "70",
            newestID: "89",
            source: "remote_context",
          };
        }
        if (args.direction === "newer" && args.messageID === "89") {
          // Returns msg75 and stalls cursor (newestID stays 89 with hasNewer: true) -> no-progress guard MUST stop!
          return {
            items: [msg75],
            targetFound: false,
            hasOlder: true,
            hasNewer: true,
            oldestID: "75",
            newestID: "89",
            source: "remote_context",
          };
        }
        if (args.direction === "older" && args.messageID === "30") {
          // Stalled older cursor -> stops immediately without looping
          return {
            items: [],
            targetFound: false,
            hasOlder: true,
            hasNewer: true,
            oldestID: "30",
            newestID: "30",
            source: "remote_context",
          };
        }
        return { items: [], targetFound: false, hasOlder: false, hasNewer: false, source: "remote_context" };
      },
      initialContext: { sessionID: groupSession.id },
    });

    env.renderApp();
    await screen.findByText("Main 900 replying to 50");

    fireEvent.click(screen.getByTestId("quote-block"));
    const stream = await screen.findByTestId("message-scroll-view");
    await within(stream).findByText("Target 50");
    expect(stream).toHaveAttribute("data-anchor-mode", "around");

    // Simulate non-scrollable viewport: scrollHeight === clientHeight === 500
    Object.defineProperty(stream, "clientHeight", { configurable: true, get: () => 500 });
    Object.defineProperty(stream, "scrollHeight", { configurable: true, get: () => 500 });

    // Wheeling down on non-scrollable around view MUST trigger newer using scan cursor "69", then advance to "89", then stop on stall!
    fireEvent.wheel(stream, { deltaY: 120 });

    expect(await within(stream).findByText("Newer 75")).toBeInTheDocument();
    await waitFor(() => {
      expect(contextCalls).toEqual(
        expect.arrayContaining([
          expect.objectContaining({ direction: "newer", messageID: "69" }),
          expect.objectContaining({ direction: "newer", messageID: "89" }),
          expect.objectContaining({ direction: "older", messageID: "30" }),
        ]),
      );
    });
    // Ensure no-progress guard stopped looping (bounded total calls: 1 around + 2 newer + 1 older = 4)
    await new Promise((r) => setTimeout(r, 100));
    expect(contextCalls.length).toBe(4);
  });

  it("M1a: browser-clamped programmatic scrollTop (jumpWindow & main list) does NOT mark read until real user scroll", async () => {
    const installClampedScrollTop = (el: HTMLElement, maxScrollTop: number) => {
      let current = 0;
      Object.defineProperty(el, "scrollTop", {
        configurable: true,
        get: () => current,
        set: (value: number) => {
          const n = Number(value);
          current = Number.isFinite(n) ? Math.max(0, Math.min(n, maxScrollTop)) : 0;
        },
      });
    };

    // Part A: jumpWindow target 827 clamped to 674.5 by real browser subpixel limit -> zero mark_read -> downward wheel+scroll marks 104 once
    {
      const rafQueue: FrameRequestCallback[] = [];
      const rafSpy = vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
        rafQueue.push(cb);
        return rafQueue.length;
      });
      const offsetSpy = vi
        .spyOn(HTMLElement.prototype, "offsetTop", "get")
        .mockImplementation(function (this: HTMLElement) {
          return this.getAttribute("data-testid") === "unread-divider" ? 907 : 0;
        });

      const unreadSess: Session = {
        id: "-1009900001001",
        name: "Clamped JumpWindow Group",
        content: "Msg 104",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            unreadCount: 4,
            readInboxMaxID: 100,
            historySync: { state: "complete", syncedCount: 30, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const mainMsgs: Message[] = [101, 102, 103, 104].map((n) => ({
        id: String(n),
        sessionID: unreadSess.id,
        senderID: "2",
        senderName: "Bob",
        time: `2026-12-28T10:${String(n - 100).padStart(2, "0")}:00Z`,
        type: "text",
        content: `Unread ${n}`,
      }));
      const ctxMsgs: Message[] = Array.from({ length: 19 }, (_, idx) => {
        const id = 86 + idx;
        return {
          id: String(id),
          sessionID: unreadSess.id,
          senderID: id > 100 ? "2" : "1",
          senderName: id > 100 ? "Bob" : "Alice",
          time: `2026-12-28T09:${String(idx).padStart(2, "0")}:00Z`,
          type: "text",
          content: id > 100 ? `Unread ${id}` : `Read ${id}`,
        };
      });

      let resolveAround: ((res: MessageContextResponse) => void) | null = null;
      const env = setupPolishEnv({
        sessions: [unreadSess],
        messagesBySession: { [unreadSess.id]: mainMsgs },
        initialContext: { sessionID: unreadSess.id },
        messageContextImpl: async () =>
          new Promise<MessageContextResponse>((resolve) => {
            resolveAround = resolve;
          }),
      });

      try {
        const rendered = env.renderApp();
        await waitFor(() => expect(resolveAround).not.toBeNull());
        const stream = screen.getByTestId("message-scroll-view");
        expect(stream).toHaveAttribute("data-anchor-mode", "around");

        Object.defineProperty(stream, "clientHeight", { configurable: true, get: () => 500 });
        Object.defineProperty(stream, "scrollHeight", { configurable: true, get: () => 1175 });
        installClampedScrollTop(stream, 674.5);
        vi.spyOn(stream, "getBoundingClientRect").mockReturnValue({
          top: 0,
          bottom: 500,
          left: 0,
          right: 800,
          width: 800,
          height: 500,
          x: 0,
          y: 0,
          toJSON: () => {},
        });

        await act(async () => {
          resolveAround?.({
            items: ctxMsgs,
            targetFound: true,
            hasOlder: false,
            hasNewer: false,
            oldestID: "86",
            newestID: "104",
            source: "local",
          });
        });

        const divider = await within(stream).findByTestId("unread-divider");
        vi.spyOn(divider, "getBoundingClientRect").mockImplementation(() => ({
          top: 907 - stream.scrollTop,
          bottom: 935 - stream.scrollTop,
          left: 0,
          right: 800,
          width: 800,
          height: 28,
          x: 0,
          y: 907 - stream.scrollTop,
          toJSON: () => {},
        }));
        for (const id of ["101", "102", "103", "104"]) {
          const row = stream.querySelector(`article[data-message-id="${id}"]`) as HTMLElement;
          vi.spyOn(row, "getBoundingClientRect").mockReturnValue({
            top: 260,
            bottom: 320,
            left: 0,
            right: 800,
            width: 800,
            height: 60,
            x: 0,
            y: 260,
            toJSON: () => {},
          });
        }

        // Atomic useLayoutEffect docking -> target 827 clamps to 674.5
        expect(stream.scrollTop).toBe(674.5);

        // Native browser scroll fires with zero user input
        fireEvent.scroll(stream);
        await new Promise((r) => setTimeout(r, 520));
        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

        // Real user downward wheel + scroll -> marks 104 read ONCE
        fireEvent.wheel(stream, { deltaY: 120 });
        fireEvent.scroll(stream);
        await waitFor(
          () => {
            expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toEqual([
              [
                "session.mark_read",
                {
                  sessionID: unreadSess.id,
                  maxMessageID: "104",
                },
              ],
            ]);
          },
          { timeout: 2000 },
        );
        rendered.unmount();
      } finally {
        rafSpy.mockRestore();
        offsetSpy.mockRestore();
      }
    }

    // Part B: Main list target 980 clamped to 800 -> zero mark_read -> downward wheel+scroll marks 104 once
    {
      const rafQueue: FrameRequestCallback[] = [];
      const rafSpy = vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
        rafQueue.push(cb);
        return rafQueue.length;
      });
      const offsetSpy = vi
        .spyOn(HTMLElement.prototype, "offsetTop", "get")
        .mockImplementation(function (this: HTMLElement) {
          return this.getAttribute("data-testid") === "unread-divider" ? 1060 : 0;
        });

      const mainSess: Session = {
        id: "-1009900001002",
        name: "Clamped Main List Group",
        content: "Msg 104",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            unreadCount: 4,
            readInboxMaxID: 100,
            historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const msgs: Message[] = [
        { id: "99", sessionID: mainSess.id, senderID: "1", senderName: "Alice", time: "2026-12-28T10:00:00Z", type: "text", content: "Read 99" },
        { id: "100", sessionID: mainSess.id, senderID: "1", senderName: "Alice", time: "2026-12-28T10:01:00Z", type: "text", content: "Read 100" },
        { id: "101", sessionID: mainSess.id, senderID: "2", senderName: "Bob", time: "2026-12-28T10:02:00Z", type: "text", content: "Unread 101" },
        { id: "104", sessionID: mainSess.id, senderID: "2", senderName: "Bob", time: "2026-12-28T10:05:00Z", type: "text", content: "Unread 104" },
      ];

      const env = setupPolishEnv({
        sessions: [mainSess],
        messagesBySession: { [mainSess.id]: msgs },
        initialContext: { sessionID: mainSess.id },
      });

      try {
        const rendered = env.renderApp();
        const divider = await screen.findByTestId("unread-divider");
        const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;

        Object.defineProperty(scrollEl, "clientHeight", { configurable: true, get: () => 500 });
        Object.defineProperty(scrollEl, "scrollHeight", { configurable: true, get: () => 1300 });
        installClampedScrollTop(scrollEl, 800);

        vi.spyOn(scrollEl, "getBoundingClientRect").mockReturnValue({
          top: 0,
          bottom: 500,
          left: 0,
          right: 800,
          width: 800,
          height: 500,
          x: 0,
          y: 0,
          toJSON: () => {},
        });
        vi.spyOn(divider, "getBoundingClientRect").mockImplementation(() => ({
          top: 1060 - scrollEl.scrollTop,
          bottom: 1088 - scrollEl.scrollTop,
          left: 0,
          right: 800,
          width: 800,
          height: 28,
          x: 0,
          y: 1060 - scrollEl.scrollTop,
          toJSON: () => {},
        }));
        for (const id of ["101", "104"]) {
          const row = rendered.container.querySelector(`article[data-message-id="${id}"]`) as HTMLElement;
          vi.spyOn(row, "getBoundingClientRect").mockReturnValue({
            top: 300,
            bottom: 360,
            left: 0,
            right: 800,
            width: 800,
            height: 60,
            x: 0,
            y: 300,
            toJSON: () => {},
          });
        }

        // Flush rAF docking -> target 980 clamps to 800
        await act(async () => {
          while (rafQueue.length > 0) {
            const fn = rafQueue.shift();
            fn?.(performance.now());
          }
        });
        expect(scrollEl.scrollTop).toBe(800);

        // Native browser scroll fires with zero user input
        fireEvent.scroll(scrollEl);
        await new Promise((r) => setTimeout(r, 520));
        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

        // Real user downward wheel + scroll -> marks 104 read ONCE
        fireEvent.wheel(scrollEl, { deltaY: 120 });
        fireEvent.scroll(scrollEl);
        await waitFor(
          () => {
            expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toEqual([
              [
                "session.mark_read",
                {
                  sessionID: mainSess.id,
                  maxMessageID: "104",
                },
              ],
            ]);
          },
          { timeout: 2000 },
        );
        rendered.unmount();
      } finally {
        rafSpy.mockRestore();
        offsetSpy.mockRestore();
      }
    }
  });

  it("M1b: docks <mk-scroll-view> via scrollToKey('unread-divider', { align: 'start' }) so host ResizeObserver #holdPosition preserves divider anchor", async () => {
    const rafQueue: FrameRequestCallback[] = [];
    const rafSpy = vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      rafQueue.push(cb);
      return rafQueue.length;
    });
    const offsetSpy = vi
      .spyOn(HTMLElement.prototype, "offsetTop", "get")
      .mockImplementation(function (this: HTMLElement) {
        return this.getAttribute("data-testid") === "unread-divider" ? 2084 : 0;
      });

    const hostSession: Session = {
      id: "-1009900001003",
      name: "Host ScrollView Anchor Group",
      content: "Unread 115",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 15,
          readInboxMaxID: 100,
          historySync: { state: "complete", syncedCount: 50, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msgs: Message[] = Array.from({ length: 50 }, (_, idx) => {
      const id = 66 + idx;
      return {
        id: String(id),
        sessionID: hostSession.id,
        senderID: id > 100 ? "2" : "1",
        senderName: id > 100 ? "Bob" : "Alice",
        time: `2026-12-28T10:${String(idx).padStart(2, "0")}:00Z`,
        type: "text",
        content: id > 100 ? `Unread ${id}` : `Read ${id}`,
      };
    });

    const env = setupPolishEnv({
      sessions: [hostSession],
      messagesBySession: { [hostSession.id]: msgs },
      initialContext: { sessionID: hostSession.id },
    });

    try {
      const rendered = env.renderApp();
      const divider = await screen.findByTestId("unread-divider");
      const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement & {
        scrollToKey?: (key: string, opts?: { align?: "start" | "center" | "end"; highlight?: boolean }) => boolean;
      };

      // Simulate real MkScrollViewElementImpl anchor + ResizeObserver #holdPosition() behavior:
      // Initial anchor is recorded on first row ("66") at topOffset=40.
      // Direct scrollTop writes without scrollToKey leave anchor="66", so #holdPosition() snaps back to 0!
      let internalTop = 0;
      let shiftAboveDivider = 0;
      let anchor: { key: string; topOffset: number } = { key: "66", topOffset: 40 };

      const getContentHeight = () => 2983 + shiftAboveDivider;
      const getRowDocTop = (key: string): number => {
        if (key === "unread-divider") return 2084 + shiftAboveDivider;
        const num = Number(key);
        if (num <= 100) return 40 + (num - 66) * 58;
        return 2112 + shiftAboveDivider + (num - 101) * 58;
      };

      Object.defineProperty(scrollEl, "clientHeight", { configurable: true, get: () => 500 });
      Object.defineProperty(scrollEl, "scrollHeight", { configurable: true, get: getContentHeight });
      Object.defineProperty(scrollEl, "scrollTop", {
        configurable: true,
        get: () => internalTop,
        set: (value: number) => {
          const maxTop = Math.max(0, getContentHeight() - 500);
          internalTop = Math.max(0, Math.min(Number(value) || 0, maxTop));
        },
      });

      vi.spyOn(scrollEl, "getBoundingClientRect").mockReturnValue({
        top: 0,
        bottom: 500,
        left: 0,
        right: 800,
        width: 800,
        height: 500,
        x: 0,
        y: 0,
        toJSON: () => {},
      });
      vi.spyOn(divider, "getBoundingClientRect").mockImplementation(() => ({
        top: getRowDocTop("unread-divider") - internalTop,
        bottom: getRowDocTop("unread-divider") + 28 - internalTop,
        left: 0,
        right: 800,
        width: 800,
        height: 28,
        x: 0,
        y: getRowDocTop("unread-divider") - internalTop,
        toJSON: () => {},
      }));
      for (const m of msgs) {
        const row = rendered.container.querySelector(`article[data-message-id="${m.id}"]`) as HTMLElement;
        if (!row) continue;
        vi.spyOn(row, "getBoundingClientRect").mockImplementation(() => ({
          top: getRowDocTop(m.id) - internalTop,
          bottom: getRowDocTop(m.id) + 58 - internalTop,
          left: 0,
          right: 800,
          width: 800,
          height: 58,
          x: 0,
          y: getRowDocTop(m.id) - internalTop,
          toJSON: () => {},
        }));
      }

      const scrollToKeySpy = vi.fn((key: string, opts?: { align?: "start" | "center" | "end" }) => {
        const row = scrollEl.querySelector<HTMLElement>(`[data-mk-key="${key}"]`);
        if (!row) return false;
        const rowTop = internalTop + (row.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top);
        const align = opts?.align ?? "center";
        const offset = align === "start" ? 0 : 236;
        const raw = Math.max(0, rowTop - offset);
        const maxTop = Math.max(0, getContentHeight() - 500);
        const target = Math.min(raw, maxTop);
        internalTop = target;
        anchor = { key, topOffset: rowTop - target };
        return true;
      });
      scrollEl.scrollToKey = scrollToKeySpy;

      const simulateHostResizeHoldPosition = () => {
        const row = scrollEl.querySelector<HTMLElement>(`[data-mk-key="${anchor.key}"]`);
        if (!row) return;
        const delta = row.getBoundingClientRect().top - scrollEl.getBoundingClientRect().top - anchor.topOffset;
        if (Math.abs(delta) >= 1) {
          const maxTop = Math.max(0, getContentHeight() - 500);
          internalTop = Math.max(0, Math.min(internalTop + delta, maxTop));
          fireEvent.scroll(scrollEl);
        }
      };

      // Flush rAF docking -> MUST call scrollToKey("unread-divider", { align: "start" })
      await act(async () => {
        while (rafQueue.length > 0) {
          const fn = rafQueue.shift();
          fn?.(performance.now());
        }
      });

      expect(scrollToKeySpy).toHaveBeenCalledWith("unread-divider", { align: "start" });
      expect(scrollEl.scrollTop).toBe(2084);
      fireEvent.scroll(scrollEl);

      // Host ResizeObserver fires right after mount -> anchor is unread-divider so scrollTop MUST stay 2084 (NOT snap back to 0)!
      simulateHostResizeHoldPosition();
      expect(scrollEl.scrollTop).toBe(2084);

      // Image/font above divider expands by +120px -> host #holdPosition() adjusts scrollTop to 2204, keeping divider pinned at viewport top 0 -> STILL zero mark_read!
      shiftAboveDivider = 120;
      simulateHostResizeHoldPosition();
      expect(scrollEl.scrollTop).toBe(2204);
      expect(divider.getBoundingClientRect().top).toBe(0);

      await new Promise((r) => setTimeout(r, 520));
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

      // Now real user scrolls down to bottom -> marks latest unread (115) read!
      fireEvent.wheel(scrollEl, { deltaY: 120 });
      scrollEl.scrollTop = getContentHeight() - 500;
      fireEvent.scroll(scrollEl);
      await waitFor(
        () => {
          expect(env.call).toHaveBeenCalledWith("session.mark_read", {
            sessionID: hostSession.id,
            maxMessageID: "115",
          });
        },
        { timeout: 2000 },
      );
      rendered.unmount();
    } finally {
      rafSpy.mockRestore();
      offsetSpy.mockRestore();
    }
  });

  it("R3 M1a: auto-selected first session docked at bottom marks read on the VERY FIRST downward wheel (jumpWindow & main list)", async () => {
    // Part 1: Auto-selected first session opening into jumpWindow docked & clamped at bottom (674)
    const unreadSession: Session = {
      id: "-1009900001001",
      name: "AutoSelect Jump Bottom",
      content: "Latest 104",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          memberCount: 20,
          readInboxMaxID: 100,
          unreadCount: 4,
          historySync: { state: "complete", syncedCount: 20, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const mainLatestMsgs: Message[] = [101, 102, 103, 104].map((id) => ({
      id: String(id),
      sessionID: unreadSession.id,
      senderID: "2",
      senderName: "Bob",
      time: `2026-12-28T10:${String(id - 80).padStart(2, "0")}:00Z`,
      type: "text",
      content: `Latest ${id}`,
    }));
    const aroundMsgs: Message[] = Array.from({ length: 19 }, (_, idx) => {
      const id = 86 + idx;
      return {
        id: String(id),
        sessionID: unreadSession.id,
        senderID: "2",
        senderName: "Bob",
        time: `2026-12-28T10:${String(idx).padStart(2, "0")}:00Z`,
        type: "text",
        content: `Msg ${id}`,
      };
    });

    const envJump = setupPolishEnv({
      initialContext: {}, // omit sessionID so App auto-selects first session (allowAutoMarkRead starts false!)
      sessions: [unreadSession],
      messagesBySession: { [unreadSession.id]: mainLatestMsgs },
      messageContextImpl: async () => ({
        items: aroundMsgs,
        targetFound: true,
        source: "local",
        hasOlder: false,
        hasNewer: false,
        oldestID: "86",
        newestID: "104",
      }),
    });

    const rafQueue: FrameRequestCallback[] = [];
    const rafSpy = vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      rafQueue.push(cb);
      return rafQueue.length;
    });
    const offsetSpy = vi.spyOn(HTMLElement.prototype, "offsetTop", "get").mockImplementation(function (
      this: HTMLElement,
    ) {
      if (this.getAttribute("data-testid") === "unread-divider") return 907;
      const mid = Number(this.getAttribute("data-message-id") ?? "0");
      if (mid >= 86 && mid <= 104) return 10 + (mid - 86) * 60;
      return 0;
    });

    try {
      const rendered = envJump.renderApp();
      let clampedTop = 0;
      await waitFor(() => {
        const el = screen.getByTestId("message-scroll-view");
        expect(el).toHaveAttribute("data-anchor-mode", "around");
      });
      const stream = screen.getByTestId("message-scroll-view");
      await within(stream).findByTestId("unread-divider");

      clampedTop = Math.min(stream.scrollTop || 674, 674);
      Object.defineProperty(stream, "clientHeight", { configurable: true, value: 500 });
      Object.defineProperty(stream, "scrollHeight", { configurable: true, value: 1174 });
      Object.defineProperty(stream, "scrollTop", {
        configurable: true,
        get: () => clampedTop,
        set: (value: number) => {
          clampedTop = Math.max(0, Math.min(Number(value) || 0, 674));
        },
      });
      expect(stream.scrollTop).toBe(674);
      fireEvent.scroll(stream);

      // Zero user input -> zero mark_read
      await new Promise((r) => setTimeout(r, 520));
      expect(envJump.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

      // Single first wheel(deltaY=120) on auto-selected around view docked at bottom -> MUST mark 104 on FIRST wheel!
      fireEvent.wheel(stream, { deltaY: 120 });
      await waitFor(
        () => {
          expect(envJump.call).toHaveBeenCalledWith("session.mark_read", {
            sessionID: unreadSession.id,
            maxMessageID: "104",
          });
        },
        { timeout: 1500 },
      );
      expect(envJump.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(1);
      rendered.unmount();
    } finally {
      rafSpy.mockRestore();
      offsetSpy.mockRestore();
    }

    // Part 2: Auto-selected first session in main list docked & clamped at bottom (2483)
    const mainSession: Session = {
      id: "-1009900001002",
      name: "AutoSelect Main Bottom",
      content: "Main 104",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          memberCount: 20,
          readInboxMaxID: 100,
          unreadCount: 4,
          historySync: { state: "complete", syncedCount: 50, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const fullMainMsgs: Message[] = Array.from({ length: 50 }, (_, idx) => {
      const id = 55 + idx;
      return {
        id: String(id),
        sessionID: mainSession.id,
        senderID: "3",
        senderName: "Carol",
        time: `2026-12-28T10:${String(idx).padStart(2, "0")}:00Z`,
        type: "text",
        content: `Main ${id}`,
      };
    });

    const envMain = setupPolishEnv({
      initialContext: {}, // omit sessionID so App auto-selects first session
      sessions: [mainSession],
      messagesBySession: { [mainSession.id]: fullMainMsgs },
    });

    const rafQueue2: FrameRequestCallback[] = [];
    const rafSpy2 = vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      rafQueue2.push(cb);
      return rafQueue2.length;
    });
    const offsetSpy2 = vi.spyOn(HTMLElement.prototype, "offsetTop", "get").mockImplementation(function (
      this: HTMLElement,
    ) {
      if (this.getAttribute("data-testid") === "unread-divider") return 2715;
      const mid = Number(this.getAttribute("data-message-id") ?? "0");
      if (mid >= 55 && mid <= 104) return (mid - 55) * 58;
      return 0;
    });

    try {
      const rendered = envMain.renderApp();
      await screen.findByTestId("unread-divider");
      const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
      expect(scrollEl).toBeTruthy();

      let mainTop = 0;
      Object.defineProperty(scrollEl, "clientHeight", { configurable: true, value: 500 });
      Object.defineProperty(scrollEl, "scrollHeight", { configurable: true, value: 2983 });
      Object.defineProperty(scrollEl, "scrollTop", {
        configurable: true,
        get: () => mainTop,
        set: (value: number) => {
          mainTop = Math.max(0, Math.min(Number(value) || 0, 2483));
        },
      });

      await act(async () => {
        while (rafQueue2.length > 0) {
          const fn = rafQueue2.shift();
          fn?.(performance.now());
        }
      });
      expect(scrollEl.scrollTop).toBe(2483);
      fireEvent.scroll(scrollEl);

      // Zero user input -> zero mark_read
      await new Promise((r) => setTimeout(r, 520));
      expect(envMain.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

      // Single first wheel(deltaY=120) on auto-selected main list docked at bottom -> MUST mark 104 on FIRST wheel!
      fireEvent.wheel(scrollEl, { deltaY: 120 });
      await waitFor(
        () => {
          expect(envMain.call).toHaveBeenCalledWith("session.mark_read", {
            sessionID: mainSession.id,
            maxMessageID: "104",
          });
        },
        { timeout: 1500 },
      );
      expect(envMain.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(1);
      rendered.unmount();
    } finally {
      rafSpy2.mockRestore();
      offsetSpy2.mockRestore();
    }
  });

  it("Final Gate M2: deep-linking into an unread forum topic ignores host stick-to-bottom scroll before rAF dock, keeps unread divider, and marks read on first real user wheel", async () => {
    const forumSession: Session = {
      id: "-1009900003001",
      name: "Synthetic Forum",
      content: "Latest 160",
      payload: {
        telegram: {
          chatType: "supergroup",
          isForum: true,
          canPost: true,
          unreadCount: 40,
          readInboxMaxID: 120,
          historySync: { state: "complete", syncedCount: 60, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const topicMsgs: Message[] = Array.from({ length: 45 }, (_, idx) => {
      const id = 116 + idx;
      return {
        id: String(id),
        sessionID: forumSession.id,
        subsessionID: "topic:10",
        senderID: id > 120 ? "2002" : "2001",
        senderName: id > 120 ? "Bob" : "Alice",
        time: `2026-12-28T10:${String(idx).padStart(2, "0")}:00Z`,
        type: "text",
        content: id > 120 ? `Topic unread ${id}` : `Topic read ${id}`,
      };
    });

    let resolveTopics: ((res: { items: ForumTopic[] }) => void) | null = null;
    const env = setupPolishEnv({
      sessions: [forumSession],
      messagesByKey: { [`${forumSession.id}:topic:10`]: topicMsgs },
      topicsImpl: async () =>
        new Promise<{ items: ForumTopic[] }>((resolve) => {
          resolveTopics = resolve;
        }),
      initialContext: {
        sessionID: forumSession.id,
        params: { subsessionID: "topic:10" },
      },
    });

    const rafQueue: FrameRequestCallback[] = [];
    const rafSpy = vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
      rafQueue.push(cb);
      return rafQueue.length;
    });
    const offsetSpy = vi.spyOn(HTMLElement.prototype, "offsetTop", "get").mockImplementation(function (
      this: HTMLElement,
    ) {
      if (this.getAttribute("data-testid") === "unread-divider") return 483;
      const mid = Number(this.getAttribute("data-message-id") ?? "0");
      if (mid >= 116 && mid <= 160) return (mid - 116) * 32;
      return 0;
    });

    try {
      const rendered = env.renderApp();
      await screen.findByText("Topic unread 160");
      const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
      expect(scrollEl).toBeTruthy();

      let currentTop = 945;
      Object.defineProperty(scrollEl, "clientHeight", { configurable: true, get: () => 500 });
      Object.defineProperty(scrollEl, "scrollHeight", { configurable: true, get: () => 1505 });
      Object.defineProperty(scrollEl, "scrollTop", {
        configurable: true,
        get: () => currentTop,
        set: (value: number) => {
          currentTop = Math.max(0, Math.min(Number(value) || 0, 1005));
        },
      });
      vi.spyOn(scrollEl, "getBoundingClientRect").mockReturnValue({
        top: 0,
        bottom: 500,
        left: 0,
        right: 800,
        width: 800,
        height: 500,
        x: 0,
        y: 0,
        toJSON: () => {},
      });
      for (const m of topicMsgs) {
        const row = rendered.container.querySelector(`article[data-message-id="${m.id}"]`) as HTMLElement;
        if (!row) continue;
        const docTop = (Number(m.id) - 116) * 32;
        vi.spyOn(row, "getBoundingClientRect").mockImplementation(() => ({
          top: docTop - currentTop,
          bottom: docTop + 30 - currentTop,
          left: 0,
          right: 800,
          width: 800,
          height: 30,
          x: 0,
          y: docTop - currentTop,
          toJSON: () => {},
        }));
      }

      // 1. Resolve topic.list AFTER messages have loaded -> inserts unread-divider before 121.
      await act(async () => {
        resolveTopics?.({
          items: [
            {
              subsessionID: "topic:10",
              anchorMessageID: "10",
              title: "Synthetic Topic",
              unreadCount: 40,
              readInboxMaxID: 120,
              replyCount: 45,
            },
          ],
        });
      });

      const divider = await screen.findByTestId("unread-divider");
      expect(divider.nextElementSibling?.getAttribute("data-message-id")).toBe("121");

      // 2. Host <mk-scroll-view> stick-to-bottom layout scroll fires BEFORE rAF docking runs (zero user gestures).
      scrollEl.scrollTop = 1005;
      fireEvent.scroll(scrollEl);

      // 3. rAF docking then docks to unread-divider (403) and fires programmatic scroll.
      await act(async () => {
        while (rafQueue.length > 0) {
          const fn = rafQueue.shift();
          fn?.(performance.now());
        }
      });
      expect(scrollEl.scrollTop).toBe(403);
      fireEvent.scroll(scrollEl);

      // Wait >500ms -> ZERO session.mark_read calls and unread-divider MUST remain visible!
      await new Promise((r) => setTimeout(r, 550));
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
      expect(screen.getByTestId("unread-divider")).toBeInTheDocument();

      // 4. Real user wheel + scroll -> marks visible topic messages read ONCE!
      fireEvent.wheel(scrollEl, { deltaY: 120 });
      scrollEl.scrollTop = 520;
      fireEvent.scroll(scrollEl);
      await waitFor(
        () => {
          const markCalls = env.call.mock.calls.filter(([n]) => n === "session.mark_read");
          expect(markCalls).toHaveLength(1);
          expect(markCalls[0]).toEqual([
            "session.mark_read",
            {
              sessionID: forumSession.id,
              subsessionID: "topic:10",
              maxMessageID: expect.any(String),
            },
          ]);
        },
        { timeout: 1500 },
      );
      rendered.unmount();
    } finally {
      rafSpy.mockRestore();
      offsetSpy.mockRestore();
    }
  });
});
