import type { InfiniteData, QueryClient } from "@tanstack/react-query";
import { parseNumericMessageID } from "@/lib/format";
import {
  getMessageTelegram,
  getSessionTelegram,
  type ChatType,
  type ForumTopic,
  type Message,
  type Page,
  type Session,
  type TopicListResponse,
} from "@/types/telegram";

type SessionsInfiniteData = InfiniteData<{ data: Page<Session>; fromBackup: boolean; seq: number }>;
type SessionDetailWrap = { data: Session; fromBackup: boolean; seq: number };

export interface MessageStreamPage {
  mode: "latest" | "around";
  items: Message[];
  fromBackup: boolean;
  seq: number;
  fetchedAtSeq?: number;
  hasOlder: boolean;
  olderCursor?: string;
  hasNewer: boolean;
  newerCursor?: string;
  targetFound?: boolean;
  targetDeleted?: boolean;
  offlineBoundary?: boolean;
  source?: "local" | "remote_context";
}

type MessagesInfiniteData = InfiniteData<MessageStreamPage>;

type LiveMessageOverlayOp =
  | { seq: number; ts: number; kind: "created"; subsessionID: string; message: Message }
  | { seq: number; ts: number; kind: "updated"; message: Message; isFull: boolean }
  | { seq: number; ts: number; kind: "removed"; messageIDs: readonly string[] };

const MAX_LIVE_OVERLAY_OPS = 200;
const MAX_INFLIGHT_OVERLAY_OPS = 10_000;
const LIVE_OVERLAY_TTL_MS = 60_000;
let liveOverlaySeqCounter = 0;
let activeFetchTokenCounter = 0;

interface ActiveFetchEntry {
  startedAtSeq: number;
  queryHash?: string;
}

interface SessionOverlayState {
  ops: LiveMessageOverlayOp[];
  activeFetches: Map<number, ActiveFetchEntry>;
}

interface ClientOverlayState {
  bySession: Map<string, SessionOverlayState>;
  subscribed: boolean;
  committing: boolean;
}

const liveOverlayByClient = new WeakMap<QueryClient, ClientOverlayState>();

export function getLiveMessageOverlaySeq(): number {
  return liveOverlaySeqCounter;
}

function getClientOverlayState(queryClient: QueryClient, create: boolean): ClientOverlayState | undefined {
  let state = liveOverlayByClient.get(queryClient);
  if (!state) {
    if (!create) return undefined;
    state = { bySession: new Map(), subscribed: false, committing: false };
    liveOverlayByClient.set(queryClient, state);
  }
  return state;
}

function getSessionOverlayState(
  queryClient: QueryClient,
  channelID: string,
  sessionID: string,
  create: boolean,
): SessionOverlayState | undefined {
  const clientState = getClientOverlayState(queryClient, create);
  if (!clientState) return undefined;
  const key = `${channelID}\0${sessionID}`;
  let sess = clientState.bySession.get(key);
  if (!sess) {
    if (!create) return undefined;
    sess = { ops: [], activeFetches: new Map() };
    clientState.bySession.set(key, sess);
  }
  return sess;
}

function getMinProtectedSeq(
  queryClient: QueryClient,
  channelID: string,
  sessionID: string,
): number | null {
  const sess = getSessionOverlayState(queryClient, channelID, sessionID, false);
  let minSeq: number | null = null;
  if (sess && sess.activeFetches.size > 0) {
    for (const entry of sess.activeFetches.values()) {
      minSeq = minSeq === null ? entry.startedAtSeq : Math.min(minSeq, entry.startedAtSeq);
    }
  }
  const queries = queryClient.getQueryCache().findAll({
    queryKey: ["messages", channelID, sessionID],
  });
  for (const q of queries) {
    if (q.state.fetchStatus !== "fetching") continue;
    const data = q.state.data as MessagesInfiniteData | undefined;
    if (!data || !Array.isArray(data.pages) || data.pages.length === 0) {
      minSeq = minSeq === null ? 0 : Math.min(minSeq, 0);
    } else {
      for (const page of data.pages) {
        const seq = page.fetchedAtSeq ?? 0;
        minSeq = minSeq === null ? seq : Math.min(minSeq, seq);
      }
    }
  }
  return minSeq;
}

function commitOverlayOpsOntoInfiniteData<TPageParam>(
  ops: readonly LiveMessageOverlayOp[],
  data: InfiniteData<MessageStreamPage, TPageParam>,
  querySub: string,
  anchorKey: string,
  advanceAllFetchedAtSeq: boolean,
): InfiniteData<MessageStreamPage, TPageParam> {
  if (!data || !Array.isArray(data.pages) || data.pages.length === 0 || ops.length === 0) {
    return data;
  }
  const latestOpSeq = ops[ops.length - 1].seq;
  if (!data.pages.some((p) => (p.fetchedAtSeq ?? 0) < latestOpSeq)) {
    return data;
  }
  let current = data;
  for (const op of ops) {
    current = applySingleOpToInfiniteData(current, op, querySub, anchorKey);
  }
  if (!advanceAllFetchedAtSeq) return current;
  let stamped = false;
  const nextPages = current.pages.map((page) => {
    if ((page.fetchedAtSeq ?? 0) >= latestOpSeq) return page;
    stamped = true;
    return { ...page, fetchedAtSeq: latestOpSeq };
  });
  return stamped ? { ...current, pages: nextPages } : current;
}

