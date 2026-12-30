package mapper_test

import (
	"context"
	json "encoding/json/v2"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
)

func TestStandardForwardPayloadAlignmentMTProtoAndBot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ents := tg.Entities{
		Users: map[int64]*tg.User{
			10001: {ID: 10001, FirstName: "Sender"},
			20001: {ID: 20001, FirstName: "Bob", LastName: "Lin", Username: "bob_lin"},
			20002: {ID: 20002, Username: "alice_dev"},
		},
		Chats: map[int64]*tg.Chat{
			30001: {ID: 30001, Title: "Core Team"},
		},
		Channels: map[int64]*tg.Channel{
			40001: {ID: 40001, Title: "Target Group"},
			40002: {ID: 40002, Title: "Go Weekly", Username: "goweekly", Broadcast: true},
		},
	}

	assertForwardPayload := func(t *testing.T, msg model.Message, wantType, wantTitle, wantTGFromName, wantTGUsername string) {
		t.Helper()
		if msg.Type != wantType {
			t.Fatalf("Message.Type = %q, want %q", msg.Type, wantType)
		}
		var env contract.MessagePayloadEnvelope
		if err := json.Unmarshal(msg.Payload, &env); err != nil {
			t.Fatalf("unmarshal envelope: %v", err)
		}
		if env.Forward == nil || env.Forward.Title != wantTitle {
			t.Fatalf("payload.forward = %+v, want Title=%q", env.Forward, wantTitle)
		}
		if env.Telegram == nil || env.Telegram.Forward == nil {
			t.Fatalf("payload.telegram.forward missing: %+v", env.Telegram)
		}
		if wantTGFromName != "" && env.Telegram.Forward.FromName != wantTGFromName {
			t.Fatalf("payload.telegram.forward.fromName = %q, want %q", env.Telegram.Forward.FromName, wantTGFromName)
		}
		if wantTGUsername != "" && env.Telegram.Forward.FromUsername != wantTGUsername {
			t.Fatalf("payload.telegram.forward.fromUsername = %q, want %q", env.Telegram.Forward.FromUsername, wantTGUsername)
		}

		// Verify wire-level JSON carries standard top-level "forward":{"title":...} alongside "telegram":{"forward":...}.
		var raw map[string]any
		if err := json.Unmarshal(msg.Payload, &raw); err != nil {
			t.Fatalf("unmarshal raw payload: %v", err)
		}
		stdFwd, ok := raw["forward"].(map[string]any)
		if !ok || stdFwd["title"] != wantTitle {
			t.Fatalf("raw JSON forward = %#v, want title=%q", raw["forward"], wantTitle)
		}
		tgMap, ok := raw["telegram"].(map[string]any)
		if !ok || tgMap["forward"] == nil {
			t.Fatalf("raw JSON telegram.forward missing: %#v", raw["telegram"])
		}
	}

	t.Run("MTProto_Channel_Text", func(t *testing.T) {
		t.Parallel()
		m := &tg.Message{
			ID:      101,
			PeerID:  &tg.PeerChannel{ChannelID: 40001},
			FromID:  &tg.PeerUser{UserID: 10001},
			Date:    1700000101,
			Message: "forwarded release notes",
		}
		fwd := tg.MessageFwdHeader{Date: 1700000001, ChannelPost: 88}
		fwd.SetFromID(&tg.PeerChannel{ChannelID: 40002})
		m.SetFwdFrom(fwd)

		mapped, err := mapper.MapTGMessage(ctx, m, ents, 999, "self", nil)
		if err != nil {
			t.Fatalf("MapTGMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeText, "Go Weekly", "Go Weekly", "goweekly")
	})

	t.Run("MTProto_Channel_PhotoPreservesImageType", func(t *testing.T) {
		t.Parallel()
		m := &tg.Message{
			ID:      102,
			PeerID:  &tg.PeerChannel{ChannelID: 40001},
			FromID:  &tg.PeerUser{UserID: 10001},
			Date:    1700000102,
			Message: "diagram",
		}
		fwd := tg.MessageFwdHeader{Date: 1700000002, ChannelPost: 89}
		fwd.SetFromID(&tg.PeerChannel{ChannelID: 40002})
		m.SetFwdFrom(fwd)
		m.SetMedia(&tg.MessageMediaPhoto{
			Photo: &tg.Photo{ID: 555, Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "x", W: 800, H: 600, Size: 12345}}},
		})

		mapped, err := mapper.MapTGMessage(ctx, m, ents, 999, "self", nil)
		if err != nil {
			t.Fatalf("MapTGMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeImage, "Go Weekly", "Go Weekly", "goweekly")
	})

	t.Run("MTProto_User_DisplayName", func(t *testing.T) {
		t.Parallel()
		m := &tg.Message{
			ID:      103,
			PeerID:  &tg.PeerChannel{ChannelID: 40001},
			FromID:  &tg.PeerUser{UserID: 10001},
			Date:    1700000103,
			Message: "from bob",
		}
		fwd := tg.MessageFwdHeader{Date: 1700000003}
		fwd.SetFromID(&tg.PeerUser{UserID: 20001})
		m.SetFwdFrom(fwd)

		mapped, err := mapper.MapTGMessage(ctx, m, ents, 999, "self", nil)
		if err != nil {
			t.Fatalf("MapTGMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeText, "Bob Lin", "Bob Lin", "bob_lin")
	})

	t.Run("MTProto_User_UsernameOnly", func(t *testing.T) {
		t.Parallel()
		m := &tg.Message{
			ID:      104,
			PeerID:  &tg.PeerChannel{ChannelID: 40001},
			FromID:  &tg.PeerUser{UserID: 10001},
			Date:    1700000104,
			Message: "from alice",
		}
		fwd := tg.MessageFwdHeader{Date: 1700000004}
		fwd.SetFromID(&tg.PeerUser{UserID: 20002})
		m.SetFwdFrom(fwd)

		mapped, err := mapper.MapTGMessage(ctx, m, ents, 999, "self", nil)
		if err != nil {
			t.Fatalf("MapTGMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeText, "@alice_dev", "@alice_dev", "alice_dev")
	})

	t.Run("MTProto_HiddenSenderName", func(t *testing.T) {
		t.Parallel()
		m := &tg.Message{
			ID:      105,
			PeerID:  &tg.PeerChannel{ChannelID: 40001},
			FromID:  &tg.PeerUser{UserID: 10001},
			Date:    1700000105,
			Message: "from hidden",
		}
		fwd := tg.MessageFwdHeader{Date: 1700000005, FromName: "Hidden Sender"}
		m.SetFwdFrom(fwd)

		mapped, err := mapper.MapTGMessage(ctx, m, ents, 999, "self", nil)
		if err != nil {
			t.Fatalf("MapTGMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeText, "Hidden Sender", "Hidden Sender", "")
	})

	t.Run("MTProto_UnresolvedPeerFallbackID", func(t *testing.T) {
		t.Parallel()
		m := &tg.Message{
			ID:      106,
			PeerID:  &tg.PeerChannel{ChannelID: 40001},
			FromID:  &tg.PeerUser{UserID: 10001},
			Date:    1700000106,
			Message: "from unknown channel",
		}
		fwd := tg.MessageFwdHeader{Date: 1700000006}
		fwd.SetFromID(&tg.PeerChannel{ChannelID: 55555})
		m.SetFwdFrom(fwd)

		mapped, err := mapper.MapTGMessage(ctx, m, ents, 999, "self", nil)
		if err != nil {
			t.Fatalf("MapTGMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeText, "-1000000055555", "-1000000055555", "")
	})

	t.Run("Bot_Channel_Text", func(t *testing.T) {
		t.Parallel()
		mapped, err := mapper.MapBotMessage(ctx, &botapi.Message{
			MessageID: 201,
			Date:      1700000201,
			Chat:      botapi.Chat{ID: -1000000040001, Type: "supergroup", Title: "Target Group"},
			From:      &botapi.User{ID: 10001, FirstName: "Sender"},
			Text:      "forwarded release notes",
			ForwardOrigin: &botapi.MessageOrigin{
				Type:      "channel",
				Date:      1700000001,
				Chat:      &botapi.Chat{ID: -1000000040002, Type: "channel", Title: "Go Weekly", Username: "goweekly"},
				MessageID: 88,
			},
		}, &botapi.User{ID: 999, IsBot: true, Username: "bot"}, nil)
		if err != nil {
			t.Fatalf("MapBotMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeText, "Go Weekly", "Go Weekly", "goweekly")
	})

	t.Run("Bot_Channel_PhotoPreservesImageType", func(t *testing.T) {
		t.Parallel()
		mapped, err := mapper.MapBotMessage(ctx, &botapi.Message{
			MessageID: 202,
			Date:      1700000202,
			Chat:      botapi.Chat{ID: -1000000040001, Type: "supergroup", Title: "Target Group"},
			From:      &botapi.User{ID: 10001, FirstName: "Sender"},
			Photo:     []botapi.PhotoSize{{FileID: "f1", FileUniqueID: "u1", Width: 800, Height: 600, FileSize: 12345}},
			Caption:   "diagram",
			ForwardOrigin: &botapi.MessageOrigin{
				Type:      "channel",
				Date:      1700000002,
				Chat:      &botapi.Chat{ID: -1000000040002, Type: "channel", Title: "Go Weekly", Username: "goweekly"},
				MessageID: 89,
			},
		}, &botapi.User{ID: 999, IsBot: true, Username: "bot"}, nil)
		if err != nil {
			t.Fatalf("MapBotMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeImage, "Go Weekly", "Go Weekly", "goweekly")
	})

	t.Run("Bot_Chat", func(t *testing.T) {
		t.Parallel()
		mapped, err := mapper.MapBotMessage(ctx, &botapi.Message{
			MessageID: 203,
			Date:      1700000203,
			Chat:      botapi.Chat{ID: -1000000040001, Type: "supergroup", Title: "Target Group"},
			From:      &botapi.User{ID: 10001, FirstName: "Sender"},
			Text:      "from group",
			ForwardOrigin: &botapi.MessageOrigin{
				Type:       "chat",
				Date:       1700000003,
				SenderChat: &botapi.Chat{ID: -30001, Type: "group", Title: "Core Team"},
			},
		}, &botapi.User{ID: 999, IsBot: true, Username: "bot"}, nil)
		if err != nil {
			t.Fatalf("MapBotMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeText, "Core Team", "Core Team", "")
	})

	t.Run("Bot_User_DisplayName", func(t *testing.T) {
		t.Parallel()
		mapped, err := mapper.MapBotMessage(ctx, &botapi.Message{
			MessageID: 204,
			Date:      1700000204,
			Chat:      botapi.Chat{ID: -1000000040001, Type: "supergroup", Title: "Target Group"},
			From:      &botapi.User{ID: 10001, FirstName: "Sender"},
			Text:      "from bob",
			ForwardOrigin: &botapi.MessageOrigin{
				Type:       "user",
				Date:       1700000004,
				SenderUser: &botapi.User{ID: 20001, FirstName: "Bob", LastName: "Lin", Username: "bob_lin"},
			},
		}, &botapi.User{ID: 999, IsBot: true, Username: "bot"}, nil)
		if err != nil {
			t.Fatalf("MapBotMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeText, "Bob Lin", "Bob Lin", "bob_lin")
	})

	t.Run("Bot_User_UsernameOnly", func(t *testing.T) {
		t.Parallel()
		mapped, err := mapper.MapBotMessage(ctx, &botapi.Message{
			MessageID: 205,
			Date:      1700000205,
			Chat:      botapi.Chat{ID: -1000000040001, Type: "supergroup", Title: "Target Group"},
			From:      &botapi.User{ID: 10001, FirstName: "Sender"},
			Text:      "from alice",
			ForwardOrigin: &botapi.MessageOrigin{
				Type:       "user",
				Date:       1700000005,
				SenderUser: &botapi.User{ID: 20002, Username: "alice_dev"},
			},
		}, &botapi.User{ID: 999, IsBot: true, Username: "bot"}, nil)
		if err != nil {
			t.Fatalf("MapBotMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeText, "@alice_dev", "@alice_dev", "alice_dev")
	})

	t.Run("Bot_User_IDOnlyFallback", func(t *testing.T) {
		t.Parallel()
		mapped, err := mapper.MapBotMessage(ctx, &botapi.Message{
			MessageID: 206,
			Date:      1700000206,
			Chat:      botapi.Chat{ID: -1000000040001, Type: "supergroup", Title: "Target Group"},
			From:      &botapi.User{ID: 10001, FirstName: "Sender"},
			Text:      "from id only",
			ForwardOrigin: &botapi.MessageOrigin{
				Type:       "user",
				Date:       1700000006,
				SenderUser: &botapi.User{ID: 70007},
			},
		}, &botapi.User{ID: 999, IsBot: true, Username: "bot"}, nil)
		if err != nil {
			t.Fatalf("MapBotMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeText, "70007", "", "")
	})

	t.Run("Bot_HiddenUser", func(t *testing.T) {
		t.Parallel()
		mapped, err := mapper.MapBotMessage(ctx, &botapi.Message{
			MessageID: 207,
			Date:      1700000207,
			Chat:      botapi.Chat{ID: -1000000040001, Type: "supergroup", Title: "Target Group"},
			From:      &botapi.User{ID: 10001, FirstName: "Sender"},
			Text:      "from hidden",
			ForwardOrigin: &botapi.MessageOrigin{
				Type:           "hidden_user",
				Date:           1700000007,
				SenderUserName: "Hidden Sender",
			},
		}, &botapi.User{ID: 999, IsBot: true, Username: "bot"}, nil)
		if err != nil {
			t.Fatalf("MapBotMessage: %v", err)
		}
		mm := mapper.RecordToModelMessage(mapped.Message, "Target Group")
		assertForwardPayload(t, mm, model.MessageTypeText, "Hidden Sender", "Hidden Sender", "")
	})

	t.Run("NonForwardedOmitsStandardForward", func(t *testing.T) {
		t.Parallel()
		tgMapped, err := mapper.MapTGMessage(ctx, &tg.Message{
			ID:      301,
			PeerID:  &tg.PeerChannel{ChannelID: 40001},
			FromID:  &tg.PeerUser{UserID: 10001},
			Date:    1700000301,
			Message: "normal text",
		}, ents, 999, "self", nil)
		if err != nil {
			t.Fatalf("MapTGMessage: %v", err)
		}
		var tgRaw map[string]any
		_ = json.Unmarshal([]byte(tgMapped.Message.PayloadJSON), &tgRaw)
		if _, has := tgRaw["forward"]; has {
			t.Fatalf("non-forwarded MTProto message unexpectedly has forward: %#v", tgRaw["forward"])
		}

		botMapped, err := mapper.MapBotMessage(ctx, &botapi.Message{
			MessageID: 302,
			Date:      1700000302,
			Chat:      botapi.Chat{ID: -1000000040001, Type: "supergroup", Title: "Target Group"},
			From:      &botapi.User{ID: 10001, FirstName: "Sender"},
			Text:      "normal bot text",
			ExternalReply: &botapi.ExternalReplyInfo{
				Chat:      &botapi.Chat{ID: -1000000040002, Type: "channel", Title: "Go Weekly"},
				MessageID: 99,
				Origin: &botapi.MessageOrigin{
					Type:       "user",
					Date:       1700000001,
					SenderUser: &botapi.User{ID: 20001, FirstName: "Bob"},
				},
			},
		}, &botapi.User{ID: 999, IsBot: true, Username: "bot"}, nil)
		if err != nil {
			t.Fatalf("MapBotMessage: %v", err)
		}
		var botRaw map[string]any
		_ = json.Unmarshal([]byte(botMapped.Message.PayloadJSON), &botRaw)
		if _, has := botRaw["forward"]; has {
			t.Fatalf("ExternalReply (non-forward) Bot message unexpectedly has forward: %#v", botRaw["forward"])
		}
	})

	t.Run("BuildStandardForwardPriorityAndNilCases", func(t *testing.T) {
		t.Parallel()
		if got := mapper.BuildStandardForward(nil); got != nil {
			t.Fatalf("BuildStandardForward(nil) = %+v, want nil", got)
		}
		if got := mapper.BuildStandardForward(&contract.MessageForward{}); got != nil {
			t.Fatalf("BuildStandardForward(empty) = %+v, want nil", got)
		}
		if got := mapper.BuildStandardForward(&contract.MessageForward{
			FromID:       "-100123",
			FromName:     "-100123",
			FromUsername: "@news_chan",
		}); got == nil || got.Title != "@news_chan" {
			t.Fatalf("numeric FromName with username = %+v, want @news_chan", got)
		}
	})
}
