import { memo, useState } from "react";
import { useHostContext } from "@/bridge/host-context";
import { useAvatarOverrides } from "@/hooks/useAvatarOverrides";
import {
  areMessageGroupsEqual,
  formatCompactNumber,
  formatDateTime,
  formatShortTime,
  getMessageGroupMaxID,
  isRedundantPollContent,
  type MessageGroup,
} from "@/lib/format";
import { getCopy } from "@/locales/i18n";
import { getMessageTelegram, type AccountType, type Message, type MessageReaction } from "@/types/telegram";
import { ActionMenu, type ActionMenuEntry } from "./ActionMenu";
import { EyeIcon, FlagIcon } from "./Icons";
import { buildTelegramMessageLink } from "./MessageItem";
import {
  AlbumMediaGrid,
  InlineKeyboard,
  LinkPreviewCard,
  PollCard,
  ReactionsBar,
} from "./MessageWidgets";
import { ReactionPicker } from "./ReactionPicker";
import { RichText } from "./RichText";

export interface BroadcastCardProps {
  group: MessageGroup;
  accountType?: AccountType;
  channelTitle?: string;
  channelAvatarURL?: string;
  sessionUsername?: string;
  readOnly: boolean;
  fromBackup?: boolean;
  canDelete?: boolean;
  canTranscribe?: boolean;
  liveTranscript?: string;
  isPinned?: boolean;
  highlighted?: boolean;
  flashing?: boolean;
  discussionActive: boolean;
  onOpenComments: (message: Message) => void;
  onReact: (message: Message, reaction: { emoji?: string; customEmojiID?: string; remove?: boolean }) => void;
  onPin?: (message: Message, currentlyPinned: boolean) => void;
  onForward?: (message: Message) => void;
  onReport?: (message: Message) => void;
  onDelete?: (message: Message) => void;
  onPollVoted?: () => void;
  onOpenMention?: (username: string) => void;
  onOpenMentionUser?: (userID: string, label: string, anchorRect: DOMRect, sourceMessage: Message) => void;
  onOpenTelegramLink?: (url: string) => boolean;
  onClickBotCommand?: (command: string) => void;
  onOpenLightbox: (items: MkLightboxItem[], startIndex: number) => void;
}

function areBroadcastCardPropsEqual(prev: BroadcastCardProps, next: BroadcastCardProps): boolean {
  const prevKeys = Object.keys(prev) as Array<keyof BroadcastCardProps>;
  const nextKeys = Object.keys(next) as Array<keyof BroadcastCardProps>;
  if (prevKeys.length !== nextKeys.length) return false;
  for (const key of prevKeys) {
    if (key === "group") {
      if (!areMessageGroupsEqual(prev.group, next.group)) return false;
      continue;
    }
    if (!Object.is(prev[key], next[key])) return false;
  }
  return true;
}

