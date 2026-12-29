package mtproto

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/rs/zerolog"

	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func TestEngineMarkTopicReadSendsMessagesReadDiscussion(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "mark-topic-read.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:   "channel",
		TGID:       777009,
		AccessHash: 554433,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}

	var calls []*tg.MessagesReadDiscussionRequest
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.MessagesReadDiscussionRequest)
		if !ok {
			t.Fatalf("unexpected RPC request %T, want *tg.MessagesReadDiscussionRequest", input)
		}
		cp := *req
		calls = append(calls, &cp)
		var buf bin.Buffer
		if err := (&tg.BoolTrue{}).Encode(&buf); err != nil {
			return err
		}
		return output.Decode(&buf)
	}}, st, &UserProfile{ID: 42, Username: "selfuser"}, zerolog.Nop())

	peer, err := tgid.FromChannel(777009)
	if err != nil {
		t.Fatalf("FromChannel: %v", err)
	}

	// 1. General topic (topMsgID = 1)
	if err := eng.MarkTopicRead(ctx, peer, 1, 205); err != nil {
		t.Fatalf("MarkTopicRead(General): %v", err)
	}
	// 2. Named topic (topMsgID = 50)
	if err := eng.MarkTopicRead(ctx, peer, 50, 310); err != nil {
		t.Fatalf("MarkTopicRead(topic:50): %v", err)
	}

	if len(calls) != 2 {
		t.Fatalf("MessagesReadDiscussion calls = %d, want 2", len(calls))
	}
	if calls[0].MsgID != 1 || calls[0].ReadMaxID != 205 {
		t.Fatalf("General call = %+v, want MsgID=1 ReadMaxID=205", calls[0])
	}
	if ch, ok := calls[0].Peer.(*tg.InputPeerChannel); !ok || ch.ChannelID != 777009 || ch.AccessHash != 554433 {
		t.Fatalf("General peer = %#v, want InputPeerChannel{777009, 554433}", calls[0].Peer)
	}
	if calls[1].MsgID != 50 || calls[1].ReadMaxID != 310 {
		t.Fatalf("Named topic call = %+v, want MsgID=50 ReadMaxID=310", calls[1])
	}
}

func TestEngineDispatcherRoutesInboundReadInboxUpdatesSafely(t *testing.T) {
	ctx := context.Background()
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		return nil
	}}, nil, &UserProfile{ID: 42, Username: "selfuser"}, zerolog.Nop())

	var got []ReadInboxUpdate
	eng.SetCallbacks(UpdateCallbacks{
		OnReadInbox: func(_ context.Context, upd ReadInboxUpdate) error {
			got = append(got, upd)
			return nil
		},
	})

	d := tg.NewUpdateDispatcher()
	eng.RegisterDispatcher(d)

	// 1. UpdateReadHistoryInbox without TopMsgID (private chat).
	u1 := &tg.UpdateReadHistoryInbox{
		Peer:             &tg.PeerUser{UserID: 10001},
		MaxID:            250,
		StillUnreadCount: 3,
	}
	if err := d.Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{u1}}); err != nil {
		t.Fatalf("Handle u1: %v", err)
	}

	// 2. UpdateReadHistoryInbox WITH TopMsgID (bot forum topic).
	u2 := &tg.UpdateReadHistoryInbox{
		Peer:             &tg.PeerUser{UserID: 10002},
		MaxID:            300,
		StillUnreadCount: 1,
	}
	u2.SetTopMsgID(42)
	if err := d.Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{u2}}); err != nil {
		t.Fatalf("Handle u2: %v", err)
	}

	// 3. UpdateReadChannelInbox.
	u3 := &tg.UpdateReadChannelInbox{
		ChannelID:        777001,
		MaxID:            400,
		StillUnreadCount: 0,
	}
	if err := d.Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{u3}}); err != nil {
		t.Fatalf("Handle u3: %v", err)
	}

	// 4. UpdateReadChannelDiscussionInbox (forum topic / General).
	u4 := &tg.UpdateReadChannelDiscussionInbox{
		ChannelID: 777001,
		TopMsgID:  50,
		ReadMaxID: 410,
	}
	if err := d.Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{u4}}); err != nil {
		t.Fatalf("Handle u4: %v", err)
	}

	// 5. Invalid / zero-ID updates MUST return nil (never halt StopOnApplyError updates.Manager).
	invalidUpdates := []tg.UpdateClass{
		&tg.UpdateReadHistoryInbox{Peer: nil, MaxID: 10},
		&tg.UpdateReadHistoryInbox{Peer: &tg.PeerUser{UserID: 0}, MaxID: 10},
		&tg.UpdateReadHistoryInbox{Peer: &tg.PeerUser{UserID: 10001}, MaxID: 0},
		&tg.UpdateReadChannelInbox{ChannelID: 0, MaxID: 10},
		&tg.UpdateReadChannelDiscussionInbox{ChannelID: 777001, TopMsgID: 0, ReadMaxID: 10},
	}
	if err := d.Handle(ctx, &tg.Updates{Updates: invalidUpdates}); err != nil {
		t.Fatalf("invalid updates returned error (violates StopOnApplyError safety): %v", err)
	}

	if len(got) != 4 {
		t.Fatalf("captured %d updates, want 4: %+v", len(got), got)
	}
	if got[0].SessionID != "10001" || got[0].TopMsgID != 0 || got[0].MaxID != 250 || !got[0].HasStillUnread || got[0].StillUnreadCount != 3 {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].SessionID != "10002" || got[1].TopMsgID != 42 || got[1].MaxID != 300 || !got[1].HasStillUnread || got[1].StillUnreadCount != 1 {
		t.Fatalf("got[1] = %+v", got[1])
	}
	chanPeer, _ := tgid.FromChannel(777001)
	if got[2].SessionID != chanPeer.SessionID() || got[2].TopMsgID != 0 || got[2].MaxID != 400 || !got[2].HasStillUnread || got[2].StillUnreadCount != 0 {
		t.Fatalf("got[2] = %+v", got[2])
	}
	if got[3].SessionID != chanPeer.SessionID() || got[3].TopMsgID != 50 || got[3].MaxID != 410 || got[3].HasStillUnread {
		t.Fatalf("got[3] = %+v", got[3])
	}
}
