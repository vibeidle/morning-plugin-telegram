package mapper

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/constant"
	"github.com/vibeidle/morning/pkg/channel/content"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// ErrMediaRegister wraps storage/registration errors during media_assets persistence (M2).
// Callers MUST treat this as a storage error that halts update watermark advancement rather than a C4 parse failure.
var ErrMediaRegister = errors.New("mapper: media registration failed")

// MediaRegistrar registers upstream media metadata and returns canonical media:// references.
type MediaRegistrar interface {
	Register(ctx context.Context, in media.RegisterInput) (string, store.MediaAssetRecord, error)
}

// TopicEvent captures a forum topic metadata change observed in a service message.
type TopicEvent struct {
	SessionID    string
	SubsessionID string
	AnchorMsgID  int64
	Title        *string
	IconColor    *int
	IconEmojiID  *int64
	Closed       *bool
	Hidden       *bool
	CreatedAtMS  int64
}

// MappedMessage holds all store records derived from a single Bot API message.
type MappedMessage struct {
	Peer         tgid.Peer
	ChatType     string
	Conversation store.ConversationRecord
	Message      store.MessageRecord
	SenderUser   *store.UserRecord
	TopicEvent   *TopicEvent
}

// PeerFromBotChat converts a Bot API Chat into a validated arithmetic tgid.Peer and chatType.
func PeerFromBotChat(chat botapi.Chat, peerIsBot bool) (tgid.Peer, string, error) {
	peer, err := tgid.FromTDLib(constant.TDLibPeerID(chat.ID))
	if err != nil {
		return tgid.Peer{}, "", err
	}
	chatType := chat.Type
	switch chatType {
	case contract.ChatTypePrivate:
		if peerIsBot {
			chatType = contract.ChatTypeBot
		}
	case contract.ChatTypeGroup, contract.ChatTypeSupergroup, contract.ChatTypeChannel:
	default:
		switch peer.Kind {
		case tgid.KindUser:
			chatType = contract.ChatTypePrivate
		case tgid.KindChat:
			chatType = contract.ChatTypeGroup
		case tgid.KindChannel:
			chatType = contract.ChatTypeSupergroup
		}
	}
	return peer, chatType, nil
}

// ChatTitle derives a display title for a Bot API Chat.
func ChatTitle(chat botapi.Chat) string {
	if strings.TrimSpace(chat.Title) != "" {
		return strings.TrimSpace(chat.Title)
	}
	name := strings.TrimSpace(chat.FirstName)
	if strings.TrimSpace(chat.LastName) != "" {
		if name != "" {
			name += " "
		}
		name += strings.TrimSpace(chat.LastName)
	}
	if name != "" {
		return name
	}
	if chat.Username != "" {
		return "@" + chat.Username
	}
	return strconv.FormatInt(chat.ID, 10)
}

