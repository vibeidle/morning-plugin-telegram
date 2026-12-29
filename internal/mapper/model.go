package mapper

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"strconv"
	"strings"
	"time"

	"github.com/vibeidle/morning/pkg/channel/content"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

// RecordToModelMessage converts a store.MessageRecord into a morning model.Message.
func RecordToModelMessage(rec store.MessageRecord, sessionName string) model.Message {
	return RecordToModelMessageWithAvatar(rec, sessionName, "")
}

// RecordToModelMessageWithAvatar converts a store.MessageRecord into a morning model.Message
// and attaches senderAvatarURL to payload.telegram.senderAvatarURL when non-empty.
// Enforces M6 cross-session isolation: when rec.ReplyToPeerID != "", top-level model.Message.ReplyTo is "".
func RecordToModelMessageWithAvatar(rec store.MessageRecord, sessionName, senderAvatarURL string) model.Message {
	mediaItems := []model.Media{}
	if rec.MediaJSON != "" && rec.MediaJSON != "[]" {
		_ = json.Unmarshal([]byte(rec.MediaJSON), &mediaItems)
	}
	mentions := []model.Mention{}
	if rec.MentionsJSON != "" && rec.MentionsJSON != "[]" {
		_ = json.Unmarshal([]byte(rec.MentionsJSON), &mentions)
	}

	var t time.Time
	if rec.TimestampMS > 0 {
		t = time.UnixMilli(rec.TimestampMS).UTC()
	}

	// M6: Cross-session replies MUST leave top-level model.Message.ReplyTo empty;
	// cross-session target metadata lives exclusively in payload.telegram.reply.
	replyTo := ""
	if rec.ReplyToMsgID > 0 && rec.ReplyToPeerID == "" {
		replyTo = strconv.FormatInt(rec.ReplyToMsgID, 10)
	}

	var payload jsontext.Value
	needPayloadRewrite := senderAvatarURL != "" || rec.ReplyToSnapshotJSON != ""
	if needPayloadRewrite {
		var env contract.MessagePayloadEnvelope
		if rec.PayloadJSON != "" {
			_ = json.Unmarshal([]byte(rec.PayloadJSON), &env)
		}
		if env.Telegram == nil {
			env.Telegram = &contract.MessagePayload{}
		}
		if senderAvatarURL != "" && env.Telegram.SenderAvatarURL == "" {
			env.Telegram.SenderAvatarURL = senderAvatarURL
		}
		if rec.ReplyToSnapshotJSON != "" {
			if snap, ok := UnmarshalReplySnapshotJSON(rec.ReplyToSnapshotJSON); ok {
				if env.Telegram.Reply == nil {
					env.Telegram.Reply = &snap
				} else {
					if snap.Deleted {
						env.Telegram.Reply.Deleted = true
					}
					if snap.Snippet == "" && !env.Telegram.Reply.IsQuote && env.Telegram.Reply.MediaType != "" && env.Telegram.Reply.Snippet == "["+env.Telegram.Reply.MediaType+"]" {
						env.Telegram.Reply.Snippet = ""
					}
				}
			}
		} else if env.Telegram.Reply != nil {
			SanitizeLegacyMediaReplySnippet(env.Telegram.Reply)
		}
		if env.Telegram.Reply != nil {
			if env.Quote == nil {
				env.Quote = &content.Quote{
					MessageID:  env.Telegram.Reply.MessageID,
					SenderID:   env.Telegram.Reply.SenderID,
					SenderName: env.Telegram.Reply.SenderName,
					Type:       env.Telegram.Reply.MediaType,
					Content:    env.Telegram.Reply.Snippet,
				}
			} else if !env.Telegram.Reply.IsQuote && env.Telegram.Reply.MediaType != "" && env.Telegram.Reply.Snippet == "" && env.Quote.Content == "["+env.Telegram.Reply.MediaType+"]" {
				env.Quote.Content = ""
			}
		}
		if env.Forward == nil && env.Telegram.Forward != nil {
			env.Forward = BuildStandardForward(env.Telegram.Forward)
		}
		if raw, err := json.Marshal(env); err == nil {
			payload = jsontext.Value(raw)
		} else if rec.PayloadJSON != "" {
			payload = jsontext.Value(rec.PayloadJSON)
		}
	} else if rec.PayloadJSON != "" {
		payload = jsontext.Value(rec.PayloadJSON)
	}

	contentText := rec.Content
	if rec.MsgType == model.MessageTypeSystem {
		contentText = SanitizeLegacyServiceEventText(contentText)
	}

	return model.Message{
		ID:            strconv.FormatInt(rec.MsgID, 10),
		SessionID:     rec.SessionID,
		SessionName:   sessionName,
		SenderID:      rec.SenderID,
		SenderName:    rec.SenderName,
		IsSelf:        rec.IsSelf,
		IsMentionSelf: rec.IsMentionSelf,
		Time:          t,
		Type:          rec.MsgType,
		Content:       contentText,
		Media:         mediaItems,
		Mentions:      mentions,
		Payload:       payload,
		ReplyTo:       replyTo,
		SubsessionID:  rec.SubsessionID,
	}
}

