import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { useHostContext } from "@/bridge/host-context";
import { useAvatarOverrides } from "@/hooks/useAvatarOverrides";
import { usePresenceMap } from "@/hooks/usePresencePolling";
import {
  formatShortTime,
  formatUnreadCount,
  isPresenceOnline,
  sessionDisplayName,
  topicToneStyle,
} from "@/lib/format";
import { getCopy } from "@/locales/i18n";
import {
  getSessionTelegram,
  getSessionUsernames,
  type AccountType,
  type ChatFolder,
  type ForumTopic,
  type Session,
} from "@/types/telegram";
import { LockIcon, MegaphoneIcon, SquarePenIcon } from "./Icons";

function SessionRow({
  session,
  selected,
  online = false,
  locale,
  onSelect,
}: {
  session: Session;
  selected: boolean;
  online?: boolean;
  locale: "zh-Hans" | "en";
  onSelect: (session: Session) => void;
}) {
  const copy = getCopy(locale);
  const { getAvatarOverride, reconnectEpoch } = useAvatarOverrides();
  const tg = getSessionTelegram(session);
  const peerAvatarOverride =
    getAvatarOverride(session.contactID).epoch > 0
      ? getAvatarOverride(session.contactID)
      : getAvatarOverride(session.id);
  const effectiveAvatarURL = peerAvatarOverride.url || session.avatarURL || "";
  const avatarKey = `${session.id}:${effectiveAvatarURL}:${peerAvatarOverride.epoch}:${reconnectEpoch}`;
  const title = sessionDisplayName(session);
  const usernames = getSessionUsernames(session);
  const primaryHandle =
    usernames[0] && `@${usernames[0]}`.toLowerCase() !== title.toLowerCase()
      ? `@${usernames[0]}`
      : "";
  const unread = tg?.unreadCount ?? 0;
  const mentions = tg?.unreadMentionsCount ?? 0;
  const unreadLabel = formatUnreadCount(unread, "badge");

  const avatarBadge =
    tg?.chatType === "channel" ? (
      <span
        data-testid={`session-badge-channel-${session.id}`}
        className="tg-av-badge"
        aria-hidden="true"
      >
        <MegaphoneIcon size={11} />
      </span>
    ) : tg?.isForum ? (
      <span
        data-testid={`session-badge-forum-${session.id}`}
        className="tg-av-badge"
        aria-hidden="true"
      >
        <mk-icon name="hash" size={11} />
      </span>
    ) : tg?.chatType === "bot" ? (
      <span
        data-testid={`session-badge-bot-${session.id}`}
        className="tg-av-badge"
        aria-hidden="true"
      >
        <mk-icon name="bot" size={11} />
      </span>
    ) : online ? (
      <span
        data-testid={`session-online-dot-${session.id}`}
        className="tg-online-dot absolute -bottom-0.5 -right-0.5 size-2.5 rounded-full"
      />
    ) : null;

  return (
    <button
      type="button"
      data-testid={`session-item-${session.id}`}
      aria-current={selected ? "true" : undefined}
      onClick={() => onSelect(session)}
      className={`flex min-h-[52px] w-full items-center gap-2.5 rounded-control px-2 py-[7px] text-left transition-colors ${
        selected
          ? "tg-ring-selected bg-selected text-foreground"
          : "bg-transparent text-foreground hover:bg-hover"
      }`}
    >
      <div className="relative shrink-0">
        <mk-avatar
          key={avatarKey}
          src={effectiveAvatarURL}
          name={title}
          seed={session.id}
          size={36}
          shape="circle"
          className="shrink-0"
        />
        {avatarBadge}
      </div>
      <div className="flex min-w-0 flex-1 flex-col gap-0.5">
        <div className="flex items-center gap-1.5">
          <div className="tg-row-ids">
            <span className="tg-row-ids-name truncate text-sm font-medium">{title}</span>
            {primaryHandle && (
              <span className="tg-row-ids-handle truncate text-xs font-normal text-muted-foreground">
                {primaryHandle}
              </span>
            )}
          </div>
          {tg?.muted && (
            <mk-icon
              name="bell-off"
              size={12}
              className="shrink-0 text-muted-foreground"
              label={copy.inspectorStatusMuted}
            />
          )}
          <span className="tabular ml-auto shrink-0 text-[11px] text-muted-foreground">
            {formatShortTime(session.lastMessageTime, locale)}
          </span>
        </div>
        <div className="flex items-center gap-1.5">
          <span className="min-w-0 flex-1 truncate text-xs text-muted-foreground">
            {session.content || primaryHandle}
          </span>
          {mentions > 0 && (
            <span
              aria-label="@"
              className="tg-brand-badge tabular inline-flex h-[18px] min-w-[18px] shrink-0 items-center justify-center rounded-full px-1 text-[11px] font-semibold"
            >
              @
            </span>
          )}
          {unread > 0 && (
            <span
              className={`tabular inline-flex h-[18px] min-w-[18px] shrink-0 items-center justify-center rounded-full px-1.5 text-[11px] font-semibold ${
                tg?.muted ? "bg-active text-muted-foreground" : "tg-brand-badge"
              }`}
            >
              {unreadLabel}
            </span>
          )}
          {tg?.pinned && (
            <span aria-label={copy.pinnedLabel} className="shrink-0 text-muted-foreground">
              <mk-icon name="pin" size={11} />
            </span>
          )}
        </div>
      </div>
    </button>
  );
}

