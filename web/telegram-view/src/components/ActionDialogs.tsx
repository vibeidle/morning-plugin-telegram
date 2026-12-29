import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react";
import {
  fetchContacts,
  fetchGroups,
  forwardMessages,
  inviteToGroup,
  listTopics,
  reportMessages,
  reportPeer,
  shareContact,
} from "@/bridge/api";
import { useHostContext } from "@/bridge/host-context";
import { formatPeerLabel, sessionDisplayName } from "@/lib/format";
import { getCopy } from "@/locales/i18n";
import {
  getContactTelegram,
  getContactUsernames,
  getGroupTelegram,
  getGroupUsernames,
  getSessionTelegram,
  getSessionUsernames,
  type GroupInviteSkipped,
  type MessageReportResponse,
  type PeerReportReason,
  type Session,
} from "@/types/telegram";

/**
 * Accessible modal dialog shell backed by native <dialog> with progressive JSDOM fallback.
 */
export function ModalDialogShell({
  open,
  title,
  testId,
  widthClass = "w-[420px]",
  onClose,
  children,
}: {
  open: boolean;
  title: string;
  testId: string;
  widthClass?: string;
  onClose: () => void;
  children: ReactNode;
}) {
  const titleId = useId();
  const dialogRef = useRef<HTMLDialogElement>(null);

  useEffect(() => {
    const el = dialogRef.current;
    if (!el) return;

    if (open) {
      if (typeof el.showModal === "function") {
        if (!el.open) {
          try {
            el.showModal();
          } catch {
            el.setAttribute("open", "");
          }
        }
      } else {
        el.setAttribute("open", "");
      }
    } else {
      if (typeof el.close === "function" && el.open) {
        try {
          el.close();
        } catch {
          el.removeAttribute("open");
        }
      } else {
        el.removeAttribute("open");
      }
    }
  }, [open]);

  useEffect(() => {
    if (!open) return;
    const onKeyDown = (ev: KeyboardEvent) => {
      if (ev.key === "Escape") {
        ev.preventDefault();
        ev.stopPropagation();
        onClose();
      }
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [open, onClose]);

  if (!open) return null;

  return (
    <dialog
      ref={dialogRef}
      data-testid={testId}
      aria-labelledby={titleId}
      onCancel={(ev) => {
        ev.preventDefault();
        onClose();
      }}
      onClick={(ev) => {
        if (ev.target === dialogRef.current) {
          onClose();
        }
      }}
      className="tg-modal fixed inset-0 z-50 m-auto open:flex items-center justify-center"
    >
      <div
        className={`flex ${widthClass} max-w-[calc(100vw-32px)] max-h-[calc(100vh-32px)] flex-col overflow-hidden rounded-dialog bg-popover text-popover-foreground shadow-dialog`}
      >
        <div className="flex items-center justify-between gap-2 px-5 pb-0 pt-[18px]">
          <h2 id={titleId} className="m-0 min-w-0 flex-1 truncate text-[15px] font-semibold leading-[22px] text-foreground">
            {title}
          </h2>
          <button
            type="button"
            aria-label="Close"
            onClick={onClose}
            className="inline-flex size-7 shrink-0 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
          >
            <mk-icon name="x" size={14} />
          </button>
        </div>
        {children}
      </div>
    </dialog>
  );
}

function DialogOfflineBanner({ canWriteUpstream }: { canWriteUpstream: boolean }) {
  const { locale } = useHostContext();
  const copy = getCopy(locale);
  if (canWriteUpstream) return null;
  return (
    <div
      role="status"
      data-testid="dialog-offline-notice"
      className="flex items-start gap-2 rounded-control border border-warning bg-warning-soft px-3 py-2 text-xs text-warning"
    >
      <mk-icon name="triangle-alert" size={14} className="mt-0.5 shrink-0" />
      <span>{copy.dialogOfflineNotice}</span>
    </div>
  );
}

/**
 * Reusable confirmation modal (destructive or standard). Auto-focuses the safe Cancel action.
 */
export function ConfirmActionDialog({
  open,
  title,
  description,
  confirmLabel,
  danger = true,
  pending = false,
  canWriteUpstream = true,
  error,
  testId = "confirm-action-dialog",
  onConfirm,
  onCancel,
}: {
  open: boolean;
  title: string;
  description: string;
  confirmLabel: string;
  danger?: boolean;
  pending?: boolean;
  canWriteUpstream?: boolean;
  error?: string | null;
  testId?: string;
  onConfirm: () => void;
  onCancel: () => void;
}) {
  const { locale } = useHostContext();
  const copy = getCopy(locale);

  return (
    <ModalDialogShell open={open} title={title} testId={testId} widthClass="w-[400px]" onClose={onCancel}>
      <div className="flex flex-col gap-3 px-5 pb-0 pt-2 text-sm leading-relaxed text-muted-foreground">
        <p className="m-0">{description}</p>
        <DialogOfflineBanner canWriteUpstream={canWriteUpstream} />
        {error && (
          <div
            role="alert"
            className="rounded-control border border-destructive bg-destructive-soft px-3 py-2 text-xs text-destructive"
          >
            {error}
          </div>
        )}
      </div>
      <div className="flex items-center justify-end gap-2 px-5 pb-4 pt-[18px]">
        <button
          type="button"
          autoFocus
          data-testid="confirm-action-cancel"
          disabled={pending}
          onClick={onCancel}
          className="inline-flex h-8 items-center justify-center rounded-control border border-input bg-background px-3 text-xs font-medium text-foreground transition-colors hover:bg-muted disabled:opacity-50"
        >
          {copy.dialogCancel}
        </button>
        <button
          type="button"
          data-testid="confirm-action-submit"
          disabled={pending || !canWriteUpstream}
          onClick={() => {
            if (!canWriteUpstream) return;
            onConfirm();
          }}
          className={`inline-flex h-8 items-center justify-center rounded-control px-3.5 text-xs font-medium transition-opacity hover:opacity-90 disabled:opacity-50 ${
            danger
              ? "bg-destructive text-destructive-foreground"
              : "bg-primary text-primary-foreground"
          }`}
        >
          {pending ? copy.loading : confirmLabel}
        </button>
      </div>
    </ModalDialogShell>
  );
}

interface PickerCandidate {
  id: string;
  name: string;
  subtitle?: string;
  avatarURL?: string;
  shape: "circle" | "rounded";
  isForum?: boolean;
}

/**
 * Dual-mode Group Invite Dialog:
 * - mode="invite-members": select contacts/users to invite into `groupSessionID`
 * - mode="add-peer-to-groups": select target groups to add `peerID` into
 * Displays both `invited` count and any `skipped` privacy/permission reasons inline.
 */
export function InviteToGroupDialog({
  open,
  mode,
  targetID,
  targetName,
  sessions,
  existingMemberIDs,
  canWriteUpstream = true,
  onClose,
}: {
  open: boolean;
  mode: "invite-members" | "add-peer-to-groups";
  targetID: string;
  targetName: string;
  sessions?: readonly Session[];
  existingMemberIDs?: readonly string[];
  canWriteUpstream?: boolean;
  onClose: () => void;
}) {
  const { channelID, locale, toast } = useHostContext();
  const copy = getCopy(locale);
  const queryClient = useQueryClient();

  const [query, setQuery] = useState("");
  const [selectedIDs, setSelectedIDs] = useState<string[]>([]);
  const [error, setError] = useState<string | null>(null);
  const [resultSummary, setResultSummary] = useState<{
    invited: string[];
    skipped: Array<{ id: string; label: string; reason: string }>;
  } | null>(null);

  useEffect(() => {
    if (open) {
      setQuery("");
      setSelectedIDs([]);
      setError(null);
      setResultSummary(null);
    }
  }, [open, mode, targetID]);

  const contactsQuery = useQuery({
    queryKey: ["contacts", channelID],
    enabled: open && mode === "invite-members",
    staleTime: 30_000,
    retry: false,
    queryFn: ({ signal }) => fetchContacts(signal),
  });

  const groupsQuery = useQuery({
    queryKey: ["groups", channelID],
    enabled: open && mode === "add-peer-to-groups",
    staleTime: 30_000,
    retry: false,
    queryFn: ({ signal }) => fetchGroups(signal),
  });

  const candidates = useMemo<PickerCandidate[]>(() => {
    const out: PickerCandidate[] = [];
    const seen = new Set<string>();
    const excluded = new Set(existingMemberIDs ?? []);

    if (mode === "invite-members") {
      for (const c of contactsQuery.data?.data.items ?? []) {
        if (!c.id || seen.has(c.id) || excluded.has(c.id)) continue;
        const tg = getContactTelegram(c);
        if (tg?.isDeleted || c.payload?.isDeleted) continue;
        seen.add(c.id);
        const usernames = getContactUsernames(c);
        const { title, handle } = formatPeerLabel(c.displayName || c.name, usernames[0], c.id);
        out.push({
          id: c.id,
          name: title,
          subtitle: handle || c.phones?.[0] || tg?.phone || undefined,
          avatarURL: c.avatarURL,
          shape: "circle",
        });
      }
      for (const s of sessions ?? []) {
        const tg = getSessionTelegram(s);
        if (tg?.chatType !== "private" && tg?.chatType !== "bot") continue;
        const uid = s.contactID || s.id;
        if (!uid || seen.has(uid) || excluded.has(uid)) continue;
        seen.add(uid);
        const usernames = getSessionUsernames(s);
        const { title, handle } = formatPeerLabel(sessionDisplayName(s), usernames[0], uid);
        out.push({
          id: uid,
          name: title,
          subtitle: handle || undefined,
          avatarURL: s.avatarURL,
          shape: "circle",
        });
      }
    } else {
      for (const s of sessions ?? []) {
        const tg = getSessionTelegram(s);
        if (tg?.chatType !== "group" && tg?.chatType !== "supergroup") continue;
        if (tg?.membership === "left" || tg?.membership === "preview") continue;
        if (seen.has(s.id)) continue;
        seen.add(s.id);
        const usernames = getSessionUsernames(s);
        const { title, handle } = formatPeerLabel(sessionDisplayName(s), usernames[0], s.id);
        const subtitle =
          handle ||
          (typeof tg.memberCount === "number" && tg.memberCount > 0
            ? copy.membersCount(tg.memberCount)
            : copy.chatTypeLabels[tg.chatType]);
        out.push({
          id: s.id,
          name: title,
          subtitle,
          avatarURL: s.avatarURL,
          shape: "rounded",
        });
      }
      for (const g of groupsQuery.data?.data.items ?? []) {
        const tg = getGroupTelegram(g);
        const chatType = tg?.chatType || g.payload?.chatType;
        if (chatType === "channel") continue;
        if (tg?.membership === "left" || tg?.membership === "preview") continue;
        if (!g.id || seen.has(g.id)) continue;
        seen.add(g.id);
        const usernames = getGroupUsernames(g);
        const { title, handle } = formatPeerLabel(g.displayName || g.name, usernames[0], g.id);
        out.push({
          id: g.id,
          name: title,
          subtitle: handle || undefined,
          avatarURL: g.avatarURL,
          shape: "rounded",
        });
      }
    }
    return out;
  }, [mode, contactsQuery.data, groupsQuery.data, sessions, existingMemberIDs, copy]);

  const candidateByID = useMemo(() => {
    const map = new Map<string, PickerCandidate>();
    for (const item of candidates) map.set(item.id, item);
    return map;
  }, [candidates]);

  const filteredCandidates = useMemo(() => {
    const q = query.trim().toLowerCase().replace(/^@+/, "");
    if (!q) return candidates;
    return candidates.filter(
      (c) =>
        c.name.toLowerCase().includes(q) ||
        (c.subtitle?.toLowerCase().includes(q) ?? false) ||
        c.id.includes(q),
    );
  }, [candidates, query]);

  const formatSkipReason = (raw: string): string => {
    const key = raw.trim().toLowerCase();
    return copy.inviteSkipReasons[key] ?? raw;
  };

  const inviteMutation = useMutation({
    mutationFn: async (ids: string[]) => {
      if (mode === "invite-members") {
        const res = await inviteToGroup({ sessionID: targetID, userIDs: ids });
        return {
          invited: res.invited,
          skipped: res.skipped.map((item: GroupInviteSkipped) => ({
            id: item.userID,
            label: candidateByID.get(item.userID)?.name || item.userID,
            reason: item.reason,
          })),
        };
      }
      const invited: string[] = [];
      const skipped: Array<{ id: string; label: string; reason: string }> = [];
      for (const gid of ids) {
        const res = await inviteToGroup({ sessionID: gid, userIDs: [targetID] });
        if (res.invited.length > 0) invited.push(gid);
        for (const item of res.skipped) {
          skipped.push({
            id: gid,
            label: candidateByID.get(gid)?.name || gid,
            reason: item.reason,
          });
        }
      }
      return { invited, skipped };
    },
    onSuccess: (summary) => {
      setError(null);
      if (mode === "invite-members") {
        void queryClient.invalidateQueries({ queryKey: ["group-members", channelID, targetID] });
        void queryClient.invalidateQueries({ queryKey: ["peer-profile", channelID, targetID] });
      } else {
        for (const gid of selectedIDs) {
          void queryClient.invalidateQueries({ queryKey: ["group-members", channelID, gid] });
          void queryClient.invalidateQueries({ queryKey: ["peer-profile", channelID, gid] });
        }
        void queryClient.invalidateQueries({ queryKey: ["common-groups", channelID, targetID] });
      }
      if (summary.skipped.length > 0) {
        setResultSummary(summary);
      } else {
        void toast.success(copy.inviteSuccessToast(Math.max(summary.invited.length, selectedIDs.length)));
        onClose();
      }
    },
    onError: () => {
      setError(copy.errActionFailed);
    },
  });

  const toggleID = (id: string) => {
    setSelectedIDs((prev) => (prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id]));
  };

  const title =
    mode === "invite-members"
      ? copy.inviteMembersTitle(targetName)
      : copy.addPeerToGroupsTitle(targetName);

  return (
    <ModalDialogShell
      open={open}
      title={title}
      testId="invite-to-group-dialog"
      widthClass="w-[420px]"
      onClose={onClose}
    >
      {resultSummary ? (
        <>
          <div className="flex flex-col gap-3 px-5 py-4 text-xs">
            <div className="flex items-start gap-2 rounded-control border border-warning bg-warning-soft px-3 py-2.5 text-warning">
              <mk-icon name="triangle-alert" size={14} className="mt-0.5 shrink-0" />
              <span>
                {copy.inviteResultSummary(resultSummary.invited.length, resultSummary.skipped.length)}
              </span>
            </div>
            <div className="flex flex-col gap-1.5" data-testid="invite-skipped-list">
              <div className="text-[11px] font-medium text-muted-foreground">
                {copy.inviteSkippedHeading}
              </div>
              {resultSummary.skipped.map((item) => (
                <div
                  key={`${item.id}-${item.reason}`}
                  data-testid={`invite-skipped-${item.id}`}
                  className="flex flex-col gap-0.5 rounded-control border border-border-subtle bg-muted/40 px-3 py-2"
                >
                  <span className="font-medium text-foreground">{item.label}</span>
                  <span className="text-muted-foreground">{formatSkipReason(item.reason)}</span>
                </div>
              ))}
            </div>
          </div>
          <div className="flex items-center justify-end px-5 pb-4 pt-4">
            <button
              type="button"
              data-testid="invite-result-close-btn"
              onClick={onClose}
              className="inline-flex h-8 items-center justify-center rounded-control bg-primary px-3.5 text-xs font-medium text-primary-foreground hover:opacity-90"
            >
              {copy.dialogClose}
            </button>
          </div>
        </>
      ) : (
        <>
          <div className="px-5 pb-2 pt-3">
            <label className="flex h-8 items-center gap-2 rounded-control border border-border bg-background px-2.5 text-muted-foreground">
              <mk-icon name="search" size={13} className="shrink-0" />
              <input
                type="search"
                autoFocus
                data-testid="invite-search-input"
                value={query}
                onChange={(ev) => setQuery(ev.target.value)}
                aria-label={copy.dialogSearchPlaceholder}
                placeholder={copy.dialogSearchPlaceholder}
                className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
              />
            </label>
          </div>

          <div className="flex max-h-[280px] min-h-[120px] flex-col overflow-y-auto px-3 pb-2">
            {(mode === "invite-members" ? contactsQuery.isPending : groupsQuery.isPending) &&
            candidates.length === 0 ? (
              <div className="py-8 text-center text-xs text-muted-foreground">{copy.loading}</div>
            ) : filteredCandidates.length === 0 ? (
              <div className="py-8 text-center text-xs text-muted-foreground">
                {copy.inviteNoCandidates}
              </div>
            ) : (
              filteredCandidates.map((item) => {
                const selected = selectedIDs.includes(item.id);
                return (
                  <button
                    key={item.id}
                    type="button"
                    data-testid={`invite-candidate-${item.id}`}
                    aria-pressed={selected}
                    onClick={() => toggleID(item.id)}
                    className={`flex min-h-[44px] w-full items-center gap-2.5 rounded-control px-2.5 py-1.5 text-left transition-colors ${
                      selected ? "bg-selected" : "hover:bg-hover"
                    }`}
                  >
                    <mk-avatar
                      src={item.avatarURL || ""}
                      name={item.name}
                      seed={item.id}
                      size={30}
                      shape={item.shape}
                      className="shrink-0"
                    />
                    <span className="min-w-0 flex-1">
                      <span className="block truncate text-xs font-medium text-foreground">
                        {item.name}
                      </span>
                      {item.subtitle && (
                        <span className="block truncate text-[11px] text-muted-foreground">
                          {item.subtitle}
                        </span>
                      )}
                    </span>
                    <span
                      aria-hidden="true"
                      className={`inline-flex size-4 shrink-0 items-center justify-center rounded border ${
                        selected
                          ? "border-primary bg-primary text-primary-foreground"
                          : "border-input bg-background"
                      }`}
                    >
                      {selected && <mk-icon name="check" size={11} />}
                    </span>
                  </button>
                );
              })
            )}
          </div>

          {!canWriteUpstream && (
            <div className="mx-5 mb-2">
              <DialogOfflineBanner canWriteUpstream={canWriteUpstream} />
            </div>
          )}

          {error && (
            <div
              role="alert"
              className="mx-5 mb-2 rounded-control border border-destructive bg-destructive-soft px-3 py-2 text-xs text-destructive"
            >
              {error}
            </div>
          )}

          <div className="flex items-center justify-end gap-2 px-5 pb-4 pt-4">
            <button
              type="button"
              disabled={inviteMutation.isPending}
              onClick={onClose}
              className="inline-flex h-8 items-center justify-center rounded-control border border-input bg-background px-3 text-xs font-medium text-foreground hover:bg-muted disabled:opacity-50"
            >
              {copy.dialogCancel}
            </button>
            <button
              type="button"
              data-testid="invite-submit-btn"
              disabled={selectedIDs.length === 0 || inviteMutation.isPending || !canWriteUpstream}
              onClick={() => {
                if (!canWriteUpstream) return;
                inviteMutation.mutate(selectedIDs);
              }}
              className="inline-flex h-8 items-center justify-center rounded-control bg-primary px-3.5 text-xs font-medium text-primary-foreground transition-opacity hover:opacity-90 disabled:opacity-50"
            >
              {inviteMutation.isPending
                ? copy.inviteSubmitting
                : selectedIDs.length > 0
                  ? `${copy.inviteSubmit} (${selectedIDs.length})`
                  : copy.inviteSubmit}
            </button>
          </div>
        </>
      )}
    </ModalDialogShell>
  );
}

/**
 * Shared target-session picker logic for ForwardMessagesDialog and ShareContactDialog.
 */
function useWritableTargetSessions(sessions?: readonly Session[]): PickerCandidate[] {
  const { locale } = useHostContext();
  const copy = getCopy(locale);

  return useMemo(() => {
    const out: PickerCandidate[] = [];
    for (const s of sessions ?? []) {
      const tg = getSessionTelegram(s);
      if (tg?.membership === "left" || tg?.membership === "preview") continue;
      if (tg?.chatType === "channel" && tg?.canPost === false) continue;
      const usernames = getSessionUsernames(s);
      const { title, handle } = formatPeerLabel(sessionDisplayName(s), usernames[0], s.id);
      const isPerson = tg?.chatType === "private" || tg?.chatType === "bot";
      out.push({
        id: s.id,
        name: title,
        subtitle: handle || (tg?.chatType ? copy.chatTypeLabels[tg.chatType] : undefined),
        avatarURL: s.avatarURL,
        shape: isPerson ? "circle" : "rounded",
        isForum: Boolean(tg?.isForum),
      });
    }
    return out;
  }, [sessions, copy]);
}

/**
 * Forward Messages Dialog: searchable picker of joined sessions (+ Forum topic selector).
 */
export function ForwardMessagesDialog({
  open,
  fromSessionID,
  messageIDs,
  sessions,
  canWriteUpstream = true,
  onClose,
}: {
  open: boolean;
  fromSessionID: string;
  messageIDs: string[];
  sessions?: readonly Session[];
  canWriteUpstream?: boolean;
  onClose: () => void;
}) {
  const { channelID, locale, toast } = useHostContext();
  const copy = getCopy(locale);
  const queryClient = useQueryClient();

  const [query, setQuery] = useState("");
  const [selectedSessionID, setSelectedSessionID] = useState<string>("");
  const [selectedTopicID, setSelectedTopicID] = useState<string>("");
  const [error, setError] = useState<string | null>(null);
  const [successTarget, setSuccessTarget] = useState<string | null>(null);

  const messageIDsKey = messageIDs.join(",");
  useEffect(() => {
    if (open) {
      setQuery("");
      setSelectedSessionID("");
      setSelectedTopicID("");
      setError(null);
      setSuccessTarget(null);
    }
  }, [open, fromSessionID, messageIDsKey]);

  const targets = useWritableTargetSessions(sessions);
  const filteredTargets = useMemo(() => {
    const q = query.trim().toLowerCase().replace(/^@+/, "");
    if (!q) return targets;
    return targets.filter(
      (t) =>
        t.name.toLowerCase().includes(q) ||
        (t.subtitle?.toLowerCase().includes(q) ?? false) ||
        t.id.includes(q),
    );
  }, [targets, query]);

  const selectedTarget = targets.find((t) => t.id === selectedSessionID);

  const topicsQuery = useQuery({
    queryKey: ["topics", channelID, selectedSessionID],
    enabled: open && Boolean(selectedTarget?.isForum && selectedSessionID),
    staleTime: 30_000,
    retry: false,
    queryFn: () => listTopics(selectedSessionID),
  });
  const topics = topicsQuery.data?.items ?? [];

  const forwardMutation = useMutation({
    mutationFn: () =>
      forwardMessages({
        fromSessionID,
        toSessionID: selectedSessionID,
        ...(selectedTarget?.isForum && selectedTopicID ? { toSubsessionID: selectedTopicID } : {}),
        messageIDs,
      }),
    onSuccess: () => {
      const targetName = selectedTarget?.name || selectedSessionID;
      setError(null);
      setSuccessTarget(targetName);
      void toast.success(copy.forwardSuccessInline(targetName));
      void queryClient.invalidateQueries({ queryKey: ["messages", channelID, selectedSessionID] });
      void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
    },
    onError: () => {
      setError(copy.errActionFailed);
    },
  });

  return (
    <ModalDialogShell
      open={open}
      title={copy.forwardDialogTitle}
      testId="forward-dialog"
      widthClass="w-[420px]"
      onClose={onClose}
    >
      {successTarget ? (
        <>
          <div className="flex items-center gap-2.5 px-5 py-5 text-xs text-foreground" data-testid="forward-success">
            <mk-icon name="circle-check" size={16} className="shrink-0 text-success" />
            <span>{copy.forwardSuccessInline(successTarget)}</span>
          </div>
          <div className="flex items-center justify-end px-5 pb-4 pt-4">
            <button
              type="button"
              data-testid="forward-done-btn"
              onClick={onClose}
              className="inline-flex h-8 items-center justify-center rounded-control bg-primary px-3.5 text-xs font-medium text-primary-foreground hover:opacity-90"
            >
              {copy.dialogClose}
            </button>
          </div>
        </>
      ) : (
        <>
          <div className="px-5 pb-2 pt-3">
            <label className="flex h-8 items-center gap-2 rounded-control border border-border bg-background px-2.5 text-muted-foreground">
              <mk-icon name="search" size={13} className="shrink-0" />
              <input
                type="search"
                autoFocus
                data-testid="forward-search-input"
                value={query}
                onChange={(ev) => setQuery(ev.target.value)}
                aria-label={copy.dialogSearchPlaceholder}
                placeholder={copy.dialogSearchPlaceholder}
                className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
              />
            </label>
          </div>

          <div className="flex max-h-[260px] min-h-[120px] flex-col overflow-y-auto px-3 pb-2">
            {filteredTargets.length === 0 ? (
              <div className="py-8 text-center text-xs text-muted-foreground">{copy.forwardNoTargets}</div>
            ) : (
              filteredTargets.map((item) => {
                const selected = selectedSessionID === item.id;
                return (
                  <button
                    key={item.id}
                    type="button"
                    data-testid={`forward-target-${item.id}`}
                    aria-pressed={selected}
                    onClick={() => {
                      setSelectedSessionID(item.id);
                      setSelectedTopicID("");
                    }}
                    className={`flex min-h-[44px] w-full items-center gap-2.5 rounded-control px-2.5 py-1.5 text-left transition-colors ${
                      selected ? "bg-selected" : "hover:bg-hover"
                    }`}
                  >
                    <mk-avatar
                      src={item.avatarURL || ""}
                      name={item.name}
                      seed={item.id}
                      size={30}
                      shape={item.shape}
                      className="shrink-0"
                    />
                    <span className="min-w-0 flex-1">
                      <span className="block truncate text-xs font-medium text-foreground">
                        {item.name}
                      </span>
                      {item.subtitle && (
                        <span className="block truncate text-[11px] text-muted-foreground">
                          {item.subtitle}
                        </span>
                      )}
                    </span>
                    {selected && <mk-icon name="check" size={14} className="shrink-0 text-foreground" />}
                  </button>
                );
              })
            )}
          </div>

          {selectedTarget?.isForum && topics.length > 0 && (
            <div className="border-t border-border-subtle px-5 py-2.5">
              <label className="flex flex-col gap-1 text-xs">
                <span className="font-medium text-muted-foreground">{copy.forwardTopicLabel}</span>
                <select
                  data-testid="forward-topic-select"
                  value={selectedTopicID}
                  onChange={(ev) => setSelectedTopicID(ev.target.value)}
                  className="h-8 rounded-control border border-input bg-background px-2.5 text-xs text-foreground outline-none focus:border-ring"
                >
                  <option value="">{copy.forwardTopicGeneral}</option>
                  {topics.map((t) => (
                    <option key={t.subsessionID} value={t.subsessionID}>
                      # {t.title}
                    </option>
                  ))}
                </select>
              </label>
            </div>
          )}

          {!canWriteUpstream && (
            <div className="mx-5 mb-2">
              <DialogOfflineBanner canWriteUpstream={canWriteUpstream} />
            </div>
          )}

          {error && (
            <div
              role="alert"
              className="mx-5 mb-2 rounded-control border border-destructive bg-destructive-soft px-3 py-2 text-xs text-destructive"
            >
              {error}
            </div>
          )}

          <div className="flex items-center justify-end gap-2 px-5 pb-4 pt-4">
            <button
              type="button"
              disabled={forwardMutation.isPending}
              onClick={onClose}
              className="inline-flex h-8 items-center justify-center rounded-control border border-input bg-background px-3 text-xs font-medium text-foreground hover:bg-muted disabled:opacity-50"
            >
              {copy.dialogCancel}
            </button>
            <button
              type="button"
              data-testid="forward-submit-btn"
              disabled={!selectedSessionID || forwardMutation.isPending || !canWriteUpstream}
              onClick={() => {
                if (!canWriteUpstream) return;
                forwardMutation.mutate();
              }}
              className="inline-flex h-8 items-center justify-center rounded-control bg-primary px-3.5 text-xs font-medium text-primary-foreground transition-opacity hover:opacity-90 disabled:opacity-50"
            >
              {forwardMutation.isPending ? copy.forwardSubmitting : copy.forwardSubmit}
            </button>
          </div>
        </>
      )}
    </ModalDialogShell>
  );
}

/**
 * Share Contact Card Dialog (ONLY reachable when target user has non-empty phone).
 */
export function ShareContactDialog({
  open,
  userID,
  userName,
  phone,
  sourceSessionID,
  sourceMessageID,
  sessions,
  canWriteUpstream = true,
  onClose,
}: {
  open: boolean;
  userID: string;
  userName: string;
  phone: string;
  sourceSessionID?: string;
  sourceMessageID?: string;
  sessions?: readonly Session[];
  canWriteUpstream?: boolean;
  onClose: () => void;
}) {
  const { channelID, locale, toast } = useHostContext();
  const copy = getCopy(locale);
  const queryClient = useQueryClient();

  const [query, setQuery] = useState("");
  const [selectedSessionID, setSelectedSessionID] = useState("");
  const [selectedTopicID, setSelectedTopicID] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [successTarget, setSuccessTarget] = useState<string | null>(null);

  useEffect(() => {
    if (open) {
      setQuery("");
      setSelectedSessionID("");
      setSelectedTopicID("");
      setError(null);
      setSuccessTarget(null);
    }
  }, [open, userID]);

  const targets = useWritableTargetSessions(sessions);
  const filteredTargets = useMemo(() => {
    const q = query.trim().toLowerCase().replace(/^@+/, "");
    if (!q) return targets;
    return targets.filter(
      (t) =>
        t.name.toLowerCase().includes(q) ||
        (t.subtitle?.toLowerCase().includes(q) ?? false) ||
        t.id.includes(q),
    );
  }, [targets, query]);

  const selectedTarget = targets.find((t) => t.id === selectedSessionID);

  const topicsQuery = useQuery({
    queryKey: ["topics", channelID, selectedSessionID],
    enabled: open && Boolean(selectedTarget?.isForum && selectedSessionID),
    staleTime: 30_000,
    retry: false,
    queryFn: () => listTopics(selectedSessionID),
  });
  const topics = topicsQuery.data?.items ?? [];

  const shareMutation = useMutation({
    mutationFn: () =>
      shareContact({
        userID,
        ...(sourceSessionID ? { sourceSessionID } : {}),
        ...(sourceMessageID ? { sourceMessageID } : {}),
        toSessionID: selectedSessionID,
        ...(selectedTarget?.isForum && selectedTopicID ? { toSubsessionID: selectedTopicID } : {}),
      }),
    onSuccess: () => {
      const targetName = selectedTarget?.name || selectedSessionID;
      setError(null);
      setSuccessTarget(targetName);
      void toast.success(copy.shareContactSuccessInline(targetName));
      void queryClient.invalidateQueries({ queryKey: ["messages", channelID, selectedSessionID] });
    },
    onError: () => {
      setError(copy.errActionFailed);
    },
  });

  return (
    <ModalDialogShell
      open={open}
      title={copy.shareContactDialogTitle(userName)}
      testId="share-contact-dialog"
      widthClass="w-[420px]"
      onClose={onClose}
    >
      {successTarget ? (
        <>
          <div
            className="flex items-center gap-2.5 px-5 py-5 text-xs text-foreground"
            data-testid="share-contact-success"
          >
            <mk-icon name="circle-check" size={16} className="shrink-0 text-success" />
            <span>{copy.shareContactSuccessInline(successTarget)}</span>
          </div>
          <div className="flex items-center justify-end px-5 pb-4 pt-4">
            <button
              type="button"
              data-testid="share-contact-done-btn"
              onClick={onClose}
              className="inline-flex h-8 items-center justify-center rounded-control bg-primary px-3.5 text-xs font-medium text-primary-foreground hover:opacity-90"
            >
              {copy.dialogClose}
            </button>
          </div>
        </>
      ) : (
        <>
          <div className="flex items-center justify-between gap-2 border-b border-border-subtle bg-muted/35 px-5 py-2 text-xs">
            <span className="truncate font-medium text-foreground">{userName}</span>
            <span className="tabular shrink-0 font-mono text-muted-foreground">{phone}</span>
          </div>

          <div className="px-5 pb-2 pt-3">
            <label className="flex h-8 items-center gap-2 rounded-control border border-border bg-background px-2.5 text-muted-foreground">
              <mk-icon name="search" size={13} className="shrink-0" />
              <input
                type="search"
                autoFocus
                data-testid="share-contact-search-input"
                value={query}
                onChange={(ev) => setQuery(ev.target.value)}
                aria-label={copy.dialogSearchPlaceholder}
                placeholder={copy.dialogSearchPlaceholder}
                className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
              />
            </label>
          </div>

          <div className="flex max-h-[240px] min-h-[120px] flex-col overflow-y-auto px-3 pb-2">
            {filteredTargets.length === 0 ? (
              <div className="py-8 text-center text-xs text-muted-foreground">{copy.forwardNoTargets}</div>
            ) : (
              filteredTargets.map((item) => {
                const selected = selectedSessionID === item.id;
                return (
                  <button
                    key={item.id}
                    type="button"
                    data-testid={`share-contact-target-${item.id}`}
                    aria-pressed={selected}
                    onClick={() => {
                      setSelectedSessionID(item.id);
                      setSelectedTopicID("");
                    }}
                    className={`flex min-h-[44px] w-full items-center gap-2.5 rounded-control px-2.5 py-1.5 text-left transition-colors ${
                      selected ? "bg-selected" : "hover:bg-hover"
                    }`}
                  >
                    <mk-avatar
                      src={item.avatarURL || ""}
                      name={item.name}
                      seed={item.id}
                      size={30}
                      shape={item.shape}
                      className="shrink-0"
                    />
                    <span className="min-w-0 flex-1">
                      <span className="block truncate text-xs font-medium text-foreground">
                        {item.name}
                      </span>
                      {item.subtitle && (
                        <span className="block truncate text-[11px] text-muted-foreground">
                          {item.subtitle}
                        </span>
                      )}
                    </span>
                    {selected && <mk-icon name="check" size={14} className="shrink-0 text-foreground" />}
                  </button>
                );
              })
            )}
          </div>

          {selectedTarget?.isForum && topics.length > 0 && (
            <div className="border-t border-border-subtle px-5 py-2.5">
              <label className="flex flex-col gap-1 text-xs">
                <span className="font-medium text-muted-foreground">{copy.forwardTopicLabel}</span>
                <select
                  data-testid="share-contact-topic-select"
                  value={selectedTopicID}
                  onChange={(ev) => setSelectedTopicID(ev.target.value)}
                  className="h-8 rounded-control border border-input bg-background px-2.5 text-xs text-foreground outline-none focus:border-ring"
                >
                  <option value="">{copy.forwardTopicGeneral}</option>
                  {topics.map((t) => (
                    <option key={t.subsessionID} value={t.subsessionID}>
                      # {t.title}
                    </option>
                  ))}
                </select>
              </label>
            </div>
          )}

          {!canWriteUpstream && (
            <div className="mx-5 mb-2">
              <DialogOfflineBanner canWriteUpstream={canWriteUpstream} />
            </div>
          )}

          {error && (
            <div
              role="alert"
              className="mx-5 mb-2 rounded-control border border-destructive bg-destructive-soft px-3 py-2 text-xs text-destructive"
            >
              {error}
            </div>
          )}

          <div className="flex items-center justify-end gap-2 px-5 pb-4 pt-4">
            <button
              type="button"
              disabled={shareMutation.isPending}
              onClick={onClose}
              className="inline-flex h-8 items-center justify-center rounded-control border border-input bg-background px-3 text-xs font-medium text-foreground hover:bg-muted disabled:opacity-50"
            >
              {copy.dialogCancel}
            </button>
            <button
              type="button"
              data-testid="share-contact-submit-btn"
              disabled={!selectedSessionID || shareMutation.isPending || !canWriteUpstream}
              onClick={() => {
                if (!canWriteUpstream) return;
                shareMutation.mutate();
              }}
              className="inline-flex h-8 items-center justify-center rounded-control bg-primary px-3.5 text-xs font-medium text-primary-foreground transition-opacity hover:opacity-90 disabled:opacity-50"
            >
              {shareMutation.isPending ? copy.shareContactSubmitting : copy.shareContactSubmit}
            </button>
          </div>
        </>
      )}
    </ModalDialogShell>
  );
}

const PEER_REPORT_REASONS: readonly PeerReportReason[] = [
  "spam",
  "violence",
  "pornography",
  "child_abuse",
  "copyright",
  "fake",
  "other",
];

/**
 * Single-step Peer Report Dialog (User / Bot / Group / Supergroup / Channel).
 */
export function PeerReportDialog({
  open,
  peerID,
  peerName,
  sourceSessionID,
  sourceMessageID,
  canWriteUpstream = true,
  onClose,
}: {
  open: boolean;
  peerID: string;
  peerName: string;
  sourceSessionID?: string;
  sourceMessageID?: string;
  canWriteUpstream?: boolean;
  onClose: () => void;
}) {
  const { locale, toast } = useHostContext();
  const copy = getCopy(locale);

  const [reason, setReason] = useState<PeerReportReason | null>(null);
  const [note, setNote] = useState("");
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (open) {
      setReason(null);
      setNote("");
      setError(null);
    }
  }, [open, peerID]);

  const reportMutation = useMutation({
    mutationFn: () => {
      if (!reason) throw new Error("Reason required");
      const trimmed = note.trim();
      return reportPeer({
        peerID,
        ...(sourceSessionID ? { sourceSessionID } : {}),
        ...(sourceMessageID ? { sourceMessageID } : {}),
        reason,
        ...(trimmed ? { message: trimmed } : {}),
      });
    },
    onSuccess: () => {
      setError(null);
      void toast.success(copy.peerReportSuccessToast);
      onClose();
    },
    onError: () => {
      setError(copy.errActionFailed);
    },
  });

  return (
    <ModalDialogShell
      open={open}
      title={copy.peerReportTitle(peerName)}
      testId="peer-report-dialog"
      widthClass="w-[420px]"
      onClose={onClose}
    >
      <div className="flex flex-col gap-3 overflow-y-auto px-5 py-4 text-xs">
        <p className="m-0 leading-relaxed text-muted-foreground">{copy.peerReportDescription}</p>

        <div role="radiogroup" aria-label={copy.peerReportTitle(peerName)} className="flex flex-col gap-1">
          {PEER_REPORT_REASONS.map((r) => {
            const selected = reason === r;
            return (
              <button
                key={r}
                type="button"
                role="radio"
                aria-checked={selected}
                data-testid={`peer-report-reason-${r}`}
                onClick={() => setReason(r)}
                className={`flex min-h-[34px] w-full items-center gap-2.5 rounded-control px-2.5 py-1.5 text-left transition-colors ${
                  selected ? "bg-selected font-medium text-foreground" : "text-foreground hover:bg-hover"
                }`}
              >
                <span
                  aria-hidden="true"
                  className={`inline-flex size-4 shrink-0 items-center justify-center rounded-full border ${
                    selected
                      ? "border-primary bg-primary text-primary-foreground"
                      : "border-input bg-background"
                  }`}
                >
                  {selected && <mk-icon name="check" size={10} />}
                </span>
                <span>{copy.peerReportReasons[r]}</span>
              </button>
            );
          })}
        </div>

        <label className="flex flex-col gap-1">
          <span className="font-medium text-muted-foreground">{copy.peerReportNoteLabel}</span>
          <textarea
            data-testid="peer-report-note"
            rows={2}
            value={note}
            onChange={(ev) => setNote(ev.target.value)}
            placeholder={copy.peerReportNotePlaceholder}
            className="resize-none rounded-control border border-input bg-background px-2.5 py-2 text-xs text-foreground outline-none placeholder:text-muted-foreground focus:border-ring"
          />
        </label>

        <DialogOfflineBanner canWriteUpstream={canWriteUpstream} />

        {error && (
          <div
            role="alert"
            className="rounded-control border border-destructive bg-destructive-soft px-3 py-2 text-xs text-destructive"
          >
            {error}
          </div>
        )}
      </div>

      <div className="flex items-center justify-end gap-2 px-5 pb-4 pt-4">
        <button
          type="button"
          disabled={reportMutation.isPending}
          onClick={onClose}
          className="inline-flex h-8 items-center justify-center rounded-control border border-input bg-background px-3 text-xs font-medium text-foreground hover:bg-muted disabled:opacity-50"
        >
          {copy.dialogCancel}
        </button>
        <button
          type="button"
          data-testid="peer-report-submit-btn"
          disabled={!reason || reportMutation.isPending || !canWriteUpstream}
          onClick={() => {
            if (!canWriteUpstream) return;
            reportMutation.mutate();
          }}
          className="inline-flex h-8 items-center justify-center rounded-control bg-destructive px-3.5 text-xs font-medium text-destructive-foreground transition-opacity hover:opacity-90 disabled:opacity-50"
        >
          {reportMutation.isPending ? copy.peerReportSubmitting : copy.peerReportSubmit}
        </button>
      </div>
    </ModalDialogShell>
  );
}

