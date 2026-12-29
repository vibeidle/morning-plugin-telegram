package mtproto

import (
	"context"
	"io"
	"time"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// UserProfile describes the authenticated Telegram User account.
type UserProfile struct {
	ID           int64
	Username     string
	FirstName    string
	LastName     string
	Phone        string
	PhoneMasked  string
	AvatarFileID string
	Premium      bool
	DCID         int
}

// DisplayName formats a concise display name for the user profile.
func (p UserProfile) DisplayName(label string) string {
	if label != "" {
		return label
	}
	name := p.FirstName
	if p.LastName != "" {
		if name != "" {
			name += " "
		}
		name += p.LastName
	}
	if name != "" && p.Username != "" {
		return name + " (@" + p.Username + ")"
	}
	if name != "" {
		return name
	}
	if p.Username != "" {
		return "@" + p.Username
	}
	return ""
}

// BackendState captures the live connection state reported by a UserBackend.
type BackendState struct {
	ConnectionState string
	StateDetail     string
	FloodWaitUntil  time.Time
	DCID            int
}

// DialogsResult returns conversations, users, and latest messages fetched from messages.getDialogs.
type DialogsResult struct {
	Conversations []store.ConversationRecord
	Users         []store.UserRecord
	Messages      []*mapper.MappedMessage
}

// ContactsResult returns address-book contacts fetched from contacts.getContacts.
type ContactsResult struct {
	Users []store.UserRecord
}

// HistoryPage returns one page of messages fetched from messages.getHistory / messages.getReplies.
// RawMinID, RawMaxID, RawCount, and IsNonSlice capture Telegram's raw response BEFORE filtering.
type HistoryPage struct {
	Messages   []*mapper.MappedMessage
	Users      []store.UserRecord
	Exhausted  bool
	NextID     int
	RawMinID   int64
	RawMaxID   int64
	RawCount   int
	IsNonSlice bool
}

// GroupMembersResult returns fetched members and completeness status (M7).
type GroupMembersResult struct {
	Members    []store.GroupMemberRecord
	Users      []store.UserRecord
	TotalCount int
	Complete   bool
}

// SendTextRequest specifies parameters for sending a text message via User MTProto.
type SendTextRequest struct {
	Peer               tgid.Peer
	SubsessionID       string
	ReplyToMsgID       int64
	Quote              *contract.SendQuoteOption
	Text               string
	ParseMode          string
	DisableLinkPreview bool
}

// SendMediaItem describes one media upload to send via MTProto.
type SendMediaItem struct {
	Kind     string // image | video | voice | file
	FileName string
	MIMEType string
	Size     int64
	Reader   io.Reader
}

// SendMediaRequest specifies parameters for sending a single media message.
type SendMediaRequest struct {
	Peer         tgid.Peer
	SubsessionID string
	ReplyToMsgID int64
	Quote        *contract.SendQuoteOption
	Caption      string
	Item         SendMediaItem
}

// SendAlbumRequest specifies parameters for sending a 2..10 item album.
type SendAlbumRequest struct {
	Peer         tgid.Peer
	SubsessionID string
	ReplyToMsgID int64
	Quote        *contract.SendQuoteOption
	Caption      string
	Items        []SendMediaItem
}

// CallbackResult is returned by messages.getBotCallbackAnswer.
type CallbackResult struct {
	Message string `json:"message,omitempty"`
	URL     string `json:"url,omitempty"`
	Alert   bool   `json:"alert,omitempty"`
}

// ResolvedPeerResult is returned by peer.resolve.
type ResolvedPeerResult struct {
	SessionID string                    `json:"sessionID"`
	ChatType  string                    `json:"chatType"`
	Title     string                    `json:"title"`
	Username  string                    `json:"username,omitempty"`
	Usernames []string                  `json:"usernames,omitempty"`
	ContactID string                    `json:"contactID,omitempty"`
	GroupID   string                    `json:"groupID,omitempty"`
	MessageID string                    `json:"messageID,omitempty"`
	User      *store.UserRecord         `json:"-"`
	Conv      *store.ConversationRecord `json:"-"`
}

// FetchMessagesResult returns specific messages fetched by ID via messages.getMessages / channels.getMessages.
type FetchMessagesResult struct {
	Messages   map[int64]*mapper.MappedMessage
	MissingIDs []int64
	Users      []store.UserRecord
}

// ContextMessagesResult returns a remote context window fetched for message.context / hole fills (SPEC v3 §1.2).
// RawMinID, RawMaxID, RawCount, and IsNonSlice reflect all messages returned by Telegram BEFORE subsession filtering.
type ContextMessagesResult struct {
	Messages   []*mapper.MappedMessage
	Users      []store.UserRecord
	RawMinID   int64
	RawMaxID   int64
	RawCount   int
	Exhausted  bool
	IsNonSlice bool
}

// PeerDialogReadState carries server-authoritative dialog read state from messages.getPeerDialogs (SPEC v3 §1.3.2).
type PeerDialogReadState struct {
	SessionID           string
	ReadInboxMaxID      int64
	ReadOutboxMaxID     int64
	UnreadCount         int
	UnreadMentionsCount int
	TopMessage          int64
	TopTimeMS           int64
	TopPreview          string
	Pts                 int
	TopMappedMessage    *mapper.MappedMessage
	Topics              []store.TopicRecord
	Users               []store.UserRecord
}

// ForumTopicReadState carries server-authoritative topic read state from messages.getForumTopicsByID (SPEC v3 §1.3.2).
type ForumTopicReadState struct {
	SessionID           string
	TopicID             int
	SubsessionID        string // internal: "topic:1" or "topic:<N>"
	TopMessage          int64
	TopTimeMS           int64
	TopPreview          string
	ReadInboxMaxID      int64
	UnreadCount         int
	UnreadMentionsCount int
	TopMappedMessage    *mapper.MappedMessage
	Topic               store.TopicRecord
	Users               []store.UserRecord
}

// ChannelGapEvent carries a synchronous channel gap notification from gotd updates.Manager
// including the latest messages Telegram returned in updates.channelDifferenceTooLong (SPEC v3 §1.2.3 / M4).
type ChannelGapEvent struct {
	ChannelID  int64
	SessionID  string
	LocalPts   int
	RemotePts  int
	TopMessage int64
	Messages   []*mapper.MappedMessage
	Users      []store.UserRecord
	// BlockPts blocks subsequent SetChannelPts writes for this channel so StopOnApplyError halts
	// cleanly after rolling back channel_sync_state.pts on persistent storage failure (Opus R2 §3 #3).
	BlockPts func(reason error)
}

// PostCommentsResult returns one page of broadcast post comments fetched via
// messages.getDiscussionMessage + messages.getReplies (SPEC §4.2 M2 / §5.2).
// Every returned comment strictly belongs to DiscussionSessionID (the linked discussion supergroup).
type PostCommentsResult struct {
	DiscussionSessionID    string
	DiscussionRootMsgID    int64
	DiscussionConversation *store.ConversationRecord
	DiscussionRootMessage  *mapper.MappedMessage
	Comments               []*mapper.MappedMessage
	Users                  []store.UserRecord
	TotalCount             int
	HasMoreBefore          bool
	HasMoreAfter           bool
	NextOffsetID           int64 // oldest returned msg_id for backward (before) pagination
	AfterOffsetID          int64 // newest returned msg_id for forward (after) pagination
}

// PeerProfileResult carries full profile metadata returned by users.getFullUser,
// channels.getFullChannel, or messages.getFullChat (SPEC v2 §4.2).
type PeerProfileResult struct {
	User                      *store.UserRecord
	UserPresence              *contract.UserPresence
	IsSelf                    bool
	IsBlocked                 bool
	CommonChatsCount          int
	BotInfo                   *contract.BotProfileInfo
	Conversation              *store.ConversationRecord
	ConversationMembership    string // "joined" | "left" | "preview" (used ONLY when inserting a new row)
	CanViewMembers            bool
	CanInviteUsers            bool
	CanPost                   bool
	CanPinMessages            bool
	CanDeleteMessages         bool
	OnlineCount               int
	InviteLink                string
	BoostLevel                int
	LinkedDiscussionSessionID string
	LinkedDiscussionTitle     string
	LinkedDiscussionUsername  string
	HasNotify                 bool
	Muted                     bool
	MuteUntil                 int64
	PinnedMsgID               int64
	PinnedMessage             *contract.PinnedMessageSummary
	ExtraUsers                []store.UserRecord
}

// GroupMembersPageResult carries one paginated slice of group/supergroup/channel members (SPEC v2 §4.2).
type GroupMembersPageResult struct {
	Members    []contract.GroupMemberItem
	Users      []store.UserRecord
	Presences  map[string]contract.UserPresence
	TotalCount int
	HasMore    bool
	NextOffset int
	Hidden     bool
}

// CommonChatsResult carries one page of groups in common with a user (SPEC v2 §4.2).
type CommonChatsResult struct {
	Groups    []contract.CommonGroupItem
	HasMore   bool
	NextMaxID int64
}

// BoostsStatusResult carries read-only channel/supergroup boost status (SPEC v2 §4.2).
type BoostsStatusResult struct {
	Level              int    `json:"level"`
	CurrentLevelBoosts int    `json:"currentLevelBoosts"`
	Boosts             int    `json:"boosts"`
	NextLevelBoosts    int    `json:"nextLevelBoosts"`
	MyBoostCount       int    `json:"myBoostCount"`
	BoostURL           string `json:"boostURL"`
}

// PinnedMessagesResult carries pinned message summaries fetched via messages.search (SPEC v2 §4.2).
type PinnedMessagesResult struct {
	Items      []contract.PinnedMessageSummary
	TotalCount int
	Users      []store.UserRecord
}

// GroupInviteSkipped reports a single user who could not be invited and the reason why (SPEC v2 §4.3).
type GroupInviteSkipped struct {
	UserID string `json:"userID"`
	Reason string `json:"reason"`
}

// GroupInviteResult summarizes invited and skipped users for group.invite (SPEC v2 §4.3).
type GroupInviteResult struct {
	Invited []string             `json:"invited"`
	Skipped []GroupInviteSkipped `json:"skipped"`
}

// JoinChannelResult represents the outcome of channels.joinChannel (SPEC v2 §4.3 / Layer 237).
type JoinChannelResult struct {
	Status      string                    // "joined" | "request_sent" | "verification_required"
	BotID       string                    // populated when Status == "verification_required"
	BotUsername string                    // optional username when Status == "verification_required"
	Conv        *store.ConversationRecord // extracted channel metadata when Status == "joined"
}

// MessageReportOption represents one selectable option in a multi-step messages.report flow (SPEC v2 §4.3).
type MessageReportOption struct {
	Text   string `json:"text"`
	Option string `json:"option"` // base64-encoded opaque option bytes
}

// MessageReportResult maps tg.ReportResultClass for message.report (SPEC v2 §4.3).
type MessageReportResult struct {
	Status          string                `json:"status"` // "choose_option" | "add_comment" | "reported"
	Title           string                `json:"title,omitempty"`
	Options         []MessageReportOption `json:"options,omitempty"`
	CommentOptional bool                  `json:"commentOptional,omitempty"`
	Option          string                `json:"option,omitempty"` // base64 option token for add_comment step
}

// SharedCountsResult carries per-category search counters returned by messages.getSearchCounters (SPEC v2 §4.2).
type SharedCountsResult struct {
	Counts map[string]contract.SharedCountEntry
}

// MessagesSearchPageRequest specifies a single messages.search RPC page (SPEC v2 §4.2).
type MessagesSearchPageRequest struct {
	Peer         tgid.Peer
	SubsessionID string
	Query        string
	FromUserID   int64
	FilterKind   string // ""|"all"|"media"|"photos"|"videos"|"files"|"links"|"music"|"voice"|"gifs"|"polls"|"pinned"|"mentions"
	OffsetID     int64
	Limit        int
}

// RawSearchMessage pairs a raw message ID from messages.search with its mapped record (if any).
type RawSearchMessage struct {
	RawID  int64
	Mapped *mapper.MappedMessage
	Pinned bool
}

// MessagesSearchPageResult carries one raw page returned by messages.search (SPEC v2 §4.2).
// RawMinID and RawCount reflect all messages returned by Telegram BEFORE any local filtering.
type MessagesSearchPageResult struct {
	RawItems   []RawSearchMessage
	Users      []store.UserRecord
	TotalCount int
	RawMinID   int64
	RawCount   int
	Exact      bool
}

// PublicPeersResult carries public @username peers returned by contacts.search (SPEC v2 §4.2).
type PublicPeersResult struct {
	Items []contract.PublicPeerItem
}

// TranscribeAudioUpdate carries an asynchronous tg.UpdateTranscribedAudio event (SPEC v2 §4.5).
type TranscribeAudioUpdate struct {
	SessionID       string
	MsgID           int64
	TranscriptionID int64
	Text            string
	Pending         bool
}

// PollOptionResult represents a single option's updated tally inside PollUpdate.
type PollOptionResult struct {
	OptionID   string
	VoterCount int
	Chosen     bool
	Correct    bool
}

// PollUpdate captures an inbound tg.UpdateMessagePoll update.
type PollUpdate struct {
	SessionID      string
	MsgID          int64
	PollID         string
	Poll           *mapper.PollPayload // non-nil when Telegram included full tg.Poll metadata
	Min            bool                // true when Chosen flags are omitted by Telegram
	TotalVoters    int
	HasTotalVoters bool
	Solution       string
	HasSolution    bool
	OptionResults  []PollOptionResult
}

// ReadInboxUpdate captures an inbound tg.UpdateReadHistoryInbox, tg.UpdateReadChannelInbox,
// or tg.UpdateReadChannelDiscussionInbox update (SPEC v3 §1.3.1 / M5).
type ReadInboxUpdate struct {
	SessionID          string
	TopMsgID           int // > 0 for forum topic (including 1 for General) or discussion thread
	MaxID              int64
	HasStillUnread     bool
	StillUnreadCount   int
	Pts                int
	PtsCount           int
	IsChannel          bool
	InDifferenceReplay bool
}

// UpdateCallbacks receives asynchronous updates from UserBackend into UserService.
type UpdateCallbacks struct {
	OnMessage             func(ctx context.Context, mapped *mapper.MappedMessage, isEdit bool) error
	OnDeleteNonChannel    func(ctx context.Context, msgIDs []int64) error
	OnDeleteChannel       func(ctx context.Context, sessionID string, msgIDs []int64) error
	OnReactionsUpdated    func(ctx context.Context, sessionID string, msgID int64, reactions []contract.MessageReaction, min bool) error
	OnPollUpdated         func(ctx context.Context, upd PollUpdate) error
	OnUserUpdated         func(ctx context.Context, user store.UserRecord) error
	OnUserStatus          func(userID string, presence contract.UserPresence)
	OnPinnedMessages      func(ctx context.Context, sessionID string, pinned bool, msgIDs []int64) error
	OnChannelMembership   func(ctx context.Context, sessionID string, left bool, conv *store.ConversationRecord) error
	OnNotifySettings      func(ctx context.Context, sessionID string, muted bool, muteUntil int64) error
	OnPeerBlocked         func(ctx context.Context, peerID string, blocked bool) error
	OnReadInbox           func(ctx context.Context, upd ReadInboxUpdate) error
	OnReadOutbox          func(ctx context.Context, sessionID string, maxID int64) error
	OnTranscribedAudio    func(ctx context.Context, upd TranscribeAudioUpdate) error
	OnConversationUpdated func(ctx context.Context, conv store.ConversationRecord) error
	OnChannelGap          func(ctx context.Context, gap ChannelGapEvent)
	OnTooLong             func(ctx context.Context)
	OnStateChanged        func(state BackendState)
	OnRestartRequested    func(err error)
}

// UserBackend abstracts the MTProto user transport so UserService can run against
// the live gotd/td Engine or a local synthetic testdouble backend (P5 / C7).
type UserBackend interface {
	SetCallbacks(cb UpdateCallbacks)
	Start(ctx context.Context) error
	Wait(ctx context.Context) error
	Close() error

	Self() *UserProfile
	State() BackendState
	MediaFetchers() (media.SourceFetcher, media.StreamFetcher)

	SyncDialogs(ctx context.Context, limit int) (DialogsResult, error)
	SyncContacts(ctx context.Context) (ContactsResult, error)
	SyncFolders(ctx context.Context) ([]store.FolderRecord, error)
	SyncForumTopics(ctx context.Context, peer tgid.Peer, limit int) (topics []store.TopicRecord, complete bool, err error)
	FetchHistory(ctx context.Context, peer tgid.Peer, subsessionID string, offsetID int, limit int) (HistoryPage, error)
	FetchMessagesByIDs(ctx context.Context, peer tgid.Peer, msgIDs []int64) (FetchMessagesResult, error)
	FetchContextMessages(ctx context.Context, peer tgid.Peer, subsessionID string, anchorMsgID int64, direction string, limit int) (ContextMessagesResult, error)
	FetchPostComments(ctx context.Context, channelSessionID string, postMsgID int64, beforeID int64, afterID int64, limit int) (PostCommentsResult, error)
	FetchGroupMembers(ctx context.Context, peer tgid.Peer) (GroupMembersResult, error)
	FetchGroupMembersPage(ctx context.Context, peer tgid.Peer, filter, query string, offset, limit int) (GroupMembersPageResult, error)
	FetchPeerProfile(ctx context.Context, peer tgid.Peer) (PeerProfileResult, error)
	FetchCommonChats(ctx context.Context, userID int64, maxID int64, limit int) (CommonChatsResult, error)
	FetchOnlineCount(ctx context.Context, peer tgid.Peer) (int, error)
	FetchBoostsStatus(ctx context.Context, peer tgid.Peer) (BoostsStatusResult, error)
	FetchPinnedMessages(ctx context.Context, peer tgid.Peer, subsessionID string, isForum bool, limit int) (PinnedMessagesResult, error)
	FetchBotCommands(ctx context.Context, peer tgid.Peer) ([]contract.BotCommand, error)
	ResolveUserAccessHashFromMessage(ctx context.Context, targetUserID int64, sourcePeer tgid.Peer, sourceMsgID int64) (*store.UserRecord, error)
	TrackChannel(ctx context.Context, peer tgid.Peer) error

	SendText(ctx context.Context, req SendTextRequest) (*mapper.MappedMessage, error)
	SendMedia(ctx context.Context, req SendMediaRequest) (*mapper.MappedMessage, error)
	SendAlbum(ctx context.Context, req SendAlbumRequest) ([]*mapper.MappedMessage, error)
	EditMessage(ctx context.Context, peer tgid.Peer, msgID int64, text, parseMode string, disableLinkPreview bool) (*mapper.MappedMessage, error)
	DeleteMessages(ctx context.Context, peer tgid.Peer, msgIDs []int64, revoke bool) error
	SendReaction(ctx context.Context, peer tgid.Peer, msgID int64, emoji string, customEmojiID int64, remove bool) error
	VotePoll(ctx context.Context, sessionID string, msgID int64, optionIDs []string) (*mapper.PollPayload, error)
	ClickCallback(ctx context.Context, peer tgid.Peer, msgID int64, data []byte) (CallbackResult, error)
	MarkRead(ctx context.Context, peer tgid.Peer, maxMsgID int64) error
	MarkTopicRead(ctx context.Context, peer tgid.Peer, topMsgID int, maxID int64) error
	FetchPeerDialogReadState(ctx context.Context, peer tgid.Peer) (PeerDialogReadState, error)
	FetchForumTopicsByID(ctx context.Context, peer tgid.Peer, topicIDs []int) ([]ForumTopicReadState, error)
	ResolvePeer(ctx context.Context, query string) (ResolvedPeerResult, error)

	// Channel View v2 PR #2b write actions (SPEC v2 §4.3).
	SetNotifySettings(ctx context.Context, peer tgid.Peer, muted bool, muteUntil int64) error
	AddContact(ctx context.Context, userID int64, firstName, lastName, phone string) (*store.UserRecord, error)
	DeleteContacts(ctx context.Context, userIDs []int64) error
	SetPeerBlocked(ctx context.Context, peer tgid.Peer, blocked bool, restartBot bool) error
	InviteGroupUsers(ctx context.Context, peer tgid.Peer, userIDs []int64) (GroupInviteResult, error)
	LeaveSession(ctx context.Context, peer tgid.Peer) error
	JoinChannel(ctx context.Context, peer tgid.Peer) (JoinChannelResult, error)
	ReportPeer(ctx context.Context, peer tgid.Peer, reason string, message string) error
	ReportMessages(ctx context.Context, peer tgid.Peer, msgIDs []int64, option []byte, message string) (MessageReportResult, error)
	ForwardMessages(ctx context.Context, fromPeer, toPeer tgid.Peer, toSubsessionID string, msgIDs []int64) (int, error)
	UpdatePinnedMessage(ctx context.Context, peer tgid.Peer, msgID int64, unpin, silent bool) error
	ShareContact(ctx context.Context, toPeer tgid.Peer, toSubsessionID string, phone, firstName, lastName string) error

	// Channel View v2 PR #3 shared media, in-chat search, public peer search & transcription (SPEC v2 §4.2, §4.3).
	FetchSharedCounts(ctx context.Context, peer tgid.Peer, subsessionID string) (SharedCountsResult, error)
	SearchMessagesPage(ctx context.Context, req MessagesSearchPageRequest) (MessagesSearchPageResult, error)
	SearchPublicPeers(ctx context.Context, query string, limit int) (PublicPeersResult, error)
	TranscribeAudio(ctx context.Context, peer tgid.Peer, msgID int64) (contract.TranscribeResult, error)
}
