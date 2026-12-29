package botapi

import (
	"encoding/json/jsontext"
	"io"
)

// DefaultAllowedUpdates is the explicit allowed_updates list mandated by SPEC §3.1 (P8).
var DefaultAllowedUpdates = []string{
	"message",
	"edited_message",
	"channel_post",
	"edited_channel_post",
	"message_reaction",
	"message_reaction_count",
	"callback_query",
	"my_chat_member",
}

// ResponseParameters contains optional Telegram API error parameters (such as retry_after).
type ResponseParameters struct {
	MigrateToChatID int64 `json:"migrate_to_chat_id,omitempty"`
	RetryAfter      int   `json:"retry_after,omitempty"`
}

// APIResponse is the standard Bot API JSON envelope.
type APIResponse struct {
	OK          bool                `json:"ok"`
	Result      jsontext.Value      `json:"result,omitempty"`
	ErrorCode   int                 `json:"error_code,omitempty"`
	Description string              `json:"description,omitempty"`
	Parameters  *ResponseParameters `json:"parameters,omitempty"`
}

// User represents a Telegram user or bot.
type User struct {
	ID                      int64  `json:"id"`
	IsBot                   bool   `json:"is_bot"`
	FirstName               string `json:"first_name"`
	LastName                string `json:"last_name,omitempty"`
	Username                string `json:"username,omitempty"`
	LanguageCode            string `json:"language_code,omitempty"`
	IsPremium               bool   `json:"is_premium,omitempty"`
	CanJoinGroups           bool   `json:"can_join_groups,omitempty"`
	CanReadAllGroupMessages bool   `json:"can_read_all_group_messages,omitempty"`
	SupportsInlineQueries   bool   `json:"supports_inline_queries,omitempty"`
}

// DisplayName formats a human-friendly display name for User.
func (u *User) DisplayName() string {
	if u == nil {
		return ""
	}
	name := u.FirstName
	if u.LastName != "" {
		if name != "" {
			name += " "
		}
		name += u.LastName
	}
	if name == "" && u.Username != "" {
		return "@" + u.Username
	}
	return name
}

// BotCommand represents a bot command entry returned by getMyCommands.
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// Chat represents a Telegram chat.
type Chat struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"` // "private" | "group" | "supergroup" | "channel"
	Title     string `json:"title,omitempty"`
	Username  string `json:"username,omitempty"`
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
	IsForum   bool   `json:"is_forum,omitempty"`
}

// ChatPermissions describes actions that a non-administrator user is allowed to take in a chat.
type ChatPermissions struct {
	CanSendMessages       bool `json:"can_send_messages,omitempty"`
	CanSendAudios         bool `json:"can_send_audios,omitempty"`
	CanSendDocuments      bool `json:"can_send_documents,omitempty"`
	CanSendPhotos         bool `json:"can_send_photos,omitempty"`
	CanSendVideos         bool `json:"can_send_videos,omitempty"`
	CanSendVideoNotes     bool `json:"can_send_video_notes,omitempty"`
	CanSendVoiceNotes     bool `json:"can_send_voice_notes,omitempty"`
	CanSendPolls          bool `json:"can_send_polls,omitempty"`
	CanSendOtherMessages  bool `json:"can_send_other_messages,omitempty"`
	CanAddWebPagePreviews bool `json:"can_add_web_page_previews,omitempty"`
	CanChangeInfo         bool `json:"can_change_info,omitempty"`
	CanInviteUsers        bool `json:"can_invite_users,omitempty"`
	CanPinMessages        bool `json:"can_pin_messages,omitempty"`
	CanManageTopics       bool `json:"can_manage_topics,omitempty"`
}

// ChatFullInfo represents the response of getChat.
type ChatFullInfo struct {
	ID              int64            `json:"id"`
	Type            string           `json:"type"`
	Title           string           `json:"title,omitempty"`
	Username        string           `json:"username,omitempty"`
	ActiveUsernames []string         `json:"active_usernames,omitempty"`
	FirstName       string           `json:"first_name,omitempty"`
	LastName        string           `json:"last_name,omitempty"`
	IsForum         bool             `json:"is_forum,omitempty"`
	Bio             string           `json:"bio,omitempty"`
	Description     string           `json:"description,omitempty"`
	InviteLink      string           `json:"invite_link,omitempty"`
	PinnedMessage   *Message         `json:"pinned_message,omitempty"`
	Permissions     *ChatPermissions `json:"permissions,omitempty"`
	SlowModeDelay   int              `json:"slow_mode_delay,omitempty"`
	LinkedChatID    int64            `json:"linked_chat_id,omitempty"`
}

