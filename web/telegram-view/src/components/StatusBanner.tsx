import { useEffect, useState } from "react";
import { openTelegramAdminPage } from "@/bridge/api";
import { useHostContext } from "@/bridge/host-context";
import { formatCountdown } from "@/lib/format";
import { getCopy } from "@/locales/i18n";
import type { ChannelTelegramPayload, ChatType } from "@/types/telegram";

export function StatusBanner({
  channelTelegram,
  fromBackup,
  activeChatType,
}: {
  channelTelegram?: ChannelTelegramPayload;
  fromBackup: boolean;
  activeChatType?: ChatType;
}) {
  const { locale, openExternal } = useHostContext();
  const copy = getCopy(locale);
  const [privacyDismissed, setPrivacyDismissed] = useState(false);
  const [nowMs, setNowMs] = useState(() => Date.now());
  const [showTransientBanner, setShowTransientBanner] = useState(false);

  const state = channelTelegram?.connectionState;
  const floodWaitUntil = channelTelegram?.floodWaitUntil;
  const isTransientConnecting = state === "connecting" || state === "reconnecting";

  useEffect(() => {
    if (!isTransientConnecting) {
      setShowTransientBanner(false);
      return;
    }
    const timer = window.setTimeout(() => {
      setShowTransientBanner(true);
    }, 600);
    return () => window.clearTimeout(timer);
  }, [isTransientConnecting]);

  useEffect(() => {
    if (state !== "flood_wait" || !floodWaitUntil) return;
    setNowMs(Date.now());
    const id = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [state, floodWaitUntil]);

  // Highest severity first: 1. Backup read-only mode
  if (fromBackup) {
    return (
      <div
        role="status"
        data-testid="banner-backup"
        className="flex min-h-9 shrink-0 items-center gap-2 border-b border-border bg-muted/60 px-5 text-xs text-foreground"
      >
        <mk-icon name="cloud-off" size={14} className="shrink-0 text-muted-foreground" />
        <span className="min-w-0 flex-1 truncate">{copy.backupBanner}</span>
      </div>
    );
  }

  // 2. Action-required error states -> one-click jump to plugin:telegram/main
  if (
    state === "auth_expired" ||
    state === "frozen" ||
    state === "webhook_conflict" ||
    state === "proxy_error"
  ) {
    const message =
      state === "auth_expired"
        ? copy.authExpiredBanner
        : state === "frozen"
          ? copy.frozenBanner
          : state === "webhook_conflict"
            ? copy.webhookConflictBanner
            : copy.proxyErrorBanner;

    return (
      <div
        role="alert"
        data-testid={`banner-${state}`}
        className="flex min-h-9 shrink-0 items-center gap-2 border-b border-border bg-destructive-soft px-5 text-xs text-foreground"
      >
        <mk-icon name="triangle-alert" size={14} className="shrink-0 text-destructive" />
        <span className="min-w-0 flex-1 truncate">{message}</span>
        <button
          type="button"
          onClick={() => void openTelegramAdminPage()}
          className="shrink-0 rounded-control px-2 py-1 text-xs font-semibold text-destructive hover:bg-hover"
        >
          {copy.openAdminAction}
        </button>
      </div>
    );
  }

  // 3. Flood wait live countdown
  if (state === "flood_wait") {
    const { text: countdown } = formatCountdown(floodWaitUntil, nowMs);
    return (
      <div
        role="status"
        data-testid="banner-flood-wait"
        className="flex min-h-9 shrink-0 items-center gap-2 border-b border-border bg-warning-soft px-5 text-xs text-foreground"
      >
        <mk-icon name="clock" size={14} className="shrink-0 text-warning" />
        <span className="tabular min-w-0 flex-1 truncate">{copy.floodWaitBanner(countdown)}</span>
      </div>
    );
  }

  // 3.5. Connecting / Reconnecting banner delayed by 600ms so brief blips never flicker (S-6)
  if (isTransientConnecting && showTransientBanner) {
    const message =
      state === "connecting" ? copy.connectingBanner : copy.reconnectingBanner;
    return (
      <div
        role="status"
        data-testid={`banner-${state}`}
        className="flex min-h-9 shrink-0 items-center gap-2 border-b border-border bg-muted/60 px-5 text-xs text-foreground"
      >
        <mk-icon name="loader-circle" size={14} className="shrink-0 animate-spin text-muted-foreground" />
        <span className="min-w-0 flex-1 truncate">{message}</span>
      </div>
    );
  }

  // 4. Bot privacy mode info banner in group chats
  const isBotGroupWithPrivacy =
    channelTelegram?.accountType === "bot" &&
    channelTelegram.canReadAllGroupMessages === false &&
    (activeChatType === "group" || activeChatType === "supergroup") &&
    !privacyDismissed;

  if (isBotGroupWithPrivacy) {
    return (
      <div
        role="status"
        data-testid="banner-privacy-mode"
        className="flex min-h-9 shrink-0 items-center gap-2 border-b border-border bg-warning-soft px-5 text-xs text-foreground"
      >
        <mk-icon name="shield" size={14} className="shrink-0 text-warning" />
        <span className="min-w-0 flex-1 truncate">
          {copy.privacyModeBanner}
          <span aria-hidden="true"> · </span>
          <a
            href="https://core.telegram.org/bots/features#privacy-mode"
            data-testid="privacy-mode-guide-link"
            onClick={(ev) => {
              ev.preventDefault();
              void openExternal("https://core.telegram.org/bots/features#privacy-mode");
            }}
            className="font-semibold text-foreground underline underline-offset-2 hover:opacity-80"
          >
            {copy.privacyModeGuide}
          </a>
        </span>
        <button
          type="button"
          aria-label={copy.dismissNotice}
          onClick={() => setPrivacyDismissed(true)}
          className="inline-flex size-6 shrink-0 items-center justify-center rounded-control text-foreground hover:bg-hover"
        >
          <mk-icon name="x" size={13} />
        </button>
      </div>
    );
  }

  return null;
}