export function TopicSidebar({
  forumSession,
  topics,
  loading,
  selectedSubsessionID,
  onBack,
  onSelectTopic,
  onOpenDetails,
}: {
  forumSession: Session;
  topics: readonly ForumTopic[];
  loading: boolean;
  selectedSubsessionID?: string;
  onBack: () => void;
  onSelectTopic: (subsessionID: string) => void;
  onOpenDetails?: () => void;
}) {
  const { locale } = useHostContext();
  const { getAvatarOverride, reconnectEpoch } = useAvatarOverrides();
  const copy = getCopy(locale);
  const [keyword, setKeyword] = useState("");
  const tg = getSessionTelegram(forumSession);
  const forumAvatarOverride = getAvatarOverride(forumSession.id);
  const effectiveForumAvatarURL = forumAvatarOverride.url || forumSession.avatarURL || "";
  const forumAvatarKey = `${forumSession.id}:${effectiveForumAvatarURL}:${forumAvatarOverride.epoch}:${reconnectEpoch}`;

  const visibleTopics = useMemo(() => {
    const q = keyword.trim().toLowerCase();
    const list = topics.filter((t) => !t.hidden);
    const filtered = q ? list.filter((t) => t.title.toLowerCase().includes(q)) : list;
    return [...filtered].sort((a, b) => {
      const aGen = a.subsessionID === "" || a.anchorMessageID === "1" ? 1 : 0;
      const bGen = b.subsessionID === "" || b.anchorMessageID === "1" ? 1 : 0;
      if (aGen !== bGen) return bGen - aGen;
      const aPin = a.pinned ? 1 : 0;
      const bPin = b.pinned ? 1 : 0;
      return bPin - aPin;
    });
  }, [topics, keyword]);

  const hasGeneral = visibleTopics.some((t) => t.subsessionID === "" || t.anchorMessageID === "1");
  const showSynthesizedGeneral =
    !hasGeneral &&
    (!keyword.trim() || copy.topicGeneral.toLowerCase().includes(keyword.trim().toLowerCase()));
  const showTopicFilter = topics.filter((t) => !t.hidden).length > 12;

  const renderTopicRow = (topic: ForumTopic) => {
    const active = (selectedSubsessionID ?? "") === topic.subsessionID;
    const isGeneral = topic.subsessionID === "" || topic.anchorMessageID === "1";
    const tone = topicToneStyle(topic.iconColor, topic.subsessionID || topic.title);
    const unread = topic.unreadCount ?? 0;
    const replyCount = topic.replyCount ?? 0;
    const previewText =
      topic.lastReplyPreview?.trim() ||
      (replyCount > 0
        ? copy.repliesCount(replyCount)
        : unread > 0
          ? ""
          : copy.topicNoReplies);
    const displayTitle = isGeneral ? topic.title || copy.topicGeneral : topic.title;
    const initialChar = Array.from(displayTitle.trim())[0] || "#";

    return (
      <button
        key={topic.subsessionID || "general"}
        type="button"
        data-testid={`topic-item-${topic.subsessionID || "general"}`}
        aria-current={active ? "true" : undefined}
        onClick={() => onSelectTopic(topic.subsessionID)}
        className={`flex min-h-[48px] w-full items-center gap-2.5 rounded-control px-2 py-1.5 text-left transition-colors ${
          active
            ? "tg-ring-selected bg-selected text-foreground"
            : "bg-transparent text-foreground hover:bg-hover"
        }`}
      >
        <span
          aria-hidden="true"
          style={isGeneral ? undefined : tone}
          className={`flex size-7 shrink-0 items-center justify-center rounded-[8px] text-xs font-semibold ${
            isGeneral ? "bg-muted text-muted-foreground" : ""
          }`}
        >
          {isGeneral ? (
            <mk-icon name="hash" size={14} />
          ) : (
            <span className="leading-none">{initialChar.toUpperCase()}</span>
          )}
        </span>
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <div className="flex items-center gap-1.5">
            <span className="min-w-0 truncate text-sm font-medium">{displayTitle}</span>
            {topic.closed && (
              <span
                aria-label={copy.topicClosed}
                title={copy.topicClosed}
                className="inline-flex shrink-0 items-center text-muted-foreground"
              >
                <LockIcon size={12} />
              </span>
            )}
            <span className="tabular ml-auto shrink-0 text-[11px] text-muted-foreground">
              {formatShortTime(topic.lastReplyTime, locale)}
            </span>
          </div>
          <div className="flex items-center gap-1.5">
            <span className="min-w-0 flex-1 truncate text-xs text-muted-foreground">
              {previewText}
            </span>
            {unread > 0 && (
              <span className="tg-brand-badge tabular inline-flex h-[18px] min-w-[18px] shrink-0 items-center justify-center rounded-full px-1.5 text-[11px] font-semibold">
                {formatUnreadCount(unread, "badge")}
              </span>
            )}
            {topic.pinned && !isGeneral && (
              <span aria-label={copy.pinnedLabel} className="shrink-0 text-muted-foreground">
                <mk-icon name="pin" size={11} />
              </span>
            )}
          </div>
        </div>
      </button>
    );
  };

  return (
    <div
      data-testid="forum-topic-sidebar"
      className="tg-slide-in flex min-h-0 flex-1 flex-col"
    >
      <div className="flex shrink-0 flex-col gap-1.5 border-b border-border-subtle px-2 pb-2.5 pt-2">
        <button
          type="button"
          data-testid="back-to-chats-btn"
          onClick={onBack}
          className="inline-flex h-[26px] items-center gap-1 self-start rounded-control pl-1 pr-2 text-xs font-medium text-muted-foreground hover:bg-hover hover:text-foreground"
        >
          <mk-icon name="chevron-left" size={14} />
          <span>{copy.backToChats}</span>
        </button>

        <button
          type="button"
          data-testid="forum-details-btn"
          aria-label={copy.groupDetailsAction}
          onClick={onOpenDetails}
          disabled={!onOpenDetails}
          className="flex min-h-[44px] w-full items-center gap-2.5 rounded-control px-2 py-1 text-left transition-colors hover:bg-hover disabled:cursor-default disabled:hover:bg-transparent"
        >
          <div className="relative shrink-0">
            <mk-avatar
              key={forumAvatarKey}
              src={effectiveForumAvatarURL}
              name={sessionDisplayName(forumSession)}
              seed={forumSession.id}
              size={32}
              shape="circle"
              className="shrink-0"
            />
            <span className="tg-av-badge" aria-hidden="true">
              <mk-icon name="hash" size={11} />
            </span>
          </div>
          <div className="min-w-0 flex-1">
            <div className="truncate text-sm font-medium text-foreground">
              {sessionDisplayName(forumSession)}
            </div>
            <div className="tabular truncate text-xs text-muted-foreground" data-testid="forum-header-meta">
              {tg?.memberCount ? `${copy.membersCount(tg.memberCount)} · ` : ""}
              {copy.topicsCount(topics.length)}
            </div>
          </div>
        </button>

        {showTopicFilter && (
          <label className="mx-0.5 flex h-[30px] items-center gap-1.5 rounded-control border border-border bg-background px-2 text-muted-foreground focus-within:border-ring">
            <mk-icon name="search" size={13} className="shrink-0" />
            <input
              type="search"
              value={keyword}
              onChange={(ev) => setKeyword(ev.target.value)}
              aria-label={copy.filterTopics}
              placeholder={copy.filterTopics}
              className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
            />
          </label>
        )}
      </div>

      <div className="flex min-h-0 flex-1 flex-col overflow-y-auto p-1.5">
        {loading ? (
          <div className="py-6 text-center text-xs text-muted-foreground">{copy.loading}</div>
        ) : (
          <>
            {showSynthesizedGeneral && (
              <button
                type="button"
                data-testid="topic-item-general"
                aria-current={!selectedSubsessionID ? "true" : undefined}
                onClick={() => onSelectTopic("")}
                className={`flex min-h-[48px] w-full items-center gap-2.5 rounded-control px-2 py-1.5 text-left transition-colors ${
                  !selectedSubsessionID
                    ? "tg-ring-selected bg-selected text-foreground"
                    : "bg-transparent text-foreground hover:bg-hover"
                }`}
              >
                <span
                  aria-hidden="true"
                  className="flex size-7 shrink-0 items-center justify-center rounded-[8px] bg-muted text-muted-foreground"
                >
                  <mk-icon name="hash" size={14} />
                </span>
                <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                  <span className="truncate text-sm font-medium">{copy.topicGeneral}</span>
                  <span className="truncate text-xs text-muted-foreground">{copy.topicNoReplies}</span>
                </div>
              </button>
            )}
            {visibleTopics.map(renderTopicRow)}
          </>
        )}
      </div>
    </div>
  );
}

