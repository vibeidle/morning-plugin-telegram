package mapper_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image/jpeg"
	"strings"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

type recordingRegistrar struct {
	inputs []media.RegisterInput
}

func (r *recordingRegistrar) Register(_ context.Context, in media.RegisterInput) (string, store.MediaAssetRecord, error) {
	r.inputs = append(r.inputs, in)
	ext := in.Ext
	if ext == "" {
		switch in.MIMEType {
		case "video/mp4":
			ext = "mp4"
		case "video/webm":
			ext = "webm"
		case "application/x-tgsticker":
			ext = "tgs"
		case "image/webp":
			ext = "webp"
		case "image/jpeg":
			ext = "jpg"
		default:
			ext = "bin"
		}
	}
	fid := "file_" + in.SourceKey
	return "media://" + fid + "." + ext, store.MediaAssetRecord{FileID: fid, Ext: ext}, nil
}

func TestMapTGMediaDocumentThumbsVideoGIFWebmTGS(t *testing.T) {
	ctx := context.Background()
	ents := tg.Entities{
		Users: map[int64]*tg.User{10001: {ID: 10001, FirstName: "Alice"}},
	}

	// 1. Video with remote PhotoSize thumbnail.
	reg := &recordingRegistrar{}
	videoMsg := &tg.Message{
		ID:      101,
		PeerID:  &tg.PeerUser{UserID: 10001},
		Date:    1700000100,
		Message: "watch this",
	}
	videoMsg.SetMedia(&tg.MessageMediaDocument{
		Document: &tg.Document{
			ID:            5001,
			AccessHash:    99001,
			FileReference: []byte{9, 8},
			DCID:          5,
			MimeType:      "video/mp4",
			Size:          102400,
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 12.5, W: 1280, H: 720},
				&tg.DocumentAttributeFilename{FileName: "clip.mp4"},
			},
			Thumbs: []tg.PhotoSizeClass{
				&tg.PhotoStrippedSize{Type: "i", Bytes: []byte{0x01, 20, 40, 0x00}},
				&tg.PhotoSize{Type: "m", W: 320, H: 180, Size: 8500},
			},
		},
	})
	mapped, err := mapper.MapTGMessage(ctx, videoMsg, ents, 999, "me", reg)
	if err != nil {
		t.Fatalf("MapTGMessage(video): %v", err)
	}
	var items []model.Media
	if err := json.Unmarshal([]byte(mapped.Message.MediaJSON), &items); err != nil || len(items) != 1 {
		t.Fatalf("video media json = %s, err = %v", mapped.Message.MediaJSON, err)
	}
	if items[0].Type != "video" || items[0].MIMEType != "video/mp4" || items[0].Width != 1280 || items[0].Height != 720 || items[0].DurationMilliseconds != 12500 {
		t.Fatalf("unexpected video media item: %+v", items[0])
	}
	if items[0].Thumbnail == "" {
		t.Fatalf("expected non-empty Thumbnail for video, got empty")
	}
	var foundThumb bool
	for _, in := range reg.inputs {
		if in.ThumbSize == "m" && in.TGFileID == 5001 && in.TGAccessHash == 99001 && in.Kind == "thumb" {
			foundThumb = true
		}
	}
	if !foundThumb {
		t.Fatalf("expected remote thumb registration with ThumbSize=m, got inputs=%+v", reg.inputs)
	}

	// 2. GIF (isAnimation=true) with PhotoSizeProgressive thumb.
	reg = &recordingRegistrar{}
	gifMsg := &tg.Message{
		ID:     102,
		PeerID: &tg.PeerUser{UserID: 10001},
		Date:   1700000101,
	}
	gifMsg.SetMedia(&tg.MessageMediaDocument{
		Document: &tg.Document{
			ID:         5002,
			AccessHash: 99002,
			DCID:       5,
			MimeType:   "video/mp4",
			Size:       50000,
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAnimated{},
				&tg.DocumentAttributeVideo{Duration: 3.0, W: 480, H: 270},
			},
			Thumbs: []tg.PhotoSizeClass{
				&tg.PhotoSizeProgressive{Type: "m", W: 320, H: 180, Sizes: []int{1200, 4800}},
			},
		},
	})
	mapped, err = mapper.MapTGMessage(ctx, gifMsg, ents, 999, "me", reg)
	if err != nil {
		t.Fatalf("MapTGMessage(gif): %v", err)
	}
	var env contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(mapped.Message.PayloadJSON), &env)
	_ = json.Unmarshal([]byte(mapped.Message.MediaJSON), &items)
	if env.Telegram == nil || !env.Telegram.IsAnimation {
		t.Fatalf("expected IsAnimation=true for GIF, got %+v", env.Telegram)
	}
	if len(items) != 1 || items[0].Thumbnail == "" || items[0].MIMEType != "video/mp4" {
		t.Fatalf("unexpected GIF media item: %+v", items)
	}

	// 3. .webm video sticker with Sticker attribute BEFORE Video attribute (order invariance!).
	reg = &recordingRegistrar{}
	webmMsg := &tg.Message{
		ID:     103,
		PeerID: &tg.PeerUser{UserID: 10001},
		Date:   1700000102,
	}
	webmMsg.SetMedia(&tg.MessageMediaDocument{
		Document: &tg.Document{
			ID:         5003,
			AccessHash: 99003,
			DCID:       5,
			MimeType:   "video/webm",
			Size:       45000,
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeSticker{Alt: "🌟"},
				&tg.DocumentAttributeVideo{Duration: 2.5, W: 512, H: 512},
			},
			Thumbs: []tg.PhotoSizeClass{
				&tg.PhotoSize{Type: "m", W: 128, H: 128, Size: 3200},
			},
		},
	})
	mapped, err = mapper.MapTGMessage(ctx, webmMsg, ents, 999, "me", reg)
	if err != nil {
		t.Fatalf("MapTGMessage(webm sticker): %v", err)
	}
	_ = json.Unmarshal([]byte(mapped.Message.MediaJSON), &items)
	if mapped.Message.MsgType != model.MessageTypeSticker || len(items) != 1 {
		t.Fatalf("expected sticker msgType, got %q items=%+v", mapped.Message.MsgType, items)
	}
	if items[0].Type != "sticker" || items[0].MIMEType != "video/webm" || items[0].Width != 512 || items[0].Height != 512 || items[0].DurationMilliseconds != 2500 || items[0].Thumbnail == "" {
		t.Fatalf("unexpected webm sticker item: %+v", items[0])
	}

	// 4. .tgs Lottie sticker with PhotoCachedSize (inline WebP bytes).
	reg = &recordingRegistrar{}
	fakeWebP := []byte("RIFF\x18\x00\x00\x00WEBPVP8 \x0c\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00")
	tgsMsg := &tg.Message{
		ID:     104,
		PeerID: &tg.PeerUser{UserID: 10001},
		Date:   1700000103,
	}
	tgsMsg.SetMedia(&tg.MessageMediaDocument{
		Document: &tg.Document{
			ID:         5004,
			AccessHash: 99004,
			DCID:       5,
			MimeType:   "application/x-tgsticker",
			Size:       18000,
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeSticker{Alt: "🎉"},
				&tg.DocumentAttributeImageSize{W: 512, H: 512},
			},
			Thumbs: []tg.PhotoSizeClass{
				&tg.PhotoCachedSize{Type: "s", W: 128, H: 128, Bytes: fakeWebP},
			},
		},
	})
	mapped, err = mapper.MapTGMessage(ctx, tgsMsg, ents, 999, "me", reg)
	if err != nil {
		t.Fatalf("MapTGMessage(tgs sticker): %v", err)
	}
	_ = json.Unmarshal([]byte(mapped.Message.MediaJSON), &items)
	if mapped.Message.MsgType != model.MessageTypeSticker || len(items) != 1 || items[0].MIMEType != "application/x-tgsticker" || items[0].Thumbnail == "" {
		t.Fatalf("unexpected tgs sticker item: msgType=%q items=%+v", mapped.Message.MsgType, items)
	}
	var foundCached bool
	for _, in := range reg.inputs {
		if in.Kind == "thumb" && bytes.Equal(in.InlineBytes, fakeWebP) && in.MIMEType == "image/webp" {
			foundCached = true
		}
	}
	if !foundCached {
		t.Fatalf("expected PhotoCachedSize inline webp thumb registration, got inputs=%+v", reg.inputs)
	}

	// 5. Video with ONLY PhotoStrippedSize expands to a decodable JPEG.
	reg = &recordingRegistrar{}
	strippedSample := []byte{
		0x01, 0x08, 0x08,
		0xfc, 0xa2, 0x8a, 0x28, 0x00, 0xa2, 0x8a, 0x28, 0x00, 0xa2, 0x8a, 0x28, 0x00,
	}
	strippedMsg := &tg.Message{
		ID:     105,
		PeerID: &tg.PeerUser{UserID: 10001},
		Date:   1700000104,
	}
	strippedMsg.SetMedia(&tg.MessageMediaDocument{
		Document: &tg.Document{
			ID:       5005,
			MimeType: "video/mp4",
			Size:     9999,
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 1, W: 320, H: 320},
			},
			Thumbs: []tg.PhotoSizeClass{
				&tg.PhotoStrippedSize{Type: "i", Bytes: strippedSample},
			},
		},
	})
	mapped, err = mapper.MapTGMessage(ctx, strippedMsg, ents, 999, "me", reg)
	if err != nil {
		t.Fatalf("MapTGMessage(stripped): %v", err)
	}
	var expandedBytes []byte
	for _, in := range reg.inputs {
		if in.Kind == "thumb" && len(in.InlineBytes) > 0 {
			expandedBytes = in.InlineBytes
		}
	}
	if len(expandedBytes) == 0 {
		t.Fatalf("expected expanded inline JPEG bytes from PhotoStrippedSize")
	}
	if _, decErr := jpeg.Decode(bytes.NewReader(expandedBytes)); decErr != nil {
		t.Fatalf("expanded PhotoStrippedSize is not valid JPEG: %v", decErr)
	}
}