function commitLiveMessageOverlayToQuery(
  queryClient: QueryClient,
  queryKey: readonly unknown[],
  currentData: MessagesInfiniteData | undefined,
): void {
  if (!currentData || !Array.isArray(currentData.pages) || currentData.pages.length === 0) return;
  if (queryKey[0] !== "messages") return;
  const channelID = typeof queryKey[1] === "string" ? queryKey[1] : "";
  const sessionID = typeof queryKey[2] === "string" ? queryKey[2] : "";
  if (!channelID || !sessionID) return;
  const sess = getSessionOverlayState(queryClient, channelID, sessionID, false);
  if (!sess || sess.ops.length === 0) return;
  const querySub = typeof queryKey[3] === "string" ? queryKey[3] : "";
  const anchorKey = typeof queryKey[4] === "string" ? queryKey[4] : "latest";
  const committed = commitOverlayOpsOntoInfiniteData(
    sess.ops,
    currentData,
    querySub,
    anchorKey,
    true,
  );
  if (committed === currentData) return;
  const clientState = getClientOverlayState(queryClient, true)!;
  clientState.committing = true;
  try {
    queryClient.setQueryData<MessagesInfiniteData>(queryKey, committed);
  } finally {
    clientState.committing = false;
  }
}

function pruneSessionOverlayIfIdle(
  queryClient: QueryClient,
  channelID: string,
  sessionID: string,
): void {
  const sess = getSessionOverlayState(queryClient, channelID, sessionID, false);
  if (!sess || sess.ops.length === 0) return;
  const protectedSeq = getMinProtectedSeq(queryClient, channelID, sessionID);
  if (protectedSeq !== null) {
    // Keep EVERY op > protectedSeq intact while any fetch is in flight!
    let dropCount = 0;
    while (dropCount < sess.ops.length && sess.ops[dropCount].seq <= protectedSeq) {
      dropCount += 1;
    }
    if (dropCount > 0) {
      sess.ops.splice(0, dropCount);
    }
    if (sess.ops.length > MAX_INFLIGHT_OVERLAY_OPS) {
      sess.ops.splice(0, sess.ops.length - MAX_INFLIGHT_OVERLAY_OPS);
    }
    return;
  }

  // No fetches in flight: permanently commit any remaining uncommitted ops into all cached queries
  // for this session, then discard the transient buffer cleanly!
  const entries = queryClient.getQueriesData<MessagesInfiniteData>({
    queryKey: ["messages", channelID, sessionID],
  });
  for (const [queryKey, data] of entries) {
    commitLiveMessageOverlayToQuery(queryClient, queryKey, data);
  }
  sess.ops.length = 0;
}

function ensureOverlayCommitSubscriber(queryClient: QueryClient): void {
  const clientState = getClientOverlayState(queryClient, true)!;
  if (clientState.subscribed) return;
  clientState.subscribed = true;
  queryClient.getQueryCache().subscribe((event) => {
    if (clientState.committing) return;
    const query = event.query;
    const queryKey = query.queryKey;
    if (queryKey[0] !== "messages") return;
    const channelID = typeof queryKey[1] === "string" ? queryKey[1] : "";
    const sessionID = typeof queryKey[2] === "string" ? queryKey[2] : "";
    if (!channelID || !sessionID) return;

    if (event.type === "removed") {
      const sess = getSessionOverlayState(queryClient, channelID, sessionID, false);
      if (sess) {
        for (const [token, entry] of sess.activeFetches.entries()) {
          if (entry.queryHash === query.queryHash) {
            sess.activeFetches.delete(token);
          }
        }
        pruneSessionOverlayIfIdle(queryClient, channelID, sessionID);
      }
      return;
    }

    if (event.type !== "updated") return;
    if (event.action.type === "success") {
      commitLiveMessageOverlayToQuery(
        queryClient,
        queryKey,
        query.state.data as MessagesInfiniteData | undefined,
      );
    }
    if (query.state.fetchStatus === "idle") {
      const sess = getSessionOverlayState(queryClient, channelID, sessionID, false);
      if (sess) {
        for (const [token, entry] of sess.activeFetches.entries()) {
          if (entry.queryHash === query.queryHash) {
            sess.activeFetches.delete(token);
          }
        }
        pruneSessionOverlayIfIdle(queryClient, channelID, sessionID);
      }
    }
  });
}

/**
 * M2: Marks the start of a messages fetch (initial END, pagination, refetch, or prefetch) so live
 * events arriving while the fetch is in flight are NEVER evicted before permanent cache commit.
 */
export function beginMessagesFetch(
  queryClient: QueryClient,
  channelID: string,
  sessionID: string,
  queryKey?: readonly unknown[],
): { token: number; startedAtSeq: number } {
  ensureOverlayCommitSubscriber(queryClient);
  const sess = getSessionOverlayState(queryClient, channelID, sessionID, true)!;
  const token = ++activeFetchTokenCounter;
  const startedAtSeq = liveOverlaySeqCounter;
  const matchedQuery = queryKey
    ? queryClient.getQueryCache().find({ queryKey, exact: true })
    : undefined;
  sess.activeFetches.set(token, {
    startedAtSeq,
    queryHash: matchedQuery?.queryHash,
  });
  return { token, startedAtSeq };
}

/**
 * M2: Releases a manual fetch token (e.g. direct `switchToLatestWithPrefetch`) and prunes the
 * transient overlay once no fetches remain in flight for the session.
 */
