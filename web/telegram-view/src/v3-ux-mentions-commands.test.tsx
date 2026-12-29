import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { parseTelegramLink } from "./lib/telegramLinks";
import type {
  Channel,
  GroupMembersResponse,
  Message,
  Page,
  PeerProfile,
  PeerResolveResponse,
  Session,
} from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");

function makeMsg(sessionID: string, id: number, content: string, extra?: Partial<Message>): Message {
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

function setupEnv(opts: {
  sessions: Session[];
  sessionDetailsByID?: Record<string, Session>;
  messagesBySession?: Record<string, Message[]>;
  postCommentsImpl?: (args: Record<string, unknown>) => Promise<unknown>;
  resolvePeerImpl?: (args: Record<string, unknown>) => Promise<PeerResolveResponse>;
  groupMembersImpl?: (args: Record<string, unknown>) => Promise<GroupMembersResponse>;
  peerProfileImpl?: (args: Record<string, unknown>) => Promise<PeerProfile>;
  initialSessionID?: string;
  locale?: string;
  canWrite?: boolean;
  fromBackup?: boolean;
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
    canWrite: opts.canWrite ?? true,
    isAdmin: true,
    subnav: { docked: true, open: true },
    sessionID: opts.initialSessionID,
  };

  const contextListeners = new Set<(ctx: MorningViewContext) => void>();
  const eventListeners = new Set<(ev: MorningViewEvent<Record<string, unknown>>) => void>();
  const resyncListeners = new Set<(ev: MorningViewEvent<Record<string, unknown>>) => void>();
  const actionListeners = new Set<(ev: MorningViewActionEvent) => void>();
  const visibilityListeners = new Set<(v: MorningViewVisibility) => void>();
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
        const found = sessions.find((s) => s.id === sid) ?? opts.sessionDetailsByID?.[sid];
        if (!found) throw Object.assign(new Error("Not found"), { status: 404 });
        return { data: { ...found }, source };
      }
      if (reqPath === "/sessions/{sessionID}/messages") {
        const sid = options?.path?.sessionID ?? "";
        const items = opts.messagesBySession?.[sid] ?? [];
        const page: Page<Message> = { items };
        return { data: page, source };
      }
      if (reqPath === "/contacts" || reqPath === "/groups") return { data: { items: [] }, source };
      if (reqPath === "/messages/search") return { data: { groups: [{ items: [] }] }, source };
      return { data: {}, source };
    },
  );

  const apiPost = vi.fn(async () => ({ data: { messages: [] } }));

  const call = vi.fn(async (name: string, args?: Record<string, unknown>) => {
    const a = args ?? {};
    if (name === "folder.list") return { items: [] };
    if (name === "topic.list") return { items: [] };
    if (name === "session.mark_read") return { ok: true };
    if (name === "message.pinned") return { items: [], totalCount: 0 };
    if (name === "peer.presence") return { items: {} };
    if (name === "peer.online_count") return { onlineCount: 5 };
    if (name === "peer.resolve") {
      if (opts.resolvePeerImpl) return await opts.resolvePeerImpl(a);
      throw new Error("Unexpected peer.resolve");
    }
    if (name === "group.members") {
      if (opts.groupMembersImpl) return await opts.groupMembersImpl(a);
      return { members: [], totalCount: 0, hasMore: false };
    }
    if (name === "peer.profile") {
      if (opts.peerProfileImpl) return await opts.peerProfileImpl(a);
      return {
        peerID: String(a.peerID ?? ""),
        peerKind: "user",
        title: "Resolved User",
        muted: false,
      };
    }
    if (name === "post.comments") {
      if (opts.postCommentsImpl) return await opts.postCommentsImpl(a);
      return { items: [] };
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

  const openExternal = vi.fn(async () => undefined);
  const toastError = vi.fn(async () => undefined);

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
      visibilityListeners.add(fn);
      fn("visible");
      return () => visibilityListeners.delete(fn);
    },
    onEvents: vi.fn((handlers: {
      onEvent?: (ev: MorningViewEvent<Record<string, unknown>>) => void;
      onResync?: (ev: MorningViewEvent<Record<string, unknown>>) => void;
    }) => {
      if (typeof handlers?.onEvent === "function") eventListeners.add(handlers.onEvent);
      if (typeof handlers?.onResync === "function") resyncListeners.add(handlers.onResync);
      return () => {
        if (typeof handlers?.onEvent === "function") eventListeners.delete(handlers.onEvent);
        if (typeof handlers?.onResync === "function") resyncListeners.delete(handlers.onResync);
      };
    }),
    api: { get: apiGet, post: apiPost },
    call,
    openExternal,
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
    value: {
      client,
      elements: ["mk-scroll-view", "mk-split-pane", "mk-avatar", "mk-icon", "mk-lightbox", "mk-composer"],
      has: () => true,
    },
  });

  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, refetchOnWindowFocus: false } },
  });

  return {
    qc,
    apiGet,
    apiPost,
    call,
    setRoute,
    openExternal,
    toastError,
    getCurrentContext: () => currentContext,
    setLocale: (nextLocale: string) => {
      currentContext = {
        ...currentContext,
        locale: nextLocale,
      };
      contextListeners.forEach((fn) => fn(currentContext));
    },
    pushExternalRoute: (nextRoute: MorningViewRoute) => {
      currentContext = {
        ...currentContext,
        view: nextRoute.view,
        sessionID: nextRoute.sessionID,
        messageID: nextRoute.messageID,
        params: nextRoute.params
          ? Object.fromEntries(Object.entries(nextRoute.params).map(([k, v]) => [k, String(v)]))
          : undefined,
      };
      contextListeners.forEach((fn) => fn(currentContext));
    },
    channelID: currentChannel.accountID || "user:987654321",
  };
}

afterEach(() => {
  vi.useRealTimers();
});

describe("parseTelegramLink helper", () => {
  it("parses public username, message links, /s/ links, and /c/ private channel links while rejecting reserved/external URLs", () => {
    expect(parseTelegramLink("https://t.me/channel_name")).toEqual({
      kind: "username",
      username: "@channel_name",
    });
    expect(parseTelegramLink("https://telegram.me/channel_name/42")).toEqual({
      kind: "username",
      username: "@channel_name",
      messageID: "42",
    });
    expect(parseTelegramLink("https://t.me/s/channel_name/42")).toEqual({
      kind: "username",
      username: "@channel_name",
      messageID: "42",
    });
    expect(parseTelegramLink("https://t.me/c/999000/88")).toEqual({
      kind: "private_channel",
      sessionID: "-1000000999000",
      messageID: "88",
    });
    expect(parseTelegramLink("https://t.me/c/1234567/77")).toEqual({
      kind: "private_channel",
      sessionID: "-1000001234567",
      messageID: "77",
    });
    expect(parseTelegramLink("https://t.me/c/1999888/77")).toEqual({
      kind: "private_channel",
      sessionID: "-1000001999888",
      messageID: "77",
    });
    expect(parseTelegramLink("https://t.me/c/1234567/5/77")).toEqual({
      kind: "private_channel",
      sessionID: "-1000001234567",
      messageID: "77",
    });
    expect(parseTelegramLink("https://t.me/c/1234567890/99")).toEqual({
      kind: "private_channel",
      sessionID: "-1001234567890",
      messageID: "99",
    });
    expect(parseTelegramLink("https://t.me/c/0/77")).toBeNull();
    expect(parseTelegramLink("https://t.me/addstickers/pack1")).toBeNull();
    expect(parseTelegramLink("https://t.me/joinchat/AAAA")).toBeNull();
    expect(parseTelegramLink("https://t.me/+invitehash123")).toBeNull();
    expect(parseTelegramLink("https://t.me/boost/channel_name")).toBeNull();
    expect(parseTelegramLink("https://example.com/channel_name")).toBeNull();
  });
});

