import { memo, useState } from "react";
import { useHostContext } from "@/bridge/host-context";
import { useAvatarOverrides } from "@/hooks/useAvatarOverrides";
import {
  areMessageGroupsEqual,
  formatDateTime,
  formatPeerLabel,
  formatShortTime,
  getMessageGroupMaxID,
  isRedundantPollContent,
  resolveMessageReply,
  type MessageGroup,
} from "@/lib/format";
import { getCopy } from "@/locales/i18n";
import {
  getMessageTelegram,
  type AccountType,
  type ChatType,
  type Message,
  type MessageReaction,
  type ReplyRef,
  type TGServiceAction,
} from "@/types/telegram";
import { ActionMenu, type ActionMenuEntry } from "./ActionMenu";
import { FlagIcon, PencilIcon } from "./Icons";
import {
  AlbumMediaGrid,
  InlineKeyboard,
  LinkPreviewCard,
  PollCard,
  ReactionsBar,
  VoiceTranscribeControls,
} from "./MessageWidgets";
import { ReactionPicker } from "./ReactionPicker";
import { ReplyBlock } from "./ReplyBlock";
import { RichText } from "./RichText";
import type { SelectedSender } from "./UserProfilePopover";

export function buildTelegramMessageLink(
  sessionID: string,
  messageID: string,
  sessionUsername?: string,
  chatType?: ChatType,
): string {
  if (chatType !== "supergroup" && chatType !== "channel") {
    return "";
  }
  const cleanUser = sessionUsername?.trim().replace(/^@+/, "");
  if (cleanUser) {
    return `https://t.me/${cleanUser}/${messageID}`;
  }
  if (/^-100\d+$/.test(sessionID)) {
    return `https://t.me/c/${sessionID.slice(4)}/${messageID}`;
  }
  return "";
}

export const ACTORLESS_SERVICE_ACTION_KINDS = new Set([
  "add_users_unknown",
  "remove_user_unknown",
  "chat_migrate_to",
  "channel_migrate_from",
  "phone_call",
  "custom",
  "unknown",
]);

function formatServiceTTLDuration(seconds: number, locale: "zh-Hans" | "en"): string {
  const isZh = locale === "zh-Hans";
  if (seconds % 86400 === 0 && seconds >= 86400) {
    const n = seconds / 86400;
    return isZh ? `${n} 天` : n === 1 ? "1 day" : `${n} days`;
  }
  if (seconds % 3600 === 0 && seconds >= 3600) {
    const n = seconds / 3600;
    return isZh ? `${n} 小时` : n === 1 ? "1 hour" : `${n} hours`;
  }
  if (seconds % 60 === 0 && seconds >= 60) {
    const n = seconds / 60;
    return isZh ? `${n} 分钟` : n === 1 ? "1 minute" : `${n} minutes`;
  }
  return isZh ? `${seconds} 秒` : seconds === 1 ? "1 second" : `${seconds} seconds`;
}

function formatServiceCallDuration(seconds: number, locale: "zh-Hans" | "en"): string {
  const isZh = locale === "zh-Hans";
  if (seconds < 60) {
    return isZh ? `${seconds} 秒` : `${seconds}s`;
  }
  const mins = Math.floor(seconds / 60);
  const secs = seconds % 60;
  if (mins < 60) {
    if (secs === 0) return isZh ? `${mins} 分钟` : `${mins}m`;
    return isZh ? `${mins} 分 ${secs} 秒` : `${mins}m ${secs}s`;
  }
  const hours = Math.floor(mins / 60);
  const remMins = mins % 60;
  if (remMins === 0) return isZh ? `${hours} 小时` : `${hours}h`;
  return isZh ? `${hours} 小时 ${remMins} 分钟` : `${hours}h ${remMins}m`;
}

