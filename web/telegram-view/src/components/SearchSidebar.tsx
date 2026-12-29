import { useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState } from "react";
import {
  extractErrorCode,
  fetchContacts,
  fetchGroupMembers,
  isToolNotFoundError,
  resolvePeer,
  searchChat,
  searchMessages,
  searchPublicPeers,
} from "@/bridge/api";
import { useHostContext } from "@/bridge/host-context";
import { formatPeerLabel, formatShortTime, sessionDisplayName } from "@/lib/format";
import { openOrLookupContactSession } from "@/lib/openContactSession";
import { getCopy } from "@/locales/i18n";
import {
  getContactTelegram,
  getContactUsernames,
  getMessageTelegram,
  getSessionTelegram,
  getSessionUsernames,
  isUserUpstreamWritable,
  type AccountType,
  type Channel,
  type ChatSearchKind,
  type ForumTopic,
  type Message,
  type PublicPeerItem,
  type SearchHitMessage,
  type Session,
} from "@/types/telegram";
import { AtSignIcon, MegaphoneIcon } from "./Icons";

const CHAT_SEARCH_KINDS: readonly ChatSearchKind[] = [
  "all",
  "media",
  "photos",
  "videos",
  "files",
  "links",
  "voice",
  "music",
  "gifs",
  "polls",
];

interface SenderCandidate {
  id: string;
  name: string;
  username?: string;
  avatarURL?: string;
}

function resolveHumanTopicTitle(
  hit: SearchHitMessage,
  topics?: readonly ForumTopic[],
): string {
  const explicit = hit.topicTitle?.trim();
  if (explicit && !/^topic:\d+$/i.test(explicit)) {
    return explicit;
  }
  const sub = hit.message.subsessionID?.trim();
  if (!sub) return "";
  const found = topics?.find((t) => t.subsessionID === sub)?.title?.trim();
  if (found && !/^topic:\d+$/i.test(found)) {
    return found;
  }
  return "";
}

function summarizeMessageSnippet(msg: Message): string {
  if (msg.content?.trim()) return msg.content.trim();
  const tg = getMessageTelegram(msg);
  if (tg?.poll?.question) return tg.poll.question;
  if (msg.payload?.link?.title) return msg.payload.link.title;
  if (msg.payload?.link?.url) return msg.payload.link.url;
  const firstMedia = msg.media?.[0];
  if (firstMedia?.name) return firstMedia.name;
  return msg.type ? `[${msg.type}]` : `#${msg.id}`;
}

function resolveHitKindTag(msg: Message, kinds: Record<ChatSearchKind, string>): string {
  const tg = getMessageTelegram(msg);
  if (tg?.poll) return kinds.polls;
  if (tg?.isAnimation || msg.media?.[0]?.type === "animation") return kinds.gifs;
  if (tg?.isVideoNote) return kinds.media;
  const mediaType = msg.media?.[0]?.type;
  if (mediaType === "image" || mediaType === "video") return kinds.media;
  if (mediaType === "file") return kinds.files;
  if (mediaType === "voice" || msg.type === "voice") return kinds.voice;
  if (msg.payload?.link?.url) return kinds.links;
  return "";
}

function HighlightedSnippet({ text, needle }: { text: string; needle: string }) {
  const trimmed = needle.trim();
  if (!trimmed) return <>{text}</>;
  const idx = text.toLowerCase().indexOf(trimmed.toLowerCase());
  if (idx < 0) return <>{text}</>;
  const start = Math.max(0, idx - 14);
  const pre = `${start > 0 ? "…" : ""}${text.slice(start, idx)}`;
  const match = text.slice(idx, idx + trimmed.length);
  const post = text.slice(idx + trimmed.length, idx + trimmed.length + 80);
  return (
    <>
      {pre}
      <mark className="tg-search-mark">{match}</mark>
      {post}
    </>
  );
}

/**
 * Unified Global Search Results body (used inline under the Chats .sbar search input,
 * or standalone inside SearchSidebar when scope chip is removed).
 */