describe("v3.0 UX mentions, links, system actors, and composer autocomplete", () => {
  it("1. System message shows clickable actor name and skips actorless/already-prefixed system messages", async () => {
    const groupSession: Session = {
      id: "-1001001",
      name: "Core Dev Group",
      content: "Alice joined",
      payload: { telegram: { chatType: "supergroup", membership: "joined" } },
    };

    const env = setupEnv({
      sessions: [groupSession],
      initialSessionID: groupSession.id,
      messagesBySession: {
        [groupSession.id]: [
          makeMsg(groupSession.id, 1, "通过邀请链接加入了群组", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
            payload: { telegram: { senderUsername: "alice_dev" } },
          }),
          makeMsg(groupSession.id, 2, "群组已升级为超级群组", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
          }),
          makeMsg(groupSession.id, 3, "由群组「老群」升级而来", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
          }),
          makeMsg(groupSession.id, 4, "Alice 置顶了一条消息", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
          }),
        ],
      },
      peerProfileImpl: async () => ({
        peerID: "20001",
        peerKind: "user",
        title: "Alice",
        username: "alice_dev",
        muted: false,
      }),
    });

    render(<App queryClient={env.qc} />);

    // Message 1 should prepend clickable Alice actor button
    const actorBtn = await screen.findByTestId("system-message-actor");
    expect(actorBtn).toHaveTextContent("Alice");
    const msg1El = actorBtn.closest('[data-message-id="1"]') as HTMLElement;
    expect(msg1El).toHaveTextContent("Alice 通过邀请链接加入了群组");

    // Clicking actor opens UserProfilePopover
    fireEvent.click(actorBtn);
    const popover = await screen.findByTestId("user-profile-popover");
    expect(popover).toHaveTextContent("Alice");

    // Actorless messages (2, 3) and already-prefixed message (4) must NOT render system-message-actor
    const allActors = screen.getAllByTestId("system-message-actor");
    expect(allActors).toHaveLength(1);
    expect(screen.getByText("群组已升级为超级群组")).toBeInTheDocument();
    expect(screen.getByText("由群组「老群」升级而来")).toBeInTheDocument();
    expect(screen.getByText("Alice 置顶了一条消息")).toBeInTheDocument();
  });

  it("2. Clickable @mention (local + remote peer.resolve), t.me/ links, text_mention, and /command in MessageItem & BroadcastCard", async () => {
    const groupSession: Session = {
      id: "-1002001",
      name: "Engineering",
      content: "Check @news_chan",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "eng_group",
          membership: "joined",
          botCommands: [{ command: "help", description: "Show help", botUsername: "ops_bot" }],
        },
      },
    };
    const localChannelSession: Session = {
      id: "-1002002",
      name: "News Channel",
      content: "Latest post",
      payload: {
        telegram: {
          chatType: "channel",
          username: "news_chan",
          membership: "joined",
          canPost: false,
        },
      },
    };
    const remoteResolvedSession: Session = {
      id: "-1002009",
      name: "Remote Channel",
      content: "Remote hello",
      payload: {
        telegram: {
          chatType: "channel",
          username: "remote_chan",
          membership: "preview",
          canPost: false,
        },
      },
    };

    const env = setupEnv({
      sessions: [groupSession, localChannelSession],
      sessionDetailsByID: {
        [remoteResolvedSession.id]: remoteResolvedSession,
      },
      initialSessionID: groupSession.id,
      messagesBySession: {
        [groupSession.id]: [
          makeMsg(
            groupSession.id,
            10,
            "Hi Bob, check @news_chan and https://t.me/news_chan/42 and /help or https://example.com/docs",
            {
              payload: {
                telegram: {
                  entities: [
                    { type: "mention", offset: 3, length: 3, userID: "30005" },
                    { type: "mention", offset: 14, length: 10 },
                    { type: "url", offset: 29, length: 25 },
                    { type: "bot_command", offset: 59, length: 5 },
                    { type: "text_link", offset: 68, length: 24, url: "https://example.com/docs" },
                  ],
                },
              },
            },
          ),
        ],
        [localChannelSession.id]: [
          makeMsg(localChannelSession.id, 42, "Follow @remote_chan or https://t.me/c/999000/88", {
            payload: {
              telegram: {
                entities: [
                  { type: "mention", offset: 7, length: 12 },
                  { type: "text_link", offset: 23, length: 24, url: "https://t.me/c/999000/88" },
                ],
              },
            },
          }),
        ],
        [remoteResolvedSession.id]: [],
      },
      resolvePeerImpl: async (args) => {
        expect(args.query).toBe("@remote_chan");
        return {
          sessionID: remoteResolvedSession.id,
          chatType: "channel",
          title: "Remote Channel",
          username: "remote_chan",
        };
      },
      peerProfileImpl: async (args) => ({
        peerID: String(args.peerID),
        peerKind: "user",
        title: "Bob Mentioned",
        muted: false,
      }),
    });

    render(<App queryClient={env.qc} />);

    // 2a. Clicking text_mention (entity.userID = 30005) opens UserProfilePopover
    const textMentionBtn = await screen.findByTestId("rich-text-mention-user");
    expect(textMentionBtn).toHaveTextContent("Bob");
    fireEvent.click(textMentionBtn);
    const popover = await screen.findByTestId("user-profile-popover");
    await waitFor(() => {
      expect(popover).toHaveTextContent("Bob Mentioned");
    });

    // 2b. Clicking /help prefills composer with "/help "
    const cmdBtn = screen.getByTestId("rich-text-bot-command");
    expect(cmdBtn).toHaveTextContent("/help");
    fireEvent.click(cmdBtn);
    const composer = screen.getByRole("textbox");
    expect(composer).toHaveValue("/help ");

    // 2c. Clicking external non-Telegram link calls openExternal
    const extLink = screen.getByRole("link", { name: "https://example.com/docs" });
    fireEvent.click(extLink);
    expect(env.openExternal).toHaveBeenCalledWith("https://example.com/docs");
    env.openExternal.mockClear();

    // 2d. Clicking @news_chan in MessageItem matches local session directly (no peer.resolve)
    const localMentionBtn = screen.getByTestId("rich-text-mention");
    expect(localMentionBtn).toHaveTextContent("@news_chan");
    fireEvent.click(localMentionBtn);
    await waitFor(() => {
      expect(env.getCurrentContext().sessionID).toBe(localChannelSession.id);
      expect(env.getCurrentContext().messageID).toBeUndefined();
    });
    expect(env.call).not.toHaveBeenCalledWith("peer.resolve", expect.anything());

    // 2e. Clicking https://t.me/c/999000/88 in BroadcastCard navigates to TDLib arithmetic ID -1000000999000 msg 88 without openExternal
    const privateTmeLink = await screen.findByRole("link", { name: "https://t.me/c/999000/88" });
    fireEvent.click(privateTmeLink);
    await waitFor(() => {
      expect(env.getCurrentContext().sessionID).toBe("-1000000999000");
      expect(env.getCurrentContext().messageID).toBe("88");
    });
    expect(env.openExternal).not.toHaveBeenCalled();

    // Navigate back to Engineering group and test https://t.me/news_chan/42 in-app message jump
    fireEvent.click(screen.getByText("Engineering"));
    const tmeLink = await screen.findByRole("link", { name: "https://t.me/news_chan/42" });
    fireEvent.click(tmeLink);
    await waitFor(() => {
      expect(env.getCurrentContext().sessionID).toBe(localChannelSession.id);
      expect(env.getCurrentContext().messageID).toBe("42");
    });
    expect(env.openExternal).not.toHaveBeenCalled();

    // 2f. In BroadcastCard, clicking @remote_chan resolves remotely via peer.resolve (real Go shape without fake session)
    // and loads preview session via GET /sessions/{sessionID}!
    const remoteMentionBtn = await screen.findByTestId("rich-text-mention");
    expect(remoteMentionBtn).toHaveTextContent("@remote_chan");
    fireEvent.click(remoteMentionBtn);
    await waitFor(() => {
      expect(env.getCurrentContext().sessionID).toBe(remoteResolvedSession.id);
    });
    expect(env.call).toHaveBeenCalledWith("peer.resolve", { query: "@remote_chan" });
    expect(await screen.findByTestId("membership-preview-footer")).toBeInTheDocument();
  });

  it("3. Composer / slash autocomplete works in both Bot DM and Group/Supergroup (with @botUsername) with keyboard navigation", async () => {
    const botSession: Session = {
      id: "50001",
      name: "Helper Bot",
      content: "Welcome",
      payload: {
        telegram: {
          chatType: "bot",
          membership: "joined",
          botCommands: [
            { command: "start", description: "Start bot" },
            { command: "status", description: "Check status" },
          ],
        },
      },
    };
    const groupSession: Session = {
      id: "-1003001",
      name: "Ops Group",
      content: "Hello",
      payload: {
        telegram: {
          chatType: "supergroup",
          membership: "joined",
          botCommands: [
            { command: "poll", description: "Create a poll", botUsername: "poll_bot" },
            { command: "deploy", description: "Deploy service", botUsername: "ci_bot" },
          ],
        },
      },
    };

    const env = setupEnv({
      sessions: [botSession, groupSession],
      initialSessionID: botSession.id,
      messagesBySession: { [botSession.id]: [], [groupSession.id]: [] },
      locale: "en",
    });

    render(<App queryClient={env.qc} />);

    // Bot DM: typing "/" immediately shows ALL commands; ArrowDown + Enter selects /status
    const botComposer = await screen.findByRole("textbox", { name: /Message Helper Bot/ });
    fireEvent.change(botComposer, { target: { value: "/", selectionStart: 1 } });
    const botListbox = await screen.findByTestId("slash-command-listbox");
    expect(within(botListbox).getByText("/start")).toBeInTheDocument();
    expect(within(botListbox).getByText("/status")).toBeInTheDocument();

    fireEvent.keyDown(botComposer, { key: "ArrowDown" });
    fireEvent.keyDown(botComposer, { key: "Enter" });
    expect(botComposer).toHaveValue("/status ");
    expect(screen.queryByTestId("slash-command-listbox")).not.toBeInTheDocument();

    // Switch to Supergroup: typing "/" shows commands with @botUsername; selecting inserts /deploy@ci_bot
    fireEvent.click(screen.getByText("Ops Group"));
    const groupComposer = await screen.findByRole("textbox", { name: /Message Ops Group/ });
    fireEvent.change(groupComposer, { target: { value: "/de", selectionStart: 3 } });
    const groupListbox = await screen.findByTestId("slash-command-listbox");
    expect(within(groupListbox).getByText(/@ci_bot/)).toBeInTheDocument();
    expect(within(groupListbox).queryByText(/\/poll/)).not.toBeInTheDocument();

    fireEvent.keyDown(groupComposer, { key: "Enter" });
    expect(groupComposer).toHaveValue("/deploy@ci_bot ");
    expect(screen.queryByTestId("slash-command-listbox")).not.toBeInTheDocument();
  });

  it("4. Composer @ mention autocomplete in Group/Supergroup: instant recent speakers + debounced group.members, ignores emails, supports keyboard replacement", async () => {
    const groupSession: Session = {
      id: "-1004001",
      name: "Design Team",
      content: "Hi",
      payload: {
        telegram: {
          chatType: "supergroup",
          membership: "joined",
        },
      },
    };

    const env = setupEnv({
      sessions: [groupSession],
      initialSessionID: groupSession.id,
      messagesBySession: {
        [groupSession.id]: [
          makeMsg(groupSession.id, 1, "Morning everyone", {
            senderID: "40001",
            senderName: "Bob Builder",
            payload: { telegram: { senderUsername: "bob_dev" } },
          }),
          makeMsg(groupSession.id, 2, "Ready for review", {
            senderID: "40002",
            senderName: "Charlie NoHandle",
          }),
        ],
      },
      groupMembersImpl: async (args) => ({
        members: [
          {
            userID: "40001",
            name: "Bob Builder",
            username: "bob_dev",
            role: "member",
          },
          {
            userID: "40003",
            name: "Bobby Remote",
            username: "bobby_remote",
            role: "admin",
          },
        ],
        totalCount: 2,
        hasMore: false,
        ...(args.query ? {} : {}),
      }),
      locale: "en",
    });

    render(<App queryClient={env.qc} />);

    // Wait for messages to load so recent speakers are populated
    await screen.findByText("Morning everyone");

    const composer = screen.getByRole("textbox", { name: /Message Design Team/ });

    // Email address must NOT trigger mention autocomplete
    fireEvent.change(composer, { target: { value: "email a@b.com", selectionStart: 13 } });
    expect(screen.queryByTestId("mention-autocomplete-menu")).not.toBeInTheDocument();

    // Typing "hello @bo" immediately shows recent speaker Bob Builder (0ms latency)
    fireEvent.change(composer, { target: { value: "hello @bo", selectionStart: 9 } });
    const menu = await screen.findByTestId("mention-autocomplete-menu");
    expect(within(menu).getByTestId("mention-option-40001")).toHaveTextContent("Bob Builder");
    expect(within(menu).getByTestId("mention-option-40001")).toHaveTextContent("@bob_dev");

    // After debounce, remote group.members merges Bobby Remote and dedupes Bob Builder (40001)
    await waitFor(() => {
      expect(within(menu).getByTestId("mention-option-40003")).toHaveTextContent("Bobby Remote");
    });
    expect(within(menu).getAllByTestId("mention-option-40001")).toHaveLength(1);
    expect(env.call).toHaveBeenCalledWith(
      "group.members",
      expect.objectContaining({
        sessionID: groupSession.id,
        filter: "search",
        query: "bo",
        limit: 20,
      }),
    );

    // Keyboard ArrowDown + Enter selects Bobby Remote -> replaces "@bo" with "@bobby_remote "
    fireEvent.keyDown(composer, { key: "ArrowDown" });
    fireEvent.keyDown(composer, { key: "Enter" });
    expect(composer).toHaveValue("hello @bobby_remote ");
    expect(screen.queryByTestId("mention-autocomplete-menu")).not.toBeInTheDocument();

    // Selecting a user without username inserts displayName + space
    fireEvent.change(composer, { target: { value: "ping @ch", selectionStart: 8 } });
    const menu2 = await screen.findByTestId("mention-autocomplete-menu");
    expect(within(menu2).getByTestId("mention-option-40002")).toHaveTextContent("Charlie NoHandle");
    fireEvent.keyDown(composer, { key: "Tab" });
    expect(composer).toHaveValue("ping Charlie NoHandle ");
  });

  it("5. M1: Stale peer.resolve response never hijacks navigation or triggers session.mark_read after newer click or external route change", async () => {
    const groupSession: Session = {
      id: "-1005001",
      name: "Main Group",
      content: "Links",
      payload: { telegram: { chatType: "supergroup", membership: "joined" } },
    };
    const localUserSession: Session = {
      id: "60001",
      name: "Local User",
      content: "Hi",
      payload: { telegram: { chatType: "private", username: "local_user", membership: "joined" } },
    };
    const remoteSlowSession: Session = {
      id: "60002",
      name: "Remote Slow",
      content: "Slow",
      payload: {
        telegram: {
          chatType: "private",
          username: "remote_slow",
          membership: "joined",
          unreadCount: 3,
          readInboxMaxID: 1,
          lastMsgID: 5,
        },
      },
    };
    const remoteFastSession: Session = {
      id: "60003",
      name: "Remote Fast",
      content: "Fast",
      payload: { telegram: { chatType: "private", username: "remote_fast", membership: "joined" } },
    };

    let resolveSlow!: (v: PeerResolveResponse) => void;
    let rejectSlow2!: (err: Error) => void;
    let resolveFast!: (v: PeerResolveResponse) => void;
    let slowCalls = 0;

    const env = setupEnv({
      sessions: [groupSession, localUserSession],
      sessionDetailsByID: {
        [remoteSlowSession.id]: remoteSlowSession,
        [remoteFastSession.id]: remoteFastSession,
      },
      initialSessionID: groupSession.id,
      messagesBySession: {
        [groupSession.id]: [
          makeMsg(
            groupSession.id,
            1,
            "Ping @remote_slow then @local_user or https://t.me/remote_fast/102",
            {
              payload: {
                telegram: {
                  entities: [
                    { type: "mention", offset: 5, length: 12 },
                    { type: "mention", offset: 23, length: 11 },
                    { type: "url", offset: 38, length: 28 },
                  ],
                },
              },
            },
          ),
        ],
        [localUserSession.id]: [makeMsg(localUserSession.id, 1, "Local message")],
        [remoteSlowSession.id]: [makeMsg(remoteSlowSession.id, 5, "Unread slow message")],
        [remoteFastSession.id]: [makeMsg(remoteFastSession.id, 102, "Fast target message")],
      },
      resolvePeerImpl: (args) => {
        if (args.query === "@remote_slow") {
          slowCalls += 1;
          if (slowCalls === 1) {
            return new Promise<PeerResolveResponse>((res) => {
              resolveSlow = res;
            });
          }
          return new Promise<PeerResolveResponse>((_res, rej) => {
            rejectSlow2 = rej;
          });
        }
        return new Promise<PeerResolveResponse>((res) => {
          resolveFast = res;
        });
      },
    });

    render(<App queryClient={env.qc} />);

    const mentionBtns = await screen.findAllByTestId("rich-text-mention");
    const slowBtn = mentionBtns.find((b) => b.textContent === "@remote_slow")!;
    const localBtn = mentionBtns.find((b) => b.textContent === "@local_user")!;

    // Click @remote_slow (pending), then immediately click local @local_user
    fireEvent.click(slowBtn);
    fireEvent.click(localBtn);

    await waitFor(() => {
      expect(env.getCurrentContext().sessionID).toBe(localUserSession.id);
    });

    // Late resolution of @remote_slow must be ignored completely (no route hijack, no mark_read)
    resolveSlow({
      sessionID: remoteSlowSession.id,
      chatType: "private",
      title: "Remote Slow",
      username: "remote_slow",
    });
    await new Promise((r) => setTimeout(r, 30));

    expect(env.getCurrentContext().sessionID).toBe(localUserSession.id);
    expect(env.call).not.toHaveBeenCalledWith(
      "session.mark_read",
      expect.objectContaining({ sessionID: remoteSlowSession.id }),
    );

    // Navigate back to Main Group: click @remote_slow (will reject later), then click https://t.me/remote_fast/102
    fireEvent.click(screen.getByText("Main Group"));
    const mentionBtns2 = await screen.findAllByTestId("rich-text-mention");
    const slowBtn2 = mentionBtns2.find((b) => b.textContent === "@remote_slow")!;
    const fastLink = screen.getByRole("link", { name: "https://t.me/remote_fast/102" });

    fireEvent.click(slowBtn2);
    fireEvent.click(fastLink);

    resolveFast({
      sessionID: remoteFastSession.id,
      chatType: "private",
      title: "Remote Fast",
      username: "remote_fast",
    });

    await waitFor(() => {
      expect(env.getCurrentContext().sessionID).toBe(remoteFastSession.id);
      expect(env.getCurrentContext().messageID).toBe("102");
    });

    // Stale rejection must NOT toast an error or disturb navigation
    rejectSlow2(new Error("stale timeout"));
    await new Promise((r) => setTimeout(r, 30));
    expect(env.getCurrentContext().sessionID).toBe(remoteFastSession.id);
    expect(env.toastError).not.toHaveBeenCalled();

    // External host route change while resolvePeer is pending also cancels stale response
    fireEvent.click(screen.getByText("Main Group"));
    const mentionBtns3 = await screen.findAllByTestId("rich-text-mention");
    const slowBtn3 = mentionBtns3.find((b) => b.textContent === "@remote_slow")!;
    let resolveSlow3!: (v: PeerResolveResponse) => void;
    const prevImpl = env.call.getMockImplementation();
    env.call.mockImplementation(async (name: string, args?: Record<string, unknown>) => {
      if (name === "peer.resolve" && args?.query === "@remote_slow") {
        return await new Promise<PeerResolveResponse>((res) => {
          resolveSlow3 = res;
        });
      }
      return prevImpl ? prevImpl(name, args) : {};
    });
    fireEvent.click(slowBtn3);
    await waitFor(() => {
      expect(resolveSlow3).toBeTypeOf("function");
    });
    env.pushExternalRoute({ sessionID: localUserSession.id });
    await waitFor(() => {
      expect(env.getCurrentContext().sessionID).toBe(localUserSession.id);
    });
    resolveSlow3({
      sessionID: remoteSlowSession.id,
      chatType: "private",
      title: "Remote Slow",
      username: "remote_slow",
    });
    await new Promise((r) => setTimeout(r, 30));
    expect(env.getCurrentContext().sessionID).toBe(localUserSession.id);
    expect(env.call).not.toHaveBeenCalledWith(
      "session.mark_read",
      expect.objectContaining({ sessionID: remoteSlowSession.id }),
    );
  });

  it("5b. M1 (R2): in-session pin and reply jumps (loaded & unloaded) invalidate in-flight peer.resolve without switching, auto-reading, or showing stale error toast", async () => {
    const groupSession: Session = {
      id: "-55555",
      name: "Core Group",
      content: "Reply latest",
      payload: {
        telegram: {
          chatType: "group",
          membership: "joined",
          pinnedMsgID: 42,
        },
      },
    };
    const remoteGroupSession: Session = {
      id: "-1001234567890",
      name: "Remote Unread Group",
      content: "Unread 102",
      payload: {
        telegram: {
          chatType: "supergroup",
          membership: "joined",
          username: "remote_user",
          unreadCount: 2,
          readInboxMaxID: 100,
        },
      },
    };

    const runCase = async (entry: "pin" | "reply", targetLoaded: boolean, rejectStale = false) => {
      const targetMsg = makeMsg(groupSession.id, 42, "Historical target 42");
      const mentionMsg = makeMsg(groupSession.id, 899, "Check @remote_user", {
        payload: {
          telegram: {
            entities: [{ type: "mention", offset: 6, length: 12 }],
          },
        },
      });
      const replyMsg = makeMsg(groupSession.id, 900, "Replying to 42", {
        payload: {
          telegram: {
            reply: {
              messageID: "42",
              senderID: "10001",
              senderName: "Alice",
              snippet: "Historical target 42",
            },
          },
        },
      });

      const initialMessages = targetLoaded ? [targetMsg, mentionMsg, replyMsg] : [mentionMsg, replyMsg];
      let resolvePending!: (res: PeerResolveResponse) => void;
      let rejectPending!: (err: Error) => void;

      const env = setupEnv({
        sessions: [groupSession],
        sessionDetailsByID: {
          [remoteGroupSession.id]: remoteGroupSession,
        },
        initialSessionID: groupSession.id,
        messagesBySession: {
          [groupSession.id]: initialMessages,
          [remoteGroupSession.id]: [
            makeMsg(remoteGroupSession.id, 100, "Msg 100"),
            makeMsg(remoteGroupSession.id, 101, "Msg 101"),
            makeMsg(remoteGroupSession.id, 102, "Msg 102"),
          ],
        },
        resolvePeerImpl: () =>
          new Promise<PeerResolveResponse>((res, rej) => {
            resolvePending = res;
            rejectPending = rej;
          }),
        locale: "en",
      });

      const origCallImpl = env.call.getMockImplementation();
      env.call.mockImplementation(async (name: string, args?: Record<string, unknown>) => {
        if (name === "message.pinned") {
          return {
            items: [
              {
                messageID: "42",
                senderName: "Alice",
                snippet: "Historical target 42",
              },
            ],
            totalCount: 1,
          };
        }
        if (name === "message.context") {
          return {
            anchorMessageID: "42",
            messages: [targetMsg],
            hasOlder: false,
            hasNewer: true,
          };
        }
        return origCallImpl ? origCallImpl(name, args) : {};
      });

      const view = render(<App queryClient={env.qc} />);
      const mentionBtn = await screen.findByTestId("rich-text-mention");
      if (entry === "pin") {
        await screen.findByTestId("pinned-bar");
      }

      // 1. Click @remote_user so peer.resolve is in-flight
      fireEvent.click(mentionBtn);
      await waitFor(() => {
        expect(resolvePending).toBeTypeOf("function");
      });

      // 2. Trigger in-session navigation (pin or reply) while peer.resolve is pending
      if (entry === "pin") {
        fireEvent.click(screen.getByTestId("pinned-bar-jump"));
      } else {
        fireEvent.click(screen.getByTestId("quote-block"));
      }

      // Wait until target 42 is rendered/flashed
      await waitFor(() => {
        expect(screen.getAllByText("Historical target 42").length).toBeGreaterThan(0);
      });

      // 3. Release stale peer.resolve (success or error)
      if (rejectStale) {
        rejectPending(new Error("stale network failure"));
      } else {
        resolvePending({
          sessionID: remoteGroupSession.id,
          chatType: "supergroup",
          title: remoteGroupSession.name ?? "Remote Unread Group",
          username: "remote_user",
        });
      }

      // Wait past the 400ms auto-read timer window
      await new Promise((r) => setTimeout(r, 450));

      expect(env.getCurrentContext().sessionID).toBe(groupSession.id);
      expect(screen.getAllByText("Historical target 42").length).toBeGreaterThan(0);
      expect(env.call).not.toHaveBeenCalledWith(
        "session.mark_read",
        expect.objectContaining({ sessionID: remoteGroupSession.id }),
      );
      if (rejectStale) {
        expect(env.toastError).not.toHaveBeenCalled();
      }
      view.unmount();
    };

    await runCase("pin", true);
    await runCase("pin", false);
    await runCase("reply", true);
    await runCase("reply", false);
    await runCase("reply", false, true);
  });

  it("6. M3: Pressing Enter/Tab while @ mention menu is still loading does NOT submit unfinished draft", async () => {
    const groupSession: Session = {
      id: "-1006001",
      name: "Loading Mention Group",
      content: "Hi",
      payload: { telegram: { chatType: "supergroup", membership: "joined" } },
    };

    const env = setupEnv({
      sessions: [groupSession],
      initialSessionID: groupSession.id,
      messagesBySession: { [groupSession.id]: [] },
      groupMembersImpl: () => new Promise<GroupMembersResponse>(() => {}),
      locale: "en",
    });

    render(<App queryClient={env.qc} />);

    const composer = await screen.findByRole("textbox", { name: /Message Loading Mention Group/ });
    fireEvent.change(composer, { target: { value: "hello @zh", selectionStart: 9 } });

    // Mention menu is visibly open in loading state with 0 candidates
    const menu = await screen.findByTestId("mention-autocomplete-menu");
    expect(menu).toBeInTheDocument();

    // Enter and Tab must NOT submit or alter draft while loading
    fireEvent.keyDown(composer, { key: "Enter" });
    fireEvent.keyDown(composer, { key: "Tab" });
    fireEvent.keyDown(composer, { key: "ArrowDown" });
    fireEvent.keyDown(composer, { key: "ArrowUp" });

    expect(env.apiPost).not.toHaveBeenCalled();
    expect(composer).toHaveValue("hello @zh");
    expect(screen.getByTestId("mention-autocomplete-menu")).toBeInTheDocument();

    // Escape dismisses loading menu while keeping draft intact
    fireEvent.keyDown(composer, { key: "Escape" });
    expect(screen.queryByTestId("mention-autocomplete-menu")).not.toBeInTheDocument();
    expect(composer).toHaveValue("hello @zh");
  });

  it("7. M4: Remote group.members merge preserves keyboard-selected mention candidate instead of resetting to index 0", async () => {
    const groupSession: Session = {
      id: "-1007001",
      name: "Mention Selection Group",
      content: "Hi",
      payload: { telegram: { chatType: "supergroup", membership: "joined" } },
    };

    let resolveMembers!: (res: GroupMembersResponse) => void;

    const env = setupEnv({
      sessions: [groupSession],
      initialSessionID: groupSession.id,
      messagesBySession: {
        [groupSession.id]: [
          makeMsg(groupSession.id, 1, "First", {
            senderID: "70002",
            senderName: "Alice",
            payload: { telegram: { senderUsername: "alice2" } },
          }),
          makeMsg(groupSession.id, 2, "Second", {
            senderID: "70001",
            senderName: "Albert",
            payload: { telegram: { senderUsername: "albert1" } },
          }),
        ],
      },
      groupMembersImpl: () =>
        new Promise<GroupMembersResponse>((res) => {
          resolveMembers = res;
        }),
      locale: "en",
    });

    render(<App queryClient={env.qc} />);
    await screen.findByText("Second");

    const composer = screen.getByRole("textbox", { name: /Message Mention Selection Group/ });
    fireEvent.change(composer, { target: { value: "hi @al", selectionStart: 6 } });

    const menu = await screen.findByTestId("mention-autocomplete-menu");
    // Recent speakers ordered newest-first: Albert (70001) at index 0, Alice (70002) at index 1
    expect(within(menu).getByTestId("mention-option-70001")).toHaveAttribute("aria-selected", "true");

    // User presses ArrowDown to highlight Alice (70002)
    fireEvent.keyDown(composer, { key: "ArrowDown" });
    expect(within(menu).getByTestId("mention-option-70002")).toHaveAttribute("aria-selected", "true");

    // Wait for debounce to dispatch group.members, then resolve with Alex (70003)
    await waitFor(() => {
      expect(resolveMembers).toBeTypeOf("function");
    });
    resolveMembers({
      members: [
        { userID: "70003", name: "Alex", username: "alex0", role: "member" },
        { userID: "70001", name: "Albert", username: "albert1", role: "member" },
        { userID: "70002", name: "Alice", username: "alice2", role: "member" },
      ],
      totalCount: 3,
      hasMore: false,
    });

    await waitFor(() => {
      expect(within(menu).getByTestId("mention-option-70003")).toBeInTheDocument();
    });

    // Alice (70002) must STILL be selected after remote merge!
    expect(within(menu).getByTestId("mention-option-70002")).toHaveAttribute("aria-selected", "true");

    // Pressing Enter inserts @alice2 (NOT @albert1)
    fireEvent.keyDown(composer, { key: "Enter" });
    expect(composer).toHaveValue("hi @alice2 ");
  });

  it("8. M5: Clicking a /command preserves existing unsent draft at end or mid-text caret", async () => {
    const groupSession: Session = {
      id: "-1008001",
      name: "Draft Group",
      content: "Run /help",
      payload: { telegram: { chatType: "supergroup", membership: "joined" } },
    };

    const env = setupEnv({
      sessions: [groupSession],
      initialSessionID: groupSession.id,
      messagesBySession: {
        [groupSession.id]: [
          makeMsg(groupSession.id, 1, "Run /help now", {
            payload: {
              telegram: {
                entities: [{ type: "bot_command", offset: 4, length: 5 }],
              },
            },
          }),
        ],
      },
      locale: "en",
    });

    render(<App queryClient={env.qc} />);

    const cmdBtn = await screen.findByTestId("rich-text-bot-command");
    const composer = screen.getByRole("textbox", { name: /Message Draft Group/ }) as HTMLTextAreaElement;

    // 8a. Non-empty draft at end -> appends with leading space without wiping draft
    fireEvent.change(composer, { target: { value: "Unsent draft", selectionStart: 12 } });
    composer.setSelectionRange(12, 12);
    fireEvent.click(cmdBtn);
    expect(composer).toHaveValue("Unsent draft /help ");

    // 8b. Mid-text caret -> inserts cleanly at caret without overwriting unselected text
    fireEvent.change(composer, { target: { value: "hello world", selectionStart: 5 } });
    composer.setSelectionRange(5, 5);
    fireEvent.click(cmdBtn);
    expect(composer).toHaveValue("hello /help world");
  });

  it("9. M6: Partial inline formatting inside @mention, /bot_command, and url preserves full action target", async () => {
    const groupSession: Session = {
      id: "-1009001",
      name: "Formatted Entities Group",
      content: "Formatted",
      payload: { telegram: { chatType: "supergroup", membership: "joined" } },
    };
    const newsSession: Session = {
      id: "-1009002",
      name: "News",
      content: "News",
      payload: { telegram: { chatType: "channel", username: "news_chan", membership: "joined", canPost: false } },
    };
    const remoteUserSession: Session = {
      id: "90009",
      name: "Remote User",
      content: "Hi",
      payload: { telegram: { chatType: "private", username: "remote_user", membership: "joined" } },
    };

    // Text: "Ping @remote_user and /help or https://t.me/news_chan/42"
    //        01234567890123456789012345678901234567890123456789012345
    // @remote_user: offset 5, length 12 ("_user" is offset 12, length 5)
    // /help: offset 22, length 5 ("help" is offset 23, length 4)
    // https://t.me/news_chan/42: offset 31, length 25 ("news_chan/42" is offset 44, length 12)
    const env = setupEnv({
      sessions: [groupSession, newsSession],
      sessionDetailsByID: { [remoteUserSession.id]: remoteUserSession },
      initialSessionID: groupSession.id,
      messagesBySession: {
        [groupSession.id]: [
          makeMsg(
            groupSession.id,
            1,
            "Ping @remote_user and /help or https://t.me/news_chan/42",
            {
              payload: {
                telegram: {
                  entities: [
                    { type: "mention", offset: 5, length: 12 },
                    { type: "bold", offset: 12, length: 5 },
                    { type: "bot_command", offset: 22, length: 5 },
                    { type: "bold", offset: 23, length: 4 },
                    { type: "url", offset: 31, length: 25 },
                    { type: "italic", offset: 44, length: 12 },
                  ],
                },
              },
            },
          ),
        ],
        [newsSession.id]: [makeMsg(newsSession.id, 42, "Article 42")],
        [remoteUserSession.id]: [],
      },
      resolvePeerImpl: async (args) => ({
        sessionID: remoteUserSession.id,
        chatType: "private",
        title: "Remote User",
        username: "remote_user",
        ...(args.query === "@remote_user" ? {} : { title: "WRONG" }),
      }),
      locale: "en",
    });

    render(<App queryClient={env.qc} />);

    // Clicking the bold "help" portion of "/help" must insert "/help " (not "help ")
    const boldHelp = await screen.findByText("help");
    fireEvent.click(boldHelp);
    const composer = screen.getByRole("textbox", { name: /Message Formatted Entities Group/ });
    expect(composer).toHaveValue("/help ");

    // Clicking the italic "news_chan/42" portion of the URL must navigate to newsSession msg 42
    const italicUrlPart = screen.getByText("news_chan/42");
    fireEvent.click(italicUrlPart);
    await waitFor(() => {
      expect(env.getCurrentContext().sessionID).toBe(newsSession.id);
      expect(env.getCurrentContext().messageID).toBe("42");
    });
    expect(env.openExternal).not.toHaveBeenCalled();

    // Navigate back and click the bold "_user" portion of "@remote_user" -> resolves "@remote_user"
    fireEvent.click(screen.getByText("Formatted Entities Group"));
    const boldUserPart = await screen.findByText("_user");
    fireEvent.click(boldUserPart);
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.resolve", { query: "@remote_user" });
      expect(env.getCurrentContext().sessionID).toBe(remoteUserSession.id);
    });
  });

  it("10. M7: Writable BroadcastCard and replyable DiscussionDrawer comments support clickable /command insertion preserving drafts", async () => {
    const writableChannel: Session = {
      id: "-10010001",
      name: "Admin Broadcast",
      content: "Post",
      payload: {
        telegram: {
          chatType: "channel",
          username: "admin_bc",
          membership: "joined",
          canPost: true,
        },
      },
    };
    const readonlyChannel: Session = {
      id: "-10010002",
      name: "Readonly Broadcast",
      content: "Post",
      payload: {
        telegram: {
          chatType: "channel",
          username: "ro_bc",
          membership: "joined",
          canPost: false,
        },
      },
    };

    const env = setupEnv({
      sessions: [writableChannel, readonlyChannel],
      initialSessionID: writableChannel.id,
      messagesBySession: {
        [writableChannel.id]: [
          makeMsg(writableChannel.id, 10, "Use /announce for release notes", {
            payload: {
              telegram: {
                entities: [{ type: "bot_command", offset: 4, length: 9 }],
                replies: {
                  count: 1,
                  discussionSessionID: "-10099999",
                  discussionRootMessageID: "50",
                  canComment: true,
                },
              },
            },
          }),
        ],
        [readonlyChannel.id]: [
          makeMsg(readonlyChannel.id, 11, "Use /readonlycmd here", {
            payload: {
              telegram: {
                entities: [{ type: "bot_command", offset: 4, length: 12 }],
              },
            },
          }),
        ],
      },
      postCommentsImpl: async () => ({
        discussionSessionID: "-10099999",
        discussionRootMessageID: "50",
        items: [
          makeMsg("-10099999", 51, "Check /status right now", {
            senderID: "30001",
            senderName: "Commenter",
            payload: {
              telegram: {
                entities: [{ type: "bot_command", offset: 6, length: 7 }],
              },
            },
          }),
        ],
      }),
      locale: "en",
    });

    render(<App queryClient={env.qc} />);

    // Writable BroadcastCard: clicking /announce preserves draft in channel composer
    const bcCmdBtn = await screen.findByTestId("rich-text-bot-command");
    const composer = screen.getByRole("textbox", { name: /Message Admin Broadcast/ }) as HTMLTextAreaElement;
    fireEvent.change(composer, { target: { value: "Release:", selectionStart: 8 } });
    composer.setSelectionRange(8, 8);
    fireEvent.click(bcCmdBtn);
    expect(composer).toHaveValue("Release: /announce ");

    // Open DiscussionDrawer and click /status in comment -> preserves comment draft & focuses input
    fireEvent.click(screen.getByTestId("open-comments-btn"));
    const drawer = await screen.findByTestId("discussion-drawer");
    const commentCmdBtn = await within(drawer).findByTestId("rich-text-bot-command");
    const commentInput = within(drawer).getByRole("textbox", {
      name: /Write a comment/i,
    }) as HTMLInputElement;
    fireEvent.change(commentInput, { target: { value: "Draft note" } });
    commentInput.setSelectionRange(10, 10);
    fireEvent.click(commentCmdBtn);
    expect(commentInput).toHaveValue("Draft note /status ");
    expect(document.activeElement).toBe(commentInput);

    // Read-only BroadcastCard (canPost: false): /readonlycmd is NOT rendered as a clickable button
    fireEvent.click(screen.getByText("Readonly Broadcast"));
    await screen.findByText("/readonlycmd");
    expect(screen.queryByTestId("rich-text-bot-command")).not.toBeInTheDocument();
  });

  it("11. M8: Bot API complete-sentence system messages are not double-prefixed while MTProto predicate-only actions keep actor prefix", async () => {
    const groupSession: Session = {
      id: "-10011001",
      name: "Bot API Group",
      content: "Recent preview",
      payload: { telegram: { chatType: "supergroup", membership: "joined" } },
    };

    const env = setupEnv({
      sessions: [groupSession],
      initialSessionID: groupSession.id,
      messagesBySession: {
        [groupSession.id]: [
          makeMsg(groupSession.id, 1, "Bob joined the chat", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
          }),
          makeMsg(groupSession.id, 2, "Bob left the chat", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
          }),
          makeMsg(groupSession.id, 3, "Chat title changed to Dev Team", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
          }),
          makeMsg(groupSession.id, 4, "Topic created: Release", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
          }),
          makeMsg(groupSession.id, 5, "Topic renamed to: Release v2", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
          }),
          makeMsg(groupSession.id, 6, "Topic closed", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
          }),
          makeMsg(groupSession.id, 7, "Bob pinned a message", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
          }),
          makeMsg(groupSession.id, 8, "置顶了一条消息", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
          }),
          makeMsg(groupSession.id, 9, "邀请了 Bob 加入群组", {
            type: "system",
            senderID: "20001",
            senderName: "Alice",
          }),
        ],
      },
    });

    render(<App queryClient={env.qc} />);

    // Only MTProto predicate-only messages (8 and 9) should have system-message-actor
    const actors = await screen.findAllByTestId("system-message-actor");
    expect(actors).toHaveLength(2);
    expect(actors[0].closest('[data-message-id="8"]')).toHaveTextContent("Alice 置顶了一条消息");
    expect(actors[1].closest('[data-message-id="9"]')).toHaveTextContent("Alice 邀请了 Bob 加入群组");

    // Bot API complete-sentence messages must NOT be prefixed with Alice
    expect(screen.getByText("Bob joined the chat").closest('[data-message-id="1"]')).toHaveTextContent(
      /^Bob joined the chat$/,
    );
    expect(screen.getByText("Bob left the chat").closest('[data-message-id="2"]')).toHaveTextContent(
      /^Bob left the chat$/,
    );
    expect(
      screen.getByText("Chat title changed to Dev Team").closest('[data-message-id="3"]'),
    ).toHaveTextContent(/^Chat title changed to Dev Team$/);
    expect(
      screen.getByText("Topic created: Release").closest('[data-message-id="4"]'),
    ).toHaveTextContent(/^Topic created: Release$/);
    expect(
      screen.getByText("Topic renamed to: Release v2").closest('[data-message-id="5"]'),
    ).toHaveTextContent(/^Topic renamed to: Release v2$/);
    expect(screen.getByText("Topic closed").closest('[data-message-id="6"]')).toHaveTextContent(
      /^Topic closed$/,
    );
    expect(screen.getByText("Bob pinned a message").closest('[data-message-id="7"]')).toHaveTextContent(
      /^Bob pinned a message$/,
    );
  });

  it("12. Composer / and @ popovers render two-line items and auto-scroll container to follow ArrowDown/ArrowUp focus", async () => {
    const manyCommands = Array.from({ length: 12 }, (_, i) => ({
      command: `cmd${String(i + 1).padStart(2, "0")}`,
      description: `Description for command ${i + 1}`,
      botUsername: "helper_bot",
    }));
    const manyMessages = Array.from({ length: 12 }, (_, i) =>
      makeMsg("-1009901", i + 1, `Msg ${i + 1}`, {
        senderID: String(90001 + i),
        senderName: `Member ${String(i + 1).padStart(2, "0")}`,
        payload: {
          telegram: {
            senderUsername: `member_${String(i + 1).padStart(2, "0")}`,
          },
        },
      }),
    );
    const groupSession: Session = {
      id: "-1009901",
      name: "Scrollable Popover Group",
      content: "Msg 12",
      payload: {
        telegram: {
          chatType: "supergroup",
          membership: "joined",
          botCommands: manyCommands,
        },
      },
    };

    const env = setupEnv({
      sessions: [groupSession],
      initialSessionID: groupSession.id,
      messagesBySession: { [groupSession.id]: manyMessages },
      locale: "en",
    });

    const installScrollGeometry = (container: HTMLElement, rowHeight: number, viewportHeight: number) => {
      container.scrollTop = 0;
      vi.spyOn(container, "getBoundingClientRect").mockImplementation(() => ({
        top: 0,
        bottom: viewportHeight,
        left: 0,
        right: 320,
        width: 320,
        height: viewportHeight,
        x: 0,
        y: 0,
        toJSON: () => ({}),
      }));
      const options = container.querySelectorAll<HTMLElement>("[data-option-index]");
      options.forEach((opt, idx) => {
        vi.spyOn(opt, "getBoundingClientRect").mockImplementation(() => {
          const top = idx * rowHeight - container.scrollTop;
          return {
            top,
            bottom: top + rowHeight,
            left: 0,
            right: 320,
            width: 320,
            height: rowHeight,
            x: 0,
            y: top,
            toJSON: () => ({}),
          };
        });
      });
    };

    render(<App queryClient={env.qc} />);
    await screen.findByText("Msg 12");

    const composer = screen.getByRole("textbox", { name: /Message Scrollable Popover Group/ });

    // 1. Slash command popover: two-line layout + scroll follow on ArrowDown / ArrowUp / wrap
    fireEvent.change(composer, { target: { value: "/", selectionStart: 1 } });
    const slashList = await screen.findByTestId("slash-command-listbox");
    const firstSlashOption = slashList.querySelector<HTMLElement>('[data-option-index="0"]');
    expect(firstSlashOption?.className).toContain("flex-col");
    expect(firstSlashOption?.className).toContain("shrink-0");

    // 12 rows * 48px = 576px inside 240px viewport (fits 5 rows initially)
    installScrollGeometry(slashList, 48, 240);
    for (let i = 0; i < 7; i += 1) {
      fireEvent.keyDown(composer, { key: "ArrowDown" });
    }
    // Index 7 spans [336, 384]; scrollTop must advance to >= 144 so row 7 is visible
    expect(slashList.scrollTop).toBeGreaterThanOrEqual(144);

    // ArrowUp back toward top brings scrollTop back down
    for (let i = 0; i < 7; i += 1) {
      fireEvent.keyDown(composer, { key: "ArrowUp" });
    }
    expect(slashList.scrollTop).toBe(0);

    // 2. Mention popover: two-line layout + scroll follow on ArrowDown + wrap back to 0
    fireEvent.change(composer, { target: { value: "@", selectionStart: 1 } });
    const mentionList = await screen.findByTestId("mention-autocomplete-menu");
    const firstMentionOption = mentionList.querySelector<HTMLElement>('[data-option-index="0"]');
    expect(firstMentionOption?.className).toContain("shrink-0");
    expect(firstMentionOption?.querySelector(".flex-col")).toBeTruthy();

    installScrollGeometry(mentionList, 48, 240);
    for (let i = 0; i < 8; i += 1) {
      fireEvent.keyDown(composer, { key: "ArrowDown" });
    }
    // Index 8 spans [384, 432]; scrollTop must advance to >= 192
    expect(mentionList.scrollTop).toBeGreaterThanOrEqual(192);

    // Continue ArrowDown to wrap around to index 0 -> scrollTop returns to 0
    for (let i = 0; i < 4; i += 1) {
      fireEvent.keyDown(composer, { key: "ArrowDown" });
    }
    expect(mentionList.scrollTop).toBe(0);
  });

  it("13. Structured serviceAction localizes in en/zh-Hans, suppresses actor for every ACTORLESS kind, and preserves legacy fallback", async () => {
    const groupSession: Session = {
      id: "-1009988",
      name: "i18n Service Group",
      content: "System message",
      payload: {
        telegram: {
          chatType: "supergroup",
          membership: "joined",
          canPost: true,
        },
      },
    };

    const actorlessMessages: Message[] = [
      makeMsg(groupSession.id, 1, "A new member joined the group", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "add_users_unknown" } } },
      }),
      makeMsg(groupSession.id, 2, "A member left the group", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "remove_user_unknown" } } },
      }),
      makeMsg(groupSession.id, 3, "Group upgraded to supergroup", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "chat_migrate_to" } } },
      }),
      makeMsg(groupSession.id, 4, 'Upgraded from group "Legacy Chat"', {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "channel_migrate_from", title: "Legacy Chat" } } },
      }),
      makeMsg(groupSession.id, 5, "Voice call", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "phone_call", video: false } } },
      }),
      makeMsg(groupSession.id, 6, "Video call", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "phone_call", video: true } } },
      }),
      makeMsg(groupSession.id, 7, "Custom alert", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "custom", customText: "Custom alert" } } },
      }),
      makeMsg(groupSession.id, 8, "System message", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "unknown" } } },
      }),
      // Legacy rows without serviceAction (both Chinese and English fallbacks)
      makeMsg(groupSession.id, 9, "群组已升级为超级群组", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
      }),
      makeMsg(groupSession.id, 10, "Group upgraded to supergroup", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
      }),
      makeMsg(groupSession.id, 11, 'Upgraded from group "Old English"', {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
      }),
    ];

    for (const [locale, expectedTexts] of [
      [
        "en",
        [
          "A new member joined the group",
          "A member left the group",
          "Group upgraded to supergroup",
          'Upgraded from group "Legacy Chat"',
          "Voice call",
          "Video call",
          "Custom alert",
          "System message",
          "群组已升级为超级群组",
          'Upgraded from group "Old English"',
        ],
      ],
      [
        "zh-Hans",
        [
          "新成员加入了群组",
          "成员退出了群组",
          "群组已升级为超级群组",
          "由群组「Legacy Chat」升级而来",
          "语音通话",
          "视频通话",
          "Custom alert",
          "系统消息",
          "Group upgraded to supergroup",
          'Upgraded from group "Old English"',
        ],
      ],
    ] as const) {
      const env = setupEnv({
        sessions: [groupSession],
        initialSessionID: groupSession.id,
        locale,
        messagesBySession: { [groupSession.id]: actorlessMessages },
      });
      const { unmount } = render(<App queryClient={env.qc} />);
      await screen.findByText(expectedTexts[0]);
      for (const txt of expectedTexts) {
        expect(screen.getAllByText(txt).length).toBeGreaterThan(0);
      }
      expect(screen.queryAllByTestId("system-message-actor")).toHaveLength(0);
      unmount();
    }

    // Actor-bearing structured actions (including all 7 topic kinds) localize in both locales WITH actor
    const actorMessages: Message[] = [
      makeMsg(groupSession.id, 21, 'created topic "Release"', {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "topic_create", title: "Release" } } },
      }),
      makeMsg(groupSession.id, 22, 'changed topic name to "Release v2"', {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "topic_edit_title", title: "Release v2" } } },
      }),
      makeMsg(groupSession.id, 23, "closed the topic", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "topic_closed" } } },
      }),
      makeMsg(groupSession.id, 24, "reopened the topic", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "topic_reopened" } } },
      }),
      makeMsg(groupSession.id, 25, "hid the General topic", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "topic_hidden" } } },
      }),
      makeMsg(groupSession.id, 26, "unhid the General topic", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "topic_unhidden" } } },
      }),
      makeMsg(groupSession.id, 27, "updated topic info", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "topic_edit" } } },
      }),
      makeMsg(groupSession.id, 28, "invited Bob, Carol to the group", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "add_users", targets: ["Bob", "Carol"] } } },
      }),
      makeMsg(groupSession.id, 29, "set messages to auto-delete after 1 day", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "set_messages_ttl", durationSec: 86400 } } },
      }),
      makeMsg(groupSession.id, 30, "ended a voice/video chat (2m 5s)", {
        type: "system",
        senderID: "20001",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "group_call_end", durationSec: 125 } } },
      }),
    ];

    const envEn = setupEnv({
      sessions: [groupSession],
      initialSessionID: groupSession.id,
      locale: "en",
      messagesBySession: { [groupSession.id]: actorMessages },
    });
    const resEn = render(<App queryClient={envEn.qc} />);
    const enActors = await screen.findAllByTestId("system-message-actor");
    expect(enActors).toHaveLength(actorMessages.length);
    expect(screen.getByText('created topic "Release"')).toBeInTheDocument();
    expect(screen.getByText('changed topic name to "Release v2"')).toBeInTheDocument();
    expect(screen.getByText("closed the topic")).toBeInTheDocument();
    expect(screen.getByText("reopened the topic")).toBeInTheDocument();
    expect(screen.getByText("hid the General topic")).toBeInTheDocument();
    expect(screen.getByText("unhid the General topic")).toBeInTheDocument();
    expect(screen.getByText("updated topic info")).toBeInTheDocument();
    expect(screen.getByText("invited Bob, Carol to the group")).toBeInTheDocument();
    expect(screen.getByText("set messages to auto-delete after 1 day")).toBeInTheDocument();
    expect(screen.getByText("ended a voice/video chat (2m 5s)")).toBeInTheDocument();
    resEn.unmount();

    const envZh = setupEnv({
      sessions: [groupSession],
      initialSessionID: groupSession.id,
      locale: "zh-Hans",
      messagesBySession: { [groupSession.id]: actorMessages },
    });
    const resZh = render(<App queryClient={envZh.qc} />);
    const zhActors = await screen.findAllByTestId("system-message-actor");
    expect(zhActors).toHaveLength(actorMessages.length);
    expect(screen.getByText("创建了话题「Release」")).toBeInTheDocument();
    expect(screen.getByText("将话题名称修改为「Release v2」")).toBeInTheDocument();
    expect(screen.getByText("关闭了话题")).toBeInTheDocument();
    expect(screen.getByText("重新打开了话题")).toBeInTheDocument();
    expect(screen.getByText("隐藏了常规话题")).toBeInTheDocument();
    expect(screen.getByText("显示了常规话题")).toBeInTheDocument();
    expect(screen.getByText("更新了话题信息")).toBeInTheDocument();
    expect(screen.getByText("邀请了 Bob、Carol 加入群组")).toBeInTheDocument();
    expect(screen.getByText("设置了消息自动删除（1 天）")).toBeInTheDocument();
    expect(screen.getByText("结束了语音/视频通话（2 分 5 秒）")).toBeInTheDocument();
    resZh.unmount();
  });

  it("14. HostContext defaults to English when neither context.locale nor navigator.language is set", async () => {
    const origLang = Object.getOwnPropertyDescriptor(window.navigator, "language");
    Object.defineProperty(window.navigator, "language", {
      configurable: true,
      value: "",
    });
    try {
      const env = setupEnv({
        sessions: [],
        locale: "",
      });
      render(<App queryClient={env.qc} />);
      expect(await screen.findByText("Select a conversation")).toBeInTheDocument();
    } finally {
      if (origLang) {
        Object.defineProperty(window.navigator, "language", origLang);
      }
    }
  });

  it("15. Structured pin_message preserves clickable actor even when senderName prefixes localized verb across live locale switches", async () => {
    const groupSession: Session = {
      id: "-1007766",
      name: "Actor Prefix Group",
      content: "System message",
      payload: {
        telegram: {
          chatType: "supergroup",
          membership: "joined",
          canPost: true,
        },
      },
    };

    const messages: Message[] = [
      makeMsg(groupSession.id, 101, "pinned a message", {
        type: "system",
        senderID: "30001",
        senderName: "pin",
        payload: { telegram: { serviceAction: { kind: "pin_message" } } },
      }),
      makeMsg(groupSession.id, 102, "pinned a message", {
        type: "system",
        senderID: "30002",
        senderName: "置顶",
        payload: { telegram: { serviceAction: { kind: "pin_message" } } },
      }),
      makeMsg(groupSession.id, 103, "pinned a message", {
        type: "system",
        senderID: "30003",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "pin_message" } } },
      }),
      makeMsg(groupSession.id, 104, "Group upgraded to supergroup", {
        type: "system",
        senderID: "30003",
        senderName: "Alice",
        payload: { telegram: { serviceAction: { kind: "chat_migrate_to" } } },
      }),
    ];

    const env = setupEnv({
      sessions: [groupSession],
      initialSessionID: groupSession.id,
      locale: "en",
      messagesBySession: { [groupSession.id]: messages },
    });

    const { unmount } = render(<App queryClient={env.qc} />);
    const enActors = await screen.findAllByTestId("system-message-actor");
    expect(enActors).toHaveLength(3);
    expect(enActors.map((el) => el.tagName)).toEqual(["BUTTON", "BUTTON", "BUTTON"]);
    expect(enActors.map((el) => el.textContent)).toEqual(["pin", "置顶", "Alice"]);
    expect(screen.getAllByText("pinned a message")).toHaveLength(3);
    expect(screen.getByText("Group upgraded to supergroup")).toBeInTheDocument();

    // Live-switch locale on the same mounted App instance to zh-Hans
    act(() => {
      env.setLocale("zh-Hans");
    });

    await waitFor(() => {
      expect(screen.getAllByText("置顶了一条消息")).toHaveLength(3);
    });
    const zhActors = screen.getAllByTestId("system-message-actor");
    expect(zhActors).toHaveLength(3);
    expect(zhActors.map((el) => el.tagName)).toEqual(["BUTTON", "BUTTON", "BUTTON"]);
    expect(zhActors.map((el) => el.textContent)).toEqual(["pin", "置顶", "Alice"]);
    expect(screen.getByText("群组已升级为超级群组")).toBeInTheDocument();
    unmount();
  });
});
