export type AccountType = "bot" | "user";
export type TelegramEngine = "bot_api" | "mtproto_user" | "mtproto_bot";
export type ConnectionState =
  | "connected"
  | "connecting"
  | "reconnecting"
  | "flood_wait"
  | "auth_expired"
  | "frozen"
  | "webhook_conflict"
  | "proxy_error"
  | "stopped";

export type ChatType = "private" | "bot" | "group" | "supergroup" | "channel";
export type HistorySyncState = "idle" | "running" | "paused_flood_wait" | "complete" | "error";
export type MembershipStatus = "joined" | "left" | "preview";
export type MessageContextDirection = "around" | "older" | "newer";

export interface BotCommand {
  command: string;
  description: string;
  botUsername?: string;
}

export interface ChannelTelegramPayload {
  accountType: AccountType;
  engine: TelegramEngine;
  username?: string;
  phoneMasked?: string;
  canReadAllGroupMessages?: boolean;
  premium?: boolean;
  dcID?: number;
  botCommands?: BotCommand[];
  connectionState: ConnectionState;
  directorySyncState?: "syncing" | "ready";
  floodWaitUntil?: string;
  stateDetail?: string;
}

export interface Channel {
  id: string;
  channelType?: string;
  type?: string;
  accountID?: string;
  selfID?: string;
  displayName?: string;
  name?: string;
  avatarURL?: string;
  online?: boolean;
  payload?: {
    telegram?: ChannelTelegramPayload;
    [key: string]: unknown;
  };
}

export interface HistorySyncStatus {
  state: HistorySyncState;
  syncedCount: number;
  oldestMessageTime?: string;
  retryAfterSeconds: number;
  error: string;
}

export interface SessionTelegramPayload {
  chatType: ChatType;
  username?: string;
  usernames?: string[];
  membership?: MembershipStatus;
  pinned?: boolean;
  pinnedOrder?: number;
  archived?: boolean;
  muted?: boolean;
  muteUntil?: number;
  pinnedMsgID?: number;
  onlineCount?: number;
  inviteLink?: string;
  boostLevel?: number;
  unreadCount?: number;
  unreadMentionsCount?: number;
  canPost?: boolean;
  canPinMessages?: boolean;
  canDeleteMessages?: boolean;
  isBlocked?: boolean;
  isDeleted?: boolean;
  readInboxMaxID?: number;
  readOutboxMaxID?: number;
  lastMsgID?: number;
  isForum?: boolean;
  linkedDiscussionSessionID?: string;
  memberCount?: number;
  membersPartial?: boolean;
  botCommands?: BotCommand[];
  historySync?: HistorySyncStatus;
}

export interface Session {
  id: string;
  channelID?: string;
  indexingState?: string;
  name?: string;
  avatarURL?: string;
  contactID?: string;
  groupID?: string;
  lastMessageTime?: string;
  content: string;
  payload?: {
    telegram?: SessionTelegramPayload;
    [key: string]: unknown;
  };
}

export type MessageEntityType =
  | "bold"
  | "italic"
  | "underline"
  | "strikethrough"
  | "code"
  | "pre"
  | "text_link"
  | "url"
  | "mention"
  | "spoiler"
  | "blockquote"
  | "custom_emoji"
  | "bot_command";

export interface MessageEntity {
  type: MessageEntityType | (string & {});
  offset: number;
  length: number;
  url?: string;
  language?: string;
  customEmojiRef?: string;
  userID?: string;
}

export interface MessageReplies {
  count: number;
  discussionSessionID?: string;
  discussionRootMessageID?: string;
  canComment: boolean;
}

export interface MessageForward {
  fromId?: string;
  fromName?: string;
  fromUsername?: string;
  messageID?: string;
  date?: string;
}

