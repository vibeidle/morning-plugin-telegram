import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState } from "react";
import { fetchContacts, resolvePeer } from "@/bridge/api";
import { useHostContext } from "@/bridge/host-context";
import { usePresenceMap } from "@/hooks/usePresencePolling";
import { formatPeerLabel, formatPresenceText, isPresenceOnline } from "@/lib/format";
import { openOrLookupContactSession } from "@/lib/openContactSession";
import { getCopy } from "@/locales/i18n";
import { getContactTelegram, getContactUsernames, type Session } from "@/types/telegram";
import { ModalDialogShell } from "./ActionDialogs";
import { AtSignIcon } from "./Icons";

export function NewDirectChatDialog({
  open,
  sessions,
  canWriteUpstream = true,
  onOpenSession,
  onClose,
}: {
  open: boolean;
  sessions?: readonly Session[];
  canWriteUpstream?: boolean;
  onOpenSession: (sessionID: string, messageID?: string) => void;
  onClose: () => void;
}) {
  const { channelID, locale, toast } = useHostContext();
  const copy = getCopy(locale);
  const queryClient = useQueryClient();
  const presenceMap = usePresenceMap();
  const [query, setQuery] = useState("");
  const [error, setError] = useState<string | null>(null);
  const inputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    if (open) {
      setQuery("");
      setError(null);
      requestAnimationFrame(() => inputRef.current?.focus());
    }
  }, [open]);

  const contactsQuery = useQuery({
    queryKey: ["contacts", channelID],
    enabled: open,
    staleTime: 30_000,
    retry: false,
    queryFn: ({ signal }) => fetchContacts(signal),
  });

  const contacts = useMemo(() => {
    const items = contactsQuery.data?.data.items ?? [];
    return items.filter((c) => {
      const tg = getContactTelegram(c);
      return !(tg?.isDeleted || c.payload?.isDeleted);
    });
  }, [contactsQuery.data]);

  const normalizedQuery = query.trim().toLowerCase().replace(/^@+/, "");

  const filteredContacts = useMemo(() => {
    if (!normalizedQuery) return contacts;
    return contacts.filter((c) => {
      const usernames = getContactUsernames(c);
      const name = (c.displayName || c.name || "").toLowerCase();
      const phone = (c.phones?.[0] || getContactTelegram(c)?.phone || "").replace(/\s+/g, "").toLowerCase();
      return (
        name.includes(normalizedQuery) ||
        usernames.some((u) => u.toLowerCase().includes(normalizedQuery)) ||
        phone.includes(normalizedQuery)
      );
    });
  }, [contacts, normalizedQuery]);

  const openContactMutation = useMutation({
    mutationFn: (peerID: string) =>
      openOrLookupContactSession({
        peerID,
        channelID,
        sessions,
        canWriteUpstream,
        queryClient,
      }),
    onSuccess: (res) => {
      if (res.status === "read_only") {
        setError(copy.errOpenSessionReadOnly);
        void toast.info(copy.errOpenSessionReadOnly);
        return;
      }
      setError(null);
      onClose();
      onOpenSession(res.sessionID);
    },
    onError: (err) => {
      const msg = err instanceof Error ? err.message : copy.errOpenSession;
      setError(msg);
      void toast.error(msg);
    },
  });

  const handleSelectContact = (peerID: string) => {
    openContactMutation.mutate(peerID);
  };

  const resolveMutation = useMutation({
    mutationFn: (raw: string) => resolvePeer(raw),
    onSuccess: (res) => {
      setError(null);
      void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
      onClose();
      onOpenSession(res.sessionID, res.messageID);
    },
    onError: (err) => {
      const msg = err instanceof Error ? err.message : copy.errPeerResolve;
      setError(msg);
      void toast.error(msg);
    },
  });

  const trimmed = query.trim();
  const isResolvableQuery =
    trimmed.length >= 2 &&
    (trimmed.startsWith("@") ||
      trimmed.includes("t.me/") ||
      /^\+?\d{6,}$/.test(trimmed.replace(/[\s-]/g, "")) ||
      filteredContacts.length === 0);

  const pending = openContactMutation.isPending || resolveMutation.isPending;

  return (
    <ModalDialogShell
      open={open}
      title={copy.newDirectChatAction}
      testId="new-direct-chat-dialog"
      widthClass="w-[420px]"
      onClose={onClose}
    >
      <div className="flex flex-col gap-2 px-5 pt-3 pb-2">
        <label className="flex h-8 items-center gap-2 rounded-control border border-border bg-background px-2.5 text-muted-foreground focus-within:border-ring">
          <mk-icon name="search" size={14} className="shrink-0" />
          <input
            ref={inputRef}
            type="text"
            data-testid="new-direct-chat-input"
            value={query}
            onChange={(ev) => {
              setQuery(ev.target.value);
              setError(null);
            }}
            onKeyDown={(ev) => {
              if (ev.key === "Enter" && trimmed && !pending) {
                ev.preventDefault();
                if (
                  filteredContacts.length > 0 &&
                  (!canWriteUpstream || (!trimmed.startsWith("@") && !trimmed.includes("t.me/")))
                ) {
                  handleSelectContact(filteredContacts[0].id);
                } else if (canWriteUpstream) {
                  resolveMutation.mutate(trimmed);
                } else {
                  setError(copy.errOpenSessionReadOnly);
                  void toast.info(copy.errOpenSessionReadOnly);
                }
              }
            }}
            aria-label={copy.newDirectChatPlaceholder}
            placeholder={copy.newDirectChatPlaceholder}
            className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
          />
          {query && (
            <button
              type="button"
              aria-label={copy.clearSearchLabel}
              onClick={() => setQuery("")}
              className="inline-flex size-5 shrink-0 items-center justify-center rounded text-muted-foreground hover:bg-hover hover:text-foreground"
            >
              <mk-icon name="x" size={12} />
            </button>
          )}
        </label>

        {!canWriteUpstream && !error && (
          <div
            role="status"
            data-testid="new-direct-chat-readonly-notice"
            className="rounded-control border border-warning bg-warning-soft px-2.5 py-2 text-xs text-warning"
          >
            {copy.errOpenSessionReadOnly}
          </div>
        )}

        {error && (
          <div
            role="alert"
            data-testid="new-direct-chat-error"
            className="rounded-control border border-destructive bg-destructive-soft px-2.5 py-2 text-xs text-destructive"
          >
            {error}
          </div>
        )}
      </div>

      <div className="flex max-h-[292px] flex-col overflow-y-auto px-3 pb-2">
        {contactsQuery.isPending ? (
          <div className="py-6 text-center text-xs text-muted-foreground">{copy.loading}</div>
        ) : (
          <>
            {filteredContacts.map((c) => {
              const tg = getContactTelegram(c);
              const isBot = Boolean(tg?.isBot || c.payload?.isBot);
              const usernames = getContactUsernames(c);
              const { title, handle } = formatPeerLabel(c.displayName || c.name, usernames[0], c.id);
              const presence = presenceMap[c.id];
              const online = !isBot && isPresenceOnline(presence);
              const subtitle =
                handle ||
                c.phones?.[0] ||
                tg?.phone ||
                formatPresenceText(presence, locale, isBot);

              return (
                <button
                  key={c.id}
                  type="button"
                  data-testid={`new-dm-contact-${c.id}`}
                  disabled={pending}
                  onClick={() => handleSelectContact(c.id)}
                  className="tg-ring-popover flex min-h-[44px] w-full items-center gap-2.5 rounded-control px-2 py-1.5 text-left transition-colors hover:bg-hover disabled:opacity-60"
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
                    {online && (
                      <span className="tg-online-dot absolute -bottom-0.5 -right-0.5 size-2.5 rounded-full" />
                    )}
                    {isBot && (
                      <span className="tg-av-badge" aria-hidden="true">
                        <mk-icon name="bot" size={11} />
                      </span>
                    )}
                  </div>
                  <div className="min-w-0 flex-1">
                    <div className="truncate text-sm font-medium text-foreground">{title}</div>
                    {subtitle && (
                      <div className="truncate text-xs text-muted-foreground">{subtitle}</div>
                    )}
                  </div>
                </button>
              );
            })}

            {isResolvableQuery && canWriteUpstream && (
              <button
                type="button"
                data-testid="new-dm-resolve-btn"
                disabled={pending}
                onClick={() => resolveMutation.mutate(trimmed)}
                className="flex min-h-[44px] w-full items-center gap-2.5 rounded-control px-2 py-1.5 text-left transition-colors hover:bg-hover disabled:opacity-60"
              >
                <span className="inline-flex size-8 shrink-0 items-center justify-center rounded-full bg-muted text-muted-foreground">
                  <AtSignIcon size={15} />
                </span>
                <span className="min-w-0 flex-1 truncate text-sm font-medium text-foreground">
                  {copy.newDirectChatLookup(trimmed)}
                </span>
              </button>
            )}

            {filteredContacts.length === 0 && !isResolvableQuery && (
              <div className="py-6 text-center text-xs text-muted-foreground">
                {copy.newDirectChatNoContacts}
              </div>
            )}
          </>
        )}
      </div>

      <div className="flex items-center justify-end gap-2 px-5 pb-4 pt-4">
        <button
          type="button"
          onClick={onClose}
          className="inline-flex h-8 items-center justify-center rounded-control border border-input bg-card px-3 text-xs font-medium text-foreground transition-colors hover:bg-muted"
        >
          {copy.dialogCancel}
        </button>
      </div>
    </ModalDialogShell>
  );
}