// MapBotMessage converts a Bot API Message into store ConversationRecord, MessageRecord,
// optional UserRecord, and optional TopicEvent strictly following SPEC §4.1-§4.4.
func MapBotMessage(ctx context.Context, msg *botapi.Message, selfUser *botapi.User, mediaReg MediaRegistrar) (*MappedMessage, error) {
	if msg == nil {
		return nil, fmt.Errorf("mapper: nil bot message")
	}

	peerIsBot := msg.Chat.Type == contract.ChatTypePrivate && msg.From != nil && msg.From.ID == msg.Chat.ID && msg.From.IsBot
	peer, chatType, err := PeerFromBotChat(msg.Chat, peerIsBot)
	if err != nil {
		return nil, err
	}
	sessionID := peer.SessionID()

	// Forum subsession calculation (SPEC §4.1):
	// General topic (message_thread_id == 0 || 1) maps to main timeline "".
	subsessionID := ""
	if msg.Chat.IsForum && msg.MessageThreadID > 1 {
		sub, subErr := tgid.FormatTopicSubsessionID(int(msg.MessageThreadID))
		if subErr == nil {
			subsessionID = sub
		}
	}

	// Sender identity & isSelf.
	var senderID, senderName, senderUsername string
	var isSelf bool
	var senderUser *store.UserRecord
	if msg.From != nil {
		senderID = strconv.FormatInt(msg.From.ID, 10)
		senderName = msg.From.DisplayName()
		senderUsername = msg.From.Username
		if selfUser != nil && msg.From.ID == selfUser.ID {
			isSelf = true
		}
		var uNames []string
		if msg.From.Username != "" {
			uNames = []string{msg.From.Username}
		}
		senderUser = &store.UserRecord{
			UserID:    senderID,
			IsBot:     msg.From.IsBot,
			Username:  msg.From.Username,
			Usernames: uNames,
			FirstName: msg.From.FirstName,
			LastName:  msg.From.LastName,
		}
	} else if msg.SenderChat != nil {
		senderID = strconv.FormatInt(msg.SenderChat.ID, 10)
		senderName = ChatTitle(*msg.SenderChat)
		senderUsername = msg.SenderChat.Username
	} else if msg.Chat.Type == contract.ChatTypeChannel {
		senderID = sessionID
		senderName = ChatTitle(msg.Chat)
		senderUsername = msg.Chat.Username
	}

	timestampMS := msg.Date * 1000
	editDateMS := msg.EditDate * 1000

	// Content text & UTF-16 entities.
	bodyText := msg.Text
	rawEntities := msg.Entities
	if bodyText == "" && msg.Caption != "" {
		bodyText = msg.Caption
		rawEntities = msg.CaptionEntities
	}
	tgEntities, mentions, isMentionSelf := ConvertEntities(bodyText, rawEntities, selfUser)

	// Determine standard Message.Type, attachments, content.Payload, and payload.telegram.
	msgType := model.MessageTypeText
	contentText := bodyText
	mediaItems := make([]model.Media, 0)
	env := contract.MessagePayloadEnvelope{
		Telegram: &contract.MessagePayload{
			GroupedID:       msg.MediaGroupID,
			Entities:        tgEntities,
			HasMediaSpoiler: msg.HasMediaSpoiler,
			PostAuthor:      msg.AuthorSignature,
			CanEdit:         isSelf,
			SenderUsername:  senderUsername,
		},
	}
	if editDateMS > 0 {
		env.Telegram.EditedAt = time.UnixMilli(editDateMS).UTC().Format(time.RFC3339)
	}

	regMedia := func(in media.RegisterInput) (string, error) {
		if mediaReg == nil {
			return "", nil
		}
		in.SessionID = sessionID
		in.MsgID = msg.MessageID
		ref, _, regErr := mediaReg.Register(ctx, in)
		if regErr != nil {
			return "", fmt.Errorf("%w: %w", ErrMediaRegister, regErr)
		}
		return ref, nil
	}

	var topicEv *TopicEvent

	switch {
	case msg.ForumTopicCreated != nil:
		msgType = model.MessageTypeSystem
		contentText = fmt.Sprintf("Topic created: %s", msg.ForumTopicCreated.Name)
		title := msg.ForumTopicCreated.Name
		iconColor := msg.ForumTopicCreated.IconColor
		var iconEmojiID int64
		if msg.ForumTopicCreated.IconCustomEmojiID != "" {
			iconEmojiID, _ = strconv.ParseInt(msg.ForumTopicCreated.IconCustomEmojiID, 10, 64)
		}
		tid := msg.MessageThreadID
		if tid <= 0 {
			tid = msg.MessageID
		}
		if sub, err := tgid.FormatTopicSubsessionID(int(tid)); err == nil && sub != "" {
			topicEv = &TopicEvent{
				SessionID:    sessionID,
				SubsessionID: sub,
				AnchorMsgID:  tid,
				Title:        &title,
				IconColor:    &iconColor,
				IconEmojiID:  &iconEmojiID,
				CreatedAtMS:  timestampMS,
			}
		}

	case msg.ForumTopicEdited != nil:
		msgType = model.MessageTypeSystem
		if msg.ForumTopicEdited.Name != nil {
			contentText = fmt.Sprintf("Topic renamed to: %s", *msg.ForumTopicEdited.Name)
		} else {
			contentText = "Topic icon updated"
		}
		if subsessionID != "" {
			ev := &TopicEvent{
				SessionID:    sessionID,
				SubsessionID: subsessionID,
				AnchorMsgID:  msg.MessageThreadID,
				Title:        msg.ForumTopicEdited.Name,
			}
			if msg.ForumTopicEdited.IconCustomEmojiID != nil {
				v, _ := strconv.ParseInt(*msg.ForumTopicEdited.IconCustomEmojiID, 10, 64)
				ev.IconEmojiID = &v
			}
			topicEv = ev
		}

	case msg.ForumTopicClosed != nil:
		msgType = model.MessageTypeSystem
		contentText = "Topic closed"
		if subsessionID != "" {
			closed := true
			topicEv = &TopicEvent{
				SessionID:    sessionID,
				SubsessionID: subsessionID,
				AnchorMsgID:  msg.MessageThreadID,
				Closed:       &closed,
			}
		}

	case msg.ForumTopicReopened != nil:
		msgType = model.MessageTypeSystem
		contentText = "Topic reopened"
		if subsessionID != "" {
			closed := false
			topicEv = &TopicEvent{
				SessionID:    sessionID,
				SubsessionID: subsessionID,
				AnchorMsgID:  msg.MessageThreadID,
				Closed:       &closed,
			}
		}

	case msg.GeneralForumTopicHidden != nil:
		msgType = model.MessageTypeSystem
		contentText = "General topic hidden"

	case msg.GeneralForumTopicUnhidden != nil:
		msgType = model.MessageTypeSystem
		contentText = "General topic unhidden"

	case len(msg.NewChatMembers) > 0:
		msgType = model.MessageTypeSystem
		names := make([]string, 0, len(msg.NewChatMembers))
		for i := range msg.NewChatMembers {
			names = append(names, msg.NewChatMembers[i].DisplayName())
		}
		contentText = fmt.Sprintf("%s joined the chat", strings.Join(names, ", "))

	case msg.LeftChatMember != nil:
		msgType = model.MessageTypeSystem
		contentText = fmt.Sprintf("%s left the chat", msg.LeftChatMember.DisplayName())

	case msg.NewChatTitle != "":
		msgType = model.MessageTypeSystem
		contentText = fmt.Sprintf("Chat title changed to %s", msg.NewChatTitle)

	case msg.PinnedMessage != nil:
		msgType = model.MessageTypeSystem
		contentText = "Pinned a message"

	case len(msg.Photo) > 0:
		msgType = model.MessageTypeImage
		best := pickLargestPhoto(msg.Photo)
		ref, regErr := regMedia(media.RegisterInput{
			SourceKey: "bot:" + best.FileUniqueID,
			Kind:      model.MediaTypeImage,
			BotFileID: best.FileID,
			MIMEType:  "image/jpeg",
			Ext:       "jpg",
			SizeBytes: best.FileSize,
			Width:     best.Width,
			Height:    best.Height,
		})
		if regErr != nil {
			return nil, regErr
		}
		if ref != "" {
			mediaItems = append(mediaItems, model.Media{
				URL:      ref,
				Type:     model.MediaTypeImage,
				MIMEType: "image/jpeg",
				Size:     best.FileSize,
				Width:    best.Width,
				Height:   best.Height,
			})
		}

	case msg.Animation != nil:
		msgType = model.MessageTypeVideo
		env.Telegram.IsAnimation = true
		a := msg.Animation
		mimeType := a.MIMEType
		if mimeType == "" {
			mimeType = "video/mp4"
		}
		ref, regErr := regMedia(media.RegisterInput{
			SourceKey:  "bot:" + a.FileUniqueID,
			Kind:       model.MediaTypeVideo,
			BotFileID:  a.FileID,
			MIMEType:   mimeType,
			FileName:   a.FileName,
			SizeBytes:  a.FileSize,
			Width:      a.Width,
			Height:     a.Height,
			DurationMS: int64(a.Duration) * 1000,
		})
		if regErr != nil {
			return nil, regErr
		}
		thumbRef, thumbErr := registerThumbnail(ctx, regMedia, a.Thumbnail)
		if thumbErr != nil {
			return nil, thumbErr
		}
		if ref != "" {
			mediaItems = append(mediaItems, model.Media{
				URL:                  ref,
				Type:                 model.MediaTypeVideo,
				Name:                 a.FileName,
				MIMEType:             mimeType,
				Size:                 a.FileSize,
				Width:                a.Width,
				Height:               a.Height,
				DurationMilliseconds: int64(a.Duration) * 1000,
				Thumbnail:            thumbRef,
			})
		}

	case msg.VideoNote != nil:
		msgType = model.MessageTypeVideo
		env.Telegram.IsVideoNote = true
		vn := msg.VideoNote
		ref, regErr := regMedia(media.RegisterInput{
			SourceKey:  "bot:" + vn.FileUniqueID,
			Kind:       model.MediaTypeVideo,
			BotFileID:  vn.FileID,
			MIMEType:   "video/mp4",
			Ext:        "mp4",
			SizeBytes:  vn.FileSize,
			Width:      vn.Length,
			Height:     vn.Length,
			DurationMS: int64(vn.Duration) * 1000,
		})
		if regErr != nil {
			return nil, regErr
		}
		thumbRef, thumbErr := registerThumbnail(ctx, regMedia, vn.Thumbnail)
		if thumbErr != nil {
			return nil, thumbErr
		}
		if ref != "" {
			mediaItems = append(mediaItems, model.Media{
				URL:                  ref,
				Type:                 model.MediaTypeVideo,
				MIMEType:             "video/mp4",
				Size:                 vn.FileSize,
				Width:                vn.Length,
				Height:               vn.Length,
				DurationMilliseconds: int64(vn.Duration) * 1000,
				Thumbnail:            thumbRef,
			})
		}

	case msg.Video != nil:
		msgType = model.MessageTypeVideo
		v := msg.Video
		mimeType := v.MIMEType
		if mimeType == "" {
			mimeType = "video/mp4"
		}
		ref, regErr := regMedia(media.RegisterInput{
			SourceKey:  "bot:" + v.FileUniqueID,
			Kind:       model.MediaTypeVideo,
			BotFileID:  v.FileID,
			MIMEType:   mimeType,
			FileName:   v.FileName,
			SizeBytes:  v.FileSize,
			Width:      v.Width,
			Height:     v.Height,
			DurationMS: int64(v.Duration) * 1000,
		})
		if regErr != nil {
			return nil, regErr
		}
		thumbRef, thumbErr := registerThumbnail(ctx, regMedia, v.Thumbnail)
		if thumbErr != nil {
			return nil, thumbErr
		}
		if ref != "" {
			mediaItems = append(mediaItems, model.Media{
				URL:                  ref,
				Type:                 model.MediaTypeVideo,
				Name:                 v.FileName,
				MIMEType:             mimeType,
				Size:                 v.FileSize,
				Width:                v.Width,
				Height:               v.Height,
				DurationMilliseconds: int64(v.Duration) * 1000,
				Thumbnail:            thumbRef,
			})
		}

	case msg.Voice != nil:
		msgType = model.MessageTypeVoice
		v := msg.Voice
		mimeType := v.MIMEType
		if mimeType == "" {
			mimeType = "audio/ogg"
		}
		ref, regErr := regMedia(media.RegisterInput{
			SourceKey:  "bot:" + v.FileUniqueID,
			Kind:       model.MediaTypeVoice,
			BotFileID:  v.FileID,
			MIMEType:   mimeType,
			Ext:        "ogg",
			SizeBytes:  v.FileSize,
			DurationMS: int64(v.Duration) * 1000,
		})
		if regErr != nil {
			return nil, regErr
		}
		if ref != "" {
			if isOggOpusVoice(mimeType, "") {
				if cafRef, cafErr := regMedia(media.RegisterInput{
					SourceKey:  "bot:" + v.FileUniqueID + ":caf",
					Kind:       "voice_caf",
					BotFileID:  v.FileID,
					MIMEType:   "audio/x-caf",
					Ext:        "caf",
					SizeBytes:  0,
					DurationMS: int64(v.Duration) * 1000,
				}); cafErr == nil && cafRef != "" {
					env.Telegram.VoiceCafRef = cafRef
				}
			}
			mediaItems = append(mediaItems, model.Media{
				URL:                  ref,
				Type:                 model.MediaTypeVoice,
				MIMEType:             mimeType,
				Size:                 v.FileSize,
				DurationMilliseconds: int64(v.Duration) * 1000,
			})
		}

	case msg.Audio != nil:
		msgType = model.MessageTypeFile
		a := msg.Audio
		mimeType := a.MIMEType
		if mimeType == "" {
			mimeType = "audio/mpeg"
		}
		fileName := a.FileName
		if fileName == "" && a.Title != "" {
			fileName = a.Title + ".mp3"
		}
		ref, regErr := regMedia(media.RegisterInput{
			SourceKey:  "bot:" + a.FileUniqueID,
			Kind:       model.MediaTypeFile,
			BotFileID:  a.FileID,
			MIMEType:   mimeType,
			FileName:   fileName,
			SizeBytes:  a.FileSize,
			DurationMS: int64(a.Duration) * 1000,
		})
		if regErr != nil {
			return nil, regErr
		}
		if ref != "" {
			mediaItems = append(mediaItems, model.Media{
				URL:                  ref,
				Type:                 model.MediaTypeFile,
				Name:                 fileName,
				MIMEType:             mimeType,
				Size:                 a.FileSize,
				DurationMilliseconds: int64(a.Duration) * 1000,
			})
		}

	case msg.Document != nil:
		msgType = model.MessageTypeFile
		d := msg.Document
		ref, regErr := regMedia(media.RegisterInput{
			SourceKey: "bot:" + d.FileUniqueID,
			Kind:      model.MediaTypeFile,
			BotFileID: d.FileID,
			MIMEType:  d.MIMEType,
			FileName:  d.FileName,
			SizeBytes: d.FileSize,
		})
		if regErr != nil {
			return nil, regErr
		}
		if ref != "" {
			mediaItems = append(mediaItems, model.Media{
				URL:      ref,
				Type:     model.MediaTypeFile,
				Name:     d.FileName,
				MIMEType: d.MIMEType,
				Size:     d.FileSize,
			})
		}

	case msg.Sticker != nil:
		msgType = model.MessageTypeSticker
		s := msg.Sticker
		if contentText == "" {
			contentText = s.Emoji
		}
		ext := "webp"
		mimeType := "image/webp"
		if s.IsAnimated {
			ext = "tgs"
			mimeType = "application/x-tgsticker"
		} else if s.IsVideo {
			ext = "webm"
			mimeType = "video/webm"
		}
		ref, regErr := regMedia(media.RegisterInput{
			SourceKey: "bot:" + s.FileUniqueID,
			Kind:      model.MediaTypeSticker,
			BotFileID: s.FileID,
			MIMEType:  mimeType,
			Ext:       ext,
			SizeBytes: s.FileSize,
			Width:     s.Width,
			Height:    s.Height,
		})
		if regErr != nil {
			return nil, regErr
		}
		if ref != "" {
			mediaItems = append(mediaItems, model.Media{
				URL:      ref,
				Type:     model.MediaTypeSticker,
				MIMEType: mimeType,
				Size:     s.FileSize,
				Width:    s.Width,
				Height:   s.Height,
			})
		}

	case msg.Venue != nil:
		msgType = model.MessageTypeLocation
		env.Location = &content.Location{
			Latitude:  msg.Venue.Location.Latitude,
			Longitude: msg.Venue.Location.Longitude,
			Name:      msg.Venue.Title,
			Address:   msg.Venue.Address,
		}
		if contentText == "" {
			contentText = strings.TrimSpace(msg.Venue.Title + " " + msg.Venue.Address)
		}

	case msg.Location != nil:
		msgType = model.MessageTypeLocation
		env.Location = &content.Location{
			Latitude:  msg.Location.Latitude,
			Longitude: msg.Location.Longitude,
		}
		if contentText == "" {
			contentText = fmt.Sprintf("%.6f, %.6f", msg.Location.Latitude, msg.Location.Longitude)
		}

	case msg.Contact != nil:
		msgType = model.MessageTypeContact
		name := strings.TrimSpace(msg.Contact.FirstName + " " + msg.Contact.LastName)
		contactID := ""
		if msg.Contact.UserID > 0 {
			contactID = strconv.FormatInt(msg.Contact.UserID, 10)
		}
		env.Contact = &content.Contact{
			ContactID: contactID,
			Name:      name,
		}
		if contentText == "" {
			contentText = strings.TrimSpace(name + " " + msg.Contact.PhoneNumber)
		}

	case msg.Poll != nil:
		// SPEC §4.3: Poll MUST map to standard type "other", NEVER "poll".
		msgType = model.MessageTypeOther
		p := msg.Poll
		pollOpts := make([]contract.MessagePollOption, 0, len(p.Options))
		for i, opt := range p.Options {
			pollOpts = append(pollOpts, contract.MessagePollOption{
				OptionID:   strconv.Itoa(i),
				Text:       opt.Text,
				VoterCount: opt.VoterCount,
			})
		}
		correctIDs := []string{}
		if p.CorrectOptionID != nil {
			correctIDs = append(correctIDs, strconv.Itoa(*p.CorrectOptionID))
		}
		env.Telegram.Poll = &contract.MessagePoll{
			PollID:           p.ID,
			Question:         p.Question,
			Closed:           p.IsClosed,
			PublicVoters:     !p.IsAnonymous,
			MultipleChoice:   p.AllowsMultipleAnswers,
			Quiz:             p.Type == "quiz",
			TotalVoters:      p.TotalVoterCount,
			CorrectOptionIDs: correctIDs,
			Solution:         p.Explanation,
			Options:          pollOpts,
		}
		if contentText == "" {
			contentText = fmt.Sprintf("[Poll] %s", p.Question)
		}

	case msg.Dice != nil:
		msgType = model.MessageTypeOther
		contentText = fmt.Sprintf("%s %d", msg.Dice.Emoji, msg.Dice.Value)

	case msg.Text != "":
		msgType = model.MessageTypeText
		if msg.LinkPreviewOptions != nil && msg.LinkPreviewOptions.URL != "" {
			env.Link = &content.Link{URL: msg.LinkPreviewOptions.URL}
		} else if linkURL := firstLinkURL(msg.Text, msg.Entities); linkURL != "" {
			env.Link = &content.Link{URL: linkURL}
		}

	default:
		msgType = model.MessageTypeOther
		if contentText == "" {
			contentText = "[Unsupported message]"
		}
	}

	// Forward metadata (preserves original message type, SPEC §4.3).
	if msg.ForwardOrigin != nil {
		env.Telegram.Forward = mapForwardOrigin(msg.ForwardOrigin)
		env.Forward = BuildStandardForward(env.Telegram.Forward)
	}

	// Inline keyboard buttons.
	if msg.ReplyMarkup != nil && len(msg.ReplyMarkup.InlineKeyboard) > 0 {
		env.Telegram.InlineKeyboard = mapInlineKeyboard(msg.ReplyMarkup.InlineKeyboard)
	}

	// Reply & Quote handling (SPEC §4.1 N1 & SPEC v2 §3.2 M6).
	var (
		replyToMsgID             int64
		replyToPeerID            string
		quoteText                string
		replyToIsQuote           bool
		replyToQuoteOffset       int
		replyToQuoteEntities     []contract.MessageEntity
		replyToQuoteEntitiesJSON = "[]"
		replyToSnapshotJSON      string
	)
	if msg.Quote != nil {
		quoteText = msg.Quote.Text
		replyToIsQuote = true
		replyToQuoteOffset = msg.Quote.Position
		if len(msg.Quote.Entities) > 0 {
			replyToQuoteEntities, _, _ = ConvertEntities(msg.Quote.Text, msg.Quote.Entities, selfUser)
			if raw, mErr := json.Marshal(replyToQuoteEntities); mErr == nil {
				replyToQuoteEntitiesJSON = string(raw)
			}
		}
	}

	switch {
	case msg.ExternalReply != nil:
		// M6: Cross-chat reply retains reply_to_msg_id & reply_to_peer_id in DB;
		// RecordToModelMessage* clears top-level model.Message.ReplyTo while exposing payload.telegram.reply.
		replyToMsgID = msg.ExternalReply.MessageID
		sourceTitle := ""
		if msg.ExternalReply.Chat != nil {
			if crossPeer, _, pErr := PeerFromBotChat(*msg.ExternalReply.Chat, false); pErr == nil {
				replyToPeerID = crossPeer.SessionID()
			} else {
				replyToPeerID = strconv.FormatInt(msg.ExternalReply.Chat.ID, 10)
			}
			sourceTitle = ChatTitle(*msg.ExternalReply.Chat)
		}
		snap := contract.ReplyRef{
			SessionID:     replyToPeerID,
			SourceTitle:   sourceTitle,
			Snippet:       quoteText,
			IsQuote:       replyToIsQuote,
			QuoteOffset:   replyToQuoteOffset,
			QuoteEntities: replyToQuoteEntities,
		}
		if msg.ExternalReply.MessageID > 0 {
			snap.MessageID = strconv.FormatInt(msg.ExternalReply.MessageID, 10)
		}
		q := &content.Quote{
			MessageID: snap.MessageID,
			Content:   quoteText,
		}
		if msg.ExternalReply.Origin != nil {
			fwd := mapForwardOrigin(msg.ExternalReply.Origin)
			q.SenderID = fwd.FromID
			q.SenderName = fwd.FromName
			q.Time = fwd.Date
			snap.SenderID = fwd.FromID
			snap.SenderName = fwd.FromName
			snap.SenderUsername = fwd.FromUsername
			if selfUser != nil && fwd.FromID == strconv.FormatInt(selfUser.ID, 10) {
				snap.ReplyToSelf = true
			}
		}
		if rawSnap, mErr := MarshalReplySnapshotJSON(snap); mErr == nil {
			replyToSnapshotJSON = rawSnap
		}
		env.Telegram.Reply = &snap
		env.Quote = q

	case msg.ReplyToMessage != nil:
		replied := msg.ReplyToMessage
		isCrossChat := replied.Chat.ID != 0 && replied.Chat.ID != msg.Chat.ID
		isForumTopicRoot := msg.IsTopicMessage && msg.MessageThreadID > 0 && replied.MessageID == msg.MessageThreadID

		if isCrossChat {
			// M6: Cross-chat reply keeps reply_to_msg_id & reply_to_peer_id in DB;
			// top-level model.Message.ReplyTo is cleared in RecordToModelMessage*.
			replyToMsgID = replied.MessageID
			if crossPeer, _, pErr := PeerFromBotChat(replied.Chat, false); pErr == nil {
				replyToPeerID = crossPeer.SessionID()
			} else {
				replyToPeerID = strconv.FormatInt(replied.Chat.ID, 10)
			}
			env.Quote = buildQuoteFromBotMessage(replied, quoteText)
			snap := buildReplyRefFromBotMessage(replied, replyToPeerID, selfUser, quoteText, replyToIsQuote, replyToQuoteOffset, replyToQuoteEntities)
			if rawSnap, mErr := MarshalReplySnapshotJSON(snap); mErr == nil {
				replyToSnapshotJSON = rawSnap
			}
			env.Telegram.Reply = &snap
		} else if isForumTopicRoot {
			// Forum topic anchor message is not a user reply (N1).
			replyToMsgID = 0
		} else {
			replyToMsgID = replied.MessageID
			env.Quote = buildQuoteFromBotMessage(replied, quoteText)
			snap := buildReplyRefFromBotMessage(replied, "", selfUser, quoteText, replyToIsQuote, replyToQuoteOffset, replyToQuoteEntities)
			if rawSnap, mErr := MarshalReplySnapshotJSON(snap); mErr == nil {
				replyToSnapshotJSON = rawSnap
			}
			env.Telegram.Reply = &snap
		}
	}

	mediaJSON, err := json.Marshal(mediaItems)
	if err != nil {
		return nil, err
	}
	mentionsJSON, err := json.Marshal(mentions)
	if err != nil {
		return nil, err
	}
	payloadJSON, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}

	msgRec := store.MessageRecord{
		SessionID:                sessionID,
		MsgID:                    msg.MessageID,
		IsChannelBox:             peer.IsChannelBox(),
		SubsessionID:             subsessionID,
		GroupedID:                msg.MediaGroupID,
		SenderID:                 senderID,
		SenderName:               senderName,
		IsSelf:                   isSelf,
		IsMentionSelf:            isMentionSelf,
		TimestampMS:              timestampMS,
		EditDateMS:               editDateMS,
		MsgType:                  msgType,
		Visible:                  true,
		IsDeleted:                false,
		Content:                  contentText,
		TextBytes:                len(contentText),
		ReplyToMsgID:             replyToMsgID,
		ReplyToPeerID:            replyToPeerID,
		QuoteText:                quoteText,
		ReplyToIsQuote:           replyToIsQuote,
		ReplyToQuoteOffset:       replyToQuoteOffset,
		ReplyToQuoteEntitiesJSON: replyToQuoteEntitiesJSON,
		ReplyToSnapshotJSON:      replyToSnapshotJSON,
		MediaJSON:                string(mediaJSON),
		MentionsJSON:             string(mentionsJSON),
		PayloadJSON:              string(payloadJSON),
	}

	preview := buildPreview(senderName, contentText, msgType)
	var convUsernames []string
	if msg.Chat.Username != "" {
		convUsernames = []string{msg.Chat.Username}
	}
	conv := store.ConversationRecord{
		SessionID:           sessionID,
		ChatType:            chatType,
		TGID:                peer.PlainID,
		PeerUserID:          peer.ContactID(),
		Title:               ChatTitle(msg.Chat),
		Username:            msg.Chat.Username,
		Usernames:           convUsernames,
		CanPost:             true,
		IsForum:             msg.Chat.IsForum,
		LastMsgID:           msg.MessageID,
		LastMsgTimeMS:       timestampMS,
		LastMsgPreview:      preview,
		HistoryExhausted:    true, // Bot conversations have zero holes (all locally observed history).
		OldestMessageTimeMS: timestampMS,
		UpdatedAt:           time.Now().UnixMilli(),
	}

	return &MappedMessage{
		Peer:         peer,
		ChatType:     chatType,
		Conversation: conv,
		Message:      msgRec,
		SenderUser:   senderUser,
		TopicEvent:   topicEv,
	}, nil
}

