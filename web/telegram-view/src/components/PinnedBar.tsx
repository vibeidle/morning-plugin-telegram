import { useQuery } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { fetchPinnedMessages } from "@/bridge/api";
import { useHostContext } from "@/bridge/host-context";
import { formatMediaPreviewSnippet, formatPeerLabel } from "@/lib/format";
import { getCopy } from "@/locales/i18n";
import type { PinnedMessageSummary } from "@/types/telegram";
import { ListIcon } from "./Icons";

export function PinnedBar({
  sessionID,
  subsessionID,
  onJumpToMessage,
  onViewAllPinned,
}: {
  sessionID: string;
  subsessionID?: string;
  onJumpToMessage: (messageID: string) => void;
  onViewAllPinned?: () => void;
}) {
  const { channelID, locale } = useHostContext();
  const copy = getCopy(locale);
  const [activeIndex, setActiveIndex] = useState(0);

  const pinnedQuery = useQuery({
    queryKey: ["pinned-messages", channelID, sessionID, subsessionID ?? ""],
    enabled: Boolean(sessionID),
    staleTime: 30_000,
    retry: false,
    queryFn: () =>
      fetchPinnedMessages({
        sessionID,
        ...(subsessionID ? { subsessionID } : {}),
        limit: 50,
      }),
  });

  const items: PinnedMessageSummary[] = pinnedQuery.data?.items ?? [];
  const totalCount = Math.max(pinnedQuery.data?.totalCount ?? 0, items.length);

  useEffect(() => {
    setActiveIndex(0);
  }, [sessionID, subsessionID]);

  useEffect(() => {
    if (items.length > 0 && activeIndex >= items.length) {
      setActiveIndex(0);
    }
  }, [items.length, activeIndex]);

  if (items.length === 0) return null;

  const reachableCount = items.length;
  const safeIndex = activeIndex % reachableCount;
  const activeItem = items[safeIndex];
  const hasMultiple = reachableCount > 1 || totalCount > 1;
  const isCapped = totalCount > reachableCount;
  const counterText = !hasMultiple
    ? copy.pinnedBarSingle
    : isCapped
      ? copy.pinnedBarCounterCapped(safeIndex + 1, reachableCount, totalCount)
      : copy.pinnedBarCounter(safeIndex + 1, reachableCount);
  const tickCount = Math.min(reachableCount, 6);
  const activeTickIndex =
    reachableCount <= 6 ? safeIndex : Math.floor((safeIndex / reachableCount) * tickCount);

  const senderLabel =
    activeItem.senderName || activeItem.senderUsername
      ? formatPeerLabel(activeItem.senderName, activeItem.senderUsername).title
      : "";
  const previewText =
    formatMediaPreviewSnippet(activeItem.snippet, activeItem.mediaType, copy, {
      prefixMediaType: true,
    }) || copy.pinnedBarSingle;

  const handleJumpAndCycle = () => {
    onJumpToMessage(activeItem.messageID);
    if (items.length > 1) {
      setActiveIndex((prev) => (prev + 1) % items.length);
    }
  };

  return (
    <div
      data-testid="pinned-bar"
      className="flex h-[38px] shrink-0 items-center gap-2.5 border-b border-border-subtle bg-background pl-6 pr-3"
    >
      <button
        type="button"
        data-testid="pinned-bar-jump"
        aria-label={copy.pinnedBarJumpLabel}
        onClick={handleJumpAndCycle}
        className="flex h-full min-w-0 flex-1 items-center gap-2.5 border-0 bg-transparent p-0 text-left text-xs transition-colors hover:opacity-85"
      >
        <span className="tg-pin-ticks" aria-hidden="true" data-testid="pinned-bar-ticks">
          {Array.from({ length: tickCount }).map((_, idx) => (
            <i key={idx} className={idx === activeTickIndex ? "is-active" : undefined} />
          ))}
        </span>
        <span
          data-testid="pinned-bar-counter"
          className="tabular shrink-0 font-medium text-muted-foreground"
        >
          {counterText}
        </span>
        {senderLabel && (
          <span className="shrink-0 font-medium text-foreground">{senderLabel}:</span>
        )}
        <span data-testid="pinned-bar-snippet" className="min-w-0 flex-1 truncate text-foreground">
          {previewText}
        </span>
      </button>

      {onViewAllPinned && (
        <button
          type="button"
          data-testid="pinned-bar-view-all"
          aria-label={copy.pinnedBarViewAll}
          title={copy.pinnedBarViewAll}
          onClick={onViewAllPinned}
          className="inline-flex size-6 shrink-0 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
        >
          <ListIcon size={14} />
        </button>
      )}
    </div>
  );
}
