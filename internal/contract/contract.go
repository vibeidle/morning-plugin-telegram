package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/vibeidle/morning/pkg/channel/content"
	"github.com/vibeidle/morning/pkg/channel/model"
)

const (
	// DefaultMediaQuotaBytes is the default per-account media cache quota.
	// 0 means unlimited local disk cache (usage is still tracked and manually cleanable).
	DefaultMediaQuotaBytes int64 = 0
)

// AccountType enumerates supported Telegram account kinds.
const (
	AccountTypeBot  = "bot"
	AccountTypeUser = "user"
)

// Engine enumerates Telegram transport engines.
const (
	EngineBotAPI      = "bot_api"
	EngineMTProtoUser = "mtproto_user"
	EngineMTProtoBot  = "mtproto_bot"
)

// ConnectionState enumerates unified account connection states.
const (
	ConnectionStateConnected       = "connected"
	ConnectionStateConnecting      = "connecting"
	ConnectionStateReconnecting    = "reconnecting"
	ConnectionStateFloodWait       = "flood_wait"
	ConnectionStateAuthExpired     = "auth_expired"
	ConnectionStateFrozen          = "frozen"
	ConnectionStateWebhookConflict = "webhook_conflict"
	ConnectionStateProxyError      = "proxy_error"
	ConnectionStateStopped         = "stopped"
)

// ChatType enumerates Telegram chat categories.
const (
	ChatTypePrivate    = "private"
	ChatTypeBot        = "bot"
	ChatTypeGroup      = "group"
	ChatTypeSupergroup = "supergroup"
	ChatTypeChannel    = "channel"
)

// Membership enumerates conversation membership states (SPEC v2 §2.3).
const (
	MembershipJoined  = "joined"
	MembershipLeft    = "left"
	MembershipPreview = "preview"
)

// EventSessionStateUpdated is the single custom durable host event emitted on low-frequency
// Telegram session/peer state mutations (SPEC v2 §3.5).
const EventSessionStateUpdated = "telegram.session_state.updated"

// HistorySyncState enumerates conversation history backfill states.
const (
	HistorySyncStateIdle            = "idle"
	HistorySyncStateRunning         = "running"
	HistorySyncStatePausedFloodWait = "paused_flood_wait"
	HistorySyncStateComplete        = "complete"
	HistorySyncStateError           = "error"
)

// AuthState enumerates interactive login flow states.
const (
	AuthStatePendingScan  = "pending_scan"
	AuthStateNeedCode     = "need_code"
	AuthStateNeedPassword = "need_password"
	AuthStateAuthorized   = "authorized"
	AuthStateExpired      = "expired"
	AuthStateFailed       = "failed"
)

// CodeType enumerates Telegram login verification code channels.
const (
	CodeTypeApp   = "app"
	CodeTypeSMS   = "sms"
	CodeTypeEmail = "email"
	CodeTypeCall  = "call"
	CodeTypeOther = "other"
)

// ProxyMode enumerates supported global proxy modes.
const (
	ProxyModeSystem  = "system"
	ProxyModeDirect  = "direct"
	ProxyModeSOCKS5  = "socks5"
	ProxyModeHTTP    = "http"
	ProxyModeMTProxy = "mtproxy"
)

// BotCommand represents a Telegram slash command definition.
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
	BotUsername string `json:"botUsername,omitempty"`
}

// ChannelPayload represents channel.payload.telegram.
type ChannelPayload struct {
	AccountType             string       `json:"accountType"`
	Engine                  string       `json:"engine"`
	Username                string       `json:"username,omitempty"`
	PhoneMasked             string       `json:"phoneMasked,omitempty"`
	CanReadAllGroupMessages *bool        `json:"canReadAllGroupMessages,omitempty"`
	Premium                 bool         `json:"premium"`
	DCID                    int          `json:"dcID,omitempty"`
	BotCommands             []BotCommand `json:"botCommands,omitempty"`
	ConnectionState         string       `json:"connectionState"`
	DirectorySyncState      string       `json:"directorySyncState,omitempty"`
	FloodWaitUntil          string       `json:"floodWaitUntil,omitempty"`
	StateDetail             string       `json:"stateDetail"`
}

