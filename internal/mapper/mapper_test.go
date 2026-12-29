package mapper

import (
	"context"
	json "encoding/json/v2"
	"path/filepath"
	"testing"

	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestUTF16EntitiesAndMentions(t *testing.T) {
	t.Parallel()
	// "🚀" takes 2 UTF-16 code units, space=1 -> "Hello" starts at offset 3 len 5, "@ops_bot" starts at offset 9 len 8.
	text := "🚀 Hello @ops_bot!"
	self := &botapi.User{ID: 7123456, IsBot: true, Username: "ops_bot"}

	entities, mentions, isMentionSelf := ConvertEntities(text, []botapi.MessageEntity{
		{Type: "bold", Offset: 3, Length: 5},
		{Type: "mention", Offset: 9, Length: 8},
	}, self)

	if SliceUTF16(text, 3, 5) != "Hello" {
		t.Fatalf("SliceUTF16 bold = %q, want Hello", SliceUTF16(text, 3, 5))
	}
	if SliceUTF16(text, 9, 8) != "@ops_bot" {
		t.Fatalf("SliceUTF16 mention = %q, want @ops_bot", SliceUTF16(text, 9, 8))
	}
	if len(entities) != 2 || len(mentions) != 1 {
		t.Fatalf("entities=%d mentions=%d", len(entities), len(mentions))
	}
	if !isMentionSelf || !mentions[0].IsSelf || mentions[0].ContactID != "7123456" {
		t.Fatalf("mention self detection failed: isMentionSelf=%v mention=%+v", isMentionSelf, mentions[0])
	}
}

func TestConvertEntitiesTextMentionPreservesUserID(t *testing.T) {
	t.Parallel()
	text := "Hi Bob and Guest"
	self := &botapi.User{ID: 7123456, IsBot: true, Username: "ops_bot"}

	entities, mentions, isMentionSelf := ConvertEntities(text, []botapi.MessageEntity{
		{Type: "text_mention", Offset: 3, Length: 3, User: &botapi.User{ID: 20002, FirstName: "Bob"}},
		{Type: "text_mention", Offset: 11, Length: 5, User: nil},
	}, self)

	if isMentionSelf {
		t.Fatalf("unexpected isMentionSelf=true")
	}
	if len(entities) != 2 {
		t.Fatalf("len(entities) = %d, want 2", len(entities))
	}
	if entities[0].Type != "mention" || entities[0].UserID != "20002" {
		t.Fatalf("entities[0] = %+v, want Type=mention UserID=20002", entities[0])
	}
	if entities[1].Type != "mention" || entities[1].UserID != "" {
		t.Fatalf("entities[1] = %+v, want Type=mention empty UserID", entities[1])
	}
	if len(mentions) != 2 || mentions[0].ContactID != "20002" {
		t.Fatalf("mentions = %+v", mentions)
	}
}

func TestMapBotMessageTypesForumCrossChatAndBotExhausted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	mediaMgr, err := media.NewManager(media.Options{
		Store:    st,
		MediaDir: filepath.Join(dir, "media"),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	self := &botapi.User{ID: 7123456, IsBot: true, Username: "ops_bot"}
	ctx := context.Background()

	// 1. Poll MUST map to "other" (never "poll") and conversation sets history_exhausted=1 (N1).
	correct := 0
	pollMapped, err := MapBotMessage(ctx, &botapi.Message{
		MessageID: 10,
		Date:      1700000000,
		Chat:      botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Forum", IsForum: true},
		From:      &botapi.User{ID: 42, FirstName: "Alice"},
		Poll: &botapi.Poll{
			ID:              "p1",
			Question:        "Lunch?",
			Type:            "quiz",
			CorrectOptionID: &correct,
			Options:         []botapi.PollOption{{Text: "Ramen", VoterCount: 3}},
		},
	}, self, mediaMgr)
	if err != nil {
		t.Fatalf("MapBotMessage poll: %v", err)
	}
	if pollMapped.Message.MsgType != model.MessageTypeOther {
		t.Fatalf("poll msgType = %q, want %q", pollMapped.Message.MsgType, model.MessageTypeOther)
	}
	if !pollMapped.Conversation.HistoryExhausted {
		t.Fatalf("Bot conversation MUST have HistoryExhausted=true (N1)")
	}
	var env contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(pollMapped.Message.PayloadJSON), &env); err != nil {
		t.Fatalf("unmarshal poll payload: %v", err)
	}
	if env.Telegram == nil || env.Telegram.Poll == nil || env.Telegram.Poll.Question != "Lunch?" {
		t.Fatalf("missing poll in payload.telegram: %+v", env.Telegram)
	}

	// 2. Forum General topic (message_thread_id == 0 || 1) -> subsessionID == ""; numbered topic -> "topic:<id>".
	genMapped, err := MapBotMessage(ctx, &botapi.Message{
		MessageID:       11,
		MessageThreadID: 1,
		IsTopicMessage:  true,
		Date:            1700000001,
		Chat:            botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Forum", IsForum: true},
		Text:            "general msg",
	}, self, mediaMgr)
	if err != nil || genMapped.Message.SubsessionID != "" {
		t.Fatalf("General topic subsessionID = %q, err=%v; want empty", genMapped.Message.SubsessionID, err)
	}

	topicMapped, err := MapBotMessage(ctx, &botapi.Message{
		MessageID:       25,
		MessageThreadID: 20,
		IsTopicMessage:  true,
		Date:            1700000002,
		Chat:            botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Forum", IsForum: true},
		ReplyToMessage:  &botapi.Message{MessageID: 20, Chat: botapi.Chat{ID: -1001234567890, Type: "supergroup"}},
		Text:            "topic root message",
	}, self, mediaMgr)
	if err != nil {
		t.Fatalf("topicMapped: %v", err)
	}
	if topicMapped.Message.SubsessionID != "topic:20" {
		t.Fatalf("topic subsessionID = %q, want topic:20", topicMapped.Message.SubsessionID)
	}
	// Forum topic anchor reply MUST NOT populate ReplyTo (N1).
	if topicMapped.Message.ReplyToMsgID != 0 {
		t.Fatalf("forum topic root ReplyToMsgID = %d, want 0", topicMapped.Message.ReplyToMsgID)
	}

	// 3. Cross-chat reply MUST clear ReplyTo and preserve Quote snapshot only.
	crossMapped, err := MapBotMessage(ctx, &botapi.Message{
		MessageID: 30,
		Date:      1700000003,
		Chat:      botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Forum"},
		ExternalReply: &botapi.ExternalReplyInfo{
			Chat:      &botapi.Chat{ID: -1009999999999, Type: "channel", Title: "Other"},
			MessageID: 77,
			Origin: &botapi.MessageOrigin{
				Type: "user",
				Date: 1700000000,
				SenderUser: &botapi.User{
					ID:        99,
					FirstName: "Bob",
				},
			},
		},
		Quote: &botapi.TextQuote{Text: "quoted snippet"},
		Text:  "replying from another chat",
	}, self, mediaMgr)
	if err != nil {
		t.Fatalf("crossMapped: %v", err)
	}
	if crossMapped.Message.ReplyToMsgID != 77 || crossMapped.Message.ReplyToPeerID == "" {
		t.Fatalf("M6 cross-chat DB record = (replyTo=%d, peer=%q), want (77, non-empty)", crossMapped.Message.ReplyToMsgID, crossMapped.Message.ReplyToPeerID)
	}
	modelMsg := RecordToModelMessage(crossMapped.Message, "Forum")
	if modelMsg.ReplyTo != "" {
		t.Fatalf("M6 violation: cross-chat model.Message.ReplyTo = %q, want empty", modelMsg.ReplyTo)
	}
	var crossEnv contract.MessagePayloadEnvelope
	_ = json.Unmarshal(modelMsg.Payload, &crossEnv)
	if crossEnv.Quote == nil || crossEnv.Quote.Content != "quoted snippet" || crossEnv.Quote.SenderName != "Bob" {
		t.Fatalf("cross-chat quote missing: %+v", crossEnv.Quote)
	}
	if crossEnv.Telegram == nil || crossEnv.Telegram.Reply == nil || crossEnv.Telegram.Reply.SessionID != crossMapped.Message.ReplyToPeerID || crossEnv.Telegram.Reply.MessageID != "77" {
		t.Fatalf("M6 cross-chat payload.telegram.reply = %+v", crossEnv.Telegram)
	}

	// 4. Photo, VideoNote, Voice, Sticker, Location, Contact, InlineKeyboard.
	photoMapped, err := MapBotMessage(ctx, &botapi.Message{
		MessageID:       40,
		Date:            1700000004,
		Chat:            botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"},
		Photo:           []botapi.PhotoSize{{FileID: "small", FileUniqueID: "us", Width: 100, Height: 100, FileSize: 100}, {FileID: "large", FileUniqueID: "ul", Width: 800, Height: 600, FileSize: 5000}},
		Caption:         "look",
		HasMediaSpoiler: true,
		ReplyMarkup: &botapi.InlineKeyboardMarkup{
			InlineKeyboard: [][]botapi.InlineKeyboardButton{{
				{Text: "Open", URL: "https://example.com"},
				{Text: "Approve", CallbackData: "ok:1"},
			}},
		},
	}, self, mediaMgr)
	if err != nil {
		t.Fatalf("photoMapped: %v", err)
	}
	pm := RecordToModelMessage(photoMapped.Message, "Alice")
	if pm.Type != model.MessageTypeImage || len(pm.Media) != 1 || pm.Media[0].Width != 800 {
		t.Fatalf("photo model msg = %+v", pm)
	}
	var photoEnv contract.MessagePayloadEnvelope
	_ = json.Unmarshal(pm.Payload, &photoEnv)
	if !photoEnv.Telegram.HasMediaSpoiler || len(photoEnv.Telegram.InlineKeyboard) != 1 || len(photoEnv.Telegram.InlineKeyboard[0]) != 2 {
		t.Fatalf("photo payload.telegram = %+v", photoEnv.Telegram)
	}
}

func TestConversationToModelSessionHistorySyncAndBotCommands(t *testing.T) {
	t.Parallel()

	tsMS := int64(1735268400000) // 2024-12-27T03:00:00Z
	idleSess := ConversationToModelSession(store.ConversationRecord{
		SessionID:           "10001",
		ChatType:            contract.ChatTypePrivate,
		Title:               "Bob Lin",
		OldestMessageTimeMS: tsMS,
		HistoryExhausted:    false,
	})
	var idleEnv contract.SessionPayloadEnvelope
	if err := json.Unmarshal(idleSess.Payload, &idleEnv); err != nil {
		t.Fatalf("unmarshal idle session payload: %v", err)
	}
	if idleEnv.Telegram == nil || idleEnv.Telegram.HistorySync == nil {
		t.Fatalf("expected HistorySync in idle session payload, got %+v", idleEnv.Telegram)
	}
	if idleEnv.Telegram.HistorySync.State != contract.HistorySyncStateIdle {
		t.Fatalf("HistorySync.State = %q, want %q", idleEnv.Telegram.HistorySync.State, contract.HistorySyncStateIdle)
	}
	if idleEnv.Telegram.HistorySync.OldestMessageTime != "2024-12-27T03:00:00Z" {
		t.Fatalf("HistorySync.OldestMessageTime = %q, want 2024-12-27T03:00:00Z", idleEnv.Telegram.HistorySync.OldestMessageTime)
	}

	completeSess := ConversationToModelSessionWithBotCommands(store.ConversationRecord{
		SessionID:        "10003",
		ChatType:         contract.ChatTypeBot,
		Title:            "Helper",
		HistoryExhausted: true,
	}, []contract.BotCommand{
		{Command: "deploy", Description: "Deploy build"},
		{Command: "status", Description: "Show status"},
	})
	var completeEnv contract.SessionPayloadEnvelope
	if err := json.Unmarshal(completeSess.Payload, &completeEnv); err != nil {
		t.Fatalf("unmarshal complete session payload: %v", err)
	}
	if completeEnv.Telegram == nil || completeEnv.Telegram.HistorySync == nil {
		t.Fatalf("expected HistorySync in complete session payload, got %+v", completeEnv.Telegram)
	}
	if completeEnv.Telegram.HistorySync.State != contract.HistorySyncStateComplete {
		t.Fatalf("HistorySync.State = %q, want %q", completeEnv.Telegram.HistorySync.State, contract.HistorySyncStateComplete)
	}
	if completeEnv.Telegram.HistorySync.OldestMessageTime != "" {
		t.Fatalf("expected empty OldestMessageTime when OldestCoveredTimeMS=0, got %q", completeEnv.Telegram.HistorySync.OldestMessageTime)
	}
	if len(completeEnv.Telegram.BotCommands) != 2 || completeEnv.Telegram.BotCommands[0].Command != "deploy" {
		t.Fatalf("unexpected BotCommands: %+v", completeEnv.Telegram.BotCommands)
	}
}
