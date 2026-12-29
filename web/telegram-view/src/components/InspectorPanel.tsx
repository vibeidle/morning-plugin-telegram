import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useState } from "react";
import {
  extractErrorCode,
  fetchBoosts,
  fetchCommonGroups,
  fetchGroupMembers,
  fetchOnlineCount,
  fetchPeerProfile,
  fetchSharedCounts,
  leaveOrJoinSession,
  manageContact,
  openSession,
  setPeerBlock,
  setPeerNotify,
} from "@/bridge/api";
import { useHostContext } from "@/bridge/host-context";
import { useAvatarOverrides } from "@/hooks/useAvatarOverrides";
import type { InspectorLayoutMode } from "@/hooks/useInspectorLayout";
import { usePresenceMap, useRegisterPresenceIDs } from "@/hooks/usePresencePolling";
import {
  formatPeerLabel,
  formatPresenceText,
  isPresenceOnline,
  sessionDisplayName,
} from "@/lib/format";
import { getCopy } from "@/locales/i18n";
import {
  MUTE_FOREVER_UNTIL,
  getChannelTelegram,
  getPeerProfileUsernames,
  getSessionTelegram,
  getSessionUsernames,
  isBotUpstreamWritable,
  isTelegramConnectionOnline,
  isUserUpstreamWritable,
  type AccountType,
  type Channel,
  type GroupMemberFilter,
  type PeerKind,
  type PeerProfile,
  type Session,
  type SharedCountBucket,
} from "@/types/telegram";
import {
  ConfirmActionDialog,
  InviteToGroupDialog,
  PeerReportDialog,
  ShareContactDialog,
} from "./ActionDialogs";
import { ActionMenu, MuteDurationMenu, type ActionMenuEntry } from "./ActionMenu";
import { BanIcon, FlagIcon, LogOutIcon, MinimizeIcon, UserMinusIcon } from "./Icons";
import { SharedMediaPane } from "./SharedMediaPane";

export interface InspectorTarget {
  peerID: string;
  peerKind?: PeerKind;
  sourceSessionID?: string;
  sourceMessageID?: string;
  fallbackTitle?: string;
  fallbackUsername?: string;
  fallbackUsernames?: string[];
  fallbackAvatarURL?: string;
  fallbackMemberCount?: number;
  isCurrentSession?: boolean;
}

type InspectorTabID = "members" | "common" | SharedCountBucket;

const SHARED_BUCKET_ORDER: readonly SharedCountBucket[] = [
  "media",
  "files",
  "links",
  "voice",
  "polls",
  "gifs",
  "music",
];

function isSharedBucket(tab: InspectorTabID | null): tab is SharedCountBucket {
  return tab !== null && tab !== "members" && tab !== "common";
}

function resolvePeerKindFromChatType(chatType?: string): PeerKind {
  switch (chatType) {
    case "bot":
      return "bot";
    case "group":
      return "group";
    case "supergroup":
      return "supergroup";
    case "channel":
      return "channel";
    default:
      return "user";
  }
}

export function buildRootInspectorTarget(session: Session): InspectorTarget {
  const sessTg = getSessionTelegram(session);
  const usernames = getSessionUsernames(session);
  return {
    peerID: session.id,
    peerKind: resolvePeerKindFromChatType(sessTg?.chatType),
    fallbackTitle: sessionDisplayName(session),
    fallbackUsername: usernames[0],
    fallbackUsernames: usernames,
    fallbackAvatarURL: session.avatarURL,
    fallbackMemberCount: sessTg?.memberCount,
    isCurrentSession: true,
  };
}

export type InspectorViewMode = "info" | "account";

const BOT_COMMANDS_COLLAPSE_LIMIT = 8;
const NARROW_VISIBLE_TAB_LIMIT = 4;

function BotCommandsList({
  commands,
  locale,
  testId = "bot-commands-list",
}: {
  commands: readonly { command: string; description: string }[];
  locale: "zh-Hans" | "en";
  testId?: string;
}) {
  const copy = getCopy(locale);
  const [showAll, setShowAll] = useState(false);

  useEffect(() => {
    setShowAll(false);
  }, [commands.length]);

  const hasOverflow = commands.length > BOT_COMMANDS_COLLAPSE_LIMIT;
  const visible =
    hasOverflow && !showAll ? commands.slice(0, BOT_COMMANDS_COLLAPSE_LIMIT) : commands;

  return (
    <div data-testid={testId} className="flex flex-col gap-0.5">
      {visible.map((cmd) => (
        <div
          key={cmd.command}
          className="-mx-1.5 flex items-baseline gap-2.5 rounded-control px-1.5 py-1 transition-colors hover:bg-hover"
        >
          <code className="min-w-[78px] shrink-0 font-mono text-xs font-medium text-foreground">
            /{cmd.command}
          </code>
          <span className="min-w-0 flex-1 text-xs leading-snug text-muted-foreground">
            {cmd.description}
          </span>
        </div>
      ))}
      {hasOverflow && (
        <button
          type="button"
          data-testid="bot-commands-toggle-btn"
          onClick={() => setShowAll((v) => !v)}
          className="tg-ink-text mt-1 self-start border-0 bg-transparent p-0 text-xs font-medium hover:underline"
        >
          {showAll
            ? copy.inspectorBotCommandsCollapse
            : copy.inspectorBotCommandsShowAll(commands.length)}
        </button>
      )}
    </div>
  );
}