// MessageEntity represents a special entity in a text message (UTF-16 offsets).
type MessageEntity struct {
	Type          string `json:"type"`
	Offset        int    `json:"offset"`
	Length        int    `json:"length"`
	URL           string `json:"url,omitempty"`
	User          *User  `json:"user,omitempty"`
	Language      string `json:"language,omitempty"`
	CustomEmojiID string `json:"custom_emoji_id,omitempty"`
}

// PhotoSize represents one size of a photo or thumbnail.
type PhotoSize struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	FileSize     int64  `json:"file_size,omitempty"`
}

// Animation represents an animation file (GIF or H.264/MPEG-4 AVC video without sound).
type Animation struct {
	FileID       string     `json:"file_id"`
	FileUniqueID string     `json:"file_unique_id"`
	Width        int        `json:"width"`
	Height       int        `json:"height"`
	Duration     int        `json:"duration"`
	Thumbnail    *PhotoSize `json:"thumbnail,omitempty"`
	FileName     string     `json:"file_name,omitempty"`
	MIMEType     string     `json:"mime_type,omitempty"`
	FileSize     int64      `json:"file_size,omitempty"`
}

// Audio represents an audio file.
type Audio struct {
	FileID       string     `json:"file_id"`
	FileUniqueID string     `json:"file_unique_id"`
	Duration     int        `json:"duration"`
	Performer    string     `json:"performer,omitempty"`
	Title        string     `json:"title,omitempty"`
	FileName     string     `json:"file_name,omitempty"`
	MIMEType     string     `json:"mime_type,omitempty"`
	FileSize     int64      `json:"file_size,omitempty"`
	Thumbnail    *PhotoSize `json:"thumbnail,omitempty"`
}

// Document represents a general file.
type Document struct {
	FileID       string     `json:"file_id"`
	FileUniqueID string     `json:"file_unique_id"`
	Thumbnail    *PhotoSize `json:"thumbnail,omitempty"`
	FileName     string     `json:"file_name,omitempty"`
	MIMEType     string     `json:"mime_type,omitempty"`
	FileSize     int64      `json:"file_size,omitempty"`
}

// Video represents a video file.
type Video struct {
	FileID       string     `json:"file_id"`
	FileUniqueID string     `json:"file_unique_id"`
	Width        int        `json:"width"`
	Height       int        `json:"height"`
	Duration     int        `json:"duration"`
	Thumbnail    *PhotoSize `json:"thumbnail,omitempty"`
	FileName     string     `json:"file_name,omitempty"`
	MIMEType     string     `json:"mime_type,omitempty"`
	FileSize     int64      `json:"file_size,omitempty"`
}

// VideoNote represents a circular video message.
type VideoNote struct {
	FileID       string     `json:"file_id"`
	FileUniqueID string     `json:"file_unique_id"`
	Length       int        `json:"length"`
	Duration     int        `json:"duration"`
	Thumbnail    *PhotoSize `json:"thumbnail,omitempty"`
	FileSize     int64      `json:"file_size,omitempty"`
}

// Voice represents a voice note.
type Voice struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	Duration     int    `json:"duration"`
	MIMEType     string `json:"mime_type,omitempty"`
	FileSize     int64  `json:"file_size,omitempty"`
}

// Sticker represents a sticker.
type Sticker struct {
	FileID        string     `json:"file_id"`
	FileUniqueID  string     `json:"file_unique_id"`
	Type          string     `json:"type,omitempty"`
	Width         int        `json:"width"`
	Height        int        `json:"height"`
	IsAnimated    bool       `json:"is_animated,omitempty"`
	IsVideo       bool       `json:"is_video,omitempty"`
	Thumbnail     *PhotoSize `json:"thumbnail,omitempty"`
	Emoji         string     `json:"emoji,omitempty"`
	SetName       string     `json:"set_name,omitempty"`
	CustomEmojiID string     `json:"custom_emoji_id,omitempty"`
	FileSize      int64      `json:"file_size,omitempty"`
}

