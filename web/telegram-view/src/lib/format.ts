import type { TelegramCopy } from "@/locales/i18n";
import {
  getMessageTelegram,
  getSessionUsernames,
  type Message,
  type MessageEntity,
  type MessagePoll,
  type ReplyRef,
  type SendQuoteOption,
  type Session,
  type TelegramMediaPreview,
  type UserPresence,
} from "@/types/telegram";

export function formatCompactNumber(value: number): string {
  if (value >= 1_000_000) return `${(value / 1_000_000).toFixed(1).replace(/\.0$/, "")}M`;
  if (value >= 10_000) return `${(value / 1_000).toFixed(1).replace(/\.0$/, "")}k`;
  return value.toLocaleString("en-US");
}

export function formatUnreadCount(value: number, mode: "badge" | "folder" = "badge"): string {
  if (value <= 0) return "";
  if (mode === "folder") {
    if (value >= 1_000_000) return `${Math.floor(value / 1_000_000)}M`;
    if (value >= 10_000) return `${Math.floor(value / 1_000)}k`;
    if (value > 999) return "999+";
    return String(value);
  }
  if (value >= 1_000_000) return `${(value / 1_000_000).toFixed(1).replace(/\.0$/, "")}M`;
  if (value >= 10_000) return `${(value / 1_000).toFixed(1).replace(/\.0$/, "")}k`;
  if (value > 999) return `${(value / 1_000).toFixed(1).replace(/\.0$/, "")}k`;
  return String(value);
}

export function formatMediaMonthHeader(iso?: string, locale: "zh-Hans" | "en" = "zh-Hans"): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  if (locale === "zh-Hans") {
    return `${d.getFullYear()} 年 ${d.getMonth() + 1} 月`;
  }
  try {
    return new Intl.DateTimeFormat("en-US", { year: "numeric", month: "long" }).format(d);
  } catch {
    return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}`;
  }
}

export function getLocalMonthKey(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}`;
}

export function formatBytes(bytes?: number): string {
  if (!bytes || bytes <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB"];
  let idx = 0;
  let val = bytes;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx += 1;
  }
  return `${val >= 10 || idx === 0 ? Math.round(val) : val.toFixed(1)} ${units[idx]}`;
}

export function formatDurationMs(durationMs?: number): string {
  const totalSec = Math.max(0, Math.round((durationMs ?? 0) / 1000));
  const m = Math.floor(totalSec / 60);
  const s = totalSec % 60;
  return `${m}:${String(s).padStart(2, "0")}`;
}

export function formatShortTime(iso?: string, locale: "zh-Hans" | "en" = "zh-Hans"): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  try {
    return new Intl.DateTimeFormat(locale === "zh-Hans" ? "zh-CN" : "en-US", {
      hour: "2-digit",
      minute: "2-digit",
      hour12: false,
    }).format(d);
  } catch {
    return iso.slice(11, 16);
  }
}

export function formatDateTime(iso?: string, locale: "zh-Hans" | "en" = "zh-Hans"): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  try {
    return new Intl.DateTimeFormat(locale === "zh-Hans" ? "zh-CN" : "en-US", {
      month: "short",
      day: "numeric",
      hour: "2-digit",
      minute: "2-digit",
      hour12: false,
    }).format(d);
  } catch {
    return iso;
  }
}

export function getLocalDateKey(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
}

export function formatDateDivider(
  iso: string,
  locale: "zh-Hans" | "en" = "zh-Hans",
  now: Date = new Date(),
): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;

  const sameLocalDay = (a: Date, b: Date) =>
    a.getFullYear() === b.getFullYear() &&
    a.getMonth() === b.getMonth() &&
    a.getDate() === b.getDate();

  if (sameLocalDay(d, now)) {
    return locale === "zh-Hans" ? "今天" : "Today";
  }
  const yesterday = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1);
  if (sameLocalDay(d, yesterday)) {
    return locale === "zh-Hans" ? "昨天" : "Yesterday";
  }

  const sameYear = d.getFullYear() === now.getFullYear();
  if (locale === "zh-Hans") {
    return sameYear
      ? `${d.getMonth() + 1}月${d.getDate()}日`
      : `${d.getFullYear()}年${d.getMonth() + 1}月${d.getDate()}日`;
  }
  try {
    return new Intl.DateTimeFormat("en-US", {
      ...(sameYear ? {} : { year: "numeric" }),
      month: "short",
      day: "numeric",
    }).format(d);
  } catch {
    return iso.slice(0, 10);
  }
}

