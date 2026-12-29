import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import {
  canPinSessionMessages,
  isBotUpstreamWritable,
  type Channel,
  type ConnectionState,
  type GroupMembersResponse,
  type Message,
  type PeerProfile,
  type PinnedMessagesResponse,
  type Session,
  type SessionLeaveResponse,
  type SharedCountsResponse,
  type SharedMediaResponse,
} from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelBotFixture = loadContract<Channel>("channel_bot.json");
const channelUserFixture = loadContract<Channel>("channel_user.json");

const USER_ONLY_TOOLS = new Set([
  "peer.notify_set",
  "contact.manage",
  "peer.block",
  "group.invite",
  "peer.report",
  "message.report",
  "peer.share_contact",
  "peer.presence",
  "peer.common_groups",
  "peer.online_count",
  "peer.boosts",
  "peer.search_public",
  "audio.transcribe",
  "session.open",
]);

function assertZeroUserOnlyToolCalls(calls: readonly unknown[][]) {
  for (const callArgs of calls) {
    const toolName = String(callArgs[0] ?? "");
    const payload = (callArgs[1] ?? {}) as Record<string, unknown>;
    expect(USER_ONLY_TOOLS.has(toolName), `Forbidden User-only tool called in Bot mode: ${toolName}`).toBe(
      false,
    );
    if (toolName === "session.leave") {
      expect(payload.action, "Bot mode must NEVER call session.leave(action='join')").not.toBe("join");
    }
  }
}

interface PR4EnvOptions {
  channel?: Channel;
  connectionState?: ConnectionState;
  sessions: Session[];
  extraSessionsByID?: Record<string, Session>;
  messagesBySession?: Record<string, Message[]>;
  initialContext?: Partial<MorningViewContext>;
  fromBackup?: boolean;
  peerProfileImpl?: (args: Record<string, unknown>) => Promise<PeerProfile>;
  groupMembersImpl?: (args: Record<string, unknown>) => Promise<GroupMembersResponse>;
  pinnedMessagesImpl?: (args: Record<string, unknown>) => Promise<PinnedMessagesResponse>;
  sharedCountsImpl?: (args: Record<string, unknown>) => Promise<SharedCountsResponse>;
  sharedMediaImpl?: (args: Record<string, unknown>) => Promise<SharedMediaResponse>;
  messageForwardImpl?: (args: Record<string, unknown>) => Promise<{ ok: boolean }>;
  messagePinImpl?: (args: Record<string, unknown>) => Promise<{ ok: boolean }>;
  sessionLeaveImpl?: (args: Record<string, unknown>) => Promise<SessionLeaveResponse>;
}

