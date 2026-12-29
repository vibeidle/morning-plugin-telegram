import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { SUBNAV_SWAP_KV_KEY } from "./hooks/useInspectorLayout";
import type {
  Channel,
  Contact,
  GroupMembersResponse,
  Message,
  PeerProfile,
  PinnedMessagesResponse,
  SearchChatResponse,
  Session,
  SharedCountsResponse,
  SharedMediaResponse,
} from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");
const channelBotFixture = loadContract<Channel>("channel_bot.json");

interface Wave1EnvOptions {
  channel?: Channel;
  sessions: Session[];
  sessionsByFolder?: Record<number, Session[]>;
  messagesBySession?: Record<string, Message[]>;
  contacts?: Contact[];
  initialContext?: Partial<MorningViewContext>;
  windowWidth?: number;
  peerProfileImpl?: (args: Record<string, unknown>) => Promise<PeerProfile>;
  groupMembersImpl?: (args: Record<string, unknown>) => Promise<GroupMembersResponse>;
  onlineCountImpl?: (args: Record<string, unknown>) => Promise<{ onlineCount: number }>;
  pinnedMessagesImpl?: (args: Record<string, unknown>) => Promise<PinnedMessagesResponse>;
  sharedCountsImpl?: (args: Record<string, unknown>) => Promise<SharedCountsResponse>;
  sharedMediaImpl?: (args: Record<string, unknown>) => Promise<SharedMediaResponse>;
  searchChatImpl?: (args: Record<string, unknown>) => Promise<SearchChatResponse>;
  resolvePeerImpl?: (args: Record<string, unknown>) => Promise<{ sessionID: string; chatType: string; title: string }>;
  postCommentsImpl?: (args: Record<string, unknown>) => Promise<{ items: Message[]; discussionSessionID?: string; discussionRootMessageID?: string }>;
}

function setupWave1Env(opts: Wave1EnvOptions) {
  Object.defineProperty(window, "innerWidth", {
    configurable: true,
    writable: true,
    value: opts.windowWidth ?? 1440,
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

  const kvStore = new Map<string, string>();
  const kv = {
    get: vi.fn(async (key: string) => {
      if (!kvStore.has(key)) {
        throw Object.assign(new Error("Not found"), { status: 404, code: "common.not_found" });
      }
      return { key, value: kvStore.get(key)!, revision: 1 };
    }),
    set: vi.fn(async (key: string, value: string) => {
      kvStore.set(key, value);
      return { key, value, revision: 1 };
    }),
    delete: vi.fn(async (key: string) => {
      kvStore.delete(key);
    }),
    list: vi.fn(async () => ({ items: [] })),
    patch: vi.fn(async () => ({ items: [] })),
  };

  const contextListeners = new Set<(ctx: MorningViewContext) => void>();
  const actionListeners = new Set<(ev: MorningViewActionEvent) => void>();

  const sessions = [...opts.sessions];
  const extraSessions: Record<string, Session> = {};

  const apiGet = vi.fn(
    async (
      reqPath: string,
      options?: MorningChannelApiGetOptions,
    ): Promise<MorningChannelApiGetResult<unknown>> => {
      if (reqPath === "") return { data: baseChannel };
      if (reqPath === "/sessions") {
        const filter = options?.query?.filter as Record<string, unknown> | undefined;
        const folderID = typeof filter?.folderID === "number" ? filter.folderID : undefined;
        if (folderID !== undefined && opts.sessionsByFolder?.[folderID]) {
          return { data: { items: opts.sessionsByFolder[folderID] } };
        }
        return { data: { items: sessions } };
      }
      if (reqPath === "/sessions/{sessionID}") {
        const sid = options?.path?.sessionID ?? "";
        const found = sessions.find((s) => s.id === sid) ?? extraSessions[sid];
        if (!found) throw Object.assign(new Error("Not found"), { status: 404 });
        return { data: found };
      }
      if (reqPath === "/sessions/{sessionID}/messages") {
        const sid = options?.path?.sessionID ?? "";
        return { data: { items: opts.messagesBySession?.[sid] ?? [] } };
      }
      if (reqPath === "/contacts") return { data: { items: opts.contacts ?? [] } };
      if (reqPath === "/contacts/{contactID}") {
        const cid = options?.path?.contactID ?? "";
        return { data: opts.contacts?.find((c) => c.id === cid) ?? { id: cid, displayName: cid } };
      }
      if (reqPath === "/groups") return { data: { items: [] } };
      if (reqPath === "/messages/search") return { data: { groups: [{ items: [] }] } };
      return { data: {} };
    },
  );

  const call = vi.fn(async (name: string, args?: Record<string, unknown>) => {
    const a = args ?? {};
    if (name === "folder.list") return { items: [{ folderID: 2, title: "工作" }] };
    if (name === "topic.list") return { items: [] };
    if (name === "session.mark_read") return { ok: true };
    if (name === "sync.conversation") return { fetchedMessages: 0, historyExhausted: true };
    if (name === "peer.presence") return { items: { "30001": { kind: "online" } } };
    if (name === "peer.boosts") return { level: 2, currentLevelBoosts: 5, boosts: 12, nextLevelBoosts: 20 };
    if (name === "peer.common_groups") return { groups: [], hasMore: false };
    if (name === "peer.online_count") {
      if (opts.onlineCountImpl) return opts.onlineCountImpl(a);
      return { onlineCount: 442 };
    }
    if (name === "peer.profile") {
      if (opts.peerProfileImpl) return opts.peerProfileImpl(a);
      return {
        peerID: String(a.peerID ?? ""),
        peerKind: "supergroup",
        title: "Atlas Group",
        username: "atlas_group",
        bio: "Long group bio description",
        muted: true,
        memberCount: 8378,
        onlineCount: 442,
        canViewMembers: true,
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
    if (name === "peer.shared_counts") {
      if (opts.sharedCountsImpl) return opts.sharedCountsImpl(a);
      return { counts: {}, scope: "upstream" };
    }
    if (name === "peer.shared_media") {
      if (opts.sharedMediaImpl) return opts.sharedMediaImpl(a);
      return { items: [], hasMore: false, scope: "upstream" };
    }
    if (name === "search.chat") {
      if (opts.searchChatImpl) return opts.searchChatImpl(a);
      return { items: [], hasMore: false, source: "upstream" };
    }
    if (name === "peer.resolve") {
      if (opts.resolvePeerImpl) return opts.resolvePeerImpl(a);
      return { sessionID: "99001", chatType: "private", title: "Resolved User" };
    }
    if (name === "post.comments") {
      if (opts.postCommentsImpl) return opts.postCommentsImpl(a);
      return { items: [] };
    }
    if (name === "session.open") {
      const pid = String(a.peerID ?? "");
      const created: Session = {
        id: pid,
        name: "Opened Contact",
        content: "",
        payload: { telegram: { chatType: "private", canPost: true, membership: "joined" } },
      };
      extraSessions[pid] = created;
      return created;
    }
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
    onEvents: vi.fn(() => () => {}),
    api: { get: apiGet, post: vi.fn(async () => ({ data: { messages: [] } })) },
    call,
    kv,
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
    kvStore,
    setHeader,
    setSubnavOpen,
    setRoute,
    toast,
    emitAction: (ev: MorningViewActionEvent) => {
      act(() => {
        actionListeners.forEach((fn) => fn(ev));
      });
    },
    emitContext: (patch: Partial<MorningViewContext>) => {
      currentContext = {
        ...currentContext,
        ...patch,
      };
      act(() => {
        contextListeners.forEach((fn) => fn(currentContext));
      });
    },
  };
}

function renderApp() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 }, mutations: { retry: false } },
  });
  return render(<App queryClient={qc} />);
}

