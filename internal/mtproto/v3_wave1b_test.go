package mtproto

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/rs/zerolog"

	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func TestDifferenceAwareHandlerMarksReplayContextOnPtsMinusOne(t *testing.T) {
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
	h := NewDifferenceAwareHandler(d)

	// 1. Live update (Pts > 0): InDifferenceReplay MUST be false.
	liveUpd := &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateReadHistoryInbox{
				Peer:             &tg.PeerUser{UserID: 10001},
				MaxID:            105,
				StillUnreadCount: 0,
				Pts:              200,
				PtsCount:         1,
			},
		},
	}
	if err := h.Handle(ctx, liveUpd); err != nil {
		t.Fatalf("live Handle: %v", err)
	}

	// 2. Difference replay batch (gotd synthesizes UpdateNewMessage{Pts: -1} alongside OtherUpdates):
	// InDifferenceReplay MUST be true for UpdateReadHistoryInbox in the same batch!
	replayUpd := &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateNewMessage{
				Message: &tg.Message{ID: 103, PeerID: &tg.PeerUser{UserID: 10001}, Date: 1700000103, Message: "replay"},
				Pts:     -1,
			},
			&tg.UpdateReadHistoryInbox{
				Peer:             &tg.PeerUser{UserID: 10001},
				MaxID:            102,
				StillUnreadCount: 0,
				Pts:              201,
				PtsCount:         0,
			},
		},
	}
	if err := h.Handle(ctx, replayUpd); err != nil {
		t.Fatalf("replay Handle: %v", err)
	}

	if len(got) != 2 {
		t.Fatalf("got %d callbacks, want 2", len(got))
	}
	if got[0].InDifferenceReplay || got[0].Pts != 200 || got[0].PtsCount != 1 {
		t.Fatalf("live callback = %+v, want InDifferenceReplay=false Pts=200 PtsCount=1", got[0])
	}
	if !got[1].InDifferenceReplay || got[1].Pts != 201 {
		t.Fatalf("replay callback = %+v, want InDifferenceReplay=true Pts=201", got[1])
	}
}

func TestSyncForumTopicsPaginatesBeyond100Topics(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "forum-120.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind: "channel", TGID: 777120, AccessHash: 112233,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}

	var requests []*tg.MessagesGetForumTopicsRequest
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.MessagesGetForumTopicsRequest)
		if !ok {
			t.Fatalf("unexpected RPC %T", input)
		}
		cp := *req
		requests = append(requests, &cp)

		var topics []tg.ForumTopicClass
		var msgs []tg.MessageClass
		if len(requests) == 1 {
			// Page 1: 100 topics (IDs 1..100)
			for i := 1; i <= 100; i++ {
				topMsg := 1000 - i
				topics = append(topics, &tg.ForumTopic{
					ID:         i,
					Peer:       &tg.PeerChannel{ChannelID: 777120},
					FromID:     &tg.PeerUser{UserID: 2001},
					Title:      fmt.Sprintf("Topic %d", i),
					TopMessage: topMsg,
					Date:       1700000000 + topMsg,
				})
				msgs = append(msgs, &tg.Message{
					ID:      topMsg,
					PeerID:  &tg.PeerChannel{ChannelID: 777120},
					Date:    1700000000 + topMsg,
					Message: fmt.Sprintf("msg %d", topMsg),
				})
			}
		} else {
			// Page 2: remaining 20 topics (IDs 101..120)
			for i := 101; i <= 120; i++ {
				topMsg := 1000 - i
				topics = append(topics, &tg.ForumTopic{
					ID:         i,
					Peer:       &tg.PeerChannel{ChannelID: 777120},
					FromID:     &tg.PeerUser{UserID: 2001},
					Title:      fmt.Sprintf("Topic %d", i),
					TopMessage: topMsg,
					Date:       1700000000 + topMsg,
				})
				msgs = append(msgs, &tg.Message{
					ID:      topMsg,
					PeerID:  &tg.PeerChannel{ChannelID: 777120},
					Date:    1700000000 + topMsg,
					Message: fmt.Sprintf("msg %d", topMsg),
				})
			}
		}
		resp := &tg.MessagesForumTopics{
			Count:    120,
			Topics:   topics,
			Messages: msgs,
		}
		var buf bin.Buffer
		if err := resp.Encode(&buf); err != nil {
			return err
		}
		return output.Decode(&buf)
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	peer, _ := tgid.FromChannel(777120)
	// limit == 0 => full pagination across all 120 topics!
	topics, complete, err := eng.SyncForumTopics(ctx, peer, 0)
	if err != nil {
		t.Fatalf("SyncForumTopics: %v", err)
	}
	if !complete {
		t.Fatalf("SyncForumTopics complete = false, want true when all 120 topics fetched")
	}
	if len(topics) != 120 {
		t.Fatalf("topics len = %d, want 120", len(topics))
	}
	if len(requests) != 2 {
		t.Fatalf("RPC call count = %d, want 2", len(requests))
	}
	// Page 2 cursor MUST advance using last topic of page 1 (ID=100, TopMessage=900, Date=1700000900).
	if requests[1].OffsetTopic != 100 || requests[1].OffsetID != 900 || requests[1].OffsetDate != 1700000900 {
		t.Fatalf("page 2 cursor = (topic=%d id=%d date=%d), want (100, 900, 1700000900)",
			requests[1].OffsetTopic, requests[1].OffsetID, requests[1].OffsetDate)
	}
}