// Location represents a point on the map.
type Location struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

// Venue represents a venue.
type Venue struct {
	Location Location `json:"location"`
	Title    string   `json:"title"`
	Address  string   `json:"address"`
}

// Contact represents a phone contact.
type Contact struct {
	PhoneNumber string `json:"phone_number"`
	FirstName   string `json:"first_name"`
	LastName    string `json:"last_name,omitempty"`
	UserID      int64  `json:"user_id,omitempty"`
	VCard       string `json:"vcard,omitempty"`
}

// PollOption contains information about one answer option in a poll.
type PollOption struct {
	Text       string `json:"text"`
	VoterCount int    `json:"voter_count"`
}

// Poll contains information about a poll.
type Poll struct {
	ID                    string       `json:"id"`
	Question              string       `json:"question"`
	Options               []PollOption `json:"options"`
	TotalVoterCount       int          `json:"total_voter_count"`
	IsClosed              bool         `json:"is_closed"`
	IsAnonymous           bool         `json:"is_anonymous"`
	Type                  string       `json:"type"` // "regular" | "quiz"
	AllowsMultipleAnswers bool         `json:"allows_multiple_answers"`
	CorrectOptionID       *int         `json:"correct_option_id,omitempty"`
	Explanation           string       `json:"explanation,omitempty"`
}

// Dice represents an animated emoji displaying a random value.
type Dice struct {
	Emoji string `json:"emoji"`
	Value int    `json:"value"`
}

// TextQuote contains information about the quoted part of a message.
type TextQuote struct {
	Text     string          `json:"text"`
	Entities []MessageEntity `json:"entities,omitempty"`
	Position int             `json:"position"`
	IsManual bool            `json:"is_manual,omitempty"`
}

// ExternalReplyInfo contains information about a message being replied to from another chat.
type ExternalReplyInfo struct {
	Origin    *MessageOrigin `json:"origin,omitempty"`
	Chat      *Chat          `json:"chat,omitempty"`
	MessageID int64          `json:"message_id,omitempty"`
}

// MessageOrigin describes the origin of a forwarded message.
type MessageOrigin struct {
	Type            string `json:"type"` // "user" | "hidden_user" | "chat" | "channel"
	Date            int64  `json:"date"`
	SenderUser      *User  `json:"sender_user,omitempty"`
	SenderUserName  string `json:"sender_user_name,omitempty"`
	SenderChat      *Chat  `json:"sender_chat,omitempty"`
	Chat            *Chat  `json:"chat,omitempty"`
	MessageID       int64  `json:"message_id,omitempty"`
	AuthorSignature string `json:"author_signature,omitempty"`
}

// CopyTextButton represents an inline keyboard button that copies text.
type CopyTextButton struct {
	Text string `json:"text"`
}

// WebAppInfo describes a Web App.
type WebAppInfo struct {
	URL string `json:"url"`
}

// InlineKeyboardButton represents one button of an inline keyboard.
type InlineKeyboardButton struct {
	Text                         string          `json:"text"`
	URL                          string          `json:"url,omitempty"`
	CallbackData                 string          `json:"callback_data,omitempty"`
	WebApp                       *WebAppInfo     `json:"web_app,omitempty"`
	CopyText                     *CopyTextButton `json:"copy_text,omitempty"`
	SwitchInlineQuery            *string         `json:"switch_inline_query,omitempty"`
	SwitchInlineQueryCurrentChat *string         `json:"switch_inline_query_current_chat,omitempty"`
}

// InlineKeyboardMarkup represents an inline keyboard attached to a message.
type InlineKeyboardMarkup struct {
	InlineKeyboard [][]InlineKeyboardButton `json:"inline_keyboard"`
}

// LinkPreviewOptions describes options used for link preview generation.
type LinkPreviewOptions struct {
	IsDisabled bool   `json:"is_disabled,omitempty"`
	URL        string `json:"url,omitempty"`
}