export function GlobalSearchResults({
  query,
  sessions = [],
  channel,
  accountType,
  fromBackup = false,
  canWrite = true,
  onSelectResult,
  onOpenSession,
}: {
  query: string;
  sessions?: readonly Session[];
  channel?: Channel;
  accountType?: AccountType;
  fromBackup?: boolean;
  canWrite?: boolean;
  onSelectResult: (sessionID: string, messageID: string, subsessionID?: string) => void;
  onOpenSession?: (sessionID: string, messageID?: string) => void;
}) {
  const { channelID, locale, toast } = useHostContext();
  const copy = getCopy(locale);
  const queryClient = useQueryClient();

  const [debouncedQuery, setDebouncedQuery] = useState(() => query.trim());
  const [resolvingPeerID, setResolvingPeerID] = useState<string | null>(null);
  const [openingContactID, setOpeningContactID] = useState<string | null>(null);
  const [publicResolveError, setPublicResolveError] = useState<string | null>(null);

  useEffect(() => {
    const trimmed = query.trim();
    if (!trimmed) {
      setDebouncedQuery("");
      return;
    }
    const timer = setTimeout(() => setDebouncedQuery(trimmed), 120);
    return () => clearTimeout(timer);
  }, [query]);

  const isConfirmedUser = accountType === "user";

  const globalMessagesQuery = useQuery({
    queryKey: ["search-global", channelID, debouncedQuery],
    enabled: debouncedQuery.length > 0,
    retry: false,
    queryFn: ({ signal }) => searchMessages({ keyword: debouncedQuery, limit: 40 }, signal),
  });

  const contactsQuery = useQuery({
    queryKey: ["contacts", channelID],
    enabled: isConfirmedUser && debouncedQuery.length > 0,
    staleTime: 60_000,
    retry: false,
    queryFn: ({ signal }) => fetchContacts(signal),
  });

  const canSearchPublic = isUserUpstreamWritable({
    accountType,
    channel,
    fromBackup,
    canWrite,
  });

  const handleOpenContact = async (peerID: string) => {
    if (openingContactID === peerID) return;
    setOpeningContactID(peerID);
    try {
      const res = await openOrLookupContactSession({
        peerID,
        channelID,
        sessions,
        canWriteUpstream: canSearchPublic,
        queryClient,
      });
      if (res.status === "read_only") {
        void toast.info(copy.errOpenSessionReadOnly);
        return;
      }
      onOpenSession?.(res.sessionID);
    } catch (err) {
      const msg = err instanceof Error ? err.message : copy.errOpenSession;
      void toast.error(msg);
    } finally {
      setOpeningContactID(null);
    }
  };

  const publicPeersQuery = useQuery({
    queryKey: ["search-public-peers", channelID, debouncedQuery],
    enabled: canSearchPublic && debouncedQuery.length >= 2,
    retry: false,
    staleTime: 30_000,
    queryFn: () => searchPublicPeers({ query: debouncedQuery, limit: 10 }),
  });

  const matchingLocalSessions = useMemo(() => {
    if (!debouncedQuery) return [];
    const q = debouncedQuery.toLowerCase().replace(/^@+/, "");
    if (!q) return [];
    return sessions
      .filter((s) => {
        const title = sessionDisplayName(s).toLowerCase();
        const handles = getSessionUsernames(s)
          .map((u) => u.toLowerCase())
          .join(" ");
        return title.includes(q) || handles.includes(q);
      })
      .slice(0, 6);
  }, [debouncedQuery, sessions]);

  const matchingContacts = useMemo(() => {
    if (!isConfirmedUser || !debouncedQuery) return [];
    const q = debouncedQuery.toLowerCase().replace(/^@+/, "");
    if (!q) return [];
    const sessionPeerIDs = new Set(matchingLocalSessions.map((s) => s.contactID || s.id));
    return (contactsQuery.data?.data.items ?? [])
      .filter((c) => {
        if (sessionPeerIDs.has(c.id)) return false;
        const tg = getContactTelegram(c);
        if (tg?.isDeleted || c.payload?.isDeleted) return false;
        const name = (c.displayName || c.name || "").toLowerCase();
        const handles = getContactUsernames(c)
          .map((u) => u.toLowerCase())
          .join(" ");
        return name.includes(q) || handles.includes(q);
      })
      .slice(0, 5);
  }, [isConfirmedUser, debouncedQuery, matchingLocalSessions, contactsQuery.data]);

  const globalMessages = globalMessagesQuery.data?.data.items ?? [];
  const globalErrorText = globalMessagesQuery.isError
    ? globalMessagesQuery.error instanceof Error
      ? globalMessagesQuery.error.message
      : copy.searchErrorPrefix
    : globalMessagesQuery.data?.data.unsearchedError;
  const publicPeers = publicPeersQuery.data?.items ?? [];

  const handleOpenPublicPeer = async (item: PublicPeerItem) => {
    if (resolvingPeerID) return;
    setPublicResolveError(null);
    if (item.alreadyJoined) {
      onOpenSession?.(item.peerID);
      return;
    }
    setResolvingPeerID(item.peerID);
    try {
      const resolveQuery = item.username
        ? `@${item.username.replace(/^@+/, "")}`
        : item.peerID;
      const resolved = await resolvePeer(resolveQuery);
      const nextSessionID = resolved?.sessionID || item.peerID;
      void queryClient.invalidateQueries({ queryKey: ["session-detail", channelID, nextSessionID] });
      onOpenSession?.(nextSessionID, resolved?.messageID);
    } catch {
      setPublicResolveError(copy.errPeerResolve);
      void toast.error(copy.errPeerResolve);
    } finally {
      setResolvingPeerID(null);
    }
  };

  const showPublicSection = canSearchPublic && debouncedQuery.length >= 2;
  const globalNothingFound =
    Boolean(debouncedQuery) &&
    !globalMessagesQuery.isPending &&
    !publicPeersQuery.isPending &&
    matchingLocalSessions.length === 0 &&
    matchingContacts.length === 0 &&
    globalMessages.length === 0 &&
    publicPeers.length === 0 &&
    !globalErrorText;

  return (
    <div className="flex min-h-0 flex-1 flex-col overflow-y-auto p-1.5">
      {globalErrorText && (
        <div
          role="alert"
          data-testid="search-error"
          className="mx-1 mb-2 rounded-control border border-destructive bg-destructive-soft px-2.5 py-2 text-xs text-destructive"
        >
          {copy.searchErrorPrefix}: {globalErrorText}
        </div>
      )}

      {publicResolveError && (
        <div
          role="alert"
          data-testid="public-resolve-error"
          className="mx-1 mb-2 rounded-control border border-destructive bg-destructive-soft px-2.5 py-2 text-xs text-destructive"
        >
          {publicResolveError}
        </div>
      )}

      {!debouncedQuery ? (
        <div className="py-8 text-center text-xs text-muted-foreground">
          {copy.searchPlaceholder}
        </div>
      ) : (
        <>
          {/* Local matching sessions */}
          {matchingLocalSessions.length > 0 && (
            <section data-testid="global-search-sessions" className="mb-1.5 flex flex-col">
              <div className="px-2 pb-1 pt-1.5 text-[11px] font-medium text-muted-foreground">
                {copy.globalSearchLocalSessionsHeading}
              </div>
              {matchingLocalSessions.map((s) => {
                const tg = getSessionTelegram(s);
                const title = sessionDisplayName(s);
                const handles = getSessionUsernames(s);
                const handle = handles[0] ? `@${handles[0]}` : "";
                return (
                  <button
                    key={s.id}
                    type="button"
                    onClick={() => onOpenSession?.(s.id)}
                    className="flex min-h-[46px] w-full items-center gap-2.5 rounded-control px-2 py-1.5 text-left hover:bg-hover"
                  >
                    <div className="relative shrink-0">
                      <mk-avatar
                        src={s.avatarURL || ""}
                        name={title}
                        seed={s.id}
                        size={32}
                        shape="circle"
                        className="shrink-0"
                      />
                      {tg?.chatType === "channel" && (
                        <span className="tg-av-badge" aria-hidden="true">
                          <MegaphoneIcon size={11} />
                        </span>
                      )}
                      {tg?.isForum && (
                        <span className="tg-av-badge" aria-hidden="true">
                          <mk-icon name="hash" size={11} />
                        </span>
                      )}
                      {tg?.chatType === "bot" && (
                        <span className="tg-av-badge" aria-hidden="true">
                          <mk-icon name="bot" size={11} />
                        </span>
                      )}
                    </div>
                    <div className="min-w-0 flex-1">
                      <div className="truncate text-sm font-medium text-foreground">{title}</div>
                      {handle && (
                        <div className="truncate text-xs text-muted-foreground">{handle}</div>
                      )}
                    </div>
                  </button>
                );
              })}
            </section>
          )}

          {/* Local matching contacts */}
          {matchingContacts.length > 0 && (
            <section data-testid="global-search-contacts" className="mb-1.5 flex flex-col">
              <div className="px-2 pb-1 pt-1.5 text-[11px] font-medium text-muted-foreground">
                {copy.globalSearchContactsHeading}
              </div>
              {matchingContacts.map((c) => {
                const usernames = getContactUsernames(c);
                const { title, handle } = formatPeerLabel(c.displayName || c.name, usernames[0], c.id);
                const isBot = Boolean(getContactTelegram(c)?.isBot || c.payload?.isBot);
                return (
                  <button
                    key={c.id}
                    type="button"
                    data-testid={`global-search-contact-${c.id}`}
                    disabled={openingContactID === c.id}
                    onClick={() => void handleOpenContact(c.id)}
                    className="flex min-h-[46px] w-full items-center gap-2.5 rounded-control px-2 py-1.5 text-left hover:bg-hover disabled:opacity-60"
                  >
                    <div className="relative shrink-0">
                      <mk-avatar
                        src={c.avatarURL || ""}
                        name={title}
                        seed={c.id}
                        size={32}
                        shape="circle"
                        className="shrink-0"
                      />
                      {isBot && (
                        <span className="tg-av-badge" aria-hidden="true">
                          <mk-icon name="bot" size={11} />
                        </span>
                      )}
                    </div>
                    <div className="min-w-0 flex-1">
                      <div className="truncate text-sm font-medium text-foreground">{title}</div>
                      {handle && (
                        <div className="truncate text-xs text-muted-foreground">{handle}</div>
                      )}
                    </div>
                  </button>
                );
              })}
            </section>
          )}

          {/* Public @username Discovery (Online User accounts only, query.length >= 2) */}
          {showPublicSection && (
            <section data-testid="public-search-section" className="mb-1.5 flex flex-col">
              <div className="flex items-center gap-1.5 px-2 pb-1 pt-1.5 text-[11px] font-medium text-muted-foreground">
                <mk-icon name="globe" size={11} className="shrink-0" />
                <span>{copy.globalSearchPublicHeading}</span>
              </div>
              {publicPeersQuery.isPending ? (
                <div className="px-2 py-2 text-xs text-muted-foreground">{copy.loading}</div>
              ) : publicPeers.length === 0 ? (
                <div className="px-2 py-1.5 text-xs text-muted-foreground">
                  {copy.globalSearchPublicEmpty}
                </div>
              ) : (
                publicPeers.map((peer) => {
                  const { title, handle } = formatPeerLabel(
                    peer.title,
                    peer.username,
                    peer.peerID,
                  );
                  const isOpening = resolvingPeerID === peer.peerID;
                  const countText =
                    typeof peer.memberCount === "number" && peer.memberCount > 0
                      ? peer.peerKind === "channel"
                        ? copy.subscribersCount(peer.memberCount)
                        : copy.membersCount(peer.memberCount)
                      : "";
                  const meta = [handle, countText].filter(Boolean).join(" · ");
                  return (
                    <button
                      key={peer.peerID}
                      type="button"
                      data-testid={`public-peer-item-${peer.peerID}`}
                      disabled={Boolean(resolvingPeerID)}
                      onClick={() => void handleOpenPublicPeer(peer)}
                      className="flex min-h-[46px] w-full items-center gap-2.5 rounded-control px-2 py-1.5 text-left transition-colors hover:bg-hover disabled:opacity-60"
                    >
                      <div className="relative shrink-0">
                        <mk-avatar
                          src={peer.avatarURL || ""}
                          name={title}
                          seed={peer.peerID}
                          size={32}
                          shape="circle"
                          className="shrink-0"
                        />
                        {peer.peerKind === "channel" && (
                          <span className="tg-av-badge" aria-hidden="true">
                            <MegaphoneIcon size={11} />
                          </span>
                        )}
                        {peer.peerKind === "bot" && (
                          <span className="tg-av-badge" aria-hidden="true">
                            <mk-icon name="bot" size={11} />
                          </span>
                        )}
                      </div>
                      <div className="min-w-0 flex-1">
                        <div className="flex items-center gap-1.5">
                          <span className="truncate text-sm font-medium text-foreground">
                            {title}
                          </span>
                          {peer.alreadyJoined && (
                            <span className="shrink-0 rounded bg-muted px-1 py-0.5 text-[10px] font-medium text-muted-foreground">
                              {copy.globalSearchPublicJoinedBadge}
                            </span>
                          )}
                        </div>
                        <div className="tabular truncate text-xs text-muted-foreground">
                          {isOpening ? copy.globalSearchPublicOpening : meta}
                        </div>
                      </div>
                    </button>
                  );
                })
              )}
            </section>
          )}

          {/* Local Messages */}
          {globalMessagesQuery.isPending ? (
            <div className="py-6 text-center text-xs text-muted-foreground">{copy.loading}</div>
          ) : globalMessages.length > 0 ? (
            <section data-testid="global-search-messages" className="flex flex-col">
              {(matchingLocalSessions.length > 0 || matchingContacts.length > 0 || showPublicSection) && (
                <div className="px-2 pb-1 pt-1.5 text-[11px] font-medium text-muted-foreground">
                  {copy.globalSearchLocalMessagesHeading}
                </div>
              )}
              {globalMessages.map((msg) => (
                <button
                  key={`${msg.sessionID}-${msg.subsessionID ?? ""}-${msg.id}`}
                  type="button"
                  onClick={() => onSelectResult(msg.sessionID, msg.id, msg.subsessionID)}
                  className="flex w-full flex-col gap-0.5 rounded-control px-2 py-2 text-left hover:bg-hover"
                >
                  <div className="flex items-center justify-between gap-2">
                    <span className="truncate text-xs font-medium text-foreground">
                      {msg.sessionName || msg.senderName || msg.sessionID}
                    </span>
                    <span className="tabular shrink-0 text-[11px] text-muted-foreground">
                      {formatShortTime(msg.time, locale)}
                    </span>
                  </div>
                  <span className="line-clamp-2 text-xs text-muted-foreground">
                    <HighlightedSnippet text={summarizeMessageSnippet(msg)} needle={debouncedQuery} />
                  </span>
                </button>
              ))}
            </section>
          ) : globalNothingFound ? (
            <div className="py-8 text-center text-xs text-muted-foreground">
              {copy.searchEmpty}
            </div>
          ) : null}
        </>
      )}
    </div>
  );
}

