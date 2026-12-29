import { useInfiniteQuery } from "@tanstack/react-query";
import { useEffect, useMemo, useState } from "react";
import { fetchSharedMedia } from "@/bridge/api";
import { resolveMediaUrl, saveFile } from "@/bridge/files";
import { useHostContext } from "@/bridge/host-context";
import {
  formatBytes,
  formatDateTime,
  formatDurationMs,
  formatMediaMonthHeader,
  formatPeerLabel,
  getLocalMonthKey,
} from "@/lib/format";
import { expandStrippedThumbToDataUrl } from "@/lib/strippedThumb";
import { getCopy } from "@/locales/i18n";
import {
  getMessageTelegram,
  type Message,
  type SharedCountBucket,
  type SharedMediaKind,
  type SharedMediaScope,
  type TelegramMediaPreview,
} from "@/types/telegram";
import { LocateIcon } from "./Icons";
import { VoiceTranscribeControls } from "./MessageWidgets";

const URL_EXTRACT_RE = /https?:\/\/[^\s<>()]+/i;
const SAFE_HTTP_URL_RE = /^https?:\/\//i;

function extractFileMeta(msg: Message): {
  name: string;
  ext: string;
  sizeText: string;
  url?: string;
} {
  const fileMedia = msg.media?.find((m) => m.type === "file") ?? msg.media?.[0];
  const rawName = fileMedia?.name?.trim() || msg.content?.trim() || `file-${msg.id}`;
  const dotIdx = rawName.lastIndexOf(".");
  const ext =
    dotIdx > 0 && dotIdx < rawName.length - 1
      ? rawName.slice(dotIdx + 1, dotIdx + 6).toUpperCase()
      : "FILE";
  return {
    name: rawName,
    ext,
    sizeText: fileMedia?.size ? formatBytes(fileMedia.size) : "—",
    url: fileMedia?.url,
  };
}

function extractLinkMeta(msg: Message): {
  url: string;
  host: string;
  title: string;
  description: string;
} {
  const link = msg.payload?.link;
  const previewUrl =
    typeof link?.url === "string" && SAFE_HTTP_URL_RE.test(link.url.trim()) ? link.url.trim() : "";

  const entities = getMessageTelegram(msg)?.entities ?? [];
  const textLinkEntity = entities.find(
    (e) => e.type === "text_link" && typeof e.url === "string" && SAFE_HTTP_URL_RE.test(e.url.trim()),
  );
  const entityUrl = textLinkEntity?.url?.trim() ?? "";
  let entityAnchor = "";
  if (textLinkEntity && typeof msg.content === "string") {
    const start = Math.max(0, textLinkEntity.offset);
    const end = Math.min(msg.content.length, start + Math.max(0, textLinkEntity.length));
    entityAnchor = msg.content.slice(start, end).trim();
  }

  const matchedRaw = msg.content?.match(URL_EXTRACT_RE)?.[0] ?? "";
  const bareUrl = SAFE_HTTP_URL_RE.test(matchedRaw) ? matchedRaw : "";

  const url = previewUrl || entityUrl || bareUrl;
  let host = "";
  if (url) {
    try {
      host = new URL(url).hostname.replace(/^www\./i, "");
    } catch {
      host = url;
    }
  }
  return {
    url,
    host: host || "—",
    title: link?.title?.trim() || entityAnchor || host || msg.content?.trim() || url || `#${msg.id}`,
    description:
      link?.description?.trim() ||
      (link?.title || entityAnchor ? url : msg.content?.trim() || ""),
  };
}

function isVideoLikeMedia(msg: Message, media: MkMediaItem | undefined, bucket: SharedCountBucket): boolean {
  if (bucket === "gifs") return true;
  const tg = getMessageTelegram(msg);
  if (tg?.isVideoNote || tg?.isAnimation) return true;
  const t = media?.type;
  return t === "video" || t === "animation" || t === "video_note";
}

function extractAudioMeta(msg: Message): {
  title: string;
  artist: string;
  durationText: string;
  isVideoNote: boolean;
  isVoice: boolean;
  url?: string;
} {
  const tg = getMessageTelegram(msg);
  const primary = msg.media?.[0];
  const isVideoNote = Boolean(tg?.isVideoNote || msg.type === "video_note");
  const isVoice = primary?.type === "voice" || msg.type === "voice" || isVideoNote;
  const rawName = primary?.name?.trim() || msg.content?.trim() || "";
  let title = rawName || (isVideoNote ? "Video message" : isVoice ? "Voice message" : `Track #${msg.id}`);
  let artist = "";
  const dashIdx = rawName.indexOf(" - ");
  if (dashIdx > 0 && dashIdx < rawName.length - 3) {
    artist = rawName.slice(0, dashIdx).trim();
    title = rawName.slice(dashIdx + 3).trim();
  }
  return {
    title,
    artist,
    durationText: formatDurationMs(primary?.durationMs),
    isVideoNote,
    isVoice,
    url: primary?.url,
  };
}

function formatSenderLabel(msg: Message): string {
  const tg = getMessageTelegram(msg);
  const { title } = formatPeerLabel(msg.senderName, tg?.senderUsername, msg.senderID || "—");
  return title;
}

