import { useState, type ReactNode } from "react";
import { resolveMediaUrl } from "@/bridge/files";
import { useHostContext } from "@/bridge/host-context";
import { getCopy } from "@/locales/i18n";
import type { MessageEntity } from "@/types/telegram";

interface TextSegment {
  start: number;
  end: number;
  text: string;
  entities: MessageEntity[];
}

function isLowSurrogate(codeUnit: number): boolean {
  return codeUnit >= 0xdc00 && codeUnit <= 0xdfff;
}

function isHighSurrogate(codeUnit: number): boolean {
  return codeUnit >= 0xd800 && codeUnit <= 0xdbff;
}

/** Returns true when cutting `text` at UTF-16 index `pos` would split a surrogate pair. */
function splitsSurrogatePair(text: string, pos: number): boolean {
  if (pos <= 0 || pos >= text.length) return false;
  return isHighSurrogate(text.charCodeAt(pos - 1)) && isLowSurrogate(text.charCodeAt(pos));
}

/**
 * Slices text strictly by UTF-16 code unit offsets (native JS string indices match Telegram UTF-16 offsets).
 * Malformed entities that cut through a UTF-16 surrogate pair are safely dropped while keeping original text.
 */
export function buildUtf16Segments(text: string, entities?: readonly MessageEntity[]): TextSegment[] {
  if (!text) return [];
  if (!entities || entities.length === 0) {
    return [{ start: 0, end: text.length, text, entities: [] }];
  }

  const valid = entities
    .filter((e) => {
      if (!Number.isFinite(e.offset) || !Number.isFinite(e.length) || e.length <= 0 || e.offset < 0 || e.offset >= text.length) {
        return false;
      }
      const end = Math.min(text.length, e.offset + e.length);
      return !splitsSurrogatePair(text, e.offset) && !splitsSurrogatePair(text, end);
    })
    .map((e) => ({
      ...e,
      end: Math.min(text.length, e.offset + e.length),
    }));

  if (valid.length === 0) {
    return [{ start: 0, end: text.length, text, entities: [] }];
  }

  const boundarySet = new Set<number>([0, text.length]);
  for (const e of valid) {
    boundarySet.add(e.offset);
    boundarySet.add(e.end);
  }
  const boundaries = Array.from(boundarySet).sort((a, b) => a - b);

  const segments: TextSegment[] = [];
  for (let i = 0; i < boundaries.length - 1; i += 1) {
    const start = boundaries[i];
    const end = boundaries[i + 1];
    if (start >= end) continue;
    const active = valid.filter((e) => e.offset <= start && e.end >= end);
    segments.push({
      start,
      end,
      text: text.slice(start, end),
      entities: active,
    });
  }
  return segments;
}

function getEntityText(fullText: string, entity: MessageEntity): string {
  return fullText.slice(entity.offset, Math.min(fullText.length, entity.offset + entity.length)).trim();
}

function SpoilerChip({ text, revealLabel, hideLabel }: { text: string; revealLabel: string; hideLabel: string }) {
  const [revealed, setRevealed] = useState(false);
  return (
    <button
      type="button"
      onClick={() => setRevealed((v) => !v)}
      aria-pressed={revealed}
      aria-label={revealed ? hideLabel : revealLabel}
      title={revealed ? hideLabel : revealLabel}
      className={
        revealed
          ? "inline rounded bg-muted px-[3px] text-foreground"
          : "tg-spoiler-veil inline select-none rounded px-[3px] text-transparent transition-opacity hover:opacity-90"
      }
    >
      {text}
    </button>
  );
}

function CodeBlock({ code, language }: { code: string; language?: string }) {
  const { locale, copyText, toast } = useHostContext();
  const copy = getCopy(locale);
  return (
    <div className="my-1.5 overflow-hidden rounded-card border border-border bg-card">
      <div className="tg-surface flex items-center justify-between border-b border-border-subtle px-3 py-1 text-xs text-muted-foreground">
        <span className="font-mono">{language || "code"}</span>
        <button
          type="button"
          aria-label={copy.copyCode}
          onClick={() => {
            void copyText(code).then(() => toast.success(copy.copiedToast));
          }}
          className="inline-flex items-center gap-1 rounded-control px-1.5 py-0.5 text-xs text-muted-foreground hover:bg-hover hover:text-foreground"
        >
          <mk-icon name="copy" size={12} />
          <span>{copy.copyCode}</span>
        </button>
      </div>
      <pre className="m-0 overflow-x-auto px-3 py-2.5 font-mono text-xs leading-relaxed text-foreground">
        <code>{code}</code>
      </pre>
    </div>
  );
}