export function SearchSidebar({
  initialQuery = "",
  controlledQuery,
  onQueryChange,
  scopeSession,
  scopeSubsessionID,
  topics,
  sessions = [],
  channel,
  accountType,
  fromBackup = false,
  canWrite = true,
  focusSeq = 0,
  initialPinned = false,
  presetSeq = 0,
  onRemoveScope,
  onExit,
  onSelectResult,
  onSelectInChatHit,
  onOpenSession,
}: {
  initialQuery?: string;
  controlledQuery?: string;
  onQueryChange?: (next: string) => void;
  scopeSession?: Session;
  scopeSubsessionID?: string;
  topics?: readonly ForumTopic[];
  sessions?: readonly Session[];
  channel?: Channel;
  accountType?: AccountType;
  fromBackup?: boolean;
  canWrite?: boolean;
  focusSeq?: number;
  initialPinned?: boolean;
  presetSeq?: number;
  onRemoveScope?: () => void;
  onExit?: () => void;
  onSelectResult: (sessionID: string, messageID: string, subsessionID?: string) => void;
  onSelectInChatHit?: (messageID: string, subsessionID?: string) => void;
  onOpenSession?: (sessionID: string, messageID?: string) => void;
}) {
  const { channelID, locale } = useHostContext();
  const copy = getCopy(locale);

  const [uncontrolledQuery, setUncontrolledQuery] = useState(initialQuery);
  const query = controlledQuery !== undefined ? controlledQuery : uncontrolledQuery;
  const setQuery = (next: string) => {
    if (onQueryChange) onQueryChange(next);
    else setUncontrolledQuery(next);
  };

  const [debouncedQuery, setDebouncedQuery] = useState(() => query.trim());
  const [kind, setKind] = useState<ChatSearchKind>("all");
  const [pinned, setPinned] = useState(initialPinned);
  const [mentions, setMentions] = useState(false);
  const [fromUserID, setFromUserID] = useState<string>("");
  const [openMenu, setOpenMenu] = useState<null | "kind" | "sender">(null);
  const [activeHitIdx, setActiveHitIdx] = useState(-1);

  const inputRef = useRef<HTMLInputElement>(null);
  const filtersRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    const trimmed = query.trim();
    if (!trimmed) {
      setDebouncedQuery("");
      return;
    }
    const timer = setTimeout(() => setDebouncedQuery(trimmed), 120);
    return () => clearTimeout(timer);
  }, [query]);

  const scopeSessionID = scopeSession?.id ?? "";
  useEffect(() => {
    setKind("all");
    setPinned(Boolean(initialPinned));
    setMentions(false);
    setFromUserID("");
    setOpenMenu(null);
    setActiveHitIdx(-1);
  }, [scopeSessionID, initialPinned, presetSeq]);

  useEffect(() => {
    setActiveHitIdx(-1);
  }, [debouncedQuery, kind, pinned, mentions, fromUserID]);

  useEffect(() => {
    if (focusSeq > 0) {
      inputRef.current?.focus();
    }
  }, [focusSeq, scopeSessionID]);

  useEffect(() => {
    if (!openMenu) return;
    const onMouseDown = (ev: MouseEvent) => {
      const target = ev.target as Node | null;
      if (target && filtersRef.current?.contains(target)) return;
      setOpenMenu(null);
    };
    document.addEventListener("mousedown", onMouseDown);
    return () => document.removeEventListener("mousedown", onMouseDown);
  }, [openMenu]);

  const isScoped = Boolean(scopeSession);
  const scopeSessTg = getSessionTelegram(scopeSession);
  const isScopeGroup =
    scopeSessTg?.chatType === "group" || scopeSessTg?.chatType === "supergroup";
  const isScopeChannel = scopeSessTg?.chatType === "channel";

  // Sender candidates for in-chat search:
  // - Groups / supergroups: STRICTLY current group members only (NEVER global contacts/Bots!)
  // - Private / Bot DM: only the DM peer and self
  // - Broadcast channels: none
  const membersQuery = useQuery({
    queryKey: ["inchat-search-members", channelID, scopeSessionID],
    enabled: isScoped && isScopeGroup && !fromBackup,
    staleTime: 60_000,
    retry: false,
    queryFn: () => fetchGroupMembers({ sessionID: scopeSessionID, filter: "recent", limit: 50 }),
  });

  const senderCandidates = useMemo<SenderCandidate[]>(() => {
    if (!scopeSession || isScopeChannel) return [];
    const seen = new Set<string>();
    const out: SenderCandidate[] = [];
    const push = (cand: SenderCandidate) => {
      if (!cand.id || seen.has(cand.id)) return;
      seen.add(cand.id);
      out.push(cand);
    };
    if (isScopeGroup) {
      for (const m of membersQuery.data?.members ?? []) {
        push({
          id: m.userID,
          name: m.name || m.username || m.userID,
          username: m.username,
          avatarURL: m.avatarURL,
        });
      }
      return out;
    }
    if (scopeSessTg?.chatType === "private" || scopeSessTg?.chatType === "bot") {
      const peerID = scopeSession.contactID || scopeSession.id;
      const usernames = getSessionUsernames(scopeSession);
      push({
        id: peerID,
        name: sessionDisplayName(scopeSession),
        username: usernames[0],
        avatarURL: scopeSession.avatarURL,
      });
      if (channel?.selfID) {
        push({
          id: channel.selfID,
          name: channel.displayName || channel.name || copy.youBadge,
          username: channel.payload?.telegram?.username,
          avatarURL: channel.avatarURL,
        });
      }
    }
    return out;
  }, [
    scopeSession,
    isScopeChannel,
    isScopeGroup,
    membersQuery.data,
    scopeSessTg?.chatType,
    channel,
    copy.youBadge,
  ]);

  const selectedSender = senderCandidates.find((s) => s.id === fromUserID);

  const hasInChatCriteria = fromBackup
    ? Boolean(debouncedQuery)
    : Boolean(debouncedQuery || fromUserID || kind !== "all" || pinned || mentions);
  const hasOnlyKeywordCriteria = Boolean(
    debouncedQuery && !fromUserID && kind === "all" && !pinned && !mentions,
  );

  const inChatQuery = useInfiniteQuery({
    queryKey: [
      "search-chat",
      channelID,
      scopeSessionID,
      scopeSubsessionID ?? "",
      fromBackup ? "backup" : "live",
      debouncedQuery,
      fromBackup ? "" : fromUserID,
      fromBackup ? "all" : kind,
      fromBackup ? false : pinned,
      fromBackup ? false : mentions,
    ],
    enabled: isScoped && hasInChatCriteria,
    initialPageParam: undefined as number | undefined,
    retry: false,
    queryFn: async ({ pageParam, signal }) => {
      const runHostBackupSearch = async () => {
        const fallback = await searchMessages(
          {
            sessionID: scopeSessionID,
            ...(scopeSubsessionID ? { subsessionID: scopeSubsessionID } : {}),
            keyword: debouncedQuery,
            limit: 30,
          },
          signal,
        );
        return {
          items: fallback.data.items.map((message): SearchHitMessage => ({ message })),
          hasMore: false,
          nextOffsetID: undefined,
          totalCount: fallback.data.items.length,
          source: "local",
          unsearchedError: fallback.data.unsearchedError,
        };
      };

      if (fromBackup) {
        return runHostBackupSearch();
      }

      try {
        const res = await searchChat({
          sessionID: scopeSessionID,
          ...(scopeSubsessionID ? { subsessionID: scopeSubsessionID } : {}),
          ...(debouncedQuery ? { query: debouncedQuery } : {}),
          ...(fromUserID ? { fromUserID } : {}),
          ...(kind !== "all" ? { kind } : {}),
          ...(pinned ? { pinned: true } : {}),
          ...(mentions ? { mentions: true } : {}),
          ...(typeof pageParam === "number" && pageParam > 0 ? { offsetID: pageParam } : {}),
          limit: 25,
        });
        return {
          items: res.items,
          hasMore: res.hasMore,
          nextOffsetID: res.nextOffsetID,
          totalCount: res.totalCount,
          source: res.source,
          unsearchedError: undefined as string | undefined,
        };
      } catch (err) {
        const errCode = extractErrorCode(err);
        if (
          (isToolNotFoundError(err) || errCode === "channel.offline") &&
          debouncedQuery &&
          hasOnlyKeywordCriteria &&
          !pageParam
        ) {
          return runHostBackupSearch();
        }
        throw err;
      }
    },
    getNextPageParam: (lastPage) =>
      lastPage.hasMore && typeof lastPage.nextOffsetID === "number" && lastPage.nextOffsetID > 0
        ? lastPage.nextOffsetID
        : undefined,
  });

  const inChatHits = useMemo<SearchHitMessage[]>(() => {
    const pages = inChatQuery.data?.pages ?? [];
    const seen = new Set<string>();
    const out: SearchHitMessage[] = [];
    for (const page of pages) {
      for (const hit of page.items ?? []) {
        const key = `${hit.message.subsessionID ?? ""}::${hit.message.id}`;
        if (!hit.message.id || seen.has(key)) continue;
        seen.add(key);
        out.push(hit);
      }
    }
    return out;
  }, [inChatQuery.data]);

  const inChatError = inChatQuery.isError
    ? inChatQuery.error instanceof Error
      ? inChatQuery.error.message
      : copy.searchErrorPrefix
    : inChatQuery.data?.pages[0]?.unsearchedError;

  const jumpToHitIndex = (nextIdx: number) => {
    if (!scopeSession || inChatHits.length === 0) return;
    const wrapped = ((nextIdx % inChatHits.length) + inChatHits.length) % inChatHits.length;
    setActiveHitIdx(wrapped);
    const hit = inChatHits[wrapped];
    if (onSelectInChatHit) {
      onSelectInChatHit(hit.message.id, hit.message.subsessionID);
    } else {
      onSelectResult(scopeSession.id, hit.message.id, hit.message.subsessionID);
    }
  };

  const handleInputKeyDown = (ev: React.KeyboardEvent<HTMLInputElement>) => {
    if (ev.key === "Escape") {
      ev.preventDefault();
      if (openMenu) {
        setOpenMenu(null);
        return;
      }
      setQuery("");
      setDebouncedQuery("");
      onExit?.();
      return;
    }
    if (ev.key === "Enter" && isScoped) {
      ev.preventDefault();
      const trimmed = query.trim();
      if (trimmed !== debouncedQuery) {
        setDebouncedQuery(trimmed);
        return;
      }
      if (inChatHits.length > 0) {
        const delta = ev.shiftKey ? -1 : 1;
        const target = activeHitIdx < 0 ? (ev.shiftKey ? inChatHits.length - 1 : 0) : activeHitIdx + delta;
        jumpToHitIndex(target);
      }
    }
  };

  if (isScoped && scopeSession) {
    const scopeTitle = sessionDisplayName(scopeSession);
    const hasFilterChipActive = Boolean(fromUserID || kind !== "all" || pinned || mentions);
    const chipCls = (active: boolean) =>
      `inline-flex h-6 items-center gap-1 rounded-control px-2 text-xs transition-colors ${
        active
          ? "border border-solid border-input bg-background font-medium text-foreground"
          : "border border-dashed border-input bg-transparent text-muted-foreground hover:bg-hover hover:text-foreground"
      }`;

    return (
      <div data-testid="in-session-search" className="flex min-h-0 flex-1 flex-col">
        {/* Search Input with Removable [Current Session ×] Scope Chip (max-w-128px, no redundant second ×) */}
        <div className="shrink-0 px-2.5 pb-1.5 pt-2.5">
          <div className="flex h-[30px] items-center gap-1.5 rounded-control border border-border bg-background px-2 text-muted-foreground focus-within:border-ring">
            <mk-icon name="search" size={14} className="shrink-0" />
            <span
              data-testid="inchat-scope-chip"
              className="inline-flex h-5 max-w-[128px] shrink-0 items-center gap-1 rounded-[4px] bg-selected pl-1.5 pr-0.5 text-xs font-medium text-foreground"
            >
              <span className="truncate">{scopeTitle}</span>
              <button
                type="button"
                data-testid="inchat-scope-remove-btn"
                aria-label={copy.inChatSearchExitScope}
                title={copy.inChatSearchExitScope}
                onClick={() => {
                  setDebouncedQuery(query.trim());
                  onRemoveScope?.();
                }}
                className="inline-flex size-4 shrink-0 items-center justify-center rounded-sm text-muted-foreground hover:bg-hover hover:text-foreground"
              >
                <mk-icon name="x" size={11} />
              </button>
            </span>
            <input
              ref={inputRef}
              type="search"
              data-testid="inchat-search-input"
              value={query}
              onChange={(ev) => setQuery(ev.target.value)}
              onKeyDown={handleInputKeyDown}
              aria-label={copy.searchInSessionPlaceholder}
              placeholder={copy.inChatSearchKeywordPlaceholder}
              className="min-w-[60px] flex-1 border-0 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
            />
          </div>
        </div>

        {/* Prototype .chips dashed/solid filter row */}
        {fromBackup ? (
          <div
            data-testid="inchat-backup-notice"
            className="shrink-0 border-b border-border-subtle px-3 pb-2 text-[11px] text-muted-foreground"
          >
            {copy.inChatSearchBackupNotice}
          </div>
        ) : (
          <div
            ref={filtersRef}
            data-testid="inchat-filter-chips"
            className="relative flex shrink-0 flex-wrap items-center gap-1.5 border-b border-border-subtle px-2.5 pb-2.5 pt-0.5"
          >
            {/* Sender Filter (hidden for broadcast channels) */}
            {!isScopeChannel && (
              <div className="relative">
                <button
                  type="button"
                  data-testid="inchat-filter-sender-btn"
                  aria-haspopup="menu"
                  aria-expanded={openMenu === "sender"}
                  onClick={() => setOpenMenu((m) => (m === "sender" ? null : "sender"))}
                  className={`${chipCls(Boolean(fromUserID))} max-w-[136px]`}
                >
                  <span className="truncate">
                    {selectedSender ? selectedSender.name : copy.inChatSearchFilterSender}
                  </span>
                  <mk-icon name="chevron-down" size={11} className="shrink-0" />
                </button>
                {openMenu === "sender" && (
                  <div
                    role="menu"
                    data-testid="inchat-sender-menu"
                    className="absolute left-0 top-full z-30 mt-1 flex max-h-56 w-56 flex-col overflow-y-auto rounded-[10px] bg-popover p-1 text-xs text-popover-foreground shadow-popover"
                  >
                    <button
                      type="button"
                      role="menuitemradio"
                      aria-checked={!fromUserID}
                      data-testid="inchat-sender-option-all"
                      onClick={() => {
                        setFromUserID("");
                        setOpenMenu(null);
                      }}
                      className={`flex h-7 w-full items-center justify-between rounded-control px-2 text-left transition-colors ${
                        !fromUserID
                          ? "bg-selected font-medium text-foreground"
                          : "text-foreground hover:bg-hover"
                      }`}
                    >
                      <span>{copy.inChatSearchFilterAllSenders}</span>
                      {!fromUserID && <mk-icon name="check" size={12} />}
                    </button>
                    {isScopeGroup && membersQuery.isPending ? (
                      <div className="px-2 py-2 text-xs text-muted-foreground">
                        {copy.inChatSearchMembersLoading}
                      </div>
                    ) : (
                      senderCandidates.map((cand) => {
                        const active = fromUserID === cand.id;
                        const { title, handle } = formatPeerLabel(cand.name, cand.username, cand.id);
                        return (
                          <button
                            key={cand.id}
                            type="button"
                            role="menuitemradio"
                            aria-checked={active}
                            data-testid={`inchat-sender-option-${cand.id}`}
                            onClick={() => {
                              setFromUserID(cand.id);
                              setOpenMenu(null);
                            }}
                            className={`flex min-h-7 w-full items-center gap-1.5 rounded-control px-2 py-1 text-left transition-colors ${
                              active
                                ? "bg-selected font-medium text-foreground"
                                : "text-foreground hover:bg-hover"
                            }`}
                          >
                            <span className="min-w-0 flex-1 truncate">{title}</span>
                            {handle && (
                              <span className="shrink-0 truncate text-[11px] text-muted-foreground">
                                {handle}
                              </span>
                            )}
                          </button>
                        );
                      })
                    )}
                  </div>
                )}
              </div>
            )}

            {/* Type / Kind Filter */}
            <div className="relative">
              <button
                type="button"
                data-testid="inchat-filter-kind-btn"
                aria-haspopup="menu"
                aria-expanded={openMenu === "kind"}
                onClick={() => setOpenMenu((m) => (m === "kind" ? null : "kind"))}
                className={chipCls(kind !== "all")}
              >
                <span>{kind === "all" ? copy.inChatSearchFilterType : copy.inChatSearchKinds[kind]}</span>
                <mk-icon name="chevron-down" size={11} />
              </button>
              {openMenu === "kind" && (
                <div
                  role="menu"
                  data-testid="inchat-kind-menu"
                  className="absolute left-0 top-full z-30 mt-1 flex w-36 flex-col rounded-[10px] bg-popover p-1 text-xs text-popover-foreground shadow-popover"
                >
                  {CHAT_SEARCH_KINDS.map((k) => {
                    const active = kind === k;
                    return (
                      <button
                        key={k}
                        type="button"
                        role="menuitemradio"
                        aria-checked={active}
                        data-testid={`inchat-kind-option-${k}`}
                        onClick={() => {
                          setKind(k);
                          setOpenMenu(null);
                        }}
                        className={`flex h-7 w-full items-center justify-between rounded-control px-2 text-left transition-colors ${
                          active
                            ? "bg-selected font-medium text-foreground"
                            : "text-foreground hover:bg-hover"
                        }`}
                      >
                        <span>{copy.inChatSearchKinds[k]}</span>
                        {active && <mk-icon name="check" size={12} />}
                      </button>
                    );
                  })}
                </div>
              )}
            </div>

            {/* Pinned Toggle */}
            <button
              type="button"
              data-testid="inchat-filter-pinned-btn"
              aria-pressed={pinned}
              onClick={() => setPinned((v) => !v)}
              className={chipCls(pinned)}
            >
              <mk-icon name="pin" size={11} />
              <span>{copy.inChatSearchFilterPinned}</span>
            </button>

            {/* @Me Mentions Toggle */}
            <button
              type="button"
              data-testid="inchat-filter-mentions-btn"
              aria-pressed={mentions}
              onClick={() => setMentions((v) => !v)}
              className={chipCls(mentions)}
            >
              <AtSignIcon size={11} />
              <span>{copy.inChatSearchFilterMentions}</span>
            </button>

            {hasFilterChipActive && (
              <button
                type="button"
                data-testid="inchat-clear-filters-btn"
                onClick={() => {
                  setKind("all");
                  setPinned(false);
                  setMentions(false);
                  setFromUserID("");
                }}
                className="inline-flex h-6 items-center rounded-control px-1.5 text-[11px] text-muted-foreground hover:text-foreground"
              >
                {copy.inChatSearchClearFilters}
              </button>
            )}
          </div>
        )}

        {/* Hit count & ↑ / ↓ step navigation bar (.res-h) */}
        {inChatHits.length > 0 && (
          <div
            data-testid="inchat-hit-nav"
            className="tabular flex h-8 shrink-0 items-center justify-between pl-3.5 pr-1.5 text-xs text-muted-foreground"
          >
            <span data-testid="inchat-hit-counter">
              {copy.inChatSearchHitCounter(activeHitIdx, inChatHits.length)}
            </span>
            <div className="flex items-center">
              <button
                type="button"
                data-testid="inchat-hit-prev"
                aria-label={copy.inChatSearchPrevHit}
                title={copy.inChatSearchPrevHit}
                onClick={() => jumpToHitIndex(activeHitIdx <= 0 ? inChatHits.length - 1 : activeHitIdx - 1)}
                className="inline-flex size-6 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
              >
                <mk-icon name="chevron-up" size={14} />
              </button>
              <button
                type="button"
                data-testid="inchat-hit-next"
                aria-label={copy.inChatSearchNextHit}
                title={copy.inChatSearchNextHit}
                onClick={() => jumpToHitIndex(activeHitIdx < 0 ? 0 : activeHitIdx + 1)}
                className="inline-flex size-6 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
              >
                <mk-icon name="chevron-down" size={14} />
              </button>
            </div>
          </div>
        )}

        {/* In-Chat Search Results / Helper */}
        <div className="flex min-h-0 flex-1 flex-col overflow-y-auto p-1.5">
          {inChatError && (
            <div
              role="alert"
              data-testid="in-session-search-error"
              className="mx-1 mb-2 rounded-control border border-destructive bg-destructive-soft px-2.5 py-2 text-xs text-destructive"
            >
              {copy.searchErrorPrefix}: {inChatError}
            </div>
          )}

          {!hasInChatCriteria ? (
            <div data-testid="inchat-empty-prompt" className="flex flex-col gap-1.5 py-2">
              {!isScopeChannel && (
                <div className="flex flex-col">
                  <div className="px-2 pb-1 pt-1 text-[11px] font-medium text-muted-foreground">
                    {copy.inChatSearchSuggestSenders}
                  </div>
                  {isScopeGroup && membersQuery.isPending ? (
                    <div
                      data-testid="inchat-members-loading"
                      className="px-2 py-2 text-xs text-muted-foreground"
                    >
                      {copy.inChatSearchMembersLoading}
                    </div>
                  ) : senderCandidates.length > 0 ? (
                    senderCandidates.slice(0, 8).map((cand) => {
                      const { title, handle } = formatPeerLabel(cand.name, cand.username, cand.id);
                      return (
                        <button
                          key={cand.id}
                          type="button"
                          data-testid={`inchat-suggest-sender-${cand.id}`}
                          onClick={() => setFromUserID(cand.id)}
                          className="flex min-h-10 w-full items-center gap-2.5 rounded-control px-2 py-1 text-left transition-colors hover:bg-hover"
                        >
                          <mk-avatar
                            src={cand.avatarURL || ""}
                            name={title}
                            seed={cand.id}
                            size={24}
                            shape="circle"
                            className="shrink-0"
                          />
                          <div className="tg-row-ids">
                            <span className="tg-row-ids-name truncate text-sm font-medium text-foreground">
                              {title}
                            </span>
                            {handle && (
                              <span className="tg-row-ids-handle truncate text-xs text-muted-foreground">
                                {handle}
                              </span>
                            )}
                          </div>
                        </button>
                      );
                    })
                  ) : (
                    <p className="m-0 px-2 py-1 text-xs text-muted-foreground">
                      {copy.inChatSearchEmptyPrompt}
                    </p>
                  )}
                </div>
              )}
              {isScopeChannel && (
                <p className="m-0 px-2 py-2 text-xs text-muted-foreground">
                  {copy.inChatSearchEmptyPrompt}
                </p>
              )}
            </div>
          ) : inChatQuery.isPending ? (
            <div className="py-6 text-center text-xs text-muted-foreground">{copy.loading}</div>
          ) : inChatHits.length === 0 && !inChatError && !inChatQuery.hasNextPage ? (
            <div className="py-8 text-center text-xs text-muted-foreground">
              {copy.inChatSearchNoHits}
            </div>
          ) : (
            <>
              {inChatHits.length === 0 && !inChatError && inChatQuery.hasNextPage && (
                <div
                  data-testid="inchat-empty-page-has-more"
                  className="px-2 py-4 text-center text-xs text-muted-foreground"
                >
                  {copy.inChatSearchEmptyPageHasMore}
                </div>
              )}

              {inChatHits.map((hit, idx) => {
                const msg = hit.message;
                const tg = getMessageTelegram(msg);
                const { title: senderTitle, handle: senderHandle } = formatPeerLabel(
                  msg.senderName,
                  tg?.senderUsername,
                  msg.senderID || scopeTitle,
                );
                const topicLabel = resolveHumanTopicTitle(hit, topics);
                const snippet = summarizeMessageSnippet(msg);
                const kindTag = resolveHitKindTag(msg, copy.inChatSearchKinds);
                const isSelected = idx === activeHitIdx;

                return (
                  <button
                    key={`${msg.subsessionID ?? ""}-${msg.id}`}
                    type="button"
                    data-testid={`inchat-hit-${msg.id}`}
                    aria-current={isSelected ? "true" : undefined}
                    onClick={() => jumpToHitIndex(idx)}
                    className={`flex w-full items-start gap-2.5 rounded-control px-2 py-2 text-left transition-colors ${
                      isSelected ? "bg-selected" : "hover:bg-hover"
                    }`}
                  >
                    <mk-avatar
                      src={tg?.senderAvatarURL || ""}
                      name={senderTitle}
                      seed={msg.senderID || msg.id}
                      size={24}
                      shape="circle"
                      className="mt-0.5 shrink-0"
                    />
                    <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                      <div className="flex items-baseline gap-1.5">
                        <span className="truncate text-xs font-medium text-foreground">
                          {senderTitle}
                        </span>
                        {senderHandle && (
                          <span className="truncate text-[11px] text-muted-foreground">
                            {senderHandle}
                          </span>
                        )}
                        <span className="tabular ml-auto shrink-0 text-[11px] text-muted-foreground">
                          {formatShortTime(msg.time, locale)}
                        </span>
                      </div>
                      <span className="line-clamp-2 text-[12.5px] leading-snug text-muted-foreground">
                        {kindTag && (
                          <span className="mr-1.5 inline-flex h-[17px] items-center rounded bg-muted px-1 align-middle text-[11px] font-medium text-muted-foreground">
                            {kindTag}
                          </span>
                        )}
                        <HighlightedSnippet text={snippet} needle={debouncedQuery} />
                      </span>
                      {topicLabel && (
                        <span
                          data-testid={`search-hit-topic-${msg.id}`}
                          className="mt-0.5 inline-flex max-w-full items-center gap-0.5 self-start rounded bg-muted px-1.5 py-0.5 text-[11px] text-muted-foreground"
                        >
                          <mk-icon name="hash" size={10} className="shrink-0" />
                          <span className="truncate">{topicLabel}</span>
                        </span>
                      )}
                    </div>
                  </button>
                );
              })}

              {inChatQuery.hasNextPage && (
                <div className="px-1 pt-2">
                  <button
                    type="button"
                    data-testid="inchat-search-load-more"
                    disabled={inChatQuery.isFetchingNextPage}
                    onClick={() => void inChatQuery.fetchNextPage()}
                    className="inline-flex h-7 w-full items-center justify-center rounded-control border border-border bg-transparent text-xs font-medium text-muted-foreground transition-colors hover:bg-hover hover:text-foreground disabled:opacity-60"
                  >
                    {inChatQuery.isFetchingNextPage
                      ? copy.inspectorLoadingMore
                      : inChatHits.length === 0
                        ? copy.inChatSearchContinueOlder
                        : copy.inChatSearchLoadMore}
                  </button>
                </div>
              )}
            </>
          )}
        </div>
      </div>
    );
  }

  // Standalone Global Search fallback (e.g. when SearchSidebar is mounted directly without scopeSession)
  return (
    <div data-testid="search-sidebar" className="flex min-h-0 flex-1 flex-col">
      <div className="shrink-0 px-2.5 pb-1.5 pt-2.5">
        <div className="flex h-[30px] items-center gap-1.5 rounded-control border border-border bg-background px-2 text-muted-foreground focus-within:border-ring">
          <mk-icon name="search" size={14} className="shrink-0" />
          <input
            ref={inputRef}
            type="search"
            data-testid="global-search-input"
            value={query}
            onChange={(ev) => setQuery(ev.target.value)}
            onKeyDown={handleInputKeyDown}
            aria-label={copy.searchPlaceholder}
            placeholder={copy.searchPlaceholder}
            className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
          />
          {query && (
            <button
              type="button"
              aria-label={copy.clearSearchLabel}
              onClick={() => {
                setQuery("");
                setDebouncedQuery("");
              }}
              className="inline-flex size-5 shrink-0 items-center justify-center rounded text-muted-foreground hover:bg-hover hover:text-foreground"
            >
              <mk-icon name="x" size={12} />
            </button>
          )}
        </div>
      </div>
      <GlobalSearchResults
        query={query}
        sessions={sessions}
        channel={channel}
        accountType={accountType}
        fromBackup={fromBackup}
        canWrite={canWrite}
        onSelectResult={onSelectResult}
        onOpenSession={onOpenSession}
      />
    </div>
  );
}
