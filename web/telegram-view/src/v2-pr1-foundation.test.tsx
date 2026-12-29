import fs from "node:fs";
import path from "node:path";
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { buildSelectionQuoteOption } from "./lib/format";
import type {
  Channel,
  Contact,
  Group,
  Message,
  MessageContextResponse,
  Session,
} from "./types/telegram";

const CONTRACT_DIR = path.resolve(__dirname, "../../../testdata/contract");

function loadContract<T>(filename: string): T {
  const raw = fs.readFileSync(path.join(CONTRACT_DIR, filename), "utf8");
  return JSON.parse(raw) as T;
}

const channelUserFixture = loadContract<Channel>("channel_user.json");
const channelBotFixture = loadContract<Channel>("channel_bot.json");

interface TestEnvOptions {
  channel?: Channel;
  sessions: Session[];
  extraSessionsByID?: Record<string, Session>;
  messagesBySession?: Record<string, Message[]>;
  messagePagesBySession?: Record<
    string,
    Record<string, { items: Message[]; pagination?: { has_more_before?: boolean; before_cursor?: string } }>
  >;
  contacts?: Contact[];
  groups?: Group[];
  contactsByID?: Record<string, Contact>;
  searchItems?: Message[];
  messageContextImpl?: (args: Record<string, unknown>) => Promise<MessageContextResponse>;
  openSessionImpl?: (args: Record<string, unknown>) => Promise<Session>;
  postMessageImpl?: (body: Record<string, unknown>) => Promise<unknown>;
  initialContext?: Partial<MorningViewContext>;
}