const groupSession: Session = {
  id: "-1008378",
  name: "NewlearnerのIT社群",
  content: "Welcome",
  payload: {
    telegram: {
      chatType: "supergroup",
      username: "NewlearnerGroup",
      memberCount: 20,
      unreadCount: 677755,
      muted: true,
      pinned: true,
      canPost: true,
      membership: "joined",
    },
  },
};

const forumSession: Session = {
  id: "-1009991",
  name: "WeChat 开发者社区",
  content: "Latest topic",
  payload: {
    telegram: {
      chatType: "supergroup",
      username: "wechat_dev",
      isForum: true,
      canPost: true,
      membership: "joined",
    },
  },
};

const dmSession: Session = {
  id: "30002",
  contactID: "30002",
  name: "Bob Existing",
  content: "Hey there",
  payload: {
    telegram: {
      chatType: "private",
      username: "bob_dev",
      canPost: true,
      membership: "joined",
    },
  },
};

const channelSession: Session = {
  id: "-1007771",
  name: "Release Broadcast",
  content: "v1.0 shipped",
  payload: {
    telegram: {
      chatType: "channel",
      username: "release_ch",
      canPost: false,
      memberCount: 12041,
      linkedDiscussionSessionID: "-1008378",
      membership: "joined",
    },
  },
};

afterEach(() => {
  Reflect.deleteProperty(window, "morning");
  Reflect.deleteProperty(window, "morningKit");
  vi.restoreAllMocks();
});