func TestSessionAndTopicPayloadOnlineCountAndReadInboxMaxID(t *testing.T) {
	sess := mapper.ConversationToModelSessionWithBotCommands(store.ConversationRecord{
		SessionID:       "-1009900001001",
		ChatType:        contract.ChatTypeSupergroup,
		TGID:            9900001001,
		Title:           "Synthetic Broadcast Chat",
		MemberCount:     2450,
		OnlineCount:     128,
		ReadInboxMaxID:  12050,
		ReadOutboxMaxID: 12060,
		CanPost:         true,
	}, nil)

	var env contract.SessionPayloadEnvelope
	if err := json.Unmarshal([]byte(sess.Payload), &env); err != nil {
		t.Fatalf("unmarshal session payload: %v", err)
	}
	if env.Telegram == nil {
		t.Fatalf("nil telegram session payload")
	}
	if env.Telegram.OnlineCount != 128 || env.Telegram.ReadInboxMaxID != 12050 || env.Telegram.ReadOutboxMaxID != 12060 {
		t.Fatalf("unexpected session payload: onlineCount=%d readInbox=%d readOutbox=%d",
			env.Telegram.OnlineCount, env.Telegram.ReadInboxMaxID, env.Telegram.ReadOutboxMaxID)
	}

	sub := mapper.TopicToModelSubsession(store.TopicRecord{
		SessionID:      "-1009900001001",
		SubsessionID:   "topic:42",
		AnchorMsgID:    42,
		Title:          "Releases",
		UnreadCount:    5,
		ReadInboxMaxID: 12011,
	})
	var subEnv struct {
		Telegram struct {
			ReadInboxMaxID int64 `json:"readInboxMaxID"`
			UnreadCount    int   `json:"unreadCount"`
		} `json:"telegram"`
	}
	if err := json.Unmarshal([]byte(sub.Payload), &subEnv); err != nil {
		t.Fatalf("unmarshal subsession payload: %v", err)
	}
	if subEnv.Telegram.ReadInboxMaxID != 12011 || subEnv.Telegram.UnreadCount != 5 {
		t.Fatalf("unexpected topic payload: %+v", subEnv.Telegram)
	}
}

