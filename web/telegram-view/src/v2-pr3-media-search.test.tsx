import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import type {
  Channel,
  CommonGroupsResponse,
  Contact,
  ForumTopic,
  GroupMembersResponse,
  Message,
  MessageContextResponse,
  PeerProfile,
  PeerResolveResponse,
  PublicPeerSearchResponse,
  SearchChatResponse,
  Session,
  SharedCountsResponse,
  SharedMediaResponse,
  TranscribeAudioResponse,
} from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");
const channelBotFixture = loadContract<Channel>("channel_bot.json");

interface PR3EnvOptions {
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
  commonGroupsImpl?: (args: Record<string, unknown>) => Promise<CommonGroupsResponse>;
  sharedCountsImpl?: (args: Record<string, unknown>) => Promise<SharedCountsResponse>;
  sharedMediaImpl?: (args: Record<string, unknown>) => Promise<SharedMediaResponse>;
  searchChatImpl?: (args: Record<string, unknown>) => Promise<SearchChatResponse>;
  searchMessagesImpl?: (query?: Record<string, unknown>) => Promise<Message[]>;
  searchPublicImpl?: (args: Record<string, unknown>) => Promise<PublicPeerSearchResponse>;
  resolvePeerImpl?: (args: Record<string, unknown>) => Promise<PeerResolveResponse>;
  transcribeAudioImpl?: (args: Record<string, unknown>) => Promise<TranscribeAudioResponse>;
  messageContextImpl?: (args: Record<string, unknown>) => Promise<MessageContextResponse>;
}

function setupPR3Env(opts: PR3EnvOptions) {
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
      if (reqPath === "/messages/search") {
        const items = opts.searchMessagesImpl ? await opts.searchMessagesImpl(options?.query) : [];
        return {
          data: {
            groups: [
              {
                channelID: currentContext.channelID,
                mode: opts.fromBackup ? "backup" : "live",
                items,
              },
            ],
          },
          source,
        };
      }
      if (reqPath === "/contacts") {
        return { data: { items: opts.contacts ?? [] }, source };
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
    if (name === "peer.online_count") return { onlineCount: 8 };
    if (name === "peer.boosts") return { level: 0, currentLevelBoosts: 0, boosts: 0, nextLevelBoosts: 0 };
    if (name === "peer.common_groups") {
      if (opts.commonGroupsImpl) return opts.commonGroupsImpl(a);
      return { groups: [], hasMore: false };
    }
    if (name === "message.pinned") return { items: [], totalCount: 0 };
    if (name === "peer.profile") {
      if (opts.peerProfileImpl) return opts.peerProfileImpl(a);
      const pid = String(a.peerID ?? "");
      const sess = mutableSessions.find((s) => s.id === pid) ?? extraSessions[pid];
      return {
        peerID: pid,
        peerKind: sess?.payload?.telegram?.chatType === "private" ? "user" : (sess?.payload?.telegram?.chatType ?? "supergroup"),
        title: sess?.name ?? pid,
        username: sess?.payload?.telegram?.username,
        muted: false,
        membership: sess?.payload?.telegram?.membership ?? "joined",
        memberCount: sess?.payload?.telegram?.memberCount ?? 12,
        canViewMembers: true,
      } satisfies PeerProfile;
    }
    if (name === "group.members") {
      if (opts.groupMembersImpl) return opts.groupMembersImpl(a);
      return { members: [], totalCount: 0, hasMore: false };
    }
    if (name === "peer.shared_counts") {
      if (opts.sharedCountsImpl) return opts.sharedCountsImpl(a);
      return { counts: {}, scope: "upstream" };
    }
    if (name === "peer.shared_media") {
      if (opts.sharedMediaImpl) return opts.sharedMediaImpl(a);
      return { items: [], hasMore: false, totalCount: 0, scope: "upstream" };
    }
    if (name === "search.chat") {
      if (opts.searchChatImpl) return opts.searchChatImpl(a);
      return { items: [], hasMore: false, source: "upstream" };
    }
    if (name === "peer.search_public") {
      if (opts.searchPublicImpl) return opts.searchPublicImpl(a);
      return { items: [] };
    }
    if (name === "peer.resolve") {
      if (opts.resolvePeerImpl) return opts.resolvePeerImpl(a);
      return { sessionID: "-100999", chatType: "channel", title: "Resolved Public Channel" };
    }
    if (name === "audio.transcribe") {
      if (opts.transcribeAudioImpl) return opts.transcribeAudioImpl(a);
      return { status: "done", text: "Transcribed" };
    }
    if (name === "message.context") {
      if (opts.messageContextImpl) return opts.messageContextImpl(a);
      return { items: [], targetFound: false, hasOlder: false, hasNewer: false, source: "local" };
    }
    return {};
  });

  const setHeader = vi.fn(async () => undefined);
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
      view: nextRoute?.view ?? "",
      sessionID: nextRoute?.sessionID ?? "",
      messageID: nextRoute?.messageID ?? "",
      params,
    };
    contextListeners.forEach((fn) => fn(currentContext));
  });

  const toast = {
    info: vi.fn(async () => undefined),
    success: vi.fn(async () => undefined),
    warning: vi.fn(async () => undefined),
    error: vi.fn(async () => undefined),
  };

  const kvStore = new Map<string, string>();
  const kv = {
    get: vi.fn(async (k: string) => {
      const val = kvStore.get(k);
      return val !== undefined ? { key: k, value: val, revision: 1 } : null;
    }),
    set: vi.fn(async (k: string, v: string) => {
      kvStore.set(k, v);
      return { key: k, value: v, revision: 1 };
    }),
    delete: vi.fn(async (k: string) => {
      kvStore.delete(k);
    }),
  } as unknown as MorningViewKV;

  const openExternal = vi.fn(async () => undefined);
  const client = {
    available: true,
    get context() {
      return currentContext;
    },
    onContext: (fn: (ctx: MorningViewContext) => void) => {
      contextListeners.add(fn);
      return () => contextListeners.delete(fn);
    },
    onEvents: (handlers: { onEvent: (ev: MorningViewEvent<Record<string, unknown>>) => void }) => {
      eventListeners.add(handlers.onEvent);
      return () => eventListeners.delete(handlers.onEvent);
    },
    call,
    api: { get: apiGet, post: apiPost },
    kv,
    files: {
      url: (ref: string) => `/files/${encodeURIComponent(ref)}`,
      choose: vi.fn(async () => []),
      upload: vi.fn(async () => ({ uploadID: "u1", name: "a.txt", size: 1 })),
      cancel: vi.fn(async () => undefined),
      onUpload: vi.fn(() => () => {}),
      save: vi.fn(async () => undefined),
    },
    ui: {
      setHeader,
      setRoute,
      setSubnavOpen,
      onAction: (fn: (ev: MorningViewActionEvent) => void) => {
        actionListeners.add(fn);
        return () => actionListeners.delete(fn);
      },
      openPage: vi.fn(async () => undefined),
      copyText: vi.fn(async () => undefined),
    },
    toast,
    openExternal,
    openPage: vi.fn(async () => undefined),
  } as unknown as MorningClient;

  Object.defineProperty(window, "morning", {
    configurable: true,
    writable: true,
    value: {
      kv,
      ui: { copyText: vi.fn(async () => undefined) },
    },
  });
  Object.defineProperty(window, "morningKit", {
    configurable: true,
    writable: true,
    value: {
      version: "1",
      ready: Promise.resolve(),
      client,
    },
  });

  return {
    apiGet,
    apiPost,
    call,
    setRoute,
    setSubnavOpen,
    openExternal,
    toast,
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
    addExtraSession: (sess: Session) => {
      extraSessions[sess.id] = sess;
    },
  };
}