func pickLargestPhoto(photos []botapi.PhotoSize) botapi.PhotoSize {
	best := photos[0]
	for _, p := range photos[1:] {
		if p.FileSize > best.FileSize || (p.FileSize == best.FileSize && p.Width*p.Height > best.Width*best.Height) {
			best = p
		}
	}
	return best
}

func registerThumbnail(_ context.Context, reg func(media.RegisterInput) (string, error), thumb *botapi.PhotoSize) (string, error) {
	if thumb == nil || thumb.FileUniqueID == "" {
		return "", nil
	}
	return reg(media.RegisterInput{
		SourceKey: "bot:thumb:" + thumb.FileUniqueID,
		Kind:      model.MediaTypeImage,
		BotFileID: thumb.FileID,
		MIMEType:  "image/jpeg",
		Ext:       "jpg",
		SizeBytes: thumb.FileSize,
		Width:     thumb.Width,
		Height:    thumb.Height,
	})
}

func firstLinkURL(text string, entities []botapi.MessageEntity) string {
	for _, e := range entities {
		if e.Type == "text_link" {
			if norm, ok := NormalizeLinkURL(e.URL, false); ok {
				return norm
			}
		}
		if e.Type == "url" {
			u := SliceUTF16(text, e.Offset, e.Length)
			if norm, ok := NormalizeLinkURL(u, false); ok {
				return norm
			}
		}
	}
	return ""
}