// ForumTopicCreated represents a service message about a new forum topic created.
type ForumTopicCreated struct {
	Name              string `json:"name"`
	IconColor         int    `json:"icon_color"`
	IconCustomEmojiID string `json:"icon_custom_emoji_id,omitempty"`
}

// ForumTopicEdited represents a service message about an edited forum topic.
type ForumTopicEdited struct {
	Name              *string `json:"name,omitempty"`
	IconCustomEmojiID *string `json:"icon_custom_emoji_id,omitempty"`
}

// ForumTopicClosed represents a service message about a forum topic closed.
type ForumTopicClosed struct{}

// ForumTopicReopened represents a service message about a forum topic reopened.
type ForumTopicReopened struct{}

// GeneralForumTopicHidden represents a service message about General forum topic hidden.
type GeneralForumTopicHidden struct{}

// GeneralForumTopicUnhidden represents a service message about General forum topic unhidden.
type GeneralForumTopicUnhidden struct{}

// Message represents a Telegram Bot API message.
type Message struct {
	MessageID                 int64                      `json:"message_id"`
	MessageThreadID           int64                      `json:"message_thread_id,omitempty"`
	From                      *User                      `json:"from,omitempty"`
	SenderChat                *Chat                      `json:"sender_chat,omitempty"`
	Date                      int64                      `json:"date"`
	Chat                      Chat                       `json:"chat"`
	ForwardOrigin             *MessageOrigin             `json:"forward_origin,omitempty"`
	IsTopicMessage            bool                       `json:"is_topic_message,omitempty"`
	ReplyToMessage            *Message                   `json:"reply_to_message,omitempty"`
	ExternalReply             *ExternalReplyInfo         `json:"external_reply,omitempty"`
	Quote                     *TextQuote                 `json:"quote,omitempty"`
	EditDate                  int64                      `json:"edit_date,omitempty"`
	HasMediaSpoiler           bool                       `json:"has_media_spoiler,omitempty"`
	MediaGroupID              string                     `json:"media_group_id,omitempty"`
	AuthorSignature           string                     `json:"author_signature,omitempty"`
	Text                      string                     `json:"text,omitempty"`
	Entities                  []MessageEntity            `json:"entities,omitempty"`
	LinkPreviewOptions        *LinkPreviewOptions        `json:"link_preview_options,omitempty"`
	Animation                 *Animation                 `json:"animation,omitempty"`
	Audio                     *Audio                     `json:"audio,omitempty"`
	Document                  *Document                  `json:"document,omitempty"`
	Photo                     []PhotoSize                `json:"photo,omitempty"`
	Sticker                   *Sticker                   `json:"sticker,omitempty"`
	Video                     *Video                     `json:"video,omitempty"`
	VideoNote                 *VideoNote                 `json:"video_note,omitempty"`
	Voice                     *Voice                     `json:"voice,omitempty"`
	Caption                   string                     `json:"caption,omitempty"`
	CaptionEntities           []MessageEntity            `json:"caption_entities,omitempty"`
	Contact                   *Contact                   `json:"contact,omitempty"`
	Dice                      *Dice                      `json:"dice,omitempty"`
	Poll                      *Poll                      `json:"poll,omitempty"`
	Venue                     *Venue                     `json:"venue,omitempty"`
	Location                  *Location                  `json:"location,omitempty"`
	NewChatMembers            []User                     `json:"new_chat_members,omitempty"`
	LeftChatMember            *User                      `json:"left_chat_member,omitempty"`
	NewChatTitle              string                     `json:"new_chat_title,omitempty"`
	PinnedMessage             *Message                   `json:"pinned_message,omitempty"`
	ForumTopicCreated         *ForumTopicCreated         `json:"forum_topic_created,omitempty"`
	ForumTopicEdited          *ForumTopicEdited          `json:"forum_topic_edited,omitempty"`
	ForumTopicClosed          *ForumTopicClosed          `json:"forum_topic_closed,omitempty"`
	ForumTopicReopened        *ForumTopicReopened        `json:"forum_topic_reopened,omitempty"`
	GeneralForumTopicHidden   *GeneralForumTopicHidden   `json:"general_forum_topic_hidden,omitempty"`
	GeneralForumTopicUnhidden *GeneralForumTopicUnhidden `json:"general_forum_topic_unhidden,omitempty"`
	ReplyMarkup               *InlineKeyboardMarkup      `json:"reply_markup,omitempty"`
}

