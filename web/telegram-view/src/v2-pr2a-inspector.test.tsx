import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { SUBNAV_SWAP_KV_KEY } from "./hooks/useInspectorLayout";
import type {
  BoostsStatusResponse,
  Channel,
  CommonGroupsResponse,
  Contact,
  GroupMembersResponse,
  Message,
  MessageContextResponse,
  OnlineCountResponse,
  PeerPresenceResponse,
  PeerProfile,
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

interface MockKVStore {
  data: Map<string, string>;
  get: ReturnType<typeof vi.fn>;
  set: ReturnType<typeof vi.fn>;
  delete: ReturnType<typeof vi.fn>;
  ops: string[];
}

function createMockKV(initial?: Record<string, string>): MockKVStore {
  const data = new Map<string, string>(Object.entries(initial ?? {}));
  const ops: string[] = [];

  const get = vi.fn(async (key?: string) => {
    if (!key) return { items: [] };
    ops.push(`kv.get:${key}`);
    if (!data.has(key)) {
      throw Object.assign(new Error("Key not found"), { status: 404, code: "common.not_found" });
    }
    return { key, value: data.get(key)!, revision: 1 };
  });

  const set = vi.fn(async (key: string, value: string) => {
    ops.push(`kv.set:${key}`);
    data.set(key, value);
    return { key, value, revision: 1 };
  });

  const del = vi.fn(async (key: string) => {
    ops.push(`kv.delete:${key}`);
    data.delete(key);
  });

  return { data, get, set, delete: del, ops };
}

interface PR2aEnvOptions {
  channel?: Channel;
  sessions: Session[];
  extraSessionsByID?: Record<string, Session>;
  messagesBySession?: Record<string, Message[]>;
  contacts?: Contact[];
  initialContext?: Partial<MorningViewContext>;
  initialKV?: Record<string, string>;
  windowWidth?: number;
  fromBackup?: boolean;
  peerProfileImpl?: (args: Record<string, unknown>) => Promise<PeerProfile>;
  peerPresenceImpl?: (args: Record<string, unknown>) => Promise<PeerPresenceResponse>;
  groupMembersImpl?: (args: Record<string, unknown>) => Promise<GroupMembersResponse>;
  commonGroupsImpl?: (args: Record<string, unknown>) => Promise<CommonGroupsResponse>;
  onlineCountImpl?: (args: Record<string, unknown>) => Promise<OnlineCountResponse>;
  boostsImpl?: (args: Record<string, unknown>) => Promise<BoostsStatusResponse>;
  pinnedMessagesImpl?: (args: Record<string, unknown>) => Promise<PinnedMessagesResponse>;
  messageContextImpl?: (args: Record<string, unknown>) => Promise<MessageContextResponse>;
}

function setupPR2aEnv(opts: PR2aEnvOptions) {
  const width = opts.windowWidth ?? 1280;
  Object.defineProperty(window, "innerWidth", {
    configurable: true,
    writable: true,
    value: width,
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

  const kv = createMockKV(opts.initialKV);
  const ops = kv.ops;

  const mutableSessions = [...opts.sessions];
  const extraSessions = { ...(opts.extraSessionsByID ?? {}) };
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
        return { data: { ...baseChannel, id: baseChannel.id || currentContext.channelID || "ch_tg" }, source };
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
    if (name === "folder.list") return { items: [] };
    if (name === "topic.list") return { items: [] };
    if (name === "session.mark_read") return { ok: true };
    if (name === "sync.conversation") return { fetchedMessages: 0, historyExhausted: true };
    if (name === "peer.profile") {
      if (opts.peerProfileImpl) return opts.peerProfileImpl(args ?? {});
      return {
        peerID: String(args?.peerID ?? ""),
        peerKind: "user",
        title: String(args?.peerID ?? ""),
        muted: false,
      };
    }
    if (name === "peer.presence") {
      if (opts.peerPresenceImpl) return opts.peerPresenceImpl(args ?? {});
      return { items: {} };
    }
    if (name === "group.members") {
      if (opts.groupMembersImpl) return opts.groupMembersImpl(args ?? {});
      return { members: [], totalCount: 0, hasMore: false };
    }
    if (name === "peer.common_groups") {
      if (opts.commonGroupsImpl) return opts.commonGroupsImpl(args ?? {});
      return { groups: [], hasMore: false };
    }
    if (name === "peer.online_count") {
      if (opts.onlineCountImpl) return opts.onlineCountImpl(args ?? {});
      return { onlineCount: 0 };
    }
    if (name === "peer.boosts") {
      if (opts.boostsImpl) return opts.boostsImpl(args ?? {});
      return { level: 0, currentLevelBoosts: 0, boosts: 0, nextLevelBoosts: 0 };
    }
    if (name === "message.pinned") {
      if (opts.pinnedMessagesImpl) return opts.pinnedMessagesImpl(args ?? {});
      return { items: [], totalCount: 0 };
    }
    if (name === "message.context") {
      if (opts.messageContextImpl) return opts.messageContextImpl(args ?? {});
      return { items: [], targetFound: false, hasOlder: false, hasNewer: false, source: "local" };
    }
    if (name === "session.open") {
      const peerID = String(args?.peerID ?? "");
      const created: Session = {
        id: peerID,
        name: "Opened DM",
        content: "",
        payload: { telegram: { chatType: "private", canPost: true, membership: "joined" } },
      };
      extraSessions[peerID] = created;
      return created;
    }
    return {};
  });

  const setHeader = vi.fn(async () => undefined);
  const setSubnavOpen = vi.fn(async (open: boolean) => {
    ops.push(`setSubnavOpen:${String(open)}`);
    currentContext = {
      ...currentContext,
      subnav: { docked: currentContext.subnav?.docked ?? true, open },
    };
    contextListeners.forEach((fn) => fn(currentContext));
  });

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

  const toast = {
    show: vi.fn(async () => undefined),
    info: vi.fn(async () => undefined),
    success: vi.fn(async () => undefined),
    error: vi.fn(async () => undefined),
  };

  const client = {
    available: true,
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
      get: kv.get,
      set: kv.set,
      delete: kv.delete,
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
      setHeader,
      onAction(fn: (ev: MorningViewActionEvent) => void) {
        actionListeners.add(fn);
        return () => actionListeners.delete(fn);
      },
      setRoute,
      setSubnavOpen,
      openPage: vi.fn(async () => undefined),
      copyText: vi.fn(async () => undefined),
      toast: toast.show,
      onDraftInsert: vi.fn(() => () => {}),
    },
    toast,
  } as unknown as MorningClient;

  Object.defineProperty(window, "morning", { configurable: true, writable: true, value: client });
  Object.defineProperty(window, "morningKit", {
    configurable: true,
    writable: true,
    value: { client, elements: [], has: () => true },
  });

  return {
    apiGet,
    call,
    kv,
    ops,
    setHeader,
    setSubnavOpen,
    setRoute,
    toast,
    updateContext: (patch: Partial<MorningViewContext>) => {
      act(() => {
        currentContext = { ...currentContext, ...patch };
        contextListeners.forEach((fn) => fn(currentContext));
      });
    },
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
  };
}