export function isRedundantPollContent(content?: string, poll?: MessagePoll): boolean {
  if (!poll || !content) return false;
  const trimmed = content.trim();
  if (!trimmed) return false;
  const question = poll.question.trim();
  if (!question) return false;
  return trimmed === question || trimmed === `[Poll] ${question}` || trimmed === `[投票] ${question}`;
}

export function formatCountdown(untilIso?: string, nowMs = Date.now()): { remainingSeconds: number; text: string } {
  if (!untilIso) return { remainingSeconds: 0, text: "00:00" };
  const target = Date.parse(untilIso);
  if (Number.isNaN(target)) return { remainingSeconds: 0, text: "00:00" };
  const sec = Math.max(0, Math.ceil((target - nowMs) / 1000));
  const h = Math.floor(sec / 3600);
  const m = Math.floor((sec % 3600) / 60);
  const s = sec % 60;
  const text =
    h > 0
      ? `${String(h).padStart(2, "0")}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`
      : `${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`;
  return { remainingSeconds: sec, text };
}

const NUMERIC_ID_RE = /^-?\d+$/;

export function formatHandle(username?: string): string {
  if (!username) return "";
  const clean = username.trim().replace(/^@+/, "");
  return clean ? `@${clean}` : "";
}

export function formatPeerLabel(name?: string, username?: string, fallbackID?: string): {
  title: string;
  handle: string;
} {
  const cleanHandle = formatHandle(username);
  const trimmedName = name?.trim() ?? "";
  const isRawNumeric = Boolean(trimmedName && NUMERIC_ID_RE.test(trimmedName));
  if (trimmedName && (!isRawNumeric || !cleanHandle)) {
    const title = trimmedName;
    const handle = cleanHandle && title.toLowerCase() !== cleanHandle.toLowerCase() ? cleanHandle : "";
    return { title, handle };
  }
  if (cleanHandle) {
    return { title: cleanHandle, handle: "" };
  }
  return { title: fallbackID?.trim() || "Unknown", handle: "" };
}

export function sessionDisplayName(session: Session): string {
  const usernames = getSessionUsernames(session);
  const primaryHandle = usernames[0] ? `@${usernames[0]}` : "";
  const trimmed = session.name?.trim() ?? "";
  if (trimmed && (!NUMERIC_ID_RE.test(trimmed) || !primaryHandle)) return trimmed;
  if (primaryHandle) return primaryHandle;
  return session.id;
}

export function resolveMessageReply(message?: Message): ReplyRef | undefined {
  if (!message) return undefined;
  const tg = getMessageTelegram(message);
  if (tg?.reply) return tg.reply;
  const legacyQuote = message.payload?.quote;
  if (legacyQuote) {
    return {
      messageID: message.replyTo || legacyQuote.messageID,
      senderID: legacyQuote.senderID,
      senderName: legacyQuote.senderName,
      snippet: legacyQuote.content,
    };
  }
  if (message.replyTo) {
    return {
      messageID: message.replyTo,
    };
  }
  return undefined;
}

/**
 * Extracts and clamps a partial quote selection (1..1024 Unicode code points, offset >= 0)
 * along with any overlapping UTF-16 message entities shifted relative to the excerpt start.
 */
