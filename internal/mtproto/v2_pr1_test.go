package mtproto

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/rs/zerolog"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

type v2MockInvoker struct {
	fn func(ctx context.Context, input bin.Encoder, output bin.Decoder) error
}

func (m v2MockInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return m.fn(ctx, input, output)
}

func TestEngineSendTextUpdateShortSentMessagePreservesQuoteM6(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "short-quote.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind: "user", TGID: 10001, AccessHash: 123456, MinOnly: false,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}

	var gotReq *tg.MessagesSendMessageRequest
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.MessagesSendMessageRequest)
		if !ok {
			t.Fatalf("unexpected RPC %T", input)
		}
		gotReq = req
		box := output.(*tg.UpdatesBox)
		box.Updates = &tg.UpdateShortSentMessage{
			Out:  true,
			ID:   901,
			Date: 1700000500,
		}
		return nil
	}}, st, &UserProfile{ID: 42, FirstName: "Alice", Username: "alice"}, zerolog.Nop())

	peer, _ := tgid.FromUser(10001)
	mapped, err := eng.SendText(ctx, SendTextRequest{
		Peer:         peer,
		ReplyToMsgID: 500,
		Text:         "Reply to part of your message",
		Quote: &contract.SendQuoteOption{
			Text:   "quoted words",
			Offset: 12,
			Entities: []contract.MessageEntity{
				{Type: "bold", Offset: 0, Length: 6},
			},
		},
	})
	if err != nil {
		t.Fatalf("SendText: %v", err)
	}

	// Verify outbound InputReplyToMessage carried quote fields.
	rt, ok := gotReq.GetReplyTo()
	if !ok {
		t.Fatal("expected ReplyTo on MessagesSendMessageRequest")
	}
	inReply, ok := rt.(*tg.InputReplyToMessage)
	if !ok || inReply.ReplyToMsgID != 500 || inReply.QuoteText != "quoted words" || inReply.QuoteOffset != 12 || len(inReply.QuoteEntities) != 1 {
		t.Fatalf("outbound InputReplyToMessage = %+v", inReply)
	}

	// Verify synthetic UpdateShortSentMessage mapped record preserves partial quote (M6).
	if !mapped.Message.ReplyToIsQuote || mapped.Message.QuoteText != "quoted words" || mapped.Message.ReplyToQuoteOffset != 12 || mapped.Message.ReplyToMsgID != 500 {
		t.Fatalf("M6 UpdateShortSentMessage mapped = %+v", mapped.Message)
	}
	if mapped.Message.ReplyToQuoteEntitiesJSON == "" || mapped.Message.ReplyToQuoteEntitiesJSON == "[]" {
		t.Fatalf("M6 UpdateShortSentMessage lost quote entities: %q", mapped.Message.ReplyToQuoteEntitiesJSON)
	}
}

