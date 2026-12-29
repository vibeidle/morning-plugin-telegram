import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import {
  MUTE_FOREVER_UNTIL,
  type Channel,
  type ConnectionState,
  type Contact,
  type ForumTopic,
  type GroupInviteResponse,
  type GroupMembersResponse,
  type Message,
  type MessageReportResponse,
  type PeerProfile,
  type PinnedMessagesResponse,
  type Session,
  type SessionLeaveResponse,
} from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");
const channelBotFixture = loadContract<Channel>("channel_bot.json");

interface PR2bEnvOptions {
  channel?: Channel;
  sessions: Session[];
  extraSessionsByID?: Record<string, Session>;
  messagesBySession?: Record<string, Message[]>;
  contacts?: Contact[];
  topicsBySession?: Record<string, ForumTopic[]>;
  initialContext?: Partial<MorningViewContext>;
  fromBackup?: boolean;
  peerProfileImpl?: (args: Record<string, unknown>) => Promise<PeerProfile>;
  groupMembersImpl?: (args: Record<string, unknown>) => Promise<GroupMembersResponse>;
  pinnedMessagesImpl?: (args: Record<string, unknown>) => Promise<PinnedMessagesResponse>;
  peerNotifySetImpl?: (args: Record<string, unknown>) => Promise<{ ok: boolean }>;
  contactManageImpl?: (args: Record<string, unknown>) => Promise<{ ok: boolean }>;
  peerBlockImpl?: (args: Record<string, unknown>) => Promise<{ ok: boolean }>;
  groupInviteImpl?: (args: Record<string, unknown>) => Promise<GroupInviteResponse>;
  sessionLeaveImpl?: (args: Record<string, unknown>) => Promise<SessionLeaveResponse>;
  peerReportImpl?: (args: Record<string, unknown>) => Promise<{ ok: boolean }>;
  messageReportImpl?: (args: Record<string, unknown>) => Promise<MessageReportResponse>;
  messageForwardImpl?: (args: Record<string, unknown>) => Promise<{ ok: boolean }>;
  messagePinImpl?: (args: Record<string, unknown>) => Promise<{ ok: boolean }>;
  peerShareContactImpl?: (args: Record<string, unknown>) => Promise<{ ok: boolean }>;
}