export function endMessagesFetch(
  queryClient: QueryClient,
  channelID: string,
  sessionID: string,
  token: number,
): void {
  const sess = getSessionOverlayState(queryClient, channelID, sessionID, false);
  if (!sess) return;
  sess.activeFetches.delete(token);
  pruneSessionOverlayIfIdle(queryClient, channelID, sessionID);
}

function recordLiveOverlayOp(
  queryClient: QueryClient,
  channelID: string,
  sessionID: string,
  op: LiveMessageOverlayOp,
): void {
  ensureOverlayCommitSubscriber(queryClient);
  const protectedSeq = getMinProtectedSeq(queryClient, channelID, sessionID);
  if (protectedSeq === null) {
    // No fetch is in flight: direct cache patching below is already permanent, so no transient
    // overlay buffer is needed!
    return;
  }
  const sess = getSessionOverlayState(queryClient, channelID, sessionID, true)!;
  sess.ops.push(op);
  // Only drop ops <= protectedSeq; NEVER evict ops > protectedSeq while a fetch is in flight!
  let dropCount = 0;
  while (dropCount < sess.ops.length && sess.ops[dropCount].seq <= protectedSeq) {
    dropCount += 1;
  }
  if (dropCount > 0) {
    sess.ops.splice(0, dropCount);
  }
  if (sess.ops.length > MAX_INFLIGHT_OVERLAY_OPS) {
    sess.ops.splice(0, sess.ops.length - MAX_INFLIGHT_OVERLAY_OPS);
  }
}

function getSessionOverlayList(
  queryClient: QueryClient,
  channelID: string,
  sessionID: string,
): LiveMessageOverlayOp[] | undefined {
  const sess = getSessionOverlayState(queryClient, channelID, sessionID, false);
  if (!sess || sess.ops.length === 0) return undefined;
  const protectedSeq = getMinProtectedSeq(queryClient, channelID, sessionID);
  if (protectedSeq === null) {
    const cutoff = Date.now() - LIVE_OVERLAY_TTL_MS;
    while (sess.ops.length > 0 && sess.ops[0].ts < cutoff) {
      sess.ops.shift();
    }
    if (sess.ops.length > MAX_LIVE_OVERLAY_OPS) {
      sess.ops.splice(0, sess.ops.length - MAX_LIVE_OVERLAY_OPS);
    }
  }
  return sess.ops.length > 0 ? sess.ops : undefined;
}

export function isForumTopicMatch(topic: ForumTopic, subsessionID?: string): boolean {
  const normalized = subsessionID ?? "";
  if (normalized) {
    return topic.subsessionID === normalized;
  }
  return topic.subsessionID === "" || topic.anchorMessageID === "1";
}

export function findForumTopic(
  topics: readonly ForumTopic[] | undefined,
  subsessionID?: string,
): ForumTopic | undefined {
  if (!topics || topics.length === 0) return undefined;
  const normalized = subsessionID ?? "";
  if (normalized) {
    return topics.find((t) => t.subsessionID === normalized);
  }
  return (
    topics.find((t) => t.subsessionID === "") ??
    topics.find((t) => t.anchorMessageID === "1")
  );
}

export function isSessionKnownInCache(
  queryClient: QueryClient,
  channelID: string,
  sessionID: string,
): boolean {
  if (!sessionID) return false;
  const entries = queryClient.getQueriesData<SessionsInfiniteData>({
    queryKey: ["sessions", channelID],
  });
  for (const [, data] of entries) {
    if (!data || !Array.isArray(data.pages)) continue;
    for (const page of data.pages) {
      if ((page.data.items ?? []).some((s) => s.id === sessionID)) {
        return true;
      }
    }
  }
  return false;
}

function getCachedSession(
  queryClient: QueryClient,
  channelID: string,
  sessionID: string,
): Session | undefined {
  const detail = queryClient.getQueryData<SessionDetailWrap>([
    "session-detail",
    channelID,
    sessionID,
  ]);
  if (detail?.data && detail.data.id === sessionID) return detail.data;
  const entries = queryClient.getQueriesData<SessionsInfiniteData>({
    queryKey: ["sessions", channelID],
  });
  for (const [, data] of entries) {
    if (!data || !Array.isArray(data.pages)) continue;
    for (const page of data.pages) {
      const found = (page.data.items ?? []).find((s) => s.id === sessionID);
      if (found) return found;
    }
  }
  return undefined;
}

function getMaxCachedSessionReadInboxMaxID(
  queryClient: QueryClient,
  channelID: string,
  sessionID: string,
): number {
  let maxRead = 0;
  const detail = queryClient.getQueryData<SessionDetailWrap>([
    "session-detail",
    channelID,
    sessionID,
  ]);
  const detailRead = getSessionTelegram(detail?.data)?.readInboxMaxID ?? 0;
  if (detailRead > maxRead) maxRead = detailRead;

  const entries = queryClient.getQueriesData<SessionsInfiniteData>({
    queryKey: ["sessions", channelID],
  });
  for (const [, data] of entries) {
    if (!data || !Array.isArray(data.pages)) continue;
    for (const page of data.pages) {
      for (const s of page.data.items ?? []) {
        if (s.id !== sessionID) continue;
        const r = getSessionTelegram(s)?.readInboxMaxID ?? 0;
        if (r > maxRead) maxRead = r;
      }
    }
  }
  return maxRead;
}