function BroadcastCardImpl({
  group,
  accountType,
  channelTitle,
  channelAvatarURL,
  sessionUsername,
  readOnly,
  fromBackup = false,
  canDelete = false,
  canTranscribe = false,
  liveTranscript,
  isPinned = false,
  highlighted,
  flashing,
  discussionActive,
  onOpenComments,
  onReact,
  onPin,
  onForward,
  onReport,
  onDelete,
  onPollVoted,
  onOpenMention,
  onOpenMentionUser,
  onOpenTelegramLink,
  onClickBotCommand,
  onOpenLightbox,
}: BroadcastCardProps) {
  const { locale, openExternal, copyText, toast } = useHostContext();
  const { getAvatarOverride, reconnectEpoch } = useAvatarOverrides();
  const copy = getCopy(locale);
  const [reactPickerOpen, setReactPickerOpen] = useState(false);
  const [moreMenuOpen, setMoreMenuOpen] = useState(false);

  const message = group.primary;
  const tg = getMessageTelegram(message);
  const linkPreview = message.payload?.link;
  const replies = tg?.replies;
  const effectivePinned = Boolean(isPinned || tg?.pinned);
  const isConfirmedUser = accountType === "user";
  const isConfirmedAccount = isConfirmedUser || accountType === "bot";
  const messageLink = buildTelegramMessageLink(message.sessionID, message.id, sessionUsername, "channel");

  const postMoreItems: ActionMenuEntry[] = (() => {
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

  const displayTitle = channelTitle || message.senderName || "Channel";
  const channelAvatarOverride = getAvatarOverride(message.sessionID);
  const effectiveChannelAvatarURL = channelAvatarOverride.url || channelAvatarURL || "";
  const channelAvatarKey = `${message.sessionID}:${effectiveChannelAvatarURL}:${channelAvatarOverride.epoch}:${reconnectEpoch}`;
  const hasVisualSticker =
    message.type === "sticker" &&
    group.albumMedia.some((m) => m.media.type === "sticker");

  const maxMessageID = getMessageGroupMaxID(group);

  return (
    <article
      data-testid="broadcast-card"
      data-mk-key={message.id}
      data-message-id={message.id}
      data-max-msg-id={maxMessageID}
      data-is-self={message.isSelf ? "true" : undefined}
      data-flashing={flashing ? "true" : undefined}
      className={`tg-msg-row tg-msg-hover group relative flex items-start gap-3 px-6 pb-3 pt-2.5 transition-colors ${
        flashing ? "tg-msg-flash" : highlighted ? "bg-selected/60" : ""
      }`}
    >
      <mk-avatar
        key={channelAvatarKey}
        src={effectiveChannelAvatarURL}
        name={displayTitle}
        seed={message.sessionID}
        size={32}
        shape="circle"
        className="mt-0.5 shrink-0"
      />

      <div className="flex min-w-0 flex-1 flex-col items-start gap-1.5">
        <div className="tabular flex max-w-full flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
          <span className="truncate text-sm font-medium text-foreground">{displayTitle}</span>
          <span title={formatDateTime(message.time, locale)}>{formatShortTime(message.time, locale)}</span>
          {tg?.pinned && (
            <span className="inline-flex items-center gap-1">
              <mk-icon name="pin" size={12} />
              <span>{copy.pinnedLabel}</span>
            </span>
          )}
          {tg?.editedAt && <span>{copy.editedLabel}</span>}
        </div>

        {/* Broadcast channel paragraphs are left-aligned with max-w-[78ch] (SPEC §6.1) */}
        {message.content && !hasVisualSticker && !isRedundantPollContent(message.content, tg?.poll) && (
          <RichText
            text={message.content}
            entities={tg?.entities}
            className="wrap-anywhere max-w-[78ch] whitespace-pre-wrap text-sm leading-[1.6] text-foreground"
            onOpenMention={onOpenMention}
            onOpenMentionUser={
              onOpenMentionUser
                ? (userID, label, rect) => onOpenMentionUser(userID, label, rect, message)
                : undefined
            }
            onOpenTelegramLink={onOpenTelegramLink}
            onClickBotCommand={onClickBotCommand}
          />
        )}

        {group.albumMedia.length > 0 && (
          <AlbumMediaGrid
            items={group.albumMedia}
            isVideoNote={tg?.isVideoNote}
            isAnimation={tg?.isAnimation}
            stickerAlt={message.type === "sticker" ? message.content?.trim() : undefined}
            waveform={tg?.waveform}
            voiceCafRef={tg?.voiceCafRef}
            fromBackup={fromBackup}
            transcript={message.payload?.transcript || liveTranscript}
            sessionID={message.sessionID}
            messageID={message.id}
            canTranscribe={canTranscribe}
            onOpenLightbox={onOpenLightbox}
          />
        )}

        <LinkPreviewCard link={linkPreview} onOpenExternal={(url) => void openExternal(url)} />

        <PollCard
          poll={tg?.poll}
          sessionID={message.sessionID}
          messageID={message.id}
          accountType={accountType}
          readOnly={readOnly}
          onVoted={onPollVoted}
        />

        <InlineKeyboard
          rows={tg?.inlineKeyboard}
          sessionID={message.sessionID}
          messageID={message.id}
          accountType={accountType}
          readOnly={readOnly}
        />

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

        {/* Post metadata tight below content */}
        {(typeof tg?.views === "number" || typeof tg?.forwards === "number" || tg?.postAuthor) && (
          <div className="tabular mt-0.5 flex flex-wrap items-center gap-3.5 text-xs text-muted-foreground">
            {typeof tg?.views === "number" && (
              <span className="inline-flex items-center gap-1">
                <EyeIcon size={13} />
                <span>{copy.viewsCount(formatCompactNumber(tg.views))}</span>
              </span>
            )}
            {typeof tg?.forwards === "number" && (
              <span className="inline-flex items-center gap-1">
                <mk-icon name="forward" size={13} />
                <span>{copy.forwardsCount(formatCompactNumber(tg.forwards))}</span>
              </span>
            )}
            {tg?.postAuthor && <span>{copy.postAuthorLabel(tg.postAuthor)}</span>}
          </div>
        )}

        {/* Comments trigger tight below metadata (neutral surface, never pushed to far right) */}
        {replies && (
          <button
            type="button"
            data-testid="open-comments-btn"
            aria-expanded={discussionActive}
            onClick={() => onOpenComments(message)}
            className={`tabular mt-0.5 inline-flex h-8 items-center gap-2 rounded-card border border-border px-2.5 text-[12.5px] font-medium text-foreground transition-colors ${
              discussionActive
                ? "bg-selected font-semibold"
                : "bg-muted hover:bg-hover"
            }`}
          >
            <mk-icon name="message-square" size={13} className="text-muted-foreground" />
            <span>{copy.commentsButton(replies.count)}</span>
            <mk-icon name="chevron-right" size={13} className="text-muted-foreground" />
          </button>
        )}
      </div>

      {/* Floating hover actions aligned with prototype */}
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

          {postMoreItems.length > 0 && (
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
                items={postMoreItems}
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

export const BroadcastCard = memo(BroadcastCardImpl, areBroadcastCardPropsEqual);