// TestSyncForumTopicsStalledPaginationReturnsIncomplete verifies M9:
// When server reports Count=120 and page 2 repeats page 1 (zero new topics / stalled cursor),
// SyncForumTopics stops cleanly with complete=false so callers do NOT set topics_synced_at.
func TestSyncForumTopicsStalledPaginationReturnsIncomplete(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "forum-topics-stall.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind: "channel", TGID: 777121, AccessHash: 999121,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}

	var calls int
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.MessagesGetForumTopicsRequest)
		if !ok {
			t.Fatalf("unexpected RPC %T", input)
		}
		calls++
		_ = req
		// Always return the same first 100 topics while claiming Count=120!
		topics := make([]tg.ForumTopicClass, 0, 100)
		msgs := make([]tg.MessageClass, 0, 100)
		for i := 1; i <= 100; i++ {
			topID := 1000 - i
			ts := 1700000000 + topID
			topics = append(topics, &tg.ForumTopic{
				ID: i, Peer: &tg.PeerChannel{ChannelID: 777121}, FromID: &tg.PeerUser{UserID: 2001},
				Date: ts - 10, Title: fmt.Sprintf("Topic %d", i), TopMessage: topID,
			})
			msgs = append(msgs, &tg.Message{
				ID: topID, PeerID: &tg.PeerChannel{ChannelID: 777121}, Date: ts, Message: fmt.Sprintf("msg %d", topID),
			})
		}
		resp := &tg.MessagesForumTopics{
			Count:    120,
			Topics:   topics,
			Messages: msgs,
		}
		var buf bin.Buffer
		if err := resp.Encode(&buf); err != nil {
			return err
		}
		return output.Decode(&buf)
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	peer, _ := tgid.FromChannel(777121)
	topics, complete, err := eng.SyncForumTopics(ctx, peer, 0)
	if err != nil {
		t.Fatalf("SyncForumTopics: %v", err)
	}
	if complete {
		t.Fatalf("M9 violation: stalled pagination returned complete=true (fetched=%d, calls=%d)", len(topics), calls)
	}
	if len(topics) != 100 || calls != 2 {
		t.Fatalf("stalled pagination got len=%d calls=%d, want 100 and 2", len(topics), calls)
	}
}

