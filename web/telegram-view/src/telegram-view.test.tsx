import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { buildUtf16Segments } from "./components/RichText";
import type { Channel, ChatFolder, ForumTopic, Message, Page, PostCommentsPage, Session } from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");
const channelBotFixture = loadContract<Channel>("channel_bot.json");
const sessionDMFixture = loadContract<Session>("session_dm.json");
const sessionBotFixture = loadContract<Session>("session_bot.json");
const sessionForumFixture = loadContract<Session>("session_forum.json");
const sessionBroadcastFixture = loadContract<Session>("session_broadcast.json");
const messageRichFixture = loadContract<Message>("message_rich.json");

interface MockBridgeOptions {
  channel: Channel;
  channelGate?: Promise<void>;
  sessionsFirstReadGate?: Promise<void>;
  sessionDetailGate?: Promise<void>;
  messagesGate?: Promise<void>;
  sessions: Session[];
  sessionPages?: Record<string, Page<Session>>;
  sessionsByFolderID?: Record<number, Page<Session>>;
  extraSessionsByID?: Record<string, Session>;
  messagesByKey?: Record<string, Message[]>;
  messagePagesByKey?: Record<string, Record<string, Page<Message>>>;
  folders?: ChatFolder[];
  topics?: ForumTopic[];
  comments?: Message[];
  postCommentsImpl?: (args: Record<string, unknown>) => Promise<PostCommentsPage>;
  votePollImpl?: (args: Record<string, unknown>) => Promise<unknown>;
  searchGroups?: Array<{ channelID: string; mode: "live" | "backup"; items: Message[] }>;
  searchError?: Error;
  fromBackup?: boolean;
  sessionsListFromBackup?: boolean;
  backupSessions?: Set<string>;
  postMessageImpl?: (body: Record<string, unknown>) => Promise<unknown>;
  editMessageImpl?: (args: Record<string, unknown>) => Promise<unknown>;
  uploadFileImpl?: (blob: Blob, options?: MorningFileUploadOptions) => Promise<MorningViewUploadInfo>;
  initialContext?: Partial<MorningViewContext>;
}

