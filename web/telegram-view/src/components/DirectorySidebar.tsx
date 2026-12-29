import { useInfiniteQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { fetchContacts, fetchGroups } from "@/bridge/api";
import { useHostContext } from "@/bridge/host-context";
import { useAvatarOverrides } from "@/hooks/useAvatarOverrides";
import { usePresenceMap, useRegisterPresenceIDs } from "@/hooks/usePresencePolling";
import { formatPeerLabel, formatPresenceText, isPresenceOnline } from "@/lib/format";
import { openOrLookupContactSession } from "@/lib/openContactSession";
import { getCopy } from "@/locales/i18n";
import {
  getContactTelegram,
  getContactUsernames,
  getGroupTelegram,
  getGroupUsernames,
  type Contact,
  type Group,
  type Pagination,
  type Session,
} from "@/types/telegram";
import { MegaphoneIcon, SquarePenIcon } from "./Icons";

type DirectoryFilter = "all" | "contacts" | "groups" | "bots";
type DirectorySectionKey = "online" | "other" | "groups" | "bots";

function getNextDirectoryCursor(pagination?: Pagination): string | undefined {
  if (!pagination) return undefined;
  if (pagination.has_more_after && pagination.after_cursor) return pagination.after_cursor;
  if (pagination.has_more && pagination.next_cursor) return pagination.next_cursor;
  if (pagination.next_cursor) return pagination.next_cursor;
  if (pagination.nextCursor) return pagination.nextCursor;
  return undefined;
}

export function DirectorySidebar({
  sessions,
  canWriteUpstream = true,
  selectedSessionID,
  onOpenSession,
  onNewDirectChat,
}: {
  sessions?: readonly Session[];
  canWriteUpstream?: boolean;
  selectedSessionID?: string;
  onOpenSession: (sessionID: string, messageID?: string) => void;
  onNewDirectChat?: () => void;
}) {
  const { channelID, locale, toast } = useHostContext();
  const { getAvatarOverride, reconnectEpoch } = useAvatarOverrides();
  const copy = getCopy(locale);
  const queryClient = useQueryClient();
  const presenceMap = usePresenceMap();
  const [keyword, setKeyword] = useState("");
  const [filter, setFilter] = useState<DirectoryFilter>("all");
  const [collapsed, setCollapsed] = useState<Record<DirectorySectionKey, boolean>>({
    online: false,
    other: false,
    groups: false,
    bots: false,
  });
  const [openingContactID, setOpeningContactID] = useState<string | null>(null);

  const toggleSection = (key: DirectorySectionKey) => {
    setCollapsed((prev) => ({ ...prev, [key]: !prev[key] }));
  };

  const handleOpenContact = async (peerID: string) => {
    if (openingContactID === peerID) return;
    setOpeningContactID(peerID);
    try {
      const res = await openOrLookupContactSession({
        peerID,
        channelID,
        sessions,
        canWriteUpstream,
        queryClient,
      });
      if (res.status === "read_only") {
        void toast.info(copy.errOpenSessionReadOnly);
        return;
      }
      onOpenSession(res.sessionID);
    } catch (err) {
      const msg = err instanceof Error ? err.message : copy.errOpenSession;
      void toast.error(msg);
    } finally {
      setOpeningContactID(null);
    }
  };

  const contactsQuery = useInfiniteQuery({
    queryKey: ["contacts", channelID, "infinite"],
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) =>
      fetchContacts({ cursor: pageParam, limit: 100 }, signal),
    getNextPageParam: (lastPage) => getNextDirectoryCursor(lastPage.data.pagination),
  });

  const groupsQuery = useInfiniteQuery({
    queryKey: ["groups", channelID, "infinite"],
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) =>
      fetchGroups({ cursor: pageParam, limit: 100 }, signal),
    getNextPageParam: (lastPage) => getNextDirectoryCursor(lastPage.data.pagination),
  });

  const contacts = useMemo(() => {
    const pages = contactsQuery.data?.pages ?? [];
    const seen = new Set<string>();
    const out: Contact[] = [];
    for (const page of pages) {
      for (const c of page.data.items ?? []) {
        if (seen.has(c.id)) continue;
        seen.add(c.id);
        out.push(c);
      }
    }
    return out;
  }, [contactsQuery.data]);

  const groups = useMemo(() => {
    const pages = groupsQuery.data?.pages ?? [];
    const seen = new Set<string>();
    const out: Group[] = [];
    for (const page of pages) {
      for (const g of page.data.items ?? []) {
        if (seen.has(g.id)) continue;
        seen.add(g.id);
        out.push(g);
      }
    }
    return out;
  }, [groupsQuery.data]);

  const humanContactIDs = useMemo(
    () =>
      contacts
        .filter((c) => !getContactTelegram(c)?.isBot && !c.payload?.isBot)
        .map((c) => c.id),
    [contacts],
  );
  useRegisterPresenceIDs("directory-contacts", humanContactIDs);

  const normalizedQuery = keyword.trim().toLowerCase().replace(/^@+/, "");

  const filteredContacts = useMemo(() => {
    if (!normalizedQuery) return contacts;
    return contacts.filter((c) => {
      const usernames = getContactUsernames(c);
      const name = (c.displayName || c.name || "").toLowerCase();
      const phone = (c.phones?.[0] || getContactTelegram(c)?.phone || "")
        .replace(/\s+/g, "")
        .toLowerCase();
      return (
        name.includes(normalizedQuery) ||
        usernames.some((u) => u.toLowerCase().includes(normalizedQuery)) ||
        phone.includes(normalizedQuery)
      );
    });
  }, [contacts, normalizedQuery]);

  const filteredGroups = useMemo(() => {
    if (!normalizedQuery) return groups;
    return groups.filter((g) => {
      const usernames = getGroupUsernames(g);
      const name = (g.displayName || g.name || "").toLowerCase();
      return (
        name.includes(normalizedQuery) ||
        usernames.some((u) => u.toLowerCase().includes(normalizedQuery))
      );
    });
  }, [groups, normalizedQuery]);

  const { onlineContacts, otherContacts, botContacts } = useMemo(() => {
    const online: Contact[] = [];
    const other: Contact[] = [];
    const bots: Contact[] = [];
    for (const c of filteredContacts) {
      const isBot = Boolean(getContactTelegram(c)?.isBot || c.payload?.isBot);
      if (isBot) {
        bots.push(c);
      } else if (isPresenceOnline(presenceMap[c.id])) {
        online.push(c);
      } else {
        other.push(c);
      }
    }
    return { onlineContacts: online, otherContacts: other, botContacts: bots };
  }, [filteredContacts, presenceMap]);

  const showContacts = filter === "all" || filter === "contacts";
  const showGroups = filter === "all" || filter === "groups";
  const showBots = filter === "all" || filter === "bots";

  const renderContactRow = (c: Contact, isBot: boolean) => {
    const usernames = getContactUsernames(c);
    const { title, handle } = formatPeerLabel(c.displayName || c.name, usernames[0], c.id);
    const extraHandles = usernames
      .filter((u) => `@${u}`.toLowerCase() !== title.toLowerCase())
      .map((u) => `@${u}`);
    const handleText = extraHandles.length > 0 ? extraHandles.join(" · ") : handle;
    const presence = presenceMap[c.id];
    const online = !isBot && isPresenceOnline(presence);
    const presenceText = formatPresenceText(presence, locale, isBot);
    const selected = selectedSessionID === c.id;
    const avatarOverride = getAvatarOverride(c.id);
    const effectiveAvatarURL = avatarOverride.url || c.avatarURL || "";
    const avatarKey = `${c.id}:${effectiveAvatarURL}:${avatarOverride.epoch}:${reconnectEpoch}`;

    return (
      <button
        key={c.id}
        type="button"
        data-testid={`directory-contact-${c.id}`}
        aria-current={selected ? "true" : undefined}
        disabled={openingContactID === c.id}
        onClick={() => void handleOpenContact(c.id)}
        className={`flex min-h-[52px] w-full items-center gap-2.5 rounded-control px-2 py-[7px] text-left transition-colors disabled:opacity-60 ${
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
            seed={c.id}
            size={36}
            shape="circle"
            className="shrink-0"
          />
          {online && (
            <span
              data-testid={`directory-online-dot-${c.id}`}
              className="tg-online-dot absolute -bottom-0.5 -right-0.5 size-2.5 rounded-full"
            />
          )}
          {isBot && (
            <span className="tg-av-badge" aria-hidden="true">
              <mk-icon name="bot" size={11} />
            </span>
          )}
        </div>
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <div className="flex items-center gap-1.5">
            <div className="tg-row-ids">
              <span className="tg-row-ids-name truncate text-sm font-medium text-foreground">
                {title}
              </span>
              {handleText && (
                <span className="tg-row-ids-handle truncate text-xs text-muted-foreground">
                  {handleText}
                </span>
              )}
            </div>
          </div>
          {presenceText && (
            <div
              className={`truncate text-xs ${
                online ? "tg-online-text" : "text-muted-foreground"
              }`}
            >
              {presenceText}
            </div>
          )}
        </div>
      </button>
    );
  };

  const renderGroupRow = (g: Group) => {
    const tg = getGroupTelegram(g);
    const usernames = getGroupUsernames(g);
    const { title, handle } = formatPeerLabel(g.displayName || g.name, usernames[0], g.id);
    const chatType = tg?.chatType ?? g.payload?.chatType;
    const isChannel = chatType === "channel";
    const isForum = Boolean(tg?.isForum ?? g.payload?.isForum);
    const memberCount = tg?.memberCount ?? g.payload?.memberCount;
    const subtitle =
      typeof memberCount === "number" && memberCount > 0
        ? isChannel
          ? copy.subscribersCount(memberCount)
          : copy.membersCount(memberCount)
        : copy.chatTypeLabels[chatType ?? "group"] ?? "";
    const selected = selectedSessionID === g.id;
    const avatarOverride = getAvatarOverride(g.id);
    const effectiveAvatarURL = avatarOverride.url || g.avatarURL || "";
    const avatarKey = `${g.id}:${effectiveAvatarURL}:${avatarOverride.epoch}:${reconnectEpoch}`;

    return (
      <button
        key={g.id}
        type="button"
        data-testid={`directory-group-${g.id}`}
        aria-current={selected ? "true" : undefined}
        onClick={() => onOpenSession(g.id)}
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
            seed={g.id}
            size={36}
            shape="circle"
            className="shrink-0"
          />
          {isChannel ? (
            <span className="tg-av-badge" aria-hidden="true">
              <MegaphoneIcon size={11} />
            </span>
          ) : isForum ? (
            <span className="tg-av-badge" aria-hidden="true">
              <mk-icon name="hash" size={11} />
            </span>
          ) : null}
        </div>
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <div className="flex items-center gap-1.5">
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
          </div>
          {subtitle && (
            <div className="tabular truncate text-xs text-muted-foreground">{subtitle}</div>
          )}
        </div>
      </button>
    );
  };

  const renderSectionHeader = ({
    sectionKey,
    label,
    count,
    rightSlot,
  }: {
    sectionKey: DirectorySectionKey;
    label: string;
    count: number;
    rightSlot?: React.ReactNode;
  }) => {
    const isCollapsed = collapsed[sectionKey];
    return (
      <button
        type="button"
        aria-expanded={!isCollapsed}
        onClick={() => toggleSection(sectionKey)}
        className="flex w-full items-center justify-between gap-2 rounded-control border-0 bg-transparent px-2 pb-1 pt-2 text-left text-[11px] font-medium text-muted-foreground transition-colors hover:bg-hover hover:text-foreground"
      >
        <span className="inline-flex min-w-0 items-center gap-1">
          <mk-icon
            name={isCollapsed ? "chevron-right" : "chevron-down"}
            size={12}
            className="shrink-0"
          />
          <span className="truncate">{`${label} (${count})`}</span>
        </span>
        {rightSlot}
      </button>
    );
  };

  const hasVisibleOnline = showContacts && onlineContacts.length > 0;
  const hasVisibleOther = showContacts && otherContacts.length > 0;
  const hasVisibleGroups = showGroups && filteredGroups.length > 0;
  const hasVisibleBots = showBots && botContacts.length > 0;
  const hasAny = hasVisibleOnline || hasVisibleOther || hasVisibleGroups || hasVisibleBots;

  const isLoadingInitial =
    (filter === "groups" && groupsQuery.isPending) ||
    (filter !== "groups" && contactsQuery.isPending && (filter !== "all" || groupsQuery.isPending));

  const humanSectionLabel =
    onlineContacts.length === 0 ? copy.directorySectionContacts : copy.directorySectionOther;

  return (
    <div data-testid="directory-sidebar" className="flex min-h-0 flex-1 flex-col">
      {/* Unified .sbar search input + New Direct Chat [✎] button */}
      <div className="flex shrink-0 items-center gap-1.5 px-2.5 pb-1.5 pt-2.5">
        <label className="flex h-[30px] min-w-0 flex-1 items-center gap-1.5 rounded-control border border-border bg-background px-2 text-muted-foreground focus-within:border-ring">
          <mk-icon name="search" size={14} className="shrink-0" />
          <input
            type="search"
            data-testid="directory-search-input"
            value={keyword}
            onChange={(ev) => setKeyword(ev.target.value)}
            aria-label={copy.directorySearchPlaceholder}
            placeholder={copy.directorySearchPlaceholder}
            className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
          />
          {keyword && (
            <button
              type="button"
              aria-label={copy.clearSearchLabel}
              onClick={() => setKeyword("")}
              className="inline-flex size-5 shrink-0 items-center justify-center rounded text-muted-foreground hover:bg-hover hover:text-foreground"
            >
              <mk-icon name="x" size={12} />
            </button>
          )}
        </label>
        {onNewDirectChat && (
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

      {/* Compact category filter bar: 全部 / 联系人 / 群组 / 机器人 */}
      <div
        role="tablist"
        data-testid="directory-filter-bar"
        aria-label={copy.tabDirectory}
        className="flex shrink-0 items-center gap-1 border-b border-border-subtle px-2.5 pb-2 pt-0.5"
      >
        {(
          [
            { id: "all", label: copy.directoryFilterAll },
            { id: "contacts", label: copy.directoryFilterContacts },
            { id: "groups", label: copy.directoryFilterGroups },
            { id: "bots", label: copy.directoryFilterBots },
          ] as const
        ).map((pill) => {
          const active = filter === pill.id;
          return (
            <button
              key={pill.id}
              type="button"
              role="tab"
              data-testid={`directory-filter-${pill.id}`}
              aria-selected={active}
              onClick={() => setFilter(pill.id)}
              className={`h-6 flex-1 rounded-control px-1.5 text-[11.5px] font-medium transition-colors ${
                active
                  ? "bg-selected text-foreground"
                  : "bg-transparent text-muted-foreground hover:bg-hover hover:text-foreground"
              }`}
            >
              {pill.label}
            </button>
          );
        })}
      </div>

      <div className="flex min-h-0 flex-1 flex-col overflow-y-auto p-1.5">
        {isLoadingInitial ? (
          <div className="py-6 text-center text-xs text-muted-foreground">{copy.loading}</div>
        ) : !hasAny ? (
          <div className="py-8 text-center text-xs text-muted-foreground">{copy.directoryEmpty}</div>
        ) : (
          <>
            {hasVisibleOnline && (
              <section data-testid="directory-section-online" className="flex flex-col">
                {renderSectionHeader({
                  sectionKey: "online",
                  label: copy.directorySectionOnline,
                  count: onlineContacts.length,
                  rightSlot: (
                    <span
                      data-testid="directory-online-count"
                      className="tg-online-text tabular text-[11px] font-medium"
                    >
                      {copy.directoryOnlineCount(onlineContacts.length)}
                    </span>
                  ),
                })}
                {!collapsed.online && onlineContacts.map((c) => renderContactRow(c, false))}
              </section>
            )}

            {hasVisibleOther && (
              <section data-testid="directory-section-other" className="flex flex-col">
                {renderSectionHeader({
                  sectionKey: "other",
                  label: humanSectionLabel,
                  count: otherContacts.length,
                })}
                {!collapsed.other && otherContacts.map((c) => renderContactRow(c, false))}
              </section>
            )}

            {hasVisibleGroups && (
              <section data-testid="directory-section-groups" className="flex flex-col">
                {renderSectionHeader({
                  sectionKey: "groups",
                  label: copy.directorySectionGroups,
                  count: filteredGroups.length,
                })}
                {!collapsed.groups && filteredGroups.map((g) => renderGroupRow(g))}
              </section>
            )}

            {hasVisibleBots && (
              <section data-testid="directory-section-bots" className="flex flex-col">
                {renderSectionHeader({
                  sectionKey: "bots",
                  label: copy.directorySectionBots,
                  count: botContacts.length,
                })}
                {!collapsed.bots && botContacts.map((c) => renderContactRow(c, true))}
              </section>
            )}
          </>
        )}

        {(showContacts || showBots) && contactsQuery.hasNextPage && (
          <div className="px-2 pb-1 pt-2">
            <button
              type="button"
              data-testid="directory-contacts-load-more"
              disabled={contactsQuery.isFetchingNextPage}
              onClick={() => void contactsQuery.fetchNextPage()}
              className="flex h-7 w-full items-center justify-center rounded-control border border-border bg-background text-xs font-medium text-foreground transition-colors hover:bg-hover disabled:opacity-60"
            >
              {contactsQuery.isFetchingNextPage ? copy.directoryLoadingMore : copy.directoryLoadMore}
            </button>
          </div>
        )}

        {showGroups && groupsQuery.hasNextPage && (
          <div className="px-2 pb-2 pt-1.5">
            <button
              type="button"
              data-testid="directory-groups-load-more"
              disabled={groupsQuery.isFetchingNextPage}
              onClick={() => void groupsQuery.fetchNextPage()}
              className="flex h-7 w-full items-center justify-center rounded-control border border-border bg-background text-xs font-medium text-foreground transition-colors hover:bg-hover disabled:opacity-60"
            >
              {groupsQuery.isFetchingNextPage ? copy.directoryLoadingMore : copy.directoryLoadMore}
            </button>
          </div>
        )}
      </div>
    </div>
  );
}
