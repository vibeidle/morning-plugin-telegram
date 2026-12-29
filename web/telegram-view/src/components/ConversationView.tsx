import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  type InfiniteData,
} from "@tanstack/react-query";
import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
} from "react";
import {
  deleteMessages,
  editMessage,
  fetchMessageContext,
  fetchMessages,
  fetchOnlineCount,
  fetchPinnedMessages,
  fetchSessionDetail,
  leaveOrJoinSession,
  markSessionRead,
  pinMessage,
  reactMessage,
  sendMessage,
  setPeerBlock,
  setPeerNotify,
  syncConversation,
} from "@/bridge/api";
import { useHostEvents } from "@/bridge/events";
import { useHostActions, useHostContext } from "@/bridge/host-context";
import { useAvatarOverrides } from "@/hooks/useAvatarOverrides";
import type { InspectorLayoutMode } from "@/hooks/useInspectorLayout";
import {
  buildSelectionQuoteOption,
  formatDateDivider,
  formatDateTime,
  formatUnreadCount,
  getLocalDateKey,
  groupMessagesWithAlbums,
  parseNumericMessageID,
  sessionDisplayName,
} from "@/lib/format";
import {
  applyLiveMessageOverlayToInfiniteData,
  applyReadInboxToCache,
  beginMessagesFetch,
  endMessagesFetch,
  findForumTopic,
  patchMessagesOnCreated,
  patchMessagesOnRemoved,
  patchMessagesOnUpdated,
  type MessageStreamPage,
} from "@/lib/readStateCache";
import { shouldRetryTransientReadError, transientRetryDelay } from "@/lib/retry";
import { getCopy } from "@/locales/i18n";
import {
  MUTE_FOREVER_UNTIL,
  canPinSessionMessages,
  getChannelTelegram,
  getMessageTelegram,
  getSessionTelegram,
  getSessionUsernames,
  isBotUpstreamWritable,
  isTelegramConnectionOnline,
  isUserUpstreamWritable,
  type AccountType,
  type Channel,
  type ForumTopic,
  type Message,
  type OnlineCountResponse,
  type PeerProfile,
  type ReplyDraft,
  type ReplyRef,
  type SendQuoteOption,
  type Session,
  type TopicListResponse,
} from "@/types/telegram";
import { ConfirmActionDialog, ForwardMessagesDialog, MessageReportDialog } from "./ActionDialogs";
import { MuteDurationMenu } from "./ActionMenu";
import { BroadcastCard } from "./BroadcastCard";
import { DiscussionDrawer } from "./DiscussionDrawer";
import { LockIcon, QuoteMarkIcon } from "./Icons";
import {
  buildRootInspectorTarget,
  InspectorPanel,
  type InspectorTarget,
  type InspectorViewMode,
} from "./InspectorPanel";
import { MessageItem } from "./MessageItem";
import { PinnedBar } from "./PinnedBar";
import { StatusBanner } from "./StatusBanner";
import { TelegramComposer, type MentionCandidate } from "./TelegramComposer";
import { UserProfilePopover, type SelectedSender } from "./UserProfilePopover";

const FLASH_DURATION_MS = 2500;
const MAX_AROUND_EMPTY_AUTOFILL_PAGES = 5;

export type AnchorMode =
  | { kind: "latest" }
  | {
      kind: "around";
      messageID: string;
      reason: "unread" | "jump";
      seq: number;
      quoteText?: string;
      quoteOffset?: number;
    };

export interface ReturnSpot {
  anchorMode: AnchorMode;
  firstVisibleMessageID: string;
  scrollOffsetPx: number;
  scrollTop: number | null;
}

type MessagePageParam =
  | { dir: "latest" }
  | { dir: "older"; cursor: string }
  | { dir: "newer"; cursor: string }
  | { dir: "around"; messageID: string };

interface ActiveFlashState {
  messageID: string;
  seq: number;
  quoteText?: string;
  quoteOffset?: number;
}

interface SelectionQuoteState {
  message: Message;
  quote: SendQuoteOption;
  left: number;
  top: number;
}

function getAnchorKey(mode: AnchorMode): string {
  return mode.kind === "latest" ? "latest" : `around:${mode.messageID}:${mode.seq}`;
}

function parseNumericMsgID(id?: string): number {
  return parseNumericMessageID(id);
}

function findNewestMessage(items: readonly Message[]): { id: string; numericID: number } {
  let maxNum = 0;
  let maxID = "";
  for (const m of items) {
    const n = parseNumericMsgID(m.id);
    if (n > maxNum) {
      maxNum = n;
      maxID = m.id;
    }
  }
  if (!maxID && items.length > 0) {
    maxID = items[items.length - 1]?.id ?? "";
  }
  return { id: maxID, numericID: maxNum };
}

function computeVisibleMaxUnreadID(container: HTMLElement, baseline: number): number {
  const containerRect = container.getBoundingClientRect();
  const hasLayoutRect = containerRect.height > 0;
  const rows = container.querySelectorAll<HTMLElement>("[data-message-id]");
  let visibleMaxID = 0;
  for (const row of rows) {
    if (row.getAttribute("data-is-self") === "true") continue;
    const msgID = parseNumericMsgID(
      row.getAttribute("data-max-msg-id") ?? row.getAttribute("data-message-id") ?? undefined,
    );
    if (msgID <= baseline) continue;
    const rowRect = row.getBoundingClientRect();
    const withinBottom =
      hasLayoutRect && rowRect.height > 0
        ? rowRect.top < containerRect.bottom
        : container.clientHeight > 0 && row.offsetTop < container.scrollTop + container.clientHeight;
    if (withinBottom && msgID > visibleMaxID) {
      visibleMaxID = msgID;
    }
  }
  return visibleMaxID;
}

function extractTranscriptFromUpdate(data?: Record<string, unknown>): { sessionID: string; messageID: string; transcript: string } | undefined {
  if (!data) return undefined;
  const nested =
    data.message && typeof data.message === "object" && !Array.isArray(data.message)
      ? (data.message as Record<string, unknown>)
      : undefined;
  const src = nested ?? data;
  const id = typeof src.id === "string" ? src.id : "";
  const payload = src.payload && typeof src.payload === "object" && !Array.isArray(src.payload)
    ? (src.payload as Record<string, unknown>)
    : undefined;
  const transcript = typeof payload?.transcript === "string" ? payload.transcript.trim() : "";
  if (!id || !transcript) return undefined;
  const sessionID =
    (typeof src.sessionID === "string" && src.sessionID) ||
    (typeof data.sessionID === "string" && data.sessionID) ||
    "";
  return { sessionID, messageID: id, transcript };
}

function resolveElementFromNode(node: Node | null): Element | null {
  if (!node) return null;
  return node.nodeType === 1 ? (node as Element) : node.parentElement;
}

function isElementHidden(el: HTMLElement): boolean {
  if (el.closest(".hidden, [hidden]")) return true;
  if (typeof window !== "undefined" && typeof window.getComputedStyle === "function") {
    let cur: HTMLElement | null = el;
    while (cur) {
      const style = window.getComputedStyle(cur);
      if (style.display === "none" || style.visibility === "hidden") return true;
      cur = cur.parentElement;
    }
  }
  return false;
}

function hasVisibleContainerLayout(container: HTMLElement | null): boolean {
  if (!container || isElementHidden(container)) return false;
  if (container.clientHeight > 0 && container.scrollHeight > 0) return true;
  const rect = container.getBoundingClientRect();
  return rect.height > 0;
}

function isRowVisibleInViewport(container: HTMLElement, row: HTMLElement): boolean {
  const containerRect = container.getBoundingClientRect();
  const rowRect = row.getBoundingClientRect();
  if (containerRect.height > 0) {
    if (rowRect.height <= 0) return false;
    return (
      rowRect.top >= containerRect.top - 2 &&
      rowRect.top < containerRect.bottom &&
      rowRect.bottom <= containerRect.bottom + 2
    );
  }
  if (container.clientHeight <= 0 || container.scrollHeight <= 0) {
    return false;
  }
  const dist = Math.max(0, container.scrollHeight - container.scrollTop - container.clientHeight);
  if (dist > 80) {
    return false;
  }
  if (row.offsetTop > 0) {
    const rowHeight = row.offsetHeight > 0 ? row.offsetHeight : 0;
    if (row.offsetTop >= container.scrollTop + container.clientHeight) {
      return false;
    }
    if (rowHeight > 0 && row.offsetTop + rowHeight > container.scrollTop + container.clientHeight + 2) {
      return false;
    }
  }
  return true;
}