export interface ReplyRef {
  messageID?: string;
  sessionID?: string;
  senderID?: string;
  senderName?: string;
  senderUsername?: string;
  sourceTitle?: string;
  mediaType?: string;
  fileName?: string;
  thumbRef?: string;
  snippet?: string;
  isQuote?: boolean;
  quoteEntities?: MessageEntity[];
  quoteOffset?: number;
  replyToSelf?: boolean;
  deleted?: boolean;
}

export type TelegramReplyRef = ReplyRef;

export interface SendQuoteOption {
  text: string;
  offset?: number;
  entities?: MessageEntity[];
}

export interface ReplyDraft {
  message: Message;
  quote?: SendQuoteOption;
}

export type InlineKeyboardButtonKind =
  | "url"
  | "callback"
  | "copy_text"
  | "switch_inline"
  | "web_app"
  | "unsupported";

export interface InlineKeyboardButton {
  text: string;
  kind: InlineKeyboardButtonKind | (string & {});
  url?: string;
  callbackData?: string;
  copyText?: string;
}

export interface MessageReaction {
  emoji?: string;
  customEmojiId?: string;
  customEmojiRef?: string;
  count: number;
  chosen: boolean;
}

export interface MessagePollOption {
  optionId: string;
  text: string;
  voterCount: number;
  chosen: boolean;
}

export interface MessagePoll {
  pollId: string;
  question: string;
  closed: boolean;
  publicVoters: boolean;
  multipleChoice: boolean;
  quiz: boolean;
  revotingDisabled?: boolean;
  totalVoters: number;
  correctOptionIds: string[];
  solution: string;
  options: MessagePollOption[];
}

export interface TelegramMediaPreview {
  thumb?: string;
  stripped?: string;
}

export interface TGServiceAction {
  kind: string;
  targets?: string[];
  title?: string;
  count?: number;
  durationSec?: number;
  video?: boolean;
  customText?: string;
}

export interface MessageTelegramPayload {
  groupedId?: string;
  entities?: MessageEntity[];
  hasMediaSpoiler?: boolean;
  isVideoNote?: boolean;
  isAnimation?: boolean;
  waveform?: number[];
  mediaPreviews?: TelegramMediaPreview[];
  voiceCafRef?: string;
  editedAt?: string;
  canEdit?: boolean;
  read?: boolean;
  sent?: boolean;
  views?: number;
  forwards?: number;
  postAuthor?: string;
  pinned?: boolean;
  replies?: MessageReplies;
  forward?: MessageForward;
  inlineKeyboard?: InlineKeyboardButton[][];
  reactions?: MessageReaction[];
  poll?: MessagePoll;
  senderAvatarURL?: string;
  senderUsername?: string;
  reply?: ReplyRef;
  serviceAction?: TGServiceAction;
}

export interface MessageQuote {
  messageID?: string;
  senderID?: string;
  senderName?: string;
  time?: string;
  type?: string;
  content?: string;
}

export interface MessageLinkPreview {
  url?: string;
  source?: string;
  siteName?: string;
  title?: string;
  description?: string;
  thumbnail?: string;
  image?: string;
}

export interface MessageLocation {
  latitude?: number;
  longitude?: number;
  name?: string;
  address?: string;
}

export interface MessageContactCard {
  name?: string;
  phone?: string;
  contactID?: string;
}

export interface MessagePayloadEnvelope {
  quote?: MessageQuote;
  link?: MessageLinkPreview;
  location?: MessageLocation;
  contact?: MessageContactCard;
  transcript?: string;
  telegram?: MessageTelegramPayload;
  [key: string]: unknown;
}

export interface MessageMention {
  contactID?: string;
  name?: string;
  isSelf?: boolean;
  all?: boolean;
}

export interface Message {
  id: string;
  channelID?: string;
  sessionID: string;
  subsessionID?: string;
  sessionName?: string;
  senderID?: string;
  senderName?: string;
  isSelf?: boolean;
  isMentionSelf?: boolean;
  time?: string;
  type: string;
  content: string;
  media?: MkMediaItem[];
  mentions?: MessageMention[];
  replyTo?: string;
  payload?: MessagePayloadEnvelope;
}