export function SessionSidebar({
  accountType,
  sessions,
  folders,
  activeFolder: controlledActiveFolder,
  serverFilteredFolderID,
  loading,
  directorySyncing,
  hasMore,
  loadingMore,
  selectedSessionID,
  searchQuery,
  searchInputRef,
  onSearchQueryChange,
  onNewDirectChat,
  onOpenBotScope,
  onSelectFolder,
  onSelectSession,
  onLoadMore,
  initialScrollTop,
  onScrollTopChange,
  renderGlobalSearchBody,
}: {
  accountType?: AccountType;
  sessions: readonly Session[];
  folders: readonly ChatFolder[];
  activeFolder?: string;
  serverFilteredFolderID?: number;
  loading: boolean;
  directorySyncing?: boolean;
  hasMore?: boolean;
  loadingMore?: boolean;
  selectedSessionID?: string;
  searchQuery?: string;
  searchInputRef?: React.RefObject<HTMLInputElement | null>;
  onSearchQueryChange?: (next: string) => void;
  onNewDirectChat?: () => void;
  onOpenBotScope?: () => void;
  onSelectFolder?: (folderKey: string) => void;
  onSelectSession: (session: Session) => void;
  onLoadMore?: () => void;
  initialScrollTop?: number;
  onScrollTopChange?: (scrollTop: number) => void;
  renderGlobalSearchBody?: () => React.ReactNode;
}) {
  const { locale } = useHostContext();
  const copy = getCopy(locale);
  const presenceMap = usePresenceMap();
  const [uncontrolledKeyword, setUncontrolledKeyword] = useState("");
  const keyword = searchQuery !== undefined ? searchQuery : uncontrolledKeyword;
  const setKeyword = onSearchQueryChange ?? setUncontrolledKeyword;

  const [uncontrolledFolder, setUncontrolledFolder] = useState<string>("all");
  const activeFolder = controlledActiveFolder ?? uncontrolledFolder;
  const setActiveFolder = onSelectFolder ?? setUncontrolledFolder;
  const [archiveExpanded, setArchiveExpanded] = useState(false);

  const foldersRef = useRef<HTMLDivElement>(null);
  const [folderMask, setFolderMask] = useState<"" | "left" | "right" | "both">("");
  const listScrollRef = useRef<HTMLDivElement>(null);
  const initialScrollTopRef = useRef(initialScrollTop ?? 0);

  useLayoutEffect(() => {
    if (initialScrollTopRef.current > 0 && listScrollRef.current) {
      listScrollRef.current.scrollTop = initialScrollTopRef.current;
    }
  }, []);

  const isBot = accountType === "bot";
  const isConfirmedUser = accountType === "user";

  const updateFolderMask = useCallback(() => {
    const el = foldersRef.current;
    if (!el || el.scrollWidth <= el.clientWidth + 1) {
      setFolderMask("");
      return;
    }
    const left = el.scrollLeft > 2;
    const right = el.scrollLeft + el.clientWidth < el.scrollWidth - 2;
    setFolderMask(left && right ? "both" : left ? "left" : right ? "right" : "");
  }, []);

  useEffect(() => {
    updateFolderMask();
  }, [folders, sessions.length, updateFolderMask]);

  const isSessionOnline = (s: Session): boolean => {
    if (!isConfirmedUser) return false;
    const tg = getSessionTelegram(s);
    if (tg?.chatType !== "private") return false;
    const peerKey = s.contactID || s.id;
    return isPresenceOnline(presenceMap[peerKey] ?? presenceMap[s.id]);
  };

  const handleHorizontalWheel = (ev: React.WheelEvent<HTMLDivElement>) => {
    const el = ev.currentTarget;
    if (el.scrollWidth <= el.clientWidth) return;
    if (Math.abs(ev.deltaY) > Math.abs(ev.deltaX)) {
      ev.preventDefault();
      el.scrollLeft += ev.deltaY;
      updateFolderMask();
    }
  };

  const totalUnread = useMemo(
    () => sessions.reduce((acc, s) => acc + (getSessionTelegram(s)?.unreadCount ?? 0), 0),
    [sessions],
  );

  const formattedFolderUnread = formatUnreadCount(totalUnread, "folder");

  const filteredSessions = useMemo(() => {
    const q = keyword.trim().toLowerCase();
    return sessions.filter((s) => {
      const tg = getSessionTelegram(s);
      if (q && !renderGlobalSearchBody) {
        const handles = getSessionUsernames(s)
          .map((u) => `@${u}`)
          .join(" ");
        const hay = `${sessionDisplayName(s)} ${handles} ${s.content}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }

      if (isBot) {
        return true;
      }

      if (activeFolder === "unread") {
        return (tg?.unreadCount ?? 0) > 0;
      }
      if (activeFolder !== "all" && serverFilteredFolderID === undefined) {
        const folder = folders.find((f) => String(f.folderID) === activeFolder);
        if (folder) {
          const excluded = folder.excludeSessionIDs?.includes(s.id);
          if (excluded) return false;
          if (folder.includeSessionIDs && folder.includeSessionIDs.length > 0) {
            return (
              folder.includeSessionIDs.includes(s.id) ||
              Boolean(folder.pinnedSessionIDs?.includes(s.id))
            );
          }
        }
      }
      return true;
    });
  }, [sessions, keyword, renderGlobalSearchBody, isBot, activeFolder, serverFilteredFolderID, folders]);

  const archivedSessions = useMemo(
    () => (isBot ? [] : filteredSessions.filter((s) => Boolean(getSessionTelegram(s)?.archived))),
    [filteredSessions, isBot],
  );
  const activeSessions = useMemo(
    () => (isBot ? filteredSessions : filteredSessions.filter((s) => !getSessionTelegram(s)?.archived)),
    [filteredSessions, isBot],
  );
  const orderedActiveSessions = useMemo(() => {
    if (isBot) return activeSessions;
    const pinned = activeSessions
      .filter((s) => Boolean(getSessionTelegram(s)?.pinned))
      .sort(
        (a, b) =>
          (getSessionTelegram(a)?.pinnedOrder ?? 0) - (getSessionTelegram(b)?.pinnedOrder ?? 0),
      );
    const regular = activeSessions.filter((s) => !getSessionTelegram(s)?.pinned);
    return [...pinned, ...regular];
  }, [activeSessions, isBot]);

  const showingGlobalSearch = Boolean(renderGlobalSearchBody);

  const folderMaskClass =
    folderMask === "both"
      ? "tg-folders-mask-both"
      : folderMask === "left"
        ? "tg-folders-mask-left"
        : folderMask === "right"
          ? "tg-folders-mask-right"
          : "";

  return (
    <div
      data-testid={showingGlobalSearch ? "search-sidebar" : undefined}
      className="flex min-h-0 flex-1 flex-col"
    >
      {/* Unified .sbar search input + New Direct Chat [✎] button */}
      <div className="flex shrink-0 items-center gap-1.5 px-2.5 pb-1.5 pt-2.5">
        <label className="flex h-[30px] min-w-0 flex-1 items-center gap-1.5 rounded-control border border-border bg-background px-2 text-muted-foreground focus-within:border-ring">
          <mk-icon name="search" size={14} className="shrink-0" />
          <input
            ref={searchInputRef}
            type="search"
            data-testid="global-search-input"
            value={keyword}
            onChange={(ev) => setKeyword(ev.target.value)}
            onKeyDown={(ev) => {
              if (ev.key === "Escape" && keyword) {
                ev.preventDefault();
                setKeyword("");
              }
            }}
            aria-label={isBot ? copy.filterObserved : copy.filterSessions}
            placeholder={isBot ? copy.filterObserved : copy.filterSessions}
            className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
          />
          {keyword && (
            <button
              type="button"
              data-testid="global-search-clear-btn"
              aria-label={copy.clearSearchLabel}
              onClick={() => setKeyword("")}
              className="inline-flex size-5 shrink-0 items-center justify-center rounded text-muted-foreground hover:bg-hover hover:text-foreground"
            >
              <mk-icon name="x" size={12} />
            </button>
          )}
        </label>
        {isConfirmedUser && onNewDirectChat && (
          <button
            type="button"
            data-testid="new-direct-chat-btn"
            aria-label={copy.newDirectChatAction}
            title={copy.newDirectChatAction}
            onClick={onNewDirectChat}
            className="inline-flex size-7 shrink-0 items-center justify-center rounded-control text-muted-foreground transition-colors hover:bg-hover hover:text-foreground"
          >
            <SquarePenIcon size={15} />
          </button>
        )}
      </div>

      {showingGlobalSearch ? (
        renderGlobalSearchBody?.()
      ) : (
        <>
          {/* Prototype .folders minimal 30px underline tab bar (User mode only) */}
          {isConfirmedUser && (
            <div
              ref={foldersRef}
              role="tablist"
              data-testid="folder-tabs"
              aria-label="Folders"
              onScroll={updateFolderMask}
              onWheel={handleHorizontalWheel}
              className={`tg-no-scrollbar flex h-[30px] shrink-0 items-center gap-3.5 overflow-x-auto border-b border-border-subtle px-3 ${folderMaskClass}`}
            >
              <button
                type="button"
                role="tab"
                aria-selected={activeFolder === "all"}
                onClick={() => setActiveFolder("all")}
                className={`inline-flex h-[30px] shrink-0 items-center gap-1 whitespace-nowrap border-b-2 text-xs ${
                  activeFolder === "all"
                    ? "border-foreground font-medium text-foreground"
                    : "border-transparent font-normal text-muted-foreground hover:text-foreground"
                }`}
              >
                {copy.folderAll}
              </button>
              <button
                type="button"
                role="tab"
                aria-selected={activeFolder === "unread"}
                onClick={() => setActiveFolder("unread")}
                className={`inline-flex h-[30px] shrink-0 items-center gap-1 whitespace-nowrap border-b-2 text-xs ${
                  activeFolder === "unread"
                    ? "border-foreground font-medium text-foreground"
                    : "border-transparent font-normal text-muted-foreground hover:text-foreground"
                }`}
              >
                <span>{copy.folderUnread}</span>
                {formattedFolderUnread && (
                  <span
                    data-testid="folder-unread-count"
                    className="tabular text-[11px] font-normal text-muted-foreground"
                  >
                    {formattedFolderUnread}
                  </span>
                )}
              </button>
              {folders.map((folder) => {
                const fid = String(folder.folderID);
                const selected = activeFolder === fid;
                return (
                  <button
                    key={fid}
                    type="button"
                    role="tab"
                    aria-selected={selected}
                    onClick={() => setActiveFolder(fid)}
                    className={`inline-flex h-[30px] shrink-0 items-center gap-1 whitespace-nowrap border-b-2 text-xs ${
                      selected
                        ? "border-foreground font-medium text-foreground"
                        : "border-transparent font-normal text-muted-foreground hover:text-foreground"
                    }`}
                  >
                    {folder.emoticon && <span aria-hidden="true">{folder.emoticon}</span>}
                    <span>{folder.title}</span>
                  </button>
                );
              })}
            </div>
          )}

          {directorySyncing && (
            <div
              data-testid="directory-syncing-bar"
              role="status"
              className="mx-2.5 mt-1.5 flex shrink-0 items-center gap-1.5 rounded-control bg-muted/60 px-2.5 py-1 text-[11px] text-muted-foreground"
            >
              <mk-icon name="refresh-cw" size={11} className="shrink-0 animate-spin" />
              <span className="truncate">{copy.directorySyncingNotice}</span>
            </div>
          )}

          <div
            ref={listScrollRef}
            onScroll={(e) => onScrollTopChange?.(e.currentTarget.scrollTop)}
            className="flex min-h-0 flex-1 flex-col overflow-y-auto p-1.5"
          >
            {loading ? (
              <div className="py-6 text-center text-xs text-muted-foreground">{copy.loading}</div>
            ) : orderedActiveSessions.length === 0 && archivedSessions.length === 0 ? (
              <div className="py-8 text-center text-xs text-muted-foreground">{copy.noSessions}</div>
            ) : (
              orderedActiveSessions.map((s) => (
                <SessionRow
                  key={s.id}
                  session={s}
                  selected={s.id === selectedSessionID}
                  online={isSessionOnline(s)}
                  locale={locale}
                  onSelect={onSelectSession}
                />
              ))
            )}

            {/* M4: Always expose session pagination even when current filter hides page-1 results */}
            {!loading && hasMore && onLoadMore && (
              <div className="px-1.5 py-2">
                <button
                  type="button"
                  data-testid="load-more-sessions-btn"
                  disabled={loadingMore}
                  onClick={onLoadMore}
                  className="inline-flex h-7 w-full items-center justify-center rounded-control border border-input bg-background px-2.5 text-xs font-medium text-foreground hover:bg-muted disabled:opacity-60"
                >
                  {loadingMore ? copy.loadingMoreSessions : copy.loadMoreSessions}
                </button>
              </div>
            )}
          </div>

          {/* User mode: collapsible archived section */}
          {isConfirmedUser && archivedSessions.length > 0 && (
            <div className="shrink-0 border-t border-border-subtle">
              <button
                type="button"
                data-testid="archive-toggle-btn"
                aria-expanded={archiveExpanded}
                onClick={() => setArchiveExpanded((v) => !v)}
                className="flex h-9 w-full items-center gap-2 px-3.5 text-left text-xs font-medium text-muted-foreground hover:text-foreground"
              >
                <mk-icon name={archiveExpanded ? "chevron-down" : "chevron-right"} size={14} />
                <span>{copy.sectionArchived}</span>
                <span className="tabular">({archivedSessions.length})</span>
              </button>
              {archiveExpanded && (
                <div className="max-h-48 overflow-y-auto p-1.5 pt-0">
                  {archivedSessions.map((s) => (
                    <SessionRow
                      key={s.id}
                      session={s}
                      selected={s.id === selectedSessionID}
                      online={isSessionOnline(s)}
                      locale={locale}
                      onSelect={onSelectSession}
                    />
                  ))}
                </div>
              )}
            </div>
          )}

          {/* Bot mode: observed history footer (.fnote) with clickable blue "查看能力范围" button */}
          {isBot && (
            <div
              data-testid="bot-observed-footer"
              className="flex shrink-0 items-start gap-2 border-t border-border-subtle px-3.5 py-2.5 text-xs leading-relaxed text-muted-foreground"
            >
              <mk-icon name="info" size={14} className="mt-0.5 shrink-0" />
              <span className="min-w-0 flex-1">
                {copy.botObservedFooter(sessions.length)}{" "}
                {onOpenBotScope && (
                  <button
                    type="button"
                    data-testid="bot-view-scope-btn"
                    onClick={onOpenBotScope}
                    className="tg-ink-text inline border-0 bg-transparent p-0 text-xs font-medium hover:underline"
                  >
                    {copy.botViewScopeAction}
                  </button>
                )}
              </span>
            </div>
          )}
        </>
      )}
    </div>
  );
}