function setupPR4Env(opts: PR4EnvOptions) {
  Object.defineProperty(window, "innerWidth", {
    configurable: true,
    writable: true,
    value: 1440,
  });

  const baseChannel = opts.channel ?? channelBotFixture;
  const mutableChannel: Channel = {
    ...baseChannel,
    payload: baseChannel.payload
      ? {
          ...baseChannel.payload,
          telegram: baseChannel.payload.telegram
            ? {
                ...baseChannel.payload.telegram,
                ...(opts.connectionState ? { connectionState: opts.connectionState } : {}),
              }
            : undefined,
        }
      : undefined,
  };

  let currentContext: MorningViewContext = {
    slot: "page",
    channelID: mutableChannel.accountID || "bot:111222333",
    locale: "zh-CN",
    canWrite: true,
    isAdmin: true,
    subnav: { docked: true, open: true },
    ...opts.initialContext,
  };

  const mutableSessions = [...opts.sessions];
  const extraSessions: Record<string, Session> = { ...(opts.extraSessionsByID ?? {}) };
  const contextListeners = new Set<(ctx: MorningViewContext) => void>();
  const actionListeners = new Set<(ev: MorningViewActionEvent) => void>();
  const eventListeners = new Set<(ev: MorningViewEvent<Record<string, unknown>>) => void>();

  const apiGet = vi.fn(
    async (
      reqPath: string,
      options?: MorningChannelApiGetOptions,
    ): Promise<MorningChannelApiGetResult<unknown>> => {
      const source = opts.fromBackup ? ("backup" as const) : undefined;
      if (reqPath === "") {
        return {
          data: {
            ...mutableChannel,
            id: mutableChannel.id || currentContext.channelID || "ch_tg_bot",
            payload: mutableChannel.payload
              ? {
                  ...mutableChannel.payload,
                  telegram: mutableChannel.payload.telegram
                    ? { ...mutableChannel.payload.telegram }
                    : undefined,
                }
              : undefined,
          },
          source,
        };
      }
      if (reqPath === "/sessions") {
        return { data: { items: [...mutableSessions] }, source };
      }
      if (reqPath === "/sessions/{sessionID}") {
        const sid = options?.path?.sessionID ?? "";
        const found = mutableSessions.find((s) => s.id === sid) ?? extraSessions[sid];
        if (!found) {
          throw Object.assign(new Error("Not found"), { status: 404, code: "common.not_found" });
        }
        return { data: found, source };
      }
      if (reqPath === "/sessions/{sessionID}/messages") {
        const sid = options?.path?.sessionID ?? "";
        return { data: { items: opts.messagesBySession?.[sid] ?? [] }, source };
      }
      return { data: {}, source };
    },
  );

  const apiPost = vi.fn(async () => ({ data: { messages: [] } }));

  const call = vi.fn(async (name: string, args?: Record<string, unknown>) => {
    const a = args ?? {};
    if (name === "topic.list") return { items: [] };
    if (name === "peer.profile") {
      if (opts.peerProfileImpl) return opts.peerProfileImpl(a);
      return {
        peerID: String(a.peerID ?? ""),
        peerKind: "supergroup",
        title: String(a.peerID ?? ""),
        muted: false,
        scope: "bot_limited",
      };
    }
    if (name === "group.members") {
      if (opts.groupMembersImpl) return opts.groupMembersImpl(a);
      return { members: [], totalCount: 0, hasMore: false, scope: "admins_only" };
    }
    if (name === "message.pinned") {
      if (opts.pinnedMessagesImpl) return opts.pinnedMessagesImpl(a);
      return { items: [], totalCount: 0 };
    }
    if (name === "peer.shared_counts") {
      if (opts.sharedCountsImpl) return opts.sharedCountsImpl(a);
      return { counts: {}, scope: "local_since_join" };
    }
    if (name === "peer.shared_media") {
      if (opts.sharedMediaImpl) return opts.sharedMediaImpl(a);
      return { items: [], hasMore: false, scope: "local_since_join" };
    }
    if (name === "message.forward") {
      if (opts.messageForwardImpl) return opts.messageForwardImpl(a);
      return { ok: true };
    }
    if (name === "message.pin") {
      if (opts.messagePinImpl) return opts.messagePinImpl(a);
      return { ok: true };
    }
    if (name === "session.leave") {
      if (opts.sessionLeaveImpl) return opts.sessionLeaveImpl(a);
      return { status: "left" };
    }
    return {};
  });

  const toast = {
    show: vi.fn(async () => undefined),
    info: vi.fn(async () => undefined),
    success: vi.fn(async () => undefined),
    error: vi.fn(async () => undefined),
  };

  const copyText = vi.fn(async () => undefined);
  const setRoute = vi.fn(async (nextRoute?: MorningViewRoute) => {
    const normalizedParams: Record<string, string> = {};
    if (nextRoute?.params) {
      for (const [k, v] of Object.entries(nextRoute.params)) {
        if (v !== undefined && v !== null) normalizedParams[k] = String(v);
      }
    }
    currentContext = {
      ...currentContext,
      view: nextRoute?.view,
      subpath: nextRoute?.subpath,
      sessionID: nextRoute?.sessionID,
      messageID: nextRoute?.messageID,
      at: nextRoute?.at,
      params: Object.keys(normalizedParams).length > 0 ? normalizedParams : undefined,
    };
    contextListeners.forEach((fn) => fn(currentContext));
  });
  const setHeader = vi.fn(async () => undefined);
  const setSubnavOpen = vi.fn(async (open: boolean) => {
    currentContext = {
      ...currentContext,
      subnav: { docked: currentContext.subnav?.docked ?? true, open },
    };
    contextListeners.forEach((fn) => fn(currentContext));
  });
  const kvStore = new Map<string, string>();
  const kv = {
    get: vi.fn(async (k: string) => {
      if (!kvStore.has(k)) {
        throw Object.assign(new Error("Not found"), { status: 404, code: "common.not_found" });
      }
      return { key: k, value: kvStore.get(k) ?? "", revision: 1 };
    }),
    set: vi.fn(async (k: string, v: string) => {
      kvStore.set(k, v);
      return { key: k, value: v, revision: 1 };
    }),
    delete: vi.fn(async (k: string) => {
      kvStore.delete(k);
    }),
    list: vi.fn(async () => ({ items: [] })),
    patch: vi.fn(async () => ({ items: [] })),
  };

  const files = {
    url: (ref: string) => `https://morning.local/files/${ref.slice("media://".length)}`,
    choose: vi.fn(async () => []),
    upload: vi.fn(async () => ({ uploadID: "u1", name: "a.txt", size: 1 })),
    cancel: vi.fn(async () => undefined),
    save: vi.fn(async () => undefined),
    onUpload: vi.fn(() => () => {}),
  };

  const ui = {
    setHeader,
    onAction(fn: (ev: MorningViewActionEvent) => void) {
      actionListeners.add(fn);
      return () => actionListeners.delete(fn);
    },
    setRoute,
    setSubnavOpen,
    openPage: vi.fn(async () => undefined),
    copyText,
    toast: toast.show,
  };

  const client = {
    available: true,
    toast,
    get context() {
      return currentContext;
    },
    onContext(fn: (ctx: MorningViewContext) => void) {
      contextListeners.add(fn);
      return () => contextListeners.delete(fn);
    },
    onEvents(handlers: { onEvent: (ev: MorningViewEvent<Record<string, unknown>>) => void }) {
      eventListeners.add(handlers.onEvent);
      return () => eventListeners.delete(handlers.onEvent);
    },
    api: { get: apiGet, post: apiPost },
    call,
    kv,
    openExternal: vi.fn(async () => undefined),
    openPage: vi.fn(async () => undefined),
    files,
    ui,
  };

  Object.assign(window, {
    morning: {
      version: 1,
      context: currentContext,
      call,
      api: { get: apiGet, post: apiPost },
      kv,
      ui,
      events: { subscribe: vi.fn(() => () => {}) },
      files,
    },
    morningKit: {
      version: "0.0.1",
      client,
      toast,
      copyText,
    },
  });

  const emitAction = (ev: MorningViewActionEvent) => {
    act(() => {
      actionListeners.forEach((fn) => fn(ev));
    });
  };

  const renderApp = () => {
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: 0 } },
    });
    return {
      queryClient,
      ...render(<App queryClient={queryClient} />),
    };
  };

  return { call, apiGet, toast, emitAction, renderApp };
}

