export type ParsedTelegramLink =
  | { kind: "username"; username: string; messageID?: string }
  | { kind: "private_channel"; sessionID: string; messageID: string };

const TELEGRAM_HOSTS = new Set(["t.me", "www.t.me", "telegram.me", "www.telegram.me"]);

const RESERVED_TME_SEGMENTS = new Set([
  "addstickers",
  "addemoji",
  "addtheme",
  "addlist",
  "proxy",
  "socks",
  "share",
  "iv",
  "joinchat",
  "s",
  "c",
  "bg",
  "setlanguage",
  "login",
  "giftcode",
  "boost",
]);

const VALID_USERNAME_RE = /^[a-zA-Z][a-zA-Z0-9_]{3,63}$/;
const NUMERIC_ID_RE = /^\d+$/;
const TDLIB_CHANNEL_OFFSET = -1000000000000n;

function formatPrivateChannelSessionID(rawChannelID: string): string | null {
  if (!NUMERIC_ID_RE.test(rawChannelID)) return null;
  try {
    const chid = BigInt(rawChannelID);
    if (chid <= 0n) return null;
    return (TDLIB_CHANNEL_OFFSET - chid).toString();
  } catch {
    return null;
  }
}

function isValidPublicUsername(segment: string): boolean {
  if (!segment || segment.startsWith("+")) return false;
  if (RESERVED_TME_SEGMENTS.has(segment.toLowerCase())) return false;
  return VALID_USERNAME_RE.test(segment);
}

/**
 * Parses in-app Telegram URLs (`t.me` / `telegram.me`) into structured navigation targets.
 * Returns `null` for external links, invite links, sticker packs, boosts, mini-apps, or reserved paths.
 */
export function parseTelegramLink(rawUrl: string): ParsedTelegramLink | null {
  const trimmed = rawUrl.trim();
  if (!trimmed) return null;

  const normalized = /^(?:t\.me|telegram\.me)\//i.test(trimmed) ? `https://${trimmed}` : trimmed;
  let parsed: URL;
  try {
    parsed = new URL(normalized);
  } catch {
    return null;
  }

  if (parsed.protocol !== "https:" && parsed.protocol !== "http:") return null;
  if (!TELEGRAM_HOSTS.has(parsed.hostname.toLowerCase())) return null;
  if (
    parsed.searchParams.has("startapp") ||
    parsed.searchParams.has("attach") ||
    parsed.searchParams.has("boost")
  ) {
    return null;
  }

  const segments = parsed.pathname.split("/").filter(Boolean);
  if (segments.length === 0) return null;

  const first = segments[0];
  const firstLower = first.toLowerCase();

  // Private supergroup / channel link: https://t.me/c/<channelID>/<msgID> (or /c/<channelID>/<topicID>/<msgID>)
  if (firstLower === "c") {
    if (
      segments.length === 3 &&
      NUMERIC_ID_RE.test(segments[1]) &&
      NUMERIC_ID_RE.test(segments[2])
    ) {
      const sessionID = formatPrivateChannelSessionID(segments[1]);
      if (!sessionID) return null;
      return {
        kind: "private_channel",
        sessionID,
        messageID: segments[2],
      };
    }
    if (
      segments.length === 4 &&
      NUMERIC_ID_RE.test(segments[1]) &&
      NUMERIC_ID_RE.test(segments[2]) &&
      NUMERIC_ID_RE.test(segments[3])
    ) {
      const sessionID = formatPrivateChannelSessionID(segments[1]);
      if (!sessionID) return null;
      return {
        kind: "private_channel",
        sessionID,
        messageID: segments[3],
      };
    }
    return null;
  }

  // Web preview link: https://t.me/s/<username> or https://t.me/s/<username>/<msgID>
  if (firstLower === "s") {
    if (segments.length < 2) return null;
    const uname = segments[1];
    if (!isValidPublicUsername(uname)) return null;
    if (segments.length === 2) {
      return { kind: "username", username: `@${uname}` };
    }
    if (segments.length === 3 && NUMERIC_ID_RE.test(segments[2])) {
      return { kind: "username", username: `@${uname}`, messageID: segments[2] };
    }
    return null;
  }

  // Direct public username link: https://t.me/<username>[/<msgID>] (or forum /<username>/<topicID>/<msgID>)
  if (!isValidPublicUsername(first)) return null;
  if (segments.length === 1) {
    return { kind: "username", username: `@${first}` };
  }
  if (segments.length === 2 && NUMERIC_ID_RE.test(segments[1])) {
    return { kind: "username", username: `@${first}`, messageID: segments[1] };
  }
  if (
    segments.length === 3 &&
    NUMERIC_ID_RE.test(segments[1]) &&
    NUMERIC_ID_RE.test(segments[2])
  ) {
    return { kind: "username", username: `@${first}`, messageID: segments[2] };
  }

  return null;
}
