import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { BroadcastCard } from "./components/BroadcastCard";
import { MessageItem } from "./components/MessageItem";
import { ReplyBlock } from "./components/ReplyBlock";
import { HostContextProvider } from "./bridge/host-context";
import { AvatarOverridesProvider } from "./hooks/useAvatarOverrides";
import { applyReadInboxToCache } from "./lib/readStateCache";
import type {
  Channel,
  Message,
  MessageContextResponse,
  Page,
  ReplyRef,
  Session,
} from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");

function makeTextMsg(sessionID: string, id: number, content: string, extra?: Partial<Message>): Message {
  const sec = String(id % 60).padStart(2, "0");
  const min = String(Math.floor(id / 60) % 60).padStart(2, "0");
  return {
    id: String(id),
    sessionID,
    senderID: "20001",
    senderName: "Alice",
    time: `2026-12-28T10:${min}:${sec}Z`,
    type: "text",
    content,
    ...extra,
  };
}

function setupWave3Env(opts: {
  sessions: Session[];
  messagesPageHandler?: (
    sessionID: string,
    query?: Record<string, unknown>,
  ) => Promise<MorningChannelApiGetResult<Page<Message>>> | MorningChannelApiGetResult<Page<Message>>;
  messageContextImpl?: (args: Record<string, unknown>) => Promise<MessageContextResponse>;
  pinnedBySession?: Record<string, { items: Array<{ messageID: string; senderName?: string; snippet: string }>; totalCount: number }>;
  searchChatImpl?: (args: Record<string, unknown>) => Promise<{ items: Array<{ message: Message }>; hasMore: boolean; source: string }>;
  onSendMessage?: (body: Record<string, unknown>) => Promise<{ messages?: Message[] }>;
  markReadImpl?: (args: Record<string, unknown>) => Promise<Record<string, unknown>>;
  fromBackup?: boolean;
  locale?: string;
  initialSessionID?: string;
  initialMessageID?: string;
}) {
  Object.defineProperty(window, "innerWidth", {
    configurable: true,
    writable: true,
    value: 1440,
  });

  const currentChannel: Channel = {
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
    locale: opts.locale ?? "zh-CN",
    canWrite: true,
    isAdmin: true,
    subnav: { docked: true, open: true },
    sessionID: opts.initialSessionID,
    ...(opts.initialMessageID ? { messageID: opts.initialMessageID } : {}),
  };

  const contextListeners = new Set<(ctx: MorningViewContext) => void>();
  const eventListeners = new Set<(ev: MorningViewEvent<Record<string, unknown>>) => void>();
  const resyncListeners = new Set<(ev: MorningViewEvent<Record<string, unknown>>) => void>();
  const actionListeners = new Set<(ev: MorningViewActionEvent) => void>();
  const visibilityListeners = new Set<(v: MorningViewVisibility) => void>();
  let currentVisibility: MorningViewVisibility = "visible";
  const sessions = opts.sessions.map((s) => ({ ...s }));
  const source: "backup" | undefined = opts.fromBackup ? "backup" : undefined;

  const apiGet = vi.fn(
    async (
      reqPath: string,
      options?: MorningChannelApiGetOptions,
    ): Promise<MorningChannelApiGetResult<unknown>> => {
      if (reqPath === "") return { data: currentChannel, source };
      if (reqPath === "/sessions") {
        return { data: { items: sessions.map((s) => ({ ...s })) }, source };
      }
      if (reqPath === "/sessions/{sessionID}") {
        const sid = options?.path?.sessionID ?? "";
        const found = sessions.find((s) => s.id === sid);
        if (!found) throw Object.assign(new Error("Not found"), { status: 404 });
        return { data: { ...found }, source };
      }
      if (reqPath === "/sessions/{sessionID}/messages") {
        const sid = options?.path?.sessionID ?? "";
        if (opts.messagesPageHandler) {
          return await opts.messagesPageHandler(sid, options?.query as Record<string, unknown>);
        }
        return { data: { items: [] }, source };
      }
      if (reqPath === "/contacts" || reqPath === "/groups") return { data: { items: [] }, source };
      if (reqPath === "/messages/search") return { data: { groups: [{ items: [] }] }, source };
      return { data: {}, source };
    },
  );

  const apiPost = vi.fn(
    async (reqPath: string, options?: MorningChannelApiPostOptions): Promise<MorningChannelApiPostResult<unknown>> => {
      if (reqPath === "/messages" && opts.onSendMessage) {
        return { data: await opts.onSendMessage((options?.body ?? {}) as Record<string, unknown>) };
      }
      return { data: { messages: [] } };
    },
  );

  const call = vi.fn(async (name: string, args?: Record<string, unknown>) => {
    const a = args ?? {};
    if (name === "folder.list") return { items: [] };
    if (name === "topic.list") return { items: [] };
    if (name === "message.context") {
      if (opts.messageContextImpl) return await opts.messageContextImpl(a);
      return { items: [], targetFound: false, hasOlder: false, hasNewer: false, source: "local" };
    }
    if (name === "session.mark_read") {
      if (opts.markReadImpl) return await opts.markReadImpl(a);
      return { ok: true };
    }
    if (name === "message.pinned") {
      const sid = String(a.sessionID ?? "");
      return opts.pinnedBySession?.[sid] ?? { items: [], totalCount: 0 };
    }
    if (name === "message.react") return { ok: true };
    if (name === "search.chat") {
      if (opts.searchChatImpl) return await opts.searchChatImpl(a);
      return { items: [], hasMore: false, source: "local" };
    }
    if (name === "peer.presence") return { items: {} };
    if (name === "peer.online_count") return { onlineCount: 5 };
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
    get visibility(): MorningViewVisibility {
      return currentVisibility;
    },
    onVisibility(fn: (v: MorningViewVisibility) => void) {
      visibilityListeners.add(fn);
      fn(currentVisibility);
      return () => visibilityListeners.delete(fn);
    },
    onEvents: vi.fn((handlers: { onEvent?: (ev: MorningViewEvent<Record<string, unknown>>) => void; onResync?: (ev: MorningViewEvent<Record<string, unknown>>) => void }) => {
      const fn = handlers?.onEvent;
      const onResync = handlers?.onResync;
      if (typeof fn === "function") eventListeners.add(fn);
      if (typeof onResync === "function") resyncListeners.add(onResync);
      return () => {
        if (typeof fn === "function") eventListeners.delete(fn);
        if (typeof onResync === "function") resyncListeners.delete(onResync);
      };
    }),
    api: { get: apiGet, post: apiPost },
    call,
    openExternal: vi.fn(async () => undefined),
    openPage: vi.fn(async () => undefined),
    askAssistant: vi.fn(async () => undefined),
    insertDraft: vi.fn(async () => undefined),
    invokeAction: vi.fn(async () => undefined),
    files: {
      url: (ref: string) => `/api/v1/files/${ref.replace(/^media:\/\//, "")}`,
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
      onAction: vi.fn((fn: (ev: MorningViewActionEvent) => void) => {
        actionListeners.add(fn);
        return () => actionListeners.delete(fn);
      }),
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
    value: { client, elements: ["mk-scroll-view", "mk-split-pane", "mk-avatar", "mk-icon", "mk-lightbox", "mk-composer"], has: () => true },
  });

  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, refetchOnWindowFocus: false } },
  });

  return {
    qc,
    apiGet,
    apiPost,
    call,
    channelID: currentChannel.accountID || "user:987654321",
    emitEvent(ev: MorningViewEvent<Record<string, unknown>>) {
      act(() => {
        eventListeners.forEach((fn) => fn(ev));
      });
    },
    emitResync() {
      act(() => {
        resyncListeners.forEach((fn) => fn({ type: "morning.resync", data: {} }));
      });
    },
    emitAction(ev: MorningViewActionEvent) {
      act(() => {
        actionListeners.forEach((fn) => fn(ev));
      });
    },
    emitContext(patch: Partial<MorningViewContext>) {
      currentContext = { ...currentContext, ...patch };
      act(() => {
        contextListeners.forEach((fn) => fn(currentContext));
      });
    },
    setHostVisibility(v: MorningViewVisibility) {
      currentVisibility = v;
      act(() => {
        visibilityListeners.forEach((fn) => fn(v));
      });
    },
    renderApp() {
      return render(<App queryClient={qc} />);
    },
  };
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe("SPEC v3.0-r3 Wave 3: Single Bidirectional List, Direct Patching (N7), Memoization (N8), Quoted Filename (Issue #4)", () => {
  it("1. R2-5: scrolling up 3 pages in latest mode and sending a new message (or reacting) keeps the newest message at the bottom and isAtLiveTail=true", async () => {
    const sess: Session = {
      id: "-1003001",
      name: "R2-5 Paging Group",
      content: "Msg 250",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 250,
          readInboxMaxID: 250,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 250, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    const page1 = [makeTextMsg(sess.id, 201, "Page1 201"), makeTextMsg(sess.id, 250, "Page1 250")];
    const page2 = [makeTextMsg(sess.id, 151, "Page2 151"), makeTextMsg(sess.id, 200, "Page2 200")];
    const page3 = [makeTextMsg(sess.id, 101, "Page3 101"), makeTextMsg(sess.id, 150, "Page3 150")];
    let hasSent251 = false;

    const env = setupWave3Env({
      sessions: [sess],
      initialSessionID: sess.id,
      messagesPageHandler: (_sid, query) => {
        const before = String(query?.before ?? "END");
        if (before === "END") {
          const items = hasSent251
            ? [...page1, makeTextMsg(sess.id, 251, "Brand new sent 251", { isSelf: true })]
            : [...page1];
          return {
            data: {
              items,
              pagination: { has_more_before: true, before_cursor: "cur_200" },
            },
          };
        }
        if (before === "cur_200") {
          return {
            data: {
              items: [...page2],
              pagination: { has_more_before: true, before_cursor: "cur_150" },
            },
          };
        }
        if (before === "cur_150") {
          return {
            data: {
              items: [...page3],
              pagination: { has_more_before: false },
            },
          };
        }
        return { data: { items: [], pagination: { has_more_before: false } } };
      },
      onSendMessage: async () => {
        hasSent251 = true;
        return {
          messages: [makeTextMsg(sess.id, 251, "Brand new sent 251", { isSelf: true })],
        };
      },
    });

    const { container } = env.renderApp();
    expect(await screen.findByText("Page1 250")).toBeInTheDocument();

    // Load older page 2 and page 3 (3 pages total in latest mode)
    fireEvent.click(screen.getByTestId("load-earlier-btn"));
    expect(await screen.findByText("Page2 151")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("load-earlier-btn"));
    expect(await screen.findByText("Page3 101")).toBeInTheDocument();

    // Send a new message (#251) while 3 pages are loaded
    const composer = screen.getByRole("textbox");
    fireEvent.change(composer, { target: { value: "Brand new sent 251" } });
    fireEvent.keyDown(composer, { key: "Enter", code: "Enter", keyCode: 13 });

    // Newly sent #251 MUST appear at the bottom, and all 3 pages remain in chronological order
    expect(await screen.findByText("Brand new sent 251")).toBeInTheDocument();
    expect(screen.getByText("Page3 101")).toBeInTheDocument();
    const articles = Array.from(container.querySelectorAll<HTMLElement>("article[data-message-id]"));
    const ids = articles.map((a) => a.getAttribute("data-message-id"));
    expect(ids[0]).toBe("101");
    expect(ids[ids.length - 1]).toBe("251");

    const scrollView = container.querySelector("mk-scroll-view");
    expect(scrollView?.getAttribute("at-end")).toBe("true");
    expect(scrollView?.getAttribute("data-anchor-mode")).toBe("latest");

    // Clicking a reaction (which invalidates messages) ALSO preserves newest message 251 at bottom!
    const reactBtn = screen.getAllByRole("button", { name: "添加表情回应" })[0];
    fireEvent.click(reactBtn);
    const thumbBtn = await screen.findByRole("button", { name: "👍" });
    fireEvent.click(thumbBtn);
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.react", expect.objectContaining({ emoji: "👍" }));
    });
    expect(screen.getByText("Brand new sent 251")).toBeInTheDocument();
    expect(container.querySelector("mk-scroll-view")?.getAttribute("at-end")).toBe("true");
  });

  it("2. M14 #1 & #2: around mode keeps isAtLiveTail=false until hasNewer=false (never clearing 500 unread early, no flash switch to latest), then appends live message.created directly at tail", async () => {
    const sess: Session = {
      id: "-1003002",
      name: "Big Unread Single List",
      content: "Latest 600",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 600,
          readInboxMaxID: 100,
          unreadCount: 500,
          historySync: { state: "idle", syncedCount: 50, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    const env = setupWave3Env({
      sessions: [sess],
      initialSessionID: sess.id,
      messagesPageHandler: () => ({
        data: {
          items: [makeTextMsg(sess.id, 599, "Latest 599"), makeTextMsg(sess.id, 600, "Latest 600")],
          pagination: { has_more_before: true, before_cursor: "cur_598" },
        },
      }),
      messageContextImpl: async (args) => {
        if (args.direction === "around") {
          return {
            items: [
              makeTextMsg(sess.id, 100, "Read 100"),
              makeTextMsg(sess.id, 101, "Unread 101"),
              makeTextMsg(sess.id, 130, "Unread 130"),
            ],
            targetFound: true,
            hasOlder: true,
            hasNewer: true,
            oldestID: "100",
            newestID: "130",
            source: "remote_context",
          };
        }
        if (args.direction === "newer" && args.messageID === "130") {
          return {
            items: [
              makeTextMsg(sess.id, 599, "Tail 599"),
              makeTextMsg(sess.id, 600, "Tail 600"),
            ],
            targetFound: true,
            hasOlder: true,
            hasNewer: false,
            oldestID: "599",
            newestID: "600",
            source: "remote_context",
          };
        }
        return { items: [], targetFound: false, hasOlder: false, hasNewer: false, source: "local" };
      },
      markReadImpl: async (args) => {
        const maxID = Number(args.maxMessageID ?? 0);
        if (maxID === 130) {
          return { ok: true, readInboxMaxID: 130, unreadCount: 470 };
        }
        return { ok: true, readInboxMaxID: maxID, unreadCount: 0 };
      },
    });

    const { container } = env.renderApp();
    expect(await screen.findByText("Unread 101")).toBeInTheDocument();

    // Must be single unified <mk-scroll-view> (NO legacy data-testid="jump-window"!)
    expect(screen.queryByTestId("jump-window")).toBeNull();
    const scrollEl = container.querySelector("mk-scroll-view") as HTMLElement;
    expect(scrollEl).not.toBeNull();
    expect(scrollEl.getAttribute("data-anchor-mode")).toBe("around");
    expect(scrollEl.getAttribute("anchor")).toBe("top");
    expect(scrollEl.getAttribute("at-end")).toBe("false");

    const msgGetsBefore = env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages").length;
    expect(msgGetsBefore).toBe(0);

    // Simulate user scrolling within page 1 (still hasNewer=true -> isAtLiveTail=false!)
    Object.defineProperty(scrollEl, "clientHeight", { configurable: true, value: 500 });
    Object.defineProperty(scrollEl, "scrollHeight", { configurable: true, value: 1200 });
    scrollEl.scrollTop = 300;
    fireEvent.wheel(scrollEl, { deltaY: 120 });
    fireEvent.scroll(scrollEl);

    await waitFor(
      () => {
        expect(env.call).toHaveBeenCalledWith("session.mark_read", {
          sessionID: sess.id,
          maxMessageID: "130",
        });
      },
      { timeout: 2000 },
    );
    // Unread MUST NOT be cleared to 0 while isAtLiveTail === false (remaining unread badge still shows 470!)
    expect(screen.getByTestId("scroll-to-bottom-unread-badge")).toHaveTextContent("470");
    expect(scrollEl.getAttribute("data-anchor-mode")).toBe("around");
    expect(scrollEl.getAttribute("at-end")).toBe("false");

    // Scroll to bottom edge of page 1 -> loads newer page (599..600) with hasNewer=false -> isAtLiveTail=true!
    scrollEl.scrollTop = 650;
    fireEvent.scroll(scrollEl);

    expect(await screen.findByText("Tail 600")).toBeInTheDocument();
    // NO automatic query-key switch to "latest"! Still in "around" mode, zero GET /messages, at-end="true"!
    expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages").length).toBe(0);
    expect(container.querySelector("mk-scroll-view")?.getAttribute("data-anchor-mode")).toBe("around");
    expect(container.querySelector("mk-scroll-view")?.getAttribute("at-end")).toBe("true");
    expect(container.querySelector("mk-scroll-view")?.getAttribute("anchor")).toBe("bottom");

    // Live message.created(601) appends directly to tail page with 0 GET /messages!
    env.emitEvent({
      type: "message.created",
      data: {
        channelID: env.channelID,
        ...makeTextMsg(sess.id, 601, "Live tail 601"),
      },
    });
    const activeScroll = container.querySelector("mk-scroll-view") as HTMLElement;
    expect(await within(activeScroll).findByText("Live tail 601")).toBeInTheDocument();
    expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages").length).toBe(0);
  });

  it("3. M14 #3: jumping to pinned/reply message saves return spot and clicking Return restores previous anchorMode and scroll anchor", async () => {
    const sess: Session = {
      id: "-1003003",
      name: "Return Stack Chat",
      content: "Latest 900",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 900,
          readInboxMaxID: 900,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 100, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const scrollToKeyCalls: string[] = [];
    const origScrollToKey = (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey;
    (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey = function (key: string) {
      scrollToKeyCalls.push(key);
      return true;
    };

    try {
      const env = setupWave3Env({
        sessions: [sess],
        initialSessionID: sess.id,
        pinnedBySession: {
          [sess.id]: {
            items: [{ messageID: "42", senderName: "Admin", snippet: "Pinned 42" }],
            totalCount: 1,
          },
        },
        messagesPageHandler: () => ({
          data: {
            items: [makeTextMsg(sess.id, 899, "Visible 899"), makeTextMsg(sess.id, 900, "Visible 900")],
            pagination: { has_more_before: false },
          },
        }),
        messageContextImpl: async () => ({
          items: [makeTextMsg(sess.id, 42, "Pinned target 42")],
          targetFound: true,
          hasOlder: true,
          hasNewer: true,
          oldestID: "42",
          newestID: "42",
          source: "local",
        }),
      });

      const { container } = env.renderApp();
      expect(await screen.findByText("Visible 900")).toBeInTheDocument();

      // Click pinned bar -> transitions to around(42)
      fireEvent.click(await screen.findByTestId("pinned-bar-jump"));
      expect(await screen.findByText("Pinned target 42")).toBeInTheDocument();
      expect(container.querySelector("mk-scroll-view")?.getAttribute("data-anchor-mode")).toBe("around");

      // Click Return to previous position -> restores latest anchorMode and scrolls back to 899!
      scrollToKeyCalls.length = 0;
      const returnBtn = screen.getByTestId("jump-window-return-pill");
      fireEvent.click(returnBtn);

      expect(await screen.findByText("Visible 900")).toBeInTheDocument();
      expect(container.querySelector("mk-scroll-view")?.getAttribute("data-anchor-mode")).toBe("latest");
      expect(screen.queryByTestId("jump-window-return-pill")).toBeNull();
      await waitFor(() => {
        expect(scrollToKeyCalls).toContain("899");
      });
    } finally {
      if (origScrollToKey === undefined) {
        delete (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey;
      } else {
        (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey = origScrollToKey;
      }
    }
  });

  it("4. M14 #4 & #6: offline opens unread cleanly in latest (0 message.context); clicking ↓ FAB from around waits for latest first page and marks read up to newest ID", async () => {
    const sessOffline: Session = {
      id: "-1003004",
      name: "Offline Unread Chat",
      content: "Backup 505",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 505,
          readInboxMaxID: 100,
          unreadCount: 405,
          historySync: { state: "idle", syncedCount: 50, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    // Part A: Offline (fromBackup === true) -> opens in latest without calling message.context
    {
      const env = setupWave3Env({
        sessions: [sessOffline],
        initialSessionID: sessOffline.id,
        fromBackup: true,
        messagesPageHandler: () => ({
          data: {
            items: [makeTextMsg(sessOffline.id, 504, "Backup 504"), makeTextMsg(sessOffline.id, 505, "Backup 505")],
            pagination: { has_more_before: false },
          },
          source: "backup",
        }),
      });

      const rendered = env.renderApp();
      expect(await screen.findByText("Backup 505")).toBeInTheDocument();
      expect(rendered.container.querySelector("mk-scroll-view")?.getAttribute("data-anchor-mode")).toBe("latest");
      expect(env.call.mock.calls.filter(([n]) => n === "message.context")).toHaveLength(0);
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
      rendered.unmount();
    }

    // Part B: Online around -> click ↓ FAB -> waits for latest first page -> marks read up to 600 (NOT 130!)
    {
      const sessOnline: Session = {
        ...sessOffline,
        id: "-1003005",
        name: "Online Around JumpToLatest",
      };
      let resolveLatest: ((res: MorningChannelApiGetResult<Page<Message>>) => void) | null = null;

      const env = setupWave3Env({
        sessions: [sessOnline],
        initialSessionID: sessOnline.id,
        messagesPageHandler: () =>
          new Promise<MorningChannelApiGetResult<Page<Message>>>((resolve) => {
            resolveLatest = resolve;
          }),
        messageContextImpl: async () => ({
          items: [
            makeTextMsg(sessOnline.id, 100, "Read 100"),
            makeTextMsg(sessOnline.id, 101, "Unread 101"),
            makeTextMsg(sessOnline.id, 130, "Unread 130"),
          ],
          targetFound: true,
          hasOlder: true,
          hasNewer: true,
          oldestID: "100",
          newestID: "130",
          source: "remote_context",
        }),
      });

      const rendered = env.renderApp();
      expect(await screen.findByText("Unread 101")).toBeInTheDocument();

      // Click ↓ FAB while in around mode
      fireEvent.click(screen.getByTestId("scroll-to-bottom-fab"));
      await waitFor(() => expect(resolveLatest).not.toBeNull());
      // Must NOT have called mark_read with stale 130 before latest resolves!
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

      // Resolve latest first page with newest message 600
      await act(async () => {
        resolveLatest?.({
          data: {
            items: [makeTextMsg(sessOnline.id, 599, "Latest 599"), makeTextMsg(sessOnline.id, 600, "Latest 600")],
            pagination: { has_more_before: true, before_cursor: "cur_598" },
          },
        });
      });

      expect(await screen.findByText("Latest 600")).toBeInTheDocument();
      expect(rendered.container.querySelector("mk-scroll-view")?.getAttribute("data-anchor-mode")).toBe("latest");
      await waitFor(() => {
        expect(env.call).toHaveBeenCalledWith("session.mark_read", {
          sessionID: sessOnline.id,
          maxMessageID: "600",
        });
      });
      rendered.unmount();
    }
  });

  it("5. N7 & readStateCache: message.created/updated/removed patch cache in place with 0 GET /messages refetches; partial mark_read preserves unreadCount", async () => {
    const sess: Session = {
      id: "-1003006",
      name: "N7 Direct Patch Chat",
      content: "Initial 10",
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
    const msg10 = makeTextMsg(sess.id, 10, "Original 10");
    const msg11 = makeTextMsg(sess.id, 11, "Reply to 10", {
      replyTo: "10",
      payload: {
        telegram: {
          reply: { messageID: "10", senderName: "Alice", snippet: "Original 10" },
        },
      },
    });

    const env = setupWave3Env({
      sessions: [sess],
      initialSessionID: sess.id,
      messagesPageHandler: () => ({
        data: { items: [msg10, msg11], pagination: { has_more_before: false } },
      }),
    });

    const { container } = env.renderApp();
    expect(await screen.findByText("Reply to 10")).toBeInTheDocument();
    const scrollEl = container.querySelector("mk-scroll-view") as HTMLElement;
    expect(scrollEl.querySelector('article[data-message-id="10"]')).not.toBeNull();
    const getsAfterInitial = env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages").length;
    expect(getsAfterInitial).toBe(1);

    // 1) message.created patches directly into cache -> 0 GET /messages!
    env.emitEvent({
      type: "message.created",
      data: {
        channelID: env.channelID,
        ...makeTextMsg(sess.id, 12, "Live created 12"),
      },
    });
    expect(await within(scrollEl).findByText("Live created 12")).toBeInTheDocument();

    // 2) message.updated patches directly in place -> 0 GET /messages!
    env.emitEvent({
      type: "message.updated",
      data: {
        channelID: env.channelID,
        ...makeTextMsg(sess.id, 12, "Live edited 12"),
      },
    });
    expect(await within(scrollEl).findByText("Live edited 12")).toBeInTheDocument();
    expect(within(scrollEl).queryByText("Live created 12")).toBeNull();

    // 3) message.removed deletes #10 in place AND marks #11's reply deleted -> 0 GET /messages!
    env.emitEvent({
      type: "message.removed",
      data: {
        channelID: env.channelID,
        sessionID: sess.id,
        messageIDs: ["10"],
      },
    });
    await waitFor(() => {
      expect(scrollEl.querySelector('article[data-message-id="10"]')).toBeNull();
      expect(within(scrollEl).getByTestId("reply-block-deleted")).toBeInTheDocument();
    });

    expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages").length).toBe(getsAfterInitial);

    // 4) readStateCache: partial mark_read response omitting unreadCount advances readInboxMaxID and preserves existing unreadCount!
    const cacheQc = new QueryClient();
    const partialSession: Session = {
      ...sess,
      payload: {
        telegram: {
          chatType: "supergroup",
          readInboxMaxID: 100,
          unreadCount: 8539,
        },
      },
    };
    cacheQc.setQueryData(["session-detail", env.channelID, sess.id], {
      data: partialSession,
      fromBackup: false,
      seq: 1,
    });
    applyReadInboxToCache(cacheQc, {
      channelID: env.channelID,
      sessionID: sess.id,
      readInboxMaxID: 150,
      // unreadCount intentionally omitted (M6 partial success)
    });
    const updatedDetail = cacheQc.getQueryData<{ data: Session }>(["session-detail", env.channelID, sess.id]);
    expect(updatedDetail?.data.payload?.telegram?.readInboxMaxID).toBe(150);
    expect(updatedDetail?.data.payload?.telegram?.unreadCount).toBe(8539);
  });

  it("6. N8: React.memo on MessageItem and BroadcastCard prevents re-rendering unaffected rows when message 20 updates or composer draft changes", async () => {
    // Verify both MessageItem and BroadcastCard are wrapped in React.memo
    expect((MessageItem as unknown as { $$typeof?: symbol }).$$typeof).toBe(Symbol.for("react.memo"));
    expect((BroadcastCard as unknown as { $$typeof?: symbol }).$$typeof).toBe(Symbol.for("react.memo"));

    const sess: Session = {
      id: "-1003007",
      name: "N8 Memo Chat",
      content: "Message 20",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 20,
          readInboxMaxID: 20,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 20, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const items = Array.from({ length: 20 }, (_, i) => makeTextMsg(sess.id, i + 1, `Row text ${i + 1}`));

    const renderCounts = new Map<string, number>();
    const memoType = MessageItem as unknown as { type: (...args: unknown[]) => unknown };
    const origRender = memoType.type;
    const renderSpy = vi.spyOn(memoType, "type").mockImplementation((props: unknown, ...rest: unknown[]) => {
      const p = props as { group: { primary: { id: string } } };
      renderCounts.set(p.group.primary.id, (renderCounts.get(p.group.primary.id) ?? 0) + 1);
      return origRender(props, ...rest);
    });

    try {
      const env = setupWave3Env({
        sessions: [sess],
        initialSessionID: sess.id,
        messagesPageHandler: () => ({
          data: { items: [...items], pagination: { has_more_before: false } },
        }),
      });

      env.renderApp();
      expect(await screen.findByText("Row text 20")).toBeInTheDocument();

      // Snapshot render counts after initial settle
      const baselineCounts = new Map(renderCounts);
      expect(baselineCounts.get("1")).toBeGreaterThanOrEqual(1);
      expect(baselineCounts.get("20")).toBeGreaterThanOrEqual(1);

      // Action A: Type into composer -> triggers App draftsByKey state -> ZERO re-renders on rows 1..20!
      const composer = screen.getByRole("textbox");
      fireEvent.change(composer, { target: { value: "Typing a draft..." } });
      fireEvent.change(composer, { target: { value: "Typing a longer draft..." } });

      for (let i = 1; i <= 20; i += 1) {
        expect(renderCounts.get(String(i))).toBe(baselineCounts.get(String(i)));
      }

      // Action B: Live reaction update on message 20 -> ONLY row 20 re-renders; rows 1..19 stay at baseline!
      env.emitEvent({
        type: "message.updated",
        data: {
          channelID: env.channelID,
          ...items[19],
          payload: {
            telegram: {
              reactions: [{ emoji: "🔥", count: 1, chosen: true }],
            },
          },
        },
      });

      expect(await screen.findByText("🔥")).toBeInTheDocument();
      expect(renderCounts.get("20")).toBe((baselineCounts.get("20") ?? 0) + 1);
      for (let i = 1; i <= 19; i += 1) {
        expect(renderCounts.get(String(i))).toBe(baselineCounts.get(String(i)));
      }
    } finally {
      renderSpy.mockRestore();
    }
  });

  it("7. Issue #4: ReplyBlock renders real fileName (without caption and with caption) and title tooltip instead of bare [文件]", () => {
    const renderReply = (reply: ReplyRef, locale: "zh-CN" | "en-US" = "zh-CN") => {
      setupWave3Env({ sessions: [], locale });
      return render(
        <HostContextProvider>
          <AvatarOverridesProvider channelID="user:1" reconnectEpoch={0}>
            <ReplyBlock reply={reply} interactive={false} />
          </AvatarOverridesProvider>
        </HostContextProvider>,
      );
    };

    // Case 1: file with fileName and no caption (zh)
    const r1 = renderReply({
      messageID: "501",
      senderName: "Alice",
      mediaType: "file",
      fileName: "quarterly-report.pdf",
      snippet: "[file]",
    });
    const el1 = r1.getByText("[文件] quarterly-report.pdf");
    expect(el1).toBeInTheDocument();
    expect(el1).toHaveAttribute("title", "quarterly-report.pdf");
    r1.unmount();

    // Case 2: file with fileName AND caption
    const r2 = renderReply({
      messageID: "502",
      senderName: "Alice",
      mediaType: "file",
      fileName: "quarterly-report.pdf",
      snippet: "Q4 financial summary",
    });
    const el2 = r2.getByText("quarterly-report.pdf · Q4 financial summary");
    expect(el2).toBeInTheDocument();
    expect(el2).toHaveAttribute("title", "quarterly-report.pdf");
    r2.unmount();

    // Case 3: English locale without caption
    const r3 = renderReply(
      {
        messageID: "503",
        senderName: "Alice",
        mediaType: "file",
        fileName: "design.fig",
      },
      "en-US",
    );
    const el3 = r3.getByText("[File] design.fig");
    expect(el3).toBeInTheDocument();
    expect(el3).toHaveAttribute("title", "design.fig");
    r3.unmount();

    // Case 4: video with fileName and no caption
    const r4 = renderReply({
      messageID: "504",
      senderName: "Bob",
      mediaType: "video",
      fileName: "demo-walkthrough.mp4",
    });
    const el4 = r4.getByText("[视频] demo-walkthrough.mp4");
    expect(el4).toBeInTheDocument();
    expect(el4).toHaveAttribute("title", "demo-walkthrough.mp4");
    r4.unmount();
  });

  // --- Codex Wave 3 Review Must-Fix Regressions (M1–M8) ---

  it("8. M1: degraded cursorless gap (hasNewer=true, offlineBoundary=true) NEVER becomes live tail, blocks cross-gap message.created append & mark_read(601), and empty unread boundary stays on around with Retry", async () => {
    const sess: Session = {
      id: "-1004001",
      name: "M1 Degraded Gap Chat",
      content: "Latest 600",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 600,
          readInboxMaxID: 100,
          unreadCount: 500,
          historySync: { state: "idle", syncedCount: 50, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    // Part A: around(101) -> 100..115 -> downward newer(115) degrades to cursorless {items:[], hasNewer:true, offlineBoundary:true}
    {
      const env = setupWave3Env({
        sessions: [sess],
        initialSessionID: sess.id,
        messageContextImpl: async (args) => {
          if (args.direction === "around") {
            return {
              items: [
                makeTextMsg(sess.id, 100, "Read 100"),
                makeTextMsg(sess.id, 101, "Unread 101"),
                makeTextMsg(sess.id, 114, "Unread 114"),
                makeTextMsg(sess.id, 115, "Unread 115"),
              ],
              targetFound: true,
              hasOlder: true,
              hasNewer: true,
              oldestID: "100",
              newestID: "115",
              source: "remote_context",
            };
          }
          // Degraded gap response with no newestID cursor
          return {
            items: [],
            targetFound: false,
            hasOlder: true,
            hasNewer: true,
            offlineBoundary: true,
            source: "local",
          };
        },
      });

      const rendered = env.renderApp();
      expect(await screen.findByText("Unread 115")).toBeInTheDocument();
      const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
      Object.defineProperty(scrollEl, "clientHeight", { configurable: true, value: 500 });
      Object.defineProperty(scrollEl, "scrollHeight", { configurable: true, value: 1200 });
      scrollEl.scrollTop = 650;
      fireEvent.scroll(scrollEl);

      // Offline boundary banner & retry button appear, at-end MUST remain "false"!
      expect(await screen.findByTestId("jump-window-offline-boundary")).toBeInTheDocument();
      expect(screen.getByTestId("around-boundary-retry")).toBeInTheDocument();
      expect(scrollEl.getAttribute("at-end")).toBe("false");
      expect(scrollEl.getAttribute("anchor")).toBe("top");

      // Emit live message.created(601) -> MUST NOT append 601 after 115 across the unresolved gap!
      env.emitEvent({
        type: "message.created",
        data: {
          channelID: env.channelID,
          ...makeTextMsg(sess.id, 601, "Live across gap 601"),
        },
      });
      await new Promise((r) => setTimeout(r, 80));
      expect(within(scrollEl).queryByText("Live across gap 601")).toBeNull();

      // User scrolls to bottom of degraded 115 -> mark_read may mark 115 at most, NEVER 601!
      fireEvent.wheel(scrollEl, { deltaY: 120 });
      fireEvent.scroll(scrollEl);
      await waitFor(
        () => {
          expect(env.call).toHaveBeenCalledWith("session.mark_read", {
            sessionID: sess.id,
            maxMessageID: "115",
          });
        },
        { timeout: 1500 },
      );
      expect(
        env.call.mock.calls.some(
          ([n, a]) => n === "session.mark_read" && (a as { maxMessageID?: string })?.maxMessageID === "601",
        ),
      ).toBe(false);
      rendered.unmount();
    }

    // Part B: empty initial unread around with offlineBoundary=true stays on around with Retry & 0 GET /messages
    {
      const env = setupWave3Env({
        sessions: [sess],
        initialSessionID: sess.id,
        messageContextImpl: async () => ({
          items: [],
          targetFound: false,
          hasOlder: true,
          hasNewer: true,
          offlineBoundary: true,
          source: "local",
        }),
      });

      const rendered = env.renderApp();
      expect(await screen.findByTestId("jump-window-offline-boundary")).toBeInTheDocument();
      expect(screen.getByTestId("around-boundary-retry")).toBeInTheDocument();
      const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
      expect(scrollEl.getAttribute("data-anchor-mode")).toBe("around");
      expect(scrollEl.getAttribute("at-end")).toBe("false");
      await new Promise((r) => setTimeout(r, 80));
      expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages")).toHaveLength(0);
      rendered.unmount();
    }
  });

  it("9. M2: preserves message.created/updated/deleted arriving while initial END or load-older pagination is in flight with 0 extra GETs", async () => {
    const sess: Session = {
      id: "-1004002",
      name: "M2 In-Flight Events Chat",
      content: "Msg 600",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 600,
          readInboxMaxID: 600,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 100, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    // Part A: initial END pending -> message.created(601) -> END resolves <=600 -> 601 visible, GET == 1
    {
      let resolveEnd: ((r: MorningChannelApiGetResult<Page<Message>>) => void) | null = null;
      const env = setupWave3Env({
        sessions: [sess],
        initialSessionID: sess.id,
        messagesPageHandler: () =>
          new Promise<MorningChannelApiGetResult<Page<Message>>>((resolve) => {
            resolveEnd = resolve;
          }),
      });

      const rendered = env.renderApp();
      await waitFor(() => expect(resolveEnd).not.toBeNull());

      env.emitEvent({
        type: "message.created",
        data: {
          channelID: env.channelID,
          ...makeTextMsg(sess.id, 601, "In-flight created 601"),
        },
      });

      await act(async () => {
        resolveEnd?.({
          data: {
            items: [makeTextMsg(sess.id, 599, "Init 599"), makeTextMsg(sess.id, 600, "Init 600")],
            pagination: { has_more_before: false },
          },
        });
      });

      const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
      expect(await within(scrollEl).findByText("In-flight created 601")).toBeInTheDocument();
      expect(within(scrollEl).getByText("Init 600")).toBeInTheDocument();
      expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages")).toHaveLength(1);
      rendered.unmount();
    }

    // Part B: 551..600 loaded -> load-older pending -> created(601), updated(580), deleted(579) -> older 501..550 resolves -> ALL 3 preserved, GET == 2!
    {
      let resolveOlder: ((r: MorningChannelApiGetResult<Page<Message>>) => void) | null = null;
      const env = setupWave3Env({
        sessions: [sess],
        initialSessionID: sess.id,
        messagesPageHandler: (_sid, query) => {
          const before = String(query?.before ?? "END");
          if (before === "END") {
            return {
              data: {
                items: [
                  makeTextMsg(sess.id, 551, "Page1 551"),
                  makeTextMsg(sess.id, 579, "To be deleted 579"),
                  makeTextMsg(sess.id, 580, "Original 580"),
                  makeTextMsg(sess.id, 600, "Page1 600"),
                ],
                pagination: { has_more_before: true, before_cursor: "cur_550" },
              },
            };
          }
          return new Promise<MorningChannelApiGetResult<Page<Message>>>((resolve) => {
            resolveOlder = resolve;
          });
        },
      });

      const rendered = env.renderApp();
      expect(await screen.findByText("Original 580")).toBeInTheDocument();
      const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;

      fireEvent.click(screen.getByTestId("load-earlier-btn"));
      await waitFor(() => expect(resolveOlder).not.toBeNull());

      // Mid-flight events arrive while older page is pending
      env.emitEvent({
        type: "message.created",
        data: { channelID: env.channelID, ...makeTextMsg(sess.id, 601, "Mid-flight 601") },
      });
      env.emitEvent({
        type: "message.updated",
        data: { channelID: env.channelID, ...makeTextMsg(sess.id, 580, "Edited mid-flight 580") },
      });
      env.emitEvent({
        type: "message.deleted",
        data: { channelID: env.channelID, sessionID: sess.id, messageIDs: ["579"] },
      });

      expect(await within(scrollEl).findByText("Mid-flight 601")).toBeInTheDocument();

      // Now older 501..550 resolves!
      await act(async () => {
        resolveOlder?.({
          data: {
            items: [makeTextMsg(sess.id, 501, "Older 501"), makeTextMsg(sess.id, 550, "Older 550")],
            pagination: { has_more_before: false },
          },
        });
      });

      expect(await within(scrollEl).findByText("Older 501")).toBeInTheDocument();
      expect(within(scrollEl).getByText("Mid-flight 601")).toBeInTheDocument();
      expect(within(scrollEl).getByText("Edited mid-flight 580")).toBeInTheDocument();
      expect(within(scrollEl).queryByText("Original 580")).toBeNull();
      expect(within(scrollEl).queryByText("To be deleted 579")).toBeNull();
      expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages")).toHaveLength(2);
      rendered.unmount();
    }
  });

  it("10. M3: ↓ FAB from around with multi-page cached latest fetches fresh END (601) without getNextPageParam error, and prefetch failure aborts switch & preserves unread", async () => {
    const sess: Session = {
      id: "-1004003",
      name: "M3 Multi-page Prefetch Chat",
      content: "Msg 600",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 600,
          readInboxMaxID: 590,
          unreadCount: 10,
          historySync: { state: "complete", syncedCount: 200, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    // Part A: 2 cached pages in latest (501..600) -> jump to pin 42 -> server END now has 601 -> click ↓ -> switches cleanly with 601 & calls mark_read(601)!
    {
      let serverHas601 = false;
      const env = setupWave3Env({
        sessions: [sess],
        initialSessionID: sess.id,
        pinnedBySession: {
          [sess.id]: { items: [{ messageID: "42", senderName: "Admin", snippet: "Pin 42" }], totalCount: 1 },
        },
        messagesPageHandler: (_sid, query) => {
          const before = String(query?.before ?? "END");
          if (before === "END") {
            const items = [makeTextMsg(sess.id, 551, "P1 551"), makeTextMsg(sess.id, 600, "P1 600")];
            if (serverHas601) items.push(makeTextMsg(sess.id, 601, "Fresh END 601"));
            return { data: { items, pagination: { has_more_before: true, before_cursor: "cur_550" } } };
          }
          return {
            data: {
              items: [makeTextMsg(sess.id, 501, "P2 501"), makeTextMsg(sess.id, 550, "P2 550")],
              pagination: { has_more_before: false },
            },
          };
        },
        messageContextImpl: async () => ({
          items: [makeTextMsg(sess.id, 42, "Pinned 42")],
          targetFound: true,
          hasOlder: true,
          hasNewer: true,
          oldestID: "42",
          newestID: "42",
          source: "local",
        }),
      });

      const rendered = env.renderApp();
      expect(await screen.findByText("P1 600")).toBeInTheDocument();
      // Load 2nd page so latest has 2 cached pages
      fireEvent.click(screen.getByTestId("load-earlier-btn"));
      expect(await screen.findByText("P2 501")).toBeInTheDocument();

      // Jump to pin 42
      fireEvent.click(await screen.findByTestId("pinned-bar-jump"));
      expect(await screen.findByText("Pinned 42")).toBeInTheDocument();

      serverHas601 = true;
      fireEvent.click(screen.getByTestId("scroll-to-bottom-fab"));

      expect(await screen.findByText("Fresh END 601")).toBeInTheDocument();
      expect(rendered.container.querySelector("mk-scroll-view")?.getAttribute("data-anchor-mode")).toBe("latest");
      await waitFor(() => {
        expect(env.call).toHaveBeenCalledWith("session.mark_read", {
          sessionID: sess.id,
          maxMessageID: "601",
        });
      });
      // Must NOT have called mark_read with stale 600!
      expect(
        env.call.mock.calls.some(
          ([n, a]) => n === "session.mark_read" && (a as { maxMessageID?: string })?.maxMessageID === "600",
        ),
      ).toBe(false);
      rendered.unmount();
    }

    // Part B: prefetch fails -> stays on around(101), unread divider intact, 0 mark_read!
    {
      const bigUnreadSess: Session = {
        ...sess,
        id: "-1004004",
        payload: {
          telegram: {
            chatType: "supergroup",
            canPost: true,
            lastMsgID: 600,
            readInboxMaxID: 100,
            unreadCount: 500,
          },
        },
      };
      const env = setupWave3Env({
        sessions: [bigUnreadSess],
        initialSessionID: bigUnreadSess.id,
        messagesPageHandler: async () => {
          throw new Error("Network timeout on END");
        },
        messageContextImpl: async () => ({
          items: [
            makeTextMsg(bigUnreadSess.id, 100, "Read 100"),
            makeTextMsg(bigUnreadSess.id, 101, "Unread 101"),
          ],
          targetFound: true,
          hasOlder: true,
          hasNewer: true,
          oldestID: "100",
          newestID: "101",
          source: "remote_context",
        }),
      });

      const rendered = env.renderApp();
      expect(await screen.findByText("Unread 101")).toBeInTheDocument();
      expect(screen.getByTestId("unread-divider")).toBeInTheDocument();

      fireEvent.click(screen.getByTestId("scroll-to-bottom-fab"));
      await new Promise((r) => setTimeout(r, 80));

      // Must STAY on around, keep unread-divider, and emit 0 session.mark_read!
      expect(rendered.container.querySelector("mk-scroll-view")?.getAttribute("data-anchor-mode")).toBe("around");
      expect(screen.getByTestId("unread-divider")).toBeInTheDocument();
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
      rendered.unmount();
    }
  });

  it("11. M4: re-checks live visibility and backup source after ↓ END prefetch resolves (0 mark_read while hidden or on backup END; marks once on visibility restore)", async () => {
    const sess: Session = {
      id: "-1004005",
      name: "M4 Visibility & Backup Gate",
      content: "Latest 600",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 600,
          readInboxMaxID: 100,
          unreadCount: 500,
        },
      },
    };

    // Part A: hide tab while END prefetch is pending -> 0 mark_read while hidden -> restores visibility -> marks 600!
    {
      let resolveLatest: ((r: MorningChannelApiGetResult<Page<Message>>) => void) | null = null;
      const env = setupWave3Env({
        sessions: [sess],
        initialSessionID: sess.id,
        messagesPageHandler: () =>
          new Promise<MorningChannelApiGetResult<Page<Message>>>((resolve) => {
            resolveLatest = resolve;
          }),
        messageContextImpl: async () => ({
          items: [makeTextMsg(sess.id, 100, "Read 100"), makeTextMsg(sess.id, 101, "Unread 101")],
          targetFound: true,
          hasOlder: true,
          hasNewer: true,
          oldestID: "100",
          newestID: "101",
          source: "remote_context",
        }),
      });

      const rendered = env.renderApp();
      expect(await screen.findByText("Unread 101")).toBeInTheDocument();

      fireEvent.click(screen.getByTestId("scroll-to-bottom-fab"));
      await waitFor(() => expect(resolveLatest).not.toBeNull());

      // Hide host visibility BEFORE END resolves!
      env.setHostVisibility("hidden");
      await act(async () => {
        resolveLatest?.({
          data: {
            items: [makeTextMsg(sess.id, 599, "Latest 599"), makeTextMsg(sess.id, 600, "Latest 600")],
            pagination: { has_more_before: false },
          },
        });
      });

      await waitFor(() => {
        const el = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
        expect(el?.getAttribute("data-anchor-mode")).toBe("latest");
        expect(within(el).getByText("Latest 600")).toBeInTheDocument();
      });
      await new Promise((r) => setTimeout(r, 80));
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);

      // Restoring visibility marks 600 read once!
      env.setHostVisibility("visible");
      await waitFor(() => {
        expect(env.call).toHaveBeenCalledWith("session.mark_read", {
          sessionID: sess.id,
          maxMessageID: "600",
        });
      });
      rendered.unmount();
    }

    // Part B: END prefetch returns source: "backup" -> 0 session.mark_read!
    {
      const env = setupWave3Env({
        sessions: [sess],
        initialSessionID: sess.id,
        messagesPageHandler: () => ({
          data: {
            items: [makeTextMsg(sess.id, 589, "Backup 589"), makeTextMsg(sess.id, 590, "Backup 590")],
            pagination: { has_more_before: false },
          },
          source: "backup",
        }),
        messageContextImpl: async () => ({
          items: [makeTextMsg(sess.id, 100, "Read 100"), makeTextMsg(sess.id, 101, "Unread 101")],
          targetFound: true,
          hasOlder: true,
          hasNewer: true,
          oldestID: "100",
          newestID: "101",
          source: "remote_context",
        }),
      });

      const rendered = env.renderApp();
      expect(await screen.findByText("Unread 101")).toBeInTheDocument();

      fireEvent.click(screen.getByTestId("scroll-to-bottom-fab"));
      expect(await screen.findByText("Backup 590")).toBeInTheDocument();
      await new Promise((r) => setTimeout(r, 80));
      expect(env.call.mock.calls.filter(([n]) => n === "session.mark_read")).toHaveLength(0);
      rendered.unmount();
    }
  });

  it("12. M5: cold-start unread-free latest session mounts at-end='true' and sticks to bottom (scrollTop=4500) when 5000px of rows resolve asynchronously", async () => {
    const sess: Session = {
      id: "-1004006",
      name: "M5 Cold Start Bottom",
      content: "Msg 600",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 600,
          readInboxMaxID: 600,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 100, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    let resolveEnd: ((r: MorningChannelApiGetResult<Page<Message>>) => void) | null = null;
    const env = setupWave3Env({
      sessions: [sess],
      initialSessionID: sess.id,
      messagesPageHandler: () =>
        new Promise<MorningChannelApiGetResult<Page<Message>>>((resolve) => {
          resolveEnd = resolve;
        }),
    });

    const { container } = env.renderApp();
    await waitFor(() => expect(resolveEnd).not.toBeNull());
    const scrollEl = container.querySelector("mk-scroll-view") as HTMLElement & {
      scrollToEnd?: (opts?: { stick?: boolean }) => void;
    };
    expect(scrollEl).not.toBeNull();
    // Critical M5: while latest is pending, at-end MUST already be "true" so host MkScrollViewElement starts stuckToEnd=true!
    expect(scrollEl.getAttribute("anchor")).toBe("bottom");
    expect(scrollEl.getAttribute("at-end")).toBe("true");

    let stuckToEnd = scrollEl.getAttribute("anchor") === "bottom" && scrollEl.getAttribute("at-end") === "true";
    Object.defineProperty(scrollEl, "clientHeight", { configurable: true, get: () => 500 });
    Object.defineProperty(scrollEl, "scrollHeight", {
      configurable: true,
      get: () => (scrollEl.querySelectorAll("article[data-message-id]").length > 0 ? 5000 : 0),
    });
    scrollEl.scrollToEnd = (opts) => {
      scrollEl.scrollTop = Math.max(0, scrollEl.scrollHeight - scrollEl.clientHeight);
      stuckToEnd = opts?.stick !== false;
    };

    const rows50 = Array.from({ length: 50 }, (_, i) => makeTextMsg(sess.id, 551 + i, `Cold row ${551 + i}`));
    await act(async () => {
      resolveEnd?.({
        data: { items: rows50, pagination: { has_more_before: true, before_cursor: "cur_550" } },
      });
    });

    expect(await screen.findByText("Cold row 600")).toBeInTheDocument();
    expect(scrollEl.getAttribute("at-end")).toBe("true");
    expect(scrollEl.scrollTop).toBe(4500);
    expect(stuckToEnd).toBe(true);
  });

  it("13. M6: jumping from an around view that reached live tail to another around pin NEVER auto-chases newer pages", async () => {
    const sess: Session = {
      id: "-1004007",
      name: "M6 Cross-Anchor Tail Chase",
      content: "Latest 600",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 600,
          readInboxMaxID: 550,
          unreadCount: 50,
          historySync: { state: "complete", syncedCount: 600, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const contextCalls: Array<{ direction?: string; messageID?: string }> = [];
    const env = setupWave3Env({
      sessions: [sess],
      initialSessionID: sess.id,
      pinnedBySession: {
        [sess.id]: { items: [{ messageID: "42", senderName: "Admin", snippet: "Pinned 42" }], totalCount: 1 },
      },
      messageContextImpl: async (args) => {
        contextCalls.push({ direction: String(args.direction), messageID: String(args.messageID) });
        if (args.direction === "around" && args.messageID === "551") {
          return {
            items: [makeTextMsg(sess.id, 551, "Unread 551"), makeTextMsg(sess.id, 565, "Unread 565")],
            targetFound: true,
            hasOlder: true,
            hasNewer: true,
            oldestID: "551",
            newestID: "565",
            source: "remote_context",
          };
        }
        if (args.direction === "newer" && args.messageID === "565") {
          return {
            items: [makeTextMsg(sess.id, 566, "Tail 566"), makeTextMsg(sess.id, 600, "Tail 600")],
            targetFound: true,
            hasOlder: true,
            hasNewer: false,
            oldestID: "566",
            newestID: "600",
            source: "remote_context",
          };
        }
        if (args.direction === "around" && args.messageID === "42") {
          return {
            items: Array.from({ length: 40 }, (_, i) => makeTextMsg(sess.id, 22 + i, `Pin ctx ${22 + i}`)),
            targetFound: true,
            hasOlder: true,
            hasNewer: true,
            oldestID: "22",
            newestID: "61",
            source: "local",
          };
        }
        return { items: [], targetFound: false, hasOlder: false, hasNewer: false, source: "local" };
      },
    });

    const { container } = env.renderApp();
    expect(await screen.findByText("Unread 565")).toBeInTheDocument();

    // Reach live tail in around@551
    const scroll1 = container.querySelector("mk-scroll-view") as HTMLElement;
    Object.defineProperty(scroll1, "clientHeight", { configurable: true, value: 500 });
    Object.defineProperty(scroll1, "scrollHeight", { configurable: true, value: 1200 });
    scroll1.scrollTop = 650;
    fireEvent.scroll(scroll1);
    expect(await screen.findByText("Tail 600")).toBeInTheDocument();
    expect(container.querySelector("mk-scroll-view")?.getAttribute("at-end")).toBe("true");

    // Click pinned 42 -> ONLY around@42 is requested, 0 automatic newer@61 chase calls!
    const callsBeforePin = contextCalls.length;
    fireEvent.click(await screen.findByTestId("pinned-bar-jump"));
    expect(await screen.findByText("Pin ctx 42")).toBeInTheDocument();
    const scroll2 = container.querySelector("mk-scroll-view") as HTMLElement;
    Object.defineProperty(scroll2, "clientHeight", { configurable: true, value: 500 });
    Object.defineProperty(scroll2, "scrollHeight", { configurable: true, value: 4000 });

    await new Promise((r) => setTimeout(r, 120));
    const pinCalls = contextCalls.slice(callsBeforePin);
    expect(pinCalls).toEqual([{ direction: "around", messageID: "42" }]);
  });

  it("14. M7: in-chat search hit on already-loaded message saves ReturnSpot, and returning after deleting a row above preserves exact -35px row offset instead of stale scrollTop", async () => {
    const sess: Session = {
      id: "-1004008",
      name: "M7 Return & Offset Chat",
      content: "Row 570",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 570,
          readInboxMaxID: 570,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 100, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    let loadedRows = Array.from({ length: 20 }, (_, i) => makeTextMsg(sess.id, 551 + i, `Loaded row ${551 + i}`));
    const env = setupWave3Env({
      sessions: [sess],
      initialSessionID: sess.id,
      pinnedBySession: {
        [sess.id]: { items: [{ messageID: "42", senderName: "Admin", snippet: "Pin 42" }], totalCount: 1 },
      },
      messagesPageHandler: () => ({
        data: { items: [...loadedRows], pagination: { has_more_before: false } },
      }),
      searchChatImpl: async () => ({
        items: [{ message: loadedRows[9] }], // message 560 (already loaded!)
        hasMore: false,
        source: "local",
      }),
      messageContextImpl: async () => ({
        items: [makeTextMsg(sess.id, 42, "Pinned 42")],
        targetFound: true,
        hasOlder: true,
        hasNewer: true,
        oldestID: "42",
        newestID: "42",
        source: "local",
      }),
    });

    const { container } = env.renderApp();
    expect(await screen.findByText("Loaded row 570")).toBeInTheDocument();

    // Part A: Search hit on ALREADY-LOADED message 560 MUST push ReturnSpot and show Return pill!
    env.emitAction({ kind: "action", id: "search" });
    const searchInput = within(await screen.findByTestId("in-session-search")).getByRole("searchbox");
    fireEvent.change(searchInput, { target: { value: "560" } });
    const hitBtn = await within(screen.getByTestId("in-session-search")).findByTestId("inchat-hit-560");
    fireEvent.click(hitBtn);

    expect(await screen.findByTestId("jump-window-return-pill")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("jump-window-return-pill"));
    expect(screen.queryByTestId("jump-window-return-pill")).toBeNull();

    // Part B: Row 561 is at -35px (scrollTop=1035, 100px per row) -> jump to pin 42 -> row 554 above is deleted -> Return -> row 561 MUST sit at -35px (scrollTop=935, NOT stale 1035!)
    const origScrollToKey = (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey;
    const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockImplementation(function (this: HTMLElement) {
      return this.tagName === "MK-SCROLL-VIEW" ? 500 : 0;
    });
    const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockImplementation(function (this: HTMLElement) {
      return this.tagName === "MK-SCROLL-VIEW" ? this.querySelectorAll("article[data-message-id]").length * 100 : 0;
    });
    const rectSpy = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      if (this.tagName === "MK-SCROLL-VIEW") {
        return { top: 0, bottom: 500, left: 0, right: 800, width: 800, height: 500, x: 0, y: 0, toJSON: () => {} } as DOMRect;
      }
      if (this.tagName === "ARTICLE" && this.hasAttribute("data-message-id")) {
        const scroller = this.closest("mk-scroll-view") as HTMLElement | null;
        if (scroller) {
          const curRows = Array.from(scroller.querySelectorAll<HTMLElement>("article[data-message-id]"));
          const idx = curRows.indexOf(this);
          const top = idx * 100 - scroller.scrollTop;
          return { top, bottom: top + 100, left: 0, right: 800, width: 800, height: 100, x: 0, y: top, toJSON: () => {} } as DOMRect;
        }
      }
      return { top: 0, bottom: 0, left: 0, right: 0, width: 0, height: 0, x: 0, y: 0, toJSON: () => {} } as DOMRect;
    });
    (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey = function (this: HTMLElement, key: string) {
      const rows = Array.from(this.querySelectorAll<HTMLElement>("article[data-message-id]"));
      const idx = rows.findIndex((r) => r.getAttribute("data-message-id") === key);
      if (idx < 0) return false;
      this.scrollTop = idx * 100;
      return true;
    };

    try {
      const scrollBefore = container.querySelector("mk-scroll-view") as HTMLElement;
      // Row 561 is at index 10 -> top = 1000 - 1035 = -35px!
      scrollBefore.scrollTop = 1035;

      fireEvent.click(await screen.findByTestId("pinned-bar-jump"));
      expect(await screen.findByText("Pinned 42")).toBeInTheDocument();

      // Delete row 554 (above 561) on server & via live event while in around@42!
      loadedRows = loadedRows.filter((m) => m.id !== "554");
      env.emitEvent({
        type: "message.removed",
        data: { channelID: env.channelID, sessionID: sess.id, messageIDs: ["554"] },
      });

      // Click Return -> row 561 is now at index 9 (900px); exact -35px offset means scrollTop === 935 (NOT stale 1035!)
      fireEvent.click(screen.getByTestId("jump-window-return-pill"));
      expect(await screen.findByText("Loaded row 561")).toBeInTheDocument();
      const scrollAfter = container.querySelector("mk-scroll-view") as HTMLElement;
      await waitFor(() => {
        const row561 = scrollAfter.querySelector('article[data-message-id="561"]') as HTMLElement;
        expect(row561).not.toBeNull();
        expect(scrollAfter.scrollTop).toBe(935);
        expect(row561.getBoundingClientRect().top).toBe(-35);
      });
    } finally {
      chSpy.mockRestore();
      shSpy.mockRestore();
      rectSpy.mockRestore();
      if (origScrollToKey === undefined) {
        delete (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey;
      } else {
        (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey = origScrollToKey;
      }
    }
  });

  it("15. M8 & coalescing: resyncing after paging older in around@42 NEVER shows target-missing banner while 42 is in DOM, genuine deletion DOES show deleted notice, and edge+wheel coalesces to 1 fetch", async () => {
    const sess: Session = {
      id: "-1004009",
      name: "M8 Resync Target Chat",
      content: "Msg 600",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 600,
          readInboxMaxID: 600,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 600, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    let olderFetchCount = 0;
    const env = setupWave3Env({
      sessions: [sess],
      initialSessionID: sess.id,
      pinnedBySession: {
        [sess.id]: { items: [{ messageID: "42", senderName: "Admin", snippet: "Pin 42" }], totalCount: 1 },
      },
      messagesPageHandler: () => ({
        data: { items: [makeTextMsg(sess.id, 600, "Latest 600")], pagination: { has_more_before: false } },
      }),
      messageContextImpl: async (args) => {
        if (args.direction === "around") {
          return {
            items: [makeTextMsg(sess.id, 22, "Msg 22"), makeTextMsg(sess.id, 42, "Pinned target 42")],
            targetFound: true,
            hasOlder: true,
            hasNewer: true,
            oldestID: "22",
            newestID: "42",
            source: "local",
          };
        }
        if (args.direction === "older") {
          olderFetchCount += 1;
          return {
            items: [makeTextMsg(sess.id, 1, "Msg 1"), makeTextMsg(sess.id, 21, "Msg 21")],
            targetFound: false,
            hasOlder: false,
            hasNewer: true,
            oldestID: "1",
            newestID: "21",
            source: "local",
          };
        }
        // On resync TanStack Query reconstructs from oldest page: older@22 then newer@21 -> includes 42 without targetFound flag
        return {
          items: [makeTextMsg(sess.id, 22, "Msg 22"), makeTextMsg(sess.id, 42, "Pinned target 42")],
          targetFound: false,
          hasOlder: true,
          hasNewer: true,
          oldestID: "22",
          newestID: "42",
          source: "local",
        };
      },
    });

    const { container } = env.renderApp();
    expect(await screen.findByText("Latest 600")).toBeInTheDocument();

    fireEvent.click(await screen.findByTestId("pinned-bar-jump"));
    expect(await screen.findByText("Pinned target 42")).toBeInTheDocument();

    // Simultaneous mk-reach-start + wheel near top coalesces into ONE older fetch!
    const scrollEl = container.querySelector("mk-scroll-view") as HTMLElement;
    Object.defineProperty(scrollEl, "clientHeight", { configurable: true, value: 500 });
    Object.defineProperty(scrollEl, "scrollHeight", { configurable: true, value: 1200 });
    scrollEl.scrollTop = 50;
    fireEvent(scrollEl, new CustomEvent("mk-reach-start", { bubbles: true }));
    fireEvent.wheel(scrollEl, { deltaY: -120 });

    expect(await screen.findByText("Msg 1")).toBeInTheDocument();
    expect(olderFetchCount).toBe(1);

    // Trigger morning.resync -> refetches from oldest page -> 42 is STILL in DOM, NO missing-target banner!
    env.emitResync();
    await new Promise((r) => setTimeout(r, 120));
    expect(screen.getByText("Pinned target 42")).toBeInTheDocument();
    expect(screen.queryByTestId("jump-window-target-missing")).toBeNull();

    // Genuine deletion of 42 DOES show deleted notice!
    env.emitEvent({
      type: "message.removed",
      data: { channelID: env.channelID, sessionID: sess.id, messageIDs: ["42"] },
    });
    expect(await screen.findByTestId("jump-window-target-missing")).toHaveTextContent("目标原消息已被删除");
  });

  it("16. M2 R2: mid-flight live events commit permanently to QueryClient cache (survive >61s TTL expiry + composer typing AND 200-op in-flight bursts without reverting)", async () => {
    const sess: Session = {
      id: "-1004010",
      name: "M2 R2 Permanent Commit Chat",
      content: "Row 600",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 600,
          readInboxMaxID: 600,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 600, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    // Part A: Initial END pending -> created(601), updated(580), deleted(579) -> END resolves 551..600 -> advance clock 65s + type in composer -> all 3 preserved permanently, GET == 1!
    {
      let nowMs = 1_700_000_000_000;
      const nowSpy = vi.spyOn(Date, "now").mockImplementation(() => nowMs);
      try {
        let resolveEnd: ((r: MorningChannelApiGetResult<Page<Message>>) => void) | null = null;
        const env = setupWave3Env({
          sessions: [sess],
          initialSessionID: sess.id,
          messagesPageHandler: () =>
            new Promise<MorningChannelApiGetResult<Page<Message>>>((resolve) => {
              resolveEnd = resolve;
            }),
        });

        const rendered = env.renderApp();
        await waitFor(() => expect(resolveEnd).not.toBeNull());

        env.emitEvent({
          type: "message.created",
          data: { channelID: env.channelID, sessionID: sess.id, message: makeTextMsg(sess.id, 601, "Permanent 601") },
        });
        env.emitEvent({
          type: "message.updated",
          data: { channelID: env.channelID, sessionID: sess.id, message: makeTextMsg(sess.id, 580, "Permanent Edited 580") },
        });
        env.emitEvent({
          type: "message.removed",
          data: { channelID: env.channelID, sessionID: sess.id, messageIDs: ["579"] },
        });

        await act(async () => {
          resolveEnd?.({
            data: {
              items: [
                makeTextMsg(sess.id, 551, "Row 551"),
                makeTextMsg(sess.id, 579, "Stale 579"),
                makeTextMsg(sess.id, 580, "Stale 580"),
                makeTextMsg(sess.id, 600, "Row 600"),
              ],
              pagination: { has_more_before: false },
            },
          });
        });

        const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
        expect(await within(scrollEl).findByText("Permanent 601")).toBeInTheDocument();
        expect(within(scrollEl).getByText("Permanent Edited 580")).toBeInTheDocument();
        expect(within(scrollEl).queryByText("Stale 579")).toBeNull();

        // Advance clock > 61s (past overlay TTL) and type in composer to trigger re-render & select re-evaluation!
        nowMs += 65_000;
        const composer = within(rendered.container).getByRole("textbox");
        fireEvent.change(composer, { target: { value: "draft after 65s" } });

        expect(within(scrollEl).getByText("Permanent 601")).toBeInTheDocument();
        expect(within(scrollEl).getByText("Permanent Edited 580")).toBeInTheDocument();
        expect(within(scrollEl).queryByText("Stale 580")).toBeNull();
        expect(within(scrollEl).queryByText("Stale 579")).toBeNull();
        expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages")).toHaveLength(1);
        rendered.unmount();
      } finally {
        nowSpy.mockRestore();
      }
    }

    // Part B: Loaded 551..600 -> "load older" pending -> created(601), updated(580), deleted(579) -> 501..550 resolves -> advance clock 65s + type in composer -> preserved permanently, GET == 2!
    {
      let nowMs = 1_700_000_100_000;
      const nowSpy = vi.spyOn(Date, "now").mockImplementation(() => nowMs);
      try {
        let resolveOlder: ((r: MorningChannelApiGetResult<Page<Message>>) => void) | null = null;
        const env = setupWave3Env({
          sessions: [sess],
          initialSessionID: sess.id,
          messagesPageHandler: (_sid, query) => {
            if (String(query?.before ?? "END") === "END") {
              return {
                data: {
                  items: [
                    makeTextMsg(sess.id, 551, "Row 551"),
                    makeTextMsg(sess.id, 579, "Stale 579"),
                    makeTextMsg(sess.id, 580, "Stale 580"),
                    makeTextMsg(sess.id, 600, "Row 600"),
                  ],
                  pagination: { has_more_before: true, before_cursor: "cur_550" },
                },
              };
            }
            return new Promise<MorningChannelApiGetResult<Page<Message>>>((resolve) => {
              resolveOlder = resolve;
            });
          },
        });

        const rendered = env.renderApp();
        expect(await screen.findByText("Stale 580")).toBeInTheDocument();
        const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;

        fireEvent.click(screen.getByTestId("load-earlier-btn"));
        await waitFor(() => expect(resolveOlder).not.toBeNull());

        env.emitEvent({
          type: "message.created",
          data: { channelID: env.channelID, sessionID: sess.id, message: makeTextMsg(sess.id, 601, "Permanent 601 B") },
        });
        env.emitEvent({
          type: "message.updated",
          data: { channelID: env.channelID, sessionID: sess.id, message: makeTextMsg(sess.id, 580, "Permanent Edited 580 B") },
        });
        env.emitEvent({
          type: "message.removed",
          data: { channelID: env.channelID, sessionID: sess.id, messageIDs: ["579"] },
        });

        await act(async () => {
          resolveOlder?.({
            data: {
              items: [makeTextMsg(sess.id, 501, "Older 501"), makeTextMsg(sess.id, 550, "Older 550")],
              pagination: { has_more_before: false },
            },
          });
        });

        expect(await within(scrollEl).findByText("Older 501")).toBeInTheDocument();
        nowMs += 65_000;
        const composer = within(rendered.container).getByRole("textbox");
        fireEvent.change(composer, { target: { value: "draft after 65s B" } });

        expect(within(scrollEl).getByText("Permanent 601 B")).toBeInTheDocument();
        expect(within(scrollEl).getByText("Permanent Edited 580 B")).toBeInTheDocument();
        expect(within(scrollEl).queryByText("Stale 580")).toBeNull();
        expect(within(scrollEl).queryByText("Stale 579")).toBeNull();
        expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages")).toHaveLength(2);
        rendered.unmount();
      } finally {
        nowSpy.mockRestore();
      }
    }

    // Part C: Initial END pending -> created(601) followed by 200 updated events on 380..579 -> END resolves -> 601 MUST NOT be evicted!
    {
      let resolveEnd: ((r: MorningChannelApiGetResult<Page<Message>>) => void) | null = null;
      const env = setupWave3Env({
        sessions: [sess],
        initialSessionID: sess.id,
        messagesPageHandler: () =>
          new Promise<MorningChannelApiGetResult<Page<Message>>>((resolve) => {
            resolveEnd = resolve;
          }),
      });

      const rendered = env.renderApp();
      await waitFor(() => expect(resolveEnd).not.toBeNull());

      env.emitEvent({
        type: "message.created",
        data: { channelID: env.channelID, sessionID: sess.id, message: makeTextMsg(sess.id, 601, "Burst Survivor 601") },
      });
      for (let id = 380; id < 580; id += 1) {
        env.emitEvent({
          type: "message.updated",
          data: { channelID: env.channelID, sessionID: sess.id, message: makeTextMsg(sess.id, id, `Burst Edited ${id}`) },
        });
      }

      const items551to600 = Array.from({ length: 50 }, (_, i) => makeTextMsg(sess.id, 551 + i, `Snapshot ${551 + i}`));
      await act(async () => {
        resolveEnd?.({
          data: { items: items551to600, pagination: { has_more_before: false } },
        });
      });

      const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
      expect(await within(scrollEl).findByText("Burst Survivor 601")).toBeInTheDocument();
      expect(within(scrollEl).getByText("Burst Edited 579")).toBeInTheDocument();
      expect(env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages")).toHaveLength(1);
      rendered.unmount();
    }
  });

  it("17. M1 R2: empty offlineBoundary around(unread) stays unsettled until Retry returns real rows, then docks cleanly onto unread-divider (101 at viewport top) while preserving scroll on later refresh", async () => {
    const sess: Session = {
      id: "-1004011",
      name: "M1 R2 Retry Dock Chat",
      content: "Latest 600",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 600,
          readInboxMaxID: 100,
          unreadCount: 500,
        },
      },
    };
    let attempt = 0;
    const rows86to115 = Array.from({ length: 30 }, (_, i) => makeTextMsg(sess.id, 86 + i, `History ${86 + i}`));
    const env = setupWave3Env({
      sessions: [sess],
      initialSessionID: sess.id,
      messageContextImpl: async () => {
        attempt += 1;
        if (attempt === 1) {
          return {
            items: [],
            targetFound: false,
            hasOlder: true,
            hasNewer: true,
            offlineBoundary: true,
            source: "local",
          };
        }
        return {
          items: rows86to115,
          targetFound: true,
          hasOlder: true,
          hasNewer: true,
          oldestID: "86",
          newestID: "115",
          source: "remote_context",
        };
      },
    });

    const origScrollToKey = (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey;
    const scrollToKeyCalls: Array<{ key: string; align?: string }> = [];
    (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey = function (
      this: HTMLElement,
      key: string,
      opts?: { align?: string },
    ) {
      scrollToKeyCalls.push({ key, align: opts?.align });
      const divider = key === "unread-divider" ? this.querySelector('[data-mk-key="unread-divider"]') : null;
      if (divider) {
        // 15 rows (86..100) * 100px = 1500px above unread-divider / row 101
        this.scrollTop = 1500;
        return true;
      }
      const rows = Array.from(this.querySelectorAll<HTMLElement>("article[data-message-id]"));
      const idx = rows.findIndex((r) => r.getAttribute("data-message-id") === key);
      if (idx < 0) return false;
      this.scrollTop = idx * 100;
      return true;
    };

    try {
      const { container } = env.renderApp();
      const retryBtn = await screen.findByTestId("around-boundary-retry");
      const scrollEl = container.querySelector("mk-scroll-view") as HTMLElement;
      expect(scrollEl.getAttribute("data-anchor-mode")).toBe("around");
      expect(scrollEl.getAttribute("at-end")).toBe("false");
      expect(scrollEl.scrollTop).toBe(0);

      // Click Retry -> real rows 86..115 arrive -> MUST dock cleanly onto unread-divider (scrollTop === 1500, NOT 0!)
      fireEvent.click(retryBtn);
      expect(await screen.findByText("History 101")).toBeInTheDocument();
      expect(screen.getByTestId("unread-divider")).toBeInTheDocument();
      await waitFor(() => {
        expect(scrollEl.scrollTop).toBe(1500);
      });
      expect(scrollToKeyCalls.some((c) => c.key === "unread-divider" && c.align === "start")).toBe(true);

      // Subsequent normal refresh after user scrolls down MUST preserve user's scroll position!
      scrollEl.scrollTop = 2200;
      const callsBeforeResync = scrollToKeyCalls.length;
      env.emitResync();
      await new Promise((r) => setTimeout(r, 80));
      expect(scrollEl.scrollTop).toBe(2200);
      expect(scrollToKeyCalls.length).toBe(callsBeforeResync);
    } finally {
      if (origScrollToKey === undefined) {
        delete (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey;
      } else {
        (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey = origScrollToKey;
      }
    }
  });

  it("18. M7 R2: same-session host onContext deep-link (route.messageID) pushes ReturnSpot for both loaded and unloaded targets and restores bottom, while initial fresh deep-link shows NO return pill", async () => {
    const sess: Session = {
      id: "-1004012",
      name: "M7 R2 Host DeepLink Chat",
      content: "Sidebar preview",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          lastMsgID: 600,
          readInboxMaxID: 600,
          unreadCount: 0,
          historySync: { state: "complete", syncedCount: 600, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const rows551to600 = Array.from({ length: 50 }, (_, i) => makeTextMsg(sess.id, 551 + i, `Row ${551 + i}`));

    const origScrollToKey = (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey;
    const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockImplementation(function (this: HTMLElement) {
      return this.tagName === "MK-SCROLL-VIEW" ? 500 : 0;
    });
    const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockImplementation(function (this: HTMLElement) {
      return this.tagName === "MK-SCROLL-VIEW" ? this.querySelectorAll("article[data-message-id]").length * 100 : 0;
    });
    const rectSpy = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      if (this.tagName === "MK-SCROLL-VIEW") {
        return { top: 0, bottom: 500, left: 0, right: 800, width: 800, height: 500, x: 0, y: 0, toJSON: () => {} } as DOMRect;
      }
      if (this.tagName === "ARTICLE" && this.hasAttribute("data-message-id")) {
        const scroller = this.closest("mk-scroll-view") as HTMLElement | null;
        if (scroller) {
          const curRows = Array.from(scroller.querySelectorAll<HTMLElement>("article[data-message-id]"));
          const idx = curRows.indexOf(this);
          const top = idx * 100 - scroller.scrollTop;
          return { top, bottom: top + 100, left: 0, right: 800, width: 800, height: 100, x: 0, y: top, toJSON: () => {} } as DOMRect;
        }
      }
      return { top: 0, bottom: 0, left: 0, right: 0, width: 0, height: 0, x: 0, y: 0, toJSON: () => {} } as DOMRect;
    });
    (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey = function (
      this: HTMLElement,
      key: string,
      opts?: { align?: string },
    ) {
      const rows = Array.from(this.querySelectorAll<HTMLElement>("article[data-message-id]"));
      const idx = rows.findIndex((r) => r.getAttribute("data-message-id") === key);
      if (idx < 0) return false;
      this.scrollTop = opts?.align === "center" ? Math.max(0, idx * 100 - 200) : idx * 100;
      return true;
    };

    try {
      // Part A & B: Already at bottom of latest (scrollTop=4500) -> host onContext updates route.messageID to loaded 560 AND unloaded 42
      {
        const env = setupWave3Env({
          sessions: [sess],
          initialSessionID: sess.id,
          messagesPageHandler: () => ({
            data: { items: rows551to600, pagination: { has_more_before: true, before_cursor: "cur_550" } },
          }),
          messageContextImpl: async () => ({
            items: [makeTextMsg(sess.id, 42, "DeepLink 42")],
            targetFound: true,
            hasOlder: true,
            hasNewer: true,
            oldestID: "42",
            newestID: "42",
            source: "local",
          }),
        });

        const rendered = env.renderApp();
        expect(await screen.findByText("Row 600")).toBeInTheDocument();
        const scrollEl = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
        scrollEl.scrollTop = 4500;

        // Part A: Same-session host onContext deep-link to ALREADY-LOADED 560 (no externalJumpRequest!)
        env.emitContext({ sessionID: sess.id, messageID: "560" });
        expect(await screen.findByTestId("jump-window-return-pill")).toBeInTheDocument();
        expect(scrollEl.scrollTop).toBe(700);

        // Clicking Return restores bottom (4500)!
        fireEvent.click(screen.getByTestId("jump-window-return-pill"));
        await waitFor(() => {
          expect(scrollEl.scrollTop).toBe(4500);
        });
        expect(screen.queryByTestId("jump-window-return-pill")).toBeNull();

        // Part B: Same-session host onContext deep-link to UNLOADED 42 -> enters around@42 with Return pill!
        env.emitContext({ sessionID: sess.id, messageID: "42" });
        expect(await screen.findByText("DeepLink 42")).toBeInTheDocument();
        expect(screen.getByTestId("jump-window-return-pill")).toBeInTheDocument();

        fireEvent.click(screen.getByTestId("jump-window-return-pill"));
        expect(await screen.findByText("Row 600")).toBeInTheDocument();
        const scrollAfter = rendered.container.querySelector("mk-scroll-view") as HTMLElement;
        await waitFor(() => {
          expect(scrollAfter.scrollTop).toBe(4500);
        });
        rendered.unmount();
      }

      // Part C: Initial direct deep-link open of a fresh session MUST NOT show a return pill!
      {
        const env = setupWave3Env({
          sessions: [sess],
          initialSessionID: sess.id,
          initialMessageID: "560",
          messagesPageHandler: () => ({
            data: { items: rows551to600, pagination: { has_more_before: true, before_cursor: "cur_550" } },
          }),
        });

        const rendered = env.renderApp();
        expect(await screen.findByText("Row 560")).toBeInTheDocument();
        await new Promise((r) => setTimeout(r, 60));
        expect(screen.queryByTestId("jump-window-return-pill")).toBeNull();
        rendered.unmount();
      }
    } finally {
      chSpy.mockRestore();
      shSpy.mockRestore();
      rectSpy.mockRestore();
      if (origScrollToKey === undefined) {
        delete (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey;
      } else {
        (HTMLElement.prototype as unknown as Record<string, unknown>).scrollToKey = origScrollToKey;
      }
    }
  });

  it("Sol Issue 2: preserves SessionSidebar scrollTop when opening Forum TopicSidebar and clicking Back", async () => {
    const sessions: Session[] = Array.from({ length: 20 }, (_, i) => ({
      id: `user-${1000 + i}`,
      name: `Peer ${i + 1}`,
      content: `Latest from Peer ${i + 1}`,
      lastMessageTime: `2026-12-28T10:${String(i).padStart(2, "0")}:00Z`,
      payload: {
        telegram: {
          chatType: "private",
          unreadCount: 0,
        },
      },
    }));
    const forumSession: Session = {
      id: "-1001234567890",
      name: "Engineering Forum",
      content: "Topic reply ready",
      lastMessageTime: "2026-12-28T10:25:00Z",
      payload: {
        telegram: {
          chatType: "supergroup",
          isForum: true,
          unreadCount: 0,
        },
      },
    };
    sessions.push(forumSession);

    const env = setupWave3Env({
      sessions,
      initialSessionID: sessions[0].id,
      messagesPageHandler: (sid) => ({
        data: {
          items: [makeTextMsg(sid, 1, `Hello from ${sid}`)],
          pagination: { has_more_before: false },
        },
      }),
    });

    const rendered = env.renderApp();
    expect(await screen.findByTestId(`session-item-${forumSession.id}`)).toBeInTheDocument();

    const listEl = rendered.container.querySelector<HTMLElement>(".overflow-y-auto");
    expect(listEl).not.toBeNull();
    listEl!.scrollTop = 395;
    fireEvent.scroll(listEl!);

    // Open Forum TopicSidebar (unmounts SessionSidebar).
    fireEvent.click(screen.getByTestId(`session-item-${forumSession.id}`));
    expect(await screen.findByTestId("forum-topic-sidebar")).toBeInTheDocument();

    // Click Back to return to SessionSidebar.
    fireEvent.click(screen.getByTestId("back-to-chats-btn"));
    expect(await screen.findByTestId(`session-item-${forumSession.id}`)).toBeInTheDocument();

    const restoredListEl = rendered.container.querySelector<HTMLElement>(".overflow-y-auto");
    expect(restoredListEl).not.toBeNull();
    expect(restoredListEl!.scrollTop).toBe(395);

    rendered.unmount();
  });
});