export function RichText({
  text,
  entities,
  className,
  highlightQuote,
  interactive = true,
  onOpenMention,
  onOpenMentionUser,
  onOpenTelegramLink,
  onClickBotCommand,
}: {
  text: string;
  entities?: readonly MessageEntity[];
  className?: string;
  highlightQuote?: { text: string; offset?: number };
  interactive?: boolean;
  onOpenMention?: (username: string) => void;
  onOpenMentionUser?: (userID: string, label: string, anchorRect: DOMRect) => void;
  onOpenTelegramLink?: (url: string) => boolean;
  onClickBotCommand?: (command: string) => void;
}) {
  const { locale, openExternal } = useHostContext();
  const copy = getCopy(locale);

  let effectiveEntities = entities;
  if (highlightQuote?.text) {
    const needle = highlightQuote.text;
    let qStart = -1;
    if (
      typeof highlightQuote.offset === "number" &&
      highlightQuote.offset >= 0 &&
      text.slice(highlightQuote.offset, highlightQuote.offset + needle.length) === needle
    ) {
      qStart = highlightQuote.offset;
    } else {
      qStart = text.indexOf(needle);
    }
    if (qStart >= 0) {
      effectiveEntities = [
        ...(entities ?? []),
        { type: "__quote_highlight", offset: qStart, length: needle.length },
      ];
    }
  }

  const segments = buildUtf16Segments(text, effectiveEntities);

  if (segments.length === 0) return null;

  return (
    <div className={className ?? "wrap-anywhere whitespace-pre-wrap text-sm leading-[1.6] text-foreground"}>
      {segments.map((seg) => {
        const key = `${seg.start}-${seg.end}`;
        const preEntity = seg.entities.find((e) => e.type === "pre");
        if (preEntity) {
          return <CodeBlock key={key} code={seg.text} language={preEntity.language} />;
        }

        const blockquoteEntity = seg.entities.find((e) => e.type === "blockquote");
        if (blockquoteEntity) {
          return (
            <blockquote
              key={key}
              className="my-1 border-l-2 border-input pl-3 text-sm text-muted-foreground"
            >
              {seg.text}
            </blockquote>
          );
        }

        const spoilerEntity = seg.entities.find((e) => e.type === "spoiler");
        if (spoilerEntity) {
          if (!interactive) {
            return (
              <span
                key={key}
                className="tg-spoiler-veil inline-flex items-center rounded px-1 py-0.5 text-xs text-transparent"
              >
                {seg.text}
              </span>
            );
          }
          return (
            <SpoilerChip
              key={key}
              text={seg.text}
              revealLabel={copy.spoilerReveal}
              hideLabel={copy.spoilerHide}
            />
          );
        }

        const customEmoji = seg.entities.find((e) => e.type === "custom_emoji" && e.customEmojiRef);
        if (customEmoji) {
          const src = resolveMediaUrl(customEmoji.customEmojiRef);
          if (src) {
            return (
              <img
                key={key}
                src={src}
                alt={seg.text}
                className="inline-block size-5 align-text-bottom"
                loading="lazy"
              />
            );
          }
        }

        let node: ReactNode = seg.text;
        for (const entity of seg.entities) {
          switch (entity.type) {
            case "bold":
              node = <strong className="font-semibold">{node}</strong>;
              break;
            case "italic":
              node = <em className="italic">{node}</em>;
              break;
            case "underline":
              node = <u className="underline underline-offset-2">{node}</u>;
              break;
            case "strikethrough":
              node = <s className="line-through text-muted-foreground">{node}</s>;
              break;
            case "code":
              node = <code className="rounded bg-muted px-1 py-0.5 font-mono text-xs">{node}</code>;
              break;
            case "mention": {
              const fullMention = getEntityText(text, entity);
              if (interactive) {
                if (entity.userID && onOpenMentionUser) {
                  node = (
                    <button
                      type="button"
                      data-testid="rich-text-mention-user"
                      onClick={(ev) =>
                        onOpenMentionUser(
                          entity.userID!,
                          fullMention || seg.text,
                          ev.currentTarget.getBoundingClientRect(),
                        )
                      }
                      className="tg-brand-text inline cursor-pointer border-0 bg-transparent p-0 font-medium hover:underline"
                    >
                      {node}
                    </button>
                  );
                } else if (fullMention.startsWith("@") && onOpenMention) {
                  node = (
                    <button
                      type="button"
                      data-testid="rich-text-mention"
                      onClick={() => onOpenMention(fullMention)}
                      className="tg-brand-text inline cursor-pointer border-0 bg-transparent p-0 font-medium hover:underline"
                    >
                      {node}
                    </button>
                  );
                } else {
                  node = <span className="tg-ink-text font-medium">{node}</span>;
                }
              } else {
                node = <span className="tg-ink-text font-medium">{node}</span>;
              }
              break;
            }
            case "bot_command": {
              const fullCommand = getEntityText(text, entity);
              if (interactive && onClickBotCommand && fullCommand) {
                node = (
                  <button
                    type="button"
                    data-testid="rich-text-bot-command"
                    onClick={() => onClickBotCommand(fullCommand)}
                    className="tg-brand-text inline cursor-pointer border-0 bg-transparent p-0 font-medium hover:underline"
                  >
                    {node}
                  </button>
                );
              } else {
                node = <span className="tg-ink-text font-medium">{node}</span>;
              }
              break;
            }
            case "text_link":
            case "url": {
              const fullEntityText = getEntityText(text, entity);
              const rawHref =
                entity.url ||
                (entity.type === "url"
                  ? /^https?:\/\//i.test(fullEntityText)
                    ? fullEntityText
                    : /^(?:t\.me|telegram\.me)\//i.test(fullEntityText)
                      ? `https://${fullEntityText}`
                      : ""
                  : "");
              const href = rawHref && /^https?:\/\//i.test(rawHref) ? rawHref : "";
              if (href) {
                if (!interactive) {
                  node = <span className="tg-brand-text">{node}</span>;
                } else {
                  node = (
                    <a
                      href={href}
                      onClick={(ev) => {
                        ev.preventDefault();
                        if (onOpenTelegramLink?.(href)) {
                          return;
                        }
                        void openExternal(href);
                      }}
                      className="tg-brand-text underline-offset-2 hover:underline"
                    >
                      {node}
                    </a>
                  );
                }
              }
              break;
            }
            case "__quote_highlight":
              node = (
                <mark data-testid="quote-substring-highlight" className="tg-quote-mark">
                  {node}
                </mark>
              );
              break;
            default:
              break;
          }
        }
        return <span key={key}>{node}</span>;
      })}
    </div>
  );
}
