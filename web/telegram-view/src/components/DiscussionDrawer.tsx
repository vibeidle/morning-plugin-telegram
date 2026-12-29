import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState } from "react";
import {
  fetchPostComments,
  fetchSessionDetail,
  isToolNotFoundError,
  reactMessage,
  sendMessage,
} from "@/bridge/api";
import { useHostContext } from "@/bridge/host-context";
import type { InspectorLayoutMode } from "@/hooks/useInspectorLayout";
import { formatDateTime, formatPeerLabel, formatShortTime, resolveMessageReply } from "@/lib/format";
import { getCopy } from "@/locales/i18n";
import {
  getMessageTelegram,
  getSessionTelegram,
  type Message,
  type MessageReaction,
  type Session,
} from "@/types/telegram";
import { EmojiPickerPopover } from "./EmojiPickerPopover";
import { ReactionsBar } from "./MessageWidgets";
import { ReactionPicker } from "./ReactionPicker";
import { ReplyBlock } from "./ReplyBlock";
import { RichText } from "./RichText";
import { insertCommandIntoText } from "./TelegramComposer";
import type { SelectedSender } from "./UserProfilePopover";

interface SubmitCommentVars {
  postKey: string;
  sessionID: string;
  messageID: string;
  discussionSessionID: string;
  replyToMessageID: string;
  text: string;
}

const RAW_NUMERIC_CHANNEL_ID = /^-?\d+$/;

function resolveFriendlyDiscussionLabel(session?: Session): string | undefined {
  if (!session) return undefined;
  const username = getSessionTelegram(session)?.username?.trim();
  if (username) return `@${username.replace(/^@/, "")}`;
  const name = session.name?.trim();
  if (name && !RAW_NUMERIC_CHANNEL_ID.test(name)) return name;
  return undefined;
}

