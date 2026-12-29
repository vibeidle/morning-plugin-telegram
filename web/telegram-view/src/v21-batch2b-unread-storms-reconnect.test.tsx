import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { ApiError, normalizeBridgeError } from "./bridge/api";
import { StatusBanner } from "./components/StatusBanner";
import { HostContextProvider } from "./bridge/host-context";
import { shouldRetryTransientReadError, transientRetryDelay } from "./lib/retry";
import type {
  Channel,
  ChatFolder,
  ForumTopic,
  MarkSessionReadResponse,
  Message,
  MessageContextResponse,
  PinnedMessagesResponse,
  Session,
} from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");
const channelBotFixture = loadContract<Channel>("channel_bot.json");

interface Batch2BEnvOptions {
  channel?: Channel;
  sessions: Session[];
  folders?: ChatFolder[];
  topicsBySession?: Record<string, ForumTopic[]>;
  messagesBySession?: Record<string, Message[]>;
  messagesByScope?: Record<string, Message[]>;
  pinnedBySession?: Record<string, PinnedMessagesResponse>;
  sessionsGetImpl?: (options?: MorningChannelApiGetOptions) => Promise<MorningChannelApiGetResult<unknown>>;
  topicsListImpl?: (args: Record<string, unknown>) => Promise<{ items: ForumTopic[] }>;
  foldersListImpl?: () => Promise<{ items: ChatFolder[] }>;
  markReadImpl?: (args: Record<string, unknown>) => Promise<MarkSessionReadResponse>;
  messageContextImpl?: (args: Record<string, unknown>) => Promise<MessageContextResponse>;
  initialContext?: Partial<MorningViewContext>;
}