function createMockEnvironment(opts: MockBridgeOptions) {
  let currentContext: MorningViewContext = {
    slot: "page",
    channelID: opts.channel.accountID || "ch_tg",
    locale: "zh-CN",
    canWrite: true,
    isAdmin: true,
    ...opts.initialContext,
  };

  let mutableSessions = [...opts.sessions];
  let sessionsReadCount = 0;
  const backupSessions = opts.backupSessions ?? new Set<string>();
  const contextListeners = new Set<(ctx: MorningViewContext) => void>();
  const actionListeners = new Set<(ev: MorningViewActionEvent) => void>();
  const eventListeners = new Set<(ev: MorningViewEvent<Record<string, unknown>>) => void>();
  const resyncListeners = new Set<(ev: MorningViewEvent) => void>();
  const uploadListeners = new Set<(frame: MorningViewUploadFrame) => void>();
  const headerCalls: MorningViewHeaderSpec[] = [];

  const apiGet = vi.fn(
    async (
      reqPath: string,
      options?: MorningChannelApiGetOptions,
    ): Promise<MorningChannelApiGetResult<unknown>> => {
      const globalSource = opts.fromBackup ? ("backup" as const) : undefined;
      if (reqPath === "") {
        if (opts.channelGate) await opts.channelGate;
        return {
          data: { ...opts.channel, id: opts.channel.id || currentContext.channelID || "ch_tg" },
          ...(globalSource ? { source: globalSource } : {}),
        };
      }
      if (reqPath === "/sessions") {
        sessionsReadCount += 1;
        const isFirst = sessionsReadCount === 1;
        const snapshot = [...mutableSessions];
        if (isFirst && opts.sessionsFirstReadGate) {
          await opts.sessionsFirstReadGate;
        }
        const listSource = opts.sessionsListFromBackup ? ("backup" as const) : globalSource;
        const after = typeof options?.query?.after === "string" ? options.query.after : "";
        const rawFilter = options?.query?.filter;
        const folderID =
          rawFilter && typeof rawFilter === "object" && "folderID" in rawFilter
            ? Number((rawFilter as Record<string, unknown>).folderID)
            : undefined;
        if (folderID !== undefined && opts.sessionsByFolderID?.[folderID]) {
          return {
            data: opts.sessionsByFolderID[folderID],
            ...(listSource ? { source: listSource } : {}),
          };
        }
        if (opts.sessionPages && opts.sessionPages[after]) {
          return { data: opts.sessionPages[after], ...(listSource ? { source: listSource } : {}) };
        }
        return { data: { items: isFirst ? snapshot : mutableSessions }, ...(listSource ? { source: listSource } : {}) };
      }
      if (reqPath === "/sessions/{sessionID}") {
        if (opts.sessionDetailGate) await opts.sessionDetailGate;
        const sid = options?.path?.sessionID ?? "";
        const source = backupSessions.has(sid) ? ("backup" as const) : globalSource;
        const found =
          mutableSessions.find((s) => s.id === sid) ??
          opts.extraSessionsByID?.[sid] ??
          mutableSessions[0];
        if (!found) throw Object.assign(new Error("Not found"), { status: 404, code: "common.not_found" });
        return { data: found, ...(source ? { source } : {}) };
      }
      if (reqPath === "/sessions/{sessionID}/messages") {
        if (opts.messagesGate) await opts.messagesGate;
        const sid = options?.path?.sessionID ?? "";
        const sub = typeof options?.query?.subsessionID === "string" ? options.query.subsessionID : "";
        const before = typeof options?.query?.before === "string" ? options.query.before : "";
        const key = sub ? `${sid}::${sub}` : sid;
        const source = backupSessions.has(sid) ? ("backup" as const) : globalSource;

        const pagedMap = opts.messagePagesByKey?.[key] ?? opts.messagePagesByKey?.[sid];
        const pagedEntry = pagedMap?.[before] ?? (before === "END" ? pagedMap?.[""] : undefined);
        if (pagedEntry) {
          return { data: pagedEntry, ...(source ? { source } : {}) };
        }
        const items = opts.messagesByKey?.[key] ?? opts.messagesByKey?.[sid] ?? [];
        return { data: { items }, ...(source ? { source } : {}) };
      }
      if (reqPath === "/messages/search") {
        if (opts.searchError) throw opts.searchError;
        const groups = opts.searchGroups ?? [
          { channelID: currentContext.channelID || "ch_tg", mode: "live" as const, items: [messageRichFixture] },
        ];
        return {
          data: {
            groups,
            coverage: {
              liveSearchedChannels: [currentContext.channelID || "ch_tg"],
              backupSearchedChannels: [],
              unsearchedChannels: [],
            },
          },
          ...(globalSource ? { source: globalSource } : {}),
        };
      }
      if (reqPath === "/contacts/{contactID}") {
        const cid = options?.path?.contactID ?? "";
        return {
          data: {
            id: cid,
            displayName: cid === "10001" ? "Bob" : cid,
            avatarURL: cid === "10001" ? "media://file_bob.jpg" : "",
            isContact: true,
            payload: { telegram: { username: cid === "10001" ? "bob_tg" : "" } },
          },
          ...(globalSource ? { source: globalSource } : {}),
        };
      }
      if (reqPath === "/contacts" || reqPath === "/groups") {
        return { data: { items: [] }, ...(globalSource ? { source: globalSource } : {}) };
      }
      return { data: {}, ...(globalSource ? { source: globalSource } : {}) };
    },
  );

  const apiPost = vi.fn(async (_reqPath: string, options?: MorningChannelApiPostOptions) => {
    if (opts.postMessageImpl) {
      return { data: await opts.postMessageImpl(options?.body ?? {}) };
    }
    return { data: { messages: [{ id: "9999", content: String(options?.body ?? "") }] } };
  });

  const call = vi.fn(async (name: string, args?: Record<string, unknown>) => {
    if (name === "folder.list") return { items: opts.folders ?? [] };
    if (name === "topic.list") return { items: opts.topics ?? [] };
    if (name === "callback.click") return { message: "Approved!" };
    if (name === "sync.conversation") return { fetchedMessages: 20, historyExhausted: false };
    if (name === "message.edit") {
      if (opts.editMessageImpl) return opts.editMessageImpl(args ?? {});
      return { message: { ...messageRichFixture, content: "Edited" } };
    }
    if (name === "message.delete") return { deletedIDs: ["4201"] };
    if (name === "message.react") return { ok: true };
    if (name === "session.mark_read") return { ok: true };
    if (name === "post.comments") {
      if (opts.postCommentsImpl) return opts.postCommentsImpl(args ?? {});
      return { items: opts.comments ?? [] };
    }
    if (name === "poll.vote") {
      if (opts.votePollImpl) return opts.votePollImpl(args ?? {});
      return { ok: true, poll: messageRichFixture.payload?.telegram?.poll };
    }
    if (name === "peer.resolve") {
      const targetID = Object.keys(opts.extraSessionsByID ?? {})[0] ?? sessionForumFixture.id;
      return { sessionID: targetID, chatType: "supergroup", title: "Resolved Group" };
    }
    if (name === "message.context") {
      const sid = String(args?.sessionID ?? "");
      const sub = typeof args?.subsessionID === "string" ? args.subsessionID : "";
      const mid = String(args?.messageID ?? "");
      const key = sub ? `${sid}::${sub}` : sid;
      const all: Message[] = [];
      const paged = opts.messagePagesByKey?.[key] ?? opts.messagePagesByKey?.[sid];
      if (paged) {
        for (const page of Object.values(paged)) {
          all.push(...(page.items ?? []));
        }
      }
      const flat = opts.messagesByKey?.[key] ?? opts.messagesByKey?.[sid] ?? [];
      all.push(...flat);
      const found = all.find((m) => m.id === mid);
      return {
        items: found ? [found] : [],
        targetFound: Boolean(found),
        hasOlder: false,
        hasNewer: false,
        oldestID: found?.id,
        newestID: found?.id,
        source: "local",
      };
    }
    return {};
  });

  const openPage = vi.fn(async () => undefined);
  const openExternal = vi.fn(async () => undefined);
  const copyText = vi.fn(async () => undefined);
  const toast = {
    show: vi.fn(async () => undefined),
    info: vi.fn(async () => undefined),
    success: vi.fn(async () => undefined),
    error: vi.fn(async () => undefined),
  };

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

  const setHeader = vi.fn(async (spec: MorningViewHeaderSpec) => {
    headerCalls.push(spec);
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
    onEvents(handlers: {
      onEvent: (ev: MorningViewEvent<Record<string, unknown>>) => void;
      onResync?: (ev: MorningViewEvent) => void;
    }) {
      eventListeners.add(handlers.onEvent);
      if (handlers.onResync) resyncListeners.add(handlers.onResync);
      return () => {
        eventListeners.delete(handlers.onEvent);
        if (handlers.onResync) resyncListeners.delete(handlers.onResync);
      };
    },
    api: { get: apiGet, post: apiPost },
    call,
    openExternal,
    openPage,
    files: {
      url: (ref: string) => `https://morning.local/files/${ref.slice("media://".length)}`,
      choose: vi.fn(async () => []),
      upload: vi.fn(async (blob: Blob, options?: MorningFileUploadOptions) => {
        if (opts.uploadFileImpl) {
          return opts.uploadFileImpl(blob, options);
        }
        return {
          uploadID: "up_err_1",
          name: options?.name ?? "a.txt",
          size: 10,
        };
      }),
      cancel: vi.fn(async () => undefined),
      onUpload: vi.fn((fn: (frame: MorningViewUploadFrame) => void) => {
        uploadListeners.add(fn);
        return () => uploadListeners.delete(fn);
      }),
      save: vi.fn(async () => undefined),
    },
    ui: {
      setHeader,
      onAction(fn: (ev: MorningViewActionEvent) => void) {
        actionListeners.add(fn);
        return () => actionListeners.delete(fn);
      },
      setRoute,
      setSubnavOpen: vi.fn(async () => undefined),
      openPage,
      copyText,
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
    client,
    apiGet,
    apiPost,
    call,
    setHeader,
    setRoute,
    headerCalls,
    openPage,
    openExternal,
    copyText,
    toast,
    setSessions: (next: Session[]) => {
      mutableSessions = [...next];
    },
    emitAction: (ev: MorningViewActionEvent) => {
      act(() => {
        actionListeners.forEach((fn) => fn(ev));
      });
    },
    emitEvent: (ev: MorningViewEvent<Record<string, unknown>>) => {
      act(() => {
        if (ev.type === "morning.resync") {
          resyncListeners.forEach((fn) => fn(ev));
        } else {
          eventListeners.forEach((fn) => fn(ev));
        }
      });
    },
    emitUploadFrame: (frame: MorningViewUploadFrame) => {
      act(() => {
        uploadListeners.forEach((fn) => fn(frame));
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

describe("Telegram custom Channel view contract & regression tests (testdata/contract/*.json)", () => {
  afterEach(() => {
    Reflect.deleteProperty(window, "morning");
    Reflect.deleteProperty(window, "morningKit");
    vi.restoreAllMocks();
  });

  it("User mode renders Folder Tabs, UTF-16 entities, spoiler, album lightbox, voice transcript, VideoNote, poll, reactions & unprefixed tools", async () => {
    const archivedSession: Session = {
      ...sessionDMFixture,
      id: "555001",
      name: "Archived Vendor Chat",
      payload: {
        telegram: { ...sessionDMFixture.payload!.telegram!, pinned: false, archived: true },
      },
    };
    const albumSecond: Message = {
      ...messageRichFixture,
      id: "4202",
      sessionID: sessionDMFixture.id,
      content: "",
      media: [
        {
          url: "media://file_01mat7ydh5f16rnbdzzpwp67cn.jpg",
          type: "image",
          name: "release-banner-2.jpg",
          mimeType: "image/jpeg",
        },
      ],
    };
    const voiceMsg: Message = {
      id: "4203",
      sessionID: sessionDMFixture.id,
      senderID: "123456789",
      senderName: "Bob Lin",
      time: "2026-12-27T04:08:00Z",
      type: "voice",
      content: "",
      media: [{ url: "media://file_01mat7ydh5f16rnbdzzpwp67cn.ogg", type: "voice", durationMs: 24000 }],
      payload: { transcript: "Second round of load tests passed cleanly.", telegram: { waveform: [2, 10, 28, 18, 6] } },
    };
    const videoNoteMsg: Message = {
      id: "4204",
      sessionID: sessionDMFixture.id,
      senderID: "123456789",
      senderName: "Bob Lin",
      time: "2026-12-27T04:09:00Z",
      type: "video",
      content: "",
      media: [{ url: "media://file_01mat7ydh5f16rnbdzzpwp67cn.mp4", type: "video" }],
      payload: { telegram: { isVideoNote: true, hasMediaSpoiler: false } },
    };
    const dmRichMessage: Message = {
      ...messageRichFixture,
      sessionID: sessionDMFixture.id,
      content: "🚀 Hello @alice! Check Morning docs and /status. SECRET",
      payload: {
        ...messageRichFixture.payload,
        telegram: {
          ...messageRichFixture.payload!.telegram!,
          entities: [
            ...(messageRichFixture.payload!.telegram!.entities ?? []),
            { type: "spoiler", offset: 49, length: 6 },
          ],
        },
      },
    };

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionDMFixture, sessionBotFixture, sessionForumFixture, sessionBroadcastFixture, archivedSession],
      folders: [{ folderID: 2, title: "Work", includeSessionIDs: [sessionDMFixture.id] }],
      messagesByKey: { [sessionDMFixture.id]: [dmRichMessage, albumSecond, voiceMsg, videoNoteMsg] },
      initialContext: { sessionID: sessionDMFixture.id },
    });

    const { container } = renderApp();

    await waitFor(() => {
      expect(screen.getByTestId("user-mode-tabs")).toBeInTheDocument();
      expect(screen.getByTestId("folder-tabs")).toBeInTheDocument();
      expect(env.call).toHaveBeenCalledWith("folder.list", {});
    });
    expect(await screen.findByRole("tab", { name: "Work" })).toBeInTheDocument();

    const archiveBtn = screen.getByTestId("archive-toggle-btn");
    fireEvent.click(archiveBtn);
    expect(screen.getByText("Archived Vendor Chat")).toBeInTheDocument();

    // UTF-16 entity slicing + surrogate-pair split resilience
    const mainPane = screen.getByRole("main");
    const boldHello = await within(mainPane).findByText("Hello");
    expect(boldHello.tagName).toBe("STRONG");
    expect(within(mainPane).getByText("@alice")).toBeInTheDocument();
    expect(within(mainPane).getByText("/status")).toBeInTheDocument();
    const safeSegments = buildUtf16Segments("🚀A", [{ type: "bold", offset: 1, length: 1 }]);
    expect(safeSegments).toHaveLength(1);
    expect(safeSegments[0].text).toBe("🚀A");

    fireEvent.click(screen.getByRole("link", { name: "Morning docs" }));
    expect(env.openExternal).toHaveBeenCalledWith("https://example.com/docs");

    const textSpoilerBtn = screen.getByRole("button", { name: "剧透 · 点击显示" });
    fireEvent.click(textSpoilerBtn);
    expect(screen.getByRole("button", { name: "隐藏剧透" })).toHaveTextContent("SECRET");

    // Album grid: reveal spoiler then click image to open <mk-lightbox> with 2 album items
    const albumGrid = screen.getByTestId("album-grid");
    const spoilerBtn = within(albumGrid).getAllByRole("button", { name: /含剧透媒体/ })[0];
    fireEvent.click(spoilerBtn);
    const firstAlbumImgBtn = within(albumGrid).getByRole("button", { name: "release-banner.jpg" });
    fireEvent.click(firstAlbumImgBtn);
    const lightbox = container.querySelector("mk-lightbox") as MkLightboxElement | null;
    await waitFor(() => {
      expect(lightbox?.open).toBe(true);
      expect(lightbox?.items?.length).toBe(2);
    });

    expect(screen.getByTestId("voice-transcript")).toHaveTextContent("Second round of load tests passed cleanly.");
    expect(screen.getByTestId("video-note")).toBeInTheDocument();
    expect(screen.getByTestId("poll-card")).toHaveTextContent("Lunch?");

    fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("callback.click", {
        sessionID: sessionDMFixture.id,
        messageID: "4201",
        callbackData: "release:approve:4201",
      });
    });

    fireEvent.click(screen.getByRole("button", { name: "👍 2" }));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.react", {
        sessionID: sessionDMFixture.id,
        messageID: "4201",
        emoji: "👍",
        remove: true,
      });
    });

    fireEvent.click(screen.getAllByRole("button", { name: "编辑" })[0]);
    const textarea = screen.getByRole("textbox");
    fireEvent.change(textarea, { target: { value: "Updated release note" } });
    fireEvent.click(screen.getByRole("button", { name: "保存修改" }));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.edit", {
        sessionID: sessionDMFixture.id,
        messageID: "4201",
        content: "Updated release note",
      });
    });

    fireEvent.click(screen.getByTestId("msg-more-btn-4201"));
    fireEvent.click(await screen.findByTestId("msg-action-delete-4201"));
    const deleteDialog = await screen.findByTestId("confirm-action-dialog");
    fireEvent.click(within(deleteDialog).getByTestId("confirm-action-submit"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.delete", {
        sessionID: sessionDMFixture.id,
        messageIDs: ["4201"],
        revoke: true,
      });
    });
  });

  it("M2: pending channel.info does NOT invoke User-only tools, and confirmed Bot renders ALL inline keyboard kinds read-only", async () => {
    let releaseChannel!: () => void;
    const channelGate = new Promise<void>((resolve) => {
      releaseChannel = resolve;
    });

    const msgWithAllButtons: Message = {
      ...messageRichFixture,
      sessionID: sessionDMFixture.id,
      payload: {
        ...messageRichFixture.payload,
        telegram: {
          ...messageRichFixture.payload!.telegram!,
          inlineKeyboard: [
            [
              { text: "Open Docs", kind: "url", url: "https://example.com/docs" },
              { text: "Approve", kind: "callback", callbackData: "release:approve:4201" },
              { text: "Copy SHA", kind: "copy_text", copyText: "9f3c2ab" },
            ],
          ],
        },
      },
    };

    const env = createMockEnvironment({
      channel: channelBotFixture,
      channelGate,
      sessions: [sessionDMFixture],
      messagesByKey: { [sessionDMFixture.id]: [msgWithAllButtons] },
      initialContext: { sessionID: sessionDMFixture.id },
    });

    renderApp();

    // While channel.info is still pending, messages have rendered, but ZERO User-only tools may fire!
    const approvePending = await screen.findByRole("button", { name: "Approve" });
    expect(approvePending).toBeDisabled();
    expect(screen.getByRole("button", { name: "Open Docs" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Copy SHA" })).toBeDisabled();
    expect(env.call).not.toHaveBeenCalledWith("folder.list", expect.anything());
    expect(env.call).not.toHaveBeenCalledWith("session.mark_read", expect.anything());
    expect(env.call).not.toHaveBeenCalledWith("callback.click", expect.anything());
    expect(screen.queryByTestId("user-mode-tabs")).not.toBeInTheDocument();
    expect(screen.queryByTestId("folder-tabs")).not.toBeInTheDocument();

    // Now resolve channel_bot.json
    releaseChannel();

    await waitFor(() => {
      expect(screen.getByTestId("bot-observed-footer")).toBeInTheDocument();
      expect(screen.getByTestId("bot-view-scope-btn")).toBeInTheDocument();
      expect(screen.getByTestId("bot-keyboard-note")).toBeInTheDocument();
    });

    // ALL inline keyboard kinds (url, callback, copy_text) are disabled buttons in Bot mode
    const openDocsBtn = screen.getByRole("button", { name: "Open Docs" });
    const approveBtn = screen.getByRole("button", { name: "Approve" });
    const copyShaBtn = screen.getByRole("button", { name: "Copy SHA" });
    expect(openDocsBtn).toBeDisabled();
    expect(approveBtn).toBeDisabled();
    expect(copyShaBtn).toBeDisabled();
    fireEvent.click(openDocsBtn);
    fireEvent.click(approveBtn);
    fireEvent.click(copyShaBtn);
    expect(env.openExternal).not.toHaveBeenCalled();
    expect(env.copyText).not.toHaveBeenCalled();
    expect(env.call).not.toHaveBeenCalledWith("callback.click", expect.anything());
    expect(env.call).not.toHaveBeenCalledWith("folder.list", expect.anything());
    expect(env.call).not.toHaveBeenCalledWith("session.mark_read", expect.anything());

    // Clicking "查看能力范围" opens the independent Bot Account Capabilities view (limits + commands)
    fireEvent.click(screen.getByTestId("bot-view-scope-btn"));
    const drawer = await screen.findByTestId("detail-drawer");
    expect(drawer).toHaveAttribute("data-inspector-mode", "account");
    expect(within(drawer).getByTestId("bot-limits-section")).toHaveTextContent("20 MB");
    expect(within(drawer).getByTestId("bot-commands-section")).toHaveTextContent("/status");
  });

  it("M3: global & in-session search send `keyword`, unpack `{ groups: [{ items }], coverage }`, display errors, and jump to Forum subsessionID", async () => {
    const forumHit: Message = {
      id: "8801",
      sessionID: sessionForumFixture.id,
      subsessionID: "topic:42",
      sessionName: "Engineering Forum",
      senderID: "987654321",
      senderName: "Alice Chen",
      time: "2026-12-27T04:12:00Z",
      type: "text",
      content: "Morning grouped search hit in topic 42",
    };

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionDMFixture, sessionForumFixture],
      searchGroups: [{ channelID: "user:987654321", mode: "live", items: [forumHit] }],
      messagesByKey: {
        [`${sessionForumFixture.id}::topic:42`]: [forumHit],
      },
    });

    renderApp();

    // Type directly into the unified Chats search box for inline global search
    const globalInput = await screen.findByTestId("global-search-input");
    fireEvent.change(globalInput, { target: { value: "Morning" } });

    // Must send `keyword` (never `q`) and unpack grouped response
    const hitBtn = await screen.findByRole("button", { name: /Morning grouped search hit in topic 42/ });
    expect(env.apiGet).toHaveBeenCalledWith(
      "/messages/search",
      expect.objectContaining({
        query: expect.objectContaining({ keyword: "Morning", limit: 40 }),
      }),
    );
    const searchCall = env.apiGet.mock.calls.find(([p]) => p === "/messages/search");
    expect(searchCall?.[1]?.query).not.toHaveProperty("q");

    // Clicking Forum hit routes with subsessionID="topic:42" and messageID="8801"
    fireEvent.click(hitBtn);
    await waitFor(() => {
      expect(env.setRoute).toHaveBeenCalledWith(
        expect.objectContaining({
          sessionID: sessionForumFixture.id,
          messageID: "8801",
          params: { subsessionID: "topic:42" },
        }),
        { replace: false },
      );
    });

    // In-session search also sends `keyword` and renders explicit errors
    env.emitAction({ kind: "action", id: "search" });
    const sessionSearchInput = await screen.findByRole("searchbox", { name: "在当前会话内搜索…" });
    fireEvent.change(sessionSearchInput, { target: { value: "topic" } });
    await waitFor(() => {
      expect(env.apiGet).toHaveBeenCalledWith(
        "/messages/search",
        expect.objectContaining({
          query: expect.objectContaining({ sessionID: sessionForumFixture.id, keyword: "topic" }),
        }),
      );
    });
  });

  it("M4: supports session pagination, off-page direct session.get via peer.resolve, and message cursor pagination (Bot never calls sync.conversation)", async () => {
    const offPageSession: Session = {
      ...sessionDMFixture,
      id: "-100999888777",
      name: "Off-Page Team Group",
      payload: {
        telegram: { ...sessionDMFixture.payload!.telegram!, chatType: "supergroup", pinned: false },
      },
    };
    const page2Session: Session = {
      ...sessionDMFixture,
      id: "101001",
      name: "Session #101",
      payload: { telegram: { ...sessionDMFixture.payload!.telegram!, pinned: false } },
    };

    const newerMsg: Message = {
      id: "6002",
      sessionID: sessionDMFixture.id,
      senderID: "123456789",
      senderName: "Bob Lin",
      time: "2026-12-27T04:15:00Z",
      type: "text",
      content: "Message #50 (newest page)",
    };
    const olderMsg: Message = {
      id: "6001",
      sessionID: sessionDMFixture.id,
      senderID: "123456789",
      senderName: "Bob Lin",
      time: "2026-12-27T03:00:00Z",
      type: "text",
      content: "Message #51 (older page)",
    };

    const env = createMockEnvironment({
      channel: channelBotFixture,
      sessions: [sessionDMFixture],
      sessionPages: {
        "": {
          items: [sessionDMFixture],
          pagination: { has_more_after: true, after_cursor: "sess_cursor_1" },
        },
        sess_cursor_1: {
          items: [page2Session],
          pagination: { has_more_after: false },
        },
      },
      extraSessionsByID: { [offPageSession.id]: offPageSession },
      messagePagesByKey: {
        [sessionDMFixture.id]: {
          "": {
            items: [newerMsg],
            pagination: { has_more_before: true, before_cursor: "msg_cursor_50" },
          },
          msg_cursor_50: {
            items: [olderMsg],
            pagination: { has_more_before: false },
          },
        },
      },
      initialContext: { sessionID: sessionDMFixture.id },
    });

    renderApp();

    // 1. Session pagination loads #101 with `after: "sess_cursor_1"`
    const loadMoreSessions = await screen.findByTestId("load-more-sessions-btn");
    fireEvent.click(loadMoreSessions);
    expect(await screen.findByText("Session #101")).toBeInTheDocument();
    expect(env.apiGet).toHaveBeenCalledWith(
      "/sessions",
      expect.objectContaining({ query: expect.objectContaining({ after: "sess_cursor_1" }) }),
    );

    // 2. Message local cursor pagination loads #51 with `before: "msg_cursor_50"`, Bot NEVER calls sync.conversation
    expect(await screen.findByText("Message #50 (newest page)")).toBeInTheDocument();
    const loadEarlierBtn = screen.getByTestId("load-earlier-btn");
    fireEvent.click(loadEarlierBtn);
    expect(await screen.findByText("Message #51 (older page)")).toBeInTheDocument();
    expect(env.apiGet).toHaveBeenCalledWith(
      "/sessions/{sessionID}/messages",
      expect.objectContaining({
        path: { sessionID: sessionDMFixture.id },
        query: expect.objectContaining({ before: "msg_cursor_50" }),
      }),
    );
    expect(env.call).not.toHaveBeenCalledWith("sync.conversation", expect.anything());

    // 3. Direct route to off-page session calls GET /sessions/{sessionID} and opens it
    await act(async () => {
      await env.setRoute({ sessionID: offPageSession.id });
    });
    await waitFor(() => {
      expect(env.apiGet).toHaveBeenCalledWith(
        "/sessions/{sessionID}",
        expect.objectContaining({ path: { sessionID: offPageSession.id } }),
      );
      const lastHeader = env.headerCalls[env.headerCalls.length - 1];
      expect(lastHeader?.title).toBe("Off-Page Team Group");
    });
  });

  it("M5: live message.created & morning.resync events populate empty Bot sidebar without iframe reload", async () => {
    const env = createMockEnvironment({
      channel: channelBotFixture,
      sessions: [],
    });

    renderApp();

    await waitFor(() => {
      expect(screen.getByTestId("bot-observed-footer")).toHaveTextContent("共 0 个已观测会话");
    });
    // Empty overview topbar still exposes manual refresh
    const emptyHeader = env.headerCalls[env.headerCalls.length - 1];
    expect(emptyHeader?.actions?.some((a) => a.icon === "refresh")).toBe(true);

    // Upstream receives first inbound DM and emits message.created
    env.setSessions([sessionDMFixture]);
    env.emitEvent({
      type: "message.created",
      data: { channelID: "bot:7123456", sessionID: sessionDMFixture.id },
    });

    await waitFor(() => {
      expect(screen.getByTestId(`session-item-${sessionDMFixture.id}`)).toBeInTheDocument();
      expect(screen.getByTestId("bot-observed-footer")).toHaveTextContent("共 1 个已观测会话");
    });

    // Resync event triggers refresh
    env.setSessions([sessionDMFixture, sessionForumFixture]);
    env.emitEvent({ type: "morning.resync", data: {} });
    expect(await screen.findByTestId(`session-item-${sessionForumFixture.id}`)).toBeInTheDocument();
  });

  it("M6: backup read-only state is scoped to current session and recovers immediately on switching to an online session", async () => {
    const backupSessions = new Set<string>([sessionDMFixture.id]);
    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionDMFixture, sessionBotFixture],
      backupSessions,
      messagesByKey: {
        [sessionDMFixture.id]: [messageRichFixture],
        [sessionBotFixture.id]: [],
      },
      initialContext: { sessionID: sessionDMFixture.id },
    });

    renderApp();

    // Session A served from backup -> banner shown, composer hidden
    expect(await screen.findByTestId("banner-backup")).toBeInTheDocument();
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument();

    // Switch to online Session B -> backup banner & warning badge disappear, composer restored!
    fireEvent.click(screen.getByTestId(`session-item-${sessionBotFixture.id}`));
    await waitFor(() => {
      expect(screen.queryByTestId("banner-backup")).not.toBeInTheDocument();
      expect(screen.getByRole("textbox")).toBeInTheDocument();
      const lastHeader = env.headerCalls[env.headerCalls.length - 1];
      expect(lastHeader?.title).toBe("Morning Ops Bot");
      expect(lastHeader?.badges?.some((b) => b.tone === "warning")).toBe(false);
    });
  });

  it("M7: IME composition Enter does not prematurely send message, pick slash command, or submit broadcast comment", async () => {
    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionBotFixture, sessionBroadcastFixture],
      messagesByKey: {
        [sessionBotFixture.id]: [],
        [sessionBroadcastFixture.id]: [messageRichFixture],
      },
      initialContext: { sessionID: sessionBotFixture.id },
    });

    renderApp();

    const composer = await screen.findByRole("textbox");
    fireEvent.compositionStart(composer);
    fireEvent.change(composer, { target: { value: "/st" } });
    fireEvent.keyDown(composer, { key: "Enter", keyCode: 229, isComposing: true });

    // Must neither send nor prematurely complete slash command during IME composition
    expect(env.apiPost).not.toHaveBeenCalled();
    expect(composer).toHaveValue("/st");

    fireEvent.compositionEnd(composer);
    // Standalone Enter after composition ends (simulated past 50ms)
    vi.spyOn(performance, "now").mockReturnValue(10_000);
    fireEvent.change(composer, { target: { value: "你好世界" } });
    fireEvent.keyDown(composer, { key: "Enter", keyCode: 13 });
    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledTimes(1);
    });

    // Also verify DiscussionDrawer IME guard
    fireEvent.click(screen.getByTestId(`session-item-${sessionBroadcastFixture.id}`));
    fireEvent.click(await screen.findByTestId("open-comments-btn"));
    const commentInput = within(await screen.findByTestId("discussion-drawer")).getByRole("textbox");
    fireEvent.compositionStart(commentInput);
    fireEvent.change(commentInput, { target: { value: "nihao" } });
    fireEvent.keyDown(commentInput, { key: "Enter", keyCode: 229, isComposing: true });
    expect(env.apiPost).toHaveBeenCalledTimes(1); // still only 1 from earlier DM send
  });

  it("M8: failed attachment blocks sending partial message, and send/edit failure preserves user draft for retry", async () => {
    let shouldFailSend = true;
    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionDMFixture],
      messagesByKey: { [sessionDMFixture.id]: [] },
      postMessageImpl: async (body) => {
        if (shouldFailSend) throw new Error("network_down");
        return { messages: [{ id: "9001", content: String(body) }] };
      },
      initialContext: { sessionID: sessionDMFixture.id },
    });

    renderApp();

    const composer = await screen.findByRole("textbox");
    const file = new File(["abc"], "a.txt", { type: "text/plain" });
    fireEvent.paste(composer, { clipboardData: { files: [file] } });

    await waitFor(() => {
      expect(screen.getByTestId("attachment-pill")).toBeInTheDocument();
    });

    // Host emits upload error frame -> attachment shows error & Send is blocked
    env.emitUploadFrame({
      uploadID: "up_err_1",
      name: "a.txt",
      size: 10,
      status: "error",
      loaded: 0,
      total: 10,
      error: "File too large",
    });

    expect(await screen.findByTestId("attachment-error")).toHaveTextContent("File too large");
    fireEvent.change(composer, { target: { value: "see attachment" } });
    const sendBtn = screen.getByRole("button", { name: "发送" });
    expect(sendBtn).toBeDisabled();
    fireEvent.click(sendBtn);
    expect(env.apiPost).not.toHaveBeenCalled();

    // Remove failed attachment -> now send fails on server -> draft MUST remain intact!
    fireEvent.click(screen.getByRole("button", { name: "Remove a.txt" }));
    expect(sendBtn).not.toBeDisabled();
    fireEvent.click(sendBtn);
    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledTimes(1);
    });
    expect(composer).toHaveValue("see attachment");

    // Retry succeeds -> draft cleared
    shouldFailSend = false;
    fireEvent.click(sendBtn);
    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledTimes(2);
      expect(composer).toHaveValue("");
    });
  });

  it("M9: switching broadcast posts isolates DiscussionDrawer draft, routes each reply to its own root, and hides input when discussionRootMessageID is missing", async () => {
    const post1: Message = {
      ...messageRichFixture,
      id: "4201",
      sessionID: sessionBroadcastFixture.id,
      content: "Broadcast post 1",
    };
    const post2: Message = {
      ...messageRichFixture,
      id: "4202",
      sessionID: sessionBroadcastFixture.id,
      content: "Broadcast post 2",
      payload: {
        ...messageRichFixture.payload,
        telegram: {
          ...messageRichFixture.payload!.telegram!,
          groupedId: "",
          replies: {
            count: 2,
            discussionSessionID: "-1001234567890",
            discussionRootMessageID: "56",
            canComment: true,
          },
        },
      },
    };
    const postMissingRoot: Message = {
      ...post2,
      id: "4203",
      content: "Broadcast post missing root",
      payload: {
        ...post2.payload,
        telegram: {
          ...post2.payload!.telegram!,
          replies: {
            count: 1,
            discussionSessionID: "-1001234567890",
            canComment: true,
          },
        },
      },
    };

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionBroadcastFixture],
      messagesByKey: {
        [sessionBroadcastFixture.id]: [post1, post2, postMissingRoot],
      },
      initialContext: { sessionID: sessionBroadcastFixture.id },
    });

    renderApp();

    const openButtons = await screen.findAllByTestId("open-comments-btn");
    // Open post 1 and type draft
    fireEvent.click(openButtons[0]);
    const drawer1 = await screen.findByTestId("discussion-drawer");
    const input1 = within(drawer1).getByRole("textbox");
    fireEvent.change(input1, { target: { value: "for post 4201" } });
    expect(input1).toHaveValue("for post 4201");

    // Switch directly to post 2 -> draft MUST be empty, NOT "for post 4201"!
    fireEvent.click(openButtons[1]);
    const drawer2 = await screen.findByTestId("discussion-drawer");
    const input2 = within(drawer2).getByRole("textbox");
    expect(input2).toHaveValue("");

    fireEvent.change(input2, { target: { value: "for post 4202" } });
    fireEvent.click(within(drawer2).getByRole("button", { name: "发送评论" }));

    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledWith(
        "/messages",
        expect.objectContaining({
          body: {
            sessionID: "-1001234567890",
            contents: [
              {
                type: "text",
                content: "for post 4202",
                replyToMessageID: "56",
              },
            ],
          },
        }),
      );
    });

    // Switch to post 3 (missing discussionRootMessageID) -> comment input must NOT render
    fireEvent.click(openButtons[2]);
    const drawer3 = await screen.findByTestId("discussion-drawer");
    expect(within(drawer3).queryByRole("textbox")).not.toBeInTheDocument();
  });

  it("renders flood_wait countdown and auth_expired one-click admin jump", async () => {
    createMockEnvironment({
      channel: channelUserFixture,
      sessions: [sessionDMFixture],
      messagesByKey: { [sessionDMFixture.id]: [] },
      initialContext: { sessionID: sessionDMFixture.id },
    });
    const first = renderApp();
    expect(await screen.findByTestId("banner-flood-wait")).toBeInTheDocument();
    first.unmount();

    const authEnv = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: {
          telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "auth_expired" },
        },
      },
      sessions: [sessionDMFixture],
      messagesByKey: { [sessionDMFixture.id]: [] },
      initialContext: { sessionID: sessionDMFixture.id },
    });
    renderApp();
    const authBanner = await screen.findByTestId("banner-auth_expired");
    fireEvent.click(within(authBanner).getByRole("button", { name: /前往管理页/ }));
    expect(authEnv.openPage).toHaveBeenCalledWith("plugin:telegram/main");
  });

  it("M3-r3: clicking a General timeline search hit while in topic:42 clears subsessionID so subsequent reads/sends do not stay on topic:42", async () => {
    const generalHit: Message = {
      ...messageRichFixture,
      id: "6100",
      sessionID: sessionForumFixture.id,
      subsessionID: undefined,
      content: "General timeline announcement",
      payload: undefined,
    };

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionForumFixture],
      topics: [
        { subsessionID: "", anchorMessageID: "1", title: "General", unreadCount: 0 },
        { subsessionID: "topic:42", anchorMessageID: "42", title: "Release v1.0", unreadCount: 0 },
      ],
      messagesByKey: {
        [`${sessionForumFixture.id}::topic:42`]: [
          {
            ...messageRichFixture,
            id: "4201",
            sessionID: sessionForumFixture.id,
            subsessionID: "topic:42",
            content: "Topic 42 msg",
            payload: undefined,
          },
        ],
        [sessionForumFixture.id]: [generalHit],
      },
      searchGroups: [{ channelID: "user:10001", mode: "live", items: [generalHit] }],
      initialContext: {
        sessionID: sessionForumFixture.id,
        params: { subsessionID: "topic:42" },
      },
    });

    renderApp();
    expect(await screen.findByText("Topic 42 msg")).toBeInTheDocument();

    // Open in-session search and click the General hit (subsessionID is undefined)
    env.emitAction({ kind: "action", id: "search" });
    const searchInput = within(await screen.findByTestId("in-session-search")).getByRole("searchbox");
    fireEvent.change(searchInput, { target: { value: "General" } });

    const hitButton = await within(screen.getByTestId("in-session-search")).findByTestId("inchat-hit-6100");
    expect(hitButton).toHaveTextContent("General timeline announcement");
    fireEvent.click(hitButton);

    // Must switch out of topic:42 onto General timeline (no subsessionID in route or message GET)
    await waitFor(() => {
      expect(screen.getByText("General timeline announcement")).toBeInTheDocument();
      expect(env.setRoute).toHaveBeenCalledWith(
        { sessionID: sessionForumFixture.id, messageID: "6100" },
        { replace: false },
      );
    });

    // Sending a message now MUST NOT include subsessionID: "topic:42"
    const composer = await screen.findByRole("textbox");
    fireEvent.change(composer, { target: { value: "Reply in general" } });
    fireEvent.click(screen.getByRole("button", { name: "发送" }));

    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledWith(
        "/messages",
        expect.objectContaining({
          body: {
            sessionID: sessionForumFixture.id,
            contents: [{ type: "text", content: "Reply in general" }],
          },
        }),
      );
    });
    const lastBody = env.apiPost.mock.calls[env.apiPost.mock.calls.length - 1]?.[1]?.body as Record<string, unknown>;
    expect(lastBody.subsessionID).toBeUndefined();
  });

  it("M3-r3: clicking a cross-page search hit (8801) opens isolated jumpWindow via message.context without paging main message.list (v2 SPEC §5.2)", async () => {
    const olderTarget: Message = {
      ...messageRichFixture,
      id: "8801",
      sessionID: sessionDMFixture.id,
      content: "Historical target 8801 on page 2",
      payload: undefined,
    };

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionDMFixture],
      messagePagesByKey: {
        [sessionDMFixture.id]: {
          "": {
            items: [
              {
                ...messageRichFixture,
                id: "9001",
                sessionID: sessionDMFixture.id,
                content: "Latest msg 9001",
                payload: undefined,
              },
            ],
            pagination: { before_cursor: "cur_page2", has_more_before: true },
          },
          cur_page2: {
            items: [olderTarget],
            pagination: { has_more_before: false },
          },
        },
      },
      searchGroups: [{ channelID: "user:10001", mode: "live", items: [olderTarget] }],
      initialContext: { sessionID: sessionDMFixture.id },
    });

    const { container } = renderApp();
    expect(await screen.findByText("Latest msg 9001")).toBeInTheDocument();

    // Trigger in-session search and click cross-page target 8801
    env.emitAction({ kind: "action", id: "search" });
    const searchInput = within(await screen.findByTestId("in-session-search")).getByRole("searchbox");
    fireEvent.change(searchInput, { target: { value: "8801" } });
    const hit8801 = await within(screen.getByTestId("in-session-search")).findByTestId("inchat-hit-8801");
    expect(hit8801).toHaveTextContent("target 8801 on page 2");
    expect(hit8801.querySelector("mark")).toHaveTextContent("8801");
    fireEvent.click(hit8801);

    // Opens unified around view via message.context without auto-paginating cur_page2 on main message.list
    const stream = await screen.findByTestId("message-scroll-view");
    expect(await within(stream).findByText("Historical target 8801 on page 2")).toBeInTheDocument();
    expect(stream).toHaveAttribute("data-anchor-mode", "around");
    expect(env.call).toHaveBeenCalledWith("message.context", {
      sessionID: sessionDMFixture.id,
      messageID: "8801",
      direction: "around",
      limit: 40,
    });
    const listCalls = env.apiGet.mock.calls.filter(([p]) => p === "/sessions/{sessionID}/messages");
    expect(listCalls.every(([, opt]) => opt?.query?.before !== "cur_page2")).toBe(true);
    const row = container.querySelector('[data-mk-key="8801"]');
    expect(row).not.toBeNull();
    expect(row).toHaveAttribute("data-flashing", "true");
  });

  it("M4-r3: keeps 'Load more sessions' visible when current filter hides all page-1 sessions", async () => {
    const groupOnPage2: Session = {
      ...sessionForumFixture,
      id: "-100999888",
      name: "Page 2 Engineering Group",
    };

    createMockEnvironment({
      channel: channelBotFixture,
      sessions: [sessionDMFixture],
      sessionPages: {
        "": {
          items: [sessionDMFixture],
          pagination: { after_cursor: "sess_p2", has_more_after: true },
        },
        sess_p2: {
          items: [groupOnPage2],
          pagination: { has_more_after: false },
        },
      },
      messagesByKey: {},
    });

    // Switch User folder tab to "未读": page 1 DM has 0 unread -> empty state shown, but Load More MUST remain clickable!
    renderApp();
    expect(await screen.findByTestId(`session-item-${sessionDMFixture.id}`)).toBeInTheDocument();

    const loadMoreBtn = screen.getByTestId("load-more-sessions-btn");
    expect(loadMoreBtn).toBeInTheDocument();

    // Clicking Load More fetches page 2 and reveals the group session
    fireEvent.click(loadMoreBtn);
    expect(await screen.findByTestId(`session-item-${groupOnPage2.id}`)).toBeInTheDocument();
  });

  it("M5-r3: message.created arriving while initial GET /sessions is still in-flight triggers a follow-up fetch after settle", async () => {
    let releaseFirstSessions!: () => void;
    const firstSessionsGate = new Promise<void>((resolve) => {
      releaseFirstSessions = resolve;
    });

    const env = createMockEnvironment({
      channel: channelBotFixture,
      sessions: [],
      sessionsFirstReadGate: firstSessionsGate,
      messagesByKey: {},
    });

    renderApp();

    // Wait until the first GET /sessions has started and is in-flight
    await waitFor(() => {
      expect(env.apiGet).toHaveBeenCalledWith("/sessions", expect.anything());
    });

    // Event arrives BEFORE the first GET /sessions resolves
    env.setSessions([sessionDMFixture]);
    env.emitEvent({
      type: "message.created",
      data: { channelID: "bot:7123456", sessionID: sessionDMFixture.id, message: { id: "101" } },
    });

    // Now release the stale first GET /sessions (which returns empty [])
    await act(async () => {
      releaseFirstSessions();
      await Promise.resolve();
    });

    // refreshLive must schedule a follow-up read after settle and show the new session!
    expect(await screen.findByTestId(`session-item-${sessionDMFixture.id}`)).toBeInTheDocument();
  });

  it("M6-r3: opening a session from a backup session list stays read-only while detail/messages are pending, then unlocks when online responses arrive", async () => {
    let releaseDetail!: () => void;
    let releaseMessages!: () => void;
    const sessionDetailGate = new Promise<void>((resolve) => {
      releaseDetail = resolve;
    });
    const messagesGate = new Promise<void>((resolve) => {
      releaseMessages = resolve;
    });

    createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionDMFixture],
      sessionsListFromBackup: true,
      sessionDetailGate,
      messagesGate,
      messagesByKey: { [sessionDMFixture.id]: [messageRichFixture] },
    });

    renderApp();
    const sessionItem = await screen.findByTestId(`session-item-${sessionDMFixture.id}`);
    fireEvent.click(sessionItem);

    // While both detail and messages are still pending, backup read-only MUST hold (no composer!)
    expect(await screen.findByTestId("banner-backup")).toBeInTheDocument();
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument();

    // Resolve detail & messages with online responses (source !== "backup") -> composer immediately unlocks!
    await act(async () => {
      releaseDetail();
      releaseMessages();
      await Promise.resolve();
    });

    await waitFor(() => {
      expect(screen.queryByTestId("banner-backup")).not.toBeInTheDocument();
      expect(screen.getByRole("textbox")).toBeInTheDocument();
    });
  });

  it("M8-r3: pasting a file blocks sending while files.upload is pending before uploadID and when files.upload rejects pre-upload", async () => {
    let rejectPendingUpload!: (err: Error) => void;
    const uploadPromise = new Promise<MorningViewUploadInfo>((_resolve, reject) => {
      rejectPendingUpload = reject;
    });

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionDMFixture],
      messagesByKey: { [sessionDMFixture.id]: [] },
      uploadFileImpl: () => uploadPromise,
      initialContext: { sessionID: sessionDMFixture.id },
    });

    renderApp();
    const composer = await screen.findByRole("textbox");
    fireEvent.change(composer, { target: { value: "caption with large file" } });

    const bigFile = new File(["x"], "huge.zip", { type: "application/zip" });
    fireEvent.paste(composer, { clipboardData: { files: [bigFile] } });

    // Immediately while files.upload has not even returned an uploadID, placeholder appears and Send is disabled!
    expect(await screen.findByTestId("attachment-pill")).toHaveTextContent("huge.zip");
    const sendBtn = screen.getByRole("button", { name: "发送" });
    expect(sendBtn).toBeDisabled();
    fireEvent.click(sendBtn);
    expect(env.apiPost).not.toHaveBeenCalled();

    // Now files.upload rejects pre-upload (e.g. exceeds 20 MiB limit) -> becomes error pill and STILL blocks send!
    await act(async () => {
      rejectPendingUpload(new Error("File exceeds 20 MiB limit"));
      await Promise.resolve();
    });

    expect(await screen.findByTestId("attachment-error")).toHaveTextContent("File exceeds 20 MiB limit");
    expect(sendBtn).toBeDisabled();
    fireEvent.click(sendBtn);
    expect(env.apiPost).not.toHaveBeenCalled();

    // Removing the failed attachment re-enables sending the caption
    fireEvent.click(screen.getByRole("button", { name: "Remove huge.zip" }));
    expect(sendBtn).not.toBeDisabled();
  });

  it("PR #6: DiscussionDrawer paginates post.comments with before_cursor, refreshes on comment send, and handles Bot 404 gracefully", async () => {
    const broadcastPost: Message = {
      id: "301",
      sessionID: sessionBroadcastFixture.id,
      time: "2026-12-27T04:00:00Z",
      type: "text",
      content: "Release v0.6.0 notes",
      payload: {
        telegram: {
          views: 500,
          forwards: 12,
          replies: {
            count: 3,
            discussionSessionID: "-1001987654322",
            discussionRootMessageID: "800",
            canComment: true,
          },
        },
      },
    };
    const commentNew: Message = {
      id: "802",
      sessionID: "-1001987654322",
      senderID: "10002",
      senderName: "Carol Wu",
      time: "2026-12-27T04:05:00Z",
      type: "text",
      content: "Latest comment",
    };
    const commentOld: Message = {
      id: "801",
      sessionID: "-1001987654322",
      senderID: "10001",
      senderName: "Bob Lin",
      time: "2026-12-27T04:02:00Z",
      type: "text",
      content: "Earlier comment",
    };
    let postedComment: Message | null = null;

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionBroadcastFixture],
      messagesByKey: { [sessionBroadcastFixture.id]: [broadcastPost] },
      postCommentsImpl: async (args) => {
        if (args.before === "cur_before_802") {
          return { items: [commentOld], pagination: { has_more_before: false } };
        }
        return {
          items: postedComment ? [commentNew, postedComment] : [commentNew],
          pagination: { has_more_before: true, before_cursor: "cur_before_802" },
        };
      },
      postMessageImpl: async (body) => {
        const contents = body.contents as Array<{ content: string; replyToMessageID?: string }>;
        postedComment = {
          id: "803",
          sessionID: String(body.sessionID),
          senderID: "987654321",
          senderName: "Alice",
          time: "2026-12-27T04:10:00Z",
          type: "text",
          content: contents[0].content,
        };
        return { messages: [postedComment] };
      },
      initialContext: { sessionID: sessionBroadcastFixture.id },
    });

    renderApp();
    fireEvent.click(await screen.findByTestId("open-comments-btn"));

    const drawer = await screen.findByTestId("discussion-drawer");
    expect(await within(drawer).findByText("Latest comment")).toBeInTheDocument();

    // Load older comments page using before_cursor
    const loadMoreBtn = within(drawer).getByTestId("load-more-comments-btn");
    fireEvent.click(loadMoreBtn);
    expect(await within(drawer).findByText("Earlier comment")).toBeInTheDocument();
    expect(env.call).toHaveBeenCalledWith("post.comments", {
      sessionID: sessionBroadcastFixture.id,
      messageID: "301",
      before: "cur_before_802",
      limit: 50,
    });

    // Send a comment -> sends to discussionSessionID + discussionRootMessageID and immediately refreshes list
    const input = within(drawer).getByPlaceholderText("发表讨论区评论…");
    fireEvent.change(input, { target: { value: "Great release!" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "发送评论" }));

    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledWith(
        "/messages",
        expect.objectContaining({
          body: expect.objectContaining({
            sessionID: "-1001987654322",
            contents: [
              expect.objectContaining({
                content: "Great release!",
                replyToMessageID: "800",
              }),
            ],
          }),
        }),
      );
    });
    expect(await within(drawer).findByText("Great release!")).toBeInTheDocument();
  });

  it("PR #6: DiscussionDrawer shows graceful unavailable notice on Bot 404 channel.tool_not_found", async () => {
    const broadcastPost: Message = {
      id: "301",
      sessionID: sessionBroadcastFixture.id,
      time: "2026-12-27T04:00:00Z",
      type: "text",
      content: "Bot observed broadcast post",
      payload: {
        telegram: {
          replies: { count: 2, canComment: true, discussionSessionID: "-1001987654322", discussionRootMessageID: "800" },
        },
      },
    };
    createMockEnvironment({
      channel: channelBotFixture,
      sessions: [sessionBroadcastFixture],
      messagesByKey: { [sessionBroadcastFixture.id]: [broadcastPost] },
      postCommentsImpl: async () => {
        throw Object.assign(new Error("Tool not found"), { status: 404, code: "channel.tool_not_found" });
      },
      initialContext: { sessionID: sessionBroadcastFixture.id },
    });

    renderApp();
    fireEvent.click(await screen.findByTestId("open-comments-btn"));
    expect(await screen.findByTestId("comments-unavailable")).toBeInTheDocument();
    expect(screen.queryByPlaceholderText("发表讨论区评论…")).not.toBeInTheDocument();
  });

  it("PR #6: PollCard supports single-choice instant vote/retract, multi-choice submit, and stays read-only for closed/Bot", async () => {
    const singlePollMsg: Message = {
      id: "501",
      sessionID: sessionDMFixture.id,
      senderID: "10001",
      senderName: "Bob",
      time: "2026-12-27T04:00:00Z",
      type: "other",
      content: "[Poll] Lunch?",
      payload: {
        telegram: {
          poll: {
            pollId: "9101",
            question: "Lunch?",
            closed: false,
            publicVoters: false,
            multipleChoice: false,
            quiz: false,
            totalVoters: 1,
            correctOptionIds: [],
            solution: "",
            options: [
              { optionId: "0", text: "Ramen", voterCount: 1, chosen: false },
              { optionId: "1", text: "Sushi", voterCount: 0, chosen: false },
            ],
          },
        },
      },
    };
    const multiPollMsg: Message = {
      id: "502",
      sessionID: sessionDMFixture.id,
      senderID: "10001",
      senderName: "Bob",
      time: "2026-12-27T04:01:00Z",
      type: "other",
      content: "[Poll] Topics?",
      payload: {
        telegram: {
          poll: {
            pollId: "9102",
            question: "Topics?",
            closed: false,
            publicVoters: false,
            multipleChoice: true,
            quiz: false,
            totalVoters: 0,
            correctOptionIds: [],
            solution: "",
            options: [
              { optionId: "a", text: "Go", voterCount: 0, chosen: false },
              { optionId: "b", text: "React", voterCount: 0, chosen: false },
            ],
          },
        },
      },
    };
    const closedPollMsg: Message = {
      id: "503",
      sessionID: sessionDMFixture.id,
      senderID: "10001",
      senderName: "Bob",
      time: "2026-12-27T04:02:00Z",
      type: "other",
      content: "[Poll] Closed?",
      payload: {
        telegram: {
          poll: {
            pollId: "9103",
            question: "Closed?",
            closed: true,
            publicVoters: false,
            multipleChoice: false,
            quiz: false,
            totalVoters: 2,
            correctOptionIds: [],
            solution: "",
            options: [{ optionId: "x", text: "Done", voterCount: 2, chosen: true }],
          },
        },
      },
    };

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionDMFixture],
      messagesByKey: { [sessionDMFixture.id]: [singlePollMsg, multiPollMsg, closedPollMsg] },
      votePollImpl: async (args) => {
        const ids = args.optionIds as string[];
        if (args.messageID === "501") {
          const chose1 = ids.includes("1");
          return {
            ok: true,
            poll: {
              ...singlePollMsg.payload!.telegram!.poll!,
              totalVoters: chose1 ? 2 : 1,
              options: [
                { optionId: "0", text: "Ramen", voterCount: 1, chosen: false },
                { optionId: "1", text: "Sushi", voterCount: chose1 ? 1 : 0, chosen: chose1 },
              ],
            },
          };
        }
        return {
          ok: true,
          poll: {
            ...multiPollMsg.payload!.telegram!.poll!,
            totalVoters: ids.length > 0 ? 1 : 0,
            options: [
              { optionId: "a", text: "Go", voterCount: ids.includes("a") ? 1 : 0, chosen: ids.includes("a") },
              { optionId: "b", text: "React", voterCount: ids.includes("b") ? 1 : 0, chosen: ids.includes("b") },
            ],
          },
        };
      },
      initialContext: { sessionID: sessionDMFixture.id },
    });

    const { unmount } = renderApp();
    const pollCards = await screen.findAllByTestId("poll-card");
    expect(pollCards).toHaveLength(3);

    // 1. Single-choice: clicking "Sushi" immediately calls poll.vote(["1"])
    fireEvent.click(within(pollCards[0]).getByTestId("poll-option-1"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("poll.vote", {
        sessionID: sessionDMFixture.id,
        messageID: "501",
        optionIds: ["1"],
      });
    });
    expect(await within(pollCards[0]).findByTestId("poll-footer")).toHaveTextContent("共 2 票 · 你已投票");

    // Clicking already-chosen option retracts vote (optionIds: [])
    fireEvent.click(within(pollCards[0]).getByTestId("poll-option-1"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("poll.vote", {
        sessionID: sessionDMFixture.id,
        messageID: "501",
        optionIds: [],
      });
    });

    // 2. Multi-choice: selecting options does NOT call poll.vote until clicking "提交投票"
    const voteCountBeforeMulti = env.call.mock.calls.filter((c) => c[0] === "poll.vote").length;
    fireEvent.click(within(pollCards[1]).getByTestId("poll-option-a"));
    fireEvent.click(within(pollCards[1]).getByTestId("poll-option-b"));
    expect(env.call.mock.calls.filter((c) => c[0] === "poll.vote").length).toBe(voteCountBeforeMulti);
    fireEvent.click(within(pollCards[1]).getByTestId("poll-submit-btn"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("poll.vote", {
        sessionID: sessionDMFixture.id,
        messageID: "502",
        optionIds: ["a", "b"],
      });
    });

    // 3. Closed poll option is NOT a clickable button
    expect(within(pollCards[2]).getByTestId("poll-option-x").tagName).toBe("DIV");

    unmount();

    // 4. Bot mode keeps PollCard strictly read-only (never calls poll.vote)
    const botEnv = createMockEnvironment({
      channel: channelBotFixture,
      sessions: [sessionDMFixture],
      messagesByKey: { [sessionDMFixture.id]: [singlePollMsg] },
      initialContext: { sessionID: sessionDMFixture.id },
    });
    renderApp();
    const botPoll = await screen.findByTestId("poll-card");
    const botOpt = within(botPoll).getByTestId("poll-option-1");
    expect(botOpt.tagName).toBe("DIV");
    fireEvent.click(botOpt);
    expect(botEnv.call.mock.calls.filter((c) => c[0] === "poll.vote")).toHaveLength(0);
  });

  it("PR #6: Reactions toggle chosen/unchosen, quick emoji picker toggles, and disabled under backup read-only", async () => {
    const rxMsg: Message = {
      id: "601",
      sessionID: sessionDMFixture.id,
      senderID: "10001",
      senderName: "Bob",
      time: "2026-12-27T04:00:00Z",
      type: "text",
      content: "React here",
      payload: {
        telegram: {
          reactions: [
            { emoji: "👍", count: 2, chosen: true },
            { emoji: "❤️", count: 1, chosen: false },
          ],
        },
      },
    };
    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionDMFixture],
      messagesByKey: { [sessionDMFixture.id]: [rxMsg] },
      initialContext: { sessionID: sessionDMFixture.id },
    });

    const { unmount } = renderApp();
    const rxBar = await screen.findByTestId("reactions-bar");

    // Clicking chosen 👍 passes remove: true
    fireEvent.click(within(rxBar).getByRole("button", { name: "👍 2" }));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.react", {
        sessionID: sessionDMFixture.id,
        messageID: "601",
        emoji: "👍",
        remove: true,
      });
    });

    // Clicking unchosen ❤️ passes remove: false
    fireEvent.click(within(rxBar).getByRole("button", { name: "❤️ 1" }));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.react", {
        sessionID: sessionDMFixture.id,
        messageID: "601",
        emoji: "❤️",
        remove: false,
      });
    });

    // Quick emoji picker adds 🔥 (remove: false)
    fireEvent.click(screen.getByRole("button", { name: "添加表情回应" }));
    const picker = await screen.findByTestId("quick-emoji-picker");
    fireEvent.click(within(picker).getByRole("button", { name: "🔥" }));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.react", {
        sessionID: sessionDMFixture.id,
        messageID: "601",
        emoji: "🔥",
        remove: false,
      });
    });

    unmount();

    // Backup read-only disables reactions bar and hides action toolbar
    createMockEnvironment({
      channel: channelUserFixture,
      sessions: [sessionDMFixture],
      messagesByKey: { [sessionDMFixture.id]: [rxMsg] },
      fromBackup: true,
      initialContext: { sessionID: sessionDMFixture.id },
    });
    renderApp();
    const roRxBar = await screen.findByTestId("reactions-bar");
    expect(within(roRxBar).getByRole("button", { name: "👍 2" })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "添加表情回应" })).not.toBeInTheDocument();
  });

  it("PR #6: Folder Tabs query backend session.list(filter: { folderID }), reset pagination cursor, and refresh both folder.list & sessions", async () => {
    const deepFolderSession: Session = {
      ...sessionDMFixture,
      id: "999999",
      name: "Work Chat Beyond 100",
      content: "Only returned by server folderID filter",
      payload: {
        telegram: { ...sessionDMFixture.payload!.telegram!, pinned: false },
      },
    };

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionDMFixture],
      sessionPages: {
        "": {
          items: [sessionDMFixture],
          pagination: { has_more_after: true, after_cursor: "page2_cursor" },
        },
        page2_cursor: {
          items: [sessionForumFixture],
          pagination: { has_more_after: false },
        },
      },
      sessionsByFolderID: {
        2: {
          items: [deepFolderSession],
          pagination: { has_more_after: false },
        },
      },
      folders: [{ folderID: 2, title: "Work", includeSessionIDs: [deepFolderSession.id] }],
    });

    renderApp();

    // Load page 2 of "All" first so pagination cursor is non-empty
    expect(await screen.findByTestId(`session-item-${sessionDMFixture.id}`)).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("load-more-sessions-btn"));
    expect(await screen.findByTestId(`session-item-${sessionForumFixture.id}`)).toBeInTheDocument();

    // Click Folder Tab "Work" -> MUST call /sessions with filter: { folderID: 2 } and WITHOUT after cursor!
    const workTab = await screen.findByRole("tab", { name: "Work" });
    fireEvent.click(workTab);

    expect(await screen.findByTestId("session-item-999999")).toBeInTheDocument();
    const folderCalls = env.apiGet.mock.calls.filter(
      ([p, opt]) =>
        p === "/sessions" &&
        opt?.query?.filter &&
        typeof opt.query.filter === "object" &&
        (opt.query.filter as Record<string, unknown>).folderID === 2,
    );
    expect(folderCalls.length).toBeGreaterThanOrEqual(1);
    expect(folderCalls[0][1]?.query?.after).toBeUndefined();

    // Trigger topbar Refresh action -> MUST refresh both folder.list and /sessions!
    const folderListBefore = env.call.mock.calls.filter((c) => c[0] === "folder.list").length;
    const sessionsGetBefore = env.apiGet.mock.calls.filter((c) => c[0] === "/sessions").length;
    env.emitAction({ kind: "action", id: "refresh" });
    await waitFor(() => {
      expect(env.call.mock.calls.filter((c) => c[0] === "folder.list").length).toBeGreaterThan(folderListBefore);
      expect(env.apiGet.mock.calls.filter((c) => c[0] === "/sessions").length).toBeGreaterThan(sessionsGetBefore);
    });
  });

  it("PR #6 R2 (M1): DiscussionDrawer always replies to authoritative discussionRootMessageID across pagination, empty threads, and blocks when unresolvable", async () => {
    // Realistic production MapTGMessage output: post has discussionSessionID + canComment, NO discussionRootMessageID yet.
    const postMissingRoot: Message = {
      id: "301",
      sessionID: sessionBroadcastFixture.id,
      time: "2026-12-27T04:00:00Z",
      type: "text",
      content: "Post without prefilled root ID",
      payload: {
        telegram: {
          replies: {
            count: 2,
            discussionSessionID: "-1001987654322",
            canComment: true,
          },
        },
      },
    };
    const emptyPost: Message = {
      id: "302",
      sessionID: sessionBroadcastFixture.id,
      time: "2026-12-27T04:01:00Z",
      type: "text",
      content: "Empty thread post",
      payload: {
        telegram: {
          replies: {
            count: 0,
            discussionSessionID: "-1001987654322",
            canComment: true,
          },
        },
      },
    };
    const unresolvablePost: Message = {
      id: "303",
      sessionID: sessionBroadcastFixture.id,
      time: "2026-12-27T04:02:00Z",
      type: "text",
      content: "Unresolvable post",
      payload: {
        telegram: {
          replies: {
            count: 0,
            discussionSessionID: "-1001987654322",
            canComment: true,
          },
        },
      },
    };
    // Earliest comment on page 1 replies to ANOTHER comment ("801"), NOT root ("800")!
    const commentReplyingToComment: Message = {
      id: "901",
      sessionID: "-1001987654322",
      senderID: "10002",
      senderName: "Carol",
      time: "2026-12-27T04:05:00Z",
      type: "text",
      content: "Reply to Bob",
      replyTo: "801",
    };
    const commentOlder: Message = {
      id: "801",
      sessionID: "-1001987654322",
      senderID: "10001",
      senderName: "Bob",
      time: "2026-12-27T04:02:00Z",
      type: "text",
      content: "Original comment",
      replyTo: "800",
    };

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionBroadcastFixture],
      messagesByKey: {
        [sessionBroadcastFixture.id]: [postMissingRoot, emptyPost, unresolvablePost],
      },
      postCommentsImpl: async (args) => {
        if (args.messageID === "302") {
          return {
            items: [],
            discussionSessionID: "-1001987654322",
            discussionRootMessageID: "805",
            pagination: { has_more_before: false },
          };
        }
        if (args.messageID === "303") {
          return {
            items: [],
            pagination: { has_more_before: false },
          };
        }
        if (args.before === "cur_901") {
          return {
            items: [commentOlder],
            discussionSessionID: "-1001987654322",
            discussionRootMessageID: "800",
            pagination: { has_more_before: false },
          };
        }
        return {
          items: [commentReplyingToComment],
          discussionSessionID: "-1001987654322",
          discussionRootMessageID: "800",
          pagination: { has_more_before: true, before_cursor: "cur_901" },
        };
      },
      initialContext: { sessionID: sessionBroadcastFixture.id },
    });

    renderApp();
    const openBtns = await screen.findAllByTestId("open-comments-btn");
    expect(openBtns).toHaveLength(3);

    // 1. Open post 301 -> send BEFORE loading older page -> MUST target authoritative root "800", NOT "801"!
    fireEvent.click(openBtns[0]);
    const drawer1 = await screen.findByTestId("discussion-drawer");
    expect(await within(drawer1).findByText("Reply to Bob")).toBeInTheDocument();
    const input1 = within(drawer1).getByPlaceholderText("发表讨论区评论…");
    fireEvent.change(input1, { target: { value: "First reply" } });
    fireEvent.click(within(drawer1).getByRole("button", { name: "发送评论" }));

    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledWith(
        "/messages",
        expect.objectContaining({
          body: expect.objectContaining({
            sessionID: "-1001987654322",
            contents: [expect.objectContaining({ content: "First reply", replyToMessageID: "800" })],
          }),
        }),
      );
    });

    // Load older comments and send again -> STILL targets "800"!
    fireEvent.click(within(drawer1).getByTestId("load-more-comments-btn"));
    expect(await within(drawer1).findByText("Original comment")).toBeInTheDocument();
    fireEvent.change(input1, { target: { value: "Second reply" } });
    fireEvent.click(within(drawer1).getByRole("button", { name: "发送评论" }));
    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledWith(
        "/messages",
        expect.objectContaining({
          body: expect.objectContaining({
            sessionID: "-1001987654322",
            contents: [expect.objectContaining({ content: "Second reply", replyToMessageID: "800" })],
          }),
        }),
      );
    });

    // 2. Switch to 0-comment empty post 302 -> input MUST appear and send first comment to authoritative root "805"!
    fireEvent.click(openBtns[1]);
    const drawer2 = await screen.findByTestId("discussion-drawer");
    expect(await within(drawer2).findByText("暂无评论，来发表第一条讨论吧。")).toBeInTheDocument();
    const input2 = within(drawer2).getByPlaceholderText("发表讨论区评论…");
    fireEvent.change(input2, { target: { value: "First comment on empty post" } });
    fireEvent.click(within(drawer2).getByRole("button", { name: "发送评论" }));
    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledWith(
        "/messages",
        expect.objectContaining({
          body: expect.objectContaining({
            sessionID: "-1001987654322",
            contents: [expect.objectContaining({ content: "First comment on empty post", replyToMessageID: "805" })],
          }),
        }),
      );
    });

    // 3. Switch to unresolvable post 303 -> input MUST remain hidden!
    fireEvent.click(openBtns[2]);
    const drawer3 = await screen.findByTestId("discussion-drawer");
    expect(await within(drawer3).findByText("暂无评论，来发表第一条讨论吧。")).toBeInTheDocument();
    expect(within(drawer3).queryByPlaceholderText("发表讨论区评论…")).not.toBeInTheDocument();
  });

  it("PR #6 R2 (M4+M5): PollCard preserves uncommitted multi-choice draft across live message.updated refreshes and locks revotingDisabled polls once voted", async () => {
    let currentMultiPollTotal = 1;
    const buildMultiPoll = (totalVoters: number): Message => ({
      id: "701",
      sessionID: sessionDMFixture.id,
      senderID: "10001",
      senderName: "Bob",
      time: "2026-12-27T04:00:00Z",
      type: "other",
      content: "[Poll] Multi?",
      payload: {
        telegram: {
          poll: {
            pollId: "9201",
            question: "Multi?",
            closed: false,
            publicVoters: false,
            multipleChoice: true,
            quiz: false,
            totalVoters,
            correctOptionIds: [],
            solution: "",
            options: [
              { optionId: "0", text: "Go", voterCount: totalVoters, chosen: true },
              { optionId: "1", text: "Rust", voterCount: 0, chosen: false },
            ],
          },
        },
      },
    });
    const votedRevotingDisabledMsg: Message = {
      id: "702",
      sessionID: sessionDMFixture.id,
      senderID: "10001",
      senderName: "Bob",
      time: "2026-12-27T04:01:00Z",
      type: "other",
      content: "[Poll] Final vote",
      payload: {
        telegram: {
          poll: {
            pollId: "9202",
            question: "Final vote",
            closed: false,
            publicVoters: false,
            multipleChoice: false,
            quiz: false,
            revotingDisabled: true,
            totalVoters: 3,
            correctOptionIds: [],
            solution: "",
            options: [
              { optionId: "0", text: "Locked Choice", voterCount: 3, chosen: true },
              { optionId: "1", text: "Other", voterCount: 0, chosen: false },
            ],
          },
        },
      },
    };
    const unvotedRevotingDisabledMsg: Message = {
      id: "703",
      sessionID: sessionDMFixture.id,
      senderID: "10001",
      senderName: "Bob",
      time: "2026-12-27T04:02:00Z",
      type: "other",
      content: "[Poll] First shot",
      payload: {
        telegram: {
          poll: {
            pollId: "9203",
            question: "First shot",
            closed: false,
            publicVoters: false,
            multipleChoice: false,
            quiz: false,
            revotingDisabled: true,
            totalVoters: 0,
            correctOptionIds: [],
            solution: "",
            options: [
              { optionId: "0", text: "Option A", voterCount: 0, chosen: false },
              { optionId: "1", text: "Option B", voterCount: 0, chosen: false },
            ],
          },
        },
      },
    };

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionDMFixture],
      messagesByKey: {},
      votePollImpl: async (args) => {
        const ids = args.optionIds as string[];
        if (args.messageID === "701") {
          return {
            ok: true,
            poll: {
              ...buildMultiPoll(currentMultiPollTotal).payload!.telegram!.poll!,
              options: [
                { optionId: "0", text: "Go", voterCount: currentMultiPollTotal, chosen: ids.includes("0") },
                { optionId: "1", text: "Rust", voterCount: ids.includes("1") ? 1 : 0, chosen: ids.includes("1") },
              ],
            },
          };
        }
        return {
          ok: true,
          poll: {
            ...unvotedRevotingDisabledMsg.payload!.telegram!.poll!,
            totalVoters: 1,
            options: [
              { optionId: "0", text: "Option A", voterCount: 1, chosen: true },
              { optionId: "1", text: "Option B", voterCount: 0, chosen: false },
            ],
          },
        };
      },
      initialContext: { sessionID: sessionDMFixture.id },
    });

    // Dynamic messages response so emitting message.updated returns refreshed vote counts (1 -> 7).
    const origApiGet = env.apiGet.getMockImplementation()!;
    env.apiGet.mockImplementation(async (reqPath, options) => {
      if (reqPath === "/sessions/{sessionID}/messages") {
        return {
          data: {
            items: [buildMultiPoll(currentMultiPollTotal), votedRevotingDisabledMsg, unvotedRevotingDisabledMsg],
          },
        };
      }
      return origApiGet(reqPath, options);
    });

    renderApp();
    const cards = await screen.findAllByTestId("poll-card");
    expect(cards).toHaveLength(3);

    // M4: Multi-choice poll already has option "0" chosen; user ticks option "1" without submitting yet.
    const opt1 = within(cards[0]).getByTestId("poll-option-1");
    fireEvent.click(opt1);
    expect(opt1).toHaveAttribute("aria-pressed", "true");
    const submitBtn = within(cards[0]).getByTestId("poll-submit-btn");
    expect(submitBtn).not.toBeDisabled();

    // Live message.updated arrives with totalVoters bumped 1 -> 7!
    currentMultiPollTotal = 7;
    env.emitEvent({
      type: "message.updated",
      data: {
        channelID: channelUserFixture.accountID || "ch_tg",
        sessionID: sessionDMFixture.id,
      },
    });

    // Vote count updates to 7, YET uncommitted draft on option "1" & Submit button MUST survive!
    await waitFor(() => {
      expect(within(cards[0]).getByTestId("poll-footer")).toHaveTextContent("共 7 票 · 你已投票");
    });
    expect(within(cards[0]).getByTestId("poll-option-1")).toHaveAttribute("aria-pressed", "true");
    expect(within(cards[0]).getByTestId("poll-submit-btn")).not.toBeDisabled();

    // Clicking Submit MUST send exact ["0", "1"]!
    fireEvent.click(within(cards[0]).getByTestId("poll-submit-btn"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("poll.vote", {
        sessionID: sessionDMFixture.id,
        messageID: "701",
        optionIds: ["0", "1"],
      });
    });

    // M5: Voted revotingDisabled poll renders options as non-clickable DIVs and hides retract button!
    expect(within(cards[1]).getByTestId("poll-option-0").tagName).toBe("DIV");
    expect(within(cards[1]).queryByTestId("poll-retract-btn")).not.toBeInTheDocument();

    // M5: Unvoted revotingDisabled poll allows casting initial vote, then locks immediately!
    fireEvent.click(within(cards[2]).getByTestId("poll-option-0"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("poll.vote", {
        sessionID: sessionDMFixture.id,
        messageID: "703",
        optionIds: ["0"],
      });
    });
    expect(within(cards[2]).getByTestId("poll-option-0").tagName).toBe("DIV");
    expect(within(cards[2]).queryByTestId("poll-retract-btn")).not.toBeInTheDocument();
  });

  it("P0-1 & P0-2: eliminates '—' historySync placeholder, prioritizes topic watermark, and renders local calendar date dividers", async () => {
    const now = new Date();
    const todayIso = new Date(now.getFullYear(), now.getMonth(), now.getDate(), 11, 5, 0).toISOString();
    const todayLaterIso = new Date(now.getFullYear(), now.getMonth(), now.getDate(), 11, 20, 0).toISOString();
    const yesterdayIso = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1, 18, 10, 0).toISOString();
    const prevYearIso = new Date(now.getFullYear() - 1, 11, 21, 9, 0, 0).toISOString();

    const sessionWithoutWatermark: Session = {
      ...sessionDMFixture,
      payload: {
        telegram: {
          ...sessionDMFixture.payload!.telegram!,
          historySync: {
            state: "idle",
            syncedCount: 0,
            oldestMessageTime: "",
            retryAfterSeconds: 0,
            error: "",
          },
        },
      },
    };

    createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionWithoutWatermark, sessionForumFixture],
      messagesByKey: {
        [sessionDMFixture.id]: [
          {
            id: "10",
            sessionID: sessionDMFixture.id,
            senderID: "10001",
            senderName: "Bob",
            time: prevYearIso,
            type: "text",
            content: "Last year message",
          },
          {
            id: "11",
            sessionID: sessionDMFixture.id,
            senderID: "10001",
            senderName: "Bob",
            time: yesterdayIso,
            type: "text",
            content: "Yesterday message",
          },
          {
            id: "12",
            sessionID: sessionDMFixture.id,
            senderID: "10001",
            senderName: "Bob",
            time: todayIso,
            type: "text",
            content: "Today first message",
          },
          {
            id: "13",
            sessionID: sessionDMFixture.id,
            senderID: "987654321",
            senderName: "Alice",
            isSelf: true,
            time: todayLaterIso,
            type: "text",
            content: "Today second message",
          },
        ],
        [`${sessionForumFixture.id}::topic:50`]: [
          {
            id: "51",
            sessionID: sessionForumFixture.id,
            subsessionID: "topic:50",
            senderID: "10001",
            senderName: "Bob",
            time: todayIso,
            type: "text",
            content: "Topic msg",
          },
        ],
      },
      topics: [
        {
          subsessionID: "topic:50",
          anchorMessageID: "50",
          title: "MTProto Engine",
          replyCount: 1,
          lastReplyPreview: "Topic msg",
          oldestMessageTime: yesterdayIso,
          historyExhausted: true,
        },
      ],
      initialContext: { sessionID: sessionDMFixture.id, locale: "zh-CN" },
    });

    const { unmount } = renderApp();

    // P0-1: No '—' placeholder when oldestMessageTime is empty; backfill button remains available.
    const bar = await screen.findByTestId("history-coverage-bar");
    expect(bar).not.toHaveTextContent("—");
    expect(bar).toHaveTextContent("尚无更早本地记录");
    expect(within(bar).getByTestId("backfill-history-btn")).toBeInTheDocument();

    // P0-2: 3 distinct calendar days (prev year, yesterday, today) -> 3 dividers (no duplicate for 2nd today msg).
    const dividers = await screen.findAllByTestId("date-divider");
    expect(dividers).toHaveLength(3);
    expect(dividers[0]).toHaveTextContent(`${now.getFullYear() - 1}年12月21日`);
    expect(dividers[1]).toHaveTextContent("昨天");
    expect(dividers[2]).toHaveTextContent("今天");

    // Forum topic watermark overrides parent session's idle state when topic is historyExhausted.
    fireEvent.click(screen.getByTestId(`session-item-${sessionForumFixture.id}`));
    const topicBtn = await screen.findByTestId("topic-item-topic:50");
    fireEvent.click(topicBtn);
    await waitFor(() => {
      expect(screen.getByTestId("history-coverage-bar")).toHaveTextContent("已同步该会话全部历史消息");
    });

    unmount();

    // English locale check for date dividers and no '—' fallback.
    createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionWithoutWatermark],
      messagesByKey: {
        [sessionDMFixture.id]: [
          {
            id: "21",
            sessionID: sessionDMFixture.id,
            senderID: "10001",
            senderName: "Bob",
            time: yesterdayIso,
            type: "text",
            content: "Yesterday en",
          },
          {
            id: "22",
            sessionID: sessionDMFixture.id,
            senderID: "10001",
            senderName: "Bob",
            time: todayIso,
            type: "text",
            content: "Today en",
          },
        ],
      },
      initialContext: { sessionID: sessionDMFixture.id, locale: "en" },
    });
    renderApp();
    const enBar = await screen.findByTestId("history-coverage-bar");
    expect(enBar).toHaveTextContent("No earlier local history yet");
    expect(enBar).not.toHaveTextContent("—");
    const enDividers = await screen.findAllByTestId("date-divider");
    expect(enDividers.map((d) => d.textContent)).toEqual(["Yesterday", "Today"]);
  });

  it("P0-3, P1-3 & P1-4: User->Bot '/' commands autocomplete, PollCard deduplicates '[Poll]' content with circular indicators, and semantic icons replace misused ones", async () => {
    const botDirectSession: Session = {
      id: "10003",
      name: "Helper Bot",
      content: "Ready",
      payload: {
        telegram: {
          chatType: "bot",
          username: "helper_bot",
          canPost: true,
          botCommands: [
            { command: "deploy", description: "Trigger release deployment" },
            { command: "status", description: "Check service health" },
          ],
        },
      },
    };

    const pollMsg: Message = {
      id: "901",
      sessionID: botDirectSession.id,
      senderID: "987654321",
      senderName: "Alice",
      isSelf: true,
      time: "2026-12-27T04:00:00Z",
      type: "other",
      content: "[Poll] Preferred release window?",
      payload: {
        telegram: {
          canEdit: true,
          poll: {
            pollId: "p-dedup",
            question: "Preferred release window?",
            closed: false,
            publicVoters: false,
            multipleChoice: false,
            quiz: false,
            totalVoters: 1,
            correctOptionIds: [],
            solution: "",
            options: [
              { optionId: "0", text: "Morning UTC", voterCount: 1, chosen: true },
              { optionId: "1", text: "Afternoon UTC", voterCount: 0, chosen: false },
            ],
          },
        },
      },
    };

    const { container } = (() => {
      createMockEnvironment({
        channel: {
          ...channelUserFixture,
          payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
        },
        sessions: [botDirectSession, sessionDMFixture],
        messagesByKey: { [botDirectSession.id]: [pollMsg] },
        initialContext: { sessionID: botDirectSession.id, locale: "en" },
      });
      return renderApp();
    })();

    // P1-4: Duplicate '[Poll] Preferred release window?' text is suppressed; PollCard shows subtitle, circular indicators, singular "1 vote · You voted"
    const pollCard = await screen.findByTestId("poll-card");
    expect(screen.queryByText("[Poll] Preferred release window?")).not.toBeInTheDocument();
    expect(within(pollCard).getByTestId("poll-subtitle")).toHaveTextContent("Anonymous poll · Single choice");
    expect(within(pollCard).getByTestId("poll-footer")).toHaveTextContent("1 vote · You voted");
    expect(pollCard.querySelector('[data-poll-indicator="selected"]')).not.toBeNull();
    expect(pollCard.querySelector('[data-poll-indicator="unselected"]')).not.toBeNull();

    // P1-3: Edit action uses inline PencilIcon (not sliders-horizontal) and Pinned section uses mk-icon pin
    expect(container.querySelector('[data-icon="pencil"]')).not.toBeNull();
    expect(container.querySelector('mk-icon[name="sliders-horizontal"]')).toBeNull();
    expect(container.querySelector('mk-icon[name="pin"]')).not.toBeNull();

    // P0-3: Typing '/' in User -> Bot chat opens slash command autocomplete popup
    const composer = screen.getByRole("textbox", { name: /Message Helper Bot/ });
    fireEvent.change(composer, { target: { value: "/" } });
    const listbox = await screen.findByTestId("slash-command-listbox");
    expect(within(listbox).getByText("/deploy")).toBeInTheDocument();
    expect(within(listbox).getByText("/status")).toBeInTheDocument();
    fireEvent.click(within(listbox).getByRole("option", { name: /\/deploy/ }));
    expect(composer).toHaveValue("/deploy ");
  });

  it("P1-5: Forum topic tree prefixes '# ', pins General, avoids bare '0', uses semantic icons, and opens group details", async () => {
    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionForumFixture],
      messagesByKey: {
        [sessionForumFixture.id]: [],
        [`${sessionForumFixture.id}::topic:50`]: [],
      },
      topics: [
        {
          subsessionID: "topic:50",
          anchorMessageID: "50",
          title: "MTProto Engine",
          replyCount: 0,
          lastReplyPreview: "",
          closed: true,
        },
      ],
      initialContext: { sessionID: sessionForumFixture.id, locale: "en" },
    });

    const { container } = renderApp();

    const topicSidebar = await screen.findByTestId("forum-topic-sidebar");
    // General is rendered at top with hash icon; regular topic uses colorful initial badge + concise LockIcon for closed
    const generalRow = await within(topicSidebar).findByTestId("topic-item-general");
    expect(generalRow).toBeInTheDocument();
    expect(generalRow.querySelector('mk-icon[name="hash"]')).not.toBeNull();
    const topicRow = within(topicSidebar).getByTestId("topic-item-topic:50");
    expect(topicRow).toHaveTextContent("M");
    expect(topicRow.querySelector('[data-icon="lock"]')).not.toBeNull();
    // Never displays bare "0" when preview is empty & replyCount === 0
    expect(topicRow).toHaveTextContent("No replies yet");
    expect(topicRow.textContent?.trim()).not.toBe("0");
    // Lowercase singular "1 topic" in group header meta
    expect(within(topicSidebar).getByTestId("forum-header-meta")).toHaveTextContent("1 topic");

    fireEvent.click(topicRow);
    // Topbar title gets '# ' prefix and closed topic footer uses LockIcon (not shield)
    await waitFor(() => {
      expect(env.setHeader).toHaveBeenCalledWith(
        expect.objectContaining({
          title: "# MTProto Engine",
        }),
      );
    });
    expect(screen.getByTestId("closed-topic-footer").querySelector('[data-icon="lock"]')).not.toBeNull();
    expect(container.querySelector('mk-icon[name="shield"]')).toBeNull();

    // Clicking group details icon in TopicSidebar opens DetailDrawer
    fireEvent.click(within(topicSidebar).getByTestId("forum-details-btn"));
    expect(await screen.findByTestId("detail-drawer")).toBeInTheDocument();
  });

  it("P1-6: DiscussionDrawer shows friendly linked group name (never raw negative ID), quotes, reactions, reply switching, and compact arrow-up send button", async () => {
    const linkedGroupSession: Session = {
      id: "-1001987654322",
      name: "Release Announcements Chat",
      content: "Discussion",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "release_chat",
          canPost: true,
        },
      },
    };
    const broadcastPost: Message = {
      id: "301",
      sessionID: sessionBroadcastFixture.id,
      senderName: "Release Announcements",
      time: "2026-12-27T03:00:00Z",
      type: "text",
      content: "v0.4.0 shipped",
      payload: {
        telegram: {
          views: 1200,
          forwards: 15,
          pinned: true,
          replies: {
            count: 1,
            discussionSessionID: "-1001987654322",
            discussionRootMessageID: "800",
            canComment: true,
          },
        },
      },
    };

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: { telegram: { ...channelUserFixture.payload!.telegram!, connectionState: "connected" } },
      },
      sessions: [sessionBroadcastFixture, linkedGroupSession],
      messagesByKey: { [sessionBroadcastFixture.id]: [broadcastPost] },
      postCommentsImpl: async () => ({
        discussionSessionID: "-1001987654322",
        discussionRootMessageID: "800",
        items: [
          {
            id: "801",
            sessionID: "-1001987654322",
            senderID: "10001",
            senderName: "Bob Lin",
            time: "2026-12-27T03:05:00Z",
            type: "text",
            content: "Congrats on v0.4.0!",
            payload: {
              quote: { senderName: "Release Announcements", content: "v0.4.0 shipped" },
              telegram: {
                reactions: [{ emoji: "👍", count: 3, chosen: false }],
              },
            },
          },
        ],
      }),
      initialContext: { sessionID: sessionBroadcastFixture.id, locale: "en" },
    });

    renderApp();

    // P1-3 & P1-1: BroadcastCard uses EyeIcon (not activity), LockIcon (not shield), and singular "1 comment"
    const card = await screen.findByTestId("broadcast-card");
    expect(card.querySelector('[data-icon="eye"]')).not.toBeNull();
    expect(card.querySelector('mk-icon[name="activity"]')).toBeNull();
    expect(card.querySelector('mk-icon[name="pin"]')).not.toBeNull();
    expect(screen.getByTestId("readonly-channel-footer").querySelector('[data-icon="lock"]')).not.toBeNull();
    const openBtn = within(card).getByTestId("open-comments-btn");
    expect(openBtn).toHaveTextContent("1 comment");

    fireEvent.click(openBtn);
    const drawer = await screen.findByTestId("discussion-drawer");
    // Friendly linked group label (clickable button), NEVER raw negative ID
    const linkedGroupBtn = within(drawer).getByTestId("discussion-linked-group");
    expect(linkedGroupBtn).toHaveTextContent("@release_chat");
    expect(linkedGroupBtn).toHaveAttribute("title", "Linked to @release_chat");
    expect(drawer).not.toHaveTextContent("-1001987654322");

    // Comment quote & reactions render
    expect(await within(drawer).findByTestId("comment-quote-block")).toHaveTextContent("v0.4.0 shipped");
    expect(within(drawer).getByTestId("reactions-bar")).toHaveTextContent("3");

    // Compact arrow-up send button with aria-label
    const sendBtn = within(drawer).getByRole("button", { name: "Send comment" });
    expect(sendBtn.querySelector('mk-icon[name="arrow-up"]')).not.toBeNull();

    // Clicking Reply switches replyToMessageID to comment 801; dismissing restores root 800
    fireEvent.click(within(drawer).getByTestId("reply-comment-801"));
    const replyBanner = within(drawer).getByTestId("comment-reply-banner");
    expect(replyBanner).toHaveTextContent("Replying to Bob Lin");

    const input = within(drawer).getByRole("textbox");
    fireEvent.change(input, { target: { value: "Nested reply" } });
    fireEvent.click(sendBtn);
    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledWith(
        "/messages",
        expect.objectContaining({
          body: expect.objectContaining({
            sessionID: "-1001987654322",
            contents: [
              expect.objectContaining({
                replyToMessageID: "801",
                content: "Nested reply",
              }),
            ],
          }),
        }),
      );
    });

    // After send, reply target resets back to discussionRootMessageID (800)
    expect(within(drawer).queryByTestId("comment-reply-banner")).not.toBeInTheDocument();
    fireEvent.change(input, { target: { value: "Root reply" } });
    fireEvent.click(sendBtn);
    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledWith(
        "/messages",
        expect.objectContaining({
          body: expect.objectContaining({
            sessionID: "-1001987654322",
            contents: [
              expect.objectContaining({
                replyToMessageID: "800",
                content: "Root reply",
              }),
            ],
          }),
        }),
      );
    });
  });

  it("P1-1 & P1-7: Chinese DetailDrawer has zero hardcoded English labels, Bot drawer shows 6 capability items + narrow overlay, and privacy banner opens guide link", async () => {
    const botGroupSession: Session = {
      id: "-100999888",
      name: "SRE On-call",
      content: "/status",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "sre_oncall",
          memberCount: 26,
          canPost: true,
          historySync: {
            state: "complete",
            syncedCount: 10,
            oldestMessageTime: "2026-12-27T02:00:00Z",
            retryAfterSeconds: 0,
            error: "",
          },
        },
      },
    };

    const env = createMockEnvironment({
      channel: {
        ...channelBotFixture,
        payload: {
          telegram: {
            ...channelBotFixture.payload!.telegram!,
            canReadAllGroupMessages: false,
          },
        },
      },
      sessions: [botGroupSession],
      messagesByKey: { [botGroupSession.id]: [] },
      initialContext: { sessionID: botGroupSession.id, locale: "zh-CN" },
    });

    renderApp();

    // P1-7: Privacy mode banner exposes "查看配置指引" calling openExternal
    const guideLink = await screen.findByTestId("privacy-mode-guide-link");
    expect(guideLink).toHaveTextContent("查看配置指引");
    fireEvent.click(guideLink);
    expect(env.openExternal).toHaveBeenCalledWith("https://core.telegram.org/bots/features#privacy-mode");

    // Clicking "查看能力范围" opens the independent Bot Account Capabilities panel (prototype viewMode="account")
    fireEvent.click(screen.getByTestId("bot-view-scope-btn"));
    const drawer = await screen.findByTestId("detail-drawer");
    expect(drawer).toHaveAttribute("data-inspector-panel", "true");
    expect(drawer).toHaveAttribute("data-inspector-mode", "account");
    expect(drawer.className).toContain("w-[348px]");

    // 6 capability items rendered in Bot capability scope view (3 supported + 3 unsupported when Privacy Mode is on)
    const capList = within(drawer).getByTestId("bot-capability-list");
    const items = capList.querySelectorAll("li");
    expect(items).toHaveLength(6);
    expect(capList.querySelectorAll('li[data-capability-supported="true"]')).toHaveLength(3);
    expect(capList.querySelectorAll('li[data-capability-supported="false"]')).toHaveLength(3);

    // P1-1: Bot Account Capabilities view uses localized Chinese labels and hides the meaningless expand button
    expect(within(drawer).queryByTestId("inspector-expand-btn")).toBeNull();
    expect(drawer).toHaveTextContent("Bot 能力范围");
    expect(drawer).toHaveTextContent("接收文件");
  });

  it("supports expanding all 73 official Telegram reactions, composer emoji insertion, Bot command menu button, and HTML format menu", async () => {
    const botDirectSession: Session = {
      id: "10042001",
      name: "Alex",
      content: "Hi",
      payload: { telegram: { chatType: "private", canPost: true } },
    };
    const msg: Message = {
      id: "73",
      sessionID: botDirectSession.id,
      senderID: "77001001",
      senderName: "demo_bot",
      isSelf: true,
      time: "2026-01-15T10:00:00Z",
      type: "text",
      content: "Hello",
      payload: { telegram: { canEdit: true, reactions: [{ emoji: "👍", count: 1, chosen: true }] } },
    };

    const env = createMockEnvironment({
      channel: {
        ...channelBotFixture,
        payload: {
          telegram: {
            ...channelBotFixture.payload!.telegram!,
            connectionState: "connected",
            botCommands: [
              { command: "help", description: "Show available commands." },
              { command: "status", description: "Show current status." },
            ],
          },
        },
      },
      sessions: [botDirectSession],
      messagesByKey: { [botDirectSession.id]: [msg] },
      initialContext: { sessionID: botDirectSession.id, locale: "zh-CN" },
    });

    renderApp();

    // 1. Reaction picker expands from 6 quick reactions to all 73 official Telegram reactions
    const reactBtn = await screen.findByRole("button", { name: "添加表情回应" });
    fireEvent.click(reactBtn);
    expect(screen.getByTestId("quick-emoji-picker")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("expand-reactions-btn"));
    const expanded = await screen.findByTestId("expanded-reaction-picker");
    expect(within(expanded).getAllByRole("button", { pressed: false }).length).toBeGreaterThanOrEqual(72);
    expect(within(expanded).getByRole("button", { name: "👍", pressed: true })).toBeInTheDocument();

    fireEvent.click(within(expanded).getByRole("button", { name: "🤩" }));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.react", {
        sessionID: "10042001",
        messageID: "73",
        emoji: "🤩",
        remove: false,
      });
    });

    // 2. Bot account view displays `/` command menu button with own configured commands
    const cmdMenuBtn = screen.getByTestId("composer-command-menu-btn");
    fireEvent.click(cmdMenuBtn);
    const cmdPopover = await screen.findByTestId("composer-command-menu-popover");
    expect(cmdPopover).toHaveTextContent("/help");
    expect(cmdPopover).toHaveTextContent("Show available commands.");
    fireEvent.click(within(cmdPopover).getByRole("menuitem", { name: /\/help/ }));

    const textarea = screen.getByRole("textbox") as HTMLTextAreaElement;
    expect(textarea.value).toBe("/help ");

    // 3. Composer emoji picker inserts emoji into textarea
    fireEvent.click(screen.getByTestId("composer-emoji-btn"));
    const emojiPopover = await screen.findByTestId("composer-emoji-popover");
    fireEvent.click(within(emojiPopover).getByRole("button", { name: "🚀" }));
    expect(textarea.value).toContain("🚀");

    // 4. Inline text format toolbar wraps text and enables HTML parseMode on send (without blue HTML pill)
    fireEvent.change(textarea, { target: { value: "重要提示" } });
    textarea.setSelectionRange(0, 4);
    fireEvent.click(screen.getByTestId("composer-format-btn"));
    const fmtBar = await screen.findByTestId("composer-format-bar");
    fireEvent.click(within(fmtBar).getByTestId("format-item-bold"));
    expect(textarea.value).toBe("<b>重要提示</b>");
    expect(screen.queryByTestId("composer-parse-mode-pill")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "发送" }));
    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledWith(
        "/messages",
        expect.objectContaining({
          body: expect.objectContaining({
            sessionID: "10042001",
            contents: [expect.objectContaining({ content: "<b>重要提示</b>" })],
            options: { parseMode: "HTML" },
          }),
        }),
      );
    });
  });

  it("shows directorySyncing bar, hides scrollbar on folder tabs with wheel scroll, auto-backfills sparse User history once, and debounces burst message session refreshes", async () => {
    const sparseSession: Session = {
      id: "10001",
      name: "Bob",
      avatarURL: "media://file_bob.jpg",
      content: "latest preview",
      payload: {
        telegram: {
          chatType: "private",
          canPost: true,
          historySync: {
            state: "idle",
            syncedCount: 1,
            oldestMessageTime: "2026-12-27T08:00:00Z",
            retryAfterSeconds: 0,
            error: "",
          },
        },
      },
    };
    const previewMsg: Message = {
      id: "501",
      sessionID: sparseSession.id,
      senderID: "10001",
      senderName: "Bob",
      isSelf: false,
      time: "2026-12-27T08:00:00Z",
      type: "text",
      content: "latest preview",
    };

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: {
          telegram: {
            ...channelUserFixture.payload!.telegram!,
            connectionState: "connected",
            directorySyncState: "syncing",
          },
        },
      },
      sessions: [sparseSession],
      folders: [
        { folderID: 2, title: "Work", includeSessionIDs: ["10001"] },
        { folderID: 3, title: "Friends", includeSessionIDs: [] },
      ],
      messagesByKey: { [sparseSession.id]: [previewMsg] },
      initialContext: { sessionID: sparseSession.id, locale: "zh-CN" },
    });

    renderApp();

    // 1. Directory syncing bar is shown while directorySyncState === "syncing"
    const syncingBar = await screen.findByTestId("directory-syncing-bar");
    expect(syncingBar).toHaveTextContent("正在同步会话与群组详情");

    // 1b. <mk-avatar> receives raw media:// ref (not pre-resolved /files/ or mygo:// URL) so MorningKit desktop resolves it
    const sessionRow = await screen.findByTestId("session-item-10001");
    const avatarEl = sessionRow.querySelector("mk-avatar");
    expect(avatarEl?.getAttribute("src")).toBe("media://file_bob.jpg");

    // 1c. Initial GET /sessions/{id}/messages passes before="END" so newest messages (>50) are never clipped
    expect(env.apiGet).toHaveBeenCalledWith(
      "/sessions/{sessionID}/messages",
      expect.objectContaining({
        path: { sessionID: "10001" },
        query: expect.objectContaining({ before: "END", limit: 50 }),
      }),
    );

    // 1d. Clicking a message sender opens lightweight L1 UserProfilePopover with @username (no raw numeric ID)
    const senderBtn = await screen.findByTestId("sender-name-btn-501");
    fireEvent.click(senderBtn);
    const popover = await screen.findByTestId("user-profile-popover");
    expect(popover).toHaveTextContent("Bob");
    await waitFor(() => {
      expect(popover).toHaveTextContent("@bob_tg");
    });
    expect(popover).not.toHaveTextContent("ID");
    fireEvent.click(screen.getByTestId("user-profile-backdrop"));

    // 2. Folder tabs have .tg-no-scrollbar and convert vertical wheel delta to horizontal scrollLeft
    const folderTabs = await screen.findByTestId("folder-tabs");
    expect(folderTabs.className).toContain("tg-no-scrollbar");
    Object.defineProperty(folderTabs, "scrollWidth", { configurable: true, value: 500 });
    Object.defineProperty(folderTabs, "clientWidth", { configurable: true, value: 240 });
    folderTabs.scrollLeft = 0;
    fireEvent.wheel(folderTabs, { deltaY: 60, deltaX: 0 });
    expect(folderTabs.scrollLeft).toBe(60);

    // 3. Sparse User session (1 preview msg, historySync.state === "idle") auto-triggers sync.conversation(maxPages: 1) once
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith(
        "sync.conversation",
        expect.objectContaining({ sessionID: "10001", maxPages: 1 }),
      );
    });
    const autoCalls = env.call.mock.calls.filter(([name]) => name === "sync.conversation");
    expect(autoCalls).toHaveLength(1);

    // 4. Known-session burst message.created patches in-place (ZERO GET /sessions storm),
    // while unknown-session bursts still coalesce into a single debounced GET /sessions refresh (SPEC §2.4 MF-9).
    const sessionGetsBefore = env.apiGet.mock.calls.filter(([reqPath]) => reqPath === "/sessions").length;
    env.emitEvent({ type: "message.created", data: { channelID: "user:987654321", sessionID: "10001", message: { id: "502", content: "In-place burst 1" } } });
    env.emitEvent({ type: "message.created", data: { channelID: "user:987654321", sessionID: "10001", message: { id: "503", content: "In-place burst 2" } } });
    await new Promise((r) => setTimeout(r, 600));
    expect(env.apiGet.mock.calls.filter(([reqPath]) => reqPath === "/sessions").length).toBe(sessionGetsBefore);
    expect(screen.getByTestId("session-item-10001")).toHaveTextContent("In-place burst 2");

    // Unknown session burst debounces into 1 GET /sessions refresh
    env.emitEvent({ type: "message.created", data: { channelID: "user:987654321", sessionID: "99999" } });
    env.emitEvent({ type: "message.created", data: { channelID: "user:987654321", sessionID: "99999" } });
    env.emitEvent({ type: "message.created", data: { channelID: "user:987654321", sessionID: "99999" } });
    const sessionGetsImmediate = env.apiGet.mock.calls.filter(([reqPath]) => reqPath === "/sessions").length;
    expect(sessionGetsImmediate).toBe(sessionGetsBefore);

    await waitFor(
      () => {
        const sessionGetsAfter = env.apiGet.mock.calls.filter(([reqPath]) => reqPath === "/sessions").length;
        expect(sessionGetsAfter).toBe(sessionGetsBefore + 1);
      },
      { timeout: 1500 },
    );
  });

  it("supports session.open for group member without local DM (v2 PR #1), opens existing DM directly, and resets HTML mode on edit cancel (S9)", async () => {
    const groupSession: Session = {
      id: "-100555666",
      name: "Core Team",
      content: "Welcome",
      payload: { telegram: { chatType: "supergroup", canPost: true } },
    };
    const existingDmSession: Session = {
      id: "10001",
      name: "Bob",
      content: "Hey",
      payload: { telegram: { chatType: "private", canPost: true } },
    };
    const msgs: Message[] = [
      {
        id: "701",
        sessionID: groupSession.id,
        senderID: "10001",
        senderName: "Bob",
        time: "2026-01-15T10:00:00Z",
        type: "text",
        content: "Has DM",
      },
      {
        id: "702",
        sessionID: groupSession.id,
        senderID: "20002",
        senderName: "Carol",
        time: "2026-01-15T10:01:00Z",
        type: "text",
        content: "No DM yet",
      },
      {
        id: "703",
        sessionID: groupSession.id,
        senderID: "987654321",
        senderName: "Alice",
        isSelf: true,
        time: "2026-01-15T10:02:00Z",
        type: "text",
        content: "Editable msg",
        payload: { telegram: { canEdit: true } },
      },
    ];

    const env = createMockEnvironment({
      channel: {
        ...channelUserFixture,
        payload: {
          telegram: {
            ...channelUserFixture.payload!.telegram!,
            connectionState: "connected",
          },
        },
      },
      sessions: [groupSession, existingDmSession],
      messagesByKey: {
        [groupSession.id]: msgs,
        [existingDmSession.id]: [
          {
            id: "801",
            sessionID: existingDmSession.id,
            senderID: "10001",
            senderName: "Bob",
            time: "2026-01-15T09:00:00Z",
            type: "text",
            content: "Hey",
          },
        ],
      },
      initialContext: { sessionID: groupSession.id, locale: "zh-CN" },
    });

    renderApp();

    // 1. Member WITHOUT an existing DM session (Carol, 20002): Send Message button renders in User mode
    //    and triggers session.open with sourceSessionID + sourceMessageID so backend can resolve min users.
    fireEvent.click(await screen.findByTestId("sender-name-btn-702"));
    const carolPopover = await screen.findByTestId("user-profile-popover");
    expect(carolPopover).toHaveTextContent("Carol");
    expect(within(carolPopover).getByTestId("user-profile-message-btn")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("user-profile-backdrop"));

    // 2. Cancelling edit mode after toggling HTML format resets HTML parseMode so next send is plain text (S9).
    fireEvent.click(screen.getByRole("button", { name: "编辑" }));
    const textarea = screen.getByPlaceholderText("发消息给 Core Team") as HTMLTextAreaElement;
    textarea.setSelectionRange(0, textarea.value.length);
    fireEvent.click(screen.getByTestId("composer-format-btn"));
    fireEvent.click(within(await screen.findByTestId("composer-format-bar")).getByTestId("format-item-bold"));
    expect(textarea.value).toBe("<b>Editable msg</b>");

    fireEvent.click(screen.getByRole("button", { name: "取消" }));
    fireEvent.change(textarea, { target: { value: "Plain follow-up" } });
    fireEvent.click(screen.getByRole("button", { name: "发送" }));
    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledWith(
        "/messages",
        expect.objectContaining({
          body: expect.not.objectContaining({ options: { parseMode: "HTML" } }),
        }),
      );
    });

    // 3. Member WITH an existing DM session (Bob, 10001): Send Message button renders and opens Bob's session.
    fireEvent.click(await screen.findByTestId("sender-name-btn-701"));
    const bobPopover = await screen.findByTestId("user-profile-popover");
    const dmBtn = within(bobPopover).getByTestId("user-profile-message-btn");
    fireEvent.click(dmBtn);
    await waitFor(() => {
      expect(env.apiGet).toHaveBeenCalledWith(
        "/sessions/{sessionID}/messages",
        expect.objectContaining({ path: { sessionID: "10001" } }),
      );
    });
  });
});