export function InspectorPanel({
  open,
  viewMode = "info",
  layoutMode,
  floatBottomClearance = false,
  expanded: controlledExpanded,
  onExpandedChange,
  channel,
  accountType,
  session,
  sessions,
  subsessionID,
  fromBackup = false,
  readOnly = false,
  liveTranscripts,
  stack,
  onPushTarget,
  onPopTarget,
  onClose,
  onSearchInChat,
  onOpenSession,
  onJumpToMessage,
  onOpenLightbox,
}: {
  open: boolean;
  viewMode?: InspectorViewMode;
  layoutMode: InspectorLayoutMode;
  floatBottomClearance?: boolean;
  expanded?: boolean;
  onExpandedChange?: (next: boolean) => void;
  channel?: Channel;
  accountType?: AccountType;
  session?: Session;
  sessions?: readonly Session[];
  subsessionID?: string;
  fromBackup?: boolean;
  readOnly?: boolean;
  liveTranscripts?: Readonly<Record<string, string>>;
  stack: readonly InspectorTarget[];
  onPushTarget: (target: InspectorTarget) => void;
  onPopTarget: () => void;
  onClose: () => void;
  onSearchInChat?: () => void;
  onOpenSession?: (sessionID: string, messageID?: string) => void;
  onJumpToMessage?: (messageID: string) => void;
  onOpenLightbox?: (items: MkLightboxItem[], startIndex: number) => void;
}) {
  const { channelID, locale, copyText: bridgeCopyText, toast } = useHostContext();
  const { notifyAvatarResolved, reconnectEpoch } = useAvatarOverrides();
  const copy = getCopy(locale);
  const queryClient = useQueryClient();
  const presenceMap = usePresenceMap();

  const isAccountScope = viewMode === "account";
  const currentTarget: InspectorTarget | undefined =
    stack.length > 0 ? stack[stack.length - 1] : session ? buildRootInspectorTarget(session) : undefined;
  const targetPeerID = isAccountScope ? (channel?.selfID || channel?.accountID || channel?.id || "") : (currentTarget?.peerID ?? "");
  const canGoBack = !isAccountScope && stack.length > 1;

  const [memberFilter, setMemberFilter] = useState<Exclude<GroupMemberFilter, "search">>("recent");
  const [memberSearch, setMemberSearch] = useState("");
  const [selectedTab, setSelectedTab] = useState<InspectorTabID | null>(null);
  const [uncontrolledExpanded, setUncontrolledExpanded] = useState(false);
  const expanded = controlledExpanded !== undefined ? controlledExpanded : uncontrolledExpanded;
  const setExpanded = (next: boolean | ((prev: boolean) => boolean)) => {
    const resolved = typeof next === "function" ? next(expanded) : next;
    if (onExpandedChange) onExpandedChange(resolved);
    else setUncontrolledExpanded(resolved);
  };
  const [openError, setOpenError] = useState<string | null>(null);
  const [muteMenuOpen, setMuteMenuOpen] = useState(false);
  const [moreMenuOpen, setMoreMenuOpen] = useState(false);
  const [moreTabsOpen, setMoreTabsOpen] = useState(false);
  const [confirmKind, setConfirmKind] = useState<
    null | "delete-contact" | "block-user" | "stop-bot" | "leave-group" | "leave-channel"
  >(null);
  const [confirmError, setConfirmError] = useState<string | null>(null);
  const [inviteDialogMode, setInviteDialogMode] = useState<
    null | "invite-members" | "add-peer-to-groups"
  >(null);
  const [shareContactOpen, setShareContactOpen] = useState(false);
  const [reportPeerOpen, setReportPeerOpen] = useState(false);

  useEffect(() => {
    setMemberFilter("recent");
    setMemberSearch("");
    setSelectedTab(null);
    if (onExpandedChange) onExpandedChange(false);
    else setUncontrolledExpanded(false);
    setOpenError(null);
    setMuteMenuOpen(false);
    setMoreMenuOpen(false);
    setMoreTabsOpen(false);
    setConfirmKind(null);
    setConfirmError(null);
    setInviteDialogMode(null);
    setShareContactOpen(false);
    setReportPeerOpen(false);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [targetPeerID, isAccountScope]);

  useEffect(() => {
    if (!open) {
      if (onExpandedChange) onExpandedChange(false);
      else setUncontrolledExpanded(false);
      setMoreTabsOpen(false);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open]);

  // Collapse L3 expanded browse mode on Escape when no modal dialog or menu is open.
  useEffect(() => {
    if (!open || !expanded) return;
    if (
      confirmKind ||
      inviteDialogMode ||
      shareContactOpen ||
      reportPeerOpen ||
      muteMenuOpen ||
      moreMenuOpen ||
      moreTabsOpen
    ) {
      return;
    }
    const onKeyDown = (ev: KeyboardEvent) => {
      if (ev.key === "Escape") {
        ev.preventDefault();
        if (onExpandedChange) onExpandedChange(false);
        else setUncontrolledExpanded(false);
      }
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [
    open,
    expanded,
    confirmKind,
    inviteDialogMode,
    shareContactOpen,
    reportPeerOpen,
    muteMenuOpen,
    moreMenuOpen,
    moreTabsOpen,
    onExpandedChange,
  ]);

  const chTg = getChannelTelegram(channel);
  const sessTg = getSessionTelegram(session);
  const isConfirmedUser = accountType === "user";
  const isBotAccount = accountType === "bot" || chTg?.accountType === "bot";
  const isCurrentSession = Boolean(currentTarget?.isCurrentSession && session && targetPeerID === session.id);
  const upstreamOnline = isTelegramConnectionOnline(channel);
  const canUserWrite = isUserUpstreamWritable({
    accountType,
    channel,
    fromBackup,
    canWrite: !readOnly,
  });
  const canBotWrite = isBotUpstreamWritable({
    accountType,
    channel,
    fromBackup,
    canWrite: !readOnly,
  });

  useEffect(() => {
    if (!canUserWrite) {
      setMuteMenuOpen(false);
    }
    if (!canUserWrite && !canBotWrite) {
      setMoreMenuOpen(false);
    }
  }, [canUserWrite, canBotWrite]);

  // 1. Peer Profile query
  const profileQuery = useQuery({
    queryKey: ["peer-profile", channelID, targetPeerID],
    enabled: open && !isAccountScope && Boolean(targetPeerID) && !fromBackup,
    staleTime: 60_000,
    retry: false,
    queryFn: () =>
      fetchPeerProfile({
        peerID: targetPeerID,
        ...(currentTarget?.sourceSessionID ? { sourceSessionID: currentTarget.sourceSessionID } : {}),
        ...(currentTarget?.sourceMessageID ? { sourceMessageID: currentTarget.sourceMessageID } : {}),
      }),
  });

  const profile = !isAccountScope && profileQuery.data && profileQuery.data.peerID ? profileQuery.data : undefined;

  useEffect(() => {
    if (profile?.peerID && profileQuery.dataUpdatedAt > 0) {
      notifyAvatarResolved(profile.peerID, profile.avatarURL);
    }
  }, [profile?.peerID, profile?.avatarURL, profileQuery.dataUpdatedAt, notifyAvatarResolved]);

  const peerKind: PeerKind = ((): PeerKind => {
    if (isAccountScope) return "bot";
    const raw = profile?.peerKind || currentTarget?.peerKind;
    if (raw === "bot") return "bot";
    if (raw === "group") return "group";
    if (raw === "supergroup") return "supergroup";
    if (raw === "channel") return "channel";
    if (raw === "user") return "user";
    return isCurrentSession ? resolvePeerKindFromChatType(sessTg?.chatType) : "user";
  })();

  const isPerson = peerKind === "user" || peerKind === "bot";
  const isGroup = peerKind === "group" || peerKind === "supergroup";
  const isSupergroup = peerKind === "supergroup";
  const isSupergroupOrChannel = peerKind === "supergroup" || peerKind === "channel";
  const isGroupOrChannel = isGroup || peerKind === "channel";
  const hasExistingDM = Boolean(
    profile?.hasDirectSession || sessions?.some((s) => s.id === targetPeerID),
  );
  const effectiveSubsessionID = isCurrentSession ? subsessionID : undefined;

  // 2. Online count query (supergroups only in confirmed User mode; basic groups do not support messages.getOnlines)
  const onlineCountQuery = useQuery({
    queryKey: ["online-count", channelID, targetPeerID],
    enabled: open && !isAccountScope && Boolean(targetPeerID) && isConfirmedUser && !fromBackup && isSupergroup,
    staleTime: 60_000,
    retry: false,
    queryFn: () => fetchOnlineCount(targetPeerID),
  });

  // 3. Boosts query (supergroups / channels in confirmed User mode)
  const boostsQuery = useQuery({
    queryKey: ["peer-boosts", channelID, targetPeerID],
    enabled: open && !isAccountScope && Boolean(targetPeerID) && isConfirmedUser && !fromBackup && isSupergroupOrChannel,
    staleTime: 60_000,
    retry: false,
    queryFn: () => fetchBoosts(targetPeerID),
  });

  // 3b. Shared content counts (PR #3: dynamic non-empty 8-tab bar, scoped to Forum topic when applicable)
  const sharedCountsQuery = useQuery({
    queryKey: ["shared-counts", channelID, targetPeerID, effectiveSubsessionID ?? ""],
    enabled:
      open &&
      !isAccountScope &&
      Boolean(targetPeerID) &&
      !fromBackup &&
      (isCurrentSession || isGroupOrChannel || hasExistingDM),
    staleTime: 60_000,
    retry: false,
    queryFn: () =>
      fetchSharedCounts({
        sessionID: targetPeerID,
        ...(effectiveSubsessionID ? { subsessionID: effectiveSubsessionID } : {}),
      }),
  });

  // 3c. Common Groups query for eligible User profiles (evaluated before building dynamic non-empty tabs, M7)
  const canQueryCommonGroups =
    open &&
    !isAccountScope &&
    Boolean(targetPeerID) &&
    !fromBackup &&
    peerKind === "user" &&
    isConfirmedUser &&
    !profile?.isSelf &&
    !profile?.isDeleted;

  const commonGroupsQuery = useInfiniteQuery({
    queryKey: ["common-groups", channelID, targetPeerID],
    enabled: canQueryCommonGroups,
    initialPageParam: undefined as number | undefined,
    retry: false,
    queryFn: ({ pageParam }) =>
      fetchCommonGroups({
        userID: targetPeerID,
        ...(currentTarget?.sourceSessionID ? { sourceSessionID: currentTarget.sourceSessionID } : {}),
        ...(currentTarget?.sourceMessageID ? { sourceMessageID: currentTarget.sourceMessageID } : {}),
        ...(typeof pageParam === "number" && pageParam > 0 ? { maxID: pageParam } : {}),
        limit: 50,
      }),
    getNextPageParam: (lastPage) =>
      lastPage.hasMore && typeof lastPage.nextMaxID === "number" && lastPage.nextMaxID > 0
        ? lastPage.nextMaxID
        : undefined,
  });

  const commonGroups = useMemo(() => {
    const pages = commonGroupsQuery.data?.pages ?? [];
    const seen = new Set<string>();
    const out = [];
    for (const page of pages) {
      for (const g of page.groups ?? []) {
        if (!g.sessionID || seen.has(g.sessionID)) continue;
        seen.add(g.sessionID);
        out.push(g);
      }
    }
    return out;
  }, [commonGroupsQuery.data]);

  // Dynamic non-empty 8-tab list in SPEC order:
  // Members (or non-empty Common Groups), Media, Files, Links, Voice, Polls, GIFs, Music
  const availableTabs = useMemo<
    Array<{ id: InspectorTabID; label: string; count?: number; inexact?: boolean }>
  >(() => {
    if (isAccountScope) return [];
    const out: Array<{ id: InspectorTabID; label: string; count?: number; inexact?: boolean }> = [];
    if (isGroupOrChannel) {
      const canShowMembers = isBotAccount || profile?.canViewMembers !== false;
      if (canShowMembers) {
        const count =
          profile?.memberCount ??
          currentTarget?.fallbackMemberCount ??
          (isCurrentSession ? sessTg?.memberCount : undefined);
        out.push({
          id: "members",
          label: copy.inspectorTabMembers,
          count: typeof count === "number" && count > 0 ? count : undefined,
        });
      }
    } else if (canQueryCommonGroups) {
      const profileCommonCount =
        typeof profile?.commonChatsCount === "number" && profile.commonChatsCount > 0
          ? profile.commonChatsCount
          : 0;
      const effectiveCommonCount = Math.max(profileCommonCount, commonGroups.length);
      if (effectiveCommonCount > 0) {
        out.push({
          id: "common",
          label: copy.inspectorTabCommonGroups,
          count: effectiveCommonCount,
        });
      }
    }

    const bucketLabels: Record<SharedCountBucket, string> = {
      media: copy.inspectorTabMedia,
      files: copy.inspectorTabFiles,
      links: copy.inspectorTabLinks,
      voice: copy.inspectorTabVoice,
      polls: copy.inspectorTabPolls,
      gifs: copy.inspectorTabGifs,
      music: copy.inspectorTabMusic,
    };
    const counts = sharedCountsQuery.data?.counts ?? {};
    for (const bucket of SHARED_BUCKET_ORDER) {
      const entry = counts[bucket];
      if (entry && entry.count > 0) {
        out.push({
          id: bucket,
          label: bucketLabels[bucket],
          count: entry.count,
          ...(entry.inexact ? { inexact: true } : {}),
        });
      }
    }
    return out;
  }, [
    isAccountScope,
    isGroupOrChannel,
    isBotAccount,
    profile?.canViewMembers,
    profile?.memberCount,
    profile?.commonChatsCount,
    currentTarget?.fallbackMemberCount,
    isCurrentSession,
    sessTg?.memberCount,
    canQueryCommonGroups,
    commonGroups.length,
    sharedCountsQuery.data?.counts,
    copy.inspectorTabMembers,
    copy.inspectorTabCommonGroups,
    copy.inspectorTabMedia,
    copy.inspectorTabFiles,
    copy.inspectorTabLinks,
    copy.inspectorTabVoice,
    copy.inspectorTabPolls,
    copy.inspectorTabGifs,
    copy.inspectorTabMusic,
  ]);

  const activeTab: InspectorTabID | null =
    selectedTab && availableTabs.some((t) => t.id === selectedTab)
      ? selectedTab
      : availableTabs[0]?.id ?? null;

  // 4. Group Members query (infinite pagination + filter chips + inline search)
  const trimmedSearch = memberSearch.trim();
  const queryBaseFilter: Exclude<GroupMemberFilter, "search"> =
    isBotAccount && memberFilter === "recent" ? "admins" : memberFilter;
  const effectiveMemberFilter: GroupMemberFilter = trimmedSearch ? "search" : queryBaseFilter;

  const membersQuery = useInfiniteQuery({
    queryKey: ["group-members", channelID, targetPeerID, effectiveMemberFilter, trimmedSearch],
    enabled: open && Boolean(targetPeerID) && !fromBackup && activeTab === "members",
    initialPageParam: 0,
    retry: false,
    queryFn: ({ pageParam }) =>
      fetchGroupMembers({
        sessionID: targetPeerID,
        filter: effectiveMemberFilter,
        ...(trimmedSearch ? { query: trimmedSearch } : {}),
        offset: pageParam,
        limit: 50,
      }),
    getNextPageParam: (lastPage) =>
      lastPage.hasMore && typeof lastPage.nextOffset === "number" ? lastPage.nextOffset : undefined,
  });

  const members = useMemo(() => {
    const pages = membersQuery.data?.pages ?? [];
    const seen = new Set<string>();
    const out = [];
    for (const page of pages) {
      for (const m of page.members ?? []) {
        if (!m.userID || seen.has(m.userID)) continue;
        seen.add(m.userID);
        out.push(m);
      }
    }
    return out;
  }, [membersQuery.data]);

  const membersHidden = Boolean(membersQuery.data?.pages.some((p) => p.hidden));
  const membersScope = membersQuery.data?.pages[0]?.scope;
  const isAdminsOnlyScope = isBotAccount || membersScope === "admins_only";
  const displayedMembers = useMemo(() => {
    if (!isAdminsOnlyScope) return members;
    if (trimmedSearch) {
      const q = trimmedSearch.toLowerCase().replace(/^@+/, "");
      return members.filter(
        (m) =>
          m.name.toLowerCase().includes(q) ||
          (m.username?.toLowerCase().includes(q) ?? false) ||
          (m.usernames?.some((u) => u.toLowerCase().includes(q)) ?? false) ||
          m.userID.includes(q),
      );
    }
    if (memberFilter === "bots") {
      return members.filter((m) => Boolean(m.isBot));
    }
    return members;
  }, [isAdminsOnlyScope, members, trimmedSearch, memberFilter]);

  // Register visible Inspector peer & member IDs for presence polling (User mode only)
  const trackedPresenceIDs = useMemo(() => {
    if (!open || !isConfirmedUser || fromBackup) return [];
    const ids: string[] = [];
    if (isPerson && targetPeerID && /^\d+$/.test(targetPeerID)) {
      ids.push(targetPeerID);
    }
    if (activeTab === "members") {
      for (const m of members) {
        if (!m.isBot && m.userID) ids.push(m.userID);
      }
    }
    return ids;
  }, [open, isConfirmedUser, fromBackup, isPerson, targetPeerID, activeTab, members]);
  useRegisterPresenceIDs("inspector", trackedPresenceIDs);

  // 6. Open DM mutation (session.open) for drilled-in user profiles
  const openSessionMutation = useMutation({
    mutationFn: () =>
      openSession({
        peerID: targetPeerID,
        ...(currentTarget?.sourceSessionID ? { sourceSessionID: currentTarget.sourceSessionID } : {}),
        ...(currentTarget?.sourceMessageID ? { sourceMessageID: currentTarget.sourceMessageID } : {}),
      }),
    onSuccess: (opened: Session) => {
      setOpenError(null);
      const nextID = opened?.id || targetPeerID;
      if (opened?.id) {
        queryClient.setQueryData(["session-detail", channelID, opened.id], {
          data: opened,
          fromBackup: false,
          seq: Date.now(),
        });
      }
      void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
      onOpenSession?.(nextID);
    },
    onError: (err) => {
      const code = extractErrorCode(err);
      if (code === "telegram.peer_hash_unavailable") {
        setOpenError(copy.errPeerHashUnavailable);
      } else {
        setOpenError(copy.errOpenSession);
      }
    },
  });

  // 7. PR #2b Write Action mutations (strictly User online mode)
  const muteMutation = useMutation({
    mutationFn: (choice: { muted: boolean; muteUntil?: number; label: string }) =>
      setPeerNotify({
        sessionID: targetPeerID,
        muted: choice.muted,
        ...(choice.muted && typeof choice.muteUntil === "number"
          ? { muteUntil: choice.muteUntil }
          : {}),
      }),
    onSuccess: (res, vars) => {
      const nextMuted = res.muted ?? vars.muted;
      const nextMuteUntil = nextMuted
        ? (res.muteUntil ?? vars.muteUntil ?? MUTE_FOREVER_UNTIL)
        : 0;
      queryClient.setQueryData<PeerProfile>(["peer-profile", channelID, targetPeerID], (old) =>
        old ? { ...old, muted: nextMuted, muteUntil: nextMuteUntil } : old,
      );
      void queryClient.invalidateQueries({ queryKey: ["peer-profile", channelID, targetPeerID] });
      void queryClient.invalidateQueries({ queryKey: ["session-detail", channelID, targetPeerID] });
      void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
      void toast.success(
        vars.muted ? copy.muteToastSuccess(vars.label) : copy.unmuteToastSuccess,
      );
    },
    onError: () => {
      void toast.error(copy.errActionFailed);
    },
  });

  const contactMutation = useMutation({
    mutationFn: (args: { action: "add" | "delete"; firstName?: string; phone?: string }) =>
      manageContact({
        action: args.action,
        userID: targetPeerID,
        ...(currentTarget?.sourceSessionID ? { sourceSessionID: currentTarget.sourceSessionID } : {}),
        ...(currentTarget?.sourceMessageID ? { sourceMessageID: currentTarget.sourceMessageID } : {}),
        ...(args.firstName ? { firstName: args.firstName } : {}),
        ...(args.phone ? { phone: args.phone } : {}),
      }),
    onSuccess: (_res, vars) => {
      setConfirmKind(null);
      setConfirmError(null);
      void queryClient.invalidateQueries({ queryKey: ["peer-profile", channelID, targetPeerID] });
      void queryClient.invalidateQueries({ queryKey: ["contact-detail", channelID, targetPeerID] });
      void queryClient.invalidateQueries({ queryKey: ["contacts", channelID] });
      void toast.success(
        vars.action === "add"
          ? copy.contactAddedToast(vars.firstName || targetPeerID)
          : copy.contactDeletedToast,
      );
    },
    onError: () => {
      setConfirmError(copy.errActionFailed);
      void toast.error(copy.errActionFailed);
    },
  });

  const blockMutation = useMutation({
    mutationFn: (args: { blocked: boolean; restartBot?: boolean }) =>
      setPeerBlock({
        peerID: targetPeerID,
        ...(currentTarget?.sourceSessionID ? { sourceSessionID: currentTarget.sourceSessionID } : {}),
        ...(currentTarget?.sourceMessageID ? { sourceMessageID: currentTarget.sourceMessageID } : {}),
        blocked: args.blocked,
        ...(args.restartBot !== undefined ? { restartBot: args.restartBot } : {}),
      }),
    onSuccess: (_res, vars) => {
      setConfirmKind(null);
      setConfirmError(null);
      queryClient.setQueryData<PeerProfile>(["peer-profile", channelID, targetPeerID], (old) =>
        old ? { ...old, isBlocked: vars.blocked } : old,
      );
      void queryClient.invalidateQueries({ queryKey: ["peer-profile", channelID, targetPeerID] });
      void queryClient.invalidateQueries({ queryKey: ["contact-detail", channelID, targetPeerID] });
      void queryClient.invalidateQueries({ queryKey: ["session-detail", channelID, targetPeerID] });
      void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
      if (vars.restartBot) {
        void toast.success(copy.botRestartedToast);
      } else if (vars.blocked) {
        void toast.success(peerKind === "bot" ? copy.botStoppedToast : copy.userBlockedToast);
      } else {
        void toast.success(copy.userUnblockedToast);
      }
    },
    onError: () => {
      setConfirmError(copy.errActionFailed);
      void toast.error(copy.errActionFailed);
    },
  });

  const leaveMutation = useMutation({
    mutationFn: () => leaveOrJoinSession({ sessionID: targetPeerID, action: "leave" }),
    onSuccess: () => {
      setConfirmKind(null);
      setConfirmError(null);
      void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
      void queryClient.invalidateQueries({ queryKey: ["session-detail", channelID, targetPeerID] });
      void queryClient.invalidateQueries({ queryKey: ["peer-profile", channelID, targetPeerID] });
      void toast.success(peerKind === "channel" ? copy.leftChannelToast : copy.leftGroupToast);
    },
    onError: () => {
      setConfirmError(copy.errActionFailed);
      void toast.error(copy.errActionFailed);
    },
  });

  if (!open || (!isAccountScope && !currentTarget)) return null;

  // Derived display fields
  const allUsernames = (() => {
    if (isAccountScope) {
      return chTg?.username ? [chTg.username.replace(/^@+/, "")] : [];
    }
    const seen = new Set<string>();
    const out: string[] = [];
    const push = (raw?: string) => {
      const clean = raw?.trim().replace(/^@+/, "");
      if (!clean) return;
      const key = clean.toLowerCase();
      if (seen.has(key)) return;
      seen.add(key);
      out.push(clean);
    };
    for (const u of getPeerProfileUsernames(profile)) push(u);
    if (isCurrentSession && session) {
      for (const u of getSessionUsernames(session)) push(u);
    }
    push(currentTarget?.fallbackUsername);
    for (const u of currentTarget?.fallbackUsernames ?? []) push(u);
    return out;
  })();

  const primaryUsername = allUsernames[0];
  const extraUsernames = allUsernames.slice(1);
  const { title: displayName, handle: displayHandle } = isAccountScope
    ? formatPeerLabel(
        channel?.displayName || channel?.name || (primaryUsername ? `@${primaryUsername}` : "Bot"),
        primaryUsername,
        targetPeerID || "bot",
      )
    : formatPeerLabel(
        profile?.title ||
          currentTarget?.fallbackTitle ||
          (isCurrentSession && session ? sessionDisplayName(session) : ""),
        primaryUsername,
        targetPeerID,
      );
  const avatarURL = isAccountScope
    ? channel?.avatarURL || ""
    : profile?.avatarURL ||
      currentTarget?.fallbackAvatarURL ||
      (isCurrentSession ? session?.avatarURL : undefined) ||
      "";

  const membersQueryTotalCount = membersQuery.data?.pages[0]?.totalCount;
  const memberCount =
    profile?.memberCount ??
    (typeof membersQueryTotalCount === "number" && membersQueryTotalCount > 0
      ? membersQueryTotalCount
      : undefined) ??
    currentTarget?.fallbackMemberCount ??
    (isCurrentSession ? sessTg?.memberCount : undefined);
  const onlineCount =
    typeof onlineCountQuery.data?.onlineCount === "number"
      ? onlineCountQuery.data.onlineCount
      : typeof profile?.onlineCount === "number"
        ? profile.onlineCount
        : isCurrentSession && typeof sessTg?.onlineCount === "number"
          ? sessTg.onlineCount
          : undefined;

  const livePresence =
    isConfirmedUser && isPerson ? (presenceMap[targetPeerID] ?? profile?.presence) : profile?.presence;
  const personOnline = !isAccountScope && isConfirmedUser && peerKind === "user" && isPresenceOnline(livePresence);
  const presenceLabel = isPerson ? formatPresenceText(livePresence, locale, peerKind === "bot") : "";

  const muted = profile ? profile.muted : Boolean(isCurrentSession && sessTg?.muted);
  const muteUntil = profile?.muteUntil ?? (isCurrentSession ? sessTg?.muteUntil : undefined);
  const membership = profile?.membership ?? (isCurrentSession ? sessTg?.membership : undefined);
  const isBlocked = Boolean(profile?.isBlocked);
  const isDeleted = Boolean(profile?.isDeleted);
  const isSelf = Boolean(profile?.isSelf);
  const isContact = Boolean(profile?.isContact);
  const bio = profile?.bio?.trim() || "";
  const phone = isConfirmedUser ? profile?.phone?.trim() || "" : "";
  const inviteLink = profile?.inviteLink?.trim() || (isCurrentSession ? sessTg?.inviteLink?.trim() || "" : "");
  const linkedDiscussionID =
    profile?.linkedDiscussionSessionID || (isCurrentSession ? sessTg?.linkedDiscussionSessionID : undefined);
  const linkedDiscussionTitle =
    profile?.linkedDiscussionTitle ||
    (linkedDiscussionID ? sessions?.find((s) => s.id === linkedDiscussionID)?.name : undefined) ||
    linkedDiscussionID;
  const linkedDiscussionHandle = profile?.linkedDiscussionUsername
    ? `@${profile.linkedDiscussionUsername.replace(/^@+/, "")}`
    : "";

  const boostsData = boostsQuery.data;
  const hasBoostsCard =
    !isAccountScope &&
    isConfirmedUser &&
    isSupergroupOrChannel &&
    boostsData !== undefined &&
    typeof boostsData.level === "number" &&
    (boostsData.level > 0 || boostsData.boosts > 0 || boostsData.nextLevelBoosts > 0);
  const boostPercent = hasBoostsCard
    ? boostsData.nextLevelBoosts > 0
      ? Math.min(100, Math.max(0, Math.round((boostsData.boosts / boostsData.nextLevelBoosts) * 100)))
      : boostsData.boosts > 0
        ? 100
        : 0
    : 0;

  const panelTitle = isAccountScope
    ? copy.botAccountScopeTitle
    : peerKind === "bot"
      ? copy.inspectorTitleBot
      : peerKind === "user"
        ? copy.inspectorTitleUser
        : peerKind === "channel"
          ? copy.inspectorTitleChannel
          : copy.inspectorTitleGroup;

  const handleCopy = (value: string) => {
    if (!value) return;
    void bridgeCopyText(value).then(
      () => toast.success(copy.copiedToast),
      () => {},
    );
  };

  const canSendMessageAction =
    !isAccountScope &&
    isPerson &&
    !isCurrentSession &&
    !isSelf &&
    !isDeleted &&
    isConfirmedUser &&
    /^\d+$/.test(targetPeerID) &&
    Boolean(onOpenSession) &&
    (hasExistingDM || !readOnly);

  const handleSendMessageClick = () => {
    if (openSessionMutation.isPending) return;
    setOpenError(null);
    if (hasExistingDM) {
      onOpenSession?.(targetPeerID);
      return;
    }
    openSessionMutation.mutate();
  };

  // Five-entity action bar & overflow menu (User full parity; Bot strictly Leave Group/Supergroup/Channel only)
  const publicLink = primaryUsername ? `https://t.me/${primaryUsername}` : "";
  const canShowMuteAction = !isAccountScope && canUserWrite && !isSelf && !isDeleted;
  const canShowSearchAction = !isAccountScope && isCurrentSession && !isDeleted && Boolean(onSearchInChat);

  const moreMenuItems: ActionMenuEntry[] = (() => {
    if (isAccountScope || isSelf) return [];
    if (!canUserWrite) {
      // Bot mode: strictly allow Leave Group / Supergroup / Channel when online & joined (NEVER on private DMs)
      if (!canBotWrite || membership === "left" || membership === "preview") return [];
      if (peerKind === "group" || peerKind === "supergroup") {
        return [
          {
            id: "leave-group",
            testId: "inspector-action-leave",
            label: copy.actionLeaveGroup,
            icon: <LogOutIcon size={14} />,
            danger: true,
            onSelect: () => {
              setConfirmError(null);
              setConfirmKind("leave-group");
            },
          },
        ];
      }
      if (peerKind === "channel") {
        return [
          {
            id: "leave-channel",
            testId: "inspector-action-leave",
            label: copy.actionLeaveChannel,
            icon: <LogOutIcon size={14} />,
            danger: true,
            onSelect: () => {
              setConfirmError(null);
              setConfirmKind("leave-channel");
            },
          },
        ];
      }
      return [];
    }
    const items: ActionMenuEntry[] = [];
    const pushSep = (id: string) => {
      if (items.length > 0 && items[items.length - 1].kind !== "separator") {
        items.push({ kind: "separator", id });
      }
    };

    if (peerKind === "user") {
      if (!isDeleted) {
        items.push({
          id: "add-to-group",
          testId: "inspector-action-add-to-group",
          label: copy.actionAddToGroup,
          icon: <mk-icon name="user-plus" size={14} />,
          onSelect: () => setInviteDialogMode("add-peer-to-groups"),
        });
        if (phone) {
          items.push({
            id: "share-contact",
            testId: "inspector-action-share-contact",
            label: copy.actionShareContact,
            icon: <mk-icon name="share-2" size={14} />,
            onSelect: () => setShareContactOpen(true),
          });
        }
        if (publicLink) {
          items.push({
            id: "copy-link",
            testId: "inspector-action-copy-link",
            label: copy.actionCopyLink,
            icon: <mk-icon name="link-2" size={14} />,
            onSelect: () => handleCopy(publicLink),
          });
        }
      }

      if (isContact) {
        pushSep("sep-contact");
        items.push({
          id: "delete-contact",
          testId: "inspector-action-delete-contact",
          label: copy.actionDeleteContact,
          icon: <UserMinusIcon size={14} />,
          onSelect: () => {
            setConfirmError(null);
            setConfirmKind("delete-contact");
          },
        });
      } else if (!isDeleted) {
        pushSep("sep-contact");
        items.push({
          id: "add-contact",
          testId: "inspector-action-add-contact",
          label: copy.actionAddContact,
          icon: <mk-icon name="user-plus" size={14} />,
          onSelect: () =>
            contactMutation.mutate({
              action: "add",
              firstName: displayName,
              ...(phone ? { phone } : {}),
            }),
        });
      }

      pushSep("sep-danger");
      if (isBlocked) {
        items.push({
          id: "unblock-user",
          testId: "inspector-action-unblock",
          label: copy.actionUnblockUser,
          icon: <mk-icon name="rotate-ccw" size={14} />,
          onSelect: () => blockMutation.mutate({ blocked: false }),
        });
      } else {
        items.push({
          id: "block-user",
          testId: "inspector-action-block",
          label: copy.actionBlockUser,
          icon: <BanIcon size={14} />,
          danger: true,
          onSelect: () => {
            setConfirmError(null);
            setConfirmKind("block-user");
          },
        });
      }
      items.push({
        id: "report-user",
        testId: "inspector-action-report",
        label: copy.actionReportUser,
        icon: <FlagIcon size={14} />,
        danger: true,
        onSelect: () => setReportPeerOpen(true),
      });
    } else if (peerKind === "bot") {
      if (publicLink) {
        items.push({
          id: "copy-link",
          testId: "inspector-action-copy-link",
          label: copy.actionCopyLink,
          icon: <mk-icon name="link-2" size={14} />,
          onSelect: () => handleCopy(publicLink),
        });
      }
      if (profile?.botInfo?.canJoinGroups) {
        items.push({
          id: "add-to-group",
          testId: "inspector-action-add-to-group",
          label: copy.actionAddToGroup,
          icon: <mk-icon name="user-plus" size={14} />,
          onSelect: () => setInviteDialogMode("add-peer-to-groups"),
        });
      }

      pushSep("sep-danger");
      if (isBlocked) {
        items.push({
          id: "restart-bot",
          testId: "inspector-action-restart-bot",
          label: copy.actionUnblockRestartBot,
          icon: <mk-icon name="rotate-ccw" size={14} />,
          onSelect: () => blockMutation.mutate({ blocked: false, restartBot: true }),
        });
      } else {
        items.push({
          id: "stop-bot",
          testId: "inspector-action-stop-bot",
          label: copy.actionStopBlockBot,
          icon: <BanIcon size={14} />,
          danger: true,
          onSelect: () => {
            setConfirmError(null);
            setConfirmKind("stop-bot");
          },
        });
      }
      items.push({
        id: "report-bot",
        testId: "inspector-action-report",
        label: copy.actionReportBot,
        icon: <FlagIcon size={14} />,
        danger: true,
        onSelect: () => setReportPeerOpen(true),
      });
    } else if (peerKind === "group" || peerKind === "supergroup") {
      if (profile?.canInviteUsers && membership !== "left" && membership !== "preview") {
        items.push({
          id: "invite-members",
          testId: "inspector-action-invite-members",
          label: copy.actionInviteMembers,
          icon: <mk-icon name="user-plus" size={14} />,
          onSelect: () => setInviteDialogMode("invite-members"),
        });
      }
      if (inviteLink) {
        items.push({
          id: "copy-invite-link",
          testId: "inspector-action-copy-link",
          label: copy.actionCopyInviteLink,
          icon: <mk-icon name="link-2" size={14} />,
          onSelect: () => handleCopy(inviteLink),
        });
      } else if (publicLink) {
        items.push({
          id: "copy-link",
          testId: "inspector-action-copy-link",
          label: copy.actionCopyLink,
          icon: <mk-icon name="link-2" size={14} />,
          onSelect: () => handleCopy(publicLink),
        });
      }

      pushSep("sep-danger");
      items.push({
        id: "report-group",
        testId: "inspector-action-report",
        label: copy.actionReportGroup,
        icon: <FlagIcon size={14} />,
        danger: true,
        onSelect: () => setReportPeerOpen(true),
      });
      if (membership !== "left" && membership !== "preview") {
        items.push({
          id: "leave-group",
          testId: "inspector-action-leave",
          label: copy.actionLeaveGroup,
          icon: <LogOutIcon size={14} />,
          danger: true,
          onSelect: () => {
            setConfirmError(null);
            setConfirmKind("leave-group");
          },
        });
      }
    } else if (peerKind === "channel") {
      if (publicLink || inviteLink) {
        items.push({
          id: "copy-public-link",
          testId: "inspector-action-copy-link",
          label: publicLink ? copy.actionCopyPublicLink : copy.actionCopyInviteLink,
          icon: <mk-icon name="link-2" size={14} />,
          onSelect: () => handleCopy(publicLink || inviteLink),
        });
      }
      pushSep("sep-danger");
      items.push({
        id: "report-channel",
        testId: "inspector-action-report",
        label: copy.actionReportChannel,
        icon: <FlagIcon size={14} />,
        danger: true,
        onSelect: () => setReportPeerOpen(true),
      });
      if (membership !== "left" && membership !== "preview") {
        items.push({
          id: "leave-channel",
          testId: "inspector-action-leave",
          label: copy.actionLeaveChannel,
          icon: <LogOutIcon size={14} />,
          danger: true,
          onSelect: () => {
            setConfirmError(null);
            setConfirmKind("leave-channel");
          },
        });
      }
    }
    return items;
  })();

  const confirmDialogConfig = (() => {
    if (!confirmKind) return null;
    switch (confirmKind) {
      case "delete-contact":
        return {
          title: copy.confirmDeleteContactTitle(displayName),
          description: copy.confirmDeleteContactBody,
          confirmLabel: copy.actionDeleteContact,
          pending: contactMutation.isPending,
          onConfirm: () => contactMutation.mutate({ action: "delete" }),
        };
      case "block-user":
        return {
          title: copy.confirmBlockUserTitle(displayName),
          description: copy.confirmBlockUserBody,
          confirmLabel: copy.actionBlockUser,
          pending: blockMutation.isPending,
          onConfirm: () => blockMutation.mutate({ blocked: true }),
        };
      case "stop-bot":
        return {
          title: copy.confirmStopBotTitle(displayName),
          description: copy.confirmStopBotBody,
          confirmLabel: copy.actionStopBlockBot,
          pending: blockMutation.isPending,
          onConfirm: () => blockMutation.mutate({ blocked: true }),
        };
      case "leave-group": {
        const isPublicGroup = peerKind === "supergroup" && Boolean(primaryUsername);
        return {
          title: copy.confirmLeaveGroupTitle(displayName),
          description: isBotAccount
            ? copy.confirmLeaveBotBody
            : isPublicGroup
              ? copy.confirmLeavePublicBody
              : copy.confirmLeavePrivateBody,
          confirmLabel: copy.actionLeaveGroup,
          pending: leaveMutation.isPending,
          onConfirm: () => leaveMutation.mutate(),
        };
      }
      case "leave-channel":
        return {
          title: copy.confirmLeaveChannelTitle(displayName),
          description: copy.confirmLeaveChannelBody,
          confirmLabel: copy.actionLeaveChannel,
          pending: leaveMutation.isPending,
          onConfirm: () => leaveMutation.mutate(),
        };
    }
  })();

  // Bot account capabilities (preserved for Bot account viewing current session)
  const channelBotCommands = chTg?.botCommands ?? [];
  const botHandle = chTg?.username ? `@${chTg.username}` : "@bot";
  const canReadAllGroupMessages = Boolean(chTg?.canReadAllGroupMessages);
  const botCapabilities: ReadonlyArray<{ id: string; supported: boolean; label: string }> = [
    { id: "direct", supported: true, label: copy.botCapDirectMessages },
    { id: "group-cmd", supported: true, label: copy.botCapGroupCommands(botHandle) },
    { id: "replies", supported: true, label: copy.botCapReplies },
    {
      id: "group-all",
      supported: canReadAllGroupMessages,
      label: copy.botCapAllGroupMessages(canReadAllGroupMessages),
    },
    { id: "history", supported: false, label: copy.botCapHistoryBackfill },
    { id: "directory", supported: false, label: copy.botCapDirectoryFolders },
  ];

  const canExpandBrowse =
    !isAccountScope &&
    !fromBackup &&
    peerKind !== "bot" &&
    availableTabs.length > 0 &&
    activeTab !== "common";

  // Narrow (348px) tab bar: show up to 4 primary tabs + "更多 ▾" dropdown menu for remaining non-empty tabs.
  // When expanded (L3), show all available tabs directly.
  const { visibleTabs, overflowTabs } = (() => {
    if (expanded || availableTabs.length <= NARROW_VISIBLE_TAB_LIMIT) {
      return { visibleTabs: availableTabs, overflowTabs: [] as typeof availableTabs };
    }
    const primary = availableTabs.slice(0, NARROW_VISIBLE_TAB_LIMIT);
    const activeEntry = availableTabs.find((t) => t.id === activeTab);
    if (activeEntry && !primary.some((t) => t.id === activeEntry.id)) {
      primary[NARROW_VISIBLE_TAB_LIMIT - 1] = activeEntry;
    }
    const primarySet = new Set(primary.map((t) => t.id));
    const overflow = availableTabs.filter((t) => !primarySet.has(t.id));
    return { visibleTabs: primary, overflowTabs: overflow };
  })();

  const overflowTabMenuItems: ActionMenuEntry[] = overflowTabs.map((tab) => ({
    id: `tab-${tab.id}`,
    testId: `inspector-tab-overflow-${tab.id}`,
    label:
      typeof tab.count === "number"
        ? `${tab.label} (${tab.count.toLocaleString("en-US")}${tab.inexact ? "~" : ""})`
        : tab.label,
    onSelect: () => setSelectedTab(tab.id),
  }));

  const isFloating = layoutMode === "float";
  const asideClassName = expanded
    ? "tg-inspector-container tg-slide-in relative flex h-full w-full flex-1 flex-col overflow-hidden bg-background text-foreground"
    : isFloating
      ? `tg-inspector-container tg-slide-in tg-ring-popover absolute right-2 top-2 ${floatBottomClearance ? "bottom-[72px]" : "bottom-2"} z-20 flex w-[348px] max-w-[calc(100%-16px)] flex-col overflow-hidden rounded-dialog bg-popover text-popover-foreground shadow-popover`
      : "tg-inspector-container tg-slide-in relative flex h-full w-[348px] max-w-full shrink-0 flex-col border-l border-border bg-background text-foreground";

  const handleHorizontalTabWheel = (ev: React.WheelEvent<HTMLDivElement>) => {
    const el = ev.currentTarget;
    if (el.scrollWidth <= el.clientWidth) return;
    if (Math.abs(ev.deltaY) > Math.abs(ev.deltaX)) {
      ev.preventDefault();
      el.scrollLeft += ev.deltaY;
    }
  };

  const hasActionBar =
    !isAccountScope &&
    (canSendMessageAction ||
      (!isPerson && !isCurrentSession && onOpenSession) ||
      canShowSearchAction ||
      canShowMuteAction ||
      moreMenuItems.length > 0);

  return (
    <aside
      data-testid="detail-drawer"
      data-inspector-panel="true"
      data-inspector-mode={viewMode}
      data-inspector-expanded={expanded ? "true" : "false"}
      data-layout-mode={layoutMode}
      aria-label={panelTitle}
      className={asideClassName}
    >
      {/* 44px Header — pure size-7 icon buttons only (← / ⤢ / ×) */}
      <header
        className={`flex h-11 shrink-0 items-center gap-1 pr-2 ${
          canGoBack ? "pl-2" : expanded ? "pl-6" : "pl-4"
        }`}
      >
        {canGoBack && (
          <button
            type="button"
            data-testid="inspector-back-btn"
            aria-label={copy.inspectorBack}
            title={copy.inspectorBack}
            onClick={onPopTarget}
            className="inline-flex size-7 shrink-0 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
          >
            <mk-icon name="arrow-left" size={16} />
          </button>
        )}
        <h2 className="m-0 min-w-0 flex-1 truncate text-sm font-semibold text-foreground">
          {panelTitle}
        </h2>
        {canExpandBrowse && (
          <button
            type="button"
            data-testid="inspector-expand-btn"
            aria-pressed={expanded}
            aria-label={expanded ? copy.inspectorCollapseBrowse : copy.inspectorExpandBrowse}
            title={expanded ? copy.inspectorCollapseBrowse : copy.inspectorExpandBrowse}
            onClick={() => setExpanded((v) => !v)}
            className="inline-flex size-7 shrink-0 items-center justify-center rounded-control text-muted-foreground transition-colors hover:bg-hover hover:text-foreground"
          >
            {expanded ? <MinimizeIcon size={14} /> : <mk-icon name="maximize-2" size={14} />}
          </button>
        )}
        <button
          type="button"
          data-testid="inspector-close-btn"
          aria-label={copy.closeLabel}
          title={copy.closeLabel}
          onClick={onClose}
          className="inline-flex size-7 shrink-0 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
        >
          <mk-icon name="x" size={16} />
        </button>
      </header>

      <div className="flex min-h-0 flex-1 flex-col overflow-y-auto text-xs">
        {/* Hero Section — single-row horizontal in L3 expanded mode; stacked in L2 */}
        <section
          data-testid="inspector-hero"
          className={
            expanded
              ? "flex items-center justify-between gap-4 px-6 pb-3.5 pt-1.5"
              : "flex flex-col gap-3 px-4 pb-3.5 pt-1"
          }
        >
          <div className="flex min-w-0 items-center gap-3">
            <div className="relative shrink-0">
              <mk-avatar
                key={`${targetPeerID || displayName}:${avatarURL}:${reconnectEpoch}`}
                src={avatarURL}
                name={displayName}
                seed={targetPeerID || displayName}
                size={expanded ? 40 : 48}
                shape="circle"
                className="shrink-0"
              />
              {personOnline && (
                <span
                  data-testid="inspector-hero-online-dot"
                  aria-label={presenceLabel}
                  className="tg-online-dot absolute bottom-0 right-0 size-3 rounded-full"
                />
              )}
              {(peerKind === "bot" || isAccountScope) && (
                <span className="tg-av-badge" aria-hidden="true">
                  <mk-icon name="bot" size={11} />
                </span>
              )}
            </div>
            <div className="min-w-0 flex-1">
              <h3 className="m-0 truncate text-base font-semibold leading-[22px] text-foreground">
                {displayName}
              </h3>
              {displayHandle && (
                <button
                  type="button"
                  data-testid="inspector-primary-username"
                  onClick={() => handleCopy(displayHandle)}
                  className="inline-flex max-w-full items-center gap-1 border-0 bg-transparent p-0 text-left text-xs text-muted-foreground hover:text-foreground"
                >
                  <span className="truncate">{displayHandle}</span>
                  <mk-icon name="copy" size={11} className="shrink-0 opacity-70" />
                </button>
              )}
              <div
                data-testid="inspector-hero-subtitle"
                className={`tabular text-xs ${personOnline ? "tg-online-text font-medium" : "text-muted-foreground"}`}
              >
                {isAccountScope ? (
                  copy.accountBot
                ) : isPerson ? (
                  presenceLabel || (peerKind === "bot" ? "Bot" : "")
                ) : (
                  <>
                    {typeof memberCount === "number" && memberCount > 0
                      ? peerKind === "channel"
                        ? copy.subscribersCount(memberCount)
                        : copy.membersCount(memberCount)
                      : copy.chatTypeLabels[peerKind] ?? peerKind}
                    {isGroup && typeof onlineCount === "number" && onlineCount > 0 && (
                      <span> · {copy.inspectorOnlineCount(onlineCount)}</span>
                    )}
                  </>
                )}
              </div>
            </div>
          </div>

          {/* Read-only Status Badges (hidden in L3 expanded mode) */}
          {!expanded &&
            !isAccountScope &&
            (muted || isBlocked || membership === "left" || membership === "preview" || peerKind === "bot" || isContact || isDeleted) && (
              <div data-testid="inspector-status-badges" className="flex flex-wrap items-center gap-1.5">
                {peerKind === "bot" && (
                  <span className="rounded bg-muted px-1.5 py-0.5 text-[11px] font-medium text-muted-foreground">
                    Bot
                  </span>
                )}
                {isContact && !isDeleted && (
                  <span className="rounded bg-success-soft px-1.5 py-0.5 text-[11px] font-medium text-success">
                    {copy.contactBadge}
                  </span>
                )}
                {muted && (
                  <span className="inline-flex items-center gap-1 rounded bg-muted px-1.5 py-0.5 text-[11px] font-medium text-muted-foreground">
                    <mk-icon name="bell-off" size={11} />
                    <span>{copy.inspectorStatusMuted}</span>
                  </span>
                )}
                {isBlocked && (
                  <span className="rounded bg-destructive-soft px-1.5 py-0.5 text-[11px] font-medium text-destructive">
                    {copy.inspectorStatusBlocked}
                  </span>
                )}
                {membership === "left" && (
                  <span className="rounded bg-warning-soft px-1.5 py-0.5 text-[11px] font-medium text-warning">
                    {copy.inspectorStatusLeft}
                  </span>
                )}
                {membership === "preview" && (
                  <span className="rounded bg-warning-soft px-1.5 py-0.5 text-[11px] font-medium text-warning">
                    {copy.inspectorStatusPreview}
                  </span>
                )}
                {isDeleted && (
                  <span className="rounded bg-warning-soft px-1.5 py-0.5 text-[11px] font-medium text-warning">
                    {copy.deletedAccountLabel}
                  </span>
                )}
              </div>
            )}

          {/* Primary Action Bar ([🔍 搜索] [🔕 静音] [···]) — compact right-aligned in L3, balanced grow in L2 */}
          {hasActionBar && (
            <div
              data-testid="inspector-action-bar"
              className={expanded ? "flex shrink-0 items-center gap-1.5" : "flex items-center gap-1.5"}
            >
              {canSendMessageAction && (
                <button
                  type="button"
                  data-testid="inspector-send-message-btn"
                  disabled={openSessionMutation.isPending}
                  onClick={handleSendMessageClick}
                  className={`inline-flex h-[30px] items-center justify-center gap-1.5 rounded-control bg-primary px-3 text-xs font-medium text-primary-foreground transition-opacity hover:opacity-90 disabled:opacity-60 ${
                    expanded ? "shrink-0" : "flex-1"
                  }`}
                >
                  <mk-icon name="message-square" size={13} />
                  <span>
                    {openSessionMutation.isPending
                      ? copy.userProfileOpeningChat
                      : copy.userProfileSendMessage}
                  </span>
                </button>
              )}
              {!isPerson && !isCurrentSession && onOpenSession && (
                <button
                  type="button"
                  data-testid="inspector-open-session-btn"
                  onClick={() => onOpenSession(targetPeerID)}
                  className={`inline-flex h-[30px] items-center justify-center gap-1.5 rounded-control bg-primary px-3 text-xs font-medium text-primary-foreground transition-opacity hover:opacity-90 ${
                    expanded ? "shrink-0" : "flex-1"
                  }`}
                >
                  <mk-icon name="message-square" size={13} />
                  <span>
                    {peerKind === "channel" ? copy.inspectorOpenChannel : copy.inspectorOpenGroup}
                  </span>
                </button>
              )}
              {canShowSearchAction && (
                <button
                  type="button"
                  data-testid="inspector-search-btn"
                  onClick={() => onSearchInChat?.()}
                  className={`inline-flex h-[30px] items-center justify-center gap-1.5 rounded-control border border-border bg-card px-3 text-xs font-medium text-foreground transition-colors hover:bg-muted ${
                    expanded ? "shrink-0" : "flex-1"
                  }`}
                >
                  <mk-icon name="search" size={13} />
                  <span>{copy.actionSearch}</span>
                </button>
              )}
              {canShowMuteAction && (
                <div className={expanded ? "relative shrink-0" : "relative flex-1"}>
                  <button
                    type="button"
                    data-testid="inspector-mute-btn"
                    aria-haspopup="menu"
                    aria-expanded={muteMenuOpen}
                    disabled={muteMutation.isPending}
                    onClick={() => {
                      setMoreMenuOpen(false);
                      setMuteMenuOpen((v) => !v);
                    }}
                    className={`inline-flex h-[30px] items-center justify-center gap-1.5 rounded-control border border-border bg-card px-3 text-xs font-medium text-foreground transition-colors hover:bg-muted disabled:opacity-60 ${
                      expanded ? "" : "w-full"
                    }`}
                  >
                    <mk-icon name={muted ? "bell-off" : "bell"} size={13} />
                    <span className="truncate">{muted ? copy.actionUnmute : copy.actionMute}</span>
                  </button>
                  <MuteDurationMenu
                    open={muteMenuOpen}
                    muted={muted}
                    muteUntil={muteUntil}
                    align={expanded ? "right" : "left"}
                    onSelect={(choice) => muteMutation.mutate(choice)}
                    onClose={() => setMuteMenuOpen(false)}
                  />
                </div>
              )}
              {moreMenuItems.length > 0 && (
                <div className="relative shrink-0">
                  <button
                    type="button"
                    data-testid="inspector-more-btn"
                    aria-label={copy.actionMore}
                    title={copy.actionMore}
                    aria-haspopup="menu"
                    aria-expanded={moreMenuOpen}
                    onClick={() => {
                      setMuteMenuOpen(false);
                      setMoreMenuOpen((v) => !v);
                    }}
                    className="inline-flex size-[30px] items-center justify-center rounded-control border border-border bg-card text-foreground transition-colors hover:bg-muted"
                  >
                    <mk-icon name="ellipsis" size={15} />
                  </button>
                  <ActionMenu
                    open={moreMenuOpen}
                    items={moreMenuItems}
                    ariaLabel={copy.actionMore}
                    align="right"
                    testId="inspector-more-menu"
                    onClose={() => setMoreMenuOpen(false)}
                  />
                </div>
              )}
            </div>
          )}

          {!expanded && openError && (
            <div
              role="alert"
              data-testid="inspector-open-error"
              className="rounded-control border border-destructive bg-destructive-soft px-2.5 py-2 text-xs text-destructive"
            >
              {openError}
            </div>
          )}
        </section>

        {/* Metadata & Info Section (hidden in L3 expanded mode and Bot account scope) */}
        {!expanded &&
          !isAccountScope &&
          (bio || extraUsernames.length > 0 || phone || inviteLink || linkedDiscussionID || hasBoostsCard) && (
          <dl
            data-testid="inspector-metadata"
            className="m-0 flex flex-col gap-2.5 border-t border-border-subtle px-4 py-3"
          >
            {bio && (
              <div className="grid grid-cols-[72px_minmax(0,1fr)] items-baseline gap-2">
                <dt className="text-muted-foreground">
                  {isPerson ? copy.userProfileBio : copy.inspectorFieldAnnouncement}
                </dt>
                <dd className="wrap-anywhere m-0 select-text whitespace-pre-wrap leading-relaxed text-foreground">
                  {bio}
                </dd>
              </div>
            )}

            {extraUsernames.length > 0 && (
              <div className="grid grid-cols-[72px_minmax(0,1fr)] items-baseline gap-2">
                <dt className="text-muted-foreground">{copy.userProfileAdditionalHandles}</dt>
                <dd className="m-0 flex flex-wrap gap-1.5">
                  {extraUsernames.map((handle) => (
                    <button
                      key={handle}
                      type="button"
                      onClick={() => handleCopy(`@${handle}`)}
                      className="inline-flex items-center gap-1 rounded bg-muted px-1.5 py-0.5 text-xs text-foreground hover:bg-hover"
                    >
                      <span>@{handle}</span>
                      <mk-icon name="copy" size={10} className="opacity-70" />
                    </button>
                  ))}
                </dd>
              </div>
            )}

            {phone && (
              <div className="grid grid-cols-[72px_minmax(0,1fr)] items-baseline gap-2">
                <dt className="text-muted-foreground">{copy.userProfilePhone}</dt>
                <dd className="tabular m-0 min-w-0">
                  <button
                    type="button"
                    data-testid="inspector-phone-btn"
                    onClick={() => handleCopy(phone)}
                    className="inline-flex max-w-full items-center gap-1 border-0 bg-transparent p-0 text-left text-foreground hover:underline"
                  >
                    <span className="truncate">{phone}</span>
                    <mk-icon name="copy" size={11} className="shrink-0 text-muted-foreground" />
                  </button>
                </dd>
              </div>
            )}

            {inviteLink && (
              <div className="grid grid-cols-[72px_minmax(0,1fr)] items-baseline gap-2">
                <dt className="text-muted-foreground">{copy.inspectorFieldInviteLink}</dt>
                <dd className="m-0 min-w-0">
                  <button
                    type="button"
                    data-testid="inspector-invite-link-btn"
                    onClick={() => handleCopy(inviteLink)}
                    className="inline-flex max-w-full items-center gap-1 border-0 bg-transparent p-0 text-left text-foreground hover:underline"
                  >
                    <mk-icon name="link-2" size={11} className="shrink-0 text-muted-foreground" />
                    <span className="truncate">{inviteLink.replace(/^https?:\/\//i, "")}</span>
                    <mk-icon name="copy" size={11} className="shrink-0 text-muted-foreground" />
                  </button>
                </dd>
              </div>
            )}

            {linkedDiscussionID && (
              <div className="grid grid-cols-[72px_minmax(0,1fr)] items-center gap-2">
                <dt className="text-muted-foreground">
                  {peerKind === "channel"
                    ? copy.inspectorFieldLinkedDiscussion
                    : copy.inspectorFieldLinkedChannel}
                </dt>
                <dd className="m-0 min-w-0">
                  <button
                    type="button"
                    data-testid="inspector-linked-discussion-btn"
                    onClick={() => onOpenSession?.(linkedDiscussionID)}
                    className="inline-flex max-w-full items-center gap-1.5 rounded-control border border-border-subtle bg-muted/40 px-2 py-1 text-left text-foreground transition-colors hover:bg-hover"
                  >
                    <mk-icon name="messages-square" size={12} className="shrink-0 text-muted-foreground" />
                    <span className="truncate font-medium">{linkedDiscussionTitle}</span>
                    {linkedDiscussionHandle && (
                      <span className="truncate text-muted-foreground">{linkedDiscussionHandle}</span>
                    )}
                  </button>
                </dd>
              </div>
            )}

            {hasBoostsCard && boostsData && (
              <div
                data-testid="inspector-boosts-card"
                className="grid grid-cols-[72px_minmax(0,1fr)] items-start gap-2"
              >
                <dt className="flex items-center gap-1 text-muted-foreground">
                  <mk-icon name="zap" size={12} className="shrink-0 text-foreground" />
                  <span>{copy.inspectorFieldBoosts}</span>
                </dt>
                <dd className="m-0 flex min-w-0 flex-col gap-1.5">
                  <div className="tabular flex items-center justify-between gap-2">
                    <span className="font-medium text-foreground">
                      {copy.inspectorBoostLevel(boostsData.level)}
                    </span>
                    <span className="text-muted-foreground">
                      {boostsData.nextLevelBoosts > 0
                        ? `${boostsData.boosts} / ${boostsData.nextLevelBoosts}`
                        : String(boostsData.boosts)}
                    </span>
                  </div>
                  <div
                    role="progressbar"
                    aria-valuenow={boostsData.boosts}
                    aria-valuemin={0}
                    aria-valuemax={Math.max(boostsData.nextLevelBoosts, boostsData.boosts, 1)}
                    className="tg-boost-bar"
                  >
                    <i style={{ width: `${boostPercent}%` }} />
                  </div>
                </dd>
              </div>
            )}
          </dl>
        )}

        {/* Bot Peer Capabilities Card (when inspecting a Bot peer with botInfo; hidden in L3) */}
        {!expanded && !isAccountScope && peerKind === "bot" && profile?.botInfo && (
          <section
            data-testid="inspector-bot-info-card"
            className="flex flex-col gap-2.5 border-t border-border-subtle px-4 py-3"
          >
            <div className="flex items-center justify-between gap-2">
              <h4 className="m-0 text-xs font-semibold text-foreground">
                {copy.inspectorBotPrivacyHeading}
              </h4>
              <span
                className={`rounded px-1.5 py-0.5 text-[11px] font-medium ${
                  profile.botInfo.privacyMode === "all_group_messages"
                    ? "bg-warning-soft text-warning"
                    : "bg-success-soft text-success"
                }`}
              >
                {profile.botInfo.privacyMode === "all_group_messages"
                  ? copy.inspectorBotPrivacyAllMessages
                  : profile.botInfo.privacyMode === "commands_only"
                    ? copy.inspectorBotPrivacyCommandsOnly
                    : copy.inspectorBotPrivacyUnknown}
              </span>
            </div>
            <div className="flex items-center gap-1.5 text-muted-foreground">
              <mk-icon
                name={profile.botInfo.canJoinGroups ? "check" : "x"}
                size={13}
                className={profile.botInfo.canJoinGroups ? "text-success" : "text-muted-foreground"}
              />
              <span>
                {profile.botInfo.canJoinGroups
                  ? copy.inspectorBotCanJoinGroups
                  : copy.inspectorBotCannotJoinGroups}
              </span>
            </div>
            {profile.botInfo.description && profile.botInfo.description !== bio && (
              <p className="wrap-anywhere m-0 text-muted-foreground">{profile.botInfo.description}</p>
            )}
            {profile.botInfo.commands && profile.botInfo.commands.length > 0 && (
              <div className="flex flex-col gap-1 pt-1">
                <div className="text-[11px] font-medium text-muted-foreground">
                  {copy.botCommandsHeading} ({profile.botInfo.commands.length})
                </div>
                <BotCommandsList
                  commands={profile.botInfo.commands}
                  locale={locale}
                  testId="bot-peer-commands-list"
                />
              </div>
            )}
          </section>
        )}

        {/* Independent Bot Account Capability Scope View (viewMode === "account") */}
        {isAccountScope && isBotAccount && (
          <div className="flex flex-col gap-4 border-t border-border-subtle px-4 py-3">
            <section className="flex flex-col gap-2" data-testid="bot-scope-section">
              <h3 className="m-0 text-xs font-semibold text-foreground">{copy.botScopeHeading}</h3>
              <ul className="m-0 flex list-none flex-col gap-1.5 p-0" data-testid="bot-capability-list">
                {botCapabilities.map((item) => (
                  <li
                    key={item.id}
                    data-capability-id={item.id}
                    data-capability-supported={item.supported ? "true" : "false"}
                    className="flex items-start gap-2 leading-relaxed"
                  >
                    <mk-icon
                      name={item.supported ? "check" : "x"}
                      size={14}
                      className={`mt-0.5 shrink-0 ${
                        item.supported ? "text-success" : "text-muted-foreground"
                      }`}
                    />
                    <span className={item.supported ? "text-foreground" : "text-muted-foreground"}>
                      {item.label}
                    </span>
                  </li>
                ))}
              </ul>
            </section>

            <section className="flex flex-col gap-2" data-testid="bot-limits-section">
              <h3 className="m-0 text-xs font-semibold text-foreground">{copy.botLimitsHeading}</h3>
              <dl className="tabular m-0 grid grid-cols-[1fr_auto] gap-x-3 gap-y-1.5">
                <dt className="text-muted-foreground">{copy.botLimitDownload}</dt>
                <dd className="m-0 text-right text-foreground">20 MB</dd>
                <dt className="text-muted-foreground">{copy.botLimitPhoto}</dt>
                <dd className="m-0 text-right text-foreground">10 MB</dd>
                <dt className="text-muted-foreground">{copy.botLimitUpload}</dt>
                <dd className="m-0 text-right text-foreground">50 MB</dd>
              </dl>
            </section>

            <section className="flex flex-col gap-2" data-testid="bot-commands-section">
              <h3 className="m-0 text-xs font-semibold text-foreground">
                {copy.botCommandsHeading} ({channelBotCommands.length})
              </h3>
              {channelBotCommands.length > 0 && (
                <BotCommandsList
                  commands={channelBotCommands}
                  locale={locale}
                  testId="bot-account-commands-list"
                />
              )}
              <p className="m-0 text-muted-foreground">{copy.botCommandsHint}</p>
            </section>
          </div>
        )}

        {/* Dynamic Non-Empty 8-Tab Bar (Members/Common Groups + Shared Media buckets) */}
        {!isAccountScope && fromBackup && (
          <div className="border-t border-border-subtle px-4 py-2.5">
            <p
              role="status"
              data-testid="shared-media-scope-notice"
              className="tg-scope-banner m-0 flex items-start gap-2 rounded-control px-2.5 py-2 text-[11px]"
            >
              <mk-icon name="info" size={13} className="mt-0.5 shrink-0 text-muted-foreground" />
              <span>{copy.sharedScopeOfflineNotice}</span>
            </p>
          </div>
        )}
        {!isAccountScope && availableTabs.length > 0 && !fromBackup && (
          <section data-testid="inspector-tabs-section" className="flex flex-col border-t border-border-subtle">
            <div
              role="tablist"
              aria-label="Inspector tabs"
              onWheel={handleHorizontalTabWheel}
              className={`sticky top-0 z-10 flex h-[38px] items-center border-b border-border bg-background ${
                expanded ? "tg-no-scrollbar gap-5 overflow-x-auto px-6" : "gap-3.5 px-4"
              }`}
            >
              {visibleTabs.map((tab) => {
                const isSelected = activeTab === tab.id;
                const countLabel =
                  typeof tab.count === "number"
                    ? `${tab.count.toLocaleString("en-US")}${tab.inexact ? "~" : ""}`
                    : "";
                return (
                  <button
                    key={tab.id}
                    type="button"
                    role="tab"
                    data-testid={`inspector-tab-${tab.id}`}
                    data-inexact={tab.inexact ? "true" : undefined}
                    aria-selected={isSelected}
                    title={tab.inexact ? copy.sharedCountInexactHint : undefined}
                    onClick={() => {
                      setMoreTabsOpen(false);
                      setSelectedTab(tab.id);
                    }}
                    className={`inline-flex h-[37px] shrink-0 items-center gap-1 whitespace-nowrap border-b-2 text-[12.5px] ${
                      isSelected
                        ? "border-foreground font-semibold text-foreground"
                        : "border-transparent font-normal text-muted-foreground hover:text-foreground"
                    }`}
                  >
                    <span>{tab.label}</span>
                    {countLabel && (
                      <span className="tabular text-[11px] font-normal text-muted-foreground">
                        {countLabel}
                      </span>
                    )}
                  </button>
                );
              })}

              {!expanded && overflowTabs.length > 0 && (
                <div className="relative ml-auto shrink-0">
                  <button
                    type="button"
                    data-testid="inspector-tabs-more-btn"
                    aria-haspopup="menu"
                    aria-expanded={moreTabsOpen}
                    onClick={() => setMoreTabsOpen((v) => !v)}
                    className="inline-flex h-[37px] shrink-0 items-center gap-0.5 whitespace-nowrap border-b-2 border-transparent text-[12.5px] font-normal text-muted-foreground hover:text-foreground"
                  >
                    <span>{copy.inspectorTabMore}</span>
                    <mk-icon name="chevron-down" size={12} />
                  </button>
                  <ActionMenu
                    open={moreTabsOpen}
                    items={overflowTabMenuItems}
                    ariaLabel={copy.inspectorTabMore}
                    align="right"
                    widthClass="w-[168px]"
                    testId="inspector-tabs-more-menu"
                    onClose={() => setMoreTabsOpen(false)}
                  />
                </div>
              )}
            </div>

            <div role="tabpanel" className="flex flex-col pb-2">
              {isSharedBucket(activeTab) && (
                <SharedMediaPane
                  sessionID={targetPeerID}
                  subsessionID={effectiveSubsessionID}
                  bucket={activeTab}
                  expanded={expanded}
                  countsScope={sharedCountsQuery.data?.scope}
                  isBotAccount={isBotAccount}
                  offline={!upstreamOnline}
                  fromBackup={fromBackup}
                  canTranscribe={canUserWrite}
                  liveTranscripts={liveTranscripts}
                  onJumpToMessage={
                    onJumpToMessage
                      ? (mid) => {
                          setExpanded(false);
                          if (isCurrentSession) {
                            onJumpToMessage(mid);
                          } else {
                            onOpenSession?.(targetPeerID, mid);
                          }
                        }
                      : undefined
                  }
                  onOpenLightbox={onOpenLightbox}
                />
              )}
              {/* Members Tab */}
              {activeTab === "members" && (
                <div data-testid="inspector-members-panel" className="flex flex-col">
                  {isAdminsOnlyScope && (
                    <div
                      role="status"
                      data-testid="inspector-members-scope-notice"
                      className="tg-scope-banner mx-4 mt-2.5 flex items-start gap-2 rounded-control px-2.5 py-2 text-xs"
                    >
                      <mk-icon name="info" size={13} className="mt-0.5 shrink-0 text-muted-foreground" />
                      <span>{copy.inspectorMembersScopeNotice}</span>
                    </div>
                  )}

                  {!membersHidden && (isConfirmedUser || isAdminsOnlyScope) && (
                    <div className="flex flex-wrap items-center gap-1.5 px-4 pb-2 pt-2.5">
                      <label className="flex h-7 min-w-[120px] flex-1 items-center gap-1.5 rounded-control border border-border bg-background px-2 text-muted-foreground">
                        <mk-icon name="search" size={12} className="shrink-0" />
                        <input
                          type="search"
                          data-testid="inspector-members-search"
                          value={memberSearch}
                          onChange={(ev) => setMemberSearch(ev.target.value)}
                          aria-label={copy.inspectorMembersSearchPlaceholder}
                          placeholder={copy.inspectorMembersSearchPlaceholder}
                          className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
                        />
                      </label>
                      <div
                        role="group"
                        aria-label="Member filter"
                        className="inline-flex shrink-0 items-center gap-0.5 rounded-control bg-muted p-0.5"
                      >
                        {(isAdminsOnlyScope
                          ? ([
                              { id: "admins", label: copy.inspectorMembersFilterAdmins },
                              { id: "bots", label: copy.inspectorMembersFilterBots },
                            ] as const)
                          : ([
                              { id: "recent", label: copy.inspectorMembersFilterAll },
                              { id: "admins", label: copy.inspectorMembersFilterAdmins },
                              { id: "bots", label: copy.inspectorMembersFilterBots },
                            ] as const)
                        ).map((chip) => {
                          const active =
                            !trimmedSearch &&
                            (isAdminsOnlyScope && chip.id === "admins"
                              ? memberFilter === "admins" || memberFilter === "recent"
                              : memberFilter === chip.id);
                          return (
                            <button
                              key={chip.id}
                              type="button"
                              data-testid={`inspector-member-filter-${chip.id}`}
                              aria-pressed={active}
                              onClick={() => {
                                setMemberSearch("");
                                setMemberFilter(chip.id);
                              }}
                              className={`h-[22px] rounded px-2 text-xs transition-colors ${
                                active
                                  ? "bg-card font-medium text-foreground shadow-xs"
                                  : "bg-transparent text-muted-foreground hover:text-foreground"
                              }`}
                            >
                              {chip.label}
                            </button>
                          );
                        })}
                      </div>
                    </div>
                  )}

                  {membersQuery.isPending ? (
                    <div className="py-6 text-center text-xs text-muted-foreground">{copy.loading}</div>
                  ) : membersHidden ? (
                    <div
                      data-testid="inspector-members-hidden"
                      className="px-4 py-6 text-center text-xs text-muted-foreground"
                    >
                      {copy.inspectorMembersHidden}
                    </div>
                  ) : displayedMembers.length === 0 ? (
                    <div className="px-4 py-6 text-center text-xs text-muted-foreground">
                      {copy.inspectorMembersEmpty}
                    </div>
                  ) : (
                    <>
                      {displayedMembers.map((m) => {
                        const memberPresence = isConfirmedUser
                          ? (presenceMap[m.userID] ?? m.presence)
                          : undefined;
                        const memberOnline =
                          isConfirmedUser && !m.isBot && isPresenceOnline(memberPresence);
                        const memberPresenceText = m.isSelf
                          ? copy.youBadge
                          : formatPresenceText(memberPresence, locale, m.isBot);
                        const { title: memberName, handle: memberHandle } = formatPeerLabel(
                          m.name,
                          m.username,
                          m.userID,
                        );
                        const roleBadge =
                          m.role === "owner"
                            ? copy.inspectorMembersRoleOwner
                            : m.role === "admin"
                              ? copy.inspectorMembersRoleAdmin
                              : "";
                        const secondaryParts = [memberHandle, memberPresenceText].filter(Boolean);

                        return (
                          <button
                            key={m.userID}
                            type="button"
                            data-testid={`inspector-member-${m.userID}`}
                            onClick={() =>
                              onPushTarget({
                                peerID: m.userID,
                                peerKind: m.isBot ? "bot" : "user",
                                sourceSessionID: targetPeerID,
                                fallbackTitle: memberName,
                                fallbackUsername: m.username,
                                fallbackUsernames: m.usernames,
                                fallbackAvatarURL: m.avatarURL,
                              })
                            }
                            className="flex min-h-[48px] w-full items-center gap-2.5 px-4 py-1.5 text-left transition-colors hover:bg-hover"
                          >
                            <div className="relative shrink-0">
                              <mk-avatar
                                key={`${m.userID}:${m.avatarURL || ""}:${reconnectEpoch}`}
                                src={m.avatarURL || ""}
                                name={memberName}
                                seed={m.userID}
                                size={32}
                                shape="circle"
                                className="shrink-0"
                              />
                              {memberOnline && (
                                <span
                                  data-testid={`inspector-member-online-${m.userID}`}
                                  className="tg-online-dot absolute -bottom-0.5 -right-0.5 size-2.5 rounded-full"
                                />
                              )}
                            </div>
                            <div className="min-w-0 flex-1">
                              <div className="flex items-center gap-1.5">
                                <span className="truncate text-sm font-medium text-foreground">
                                  {memberName}
                                </span>
                                {roleBadge && (
                                  <span className="shrink-0 rounded border border-border px-1 text-[10px] font-medium text-muted-foreground">
                                    {roleBadge}
                                  </span>
                                )}
                                {m.customTitle && (
                                  <span className="max-w-[84px] truncate rounded bg-muted px-1 text-[10px] font-medium text-muted-foreground">
                                    {m.customTitle}
                                  </span>
                                )}
                                {m.isBot && (
                                  <span className="shrink-0 rounded bg-muted px-1 text-[10px] font-medium text-muted-foreground">
                                    Bot
                                  </span>
                                )}
                              </div>
                              {secondaryParts.length > 0 && (
                                <div className="truncate text-xs text-muted-foreground">
                                  {secondaryParts.join(" · ")}
                                </div>
                              )}
                            </div>
                          </button>
                        );
                      })}

                      {membersQuery.hasNextPage && (
                        <div className="px-4 pt-2">
                          <button
                            type="button"
                            data-testid="inspector-members-load-more"
                            disabled={membersQuery.isFetchingNextPage}
                            onClick={() => void membersQuery.fetchNextPage()}
                            className="inline-flex h-7 w-full items-center justify-center rounded-control border border-border bg-transparent text-xs font-medium text-muted-foreground transition-colors hover:bg-hover hover:text-foreground disabled:opacity-60"
                          >
                            {membersQuery.isFetchingNextPage
                              ? copy.inspectorLoadingMore
                              : copy.inspectorLoadMore}
                          </button>
                        </div>
                      )}
                    </>
                  )}
                </div>
              )}

              {/* Common Groups Tab */}
              {activeTab === "common" && (
                <div data-testid="inspector-common-groups-panel" className="flex flex-col pt-1">
                  {commonGroupsQuery.isPending ? (
                    <div className="py-6 text-center text-xs text-muted-foreground">{copy.loading}</div>
                  ) : commonGroups.length === 0 ? (
                    <div className="px-4 py-6 text-center text-xs text-muted-foreground">
                      {copy.inspectorCommonGroupsEmpty}
                    </div>
                  ) : (
                    <>
                      {commonGroups.map((g) => {
                        const { title: groupTitle, handle: groupHandle } = formatPeerLabel(
                          g.title,
                          g.username,
                          g.sessionID,
                        );
                        const metaParts = [
                          groupHandle,
                          typeof g.memberCount === "number" && g.memberCount > 0
                            ? copy.membersCount(g.memberCount)
                            : "",
                        ].filter(Boolean);

                        return (
                          <button
                            key={g.sessionID}
                            type="button"
                            data-testid={`inspector-common-group-${g.sessionID}`}
                            onClick={() => onOpenSession?.(g.sessionID)}
                            className="flex min-h-[48px] w-full items-center gap-2.5 px-4 py-1.5 text-left transition-colors hover:bg-hover"
                          >
                            <mk-avatar
                              key={`${g.sessionID}:${g.avatarURL || ""}:${reconnectEpoch}`}
                              src={g.avatarURL || ""}
                              name={groupTitle}
                              seed={g.sessionID}
                              size={32}
                              shape="rounded"
                              className="shrink-0"
                            />
                            <div className="min-w-0 flex-1">
                              <div className="truncate text-sm font-medium text-foreground">
                                {groupTitle}
                              </div>
                              {metaParts.length > 0 && (
                                <div className="tabular truncate text-xs text-muted-foreground">
                                  {metaParts.join(" · ")}
                                </div>
                              )}
                            </div>
                          </button>
                        );
                      })}

                      {commonGroupsQuery.hasNextPage && (
                        <div className="px-4 pt-2">
                          <button
                            type="button"
                            data-testid="inspector-common-groups-load-more"
                            disabled={commonGroupsQuery.isFetchingNextPage}
                            onClick={() => void commonGroupsQuery.fetchNextPage()}
                            className="inline-flex h-7 w-full items-center justify-center rounded-control border border-border bg-transparent text-xs font-medium text-muted-foreground transition-colors hover:bg-hover hover:text-foreground disabled:opacity-60"
                          >
                            {commonGroupsQuery.isFetchingNextPage
                              ? copy.inspectorLoadingMore
                              : copy.inspectorLoadMore}
                          </button>
                        </div>
                      )}
                    </>
                  )}
                </div>
              )}
            </div>
          </section>
        )}

        {/* Footer: Copyable Numeric ID (hidden in L3 expanded mode; duplicate Manage Telegram removed) */}
        {!expanded && targetPeerID && (
          <footer className="mt-auto flex flex-col gap-2 border-t border-border-subtle px-4 py-3 text-[11px] text-muted-foreground">
            <button
              type="button"
              data-testid="inspector-copy-id-btn"
              aria-label={copy.inspectorCopyIdLabel}
              onClick={() => handleCopy(targetPeerID)}
              className="tabular inline-flex items-center gap-1.5 self-start border-0 bg-transparent p-0 font-mono text-muted-foreground hover:text-foreground"
            >
              <span>ID: {targetPeerID}</span>
              <mk-icon name="copy" size={11} />
            </button>
          </footer>
        )}
      </div>

      {/* PR #2b Operation Dialogs */}
      {confirmDialogConfig && (
        <ConfirmActionDialog
          open={Boolean(confirmKind)}
          title={confirmDialogConfig.title}
          description={confirmDialogConfig.description}
          confirmLabel={confirmDialogConfig.confirmLabel}
          danger
          pending={confirmDialogConfig.pending}
          canWriteUpstream={
            confirmKind === "leave-group" || confirmKind === "leave-channel"
              ? canUserWrite || canBotWrite
              : canUserWrite
          }
          error={confirmError}
          onConfirm={confirmDialogConfig.onConfirm}
          onCancel={() => {
            setConfirmKind(null);
            setConfirmError(null);
          }}
        />
      )}

      {inviteDialogMode && (
        <InviteToGroupDialog
          open={Boolean(inviteDialogMode)}
          mode={inviteDialogMode}
          targetID={targetPeerID}
          targetName={displayName}
          sessions={sessions}
          existingMemberIDs={
            inviteDialogMode === "invite-members" ? members.map((m) => m.userID) : undefined
          }
          canWriteUpstream={canUserWrite}
          onClose={() => setInviteDialogMode(null)}
        />
      )}

      {shareContactOpen && phone && currentTarget && (
        <ShareContactDialog
          open={shareContactOpen}
          userID={targetPeerID}
          userName={displayName}
          phone={phone}
          sourceSessionID={currentTarget.sourceSessionID}
          sourceMessageID={currentTarget.sourceMessageID}
          sessions={sessions}
          canWriteUpstream={canUserWrite}
          onClose={() => setShareContactOpen(false)}
        />
      )}

      {reportPeerOpen && currentTarget && (
        <PeerReportDialog
          open={reportPeerOpen}
          peerID={targetPeerID}
          peerName={displayName}
          sourceSessionID={currentTarget.sourceSessionID}
          sourceMessageID={currentTarget.sourceMessageID}
          canWriteUpstream={canUserWrite}
          onClose={() => setReportPeerOpen(false)}
        />
      )}
    </aside>
  );
}
