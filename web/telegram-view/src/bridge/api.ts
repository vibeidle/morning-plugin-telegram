import type {
  BoostsStatusResponse,
  CallbackClickResponse,
  Channel,
  ChatSearchKind,
  CommonGroupsResponse,
  Contact,
  ContactManageAction,
  ContactManageResponse,
  FolderListResponse,
  Group,
  GroupInviteResponse,
  GroupMemberFilter,
  GroupMembersResponse,
  MarkSessionReadResponse,
  Message,
  MessageContextDirection,
  MessageContextResponse,
  MessageDeleteResponse,
  MessageEditResponse,
  MessageForwardResponse,
  MessagePinResponse,
  MessageReportResponse,
  OnlineCountResponse,
  Page,
  PeerBlockResponse,
  PeerNotifySetResponse,
  PeerPresenceResponse,
  PeerProfile,
  PeerReportReason,
  PeerReportResponse,
  PeerResolveResponse,
  PeerShareContactResponse,
  PinnedMessagesResponse,
  PollVoteResponse,
  PostCommentsPage,
  PublicPeerSearchResponse,
  SearchChatResponse,
  SearchHitMessage,
  SendQuoteOption,
  Session,
  SessionLeaveAction,
  SessionLeaveResponse,
  SharedCountEntry,
  SharedCountsResponse,
  SharedMediaKind,
  SharedMediaResponse,
  SyncConversationResponse,
  TopicListResponse,
  TranscribeAudioResponse,
  UserPresence,
} from "@/types/telegram";
import { getMorningBridge, getMorningClient } from "./kit";

export const TELEGRAM_ADMIN_PAGE_ID = "plugin:telegram/main";

export class ApiError extends Error {
  readonly status: number;
  readonly code?: string;
  readonly data: unknown;

  constructor(status: number, message: string, code?: string, data?: unknown) {
    super(message || `HTTP ${status}`);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
    this.data = data;
  }
}

export function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

export function extractErrorCode(err: unknown): string | undefined {
  if (err instanceof ApiError && err.code) return err.code;
  if (!isPlainObject(err)) return undefined;
  const topCode = typeof err.code === "string" && err.code ? err.code : undefined;
  const data = err.data;
  let nestedCode: string | undefined;
  if (isPlainObject(data)) {
    if (typeof data.errorCode === "string" && data.errorCode) nestedCode = data.errorCode;
    else if (typeof data.code === "string" && data.code) nestedCode = data.code;
  }
  if (nestedCode && (!topCode || topCode.startsWith("common."))) return nestedCode;
  return topCode ?? nestedCode;
}

export function normalizeBridgeError(err: unknown, fallback = "Request failed"): ApiError {
  if (err instanceof ApiError) return err;
  const e = (isPlainObject(err) ? err : {}) as Partial<MorningBridgeError>;
  const status = typeof e.status === "number" && e.status >= 100 ? e.status : 500;
  const message =
    err instanceof Error
      ? err.message || fallback
      : isPlainObject(err) && typeof err.message === "string"
        ? err.message
        : fallback;
  return new ApiError(status, message, extractErrorCode(err), e.data);
}

export function isToolNotFoundError(err: unknown): boolean {
  const code = extractErrorCode(err);
  if (code === "channel.tool_not_found") return true;
  if (err instanceof ApiError) return err.status === 404 && code === "channel.tool_not_found";
  return false;
}

export function isReadOnlyForbiddenError(err: unknown): boolean {
  if (err instanceof ApiError) return err.status === 403;
  if (isPlainObject(err) && typeof err.status === "number") return err.status === 403;
  return false;
}

export interface DataResult<T> {
  data: T;
  fromBackup: boolean;
  seq: number;
}

export interface MessageSearchGroup {
  channelID?: string;
  mode?: "live" | "backup";
  items?: Message[];
  pagination?: {
    afterCursor?: string;
    hasMore?: boolean;
  };
}

export interface UnsearchedChannelInfo {
  channelID: string;
  reason: string;
  error?: string;
}

export interface MessageSearchCoverage {
  liveSearchedChannels?: string[];
  backupSearchedChannels?: string[];
  unsearchedChannels?: UnsearchedChannelInfo[];
}

export interface RawMessageSearchResp {
  groups?: MessageSearchGroup[];
  coverage?: MessageSearchCoverage;
  items?: Message[];
}

export interface FlattenedSearchResult {
  items: Message[];
  coverage?: MessageSearchCoverage;
  unsearchedError?: string;
}

