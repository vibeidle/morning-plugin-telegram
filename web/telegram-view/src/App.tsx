import { QueryClient, QueryClientProvider, useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  fetchChannel,
  fetchSessionDetail,
  fetchSessions,
  listFolders,
  listTopics,
  resolvePeer,
} from "@/bridge/api";
import { refreshLive, useHostEvents } from "@/bridge/events";
import {
  buildSessionRoute,
  HostContextProvider,
  useHostActions,
  useHostContext,
  type NavMode,
} from "@/bridge/host-context";
import { hasMorningKit } from "@/bridge/kit";
import { ConversationView } from "@/components/ConversationView";
import { DirectorySidebar } from "@/components/DirectorySidebar";
import { InspectorPanel, type InspectorViewMode } from "@/components/InspectorPanel";
import { MissingKitNotice } from "@/components/MissingKitNotice";
import { NewDirectChatDialog } from "@/components/NewDirectChatDialog";
import { GlobalSearchResults, SearchSidebar } from "@/components/SearchSidebar";
import { SessionSidebar, TopicSidebar } from "@/components/SessionSidebar";
import { StatusBanner } from "@/components/StatusBanner";
import { AvatarOverridesProvider } from "@/hooks/useAvatarOverrides";
import { useInspectorLayout } from "@/hooks/useInspectorLayout";
import { PresenceProvider } from "@/hooks/usePresencePolling";
import {
  applyReadInboxToCache,
  findForumTopic,
  isSessionKnownInCache,
  patchMessagesOnCreated,
  patchMessagesOnRemoved,
  patchMessagesOnUpdated,
  patchSessionOnMessageCreated,
  patchSessionOnMessageRemoved,
  patchSessionOnMessageUpdated,
} from "@/lib/readStateCache";
import { shouldRetryTransientReadError, transientRetryDelay } from "@/lib/retry";
import { parseTelegramLink } from "@/lib/telegramLinks";
import { getCopy } from "@/locales/i18n";
import {
  getChannelTelegram,
  getSessionTelegram,
  getSessionUsernames,
  isUserUpstreamWritable,
  type AccountType,
  type Channel,
  type ConnectionState,
  type Message,
  type Session,
  type SessionStateChangeKind,
} from "@/types/telegram";

function extractEventMessage(
  data?: Record<string, unknown>,
  fallbackSessionID?: string,
): { message: Message; isFull: boolean } | undefined {
  if (!data) return undefined;
  const nested =
    data.message && typeof data.message === "object" && !Array.isArray(data.message)
      ? (data.message as Record<string, unknown>)
      : undefined;
  const src = nested ?? data;
  const id =
    typeof src.id === "string" && src.id
      ? src.id
      : typeof src.id === "number" && Number.isFinite(src.id)
        ? String(src.id)
        : typeof src.messageID === "string" && src.messageID
          ? src.messageID
          : typeof data.messageID === "string" && data.messageID
            ? data.messageID
            : undefined;
  if (!id) return undefined;
  const hasMessageBody =
    typeof src.content === "string" ||
    typeof src.type === "string" ||
    src.payload !== undefined ||
    src.media !== undefined ||
    typeof src.time === "string" ||
    typeof src.isSelf === "boolean";
  if (!hasMessageBody) return undefined;

  const sessionID =
    (typeof src.sessionID === "string" && src.sessionID) ||
    (typeof data.sessionID === "string" && data.sessionID) ||
    fallbackSessionID ||
    "";
  const isFull =
    Boolean(sessionID) &&
    typeof src.type === "string" &&
    Boolean(src.type) &&
    typeof src.content === "string";

  const msg: Message = {
    ...(src as unknown as Message),
    id,
    sessionID,
    type: typeof src.type === "string" && src.type ? src.type : "text",
    content: typeof src.content === "string" ? src.content : "",
  };
  return { message: msg, isFull };
}

function extractRemovedEventMessageIDs(data?: Record<string, unknown>): string[] {
  if (!data) return [];
  const ids: string[] = [];
  const collect = (val: unknown) => {
    if (typeof val === "string" && val) ids.push(val);
    else if (typeof val === "number" && Number.isFinite(val)) ids.push(String(val));
    else if (Array.isArray(val)) {
      for (const item of val) collect(item);
    }
  };
  collect(data.messageIDs);
  collect(data.deletedIDs);
  collect(data.messageID);
  collect(data.id);
  const nestedMsg = data.message;
  if (nestedMsg && typeof nestedMsg === "object" && !Array.isArray(nestedMsg)) {
    collect((nestedMsg as Record<string, unknown>).id);
  }
  return Array.from(new Set(ids));
}