function setupMockEnv(opts: TestEnvOptions) {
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
    ...opts.initialContext,
  };

  const mutableSessions = [...opts.sessions];
  const extraSessions = { ...(opts.extraSessionsByID ?? {}) };
  const mutableMessagesBySession: Record<string, Message[]> = {};
  for (const [k, v] of Object.entries(opts.messagesBySession ?? {})) {
    mutableMessagesBySession[k] = [...v];
  }
  const contextListeners = new Set<(ctx: MorningViewContext) => void>();
  const actionListeners = new Set<(ev: MorningViewActionEvent) => void>();
  const eventListeners = new Set<(ev: MorningViewEvent<Record<string, unknown>>) => void>();

  const apiGet = vi.fn(
    async (
      reqPath: string,
      options?: MorningChannelApiGetOptions,
    ): Promise<MorningChannelApiGetResult<unknown>> => {
      if (reqPath === "") {
        return { data: { ...baseChannel, id: baseChannel.id || currentContext.channelID || "ch_tg" } };
      }
      if (reqPath === "/sessions") {
        return { data: { items: [...mutableSessions] } };
      }
      if (reqPath === "/sessions/{sessionID}") {
        const sid = options?.path?.sessionID ?? "";
        const found = mutableSessions.find((s) => s.id === sid) ?? extraSessions[sid];
        if (!found) {
          throw Object.assign(new Error("Not found"), { status: 404, code: "common.not_found" });
        }
        return { data: found };
      }
      if (reqPath === "/sessions/{sessionID}/messages") {
        const sid = options?.path?.sessionID ?? "";
        const before = typeof options?.query?.before === "string" ? options.query.before : "";
        const paged = opts.messagePagesBySession?.[sid];
        const pagedEntry = paged?.[before] ?? (before === "END" ? paged?.[""] : undefined);
        if (pagedEntry) {
          return { data: pagedEntry };
        }
        const items = mutableMessagesBySession[sid] ?? [];
        return { data: { items } };
      }
      if (reqPath === "/contacts") {
        return { data: { items: opts.contacts ?? [] } };
      }
      if (reqPath === "/messages/search") {
        return {
          data: {
            groups: [
              {
                channelID: currentContext.channelID || "user:987654321",
                mode: "live" as const,
                items: opts.searchItems ?? [],
              },
            ],
            coverage: {
              liveSearchedChannels: [currentContext.channelID || "user:987654321"],
              backupSearchedChannels: [],
              unsearchedChannels: [],
            },
          },
        };
      }
      if (reqPath === "/groups") {
        return { data: { items: opts.groups ?? [] } };
      }
      if (reqPath === "/contacts/{contactID}") {
        const cid = options?.path?.contactID ?? "";
        const found = opts.contactsByID?.[cid] ?? opts.contacts?.find((c) => c.id === cid);
        return {
          data: found ?? {
            id: cid,
            displayName: cid,
          },
        };
      }
      return { data: {} };
    },
  );

  const apiPost = vi.fn(async (_reqPath: string, options?: MorningChannelApiPostOptions) => {
    if (opts.postMessageImpl) {
      return { data: await opts.postMessageImpl(options?.body ?? {}) };
    }
    return { data: { messages: [{ id: "9901", content: "sent" }] } };
  });

  const call = vi.fn(async (name: string, args?: Record<string, unknown>) => {
    if (name === "folder.list") return { items: [] };
    if (name === "topic.list") return { items: [] };
    if (name === "session.mark_read") return { ok: true };
    if (name === "sync.conversation") return { fetchedMessages: 0, historyExhausted: true };
    if (name === "message.context") {
      if (opts.messageContextImpl) return opts.messageContextImpl(args ?? {});
      return {
        items: [],
        targetFound: false,
        hasOlder: false,
        hasNewer: false,
        source: "local",
      };
    }
    if (name === "session.open") {
      if (opts.openSessionImpl) {
        const opened = await opts.openSessionImpl(args ?? {});
        extraSessions[opened.id] = opened;
        if (!mutableSessions.some((s) => s.id === opened.id)) {
          mutableSessions.unshift(opened);
        }
        return opened;
      }
      const peerID = String(args?.peerID ?? "");
      const created: Session = {
        id: peerID,
        name: "New Direct Chat",
        content: "",
        payload: { telegram: { chatType: "private", canPost: true, membership: "joined" } },
      };
      extraSessions[created.id] = created;
      mutableSessions.unshift(created);
      return created;
    }
    return {};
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
    apiPost,
    call,
    setRoute,
    toast,
    setSessionMessages: (sid: string, next: Message[]) => {
      mutableMessagesBySession[sid] = [...next];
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

describe("Channel View v2 PR #1 (Foundation): @username, Reply/Quote, Selection Quote, JumpWindow, session.open & membership", () => {
  afterEach(() => {
    Reflect.deleteProperty(window, "morning");
    Reflect.deleteProperty(window, "morningKit");
    vi.restoreAllMocks();
  });

  it("DirectorySidebar reads payload.telegram.username & Fragment usernames[], and @username renders across sessions, message headers, forwards & profile popover", async () => {
    const dmSession: Session = {
      id: "10001",
      name: "陈屿",
      content: "压测完成",
      lastMessageTime: "2026-12-27T10:00:00Z",
      payload: {
        telegram: {
          chatType: "private",
          username: "chenyu_dev",
          usernames: ["chenyu_dev", "chenyu_hq"],
          canPost: true,
          historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msg: Message = {
      id: "501",
      sessionID: dmSession.id,
      senderID: "10001",
      senderName: "陈屿",
      time: "2026-12-27T10:00:00Z",
      type: "text",
      content: "看看这条转发",
      payload: {
        telegram: {
          senderUsername: "chenyu_dev",
          forward: {
            fromId: "-100888",
            fromName: "Morning Release",
            fromUsername: "morning_release",
            messageID: "92",
          },
        },
      },
    };

    setupMockEnv({
      sessions: [dmSession],
      messagesBySession: { [dmSession.id]: [msg] },
      contacts: [
        {
          id: "10001",
          displayName: "陈屿",
          payload: {
            telegram: {
              username: "chenyu_dev",
              usernames: ["chenyu_dev", "chenyu_hq"],
            },
          },
        },
      ],
      groups: [
        {
          id: "-100200",
          displayName: "Atlas 平台组",
          payload: {
            telegram: {
              username: "atlas_platform",
              usernames: ["atlas_platform", "atlas_ops"],
              chatType: "supergroup",
            },
          },
        },
      ],
      initialContext: { sessionID: dmSession.id },
    });

    renderApp();

    // Session list shows display name + @username
    const sessRow = await screen.findByTestId("session-item-10001");
    expect(sessRow).toHaveTextContent("陈屿");
    expect(sessRow).toHaveTextContent("@chenyu_dev");

    // Message header shows display name + @username, and forward header shows fromName + @fromUsername
    expect(await screen.findByTestId("sender-username-501")).toHaveTextContent("@chenyu_dev");
    const fwdHeader = screen.getByTestId("forward-header");
    expect(fwdHeader).toHaveTextContent("转发自 Morning Release");
    expect(fwdHeader).toHaveTextContent("@morning_release");

    // L1 Profile popover shows primary @username cleanly without raw numeric ID table
    fireEvent.click(screen.getByTestId("sender-name-btn-501"));
    const popover = await screen.findByTestId("user-profile-popover");
    await waitFor(() => {
      expect(popover).toHaveTextContent("@chenyu_dev");
    });
    fireEvent.click(screen.getByTestId("user-profile-backdrop"));

    // Switch to Contacts (通讯录) tab: reads payload.telegram.username & usernames[] and restores Groups & Channels
    fireEvent.click(screen.getByRole("tab", { name: "通讯录" }));
    const contactRow = await screen.findByTestId("directory-contact-10001");
    expect(contactRow).toHaveTextContent("陈屿");
    expect(contactRow).toHaveTextContent("@chenyu_dev");
    expect(contactRow).toHaveTextContent("@chenyu_hq");
    const groupRow = await screen.findByTestId("directory-group--100200");
    expect(groupRow).toHaveTextContent("Atlas 平台组");
    expect(groupRow).toHaveTextContent("@atlas_platform");
  });

  it("renders all Reply & Quote states (normal, replyToSelf blue bar, 30x30 raw media:// thumb, cross-session badge, partial quote with entities, deleted gray state) and handles cross-session jump + 2.5s quote substring highlight", async () => {
    const groupSession: Session = {
      id: "-100500",
      name: "Atlas 平台组",
      content: "latest",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "atlas_platform",
          canPost: true,
          historySync: { state: "complete", syncedCount: 20, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const releaseSession: Session = {
      id: "-100999",
      name: "Morning Release",
      content: "v2.0",
      payload: {
        telegram: {
          chatType: "channel",
          username: "morning_release",
          canPost: false,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    const msgs: Message[] = [
      {
        id: "100",
        sessionID: groupSession.id,
        senderID: "10001",
        senderName: "方以宁",
        time: "2026-12-27T10:00:00Z",
        type: "text",
        content: "1. 连续 3 个窗口 P99 大于 300ms 立即回滚",
        payload: { telegram: { senderUsername: "fangyining" } },
      },
      {
        id: "101",
        sessionID: groupSession.id,
        senderID: "10002",
        senderName: "陈屿",
        time: "2026-12-27T10:01:00Z",
        type: "text",
        content: "普通回复",
        replyTo: "100",
        payload: {
          telegram: {
            reply: {
              messageID: "100",
              senderID: "10001",
              senderName: "方以宁",
              senderUsername: "fangyining",
              snippet: "1. 连续 3 个窗口 P99 大于 300ms 立即回滚",
            },
          },
        },
      },
      {
        id: "102",
        sessionID: groupSession.id,
        senderID: "10002",
        senderName: "陈屿",
        time: "2026-12-27T10:02:00Z",
        type: "text",
        content: "回复你自己的消息",
        replyTo: "100",
        payload: {
          telegram: {
            reply: {
              messageID: "100",
              senderName: "我",
              replyToSelf: true,
              snippet: "65% 可以，够用",
            },
          },
        },
      },
      {
        id: "103",
        sessionID: groupSession.id,
        senderID: "10002",
        senderName: "陈屿",
        time: "2026-12-27T10:03:00Z",
        type: "text",
        content: "带 30x30 媒体缩略图的回复",
        replyTo: "100",
        payload: {
          telegram: {
            reply: {
              messageID: "100",
              senderName: "方以宁",
              mediaType: "photo",
              thumbRef: "media://file_thumb_01.jpg",
              snippet: "压测图",
            },
          },
        },
      },
      {
        id: "104",
        sessionID: groupSession.id,
        senderID: "10002",
        senderName: "陈屿",
        time: "2026-12-27T10:04:00Z",
        type: "text",
        content: "跨会话引用频道帖子",
        payload: {
          telegram: {
            reply: {
              sessionID: releaseSession.id,
              messageID: "88",
              senderName: "Morning Release",
              sourceTitle: "Morning Release",
              snippet: "Incremental sync is live",
            },
          },
        },
      },
      {
        id: "105",
        sessionID: groupSession.id,
        senderID: "10002",
        senderName: "陈屿",
        time: "2026-12-27T10:05:00Z",
        type: "text",
        content: "建议改成相对基线",
        replyTo: "100",
        payload: {
          telegram: {
            reply: {
              messageID: "100",
              senderName: "方以宁",
              senderUsername: "fangyining",
              snippet: "P99 大于 300ms",
              isQuote: true,
              quoteOffset: 10,
              quoteEntities: [{ type: "bold", offset: 7, length: 5 }],
            },
          },
        },
      },
      {
        id: "106",
        sessionID: groupSession.id,
        senderID: "10002",
        senderName: "陈屿",
        time: "2026-12-27T10:06:00Z",
        type: "text",
        content: "原消息被删掉了",
        replyTo: "99",
        payload: {
          telegram: {
            reply: {
              messageID: "99",
              deleted: true,
            },
          },
        },
      },
    ];

    const env = setupMockEnv({
      sessions: [groupSession, releaseSession],
      messagesBySession: {
        [groupSession.id]: msgs,
        [releaseSession.id]: [
          {
            id: "88",
            sessionID: releaseSession.id,
            senderName: "Morning Release",
            time: "2026-12-27T09:00:00Z",
            type: "text",
            content: "Incremental sync is live",
          },
        ],
      },
      initialContext: { sessionID: groupSession.id },
    });

    const { container } = renderApp();
    await screen.findByText("回复你自己的消息");

    // 1. Reply-to-self blue bar class & attribute
    const msg102 = container.querySelector('article[data-message-id="102"]') as HTMLElement;
    const selfReply = within(msg102).getByTestId("quote-block");
    expect(selfReply).toHaveAttribute("data-reply-self", "true");
    expect(selfReply.className).toContain("tg-reply-self");

    // 2. 30x30 thumbnail using raw media:// ref
    const msg103 = container.querySelector('article[data-message-id="103"]') as HTMLElement;
    const thumb = within(msg103).getByTestId("reply-thumb");
    expect(thumb.tagName.toLowerCase()).toBe("mk-avatar");
    expect(thumb.getAttribute("src")).toBe("media://file_thumb_01.jpg");
    expect(thumb.getAttribute("size")).toBe("30");

    // 3. Partial quote: top-right quote mark icon + bold quoteEntities + clicking highlights target substring
    const msg105 = container.querySelector('article[data-message-id="105"]') as HTMLElement;
    const quoteCard = within(msg105).getByTestId("quote-block");
    expect(quoteCard).toHaveAttribute("data-reply-quote", "true");
    expect(within(quoteCard).getByTestId("reply-quote-icon")).toBeInTheDocument();
    const bold300ms = within(quoteCard).getByText("300ms");
    expect(bold300ms.tagName).toBe("STRONG");

    // Clicking partial quote jumps to same-session loaded msg 100 with flash + quote substring highlight
    fireEvent.click(quoteCard);
    const msg100 = container.querySelector('article[data-message-id="100"]') as HTMLElement;
    await waitFor(() => {
      expect(msg100).toHaveAttribute("data-flashing", "true");
      expect(msg100.className).toContain("tg-msg-flash");
      expect(within(msg100).getByTestId("quote-substring-highlight")).toHaveTextContent("P99 大于 300ms");
    });

    // 4. Deleted original message degraded gray state
    const msg106 = container.querySelector('article[data-message-id="106"]') as HTMLElement;
    const deletedBlock = within(msg106).getByTestId("reply-block-deleted");
    expect(deletedBlock).toHaveTextContent("原消息已删除");
    expect(deletedBlock.tagName).toBe("DIV");

    // 5. Cross-session source badge & clicking switches session to releaseSession and targets msg 88
    const msg104 = container.querySelector('article[data-message-id="104"]') as HTMLElement;
    expect(within(msg104).getByTestId("reply-source-badge")).toHaveTextContent("Morning Release");
    fireEvent.click(within(msg104).getByTestId("quote-block"));
    await waitFor(() => {
      expect(env.setRoute).toHaveBeenCalledWith(
        expect.objectContaining({
          sessionID: releaseSession.id,
          messageID: "88",
        }),
        { replace: false },
      );
    });
  });

  it("supports text selection -> '引用所选' partial quote with entities + clamping to 1024 runes and sends options.quote", async () => {
    // Unit check for 1..1024 rune clamping & shifted entities
    const longText = "🚀".repeat(1100);
    const clamped = buildSelectionQuoteOption(longText, longText, 0);
    expect(Array.from(clamped!.text).length).toBe(1024);
    expect(clamped!.offset).toBe(0);

    const dmSession: Session = {
      id: "10001",
      name: "Bob Lin",
      content: "Hello",
      payload: {
        telegram: {
          chatType: "private",
          username: "bob_lin",
          canPost: true,
          historySync: { state: "complete", syncedCount: 2, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const sourceMsg: Message = {
      id: "301",
      sessionID: dmSession.id,
      senderID: "10001",
      senderName: "Bob Lin",
      time: "2026-12-27T10:00:00Z",
      type: "text",
      content: "Check latency threshold 300ms before rollout",
      payload: {
        telegram: {
          senderUsername: "bob_lin",
          entities: [{ type: "bold", offset: 24, length: 5 }],
        },
      },
    };

    const env = setupMockEnv({
      sessions: [dmSession],
      messagesBySession: { [dmSession.id]: [sourceMsg] },
      initialContext: { sessionID: dmSession.id },
    });

    const { container } = renderApp();
    await screen.findByText("300ms");

    const textBody = container.querySelector('[data-msg-text-body="301"]') as HTMLElement;
    expect(textBody).not.toBeNull();

    // Simulate selecting "latency threshold 300ms" inside message 301
    const firstSpanTextNode = textBody.querySelector("span")?.firstChild as Text;
    const boldTextNode = within(textBody).getByText("300ms").firstChild as Text;
    const range = document.createRange();
    range.setStart(firstSpanTextNode, 6);
    range.setEnd(boldTextNode, 5);
    const mockSel = {
      isCollapsed: false,
      rangeCount: 1,
      anchorNode: firstSpanTextNode,
      focusNode: boldTextNode,
      toString: () => "latency threshold 300ms",
      getRangeAt: () => range,
      removeAllRanges: vi.fn(),
    } as unknown as Selection;
    vi.spyOn(window, "getSelection").mockReturnValue(mockSel);

    fireEvent.mouseUp(textBody);

    const quoteBar = await screen.findByTestId("selection-quote-bar");
    fireEvent.click(within(quoteBar).getByTestId("selection-quote-btn"));

    // Composer displays partial quote preview chip
    const replyBanner = await screen.findByTestId("composer-reply-banner");
    expect(replyBanner).toHaveAttribute("data-reply-mode", "quote");
    expect(within(replyBanner).getByTestId("composer-quote-preview")).toHaveTextContent(
      "latency threshold 300ms",
    );

    // Send reply with partial quote
    const textarea = screen.getByPlaceholderText("发消息给 Bob Lin");
    fireEvent.change(textarea, { target: { value: "Agreed!" } });
    fireEvent.click(screen.getByRole("button", { name: "发送" }));

    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledWith(
        "/messages",
        expect.objectContaining({
          body: {
            sessionID: dmSession.id,
            contents: [{ type: "text", content: "Agreed!", replyToMessageID: "301" }],
            options: {
              quote: {
                text: "latency threshold 300ms",
                offset: 6,
                entities: [{ type: "bold", offset: 18, length: 5 }],
              },
            },
          },
        }),
      );
    });
  });

  it("opens isolated jumpWindow via message.context for unloaded reply targets, supports older/newer paging, offlineBoundary, live message.updated, and '回到刚才的位置' exit", async () => {
    const groupSession: Session = {
      id: "-100777",
      name: "Infra Group",
      content: "latest",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 500, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    const recentMsg: Message = {
      id: "900",
      sessionID: groupSession.id,
      senderID: "10002",
      senderName: "陈屿",
      time: "2026-12-27T12:00:00Z",
      type: "text",
      content: "最新消息，引用很早之前的 #50",
      replyTo: "50",
      payload: {
        telegram: {
          reply: {
            messageID: "50",
            senderName: "方以宁",
            snippet: "旧目标消息 #50",
          },
        },
      },
    };

    const oldTargetMsg: Message = {
      id: "50",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "方以宁",
      time: "2026-12-20T09:00:00Z",
      type: "text",
      content: "旧目标消息 #50",
    };
    const olderMsg: Message = {
      id: "49",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "方以宁",
      time: "2026-12-20T08:50:00Z",
      type: "text",
      content: "更早的上下文 #49",
    };
    const newerMsg: Message = {
      id: "51",
      sessionID: groupSession.id,
      senderID: "10002",
      senderName: "陈屿",
      time: "2026-12-20T09:10:00Z",
      type: "text",
      content: "更新的上下文 #51",
    };

    const env = setupMockEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: [recentMsg] },
      initialContext: { sessionID: groupSession.id },
      messageContextImpl: async (args) => {
        if (args.direction === "around") {
          return {
            items: [oldTargetMsg],
            targetFound: true,
            hasOlder: true,
            hasNewer: true,
            oldestID: "50",
            newestID: "50",
            offlineBoundary: false,
            source: "remote_context",
          };
        }
        if (args.direction === "older") {
          return {
            items: [olderMsg],
            targetFound: true,
            hasOlder: false,
            hasNewer: true,
            oldestID: "49",
            newestID: "49",
            offlineBoundary: true,
            source: "local",
          };
        }
        return {
          items: [newerMsg],
          targetFound: true,
          hasOlder: true,
          hasNewer: false,
          oldestID: "51",
          newestID: "51",
          source: "remote_context",
        };
      },
    });

    renderApp();
    expect(await screen.findByText("最新消息，引用很早之前的 #50")).toBeInTheDocument();

    // Click reply to unloaded message #50 -> enters unified around mode
    fireEvent.click(screen.getByTestId("quote-block"));

    const stream = await screen.findByTestId("message-scroll-view");
    await waitFor(() => {
      expect(stream).toHaveAttribute("data-anchor-mode", "around");
    });
    expect(env.call).toHaveBeenCalledWith("message.context", {
      sessionID: groupSession.id,
      messageID: "50",
      direction: "around",
      limit: 40,
    });
    expect(await within(stream).findByText("旧目标消息 #50")).toBeInTheDocument();
    // Main list message #900 is NOT spliced into around view
    expect(within(stream).queryByText("最新消息，引用很早之前的 #50")).toBeNull();

    // Scroll near top edge -> auto-loads older context and hits offlineBoundary: true
    Object.defineProperty(stream, "scrollHeight", { configurable: true, value: 1200 });
    Object.defineProperty(stream, "clientHeight", { configurable: true, value: 500 });
    stream.scrollTop = 60;
    fireEvent.scroll(stream);
    expect(await within(stream).findByText("更早的上下文 #49")).toBeInTheDocument();
    expect(env.call).toHaveBeenCalledWith("message.context", {
      sessionID: groupSession.id,
      messageID: "50",
      direction: "older",
      limit: 40,
    });
    expect(within(stream).getByTestId("jump-window-offline-boundary")).toBeInTheDocument();

    // Scroll near bottom edge -> auto-loads newer context
    stream.scrollTop = 620;
    fireEvent.scroll(stream);
    expect(await within(stream).findByText("更新的上下文 #51")).toBeInTheDocument();
    expect(env.call).toHaveBeenCalledWith("message.context", {
      sessionID: groupSession.id,
      messageID: "50",
      direction: "newer",
      limit: 40,
    });

    // Live flat message.updated event (Morning host format: Message directly in event.data) updates #50 in real time
    env.emitEvent({
      type: "message.updated",
      data: {
        ...oldTargetMsg,
        channelID: "user:987654321",
        content: "旧目标消息 #50（实时已编辑）",
      },
    });
    expect(await within(stream).findByText("旧目标消息 #50（实时已编辑）")).toBeInTheDocument();

    // Click floating bottom-right '回到刚才的位置' pill -> returns to latest mode cleanly
    const returnPill = screen.getByTestId("jump-window-return-pill");
    expect(returnPill).toHaveTextContent("回到刚才的位置");
    fireEvent.click(returnPill);

    await waitFor(() => {
      expect(screen.getByTestId("message-scroll-view")).toHaveAttribute("data-anchor-mode", "latest");
      expect(screen.getByText("最新消息，引用很早之前的 #50")).toBeInTheDocument();
    });
  });

  it("opens first-time empty DM from group member via session.open with sourceSessionID+sourceMessageID, handles telegram.peer_hash_unavailable gracefully, hides in Bot mode, and enforces membership read-only guards", async () => {
    const groupSession: Session = {
      id: "-100555",
      name: "Core Group",
      content: "Hi",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const leftPrivateGroup: Session = {
      id: "-100556",
      name: "Old Private Group",
      content: "Bye",
      payload: {
        telegram: {
          chatType: "group",
          membership: "left",
          canPost: true,
          historySync: { state: "complete", syncedCount: 1, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const previewChannel: Session = {
      id: "-100557",
      name: "Public Preview",
      content: "Welcome",
      payload: {
        telegram: {
          chatType: "supergroup",
          username: "public_preview",
          membership: "preview",
          canPost: true,
          historySync: { state: "complete", syncedCount: 1, retryAfterSeconds: 0, error: "" },
        },
      },
    };

    const groupMsgs: Message[] = [
      {
        id: "701",
        sessionID: groupSession.id,
        senderID: "20001",
        senderName: "林远",
        time: "2026-12-27T10:00:00Z",
        type: "text",
        content: "第一次在群里发言",
        payload: { telegram: { senderUsername: "linyuan" } },
      },
      {
        id: "702",
        sessionID: groupSession.id,
        senderID: "20002",
        senderName: "神秘成员",
        time: "2026-12-27T10:01:00Z",
        type: "text",
        content: "无 hash 的成员",
      },
    ];

    const env = setupMockEnv({
      sessions: [groupSession, leftPrivateGroup, previewChannel],
      messagesBySession: {
        [groupSession.id]: groupMsgs,
        "20001": [],
        [leftPrivateGroup.id]: [],
        [previewChannel.id]: [],
      },
      openSessionImpl: async (args) => {
        if (args.peerID === "20002") {
          throw Object.assign(new Error("conflict"), {
            status: 409,
            code: "common.conflict",
            data: { errorCode: "telegram.peer_hash_unavailable" },
          });
        }
        return {
          id: "20001",
          name: "林远",
          content: "",
          payload: {
            telegram: {
              chatType: "private",
              username: "linyuan",
              membership: "joined",
              canPost: true,
              historySync: { state: "complete", syncedCount: 0, retryAfterSeconds: 0, error: "" },
            },
          },
        };
      },
      initialContext: { sessionID: groupSession.id },
    });

    const { unmount } = renderApp();

    // 1. telegram.peer_hash_unavailable shows inline error without crashing or switching sessions
    fireEvent.click(await screen.findByTestId("sender-name-btn-702"));
    const mysteryPopover = await screen.findByTestId("user-profile-popover");
    fireEvent.click(within(mysteryPopover).getByTestId("user-profile-message-btn"));

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("session.open", {
        peerID: "20002",
        sourceSessionID: groupSession.id,
        sourceMessageID: "702",
      });
      expect(within(mysteryPopover).getByTestId("user-profile-open-error")).toHaveTextContent(
        "无法解析该用户的会话凭据",
      );
    });
    fireEvent.click(screen.getByTestId("user-profile-backdrop"));

    // 2. First-time empty DM creation via session.open passes sourceSessionID & sourceMessageID, opens empty DM, allows immediate send
    fireEvent.click(screen.getByTestId("sender-name-btn-701"));
    const linyuanPopover = await screen.findByTestId("user-profile-popover");
    fireEvent.click(within(linyuanPopover).getByTestId("user-profile-message-btn"));

    await waitFor(() => {
      expect(env.call).toHaveBeenCalledWith("session.open", {
        peerID: "20001",
        sourceSessionID: groupSession.id,
        sourceMessageID: "701",
      });
      expect(screen.getByTestId("empty-direct-chat")).toBeInTheDocument();
    });

    const dmInput = screen.getByPlaceholderText("发消息给 林远");
    fireEvent.change(dmInput, { target: { value: "你好，第一条私聊！" } });
    fireEvent.click(screen.getByRole("button", { name: "发送" }));
    await waitFor(() => {
      expect(env.apiPost).toHaveBeenCalledWith(
        "/messages",
        expect.objectContaining({
          body: {
            sessionID: "20001",
            contents: [{ type: "text", content: "你好，第一条私聊！" }],
          },
        }),
      );
    });

    // 3. membership === "left" (private group) disables composer and shows read-only invite-link notice
    fireEvent.click(screen.getByTestId("session-item--100556"));
    expect(await screen.findByTestId("membership-left-footer")).toHaveTextContent(
      "需要新的邀请链接",
    );
    expect(screen.queryByRole("textbox")).toBeNull();

    // 4. membership === "preview" disables composer and shows preview notice
    fireEvent.click(screen.getByTestId("session-item--100557"));
    expect(await screen.findByTestId("membership-preview-footer")).toHaveTextContent(
      "正在预览此公开会话",
    );
    expect(screen.queryByRole("textbox")).toBeNull();

    unmount();

    // 5. Bot mode NEVER shows '发消息' in UserProfilePopover
    setupMockEnv({
      channel: channelBotFixture,
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: groupMsgs },
      initialContext: { sessionID: groupSession.id },
    });
    renderApp();
    fireEvent.click(await screen.findByTestId("sender-name-btn-701"));
    const botPopover = await screen.findByTestId("user-profile-popover");
    expect(within(botPopover).queryByTestId("user-profile-message-btn")).toBeNull();
  });

  it("preserves unsent composer drafts per session across session switches and updates deleted reply references live inside jumpWindow", async () => {
    const sessA: Session = {
      id: "1001",
      name: "Alice DM",
      content: "Hi",
      payload: {
        telegram: {
          chatType: "private",
          username: "alice_dm",
          canPost: true,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const sessB: Session = {
      id: "1002",
      name: "Bob DM",
      content: "Hey",
      payload: {
        telegram: {
          chatType: "private",
          username: "bob_dm",
          canPost: true,
          historySync: { state: "complete", syncedCount: 5, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msgWithRemoteReply: Message = {
      id: "400",
      sessionID: sessA.id,
      senderID: "1001",
      senderName: "Alice DM",
      time: "2026-12-27T12:00:00Z",
      type: "text",
      content: "Reply to #10",
      replyTo: "10",
      payload: { telegram: { reply: { messageID: "10", senderName: "Alice DM", snippet: "Target #10" } } },
    };

    const env = setupMockEnv({
      sessions: [sessA, sessB],
      messagesBySession: {
        [sessA.id]: [msgWithRemoteReply],
        [sessB.id]: [],
      },
      messageContextImpl: async () => ({
        items: [
          {
            id: "10",
            sessionID: sessA.id,
            senderID: "1001",
            senderName: "Alice DM",
            time: "2026-12-20T09:00:00Z",
            type: "text",
            content: "Target #10",
          },
          {
            id: "11",
            sessionID: sessA.id,
            senderID: "987654321",
            senderName: "Me",
            isSelf: true,
            time: "2026-12-20T09:01:00Z",
            type: "text",
            content: "Followup #11",
            replyTo: "10",
            payload: { telegram: { reply: { messageID: "10", senderName: "Alice DM", snippet: "Target #10" } } },
          },
        ],
        targetFound: true,
        hasOlder: false,
        hasNewer: false,
        oldestID: "10",
        newestID: "11",
        source: "remote_context",
      }),
      initialContext: { sessionID: sessA.id },
    });

    renderApp();

    // Draft in session A is preserved when switching to session B and back
    const inputA = (await screen.findByPlaceholderText("发消息给 Alice DM")) as HTMLTextAreaElement;
    fireEvent.change(inputA, { target: { value: "Unsent draft for Alice" } });

    fireEvent.click(screen.getByTestId("session-item-1002"));
    const inputB = (await screen.findByPlaceholderText("发消息给 Bob DM")) as HTMLTextAreaElement;
    expect(inputB.value).toBe("");
    fireEvent.change(inputB, { target: { value: "Draft for Bob" } });

    fireEvent.click(screen.getByTestId("session-item-1001"));
    const inputARestored = (await screen.findByPlaceholderText("发消息给 Alice DM")) as HTMLTextAreaElement;
    expect(inputARestored.value).toBe("Unsent draft for Alice");

    // Enter around mode and emit live message.removed for #10 -> #10 disappears, targetDeleted banner shows, and #11's reply becomes '原消息已删除'
    fireEvent.click(screen.getByTestId("quote-block"));
    const stream = await screen.findByTestId("message-scroll-view");
    expect(await within(stream).findByText("Followup #11")).toBeInTheDocument();

    env.emitEvent({
      type: "message.removed",
      data: { channelID: "user:987654321", sessionID: sessA.id, messageIDs: ["10"] },
    });

    await waitFor(() => {
      expect(within(stream).queryByText("Target #10")).toBeNull();
      expect(within(stream).getByTestId("jump-window-target-missing")).toHaveTextContent("目标原消息已被删除");
      expect(within(stream).getByTestId("reply-block-deleted")).toHaveTextContent("原消息已删除");
    });
  });

  it("M8 regression: flat host message.updated updates messages loaded on older jumpWindow pages in-place without refetching/losing page and isolates by sessionID", async () => {
    const groupSession: Session = {
      id: "-100801",
      name: "M8 Group",
      content: "latest",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 500, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const recentMsg: Message = {
      id: "900",
      sessionID: groupSession.id,
      senderID: "10002",
      senderName: "Bob",
      time: "2026-12-27T12:00:00Z",
      type: "text",
      content: "Jump to 50",
      replyTo: "50",
      payload: { telegram: { reply: { messageID: "50", senderName: "Alice", snippet: "anchor 50" } } },
    };
    const anchor50: Message = {
      id: "50",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "Alice",
      time: "2026-12-20T09:00:00Z",
      type: "text",
      content: "anchor 50",
    };
    const old10: Message = {
      id: "10",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "Alice",
      time: "2026-12-18T09:00:00Z",
      type: "text",
      content: "old 10",
    };

    const env = setupMockEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: [recentMsg] },
      initialContext: { sessionID: groupSession.id },
      messageContextImpl: async (args) => {
        if (args.direction === "around") {
          return {
            items: [anchor50],
            targetFound: true,
            hasOlder: true,
            hasNewer: false,
            oldestID: "50",
            newestID: "50",
            source: "remote_context",
          };
        }
        return {
          items: [old10],
          targetFound: true,
          hasOlder: false,
          hasNewer: true,
          oldestID: "10",
          newestID: "10",
          source: "remote_context",
        };
      },
    });

    renderApp();
    fireEvent.click(await screen.findByTestId("quote-block"));
    const stream = await screen.findByTestId("message-scroll-view");
    expect(await within(stream).findByText("anchor 50")).toBeInTheDocument();

    // Scroll near top edge to auto-load older message 10
    Object.defineProperty(stream, "scrollHeight", { configurable: true, value: 1000 });
    Object.defineProperty(stream, "clientHeight", { configurable: true, value: 500 });
    stream.scrollTop = 40;
    fireEvent.scroll(stream);
    expect(await within(stream).findByText("old 10")).toBeInTheDocument();
    const contextCallsBeforeEvent = env.call.mock.calls.filter(([n]) => n === "message.context").length;

    // Cross-session flat message.updated with same ID "10" must be ignored
    env.emitEvent({
      type: "message.updated",
      data: {
        id: "10",
        channelID: "user:987654321",
        sessionID: "-100999",
        senderID: "10001",
        senderName: "Alice",
        type: "text",
        content: "wrong session edit",
      },
    });
    expect(within(stream).getByText("old 10")).toBeInTheDocument();
    expect(within(stream).queryByText("wrong session edit")).toBeNull();

    // Real Morning host flat message.updated for message 10 updates in-place with zero extra context refetches
    env.emitEvent({
      type: "message.updated",
      data: {
        id: "10",
        channelID: "user:987654321",
        sessionID: groupSession.id,
        senderID: "10001",
        senderName: "Alice",
        time: old10.time,
        type: "text",
        content: "edited 10",
      },
    });

    await waitFor(() => {
      expect(within(stream).getByText("edited 10")).toBeInTheDocument();
      expect(within(stream).queryByText("old 10")).toBeNull();
      expect(within(stream).getByText("anchor 50")).toBeInTheDocument();
    });
    const contextCallsAfterEvent = env.call.mock.calls.filter(([n]) => n === "message.context").length;
    expect(contextCallsAfterEvent).toBe(contextCallsBeforeEvent);
  });

  it("M9 regression: cross-session reply jump to target 50 opens isolated jumpWindow via message.context immediately without looping main message.list", async () => {
    const sourceSession: Session = {
      id: "-100901",
      name: "Source Group",
      content: "Cross reply",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 10, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const targetSession: Session = {
      id: "-100902",
      name: "Target Channel",
      content: "Latest 900",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 5000, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const crossReplyMsg: Message = {
      id: "1200",
      sessionID: sourceSession.id,
      senderID: "10002",
      senderName: "Bob",
      time: "2026-12-27T12:00:00Z",
      type: "text",
      content: "See old post #50",
      payload: {
        telegram: {
          reply: {
            sessionID: targetSession.id,
            messageID: "50",
            senderName: "Alice",
            sourceTitle: "Target Channel",
            snippet: "Historical target #50",
          },
        },
      },
    };

    const env = setupMockEnv({
      sessions: [sourceSession, targetSession],
      messagesBySession: { [sourceSession.id]: [crossReplyMsg] },
      messagePagesBySession: {
        [targetSession.id]: {
          END: {
            items: [
              {
                id: "900",
                sessionID: targetSession.id,
                senderID: "10001",
                senderName: "Alice",
                time: "2026-12-27T11:59:00Z",
                type: "text",
                content: "Recent message 900",
              },
            ],
            pagination: { has_more_before: true, before_cursor: "cur_899" },
          },
          cur_899: {
            items: [
              {
                id: "899",
                sessionID: targetSession.id,
                senderID: "10001",
                senderName: "Alice",
                time: "2026-12-27T11:58:00Z",
                type: "text",
                content: "Should never be auto-fetched",
              },
            ],
            pagination: { has_more_before: true, before_cursor: "cur_898" },
          },
        },
      },
      messageContextImpl: async (args) => ({
        items: [
          {
            id: String(args.messageID),
            sessionID: targetSession.id,
            senderID: "10001",
            senderName: "Alice",
            time: "2026-12-01T09:00:00Z",
            type: "text",
            content: "Historical target #50",
          },
        ],
        targetFound: true,
        hasOlder: true,
        hasNewer: true,
        oldestID: "50",
        newestID: "50",
        source: "remote_context",
      }),
      initialContext: { sessionID: sourceSession.id },
    });

    const { container } = renderApp();
    fireEvent.click(await screen.findByTestId("quote-block"));

    // Should switch to targetSession, open around mode via message.context for #50, and highlight it
    expect(await screen.findByText("Historical target #50")).toBeInTheDocument();
    const stream = screen.getByTestId("message-scroll-view");
    expect(stream).toHaveAttribute("data-anchor-mode", "around");
    expect(env.call).toHaveBeenCalledWith("message.context", {
      sessionID: targetSession.id,
      messageID: "50",
      direction: "around",
      limit: 40,
    });
    const targetRow = container.querySelector('article[data-message-id="50"]');
    expect(targetRow).toHaveAttribute("data-flashing", "true");

    // Main message.list must ONLY have fetched initial END page (never looped cur_899!)
    const targetListCalls = env.apiGet.mock.calls.filter(
      ([reqPath, opt]) => reqPath === "/sessions/{sessionID}/messages" && opt?.path?.sessionID === targetSession.id,
    );
    expect(targetListCalls).toHaveLength(1);
    expect(targetListCalls[0]?.[1]?.query?.before).toBe("END");
  });

  it("M10 regression: paging newer in jumpWindow hands off cleanly back to main list on overlap with loaded message 900 so live message.created renders normally", async () => {
    const groupSession: Session = {
      id: "-100950",
      name: "M10 Group",
      content: "latest",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 200, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msg900: Message = {
      id: "900",
      sessionID: groupSession.id,
      senderID: "10002",
      senderName: "Bob",
      time: "2026-12-27T12:00:00Z",
      type: "text",
      content: "Main loaded message 900",
      replyTo: "50",
      payload: { telegram: { reply: { messageID: "50", senderName: "Alice", snippet: "Old message 50" } } },
    };
    const msg50: Message = {
      id: "50",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "Alice",
      time: "2026-12-20T09:00:00Z",
      type: "text",
      content: "Old message 50",
    };
    const msg51: Message = {
      id: "51",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "Alice",
      time: "2026-12-20T09:05:00Z",
      type: "text",
      content: "Intermediate message 51",
    };
    const msg901: Message = {
      id: "901",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "Alice",
      time: "2026-12-27T12:05:00Z",
      type: "text",
      content: "New live message 901",
    };

    const env = setupMockEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: [msg900] },
      initialContext: { sessionID: groupSession.id },
      messageContextImpl: async (args) => {
        if (args.direction === "around") {
          return {
            items: [msg50],
            targetFound: true,
            hasOlder: false,
            hasNewer: true,
            oldestID: "50",
            newestID: "50",
            source: "remote_context",
          };
        }
        // Paging newer returns [51, 900], overlapping main list's loaded 900!
        return {
          items: [msg51, msg900],
          targetFound: true,
          hasOlder: true,
          hasNewer: false,
          oldestID: "51",
          newestID: "900",
          source: "remote_context",
        };
      },
    });

    const { container } = renderApp();
    expect(await screen.findByText("Main loaded message 900")).toBeInTheDocument();

    // Enter around mode for unloaded reply 50
    fireEvent.click(screen.getByTestId("quote-block"));
    const stream = await screen.findByTestId("message-scroll-view");
    expect(await within(stream).findByText("Old message 50")).toBeInTheDocument();
    expect(stream).toHaveAttribute("data-anchor-mode", "around");

    // M14 #2: Scroll near bottom edge -> auto-loads newer until hasNewer=false (isAtLiveTail=true)
    // WITHOUT flashing/switching query key! Live message.created(901) appends directly to tail page!
    Object.defineProperty(stream, "scrollHeight", { configurable: true, value: 1000 });
    Object.defineProperty(stream, "clientHeight", { configurable: true, value: 500 });
    stream.scrollTop = 450;
    fireEvent.scroll(stream);
    await waitFor(() => {
      expect(screen.getByText("Main loaded message 900")).toBeInTheDocument();
      expect(container.querySelector("mk-scroll-view")).toHaveAttribute("at-end", "true");
    });
    expect(screen.getByText("Intermediate message 51")).toBeInTheDocument();
    // Return-to-previous-position pill remains available
    expect(screen.getByTestId("jump-window-return-pill")).toBeInTheDocument();

    // Subsequent live message.created event appends directly at the live tail with 0 GET /messages!
    env.setSessionMessages(groupSession.id, [msg900, msg901]);
    env.emitEvent({
      type: "message.created",
      data: {
        channelID: "user:987654321",
        ...msg901,
      },
    });
    expect(await within(container.querySelector("mk-scroll-view") as HTMLElement).findByText("New live message 901")).toBeInTheDocument();
  });

  it("R2-5 regression: clicking the same search hit or same loaded reply a second time after returning triggers a fresh jump/scroll", async () => {
    const groupSession: Session = {
      id: "-100960",
      name: "R2-5 Group",
      content: "latest",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 200, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const loadedTarget100: Message = {
      id: "100",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "Alice",
      time: "2026-12-27T10:00:00Z",
      type: "text",
      content: "Loaded target 100",
    };
    const replyTo100: Message = {
      id: "105",
      sessionID: groupSession.id,
      senderID: "10002",
      senderName: "Bob",
      time: "2026-12-27T10:05:00Z",
      type: "text",
      content: "Replying to loaded 100",
      replyTo: "100",
      payload: {
        telegram: {
          reply: { messageID: "100", senderName: "Alice", snippet: "Loaded target 100" },
        },
      },
    };
    const unloadedSearchHit8801: Message = {
      id: "8801",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "Alice",
      time: "2026-12-10T09:00:00Z",
      type: "text",
      content: "Historical search hit 8801",
    };

    const env = setupMockEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: [loadedTarget100, replyTo100] },
      searchItems: [unloadedSearchHit8801],
      messageContextImpl: async () => ({
        items: [unloadedSearchHit8801],
        targetFound: true,
        hasOlder: false,
        hasNewer: false,
        oldestID: "8801",
        newestID: "8801",
        source: "remote_context",
      }),
      initialContext: { sessionID: groupSession.id },
    });

    const { container } = renderApp();
    expect(await screen.findByText("Replying to loaded 100")).toBeInTheDocument();

    // Path A: Search 8801 -> click hit -> Return -> click same hit 8801 again -> message.context called 2 times
    env.emitAction({ kind: "action", id: "search" });
    const searchInput = within(await screen.findByTestId("in-session-search")).getByRole("searchbox");
    fireEvent.change(searchInput, { target: { value: "8801" } });
    const hitBtn = await within(screen.getByTestId("in-session-search")).findByTestId(
      "inchat-hit-8801",
    );
    expect(hitBtn).toHaveTextContent("search hit 8801");
    expect(hitBtn.querySelector("mark")).toHaveTextContent("8801");

    fireEvent.click(hitBtn);
    await waitFor(() => {
      expect(screen.getByTestId("message-scroll-view")).toHaveAttribute("data-anchor-mode", "around");
    });
    expect(env.call.mock.calls.filter(([n]) => n === "message.context")).toHaveLength(1);

    fireEvent.click(screen.getByTestId("jump-window-return-pill"));
    await waitFor(() => {
      expect(screen.getByTestId("message-scroll-view")).toHaveAttribute("data-anchor-mode", "latest");
    });

    fireEvent.click(hitBtn);
    await waitFor(() => {
      expect(screen.getByTestId("message-scroll-view")).toHaveAttribute("data-anchor-mode", "around");
    });
    expect(env.call.mock.calls.filter(([n]) => n === "message.context")).toHaveLength(2);

    fireEvent.click(screen.getByTestId("jump-window-return-pill"));
    await waitFor(() => {
      expect(screen.getByTestId("message-scroll-view")).toHaveAttribute("data-anchor-mode", "latest");
    });

    // Path B: Click reply to loaded 100 -> Return -> click same reply again -> scrollToKey(100, center) called 2 times
    const scrollView = container.querySelector("mk-scroll-view") as MkScrollViewElement;
    const scrollToKeySpy = vi.fn((_key?: string, _opts?: { align?: string; highlight?: boolean }) => true);
    scrollView.scrollToKey = scrollToKeySpy;

    const replyCard = screen.getByTestId("quote-block");
    fireEvent.click(replyCard);
    await waitFor(() => {
      expect(
        scrollToKeySpy.mock.calls.filter((c) => c[0] === "100" && (c[1] as { align?: string })?.align === "center"),
      ).toHaveLength(1);
    });

    fireEvent.click(screen.getByTestId("jump-window-return-pill"));
    await waitFor(() => {
      expect(screen.queryByTestId("jump-window-return-pill")).toBeNull();
    });

    fireEvent.click(replyCard);
    await waitFor(() => {
      expect(
        scrollToKeySpy.mock.calls.filter((c) => c[0] === "100" && (c[1] as { align?: string })?.align === "center"),
      ).toHaveLength(2);
    });
  });

  it("R2-6 regression: clicking '回到刚才的位置' restores scrollTop=432 after both overlap handoff and in-main-list loaded reply jump", async () => {
    const groupSession: Session = {
      id: "-100970",
      name: "R2-6 Group",
      content: "latest",
      payload: {
        telegram: {
          chatType: "supergroup",
          canPost: true,
          historySync: { state: "complete", syncedCount: 200, retryAfterSeconds: 0, error: "" },
        },
      },
    };
    const msg100: Message = {
      id: "100",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "Alice",
      time: "2026-12-27T10:00:00Z",
      type: "text",
      content: "Loaded target 100",
    };
    const msg900: Message = {
      id: "900",
      sessionID: groupSession.id,
      senderID: "10002",
      senderName: "Bob",
      time: "2026-12-27T12:00:00Z",
      type: "text",
      content: "Main msg 900 replying to unloaded 50",
      replyTo: "50",
      payload: {
        telegram: {
          reply: { messageID: "50", senderName: "Alice", snippet: "Unloaded 50" },
        },
      },
    };
    const msg901: Message = {
      id: "901",
      sessionID: groupSession.id,
      senderID: "10002",
      senderName: "Bob",
      time: "2026-12-27T12:01:00Z",
      type: "text",
      content: "Main msg 901 replying to loaded 100",
      replyTo: "100",
      payload: {
        telegram: {
          reply: { messageID: "100", senderName: "Alice", snippet: "Loaded target 100" },
        },
      },
    };
    const msg50: Message = {
      id: "50",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "Alice",
      time: "2026-12-20T09:00:00Z",
      type: "text",
      content: "Unloaded 50",
    };
    const msg51: Message = {
      id: "51",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "Alice",
      time: "2026-12-20T09:05:00Z",
      type: "text",
      content: "Intermediate 51",
    };
    const msg902: Message = {
      id: "902",
      sessionID: groupSession.id,
      senderID: "10001",
      senderName: "Alice",
      time: "2026-12-27T12:05:00Z",
      type: "text",
      content: "Live message 902 after handoff",
    };

    const env = setupMockEnv({
      sessions: [groupSession],
      messagesBySession: { [groupSession.id]: [msg100, msg900, msg901] },
      messageContextImpl: async (args) => {
        if (args.direction === "around") {
          return {
            items: [msg50],
            targetFound: true,
            hasOlder: false,
            hasNewer: true,
            oldestID: "50",
            newestID: "50",
            source: "remote_context",
          };
        }
        return {
          items: [msg51, msg900],
          targetFound: true,
          hasOlder: true,
          hasNewer: false,
          oldestID: "51",
          newestID: "900",
          source: "remote_context",
        };
      },
      initialContext: { sessionID: groupSession.id },
    });

    const { container } = renderApp();
    expect(await screen.findByText("Main msg 900 replying to unloaded 50")).toBeInTheDocument();

    // Path A: Latest scrollTop=432 -> jump to unloaded 50 (around mode) -> page newer to 900 ->
    // click '回到刚才的位置' -> restores latest mode & scrollTop=432 & pill disappears
    const mainScrollBefore = container.querySelector("mk-scroll-view") as MkScrollViewElement;
    mainScrollBefore.scrollTop = 432;

    const msg900Row = container.querySelector('article[data-message-id="900"]') as HTMLElement;
    fireEvent.click(within(msg900Row).getByTestId("quote-block"));
    const aroundScroll = await screen.findByTestId("message-scroll-view");
    expect(await within(aroundScroll).findByText("Unloaded 50")).toBeInTheDocument();
    expect(aroundScroll).toHaveAttribute("data-anchor-mode", "around");

    Object.defineProperty(aroundScroll, "scrollHeight", { configurable: true, value: 1000 });
    Object.defineProperty(aroundScroll, "clientHeight", { configurable: true, value: 500 });
    aroundScroll.scrollTop = 450;
    fireEvent.scroll(aroundScroll);
    expect(await within(aroundScroll).findByText("Main msg 900 replying to unloaded 50")).toBeInTheDocument();

    fireEvent.click(screen.getByTestId("jump-window-return-pill"));
    await waitFor(() => {
      expect(screen.queryByTestId("jump-window-return-pill")).toBeNull();
      const restoredScroll = container.querySelector("mk-scroll-view") as MkScrollViewElement;
      expect(restoredScroll).toHaveAttribute("data-anchor-mode", "latest");
      expect(restoredScroll.scrollTop).toBe(432);
    });
    const mainScrollAfterReturn = container.querySelector("mk-scroll-view") as MkScrollViewElement;
    // END cache stays clean and live message.created still works
    expect(container.querySelector('article[data-message-id="50"]')).toBeNull();
    expect(container.querySelector('article[data-message-id="51"]')).toBeNull();
    env.setSessionMessages(groupSession.id, [msg100, msg900, msg901, msg902]);
    env.emitEvent({
      type: "message.created",
      data: { channelID: "user:987654321", ...msg902 },
    });
    expect(await within(mainScrollAfterReturn).findByText("Live message 902 after handoff")).toBeInTheDocument();

    // Path B: Main list scrollTop=432 -> click already-loaded reply 100 -> scrollTop moves to 125 ->
    // click '回到刚才的位置' -> restores scrollTop=432
    mainScrollAfterReturn.scrollTop = 432;
    const msg901Row = container.querySelector('article[data-message-id="901"]') as HTMLElement;
    fireEvent.click(within(msg901Row).getByTestId("quote-block"));
    await waitFor(() => {
      expect(screen.getByTestId("jump-window-return-pill")).toBeInTheDocument();
    });
    mainScrollAfterReturn.scrollTop = 125;

    fireEvent.click(screen.getByTestId("jump-window-return-pill"));
    await waitFor(() => {
      expect(screen.queryByTestId("jump-window-return-pill")).toBeNull();
      expect(mainScrollAfterReturn.scrollTop).toBe(432);
    });
  });
});