// ReactionType describes a reaction (emoji or custom_emoji).
type ReactionType struct {
	Type          string `json:"type"` // "emoji" | "custom_emoji" | "paid"
	Emoji         string `json:"emoji,omitempty"`
	CustomEmojiID string `json:"custom_emoji_id,omitempty"`
}

// ReactionCount represents a reaction added to a message along with the number of times it was added.
type ReactionCount struct {
	Type       ReactionType `json:"type"`
	TotalCount int          `json:"total_count"`
}

// MessageReactionUpdated represents a change of a reaction on a message performed by a user.
type MessageReactionUpdated struct {
	Chat        Chat           `json:"chat"`
	MessageID   int64          `json:"message_id"`
	User        *User          `json:"user,omitempty"`
	ActorChat   *Chat          `json:"actor_chat,omitempty"`
	Date        int64          `json:"date"`
	OldReaction []ReactionType `json:"old_reaction"`
	NewReaction []ReactionType `json:"new_reaction"`
}

// MessageReactionCountUpdated represents reaction changes on a message with anonymous reactions.
type MessageReactionCountUpdated struct {
	Chat      Chat            `json:"chat"`
	MessageID int64           `json:"message_id"`
	Date      int64           `json:"date"`
	Reactions []ReactionCount `json:"reactions"`
}

// CallbackQuery represents an incoming callback query from a callback button in an inline keyboard.
type CallbackQuery struct {
	ID              string   `json:"id"`
	From            User     `json:"from"`
	Message         *Message `json:"message,omitempty"`
	InlineMessageID string   `json:"inline_message_id,omitempty"`
	ChatInstance    string   `json:"chat_instance,omitempty"`
	Data            string   `json:"data,omitempty"`
}

// ChatMember represents information about one member of a chat.
type ChatMember struct {
	Status            string `json:"status"` // "creator" | "administrator" | "member" | "restricted" | "left" | "kicked"
	User              User   `json:"user"`
	CustomTitle       string `json:"custom_title,omitempty"`
	IsAnonymous       bool   `json:"is_anonymous,omitempty"`
	CanManageChat     bool   `json:"can_manage_chat,omitempty"`
	CanPostMessages   bool   `json:"can_post_messages,omitempty"`
	CanEditMessages   bool   `json:"can_edit_messages,omitempty"`
	CanDeleteMessages bool   `json:"can_delete_messages,omitempty"`
	CanInviteUsers    bool   `json:"can_invite_users,omitempty"`
	CanPinMessages    bool   `json:"can_pin_messages,omitempty"`
}

// ChatMemberUpdated represents changes in the status of a chat member.
type ChatMemberUpdated struct {
	Chat          Chat       `json:"chat"`
	From          User       `json:"from"`
	Date          int64      `json:"date"`
	OldChatMember ChatMember `json:"old_chat_member"`
	NewChatMember ChatMember `json:"new_chat_member"`
}

// Update represents an incoming Bot API update.
type Update struct {
	UpdateID             int64                        `json:"update_id"`
	Message              *Message                     `json:"message,omitempty"`
	EditedMessage        *Message                     `json:"edited_message,omitempty"`
	ChannelPost          *Message                     `json:"channel_post,omitempty"`
	EditedChannelPost    *Message                     `json:"edited_channel_post,omitempty"`
	MessageReaction      *MessageReactionUpdated      `json:"message_reaction,omitempty"`
	MessageReactionCount *MessageReactionCountUpdated `json:"message_reaction_count,omitempty"`
	CallbackQuery        *CallbackQuery               `json:"callback_query,omitempty"`
	MyChatMember         *ChatMemberUpdated           `json:"my_chat_member,omitempty"`
}

// WebhookInfo describes the current status of a webhook.
type WebhookInfo struct {
	URL                  string   `json:"url"`
	HasCustomCertificate bool     `json:"has_custom_certificate"`
	PendingUpdateCount   int      `json:"pending_update_count"`
	LastErrorMessage     string   `json:"last_error_message,omitempty"`
	AllowedUpdates       []string `json:"allowed_updates,omitempty"`
}