// ChannelPayloadEnvelope wraps channel.payload.telegram.
type ChannelPayloadEnvelope struct {
	Telegram *ChannelPayload `json:"telegram"`
}

// HistorySyncStatus represents session.payload.telegram.historySync.
type HistorySyncStatus struct {
	State             string `json:"state"`
	SyncedCount       int    `json:"syncedCount"`
	OldestMessageTime string `json:"oldestMessageTime,omitempty"`
	RetryAfterSeconds int    `json:"retryAfterSeconds"`
	Error             string `json:"error"`
}

// SessionPayload represents session.payload.telegram.
type SessionPayload struct {
	ChatType                  string             `json:"chatType"`
	Username                  string             `json:"username,omitempty"`
	Usernames                 []string           `json:"usernames,omitempty"`
	Membership                string             `json:"membership,omitempty"`
	Pinned                    bool               `json:"pinned"`
	PinnedOrder               int                `json:"pinnedOrder"`
	Archived                  bool               `json:"archived"`
	Muted                     bool               `json:"muted"`
	MuteUntil                 int64              `json:"muteUntil,omitempty"`
	UnreadCount               int                `json:"unreadCount"`
	UnreadMentionsCount       int                `json:"unreadMentionsCount"`
	CanPost                   bool               `json:"canPost"`
	CanPinMessages            bool               `json:"canPinMessages"`
	CanDeleteMessages         bool               `json:"canDeleteMessages,omitempty"`
	IsBlocked                 bool               `json:"isBlocked,omitempty"`
	IsDeleted                 bool               `json:"isDeleted,omitempty"`
	ReadInboxMaxID            int64              `json:"readInboxMaxID,omitempty"`
	ReadOutboxMaxID           int64              `json:"readOutboxMaxID,omitempty"`
	LastMsgID                 int64              `json:"lastMsgID,omitempty"`
	IsForum                   bool               `json:"isForum"`
	LinkedDiscussionSessionID string             `json:"linkedDiscussionSessionID,omitempty"`
	MemberCount               int                `json:"memberCount,omitempty"`
	OnlineCount               int                `json:"onlineCount,omitempty"`
	MembersPartial            bool               `json:"membersPartial,omitempty"`
	BotCommands               []BotCommand       `json:"botCommands,omitempty"`
	HistorySync               *HistorySyncStatus `json:"historySync,omitempty"`
}

// SessionPayloadEnvelope wraps session.payload.telegram.
type SessionPayloadEnvelope struct {
	Telegram *SessionPayload `json:"telegram"`
}

// MessageEntity represents a UTF-16 offset message formatting entity.
type MessageEntity struct {
	Type           string `json:"type"`
	Offset         int    `json:"offset"`
	Length         int    `json:"length"`
	URL            string `json:"url,omitempty"`
	Language       string `json:"language,omitempty"`
	CustomEmojiRef string `json:"customEmojiRef,omitempty"`
	UserID         string `json:"userID,omitempty"`
}

// MessageReplies represents broadcast post discussion metadata.
type MessageReplies struct {
	Count                   int    `json:"count"`
	DiscussionSessionID     string `json:"discussionSessionID,omitempty"`
	DiscussionRootMessageID string `json:"discussionRootMessageID,omitempty"`
	CanComment              bool   `json:"canComment"`
}

// MessageForward represents forwarded message origin metadata.
type MessageForward struct {
	FromID       string `json:"fromId,omitempty"`
	FromName     string `json:"fromName,omitempty"`
	FromUsername string `json:"fromUsername,omitempty"`
	MessageID    string `json:"messageID,omitempty"`
	Date         string `json:"date,omitempty"`
}