afterEach(() => {
  document.documentElement.removeAttribute("data-theme");
  document.documentElement.classList.remove("dark");
  Reflect.deleteProperty(window, "morning");
  Reflect.deleteProperty(window, "morningKit");
  vi.restoreAllMocks();
});

describe("Channel View v2 PR #4: Bot Full Parity, Honest Boundary UI & Dark Mode Polish", () => {
  it("1. Bot opens group Inspector -> shows total memberCount, admins_only list with honest scope notice (no meaningless '全部' filter), Shared Media local_since_join notice, and ZERO User-only tool calls", async () => {
    const botGroup: Session = {
      id: "-1004001",
      name: "Release Ops",
      content: "Deploy finished",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "release_ops",
          membership: "joined",
          memberCount: 248,
          canPost: true,
        },
      },
    };

    const env = setupPR4Env({
      channel: {
        ...channelBotFixture,
        payload: {
          telegram: {
            ...channelBotFixture.payload!.telegram!,
            dcID: 0,
          },
        },
      },
      sessions: [botGroup],
      messagesBySession: {
        "-1004001": [
          {
            id: "101",
            sessionID: "-1004001",
            senderID: "501",
            senderName: "Alice Admin",
            type: "text",
            content: "Deploy finished",
          },
        ],
      },
      initialContext: { sessionID: "-1004001" },
      peerProfileImpl: async () => ({
        peerID: "-1004001",
        peerKind: "supergroup",
        title: "Release Ops",
        username: "release_ops",
        memberCount: 248,
        muted: false,
        canViewMembers: true,
        scope: "bot_limited",
      }),
      groupMembersImpl: async () => ({
        members: [
          {
            userID: "501",
            name: "Alice Admin",
            username: "alice_ops",
            role: "owner",
          },
          {
            userID: "502",
            name: "Deploy Bot",
            username: "deploy_helper_bot",
            role: "admin",
            isBot: true,
          },
        ],
        totalCount: 248,
        hasMore: false,
        scope: "admins_only",
      }),
      sharedCountsImpl: async () => ({
        counts: {
          files: { count: 2 },
        },
        scope: "local_since_join",
      }),
      sharedMediaImpl: async () => ({
        items: [
          {
            id: "102",
            sessionID: "-1004001",
            senderID: "501",
            senderName: "Alice Admin",
            time: "2026-12-27T10:00:00Z",
            type: "file",
            content: "release-notes.pdf",
            media: [{ type: "file", url: "media://file_102", name: "release-notes.pdf", size: 81920 }],
          },
        ],
        hasMore: false,
        scope: "local_since_join",
      }),
    });

    env.renderApp();
    expect(await screen.findByText("Deploy finished")).toBeInTheDocument();

    // Open Inspector panel
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");

    // Hero shows total memberCount, and group Inspector does NOT mix Bot account capability wall into chat details
    expect(await within(inspector).findByTestId("inspector-hero-subtitle")).toHaveTextContent("248 位成员");
    expect(within(inspector).queryByTestId("bot-scope-section")).toBeNull();

    // Honest subtle scope banner for admins_only
    expect(await within(inspector).findByTestId("inspector-members-scope-notice")).toHaveTextContent(
      "Bot 权限限制：仅可查看群管理员列表",
    );

    // Meaningful admin/bot filters & search are kept; meaningless "全部" (recent) filter illusion is hidden
    expect(within(inspector).queryByTestId("inspector-member-filter-recent")).toBeNull();
    expect(within(inspector).getByTestId("inspector-member-filter-admins")).toBeInTheDocument();
    expect(within(inspector).getByTestId("inspector-member-filter-bots")).toBeInTheDocument();
    expect(within(inspector).getByTestId("inspector-members-search")).toBeInTheDocument();

    // Both admins visible initially
    expect(await within(inspector).findByTestId("inspector-member-501")).toBeInTheDocument();
    expect(within(inspector).getByTestId("inspector-member-502")).toBeInTheDocument();

    // Filter to Bots -> shows only bot admin
    fireEvent.click(within(inspector).getByTestId("inspector-member-filter-bots"));
    await waitFor(() => {
      expect(within(inspector).queryByTestId("inspector-member-501")).toBeNull();
      expect(within(inspector).getByTestId("inspector-member-502")).toBeInTheDocument();
    });

    // Search over admins works cleanly
    fireEvent.change(within(inspector).getByTestId("inspector-members-search"), {
      target: { value: "alice" },
    });
    await waitFor(() => {
      expect(within(inspector).getByTestId("inspector-member-501")).toBeInTheDocument();
      expect(within(inspector).queryByTestId("inspector-member-502")).toBeNull();
    });

    // Switch to Shared Media Files tab -> displays honest "仅包含 Bot 加入后收到的内容" notice
    const filesTab = await within(inspector).findByTestId("inspector-tab-files");
    fireEvent.click(filesTab);
    expect(await within(inspector).findByTestId("shared-media-scope-notice")).toHaveTextContent(
      "仅包含 Bot 加入后收到的内容",
    );
    expect(await within(inspector).findByTestId("shared-item-102")).toBeInTheDocument();

    // Verify ZERO User-only tool calls across the entire session
    assertZeroUserOnlyToolCalls(env.call.mock.calls);
  });

  it("2. Online Bot executes message.forward, message.pin / PinnedBar unpin (strictly gated on canPinMessages, never inferred from canPost), and session.leave(leave) with confirm dialog (hidden on private DM)", async () => {
    // Unit-check helper contracts directly
    expect(
      isBotUpstreamWritable({
        accountType: "bot",
        channel: channelBotFixture,
        fromBackup: false,
        canWrite: true,
      }),
    ).toBe(true);
    expect(
      isBotUpstreamWritable({
        accountType: "user",
        channel: channelUserFixture,
        fromBackup: false,
        canWrite: true,
      }),
    ).toBe(false);
    expect(
      canPinSessionMessages({
        upstreamWritable: true,
        session: {
          id: "-1001",
          content: "",
          payload: { telegram: { chatType: "supergroup", membership: "joined", canPost: true, canPinMessages: false } },
        },
      }),
    ).toBe(false);
    expect(
      canPinSessionMessages({
        upstreamWritable: true,
        session: {
          id: "-1001",
          content: "",
          payload: { telegram: { chatType: "supergroup", membership: "joined", canPost: false, canPinMessages: true } },
        },
      }),
    ).toBe(true);

    const groupWithPin: Session = {
      id: "-1004100",
      name: "Bot Admin Group",
      content: "Pin me",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "bot_admin_grp",
          membership: "joined",
          canPost: true,
          canPinMessages: true,
        },
      },
    };
    const groupWithoutPin: Session = {
      id: "-1004101",
      name: "Bot Post Only Group",
      content: "No pin perm",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "bot_post_only",
          membership: "joined",
          canPost: true,
          canPinMessages: false,
        },
      },
    };
    const botPrivateDM: Session = {
      id: "88001",
      name: "End User DM",
      content: "Hi bot",
      payload: {
        telegram: {
          chatType: "private",
          username: "end_user",
          membership: "joined",
          canPost: true,
        },
      },
    };

    const env = setupPR4Env({
      sessions: [groupWithPin, groupWithoutPin, botPrivateDM],
      messagesBySession: {
        "-1004100": [
          { id: "201", sessionID: "-1004100", senderID: "501", senderName: "Alice", type: "text", content: "Pin me" },
          { id: "202", sessionID: "-1004100", senderID: "501", senderName: "Alice", type: "text", content: "Forward me" },
        ],
        "-1004101": [
          { id: "301", sessionID: "-1004101", senderID: "501", senderName: "Alice", type: "text", content: "No pin perm" },
        ],
        "88001": [
          { id: "401", sessionID: "88001", senderID: "88001", senderName: "End User DM", type: "text", content: "Hi bot" },
        ],
      },
      initialContext: { sessionID: "-1004100" },
      pinnedMessagesImpl: async (args) => {
        if (args.sessionID === "-1004100") {
          return {
            items: [{ messageID: "201", senderName: "Alice", snippet: "Pin me" }],
            totalCount: 1,
          };
        }
        return {
          items: [{ messageID: "301", senderName: "Alice", snippet: "No pin perm" }],
          totalCount: 1,
        };
      },
      peerProfileImpl: async (args) => {
        if (args.peerID === "88001") {
          return {
            peerID: "88001",
            peerKind: "user",
            title: "End User DM",
            username: "end_user",
            muted: false,
            scope: "bot_limited",
          };
        }
        return {
          peerID: String(args.peerID),
          peerKind: "supergroup",
          title: args.peerID === "-1004100" ? "Bot Admin Group" : "Bot Post Only Group",
          muted: false,
          canPinMessages: args.peerID === "-1004100",
          scope: "bot_limited",
        };
      },
    });

    env.renderApp();
    expect(await screen.findByText("Forward me")).toBeInTheDocument();

    // 2a. Single pinned message in Bot mode: PinnedBar omits unpin/prev/next and offers jump & view-all; unpin via MessageItem ··· menu
    const pinnedBar = await screen.findByTestId("pinned-bar");
    expect(within(pinnedBar).queryByTestId("pinned-bar-prev")).toBeNull();
    expect(within(pinnedBar).queryByTestId("pinned-bar-next")).toBeNull();
    expect(within(pinnedBar).queryByTestId("pinned-bar-unpin")).toBeNull();
    expect(within(pinnedBar).getByTestId("pinned-bar-jump")).toBeInTheDocument();
    expect(within(pinnedBar).getByTestId("pinned-bar-view-all")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("msg-more-btn-201"));
    fireEvent.click(await screen.findByTestId("msg-action-pin-201"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.pin", {
        sessionID: "-1004100",
        messageID: "201",
        unpin: true,
      });
    });

    // 2b. MessageItem ··· menu pins message 202 and omits User-only Report
    fireEvent.click(screen.getByTestId("msg-more-btn-202"));
    const msgMenu = await screen.findByTestId("msg-more-menu-202");
    expect(within(msgMenu).queryByTestId("msg-action-report-202")).toBeNull();
    fireEvent.click(within(msgMenu).getByTestId("msg-action-pin-202"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.pin", {
        sessionID: "-1004100",
        messageID: "202",
      });
    });

    // 2c. MessageItem ··· menu forwards message 202 via ForwardMessagesDialog
    fireEvent.click(screen.getByTestId("msg-more-btn-202"));
    const msgMenu2 = await screen.findByTestId("msg-more-menu-202");
    fireEvent.click(within(msgMenu2).getByTestId("msg-action-forward-202"));
    const forwardDialog = await screen.findByTestId("forward-dialog");
    fireEvent.click(within(forwardDialog).getByTestId("forward-target-88001"));
    fireEvent.click(within(forwardDialog).getByTestId("forward-submit-btn"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.forward", {
        fromSessionID: "-1004100",
        toSessionID: "88001",
        messageIDs: ["202"],
      });
    });
    expect(await within(forwardDialog).findByTestId("forward-success")).toBeInTheDocument();
    fireEvent.click(within(forwardDialog).getByTestId("forward-done-btn"));

    // 2d. Inspector ··· menu executes session.leave({ action: 'leave' }) via confirmation dialog
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    expect(within(inspector).queryByTestId("inspector-mute-btn")).toBeNull();
    fireEvent.click(within(inspector).getByTestId("inspector-more-btn"));
    const moreMenu = await within(inspector).findByTestId("inspector-more-menu");
    expect(within(moreMenu).queryByTestId("inspector-action-report")).toBeNull();
    expect(within(moreMenu).queryByTestId("inspector-action-invite-members")).toBeNull();
    fireEvent.click(within(moreMenu).getByTestId("inspector-action-leave"));
    const confirmDialog = await screen.findByTestId("confirm-action-dialog");
    fireEvent.click(within(confirmDialog).getByTestId("confirm-action-submit"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("session.leave", {
        sessionID: "-1004100",
        action: "leave",
      });
    });

    // 2e. Switch to group with canPost: true & canPinMessages: false -> BOTH pin menu item AND PinnedBar unpin hidden
    fireEvent.click(screen.getByTestId("session-item--1004101"));
    expect(await screen.findByText("No pin perm")).toBeInTheDocument();
    const noPinBar = await screen.findByTestId("pinned-bar");
    expect(within(noPinBar).queryByTestId("pinned-bar-unpin")).toBeNull();
    fireEvent.click(screen.getByTestId("msg-more-btn-301"));
    const noPinMenu = await screen.findByTestId("msg-more-menu-301");
    expect(within(noPinMenu).queryByTestId("msg-action-pin-301")).toBeNull();
    expect(within(noPinMenu).getByTestId("msg-action-forward-301")).toBeInTheDocument();

    // 2f. Switch to private DM -> Inspector MUST NOT show Leave / ··· menu
    fireEvent.click(screen.getByTestId("session-item-88001"));
    expect(await screen.findByText("Hi bot")).toBeInTheDocument();
    const dmInspector = await screen.findByTestId("detail-drawer");
    await waitFor(() => {
      expect(within(dmInspector).queryByTestId("inspector-more-btn")).toBeNull();
    });
    expect(within(dmInspector).queryByTestId("inspector-action-leave")).toBeNull();

    assertZeroUserOnlyToolCalls(env.call.mock.calls);
  });

  it("3. Bot membership === 'left' on public supergroup (@public_eng) shows honest re-invite notice and NEVER renders '重新加入' button or calls session.leave(join)", async () => {
    const leftPublicGroup: Session = {
      id: "-1004200",
      name: "Public Engineering",
      content: "Last observed message",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "public_eng",
          usernames: ["public_eng"],
          membership: "left",
          canPost: true,
          canPinMessages: true,
        },
      },
    };

    const env = setupPR4Env({
      sessions: [],
      extraSessionsByID: { "-1004200": leftPublicGroup },
      messagesBySession: {
        "-1004200": [
          {
            id: "501",
            sessionID: "-1004200",
            senderID: "601",
            senderName: "Bob",
            type: "text",
            content: "Last observed message",
          },
        ],
      },
      initialContext: { sessionID: "-1004200" },
    });

    env.renderApp();
    expect(await screen.findByText("Last observed message")).toBeInTheDocument();

    const leftFooter = await screen.findByTestId("membership-left-footer");
    expect(within(leftFooter).getByTestId("bot-left-readonly-notice")).toHaveTextContent(
      "Bot 已退出该群组，需由群管理员重新邀请入群",
    );
    expect(within(leftFooter).queryByTestId("membership-rejoin-btn")).toBeNull();
    expect(screen.queryByText("重新加入")).toBeNull();

    // No write actions or join calls on left session
    expect(screen.queryByTestId("msg-more-btn-501")).toBeNull();
    assertZeroUserOnlyToolCalls(env.call.mock.calls);
  });

  it("4. Offline Bot (connectionState='webhook_conflict' AND fromBackup=true) hides all Bot write actions (message.forward, message.pin, session.leave) cleanly", async () => {
    const botGroup: Session = {
      id: "-1004300",
      name: "Webhook Conflict Group",
      content: "Observed before disconnect",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "conflict_grp",
          membership: "joined",
          canPost: true,
          canPinMessages: true,
        },
      },
    };

    // Part A: connectionState = "webhook_conflict"
    const conflictEnv = setupPR4Env({
      connectionState: "webhook_conflict",
      sessions: [botGroup],
      messagesBySession: {
        "-1004300": [
          {
            id: "601",
            sessionID: "-1004300",
            senderID: "701",
            senderName: "Carol",
            type: "text",
            content: "Observed before disconnect",
          },
        ],
      },
      initialContext: { sessionID: "-1004300" },
      pinnedMessagesImpl: async () => ({
        items: [{ messageID: "601", senderName: "Carol", snippet: "Observed before disconnect" }],
        totalCount: 1,
      }),
      peerProfileImpl: async () => ({
        peerID: "-1004300",
        peerKind: "supergroup",
        title: "Webhook Conflict Group",
        muted: false,
        canPinMessages: true,
        scope: "bot_limited",
      }),
    });

    const renderedA = conflictEnv.renderApp();
    expect(await screen.findByText("Observed before disconnect")).toBeInTheDocument();
    expect(await screen.findByTestId("banner-webhook_conflict")).toBeInTheDocument();

    // Message toolbar & PinnedBar unpin hidden when webhook_conflict
    expect(screen.queryByTestId("msg-more-btn-601")).toBeNull();
    const conflictPinnedBar = await screen.findByTestId("pinned-bar");
    expect(within(conflictPinnedBar).queryByTestId("pinned-bar-unpin")).toBeNull();

    // Inspector Leave hidden when webhook_conflict
    conflictEnv.emitAction({ kind: "action", id: "info" });
    const conflictInspector = await screen.findByTestId("detail-drawer");
    expect(within(conflictInspector).queryByTestId("inspector-more-btn")).toBeNull();
    assertZeroUserOnlyToolCalls(conflictEnv.call.mock.calls);

    renderedA.unmount();

    // Part B: fromBackup = true
    const backupEnv = setupPR4Env({
      connectionState: "connected",
      fromBackup: true,
      sessions: [botGroup],
      messagesBySession: {
        "-1004300": [
          {
            id: "601",
            sessionID: "-1004300",
            senderID: "701",
            senderName: "Carol",
            type: "text",
            content: "Observed before disconnect",
          },
        ],
      },
      initialContext: { sessionID: "-1004300" },
      pinnedMessagesImpl: async () => ({
        items: [{ messageID: "601", senderName: "Carol", snippet: "Observed before disconnect" }],
        totalCount: 1,
      }),
    });

    backupEnv.renderApp();
    expect(await screen.findByText("Observed before disconnect")).toBeInTheDocument();
    expect(await screen.findByTestId("banner-backup")).toBeInTheDocument();

    expect(screen.queryByTestId("msg-more-btn-601")).toBeNull();
    const backupPinnedBar = await screen.findByTestId("pinned-bar");
    expect(within(backupPinnedBar).queryByTestId("pinned-bar-unpin")).toBeNull();

    backupEnv.emitAction({ kind: "action", id: "info" });
    const backupInspector = await screen.findByTestId("detail-drawer");
    expect(within(backupInspector).queryByTestId("inspector-more-btn")).toBeNull();
    assertZeroUserOnlyToolCalls(backupEnv.call.mock.calls);
  });

  it("5. Dark Theme (data-theme='dark') audit across Inspector, ReplyBlock (tg-reply-self), PinnedBar, SharedMedia L3 table, and ActionDialogs renders dark classes & tokens cleanly", async () => {
    document.documentElement.setAttribute("data-theme", "dark");
    document.documentElement.classList.add("dark");

    // Verify CSS contract defines [data-theme="dark"] alongside .dark and uses approved tokens
    const css = fs.readFileSync(path.resolve(__dirname, "./index.css"), "utf8");
    expect(css).toContain('[data-theme="dark"]');
    expect(css).toContain("--tg-brand: #5bc0eb;");
    expect(css).toContain(".tg-scope-banner");
    expect(css).toContain(".tg-media-overlay-chip");
    expect(css).toContain("background-color: var(--color-muted);");

    const darkGroup: Session = {
      id: "-1004400",
      name: "Dark Mode QA",
      content: "Quoted reply check",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "dark_mode_qa",
          membership: "joined",
          memberCount: 42,
          canPost: true,
          canPinMessages: true,
        },
      },
    };
    const targetDM: Session = {
      id: "99001",
      name: "Dark Target",
      content: "Ping",
      payload: { telegram: { chatType: "private", username: "dark_target", membership: "joined" } },
    };

    const env = setupPR4Env({
      sessions: [darkGroup, targetDM],
      messagesBySession: {
        "-1004400": [
          {
            id: "701",
            sessionID: "-1004400",
            senderID: "111222333",
            senderName: "Bot Self",
            isSelf: true,
            type: "text",
            content: "Original pinned release spec with highlighted excerpt inside.",
          },
          {
            id: "702",
            sessionID: "-1004400",
            senderID: "801",
            senderName: "Dave",
            type: "text",
            content: "Quoted reply check",
            payload: {
              telegram: {
                senderUsername: "dave_dev",
                reply: {
                  messageID: "701",
                  senderID: "111222333",
                  senderName: "Bot Self",
                  snippet: "highlighted excerpt",
                  isQuote: true,
                  replyToSelf: true,
                },
              },
            },
          },
        ],
      },
      initialContext: { sessionID: "-1004400" },
      pinnedMessagesImpl: async () => ({
        items: [{ messageID: "701", senderName: "Bot Self", snippet: "Original pinned release spec" }],
        totalCount: 1,
      }),
      peerProfileImpl: async () => ({
        peerID: "-1004400",
        peerKind: "supergroup",
        title: "Dark Mode QA",
        username: "dark_mode_qa",
        memberCount: 42,
        muted: false,
        canPinMessages: true,
        canViewMembers: true,
        scope: "bot_limited",
      }),
      groupMembersImpl: async () => ({
        members: [{ userID: "801", name: "Dave", username: "dave_dev", role: "owner" }],
        totalCount: 42,
        hasMore: false,
        scope: "admins_only",
      }),
      sharedCountsImpl: async () => ({
        counts: { files: { count: 1 } },
        scope: "local_since_join",
      }),
      sharedMediaImpl: async () => ({
        items: [
          {
            id: "703",
            sessionID: "-1004400",
            senderID: "801",
            senderName: "Dave",
            time: "2026-12-27T11:30:00Z",
            type: "file",
            content: "dark-audit.pdf",
            media: [{ type: "file", url: "media://file_703", name: "dark-audit.pdf", size: 4096 }],
          },
        ],
        hasMore: false,
        scope: "local_since_join",
      }),
    });

    env.renderApp();
    expect(await screen.findByText("Quoted reply check")).toBeInTheDocument();
    expect(document.documentElement.getAttribute("data-theme")).toBe("dark");

    // 5a. PinnedBar renders cleanly with tick & view-all button
    const pinnedBar = await screen.findByTestId("pinned-bar");
    expect(within(pinnedBar).getByTestId("pinned-bar-ticks")).toBeInTheDocument();
    expect(within(pinnedBar).getByTestId("pinned-bar-view-all")).toBeInTheDocument();

    // 5b. ReplyBlock (tg-reply-self + tg-reply-quote) & <mark> quote highlight on jump
    const replyBlock = await screen.findByTestId("quote-block");
    expect(replyBlock.className).toContain("tg-reply-self");
    expect(replyBlock.className).toContain("tg-reply-quote");
    fireEvent.click(replyBlock);
    const quoteMark = await screen.findByTestId("quote-substring-highlight");
    expect(quoteMark.tagName).toBe("MARK");
    expect(quoteMark.className).toContain("tg-quote-mark");

    // 5c. Inspector + scope banner + SharedMedia L3 expanded table
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    const membersNotice = await within(inspector).findByTestId("inspector-members-scope-notice");
    expect(membersNotice.className).toContain("tg-scope-banner");

    fireEvent.click(await within(inspector).findByTestId("inspector-tab-files"));
    const sharedNotice = await within(inspector).findByTestId("shared-media-scope-notice");
    expect(sharedNotice.className).toContain("tg-scope-banner");

    // Expand to L3 browse mode -> renders semantic table with tg-shared-table class
    fireEvent.click(within(inspector).getByTestId("inspector-expand-btn"));
    const filesTable = await within(inspector).findByTestId("shared-table-files");
    expect(filesTable.className).toContain("tg-shared-table");
    expect(within(filesTable).getByText("dark-audit.pdf")).toBeInTheDocument();

    // Collapse Inspector, open ForwardMessagesDialog (<dialog class="tg-modal">)
    fireEvent.click(within(inspector).getByTestId("inspector-expand-btn"));
    fireEvent.click(screen.getByTestId("msg-more-btn-702"));
    fireEvent.click(await screen.findByTestId("msg-action-forward-702"));
    const forwardDialog = await screen.findByTestId("forward-dialog");
    expect(forwardDialog.tagName).toBe("DIALOG");
    expect(forwardDialog.className).toContain("tg-modal");
    expect(forwardDialog.innerHTML).toContain("bg-popover");
    expect(forwardDialog.innerHTML).toContain("border-border");
  });
});