func TestEngineResolveUserAccessHashFromMessageAndCanonicalUsername(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hash-resolve.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Seed channel access hash for source supergroup and a min-only user hash.
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 777, AccessHash: 99999, MinOnly: false})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 5555, AccessHash: 111, MinOnly: true})

	var sawInputUserFromMsg bool
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.UsersGetUsersRequest)
		if !ok {
			t.Fatalf("unexpected RPC %T", input)
		}
		if len(req.ID) != 1 {
			t.Fatalf("UsersGetUsers len = %d, want 1", len(req.ID))
		}
		ufm, ok := req.ID[0].(*tg.InputUserFromMessage)
		if !ok || ufm.UserID != 5555 || ufm.MsgID != 123 {
			t.Fatalf("InputUserFromMessage = %+v", req.ID[0])
		}
		sawInputUserFromMsg = true
		box := output.(*tg.UserClassVector)
		box.Elems = []tg.UserClass{
			&tg.User{
				ID:         5555,
				AccessHash: 888777666,
				Min:        false,
				FirstName:  "Fragment",
				Usernames: []tg.Username{
					{Username: "FragPrimary", Active: true},
					{Username: "FragSecondary", Active: true},
				},
			},
		}
		return nil
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	srcPeer, _ := tgid.FromChannel(777)
	uRec, err := eng.ResolveUserAccessHashFromMessage(ctx, 5555, srcPeer, 123)
	if err != nil {
		t.Fatalf("ResolveUserAccessHashFromMessage: %v", err)
	}
	if !sawInputUserFromMsg {
		t.Fatal("expected tg.InputUserFromMessage RPC")
	}
	if uRec.Username != "FragPrimary" || len(uRec.Usernames) != 2 {
		t.Fatalf("resolved UserRecord = %+v", uRec)
	}
	// Verify non-min hash AND canonical username_norm ONLY stored in peer_access_hashes.
	hash, ok, err := st.LookupPeerAccessHash(ctx, "user", 5555)
	if err != nil || !ok || hash != 888777666 {
		t.Fatalf("LookupPeerAccessHash = (%d, %v, %v), want (888777666, true, nil)", hash, ok, err)
	}
	byPrimary, ok, _ := st.LookupPeerByUsername(ctx, "fragprimary")
	if !ok || byPrimary.TGID != 5555 {
		t.Fatalf("LookupPeerByUsername(canonical) = (%+v, %v)", byPrimary, ok)
	}
	if _, ok2, _ := st.LookupPeerByUsername(ctx, "fragsecondary"); ok2 {
		t.Fatal("secondary username MUST NOT overwrite peer_access_hashes.username_norm")
	}
}

func TestReviewM2EngineRejectsZeroAccessHashAndPreservesMinFlag(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "m2-zero-hash.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Pre-store channel hash + min_only=1 user hash 111.
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 777, AccessHash: 99999, MinOnly: false})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 5555, AccessHash: 111, MinOnly: true})

	// Mock users.GetUsers returning Min=false, AccessHash=0!
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		if _, ok := input.(*tg.UsersGetUsersRequest); !ok {
			t.Fatalf("unexpected RPC %T", input)
		}
		box := output.(*tg.UserClassVector)
		box.Elems = []tg.UserClass{
			&tg.User{ID: 5555, AccessHash: 0, Min: false, FirstName: "ZeroHash"},
		}
		return nil
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	srcPeer, _ := tgid.FromChannel(777)
	if _, err := eng.ResolveUserAccessHashFromMessage(ctx, 5555, srcPeer, 123); err == nil {
		t.Fatal("M2 violation: ResolveUserAccessHashFromMessage succeeded with AccessHash=0")
	}
	// Stale min hash 111 MUST NOT have been promoted to min_only=0!
	if hash, ok, err := st.LookupPeerAccessHash(ctx, "user", 5555); err != nil || ok || hash != 0 {
		t.Fatalf("M2 violation: LookupPeerAccessHash = (%d, %v, %v), want (0, false, nil)", hash, ok, err)
	}
	// Direct zero-hash insert with MinOnly=false MUST also NOT satisfy LookupPeerAccessHash!
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 5556, AccessHash: 0, MinOnly: false})
	if hash, ok, err := st.LookupPeerAccessHash(ctx, "user", 5556); err != nil || ok || hash != 0 {
		t.Fatalf("M2 violation: zero hash LookupPeerAccessHash = (%d, %v, %v), want (0, false, nil)", hash, ok, err)
	}
}

