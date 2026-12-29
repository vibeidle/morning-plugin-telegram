import { getMorningBridge } from "@/bridge/kit";
import { enCopy, zhCopy } from "@/locales/i18n";

function resolveNoticeLocale(): "zh-Hans" | "en" {
  const hostLocale = getMorningBridge()?.context?.locale;
  const candidate = hostLocale || (typeof navigator !== "undefined" ? navigator.language : "") || "en";
  return candidate.toLowerCase().startsWith("zh") ? "zh-Hans" : "en";
}

/**
 * Fail-fast notice shown when an older Morning host loads this view without window.morningKit.
 * Uses only plain HTML + CSS (zero <mk-*> custom elements) so it renders reliably on any host.
 */
export function MissingKitNotice() {
  const copy = resolveNoticeLocale() === "zh-Hans" ? zhCopy : enCopy;
  return (
    <div
      role="alert"
      data-testid="missing-kit-notice"
      className="flex h-full w-full items-center justify-center bg-background p-6 text-foreground"
    >
      <div className="max-w-md space-y-2 rounded-card border border-border bg-card p-6 text-center shadow-dialog">
        <h1 className="text-base font-semibold text-foreground">{copy.noKitTitle}</h1>
        <p className="text-xs leading-relaxed text-muted-foreground">{copy.noKitDesc}</p>
      </div>
    </div>
  );
}