// ReplyRef represents structured reply / partial quote metadata on message.payload.telegram.reply (SPEC v2 §3.2).
type ReplyRef struct {
	MessageID      string          `json:"messageID,omitempty"`
	SessionID      string          `json:"sessionID,omitempty"` // non-empty ONLY for cross-session replies
	SenderID       string          `json:"senderID,omitempty"`
	SenderName     string          `json:"senderName,omitempty"`
	SenderUsername string          `json:"senderUsername,omitempty"`
	SourceTitle    string          `json:"sourceTitle,omitempty"` // cross-session chat/channel title
	MediaType      string          `json:"mediaType,omitempty"`
	FileName       string          `json:"fileName,omitempty"` // original filename for file/document/audio replies
	ThumbRef       string          `json:"thumbRef,omitempty"` // raw media://file_...
	Snippet        string          `json:"snippet,omitempty"`
	IsQuote        bool            `json:"isQuote,omitempty"` // true ONLY for partial quote
	QuoteEntities  []MessageEntity `json:"quoteEntities,omitempty"`
	QuoteOffset    int             `json:"quoteOffset,omitempty"`
	ReplyToSelf    bool            `json:"replyToSelf,omitempty"`
	Deleted        bool            `json:"deleted,omitempty"`
}

// SendQuoteOption configures partial quote parameters for message.send options.quote (SPEC v2 §3.3).
type SendQuoteOption struct {
	Text     string          `json:"text"`
	Offset   int             `json:"offset,omitempty"`
	Entities []MessageEntity `json:"entities,omitempty"`
}

// UserPresence represents pure in-memory Telegram user online presence (SPEC v2 §3.4).
type UserPresence struct {
	Kind       string `json:"kind"`                 // online|recently|last_week|last_month|offline|hidden|bot|unknown
	LastSeenAt string `json:"lastSeenAt,omitempty"` // RFC3339 when kind=="offline"
	ExpiresAt  string `json:"expiresAt,omitempty"`  // RFC3339 when kind=="online"
}

// BotProfileInfo exposes Telegram Bot metadata in PeerProfile (SPEC v2 §3.4).
type BotProfileInfo struct {
	Description   string       `json:"description,omitempty"`
	PrivacyMode   string       `json:"privacyMode"` // commands_only|all_group_messages|unknown
	CanJoinGroups bool         `json:"canJoinGroups"`
	Commands      []BotCommand `json:"commands,omitempty"`
}

// PinnedMessageSummary summarizes a single pinned message for PeerProfile and message.pinned (SPEC v2 §3.4).
type PinnedMessageSummary struct {
	MessageID      string `json:"messageID"`
	SubsessionID   string `json:"subsessionID,omitempty"`
	SenderName     string `json:"senderName,omitempty"`
	SenderUsername string `json:"senderUsername,omitempty"`
	MediaType      string `json:"mediaType,omitempty"`
	Snippet        string `json:"snippet"`
	Time           string `json:"time,omitempty"`
}

// PeerProfile is the authoritative read-only profile response for peer.profile (SPEC v2 §3.4).
type PeerProfile struct {
	PeerID                    string                `json:"peerID"`
	PeerKind                  string                `json:"peerKind"` // user|bot|group|supergroup|channel
	Title                     string                `json:"title"`
	Username                  string                `json:"username,omitempty"`
	Usernames                 []string              `json:"usernames,omitempty"`
	AvatarURL                 string                `json:"avatarURL,omitempty"`
	Bio                       string                `json:"bio,omitempty"`
	Phone                     string                `json:"phone,omitempty"`
	IsSelf                    bool                  `json:"isSelf,omitempty"`
	IsContact                 bool                  `json:"isContact,omitempty"`
	IsMutualContact           bool                  `json:"isMutualContact,omitempty"`
	IsDeleted                 bool                  `json:"isDeleted,omitempty"`
	IsBlocked                 bool                  `json:"isBlocked,omitempty"`
	HasDirectSession          bool                  `json:"hasDirectSession,omitempty"`
	Membership                string                `json:"membership,omitempty"` // joined|left|preview
	Muted                     bool                  `json:"muted"`
	MuteUntil                 int64                 `json:"muteUntil,omitempty"`
	MemberCount               int                   `json:"memberCount,omitempty"`
	OnlineCount               int                   `json:"onlineCount,omitempty"`
	CanViewMembers            bool                  `json:"canViewMembers,omitempty"`
	CanInviteUsers            bool                  `json:"canInviteUsers,omitempty"`
	CanPost                   bool                  `json:"canPost,omitempty"`
	CanPinMessages            bool                  `json:"canPinMessages"`
	CanDeleteMessages         bool                  `json:"canDeleteMessages,omitempty"`
	IsForum                   bool                  `json:"isForum,omitempty"`
	InviteLink                string                `json:"inviteLink,omitempty"`
	LinkedDiscussionSessionID string                `json:"linkedDiscussionSessionID,omitempty"`
	LinkedDiscussionTitle     string                `json:"linkedDiscussionTitle,omitempty"`
	LinkedDiscussionUsername  string                `json:"linkedDiscussionUsername,omitempty"`
	CommonChatsCount          int                   `json:"commonChatsCount,omitempty"`
	BoostLevel                int                   `json:"boostLevel,omitempty"`
	PinnedMessage             *PinnedMessageSummary `json:"pinnedMessage,omitempty"`
	Presence                  *UserPresence         `json:"presence,omitempty"`
	BotInfo                   *BotProfileInfo       `json:"botInfo,omitempty"`
	Scope                     string                `json:"scope,omitempty"` // ""|bot_limited|local_cached
}