interface MessageReportStep {
  option?: string;
  response: MessageReportResponse;
}

/**
 * Multi-Step Server-Driven Message Report Dialog (SPEC §4.3 `message.report`).
 * Calls `message.report({ sessionID, messageIDs })` immediately on open and walks
 * `choose_option` -> `add_comment` -> `reported` with Back/Cancel support.
 */
export function MessageReportDialog({
  open,
  sessionID,
  messageIDs,
  canWriteUpstream = true,
  onClose,
}: {
  open: boolean;
  sessionID: string;
  messageIDs: string[];
  canWriteUpstream?: boolean;
  onClose: () => void;
}) {
  const { locale, toast } = useHostContext();
  const copy = getCopy(locale);

  const [steps, setSteps] = useState<MessageReportStep[]>([]);
  const [comment, setComment] = useState("");
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const reqSeqRef = useRef(0);
  const messageIDsKey = messageIDs.join(",");

  const runStep = async (opts: { option?: string; message?: string; reset?: boolean }) => {
    const seq = ++reqSeqRef.current;
    setLoading(true);
    setError(null);
    try {
      const res = await reportMessages({
        sessionID,
        messageIDs,
        ...(opts.option !== undefined ? { option: opts.option } : {}),
        ...(opts.message !== undefined ? { message: opts.message } : {}),
      });
      if (reqSeqRef.current !== seq) return;
      // M5: Preserve the new option returned by the server on add_comment (falling back to previous option if omitted).
      const nextStep: MessageReportStep = {
        option: res.option || opts.option,
        response: res,
      };
      setSteps((prev) => (opts.reset ? [nextStep] : [...prev, nextStep]));
      setComment("");
      if (res.status === "reported") {
        void toast.success(copy.messageReportSuccess);
      }
    } catch {
      if (reqSeqRef.current !== seq) return;
      setError(copy.errActionFailed);
    } finally {
      if (reqSeqRef.current === seq) {
        setLoading(false);
      }
    }
  };

  useEffect(() => {
    if (!open || !sessionID || messageIDs.length === 0) return;
    setSteps([]);
    setComment("");
    setError(null);
    if (!canWriteUpstream) return;
    void runStep({ reset: true });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, sessionID, messageIDsKey]);

  const currentStep = steps[steps.length - 1];
  const currentRes = currentStep?.response;
  const canGoBack = steps.length > 1 && currentRes?.status !== "reported";

  const handleBack = () => {
    setError(null);
    setComment("");
    setSteps((prev) => (prev.length > 1 ? prev.slice(0, -1) : prev));
  };

  const handleSubmitComment = () => {
    if (!canWriteUpstream || !currentStep || currentRes?.status !== "add_comment") return;
    const trimmed = comment.trim();
    if (!currentRes.commentOptional && !trimmed) return;
    const submitOption = currentRes.option || currentStep.option;
    void runStep({
      ...(submitOption !== undefined ? { option: submitOption } : {}),
      message: trimmed,
    });
  };

  return (
    <ModalDialogShell
      open={open}
      title={copy.messageReportTitle}
      testId="message-report-dialog"
      widthClass="w-[420px]"
      onClose={onClose}
    >
      <div className="flex flex-col gap-3 px-5 py-4 text-xs">
        <DialogOfflineBanner canWriteUpstream={canWriteUpstream} />

        {loading && !currentRes ? (
          <div className="py-6 text-center text-muted-foreground">{copy.loading}</div>
        ) : currentRes?.status === "choose_option" ? (
          <>
            <p
              data-testid="msg-report-step-title"
              className="m-0 font-medium leading-relaxed text-foreground"
            >
              {currentRes.title || copy.messageReportChooseFallback}
            </p>
            <div className="flex flex-col gap-1">
              {(currentRes.options ?? []).map((opt, idx) => (
                <button
                  key={`${opt.option}-${idx}`}
                  type="button"
                  data-testid={`msg-report-option-${idx}`}
                  disabled={loading || !canWriteUpstream}
                  onClick={() => {
                    if (!canWriteUpstream) return;
                    void runStep({ option: opt.option });
                  }}
                  className="flex min-h-[36px] w-full items-center justify-between gap-2 rounded-control border border-border-subtle bg-card px-3 py-2 text-left text-xs font-medium text-foreground transition-colors hover:bg-hover disabled:opacity-50"
                >
                  <span className="min-w-0 flex-1">{opt.text}</span>
                  <mk-icon name="chevron-right" size={14} className="shrink-0 text-muted-foreground" />
                </button>
              ))}
            </div>
          </>
        ) : currentRes?.status === "add_comment" ? (
          <>
            {currentRes.title && (
              <p
                data-testid="msg-report-step-title"
                className="m-0 font-medium leading-relaxed text-foreground"
              >
                {currentRes.title}
              </p>
            )}
            <label className="flex flex-col gap-1">
              <span className="font-medium text-muted-foreground">{copy.messageReportCommentLabel}</span>
              <textarea
                autoFocus
                data-testid="msg-report-comment"
                rows={3}
                value={comment}
                onChange={(ev) => setComment(ev.target.value)}
                placeholder={copy.messageReportCommentPlaceholder}
                className="resize-none rounded-control border border-input bg-background px-2.5 py-2 text-xs text-foreground outline-none placeholder:text-muted-foreground focus:border-ring"
              />
            </label>
            <p className="m-0 text-[11px] text-muted-foreground">
              {currentRes.commentOptional
                ? copy.messageReportCommentOptional
                : copy.messageReportCommentRequired}
            </p>
          </>
        ) : currentRes?.status === "reported" ? (
          <div
            data-testid="msg-report-success"
            className="flex items-center gap-2.5 py-2 text-xs text-foreground"
          >
            <mk-icon name="circle-check" size={16} className="shrink-0 text-success" />
            <span>{copy.messageReportSuccess}</span>
          </div>
        ) : null}

        {error && (
          <div
            role="alert"
            data-testid="msg-report-error"
            className="flex items-center justify-between gap-2 rounded-control border border-destructive bg-destructive-soft px-3 py-2 text-xs text-destructive"
          >
            <span>{error}</span>
            {!currentRes && (
              <button
                type="button"
                disabled={!canWriteUpstream}
                onClick={() => void runStep({ reset: true })}
                className="shrink-0 rounded-control border border-destructive px-2 py-0.5 text-[11px] font-medium text-destructive hover:bg-background/30 disabled:opacity-50"
              >
                {copy.dialogRetry}
              </button>
            )}
          </div>
        )}
      </div>

      <div className="flex items-center justify-between gap-2 px-5 pb-4 pt-4">
        <div>
          {canGoBack && (
            <button
              type="button"
              data-testid="msg-report-back-btn"
              disabled={loading}
              onClick={handleBack}
              className="inline-flex h-8 items-center gap-1 rounded-control border border-input bg-background px-2.5 text-xs font-medium text-foreground hover:bg-muted disabled:opacity-50"
            >
              <mk-icon name="arrow-left" size={13} />
              <span>{copy.dialogBack}</span>
            </button>
          )}
        </div>
        <div className="flex items-center gap-2">
          {currentRes?.status === "reported" ? (
            <button
              type="button"
              data-testid="msg-report-close-btn"
              onClick={onClose}
              className="inline-flex h-8 items-center justify-center rounded-control bg-primary px-3.5 text-xs font-medium text-primary-foreground hover:opacity-90"
            >
              {copy.dialogClose}
            </button>
          ) : (
            <>
              <button
                type="button"
                disabled={loading}
                onClick={onClose}
                className="inline-flex h-8 items-center justify-center rounded-control border border-input bg-background px-3 text-xs font-medium text-foreground hover:bg-muted disabled:opacity-50"
              >
                {copy.dialogCancel}
              </button>
              {currentRes?.status === "add_comment" && (
                <button
                  type="button"
                  data-testid="msg-report-submit-btn"
                  disabled={loading || !canWriteUpstream || (!currentRes.commentOptional && !comment.trim())}
                  onClick={handleSubmitComment}
                  className="inline-flex h-8 items-center justify-center rounded-control bg-destructive px-3.5 text-xs font-medium text-destructive-foreground transition-opacity hover:opacity-90 disabled:opacity-50"
                >
                  {loading ? copy.messageReportSubmitting : copy.messageReportSubmit}
                </button>
              )}
            </>
          )}
        </div>
      </div>
    </ModalDialogShell>
  );
}