func TestReplySnapshotMediaOnlySnippetEmpty(t *testing.T) {
	ctx := context.Background()
	ents := tg.Entities{
		Users: map[int64]*tg.User{10001: {ID: 10001, FirstName: "Alice"}},
	}
	rh := &tg.MessageReplyHeader{
		ReplyToMsgID: 88,
	}
	rh.SetReplyToPeerID(&tg.PeerChannel{ChannelID: 777777})
	rh.SetReplyMedia(&tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 1}})

	msg := &tg.Message{
		ID:      120,
		PeerID:  &tg.PeerUser{UserID: 10001},
		Date:    1700000200,
		Message: "nice photo",
	}
	msg.SetReplyTo(rh)

	mapped, err := mapper.MapTGMessage(ctx, msg, ents, 999, "me", nil)
	if err != nil {
		t.Fatalf("MapTGMessage: %v", err)
	}
	var env contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(mapped.Message.PayloadJSON), &env); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if env.Telegram == nil || env.Telegram.Reply == nil {
		t.Fatalf("expected Reply in payload")
	}
	if env.Telegram.Reply.MediaType != model.MessageTypeImage {
		t.Fatalf("Reply.MediaType = %q, want image", env.Telegram.Reply.MediaType)
	}
	if env.Telegram.Reply.Snippet != "" {
		t.Fatalf("Reply.Snippet for media-only reply = %q, want empty string", env.Telegram.Reply.Snippet)
	}
}