function cleanQuery(
  raw?: Record<string, string | number | boolean | Record<string, unknown> | undefined>,
): MorningChannelApiGetOptions["query"] {
  if (!raw) return undefined;
  const out: Record<string, string | number | boolean | Record<string, unknown>> = {};
  for (const [k, v] of Object.entries(raw)) {
    if (v !== undefined && v !== "") out[k] = v;
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

let responseSeq = 0;

async function apiGet<T>(
  path: MorningChannelApiGetPath,
  options?: {
    path?: Record<string, string>;
    query?: Record<string, string | number | boolean | Record<string, unknown> | undefined>;
    signal?: AbortSignal;
  },
): Promise<DataResult<T>> {
  try {
    const query = cleanQuery(options?.query);
    const res = await getMorningClient().api.get<T>(
      path,
      options?.path || query || options?.signal
        ? {
            ...(options?.path ? { path: options.path } : {}),
            ...(query ? { query } : {}),
            ...(options?.signal ? { signal: options.signal } : {}),
          }
        : undefined,
    );
    return {
      data: res.data,
      fromBackup: res.source === "backup",
      seq: ++responseSeq,
    };
  } catch (err) {
    throw normalizeBridgeError(err);
  }
}

async function apiPost<T>(
  path: MorningChannelApiPostPath,
  body?: Record<string, unknown>,
  signal?: AbortSignal,
): Promise<T> {
  try {
    const res = await getMorningClient().api.post<T>(path, {
      ...(body ? { body } : {}),
      ...(signal ? { signal } : {}),
    });
    return res.data;
  } catch (err) {
    throw normalizeBridgeError(err);
  }
}

/**
 * Calls an unprefixed Telegram Channel extension tool via Bridge v1 client.call().
 */
export async function callExtensionTool<T>(name: string, args: Record<string, unknown> = {}): Promise<T> {
  try {
    const raw = await getMorningClient().call<unknown>(name, args);
    return isPlainObject(raw) && "result" in raw && raw.result !== undefined ? (raw.result as T) : (raw as T);
  } catch (err) {
    throw normalizeBridgeError(err);
  }
}

// --- Standard Morning Channel API (api.get / api.post) ---

export function fetchChannel(signal?: AbortSignal): Promise<DataResult<Channel>> {
  return apiGet<Channel>("", { signal });
}

export function fetchSessions(
  params?: {
    limit?: number;
    after?: string;
    before?: string;
    filter?: Record<string, unknown>;
  },
  signal?: AbortSignal,
): Promise<DataResult<Page<Session>>> {
  return apiGet<Page<Session>>("/sessions", {
    query: {
      limit: params?.limit ?? 100,
      after: params?.after,
      before: params?.before,
      filter: params?.filter,
    },
    signal,
  });
}

export function fetchSessionDetail(sessionID: string, signal?: AbortSignal): Promise<DataResult<Session>> {
  return apiGet<Session>("/sessions/{sessionID}", {
    path: { sessionID },
    signal,
  });
}

export function fetchMessages(
  sessionID: string,
  params?: {
    subsessionID?: string;
    before?: string;
    after?: string;
    limit?: number;
  },
  signal?: AbortSignal,
): Promise<DataResult<Page<Message>>> {
  return apiGet<Page<Message>>("/sessions/{sessionID}/messages", {
    path: { sessionID },
    query: {
      subsessionID: params?.subsessionID,
      before: params?.before,
      after: params?.after,
      limit: params?.limit ?? 50,
    },
    signal,
  });
}

/**
 * Queries Morning's GET /api/v1/channels/{channelID}/messages/search using the canonical `keyword`
 * query parameter and flattens the `{ groups: [{ items }], coverage }` response envelope.
 */
export async function searchMessages(
  params: {
    keyword: string;
    sessionID?: string;
    subsessionID?: string;
    after?: string;
    limit?: number;
  },
  signal?: AbortSignal,
): Promise<DataResult<FlattenedSearchResult>> {
  const res = await apiGet<RawMessageSearchResp>("/messages/search", {
    query: {
      keyword: params.keyword,
      sessionID: params.sessionID,
      subsessionID: params.subsessionID,
      after: params.after,
      limit: params.limit ?? 40,
    },
    signal,
  });

  const raw = res.data ?? {};
  const items: Message[] = Array.isArray(raw.groups)
    ? raw.groups.flatMap((g) => (Array.isArray(g.items) ? g.items : []))
    : Array.isArray(raw.items)
      ? raw.items
      : [];

  const firstUnsearched = raw.coverage?.unsearchedChannels?.[0];
  const unsearchedError = firstUnsearched
    ? firstUnsearched.error || firstUnsearched.reason
    : undefined;

  return {
    fromBackup: res.fromBackup,
    seq: res.seq,
    data: {
      items,
      coverage: raw.coverage,
      unsearchedError,
    },
  };
}

export interface DirectoryListParams {
  cursor?: string;
  after?: string;
  limit?: number;
  keyword?: string;
}

export function fetchContacts(
  paramsOrSignal?: DirectoryListParams | AbortSignal,
  signalArg?: AbortSignal,
): Promise<DataResult<Page<Contact>>> {
  const isSignal = typeof AbortSignal !== "undefined" && paramsOrSignal instanceof AbortSignal;
  const params = isSignal ? undefined : (paramsOrSignal as DirectoryListParams | undefined);
  const signal = isSignal ? (paramsOrSignal as AbortSignal) : signalArg;
  const afterCursor = params?.after ?? params?.cursor;
  return apiGet<Page<Contact>>("/contacts", {
    query: {
      limit: params?.limit ?? 100,
      after: afterCursor,
      keyword: params?.keyword,
    },
    signal,
  });
}

export function fetchContactDetail(contactID: string, signal?: AbortSignal): Promise<DataResult<Contact>> {
  return apiGet<Contact>("/contacts/{contactID}", { path: { contactID }, signal });
}

export function fetchGroups(
  paramsOrSignal?: DirectoryListParams | AbortSignal,
  signalArg?: AbortSignal,
): Promise<DataResult<Page<Group>>> {
  const isSignal = typeof AbortSignal !== "undefined" && paramsOrSignal instanceof AbortSignal;
  const params = isSignal ? undefined : (paramsOrSignal as DirectoryListParams | undefined);
  const signal = isSignal ? (paramsOrSignal as AbortSignal) : signalArg;
  const afterCursor = params?.after ?? params?.cursor;
  return apiGet<Page<Group>>("/groups", {
    query: {
      limit: params?.limit ?? 100,
      after: afterCursor,
      keyword: params?.keyword,
    },
    signal,
  });
}

export interface SendMessageInput {
  sessionID: string;
  subsessionID?: string;
  content: string;
  replyToMessageID?: string;
  quote?: SendQuoteOption;
  media?: MorningSendMedia[];
  parseMode?: "HTML" | "Markdown" | "MarkdownV2";
}

export interface SendMessagesResponse {
  messages?: Message[];
  data?: {
    telegram?: {
      albumMessageIDs?: string[];
    };
  };
}

function normalizeSendQuote(quote?: SendQuoteOption): SendQuoteOption | undefined {
  if (!quote) return undefined;
  const runes = Array.from(quote.text);
  if (runes.length === 0) return undefined;
  const text = runes.length > 1024 ? runes.slice(0, 1024).join("") : quote.text;
  const offset = typeof quote.offset === "number" && Number.isFinite(quote.offset) && quote.offset >= 0
    ? Math.floor(quote.offset)
    : 0;
  return {
    text,
    ...(offset > 0 ? { offset } : { offset: 0 }),
    ...(quote.entities && quote.entities.length > 0 ? { entities: quote.entities } : {}),
  };
}

export function sendMessage(input: SendMessageInput): Promise<SendMessagesResponse> {
  const part: MorningSendContentPart = {
    type: input.media && input.media.length > 0 ? input.media[0].type || "file" : "text",
    content: input.content,
    ...(input.media && input.media.length > 0 ? { media: input.media } : {}),
    ...(input.replyToMessageID ? { replyToMessageID: input.replyToMessageID } : {}),
  };
  const normalizedQuote = input.replyToMessageID ? normalizeSendQuote(input.quote) : undefined;
  const options: Record<string, unknown> = {};
  if (input.parseMode) options.parseMode = input.parseMode;
  if (normalizedQuote) options.quote = normalizedQuote;

  return apiPost<SendMessagesResponse>("/messages", {
    sessionID: input.sessionID,
    ...(input.subsessionID ? { subsessionID: input.subsessionID } : {}),
    contents: [part],
    ...(Object.keys(options).length > 0 ? { options } : {}),
  });
}

// --- Unprefixed Telegram Extension Tools (SPEC §5.2) ---

export function listTopics(sessionID: string, options?: { refresh?: boolean; limit?: number }): Promise<TopicListResponse> {
  return callExtensionTool<TopicListResponse>("topic.list", {
    sessionID,
    ...(options?.refresh ? { refresh: true } : {}),
    ...(options?.limit ? { limit: options.limit } : {}),
  });
}

export function listFolders(options?: { refresh?: boolean }): Promise<FolderListResponse> {
  return callExtensionTool<FolderListResponse>("folder.list", options?.refresh ? { refresh: true } : {});
}

export function editMessage(args: {
  sessionID: string;
  messageID: string;
  content: string;
  parseMode?: "HTML" | "Markdown" | "MarkdownV2";
}): Promise<MessageEditResponse> {
  return callExtensionTool<MessageEditResponse>("message.edit", args);
}

export function deleteMessages(args: {
  sessionID: string;
  messageIDs: string[];
  revoke?: boolean;
}): Promise<MessageDeleteResponse> {
  return callExtensionTool<MessageDeleteResponse>("message.delete", args);
}

export function reactMessage(args: {
  sessionID: string;
  messageID: string;
  emoji?: string;
  customEmojiID?: string;
  remove?: boolean;
}): Promise<{ ok: boolean }> {
  return callExtensionTool<{ ok: boolean }>("message.react", args);
}

export function syncConversation(args: {
  sessionID: string;
  subsessionID?: string;
  maxPages?: number;
  refreshMeta?: boolean;
}): Promise<SyncConversationResponse> {
  return callExtensionTool<SyncConversationResponse>("sync.conversation", args);
}

export function clickCallbackButton(args: {
  sessionID: string;
  messageID: string;
  callbackData: string;
}): Promise<CallbackClickResponse> {
  return callExtensionTool<CallbackClickResponse>("callback.click", args);
}

export function markSessionRead(args: {
  sessionID: string;
  subsessionID?: string;
  maxMessageID?: string;
}): Promise<MarkSessionReadResponse> {
  return callExtensionTool<MarkSessionReadResponse>("session.mark_read", {
    sessionID: args.sessionID,
    ...(args.subsessionID ? { subsessionID: args.subsessionID } : {}),
    ...(args.maxMessageID ? { maxMessageID: args.maxMessageID } : {}),
  });
}

export function fetchPostComments(args: {
  sessionID: string;
  messageID: string;
  before?: string;
  after?: string;
  limit?: number;
}): Promise<PostCommentsPage> {
  return callExtensionTool<PostCommentsPage>("post.comments", args);
}

export function votePoll(args: {
  sessionID: string;
  messageID: string;
  optionIds: string[];
}): Promise<PollVoteResponse> {
  return callExtensionTool<PollVoteResponse>("poll.vote", args);
}

export function resolvePeer(query: string): Promise<PeerResolveResponse> {
  return callExtensionTool<PeerResolveResponse>("peer.resolve", { query });
}

export function fetchMessageContext(
  args: {
    sessionID: string;
    subsessionID?: string;
    messageID: string;
    direction?: MessageContextDirection;
    limit?: number;
  },
  signal?: AbortSignal,
): Promise<MessageContextResponse> {
  if (signal?.aborted) {
    return Promise.reject(new DOMException("Aborted", "AbortError"));
  }
  const req = callExtensionTool<MessageContextResponse>("message.context", {
    sessionID: args.sessionID,
    ...(args.subsessionID ? { subsessionID: args.subsessionID } : {}),
    messageID: args.messageID,
    ...(args.direction ? { direction: args.direction } : {}),
    ...(args.limit ? { limit: args.limit } : {}),
  });
  if (!signal) return req;
  return new Promise<MessageContextResponse>((resolve, reject) => {
    const onAbort = () => reject(new DOMException("Aborted", "AbortError"));
    signal.addEventListener("abort", onAbort, { once: true });
    req.then(
      (res) => {
        signal.removeEventListener("abort", onAbort);
        if (signal.aborted) {
          reject(new DOMException("Aborted", "AbortError"));
          return;
        }
        resolve(res);
      },
      (err) => {
        signal.removeEventListener("abort", onAbort);
        reject(err);
      },
    );
  });
}

export function openSession(args: {
  peerID: string;
  sourceSessionID?: string;
  sourceMessageID?: string;
}): Promise<Session> {
  return callExtensionTool<Session>("session.open", {
    peerID: args.peerID,
    ...(args.sourceSessionID ? { sourceSessionID: args.sourceSessionID } : {}),
    ...(args.sourceMessageID ? { sourceMessageID: args.sourceMessageID } : {}),
  });
}

// --- PR #2a Read-Only Inspector & Presence Tools (SPEC §4.2) ---

export function fetchPeerProfile(args: {
  peerID: string;
  sourceSessionID?: string;
  sourceMessageID?: string;
  refresh?: boolean;
}): Promise<PeerProfile> {
  return callExtensionTool<PeerProfile>("peer.profile", {
    peerID: args.peerID,
    ...(args.sourceSessionID ? { sourceSessionID: args.sourceSessionID } : {}),
    ...(args.sourceMessageID ? { sourceMessageID: args.sourceMessageID } : {}),
    ...(args.refresh ? { refresh: true } : {}),
  });
}

export async function fetchPeerPresence(userIDs: readonly string[]): Promise<PeerPresenceResponse> {
  const unique = Array.from(new Set(userIDs.map((id) => id.trim()).filter(Boolean)));
  if (unique.length === 0) {
    return { items: {} };
  }
  const merged: Record<string, UserPresence> = {};
  for (let offset = 0; offset < unique.length; offset += 200) {
    const chunk = unique.slice(offset, offset + 200);
    const res = await callExtensionTool<PeerPresenceResponse>("peer.presence", { userIDs: chunk });
    if (isPlainObject(res) && isPlainObject(res.items)) {
      Object.assign(merged, res.items as PeerPresenceResponse["items"]);
    }
  }
  return { items: merged };
}

export async function fetchGroupMembers(args: {
  sessionID: string;
  filter?: GroupMemberFilter;
  query?: string;
  offset?: number;
  limit?: number;
}): Promise<GroupMembersResponse> {
  const res = await callExtensionTool<GroupMembersResponse>("group.members", {
    sessionID: args.sessionID,
    ...(args.filter ? { filter: args.filter } : {}),
    ...(args.query ? { query: args.query } : {}),
    ...(typeof args.offset === "number" ? { offset: args.offset } : {}),
    ...(typeof args.limit === "number" ? { limit: args.limit } : {}),
  });
  return {
    members: Array.isArray(res?.members) ? res.members : [],
    totalCount: typeof res?.totalCount === "number" ? res.totalCount : 0,
    hasMore: Boolean(res?.hasMore),
    ...(typeof res?.nextOffset === "number" ? { nextOffset: res.nextOffset } : {}),
    ...(res?.hidden ? { hidden: true } : {}),
    ...(typeof res?.scope === "string" ? { scope: res.scope } : {}),
  };
}

export async function fetchCommonGroups(args: {
  userID: string;
  sourceSessionID?: string;
  sourceMessageID?: string;
  maxID?: number;
  limit?: number;
}): Promise<CommonGroupsResponse> {
  const res = await callExtensionTool<CommonGroupsResponse>("peer.common_groups", {
    userID: args.userID,
    ...(args.sourceSessionID ? { sourceSessionID: args.sourceSessionID } : {}),
    ...(args.sourceMessageID ? { sourceMessageID: args.sourceMessageID } : {}),
    ...(typeof args.maxID === "number" && Number.isFinite(args.maxID) && args.maxID > 0
      ? { maxID: Math.floor(args.maxID) }
      : {}),
    ...(typeof args.limit === "number" ? { limit: args.limit } : {}),
  });
  const rawNext = res?.nextMaxID;
  const nextMaxID =
    typeof rawNext === "number" && Number.isFinite(rawNext) && rawNext > 0
      ? Math.floor(rawNext)
      : undefined;
  return {
    groups: Array.isArray(res?.groups) ? res.groups : [],
    hasMore: Boolean(res?.hasMore),
    ...(nextMaxID !== undefined ? { nextMaxID } : {}),
  };
}

export async function fetchOnlineCount(sessionID: string): Promise<OnlineCountResponse> {
  const res = await callExtensionTool<OnlineCountResponse>("peer.online_count", { sessionID });
  return {
    onlineCount: typeof res?.onlineCount === "number" ? res.onlineCount : 0,
    ...(typeof res?.cachedAt === "string" ? { cachedAt: res.cachedAt } : {}),
  };
}

export function fetchBoosts(sessionID: string): Promise<BoostsStatusResponse> {
  return callExtensionTool<BoostsStatusResponse>("peer.boosts", { sessionID });
}

export async function fetchPinnedMessages(args: {
  sessionID: string;
  subsessionID?: string;
  limit?: number;
}): Promise<PinnedMessagesResponse> {
  const res = await callExtensionTool<PinnedMessagesResponse>("message.pinned", {
    sessionID: args.sessionID,
    ...(args.subsessionID ? { subsessionID: args.subsessionID } : {}),
    ...(typeof args.limit === "number" ? { limit: args.limit } : {}),
  });
  const items = Array.isArray(res?.items) ? res.items : [];
  return {
    items,
    totalCount: typeof res?.totalCount === "number" ? res.totalCount : items.length,
  };
}

// --- PR #2b Write Action Tools (SPEC §4.3) ---

export function setPeerNotify(args: {
  sessionID: string;
  muted: boolean;
  muteUntil?: number;
}): Promise<PeerNotifySetResponse> {
  return callExtensionTool<PeerNotifySetResponse>("peer.notify_set", {
    sessionID: args.sessionID,
    muted: args.muted,
    ...(typeof args.muteUntil === "number" ? { muteUntil: args.muteUntil } : {}),
  });
}

export function manageContact(args: {
  action: ContactManageAction;
  userID: string;
  sourceSessionID?: string;
  sourceMessageID?: string;
  firstName?: string;
  lastName?: string;
  phone?: string;
}): Promise<ContactManageResponse> {
  return callExtensionTool<ContactManageResponse>("contact.manage", {
    action: args.action,
    userID: args.userID,
    ...(args.sourceSessionID ? { sourceSessionID: args.sourceSessionID } : {}),
    ...(args.sourceMessageID ? { sourceMessageID: args.sourceMessageID } : {}),
    ...(args.firstName ? { firstName: args.firstName } : {}),
    ...(args.lastName ? { lastName: args.lastName } : {}),
    ...(args.phone ? { phone: args.phone } : {}),
  });
}

export function setPeerBlock(args: {
  peerID: string;
  sourceSessionID?: string;
  sourceMessageID?: string;
  blocked: boolean;
  restartBot?: boolean;
}): Promise<PeerBlockResponse> {
  return callExtensionTool<PeerBlockResponse>("peer.block", {
    peerID: args.peerID,
    ...(args.sourceSessionID ? { sourceSessionID: args.sourceSessionID } : {}),
    ...(args.sourceMessageID ? { sourceMessageID: args.sourceMessageID } : {}),
    blocked: args.blocked,
    ...(args.restartBot !== undefined ? { restartBot: args.restartBot } : {}),
  });
}

export async function inviteToGroup(args: {
  sessionID: string;
  userIDs: string[];
}): Promise<GroupInviteResponse> {
  const res = await callExtensionTool<GroupInviteResponse>("group.invite", {
    sessionID: args.sessionID,
    userIDs: args.userIDs,
  });
  return {
    ok: res?.ok !== false,
    invited: Array.isArray(res?.invited) ? res.invited : [],
    skipped: Array.isArray(res?.skipped) ? res.skipped : [],
  };
}

export function leaveOrJoinSession(args: {
  sessionID: string;
  action: SessionLeaveAction;
}): Promise<SessionLeaveResponse> {
  return callExtensionTool<SessionLeaveResponse>("session.leave", {
    sessionID: args.sessionID,
    action: args.action,
  });
}

export function reportPeer(args: {
  peerID: string;
  sourceSessionID?: string;
  sourceMessageID?: string;
  reason: PeerReportReason;
  message?: string;
}): Promise<PeerReportResponse> {
  return callExtensionTool<PeerReportResponse>("peer.report", {
    peerID: args.peerID,
    ...(args.sourceSessionID ? { sourceSessionID: args.sourceSessionID } : {}),
    ...(args.sourceMessageID ? { sourceMessageID: args.sourceMessageID } : {}),
    reason: args.reason,
    ...(args.message ? { message: args.message } : {}),
  });
}

export async function reportMessages(args: {
  sessionID: string;
  messageIDs: string[];
  option?: string;
  message?: string;
}): Promise<MessageReportResponse> {
  const res = await callExtensionTool<MessageReportResponse>("message.report", {
    sessionID: args.sessionID,
    messageIDs: args.messageIDs,
    ...(args.option !== undefined ? { option: args.option } : {}),
    ...(args.message !== undefined ? { message: args.message } : {}),
  });
  return {
    status: res?.status ?? "reported",
    ...(typeof res?.title === "string" ? { title: res.title } : {}),
    ...(typeof res?.option === "string" && res.option ? { option: res.option } : {}),
    ...(Array.isArray(res?.options) ? { options: res.options } : {}),
    ...(typeof res?.commentOptional === "boolean" ? { commentOptional: res.commentOptional } : {}),
  };
}

export function forwardMessages(args: {
  fromSessionID: string;
  toSessionID: string;
  toSubsessionID?: string;
  messageIDs: string[];
}): Promise<MessageForwardResponse> {
  return callExtensionTool<MessageForwardResponse>("message.forward", {
    fromSessionID: args.fromSessionID,
    toSessionID: args.toSessionID,
    ...(args.toSubsessionID ? { toSubsessionID: args.toSubsessionID } : {}),
    messageIDs: args.messageIDs,
  });
}

export function pinMessage(args: {
  sessionID: string;
  messageID: string;
  unpin?: boolean;
  silent?: boolean;
}): Promise<MessagePinResponse> {
  return callExtensionTool<MessagePinResponse>("message.pin", {
    sessionID: args.sessionID,
    messageID: args.messageID,
    ...(args.unpin !== undefined ? { unpin: args.unpin } : {}),
    ...(args.silent !== undefined ? { silent: args.silent } : {}),
  });
}

export function shareContact(args: {
  userID: string;
  sourceSessionID?: string;
  sourceMessageID?: string;
  toSessionID: string;
  toSubsessionID?: string;
}): Promise<PeerShareContactResponse> {
  return callExtensionTool<PeerShareContactResponse>("peer.share_contact", {
    userID: args.userID,
    ...(args.sourceSessionID ? { sourceSessionID: args.sourceSessionID } : {}),
    ...(args.sourceMessageID ? { sourceMessageID: args.sourceMessageID } : {}),
    toSessionID: args.toSessionID,
    ...(args.toSubsessionID ? { toSubsessionID: args.toSubsessionID } : {}),
  });
}

// --- PR #3 Shared Media, In-Chat Search, Public Peer Discovery & Voice Transcription (SPEC §4.2–§4.3) ---

function normalizeOffsetID(raw: unknown): number | undefined {
  if (typeof raw === "number" && Number.isFinite(raw) && raw > 0) {
    return Math.floor(raw);
  }
  if (typeof raw === "string") {
    const trimmed = raw.trim();
    if (!trimmed) return undefined;
    const parsed = Number(trimmed);
    if (Number.isFinite(parsed) && parsed > 0) {
      return Math.floor(parsed);
    }
  }
  return undefined;
}

export async function fetchSharedCounts(args: {
  sessionID: string;
  subsessionID?: string;
}): Promise<SharedCountsResponse> {
  const res = await callExtensionTool<SharedCountsResponse>("peer.shared_counts", {
    sessionID: args.sessionID,
    ...(args.subsessionID ? { subsessionID: args.subsessionID } : {}),
  });
  const counts: Record<string, SharedCountEntry> = {};
  if (isPlainObject(res) && isPlainObject(res.counts)) {
    for (const [key, entry] of Object.entries(res.counts)) {
      if (isPlainObject(entry) && typeof entry.count === "number" && Number.isFinite(entry.count)) {
        counts[key] = {
          count: Math.max(0, Math.floor(entry.count)),
          ...(entry.inexact ? { inexact: true } : {}),
        };
      }
    }
  }
  return {
    counts,
    ...(isPlainObject(res) && typeof res.scope === "string" && res.scope ? { scope: res.scope } : {}),
  };
}

export async function fetchSharedMedia(args: {
  sessionID: string;
  subsessionID?: string;
  kind: SharedMediaKind;
  query?: string;
  offsetID?: number | string;
  limit?: number;
}): Promise<SharedMediaResponse> {
  const numericOffset = normalizeOffsetID(args.offsetID);
  const res = await callExtensionTool<SharedMediaResponse>("peer.shared_media", {
    sessionID: args.sessionID,
    ...(args.subsessionID ? { subsessionID: args.subsessionID } : {}),
    kind: args.kind,
    ...(args.query?.trim() ? { query: args.query.trim() } : {}),
    ...(numericOffset !== undefined ? { offsetID: numericOffset } : {}),
    ...(typeof args.limit === "number" ? { limit: args.limit } : {}),
  });
  const nextOffsetID = isPlainObject(res) ? normalizeOffsetID(res.nextOffsetID) : undefined;
  return {
    items: isPlainObject(res) && Array.isArray(res.items) ? (res.items as Message[]) : [],
    hasMore: Boolean(isPlainObject(res) && res.hasMore && nextOffsetID),
    ...(nextOffsetID ? { nextOffsetID } : {}),
    ...(isPlainObject(res) && typeof res.totalCount === "number" ? { totalCount: res.totalCount } : {}),
    ...(isPlainObject(res) && typeof res.scope === "string" && res.scope ? { scope: res.scope } : {}),
  };
}

export async function searchChat(args: {
  sessionID: string;
  subsessionID?: string;
  query?: string;
  fromUserID?: string;
  kind?: ChatSearchKind;
  pinned?: boolean;
  mentions?: boolean;
  offsetID?: number | string;
  limit?: number;
}): Promise<SearchChatResponse> {
  const payload: Record<string, unknown> = {
    sessionID: args.sessionID,
  };
  if (args.subsessionID) payload.subsessionID = args.subsessionID;
  if (args.query?.trim()) payload.query = args.query.trim();
  if (args.fromUserID) payload.fromUserID = args.fromUserID;
  if (args.kind && args.kind !== "all") payload.kind = args.kind;
  if (args.pinned) payload.pinned = true;
  if (args.mentions) payload.mentions = true;
  const numericOffset = normalizeOffsetID(args.offsetID);
  if (numericOffset !== undefined) payload.offsetID = numericOffset;
  if (typeof args.limit === "number") payload.limit = args.limit;

  const raw = await callExtensionTool<unknown>("search.chat", payload);
  if (!isPlainObject(raw) || (!Array.isArray(raw.items) && typeof raw.source !== "string")) {
    throw new ApiError(404, "search.chat is not available", "channel.tool_not_found");
  }
  const items: SearchHitMessage[] = Array.isArray(raw.items)
    ? raw.items.filter(
        (entry): entry is SearchHitMessage =>
          isPlainObject(entry) && isPlainObject(entry.message) && typeof entry.message.id === "string",
      )
    : [];
  const nextOffsetID = normalizeOffsetID(raw.nextOffsetID);
  return {
    items,
    hasMore: Boolean(raw.hasMore && nextOffsetID),
    ...(nextOffsetID ? { nextOffsetID } : {}),
    ...(typeof raw.totalCount === "number" ? { totalCount: raw.totalCount } : {}),
    source: typeof raw.source === "string" ? raw.source : "local",
  };
}

export async function searchPublicPeers(args: {
  query: string;
  limit?: number;
}): Promise<PublicPeerSearchResponse> {
  const trimmed = args.query.trim();
  if (trimmed.length < 2) {
    return { items: [] };
  }
  const res = await callExtensionTool<PublicPeerSearchResponse>("peer.search_public", {
    query: trimmed,
    ...(typeof args.limit === "number" ? { limit: args.limit } : {}),
  });
  return {
    items: isPlainObject(res) && Array.isArray(res.items) ? res.items : [],
  };
}

export async function transcribeAudio(args: {
  sessionID: string;
  messageID: string;
}): Promise<TranscribeAudioResponse> {
  const res = await callExtensionTool<TranscribeAudioResponse>("audio.transcribe", {
    sessionID: args.sessionID,
    messageID: args.messageID,
  });
  return {
    status: res?.status === "done" ? "done" : "pending",
    ...(typeof res?.text === "string" ? { text: res.text } : {}),
    ...(typeof res?.trialRemaining === "number" ? { trialRemaining: res.trialRemaining } : {}),
    ...(typeof res?.trialResetAt === "string" ? { trialResetAt: res.trialResetAt } : {}),
  };
}

// --- Safe window.morning.kv Helpers (with no-op fallback when absent in tests) ---

function getMorningKV(): MorningViewKV | undefined {
  const bridge = getMorningBridge();
  if (bridge?.kv && typeof bridge.kv.get === "function") return bridge.kv;
  try {
    const client = getMorningClient() as unknown as { kv?: MorningViewKV };
    if (client?.kv && typeof client.kv.get === "function") return client.kv;
  } catch {
    // Ignore when kit client is absent.
  }
  return undefined;
}

export function hasMorningKV(): boolean {
  return Boolean(getMorningKV());
}

export async function kvGet(key: string): Promise<string | null> {
  const kv = getMorningKV();
  if (!kv || typeof kv.get !== "function") return null;
  try {
    const raw = (await kv.get(key)) as unknown;
    if (typeof raw === "string") return raw;
    if (isPlainObject(raw) && typeof raw.value === "string") return raw.value;
    return null;
  } catch {
    return null;
  }
}

export async function kvSet(key: string, value: string): Promise<boolean> {
  const kv = getMorningKV();
  if (!kv || typeof kv.set !== "function") return false;
  try {
    await kv.set(key, value);
    return true;
  } catch {
    return false;
  }
}

export async function kvDelete(key: string): Promise<boolean> {
  const kv = getMorningKV();
  if (!kv || typeof kv.delete !== "function") return false;
  try {
    await kv.delete(key);
    return true;
  } catch {
    return false;
  }
}

export function openTelegramAdminPage(): Promise<void> {
  return getMorningClient().ui.openPage(TELEGRAM_ADMIN_PAGE_ID);
}