export function buildSelectionQuoteOption(
  fullText: string,
  selectedText: string,
  preferredOffset: number,
  entities?: readonly MessageEntity[],
): SendQuoteOption | undefined {
  const trimmed = selectedText.trim();
  if (!trimmed) return undefined;
  const runes = Array.from(trimmed);
  const clampedText = runes.length > 1024 ? runes.slice(0, 1024).join("") : trimmed;

  let offset = 0;
  if (
    Number.isFinite(preferredOffset) &&
    preferredOffset >= 0 &&
    fullText.slice(preferredOffset, preferredOffset + clampedText.length) === clampedText
  ) {
    offset = preferredOffset;
  } else {
    const found = fullText.indexOf(clampedText);
    offset = found >= 0 ? found : 0;
  }

  const end = offset + clampedText.length;
  const shiftedEntities: MessageEntity[] = [];
  if (entities && entities.length > 0) {
    for (const entity of entities) {
      const eStart = entity.offset;
      const eEnd = entity.offset + entity.length;
      const clipStart = Math.max(eStart, offset);
      const clipEnd = Math.min(eEnd, end);
      if (clipEnd > clipStart) {
        shiftedEntities.push({
          ...entity,
          offset: clipStart - offset,
          length: clipEnd - clipStart,
        });
      }
    }
  }

  return {
    text: clampedText,
    offset,
    ...(shiftedEntities.length > 0 ? { entities: shiftedEntities } : {}),
  };
}

export interface MessageGroup {
  key: string;
  primary: Message;
  items: Message[];
  groupedId?: string;
  albumMedia: Array<{
    messageID: string;
    media: MkMediaItem;
    hasSpoiler: boolean;
    preview?: TelegramMediaPreview;
  }>;
}

export function parseNumericMessageID(id?: string): number {
  return id && /^\d+$/.test(id) ? Number(id) : 0;
}

export function getMessageGroupMaxID(group: MessageGroup): string {
  let maxNum = parseNumericMessageID(group.primary.id);
  let maxID = group.primary.id;
  for (const item of group.items) {
    const n = parseNumericMessageID(item.id);
    if (n > maxNum) {
      maxNum = n;
      maxID = item.id;
    }
  }
  return maxID;
}

/**
 * Merges consecutive messages that share the same non-empty payload.telegram.groupedId into one album group.
 */
export function groupMessagesWithAlbums(messages: readonly Message[]): MessageGroup[] {
  const groups: MessageGroup[] = [];
  for (const msg of messages) {
    const tg = getMessageTelegram(msg);
    const gid = tg?.groupedId?.trim() || "";
    const prev = groups[groups.length - 1];
    if (gid && prev && prev.groupedId === gid) {
      prev.items.push(msg);
      if (msg.media && msg.media.length > 0) {
        const previews = tg?.mediaPreviews;
        msg.media.forEach((m, idx) => {
          prev.albumMedia.push({
            messageID: msg.id,
            media: m,
            hasSpoiler: Boolean(tg?.hasMediaSpoiler),
            preview: previews?.[idx],
          });
        });
      }
      if (!prev.primary.content && msg.content) {
        prev.primary = {
          ...prev.primary,
          content: msg.content,
          payload: {
            ...prev.primary.payload,
            telegram: {
              ...getMessageTelegram(prev.primary),
              entities: tg?.entities ?? getMessageTelegram(prev.primary)?.entities,
            },
          },
        };
      }
      continue;
    }

    const albumMedia: MessageGroup["albumMedia"] = [];
    if (msg.media && msg.media.length > 0) {
      const previews = tg?.mediaPreviews;
      msg.media.forEach((m, idx) => {
        albumMedia.push({
          messageID: msg.id,
          media: m,
          hasSpoiler: Boolean(tg?.hasMediaSpoiler),
          preview: previews?.[idx],
        });
      });
    }
    groups.push({
      key: gid ? `album:${gid}:${msg.id}` : `msg:${msg.id}`,
      primary: msg,
      items: [msg],
      ...(gid ? { groupedId: gid } : {}),
      albumMedia,
    });
  }
  return groups;
}

export function isPresenceOnline(presence?: UserPresence): boolean {
  return presence?.kind === "online";
}

