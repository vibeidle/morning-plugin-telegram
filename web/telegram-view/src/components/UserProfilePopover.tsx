import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  extractErrorCode,
  fetchContactDetail,
  fetchPeerProfile,
  openSession,
} from "@/bridge/api";
import { useHostContext } from "@/bridge/host-context";
import { useAvatarOverrides } from "@/hooks/useAvatarOverrides";
import { usePresenceMap, useRegisterPresenceIDs } from "@/hooks/usePresencePolling";
import { formatPeerLabel, formatPresenceText, isPresenceOnline } from "@/lib/format";
import { getCopy } from "@/locales/i18n";
import {
  getContactTelegram,
  getContactUsernames,
  getPeerProfileUsernames,
  type AccountType,
  type Channel,
  type PeerKind,
  type Session,
} from "@/types/telegram";
import type { InspectorTarget } from "./InspectorPanel";

export interface AnchorRect {
  top: number;
  left: number;
  right: number;
  bottom: number;
  width: number;
  height: number;
}

export interface SelectedSender {
  id: string;
  name: string;
  username?: string;
  avatarURL?: string;
  isSelf?: boolean;
  sourceSessionID?: string;
  sourceMessageID?: string;
  anchorRect?: AnchorRect;
}

const POPOVER_WIDTH = 300;
const POPOVER_ESTIMATED_HEIGHT = 220;
const VIEWPORT_MARGIN = 8;

function computePopoverCoords(
  anchorRect: AnchorRect | undefined,
  cardWidth: number,
  cardHeight: number,
): { left: number; top: number } {
  const vw = typeof window !== "undefined" && window.innerWidth > 0 ? window.innerWidth : 1280;
  const vh = typeof window !== "undefined" && window.innerHeight > 0 ? window.innerHeight : 800;
  const w = Math.min(cardWidth || POPOVER_WIDTH, vw - VIEWPORT_MARGIN * 2);
  const h = cardHeight || POPOVER_ESTIMATED_HEIGHT;

  if (!anchorRect || (anchorRect.width === 0 && anchorRect.height === 0 && anchorRect.left === 0 && anchorRect.top === 0)) {
    return {
      left: Math.max(VIEWPORT_MARGIN, Math.round((vw - w) / 2)),
      top: Math.max(VIEWPORT_MARGIN, Math.min(120, Math.round((vh - h) / 2))),
    };
  }

  const left = Math.round(
    Math.max(VIEWPORT_MARGIN, Math.min(anchorRect.left, vw - w - VIEWPORT_MARGIN)),
  );
  const belowTop = anchorRect.bottom + 6;
  const top =
    belowTop + h <= vh - VIEWPORT_MARGIN
      ? Math.round(belowTop)
      : Math.round(Math.max(VIEWPORT_MARGIN, anchorRect.top - h - 6));

  return { left, top };
}

