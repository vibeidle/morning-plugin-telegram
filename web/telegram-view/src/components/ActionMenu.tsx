import { useEffect, useRef, type ReactNode } from "react";
import { useHostContext } from "@/bridge/host-context";
import { getCopy } from "@/locales/i18n";
import { MUTE_FOREVER_UNTIL } from "@/types/telegram";

export type ActionMenuEntry =
  | { kind: "separator"; id: string }
  | {
      kind?: "item";
      id: string;
      label: string;
      icon?: ReactNode;
      danger?: boolean;
      disabled?: boolean;
      checked?: boolean;
      hint?: string;
      testId?: string;
      onSelect: () => void;
    };

export function ActionMenu({
  open,
  items,
  ariaLabel,
  align = "right",
  placement = "bottom",
  widthClass = "w-[212px]",
  testId = "action-menu",
  onClose,
}: {
  open: boolean;
  items: readonly ActionMenuEntry[];
  ariaLabel: string;
  align?: "left" | "right";
  placement?: "bottom" | "top";
  widthClass?: string;
  testId?: string;
  onClose: () => void;
}) {
  const menuRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!open) return;

    const handlePointerDown = (ev: MouseEvent) => {
      const target = ev.target as Node | null;
      if (!menuRef.current) return;
      if (target && menuRef.current.contains(target)) return;
      const parent = menuRef.current.parentElement;
      if (target && parent && parent.contains(target)) return;
      onClose();
    };

    const handleKeyDown = (ev: KeyboardEvent) => {
      if (ev.key === "Escape") {
        ev.stopPropagation();
        onClose();
        return;
      }
      if (!menuRef.current) return;
      if (!["ArrowDown", "ArrowUp", "Home", "End"].includes(ev.key)) return;
      const buttons = Array.from(
        menuRef.current.querySelectorAll<HTMLButtonElement>('button[role="menuitem"]:not(:disabled)'),
      );
      if (buttons.length === 0) return;
      ev.preventDefault();
      const currentIdx = buttons.indexOf(document.activeElement as HTMLButtonElement);
      let nextIdx = 0;
      if (ev.key === "Home") nextIdx = 0;
      else if (ev.key === "End") nextIdx = buttons.length - 1;
      else if (ev.key === "ArrowDown") nextIdx = currentIdx < 0 ? 0 : (currentIdx + 1) % buttons.length;
      else if (ev.key === "ArrowUp")
        nextIdx = currentIdx <= 0 ? buttons.length - 1 : (currentIdx - 1 + buttons.length) % buttons.length;
      buttons[nextIdx]?.focus();
    };

    document.addEventListener("mousedown", handlePointerDown);
    document.addEventListener("keydown", handleKeyDown);
    return () => {
      document.removeEventListener("mousedown", handlePointerDown);
      document.removeEventListener("keydown", handleKeyDown);
    };
  }, [open, onClose]);

  if (!open || items.length === 0) return null;

  const alignClass = align === "left" ? "left-0" : "right-0";
  const placementClass = placement === "top" ? "bottom-full mb-1" : "top-full mt-1";

  return (
    <div
      ref={menuRef}
      role="menu"
      aria-label={ariaLabel}
      data-testid={testId}
      className={`absolute ${alignClass} ${placementClass} z-40 ${widthClass} rounded-card bg-popover p-1 text-popover-foreground shadow-popover`}
    >
      {items.map((entry) => {
        if (entry.kind === "separator") {
          return (
            <hr
              key={entry.id}
              aria-hidden="true"
              className="my-1 border-0 border-t border-border-subtle"
            />
          );
        }

        return (
          <button
            key={entry.id}
            type="button"
            role="menuitem"
            data-testid={entry.testId}
            disabled={entry.disabled}
            onClick={() => {
              onClose();
              entry.onSelect();
            }}
            className={`flex min-h-[30px] w-full items-center gap-2 rounded-control px-2.5 py-1 text-left text-sm font-normal transition-colors disabled:opacity-50 ${
              entry.danger
                ? "text-destructive hover:bg-destructive-soft focus-visible:bg-destructive-soft"
                : "text-popover-foreground hover:bg-hover focus-visible:bg-hover"
            }`}
          >
            <span className="inline-flex size-4 shrink-0 items-center justify-center opacity-85">
              {entry.icon}
            </span>
            <span className="min-w-0 flex-1 truncate">{entry.label}</span>
            {entry.checked && (
              <mk-icon name="check" size={13} className="shrink-0 text-foreground" />
            )}
            {entry.hint && (
              <span className="tabular shrink-0 text-[11px] font-normal text-muted-foreground">
                {entry.hint}
              </span>
            )}
          </button>
        );
      })}
    </div>
  );
}

export function MuteDurationMenu({
  open,
  muted,
  muteUntil,
  align = "left",
  placement = "bottom",
  onSelect,
  onClose,
}: {
  open: boolean;
  muted: boolean;
  muteUntil?: number;
  align?: "left" | "right";
  placement?: "bottom" | "top";
  onSelect: (choice: { muted: boolean; muteUntil?: number; label: string }) => void;
  onClose: () => void;
}) {
  const { locale } = useHostContext();
  const copy = getCopy(locale);

  const isForever = muted && muteUntil === MUTE_FOREVER_UNTIL;
  const nowSec = () => Math.floor(Date.now() / 1000);

  const items: ActionMenuEntry[] = [
    {
      id: "mute-1h",
      testId: "mute-option-1h",
      label: copy.mute1Hour,
      icon: <mk-icon name="bell-off" size={14} />,
      onSelect: () =>
        onSelect({ muted: true, muteUntil: nowSec() + 3600, label: copy.mute1Hour }),
    },
    {
      id: "mute-8h",
      testId: "mute-option-8h",
      label: copy.mute8Hours,
      icon: <mk-icon name="bell-off" size={14} />,
      onSelect: () =>
        onSelect({ muted: true, muteUntil: nowSec() + 8 * 3600, label: copy.mute8Hours }),
    },
    {
      id: "mute-24h",
      testId: "mute-option-24h",
      label: copy.mute24Hours,
      icon: <mk-icon name="bell-off" size={14} />,
      onSelect: () =>
        onSelect({ muted: true, muteUntil: nowSec() + 24 * 3600, label: copy.mute24Hours }),
    },
    {
      id: "mute-forever",
      testId: "mute-option-forever",
      label: copy.muteForever,
      icon: <mk-icon name="bell-off" size={14} />,
      checked: isForever,
      onSelect: () =>
        onSelect({ muted: true, muteUntil: MUTE_FOREVER_UNTIL, label: copy.muteForever }),
    },
    { kind: "separator", id: "sep-unmute" },
    {
      id: "unmute",
      testId: "mute-option-unmute",
      label: copy.actionUnmute,
      icon: <mk-icon name="bell" size={14} />,
      checked: !muted,
      onSelect: () => onSelect({ muted: false, label: copy.actionUnmute }),
    },
  ];

  return (
    <ActionMenu
      open={open}
      items={items}
      ariaLabel={copy.actionMute}
      align={align}
      placement={placement}
      widthClass="w-[180px]"
      testId="mute-duration-menu"
      onClose={onClose}
    />
  );
}
