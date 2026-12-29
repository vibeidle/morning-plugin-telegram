import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import type { Channel, ForumTopic, Message, Session } from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");

function setupWave1bEnv(opts: {
  sessions: Session[];
  topicsBySession?: Record<string, ForumTopic[]>;
  messagesBySession?: Record<string, Message[]>;
  initialConnectionState?: "connected" | "reconnecting";
  initialSessionID?: string;
}) {
  Object.defineProperty(window, "innerWidth", {
    configurable: true,
    writable: true,
    value: 1440,
  });

  let currentChannel: Channel = {
    ...channelUserFixture,
    payload: {
      telegram: {
        ...channelUserFixture.payload!.telegram!,
        connectionState: opts.initialConnectionState ?? "connected",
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
    sessionID: opts.initialSessionID,
  };

  const contextListeners = new Set<(ctx: MorningViewContext) => void>();
  const eventListeners = new Set<(ev: MorningViewEvent<Record<string, unknown>>) => void>();
  const sessions = opts.sessions.map((s) => ({ ...s }));
  const topicsBySession = { ...(opts.topicsBySession ?? {}) };
  const messagesBySession = { ...(opts.messagesBySession ?? {}) };
  const messageFetchCounts: Record<string, number> = {};

  const apiGet = vi.fn(
    async (
      reqPath: string,
      options?: MorningChannelApiGetOptions,
    ): Promise<MorningChannelApiGetResult<unknown>> => {
      if (reqPath === "") return { data: currentChannel };
      if (reqPath === "/sessions") return { data: { items: sessions.map((s) => ({ ...s })) } };
      if (reqPath === "/sessions/{sessionID}") {
        const sid = options?.path?.sessionID ?? "";
        const found = sessions.find((s) => s.id === sid);
        if (!found) throw Object.assign(new Error("Not found"), { status: 404 });
        return { data: { ...found } };
      }
      if (reqPath === "/sessions/{sessionID}/messages") {
        const sid = options?.path?.sessionID ?? "";
        messageFetchCounts[sid] = (messageFetchCounts[sid] ?? 0) + 1;
        return { data: { items: [...(messagesBySession[sid] ?? [])] } };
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
    if (name === "session.mark_read") return { ok: true };
    if (name === "message.pinned") return { items: [], totalCount: 0 };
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
      return "visible";
    },
    onVisibility(fn: (v: MorningViewVisibility) => void) {
      fn("visible");
      return () => {};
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
      onAction: vi.fn(() => () => {}),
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

  const emitEvent = (type: string, data: Record<string, unknown>) => {
    act(() => {
      eventListeners.forEach((fn) => fn({ type, data }));
    });
  };

  const setConnectionState = (state: "connected" | "reconnecting") => {
    currentChannel = {
      ...currentChannel,
      payload: {
        telegram: {
          ...currentChannel.payload!.telegram!,
          connectionState: state,
        },
      },
    };
  };

  return {
    apiGet,
    call,
    messageFetchCounts,
    messagesBySession,
    emitEvent,
    setConnectionState,
    sessions,
    renderApp,
  };
}

const DM_SESSION: Session = {
  id: "10001",
  name: "Bob Synth",
  lastMessageTime: "2026-12-28T10:00:00Z",
  content: "Bob Synth: hello",
  payload: { telegram: { chatType: "private", canPost: true, unreadCount: 0 } },
};

const FORUM_SESSION: Session = {
  id: "-1009990001",
  name: "Eng Forum Synth",
  lastMessageTime: "2026-12-28T10:05:00Z",
  content: "Alice: topic update",
  payload: { telegram: { chatType: "supergroup", isForum: true, canPost: true, unreadCount: 0 } },
};

describe("SPEC v3.0-r3 Wave 1b frontend integration (M15, R2-1, 1A)", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("M15: telegram.session_state.updated with changed:['history'] refreshes active session messages only", async () => {
    const env = setupWave1bEnv({
      sessions: [DM_SESSION],
      initialSessionID: "10001",
      messagesBySession: {
        "10001": [
          {
            id: "10",
            sessionID: "10001",
            type: "text",
            senderID: "10001",
            senderName: "Bob Synth",
            time: "2026-12-28T10:00:00Z",
            content: "initial message",
          },
        ],
      },
    });

    env.renderApp();

    await waitFor(() => {
      expect(screen.getByText("initial message")).toBeTruthy();
    });
    const initialCount = env.messageFetchCounts["10001"] ?? 0;
    expect(initialCount).toBeGreaterThanOrEqual(1);

    // Event for a DIFFERENT session must NOT trigger a refetch of active session 10001.
    env.emitEvent("telegram.session_state.updated", {
      sessionID: "99999",
      changed: ["history"],
    });
    await new Promise((r) => setTimeout(r, 40));
    expect(env.messageFetchCounts["10001"]).toBe(initialCount);

    // Event for ACTIVE session 10001 with changed:["history"] MUST refetch and display new gap-filled message!
    env.messagesBySession["10001"] = [
      ...env.messagesBySession["10001"],
      {
        id: "11",
        sessionID: "10001",
        type: "text",
        senderID: "10001",
        senderName: "Bob Synth",
        time: "2026-12-28T10:01:00Z",
        content: "gap filled message",
      },
    ];
    env.emitEvent("telegram.session_state.updated", {
      sessionID: "10001",
      changed: ["history"],
    });

    await waitFor(() => {
      expect(screen.getByText("gap filled message")).toBeTruthy();
    });
    expect(env.messageFetchCounts["10001"]).toBeGreaterThan(initialCount);
  });

  it("R2-1: reconnecting -> connected transition refreshes active session messages", async () => {
    const env = setupWave1bEnv({
      sessions: [DM_SESSION],
      initialSessionID: "10001",
      initialConnectionState: "reconnecting",
      messagesBySession: {
        "10001": [
          {
            id: "10",
            sessionID: "10001",
            type: "text",
            senderID: "10001",
            senderName: "Bob Synth",
            time: "2026-12-28T10:00:00Z",
            content: "offline cached msg",
          },
        ],
      },
    });

    env.renderApp();

    await waitFor(() => {
      expect(screen.getByText("offline cached msg")).toBeTruthy();
    });
    const beforeReconnect = env.messageFetchCounts["10001"] ?? 0;

    // Transition to connected with new message available on server.
    env.setConnectionState("connected");
    env.messagesBySession["10001"] = [
      ...env.messagesBySession["10001"],
      {
        id: "12",
        sessionID: "10001",
        type: "text",
        senderID: "10001",
        senderName: "Bob Synth",
        time: "2026-12-28T10:02:00Z",
        content: "post reconnect msg",
      },
    ];
    env.emitEvent("channel.updated", {
      connectionState: "connected",
    });

    await waitFor(() => {
      expect(screen.getByText("post reconnect msg")).toBeTruthy();
    });
    expect(env.messageFetchCounts["10001"]).toBeGreaterThan(beforeReconnect);
  });

  it("1A: forum sidebar stays on chat list after clicking Back even when a new message updates the forum session", async () => {
    const env = setupWave1bEnv({
      sessions: [FORUM_SESSION, DM_SESSION],
      initialSessionID: FORUM_SESSION.id,
      topicsBySession: {
        [FORUM_SESSION.id]: [
          {
            subsessionID: "",
            anchorMessageID: "1",
            title: "General",
            unreadCount: 0,
            replyCount: 2,
          },
          {
            subsessionID: "topic:42",
            anchorMessageID: "42",
            title: "Releases",
            unreadCount: 0,
            replyCount: 5,
          },
        ],
      },
      messagesBySession: {
        [FORUM_SESSION.id]: [
          {
            id: "50",
            sessionID: FORUM_SESSION.id,
            type: "text",
            senderID: "10001",
            senderName: "Bob Synth",
            time: "2026-12-28T10:05:00Z",
            content: "forum hello",
          },
        ],
      },
    });

    env.renderApp();

    // Forum topic sidebar opens initially when active session is a forum.
    await waitFor(() => {
      expect(screen.getByTestId("forum-topic-sidebar")).toBeTruthy();
    });

    // User clicks Back to return to the chat list.
    fireEvent.click(screen.getByTestId("back-to-chats-btn"));
    await waitFor(() => {
      expect(screen.queryByTestId("forum-topic-sidebar")).toBeNull();
      expect(screen.getByTestId("folder-tabs")).toBeTruthy();
    });

    // A new message arrives in the forum (creating a new activeSession object reference in cache!).
    env.emitEvent("message.created", {
      id: "51",
      sessionID: FORUM_SESSION.id,
      type: "text",
      senderID: "10001",
      senderName: "Bob Synth",
      time: "2026-12-28T10:06:00Z",
      content: "incoming forum msg while on chat list",
    });

    await waitFor(() => {
      expect(screen.getAllByText("incoming forum msg while on chat list").length).toBeGreaterThanOrEqual(1);
    });

    // 1A invariant: sidebar MUST stay on the chat list (never bounce back to forum-topic-sidebar)!
    expect(screen.queryByTestId("forum-topic-sidebar")).toBeNull();
  });
});