// NB #8 (SPEC v3 §1.4.4): Keep replySnapshotSchemaVersion and legacy placeholder cleanup threshold
// strictly fixed at 2 (< 2) even as backward-compatible ReplyRef fields (e.g. FileName) are added,
// so legitimate literal "[image]" captions persisted in v2 snapshots are never wiped!
const replySnapshotSchemaVersion = 2

type storedReplySnapshot struct {
	Version int `json:"_v,omitempty"`
	contract.ReplyRef
}

// MarshalReplySnapshotJSON serializes a ReplyRef for internal SQLite persistence with an internal
// version marker (_v=2) that is stripped on read and never exposed on external API DTOs.
func MarshalReplySnapshotJSON(ref contract.ReplyRef) (string, error) {
	raw, err := json.Marshal(storedReplySnapshot{
		Version:  replySnapshotSchemaVersion,
		ReplyRef: ref,
	})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// UnmarshalReplySnapshotJSON decodes a persisted reply_to_snapshot_json row into a clean external
// contract.ReplyRef. Legacy snapshots without _v >= 2 have media-only bracket placeholders (e.g. "[image]")
// sanitized to "", while v2+ snapshots preserve literal captions intact.
func UnmarshalReplySnapshotJSON(raw string) (contract.ReplyRef, bool) {
	if raw == "" {
		return contract.ReplyRef{}, false
	}
	var stored storedReplySnapshot
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return contract.ReplyRef{}, false
	}
	ref := stored.ReplyRef
	if stored.Version < replySnapshotSchemaVersion {
		SanitizeLegacyMediaReplySnippet(&ref)
	}
	return ref, true
}

// SanitizeLegacyMediaReplySnippet strips legacy bracket placeholders like "[image]" or "[video]"
// persisted in older reply_to_snapshot_json rows without touching real captions or explicit quotes.
func SanitizeLegacyMediaReplySnippet(ref *contract.ReplyRef) {
	if ref == nil || ref.IsQuote || ref.MediaType == "" {
		return
	}
	if ref.Snippet == "["+ref.MediaType+"]" {
		ref.Snippet = ""
	}
}

// ConversationToModelSession converts a store.ConversationRecord into a morning model.Session.
func ConversationToModelSession(conv store.ConversationRecord) model.Session {
	return ConversationToModelSessionWithBotCommands(conv, nil)
}