export interface Pagination {
  has_more_before?: boolean;
  has_more_after?: boolean;
  has_more?: boolean;
  before_cursor?: string;
  after_cursor?: string;
  next_cursor?: string;
  nextCursor?: string;
}

export interface Page<T> {
  items: T[];
  pagination?: Pagination;
  total?: number;
}

export interface PostCommentsPage extends Page<Message> {
  discussionSessionID?: string;
  discussionRootMessageID?: string;
}

export interface ForumTopic {
  subsessionID: string;
  anchorMessageID: string;
  title: string;
  iconColor?: number;
  iconEmojiID?: string | number;
  closed?: boolean;
  pinned?: boolean;
  hidden?: boolean;
  unreadCount?: number;
  readInboxMaxID?: number;
  replyCount?: number;
  lastReplyTime?: string;
  lastReplyPreview?: string;
  oldestMessageTime?: string;
  historyExhausted?: boolean;
}

export interface TopicListResponse {
  items: ForumTopic[];
}

export interface ChatFolder {
  folderID: number;
  title: string;
  emoticon?: string;
  pinnedSessionIDs?: string[];
  includeSessionIDs?: string[];
  excludeSessionIDs?: string[];
}

export interface FolderListResponse {
  items: ChatFolder[];
}

export interface SyncConversationResponse {
  fetchedMessages: number;
  oldestCoveredMsgID?: string;
  historyExhausted: boolean;
}

export interface CallbackClickResponse {
  message?: string;
  url?: string;
  alert?: boolean;
}

export interface PollVoteResponse {
  ok: boolean;
  poll: MessagePoll;
}

export interface MessageEditResponse {
  message: Message;
}

export interface MessageDeleteResponse {
  deletedIDs: string[];
}

export interface MessageContextResponse {
  items: Message[];
  targetFound: boolean;
  targetDeleted?: boolean;
  hasOlder: boolean;
  hasNewer: boolean;
  oldestID?: string;
  newestID?: string;
  offlineBoundary?: boolean;
  source: "local" | "remote_context";
}

export interface ContactTelegramPayload {
  username?: string;
  usernames?: string[];
  phone?: string;
  isBot?: boolean;
  isMutualContact?: boolean;
  isDeleted?: boolean;
  isBlocked?: boolean;
}

export interface Contact {
  id: string;
  name?: string;
  displayName?: string;
  avatarURL?: string;
  isContact?: boolean;
  phones?: string[];
  signature?: string;
  payload?: {
    telegram?: ContactTelegramPayload;
    username?: string;
    usernames?: string[];
    phone?: string;
    isBot?: boolean;
    isDeleted?: boolean;
    [key: string]: unknown;
  };
}

export interface GroupTelegramPayload {
  username?: string;
  usernames?: string[];
  memberCount?: number;
  chatType?: ChatType;
  isForum?: boolean;
  membership?: MembershipStatus;
}

export interface Group {
  id: string;
  name?: string;
  displayName?: string;
  avatarURL?: string;
  payload?: {
    telegram?: GroupTelegramPayload;
    username?: string;
    usernames?: string[];
    memberCount?: number;
    chatType?: ChatType;
    isForum?: boolean;
    [key: string]: unknown;
  };
}

export interface PeerResolveResponse {
  sessionID: string;
  chatType: ChatType;
  title: string;
  username?: string;
  usernames?: string[];
  contactID?: string;
  groupID?: string;
  messageID?: string;
  session?: Session;
}

// --- Channel View v2 PR #2a Types (SPEC §3.4 & §3.5 & §4.2) ---

export type PresenceKind =
  | "online"
  | "recently"
  | "last_week"
  | "last_month"
  | "offline"
  | "hidden"
  | "bot"
  | "unknown";