function parseSessionTimeMs(time?: string): number {
  if (!time) return 0;
  const ms = Date.parse(time);
  return Number.isNaN(ms) ? 0 : ms;
}

function resortSessionsInPages(
  pages: SessionsInfiniteData["pages"],
  prioritizeSessionID?: string,
): SessionsInfiniteData["pages"] {
  const flat: Array<{ session: Session; origIndex: number }> = [];
  const pageSizes: number[] = [];
  let idx = 0;
  for (const page of pages) {
    const items = page.data.items ?? [];
    pageSizes.push(items.length);
    for (const session of items) {
      flat.push({ session, origIndex: idx++ });
    }
  }
  if (flat.length <= 1) return pages;

  const sorted = [...flat].sort((a, b) => {
    const aTg = getSessionTelegram(a.session);
    const bTg = getSessionTelegram(b.session);
    const aPinned = Boolean(aTg?.pinned);
    const bPinned = Boolean(bTg?.pinned);
    if (aPinned !== bPinned) return aPinned ? -1 : 1;
    if (aPinned && bPinned) {
      const pinDiff = (aTg?.pinnedOrder ?? 0) - (bTg?.pinnedOrder ?? 0);
      if (pinDiff !== 0) return pinDiff;
      return a.origIndex - b.origIndex;
    }
    const aTime = parseSessionTimeMs(a.session.lastMessageTime);
    const bTime = parseSessionTimeMs(b.session.lastMessageTime);
    if (aTime !== bTime) return bTime - aTime;
    if (prioritizeSessionID) {
      const aPri = a.session.id === prioritizeSessionID;
      const bPri = b.session.id === prioritizeSessionID;
      if (aPri !== bPri) return aPri ? -1 : 1;
    }
    return a.origIndex - b.origIndex;
  });

  let orderChanged = false;
  for (let i = 0; i < sorted.length; i += 1) {
    if (sorted[i].origIndex !== i) {
      orderChanged = true;
      break;
    }
  }
  if (!orderChanged) return pages;

  let cursor = 0;
  return pages.map((page, pageIdx) => {
    const size = pageSizes[pageIdx];
    const nextItems = sorted.slice(cursor, cursor + size).map((entry) => entry.session);
    cursor += size;
    return { ...page, data: { ...page.data, items: nextItems } };
  });
}

function updateSessionCaches(
  queryClient: QueryClient,
  channelID: string,
  sessionID: string,
  updater: (session: Session) => Session,
  options?: { resortByTime?: boolean },
): void {
  queryClient.setQueryData<SessionDetailWrap | undefined>(
    ["session-detail", channelID, sessionID],
    (old) => (old ? { ...old, data: updater(old.data) } : old),
  );
  queryClient.setQueriesData<SessionsInfiniteData>(
    { queryKey: ["sessions", channelID] },
    (old) => {
      if (!old || !Array.isArray(old.pages)) return old;
      let changed = false;
      const nextPages = old.pages.map((page) => {
        const items = page.data.items ?? [];
        let pageChanged = false;
        const nextItems = items.map((s) => {
          if (s.id !== sessionID) return s;
          const updated = updater(s);
          if (updated !== s) {
            pageChanged = true;
            changed = true;
          }
          return updated;
        });
        return pageChanged
          ? { ...page, data: { ...page.data, items: nextItems } }
          : page;
      });
      if (!changed) return old;
      const finalPages = options?.resortByTime
        ? resortSessionsInPages(nextPages, sessionID)
        : nextPages;
      return { ...old, pages: finalPages };
    },
  );
}

export interface ApplyReadInboxParams {
  channelID: string;
  sessionID: string;
  subsessionID?: string;
  isForum?: boolean;
  fallbackChatType?: ChatType;
  readInboxMaxID?: number;
  unreadCount?: number;
  topicReadInboxMaxID?: number;
  topicUnreadCount?: number;
}

/**
 * SPEC v2.1-r3 §2.3 & §2.4 (R2-2, E-2, MF-9):
 * Monotonically patches `topics`, `sessions`, and `session-detail` caches for read_inbox updates.
 * - For forum topics (including General `isForum && !subsessionID`):
 *   - Guards out-of-order responses by comparing `topicReadInboxMaxID` against cached topic `readInboxMaxID` (E-2).
 *     If strictly smaller, discards the ENTIRE update (including parent `unreadCount`).
 *   - Updates ONLY the matching topic entry and parent session's `unreadCount` WITHOUT advancing parent `readInboxMaxID`.
 * - For non-forum sessions:
 *   - Guards out-of-order responses by comparing `readInboxMaxID` monotonically against cached session `readInboxMaxID`.
 * Returns `false` if discarded as out-of-order, `true` otherwise.
 */