// ConversationToModelSessionWithBotCommands converts a store.ConversationRecord into a morning model.Session,
// optionally attaching fetched BotCommands for User -> Bot direct chats.
func ConversationToModelSessionWithBotCommands(conv store.ConversationRecord, botCommands []contract.BotCommand) model.Session {
	contactID := ""
	groupID := ""
	if conv.ChatType == contract.ChatTypePrivate || conv.ChatType == contract.ChatTypeBot {
		if conv.PeerUserID != "" {
			contactID = conv.PeerUserID
		} else {
			contactID = conv.SessionID
		}
	} else {
		groupID = conv.SessionID
	}

	var lastTime time.Time
	if conv.LastMsgTimeMS > 0 {
		lastTime = time.UnixMilli(conv.LastMsgTimeMS).UTC()
	}

	indexingState := "indexed"
	historyState := contract.HistorySyncStateComplete
	if !conv.HistoryExhausted {
		indexingState = "indexing"
		historyState = contract.HistorySyncStateIdle
	}

	var oldestTime string
	if conv.OldestMessageTimeMS > 0 {
		oldestTime = time.UnixMilli(conv.OldestMessageTimeMS).UTC().Format(time.RFC3339)
	}

	membership := conv.Membership
	if membership == "" {
		membership = contract.MembershipJoined
	}

	canPinMessages := conv.CanPinMessages
	var isBlocked, isDeleted bool
	if conv.ChatType == contract.ChatTypePrivate || conv.ChatType == contract.ChatTypeBot {
		canPinMessages = true
		isBlocked = conv.PeerIsBlocked
		isDeleted = conv.PeerIsDeleted
	}

	sp := contract.SessionPayload{
		ChatType:                  conv.ChatType,
		Username:                  conv.Username,
		Usernames:                 conv.Usernames,
		Membership:                membership,
		Pinned:                    conv.Pinned,
		PinnedOrder:               conv.PinnedOrder,
		Archived:                  conv.FolderArchive,
		Muted:                     conv.EffectiveMuted(time.Now()),
		MuteUntil:                 conv.MuteUntil,
		UnreadCount:               conv.UnreadCount,
		UnreadMentionsCount:       conv.UnreadMentionsCount,
		CanPost:                   conv.CanPost,
		CanPinMessages:            canPinMessages,
		CanDeleteMessages:         conv.CanDeleteMessages,
		IsBlocked:                 isBlocked,
		IsDeleted:                 isDeleted,
		ReadInboxMaxID:            conv.ReadInboxMaxID,
		ReadOutboxMaxID:           conv.ReadOutboxMaxID,
		LastMsgID:                 conv.LastMsgID,
		IsForum:                   conv.IsForum,
		LinkedDiscussionSessionID: conv.LinkedDiscussionSessionID,
		MemberCount:               conv.MemberCount,
		OnlineCount:               conv.OnlineCount,
		MembersPartial:            conv.MembersPartial,
		BotCommands:               botCommands,
		HistorySync: &contract.HistorySyncStatus{
			State:             historyState,
			OldestMessageTime: oldestTime,
		},
	}
	payloadRaw, _ := json.Marshal(contract.SessionPayloadEnvelope{Telegram: &sp})

	return model.Session{
		ID:              conv.SessionID,
		IndexingState:   indexingState,
		Name:            conv.Title,
		AvatarURL:       conv.AvatarFileID,
		ContactID:       contactID,
		GroupID:         groupID,
		LastMessageTime: lastTime,
		Content:         SanitizeLegacyServiceEventText(conv.LastMsgPreview),
		Payload:         payloadRaw,
	}
}

// TopicToModelSubsession converts a store.TopicRecord into a morning model.Subsession.
func TopicToModelSubsession(t store.TopicRecord) model.Subsession {
	var lastReplyTime time.Time
	if t.LastReplyTimeMS > 0 {
		lastReplyTime = time.UnixMilli(t.LastReplyTimeMS).UTC()
	}
	tgPayload := map[string]any{
		"iconColor":   t.IconColor,
		"iconEmojiID": t.IconEmojiID,
		"closed":      t.Closed,
		"pinned":      t.Pinned,
		"hidden":      t.Hidden,
		"unreadCount": t.UnreadCount,
	}
	if t.ReadInboxMaxID > 0 {
		tgPayload["readInboxMaxID"] = t.ReadInboxMaxID
	}
	payloadRaw, _ := json.Marshal(map[string]any{
		"telegram": tgPayload,
	})
	return model.Subsession{
		ID:              store.ExternalTopicSubsessionID(t.SubsessionID),
		SessionID:       t.SessionID,
		AnchorMessageID: strconv.FormatInt(t.AnchorMsgID, 10),
		Name:            t.Title,
		ReplyCount:      t.ReplyCount,
		LastReplyTime:   lastReplyTime,
		Content:         SanitizeLegacyServiceEventText(t.LastReplyPreview),
		Payload:         payloadRaw,
	}
}

// BuildStandardForward derives the standard Channel Protocol v1 content.Forward
// metadata from Telegram forward origin details without altering Message.Type.
// Priority: display/hidden name (when distinct from raw ID) -> "@username" -> raw ID / fallback name.
func BuildStandardForward(fwd *contract.MessageForward) *content.Forward {
	if fwd == nil {
		return nil
	}
	name := strings.TrimSpace(fwd.FromName)
	username := strings.TrimPrefix(strings.TrimSpace(fwd.FromUsername), "@")
	fromID := strings.TrimSpace(fwd.FromID)

	var title string
	switch {
	case name != "" && name != fromID:
		title = name
	case username != "":
		title = "@" + username
	case name != "":
		title = name
	case fromID != "":
		title = fromID
	default:
		return nil
	}
	return &content.Forward{Title: title}
}

// BuildAlbumSendData constructs SendResult.Data carrying telegram.albumMessageIDs (R6).
func BuildAlbumSendData(albumMsgIDs []string) jsontext.Value {
	if len(albumMsgIDs) == 0 {
		return nil
	}
	raw, _ := json.Marshal(map[string]any{
		"telegram": map[string]any{
			"albumMessageIDs": albumMsgIDs,
		},
	})
	return raw
}