export function formatServiceAction(action: TGServiceAction, locale: "zh-Hans" | "en"): string {
  const isZh = locale === "zh-Hans";
  const title = (action.title ?? "").trim();
  const targets = (action.targets ?? []).filter((t) => Boolean(t?.trim()));
  switch (action.kind) {
    case "topic_create":
      if (title) return isZh ? `创建了话题「${action.title}」` : `created topic "${action.title}"`;
      return isZh ? "创建了新话题" : "created a new topic";
    case "topic_edit_title":
      if (title) return isZh ? `将话题名称修改为「${action.title}」` : `changed topic name to "${action.title}"`;
      return isZh ? "更新了话题信息" : "updated topic info";
    case "topic_closed":
      return isZh ? "关闭了话题" : "closed the topic";
    case "topic_reopened":
      return isZh ? "重新打开了话题" : "reopened the topic";
    case "topic_hidden":
      return isZh ? "隐藏了常规话题" : "hid the General topic";
    case "topic_unhidden":
      return isZh ? "显示了常规话题" : "unhid the General topic";
    case "topic_edit":
      return isZh ? "更新了话题信息" : "updated topic info";
    case "joined_by_request":
      return isZh ? "通过入群申请加入了群组" : "joined the group by request";
    case "joined_by_link":
      return isZh ? "通过邀请链接加入了群组" : "joined the group via invite link";
    case "add_user_self":
      return isZh ? "加入了群组" : "joined the group";
    case "add_users":
      if (targets.length > 0) {
        return isZh
          ? `邀请了 ${targets.join("、")} 加入群组`
          : `invited ${targets.join(", ")} to the group`;
      }
      return isZh ? "新成员加入了群组" : "A new member joined the group";
    case "add_users_unknown":
      return isZh ? "新成员加入了群组" : "A new member joined the group";
    case "remove_user_self":
      return isZh ? "退出了群组" : "left the group";
    case "remove_user":
      if (targets.length > 0) {
        return isZh
          ? `将 ${targets.join("、")} 移出了群组`
          : `removed ${targets.join(", ")} from the group`;
      }
      return isZh ? "成员退出了群组" : "A member left the group";
    case "remove_user_unknown":
      return isZh ? "成员退出了群组" : "A member left the group";
    case "edit_title":
      if (title) return isZh ? `将群组名称修改为「${action.title}」` : `changed group name to "${action.title}"`;
      return isZh ? "修改了群组名称" : "changed the group name";
    case "edit_photo":
      return isZh ? "更换了群组头像" : "updated the group photo";
    case "delete_photo":
      return isZh ? "移除了群组头像" : "removed the group photo";
    case "pin_message":
      return isZh ? "置顶了一条消息" : "pinned a message";
    case "boost_apply":
      if (action.count && action.count > 0) {
        return isZh
          ? `为群组助力了 ${action.count} 次`
          : `boosted the group ${action.count} ${action.count === 1 ? "time" : "times"}`;
      }
      return isZh ? "为群组提供了助力" : "boosted the group";
    case "set_messages_ttl":
      if (!action.durationSec || action.durationSec <= 0) {
        return isZh ? "关闭了消息自动删除" : "disabled auto-delete messages";
      }
      return isZh
        ? `设置了消息自动删除（${formatServiceTTLDuration(action.durationSec, locale)}）`
        : `set messages to auto-delete after ${formatServiceTTLDuration(action.durationSec, locale)}`;
    case "group_call_start":
      return isZh ? "发起了语音/视频通话" : "started a voice/video chat";
    case "group_call_end":
      if (action.durationSec && action.durationSec > 0) {
        return isZh
          ? `结束了语音/视频通话（${formatServiceCallDuration(action.durationSec, locale)}）`
          : `ended a voice/video chat (${formatServiceCallDuration(action.durationSec, locale)})`;
      }
      return isZh ? "结束了语音/视频通话" : "ended a voice/video chat";
    case "group_call_scheduled":
      return isZh ? "预约了一场语音/视频通话" : "scheduled a voice/video chat";
    case "invite_to_group_call":
      return isZh ? "邀请成员加入语音/视频通话" : "invited members to the voice/video chat";
    case "channel_create":
      if (title) return isZh ? `创建了频道「${action.title}」` : `created channel "${action.title}"`;
      return isZh ? "创建了频道" : "created the channel";
    case "chat_create":
      if (title) return isZh ? `创建了群组「${action.title}」` : `created group "${action.title}"`;
      return isZh ? "创建了群组" : "created the group";
    case "chat_migrate_to":
      return isZh ? "群组已升级为超级群组" : "Group upgraded to supergroup";
    case "channel_migrate_from":
      if (title) return isZh ? `由群组「${action.title}」升级而来` : `Upgraded from group "${action.title}"`;
      return isZh ? "由普通群组升级而来" : "Upgraded from a basic group";
    case "custom":
      return (action.customText ?? "").trim() || (isZh ? "系统消息" : "System message");
    case "contact_sign_up":
      return isZh ? "加入了 Telegram" : "joined Telegram";
    case "screenshot_taken":
      return isZh ? "截取了屏幕" : "took a screenshot";
    case "history_clear":
      return isZh ? "清空了聊天记录" : "cleared the chat history";
    case "phone_call":
      if (action.video) return isZh ? "视频通话" : "Video call";
      return isZh ? "语音通话" : "Voice call";
    case "set_chat_theme":
      return isZh ? "更改了聊天主题" : "changed the chat theme";
    case "set_chat_wallpaper":
      return isZh ? "更改了聊天背景" : "changed the chat wallpaper";
    default:
      return isZh ? "系统消息" : "System message";
  }
}