export interface UserPresence {
  kind: PresenceKind | (string & {});
  lastSeenAt?: string;
  expiresAt?: string;
}

export interface BotProfileInfo {
  description?: string;
  privacyMode: "commands_only" | "all_group_messages" | "unknown" | (string & {});
  canJoinGroups: boolean;
  commands?: BotCommand[];
}

export interface PinnedMessageSummary {
  messageID: string;
  subsessionID?: string;
  senderName?: string;
  senderUsername?: string;
  mediaType?: string;
  snippet: string;
  time?: string;
}

export type PeerKind = "user" | "bot" | "group" | "supergroup" | "channel";

export interface PeerProfile {
  peerID: string;
  peerKind: PeerKind | (string & {});
  title: string;
  username?: string;
  usernames?: string[];
  avatarURL?: string;
  bio?: string;
  phone?: string;
  isSelf?: boolean;
  isContact?: boolean;
  isMutualContact?: boolean;
  isDeleted?: boolean;
  isBlocked?: boolean;
  hasDirectSession?: boolean;
  membership?: MembershipStatus;
  muted: boolean;
  muteUntil?: number;
  memberCount?: number;
  onlineCount?: number;
  canViewMembers?: boolean;
  canInviteUsers?: boolean;
  canPost?: boolean;
  canPinMessages?: boolean;
  canDeleteMessages?: boolean;
  isForum?: boolean;
  inviteLink?: string;
  linkedDiscussionSessionID?: string;
  linkedDiscussionTitle?: string;
  linkedDiscussionUsername?: string;
  commonChatsCount?: number;
  boostLevel?: number;
  pinnedMessage?: PinnedMessageSummary;
  presence?: UserPresence;
  botInfo?: BotProfileInfo;
  scope?: "" | "bot_limited" | "local_cached" | (string & {});
}

export type GroupMemberRole = "owner" | "admin" | "member";
export type GroupMemberFilter = "recent" | "admins" | "bots" | "search";

export interface GroupMemberItem {
  userID: string;
  name: string;
  username?: string;
  usernames?: string[];
  avatarURL?: string;
  role: GroupMemberRole | (string & {});
  customTitle?: string;
  isBot?: boolean;
  isSelf?: boolean;
  presence?: UserPresence;
}

export interface CommonGroupItem {
  sessionID: string;
  chatType: "group" | "supergroup" | (string & {});
  title: string;
  username?: string;
  avatarURL?: string;
  memberCount?: number;
}

export interface PeerPresenceResponse {
  items: Record<string, UserPresence>;
}

export interface GroupMembersResponse {
  members: GroupMemberItem[];
  totalCount: number;
  hasMore: boolean;
  nextOffset?: number;
  hidden?: boolean;
  scope?: string;
}

export interface CommonGroupsResponse {
  groups: CommonGroupItem[];
  hasMore: boolean;
  nextMaxID?: number;
}

export interface OnlineCountResponse {
  onlineCount: number;
  cachedAt?: string;
}

export interface BoostsStatusResponse {
  level: number;
  currentLevelBoosts: number;
  boosts: number;
  nextLevelBoosts: number;
  myBoostCount?: number;
  boostURL?: string;
}

export interface PinnedMessagesResponse {
  items: PinnedMessageSummary[];
  totalCount: number;
}

export type SessionStateChangeKind =
  | "mute"
  | "pin"
  | "block"
  | "membership"
  | "profile"
  | "read_outbox"
  | "read_inbox"
  | "history";

export interface MarkSessionReadResponse {
  ok?: boolean;
  readInboxMaxID?: number;
  unreadCount?: number;
  topicReadInboxMaxID?: number;
  topicUnreadCount?: number;
}

export interface SessionStateUpdatedEvent {
  sessionID?: string;
  peerID?: string;
  subsessionID?: string;
  changed: SessionStateChangeKind[];
  readInboxMaxID?: number;
  unreadCount?: number;
  topicReadInboxMaxID?: number;
  topicUnreadCount?: number;
}

