package mapper_test

import (
	"context"
	json "encoding/json/v2"
	"slices"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestExtractUsernamesAndMultiUsernameMapping(t *testing.T) {
	canonical, all := mapper.ExtractUsernames("PrimaryName", []tg.Username{
		{Username: "primaryname", Active: true},   // case-insensitive duplicate of primary
		{Username: "FragOne", Active: true},       // active Fragment username
		{Username: "DisabledName", Active: false}, // inactive MUST be skipped
		{Username: "fragone", Active: true},       // duplicate of FragOne
		{Username: "FragTwo", Active: true},
	})
	if canonical != "PrimaryName" {
		t.Fatalf("canonical = %q, want PrimaryName", canonical)
	}
	wantAll := []string{"PrimaryName", "FragOne", "FragTwo"}
	if !slices.Equal(all, wantAll) {
		t.Fatalf("all = %v, want %v", all, wantAll)
	}

	// Empty primary falls back to first active Fragment username!
	c2, a2 := mapper.ExtractUsernames("", []tg.Username{
		{Username: "InactiveFirst", Active: false},
		{Username: "FragmentOnly", Active: true},
		{Username: "SecondFrag", Active: true},
	})
	if c2 != "FragmentOnly" || !slices.Equal(a2, []string{"FragmentOnly", "SecondFrag"}) {
		t.Fatalf("fragment-only ExtractUsernames = (%q, %v)", c2, a2)
	}

	// MapTGUser + UserToModelContact + GroupToModelGroup + ConversationToModelSession expose usernames.
	uRec := mapper.MapTGUser(&tg.User{
		ID:             5001,
		FirstName:      "Fragment",
		LastName:       "User",
		Usernames:      []tg.Username{{Username: "FragAlpha", Active: true}, {Username: "FragBeta", Active: true}},
		Bot:            true,
		BotChatHistory: true,
		BotNochats:     true,
	})
	if uRec.Username != "FragAlpha" || !slices.Equal(uRec.Usernames, []string{"FragAlpha", "FragBeta"}) || !uRec.BotChatHistory || !uRec.BotNoChats {
		t.Fatalf("MapTGUser multi-username = %+v", uRec)
	}

	contact := mapper.UserToModelContact(uRec)
	var cPayload struct {
		Telegram struct {
			Username  string   `json:"username"`
			Usernames []string `json:"usernames"`
		} `json:"telegram"`
	}
	if err := json.Unmarshal(contact.Payload, &cPayload); err != nil {
		t.Fatalf("unmarshal contact payload: %v", err)
	}
	if cPayload.Telegram.Username != "FragAlpha" || !slices.Equal(cPayload.Telegram.Usernames, []string{"FragAlpha", "FragBeta"}) {
		t.Fatalf("contact.payload.telegram = %+v", cPayload.Telegram)
	}

	conv := store.ConversationRecord{
		SessionID:  "-1005001",
		ChatType:   contract.ChatTypeChannel,
		TGID:       5001,
		Title:      "Frag Channel",
		Username:   "FragChan",
		Usernames:  []string{"FragChan", "FragChanAlt"},
		Membership: contract.MembershipPreview,
	}
	sess := mapper.ConversationToModelSession(conv)
	var sEnv contract.SessionPayloadEnvelope
	if err := json.Unmarshal(sess.Payload, &sEnv); err != nil {
		t.Fatalf("unmarshal session payload: %v", err)
	}
	if sEnv.Telegram.Membership != contract.MembershipPreview || !slices.Equal(sEnv.Telegram.Usernames, []string{"FragChan", "FragChanAlt"}) {
		t.Fatalf("session.payload.telegram = %+v", sEnv.Telegram)
	}

	grp := mapper.GroupToModelGroup(conv, nil, nil)
	var gPayload struct {
		Telegram struct {
			Usernames []string `json:"usernames"`
		} `json:"telegram"`
	}
	if err := json.Unmarshal(grp.Payload, &gPayload); err != nil {
		t.Fatalf("unmarshal group payload: %v", err)
	}
	if !slices.Equal(gPayload.Telegram.Usernames, []string{"FragChan", "FragChanAlt"}) {
		t.Fatalf("group.payload.telegram.usernames = %v", gPayload.Telegram.Usernames)
	}
}

func TestCrossSessionReplyIsolationAndForwardUsernameUserAndBotM6(t *testing.T) {
	ctx := context.Background()

	// --- 1. User MTProto ---
	ents := tg.Entities{
		Users: map[int64]*tg.User{
			10001: {ID: 10001, FirstName: "Bob", Usernames: []tg.Username{{Username: "bob_frag", Active: true}}},
			10002: {ID: 10002, FirstName: "Carol", Username: "carol_fwd"},
		},
		Channels: map[int64]*tg.Channel{
			20001: {ID: 20001, Title: "Target Group"},
			20002: {ID: 20002, Title: "Source Channel", Username: "src_chan", Broadcast: true},
		},
	}
	msg := &tg.Message{
		ID:      88,
		PeerID:  &tg.PeerChannel{ChannelID: 20001},
		FromID:  &tg.PeerUser{UserID: 10001},
		Date:    1700000100,
		Message: "Cross reply with quote",
	}
	rh := &tg.MessageReplyHeader{
		ReplyToMsgID: 55,
		Quote:        true,
		QuoteText:    "selected phrase",
		QuoteOffset:  4,
		QuoteEntities: []tg.MessageEntityClass{
			&tg.MessageEntityBold{Offset: 0, Length: 8},
		},
	}
	rh.SetReplyToPeerID(&tg.PeerChannel{ChannelID: 20002})
	replyFrom := tg.MessageFwdHeader{
		Date: 1700000000,
	}
	replyFrom.SetFromID(&tg.PeerUser{UserID: 10002})
	rh.SetReplyFrom(replyFrom)
	msg.SetReplyTo(rh)
	fwd := tg.MessageFwdHeader{
		Date:        1700000050,
		ChannelPost: 777,
	}
	fwd.SetFromID(&tg.PeerChannel{ChannelID: 20002})
	msg.SetFwdFrom(fwd)

	mappedUser, err := mapper.MapTGMessage(ctx, msg, ents, 999, "self", nil)
	if err != nil {
		t.Fatalf("MapTGMessage: %v", err)
	}
	if mappedUser.Message.ReplyToMsgID != 55 || mappedUser.Message.ReplyToPeerID != "-1000000020002" || !mappedUser.Message.ReplyToIsQuote || mappedUser.Message.ReplyToQuoteOffset != 4 {
		t.Fatalf("User DB reply fields = %+v", mappedUser.Message)
	}
	modelUser := mapper.RecordToModelMessageWithAvatar(mappedUser.Message, "Target Group", "")
	if modelUser.ReplyTo != "" {
		t.Fatalf("M6 violation (User): model.Message.ReplyTo = %q, want empty", modelUser.ReplyTo)
	}
	var envUser contract.MessagePayloadEnvelope
	if err := json.Unmarshal(modelUser.Payload, &envUser); err != nil {
		t.Fatalf("unmarshal user payload: %v", err)
	}
	if envUser.Telegram.SenderUsername != "bob_frag" {
		t.Fatalf("User senderUsername = %q, want bob_frag", envUser.Telegram.SenderUsername)
	}
	if envUser.Telegram.Forward == nil || envUser.Telegram.Forward.FromUsername != "src_chan" || envUser.Telegram.Forward.MessageID != "777" {
		t.Fatalf("User forward = %+v", envUser.Telegram.Forward)
	}
	if envUser.Telegram.Reply == nil || envUser.Telegram.Reply.SessionID != "-1000000020002" || envUser.Telegram.Reply.MessageID != "55" ||
		envUser.Telegram.Reply.SourceTitle != "Source Channel" || !envUser.Telegram.Reply.IsQuote || envUser.Telegram.Reply.QuoteOffset != 4 ||
		envUser.Telegram.Reply.SenderUsername != "carol_fwd" {
		t.Fatalf("User cross-session ReplyRef = %+v", envUser.Telegram.Reply)
	}

	// --- 2. Bot API ---
	botMapped, err := mapper.MapBotMessage(ctx, &botapi.Message{
		MessageID: 99,
		Date:      1700000200,
		Chat:      botapi.Chat{ID: -1000000020001, Type: "supergroup", Title: "Target Group"},
		From:      &botapi.User{ID: 10001, FirstName: "Bob", Username: "bob_bot"},
		Text:      "Bot cross reply",
		ForwardOrigin: &botapi.MessageOrigin{
			Type:      "channel",
			Date:      1700000050,
			Chat:      &botapi.Chat{ID: -1000000020002, Type: "channel", Title: "Source Channel", Username: "src_chan"},
			MessageID: 777,
		},
		ExternalReply: &botapi.ExternalReplyInfo{
			Chat:      &botapi.Chat{ID: -1000000020002, Type: "channel", Title: "Source Channel"},
			MessageID: 55,
			Origin: &botapi.MessageOrigin{
				Type:       "user",
				Date:       1700000000,
				SenderUser: &botapi.User{ID: 10002, FirstName: "Carol", Username: "carol_fwd"},
			},
		},
		Quote: &botapi.TextQuote{
			Text:     "bot quote",
			Position: 7,
			Entities: []botapi.MessageEntity{{Type: "italic", Offset: 0, Length: 3}},
		},
	}, &botapi.User{ID: 999, IsBot: true, Username: "mybot"}, nil)
	if err != nil {
		t.Fatalf("MapBotMessage: %v", err)
	}
	if botMapped.Message.ReplyToMsgID != 55 || botMapped.Message.ReplyToPeerID != "-1000000020002" || !botMapped.Message.ReplyToIsQuote || botMapped.Message.ReplyToQuoteOffset != 7 {
		t.Fatalf("Bot DB reply fields = %+v", botMapped.Message)
	}
	modelBot := mapper.RecordToModelMessage(botMapped.Message, "Target Group")
	if modelBot.ReplyTo != "" {
		t.Fatalf("M6 violation (Bot): model.Message.ReplyTo = %q, want empty", modelBot.ReplyTo)
	}
	var envBot contract.MessagePayloadEnvelope
	if err := json.Unmarshal(modelBot.Payload, &envBot); err != nil {
		t.Fatalf("unmarshal bot payload: %v", err)
	}
	if envBot.Telegram.SenderUsername != "bob_bot" {
		t.Fatalf("Bot senderUsername = %q, want bob_bot", envBot.Telegram.SenderUsername)
	}
	if envBot.Telegram.Forward == nil || envBot.Telegram.Forward.FromUsername != "src_chan" || envBot.Telegram.Forward.MessageID != "777" {
		t.Fatalf("Bot forward = %+v", envBot.Telegram.Forward)
	}
	if envBot.Telegram.Reply == nil || envBot.Telegram.Reply.SessionID != "-1000000020002" || envBot.Telegram.Reply.MessageID != "55" ||
		envBot.Telegram.Reply.SourceTitle != "Source Channel" || !envBot.Telegram.Reply.IsQuote || envBot.Telegram.Reply.QuoteOffset != 7 ||
		envBot.Telegram.Reply.SenderUsername != "carol_fwd" {
		t.Fatalf("Bot cross-session ReplyRef = %+v", envBot.Telegram.Reply)
	}
}