const ACTORLESS_SYSTEM_MESSAGES = new Set([
  // Legacy Chinese actorless strings (persisted DB rows)
  "群组已升级为超级群组",
  "由普通群组升级而来",
  "新成员加入了群组",
  "成员退出了群组",
  "系统消息",
  "语音通话",
  "视频通话",
  "语音/视频通话",
  // English fallback actorless strings (rows without serviceAction)
  "Group upgraded to supergroup",
  "Upgraded from a basic group",
  "A new member joined the group",
  "A member left the group",
  "System message",
  "Voice call",
  "Video call",
  "Voice/video call",
  // Bot API complete-sentence / passive system messages (internal/mapper/bot.go)
  "Topic icon updated",
  "Topic closed",
  "Topic reopened",
  "General topic hidden",
  "General topic unhidden",
]);

const COMPLETE_SENTENCE_SYSTEM_PATTERNS = [
  /^由群组「/,
  /^Upgraded from group "/,
  /^Topic created:\s/i,
  /^Topic renamed to:\s/i,
  /^Chat title changed to\s/i,
  /\S+\s+joined the chat$/i,
  /\S+\s+left the chat$/i,
  /\S+\s+changed the chat title\b/i,
  /\S+\s+updated the chat photo$/i,
  /\S+\s+removed the chat photo$/i,
  /\S+\s+pinned a message$/i,
];

function hasSystemActorIdentity(
  senderName?: string,
  senderUsername?: string,
  senderLabel?: string,
): boolean {
  if (!senderName?.trim() && !senderUsername?.trim()) return false;
  if (!senderLabel || senderLabel === "Unknown") return false;
  return true;
}

function shouldPrependSystemActor(
  content: string,
  senderName?: string,
  senderUsername?: string,
  senderLabel?: string,
): boolean {
  const trimmed = content.trim();
  if (!trimmed) return false;
  if (!hasSystemActorIdentity(senderName, senderUsername, senderLabel)) return false;
  if (trimmed.startsWith(senderLabel!)) return false;
  if (ACTORLESS_SYSTEM_MESSAGES.has(trimmed)) return false;
  if (COMPLETE_SENTENCE_SYSTEM_PATTERNS.some((re) => re.test(trimmed))) return false;
  return true;
}