func mapForwardOrigin(orig *botapi.MessageOrigin) *contract.MessageForward {
	if orig == nil {
		return nil
	}
	fwd := &contract.MessageForward{}
	if orig.Date > 0 {
		fwd.Date = time.Unix(orig.Date, 0).UTC().Format(time.RFC3339)
	}
	if orig.MessageID > 0 {
		fwd.MessageID = strconv.FormatInt(orig.MessageID, 10)
	}
	switch orig.Type {
	case "user":
		if orig.SenderUser != nil {
			fwd.FromID = strconv.FormatInt(orig.SenderUser.ID, 10)
			fwd.FromName = orig.SenderUser.DisplayName()
			fwd.FromUsername = orig.SenderUser.Username
		}
	case "hidden_user":
		fwd.FromName = orig.SenderUserName
	case "chat":
		if orig.SenderChat != nil {
			fwd.FromID = strconv.FormatInt(orig.SenderChat.ID, 10)
			fwd.FromName = ChatTitle(*orig.SenderChat)
			fwd.FromUsername = orig.SenderChat.Username
		}
	case "channel":
		if orig.Chat != nil {
			fwd.FromID = strconv.FormatInt(orig.Chat.ID, 10)
			fwd.FromName = ChatTitle(*orig.Chat)
			fwd.FromUsername = orig.Chat.Username
		}
	}
	return fwd
}