function SharedVisualGridTile({
  msg,
  media,
  preview,
  videoLike,
  isGifBucket,
  fromBackup,
  onClick,
}: {
  msg: Message;
  media?: MkMediaItem;
  preview?: TelegramMediaPreview;
  videoLike: boolean;
  isGifBucket: boolean;
  fromBackup: boolean;
  onClick: () => void;
}) {
  const strippedDataUrl = useMemo(
    () => expandStrippedThumbToDataUrl(preview?.stripped),
    [preview?.stripped],
  );
  const posterSrc = media?.thumbnail ? resolveMediaUrl(media.thumbnail) : undefined;
  const fullImageSrc = !videoLike && media?.url ? resolveMediaUrl(media.url) : undefined;
  const thumbImageSrc =
    !videoLike && !fromBackup && preview?.thumb ? resolveMediaUrl(preview.thumb) : undefined;
  const [thumbFailed, setThumbFailed] = useState(false);
  const [posterFailed, setPosterFailed] = useState(false);

  useEffect(() => {
    setThumbFailed(false);
    setPosterFailed(false);
  }, [media?.url, media?.thumbnail, preview?.thumb, fromBackup]);

  const effectiveImgSrc = videoLike
    ? !posterFailed
      ? posterSrc
      : undefined
    : !thumbFailed && thumbImageSrc
      ? thumbImageSrc
      : fullImageSrc;

  return (
    <button
      type="button"
      data-testid={`shared-media-preview-${msg.id}`}
      aria-label={media?.name || msg.content || `${isGifBucket ? "GIF" : "Media"} #${msg.id}`}
      onClick={onClick}
      className="relative block size-full border-0 bg-transparent p-0"
    >
      {strippedDataUrl && (
        <img
          src={strippedDataUrl}
          alt=""
          aria-hidden="true"
          data-testid="media-stripped-backdrop"
          className="pointer-events-none absolute inset-0 size-full scale-110 object-cover blur-md"
        />
      )}
      {effectiveImgSrc ? (
        <>
          <img
            src={effectiveImgSrc}
            alt={media?.name || ""}
            loading="lazy"
            onError={() => {
              if (!videoLike && !thumbFailed && thumbImageSrc && fullImageSrc && thumbImageSrc !== fullImageSrc) {
                setThumbFailed(true);
                return;
              }
              if (videoLike) {
                setPosterFailed(true);
              }
            }}
            className="relative size-full object-cover"
          />
          {videoLike && (
            <span
              aria-hidden="true"
              className="tg-media-overlay-chip pointer-events-none absolute left-1/2 top-1/2 inline-flex size-7 -translate-x-1/2 -translate-y-1/2 items-center justify-center rounded-full"
            >
              <mk-icon name="play" size={13} />
            </span>
          )}
        </>
      ) : videoLike ? (
        <div
          data-testid="shared-video-fallback-card"
          className="tg-video-fallback-surface relative flex size-full flex-col items-center justify-center gap-1 p-2 text-center"
        >
          <span
            aria-hidden="true"
            className="tg-media-overlay-chip pointer-events-none inline-flex size-7 items-center justify-center rounded-full"
          >
            <mk-icon name="play" size={13} />
          </span>
          {media?.name && (
            <span className="max-w-full truncate text-[10px] font-medium text-foreground">
              {media.name}
            </span>
          )}
          {typeof media?.size === "number" && media.size > 0 && (
            <span className="tabular max-w-full truncate text-[10px] text-muted-foreground">
              {formatBytes(media.size)}
            </span>
          )}
        </div>
      ) : (
        <div className="relative flex size-full items-center justify-center text-muted-foreground">
          <mk-icon name="image" size={18} />
        </div>
      )}
    </button>
  );
}