function renderApp() {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false, gcTime: 0 },
      mutations: { retry: false },
    },
  });
  return render(<App queryClient={qc} />);
}

afterEach(() => {
  Object.defineProperty(window, "morningKit", { configurable: true, writable: true, value: undefined });
  Object.defineProperty(window, "morning", { configurable: true, writable: true, value: undefined });
  vi.restoreAllMocks();
});

const engGroupSession: Session = {
  id: "-1005001",
  name: "Engineering Core",
  content: "Latest discussion",
  payload: {
    telegram: {
      chatType: "supergroup",
      username: "eng_core",
      membership: "joined",
      memberCount: 42,
      canPost: true,
      isForum: true,
      historySync: { state: "complete", syncedCount: 100, retryAfterSeconds: 0, error: "" },
    },
  },
};

const releaseTopic: ForumTopic = {
  subsessionID: "topic:42",
  anchorMessageID: "42",
  title: "发布计划",
  replyCount: 18,
};

describe("Channel View v2 PR #3: Dynamic 8-Tab Shared Media, L3 Container Table, Left-Column In-Chat Search, Public Discovery & Voice Transcription", () => {
  it("1. renders dynamic non-empty 8 tabs in SPEC order, hides count===0 tabs, displays '~' for inexact counts, and passes Forum subsessionID", async () => {
    const env = setupPR3Env({
      sessions: [engGroupSession],
      topicsBySession: { [engGroupSession.id]: [releaseTopic] },
      messagesBySession: {
        [engGroupSession.id]: [
          {
            id: "1001",
            sessionID: engGroupSession.id,
            subsessionID: "topic:42",
            senderID: "2001",
            senderName: "Alice",
            time: "2026-12-27T10:00:00Z",
            type: "text",
            content: "Topic message",
          },
        ],
      },
      sharedCountsImpl: async () => ({
        counts: {
          media: { count: 14, inexact: true },
          files: { count: 5 },
          links: { count: 3 },
          voice: { count: 0 },
          polls: { count: 2 },
          gifs: { count: 0 },
          music: { count: 1 },
        },
        scope: "upstream",
      }),
      initialContext: {
        sessionID: engGroupSession.id,
        params: { subsessionID: "topic:42" },
      },
    });

    renderApp();
    expect(await screen.findByText("Topic message")).toBeInTheDocument();

    // Open Inspector
    env.emitAction({ kind: "action", id: "info" });
    const drawer = await screen.findByTestId("detail-drawer");

    // Passes sessionID + Forum subsessionID to peer.shared_counts
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.shared_counts", {
        sessionID: engGroupSession.id,
        subsessionID: "topic:42",
      });
    });

    // Narrow L2 panel shows first 4 non-empty tabs + "更多 ▾" overflow menu for polls & music
    await waitFor(() => {
      const tabs = within(drawer).getAllByRole("tab");
      const testIDs = tabs.map((t) => t.getAttribute("data-testid"));
      expect(testIDs).toEqual([
        "inspector-tab-members",
        "inspector-tab-media",
        "inspector-tab-files",
        "inspector-tab-links",
      ]);
      expect(within(drawer).getByTestId("inspector-tabs-more-btn")).toBeInTheDocument();
    });

    // Expanding to L3 reveals all 6 non-empty tabs in SPEC order (voice & gifs remain hidden because count === 0)
    fireEvent.click(within(drawer).getByTestId("inspector-expand-btn"));
    await waitFor(() => {
      const tabs = within(drawer).getAllByRole("tab");
      const testIDs = tabs.map((t) => t.getAttribute("data-testid"));
      expect(testIDs).toEqual([
        "inspector-tab-members",
        "inspector-tab-media",
        "inspector-tab-files",
        "inspector-tab-links",
        "inspector-tab-polls",
        "inspector-tab-music",
      ]);
    });

    expect(within(drawer).queryByTestId("inspector-tab-voice")).toBeNull();
    expect(within(drawer).queryByTestId("inspector-tab-gifs")).toBeNull();

    // Inexact count indicator (`~` + data-inexact="true")
    const mediaTab = within(drawer).getByTestId("inspector-tab-media");
    expect(mediaTab).toHaveAttribute("data-inexact", "true");
    expect(mediaTab).toHaveTextContent("14~");
  });

  it("2. supports Media tab All/Photos/Videos sub-filter with raw media:// Lightbox preview and Poll tab '在聊天中定位' jumping via message.context", async () => {
    const photoMsg: Message = {
      id: "301",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-20T08:00:00Z",
      type: "image",
      content: "Architecture diagram",
      media: [
        {
          type: "image",
          url: "media://file_photo_301",
          thumbnail: "media://thumb_photo_301",
          name: "arch.png",
        },
      ],
    };
    const videoMsg: Message = {
      id: "302",
      sessionID: engGroupSession.id,
      senderID: "2002",
      senderName: "Bob",
      time: "2026-12-21T09:00:00Z",
      type: "video",
      content: "Demo clip",
      media: [
        {
          type: "video",
          url: "media://file_video_302",
          thumbnail: "media://thumb_video_302",
          durationMs: 45_000,
          name: "demo.mp4",
        },
      ],
    };
    const pollMsg: Message = {
      id: "401",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-15T12:00:00Z",
      type: "poll",
      content: "Deploy Friday?",
      payload: {
        telegram: {
          poll: {
            pollId: "poll_401",
            question: "Deploy Friday?",
            closed: false,
            publicVoters: false,
            multipleChoice: false,
            quiz: false,
            totalVoters: 10,
            correctOptionIds: [],
            solution: "",
            options: [
              { optionId: "0", text: "Yes", voterCount: 7, chosen: false },
              { optionId: "1", text: "No", voterCount: 3, chosen: false },
            ],
          },
        },
      },
    };

    const env = setupPR3Env({
      sessions: [engGroupSession],
      messagesBySession: {
        [engGroupSession.id]: [
          {
            id: "999",
            sessionID: engGroupSession.id,
            senderID: "2001",
            senderName: "Alice",
            time: "2026-12-27T10:00:00Z",
            type: "text",
            content: "Latest message 999",
          },
        ],
      },
      sharedCountsImpl: async () => ({
        counts: { media: { count: 2 }, polls: { count: 1 } },
        scope: "upstream",
      }),
      sharedMediaImpl: async (args) => {
        if (args.kind === "media") return { items: [photoMsg, videoMsg], hasMore: false, totalCount: 2, scope: "upstream" };
        if (args.kind === "photos") return { items: [photoMsg], hasMore: false, totalCount: 1, scope: "upstream" };
        if (args.kind === "videos") return { items: [videoMsg], hasMore: false, totalCount: 1, scope: "upstream" };
        if (args.kind === "polls") return { items: [pollMsg], hasMore: false, totalCount: 1, scope: "upstream" };
        return { items: [], hasMore: false, scope: "upstream" };
      },
      messageContextImpl: async (args) => {
        if (args.messageID === "401") {
          return {
            items: [pollMsg],
            targetFound: true,
            hasOlder: false,
            hasNewer: true,
            oldestID: "401",
            newestID: "401",
            source: "remote_context",
          };
        }
        return { items: [], targetFound: false, hasOlder: false, hasNewer: false, source: "local" };
      },
      initialContext: { sessionID: engGroupSession.id },
    });

    const { container } = renderApp();
    expect(await screen.findByText("Latest message 999")).toBeInTheDocument();

    env.emitAction({ kind: "action", id: "info" });
    const drawer = await screen.findByTestId("detail-drawer");

    // Click Media tab
    fireEvent.click(await within(drawer).findByTestId("inspector-tab-media"));
    expect(await within(drawer).findByTestId("shared-item-301")).toBeInTheDocument();
    expect(within(drawer).getByTestId("shared-item-302")).toBeInTheDocument();

    // Switch sub-filter to Photos -> calls peer.shared_media(kind="photos")
    fireEvent.click(within(drawer).getByTestId("shared-media-subfilter-photos"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith(
        "peer.shared_media",
        expect.objectContaining({ sessionID: engGroupSession.id, kind: "photos" }),
      );
    });
    expect(await within(drawer).findByTestId("shared-item-301")).toBeInTheDocument();
    expect(within(drawer).queryByTestId("shared-item-302")).toBeNull();

    // Clicking media cell opens <mk-lightbox> with raw media:// ref
    fireEvent.click(within(drawer).getByTestId("shared-media-preview-301"));
    await waitFor(() => {
      const lb = container.querySelector("mk-lightbox") as MkLightboxElement | null;
      expect(lb?.open).toBe(true);
      expect(lb?.items?.[0]?.src).toBe("media://file_photo_301");
    });

    // Switch sub-filter to Videos -> calls peer.shared_media(kind="videos")
    fireEvent.click(within(drawer).getByTestId("shared-media-subfilter-videos"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith(
        "peer.shared_media",
        expect.objectContaining({ sessionID: engGroupSession.id, kind: "videos" }),
      );
    });
    expect(await within(drawer).findByTestId("shared-item-302")).toBeInTheDocument();

    // Switch to Polls tab & click "在聊天中定位" -> calls message.context(messageID="401") and opens jumpWindow
    fireEvent.click(within(drawer).getByTestId("inspector-tab-polls"));
    expect(await within(drawer).findByText("Deploy Friday?")).toBeInTheDocument();
    fireEvent.click(within(drawer).getByTestId("shared-locate-btn-401"));

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.context", {
        sessionID: engGroupSession.id,
        messageID: "401",
        direction: "around",
        limit: 40,
      });
    });
    const stream = await screen.findByTestId("message-scroll-view");
    expect(await within(stream).findByText("Deploy Friday?")).toBeInTheDocument();
    expect(stream).toHaveAttribute("data-anchor-mode", "around");
  });

  it("3. L3 '展开浏览' toggles Files/Links/Voice/Music into structured <table>/<thead> and collapses back on button click or Escape", async () => {
    const fileMsg: Message = {
      id: "501",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-20T10:00:00Z",
      type: "file",
      content: "spec.pdf",
      media: [{ type: "file", url: "media://file_501", name: "spec.pdf", size: 204_800 }],
    };
    const linkMsg: Message = {
      id: "502",
      sessionID: engGroupSession.id,
      senderID: "2002",
      senderName: "Bob",
      time: "2026-12-21T10:00:00Z",
      type: "text",
      content: "https://example.com/docs",
      payload: { link: { url: "https://example.com/docs", title: "Morning Docs" } },
    };
    const voiceMsg: Message = {
      id: "503",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-22T10:00:00Z",
      type: "voice",
      content: "",
      media: [{ type: "voice", url: "media://voice_503", durationMs: 14_000 }],
      payload: { transcript: "Ship PR 3 today" },
    };
    const musicMsg: Message = {
      id: "504",
      sessionID: engGroupSession.id,
      senderID: "2002",
      senderName: "Bob",
      time: "2026-12-23T10:00:00Z",
      type: "audio",
      content: "Synthwave - Midnight Drive",
      media: [{ type: "audio", url: "media://music_504", name: "Synthwave - Midnight Drive", durationMs: 215_000 }],
    };

    const env = setupPR3Env({
      sessions: [engGroupSession],
      messagesBySession: { [engGroupSession.id]: [] },
      sharedCountsImpl: async () => ({
        counts: {
          files: { count: 1 },
          links: { count: 1 },
          voice: { count: 1 },
          music: { count: 1 },
        },
        scope: "upstream",
      }),
      sharedMediaImpl: async (args) => {
        if (args.kind === "files") return { items: [fileMsg], hasMore: false, scope: "upstream" };
        if (args.kind === "links") return { items: [linkMsg], hasMore: false, scope: "upstream" };
        if (args.kind === "voice") return { items: [voiceMsg], hasMore: false, scope: "upstream" };
        if (args.kind === "music") return { items: [musicMsg], hasMore: false, scope: "upstream" };
        return { items: [], hasMore: false, scope: "upstream" };
      },
      initialContext: { sessionID: engGroupSession.id },
    });

    renderApp();
    await waitFor(() => {
      expect(env.apiGet).toHaveBeenCalledWith("/sessions/{sessionID}/messages", expect.anything());
    });
    env.emitAction({ kind: "action", id: "info" });
    const drawer = await screen.findByTestId("detail-drawer");
    expect(drawer).toHaveAttribute("data-inspector-expanded", "false");

    // In L2 narrow mode, Files renders compact card (no <table>)
    fireEvent.click(await within(drawer).findByTestId("inspector-tab-files"));
    expect(await within(drawer).findByText("spec.pdf")).toBeInTheDocument();
    expect(within(drawer).queryByRole("table")).toBeNull();

    // Toggle L3 "展开浏览"
    const expandBtn = within(drawer).getByTestId("inspector-expand-btn");
    fireEvent.click(expandBtn);
    expect(drawer).toHaveAttribute("data-inspector-expanded", "true");

    // Files table with <table> and <thead>
    const filesTable = within(drawer).getByTestId("shared-table-files");
    expect(filesTable.tagName).toBe("TABLE");
    expect(filesTable.querySelector("thead")).not.toBeNull();
    expect(within(filesTable).getByText("文件名")).toBeInTheDocument();
    expect(within(filesTable).getByText("大小")).toBeInTheDocument();
    expect(within(filesTable).getByText("spec.pdf")).toBeInTheDocument();

    // Links table
    fireEvent.click(within(drawer).getByTestId("inspector-tab-links"));
    const linksTable = await within(drawer).findByTestId("shared-table-links");
    expect(linksTable.querySelector("thead")).not.toBeNull();
    expect(within(linksTable).getByText("链接 / 标题")).toBeInTheDocument();
    expect(within(linksTable).getByText("Morning Docs")).toBeInTheDocument();

    // Voice table
    fireEvent.click(within(drawer).getByTestId("inspector-tab-voice"));
    const voiceTable = await within(drawer).findByTestId("shared-table-voice");
    expect(voiceTable.querySelector("thead")).not.toBeNull();
    expect(within(voiceTable).getByText("时长 / 转写")).toBeInTheDocument();
    expect(within(voiceTable).getByText("Ship PR 3 today")).toBeInTheDocument();

    // Music table
    fireEvent.click(within(drawer).getByTestId("inspector-tab-music"));
    const musicTable = await within(drawer).findByTestId("shared-table-music");
    expect(musicTable.querySelector("thead")).not.toBeNull();
    expect(within(musicTable).getByText("曲目 / 艺术家")).toBeInTheDocument();
    expect(within(musicTable).getByText("Midnight Drive")).toBeInTheDocument();

    // Collapse back via button click
    fireEvent.click(within(drawer).getByTestId("inspector-expand-btn"));
    expect(drawer).toHaveAttribute("data-inspector-expanded", "false");
    expect(within(drawer).queryByRole("table")).toBeNull();

    // Expand again and collapse back via Escape key
    fireEvent.click(within(drawer).getByTestId("inspector-expand-btn"));
    expect(drawer).toHaveAttribute("data-inspector-expanded", "true");
    fireEvent.keyDown(document, { key: "Escape" });
    expect(drawer).toHaveAttribute("data-inspector-expanded", "false");
  });

  it("4. Cmd+F opens left subnav with [current session ×] chip, never calls search.chat when empty, combines kind+pinned chips, and renders human topicTitle (never bare topic:xxx)", async () => {
    const pinnedFileHit: Message = {
      id: "701",
      sessionID: engGroupSession.id,
      subsessionID: "topic:42",
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-26T14:30:00Z",
      type: "file",
      content: "Release checklist v2.pdf",
      payload: { telegram: { senderUsername: "alice_dev", pinned: true } },
    };

    const pinnedFileHit2: Message = {
      id: "650",
      sessionID: engGroupSession.id,
      senderID: "2002",
      senderName: "Bob",
      time: "2026-12-25T11:00:00Z",
      type: "file",
      content: "Older release note.pdf",
      payload: { telegram: { senderUsername: "bob_ops", pinned: true } },
    };

    const env = setupPR3Env({
      sessions: [engGroupSession],
      topicsBySession: { [engGroupSession.id]: [releaseTopic] },
      messagesBySession: { [engGroupSession.id]: [] },
      searchChatImpl: async (args) => {
        if (args.kind === "files" && args.pinned === true) {
          if (args.offsetID === 701) {
            return {
              items: [{ message: pinnedFileHit2 }],
              hasMore: false,
              totalCount: 2,
              source: "upstream",
            };
          }
          return {
            items: [{ message: pinnedFileHit, topicTitle: "发布计划" }],
            hasMore: true,
            nextOffsetID: 701,
            totalCount: 2,
            source: "upstream",
          };
        }
        return { items: [], hasMore: false, source: "upstream" };
      },
      initialContext: {
        sessionID: engGroupSession.id,
        subnav: { docked: true, open: false },
      },
    });

    renderApp();
    await waitFor(() => {
      expect(env.apiGet).toHaveBeenCalledWith("/sessions/{sessionID}/messages", expect.anything());
    });

    // Press Cmd+F -> opens subnav, focuses left search input with [Engineering Core ×] scope chip
    fireEvent.keyDown(window, { key: "f", metaKey: true });

    const searchPane = await screen.findByTestId("in-session-search");
    expect(env.setSubnavOpen).toHaveBeenCalledWith(true);
    expect(within(searchPane).getByTestId("inchat-scope-chip")).toHaveTextContent("Engineering Core");
    expect(document.activeElement).toBe(within(searchPane).getByTestId("inchat-search-input"));

    // Empty filters + empty query MUST NOT invoke search.chat
    expect(within(searchPane).getByTestId("inchat-empty-prompt")).toBeInTheDocument();
    expect(env.call.mock.calls.filter(([n]) => n === "search.chat")).toHaveLength(0);

    // Combine kind="files" + pinned=true chips
    fireEvent.click(within(searchPane).getByTestId("inchat-filter-kind-btn"));
    fireEvent.click(within(searchPane).getByTestId("inchat-kind-option-files"));
    fireEvent.click(within(searchPane).getByTestId("inchat-filter-pinned-btn"));

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith(
        "search.chat",
        expect.objectContaining({
          sessionID: engGroupSession.id,
          kind: "files",
          pinned: true,
        }),
      );
    });

    // Hit renders sender + @username + snippet + human-readable topicTitle pill (NEVER bare "topic:42")
    const hitEl = await within(searchPane).findByTestId("inchat-hit-701");
    expect(within(hitEl).getByText("Alice")).toBeInTheDocument();
    expect(within(hitEl).getByText("@alice_dev")).toBeInTheDocument();
    expect(within(hitEl).getByText("Release checklist v2.pdf")).toBeInTheDocument();
    expect(within(hitEl).getByTestId("search-hit-topic-701")).toHaveTextContent("发布计划");
    expect(hitEl.textContent).not.toContain("topic:42");

    // Pagination via numeric nextOffsetID (matches Go int64 offsetID)
    fireEvent.click(within(searchPane).getByTestId("inchat-search-load-more"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith(
        "search.chat",
        expect.objectContaining({
          sessionID: engGroupSession.id,
          kind: "files",
          pinned: true,
          offsetID: 701,
        }),
      );
    });
    expect(await within(searchPane).findByTestId("inchat-hit-650")).toBeInTheDocument();
  });

  it("5. removing [current session ×] chip switches to global search keeping query, discovers @public_news via peer.search_public, and opens preview session with '加入' bottom bar", async () => {
    const publicPreviewSession: Session = {
      id: "-100888999",
      name: "Public News Daily",
      content: "Breaking updates",
      payload: {
        telegram: {
          chatType: "channel",
          username: "public_news",
          membership: "preview",
          canPost: false,
          memberCount: 12000,
        },
      },
    };

    const env = setupPR3Env({
      sessions: [engGroupSession],
      messagesBySession: { [engGroupSession.id]: [] },
      searchChatImpl: async () => ({ items: [], hasMore: false, source: "upstream" }),
      searchPublicImpl: async () => ({
        items: [
          {
            peerID: "-100888999",
            peerKind: "channel",
            title: "Public News Daily",
            username: "public_news",
            memberCount: 12000,
            alreadyJoined: false,
          },
        ],
      }),
      resolvePeerImpl: async () => {
        env.addExtraSession(publicPreviewSession);
        return {
          sessionID: publicPreviewSession.id,
          chatType: "channel",
          title: publicPreviewSession.name!,
          username: "public_news",
        };
      },
      initialContext: { sessionID: engGroupSession.id },
    });

    renderApp();
    await waitFor(() => {
      expect(env.apiGet).toHaveBeenCalledWith("/sessions/{sessionID}/messages", expect.anything());
    });

    // Enter scoped in-chat search and type @public_news
    fireEvent.keyDown(window, { key: "f", metaKey: true });
    const searchPane = await screen.findByTestId("in-session-search");
    fireEvent.change(within(searchPane).getByTestId("inchat-search-input"), {
      target: { value: "@public_news" },
    });

    // Click × on [Engineering Core ×] scope chip -> switches to global search keeping "@public_news"
    fireEvent.click(within(searchPane).getByTestId("inchat-scope-remove-btn"));

    const globalSidebar = await screen.findByTestId("search-sidebar");
    expect(within(globalSidebar).getByTestId("global-search-input")).toHaveValue("@public_news");

    // Calls peer.search_public and displays "公开发现 (@username)" section
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.search_public", {
        query: "@public_news",
        limit: 10,
      });
    });

    const publicSection = await within(globalSidebar).findByTestId("public-search-section");
    expect(publicSection).toHaveTextContent("公开发现 (@username)");
    const publicBtn = within(publicSection).getByTestId("public-peer-item--100888999");
    expect(publicBtn).toHaveTextContent("Public News Daily");
    expect(publicBtn).toHaveTextContent("@public_news");

    // Clicking unjoined public channel calls peer.resolve and opens preview session with "加入" bottom bar
    fireEvent.click(publicBtn);
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.resolve", { query: "@public_news" });
    });

    const previewFooter = await screen.findByTestId("membership-preview-footer");
    expect(within(previewFooter).getByTestId("membership-join-btn")).toHaveTextContent("加入");
  });

  it("6. Voice '转文字' handles (a) pending -> live message.updated transcript, (b) sync done + trialRemaining, and (c) structured quota & premium error codes", async () => {
    const voicePendingMsg: Message = {
      id: "801",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-27T09:01:00Z",
      type: "voice",
      content: "",
      media: [{ type: "voice", url: "media://voice_801", durationMs: 11_000 }],
    };
    const voiceDoneMsg: Message = {
      id: "802",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-27T09:02:00Z",
      type: "voice",
      content: "",
      media: [{ type: "voice", url: "media://voice_802", durationMs: 9_000 }],
    };
    const voiceQuotaMsg: Message = {
      id: "803",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-27T09:03:00Z",
      type: "voice",
      content: "",
      media: [{ type: "voice", url: "media://voice_803", durationMs: 8_000 }],
    };
    const videoNotePremiumMsg: Message = {
      id: "804",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-27T09:04:00Z",
      type: "video",
      content: "",
      media: [{ type: "video", url: "media://vn_804", durationMs: 6_000 }],
      payload: { telegram: { isVideoNote: true } },
    };

    const env = setupPR3Env({
      sessions: [engGroupSession],
      messagesBySession: {
        [engGroupSession.id]: [voicePendingMsg, voiceDoneMsg, voiceQuotaMsg, videoNotePremiumMsg],
      },
      transcribeAudioImpl: async (args) => {
        if (args.messageID === "801") {
          return { status: "pending" };
        }
        if (args.messageID === "802") {
          return { status: "done", text: "Immediate sync transcript", trialRemaining: 2 };
        }
        if (args.messageID === "803") {
          throw {
            status: 429,
            code: "common.resource_exhausted",
            message: "quota",
            data: { errorCode: "telegram.transcribe_quota_exceeded" },
          };
        }
        throw {
          status: 403,
          code: "common.permission_denied",
          message: "premium",
          data: { errorCode: "telegram.premium_required" },
        };
      },
      initialContext: { sessionID: engGroupSession.id },
    });

    renderApp();
    expect(await screen.findByTestId("msg-transcribe-btn-801")).toBeInTheDocument();

    // (a) Pending -> renders "转写中..." -> live message.updated arrives with payload.transcript
    fireEvent.click(screen.getByTestId("msg-transcribe-btn-801"));
    expect(await screen.findByTestId("msg-transcribe-pending-801")).toHaveTextContent("转写中...");

    env.emitEvent({
      type: "message.updated",
      data: {
        ...voicePendingMsg,
        channelID: "user:987654321",
        payload: { transcript: "Live async transcript completed" },
      },
    });
    expect(await screen.findByText("Live async transcript completed")).toBeInTheDocument();
    expect(screen.queryByTestId("msg-transcribe-pending-801")).toBeNull();

    // (b) Sync done + trialRemaining
    fireEvent.click(screen.getByTestId("msg-transcribe-btn-802"));
    expect(await screen.findByText("Immediate sync transcript")).toBeInTheDocument();
    expect(screen.getByTestId("msg-transcribe-trials-802")).toHaveTextContent("本周剩余 2 次免费转写");

    // (c) Structured telegram.transcribe_quota_exceeded
    fireEvent.click(screen.getByTestId("msg-transcribe-btn-803"));
    expect(await screen.findByTestId("msg-transcribe-error-803")).toHaveTextContent(
      "本周免费语音转写次数已用完",
    );

    // (d) Structured telegram.premium_required on round video_note
    fireEvent.click(screen.getByTestId("msg-transcribe-btn-804"));
    expect(await screen.findByTestId("msg-transcribe-error-804")).toHaveTextContent(
      "需要 Telegram Premium 才能使用语音转写",
    );
  });

  it("7. Bot and offline/backup modes display honest scope notices and NEVER call peer.search_public or audio.transcribe", async () => {
    const voiceMsg: Message = {
      id: "901",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-27T09:00:00Z",
      type: "voice",
      content: "",
      media: [{ type: "voice", url: "media://voice_901", durationMs: 5_000 }],
    };

    // Part A: Bot account
    const botEnv = setupPR3Env({
      channel: channelBotFixture,
      sessions: [engGroupSession],
      messagesBySession: { [engGroupSession.id]: [voiceMsg] },
      sharedCountsImpl: async () => ({
        counts: { files: { count: 1 } },
        scope: "local_since_join",
      }),
      sharedMediaImpl: async () => ({
        items: [
          {
            id: "902",
            sessionID: engGroupSession.id,
            senderID: "2001",
            senderName: "Alice",
            time: "2026-12-27T09:05:00Z",
            type: "file",
            content: "bot-report.csv",
            media: [{ type: "file", url: "media://file_902", name: "bot-report.csv", size: 1024 }],
          },
        ],
        hasMore: false,
        scope: "local_since_join",
      }),
      initialContext: { sessionID: engGroupSession.id },
    });

    const firstRender = renderApp();
    expect(await screen.findByLabelText("Play voice message")).toBeInTheDocument();

    // Voice transcribe button MUST NOT appear in Bot mode
    expect(screen.queryByTestId("msg-transcribe-btn-901")).toBeNull();

    // Open Inspector -> Files tab shows honest Bot scope notice
    botEnv.emitAction({ kind: "action", id: "info" });
    const botDrawer = await screen.findByTestId("detail-drawer");
    fireEvent.click(await within(botDrawer).findByTestId("inspector-tab-files"));
    expect(await within(botDrawer).findByTestId("shared-media-scope-notice")).toHaveTextContent(
      "仅包含 Bot 加入后收到的内容",
    );

    // Open Cmd+F -> remove scope chip -> type @public_news -> NEVER calls peer.search_public in Bot mode
    fireEvent.keyDown(window, { key: "f", metaKey: true });
    const botSearch = await screen.findByTestId("in-session-search");
    fireEvent.change(within(botSearch).getByTestId("inchat-search-input"), {
      target: { value: "@public_news" },
    });
    fireEvent.click(within(botSearch).getByTestId("inchat-scope-remove-btn"));
    await screen.findByTestId("search-sidebar");

    expect(botEnv.call.mock.calls.filter(([n]) => n === "peer.search_public")).toHaveLength(0);
    expect(botEnv.call.mock.calls.filter(([n]) => n === "audio.transcribe")).toHaveLength(0);
    firstRender.unmount();

    // Part B: Offline User account (connectionState="proxy_error")
    const offlineChannel: Channel = {
      ...channelUserFixture,
      payload: {
        telegram: {
          ...channelUserFixture.payload!.telegram!,
          connectionState: "proxy_error",
        },
      },
    };
    const offlineEnv = setupPR3Env({
      channel: offlineChannel,
      sessions: [engGroupSession],
      messagesBySession: { [engGroupSession.id]: [voiceMsg] },
      sharedCountsImpl: async () => ({
        counts: { files: { count: 1 } },
        scope: "local_cached",
      }),
      sharedMediaImpl: async () => ({
        items: [],
        hasMore: false,
        scope: "local_cached",
      }),
      initialContext: { sessionID: engGroupSession.id },
    });

    const secondRender = renderApp();
    expect(await screen.findByLabelText("Play voice message")).toBeInTheDocument();
    expect(screen.queryByTestId("msg-transcribe-btn-901")).toBeNull();

    offlineEnv.emitAction({ kind: "action", id: "info" });
    const offlineDrawer = await screen.findByTestId("detail-drawer");
    fireEvent.click(await within(offlineDrawer).findByTestId("inspector-tab-files"));
    expect(await within(offlineDrawer).findByTestId("shared-media-scope-notice")).toHaveTextContent(
      "离线模式：仅显示本地缓存内容",
    );

    // Open Cmd+F -> remove scope chip -> type @public_news -> NEVER calls peer.search_public when offline
    fireEvent.keyDown(window, { key: "f", metaKey: true });
    const offlineSearch = await screen.findByTestId("in-session-search");
    fireEvent.change(within(offlineSearch).getByTestId("inchat-search-input"), {
      target: { value: "@public_news" },
    });
    fireEvent.click(within(offlineSearch).getByTestId("inchat-scope-remove-btn"));
    await screen.findByTestId("search-sidebar");
    await new Promise((r) => setTimeout(r, 180));
    expect(offlineEnv.call.mock.calls.filter(([n]) => n === "peer.search_public")).toHaveLength(0);
    expect(offlineEnv.call.mock.calls.filter(([n]) => n === "audio.transcribe")).toHaveLength(0);
    secondRender.unmount();

    // Part C: Backup mode (fromBackup=true)
    const backupEnv = setupPR3Env({
      sessions: [engGroupSession],
      messagesBySession: { [engGroupSession.id]: [voiceMsg] },
      fromBackup: true,
      initialContext: { sessionID: engGroupSession.id },
    });

    renderApp();
    expect(await screen.findByLabelText("Play voice message")).toBeInTheDocument();
    expect(screen.queryByTestId("msg-transcribe-btn-901")).toBeNull();

    backupEnv.emitAction({ kind: "action", id: "info" });
    const backupDrawer = await screen.findByTestId("detail-drawer");
    expect(await within(backupDrawer).findByTestId("shared-media-scope-notice")).toHaveTextContent(
      "离线模式：仅显示本地缓存内容",
    );
    expect(backupEnv.call.mock.calls.filter(([n]) => n === "peer.search_public")).toHaveLength(0);
    expect(backupEnv.call.mock.calls.filter(([n]) => n === "audio.transcribe")).toHaveLength(0);
  });

  it("8. M1 regression: isolates live transcripts by sessionID:messageID and resolves pending async transcription inside drilled-down member DM", async () => {
    const groupVoice801: Message = {
      id: "801",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-27T09:00:00Z",
      type: "voice",
      content: "",
      media: [{ type: "voice", url: "media://group_voice_801", durationMs: 10_000 }],
    };
    const dmVoice801: Message = {
      id: "801",
      sessionID: "2001",
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-26T09:00:00Z",
      type: "voice",
      content: "",
      media: [{ type: "voice", url: "media://dm_voice_801", durationMs: 7_000 }],
    };
    const dmVoice812: Message = {
      id: "812",
      sessionID: "2001",
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-26T10:00:00Z",
      type: "voice",
      content: "",
      media: [{ type: "voice", url: "media://dm_voice_812", durationMs: 9_000 }],
    };

    const env = setupPR3Env({
      sessions: [engGroupSession],
      messagesBySession: { [engGroupSession.id]: [groupVoice801] },
      groupMembersImpl: async () => ({
        members: [{ userID: "2001", name: "Alice", username: "alice_dev", role: "member" }],
        totalCount: 1,
        hasMore: false,
      }),
      peerProfileImpl: async (args) => {
        if (args.peerID === "2001") {
          return {
            peerID: "2001",
            peerKind: "user",
            title: "Alice",
            username: "alice_dev",
            hasDirectSession: true,
            muted: false,
          };
        }
        return {
          peerID: engGroupSession.id,
          peerKind: "supergroup",
          title: engGroupSession.name!,
          username: "eng_core",
          muted: false,
          memberCount: 42,
          canViewMembers: true,
        };
      },
      sharedCountsImpl: async (args) => {
        if (args.sessionID === "2001") {
          return { counts: { voice: { count: 2 } }, scope: "upstream" };
        }
        return { counts: { voice: { count: 1 } }, scope: "upstream" };
      },
      sharedMediaImpl: async (args) => {
        if (args.sessionID === "2001" && args.kind === "voice") {
          return { items: [dmVoice801, dmVoice812], hasMore: false, totalCount: 2, scope: "upstream" };
        }
        return { items: [groupVoice801], hasMore: false, totalCount: 1, scope: "upstream" };
      },
      transcribeAudioImpl: async (args) => {
        if (args.sessionID === "2001" && args.messageID === "812") {
          return { status: "pending" };
        }
        return { status: "done", text: "ok" };
      },
      initialContext: { sessionID: engGroupSession.id },
    });

    renderApp();
    expect(await screen.findByTestId("msg-transcribe-btn-801")).toBeInTheDocument();

    // Group receives live message.updated transcript "GROUP ONLY" for msg 801
    env.emitEvent({
      type: "message.updated",
      data: {
        ...groupVoice801,
        channelID: "user:987654321",
        payload: { transcript: "GROUP ONLY" },
      },
    });
    expect(await screen.findByText("GROUP ONLY")).toBeInTheDocument();

    // Open Group Inspector -> drill into member Alice (2001) -> Voice tab
    env.emitAction({ kind: "action", id: "info" });
    const drawer = await screen.findByTestId("detail-drawer");
    fireEvent.click(await within(drawer).findByTestId("inspector-member-2001"));
    fireEvent.click(await within(drawer).findByTestId("inspector-tab-voice"));

    const dmRow801 = await within(drawer).findByTestId("shared-item-801");
    expect(dmRow801.textContent).not.toContain("GROUP ONLY");
    expect(within(dmRow801).getByTestId("msg-transcribe-btn-801")).toBeInTheDocument();

    // Click "转文字" on DM msg 812 (pending), then emit message.updated for session 2001 msg 812
    const dmRow812 = within(drawer).getByTestId("shared-item-812");
    fireEvent.click(within(dmRow812).getByTestId("msg-transcribe-btn-812"));
    expect(await within(dmRow812).findByTestId("msg-transcribe-pending-812")).toHaveTextContent("转写中...");

    env.emitEvent({
      type: "message.updated",
      data: {
        ...dmVoice812,
        channelID: "user:987654321",
        payload: { transcript: "DM 812 async finished" },
      },
    });

    expect(await within(dmRow812).findByText("DM 812 async finished")).toBeInTheDocument();
    expect(within(dmRow812).queryByTestId("msg-transcribe-pending-812")).toBeNull();
    // Group 801 still has "GROUP ONLY" and DM 801 still does NOT have "GROUP ONLY"
    expect(dmRow801.textContent).not.toContain("GROUP ONLY");
  });

  it("9. M2 regression: keeps '继续查找更早消息' button visible when first combined search.chat batch returns empty items with hasMore=true and nextOffsetID", async () => {
    const olderHit874: Message = {
      id: "874",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-18T10:00:00Z",
      type: "file",
      content: "older-pinned-spec.pdf",
      payload: { telegram: { pinned: true } },
    };

    const env = setupPR3Env({
      sessions: [engGroupSession],
      messagesBySession: { [engGroupSession.id]: [] },
      searchChatImpl: async (args) => {
        if (args.offsetID === 876) {
          return {
            items: [{ message: olderHit874 }],
            hasMore: false,
            source: "upstream",
          };
        }
        return {
          items: [],
          hasMore: true,
          nextOffsetID: 876,
          source: "upstream",
        };
      },
      initialContext: { sessionID: engGroupSession.id },
    });

    renderApp();
    await waitFor(() => {
      expect(env.apiGet).toHaveBeenCalledWith("/sessions/{sessionID}/messages", expect.anything());
    });

    fireEvent.keyDown(window, { key: "f", metaKey: true });
    const searchPane = await screen.findByTestId("in-session-search");
    fireEvent.click(within(searchPane).getByTestId("inchat-filter-kind-btn"));
    fireEvent.click(within(searchPane).getByTestId("inchat-kind-option-files"));
    fireEvent.click(within(searchPane).getByTestId("inchat-filter-pinned-btn"));

    // Empty page with hasMore=true MUST display honest notice + Continue/Load More button (NOT dead-end empty!)
    expect(await within(searchPane).findByTestId("inchat-empty-page-has-more")).toHaveTextContent(
      "前几页暂未命中，仍有更早消息",
    );
    const loadMoreBtn = within(searchPane).getByTestId("inchat-search-load-more");
    expect(loadMoreBtn).toHaveTextContent("继续查找更早消息");

    fireEvent.click(loadMoreBtn);
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith(
        "search.chat",
        expect.objectContaining({
          sessionID: engGroupSession.id,
          kind: "files",
          pinned: true,
          offsetID: 876,
        }),
      );
    });
    expect(await within(searchPane).findByTestId("inchat-hit-874")).toHaveTextContent("older-pinned-spec.pdf");
  });

  it("10. M3 regression: falls back to host searchMessages (with sessionID & subsessionID) in fromBackup=true mode and on channel.offline error", async () => {
    const backupHit: Message = {
      id: "612",
      sessionID: engGroupSession.id,
      subsessionID: "topic:42",
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-20T08:00:00Z",
      type: "text",
      content: "release readiness checklist",
    };

    // Case A: Morning host backup mode (fromBackup=true)
    const backupEnv = setupPR3Env({
      sessions: [engGroupSession],
      topicsBySession: { [engGroupSession.id]: [releaseTopic] },
      messagesBySession: { [engGroupSession.id]: [backupHit] },
      fromBackup: true,
      searchMessagesImpl: async () => [backupHit],
      initialContext: {
        sessionID: engGroupSession.id,
        params: { subsessionID: "topic:42" },
      },
    });

    const first = renderApp();
    expect(await screen.findByText("release readiness checklist")).toBeInTheDocument();

    fireEvent.keyDown(window, { key: "f", metaKey: true });
    const backupSearch = await screen.findByTestId("in-session-search");
    expect(within(backupSearch).getByTestId("inchat-backup-notice")).toHaveTextContent("仅支持关键词搜索");
    expect(within(backupSearch).queryByTestId("inchat-filter-chips")).toBeNull();

    fireEvent.change(within(backupSearch).getByTestId("inchat-search-input"), {
      target: { value: "release" },
    });

    await waitFor(() => {
      expect(backupEnv.apiGet).toHaveBeenCalledWith(
        "/messages/search",
        expect.objectContaining({
          query: expect.objectContaining({
            sessionID: engGroupSession.id,
            subsessionID: "topic:42",
            keyword: "release",
          }),
        }),
      );
    });
    expect(backupEnv.call.mock.calls.filter(([n]) => n === "search.chat")).toHaveLength(0);
    const hitA = await within(backupSearch).findByTestId("inchat-hit-612");
    fireEvent.click(hitA);
    expect(backupEnv.setRoute).toHaveBeenCalledWith(
      expect.objectContaining({
        sessionID: engGroupSession.id,
        messageID: "612",
        params: { subsessionID: "topic:42" },
      }),
      { replace: false },
    );
    first.unmount();

    // Case B: Non-backup where search.chat rejects with structured channel.offline
    const offlineErrEnv = setupPR3Env({
      sessions: [engGroupSession],
      topicsBySession: { [engGroupSession.id]: [releaseTopic] },
      messagesBySession: { [engGroupSession.id]: [backupHit] },
      searchChatImpl: async () => {
        throw { status: 503, code: "channel.offline", message: "Channel is offline or not ready." };
      },
      searchMessagesImpl: async () => [backupHit],
      initialContext: {
        sessionID: engGroupSession.id,
        params: { subsessionID: "topic:42" },
      },
    });

    renderApp();
    expect(await screen.findByText("release readiness checklist")).toBeInTheDocument();

    fireEvent.keyDown(window, { key: "f", metaKey: true });
    const fallbackSearch = await screen.findByTestId("in-session-search");
    fireEvent.change(within(fallbackSearch).getByTestId("inchat-search-input"), {
      target: { value: "release" },
    });

    await waitFor(() => {
      expect(offlineErrEnv.apiGet).toHaveBeenCalledWith(
        "/messages/search",
        expect.objectContaining({
          query: expect.objectContaining({
            sessionID: engGroupSession.id,
            subsessionID: "topic:42",
            keyword: "release",
          }),
        }),
      );
    });
    expect(await within(fallbackSearch).findByTestId("inchat-hit-612")).toBeInTheDocument();

    // Case C (R2-M1): Combined filters (files + pinned) + channel.offline MUST NOT fall back to plain keyword backup search
    const prevSearchCalls = offlineErrEnv.apiGet.mock.calls.filter(([p]) => p === "/messages/search").length;
    fireEvent.click(within(fallbackSearch).getByTestId("inchat-filter-kind-btn"));
    fireEvent.click(within(fallbackSearch).getByTestId("inchat-kind-option-files"));
    fireEvent.click(within(fallbackSearch).getByTestId("inchat-filter-pinned-btn"));

    await waitFor(() => {
      expect(within(fallbackSearch).getByText(/Channel is offline or not ready\./)).toBeInTheDocument();
    });
    expect(within(fallbackSearch).queryByTestId("inchat-hit-612")).toBeNull();
    expect(
      offlineErrEnv.apiGet.mock.calls.filter(([p]) => p === "/messages/search").length,
    ).toBe(prevSearchCalls);
  });

  it("11. M5 regression: never renders video/MP4 URLs without thumbnails as <img> tags in Media/Videos/GIF tabs while preserving raw media:// Lightbox ref", async () => {
    const rawVideoNoThumb: Message = {
      id: "551",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-22T10:00:00Z",
      type: "video",
      content: "Screencast",
      media: [{ type: "video", url: "media://file_vid.m4v", durationMs: 22_000, name: "clip.m4v" }],
    };
    const rawGifNoThumb: Message = {
      id: "552",
      sessionID: engGroupSession.id,
      senderID: "2002",
      senderName: "Bob",
      time: "2026-12-22T11:00:00Z",
      type: "video",
      content: "Reaction GIF",
      media: [{ type: "animation", url: "media://file_gif.mp4", name: "wave.mp4" }],
      payload: { telegram: { isAnimation: true } },
    };

    const env = setupPR3Env({
      sessions: [engGroupSession],
      messagesBySession: { [engGroupSession.id]: [] },
      sharedCountsImpl: async () => ({
        counts: { media: { count: 1 }, gifs: { count: 1 } },
        scope: "upstream",
      }),
      sharedMediaImpl: async (args) => {
        if (args.kind === "media" || args.kind === "videos") {
          return { items: [rawVideoNoThumb], hasMore: false, scope: "upstream" };
        }
        if (args.kind === "gifs") {
          return { items: [rawGifNoThumb], hasMore: false, scope: "upstream" };
        }
        return { items: [], hasMore: false, scope: "upstream" };
      },
      initialContext: { sessionID: engGroupSession.id },
    });

    const { container } = renderApp();
    await waitFor(() => {
      expect(env.apiGet).toHaveBeenCalledWith("/sessions/{sessionID}/messages", expect.anything());
    });

    env.emitAction({ kind: "action", id: "info" });
    const drawer = await screen.findByTestId("detail-drawer");

    // Media ("全部") tab: zero <img src*="file_vid.m4v"> and ZERO <video> nodes (static video card, SPEC §3.2 S-8)
    fireEvent.click(await within(drawer).findByTestId("inspector-tab-media"));
    const mediaCell = await within(drawer).findByTestId("shared-item-551");
    expect(mediaCell.querySelectorAll('img[src*="file_vid.m4v"]')).toHaveLength(0);
    expect(mediaCell.querySelectorAll("video")).toHaveLength(0);
    expect(within(mediaCell).getByTestId("shared-video-fallback-card")).toBeInTheDocument();

    // Videos sub-filter: zero <img src*="file_vid.m4v">, click opens Lightbox with raw media://file_vid.m4v
    fireEvent.click(within(drawer).getByTestId("shared-media-subfilter-videos"));
    const vidCell = await within(drawer).findByTestId("shared-item-551");
    expect(vidCell.querySelectorAll('img[src*="file_vid.m4v"]')).toHaveLength(0);
    expect(vidCell.querySelectorAll("video")).toHaveLength(0);
    fireEvent.click(within(vidCell).getByTestId("shared-media-preview-551"));
    await waitFor(() => {
      const lb = container.querySelector("mk-lightbox") as MkLightboxElement | null;
      expect(lb?.open).toBe(true);
      expect(lb?.items?.[0]?.src).toBe("media://file_vid.m4v");
      expect(lb?.items?.[0]?.kind).toBe("video");
    });

    // GIFs tab: zero <img src*="file_gif.mp4"> and ZERO <video> nodes, click opens Lightbox with raw media://file_gif.mp4 (loop + muted)
    fireEvent.click(within(drawer).getByTestId("inspector-tab-gifs"));
    const gifCell = await within(drawer).findByTestId("shared-item-552");
    expect(gifCell.querySelectorAll('img[src*="file_gif.mp4"]')).toHaveLength(0);
    expect(gifCell.querySelectorAll("video")).toHaveLength(0);
    expect(within(gifCell).getByTestId("shared-video-fallback-card")).toBeInTheDocument();
    fireEvent.click(within(gifCell).getByTestId("shared-media-preview-552"));
    await waitFor(() => {
      const lb = container.querySelector("mk-lightbox") as MkLightboxElement | null;
      expect(lb?.open).toBe(true);
      expect(lb?.items?.[0]?.src).toBe("media://file_gif.mp4");
      expect(lb?.items?.[0]?.loop).toBe(true);
      expect(lb?.items?.[0]?.muted).toBe(true);
    });
  });

  it("12. M6 regression: extracts text_link entities without web preview and renders domain + clickable link in both L2 list and L3 table", async () => {
    const textLinkMsg: Message = {
      id: "661",
      sessionID: engGroupSession.id,
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-24T12:00:00Z",
      type: "text",
      content: "Read here",
      payload: {
        telegram: {
          entities: [
            { type: "text_link", offset: 0, length: 9, url: "https://example.com/news" },
          ],
        },
      },
    };

    const env = setupPR3Env({
      sessions: [engGroupSession],
      messagesBySession: { [engGroupSession.id]: [] },
      sharedCountsImpl: async () => ({
        counts: { links: { count: 1 } },
        scope: "upstream",
      }),
      sharedMediaImpl: async (args) => {
        if (args.kind === "links") {
          return { items: [textLinkMsg], hasMore: false, scope: "upstream" };
        }
        return { items: [], hasMore: false, scope: "upstream" };
      },
      initialContext: { sessionID: engGroupSession.id },
    });

    renderApp();
    await waitFor(() => {
      expect(env.apiGet).toHaveBeenCalledWith("/sessions/{sessionID}/messages", expect.anything());
    });

    env.emitAction({ kind: "action", id: "info" });
    const drawer = await screen.findByTestId("detail-drawer");
    fireEvent.click(await within(drawer).findByTestId("inspector-tab-links"));

    // L2 card: renders host "example.com" and clickable anchor pointing to https://example.com/news
    const cardItem = await within(drawer).findByTestId("shared-item-661");
    expect(cardItem).toHaveTextContent("example.com");
    const l2Links = within(cardItem).getAllByRole("link");
    expect(l2Links.length).toBeGreaterThanOrEqual(1);
    expect(l2Links[0]).toHaveAttribute("href", "https://example.com/news");
    expect(l2Links[0]).toHaveAttribute("target", "_blank");
    expect(l2Links[0]).toHaveAttribute("rel", "noopener noreferrer");
    fireEvent.click(l2Links[0]);
    expect(env.openExternal).toHaveBeenCalledWith("https://example.com/news");

    // L3 expanded table: also renders host "example.com" and clickable link to https://example.com/news
    fireEvent.click(within(drawer).getByTestId("inspector-expand-btn"));
    const linksTable = await within(drawer).findByTestId("shared-table-links");
    const tableRow = within(linksTable).getByTestId("shared-item-661");
    expect(tableRow).toHaveTextContent("example.com");
    const l3Links = within(tableRow).getAllByRole("link");
    expect(l3Links[0]).toHaveAttribute("href", "https://example.com/news");
    fireEvent.click(l3Links[0]);
    expect(env.openExternal).toHaveBeenCalledTimes(2);
  });

  it("13. M7 regression: hides empty '共同群组' tab on User DM when commonChatsCount is omitted and common_groups returns [], auto-selecting '文件'", async () => {
    const dmSession: Session = {
      id: "2001",
      name: "Alice",
      contactID: "2001",
      content: "Sent a file",
      payload: {
        telegram: {
          chatType: "private",
          username: "alice_dev",
          membership: "joined",
          canPost: true,
        },
      },
    };
    const dmFileMsg: Message = {
      id: "771",
      sessionID: "2001",
      senderID: "2001",
      senderName: "Alice",
      time: "2026-12-27T08:00:00Z",
      type: "file",
      content: "Here is the invoice",
      media: [{ type: "file", url: "media://file_771", name: "invoice.pdf", size: 4096 }],
    };

    const env = setupPR3Env({
      sessions: [dmSession],
      messagesBySession: { [dmSession.id]: [dmFileMsg] },
      peerProfileImpl: async () => ({
        peerID: "2001",
        peerKind: "user",
        title: "Alice",
        username: "alice_dev",
        muted: false,
        // commonChatsCount intentionally omitted (Go omitempty when 0)
      }),
      commonGroupsImpl: async () => ({ groups: [], hasMore: false }),
      sharedCountsImpl: async () => ({
        counts: { files: { count: 1 } },
        scope: "upstream",
      }),
      sharedMediaImpl: async (args) => {
        if (args.kind === "files") {
          return { items: [dmFileMsg], hasMore: false, scope: "upstream" };
        }
        return { items: [], hasMore: false, scope: "upstream" };
      },
      initialContext: { sessionID: dmSession.id },
    });

    renderApp();
    expect(await screen.findByText("invoice.pdf")).toBeInTheDocument();

    env.emitAction({ kind: "action", id: "info" });
    const drawer = await screen.findByTestId("detail-drawer");

    // "共同群组" tab MUST NOT be rendered; "文件" tab MUST be active by default
    const filesTab = await within(drawer).findByTestId("inspector-tab-files");
    expect(filesTab).toHaveAttribute("aria-selected", "true");
    expect(within(drawer).queryByTestId("inspector-tab-common")).toBeNull();
    expect(await within(drawer).findByTestId("shared-item-771")).toHaveTextContent("invoice.pdf");
  });
});
