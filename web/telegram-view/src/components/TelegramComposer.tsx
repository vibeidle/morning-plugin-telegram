import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { fetchGroupMembers } from "@/bridge/api";
import { chooseFiles, subscribeUploads, uploadFile } from "@/bridge/files";
import { useHostContext } from "@/bridge/host-context";
import { getMorningBridge } from "@/bridge/kit";
import { formatBytes, formatPeerLabel } from "@/lib/format";
import { getCopy } from "@/locales/i18n";
import {
  getMessageTelegram,
  type AccountType,
  type BotCommand,
  type ChatType,
  type Message,
  type ReplyDraft,
  type ReplyRef,
} from "@/types/telegram";
import { EmojiPickerPopover } from "./EmojiPickerPopover";
import { PencilIcon, QuoteMarkIcon, TypeIcon } from "./Icons";
import { ReplyBlock } from "./ReplyBlock";

export interface MentionCandidate {
  userID: string;
  displayName: string;
  username?: string;
  avatarURL?: string;
  isBot?: boolean;
}

interface ActiveTextToken {
  start: number;
  end: number;
  query: string;
}

function detectActiveSlashToken(text: string, cursorPos: number): ActiveTextToken | null {
  const safePos = Math.max(0, Math.min(cursorPos, text.length));
  if (safePos < text.length && !/\s/.test(text[safePos])) return null;
  const before = text.slice(0, safePos);
  const match = /(?:^|[\s\n])(\/([a-zA-Z0-9_@]*))$/.exec(before);
  if (!match) return null;
  const fullToken = match[1];
  const query = match[2];
  const start = match.index + match[0].length - fullToken.length;
  return { start, end: safePos, query };
}

function detectActiveMentionToken(text: string, cursorPos: number): ActiveTextToken | null {
  const safePos = Math.max(0, Math.min(cursorPos, text.length));
  if (safePos < text.length && !/\s/.test(text[safePos])) return null;
  const before = text.slice(0, safePos);
  const match = /(?:^|[\s\n])@([^\s@]*)$/.exec(before);
  if (!match) return null;
  const query = match[1];
  const start = match.index + match[0].length - (query.length + 1);
  return { start, end: safePos, query };
}

function scoreMentionCandidate(cand: MentionCandidate, lowerQuery: string): number {
  if (!lowerQuery) return 0;
  const nameLower = cand.displayName.toLowerCase();
  const userLower = (cand.username ?? "").toLowerCase();
  if (userLower.startsWith(lowerQuery) || nameLower.startsWith(lowerQuery)) return 0;
  if (userLower.includes(lowerQuery) || nameLower.includes(lowerQuery)) return 1;
  return -1;
}

export function insertCommandIntoText(
  currentText: string,
  command: string,
  selectionStart?: number | null,
  selectionEnd?: number | null,
): { text: string; caret: number } {
  const cleanCmd = command.trim();
  if (!cleanCmd) {
    return { text: currentText, caret: currentText.length };
  }
  if (currentText.trim() === "") {
    const text = `${cleanCmd} `;
    return { text, caret: text.length };
  }
  const safeStart = Math.max(
    0,
    Math.min(selectionStart ?? currentText.length, currentText.length),
  );
  const safeEnd = Math.max(
    safeStart,
    Math.min(selectionEnd ?? safeStart, currentText.length),
  );
  const before = currentText.slice(0, safeStart);
  const after = currentText.slice(safeEnd);
  const prefix = before.length > 0 && !/\s$/.test(before) ? " " : "";
  const hasFollowingSpace = after.length > 0 && /^\s/.test(after);
  const suffix = hasFollowingSpace ? "" : " ";
  const text = `${before}${prefix}${cleanCmd}${suffix}${after}`;
  const caret = before.length + prefix.length + cleanCmd.length + 1;
  return { text, caret };
}

interface FormatSpec {
  id: "bold" | "italic" | "strike" | "code" | "pre" | "spoiler" | "quote";
  tag: string;
  badge: string;
  shortcut?: string;
}

const FORMAT_SPECS: readonly FormatSpec[] = [
  { id: "bold", tag: "b", badge: "B", shortcut: "⌘B" },
  { id: "italic", tag: "i", badge: "I", shortcut: "⌘I" },
  { id: "strike", tag: "s", badge: "S" },
  { id: "code", tag: "code", badge: "</>" },
  { id: "pre", tag: "pre", badge: "{ }" },
  { id: "spoiler", tag: "tg-spoiler", badge: "•••" },
  { id: "quote", tag: "blockquote", badge: "❝" },
];

interface UploadedAttachment {
  id: string;
  name: string;
  size: number;
  mimeType?: string;
  ref?: string;
  status: "uploading" | "ready" | "error";
  error?: string;
  sourceFile?: File;
}

function applyUploadFrame(
  item: UploadedAttachment,
  frame: MorningViewUploadFrame,
  fallbackError: string,
): UploadedAttachment {
  if (frame.status === "ready" && frame.file) {
    return {
      ...item,
      status: "ready",
      ref: frame.file.ref,
      mimeType: frame.file.mimeType ?? item.mimeType,
      error: undefined,
    };
  }
  if (frame.status === "error" || frame.status === "canceled") {
    return {
      ...item,
      status: "error",
      error: frame.error || fallbackError,
    };
  }
  return item;
}

function scrollOptionIntoContainerView(container: HTMLElement | null, activeIndex: number): void {
  if (!container || activeIndex < 0) return;
  const target = container.querySelector<HTMLElement>(`[data-option-index="${activeIndex}"]`);
  if (!target) return;

  const containerRect = container.getBoundingClientRect();
  const targetRect = target.getBoundingClientRect();
  if (containerRect.height > 0 && targetRect.height > 0) {
    const style = typeof getComputedStyle === "function" ? getComputedStyle(container) : null;
    const padTop = style ? parseFloat(style.paddingTop || "0") || 0 : 0;
    const padBottom = style ? parseFloat(style.paddingBottom || "0") || 0 : 0;
    const topDelta = targetRect.top - (containerRect.top + padTop);
    const bottomDelta = targetRect.bottom - (containerRect.bottom - padBottom);
    if (topDelta < 0) {
      container.scrollTop = Math.max(0, container.scrollTop + topDelta);
    } else if (bottomDelta > 0) {
      container.scrollTop += bottomDelta;
    }
    return;
  }

  const itemTop = target.offsetTop;
  const itemBottom = itemTop + target.offsetHeight;
  if (container.clientHeight > 0 && target.offsetHeight > 0) {
    const viewTop = container.scrollTop;
    const viewBottom = viewTop + container.clientHeight;
    if (itemTop < viewTop) {
      container.scrollTop = itemTop;
    } else if (itemBottom > viewBottom) {
      container.scrollTop = Math.max(0, itemBottom - container.clientHeight);
    }
    return;
  }

  if (typeof target.scrollIntoView === "function") {
    target.scrollIntoView({ block: "nearest" });
  }
}