function renderApp() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return render(<App queryClient={qc} />);
}

const sampleGroupSession: Session = {
  id: "-100420001",
  name: "Atlas Engineering",
  avatarURL: "media://file_group_atlas",
  content: "Release checklist ready",
  payload: {
    telegram: {
      chatType: "supergroup",
      username: "atlas_eng",
      usernames: ["atlas_eng", "atlas_hq"],
      memberCount: 42,
      canPost: true,
      membership: "joined",
    },
  },
};

const sampleDMSession: Session = {
  id: "20001",
  name: "Lin Yuan",
  contactID: "20001",
  avatarURL: "media://file_user_lin",
  content: "See you at 3pm",
  payload: {
    telegram: {
      chatType: "private",
      username: "linyuan",
      canPost: true,
      membership: "joined",
    },
  },
};

const sampleMessages: Message[] = [
  {
    id: "501",
    sessionID: sampleGroupSession.id,
    senderID: "20001",
    senderName: "Lin Yuan",
    time: "2026-12-27T08:00:00Z",
    type: "text",
    content: "Latest message in main window",
    payload: {
      telegram: {
        senderUsername: "linyuan",
        senderAvatarURL: "media://file_user_lin",
      },
    },
  },
];

describe("Channel View v2 PR #2a: Inspector L1/L2, Members, Presence, Common Groups, Boosts, Pinned Bar & 1280px Guard", () => {
  afterEach(() => {
    Reflect.deleteProperty(window, "morning");
    Reflect.deleteProperty(window, "morningKit");
    vi.restoreAllMocks();
  });

  it("1. 1280px (containerWidth = 1050) opening Inspector writes morning.kv tg.ui.subnavSwap BEFORE setSubnavOpen(false), and closing restores setSubnavOpen(true) & deletes key", async () => {
    const env = setupPR2aEnv({
      windowWidth: 1050,
      sessions: [sampleGroupSession, sampleDMSession],
      messagesBySession: { [sampleGroupSession.id]: sampleMessages },
      initialContext: {
        sessionID: sampleGroupSession.id,
        subnav: { docked: true, open: true },
      },
    });

    renderApp();

    // Header always passes subnav: true and uses allowed panel-right icon
    await waitFor(() => {
      expect(env.setHeader).toHaveBeenCalledWith(
        expect.objectContaining({
          title: "Atlas Engineering",
          subnav: true,
          actions: expect.arrayContaining([
            expect.objectContaining({ id: "info", icon: "panel-right" }),
          ]),
        }),
      );
    });

    const workspace = screen.getByTestId("telegram-workspace");
    expect(workspace).toHaveAttribute("data-viewport-tier", "laptop");

    // Open Inspector
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    expect(inspector).toHaveAttribute("data-inspector-panel", "true");
    expect(inspector).toHaveAttribute("data-layout-mode", "docked");

    // FIRST kv.set(tg.ui.subnavSwap, '{"previousOpen":true}'), THEN setSubnavOpen(false)
    await waitFor(() => {
      expect(env.kv.set).toHaveBeenCalledWith(
        SUBNAV_SWAP_KV_KEY,
        JSON.stringify({ previousOpen: true }),
      );
      expect(env.setSubnavOpen).toHaveBeenCalledWith(false);
    });
    const setIdx = env.ops.indexOf(`kv.set:${SUBNAV_SWAP_KV_KEY}`);
    const collapseIdx = env.ops.indexOf("setSubnavOpen:false");
    expect(setIdx).toBeGreaterThanOrEqual(0);
    expect(collapseIdx).toBeGreaterThan(setIdx);
    expect(env.kv.data.get(SUBNAV_SWAP_KV_KEY)).toBe(JSON.stringify({ previousOpen: true }));

    // Close Inspector -> restores setSubnavOpen(true) and deletes tg.ui.subnavSwap
    fireEvent.click(within(inspector).getByTestId("inspector-close-btn"));
    await waitFor(() => {
      expect(screen.queryByTestId("detail-drawer")).toBeNull();
      expect(env.setSubnavOpen).toHaveBeenCalledWith(true);
      expect(env.kv.delete).toHaveBeenCalledWith(SUBNAV_SWAP_KV_KEY);
    });
    expect(env.kv.data.has(SUBNAV_SWAP_KV_KEY)).toBe(false);
  });

  it("2. Initial mount self-heal restores setSubnavOpen(true) and deletes lingering tg.ui.subnavSwap across reload", async () => {
    const env = setupPR2aEnv({
      windowWidth: 1050,
      sessions: [sampleGroupSession],
      messagesBySession: { [sampleGroupSession.id]: sampleMessages },
      initialContext: {
        sessionID: sampleGroupSession.id,
        subnav: { docked: true, open: false },
      },
      initialKV: {
        [SUBNAV_SWAP_KV_KEY]: JSON.stringify({ previousOpen: true }),
      },
    });

    renderApp();

    await waitFor(() => {
      expect(env.kv.get).toHaveBeenCalledWith(SUBNAV_SWAP_KV_KEY);
      expect(env.setSubnavOpen).toHaveBeenCalledWith(true);
      expect(env.kv.delete).toHaveBeenCalledWith(SUBNAV_SWAP_KV_KEY);
    });
    expect(env.kv.data.has(SUBNAV_SWAP_KV_KEY)).toBe(false);
    expect(screen.queryByTestId("detail-drawer")).toBeNull();
  });

  it("3. Opening Inspector when context.subnav.open === false does NOT write tg.ui.subnavSwap and closing does NOT call setSubnavOpen(true)", async () => {
    const env = setupPR2aEnv({
      windowWidth: 1050,
      sessions: [sampleGroupSession],
      messagesBySession: { [sampleGroupSession.id]: sampleMessages },
      initialContext: {
        sessionID: sampleGroupSession.id,
        subnav: { docked: true, open: false },
      },
    });

    renderApp();
    expect(await screen.findByText("Latest message in main window")).toBeInTheDocument();

    // Open Inspector while subnav is already collapsed
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    expect(inspector).toHaveAttribute("data-layout-mode", "docked");

    // Must not write tg.ui.subnavSwap or toggle subnav
    expect(env.kv.set).not.toHaveBeenCalled();
    expect(env.setSubnavOpen).not.toHaveBeenCalled();

    // Close Inspector -> must NOT restore subnav
    fireEvent.click(within(inspector).getByTestId("inspector-close-btn"));
    await waitFor(() => {
      expect(screen.queryByTestId("detail-drawer")).toBeNull();
    });
    expect(env.setSubnavOpen).not.toHaveBeenCalledWith(true);
    expect(env.kv.set).not.toHaveBeenCalled();
  });

  it("4. Manual context.subnav.open false -> true while Inspector is open clears tg.ui.subnavSwap and switches to custom non-modal float mode; compact (<920px) floats directly", async () => {
    const env = setupPR2aEnv({
      windowWidth: 1050,
      sessions: [sampleGroupSession],
      messagesBySession: { [sampleGroupSession.id]: sampleMessages },
      initialContext: {
        sessionID: sampleGroupSession.id,
        subnav: { docked: true, open: true },
      },
    });

    renderApp();
    expect(await screen.findByText("Latest message in main window")).toBeInTheDocument();

    // Open Inspector at 1050px -> swaps out subnav & docks
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    await waitFor(() => {
      expect(env.setSubnavOpen).toHaveBeenCalledWith(false);
    });
    expect(inspector).toHaveAttribute("data-layout-mode", "docked");

    // User manually clicks host subnav toggle (false -> true) while Inspector is open
    env.updateContext({ subnav: { docked: true, open: true } });

    await waitFor(() => {
      expect(env.kv.delete).toHaveBeenCalledWith(SUBNAV_SWAP_KV_KEY);
      expect(screen.getByTestId("detail-drawer")).toHaveAttribute("data-layout-mode", "float");
    });
    expect(env.kv.data.has(SUBNAV_SWAP_KV_KEY)).toBe(false);

    // Closing now should NOT redundantly call setSubnavOpen(true)
    const openCallsBeforeClose = env.setSubnavOpen.mock.calls.filter(([v]) => v === true).length;
    fireEvent.click(within(screen.getByTestId("detail-drawer")).getByTestId("inspector-close-btn"));
    await waitFor(() => {
      expect(screen.queryByTestId("detail-drawer")).toBeNull();
    });
    const openCallsAfterClose = env.setSubnavOpen.mock.calls.filter(([v]) => v === true).length;
    expect(openCallsAfterClose).toBe(openCallsBeforeClose);

    // Compact tier (< 920px): Inspector opens directly as non-modal right float
    Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: 800 });
    act(() => {
      window.dispatchEvent(new Event("resize"));
    });
    await waitFor(() => {
      expect(screen.getByTestId("telegram-workspace")).toHaveAttribute("data-viewport-tier", "compact");
    });
    env.emitAction({ kind: "action", id: "info" });
    const floatInspector = await screen.findByTestId("detail-drawer");
    expect(floatInspector).toHaveAttribute("data-layout-mode", "float");
  });

  it("5. Multi-Pinned Bar renders 1/N, cycles pins, jumps via message.context for unloaded targets, respects subsessionID, and hides when empty", async () => {
    const pinnedItems = [
      {
        messageID: "101",
        senderName: "Lin Yuan",
        senderUsername: "linyuan",
        snippet: "First pinned deployment freeze",
      },
      {
        messageID: "202",
        senderName: "Mara",
        mediaType: "photo",
        snippet: "Architecture diagram v2",
      },
      {
        messageID: "303",
        senderName: "Chen",
        snippet: "Rollback runbook link",
      },
    ];

    const env = setupPR2aEnv({
      windowWidth: 1400,
      sessions: [sampleGroupSession],
      messagesBySession: { [sampleGroupSession.id]: sampleMessages },
      initialContext: {
        sessionID: sampleGroupSession.id,
        params: { subsessionID: "topic:42" },
      },
      pinnedMessagesImpl: async (args) => {
        if (args.subsessionID === "topic:42") {
          return { items: pinnedItems, totalCount: 3 };
        }
        return { items: [], totalCount: 0 };
      },
      messageContextImpl: async (args) => ({
        items: [
          {
            id: String(args.messageID),
            sessionID: sampleGroupSession.id,
            subsessionID: "topic:42",
            senderID: "20002",
            senderName: "Mara",
            time: "2026-12-26T10:00:00Z",
            type: "text",
            content: "Architecture diagram v2 full text",
          },
        ],
        targetFound: true,
        hasOlder: true,
        hasNewer: true,
        oldestID: String(args.messageID),
        newestID: String(args.messageID),
        source: "remote_context",
      }),
    });

    const firstRender = renderApp();

    // Verify subsessionID forwarded to message.pinned
    const bar = await screen.findByTestId("pinned-bar");
    expect(env.call).toHaveBeenCalledWith(
      "message.pinned",
      expect.objectContaining({ sessionID: sampleGroupSession.id, subsessionID: "topic:42" }),
    );
    expect(within(bar).getByTestId("pinned-bar-counter")).toHaveTextContent("置顶 1/3");
    expect(within(bar).getByTestId("pinned-bar-snippet")).toHaveTextContent("First pinned deployment freeze");
    expect(within(bar).getByTestId("pinned-bar-ticks").querySelectorAll("i")).toHaveLength(3);

    // Click body -> jumps to 1/3 and cycles to 2/3
    fireEvent.click(within(bar).getByTestId("pinned-bar-jump"));
    expect(within(bar).getByTestId("pinned-bar-counter")).toHaveTextContent("置顶 2/3");
    expect(within(bar).getByTestId("pinned-bar-snippet")).toHaveTextContent("[图片] Architecture diagram v2");

    // Click jump on unloaded message 202 -> calls message.context & enters unified around mode, advancing to 3/3
    fireEvent.click(within(bar).getByTestId("pinned-bar-jump"));
    const stream = await screen.findByTestId("message-scroll-view");
    expect(await within(stream).findByText("Architecture diagram v2 full text")).toBeInTheDocument();
    expect(stream).toHaveAttribute("data-anchor-mode", "around");
    expect(env.call).toHaveBeenCalledWith("message.context", {
      sessionID: sampleGroupSession.id,
      subsessionID: "topic:42",
      messageID: "202",
      direction: "around",
      limit: 40,
    });
    expect(within(bar).getByTestId("pinned-bar-counter")).toHaveTextContent("置顶 3/3");

    // Click jump once more -> wraps back around to 1/3
    fireEvent.click(within(bar).getByTestId("pinned-bar-jump"));
    expect(within(bar).getByTestId("pinned-bar-counter")).toHaveTextContent("置顶 1/3");

    firstRender.unmount();

    // Empty pinned list -> hides completely
    setupPR2aEnv({
      windowWidth: 1400,
      sessions: [sampleGroupSession],
      messagesBySession: { [sampleGroupSession.id]: sampleMessages },
      initialContext: { sessionID: sampleGroupSession.id },
      pinnedMessagesImpl: async () => ({ items: [], totalCount: 0 }),
    });
    renderApp();
    expect(await screen.findByText("Latest message in main window")).toBeInTheDocument();
    expect(screen.queryByTestId("pinned-bar")).toBeNull();
  });

  it("6. Group Inspector renders memberCount + onlineCount + Boosts, filters/searches/paginates members, drills into member showing Common Groups, returns via back button, and L1 popover drills into L2", async () => {
    const discussionSession: Session = {
      id: "-100999001",
      name: "Atlas Discussion",
      content: "Thread",
      payload: { telegram: { chatType: "supergroup", username: "atlas_chat", canPost: true } },
    };
    const commonGroupSession: Session = {
      id: "-100888002",
      name: "Infra Guild",
      content: "Ops",
      payload: { telegram: { chatType: "supergroup", username: "infra_guild", canPost: true } },
    };

    const env = setupPR2aEnv({
      windowWidth: 1440,
      sessions: [sampleGroupSession, sampleDMSession, discussionSession, commonGroupSession],
      messagesBySession: {
        [sampleGroupSession.id]: sampleMessages,
        [commonGroupSession.id]: [],
        [discussionSession.id]: [],
      },
      initialContext: { sessionID: sampleGroupSession.id },
      peerProfileImpl: async (args) => {
        if (args.peerID === sampleGroupSession.id) {
          return {
            peerID: sampleGroupSession.id,
            peerKind: "supergroup",
            title: "Atlas Engineering",
            username: "atlas_eng",
            usernames: ["atlas_eng", "atlas_hq"],
            avatarURL: "media://file_group_atlas",
            bio: "Core systems engineering chat",
            muted: true,
            memberCount: 42,
            onlineCount: 5,
            canViewMembers: true,
            inviteLink: "https://t.me/+AtlasSecret123",
            linkedDiscussionSessionID: discussionSession.id,
            linkedDiscussionTitle: "Atlas Discussion",
            linkedDiscussionUsername: "atlas_chat",
            boostLevel: 3,
          };
        }
        return {
          peerID: "20001",
          peerKind: "user",
          title: "Lin Yuan",
          username: "linyuan",
          usernames: ["linyuan", "lin_frag"],
          avatarURL: "media://file_user_lin",
          bio: "Distributed systems & coffee",
          phone: "+1 415 555 0199",
          isContact: true,
          muted: false,
          commonChatsCount: 2,
          presence: { kind: "online" },
        };
      },
      onlineCountImpl: async () => ({ onlineCount: 7, cachedAt: "2026-12-27T08:00:00Z" }),
      boostsImpl: async () => ({
        level: 3,
        currentLevelBoosts: 20,
        boosts: 24,
        nextLevelBoosts: 30,
      }),
      groupMembersImpl: async (args) => {
        const filter = args.filter ?? "recent";
        const offset = Number(args.offset ?? 0);
        if (filter === "admins") {
          return {
            members: [
              {
                userID: "20001",
                name: "Lin Yuan",
                username: "linyuan",
                avatarURL: "media://file_user_lin",
                role: "owner",
                customTitle: "Lead",
                presence: { kind: "online" },
              },
            ],
            totalCount: 1,
            hasMore: false,
          };
        }
        if (filter === "bots") {
          return {
            members: [
              {
                userID: "90001",
                name: "Deploy Bot",
                username: "deploy_bot",
                role: "member",
                isBot: true,
              },
            ],
            totalCount: 1,
            hasMore: false,
          };
        }
        if (filter === "search") {
          return {
            members: [
              {
                userID: "20003",
                name: "Search Hit Mara",
                username: "mara_dev",
                role: "admin",
              },
            ],
            totalCount: 1,
            hasMore: false,
          };
        }
        if (offset === 0) {
          return {
            members: [
              {
                userID: "20001",
                name: "Lin Yuan",
                username: "linyuan",
                avatarURL: "media://file_user_lin",
                role: "owner",
                customTitle: "Lead",
                presence: { kind: "online" },
              },
            ],
            totalCount: 2,
            hasMore: true,
            nextOffset: 1,
          };
        }
        return {
          members: [
            {
              userID: "20002",
              name: "Page Two Member",
              username: "page_two",
              role: "member",
              presence: { kind: "recently" },
            },
          ],
          totalCount: 2,
          hasMore: false,
        };
      },
      commonGroupsImpl: async (args) => {
        if (!args.maxID) {
          return {
            groups: [
              {
                sessionID: commonGroupSession.id,
                chatType: "supergroup",
                title: "Infra Guild",
                username: "infra_guild",
                memberCount: 18,
              },
            ],
            hasMore: true,
            nextMaxID: 777,
          };
        }
        return {
          groups: [
            {
              sessionID: "-100888003",
              chatType: "group",
              title: "Coffee Club",
              memberCount: 9,
            },
          ],
          hasMore: false,
        };
      },
    });

    renderApp();
    expect(await screen.findByText("Latest message in main window")).toBeInTheDocument();

    // Open Group Inspector
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    expect(inspector).toHaveAttribute("data-layout-mode", "docked");

    // Verify memberCount + onlineCount hydrated from peer.profile + peer.online_count
    await waitFor(() => {
      expect(within(inspector).getByTestId("inspector-hero-subtitle")).toHaveTextContent(
        "42 位成员 · 7 人在线",
      );
    });
    expect(within(inspector).getByTestId("inspector-status-badges")).toHaveTextContent("已静音");

    // Verify Boosts card (level 3, 24 / 30)
    const boostsCard = await within(inspector).findByTestId("inspector-boosts-card");
    expect(boostsCard).toHaveTextContent("等级 3");
    expect(boostsCard).toHaveTextContent("24 / 30");

    // Verify raw media:// avatar ref on hero & member
    const heroAvatar = within(inspector).getByTestId("inspector-hero").querySelector("mk-avatar");
    expect(heroAvatar?.getAttribute("src")).toBe("media://file_group_atlas");

    // Verify Members pagination (page 1 -> load more -> page 2)
    expect(await within(inspector).findByTestId("inspector-member-20001")).toHaveTextContent("群主");
    expect(within(inspector).getByTestId("inspector-member-20001")).toHaveTextContent("Lead");
    expect(within(inspector).getByTestId("inspector-member-online-20001")).toBeInTheDocument();

    fireEvent.click(within(inspector).getByTestId("inspector-members-load-more"));
    expect(await within(inspector).findByTestId("inspector-member-20002")).toHaveTextContent("Page Two Member");

    // Verify Member filter chips: 管理员 & 机器人
    fireEvent.click(within(inspector).getByTestId("inspector-member-filter-admins"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith(
        "group.members",
        expect.objectContaining({ sessionID: sampleGroupSession.id, filter: "admins" }),
      );
    });
    fireEvent.click(within(inspector).getByTestId("inspector-member-filter-bots"));
    expect(await within(inspector).findByTestId("inspector-member-90001")).toHaveTextContent("Deploy Bot");

    // Verify inline member search (filter: "search")
    fireEvent.change(within(inspector).getByTestId("inspector-members-search"), {
      target: { value: "mara" },
    });
    expect(await within(inspector).findByTestId("inspector-member-20003")).toHaveTextContent("Search Hit Mara");
    expect(env.call).toHaveBeenCalledWith(
      "group.members",
      expect.objectContaining({ sessionID: sampleGroupSession.id, filter: "search", query: "mara" }),
    );

    // Clear search back to recent, click member 20001 to drill into member profile
    fireEvent.click(within(inspector).getByTestId("inspector-member-filter-recent"));
    fireEvent.click(await within(inspector).findByTestId("inspector-member-20001"));

    // Member Inspector shows pure-icon back button (no visible text, no header refresh button), bio, phone, presence, and Common Groups with pagination
    const backBtn = await within(inspector).findByTestId("inspector-back-btn");
    expect(backBtn).toHaveAttribute("aria-label", "返回");
    expect(within(inspector).queryByTestId("inspector-refresh-btn")).toBeNull();
    expect(await within(inspector).findByText("Distributed systems & coffee")).toBeInTheDocument();
    expect(within(inspector).getByTestId("inspector-phone-btn")).toHaveTextContent("+1 415 555 0199");

    const commonRow1 = await within(inspector).findByTestId(`inspector-common-group-${commonGroupSession.id}`);
    expect(commonRow1).toHaveTextContent("Infra Guild");
    fireEvent.click(within(inspector).getByTestId("inspector-common-groups-load-more"));
    expect(await within(inspector).findByTestId("inspector-common-group--100888003")).toHaveTextContent("Coffee Club");
    expect(env.call).toHaveBeenCalledWith(
      "peer.common_groups",
      expect.objectContaining({ userID: "20001", maxID: 777 }),
    );

    // Click "←" back icon -> restores Group Inspector
    fireEvent.click(backBtn);
    expect(await within(inspector).findByText("Core systems engineering chat")).toBeInTheDocument();
    expect(within(inspector).queryByTestId("inspector-back-btn")).toBeNull();

    // Close Inspector, then open L1 Namecard from message sender and click "查看完整资料" to drill into L2
    fireEvent.click(within(inspector).getByTestId("inspector-close-btn"));
    fireEvent.click(await screen.findByTestId("sender-name-btn-501"));
    const popover = await screen.findByTestId("user-profile-popover");
    expect(within(popover).getByTestId("user-profile-presence")).toHaveTextContent("在线");
    expect(within(popover).getByTestId("user-profile-bio")).toHaveTextContent("Distributed systems & coffee");
    fireEvent.click(within(popover).getByTestId("user-profile-inspect-btn"));

    const drilledInspector = await screen.findByTestId("detail-drawer");
    expect(await within(drilledInspector).findByTestId("inspector-back-btn")).toBeInTheDocument();
    expect(await within(drilledInspector).findByTestId(`inspector-common-group-${commonGroupSession.id}`)).toBeInTheDocument();

    // Clicking Common Group switches directly to that session
    fireEvent.click(within(drilledInspector).getByTestId(`inspector-common-group-${commonGroupSession.id}`));
    await waitFor(() => {
      expect(env.setRoute).toHaveBeenCalledWith(
        expect.objectContaining({ sessionID: commonGroupSession.id }),
        expect.anything(),
      );
    });
  });

  it("7. telegram.session_state.updated selectively invalidates pinned-messages & peer-profile; peer.presence polling updates live online dots and stays disabled for Bot", async () => {
    let pinVersion = 1;
    let bioVersion = 1;

    const contactBob: Contact = {
      id: "20001",
      displayName: "Lin Yuan",
      avatarURL: "media://file_user_lin",
      payload: { telegram: { username: "linyuan" } },
    };

    const env = setupPR2aEnv({
      windowWidth: 1440,
      sessions: [sampleGroupSession, sampleDMSession],
      messagesBySession: { [sampleGroupSession.id]: sampleMessages },
      contacts: [contactBob],
      initialContext: { sessionID: sampleGroupSession.id },
      pinnedMessagesImpl: async () => ({
        items: [
          {
            messageID: pinVersion === 1 ? "101" : "102",
            senderName: "Lin Yuan",
            snippet: pinVersion === 1 ? "Pinned V1" : "Pinned V2 updated",
          },
        ],
        totalCount: 1,
      }),
      peerProfileImpl: async () => ({
        peerID: sampleGroupSession.id,
        peerKind: "supergroup",
        title: "Atlas Engineering",
        bio: bioVersion === 1 ? "Bio V1" : "Bio V2 refreshed",
        muted: false,
        memberCount: 42,
        onlineCount: bioVersion === 1 ? 3 : 9,
      }),
      onlineCountImpl: async () => ({ onlineCount: bioVersion === 1 ? 3 : 9 }),
      peerPresenceImpl: async () => ({
        items: {
          "20001": { kind: "online" },
        },
      }),
    });

    const userRender = renderApp();

    // Initial PinnedBar & live presence dot on DM session in SessionSidebar
    expect(await screen.findByTestId("pinned-bar-snippet")).toHaveTextContent("Pinned V1");
    expect(await screen.findByTestId("session-online-dot-20001")).toBeInTheDocument();

    // Open Inspector to mount peer-profile query
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    expect(await within(inspector).findByText("Bio V1")).toBeInTheDocument();

    // Emit telegram.session_state.updated with changed: ["pin"] -> invalidates pinned-messages
    pinVersion = 2;
    env.emitEvent({
      type: "telegram.session_state.updated",
      data: {
        channelID: "user:987654321",
        sessionID: sampleGroupSession.id,
        changed: ["pin"],
      },
    });
    await waitFor(() => {
      expect(screen.getByTestId("pinned-bar-snippet")).toHaveTextContent("Pinned V2 updated");
    });

    // Emit telegram.session_state.updated with changed: ["profile"] -> invalidates peer-profile & online-count
    bioVersion = 2;
    env.emitEvent({
      type: "telegram.session_state.updated",
      data: {
        channelID: "user:987654321",
        sessionID: sampleGroupSession.id,
        peerID: sampleGroupSession.id,
        changed: ["profile"],
      },
    });
    await waitFor(() => {
      expect(within(inspector).getByText("Bio V2 refreshed")).toBeInTheDocument();
      expect(within(inspector).getByTestId("inspector-hero-subtitle")).toHaveTextContent("9 人在线");
    });

    // Switch to Contacts (通讯录) tab -> shows online dot & online count badge for contact 20001
    fireEvent.click(within(screen.getByTestId("user-mode-tabs")).getByRole("tab", { name: "通讯录" }));
    expect(await screen.findByTestId("directory-online-dot-20001")).toBeInTheDocument();
    expect(screen.getByTestId("directory-online-count")).toHaveTextContent("1 人在线");

    userRender.unmount();

    // Bot mode: ZERO peer.presence calls
    const botEnv = setupPR2aEnv({
      windowWidth: 1440,
      channel: {
        ...channelBotFixture,
        payload: {
          telegram: {
            ...channelBotFixture.payload!.telegram!,
            connectionState: "connected",
          },
        },
      },
      sessions: [sampleDMSession],
      messagesBySession: { [sampleDMSession.id]: [] },
      initialContext: { sessionID: sampleDMSession.id },
    });

    renderApp();
    expect(await screen.findByTestId(`session-item-${sampleDMSession.id}`)).toBeInTheDocument();
    expect(botEnv.call).not.toHaveBeenCalledWith("peer.presence", expect.anything());
  });

  it("8. Inspector shows honest hidden-members notice when group.members returns hidden: true, and renders Bot peer capabilities card", async () => {
    const botPeerSession: Session = {
      id: "88001",
      name: "Release Helper",
      content: "/deploy",
      payload: { telegram: { chatType: "bot", username: "release_bot", canPost: true } },
    };

    const env = setupPR2aEnv({
      windowWidth: 1440,
      sessions: [sampleGroupSession, botPeerSession],
      messagesBySession: {
        [sampleGroupSession.id]: sampleMessages,
        [botPeerSession.id]: [],
      },
      initialContext: { sessionID: sampleGroupSession.id },
      peerProfileImpl: async (args) => {
        if (args.peerID === botPeerSession.id) {
          return {
            peerID: botPeerSession.id,
            peerKind: "bot",
            title: "Release Helper",
            username: "release_bot",
            bio: "Automates release checklists",
            muted: false,
            botInfo: {
              privacyMode: "commands_only",
              canJoinGroups: true,
              commands: [
                { command: "deploy", description: "Trigger staging deploy" },
                { command: "status", description: "Check rollout health" },
              ],
            },
          };
        }
        return {
          peerID: sampleGroupSession.id,
          peerKind: "supergroup",
          title: "Atlas Engineering",
          muted: false,
          memberCount: 120,
          canViewMembers: true,
        };
      },
      groupMembersImpl: async () => ({
        members: [],
        totalCount: 120,
        hasMore: false,
        hidden: true,
      }),
    });

    renderApp();
    expect(await screen.findByText("Latest message in main window")).toBeInTheDocument();

    // Open Group Inspector -> shows "成员列表已隐藏"
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    expect(await within(inspector).findByTestId("inspector-members-hidden")).toHaveTextContent(
      "成员列表已隐藏",
    );

    // Switch to Bot peer session -> Inspector shows Bot capabilities card (privacy mode, canJoinGroups, commands)
    fireEvent.click(screen.getByTestId(`session-item-${botPeerSession.id}`));
    const botCard = await screen.findByTestId("inspector-bot-info-card");
    expect(botCard).toHaveTextContent("仅响应命令");
    expect(botCard).toHaveTextContent("允许被拉入群组");
    expect(botCard).toHaveTextContent("/deploy");
    expect(botCard).toHaveTextContent("Trigger staging deploy");
  });

  it("9. M2 regression: kv.set rejection at 1050px with subnav.open=true never calls setSubnavOpen and falls back to float mode", async () => {
    const env = setupPR2aEnv({
      windowWidth: 1050,
      sessions: [sampleGroupSession],
      messagesBySession: { [sampleGroupSession.id]: sampleMessages },
      initialContext: {
        sessionID: sampleGroupSession.id,
        subnav: { docked: true, open: true },
      },
    });

    env.kv.set.mockRejectedValueOnce(new Error("KV quota unavailable"));

    renderApp();
    expect(await screen.findByText("Latest message in main window")).toBeInTheDocument();

    // Open Inspector -> kv.set fails -> MUST NOT collapse subnav, switches to non-modal float mode
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    await waitFor(() => {
      expect(env.kv.set).toHaveBeenCalledWith(
        SUBNAV_SWAP_KV_KEY,
        JSON.stringify({ previousOpen: true }),
      );
      expect(inspector).toHaveAttribute("data-layout-mode", "float");
    });
    expect(env.setSubnavOpen).not.toHaveBeenCalled();

    // Close Inspector -> setSubnavOpen still never called (0 calls total)
    fireEvent.click(within(inspector).getByTestId("inspector-close-btn"));
    await waitFor(() => {
      expect(screen.queryByTestId("detail-drawer")).toBeNull();
    });
    expect(env.setSubnavOpen).toHaveBeenCalledTimes(0);
  });

  it("10. M6 regression: presence polling chunks >200 deduplicated IDs into <=200 batches so page-3 members (41101..41149) all get presence updates", async () => {
    const dmSessions: Session[] = Array.from({ length: 99 }, (_, idx) => {
      const uid = String(30001 + idx);
      return {
        id: uid,
        contactID: uid,
        name: `DM User ${idx + 1}`,
        content: "hi",
        payload: { telegram: { chatType: "private", canPost: true, membership: "joined" } },
      };
    });

    const requestedBatches: string[][] = [];

    const env = setupPR2aEnv({
      windowWidth: 1440,
      sessions: [...dmSessions, sampleGroupSession],
      messagesBySession: { [sampleGroupSession.id]: sampleMessages },
      initialContext: {
        sessionID: sampleGroupSession.id,
        subnav: { docked: true, open: false },
      },
      peerProfileImpl: async () => ({
        peerID: sampleGroupSession.id,
        peerKind: "supergroup",
        title: "Atlas Engineering",
        muted: false,
        memberCount: 150,
        canViewMembers: true,
      }),
      groupMembersImpl: async (args) => {
        const offset = Number(args.offset ?? 0);
        const pageMembers = Array.from({ length: 50 }, (_, i) => {
          const uid = String(41000 + offset + i);
          return {
            userID: uid,
            name: `Member ${uid}`,
            role: "member" as const,
          };
        });
        const nextOffset = offset + 50;
        return {
          members: pageMembers,
          totalCount: 150,
          hasMore: nextOffset < 150,
          ...(nextOffset < 150 ? { nextOffset } : {}),
        };
      },
      peerPresenceImpl: async (args) => {
        const ids = Array.isArray(args.userIDs) ? args.userIDs.map(String) : [];
        requestedBatches.push(ids);
        const items: Record<string, { kind: "online" }> = {};
        for (const id of ids) {
          if (id === "41149" || id === "41101") {
            items[id] = { kind: "online" };
          }
        }
        return { items };
      },
    });

    renderApp();
    expect(await screen.findByText("Latest message in main window")).toBeInTheDocument();

    // Open Group Inspector and load 3 pages of 50 members (150 members + 99 DMs = 249 IDs)
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    expect(await within(inspector).findByTestId("inspector-member-41049")).toBeInTheDocument();

    fireEvent.click(within(inspector).getByTestId("inspector-members-load-more"));
    expect(await within(inspector).findByTestId("inspector-member-41099")).toBeInTheDocument();

    fireEvent.click(within(inspector).getByTestId("inspector-members-load-more"));
    expect(await within(inspector).findByTestId("inspector-member-41149")).toBeInTheDocument();

    // Wait for page-3 member 41149 & 41101 to receive live online dots from chunked peer.presence
    await waitFor(() => {
      expect(within(inspector).getByTestId("inspector-member-online-41101")).toBeInTheDocument();
      expect(within(inspector).getByTestId("inspector-member-online-41149")).toBeInTheDocument();
    });

    // Every batch must be <= 200 IDs, and ALL 41101..41149 page-3 members must have been requested
    expect(requestedBatches.length).toBeGreaterThan(0);
    for (const batch of requestedBatches) {
      expect(batch.length).toBeLessThanOrEqual(200);
    }
    const allRequested = new Set(requestedBatches.flat());
    for (let id = 41101; id <= 41149; id += 1) {
      expect(allRequested.has(String(id))).toBe(true);
    }
  });

  it("11. M8 regression: PinnedBar requests limit 50 to reach 21/21, and shows reachable/capped counter when backend caps items below totalCount", async () => {
    // (a) 21 pinned items returned with limit: 50 -> cycling reaches 21/21
    const all21 = Array.from({ length: 21 }, (_, idx) => ({
      messageID: String(1001 + idx),
      senderName: "Lin Yuan",
      snippet: `Pinned item #${idx + 1}`,
    }));

    const envA = setupPR2aEnv({
      windowWidth: 1440,
      sessions: [sampleGroupSession],
      messagesBySession: { [sampleGroupSession.id]: sampleMessages },
      initialContext: { sessionID: sampleGroupSession.id },
      pinnedMessagesImpl: async (args) => {
        const lim = typeof args.limit === "number" ? args.limit : 20;
        return {
          items: all21.slice(0, lim),
          totalCount: 21,
        };
      },
    });

    const renderA = renderApp();
    const barA = await screen.findByTestId("pinned-bar");
    expect(envA.call).toHaveBeenCalledWith(
      "message.pinned",
      expect.objectContaining({ sessionID: sampleGroupSession.id, limit: 50 }),
    );
    expect(within(barA).getByTestId("pinned-bar-counter")).toHaveTextContent("置顶 1/21");

    const jumpBtnA = within(barA).getByTestId("pinned-bar-jump");
    for (let i = 0; i < 20; i += 1) {
      fireEvent.click(jumpBtnA);
    }
    expect(within(barA).getByTestId("pinned-bar-counter")).toHaveTextContent("置顶 21/21");
    expect(within(barA).getByTestId("pinned-bar-snippet")).toHaveTextContent("Pinned item #21");

    renderA.unmount();

    // (b) Backend caps at 20 items while totalCount is 25 -> indicator reflects reachable 20 items
    const capped20 = all21.slice(0, 20);
    setupPR2aEnv({
      windowWidth: 1440,
      sessions: [sampleGroupSession],
      messagesBySession: { [sampleGroupSession.id]: sampleMessages },
      initialContext: { sessionID: sampleGroupSession.id },
      pinnedMessagesImpl: async () => ({
        items: capped20,
        totalCount: 25,
      }),
    });

    renderApp();
    const barB = await screen.findByTestId("pinned-bar");
    expect(within(barB).getByTestId("pinned-bar-counter")).toHaveTextContent("置顶 1/20 (共 25)");

    const jumpBtnB = within(barB).getByTestId("pinned-bar-jump");
    for (let i = 0; i < 19; i += 1) {
      fireEvent.click(jumpBtnB);
    }
    expect(within(barB).getByTestId("pinned-bar-counter")).toHaveTextContent("置顶 20/20 (共 25)");
    expect(within(barB).getByTestId("pinned-bar-counter")).not.toHaveTextContent("20/25");
  });

  it("12. M9 regression: live peer.online_count returning 0 overrides stale profile onlineCount 7", async () => {
    const env = setupPR2aEnv({
      windowWidth: 1440,
      sessions: [sampleGroupSession],
      messagesBySession: { [sampleGroupSession.id]: sampleMessages },
      initialContext: { sessionID: sampleGroupSession.id },
      peerProfileImpl: async () => ({
        peerID: sampleGroupSession.id,
        peerKind: "supergroup",
        title: "Atlas Engineering",
        muted: false,
        memberCount: 42,
        onlineCount: 7,
      }),
      onlineCountImpl: async () => ({
        onlineCount: 0,
        cachedAt: "2026-12-27T09:00:00Z",
      }),
    });

    renderApp();
    expect(await screen.findByText("Latest message in main window")).toBeInTheDocument();

    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.profile", expect.objectContaining({ peerID: sampleGroupSession.id }));
      expect(env.call).toHaveBeenCalledWith("peer.online_count", { sessionID: sampleGroupSession.id });
    });

    const subtitle = within(inspector).getByTestId("inspector-hero-subtitle");
    await waitFor(() => {
      expect(subtitle).toHaveTextContent("42 位成员");
      expect(subtitle).not.toHaveTextContent("7 人在线");
    });
  });
});