func TestBotReplyMediaOnlySnippetEmptyAndPreservesCaptionAndQuote(t *testing.T) {
	ctx := context.Background()
	selfBot := &botapi.User{ID: 555, IsBot: true, FirstName: "MyBot", Username: "mybot"}
	chat := botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Group"}
	sender := &botapi.User{ID: 1001, FirstName: "Alice"}

	// 1. Reply to media-only photo (empty caption) MUST have mediaType="image" and snippet="".
	mediaOnlyMsg := botapi.Message{
		MessageID: 11,
		Date:      1700000100,
		Chat:      chat,
		From:      sender,
		Text:      "nice pic",
		ReplyToMessage: &botapi.Message{
			MessageID: 10,
			Date:      1700000090,
			Chat:      chat,
			From:      sender,
			Photo:     []botapi.PhotoSize{{FileID: "p1", Width: 640, Height: 480}},
		},
	}
	mapped, err := mapper.MapBotMessage(ctx, &mediaOnlyMsg, selfBot, nil)
	if err != nil {
		t.Fatalf("MapBotMessage(media-only reply): %v", err)
	}
	var snap contract.ReplyRef
	if err := json.Unmarshal([]byte(mapped.Message.ReplyToSnapshotJSON), &snap); err != nil {
		t.Fatalf("unmarshal ReplyToSnapshotJSON: %v", err)
	}
	if snap.MediaType != model.MessageTypeImage || snap.Snippet != "" {
		t.Fatalf("Bot media-only reply snapshot = %+v, want MediaType=image Snippet=\"\"", snap)
	}

	// 2. Reply to captioned photo preserves caption.
	captionedMsg := mediaOnlyMsg
	captionedMsg.MessageID = 12
	repliedCap := *mediaOnlyMsg.ReplyToMessage
	repliedCap.Caption = "Sunset photo"
	captionedMsg.ReplyToMessage = &repliedCap
	mappedCap, err := mapper.MapBotMessage(ctx, &captionedMsg, selfBot, nil)
	if err != nil {
		t.Fatalf("MapBotMessage(captioned reply): %v", err)
	}
	var snapCap contract.ReplyRef
	_ = json.Unmarshal([]byte(mappedCap.Message.ReplyToSnapshotJSON), &snapCap)
	if snapCap.MediaType != model.MessageTypeImage || snapCap.Snippet != "Sunset photo" {
		t.Fatalf("Bot captioned reply snapshot = %+v, want Snippet=\"Sunset photo\"", snapCap)
	}

	// 3. Explicit quote preserves quoted text even if literally "[image]".
	quotedMsg := mediaOnlyMsg
	quotedMsg.MessageID = 13
	quotedMsg.Quote = &botapi.TextQuote{Text: "[image]", Position: 0}
	mappedQuote, err := mapper.MapBotMessage(ctx, &quotedMsg, selfBot, nil)
	if err != nil {
		t.Fatalf("MapBotMessage(explicit quote): %v", err)
	}
	var snapQuote contract.ReplyRef
	_ = json.Unmarshal([]byte(mappedQuote.Message.ReplyToSnapshotJSON), &snapQuote)
	if !snapQuote.IsQuote || snapQuote.Snippet != "[image]" {
		t.Fatalf("Bot explicit quote snapshot = %+v, want IsQuote=true Snippet=\"[image]\"", snapQuote)
	}

	// 4. Reply to photo whose real literal caption is "[image]" (IsQuote=false) MUST write _v:2
	// in ReplyToSnapshotJSON, preserve "[image]" on UnmarshalReplySnapshotJSON & RecordToModelMessage,
	// and never leak "_v" into external Payload JSON, while legacy (no _v) snapshots still sanitize to "".
	literalMsg := mediaOnlyMsg
	literalMsg.MessageID = 14
	repliedLiteral := *mediaOnlyMsg.ReplyToMessage
	repliedLiteral.Caption = "[image]"
	literalMsg.ReplyToMessage = &repliedLiteral
	mappedLiteral, err := mapper.MapBotMessage(ctx, &literalMsg, selfBot, nil)
	if err != nil {
		t.Fatalf("MapBotMessage(literal [image] caption): %v", err)
	}
	if !strings.Contains(mappedLiteral.Message.ReplyToSnapshotJSON, `"_v":2`) {
		t.Fatalf("expected internal _v:2 marker in ReplyToSnapshotJSON: %s", mappedLiteral.Message.ReplyToSnapshotJSON)
	}
	decodedV2, ok := mapper.UnmarshalReplySnapshotJSON(mappedLiteral.Message.ReplyToSnapshotJSON)
	if !ok || decodedV2.MediaType != model.MessageTypeImage || decodedV2.Snippet != "[image]" || decodedV2.IsQuote {
		t.Fatalf("UnmarshalReplySnapshotJSON(v2 literal [image]) = (%+v, %v), want Snippet=\"[image]\" IsQuote=false", decodedV2, ok)
	}
	modelLiteral := mapper.RecordToModelMessage(mappedLiteral.Message, "Group")
	if strings.Contains(string(modelLiteral.Payload), `"_v"`) {
		t.Fatalf("internal _v leaked into external model.Message.Payload: %s", string(modelLiteral.Payload))
	}
	var envLiteral contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(modelLiteral.Payload), &envLiteral); err != nil {
		t.Fatalf("unmarshal modelLiteral payload: %v", err)
	}
	if envLiteral.Telegram == nil || envLiteral.Telegram.Reply == nil || envLiteral.Telegram.Reply.Snippet != "[image]" {
		t.Fatalf("v2 literal [image] caption stripped in RecordToModelMessage: %+v", envLiteral.Telegram)
	}
	if envLiteral.Quote == nil || envLiteral.Quote.Content != "[image]" {
		t.Fatalf("v2 literal [image] quote.content stripped in RecordToModelMessage: %+v", envLiteral.Quote)
	}
	decodedLegacy, ok := mapper.UnmarshalReplySnapshotJSON(`{"messageID":"10","mediaType":"image","snippet":"[image]"}`)
	if !ok || decodedLegacy.Snippet != "" {
		t.Fatalf("UnmarshalReplySnapshotJSON(legacy [image]) = (%+v, %v), want Snippet=\"\"", decodedLegacy, ok)
	}
}