// --- Channel View v2 PR #2b Write Action Types (SPEC §4.3) ---

export const MUTE_FOREVER_UNTIL = 2147483647;

export interface PeerNotifySetResponse {
  ok: boolean;
  muted?: boolean;
  muteUntil?: number;
}

export type ContactManageAction = "add" | "delete";

export interface ContactManageResponse {
  ok: boolean;
  isContact?: boolean;
}

export interface PeerBlockResponse {
  ok: boolean;
  isBlocked?: boolean;
}

export interface GroupInviteSkipped {
  userID: string;
  reason: string;
}

export interface GroupInviteResponse {
  ok: boolean;
  invited: string[];
  skipped: GroupInviteSkipped[];
}

export type SessionLeaveAction = "leave" | "join";
export type SessionLeaveStatus = "left" | "joined" | "request_sent" | "verification_required";

export interface SessionLeaveResponse {
  status: SessionLeaveStatus;
  session?: Session;
  botID?: string;
  botUsername?: string;
}

export type PeerReportReason =
  | "spam"
  | "violence"
  | "pornography"
  | "child_abuse"
  | "copyright"
  | "fake"
  | "other";

export interface PeerReportResponse {
  ok: boolean;
}

export type MessageReportStatus = "choose_option" | "add_comment" | "reported";

export interface MessageReportOption {
  text: string;
  option: string;
}

export interface MessageReportResponse {
  status: MessageReportStatus;
  title?: string;
  option?: string;
  options?: MessageReportOption[];
  commentOptional?: boolean;
}

export interface MessageForwardResponse {
  ok?: boolean;
  messageIDs?: string[];
  messages?: Message[];
}

export interface MessagePinResponse {
  ok: boolean;
}

export interface PeerShareContactResponse {
  ok?: boolean;
  message?: Message;
}

// --- Channel View v2 PR #3 Shared Media, In-Chat Search & Voice Transcription Types (SPEC §3.4, §4.2–§4.3) ---

export type SharedCountBucket =
  | "media"
  | "files"
  | "links"
  | "voice"
  | "polls"
  | "gifs"
  | "music";

export type SharedMediaKind =
  | "media"
  | "photos"
  | "videos"
  | "files"
  | "links"
  | "music"
  | "voice"
  | "gifs"
  | "polls";

export type SharedMediaScope = "upstream" | "local_since_join" | "local_cached" | (string & {});

export interface SharedCountEntry {
  count: number;
  inexact?: boolean;
}

export interface SharedCountsResponse {
  counts: Record<string, SharedCountEntry>;
  scope?: SharedMediaScope;
}

export interface SharedMediaResponse {
  items: Message[];
  hasMore: boolean;
  nextOffsetID?: number;
  totalCount?: number;
  scope?: SharedMediaScope;
}

export type ChatSearchKind = "all" | SharedMediaKind;

export interface SearchHitMessage {
  message: Message;
  topicTitle?: string;
}

export interface SearchChatResponse {
  items: SearchHitMessage[];
  hasMore: boolean;
  nextOffsetID?: number;
  totalCount?: number;
  source: "upstream" | "local" | "empty" | (string & {});
}

export interface PublicPeerItem {
  peerID: string;
  peerKind: PeerKind | (string & {});
  title: string;
  username?: string;
  usernames?: string[];
  avatarURL?: string;
  memberCount?: number;
  alreadyJoined?: boolean;
}

export interface PublicPeerSearchResponse {
  items: PublicPeerItem[];
}

export interface TranscribeAudioResponse {
  status: "pending" | "done" | (string & {});
  text?: string;
  trialRemaining?: number;
  trialResetAt?: string;
}