export function UserProfilePopover({
  sender,
  accountType,
  hasDirectChat = false,
  readOnly = false,
  onClose,
  onOpenDirectChat,
  onViewFullProfile,
}: {
  sender: SelectedSender;
  channel?: Channel;
  accountType?: AccountType;
  sessions?: readonly Session[];
  hasDirectChat?: boolean;
  readOnly?: boolean;
  onClose: () => void;
  onOpenDirectChat?: (sessionID: string) => void;
  onViewFullProfile?: (target: InspectorTarget) => void;
}) {
  const { channelID, locale, copyText: bridgeCopyText, toast } = useHostContext();
  const { notifyAvatarResolved, reconnectEpoch } = useAvatarOverrides();
  const copy = getCopy(locale);
  const queryClient = useQueryClient();
  const presenceMap = usePresenceMap();
  const cardRef = useRef<HTMLDivElement>(null);
  const [openError, setOpenError] = useState<string | null>(null);
  const [coords, setCoords] = useState<{ left: number; top: number }>(() =>
    computePopoverCoords(sender.anchorRect, POPOVER_WIDTH, POPOVER_ESTIMATED_HEIGHT),
  );

  const isConfirmedUser = accountType === "user";
  const presenceIDs = useMemo(
    () => (isConfirmedUser && sender.id && /^\d+$/.test(sender.id) ? [sender.id] : []),
    [isConfirmedUser, sender.id],
  );
  useRegisterPresenceIDs("user-popover", presenceIDs);

  useEffect(() => {
    setOpenError(null);
  }, [sender.id]);

  useLayoutEffect(() => {
    const el = cardRef.current;
    const rect = el?.getBoundingClientRect();
    const next = computePopoverCoords(
      sender.anchorRect,
      rect?.width || POPOVER_WIDTH,
      rect?.height || POPOVER_ESTIMATED_HEIGHT,
    );
    setCoords((prev) => (prev.left === next.left && prev.top === next.top ? prev : next));
  }, [sender.anchorRect, sender.id]);

  useEffect(() => {
    const onKeyDown = (ev: KeyboardEvent) => {
      if (ev.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [onClose]);

  const contactQuery = useQuery({
    queryKey: ["contact-detail", channelID, sender.id],
    enabled: Boolean(sender.id && /^\d+$/.test(sender.id)),
    retry: false,
    staleTime: 60_000,
    queryFn: ({ signal }) => fetchContactDetail(sender.id, signal),
  });

  const profileQuery = useQuery({
    queryKey: ["peer-profile", channelID, sender.id],
    enabled: Boolean(sender.id && !readOnly && isConfirmedUser),
    retry: false,
    staleTime: 60_000,
    queryFn: () =>
      fetchPeerProfile({
        peerID: sender.id,
        ...(sender.sourceSessionID ? { sourceSessionID: sender.sourceSessionID } : {}),
        ...(sender.sourceMessageID ? { sourceMessageID: sender.sourceMessageID } : {}),
      }),
  });

  const openSessionMutation = useMutation({
    mutationFn: () =>
      openSession({
        peerID: sender.id,
        ...(sender.sourceSessionID ? { sourceSessionID: sender.sourceSessionID } : {}),
        ...(sender.sourceMessageID ? { sourceMessageID: sender.sourceMessageID } : {}),
      }),
    onSuccess: (opened: Session) => {
      setOpenError(null);
      const targetID = opened?.id || sender.id;
      if (opened && opened.id) {
        queryClient.setQueryData(["session-detail", channelID, opened.id], {
          data: opened,
          fromBackup: false,
          seq: Date.now(),
        });
      }
      void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
      onOpenDirectChat?.(targetID);
      onClose();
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

  const contact = contactQuery.data?.data;
  const profile = profileQuery.data && profileQuery.data.peerID ? profileQuery.data : undefined;

  useEffect(() => {
    if (profile?.peerID && profileQuery.dataUpdatedAt > 0) {
      notifyAvatarResolved(profile.peerID, profile.avatarURL);
    }
  }, [profile?.peerID, profile?.avatarURL, profileQuery.dataUpdatedAt, notifyAvatarResolved]);
  const tg = getContactTelegram(contact);
  const profileUsernames = getPeerProfileUsernames(profile);
  const contactUsernames = getContactUsernames(contact);
  const allUsernames = (() => {
    const seen = new Set<string>();
    const list: string[] = [];
    const push = (u?: string) => {
      const clean = u?.trim().replace(/^@+/, "");
      if (!clean) return;
      const key = clean.toLowerCase();
      if (seen.has(key)) return;
      seen.add(key);
      list.push(clean);
    };
    for (const u of profileUsernames) push(u);
    for (const u of contactUsernames) push(u);
    push(sender.username);
    return list;
  })();

  const primaryUsername = allUsernames[0];
  const { title: displayName, handle: displayHandle } = formatPeerLabel(
    profile?.title || contact?.displayName || contact?.name || sender.name,
    primaryUsername,
    sender.id,
  );
  const avatarURL = profile?.avatarURL || contact?.avatarURL || sender.avatarURL || "";
  const isBot = Boolean(profile?.peerKind === "bot" || tg?.isBot || contact?.payload?.isBot);
  const isDeleted = Boolean(profile?.isDeleted ?? tg?.isDeleted ?? contact?.payload?.isDeleted);
  const bio = profile?.bio || contact?.signature || "";
  const commonChatsCount =
    isConfirmedUser && !sender.isSelf && !isDeleted && !isBot && typeof profile?.commonChatsCount === "number"
      ? profile.commonChatsCount
      : 0;
  const livePresence = isConfirmedUser ? (presenceMap[sender.id] ?? profile?.presence) : undefined;
  const online = isConfirmedUser && !isBot && isPresenceOnline(livePresence);
  const presenceLabel = isDeleted
    ? copy.deletedAccountLabel
    : formatPresenceText(livePresence, locale, isBot);

  // User accounts can open an existing DM or initiate a brand-new empty DM via session.open
  const canOpenDirectChat =
    isConfirmedUser &&
    !sender.isSelf &&
    !isDeleted &&
    /^\d+$/.test(sender.id) &&
    Boolean(onOpenDirectChat) &&
    (hasDirectChat || !readOnly);

  const handleCopy = (text: string) => {
    if (!text) return;
    void bridgeCopyText(text).then(
      () => toast.success(copy.copiedToast),
      () => {},
    );
  };

  const handleDirectChatClick = () => {
    if (openSessionMutation.isPending) return;
    setOpenError(null);
    if (hasDirectChat) {
      onOpenDirectChat?.(sender.id);
      onClose();
      return;
    }
    openSessionMutation.mutate();
  };

  const handleViewFullProfile = () => {
    if (!onViewFullProfile) return;
    const peerKind: PeerKind = isBot ? "bot" : "user";
    onViewFullProfile({
      peerID: sender.id,
      peerKind,
      sourceSessionID: sender.sourceSessionID,
      sourceMessageID: sender.sourceMessageID,
      fallbackTitle: displayName,
      fallbackUsername: primaryUsername,
      fallbackUsernames: allUsernames,
      fallbackAvatarURL: avatarURL,
    });
    onClose();
  };

  return (
    <>
      {/* Transparent click-catcher (NO bg-scrim darkening backdrop) */}
      <button
        type="button"
        data-testid="user-profile-backdrop"
        aria-label={copy.closeLabel}
        tabIndex={-1}
        onClick={onClose}
        className="fixed inset-0 z-40 cursor-default border-0 bg-transparent p-0"
      />

      {/* Anchor-positioned 300px L1 Peek Popover */}
      <div
        ref={cardRef}
        role="dialog"
        aria-modal="false"
        aria-label={displayName || copy.userProfileTitle}
        data-testid="user-profile-popover"
        style={{ left: `${coords.left}px`, top: `${coords.top}px` }}
        className="tg-ring-popover fixed z-50 flex w-[300px] max-w-[calc(100vw-16px)] flex-col gap-2.5 rounded-[10px] bg-popover p-3.5 text-popover-foreground shadow-popover"
      >
        <div className="flex items-center gap-3">
          <div className="relative shrink-0">
            <mk-avatar
              key={`${sender.id || displayName}:${avatarURL}:${reconnectEpoch}`}
              src={avatarURL}
              name={displayName}
              seed={sender.id || displayName}
              size={48}
              shape="circle"
              className="shrink-0"
            />
            {online && (
              <span
                data-testid="user-profile-online-dot"
                aria-label={presenceLabel}
                className="tg-online-dot absolute bottom-0 right-0 size-3 rounded-full"
              />
            )}
            {isBot && (
              <span className="tg-av-badge" aria-hidden="true">
                <mk-icon name="bot" size={11} />
              </span>
            )}
          </div>
          <div className="min-w-0 flex-1">
            <div className="truncate text-[15px] font-semibold leading-[21px] text-foreground">
              {displayName}
            </div>
            {displayHandle && (
              <button
                type="button"
                data-testid="user-profile-username"
                onClick={() => handleCopy(displayHandle)}
                className="inline-flex max-w-full items-center gap-1 truncate border-0 bg-transparent p-0 text-left text-xs text-muted-foreground hover:text-foreground"
              >
                <span className="truncate">{displayHandle}</span>
                <mk-icon name="copy" size={11} className="shrink-0 opacity-70" />
              </button>
            )}
            {presenceLabel && (
              <div
                data-testid="user-profile-presence"
                className={`text-xs ${online ? "tg-online-text font-medium" : "text-muted-foreground"}`}
              >
                {presenceLabel}
              </div>
            )}
          </div>
        </div>

        {bio && (
          <p
            data-testid="user-profile-bio"
            className="wrap-anywhere m-0 line-clamp-3 text-xs leading-relaxed text-muted-foreground"
          >
            {bio}
          </p>
        )}

        {commonChatsCount > 0 && (
          <div
            data-testid="user-profile-common-groups"
            className="tabular text-xs text-muted-foreground"
          >
            {copy.userProfileCommonGroups(commonChatsCount)}
          </div>
        )}

        {openError && (
          <div
            role="alert"
            data-testid="user-profile-open-error"
            className="rounded-control border border-destructive bg-destructive-soft px-2.5 py-2 text-xs leading-relaxed text-destructive"
          >
            {openError}
          </div>
        )}

        {(canOpenDirectChat || onViewFullProfile) && (
          <div className="flex items-center gap-1.5 pt-0.5">
            {canOpenDirectChat && (
              <button
                type="button"
                data-testid="user-profile-message-btn"
                disabled={openSessionMutation.isPending}
                onClick={handleDirectChatClick}
                className="inline-flex h-[30px] flex-1 items-center justify-center gap-1.5 rounded-control bg-primary px-3 text-xs font-medium text-primary-foreground transition-opacity hover:opacity-90 disabled:opacity-60"
              >
                <span>
                  {openSessionMutation.isPending
                    ? copy.userProfileOpeningChat
                    : copy.userProfileSendMessage}
                </span>
              </button>
            )}
            {onViewFullProfile && (
              <button
                type="button"
                data-testid="user-profile-inspect-btn"
                onClick={handleViewFullProfile}
                className="inline-flex h-[30px] flex-1 items-center justify-center gap-1.5 rounded-control border border-border bg-card px-3 text-xs font-medium text-foreground transition-colors hover:bg-muted"
              >
                <span>{copy.userProfileViewProfile}</span>
              </button>
            )}
          </div>
        )}
      </div>
    </>
  );
}