export interface MessageItemProps {
  group: MessageGroup;
  accountType?: AccountType;
  chatType?: ChatType;
  sessionUsername?: string;
  senderAvatarURL?: string;
  readOnly: boolean;
  fromBackup?: boolean;
  isContinuation?: boolean;
  canDelete?: boolean;
  readOutboxMaxID?: number;
  canTranscribe?: boolean;
  liveTranscript?: string;
  isPinned?: boolean;
  highlighted?: boolean;
  flashing?: boolean;
  highlightQuote?: { text: string; offset?: number };
  onReply: (message: Message) => void;
  onEdit: (message: Message) => void;
  onDelete?: (message: Message) => void;
  onReact: (message: Message, reaction: { emoji?: string; customEmojiID?: string; remove?: boolean }) => void;
  onPin?: (message: Message, currentlyPinned: boolean) => void;
  onForward?: (message: Message) => void;
  onReport?: (message: Message) => void;
  onPollVoted?: () => void;
  onJumpToMessage?: (messageID: string) => void;
  onJumpToReply?: (reply: ReplyRef, fromMessageID: string) => void;
  onSelectSender?: (sender: SelectedSender) => void;
  onOpenMention?: (username: string) => void;
  onOpenMentionUser?: (userID: string, label: string, anchorRect: DOMRect, sourceMessage: Message) => void;
  onOpenTelegramLink?: (url: string) => boolean;
  onClickBotCommand?: (command: string) => void;
  onOpenLightbox: (items: MkLightboxItem[], startIndex: number) => void;
}

function areMessageItemPropsEqual(prev: MessageItemProps, next: MessageItemProps): boolean {
  const prevKeys = Object.keys(prev) as Array<keyof MessageItemProps>;
  const nextKeys = Object.keys(next) as Array<keyof MessageItemProps>;
  if (prevKeys.length !== nextKeys.length) return false;
  for (const key of prevKeys) {
    if (key === "group") {
      if (!areMessageGroupsEqual(prev.group, next.group)) return false;
      continue;
    }
    if (key === "highlightQuote") {
      const a = prev.highlightQuote;
      const b = next.highlightQuote;
      if (a !== b && (a?.text !== b?.text || a?.offset !== b?.offset)) return false;
      continue;
    }
    if (!Object.is(prev[key], next[key])) return false;
  }
  return true;
}