describe("Wave 1 Prototype Alignment: 2-Tab Chinese Sidebar, 1280px Swap, L1/L2/L3, Tabs, In-Chat Search & Bot Commands", () => {
  it("1. 2-Tab localized switch (会话/通讯录), auto-selects first session, switching tabs NEVER clears right-side conversation, and formats large unread counts", async () => {
    const env = setupWave1Env({
      sessions: [groupSession, forumSession, channelSession],
      messagesBySession: {
        [groupSession.id]: [
          {
            id: "1",
            sessionID: groupSession.id,
            senderID: "30001",
            senderName: "Alice",
            time: "2026-12-28T08:00:00Z",
            type: "text",
            content: "Active chat stays visible",
          },
        ],
      },
      contacts: [
        { id: "30001", displayName: "Alice", payload: { telegram: { username: "alice_dev" } } },
        { id: "30002", displayName: "Bob", payload: { telegram: { username: "bob_ops" } } },
        { id: "30003", displayName: "HelperBot", payload: { telegram: { username: "helper_bot", isBot: true } } },
      ],
    });

    renderApp();

    // Auto-selects first session when no route.sessionID is given
    await waitFor(() => {
      expect(env.setRoute).toHaveBeenCalledWith({ sessionID: groupSession.id }, { replace: true });
    });
    expect(await screen.findByText("Active chat stays visible")).toBeInTheDocument();

    // Strictly 2 tabs in Chinese (会话 | 通讯录), zero hardcoded English Chats / Directory / Search
    const modeTabs = screen.getByTestId("user-mode-tabs");
    const tabs = within(modeTabs).getAllByRole("tab");
    expect(tabs.map((t) => t.textContent)).toEqual(["会话", "通讯录"]);

    // Folder unread count is compactly formatted (never raw "677755")
    const folderUnread = screen.getByTestId("folder-unread-count");
    expect(folderUnread).toHaveTextContent("677k");

    // Session row puts forum/channel badges on avatar bottom-right and omits inline "Forum" English text
    const forumRow = screen.getByTestId(`session-item-${forumSession.id}`);
    expect(within(forumRow).getByTestId(`session-badge-forum-${forumSession.id}`)).toBeInTheDocument();
    expect(forumRow).not.toHaveTextContent("Forum");
    expect(
      within(screen.getByTestId(`session-item-${channelSession.id}`)).getByTestId(
        `session-badge-channel-${channelSession.id}`,
      ),
    ).toBeInTheDocument();

    // Switching to 通讯录 keeps the right-side active conversation visible and groups contacts into Online / Other / Bots
    fireEvent.click(within(modeTabs).getByRole("tab", { name: "通讯录" }));
    expect(await screen.findByTestId("directory-sidebar")).toBeInTheDocument();
    expect(screen.getByText("Active chat stays visible")).toBeInTheDocument();

    expect(await screen.findByTestId("directory-section-online")).toHaveTextContent("Alice");
    expect(screen.getByTestId("directory-section-other")).toHaveTextContent("Bob");
    expect(screen.getByTestId("directory-section-bots")).toHaveTextContent("HelperBot");

    // Clicking [✎] opens New Direct Chat dialog & resolves @username
    fireEvent.click(screen.getByTestId("new-direct-chat-btn"));
    const dialog = await screen.findByTestId("new-direct-chat-dialog");
    fireEvent.change(within(dialog).getByTestId("new-direct-chat-input"), {
      target: { value: "@new_contact" },
    });
    fireEvent.click(within(dialog).getByTestId("new-dm-resolve-btn"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.resolve", { query: "@new_contact" });
    });
  });

  it("2. 1280px live resize swaps out left sidebar when L2 is already open, DiscussionDrawer also swaps at 1280px, and opening Search auto-closes Inspector", async () => {
    const postMsg: Message = {
      id: "50",
      sessionID: channelSession.id,
      senderName: "Release Broadcast",
      time: "2026-12-28T09:00:00Z",
      type: "text",
      content: "Broadcast post with comments",
      payload: {
        telegram: {
          replies: {
            count: 2,
            discussionSessionID: groupSession.id,
            discussionRootMessageID: "500",
            canComment: true,
          },
        },
      },
    };

    const env = setupWave1Env({
      windowWidth: 1440,
      sessions: [channelSession, groupSession],
      messagesBySession: { [channelSession.id]: [postMsg], [groupSession.id]: [] },
      initialContext: { sessionID: channelSession.id, subnav: { docked: true, open: true } },
    });

    renderApp();
    expect(await screen.findByText("Broadcast post with comments")).toBeInTheDocument();

    // Open L2 at 1440px (wide tier) -> no swap yet
    env.emitAction({ kind: "action", id: "info" });
    expect(await screen.findByTestId("detail-drawer")).toBeInTheDocument();
    expect(env.setSubnavOpen).not.toHaveBeenCalledWith(false);

    // Resize to 1280x800 (container width = 1080px, laptop tier) while L2 is open -> MUST auto-swap left sidebar!
    Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: 1080 });
    act(() => {
      window.dispatchEvent(new Event("resize"));
    });
    await waitFor(() => {
      expect(env.kv.set).toHaveBeenCalledWith(
        SUBNAV_SWAP_KV_KEY,
        JSON.stringify({ previousOpen: true }),
      );
      expect(env.setSubnavOpen).toHaveBeenCalledWith(false);
    });

    // Opening Left Search (Cmd+F) automatically closes Inspector (D-22) and widens sidebar to 320px
    fireEvent.keyDown(window, { key: "f", metaKey: true });
    await waitFor(() => {
      expect(screen.queryByTestId("detail-drawer")).toBeNull();
      expect(screen.getByTestId("in-session-search")).toBeInTheDocument();
    });
    const splitPane = document.querySelector("mk-split-pane");
    expect(splitPane?.getAttribute("sidebarwidth") ?? (splitPane as MkSplitPaneElement | null)?.sidebarWidth).toBe("320px");

    // Exit search and open DiscussionDrawer at 1080px -> also uses 348px unified layout and swaps left sidebar
    fireEvent.keyDown(screen.getByTestId("inchat-search-input"), { key: "Escape" });
    await waitFor(() => {
      expect(env.setSubnavOpen).toHaveBeenCalledWith(true);
    });
    env.setSubnavOpen.mockClear();
    env.kv.set.mockClear();
    fireEvent.click(screen.getByTestId("open-comments-btn"));
    const commentsDrawer = await screen.findByTestId("discussion-drawer");
    expect(commentsDrawer.className).toContain("w-[348px]");
    expect(commentsDrawer).toHaveAttribute("data-layout-mode", "docked");
    await waitFor(() => {
      expect(env.kv.set).toHaveBeenCalledWith(
        SUBNAV_SWAP_KV_KEY,
        JSON.stringify({ previousOpen: true }),
      );
      expect(env.setSubnavOpen).toHaveBeenCalledWith(false);
    });

    // Clicking linked group button navigates directly to discussion group
    fireEvent.click(within(commentsDrawer).getByTestId("discussion-linked-group"));
    await waitFor(() => {
      expect(env.setRoute).toHaveBeenCalledWith({ sessionID: groupSession.id }, { replace: false });
    });
  });

  it("3. L3 Expanded Browse hides PinnedBar, metadata & duplicate Manage button, renders compact Hero, and switches tab underlines accurately with '更多 ▾' overflow in L2", async () => {
    const env = setupWave1Env({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: [] },
      initialContext: { sessionID: groupSession.id },
      pinnedMessagesImpl: async () => ({
        items: [{ messageID: "10", senderName: "Admin", snippet: "Important pinned rule" }],
        totalCount: 1,
      }),
      sharedCountsImpl: async () => ({
        counts: {
          media: { count: 10 },
          files: { count: 5 },
          links: { count: 8 },
          voice: { count: 2 },
          polls: { count: 3 },
          gifs: { count: 4 },
          music: { count: 1 },
        },
        scope: "upstream",
      }),
      sharedMediaImpl: async (args) => {
        if (args.kind === "media") {
          return {
            items: [
              {
                id: "m1",
                sessionID: groupSession.id,
                senderName: "Alice",
                time: "2026-12-10T10:00:00Z",
                type: "image",
                content: "dec-photo",
                media: [{ type: "image", url: "media://p1", thumbnail: "media://t1", name: "dec.jpg" }],
              },
              {
                id: "m2",
                sessionID: groupSession.id,
                senderName: "Bob",
                time: "2026-11-05T10:00:00Z",
                type: "image",
                content: "nov-photo",
                media: [{ type: "image", url: "media://p2", thumbnail: "media://t2", name: "nov.jpg" }],
              },
            ],
            hasMore: false,
            scope: "upstream",
          };
        }
        return { items: [], hasMore: false, scope: "upstream" };
      },
    });

    renderApp();

    // PinnedBar is visible in normal L2 state
    expect(await screen.findByTestId("pinned-bar")).toBeInTheDocument();

    // Open L2 Inspector -> member count syncs live into topbar (20 -> 8,378 位成员 · 442 人在线)
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");

    await waitFor(() => {
      const lastHeader = env.setHeader.mock.calls[env.setHeader.mock.calls.length - 1]?.[0];
      expect(lastHeader?.badges?.[0]?.label).toContain("8,378 位成员");
      expect(lastHeader?.badges?.[0]?.label).toContain("442 人在线");
      // Topbar has no redundant refresh icon or "个人号" badge
      expect(lastHeader?.actions?.some((a) => a.icon === "refresh")).toBe(false);
      expect(lastHeader?.badges?.some((b) => b.label === "个人号")).toBe(false);
    });

    // L2 has Search button in action bar, NO duplicate "管理 Telegram" button, NO header refresh button
    expect(within(inspector).getByTestId("inspector-search-btn")).toBeInTheDocument();
    expect(within(inspector).queryByText("管理 Telegram")).toBeNull();
    expect(within(inspector).queryByTestId("inspector-refresh-btn")).toBeNull();

    // L2 narrow panel shows first 4 tabs + "更多 ▾" overflow menu; picking "投票" swaps it into active view
    const moreBtn = await within(inspector).findByTestId("inspector-tabs-more-btn");
    fireEvent.click(moreBtn);
    const moreMenu = await screen.findByTestId("inspector-tabs-more-menu");
    fireEvent.click(within(moreMenu).getByTestId("inspector-tab-overflow-polls"));
    expect(within(inspector).getByTestId("inspector-tab-polls")).toHaveAttribute("aria-selected", "true");

    // Clicking "媒体" shows monthly headers (2026 年 12 月 & 2026 年 11 月) and hover-only locate button
    fireEvent.click(within(inspector).getByTestId("inspector-tab-media"));
    expect(await within(inspector).findByTestId("shared-media-month-2026-12")).toHaveTextContent("2026 年 12 月");
    expect(within(inspector).getByTestId("shared-media-month-2026-11")).toHaveTextContent("2026 年 11 月");
    const locateBtn = within(inspector).getByTestId("shared-locate-btn-m1");
    expect(locateBtn.className).toContain("opacity-0");
    expect(locateBtn.className).toContain("group-hover:opacity-100");

    // Clicking "文件" -> "链接" updates active underline immediately (no transition-colors lag!)
    const filesTab = within(inspector).getByTestId("inspector-tab-files");
    fireEvent.click(filesTab);
    expect(filesTab).toHaveAttribute("aria-selected", "true");
    expect(filesTab.className).toContain("border-foreground");
    expect(filesTab.className).not.toContain("transition-colors");
    expect(within(inspector).getByTestId("inspector-tab-media")).toHaveAttribute("aria-selected", "false");

    // Expand to L3: PinnedBar, metadata <dl>, status badges, and ID footer are completely hidden
    fireEvent.click(within(inspector).getByTestId("inspector-expand-btn"));
    expect(inspector).toHaveAttribute("data-inspector-expanded", "true");
    expect(screen.queryByTestId("pinned-bar")).toBeNull();
    expect(within(inspector).queryByTestId("inspector-metadata")).toBeNull();
    expect(within(inspector).queryByTestId("inspector-copy-id-btn")).toBeNull();
    // All 8 non-empty tabs are now visible without "更多" button
    expect(within(inspector).queryByTestId("inspector-tabs-more-btn")).toBeNull();
    expect(within(inspector).getAllByRole("tab")).toHaveLength(8);
  });

  it("4. L1 Namecard opens from BOTH avatar and name click as anchor-positioned non-modal 300px popover (no bg-scrim, no raw numeric ID)", async () => {
    setupWave1Env({
      sessions: [groupSession],
      messagesBySession: {
        [groupSession.id]: [
          {
            id: "101",
            sessionID: groupSession.id,
            senderID: "30001",
            senderName: "Alice",
            time: "2026-12-28T09:10:00Z",
            type: "text",
            content: "Hello L1",
            payload: { telegram: { senderUsername: "alice_dev" } },
          },
        ],
      },
      peerProfileImpl: async () => ({
        peerID: "30001",
        peerKind: "user",
        title: "Alice",
        username: "alice_dev",
        bio: "Frontend architect",
        commonChatsCount: 3,
        muted: false,
        presence: { kind: "online" },
      }),
      initialContext: { sessionID: groupSession.id },
    });

    renderApp();

    // Click sender AVATAR -> opens L1 popover without bg-scrim
    fireEvent.click(await screen.findByTestId("sender-avatar-btn-101"));
    const backdrop = await screen.findByTestId("user-profile-backdrop");
    expect(backdrop.className).not.toContain("bg-scrim");
    expect(backdrop.className).toContain("bg-transparent");

    const popover = await screen.findByTestId("user-profile-popover");
    expect(popover).toHaveAttribute("aria-modal", "false");
    expect(popover.className).toContain("w-[300px]");
    expect(await within(popover).findByTestId("user-profile-common-groups")).toHaveTextContent("3 个共同群组");
    expect(popover).toHaveTextContent("@alice_dev");
    expect(popover).toHaveTextContent("Frontend architect");
    expect(popover).not.toHaveTextContent("30001");

    // Pressing Escape closes L1 popover cleanly
    fireEvent.keyDown(window, { key: "Escape" });
    await waitFor(() => {
      expect(screen.queryByTestId("user-profile-popover")).toBeNull();
    });
  });

  it("5. In-chat search never leaks global Bots into group sender suggestions, uses dashed chips, and supports hit counter + ↑/↓ navigation + <mark> highlight", async () => {
    let releaseMembers!: (res: GroupMembersResponse) => void;
    const membersPromise = new Promise<GroupMembersResponse>((resolve) => {
      releaseMembers = resolve;
    });

    setupWave1Env({
      sessions: [groupSession],
      contacts: [
        { id: "90001", displayName: "BotFather", payload: { telegram: { username: "BotFather", isBot: true } } },
      ],
      groupMembersImpl: () => membersPromise,
      searchChatImpl: async () => ({
        items: [
          {
            message: {
              id: "701",
              sessionID: groupSession.id,
              senderID: "30001",
              senderName: "Alice",
              time: "2026-12-28T09:00:00Z",
              type: "text",
              content: "Watch out for the release deadline",
            },
          },
          {
            message: {
              id: "702",
              sessionID: groupSession.id,
              senderID: "30002",
              senderName: "Bob",
              time: "2026-12-28T09:05:00Z",
              type: "text",
              content: "Apple Watch telemetry log",
            },
          },
        ],
        hasMore: false,
        source: "upstream",
      }),
      initialContext: { sessionID: groupSession.id },
    });

    renderApp();
    expect(await screen.findByTestId(`session-item-${groupSession.id}`)).toBeInTheDocument();
    fireEvent.keyDown(window, { key: "f", metaKey: true });

    const searchPane = await screen.findByTestId("in-session-search");
    // While group members are loading, shows loading state and NEVER displays global BotFather
    expect(within(searchPane).getByTestId("inchat-members-loading")).toBeInTheDocument();
    expect(searchPane).not.toHaveTextContent("BotFather");

    // Filter chips use dashed border (unselected) and solid border (selected), NEVER bg-primary
    const pinChip = within(searchPane).getByTestId("inchat-filter-pinned-btn");
    expect(pinChip.className).toContain("border-dashed");
    fireEvent.click(pinChip);
    expect(pinChip.className).toContain("border-solid");
    expect(pinChip.className).not.toContain("bg-primary");
    fireEvent.click(pinChip);

    // Resolve actual group members -> displays real member only
    await act(async () => {
      releaseMembers({
        members: [{ userID: "30001", name: "Alice", username: "alice_dev", role: "member" }],
        totalCount: 1,
        hasMore: false,
      });
      await Promise.resolve();
    });
    expect(await within(searchPane).findByTestId("inchat-suggest-sender-30001")).toHaveTextContent("Alice");
    expect(searchPane).not.toHaveTextContent("BotFather");

    // Type keyword and press Enter -> renders hit counter, <mark> highlight, and steps via ↓ / ↑
    const input = within(searchPane).getByTestId("inchat-search-input");
    fireEvent.change(input, { target: { value: "Watch" } });
    fireEvent.keyDown(input, { key: "Enter" });

    const nav = await within(searchPane).findByTestId("inchat-hit-nav");
    expect(within(nav).getByTestId("inchat-hit-counter")).toHaveTextContent("2 条结果");
    const hit701 = within(searchPane).getByTestId("inchat-hit-701");
    expect(hit701.querySelector("mark")).toHaveTextContent("Watch");

    fireEvent.click(within(nav).getByTestId("inchat-hit-next"));
    expect(within(nav).getByTestId("inchat-hit-counter")).toHaveTextContent("第 1 条，共 2 条");
    fireEvent.click(within(nav).getByTestId("inchat-hit-next"));
    expect(within(nav).getByTestId("inchat-hit-counter")).toHaveTextContent("第 2 条，共 2 条");
  });

  it("6. Bot commands collapse beyond 8 items with '展开全部 N 条命令' toggle and Bot peer hides meaningless expand button", async () => {
    const manyCommands = Array.from({ length: 12 }, (_, idx) => ({
      command: `cmd${idx + 1}`,
      description: `Description for command ${idx + 1}`,
    }));

    setupWave1Env({
      channel: {
        ...channelBotFixture,
        payload: {
          telegram: {
            ...channelBotFixture.payload!.telegram!,
            botCommands: manyCommands,
          },
        },
      },
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: [] },
      initialContext: { sessionID: groupSession.id },
    });

    renderApp();

    // Open Bot Account Capabilities from sidebar footer "查看能力范围"
    fireEvent.click(await screen.findByTestId("bot-view-scope-btn"));
    const drawer = await screen.findByTestId("detail-drawer");
    expect(drawer).toHaveAttribute("data-inspector-mode", "account");
    expect(within(drawer).queryByTestId("inspector-expand-btn")).toBeNull();

    const list = within(drawer).getByTestId("bot-account-commands-list");
    expect(within(list).getByText("/cmd1")).toBeInTheDocument();
    expect(within(list).getByText("/cmd8")).toBeInTheDocument();
    expect(within(list).queryByText("/cmd9")).toBeNull();

    const toggleBtn = within(list).getByTestId("bot-commands-toggle-btn");
    expect(toggleBtn).toHaveTextContent("展开全部 12 条命令");
    fireEvent.click(toggleBtn);
    expect(within(list).getByText("/cmd12")).toBeInTheDocument();
    expect(toggleBtn).toHaveTextContent("收起命令");
  });

  it("7. M3: Opening a contact DM calls session.open when missing & writable, navigates directly when existing, and never calls session.open when canWrite=false", async () => {
    const aliceNew: Contact = {
      id: "30001",
      displayName: "Alice New",
      payload: { telegram: { username: "alice_new", isBot: false } },
    };
    const carolNew: Contact = {
      id: "30003",
      displayName: "Carol New",
      payload: { telegram: { username: "carol_new", isBot: false } },
    };
    const daveNew: Contact = {
      id: "30004",
      displayName: "Dave New",
      payload: { telegram: { username: "dave_new", isBot: false } },
    };
    const bobExisting: Contact = {
      id: dmSession.id,
      displayName: "Bob Existing",
      payload: { telegram: { username: "bob_dev", isBot: false } },
    };

    // Case A: canWrite=true -> Global Search, Directory, and NewDirectChatDialog open missing contact via session.open,
    // while existing contact opens directly without session.open.
    const envWritable = setupWave1Env({
      sessions: [groupSession, dmSession],
      contacts: [aliceNew, carolNew, daveNew, bobExisting],
      messagesBySession: { [groupSession.id]: [], [dmSession.id]: [], "30001": [], "30003": [], "30004": [] },
      initialContext: { sessionID: groupSession.id, canWrite: true },
    });

    const firstRender = renderApp();
    const searchInput = await screen.findByTestId("global-search-input");
    fireEvent.change(searchInput, { target: { value: "Alice" } });
    const searchContacts = await screen.findByTestId("global-search-contacts");
    fireEvent.click(within(searchContacts).getByText("Alice New"));
    await waitFor(() => {
      expect(envWritable.call).toHaveBeenCalledWith("session.open", { peerID: "30001" });
      expect(envWritable.setRoute).toHaveBeenCalledWith({ sessionID: "30001" }, { replace: false });
    });
    expect(screen.queryByTestId("direct-session-error")).toBeNull();

    // DirectorySidebar: existing DM navigates directly without session.open; missing DM calls session.open.
    envWritable.call.mockClear();
    envWritable.setRoute.mockClear();
    fireEvent.click(screen.getByRole("tab", { name: "通讯录" }));
    const dirBob = await screen.findByTestId(`directory-contact-${dmSession.id}`);
    fireEvent.click(dirBob);
    await waitFor(() => {
      expect(envWritable.setRoute).toHaveBeenCalledWith({ sessionID: dmSession.id }, { replace: false });
    });
    expect(envWritable.call).not.toHaveBeenCalledWith("session.open", expect.anything());

    fireEvent.click(screen.getByTestId("directory-contact-30003"));
    await waitFor(() => {
      expect(envWritable.call).toHaveBeenCalledWith("session.open", { peerID: "30003" });
      expect(envWritable.setRoute).toHaveBeenCalledWith({ sessionID: "30003" }, { replace: false });
    });

    // NewDirectChatDialog when canWrite=true: missing contact calls session.open and navigates.
    envWritable.call.mockClear();
    envWritable.setRoute.mockClear();
    fireEvent.click(screen.getByTestId("new-direct-chat-btn"));
    const writableDialog = await screen.findByTestId("new-direct-chat-dialog");
    fireEvent.click(await within(writableDialog).findByTestId("new-dm-contact-30004"));
    await waitFor(() => {
      expect(envWritable.call).toHaveBeenCalledWith("session.open", { peerID: "30004" });
      expect(envWritable.setRoute).toHaveBeenCalledWith({ sessionID: "30004" }, { replace: false });
    });
    firstRender.unmount();

    // Case B: canWrite=false -> NEVER call session.open from Global Search, Directory, or NewDirectChatDialog (click & Enter).
    const envReadOnly = setupWave1Env({
      sessions: [groupSession, dmSession],
      contacts: [aliceNew, bobExisting],
      messagesBySession: { [groupSession.id]: [], [dmSession.id]: [] },
      initialContext: { sessionID: groupSession.id, canWrite: false },
    });

    renderApp();

    // Global Search click on missing contact -> no session.open
    const roSearchInput = await screen.findByTestId("global-search-input");
    fireEvent.change(roSearchInput, { target: { value: "Alice" } });
    const roSearchContacts = await screen.findByTestId("global-search-contacts");
    fireEvent.click(within(roSearchContacts).getByText("Alice New"));
    await waitFor(() => {
      expect(envReadOnly.toast.info).toHaveBeenCalled();
    });
    expect(envReadOnly.call).not.toHaveBeenCalledWith("session.open", expect.anything());
    fireEvent.change(roSearchInput, { target: { value: "" } });

    // Directory click on missing contact -> no session.open; existing contact still navigates!
    fireEvent.click(screen.getByRole("tab", { name: "通讯录" }));
    fireEvent.click(await screen.findByTestId("directory-contact-30001"));
    expect(envReadOnly.call).not.toHaveBeenCalledWith("session.open", expect.anything());
    fireEvent.click(screen.getByTestId(`directory-contact-${dmSession.id}`));
    await waitFor(() => {
      expect(envReadOnly.setRoute).toHaveBeenCalledWith({ sessionID: dmSession.id }, { replace: false });
    });
    expect(envReadOnly.call).not.toHaveBeenCalledWith("session.open", expect.anything());

    // NewDirectChatDialog click AND Enter on missing contact -> NEVER calls session.open
    fireEvent.click(screen.getByTestId("new-direct-chat-btn"));
    const dialog = await screen.findByTestId("new-direct-chat-dialog");
    fireEvent.click(await within(dialog).findByTestId("new-dm-contact-30001"));
    await waitFor(() => {
      expect(within(dialog).getByTestId("new-direct-chat-error")).toBeInTheDocument();
    });
    expect(envReadOnly.call).not.toHaveBeenCalledWith("session.open", expect.anything());

    const dmInput = within(dialog).getByTestId("new-direct-chat-input");
    fireEvent.change(dmInput, { target: { value: "Alice" } });
    fireEvent.keyDown(dmInput, { key: "Enter" });
    await act(async () => {
      await Promise.resolve();
    });
    expect(envReadOnly.call).not.toHaveBeenCalledWith("session.open", expect.anything());

    // Existing contact inside NewDirectChatDialog still opens cleanly without session.open!
    fireEvent.change(dmInput, { target: { value: "Bob" } });
    envReadOnly.setRoute.mockClear();
    fireEvent.keyDown(dmInput, { key: "Enter" });
    await waitFor(() => {
      expect(envReadOnly.setRoute).toHaveBeenCalledWith({ sessionID: dmSession.id }, { replace: false });
    });
    expect(envReadOnly.call).not.toHaveBeenCalledWith("session.open", expect.anything());
  });

  it("8. M4: When peer.online_count returns 0 while profile had onlineCount=1, neither topbar nor L2 displays stale '1 人在线'", async () => {
    const env = setupWave1Env({
      sessions: [
        {
          ...groupSession,
          payload: {
            telegram: {
              ...groupSession.payload!.telegram!,
              memberCount: 8378,
              onlineCount: 1,
            },
          },
        },
      ],
      messagesBySession: { [groupSession.id]: [] },
      initialContext: { sessionID: groupSession.id },
      peerProfileImpl: async () => ({
        peerID: groupSession.id,
        peerKind: "supergroup",
        title: "Atlas Group",
        username: "atlas_group",
        muted: false,
        memberCount: 8378,
        onlineCount: 1,
        canViewMembers: true,
      }),
      onlineCountImpl: async () => ({ onlineCount: 0 }),
    });

    renderApp();
    await waitFor(() => {
      expect(env.setHeader).toHaveBeenCalledWith(expect.objectContaining({ title: groupSession.name }));
    });
    env.emitAction({ kind: "action", id: "info" });
    const drawer = await screen.findByTestId("detail-drawer");
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.online_count", { sessionID: groupSession.id });
    });
    await waitFor(() => {
      const lastHeaderCall = env.setHeader.mock.calls.at(-1)?.[0];
      const badgeText = (lastHeaderCall?.badges ?? []).map((b) => b.label).join(" ");
      expect(badgeText).toContain("8,378 位成员");
      expect(badgeText).not.toContain("1 人在线");
      expect(badgeText).not.toContain("0 人在线");
    });
    expect(drawer).toHaveTextContent("8,378 位成员");
    expect(drawer).not.toHaveTextContent("1 人在线");
  });

  it("9. M5: Continuous resize 1440 -> 1080 -> 1440 with in-flight kv.set keeps wide sidebar open and deletes stale KV marker", async () => {
    const env = setupWave1Env({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: [] },
      initialContext: { sessionID: groupSession.id, subnav: { docked: true, open: true } },
      windowWidth: 1440,
    });

    let resolveKvSet!: () => void;
    env.kv.set.mockImplementationOnce(
      (key: string, value: string) =>
        new Promise((resolve) => {
          resolveKvSet = () => resolve({ key, value, revision: 1 });
        }),
    );

    renderApp();
    await waitFor(() => {
      expect(env.setHeader).toHaveBeenCalledWith(expect.objectContaining({ title: groupSession.name }));
    });
    env.emitAction({ kind: "action", id: "info" });
    expect(await screen.findByTestId("detail-drawer")).toBeInTheDocument();

    // Shrink 1440 -> 1080 so kv.set starts and stays in-flight
    Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: 1080 });
    act(() => {
      window.dispatchEvent(new Event("resize"));
    });
    await waitFor(() => {
      expect(env.kv.set).toHaveBeenCalledWith(
        SUBNAV_SWAP_KV_KEY,
        JSON.stringify({ previousOpen: true }),
      );
    });

    // Resize back to 1440 BEFORE kv.set resolves
    Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: 1440 });
    act(() => {
      window.dispatchEvent(new Event("resize"));
    });
    await waitFor(() => {
      expect(screen.getByTestId("telegram-workspace")).toHaveAttribute("data-viewport-tier", "wide");
    });

    // Now resolve the stale in-flight kv.set
    await act(async () => {
      resolveKvSet();
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(env.setSubnavOpen).not.toHaveBeenCalledWith(false);
    await waitFor(() => {
      expect(env.kv.delete).toHaveBeenCalledWith(SUBNAV_SWAP_KV_KEY);
    });
  });

  it("10. M6: Typing in global-search-input closes floating/docked Inspector and DiscussionDrawer immediately", async () => {
    const env = setupWave1Env({
      sessions: [groupSession, dmSession],
      contacts: [{ id: "30001", displayName: "Alice", payload: { telegram: { username: "alice" } } }],
      messagesBySession: { [groupSession.id]: [], [dmSession.id]: [] },
      initialContext: { sessionID: groupSession.id, subnav: { docked: true, open: true } },
      windowWidth: 1080,
    });

    renderApp();
    await waitFor(() => {
      expect(env.setHeader).toHaveBeenCalledWith(expect.objectContaining({ title: groupSession.name }));
    });
    // Open L2 at 1080px -> auto-swaps left sidebar closed
    env.emitAction({ kind: "action", id: "info" });
    expect(await screen.findByTestId("detail-drawer")).toBeInTheDocument();
    await waitFor(() => {
      expect(env.setSubnavOpen).toHaveBeenCalledWith(false);
    });

    // Host reopens left sidebar -> L2 switches to non-modal right float overlay
    act(() => {
      env.emitContext({ subnav: { docked: true, open: true } });
    });
    await waitFor(() => {
      expect(screen.getByTestId("detail-drawer")).toHaveAttribute("data-layout-mode", "float");
    });

    // Typing in global-search-input MUST immediately close the obstructing detail-drawer
    const globalInput = screen.getByTestId("global-search-input");
    fireEvent.change(globalInput, { target: { value: "Alice" } });
    await waitFor(() => {
      expect(screen.queryByTestId("detail-drawer")).toBeNull();
      expect(screen.getByTestId("search-sidebar")).toBeInTheDocument();
    });
  });

  it("11. M3 R2: Read-only user opens existing DM outside active folder from Global Search, Directory, and NewDirectChatDialog with zero write calls", async () => {
    const aliceMissing: Contact = {
      id: "30001",
      displayName: "Alice Missing",
      payload: { telegram: { username: "alice_missing", isBot: false } },
    };
    const bobOutsideFolder: Contact = {
      id: dmSession.id,
      displayName: "Bob Existing",
      payload: { telegram: { username: "bob_dev", isBot: false } },
    };

    const mountInWorkFolder = async () => {
      const env = setupWave1Env({
        sessions: [groupSession, dmSession],
        sessionsByFolder: { 2: [groupSession] },
        contacts: [aliceMissing, bobOutsideFolder],
        messagesBySession: { [groupSession.id]: [], [dmSession.id]: [] },
        initialContext: { sessionID: groupSession.id, canWrite: false },
      });
      const rendered = renderApp();
      // Wait for Bob to appear in "All" list, then switch to folder "工作" (folderID=2) so Bob leaves the current list.
      await screen.findByText("Bob Existing");
      const folderTab = await screen.findByRole("tab", { name: "工作" });
      fireEvent.click(folderTab);
      await waitFor(() => {
        expect(screen.queryByText("Bob Existing")).toBeNull();
      });
      env.setRoute.mockClear();
      env.call.mockClear();
      env.toast.info.mockClear();
      return { env, rendered };
    };

    // Entry 1: Global Search -> clicking Bob opens 30002 via read-only GET /sessions/30002 with zero write calls.
    {
      const { env, rendered } = await mountInWorkFolder();
      const searchInput = screen.getByTestId("global-search-input");
      fireEvent.change(searchInput, { target: { value: "Bob" } });
      const searchContacts = await screen.findByTestId("global-search-contacts");
      fireEvent.click(within(searchContacts).getByTestId(`global-search-contact-${dmSession.id}`));
      await waitFor(() => {
        expect(env.setRoute).toHaveBeenCalledWith({ sessionID: dmSession.id }, { replace: false });
      });
      expect(env.call).not.toHaveBeenCalledWith("session.open", expect.anything());
      expect(env.toast.info).not.toHaveBeenCalled();

      // Truly missing Alice (404) stays blocked with read-only toast & zero write calls.
      env.setRoute.mockClear();
      fireEvent.change(searchInput, { target: { value: "Alice" } });
      const aliceSection = await screen.findByTestId("global-search-contacts");
      fireEvent.click(within(aliceSection).getByTestId("global-search-contact-30001"));
      await waitFor(() => {
        expect(env.toast.info).toHaveBeenCalled();
      });
      expect(env.setRoute).not.toHaveBeenCalled();
      expect(env.call).not.toHaveBeenCalledWith("session.open", expect.anything());
      rendered.unmount();
    }

    // Entry 2: DirectorySidebar -> clicking Bob opens 30002 with zero write calls; clicking missing Alice stays blocked.
    {
      const { env, rendered } = await mountInWorkFolder();
      fireEvent.click(screen.getByRole("tab", { name: "通讯录" }));
      fireEvent.click(await screen.findByTestId(`directory-contact-${dmSession.id}`));
      await waitFor(() => {
        expect(env.setRoute).toHaveBeenCalledWith({ sessionID: dmSession.id }, { replace: false });
      });
      expect(env.call).not.toHaveBeenCalledWith("session.open", expect.anything());
      expect(env.toast.info).not.toHaveBeenCalled();

      env.setRoute.mockClear();
      fireEvent.click(screen.getByTestId("directory-contact-30001"));
      await waitFor(() => {
        expect(env.toast.info).toHaveBeenCalled();
      });
      expect(env.setRoute).not.toHaveBeenCalled();
      expect(env.call).not.toHaveBeenCalledWith("session.open", expect.anything());
      rendered.unmount();
    }

    // Entry 3: NewDirectChatDialog -> clicking Bob AND pressing Enter on Bob both open 30002 with zero write calls; missing Alice stays blocked.
    {
      const { env, rendered } = await mountInWorkFolder();
      fireEvent.click(screen.getByTestId("new-direct-chat-btn"));
      const dialog = await screen.findByTestId("new-direct-chat-dialog");
      fireEvent.click(await within(dialog).findByTestId(`new-dm-contact-${dmSession.id}`));
      await waitFor(() => {
        expect(env.setRoute).toHaveBeenCalledWith({ sessionID: dmSession.id }, { replace: false });
      });
      expect(env.call).not.toHaveBeenCalledWith("session.open", expect.anything());

      // Re-open dialog and test Enter key on Bob + click on missing Alice.
      env.setRoute.mockClear();
      fireEvent.click(screen.getByTestId("new-direct-chat-btn"));
      const dialog2 = await screen.findByTestId("new-direct-chat-dialog");
      const dmInput = within(dialog2).getByTestId("new-direct-chat-input");
      fireEvent.change(dmInput, { target: { value: "Bob" } });
      fireEvent.keyDown(dmInput, { key: "Enter" });
      await waitFor(() => {
        expect(env.setRoute).toHaveBeenCalledWith({ sessionID: dmSession.id }, { replace: false });
      });
      expect(env.call).not.toHaveBeenCalledWith("session.open", expect.anything());

      env.setRoute.mockClear();
      fireEvent.click(screen.getByTestId("new-direct-chat-btn"));
      const dialog3 = await screen.findByTestId("new-direct-chat-dialog");
      fireEvent.click(await within(dialog3).findByTestId("new-dm-contact-30001"));
      await waitFor(() => {
        expect(within(dialog3).getByTestId("new-direct-chat-error")).toBeInTheDocument();
      });
      expect(env.setRoute).not.toHaveBeenCalled();
      expect(env.call).not.toHaveBeenCalledWith("session.open", expect.anything());
      rendered.unmount();
    }
  });
});