function setupPR2bEnv(opts: PR2bEnvOptions) {
  Object.defineProperty(window, "innerWidth", {
    configurable: true,
    writable: true,
    value: 1440,
  });

  const mutableChannel: Channel = opts.channel
    ? {
        ...opts.channel,
        payload: opts.channel.payload
          ? {
              ...opts.channel.payload,
              telegram: opts.channel.payload.telegram
                ? { ...opts.channel.payload.telegram }
                : undefined,
            }
          : undefined,
      }
    : {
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
    channelID: mutableChannel.accountID || "user:987654321",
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
            id: mutableChannel.id || currentContext.channelID || "ch_tg",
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
      if (reqPath === "/contacts") {
        return { data: { items: opts.contacts ?? [] }, source };
      }
      if (reqPath === "/contacts/{contactID}") {
        const cid = options?.path?.contactID ?? "";
        const found = opts.contacts?.find((c) => c.id === cid);
        return { data: found ?? { id: cid, displayName: cid }, source };
      }
      if (reqPath === "/groups") {
        return { data: { items: [] }, source };
      }
      return { data: {}, source };
    },
  );

  const apiPost = vi.fn(async () => ({ data: { messages: [] } }));

  const call = vi.fn(async (name: string, args?: Record<string, unknown>) => {
    const a = args ?? {};
    if (name === "folder.list") return { items: [] };
    if (name === "topic.list") {
      const sid = String(a.sessionID ?? "");
      return { items: opts.topicsBySession?.[sid] ?? [] };
    }
    if (name === "session.mark_read") return { ok: true };
    if (name === "sync.conversation") return { fetchedMessages: 0, historyExhausted: true };
    if (name === "peer.presence") return { items: {} };
    if (name === "peer.online_count") return { onlineCount: 5 };
    if (name === "peer.boosts") return { level: 0, currentLevelBoosts: 0, boosts: 0, nextLevelBoosts: 0 };
    if (name === "peer.common_groups") return { groups: [], hasMore: false };
    if (name === "peer.profile") {
      if (opts.peerProfileImpl) return opts.peerProfileImpl(a);
      return {
        peerID: String(a.peerID ?? ""),
        peerKind: "user",
        title: String(a.peerID ?? ""),
        muted: false,
      };
    }
    if (name === "group.members") {
      if (opts.groupMembersImpl) return opts.groupMembersImpl(a);
      return { members: [], totalCount: 0, hasMore: false };
    }
    if (name === "message.pinned") {
      if (opts.pinnedMessagesImpl) return opts.pinnedMessagesImpl(a);
      return { items: [], totalCount: 0 };
    }
    if (name === "peer.notify_set") {
      if (opts.peerNotifySetImpl) return opts.peerNotifySetImpl(a);
      return { ok: true };
    }
    if (name === "contact.manage") {
      if (opts.contactManageImpl) return opts.contactManageImpl(a);
      return { ok: true };
    }
    if (name === "peer.block") {
      if (opts.peerBlockImpl) return opts.peerBlockImpl(a);
      return { ok: true };
    }
    if (name === "group.invite") {
      if (opts.groupInviteImpl) return opts.groupInviteImpl(a);
      return { ok: true, invited: Array.isArray(a.userIDs) ? (a.userIDs as string[]) : [], skipped: [] };
    }
    if (name === "session.leave") {
      if (opts.sessionLeaveImpl) return opts.sessionLeaveImpl(a);
      return { status: a.action === "join" ? "joined" : "left" };
    }
    if (name === "peer.report") {
      if (opts.peerReportImpl) return opts.peerReportImpl(a);
      return { ok: true };
    }
    if (name === "message.report") {
      if (opts.messageReportImpl) return opts.messageReportImpl(a);
      return { status: "reported" };
    }
    if (name === "message.forward") {
      if (opts.messageForwardImpl) return opts.messageForwardImpl(a);
      return { ok: true };
    }
    if (name === "message.pin") {
      if (opts.messagePinImpl) return opts.messagePinImpl(a);
      return { ok: true };
    }
    if (name === "peer.share_contact") {
      if (opts.peerShareContactImpl) return opts.peerShareContactImpl(a);
      return { ok: true };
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
    kv: {
      get: vi.fn(async () => {
        throw Object.assign(new Error("Not found"), { status: 404, code: "common.not_found" });
      }),
      set: vi.fn(async () => ({ key: "", value: "", revision: 1 })),
      delete: vi.fn(async () => undefined),
      list: vi.fn(async () => ({ items: [] })),
      patch: vi.fn(async () => ({ items: [] })),
    },
    openExternal: vi.fn(async () => undefined),
    openPage: vi.fn(async () => undefined),
    files: {
      url: (ref: string) => `https://morning.local/files/${ref.slice("media://".length)}`,
      choose: vi.fn(async () => []),
      upload: vi.fn(async () => ({ uploadID: "u1", name: "a.txt", size: 1 })),
      cancel: vi.fn(async () => undefined),
      onUpload: vi.fn(() => () => {}),
      save: vi.fn(async () => undefined),
    },
    ui: {
      setHeader: vi.fn(async () => undefined),
      onAction(fn: (ev: MorningViewActionEvent) => void) {
        actionListeners.add(fn);
        return () => actionListeners.delete(fn);
      },
      setRoute,
      setSubnavOpen: vi.fn(async () => undefined),
      openPage: vi.fn(async () => undefined),
      copyText,
      toast: toast.show,
    },
  };

  Object.assign(window, {
    morning: {
      version: 1,
      context: currentContext,
      call,
      api: { get: apiGet, post: apiPost },
      kv: client.kv,
      ui: client.ui,
      events: { subscribe: vi.fn(() => () => {}) },
      files: client.files,
    },
    morningKit: {
      version: "0.0.1",
      client,
      toast,
      copyText,
    },
  });

  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 } },
  });

  const emitAction = (ev: MorningViewActionEvent) => {
    act(() => {
      actionListeners.forEach((fn) => fn(ev));
    });
  };

  const emitEvent = (ev: MorningViewEvent<Record<string, unknown>>) => {
    act(() => {
      eventListeners.forEach((fn) => fn(ev));
    });
  };

  const setConnectionState = (state: ConnectionState) => {
    if (mutableChannel.payload?.telegram) {
      mutableChannel.payload.telegram.connectionState = state;
    }
    emitEvent({
      type: "channel.updated",
      data: { channelID: currentContext.channelID },
    });
  };

  return {
    call,
    toast,
    copyText,
    emitAction,
    emitEvent,
    setConnectionState,
    mutableChannel,
    mutableSessions,
    extraSessions,
    queryClient,
    renderApp: () => render(<App queryClient={queryClient} />),
  };
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe("Channel View v2 PR #2b: Write Actions, Five-Entity Menus, Dialogs & Interactive Bottom Bars", () => {
  it("1. Mute durations (1h / forever / unmute) call peer.notify_set with exact muteUntil payloads", async () => {
    let isMuted = false;
    let currentMuteUntil = 0;

    const dmSession: Session = {
      id: "4001",
      name: "Alice Lin",
      content: "Hello",
      payload: { telegram: { chatType: "private", username: "alicelin", membership: "joined", canPost: true } },
    };

    const env = setupPR2bEnv({
      sessions: [dmSession],
      messagesBySession: {
        "4001": [{ id: "10", sessionID: "4001", senderID: "4001", senderName: "Alice Lin", type: "text", content: "Hi" }],
      },
      initialContext: { sessionID: "4001" },
      peerProfileImpl: async () => ({
        peerID: "4001",
        peerKind: "user",
        title: "Alice Lin",
        username: "alicelin",
        muted: isMuted,
        muteUntil: currentMuteUntil,
      }),
      peerNotifySetImpl: async (args) => {
        isMuted = Boolean(args.muted);
        currentMuteUntil = typeof args.muteUntil === "number" ? args.muteUntil : 0;
        return { ok: true };
      },
    });

    env.renderApp();
    await screen.findByText("Hi");

    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");

    // 1 hour mute
    fireEvent.click(within(inspector).getByTestId("inspector-mute-btn"));
    const menu1 = await screen.findByTestId("mute-duration-menu");
    const before1h = Math.floor(Date.now() / 1000);
    fireEvent.click(within(menu1).getByTestId("mute-option-1h"));

    await waitFor(() => {
      const calls = env.call.mock.calls.filter(([name]) => name === "peer.notify_set");
      expect(calls).toHaveLength(1);
      const args = calls[0][1] as { sessionID: string; muted: boolean; muteUntil: number };
      expect(args.sessionID).toBe("4001");
      expect(args.muted).toBe(true);
      expect(args.muteUntil).toBeGreaterThanOrEqual(before1h + 3590);
      expect(args.muteUntil).toBeLessThanOrEqual(before1h + 3610);
    });

    // Forever mute (2147483647)
    fireEvent.click(within(inspector).getByTestId("inspector-mute-btn"));
    const menu2 = await screen.findByTestId("mute-duration-menu");
    fireEvent.click(within(menu2).getByTestId("mute-option-forever"));

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.notify_set", {
        sessionID: "4001",
        muted: true,
        muteUntil: MUTE_FOREVER_UNTIL,
      });
    });

    // Unmute (muted: false, no muteUntil)
    fireEvent.click(within(inspector).getByTestId("inspector-mute-btn"));
    const menu3 = await screen.findByTestId("mute-duration-menu");
    fireEvent.click(within(menu3).getByTestId("mute-option-unmute"));

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.notify_set", {
        sessionID: "4001",
        muted: false,
      });
    });
  });

  it("2. Contact add/delete calls contact.manage; User block/unblock & Bot stop/restartBot call peer.block", async () => {
    let userIsContact = false;
    let userIsBlocked = false;
    let botIsBlocked = false;

    const userSession: Session = {
      id: "4010",
      name: "Mara Ellison",
      content: "ping",
      payload: { telegram: { chatType: "private", username: "mara_e", membership: "joined", canPost: true } },
    };
    const botSession: Session = {
      id: "5010",
      name: "Digest Bot",
      content: "/help",
      payload: { telegram: { chatType: "bot", username: "digest_bot", membership: "joined", canPost: true } },
    };

    const env = setupPR2bEnv({
      sessions: [userSession, botSession],
      messagesBySession: {
        "4010": [{ id: "1", sessionID: "4010", senderID: "4010", senderName: "Mara Ellison", type: "text", content: "ping" }],
        "5010": [{ id: "2", sessionID: "5010", senderID: "5010", senderName: "Digest Bot", type: "text", content: "Ready" }],
      },
      initialContext: { sessionID: "4010" },
      peerProfileImpl: async (args) => {
        if (args.peerID === "5010") {
          return {
            peerID: "5010",
            peerKind: "bot",
            title: "Digest Bot",
            username: "digest_bot",
            isBlocked: botIsBlocked,
            muted: false,
            botInfo: { privacyMode: "commands_only", canJoinGroups: true },
          };
        }
        return {
          peerID: "4010",
          peerKind: "user",
          title: "Mara Ellison",
          username: "mara_e",
          phone: "+15550001234",
          isContact: userIsContact,
          isBlocked: userIsBlocked,
          muted: false,
        };
      },
      contactManageImpl: async (args) => {
        userIsContact = args.action === "add";
        return { ok: true };
      },
      peerBlockImpl: async (args) => {
        if (args.peerID === "5010") botIsBlocked = Boolean(args.blocked);
        else userIsBlocked = Boolean(args.blocked);
        return { ok: true };
      },
    });

    env.renderApp();
    await screen.findByText("ping");

    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");

    // Wait for profile to load
    await within(inspector).findByTestId("inspector-phone-btn");

    // Add contact
    fireEvent.click(within(inspector).getByTestId("inspector-more-btn"));
    fireEvent.click(await screen.findByTestId("inspector-action-add-contact"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith(
        "contact.manage",
        expect.objectContaining({
          action: "add",
          userID: "4010",
          firstName: "Mara Ellison",
          phone: "+15550001234",
        }),
      );
    });

    // Delete contact (requires confirmation modal)
    await waitFor(() => expect(within(inspector).getByTestId("inspector-status-badges")).toHaveTextContent("联系人"));
    fireEvent.click(within(inspector).getByTestId("inspector-more-btn"));
    fireEvent.click(await screen.findByTestId("inspector-action-delete-contact"));
    const confirmDel = await screen.findByTestId("confirm-action-dialog");
    fireEvent.click(within(confirmDel).getByTestId("confirm-action-submit"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("contact.manage", {
        action: "delete",
        userID: "4010",
      });
    });

    // Block user (danger item -> confirmation modal)
    fireEvent.click(within(inspector).getByTestId("inspector-more-btn"));
    fireEvent.click(await screen.findByTestId("inspector-action-block"));
    const confirmBlock = await screen.findByTestId("confirm-action-dialog");
    fireEvent.click(within(confirmBlock).getByTestId("confirm-action-submit"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.block", {
        peerID: "4010",
        blocked: true,
      });
    });

    // Switch to Bot session -> stop & block bot -> unblock & restartBot: true
    fireEvent.click(screen.getByTestId("session-item-5010"));
    await screen.findByText("Ready");

    const botInspector = await screen.findByTestId("detail-drawer");
    await within(botInspector).findByTestId("inspector-bot-info-card");

    // Bot with canJoinGroups: true shows '添加到群组'
    fireEvent.click(within(botInspector).getByTestId("inspector-more-btn"));
    expect(await screen.findByTestId("inspector-action-add-to-group")).toBeInTheDocument();

    // Stop & block bot
    fireEvent.click(screen.getByTestId("inspector-action-stop-bot"));
    const confirmStopBot = await screen.findByTestId("confirm-action-dialog");
    fireEvent.click(within(confirmStopBot).getByTestId("confirm-action-submit"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.block", {
        peerID: "5010",
        blocked: true,
      });
    });

    // Unblock & restartBot: true
    await waitFor(() => expect(within(botInspector).getByTestId("inspector-status-badges")).toHaveTextContent("已屏蔽"));
    fireEvent.click(within(botInspector).getByTestId("inspector-more-btn"));
    fireEvent.click(await screen.findByTestId("inspector-action-restart-bot"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.block", {
        peerID: "5010",
        blocked: false,
        restartBot: true,
      });
    });
  });

  it("3. Invite to Group displays invited & skipped privacy reasons cleanly inline without crashing", async () => {
    const groupSession: Session = {
      id: "-1009001",
      name: "Core Engineering",
      content: "Standup",
      payload: {
        telegram: { chatType: "supergroup", username: "core_eng", membership: "joined", canPost: true, memberCount: 12 },
      },
    };
    const contacts: Contact[] = [
      { id: "7001", displayName: "Bob Chen", payload: { telegram: { username: "bobchen" } } },
      { id: "7002", displayName: "Private Eve", payload: { telegram: { username: "eve_priv" } } },
    ];

    const env = setupPR2bEnv({
      sessions: [groupSession],
      contacts,
      messagesBySession: {
        "-1009001": [{ id: "100", sessionID: "-1009001", senderID: "7001", senderName: "Bob Chen", type: "text", content: "Standup" }],
      },
      initialContext: { sessionID: "-1009001" },
      peerProfileImpl: async () => ({
        peerID: "-1009001",
        peerKind: "supergroup",
        title: "Core Engineering",
        username: "core_eng",
        membership: "joined",
        canInviteUsers: true,
        canViewMembers: true,
        memberCount: 12,
        muted: false,
      }),
      groupInviteImpl: async () => ({
        ok: true,
        invited: ["7001"],
        skipped: [{ userID: "7002", reason: "user_privacy_restricted" }],
      }),
    });

    env.renderApp();
    await screen.findByText("Standup");

    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    await waitFor(() => expect(env.call).toHaveBeenCalledWith("peer.profile", expect.objectContaining({ peerID: "-1009001" })));

    fireEvent.click(within(inspector).getByTestId("inspector-more-btn"));
    fireEvent.click(await screen.findByTestId("inspector-action-invite-members"));

    const dialog = await screen.findByTestId("invite-to-group-dialog");
    fireEvent.click(await within(dialog).findByTestId("invite-candidate-7001"));
    fireEvent.click(within(dialog).getByTestId("invite-candidate-7002"));
    fireEvent.click(within(dialog).getByTestId("invite-submit-btn"));

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("group.invite", {
        sessionID: "-1009001",
        userIDs: ["7001", "7002"],
      });
    });

    // Inline skipped reason display
    const skippedList = await within(dialog).findByTestId("invite-skipped-list");
    expect(within(skippedList).getByTestId("invite-skipped-7002")).toHaveTextContent("Private Eve");
    expect(within(skippedList).getByTestId("invite-skipped-7002")).toHaveTextContent("隐私设置不允许被拉入群组");

    fireEvent.click(within(dialog).getByTestId("invite-result-close-btn"));
    await waitFor(() => expect(screen.queryByTestId("invite-to-group-dialog")).toBeNull());
  });

  it("4. Leave Group confirm dialog shows history preservation notice and calls session.leave(action='leave')", async () => {
    const groupSession: Session = {
      id: "-1009002",
      name: "Weekend Cycling",
      content: "Route map",
      payload: { telegram: { chatType: "group", membership: "joined", canPost: true, memberCount: 8 } },
    };

    const env = setupPR2bEnv({
      sessions: [groupSession],
      messagesBySession: {
        "-1009002": [{ id: "5", sessionID: "-1009002", senderID: "7001", senderName: "Rider", type: "text", content: "Route map" }],
      },
      initialContext: { sessionID: "-1009002" },
      peerProfileImpl: async () => ({
        peerID: "-1009002",
        peerKind: "group",
        title: "Weekend Cycling",
        membership: "joined",
        memberCount: 8,
        muted: false,
      }),
    });

    env.renderApp();
    await screen.findByText("Route map");

    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    await waitFor(() => expect(env.call).toHaveBeenCalledWith("peer.profile", expect.objectContaining({ peerID: "-1009002" })));

    fireEvent.click(within(inspector).getByTestId("inspector-more-btn"));
    fireEvent.click(await screen.findByTestId("inspector-action-leave"));

    const confirmDialog = await screen.findByTestId("confirm-action-dialog");
    expect(confirmDialog).toHaveTextContent("离开后本地历史消息仍会保留");
    fireEvent.click(within(confirmDialog).getByTestId("confirm-action-submit"));

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("session.leave", {
        sessionID: "-1009002",
        action: "leave",
      });
    });
  });

  it("5. Preview bottom bar '加入' handles joined, request_sent, and verification_required (botUsername & botID)", async () => {
    const previewJoined: Session = {
      id: "-1008101",
      name: "Public Announcements",
      content: "Welcome",
      payload: {
        telegram: { chatType: "supergroup", username: "pub_ann", membership: "preview", canPost: true },
      },
    };
    const previewApproval: Session = {
      id: "-1008102",
      name: "Moderated Builders",
      content: "Apply here",
      payload: {
        telegram: { chatType: "supergroup", username: "mod_builders", membership: "preview", canPost: true },
      },
    };
    const previewVerify: Session = {
      id: "-1008103",
      name: "Verified Guild",
      content: "Verify first",
      payload: {
        telegram: { chatType: "supergroup", username: "verified_guild", membership: "preview", canPost: true },
      },
    };

    const env = setupPR2bEnv({
      sessions: [previewJoined, previewApproval, previewVerify],
      messagesBySession: {
        "-1008101": [{ id: "1", sessionID: "-1008101", senderID: "900", senderName: "Mod", type: "text", content: "Welcome" }],
        "-1008102": [{ id: "2", sessionID: "-1008102", senderID: "900", senderName: "Mod", type: "text", content: "Apply here" }],
        "-1008103": [{ id: "3", sessionID: "-1008103", senderID: "900", senderName: "Mod", type: "text", content: "Verify first" }],
      },
      initialContext: { sessionID: "-1008101" },
      sessionLeaveImpl: async (args) => {
        if (args.sessionID === "-1008101") {
          const updated: Session = {
            ...previewJoined,
            payload: { telegram: { ...previewJoined.payload!.telegram!, membership: "joined" } },
          };
          env.mutableSessions[0] = updated;
          return { status: "joined", session: updated };
        }
        if (args.sessionID === "-1008102") {
          return { status: "request_sent" };
        }
        return {
          status: "verification_required",
          botID: "888777",
          botUsername: "shield_verify_bot",
        };
      },
    });

    env.renderApp();

    // Case A: joined -> composer becomes active
    const previewBarA = await screen.findByTestId("membership-preview-footer");
    expect(previewBarA).toHaveTextContent("加入后会出现在会话列表里");
    expect(screen.queryByRole("textbox")).toBeNull();

    fireEvent.click(within(previewBarA).getByTestId("membership-join-btn"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("session.leave", {
        sessionID: "-1008101",
        action: "join",
      });
    });
    expect(await screen.findByRole("textbox")).toBeInTheDocument();

    // Case B: request_sent -> inline status notice
    fireEvent.click(screen.getByTestId("session-item--1008102"));
    const previewBarB = await screen.findByTestId("membership-preview-footer");
    fireEvent.click(within(previewBarB).getByTestId("membership-join-btn"));
    expect(await screen.findByTestId("membership-join-status")).toHaveTextContent(
      "已提交加入申请，等待管理员审批",
    );

    // Case C: verification_required -> displays @botUsername notice
    fireEvent.click(screen.getByTestId("session-item--1008103"));
    const previewBarC = await screen.findByTestId("membership-preview-footer");
    fireEvent.click(within(previewBarC).getByTestId("membership-join-btn"));
    const verifyNotice = await screen.findByTestId("membership-join-status");
    expect(verifyNotice).toHaveTextContent("@shield_verify_bot");
    expect(verifyNotice).toHaveTextContent("Telegram 官方客户端");
  });

  it("5b. Preview bottom bar '加入' handles verification_required with botID fallback when botUsername is absent", async () => {
    const previewVerifyByID: Session = {
      id: "-1008104",
      name: "ID Verified Group",
      content: "Verify by ID",
      payload: {
        telegram: { chatType: "supergroup", username: "id_verified", membership: "preview", canPost: true },
      },
    };
    const env = setupPR2bEnv({
      sessions: [previewVerifyByID],
      messagesBySession: {
        "-1008104": [{ id: "4", sessionID: "-1008104", senderID: "900", senderName: "Mod", type: "text", content: "Verify by ID" }],
      },
      initialContext: { sessionID: "-1008104" },
      sessionLeaveImpl: async () => ({
        status: "verification_required",
        botID: "99112233",
      }),
    });

    env.renderApp();
    const previewBar = await screen.findByTestId("membership-preview-footer");
    fireEvent.click(within(previewBar).getByTestId("membership-join-btn"));
    const verifyNotice = await screen.findByTestId("membership-join-status");
    expect(verifyNotice).toHaveTextContent("99112233");
    expect(verifyNotice).toHaveTextContent("Telegram 官方客户端");
  });

  it("6. Left bottom bar shows '重新加入' ONLY for public supergroup/channel, and NO button for private supergroup & basic group", async () => {
    const leftPublicSupergroup: Session = {
      id: "-1008201",
      name: "Public SG",
      content: "Old sg msg",
      payload: { telegram: { chatType: "supergroup", username: "public_sg", membership: "left" } },
    };
    const leftPublicChannel: Session = {
      id: "-1008202",
      name: "Public Chan",
      content: "Old ch msg",
      payload: { telegram: { chatType: "channel", usernames: ["public_chan"], membership: "left" } },
    };
    const leftPrivateSupergroup: Session = {
      id: "-1008203",
      name: "Private SG",
      content: "Secret sg msg",
      payload: { telegram: { chatType: "supergroup", membership: "left" } },
    };
    const leftBasicGroup: Session = {
      id: "-1008204",
      name: "Basic Group",
      content: "Old basic msg",
      payload: { telegram: { chatType: "group", username: "legacy_ignored", membership: "left" } },
    };

    const env = setupPR2bEnv({
      sessions: [leftPublicSupergroup, leftPublicChannel, leftPrivateSupergroup, leftBasicGroup],
      messagesBySession: {
        "-1008201": [{ id: "1", sessionID: "-1008201", senderID: "1", senderName: "A", type: "text", content: "Old sg msg" }],
        "-1008202": [{ id: "2", sessionID: "-1008202", senderID: "1", senderName: "A", type: "text", content: "Old ch msg" }],
        "-1008203": [{ id: "3", sessionID: "-1008203", senderID: "1", senderName: "A", type: "text", content: "Secret sg msg" }],
        "-1008204": [{ id: "4", sessionID: "-1008204", senderID: "1", senderName: "A", type: "text", content: "Old basic msg" }],
      },
      initialContext: { sessionID: "-1008201" },
    });

    env.renderApp();

    // Public supergroup -> shows '重新加入'
    const barPubSG = await screen.findByTestId("membership-left-footer");
    const rejoinSG = within(barPubSG).getByTestId("membership-rejoin-btn");
    expect(rejoinSG).toHaveTextContent("重新加入");
    fireEvent.click(rejoinSG);
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("session.leave", {
        sessionID: "-1008201",
        action: "join",
      });
    });

    // Public channel -> shows '重新加入'
    fireEvent.click(screen.getByTestId("session-item--1008202"));
    const barPubCh = await screen.findByTestId("membership-left-footer");
    expect(within(barPubCh).getByTestId("membership-rejoin-btn")).toHaveTextContent("重新加入");

    // Private supergroup (no username) -> NO rejoin button, shows invite-link notice
    fireEvent.click(screen.getByTestId("session-item--1008203"));
    const barPrivSG = await screen.findByTestId("membership-left-footer");
    expect(barPrivSG).toHaveTextContent("需要新的邀请链接");
    expect(within(barPrivSG).queryByTestId("membership-rejoin-btn")).toBeNull();

    // Basic group (chatType === 'group') -> NO rejoin button, shows invite-link notice
    fireEvent.click(screen.getByTestId("session-item--1008204"));
    const barBasic = await screen.findByTestId("membership-left-footer");
    expect(barBasic).toHaveTextContent("需要新的邀请链接");
    expect(within(barBasic).queryByTestId("membership-rejoin-btn")).toBeNull();
  });

  it("7. Multi-step Message Report (choose_option -> add_comment -> reported) & Peer Report call message.report / peer.report", async () => {
    const groupSession: Session = {
      id: "-1008301",
      name: "Community Chat",
      content: "Suspicious link",
      payload: { telegram: { chatType: "supergroup", username: "comm_chat", membership: "joined", canPost: true } },
    };

    const env = setupPR2bEnv({
      sessions: [groupSession],
      messagesBySession: {
        "-1008301": [
          {
            id: "555",
            sessionID: "-1008301",
            senderID: "6001",
            senderName: "Spammer",
            type: "text",
            content: "Suspicious link",
          },
        ],
      },
      initialContext: { sessionID: "-1008301" },
      peerProfileImpl: async () => ({
        peerID: "-1008301",
        peerKind: "supergroup",
        title: "Community Chat",
        username: "comm_chat",
        membership: "joined",
        muted: false,
      }),
      messageReportImpl: async (args) => {
        if (!args.option) {
          return {
            status: "choose_option",
            title: "Choose a report category",
            options: [
              { text: "Spam or scam", option: "b3B0X3NwYW0=" },
              { text: "Illegal content", option: "b3B0X2lsbGVnYWw=" },
            ],
          };
        }
        if (args.option === "b3B0X3NwYW0=") {
          return {
            status: "add_comment",
            title: "Add details about the spam",
            option: "Y29tbWVudA==",
            commentOptional: false,
          };
        }
        if (args.option === "Y29tbWVudA==" && typeof args.message === "string" && args.message.trim().length > 0) {
          return { status: "reported" };
        }
        return {
          status: "add_comment",
          title: "Add details about the spam",
          option: "Y29tbWVudA==",
          commentOptional: false,
        };
      },
    });

    env.renderApp();
    await screen.findByText("Suspicious link");

    // 7a. Multi-step message report
    fireEvent.click(await screen.findByTestId("msg-more-btn-555"));
    fireEvent.click(await screen.findByTestId("msg-action-report-555"));

    const msgReportDialog = await screen.findByTestId("message-report-dialog");
    expect(await within(msgReportDialog).findByTestId("msg-report-step-title")).toHaveTextContent(
      "Choose a report category",
    );
    expect(env.call).toHaveBeenCalledWith("message.report", {
      sessionID: "-1008301",
      messageIDs: ["555"],
    });

    // Step 2: choose_option -> add_comment
    fireEvent.click(within(msgReportDialog).getByTestId("msg-report-option-0"));
    expect(await within(msgReportDialog).findByTestId("msg-report-comment")).toBeInTheDocument();
    const submitBtn = within(msgReportDialog).getByTestId("msg-report-submit-btn");
    // commentOptional: false -> submit disabled while empty
    expect(submitBtn).toBeDisabled();

    // Verify Back button returns to choose_option cleanly
    fireEvent.click(within(msgReportDialog).getByTestId("msg-report-back-btn"));
    expect(await within(msgReportDialog).findByTestId("msg-report-option-0")).toBeInTheDocument();

    // Advance again & submit required comment
    fireEvent.click(within(msgReportDialog).getByTestId("msg-report-option-0"));
    const commentBox2 = await within(msgReportDialog).findByTestId("msg-report-comment");
    fireEvent.change(commentBox2, { target: { value: "Phishing URL in chat" } });
    fireEvent.click(within(msgReportDialog).getByTestId("msg-report-submit-btn"));

    expect(await within(msgReportDialog).findByTestId("msg-report-success")).toBeInTheDocument();
    expect(env.call).toHaveBeenCalledWith("message.report", {
      sessionID: "-1008301",
      messageIDs: ["555"],
      option: "Y29tbWVudA==",
      message: "Phishing URL in chat",
    });
    fireEvent.click(within(msgReportDialog).getByTestId("msg-report-close-btn"));
    await waitFor(() => expect(screen.queryByTestId("message-report-dialog")).toBeNull());

    // 7b. Peer Report from Inspector ··· menu
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    await waitFor(() => expect(env.call).toHaveBeenCalledWith("peer.profile", expect.objectContaining({ peerID: "-1008301" })));

    fireEvent.click(within(inspector).getByTestId("inspector-more-btn"));
    fireEvent.click(await screen.findByTestId("inspector-action-report"));

    const peerReportDialog = await screen.findByTestId("peer-report-dialog");
    expect(within(peerReportDialog).getByTestId("peer-report-submit-btn")).toBeDisabled();
    fireEvent.click(within(peerReportDialog).getByTestId("peer-report-reason-spam"));
    fireEvent.change(within(peerReportDialog).getByTestId("peer-report-note"), {
      target: { value: "Repeated scam messages" },
    });
    fireEvent.click(within(peerReportDialog).getByTestId("peer-report-submit-btn"));

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.report", {
        peerID: "-1008301",
        reason: "spam",
        message: "Repeated scam messages",
      });
    });
  });

  it("8. Forward modal (with Forum topic), Pin/Unpin from MessageItem & PinnedBar, Share Contact phone gating, and Bot mode write guards", async () => {
    let pinnedItems = [
      { messageID: "801", senderName: "Alice", snippet: "Release checklist" },
    ];

    const dmNoPhone: Session = {
      id: "9001",
      name: "NoPhone User",
      content: "Release checklist",
      payload: { telegram: { chatType: "private", username: "nophone_u", membership: "joined", canPost: true } },
    };
    const dmWithPhone: Session = {
      id: "9002",
      name: "HasPhone User",
      content: "Call me",
      payload: { telegram: { chatType: "private", username: "hasphone_u", membership: "joined", canPost: true } },
    };
    const forumTarget: Session = {
      id: "-1009999",
      name: "Product Forum",
      content: "Topics",
      payload: { telegram: { chatType: "supergroup", isForum: true, membership: "joined", canPost: true } },
    };

    const env = setupPR2bEnv({
      sessions: [dmNoPhone, dmWithPhone, forumTarget],
      topicsBySession: {
        "-1009999": [
          { subsessionID: "topic:42", anchorMessageID: "42", title: "Releases" },
        ],
      },
      messagesBySession: {
        "9001": [
          { id: "801", sessionID: "9001", senderID: "9001", senderName: "NoPhone User", type: "text", content: "Release checklist" },
          { id: "802", sessionID: "9001", senderID: "9001", senderName: "NoPhone User", type: "text", content: "Second message" },
        ],
        "9002": [
          { id: "803", sessionID: "9002", senderID: "9002", senderName: "HasPhone User", type: "text", content: "Call me" },
        ],
      },
      initialContext: { sessionID: "9001" },
      pinnedMessagesImpl: async (args) =>
        args.sessionID === "9001"
          ? { items: pinnedItems, totalCount: pinnedItems.length }
          : { items: [], totalCount: 0 },
      messagePinImpl: async (args) => {
        if (args.unpin) {
          pinnedItems = pinnedItems.filter((p) => p.messageID !== args.messageID);
        } else {
          pinnedItems = [
            { messageID: String(args.messageID), senderName: "NoPhone User", snippet: "Second message" },
            ...pinnedItems,
          ];
        }
        return { ok: true };
      },
      peerProfileImpl: async (args) => {
        if (args.peerID === "9002") {
          return {
            peerID: "9002",
            peerKind: "user",
            title: "HasPhone User",
            username: "hasphone_u",
            phone: "+8613800138000",
            muted: false,
          };
        }
        return {
          peerID: "9001",
          peerKind: "user",
          title: "NoPhone User",
          username: "nophone_u",
          phone: "",
          muted: false,
        };
      },
    });

    const { unmount } = env.renderApp();
    await screen.findByText("Second message");

    // 8a. PinnedBar omits accidental one-click unpin button; unpinning via MessageItem ··· menu calls message.pin({ unpin: true }) and clears PinnedBar
    const pinnedBar = await screen.findByTestId("pinned-bar");
    expect(within(pinnedBar).queryByTestId("pinned-bar-unpin")).toBeNull();
    expect(within(pinnedBar).getByTestId("pinned-bar-view-all")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("msg-more-btn-801"));
    fireEvent.click(await screen.findByTestId("msg-action-pin-801"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.pin", {
        sessionID: "9001",
        messageID: "801",
        unpin: true,
      });
    });
    await waitFor(() => expect(screen.queryByTestId("pinned-bar")).toBeNull());

    // 8b. Pin message from MessageItem ··· menu
    fireEvent.click(screen.getByTestId("msg-more-btn-802"));
    fireEvent.click(await screen.findByTestId("msg-action-pin-802"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.pin", {
        sessionID: "9001",
        messageID: "802",
      });
    });
    expect(await screen.findByTestId("pinned-bar-snippet")).toHaveTextContent("Second message");

    // 8c. Forward message to Forum target + topic
    fireEvent.click(screen.getByTestId("msg-more-btn-802"));
    fireEvent.click(await screen.findByTestId("msg-action-forward-802"));
    const fwdDialog = await screen.findByTestId("forward-dialog");
    fireEvent.click(within(fwdDialog).getByTestId("forward-target--1009999"));
    const topicSelect = await within(fwdDialog).findByTestId("forward-topic-select");
    fireEvent.change(topicSelect, { target: { value: "topic:42" } });
    fireEvent.click(within(fwdDialog).getByTestId("forward-submit-btn"));

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.forward", {
        fromSessionID: "9001",
        toSessionID: "-1009999",
        toSubsessionID: "topic:42",
        messageIDs: ["802"],
      });
    });
    expect(await within(fwdDialog).findByTestId("forward-success")).toHaveTextContent("Product Forum");
    fireEvent.click(within(fwdDialog).getByTestId("forward-done-btn"));

    // 8d. Share Contact HIDDEN when profile.phone is empty (public @username provides Copy Link)
    env.emitAction({ kind: "action", id: "info" });
    const inspectorNoPhone = await screen.findByTestId("detail-drawer");
    await waitFor(() => expect(env.call).toHaveBeenCalledWith("peer.profile", expect.objectContaining({ peerID: "9001" })));
    fireEvent.click(within(inspectorNoPhone).getByTestId("inspector-more-btn"));
    expect(screen.queryByTestId("inspector-action-share-contact")).toBeNull();
    expect(await screen.findByTestId("inspector-action-copy-link")).toBeInTheDocument();

    // 8e. Share Contact VISIBLE & calls peer.share_contact when profile.phone is present
    fireEvent.click(screen.getByTestId("session-item-9002"));
    await screen.findByText("Call me");
    const inspectorWithPhone = await screen.findByTestId("detail-drawer");
    await within(inspectorWithPhone).findByTestId("inspector-phone-btn");
    fireEvent.click(within(inspectorWithPhone).getByTestId("inspector-more-btn"));
    fireEvent.click(await screen.findByTestId("inspector-action-share-contact"));

    const shareDialog = await screen.findByTestId("share-contact-dialog");
    fireEvent.click(within(shareDialog).getByTestId("share-contact-target-9001"));
    fireEvent.click(within(shareDialog).getByTestId("share-contact-submit-btn"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.share_contact", {
        userID: "9002",
        toSessionID: "9001",
      });
    });
    expect(await within(shareDialog).findByTestId("share-contact-success")).toHaveTextContent("NoPhone User");

    unmount();

    // 8f. Bot mode strictly omits ALL User-only write actions (Inspector, PinnedBar, MessageItem, Preview Bar)
    const botGroup: Session = {
      id: "-1007777",
      name: "Bot Observed Group",
      content: "Bot ping",
      payload: { telegram: { chatType: "supergroup", username: "bot_grp", membership: "joined", canPost: true } },
    };
    const botEnv = setupPR2bEnv({
      channel: channelBotFixture,
      sessions: [botGroup],
      messagesBySession: {
        "-1007777": [
          { id: "901", sessionID: "-1007777", senderID: "555", senderName: "Member", type: "text", content: "Bot ping" },
        ],
      },
      initialContext: { sessionID: "-1007777" },
      pinnedMessagesImpl: async () => ({
        items: [{ messageID: "901", senderName: "Member", snippet: "Bot ping" }],
        totalCount: 1,
      }),
      peerProfileImpl: async () => ({
        peerID: "-1007777",
        peerKind: "supergroup",
        title: "Bot Observed Group",
        username: "bot_grp",
        muted: false,
        scope: "bot_limited",
      }),
    });

    botEnv.renderApp();
    await screen.findByText("Bot ping");

    // PinnedBar has no unpin button when canPinMessages is not true (never inferred from canPost)
    const botPinnedBar = await screen.findByTestId("pinned-bar");
    expect(within(botPinnedBar).queryByTestId("pinned-bar-unpin")).toBeNull();

    // MessageItem ··· menu in online Bot mode exposes ONLY Bot-supported forward (NO pin without canPinMessages, NO report)
    fireEvent.click(screen.getByTestId("msg-more-btn-901"));
    const botMsgMenu = await screen.findByTestId("msg-more-menu-901");
    expect(within(botMsgMenu).getByTestId("msg-action-forward-901")).toBeInTheDocument();
    expect(within(botMsgMenu).queryByTestId("msg-action-pin-901")).toBeNull();
    expect(within(botMsgMenu).queryByTestId("msg-action-report-901")).toBeNull();

    // Inspector in online Bot mode has NO Mute and ONLY Leave in ··· menu (NO invite/report/block)
    botEnv.emitAction({ kind: "action", id: "info" });
    const botInspector = await screen.findByTestId("detail-drawer");
    expect(within(botInspector).queryByTestId("inspector-mute-btn")).toBeNull();
    fireEvent.click(within(botInspector).getByTestId("inspector-more-btn"));
    const botInspectorMenu = await within(botInspector).findByTestId("inspector-more-menu");
    expect(within(botInspectorMenu).getByTestId("inspector-action-leave")).toBeInTheDocument();
    expect(within(botInspectorMenu).queryByTestId("inspector-action-report")).toBeNull();
    expect(within(botInspectorMenu).queryByTestId("inspector-action-invite-members")).toBeNull();

    // Zero User-only write tool calls in Bot mode
    const userOnlyTools = new Set([
      "peer.notify_set",
      "contact.manage",
      "peer.block",
      "group.invite",
      "peer.report",
      "message.report",
      "peer.share_contact",
    ]);
    for (const [toolName] of botEnv.call.mock.calls) {
      expect(userOnlyTools.has(String(toolName))).toBe(false);
    }
  });

  it("9. M6: Upstream offline state (connectionState='proxy_error') hides all User write entries and disables open dialogs until reconnected", async () => {
    const dmSession: Session = {
      id: "4100",
      name: "Offline Check User",
      content: "Hello",
      payload: {
        telegram: {
          chatType: "private",
          username: "offline_user",
          membership: "joined",
          canPost: true,
          canPinMessages: true,
        },
      },
    };
    const previewGroup: Session = {
      id: "-1009100",
      name: "Preview While Offline",
      content: "Preview msg",
      payload: {
        telegram: { chatType: "supergroup", username: "prev_off", membership: "preview", canPost: true },
      },
    };
    const leftPublicGroup: Session = {
      id: "-1009101",
      name: "Left Public While Offline",
      content: "Left msg",
      payload: {
        telegram: { chatType: "supergroup", username: "left_off", membership: "left" },
      },
    };

    // Part A: Start in non-backup, canWrite=true, connectionState="proxy_error"
    const offlineEnv = setupPR2bEnv({
      channel: {
        ...channelUserFixture,
        payload: {
          telegram: {
            ...channelUserFixture.payload!.telegram!,
            connectionState: "proxy_error",
          },
        },
      },
      sessions: [dmSession, previewGroup, leftPublicGroup],
      messagesBySession: {
        "4100": [
          { id: "11", sessionID: "4100", senderID: "4100", senderName: "Offline Check User", type: "text", content: "Hello" },
        ],
        "-1009100": [
          { id: "12", sessionID: "-1009100", senderID: "900", senderName: "Mod", type: "text", content: "Preview msg" },
        ],
        "-1009101": [
          { id: "13", sessionID: "-1009101", senderID: "900", senderName: "Mod", type: "text", content: "Left msg" },
        ],
      },
      initialContext: { sessionID: "4100", canWrite: true },
      fromBackup: false,
      pinnedMessagesImpl: async () => ({
        items: [{ messageID: "11", senderName: "Offline Check User", snippet: "Hello" }],
        totalCount: 1,
      }),
      peerProfileImpl: async () => ({
        peerID: "4100",
        peerKind: "user",
        title: "Offline Check User",
        username: "offline_user",
        phone: "+15551112222",
        muted: false,
      }),
    });

    const { unmount } = offlineEnv.renderApp();
    await screen.findByText("Hello");

    // PinnedBar unpin & MessageItem write menu hidden while proxy_error
    const pinnedBar = await screen.findByTestId("pinned-bar");
    expect(within(pinnedBar).queryByTestId("pinned-bar-unpin")).toBeNull();
    expect(screen.queryByTestId("msg-more-btn-11")).toBeNull();

    // Inspector mute & ··· menu hidden while proxy_error
    offlineEnv.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    await waitFor(() =>
      expect(offlineEnv.call).toHaveBeenCalledWith("peer.profile", expect.objectContaining({ peerID: "4100" })),
    );
    expect(within(inspector).queryByTestId("inspector-mute-btn")).toBeNull();
    expect(within(inspector).queryByTestId("inspector-more-btn")).toBeNull();

    // L1 UserProfilePopover ··· write menu hidden while proxy_error
    fireEvent.click(screen.getByTestId("sender-name-btn-11"));
    const popover = await screen.findByTestId("user-profile-popover");
    expect(within(popover).queryByTestId("user-popover-more-btn")).toBeNull();
    fireEvent.keyDown(window, { key: "Escape" });

    // Preview join & Left rejoin buttons hidden while proxy_error
    fireEvent.click(screen.getByTestId("session-item--1009100"));
    const previewBar = await screen.findByTestId("membership-preview-footer");
    expect(within(previewBar).queryByTestId("membership-join-btn")).toBeNull();

    fireEvent.click(screen.getByTestId("session-item--1009101"));
    const leftBar = await screen.findByTestId("membership-left-footer");
    expect(within(leftBar).queryByTestId("membership-rejoin-btn")).toBeNull();

    unmount();

    // Part B: Open PeerReportDialog while connected -> drop connection to proxy_error -> submit disabled & notice shown -> reconnect -> submit re-enabled & succeeds
    const liveEnv = setupPR2bEnv({
      sessions: [dmSession],
      messagesBySession: {
        "4100": [
          { id: "11", sessionID: "4100", senderID: "4100", senderName: "Offline Check User", type: "text", content: "Hello" },
        ],
      },
      initialContext: { sessionID: "4100", canWrite: true },
      peerProfileImpl: async () => ({
        peerID: "4100",
        peerKind: "user",
        title: "Offline Check User",
        username: "offline_user",
        muted: false,
      }),
    });

    liveEnv.renderApp();
    await screen.findByText("Hello");

    liveEnv.emitAction({ kind: "action", id: "info" });
    const liveInspector = await screen.findByTestId("detail-drawer");
    await waitFor(() =>
      expect(liveEnv.call).toHaveBeenCalledWith("peer.profile", expect.objectContaining({ peerID: "4100" })),
    );

    fireEvent.click(within(liveInspector).getByTestId("inspector-more-btn"));
    fireEvent.click(await screen.findByTestId("inspector-action-report"));

    const reportDialog = await screen.findByTestId("peer-report-dialog");
    fireEvent.click(within(reportDialog).getByTestId("peer-report-reason-spam"));
    expect(within(reportDialog).getByTestId("peer-report-submit-btn")).not.toBeDisabled();

    // Connection drops while dialog is open
    liveEnv.setConnectionState("proxy_error");
    expect(await within(reportDialog).findByTestId("dialog-offline-notice")).toBeInTheDocument();
    expect(within(reportDialog).getByTestId("peer-report-submit-btn")).toBeDisabled();

    // Attempting click while offline does not invoke peer.report
    fireEvent.click(within(reportDialog).getByTestId("peer-report-submit-btn"));
    expect(liveEnv.call.mock.calls.filter(([name]) => name === "peer.report")).toHaveLength(0);

    // Reconnect -> offline notice clears and submit re-enables
    liveEnv.setConnectionState("connected");
    await waitFor(() => {
      expect(within(reportDialog).queryByTestId("dialog-offline-notice")).toBeNull();
      expect(within(reportDialog).getByTestId("peer-report-submit-btn")).not.toBeDisabled();
    });

    fireEvent.click(within(reportDialog).getByTestId("peer-report-submit-btn"));
    await waitFor(() => {
      expect(liveEnv.call).toHaveBeenCalledWith("peer.report", {
        peerID: "4100",
        reason: "spam",
      });
    });
  });

  it("10. M8: Pin/Unpin in PinnedBar and MessageItem are strictly gated on canPinMessages (never inferred from canPost)", async () => {
    const restrictedGroup: Session = {
      id: "-1009201",
      name: "No-Pin Supergroup",
      content: "Pinned announcement",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "nopin_sg",
          membership: "joined",
          canPost: true,
          canPinMessages: false,
        },
      },
    };
    const unspecifiedPinGroup: Session = {
      id: "-1009202",
      name: "Unspecified-Pin Supergroup",
      content: "Another announcement",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "unknownpin_sg",
          membership: "joined",
          canPost: true,
        },
      },
    };
    const authorizedGroup: Session = {
      id: "-1009203",
      name: "Admin-Pin Supergroup",
      content: "Admin post",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "adminpin_sg",
          membership: "joined",
          canPost: true,
          canPinMessages: true,
        },
      },
    };

    const env = setupPR2bEnv({
      sessions: [restrictedGroup, unspecifiedPinGroup, authorizedGroup],
      messagesBySession: {
        "-1009201": [
          { id: "555", sessionID: "-1009201", senderID: "701", senderName: "Admin", type: "text", content: "Pinned announcement" },
        ],
        "-1009202": [
          { id: "556", sessionID: "-1009202", senderID: "701", senderName: "Admin", type: "text", content: "Another announcement" },
        ],
        "-1009203": [
          { id: "557", sessionID: "-1009203", senderID: "701", senderName: "Admin", type: "text", content: "Admin post" },
          { id: "558", sessionID: "-1009203", senderID: "702", senderName: "Member", type: "text", content: "Second post" },
        ],
      },
      initialContext: { sessionID: "-1009201" },
      pinnedMessagesImpl: async (args) => {
        if (args.sessionID === "-1009201") {
          return { items: [{ messageID: "555", senderName: "Admin", snippet: "Pinned announcement" }], totalCount: 1 };
        }
        if (args.sessionID === "-1009202") {
          return { items: [{ messageID: "556", senderName: "Admin", snippet: "Another announcement" }], totalCount: 1 };
        }
        return { items: [{ messageID: "557", senderName: "Admin", snippet: "Admin post" }], totalCount: 1 };
      },
    });

    env.renderApp();
    await screen.findByText("Pinned announcement");

    // 1. Restricted supergroup (canPost: true, canPinMessages: false):
    // PinnedBar unpin is hidden AND message ··· menu omits pin/unpin (while Forward & Report remain)
    const restrictedBar = await screen.findByTestId("pinned-bar");
    expect(within(restrictedBar).queryByTestId("pinned-bar-unpin")).toBeNull();

    fireEvent.click(screen.getByTestId("msg-more-btn-555"));
    const restrictedMenu = await screen.findByTestId("msg-more-menu-555");
    expect(within(restrictedMenu).queryByTestId("msg-action-pin-555")).toBeNull();
    expect(within(restrictedMenu).getByTestId("msg-action-forward-555")).toBeInTheDocument();
    expect(within(restrictedMenu).getByTestId("msg-action-report-555")).toBeInTheDocument();

    // 2. Fail-closed supergroup (canPost: true, canPinMessages omitted): still hidden
    fireEvent.click(screen.getByTestId("session-item--1009202"));
    await screen.findByText("Another announcement");
    const unknownBar = await screen.findByTestId("pinned-bar");
    expect(within(unknownBar).queryByTestId("pinned-bar-unpin")).toBeNull();
    fireEvent.click(screen.getByTestId("msg-more-btn-556"));
    expect(within(await screen.findByTestId("msg-more-menu-556")).queryByTestId("msg-action-pin-556")).toBeNull();

    expect(env.call.mock.calls.filter(([name]) => name === "message.pin")).toHaveLength(0);

    // 3. Authorized supergroup (canPinMessages: true): MessageItem ··· menu unpin & pin both work (PinnedBar omits accidental unpin)
    fireEvent.click(screen.getByTestId("session-item--1009203"));
    await screen.findByText("Second post");
    const authBar = await screen.findByTestId("pinned-bar");
    expect(within(authBar).queryByTestId("pinned-bar-unpin")).toBeNull();
    fireEvent.click(screen.getByTestId("msg-more-btn-557"));
    fireEvent.click(await screen.findByTestId("msg-action-pin-557"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.pin", {
        sessionID: "-1009203",
        messageID: "557",
        unpin: true,
      });
    });

    fireEvent.click(screen.getByTestId("msg-more-btn-558"));
    fireEvent.click(await screen.findByTestId("msg-action-pin-558"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.pin", {
        sessionID: "-1009203",
        messageID: "558",
      });
    });
  });
});