export function applyReadInboxToCache(
  queryClient: QueryClient,
  params: ApplyReadInboxParams,
): boolean {
  const { channelID, sessionID, subsessionID } = params;
  if (!sessionID) return false;

  const cachedSession = getCachedSession(queryClient, channelID, sessionID);
  const cachedIsForum = Boolean(getSessionTelegram(cachedSession)?.isForum);
  const isTopicTarget = Boolean(
    params.isForum ||
      cachedIsForum ||
      subsessionID ||
      typeof params.topicReadInboxMaxID === "number" ||
      typeof params.topicUnreadCount === "number",
  );

  if (isTopicTarget) {
    const cachedTopics = queryClient.getQueryData<TopicListResponse>([
      "topics",
      channelID,
      sessionID,
    ]);
    const cachedTopic = findForumTopic(cachedTopics?.items, subsessionID);
    const hasCachedTopic = Boolean(cachedTopic);
    const cachedTopicRead = cachedTopic?.readInboxMaxID ?? 0;
    const incomingTopicRead =
      typeof params.topicReadInboxMaxID === "number" && params.topicReadInboxMaxID > 0
        ? params.topicReadInboxMaxID
        : undefined;

    // E-2: Out-of-order topic response guard — discard ENTIRE update including parent unreadCount!
    if (
      incomingTopicRead !== undefined &&
      cachedTopicRead > 0 &&
      incomingTopicRead < cachedTopicRead
    ) {
      return false;
    }

    const prevTopicUnread = cachedTopic?.unreadCount ?? 0;
    const nextTopicRead =
      incomingTopicRead !== undefined
        ? Math.max(cachedTopicRead, incomingTopicRead)
        : cachedTopicRead;
    const rawNextTopicUnread =
      typeof params.topicUnreadCount === "number"
        ? Math.max(0, params.topicUnreadCount)
        : prevTopicUnread;
    // Monotonic on equal watermark: never inflate topic unread on a duplicate read event/echo.
    const nextTopicUnread =
      hasCachedTopic && nextTopicRead <= cachedTopicRead
        ? Math.min(prevTopicUnread, rawNextTopicUnread)
        : rawNextTopicUnread;
    const appliedTopicDelta = hasCachedTopic ? Math.max(0, prevTopicUnread - nextTopicUnread) : 0;
    const noTopicProgress =
      hasCachedTopic &&
      nextTopicRead === cachedTopicRead &&
      nextTopicUnread >= prevTopicUnread;

    if (!noTopicProgress) {
      queryClient.setQueryData<TopicListResponse | undefined>(
        ["topics", channelID, sessionID],
        (old) => {
          if (!old || !Array.isArray(old.items)) return old;
          let updatedAny = false;
          const nextItems = old.items.map((t) => {
            if (!isForumTopicMatch(t, subsessionID)) return t;
            updatedAny = true;
            return {
              ...t,
              readInboxMaxID: Math.max(t.readInboxMaxID ?? 0, nextTopicRead),
              unreadCount: nextTopicUnread,
            };
          });
          return updatedAny ? { ...old, items: nextItems } : old;
        },
      );
    }

    // Update parent session unreadCount ONLY — NEVER advance parent session readInboxMaxID!
    // M8: When topic is already in cache, deduct ONLY the newly applied per-topic delta
    // (never mixing absolute server unreadCount with per-topic deltas across out-of-order
    // cross-topic responses, and completely idempotent when noTopicProgress).
    if (hasCachedTopic) {
      if (!noTopicProgress && appliedTopicDelta > 0) {
        updateSessionCaches(queryClient, channelID, sessionID, (s) => {
          const prevTg = getSessionTelegram(s);
          const prevParentUnread = prevTg?.unreadCount ?? 0;
          const nextParentUnread = Math.max(0, prevParentUnread - appliedTopicDelta);
          if (nextParentUnread === prevParentUnread) return s;
          return {
            ...s,
            payload: {
              ...s.payload,
              telegram: {
                ...(prevTg ?? { chatType: params.fallbackChatType ?? "supergroup" }),
                unreadCount: nextParentUnread,
              },
            },
          };
        });
      }
    } else if (typeof params.unreadCount === "number") {
      updateSessionCaches(queryClient, channelID, sessionID, (s) => {
        const prevTg = getSessionTelegram(s);
        const prevParentUnread = prevTg?.unreadCount ?? 0;
        const nextParentUnread = Math.min(prevParentUnread, Math.max(0, params.unreadCount!));
        if (nextParentUnread === prevParentUnread) return s;
        return {
          ...s,
          payload: {
            ...s.payload,
            telegram: {
              ...(prevTg ?? { chatType: params.fallbackChatType ?? "supergroup" }),
              unreadCount: nextParentUnread,
            },
          },
        };
      });
    }

    return true;
  }

  // Non-forum session path
  const cachedRead = getMaxCachedSessionReadInboxMaxID(queryClient, channelID, sessionID);
  const incomingRead =
    typeof params.readInboxMaxID === "number" && params.readInboxMaxID > 0
      ? params.readInboxMaxID
      : undefined;

  if (incomingRead !== undefined && cachedRead > 0 && incomingRead < cachedRead) {
    return false;
  }

  updateSessionCaches(queryClient, channelID, sessionID, (s) => {
    const prevTg = getSessionTelegram(s);
    const prevRead = prevTg?.readInboxMaxID ?? 0;
    const nextRead = incomingRead !== undefined ? Math.max(prevRead, incomingRead) : prevRead;
    const prevUnread = prevTg?.unreadCount ?? 0;
    const nextUnread =
      typeof params.unreadCount === "number"
        ? Math.max(0, params.unreadCount)
        : prevUnread;
    if (nextRead === prevRead && nextUnread === prevUnread) return s;
    return {
      ...s,
      payload: {
        ...s.payload,
        telegram: {
          ...(prevTg ?? { chatType: params.fallbackChatType ?? "private" }),
          readInboxMaxID: nextRead,
          unreadCount: nextUnread,
        },
      },
    };
  });

  return true;
}