// File represents a file ready to be downloaded via Bot API.
type File struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileSize     int64  `json:"file_size,omitempty"`
	FilePath     string `json:"file_path,omitempty"`
}

// ReplyParameters describes reply parameters for outgoing messages.
type ReplyParameters struct {
	MessageID                int64           `json:"message_id"`
	AllowSendingWithoutReply bool            `json:"allow_sending_without_reply,omitempty"`
	Quote                    string          `json:"quote,omitempty"`
	QuoteEntities            []MessageEntity `json:"quote_entities,omitempty"`
	QuotePosition            int             `json:"quote_position,omitempty"`
}

// GetUpdatesRequest configures getUpdates long polling.
type GetUpdatesRequest struct {
	Offset         int64    `json:"offset,omitempty"`
	Limit          int      `json:"limit,omitempty"`
	Timeout        int      `json:"timeout,omitempty"`
	AllowedUpdates []string `json:"allowed_updates"`
}

// SendMessageRequest configures sendMessage.
type SendMessageRequest struct {
	ChatID             int64               `json:"chat_id"`
	MessageThreadID    int64               `json:"message_thread_id,omitempty"`
	Text               string              `json:"text"`
	ParseMode          string              `json:"parse_mode,omitempty"`
	LinkPreviewOptions *LinkPreviewOptions `json:"link_preview_options,omitempty"`
	ReplyParameters    *ReplyParameters    `json:"reply_parameters,omitempty"`
}

// InputFile supplies bytes or a reader for multipart upload (or a file_id / URL reference).
type InputFile struct {
	FileName string
	MIMEType string
	Size     int64 // optional known size; -1 if unknown
	Reader   io.Reader
	FileRef  string // optional Telegram file_id or HTTP URL when Reader == nil
}

// SendMediaRequest configures sendPhoto, sendVideo, sendVoice, sendAudio, or sendDocument.
type SendMediaRequest struct {
	ChatID          int64
	MessageThreadID int64
	Caption         string
	ParseMode       string
	ReplyParameters *ReplyParameters
	File            InputFile
}

// MediaGroupItem represents one item in SendMediaGroupRequest (2..10 items).
type MediaGroupItem struct {
	Type      string // "photo" | "video" | "audio" | "document"
	Caption   string
	ParseMode string
	File      InputFile
}

// SendMediaGroupRequest configures sendMediaGroup.
type SendMediaGroupRequest struct {
	ChatID          int64
	MessageThreadID int64
	ReplyParameters *ReplyParameters
	Media           []MediaGroupItem
}

// EditMessageTextRequest configures editMessageText.
type EditMessageTextRequest struct {
	ChatID             int64               `json:"chat_id"`
	MessageID          int64               `json:"message_id"`
	Text               string              `json:"text"`
	ParseMode          string              `json:"parse_mode,omitempty"`
	LinkPreviewOptions *LinkPreviewOptions `json:"link_preview_options,omitempty"`
}

// EditMessageCaptionRequest configures editMessageCaption.
type EditMessageCaptionRequest struct {
	ChatID    int64  `json:"chat_id"`
	MessageID int64  `json:"message_id"`
	Caption   string `json:"caption"`
	ParseMode string `json:"parse_mode,omitempty"`
}

// SetMessageReactionRequest configures setMessageReaction.
type SetMessageReactionRequest struct {
	ChatID    int64          `json:"chat_id"`
	MessageID int64          `json:"message_id"`
	Reaction  []ReactionType `json:"reaction"`
	IsBig     bool           `json:"is_big,omitempty"`
}

// ForwardMessageRequest configures forwardMessage.
type ForwardMessageRequest struct {
	ChatID              int64 `json:"chat_id"`
	MessageThreadID     int64 `json:"message_thread_id,omitzero"`
	FromChatID          int64 `json:"from_chat_id"`
	MessageID           int64 `json:"message_id"`
	DisableNotification bool  `json:"disable_notification,omitzero"`
}

// AnswerCallbackQueryRequest configures answerCallbackQuery.
type AnswerCallbackQueryRequest struct {
	CallbackQueryID string `json:"callback_query_id"`
	Text            string `json:"text,omitempty"`
	ShowAlert       bool   `json:"show_alert,omitempty"`
}