export function ConversationView({
  channel,
  accountType,
  session: initialSession,
  sessions,
  topics,
  subsessionID,
  activeTopic,
  activeTopicPending = false,
  highlightedMessageID,
  allowAutoMarkRead = true,
  sessionOpenSource = "deeplink",
  explicitClickNonce = 0,
  onUserInteract,
  initialDraft = "",
  onDraftChange,
  channelFromBackup,
  sidebarFromBackup,
  sidebarBackupSeq = 0,
  effectiveCanWrite,
  inspectorOpen,
  inspectorViewMode = "info",
  inspectorLayoutMode = "docked",
  composerRightClearance = false,
  floatBottomClearance = false,
  onOpenInspector,
  onCloseInspector,
  onToggleInspector,
  onSetInspectorViewMode,
  openDetailsSeq = 0,
  searchOpen = false,
  onToggleSearch,
  onOpenPinnedSearch,
  externalJumpRequest,
  onExitTopic,
  onOpenSession,
  onOpenMention,
  onOpenTelegramLink,
  onCancelPendingNavigation,
}: {
  channel: Channel;
  accountType?: AccountType;
  session: Session;
  sessions?: readonly Session[];
  topics?: readonly ForumTopic[];
  subsessionID?: string;
  activeTopic?: ForumTopic;
  activeTopicPending?: boolean;
  highlightedMessageID?: string;
  allowAutoMarkRead?: boolean;
  sessionOpenSource?: "auto" | "deeplink" | "click";
  explicitClickNonce?: number;
  onUserInteract?: () => void;
  initialDraft?: string;
  onDraftChange?: (text: string) => void;
  channelFromBackup: boolean;
  sidebarFromBackup: boolean;
  sidebarBackupSeq?: number;
  effectiveCanWrite: boolean;
  inspectorOpen?: boolean;
  inspectorViewMode?: InspectorViewMode;
  inspectorLayoutMode?: InspectorLayoutMode;
  composerRightClearance?: boolean;
  floatBottomClearance?: boolean;
  onOpenInspector?: () => void;
  onCloseInspector?: () => void;
  onToggleInspector?: () => void;
  onSetInspectorViewMode?: (mode: InspectorViewMode) => void;
  openDetailsSeq?: number;
  searchOpen?: boolean;
  onToggleSearch?: () => void;
  onOpenPinnedSearch?: () => void;
  externalJumpRequest?: {
    sessionID: string;
    subsessionID?: string;
    messageID: string;
    seq: number;
  } | null;
  onExitTopic?: () => void;
  onOpenSession?: (sessionID: string, messageID?: string) => void;
  onSelectSearchHit?: (messageID: string, subsessionID?: string) => void;
  onOpenMention?: (username: string) => void;
  onOpenTelegramLink?: (url: string) => boolean;
  onCancelPendingNavigation?: () => void;
}) {
  const { channelID, locale, viewVisible, isViewVisibleNow, setHeader, copyText, toast } = useHostContext();
  const { reconnectEpoch } = useAvatarOverrides();
  const copy = getCopy(locale);
  const queryClient = useQueryClient();

  const [localPanelOpen, setLocalPanelOpen] = useState(false);
  const [rightPanelKind, setRightPanelKind] = useState<"inspector" | "comments">("inspector");
  const [inspectorExpanded, setInspectorExpanded] = useState(false);
  const [liveTranscripts, setLiveTranscripts] = useState<Record<string, string>>({});
  const [discussionPost, setDiscussionPost] = useState<Message | null>(null);
  const [selectedSender, setSelectedSender] = useState<SelectedSender | null>(null);
  const [inspectorStack, setInspectorStack] = useState<InspectorTarget[]>(() => [
    buildRootInspectorTarget(initialSession),
  ]);
  const prevOpenDetailsSeqRef = useRef(openDetailsSeq);

  const panelOpen = inspectorOpen ?? localPanelOpen;
  const detailsOpen = panelOpen && rightPanelKind === "inspector";
  const commentsOpen = panelOpen && rightPanelKind === "comments" && Boolean(discussionPost);
  const isL3Expanded = detailsOpen && inspectorExpanded;

  const openRightPanel = useCallback(() => {
    if (onOpenInspector) onOpenInspector();
    else setLocalPanelOpen(true);
  }, [onOpenInspector]);

  const closeRightPanel = useCallback(() => {
    setDiscussionPost(null);
    setInspectorExpanded(false);
    if (onCloseInspector) onCloseInspector();
    else setLocalPanelOpen(false);
  }, [onCloseInspector]);

  const openDetails = useCallback(() => {
    setRightPanelKind("inspector");
    setDiscussionPost(null);
    onSetInspectorViewMode?.("info");
    openRightPanel();
  }, [onSetInspectorViewMode, openRightPanel]);

  const closeDetails = useCallback(() => {
    closeRightPanel();
  }, [closeRightPanel]);

  const toggleDetails = useCallback(() => {
    if (detailsOpen) {
      if (inspectorViewMode === "account") {
        onSetInspectorViewMode?.("info");
        return;
      }
      closeRightPanel();
      return;
    }
    setRightPanelKind("inspector");
    setDiscussionPost(null);
    onSetInspectorViewMode?.("info");
    if (onOpenInspector) onOpenInspector();
    else if (onToggleInspector) onToggleInspector();
    else setLocalPanelOpen(true);
  }, [detailsOpen, inspectorViewMode, onSetInspectorViewMode, closeRightPanel, onOpenInspector, onToggleInspector]);

  useEffect(() => {
    if (!panelOpen) {
      setDiscussionPost(null);
      setInspectorExpanded(false);
    }
  }, [panelOpen]);

  useEffect(() => {
    if (panelOpen && inspectorViewMode === "account") {
      setRightPanelKind("inspector");
      setDiscussionPost(null);
      setInspectorExpanded(false);
    }
  }, [panelOpen, inspectorViewMode]);

  useEffect(() => {
    if (openDetailsSeq > prevOpenDetailsSeqRef.current) {
      setInspectorStack([buildRootInspectorTarget(initialSession)]);
      openDetails();
    }
    prevOpenDetailsSeqRef.current = openDetailsSeq;
  }, [openDetailsSeq, initialSession, openDetails]);

  const [replyDraft, setReplyDraft] = useState<ReplyDraft | undefined>();
  const [editTarget, setEditTarget] = useState<Message | undefined>();
  const [pendingCommandInsert, setPendingCommandInsert] = useState<{
    command: string;
    seq: number;
  } | null>(null);
  const [deleteMessageTarget, setDeleteMessageTarget] = useState<Message | null>(null);
  const [deleteConfirmError, setDeleteConfirmError] = useState<string | null>(null);
  const [forwardMessageTarget, setForwardMessageTarget] = useState<Message | null>(null);
  const [reportMessageTarget, setReportMessageTarget] = useState<Message | null>(null);
  const [channelFooterMuteOpen, setChannelFooterMuteOpen] = useState(false);
  const [scrolledAwayFromBottom, setScrolledAwayFromBottom] = useState(false);
  const [joinStatus, setJoinStatus] = useState<{
    status: "request_sent" | "verification_required";
    botID?: string;
    botUsername?: string;
  } | null>(null);
  const [lightboxState, setLightboxState] = useState<{
    open: boolean;
    items: MkLightboxItem[];
    index: number;
  }>({ open: false, items: [], index: 0 });

  // Single unified anchor mode (SPEC v3.0-r3 §3.1 — replaces jumpWindow & unreadDockStatus!)
  const anchorSeqRef = useRef(1);
  const [anchorMode, setAnchorMode] = useState<AnchorMode>(() => {
    const initTg = getSessionTelegram(initialSession);
    const initIsForum = Boolean(initTg?.isForum);
    const initTopic = initIsForum ? findForumTopic(topics, subsessionID) : activeTopic;
    const initRead =
      initIsForum || subsessionID
        ? (initTopic?.readInboxMaxID ?? 0)
        : (initTg?.readInboxMaxID ?? 0);
    const initUnread =
      initIsForum || subsessionID
        ? (initTopic?.unreadCount ?? 0)
        : (initTg?.unreadCount ?? 0);
    const initOnline =
      isTelegramConnectionOnline(channel) && !channelFromBackup && !sidebarFromBackup;
    const initTopicProtected = Boolean(
      (subsessionID || initIsForum) &&
        initOnline &&
        (activeTopicPending ||
          (Boolean(subsessionID) && !initTopic) ||
          (Boolean(initTopic) &&
            (initTopic!.unreadCount ?? 0) > 0 &&
            !(initTopic!.readInboxMaxID && initTopic!.readInboxMaxID > 0))),
    );
    const initHasDeepLink = Boolean(
      highlightedMessageID ||
        (externalJumpRequest &&
          externalJumpRequest.sessionID === initialSession.id &&
          (externalJumpRequest.subsessionID ?? "") === (subsessionID ?? "")),
    );
    if (
      accountType === "user" &&
      initOnline &&
      !initTopicProtected &&
      !initHasDeepLink &&
      initRead > 0 &&
      initUnread >= 50
    ) {
      return {
        kind: "around",
        messageID: String(initRead + 1),
        reason: "unread",
        seq: 1,
      };
    }
    return { kind: "latest" };
  });

  const [returnStack, setReturnStack] = useState<ReturnSpot[]>([]);
  const [jumpTarget, setJumpTarget] = useState<
    { messageID: string; seq: number; saveReturn: boolean } | undefined
  >(() =>
    highlightedMessageID
      ? { messageID: highlightedMessageID, seq: 1, saveReturn: false }
      : undefined,
  );
  const [activeFlash, setActiveFlash] = useState<ActiveFlashState | null>(null);
  const [selectionQuote, setSelectionQuote] = useState<SelectionQuoteState | null>(null);
  const [aroundInitialDockedKey, setAroundInitialDockedKey] = useState<string>("");
  const [pendingRestoreSeq, setPendingRestoreSeq] = useState(0);

  const lightboxRef = useRef<MkLightboxElement>(null);
  const scrollRef = useRef<MkScrollViewElement>(null);
  const streamContentRef = useRef<HTMLDivElement>(null);
  const streamWrapperRef = useRef<HTMLDivElement>(null);
  const flashTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const flashSeqRef = useRef(0);
  const jumpTargetSeqRef = useRef(highlightedMessageID ? 1 : 0);
  const prevHighlightedMessageIDRef = useRef<string | undefined>(highlightedMessageID);
  const hadRenderedViewportRef = useRef<boolean>(false);
  const prefetchedLatestAtRef = useRef<number>(0);
  const handledJumpTargetRef = useRef<string>("");
  const handledExternalJumpSeqRef = useRef<number>(externalJumpRequest?.seq ?? 0);
  const settledAroundKeyRef = useRef<string>("");
  const wasAroundAtLiveTailAnchorKeyRef = useRef<string | null>(null);
  const initialLatestBottomSettledScopeRef = useRef<string>("");
  const loadingOlderAroundRef = useRef<boolean>(false);
  const loadingNewerAroundRef = useRef<boolean>(false);
  const mountedRef = useRef<boolean>(true);
  const pendingMarkReadOnVisibleRef = useRef<{
    sessionID: string;
    subsessionID?: string;
    numericID: number;
    rawID: string;
  } | null>(null);
  const prependCompensationRef = useRef<{ prevScrollHeight: number; prevScrollTop: number } | null>(null);
  const aroundEmptyPagesRef = useRef<{ older: number; newer: number }>({ older: 0, newer: 0 });
  const pendingReturnSpotRef = useRef<ReturnSpot | null>(null);
  const programmaticScrollTopRef = useRef<WeakMap<HTMLElement, number>>(new WeakMap());
  const hasUserScrollGestureRef = useRef<boolean>(false);
  const userScrolledSinceDockRef = useRef<boolean>(false);
  const dockedDividerViewportTopRef = useRef<number | null>(null);
  const reportedReadMaxIDRef = useRef<number>(0);
  const unreadDockHandledScopeRef = useRef<string>("");
  const handledExplicitClickNonceRef = useRef<number>(0);
  const scrollMarkReadTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const explicitBottomAutoReadTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const pendingScrollMarkContainerRef = useRef<HTMLElement | null>(null);
  const pendingVisibleMarkRef = useRef<{
    sessionID: string;
    subsessionID?: string;
    maxVisibleID: number;
  } | null>(null);
  const lastReachStartSyncAtRef = useRef<number>(0);

  const anchorKey = getAnchorKey(anchorMode);
  const anchorModeRef = useRef<AnchorMode>(anchorMode);
  anchorModeRef.current = anchorMode;

  const applyProgrammaticScrollTop = useCallback((el: HTMLElement, targetTop: number) => {
    const maxTop =
      el.scrollHeight > el.clientHeight
        ? Math.max(0, el.scrollHeight - el.clientHeight)
        : Infinity;
    const clamped = Number.isFinite(maxTop)
      ? Math.max(0, Math.min(targetTop, maxTop))
      : Math.max(0, targetTop);
    programmaticScrollTopRef.current.set(el, clamped);
    el.scrollTop = clamped;
    const actualTop = el.scrollTop;
    programmaticScrollTopRef.current.set(el, actualTop);
  }, []);

  const clearProgrammaticScrollGuards = useCallback(() => {
    if (scrollRef.current) {
      programmaticScrollTopRef.current.delete(scrollRef.current);
    }
  }, []);

  const handleUserScrollGesture = useCallback(() => {
    hasUserScrollGestureRef.current = true;
    userScrolledSinceDockRef.current = true;
    dockedDividerViewportTopRef.current = null;
    clearProgrammaticScrollGuards();
  }, [clearProgrammaticScrollGuards]);

  const isProgrammaticScrollEvent = useCallback((el: HTMLElement): boolean => {
    if (!hasUserScrollGestureRef.current) {
      return true;
    }
    const expected = programmaticScrollTopRef.current.get(el);
    if (expected !== undefined) {
      if (Math.abs(el.scrollTop - expected) <= 2) {
        return true;
      }
      programmaticScrollTopRef.current.delete(el);
    }
    if (!userScrolledSinceDockRef.current && dockedDividerViewportTopRef.current !== null) {
      const containerRect = el.getBoundingClientRect();
      if (containerRect.height > 0) {
        const divider = el.querySelector<HTMLElement>('[data-testid="unread-divider"]');
        if (divider) {
          const dividerOffset = divider.getBoundingClientRect().top - containerRect.top;
          if (Math.abs(dividerOffset - dockedDividerViewportTopRef.current) <= 2) {
            programmaticScrollTopRef.current.set(el, el.scrollTop);
            return true;
          }
        }
      }
    }
    userScrolledSinceDockRef.current = true;
    dockedDividerViewportTopRef.current = null;
    return false;
  }, []);

  const dockElementToKey = useCallback(
    (
      el: HTMLElement | null,
      targetKey: string,
      align: "start" | "center" = "start",
      highlight = false,
    ): boolean => {
      if (!el || !targetKey) return false;
      const isDivider = targetKey === "unread-divider";
      if (isDivider) {
        userScrolledSinceDockRef.current = false;
        dockedDividerViewportTopRef.current = null;
      }

      const scrollView = el as HTMLElement & {
        scrollToKey?: (
          key: string,
          opts?: { align?: "start" | "center" | "end"; highlight?: boolean },
        ) => boolean;
      };
      let docked = false;
      if (typeof scrollView.scrollToKey === "function") {
        programmaticScrollTopRef.current.set(el, el.scrollTop);
        docked = Boolean(
          scrollView.scrollToKey(targetKey, highlight ? { align, highlight: true } : { align }),
        );
        if (docked) {
          programmaticScrollTopRef.current.set(el, el.scrollTop);
        }
      }

      const targetEl =
        el.querySelector<HTMLElement>(`[data-mk-key="${CSS.escape ? CSS.escape(targetKey) : targetKey}"]`) ??
        (isDivider
          ? el.querySelector<HTMLElement>('[data-testid="unread-divider"]')
          : el.querySelector<HTMLElement>(`[data-message-id="${targetKey}"]`));

      if (!docked && targetEl) {
        if (isDivider && targetEl.offsetTop > 0) {
          applyProgrammaticScrollTop(el, Math.max(0, targetEl.offsetTop - 80));
        } else {
          programmaticScrollTopRef.current.set(el, el.scrollTop);
          targetEl.scrollIntoView?.({ block: align === "center" ? "center" : "start" });
          programmaticScrollTopRef.current.set(el, el.scrollTop);
        }
        docked = true;
      }

      if (isDivider && targetEl) {
        const containerRect = el.getBoundingClientRect();
        if (containerRect.height > 0) {
          dockedDividerViewportTopRef.current = targetEl.getBoundingClientRect().top - containerRect.top;
        }
      }
      return docked;
    },
    [applyProgrammaticScrollTop],
  );

  const restoreScrollSpot = useCallback(
    (el: HTMLElement | null, spot: ReturnSpot) => {
      if (!el) return;
      if (spot.firstVisibleMessageID) {
        const targetRow = el.querySelector<HTMLElement>(
          `[data-message-id="${spot.firstVisibleMessageID}"]`,
        );
        if (targetRow) {
          const scrolled = dockElementToKey(el, spot.firstVisibleMessageID, "start", false);
          if (scrolled) {
            if (spot.scrollOffsetPx !== 0 && el.scrollHeight > el.clientHeight) {
              const containerRect = el.getBoundingClientRect();
              const rowRect = targetRow.getBoundingClientRect();
              if (containerRect.height > 0 && rowRect.height > 0) {
                const delta = rowRect.top - containerRect.top - spot.scrollOffsetPx;
                if (Math.abs(delta) >= 0.5) {
                  applyProgrammaticScrollTop(el, el.scrollTop + delta);
                }
              } else {
                applyProgrammaticScrollTop(el, el.scrollTop - spot.scrollOffsetPx);
              }
            }
            return;
          }
        }
      }
      if (typeof spot.scrollTop === "number") {
        applyProgrammaticScrollTop(el, spot.scrollTop);
      }
    },
    [dockElementToKey, applyProgrammaticScrollTop],
  );

  const triggerFlash = useCallback(
    (messageID: string, quote?: { text?: string; offset?: number }) => {
      if (flashTimerRef.current !== null) {
        clearTimeout(flashTimerRef.current);
      }
      const nextSeq = ++flashSeqRef.current;
      setActiveFlash({
        messageID,
        seq: nextSeq,
        quoteText: quote?.text,
        quoteOffset: quote?.offset,
      });
      flashTimerRef.current = setTimeout(() => {
        flashTimerRef.current = null;
        setActiveFlash((prev) => (prev?.seq === nextSeq ? null : prev));
      }, FLASH_DURATION_MS);
    },
    [],
  );

  useEffect(() => {
    return () => {
      if (flashTimerRef.current !== null) {
        clearTimeout(flashTimerRef.current);
      }
    };
  }, []);

  const triggerJumpToMessage = useCallback((messageID?: string, saveReturn = false) => {
    if (!messageID) {
      setJumpTarget(undefined);
      return;
    }
    const nextSeq = ++jumpTargetSeqRef.current;
    setJumpTarget({ messageID, seq: nextSeq, saveReturn });
  }, []);

  useEffect(() => {
    const prevID = prevHighlightedMessageIDRef.current;
    prevHighlightedMessageIDRef.current = highlightedMessageID;
    if (!highlightedMessageID) {
      setJumpTarget(undefined);
      return;
    }
    if (prevID === highlightedMessageID) return;
    const hasLiveViewport =
      hadRenderedViewportRef.current &&
      messagesRef.current.length > 0 &&
      Boolean(scrollRef.current);
    setJumpTarget((prev) => {
      if (prev?.messageID === highlightedMessageID) return prev;
      const nextSeq = ++jumpTargetSeqRef.current;
      return { messageID: highlightedMessageID, seq: nextSeq, saveReturn: hasLiveViewport };
    });
  }, [highlightedMessageID]);

  useEffect(() => {
    if (!externalJumpRequest) return;
    if (externalJumpRequest.seq <= handledExternalJumpSeqRef.current) return;
    if (externalJumpRequest.sessionID !== initialSession.id) return;
    if ((externalJumpRequest.subsessionID ?? "") !== (subsessionID ?? "")) return;
    handledExternalJumpSeqRef.current = externalJumpRequest.seq;
    const hasLiveViewport =
      hadRenderedViewportRef.current &&
      messagesRef.current.length > 0 &&
      Boolean(scrollRef.current);
    triggerJumpToMessage(externalJumpRequest.messageID, hasLiveViewport);
  }, [externalJumpRequest, initialSession.id, subsessionID, triggerJumpToMessage]);

  useEffect(() => {
    setLiveTranscripts({});
  }, [channelID]);

  // Capture live voice transcript updates across all sessions (for drilled-in Inspector DMs)
  useHostEvents({
    onEvent: (event) => {
      if (event.type !== "message.updated") return;
      if (event.channelID && event.channelID !== channelID) return;
      const found = extractTranscriptFromUpdate(event.data);
      if (!found) return;
      const targetSessionID = found.sessionID || event.sessionID || "";
      if (!targetSessionID) return;
      const key = `${targetSessionID}:${found.messageID}`;
      setLiveTranscripts((prev) =>
        prev[key] === found.transcript ? prev : { ...prev, [key]: found.transcript },
      );
    },
  });

  const sessionDetailQuery = useQuery({
    queryKey: ["session-detail", channelID, initialSession.id],
    queryFn: ({ signal }) => fetchSessionDetail(initialSession.id, signal),
    placeholderData: { data: initialSession, fromBackup: false, seq: 0 },
    staleTime: 15_000,
  });

  const session = sessionDetailQuery.data?.data ?? initialSession;
  const sessTg = getSessionTelegram(session);
  const chTg = getChannelTelegram(channel);
  const isConfirmedUser = accountType === "user";
  const isBot = accountType === "bot";
  const isBroadcast = sessTg?.chatType === "channel";
  const isForum = Boolean(sessTg?.isForum);
  const membership = sessTg?.membership;
  const isPreviewMembership = membership === "preview";
  const isLeftMembership = membership === "left";
  const membershipReadOnly = isPreviewMembership || isLeftMembership;
  const sessionUsernames = getSessionUsernames(session);
  const primaryUsername = sessionUsernames[0];
  const isPublicChannelOrSupergroup =
    (sessTg?.chatType === "supergroup" || sessTg?.chatType === "channel") &&
    Boolean(primaryUsername || sessionUsernames.length > 0);

  useEffect(() => {
    setJoinStatus(null);
  }, [session.id, membership]);

  const pinnedMessagesQuery = useQuery({
    queryKey: ["pinned-messages", channelID, session.id, subsessionID ?? ""],
    enabled: Boolean(session.id),
    staleTime: 30_000,
    retry: false,
    queryFn: () =>
      fetchPinnedMessages({
        sessionID: session.id,
        ...(subsessionID ? { subsessionID } : {}),
        limit: 50,
      }),
  });
  const pinnedMessageIDs = useMemo(() => {
    const ids = new Set<string>();
    for (const item of pinnedMessagesQuery.data?.items ?? []) {
      if (item.messageID) ids.add(item.messageID);
    }
    return ids;
  }, [pinnedMessagesQuery.data]);

  const targetPeerID = session.contactID || session.id;
  const subscribePeerProfileCache = useCallback(
    (onStoreChange: () => void) =>
      queryClient.getQueryCache().subscribe((ev) => {
        const key = ev.query.queryKey;
        if (
          key[0] === "peer-profile" &&
          key[1] === channelID &&
          (key[2] === session.id || key[2] === targetPeerID)
        ) {
          onStoreChange();
        }
      }),
    [queryClient, channelID, session.id, targetPeerID],
  );
  const cachedSessionProfile = useSyncExternalStore(
    subscribePeerProfileCache,
    useCallback(() => {
      const byPeer = queryClient.getQueryData<PeerProfile>(["peer-profile", channelID, targetPeerID]);
      if (byPeer && byPeer.peerID === targetPeerID) return byPeer;
      const bySession = queryClient.getQueryData<PeerProfile>(["peer-profile", channelID, session.id]);
      return bySession && bySession.peerID === session.id ? bySession : undefined;
    }, [queryClient, channelID, session.id, targetPeerID]),
  );
  const cachedProfileInvalidated = useSyncExternalStore(
    subscribePeerProfileCache,
    useCallback(() => {
      const qPeer = queryClient.getQueryCache().find({
        queryKey: ["peer-profile", channelID, targetPeerID],
        exact: true,
      });
      if (qPeer && (qPeer.state.data as PeerProfile | undefined)?.peerID === targetPeerID) {
        return Boolean(qPeer.state.isInvalidated);
      }
      const qSess = queryClient.getQueryCache().find({
        queryKey: ["peer-profile", channelID, session.id],
        exact: true,
      });
      if (qSess && (qSess.state.data as PeerProfile | undefined)?.peerID === session.id) {
        return Boolean(qSess.state.isInvalidated);
      }
      return false;
    }, [queryClient, channelID, session.id, targetPeerID]),
  );

  const cachedOnlineCount = useSyncExternalStore(
    useCallback(
      (onStoreChange) =>
        queryClient.getQueryCache().subscribe((ev) => {
          const key = ev.query.queryKey;
          if (key[0] === "online-count" && key[1] === channelID && key[2] === session.id) {
            onStoreChange();
          }
        }),
      [queryClient, channelID, session.id],
    ),
    useCallback(() => {
      const data = queryClient.getQueryData<OnlineCountResponse>(["online-count", channelID, session.id]);
      return typeof data?.onlineCount === "number" ? data.onlineCount : undefined;
    }, [queryClient, channelID, session.id]),
  );

  const fetchLatestStreamPage = useCallback(
    (cursor?: string, signal?: AbortSignal, fetchedAtSeq = 0): Promise<MessageStreamPage> => {
      return fetchMessages(
        session.id,
        {
          ...(subsessionID ? { subsessionID } : {}),
          before: cursor || "END",
          limit: 50,
        },
        signal,
      ).then((res) => {
        const p = res.data.pagination;
        return {
          mode: "latest",
          items: res.data.items ?? [],
          fromBackup: res.fromBackup,
          seq: res.seq,
          fetchedAtSeq,
          hasOlder: Boolean(p?.has_more_before && p.before_cursor),
          olderCursor: p?.before_cursor,
          hasNewer: false,
        };
      });
    },
    [session.id, subsessionID],
  );

  const activeMessagesQueryKey = useMemo(
    () => ["messages", channelID, session.id, subsessionID ?? "", anchorKey] as const,
    [channelID, session.id, subsessionID, anchorKey],
  );

  // SPEC v3.0-r3 §3.1.1 + R2-5: Single unified infinite query for both `latest` and `around` modes!
  // - `latest`: pages[0] is END (newest), getNextPageParam fetches older via has_more_before/before_cursor (R2-5 #1).
  // - `around`: bidirectional pages [oldest ... newest] via getPreviousPageParam (older) & getNextPageParam (newer).
  const messagesQuery = useInfiniteQuery<
    MessageStreamPage,
    Error,
    InfiniteData<MessageStreamPage, MessagePageParam>,
    readonly [string, string, string, string, string],
    MessagePageParam
  >({
    queryKey: activeMessagesQueryKey,
    initialPageParam:
      anchorMode.kind === "latest"
        ? ({ dir: "latest" } as MessagePageParam)
        : ({ dir: "around", messageID: anchorMode.messageID } as MessagePageParam),
    staleTime: () =>
      anchorMode.kind === "latest" && Date.now() - prefetchedLatestAtRef.current < 1500 ? 1500 : 0,
    retry: (failureCount, error) =>
      anchorMode.kind === "latest" ? shouldRetryTransientReadError(failureCount, error) : false,
    retryDelay: transientRetryDelay,
    queryFn: async ({ pageParam, signal }) => {
      const { startedAtSeq: fetchedAtSeq } = beginMessagesFetch(
        queryClient,
        channelID,
        session.id,
        activeMessagesQueryKey,
      );
      if (anchorMode.kind === "latest") {
        return fetchLatestStreamPage(
          pageParam.dir === "older" ? pageParam.cursor : undefined,
          signal,
          fetchedAtSeq,
        );
      }

      const direction =
        pageParam.dir === "older"
          ? "older"
          : pageParam.dir === "newer"
            ? "newer"
            : "around";
      const reqAnchorID =
        pageParam.dir === "older" || pageParam.dir === "newer"
          ? pageParam.cursor
          : anchorMode.messageID;
      const limit =
        direction === "around" && anchorMode.reason === "unread" ? 30 : 40;
      const res = await fetchMessageContext(
        {
          sessionID: session.id,
          ...(subsessionID ? { subsessionID } : {}),
          messageID: reqAnchorID,
          direction,
          limit,
        },
        signal,
      );
      const items = Array.isArray(res?.items) ? res.items : [];
      if (direction === "older" || direction === "newer") {
        if (items.length > 0) {
          aroundEmptyPagesRef.current[direction] = 0;
        } else {
          aroundEmptyPagesRef.current[direction] += 1;
        }
      } else {
        aroundEmptyPagesRef.current = { older: 0, newer: 0 };
      }

      const candidateOlder = res?.oldestID || items[0]?.id;
      const candidateNewer = res?.newestID || items[items.length - 1]?.id;
      const reqNum = parseNumericMsgID(reqAnchorID);
      const olderNum = parseNumericMsgID(candidateOlder);
      const newerNum = parseNumericMsgID(candidateNewer);
      const olderMadeProgress =
        direction !== "older" ||
        (Boolean(candidateOlder) &&
          candidateOlder !== reqAnchorID &&
          (reqNum > 0 && olderNum > 0 ? olderNum < reqNum : true));
      const newerMadeProgress =
        direction !== "newer" ||
        (Boolean(candidateNewer) &&
          candidateNewer !== reqAnchorID &&
          (reqNum > 0 && newerNum > 0 ? newerNum > reqNum : true));

      const rawHasOlder = Boolean(res?.hasOlder);
      const rawHasNewer = Boolean(res?.hasNewer);

      return {
        mode: "around",
        items,
        fromBackup: false,
        seq: 0,
        fetchedAtSeq,
        // M1: Preserve server truth for hasOlder/hasNewer separately from paging cursors so a
        // degraded cursorless gap (hasNewer=true, offlineBoundary=true) NEVER poses as live tail!
        hasOlder: rawHasOlder,
        olderCursor: rawHasOlder && olderMadeProgress ? candidateOlder : undefined,
        hasNewer: rawHasNewer,
        newerCursor: rawHasNewer && newerMadeProgress ? candidateNewer : undefined,
        targetFound: direction === "around" ? Boolean(res?.targetFound) : undefined,
        targetDeleted: direction === "around" ? Boolean(res?.targetDeleted) : undefined,
        offlineBoundary: Boolean(res?.offlineBoundary),
        source: res?.source === "remote_context" ? "remote_context" : "local",
      };
    },
    getPreviousPageParam:
      anchorMode.kind === "around"
        ? (firstPage) =>
            firstPage.hasOlder && firstPage.olderCursor
              ? ({ dir: "older", cursor: firstPage.olderCursor } as MessagePageParam)
              : undefined
        : undefined,
    getNextPageParam:
      anchorMode.kind === "latest"
        ? (lastPage) =>
            lastPage.hasOlder && lastPage.olderCursor
              ? ({ dir: "older", cursor: lastPage.olderCursor } as MessagePageParam)
              : undefined
        : (lastPage) =>
            lastPage.hasNewer && lastPage.newerCursor
              ? ({ dir: "newer", cursor: lastPage.newerCursor } as MessagePageParam)
              : undefined,
    select: (data) =>
      applyLiveMessageOverlayToInfiniteData(queryClient, {
        channelID,
        sessionID: session.id,
        subsessionID,
        anchorKey,
        data,
      }),
  });

  const loadedPages = useMemo(
    () => messagesQuery.data?.pages ?? [],
    [messagesQuery.data?.pages],
  );
  const latestMessagePage = anchorMode.kind === "latest" ? loadedPages[0] : undefined;
  const lastAroundPage = anchorMode.kind === "around" ? loadedPages[loadedPages.length - 1] : undefined;
  const aroundHasUnresolvedNewer = Boolean(
    lastAroundPage && (lastAroundPage.hasNewer || lastAroundPage.offlineBoundary),
  );
  const sessionDetailSettled =
    sessionDetailQuery.isFetched && !sessionDetailQuery.isPlaceholderData && sessionDetailQuery.isSuccess;
  const messagesSettled =
    !messagesQuery.isPending &&
    !messagesQuery.isPlaceholderData &&
    !messagesQuery.isError &&
    loadedPages.length > 0;
  // SPEC v3.0-r3 §3.1.2 (M14 #1 + R2-5 #3 + Codex M1): Single authoritative live-tail check!
  const isAtLiveTail =
    messagesSettled &&
    (anchorMode.kind === "latest" || (!messagesQuery.hasNextPage && !aroundHasUnresolvedNewer));
  const isAtLiveTailRef = useRef(isAtLiveTail);
  isAtLiveTailRef.current = isAtLiveTail;

  const detailFreshAfterBackup =
    sessionDetailSettled && (!sidebarFromBackup || (sessionDetailQuery.data?.seq ?? 0) > sidebarBackupSeq);
  const messagesFreshAfterBackup =
    Boolean(latestMessagePage) &&
    (!sidebarFromBackup || (latestMessagePage?.seq ?? 0) > sidebarBackupSeq);
  const sessionDetailFromBackup = detailFreshAfterBackup ? Boolean(sessionDetailQuery.data?.fromBackup) : false;
  const messagesFromBackup = messagesFreshAfterBackup ? Boolean(latestMessagePage?.fromBackup) : false;
  const upstreamOnline = isTelegramConnectionOnline(channel);
  const fromBackup =
    messagesFreshAfterBackup || detailFreshAfterBackup
      ? messagesFromBackup || sessionDetailFromBackup
      : channelFromBackup || sidebarFromBackup;

  // R2-5 #2 + Codex M6: Bind tail-chase strictly to exact `anchorKey` so jumping to another
  // historical `around` anchor NEVER inherits the previous anchor's live-tail status.
  useEffect(() => {
    if (anchorMode.kind !== "around") {
      wasAroundAtLiveTailAnchorKeyRef.current = null;
      return;
    }
    if (
      wasAroundAtLiveTailAnchorKeyRef.current &&
      wasAroundAtLiveTailAnchorKeyRef.current !== anchorKey
    ) {
      wasAroundAtLiveTailAnchorKeyRef.current = null;
    }
    if (!messagesSettled) return;
    if (!messagesQuery.hasNextPage && !aroundHasUnresolvedNewer) {
      wasAroundAtLiveTailAnchorKeyRef.current = anchorKey;
      return;
    }
    if (
      wasAroundAtLiveTailAnchorKeyRef.current === anchorKey &&
      messagesQuery.hasNextPage &&
      !messagesQuery.isFetchingNextPage &&
      !messagesQuery.isRefetching
    ) {
      void messagesQuery.fetchNextPage();
    }
  }, [
    anchorMode.kind,
    anchorKey,
    messagesSettled,
    aroundHasUnresolvedNewer,
    messagesQuery,
  ]);

  const onlineCountQuery = useQuery({
    queryKey: ["online-count", channelID, session.id],
    enabled: Boolean(
      isConfirmedUser &&
        !fromBackup &&
        upstreamOnline &&
        sessTg?.chatType === "supergroup" &&
        membership !== "left",
    ),
    staleTime: 60_000,
    retry: false,
    queryFn: () => fetchOnlineCount(session.id),
  });

  // Flatten pages into chronological order [oldest ... newest], deduplicating by ID:
  // - `latest`: reverse-join pages (pages[0] is END newest, R2-5 #1)
  // - `around`: forward-join pages (pages[0] is oldest, pages[last] is newest)
  const messages = useMemo(() => {
    const pages = messagesQuery.data?.pages ?? [];
    if (pages.length === 0) return [];
    const seen = new Set<string>();
    const out: Message[] = [];
    if (anchorMode.kind === "latest") {
      for (let i = pages.length - 1; i >= 0; i -= 1) {
        for (const msg of pages[i]?.items ?? []) {
          if (seen.has(msg.id)) continue;
          seen.add(msg.id);
          out.push(msg);
        }
      }
    } else {
      for (let i = 0; i < pages.length; i += 1) {
        for (const msg of pages[i]?.items ?? []) {
          if (seen.has(msg.id)) continue;
          seen.add(msg.id);
          out.push(msg);
        }
      }
    }
    return out;
  }, [messagesQuery.data, anchorMode.kind]);

  const messagesRef = useRef<readonly Message[]>(messages);
  messagesRef.current = messages;

  useEffect(() => {
    if (messagesSettled && messages.length > 0) {
      hadRenderedViewportRef.current = true;
    }
  }, [messagesSettled, messages.length]);

  // Around-mode status flags from pages (M8: never report target missing while target ID is in loaded messages!)
  const aroundTargetExistsInLoaded = useMemo(
    () => anchorMode.kind === "around" && messages.some((m) => m.id === anchorMode.messageID),
    [anchorMode, messages],
  );
  const aroundTargetFound =
    aroundTargetExistsInLoaded ||
    (anchorMode.kind === "around" && loadedPages.some((p) => p.targetFound === true));
  const aroundTargetDeleted =
    anchorMode.kind === "around" &&
    !aroundTargetExistsInLoaded &&
    loadedPages.some((p) => Boolean(p.targetDeleted));
  const aroundTargetExplicitlyMissing =
    anchorMode.kind === "around" &&
    !aroundTargetExistsInLoaded &&
    loadedPages.some((p) => p.targetFound === false);
  const aroundOfflineBoundary =
    anchorMode.kind === "around" && loadedPages.some((p) => Boolean(p.offlineBoundary));

  const effectiveTopic = useMemo(() => {
    if (!isForum) return activeTopic;
    if (activeTopic) return activeTopic;
    const list =
      topics ??
      queryClient.getQueryData<TopicListResponse>(["topics", channelID, session.id])?.items;
    return findForumTopic(list, subsessionID);
  }, [isForum, activeTopic, topics, queryClient, channelID, session.id, subsessionID]);

  const currentReadInboxMaxID = isForum
    ? (effectiveTopic?.readInboxMaxID ?? 0)
    : !subsessionID
      ? (sessTg?.readInboxMaxID ?? 0)
      : (effectiveTopic?.readInboxMaxID ?? 0);
  const currentUnreadCount = isForum
    ? (effectiveTopic?.unreadCount ?? 0)
    : !subsessionID
      ? (sessTg?.unreadCount ?? 0)
      : (effectiveTopic?.unreadCount ?? 0);

  const unreadScopeKey = `${channelID}:${session.id}:${subsessionID ?? ""}`;
  const [unreadSnapshot, setUnreadSnapshot] = useState<{
    key: string;
    readInboxMaxID: number;
    unreadCount: number;
    locked: boolean;
  }>(() => ({
    key: unreadScopeKey,
    readInboxMaxID: currentReadInboxMaxID,
    unreadCount: currentUnreadCount,
    locked: currentReadInboxMaxID > 0 && currentUnreadCount > 0,
  }));
  const [unreadDocked, setUnreadDocked] = useState(() => anchorMode.kind === "around" && anchorMode.reason === "unread");
  const [mainUnreadReadyScope, setMainUnreadReadyScope] = useState<string>("");
  const [unreadClearedLocally, setUnreadClearedLocally] = useState(false);
  const [keepDividerForVisit, setKeepDividerForVisit] = useState(false);

  const initialScopeSettled =
    messagesSettled &&
    (!isForum || !activeTopicPending) &&
    (sessionDetailSettled || sessionDetailQuery.isError);

  useEffect(() => {
    setUnreadSnapshot((prev) => {
      if (prev.key !== unreadScopeKey) {
        reportedReadMaxIDRef.current = 0;
        unreadDockHandledScopeRef.current = "";
        handledExplicitClickNonceRef.current = 0;
        setUnreadDocked(false);
        setMainUnreadReadyScope("");
        setUnreadClearedLocally(false);
        setKeepDividerForVisit(false);
        return {
          key: unreadScopeKey,
          readInboxMaxID: currentReadInboxMaxID,
          unreadCount: currentUnreadCount,
          locked: currentReadInboxMaxID > 0 && currentUnreadCount > 0,
        };
      }
      if (
        !prev.locked &&
        currentReadInboxMaxID > 0 &&
        currentUnreadCount > 0 &&
        reportedReadMaxIDRef.current === 0
      ) {
        return {
          key: unreadScopeKey,
          readInboxMaxID: currentReadInboxMaxID,
          unreadCount: currentUnreadCount,
          locked: true,
        };
      }
      if (!prev.locked && initialScopeSettled && currentUnreadCount === 0) {
        return {
          key: unreadScopeKey,
          readInboxMaxID: currentReadInboxMaxID,
          unreadCount: 0,
          locked: true,
        };
      }
      return prev;
    });
  }, [unreadScopeKey, currentReadInboxMaxID, currentUnreadCount, initialScopeSettled]);

  const initialReadInboxMaxID = unreadSnapshot.key === unreadScopeKey ? unreadSnapshot.readInboxMaxID : 0;
  const initialUnreadCount = unreadSnapshot.key === unreadScopeKey ? unreadSnapshot.unreadCount : 0;
  const hasUnreadPosition = initialReadInboxMaxID > 0 && initialUnreadCount > 0;
  const topicWatermarkProtected = Boolean(
    (subsessionID || isForum) &&
      !fromBackup &&
      (activeTopicPending ||
        (Boolean(subsessionID) && !effectiveTopic) ||
        (Boolean(effectiveTopic) &&
          (effectiveTopic!.unreadCount ?? 0) > 0 &&
          !(effectiveTopic!.readInboxMaxID && effectiveTopic!.readInboxMaxID > 0))),
  );

  const latestVisibleMessage = useMemo(() => findNewestMessage(messages), [messages]);
  const latestInboundMessage = useMemo(() => {
    let maxNum = 0;
    let maxID = "";
    for (const m of messages) {
      if (m.isSelf) continue;
      const n = parseNumericMsgID(m.id);
      if (n > maxNum) {
        maxNum = n;
        maxID = m.id;
      }
    }
    return { id: maxID, numericID: maxNum };
  }, [messages]);

  const remainingUnreadCount =
    unreadClearedLocally &&
    isAtLiveTail &&
    (reportedReadMaxIDRef.current === 0 ||
      latestInboundMessage.numericID <= reportedReadMaxIDRef.current)
      ? 0
      : Math.max(0, currentUnreadCount);
  const latestVisibleMessageRef = useRef(latestVisibleMessage);
  latestVisibleMessageRef.current = latestVisibleMessage;

  // Mark session read strictly for confirmed User accounts when online, writable, and unlocked (M2 / Opus M1).
  // Server-authoritative (no fallbackComputeUnread!): when backend omits unreadCount (M6 partial success),
  // applyReadInboxToCache advances readInboxMaxID and preserves existing unreadCount until read_inbox arrives.
  const lastMarkedRef = useRef<string>("");
  const markReadUpTo = useCallback(
    (numericID: number, rawID?: string, opts?: { forceAllow?: boolean }) => {
      if (
        (!allowAutoMarkRead && !opts?.forceAllow) ||
        !isConfirmedUser ||
        fromBackup ||
        !effectiveCanWrite ||
        membershipReadOnly
      ) {
        return;
      }
      const targetID = rawID || (numericID > 0 ? String(numericID) : "");
      if (!targetID) return;
      if (numericID > 0 && numericID <= reportedReadMaxIDRef.current) return;
      const key = `${session.id}:${subsessionID ?? ""}:${targetID}`;
      if (lastMarkedRef.current === key) return;
      const prevReported = reportedReadMaxIDRef.current;
      lastMarkedRef.current = key;
      if (numericID > reportedReadMaxIDRef.current) {
        reportedReadMaxIDRef.current = numericID;
      }
      const targetSessionID = session.id;
      const targetSubsessionID = subsessionID;
      const targetIsForum = isForum;
      const fallbackChatType = sessTg?.chatType ?? "private";

      void markSessionRead({
        sessionID: targetSessionID,
        ...(targetSubsessionID ? { subsessionID: targetSubsessionID } : {}),
        maxMessageID: targetID,
      })
        .then((res) => {
          if (res?.ok === false) return;
          const isForumTarget = targetIsForum || Boolean(targetSubsessionID);
          if (isForumTarget) {
            const respTopicRead =
              typeof res?.topicReadInboxMaxID === "number" && res.topicReadInboxMaxID > 0
                ? res.topicReadInboxMaxID
                : numericID;
            applyReadInboxToCache(queryClient, {
              channelID,
              sessionID: targetSessionID,
              subsessionID: targetSubsessionID,
              isForum: true,
              fallbackChatType,
              unreadCount: typeof res?.unreadCount === "number" ? res.unreadCount : undefined,
              topicReadInboxMaxID: respTopicRead,
              topicUnreadCount:
                typeof res?.topicUnreadCount === "number" ? res.topicUnreadCount : undefined,
            });
          } else {
            const respRead =
              typeof res?.readInboxMaxID === "number" && res.readInboxMaxID > 0
                ? res.readInboxMaxID
                : numericID;
            applyReadInboxToCache(queryClient, {
              channelID,
              sessionID: targetSessionID,
              isForum: false,
              fallbackChatType,
              readInboxMaxID: respRead,
              unreadCount: typeof res?.unreadCount === "number" ? res.unreadCount : undefined,
            });
          }
        })
        .catch(() => {
          if (lastMarkedRef.current === key) {
            lastMarkedRef.current = "";
          }
          if (reportedReadMaxIDRef.current === numericID) {
            reportedReadMaxIDRef.current = prevReported;
          }
        });
    },
    [
      allowAutoMarkRead,
      isConfirmedUser,
      fromBackup,
      effectiveCanWrite,
      membershipReadOnly,
      session.id,
      subsessionID,
      isForum,
      sessTg?.chatType,
      queryClient,
      channelID,
    ],
  );

  // Live guard ref for C-4 switch/unmount cached flush
  const visibleReadFlushGuardRef = useRef({
    sessionID: session.id,
    subsessionID,
    allowAutoMarkRead,
    isConfirmedUser,
    fromBackup,
    effectiveCanWrite,
    membershipReadOnly,
    markReadUpTo,
  });
  visibleReadFlushGuardRef.current = {
    sessionID: session.id,
    subsessionID,
    allowAutoMarkRead,
    isConfirmedUser,
    fromBackup,
    effectiveCanWrite,
    membershipReadOnly,
    markReadUpTo,
  };

  useEffect(() => {
    hasUserScrollGestureRef.current = false;
    userScrolledSinceDockRef.current = false;
    dockedDividerViewportTopRef.current = null;
    clearProgrammaticScrollGuards();
    pendingScrollMarkContainerRef.current = null;
    pendingVisibleMarkRef.current = null;
    if (scrollMarkReadTimerRef.current !== null) {
      clearTimeout(scrollMarkReadTimerRef.current);
      scrollMarkReadTimerRef.current = null;
    }
    if (explicitBottomAutoReadTimerRef.current !== null) {
      clearTimeout(explicitBottomAutoReadTimerRef.current);
      explicitBottomAutoReadTimerRef.current = null;
    }
    return () => {
      if (scrollMarkReadTimerRef.current !== null) {
        clearTimeout(scrollMarkReadTimerRef.current);
        scrollMarkReadTimerRef.current = null;
      }
      if (explicitBottomAutoReadTimerRef.current !== null) {
        clearTimeout(explicitBottomAutoReadTimerRef.current);
        explicitBottomAutoReadTimerRef.current = null;
      }
      pendingScrollMarkContainerRef.current = null;
      // C-4: Flush cached pending visible watermark immediately on session/topic switch or unmount
      const pending = pendingVisibleMarkRef.current;
      pendingVisibleMarkRef.current = null;
      if (pending && pending.maxVisibleID > reportedReadMaxIDRef.current) {
        const guard = visibleReadFlushGuardRef.current;
        if (
          guard.allowAutoMarkRead &&
          guard.isConfirmedUser &&
          !guard.fromBackup &&
          guard.effectiveCanWrite &&
          !guard.membershipReadOnly &&
          pending.sessionID === guard.sessionID &&
          (pending.subsessionID ?? "") === (guard.subsessionID ?? "")
        ) {
          guard.markReadUpTo(pending.maxVisibleID);
        }
      }
    };
  }, [unreadScopeKey, clearProgrammaticScrollGuards]);

  const flushVisibleReadWatermark = useCallback(() => {
    const container = pendingScrollMarkContainerRef.current;
    const mode = anchorModeRef.current;
    if (
      !allowAutoMarkRead ||
      !isConfirmedUser ||
      fromBackup ||
      !effectiveCanWrite ||
      membershipReadOnly ||
      isL3Expanded ||
      !isViewVisibleNow() ||
      !hasVisibleContainerLayout(container) ||
      (mode.kind === "around" && mode.reason === "jump")
    ) {
      return;
    }
    const cachedPending = pendingVisibleMarkRef.current;
    pendingVisibleMarkRef.current = null;
    const baseline = Math.max(
      initialReadInboxMaxID,
      currentReadInboxMaxID,
      reportedReadMaxIDRef.current,
    );
    const domVisibleMaxID = container ? computeVisibleMaxUnreadID(container, baseline) : 0;
    const cachedMaxID =
      cachedPending &&
      cachedPending.sessionID === session.id &&
      (cachedPending.subsessionID ?? "") === (subsessionID ?? "")
        ? cachedPending.maxVisibleID
        : 0;
    const visibleMaxID = Math.max(domVisibleMaxID, cachedMaxID);
    if (visibleMaxID > baseline) {
      markReadUpTo(visibleMaxID);
      // M14 #1: ONLY mark unread cleared locally when genuinely at the live tail!
      const latestNumericID = latestVisibleMessage.numericID;
      if (isAtLiveTailRef.current && latestNumericID > 0 && visibleMaxID >= latestNumericID) {
        setUnreadDocked(false);
        setUnreadClearedLocally(true);
        if (!container || (container.scrollHeight === 0 && container.clientHeight === 0)) {
          setScrolledAwayFromBottom(false);
        } else {
          const dist = Math.max(0, container.scrollHeight - container.scrollTop - container.clientHeight);
          setScrolledAwayFromBottom(dist > 80);
        }
      }
    }
  }, [
    allowAutoMarkRead,
    isConfirmedUser,
    fromBackup,
    effectiveCanWrite,
    membershipReadOnly,
    isL3Expanded,
    isViewVisibleNow,
    initialReadInboxMaxID,
    currentReadInboxMaxID,
    session.id,
    subsessionID,
    markReadUpTo,
    latestVisibleMessage.numericID,
  ]);

  const flushVisibleReadWatermarkRef = useRef(flushVisibleReadWatermark);
  flushVisibleReadWatermarkRef.current = flushVisibleReadWatermark;

  useEffect(() => {
    if (!viewVisible && scrollMarkReadTimerRef.current !== null) {
      clearTimeout(scrollMarkReadTimerRef.current);
      scrollMarkReadTimerRef.current = null;
    }
  }, [viewVisible]);

  // SPEC §2.4 (S-7, C-4, U-6): 800ms scroll debounce + cached maxVisibleID snapshot.
  // Never marks read inside a non-unread pin/reply/search jump (`around` with `reason === "jump"`).
  const scheduleVisibleReadCheck = useCallback(
    (container: HTMLElement | null) => {
      const mode = anchorModeRef.current;
      if (mode.kind === "around" && mode.reason === "jump") return;
      if (!isViewVisibleNow() || isL3Expanded || !hasVisibleContainerLayout(container)) return;
      if (!container) return;
      const baseline = Math.max(
        initialReadInboxMaxID,
        currentReadInboxMaxID,
        reportedReadMaxIDRef.current,
      );
      const hasScrollableUnread =
        hasUnreadPosition ||
        (currentReadInboxMaxID > 0 && currentUnreadCount > 0) ||
        (baseline > 0 && latestInboundMessage.numericID > baseline);
      if (!hasScrollableUnread) return;
      pendingScrollMarkContainerRef.current = container;
      const visibleMaxID = computeVisibleMaxUnreadID(container, baseline);
      if (visibleMaxID > baseline) {
        const prev = pendingVisibleMarkRef.current;
        if (
          !prev ||
          prev.sessionID !== session.id ||
          (prev.subsessionID ?? "") !== (subsessionID ?? "") ||
          visibleMaxID > prev.maxVisibleID
        ) {
          pendingVisibleMarkRef.current = {
            sessionID: session.id,
            subsessionID,
            maxVisibleID: visibleMaxID,
          };
        }
      }
      if (scrollMarkReadTimerRef.current !== null) {
        clearTimeout(scrollMarkReadTimerRef.current);
      }
      scrollMarkReadTimerRef.current = setTimeout(() => {
        scrollMarkReadTimerRef.current = null;
        flushVisibleReadWatermarkRef.current();
      }, 800);
    },
    [
      isViewVisibleNow,
      isL3Expanded,
      hasUnreadPosition,
      initialReadInboxMaxID,
      currentReadInboxMaxID,
      currentUnreadCount,
      latestInboundMessage.numericID,
      session.id,
      subsessionID,
    ],
  );

  // Rule B explicit-click auto-read guard ref (strictly gated on isAtLiveTail!)
  const explicitAutoReadGuardRef = useRef({
    sessionOpenSource,
    allowAutoMarkRead,
    isConfirmedUser,
    fromBackup,
    effectiveCanWrite,
    membershipReadOnly,
    topicWatermarkProtected,
    isL3Expanded,
    isViewVisibleNow,
    initialReadInboxMaxID,
    isAtLiveTail,
    anchorKind: anchorMode.kind,
    markReadUpTo,
  });
  explicitAutoReadGuardRef.current = {
    sessionOpenSource,
    allowAutoMarkRead,
    isConfirmedUser,
    fromBackup,
    effectiveCanWrite,
    membershipReadOnly,
    topicWatermarkProtected,
    isL3Expanded,
    isViewVisibleNow,
    initialReadInboxMaxID,
    isAtLiveTail,
    anchorKind: anchorMode.kind,
    markReadUpTo,
  };

  const explicitAutoReadBlocked =
    sessionOpenSource !== "click" ||
    !allowAutoMarkRead ||
    !isConfirmedUser ||
    fromBackup ||
    !effectiveCanWrite ||
    membershipReadOnly ||
    topicWatermarkProtected ||
    isL3Expanded ||
    !viewVisible ||
    !isAtLiveTail ||
    anchorMode.kind !== "latest";

  useEffect(() => {
    if (explicitAutoReadBlocked && explicitBottomAutoReadTimerRef.current !== null) {
      clearTimeout(explicitBottomAutoReadTimerRef.current);
      explicitBottomAutoReadTimerRef.current = null;
    }
  }, [explicitAutoReadBlocked]);

  const scheduleExplicitBottomAutoRead = useCallback(() => {
    const initialGuard = explicitAutoReadGuardRef.current;
    if (
      initialGuard.sessionOpenSource !== "click" ||
      !initialGuard.allowAutoMarkRead ||
      !initialGuard.isConfirmedUser ||
      initialGuard.fromBackup ||
      !initialGuard.effectiveCanWrite ||
      initialGuard.membershipReadOnly ||
      initialGuard.topicWatermarkProtected ||
      initialGuard.isL3Expanded ||
      !initialGuard.isViewVisibleNow() ||
      !initialGuard.isAtLiveTail ||
      initialGuard.anchorKind !== "latest"
    ) {
      return;
    }
    if (explicitBottomAutoReadTimerRef.current !== null) return;
    explicitBottomAutoReadTimerRef.current = setTimeout(() => {
      explicitBottomAutoReadTimerRef.current = null;
      const guard = explicitAutoReadGuardRef.current;
      if (
        guard.sessionOpenSource !== "click" ||
        !guard.allowAutoMarkRead ||
        !guard.isConfirmedUser ||
        guard.fromBackup ||
        !guard.effectiveCanWrite ||
        guard.membershipReadOnly ||
        guard.topicWatermarkProtected ||
        guard.isL3Expanded ||
        !guard.isViewVisibleNow() ||
        !guard.isAtLiveTail ||
        guard.anchorKind !== "latest"
      ) {
        return;
      }
      const container = scrollRef.current;
      if (!container || !hasVisibleContainerLayout(container) || container.scrollHeight <= 0 || container.clientHeight <= 0) return;
      const dist = Math.max(0, container.scrollHeight - container.scrollTop - container.clientHeight);
      if (dist > 80) return;
      const latest = latestVisibleMessageRef.current;
      const baseline = Math.max(guard.initialReadInboxMaxID, reportedReadMaxIDRef.current);
      if (latest.numericID <= baseline) return;

      const rows = container.querySelectorAll<HTMLElement>("[data-message-id]");
      let latestRow: HTMLElement | null = null;
      let latestDomID = 0;
      for (const row of rows) {
        const msgID = parseNumericMsgID(
          row.getAttribute("data-max-msg-id") ?? row.getAttribute("data-message-id") ?? undefined,
        );
        if (msgID >= latestDomID) {
          latestDomID = msgID;
          latestRow = row;
        }
      }
      if (!latestRow || latestDomID < latest.numericID) return;
      if (!isRowVisibleInViewport(container, latestRow)) return;

      guard.markReadUpTo(latest.numericID, latest.id);
      setKeepDividerForVisit(true);
      setUnreadClearedLocally(true);
      setUnreadDocked(false);
      setScrolledAwayFromBottom(false);
    }, 400);
  }, []);

  const dockLatestToUnreadDivider = useCallback(
    (allowExplicitAutoRead: boolean) => {
      const initialEl = scrollRef.current;
      if (!initialEl || (initialEl.scrollHeight === 0 && initialEl.clientHeight === 0)) {
        setScrolledAwayFromBottom(true);
      }
      requestAnimationFrame(() => {
        const container = scrollRef.current;
        dockElementToKey(container, "unread-divider", "start", false);
        if (container && container.scrollHeight > 0 && container.clientHeight > 0) {
          const dist = Math.max(0, container.scrollHeight - container.scrollTop - container.clientHeight);
          setScrolledAwayFromBottom(dist > 80);
        }
        if (allowExplicitAutoRead) {
          setMainUnreadReadyScope(unreadScopeKey);
        }
      });
    },
    [dockElementToKey, unreadScopeKey],
  );

  useEffect(() => {
    if (sessionOpenSource !== "click" || explicitClickNonce <= 0) return;
    if (mainUnreadReadyScope !== unreadScopeKey) return;
    if (handledExplicitClickNonceRef.current === explicitClickNonce) return;
    if (explicitAutoReadBlocked || unreadClearedLocally || !hasUnreadPosition) return;
    handledExplicitClickNonceRef.current = explicitClickNonce;
    scheduleExplicitBottomAutoRead();
  }, [
    sessionOpenSource,
    explicitClickNonce,
    mainUnreadReadyScope,
    unreadScopeKey,
    explicitAutoReadBlocked,
    unreadClearedLocally,
    hasUnreadPosition,
    scheduleExplicitBottomAutoRead,
  ]);

  // Keep ↓ FAB bottom-distance state synced across viewport / content height changes without scroll events.
  useEffect(() => {
    if (typeof ResizeObserver !== "function") return;
    const container = scrollRef.current;
    if (!container) return;

    const recomputeScrollAway = () => {
      const el = scrollRef.current;
      if (!el || el.scrollHeight <= 0 || el.clientHeight <= 0) return;
      const dist = Math.max(0, el.scrollHeight - el.scrollTop - el.clientHeight);
      setScrolledAwayFromBottom(dist > 80);
    };

    const observer = new ResizeObserver(recomputeScrollAway);
    observer.observe(container);
    const contentEl = streamContentRef.current;
    if (contentEl) {
      observer.observe(contentEl);
    }
    return () => {
      observer.disconnect();
    };
  }, [anchorKey, unreadScopeKey]);

  const hasEffectiveUnreadPosition =
    hasUnreadPosition || (!unreadSnapshot.locked && currentReadInboxMaxID > 0 && currentUnreadCount > 0);

  // Active bottom auto-read for incoming messages (Opus M1 + Opus F1 + L3 + M14 #1 isAtLiveTail!)
  useEffect(() => {
    if (!allowAutoMarkRead || !isConfirmedUser || fromBackup || !effectiveCanWrite || membershipReadOnly) return;
    if (
      !viewVisible ||
      !isViewVisibleNow() ||
      isL3Expanded ||
      !isAtLiveTail ||
      unreadDocked ||
      (anchorMode.kind === "around" && anchorMode.reason === "jump") ||
      (hasEffectiveUnreadPosition && !unreadClearedLocally) ||
      topicWatermarkProtected ||
      Boolean(highlightedMessageID)
    ) {
      return;
    }
    if (scrolledAwayFromBottom || messages.length === 0) return;

    const container = scrollRef.current;
    if (!container || !hasVisibleContainerLayout(container)) return;
    if (container.scrollHeight > 0 && container.clientHeight > 0) {
      const dist = Math.max(0, container.scrollHeight - container.scrollTop - container.clientHeight);
      if (dist > 80) return;
    }

    if (currentReadInboxMaxID > 0) {
      const baseline = Math.max(currentReadInboxMaxID, reportedReadMaxIDRef.current);
      if (latestInboundMessage.numericID <= baseline || !latestInboundMessage.id) return;
      const rows = container.querySelectorAll<HTMLElement>("[data-message-id]");
      let targetRow: HTMLElement | null = null;
      for (const row of rows) {
        const rowMaxID = parseNumericMsgID(
          row.getAttribute("data-max-msg-id") ?? row.getAttribute("data-message-id") ?? undefined,
        );
        if (rowMaxID >= latestInboundMessage.numericID) {
          targetRow = row;
          break;
        }
      }
      if (!targetRow || !isRowVisibleInViewport(container, targetRow)) {
        return;
      }
      markReadUpTo(latestInboundMessage.numericID, latestInboundMessage.id);
      return;
    }

    if (currentUnreadCount <= 0) return;
    const latestID = latestVisibleMessage.id;
    if (!latestID) return;
    const rows = container.querySelectorAll<HTMLElement>("[data-message-id]");
    let latestRow: HTMLElement | null = null;
    for (const row of rows) {
      const rowMaxID = parseNumericMsgID(
        row.getAttribute("data-max-msg-id") ?? row.getAttribute("data-message-id") ?? undefined,
      );
      if (rowMaxID >= latestVisibleMessage.numericID) {
        latestRow = row;
        break;
      }
    }
    if (!latestRow || !isRowVisibleInViewport(container, latestRow)) return;
    markReadUpTo(latestVisibleMessage.numericID, latestID);
  }, [
    allowAutoMarkRead,
    isConfirmedUser,
    fromBackup,
    effectiveCanWrite,
    membershipReadOnly,
    viewVisible,
    isViewVisibleNow,
    isL3Expanded,
    isAtLiveTail,
    unreadDocked,
    anchorMode,
    hasEffectiveUnreadPosition,
    unreadClearedLocally,
    topicWatermarkProtected,
    highlightedMessageID,
    scrolledAwayFromBottom,
    currentReadInboxMaxID,
    currentUnreadCount,
    messages.length,
    latestVisibleMessage.id,
    latestVisibleMessage.numericID,
    latestInboundMessage.id,
    latestInboundMessage.numericID,
    markReadUpTo,
  ]);

  // Host Topbar via ui.setHeader
  const sessionTitle = sessionDisplayName(session);
  const effectiveMemberCount =
    typeof cachedSessionProfile?.memberCount === "number" && cachedSessionProfile.memberCount > 0
      ? cachedSessionProfile.memberCount
      : typeof sessTg?.memberCount === "number" && sessTg.memberCount > 0
        ? sessTg.memberCount
        : undefined;
  const liveOnlineCount =
    typeof onlineCountQuery.data?.onlineCount === "number"
      ? onlineCountQuery.data.onlineCount
      : cachedOnlineCount;
  const effectiveOnlineCount =
    typeof liveOnlineCount === "number"
      ? liveOnlineCount
      : typeof cachedSessionProfile?.onlineCount === "number"
        ? cachedSessionProfile.onlineCount
        : typeof sessTg?.onlineCount === "number"
          ? sessTg.onlineCount
          : undefined;
  const headerHandle =
    primaryUsername && `@${primaryUsername}`.toLowerCase() !== sessionTitle.toLowerCase()
      ? `@${primaryUsername}`
      : "";

  useEffect(() => {
    const badges: MorningViewHeaderBadge[] = [];
    if (isForum && activeTopic) {
      if (typeof activeTopic.replyCount === "number" && activeTopic.replyCount > 0) {
        badges.push({ tone: "neutral", label: copy.repliesCount(activeTopic.replyCount) });
      }
      if (activeTopic.closed) {
        badges.push({ tone: "warning", label: copy.topicClosed });
      }
    } else {
      const metaParts: string[] = [];
      if (headerHandle) metaParts.push(headerHandle);
      if (typeof effectiveMemberCount === "number") {
        metaParts.push(
          isBroadcast
            ? copy.subscribersCount(effectiveMemberCount)
            : copy.membersCount(effectiveMemberCount),
        );
      }
      if (!isBroadcast && !isBot && typeof effectiveOnlineCount === "number" && effectiveOnlineCount > 0) {
        metaParts.push(copy.inspectorOnlineCount(effectiveOnlineCount));
      }
      if (metaParts.length > 0) {
        badges.push({ tone: "neutral", label: metaParts.join(" · ") });
      }
      if (isBroadcast && sessTg?.canPost === false) {
        badges.push({ tone: "neutral", label: copy.readonlyChannel });
      } else if (accountType === "bot") {
        badges.push({ tone: "neutral", label: copy.accountBot });
      }
    }
    if (fromBackup && badges.length < 4) {
      badges.push({ tone: "warning", icon: "cloud-off", label: copy.backupBadge });
    }

    const actions: MorningViewHeaderAction[] = [
      {
        id: "search",
        label: copy.actionSearch,
        icon: "search",
        pressed: searchOpen,
        shortcut: "mod+f",
      },
      {
        id: "info",
        label: copy.actionDetails,
        icon: "panel-right",
        pressed: detailsOpen,
      },
    ];

    if (isForum && (activeTopic || subsessionID)) {
      const rawTopicTitle = activeTopic?.title?.trim() || (subsessionID ? subsessionID : copy.topicGeneral);
      const topicTitle = rawTopicTitle.startsWith("# ") ? rawTopicTitle : `# ${rawTopicTitle}`;
      setHeader({
        crumbs: [{ id: "forum-session", label: sessionTitle }],
        title: topicTitle,
        badges: badges.slice(0, 4),
        actions,
        subnav: true,
      });
    } else {
      setHeader({
        title: sessionTitle,
        badges: badges.slice(0, 4),
        actions,
        subnav: true,
      });
    }
  }, [
    sessionTitle,
    headerHandle,
    isForum,
    activeTopic,
    subsessionID,
    effectiveMemberCount,
    effectiveOnlineCount,
    sessTg?.canPost,
    isBroadcast,
    isBot,
    accountType,
    fromBackup,
    searchOpen,
    detailsOpen,
    copy,
    setHeader,
  ]);

  const refreshAll = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: ["messages", channelID, session.id] });
    void queryClient.invalidateQueries({ queryKey: ["session-detail", channelID, session.id] });
    void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
    void queryClient.invalidateQueries({ queryKey: ["channel", channelID] });
    if (isConfirmedUser) {
      void queryClient.invalidateQueries({ queryKey: ["folders", channelID] });
    }
    if (isForum) {
      void queryClient.invalidateQueries({ queryKey: ["topics", channelID, session.id] });
    }
    void queryClient.invalidateQueries({ queryKey: ["pinned-messages", channelID, session.id] });
    void queryClient.invalidateQueries({ queryKey: ["peer-profile", channelID, session.id] });
    void queryClient.invalidateQueries({ queryKey: ["online-count", channelID, session.id] });
    void queryClient.invalidateQueries({ queryKey: ["shared-counts", channelID, session.id] });
    void queryClient.invalidateQueries({ queryKey: ["shared-media", channelID, session.id] });
  }, [queryClient, channelID, session.id, isConfirmedUser, isForum]);

  useHostActions((ev) => {
    if (ev.kind === "crumb" && ev.id === "forum-session") {
      onExitTopic?.();
      return;
    }
    if (ev.kind !== "action") return;
    if (ev.id === "search") {
      onToggleSearch?.();
    } else if (ev.id === "info") {
      if (!detailsOpen) {
        setInspectorStack([buildRootInspectorTarget(session)]);
      }
      toggleDetails();
    } else if (ev.id === "refresh") {
      refreshAll();
    }
  });

  // M14 #3: Capture current ReturnSpot (anchorMode + firstVisibleMessageID + offset) before any jump
  const captureCurrentReturnSpot = useCallback((): ReturnSpot => {
    const el = scrollRef.current;
    let firstVisibleMessageID = "";
    let scrollOffsetPx = 0;
    if (el) {
      const containerRect = el.getBoundingClientRect();
      const rows = el.querySelectorAll<HTMLElement>("[data-message-id]");
      for (const row of rows) {
        const mid = row.getAttribute("data-message-id") ?? "";
        if (!mid) continue;
        if (containerRect.height > 0) {
          const rr = row.getBoundingClientRect();
          if (rr.bottom > containerRect.top) {
            firstVisibleMessageID = mid;
            scrollOffsetPx = Math.round(rr.top - containerRect.top);
            break;
          }
        } else {
          const rowHeight = row.offsetHeight > 0 ? row.offsetHeight : 0;
          if (row.offsetTop + rowHeight >= el.scrollTop) {
            firstVisibleMessageID = mid;
            scrollOffsetPx = Math.round(row.offsetTop - el.scrollTop);
            break;
          }
        }
      }
    }
    return {
      anchorMode: anchorModeRef.current,
      firstVisibleMessageID,
      scrollOffsetPx,
      scrollTop: el ? el.scrollTop : null,
    };
  }, []);

  const onCancelPendingNavigationRef = useRef(onCancelPendingNavigation);
  onCancelPendingNavigationRef.current = onCancelPendingNavigation;

  const navigateToMessage = useCallback(
    (
      messageID: string,
      opts?: { quote?: { text?: string; offset?: number }; saveReturn?: boolean },
    ) => {
      if (!messageID) return;
      onCancelPendingNavigationRef.current?.();
      setSelectionQuote(null);
      if (opts?.saveReturn !== false) {
        const spot = captureCurrentReturnSpot();
        setReturnStack((prev) => [...prev, spot]);
      }

      const loaded = messagesRef.current;
      if (loaded.some((m) => m.id === messageID)) {
        triggerFlash(messageID, opts?.quote);
        dockElementToKey(scrollRef.current, messageID, "center", true);
        return;
      }

      // M7 / M14 #2: Enter unified bidirectional `around` mode at target messageID without
      // switching to `latest` (only explicit ↓ or send switches around -> latest).
      unreadDockHandledScopeRef.current = unreadScopeKey;
      const nextSeq = ++anchorSeqRef.current;
      setAnchorMode({
        kind: "around",
        messageID,
        reason: "jump",
        seq: nextSeq,
        quoteText: opts?.quote?.text,
        quoteOffset: opts?.quote?.offset,
      });
    },
    [
      captureCurrentReturnSpot,
      triggerFlash,
      dockElementToKey,
      unreadScopeKey,
    ],
  );

  const returnToPreviousPosition = useCallback(() => {
    onCancelPendingNavigationRef.current?.();
    setSelectionQuote(null);
    setJumpTarget(undefined);
    setReturnStack((prev) => {
      if (prev.length === 0) return prev;
      const spot = prev[prev.length - 1];
      const nextStack = prev.slice(0, -1);
      const targetKey = getAnchorKey(spot.anchorMode);
      const currentKey = getAnchorKey(anchorModeRef.current);

      if (targetKey === currentKey) {
        requestAnimationFrame(() => restoreScrollSpot(scrollRef.current, spot));
      } else {
        pendingReturnSpotRef.current = spot;
        settledAroundKeyRef.current = "";
        setPendingRestoreSeq((n) => n + 1);
        setAnchorMode(spot.anchorMode);
      }
      return nextStack;
    });
  }, [restoreScrollSpot]);

  const onOpenSessionRef = useRef(onOpenSession);
  onOpenSessionRef.current = onOpenSession;

  const handleJumpToReply = useCallback(
    (reply: ReplyRef) => {
      if (reply.deleted) {
        void toast.info(copy.replyOriginalDeleted);
        return;
      }
      if (reply.sessionID && reply.sessionID !== session.id) {
        onOpenSessionRef.current?.(reply.sessionID, reply.messageID);
        return;
      }
      if (!reply.messageID) return;
      const quoteHint = reply.isQuote
        ? { text: reply.snippet, offset: reply.quoteOffset }
        : undefined;
      navigateToMessage(reply.messageID, { quote: quoteHint, saveReturn: true });
    },
    [toast, copy.replyOriginalDeleted, session.id, navigateToMessage],
  );

  const handleJumpToPinned = useCallback(
    (messageID: string) => {
      if (!messageID) return;
      navigateToMessage(messageID, { saveReturn: true });
    },
    [navigateToMessage],
  );

  // M4: Live guard refs so async post-prefetch read reporting ALWAYS re-evaluates current
  // mounted/scope/visibility/backup/writable state instead of stale pre-await closures.
  const activeScopeRef = useRef({
    channelID,
    sessionID: session.id,
    subsessionID: subsessionID ?? "",
  });
  activeScopeRef.current = {
    channelID,
    sessionID: session.id,
    subsessionID: subsessionID ?? "",
  };
  const livePrefetchGuardRef = useRef({
    isConfirmedUser,
    fromBackup,
    effectiveCanWrite,
    membershipReadOnly,
    isL3Expanded,
    isViewVisibleNow,
    markReadUpTo,
  });
  livePrefetchGuardRef.current = {
    isConfirmedUser,
    fromBackup,
    effectiveCanWrite,
    membershipReadOnly,
    isL3Expanded,
    isViewVisibleNow,
    markReadUpTo,
  };

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      pendingMarkReadOnVisibleRef.current = null;
    };
  }, []);

  // M4: Flush deferred ↓ mark_read once visibility is restored while at live tail (non-backup).
  useEffect(() => {
    if (!viewVisible || !isViewVisibleNow() || isL3Expanded || fromBackup || !isAtLiveTail) return;
    const pending = pendingMarkReadOnVisibleRef.current;
    if (!pending) return;
    if (
      pending.sessionID !== session.id ||
      (pending.subsessionID ?? "") !== (subsessionID ?? "")
    ) {
      pendingMarkReadOnVisibleRef.current = null;
      return;
    }
    pendingMarkReadOnVisibleRef.current = null;
    if (isConfirmedUser && effectiveCanWrite && !membershipReadOnly) {
      markReadUpTo(pending.numericID, pending.rawID, { forceAllow: true });
      setUnreadClearedLocally(true);
    }
  }, [
    viewVisible,
    isViewVisibleNow,
    isL3Expanded,
    fromBackup,
    isAtLiveTail,
    session.id,
    subsessionID,
    isConfirmedUser,
    effectiveCanWrite,
    membershipReadOnly,
    markReadUpTo,
  ]);

  // M3 + M4 + M14 #2/#6: Prefetch a single fresh END page directly (avoids multi-page
  // getNextPageParam error), abort switch & preserve unread on failure, and re-check live
  // visibility/backup/active-scope before marking read on the fresh END page's newest ID!
  const switchToLatestWithPrefetch = useCallback(
    async (opts?: { markReadOnLatest?: boolean; silentError?: boolean }): Promise<boolean> => {
      const targetChannelID = channelID;
      const targetSessionID = session.id;
      const targetSubsessionID = subsessionID ?? "";
      const latestKey = ["messages", targetChannelID, targetSessionID, targetSubsessionID, "latest"] as const;

      const fetchHandle = beginMessagesFetch(queryClient, targetChannelID, targetSessionID);
      let freshEndPage: MessageStreamPage;
      try {
        freshEndPage = await fetchLatestStreamPage(undefined, undefined, fetchHandle.startedAtSeq);
      } catch (err) {
        endMessagesFetch(queryClient, targetChannelID, targetSessionID, fetchHandle.token);
        if (!opts?.silentError && mountedRef.current) {
          void toast.error(err instanceof Error ? err.message : copy.jumpWindowLoadError);
        }
        return false;
      }

      if (
        !mountedRef.current ||
        activeScopeRef.current.channelID !== targetChannelID ||
        activeScopeRef.current.sessionID !== targetSessionID ||
        activeScopeRef.current.subsessionID !== targetSubsessionID
      ) {
        endMessagesFetch(queryClient, targetChannelID, targetSessionID, fetchHandle.token);
        return false;
      }

      const freshInfinite = applyLiveMessageOverlayToInfiniteData(queryClient, {
        channelID: targetChannelID,
        sessionID: targetSessionID,
        subsessionID: targetSubsessionID,
        anchorKey: "latest",
        data: {
          pages: [freshEndPage],
          pageParams: [{ dir: "latest" } as MessagePageParam],
        },
        commit: true,
      });
      queryClient.setQueryData(latestKey, freshInfinite);
      endMessagesFetch(queryClient, targetChannelID, targetSessionID, fetchHandle.token);
      prefetchedLatestAtRef.current = Date.now();

      unreadDockHandledScopeRef.current = unreadScopeKey;
      setReturnStack([]);
      setJumpTarget(undefined);
      setUnreadDocked(false);
      setKeepDividerForVisit(false);
      setScrolledAwayFromBottom(false);
      setAnchorMode({ kind: "latest" });

      const guard = livePrefetchGuardRef.current;
      const pageIsBackup = Boolean(freshEndPage.fromBackup) || guard.fromBackup;
      const newestFromLatest = findNewestMessage(freshInfinite.pages[0]?.items ?? []);

      if (opts?.markReadOnLatest && !pageIsBackup && newestFromLatest.id) {
        const canMarkNow =
          guard.isConfirmedUser &&
          guard.effectiveCanWrite &&
          !guard.membershipReadOnly &&
          !guard.isL3Expanded &&
          guard.isViewVisibleNow();
        if (canMarkNow) {
          pendingMarkReadOnVisibleRef.current = null;
          setUnreadClearedLocally(true);
          guard.markReadUpTo(newestFromLatest.numericID, newestFromLatest.id, { forceAllow: true });
        } else if (guard.isConfirmedUser && guard.effectiveCanWrite && !guard.membershipReadOnly) {
          // Hidden or L3 expanded while awaiting END: emit 0 mark_read now and flush once visible!
          pendingMarkReadOnVisibleRef.current = {
            sessionID: targetSessionID,
            subsessionID: targetSubsessionID || undefined,
            numericID: newestFromLatest.numericID,
            rawID: newestFromLatest.id,
          };
        }
      } else if (!pageIsBackup && !opts?.markReadOnLatest) {
        setUnreadClearedLocally(true);
      }

      return true;
    },
    [channelID, session.id, subsessionID, fetchLatestStreamPage, queryClient, unreadScopeKey, toast, copy.jumpWindowLoadError],
  );

  // Mutations
  const sendMutation = useMutation({
    mutationFn: (payload: { content: string; media: MorningSendMedia[]; parseMode?: "HTML" }) =>
      sendMessage({
        sessionID: session.id,
        ...(subsessionID ? { subsessionID } : {}),
        content: payload.content,
        media: payload.media,
        ...(replyDraft ? { replyToMessageID: replyDraft.message.id } : {}),
        ...(replyDraft?.quote ? { quote: replyDraft.quote } : {}),
        ...(payload.parseMode ? { parseMode: payload.parseMode } : {}),
      }),
    onSuccess: async (res) => {
      if (explicitBottomAutoReadTimerRef.current !== null) {
        clearTimeout(explicitBottomAutoReadTimerRef.current);
        explicitBottomAutoReadTimerRef.current = null;
      }
      if (scrollMarkReadTimerRef.current !== null) {
        clearTimeout(scrollMarkReadTimerRef.current);
        scrollMarkReadTimerRef.current = null;
      }
      pendingVisibleMarkRef.current = null;
      setReplyDraft(undefined);

      const needMarkRead = hasUnreadPosition || currentUnreadCount > 0;
      if (anchorModeRef.current.kind === "around") {
        const switched = await switchToLatestWithPrefetch({
          markReadOnLatest: needMarkRead,
          silentError: true,
        });
        if (!switched) {
          void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
          return;
        }
      } else {
        setReturnStack([]);
        setUnreadDocked(false);
        setKeepDividerForVisit(false);
        setScrolledAwayFromBottom(false);
        const guard = livePrefetchGuardRef.current;
        const latest = latestVisibleMessageRef.current;
        if (latest.id && needMarkRead && !guard.fromBackup && guard.isViewVisibleNow() && !guard.isL3Expanded) {
          setUnreadClearedLocally(true);
          markReadUpTo(latest.numericID, latest.id, { forceAllow: true });
        } else if (!needMarkRead) {
          setUnreadClearedLocally(true);
        }
      }

      if (Array.isArray(res?.messages)) {
        for (const sentMsg of res.messages) {
          patchMessagesOnCreated(queryClient, {
            channelID,
            sessionID: session.id,
            subsessionID: sentMsg.subsessionID ?? subsessionID,
            message: sentMsg,
          });
        }
      }
      void queryClient.invalidateQueries({
        queryKey: ["messages", channelID, session.id, subsessionID ?? "", "latest"],
      });
      void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
    },
    onError: (err) => {
      void toast.error(err instanceof Error ? err.message : copy.errSendMessage);
    },
  });

  const editMutation = useMutation({
    mutationFn: ({
      messageID,
      content,
      parseMode,
    }: {
      messageID: string;
      content: string;
      parseMode?: "HTML";
    }) => editMessage({ sessionID: session.id, messageID, content, ...(parseMode ? { parseMode } : {}) }),
    onSuccess: (res) => {
      setEditTarget(undefined);
      if (res?.message) {
        patchMessagesOnUpdated(queryClient, {
          channelID,
          sessionID: session.id,
          message: res.message,
          isFull: true,
        });
      } else {
        void queryClient.invalidateQueries({ queryKey: ["messages", channelID, session.id] });
      }
    },
    onError: (err) => {
      void toast.error(err instanceof Error ? err.message : copy.errEditMessage);
    },
  });

  useEffect(() => {
    setScrolledAwayFromBottom(false);
    setChannelFooterMuteOpen(false);
  }, [session.id, subsessionID]);

  const scrollToLatest = useCallback(() => {
    if (!allowAutoMarkRead) {
      onUserInteract?.();
    }
    if (explicitBottomAutoReadTimerRef.current !== null) {
      clearTimeout(explicitBottomAutoReadTimerRef.current);
      explicitBottomAutoReadTimerRef.current = null;
    }
    if (scrollMarkReadTimerRef.current !== null) {
      clearTimeout(scrollMarkReadTimerRef.current);
      scrollMarkReadTimerRef.current = null;
    }
    pendingVisibleMarkRef.current = null;

    const scrollBottom = () => {
      const el = scrollRef.current;
      if (!el) return;
      if (typeof el.scrollToEnd === "function") {
        el.scrollToEnd({ stick: true });
      } else if (typeof el.scrollTo === "function") {
        el.scrollTo({ top: el.scrollHeight, behavior: "smooth" });
      } else {
        applyProgrammaticScrollTop(el, el.scrollHeight);
      }
    };

    const needMarkRead = hasUnreadPosition || currentUnreadCount > 0;
    if (anchorModeRef.current.kind === "around") {
      // M3: Do NOT clear unread divider / returnStack / anchorMode until prefetch succeeds!
      void switchToLatestWithPrefetch({ markReadOnLatest: needMarkRead }).then((ok) => {
        if (ok) requestAnimationFrame(scrollBottom);
      });
      return;
    }

    setReturnStack([]);
    setJumpTarget(undefined);
    setUnreadDocked(false);
    setKeepDividerForVisit(false);
    setScrolledAwayFromBottom(false);

    const guard = livePrefetchGuardRef.current;
    const latest = latestVisibleMessageRef.current;
    if (latest.id && needMarkRead && !guard.fromBackup && guard.isViewVisibleNow() && !guard.isL3Expanded) {
      setUnreadClearedLocally(true);
      markReadUpTo(latest.numericID, latest.id, { forceAllow: true });
    } else if (!needMarkRead) {
      setUnreadClearedLocally(true);
    }
    scrollBottom();
    requestAnimationFrame(scrollBottom);
  }, [
    allowAutoMarkRead,
    onUserInteract,
    hasUnreadPosition,
    currentUnreadCount,
    switchToLatestWithPrefetch,
    markReadUpTo,
    applyProgrammaticScrollTop,
  ]);

  const deleteMutation = useMutation({
    mutationFn: (messageID: string) =>
      deleteMessages({ sessionID: session.id, messageIDs: [messageID], revoke: true }),
    onSuccess: (res, messageID) => {
      const deletedIDs = res?.deletedIDs?.length ? res.deletedIDs : [messageID];
      setDeleteMessageTarget(null);
      setDeleteConfirmError(null);
      patchMessagesOnRemoved(queryClient, {
        channelID,
        sessionID: session.id,
        messageIDs: deletedIDs,
      });
    },
    onError: (err) => {
      const msg = err instanceof Error ? err.message : copy.errDeleteMessage;
      setDeleteConfirmError(msg);
      void toast.error(msg);
    },
  });

  const channelMuteMutation = useMutation({
    mutationFn: (choice: { muted: boolean; muteUntil?: number; label: string }) =>
      setPeerNotify({
        sessionID: session.id,
        muted: choice.muted,
        muteUntil: choice.muteUntil,
      }),
    onSuccess: (res, vars) => {
      setChannelFooterMuteOpen(false);
      const nextMuted = res.muted ?? vars.muted;
      const nextMuteUntil = nextMuted
        ? (res.muteUntil ?? vars.muteUntil ?? MUTE_FOREVER_UNTIL)
        : 0;
      const patchProfile = (old: PeerProfile | undefined) =>
        old ? { ...old, muted: nextMuted, muteUntil: nextMuteUntil } : old;
      queryClient.setQueryData<PeerProfile>(["peer-profile", channelID, session.id], patchProfile);
      if (targetPeerID !== session.id) {
        queryClient.setQueryData<PeerProfile>(["peer-profile", channelID, targetPeerID], patchProfile);
      }
      const patchSessionWrap = (
        old: { data: Session; fromBackup: boolean; seq: number } | undefined,
      ) => {
        if (!old) return old;
        const prevTg = getSessionTelegram(old.data);
        return {
          ...old,
          data: {
            ...old.data,
            payload: {
              ...old.data.payload,
              telegram: {
                ...(prevTg ?? { chatType: sessTg?.chatType ?? "channel" }),
                muted: nextMuted,
                muteUntil: nextMuteUntil,
              },
            },
          },
        };
      };
      queryClient.setQueryData(["session-detail", channelID, session.id], patchSessionWrap);
      void queryClient.invalidateQueries({ queryKey: ["session-detail", channelID, session.id] });
      void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
      void queryClient.invalidateQueries({ queryKey: ["peer-profile", channelID, session.id] });
      void toast.success(vars.muted ? copy.muteToastSuccess(vars.label) : copy.unmuteToastSuccess);
    },
    onError: () => {
      void toast.error(copy.errActionFailed);
    },
  });

  const footerUnblockMutation = useMutation({
    mutationFn: (opts: { restartBot: boolean }) =>
      setPeerBlock({
        peerID: targetPeerID,
        blocked: false,
        ...(opts.restartBot ? { restartBot: true } : {}),
      }),
    onSuccess: (_res, vars) => {
      const patchProfile = (old: PeerProfile | undefined) =>
        old ? { ...old, isBlocked: false } : old;
      queryClient.setQueryData<PeerProfile>(["peer-profile", channelID, targetPeerID], patchProfile);
      if (session.id !== targetPeerID) {
        queryClient.setQueryData<PeerProfile>(["peer-profile", channelID, session.id], patchProfile);
      }
      const patchSessionWrap = (
        old: { data: Session; fromBackup: boolean; seq: number } | undefined,
      ) => {
        if (!old) return old;
        const prevTg = getSessionTelegram(old.data);
        return {
          ...old,
          data: {
            ...old.data,
            payload: {
              ...old.data.payload,
              telegram: {
                ...(prevTg ?? { chatType: sessTg?.chatType ?? "private" }),
                isBlocked: false,
              },
            },
          },
        };
      };
      queryClient.setQueryData(["session-detail", channelID, session.id], patchSessionWrap);
      void queryClient.invalidateQueries({ queryKey: ["peer-profile", channelID, targetPeerID] });
      void queryClient.invalidateQueries({ queryKey: ["peer-profile", channelID, session.id] });
      void queryClient.invalidateQueries({ queryKey: ["contact-detail", channelID, targetPeerID] });
      void queryClient.invalidateQueries({ queryKey: ["session-detail", channelID, session.id] });
      void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
      void toast.success(vars.restartBot ? copy.botRestartedToast : copy.userUnblockedToast);
    },
    onError: () => {
      void toast.error(copy.errActionFailed);
    },
  });

  const reactMutation = useMutation({
    mutationFn: ({
      messageID,
      emoji,
      customEmojiID,
      remove,
    }: {
      messageID: string;
      emoji?: string;
      customEmojiID?: string;
      remove?: boolean;
    }) =>
      reactMessage({
        sessionID: session.id,
        messageID,
        ...(emoji ? { emoji } : {}),
        ...(customEmojiID ? { customEmojiID } : {}),
        remove,
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["messages", channelID, session.id] });
    },
    onError: (err) => {
      void toast.error(err instanceof Error ? err.message : copy.errReact);
    },
  });

  const pinMutation = useMutation({
    mutationFn: ({ messageID, unpin }: { messageID: string; unpin: boolean }) =>
      pinMessage({
        sessionID: session.id,
        messageID,
        ...(unpin ? { unpin: true } : {}),
      }),
    onSuccess: (_res, vars) => {
      void queryClient.invalidateQueries({ queryKey: ["pinned-messages", channelID, session.id] });
      void queryClient.invalidateQueries({ queryKey: ["messages", channelID, session.id] });
      void queryClient.invalidateQueries({ queryKey: ["session-detail", channelID, session.id] });
      void toast.success(vars.unpin ? copy.messageUnpinnedToast : copy.messagePinnedToast);
    },
    onError: () => {
      void toast.error(copy.errActionFailed);
    },
  });

  const joinMutation = useMutation({
    mutationFn: () => leaveOrJoinSession({ sessionID: session.id, action: "join" }),
    onSuccess: (res) => {
      if (res.status === "joined") {
        setJoinStatus(null);
        const joinedSession: Session = res.session ?? {
          ...session,
          payload: {
            ...session.payload,
            telegram: {
              ...(sessTg ?? { chatType: "supergroup" }),
              membership: "joined",
            },
          },
        };
        queryClient.setQueryData(["session-detail", channelID, session.id], {
          data: joinedSession,
          fromBackup: false,
          seq: Date.now(),
        });
        void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
        void queryClient.invalidateQueries({ queryKey: ["session-detail", channelID, session.id] });
        void queryClient.invalidateQueries({ queryKey: ["peer-profile", channelID, session.id] });
        void queryClient.invalidateQueries({ queryKey: ["messages", channelID, session.id] });
        void toast.success(copy.membershipJoinedToast);
      } else if (res.status === "request_sent") {
        setJoinStatus({ status: "request_sent" });
      } else if (res.status === "verification_required") {
        setJoinStatus({
          status: "verification_required",
          botID: res.botID,
          botUsername: res.botUsername,
        });
      }
    },
    onError: () => {
      void toast.error(copy.errActionFailed);
    },
  });

  const autoBackfilledRef = useRef<Set<string>>(new Set());
  const backfillMutation = useMutation({
    mutationFn: async (opts?: { maxPages?: number; silentError?: boolean }) => {
      if (!isConfirmedUser) {
        throw new Error(copy.errBackfillPersonalOnly);
      }
      return syncConversation({
        sessionID: session.id,
        ...(subsessionID ? { subsessionID } : {}),
        maxPages: opts?.maxPages ?? 5,
      });
    },
    onSuccess: async (res) => {
      await queryClient.invalidateQueries({ queryKey: ["session-detail", channelID, session.id] });
      if (isForum) {
        await queryClient.invalidateQueries({ queryKey: ["topics", channelID, session.id] });
      }
      const refetched = await messagesQuery.refetch();
      if (res.fetchedMessages > 0 && anchorModeRef.current.kind === "latest") {
        const lastPage = refetched.data?.pages[refetched.data.pages.length - 1];
        if (lastPage?.hasOlder && lastPage.olderCursor) {
          await messagesQuery.fetchNextPage();
        }
      }
    },
    onError: (err, vars) => {
      if (vars?.silentError) return;
      void toast.error(err instanceof Error ? err.message : copy.errBackfillHistory);
    },
  });

  const historySync = useMemo(() => {
    if (isForum && activeTopic && (activeTopic.oldestMessageTime || activeTopic.historyExhausted)) {
      const parentState = sessTg?.historySync?.state;
      const state = activeTopic.historyExhausted
        ? ("complete" as const)
        : parentState === "running" || parentState === "paused_flood_wait"
          ? parentState
          : ("idle" as const);
      return {
        state,
        syncedCount: sessTg?.historySync?.syncedCount ?? 0,
        oldestMessageTime: activeTopic.oldestMessageTime,
        retryAfterSeconds: sessTg?.historySync?.retryAfterSeconds ?? 0,
        error: sessTg?.historySync?.error ?? "",
      };
    }
    return sessTg?.historySync;
  }, [isForum, activeTopic, sessTg?.historySync]);

  useEffect(() => {
    loadingOlderAroundRef.current = false;
    loadingNewerAroundRef.current = false;
  }, [anchorKey]);

  const loadOlderAround = useCallback(() => {
    if (
      anchorModeRef.current.kind !== "around" ||
      !messagesQuery.hasPreviousPage ||
      messagesQuery.isFetchingPreviousPage ||
      loadingOlderAroundRef.current
    ) {
      return;
    }
    loadingOlderAroundRef.current = true;
    const el = scrollRef.current;
    if (el) {
      prependCompensationRef.current = {
        prevScrollHeight: el.scrollHeight,
        prevScrollTop: el.scrollTop,
      };
    }
    void messagesQuery.fetchPreviousPage().finally(() => {
      loadingOlderAroundRef.current = false;
    });
  }, [messagesQuery]);

  const loadNewerAround = useCallback(() => {
    if (
      anchorModeRef.current.kind !== "around" ||
      !messagesQuery.hasNextPage ||
      messagesQuery.isFetchingNextPage ||
      loadingNewerAroundRef.current
    ) {
      return;
    }
    loadingNewerAroundRef.current = true;
    void messagesQuery.fetchNextPage().finally(() => {
      loadingNewerAroundRef.current = false;
    });
  }, [messagesQuery]);

  const handleReachStart = useCallback(() => {
    if (anchorModeRef.current.kind === "around") {
      loadOlderAround();
      return;
    }
    if (messagesQuery.hasNextPage) {
      if (!messagesQuery.isFetchingNextPage) {
        void messagesQuery.fetchNextPage();
      }
      return;
    }
    if (
      !messagesQuery.isPending &&
      isConfirmedUser &&
      !fromBackup &&
      !membershipReadOnly &&
      upstreamOnline &&
      historySync?.state === "idle" &&
      !backfillMutation.isPending
    ) {
      const now = Date.now();
      if (now - lastReachStartSyncAtRef.current < 3000) return;
      lastReachStartSyncAtRef.current = now;
      backfillMutation.mutate({ maxPages: 1, silentError: true });
    }
  }, [
    loadOlderAround,
    messagesQuery,
    isConfirmedUser,
    fromBackup,
    membershipReadOnly,
    upstreamOnline,
    historySync?.state,
    backfillMutation,
  ]);

  const handleReachEnd = useCallback(() => {
    if (anchorModeRef.current.kind === "around") {
      loadNewerAround();
    }
  }, [loadNewerAround]);

  // Preserve scroll position seamlessly when older context pages prepend in `around` mode
  useLayoutEffect(() => {
    const pending = prependCompensationRef.current;
    if (!pending) return;
    prependCompensationRef.current = null;
    const el = scrollRef.current;
    if (!el) return;
    const delta = el.scrollHeight - pending.prevScrollHeight;
    if (delta > 0) {
      applyProgrammaticScrollTop(el, pending.prevScrollTop + delta);
    }
  }, [messages, applyProgrammaticScrollTop]);

  // Auto-paginate underfilled `around` container (M8) with empty-page cap
  useEffect(() => {
    if (anchorMode.kind !== "around" || !messagesSettled || messagesQuery.isError) return;
    if (messagesQuery.isFetchingNextPage || messagesQuery.isFetchingPreviousPage) return;
    const el = scrollRef.current;
    if (!el || el.clientHeight <= 0) return;
    if (el.scrollHeight > el.clientHeight + 240) return;

    if (
      messagesQuery.hasNextPage &&
      aroundEmptyPagesRef.current.newer < MAX_AROUND_EMPTY_AUTOFILL_PAGES
    ) {
      loadNewerAround();
    } else if (
      messagesQuery.hasPreviousPage &&
      aroundEmptyPagesRef.current.older < MAX_AROUND_EMPTY_AUTOFILL_PAGES
    ) {
      loadOlderAround();
    }
  }, [
    anchorMode.kind,
    messagesSettled,
    messagesQuery.isError,
    messagesQuery.isFetchingNextPage,
    messagesQuery.isFetchingPreviousPage,
    messagesQuery.hasNextPage,
    messagesQuery.hasPreviousPage,
    messages.length,
    loadNewerAround,
    loadOlderAround,
  ]);

  // Opus R2 §3 Wave 3 #2 + M14 #5 + Codex M1 R2: Atomic layout-effect docking for `around` mode:
  // Stay unsettled while `messages.length === 0` (e.g. empty degraded `offlineBoundary` page) so
  // clicking Retry docks cleanly onto unread-divider once real rows arrive; execute scrollToKey
  // FIRST, and ONLY THEN switch `anchor` to `"bottom"` if `isAtLiveTail`.
  useLayoutEffect(() => {
    if (anchorMode.kind !== "around") return;
    if (!messagesSettled) return;
    if (messages.length === 0) return;
    if (settledAroundKeyRef.current === anchorKey) return;
    const el = scrollRef.current;
    if (!el) return;
    settledAroundKeyRef.current = anchorKey;

    const pendingReturn = pendingReturnSpotRef.current;
    if (pendingReturn && getAnchorKey(pendingReturn.anchorMode) === anchorKey) {
      pendingReturnSpotRef.current = null;
      restoreScrollSpot(el, pendingReturn);
    } else {
      const targetKey =
        anchorMode.reason === "unread"
          ? el.querySelector('[data-mk-key="unread-divider"]')
            ? "unread-divider"
            : anchorMode.messageID
          : anchorMode.messageID;
      const align = anchorMode.reason === "unread" ? "start" : "center";
      dockElementToKey(el, targetKey, align, anchorMode.reason === "jump");
      if (anchorMode.reason === "jump" && aroundTargetFound) {
        triggerFlash(anchorMode.messageID, {
          text: anchorMode.quoteText,
          offset: anchorMode.quoteOffset,
        });
      }
    }

    if (isAtLiveTail) {
      el.setAttribute("anchor", "bottom");
    }
    setAroundInitialDockedKey(anchorKey);
  }, [
    anchorMode,
    anchorKey,
    messagesSettled,
    messages.length,
    isAtLiveTail,
    aroundTargetFound,
    dockElementToKey,
    restoreScrollSpot,
    triggerFlash,
  ]);

  // Restore saved ReturnSpot when returning to `latest` mode
  useLayoutEffect(() => {
    if (anchorMode.kind !== "latest" || !messagesSettled) return;
    const pendingReturn = pendingReturnSpotRef.current;
    if (!pendingReturn || pendingReturn.anchorMode.kind !== "latest") return;
    pendingReturnSpotRef.current = null;
    const el = scrollRef.current;
    if (!el) return;
    restoreScrollSpot(el, pendingReturn);
    requestAnimationFrame(() => restoreScrollSpot(scrollRef.current, pendingReturn));
  }, [anchorMode.kind, messagesSettled, pendingRestoreSeq, restoreScrollSpot]);

  // M5: Ensure cold-start unread-free `latest` session sticks cleanly to bottom once first page settles
  // (when there is no unread divider, jump target, return spot, or user scroll gesture).
  useLayoutEffect(() => {
    if (anchorMode.kind !== "latest" || !messagesSettled) return;
    if (initialLatestBottomSettledScopeRef.current === unreadScopeKey) return;
    initialLatestBottomSettledScopeRef.current = unreadScopeKey;
    if (
      hasUnreadPosition ||
      unreadDocked ||
      highlightedMessageID ||
      jumpTarget ||
      pendingReturnSpotRef.current ||
      hasUserScrollGestureRef.current
    ) {
      return;
    }
    const el = scrollRef.current;
    if (!el || el.scrollHeight <= el.clientHeight) return;
    if (typeof el.scrollToEnd === "function") {
      programmaticScrollTopRef.current.set(el, el.scrollTop);
      el.scrollToEnd({ stick: true });
      programmaticScrollTopRef.current.set(el, el.scrollTop);
    } else {
      applyProgrammaticScrollTop(el, el.scrollHeight - el.clientHeight);
    }
  }, [
    anchorMode.kind,
    messagesSettled,
    unreadScopeKey,
    hasUnreadPosition,
    unreadDocked,
    highlightedMessageID,
    jumpTarget,
    applyProgrammaticScrollTop,
  ]);

  // M1: Only fall back to `latest` on empty `around(unread)` when the backend confirmed truly empty
  // (NO offlineBoundary and NO unresolved hasOlder/hasNewer gap!).
  useEffect(() => {
    const hasUnresolvedGap =
      aroundOfflineBoundary || loadedPages.some((p) => p.hasOlder || p.hasNewer);
    if (
      anchorMode.kind === "around" &&
      anchorMode.reason === "unread" &&
      messagesSettled &&
      messages.length === 0 &&
      !messagesQuery.hasNextPage &&
      !messagesQuery.hasPreviousPage &&
      !hasUnresolvedGap
    ) {
      unreadDockHandledScopeRef.current = unreadScopeKey;
      setUnreadDocked(true);
      setScrolledAwayFromBottom(true);
      setAnchorMode({ kind: "latest" });
    }
  }, [
    anchorMode,
    aroundOfflineBoundary,
    loadedPages,
    messagesSettled,
    messages.length,
    messagesQuery.hasNextPage,
    messagesQuery.hasPreviousPage,
    unreadScopeKey,
  ]);

  const messageGroups = useMemo(() => groupMessagesWithAlbums(messages), [messages]);
  const jumpMatchedGroup = useMemo(() => {
    if (!jumpTarget) return undefined;
    return messageGroups.find(
      (g) =>
        g.primary.id === jumpTarget.messageID ||
        g.items.some((m) => m.id === jumpTarget.messageID),
    );
  }, [jumpTarget, messageGroups]);

  const hasActiveExternalJumpForScope = Boolean(
    externalJumpRequest &&
      externalJumpRequest.sessionID === initialSession.id &&
      (externalJumpRequest.subsessionID ?? "") === (subsessionID ?? ""),
  );
  const hasActiveJumpTarget = Boolean(
    highlightedMessageID || hasActiveExternalJumpForScope || jumpTarget,
  );

  // M14 #4: Unread docking preconditions — ONLY enter around(unread) when online, confirmed User,
  // unreadCount > 0, topic read-state trustworthy, and no explicit deep-link target (E-1).
  const canUnreadAround = Boolean(
    isConfirmedUser &&
      !fromBackup &&
      upstreamOnline &&
      !topicWatermarkProtected &&
      !hasActiveJumpTarget &&
      hasUnreadPosition,
  );

  useEffect(() => {
    if (!hasUnreadPosition || unreadClearedLocally || hasActiveJumpTarget) return;
    if (anchorMode.kind === "around") {
      unreadDockHandledScopeRef.current = unreadScopeKey;
      return;
    }
    if (unreadDockHandledScopeRef.current === unreadScopeKey) return;

    // Eager Case B for large unread (>= 50): switch directly to around(readInboxMaxID + 1)
    if (canUnreadAround && initialUnreadCount >= 50) {
      unreadDockHandledScopeRef.current = unreadScopeKey;
      setUnreadDocked(true);
      const nextSeq = ++anchorSeqRef.current;
      setAnchorMode({
        kind: "around",
        messageID: String(initialReadInboxMaxID + 1),
        reason: "unread",
        seq: nextSeq,
      });
      return;
    }

    if (!messagesSettled) return;
    unreadDockHandledScopeRef.current = unreadScopeKey;

    const numericIDs = messages.map((m) => parseNumericMsgID(m.id)).filter((n) => n > 0);
    if (numericIDs.length === 0) return;
    const earliestNumericID = Math.min(...numericIDs);
    const latestNumericID = Math.max(...numericIDs);
    const loadedUnreadCount = numericIDs.filter((n) => n > initialReadInboxMaxID).length;

    // Case A (unread anchor inside latest page, or offline, or all topic unread already loaded)
    if (
      initialReadInboxMaxID >= earliestNumericID ||
      !canUnreadAround ||
      (Boolean(subsessionID) && !messagesQuery.hasNextPage && loadedUnreadCount >= initialUnreadCount)
    ) {
      if (latestNumericID > initialReadInboxMaxID) {
        setUnreadDocked(true);
        dockLatestToUnreadDivider(canUnreadAround);
      }
      return;
    }

    // Case B: readInboxMaxID is earlier than earliest loaded message -> enter around(unread)
    setUnreadDocked(true);
    const nextSeq = ++anchorSeqRef.current;
    setAnchorMode({
      kind: "around",
      messageID: String(initialReadInboxMaxID + 1),
      reason: "unread",
      seq: nextSeq,
    });
  }, [
    hasUnreadPosition,
    unreadClearedLocally,
    hasActiveJumpTarget,
    anchorMode.kind,
    unreadScopeKey,
    canUnreadAround,
    initialUnreadCount,
    initialReadInboxMaxID,
    messagesSettled,
    messages,
    subsessionID,
    messagesQuery.hasNextPage,
    dockLatestToUnreadDivider,
  ]);

  // Handle route / deep-link / search jumpTarget (E-1: supersedes unread docking immediately;
  // M7 + M7 R2: saves ReturnSpot for ALL in-session jumps — including already-loaded search hits
  // AND same-session host onContext `route.messageID` updates — while keeping initial fresh session
  // deep-link opens free of a spurious return pill!)
  useEffect(() => {
    if (!jumpTarget) return;
    const targetKey = `${jumpTarget.messageID}#${jumpTarget.seq}`;
    if (handledJumpTargetRef.current === targetKey) return;
    const shouldSaveReturn = jumpTarget.saveReturn && messagesRef.current.length > 0;

    // If currently in unread `around` (even while loading!), E-1 immediately switches to target!
    if (anchorMode.kind === "around" && anchorMode.reason === "unread") {
      handledJumpTargetRef.current = targetKey;
      navigateToMessage(jumpTarget.messageID, { saveReturn: shouldSaveReturn });
      return;
    }

    if (!messagesSettled) return;
    if (jumpMatchedGroup) {
      if (shouldSaveReturn) {
        const spot = captureCurrentReturnSpot();
        setReturnStack((prev) => [...prev, spot]);
      }
      const scrollEl = scrollRef.current;
      const scrolled = dockElementToKey(scrollEl, jumpMatchedGroup.primary.id, "center", true);
      if (scrolled) {
        handledJumpTargetRef.current = targetKey;
      }
      return;
    }

    handledJumpTargetRef.current = targetKey;
    navigateToMessage(jumpTarget.messageID, { saveReturn: shouldSaveReturn });
  }, [
    jumpTarget,
    anchorMode,
    messagesSettled,
    jumpMatchedGroup,
    captureCurrentReturnSpot,
    dockElementToKey,
    navigateToMessage,
  ]);

  const cachedProfileFresh = Boolean(cachedSessionProfile && !cachedProfileInvalidated);
  const isPeerDeleted = cachedProfileFresh
    ? Boolean(cachedSessionProfile?.isDeleted ?? sessTg?.isDeleted)
    : Boolean(sessTg?.isDeleted);
  const isPeerBlocked = cachedProfileFresh
    ? Boolean(cachedSessionProfile?.isBlocked ?? sessTg?.isBlocked)
    : Boolean(sessTg?.isBlocked);
  const isBotPeer = sessTg?.chatType === "bot" || cachedSessionProfile?.peerKind === "bot";
  const effectiveMuted = cachedProfileFresh
    ? Boolean(cachedSessionProfile?.muted ?? sessTg?.muted)
    : Boolean(sessTg?.muted);
  const effectiveMuteUntil = cachedProfileFresh
    ? (cachedSessionProfile?.muteUntil ?? sessTg?.muteUntil)
    : sessTg?.muteUntil;
  const readOutboxMaxID = sessTg?.readOutboxMaxID ?? 0;
  const linkedDiscussionSessionID =
    sessTg?.linkedDiscussionSessionID || cachedSessionProfile?.linkedDiscussionSessionID;

  const readOnly =
    fromBackup ||
    !effectiveCanWrite ||
    membershipReadOnly ||
    !upstreamOnline;

  const showComposer =
    !fromBackup &&
    effectiveCanWrite &&
    !membershipReadOnly &&
    !isPeerDeleted &&
    !isPeerBlocked &&
    !(isBroadcast && sessTg?.canPost === false) &&
    !activeTopic?.closed;

  const evaluateSelectionQuote = useCallback(() => {
    if (readOnly || !showComposer) {
      setSelectionQuote(null);
      return;
    }
    const sel = typeof window !== "undefined" ? window.getSelection() : null;
    if (!sel || sel.isCollapsed || sel.rangeCount === 0) {
      setSelectionQuote(null);
      return;
    }
    const rawSelected = sel.toString();
    if (!rawSelected.trim()) {
      setSelectionQuote(null);
      return;
    }
    const anchorBody = resolveElementFromNode(sel.anchorNode)?.closest("[data-msg-text-body]");
    const focusBody = resolveElementFromNode(sel.focusNode)?.closest("[data-msg-text-body]");
    if (!anchorBody || anchorBody !== focusBody) {
      setSelectionQuote(null);
      return;
    }
    const messageID = anchorBody.getAttribute("data-msg-text-body");
    if (!messageID) {
      setSelectionQuote(null);
      return;
    }
    const msg = messagesRef.current.find((m) => m.id === messageID);
    if (!msg || !msg.content) {
      setSelectionQuote(null);
      return;
    }

    const range = sel.getRangeAt(0);
    let preferredOffset = 0;
    try {
      const preRange = document.createRange();
      preRange.selectNodeContents(anchorBody);
      preRange.setEnd(range.startContainer, range.startOffset);
      const leadingTrim = rawSelected.length - rawSelected.trimStart().length;
      preferredOffset = preRange.toString().length + leadingTrim;
    } catch {
      preferredOffset = 0;
    }

    const quote = buildSelectionQuoteOption(
      msg.content,
      rawSelected,
      preferredOffset,
      getMessageTelegram(msg)?.entities,
    );
    if (!quote) {
      setSelectionQuote(null);
      return;
    }

    const wrapperRect = streamWrapperRef.current?.getBoundingClientRect?.();
    const selRect =
      typeof range.getBoundingClientRect === "function" ? range.getBoundingClientRect() : undefined;
    let left = 140;
    let top = 12;
    if (wrapperRect && selRect && (selRect.width > 0 || selRect.height > 0)) {
      const centerX = selRect.left - wrapperRect.left + selRect.width / 2;
      left = Math.round(Math.max(96, Math.min(Math.max(160, wrapperRect.width - 96), centerX)));
      const aboveY = selRect.top - wrapperRect.top - 40;
      top = Math.round(aboveY < 6 ? selRect.bottom - wrapperRect.top + 6 : aboveY);
    }

    setSelectionQuote({ message: msg, quote, left, top });
  }, [readOnly, showComposer]);

  useEffect(() => {
    if (!selectionQuote) return;
    const onKeyDown = (ev: KeyboardEvent) => {
      if (ev.key === "Escape") setSelectionQuote(null);
    };
    const onMouseDown = (ev: MouseEvent) => {
      const target = ev.target as Element | null;
      if (target?.closest('[data-testid="selection-quote-bar"]')) return;
      setSelectionQuote(null);
    };
    document.addEventListener("keydown", onKeyDown);
    document.addEventListener("mousedown", onMouseDown);
    return () => {
      document.removeEventListener("keydown", onKeyDown);
      document.removeEventListener("mousedown", onMouseDown);
    };
  }, [selectionQuote]);

  // P1-2: Auto-fetch one recent history page once when opening a sparse User conversation in `latest` mode
  const backfillMutate = backfillMutation.mutate;
  const backfillPending = backfillMutation.isPending;
  useEffect(() => {
    if (anchorMode.kind !== "latest") return;
    if (!isConfirmedUser || fromBackup || readOnly) return;
    if (!messagesSettled || messagesQuery.isPending || messagesQuery.hasNextPage || backfillPending) return;
    if (messages.length > 5) return;
    if (historySync?.state !== "idle") return;
    const key = `${channelID}:${session.id}:${subsessionID ?? ""}`;
    if (autoBackfilledRef.current.has(key)) return;
    autoBackfilledRef.current.add(key);
    backfillMutate({ maxPages: 1, silentError: true });
  }, [
    anchorMode.kind,
    isConfirmedUser,
    fromBackup,
    readOnly,
    messagesSettled,
    messagesQuery.isPending,
    messagesQuery.hasNextPage,
    backfillPending,
    messages.length,
    historySync?.state,
    channelID,
    session.id,
    subsessionID,
    backfillMutate,
  ]);

  // N8: Referentially stable callbacks for memoized MessageItem & BroadcastCard rows (zero inline closures!)
  const openLightbox = useCallback((items: MkLightboxItem[], startIndex: number) => {
    setLightboxState({ open: true, items, index: startIndex });
    queueMicrotask(() => {
      const el = lightboxRef.current;
      if (el) {
        el.items = items;
        el.index = startIndex;
        el.open = true;
      }
    });
  }, []);

  const reactMutateRef = useRef(reactMutation.mutate);
  reactMutateRef.current = reactMutation.mutate;
  const pinMutateRef = useRef(pinMutation.mutate);
  pinMutateRef.current = pinMutation.mutate;
  const commentsStateRef = useRef({ commentsOpen, discussionPost });
  commentsStateRef.current = { commentsOpen, discussionPost };

  const handleReplyMessage = useCallback((msg: Message) => {
    setEditTarget(undefined);
    setReplyDraft({ message: msg });
  }, []);

  const handleEditMessage = useCallback((msg: Message) => {
    setReplyDraft(undefined);
    setEditTarget(msg);
  }, []);

  const handleRequestDeleteMessage = useCallback((msg: Message) => {
    setDeleteConfirmError(null);
    setDeleteMessageTarget(msg);
  }, []);

  const handleReactMessage = useCallback(
    (msg: Message, reaction: { emoji?: string; customEmojiID?: string; remove?: boolean }) => {
      reactMutateRef.current({ messageID: msg.id, ...reaction });
    },
    [],
  );

  const handlePinMessage = useCallback((msg: Message, currentlyPinned: boolean) => {
    pinMutateRef.current({ messageID: msg.id, unpin: currentlyPinned });
  }, []);

  const handleForwardMessage = useCallback((msg: Message) => {
    setForwardMessageTarget(msg);
  }, []);

  const handleReportMessage = useCallback((msg: Message) => {
    setReportMessageTarget(msg);
  }, []);

  const handlePollVoted = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: ["messages", channelID, session.id] });
  }, [queryClient, channelID, session.id]);

  const handleOpenComments = useCallback(
    (msg: Message) => {
      const { commentsOpen: isOpen, discussionPost: currentPost } = commentsStateRef.current;
      if (isOpen && currentPost?.id === msg.id) {
        closeRightPanel();
        return;
      }
      setDiscussionPost(msg);
      setRightPanelKind("comments");
      setInspectorExpanded(false);
      openRightPanel();
    },
    [closeRightPanel, openRightPanel],
  );

  const canUserOnlineWrite = isUserUpstreamWritable({
    accountType,
    channel,
    fromBackup,
    canWrite: effectiveCanWrite,
  });
  const canBotOnlineWrite = isBotUpstreamWritable({
    accountType,
    channel,
    fromBackup,
    canWrite: effectiveCanWrite,
  });
  const canUpstreamWrite = canUserOnlineWrite || canBotOnlineWrite;
  const canTranscribeVoice = canUserOnlineWrite && !membershipReadOnly;

  const canPin = canPinSessionMessages({
    upstreamWritable: canUpstreamWrite,
    session,
    profile: cachedSessionProfile,
  });

  const isGroupOrChannel =
    sessTg?.chatType === "group" ||
    sessTg?.chatType === "supergroup" ||
    sessTg?.chatType === "channel";
  const hasAdminDeletePerm = isGroupOrChannel && Boolean(sessTg?.canDeleteMessages);
  const canDeleteMessage = (msg: Message) =>
    canUpstreamWrite &&
    !membershipReadOnly &&
    Boolean(
      msg.isSelf ||
        sessTg?.chatType === "private" ||
        sessTg?.chatType === "bot" ||
        hasAdminDeletePerm,
    );

  const recentMentionCandidates = useMemo<MentionCandidate[]>(() => {
    if (sessTg?.chatType !== "group" && sessTg?.chatType !== "supergroup") return [];
    const seen = new Set<string>();
    const out: MentionCandidate[] = [];
    for (let i = messages.length - 1; i >= 0 && out.length < 50; i -= 1) {
      const m = messages[i];
      if (!m.senderID || m.isSelf || seen.has(m.senderID)) continue;
      const mtg = getMessageTelegram(m);
      const cleanName = m.senderName?.trim() || "";
      const cleanUsername = mtg?.senderUsername?.trim().replace(/^@+/, "") || "";
      if (!cleanName && !cleanUsername) continue;
      seen.add(m.senderID);
      out.push({
        userID: m.senderID,
        displayName: cleanName || `@${cleanUsername}`,
        username: cleanUsername || undefined,
        avatarURL: mtg?.senderAvatarURL || undefined,
      });
    }
    return out;
  }, [messages, sessTg?.chatType]);

  const handleOpenMentionUser = useCallback(
    (userID: string, label: string, rect: DOMRect, sourceMessage: Message) => {
      setSelectedSender({
        id: userID,
        name: label,
        sourceSessionID: sourceMessage.sessionID || session.id,
        sourceMessageID: sourceMessage.id,
        anchorRect: {
          top: rect.top,
          left: rect.left,
          right: rect.right,
          bottom: rect.bottom,
          width: rect.width,
          height: rect.height,
        },
      });
    },
    [session.id],
  );

  const handleClickBotCommand = useCallback((command: string) => {
    const trimmed = command.trim();
    if (!trimmed) return;
    setEditTarget(undefined);
    setPendingCommandInsert((prev) => ({ command: trimmed, seq: (prev?.seq ?? 0) + 1 }));
  }, []);

  const stableOnPin = canPin ? handlePinMessage : undefined;
  const stableOnForward = canUpstreamWrite && !membershipReadOnly ? handleForwardMessage : undefined;
  const stableOnReport = canUserOnlineWrite && !membershipReadOnly ? handleReportMessage : undefined;
  const stableOnClickBotCommand = showComposer && !readOnly ? handleClickBotCommand : undefined;

  const renderDateDivider = (dividerLabel: string) => (
    <div
      data-testid="date-divider"
      role="separator"
      aria-label={dividerLabel}
      className="pointer-events-none sticky top-0 z-10 flex justify-center pb-1.5 pt-2.5"
    >
      <span className="tabular rounded-[10px] bg-background px-2.5 py-0.5 text-[11px] font-medium text-muted-foreground ring-1 ring-border-subtle">
        {dividerLabel}
      </span>
    </div>
  );

  const renderUnreadDivider = () => (
    <div
      data-testid="unread-divider"
      data-mk-key="unread-divider"
      role="separator"
      aria-label={copy.unreadNewMessagesDivider}
      className="tg-unread-divider"
    >
      <span>{copy.unreadNewMessagesDivider}</span>
    </div>
  );

  const renderMessageStreamGroups = (groups: ReturnType<typeof groupMessagesWithAlbums>) => {
    const firstUnreadGroupKey =
      hasUnreadPosition && (!unreadClearedLocally || keepDividerForVisit)
        ? groups.find((g) => g.items.some((m) => parseNumericMsgID(m.id) > initialReadInboxMaxID))?.key
        : undefined;

    type MessageGroupItem = (typeof groups)[number];
    const dayGroups: Array<{
      dayKey: string;
      label: string;
      items: MessageGroupItem[];
    }> = [];
    for (const group of groups) {
      const dateKey = getLocalDateKey(group.primary.time);
      const effectiveKey =
        dateKey || (dayGroups.length > 0 ? dayGroups[dayGroups.length - 1].dayKey : "__undated__");
      const lastBucket = dayGroups[dayGroups.length - 1];
      if (lastBucket && lastBucket.dayKey === effectiveKey) {
        lastBucket.items.push(group);
      } else {
        const label =
          dateKey && group.primary.time ? formatDateDivider(group.primary.time, locale) : "";
        dayGroups.push({
          dayKey: effectiveKey,
          label,
          items: [group],
        });
      }
    }

    if (isBroadcast) {
      return dayGroups.map((dayGroup) => (
        <div
          key={dayGroup.dayKey}
          data-testid="date-day-group"
          data-day-key={dayGroup.dayKey}
          className="flex flex-col gap-0.5"
        >
          {dayGroup.label && renderDateDivider(dayGroup.label)}
          {dayGroup.items.map((group) => {
            const showUnreadHere = Boolean(firstUnreadGroupKey && group.key === firstUnreadGroupKey);
            const isFlashing = Boolean(
              activeFlash &&
                (group.primary.id === activeFlash.messageID ||
                  group.items.some((m) => m.id === activeFlash.messageID)),
            );
            const isHighlighted =
              anchorMode.kind === "around" && anchorMode.reason === "jump"
                ? group.primary.id === anchorMode.messageID
                : jumpMatchedGroup?.key === group.key;
            return (
              <div key={group.key} className="contents">
                {showUnreadHere && renderUnreadDivider()}
                <BroadcastCard
                  group={group}
                  accountType={accountType}
                  channelTitle={sessionTitle}
                  channelAvatarURL={session.avatarURL}
                  sessionUsername={primaryUsername}
                  readOnly={readOnly}
                  fromBackup={fromBackup}
                  canDelete={canDeleteMessage(group.primary)}
                  canTranscribe={canTranscribeVoice}
                  liveTranscript={liveTranscripts[`${group.primary.sessionID || session.id}:${group.primary.id}`]}
                  isPinned={pinnedMessageIDs.has(group.primary.id)}
                  highlighted={isHighlighted}
                  flashing={isFlashing}
                  discussionActive={commentsOpen && discussionPost?.id === group.primary.id}
                  onOpenComments={handleOpenComments}
                  onReact={handleReactMessage}
                  onPin={stableOnPin}
                  onForward={stableOnForward}
                  onReport={stableOnReport}
                  onDelete={handleRequestDeleteMessage}
                  onPollVoted={handlePollVoted}
                  onOpenMention={onOpenMention}
                  onOpenMentionUser={handleOpenMentionUser}
                  onOpenTelegramLink={onOpenTelegramLink}
                  onClickBotCommand={stableOnClickBotCommand}
                  onOpenLightbox={openLightbox}
                />
              </div>
            );
          })}
        </div>
      ));
    }

    return dayGroups.map((dayGroup) => {
      let prevMsg: Message | null = null;
      return (
        <div
          key={dayGroup.dayKey}
          data-testid="date-day-group"
          data-day-key={dayGroup.dayKey}
          className="flex flex-col gap-0.5"
        >
          {dayGroup.label && renderDateDivider(dayGroup.label)}
          {dayGroup.items.map((group) => {
            const showUnreadHere = Boolean(firstUnreadGroupKey && group.key === firstUnreadGroupKey);
            if (showUnreadHere) {
              prevMsg = null;
            }
            const currMsg = group.primary;
            const currTg = getMessageTelegram(currMsg);
            const prevTg = prevMsg ? getMessageTelegram(prevMsg) : undefined;
            const isContinuation = (() => {
              if (!prevMsg) return false;
              if (currMsg.type === "system" || prevMsg.type === "system") return false;
              if (currTg?.forward || prevTg?.forward) return false;
              if (!currMsg.senderID || currMsg.senderID !== prevMsg.senderID) return false;
              if (!currMsg.time || !prevMsg.time) return false;
              const prevMs = Date.parse(prevMsg.time);
              const currMs = Date.parse(currMsg.time);
              if (Number.isNaN(prevMs) || Number.isNaN(currMs)) return false;
              const deltaMs = currMs - prevMs;
              return deltaMs >= 0 && deltaMs <= 300_000;
            })();

            prevMsg = currMsg.type === "system" ? null : currMsg;

            const isFlashing = Boolean(
              activeFlash &&
                (currMsg.id === activeFlash.messageID ||
                  group.items.some((m) => m.id === activeFlash.messageID)),
            );
            const quoteHighlight =
              isFlashing && activeFlash?.quoteText
                ? { text: activeFlash.quoteText, offset: activeFlash.quoteOffset }
                : undefined;
            const isHighlighted =
              anchorMode.kind === "around" && anchorMode.reason === "jump"
                ? currMsg.id === anchorMode.messageID
                : jumpMatchedGroup?.key === group.key;

            return (
              <div key={group.key} className="contents">
                {showUnreadHere && renderUnreadDivider()}
                <MessageItem
                  group={group}
                  accountType={accountType}
                  chatType={sessTg?.chatType}
                  sessionUsername={primaryUsername}
                  senderAvatarURL={
                    currMsg.payload?.telegram?.senderAvatarURL ||
                    (currMsg.isSelf
                      ? channel.avatarURL
                      : sessTg?.chatType === "private" || sessTg?.chatType === "bot"
                        ? session.avatarURL
                        : undefined)
                  }
                  readOnly={readOnly}
                  fromBackup={fromBackup}
                  isContinuation={isContinuation}
                  canDelete={canDeleteMessage(currMsg)}
                  readOutboxMaxID={readOutboxMaxID}
                  canTranscribe={canTranscribeVoice}
                  liveTranscript={liveTranscripts[`${currMsg.sessionID || session.id}:${currMsg.id}`]}
                  isPinned={pinnedMessageIDs.has(currMsg.id)}
                  highlighted={isHighlighted}
                  flashing={isFlashing}
                  highlightQuote={quoteHighlight}
                  onReply={handleReplyMessage}
                  onEdit={handleEditMessage}
                  onDelete={handleRequestDeleteMessage}
                  onReact={handleReactMessage}
                  onPin={stableOnPin}
                  onForward={stableOnForward}
                  onReport={stableOnReport}
                  onPollVoted={handlePollVoted}
                  onJumpToMessage={triggerJumpToMessage}
                  onJumpToReply={handleJumpToReply}
                  onSelectSender={setSelectedSender}
                  onOpenMention={onOpenMention}
                  onOpenMentionUser={handleOpenMentionUser}
                  onOpenTelegramLink={onOpenTelegramLink}
                  onClickBotCommand={stableOnClickBotCommand}
                  onOpenLightbox={openLightbox}
                />
              </div>
            );
          })}
        </div>
      );
    });
  };

  const isEmptyDirectChat =
    anchorMode.kind === "latest" &&
    !messagesQuery.isPending &&
    messageGroups.length === 0 &&
    (sessTg?.chatType === "private" || sessTg?.chatType === "bot");

  // M14 #5 + Opus R2 §3 Wave 3 #2:
  // - `around`: starts with anchor="top", switches to "bottom" ONLY after scrollToKey completes & isAtLiveTail!
  // - `latest`: anchor="bottom", unless docked at unread-divider before unread is cleared!
  const scrollAnchor: MkScrollAnchor =
    anchorMode.kind === "around"
      ? isAtLiveTail && aroundInitialDockedKey === anchorKey
        ? "bottom"
        : "top"
      : unreadDocked ||
          (hasUnreadPosition &&
            !unreadClearedLocally &&
            unreadDockHandledScopeRef.current !== unreadScopeKey)
        ? "top"
        : "bottom";

  const showReturnPill = returnStack.length > 0;
  const showScrollToBottomFab =
    !isAtLiveTail ||
    scrolledAwayFromBottom ||
    (anchorMode.kind === "around" && anchorMode.reason === "jump");

  return (
    <div className="flex min-h-0 flex-1 flex-col overflow-hidden bg-background">
      {/* Single highest-priority status banner */}
      <StatusBanner
        channelTelegram={chTg}
        fromBackup={fromBackup}
        activeChatType={sessTg?.chatType}
      />

      {/* 38px Multi-Pinned Message Bar — hidden in L3 Expanded Browse mode */}
      {!isL3Expanded && (
        <PinnedBar
          sessionID={session.id}
          subsessionID={subsessionID}
          onJumpToMessage={handleJumpToPinned}
          onViewAllPinned={onOpenPinnedSearch}
        />
      )}

      <div className="relative flex min-h-0 flex-1 overflow-hidden">
        {/* Main wide message canvas — hidden in L3 Expanded Browse mode */}
        <div className={isL3Expanded ? "hidden" : "flex min-h-0 min-w-0 flex-1 flex-col"}>
          <div
            ref={streamWrapperRef}
            onClick={() => {
              if (!allowAutoMarkRead) onUserInteract?.();
            }}
            onPointerDown={() => {
              if (!allowAutoMarkRead) onUserInteract?.();
              handleUserScrollGesture();
            }}
            onWheel={() => {
              if (!allowAutoMarkRead) onUserInteract?.();
              handleUserScrollGesture();
            }}
            onTouchMove={() => {
              if (!allowAutoMarkRead) onUserInteract?.();
              handleUserScrollGesture();
            }}
            onKeyDown={(ev) => {
              if (!allowAutoMarkRead) onUserInteract?.();
              if (
                ev.key === "ArrowDown" ||
                ev.key === "ArrowUp" ||
                ev.key === "PageDown" ||
                ev.key === "PageUp" ||
                ev.key === "Home" ||
                ev.key === "End" ||
                ev.key === " "
              ) {
                handleUserScrollGesture();
              }
            }}
            onMouseUp={evaluateSelectionQuote}
            onKeyUp={evaluateSelectionQuote}
            className="relative flex min-h-0 flex-1 flex-col overflow-hidden"
          >
            {/* Single Unified Bidirectional Message List (SPEC v3.0-r3 §3.1 + M5 at-end) */}
            <mk-scroll-view
              key={anchorKey}
              ref={scrollRef}
              data-testid="message-scroll-view"
              data-anchor-mode={anchorMode.kind}
              data-anchor-reason={anchorMode.kind === "around" ? anchorMode.reason : "latest"}
              anchor={scrollAnchor}
              at-end={anchorMode.kind === "latest" || isAtLiveTail ? "true" : "false"}
              onmk-reach-start={handleReachStart}
              onmk-reach-end={handleReachEnd}
              onWheel={(ev) => {
                const el = ev.currentTarget as HTMLElement;
                if (
                  ev.deltaY > 0 &&
                  el.clientHeight > 0 &&
                  el.scrollHeight - el.scrollTop - el.clientHeight <= 4
                ) {
                  scheduleVisibleReadCheck(el);
                }
                if (anchorMode.kind === "around" && messagesSettled && !messagesQuery.isError) {
                  if (
                    ev.deltaY > 0 &&
                    el.scrollHeight - el.scrollTop - el.clientHeight < 240 &&
                    messagesQuery.hasNextPage &&
                    !messagesQuery.isFetchingNextPage
                  ) {
                    loadNewerAround();
                  } else if (
                    ev.deltaY < 0 &&
                    el.scrollTop < 240 &&
                    messagesQuery.hasPreviousPage &&
                    !messagesQuery.isFetchingPreviousPage
                  ) {
                    loadOlderAround();
                  }
                }
              }}
              onKeyDown={(ev) => {
                if (anchorMode.kind !== "around" || !messagesSettled || messagesQuery.isError) return;
                const el = ev.currentTarget as HTMLElement;
                if (
                  (ev.key === "ArrowDown" || ev.key === "PageDown" || ev.key === "End" || ev.key === " ") &&
                  el.scrollHeight - el.scrollTop - el.clientHeight < 240 &&
                  messagesQuery.hasNextPage &&
                  !messagesQuery.isFetchingNextPage
                ) {
                  loadNewerAround();
                } else if (
                  (ev.key === "ArrowUp" || ev.key === "PageUp" || ev.key === "Home") &&
                  el.scrollTop < 240 &&
                  messagesQuery.hasPreviousPage &&
                  !messagesQuery.isFetchingPreviousPage
                ) {
                  loadOlderAround();
                }
              }}
              onScroll={(ev) => {
                setSelectionQuote(null);
                const el = ev.currentTarget as HTMLElement;
                const programmatic = isProgrammaticScrollEvent(el);
                if (el.scrollHeight > 0 && el.clientHeight > 0) {
                  const dist = Math.max(0, el.scrollHeight - el.scrollTop - el.clientHeight);
                  setScrolledAwayFromBottom(dist > 80);
                }
                if (!programmatic) {
                  scheduleVisibleReadCheck(el);
                }
                if (anchorMode.kind === "around" && messagesSettled && !messagesQuery.isError) {
                  if (
                    el.scrollTop < 240 &&
                    messagesQuery.hasPreviousPage &&
                    !messagesQuery.isFetchingPreviousPage
                  ) {
                    loadOlderAround();
                  } else if (
                    el.scrollHeight - el.scrollTop - el.clientHeight < 240 &&
                    messagesQuery.hasNextPage &&
                    !messagesQuery.isFetchingNextPage
                  ) {
                    loadNewerAround();
                  }
                }
              }}
              className="min-h-0 flex-1 overflow-y-auto bg-background"
            >
              <div ref={streamContentRef} className="flex flex-col gap-0.5 py-2">
                {anchorMode.kind === "around" ? (
                  <>
                    {messagesQuery.isFetchingPreviousPage && (
                      <div
                        role="status"
                        aria-label={copy.jumpWindowLoading}
                        data-testid="around-loading-older"
                        className="flex justify-center py-2 text-muted-foreground"
                      >
                        <mk-icon name="loader-circle" size={16} className="animate-spin" />
                      </div>
                    )}

                    {aroundOfflineBoundary && (
                      <div
                        role="status"
                        data-testid="jump-window-offline-boundary"
                        className="mx-5 my-1.5 flex flex-wrap items-center justify-center gap-2 rounded-control border border-warning bg-warning-soft px-3 py-1.5 text-center text-xs text-warning"
                      >
                        <span>{copy.jumpWindowOfflineBoundary}</span>
                        <button
                          type="button"
                          data-testid="around-boundary-retry"
                          onClick={() => void messagesQuery.refetch()}
                          className="inline-flex h-6 items-center gap-1 rounded-control border border-border bg-background px-2 text-xs font-medium text-foreground transition-colors hover:bg-muted"
                        >
                          <mk-icon name="rotate-cw" size={11} />
                          <span>{copy.jumpWindowRetry}</span>
                        </button>
                      </div>
                    )}

                    {anchorMode.reason === "jump" &&
                      messagesSettled &&
                      !aroundTargetExistsInLoaded &&
                      (aroundTargetDeleted || aroundTargetExplicitlyMissing) &&
                      !messagesQuery.isError && (
                        <div
                          role="status"
                          data-testid="jump-window-target-missing"
                          className="mx-5 my-1.5 rounded-control border border-border bg-muted/60 px-3 py-1.5 text-center text-xs text-muted-foreground"
                        >
                          {aroundTargetDeleted
                            ? copy.jumpWindowTargetDeleted
                            : copy.jumpWindowTargetNotFound}
                        </div>
                      )}

                    {messagesQuery.isError && (
                      <div
                        role="alert"
                        data-testid="jump-window-error"
                        className="mx-5 my-1.5 flex items-center justify-center gap-2 text-xs text-destructive"
                      >
                        <span>{copy.jumpWindowLoadFailedRetry}</span>
                        <button
                          type="button"
                          data-testid="jump-window-retry"
                          onClick={() => {
                            if (messagesQuery.isFetchNextPageError) {
                              loadNewerAround();
                            } else if (messagesQuery.isFetchPreviousPageError) {
                              loadOlderAround();
                            } else {
                              void messagesQuery.refetch();
                            }
                          }}
                          className="inline-flex h-6 items-center gap-1 rounded-control border border-border bg-background px-2 text-xs font-medium text-foreground transition-colors hover:bg-muted"
                        >
                          <mk-icon name="rotate-cw" size={11} />
                          <span>{copy.jumpWindowRetry}</span>
                        </button>
                      </div>
                    )}
                  </>
                ) : (
                  <div
                    data-testid="history-coverage-bar"
                    className="tabular flex flex-wrap items-center justify-center gap-2.5 px-5 pb-2 pt-1 text-xs text-muted-foreground"
                  >
                    {messagesQuery.hasNextPage && (
                      <button
                        type="button"
                        data-testid="load-earlier-btn"
                        disabled={messagesQuery.isFetchingNextPage}
                        onClick={handleReachStart}
                        className="inline-flex min-h-6 shrink-0 items-center gap-1 whitespace-nowrap rounded-control border border-input bg-background px-2 py-0.5 text-xs font-medium text-foreground transition-colors hover:bg-muted disabled:opacity-60"
                      >
                        <mk-icon name="rotate-ccw" size={12} />
                        <span>
                          {messagesQuery.isFetchingNextPage
                            ? copy.historyLoadingMore
                            : copy.historyLoadMoreLocal}
                        </span>
                      </button>
                    )}

                    {isBot ? (
                      <span>{copy.botHistoryNote}</span>
                    ) : isConfirmedUser ? (
                      historySync?.state === "complete" ? (
                        <span>{copy.historyComplete}</span>
                      ) : (
                        <>
                          <span>
                            {historySync?.oldestMessageTime
                              ? copy.historySyncedTo(formatDateTime(historySync.oldestMessageTime, locale))
                              : copy.historyNoEarlierLocal}
                          </span>
                          {historySync?.state === "paused_flood_wait" && historySync.retryAfterSeconds > 0 && (
                            <span className="text-warning">
                              {copy.historyPausedFlood(historySync.retryAfterSeconds)}
                            </span>
                          )}
                          {!fromBackup && !membershipReadOnly && (
                            <button
                              type="button"
                              data-testid="backfill-history-btn"
                              disabled={backfillMutation.isPending || historySync?.state === "running"}
                              onClick={() => backfillMutation.mutate({ maxPages: 5 })}
                              className="inline-flex min-h-6 shrink-0 items-center gap-1 whitespace-nowrap rounded-control border border-input bg-background px-2 py-0.5 text-xs font-medium text-foreground transition-colors hover:bg-muted disabled:opacity-60"
                            >
                              <mk-icon name="rotate-ccw" size={12} />
                              <span>
                                {backfillMutation.isPending || historySync?.state === "running"
                                  ? copy.historyBackfilling
                                  : copy.historyBackfill}
                              </span>
                            </button>
                          )}
                        </>
                      )
                    ) : null}
                  </div>
                )}

                {messagesQuery.isPending ? (
                  <div className="py-10 text-center text-xs text-muted-foreground">{copy.loading}</div>
                ) : isEmptyDirectChat ? (
                  <div
                    data-testid="empty-direct-chat"
                    className="mx-auto flex max-w-sm flex-col items-center gap-1.5 px-6 py-12 text-center"
                  >
                    <mk-avatar
                      key={`${session.id}:${session.avatarURL || ""}:${reconnectEpoch}`}
                      src={session.avatarURL || ""}
                      name={sessionTitle}
                      seed={session.id}
                      size={56}
                      shape="circle"
                    />
                    <h3 className="m-0 mt-1 text-sm font-semibold text-foreground">{sessionTitle}</h3>
                    {sessionUsernames[0] && `@${sessionUsernames[0]}`.toLowerCase() !== sessionTitle.toLowerCase() && (
                      <span className="text-xs text-muted-foreground">@{sessionUsernames[0]}</span>
                    )}
                    <p className="m-0 mt-2 text-xs leading-relaxed text-muted-foreground">
                      {copy.emptyDirectChatHint}
                    </p>
                  </div>
                ) : messageGroups.length === 0 ? (
                  !messagesQuery.isError && (
                    <div className="py-12 text-center text-xs text-muted-foreground">{copy.noMessages}</div>
                  )
                ) : (
                  renderMessageStreamGroups(messageGroups)
                )}

                {anchorMode.kind === "around" && messagesQuery.isFetchingNextPage && !messagesQuery.isPending && (
                  <div
                    role="status"
                    aria-label={copy.jumpWindowLoading}
                    data-testid="around-loading-newer"
                    className="flex justify-center py-2 text-muted-foreground"
                  >
                    <mk-icon name="loader-circle" size={16} className="animate-spin" />
                  </div>
                )}
              </div>
            </mk-scroll-view>

            {/* Floating text-selection quote bar ("引用所选") */}
            {selectionQuote && (
              <div
                data-testid="selection-quote-bar"
                style={{ left: `${selectionQuote.left}px`, top: `${selectionQuote.top}px` }}
                onMouseDown={(ev) => ev.preventDefault()}
                className="absolute z-20 flex -translate-x-1/2 items-center gap-0.5 rounded-card border border-border bg-popover p-0.5 shadow-popover"
              >
                <button
                  type="button"
                  data-testid="selection-quote-btn"
                  onClick={() => {
                    setEditTarget(undefined);
                    setReplyDraft({
                      message: selectionQuote.message,
                      quote: selectionQuote.quote,
                    });
                    setSelectionQuote(null);
                    try {
                      window.getSelection()?.removeAllRanges();
                    } catch {
                      // Ignore selection clear error.
                    }
                  }}
                  className="inline-flex h-7 items-center gap-1.5 rounded-control px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-hover"
                >
                  <QuoteMarkIcon size={13} className="shrink-0 text-muted-foreground" />
                  <span>{copy.quoteSelectionAction}</span>
                </button>
                <button
                  type="button"
                  data-testid="selection-copy-btn"
                  onClick={() => {
                    void copyText(selectionQuote.quote.text).then(() => toast.success(copy.copiedToast));
                    setSelectionQuote(null);
                  }}
                  className="inline-flex h-7 items-center gap-1.5 rounded-control px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-hover"
                >
                  <mk-icon name="copy" size={13} className="shrink-0 text-muted-foreground" />
                  <span>{copy.copySelectionAction}</span>
                </button>
              </div>
            )}

            {/* Floating bottom-right .fabs ("回到刚才的位置" + "回到最新消息 ↓") */}
            {(showReturnPill || showScrollToBottomFab) && (
              <div
                data-testid="stream-fabs"
                className="pointer-events-none absolute bottom-3.5 right-5 z-10 flex flex-col items-end gap-2"
              >
                {showReturnPill && (
                  <button
                    type="button"
                    data-testid="jump-window-return-pill"
                    onClick={returnToPreviousPosition}
                    className="pointer-events-auto inline-flex h-8 items-center gap-1.5 rounded-full bg-popover px-3 text-xs font-medium text-foreground shadow-popover transition-colors hover:bg-muted"
                  >
                    <mk-icon name="corner-up-left" size={13} className="shrink-0 text-muted-foreground" />
                    <span>{copy.returnToPreviousPosition}</span>
                  </button>
                )}
                {showScrollToBottomFab && (
                  <button
                    type="button"
                    data-testid="scroll-to-bottom-fab"
                    aria-label={copy.jumpToLatest}
                    title={copy.jumpToLatest}
                    onClick={scrollToLatest}
                    className="pointer-events-auto relative inline-flex h-9 w-9 items-center justify-center rounded-full bg-popover text-foreground shadow-popover transition-colors hover:bg-muted"
                  >
                    <mk-icon name="arrow-down" size={16} className="shrink-0" />
                    {remainingUnreadCount > 0 && (
                      <span
                        data-testid="scroll-to-bottom-unread-badge"
                        className="pointer-events-none absolute -top-2 left-1/2 -translate-x-1/2 tg-brand-badge tabular inline-flex h-[18px] min-w-[18px] items-center justify-center rounded-full px-1.5 text-[11px] font-semibold leading-none shadow-sm"
                      >
                        {formatUnreadCount(remainingUnreadCount, "badge")}
                      </span>
                    )}
                  </button>
                )}
              </div>
            )}
          </div>

          {/* Bottom Composer or Read-only footer */}
          <div
            className={composerRightClearance ? "pr-[364px]" : undefined}
            onFocus={() => {
              if (!allowAutoMarkRead) onUserInteract?.();
            }}
          >
            {showComposer ? (
              <TelegramComposer
                sessionID={session.id}
                targetLabel={activeTopic?.title || sessionTitle}
                accountType={accountType}
                botAccountUsername={chTg?.username}
                chatType={sessTg?.chatType}
                botCommands={sessTg?.botCommands}
                channelBotCommands={chTg?.botCommands}
                mentionCandidates={recentMentionCandidates}
                enableMentionSearch={Boolean(
                  isConfirmedUser &&
                    !readOnly &&
                    (sessTg?.chatType === "group" || sessTg?.chatType === "supergroup"),
                )}
                externalCommandInsert={pendingCommandInsert}
                initialDraft={initialDraft}
                onDraftChange={onDraftChange}
                replyDraft={replyDraft}
                editTarget={editTarget}
                disabled={readOnly}
                submitting={sendMutation.isPending || editMutation.isPending}
                onClearReply={() => setReplyDraft(undefined)}
                onClearEdit={() => setEditTarget(undefined)}
                onSubmitSend={(payload) => sendMutation.mutateAsync(payload)}
                onSubmitEdit={(messageID, content, parseMode) =>
                  editMutation.mutateAsync({ messageID, content, parseMode })
                }
              />
            ) : isPeerDeleted ? (
              <div
                data-testid="deleted-peer-footer"
                className="flex min-h-[52px] shrink-0 items-center gap-2 border-t border-border-subtle bg-background px-6 py-2.5 text-xs text-muted-foreground"
              >
                <span>{copy.deletedAccountFooter}</span>
              </div>
            ) : isPeerBlocked ? (
              <div
                data-testid={isBotPeer ? "stopped-bot-footer" : "blocked-user-footer"}
                className="flex min-h-[52px] shrink-0 flex-wrap items-center justify-between gap-3 border-t border-border-subtle bg-background px-6 py-2.5 text-xs text-muted-foreground"
              >
                <span className="min-w-0 flex-1">
                  {isBotPeer
                    ? copy.stoppedBotFooter(sessionTitle)
                    : copy.blockedUserFooter(sessionTitle)}
                </span>
                {canUserOnlineWrite && (
                  <button
                    type="button"
                    data-testid={isBotPeer ? "footer-restart-bot-btn" : "footer-unblock-user-btn"}
                    disabled={footerUnblockMutation.isPending}
                    onClick={() => footerUnblockMutation.mutate({ restartBot: isBotPeer })}
                    className="inline-flex h-[30px] shrink-0 items-center justify-center rounded-control border border-border bg-card px-3 text-xs font-medium text-foreground transition-colors hover:bg-muted disabled:opacity-60"
                  >
                    {isBotPeer ? copy.restartBotBtn : copy.actionUnblockUser}
                  </button>
                )}
              </div>
            ) : isPreviewMembership ? (
              <div
                data-testid="membership-preview-footer"
                className="flex min-h-12 shrink-0 flex-wrap items-center justify-between gap-3 border-t border-border bg-background px-5 py-2.5 text-xs"
              >
                <div className="flex min-w-0 flex-1 items-center gap-2 text-muted-foreground">
                  <mk-icon name="info" size={14} className="shrink-0" />
                  {joinStatus ? (
                    <span
                      role="status"
                      data-testid="membership-join-status"
                      className="text-foreground"
                    >
                      {joinStatus.status === "request_sent"
                        ? copy.membershipRequestSentStatus
                        : copy.membershipVerificationRequiredStatus(
                            joinStatus.botUsername
                              ? `@${joinStatus.botUsername.replace(/^@+/, "")}`
                              : joinStatus.botID
                                ? joinStatus.botID
                                : copy.membershipVerificationBotFallback,
                          )}
                    </span>
                  ) : (
                    <span>{copy.membershipPreviewFooter}</span>
                  )}
                </div>
                {canUserOnlineWrite && !joinStatus && (
                  <button
                    type="button"
                    data-testid="membership-join-btn"
                    disabled={joinMutation.isPending}
                    onClick={() => joinMutation.mutate()}
                    className="inline-flex h-8 shrink-0 items-center justify-center rounded-control bg-primary px-3.5 text-xs font-medium text-primary-foreground transition-opacity hover:opacity-90 disabled:opacity-60"
                  >
                    {joinMutation.isPending ? copy.membershipJoiningBtn : copy.membershipJoinBtn}
                  </button>
                )}
              </div>
            ) : isLeftMembership ? (
              <div
                data-testid="membership-left-footer"
                className="flex min-h-12 shrink-0 flex-wrap items-center justify-between gap-3 border-t border-border bg-background px-5 py-2.5 text-xs"
              >
                <div className="flex min-w-0 flex-1 items-center gap-2 text-muted-foreground">
                  <LockIcon size={14} className="shrink-0" />
                  {isBot ? (
                    <span data-testid="bot-left-readonly-notice">
                      {copy.membershipLeftBotFooter}
                    </span>
                  ) : joinStatus ? (
                    <span
                      role="status"
                      data-testid="membership-join-status"
                      className="text-foreground"
                    >
                      {joinStatus.status === "request_sent"
                        ? copy.membershipRequestSentStatus
                        : copy.membershipVerificationRequiredStatus(
                            joinStatus.botUsername
                              ? `@${joinStatus.botUsername.replace(/^@+/, "")}`
                              : joinStatus.botID
                                ? joinStatus.botID
                                : copy.membershipVerificationBotFallback,
                          )}
                    </span>
                  ) : (
                    <span>
                      {isPublicChannelOrSupergroup
                        ? copy.membershipLeftPublicFooter
                        : copy.membershipLeftPrivateFooter}
                    </span>
                  )}
                </div>
                {!isBot && isPublicChannelOrSupergroup && canUserOnlineWrite && !joinStatus && (
                  <button
                    type="button"
                    data-testid="membership-rejoin-btn"
                    disabled={joinMutation.isPending}
                    onClick={() => joinMutation.mutate()}
                    className="inline-flex h-8 shrink-0 items-center justify-center rounded-control border border-input bg-card px-3.5 text-xs font-medium text-foreground transition-colors hover:bg-muted disabled:opacity-60"
                  >
                    {joinMutation.isPending ? copy.membershipJoiningBtn : copy.membershipRejoinBtn}
                  </button>
                )}
              </div>
            ) : isBroadcast && sessTg?.canPost === false ? (
              <div
                data-testid="readonly-channel-footer"
                className="flex min-h-[52px] shrink-0 flex-wrap items-center justify-between gap-3 border-t border-border-subtle bg-background px-6 py-2.5 text-xs text-muted-foreground"
              >
                <div className="flex min-w-0 flex-1 items-center gap-1.5">
                  <LockIcon size={13} className="shrink-0" />
                  <span>{copy.readonlyChannelFooter}</span>
                </div>
                <div className="flex shrink-0 items-center gap-2">
                  {linkedDiscussionSessionID && onOpenSession && (
                    <button
                      type="button"
                      data-testid="channel-footer-open-discussion-btn"
                      onClick={() => onOpenSession(linkedDiscussionSessionID)}
                      className="inline-flex h-[30px] shrink-0 items-center justify-center rounded-control border border-border bg-card px-3 text-xs font-medium text-foreground transition-colors hover:bg-muted"
                    >
                      {copy.openDiscussionGroup}
                    </button>
                  )}
                  {canUserOnlineWrite && (
                    <div className="relative">
                      <button
                        type="button"
                        data-testid="channel-footer-mute-btn"
                        aria-haspopup="menu"
                        aria-expanded={channelFooterMuteOpen}
                        disabled={channelMuteMutation.isPending}
                        onClick={() => setChannelFooterMuteOpen((v) => !v)}
                        className="inline-flex h-[30px] shrink-0 items-center justify-center gap-1.5 rounded-control border border-border bg-card px-3 text-xs font-medium text-foreground transition-colors hover:bg-muted disabled:opacity-60"
                      >
                        <mk-icon name={effectiveMuted ? "bell-off" : "bell"} size={13} />
                        <span>{effectiveMuted ? copy.actionUnmute : copy.actionMute}</span>
                      </button>
                      <MuteDurationMenu
                        open={channelFooterMuteOpen}
                        muted={effectiveMuted}
                        muteUntil={effectiveMuteUntil}
                        align="right"
                        placement="top"
                        onSelect={(choice) => channelMuteMutation.mutate(choice)}
                        onClose={() => setChannelFooterMuteOpen(false)}
                      />
                    </div>
                  )}
                </div>
              </div>
            ) : activeTopic?.closed ? (
              <div
                data-testid="closed-topic-footer"
                className="flex min-h-10 shrink-0 items-center justify-center gap-1.5 border-t border-border bg-background px-4 py-2 text-center text-xs text-muted-foreground"
              >
                <LockIcon size={13} className="shrink-0" />
                <span>{copy.topicClosedNotice}</span>
              </div>
            ) : null}
          </div>
        </div>

        {/* Right slide-out Discussion Drawer */}
        {commentsOpen && discussionPost && (
          <DiscussionDrawer
            key={`${discussionPost.sessionID}:${discussionPost.id}`}
            post={discussionPost}
            sessions={sessions}
            readOnly={readOnly}
            layoutMode={inspectorLayoutMode}
            floatBottomClearance={floatBottomClearance}
            onSelectSender={setSelectedSender}
            onOpenMention={onOpenMention}
            onOpenTelegramLink={onOpenTelegramLink}
            onOpenSession={(sid) => {
              closeRightPanel();
              onOpenSession?.(sid);
            }}
            onClose={closeRightPanel}
          />
        )}

        {/* L2 348px / L3 Expanded Inspector Panel */}
        <InspectorPanel
          open={detailsOpen}
          viewMode={inspectorViewMode}
          layoutMode={inspectorLayoutMode}
          floatBottomClearance={floatBottomClearance}
          expanded={inspectorExpanded}
          onExpandedChange={setInspectorExpanded}
          channel={channel}
          accountType={accountType}
          session={session}
          sessions={sessions}
          subsessionID={subsessionID}
          fromBackup={fromBackup}
          readOnly={fromBackup || !effectiveCanWrite || !upstreamOnline}
          liveTranscripts={liveTranscripts}
          stack={inspectorStack}
          onPushTarget={(nextTarget) => {
            onSetInspectorViewMode?.("info");
            setInspectorStack((prev) => {
              const top = prev[prev.length - 1];
              if (top?.peerID === nextTarget.peerID) return prev;
              return [...prev, nextTarget];
            });
          }}
          onPopTarget={() => {
            setInspectorStack((prev) => (prev.length > 1 ? prev.slice(0, -1) : prev));
          }}
          onClose={closeDetails}
          onSearchInChat={() => {
            closeDetails();
            onToggleSearch?.();
          }}
          onOpenSession={(sid, mid) => onOpenSession?.(sid, mid)}
          onJumpToMessage={handleJumpToPinned}
          onOpenLightbox={openLightbox}
        />
      </div>

      {/* Album / Media Lightbox */}
      <mk-lightbox
        ref={lightboxRef}
        open={lightboxState.open}
        index={lightboxState.index}
        items={lightboxState.items}
        onmk-open-change={(ev) => {
          if (!ev.detail.open) {
            setLightboxState((prev) => ({ ...prev, open: false }));
          }
        }}
        onmk-index-change={(ev) => {
          setLightboxState((prev) => ({ ...prev, index: ev.detail.index }));
        }}
      />

      {selectedSender && (
        <UserProfilePopover
          sender={selectedSender}
          channel={channel}
          accountType={accountType}
          sessions={sessions}
          hasDirectChat={Boolean(sessions?.some((s) => s.id === selectedSender.id))}
          readOnly={fromBackup || !effectiveCanWrite || !upstreamOnline}
          onClose={() => setSelectedSender(null)}
          onOpenDirectChat={(sid) => onOpenSession?.(sid)}
          onViewFullProfile={(target) => {
            const rootTarget = buildRootInspectorTarget(session);
            if (target.peerID === rootTarget.peerID) {
              setInspectorStack([rootTarget]);
            } else {
              setInspectorStack([rootTarget, target]);
            }
            openDetails();
          }}
        />
      )}

      {forwardMessageTarget && (
        <ForwardMessagesDialog
          open={Boolean(forwardMessageTarget)}
          fromSessionID={session.id}
          messageIDs={[forwardMessageTarget.id]}
          sessions={sessions}
          canWriteUpstream={canUpstreamWrite}
          onClose={() => setForwardMessageTarget(null)}
        />
      )}

      {reportMessageTarget && (
        <MessageReportDialog
          open={Boolean(reportMessageTarget)}
          sessionID={session.id}
          messageIDs={[reportMessageTarget.id]}
          canWriteUpstream={canUserOnlineWrite}
          onClose={() => setReportMessageTarget(null)}
        />
      )}

      {deleteMessageTarget && (
        <ConfirmActionDialog
          open={Boolean(deleteMessageTarget)}
          title={copy.confirmDeleteMessageTitle}
          description={copy.confirmDeleteMessageBody}
          confirmLabel={copy.deleteAction}
          danger={true}
          pending={deleteMutation.isPending}
          canWriteUpstream={canUpstreamWrite}
          error={deleteConfirmError}
          onConfirm={() => {
            deleteMutation.mutate(deleteMessageTarget.id);
          }}
          onCancel={() => {
            if (deleteMutation.isPending) return;
            setDeleteMessageTarget(null);
            setDeleteConfirmError(null);
          }}
        />
      )}
    </div>
  );
}