function MessageItemImpl({
  group,
  accountType,
  chatType,
  sessionUsername,
  senderAvatarURL,
  readOnly,
  fromBackup = false,
  isContinuation = false,
  canDelete = false,
  readOutboxMaxID = 0,
  canTranscribe = false,
  liveTranscript,
  isPinned = false,
  highlighted,
  flashing,
  highlightQuote,
  onReply,
  onEdit,
  onDelete,
  onReact,
  onPin,
  onForward,
  onReport,
  onPollVoted,
  onJumpToMessage,
  onJumpToReply,
  onSelectSender,
  onOpenMention,
  onOpenMentionUser,
  onOpenTelegramLink,
  onClickBotCommand,
  onOpenLightbox,
}: MessageItemProps) {
  const { locale, openExternal, copyText, toast } = useHostContext();
  const { getAvatarOverride, reconnectEpoch } = useAvatarOverrides();
  const copy = getCopy(locale);
  const [reactPickerOpen, setReactPickerOpen] = useState(false);
  const [moreMenuOpen, setMoreMenuOpen] = useState(false);

  const message = group.primary;
  const tg = getMessageTelegram(message);
  const numericMsgID = /^\d+$/.test(message.id) ? Number(message.id) : 0;
  const isOutgoingRead =
    Boolean(tg?.read) ||
    (readOutboxMaxID > 0 && numericMsgID > 0 && numericMsgID <= readOutboxMaxID);
  const effectivePinned = Boolean(isPinned || tg?.pinned);
  const isConfirmedUser = accountType === "user";
  const isConfirmedAccount = isConfirmedUser || accountType === "bot";
  const messageLink = buildTelegramMessageLink(message.sessionID, message.id, sessionUsername, chatType);

  const messageMoreItems: ActionMenuEntry[] = (() => {
    if (!isConfirmedAccount || readOnly) return [];
    const items: ActionMenuEntry[] = [];
    if (message.content?.trim()) {
      items.push({
        id: "copy-text",
        testId: `msg-action-copy-text-${message.id}`,
        label: copy.actionCopyText,
        icon: <mk-icon name="copy" size={14} />,
        onSelect: () => {
          void copyText(message.content).then(() => toast.success(copy.copiedToast));
        },
      });
    }
    if (messageLink) {
      items.push({
        id: "copy-link",
        testId: `msg-action-copy-link-${message.id}`,
        label: copy.actionCopyMessageLink,
        icon: <mk-icon name="link-2" size={14} />,
        onSelect: () => {
          void copyText(messageLink).then(() => toast.success(copy.copiedToast));
        },
      });
    }
    if (onPin) {
      items.push({
        id: "pin",
        testId: `msg-action-pin-${message.id}`,
        label: effectivePinned ? copy.actionUnpinMessage : copy.actionPinMessage,
        icon: <mk-icon name={effectivePinned ? "pin-off" : "pin"} size={14} />,
        onSelect: () => onPin(message, effectivePinned),
      });
    }
    if (onForward) {
      items.push({
        id: "forward",
        testId: `msg-action-forward-${message.id}`,
        label: copy.actionForwardMessage,
        icon: <mk-icon name="forward" size={14} />,
        onSelect: () => onForward(message),
      });
    }
    const hasReport = Boolean(isConfirmedUser && onReport);
    const hasDelete = Boolean(canDelete && onDelete);
    if (hasReport || hasDelete) {
      if (items.length > 0) items.push({ kind: "separator", id: "sep-danger" });
      if (hasReport && onReport) {
        items.push({
          id: "report",
          testId: `msg-action-report-${message.id}`,
          label: copy.actionReportMessage,
          icon: <FlagIcon size={14} />,
          danger: true,
          onSelect: () => onReport(message),
        });
      }
      if (hasDelete && onDelete) {
        items.push({
          id: "delete",
          testId: `msg-action-delete-${message.id}`,
          label: copy.actionDeleteMessage,
          icon: <mk-icon name="trash" size={14} />,
          danger: true,
          onSelect: () => onDelete(message),
        });
      }
    }
    return items;
  })();

  const reply = resolveMessageReply(message);
  const linkPreview = message.payload?.link;
  const transcript = message.payload?.transcript || liveTranscript;
  const isVoiceOrVideoNoteWithoutMedia =
    group.albumMedia.length === 0 &&
    (message.type === "voice" || message.type === "video_note" || Boolean(tg?.isVideoNote));
  const { title: senderLabel, handle: senderHandle } = formatPeerLabel(
    message.senderName,
    tg?.senderUsername,
    message.senderID || "Unknown",
  );

  const avatarOverride = getAvatarOverride(message.senderID);
  const effectiveAvatarURL = avatarOverride.url || senderAvatarURL || "";
  const avatarKey = `${message.senderID || senderLabel}:${effectiveAvatarURL}:${avatarOverride.epoch}:${reconnectEpoch}`;
  const hasVisualSticker =
    message.type === "sticker" &&
    group.albumMedia.some((m) => m.media.type === "sticker");

  const handleSenderClick = (ev: React.MouseEvent<HTMLElement>) => {
    if (!onSelectSender || !message.senderID) return;
    const r = ev.currentTarget.getBoundingClientRect();
    onSelectSender({
      id: message.senderID,
      name: senderLabel,
      username: tg?.senderUsername,
      avatarURL: effectiveAvatarURL,
      isSelf: message.isSelf,
      sourceSessionID: message.sessionID,
      sourceMessageID: message.id,
      anchorRect: {
        top: r.top,
        left: r.left,
        right: r.right,
        bottom: r.bottom,
        width: r.width,
        height: r.height,
      },
    });
  };
  const senderClickable = Boolean(onSelectSender && message.senderID);

  if (message.type === "system") {
    const serviceAction = tg?.serviceAction;
    const systemContent = serviceAction ? formatServiceAction(serviceAction, locale) : message.content;
    const showSystemActor = serviceAction
      ? !ACTORLESS_SERVICE_ACTION_KINDS.has(serviceAction.kind) &&
        Boolean(systemContent.trim()) &&
        hasSystemActorIdentity(message.senderName, tg?.senderUsername, senderLabel)
      : shouldPrependSystemActor(
          systemContent,
          message.senderName,
          tg?.senderUsername,
          senderLabel,
        );
    return (
      <div
        data-mk-key={message.id}
        data-message-id={message.id}
        data-flashing={flashing ? "true" : undefined}
        className={`relative flex items-center justify-center px-6 py-1.5 text-xs text-muted-foreground transition-colors ${
          flashing ? "tg-msg-flash" : highlighted ? "bg-selected/70" : ""
        }`}
      >
        <span className="text-center">
          {showSystemActor && (
            <>
              {senderClickable ? (
                <button
                  type="button"
                  data-testid="system-message-actor"
                  onClick={handleSenderClick}
                  className="cursor-pointer border-0 bg-transparent p-0 font-medium text-foreground hover:underline"
                >
                  {senderLabel}
                </button>
              ) : (
                <span
                  data-testid="system-message-actor"
                  className="font-medium text-foreground"
                >
                  {senderLabel}
                </span>
              )}
              {" "}
            </>
          )}
          <span>{systemContent}</span>
        </span>
      </div>
    );
  }

  const forwardLabel = tg?.forward
    ? formatPeerLabel(tg.forward.fromName, tg.forward.fromUsername, tg.forward.fromId || "Unknown")
    : undefined;

  const maxMessageID = getMessageGroupMaxID(group);

  return (
    <article
      data-mk-key={message.id}
      data-message-id={message.id}
      data-max-msg-id={maxMessageID}
      data-is-self={message.isSelf ? "true" : undefined}
      data-continuation={isContinuation ? "true" : undefined}
      data-flashing={flashing ? "true" : undefined}
      className={`tg-msg-row tg-msg-hover group relative flex items-start gap-3 px-6 transition-colors ${
        isContinuation ? "pb-[3px] pt-0.5" : "pb-[3px] pt-2"
      } ${flashing ? "tg-msg-flash" : highlighted ? "bg-selected/70" : ""}`}
    >
      <div className="w-8 shrink-0">
        {isContinuation ? (
          <span
            data-testid={`continuation-time-${message.id}`}
            className="tabular block text-center text-[10.5px] leading-[22px] text-muted-foreground opacity-0 transition-opacity group-hover:opacity-100 group-focus-within:opacity-100"
          >
            {formatShortTime(message.time, locale)}
          </span>
        ) : senderClickable ? (
          <button
            type="button"
            data-testid={`sender-avatar-btn-${message.id}`}
            aria-label={senderLabel}
            onClick={handleSenderClick}
            className="mt-0.5 block shrink-0 cursor-pointer rounded-full border-0 bg-transparent p-0 transition-opacity hover:opacity-85"
          >
            <mk-avatar
              key={avatarKey}
              src={effectiveAvatarURL}
              name={senderLabel}
              seed={message.senderID || senderLabel}
              size={32}
              shape="circle"
              className="pointer-events-none block"
            />
          </button>
        ) : (
          <mk-avatar
            key={avatarKey}
            src={effectiveAvatarURL}
            name={senderLabel}
            seed={message.senderID || senderLabel}
            size={32}
            shape="circle"
            className="mt-0.5 block shrink-0"
          />
        )}
      </div>

      <div className="flex min-w-0 flex-1 flex-col items-start gap-[5px]">
        {/* Header line (hidden on <=5 min same-sender continuation messages) */}
        {!isContinuation && (
          <div className="flex max-w-full flex-wrap items-center gap-1.5">
            {senderClickable ? (
              <button
                type="button"
                data-testid={`sender-name-btn-${message.id}`}
                onClick={handleSenderClick}
                className="truncate border-0 bg-transparent p-0 text-left text-sm font-medium text-foreground hover:underline"
              >
                {senderLabel}
              </button>
            ) : (
              <span className="truncate text-sm font-medium text-foreground">{senderLabel}</span>
            )}
            {senderHandle && (
              <span
                data-testid={`sender-username-${message.id}`}
                className="truncate text-xs text-muted-foreground"
              >
                {senderHandle}
              </span>
            )}
            {message.isSelf && (
              <span className="inline-flex h-[18px] items-center rounded bg-muted px-1.5 text-[11px] font-medium text-muted-foreground">
                {copy.youBadge}
              </span>
            )}
            <span className="tabular inline-flex items-center gap-1 text-xs text-muted-foreground">
              <span>{formatShortTime(message.time, locale)}</span>
              {tg?.editedAt && (
                <span title={formatDateTime(tg.editedAt, locale)}>{copy.editedLabel}</span>
              )}
              {message.isSelf &&
                (isOutgoingRead ? (
                  <span
                    data-testid={`msg-receipt-read-${message.id}`}
                    aria-label={copy.receiptRead}
                    title={copy.receiptRead}
                    className="inline-flex items-center text-muted-foreground"
                  >
                    <mk-icon name="check-check" size={14} />
                  </span>
                ) : (
                  <span
                    data-testid={`msg-receipt-sent-${message.id}`}
                    aria-label={copy.receiptSent}
                    title={copy.receiptSent}
                    className="inline-flex items-center text-muted-foreground"
                  >
                    <mk-icon name="check" size={14} />
                  </span>
                ))}
            </span>
          </div>
        )}

        {/* Forward origin */}
        {tg?.forward && forwardLabel && (
          <div
            data-testid="forward-header"
            className="flex max-w-full flex-wrap items-center gap-1 text-xs text-muted-foreground"
          >
            <mk-icon name="forward" size={12} className="shrink-0" />
            <span>{copy.forwardedFrom(forwardLabel.title)}</span>
            {forwardLabel.handle && (
              <span className="truncate text-xs text-muted-foreground">{forwardLabel.handle}</span>
            )}
          </div>
        )}

        {/* Full Reply / Partial Quote card */}
        {reply && (
          <ReplyBlock
            reply={reply}
            onJump={(ref) => {
              if (onJumpToReply) {
                onJumpToReply(ref, message.id);
              } else if (ref.messageID && onJumpToMessage) {
                onJumpToMessage(ref.messageID);
              }
            }}
          />
        )}

        {/* Media / Album / Voice / VideoNote */}
        {group.albumMedia.length > 0 && (
          <AlbumMediaGrid
            items={group.albumMedia}
            isVideoNote={tg?.isVideoNote}
            isAnimation={tg?.isAnimation}
            stickerAlt={message.type === "sticker" ? message.content?.trim() : undefined}
            waveform={tg?.waveform}
            voiceCafRef={tg?.voiceCafRef}
            fromBackup={fromBackup}
            transcript={transcript}
            sessionID={message.sessionID}
            messageID={message.id}
            canTranscribe={canTranscribe}
            onOpenLightbox={onOpenLightbox}
          />
        )}

        {isVoiceOrVideoNoteWithoutMedia && (
          <VoiceTranscribeControls
            sessionID={message.sessionID}
            messageID={message.id}
            transcript={transcript}
            canTranscribe={canTranscribe}
          />
        )}

        {/* Rich Text with UTF-16 entities (skip redundant [Poll] question body and stickerAlt text) */}
        {message.content && !hasVisualSticker && !isRedundantPollContent(message.content, tg?.poll) && (
          <div data-msg-text-body={message.id} className="max-w-full">
            <RichText
              text={message.content}
              entities={tg?.entities}
              highlightQuote={highlightQuote}
              onOpenMention={onOpenMention}
              onOpenMentionUser={
                onOpenMentionUser
                  ? (userID, label, rect) => onOpenMentionUser(userID, label, rect, message)
                  : onSelectSender
                    ? (userID, label, rect) =>
                        onSelectSender({
                          id: userID,
                          name: label,
                          sourceSessionID: message.sessionID,
                          sourceMessageID: message.id,
                          anchorRect: {
                            top: rect.top,
                            left: rect.left,
                            right: rect.right,
                            bottom: rect.bottom,
                            width: rect.width,
                            height: rect.height,
                          },
                        })
                    : undefined
              }
              onOpenTelegramLink={onOpenTelegramLink}
              onClickBotCommand={onClickBotCommand}
            />
          </div>
        )}

        {/* Link Preview */}
        <LinkPreviewCard link={linkPreview} onOpenExternal={(url) => void openExternal(url)} />

        {/* Poll */}
        <PollCard
          poll={tg?.poll}
          sessionID={message.sessionID}
          messageID={message.id}
          accountType={accountType}
          readOnly={readOnly}
          onVoted={onPollVoted}
        />

        {/* Inline Keyboard */}
        <InlineKeyboard
          rows={tg?.inlineKeyboard}
          sessionID={message.sessionID}
          messageID={message.id}
          accountType={accountType}
          readOnly={readOnly}
        />

        {/* Reactions */}
        <ReactionsBar
          reactions={tg?.reactions}
          readOnly={readOnly}
          onToggleReaction={(r: MessageReaction) =>
            onReact(message, {
              ...(r.emoji ? { emoji: r.emoji } : {}),
              ...(r.customEmojiId ? { customEmojiID: r.customEmojiId } : {}),
              remove: r.chosen,
            })
          }
          onAddReaction={() => {
            setMoreMenuOpen(false);
            setReactPickerOpen((v) => !v);
          }}
          addReactionExpanded={reactPickerOpen}
        />
      </div>

      {/* Floating message action toolbar — aligned to prototype: [回应, 回复, (编辑), 更多 ···] */}
      {!readOnly && (
        <div
          className={`tg-msg-actions absolute -top-3 right-5 z-10 flex items-center gap-0.5 rounded-card bg-popover p-0.5 shadow-popover ${
            reactPickerOpen || moreMenuOpen ? "!opacity-100" : ""
          }`}
          role="toolbar"
          aria-label={`Actions for message ${message.id}`}
        >
          <div className="relative">
            <button
              type="button"
              aria-label={copy.reactAction}
              title={copy.reactAction}
              aria-expanded={reactPickerOpen}
              onClick={() => {
                setMoreMenuOpen(false);
                setReactPickerOpen((v) => !v);
              }}
              className="inline-flex size-7 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
            >
              <mk-icon name="smile" size={14} />
            </button>
            {reactPickerOpen && (
              <ReactionPicker
                reactions={tg?.reactions}
                onSelect={(emoji, alreadyChosen) => {
                  onReact(message, { emoji, remove: alreadyChosen });
                }}
                onClose={() => setReactPickerOpen(false)}
              />
            )}
          </div>

          <button
            type="button"
            aria-label={copy.replyAction}
            title={copy.replyAction}
            onClick={() => onReply(message)}
            className="inline-flex size-7 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
          >
            <mk-icon name="reply" size={14} />
          </button>

          {tg?.canEdit && (
            <button
              type="button"
              aria-label={copy.editAction}
              title={copy.editAction}
              onClick={() => onEdit(message)}
              className="inline-flex size-7 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
            >
              <PencilIcon size={14} />
            </button>
          )}

          {messageMoreItems.length > 0 && (
            <div className="relative">
              <button
                type="button"
                data-testid={`msg-more-btn-${message.id}`}
                aria-label={copy.actionMore}
                title={copy.actionMore}
                aria-haspopup="menu"
                aria-expanded={moreMenuOpen}
                onClick={() => {
                  setReactPickerOpen(false);
                  setMoreMenuOpen((v) => !v);
                }}
                className="inline-flex size-7 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
              >
                <mk-icon name="ellipsis" size={14} />
              </button>
              <ActionMenu
                open={moreMenuOpen}
                items={messageMoreItems}
                ariaLabel={copy.actionMore}
                align="right"
                widthClass="w-[188px]"
                testId={`msg-more-menu-${message.id}`}
                onClose={() => setMoreMenuOpen(false)}
              />
            </div>
          )}
        </div>
      )}
    </article>
  );
}

export const MessageItem = memo(MessageItemImpl, areMessageItemPropsEqual);
