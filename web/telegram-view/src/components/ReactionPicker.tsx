import { useEffect, useRef, useState } from "react";
import { useHostContext } from "@/bridge/host-context";
import { TELEGRAM_QUICK_REACTIONS, TELEGRAM_STANDARD_REACTIONS } from "@/lib/emojis";
import { getCopy } from "@/locales/i18n";
import type { MessageReaction } from "@/types/telegram";

export function ReactionPicker({
  reactions,
  onSelect,
  onClose,
  align = "right",
}: {
  reactions?: readonly MessageReaction[];
  onSelect: (emoji: string, alreadyChosen: boolean) => void;
  onClose: () => void;
  align?: "left" | "right";
}) {
  const { locale } = useHostContext();
  const copy = getCopy(locale);
  const [expanded, setExpanded] = useState(false);
  const containerRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    const handlePointerDown = (ev: MouseEvent) => {
      if (containerRef.current && !containerRef.current.contains(ev.target as Node)) {
        onClose();
      }
    };
    const handleKeyDown = (ev: KeyboardEvent) => {
      if (ev.key === "Escape") {
        ev.stopPropagation();
        onClose();
      }
    };
    document.addEventListener("mousedown", handlePointerDown);
    document.addEventListener("keydown", handleKeyDown);
    return () => {
      document.removeEventListener("mousedown", handlePointerDown);
      document.removeEventListener("keydown", handleKeyDown);
    };
  }, [onClose]);

  const isChosen = (emoji: string) =>
    Boolean(reactions?.some((r) => r.emoji === emoji && r.chosen));

  const alignClass = align === "left" ? "left-0" : "right-0";

  if (expanded) {
    return (
      <div
        ref={containerRef}
        data-testid="expanded-reaction-picker"
        role="dialog"
        aria-label={copy.reactionPickerAllTitle}
        className={`absolute ${alignClass} top-8 z-30 w-[276px] rounded-card border border-border bg-popover p-2 shadow-popover`}
      >
        <div className="mb-1.5 flex items-center justify-between px-1">
          <span className="text-[11px] font-medium text-muted-foreground">
            {copy.reactionPickerAllTitle}
          </span>
          <button
            type="button"
            aria-label={copy.closeLabel}
            onClick={onClose}
            className="inline-flex size-5 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
          >
            <mk-icon name="x" size={12} />
          </button>
        </div>
        <div className="grid max-h-[212px] grid-cols-8 gap-0.5 overflow-y-auto pr-0.5">
          {TELEGRAM_STANDARD_REACTIONS.map((emoji) => {
            const chosen = isChosen(emoji);
            return (
              <button
                key={emoji}
                type="button"
                aria-pressed={chosen}
                aria-label={emoji}
                onClick={() => {
                  onSelect(emoji, chosen);
                  onClose();
                }}
                className={`inline-flex size-7 items-center justify-center rounded-control text-base transition-colors ${
                  chosen ? "tg-brand-pill border" : "hover:bg-hover"
                }`}
              >
                {emoji}
              </button>
            );
          })}
        </div>
      </div>
    );
  }

  return (
    <div
      ref={containerRef}
      data-testid="quick-emoji-picker"
      className={`absolute ${alignClass} top-8 z-30 flex items-center gap-0.5 rounded-card border border-border bg-popover p-1 shadow-popover`}
    >
      {TELEGRAM_QUICK_REACTIONS.map((emoji) => {
        const chosen = isChosen(emoji);
        return (
          <button
            key={emoji}
            type="button"
            aria-pressed={chosen}
            aria-label={emoji}
            onClick={() => {
              onSelect(emoji, chosen);
              onClose();
            }}
            className={`inline-flex size-7 items-center justify-center rounded-control text-sm transition-colors ${
              chosen ? "tg-brand-pill border" : "hover:bg-hover"
            }`}
          >
            {emoji}
          </button>
        );
      })}
      <button
        type="button"
        data-testid="expand-reactions-btn"
        aria-label={copy.reactionMore}
        title={copy.reactionMore}
        onClick={() => setExpanded(true)}
        className="inline-flex size-7 items-center justify-center rounded-control text-muted-foreground transition-colors hover:bg-hover hover:text-foreground"
      >
        <mk-icon name="plus" size={14} />
      </button>
    </div>
  );
}