export function isTelegramConnectionOnline(channel?: Channel): boolean {
  const chTg = getChannelTelegram(channel);
  if (chTg?.connectionState) {
    return chTg.connectionState === "connected";
  }
  return channel?.online !== false;
}

export function isUserUpstreamWritable(opts: {
  accountType?: AccountType;
  channel?: Channel;
  fromBackup?: boolean;
  canWrite?: boolean;
}): boolean {
  if (opts.accountType !== "user") return false;
  if (opts.fromBackup) return false;
  if (opts.canWrite === false) return false;
  return isTelegramConnectionOnline(opts.channel);
}

export function isBotUpstreamWritable(opts: {
  accountType?: AccountType;
  channel?: Channel;
  fromBackup?: boolean;
  canWrite?: boolean;
}): boolean {
  if (opts.accountType !== "bot") return false;
  if (opts.fromBackup) return false;
  if (opts.canWrite === false) return false;
  return isTelegramConnectionOnline(opts.channel);
}

export function canPinSessionMessages(opts: {
  upstreamWritable?: boolean;
  userUpstreamWritable?: boolean;
  session?: Session;
  profile?: PeerProfile;
}): boolean {
  const writable = opts.upstreamWritable ?? opts.userUpstreamWritable ?? false;
  if (!writable) return false;
  const sessTg = getSessionTelegram(opts.session);
  const membership = opts.profile?.membership ?? sessTg?.membership ?? "joined";
  if (membership !== "joined") return false;
  const explicit = opts.profile?.canPinMessages ?? sessTg?.canPinMessages;
  const chatType = sessTg?.chatType;
  if (chatType === "private" || chatType === "bot") {
    return explicit ?? true;
  }
  return explicit === true;
}

export function getPeerProfileUsernames(profile?: PeerProfile): string[] {
  return collectUniqueUsernames(profile?.username, profile?.usernames);
}

function collectUniqueUsernames(primary?: string, extra?: readonly string[]): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  const push = (raw?: string) => {
    if (typeof raw !== "string") return;
    const clean = raw.trim().replace(/^@+/, "");
    if (!clean) return;
    const key = clean.toLowerCase();
    if (seen.has(key)) return;
    seen.add(key);
    out.push(clean);
  };
  push(primary);
  if (Array.isArray(extra)) {
    for (const item of extra) push(item);
  }
  return out;
}

export function getChannelTelegram(channel?: Channel): ChannelTelegramPayload | undefined {
  return channel?.payload?.telegram;
}

export function getSessionTelegram(session?: Session): SessionTelegramPayload | undefined {
  return session?.payload?.telegram;
}

export function getMessageTelegram(message?: Message): MessageTelegramPayload | undefined {
  return message?.payload?.telegram;
}

export function getContactTelegram(contact?: Contact): ContactTelegramPayload | undefined {
  return contact?.payload?.telegram;
}

export function getGroupTelegram(group?: Group): GroupTelegramPayload | undefined {
  return group?.payload?.telegram;
}

export function getSessionUsernames(session?: Session): string[] {
  const tg = getSessionTelegram(session);
  return collectUniqueUsernames(tg?.username, tg?.usernames);
}

export function getContactUsernames(contact?: Contact): string[] {
  const tg = getContactTelegram(contact);
  const fromTg = collectUniqueUsernames(tg?.username, tg?.usernames);
  const fromTop = collectUniqueUsernames(contact?.payload?.username, contact?.payload?.usernames);
  return collectUniqueUsernames(fromTg[0], [...fromTg.slice(1), ...fromTop]);
}

export function getGroupUsernames(group?: Group): string[] {
  const tg = getGroupTelegram(group);
  const fromTg = collectUniqueUsernames(tg?.username, tg?.usernames);
  const fromTop = collectUniqueUsernames(group?.payload?.username, group?.payload?.usernames);
  return collectUniqueUsernames(fromTg[0], [...fromTg.slice(1), ...fromTop]);
}