// GroupMemberItem represents one member in group.members pagination output (SPEC v2 §3.4).
type GroupMemberItem struct {
	UserID      string        `json:"userID"`
	Name        string        `json:"name"`
	Username    string        `json:"username,omitempty"`
	Usernames   []string      `json:"usernames,omitempty"`
	AvatarURL   string        `json:"avatarURL,omitempty"`
	Role        string        `json:"role"` // owner|admin|member
	CustomTitle string        `json:"customTitle,omitempty"`
	IsBot       bool          `json:"isBot,omitempty"`
	IsSelf      bool          `json:"isSelf,omitempty"`
	Presence    *UserPresence `json:"presence,omitempty"`
}

// CommonGroupItem represents one group in peer.common_groups output (SPEC v2 §3.4).
type CommonGroupItem struct {
	SessionID   string `json:"sessionID"`
	ChatType    string `json:"chatType"` // group|supergroup
	Title       string `json:"title"`
	Username    string `json:"username,omitempty"`
	AvatarURL   string `json:"avatarURL,omitempty"`
	MemberCount int    `json:"memberCount,omitempty"`
}

// SearchHitMessage pairs a hydrated model.Message with an optional human-readable topicTitle (SPEC v2 §3.4).
type SearchHitMessage struct {
	Message    model.Message `json:"message"`
	TopicTitle string        `json:"topicTitle,omitempty"`
}

// SharedCountEntry reports the item count and optional inexact flag for one shared media category (SPEC v2 §4.2).
type SharedCountEntry struct {
	Count   int  `json:"count"`
	Inexact bool `json:"inexact,omitempty"`
}

// PublicPeerItem represents one public @username peer returned by peer.search_public (SPEC v2 §4.2).
type PublicPeerItem struct {
	PeerID        string   `json:"peerID"`
	PeerKind      string   `json:"peerKind"` // user|bot|group|supergroup|channel
	Title         string   `json:"title"`
	Username      string   `json:"username,omitempty"`
	Usernames     []string `json:"usernames,omitempty"`
	AvatarURL     string   `json:"avatarURL,omitempty"`
	MemberCount   int      `json:"memberCount,omitempty"`
	AlreadyJoined bool     `json:"alreadyJoined"`
}

// TranscribeResult is returned by audio.transcribe (SPEC v2 §4.3).
type TranscribeResult struct {
	Status         string `json:"status"` // "pending" | "done"
	Text           string `json:"text,omitempty"`
	TrialRemaining *int   `json:"trialRemaining,omitempty"`
	TrialResetAt   string `json:"trialResetAt,omitempty"`
}

// InlineKeyboardButton represents a single button in an inline keyboard row.
type InlineKeyboardButton struct {
	Text         string `json:"text"`
	Kind         string `json:"kind"`
	URL          string `json:"url,omitempty"`
	CallbackData string `json:"callbackData,omitempty"`
	CopyText     string `json:"copyText,omitempty"`
}