export function patchSessionOnMessageCreated(
  queryClient: QueryClient,
  params: {
    channelID: string;
    sessionID: string;
    message?: Partial<Message>;
    isConfirmedUser: boolean;
  },
): void {
  const { channelID, sessionID, message, isConfirmedUser } = params;
  if (!sessionID) return;
  const msgID = parseNumericMessageID(message?.id);
  const cachedSession = getCachedSession(queryClient, channelID, sessionID);
  const cachedLastMsgID = getSessionTelegram(cachedSession)?.lastMsgID ?? 0;
  const isIncomingNewest = msgID === 0 || msgID >= cachedLastMsgID;
  const shouldResortByTime = Boolean(
    isIncomingNewest && typeof message?.time === "string" && message.time.length > 0,
  );

  updateSessionCaches(
    queryClient,
    channelID,
    sessionID,
    (s) => {
      const prevTg = getSessionTelegram(s);
      const prevLastMsgID = prevTg?.lastMsgID ?? 0;
      const prevReadInboxMaxID = prevTg?.readInboxMaxID ?? 0;
      const nextLastMsgID = msgID > 0 ? Math.max(prevLastMsgID, msgID) : prevLastMsgID;
      const isNewest = msgID === 0 || msgID >= prevLastMsgID;

      const nextContent =
        isNewest && typeof message?.content === "string" && message.content.length > 0
          ? message.content
          : s.content;
      const nextTime =
        isNewest && typeof message?.time === "string" && message.time
          ? message.time
          : s.lastMessageTime;

      // R2-4 & M7: ONLY confirmed User (NEVER Bot!), non-self, strictly newer than cachedLastMsgID
      // AND cachedReadInboxMaxID. Never suppress +1 before session.mark_read actually succeeds!
      const shouldIncrementUnread =
        isConfirmedUser &&
        !message?.isSelf &&
        msgID > 0 &&
        msgID > prevLastMsgID &&
        msgID > prevReadInboxMaxID;

      const prevUnread = prevTg?.unreadCount ?? 0;
      const nextUnread = shouldIncrementUnread ? prevUnread + 1 : prevUnread;
      const prevMentions = prevTg?.unreadMentionsCount ?? 0;
      const nextMentions =
        shouldIncrementUnread && message?.isMentionSelf ? prevMentions + 1 : prevMentions;

      if (
        nextContent === s.content &&
        nextTime === s.lastMessageTime &&
        nextLastMsgID === prevLastMsgID &&
        nextUnread === prevUnread &&
        nextMentions === prevMentions
      ) {
        return s;
      }

      return {
        ...s,
        content: nextContent,
        lastMessageTime: nextTime,
        payload: {
          ...s.payload,
          telegram: {
            ...(prevTg ?? { chatType: "private" }),
            ...(nextLastMsgID > 0 ? { lastMsgID: nextLastMsgID } : {}),
            unreadCount: nextUnread,
            ...(nextMentions !== prevMentions ? { unreadMentionsCount: nextMentions } : {}),
          },
        },
      };
    },
    { resortByTime: shouldResortByTime },
  );
}

export function patchSessionOnMessageUpdated(
  queryClient: QueryClient,
  params: {
    channelID: string;
    sessionID: string;
    message?: Partial<Message>;
  },
): void {
  const { channelID, sessionID, message } = params;
  if (!sessionID || !message) return;
  const msgID = parseNumericMessageID(message.id);
  if (msgID <= 0 || typeof message.content !== "string") return;

  updateSessionCaches(queryClient, channelID, sessionID, (s) => {
    const prevTg = getSessionTelegram(s);
    const cachedLastMsgID = prevTg?.lastMsgID ?? 0;
    if (cachedLastMsgID <= 0 || msgID !== cachedLastMsgID) return s;
    if (s.content === message.content) return s;
    return {
      ...s,
      content: message.content!,
    };
  });
}

export function patchSessionOnMessageRemoved(
  queryClient: QueryClient,
  params: {
    channelID: string;
    sessionID: string;
    messageIDs: readonly string[];
  },
): void {
  const { channelID, sessionID, messageIDs } = params;
  if (!sessionID || messageIDs.length === 0) return;
  const removedNumericIDs = new Set(
    messageIDs.map(parseNumericMessageID).filter((n) => n > 0),
  );

  updateSessionCaches(queryClient, channelID, sessionID, (s) => {
    if (!s.content) return s;
    const prevTg = getSessionTelegram(s);
    const cachedLastMsgID = prevTg?.lastMsgID ?? 0;
    const hitsLatestPreview =
      cachedLastMsgID > 0 ? removedNumericIDs.has(cachedLastMsgID) : messageIDs.length > 0;
    if (!hitsLatestPreview) return s;
    return {
      ...s,
      content: "",
    };
  });
}

function mergePatchedMessage(existing: Message, incoming: Message, isFull: boolean): Message {
  if (isFull) return incoming;
  const mergedPayload =
    incoming.payload !== undefined
      ? {
          ...existing.payload,
          ...incoming.payload,
          ...(incoming.payload.telegram
            ? {
                telegram: {
                  ...existing.payload?.telegram,
                  ...incoming.payload.telegram,
                },
              }
            : {}),
        }
      : existing.payload;
  return {
    ...existing,
    ...incoming,
    ...(mergedPayload !== undefined ? { payload: mergedPayload } : {}),
  };
}

