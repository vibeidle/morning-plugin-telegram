import { useEffect, useRef, useState } from "react";
import { useHostContext } from "@/bridge/host-context";
import { COMPOSER_EMOJI_GROUPS, type EmojiCategory } from "@/lib/emojis";
import { getCopy } from "@/locales/i18n";

export function EmojiPickerPopover({
  onPick,
  onClose,
  align = "left",
}: {
  onPick: (emoji: string) => void;
  onClose: () => void;
  align?: "left" | "right";
}) {
  const { locale } = useHostContext();
  const copy = getCopy(locale);
  const [activeCat, setActiveCat] = useState<EmojiCategory["id"]>("frequent");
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

  const currentGroup =
    COMPOSER_EMOJI_GROUPS.find((g) => g.id === activeCat) ?? COMPOSER_EMOJI_GROUPS[0];

  const catLabels: Record<EmojiCategory["id"], string> = {
    frequent: copy.emojiCatFrequent,
    smileys: copy.emojiCatSmileys,
    gestures: copy.emojiCatGestures,
    symbols: copy.emojiCatSymbols,
  };

  const alignClass = align === "right" ? "right-0" : "left-0";

  return (
    <div
      ref={containerRef}
      data-testid="composer-emoji-popover"
      role="dialog"
      aria-label={copy.composerEmoji}
      className={`absolute ${alignClass} bottom-full z-30 mb-1.5 w-[280px] rounded-card border border-border bg-popover p-2 shadow-popover`}
    >
      <div className="mb-1.5 flex items-center gap-1 border-b border-border-subtle pb-1.5" role="tablist">
        {COMPOSER_EMOJI_GROUPS.map((group) => {
          const active = group.id === activeCat;
          return (
            <button
              key={group.id}
              type="button"
              role="tab"
              aria-selected={active}
              title={catLabels[group.id]}
              onClick={() => setActiveCat(group.id)}
              className={`inline-flex h-7 flex-1 items-center justify-center gap-1 rounded-control px-1.5 text-xs transition-colors ${
                active
                  ? "bg-selected font-medium text-foreground"
                  : "text-muted-foreground hover:bg-hover hover:text-foreground"
              }`}
            >
              <span className="text-sm">{group.icon}</span>
              <span className="truncate">{catLabels[group.id]}</span>
            </button>
          );
        })}
      </div>

      <div className="grid max-h-[196px] grid-cols-8 gap-0.5 overflow-y-auto pr-0.5">
        {currentGroup.emojis.map((emoji) => (
          <button
            key={emoji}
            type="button"
            aria-label={emoji}
            onClick={() => onPick(emoji)}
            className="inline-flex size-7 items-center justify-center rounded-control text-base transition-colors hover:bg-hover"
          >
            {emoji}
          </button>
        ))}
      </div>
    </div>
  );
}