func TestReplyMediaDocumentPriorityMatchesMainMessage(t *testing.T) {
	ctx := context.Background()
	ents := tg.Entities{
		Users: map[int64]*tg.User{10001: {ID: 10001, FirstName: "Alice"}},
	}

	cases := []struct {
		name  string
		attrs []tg.DocumentAttributeClass
	}{
		{
			name: "video_before_sticker",
			attrs: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 2.0, W: 512, H: 512},
				&tg.DocumentAttributeSticker{Alt: "🔥"},
			},
		},
		{
			name: "sticker_before_video",
			attrs: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeSticker{Alt: "🔥"},
				&tg.DocumentAttributeVideo{Duration: 2.0, W: 512, H: 512},
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rh := &tg.MessageReplyHeader{ReplyToMsgID: 88 + i}
			rh.SetReplyToPeerID(&tg.PeerChannel{ChannelID: 777777})
			rh.SetReplyMedia(&tg.MessageMediaDocument{
				Document: &tg.Document{
					ID:         6000 + int64(i),
					MimeType:   "video/webm",
					Attributes: tc.attrs,
				},
			})
			msg := &tg.Message{
				ID:      130 + i,
				PeerID:  &tg.PeerUser{UserID: 10001},
				Date:    1700000300,
				Message: "haha",
			}
			msg.SetReplyTo(rh)
			mapped, err := mapper.MapTGMessage(ctx, msg, ents, 999, "me", nil)
			if err != nil {
				t.Fatalf("MapTGMessage: %v", err)
			}
			var env contract.MessagePayloadEnvelope
			if err := json.Unmarshal([]byte(mapped.Message.PayloadJSON), &env); err != nil {
				t.Fatalf("unmarshal payload: %v", err)
			}
			if env.Telegram == nil || env.Telegram.Reply == nil {
				t.Fatalf("missing Reply")
			}
			if env.Telegram.Reply.MediaType != model.MessageTypeSticker {
				t.Fatalf("%s: Reply.MediaType = %q, want sticker", tc.name, env.Telegram.Reply.MediaType)
			}
		})
	}
}