export function DiscussionDrawer({
  post,
  sessions,
  readOnly,
  layoutMode = "docked",
  floatBottomClearance = false,
  onSelectSender,
  onOpenSession,
  onOpenMention,
  onOpenTelegramLink,
  onClose,
}: {
  post: Message | null;
  sessions?: readonly Session[];
  readOnly: boolean;
  layoutMode?: InspectorLayoutMode;
  floatBottomClearance?: boolean;
  onSelectSender?: (sender: SelectedSender) => void;
  onOpenSession?: (sessionID: string) => void;
  onOpenMention?: (username: string) => void;
  onOpenTelegramLink?: (url: string) => boolean;
  onClose: () => void;
}) {
  const { channelID, locale, toast } = useHostContext();
  const copy = getCopy(locale);
  const queryClient = useQueryClient();

  const tg = post ? getMessageTelegram(post) : undefined;
  const replies = tg?.replies;
  const sessionID = post?.sessionID ?? "";
  const messageID = post?.id ?? "";
  const postKey = post ? `${sessionID}:${messageID}` : "";

  const [commentText, setCommentText] = useState("");
  const [replyToComment, setReplyToComment] = useState<Message | null>(null);
  const [commentEmojiOpen, setCommentEmojiOpen] = useState(false);
  const [openReactionCommentID, setOpenReactionCommentID] = useState<string | null>(null);
  const commentInputRef = useRef<HTMLInputElement>(null);
  const activePostKeyRef = useRef(postKey);
  const composingRef = useRef(false);
  const justEndedRef = useRef(false);
  const endedAtRef = useRef(0);

  // Isolate draft and reply target whenever the active broadcast post changes (M9).
  useEffect(() => {
    activePostKeyRef.current = postKey;
    setCommentText("");
    setReplyToComment(null);
  }, [postKey]);

  const commentsQuery = useInfiniteQuery({
    queryKey: ["post-comments", sessionID, messageID],
    enabled: Boolean(post && sessionID && messageID),
    retry: false,
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam }) =>
      fetchPostComments({
        sessionID,
        messageID,
        ...(pageParam ? { before: pageParam } : {}),
        limit: 50,
      }),
    getNextPageParam: (lastPage) => {
      const p = lastPage.pagination;
      if (p?.has_more_before && p.before_cursor) {
        return p.before_cursor;
      }
      return undefined;
    },
  });

  // Flatten paginated comment pages into chronological order [oldest ... newest], deduplicating by sessionID:id.
  const comments = useMemo(() => {
    const pages = commentsQuery.data?.pages ?? [];
    if (pages.length === 0) return [];
    const seen = new Set<string>();
    const out: Message[] = [];
    for (let i = pages.length - 1; i >= 0; i -= 1) {
      const items = pages[i]?.items ?? [];
      for (const item of items) {
        const key = `${item.sessionID}:${item.id}`;
        if (seen.has(key)) continue;
        seen.add(key);
        out.push(item);
      }
    }
    return out;
  }, [commentsQuery.data]);

  const sendCommentMutation = useMutation({
    mutationFn: async (vars: SubmitCommentVars) => {
      return sendMessage({
        sessionID: vars.discussionSessionID,
        content: vars.text,
        replyToMessageID: vars.replyToMessageID,
      });
    },
    onSuccess: (_data, vars) => {
      if (activePostKeyRef.current === vars.postKey) {
        setCommentText("");
        setReplyToComment(null);
      }
      void queryClient.invalidateQueries({
        queryKey: ["post-comments", vars.sessionID, vars.messageID],
      });
      void queryClient.invalidateQueries({
        queryKey: ["messages", channelID, vars.sessionID],
      });
    },
    onError: (err) => {
      void toast.error(err instanceof Error ? err.message : copy.errSendComment);
    },
  });

  const reactCommentMutation = useMutation({
    mutationFn: ({
      commentSessionID,
      commentMessageID,
      reaction,
    }: {
      commentSessionID: string;
      commentMessageID: string;
      reaction: MessageReaction;
    }) =>
      reactMessage({
        sessionID: commentSessionID,
        messageID: commentMessageID,
        ...(reaction.emoji ? { emoji: reaction.emoji } : {}),
        ...(reaction.customEmojiId ? { customEmojiID: reaction.customEmojiId } : {}),
        remove: reaction.chosen,
      }),
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["post-comments", sessionID, messageID],
      });
    },
    onError: (err) => {
      void toast.error(err instanceof Error ? err.message : copy.errReact);
    },
  });

  // M1: Read authoritative discussionSessionID & discussionRootMessageID strictly from
  // post.comments server metadata (scoped to current postKey via queryKey) or the post's own replies
  // payload — NEVER guess root message ID from any comment's replyTo!
  const authoritativeMeta = useMemo(() => {
    let discSess = replies?.discussionSessionID || "";
    let discRoot = replies?.discussionRootMessageID || "";
    const pages = commentsQuery.data?.pages ?? [];
    for (const p of pages) {
      if (p.discussionSessionID) discSess = p.discussionSessionID;
      if (p.discussionRootMessageID) discRoot = p.discussionRootMessageID;
    }
    return {
      discussionSessionID: discSess || undefined,
      discussionRootMessageID: discRoot || undefined,
    };
  }, [commentsQuery.data, replies?.discussionSessionID, replies?.discussionRootMessageID]);

  const resolvedDiscussionSessionID = authoritativeMeta.discussionSessionID;
  const discussionSessionInList = useMemo(
    () =>
      resolvedDiscussionSessionID
        ? sessions?.find((s) => s.id === resolvedDiscussionSessionID)
        : undefined,
    [sessions, resolvedDiscussionSessionID],
  );
  const discussionSessionDetailQuery = useQuery({
    queryKey: ["session-detail", channelID, resolvedDiscussionSessionID ?? ""],
    enabled: Boolean(post && resolvedDiscussionSessionID && !discussionSessionInList),
    retry: false,
    staleTime: 60_000,
    queryFn: ({ signal }) => fetchSessionDetail(resolvedDiscussionSessionID!, signal),
  });
  const linkedGroupLabel = resolveFriendlyDiscussionLabel(
    discussionSessionInList ?? discussionSessionDetailQuery.data?.data,
  );

  if (!post) return null;

  const toolMissing = commentsQuery.isError && isToolNotFoundError(commentsQuery.error);
  const resolvedDiscussionRootID = authoritativeMeta.discussionRootMessageID;
  const canComment = Boolean(
    !toolMissing &&
      replies?.canComment &&
      resolvedDiscussionSessionID &&
      resolvedDiscussionRootID &&
      !readOnly,
  );

  const handleInsertCommentCommand = (command: string) => {
    if (!canComment) return;
    const input = commentInputRef.current;
    const { text: nextText, caret } = insertCommandIntoText(
      commentText,
      command,
      input?.selectionStart,
      input?.selectionEnd,
    );
    setCommentText(nextText);
    input?.focus();
    requestAnimationFrame(() => {
      const el = commentInputRef.current;
      if (!el) return;
      el.focus();
      el.setSelectionRange(caret, caret);
    });
  };

  const handleSubmit = () => {
    const trimmed = commentText.trim();
    if (
      !trimmed ||
      !canComment ||
      !resolvedDiscussionSessionID ||
      !resolvedDiscussionRootID ||
      sendCommentMutation.isPending
    ) {
      return;
    }
    sendCommentMutation.mutate({
      postKey,
      sessionID,
      messageID,
      discussionSessionID: resolvedDiscussionSessionID,
      replyToMessageID: replyToComment?.id ?? resolvedDiscussionRootID,
      text: trimmed,
    });
  };

  const isFloating = layoutMode === "float";
  const drawerClassName = isFloating
    ? `tg-slide-in tg-ring-popover absolute right-2 top-2 ${floatBottomClearance ? "bottom-[72px]" : "bottom-2"} z-20 flex w-[348px] max-w-[calc(100%-16px)] flex-col overflow-hidden rounded-dialog bg-popover text-popover-foreground shadow-popover`
    : "tg-slide-in relative flex h-full w-[348px] max-w-full shrink-0 flex-col border-l border-border bg-background text-foreground";

  return (
    <aside
      data-testid="discussion-drawer"
      data-layout-mode={layoutMode}
      aria-label={copy.commentsDrawerTitle}
      className={drawerClassName}
    >
      <header className="flex h-11 shrink-0 items-center justify-between gap-1.5 border-b border-border-subtle pl-4 pr-2">
        <div className="flex min-w-0 flex-1 items-center gap-1.5">
          <h2 className="m-0 flex shrink-0 items-center gap-1.5 text-sm font-semibold text-foreground">
            <span>{copy.commentsDrawerTitle}</span>
            {replies && <span className="tabular font-medium text-muted-foreground">{replies.count}</span>}
          </h2>
          {resolvedDiscussionSessionID && onOpenSession ? (
            <button
              type="button"
              data-testid="discussion-linked-group"
              title={linkedGroupLabel ? copy.commentsLinkedTo(linkedGroupLabel) : copy.commentsViewInGroup}
              onClick={() => onOpenSession(resolvedDiscussionSessionID)}
              className="ml-auto inline-flex h-[26px] max-w-[140px] shrink items-center truncate rounded-control px-2 text-xs text-muted-foreground transition-colors hover:bg-hover hover:text-foreground"
            >
              <span className="truncate">{linkedGroupLabel || copy.commentsViewInGroup}</span>
            </button>
          ) : linkedGroupLabel ? (
            <span
              data-testid="discussion-linked-group"
              className="ml-auto truncate text-xs text-muted-foreground"
            >
              {copy.commentsLinkedTo(linkedGroupLabel)}
            </span>
          ) : null}
        </div>
        <button
          type="button"
          aria-label={copy.closeLabel}
          onClick={onClose}
          className="inline-flex size-7 shrink-0 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
        >
          <mk-icon name="x" size={15} />
        </button>
      </header>

      <div className="flex min-h-0 flex-1 flex-col gap-3 overflow-y-auto px-4 py-3">
        <div className="tg-surface flex flex-col gap-1 rounded-control border border-border-subtle px-3 py-2">
          <span className="tabular text-xs text-muted-foreground">{formatDateTime(post.time, locale)}</span>
          <p className="m-0 line-clamp-3 text-xs leading-relaxed text-foreground">{post.content}</p>
        </div>

        {commentsQuery.isPending ? (
          <div className="py-6 text-center text-xs text-muted-foreground">{copy.commentsLoading}</div>
        ) : toolMissing ? (
          <div
            data-testid="comments-unavailable"
            className="rounded-control border border-border bg-muted/40 p-3 text-xs text-muted-foreground"
          >
            {copy.commentsUnavailable}
          </div>
        ) : commentsQuery.isError ? (
          <div className="rounded-control border border-border bg-destructive-soft p-3 text-xs text-destructive">
            {commentsQuery.error instanceof Error ? commentsQuery.error.message : copy.errLoadComments}
          </div>
        ) : comments.length === 0 ? (
          <div className="py-6 text-center text-xs text-muted-foreground">{copy.commentsEmpty}</div>
        ) : (
          <div className="flex flex-col gap-3">
            {commentsQuery.hasNextPage && (
              <button
                type="button"
                data-testid="load-more-comments-btn"
                disabled={commentsQuery.isFetchingNextPage}
                onClick={() => void commentsQuery.fetchNextPage()}
                className="inline-flex h-7 w-full items-center justify-center gap-1.5 rounded-control border border-input bg-background px-2.5 text-xs font-medium text-foreground transition-colors hover:bg-muted disabled:opacity-60"
              >
                <mk-icon name="rotate-ccw" size={12} />
                <span>
                  {commentsQuery.isFetchingNextPage ? copy.commentsLoadingMore : copy.commentsLoadMore}
                </span>
              </button>
            )}
            {comments.map((comment) => {
              const ctg = getMessageTelegram(comment);
              const reply = resolveMessageReply(comment);
              const { title: commentSenderName, handle: commentSenderHandle } = formatPeerLabel(
                comment.senderName,
                ctg?.senderUsername,
                comment.senderID || "?",
              );
              const commentAvatarURL = ctg?.senderAvatarURL || "";
              const clickable = Boolean(onSelectSender && comment.senderID);
              const openSender = (ev: React.MouseEvent<HTMLElement>) => {
                if (!onSelectSender || !comment.senderID) return;
                const r = ev.currentTarget.getBoundingClientRect();
                onSelectSender({
                  id: comment.senderID,
                  name: commentSenderName,
                  username: ctg?.senderUsername,
                  avatarURL: commentAvatarURL || undefined,
                  isSelf: comment.isSelf,
                  sourceSessionID: comment.sessionID,
                  sourceMessageID: comment.id,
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
              return (
                <div
                  key={`${comment.sessionID}:${comment.id}`}
                  data-testid={`comment-item-${comment.id}`}
                  className="flex items-start gap-2.5"
                >
                  {clickable ? (
                    <button
                      type="button"
                      aria-label={commentSenderName}
                      onClick={openSender}
                      className="shrink-0 cursor-pointer rounded-full border-0 bg-transparent p-0 transition-opacity hover:opacity-85"
                    >
                      <mk-avatar
                        src={commentAvatarURL}
                        name={commentSenderName}
                        seed={comment.senderID || comment.id}
                        size={28}
                        shape="circle"
                        className="pointer-events-none block"
                      />
                    </button>
                  ) : (
                    <mk-avatar
                      src={commentAvatarURL}
                      name={commentSenderName}
                      seed={comment.senderID || comment.id}
                      size={28}
                      shape="circle"
                      className="shrink-0"
                    />
                  )}
                  <div className="flex min-w-0 flex-1 flex-col gap-1">
                    <div className="flex items-center gap-1.5">
                      {clickable ? (
                        <button
                          type="button"
                          onClick={openSender}
                          className="truncate border-0 bg-transparent p-0 text-left text-xs font-semibold text-foreground hover:underline"
                        >
                          {commentSenderName}
                        </button>
                      ) : (
                        <span className="truncate text-xs font-semibold text-foreground">
                          {commentSenderName}
                        </span>
                      )}
                      {commentSenderHandle && (
                        <span className="truncate text-xs text-muted-foreground">
                          {commentSenderHandle}
                        </span>
                      )}
                      <span className="tabular text-xs text-muted-foreground">
                        {formatShortTime(comment.time, locale)}
                      </span>
                    </div>
                    {reply && (
                      <ReplyBlock
                        reply={reply}
                        testId="comment-quote-block"
                        interactive={false}
                      />
                    )}
                    <RichText
                      text={comment.content}
                      entities={ctg?.entities}
                      className="wrap-anywhere text-sm leading-5 text-foreground"
                      onOpenMention={onOpenMention}
                      onOpenMentionUser={
                        onSelectSender
                          ? (userID, label, rect) =>
                              onSelectSender({
                                id: userID,
                                name: label,
                                sourceSessionID: comment.sessionID,
                                sourceMessageID: comment.id,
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
                      onClickBotCommand={canComment ? handleInsertCommentCommand : undefined}
                    />
                    <ReactionsBar
                      reactions={ctg?.reactions}
                      readOnly={readOnly}
                      onToggleReaction={(reaction) =>
                        reactCommentMutation.mutate({
                          commentSessionID: comment.sessionID,
                          commentMessageID: comment.id,
                          reaction,
                        })
                      }
                    />
                    {canComment && (
                      <div className="relative flex items-center gap-2.5 pt-0.5">
                        <button
                          type="button"
                          data-testid={`reply-comment-${comment.id}`}
                          onClick={() => setReplyToComment(comment)}
                          className="border-0 bg-transparent p-0 text-[11px] font-medium text-muted-foreground transition-colors hover:text-foreground"
                        >
                          {copy.replyAction}
                        </button>
                        <div className="relative">
                          <button
                            type="button"
                            data-testid={`react-comment-${comment.id}`}
                            aria-label={copy.reactAction}
                            title={copy.reactAction}
                            aria-expanded={openReactionCommentID === comment.id}
                            onClick={() =>
                              setOpenReactionCommentID((prev) =>
                                prev === comment.id ? null : comment.id,
                              )
                            }
                            className="inline-flex size-5 items-center justify-center rounded-control text-muted-foreground transition-colors hover:bg-hover hover:text-foreground"
                          >
                            <mk-icon name="smile" size={12} />
                          </button>
                          {openReactionCommentID === comment.id && (
                            <ReactionPicker
                              align="left"
                              reactions={ctg?.reactions}
                              onSelect={(emoji, alreadyChosen) =>
                                reactCommentMutation.mutate({
                                  commentSessionID: comment.sessionID,
                                  commentMessageID: comment.id,
                                  reaction: { emoji, count: 1, chosen: alreadyChosen },
                                })
                              }
                              onClose={() => setOpenReactionCommentID(null)}
                            />
                          )}
                        </div>
                      </div>
                    )}
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </div>

      {canComment && (
        <div className="shrink-0 border-t border-border p-3">
          {replyToComment && (
            <div
              data-testid="comment-reply-banner"
              className="tg-surface mb-2 flex items-center justify-between gap-2 rounded-control border border-border-subtle px-2.5 py-1.5 text-xs"
            >
              <div className="flex min-w-0 items-center gap-1.5">
                <mk-icon name="reply" size={12} className="shrink-0 text-muted-foreground" />
                <span className="shrink-0 font-medium text-foreground">
                  {copy.composerReplyBanner(replyToComment.senderName || replyToComment.senderID || "")}
                </span>
                <span className="min-w-0 truncate text-muted-foreground">{replyToComment.content}</span>
              </div>
              <button
                type="button"
                aria-label={copy.composerCancel}
                onClick={() => setReplyToComment(null)}
                className="inline-flex size-5 shrink-0 items-center justify-center rounded-control text-muted-foreground hover:bg-hover hover:text-foreground"
              >
                <mk-icon name="x" size={12} />
              </button>
            </div>
          )}
          <div className="relative flex items-center gap-1 rounded-card border border-input bg-background py-1 pl-1.5 pr-1">
            <div className="relative">
              <button
                type="button"
                data-testid="comment-emoji-btn"
                aria-label={copy.composerEmoji}
                title={copy.composerEmoji}
                aria-expanded={commentEmojiOpen}
                onClick={() => setCommentEmojiOpen((v) => !v)}
                className="inline-flex size-7 shrink-0 items-center justify-center rounded-control text-muted-foreground transition-colors hover:bg-hover hover:text-foreground"
              >
                <mk-icon name="smile" size={15} />
              </button>
              {commentEmojiOpen && (
                <EmojiPickerPopover
                  align="left"
                  onPick={(emoji) => {
                    const input = commentInputRef.current;
                    if (!input) {
                      setCommentText((prev) => `${prev}${emoji}`);
                      return;
                    }
                    const start = input.selectionStart ?? commentText.length;
                    const end = input.selectionEnd ?? start;
                    const next = `${commentText.slice(0, start)}${emoji}${commentText.slice(end)}`;
                    setCommentText(next);
                    const nextPos = start + emoji.length;
                    requestAnimationFrame(() => {
                      input.focus();
                      input.setSelectionRange(nextPos, nextPos);
                    });
                  }}
                  onClose={() => setCommentEmojiOpen(false)}
                />
              )}
            </div>
            <input
              ref={commentInputRef}
              type="text"
              value={commentText}
              onChange={(ev) => setCommentText(ev.target.value)}
              onCompositionStart={() => {
                composingRef.current = true;
                justEndedRef.current = false;
              }}
              onCompositionEnd={() => {
                composingRef.current = false;
                justEndedRef.current = true;
                endedAtRef.current = performance.now();
              }}
              onKeyDown={(ev) => {
                const composing =
                  composingRef.current || ev.nativeEvent.isComposing || ev.keyCode === 229;
                if (ev.key !== "Enter") {
                  justEndedRef.current = false;
                  return;
                }
                if (ev.shiftKey || composing) return;
                if (justEndedRef.current) {
                  justEndedRef.current = false;
                  if (performance.now() - endedAtRef.current < 50) return;
                }
                ev.preventDefault();
                handleSubmit();
              }}
              aria-label={copy.commentPlaceholder}
              placeholder={copy.commentPlaceholder}
              className="min-w-0 flex-1 border-0 bg-transparent text-sm text-foreground outline-none placeholder:text-muted-foreground"
            />
            <button
              type="button"
              disabled={!commentText.trim() || sendCommentMutation.isPending}
              onClick={handleSubmit}
              aria-label={copy.commentSend}
              title={copy.commentSend}
              className="inline-flex size-7 shrink-0 items-center justify-center rounded-control bg-primary text-primary-foreground transition-opacity hover:opacity-90 disabled:opacity-50"
            >
              <mk-icon name="arrow-up" size={15} />
            </button>
          </div>
        </div>
      )}
    </aside>
  );
}