export function TelegramComposer({
  sessionID,
  targetLabel,
  accountType,
  botAccountUsername,
  chatType,
  botCommands,
  channelBotCommands,
  mentionCandidates,
  enableMentionSearch = false,
  externalCommandInsert,
  initialDraft = "",
  onDraftChange,
  replyDraft,
  editTarget,
  disabled,
  submitting,
  onClearReply,
  onClearEdit,
  onSubmitSend,
  onSubmitEdit,
}: {
  sessionID?: string;
  targetLabel: string;
  accountType?: AccountType;
  botAccountUsername?: string;
  chatType?: ChatType;
  botCommands?: readonly BotCommand[];
  channelBotCommands?: readonly BotCommand[];
  mentionCandidates?: readonly MentionCandidate[];
  enableMentionSearch?: boolean;
  externalCommandInsert?: { command: string; seq: number } | null;
  initialDraft?: string;
  onDraftChange?: (text: string) => void;
  replyDraft?: ReplyDraft;
  editTarget?: Message;
  disabled: boolean;
  submitting: boolean;
  onClearReply: () => void;
  onClearEdit: () => void;
  onSubmitSend: (payload: {
    content: string;
    media: MorningSendMedia[];
    parseMode?: "HTML";
  }) => Promise<unknown>;
  onSubmitEdit: (messageID: string, content: string, parseMode?: "HTML") => Promise<unknown>;
}) {
  const { locale, toast } = useHostContext();
  const copy = getCopy(locale);
  const textareaRef = useRef<HTMLTextAreaElement>(null);
  const cmdMenuRef = useRef<HTMLDivElement>(null);
  const slashListRef = useRef<HTMLDivElement>(null);
  const mentionListRef = useRef<HTMLDivElement>(null);
  const [text, setTextState] = useState(initialDraft);
  const [cursorPos, setCursorPos] = useState(initialDraft.length);
  const [attachments, setAttachments] = useState<UploadedAttachment[]>([]);
  const [activeCmdIdx, setActiveCmdIdx] = useState(0);
  const [activeMentionSelection, setActiveMentionSelection] = useState<{
    key: string | null;
    userID: string | null;
  }>({ key: null, userID: null });
  const [dismissedSlashKey, setDismissedSlashKey] = useState<string | null>(null);
  const [dismissedMentionKey, setDismissedMentionKey] = useState<string | null>(null);
  const [remoteMentionCandidates, setRemoteMentionCandidates] = useState<MentionCandidate[]>([]);
  const [mentionSearchLoading, setMentionSearchLoading] = useState(false);
  const [emojiOpen, setEmojiOpen] = useState(false);
  const [cmdMenuOpen, setCmdMenuOpen] = useState(false);
  const [formatMenuOpen, setFormatMenuOpen] = useState(false);
  const [htmlMode, setHtmlMode] = useState(false);
  const uploadSeqRef = useRef(0);
  const mentionSearchSeqRef = useRef(0);
  const lastExternalCommandSeqRef = useRef(0);
  const pendingCaretRafRef = useRef<number | null>(null);
  const earlyFramesRef = useRef<Map<string, MorningViewUploadFrame>>(new Map());
  const savedDraftBeforeEditRef = useRef<string | null>(null);
  const onDraftChangeRef = useRef(onDraftChange);
  onDraftChangeRef.current = onDraftChange;

  const cancelPendingCaretRestore = useCallback(() => {
    if (pendingCaretRafRef.current !== null) {
      cancelAnimationFrame(pendingCaretRafRef.current);
      pendingCaretRafRef.current = null;
    }
  }, []);

  useEffect(() => cancelPendingCaretRestore, [cancelPendingCaretRestore]);

  const setText = useCallback((next: string | ((prev: string) => string)) => {
    setTextState(next);
  }, []);

  useEffect(() => {
    if (!editTarget) {
      onDraftChangeRef.current?.(text);
    }
    const el = textareaRef.current;
    if (el) {
      el.style.height = "0px";
      const nextHeight = Math.min(160, Math.max(36, el.scrollHeight || 36));
      el.style.height = `${nextHeight}px`;
    }
  }, [text, editTarget]);

  // P-10 IME composition guard matching Morning's mk-composer.ts
  const composingRef = useRef(false);
  const justEndedRef = useRef(false);
  const endedAtRef = useRef(0);
  const textRef = useRef(text);
  textRef.current = text;

  useEffect(() => {
    if (editTarget) {
      if (savedDraftBeforeEditRef.current === null) {
        savedDraftBeforeEditRef.current = textRef.current;
      }
      setTextState(editTarget.content);
      setCmdMenuOpen(false);
      setHtmlMode(false);
      textareaRef.current?.focus();
    } else if (savedDraftBeforeEditRef.current !== null) {
      const restored = savedDraftBeforeEditRef.current;
      savedDraftBeforeEditRef.current = null;
      textRef.current = restored;
      setTextState(restored);
    }
  }, [editTarget]);

  useEffect(() => {
    if (replyDraft && !editTarget) {
      textareaRef.current?.focus();
    }
  }, [replyDraft, editTarget]);

  useEffect(() => {
    if (!cmdMenuOpen) return;
    const onPointerDown = (ev: MouseEvent) => {
      const target = ev.target as Node;
      if (cmdMenuRef.current && !cmdMenuRef.current.contains(target)) {
        setCmdMenuOpen(false);
      }
    };
    const onKeyDown = (ev: KeyboardEvent) => {
      if (ev.key === "Escape") {
        setCmdMenuOpen(false);
      }
    };
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [cmdMenuOpen]);

  useEffect(() => {
    const bridge = getMorningBridge();
    const subscribe = bridge?.ui?.onDraftInsert ?? bridge?.onDraftInsert;
    if (typeof subscribe !== "function") return;
    return subscribe((draft) => {
      if (disabled) return false;
      setText((prev) => (prev ? `${prev}${draft}` : draft));
      textareaRef.current?.focus();
      return true;
    });
  }, [disabled, setText]);

  useEffect(() => {
    return subscribeUploads((frame) => {
      setAttachments((prev) => {
        const hasMatch = prev.some((item) => item.id === frame.uploadID);
        if (!hasMatch) {
          earlyFramesRef.current.set(frame.uploadID, frame);
          return prev;
        }
        return prev.map((item) =>
          item.id === frame.uploadID ? applyUploadFrame(item, frame, copy.uploadFailed) : item,
        );
      });
    });
  }, [copy.uploadFailed]);

  const scheduleCaretRestore = useCallback(
    (expectedText: string, start: number, end = start) => {
      cancelPendingCaretRestore();
      pendingCaretRafRef.current = requestAnimationFrame(() => {
        pendingCaretRafRef.current = null;
        if (textRef.current !== expectedText) return;
        const el = textareaRef.current;
        if (!el) return;
        el.focus();
        el.setSelectionRange(start, end);
      });
    },
    [cancelPendingCaretRestore],
  );

  useEffect(() => {
    if (!externalCommandInsert || externalCommandInsert.seq <= lastExternalCommandSeqRef.current) {
      return;
    }
    lastExternalCommandSeqRef.current = externalCommandInsert.seq;
    if (disabled || editTarget) return;
    const cleanCmd = externalCommandInsert.command.trim();
    if (!cleanCmd) return;
    const el = textareaRef.current;
    const { text: nextText, caret } = insertCommandIntoText(
      textRef.current,
      cleanCmd,
      el?.selectionStart,
      el?.selectionEnd,
    );
    textRef.current = nextText;
    setText(nextText);
    setCursorPos(caret);
    setCmdMenuOpen(false);
    setDismissedSlashKey(null);
    setDismissedMentionKey(null);
    el?.focus();
    scheduleCaretRestore(nextText, caret);
  }, [externalCommandInsert, disabled, editTarget, setText, scheduleCaretRestore]);

  const isGroupChat = chatType === "group" || chatType === "supergroup";
  const isSlashCapableChat = chatType === "bot" || isGroupChat;

  // Available commands for the explicit `/` menu button:
  // - User -> Bot / Group / Supergroup chat: target commands from session payload.
  // - Bot account view: own configured commands from channel payload (for reference / quick testing).
  const menuCommands = useMemo(() => {
    if (editTarget || disabled) return [];
    if (accountType === "user" && isSlashCapableChat && botCommands && botCommands.length > 0) {
      return botCommands;
    }
    if (accountType === "bot" && channelBotCommands && channelBotCommands.length > 0) {
      return channelBotCommands;
    }
    return [];
  }, [accountType, isSlashCapableChat, botCommands, channelBotCommands, editTarget, disabled]);

  const activeSlashToken = useMemo(() => {
    if (
      accountType !== "user" ||
      !isSlashCapableChat ||
      !botCommands ||
      botCommands.length === 0 ||
      editTarget ||
      disabled
    ) {
      return null;
    }
    return detectActiveSlashToken(text, cursorPos);
  }, [accountType, isSlashCapableChat, botCommands, editTarget, disabled, text, cursorPos]);

  const activeSlashKey = activeSlashToken
    ? `${activeSlashToken.start}:${activeSlashToken.query}`
    : null;

  // Slash command autocomplete: confirmed User in Bot, Group, or Supergroup chats with botCommands.
  const slashMatches = useMemo(() => {
    if (!activeSlashToken || !botCommands || botCommands.length === 0) return [];
    if (dismissedSlashKey && dismissedSlashKey === activeSlashKey) return [];
    const query = activeSlashToken.query.toLowerCase();
    const ranked: Array<{ cmd: BotCommand; rank: number; index: number }> = [];
    botCommands.forEach((cmd, index) => {
      const clean = cmd.command.replace(/^\/+/, "").toLowerCase();
      if (!clean) return;
      const cleanBot = cmd.botUsername?.trim().replace(/^@+/, "").toLowerCase() ?? "";
      const full = cleanBot ? `${clean}@${cleanBot}` : clean;
      if (!query) {
        ranked.push({ cmd, rank: 0, index });
      } else if (clean.startsWith(query) || full.startsWith(query)) {
        ranked.push({ cmd, rank: 0, index });
      } else if (clean.includes(query) || full.includes(query)) {
        ranked.push({ cmd, rank: 1, index });
      }
    });
    ranked.sort((a, b) => a.rank - b.rank || a.index - b.index);
    return ranked.map((r) => r.cmd);
  }, [activeSlashToken, activeSlashKey, dismissedSlashKey, botCommands]);

  const activeMentionToken = useMemo(() => {
    if (!isGroupChat || editTarget || disabled) return null;
    return detectActiveMentionToken(text, cursorPos);
  }, [isGroupChat, editTarget, disabled, text, cursorPos]);

  const activeMentionKey = activeMentionToken
    ? `${activeMentionToken.start}:${activeMentionToken.query}`
    : null;
  const activeMentionQuery = activeMentionToken?.query ?? null;

  useEffect(() => {
    if (!activeSlashKey) setDismissedSlashKey(null);
  }, [activeSlashKey]);

  useEffect(() => {
    if (!activeMentionKey) {
      setDismissedMentionKey(null);
      setActiveMentionSelection({ key: null, userID: null });
    }
  }, [activeMentionKey]);

  // Debounced (180ms) remote group.members lookup while `@` mention autocomplete is open
  useEffect(() => {
    if (
      activeMentionQuery === null ||
      !enableMentionSearch ||
      !sessionID ||
      slashMatches.length > 0 ||
      (dismissedMentionKey !== null && dismissedMentionKey === activeMentionKey)
    ) {
      setMentionSearchLoading(false);
      if (activeMentionQuery === null) {
        setRemoteMentionCandidates([]);
      }
      return;
    }

    const seq = ++mentionSearchSeqRef.current;
    setMentionSearchLoading(true);
    const trimmedQuery = activeMentionQuery.trim();
    const timer = setTimeout(() => {
      void fetchGroupMembers({
        sessionID,
        filter: trimmedQuery ? "search" : "recent",
        ...(trimmedQuery ? { query: trimmedQuery } : {}),
        limit: 20,
      })
        .then((res) => {
          if (mentionSearchSeqRef.current !== seq) return;
          const mapped: MentionCandidate[] = [];
          for (const m of res.members ?? []) {
            if (!m.userID || m.isSelf) continue;
            const cleanUsername = m.username?.trim().replace(/^@+/, "") || undefined;
            const displayName = m.name?.trim() || (cleanUsername ? `@${cleanUsername}` : m.userID);
            mapped.push({
              userID: m.userID,
              displayName,
              username: cleanUsername,
              avatarURL: m.avatarURL || undefined,
              isBot: m.isBot,
            });
          }
          setRemoteMentionCandidates(mapped);
          setMentionSearchLoading(false);
        })
        .catch(() => {
          if (mentionSearchSeqRef.current !== seq) return;
          setMentionSearchLoading(false);
        });
    }, 180);

    return () => {
      clearTimeout(timer);
    };
  }, [
    activeMentionQuery,
    activeMentionKey,
    dismissedMentionKey,
    enableMentionSearch,
    sessionID,
    slashMatches.length,
  ]);

  const mergedMentionCandidates = useMemo(() => {
    if (!activeMentionToken || slashMatches.length > 0) return [];
    if (dismissedMentionKey && dismissedMentionKey === activeMentionKey) return [];
    const lowerQuery = activeMentionToken.query.toLowerCase();
    const byId = new Map<string, MentionCandidate>();
    const order: string[] = [];

    const add = (cand: MentionCandidate) => {
      if (!cand.userID) return;
      const existing = byId.get(cand.userID);
      if (!existing) {
        byId.set(cand.userID, cand);
        order.push(cand.userID);
      } else {
        byId.set(cand.userID, {
          ...existing,
          displayName: existing.displayName || cand.displayName,
          username: existing.username || cand.username,
          avatarURL: existing.avatarURL || cand.avatarURL,
          isBot: existing.isBot ?? cand.isBot,
        });
      }
    };

    for (const local of mentionCandidates ?? []) add(local);
    for (const remote of remoteMentionCandidates) add(remote);

    const ranked: Array<{ cand: MentionCandidate; rank: number; index: number }> = [];
    order.forEach((id, index) => {
      const cand = byId.get(id)!;
      const rank = scoreMentionCandidate(cand, lowerQuery);
      if (rank >= 0) {
        ranked.push({ cand, rank, index });
      }
    });
    ranked.sort((a, b) => a.rank - b.rank || a.index - b.index);
    return ranked.slice(0, 20).map((r) => r.cand);
  }, [
    activeMentionToken,
    activeMentionKey,
    dismissedMentionKey,
    slashMatches.length,
    mentionCandidates,
    remoteMentionCandidates,
  ]);

  const mentionMenuOpen = Boolean(
    activeMentionToken &&
      slashMatches.length === 0 &&
      !(dismissedMentionKey && dismissedMentionKey === activeMentionKey) &&
      (mergedMentionCandidates.length > 0 || mentionSearchLoading),
  );

  const activeMentionIdx = useMemo(() => {
    if (mergedMentionCandidates.length === 0) return 0;
    if (
      activeMentionSelection.key === activeMentionKey &&
      activeMentionSelection.userID
    ) {
      const idx = mergedMentionCandidates.findIndex(
        (c) => c.userID === activeMentionSelection.userID,
      );
      if (idx >= 0) return idx;
    }
    return 0;
  }, [mergedMentionCandidates, activeMentionKey, activeMentionSelection]);

  useEffect(() => {
    setActiveCmdIdx(0);
  }, [slashMatches.length, activeSlashKey]);

  const applySlashCommand = (cmd: BotCommand, fromToken?: ActiveTextToken | null) => {
    const clean = cmd.command.replace(/^\/+/, "");
    const cleanBot = cmd.botUsername?.trim().replace(/^@+/, "") || "";
    const inserted = isGroupChat && cleanBot ? `/${clean}@${cleanBot} ` : `/${clean} `;
    let nextText: string;
    let nextCursor: number;
    if (fromToken) {
      const before = text.slice(0, fromToken.start);
      const after = text.slice(fromToken.end).replace(/^ /, "");
      nextText = `${before}${inserted}${after}`;
      nextCursor = before.length + inserted.length;
    } else {
      nextText = inserted;
      nextCursor = inserted.length;
    }
    setText(nextText);
    setCursorPos(nextCursor);
    setCmdMenuOpen(false);
    setDismissedSlashKey(null);
    scheduleCaretRestore(nextText, nextCursor);
  };

  const applyMentionCandidate = (cand: MentionCandidate) => {
    if (!activeMentionToken) return;
    const cleanUsername = cand.username?.trim().replace(/^@+/, "") || "";
    const inserted = cleanUsername ? `@${cleanUsername} ` : `${cand.displayName} `;
    const before = text.slice(0, activeMentionToken.start);
    const after = text.slice(activeMentionToken.end).replace(/^ /, "");
    const nextText = `${before}${inserted}${after}`;
    const nextCursor = before.length + inserted.length;
    setText(nextText);
    setCursorPos(nextCursor);
    setDismissedMentionKey(null);
    setActiveMentionSelection({ key: null, userID: null });
    scheduleCaretRestore(nextText, nextCursor);
  };

  const insertAtCursor = (snippet: string) => {
    const el = textareaRef.current;
    if (!el) {
      setText((prev) => `${prev}${snippet}`);
      return;
    }
    const start = el.selectionStart ?? text.length;
    const end = el.selectionEnd ?? start;
    const next = `${text.slice(0, start)}${snippet}${text.slice(end)}`;
    setText(next);
    const nextPos = start + snippet.length;
    setCursorPos(nextPos);
    scheduleCaretRestore(next, nextPos);
  };

  const applyHtmlFormat = (tag: string) => {
    const el = textareaRef.current;
    const openTag = `<${tag}>`;
    const closeTag = `</${tag}>`;
    setHtmlMode(true);
    if (!el) {
      setText((prev) => `${prev}${openTag}${closeTag}`);
      return;
    }
    const start = el.selectionStart ?? text.length;
    const end = el.selectionEnd ?? start;
    const selected = text.slice(start, end);
    const wrapped = `${openTag}${selected}${closeTag}`;
    const next = `${text.slice(0, start)}${wrapped}${text.slice(end)}`;
    setText(next);
    const selStart = start + openTag.length;
    const selEnd = selStart + selected.length;
    setCursorPos(selEnd);
    scheduleCaretRestore(next, selStart, selEnd);
  };

  const handleAttachFiles = async () => {
    if (disabled) return;
    try {
      const chosen = await chooseFiles({ multiple: true });
      if (chosen.length > 0) {
        setAttachments((prev) => [
          ...prev,
          ...chosen.map((info) => {
            const base: UploadedAttachment = {
              id: info.uploadID,
              name: info.name,
              size: info.size,
              mimeType: info.mimeType,
              status: "uploading",
            };
            const early = earlyFramesRef.current.get(info.uploadID);
            if (early) {
              earlyFramesRef.current.delete(info.uploadID);
              return applyUploadFrame(base, early, copy.uploadFailed);
            }
            return base;
          }),
        ]);
      }
    } catch (err) {
      void toast.error(err instanceof Error ? err.message : copy.uploadFailed);
    }
  };

  const uploadSingleFile = async (file: File, replaceId?: string) => {
    const clientID = replaceId ?? `local-upload-${Date.now()}-${++uploadSeqRef.current}`;
    const placeholder: UploadedAttachment = {
      id: clientID,
      name: file.name,
      size: file.size,
      mimeType: file.type || undefined,
      status: "uploading",
      error: undefined,
      sourceFile: file,
    };

    // M8: Insert uploading placeholder synchronously BEFORE awaiting uploadFile so canSubmit
    // is blocked immediately while uploadFile is pending or if pre-upload validation rejects.
    setAttachments((prev) => {
      if (replaceId) {
        return prev.map((item) => (item.id === replaceId ? placeholder : item));
      }
      return [...prev, placeholder];
    });

    try {
      const info = await uploadFile(file, { name: file.name });
      setAttachments((prev) =>
        prev.map((item) => {
          if (item.id !== clientID) return item;
          const updated: UploadedAttachment = {
            ...item,
            id: info.uploadID,
            name: info.name || item.name,
            size: info.size ?? item.size,
            mimeType: info.mimeType ?? item.mimeType,
            status: "uploading",
            sourceFile: file,
          };
          const early = earlyFramesRef.current.get(info.uploadID);
          if (early) {
            earlyFramesRef.current.delete(info.uploadID);
            return applyUploadFrame(updated, early, copy.uploadFailed);
          }
          return updated;
        }),
      );
    } catch (err) {
      const errMsg = err instanceof Error ? err.message : copy.uploadFailed;
      void toast.error(errMsg);
      setAttachments((prev) =>
        prev.map((item) =>
          item.id === clientID ? { ...item, status: "error", error: errMsg } : item,
        ),
      );
    }
  };

  const handlePasteFile = async (files: FileList | null) => {
    if (!files || files.length === 0 || disabled) return;
    await Promise.all(Array.from(files).map((file) => uploadSingleFile(file)));
  };

  const readyMedia: MorningSendMedia[] = attachments
    .filter((a): a is UploadedAttachment & { ref: string } => a.status === "ready" && Boolean(a.ref))
    .map((a) => ({
      url: a.ref,
      type: a.mimeType?.startsWith("image/") ? "image" : a.mimeType?.startsWith("video/") ? "video" : "file",
      name: a.name,
      mimeType: a.mimeType,
      size: a.size,
    }));

  const hasUploading = attachments.some((a) => a.status === "uploading");
  const hasUploadError = attachments.some((a) => a.status === "error");
  const canSubmit =
    !disabled &&
    !submitting &&
    !hasUploading &&
    !hasUploadError &&
    (text.trim().length > 0 || readyMedia.length > 0);

  const handleSubmit = async () => {
    if (!canSubmit) return;
    const submittedText = text.trim();
    const submittedAttachmentIDs = new Set(attachments.map((a) => a.id));
    const effectiveParseMode = htmlMode ? "HTML" : undefined;

    if (editTarget) {
      try {
        await onSubmitEdit(editTarget.id, submittedText, effectiveParseMode);
        savedDraftBeforeEditRef.current = null;
        if (textRef.current.trim() === submittedText) {
          setTextState("");
          onDraftChange?.("");
          setHtmlMode(false);
        }
      } catch {
        // Keep user draft intact on failure so they can retry (M8).
      }
      return;
    }

    try {
      await onSubmitSend({
        content: submittedText,
        media: readyMedia,
        ...(effectiveParseMode ? { parseMode: effectiveParseMode } : {}),
      });
      if (textRef.current.trim() === submittedText) {
        setText("");
        setHtmlMode(false);
      }
      setAttachments((prev) => prev.filter((item) => !submittedAttachmentIDs.has(item.id)));
    } catch {
      // Keep user draft and attachments intact on failure so they can retry (M8).
    }
  };

  const effectivePlaceholder =
    accountType === "bot" && botAccountUsername?.trim()
      ? copy.composerBotPlaceholder(botAccountUsername)
      : copy.composerPlaceholder(targetLabel);
  const sendButtonLabel = editTarget ? copy.composerSaveEdit : copy.composerSend;

  useLayoutEffect(() => {
    if (slashMatches.length === 0) return;
    scrollOptionIntoContainerView(slashListRef.current, activeCmdIdx);
  }, [slashMatches.length, activeCmdIdx]);

  useLayoutEffect(() => {
    if (!mentionMenuOpen || mergedMentionCandidates.length === 0) return;
    scrollOptionIntoContainerView(mentionListRef.current, activeMentionIdx);
  }, [mentionMenuOpen, mergedMentionCandidates.length, activeMentionIdx]);

  return (
    <div className="relative shrink-0 bg-background px-5 pb-4 pt-1">
      {slashMatches.length > 0 && (
        <div
          ref={slashListRef}
          role="listbox"
          data-testid="slash-command-listbox"
          aria-label={copy.slashCommandsLabel}
          className="mb-1.5 flex max-h-[280px] flex-col gap-0.5 overflow-y-auto rounded-card bg-popover p-1 shadow-popover"
        >
          {slashMatches.map((cmd, idx) => {
            const clean = cmd.command.replace(/^\/+/, "");
            const cleanBot = cmd.botUsername?.trim().replace(/^@+/, "") || "";
            const active = idx === activeCmdIdx;
            return (
              <button
                key={`${clean}:${cleanBot}:${idx}`}
                type="button"
                role="option"
                data-option-index={idx}
                aria-selected={active}
                onMouseDown={(ev) => ev.preventDefault()}
                onClick={() => applySlashCommand(cmd, activeSlashToken)}
                className={`flex min-h-[44px] w-full shrink-0 flex-col items-start justify-center gap-0.5 rounded-control px-2.5 py-1.5 text-left transition-colors ${
                  active ? "bg-selected text-foreground" : "text-foreground hover:bg-hover"
                }`}
              >
                <span className="flex w-full min-w-0 items-center gap-1.5">
                  <span className="truncate font-mono text-xs font-semibold leading-tight text-foreground">
                    /{clean}
                  </span>
                  {cleanBot && (
                    <span className="shrink-0 truncate font-mono text-[11px] font-normal leading-tight text-muted-foreground">
                      @{cleanBot}
                    </span>
                  )}
                </span>
                {cmd.description && (
                  <span className="w-full truncate text-[11px] leading-snug text-muted-foreground">
                    {cmd.description}
                  </span>
                )}
              </button>
            );
          })}
        </div>
      )}

      {mentionMenuOpen && (
        <div
          ref={mentionListRef}
          role="listbox"
          data-testid="mention-autocomplete-menu"
          aria-label={copy.mentionAutocompleteLabel}
          className="mb-1.5 flex max-h-[280px] flex-col gap-0.5 overflow-y-auto rounded-card bg-popover p-1 shadow-popover"
        >
          {mergedMentionCandidates.map((cand, idx) => {
            const active = idx === activeMentionIdx;
            return (
              <button
                key={cand.userID}
                type="button"
                role="option"
                data-option-index={idx}
                aria-selected={active}
                data-testid={`mention-option-${cand.userID}`}
                onMouseDown={(ev) => ev.preventDefault()}
                onClick={() => applyMentionCandidate(cand)}
                className={`flex min-h-[46px] w-full shrink-0 items-center gap-2.5 rounded-control px-2.5 py-1.5 text-left transition-colors ${
                  active ? "bg-selected text-foreground" : "text-foreground hover:bg-hover"
                }`}
              >
                <mk-avatar
                  src={cand.avatarURL || ""}
                  name={cand.displayName}
                  seed={cand.userID}
                  size={30}
                  shape="circle"
                  className="shrink-0"
                />
                <span className="flex min-w-0 flex-1 flex-col justify-center gap-0.5">
                  <span className="flex min-w-0 items-center gap-1.5">
                    <span className="truncate text-xs font-medium leading-tight text-foreground">
                      {cand.displayName}
                    </span>
                    {cand.isBot && (
                      <span className="shrink-0 rounded bg-muted px-1 py-px text-[10px] font-medium uppercase leading-none text-muted-foreground">
                        BOT
                      </span>
                    )}
                  </span>
                  {cand.username && (
                    <span className="truncate text-[11px] leading-tight text-muted-foreground">
                      @{cand.username}
                    </span>
                  )}
                </span>
              </button>
            );
          })}
          {mentionSearchLoading && mergedMentionCandidates.length === 0 && (
            <div className="px-2.5 py-2 text-xs text-muted-foreground">
              {copy.inChatSearchMembersLoading}
            </div>
          )}
        </div>
      )}

      <div className="rounded-dialog border border-input bg-background transition-colors focus-within:border-ring">
        {(replyDraft || editTarget) && (() => {
          const replyMsg = replyDraft?.message;
          const replyQuote = replyDraft?.quote;
          const replyTg = replyMsg ? getMessageTelegram(replyMsg) : undefined;
          const replySender = replyMsg
            ? formatPeerLabel(replyMsg.senderName, replyTg?.senderUsername, replyMsg.senderID || "")
            : undefined;
          const previewReplyRef: ReplyRef | undefined = replyMsg
            ? {
                messageID: replyMsg.id,
                senderID: replyMsg.senderID,
                senderName: replyMsg.senderName,
                senderUsername: replyTg?.senderUsername,
                snippet: replyQuote ? replyQuote.text : replyMsg.content,
                isQuote: Boolean(replyQuote),
                quoteEntities: replyQuote?.entities,
                quoteOffset: replyQuote?.offset,
                replyToSelf: Boolean(replyMsg.isSelf),
              }
            : undefined;

          return (
            <div
              data-testid={editTarget ? "composer-edit-banner" : "composer-reply-banner"}
              data-reply-mode={editTarget ? "edit" : replyQuote ? "quote" : "reply"}
              className="flex items-start justify-between gap-2 px-3 pb-0.5 pt-2 text-xs"
            >
              <div className="flex min-w-0 flex-1 items-start gap-2">
                {editTarget ? (
                  <PencilIcon size={13} className="mt-0.5 shrink-0 text-muted-foreground" />
                ) : replyQuote ? (
                  <QuoteMarkIcon size={13} className="mt-1 shrink-0 text-muted-foreground" />
                ) : (
                  <mk-icon name="reply" size={13} className="mt-1 shrink-0 text-muted-foreground" />
                )}
                {editTarget ? (
                  <div className="min-w-0 flex-1">
                    <div className="font-medium text-foreground">{copy.composerEditBanner}</div>
                    <div className="truncate text-muted-foreground">{editTarget.content}</div>
                  </div>
                ) : replyQuote && previewReplyRef ? (
                  <div className="flex min-w-0 flex-1 flex-col gap-1" data-testid="composer-quote-preview">
                    <div className="font-medium text-foreground">
                      {copy.composerQuoteBanner(replySender?.title || "")}
                    </div>
                    <ReplyBlock
                      reply={previewReplyRef}
                      testId="composer-quote-card"
                      interactive={false}
                      className="max-w-full"
                    />
                  </div>
                ) : previewReplyRef ? (
                  <ReplyBlock
                    reply={previewReplyRef}
                    testId="composer-reply-card"
                    interactive={false}
                    className="max-w-full flex-1"
                  />
                ) : null}
              </div>
              <button
                type="button"
                aria-label={copy.composerCancel}
                onClick={() => {
                  if (editTarget) {
                    setHtmlMode(false);
                    onClearEdit();
                  } else {
                    onClearReply();
                  }
                }}
                className="inline-flex size-6 shrink-0 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
              >
                <mk-icon name="x" size={13} />
              </button>
            </div>
          );
        })()}

        {attachments.length > 0 && (
          <div className="flex flex-col gap-1.5 border-b border-border-subtle px-3 py-2">
            <div className="flex flex-wrap gap-1.5">
              {attachments.map((att) => {
                const isError = att.status === "error";
                return (
                  <span
                    key={att.id}
                    data-testid={isError ? "attachment-error" : "attachment-pill"}
                    className={`inline-flex items-center gap-1.5 rounded-control border px-2 py-0.5 text-xs ${
                      isError
                        ? "border-destructive bg-destructive-soft text-destructive"
                        : "border-border bg-muted/60 text-foreground"
                    }`}
                  >
                    {isError && <mk-icon name="triangle-alert" size={12} className="shrink-0" />}
                    <span className="max-w-44 truncate">{att.name}</span>
                    <span className="tabular text-xs opacity-80">
                      {att.status === "uploading"
                        ? "…"
                        : isError
                          ? att.error || copy.uploadFailed
                          : formatBytes(att.size)}
                    </span>
                    {isError && att.sourceFile && (
                      <button
                        type="button"
                        onClick={() => void uploadSingleFile(att.sourceFile!, att.id)}
                        className="underline hover:opacity-80"
                      >
                        {copy.uploadRetry}
                      </button>
                    )}
                    <button
                      type="button"
                      aria-label={`Remove ${att.name}`}
                      onClick={() => setAttachments((prev) => prev.filter((item) => item.id !== att.id))}
                      className="hover:opacity-80"
                    >
                      ×
                    </button>
                  </span>
                );
              })}
            </div>
            {hasUploadError && (
              <p role="alert" className="m-0 text-xs text-destructive">
                {copy.uploadErrorBlocksSend}
              </p>
            )}
          </div>
        )}

        <textarea
          ref={textareaRef}
          rows={1}
          disabled={disabled}
          value={text}
          onChange={(ev) => {
            cancelPendingCaretRestore();
            const nextVal = ev.target.value;
            setText(nextVal);
            setCursorPos(ev.target.selectionStart ?? nextVal.length);
            if (!nextVal.trim()) setHtmlMode(false);
          }}
          onClick={(ev) => {
            cancelPendingCaretRestore();
            setCursorPos(ev.currentTarget.selectionStart ?? text.length);
          }}
          onKeyUp={(ev) => {
            setCursorPos(ev.currentTarget.selectionStart ?? text.length);
          }}
          onSelect={(ev) => {
            cancelPendingCaretRestore();
            setCursorPos(ev.currentTarget.selectionStart ?? text.length);
          }}
          onCompositionStart={() => {
            composingRef.current = true;
            justEndedRef.current = false;
          }}
          onCompositionEnd={() => {
            composingRef.current = false;
            justEndedRef.current = true;
            endedAtRef.current = performance.now();
          }}
          onPaste={(ev) => {
            if (ev.clipboardData?.files && ev.clipboardData.files.length > 0) {
              void handlePasteFile(ev.clipboardData.files);
            }
          }}
          onKeyDown={(ev) => {
            const composing =
              composingRef.current || ev.nativeEvent.isComposing || ev.keyCode === 229;
            if (composing) return;

            if (ev.key === "Enter" && justEndedRef.current) {
              justEndedRef.current = false;
              if (performance.now() - endedAtRef.current < 50) return;
            }
            if (ev.key !== "Enter") {
              justEndedRef.current = false;
            }

            if (slashMatches.length > 0) {
              if (ev.key === "ArrowDown") {
                ev.preventDefault();
                setActiveCmdIdx((i) => (i + 1) % slashMatches.length);
                return;
              }
              if (ev.key === "ArrowUp") {
                ev.preventDefault();
                setActiveCmdIdx((i) => (i - 1 + slashMatches.length) % slashMatches.length);
                return;
              }
              if (ev.key === "Enter" || ev.key === "Tab") {
                ev.preventDefault();
                applySlashCommand(slashMatches[activeCmdIdx] ?? slashMatches[0], activeSlashToken);
                return;
              }
              if (ev.key === "Escape") {
                ev.preventDefault();
                setDismissedSlashKey(activeSlashKey);
                return;
              }
            }
            if (mentionMenuOpen) {
              if (ev.key === "ArrowDown") {
                ev.preventDefault();
                if (mergedMentionCandidates.length > 0) {
                  const nextIdx = (activeMentionIdx + 1) % mergedMentionCandidates.length;
                  setActiveMentionSelection({
                    key: activeMentionKey,
                    userID: mergedMentionCandidates[nextIdx]?.userID ?? null,
                  });
                }
                return;
              }
              if (ev.key === "ArrowUp") {
                ev.preventDefault();
                if (mergedMentionCandidates.length > 0) {
                  const nextIdx =
                    (activeMentionIdx - 1 + mergedMentionCandidates.length) %
                    mergedMentionCandidates.length;
                  setActiveMentionSelection({
                    key: activeMentionKey,
                    userID: mergedMentionCandidates[nextIdx]?.userID ?? null,
                  });
                }
                return;
              }
              if (ev.key === "Enter" || ev.key === "Tab") {
                ev.preventDefault();
                if (mergedMentionCandidates.length > 0) {
                  applyMentionCandidate(
                    mergedMentionCandidates[activeMentionIdx] ?? mergedMentionCandidates[0],
                  );
                }
                return;
              }
              if (ev.key === "Escape") {
                ev.preventDefault();
                setDismissedMentionKey(activeMentionKey);
                setActiveMentionSelection({ key: null, userID: null });
                return;
              }
            }
            if ((ev.metaKey || ev.ctrlKey) && !ev.altKey && !ev.shiftKey) {
              const lower = ev.key.toLowerCase();
              if (lower === "b") {
                ev.preventDefault();
                applyHtmlFormat("b");
                return;
              }
              if (lower === "i") {
                ev.preventDefault();
                applyHtmlFormat("i");
                return;
              }
            }
            if (ev.key === "Enter" && !ev.shiftKey) {
              ev.preventDefault();
              void handleSubmit();
            }
          }}
          aria-label={effectivePlaceholder}
          placeholder={effectivePlaceholder}
          className="block min-h-[36px] max-h-[160px] w-full resize-none overflow-y-auto border-0 bg-transparent px-3.5 pb-1 pt-2.5 text-base leading-[1.55] text-foreground outline-none placeholder:text-muted-foreground disabled:opacity-60"
        />

        <div className="tg-composer-toolbar relative flex flex-wrap items-center gap-0.5 px-2 pb-2 pt-0.5">
          {!editTarget && (
            <button
              type="button"
              disabled={disabled}
              aria-label={copy.composerAttach}
              title={copy.composerAttach}
              onClick={() => void handleAttachFiles()}
              className="inline-flex size-7 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground disabled:opacity-50"
            >
              <mk-icon name="paperclip" size={15} />
            </button>
          )}

          {/* Emoji Picker button */}
          <div className="relative">
            <button
              type="button"
              data-testid="composer-emoji-btn"
              disabled={disabled}
              aria-label={copy.composerEmoji}
              title={copy.composerEmoji}
              aria-expanded={emojiOpen}
              onClick={() => {
                setCmdMenuOpen(false);
                setEmojiOpen((v) => !v);
              }}
              className={`inline-flex size-7 items-center justify-center rounded-control transition-colors disabled:opacity-50 ${
                emojiOpen
                  ? "bg-selected text-foreground"
                  : "text-muted-foreground hover:bg-hover hover:text-foreground"
              }`}
            >
              <mk-icon name="smile" size={15} />
            </button>
            {emojiOpen && (
              <EmojiPickerPopover
                onPick={(emoji) => insertAtCursor(emoji)}
                onClose={() => setEmojiOpen(false)}
              />
            )}
          </div>

          {/* Text Format inline toggle button (T) */}
          <button
            type="button"
            data-testid="composer-format-btn"
            disabled={disabled}
            aria-label={copy.composerFormatMenu}
            title={copy.composerFormatMenu}
            aria-pressed={formatMenuOpen}
            onClick={() => {
              setEmojiOpen(false);
              setCmdMenuOpen(false);
              setFormatMenuOpen((v) => !v);
            }}
            className={`inline-flex size-7 items-center justify-center rounded-control transition-colors disabled:opacity-50 ${
              formatMenuOpen
                ? "bg-selected text-foreground"
                : "text-muted-foreground hover:bg-hover hover:text-foreground"
            }`}
          >
            <TypeIcon size={15} />
          </button>

          {/* Bot Commands Menu button (/) */}
          {menuCommands.length > 0 && (
            <div ref={cmdMenuRef} className="relative">
              <button
                type="button"
                data-testid="composer-command-menu-btn"
                disabled={disabled}
                aria-label={copy.composerCommandsMenu}
                title={copy.composerCommandsMenu}
                aria-expanded={cmdMenuOpen}
                onClick={() => {
                  setEmojiOpen(false);
                  setCmdMenuOpen((v) => !v);
                }}
                className={`inline-flex size-7 items-center justify-center rounded-control font-mono text-xs font-semibold transition-colors disabled:opacity-50 ${
                  cmdMenuOpen
                    ? "bg-selected text-foreground"
                    : "text-muted-foreground hover:bg-hover hover:text-foreground"
                }`}
              >
                <span>/</span>
              </button>
              {cmdMenuOpen && (
                <div
                  role="menu"
                  data-testid="composer-command-menu-popover"
                  aria-label={copy.composerCommandsMenu}
                  className="absolute bottom-full left-0 z-30 mb-1.5 flex max-h-[280px] w-[300px] flex-col gap-0.5 overflow-y-auto rounded-card bg-popover p-1.5 shadow-popover"
                >
                  {accountType === "bot" && (
                    <div className="px-2 pb-1 text-[11px] text-muted-foreground">
                      {copy.composerBotCommandsSubnote}
                    </div>
                  )}
                  {menuCommands.map((cmd, idx) => {
                    const clean = cmd.command.replace(/^\/+/, "");
                    const cleanBot = cmd.botUsername?.trim().replace(/^@+/, "") || "";
                    return (
                      <button
                        key={`${clean}:${cleanBot}:${idx}`}
                        type="button"
                        role="menuitem"
                        onMouseDown={(ev) => ev.preventDefault()}
                        onClick={() => applySlashCommand(cmd)}
                        className="flex min-h-[44px] w-full shrink-0 flex-col items-start justify-center gap-0.5 rounded-control px-2.5 py-1.5 text-left text-foreground transition-colors hover:bg-hover"
                      >
                        <span className="flex w-full min-w-0 items-center gap-1.5">
                          <span className="truncate font-mono text-xs font-semibold leading-tight text-foreground">
                            /{clean}
                          </span>
                          {cleanBot && (
                            <span className="shrink-0 truncate font-mono text-[11px] font-normal leading-tight text-muted-foreground">
                              @{cleanBot}
                            </span>
                          )}
                        </span>
                        {cmd.description && (
                          <span className="w-full truncate text-[11px] leading-snug text-muted-foreground">
                            {cmd.description}
                          </span>
                        )}
                      </button>
                    );
                  })}
                </div>
              )}
            </div>
          )}

          {/* Inline expanded formatting toolbar */}
          {formatMenuOpen && (
            <div
              data-testid="composer-format-bar"
              role="toolbar"
              aria-label={copy.composerFormatMenu}
              className="flex items-center gap-0.5"
            >
              <span className="mx-1 h-4 w-px bg-border" aria-hidden="true" />
              {FORMAT_SPECS.map((spec) => {
                const labelMap: Record<FormatSpec["id"], string> = {
                  bold: copy.formatBold,
                  italic: copy.formatItalic,
                  strike: copy.formatStrike,
                  code: copy.formatInlineCode,
                  pre: copy.formatCodeBlock,
                  spoiler: copy.formatSpoiler,
                  quote: copy.formatQuote,
                };
                return (
                  <button
                    key={spec.id}
                    type="button"
                    data-testid={`format-item-${spec.id}`}
                    aria-label={labelMap[spec.id]}
                    title={spec.shortcut ? `${labelMap[spec.id]} (${spec.shortcut})` : labelMap[spec.id]}
                    onMouseDown={(ev) => ev.preventDefault()}
                    onClick={() => applyHtmlFormat(spec.tag)}
                    className="inline-flex h-7 min-w-7 items-center justify-center rounded-control px-1.5 font-mono text-[11px] font-semibold text-muted-foreground transition-colors hover:bg-hover hover:text-foreground"
                  >
                    {spec.badge}
                  </button>
                );
              })}
            </div>
          )}

          <span className="flex-1" />

          <button
            type="button"
            disabled={!canSubmit}
            aria-label={sendButtonLabel}
            title={`${sendButtonLabel} (${copy.composerHint})`}
            onClick={() => void handleSubmit()}
            className="inline-flex h-7 w-[30px] shrink-0 items-center justify-center rounded-[7px] bg-primary text-primary-foreground transition-opacity hover:opacity-90 disabled:bg-muted disabled:text-faint disabled:opacity-100"
          >
            <mk-icon name={editTarget ? "check" : "send"} size={14} />
          </button>
        </div>
      </div>
    </div>
  );
}
