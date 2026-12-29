import { useEffect, useMemo, useRef, useState } from "react";
import { clickCallbackButton, extractErrorCode, transcribeAudio, votePoll } from "@/bridge/api";
import { resolveMediaUrl, saveFile } from "@/bridge/files";
import { useHostContext } from "@/bridge/host-context";
import { formatBytes, formatDurationMs } from "@/lib/format";
import { claimExclusivePlayback, releaseExclusivePlayback } from "@/lib/mediaPlayback";
import { expandStrippedThumbToDataUrl } from "@/lib/strippedThumb";
import { getCopy } from "@/locales/i18n";
import type {
  AccountType,
  InlineKeyboardButton,
  MessageLinkPreview,
  MessagePoll,
  MessageReaction,
  TelegramMediaPreview,
} from "@/types/telegram";

export function MediaSpoilerOverlay({
  revealed,
  onReveal,
  label,
}: {
  revealed: boolean;
  onReveal: () => void;
  label: string;
}) {
  if (revealed) return null;
  return (
    <button
      type="button"
      onClick={(ev) => {
        ev.stopPropagation();
        onReveal();
      }}
      aria-label={label}
      className="tg-spoiler-veil absolute inset-0 z-10 flex flex-col items-center justify-center gap-1.5 backdrop-blur-md text-xs font-medium text-foreground transition-opacity hover:opacity-95"
    >
      <mk-icon name="sparkles" size={16} />
      <span className="rounded bg-card/85 px-2 py-0.5 text-xs shadow-sm">{label}</span>
    </button>
  );
}

export interface VoiceTranscribeState {
  status: "idle" | "submitting" | "pending" | "done" | "error";
  text?: string;
  trialRemaining?: number;
  trialResetAt?: string;
  errorKind?: "premium" | "quota" | "generic";
}

function useVoiceTranscription({
  sessionID,
  messageID,
  transcript,
  canTranscribe,
}: {
  sessionID?: string;
  messageID?: string;
  transcript?: string;
  canTranscribe: boolean;
}) {
  const [state, setState] = useState<VoiceTranscribeState>({ status: "idle" });
  const [expanded, setExpanded] = useState(true);

  useEffect(() => {
    setState({ status: "idle" });
    setExpanded(true);
  }, [sessionID, messageID]);

  const effectiveTranscript = transcript?.trim() || state.text?.trim() || "";

  const handleTranscribe = async () => {
    if (!canTranscribe || !sessionID || !messageID) return;
    if (state.status === "submitting" || state.status === "pending") return;
    setState({ status: "submitting" });
    try {
      const res = await transcribeAudio({ sessionID, messageID });
      if (res.status === "done") {
        setState({
          status: "done",
          text: res.text ?? "",
          trialRemaining: res.trialRemaining,
          trialResetAt: res.trialResetAt,
        });
        setExpanded(true);
      } else {
        setState({
          status: "pending",
          trialRemaining: res.trialRemaining,
          trialResetAt: res.trialResetAt,
        });
      }
    } catch (err) {
      const code = extractErrorCode(err);
      const errorKind =
        code === "telegram.premium_required"
          ? "premium"
          : code === "telegram.transcribe_quota_exceeded"
            ? "quota"
            : "generic";
      setState({ status: "error", errorKind });
    }
  };

  return { state, effectiveTranscript, expanded, setExpanded, handleTranscribe };
}

export function VoiceTranscribeControls({
  sessionID,
  messageID,
  transcript,
  canTranscribe = false,
  compact = false,
}: {
  sessionID?: string;
  messageID?: string;
  transcript?: string;
  canTranscribe?: boolean;
  compact?: boolean;
}) {
  const { locale } = useHostContext();
  const copy = getCopy(locale);
  const { state, effectiveTranscript, expanded, setExpanded, handleTranscribe } = useVoiceTranscription({
    sessionID,
    messageID,
    transcript,
    canTranscribe,
  });

  if (effectiveTranscript) {
    return (
      <div className="flex w-full max-w-[560px] flex-col items-start gap-1">
        <button
          type="button"
          data-testid={messageID ? `voice-transcript-toggle-${messageID}` : "voice-transcript-toggle"}
          aria-expanded={expanded}
          onClick={(ev) => {
            ev.stopPropagation();
            setExpanded((v) => !v);
          }}
          className="inline-flex h-6 shrink-0 items-center rounded-control border border-border bg-card px-2 text-xs font-medium text-foreground transition-colors hover:bg-muted"
        >
          {expanded ? copy.transcribeHideAction : copy.transcribeAction}
        </button>
        {expanded && (
          <p
            data-testid="voice-transcript"
            className="m-0 w-full max-w-[560px] pl-0.5 text-sm leading-[1.6] text-muted-foreground"
          >
            {effectiveTranscript}
          </p>
        )}
        {typeof state.trialRemaining === "number" && (
          <div
            data-testid={messageID ? `msg-transcribe-trials-${messageID}` : "msg-transcribe-trials"}
            className="tabular text-[11px] text-muted-foreground"
          >
            {copy.transcribeTrialRemaining(state.trialRemaining)}
          </div>
        )}
      </div>
    );
  }

  if (state.status === "submitting" || state.status === "pending") {
    return (
      <div
        role="status"
        data-testid={messageID ? `msg-transcribe-pending-${messageID}` : "msg-transcribe-pending"}
        className="inline-flex items-center gap-1.5 self-start rounded-control border border-border-subtle bg-muted/60 px-2 py-1 text-xs text-muted-foreground"
      >
        <mk-icon name="loader-circle" size={12} className="shrink-0 animate-spin" />
        <span>{copy.transcribePending}</span>
      </div>
    );
  }

  if (state.status === "error") {
    const errorMessage =
      state.errorKind === "premium"
        ? copy.transcribeErrPremiumRequired
        : state.errorKind === "quota"
          ? copy.transcribeErrQuotaExceeded
          : copy.transcribeErrGeneric;
    return (
      <div
        role="status"
        data-testid={messageID ? `msg-transcribe-error-${messageID}` : "msg-transcribe-error"}
        className="flex flex-wrap items-center gap-2 rounded-control border border-warning/40 bg-warning-soft px-2.5 py-1.5 text-xs text-warning"
      >
        <span>{errorMessage}</span>
        {state.errorKind === "generic" && canTranscribe && (
          <button
            type="button"
            data-testid={messageID ? `msg-transcribe-retry-${messageID}` : "msg-transcribe-retry"}
            onClick={() => void handleTranscribe()}
            className="inline-flex h-5 items-center rounded border border-warning/40 bg-background px-1.5 text-[11px] font-medium text-foreground hover:bg-hover"
          >
            {copy.dialogRetry}
          </button>
        )}
      </div>
    );
  }

  if (!canTranscribe || !sessionID || !messageID) return null;

  return (
    <button
      type="button"
      data-testid={`msg-transcribe-btn-${messageID}`}
      onClick={(ev) => {
        ev.stopPropagation();
        void handleTranscribe();
      }}
      className={`inline-flex shrink-0 items-center gap-1 self-start rounded-control border border-border bg-card font-medium text-foreground transition-colors hover:bg-muted ${
        compact ? "h-6 px-2 text-[11px]" : "h-6 px-2 text-xs"
      }`}
    >
      <mk-icon name="file-text" size={11} className="shrink-0 text-muted-foreground" />
      <span>{copy.transcribeAction}</span>
    </button>
  );
}

type VoicePlaybackErrorKind = "unsupported" | "network" | "decode" | "generic";

function isOggOpusAudio(media: MkMediaItem, isVoice: boolean): boolean {
  const mime = (media.mimeType || "").toLowerCase();
  const url = (media.url || "").toLowerCase();
  if (mime.includes("ogg") || mime.includes("opus")) return true;
  if (url.endsWith(".ogg") || url.endsWith(".oga")) return true;
  // Telegram voice messages without an explicit mimeType are Ogg/Opus.
  return Boolean(isVoice && !mime);
}

function probeOggOpusSupport(): boolean {
  if (typeof document === "undefined") return true;
  try {
    const probe = document.createElement("audio");
    return typeof probe.canPlayType === "function"
      ? probe.canPlayType('audio/ogg; codecs="opus"') !== ""
      : true;
  } catch {
    return true;
  }
}

function classifyPlaybackErrorKind(errName: string, mediaErrorCode?: number): VoicePlaybackErrorKind {
  if (mediaErrorCode === 2) return "network";
  if (mediaErrorCode === 3) return "decode";
  if (mediaErrorCode === 4 || errName === "NotSupportedError") return "unsupported";
  return "generic";
}

function extractPlayErrorName(err: unknown): string {
  if (err && typeof err === "object" && "name" in err) {
    const raw = (err as { name?: unknown }).name;
    if (typeof raw === "string") return raw;
  }
  return "";
}