function insertMessageAscending(items: readonly Message[], incoming: Message): Message[] {
  const incomingNum = parseNumericMessageID(incoming.id);
  const existingIdx = items.findIndex((m) => m.id === incoming.id);
  if (existingIdx >= 0) {
    const next = items.slice();
    next[existingIdx] = incoming;
    return next;
  }
  if (incomingNum <= 0 || items.length === 0) {
    return [...items, incoming];
  }
  const lastNum = parseNumericMessageID(items[items.length - 1]?.id);
  if (lastNum > 0 && incomingNum >= lastNum) {
    return [...items, incoming];
  }
  const next = items.slice();
  let insertAt = next.length;
  for (let i = 0; i < next.length; i += 1) {
    const n = parseNumericMessageID(next[i]?.id);
    if (n > incomingNum) {
      insertAt = i;
      break;
    }
  }
  next.splice(insertAt, 0, incoming);
  return next;
}

function applySingleOpToInfiniteData<TPageParam>(
  old: InfiniteData<MessageStreamPage, TPageParam>,
  op: LiveMessageOverlayOp,
  querySub: string,
  anchorKey: string,
): InfiniteData<MessageStreamPage, TPageParam> {
  if (!old || !Array.isArray(old.pages) || old.pages.length === 0) return old;

  if (op.kind === "created") {
    if (querySub !== op.subsessionID) return old;
    const message = op.message;
    let existingPageIdx = -1;
    for (let i = 0; i < old.pages.length; i += 1) {
      if (old.pages[i].items.some((m) => m.id === message.id)) {
        existingPageIdx = i;
        break;
      }
    }
    if (existingPageIdx >= 0) {
      const targetPage = old.pages[existingPageIdx];
      if ((targetPage.fetchedAtSeq ?? 0) >= op.seq) return old;
      const nextPages = old.pages.slice();
      nextPages[existingPageIdx] = {
        ...targetPage,
        fetchedAtSeq: op.seq,
        items: targetPage.items.map((m) => (m.id === message.id ? message : m)),
      };
      return { ...old, pages: nextPages };
    }

    const firstPage = old.pages[0];
    if (firstPage.mode === "latest") {
      if ((firstPage.fetchedAtSeq ?? 0) >= op.seq) return old;
      const nextPages = old.pages.slice();
      nextPages[0] = {
        ...firstPage,
        fetchedAtSeq: op.seq,
        items: insertMessageAscending(firstPage.items, message),
      };
      return { ...old, pages: nextPages };
    }

    // M1: around mode — ONLY append when genuinely at live tail (!lastPage.hasNewer && !lastPage.offlineBoundary)!
    const lastIdx = old.pages.length - 1;
    const lastPage = old.pages[lastIdx];
    if (lastPage.hasNewer || lastPage.offlineBoundary) return old;
    if ((lastPage.fetchedAtSeq ?? 0) >= op.seq) return old;
    const nextItems = insertMessageAscending(lastPage.items, message);
    const nextCursor =
      parseNumericMessageID(message.id) > parseNumericMessageID(lastPage.newerCursor)
        ? message.id
        : lastPage.newerCursor;
    const nextPages = old.pages.slice();
    nextPages[lastIdx] = {
      ...lastPage,
      fetchedAtSeq: op.seq,
      items: nextItems,
      newerCursor: nextCursor,
    };
    return { ...old, pages: nextPages };
  }

  if (op.kind === "updated") {
    let changed = false;
    const nextPages = old.pages.map((page) => {
      if ((page.fetchedAtSeq ?? 0) >= op.seq) return page;
      const idx = page.items.findIndex((m) => m.id === op.message.id);
      if (idx < 0) return page;
      changed = true;
      const nextItems = page.items.slice();
      nextItems[idx] = mergePatchedMessage(page.items[idx], op.message, op.isFull);
      return { ...page, fetchedAtSeq: op.seq, items: nextItems };
    });
    return changed ? { ...old, pages: nextPages } : old;
  }

  // op.kind === "removed"
  const removed = new Set(op.messageIDs);
  const aroundTargetID = anchorKey.startsWith("around:") ? anchorKey.split(":")[1] : undefined;
  const targetWasDeleted = Boolean(aroundTargetID && removed.has(aroundTargetID));
  let changed = false;
  const nextPages = old.pages.map((page) => {
    if ((page.fetchedAtSeq ?? 0) >= op.seq) return page;
    let pageChanged = false;
    const nextItems: Message[] = [];
    for (const m of page.items) {
      if (removed.has(m.id)) {
        pageChanged = true;
        continue;
      }
      const tg = getMessageTelegram(m);
      const reply = tg?.reply;
      if (reply && !reply.sessionID && reply.messageID && removed.has(reply.messageID) && !reply.deleted) {
        pageChanged = true;
        nextItems.push({
          ...m,
          payload: {
            ...m.payload,
            telegram: {
              ...tg,
              reply: {
                ...reply,
                deleted: true,
              },
            },
          },
        });
      } else {
        nextItems.push(m);
      }
    }
    const markTargetDeleted =
      targetWasDeleted &&
      page.mode === "around" &&
      (page.targetFound !== false || !page.targetDeleted);
    if (!pageChanged && !markTargetDeleted) return page;
    changed = true;
    return {
      ...page,
      fetchedAtSeq: op.seq,
      items: pageChanged ? nextItems : page.items,
      ...(markTargetDeleted ? { targetFound: false, targetDeleted: true } : {}),
    };
  });
  return changed ? { ...old, pages: nextPages } : old;
}