func TestEngineFetchContextMessagesOffsetsAndRawBounds(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "context-rpc.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 888, AccessHash: 44444, MinOnly: false})

	var lastHistReq *tg.MessagesGetHistoryRequest
	var lastRepliesReq *tg.MessagesGetRepliesRequest

	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.MessagesGetHistoryRequest:
			lastHistReq = req
		case *tg.MessagesGetRepliesRequest:
			lastRepliesReq = req
		default:
			t.Fatalf("unexpected RPC %T", input)
		}
		// Return two topic messages so main-timeline filtering leaves 0 items while RawMinID/RawMaxID stay populated.
		m1 := &tg.Message{ID: 45, PeerID: &tg.PeerChannel{ChannelID: 888}, Date: 1700000045, Message: "topic msg 1"}
		m1.SetReplyTo(&tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: 10})
		m2 := &tg.Message{ID: 55, PeerID: &tg.PeerChannel{ChannelID: 888}, Date: 1700000055, Message: "topic msg 2"}
		m2.SetReplyTo(&tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: 10})
		box := output.(*tg.MessagesMessagesBox)
		box.Messages = &tg.MessagesChannelMessages{
			Count:    200,
			Messages: []tg.MessageClass{m2, m1},
			Chats:    []tg.ChatClass{&tg.Channel{ID: 888, Title: "Forum", Forum: true}},
		}
		return nil
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	peer, _ := tgid.FromChannel(888)
	resAround, err := eng.FetchContextMessages(ctx, peer, "", 50, "around", 20)
	if err != nil {
		t.Fatalf("FetchContextMessages around: %v", err)
	}
	if lastHistReq == nil || lastHistReq.OffsetID != 50 || lastHistReq.AddOffset != -10 || lastHistReq.Limit != 20 {
		t.Fatalf("around req = %+v, want OffsetID=50 AddOffset=-10 Limit=20", lastHistReq)
	}
	if resAround.RawMinID != 45 || resAround.RawMaxID != 55 || resAround.RawCount != 2 {
		t.Fatalf("raw bounds = (%d, %d, %d), want (45, 55, 2)", resAround.RawMinID, resAround.RawMaxID, resAround.RawCount)
	}

	if _, err := eng.FetchContextMessages(ctx, peer, "", 50, "newer", 20); err != nil {
		t.Fatalf("FetchContextMessages newer: %v", err)
	}
	if lastHistReq.OffsetID != 50 || lastHistReq.MinID != 50 || lastHistReq.AddOffset != -20 {
		t.Fatalf("newer req = %+v, want OffsetID=50 MinID=50 AddOffset=-20", lastHistReq)
	}

	if _, err := eng.FetchContextMessages(ctx, peer, "topic:10", 50, "older", 15); err != nil {
		t.Fatalf("FetchContextMessages topic older: %v", err)
	}
	if lastRepliesReq == nil || lastRepliesReq.MsgID != 10 || lastRepliesReq.OffsetID != 50 || lastRepliesReq.AddOffset != 0 || lastRepliesReq.Limit != 15 {
		t.Fatalf("topic older req = %+v, want MsgID=10 OffsetID=50 AddOffset=0 Limit=15", lastRepliesReq)
	}
}

func TestEngineFetchMessagesByIDsHandlesMessageEmpty(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "get-msgs.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 777, AccessHash: 11111, MinOnly: false})

	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		if _, ok := input.(*tg.ChannelsGetMessagesRequest); !ok {
			t.Fatalf("expected ChannelsGetMessagesRequest, got %T", input)
		}
		box := output.(*tg.MessagesMessagesBox)
		box.Messages = &tg.MessagesChannelMessages{
			Messages: []tg.MessageClass{
				&tg.Message{ID: 10, PeerID: &tg.PeerChannel{ChannelID: 777}, FromID: &tg.PeerUser{UserID: 500}, Date: 1700000010, Message: "original"},
				&tg.MessageEmpty{ID: 11},
			},
			Users: []tg.UserClass{&tg.User{ID: 500, FirstName: "Dan", Username: "dan"}},
			Chats: []tg.ChatClass{&tg.Channel{ID: 777, Title: "Eng"}},
		}
		return nil
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	peer, _ := tgid.FromChannel(777)
	res, err := eng.FetchMessagesByIDs(ctx, peer, []int64{10, 11})
	if err != nil {
		t.Fatalf("FetchMessagesByIDs: %v", err)
	}
	if res.Messages[10] == nil || res.Messages[10].Message.Content != "original" {
		t.Fatalf("expected msg 10 fetched, got %+v", res.Messages)
	}
	if len(res.MissingIDs) != 1 || res.MissingIDs[0] != 11 {
		t.Fatalf("MissingIDs = %v, want [11]", res.MissingIDs)
	}
}