// MessageReaction represents an aggregated reaction entry.
type MessageReaction struct {
	Emoji          string `json:"emoji,omitempty"`
	CustomEmojiID  string `json:"customEmojiId,omitempty"`
	CustomEmojiRef string `json:"customEmojiRef,omitempty"`
	Count          int    `json:"count"`
	Chosen         bool   `json:"chosen"`
}

// MessagePollOption represents a single poll choice.
type MessagePollOption struct {
	OptionID   string `json:"optionId"`
	Text       string `json:"text"`
	VoterCount int    `json:"voterCount"`
	Chosen     bool   `json:"chosen"`
}

// MessagePoll represents a Telegram poll or quiz.
type MessagePoll struct {
	PollID           string              `json:"pollId"`
	Question         string              `json:"question"`
	Closed           bool                `json:"closed"`
	PublicVoters     bool                `json:"publicVoters"`
	MultipleChoice   bool                `json:"multipleChoice"`
	Quiz             bool                `json:"quiz"`
	RevotingDisabled bool                `json:"revotingDisabled,omitempty"`
	TotalVoters      int                 `json:"totalVoters"`
	CorrectOptionIDs []string            `json:"correctOptionIds"`
	Solution         string              `json:"solution"`
	Options          []MessagePollOption `json:"options"`
}

// MediaPreview holds multi-tier preview metadata aligned by index with message.Media (SPEC v2.1 §3.1).
type MediaPreview struct {
	Thumb    string `json:"thumb,omitempty"`    // media://file_... medium thumb (x <= 800px preferred, fallback m / cached)
	Stripped string `json:"stripped,omitempty"` // raw base64 of tg.PhotoStrippedSize.Bytes (NOT expanded JPEG)
}

// TGServiceAction holds structured localization metadata for Telegram system/service messages.
type TGServiceAction struct {
	Kind        string   `json:"kind"`
	Targets     []string `json:"targets,omitempty"`
	Title       string   `json:"title,omitempty"`
	Count       int      `json:"count,omitempty"`
	DurationSec int      `json:"durationSec,omitempty"`
	Video       bool     `json:"video,omitempty"`
	CustomText  string   `json:"customText,omitempty"`
}

// MessagePayload represents message.payload.telegram.
type MessagePayload struct {
	GroupedID       string                   `json:"groupedId,omitempty"`
	Entities        []MessageEntity          `json:"entities,omitempty"`
	HasMediaSpoiler bool                     `json:"hasMediaSpoiler"`
	IsVideoNote     bool                     `json:"isVideoNote"`
	IsAnimation     bool                     `json:"isAnimation"`
	Waveform        []int                    `json:"waveform,omitempty"`
	EditedAt        string                   `json:"editedAt,omitempty"`
	CanEdit         bool                     `json:"canEdit"`
	Views           int                      `json:"views,omitempty"`
	Forwards        int                      `json:"forwards,omitempty"`
	PostAuthor      string                   `json:"postAuthor,omitempty"`
	Replies         *MessageReplies          `json:"replies,omitempty"`
	Forward         *MessageForward          `json:"forward,omitempty"`
	Reply           *ReplyRef                `json:"reply,omitempty"`
	InlineKeyboard  [][]InlineKeyboardButton `json:"inlineKeyboard,omitempty"`
	Reactions       []MessageReaction        `json:"reactions,omitempty"`
	Poll            *MessagePoll             `json:"poll,omitempty"`
	SenderAvatarURL string                   `json:"senderAvatarURL,omitempty"`
	SenderUsername  string                   `json:"senderUsername,omitempty"`
	MediaPreviews   []MediaPreview           `json:"mediaPreviews,omitempty"`
	VoiceCafRef     string                   `json:"voiceCafRef,omitempty"`
	ServiceAction   *TGServiceAction         `json:"serviceAction,omitempty"`
}