export function formatPresenceText(
  presence: UserPresence | undefined,
  locale: "zh-Hans" | "en",
  isBot?: boolean,
): string {
  if (isBot || presence?.kind === "bot") {
    return locale === "zh-Hans" ? "机器人" : "Bot";
  }
  if (!presence) return "";
  switch (presence.kind) {
    case "online":
      return locale === "zh-Hans" ? "在线" : "Online";
    case "recently":
      return locale === "zh-Hans" ? "近期在线" : "Last seen recently";
    case "last_week":
      return locale === "zh-Hans" ? "一周内在线" : "Last seen within a week";
    case "last_month":
      return locale === "zh-Hans" ? "一月内在线" : "Last seen within a month";
    case "offline":
      if (presence.lastSeenAt) {
        const formatted = formatDateTime(presence.lastSeenAt, locale);
        return locale === "zh-Hans" ? `最后在线于 ${formatted}` : `Last seen ${formatted}`;
      }
      return locale === "zh-Hans" ? "离线" : "Offline";
    case "hidden":
      return locale === "zh-Hans" ? "很久未上线" : "Last seen a long time ago";
    default:
      return "";
  }
}

export function formatMediaTypeLabel(mediaType: string | undefined, copy: TelegramCopy): string {
  const normalized = typeof mediaType === "string" ? mediaType.toLowerCase() : "";
  switch (normalized) {
    case "photo":
    case "image":
      return copy.replyMediaPhoto;
    case "video":
      return copy.replyMediaVideo;
    case "video_note":
    case "video note":
      return copy.replyMediaVideoNote;
    case "voice":
    case "audio":
      return copy.replyMediaVoice;
    case "file":
    case "document":
      return copy.replyMediaFile;
    case "poll":
      return copy.replyMediaPoll;
    case "gif":
    case "animation":
      return copy.replyMediaGif;
    case "sticker":
      return copy.replyMediaSticker;
    default:
      return "";
  }
}

const LEGACY_MEDIA_PLACEHOLDER_MAP = new Map<string, string>([
  ["[image]", "image"],
  ["[photo]", "photo"],
  ["[video]", "video"],
  ["[video_note]", "video_note"],
  ["[video note]", "video_note"],
  ["[voice]", "voice"],
  ["[audio]", "voice"],
  ["[file]", "file"],
  ["[document]", "file"],
  ["[gif]", "gif"],
  ["[animation]", "gif"],
  ["[sticker]", "sticker"],
  ["[poll]", "poll"],
]);

const LEADING_LEGACY_MEDIA_RE =
  /^\[(image|photo|video|video_note|video note|voice|audio|file|document|gif|animation|sticker|poll)\](?:\s+|$)/i;

/**
 * Formats and deduplicates media placeholder tags in ReplyBlock and PinnedBar snippets so
 * legacy English tokens like "[image]" are localized and never duplicated as "[图片] [image]".
 */
export function formatMediaPreviewSnippet(
  rawSnippet: string | undefined,
  mediaType: string | undefined,
  copy: TelegramCopy,
  options?: { prefixMediaType?: boolean },
): string {
  const mediaLabel = formatMediaTypeLabel(mediaType, copy);
  let text = (rawSnippet ?? "").trim();

  // Strip repeated leading localized media label or legacy English placeholder tokens.
  let detectedLegacyKind: string | undefined;
  let guard = 0;
  while (text && guard < 4) {
    guard += 1;
    const lower = text.toLowerCase();
    const mappedLegacyKind = LEGACY_MEDIA_PLACEHOLDER_MAP.get(lower);
    if (mappedLegacyKind) {
      detectedLegacyKind = detectedLegacyKind ?? mappedLegacyKind;
      text = "";
      break;
    }
    if (mediaLabel && text === mediaLabel) {
      text = "";
      break;
    }
    if (mediaLabel && text.startsWith(`${mediaLabel} `)) {
      text = text.slice(mediaLabel.length).trim();
      continue;
    }
    const legacyMatch = text.match(LEADING_LEGACY_MEDIA_RE);
    if (legacyMatch) {
      detectedLegacyKind = detectedLegacyKind ?? legacyMatch[1].toLowerCase();
      text = text.slice(legacyMatch[0].length).trim();
      continue;
    }
    break;
  }

  const effectiveLabel = mediaLabel || formatMediaTypeLabel(detectedLegacyKind, copy);
  if (!text) {
    return effectiveLabel || (mediaType ? `[${mediaType}]` : "");
  }
  if (options?.prefixMediaType && effectiveLabel) {
    return `${effectiveLabel} ${text}`;
  }
  if (detectedLegacyKind && effectiveLabel) {
    return `${effectiveLabel} ${text}`;
  }
  return text;
}

