import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import type {
  Channel,
  ForumTopic,
  Message,
  MessageContextResponse,
  OnlineCountResponse,
  PeerProfile,
  Session,
} from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");

interface PerfEnvOptions {
  sessions: Session[];
  directSessions?: Record<string, Session>;
  topicsBySession?: Record<string, ForumTopic[]>;
  messagesBySession?: Record<string, Message[]>;
  messagesByScope?: Record<string, Message[]>;
  sessionGetImpl?: (sessionID: string) => Promise<MorningChannelApiGetResult<Session>>;
  messagesGetImpl?: (sessionID: string, subsessionID?: string) => Promise<{ items: Message[] }>;
  messageContextImpl?: (args: Record<string, unknown>) => Promise<MessageContextResponse>;
  onlineCountImpl?: (args: Record<string, unknown>) => Promise<OnlineCountResponse>;
  peerProfileImpl?: (args: Record<string, unknown>) => Promise<PeerProfile>;
  sharedCountsImpl?: (args: Record<string, unknown>) => Promise<{ counts: Record<string, { count: number }>; scope: string }>;
  sharedMediaImpl?: (args: Record<string, unknown>) => Promise<{ items: Message[]; hasMore: boolean; scope: string }>;
  initialContext?: Partial<MorningViewContext>;
}