// MessagePayloadEnvelope pairs morning standard content.Payload fields with payload.telegram.
type MessagePayloadEnvelope struct {
	Quote      *content.Quote    `json:"quote,omitempty"`
	Link       *content.Link     `json:"link,omitempty"`
	Location   *content.Location `json:"location,omitempty"`
	Contact    *content.Contact  `json:"contact,omitempty"`
	Forward    *content.Forward  `json:"forward,omitempty"`
	Transcript string            `json:"transcript,omitempty"`
	Telegram   *MessagePayload   `json:"telegram,omitempty"`
}

// AccountSummary is the authoritative ctl/control.sock account view (SPEC Appendix B.1).
type AccountSummary struct {
	ID              string `json:"id"`
	AccountType     string `json:"accountType"`
	Engine          string `json:"engine"`
	DisplayName     string `json:"displayName"`
	Username        string `json:"username,omitempty"`
	PhoneMasked     string `json:"phoneMasked,omitempty"`
	DCID            int    `json:"dcID,omitempty"`
	ConnectionState string `json:"connectionState"`
	StateDetail     string `json:"stateDetail"`
	FloodWaitUntil  string `json:"floodWaitUntil,omitempty"`
	Enabled         bool   `json:"enabled"`
	ChannelID       string `json:"channelID,omitempty"`
	SessionCount    int64  `json:"sessionCount"`
	MessageCount    int64  `json:"messageCount"`
	MediaCacheBytes int64  `json:"mediaCacheBytes"`
	MediaQuotaBytes int64  `json:"mediaQuotaBytes"`
}

// ProxySummary exposes global proxy configuration without plaintext secrets.
type ProxySummary struct {
	Mode        string `json:"mode"`
	Host        string `json:"host,omitempty"`
	Port        int    `json:"port,omitempty"`
	Username    string `json:"username,omitempty"`
	HasPassword bool   `json:"hasPassword"`
	HasSecret   bool   `json:"hasSecret"`
	Effective   string `json:"effective,omitempty"`
}

// StatusResponse is the response payload of `ctl status` / `GET /v1/status`.
type StatusResponse struct {
	OK                       bool             `json:"ok"`
	Version                  string           `json:"version"`
	DataDir                  string           `json:"dataDir"`
	DaemonReachable          bool             `json:"daemonReachable"`
	MorningConnected         bool             `json:"morningConnected"`
	HasBuiltinAPICredentials bool             `json:"hasBuiltinAPICredentials,omitempty"`
	Accounts                 []AccountSummary `json:"accounts"`
	Proxy                    ProxySummary     `json:"proxy"`
}

// DoctorCheck represents one diagnostic check item in `ctl doctor`.
type DoctorCheck struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Summary string `json:"summary"`
	Hint    string `json:"hint,omitempty"`
}

// DoctorResponse is the response payload of `ctl doctor` / `GET /v1/doctor`.
type DoctorResponse struct {
	OK      bool          `json:"ok"`
	Overall string        `json:"overall"`
	Checks  []DoctorCheck `json:"checks"`
}

// AuthFlowResponse is the response payload of QR and phone login flow operations.
type AuthFlowResponse struct {
	OK                 bool            `json:"ok"`
	AuthSessionID      string          `json:"authSessionID,omitempty"`
	State              string          `json:"state"`
	QRURI              string          `json:"qrURI,omitempty"`
	ExpiresAt          string          `json:"expiresAt,omitempty"`
	CodeType           string          `json:"codeType,omitempty"`
	ResendAfterSeconds int             `json:"resendAfterSeconds,omitempty"`
	PasswordHint       string          `json:"passwordHint,omitempty"`
	Account            *AccountSummary `json:"account,omitempty"`
	Code               string          `json:"code,omitempty"`
	Error              string          `json:"error,omitempty"`
}

// ProxyResponse is the response payload of `ctl proxy get` / `ctl proxy set`.
type ProxyResponse struct {
	OK    bool         `json:"ok"`
	Proxy ProxySummary `json:"proxy"`
}

// ErrorResponse is the structured stderr payload emitted on command execution failures.
type ErrorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

// DecodeStrict unmarshals JSON into dst while rejecting unknown fields and trailing data.
func DecodeStrict(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("unexpected trailing JSON value")
		}
		return err
	}
	return nil
}