export function VoicePlayer({
  media,
  waveform,
  voiceCafRef,
  fromBackup = false,
  transcript,
  sessionID,
  messageID,
  canTranscribe = false,
  isVoice = true,
}: {
  media: MkMediaItem;
  waveform?: readonly number[];
  voiceCafRef?: string;
  fromBackup?: boolean;
  transcript?: string;
  sessionID?: string;
  messageID?: string;
  canTranscribe?: boolean;
  isVoice?: boolean;
}) {
  const { locale } = useHostContext();
  const copy = getCopy(locale);
  const audioRef = useRef<HTMLAudioElement>(null);
  const ownerRef = useRef<symbol | null>(null);
  if (!ownerRef.current) {
    ownerRef.current = Symbol("voice-player");
  }
  const cafTriedRef = useRef(false);
  const pendingAutoPlayRef = useRef(false);
  const playAttemptRef = useRef(0);
  const playbackIntentRef = useRef(false);

  const primarySrc = resolveMediaUrl(media.url);
  const cafSrc = !fromBackup ? resolveMediaUrl(voiceCafRef) : undefined;
  const oggVoice = isOggOpusAudio(media, isVoice);

  const [playing, setPlaying] = useState(false);
  const [loading, setLoading] = useState(false);
  const [playbackError, setPlaybackError] = useState<VoicePlaybackErrorKind | null>(null);
  const [useCafFallback, setUseCafFallback] = useState<boolean>(() =>
    Boolean(oggVoice && !fromBackup && cafSrc && !probeOggOpusSupport()),
  );

  const activeSrc = useCafFallback && cafSrc ? cafSrc : primarySrc;

  useEffect(() => {
    const shouldUseCaf = Boolean(oggVoice && !fromBackup && cafSrc && !probeOggOpusSupport());
    playAttemptRef.current += 1;
    playbackIntentRef.current = false;
    cafTriedRef.current = shouldUseCaf;
    pendingAutoPlayRef.current = false;
    setUseCafFallback(shouldUseCaf);
    setPlaying(false);
    setLoading(false);
    setPlaybackError(null);
  }, [media.url, voiceCafRef, fromBackup, oggVoice, cafSrc]);

  useEffect(() => {
    const owner = ownerRef.current!;
    const el = audioRef.current;
    return () => {
      playAttemptRef.current += 1;
      playbackIntentRef.current = false;
      pendingAutoPlayRef.current = false;
      releaseExclusivePlayback(owner);
      if (el && !el.paused) {
        el.pause();
      }
    };
  }, []);

  const allowTranscribe = Boolean(canTranscribe && isVoice);
  const { state, effectiveTranscript, expanded, setExpanded, handleTranscribe } = useVoiceTranscription({
    sessionID,
    messageID,
    transcript,
    canTranscribe: allowTranscribe,
  });

  const bars = waveform && waveform.length > 0 ? waveform.slice(0, 32) : [6, 14, 22, 18, 28, 12, 24, 16, 10, 20, 14, 8];
  const maxVal = Math.max(1, ...bars);

  const invalidatePlaybackIntent = (pauseElement: boolean) => {
    playAttemptRef.current += 1;
    playbackIntentRef.current = false;
    pendingAutoPlayRef.current = false;
    setLoading(false);
    setPlaying(false);
    if (pauseElement) {
      const current = audioRef.current;
      if (current && !current.paused) {
        current.pause();
      }
    }
  };

  const triggerReactiveCafFallback = (): boolean => {
    if (!playbackIntentRef.current || useCafFallback || fromBackup || !cafSrc || cafTriedRef.current) {
      return false;
    }
    cafTriedRef.current = true;
    pendingAutoPlayRef.current = true;
    setPlaybackError(null);
    setLoading(true);
    setUseCafFallback(true);
    return true;
  };

  const startPlayback = (el: HTMLAudioElement, reloadBeforePlay = false) => {
    const owner = ownerRef.current!;
    const attempt = ++playAttemptRef.current;
    playbackIntentRef.current = true;
    setPlaybackError(null);
    setLoading(true);

    if (reloadBeforePlay && typeof el.load === "function") {
      try {
        el.load();
      } catch {
        // jsdom / detached element guard
      }
    }

    claimExclusivePlayback(owner, () => {
      invalidatePlaybackIntent(true);
    });

    let playResult: Promise<void> | undefined;
    try {
      playResult = el.play();
    } catch (err) {
      if (attempt !== playAttemptRef.current || !playbackIntentRef.current) {
        return;
      }
      const errName = extractPlayErrorName(err);
      if (errName === "AbortError") {
        setLoading(false);
        return;
      }
      if (errName === "NotSupportedError" && triggerReactiveCafFallback()) {
        return;
      }
      console.warn("[VoicePlayer] audio.play() threw", {
        src: activeSrc,
        errorCode: el.error?.code ?? null,
        errorName: errName,
        errorMessage: err instanceof Error ? err.message : String(err),
        usingCafFallback: useCafFallback,
        fromBackup,
      });
      invalidatePlaybackIntent(false);
      releaseExclusivePlayback(owner);
      setPlaybackError(classifyPlaybackErrorKind(errName, el.error?.code));
      return;
    }

    if (playResult && typeof playResult.then === "function") {
      void playResult.then(
        () => {
          if (attempt !== playAttemptRef.current) {
            if (!playbackIntentRef.current && !el.paused) {
              el.pause();
            }
            return;
          }
          if (!playbackIntentRef.current) {
            if (!el.paused) {
              el.pause();
            }
            return;
          }
          setLoading(false);
        },
        (err: unknown) => {
          if (attempt !== playAttemptRef.current || !playbackIntentRef.current) {
            return;
          }
          const errName = extractPlayErrorName(err);
          if (errName === "AbortError") {
            setLoading(false);
            return;
          }
          if (
            (errName === "NotSupportedError" || el.error?.code === 4) &&
            triggerReactiveCafFallback()
          ) {
            return;
          }
          console.warn("[VoicePlayer] audio.play() rejected", {
            src: activeSrc,
            errorCode: el.error?.code ?? null,
            errorName: errName,
            errorMessage: err instanceof Error ? err.message : String(err),
            usingCafFallback: useCafFallback,
            fromBackup,
          });
          invalidatePlaybackIntent(false);
          releaseExclusivePlayback(owner);
          setPlaybackError(classifyPlaybackErrorKind(errName, el.error?.code));
        },
      );
    } else if (attempt === playAttemptRef.current && playbackIntentRef.current) {
      setLoading(false);
    }
  };

  useEffect(() => {
    if (!pendingAutoPlayRef.current) return;
    pendingAutoPlayRef.current = false;
    if (!playbackIntentRef.current) return;
    const el = audioRef.current;
    if (!el || !activeSrc) return;
    startPlayback(el, true);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [activeSrc]);

  const togglePlay = () => {
    const el = audioRef.current;
    if (!el || !activeSrc) return;
    if (!el.paused || playing || loading) {
      invalidatePlaybackIntent(false);
      releaseExclusivePlayback(ownerRef.current!);
      el.pause();
      return;
    }

    const canPlayOgg =
      !oggVoice ||
      (typeof el.canPlayType === "function"
        ? el.canPlayType('audio/ogg; codecs="opus"') !== ""
        : true);

    if (!useCafFallback && !canPlayOgg) {
      playbackIntentRef.current = true;
      if (triggerReactiveCafFallback()) {
        return;
      }
      console.warn("[VoicePlayer] unsupported Ogg/Opus voice format", {
        src: activeSrc,
        errorCode: null,
        errorName: "NotSupportedError",
        canPlayOgg: "",
        hasVoiceCafRef: Boolean(cafSrc),
        fromBackup,
      });
      invalidatePlaybackIntent(false);
      setPlaybackError("unsupported");
      return;
    }

    startPlayback(el, false);
  };

  const handleRetryPlay = () => {
    const el = audioRef.current;
    if (!el || !activeSrc) return;

    const canPlayOgg =
      !oggVoice ||
      (typeof el.canPlayType === "function"
        ? el.canPlayType('audio/ogg; codecs="opus"') !== ""
        : true);

    if (!useCafFallback && !canPlayOgg) {
      playbackIntentRef.current = true;
      if (triggerReactiveCafFallback()) {
        return;
      }
      console.warn("[VoicePlayer] retry failed: Ogg/Opus unsupported without CAF fallback", {
        src: activeSrc,
        errorCode: null,
        errorName: "NotSupportedError",
        hasVoiceCafRef: Boolean(cafSrc),
        fromBackup,
      });
      invalidatePlaybackIntent(false);
      setPlaybackError("unsupported");
      return;
    }

    startPlayback(el, true);
  };

  const playbackErrorText =
    playbackError === "unsupported"
      ? copy.voiceErrUnsupported
      : playbackError === "network"
        ? copy.voiceErrNetwork
        : playbackError === "decode"
          ? copy.voiceErrDecode
          : copy.voiceErrGeneric;

  const errorMessage =
    state.errorKind === "premium"
      ? copy.transcribeErrPremiumRequired
      : state.errorKind === "quota"
        ? copy.transcribeErrQuotaExceeded
        : copy.transcribeErrGeneric;

  return (
    <div className="flex w-full max-w-[560px] flex-col items-start gap-1.5">
      <div
        data-testid="voice-player-card"
        className="flex w-full max-w-[400px] items-center gap-2.5 rounded-card border border-border bg-card py-2 pl-2 pr-3"
      >
        <button
          type="button"
          onClick={togglePlay}
          disabled={!activeSrc}
          aria-busy={loading || undefined}
          aria-label={playing ? "Pause voice message" : "Play voice message"}
          className="inline-flex size-8 shrink-0 items-center justify-center rounded-full bg-primary text-primary-foreground transition-opacity hover:opacity-90 disabled:opacity-50"
        >
          {loading ? (
            <mk-icon name="loader-circle" size={14} className="animate-spin" />
          ) : (
            <mk-icon name={playing ? "pause" : "play"} size={14} />
          )}
        </button>
        <div className="flex h-[22px] min-w-0 flex-1 items-center gap-[2px] overflow-hidden" aria-hidden="true">
          {bars.map((v, i) => (
            <span
              key={i}
              className="w-[2px] flex-1 rounded-full bg-input"
              style={{ height: `${Math.max(20, Math.round((v / maxVal) * 100))}%` }}
            />
          ))}
        </div>
        <span className="tabular shrink-0 text-xs text-muted-foreground">
          {loading ? copy.voiceLoadingLabel : formatDurationMs(media.durationMs)}
        </span>
        {effectiveTranscript ? (
          <button
            type="button"
            data-testid={messageID ? `voice-transcript-toggle-${messageID}` : "voice-transcript-toggle"}
            aria-expanded={expanded}
            onClick={(ev) => {
              ev.stopPropagation();
              setExpanded((v) => !v);
            }}
            className="inline-flex h-6 shrink-0 items-center rounded-control border border-border bg-card px-2 text-xs font-medium text-foreground transition-colors hover:bg-muted"
          >
            {expanded ? copy.transcribeHideAction : copy.transcribeAction}
          </button>
        ) : state.status === "idle" && allowTranscribe && sessionID && messageID ? (
          <button
            type="button"
            data-testid={`msg-transcribe-btn-${messageID}`}
            onClick={(ev) => {
              ev.stopPropagation();
              void handleTranscribe();
            }}
            className="inline-flex h-6 shrink-0 items-center rounded-control border border-border bg-card px-2 text-xs font-medium text-foreground transition-colors hover:bg-muted"
          >
            {copy.transcribeAction}
          </button>
        ) : null}
      </div>

      {activeSrc && (
        <audio
          ref={audioRef}
          src={activeSrc}
          preload="none"
          onWaiting={() => {
            if (playbackIntentRef.current) {
              setLoading(true);
            }
          }}
          onCanPlay={() => setLoading(false)}
          onPlaying={() => {
            if (!playbackIntentRef.current) return;
            setLoading(false);
            setPlaying(true);
            setPlaybackError(null);
          }}
          onPlay={(ev) => {
            if (!playbackIntentRef.current) {
              if (!ev.currentTarget.paused) {
                ev.currentTarget.pause();
              }
              return;
            }
            setLoading(false);
            setPlaying(true);
            setPlaybackError(null);
            claimExclusivePlayback(ownerRef.current!, () => {
              invalidatePlaybackIntent(true);
            });
          }}
          onPause={() => {
            if (!pendingAutoPlayRef.current) {
              playAttemptRef.current += 1;
              playbackIntentRef.current = false;
            }
            setLoading(false);
            setPlaying(false);
            releaseExclusivePlayback(ownerRef.current!);
          }}
          onEnded={() => {
            invalidatePlaybackIntent(false);
            releaseExclusivePlayback(ownerRef.current!);
          }}
          onError={(ev) => {
            const el = ev.currentTarget;
            const code = el.error?.code;
            const hadIntent = playbackIntentRef.current;
            if (code === 4 && hadIntent && triggerReactiveCafFallback()) {
              return;
            }
            if (!hadIntent) {
              console.warn("[VoicePlayer] late audio error ignored after pause/takeover", {
                src: activeSrc,
                errorCode: code ?? null,
                errorMessage: el.error?.message ?? "",
                usingCafFallback: useCafFallback,
                fromBackup,
              });
              return;
            }
            console.warn("[VoicePlayer] audio error event", {
              src: activeSrc,
              errorCode: code ?? null,
              errorMessage: el.error?.message ?? "",
              usingCafFallback: useCafFallback,
              fromBackup,
            });
            invalidatePlaybackIntent(false);
            releaseExclusivePlayback(ownerRef.current!);
            setPlaybackError(classifyPlaybackErrorKind("", code));
          }}
          className="sr-only"
        />
      )}

      {playbackError && (
        <div
          role="status"
          data-testid={messageID ? `voice-error-${messageID}` : "voice-error"}
          className="flex flex-wrap items-center gap-2 rounded-control border border-warning/40 bg-warning-soft px-2.5 py-1.5 text-xs text-warning"
        >
          <mk-icon name="triangle-alert" size={12} className="shrink-0" />
          <span>{playbackErrorText}</span>
          <button
            type="button"
            data-testid={messageID ? `voice-retry-${messageID}` : "voice-retry"}
            onClick={handleRetryPlay}
            className="inline-flex h-5 items-center rounded border border-warning/40 bg-background px-1.5 text-[11px] font-medium text-foreground hover:bg-hover"
          >
            {copy.dialogRetry}
          </button>
        </div>
      )}

      {effectiveTranscript && expanded && (
        <p
          data-testid="voice-transcript"
          className="m-0 w-full max-w-[560px] pl-0.5 text-sm leading-[1.6] text-muted-foreground"
        >
          {effectiveTranscript}
        </p>
      )}

      {effectiveTranscript && typeof state.trialRemaining === "number" && (
        <div
          data-testid={messageID ? `msg-transcribe-trials-${messageID}` : "msg-transcribe-trials"}
          className="tabular text-[11px] text-muted-foreground"
        >
          {copy.transcribeTrialRemaining(state.trialRemaining)}
        </div>
      )}

      {!effectiveTranscript && (state.status === "submitting" || state.status === "pending") && (
        <div
          role="status"
          data-testid={messageID ? `msg-transcribe-pending-${messageID}` : "msg-transcribe-pending"}
          className="inline-flex items-center gap-1.5 self-start rounded-control border border-border-subtle bg-muted/60 px-2 py-1 text-xs text-muted-foreground"
        >
          <mk-icon name="loader-circle" size={12} className="shrink-0 animate-spin" />
          <span>{copy.transcribePending}</span>
        </div>
      )}

      {!effectiveTranscript && state.status === "error" && (
        <div
          role="status"
          data-testid={messageID ? `msg-transcribe-error-${messageID}` : "msg-transcribe-error"}
          className="flex flex-wrap items-center gap-2 rounded-control border border-warning/40 bg-warning-soft px-2.5 py-1.5 text-xs text-warning"
        >
          <span>{errorMessage}</span>
          {state.errorKind === "generic" && allowTranscribe && (
            <button
              type="button"
              data-testid={messageID ? `msg-transcribe-retry-${messageID}` : "msg-transcribe-retry"}
              onClick={() => void handleTranscribe()}
              className="inline-flex h-5 items-center rounded border border-warning/40 bg-background px-1.5 text-[11px] font-medium text-foreground hover:bg-hover"
            >
              {copy.dialogRetry}
            </button>
          )}
        </div>
      )}
    </div>
  );
}

export function VideoNoteBubble({
  media,
  hasSpoiler,
  transcript,
  sessionID,
  messageID,
  canTranscribe = false,
}: {
  media: MkMediaItem;
  hasSpoiler: boolean;
  transcript?: string;
  sessionID?: string;
  messageID?: string;
  canTranscribe?: boolean;
}) {
  const { locale } = useHostContext();
  const copy = getCopy(locale);
  const videoRef = useRef<HTMLVideoElement>(null);
  const ownerRef = useRef<symbol | null>(null);
  if (!ownerRef.current) {
    ownerRef.current = Symbol("video-note");
  }
  const playAttemptRef = useRef(0);
  const playbackIntentRef = useRef(false);
  const [revealed, setRevealed] = useState(!hasSpoiler);
  const [playing, setPlaying] = useState(false);
  const [muted, setMuted] = useState(false);
  const [progress, setProgress] = useState(0);
  const [hasError, setHasError] = useState(false);
  const src = resolveMediaUrl(media.url);
  const poster = resolveMediaUrl(media.thumbnail);

  const invalidatePlaybackIntent = (pauseElement: boolean) => {
    playAttemptRef.current += 1;
    playbackIntentRef.current = false;
    setPlaying(false);
    if (pauseElement) {
      const current = videoRef.current;
      if (current && !current.paused) {
        current.pause();
      }
    }
  };

  useEffect(() => {
    playAttemptRef.current += 1;
    playbackIntentRef.current = false;
    setPlaying(false);
    setProgress(0);
    setHasError(false);
  }, [media.url]);

  useEffect(() => {
    const owner = ownerRef.current!;
    const el = videoRef.current;
    return () => {
      playAttemptRef.current += 1;
      playbackIntentRef.current = false;
      releaseExclusivePlayback(owner);
      if (el && !el.paused) {
        el.pause();
      }
    };
  }, []);

  const togglePlay = () => {
    const el = videoRef.current;
    if (!el || !src) return;
    if (!el.paused || playing) {
      invalidatePlaybackIntent(false);
      releaseExclusivePlayback(ownerRef.current!);
      el.pause();
      return;
    }
    const attempt = ++playAttemptRef.current;
    playbackIntentRef.current = true;
    setHasError(false);
    claimExclusivePlayback(ownerRef.current!, () => {
      invalidatePlaybackIntent(true);
    });
    let playResult: Promise<void> | undefined;
    try {
      playResult = el.play();
    } catch (err) {
      if (attempt !== playAttemptRef.current || !playbackIntentRef.current) return;
      const errName = extractPlayErrorName(err);
      if (errName === "AbortError") return;
      console.warn("[VideoNoteBubble] video.play() threw", {
        src,
        errorCode: el.error?.code ?? null,
        errorName: errName,
        errorMessage: err instanceof Error ? err.message : String(err),
      });
      invalidatePlaybackIntent(false);
      releaseExclusivePlayback(ownerRef.current!);
      setHasError(true);
      return;
    }
    if (playResult && typeof playResult.then === "function") {
      void playResult.then(
        () => {
          if (attempt !== playAttemptRef.current) {
            if (!playbackIntentRef.current && !el.paused) {
              el.pause();
            }
            return;
          }
          if (!playbackIntentRef.current && !el.paused) {
            el.pause();
          }
        },
        (err: unknown) => {
          if (attempt !== playAttemptRef.current || !playbackIntentRef.current) return;
          const errName = extractPlayErrorName(err);
          if (errName === "AbortError") return;
          console.warn("[VideoNoteBubble] video.play() rejected", {
            src,
            errorCode: el.error?.code ?? null,
            errorName: errName,
            errorMessage: err instanceof Error ? err.message : String(err),
          });
          invalidatePlaybackIntent(false);
          releaseExclusivePlayback(ownerRef.current!);
          setHasError(true);
        },
      );
    }
  };

  const toggleMute = (ev: React.MouseEvent<HTMLButtonElement>) => {
    ev.stopPropagation();
    const nextMuted = !muted;
    setMuted(nextMuted);
    if (videoRef.current) {
      videoRef.current.muted = nextMuted;
    }
  };

  const ringRadius = 85;
  const ringCircumference = 2 * Math.PI * ringRadius;
  const ringOffset = ringCircumference * (1 - Math.max(0, Math.min(1, progress)));

  return (
    <div className="flex flex-col items-start gap-1.5">
      <div
        data-testid="video-note"
        className="group/vnote relative size-44 overflow-hidden rounded-full border border-border bg-muted"
      >
        {src ? (
          <>
            <video
              ref={videoRef}
              src={src}
              poster={poster}
              muted={muted}
              preload="none"
              playsInline
              onPlay={(ev) => {
                if (!playbackIntentRef.current) {
                  if (!ev.currentTarget.paused) {
                    ev.currentTarget.pause();
                  }
                  return;
                }
                setPlaying(true);
                setHasError(false);
                claimExclusivePlayback(ownerRef.current!, () => {
                  invalidatePlaybackIntent(true);
                });
              }}
              onPause={() => {
                invalidatePlaybackIntent(false);
                releaseExclusivePlayback(ownerRef.current!);
              }}
              onEnded={() => {
                invalidatePlaybackIntent(false);
                setProgress(0);
                releaseExclusivePlayback(ownerRef.current!);
              }}
              onTimeUpdate={(ev) => {
                const el = ev.currentTarget;
                if (el.duration && Number.isFinite(el.duration) && el.duration > 0) {
                  setProgress(el.currentTime / el.duration);
                }
              }}
              onError={(ev) => {
                const el = ev.currentTarget;
                if (!playbackIntentRef.current) return;
                console.warn("[VideoNoteBubble] video error event", {
                  src,
                  errorCode: el.error?.code ?? null,
                  errorMessage: el.error?.message ?? "",
                });
                invalidatePlaybackIntent(false);
                releaseExclusivePlayback(ownerRef.current!);
                setHasError(true);
              }}
              className="size-full object-cover"
            />
            {progress > 0 && (
              <svg
                aria-hidden="true"
                viewBox="0 0 176 176"
                className="pointer-events-none absolute inset-0 size-full -rotate-90"
              >
                <circle
                  cx="88"
                  cy="88"
                  r={ringRadius}
                  fill="none"
                  stroke="var(--tg-brand)"
                  strokeWidth="3"
                  strokeDasharray={ringCircumference}
                  strokeDashoffset={ringOffset}
                />
              </svg>
            )}
            <button
              type="button"
              data-testid="video-note-play-btn"
              aria-label={playing ? copy.videoNotePauseLabel : copy.videoNotePlayLabel}
              onClick={togglePlay}
              className="absolute inset-0 flex items-center justify-center border-0 bg-transparent p-0"
            >
              <span
                aria-hidden="true"
                className={`tg-media-overlay-chip inline-flex size-9 items-center justify-center rounded-full shadow-sm transition-opacity ${
                  playing ? "opacity-0 group-hover/vnote:opacity-90" : "opacity-95"
                }`}
              >
                <mk-icon name={playing ? "pause" : "play"} size={16} />
              </span>
            </button>
            <button
              type="button"
              data-testid="video-note-mute-btn"
              aria-label={muted ? copy.videoNoteUnmuteLabel : copy.videoNoteMuteLabel}
              aria-pressed={muted}
              onClick={toggleMute}
              className="tg-media-overlay-chip absolute bottom-2.5 right-6 z-10 inline-flex size-6 items-center justify-center rounded-full transition-opacity hover:opacity-100"
            >
              <mk-icon name={muted ? "volume-x" : "volume-2"} size={12} />
            </button>
            {typeof media.durationMs === "number" && media.durationMs > 0 && (
              <span
                data-testid="video-note-duration"
                className="tg-media-overlay-chip tabular pointer-events-none absolute bottom-2.5 left-6 z-10 rounded-full px-1.5 py-0.5 text-[10px] font-medium leading-none"
              >
                {formatDurationMs(media.durationMs)}
              </span>
            )}
          </>
        ) : (
          <div className="flex size-full items-center justify-center text-xs text-muted-foreground">
            <mk-icon name="film" size={20} />
          </div>
        )}
        <MediaSpoilerOverlay
          revealed={revealed}
          onReveal={() => setRevealed(true)}
          label={copy.mediaSpoilerLabel}
        />
      </div>
      {hasError && (
        <div
          role="status"
          data-testid="video-note-error"
          className="flex items-center gap-2 rounded-control border border-warning/40 bg-warning-soft px-2 py-1 text-xs text-warning"
        >
          <span>{copy.videoNoteErrGeneric}</span>
          <button
            type="button"
            onClick={togglePlay}
            className="inline-flex h-5 items-center rounded border border-warning/40 bg-background px-1.5 text-[11px] font-medium text-foreground hover:bg-hover"
          >
            {copy.dialogRetry}
          </button>
        </div>
      )}
      <VoiceTranscribeControls
        sessionID={sessionID}
        messageID={messageID}
        transcript={transcript}
        canTranscribe={canTranscribe}
      />
    </div>
  );
}

type VisualMediaKind =
  | "video_sticker"
  | "lottie_sticker"
  | "static_sticker"
  | "gif_video"
  | "gif_image"
  | "video"
  | "image";

function classifyVisualMedia(media: MkMediaItem, isAnimation?: boolean): VisualMediaKind {
  const type = (media.type || "").toLowerCase();
  const mime = (media.mimeType || "").toLowerCase();
  const name = (media.name || "").toLowerCase();
  const url = (media.url || "").toLowerCase();

  if (type === "sticker") {
    if (mime.startsWith("video/") || /\.webm(\?|#|$)/i.test(url) || name.endsWith(".webm")) {
      return "video_sticker";
    }
    if (
      mime === "application/x-tgsticker" ||
      /\.tgs(\?|#|$)/i.test(url) ||
      name.endsWith(".tgs")
    ) {
      return "lottie_sticker";
    }
    return "static_sticker";
  }

  if (isAnimation) {
    if (mime === "image/gif" || /\.gif(\?|#|$)/i.test(url) || name.endsWith(".gif")) {
      return "gif_image";
    }
    return "gif_video";
  }

  if (type === "video" || mime.startsWith("video/")) {
    return "video";
  }

  return "image";
}

function fitMediaDimensions(
  width: number | undefined,
  height: number | undefined,
  maxWidth: number,
  maxHeight: number,
): { width: number; height: number; aspectRatio: string } | undefined {
  if (!width || !height || width <= 0 || height <= 0) return undefined;
  const scale = Math.min(1, maxWidth / width, maxHeight / height);
  return {
    width: Math.max(48, Math.round(width * scale)),
    height: Math.max(48, Math.round(height * scale)),
    aspectRatio: `${width} / ${height}`,
  };
}

function isImageDocument(media: MkMediaItem): boolean {
  const mime = (media.mimeType || "").toLowerCase();
  return mime.startsWith("image/");
}

function FileAttachmentCard({
  media,
  preview,
  fromBackup,
  onOpenLightbox,
}: {
  media: MkMediaItem;
  preview?: TelegramMediaPreview;
  fromBackup: boolean;
  onOpenLightbox: (lightboxItems: MkLightboxItem[], startIndex: number) => void;
}) {
  const isImageDoc = isImageDocument(media);
  const fullUrl = resolveMediaUrl(media.url);
  const thumbUrl = !fromBackup && preview?.thumb ? resolveMediaUrl(preview.thumb) : undefined;
  const strippedDataUrl = useMemo(
    () => expandStrippedThumbToDataUrl(preview?.stripped),
    [preview?.stripped],
  );
  const [thumbFailed, setThumbFailed] = useState(false);
  const [previewFailed, setPreviewFailed] = useState(false);

  useEffect(() => {
    setThumbFailed(false);
    setPreviewFailed(false);
  }, [media.url, preview?.thumb, fromBackup]);

  const effectivePreviewUrl = !thumbFailed && thumbUrl ? thumbUrl : fullUrl;

  if (isImageDoc && (effectivePreviewUrl || strippedDataUrl)) {
    const rawPreviewSrc =
      !fromBackup && preview?.thumb && resolveMediaUrl(preview.thumb) && preview.thumb !== media.url
        ? preview.thumb
        : undefined;

    return (
      <div
        data-testid="file-attachment-card"
        className="flex w-full max-w-[400px] items-center gap-2.5 rounded-card border border-border bg-card p-2 text-left"
      >
        <button
          type="button"
          data-testid="file-image-preview-btn"
          aria-label={media.name || "Preview image file"}
          onClick={() => {
            if (!media.url || !fullUrl) return;
            onOpenLightbox(
              [
                {
                  src: media.url,
                  kind: "image",
                  alt: media.name || "",
                  name: media.name,
                  ...(rawPreviewSrc ? { previewSrc: rawPreviewSrc } : {}),
                  width: media.width,
                  height: media.height,
                },
              ],
              0,
            );
          }}
          className="relative size-12 shrink-0 cursor-zoom-in overflow-hidden rounded-control border border-border-subtle bg-muted p-0"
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
          {effectivePreviewUrl && !previewFailed ? (
            <img
              src={effectivePreviewUrl}
              alt={media.name || "Image file"}
              loading="lazy"
              onError={() => {
                if (!thumbFailed && thumbUrl && fullUrl && thumbUrl !== fullUrl) {
                  setThumbFailed(true);
                  return;
                }
                setPreviewFailed(true);
              }}
              className="relative size-full object-cover"
            />
          ) : (
            <span className="relative flex size-full items-center justify-center text-muted-foreground">
              <mk-icon name="image" size={16} />
            </span>
          )}
        </button>
        <div className="min-w-0 flex-1">
          <div className="truncate text-sm font-medium text-foreground">
            {media.name || "File"}
          </div>
          <div className="tabular text-xs text-muted-foreground">
            {formatBytes(media.size)}
            {media.mimeType ? ` · ${media.mimeType}` : ""}
          </div>
        </div>
        <button
          type="button"
          aria-label={media.name || "Download file"}
          onClick={() =>
            void saveFile({
              ref: media.url,
              name: media.name || "attachment",
            })
          }
          className="inline-flex size-8 shrink-0 items-center justify-center rounded-control text-muted-foreground transition-colors hover:bg-hover hover:text-foreground"
        >
          <mk-icon name="download" size={15} />
        </button>
      </div>
    );
  }

  return (
    <button
      type="button"
      data-testid="file-attachment-card"
      onClick={() =>
        void saveFile({
          ref: media.url,
          name: media.name || "attachment",
        })
      }
      className="flex w-full max-w-[400px] items-center gap-2.5 rounded-card border border-border bg-card px-3 py-2 text-left transition-colors hover:bg-hover"
    >
      <mk-icon name="file-text" size={18} className="shrink-0 text-muted-foreground" />
      <div className="min-w-0 flex-1">
        <div className="truncate text-sm font-medium text-foreground">
          {media.name || "File"}
        </div>
        <div className="tabular text-xs text-muted-foreground">
          {formatBytes(media.size)}
          {media.mimeType ? ` · ${media.mimeType}` : ""}
        </div>
      </div>
      <mk-icon name="download" size={15} className="shrink-0 text-muted-foreground" />
    </button>
  );
}

export function AlbumMediaGrid({
  items,
  isVideoNote,
  isAnimation,
  stickerAlt,
  waveform,
  voiceCafRef,
  fromBackup = false,
  transcript,
  sessionID,
  messageID,
  canTranscribe = false,
  onOpenLightbox,
}: {
  items: ReadonlyArray<{
    messageID: string;
    media: MkMediaItem;
    hasSpoiler: boolean;
    preview?: TelegramMediaPreview;
  }>;
  isVideoNote?: boolean;
  isAnimation?: boolean;
  stickerAlt?: string;
  waveform?: readonly number[];
  voiceCafRef?: string;
  fromBackup?: boolean;
  transcript?: string;
  sessionID?: string;
  messageID?: string;
  canTranscribe?: boolean;
  onOpenLightbox: (lightboxItems: MkLightboxItem[], startIndex: number) => void;
}) {
  const { locale } = useHostContext();
  const copy = getCopy(locale);
  const [revealedMap, setRevealedMap] = useState<Record<number, boolean>>({});

  if (items.length === 0) return null;

  if (items.length === 1) {
    const single = items[0];
    const kind = single.media.type;
    if (kind === "voice" || kind === "audio") {
      return (
        <VoicePlayer
          media={single.media}
          waveform={waveform}
          voiceCafRef={voiceCafRef}
          fromBackup={fromBackup}
          transcript={transcript}
          sessionID={sessionID}
          messageID={messageID || single.messageID}
          canTranscribe={canTranscribe}
          isVoice={kind === "voice"}
        />
      );
    }
    if (kind === "video" && isVideoNote) {
      return (
        <VideoNoteBubble
          media={single.media}
          hasSpoiler={single.hasSpoiler}
          transcript={transcript}
          sessionID={sessionID}
          messageID={messageID || single.messageID}
          canTranscribe={canTranscribe}
        />
      );
    }
    if (kind === "file") {
      return (
        <FileAttachmentCard
          media={single.media}
          preview={single.preview}
          fromBackup={fromBackup}
          onOpenLightbox={onOpenLightbox}
        />
      );
    }
  }

  const visualItems = items.filter((item) => {
    const t = item.media.type;
    return t === "image" || t === "video" || t === "sticker" || !t;
  });
  const fileItems = items.filter((item) => item.media.type === "file");

  const lightboxIndexByVisualIdx = new Map<number, number>();
  const lightboxItems: MkLightboxItem[] = [];
  visualItems.forEach((entry, idx) => {
    const mediaKind = classifyVisualMedia(entry.media, isAnimation);
    if (mediaKind === "lottie_sticker") {
      // Never feed .tgs into <mk-lightbox> as an image; only allow thumbnail preview if valid.
      if (entry.media.thumbnail && resolveMediaUrl(entry.media.thumbnail)) {
        lightboxIndexByVisualIdx.set(idx, lightboxItems.length);
        lightboxItems.push({
          src: entry.media.thumbnail,
          kind: "image",
          alt: stickerAlt || entry.media.name || "",
          name: entry.media.name,
          width: entry.media.width,
          height: entry.media.height,
        });
      }
      return;
    }
    // Validate via resolveMediaUrl (rejecting unsafe schemes/traversal), but pass raw media:// ref
    // to <mk-lightbox> because MorningKit's resolveMediaSource() resolves media:// internally (including mygo:// on desktop).
    if (!entry.media.url || !resolveMediaUrl(entry.media.url)) return;
    const poster =
      entry.media.thumbnail && resolveMediaUrl(entry.media.thumbnail)
        ? entry.media.thumbnail
        : undefined;
    const isVideoLightbox =
      mediaKind === "video" || mediaKind === "gif_video" || mediaKind === "video_sticker";
    const isLoopingAnimation = mediaKind === "gif_video" || mediaKind === "video_sticker";
    const rawPreviewSrc =
      !isVideoLightbox &&
      !fromBackup &&
      entry.preview?.thumb &&
      resolveMediaUrl(entry.preview.thumb) &&
      entry.preview.thumb !== entry.media.url
        ? entry.preview.thumb
        : undefined;
    lightboxIndexByVisualIdx.set(idx, lightboxItems.length);
    lightboxItems.push({
      src: entry.media.url,
      kind: isVideoLightbox ? "video" : "image",
      alt: entry.media.name || "",
      name: entry.media.name,
      poster,
      ...(rawPreviewSrc ? { previewSrc: rawPreviewSrc } : {}),
      ...(isLoopingAnimation ? { loop: true, muted: true } : {}),
      width: entry.media.width,
      height: entry.media.height,
    });
  });

  const isSingleVisual = visualItems.length === 1;
  const singleKind = isSingleVisual ? classifyVisualMedia(visualItems[0].media, isAnimation) : undefined;
  const isSingleSticker =
    singleKind === "video_sticker" ||
    singleKind === "lottie_sticker" ||
    singleKind === "static_sticker";
  const isSingleGif = singleKind === "gif_video" || singleKind === "gif_image";

  const containerClass = isSingleVisual
    ? isSingleSticker
      ? "inline-flex bg-transparent"
      : isSingleGif
        ? "inline-flex max-w-[280px] overflow-hidden rounded-card bg-transparent"
        : "inline-flex max-w-[360px] overflow-hidden rounded-card bg-muted/40"
    : visualItems.length === 2
      ? "grid w-full max-w-[460px] grid-cols-2 gap-[3px] overflow-hidden rounded-card bg-muted"
      : visualItems.length === 3
        ? "grid w-full max-w-[460px] grid-cols-[2fr_1fr] gap-[3px] overflow-hidden rounded-card bg-muted"
        : "grid w-full max-w-[460px] grid-cols-2 gap-[3px] overflow-hidden rounded-card bg-muted";

  return (
    <div className="flex w-full flex-col items-start gap-2">
      {visualItems.length > 0 && (
        <div
          data-testid={visualItems.length > 1 ? "album-grid" : "single-media"}
          className={containerClass}
        >
          {visualItems.map((entry, idx) => {
            const src = resolveMediaUrl(entry.media.url);
            const thumbSrc =
              !fromBackup && entry.preview?.thumb
                ? resolveMediaUrl(entry.preview.thumb)
                : undefined;
            const poster = resolveMediaUrl(entry.media.thumbnail);
            const mediaKind = classifyVisualMedia(entry.media, isAnimation);
            const revealed = !entry.hasSpoiler || Boolean(revealedMap[idx]);
            const isThreeHero = visualItems.length === 3 && idx === 0;
            const lbIdx = lightboxIndexByVisualIdx.get(idx);
            return (
              <AlbumVisualTile
                key={`${entry.messageID}-${idx}`}
                src={src}
                thumbSrc={thumbSrc}
                strippedBase64={entry.preview?.stripped}
                poster={poster}
                mediaKind={mediaKind}
                isSingle={isSingleVisual}
                width={entry.media.width}
                height={entry.media.height}
                durationMs={entry.media.durationMs}
                fileSize={entry.media.size}
                fileName={entry.media.name}
                stickerAlt={stickerAlt}
                animatedStickerLabel={copy.animatedStickerLabel}
                videoFallbackLabel={copy.videoPlayFallbackLabel}
                alt={entry.media.name || ""}
                ariaLabel={entry.media.name || `Preview media ${idx + 1}`}
                revealed={revealed}
                isThreeHero={isThreeHero}
                spoilerLabel={copy.mediaSpoilerLabel}
                unavailableLabel={copy.mediaImageUnavailable}
                retryLabel={copy.mediaImageRetry}
                onReveal={() => setRevealedMap((prev) => ({ ...prev, [idx]: true }))}
                onClickTile={() => {
                  if (!revealed) {
                    setRevealedMap((prev) => ({ ...prev, [idx]: true }));
                    return;
                  }
                  if (lbIdx !== undefined && lightboxItems.length > 0) {
                    onOpenLightbox(lightboxItems, lbIdx);
                  }
                }}
              />
            );
          })}
        </div>
      )}

      {fileItems.map((entry, idx) => (
        <FileAttachmentCard
          key={`file-${entry.messageID}-${idx}`}
          media={entry.media}
          preview={entry.preview}
          fromBackup={fromBackup}
          onOpenLightbox={onOpenLightbox}
        />
      ))}
    </div>
  );
}

function AlbumVisualTile({
  src,
  thumbSrc,
  strippedBase64,
  poster,
  mediaKind,
  isSingle,
  width,
  height,
  durationMs,
  fileSize,
  fileName,
  stickerAlt,
  animatedStickerLabel,
  videoFallbackLabel,
  alt,
  ariaLabel,
  revealed,
  isThreeHero,
  spoilerLabel,
  unavailableLabel,
  retryLabel,
  onReveal,
  onClickTile,
}: {
  src?: string;
  thumbSrc?: string;
  strippedBase64?: string;
  poster?: string;
  mediaKind: VisualMediaKind;
  isSingle: boolean;
  width?: number;
  height?: number;
  durationMs?: number;
  fileSize?: number;
  fileName?: string;
  stickerAlt?: string;
  animatedStickerLabel: string;
  videoFallbackLabel: string;
  alt: string;
  ariaLabel: string;
  revealed: boolean;
  isThreeHero: boolean;
  spoilerLabel: string;
  unavailableLabel: string;
  retryLabel: string;
  onReveal: () => void;
  onClickTile: () => void;
}) {
  const imgRef = useRef<HTMLImageElement>(null);
  const strippedDataUrl = useMemo(
    () => expandStrippedThumbToDataUrl(strippedBase64),
    [strippedBase64],
  );
  const [thumbFailed, setThumbFailed] = useState(false);
  const [posterFailed, setPosterFailed] = useState(false);

  const isVideoElement = mediaKind === "gif_video" || mediaKind === "video_sticker";
  const effectiveImgSrc =
    mediaKind === "lottie_sticker"
      ? poster
      : mediaKind === "video"
        ? posterFailed
          ? undefined
          : poster
        : mediaKind === "image"
          ? !thumbFailed && thumbSrc
            ? thumbSrc
            : src
          : src;

  const [status, setStatus] = useState<"loading" | "loaded" | "error">(() =>
    effectiveImgSrc ? "loading" : "error",
  );
  const [retrySeq, setRetrySeq] = useState(0);

  useEffect(() => {
    setThumbFailed(false);
    setPosterFailed(false);
  }, [src, thumbSrc, poster]);

  useEffect(() => {
    if (isVideoElement) return;
    if (!effectiveImgSrc) {
      setStatus("error");
      return;
    }
    const el = imgRef.current;
    if (el && el.complete && el.naturalWidth > 0) {
      setStatus("loaded");
    } else {
      setStatus("loading");
    }
  }, [effectiveImgSrc, isVideoElement, retrySeq]);

  const handleImageError = () => {
    if (mediaKind === "image" && !thumbFailed && thumbSrc && src && thumbSrc !== src) {
      setThumbFailed(true);
      setStatus("loading");
      return;
    }
    setStatus("error");
  };

  // Explicit bounded dimensions for stickers (M-7: prevent reflow/jump while loading)
  const stickerFitted = fitMediaDimensions(width, height, 180, 180) ?? {
    width: 160,
    height: 160,
    aspectRatio: "1 / 1",
  };

  // Explicit bounded dimensions for GIFs (M-7: prevent reflow/jump while loading)
  const gifFitted = fitMediaDimensions(width, height, 280, 260) ?? {
    width: 240,
    height: 180,
    aspectRatio: "4 / 3",
  };

  // 1. Video sticker (.webm): transparent background, autoplay loop muted playsInline, max 180x180
  if (mediaKind === "video_sticker") {
    if (!src) {
      return (
        <div
          data-testid="sticker-lottie-fallback"
          className="inline-flex flex-col items-center justify-center gap-1 rounded-card border border-border-subtle bg-card/60 px-4 py-3 text-center"
        >
          <span className="text-5xl leading-none">{stickerAlt || "✨"}</span>
          <span className="text-[11px] text-muted-foreground">{animatedStickerLabel}</span>
        </div>
      );
    }
    return (
      <div
        data-testid="media-sticker-box"
        style={{ aspectRatio: stickerFitted.aspectRatio, width: `${stickerFitted.width}px` }}
        className="relative inline-flex max-h-[180px] max-w-[180px] overflow-hidden bg-transparent"
      >
        <button
          type="button"
          onClick={onClickTile}
          aria-label={ariaLabel}
          className="block size-full cursor-zoom-in border-0 bg-transparent p-0"
        >
          <video
            src={src}
            poster={poster}
            autoPlay
            loop
            muted
            playsInline
            preload="metadata"
            className="block size-full max-h-[180px] max-w-[180px] object-contain"
          />
        </button>
        <MediaSpoilerOverlay revealed={revealed} onReveal={onReveal} label={spoilerLabel} />
      </div>
    );
  }

  // 2. Lottie animated sticker (.tgs): render backend thumbnail if available, else graceful emoji card
  if (mediaKind === "lottie_sticker") {
    const showLottieThumb = Boolean(poster) && status !== "error";
    if (!showLottieThumb) {
      return (
        <div
          data-testid="sticker-lottie-fallback"
          className="inline-flex flex-col items-center justify-center gap-1 rounded-card border border-border-subtle bg-card/60 px-4 py-3 text-center"
        >
          <span className="text-5xl leading-none">{stickerAlt || "✨"}</span>
          <span className="text-[11px] text-muted-foreground">{animatedStickerLabel}</span>
        </div>
      );
    }
    return (
      <div
        data-testid="media-sticker-box"
        style={{ aspectRatio: stickerFitted.aspectRatio, width: `${stickerFitted.width}px` }}
        className="relative inline-flex max-h-[180px] max-w-[180px] overflow-hidden bg-transparent"
      >
        <button
          type="button"
          onClick={onClickTile}
          aria-label={ariaLabel}
          className="block size-full cursor-zoom-in border-0 bg-transparent p-0"
        >
          <img
            ref={imgRef}
            src={poster}
            alt={stickerAlt || alt}
            loading="lazy"
            onLoad={() => setStatus("loaded")}
            onError={() => setStatus("error")}
            className="block size-full max-h-[180px] max-w-[180px] object-contain"
          />
        </button>
        <MediaSpoilerOverlay revealed={revealed} onReveal={onReveal} label={spoilerLabel} />
      </div>
    );
  }

  // 3. Static sticker (.webp): transparent background, no 16:11 crop, max 180x180 object-contain
  if (mediaKind === "static_sticker") {
    const showError = !src || status === "error";
    return (
      <div
        data-testid="media-sticker-box"
        style={{ aspectRatio: stickerFitted.aspectRatio, width: `${stickerFitted.width}px` }}
        className="relative inline-flex max-h-[180px] max-w-[180px] overflow-hidden bg-transparent"
      >
        <button
          type="button"
          onClick={onClickTile}
          aria-label={ariaLabel}
          className="block size-full cursor-zoom-in border-0 bg-transparent p-0"
        >
          {src && !showError ? (
            <img
              key={retrySeq}
              ref={imgRef}
              src={src}
              alt={stickerAlt || alt}
              loading="lazy"
              onLoad={() => setStatus("loaded")}
              onError={() => setStatus("error")}
              className="block size-full max-h-[180px] max-w-[180px] object-contain"
            />
          ) : (
            <span
              data-testid="sticker-lottie-fallback"
              className="inline-flex size-full flex-col items-center justify-center gap-1 rounded-card border border-border-subtle bg-card/60 px-4 py-3 text-center"
            >
              <span className="text-5xl leading-none">{stickerAlt || "✨"}</span>
            </span>
          )}
        </button>
        <MediaSpoilerOverlay revealed={revealed} onReveal={onReveal} label={spoilerLabel} />
      </div>
    );
  }

  // 4. GIF animation (video/mp4 or image/gif): autoPlay loop muted playsInline + bottom-right GIF badge + reserved aspect ratio
  if (mediaKind === "gif_video" || mediaKind === "gif_image") {
    return (
      <div
        data-testid="media-gif-box"
        style={{ aspectRatio: gifFitted.aspectRatio, width: `${gifFitted.width}px` }}
        className="relative inline-flex max-h-[260px] max-w-[280px] overflow-hidden rounded-card bg-muted/40"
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
        <button
          type="button"
          onClick={onClickTile}
          aria-label={ariaLabel}
          className="relative block size-full cursor-zoom-in border-0 bg-transparent p-0"
        >
          {mediaKind === "gif_video" && src ? (
            <video
              src={src}
              poster={poster}
              autoPlay
              loop
              muted
              playsInline
              preload="metadata"
              className="block size-full max-h-[260px] max-w-[280px] w-auto object-contain"
            />
          ) : src ? (
            <img
              ref={imgRef}
              src={src}
              alt={alt}
              loading="lazy"
              onLoad={() => setStatus("loaded")}
              onError={() => setStatus("error")}
              className="block size-full max-h-[260px] max-w-[280px] w-auto object-contain"
            />
          ) : null}
        </button>
        <span
          data-testid="media-gif-badge"
          className="tg-media-overlay-chip pointer-events-none absolute bottom-2 right-2 rounded px-1.5 py-0.5 text-[10px] font-semibold leading-none tracking-wide"
        >
          GIF
        </span>
        <MediaSpoilerOverlay revealed={revealed} onReveal={onReveal} label={spoilerLabel} />
      </div>
    );
  }

  // 5. Regular video (single or album): STATIC <img> poster OR clean dark/neutral info card — ZERO <video> DOM nodes! (M-6, S-8)
  if (mediaKind === "video") {
    const fitted = isSingle
      ? fitMediaDimensions(width, height, 360, 320) ?? {
          width: 300,
          height: 180,
          aspectRatio: "16 / 10",
        }
      : undefined;
    const hasPosterImg = Boolean(poster && !posterFailed);
    const metaParts: string[] = [];
    if (typeof durationMs === "number" && durationMs > 0) {
      metaParts.push(formatDurationMs(durationMs));
    }
    if (typeof fileSize === "number" && fileSize > 0) {
      metaParts.push(formatBytes(fileSize));
    }
    const videoTitle = fileName?.trim() || videoFallbackLabel;

    return (
      <div
        style={fitted ? { aspectRatio: fitted.aspectRatio, width: `${fitted.width}px` } : undefined}
        className={
          isSingle
            ? "relative max-h-[320px] max-w-[360px] min-h-36 min-w-44 overflow-hidden bg-muted"
            : `relative min-h-36 max-h-80 overflow-hidden bg-muted ${
                isThreeHero ? "row-span-2" : "aspect-[16/11]"
              }`
        }
      >
        <button
          type="button"
          onClick={onClickTile}
          aria-label={ariaLabel}
          className="relative block size-full cursor-zoom-in border-0 bg-transparent p-0 text-left"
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

          {hasPosterImg ? (
            <img
              ref={imgRef}
              src={poster}
              alt={alt || videoTitle}
              loading="lazy"
              onLoad={() => setStatus("loaded")}
              onError={() => setPosterFailed(true)}
              className={
                isSingle
                  ? "relative block size-full max-h-[320px] max-w-[360px] object-cover"
                  : "relative size-full object-cover"
              }
            />
          ) : (
            <div
              data-testid="media-video-fallback-card"
              className="tg-video-fallback-surface relative flex size-full min-h-36 flex-col justify-between p-3 text-foreground"
            >
              <div className="flex items-center gap-1.5 text-xs font-medium text-foreground">
                <mk-icon name="film" size={14} className="shrink-0 opacity-80" />
                <span className="truncate">{videoTitle}</span>
              </div>
              {metaParts.length > 0 && (
                <div className="tabular flex items-center gap-1.5 text-[11px] text-muted-foreground">
                  <span>{metaParts.join(" · ")}</span>
                </div>
              )}
            </div>
          )}

          <span
            data-testid="media-video-play-icon"
            aria-hidden="true"
            className="tg-media-overlay-chip pointer-events-none absolute left-1/2 top-1/2 flex size-10 -translate-x-1/2 -translate-y-1/2 items-center justify-center rounded-full shadow-sm"
          >
            <mk-icon name="play" size={18} />
          </span>

          {hasPosterImg && typeof durationMs === "number" && durationMs > 0 && (
            <span
              data-testid="media-video-duration"
              className="tg-media-overlay-chip tabular pointer-events-none absolute bottom-2 right-2 rounded px-1.5 py-0.5 text-[11px] font-medium leading-none"
            >
              {formatDurationMs(durationMs)}
            </span>
          )}
        </button>
        <MediaSpoilerOverlay revealed={revealed} onReveal={onReveal} label={spoilerLabel} />
      </div>
    );
  }

  const showImageSkeleton = Boolean(effectiveImgSrc) && status === "loading" && !strippedDataUrl;
  const showImageError = !effectiveImgSrc || status === "error";

  // 6. Single regular image: 3-tier loading (stripped backdrop -> medium thumb -> full URL), natural aspect ratio, max-w-[360px] max-h-[320px]
  if (isSingle) {
    const fitted = fitMediaDimensions(width, height, 360, 320);
    const needsFallbackSize = showImageSkeleton || showImageError || Boolean(strippedDataUrl && status === "loading");
    return (
      <div
        style={
          fitted && !showImageError
            ? { aspectRatio: fitted.aspectRatio, width: `${fitted.width}px` }
            : undefined
        }
        className={`relative max-h-[320px] max-w-[360px] overflow-hidden bg-muted/40 ${
          needsFallbackSize && !fitted ? "min-h-36 min-w-48" : ""
        }`}
      >
        <button
          type="button"
          onClick={onClickTile}
          aria-label={ariaLabel}
          className="relative block size-full cursor-zoom-in border-0 bg-transparent p-0"
        >
          {strippedDataUrl && !showImageError && (
            <img
              src={strippedDataUrl}
              alt=""
              aria-hidden="true"
              data-testid="media-stripped-backdrop"
              className="pointer-events-none absolute inset-0 size-full scale-110 object-cover blur-md"
            />
          )}

          {effectiveImgSrc && !showImageError ? (
            <img
              key={`${retrySeq}-${thumbFailed ? "full" : "thumb"}`}
              ref={imgRef}
              src={effectiveImgSrc}
              alt={alt}
              loading="lazy"
              onLoad={() => setStatus("loaded")}
              onError={handleImageError}
              className={`relative block max-h-[320px] max-w-[360px] w-auto h-auto object-contain transition-opacity duration-200 ${
                status === "loaded" ? "opacity-100" : "opacity-0"
              }`}
            />
          ) : null}

          {showImageSkeleton && (
            <span
              data-testid="media-image-skeleton"
              aria-hidden="true"
              className="pointer-events-none absolute inset-0 flex items-center justify-center bg-muted animate-pulse text-muted-foreground/70"
            >
              <mk-icon name="image" size={20} />
            </span>
          )}

          {showImageError && (
            <span
              data-testid="media-image-error"
              className={`flex size-full min-h-36 min-w-48 flex-col items-center justify-center gap-1 bg-muted/80 px-3 text-center text-xs text-muted-foreground ${
                src ? "pb-7" : ""
              }`}
            >
              <mk-icon name="image-off" size={18} className="shrink-0 opacity-80" />
              <span>{unavailableLabel}</span>
            </span>
          )}
        </button>

        {showImageError && src && (
          <button
            type="button"
            data-testid="media-image-retry"
            onClick={(ev) => {
              ev.stopPropagation();
              setThumbFailed(false);
              setRetrySeq((n) => n + 1);
              setStatus("loading");
            }}
            className="absolute bottom-3 left-1/2 z-10 inline-flex h-6 -translate-x-1/2 items-center gap-1 rounded-control border border-border bg-card/90 px-2 text-[11px] font-medium text-foreground shadow-xs transition-colors hover:bg-muted"
          >
            <mk-icon name="rotate-cw" size={11} />
            <span>{retryLabel}</span>
          </button>
        )}

        <MediaSpoilerOverlay revealed={revealed} onReveal={onReveal} label={spoilerLabel} />
      </div>
    );
  }

  // Multi-item album grid tile (2 / 3 / 4+ items): uniform grid with object-cover + 3-tier loading
  return (
    <div
      className={`relative min-h-36 max-h-80 overflow-hidden bg-muted ${
        isThreeHero ? "row-span-2" : "aspect-[16/11]"
      }`}
    >
      <button
        type="button"
        onClick={onClickTile}
        aria-label={ariaLabel}
        className="relative block size-full cursor-zoom-in border-0 bg-transparent p-0"
      >
        {strippedDataUrl && !showImageError && (
          <img
            src={strippedDataUrl}
            alt=""
            aria-hidden="true"
            data-testid="media-stripped-backdrop"
            className="pointer-events-none absolute inset-0 size-full scale-110 object-cover blur-md"
          />
        )}

        {effectiveImgSrc && !showImageError ? (
          <img
            key={`${retrySeq}-${thumbFailed ? "full" : "thumb"}`}
            ref={imgRef}
            src={effectiveImgSrc}
            alt={alt}
            loading="lazy"
            onLoad={() => setStatus("loaded")}
            onError={handleImageError}
            className={`relative size-full object-cover transition-opacity duration-200 ${
              status === "loaded" ? "opacity-100" : "opacity-0"
            }`}
          />
        ) : null}

        {showImageSkeleton && (
          <span
            data-testid="media-image-skeleton"
            aria-hidden="true"
            className="pointer-events-none absolute inset-0 flex items-center justify-center bg-muted animate-pulse text-muted-foreground/70"
          >
            <mk-icon name="image" size={20} />
          </span>
        )}

        {showImageError && (
          <span
            data-testid="media-image-error"
            className={`flex size-full min-h-36 flex-col items-center justify-center gap-1 bg-muted/80 px-3 text-center text-xs text-muted-foreground ${
              src ? "pb-7" : ""
            }`}
          >
            <mk-icon name="image-off" size={18} className="shrink-0 opacity-80" />
            <span>{unavailableLabel}</span>
          </span>
        )}
      </button>

      {showImageError && src && (
        <button
          type="button"
          data-testid="media-image-retry"
          onClick={(ev) => {
            ev.stopPropagation();
            setThumbFailed(false);
            setRetrySeq((n) => n + 1);
            setStatus("loading");
          }}
          className="absolute bottom-3 left-1/2 z-10 inline-flex h-6 -translate-x-1/2 items-center gap-1 rounded-control border border-border bg-card/90 px-2 text-[11px] font-medium text-foreground shadow-xs transition-colors hover:bg-muted"
        >
          <mk-icon name="rotate-cw" size={11} />
          <span>{retryLabel}</span>
        </button>
      )}

      <MediaSpoilerOverlay revealed={revealed} onReveal={onReveal} label={spoilerLabel} />
    </div>
  );
}

export function LinkPreviewCard({
  link,
  onOpenExternal,
}: {
  link?: MessageLinkPreview;
  onOpenExternal: (url: string) => void;
}) {
  const [thumbFailed, setThumbFailed] = useState(false);
  const rawThumb = link?.thumbnail || link?.image;

  useEffect(() => {
    setThumbFailed(false);
  }, [rawThumb]);

  if (!link?.url || !/^https?:\/\//i.test(link.url)) return null;

  const siteLabel = (() => {
    const rawSite = link.source?.trim() || link.siteName?.trim();
    if (rawSite) return rawSite;
    try {
      return new URL(link.url).hostname.replace(/^www\./i, "");
    } catch {
      return "";
    }
  })();

  const resolvedThumb =
    !thumbFailed && rawThumb
      ? /^https?:\/\//i.test(rawThumb)
        ? rawThumb
        : resolveMediaUrl(rawThumb)
      : undefined;

  return (
    <a
      href={link.url}
      data-testid="link-preview-card"
      onClick={(ev) => {
        ev.preventDefault();
        onOpenExternal(link.url!);
      }}
      className="mt-0.5 grid w-full max-w-[520px] grid-cols-[minmax(0,1fr)_auto] items-start gap-3 rounded-card border border-border bg-card px-3 py-2.5 text-left no-underline transition-colors hover:bg-hover"
    >
      <span className="grid min-w-0 content-start gap-0.5">
        {siteLabel && <span className="truncate text-xs text-muted-foreground">{siteLabel}</span>}
        <span className="truncate text-sm font-semibold text-foreground">{link.title || link.url}</span>
        {link.description && (
          <span className="line-clamp-2 text-xs text-muted-foreground">{link.description}</span>
        )}
      </span>
      {resolvedThumb && (
        <img
          src={resolvedThumb}
          alt=""
          loading="lazy"
          onError={() => setThumbFailed(true)}
          className="h-[60px] w-[92px] shrink-0 rounded-[5px] bg-muted object-cover"
        />
      )}
    </a>
  );
}

export function InlineKeyboard({
  rows,
  sessionID,
  messageID,
  accountType,
  readOnly,
}: {
  rows?: readonly (readonly InlineKeyboardButton[])[];
  sessionID: string;
  messageID: string;
  accountType?: AccountType;
  readOnly: boolean;
}) {
  const { locale, openExternal, copyText, toast } = useHostContext();
  const copy = getCopy(locale);
  const [loadingKey, setLoadingKey] = useState<string | null>(null);
  const [feedback, setFeedback] = useState<string | null>(null);

  if (!rows || rows.length === 0) return null;

  const isConfirmedUser = accountType === "user";
  const isBotAccount = accountType === "bot";

  const handleCallbackClick = async (btnKey: string, callbackData: string) => {
    if (!isConfirmedUser || readOnly || loadingKey) return;
    setLoadingKey(btnKey);
    setFeedback(null);
    try {
      const res = await clickCallbackButton({ sessionID, messageID, callbackData });
      if (res.message) {
        setFeedback(res.message);
        void toast.info(res.message);
      }
      if (res.url && /^https?:\/\//i.test(res.url)) {
        void openExternal(res.url);
      }
    } catch (err) {
      const text = err instanceof Error ? err.message : copy.errCallback;
      void toast.error(text);
    } finally {
      setLoadingKey(null);
    }
  };

  return (
    <div className="mt-1 flex w-full max-w-[420px] flex-col gap-1" data-testid="inline-keyboard">
      {rows.map((row, rowIdx) => (
        <div key={rowIdx} className="flex items-center gap-1">
          {row.map((btn, colIdx) => {
            const btnKey = `${rowIdx}-${colIdx}`;

            // SPEC §6.1: In Bot view (or before accountType is confirmed), ALL inline keyboard button
            // kinds are read-only so Bot never triggers URL/copy/callback actions meant for end users.
            if (!isConfirmedUser) {
              return (
                <button
                  key={btnKey}
                  type="button"
                  disabled
                  title={isBotAccount ? copy.botKeyboardNote : undefined}
                  className="tg-surface inline-flex h-[30px] min-w-0 flex-1 cursor-default items-center justify-center gap-1.5 rounded-[6px] border border-border px-3 text-[12.5px] font-medium text-muted-foreground"
                >
                  {btn.kind === "copy_text" && (
                    <mk-icon name="copy" size={12} className="shrink-0 text-muted-foreground" />
                  )}
                  <span className="truncate">{btn.text}</span>
                  {btn.kind === "url" && (
                    <mk-icon name="external-link" size={12} className="shrink-0 text-muted-foreground" />
                  )}
                </button>
              );
            }

            if (btn.kind === "url" && btn.url && /^https?:\/\//i.test(btn.url)) {
              return (
                <a
                  key={btnKey}
                  href={btn.url}
                  onClick={(ev) => {
                    ev.preventDefault();
                    void openExternal(btn.url!);
                  }}
                  className="inline-flex h-[30px] min-w-0 flex-1 items-center justify-center gap-1.5 rounded-[6px] border border-border bg-card px-3 text-[12.5px] font-medium text-foreground no-underline transition-colors hover:bg-muted"
                >
                  <span className="truncate">{btn.text}</span>
                  <mk-icon name="external-link" size={12} className="shrink-0 text-muted-foreground" />
                </a>
              );
            }

            if (btn.kind === "copy_text" && btn.copyText) {
              return (
                <button
                  key={btnKey}
                  type="button"
                  onClick={() => {
                    void copyText(btn.copyText!).then(() => toast.success(copy.copiedToast));
                  }}
                  className="inline-flex h-[30px] min-w-0 flex-1 items-center justify-center gap-1.5 rounded-[6px] border border-border bg-card px-3 text-[12.5px] font-medium text-foreground transition-colors hover:bg-muted"
                >
                  <mk-icon name="copy" size={12} className="shrink-0 text-muted-foreground" />
                  <span className="truncate">{btn.text}</span>
                </button>
              );
            }

            if (btn.kind === "callback") {
              const disabled = readOnly || loadingKey !== null;
              const isLoading = loadingKey === btnKey;
              return (
                <button
                  key={btnKey}
                  type="button"
                  disabled={disabled}
                  onClick={() => void handleCallbackClick(btnKey, btn.callbackData || "")}
                  className="inline-flex h-[30px] min-w-0 flex-1 items-center justify-center gap-1.5 rounded-[6px] border border-border bg-card px-3 text-[12.5px] font-medium text-foreground transition-colors hover:bg-muted disabled:opacity-60"
                >
                  {isLoading && <span className="mk-spinner size-3" aria-hidden="true" />}
                  <span className="truncate">{btn.text}</span>
                </button>
              );
            }

            return (
              <button
                key={btnKey}
                type="button"
                disabled
                className="tg-surface inline-flex h-[30px] min-w-0 flex-1 cursor-default items-center justify-center rounded-[6px] border border-border px-3 text-[12.5px] font-medium text-muted-foreground"
              >
                <span className="truncate">{btn.text}</span>
              </button>
            );
          })}
        </div>
      ))}
      {isBotAccount && (
        <p className="m-0 text-xs text-muted-foreground" data-testid="bot-keyboard-note">
          {copy.botKeyboardNote}
        </p>
      )}
      {feedback && (
        <p className="m-0 text-xs text-muted-foreground" role="status">
          {feedback}
        </p>
      )}
    </div>
  );
}

export function ReactionsBar({
  reactions,
  readOnly,
  onToggleReaction,
  onAddReaction,
  addReactionExpanded = false,
}: {
  reactions?: readonly MessageReaction[];
  readOnly: boolean;
  onToggleReaction: (reaction: MessageReaction) => void;
  onAddReaction?: () => void;
  addReactionExpanded?: boolean;
}) {
  const { locale } = useHostContext();
  const copy = getCopy(locale);

  if (!reactions || reactions.length === 0) return null;

  return (
    <div className="mt-1 flex flex-wrap items-center gap-1" data-testid="reactions-bar">
      {reactions.map((r, idx) => {
        const customSrc = r.customEmojiRef ? resolveMediaUrl(r.customEmojiRef) : undefined;
        const label = r.emoji || r.customEmojiId || "reaction";
        return (
          <button
            key={`${r.emoji ?? ""}-${r.customEmojiId ?? idx}`}
            type="button"
            disabled={readOnly}
            aria-pressed={r.chosen}
            aria-label={`${label} ${r.count}`}
            onClick={() => onToggleReaction(r)}
            className={`tabular inline-flex h-6 items-center gap-1 rounded-full border px-2 text-xs font-medium transition-colors disabled:cursor-default ${
              r.chosen
                ? "tg-brand-pill font-semibold"
                : "border-border bg-background text-muted-foreground hover:bg-hover hover:text-foreground"
            }`}
          >
            {customSrc ? (
              <img src={customSrc} alt="" className="size-4 object-contain" loading="lazy" />
            ) : (
              <span aria-hidden="true">{r.emoji || "✨"}</span>
            )}
            <span>{r.count}</span>
          </button>
        );
      })}
      {!readOnly && onAddReaction && (
        <button
          type="button"
          data-testid="reaction-add-btn"
          aria-label={copy.reactionMore}
          title={copy.reactionMore}
          aria-expanded={addReactionExpanded}
          onClick={onAddReaction}
          className={`inline-flex h-6 items-center justify-center rounded-full border border-border bg-background px-1.5 text-muted-foreground transition-opacity hover:bg-hover hover:text-foreground focus-visible:opacity-100 ${
            addReactionExpanded ? "opacity-100" : "opacity-0 group-hover:opacity-100"
          }`}
        >
          <mk-icon name="plus" size={12} />
        </button>
      )}
    </div>
  );
}

export function PollCard({
  poll,
  sessionID,
  messageID,
  accountType,
  readOnly = true,
  onVoted,
}: {
  poll?: MessagePoll;
  sessionID?: string;
  messageID?: string;
  accountType?: AccountType;
  readOnly?: boolean;
  onVoted?: (poll: MessagePoll) => void;
}) {
  const { locale, toast } = useHostContext();
  const copy = getCopy(locale);

  const [localPoll, setLocalPoll] = useState<MessagePoll | undefined>(poll);
  const [selectedIds, setSelectedIds] = useState<string[]>(() =>
    poll ? poll.options.filter((o) => o.chosen).map((o) => o.optionId) : [],
  );
  const [submitting, setSubmitting] = useState(false);

  // M4: Track poll identity, closed transition, and server-chosen set so live vote-count
  // refreshes on the same open poll NEVER discard the user's uncommitted multi-choice draft.
  const prevPollIdRef = useRef<string | undefined>(poll?.pollId);
  const prevClosedRef = useRef<boolean>(Boolean(poll?.closed));
  const prevServerChosenKeyRef = useRef<string>(
    poll
      ? poll.options
          .filter((o) => o.chosen)
          .map((o) => o.optionId)
          .sort()
          .join(",")
      : "",
  );

  useEffect(() => {
    setLocalPoll(poll);
    const nextPollId = poll?.pollId;
    const nextClosed = Boolean(poll?.closed);
    const nextChosenIds = poll ? poll.options.filter((o) => o.chosen).map((o) => o.optionId) : [];
    const nextChosenKey = [...nextChosenIds].sort().join(",");

    const pollSwitched = nextPollId !== prevPollIdRef.current;
    const justClosed = nextClosed && !prevClosedRef.current;
    const serverChosenChanged = nextChosenKey !== prevServerChosenKeyRef.current;

    if (pollSwitched || justClosed || serverChosenChanged) {
      setSelectedIds(nextChosenIds);
    }
    prevPollIdRef.current = nextPollId;
    prevClosedRef.current = nextClosed;
    prevServerChosenKeyRef.current = nextChosenKey;
  }, [poll]);

  if (!localPoll) return null;

  const total = Math.max(0, localPoll.totalVoters);
  const isConfirmedUser = accountType === "user";
  const hasVoted = localPoll.options.some((o) => o.chosen);
  // M5: Lock voting and hide retract button when user has voted on a Quiz or RevotingDisabled poll.
  const voteLocked = Boolean(hasVoted && (localPoll.quiz || localPoll.revotingDisabled));
  const canVote = Boolean(
    isConfirmedUser && !readOnly && !localPoll.closed && !voteLocked && sessionID && messageID,
  );

  const currentChosenKey = localPoll.options
    .filter((o) => o.chosen)
    .map((o) => o.optionId)
    .sort()
    .join(",");
  const selectedKey = [...selectedIds].sort().join(",");
  const multiSelectionDirty = localPoll.multipleChoice && selectedKey !== currentChosenKey;

  const submitVote = async (optionIds: string[]) => {
    if (!canVote || submitting || !sessionID || !messageID) return;
    setSubmitting(true);
    try {
      const res = await votePoll({ sessionID, messageID, optionIds });
      if (res.poll) {
        const nextChosen = res.poll.options.filter((o) => o.chosen).map((o) => o.optionId);
        prevPollIdRef.current = res.poll.pollId;
        prevClosedRef.current = Boolean(res.poll.closed);
        prevServerChosenKeyRef.current = [...nextChosen].sort().join(",");
        setLocalPoll(res.poll);
        setSelectedIds(nextChosen);
        onVoted?.(res.poll);
      }
    } catch (err) {
      void toast.error(err instanceof Error ? err.message : copy.errVotePoll);
    } finally {
      setSubmitting(false);
    }
  };

  const handleOptionClick = (optionId: string, alreadyChosen: boolean) => {
    if (!canVote || submitting) return;
    if (localPoll.multipleChoice) {
      setSelectedIds((prev) =>
        prev.includes(optionId) ? prev.filter((id) => id !== optionId) : [...prev, optionId],
      );
      return;
    }
    if (alreadyChosen) {
      if (!localPoll.quiz && !localPoll.revotingDisabled) {
        void submitVote([]);
      }
      return;
    }
    void submitVote([optionId]);
  };

  const pollSubtitle = (() => {
    const anonymity = localPoll.publicVoters ? copy.pollPublic : copy.pollAnonymous;
    const mode = localPoll.quiz
      ? copy.pollQuiz
      : localPoll.multipleChoice
        ? copy.pollMulti
        : copy.pollSingle;
    return `${anonymity} · ${mode}`;
  })();

  return (
    <div
      data-testid="poll-card"
      className="mt-1.5 flex w-full max-w-[460px] flex-col gap-3 rounded-card border border-border bg-card p-3.5"
    >
      <div className="flex items-start justify-between gap-2">
        <div className="flex min-w-0 flex-col gap-0.5">
          <div className="text-sm font-semibold text-foreground">{localPoll.question}</div>
          <div data-testid="poll-subtitle" className="text-xs text-muted-foreground">
            {pollSubtitle}
          </div>
        </div>
        {localPoll.closed && (
          <span className="shrink-0 rounded bg-muted px-1.5 py-0.5 text-xs font-medium text-muted-foreground">
            {copy.pollClosed}
          </span>
        )}
      </div>

      <div className="flex flex-col gap-2">
        {localPoll.options.map((opt) => {
          const pct = total > 0 ? Math.round((opt.voterCount / total) * 100) : 0;
          const isCorrect = localPoll.correctOptionIds.includes(opt.optionId);
          const isSelected = localPoll.multipleChoice
            ? selectedIds.includes(opt.optionId)
            : opt.chosen;

          const indicator = isSelected ? (
            <span
              aria-hidden="true"
              data-poll-indicator="selected"
              className="inline-flex size-4 shrink-0 items-center justify-center rounded-full bg-foreground text-background"
            >
              <mk-icon name="check" size={10} />
            </span>
          ) : (
            <span
              aria-hidden="true"
              data-poll-indicator="unselected"
              className="box-border inline-flex size-4 shrink-0 rounded-full border border-input bg-transparent"
            />
          );

          const inner = (
            <div className="grid w-full grid-cols-[16px_minmax(0,1fr)_auto] items-center gap-x-2.5 gap-y-1.5">
              {indicator}
              <span
                className={`flex min-w-0 items-center gap-1.5 text-xs text-foreground ${
                  isSelected ? "font-semibold" : "font-normal"
                }`}
              >
                {isCorrect && <mk-icon name="circle-check" size={12} className="shrink-0 text-success" />}
                <span className="truncate">{opt.text}</span>
              </span>
              <span className="tabular shrink-0 whitespace-nowrap text-xs text-muted-foreground">
                <span className="font-semibold text-foreground">{pct}%</span> · {copy.pollOptionVotes(opt.voterCount)}
              </span>
              <div className="col-span-2 col-start-2 h-1 overflow-hidden rounded-full bg-muted">
                <div
                  className={
                    isSelected
                      ? "h-full rounded-full bg-foreground"
                      : "h-full rounded-full bg-ring"
                  }
                  style={{ width: `${pct}%` }}
                />
              </div>
            </div>
          );

          if (!canVote) {
            return (
              <div
                key={opt.optionId}
                data-testid={`poll-option-${opt.optionId}`}
                className="flex flex-col rounded-control px-1.5 py-1"
              >
                {inner}
              </div>
            );
          }

          return (
            <button
              key={opt.optionId}
              type="button"
              data-testid={`poll-option-${opt.optionId}`}
              aria-pressed={isSelected}
              disabled={submitting}
              onClick={() => handleOptionClick(opt.optionId, opt.chosen)}
              className={`flex w-full flex-col rounded-control border px-2 py-1.5 text-left transition-colors disabled:opacity-60 ${
                isSelected
                  ? "border-primary/40 bg-selected/60"
                  : "border-transparent bg-transparent hover:bg-hover"
              }`}
            >
              {inner}
            </button>
          );
        })}
      </div>

      {canVote && (localPoll.multipleChoice || (hasVoted && !localPoll.quiz && !localPoll.revotingDisabled)) && (
        <div className="flex items-center gap-2">
          {localPoll.multipleChoice && (
            <button
              type="button"
              data-testid="poll-submit-btn"
              disabled={submitting || !multiSelectionDirty || selectedIds.length === 0}
              onClick={() => void submitVote(selectedIds)}
              className="inline-flex h-7 items-center justify-center rounded-control bg-primary px-3 text-xs font-medium text-primary-foreground transition-opacity hover:opacity-90 disabled:opacity-50"
            >
              {submitting ? copy.pollSubmitting : copy.pollSubmitVote}
            </button>
          )}
          {hasVoted && !localPoll.quiz && !localPoll.revotingDisabled && (
            <button
              type="button"
              data-testid="poll-retract-btn"
              disabled={submitting}
              onClick={() => void submitVote([])}
              className="inline-flex h-7 items-center justify-center rounded-control border border-input bg-background px-2.5 text-xs font-medium text-muted-foreground transition-colors hover:bg-hover hover:text-foreground disabled:opacity-50"
            >
              {copy.pollRetractVote}
            </button>
          )}
        </div>
      )}

      {localPoll.solution && (
        <p className="tg-surface m-0 rounded-control px-2.5 py-1.5 text-xs text-muted-foreground">
          {localPoll.solution}
        </p>
      )}

      <div
        data-testid="poll-footer"
        className="tabular border-t border-border-subtle pt-2.5 text-xs text-muted-foreground"
      >
        {copy.pollVoters(total)}
        {hasVoted ? ` · ${copy.pollYouVoted}` : ""}
      </div>
    </div>
  );
}