export function SharedMediaPane({
  sessionID,
  subsessionID,
  bucket,
  expanded,
  countsScope,
  isBotAccount = false,
  offline = false,
  fromBackup = false,
  canTranscribe = false,
  liveTranscripts,
  onJumpToMessage,
  onOpenLightbox,
}: {
  sessionID: string;
  subsessionID?: string;
  bucket: SharedCountBucket;
  expanded: boolean;
  countsScope?: SharedMediaScope;
  isBotAccount?: boolean;
  offline?: boolean;
  fromBackup?: boolean;
  canTranscribe?: boolean;
  liveTranscripts?: Readonly<Record<string, string>>;
  onJumpToMessage?: (messageID: string) => void;
  onOpenLightbox?: (items: MkLightboxItem[], startIndex: number) => void;
}) {
  const { channelID, locale, openExternal } = useHostContext();
  const copy = getCopy(locale);

  const [mediaSubFilter, setMediaSubFilter] = useState<"media" | "photos" | "videos">("media");
  const [filterInput, setFilterInput] = useState("");
  const [debouncedQuery, setDebouncedQuery] = useState("");

  useEffect(() => {
    setMediaSubFilter("media");
    setFilterInput("");
    setDebouncedQuery("");
  }, [sessionID, subsessionID, bucket]);

  useEffect(() => {
    const trimmed = filterInput.trim();
    if (!trimmed) {
      setDebouncedQuery("");
      return;
    }
    const timer = setTimeout(() => setDebouncedQuery(trimmed), 150);
    return () => clearTimeout(timer);
  }, [filterInput]);

  const effectiveKind: SharedMediaKind = bucket === "media" ? mediaSubFilter : bucket;
  const supportsQueryFilter = bucket === "files" || bucket === "links";

  const mediaQuery = useInfiniteQuery({
    queryKey: [
      "shared-media",
      channelID,
      sessionID,
      subsessionID ?? "",
      effectiveKind,
      supportsQueryFilter ? debouncedQuery : "",
    ],
    enabled: Boolean(sessionID),
    initialPageParam: undefined as number | undefined,
    retry: false,
    queryFn: ({ pageParam }) =>
      fetchSharedMedia({
        sessionID,
        ...(subsessionID ? { subsessionID } : {}),
        kind: effectiveKind,
        ...(supportsQueryFilter && debouncedQuery ? { query: debouncedQuery } : {}),
        ...(typeof pageParam === "number" && pageParam > 0 ? { offsetID: pageParam } : {}),
        limit: 30,
      }),
    getNextPageParam: (lastPage) =>
      lastPage.hasMore && typeof lastPage.nextOffsetID === "number" && lastPage.nextOffsetID > 0
        ? lastPage.nextOffsetID
        : undefined,
  });

  const items = useMemo(() => {
    const pages = mediaQuery.data?.pages ?? [];
    const seen = new Set<string>();
    const out: Message[] = [];
    for (const page of pages) {
      for (const msg of page.items ?? []) {
        if (!msg.id || seen.has(msg.id)) continue;
        seen.add(msg.id);
        out.push(msg);
      }
    }
    return out;
  }, [mediaQuery.data]);

  const pageScope = mediaQuery.data?.pages[0]?.scope ?? countsScope;
  const scopeNotice =
    pageScope === "local_since_join" || isBotAccount
      ? copy.sharedScopeBotNotice
      : pageScope === "local_cached" || offline
        ? copy.sharedScopeOfflineNotice
        : "";

  const visualLightboxItems = useMemo<MkLightboxItem[]>(() => {
    if (bucket !== "media" && bucket !== "gifs") return [];
    return items
      .map((msg): MkLightboxItem | null => {
        const m = msg.media?.[0];
        if (!m?.url || !resolveMediaUrl(m.url)) return null;
        const tg = getMessageTelegram(msg);
        const preview = tg?.mediaPreviews?.[0];
        const poster = m.thumbnail && resolveMediaUrl(m.thumbnail) ? m.thumbnail : undefined;
        const videoLike = isVideoLikeMedia(msg, m, bucket);
        const isAnimation = bucket === "gifs" || Boolean(tg?.isAnimation);
        const rawPreviewSrc =
          !videoLike &&
          !fromBackup &&
          preview?.thumb &&
          resolveMediaUrl(preview.thumb) &&
          preview.thumb !== m.url
            ? preview.thumb
            : undefined;
        return {
          src: m.url,
          kind: videoLike ? "video" : "image",
          alt: m.name || msg.content || "",
          name: m.name,
          poster,
          ...(rawPreviewSrc ? { previewSrc: rawPreviewSrc } : {}),
          ...(videoLike && isAnimation ? { loop: true, muted: true } : {}),
          width: m.width,
          height: m.height,
        };
      })
      .filter((entry): entry is MkLightboxItem => entry !== null);
  }, [bucket, items, fromBackup]);

  const mediaMonthGroups = useMemo(() => {
    if (bucket !== "media") return [];
    const groups: Array<{ key: string; label: string; items: Message[] }> = [];
    for (const msg of items) {
      const key = getLocalMonthKey(msg.time) || "unknown";
      const label = formatMediaMonthHeader(msg.time, locale);
      const last = groups[groups.length - 1];
      if (last && last.key === key) {
        last.items.push(msg);
      } else {
        groups.push({ key, label, items: [msg] });
      }
    }
    return groups;
  }, [bucket, items, locale]);

  const renderLocateButton = (msgID: string, overlay = false) =>
    onJumpToMessage ? (
      <button
        type="button"
        data-testid={`shared-locate-btn-${msgID}`}
        aria-label={copy.sharedLocateInChat}
        title={copy.sharedLocateInChat}
        onClick={(ev) => {
          ev.stopPropagation();
          onJumpToMessage(msgID);
        }}
        className={
          overlay
            ? "tg-media-overlay-chip pointer-events-none inline-flex size-6 items-center justify-center rounded-control opacity-0 transition-opacity group-hover:pointer-events-auto group-hover:opacity-100 group-focus-within:pointer-events-auto group-focus-within:opacity-100 focus-visible:pointer-events-auto focus-visible:opacity-100"
            : "inline-flex h-7 shrink-0 items-center gap-1 rounded-control px-1.5 text-[11px] font-medium text-muted-foreground transition-colors hover:bg-hover hover:text-foreground"
        }
      >
        <LocateIcon size={13} />
        {!overlay && <span className={expanded ? undefined : "sr-only"}>{copy.sharedLocateInChat}</span>}
      </button>
    ) : null;

  const padX = expanded ? "px-6" : "px-4";

  return (
    <div data-testid={`shared-media-pane-${bucket}`} className="flex flex-col pb-3">
      {scopeNotice && (
        <div className={`${padX} pb-1 pt-2.5`}>
          <p
            role="status"
            data-testid="shared-media-scope-notice"
            className="tg-scope-banner m-0 flex items-start gap-2 rounded-control px-2.5 py-2 text-[11px]"
          >
            <mk-icon name="info" size={13} className="mt-0.5 shrink-0 text-muted-foreground" />
            <span>{scopeNotice}</span>
          </p>
        </div>
      )}

      {/* Media sub-filter pills: All / Photos / Videos */}
      {bucket === "media" && (
        <div className={`flex items-center gap-2 ${padX} pb-2 pt-2.5`}>
          <div
            role="group"
            aria-label="Media type filter"
            className="inline-flex items-center gap-0.5 rounded-control bg-muted p-0.5"
          >
            {(
              [
                { id: "media", label: copy.sharedMediaSubAll },
                { id: "photos", label: copy.sharedMediaSubPhotos },
                { id: "videos", label: copy.sharedMediaSubVideos },
              ] as const
            ).map((pill) => {
              const active = mediaSubFilter === pill.id;
              return (
                <button
                  key={pill.id}
                  type="button"
                  data-testid={`shared-media-subfilter-${pill.id}`}
                  aria-pressed={active}
                  onClick={() => setMediaSubFilter(pill.id)}
                  className={`h-[22px] rounded px-2 text-xs transition-colors ${
                    active
                      ? "bg-card font-medium text-foreground shadow-xs"
                      : "bg-transparent text-muted-foreground hover:text-foreground"
                  }`}
                >
                  {pill.label}
                </button>
              );
            })}
          </div>
        </div>
      )}

      {/* Inline query search for Files & Links */}
      {supportsQueryFilter && (
        <div className={`${padX} pb-2 pt-2.5`}>
          <label className="flex h-7 items-center gap-1.5 rounded-control border border-border bg-background px-2 text-muted-foreground">
            <mk-icon name="search" size={12} className="shrink-0" />
            <input
              type="search"
              data-testid={`shared-filter-input-${bucket}`}
              value={filterInput}
              onChange={(ev) => setFilterInput(ev.target.value)}
              aria-label={
                bucket === "files"
                  ? copy.sharedFilterFilesPlaceholder
                  : copy.sharedFilterLinksPlaceholder
              }
              placeholder={
                bucket === "files"
                  ? copy.sharedFilterFilesPlaceholder
                  : copy.sharedFilterLinksPlaceholder
              }
              className="min-w-0 flex-1 border-0 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
            />
          </label>
        </div>
      )}

      {/* Body states */}
      {mediaQuery.isPending ? (
        <div className="py-6 text-center text-xs text-muted-foreground">{copy.loading}</div>
      ) : items.length === 0 ? (
        <div
          data-testid="shared-media-empty"
          className="px-4 py-6 text-center text-xs text-muted-foreground"
        >
          {copy.sharedEmpty}
        </div>
      ) : bucket === "media" ? (
        <div data-testid="shared-media-grid" className="flex flex-col">
          {mediaMonthGroups.map((group) => (
            <div key={group.key} className="flex flex-col">
              {group.label && (
                <div
                  data-testid={`shared-media-month-${group.key}`}
                  className={`${padX} pb-1.5 pt-3 text-[11.5px] font-medium text-muted-foreground first:pt-1`}
                >
                  {group.label}
                </div>
              )}
              <div className={`tg-shared-media-grid ${padX}`}>
                {group.items.map((msg) => {
                  const media = msg.media?.[0];
                  const preview = getMessageTelegram(msg)?.mediaPreviews?.[0];
                  const videoLike = isVideoLikeMedia(msg, media, bucket);
                  const lbIdx = visualLightboxItems.findIndex((x) => x.src === media?.url);

                  return (
                    <div
                      key={msg.id}
                      data-testid={`shared-item-${msg.id}`}
                      className="group relative aspect-square overflow-hidden rounded border border-border-subtle bg-muted"
                    >
                      <SharedVisualGridTile
                        msg={msg}
                        media={media}
                        preview={preview}
                        videoLike={videoLike}
                        isGifBucket={false}
                        fromBackup={fromBackup}
                        onClick={() => {
                          if (onOpenLightbox && visualLightboxItems.length > 0 && lbIdx >= 0) {
                            onOpenLightbox(visualLightboxItems, lbIdx);
                          }
                        }}
                      />
                      {videoLike && (
                        <span className="tg-media-overlay-chip tabular pointer-events-none absolute bottom-1 left-1 rounded px-1 py-0.5 text-[10px] font-medium">
                          {formatDurationMs(media?.durationMs)}
                        </span>
                      )}
                      {onJumpToMessage && (
                        <div className="absolute right-1 top-1">{renderLocateButton(msg.id, true)}</div>
                      )}
                    </div>
                  );
                })}
              </div>
            </div>
          ))}
        </div>
      ) : bucket === "gifs" ? (
        <div
          data-testid="shared-gifs-grid"
          className={`tg-shared-gif-grid pt-2.5 ${padX}`}
        >
          {items.map((msg) => {
            const media = msg.media?.[0];
            const preview = getMessageTelegram(msg)?.mediaPreviews?.[0];
            const videoLike = isVideoLikeMedia(msg, media, bucket);
            const lbIdx = visualLightboxItems.findIndex((x) => x.src === media?.url);

            return (
              <div
                key={msg.id}
                data-testid={`shared-item-${msg.id}`}
                className="group relative aspect-[3/2] overflow-hidden rounded border border-border-subtle bg-muted"
              >
                <SharedVisualGridTile
                  msg={msg}
                  media={media}
                  preview={preview}
                  videoLike={videoLike}
                  isGifBucket
                  fromBackup={fromBackup}
                  onClick={() => {
                    if (onOpenLightbox && visualLightboxItems.length > 0 && lbIdx >= 0) {
                      onOpenLightbox(visualLightboxItems, lbIdx);
                    }
                  }}
                />
                <span className="tg-media-overlay-chip pointer-events-none absolute bottom-1 left-1 rounded px-1 py-0.5 text-[10px] font-semibold">
                  GIF
                </span>
                {onJumpToMessage && (
                  <div className="absolute right-1 top-1">{renderLocateButton(msg.id, true)}</div>
                )}
              </div>
            );
          })}
        </div>
      ) : bucket === "polls" ? (
        <div className={`flex flex-col gap-2 ${padX} pt-2`}>
          {items.map((msg) => {
            const poll = getMessageTelegram(msg)?.poll;
            const question = poll?.question || msg.content || `#${msg.id}`;
            const total = poll?.totalVoters ?? 0;
            const leadingOpt = poll?.options?.reduce(
              (best, cur) => (cur.voterCount > (best?.voterCount ?? -1) ? cur : best),
              poll.options[0],
            );
            const leadPct =
              leadingOpt && total > 0 ? Math.round((leadingOpt.voterCount / total) * 100) : 0;

            return (
              <div
                key={msg.id}
                data-testid={`shared-item-${msg.id}`}
                className="flex flex-col gap-2 rounded-card border border-border bg-card p-3 transition-colors hover:bg-hover/40"
              >
                <div className="flex items-start justify-between gap-2">
                  <div className="min-w-0 flex-1 text-xs font-semibold text-foreground">
                    {question}
                  </div>
                  <span
                    className={`shrink-0 rounded px-1.5 py-0.5 text-[10px] font-medium ${
                      poll?.closed
                        ? "bg-muted text-muted-foreground"
                        : "bg-success-soft text-success"
                    }`}
                  >
                    {poll?.closed ? copy.pollClosed : copy.sharedPollOpen}
                  </span>
                </div>
                {leadingOpt && (
                  <div className="flex flex-col gap-1">
                    <div className="tg-boost-bar">
                      <i style={{ width: `${leadPct}%` }} />
                    </div>
                    <div className="tabular flex items-center justify-between gap-2 text-[11px] text-muted-foreground">
                      <span className="truncate">
                        {leadingOpt.text} · {leadPct}%
                      </span>
                      <span className="shrink-0">{copy.pollVoters(total)}</span>
                    </div>
                  </div>
                )}
                <div className="flex items-center justify-between gap-2 border-t border-border-subtle pt-1.5 text-[11px] text-muted-foreground">
                  <span className="tabular truncate">
                    {formatSenderLabel(msg)} · {formatDateTime(msg.time, locale)}
                  </span>
                  {renderLocateButton(msg.id)}
                </div>
              </div>
            );
          })}
        </div>
      ) : expanded ? (
        /* L3 Expanded Browse Mode: Semantic Table with Column Headers for Files / Links / Voice / Music */
        <div
          tabIndex={0}
          role="region"
          aria-label={bucket}
          className={`tg-shared-table-wrap ${padX} pt-1`}
        >
          <table data-testid={`shared-table-${bucket}`} className="tg-shared-table text-left text-xs">
            <thead>
              <tr className="text-[11px] font-medium text-muted-foreground">
                {bucket === "files" && (
                  <>
                    <th scope="col" className="py-2 pl-2.5 pr-3 font-medium">
                      {copy.sharedTableColFileName}
                    </th>
                    <th scope="col" className="w-24 py-2 pr-3 font-medium">
                      {copy.sharedTableColSize}
                    </th>
                    <th scope="col" className="w-36 py-2 pr-3 font-medium">
                      {copy.sharedTableColSender}
                    </th>
                    <th scope="col" className="w-32 py-2 pr-3 font-medium">
                      {copy.sharedTableColDate}
                    </th>
                    <th scope="col" className="w-36 py-2 pr-2.5 text-right font-medium">
                      {copy.sharedTableColActions}
                    </th>
                  </>
                )}
                {bucket === "links" && (
                  <>
                    <th scope="col" className="py-2 pl-2.5 pr-3 font-medium">
                      {copy.sharedTableColLinkTitle}
                    </th>
                    <th scope="col" className="w-36 py-2 pr-3 font-medium">
                      {copy.sharedTableColSender}
                    </th>
                    <th scope="col" className="w-32 py-2 pr-3 font-medium">
                      {copy.sharedTableColDate}
                    </th>
                    <th scope="col" className="w-36 py-2 pr-2.5 text-right font-medium">
                      {copy.sharedTableColActions}
                    </th>
                  </>
                )}
                {bucket === "voice" && (
                  <>
                    <th scope="col" className="py-2 pl-2.5 pr-3 font-medium">
                      {copy.sharedTableColDurationTranscript}
                    </th>
                    <th scope="col" className="w-36 py-2 pr-3 font-medium">
                      {copy.sharedTableColSender}
                    </th>
                    <th scope="col" className="w-32 py-2 pr-3 font-medium">
                      {copy.sharedTableColDate}
                    </th>
                    <th scope="col" className="w-36 py-2 pr-2.5 text-right font-medium">
                      {copy.sharedTableColActions}
                    </th>
                  </>
                )}
                {bucket === "music" && (
                  <>
                    <th scope="col" className="py-2 pl-2.5 pr-3 font-medium">
                      {copy.sharedTableColTrackArtist}
                    </th>
                    <th scope="col" className="w-24 py-2 pr-3 font-medium">
                      {copy.sharedTableColDuration}
                    </th>
                    <th scope="col" className="w-32 py-2 pr-3 font-medium">
                      {copy.sharedTableColDate}
                    </th>
                    <th scope="col" className="w-36 py-2 pr-2.5 text-right font-medium">
                      {copy.sharedTableColActions}
                    </th>
                  </>
                )}
              </tr>
            </thead>
            <tbody>
              {items.map((msg) => {
                const sender = formatSenderLabel(msg);
                const dateText = formatDateTime(msg.time, locale);

                if (bucket === "files") {
                  const f = extractFileMeta(msg);
                  return (
                    <tr
                      key={msg.id}
                      data-testid={`shared-item-${msg.id}`}
                      className="group border-b border-border-subtle transition-colors hover:bg-hover"
                    >
                      <td className="max-w-[320px] py-2.5 pl-2.5 pr-3">
                        <div className="flex items-center gap-2">
                          <span className="inline-flex h-6 min-w-[34px] shrink-0 items-center justify-center rounded bg-muted px-1 font-mono text-[10px] font-semibold text-muted-foreground">
                            {f.ext}
                          </span>
                          <span className="truncate font-medium text-foreground">{f.name}</span>
                        </div>
                      </td>
                      <td className="tabular whitespace-nowrap py-2.5 pr-3 text-muted-foreground">
                        {f.sizeText}
                      </td>
                      <td className="max-w-[144px] truncate py-2.5 pr-3 text-muted-foreground">
                        {sender}
                      </td>
                      <td className="tabular whitespace-nowrap py-2.5 pr-5 text-muted-foreground">
                        {dateText}
                      </td>
                      <td className="py-2.5 pr-2.5 text-right">
                        <div className="inline-flex items-center justify-end gap-1 opacity-0 transition-opacity group-hover:opacity-100 group-focus-within:opacity-100">
                          {f.url && (
                            <button
                              type="button"
                              aria-label={copy.sharedDownloadFile}
                              title={copy.sharedDownloadFile}
                              onClick={() => void saveFile({ ref: f.url!, name: f.name })}
                              className="inline-flex size-7 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
                            >
                              <mk-icon name="download" size={13} />
                            </button>
                          )}
                          {renderLocateButton(msg.id)}
                        </div>
                      </td>
                    </tr>
                  );
                }

                if (bucket === "links") {
                  const l = extractLinkMeta(msg);
                  const hasSafeUrl = Boolean(l.url && SAFE_HTTP_URL_RE.test(l.url));
                  return (
                    <tr
                      key={msg.id}
                      data-testid={`shared-item-${msg.id}`}
                      className="group border-b border-border-subtle transition-colors hover:bg-hover"
                    >
                      <td className="max-w-[360px] py-2.5 pl-2.5 pr-3">
                        <div className="flex flex-col gap-0.5">
                          {hasSafeUrl ? (
                            <a
                              href={l.url}
                              target="_blank"
                              rel="noopener noreferrer"
                              onClick={(ev) => {
                                ev.preventDefault();
                                void openExternal(l.url);
                              }}
                              className="truncate font-medium text-foreground no-underline hover:underline"
                            >
                              {l.title}
                            </a>
                          ) : (
                            <span className="truncate font-medium text-foreground">{l.title}</span>
                          )}
                          <span className="truncate text-[11px] text-muted-foreground">
                            {l.host !== "—" && l.url && l.host !== l.url ? `${l.host} · ${l.url}` : l.url || l.host}
                          </span>
                        </div>
                      </td>
                      <td className="max-w-[144px] truncate py-2.5 pr-3 text-muted-foreground">
                        {sender}
                      </td>
                      <td className="tabular whitespace-nowrap py-2.5 pr-5 text-muted-foreground">
                        {dateText}
                      </td>
                      <td className="py-2.5 pr-2.5 text-right">
                        <div className="inline-flex items-center justify-end gap-1 opacity-0 transition-opacity group-hover:opacity-100 group-focus-within:opacity-100">
                          {hasSafeUrl && (
                            <a
                              href={l.url}
                              target="_blank"
                              rel="noopener noreferrer"
                              aria-label={copy.sharedOpenLink}
                              title={copy.sharedOpenLink}
                              onClick={(ev) => {
                                ev.preventDefault();
                                void openExternal(l.url);
                              }}
                              className="inline-flex size-7 items-center justify-center rounded-control text-muted-foreground no-underline hover:bg-hover hover:text-foreground"
                            >
                              <mk-icon name="external-link" size={13} />
                            </a>
                          )}
                          {renderLocateButton(msg.id)}
                        </div>
                      </td>
                    </tr>
                  );
                }

                if (bucket === "voice") {
                  const a = extractAudioMeta(msg);
                  const msgSessionID = msg.sessionID || sessionID;
                  const transcript =
                    msg.payload?.transcript || liveTranscripts?.[`${msgSessionID}:${msg.id}`];
                  return (
                    <tr
                      key={msg.id}
                      data-testid={`shared-item-${msg.id}`}
                      className="group border-b border-border-subtle transition-colors hover:bg-hover"
                    >
                      <td className="max-w-[360px] py-2.5 pl-2.5 pr-3">
                        <div className="flex flex-col gap-1">
                          <div className="flex items-center gap-2">
                            <mk-icon
                              name={a.isVideoNote ? "film" : "mic"}
                              size={13}
                              className="shrink-0 text-muted-foreground"
                            />
                            <span className="tabular font-mono font-medium text-foreground">
                              {a.durationText}
                            </span>
                            {a.isVideoNote && (
                              <span className="rounded bg-muted px-1 py-0.5 text-[10px] text-muted-foreground">
                                {copy.replyMediaVideoNote}
                              </span>
                            )}
                          </div>
                          <VoiceTranscribeControls
                            sessionID={msg.sessionID || sessionID}
                            messageID={msg.id}
                            transcript={transcript}
                            canTranscribe={canTranscribe}
                            compact
                          />
                        </div>
                      </td>
                      <td className="max-w-[144px] truncate py-2.5 pr-3 text-muted-foreground">
                        {sender}
                      </td>
                      <td className="tabular whitespace-nowrap py-2.5 pr-5 text-muted-foreground">
                        {dateText}
                      </td>
                      <td className="py-2.5 pr-2.5 text-right">
                        <div className="inline-flex items-center justify-end opacity-0 transition-opacity group-hover:opacity-100 group-focus-within:opacity-100">
                          {renderLocateButton(msg.id)}
                        </div>
                      </td>
                    </tr>
                  );
                }

                // music
                const m = extractAudioMeta(msg);
                return (
                  <tr
                    key={msg.id}
                    data-testid={`shared-item-${msg.id}`}
                    className="group border-b border-border-subtle transition-colors hover:bg-hover"
                  >
                    <td className="max-w-[360px] py-2.5 pl-2.5 pr-3">
                      <div className="flex flex-col gap-0.5">
                        <span className="truncate font-medium text-foreground">{m.title}</span>
                        {m.artist && (
                          <span className="truncate text-[11px] text-muted-foreground">
                            {m.artist}
                          </span>
                        )}
                      </div>
                    </td>
                    <td className="tabular whitespace-nowrap py-2.5 pr-3 font-mono text-muted-foreground">
                      {m.durationText}
                    </td>
                    <td className="tabular whitespace-nowrap py-2.5 pr-3 text-muted-foreground">
                      {dateText}
                    </td>
                    <td className="py-2.5 pr-2.5 text-right">
                      <div className="inline-flex items-center justify-end opacity-0 transition-opacity group-hover:opacity-100 group-focus-within:opacity-100">
                        {renderLocateButton(msg.id)}
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      ) : (
        /* L2 Narrow 348px Cards for Files / Links / Voice / Music */
        <div className="flex flex-col pt-1">
          {items.map((msg) => {
            const sender = formatSenderLabel(msg);
            const dateText = formatDateTime(msg.time, locale);

            if (bucket === "files") {
              const f = extractFileMeta(msg);
              return (
                <div
                  key={msg.id}
                  data-testid={`shared-item-${msg.id}`}
                  className="group flex items-center gap-2.5 px-4 py-2 transition-colors hover:bg-hover"
                >
                  <span className="inline-flex h-8 w-9 shrink-0 items-center justify-center rounded-control bg-muted font-mono text-[10px] font-semibold text-muted-foreground">
                    {f.ext}
                  </span>
                  <div className="min-w-0 flex-1">
                    <div className="truncate text-xs font-medium text-foreground">{f.name}</div>
                    <div className="tabular truncate text-[11px] text-muted-foreground">
                      {f.sizeText} · {sender} · {dateText}
                    </div>
                  </div>
                  <div className="flex shrink-0 items-center gap-0.5 opacity-0 transition-opacity group-hover:opacity-100 group-focus-within:opacity-100">
                    {f.url && (
                      <button
                        type="button"
                        aria-label={copy.sharedDownloadFile}
                        title={copy.sharedDownloadFile}
                        onClick={() => void saveFile({ ref: f.url!, name: f.name })}
                        className="inline-flex size-7 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
                      >
                        <mk-icon name="download" size={13} />
                      </button>
                    )}
                    {renderLocateButton(msg.id)}
                  </div>
                </div>
              );
            }

            if (bucket === "links") {
              const l = extractLinkMeta(msg);
              const hasSafeUrl = Boolean(l.url && SAFE_HTTP_URL_RE.test(l.url));
              return (
                <div
                  key={msg.id}
                  data-testid={`shared-item-${msg.id}`}
                  className="group flex items-start gap-2.5 px-4 py-2 transition-colors hover:bg-hover"
                >
                  <span className="mt-0.5 inline-flex size-7 shrink-0 items-center justify-center rounded-control bg-muted text-muted-foreground">
                    <mk-icon name="link-2" size={13} />
                  </span>
                  <div className="min-w-0 flex-1">
                    {hasSafeUrl ? (
                      <a
                        href={l.url}
                        target="_blank"
                        rel="noopener noreferrer"
                        onClick={(ev) => {
                          ev.preventDefault();
                          void openExternal(l.url);
                        }}
                        className="block truncate text-xs font-medium text-foreground no-underline hover:underline"
                      >
                        {l.title}
                      </a>
                    ) : (
                      <div className="truncate text-xs font-medium text-foreground">{l.title}</div>
                    )}
                    {l.description && (
                      <div className="truncate text-[11px] text-muted-foreground">
                        {l.description}
                      </div>
                    )}
                    <div className="tabular truncate text-[11px] text-muted-foreground">
                      {l.host} · {sender} · {dateText}
                    </div>
                  </div>
                  <div className="flex shrink-0 items-center gap-0.5 opacity-0 transition-opacity group-hover:opacity-100 group-focus-within:opacity-100">
                    {hasSafeUrl && (
                      <a
                        href={l.url}
                        target="_blank"
                        rel="noopener noreferrer"
                        aria-label={copy.sharedOpenLink}
                        title={copy.sharedOpenLink}
                        onClick={(ev) => {
                          ev.preventDefault();
                          void openExternal(l.url);
                        }}
                        className="inline-flex size-7 items-center justify-center rounded-control text-muted-foreground no-underline hover:bg-hover hover:text-foreground"
                      >
                        <mk-icon name="external-link" size={13} />
                      </a>
                    )}
                    {renderLocateButton(msg.id)}
                  </div>
                </div>
              );
            }

            if (bucket === "voice") {
              const a = extractAudioMeta(msg);
              const msgSessionID = msg.sessionID || sessionID;
              const transcript =
                msg.payload?.transcript || liveTranscripts?.[`${msgSessionID}:${msg.id}`];
              return (
                <div
                  key={msg.id}
                  data-testid={`shared-item-${msg.id}`}
                  className="group flex flex-col gap-1.5 px-4 py-2 transition-colors hover:bg-hover"
                >
                  <div className="flex items-center gap-2.5">
                    <span className="inline-flex size-7 shrink-0 items-center justify-center rounded-full bg-muted text-foreground">
                      <mk-icon name={a.isVideoNote ? "film" : "mic"} size={13} />
                    </span>
                    <div className="min-w-0 flex-1">
                      <div className="truncate text-xs font-medium text-foreground">{sender}</div>
                      <div className="tabular truncate text-[11px] text-muted-foreground">
                        {a.durationText} · {dateText}
                      </div>
                    </div>
                    <div className="opacity-0 transition-opacity group-hover:opacity-100 group-focus-within:opacity-100">
                      {renderLocateButton(msg.id)}
                    </div>
                  </div>
                  <VoiceTranscribeControls
                    sessionID={msg.sessionID || sessionID}
                    messageID={msg.id}
                    transcript={transcript}
                    canTranscribe={canTranscribe}
                    compact
                  />
                </div>
              );
            }

            // music
            const m = extractAudioMeta(msg);
            return (
              <div
                key={msg.id}
                data-testid={`shared-item-${msg.id}`}
                className="group flex items-center gap-2.5 px-4 py-2 transition-colors hover:bg-hover"
              >
                <span className="inline-flex size-7 shrink-0 items-center justify-center rounded-full bg-muted text-foreground">
                  <mk-icon name="volume-2" size={13} />
                </span>
                <div className="min-w-0 flex-1">
                  <div className="truncate text-xs font-medium text-foreground">{m.title}</div>
                  <div className="tabular truncate text-[11px] text-muted-foreground">
                    {[m.artist, m.durationText, dateText].filter(Boolean).join(" · ")}
                  </div>
                </div>
                <div className="opacity-0 transition-opacity group-hover:opacity-100 group-focus-within:opacity-100">
                  {renderLocateButton(msg.id)}
                </div>
              </div>
            );
          })}
        </div>
      )}

      {/* Load More pagination */}
      {mediaQuery.hasNextPage && (
        <div className={`${padX} pt-2`}>
          <button
            type="button"
            data-testid="shared-media-load-more"
            disabled={mediaQuery.isFetchingNextPage}
            onClick={() => void mediaQuery.fetchNextPage()}
            className="inline-flex h-7 w-full items-center justify-center rounded-control border border-border bg-transparent text-xs font-medium text-muted-foreground transition-colors hover:bg-hover hover:text-foreground disabled:opacity-60"
          >
            {mediaQuery.isFetchingNextPage ? copy.inspectorLoadingMore : copy.inspectorLoadMore}
          </button>
        </div>
      )}
    </div>
  );
}