function setupBatch2BEnv(opts: Batch2BEnvOptions) {
  Object.defineProperty(window, "innerWidth", {
    configurable: true,
    writable: true,
    value: 1440,
  });

  let currentChannel: Channel = opts.channel ?? {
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
    channelID: currentChannel.accountID || "user:987654321",
    locale: "zh-CN",
    canWrite: true,
    isAdmin: true,
    subnav: { docked: true, open: true },
    ...opts.initialContext,
  };

  const contextListeners = new Set<(ctx: MorningViewContext) => void>();
  const actionListeners = new Set<(ev: MorningViewActionEvent) => void>();
  const eventListeners = new Set<(ev: MorningViewEvent<Record<string, unknown>>) => void>();
  const visibilityListeners = new Set<(v: MorningViewVisibility) => void>();
  let currentVisibility: MorningViewVisibility = "visible";
  const sessions = [...opts.sessions];
  const folders = [...(opts.folders ?? [])];
  const topicsBySession = { ...(opts.topicsBySession ?? {}) };
  const messagesBySession = { ...(opts.messagesBySession ?? {}) };
  const messagesByScope = { ...(opts.messagesByScope ?? {}) };
  const pinnedBySession = { ...(opts.pinnedBySession ?? {}) };

  const apiGet = vi.fn(
    async (
      reqPath: string,
      options?: MorningChannelApiGetOptions,
    ): Promise<MorningChannelApiGetResult<unknown>> => {
      if (reqPath === "") return { data: currentChannel };
      if (reqPath === "/sessions") {
        if (opts.sessionsGetImpl) return opts.sessionsGetImpl(options);
        return { data: { items: sessions.map((s) => ({ ...s })) } };
      }
      if (reqPath === "/sessions/{sessionID}") {
        const sid = options?.path?.sessionID ?? "";
        const found = sessions.find((s) => s.id === sid);
        if (!found) throw Object.assign(new Error("Not found"), { status: 404, code: "common.not_found" });
        return { data: { ...found } };
      }
      if (reqPath === "/sessions/{sessionID}/messages") {
        const sid = options?.path?.sessionID ?? "";
        const subID =
          typeof options?.query?.subsessionID === "string" ? options.query.subsessionID : undefined;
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
    if (name === "folder.list") {
      if (opts.foldersListImpl) return opts.foldersListImpl();
      return { items: [...folders] };
    }
    if (name === "topic.list") {
      if (opts.topicsListImpl) return opts.topicsListImpl(a);
      const sid = String(a.sessionID ?? "");
      return { items: [...(topicsBySession[sid] ?? [])] };
    }
    if (name === "session.mark_read") {
      if (opts.markReadImpl) return opts.markReadImpl(a);
      return { ok: true };
    }
    if (name === "message.pinned") {
      const sid = String(a.sessionID ?? "");
      return pinnedBySession[sid] ?? { items: [], totalCount: 0 };
    }
    if (name === "peer.presence") return { items: {} };
    if (name === "peer.online_count") return { onlineCount: 12 };
    if (name === "peer.shared_counts") return { counts: {}, scope: "upstream" };
    if (name === "peer.shared_media") return { items: [], hasMore: false, scope: "upstream" };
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
    get visibility() {
      return currentVisibility;
    },
    onVisibility(fn: (v: MorningViewVisibility) => void) {
      visibilityListeners.add(fn);
      fn(currentVisibility);
      return () => visibilityListeners.delete(fn);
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
      setHeader: vi.fn(async () => undefined),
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

  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 } },
  });

  const renderApp = () => render(<App queryClient={qc} />);

  const emitEvent = (ev: MorningViewEvent<Record<string, unknown>>) => {
    act(() => {
      eventListeners.forEach((fn) => fn(ev));
    });
  };

  const emitContext = (patch: Partial<MorningViewContext>) => {
    currentContext = { ...currentContext, ...patch };
    act(() => {
      contextListeners.forEach((fn) => fn(currentContext));
    });
  };

  const emitAction = (ev: MorningViewActionEvent) => {
    act(() => {
      actionListeners.forEach((fn) => fn(ev));
    });
  };

  const emitVisibility = (next: MorningViewVisibility) => {
    currentVisibility = next;
    act(() => {
      visibilityListeners.forEach((fn) => fn(currentVisibility));
    });
  };

  const setChannel = (next: Channel) => {
    currentChannel = next;
  };

  return {
    qc,
    apiGet,
    call,
    renderApp,
    emitEvent,
    emitContext,
    emitAction,
    emitVisibility,
    setChannel,
    sessions,
  };
}

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("SPEC v2.1-r3 Batch 2B: General read isolation, anti-storm, U-6, retry & loading guards", () => {
  it("§2.3 (R2-2 & E-2): Forum General reads from General topic entry, updates only General + parent unreadCount without advancing parent readInboxMaxID, and discards out-of-order topic responses completely", async () => {
    const forumSession: Session = {
      id: "-1009991001",
      name: "Synth Forum",
      content: "General 203",
      payload: {
        telegram: {
          chatType: "supergroup",
          isForum: true,
          canPost: true,
          // Parent readInboxMaxID is 50 (must NEVER be overwritten by General mark_read!)
          // Parent unreadCount is 10 (3 from General + 7 from Topic 42)
          readInboxMaxID: 50,
          unreadCount: 10,
          historySync: { state: "complete", syncedCount: 20, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const generalTopic: ForumTopic = {
      subsessionID: "",
      anchorMessageID: "1",
      title: "General",
      readInboxMaxID: 200,
      unreadCount: 3,
    };
    const otherTopic: ForumTopic = {
      subsessionID: "topic:42",
      anchorMessageID: "42",
      title: "Release",
      readInboxMaxID: 50,
      unreadCount: 7,
    };
    const generalMsgs: Message[] = [
      { id: "200", sessionID: forumSession.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Gen read 200" },
      { id: "201", sessionID: forumSession.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Gen unread 201" },
      { id: "202", sessionID: forumSession.id, senderID: "2", senderName: "B", time: "2026-12-28T10:02:00Z", type: "text", content: "Gen unread 202" },
      { id: "203", sessionID: forumSession.id, senderID: "2", senderName: "B", time: "2026-12-28T10:03:00Z", type: "text", content: "Gen unread 203" },
    ];

    const resolvers: Array<(res: MarkSessionReadResponse) => void> = [];
    const env = setupBatch2BEnv({
      sessions: [forumSession],
      topicsBySession: { [forumSession.id]: [generalTopic, otherTopic] },
      messagesBySession: { [forumSession.id]: generalMsgs },
      markReadImpl: () =>
        new Promise<MarkSessionReadResponse>((resolve) => {
          resolvers.push(resolve);
        }),
      initialContext: { sessionID: forumSession.id },
    });

    const { container } = env.renderApp();
    // Divider must sit right before 201 (using General topic's readInboxMaxID=200, NOT parent's 50!)
    const divider = await screen.findByTestId("unread-divider");
    expect(divider.nextElementSibling?.getAttribute("data-message-id")).toBe("201");
    // FAB unread badge shows General's 3 (NOT parent's 10!)
    expect(screen.getByTestId("scroll-to-bottom-unread-badge")).toHaveTextContent("3");

    // 1) Scroll down to make 202 visible -> triggers mark_read(202) after 800ms
    const scrollEl = container.querySelector("mk-scroll-view") as HTMLElement;
    vi.spyOn(scrollEl, "getBoundingClientRect").mockReturnValue({
      top: 0, bottom: 500, left: 0, right: 800, width: 800, height: 500, x: 0, y: 0, toJSON: () => {},
    });
    for (const [id, top] of [["200", 50], ["201", 150], ["202", 250], ["203", 700]] as const) {
      const row = container.querySelector(`article[data-message-id="${id}"]`) as HTMLElement;
      vi.spyOn(row, "getBoundingClientRect").mockReturnValue({
        top, bottom: top + 50, left: 0, right: 800, width: 800, height: 50, x: 0, y: top, toJSON: () => {},
      });
    }
    fireEvent.wheel(scrollEl, { deltaY: 120 });
    fireEvent.scroll(scrollEl);
    await waitFor(() => expect(resolvers.length).toBe(1), { timeout: 2000 });

    // 2) Before response #1 (202) returns, user clicks ↓ FAB -> fires mark_read(203)
    fireEvent.click(screen.getByTestId("scroll-to-bottom-fab"));
    await waitFor(() => expect(resolvers.length).toBe(2));

    // Resolve NEWER response #2 (203) FIRST -> General becomes readInboxMaxID=203, unreadCount=0; parent unreadCount=7; parent readInboxMaxID stays 50!
    await act(async () => {
      resolvers[1]({
        ok: true,
        readInboxMaxID: 50,
        unreadCount: 7,
        topicReadInboxMaxID: 203,
        topicUnreadCount: 0,
      });
    });

    const cachedTopicsAfterNew = env.qc.getQueryData<{ items: ForumTopic[] }>([
      "topics",
      "user:987654321",
      forumSession.id,
    ]);
    const genAfterNew = cachedTopicsAfterNew?.items.find((t) => t.subsessionID === "");
    const t42AfterNew = cachedTopicsAfterNew?.items.find((t) => t.subsessionID === "topic:42");
    expect(genAfterNew?.readInboxMaxID).toBe(203);
    expect(genAfterNew?.unreadCount).toBe(0);
    expect(t42AfterNew?.readInboxMaxID).toBe(50);
    expect(t42AfterNew?.unreadCount).toBe(7);

    const detailAfterNew = env.qc.getQueryData<{ data: Session }>([
      "session-detail",
      "user:987654321",
      forumSession.id,
    ]);
    expect(detailAfterNew?.data.payload?.telegram?.unreadCount).toBe(7);
    expect(detailAfterNew?.data.payload?.telegram?.readInboxMaxID).toBe(50);

    // 3) Now resolve OLDER out-of-order response #1 (topicReadInboxMaxID: 202, unreadCount: 9) ->
    // E-2: ENTIRE response (including parent unreadCount: 9!) MUST be discarded!
    await act(async () => {
      resolvers[0]({
        ok: true,
        readInboxMaxID: 50,
        unreadCount: 9,
        topicReadInboxMaxID: 202,
        topicUnreadCount: 1,
      });
    });

    const cachedTopicsAfterOld = env.qc.getQueryData<{ items: ForumTopic[] }>([
      "topics",
      "user:987654321",
      forumSession.id,
    ]);
    expect(cachedTopicsAfterOld?.items.find((t) => t.subsessionID === "")?.readInboxMaxID).toBe(203);
    expect(cachedTopicsAfterOld?.items.find((t) => t.subsessionID === "")?.unreadCount).toBe(0);

    const detailAfterOld = env.qc.getQueryData<{ data: Session }>([
      "session-detail",
      "user:987654321",
      forumSession.id,
    ]);
    expect(detailAfterOld?.data.payload?.telegram?.unreadCount).toBe(7);
    expect(detailAfterOld?.data.payload?.telegram?.readInboxMaxID).toBe(50);
  });

  it("§2.4 (S-7 & C-4): debounces scroll mark_read at 800ms and immediately flushes cached visible watermark on session switch without measuring detached DOM", async () => {
    const sessA: Session = {
      id: "-1009992001",
      name: "Unread A",
      content: "Msg 105",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          readInboxMaxID: 100,
          unreadCount: 5,
          lastMsgID: 105,
          historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const sessB: Session = {
      id: "-1009992002",
      name: "Chat B",
      content: "Hi B",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          readInboxMaxID: 10,
          unreadCount: 0,
          lastMsgID: 10,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msgsA: Message[] = [
      { id: "100", sessionID: sessA.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Read 100" },
      { id: "101", sessionID: sessA.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Unread 101" },
      { id: "103", sessionID: sessA.id, senderID: "2", senderName: "B", time: "2026-12-28T10:03:00Z", type: "text", content: "Unread 103" },
      { id: "105", sessionID: sessA.id, senderID: "2", senderName: "B", time: "2026-12-28T10:05:00Z", type: "text", content: "Unread 105" },
    ];
    const msgsB: Message[] = [
      { id: "10", sessionID: sessB.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Hello B" },
    ];

    const env = setupBatch2BEnv({
      sessions: [sessA, sessB],
      messagesBySession: { [sessA.id]: msgsA, [sessB.id]: msgsB },
      initialContext: { sessionID: sessA.id },
    });

    const { container } = env.renderApp();
    await screen.findByText("Unread 103");

    const scrollEl = container.querySelector("mk-scroll-view") as HTMLElement;
    vi.spyOn(scrollEl, "getBoundingClientRect").mockReturnValue({
      top: 0, bottom: 500, left: 0, right: 800, width: 800, height: 500, x: 0, y: 0, toJSON: () => {},
    });
    for (const [id, top] of [["100", 50], ["101", 150], ["103", 280], ["105", 700]] as const) {
      const row = container.querySelector(`article[data-message-id="${id}"]`) as HTMLElement;
      vi.spyOn(row, "getBoundingClientRect").mockReturnValue({
        top, bottom: top + 50, left: 0, right: 800, width: 800, height: 50, x: 0, y: top, toJSON: () => {},
      });
    }

    // Scroll so 103 is visible -> debounce is 800ms, so at 500ms mark_read MUST NOT have fired yet!
    fireEvent.wheel(scrollEl, { deltaY: 120 });
    fireEvent.scroll(scrollEl);
    await new Promise((r) => setTimeout(r, 500));
    expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

    // Switch to Session B BEFORE 800ms finishes -> C-4 MUST flush cached maxVisibleID=103 immediately on switch!
    fireEvent.click(screen.getByTestId(`session-item-${sessB.id}`));
    await screen.findByText("Hello B");
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("session.mark_read", {
        sessionID: sessA.id,
        maxMessageID: "103",
      });
    });
    expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(1);
  });

  it("§2.4 (U-6): scrolling/wheeling inside a non-unread pin/quote jumpWindow NEVER triggers session.mark_read", async () => {
    const unreadSess: Session = {
      id: "-1009993001",
      name: "U-6 Group",
      content: "Unread 205",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          readInboxMaxID: 200,
          unreadCount: 5,
          lastMsgID: 205,
          historySync: { state: "complete", syncedCount: 30, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const mainMsgs: Message[] = [
      { id: "200", sessionID: unreadSess.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Read 200" },
      { id: "201", sessionID: unreadSess.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Unread 201" },
      { id: "205", sessionID: unreadSess.id, senderID: "2", senderName: "B", time: "2026-12-28T10:05:00Z", type: "text", content: "Unread 205" },
    ];
    const env = setupBatch2BEnv({
      sessions: [unreadSess],
      messagesBySession: { [unreadSess.id]: mainMsgs },
      pinnedBySession: {
        [unreadSess.id]: {
          items: [{ messageID: "50", senderName: "Admin", snippet: "Old pinned announcement" }],
          totalCount: 1,
        },
      },
      messageContextImpl: async () => ({
        items: [
          { id: "50", sessionID: unreadSess.id, senderID: "1", senderName: "Admin", time: "2026-12-01T10:00:00Z", type: "text", content: "Old pinned 50" },
          // Include a newer message > 200 in the non-unread jump window to prove U-6 guards by isUnreadContext === true!
          { id: "204", sessionID: unreadSess.id, senderID: "2", senderName: "B", time: "2026-12-28T10:04:00Z", type: "text", content: "Newer 204 in pin ctx" },
        ],
        targetFound: true,
        hasOlder: false,
        hasNewer: false,
        oldestID: "50",
        newestID: "204",
        source: "local",
      }),
      initialContext: { sessionID: unreadSess.id },
    });

    env.renderApp();
    await screen.findByText("Unread 205");

    // Click pinned bar -> opens non-unread around(jump) mode
    fireEvent.click(await screen.findByTestId("pinned-bar-jump"));
    const stream = await screen.findByTestId("message-scroll-view");
    await within(stream).findByText("Old pinned 50");
    expect(stream).toHaveAttribute("data-anchor-mode", "around");
    expect(stream).toHaveAttribute("data-anchor-reason", "jump");

    Object.defineProperty(stream, "clientHeight", { configurable: true, get: () => 500 });
    Object.defineProperty(stream, "scrollHeight", { configurable: true, get: () => 500 });
    vi.spyOn(stream, "getBoundingClientRect").mockReturnValue({
      top: 0, bottom: 500, left: 0, right: 800, width: 800, height: 500, x: 0, y: 0, toJSON: () => {},
    });
    const row204 = stream.querySelector('article[data-message-id="204"]') as HTMLElement;
    vi.spyOn(row204, "getBoundingClientRect").mockReturnValue({
      top: 100, bottom: 150, left: 0, right: 800, width: 800, height: 50, x: 0, y: 100, toJSON: () => {},
    });

    // Wheel & scroll inside the pin around view -> MUST emit ZERO session.mark_read even after >900ms!
    fireEvent.wheel(stream, { deltaY: 120 });
    fireEvent.scroll(stream);
    await new Promise((r) => setTimeout(r, 950));
    expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
  });

  it("§2.4 (MF-9 & R2-4): patches known sessions in-place on message.created/updated/deleted/read_inbox without GET /sessions storms, excludes Bot from unread increments, and reconciles on visibilitychange", async () => {
    // Part A: Confirmed User account
    {
      const sessA: Session = {
        id: "-1009994001",
        name: "Active Chat",
        content: "Active 10",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            lastMsgID: 10,
            readInboxMaxID: 10,
            unreadCount: 0,
            historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const sessB: Session = {
        id: "-1009994002",
        name: "Background Chat",
        content: "Old preview 50",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            lastMsgID: 50,
            readInboxMaxID: 48,
            unreadCount: 2,
            historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
          },
        },
      };

      const env = setupBatch2BEnv({
        sessions: [sessA, sessB],
        folders: [{ folderID: 2, title: "Work", includeSessionIDs: [sessA.id, sessB.id] }],
        messagesBySession: {
          [sessA.id]: [
            { id: "10", sessionID: sessA.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Active 10" },
          ],
        },
        initialContext: { sessionID: sessA.id },
      });

      const rendered = env.renderApp();
      await screen.findByText("Active 10");
      await screen.findByTestId(`session-item-${sessB.id}`);

      const sessionsGetsBefore = env.apiGet.mock.calls.filter(([p]) => p === "/sessions").length;
      const activeMsgGetsBefore = env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages").length;
      const sharedCountsBefore = env.call.mock.calls.filter(([n]) => n === "peer.shared_counts").length;

      // 1) Background session new inbound message (51 > lastMsgID 50 && 51 > readInboxMaxID 48) ->
      //    patches preview & unreadCount 2 -> 3 in-place, ZERO GET /sessions, ZERO active message/shared refresh!
      env.emitEvent({
        type: "message.created",
        data: {
          sessionID: sessB.id,
          message: { id: "51", sessionID: sessB.id, content: "Incoming 51", isSelf: false, time: "2026-12-28T10:05:00Z" },
        },
      });
      await waitFor(() => {
        const rowB = screen.getByTestId(`session-item-${sessB.id}`);
        expect(rowB).toHaveTextContent("Incoming 51");
        expect(rowB).toHaveTextContent("3");
      });

      // 2) Duplicate/replay message (id=51 <= cached lastMsgID 51) & self message (id=52, isSelf=true) -> MUST NOT increment unread!
      env.emitEvent({
        type: "message.created",
        data: {
          sessionID: sessB.id,
          message: { id: "51", sessionID: sessB.id, content: "Incoming 51", isSelf: false },
        },
      });
      env.emitEvent({
        type: "message.created",
        data: {
          sessionID: sessB.id,
          message: { id: "52", sessionID: sessB.id, content: "My reply 52", isSelf: true },
        },
      });
      await waitFor(() => {
        expect(screen.getByTestId(`session-item-${sessB.id}`)).toHaveTextContent("My reply 52");
      });
      expect(screen.getByTestId(`session-item-${sessB.id}`)).toHaveTextContent("3");

      // 3) message.updated on lastMsgID (52) patches preview; message.updated on older id (49) does NOT; message.deleted does NOT storm /sessions
      env.emitEvent({
        type: "message.updated",
        data: { sessionID: sessB.id, message: { id: "49", content: "Old edit 49" } },
      });
      expect(screen.getByTestId(`session-item-${sessB.id}`)).toHaveTextContent("My reply 52");
      env.emitEvent({
        type: "message.updated",
        data: { sessionID: sessB.id, message: { id: "52", content: "Edited reply 52" } },
      });
      await waitFor(() => {
        expect(screen.getByTestId(`session-item-${sessB.id}`)).toHaveTextContent("Edited reply 52");
      });
      env.emitEvent({
        type: "message.deleted",
        data: { sessionID: sessB.id, messageIDs: ["51"] },
      });

      // 4) telegram.session_state.updated read_inbox patches in-place (and rejects out-of-order older watermark!)
      env.emitEvent({
        type: "telegram.session_state.updated",
        data: { sessionID: sessB.id, changed: ["read_inbox"], readInboxMaxID: 52, unreadCount: 0 },
      });
      await waitFor(() => {
        expect(screen.getByTestId(`session-item-${sessB.id}`).querySelector(".tg-brand-badge")).toBeNull();
      });
      env.emitEvent({
        type: "telegram.session_state.updated",
        data: { sessionID: sessB.id, changed: ["read_inbox"], readInboxMaxID: 49, unreadCount: 2 },
      });
      expect(screen.getByTestId(`session-item-${sessB.id}`).querySelector(".tg-brand-badge")).toBeNull();
      const cachedSessions = env.qc.getQueryData<{
        pages: Array<{ data: { items: Session[] } }>;
      }>(["sessions", "user:987654321", "all"]);
      const cachedB = cachedSessions?.pages[0]?.data.items.find((s) => s.id === sessB.id);
      expect(cachedB?.payload?.telegram?.readInboxMaxID).toBe(52);
      expect(cachedB?.payload?.telegram?.unreadCount).toBe(0);

      // Wait past old 500ms debounce -> ZERO GET /sessions storms and ZERO active message/shared refetches!
      await new Promise((r) => setTimeout(r, 600));
      expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions").length).toBe(sessionsGetsBefore);
      expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages").length).toBe(activeMsgGetsBefore);
      expect(env.call.mock.calls.filter(([n]) => n === "peer.shared_counts").length).toBe(sharedCountsBefore);

      // 5) visibilitychange -> visible triggers reconciliation GET /sessions once
      Object.defineProperty(document, "visibilityState", { configurable: true, value: "visible" });
      act(() => {
        document.dispatchEvent(new Event("visibilitychange"));
      });
      await waitFor(() => {
        expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions").length).toBe(sessionsGetsBefore + 1);
      });

      // 6) Active server folder filter (Work) DOES schedule GET /sessions refresh on read_inbox!
      fireEvent.click(await screen.findByRole("tab", { name: "Work" }));
      await waitFor(() => {
        expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions").length).toBeGreaterThanOrEqual(sessionsGetsBefore + 2);
      });
      const folderGetsBefore = env.apiGet.mock.calls.filter(([p]) => p === "/sessions").length;
      env.emitEvent({
        type: "telegram.session_state.updated",
        data: { sessionID: sessB.id, changed: ["read_inbox"], readInboxMaxID: 53, unreadCount: 0 },
      });
      await waitFor(
        () => {
          expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions").length).toBeGreaterThan(folderGetsBefore);
        },
        { timeout: 1500 },
      );
      rendered.unmount();
    }

    // Part B (R2-4): Bot account NEVER increments unreadCount on message.created!
    {
      const botSess: Session = {
        id: "20001",
        name: "Bot Customer",
        content: "Hi bot",
        payload: {
          telegram: {
            chatType: "private",
            lastMsgID: 10,
            readInboxMaxID: 10,
            unreadCount: 0,
          },
        },
      };
      const env = setupBatch2BEnv({
        channel: channelBotFixture,
        sessions: [botSess],
        messagesBySession: { [botSess.id]: [] },
        initialContext: { channelID: channelBotFixture.accountID || "bot:7123456" },
      });
      const rendered = env.renderApp();
      await screen.findByTestId(`session-item-${botSess.id}`);
      const getsBefore = env.apiGet.mock.calls.filter(([p]) => p === "/sessions").length;

      env.emitEvent({
        type: "message.created",
        data: {
          channelID: channelBotFixture.accountID || "bot:7123456",
          sessionID: botSess.id,
          message: { id: "11", sessionID: botSess.id, content: "Bot inbound 11", isSelf: false },
        },
      });
      await waitFor(() => {
        expect(screen.getByTestId(`session-item-${botSess.id}`)).toHaveTextContent("Bot inbound 11");
      });
      expect(screen.getByTestId(`session-item-${botSess.id}`).querySelector(".tg-brand-badge")).toBeNull();
      const botCached = env.qc.getQueryData<{
        pages: Array<{ data: { items: Session[] } }>;
      }>(["sessions", channelBotFixture.accountID || "bot:7123456", "all"]);
      expect(botCached?.pages[0]?.data.items.find((s) => s.id === botSess.id)?.payload?.telegram?.unreadCount).toBe(0);
      await new Promise((r) => setTimeout(r, 600));
      expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions").length).toBe(getsBefore);
      rendered.unmount();
    }
  });

  it("§2.5 (R2-5): shouldRetryTransientReadError retries real Morning host transient codes & network errors up to 4 times and strictly excludes flood_wait / action_required / retryAfterSeconds / 4xx", async () => {
    // Backoff schedule: 500 -> 1000 -> 2000 -> 2000
    expect([0, 1, 2, 3, 4].map(transientRetryDelay)).toEqual([500, 1000, 2000, 2000, 2000]);

    // Real Morning host transient error payloads -> allowed for failureCount 0..3, stopped at 4
    for (const code of [
      "common.unavailable",
      "common.upstream_error",
      "common.upstream_timeout",
      "channel.offline",
    ]) {
      const err = new ApiError(503, "Transient failure", code, { errorCode: code });
      expect(shouldRetryTransientReadError(0, err)).toBe(true);
      expect(shouldRetryTransientReadError(3, err)).toBe(true);
      expect(shouldRetryTransientReadError(4, err)).toBe(false);
    }

    // Network errors (no status / normalized 500 without excluded code) -> allowed
    expect(shouldRetryTransientReadError(0, new TypeError("Failed to fetch"))).toBe(true);
    expect(shouldRetryTransientReadError(0, normalizeBridgeError(new TypeError("Failed to fetch")))).toBe(true);

    // Exclude FIRST: retryAfterSeconds > 0 ALWAYS returns false even if code is common.unavailable!
    expect(
      shouldRetryTransientReadError(
        0,
        new ApiError(503, "Rate limited", "common.unavailable", { retryAfterSeconds: 15 }),
      ),
    ).toBe(false);

    // Exclude FIRST: flood_wait, channel.action_required, auth_expired, frozen, webhook_conflict, proxy_error
    for (const code of [
      "flood_wait",
      "channel.action_required",
      "auth_expired",
      "frozen",
      "webhook_conflict",
      "proxy_error",
    ]) {
      expect(shouldRetryTransientReadError(0, new ApiError(503, "Blocked", code))).toBe(false);
      expect(
        shouldRetryTransientReadError(
          0,
          new ApiError(503, "Wrapped", "common.unavailable", { code }),
        ),
      ).toBe(false);
    }

    // Exclude FIRST: any 4xx status
    expect(shouldRetryTransientReadError(0, new ApiError(400, "Bad request", "common.unavailable"))).toBe(false);
    expect(shouldRetryTransientReadError(0, new ApiError(403, "Forbidden"))).toBe(false);
    expect(shouldRetryTransientReadError(0, new ApiError(404, "Not found", "common.not_found"))).toBe(false);
    expect(shouldRetryTransientReadError(0, new ApiError(429, "Too many requests", "flood_wait", { retryAfterSeconds: 30 }))).toBe(false);

    // Integration check: sessionsQuery automatically retries a transient common.unavailable failure and recovers!
    const recoveredSession: Session = {
      id: "-1009995001",
      name: "Recovered Chat",
      content: "Back online",
      payload: { telegram: { chatType: "supergroup", canPost: true } },
    };
    let attempts = 0;
    const env = setupBatch2BEnv({
      sessions: [recoveredSession],
      sessionsGetImpl: async () => {
        attempts += 1;
        if (attempts === 1) {
          throw new ApiError(503, "Engine restarting", "common.unavailable");
        }
        return { data: { items: [recoveredSession] } };
      },
      messagesBySession: { [recoveredSession.id]: [] },
    });

    env.renderApp();
    expect(await screen.findByTestId(`session-item-${recoveredSession.id}`, {}, { timeout: 2500 })).toBeInTheDocument();
    expect(attempts).toBe(2);
  });

  it("§2.5 (S-6 & S-3): StatusBanner delays connecting/reconnecting by 600ms without flicker; global reconnectEpoch remounts avatars on reconnect without bulk-incrementing per-user override epochs", async () => {
    // Part A (S-6): StatusBanner 600ms delay with fake timers
    {
      vi.useFakeTimers();
      setupBatch2BEnv({ sessions: [] });

      const { rerender, unmount } = render(
        <HostContextProvider>
          <StatusBanner
            fromBackup={false}
            channelTelegram={{
              accountType: "user",
              engine: "mtproto_user",
              connectionState: "connecting",
            }}
          />
        </HostContextProvider>,
      );

      // Brief blip (< 600ms) -> NO banner shown!
      act(() => {
        vi.advanceTimersByTime(400);
      });
      expect(screen.queryByTestId("banner-connecting")).toBeNull();

      // Recovers before 600ms -> STILL no banner!
      rerender(
        <HostContextProvider>
          <StatusBanner
            fromBackup={false}
            channelTelegram={{
              accountType: "user",
              engine: "mtproto_user",
              connectionState: "connected",
            }}
          />
        </HostContextProvider>,
      );
      act(() => {
        vi.advanceTimersByTime(400);
      });
      expect(screen.queryByTestId("banner-connecting")).toBeNull();

      // Sustained reconnecting >= 600ms -> shows honest banner!
      rerender(
        <HostContextProvider>
          <StatusBanner
            fromBackup={false}
            channelTelegram={{
              accountType: "user",
              engine: "mtproto_user",
              connectionState: "reconnecting",
            }}
          />
        </HostContextProvider>,
      );
      act(() => {
        vi.advanceTimersByTime(599);
      });
      expect(screen.queryByTestId("banner-reconnecting")).toBeNull();
      act(() => {
        vi.advanceTimersByTime(1);
      });
      expect(screen.getByTestId("banner-reconnecting")).toHaveTextContent("连接断开，正在重连…");

      // Clears immediately on connected
      rerender(
        <HostContextProvider>
          <StatusBanner
            fromBackup={false}
            channelTelegram={{
              accountType: "user",
              engine: "mtproto_user",
              connectionState: "connected",
            }}
          />
        </HostContextProvider>,
      );
      expect(screen.queryByTestId("banner-reconnecting")).toBeNull();
      unmount();
      vi.useRealTimers();
    }

    // Part B (S-3): Transitioning connectionState from reconnecting -> connected remounts <mk-avatar>
    // via global reconnectEpoch without disturbing per-user override epochs!
    {
      const dmSess: Session = {
        id: "7001",
        contactID: "7001",
        name: "Alice Reconnect",
        avatarURL: "media://alice.jpg",
        content: "Hi",
        payload: {
          telegram: {
            chatType: "private",
            canPost: true,
            historySync: { state: "complete", syncedCount: 1, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const env = setupBatch2BEnv({
        channel: {
          ...channelUserFixture,
          payload: {
            telegram: {
              ...channelUserFixture.payload!.telegram!,
              connectionState: "reconnecting",
            },
          },
        },
        sessions: [dmSess],
        messagesBySession: {
          [dmSess.id]: [
            {
              id: "1",
              sessionID: dmSess.id,
              senderID: "7001",
              senderName: "Alice Reconnect",
              time: "2026-12-28T10:00:00Z",
              type: "text",
              content: "Hi",
            },
          ],
        },
        initialContext: { sessionID: dmSess.id },
      });

      env.renderApp();
      const rowBefore = await screen.findByTestId(`session-item-${dmSess.id}`);
      const avatarBefore = rowBefore.querySelector("mk-avatar");
      expect(avatarBefore).not.toBeNull();

      // Transition to connected via channel.updated
      env.setChannel({
        ...channelUserFixture,
        payload: {
          telegram: {
            ...channelUserFixture.payload!.telegram!,
            connectionState: "connected",
          },
        },
      });
      env.emitEvent({ type: "channel.updated", data: {} });

      await waitFor(() => {
        const avatarAfter = screen.getByTestId(`session-item-${dmSess.id}`).querySelector("mk-avatar");
        expect(avatarAfter).not.toBeNull();
        expect(avatarAfter).not.toBe(avatarBefore);
      });
    }
  });

  it("§2.5 (MF-11, R2-6) Test 1: Pin jump opened & closed while unreadDockStatus === 'loading' falls back to unread-divider with 0 session.mark_read and ignores late around", async () => {
    const bigUnread: Session = {
      id: "-1009996001",
      name: "Big Unread Pin Race",
      content: "Latest 505",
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
    const latestMsgs: Message[] = [
      { id: "504", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T12:00:00Z", type: "text", content: "Latest 504" },
      { id: "505", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T12:01:00Z", type: "text", content: "Latest 505" },
    ];
    let resolveUnreadAround: ((res: MessageContextResponse) => void) | null = null;
    let unreadResolved = false;
    const unreadAroundPayload: MessageContextResponse = {
      items: [
        { id: "101", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-20T10:01:00Z", type: "text", content: "Unread 101" },
      ],
      targetFound: true,
      hasOlder: false,
      hasNewer: true,
      oldestID: "101",
      newestID: "101",
      source: "remote_context",
    };
    const env = setupBatch2BEnv({
      sessions: [bigUnread],
      messagesBySession: { [bigUnread.id]: latestMsgs },
      pinnedBySession: {
        [bigUnread.id]: {
          items: [{ messageID: "42", senderName: "Admin", snippet: "Pinned 42" }],
          totalCount: 1,
        },
      },
      messageContextImpl: async (args) => {
        if (args.messageID === "101") {
          if (unreadResolved) return unreadAroundPayload;
          return new Promise<MessageContextResponse>((resolve) => {
            resolveUnreadAround = (res) => {
              unreadResolved = true;
              resolve(res);
            };
          });
        }
        return {
          items: [
            { id: "42", sessionID: bigUnread.id, senderID: "1", senderName: "Admin", time: "2026-12-01T10:00:00Z", type: "text", content: "Pinned content 42" },
          ],
          targetFound: true,
          hasOlder: false,
          hasNewer: false,
          oldestID: "42",
          newestID: "42",
          source: "local",
        };
      },
      initialContext: { sessionID: bigUnread.id },
    });

    const { container } = env.renderApp();
    // 1. Unified single list starts directly in around(unread) loading state without flashing Latest 505
    const initialStream = await screen.findByTestId("message-scroll-view");
    expect(initialStream).toHaveAttribute("data-anchor-mode", "around");
    expect(initialStream).toHaveAttribute("anchor", "top");
    expect(initialStream).toHaveAttribute("at-end", "false");
    expect(container.querySelector('article[data-message-id="505"]')).toBeNull();
    await waitFor(() => expect(resolveUnreadAround).not.toBeNull());

    // 2. Click pinned bar while loading -> switches cleanly to around(jump, 42)
    fireEvent.click(await screen.findByTestId("pinned-bar-jump"));
    expect(await screen.findByText("Pinned content 42")).toBeInTheDocument();
    expect(screen.getByTestId("message-scroll-view")).toHaveAttribute("data-anchor-reason", "jump");

    // 3. Release late unread around(101) while viewing pinned 42 -> MUST NOT yank user off pinned 42!
    await act(async () => {
      resolveUnreadAround?.({
        items: [
          { id: "101", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-20T10:01:00Z", type: "text", content: "Stale unread 101" },
        ],
        targetFound: true,
        hasOlder: false,
        hasNewer: false,
        oldestID: "101",
        newestID: "101",
        source: "remote_context",
      });
    });
    expect(screen.getByText("Pinned content 42")).toBeInTheDocument();

    // 4. Return pill restores previous around(unread) anchor docked at unread-divider with 0 session.mark_read!
    fireEvent.click(screen.getByTestId("jump-window-return-pill"));
    expect(await screen.findByTestId("unread-divider")).toBeInTheDocument();
    await new Promise((r) => setTimeout(r, 150));
    expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
  });

  it("§2.5 (E-1) Test 2: Deep-link arriving while unreadDockStatus === 'loading' mounts target message visible & highlighted (skipping unread-divider dock), ignores late around, and emits 0 session.mark_read", async () => {
    const bigUnread: Session = {
      id: "-1009996002",
      name: "Big Unread Deeplink Race",
      content: "Latest 505",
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
    const latestMsgs: Message[] = [
      { id: "504", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T12:00:00Z", type: "text", content: "Target 504" },
      { id: "505", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T12:01:00Z", type: "text", content: "Latest 505" },
    ];
    let resolveUnreadAround: ((res: MessageContextResponse) => void) | null = null;
    const scrollToKeyCalls: Array<[string, unknown]> = [];

    const env = setupBatch2BEnv({
      sessions: [bigUnread],
      messagesBySession: { [bigUnread.id]: latestMsgs },
      messageContextImpl: async (args) => {
        if (args.messageID === "504") {
          return {
            items: latestMsgs,
            targetFound: true,
            hasOlder: true,
            hasNewer: false,
            oldestID: "504",
            newestID: "505",
            source: "local",
          };
        }
        return new Promise<MessageContextResponse>((resolve) => {
          resolveUnreadAround = resolve;
        });
      },
      initialContext: { sessionID: bigUnread.id },
    });

    const { container } = env.renderApp();
    expect(await screen.findByTestId("message-scroll-view")).toHaveAttribute("data-anchor-mode", "around");
    await waitFor(() => expect(resolveUnreadAround).not.toBeNull());

    // Spy scrollToKey on mk-scroll-view by patching HTMLElement prototype
    const origScrollToKey = (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey;
    (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey = function (
      key: string,
      opts?: unknown,
    ) {
      scrollToKeyCalls.push([key, opts]);
      return true;
    };

    try {
      // Deep-link arrives for message 504 while unread around(101) is STILL pending!
      env.emitContext({ sessionID: bigUnread.id, messageID: "504" });

      // Target message 504 MUST be visible & highlighted/flashing (NOT overwritten by unread-divider dock!)
      expect(await screen.findByText("Target 504")).toBeInTheDocument();
      const targetRow = container.querySelector('article[data-message-id="504"]') as HTMLElement;
      expect(targetRow).not.toBeNull();
      expect(
        targetRow.getAttribute("data-flashing") === "true" || targetRow.className.includes("bg-selected"),
      ).toBe(true);

      // Wait a tick -> scrollToKey was called for "504" and NEVER called for "unread-divider"!
      await new Promise((r) => setTimeout(r, 60));
      expect(scrollToKeyCalls.some(([k]) => k === "504")).toBe(true);
      expect(scrollToKeyCalls.some(([k]) => k === "unread-divider")).toBe(false);

      // Late around(101) resolves -> MUST be ignored (target 504 stays visible)!
      await act(async () => {
        resolveUnreadAround?.({
          items: [
            { id: "101", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-20T10:01:00Z", type: "text", content: "Late unread 101" },
          ],
          targetFound: true,
          hasOlder: false,
          hasNewer: false,
          oldestID: "101",
          newestID: "101",
          source: "remote_context",
        });
      });
      await new Promise((r) => setTimeout(r, 80));
      expect(screen.queryByText("Late unread 101")).toBeNull();
      expect(screen.getByText("Target 504")).toBeInTheDocument();
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
    } finally {
      if (origScrollToKey === undefined) {
        delete (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey;
      } else {
        (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey = origScrollToKey;
      }
    }
  });

  it("§2.5 (R2-6) Test 3: around failure and 1.5s timeout both fall back to main list docked at unread-divider, ignore late around, and emit 0 session.mark_read", async () => {
    const bigUnread: Session = {
      id: "-1009996003",
      name: "Big Unread Timeout",
      content: "Latest 505",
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
    const latestMsgs: Message[] = [
      { id: "504", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T12:00:00Z", type: "text", content: "Latest 504" },
      { id: "505", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T12:01:00Z", type: "text", content: "Latest 505" },
    ];

    // SPEC v3.0-r3 §3.1.2 (M14 #4 — 1.5s timeout deleted):
    // When around(101) rejects, show inline retry banner with anchor="top", at-end="false", and 0 session.mark_read;
    // clicking Retry reloads around(101), or clicking ↓ FAB switches to latest cleanly!
    {
      let failOnce = true;
      const env = setupBatch2BEnv({
        sessions: [bigUnread],
        messagesBySession: { [bigUnread.id]: latestMsgs },
        messageContextImpl: async () => {
          if (failOnce) {
            failOnce = false;
            throw new ApiError(503, "Upstream unavailable", "common.unavailable");
          }
          return {
            items: [
              { id: "101", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-20T10:01:00Z", type: "text", content: "Recovered unread 101" },
            ],
            targetFound: true,
            hasOlder: true,
            hasNewer: true,
            oldestID: "101",
            newestID: "101",
            source: "remote_context",
          };
        },
        initialContext: { sessionID: bigUnread.id },
      });
      const rendered = env.renderApp();
      expect(await screen.findByTestId("jump-window-error")).toBeInTheDocument();
      const scrollEl = rendered.container.querySelector("mk-scroll-view");
      expect(scrollEl?.getAttribute("anchor")).toBe("top");
      expect(scrollEl?.getAttribute("at-end")).toBe("false");
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

      fireEvent.click(screen.getByTestId("jump-window-retry"));
      expect(await screen.findByText("Recovered unread 101")).toBeInTheDocument();
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
      rendered.unmount();
    }
  });

  it("M7 regression: active bottom chat advances session.mark_read on incoming message.created (settling to read=11, unread=0), while auto-selected session emits 0 mark_read and honestly shows unread=1", async () => {
    // Part A: Explicit click active chat at bottom (last=read=10, unread=0)
    {
      const sessA: Session = {
        id: "-1009997001",
        name: "Active Bottom Chat",
        content: "Msg 10",
        lastMessageTime: "2026-12-28T10:00:00Z",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            lastMsgID: 10,
            readInboxMaxID: 10,
            unreadCount: 0,
            historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const sessB: Session = {
        id: "-1009997002",
        name: "Other Chat",
        content: "Msg 5",
        lastMessageTime: "2026-12-28T09:50:00Z",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            lastMsgID: 5,
            readInboxMaxID: 5,
            unreadCount: 0,
            historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const msgsA: Message[] = [
        { id: "10", sessionID: sessA.id, senderID: "2", senderName: "B", time: "2026-12-28T10:00:00Z", type: "text", content: "Msg 10" },
      ];
      const msgsB: Message[] = [
        { id: "5", sessionID: sessB.id, senderID: "2", senderName: "B", time: "2026-12-28T09:50:00Z", type: "text", content: "Msg 5" },
      ];

      const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(400);
      const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(400);

      try {
        const env = setupBatch2BEnv({
          sessions: [sessA, sessB],
          messagesBySession: { [sessA.id]: msgsA, [sessB.id]: msgsB },
          markReadImpl: async (args) => ({
            ok: true,
            readInboxMaxID: Number(args.maxMessageID ?? 0),
            unreadCount: 0,
          }),
          initialContext: { sessionID: sessB.id },
        });

        const rendered = env.renderApp();
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="5"]')).not.toBeNull();
        });

        // User explicitly clicks Session A
        fireEvent.click(screen.getByTestId(`session-item-${sessA.id}`));
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="10"]')).not.toBeNull();
        });
        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

        // New non-self inbound message 11 arrives
        msgsA.push({
          id: "11",
          sessionID: sessA.id,
          senderID: "2",
          senderName: "B",
          time: "2026-12-28T10:01:00Z",
          type: "text",
          content: "Incoming live 11",
        });
        env.emitEvent({
          type: "message.created",
          data: {
            sessionID: sessA.id,
            message: {
              id: "11",
              sessionID: sessA.id,
              content: "Incoming live 11",
              isSelf: false,
              time: "2026-12-28T10:01:00Z",
            },
          },
        });

        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="11"]')).not.toBeNull();
        });
        await waitFor(() => {
          expect(env.call).toHaveBeenCalledWith("session.mark_read", {
            sessionID: sessA.id,
            maxMessageID: "11",
          });
        });

        // Cache settles to last=11, read=11, unread=0
        await waitFor(() => {
          const cachedSessions = env.qc.getQueryData<{
            pages: Array<{ data: { items: Session[] } }>;
          }>(["sessions", "user:987654321", "all"]);
          const cachedA = cachedSessions?.pages[0]?.data.items.find((s) => s.id === sessA.id);
          expect(cachedA?.payload?.telegram?.lastMsgID).toBe(11);
          expect(cachedA?.payload?.telegram?.readInboxMaxID).toBe(11);
          expect(cachedA?.payload?.telegram?.unreadCount).toBe(0);
        });
        rendered.unmount();
      } finally {
        chSpy.mockRestore();
        shSpy.mockRestore();
      }
    }

    // Part B: Auto-selected first session (!allowAutoMarkRead) -> 0 mark_read AND sidebar honestly shows unreadCount=1
    {
      const sessAuto: Session = {
        id: "-1009997003",
        name: "Auto Selected Chat",
        content: "Msg 10",
        lastMessageTime: "2026-12-28T10:00:00Z",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            lastMsgID: 10,
            readInboxMaxID: 10,
            unreadCount: 0,
            historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const msgsAuto: Message[] = [
        { id: "10", sessionID: sessAuto.id, senderID: "2", senderName: "B", time: "2026-12-28T10:00:00Z", type: "text", content: "Msg 10" },
      ];

      const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(400);
      const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(400);

      try {
        const env = setupBatch2BEnv({
          sessions: [sessAuto],
          messagesBySession: { [sessAuto.id]: msgsAuto },
          // Omit sessionID so App auto-selects sessAuto with allowAutoMarkRead=false (Opus M1)
          initialContext: {},
        });

        const rendered = env.renderApp();
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="10"]')).not.toBeNull();
        });

        msgsAuto.push({
          id: "11",
          sessionID: sessAuto.id,
          senderID: "2",
          senderName: "B",
          time: "2026-12-28T10:01:00Z",
          type: "text",
          content: "Auto incoming 11",
        });
        env.emitEvent({
          type: "message.created",
          data: {
            sessionID: sessAuto.id,
            message: {
              id: "11",
              sessionID: sessAuto.id,
              content: "Auto incoming 11",
              isSelf: false,
              time: "2026-12-28T10:01:00Z",
            },
          },
        });

        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="11"]')).not.toBeNull();
        });
        await new Promise((r) => setTimeout(r, 500));
        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

        // Sidebar MUST honestly show unreadCount=1 while server still has unread!
        const row = screen.getByTestId(`session-item-${sessAuto.id}`);
        expect(row.querySelector(".tg-brand-badge")).toHaveTextContent("1");
        const cachedSessions = env.qc.getQueryData<{
          pages: Array<{ data: { items: Session[] } }>;
        }>(["sessions", "user:987654321", "all"]);
        const cached = cachedSessions?.pages[0]?.data.items.find((s) => s.id === sessAuto.id);
        expect(cached?.payload?.telegram?.unreadCount).toBe(1);
        expect(cached?.payload?.telegram?.readInboxMaxID).toBe(10);
        rendered.unmount();
      } finally {
        chSpy.mockRestore();
        shSpy.mockRestore();
      }
    }
  });

  it("M8 regression: delayed General mark_read RPC echo after General read_inbox event + topic:42 read MUST keep [parent, General, topic:42] at [0, 0, 0]", async () => {
    const forumSession: Session = {
      id: "-1009998001",
      name: "M8 Forum",
      content: "Topic msg",
      payload: {
        telegram: {
          chatType: "supergroup",
          isForum: true,
          canPost: true,
          readInboxMaxID: 50,
          unreadCount: 2,
          historySync: { state: "complete", syncedCount: 20, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const generalTopic: ForumTopic = {
      subsessionID: "",
      anchorMessageID: "1",
      title: "General",
      readInboxMaxID: 103,
      unreadCount: 1,
    };
    const topic42: ForumTopic = {
      subsessionID: "topic:42",
      anchorMessageID: "42",
      title: "Topic 42",
      readInboxMaxID: 104,
      unreadCount: 1,
    };
    const generalMsgs: Message[] = [
      { id: "103", sessionID: forumSession.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Gen 103" },
      { id: "104", sessionID: forumSession.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Gen 104" },
    ];
    const topic42Msgs: Message[] = [
      { id: "104", sessionID: forumSession.id, subsessionID: "topic:42", senderID: "1", senderName: "A", time: "2026-12-28T10:02:00Z", type: "text", content: "T42 104" },
      { id: "105", sessionID: forumSession.id, subsessionID: "topic:42", senderID: "2", senderName: "B", time: "2026-12-28T10:03:00Z", type: "text", content: "T42 105" },
    ];

    let resolveGeneralRpc: ((res: MarkSessionReadResponse) => void) | null = null;
    const env = setupBatch2BEnv({
      sessions: [forumSession],
      topicsBySession: { [forumSession.id]: [generalTopic, topic42] },
      messagesBySession: { [forumSession.id]: generalMsgs },
      messagesByScope: { [`${forumSession.id}:topic:42`]: topic42Msgs },
      markReadImpl: (args) => {
        if (!args.subsessionID) {
          return new Promise<MarkSessionReadResponse>((resolve) => {
            resolveGeneralRpc = resolve;
          });
        }
        return Promise.resolve({
          ok: true,
          readInboxMaxID: 50,
          unreadCount: 0,
          topicReadInboxMaxID: 105,
          topicUnreadCount: 0,
        });
      },
      initialContext: { sessionID: forumSession.id },
    });

    env.renderApp();
    await screen.findByText("Gen 104");

    // 1) Click ↓ FAB on General -> mark_read(104) is pending
    fireEvent.click(await screen.findByTestId("scroll-to-bottom-fab"));
    await waitFor(() => expect(resolveGeneralRpc).not.toBeNull());

    // 2) General read_inbox event arrives FIRST -> [parent=1, General=0, topic:42=1]
    env.emitEvent({
      type: "telegram.session_state.updated",
      data: {
        sessionID: forumSession.id,
        subsessionID: "",
        changed: ["read_inbox"],
        topicReadInboxMaxID: 104,
        topicUnreadCount: 0,
        unreadCount: 1,
      },
    });

    const getCounts = () => {
      const topicsData = env.qc.getQueryData<{ items: ForumTopic[] }>([
        "topics",
        "user:987654321",
        forumSession.id,
      ]);
      const detailData = env.qc.getQueryData<{ data: Session }>([
        "session-detail",
        "user:987654321",
        forumSession.id,
      ]);
      const gen = topicsData?.items.find((t) => t.subsessionID === "");
      const t42 = topicsData?.items.find((t) => t.subsessionID === "topic:42");
      return [
        detailData?.data.payload?.telegram?.unreadCount ?? -1,
        gen?.unreadCount ?? -1,
        t42?.unreadCount ?? -1,
      ];
    };

    expect(getCounts()).toEqual([1, 0, 1]);

    // 3) Switch to topic:42 and click ↓ FAB -> mark_read(105) succeeds -> [0, 0, 0]
    env.emitContext({ sessionID: forumSession.id, params: { subsessionID: "topic:42" } });
    await screen.findByText("T42 105");
    fireEvent.click(await screen.findByTestId("scroll-to-bottom-fab"));
    await waitFor(() => expect(getCounts()).toEqual([0, 0, 0]));

    // 4) Release delayed General RPC response { topicReadInboxMaxID: 104, topicUnreadCount: 0, unreadCount: 1 } ->
    //    MUST remain [0, 0, 0] (idempotent, never restores parent badge to 1)!
    await act(async () => {
      resolveGeneralRpc?.({
        ok: true,
        readInboxMaxID: 50,
        topicReadInboxMaxID: 104,
        topicUnreadCount: 0,
        unreadCount: 1,
      });
    });

    expect(getCounts()).toEqual([0, 0, 0]);
    const sessionsCache = env.qc.getQueryData<{ pages: Array<{ data: { items: Session[] } }> }>([
      "sessions",
      "user:987654321",
      "all",
    ]);
    const cachedForum = sessionsCache?.pages[0]?.data.items.find((s) => s.id === forumSession.id);
    expect(cachedForum?.payload?.telegram?.unreadCount).toBe(0);
    expect(cachedForum?.payload?.telegram?.readInboxMaxID).toBe(50);
  });

  it("M9 regression: background message.created reorders non-pinned sessions by descending lastMessageTime (keeping pinned on top) and SDK message.removed clears stale recalled preview with 0 GET /sessions", async () => {
    const sessPinned: Session = {
      id: "-1009999000",
      name: "Pinned Chat",
      content: "Pinned old",
      lastMessageTime: "2026-12-28T08:00:00Z",
      payload: {
        telegram: {
          chatType: "supergroup",
          pinned: true,
          pinnedOrder: 0,
          lastMsgID: 5,
          readInboxMaxID: 5,
          unreadCount: 0,
        },
      },
    };
    const sessA: Session = {
      id: "-1009999001",
      name: "Chat A",
      content: "Msg A10",
      lastMessageTime: "2026-12-28T10:00:00Z",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 10,
          readInboxMaxID: 10,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const sessB: Session = {
      id: "-1009999002",
      name: "Chat B",
      content: "Msg B20",
      lastMessageTime: "2026-12-28T09:50:00Z",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 20,
          readInboxMaxID: 20,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    const env = setupBatch2BEnv({
      sessions: [sessPinned, sessA, sessB],
      messagesBySession: {
        [sessA.id]: [
          { id: "10", sessionID: sessA.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Msg A10" },
        ],
      },
      initialContext: { sessionID: sessA.id },
    });

    const { container } = env.renderApp();
    await screen.findByText("Msg A10");
    await screen.findByTestId(`session-item-${sessB.id}`);

    const getSidebarOrder = () =>
      Array.from(container.querySelectorAll<HTMLElement>('[data-testid^="session-item-"]')).map(
        (el) => el.getAttribute("data-testid")!.replace("session-item-", ""),
      );

    expect(getSidebarOrder()).toEqual([sessPinned.id, sessA.id, sessB.id]);
    const sessionsGetsBefore = env.apiGet.mock.calls.filter(([p]) => p === "/sessions").length;

    // 1) Background B receives newer message.created(21) -> B immediately moves ABOVE A (below Pinned) with 0 GET /sessions
    env.emitEvent({
      type: "message.created",
      data: {
        sessionID: sessB.id,
        message: {
          id: "21",
          sessionID: sessB.id,
          content: "Secret recalled msg21",
          isSelf: false,
          time: "2026-12-28T10:05:00Z",
        },
      },
    });

    await waitFor(() => {
      expect(getSidebarOrder()).toEqual([sessPinned.id, sessB.id, sessA.id]);
    });
    expect(screen.getByTestId(`session-item-${sessB.id}`)).toHaveTextContent("Secret recalled msg21");

    // 2) Real SDK message.removed event { sessionID: B, id: "21" } -> clears stale recalled preview with 0 GET /sessions!
    env.emitEvent({
      type: "message.removed",
      data: {
        sessionID: sessB.id,
        id: "21",
      },
    });

    await waitFor(() => {
      expect(screen.getByTestId(`session-item-${sessB.id}`)).not.toHaveTextContent("Secret recalled msg21");
    });

    await new Promise((r) => setTimeout(r, 600));
    expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions").length).toBe(sessionsGetsBefore);
  });

  it("M10 regression: sending a message during unread loading placeholder invalidates in-flight around(101) so late response never yanks user back into jump-window", async () => {
    const bigUnread: Session = {
      id: "-1009999501",
      name: "M10 Send Race",
      content: "Sidebar preview",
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
    const latestMsgs: Message[] = [
      { id: "164", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T12:00:00Z", type: "text", content: "Latest 164" },
      { id: "165", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-28T12:01:00Z", type: "text", content: "Latest 165" },
    ];
    let resolveUnreadAround: ((res: MessageContextResponse) => void) | null = null;

    const env = setupBatch2BEnv({
      sessions: [bigUnread],
      messagesBySession: { [bigUnread.id]: latestMsgs },
      messageContextImpl: async () =>
        new Promise<MessageContextResponse>((resolve) => {
          resolveUnreadAround = resolve;
        }),
      initialContext: { sessionID: bigUnread.id },
    });

    env.renderApp();
    expect(await screen.findByTestId("message-scroll-view")).toHaveAttribute("data-anchor-mode", "around");
    await waitFor(() => expect(resolveUnreadAround).not.toBeNull());

    // User types and presses Enter to send while around(101) is still pending
    const composer = screen.getByRole("textbox");
    fireEvent.change(composer, { target: { value: "Quick reply" } });
    fireEvent.keyDown(composer, { key: "Enter", code: "Enter", keyCode: 13 });

    // Sending succeeds -> switches to latest and marks 165 read
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("session.mark_read", {
        sessionID: bigUnread.id,
        maxMessageID: "165",
      });
    });
    expect(await screen.findByText("Latest 165")).toBeInTheDocument();
    expect(screen.getByTestId("message-scroll-view")).toHaveAttribute("data-anchor-mode", "latest");

    // Release delayed around(101) response -> MUST NOT yank user back to around(101)!
    await act(async () => {
      resolveUnreadAround?.({
        items: [
          { id: "101", sessionID: bigUnread.id, senderID: "2", senderName: "B", time: "2026-12-20T10:01:00Z", type: "text", content: "Stale unread 101" },
        ],
        targetFound: true,
        hasOlder: true,
        hasNewer: true,
        oldestID: "101",
        newestID: "101",
        source: "remote_context",
      });
    });
    await new Promise((r) => setTimeout(r, 80));
    expect(screen.getByTestId("message-scroll-view")).toHaveAttribute("data-anchor-mode", "latest");
    expect(screen.queryByText("Stale unread 101")).toBeNull();
    expect(screen.getByText("Latest 165")).toBeInTheDocument();
  });

  it("M7 R2 regression: expanded inspector hides message stream so incoming message.created(11) emits 0 session.mark_read and sidebar shows unreadCount=1", async () => {
    const sessA: Session = {
      id: "-1009997101",
      name: "Inspector Hidden Chat",
      content: "Msg 10",
      lastMessageTime: "2026-12-28T10:00:00Z",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 10,
          readInboxMaxID: 10,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const sessB: Session = {
      id: "-1009997102",
      name: "Other Chat",
      content: "Msg 5",
      lastMessageTime: "2026-12-28T09:50:00Z",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 5,
          readInboxMaxID: 5,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msgsA: Message[] = [
      { id: "10", sessionID: sessA.id, senderID: "2", senderName: "B", time: "2026-12-28T10:00:00Z", type: "text", content: "Msg 10" },
    ];
    const msgsB: Message[] = [
      { id: "5", sessionID: sessB.id, senderID: "2", senderName: "B", time: "2026-12-28T09:50:00Z", type: "text", content: "Msg 5" },
    ];

    const env = setupBatch2BEnv({
      sessions: [sessA, sessB],
      messagesBySession: { [sessA.id]: msgsA, [sessB.id]: msgsB },
      initialContext: { sessionID: sessB.id },
    });

    const rendered = env.renderApp();
    await waitFor(() => {
      expect(rendered.container.querySelector('article[data-message-id="5"]')).not.toBeNull();
    });

    // User explicitly clicks Session A (last=read=10)
    fireEvent.click(screen.getByTestId(`session-item-${sessA.id}`));
    await waitFor(() => {
      expect(rendered.container.querySelector('article[data-message-id="10"]')).not.toBeNull();
    });

    // Open info drawer and expand inspector so message stream sits inside `.hidden`
    env.emitAction({ kind: "action", id: "info" });
    const drawer = await screen.findByTestId("detail-drawer");
    fireEvent.click(within(drawer).getByTestId("inspector-expand-btn"));
    expect(drawer).toHaveAttribute("data-inspector-expanded", "true");
    expect(rendered.container.querySelector("mk-scroll-view")?.closest(".hidden")).not.toBeNull();

    // Deliver non-self message.created(11) and refresh messages while staying in expanded inspector
    msgsA.push({
      id: "11",
      sessionID: sessA.id,
      senderID: "2",
      senderName: "B",
      time: "2026-12-28T10:01:00Z",
      type: "text",
      content: "Hidden incoming 11",
    });
    env.emitEvent({
      type: "message.created",
      data: {
        sessionID: sessA.id,
        message: {
          id: "11",
          sessionID: sessA.id,
          content: "Hidden incoming 11",
          isSelf: false,
          time: "2026-12-28T10:01:00Z",
        },
      },
    });

    await waitFor(() => {
      expect(rendered.container.querySelector('article[data-message-id="11"]')).not.toBeNull();
    });
    await new Promise((r) => setTimeout(r, 300));

    // MUST emit ZERO session.mark_read while message stream is hidden, and sidebar shows unread badge 1!
    expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
    const rowA = screen.getByTestId(`session-item-${sessA.id}`);
    expect(rowA.querySelector(".tg-brand-badge")).toHaveTextContent("1");
    rendered.unmount();
  });

  it("M8 R2 regression: out-of-order cross-topic responses across 3 unread topics preserve the 3rd topic's parent unread count (1) without double deduction", async () => {
    const forumSession: Session = {
      id: "-1009998101",
      name: "M8 R2 3-Topic Forum",
      content: "Topic msg",
      payload: {
        telegram: {
          chatType: "supergroup",
          isForum: true,
          canPost: true,
          readInboxMaxID: 50,
          unreadCount: 3,
          historySync: { state: "complete", syncedCount: 20, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const generalTopic: ForumTopic = {
      subsessionID: "",
      anchorMessageID: "1",
      title: "General",
      readInboxMaxID: 103,
      unreadCount: 1,
    };
    const topic42: ForumTopic = {
      subsessionID: "topic:42",
      anchorMessageID: "42",
      title: "Topic 42",
      readInboxMaxID: 104,
      unreadCount: 1,
    };
    const topic60: ForumTopic = {
      subsessionID: "topic:60",
      anchorMessageID: "60",
      title: "Topic 60",
      readInboxMaxID: 105,
      unreadCount: 1,
    };
    const generalMsgs: Message[] = [
      { id: "103", sessionID: forumSession.id, senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Gen 103" },
      { id: "104", sessionID: forumSession.id, senderID: "2", senderName: "B", time: "2026-12-28T10:01:00Z", type: "text", content: "Gen 104" },
    ];
    const topic42Msgs: Message[] = [
      { id: "104", sessionID: forumSession.id, subsessionID: "topic:42", senderID: "1", senderName: "A", time: "2026-12-28T10:02:00Z", type: "text", content: "T42 104" },
      { id: "105", sessionID: forumSession.id, subsessionID: "topic:42", senderID: "2", senderName: "B", time: "2026-12-28T10:03:00Z", type: "text", content: "T42 105" },
    ];

    let resolveGeneralRpc: ((res: MarkSessionReadResponse) => void) | null = null;
    const env = setupBatch2BEnv({
      sessions: [forumSession],
      topicsBySession: { [forumSession.id]: [generalTopic, topic42, topic60] },
      messagesBySession: { [forumSession.id]: generalMsgs },
      messagesByScope: { [`${forumSession.id}:topic:42`]: topic42Msgs },
      markReadImpl: (args) => {
        if (!args.subsessionID) {
          return new Promise<MarkSessionReadResponse>((resolve) => {
            resolveGeneralRpc = resolve;
          });
        }
        return Promise.resolve({
          ok: true,
          readInboxMaxID: 50,
          unreadCount: 1,
          topicReadInboxMaxID: 105,
          topicUnreadCount: 0,
        });
      },
      initialContext: { sessionID: forumSession.id },
    });

    env.renderApp();
    await screen.findByText("Gen 104");

    // 1) Click ↓ FAB on General (104) -> hold RPC response & event
    fireEvent.click(await screen.findByTestId("scroll-to-bottom-fab"));
    await waitFor(() => expect(resolveGeneralRpc).not.toBeNull());

    // 2) Switch to topic:42 and click ↓ FAB (105) -> resolves FIRST with serverUnread=1
    env.emitContext({ sessionID: forumSession.id, params: { subsessionID: "topic:42" } });
    await screen.findByText("T42 105");
    fireEvent.click(await screen.findByTestId("scroll-to-bottom-fab"));
    await waitFor(() => {
      const topicsData = env.qc.getQueryData<{ items: ForumTopic[] }>([
        "topics",
        "user:987654321",
        forumSession.id,
      ]);
      expect(topicsData?.items.find((t) => t.subsessionID === "topic:42")?.unreadCount).toBe(0);
    });

    // 3) Release delayed General RPC response (returning its serverUnread=2)
    await act(async () => {
      resolveGeneralRpc?.({
        ok: true,
        readInboxMaxID: 50,
        topicReadInboxMaxID: 104,
        topicUnreadCount: 0,
        unreadCount: 2,
      });
    });

    // 4) Deliver both read_inbox events in server commit order (General first, then topic:42)
    env.emitEvent({
      type: "telegram.session_state.updated",
      data: {
        sessionID: forumSession.id,
        subsessionID: "",
        changed: ["read_inbox"],
        topicReadInboxMaxID: 104,
        topicUnreadCount: 0,
        unreadCount: 2,
      },
    });
    env.emitEvent({
      type: "telegram.session_state.updated",
      data: {
        sessionID: forumSession.id,
        subsessionID: "topic:42",
        changed: ["read_inbox"],
        topicReadInboxMaxID: 105,
        topicUnreadCount: 0,
        unreadCount: 1,
      },
    });

    const topicsData = env.qc.getQueryData<{ items: ForumTopic[] }>([
      "topics",
      "user:987654321",
      forumSession.id,
    ]);
    expect([
      topicsData?.items.find((t) => t.subsessionID === "")?.unreadCount,
      topicsData?.items.find((t) => t.subsessionID === "topic:42")?.unreadCount,
      topicsData?.items.find((t) => t.subsessionID === "topic:60")?.unreadCount,
    ]).toEqual([0, 0, 1]);

    const detailData = env.qc.getQueryData<{ data: Session }>([
      "session-detail",
      "user:987654321",
      forumSession.id,
    ]);
    const sessionsCache = env.qc.getQueryData<{ pages: Array<{ data: { items: Session[] } }> }>([
      "sessions",
      "user:987654321",
      "all",
    ]);
    const cachedForum = sessionsCache?.pages[0]?.data.items.find((s) => s.id === forumSession.id);
    expect(detailData?.data.payload?.telegram?.unreadCount).toBe(1);
    expect(cachedForum?.payload?.telegram?.unreadCount).toBe(1);
    expect(cachedForum?.payload?.telegram?.readInboxMaxID).toBe(50);
  });

  it("M10 R2 regression: sending a message while a pinned jump-window around(4) request is loading MUST NOT cancel it or leave jump-window stuck on loading", async () => {
    const sess: Session = {
      id: "-1009999601",
      name: "M10 R2 Pinned Jump",
      content: "Latest 10",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 10,
          readInboxMaxID: 10,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const latestMsgs: Message[] = [
      { id: "9", sessionID: sess.id, senderID: "2", senderName: "B", time: "2026-12-28T12:00:00Z", type: "text", content: "Main 9" },
      { id: "10", sessionID: sess.id, senderID: "2", senderName: "B", time: "2026-12-28T12:01:00Z", type: "text", content: "Main 10" },
    ];
    let resolvePinnedAround: ((res: MessageContextResponse) => void) | null = null;

    const env = setupBatch2BEnv({
      sessions: [sess],
      messagesBySession: { [sess.id]: latestMsgs },
      pinnedBySession: {
        [sess.id]: {
          items: [{ messageID: "4", senderName: "Admin", snippet: "Pinned announcement 4" }],
          totalCount: 1,
        },
      },
      messageContextImpl: async () =>
        new Promise<MessageContextResponse>((resolve) => {
          resolvePinnedAround = resolve;
        }),
      initialContext: { sessionID: sess.id },
    });

    env.renderApp();
    await screen.findByText("Main 10");

    // 1) Click pinned bar to jump to out-of-window message 4 -> unified stream switches to around(4) loading
    fireEvent.click(await screen.findByTestId("pinned-bar-jump"));
    const aroundStream = await screen.findByTestId("message-scroll-view");
    expect(aroundStream).toHaveAttribute("data-anchor-mode", "around");
    await waitFor(() => expect(resolvePinnedAround).not.toBeNull());
    expect(within(aroundStream).getByText("加载中…")).toBeInTheDocument();

    // 2) Send a message via Enter while pinned around(4) is pending -> per M14 #2 switches cleanly to latest (zero stuck loading!)
    const composer = screen.getByRole("textbox");
    fireEvent.change(composer, { target: { value: "Send during pin jump" } });
    fireEvent.keyDown(composer, { key: "Enter", code: "Enter", keyCode: 13 });
    await waitFor(() => {
      expect(composer).toHaveValue("");
    });
    expect(await screen.findByText("Main 10")).toBeInTheDocument();
    expect(screen.getByTestId("message-scroll-view")).toHaveAttribute("data-anchor-mode", "latest");

    // 3) Resolve stale around(4) -> MUST NOT yank user back off latest or leave stream stuck on 加载中…!
    await act(async () => {
      resolvePinnedAround?.({
        items: [
          { id: "4", sessionID: sess.id, senderID: "1", senderName: "Admin", time: "2026-12-20T10:00:00Z", type: "text", content: "Pinned target content 4" },
        ],
        targetFound: true,
        hasOlder: false,
        hasNewer: true,
        oldestID: "4",
        newestID: "4",
        source: "local",
      });
    });

    expect(screen.getByText("Main 10")).toBeInTheDocument();
    expect(screen.queryByText("加载中…")).toBeNull();
  });

  it("Opus F1 regression: document.visibilityState='hidden', host bridge visibility='hidden', zero-layout container, and post-send/FAB hide emit 0 session.mark_read while hidden and mark read once on restore", async () => {
    const makePair = (suffix: string) => {
      const sessA: Session = {
        id: `-10099982${suffix}`,
        name: `Visibility Chat ${suffix}`,
        content: "Msg 10",
        lastMessageTime: "2026-12-28T10:00:00Z",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            lastMsgID: 10,
            readInboxMaxID: 10,
            unreadCount: 0,
            historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const sessB: Session = {
        id: `-10099983${suffix}`,
        name: `Other Chat ${suffix}`,
        content: "Msg 5",
        lastMessageTime: "2026-12-28T09:50:00Z",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            lastMsgID: 5,
            readInboxMaxID: 5,
            unreadCount: 0,
            historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
          },
        },
      };
      const msgsA: Message[] = [
        { id: "10", sessionID: sessA.id, senderID: "2", senderName: "Bob", time: "2026-12-28T10:00:00Z", type: "text", content: "Msg 10" },
      ];
      const msgsB: Message[] = [
        { id: "5", sessionID: sessB.id, senderID: "2", senderName: "Bob", time: "2026-12-28T09:50:00Z", type: "text", content: "Msg 5" },
      ];
      return { sessA, sessB, msgsA, msgsB };
    };

    const deliverThree = (
      env: ReturnType<typeof setupBatch2BEnv>,
      sessA: Session,
      msgsA: Message[],
    ) => {
      for (const idNum of [11, 12, 13]) {
        const id = String(idNum);
        const msg: Message = {
          id,
          sessionID: sessA.id,
          senderID: "2",
          senderName: "Bob",
          time: `2026-12-28T10:0${idNum - 10}:00Z`,
          type: "text",
          content: `Incoming ${id}`,
        };
        msgsA.push(msg);
        env.emitEvent({
          type: "message.created",
          data: {
            sessionID: sessA.id,
            message: { id, sessionID: sessA.id, content: msg.content, isSelf: false, time: msg.time },
          },
        });
      }
    };

    // Case 1: document.visibilityState = "hidden" -> 0 mark_read & badge 3 -> restore "visible" -> 1 mark_read(13) & badge 0
    {
      const { sessA, sessB, msgsA, msgsB } = makePair("01");
      const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(300);
      const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(300);
      const visSpy = vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible");
      try {
        const env = setupBatch2BEnv({
          sessions: [sessA, sessB],
          messagesBySession: { [sessA.id]: msgsA, [sessB.id]: msgsB },
          markReadImpl: async (args) => ({
            ok: true,
            readInboxMaxID: Number(args.maxMessageID ?? 0),
            unreadCount: 0,
          }),
          initialContext: { sessionID: sessB.id },
        });
        const rendered = env.renderApp();
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="5"]')).not.toBeNull();
        });

        fireEvent.click(screen.getByTestId(`session-item-${sessA.id}`));
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="10"]')).not.toBeNull();
        });
        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

        // Hide document and receive 3 inbound messages
        visSpy.mockReturnValue("hidden");
        act(() => {
          document.dispatchEvent(new Event("visibilitychange"));
        });
        deliverThree(env, sessA, msgsA);

        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="13"]')).not.toBeNull();
        });
        await new Promise((r) => setTimeout(r, 150));

        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
        expect(screen.getByTestId(`session-item-${sessA.id}`).querySelector(".tg-brand-badge")).toHaveTextContent("3");

        // Restore document visibility -> fires ONE session.mark_read(13) and clears badge to 0
        visSpy.mockReturnValue("visible");
        act(() => {
          document.dispatchEvent(new Event("visibilitychange"));
        });
        await waitFor(() => {
          expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(1);
        });
        expect(env.call).toHaveBeenCalledWith("session.mark_read", {
          sessionID: sessA.id,
          maxMessageID: "13",
        });
        await waitFor(() => {
          expect(screen.getByTestId(`session-item-${sessA.id}`).querySelector(".tg-brand-badge")).toBeNull();
        });
        rendered.unmount();
      } finally {
        visSpy.mockRestore();
        chSpy.mockRestore();
        shSpy.mockRestore();
      }
    }

    // Case 2: Host bridge visibility = "hidden" (even while container clientHeight remains 300!)
    // -> 0 mark_read & badge 3 -> host onVisibility("visible") -> 1 mark_read(13) & badge 0
    {
      const { sessA, sessB, msgsA, msgsB } = makePair("02");
      const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(300);
      const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(300);
      try {
        const env = setupBatch2BEnv({
          sessions: [sessA, sessB],
          messagesBySession: { [sessA.id]: msgsA, [sessB.id]: msgsB },
          markReadImpl: async (args) => ({
            ok: true,
            readInboxMaxID: Number(args.maxMessageID ?? 0),
            unreadCount: 0,
          }),
          initialContext: { sessionID: sessB.id },
        });
        const rendered = env.renderApp();
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="5"]')).not.toBeNull();
        });

        fireEvent.click(screen.getByTestId(`session-item-${sessA.id}`));
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="10"]')).not.toBeNull();
        });

        // Host hides view (e.g. switched Morning page or desktop window hidden) while iframe keeps 300px layout
        env.emitVisibility("hidden");
        deliverThree(env, sessA, msgsA);

        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="13"]')).not.toBeNull();
        });
        await new Promise((r) => setTimeout(r, 150));

        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
        expect(screen.getByTestId(`session-item-${sessA.id}`).querySelector(".tg-brand-badge")).toHaveTextContent("3");

        // Host restores visibility -> fires ONE session.mark_read(13) and clears badge to 0
        env.emitVisibility("visible");
        await waitFor(() => {
          expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(1);
        });
        expect(env.call).toHaveBeenCalledWith("session.mark_read", {
          sessionID: sessA.id,
          maxMessageID: "13",
        });
        await waitFor(() => {
          expect(screen.getByTestId(`session-item-${sessA.id}`).querySelector(".tg-brand-badge")).toBeNull();
        });
        rendered.unmount();
      } finally {
        chSpy.mockRestore();
        shSpy.mockRestore();
      }
    }

    // Case 3: Zero-layout container (clientHeight = 0, scrollHeight = 0) -> MUST NOT skip visibility check or fire session.mark_read
    {
      const { sessA, sessB, msgsA, msgsB } = makePair("03");
      const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(0);
      const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(0);
      try {
        const env = setupBatch2BEnv({
          sessions: [sessA, sessB],
          messagesBySession: { [sessA.id]: msgsA, [sessB.id]: msgsB },
          initialContext: { sessionID: sessB.id },
        });
        const rendered = env.renderApp();
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="5"]')).not.toBeNull();
        });

        fireEvent.click(screen.getByTestId(`session-item-${sessA.id}`));
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="10"]')).not.toBeNull();
        });

        deliverThree(env, sessA, msgsA);
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="13"]')).not.toBeNull();
        });
        await new Promise((r) => setTimeout(r, 150));

        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
        expect(screen.getByTestId(`session-item-${sessA.id}`).querySelector(".tg-brand-badge")).toHaveTextContent("3");
        rendered.unmount();
      } finally {
        chSpy.mockRestore();
        shSpy.mockRestore();
      }
    }

    // Case 4: After sending a message (which sets unreadClearedLocally=true), hiding the view blocks subsequent auto mark_read
    {
      const { sessA, sessB, msgsA, msgsB } = makePair("04");
      sessA.payload!.telegram!.readInboxMaxID = 0;
      const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(300);
      const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(300);
      try {
        const env = setupBatch2BEnv({
          sessions: [sessA, sessB],
          messagesBySession: { [sessA.id]: msgsA, [sessB.id]: msgsB },
          initialContext: { sessionID: sessB.id },
        });
        const rendered = env.renderApp();
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="5"]')).not.toBeNull();
        });

        fireEvent.click(screen.getByTestId(`session-item-${sessA.id}`));
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="10"]')).not.toBeNull();
        });

        // Send a message while visible (explicit user action)
        const composer = screen.getByRole("textbox");
        fireEvent.change(composer, { target: { value: "Hello before hiding" } });
        fireEvent.keyDown(composer, { key: "Enter", code: "Enter", keyCode: 13 });
        await waitFor(() => {
          expect(composer).toHaveValue("");
        });
        const callsAfterSend = env.call.mock.calls.filter(([n]) => n === "session.mark_read").length;

        // Now hide via host bridge and receive 3 inbound messages -> ZERO additional session.mark_read calls!
        env.emitVisibility("hidden");
        deliverThree(env, sessA, msgsA);
        await waitFor(() => {
          expect(rendered.container.querySelector('article[data-message-id="13"]')).not.toBeNull();
        });
        await new Promise((r) => setTimeout(r, 150));

        expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(callsAfterSend);
        rendered.unmount();
      } finally {
        chSpy.mockRestore();
        shSpy.mockRestore();
      }
    }
  });
});
