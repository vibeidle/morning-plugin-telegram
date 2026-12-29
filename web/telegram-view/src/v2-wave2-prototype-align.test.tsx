import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import type {
  Channel,
  Message,
  PeerProfile,
  PinnedMessagesResponse,
  SearchChatResponse,
  Session,
} from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");
const channelBotFixture = loadContract<Channel>("channel_bot.json");

interface Wave2EnvOptions {
  channel?: Channel;
  sessions: Session[];
  messagesBySession?: Record<string, Message[]>;
  initialContext?: Partial<MorningViewContext>;
  pinnedMessagesImpl?: (args: Record<string, unknown>) => Promise<PinnedMessagesResponse>;
  peerProfileImpl?: (args: Record<string, unknown>) => Promise<PeerProfile>;
  searchChatImpl?: (args: Record<string, unknown>) => Promise<SearchChatResponse>;
  transcribeImpl?: (args: Record<string, unknown>) => Promise<{ status: string; text?: string }>;
  postCommentsImpl?: (args: Record<string, unknown>) => Promise<{
    items: Message[];
    discussionSessionID?: string;
    discussionRootMessageID?: string;
  }>;
}

function setupWave2Env(opts: Wave2EnvOptions) {
  Object.defineProperty(window, "innerWidth", {
    configurable: true,
    writable: true,
    value: 1440,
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

  const contextListeners = new Set<(ctx: MorningViewContext) => void>();
  const actionListeners = new Set<(ev: MorningViewActionEvent) => void>();
  const eventListeners = new Set<(ev: MorningViewEvent<Record<string, unknown>>) => void>();
  const sessions = [...opts.sessions];

  const apiGet = vi.fn(
    async (
      reqPath: string,
      options?: MorningChannelApiGetOptions,
    ): Promise<MorningChannelApiGetResult<unknown>> => {
      if (reqPath === "") return { data: baseChannel };
      if (reqPath === "/sessions") return { data: { items: sessions } };
      if (reqPath === "/sessions/{sessionID}") {
        const sid = options?.path?.sessionID ?? "";
        const found = sessions.find((s) => s.id === sid);
        if (!found) throw Object.assign(new Error("Not found"), { status: 404 });
        return { data: found };
      }
      if (reqPath === "/sessions/{sessionID}/messages") {
        const sid = options?.path?.sessionID ?? "";
        return { data: { items: opts.messagesBySession?.[sid] ?? [] } };
      }
      if (reqPath === "/contacts") return { data: { items: [] } };
      if (reqPath === "/groups") return { data: { items: [] } };
      if (reqPath === "/messages/search") return { data: { groups: [{ items: [] }] } };
      return { data: {} };
    },
  );

  const apiPost = vi.fn(async () => ({ data: { messages: [] } }));
  const copyText = vi.fn(async () => {});
  const toastSuccess = vi.fn(async () => {});
  const toastInfo = vi.fn(async () => {});
  const toastError = vi.fn(async () => {});

  const call = vi.fn(async (name: string, args?: Record<string, unknown>) => {
    const a = args ?? {};
    if (name === "folder.list") return { items: [] };
    if (name === "topic.list") return { items: [] };
    if (name === "session.mark_read") return { ok: true };
    if (name === "sync.conversation") return { fetchedMessages: 0, historyExhausted: true };
    if (name === "peer.presence") return { items: {} };
    if (name === "peer.boosts") return { level: 2, currentLevelBoosts: 5, boosts: 12, nextLevelBoosts: 20 };
    if (name === "peer.common_groups") return { groups: [], hasMore: false };
    if (name === "peer.online_count") return { onlineCount: 12 };
    if (name === "peer.notify_set") return { ok: true, muted: Boolean(a.muted), muteUntil: a.muteUntil };
    if (name === "peer.block") return { ok: true, isBlocked: Boolean(a.blocked) };
    if (name === "message.delete") return { deletedIDs: (a.messageIDs as string[]) ?? [] };
    if (name === "message.pin") return { ok: true };
    if (name === "message.react") return { ok: true };
    if (name === "message.pinned") {
      if (opts.pinnedMessagesImpl) return opts.pinnedMessagesImpl(a);
      return { items: [], totalCount: 0 };
    }
    if (name === "peer.profile") {
      if (opts.peerProfileImpl) return opts.peerProfileImpl(a);
      return {
        peerID: String(a.peerID ?? ""),
        peerKind: "supergroup",
        title: "Group",
        muted: false,
      };
    }
    if (name === "group.members") return { members: [], totalCount: 0, hasMore: false };
    if (name === "peer.shared_counts") return { counts: {}, scope: "upstream" };
    if (name === "peer.shared_media") return { items: [], hasMore: false, scope: "upstream" };
    if (name === "search.chat") {
      if (opts.searchChatImpl) return opts.searchChatImpl(a);
      return { items: [], hasMore: false, source: "upstream" };
    }
    if (name === "audio.transcribe") {
      if (opts.transcribeImpl) return opts.transcribeImpl(a);
      return { status: "done", text: "Transcribed voice content" };
    }
    if (name === "post.comments") {
      if (opts.postCommentsImpl) return opts.postCommentsImpl(a);
      return { items: [], discussionSessionID: "-100999", discussionRootMessageID: "1" };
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
      view: nextRoute?.view,
      sessionID: nextRoute?.sessionID,
      messageID: nextRoute?.messageID,
      params: Object.keys(params).length > 0 ? params : undefined,
    };
    contextListeners.forEach((fn) => fn(currentContext));
  });

  const toast = {
    show: vi.fn(async () => undefined),
    info: toastInfo,
    success: toastSuccess,
    error: toastError,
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
    onEvents: vi.fn((handlers: { onEvent?: (ev: MorningViewEvent<Record<string, unknown>>) => void }) => {
      const fn = handlers?.onEvent;
      if (typeof fn !== "function") return () => {};
      eventListeners.add(fn);
      return () => eventListeners.delete(fn);
    }),
    api: { get: apiGet, post: apiPost },
    call,
    openExternal: vi.fn(async () => undefined),
    openPage: vi.fn(async () => undefined),
    files: {
      url: (ref: string) => (ref.startsWith("http") ? ref : `/files/${ref.replace(/^media:\/\//, "")}`),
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

  const renderApp = (queryClient?: QueryClient) => {
    const qc =
      queryClient ??
      new QueryClient({
        defaultOptions: { queries: { retry: false, gcTime: 0 } },
      });
    return {
      queryClient: qc,
      ...render(<App queryClient={qc} />),
    };
  };

  return {
    apiGet,
    apiPost,
    call,
    copyText,
    toastSuccess,
    toastInfo,
    toastError,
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
    updateSession: (sessionID: string, updater: (prev: Session) => Session) => {
      const idx = sessions.findIndex((s) => s.id === sessionID);
      if (idx >= 0) {
        sessions[idx] = updater(sessions[idx]);
      }
    },
    renderApp,
  };
}

afterEach(() => {
  Object.defineProperty(window, "morning", { configurable: true, writable: true, value: undefined });
  Object.defineProperty(window, "morningKit", { configurable: true, writable: true, value: undefined });
  document.documentElement.removeAttribute("data-theme");
  document.documentElement.classList.remove("dark");
});

describe("Wave 2 Prototype Alignment (Message Stream, Card Widths & Visual Polish)", () => {
  it("1. Converges embedded card & button max-widths (items-start, InlineKeyboard 420px, Voice 400px + inline toggle + 560px borderless trans, File 400px, Album 400/460px + 3-photo 2fr_1fr, Poll 460px, LinkPreview 520px + 92x60 thumb)", async () => {
    const dmSession: Session = {
      id: "50001",
      name: "Widget Showcase",
      content: "Widgets",
      payload: { telegram: { chatType: "private", username: "widget_bot", canPost: true } },
    };

    const msgs: Message[] = [
      {
        id: "101",
        sessionID: "50001",
        senderID: "50001",
        senderName: "Widget Showcase",
        time: "2026-12-28T09:00:00Z",
        type: "text",
        content: "Check keyboard and link",
        payload: {
          link: {
            url: "https://docs.example.com/release",
            title: "Morning Release Guide",
            description: "All changes in v2",
            image: "media://link_thumb.jpg",
          },
          telegram: {
            inlineKeyboard: [
              [
                { text: "Approve", kind: "callback", callbackData: "ok" },
                { text: "Docs", kind: "url", url: "https://docs.example.com" },
              ],
            ],
          },
        },
      },
      {
        id: "102",
        sessionID: "50001",
        senderID: "50002",
        senderName: "Voice User",
        time: "2026-12-28T09:10:00Z",
        type: "voice",
        content: "",
        media: [{ type: "voice", url: "media://voice_102.ogg", durationMs: 42000 }],
        payload: {
          transcript: "Hello from voice transcript.",
          telegram: { waveform: [10, 20, 30, 15, 25] },
        },
      },
      {
        id: "103",
        sessionID: "50001",
        senderID: "50003",
        senderName: "File User",
        time: "2026-12-28T09:20:00Z",
        type: "file",
        content: "",
        media: [{ type: "file", url: "media://spec.pdf", name: "spec.pdf", size: 204800 }],
      },
      {
        id: "104",
        sessionID: "50001",
        senderID: "50004",
        senderName: "Single Photo",
        time: "2026-12-28T09:30:00Z",
        type: "image",
        content: "",
        media: [{ type: "image", url: "media://one.jpg", name: "one.jpg" }],
      },
      {
        id: "105",
        sessionID: "50001",
        senderID: "50005",
        senderName: "Album User",
        time: "2026-12-28T09:40:00Z",
        type: "image",
        content: "",
        media: [
          { type: "image", url: "media://a1.jpg", name: "a1.jpg" },
          { type: "image", url: "media://a2.jpg", name: "a2.jpg" },
          { type: "image", url: "media://a3.jpg", name: "a3.jpg" },
        ],
      },
      {
        id: "106",
        sessionID: "50001",
        senderID: "50006",
        senderName: "Poll User",
        time: "2026-12-28T09:50:00Z",
        type: "poll",
        content: "",
        payload: {
          telegram: {
            poll: {
              pollId: "p106",
              question: "Deploy window?",
              closed: false,
              publicVoters: false,
              multipleChoice: false,
              quiz: false,
              totalVoters: 10,
              correctOptionIds: [],
              solution: "",
              options: [
                { optionId: "a", text: "Morning", voterCount: 7, chosen: true },
                { optionId: "b", text: "Evening", voterCount: 3, chosen: false },
              ],
            },
          },
        },
      },
    ];

    const env = setupWave2Env({
      sessions: [dmSession],
      messagesBySession: { "50001": msgs },
      initialContext: { sessionID: "50001" },
    });

    env.renderApp();
    await screen.findByText("Check keyboard and link");

    // Message body column has items-start
    const msg101 = document.querySelector('article[data-message-id="101"]')!;
    expect(msg101.querySelector(".items-start")).not.toBeNull();

    // InlineKeyboard: max-w-[420px] & h-[30px]
    const kb = screen.getByTestId("inline-keyboard");
    expect(kb.className).toContain("max-w-[420px]");
    const approveBtn = within(kb).getByRole("button", { name: "Approve" });
    expect(approveBtn.className).toContain("h-[30px]");
    expect(approveBtn.className).toContain("bg-card");

    // LinkPreview: max-w-[520px] + 92x60 thumb
    const linkCard = screen.getByTestId("link-preview-card");
    expect(linkCard.className).toContain("max-w-[520px]");
    const linkThumb = linkCard.querySelector("img");
    expect(linkThumb).not.toBeNull();
    expect(linkThumb?.className).toContain("w-[92px]");
    expect(linkThumb?.className).toContain("h-[60px]");

    // VoicePlayer: max-w-[400px] + inline toggle button + borderless 560px transcript + neutral bg-primary play btn
    const voiceCard = screen.getByTestId("voice-player-card");
    expect(voiceCard.className).toContain("max-w-[400px]");
    const playBtn = within(voiceCard).getByRole("button", { name: /Play voice message/i });
    expect(playBtn.className).toContain("bg-primary");
    expect(playBtn.className).not.toContain("tg-brand-badge");

    const transcriptEl = screen.getByTestId("voice-transcript");
    expect(transcriptEl).toHaveTextContent("Hello from voice transcript.");
    expect(transcriptEl.className).toContain("max-w-[560px]");
    expect(transcriptEl.className).not.toContain("border");

    // Inline collapse/expand button inside voice card
    const toggleTransBtn = within(voiceCard).getByTestId("voice-transcript-toggle-102");
    expect(toggleTransBtn).toHaveTextContent("收起文字");
    fireEvent.click(toggleTransBtn);
    expect(screen.queryByTestId("voice-transcript")).toBeNull();
    expect(toggleTransBtn).toHaveTextContent("转文字");
    fireEvent.click(toggleTransBtn);
    expect(screen.getByTestId("voice-transcript")).toHaveTextContent("Hello from voice transcript.");

    // File card: max-w-[400px]
    const fileCard = screen.getByTestId("file-attachment-card");
    expect(fileCard.className).toContain("max-w-[400px]");

    // Single media: max-w-[360px] natural aspect ratio (uncropped)
    const singleMedia = screen.getByTestId("single-media");
    expect(singleMedia.className).toContain("max-w-[360px]");

    // 3-photo album: max-w-[460px], grid-cols-[2fr_1fr], first tile row-span-2
    const albumGrid = screen.getByTestId("album-grid");
    expect(albumGrid.className).toContain("max-w-[460px]");
    expect(albumGrid.className).toContain("grid-cols-[2fr_1fr]");
    expect(albumGrid.firstElementChild?.className).toContain("row-span-2");

    // PollCard: max-w-[460px], neutral bg-foreground dot & progress bar (no tg-brand-badge)
    const pollCard = screen.getByTestId("poll-card");
    expect(pollCard.className).toContain("max-w-[460px]");
    const selectedDot = pollCard.querySelector('[data-poll-indicator="selected"]')!;
    expect(selectedDot.className).toContain("bg-foreground");
    expect(selectedDot.className).not.toContain("tg-brand-badge");
  });

  it("2. Renders pulsing image loading skeleton, reveals on load, and shows unavailable/retry placeholder on error or missing URL", async () => {
    const dmSession: Session = {
      id: "50002",
      name: "Media QA",
      content: "Photos",
      payload: { telegram: { chatType: "private", canPost: true } },
    };

    const env = setupWave2Env({
      sessions: [dmSession],
      messagesBySession: {
        "50002": [
          {
            id: "201",
            sessionID: "50002",
            senderID: "50002",
            senderName: "Media QA",
            time: "2026-12-28T10:00:00Z",
            type: "image",
            content: "",
            media: [{ type: "image", url: "media://ok.jpg", name: "ok.jpg" }],
          },
          {
            id: "202",
            sessionID: "50002",
            senderID: "50003",
            senderName: "Missing Media",
            time: "2026-12-28T10:10:00Z",
            type: "image",
            content: "",
            media: [{ type: "image", url: "", name: "missing.jpg" }],
          },
        ],
      },
      initialContext: { sessionID: "50002" },
    });

    env.renderApp();
    const singleMedias = await screen.findAllByTestId("single-media");
    const firstTile = singleMedias[0];

    // Initially shows pulsing skeleton before onLoad
    expect(within(firstTile).getByTestId("media-image-skeleton")).toBeInTheDocument();
    const img = firstTile.querySelector("img")!;
    expect(img.className).toContain("opacity-0");

    // Simulate error -> shows unavailable + retry button (not nested inside lightbox button)
    fireEvent.error(img);
    expect(within(firstTile).getByTestId("media-image-error")).toHaveTextContent("图片不可用");
    const retryBtn = within(firstTile).getByTestId("media-image-retry");
    expect(retryBtn.closest("button")).toBe(retryBtn);

    // Click retry -> returns to loading skeleton, then onLoad reveals cleanly
    fireEvent.click(retryBtn);
    expect(within(firstTile).getByTestId("media-image-skeleton")).toBeInTheDocument();
    const retriedImg = firstTile.querySelector("img")!;
    fireEvent.load(retriedImg);
    expect(within(firstTile).queryByTestId("media-image-skeleton")).toBeNull();
    expect(retriedImg.className).toContain("opacity-100");

    // Missing URL tile renders clear unavailable placeholder
    const missingTile = singleMedias[1];
    expect(within(missingTile).getByTestId("media-image-error")).toHaveTextContent("图片不可用");
  });

  it("3. Enforces public group delete gating, removes hover trash button, requires ConfirmActionDialog, and adds Copy Text + Copy Message Link in ··· menu", async () => {
    const publicGroup: Session = {
      id: "-1008001",
      name: "Public Community",
      content: "Hello",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "public_comm",
          membership: "joined",
          canPost: true,
          canPinMessages: false,
        },
      },
    };
    const privateGroup: Session = {
      id: "-1008002",
      name: "Private Admin Group",
      content: "Admin",
      payload: {
        telegram: {
          chatType: "supergroup",
          membership: "joined",
          canPost: true,
          canPinMessages: true,
          canDeleteMessages: true,
        },
      },
    };

    const env = setupWave2Env({
      sessions: [publicGroup, privateGroup],
      messagesBySession: {
        "-1008001": [
          {
            id: "301",
            sessionID: "-1008001",
            senderID: "777",
            senderName: "Other Member",
            isSelf: false,
            time: "2026-12-28T10:00:00Z",
            type: "text",
            content: "Other user message",
          },
          {
            id: "302",
            sessionID: "-1008001",
            senderID: "987654321",
            senderName: "Me",
            isSelf: true,
            time: "2026-12-28T10:06:00Z",
            type: "text",
            content: "My own message",
            payload: { telegram: { canEdit: true } },
          },
        ],
        "-1008002": [
          {
            id: "401",
            sessionID: "-1008002",
            senderID: "888",
            senderName: "Member B",
            isSelf: false,
            time: "2026-12-28T10:00:00Z",
            type: "text",
            content: "Private group msg",
          },
        ],
      },
      initialContext: { sessionID: "-1008001" },
    });

    env.renderApp();
    await screen.findByText("Other user message");

    // Hover toolbar: NO trash button anywhere, uses bg-popover shadow-popover (no border-border), order: [回应, 回复, (编辑), 更多]
    const toolbar302 = screen.getByRole("toolbar", { name: "Actions for message 302" });
    expect(toolbar302.className).toContain("bg-popover");
    expect(toolbar302.className).toContain("shadow-popover");
    expect(toolbar302.className).not.toContain("border-border");
    const toolbarBtns = within(toolbar302).getAllByRole("button");
    expect(toolbarBtns.map((b) => b.getAttribute("aria-label"))).toEqual([
      "添加表情回应",
      "回复",
      "编辑",
      "更多操作",
    ]);

    // Ordinary member viewing other user's message (301) in public group: NO delete entry in ··· menu!
    fireEvent.click(screen.getByTestId("msg-more-btn-301"));
    const menu301 = await screen.findByTestId("msg-more-menu-301");
    expect(within(menu301).queryByTestId("msg-action-delete-301")).toBeNull();

    // Copy text & copy public message link work
    fireEvent.click(within(menu301).getByTestId("msg-action-copy-text-301"));
    expect(env.copyText).toHaveBeenCalledWith("Other user message");

    fireEvent.click(screen.getByTestId("msg-more-btn-301"));
    fireEvent.click(within(await screen.findByTestId("msg-more-menu-301")).getByTestId("msg-action-copy-link-301"));
    expect(env.copyText).toHaveBeenCalledWith("https://t.me/public_comm/301");

    // Self message (302) HAS delete in ··· menu -> MUST open ConfirmActionDialog before calling message.delete
    fireEvent.click(screen.getByTestId("msg-more-btn-302"));
    const menu302 = await screen.findByTestId("msg-more-menu-302");
    fireEvent.click(within(menu302).getByTestId("msg-action-delete-302"));

    const confirmDialog = await screen.findByTestId("confirm-action-dialog");
    expect(env.call.mock.calls.filter(([name]) => name === "message.delete")).toHaveLength(0);
    fireEvent.click(within(confirmDialog).getByTestId("confirm-action-submit"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.delete", {
        sessionID: "-1008001",
        messageIDs: ["302"],
        revoke: true,
      });
    });

    // Switch to private admin group (-1008002): admin CAN see delete on others' message & private t.me/c link
    fireEvent.click(screen.getByTestId("session-item--1008002"));
    await screen.findByText("Private group msg");
    fireEvent.click(screen.getByTestId("msg-more-btn-401"));
    const menu401 = await screen.findByTestId("msg-more-menu-401");
    expect(within(menu401).getByTestId("msg-action-delete-401")).toBeInTheDocument();
    fireEvent.click(within(menu401).getByTestId("msg-action-copy-link-401"));
    expect(env.copyText).toHaveBeenCalledWith("https://t.me/c/8002/401");
  });

  it("4. Groups <=5m same-sender messages, renders self sent/read receipts, sticky date capsule, px-6 stream, reaction '+' button, and scroll-to-bottom FAB", async () => {
    const groupSession: Session = {
      id: "-1008003",
      name: "Continuation Test",
      content: "Hi",
      payload: { telegram: { chatType: "supergroup", membership: "joined", canPost: true } },
    };

    const env = setupWave2Env({
      sessions: [groupSession],
      messagesBySession: {
        "-1008003": [
          {
            id: "501",
            sessionID: "-1008003",
            senderID: "111",
            senderName: "Alice",
            time: "2026-12-28T10:00:00Z",
            type: "text",
            content: "First message",
            payload: { telegram: { reactions: [{ emoji: "👍", count: 1, chosen: false }] } },
          },
          {
            id: "502",
            sessionID: "-1008003",
            senderID: "111",
            senderName: "Alice",
            time: "2026-12-28T10:03:00Z",
            type: "text",
            content: "Second within 5 min",
          },
          {
            id: "503",
            sessionID: "-1008003",
            senderID: "111",
            senderName: "Alice",
            time: "2026-12-28T10:12:00Z",
            type: "text",
            content: "Third after 5 min",
          },
          {
            id: "504",
            sessionID: "-1008003",
            senderID: "987654321",
            senderName: "Me",
            isSelf: true,
            time: "2026-12-28T10:15:00Z",
            type: "text",
            content: "My sent message",
            payload: { telegram: { sent: true } },
          },
          {
            id: "505",
            sessionID: "-1008003",
            senderID: "987654321",
            senderName: "Me",
            isSelf: true,
            time: "2026-12-28T10:25:00Z",
            type: "text",
            content: "My read message",
            payload: { telegram: { read: true } },
          },
        ],
      },
      initialContext: { sessionID: "-1008003" },
    });

    const { container } = env.renderApp();
    await screen.findByText("Second within 5 min");

    // 501 is head, 502 is continuation (<=5 min), 503 is new head (>5 min)
    const el501 = container.querySelector('article[data-message-id="501"]')!;
    const el502 = container.querySelector('article[data-message-id="502"]')!;
    const el503 = container.querySelector('article[data-message-id="503"]')!;
    expect(el501.getAttribute("data-continuation")).toBeNull();
    expect(el501.className).toContain("px-6");
    expect(el502.getAttribute("data-continuation")).toBe("true");
    expect(within(el502 as HTMLElement).queryByTestId("sender-avatar-btn-502")).toBeNull();
    expect(within(el502 as HTMLElement).getByTestId("continuation-time-502")).toBeInTheDocument();
    expect(el503.getAttribute("data-continuation")).toBeNull();

    // Self sent & read receipts
    expect(screen.getByTestId("msg-receipt-sent-504")).toBeInTheDocument();
    expect(screen.getByTestId("msg-receipt-read-505")).toBeInTheDocument();

    // Sticky date capsule without horizontal gray divider lines
    const divider = screen.getByTestId("date-divider");
    expect(divider.className).toContain("sticky");
    expect(divider.className).toContain("top-0");
    expect(divider.querySelector(".border-t")).toBeNull();

    // Reactions bar trailing '+' button
    expect(screen.getByTestId("reaction-add-btn")).toBeInTheDocument();

    // Scroll away >240px from bottom -> scroll-to-bottom FAB appears
    const scrollView = container.querySelector("mk-scroll-view") as HTMLElement;
    Object.defineProperty(scrollView, "scrollHeight", { configurable: true, value: 2000 });
    Object.defineProperty(scrollView, "clientHeight", { configurable: true, value: 600 });
    Object.defineProperty(scrollView, "scrollTop", { configurable: true, writable: true, value: 1000 });
    fireEvent.scroll(scrollView);
    const toBottomFab = await screen.findByTestId("scroll-to-bottom-fab");
    fireEvent.click(toBottomFab);
    await waitFor(() => {
      expect(screen.queryByTestId("scroll-to-bottom-fab")).toBeNull();
    });
  });

  it("5. Renders ReplyBlock with enhanced contrast, rounded subtle background, and italic deleted state", async () => {
    const dmSession: Session = {
      id: "50005",
      name: "Reply QA",
      content: "Reply",
      payload: { telegram: { chatType: "private", canPost: true } },
    };

    const env = setupWave2Env({
      sessions: [dmSession],
      messagesBySession: {
        "50005": [
          {
            id: "601",
            sessionID: "50005",
            senderID: "50005",
            senderName: "Reply QA",
            time: "2026-12-28T10:00:00Z",
            type: "text",
            content: "Normal reply",
            payload: {
              telegram: {
                reply: {
                  messageID: "600",
                  senderName: "Bob",
                  senderUsername: "bob_dev",
                  snippet: "Previous text",
                  thumbRef: "media://thumb600.jpg",
                  replyToSelf: true,
                },
              },
            },
          },
          {
            id: "602",
            sessionID: "50005",
            senderID: "50006",
            senderName: "Other",
            time: "2026-12-28T10:06:00Z",
            type: "text",
            content: "Deleted reply",
            payload: {
              telegram: {
                reply: {
                  messageID: "599",
                  deleted: true,
                },
              },
            },
          },
        ],
      },
      initialContext: { sessionID: "50005" },
    });

    env.renderApp();
    const quoteBlock = await screen.findByTestId("quote-block");
    expect(quoteBlock.className).toContain("hover:bg-muted/60");
    expect(quoteBlock.className).toContain("rounded-[6px]");
    expect(quoteBlock.className).toContain("tg-reply-self");
    expect(within(quoteBlock).getByTestId("reply-thumb")).toBeInTheDocument();
    expect(quoteBlock).toHaveTextContent("@bob_dev");

    const deletedBlock = await screen.findByTestId("reply-block-deleted");
    expect(deletedBlock.className).toContain("italic");
  });

  it("6. Broadcast channel uses flat bg-background stream, tight neutral comments button, and footer Open Discussion + Mute buttons", async () => {
    const channelSession: Session = {
      id: "-1009001",
      name: "Morning News",
      avatarURL: "media://chan.jpg",
      content: "Release 2.0",
      payload: {
        telegram: {
          chatType: "channel",
          username: "morning_news",
          canPost: false,
          muted: false,
          linkedDiscussionSessionID: "-1009002",
        },
      },
    };
    const discussionGroup: Session = {
      id: "-1009002",
      name: "Morning Discussion",
      content: "Welcome",
      payload: { telegram: { chatType: "supergroup", canPost: true } },
    };

    const env = setupWave2Env({
      sessions: [channelSession, discussionGroup],
      messagesBySession: {
        "-1009001": [
          {
            id: "701",
            sessionID: "-1009001",
            senderID: "-1009001",
            senderName: "Morning News",
            time: "2026-12-28T11:00:00Z",
            type: "text",
            content: "Broadcast flat post content",
            payload: {
              telegram: {
                views: 12041,
                forwards: 268,
                postAuthor: "Mara Ellison",
                replies: { count: 42, discussionSessionID: "-1009002", canComment: true },
              },
            },
          },
        ],
        "-1009002": [
          {
            id: "801",
            sessionID: "-1009002",
            senderID: "123",
            senderName: "Alice",
            time: "2026-12-28T11:05:00Z",
            type: "text",
            content: "Discussion thread welcome",
          },
        ],
      },
      initialContext: { sessionID: "-1009001" },
    });

    const { container } = env.renderApp();
    const card = await screen.findByTestId("broadcast-card");

    // Flat bg-background stream (no gray tg-surface canvas, no outer card border/shadow)
    const scrollEl = container.querySelector("mk-scroll-view")!;
    expect(scrollEl.className).toContain("bg-background");
    expect(scrollEl.className).not.toContain("tg-surface");
    expect(card.className).not.toContain("border");
    expect(card.className).not.toContain("shadow-xs");
    expect(card.querySelector("mk-avatar")).not.toBeNull();

    // Neutral comments button tight below post (no ml-auto push, no tg-brand-pill even when active)
    const commentsBtn = within(card).getByTestId("open-comments-btn");
    expect(commentsBtn.className).toContain("bg-muted");
    expect(commentsBtn.parentElement?.className ?? "").not.toContain("ml-auto");
    fireEvent.click(commentsBtn);
    await waitFor(() => {
      expect(commentsBtn.getAttribute("aria-expanded")).toBe("true");
    });
    expect(commentsBtn.className).toContain("bg-selected");
    expect(commentsBtn.className).not.toContain("tg-brand-pill");

    // Broadcast footer has Open Discussion & Mute quick buttons
    const footer = screen.getByTestId("readonly-channel-footer");
    expect(within(footer).getByTestId("channel-footer-mute-btn")).toBeInTheDocument();
    fireEvent.click(within(footer).getByTestId("channel-footer-open-discussion-btn"));
    expect(await screen.findByText("Discussion thread welcome")).toBeInTheDocument();
  });

  it("7. PinnedBar cycles on body click, omits direct unpin button, and opens pinned-filtered left search via View All Pinned", async () => {
    const groupSession: Session = {
      id: "-1009100",
      name: "Pinned Group",
      content: "Pin test",
      payload: { telegram: { chatType: "supergroup", membership: "joined", canPost: true, canPinMessages: true } },
    };

    const env = setupWave2Env({
      sessions: [groupSession],
      messagesBySession: {
        "-1009100": [
          { id: "901", sessionID: "-1009100", senderID: "1", senderName: "A", time: "2026-12-28T10:00:00Z", type: "text", content: "Pin one" },
          { id: "902", sessionID: "-1009100", senderID: "2", senderName: "B", time: "2026-12-28T10:05:00Z", type: "text", content: "Pin two" },
        ],
      },
      initialContext: { sessionID: "-1009100" },
      pinnedMessagesImpl: async () => ({
        items: [
          { messageID: "901", senderName: "A", snippet: "Pin one" },
          { messageID: "902", senderName: "B", snippet: "Pin two" },
        ],
        totalCount: 2,
      }),
      searchChatImpl: async (args) => ({
        items: args.pinned
          ? [{ message: { id: "901", sessionID: "-1009100", senderID: "1", senderName: "A", type: "text", content: "Pin one" } }]
          : [],
        hasMore: false,
        source: "upstream",
      }),
    });

    env.renderApp();
    const bar = await screen.findByTestId("pinned-bar");
    expect(bar.className).toContain("pl-6");
    expect(within(bar).queryByTestId("pinned-bar-unpin")).toBeNull();
    expect(within(bar).getByTestId("pinned-bar-counter")).toHaveTextContent("置顶 1/2");

    // Clicking body jumps AND cycles to 2/2
    fireEvent.click(within(bar).getByTestId("pinned-bar-jump"));
    expect(within(bar).getByTestId("pinned-bar-counter")).toHaveTextContent("置顶 2/2");

    // Clicking "查看全部置顶" opens left in-chat search with pinned: true
    fireEvent.click(within(bar).getByTestId("pinned-bar-view-all"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith(
        "search.chat",
        expect.objectContaining({ sessionID: "-1009100", pinned: true }),
      );
    });
  });

  it("8. Composer aligns with prototype (rounded-dialog, rows=1, inline T format bar without HTML pill, compact icon send, Bot placeholder, blocked/stopped footers)", async () => {
    const botSession: Session = {
      id: "60001",
      name: "Support Bot",
      content: "Hi",
      payload: {
        telegram: {
          chatType: "bot",
          username: "support_bot",
          canPost: true,
          botCommands: [{ command: "help", description: "Show help" }],
        },
      },
    };
    const blockedUserSession: Session = {
      id: "60002",
      name: "Blocked User",
      content: "Bye",
      payload: {
        telegram: {
          chatType: "private",
          isBlocked: true,
        },
      },
    };
    const stoppedBotSession: Session = {
      id: "60003",
      name: "Stopped Bot",
      content: "Stopped",
      payload: {
        telegram: {
          chatType: "bot",
          isBlocked: true,
        },
      },
    };

    const env = setupWave2Env({
      sessions: [botSession, blockedUserSession, stoppedBotSession],
      messagesBySession: {
        "60001": [{ id: "1", sessionID: "60001", senderID: "60001", senderName: "Support Bot", type: "text", content: "Hello" }],
        "60002": [{ id: "2", sessionID: "60002", senderID: "60002", senderName: "Blocked User", type: "text", content: "Bye" }],
        "60003": [{ id: "3", sessionID: "60003", senderID: "60003", senderName: "Stopped Bot", type: "text", content: "Stopped" }],
      },
      initialContext: { sessionID: "60001" },
    });

    const rendered = env.renderApp();
    await screen.findByText("Hello");

    const textarea = screen.getByRole("textbox") as HTMLTextAreaElement;
    expect(textarea.getAttribute("rows")).toBe("1");
    expect(textarea.closest(".rounded-dialog")).not.toBeNull();

    // No permanent Enter/Shift+Enter hint text
    expect(screen.queryByText("Enter 发送 · Shift + Enter 换行")).toBeNull();

    // Compact icon send button preserves accessible aria-label
    const sendBtn = screen.getByRole("button", { name: "发送" });
    expect(sendBtn.className).toContain("w-[30px]");
    expect(sendBtn.className).toContain("h-7");

    // Toolbar order: attach, emoji, format(T), command(/)
    const toolbar = sendBtn.parentElement!;
    const toolOrder = Array.from(toolbar.querySelectorAll("button"))
      .filter((b) => b !== sendBtn)
      .map((b) => b.getAttribute("data-testid") || b.getAttribute("aria-label"));
    expect(toolOrder).toEqual(["添加附件", "composer-emoji-btn", "composer-format-btn", "composer-command-menu-btn"]);

    // Clicking T opens inline format bar (no blue HTML × pill)
    fireEvent.change(textarea, { target: { value: "bold me" } });
    textarea.setSelectionRange(0, 7);
    fireEvent.click(screen.getByTestId("composer-format-btn"));
    const formatBar = await screen.findByTestId("composer-format-bar");
    fireEvent.click(within(formatBar).getByTestId("format-item-bold"));
    expect(textarea.value).toBe("<b>bold me</b>");
    expect(screen.queryByTestId("composer-parse-mode-pill")).toBeNull();

    // Blocked user footer with Unblock button
    fireEvent.click(screen.getByTestId("session-item-60002"));
    const blockedFooter = await screen.findByTestId("blocked-user-footer");
    fireEvent.click(within(blockedFooter).getByTestId("footer-unblock-user-btn"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.block", { peerID: "60002", blocked: false });
    });

    // Stopped bot footer with Restart Bot button
    fireEvent.click(screen.getByTestId("session-item-60003"));
    const stoppedFooter = await screen.findByTestId("stopped-bot-footer");
    fireEvent.click(within(stoppedFooter).getByTestId("footer-restart-bot-btn"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.block", { peerID: "60003", blocked: false, restartBot: true });
    });

    rendered.unmount();

    // Bot account placeholder shows identity
    const botAcctEnv = setupWave2Env({
      channel: {
        ...channelBotFixture,
        payload: {
          telegram: {
            ...channelBotFixture.payload!.telegram!,
            username: "relay_oncall_bot",
            connectionState: "connected",
          },
        },
      },
      sessions: [{ id: "70001", name: "User DM", content: "Help", payload: { telegram: { chatType: "private", canPost: true } } }],
      messagesBySession: { "70001": [{ id: "10", sessionID: "70001", senderID: "70001", senderName: "User DM", type: "text", content: "Help" }] },
      initialContext: { sessionID: "70001" },
    });
    botAcctEnv.renderApp();
    expect(await screen.findByPlaceholderText("以 @relay_oncall_bot 的身份回复…")).toBeInTheDocument();
  });

  it("9 & 10. Spoiler truly hides text with transparent width-preserving mask, tokens match exact hexes, ActionDialogs use h2 without divider lines, and ActionMenu drops double border", async () => {
    // CSS exact prototype hex tokens & neutral boost bar
    const css = fs.readFileSync(path.resolve(__dirname, "./index.css"), "utf8");
    expect(css).toContain("--tg-surface: #fafafb;");
    expect(css).toContain("--tg-surface: #1c1c1f;");
    expect(css).toContain("--tg-ink: #0b6d99;");
    expect(css).toContain("--tg-ink: #7accf0;");
    expect(css).toContain("--tg-brand-soft: #e6f1f6;");
    expect(css).toContain("--tg-brand-soft: #1f2d35;");
    expect(css).toContain("--tg-brand-border: #9ccbdf;");
    expect(css).toContain("--tg-brand-border: #35586a;");
    expect(css).toMatch(/\.tg-boost-bar\s*>\s*i\s*\{[^}]*background-color:\s*var\(--color-foreground\)/);

    const dmSession: Session = {
      id: "80001",
      name: "Spoiler & Dialog QA",
      content: "Secret",
      payload: { telegram: { chatType: "private", canPost: true } },
    };

    const env = setupWave2Env({
      sessions: [dmSession],
      messagesBySession: {
        "80001": [
          {
            id: "1001",
            sessionID: "80001",
            senderID: "987654321",
            senderName: "Me",
            isSelf: true,
            time: "2026-12-28T10:00:00Z",
            type: "text",
            content: "Top SECRET code",
            payload: {
              telegram: {
                entities: [{ type: "spoiler", offset: 4, length: 6 }],
              },
            },
          },
        ],
      },
      initialContext: { sessionID: "80001" },
    });

    env.renderApp();
    const spoilerBtn = await screen.findByRole("button", { name: "剧透 · 点击显示" });
    // Unrevealed spoiler keeps original text for width stability, hidden via text-transparent + select-none
    expect(spoilerBtn).toHaveTextContent("SECRET");
    expect(spoilerBtn.className).toContain("text-transparent");
    expect(spoilerBtn.className).toContain("select-none");

    // Click to reveal -> inherits body text font (no font-mono text-xs)
    fireEvent.click(spoilerBtn);
    const revealed = screen.getByRole("button", { name: "隐藏剧透" });
    expect(revealed).toHaveTextContent("SECRET");
    expect(revealed.className).not.toContain("font-mono");
    expect(revealed.className).not.toContain("text-xs");

    // ActionMenu has no border-border double stroke & uses text-sm font-normal
    fireEvent.click(screen.getByTestId("msg-more-btn-1001"));
    const menu = await screen.findByTestId("msg-more-menu-1001");
    expect(menu.className).not.toContain("border-border");
    const deleteItem = within(menu).getByTestId("msg-action-delete-1001");
    expect(deleteItem.className).toContain("text-sm");
    expect(deleteItem.className).toContain("font-normal");

    // ActionDialogs uses h2 text-[15px] font-semibold without internal border-b/border-t lines
    fireEvent.click(deleteItem);
    const dlg = await screen.findByTestId("confirm-action-dialog");
    const heading = within(dlg).getByRole("heading", { level: 2 });
    expect(heading.className).toContain("text-[15px]");
    expect(heading.className).toContain("font-semibold");
    expect(dlg.querySelector(".border-b")).toBeNull();
    expect(dlg.querySelector(".border-t")).toBeNull();
  });

  it("M1 regression: ordinary supergroup member with canPinMessages=true and canDeleteMessages=false can pin but NEVER sees Delete on others' messages", async () => {
    const openPinMemberGroup: Session = {
      id: "-1001234567890",
      name: "Public Community",
      content: "Hello",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "public_comm",
          membership: "joined",
          canPost: true,
          canPinMessages: true,
          canDeleteMessages: false,
        },
      },
    };
    const deleteAdminGroup: Session = {
      id: "-1001234567891",
      name: "Moderated Group",
      content: "Mod",
      payload: {
        telegram: {
          chatType: "supergroup",
          membership: "joined",
          canPost: true,
          canPinMessages: false,
          canDeleteMessages: true,
        },
      },
    };

    const env = setupWave2Env({
      sessions: [openPinMemberGroup, deleteAdminGroup],
      messagesBySession: {
        "-1001234567890": [
          {
            id: "301",
            sessionID: "-1001234567890",
            senderID: "10001",
            senderName: "Bob",
            isSelf: false,
            time: "2026-12-28T10:00:00Z",
            type: "text",
            content: "Bob public message",
          },
          {
            id: "302",
            sessionID: "-1001234567890",
            senderID: "987654321",
            senderName: "Me",
            isSelf: true,
            time: "2026-12-28T10:06:00Z",
            type: "text",
            content: "My own message",
          },
        ],
        "-1001234567891": [
          {
            id: "401",
            sessionID: "-1001234567891",
            senderID: "10001",
            senderName: "Bob",
            isSelf: false,
            time: "2026-12-28T10:00:00Z",
            type: "text",
            content: "Bob moderated message",
          },
        ],
      },
      initialContext: { sessionID: "-1001234567890" },
    });

    env.renderApp();
    await screen.findByText("Bob public message");

    // Ordinary member in pin-open supergroup: CAN pin Bob's message, MUST NOT see Delete!
    fireEvent.click(screen.getByTestId("msg-more-btn-301"));
    const menu301 = await screen.findByTestId("msg-more-menu-301");
    expect(within(menu301).getByTestId("msg-action-pin-301")).toBeInTheDocument();
    expect(within(menu301).queryByTestId("msg-action-delete-301")).toBeNull();

    // Own message still has Delete behind ConfirmActionDialog
    fireEvent.click(screen.getByTestId("msg-more-btn-302"));
    const menu302 = await screen.findByTestId("msg-more-menu-302");
    fireEvent.click(within(menu302).getByTestId("msg-action-delete-302"));
    const dlg302 = await screen.findByTestId("confirm-action-dialog");
    expect(env.call.mock.calls.filter(([name]) => name === "message.delete")).toHaveLength(0);
    fireEvent.click(within(dlg302).getByTestId("confirm-action-submit"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.delete", {
        sessionID: "-1001234567890",
        messageIDs: ["302"],
        revoke: true,
      });
    });

    // Admin with canDeleteMessages=true (even with canPinMessages=false) CAN delete Bob's message via confirm dialog
    fireEvent.click(screen.getByTestId("session-item--1001234567891"));
    await screen.findByText("Bob moderated message");
    fireEvent.click(screen.getByTestId("msg-more-btn-401"));
    const menu401 = await screen.findByTestId("msg-more-menu-401");
    expect(within(menu401).queryByTestId("msg-action-pin-401")).toBeNull();
    fireEvent.click(within(menu401).getByTestId("msg-action-delete-401"));
    const dlg401 = await screen.findByTestId("confirm-action-dialog");
    fireEvent.click(within(dlg401).getByTestId("confirm-action-submit"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.delete", {
        sessionID: "-1001234567891",
        messageIDs: ["401"],
        revoke: true,
      });
    });
  });

  it("M2 regression: blocked DM & stopped Bot show footer without opening Inspector, and unblocking/restarting after closing Inspector immediately restores Composer without refetching peer.profile", async () => {
    const botFixture = loadContract<Session>("session_bot.json");
    const blockedBob: Session = {
      id: "10001",
      contactID: "10001",
      name: "Bob Lin",
      content: "Last msg",
      payload: {
        telegram: {
          chatType: "private",
          username: "bob_lin",
          canPost: true,
          canPinMessages: true,
          isBlocked: true,
        },
      },
    };
    const stoppedBot: Session = {
      ...botFixture,
      payload: {
        ...botFixture.payload,
        telegram: {
          ...botFixture.payload!.telegram!,
          isBlocked: true,
        },
      },
    };
    const deletedPeer: Session = {
      id: "30003",
      contactID: "30003",
      name: "Deleted Account",
      content: "Old",
      payload: {
        telegram: {
          chatType: "private",
          isDeleted: true,
        },
      },
    };

    const profileCallsByPeer: Record<string, number> = {};
    const blockedByPeer: Record<string, boolean> = {
      "10001": true,
      [stoppedBot.id]: true,
    };

    const env = setupWave2Env({
      sessions: [blockedBob, stoppedBot, deletedPeer],
      messagesBySession: {
        "10001": [{ id: "1", sessionID: "10001", senderID: "10001", senderName: "Bob Lin", type: "text", content: "Hi Bob" }],
        [stoppedBot.id]: [{ id: "2", sessionID: stoppedBot.id, senderID: stoppedBot.id, senderName: stoppedBot.name ?? "Bot", type: "text", content: "Bot stopped" }],
        "30003": [{ id: "3", sessionID: "30003", senderID: "30003", senderName: "Deleted", type: "text", content: "Ghost" }],
      },
      initialContext: { sessionID: "10001" },
      peerProfileImpl: async (args) => {
        const pid = String(args.peerID ?? "");
        profileCallsByPeer[pid] = (profileCallsByPeer[pid] ?? 0) + 1;
        return {
          peerID: pid,
          peerKind: pid === stoppedBot.id ? "bot" : "user",
          title: pid === stoppedBot.id ? (stoppedBot.name ?? "Bot") : "Bob Lin",
          muted: false,
          isBlocked: Boolean(blockedByPeer[pid]),
        };
      },
    });

    env.renderApp();

    // 1. Directly entering blocked DM without opening Inspector shows blocked footer immediately (profile calls == 0)
    await screen.findByTestId("blocked-user-footer");
    expect(profileCallsByPeer["10001"] ?? 0).toBe(0);
    expect(screen.queryByRole("textbox")).toBeNull();

    // 2. Open Inspector (caches peer.profile with isBlocked=true) -> close Inspector
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    await waitFor(() => {
      expect(profileCallsByPeer["10001"]).toBe(1);
    });
    fireEvent.click(within(inspector).getByTestId("inspector-close-btn"));
    await waitFor(() => {
      expect(screen.queryByTestId("detail-drawer")).toBeNull();
    });

    // 3. Click Unblock -> server updates session & emits block event; peer.profile stays disabled (calls still 1) -> Composer immediately restored!
    blockedByPeer["10001"] = false;
    env.updateSession("10001", (prev) => ({
      ...prev,
      payload: {
        ...prev.payload,
        telegram: { ...prev.payload!.telegram!, isBlocked: false },
      },
    }));
    fireEvent.click(screen.getByTestId("footer-unblock-user-btn"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.block", { peerID: "10001", blocked: false });
    });
    env.emitEvent({
      type: "telegram.session_state.updated",
      data: { channelID: "user:987654321", peerID: "10001", changed: ["block"] },
    });
    await waitFor(() => {
      expect(screen.queryByTestId("blocked-user-footer")).toBeNull();
      expect(screen.getByRole("textbox")).toBeInTheDocument();
    });
    expect(profileCallsByPeer["10001"]).toBe(1);

    // 4. Same exact path for stopped Bot: direct entry -> open & close Inspector -> Restart Bot -> Composer immediately restored!
    fireEvent.click(screen.getByTestId(`session-item-${stoppedBot.id}`));
    await screen.findByTestId("stopped-bot-footer");
    expect(profileCallsByPeer[stoppedBot.id] ?? 0).toBe(0);

    env.emitAction({ kind: "action", id: "info" });
    const botInspector = await screen.findByTestId("detail-drawer");
    await waitFor(() => {
      expect(profileCallsByPeer[stoppedBot.id]).toBe(1);
    });
    fireEvent.click(within(botInspector).getByTestId("inspector-close-btn"));
    await waitFor(() => {
      expect(screen.queryByTestId("detail-drawer")).toBeNull();
    });

    blockedByPeer[stoppedBot.id] = false;
    env.updateSession(stoppedBot.id, (prev) => ({
      ...prev,
      payload: {
        ...prev.payload,
        telegram: { ...prev.payload!.telegram!, isBlocked: false },
      },
    }));
    fireEvent.click(screen.getByTestId("footer-restart-bot-btn"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("peer.block", {
        peerID: stoppedBot.contactID || stoppedBot.id,
        blocked: false,
        restartBot: true,
      });
    });
    env.emitEvent({
      type: "telegram.session_state.updated",
      data: { channelID: "user:987654321", peerID: stoppedBot.id, changed: ["block"] },
    });
    await waitFor(() => {
      expect(screen.queryByTestId("stopped-bot-footer")).toBeNull();
      expect(screen.getByRole("textbox")).toBeInTheDocument();
    });
    expect(profileCallsByPeer[stoppedBot.id]).toBe(1);

    // 5. Deleted peer shows deleted-peer-footer directly without opening Inspector
    fireEvent.click(screen.getByTestId("session-item-30003"));
    await screen.findByTestId("deleted-peer-footer");
    expect(screen.queryByRole("textbox")).toBeNull();
  });

  it("M3 regression: self message switches live from ✓ to ✓✓ via real SessionPayload.readOutboxMaxID (without msg.payload.telegram.read)", async () => {
    const dmSession: Session = {
      id: "10001",
      contactID: "10001",
      name: "Bob Lin",
      content: "Ping",
      payload: {
        telegram: {
          chatType: "private",
          username: "bob_lin",
          canPost: true,
          canPinMessages: true,
          readOutboxMaxID: 0,
        },
      },
    };

    const env = setupWave2Env({
      sessions: [dmSession],
      messagesBySession: {
        "10001": [
          {
            id: "301",
            sessionID: "10001",
            senderID: "987654321",
            senderName: "Me",
            isSelf: true,
            time: "2026-12-28T10:00:00Z",
            type: "text",
            content: "First outgoing message",
          },
          {
            id: "302",
            sessionID: "10001",
            senderID: "987654321",
            senderName: "Me",
            isSelf: true,
            time: "2026-12-28T10:08:00Z",
            type: "text",
            content: "Second outgoing message",
          },
        ],
      },
      initialContext: { sessionID: "10001" },
    });

    env.renderApp();
    await screen.findByText("First outgoing message");

    // Initially readOutboxMaxID=0 -> both 301 and 302 show single check ✓ ("已发送")
    expect(screen.getByTestId("msg-receipt-sent-301")).toHaveAttribute("aria-label", "已发送");
    expect(screen.queryByTestId("msg-receipt-read-301")).toBeNull();
    expect(screen.getByTestId("msg-receipt-sent-302")).toBeInTheDocument();

    // Advance readOutboxMaxID to 301 and deliver real-time read_outbox event -> 301 flips to ✓✓ ("已读"), 302 stays ✓!
    env.updateSession("10001", (prev) => ({
      ...prev,
      payload: {
        ...prev.payload,
        telegram: { ...prev.payload!.telegram!, readOutboxMaxID: 301 },
      },
    }));
    env.emitEvent({
      type: "telegram.session_state.updated",
      data: { channelID: "user:987654321", sessionID: "10001", changed: ["read_outbox"] },
    });

    await waitFor(() => {
      expect(screen.getByTestId("msg-receipt-read-301")).toHaveAttribute("aria-label", "已读");
    });
    expect(screen.queryByTestId("msg-receipt-sent-301")).toBeNull();
    expect(screen.getByTestId("msg-receipt-sent-302")).toBeInTheDocument();
  });

  it("M4 regression: channel footer mute/unmute updates button label immediately even after Inspector was opened and closed", async () => {
    const broadcastFixture = loadContract<Session>("session_broadcast.json");
    const broadcastSession: Session = {
      ...broadcastFixture,
      payload: {
        ...broadcastFixture.payload,
        telegram: {
          ...broadcastFixture.payload!.telegram!,
          canPost: false,
          muted: false,
          muteUntil: 0,
        },
      },
    };

    let profileCalls = 0;
    const env = setupWave2Env({
      sessions: [broadcastSession],
      messagesBySession: {
        [broadcastSession.id]: [
          {
            id: "801",
            sessionID: broadcastSession.id,
            senderID: broadcastSession.id,
            senderName: broadcastSession.name ?? "Channel",
            time: "2026-12-28T10:00:00Z",
            type: "text",
            content: "Channel broadcast post",
          },
        ],
      },
      initialContext: { sessionID: broadcastSession.id },
      peerProfileImpl: async () => {
        profileCalls += 1;
        return {
          peerID: broadcastSession.id,
          peerKind: "channel",
          title: broadcastSession.name ?? "Channel",
          muted: false,
          muteUntil: 0,
        };
      },
    });

    env.renderApp();
    await screen.findByText("Channel broadcast post");

    // 1. Open Inspector (caches peer.profile with muted=false) -> close Inspector
    env.emitAction({ kind: "action", id: "info" });
    const inspector = await screen.findByTestId("detail-drawer");
    await waitFor(() => {
      expect(profileCalls).toBe(1);
    });
    fireEvent.click(within(inspector).getByTestId("inspector-close-btn"));
    await waitFor(() => {
      expect(screen.queryByTestId("detail-drawer")).toBeNull();
    });

    // 2. Click footer Mute -> choose "永久静音" -> session-detail returns muted=true + mute event -> button immediately says "取消静音"
    const muteBtn = screen.getByTestId("channel-footer-mute-btn");
    expect(muteBtn.textContent?.trim()).toBe("静音");
    fireEvent.click(muteBtn);

    env.updateSession(broadcastSession.id, (prev) => ({
      ...prev,
      payload: {
        ...prev.payload,
        telegram: { ...prev.payload!.telegram!, muted: true, muteUntil: 2147483647 },
      },
    }));
    fireEvent.click(await screen.findByTestId("mute-option-forever"));
    env.emitEvent({
      type: "telegram.session_state.updated",
      data: { channelID: "user:987654321", sessionID: broadcastSession.id, changed: ["mute"] },
    });

    await waitFor(() => {
      expect(screen.getByTestId("channel-footer-mute-btn").textContent?.trim()).toBe("取消静音");
    });
    // peer.profile was NOT refetched while Inspector remained closed
    expect(profileCalls).toBe(1);

    // 3. Re-open mute menu -> "永久静音" reflects checked state -> click "取消静音" -> restores exact "静音"
    fireEvent.click(screen.getByTestId("channel-footer-mute-btn"));
    const foreverOpt = await screen.findByTestId("mute-option-forever");
    const unmuteOpt = await screen.findByTestId("mute-option-unmute");
    expect(foreverOpt.querySelector('mk-icon[name="check"]')).not.toBeNull();
    expect(unmuteOpt.querySelector('mk-icon[name="check"]')).toBeNull();
    env.updateSession(broadcastSession.id, (prev) => ({
      ...prev,
      payload: {
        ...prev.payload,
        telegram: { ...prev.payload!.telegram!, muted: false, muteUntil: 0 },
      },
    }));
    fireEvent.click(unmuteOpt);
    env.emitEvent({
      type: "telegram.session_state.updated",
      data: { channelID: "user:987654321", sessionID: broadcastSession.id, changed: ["mute"] },
    });

    await waitFor(() => {
      expect(screen.getByTestId("channel-footer-mute-btn").textContent?.trim()).toBe("静音");
    });

    // Re-open mute menu -> check icon moved exclusively to "取消静音"
    fireEvent.click(screen.getByTestId("channel-footer-mute-btn"));
    const foreverAfter = await screen.findByTestId("mute-option-forever");
    const unmuteAfter = await screen.findByTestId("mute-option-unmute");
    expect(foreverAfter.querySelector('mk-icon[name="check"]')).toBeNull();
    expect(unmuteAfter.querySelector('mk-icon[name="check"]')).not.toBeNull();
    expect(profileCalls).toBe(1);
  });

  it("M5 regression: hides Copy Message Link in private/bot DMs and basic groups while preserving valid t.me links in supergroups/channels", async () => {
    const dmWithUsername: Session = {
      id: "10001",
      contactID: "10001",
      name: "Bob Lin",
      content: "DM",
      payload: { telegram: { chatType: "private", username: "bob_lin", canPost: true } },
    };
    const botWithUsername: Session = {
      id: "20002",
      contactID: "20002",
      name: "Ops Bot",
      content: "Bot",
      payload: { telegram: { chatType: "bot", username: "ops_bot", canPost: true } },
    };
    const basicGroup: Session = {
      id: "-555",
      name: "Small Group",
      content: "Group",
      payload: { telegram: { chatType: "group", canPost: true } },
    };
    const publicChannel: Session = {
      id: "-1009901",
      name: "News Channel",
      content: "Post",
      payload: { telegram: { chatType: "channel", username: "news_chan", canPost: true } },
    };
    const privateChannel: Session = {
      id: "-1009902",
      name: "Private Channel",
      content: "Post",
      payload: { telegram: { chatType: "channel", canPost: true } },
    };

    const env = setupWave2Env({
      sessions: [dmWithUsername, botWithUsername, basicGroup, publicChannel, privateChannel],
      messagesBySession: {
        "10001": [{ id: "301", sessionID: "10001", senderID: "10001", senderName: "Bob Lin", type: "text", content: "Private DM text" }],
        "20002": [{ id: "302", sessionID: "20002", senderID: "20002", senderName: "Ops Bot", type: "text", content: "Bot DM text" }],
        "-555": [{ id: "303", sessionID: "-555", senderID: "10001", senderName: "Bob Lin", type: "text", content: "Basic group text" }],
        "-1009901": [{ id: "501", sessionID: "-1009901", senderID: "-1009901", senderName: "News Channel", type: "text", content: "Public post" }],
        "-1009902": [{ id: "601", sessionID: "-1009902", senderID: "-1009902", senderName: "Private Channel", type: "text", content: "Private post" }],
      },
      initialContext: { sessionID: "10001" },
    });

    env.renderApp();
    await screen.findByText("Private DM text");

    // Private DM with username: HAS copy-text, MUST NOT have copy-link
    fireEvent.click(screen.getByTestId("msg-more-btn-301"));
    const dmMenu = await screen.findByTestId("msg-more-menu-301");
    expect(within(dmMenu).getByTestId("msg-action-copy-text-301")).toBeInTheDocument();
    expect(within(dmMenu).queryByTestId("msg-action-copy-link-301")).toBeNull();

    // Bot DM with username: HAS copy-text, MUST NOT have copy-link
    fireEvent.click(screen.getByTestId("session-item-20002"));
    await screen.findByText("Bot DM text");
    fireEvent.click(screen.getByTestId("msg-more-btn-302"));
    const botMenu = await screen.findByTestId("msg-more-menu-302");
    expect(within(botMenu).getByTestId("msg-action-copy-text-302")).toBeInTheDocument();
    expect(within(botMenu).queryByTestId("msg-action-copy-link-302")).toBeNull();

    // Basic group: MUST NOT have copy-link
    fireEvent.click(screen.getByTestId("session-item--555"));
    await screen.findByText("Basic group text");
    fireEvent.click(screen.getByTestId("msg-more-btn-303"));
    const grpMenu = await screen.findByTestId("msg-more-menu-303");
    expect(within(grpMenu).getByTestId("msg-action-copy-text-303")).toBeInTheDocument();
    expect(within(grpMenu).queryByTestId("msg-action-copy-link-303")).toBeNull();

    // Public channel: copies https://t.me/news_chan/501
    fireEvent.click(screen.getByTestId("session-item--1009901"));
    await screen.findByText("Public post");
    fireEvent.click(screen.getByTestId("msg-more-btn-501"));
    fireEvent.click(within(await screen.findByTestId("msg-more-menu-501")).getByTestId("msg-action-copy-link-501"));
    expect(env.copyText).toHaveBeenCalledWith("https://t.me/news_chan/501");

    // Private channel: copies https://t.me/c/9902/601
    fireEvent.click(screen.getByTestId("session-item--1009902"));
    await screen.findByText("Private post");
    fireEvent.click(screen.getByTestId("msg-more-btn-601"));
    fireEvent.click(within(await screen.findByTestId("msg-more-menu-601")).getByTestId("msg-action-copy-link-601"));
    expect(env.copyText).toHaveBeenCalledWith("https://t.me/c/9902/601");
  });

  it("M6 & LinkPreviewCard source regression: breaks continuation before AND after forwarded messages, and renders real Go link.source", async () => {
    const groupSession: Session = {
      id: "-1008099",
      name: "Forward Group",
      content: "Fwd",
      payload: { telegram: { chatType: "supergroup", membership: "joined", canPost: true } },
    };

    const env = setupWave2Env({
      sessions: [groupSession],
      messagesBySession: {
        "-1008099": [
          {
            id: "300",
            sessionID: "-1008099",
            senderID: "123456789",
            senderName: "Alex",
            time: "2026-12-28T09:59:00Z",
            type: "text",
            content: "Before forward",
          },
          {
            id: "301",
            sessionID: "-1008099",
            senderID: "123456789",
            senderName: "Alex",
            time: "2026-12-28T10:00:00Z",
            type: "text",
            content: "Forwarded content",
            payload: {
              telegram: {
                forward: { fromName: "Jane" },
              },
            },
          },
          {
            id: "302",
            sessionID: "-1008099",
            senderID: "123456789",
            senderName: "Alex",
            time: "2026-12-28T10:01:00Z",
            type: "text",
            content: "First normal after forward",
            payload: {
              link: {
                url: "https://example.org/morning",
                source: "GitHub",
                title: "Morning Repository",
                description: "Source field from Go content.Link",
              },
            },
          },
          {
            id: "303",
            sessionID: "-1008099",
            senderID: "123456789",
            senderName: "Alex",
            time: "2026-12-28T10:02:00Z",
            type: "text",
            content: "Second normal within 5m",
          },
        ],
      },
      initialContext: { sessionID: "-1008099" },
    });

    const { container } = env.renderApp();
    await screen.findByText("Second normal within 5m");

    const el301 = container.querySelector('article[data-message-id="301"]') as HTMLElement;
    const el302 = container.querySelector('article[data-message-id="302"]') as HTMLElement;
    const el303 = container.querySelector('article[data-message-id="303"]') as HTMLElement;

    // 301 (forward) breaks BEFORE forward
    expect(el301.getAttribute("data-continuation")).toBeNull();
    expect(within(el301).getByTestId("forward-header")).toBeInTheDocument();

    // 302 (first normal after forward) breaks AFTER forward -> full header rendered!
    expect(el302.getAttribute("data-continuation")).toBeNull();
    expect(within(el302).getByTestId("sender-name-btn-302")).toBeInTheDocument();

    // 303 (second normal <=5m after 302) merges as continuation!
    expect(el303.getAttribute("data-continuation")).toBe("true");
    expect(within(el303).queryByTestId("sender-name-btn-303")).toBeNull();

    // LinkPreviewCard reads Go's `source` field ("GitHub") instead of falling back to "example.org"
    const linkCard = within(el302).getByTestId("link-preview-card");
    expect(linkCard).toHaveTextContent("GitHub");
    expect(linkCard).not.toHaveTextContent("example.org");
  });

  it("Opus M1 regression: auto-selected first session does NOT auto-call session.mark_read on default/directory/700px entry until explicit user interaction", async () => {
    const unreadDM: Session = {
      id: "30002",
      contactID: "30002",
      name: "Bob Unread",
      content: "Unread ping",
      payload: {
        telegram: {
          chatType: "private",
          username: "bob_unread",
          canPost: true,
          unreadCount: 3,
        },
      },
    };
    const otherDM: Session = {
      id: "30009",
      contactID: "30009",
      name: "Carol Read",
      content: "Hi",
      payload: {
        telegram: {
          chatType: "private",
          username: "carol_read",
          canPost: true,
          unreadCount: 0,
        },
      },
    };
    const unreadMsgs: Message[] = [
      {
        id: "77",
        sessionID: "30002",
        senderID: "30002",
        senderName: "Bob Unread",
        time: "2026-12-28T10:00:00Z",
        type: "text",
        content: "Unread message 77",
      },
    ];

    const markReadCalls = (callMock: ReturnType<typeof vi.fn>) =>
      callMock.mock.calls.filter(([name]) => name === "session.mark_read");

    const chSpy = vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(400);
    const shSpy = vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(400);
    try {
      // 1. Default entry (no sessionID in route): shows first session on right, 0 mark_read calls.
      //    Then user clicks the session in sidebar -> triggers session.mark_read exactly 1 time.
      {
        const env = setupWave2Env({
          sessions: [unreadDM, otherDM],
          messagesBySession: { "30002": unreadMsgs },
        });
        const rendered = env.renderApp();
        await screen.findByText("Unread message 77");
        await act(async () => {
          await Promise.resolve();
        });
        expect(markReadCalls(env.call)).toHaveLength(0);

        // 4a. Explicit click on the auto-selected session in sidebar unlocks mark_read (exactly 1 call).
        fireEvent.click(screen.getByTestId("session-item-30002"));
        await waitFor(() => {
          expect(markReadCalls(env.call)).toHaveLength(1);
        });
        expect(env.call).toHaveBeenCalledWith("session.mark_read", {
          sessionID: "30002",
          maxMessageID: "77",
        });

        // Subsequent interactions do not duplicate mark_read for the same maxMessageID.
        fireEvent.click(screen.getByText("Unread message 77"));
        fireEvent.focus(screen.getByRole("textbox"));
        await act(async () => {
          await Promise.resolve();
        });
        expect(markReadCalls(env.call)).toHaveLength(1);
        rendered.unmount();
      }

      // 2. Entry with view=directory (no sessionID): shows first session on right, 0 mark_read calls.
      //    Clicking inside message stream unlocks mark_read (exactly 1 call).
      {
        const env = setupWave2Env({
          sessions: [unreadDM, otherDM],
          messagesBySession: { "30002": unreadMsgs },
          initialContext: { view: "directory" },
        });
        const rendered = env.renderApp();
        await screen.findByText("Unread message 77");
        await act(async () => {
          await Promise.resolve();
        });
        expect(markReadCalls(env.call)).toHaveLength(0);

        // 4b. Explicit click inside message area unlocks mark_read (exactly 1 call).
        fireEvent.click(screen.getByText("Unread message 77"));
        await waitFor(() => {
          expect(markReadCalls(env.call)).toHaveLength(1);
        });
        rendered.unmount();
      }

      // 3. Narrow 700px viewport with overlay sidebar open (no sessionID): 0 mark_read calls.
      //    Focusing Composer textarea unlocks mark_read (exactly 1 call).
      {
        const env = setupWave2Env({
          sessions: [unreadDM, otherDM],
          messagesBySession: { "30002": unreadMsgs },
          initialContext: { subnav: { docked: false, open: true } },
        });
        Object.defineProperty(window, "innerWidth", {
          configurable: true,
          writable: true,
          value: 700,
        });
        const rendered = env.renderApp();
        await screen.findByText("Unread message 77");
        await act(async () => {
          await Promise.resolve();
        });
        expect(markReadCalls(env.call)).toHaveLength(0);

        // 4c. Focusing Composer textarea unlocks mark_read (exactly 1 call).
        fireEvent.focus(screen.getByRole("textbox"));
        await waitFor(() => {
          expect(markReadCalls(env.call)).toHaveLength(1);
        });
        rendered.unmount();
      }
    } finally {
      chSpy.mockRestore();
      shSpy.mockRestore();
    }
  });

  it("Opus NB #2 regression: 1:1 bot chat allows deleting incoming bot messages behind ConfirmActionDialog", async () => {
    const botSession: Session = {
      id: "61001",
      contactID: "61001",
      name: "Ops Assistant Bot",
      content: "Ready",
      payload: {
        telegram: {
          chatType: "bot",
          username: "ops_assist_bot",
          canPost: true,
        },
      },
    };

    const env = setupWave2Env({
      sessions: [botSession],
      messagesBySession: {
        "61001": [
          {
            id: "810",
            sessionID: "61001",
            senderID: "61001",
            senderName: "Ops Assistant Bot",
            isSelf: false,
            time: "2026-12-28T10:00:00Z",
            type: "text",
            content: "Bot incoming reply",
          },
        ],
      },
      initialContext: { sessionID: "61001" },
    });

    env.renderApp();
    await screen.findByText("Bot incoming reply");

    fireEvent.click(screen.getByTestId("msg-more-btn-810"));
    const menu = await screen.findByTestId("msg-more-menu-810");
    const deleteAction = within(menu).getByTestId("msg-action-delete-810");
    expect(deleteAction).toBeInTheDocument();

    fireEvent.click(deleteAction);
    const confirmDialog = await screen.findByTestId("confirm-action-dialog");
    expect(env.call.mock.calls.filter(([name]) => name === "message.delete")).toHaveLength(0);

    fireEvent.click(within(confirmDialog).getByTestId("confirm-action-submit"));
    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("message.delete", {
        sessionID: "61001",
        messageIDs: ["810"],
        revoke: true,
      });
    });
  });

  it("Sol visual regression: wraps each day's sticky date capsule and messages in its own day-group container so cross-day capsules never overlap", async () => {
    const dmSession: Session = {
      id: "62001",
      name: "Cross Day Chat",
      content: "Today",
      payload: { telegram: { chatType: "private", canPost: true } },
    };

    const env = setupWave2Env({
      sessions: [dmSession],
      messagesBySession: {
        "62001": [
          {
            id: "910",
            sessionID: "62001",
            senderID: "62001",
            senderName: "Cross Day Chat",
            time: "2026-11-28T09:00:00Z",
            type: "text",
            content: "November message",
          },
          {
            id: "911",
            sessionID: "62001",
            senderID: "62001",
            senderName: "Cross Day Chat",
            time: "2026-12-28T09:00:00Z",
            type: "text",
            content: "December message",
          },
        ],
      },
      initialContext: { sessionID: "62001" },
    });

    env.renderApp();
    await screen.findByText("December message");

    const dayGroups = screen.getAllByTestId("date-day-group");
    expect(dayGroups).toHaveLength(2);

    const dividers = screen.getAllByTestId("date-divider");
    expect(dividers).toHaveLength(2);
    // Each sticky date divider MUST be the first child of its own day-group container,
    // NEVER a direct sibling of another day's date divider.
    expect(dayGroups[0].firstElementChild).toBe(dividers[0]);
    expect(dayGroups[1].firstElementChild).toBe(dividers[1]);
    expect(dividers[0].parentElement).toBe(dayGroups[0]);
    expect(dividers[1].parentElement).toBe(dayGroups[1]);
    expect(dividers[0].parentElement).not.toBe(dividers[1].parentElement);
    expect(within(dayGroups[0]).getByText("November message")).toBeInTheDocument();
    expect(within(dayGroups[1]).getByText("December message")).toBeInTheDocument();
  });

  it("Opus R2 M1: layout-induced scroll event (>2px) never unlocks auto mark_read, while keyboard interaction on stream unlocks it once", async () => {
    const unreadSession: Session = {
      id: "63001",
      name: "Pinned Unread Chat",
      content: "Sidebar snippet",
      payload: { telegram: { chatType: "private", canPost: true, unreadCount: 3 } },
    };

    const env = setupWave2Env({
      sessions: [unreadSession],
      messagesBySession: {
        "63001": [
          {
            id: "920",
            sessionID: "63001",
            senderID: "63001",
            senderName: "Pinned Unread Chat",
            time: "2026-12-28T09:00:00Z",
            type: "text",
            content: "Stream unread message 920",
          },
        ],
      },
      initialContext: {},
    });

    env.renderApp();
    const msgEl = await screen.findByText("Stream unread message 920");
    const scrollView = document.querySelector("mk-scroll-view") as HTMLElement;
    expect(scrollView).not.toBeNull();

    // Simulate layout-shift scroll (e.g. PinnedBar appearing 15ms later causing dist > 2px)
    Object.defineProperty(scrollView, "scrollHeight", { configurable: true, value: 800 });
    Object.defineProperty(scrollView, "clientHeight", { configurable: true, value: 400 });
    Object.defineProperty(scrollView, "scrollTop", { configurable: true, value: 360 });
    fireEvent.scroll(scrollView);

    await new Promise((r) => setTimeout(r, 30));
    expect(env.call.mock.calls.filter(([name]) => name === "session.mark_read")).toHaveLength(0);

    // Explicit keyboard navigation inside stream unlocks mark_read exactly once
    fireEvent.keyDown(msgEl, { key: "ArrowUp" });
    await waitFor(() => {
      const markReadCalls = env.call.mock.calls.filter(([name]) => name === "session.mark_read");
      expect(markReadCalls).toHaveLength(1);
    });
  });

  it("Opus R2 M2: prepending an earlier day preserves existing day-group DOM nodes and revealed spoiler state", async () => {
    const dmSession: Session = {
      id: "64001",
      name: "Spoiler History Chat",
      content: "Sidebar preview",
      payload: { telegram: { chatType: "private", canPost: true } },
    };

    const decMsg: Message = {
      id: "951",
      sessionID: "64001",
      senderID: "64001",
      senderName: "Spoiler History Chat",
      time: "2026-12-28T09:00:00Z",
      type: "text",
      content: "Secret today",
      payload: {
        telegram: {
          entities: [{ type: "spoiler", offset: 0, length: 6 }],
        },
      },
    };
    const novMsg: Message = {
      id: "950",
      sessionID: "64001",
      senderID: "64001",
      senderName: "Spoiler History Chat",
      time: "2026-11-28T09:00:00Z",
      type: "text",
      content: "Older November note",
    };

    const env = setupWave2Env({
      sessions: [dmSession],
      messagesBySession: { "64001": [decMsg] },
      initialContext: { sessionID: "64001" },
    });

    const origApiGet = env.apiGet.getMockImplementation();
    env.apiGet.mockImplementation(async (reqPath, options) => {
      if (reqPath === "/sessions/{sessionID}/messages" && options?.path?.sessionID === "64001") {
        if (options?.query?.before === "cursor-nov") {
          return {
            data: { items: [novMsg], pagination: { has_more_before: false } },
          };
        }
        return {
          data: {
            items: [decMsg],
            pagination: { has_more_before: true, before_cursor: "cursor-nov" },
          },
        };
      }
      return origApiGet ? origApiGet(reqPath, options) : { data: {} };
    });

    env.renderApp();
    const spoilerBefore = (await screen.findByText("Secret")).closest("button") as HTMLButtonElement;
    expect(spoilerBefore).not.toBeNull();
    expect(spoilerBefore).toHaveAttribute("aria-pressed", "false");
    const dayGroupBefore = spoilerBefore.closest('[data-testid="date-day-group"]');
    expect(dayGroupBefore).not.toBeNull();

    // Reveal spoiler on Dec 28 message before loading earlier history
    fireEvent.click(spoilerBefore);
    expect(spoilerBefore).toHaveAttribute("aria-pressed", "true");

    // Prepend Nov 28 day group via load-earlier-btn
    const loadEarlierBtn = await screen.findByTestId("load-earlier-btn");
    fireEvent.click(loadEarlierBtn);
    await screen.findByText("Older November note");

    // Existing Dec 28 day-group & spoiler DOM nodes MUST be preserved (not remounted) and spoiler MUST stay revealed
    const spoilerAfter = screen.getByText("Secret").closest("button") as HTMLButtonElement;
    expect(spoilerAfter).toBe(spoilerBefore);
    expect(spoilerAfter.closest('[data-testid="date-day-group"]')).toBe(dayGroupBefore);
    expect(spoilerAfter).toHaveAttribute("aria-pressed", "true");
  });
});