func TestFetchPeerDialogReadStateAndForumTopicsByIDAndGeneralReplies(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "reconcile-rpc.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind: "channel", TGID: 777050, AccessHash: 445566,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}

	var repliesMsgIDs []int
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		var buf bin.Buffer
		switch req := input.(type) {
		case *tg.MessagesGetPeerDialogsRequest:
			resp := &tg.MessagesPeerDialogs{
				Dialogs: []tg.DialogClass{
					&tg.Dialog{
						Peer:                &tg.PeerChannel{ChannelID: 777050},
						TopMessage:          250,
						ReadInboxMaxID:      245,
						ReadOutboxMaxID:     240,
						UnreadCount:         3,
						UnreadMentionsCount: 1,
					},
				},
				Messages: []tg.MessageClass{
					&tg.Message{
						ID:      250,
						PeerID:  &tg.PeerChannel{ChannelID: 777050},
						FromID:  &tg.PeerUser{UserID: 2001},
						Date:    1700000250,
						Message: "top message text",
					},
				},
				Users: []tg.UserClass{
					&tg.User{ID: 2001, FirstName: "Alice"},
				},
				Chats: []tg.ChatClass{
					&tg.Channel{ID: 777050, Title: "Forum", Forum: true, Photo: &tg.ChatPhotoEmpty{}},
				},
			}
			if err := resp.Encode(&buf); err != nil {
				return err
			}
			return output.Decode(&buf)

		case *tg.MessagesGetForumTopicsByIDRequest:
			resp := &tg.MessagesForumTopics{
				Count: 1,
				Topics: []tg.ForumTopicClass{
					&tg.ForumTopic{
						ID:             10,
						Peer:           &tg.PeerChannel{ChannelID: 777050},
						FromID:         &tg.PeerUser{UserID: 2001},
						Title:          "Topic 10",
						TopMessage:     248,
						ReadInboxMaxID: 245,
						UnreadCount:    2,
						Date:           1700000248,
					},
				},
				Messages: []tg.MessageClass{
					&tg.Message{
						ID:      248,
						PeerID:  &tg.PeerChannel{ChannelID: 777050},
						FromID:  &tg.PeerUser{UserID: 2001},
						Date:    1700000248,
						Message: "topic 10 top",
					},
				},
				Users: []tg.UserClass{&tg.User{ID: 2001, FirstName: "Alice"}},
				Chats: []tg.ChatClass{&tg.Channel{ID: 777050, Title: "Forum", Forum: true, Photo: &tg.ChatPhotoEmpty{}}},
			}
			if err := resp.Encode(&buf); err != nil {
				return err
			}
			return output.Decode(&buf)

		case *tg.MessagesGetRepliesRequest:
			repliesMsgIDs = append(repliesMsgIDs, req.MsgID)
			resp := &tg.MessagesChannelMessages{
				Count: 2,
				Messages: []tg.MessageClass{
					&tg.Message{ID: 20, PeerID: &tg.PeerChannel{ChannelID: 777050}, Date: 1700000020, Message: "gen 20"},
					&tg.Message{ID: 15, PeerID: &tg.PeerChannel{ChannelID: 777050}, Date: 1700000015, Message: "gen 15"},
				},
			}
			if err := resp.Encode(&buf); err != nil {
				return err
			}
			return output.Decode(&buf)

		default:
			t.Fatalf("unexpected RPC %T", input)
			return nil
		}
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	peer, _ := tgid.FromChannel(777050)

	// 1. FetchPeerDialogReadState
	dlgState, err := eng.FetchPeerDialogReadState(ctx, peer)
	if err != nil {
		t.Fatalf("FetchPeerDialogReadState: %v", err)
	}
	if dlgState.TopMessage != 250 || dlgState.ReadInboxMaxID != 245 ||
		dlgState.UnreadCount != 3 || dlgState.UnreadMentionsCount != 1 || dlgState.TopMappedMessage == nil || dlgState.TopMappedMessage.Message.MsgID != 250 {
		t.Fatalf("FetchPeerDialogReadState = %+v", dlgState)
	}

	// 2. FetchForumTopicsByID
	topicStates, err := eng.FetchForumTopicsByID(ctx, peer, []int{10})
	if err != nil {
		t.Fatalf("FetchForumTopicsByID: %v", err)
	}
	if len(topicStates) != 1 || topicStates[0].TopicID != 10 || topicStates[0].TopMessage != 248 ||
		topicStates[0].ReadInboxMaxID != 245 || topicStates[0].UnreadCount != 2 || topicStates[0].TopMappedMessage == nil {
		t.Fatalf("FetchForumTopicsByID = %+v", topicStates)
	}

	// 3. Forum General ("topic:1") MUST call MessagesGetReplies(MsgID: 1) (fixing 1B!).
	page, err := eng.FetchHistory(ctx, peer, store.GeneralTopicSubsessionID, 0, 20)
	if err != nil {
		t.Fatalf("FetchHistory(topic:1): %v", err)
	}
	if len(repliesMsgIDs) != 1 || repliesMsgIDs[0] != 1 {
		t.Fatalf("FetchHistory(topic:1) repliesMsgIDs = %v, want [1]", repliesMsgIDs)
	}
	if page.RawMinID != 15 || page.RawMaxID != 20 || page.RawCount != 2 {
		t.Fatalf("FetchHistory raw bounds = (min=%d max=%d count=%d), want (15, 20, 2)", page.RawMinID, page.RawMaxID, page.RawCount)
	}
	ctxRes, err := eng.FetchContextMessages(ctx, peer, store.GeneralTopicSubsessionID, 15, "around", 10)
	if err != nil {
		t.Fatalf("FetchContextMessages(topic:1): %v", err)
	}
	if len(repliesMsgIDs) != 2 || repliesMsgIDs[1] != 1 || ctxRes.RawMinID != 15 || ctxRes.RawMaxID != 20 {
		t.Fatalf("FetchContextMessages(topic:1) repliesMsgIDs=%v res=%+v", repliesMsgIDs, ctxRes)
	}
}