func mapInlineKeyboard(rows [][]botapi.InlineKeyboardButton) [][]contract.InlineKeyboardButton {
	out := make([][]contract.InlineKeyboardButton, 0, len(rows))
	for _, row := range rows {
		outRow := make([]contract.InlineKeyboardButton, 0, len(row))
		for _, btn := range row {
			cb := contract.InlineKeyboardButton{
				Text: btn.Text,
				Kind: "unsupported",
			}
			switch {
			case btn.URL != "":
				cb.Kind = "url"
				cb.URL = btn.URL
			case btn.CallbackData != "":
				cb.Kind = "callback"
				cb.CallbackData = btn.CallbackData
			case btn.CopyText != nil && btn.CopyText.Text != "":
				cb.Kind = "copy_text"
				cb.CopyText = btn.CopyText.Text
			case btn.WebApp != nil && btn.WebApp.URL != "":
				cb.Kind = "web_app"
				cb.URL = btn.WebApp.URL
			case btn.SwitchInlineQuery != nil || btn.SwitchInlineQueryCurrentChat != nil:
				cb.Kind = "switch_inline"
			}
			outRow = append(outRow, cb)
		}
		out = append(out, outRow)
	}
	return out
}

func buildReplyRefFromBotMessage(
	replied *botapi.Message,
	crossSessionID string,
	selfUser *botapi.User,
	explicitQuote string,
	isQuote bool,
	quoteOffset int,
	quoteEntities []contract.MessageEntity,
) contract.ReplyRef {
	ref := contract.ReplyRef{
		MessageID:     strconv.FormatInt(replied.MessageID, 10),
		SessionID:     crossSessionID,
		IsQuote:       isQuote,
		QuoteOffset:   quoteOffset,
		QuoteEntities: quoteEntities,
	}
	if crossSessionID != "" {
		ref.SourceTitle = ChatTitle(replied.Chat)
	}
	if replied.From != nil {
		ref.SenderID = strconv.FormatInt(replied.From.ID, 10)
		ref.SenderName = replied.From.DisplayName()
		ref.SenderUsername = replied.From.Username
		if selfUser != nil && replied.From.ID == selfUser.ID {
			ref.ReplyToSelf = true
		}
	} else if replied.SenderChat != nil {
		ref.SenderID = strconv.FormatInt(replied.SenderChat.ID, 10)
		ref.SenderName = ChatTitle(*replied.SenderChat)
		ref.SenderUsername = replied.SenderChat.Username
	}
	switch {
	case len(replied.Photo) > 0:
		ref.MediaType = model.MessageTypeImage
	case replied.Video != nil || replied.VideoNote != nil || replied.Animation != nil:
		ref.MediaType = model.MessageTypeVideo
		if replied.Video != nil {
			ref.FileName = strings.TrimSpace(replied.Video.FileName)
		}
	case replied.Voice != nil:
		ref.MediaType = model.MessageTypeVoice
	case replied.Document != nil || replied.Audio != nil:
		ref.MediaType = model.MessageTypeFile
		if replied.Document != nil {
			ref.FileName = strings.TrimSpace(replied.Document.FileName)
		} else if replied.Audio != nil {
			ref.FileName = strings.TrimSpace(replied.Audio.FileName)
		}
	case replied.Sticker != nil:
		ref.MediaType = model.MessageTypeSticker
	case replied.Location != nil || replied.Venue != nil:
		ref.MediaType = model.MessageTypeLocation
	case replied.Contact != nil:
		ref.MediaType = model.MessageTypeContact
	}
	if explicitQuote != "" {
		ref.Snippet = explicitQuote
	} else if replied.Text != "" {
		ref.Snippet = replied.Text
	} else if replied.Caption != "" {
		ref.Snippet = replied.Caption
	} else if ref.FileName != "" {
		ref.Snippet = ref.FileName
	}
	return ref
}