/**
 * M2: Replays any transient in-flight overlay ops recorded after a page's `fetchedAtSeq` onto an
 * infinite query snapshot without triggering extra GETs, preserving object identity when untouched.
 * When `commit === true`, advances every page's `fetchedAtSeq` to the latest op seq so callers
 * writing into `QueryClient` commit the overlay permanently.
 */
export function applyLiveMessageOverlayToInfiniteData<TPageParam>(
  queryClient: QueryClient,
  params: {
    channelID: string;
    sessionID: string;
    subsessionID?: string;
    anchorKey: string;
    data: InfiniteData<MessageStreamPage, TPageParam>;
    commit?: boolean;
  },
): InfiniteData<MessageStreamPage, TPageParam> {
  const ops = getSessionOverlayList(queryClient, params.channelID, params.sessionID);
  if (!ops || ops.length === 0) return params.data;
  const querySub = params.subsessionID ?? "";
  return commitOverlayOpsOntoInfiniteData(
    ops,
    params.data,
    querySub,
    params.anchorKey,
    Boolean(params.commit),
  );
}

function patchAllCachedMessageQueries(
  queryClient: QueryClient,
  channelID: string,
  sessionID: string,
  op: LiveMessageOverlayOp,
): void {
  const entries = queryClient.getQueriesData<MessagesInfiniteData>({
    queryKey: ["messages", channelID, sessionID],
  });
  if (entries.length === 0) return;
  const clientState = getClientOverlayState(queryClient, true)!;
  clientState.committing = true;
  try {
    for (const [queryKey, old] of entries) {
      if (!old || !Array.isArray(old.pages) || old.pages.length === 0) continue;
      const querySub = typeof queryKey[3] === "string" ? queryKey[3] : "";
      const anchorKey = typeof queryKey[4] === "string" ? queryKey[4] : "latest";
      const next = applySingleOpToInfiniteData(old, op, querySub, anchorKey);
      if (next !== old) {
        queryClient.setQueryData<MessagesInfiniteData>(queryKey, next);
      }
    }
  } finally {
    clientState.committing = false;
  }
}

/**
 * SPEC v3.0-r3 §3.2 (N7 + R2-5 #4 + M1 + M2):
 * Directly patches active `["messages", channelID, sessionID, ...]` infinite caches on `message.created`
 * AND records into the transient per-session in-flight buffer so concurrent fetches permanently
 * commit it when they settle:
 * - `latest` mode: inserts/replaces into `pages[0]` (the END newest page).
 * - `around` mode: ONLY appends into `pages[pages.length - 1]` when `!lastPage.hasNewer && !lastPage.offlineBoundary`.
 */
export function patchMessagesOnCreated(
  queryClient: QueryClient,
  params: {
    channelID: string;
    sessionID: string;
    subsessionID?: string;
    message: Message;
  },
): void {
  const { channelID, sessionID, subsessionID, message } = params;
  if (!sessionID || !message.id) return;
  const targetSub = subsessionID ?? message.subsessionID ?? "";
  const op: LiveMessageOverlayOp = {
    seq: ++liveOverlaySeqCounter,
    ts: Date.now(),
    kind: "created",
    subsessionID: targetSub,
    message,
  };
  recordLiveOverlayOp(queryClient, channelID, sessionID, op);
  patchAllCachedMessageQueries(queryClient, channelID, sessionID, op);
}

/**
 * SPEC v3.0-r3 §3.2 (N7 + M2):
 * Patches the matching message in place across loaded pages with 0 network refetches
 * and records in the transient in-flight buffer so concurrent pagination/refetches commit edits permanently.
 */
export function patchMessagesOnUpdated(
  queryClient: QueryClient,
  params: {
    channelID: string;
    sessionID: string;
    message: Message;
    isFull?: boolean;
  },
): void {
  const { channelID, sessionID, message, isFull = true } = params;
  if (!sessionID || !message.id) return;
  const op: LiveMessageOverlayOp = {
    seq: ++liveOverlaySeqCounter,
    ts: Date.now(),
    kind: "updated",
    message,
    isFull,
  };
  recordLiveOverlayOp(queryClient, channelID, sessionID, op);
  patchAllCachedMessageQueries(queryClient, channelID, sessionID, op);
}

/**
 * SPEC v3.0-r3 §3.2 (N7 + M2):
 * Removes deleted message IDs in place across loaded pages, marks reply references to deleted
 * messages as `deleted: true`, flags `around` target deletion if the anchor itself was removed,
 * and records in the transient in-flight buffer so concurrent pagination/refetches never resurrect deleted rows.
 */
export function patchMessagesOnRemoved(
  queryClient: QueryClient,
  params: {
    channelID: string;
    sessionID: string;
    messageIDs: readonly string[];
  },
): void {
  const { channelID, sessionID, messageIDs } = params;
  if (!sessionID || messageIDs.length === 0) return;
  const op: LiveMessageOverlayOp = {
    seq: ++liveOverlaySeqCounter,
    ts: Date.now(),
    kind: "removed",
    messageIDs: [...messageIDs],
  };
  recordLiveOverlayOp(queryClient, channelID, sessionID, op);
  patchAllCachedMessageQueries(queryClient, channelID, sessionID, op);
}