export function areMessageGroupsEqual(a: MessageGroup, b: MessageGroup): boolean {
  if (a === b) return true;
  if (
    a.key !== b.key ||
    a.primary !== b.primary ||
    a.groupedId !== b.groupedId ||
    a.items.length !== b.items.length
  ) {
    return false;
  }
  for (let i = 0; i < a.items.length; i += 1) {
    if (a.items[i] !== b.items[i]) return false;
  }
  return true;
}

export function formatReplyPreviewSnippet(
  reply: ReplyRef,
  copy: TelegramCopy,
): { text: string; title?: string } {
  if (reply.isQuote) {
    return {
      text: reply.snippet?.trim() || formatMediaPreviewSnippet("", reply.mediaType, copy),
    };
  }
  const trimmedFileName = reply.fileName?.trim() || "";
  if (trimmedFileName) {
    const mediaLabel = formatMediaTypeLabel(reply.mediaType, copy) || copy.replyMediaFile;
    let caption = (reply.snippet ?? "").trim();
    // Strip leading media placeholders so caption detection ignores "[file]" / "[文件]"
    let guard = 0;
    while (caption && guard < 4) {
      guard += 1;
      if (LEGACY_MEDIA_PLACEHOLDER_MAP.has(caption.toLowerCase())) {
        caption = "";
        break;
      }
      if (mediaLabel && caption === mediaLabel) {
        caption = "";
        break;
      }
      if (mediaLabel && caption.startsWith(`${mediaLabel} `)) {
        caption = caption.slice(mediaLabel.length).trim();
        continue;
      }
      const legacyMatch = caption.match(LEADING_LEGACY_MEDIA_RE);
      if (legacyMatch) {
        caption = caption.slice(legacyMatch[0].length).trim();
        continue;
      }
      break;
    }
    if (!caption || caption === trimmedFileName) {
      return {
        text: `${mediaLabel} ${trimmedFileName}`,
        title: trimmedFileName,
      };
    }
    return {
      text: `${trimmedFileName} · ${caption}`,
      title: trimmedFileName,
    };
  }
  return {
    text: formatMediaPreviewSnippet(reply.snippet, reply.mediaType, copy),
  };
}

/**
 * Maps Telegram Forum topic iconColor or stable topic seed to a soft token-based indicator style.
 * Keeps strictly within Morning's 33 frozen semantic tokens + Telegram brand accent.
 */
export function topicToneStyle(iconColor?: number, seed?: string): { backgroundColor: string; color: string } {
  const palette = [
    {
      backgroundColor: "color-mix(in srgb, var(--tg-brand) 15%, var(--color-background))",
      color: "var(--tg-ink)",
    },
    {
      backgroundColor: "color-mix(in srgb, var(--color-success) 15%, var(--color-background))",
      color: "var(--color-success)",
    },
    {
      backgroundColor: "color-mix(in srgb, var(--color-warning) 16%, var(--color-background))",
      color: "var(--color-warning)",
    },
    {
      backgroundColor: "color-mix(in srgb, var(--color-destructive) 14%, var(--color-background))",
      color: "var(--color-destructive)",
    },
  ];
  let hash = typeof iconColor === "number" && iconColor !== 0 ? Math.abs(iconColor) : 0;
  if (hash === 0 && seed) {
    for (const ch of seed) {
      hash = (hash * 31 + ch.charCodeAt(0)) >>> 0;
    }
  }
  const idx = Math.abs(hash) % palette.length;
  return palette[idx];
}
