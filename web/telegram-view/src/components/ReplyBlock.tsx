import { resolveMediaUrl } from "@/bridge/files";
import { useHostContext } from "@/bridge/host-context";
import { formatPeerLabel, formatReplyPreviewSnippet } from "@/lib/format";
import { getCopy } from "@/locales/i18n";
import type { ReplyRef } from "@/types/telegram";
import { QuoteMarkIcon } from "./Icons";
import { RichText } from "./RichText";

export function ReplyBlock({
  reply,
  onJump,
  testId = "quote-block",
  interactive = true,
  className,
}: {
  reply: ReplyRef;
  onJump?: (reply: ReplyRef) => void;
  testId?: string;
  interactive?: boolean;
  className?: string;
}) {
  const { locale } = useHostContext();
  const copy = getCopy(locale);

  const { text: snippetText, title: snippetTitle } = formatReplyPreviewSnippet(reply, copy);
  const isDeletedWithoutQuote = Boolean(reply.deleted && (!reply.isQuote || !snippetText));

  if (isDeletedWithoutQuote) {
    return (
      <div
        data-testid="reply-block-deleted"
        data-reply-deleted="true"
        className={`tg-reply-block inline-flex min-h-[26px] max-w-[min(560px,100%)] items-center gap-1.5 self-start rounded-[6px] bg-muted/50 py-1 pr-2.5 text-xs italic text-muted-foreground ${
          className ?? ""
        }`}
      >
        <mk-icon name="reply" size={12} className="shrink-0 text-muted-foreground" />
        <span>{copy.replyOriginalDeleted}</span>
      </div>
    );
  }

  const { title: senderTitle, handle: senderHandle } = formatPeerLabel(
    reply.senderName,
    reply.senderUsername,
    reply.senderID,
  );
  const hasValidThumb = Boolean(reply.thumbRef && resolveMediaUrl(reply.thumbRef));
  const showSourceBadge = Boolean(reply.sessionID && reply.sourceTitle);
  const isClickable = Boolean(interactive && onJump && (reply.messageID || reply.sessionID));

  const sharedClasses = [
    "tg-reply-block relative inline-flex max-w-[min(560px,100%)] self-start text-left text-xs leading-[18px] transition-colors",
    reply.replyToSelf ? "tg-reply-self" : "",
    reply.isQuote
      ? "tg-reply-quote items-start gap-2"
      : "min-h-[36px] items-center gap-2 rounded-[6px] bg-transparent py-1 pr-2.5 hover:bg-muted/60",
    className ?? "",
  ]
    .filter(Boolean)
    .join(" ");

  const inner = (
    <>
      {hasValidThumb && reply.thumbRef && (
        <mk-avatar
          data-testid="reply-thumb"
          src={reply.thumbRef}
          name=""
          seed={reply.messageID || reply.thumbRef}
          size={30}
          shape={reply.mediaType === "video_note" ? "circle" : "rounded"}
          className="shrink-0"
        />
      )}
      <span className="grid min-w-0 flex-1">
        <span className="flex min-w-0 items-center gap-1.5">
          <span className="truncate font-semibold text-foreground">{senderTitle}</span>
          {senderHandle && (
            <span className="truncate text-xs text-muted-foreground">{senderHandle}</span>
          )}
          {showSourceBadge && (
            <span
              data-testid="reply-source-badge"
              className="inline-flex min-w-0 items-center gap-1 text-muted-foreground"
            >
              <span aria-hidden="true">·</span>
              <span className="truncate">{reply.sourceTitle}</span>
            </span>
          )}
        </span>
        {reply.isQuote ? (
          <>
            {snippetText && (
              <RichText
                text={snippetText}
                entities={reply.quoteEntities}
                interactive={false}
                className="wrap-anywhere mt-0.5 line-clamp-6 whitespace-pre-wrap text-xs leading-[19px] text-foreground"
              />
            )}
            {reply.deleted && (
              <span
                data-testid="reply-deleted-note"
                className="mt-0.5 text-[11px] italic text-muted-foreground"
              >
                {copy.quoteOriginalDeletedNote}
              </span>
            )}
          </>
        ) : (
          snippetText && (
            <span title={snippetTitle} className="truncate text-xs text-muted-foreground">
              {snippetText}
            </span>
          )
        )}
      </span>
      {reply.isQuote && (
        <span
          data-testid="reply-quote-icon"
          aria-hidden="true"
          className="pointer-events-none absolute right-2.5 top-2 text-faint"
        >
          <QuoteMarkIcon size={14} />
        </span>
      )}
    </>
  );

  if (!isClickable) {
    return (
      <div
        data-testid={testId}
        data-reply-self={reply.replyToSelf ? "true" : undefined}
        data-reply-quote={reply.isQuote ? "true" : undefined}
        data-reply-deleted={reply.deleted ? "true" : undefined}
        className={sharedClasses}
      >
        {inner}
      </div>
    );
  }

  return (
    <button
      type="button"
      data-testid={testId}
      data-reply-self={reply.replyToSelf ? "true" : undefined}
      data-reply-quote={reply.isQuote ? "true" : undefined}
      data-reply-deleted={reply.deleted ? "true" : undefined}
      aria-label={`${copy.replyJumpLabel}: ${senderTitle}`}
      onClick={() => onJump?.(reply)}
      className={sharedClasses}
    >
      {inner}
    </button>
  );
}