function setupPerfEnv(opts: PerfEnvOptions) {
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
  const directSessions = { ...(opts.directSessions ?? {}) };
  const topicsBySession = { ...(opts.topicsBySession ?? {}) };
  const messagesBySession = { ...(opts.messagesBySession ?? {}) };
  const messagesByScope = { ...(opts.messagesByScope ?? {}) };

  const apiGet = vi.fn(
    async (
      reqPath: string,
      options?: MorningChannelApiGetOptions,
    ): Promise<MorningChannelApiGetResult<unknown>> => {
      if (reqPath === "") return { data: baseChannel };
      if (reqPath === "/sessions") return { data: { items: sessions.map((s) => ({ ...s })) } };
      if (reqPath === "/sessions/{sessionID}") {
        const sid = options?.path?.sessionID ?? "";
        if (opts.sessionGetImpl) {
          return await opts.sessionGetImpl(sid);
        }
        const found = sessions.find((s) => s.id === sid) ?? directSessions[sid];
        if (!found) throw Object.assign(new Error("Not found"), { status: 404 });
        return { data: { ...found } };
      }
      if (reqPath === "/sessions/{sessionID}/messages") {
        const sid = options?.path?.sessionID ?? "";
        const subID =
          typeof options?.query?.subsessionID === "string" ? options.query.subsessionID : undefined;
        if (opts.messagesGetImpl) {
          return { data: await opts.messagesGetImpl(sid, subID) };
        }
        const scoped = subID ? messagesByScope[`${sid}:${subID}`] : undefined;
        return { data: { items: [...(scoped ?? messagesBySession[sid] ?? [])] } };
      }
      if (reqPath === "/contacts" || reqPath === "/groups") return { data: { items: [] } };
      if (reqPath === "/messages/search") return { data: { groups: [{ items: [] }] } };
      return { data: {} };
    },
  );

  const call = vi.fn(async (name: string, args?: Record<string, unknown>) => {
    const a = args ?? {};
    if (name === "folder.list") return { items: [] };
    if (name === "topic.list") {
      const sid = String(a.sessionID ?? "");
      return { items: [...(topicsBySession[sid] ?? [])] };
    }
    if (name === "session.mark_read") {
      const maxID = Number(a.maxMessageID ?? 0);
      return {
        ok: true,
        ...(maxID > 0 ? { readInboxMaxID: maxID } : {}),
        unreadCount: 0,
      };
    }
    if (name === "peer.presence") return { items: {} };
    if (name === "peer.boosts") return { level: 0, currentLevelBoosts: 0, boosts: 0, nextLevelBoosts: 0 };
    if (name === "peer.common_groups") return { groups: [], hasMore: false };
    if (name === "group.members") return { members: [], totalCount: 0, hasMore: false };
    if (name === "message.pinned") return { items: [], totalCount: 0 };
    if (name === "peer.online_count") {
      if (opts.onlineCountImpl) return opts.onlineCountImpl(a);
      return { onlineCount: 42 };
    }
    if (name === "peer.profile") {
      if (opts.peerProfileImpl) return opts.peerProfileImpl(a);
      return {
        peerID: String(a.peerID ?? ""),
        peerKind: "group",
        title: "Synthetic Peer",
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
    return {};
  });

  const setHeader = vi.fn(async () => undefined);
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
    api: { get: apiGet, post: vi.fn(async () => ({ data: { messages: [] } })) },
    call,
    openExternal: vi.fn(async () => undefined),
    openPage: vi.fn(async () => undefined),
    askAssistant: vi.fn(async () => undefined),
    insertDraft: vi.fn(async () => undefined),
    invokeAction: vi.fn(async () => undefined),
    files: {
      url: (ref: string) =>
        ref.startsWith("http") ? ref : `/api/v1/files/${ref.replace(/^media:\/\//, "")}`,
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
      setSubnavOpen: vi.fn(async () => undefined),
      setHeight: vi.fn(async () => undefined),
      openPage: vi.fn(async () => undefined),
      copyText: vi.fn(async () => undefined),
      toast: vi.fn(async () => undefined),
      onDraftInsert: vi.fn(() => () => {}),
      onAction(fn: (ev: MorningViewActionEvent) => void) {
        actionListeners.add(fn);
        return () => actionListeners.delete(fn);
      },
    },
    toast: {
      show: vi.fn(async () => undefined),
      info: vi.fn(async () => undefined),
      success: vi.fn(async () => undefined),
      error: vi.fn(async () => undefined),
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

  const renderApp = () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 } },
    });
    return render(<App queryClient={qc} />);
  };

  const emitAction = (ev: MorningViewActionEvent) => {
    act(() => {
      actionListeners.forEach((fn) => fn(ev));
    });
  };

  const emitContext = (patch: Partial<MorningViewContext>) => {
    currentContext = {
      ...currentContext,
      ...patch,
    };
    act(() => {
      contextListeners.forEach((fn) => fn(currentContext));
    });
  };

  return {
    apiGet,
    call,
    renderApp,
    emitAction,
    emitContext,
  };
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe("v2 perf, official FAB & auto-read polish", () => {
  it("Item 1: uses preload='none' on regular videos and SharedMediaPane tiles while preserving preload='metadata' on autoplay GIFs & video stickers", async () => {
    const groupSession: Session = {
      id: "-1009901001",
      name: "Synthetic Media Group",
      content: "clip",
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
        id: "101",
        sessionID: groupSession.id,
        senderID: "2001",
        senderName: "Alice",
        time: "2026-12-28T10:00:00Z",
        type: "sticker",
        content: "",
        media: [{ type: "sticker", url: "media://synth_sticker.webm", mimeType: "video/webm", name: "sticker.webm" }],
      },
      {
        id: "102",
        sessionID: groupSession.id,
        senderID: "2002",
        senderName: "Bob",
        time: "2026-12-28T10:01:00Z",
        type: "video",
        content: "",
        media: [{ type: "video", url: "media://synth_anim.mp4", mimeType: "video/mp4" }],
        payload: { telegram: { isAnimation: true } },
      },
      {
        id: "103",
        sessionID: groupSession.id,
        senderID: "2003",
        senderName: "Carol",
        time: "2026-12-28T10:02:00Z",
        type: "video",
        content: "",
        media: [
          {
            type: "video",
            url: "media://synth_clip.mp4",
            mimeType: "video/mp4",
            thumbnail: "media://synth_clip_poster.jpg",
            durationMs: 45000,
          },
        ],
      },
    ];

    const sharedMediaVideo: Message = {
      id: "201",
      sessionID: groupSession.id,
      senderID: "2003",
      senderName: "Carol",
      time: "2026-12-28T10:03:00Z",
      type: "video",
      content: "",
      media: [{ type: "video", url: "media://shared_clip.mp4", mimeType: "video/mp4", durationMs: 12000 }],
    };
    const sharedGifVideo: Message = {
      id: "202",
      sessionID: groupSession.id,
      senderID: "2002",
      senderName: "Bob",
      time: "2026-12-28T10:04:00Z",
      type: "video",
      content: "",
      media: [{ type: "video", url: "media://shared_gif.mp4", mimeType: "video/mp4" }],
      payload: { telegram: { isAnimation: true } },
    };

    const env = setupPerfEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: msgs },
      peerProfileImpl: async () => ({
        peerID: groupSession.id,
        peerKind: "supergroup",
        title: "Synthetic Media Group",
        muted: false,
      }),
      sharedCountsImpl: async () => ({
        counts: { media: { count: 1 }, gifs: { count: 1 } },
        scope: "upstream",
      }),
      sharedMediaImpl: async (args) => {
        if (args.kind === "gifs") {
          return { items: [sharedGifVideo], hasMore: false, scope: "upstream" };
        }
        return { items: [sharedMediaVideo], hasMore: false, scope: "upstream" };
      },
      initialContext: { sessionID: groupSession.id },
    });

    const { container } = env.renderApp();
    await screen.findByText("Carol");

    // Chat stream: video sticker & autoplay GIF keep preload="metadata"; regular video renders static <img> poster with ZERO <video> nodes (SPEC §3.2 S-8)
    const vidSticker = container.querySelector('article[data-message-id="101"] video') as HTMLVideoElement;
    const vidGif = container.querySelector('article[data-message-id="102"] video') as HTMLVideoElement;
    const rowRegular = container.querySelector('article[data-message-id="103"]') as HTMLElement;
    expect(vidSticker.getAttribute("preload")).toBe("metadata");
    expect(vidGif.getAttribute("preload")).toBe("metadata");
    expect(rowRegular.querySelectorAll("video")).toHaveLength(0);
    const regularPosterImg = rowRegular.querySelector("img") as HTMLImageElement;
    expect(regularPosterImg).not.toBeNull();
    expect(regularPosterImg.getAttribute("src")).toBe("/api/v1/files/synth_clip_poster.jpg");

    // Inspector SharedMediaPane: media video & gifs video render static fallback cards with ZERO <video> nodes (SPEC §3.2 S-8)
    env.emitAction({ kind: "action", id: "info" });
    const drawer = await screen.findByTestId("detail-drawer");
    const mediaTab = await within(drawer).findByTestId("inspector-tab-media");
    fireEvent.click(mediaTab);
    const mediaTile = await within(drawer).findByTestId("shared-item-201");
    expect(mediaTile.querySelectorAll("video")).toHaveLength(0);
    expect(within(mediaTile).getByTestId("shared-video-fallback-card")).toBeInTheDocument();

    const gifsTab = await within(drawer).findByTestId("inspector-tab-gifs");
    fireEvent.click(gifsTab);
    const gifTile = await within(drawer).findByTestId("shared-item-202");
    expect(gifTile.querySelectorAll("video")).toHaveLength(0);
    expect(within(gifTile).getByTestId("shared-video-fallback-card")).toBeInTheDocument();
  });

  it("Item 2 & Item 3 (Rule A): renders Telegram-native circular FAB with top-center overlapping badge, enforces 80px threshold, hides FAB at bottom for short unread chats and shows FAB when docked away from bottom", async () => {
    // Part A: Read chat 80px threshold boundary
    {
      const readSession: Session = {
        id: "-1009902001",
        name: "Threshold Chat",
        content: "Hi",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            unreadCount: 0,
            historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const env = setupPerfEnv({
        sessions: [readSession],
        messagesBySession: {
          [readSession.id]: [
            { id: "10", sessionID: readSession.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Hello" },
          ],
        },
        initialContext: { sessionID: readSession.id },
      });

      const rendered = env.renderApp();
      await screen.findByText("Hello");
      const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
      Object.defineProperty(scrollEl, "scrollHeight", { configurable: true, get: () => 2000 });
      Object.defineProperty(scrollEl, "clientHeight", { configurable: true, get: () => 500 });

      // dist = 2000 - 1420 - 500 = 80 -> hidden
      scrollEl.scrollTop = 1420;
      fireEvent.scroll(scrollEl);
      expect(screen.queryByTestId("scroll-to-bottom-fab")).toBeNull();

      // dist = 2000 - 1419 - 500 = 81 -> visible & circular
      scrollEl.scrollTop = 1419;
      fireEvent.scroll(scrollEl);
      const fab = await screen.findByTestId("scroll-to-bottom-fab");
      expect(fab.className).toContain("relative");
      expect(fab.className).toContain("h-9");
      expect(fab.className).toContain("w-9");
      expect(fab.className).toContain("rounded-full");
      expect(fab.className).not.toContain("gap-1");
      rendered.unmount();
    }

    // Part B: Long unread chat docked away from bottom (offsetTop=200 of scrollHeight=3000) -> circular FAB + top-center overlapping badge
    {
      const rafQueue: FrameRequestCallback[] = [];
      const rafSpy = vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
        rafQueue.push(cb);
        return rafQueue.length;
      });
      const offsetSpy = vi
        .spyOn(HTMLElement.prototype, "offsetTop", "get")
        .mockImplementation(function (this: HTMLElement) {
          return this.getAttribute("data-testid") === "unread-divider" ? 200 : 0;
        });

      const longUnread: Session = {
        id: "-1009902002",
        name: "Long Unread Chat",
        content: "Unread 130",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            unreadCount: 30,
            readInboxMaxID: 100,
            historySync: { state: "complete", syncedCount: 40, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const msgs: Message[] = [
        { id: "100", sessionID: longUnread.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Read 100" },
        { id: "101", sessionID: longUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Unread 101" },
        { id: "130", sessionID: longUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:30:00Z", type: "text", content: "Unread 130" },
      ];
      const env = setupPerfEnv({
        sessions: [longUnread],
        messagesBySession: { [longUnread.id]: msgs },
        initialContext: { sessionID: longUnread.id },
      });

      try {
        const rendered = env.renderApp();
        await screen.findByTestId("unread-divider");
        const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
        let top = 0;
        Object.defineProperty(scrollEl, "scrollHeight", { configurable: true, get: () => 3000 });
        Object.defineProperty(scrollEl, "clientHeight", { configurable: true, get: () => 500 });
        Object.defineProperty(scrollEl, "scrollTop", {
          configurable: true,
          get: () => top,
          set: (v: number) => {
            top = Math.max(0, Math.min(Number(v) || 0, 2500));
          },
        });

        await act(async () => {
          while (rafQueue.length > 0) rafQueue.shift()?.(performance.now());
        });

        const fab = await screen.findByTestId("scroll-to-bottom-fab");
        expect(fab.className).toContain("h-9");
        expect(fab.className).toContain("w-9");
        const badge = within(fab).getByTestId("scroll-to-bottom-unread-badge");
        expect(badge).toHaveTextContent("30");
        expect(badge.className).toContain("absolute");
        expect(badge.className).toContain("-top-2");
        expect(badge.className).toContain("left-1/2");
        expect(badge.className).toContain("-translate-x-1/2");
        expect(badge.className).toContain("pointer-events-none");
        rendered.unmount();
      } finally {
        rafSpy.mockRestore();
        offsetSpy.mockRestore();
      }
    }

    // Part C: Short unread chat docked at bottom (dist <= 80) -> NO redundant ↓ FAB!
    {
      const rafQueue: FrameRequestCallback[] = [];
      const rafSpy = vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
        rafQueue.push(cb);
        return rafQueue.length;
      });
      const offsetSpy = vi
        .spyOn(HTMLElement.prototype, "offsetTop", "get")
        .mockImplementation(function (this: HTMLElement) {
          return this.getAttribute("data-testid") === "unread-divider" ? 500 : 0;
        });

      const shortUnread: Session = {
        id: "-1009902003",
        name: "Short Unread Chat",
        content: "Unread 102",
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
        { id: "100", sessionID: shortUnread.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Read 100" },
        { id: "101", sessionID: shortUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Unread 101" },
        { id: "102", sessionID: shortUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:02:00Z", type: "text", content: "Unread 102" },
      ];
      const env = setupPerfEnv({
        sessions: [shortUnread],
        messagesBySession: { [shortUnread.id]: msgs },
        initialContext: { sessionID: shortUnread.id },
      });

      try {
        const rendered = env.renderApp();
        await screen.findByTestId("unread-divider");
        const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
        let top = 0;
        Object.defineProperty(scrollEl, "scrollHeight", { configurable: true, get: () => 600 });
        Object.defineProperty(scrollEl, "clientHeight", { configurable: true, get: () => 500 });
        Object.defineProperty(scrollEl, "scrollTop", {
          configurable: true,
          get: () => top,
          set: (v: number) => {
            top = Math.max(0, Math.min(Number(v) || 0, 100));
          },
        });

        await act(async () => {
          while (rafQueue.length > 0) rafQueue.shift()?.(performance.now());
        });

        expect(scrollEl.scrollTop).toBe(100);
        expect(screen.queryByTestId("scroll-to-bottom-fab")).toBeNull();
        // Deeplink entry at bottom must STILL preserve Final Gate M2: zero auto mark_read without user gesture!
        await new Promise((r) => setTimeout(r, 500));
        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
        rendered.unmount();
      } finally {
        rafSpy.mockRestore();
        offsetSpy.mockRestore();
      }
    }
  });

  it("Item 3 (Rule B): explicit sidebar click auto-reads when all unread messages fit at bottom, while auto-select and long unread chats stay protected", async () => {
    const sessA: Session = {
      id: "-1009903001",
      name: "Starting Chat",
      content: "Start",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 2, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const sessShortUnread: Session = {
      id: "-1009903002",
      name: "Short Clicked Unread",
      content: "Latest note",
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
    const sessLongUnread: Session = {
      id: "-1009903003",
      name: "Long Clicked Unread",
      content: "Unread 225",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 25,
          readInboxMaxID: 200,
          historySync: { state: "complete", syncedCount: 30, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    const msgsA: Message[] = [
      { id: "1", sessionID: sessA.id, senderID: "1", senderName: "A", time: "2026-12-28T09:00:00Z", type: "text", content: "Start msg" },
    ];
    const msgsShort: Message[] = [
      { id: "100", sessionID: sessShortUnread.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Short read 100" },
      { id: "101", sessionID: sessShortUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Short unread 101" },
      { id: "102", sessionID: sessShortUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:02:00Z", type: "text", content: "Short unread 102" },
    ];
    const msgsLong: Message[] = [
      { id: "200", sessionID: sessLongUnread.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Long read 200" },
      { id: "201", sessionID: sessLongUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Long unread 201" },
      { id: "225", sessionID: sessLongUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:25:00Z", type: "text", content: "Long unread 225" },
    ];

    // Part 1: Auto-selected first session at bottom -> ZERO mark_read (Opus M1)
    {
      const offsetSpy = vi
        .spyOn(HTMLElement.prototype, "offsetTop", "get")
        .mockImplementation(function (this: HTMLElement) {
          return this.getAttribute("data-testid") === "unread-divider" ? 450 : 0;
        });
      const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(600);
      const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(500);

      const env = setupPerfEnv({
        sessions: [sessShortUnread],
        messagesBySession: { [sessShortUnread.id]: msgsShort },
        initialContext: {},
      });

      try {
        const rendered = env.renderApp();
        await screen.findByText("Short unread 102");
        await new Promise((r) => setTimeout(r, 550));
        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
        expect(screen.queryByTestId("scroll-to-bottom-fab")).toBeNull();
        rendered.unmount();
      } finally {
        offsetSpy.mockRestore();
        shSpy.mockRestore();
        chSpy.mockRestore();
      }
    }

    // Part 2: Explicit click into short unread chat (at bottom) -> auto-marks 102 read after ~400ms & clears sidebar badge;
    // then explicit click into long unread chat (away from bottom) -> shows FAB with badge & ZERO mark_read!
    {
      let mockScrollHeight = 600;
      let mockDividerOffset = 450;
      const offsetSpy = vi
        .spyOn(HTMLElement.prototype, "offsetTop", "get")
        .mockImplementation(function (this: HTMLElement) {
          return this.getAttribute("data-testid") === "unread-divider" ? mockDividerOffset : 0;
        });
      const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockImplementation(() => mockScrollHeight);
      const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(500);

      const env = setupPerfEnv({
        sessions: [sessA, sessShortUnread, sessLongUnread],
        messagesBySession: {
          [sessA.id]: msgsA,
          [sessShortUnread.id]: msgsShort,
          [sessLongUnread.id]: msgsLong,
        },
        initialContext: { sessionID: sessA.id },
      });

      try {
        const rendered = env.renderApp();
        await screen.findByText("Start msg");

        // Explicitly click short unread chat
        fireEvent.click(screen.getByTestId(`session-item-${sessShortUnread.id}`));
        await screen.findByText("Short unread 102");

        await waitFor(
          () => {
            expect(env.call).toHaveBeenCalledWith("session.mark_read", {
              sessionID: sessShortUnread.id,
              maxMessageID: "102",
            });
          },
          { timeout: 1500 },
        );
        expect(screen.queryByTestId("scroll-to-bottom-fab")).toBeNull();
        expect(screen.getByTestId(`session-item-${sessShortUnread.id}`)).not.toHaveTextContent("2");

        // Now explicitly click long unread chat (docked far from bottom: offsetTop=200 out of scrollHeight=3000)
        mockScrollHeight = 3000;
        mockDividerOffset = 200;
        fireEvent.click(screen.getByTestId(`session-item-${sessLongUnread.id}`));
        await screen.findByText("Long unread 225");

        const fab = await screen.findByTestId("scroll-to-bottom-fab");
        expect(within(fab).getByTestId("scroll-to-bottom-unread-badge")).toHaveTextContent("25");
        await new Promise((r) => setTimeout(r, 550));
        expect(
          env.call.mock.calls.filter(
            ([n, a]) => n === "session.mark_read" && (a as { sessionID?: string })?.sessionID === sessLongUnread.id,
          ),
        ).toHaveLength(0);
        rendered.unmount();
      } finally {
        offsetSpy.mockRestore();
        shSpy.mockRestore();
        chSpy.mockRestore();
      }
    }
  });

  it("Item 4: fires Case-B message.context(around) immediately in parallel with GET /messages when initialUnreadCount >= 50 without duplicating", async () => {
    const bigUnread: Session = {
      id: "-1009904001",
      name: "Parallel Case B Group",
      content: "Latest 900",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 65,
          readInboxMaxID: 100,
          historySync: { state: "idle", syncedCount: 50, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const smallUnread: Session = {
      id: "-1009904002",
      name: "Small Unread Group",
      content: "Latest 110",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 10,
          readInboxMaxID: 100,
          historySync: { state: "complete", syncedCount: 20, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    // Part A: unreadCount = 65 -> fires message.context BEFORE GET /messages resolves, and never fires twice!
    {
      let resolveMessages: ((v: { items: Message[] }) => void) | null = null;
      const env = setupPerfEnv({
        sessions: [bigUnread],
        messagesGetImpl: () =>
          new Promise<{ items: Message[] }>((resolve) => {
            resolveMessages = resolve;
          }),
        messageContextImpl: async (args) => ({
          items: [
            { id: "100", sessionID: bigUnread.id, senderID: "1", senderName: "A", time: "2026-12-20T10:00:00Z", type: "text", content: "Read 100" },
            { id: "101", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-20T10:01:00Z", type: "text", content: `Parallel unread ${args.messageID}` },
          ],
          targetFound: true,
          hasOlder: true,
          hasNewer: true,
          oldestID: "100",
          newestID: "101",
          source: "remote_context",
        }),
        initialContext: { sessionID: bigUnread.id },
      });

      const rendered = env.renderApp();

      // Single unified list starts directly in `around` mode when initialUnreadCount >= 50 without waiting for GET /messages!
      await waitFor(() => {
        expect(env.call).toHaveBeenCalledWith("message.context", {
          sessionID: bigUnread.id,
          messageID: "101",
          direction: "around",
          limit: 30,
        });
      });
      const stream = await screen.findByTestId("message-scroll-view");
      expect(await within(stream).findByText("Parallel unread 101")).toBeInTheDocument();
      expect(stream).toHaveAttribute("data-anchor-mode", "around");
      expect(resolveMessages).toBeNull();

      await new Promise((r) => setTimeout(r, 80));
      const ctxCalls = env.call.mock.calls.filter(([n]) => n === "message.context");
      expect(ctxCalls).toHaveLength(1);
      rendered.unmount();
    }

    // Part B: unreadCount = 10 (< 50) -> does NOT eagerly fire message.context while GET /messages is pending
    {
      let resolveMessages: ((v: { items: Message[] }) => void) | null = null;
      const env = setupPerfEnv({
        sessions: [smallUnread],
        messagesGetImpl: () =>
          new Promise<{ items: Message[] }>((resolve) => {
            resolveMessages = resolve;
          }),
        initialContext: { sessionID: smallUnread.id },
      });

      const rendered = env.renderApp();
      await waitFor(() => {
        expect(resolveMessages).not.toBeNull();
      });
      await new Promise((r) => setTimeout(r, 80));
      expect(env.call.mock.calls.filter(([n]) => n === "message.context")).toHaveLength(0);
      rendered.unmount();
    }
  });

  it("Item 5: never calls peer.online_count for basic groups (chatType === 'group') in ConversationView or InspectorPanel", async () => {
    const basicGroup: Session = {
      id: "-9905001",
      name: "Basic Legacy Group",
      content: "Hi group",
      payload: {
        telegram: {
          chatType: "group",
          membership: "joined",
          memberCount: 15,
          canPost: true,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const env = setupPerfEnv({
      sessions: [basicGroup],
      messagesBySession: {
        [basicGroup.id]: [
          { id: "10", sessionID: basicGroup.id, senderID: "1", senderName: "Alice", time: "2026-12-28T10:00:00Z", type: "text", content: "Hi group" },
        ],
      },
      peerProfileImpl: async () => ({
        peerID: basicGroup.id,
        peerKind: "group",
        title: "Basic Legacy Group",
        memberCount: 15,
        muted: false,
      }),
      initialContext: { sessionID: basicGroup.id },
    });

    env.renderApp();
    await screen.findByText("Hi group");

    // Open InspectorPanel as well
    env.emitAction({ kind: "action", id: "info" });
    await screen.findByTestId("detail-drawer");
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.profile", expect.objectContaining({ peerID: basicGroup.id }));
    });
    expect(env.call).not.toHaveBeenCalledWith("peer.online_count", expect.anything());
  });

  it("Item 6: deduplicates initial GET /sessions/{sessionID} between App direct route fetch and ConversationView via shared session-detail query key", async () => {
    const directSession: Session = {
      id: "-1009906001",
      name: "Direct Route Session",
      content: "Direct hi",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 2, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    const env = setupPerfEnv({
      sessions: [], // Not in initial session list -> App must fetch directSessionQuery
      directSessions: { [directSession.id]: directSession },
      messagesBySession: {
        [directSession.id]: [
          { id: "50", sessionID: directSession.id, senderID: "1", senderName: "Alice", time: "2026-12-28T10:00:00Z", type: "text", content: "Direct hi" },
        ],
      },
      initialContext: { sessionID: directSession.id },
    });

    env.renderApp();
    await screen.findByText("Direct hi");
    await new Promise((r) => setTimeout(r, 80));

    const detailGets = env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}");
    expect(detailGets).toHaveLength(1);
  });

  it("Review M1a: clears explicit click authorization when host onContext switches away so returning via host deeplink produces ZERO session.mark_read", async () => {
    const otherSession: Session = {
      id: "-1009911001",
      name: "Other Chat",
      content: "Other msg",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 2, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const forumSession: Session = {
      id: "-1009911002",
      name: "Synthetic Forum",
      content: "Topic msg",
      payload: {
        telegram: {
          chatType: "supergroup",
          isForum: true,
          canPost: true,
          unreadCount: 2,
          readInboxMaxID: 100,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const topic10: ForumTopic = {
      subsessionID: "topic:10",
      anchorMessageID: "10",
      title: "Short Unread Topic",
      unreadCount: 2,
      readInboxMaxID: 100,
    };

    const offsetSpy = vi
      .spyOn(HTMLElement.prototype, "offsetTop", "get")
      .mockImplementation(function (this: HTMLElement) {
        return this.getAttribute("data-testid") === "unread-divider" ? 450 : 0;
      });
    const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(600);
    const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(500);

    const env = setupPerfEnv({
      sessions: [otherSession, forumSession],
      topicsBySession: { [forumSession.id]: [topic10] },
      messagesBySession: {
        [otherSession.id]: [
          { id: "1", sessionID: otherSession.id, senderID: "1", senderName: "A", time: "2026-12-28T09:00:00Z", type: "text", content: "Other msg" },
        ],
        [forumSession.id]: [
          { id: "100", sessionID: forumSession.id, senderID: "1", senderName: "A", time: "2026-12-28T09:00:00Z", type: "text", content: "Forum read 100" },
          { id: "101", sessionID: forumSession.id, senderID: "2", senderName: "B", time: "2026-12-28T09:01:00Z", type: "text", content: "Forum unread 101" },
        ],
      },
      messagesByScope: {
        [`${forumSession.id}:topic:10`]: [
          { id: "100", sessionID: forumSession.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Topic read 100" },
          { id: "101", sessionID: forumSession.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Topic unread 101" },
          { id: "102", sessionID: forumSession.id, senderID: "2", senderName: "B", time: "2026-12-28T10:02:00Z", type: "text", content: "Topic unread 102" },
        ],
      },
      initialContext: { sessionID: otherSession.id },
    });

    try {
      const rendered = env.renderApp();
      await screen.findByText("Other msg");

      // Click forum -> click topic:10
      fireEvent.click(screen.getByTestId(`session-item-${forumSession.id}`));
      const topicRow = await screen.findByText("Short Unread Topic");
      fireEvent.click(topicRow);
      await screen.findByTestId("unread-divider");

      // Within 400ms, host onContext navigates away to otherSession
      await new Promise((r) => setTimeout(r, 120));
      env.emitContext({ sessionID: otherSession.id, params: undefined, messageID: undefined });
      await screen.findByText("Other msg");

      // Wait >500ms while away -> ZERO mark_read
      await new Promise((r) => setTimeout(r, 550));
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

      // Host onContext returns to topic:10 (NOT a user click!) -> MUST remain ZERO mark_read
      env.emitContext({
        sessionID: forumSession.id,
        params: { subsessionID: "topic:10" },
        messageID: undefined,
      });
      await screen.findByTestId("unread-divider");
      await new Promise((r) => setTimeout(r, 550));
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
      rendered.unmount();
    } finally {
      offsetSpy.mockRestore();
      shSpy.mockRestore();
      chSpy.mockRestore();
    }
  });

  it("Review R2 M1: host onContext changing ONLY messageID within the same topic or group revokes click authorization (ZERO mark_read), while clicking the row again clears messageID and marks read", async () => {
    const otherSession: Session = {
      id: "-1009911501",
      name: "Other Base Chat",
      content: "Base msg",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 2, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const forumSession: Session = {
      id: "-1009911502",
      name: "Synthetic Forum R2",
      content: "Topic msg",
      payload: {
        telegram: {
          chatType: "supergroup",
          isForum: true,
          canPost: true,
          unreadCount: 2,
          readInboxMaxID: 100,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const shortGroup: Session = {
      id: "-1009911503",
      name: "Short Group R2",
      content: "Group msg 102",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 2,
          readInboxMaxID: 100,
          historySync: { state: "complete", syncedCount: 4, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const topic10: ForumTopic = {
      subsessionID: "topic:10",
      anchorMessageID: "10",
      title: "Short Topic R2",
      unreadCount: 2,
      readInboxMaxID: 100,
    };

    const offsetSpy = vi
      .spyOn(HTMLElement.prototype, "offsetTop", "get")
      .mockImplementation(function (this: HTMLElement) {
        return this.getAttribute("data-testid") === "unread-divider" ? 200 : 0;
      });
    const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(400);
    const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(500);

    const env = setupPerfEnv({
      sessions: [otherSession, forumSession, shortGroup],
      topicsBySession: { [forumSession.id]: [topic10] },
      messagesBySession: {
        [otherSession.id]: [
          { id: "1", sessionID: otherSession.id, senderID: "1", senderName: "A", time: "2026-12-28T09:00:00Z", type: "text", content: "Base msg" },
        ],
        [forumSession.id]: [
          { id: "99", sessionID: forumSession.id, senderID: "1", senderName: "A", time: "2026-12-28T09:00:00Z", type: "text", content: "Forum 99" },
        ],
        [shortGroup.id]: [
          { id: "99", sessionID: shortGroup.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Group 99" },
          { id: "100", sessionID: shortGroup.id, senderID: "1", senderName: "A", time: "2026-12-28T10:01:00Z", type: "text", content: "Group 100" },
          { id: "101", sessionID: shortGroup.id, senderID: "2", senderName: "B", time: "2026-12-28T10:02:00Z", type: "text", content: "Group 101" },
          { id: "102", sessionID: shortGroup.id, senderID: "2", senderName: "B", time: "2026-12-28T10:03:00Z", type: "text", content: "Group 102" },
        ],
      },
      messagesByScope: {
        [`${forumSession.id}:topic:10`]: [
          { id: "99", sessionID: forumSession.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Topic 99" },
          { id: "100", sessionID: forumSession.id, senderID: "1", senderName: "A", time: "2026-12-28T10:01:00Z", type: "text", content: "Topic 100" },
          { id: "101", sessionID: forumSession.id, senderID: "2", senderName: "B", time: "2026-12-28T10:02:00Z", type: "text", content: "Topic 101" },
          { id: "102", sessionID: forumSession.id, senderID: "2", senderName: "B", time: "2026-12-28T10:03:00Z", type: "text", content: "Topic 102" },
        ],
      },
      initialContext: { sessionID: otherSession.id },
    });

    try {
      const rendered = env.renderApp();
      await screen.findByText("Base msg");

      // 1) Click forum -> click topic:10; within 400ms host changes ONLY messageID -> "99"
      fireEvent.click(screen.getByTestId(`session-item-${forumSession.id}`));
      fireEvent.click(await screen.findByText("Short Topic R2"));
      await screen.findByTestId("unread-divider");

      await new Promise((r) => setTimeout(r, 100));
      env.emitContext({
        sessionID: forumSession.id,
        params: { subsessionID: "topic:10" },
        messageID: "99",
      });

      await new Promise((r) => setTimeout(r, 600));
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

      // 2) Return to chat list and run same check on regular short group: click -> within 400ms host changes ONLY messageID -> "99"
      fireEvent.click(screen.getByTestId("back-to-chats-btn"));
      fireEvent.click(await screen.findByTestId(`session-item-${shortGroup.id}`));
      await screen.findByText("Group 102");
      await new Promise((r) => setTimeout(r, 100));
      env.emitContext({
        sessionID: shortGroup.id,
        params: undefined,
        messageID: "99",
      });

      await new Promise((r) => setTimeout(r, 600));
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

      // 3) Explicitly clicking the SAME group row clears messageID ("99" -> "") and marks read once
      fireEvent.click(screen.getByTestId(`session-item-${shortGroup.id}`));
      await waitFor(
        () => {
          expect(env.call).toHaveBeenCalledWith("session.mark_read", {
            sessionID: shortGroup.id,
            maxMessageID: "102",
          });
        },
        { timeout: 1500 },
      );
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(1);
      rendered.unmount();
    } finally {
      offsetSpy.mockRestore();
      shSpy.mockRestore();
      chSpy.mockRestore();
    }
  });

  it("Review M1b: clicking an already auto-selected or deep-linked short unread row triggers visible-at-bottom auto-read once while preserving divider", async () => {
    const shortUnread: Session = {
      id: "-1009912001",
      name: "Same Row Unread",
      content: "Unread 102",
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
      { id: "100", sessionID: shortUnread.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Read 100" },
      { id: "101", sessionID: shortUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Unread 101" },
      { id: "102", sessionID: shortUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:02:00Z", type: "text", content: "Unread 102" },
    ];

    for (const mode of ["auto", "deeplink"] as const) {
      const offsetSpy = vi
        .spyOn(HTMLElement.prototype, "offsetTop", "get")
        .mockImplementation(function (this: HTMLElement) {
          return this.getAttribute("data-testid") === "unread-divider" ? 450 : 0;
        });
      const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(600);
      const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(500);

      const env = setupPerfEnv({
        sessions: [shortUnread],
        messagesBySession: { [shortUnread.id]: msgs },
        initialContext: mode === "auto" ? {} : { sessionID: shortUnread.id },
      });

      try {
        const rendered = env.renderApp();
        await screen.findByTestId("unread-divider");
        await new Promise((r) => setTimeout(r, 500));
        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

        // User explicitly clicks the ALREADY-SELECTED row in SessionSidebar
        fireEvent.click(screen.getByTestId(`session-item-${shortUnread.id}`));

        await waitFor(
          () => {
            expect(env.call).toHaveBeenCalledWith("session.mark_read", {
              sessionID: shortUnread.id,
              maxMessageID: "102",
            });
          },
          { timeout: 1500 },
        );
        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(1);
        expect(screen.getByTestId("unread-divider")).toBeInTheDocument();
        rendered.unmount();
      } finally {
        offsetSpy.mockRestore();
        shSpy.mockRestore();
        chSpy.mockRestore();
      }
    }
  });

  it("Review M2: hides ↓ FAB when dist <= 80px (Rule A) but NEVER auto-marks-read when the latest unread row is off-screen below viewport (Rule B)", async () => {
    const startSession: Session = {
      id: "-1009913001",
      name: "Start Chat",
      content: "Hi",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 1, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const clippedUnread: Session = {
      id: "-1009913002",
      name: "Clipped Bottom Group",
      content: "Msg 130",
      payload: {
        telegram: {
          chatType: "group",
          canPost: true,
          unreadCount: 30,
          readInboxMaxID: 100,
          historySync: { state: "complete", syncedCount: 32, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msgs: Message[] = [
      { id: "100", sessionID: clippedUnread.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Msg 100" },
      { id: "129", sessionID: clippedUnread.id, senderID: "1", senderName: "A", time: "2026-12-28T10:29:00Z", type: "text", content: "Msg 129" },
      { id: "130", sessionID: clippedUnread.id, senderID: "1", senderName: "A", time: "2026-12-28T10:30:00Z", type: "text", content: "Msg 130" },
    ];

    // clientHeight = 880, scrollTop = 163, scrollHeight = 1099 -> dist = 56 (<= 80 -> ↓ hidden)
    // containerRect: top=44, bottom=924, height=880
    // row 130: top=945 (+21 below container bottom), bottom=972 (+48 below container bottom) -> completely off-screen!
    const offsetSpy = vi
      .spyOn(HTMLElement.prototype, "offsetTop", "get")
      .mockImplementation(function (this: HTMLElement) {
        return this.getAttribute("data-testid") === "unread-divider" ? 243 : 0;
      });
    const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(1099);
    const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(880);
    const rectSpy = vi
      .spyOn(HTMLElement.prototype, "getBoundingClientRect")
      .mockImplementation(function (this: HTMLElement) {
        if (this.tagName.toLowerCase() === "mk-scroll-view") {
          return {
            x: 0, y: 44, top: 44, left: 0, width: 1000, height: 880, right: 1000, bottom: 924,
            toJSON: () => ({}),
          } as DOMRect;
        }
        const mid = this.getAttribute("data-message-id");
        if (mid === "130") {
          return {
            x: 0, y: 945, top: 945, left: 0, width: 1000, height: 27, right: 1000, bottom: 972,
            toJSON: () => ({}),
          } as DOMRect;
        }
        if (mid === "129") {
          return {
            x: 0, y: 916, top: 916, left: 0, width: 1000, height: 27, right: 1000, bottom: 943,
            toJSON: () => ({}),
          } as DOMRect;
        }
        return {
          x: 0, y: 100, top: 100, left: 0, width: 1000, height: 27, right: 1000, bottom: 127,
          toJSON: () => ({}),
        } as DOMRect;
      });

    const env = setupPerfEnv({
      sessions: [startSession, clippedUnread],
      messagesBySession: {
        [startSession.id]: [
          { id: "1", sessionID: startSession.id, senderID: "1", senderName: "A", time: "2026-12-28T09:00:00Z", type: "text", content: "Hi" },
        ],
        [clippedUnread.id]: msgs,
      },
      initialContext: { sessionID: startSession.id },
    });

    try {
      const rendered = env.renderApp();
      await screen.findByText("Hi");

      fireEvent.click(screen.getByTestId(`session-item-${clippedUnread.id}`));
      await screen.findByText("Msg 130");
      await new Promise((r) => setTimeout(r, 550));

      // dist = 56 <= 80 -> ↓ stays hidden per Rule A
      expect(screen.queryByTestId("scroll-to-bottom-fab")).toBeNull();
      // Latest row 130 is off-screen below containerRect.bottom -> ZERO mark_read per Rule B!
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
      rendered.unmount();
    } finally {
      offsetSpy.mockRestore();
      shSpy.mockRestore();
      chSpy.mockRestore();
      rectSpy.mockRestore();
    }
  });

  it("Review M3: cancels explicit-click auto-read when session.get switches view to read-only backup during the 400ms settle window", async () => {
    const startSession: Session = {
      id: "-1009914001",
      name: "Start Online",
      content: "Start",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 1, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const backupTarget: Session = {
      id: "-1009914002",
      name: "Turns Backup Group",
      content: "Unread 102",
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

    let resolveBackupDetail: ((res: MorningChannelApiGetResult<Session>) => void) | null = null;
    const offsetSpy = vi
      .spyOn(HTMLElement.prototype, "offsetTop", "get")
      .mockImplementation(function (this: HTMLElement) {
        return this.getAttribute("data-testid") === "unread-divider" ? 450 : 0;
      });
    const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(600);
    const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(500);

    const env = setupPerfEnv({
      sessions: [startSession, backupTarget],
      sessionGetImpl: (sid) => {
        if (sid === backupTarget.id) {
          return new Promise<MorningChannelApiGetResult<Session>>((resolve) => {
            resolveBackupDetail = resolve;
          });
        }
        return Promise.resolve({ data: { ...startSession } });
      },
      messagesBySession: {
        [startSession.id]: [
          { id: "1", sessionID: startSession.id, senderID: "1", senderName: "A", time: "2026-12-28T09:00:00Z", type: "text", content: "Start" },
        ],
        [backupTarget.id]: [
          { id: "100", sessionID: backupTarget.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Read 100" },
          { id: "101", sessionID: backupTarget.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Unread 101" },
          { id: "102", sessionID: backupTarget.id, senderID: "2", senderName: "B", time: "2026-12-28T10:02:00Z", type: "text", content: "Unread 102" },
        ],
      },
      initialContext: { sessionID: startSession.id },
    });

    try {
      const rendered = env.renderApp();
      await screen.findByText("Start");

      // Click into short unread group: messages return online immediately, session.get is in-flight
      fireEvent.click(screen.getByTestId(`session-item-${backupTarget.id}`));
      await screen.findByText("Unread 102");
      await waitFor(() => expect(resolveBackupDetail).not.toBeNull());

      // Within 150ms (< 400ms settle timer), session.get resolves with source="backup" (read-only)
      await new Promise((r) => setTimeout(r, 120));
      await act(async () => {
        resolveBackupDetail?.({ data: { ...backupTarget }, source: "backup" });
      });

      // Wait >600ms -> MUST NOT emit any session.mark_read!
      await new Promise((r) => setTimeout(r, 600));
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
      rendered.unmount();
    } finally {
      offsetSpy.mockRestore();
      shSpy.mockRestore();
      chSpy.mockRestore();
    }
  });

  it("Review M5: recomputes ↓ FAB visibility across ResizeObserver height changes without a scroll event and emits ZERO session.mark_read", async () => {
    const resizeCallbacks: Array<{ cb: ResizeObserverCallback; targets: Set<Element> }> = [];
    const OriginalResizeObserver = globalThis.ResizeObserver;
    class MockResizeObserver implements ResizeObserver {
      private entry: { cb: ResizeObserverCallback; targets: Set<Element> };
      constructor(cb: ResizeObserverCallback) {
        this.entry = { cb, targets: new Set() };
        resizeCallbacks.push(this.entry);
      }
      observe(target: Element) {
        this.entry.targets.add(target);
      }
      unobserve(target: Element) {
        this.entry.targets.delete(target);
      }
      disconnect() {
        this.entry.targets.clear();
      }
    }
    globalThis.ResizeObserver = MockResizeObserver;

    const triggerScrollViewResize = (scrollEl: Element) => {
      act(() => {
        for (const item of resizeCallbacks) {
          if (item.targets.has(scrollEl)) {
            item.cb([], {} as ResizeObserver);
          }
        }
      });
    };

    let mockClientHeight = 1104;
    const mockScrollHeight = 1331; // scrollTop=163 -> dist = 1331 - 163 - 1104 = 64 (<= 80 -> hidden)
    const offsetSpy = vi
      .spyOn(HTMLElement.prototype, "offsetTop", "get")
      .mockImplementation(function (this: HTMLElement) {
        return this.getAttribute("data-testid") === "unread-divider" ? 243 : 0;
      });
    const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(mockScrollHeight);
    const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockImplementation(() => mockClientHeight);

    const resizeSession: Session = {
      id: "-1009915001",
      name: "Resize Test Group",
      content: "Msg 138",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 38,
          readInboxMaxID: 100,
          historySync: { state: "complete", syncedCount: 40, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msgs: Message[] = [
      { id: "100", sessionID: resizeSession.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Msg 100" },
      { id: "101", sessionID: resizeSession.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Msg 101" },
      { id: "138", sessionID: resizeSession.id, senderID: "2", senderName: "B", time: "2026-12-28T10:38:00Z", type: "text", content: "Msg 138" },
    ];

    const env = setupPerfEnv({
      sessions: [resizeSession],
      messagesBySession: { [resizeSession.id]: msgs },
      initialContext: { sessionID: resizeSession.id },
    });

    try {
      const rendered = env.renderApp();
      await screen.findByTestId("unread-divider");
      const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
      await waitFor(() => expect(scrollEl.scrollTop).toBe(163));

      // Initial: dist = 64 -> ↓ hidden
      expect(screen.queryByTestId("scroll-to-bottom-fab")).toBeNull();

      // Shrink viewport: 1104 -> 804 (scrollTop stays 163, dist = 364, NO scroll event!)
      mockClientHeight = 804;
      triggerScrollViewResize(scrollEl);
      expect(await screen.findByTestId("scroll-to-bottom-fab")).toBeInTheDocument();

      // Grow viewport back: 804 -> 1104 (scrollTop stays 163, dist = 64, NO scroll event!)
      mockClientHeight = 1104;
      triggerScrollViewResize(scrollEl);
      await waitFor(() => {
        expect(screen.queryByTestId("scroll-to-bottom-fab")).toBeNull();
      });

      // Automatic resize must NEVER trigger session.mark_read
      await new Promise((r) => setTimeout(r, 500));
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
      rendered.unmount();
    } finally {
      globalThis.ResizeObserver = OriginalResizeObserver;
      offsetSpy.mockRestore();
      shSpy.mockRestore();
      chSpy.mockRestore();
    }
  });

  it("Bonus race: clicking ↓ FAB invalidates an in-flight Case-B around context fetch even when jumpWindow is still null", async () => {
    const bigUnread: Session = {
      id: "-1009916001",
      name: "Race Unread Group",
      content: "Latest 170",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          unreadCount: 70,
          readInboxMaxID: 100,
          historySync: { state: "idle", syncedCount: 50, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    let resolveContext: ((res: MessageContextResponse) => void) | null = null;
    const env = setupPerfEnv({
      sessions: [bigUnread],
      messagesBySession: {
        [bigUnread.id]: [
          { id: "121", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:00:00Z", type: "text", content: "Main 121" },
          { id: "170", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T10:50:00Z", type: "text", content: "Main 170" },
        ],
      },
      messageContextImpl: () =>
        new Promise<MessageContextResponse>((resolve) => {
          resolveContext = resolve;
        }),
      initialContext: { sessionID: bigUnread.id },
    });

    const rendered = env.renderApp();
    // Unified single list mounts in `around` mode showing loading state while around(101) is pending (do NOT flash Main 170!)
    const initialStream = await screen.findByTestId("message-scroll-view");
    expect(initialStream).toHaveAttribute("data-anchor-mode", "around");
    expect(screen.queryByText("Main 170")).toBeNull();
    await waitFor(() => expect(resolveContext).not.toBeNull());

    // Clicking ↓ FAB while around(101) is STILL pending switches cleanly to latest and marks 170 read!
    const fab = await screen.findByTestId("scroll-to-bottom-fab");
    fireEvent.click(fab);

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("session.mark_read", {
        sessionID: bigUnread.id,
        maxMessageID: "170",
      });
    });
    expect(await screen.findByText("Main 170")).toBeInTheDocument();

    // Now release the stale around(101) response -> MUST NOT yank user back to around(101)!
    await act(async () => {
      resolveContext?.({
        items: [
          { id: "100", sessionID: bigUnread.id, senderID: "1", senderName: "A", time: "2026-12-20T10:00:00Z", type: "text", content: "Old 100" },
          { id: "101", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-20T10:01:00Z", type: "text", content: "Old 101" },
        ],
        targetFound: true,
        hasOlder: true,
        hasNewer: true,
        oldestID: "100",
        newestID: "101",
        source: "remote_context",
      });
    });

    await new Promise((r) => setTimeout(r, 80));
    expect(screen.getByTestId("message-scroll-view")).toHaveAttribute("data-anchor-mode", "latest");
    expect(screen.queryByText("Old 101")).toBeNull();
    expect(screen.getByText("Main 170")).toBeInTheDocument();
    rendered.unmount();
  });
});