func buildQuoteFromBotMessage(replied *botapi.Message, explicitQuote string) *content.Quote {
	q := &content.Quote{
		MessageID: strconv.FormatInt(replied.MessageID, 10),
		Type:      model.MessageTypeText,
	}
	if replied.From != nil {
		q.SenderID = strconv.FormatInt(replied.From.ID, 10)
		q.SenderName = replied.From.DisplayName()
	} else if replied.SenderChat != nil {
		q.SenderID = strconv.FormatInt(replied.SenderChat.ID, 10)
		q.SenderName = ChatTitle(*replied.SenderChat)
	}
	if replied.Date > 0 {
		q.Time = time.Unix(replied.Date, 0).UTC().Format(time.RFC3339)
	}
	if explicitQuote != "" {
		q.Content = explicitQuote
	} else if replied.Text != "" {
		q.Content = replied.Text
	} else if replied.Caption != "" {
		q.Content = replied.Caption
	}
	return q
}

func buildPreview(senderName, contentText, msgType string) string {
	text := strings.TrimSpace(contentText)
	if text == "" {
		text = "[" + msgType + "]"
	}
	runes := []rune(text)
	if len(runes) > 120 {
		text = string(runes[:120]) + "…"
	}
	if senderName != "" {
		return senderName + ": " + text
	}
	return text
}