function TelegramWorkspace() {
  const {
    channelID,
    locale,
    route,
    contextRouteSeq,
    getContextRouteSeq,
    canWrite,
    subnavDocked,
    subnavOpen,
    setRoute,
    setHeader,
    setSubnavOpen,
    openExternal,
    toast,
  } = useHostContext();
  const copy = getCopy(locale);
  const queryClient = useQueryClient();
  const workspaceRef = useRef<HTMLDivElement>(null);
  const splitPaneRef = useRef<MkSplitPaneElement>(null);
  const globalSearchInputRef = useRef<HTMLInputElement>(null);

  const inspectorLayout = useInspectorLayout({
    containerRef: workspaceRef,
    subnavOpen,
    setSubnavOpen,
  });

  const [inspectorViewMode, setInspectorViewMode] = useState<InspectorViewMode>("info");
  const [sidebarTab, setSidebarTab] = useState<"chats" | "directory">(() =>
    route.mode === "directory" ? "directory" : "chats",
  );
  const [globalSearchQuery, setGlobalSearchQuery] = useState<string>(() =>
    route.mode === "search" ? (route.searchQuery ?? "") : "",
  );
  const [globalSearchForced, setGlobalSearchForced] = useState<boolean>(() => route.mode === "search");
  const [newDirectChatOpen, setNewDirectChatOpen] = useState(false);

  // Sync external URL mode changes ("directory" / "search") into the 2-Tab / unified search bar without clearing active session.
  const prevRouteModeRef = useRef(route.mode);
  useEffect(() => {
    const prevMode = prevRouteModeRef.current;
    prevRouteModeRef.current = route.mode;
    if (route.mode === "directory" && prevMode !== "directory") {
      setSidebarTab("directory");
      setGlobalSearchForced(false);
    } else if (route.mode === "search" && prevMode !== "search") {
      setSidebarTab("chats");
      if (route.searchQuery) setGlobalSearchQuery(route.searchQuery);
      setGlobalSearchForced(true);
      requestAnimationFrame(() => globalSearchInputRef.current?.focus());
    }
  }, [route.mode, route.searchQuery]);

  // Close inspector cleanly (restoring swapped subnav if needed) if user navigates to an empty view without a session
  // (except when explicitly viewing Bot Account Capabilities).
  const closeInspectorIfEmpty = inspectorLayout.closeInspector;
  useEffect(() => {
    if (!route.sessionID && inspectorLayout.inspectorOpen && inspectorViewMode !== "account") {
      closeInspectorIfEmpty();
    }
  }, [route.sessionID, inspectorLayout.inspectorOpen, inspectorViewMode, closeInspectorIfEmpty]);

  const channelQuery = useQuery({
    queryKey: ["channel", channelID],
    queryFn: ({ signal }) => fetchChannel(signal),
    staleTime: 30_000,
    retry: shouldRetryTransientReadError,
    retryDelay: transientRetryDelay,
  });

  const channel: Channel = useMemo(
    () => channelQuery.data?.data ?? { id: channelID, channelType: "telegram", online: true },
    [channelQuery.data, channelID],
  );
  const chTg = getChannelTelegram(channel);
  // M2: Do NOT default to "user" before channel.info resolves; remain undefined until confirmed.
  const accountType: AccountType | undefined = channelQuery.isSuccess ? chTg?.accountType : undefined;
  const isConfirmedUser = accountType === "user";
  const isBot = accountType === "bot";

  // Lifted Folder Tab selection: selecting a Telegram folder triggers server-side session.list(filter: { folderID })
  // and resets the pagination cursor automatically via the queryKey.
  const [activeFolder, setActiveFolder] = useState<string>("all");
  const channelFromBackup = Boolean(channelQuery.data?.fromBackup);
  const selectedFolderID = useMemo(() => {
    if (!isConfirmedUser || channelFromBackup || activeFolder === "all" || activeFolder === "unread") {
      return undefined;
    }
    const parsed = Number(activeFolder);
    return Number.isInteger(parsed) && parsed >= 1 ? parsed : undefined;
  }, [isConfirmedUser, channelFromBackup, activeFolder]);

  const sessionsQuery = useInfiniteQuery({
    queryKey: ["sessions", channelID, selectedFolderID ?? "all"],
    initialPageParam: undefined as string | undefined,
    retry: shouldRetryTransientReadError,
    retryDelay: transientRetryDelay,
    queryFn: ({ pageParam, signal }) =>
      fetchSessions(
        {
          limit: 100,
          after: pageParam,
          ...(selectedFolderID !== undefined ? { filter: { folderID: selectedFolderID } } : {}),
        },
        signal,
      ),
    getNextPageParam: (lastPage) => {
      const p = lastPage.data.pagination;
      if (p?.has_more_after && p.after_cursor) return p.after_cursor;
      if (p?.nextCursor) return p.nextCursor;
      return undefined;
    },
  });

  // Compute backup state strictly from the latest workspace responses (M6 — never sticky).
  const latestSessionsPage = sessionsQuery.data?.pages[0];
  const sidebarFromBackup = Boolean(
    channelFromBackup || latestSessionsPage?.fromBackup,
  );
  const sidebarBackupSeq = Math.max(
    channelFromBackup ? channelQuery.data?.seq ?? 0 : 0,
    latestSessionsPage?.fromBackup ? latestSessionsPage.seq : 0,
  );

  // M2: Only query folder.list after accountType is confirmed to be "user".
  const foldersQuery = useQuery({
    queryKey: ["folders", channelID],
    enabled: isConfirmedUser && !sidebarFromBackup,
    retry: shouldRetryTransientReadError,
    retryDelay: transientRetryDelay,
    queryFn: () => listFolders(),
  });

  const sessions = useMemo(() => {
    const pages = sessionsQuery.data?.pages ?? [];
    const seen = new Set<string>();
    const out: Session[] = [];
    for (const page of pages) {
      for (const s of page.data.items ?? []) {
        if (seen.has(s.id)) continue;
        seen.add(s.id);
        out.push(s);
      }
    }
    return out;
  }, [sessionsQuery.data]);
  const folders = useMemo(() => foldersQuery.data?.items ?? [], [foldersQuery.data]);

  // Reset to "all" if the selected folder disappears after a refresh or when entering backup/Bot mode.
  useEffect(() => {
    if (!isConfirmedUser || sidebarFromBackup) {
      if (activeFolder !== "all") setActiveFolder("all");
      return;
    }
    if (
      foldersQuery.isSuccess &&
      selectedFolderID !== undefined &&
      !folders.some((f) => f.folderID === selectedFolderID)
    ) {
      setActiveFolder("all");
    }
  }, [isConfirmedUser, sidebarFromBackup, activeFolder, foldersQuery.isSuccess, selectedFolderID, folders]);

  // M4: If route.sessionID is not in the loaded session pages (e.g. peer.resolve or deep link),
  // fetch it directly via GET /sessions/{sessionID} instead of getting stuck on empty state.
  const sessionInList = useMemo(
    () => (route.sessionID ? sessions.find((s) => s.id === route.sessionID) : undefined),
    [sessions, route.sessionID],
  );
  const directSessionQuery = useQuery({
    queryKey: ["session-detail", channelID, route.sessionID ?? ""],
    enabled: Boolean(route.sessionID && !sessionInList),
    staleTime: 15_000,
    retry: shouldRetryTransientReadError,
    retryDelay: transientRetryDelay,
    queryFn: ({ signal }) => fetchSessionDetail(route.sessionID!, signal),
  });

  const activeSession = sessionInList ?? directSessionQuery.data?.data;
  const activeSessionID = activeSession?.id ?? "";
  const activeSessionIsForum = Boolean(activeSession && getSessionTelegram(activeSession)?.isForum);

  // Auto-select the first session on initial entry when no explicit route.sessionID is provided and the initial list is non-empty.
  // Keep auto-selected sessions locked against implicit session.mark_read until the user explicitly interacts (Opus M1).
  const currentRouteScopeKey = route.sessionID
    ? `${channelID}:${route.sessionID}:${route.subsessionID ?? ""}`
    : "";
  const currentRouteFullKey = route.sessionID
    ? `${currentRouteScopeKey}:${route.messageID ?? ""}`
    : "";
  const [autoSelectedSession, setAutoSelectedSession] = useState<{
    channelID: string;
    sessionID: string;
  } | null>(null);
  const [explicitClickNav, setExplicitClickNav] = useState<{
    key: string;
    nonce: number;
  } | null>(null);
  const explicitClickNonceRef = useRef(0);
  const pendingClickTargetRef = useRef<string | null>(null);
  const mentionNavSeqRef = useRef(0);
  const cancelPendingMentionNav = useCallback(() => {
    mentionNavSeqRef.current += 1;
  }, []);
  const prevRouteStateRef = useRef<{ fullKey: string; seq: number }>({
    fullKey: currentRouteFullKey,
    seq: contextRouteSeq,
  });
  const unlockMarkRead = useCallback(() => {
    setAutoSelectedSession(null);
  }, []);
  const clearExplicitClickOpen = useCallback(() => {
    pendingClickTargetRef.current = null;
    setExplicitClickNav(null);
  }, []);
  const markExplicitClickOpen = useCallback(
    (sessionID: string, subsessionID?: string) => {
      const targetKey = `${channelID}:${sessionID}:${subsessionID ?? ""}`;
      const targetFullKey = `${targetKey}:`;
      const nextNonce = ++explicitClickNonceRef.current;
      pendingClickTargetRef.current =
        targetFullKey !== prevRouteStateRef.current.fullKey ? targetFullKey : null;
      setExplicitClickNav({ key: targetKey, nonce: nextNonce });
    },
    [channelID],
  );

  // Scope explicit-click authorization strictly to that single navigation: any external host route
  // transition (switching away/returning OR changing messageID within the same topic/session)
  // clears explicitClickNav so external deeplinks never inherit stale "click" status.
  useEffect(() => {
    const prev = prevRouteStateRef.current;
    if (prev.fullKey === currentRouteFullKey && prev.seq === contextRouteSeq) {
      return;
    }
    mentionNavSeqRef.current += 1;
    const seqDelta = contextRouteSeq - prev.seq;
    const matchedSinglePendingClick =
      pendingClickTargetRef.current !== null &&
      pendingClickTargetRef.current === currentRouteFullKey &&
      prev.fullKey !== currentRouteFullKey &&
      seqDelta <= 1;
    prevRouteStateRef.current = { fullKey: currentRouteFullKey, seq: contextRouteSeq };
    if (matchedSinglePendingClick) {
      pendingClickTargetRef.current = null;
      return;
    }
    pendingClickTargetRef.current = null;
    setExplicitClickNav(null);
  }, [currentRouteFullKey, contextRouteSeq]);

  const autoSelectedChannelRef = useRef<string | null>(null);
  const sessionSidebarScrollTopRef = useRef(0);
  useEffect(() => {
    sessionSidebarScrollTopRef.current = 0;
    mentionNavSeqRef.current += 1;
  }, [channelID]);
  useEffect(() => {
    if (route.sessionID) {
      autoSelectedChannelRef.current = channelID;
      return;
    }
    if (autoSelectedChannelRef.current === channelID) return;
    if (!accountType || !sessionsQuery.isSuccess) return;
    autoSelectedChannelRef.current = channelID;
    if (sessions.length === 0) return;
    const nonArchived = sessions.filter((s) => !getSessionTelegram(s)?.archived);
    const pinned = nonArchived
      .filter((s) => Boolean(getSessionTelegram(s)?.pinned))
      .sort(
        (a, b) =>
          (getSessionTelegram(a)?.pinnedOrder ?? 0) - (getSessionTelegram(b)?.pinnedOrder ?? 0),
      );
    const first = pinned[0] ?? nonArchived[0] ?? sessions[0];
    if (!first) return;
    setAutoSelectedSession({ channelID, sessionID: first.id });
    setRoute(buildSessionRoute(first.id), { replace: true });
  }, [channelID, route.sessionID, accountType, sessionsQuery.isSuccess, sessions, setRoute]);

  useEffect(() => {
    if (!autoSelectedSession) return;
    if (
      autoSelectedSession.channelID !== channelID ||
      (route.sessionID && route.sessionID !== autoSelectedSession.sessionID) ||
      Boolean(route.subsessionID) ||
      Boolean(route.messageID)
    ) {
      setAutoSelectedSession(null);
    }
  }, [autoSelectedSession, channelID, route.sessionID, route.subsessionID, route.messageID]);

  // Global reconnectEpoch (S-3 + R2-1): increments ONLY when connectionState transitions from non-connected
  // to "connected" so avatars remount without bulk-touching per-user override epochs. Also reconciles
  // sessions, refreshes the active session's messages (so pre-connect tail holes fill immediately),
  // and retries errored queries on reconnect.
  const [reconnectEpoch, setReconnectEpoch] = useState(0);
  const prevConnectionRef = useRef<{ channelID: string; state?: ConnectionState }>({
    channelID,
    state: undefined,
  });
  const activeRouteSessionIDRef = useRef(route.sessionID);
  activeRouteSessionIDRef.current = route.sessionID;
  const connectionState = chTg?.connectionState;
  useEffect(() => {
    const prev = prevConnectionRef.current;
    prevConnectionRef.current = { channelID, state: connectionState };
    if (
      prev.channelID === channelID &&
      prev.state &&
      prev.state !== "connected" &&
      connectionState === "connected"
    ) {
      setReconnectEpoch((n) => n + 1);
      refreshLive(queryClient, { queryKey: ["sessions", channelID] });
      const activeSid = activeRouteSessionIDRef.current;
      if (activeSid) {
        refreshLive(queryClient, { queryKey: ["messages", channelID, activeSid] });
      }
      void queryClient.refetchQueries({
        predicate: (q) => q.state.status === "error",
      });
    }
  }, [channelID, connectionState, queryClient]);

  // Low-frequency reconciliation (SPEC §2.4 MF-9): 60s interval when visible & connected + visibilitychange -> visible.
  useEffect(() => {
    if (sidebarFromBackup || connectionState !== "connected") return;
    const id = window.setInterval(() => {
      if (typeof document !== "undefined" && document.visibilityState !== "visible") return;
      refreshLive(queryClient, { queryKey: ["sessions", channelID] });
    }, 60_000);
    return () => window.clearInterval(id);
  }, [queryClient, channelID, sidebarFromBackup, connectionState]);

  useEffect(() => {
    if (typeof document === "undefined") return;
    const onVisibilityChange = () => {
      if (document.visibilityState === "visible" && !sidebarFromBackup) {
        refreshLive(queryClient, { queryKey: ["sessions", channelID] });
      }
    };
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => document.removeEventListener("visibilitychange", onVisibilityChange);
  }, [queryClient, channelID, sidebarFromBackup]);

  // M5: Subscribe to Morning host live events so new messages & empty Bot inbound sessions appear immediately,
  // including when events arrive while the initial GET is still in-flight (refreshLive).
  // SPEC §2.4 (MF-9 & R2-4): Patch known sessions in-place instead of triggering 96 KB GET /sessions storms;
  // keep coalesced scheduleSessionsRefresh() strictly for unknown sessions, metadata/folder-membership changes,
  // or when a server-side folder filter is active.
  const sessionsRefreshTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const scheduleSessionsRefresh = useCallback(() => {
    if (sessionsRefreshTimerRef.current !== null) return;
    sessionsRefreshTimerRef.current = setTimeout(() => {
      sessionsRefreshTimerRef.current = null;
      refreshLive(queryClient, { queryKey: ["sessions", channelID] });
    }, 500);
  }, [queryClient, channelID]);

  useEffect(() => {
    return () => {
      if (sessionsRefreshTimerRef.current !== null) {
        clearTimeout(sessionsRefreshTimerRef.current);
        sessionsRefreshTimerRef.current = null;
      }
    };
  }, []);

  const refreshWorkspace = useCallback(() => {
    if (sessionsRefreshTimerRef.current !== null) {
      clearTimeout(sessionsRefreshTimerRef.current);
      sessionsRefreshTimerRef.current = null;
    }
    refreshLive(queryClient, { queryKey: ["channel", channelID] });
    refreshLive(queryClient, { queryKey: ["sessions", channelID] });
    if (isConfirmedUser) {
      refreshLive(queryClient, { queryKey: ["folders", channelID] });
    }
    if (route.sessionID) {
      refreshLive(queryClient, { queryKey: ["messages", channelID, route.sessionID] });
      refreshLive(queryClient, { queryKey: ["session-detail", channelID, route.sessionID] });
      refreshLive(queryClient, { queryKey: ["topics", channelID, route.sessionID] });
      refreshLive(queryClient, { queryKey: ["pinned-messages", channelID, route.sessionID] });
      refreshLive(queryClient, { queryKey: ["peer-profile", channelID, route.sessionID] });
      refreshLive(queryClient, { queryKey: ["online-count", channelID, route.sessionID] });
      refreshLive(queryClient, { queryKey: ["shared-counts", channelID, route.sessionID] });
      refreshLive(queryClient, { queryKey: ["shared-media", channelID, route.sessionID] });
    }
  }, [queryClient, channelID, isConfirmedUser, route.sessionID]);

  useHostEvents({
    onEvent: (event) => {
      if (event.channelID && event.channelID !== channelID) return;
      if (
        event.type === "message.created" ||
        event.type === "message.updated" ||
        event.type === "message.deleted" ||
        event.type === "message.removed"
      ) {
        const nestedMsg =
          event.data && typeof event.data.message === "object" && event.data.message !== null
            ? (event.data.message as Record<string, unknown>)
            : undefined;
        const evtSessionID =
          event.sessionID ||
          (typeof event.data?.sessionID === "string" && event.data.sessionID
            ? event.data.sessionID
            : undefined) ||
          (typeof nestedMsg?.sessionID === "string" && nestedMsg.sessionID
            ? nestedMsg.sessionID
            : undefined);
        const extracted = extractEventMessage(event.data, evtSessionID);
        const evtMsg = extracted?.message;
        const sessionKnown = Boolean(
          evtSessionID && isSessionKnownInCache(queryClient, channelID, evtSessionID),
        );
        const hasActiveFolderFilter = selectedFolderID !== undefined;

        if (event.type === "message.created") {
          if (sessionKnown && evtSessionID) {
            patchSessionOnMessageCreated(queryClient, {
              channelID,
              sessionID: evtSessionID,
              message: evtMsg,
              isConfirmedUser,
            });
            if (hasActiveFolderFilter) {
              scheduleSessionsRefresh();
            }
          } else {
            scheduleSessionsRefresh();
          }
          // SPEC v3.0-r3 §3.2 (N7): Patch active message cache directly in place with 0 GET /messages refetches!
          if (evtSessionID && evtMsg) {
            patchMessagesOnCreated(queryClient, {
              channelID,
              sessionID: evtSessionID,
              subsessionID: evtMsg.subsessionID,
              message: evtMsg,
            });
          } else if (route.sessionID && (!evtSessionID || evtSessionID === route.sessionID)) {
            refreshLive(queryClient, { queryKey: ["messages", channelID, route.sessionID] });
          }
        } else if (event.type === "message.updated") {
          if (sessionKnown && evtSessionID && evtMsg) {
            patchSessionOnMessageUpdated(queryClient, {
              channelID,
              sessionID: evtSessionID,
              message: evtMsg,
            });
          }
          if (evtSessionID && extracted) {
            patchMessagesOnUpdated(queryClient, {
              channelID,
              sessionID: evtSessionID,
              message: extracted.message,
              isFull: extracted.isFull,
            });
          } else if (route.sessionID && (!evtSessionID || evtSessionID === route.sessionID)) {
            refreshLive(queryClient, { queryKey: ["messages", channelID, route.sessionID] });
          }
        } else if (event.type === "message.deleted" || event.type === "message.removed") {
          const removedIDs = extractRemovedEventMessageIDs(event.data);
          if (sessionKnown && evtSessionID && removedIDs.length > 0) {
            patchSessionOnMessageRemoved(queryClient, {
              channelID,
              sessionID: evtSessionID,
              messageIDs: removedIDs,
            });
          }
          if (evtSessionID && removedIDs.length > 0) {
            patchMessagesOnRemoved(queryClient, {
              channelID,
              sessionID: evtSessionID,
              messageIDs: removedIDs,
            });
          } else if (route.sessionID && (!evtSessionID || evtSessionID === route.sessionID)) {
            refreshLive(queryClient, { queryKey: ["messages", channelID, route.sessionID] });
          }
        }
        // Known-session message.updated / message.deleted / message.removed NEVER trigger scheduleSessionsRefresh().

        // SPEC §3.2 #5: Only live-refetch shared-counts / shared-media while Inspector is open; otherwise mark stale.
        if (route.sessionID && (!evtSessionID || evtSessionID === route.sessionID)) {
          if (inspectorLayout.inspectorOpen) {
            refreshLive(queryClient, { queryKey: ["shared-counts", channelID, route.sessionID] });
            refreshLive(queryClient, { queryKey: ["shared-media", channelID, route.sessionID] });
          } else {
            void queryClient.invalidateQueries({
              queryKey: ["shared-counts", channelID, route.sessionID],
              refetchType: "none",
            });
            void queryClient.invalidateQueries({
              queryKey: ["shared-media", channelID, route.sessionID],
              refetchType: "none",
            });
          }
          if (!sessionKnown) {
            refreshLive(queryClient, { queryKey: ["session-detail", channelID, route.sessionID] });
          }
          if (activeSessionIsForum) {
            refreshLive(queryClient, { queryKey: ["topics", channelID, route.sessionID] });
          }
        }
      } else if (event.type === "telegram.session_state.updated") {
        const data = event.data ?? {};
        const changed = Array.isArray(data.changed)
          ? data.changed.filter((c): c is SessionStateChangeKind => typeof c === "string")
          : [];
        const targetSessionID =
          typeof data.sessionID === "string" && data.sessionID ? data.sessionID : event.sessionID;
        const targetPeerID =
          typeof data.peerID === "string" && data.peerID ? data.peerID : targetSessionID;
        const hasChange = (kind: SessionStateChangeKind) =>
          changed.length === 0 || changed.includes(kind);
        const hasListMutation =
          changed.length === 0 ||
          changed.some(
            (c) =>
              c === "mute" ||
              c === "block" ||
              c === "membership" ||
              c === "profile" ||
              c === "pin" ||
              (c as string) === "archive",
          );
        const hasReadInbox = hasChange("read_inbox");
        const evtSubsessionID =
          typeof data.subsessionID === "string" ? data.subsessionID : undefined;
        const evtReadInboxMaxID =
          typeof data.readInboxMaxID === "number" ? data.readInboxMaxID : undefined;
        const evtUnreadCount =
          typeof data.unreadCount === "number" ? data.unreadCount : undefined;
        const evtTopicReadInboxMaxID =
          typeof data.topicReadInboxMaxID === "number" ? data.topicReadInboxMaxID : undefined;
        const evtTopicUnreadCount =
          typeof data.topicUnreadCount === "number" ? data.topicUnreadCount : undefined;
        const hasReadInboxPayload =
          evtReadInboxMaxID !== undefined ||
          evtUnreadCount !== undefined ||
          evtTopicReadInboxMaxID !== undefined ||
          evtTopicUnreadCount !== undefined;

        if (hasReadInbox && targetSessionID && hasReadInboxPayload) {
          applyReadInboxToCache(queryClient, {
            channelID,
            sessionID: targetSessionID,
            subsessionID: evtSubsessionID,
            readInboxMaxID: evtReadInboxMaxID,
            unreadCount: evtUnreadCount,
            topicReadInboxMaxID: evtTopicReadInboxMaxID,
            topicUnreadCount: evtTopicUnreadCount,
          });
        }

        const sessionKnown = Boolean(
          targetSessionID && isSessionKnownInCache(queryClient, channelID, targetSessionID),
        );
        const hasActiveFolderFilter = selectedFolderID !== undefined;

        if (hasListMutation) {
          scheduleSessionsRefresh();
        } else if (hasReadInbox && (!sessionKnown || hasActiveFolderFilter)) {
          scheduleSessionsRefresh();
        }

        const needsDetailRefresh =
          hasListMutation ||
          hasChange("read_outbox") ||
          (hasReadInbox && !hasReadInboxPayload);
        if (needsDetailRefresh) {
          const detailTargetID = targetSessionID || targetPeerID;
          if (detailTargetID) {
            refreshLive(queryClient, { queryKey: ["session-detail", channelID, detailTargetID] });
            if (hasReadInbox && !hasReadInboxPayload) {
              refreshLive(queryClient, { queryKey: ["topics", channelID, detailTargetID] });
            }
          } else {
            refreshLive(queryClient, { queryKey: ["session-detail", channelID] });
            if (hasReadInbox && !hasReadInboxPayload) {
              refreshLive(queryClient, { queryKey: ["topics", channelID] });
            }
          }
        }
        if (hasChange("pin")) {
          if (targetSessionID) {
            refreshLive(queryClient, { queryKey: ["pinned-messages", channelID, targetSessionID] });
          } else {
            refreshLive(queryClient, { queryKey: ["pinned-messages", channelID] });
          }
        }
        if (hasChange("profile") || hasChange("mute") || hasChange("block") || hasChange("membership")) {
          if (targetPeerID) {
            refreshLive(queryClient, { queryKey: ["peer-profile", channelID, targetPeerID] });
          } else {
            refreshLive(queryClient, { queryKey: ["peer-profile", channelID] });
          }
        }
        if (hasChange("membership") || hasChange("profile")) {
          if (targetSessionID) {
            refreshLive(queryClient, { queryKey: ["online-count", channelID, targetSessionID] });
          } else {
            refreshLive(queryClient, { queryKey: ["online-count", channelID] });
          }
        }
        // SPEC v3 §1.4.5 (M15): Refresh active session messages when gap/tooLong/silent-history writes occur.
        if (
          changed.includes("history") &&
          route.sessionID &&
          (!targetSessionID || targetSessionID === route.sessionID)
        ) {
          refreshLive(queryClient, { queryKey: ["messages", channelID, route.sessionID] });
        }
      } else if (event.type === "channel.updated") {
        refreshLive(queryClient, { queryKey: ["channel", channelID] });
        refreshLive(queryClient, { queryKey: ["sessions", channelID] });
        if (isConfirmedUser) {
          refreshLive(queryClient, { queryKey: ["folders", channelID] });
        }
      }
    },
    onResync: () => {
      refreshWorkspace();
    },
  });

  // Forum topic tree state: automatically enters level-2 topics when a Forum supergroup is selected
  const [forumTreeSessionID, setForumTreeSessionID] = useState<string | null>(null);
  const [openDetailsSeq, setOpenDetailsSeq] = useState(0);
  const [leftSearch, setLeftSearch] = useState<{
    open: boolean;
    scopeSessionID: string | null;
    query: string;
    focusSeq: number;
    initialPinned: boolean;
    presetSeq: number;
  }>({ open: false, scopeSessionID: null, query: "", focusSeq: 0, initialPinned: false, presetSeq: 0 });
  const [externalJumpRequest, setExternalJumpRequest] = useState<{
    sessionID: string;
    subsessionID?: string;
    messageID: string;
    seq: number;
  } | null>(null);
  const [draftsByKey, setDraftsByKey] = useState<Record<string, string>>({});
  const handleDraftChange = useCallback((draftKey: string, value: string) => {
    setDraftsByKey((prev) => {
      if ((prev[draftKey] ?? "") === value) return prev;
      if (!value) {
        const next = { ...prev };
        delete next[draftKey];
        return next;
      }
      return { ...prev, [draftKey]: value };
    });
  }, []);
  // SPEC v3 §3.3 (1A): Depend on scalar activeSessionID (not activeSession object reference)
  // so incoming messages in a forum never bounce the sidebar back from the chat list into topics.
  useEffect(() => {
    if (activeSessionIsForum && activeSessionID) {
      setForumTreeSessionID(activeSessionID);
    } else if (!route.sessionID) {
      setForumTreeSessionID(null);
    }
  }, [activeSessionIsForum, activeSessionID, route.sessionID]);

  const forumSession = useMemo(() => {
    if (!forumTreeSessionID) return undefined;
    return (
      sessions.find((s) => s.id === forumTreeSessionID) ??
      (activeSession?.id === forumTreeSessionID ? activeSession : undefined)
    );
  }, [sessions, forumTreeSessionID, activeSession]);

  const effectiveForumSession = useMemo(
    () => forumSession ?? (activeSessionIsForum ? activeSession : undefined),
    [forumSession, activeSessionIsForum, activeSession],
  );

  const topicsQuery = useQuery({
    queryKey: ["topics", channelID, effectiveForumSession?.id ?? ""],
    enabled: Boolean(effectiveForumSession && !sidebarFromBackup),
    retry: shouldRetryTransientReadError,
    retryDelay: transientRetryDelay,
    queryFn: () => listTopics(effectiveForumSession!.id),
  });
  const topics = useMemo(() => topicsQuery.data?.items ?? [], [topicsQuery.data]);
  const activeTopic = useMemo(() => {
    if (!activeSessionIsForum) return undefined;
    return findForumTopic(topics, route.subsessionID);
  }, [activeSessionIsForum, route.subsessionID, topics]);
  const activeTopicPending = Boolean(
    activeSessionIsForum &&
      !sidebarFromBackup &&
      !activeTopic &&
      (topicsQuery.isPending || topicsQuery.isFetching),
  );

  // Empty/overview header when no session is selected (includes manual refresh action, M5)
  useEffect(() => {
    if (activeSession) return;
    const badges: MorningViewHeaderBadge[] = [];
    if (isBot) {
      badges.push({
        tone: "neutral",
        label: copy.accountBot,
      });
    }
    if (sidebarFromBackup) {
      badges.push({ tone: "warning", icon: "cloud-off", label: copy.backupBadge });
    }
    const title =
      isConfirmedUser && sidebarTab === "directory"
        ? copy.tabDirectory
        : globalSearchForced || globalSearchQuery.trim()
          ? copy.tabSearch
          : "";
    setHeader({
      title,
      badges,
      actions: [{ id: "refresh", label: copy.actionRefresh, icon: "refresh" }],
      subnav: true,
    });
  }, [
    activeSession,
    isBot,
    isConfirmedUser,
    sidebarTab,
    globalSearchForced,
    globalSearchQuery,
    sidebarFromBackup,
    copy,
    setHeader,
  ]);

  useHostActions((ev) => {
    if (activeSession) return;
    if (ev.kind === "action" && ev.id === "refresh") {
      refreshWorkspace();
    }
  });

  const closeOverlaySubnav = useCallback(() => {
    if (!subnavDocked && subnavOpen) {
      if (splitPaneRef.current?.setSidebarOpen) splitPaneRef.current.setSidebarOpen(false);
      else setSubnavOpen(false);
    }
  }, [subnavDocked, subnavOpen, setSubnavOpen]);

  const ensureSubnavVisible = useCallback(() => {
    if (!subnavOpen) {
      if (splitPaneRef.current?.setSidebarOpen) splitPaneRef.current.setSidebarOpen(true);
      setSubnavOpen(true);
    }
  }, [subnavOpen, setSubnavOpen]);

  const closeInspectorForSearch = inspectorLayout.closeInspector;
  const openLeftSearch = useCallback(
    (targetSessionID?: string, toggleIfSame = false, opts?: { initialPinned?: boolean }) => {
      if (targetSessionID) {
        let closing = false;
        const wantPinned = Boolean(opts?.initialPinned);
        setLeftSearch((prev) => {
          if (toggleIfSame && !wantPinned && prev.open && prev.scopeSessionID === targetSessionID) {
            closing = true;
            return {
              open: false,
              scopeSessionID: null,
              query: "",
              focusSeq: prev.focusSeq,
              initialPinned: false,
              presetSeq: prev.presetSeq,
            };
          }
          return {
            open: true,
            scopeSessionID: targetSessionID,
            query: wantPinned ? "" : prev.scopeSessionID === targetSessionID ? prev.query : "",
            focusSeq: prev.focusSeq + 1,
            initialPinned: wantPinned,
            presetSeq: prev.presetSeq + 1,
          };
        });
        if (!closing) {
          // D-22: Opening search automatically closes Inspector & Comments Drawer so main stream is unobstructed.
          closeInspectorForSearch();
          setSidebarTab("chats");
          setGlobalSearchForced(false);
          ensureSubnavVisible();
        }
        return;
      }
      if (isConfirmedUser) {
        closeInspectorForSearch();
        ensureSubnavVisible();
        setSidebarTab("chats");
        setGlobalSearchForced(true);
        requestAnimationFrame(() => globalSearchInputRef.current?.focus());
      }
    },
    [closeInspectorForSearch, ensureSubnavVisible, isConfirmedUser],
  );

  // Global Cmd+F / Ctrl+F shortcut activates Left-Column In-Chat Search (SPEC §1.3 & §5.3).
  useEffect(() => {
    const onKeyDown = (ev: KeyboardEvent) => {
      if ((ev.metaKey || ev.ctrlKey) && !ev.altKey && ev.key.toLowerCase() === "f") {
        ev.preventDefault();
        openLeftSearch(activeSession?.id, false);
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [openLeftSearch, activeSession?.id]);

  const scopedSearchSession = useMemo(() => {
    if (!leftSearch.open || !leftSearch.scopeSessionID) return undefined;
    if (activeSession && activeSession.id === leftSearch.scopeSessionID) return activeSession;
    return sessions.find((s) => s.id === leftSearch.scopeSessionID);
  }, [leftSearch.open, leftSearch.scopeSessionID, activeSession, sessions]);

  const handleSelectSession = (session: Session) => {
    mentionNavSeqRef.current += 1;
    unlockMarkRead();
    markExplicitClickOpen(session.id);
    setExternalJumpRequest(null);
    const isForum = Boolean(getSessionTelegram(session)?.isForum);
    if (isForum) {
      setForumTreeSessionID(session.id);
    } else {
      setForumTreeSessionID(null);
    }
    setLeftSearch((prev) =>
      prev.open && prev.scopeSessionID !== session.id
        ? {
            open: false,
            scopeSessionID: null,
            query: "",
            focusSeq: prev.focusSeq,
            initialPinned: false,
            presetSeq: prev.presetSeq,
          }
        : prev,
    );
    setRoute(buildSessionRoute(session.id), { replace: false });
    if (!isForum) closeOverlaySubnav();
  };

  const handleSelectTopic = (subsessionID: string) => {
    if (!forumSession) return;
    mentionNavSeqRef.current += 1;
    unlockMarkRead();
    markExplicitClickOpen(forumSession.id, subsessionID || undefined);
    setExternalJumpRequest(null);
    setRoute(buildSessionRoute(forumSession.id, { subsessionID: subsessionID || undefined }), {
      replace: false,
    });
    closeOverlaySubnav();
  };

  const handleSelectMode = (nextMode: Exclude<NavMode, "search">) => {
    if (!isConfirmedUser && nextMode !== "chats") return;
    setForumTreeSessionID(null);
    setLeftSearch((prev) =>
      prev.open
        ? {
            open: false,
            scopeSessionID: null,
            query: "",
            focusSeq: prev.focusSeq,
            initialPinned: false,
            presetSeq: prev.presetSeq,
          }
        : prev,
    );
    setGlobalSearchForced(false);
    if (nextMode === "directory") {
      setGlobalSearchQuery("");
    }
    setSidebarTab(nextMode);
  };

  const effectiveSidebarTab: "chats" | "directory" = isConfirmedUser ? sidebarTab : "chats";
  const isInChatSearchOpen = Boolean(leftSearch.open && scopedSearchSession);
  const showingInlineGlobalSearch =
    !isInChatSearchOpen &&
    effectiveSidebarTab === "chats" &&
    (globalSearchForced || globalSearchQuery.trim().length > 0);
  const showForumTopicTree =
    !isInChatSearchOpen &&
    !showingInlineGlobalSearch &&
    effectiveSidebarTab === "chats" &&
    Boolean(forumSession);
  const canUserOnlineWrite = isUserUpstreamWritable({
    accountType,
    channel,
    fromBackup: sidebarFromBackup,
    canWrite,
  });

  const sessionsRef = useRef<readonly Session[]>(sessions);
  sessionsRef.current = sessions;

  const handleOpenBotScope = useCallback(() => {
    setInspectorViewMode("account");
    inspectorLayout.openInspector();
  }, [inspectorLayout]);

  const handleOpenMention = useCallback(
    async (rawUsername: string, messageID?: string) => {
      const cleanUsername = rawUsername.trim().replace(/^@+/, "");
      if (!cleanUsername) return;
      const reqSeq = ++mentionNavSeqRef.current;
      const startRouteSeq = getContextRouteSeq();
      const lower = cleanUsername.toLowerCase();

      const localMatch = sessionsRef.current.find((s) =>
        getSessionUsernames(s).some((u) => u.toLowerCase() === lower),
      );
      if (localMatch) {
        unlockMarkRead();
        if (messageID) {
          clearExplicitClickOpen();
          setExternalJumpRequest((prev) => ({
            sessionID: localMatch.id,
            messageID,
            seq: (prev?.seq ?? 0) + 1,
          }));
        } else {
          markExplicitClickOpen(localMatch.id);
          setExternalJumpRequest(null);
        }
        setForumTreeSessionID(null);
        setRoute(
          buildSessionRoute(localMatch.id, messageID ? { messageID } : undefined),
          { replace: false },
        );
        closeOverlaySubnav();
        return;
      }

      const readOnlyWorkspace = !canWrite || sidebarFromBackup;
      if (isConfirmedUser && !readOnlyWorkspace) {
        try {
          const resolved = await resolvePeer(`@${cleanUsername}`);
          if (mentionNavSeqRef.current !== reqSeq || getContextRouteSeq() !== startRouteSeq) return;
          if (!resolved?.sessionID) {
            void toast.error(copy.errPeerResolve);
            return;
          }
          if (resolved.session) {
            queryClient.setQueryData(["session-detail", channelID, resolved.sessionID], {
              data: resolved.session,
              fromBackup: false,
              seq: Date.now(),
            });
          } else {
            void queryClient.invalidateQueries({
              queryKey: ["session-detail", channelID, resolved.sessionID],
            });
          }
          const targetMessageID = messageID || resolved.messageID;
          unlockMarkRead();
          if (targetMessageID) {
            clearExplicitClickOpen();
            setExternalJumpRequest((prev) => ({
              sessionID: resolved.sessionID,
              messageID: targetMessageID,
              seq: (prev?.seq ?? 0) + 1,
            }));
          } else {
            markExplicitClickOpen(resolved.sessionID);
            setExternalJumpRequest(null);
          }
          setForumTreeSessionID(null);
          setRoute(
            buildSessionRoute(
              resolved.sessionID,
              targetMessageID ? { messageID: targetMessageID } : undefined,
            ),
            { replace: false },
          );
          closeOverlaySubnav();
        } catch (err) {
          if (mentionNavSeqRef.current !== reqSeq || getContextRouteSeq() !== startRouteSeq) return;
          void toast.error(err instanceof Error ? err.message : copy.errPeerResolve);
        }
        return;
      }

      const externalUrl = messageID
        ? `https://t.me/${cleanUsername}/${messageID}`
        : `https://t.me/${cleanUsername}`;
      void openExternal(externalUrl);
    },
    [
      unlockMarkRead,
      clearExplicitClickOpen,
      markExplicitClickOpen,
      setRoute,
      closeOverlaySubnav,
      canWrite,
      sidebarFromBackup,
      isConfirmedUser,
      queryClient,
      channelID,
      toast,
      copy.errPeerResolve,
      openExternal,
      getContextRouteSeq,
    ],
  );

  const handleOpenMentionClick = useCallback(
    (username: string) => {
      void handleOpenMention(username);
    },
    [handleOpenMention],
  );

  const handleOpenTelegramLink = useCallback(
    (url: string): boolean => {
      const parsed = parseTelegramLink(url);
      if (!parsed) return false;
      if (parsed.kind === "private_channel") {
        mentionNavSeqRef.current += 1;
        unlockMarkRead();
        clearExplicitClickOpen();
        setForumTreeSessionID(null);
        setExternalJumpRequest((prev) => ({
          sessionID: parsed.sessionID,
          messageID: parsed.messageID,
          seq: (prev?.seq ?? 0) + 1,
        }));
        setRoute(buildSessionRoute(parsed.sessionID, { messageID: parsed.messageID }), {
          replace: false,
        });
        closeOverlaySubnav();
        return true;
      }
      void handleOpenMention(parsed.username, parsed.messageID);
      return true;
    },
    [unlockMarkRead, clearExplicitClickOpen, setRoute, closeOverlaySubnav, handleOpenMention],
  );

  const presenceEnabled = isConfirmedUser && !sidebarFromBackup && chTg?.connectionState === "connected";
  const dmSessionPeerIDs = useMemo(() => {
    if (!presenceEnabled) return [];
    const ids: string[] = [];
    for (const s of sessions) {
      if (getSessionTelegram(s)?.chatType === "private") {
        ids.push(s.contactID || s.id);
      }
    }
    return ids;
  }, [presenceEnabled, sessions]);

  return (
    <AvatarOverridesProvider channelID={channelID} reconnectEpoch={reconnectEpoch}>
      <PresenceProvider
        channelID={channelID}
        enabled={presenceEnabled}
        baseUserIDs={dmSessionPeerIDs}
      >
      <div
        ref={workspaceRef}
        data-testid="telegram-workspace"
        data-viewport-tier={inspectorLayout.viewportTier}
        className="relative h-full w-full"
      >
        <mk-split-pane
          ref={splitPaneRef}
          sidebarWidth={isInChatSearchOpen ? "320px" : "280px"}
          minSidebarWidth={256}
          maxSidebarWidth={380}
          resizable
          syncSubnav={true}
          className="h-full w-full bg-background text-foreground"
        >
      <aside
        slot="sidebar"
        aria-label={copy.tabChats}
        className="tg-surface flex h-full min-h-0 flex-col border-r border-border text-foreground"
      >
        {/* Prototype .seg flat 2-Tab switch: 会话 | 通讯录 (strictly confirmed User only) */}
        {isConfirmedUser && !showForumTopicTree && !isInChatSearchOpen && (
          <div
            role="tablist"
            data-testid="user-mode-tabs"
            aria-label={copy.tabChats}
            className="flex h-9 shrink-0 items-center gap-0.5 border-b border-border-subtle px-2"
          >
            {(
              [
                { id: "chats", label: copy.tabChats },
                { id: "directory", label: copy.tabDirectory },
              ] as const
            ).map((tab) => {
              const active = effectiveSidebarTab === tab.id;
              return (
                <button
                  key={tab.id}
                  type="button"
                  role="tab"
                  aria-selected={active}
                  onClick={() => handleSelectMode(tab.id)}
                  className={`h-[26px] flex-1 rounded-control text-xs font-medium transition-colors ${
                    active
                      ? "bg-selected text-foreground"
                      : "bg-transparent text-muted-foreground hover:bg-hover hover:text-foreground"
                  }`}
                >
                  {tab.label}
                </button>
              );
            })}
          </div>
        )}

        {isInChatSearchOpen ? (
          <SearchSidebar
            controlledQuery={leftSearch.query}
            onQueryChange={(nextQuery) =>
              setLeftSearch((prev) => ({ ...prev, query: nextQuery }))
            }
            scopeSession={scopedSearchSession}
            scopeSubsessionID={
              scopedSearchSession && scopedSearchSession.id === activeSession?.id
                ? route.subsessionID
                : undefined
            }
            topics={topics}
            sessions={sessions}
            channel={channel}
            accountType={accountType}
            fromBackup={sidebarFromBackup}
            canWrite={canWrite}
            focusSeq={leftSearch.focusSeq}
            initialPinned={leftSearch.initialPinned}
            presetSeq={leftSearch.presetSeq}
            onRemoveScope={() => {
              const carryQuery = leftSearch.query;
              setLeftSearch((prev) => ({
                open: false,
                scopeSessionID: null,
                query: "",
                focusSeq: prev.focusSeq,
                initialPinned: false,
                presetSeq: prev.presetSeq,
              }));
              setForumTreeSessionID(null);
              setSidebarTab("chats");
              setGlobalSearchQuery(carryQuery);
              setGlobalSearchForced(true);
              requestAnimationFrame(() => globalSearchInputRef.current?.focus());
            }}
            onExit={() =>
              setLeftSearch((prev) => ({
                open: false,
                scopeSessionID: null,
                query: "",
                focusSeq: prev.focusSeq,
                initialPinned: false,
                presetSeq: prev.presetSeq,
              }))
            }
            onSelectInChatHit={(mid, subID) => {
              const targetSessionID = scopedSearchSession?.id ?? activeSession?.id;
              if (!targetSessionID) return;
              mentionNavSeqRef.current += 1;
              unlockMarkRead();
              clearExplicitClickOpen();
              setExternalJumpRequest((prev) => ({
                sessionID: targetSessionID,
                subsessionID: subID || undefined,
                messageID: mid,
                seq: (prev?.seq ?? 0) + 1,
              }));
              setRoute(
                buildSessionRoute(targetSessionID, {
                  subsessionID: subID || undefined,
                  messageID: mid,
                }),
                { replace: false },
              );
              closeOverlaySubnav();
            }}
            onSelectResult={(sid, mid, subID) => {
              mentionNavSeqRef.current += 1;
              unlockMarkRead();
              clearExplicitClickOpen();
              setLeftSearch((prev) => ({
                open: false,
                scopeSessionID: null,
                query: "",
                focusSeq: prev.focusSeq,
                initialPinned: false,
                presetSeq: prev.presetSeq,
              }));
              setForumTreeSessionID(null);
              setExternalJumpRequest((prev) => ({
                sessionID: sid,
                subsessionID: subID || undefined,
                messageID: mid,
                seq: (prev?.seq ?? 0) + 1,
              }));
              setRoute(
                buildSessionRoute(sid, { subsessionID: subID || undefined, messageID: mid }),
                { replace: false },
              );
              closeOverlaySubnav();
            }}
            onOpenSession={(sid, mid) => {
              mentionNavSeqRef.current += 1;
              unlockMarkRead();
              if (mid) {
                clearExplicitClickOpen();
              } else {
                markExplicitClickOpen(sid);
                setExternalJumpRequest(null);
              }
              setLeftSearch((prev) => ({
                open: false,
                scopeSessionID: null,
                query: "",
                focusSeq: prev.focusSeq,
                initialPinned: false,
                presetSeq: prev.presetSeq,
              }));
              setForumTreeSessionID(null);
              setRoute(buildSessionRoute(sid, mid ? { messageID: mid } : undefined), {
                replace: false,
              });
              closeOverlaySubnav();
            }}
          />
        ) : effectiveSidebarTab === "chats" ? (
          showForumTopicTree && forumSession ? (
            <TopicSidebar
              forumSession={forumSession}
              topics={topics}
              loading={topicsQuery.isPending}
              selectedSubsessionID={route.subsessionID}
              onBack={() => setForumTreeSessionID(null)}
              onSelectTopic={handleSelectTopic}
              onOpenDetails={() => {
                setInspectorViewMode("info");
                setOpenDetailsSeq((n) => n + 1);
              }}
            />
          ) : (
            <SessionSidebar
              accountType={accountType}
              sessions={sessions}
              folders={folders}
              activeFolder={activeFolder}
              serverFilteredFolderID={selectedFolderID}
              loading={sessionsQuery.isPending}
              directorySyncing={chTg?.directorySyncState === "syncing"}
              hasMore={sessionsQuery.hasNextPage}
              loadingMore={sessionsQuery.isFetchingNextPage}
              selectedSessionID={route.sessionID}
              searchQuery={globalSearchQuery}
              searchInputRef={globalSearchInputRef}
              onSearchQueryChange={(next) => {
                setGlobalSearchQuery(next);
                if (next.trim().length > 0) {
                  closeInspectorForSearch();
                } else {
                  setGlobalSearchForced(false);
                }
              }}
              onNewDirectChat={isConfirmedUser ? () => setNewDirectChatOpen(true) : undefined}
              onOpenBotScope={isBot ? handleOpenBotScope : undefined}
              onSelectFolder={setActiveFolder}
              onSelectSession={handleSelectSession}
              onLoadMore={() => void sessionsQuery.fetchNextPage()}
              initialScrollTop={sessionSidebarScrollTopRef.current}
              onScrollTopChange={(scrollTop) => {
                sessionSidebarScrollTopRef.current = scrollTop;
              }}
              renderGlobalSearchBody={
                showingInlineGlobalSearch
                  ? () => (
                      <GlobalSearchResults
                        query={globalSearchQuery}
                        sessions={sessions}
                        channel={channel}
                        accountType={accountType}
                        fromBackup={sidebarFromBackup}
                        canWrite={canWrite}
                        onSelectResult={(sid, mid, subID) => {
                          mentionNavSeqRef.current += 1;
                          unlockMarkRead();
                          clearExplicitClickOpen();
                          setGlobalSearchQuery("");
                          setGlobalSearchForced(false);
                          setForumTreeSessionID(null);
                          setExternalJumpRequest((prev) => ({
                            sessionID: sid,
                            subsessionID: subID || undefined,
                            messageID: mid,
                            seq: (prev?.seq ?? 0) + 1,
                          }));
                          setRoute(
                            buildSessionRoute(sid, {
                              subsessionID: subID || undefined,
                              messageID: mid,
                            }),
                            { replace: false },
                          );
                          closeOverlaySubnav();
                        }}
                        onOpenSession={(sid, mid) => {
                          mentionNavSeqRef.current += 1;
                          unlockMarkRead();
                          if (mid) {
                            clearExplicitClickOpen();
                          } else {
                            markExplicitClickOpen(sid);
                            setExternalJumpRequest(null);
                          }
                          setGlobalSearchQuery("");
                          setGlobalSearchForced(false);
                          setForumTreeSessionID(null);
                          setRoute(buildSessionRoute(sid, mid ? { messageID: mid } : undefined), {
                            replace: false,
                          });
                          closeOverlaySubnav();
                        }}
                      />
                    )
                  : undefined
              }
            />
          )
        ) : (
          <DirectorySidebar
            sessions={sessions}
            canWriteUpstream={canUserOnlineWrite}
            selectedSessionID={route.sessionID}
            onNewDirectChat={() => setNewDirectChatOpen(true)}
            onOpenSession={(sid, mid) => {
              mentionNavSeqRef.current += 1;
              unlockMarkRead();
              if (mid) {
                clearExplicitClickOpen();
              } else {
                markExplicitClickOpen(sid);
                setExternalJumpRequest(null);
              }
              setRoute(buildSessionRoute(sid, { messageID: mid }), { replace: false });
              closeOverlaySubnav();
            }}
          />
        )}
      </aside>

      <main className="relative flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-background">
        {activeSession ? (() => {
          const activeDraftKey = `${channelID}:${activeSession.id}:${route.subsessionID ?? ""}`;
          const isAutoSelectedActive = Boolean(
            autoSelectedSession &&
              autoSelectedSession.channelID === channelID &&
              autoSelectedSession.sessionID === activeSession.id &&
              !route.subsessionID &&
              !route.messageID,
          );
          const activeExternalJumpRequest =
            externalJumpRequest &&
            externalJumpRequest.sessionID === activeSession.id &&
            (externalJumpRequest.subsessionID ?? "") === (route.subsessionID ?? "")
              ? externalJumpRequest
              : null;
          const isExplicitClickActive =
            !isAutoSelectedActive && !route.messageID && explicitClickNav?.key === activeDraftKey;
          const sessionOpenSource: "auto" | "deeplink" | "click" = isAutoSelectedActive
            ? "auto"
            : isExplicitClickActive
              ? "click"
              : "deeplink";
          const explicitClickNonce = isExplicitClickActive ? explicitClickNav.nonce : 0;
          return (
            <ConversationView
              key={activeDraftKey}
              channel={channel}
              accountType={accountType}
              session={activeSession}
              sessions={sessions}
              topics={activeSessionIsForum ? topics : undefined}
              subsessionID={route.subsessionID}
              activeTopic={activeTopic}
              activeTopicPending={activeTopicPending}
              highlightedMessageID={route.messageID}
              allowAutoMarkRead={!isAutoSelectedActive}
              sessionOpenSource={sessionOpenSource}
              explicitClickNonce={explicitClickNonce}
              onUserInteract={unlockMarkRead}
              initialDraft={draftsByKey[activeDraftKey] ?? ""}
              onDraftChange={(val) => handleDraftChange(activeDraftKey, val)}
              channelFromBackup={Boolean(channelQuery.data?.fromBackup)}
              sidebarFromBackup={sidebarFromBackup}
              sidebarBackupSeq={sidebarBackupSeq}
              effectiveCanWrite={canWrite}
              inspectorOpen={inspectorLayout.inspectorOpen}
              inspectorViewMode={inspectorViewMode}
              inspectorLayoutMode={inspectorLayout.layoutMode}
              composerRightClearance={inspectorLayout.composerRightClearance}
              floatBottomClearance={inspectorLayout.floatBottomClearance}
              onOpenInspector={inspectorLayout.openInspector}
              onCloseInspector={inspectorLayout.closeInspector}
              onToggleInspector={inspectorLayout.toggleInspector}
              onSetInspectorViewMode={setInspectorViewMode}
              openDetailsSeq={openDetailsSeq}
              searchOpen={isInChatSearchOpen && leftSearch.scopeSessionID === activeSession.id}
              onToggleSearch={() => openLeftSearch(activeSession.id, true)}
              onOpenPinnedSearch={() => openLeftSearch(activeSession.id, false, { initialPinned: true })}
              externalJumpRequest={activeExternalJumpRequest}
              onExitTopic={() => {
                mentionNavSeqRef.current += 1;
                unlockMarkRead();
                markExplicitClickOpen(activeSession.id);
                setExternalJumpRequest(null);
                setForumTreeSessionID(activeSession.id);
                setRoute(buildSessionRoute(activeSession.id), { replace: false });
              }}
              onOpenSession={(sid, mid) => {
                mentionNavSeqRef.current += 1;
                unlockMarkRead();
                if (mid) {
                  clearExplicitClickOpen();
                } else {
                  markExplicitClickOpen(sid);
                  setExternalJumpRequest(null);
                }
                setForumTreeSessionID(null);
                setRoute(buildSessionRoute(sid, mid ? { messageID: mid } : undefined), { replace: false });
                closeOverlaySubnav();
              }}
              onOpenMention={handleOpenMentionClick}
              onOpenTelegramLink={handleOpenTelegramLink}
              onCancelPendingNavigation={cancelPendingMentionNav}
              onSelectSearchHit={(mid, subID) => {
                mentionNavSeqRef.current += 1;
                unlockMarkRead();
                clearExplicitClickOpen();
                setRoute(
                  buildSessionRoute(activeSession.id, {
                    subsessionID: subID || undefined,
                    messageID: mid,
                  }),
                  { replace: false },
                );
              }}
            />
          );
        })() : route.sessionID && directSessionQuery.isPending ? (
          <div className="flex flex-1 items-center justify-center p-8 text-xs text-muted-foreground">
            {copy.loading}
          </div>
        ) : route.sessionID && directSessionQuery.isError ? (
          <div
            role="alert"
            data-testid="direct-session-error"
            className="flex flex-1 flex-col items-center justify-center gap-3 p-8 text-center"
          >
            <p className="m-0 text-sm text-destructive">{copy.sessionLoadError}</p>
            <button
              type="button"
              onClick={() => void directSessionQuery.refetch()}
              className="inline-flex h-7 items-center rounded-control border border-input bg-background px-3 text-xs font-medium text-foreground hover:bg-muted"
            >
              {copy.actionRefresh}
            </button>
          </div>
        ) : (
          <div className="relative flex min-h-0 flex-1 overflow-hidden">
            <div className="flex min-h-0 min-w-0 flex-1 flex-col">
              <StatusBanner channelTelegram={chTg} fromBackup={sidebarFromBackup} />
              <div className="flex flex-1 flex-col items-center justify-center gap-2 p-8 text-center">
                <mk-icon name="messages-square" size={26} className="text-muted-foreground" />
                <p className="m-0 text-sm font-semibold text-foreground">{copy.selectConversation}</p>
                <p className="m-0 max-w-sm text-xs leading-relaxed text-muted-foreground">
                  {copy.selectConversationHint}
                </p>
              </div>
            </div>
            {isBot && inspectorLayout.inspectorOpen && inspectorViewMode === "account" && (
              <InspectorPanel
                open={true}
                viewMode="account"
                layoutMode={inspectorLayout.layoutMode}
                floatBottomClearance={inspectorLayout.floatBottomClearance}
                channel={channel}
                accountType={accountType}
                sessions={sessions}
                fromBackup={sidebarFromBackup}
                readOnly={!canWrite || sidebarFromBackup}
                stack={[]}
                onPushTarget={() => {}}
                onPopTarget={() => {}}
                onClose={inspectorLayout.closeInspector}
              />
            )}
          </div>
        )}
      </main>
        </mk-split-pane>
      </div>

      {isConfirmedUser && (
        <NewDirectChatDialog
          open={newDirectChatOpen}
          sessions={sessions}
          canWriteUpstream={canUserOnlineWrite}
          onOpenSession={(sid, mid) => {
            mentionNavSeqRef.current += 1;
            unlockMarkRead();
            if (mid) {
              clearExplicitClickOpen();
            } else {
              markExplicitClickOpen(sid);
              setExternalJumpRequest(null);
            }
            setForumTreeSessionID(null);
            setSidebarTab("chats");
            setRoute(buildSessionRoute(sid, mid ? { messageID: mid } : undefined), { replace: false });
            closeOverlaySubnav();
          }}
          onClose={() => setNewDirectChatOpen(false)}
        />
      )}
      </PresenceProvider>
    </AvatarOverridesProvider>
  );
}

export function App({ queryClient: externalClient }: { queryClient?: QueryClient } = {}) {
  const [internalClient] = useState(
    () =>
      externalClient ??
      new QueryClient({
        defaultOptions: {
          queries: {
            retry: false,
            refetchOnWindowFocus: false,
          },
        },
      }),
  );

  if (!hasMorningKit()) {
    return <MissingKitNotice />;
  }

  return (
    <QueryClientProvider client={externalClient ?? internalClient}>
      <HostContextProvider>
        <TelegramWorkspace />
      </HostContextProvider>
    </QueryClientProvider>
  );
}

export default App;
