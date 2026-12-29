package channel_test

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/vibeidle/morning/pkg/channel/model"

	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// TestWave1bReviewM1ConcurrentGapNeverCrossesHoleInSinglePage verifies M1 (P0):
// Real disk WAL store (separate readDB and writeDB pools) under concurrent OnChannelGap
// committing [101, 109] + 110, 111 while ReadMessageWindow & cursorless message.list run
// concurrently across all 4 directions. NO returned page may ever span [101, 109]!
func TestWave1bReviewM1ConcurrentGapNeverCrossesHoleInSinglePage(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()
	sid := "-100991001"

	dbPath := filepath.Join(t.TempDir(), "wal-m1.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open(disk WAL): %v", err)
	}
	defer func() { _ = st.Close() }()

	mgr, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(t.TempDir(), "media"),
	})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateReconnecting, DCID: 5},
	}
	morningSrv, _ := startCaptureMorningServer(t)
	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "acct-m1",
		MorningURL: morningSrv.URL,
		MorningKey: "test-key",
		Store:      st,
		Media:      mgr,
		Backend:    backend,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	defer svc.StopBackground()

	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 991001, Title: "WAL M1 Group",
		Membership: contract.MembershipJoined, LastMsgID: 100,
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	markThreadCovered(t, st, sid, 0, 1, store.MaxHistoryMsgID, true)
	for id := int64(91); id <= 100; id++ {
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: sid, MsgID: id, IsChannelBox: true, SenderID: "1001", SenderName: "Bob",
			TimestampMS: ts + id*1000, MsgType: model.MessageTypeText, Visible: true, Content: fmt.Sprintf("m-%d", id),
		}); err != nil {
			t.Fatalf("seed msg %d: %v", id, err)
		}
	}

	assertNoPageSpansGap := func(label string, items []store.MessageRecord) {
		if len(items) < 2 {
			return
		}
		minID, maxID := items[0].MsgID, items[len(items)-1].MsgID
		if minID <= 100 && maxID >= 110 {
			t.Errorf("M1 P0 violation (%s): page crossed interior hole [101,109]: first=%d last=%d items=%d",
				label, minID, maxID, len(items))
		}
	}

	// Run 20 rounds alternating resetting to [91..100] continuous and firing concurrent OnChannelGap(110, 111)
	// while readers hammer latest, older, newer, around, and cursorless message.list in parallel!
	for round := 0; round < 20; round++ {
		// Reset to continuous [91..100] cleanly before each round.
		_, _ = st.DB().ExecContext(ctx, `DELETE FROM messages WHERE session_id = ? AND msg_id >= 101`, sid)
		_ = st.RemoveHole(ctx, sid, 0, 1, store.MaxHistoryMsgID, true)

		var wg sync.WaitGroup
		stop := make(chan struct{})
		for g := 0; g < 5; g++ {
			wg.Add(1)
			dirIdx := g
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					switch dirIdx {
					case 0:
						res, rErr := svc.ReadMessageWindow(ctx, tgchannel.WindowQuery{
							SessionID: sid, ThreadID: 0, Direction: "latest", Limit: 5, AllowRemote: false,
						})
						if rErr == nil {
							assertNoPageSpansGap("latest", res.Items)
						}
					case 1:
						res, rErr := svc.ReadMessageWindow(ctx, tgchannel.WindowQuery{
							SessionID: sid, ThreadID: 0, Direction: "older", AnchorID: 112, Limit: 5, AllowRemote: false,
						})
						if rErr == nil {
							assertNoPageSpansGap("older", res.Items)
						}
					case 2:
						res, rErr := svc.ReadMessageWindow(ctx, tgchannel.WindowQuery{
							SessionID: sid, ThreadID: 0, Direction: "newer", AnchorID: 95, Limit: 10, AllowRemote: false,
						})
						if rErr == nil {
							assertNoPageSpansGap("newer", res.Items)
						}
					case 3:
						res, rErr := svc.ReadMessageWindow(ctx, tgchannel.WindowQuery{
							SessionID: sid, ThreadID: 0, Direction: "around", AnchorID: 100, Limit: 10, AllowRemote: false,
						})
						if rErr == nil {
							assertNoPageSpansGap("around", res.Items)
						}
					case 4:
						code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
							"sessionID": sid, "limit": 15,
						})
						if code != http.StatusOK {
							t.Errorf("M1 cursorless message.list failed: code=%d body=%s", code, string(body))
							continue
						}
						page := decodeToolData[model.MessagePage](t, body)
						if len(page.Items) >= 2 {
							firstID, err1 := strconv.ParseInt(page.Items[0].ID, 10, 64)
							lastID, err2 := strconv.ParseInt(page.Items[len(page.Items)-1].ID, 10, 64)
							if err1 == nil && err2 == nil && firstID <= 100 && lastID >= 110 {
								t.Errorf("M1 P0 violation (cursorless): page crossed [101,109]: first=%d last=%d", firstID, lastID)
							}
						}
					}
				}
			}()
		}

		// Trigger OnChannelGap committing 110, 111 + hole [101, 109] concurrently with readers!
		backend.cb.OnChannelGap(ctx, mtproto.ChannelGapEvent{
			ChannelID:  991001,
			SessionID:  sid,
			LocalPts:   10 + round,
			RemotePts:  20 + round,
			TopMessage: 111,
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 110, IsChannelBox: true, SenderID: "1001", SenderName: "Bob", TimestampMS: ts + 110000, MsgType: model.MessageTypeText, Visible: true, Content: "gap-110"}},
				{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 111, IsChannelBox: true, SenderID: "1001", SenderName: "Bob", TimestampMS: ts + 111000, MsgType: model.MessageTypeText, Visible: true, Content: "gap-111"}},
			},
		})
		time.Sleep(5 * time.Millisecond)
		close(stop)
		wg.Wait()
	}
}

// TestWave1bReviewM2TopicReconcileReadsLocalBeforeUpsert verifies M2 (P0):
// Topic 42 continuous to 100 -> OnReadInbox(TopMsgID=42, MaxID=95) triggers reconcile returning
// Topic(LastReplyMsgID=105) + TopMappedMessage(105) -> 105 is persisted and returned by message.list,
// [101, 104] hole exists, and late live OnMessage(105) does NOT duplicate message.created!
func TestWave1bReviewM2TopicReconcileReadsLocalBeforeUpsert(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts105 := now.Add(-1 * time.Minute).UnixMilli()
	forumID := "-100992002"

	var fetchTopicsCalls atomic.Int32
	var fetchHistoryCalls atomic.Int32
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			fetchHistoryCalls.Add(1)
			return mtproto.HistoryPage{Exhausted: true}, nil
		},
		fetchPeerDialogReadStateFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerDialogReadState, error) {
			return mtproto.PeerDialogReadState{
				SessionID: forumID, TopMessage: 110, ReadInboxMaxID: 95, UnreadCount: 2,
			}, nil
		},
		fetchForumTopicsByIDFn: func(_ context.Context, _ tgid.Peer, topicIDs []int) ([]mtproto.ForumTopicReadState, error) {
			fetchTopicsCalls.Add(1)
			return []mtproto.ForumTopicReadState{{
				SessionID:      forumID,
				SubsessionID:   "topic:42",
				TopicID:        42,
				TopMessage:     105,
				TopTimeMS:      ts105,
				TopPreview:     "Bob: topic-105",
				ReadInboxMaxID: 95,
				UnreadCount:    1,
				Topic: store.TopicRecord{
					SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
					LastReplyMsgID: 105, LastReplyTimeMS: ts105, LastReplyPreview: "Bob: topic-105",
					ReadInboxMaxID: 95, UnreadCount: 1, ReplyCount: 5,
				},
				TopMappedMessage: &mapper.MappedMessage{
					Conversation: store.ConversationRecord{SessionID: forumID},
					Message: store.MessageRecord{
						SessionID: forumID, SubsessionID: "topic:42", MsgID: 105, IsChannelBox: true,
						SenderID: "1001", SenderName: "Bob", TimestampMS: ts105,
						MsgType: model.MessageTypeText, Visible: true, Content: "topic-105",
					},
				},
			}}, nil
		},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 992002, Title: "Forum M2",
		IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 110, ReadInboxMaxID: 90, UnreadCount: 3,
	})
	_ = st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
		LastReplyMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 2, ReplyCount: 5,
	})
	markThreadCovered(t, st, forumID, 42, 1, store.MaxHistoryMsgID, true)
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: forumID, SubsessionID: "topic:42", MsgID: 100, IsChannelBox: true,
		SenderID: "1001", SenderName: "Bob", TimestampMS: now.Add(-5 * time.Minute).UnixMilli(),
		MsgType: model.MessageTypeText, Visible: true, Content: "topic-100",
	})

	// Trigger background topic reconcile via OnReadInbox(TopMsgID=42, MaxID=95).
	if err := backend.cb.OnReadInbox(ctx, mtproto.ReadInboxUpdate{
		SessionID: forumID, TopMsgID: 42, MaxID: 95, HasStillUnread: false, InDifferenceReplay: true,
	}); err != nil {
		t.Fatalf("OnReadInbox: %v", err)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		_, ok, _ := st.GetMessage(ctx, forumID, 105)
		return ok && fetchTopicsCalls.Load() >= 1
	}, "M2 topic reconcile persists top message 105")

	// Assert [101, 104] hole exists!
	hasHole101_104, err := st.HasHoleBetween(ctx, forumID, 42, 101, 104)
	if err != nil || !hasHole101_104 {
		holes, _ := st.ListHoles(ctx, forumID, 42)
		t.Fatalf("M2 violation: missing [101, 104] hole! holes=%+v err=%v", holes, err)
	}

	// message.list returns 105 immediately without needing head-hole RPC!
	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": forumID, "subsessionID": "topic:42", "before": "END", "limit": 1,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list = (%d, %s)", code, body)
	}
	page := decodeToolData[model.MessagePage](t, body)
	if len(page.Items) != 1 || page.Items[0].ID != "105" {
		t.Fatalf("M2 message.list = %+v, want [105]", page.Items)
	}
	if fetchHistoryCalls.Load() != 0 {
		t.Fatalf("M2 expected 0 history RPCs for limit=1 head 105, got %d", fetchHistoryCalls.Load())
	}

	// Late live OnMessage(105) MUST NOT emit a duplicate message.created!
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: forumID},
		Message: store.MessageRecord{
			SessionID: forumID, SubsessionID: "topic:42", MsgID: 105, IsChannelBox: true,
			SenderID: "1001", SenderName: "Bob", TimestampMS: ts105,
			MsgType: model.MessageTypeText, Visible: true, Content: "topic-105",
		},
	}, false); err != nil {
		t.Fatalf("late OnMessage(105): %v", err)
	}
	count105Created := func() int {
		n := 0
		for _, ev := range getEvents() {
			if ev.Type != "message.created" {
				continue
			}
			var msg model.Message
			if json.Unmarshal(ev.Data, &msg) == nil && msg.ID == "105" {
				n++
			}
		}
		return n
	}
	waitPR2bCondition(t, 2*time.Second, func() bool { return count105Created() >= 1 }, "message.created for 105")
	time.Sleep(100 * time.Millisecond)
	if got := count105Created(); got != 1 {
		t.Fatalf("M2 violation: message.created for 105 emitted %d times, want exactly 1", got)
	}
}

// TestWave1bReviewM3MarkReadFastPathAtomicAgainstConcurrentOnMessage verifies M3 (P0):
// Interleaving OnMessage(101) during session.mark_read(100) for both conversation and topic
// MUST preserve last=101, read=100, unread=1 (never wiping 101's unread to 0!).
func TestWave1bReviewM3MarkReadFastPathAtomicAgainstConcurrentOnMessage(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-1 * time.Minute).UnixMilli()
	dmID := "993001"
	forumID := "-100993002"

	var backend *fakeUserBackend
	backend = &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		markReadFn: func(mCtx context.Context, peer tgid.Peer, maxID int64) error {
			// Deliver concurrent OnMessage(101) while MarkRead(100) is in flight (right before local write tx)!
			if peer.SessionID() == dmID && maxID == 100 {
				return backend.cb.OnMessage(mCtx, &mapper.MappedMessage{
					Conversation: store.ConversationRecord{SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 993001, Title: "DM M3"},
					Message: store.MessageRecord{
						SessionID: dmID, MsgID: 101, SenderID: dmID, SenderName: "Peer",
						TimestampMS: ts + 1000, MsgType: model.MessageTypeText, Visible: true, Content: "new-101",
					},
				}, false)
			}
			return nil
		},
		markTopicReadFn: func(mCtx context.Context, peer tgid.Peer, topMsgID int, maxID int64) error {
			if peer.SessionID() == forumID && topMsgID == 42 && maxID == 100 {
				return backend.cb.OnMessage(mCtx, &mapper.MappedMessage{
					Conversation: store.ConversationRecord{SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 993002, Title: "Forum M3", IsForum: true},
					Message: store.MessageRecord{
						SessionID: forumID, SubsessionID: "topic:42", MsgID: 101, IsChannelBox: true,
						SenderID: "1001", SenderName: "Bob", TimestampMS: ts + 1000,
						MsgType: model.MessageTypeText, Visible: true, Content: "topic-new-101",
					},
				}, false)
			}
			return nil
		},
		fetchPeerDialogReadStateFn: func(_ context.Context, peer tgid.Peer) (mtproto.PeerDialogReadState, error) {
			return mtproto.PeerDialogReadState{
				SessionID: peer.SessionID(), TopMessage: 101, ReadInboxMaxID: 100, UnreadCount: 1,
			}, nil
		},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })

	// 1. Conversation case: continuous [91..100], read=90, unread=10 -> mark_read(100) interleaved with OnMessage(101).
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 993001, Title: "DM M3",
		Membership: contract.MembershipJoined, LastMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10,
	})
	markThreadCovered(t, st, dmID, 0, 1, store.MaxHistoryMsgID, true)
	for id := int64(91); id <= 100; id++ {
		_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: dmID, MsgID: id, SenderID: dmID, SenderName: "Peer",
			TimestampMS: ts - (100-id)*1000, MsgType: model.MessageTypeText, Visible: true, Content: "m",
		})
	}
	code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID": dmID, "maxMessageID": "100",
	})
	if code != http.StatusOK {
		t.Fatalf("conv mark_read = (%d, %s)", code, body)
	}
	conv, _, _ := st.GetConversation(ctx, dmID)
	if conv.LastMsgID != 101 || conv.ReadInboxMaxID != 100 || conv.UnreadCount != 1 {
		t.Fatalf("M3 conv violation: got (last=%d read=%d unread=%d), want (101, 100, 1)",
			conv.LastMsgID, conv.ReadInboxMaxID, conv.UnreadCount)
	}

	// 2. Forum topic case: continuous [91..100], read=90, unread=10 -> mark_read(topic:42, 100) interleaved with OnMessage(101).
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 993002, Title: "Forum M3",
		IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10,
	})
	_ = st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
		LastReplyMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10, ReplyCount: 10,
	})
	markThreadCovered(t, st, forumID, 42, 1, store.MaxHistoryMsgID, true)
	for id := int64(91); id <= 100; id++ {
		_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: forumID, SubsessionID: "topic:42", MsgID: id, IsChannelBox: true,
			SenderID: "1001", SenderName: "Bob", TimestampMS: ts - (100-id)*1000,
			MsgType: model.MessageTypeText, Visible: true, Content: "t",
		})
	}
	code, body = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID": forumID, "subsessionID": "topic:42", "maxMessageID": "100",
	})
	if code != http.StatusOK {
		t.Fatalf("topic mark_read = (%d, %s)", code, body)
	}
	topic, _, _ := st.GetTopic(ctx, forumID, "topic:42")
	if topic.LastReplyMsgID != 101 || topic.ReadInboxMaxID != 100 || topic.UnreadCount != 1 {
		t.Fatalf("M3 topic violation: got (last=%d read=%d unread=%d), want (101, 100, 1)",
			topic.LastReplyMsgID, topic.ReadInboxMaxID, topic.UnreadCount)
	}
}

// TestWave1bReviewM4StaleTopicSnapshotNeverOverwritesNewerLocalUnread verifies M4 (P1):
// Both topic.list(refresh=true) and sync.conversation(refreshMeta=true) preserve newer local
// unread=1 when OnMessage(101) arrives while SyncForumTopics(Top=100, Unread=0) is in flight!
func TestWave1bReviewM4StaleTopicSnapshotNeverOverwritesNewerLocalUnread(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-1 * time.Minute).UnixMilli()
	forumID := "-100994001"

	var backend *fakeUserBackend
	var deliverLiveOnce atomic.Bool
	backend = &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		syncForumTopicsFn: func(sCtx context.Context, _ tgid.Peer, _ int) ([]store.TopicRecord, bool, error) {
			if deliverLiveOnce.CompareAndSwap(true, false) {
				if err := backend.cb.OnMessage(sCtx, &mapper.MappedMessage{
					Conversation: store.ConversationRecord{SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 994001, Title: "Forum M4", IsForum: true},
					Message: store.MessageRecord{
						SessionID: forumID, SubsessionID: "topic:42", MsgID: 101, IsChannelBox: true,
						SenderID: "1001", SenderName: "Bob", TimestampMS: ts + 1000,
						MsgType: model.MessageTypeText, Visible: true, Content: "live-101",
					},
				}, false); err != nil {
					return nil, false, err
				}
			}
			// Return STALE snapshot (Top=100, Read=100, Unread=0)!
			return []store.TopicRecord{{
				SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
				LastReplyMsgID: 100, ReadInboxMaxID: 100, UnreadCount: 0, ReplyCount: 5,
			}}, true, nil
		},
		fetchForumTopicsByIDFn: func(_ context.Context, _ tgid.Peer, _ []int) ([]mtproto.ForumTopicReadState, error) {
			return nil, errors.New("reconcile deferred")
		},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 994001, Title: "Forum M4",
		IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 100, ReadInboxMaxID: 100, UnreadCount: 0,
	})
	_ = st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
		LastReplyMsgID: 100, ReadInboxMaxID: 100, UnreadCount: 0, ReplyCount: 5,
	})
	markThreadCovered(t, st, forumID, 42, 1, store.MaxHistoryMsgID, true)
	markThreadCovered(t, st, forumID, 1, 1, store.MaxHistoryMsgID, true)

	// 1. topic.list(refresh=true) with in-flight OnMessage(101).
	deliverLiveOnce.Store(true)
	code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
		"sessionID": forumID, "refresh": true,
	})
	if code != http.StatusOK {
		t.Fatalf("topic.list(refresh=true) = (%d, %s)", code, body)
	}
	type topicListResp struct {
		Items []struct {
			SubsessionID string `json:"subsessionID"`
			UnreadCount  int    `json:"unreadCount"`
		} `json:"items"`
	}
	resp := decodeToolData[topicListResp](t, body)
	if len(resp.Items) != 1 || resp.Items[0].UnreadCount != 1 {
		t.Fatalf("M4 topic.list API response overwrote unread: %+v, want unreadCount=1", resp.Items)
	}
	t42, _, _ := st.GetTopic(ctx, forumID, "topic:42")
	if t42.LastReplyMsgID != 101 || t42.ReadInboxMaxID != 100 || t42.UnreadCount != 1 {
		t.Fatalf("M4 DB after topic.list = (last=%d read=%d unread=%d), want (101, 100, 1)",
			t42.LastReplyMsgID, t42.ReadInboxMaxID, t42.UnreadCount)
	}

	// 2. sync.conversation(refreshMeta=true) with the same stale snapshot (Top=100, Unread=0) MUST ALSO preserve unread=1!
	if _, err := svc.SyncConversation(ctx, forumID, "topic:42", 1, true); err != nil {
		t.Fatalf("SyncConversation(refreshMeta=true): %v", err)
	}
	t42AfterSync, _, _ := st.GetTopic(ctx, forumID, "topic:42")
	if t42AfterSync.LastReplyMsgID != 101 || t42AfterSync.ReadInboxMaxID != 100 || t42AfterSync.UnreadCount != 1 {
		t.Fatalf("M4 DB after sync.conversation = (last=%d read=%d unread=%d), want (101, 100, 1)",
			t42AfterSync.LastReplyMsgID, t42AfterSync.ReadInboxMaxID, t42AfterSync.UnreadCount)
	}
}

// TestWave1bReviewM5PartialTopicMarkReadOmitsTopicUnreadInResponseAndEvent verifies M5 (P1):
// When MarkTopicRead succeeds, parent reconcile returns 5, and topic reconcile fails, BOTH HTTP
// response AND emitted read_inbox event MUST OMIT topicUnreadCount (never emitting 0!), and
// background reconcile emits the authoritative topicUnreadCount once it succeeds!
func TestWave1bReviewM5PartialTopicMarkReadOmitsTopicUnreadInResponseAndEvent(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	forumID := "-100995001"

	var failTopicFetch atomic.Bool
	failTopicFetch.Store(true)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchPeerDialogReadStateFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerDialogReadState, error) {
			return mtproto.PeerDialogReadState{
				SessionID: forumID, TopMessage: 100, ReadInboxMaxID: 95, UnreadCount: 5,
			}, nil
		},
		fetchForumTopicsByIDFn: func(_ context.Context, _ tgid.Peer, _ []int) ([]mtproto.ForumTopicReadState, error) {
			if failTopicFetch.Load() {
				return nil, errors.New("temporary topic RPC failure")
			}
			return []mtproto.ForumTopicReadState{{
				SessionID: forumID, SubsessionID: "topic:42", TopicID: 42,
				TopMessage: 100, ReadInboxMaxID: 95, UnreadCount: 5,
			}}, nil
		},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 995001, Title: "Forum M5",
		IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10,
	})
	_ = st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
		LastReplyMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10, ReplyCount: 10,
	})
	// Leave thread 42 uncovered (default hole [1, Max]) so mark_read(95) goes to authoritative path.

	code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID": forumID, "subsessionID": "topic:42", "maxMessageID": "95",
	})
	if code != http.StatusOK {
		t.Fatalf("mark_read = (%d, %s)", code, body)
	}
	var resp struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(body, &resp)
	if _, hasTopicUnread := resp.Data["topicUnreadCount"]; hasTopicUnread {
		t.Fatalf("M5 HTTP response leaked topicUnreadCount: %+v", resp.Data)
	}
	if int(resp.Data["unreadCount"].(float64)) != 5 || int64(resp.Data["topicReadInboxMaxID"].(float64)) != 95 {
		t.Fatalf("M5 HTTP response = %+v, want unreadCount=5 topicReadInboxMaxID=95", resp.Data)
	}

	// Capture emitted read_inbox event and assert topicUnreadCount is STRICTLY ABSENT (NOT 0)!
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, forumID, "", "read_inbox") >= 1
	}, "partial read_inbox event emitted")
	for _, ev := range getEvents() {
		if ev.Type != contract.EventSessionStateUpdated {
			continue
		}
		var raw map[string]any
		if json.Unmarshal(ev.Data, &raw) == nil && raw["sessionID"] == forumID {
			if _, hasTU := raw["topicUnreadCount"]; hasTU {
				t.Fatalf("M5 violation: emitted read_inbox event leaked topicUnreadCount=%v: %s", raw["topicUnreadCount"], string(ev.Data))
			}
		}
	}

	// Now let background reconcile succeed -> authoritative topicUnreadCount=5 is published!
	failTopicFetch.Store(false)
	waitPR2bCondition(t, 3*time.Second, func() bool {
		for _, ev := range getEvents() {
			if ev.Type != contract.EventSessionStateUpdated {
				continue
			}
			var raw map[string]any
			if json.Unmarshal(ev.Data, &raw) == nil && raw["sessionID"] == forumID {
				if tu, ok := raw["topicUnreadCount"].(float64); ok && int(tu) == 5 {
					return true
				}
			}
		}
		return false
	}, "background reconcile publishes authoritative topicUnreadCount=5")
}

// TestWave1bReviewM6SyncMarkReadConsumesRepushReadAndOmitsStaleUnread verifies M6 (P1):
// When session.mark_read(95) receives stale server Read=90 < 95 (RepushRead=true), it MUST OMIT
// stale unreadCount from HTTP response and event, and trigger bounded background repush + reconcile!
func TestWave1bReviewM6SyncMarkReadConsumesRepushReadAndOmitsStaleUnread(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	dmID := "996001"

	var markCalls atomic.Int32
	var fetchCalls atomic.Int32
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		markReadFn: func(_ context.Context, _ tgid.Peer, _ int64) error {
			markCalls.Add(1)
			return nil
		},
		fetchPeerDialogReadStateFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerDialogReadState, error) {
			n := fetchCalls.Add(1)
			// First 2 fetches lag at Read=90 (1st during sync mark_read, 2nd during 1st bg reconcile -> triggers repush!).
			// 3rd fetch (after repush) catches up to Read=95, Unread=5!
			if n <= 2 {
				return mtproto.PeerDialogReadState{
					SessionID: dmID, TopMessage: 100, ReadInboxMaxID: 90, UnreadCount: 10,
				}, nil
			}
			return mtproto.PeerDialogReadState{
				SessionID: dmID, TopMessage: 100, ReadInboxMaxID: 95, UnreadCount: 5,
			}, nil
		},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 996001, Title: "DM M6",
		Membership: contract.MembershipJoined, LastMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10,
	})
	// Leave thread uncovered so mark_read(95) goes to authoritative path.

	code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID": dmID, "maxMessageID": "95",
	})
	if code != http.StatusOK {
		t.Fatalf("mark_read = (%d, %s)", code, body)
	}
	var resp struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(body, &resp)
	if _, hasUnread := resp.Data["unreadCount"]; hasUnread {
		t.Fatalf("M6 violation: returned stale unreadCount when RepushRead=true: %+v", resp.Data)
	}
	if int64(resp.Data["readInboxMaxID"].(float64)) != 95 {
		t.Fatalf("M6 response = %+v, want readInboxMaxID=95", resp.Data)
	}

	// Bounded background repush + reconcile converges to unread=5 with markCalls==2!
	waitPR2bCondition(t, 3*time.Second, func() bool {
		conv, _, _ := st.GetConversation(ctx, dmID)
		return conv.UnreadCount == 5 && markCalls.Load() == 2 && fetchCalls.Load() == 3
	}, "M6 bounded background repush + reconcile converges to unread=5")
}

// TestWave1bReviewM7SyncDirectoryEmitsFreshTopMessageCreatedExactlyOnce verifies M7 (P1):
// Existing session last=100 -> SyncDirectory persists fresh 101 -> live OnMessage(101) arrives ->
// live OnMessage(102) arrives -> host receives message.created for BOTH 101 (exactly once!) and 102!
func TestWave1bReviewM7SyncDirectoryEmitsFreshTopMessageCreatedExactlyOnce(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	dmID := "997001"
	oldDMID := "997002"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 997001, Title: "Fresh DM",
		Membership: contract.MembershipJoined, LastMsgID: 100,
	})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: oldDMID, ChatType: contract.ChatTypePrivate, TGID: 997002, Title: "Old DM",
		Membership: contract.MembershipJoined, LastMsgID: 200,
	})

	// Configure dialogs AFTER bootstrap so dmID & oldDMID are pre-existing conversations when SyncDirectory runs!
	backend.mu.Lock()
	backend.dialogs = mtproto.DialogsResult{
		Conversations: []store.ConversationRecord{
			{SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 997001, Title: "Fresh DM", Membership: contract.MembershipJoined, LastMsgID: 101, UnreadCount: 1},
			{SessionID: oldDMID, ChatType: contract.ChatTypePrivate, TGID: 997002, Title: "Old DM", Membership: contract.MembershipJoined, LastMsgID: 201, UnreadCount: 1},
		},
		Messages: []*mapper.MappedMessage{
			{
				Conversation: store.ConversationRecord{SessionID: dmID, LastMsgPreview: "Peer: fresh-101"},
				Message: store.MessageRecord{
					SessionID: dmID, MsgID: 101, SenderID: dmID, SenderName: "Peer",
					TimestampMS: now.Add(-1 * time.Minute).UnixMilli(),
					MsgType:     model.MessageTypeText, Visible: true, Content: "fresh-101",
				},
			},
			{
				Conversation: store.ConversationRecord{SessionID: oldDMID, LastMsgPreview: "OldPeer: stale-201"},
				Message: store.MessageRecord{
					SessionID: oldDMID, MsgID: 201, SenderID: oldDMID, SenderName: "OldPeer",
					TimestampMS: now.Add(-2 * time.Hour).UnixMilli(),
					MsgType:     model.MessageTypeText, Visible: true, Content: "stale-201",
				},
			},
		},
	}
	backend.mu.Unlock()

	if err := svc.SyncDirectory(ctx); err != nil {
		t.Fatalf("SyncDirectory: %v", err)
	}
	// Live OnMessage(101) arrives after SyncDirectory already persisted 101!
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 997001, Title: "Fresh DM"},
		Message: store.MessageRecord{
			SessionID: dmID, MsgID: 101, SenderID: dmID, SenderName: "Peer",
			TimestampMS: now.Add(-1 * time.Minute).UnixMilli(),
			MsgType:     model.MessageTypeText, Visible: true, Content: "fresh-101",
		},
	}, false); err != nil {
		t.Fatalf("live OnMessage(101): %v", err)
	}
	// Sentinel 102 arrives!
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 997001, Title: "Fresh DM"},
		Message: store.MessageRecord{
			SessionID: dmID, MsgID: 102, SenderID: dmID, SenderName: "Peer",
			TimestampMS: now.UnixMilli(),
			MsgType:     model.MessageTypeText, Visible: true, Content: "fresh-102",
		},
	}, false); err != nil {
		t.Fatalf("live OnMessage(102): %v", err)
	}

	countCreated := func(id string) int {
		n := 0
		for _, ev := range getEvents() {
			if ev.Type != "message.created" {
				continue
			}
			var msg model.Message
			if json.Unmarshal(ev.Data, &msg) == nil && msg.ID == id {
				n++
			}
		}
		return n
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countCreated("102") >= 1 && countPR2bSessionStateEvents(getEvents, oldDMID, "", "history") >= 1
	}, "102 created and oldDMID history signal emitted")

	if got101 := countCreated("101"); got101 != 1 {
		t.Fatalf("M7 violation: message.created for 101 count = %d, want exactly 1", got101)
	}
	if got201 := countCreated("201"); got201 != 0 {
		t.Fatalf("M7 violation: >10m old message 201 emitted message.created %d times, want 0 (history signal only)", got201)
	}
}

// TestWave1bReviewM8HoleFillPreviewAndAllTombstoneHeadPage verifies M8 (P1):
//   - (a) Hole-fill preview ignores tombstoned rows deleted while RPC was in flight;
//   - (b) All-tombstone short head-hole page preserves pagination into [101, 110] and 91..100!
func TestWave1bReviewM8HoleFillPreviewAndAllTombstoneHeadPage(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-5 * time.Minute).UnixMilli()

	t.Run("a_preview_ignores_tombstone_deleted_in_flight", func(t *testing.T) {
		sid := "-100998001"
		var backend *fakeUserBackend
		backend = &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchHistoryFn: func(fCtx context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
				// Delete 100 in-flight before returning RPC payload still containing 100 & 99!
				if err := backend.cb.OnDeleteChannel(fCtx, sid, []int64{100}); err != nil {
					return mtproto.HistoryPage{}, err
				}
				return mtproto.HistoryPage{
					Messages: []*mapper.MappedMessage{
						{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 100, IsChannelBox: true, SenderID: "1001", SenderName: "Bob", TimestampMS: ts + 100000, MsgType: model.MessageTypeText, Visible: true, Content: "text-100"}},
						{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 99, IsChannelBox: true, SenderID: "1001", SenderName: "Bob", TimestampMS: ts + 99000, MsgType: model.MessageTypeText, Visible: true, Content: "text-99"}},
					},
					RawMinID: 99, RawMaxID: 100, RawCount: 2,
				}, nil
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 998001, Title: "M8a Group",
			Membership: contract.MembershipJoined, LastMsgID: 100, LastMsgPreview: "Bob: text-100",
		})
		for _, id := range []int64{99, 100} {
			_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
				SessionID: sid, MsgID: id, IsChannelBox: true, SenderID: "1001", SenderName: "Bob",
				TimestampMS: ts + id*1000, MsgType: model.MessageTypeText, Visible: true, Content: fmt.Sprintf("text-%d", id),
			})
		}
		// Seed tail hole so message.list(before=END) runs hole fill.
		_ = st.EnsureThreadInitialized(ctx, sid, 0, true)

		code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
			"sessionID": sid, "before": "END", "limit": 10,
		})
		if code != http.StatusOK {
			t.Fatalf("message.list = (%d, %s)", code, body)
		}
		m100, ok, _ := st.GetMessage(ctx, sid, 100)
		if !ok || !m100.IsDeleted {
			t.Fatalf("msg 100 resurrected: %+v", m100)
		}
		conv, _, _ := st.GetConversation(ctx, sid)
		if conv.LastMsgID != 99 || conv.LastMsgPreview != "Bob: text-99" {
			t.Fatalf("M8a violation: preview restored deleted 100: last=%d preview=%q, want (99, 'Bob: text-99')",
				conv.LastMsgID, conv.LastMsgPreview)
		}
	})

	t.Run("b_all_tombstone_short_head_page_keeps_older_history_reachable", func(t *testing.T) {
		sid := "-100998002"
		var backend *fakeUserBackend
		var rpcRound atomic.Int32
		backend = &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchHistoryFn: func(fCtx context.Context, _ tgid.Peer, _ string, offsetID int, _ int) (mtproto.HistoryPage, error) {
				n := rpcRound.Add(1)
				if n == 1 && offsetID == 0 {
					// Receive and immediately delete 111 in-flight; short head page contains ONLY 111!
					_ = backend.cb.OnMessage(fCtx, &mapper.MappedMessage{
						Conversation: store.ConversationRecord{SessionID: sid},
						Message: store.MessageRecord{
							SessionID: sid, MsgID: 111, IsChannelBox: true, SenderID: "1001", SenderName: "Bob",
							TimestampMS: ts + 111000, MsgType: model.MessageTypeText, Visible: true, Content: "ephemeral-111",
						},
					}, false)
					_ = backend.cb.OnDeleteChannel(fCtx, sid, []int64{111})
					return mtproto.HistoryPage{
						Messages: []*mapper.MappedMessage{{
							Conversation: store.ConversationRecord{SessionID: sid},
							Message: store.MessageRecord{
								SessionID: sid, MsgID: 111, IsChannelBox: true, SenderID: "1001", SenderName: "Bob",
								TimestampMS: ts + 111000, MsgType: model.MessageTypeText, Visible: true, Content: "ephemeral-111",
							},
						}},
						RawMinID: 111, RawMaxID: 111, RawCount: 1, Exhausted: false,
					}, nil
				}
				// Interior hole [101, 110] fill returns 105!
				return mtproto.HistoryPage{
					Messages: []*mapper.MappedMessage{{
						Conversation: store.ConversationRecord{SessionID: sid},
						Message: store.MessageRecord{
							SessionID: sid, MsgID: 105, IsChannelBox: true, SenderID: "1001", SenderName: "Bob",
							TimestampMS: ts + 105000, MsgType: model.MessageTypeText, Visible: true, Content: "m-105",
						},
					}},
					RawMinID: 101, RawMaxID: 110, RawCount: 1, Exhausted: false,
				}, nil
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 998002, Title: "M8b Group",
			Membership: contract.MembershipJoined, LastMsgID: 100,
		})
		// Seed local continuous [1..100] and open tail hole [101, MaxHistoryMsgID]!
		_ = st.EnsureThreadInitialized(ctx, sid, 0, true)
		_ = st.RemoveHole(ctx, sid, 0, 1, 100, true)
		for id := int64(91); id <= 100; id++ {
			_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
				SessionID: sid, MsgID: id, IsChannelBox: true, SenderID: "1001", SenderName: "Bob",
				TimestampMS: ts + id*1000, MsgType: model.MessageTypeText, Visible: true, Content: fmt.Sprintf("m-%d", id),
			})
		}

		code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
			"sessionID": sid, "before": "END", "limit": 5,
		})
		if code != http.StatusOK {
			t.Fatalf("message.list = (%d, %s)", code, body)
		}
		page := decodeToolData[model.MessagePage](t, body)
		if len(page.Items) == 0 && !page.Pagination.HasMoreBefore {
			t.Fatalf("M8b violation: all-tombstone short head page returned empty with has_more_before=false, cutting off 91..100!")
		}
		// Must reach 105 & older 91..100!
		if len(page.Items) == 0 || page.Items[len(page.Items)-1].ID != "105" {
			t.Fatalf("M8b expected visible older history (105..), got items=%+v pag=%+v", page.Items, page.Pagination)
		}
	})
}

// TestWave1bReviewM9IncompleteTopicSyncNeverSetsSyncedAt verifies M9 (P1) at channel layer:
// Stalled SyncForumTopics (complete=false) returns partial topics WITHOUT setting topics_synced_at,
// so the next topic.list retries until complete=true sets topics_synced_at > 0!
func TestWave1bReviewM9IncompleteTopicSyncNeverSetsSyncedAt(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	forumID := "-100999001"

	var callNum atomic.Int32
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		syncForumTopicsFn: func(_ context.Context, _ tgid.Peer, _ int) ([]store.TopicRecord, bool, error) {
			if callNum.Add(1) == 1 {
				return []store.TopicRecord{{
					SessionID: forumID, SubsessionID: "topic:10", AnchorMsgID: 10, Title: "Partial Topic",
				}}, false, nil // stalled!
			}
			return []store.TopicRecord{
				{SessionID: forumID, SubsessionID: "topic:10", AnchorMsgID: 10, Title: "Partial Topic"},
				{SessionID: forumID, SubsessionID: "topic:20", AnchorMsgID: 20, Title: "Remaining Topic"},
			}, true, nil
		},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 999001, Title: "Forum M9",
		IsForum: true, Membership: contract.MembershipJoined,
	})

	// 1st topic.list: stalled (complete=false) -> topics_synced_at MUST remain 0!
	code, _ := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": forumID})
	if code != http.StatusOK {
		t.Fatalf("1st topic.list = %d", code)
	}
	conv1, _, _ := st.GetConversation(ctx, forumID)
	if conv1.TopicsSyncedAt != 0 {
		t.Fatalf("M9 violation: stalled topic sync set topics_synced_at=%d, want 0", conv1.TopicsSyncedAt)
	}

	// 2nd topic.list: retries because topics_synced_at==0 -> succeeds with complete=true -> sets topics_synced_at > 0!
	code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": forumID})
	if code != http.StatusOK {
		t.Fatalf("2nd topic.list = %d", code)
	}
	conv2, _, _ := st.GetConversation(ctx, forumID)
	if conv2.TopicsSyncedAt == 0 || callNum.Load() != 2 {
		t.Fatalf("M9 retry failed: syncedAt=%d calls=%d body=%s", conv2.TopicsSyncedAt, callNum.Load(), string(body))
	}
	// 3rd topic.list: steady-state read-only (0 additional RPCs).
	code, _ = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": forumID})
	if code != http.StatusOK || callNum.Load() != 2 {
		t.Fatalf("M9 steady-state made extra RPC: calls=%d", callNum.Load())
	}
}

// TestWave1bReviewM10OnlineCooldownNoRepeatingCursorAndSyncSharesCooldown verifies M10 (P1):
//   - (a) Online 4xx cooldown MUST NOT emit repeating StepPastHole cursor with hasMoreBefore=true;
//   - (b) sync.conversation shares the exact 20s 4xx cooldown gate (no 502s, no extra RPCs).
func TestWave1bReviewM10OnlineCooldownNoRepeatingCursorAndSyncSharesCooldown(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-5 * time.Minute).UnixMilli()

	t.Run("a_online_4xx_cooldown_never_repeats_StepPastHole", func(t *testing.T) {
		sid := "-100991010"
		var calls atomic.Int32
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
				calls.Add(1)
				return mtproto.HistoryPage{}, tgerr.New(400, "MSG_ID_INVALID")
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 991010, Title: "M10a",
			Membership: contract.MembershipJoined, LastMsgID: 112,
		})
		// Seed local [1..100] and [110..Max] with interior hole [101..109]!
		markThreadCovered(t, st, sid, 0, 1, store.MaxHistoryMsgID, true)
		_, _ = st.InsertHole(ctx, sid, 0, 101, 109, true)
		for _, id := range []int64{99, 100, 110, 111, 112} {
			_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
				SessionID: sid, MsgID: id, IsChannelBox: true, SenderID: "1001", SenderName: "Bob",
				TimestampMS: ts + id*1000, MsgType: model.MessageTypeText, Visible: true, Content: "m",
			})
		}

		// Fetch top segment [110..112], get beforeCursor pointing at 110.
		code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
			"sessionID": sid, "before": "END", "limit": 3,
		})
		if code != http.StatusOK {
			t.Fatalf("latest = (%d, %s)", code, body)
		}
		p1 := decodeToolData[model.MessagePage](t, body)
		if !p1.Pagination.HasMoreBefore || p1.Pagination.BeforeCursor == "" {
			t.Fatalf("expected beforeCursor for [101..109] hole, got %+v", p1.Pagination)
		}

		// Scroll older across [101..109] -> hits 400 MSG_ID_INVALID -> MUST NOT return hasMoreBefore=true + repeating cursor!
		code, body = callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
			"sessionID": sid, "before": p1.Pagination.BeforeCursor, "limit": 3,
		})
		if code != http.StatusOK {
			t.Fatalf("older #1 = (%d, %s)", code, body)
		}
		p2 := decodeToolData[model.MessagePage](t, body)
		if len(p2.Items) != 0 || p2.Pagination.HasMoreBefore || p2.Pagination.BeforeCursor != "" {
			t.Fatalf("M10a violation: online 4xx emitted repeating pagination: items=%d pag=%+v", len(p2.Items), p2.Pagination)
		}
		if calls.Load() != 1 {
			t.Fatalf("M10a calls = %d, want 1", calls.Load())
		}
		// Hole [101..109] MUST remain intact in DB!
		if hasHole, _ := st.HasHoleBetween(ctx, sid, 0, 101, 109); !hasHole {
			t.Fatal("M10a violation: 4xx closed hole [101..109]")
		}
	})

	t.Run("b_sync_conversation_shares_20s_4xx_cooldown", func(t *testing.T) {
		forumID := "-100991011"
		var calls atomic.Int32
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
				calls.Add(1)
				return mtproto.HistoryPage{}, tgerr.New(400, "MSG_ID_INVALID")
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 991011, Title: "Empty General",
			IsForum: true, Membership: contract.MembershipJoined,
		})

		// 2x message.list + 2x sync.conversation during 20s cooldown -> total RPCs == 1 and ALL return HTTP 200!
		for i := 0; i < 2; i++ {
			code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
				"sessionID": forumID, "before": "END", "limit": 20,
			})
			if code != http.StatusOK {
				t.Fatalf("message.list #%d = (%d, %s)", i+1, code, body)
			}
		}
		for i := 0; i < 2; i++ {
			code, body := callUserToolJSON(t, svc.Service(), "sync.conversation", map[string]any{
				"sessionID": forumID, "maxPages": 2,
			})
			if code != http.StatusOK {
				t.Fatalf("M10b violation: sync.conversation #%d returned (%d, %s), want 200 during cooldown", i+1, code, body)
			}
		}
		if calls.Load() != 1 {
			t.Fatalf("M10b violation: expected 1 total RPC across 2x list + 2x sync during cooldown, got %d", calls.Load())
		}
	})
}

// TestWave1bReviewM11TopicHoleFillIncrementalReplyCountAndSyncCount verifies M11 (P1):
// Server topic summary Last=100, ReplyCount=10 (0 local rows) -> hole fill inserts reply 101 ->
// ReplyCount == 11 (without COUNT(*)), replay stays 11, and SyncConversation returns exact FetchedMessages!
func TestWave1bReviewM11TopicHoleFillIncrementalReplyCountAndSyncCount(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-1 * time.Minute).UnixMilli()
	forumID := "-100991101"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			return mtproto.HistoryPage{
				Messages: []*mapper.MappedMessage{{
					Conversation: store.ConversationRecord{SessionID: forumID},
					Message: store.MessageRecord{
						SessionID: forumID, SubsessionID: "topic:42", MsgID: 101, IsChannelBox: true,
						SenderID: "1001", SenderName: "Bob", TimestampMS: ts,
						MsgType: model.MessageTypeText, Visible: true, Content: "reply-101",
					},
				}},
				RawMinID: 101, RawMaxID: 101, RawCount: 1, Exhausted: false,
			}, nil
		},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 991101, Title: "Forum M11",
		IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 100,
	})
	_ = st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
		LastReplyMsgID: 100, ReplyCount: 10,
	})
	_ = st.SetConversationTopicsSyncedAt(ctx, forumID, now.UnixMilli())

	res, err := svc.SyncConversation(ctx, forumID, "topic:42", 1, false)
	if err != nil {
		t.Fatalf("SyncConversation: %v", err)
	}
	if res.FetchedMessages != 1 {
		t.Fatalf("M11 SyncConversation FetchedMessages = %d, want 1", res.FetchedMessages)
	}
	t42, _, _ := st.GetTopic(ctx, forumID, "topic:42")
	if t42.LastReplyMsgID != 101 || t42.ReplyCount != 11 {
		t.Fatalf("M11 violation: topic 42 = (last=%d replyCount=%d), want (101, 11)", t42.LastReplyMsgID, t42.ReplyCount)
	}

	// Re-insert tail hole and replay 101 -> FetchedMessages=0 and ReplyCount stays 11!
	_, _ = st.InsertHole(ctx, forumID, 42, 101, store.MaxHistoryMsgID, true)
	res2, err := svc.SyncConversation(ctx, forumID, "topic:42", 1, false)
	if err != nil {
		t.Fatalf("SyncConversation replay: %v", err)
	}
	if res2.FetchedMessages != 0 {
		t.Fatalf("M11 replay FetchedMessages = %d, want 0", res2.FetchedMessages)
	}
	t42Replay, _, _ := st.GetTopic(ctx, forumID, "topic:42")
	if t42Replay.ReplyCount != 11 {
		t.Fatalf("M11 replay inflated ReplyCount to %d, want 11", t42Replay.ReplyCount)
	}
}

// TestWave1bReviewM12DeleteUnreadDecrementsAtomicallyWhenReconcileFails verifies M12 (P1):
// Hole-free channel 91..100 inbound unread (read=90, unread=10) with failing reconcile RPC ->
// OnDeleteChannel(100) decrements unread 10 -> 9 (last=99), repeating delete stays 9!
func TestWave1bReviewM12DeleteUnreadDecrementsAtomicallyWhenReconcileFails(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-5 * time.Minute).UnixMilli()
	sid := "-100991201"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchPeerDialogReadStateFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerDialogReadState, error) {
			return mtproto.PeerDialogReadState{}, errors.New("reconcile RPC failed")
		},
	}
	st, _, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 991201, Title: "M12 Group",
		Membership: contract.MembershipJoined, LastMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10,
	})
	markThreadCovered(t, st, sid, 0, 1, store.MaxHistoryMsgID, true)
	for id := int64(91); id <= 100; id++ {
		_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: sid, MsgID: id, IsChannelBox: true, SenderID: "1001", SenderName: "Bob",
			TimestampMS: ts + id*1000, MsgType: model.MessageTypeText, Visible: true, Content: fmt.Sprintf("m-%d", id),
		})
	}

	if err := backend.cb.OnDeleteChannel(ctx, sid, []int64{100}); err != nil {
		t.Fatalf("OnDeleteChannel(100): %v", err)
	}
	conv, _, _ := st.GetConversation(ctx, sid)
	if conv.LastMsgID != 99 || conv.ReadInboxMaxID != 90 || conv.UnreadCount != 9 {
		t.Fatalf("M12 violation: after delete 100 got (last=%d read=%d unread=%d), want (99, 90, 9)",
			conv.LastMsgID, conv.ReadInboxMaxID, conv.UnreadCount)
	}
	// Repeat delete is strictly idempotent (unread stays 9)!
	if err := backend.cb.OnDeleteChannel(ctx, sid, []int64{100}); err != nil {
		t.Fatalf("repeat OnDeleteChannel(100): %v", err)
	}
	convRepeat, _, _ := st.GetConversation(ctx, sid)
	if convRepeat.UnreadCount != 9 {
		t.Fatalf("M12 violation: repeat delete changed unread to %d, want 9", convRepeat.UnreadCount)
	}
}

// TestWave1bReviewM2R2TopicListRefreshBeforeReconcilePersistsTopAndHole verifies R2 M2 (P0):
// Topic 42 continuous to 100 -> topic.list(refresh=true) receives Top=105 summary ->
// OnReadInbox(TopMsgID=42, MaxID=95) reconciles Top=105 + TopMappedMessage ->
// 105 is persisted & returned by message.list(before=END, limit=1) with historyRPC=0,
// exact hole [101, 104] exists, and late live OnMessage(105) emits 0 duplicate events!
func TestWave1bReviewM2R2TopicListRefreshBeforeReconcilePersistsTopAndHole(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts105 := now.Add(-1 * time.Minute).UnixMilli()
	forumID := "-100992102"

	var fetchHistoryCalls atomic.Int32
	var fetchTopicsCalls atomic.Int32
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			fetchHistoryCalls.Add(1)
			return mtproto.HistoryPage{Exhausted: true}, nil
		},
		syncForumTopicsFn: func(_ context.Context, _ tgid.Peer, _ int) ([]store.TopicRecord, bool, error) {
			return []store.TopicRecord{{
				SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
				LastReplyMsgID: 105, LastReplyTimeMS: ts105, LastReplyPreview: "Bob: topic-105",
				ReadInboxMaxID: 90, UnreadCount: 3, ReplyCount: 6,
			}}, true, nil
		},
		fetchPeerDialogReadStateFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerDialogReadState, error) {
			return mtproto.PeerDialogReadState{
				SessionID: forumID, TopMessage: 110, ReadInboxMaxID: 95, UnreadCount: 2,
			}, nil
		},
		fetchForumTopicsByIDFn: func(_ context.Context, _ tgid.Peer, _ []int) ([]mtproto.ForumTopicReadState, error) {
			fetchTopicsCalls.Add(1)
			return []mtproto.ForumTopicReadState{{
				SessionID:      forumID,
				SubsessionID:   "topic:42",
				TopicID:        42,
				TopMessage:     105,
				TopTimeMS:      ts105,
				TopPreview:     "Bob: topic-105",
				ReadInboxMaxID: 95,
				UnreadCount:    1,
				Topic: store.TopicRecord{
					SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
					LastReplyMsgID: 105, LastReplyTimeMS: ts105, LastReplyPreview: "Bob: topic-105",
					ReadInboxMaxID: 95, UnreadCount: 1, ReplyCount: 6,
				},
				TopMappedMessage: &mapper.MappedMessage{
					Conversation: store.ConversationRecord{SessionID: forumID},
					Message: store.MessageRecord{
						SessionID: forumID, SubsessionID: "topic:42", MsgID: 105, IsChannelBox: true,
						SenderID: "1001", SenderName: "Bob", TimestampMS: ts105,
						MsgType: model.MessageTypeText, Visible: true, Content: "topic-105",
					},
				},
			}}, nil
		},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 992102, Title: "Forum M2 R2",
		IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 110, ReadInboxMaxID: 90, UnreadCount: 3,
	})
	_ = st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
		LastReplyMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 2, ReplyCount: 5,
	})
	markThreadCovered(t, st, forumID, 42, 1, store.MaxHistoryMsgID, true)
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: forumID, SubsessionID: "topic:42", MsgID: 100, IsChannelBox: true,
		SenderID: "1001", SenderName: "Bob", TimestampMS: now.Add(-5 * time.Minute).UnixMilli(),
		MsgType: model.MessageTypeText, Visible: true, Content: "topic-100",
	})

	// 1. Refresh topic list FIRST -> bumps LastReplyMsgID to 105 AND MUST leave hole [101, 105]!
	code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
		"sessionID": forumID, "refresh": true,
	})
	if code != http.StatusOK {
		t.Fatalf("topic.list(refresh=true) = (%d, %s)", code, body)
	}
	holesAfterRefresh, _ := st.ListHoles(ctx, forumID, 42)
	if len(holesAfterRefresh) != 1 || holesAfterRefresh[0].LowerID != 101 || holesAfterRefresh[0].UpperID != 105 {
		t.Fatalf("M2 R2 holes after topic.list(refresh=true) = %+v, want [{101 105}]", holesAfterRefresh)
	}

	// 2. OnReadInbox(TopMsgID=42, MaxID=95) triggers reconcile with Top=105 + TopMappedMessage(105).
	if err := backend.cb.OnReadInbox(ctx, mtproto.ReadInboxUpdate{
		SessionID: forumID, TopMsgID: 42, MaxID: 95, HasStillUnread: false, InDifferenceReplay: true,
	}); err != nil {
		t.Fatalf("OnReadInbox: %v", err)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		_, ok, _ := st.GetMessage(ctx, forumID, 105)
		return ok && fetchTopicsCalls.Load() >= 1
	}, "M2 R2 reconcile persists 105 even when LastReplyMsgID==105")

	// Assert exact hole [101, 104]!
	holesAfterReconcile, _ := st.ListHoles(ctx, forumID, 42)
	if len(holesAfterReconcile) != 1 || holesAfterReconcile[0].LowerID != 101 || holesAfterReconcile[0].UpperID != 104 {
		t.Fatalf("M2 R2 holes after reconcile = %+v, want exact [{101 104}]", holesAfterReconcile)
	}

	// 3. message.list(before=END, limit=1) returns 105 with 0 history RPCs!
	code, body = callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": forumID, "subsessionID": "topic:42", "before": "END", "limit": 1,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list = (%d, %s)", code, body)
	}
	page := decodeToolData[model.MessagePage](t, body)
	if len(page.Items) != 1 || page.Items[0].ID != "105" {
		t.Fatalf("M2 R2 message.list = %+v, want [105]", page.Items)
	}
	if fetchHistoryCalls.Load() != 0 {
		t.Fatalf("M2 R2 historyRPC = %d, want 0", fetchHistoryCalls.Load())
	}

	// 4. Late live OnMessage(105) does NOT duplicate message.created!
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: forumID},
		Message: store.MessageRecord{
			SessionID: forumID, SubsessionID: "topic:42", MsgID: 105, IsChannelBox: true,
			SenderID: "1001", SenderName: "Bob", TimestampMS: ts105,
			MsgType: model.MessageTypeText, Visible: true, Content: "topic-105",
		},
	}, false); err != nil {
		t.Fatalf("late OnMessage(105): %v", err)
	}
	count105 := func() int {
		n := 0
		for _, ev := range getEvents() {
			if ev.Type != "message.created" {
				continue
			}
			var msg model.Message
			if json.Unmarshal(ev.Data, &msg) == nil && msg.ID == "105" {
				n++
			}
		}
		return n
	}
	waitPR2bCondition(t, 2*time.Second, func() bool { return count105() >= 1 }, "message.created 105")
	time.Sleep(100 * time.Millisecond)
	if got := count105(); got != 1 {
		t.Fatalf("M2 R2 message.created count for 105 = %d, want exactly 1", got)
	}
}

// TestWave1bReviewM6R2SyncMarkReadHandoffTwoRPCsAndRepushRetry verifies R2 M6 (P1):
//   - (a) Sync dialog session.mark_read hands off initial Refetch observation so background converges in 2 RPCs total;
//   - (b) Sync topic session.mark_read hands off initial Refetch observation so background converges in 2 RPCs total;
//   - (c) Transient RepushRead MarkRead error enters bounded backoff retry instead of swallowing the error!
func TestWave1bReviewM6R2SyncMarkReadHandoffTwoRPCsAndRepushRetry(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	t.Run("a_dialog_sync_handoff_converges_in_2_RPCs", func(t *testing.T) {
		dmID := "996201"
		var fetches atomic.Int32
		var marks atomic.Int32
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			markReadFn: func(_ context.Context, _ tgid.Peer, _ int64) error {
				marks.Add(1)
				return nil
			},
			fetchPeerDialogReadStateFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerDialogReadState, error) {
				n := fetches.Add(1)
				if n <= 2 {
					return mtproto.PeerDialogReadState{
						SessionID: dmID, TopMessage: 99, ReadInboxMaxID: 95, UnreadCount: 4,
					}, nil
				}
				return mtproto.PeerDialogReadState{}, errors.New("3rd RPC offline")
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 996201, Title: "DM M6 R2",
			Membership: contract.MembershipJoined, LastMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10,
		})
		markThreadCovered(t, st, dmID, 0, 1, store.MaxHistoryMsgID, true)
		_, _ = st.InsertHole(ctx, dmID, 0, 91, 94, true)

		code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
			"sessionID": dmID, "maxMessageID": "95",
		})
		if code != http.StatusOK {
			t.Fatalf("mark_read = (%d, %s)", code, body)
		}
		var resp struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal(body, &resp)
		if _, hasUnread := resp.Data["unreadCount"]; hasUnread {
			t.Fatalf("M6 R2 sync response leaked unreadCount: %+v", resp.Data)
		}
		waitPR2bCondition(t, 3*time.Second, func() bool {
			conv, _, _ := st.GetConversation(ctx, dmID)
			_, hasTail, _ := st.FindHoleTouchingTop(ctx, dmID, 0)
			return conv.UnreadCount == 4 && hasTail
		}, "M6 R2 dialog handoff adopts unread=4 & [100,Max] in 2 RPCs")
		if fetches.Load() != 2 || marks.Load() != 1 {
			t.Fatalf("M6 R2 calls = (fetches=%d marks=%d), want (2, 1)", fetches.Load(), marks.Load())
		}
		holes, _ := st.ListHoles(ctx, dmID, 0)
		if len(holes) != 2 || holes[1].LowerID != 100 || holes[1].UpperID != store.MaxHistoryMsgID {
			t.Fatalf("M6 R2 holes = %+v, want [91,94] and [100,MaxHistoryMsgID]", holes)
		}
	})

	t.Run("b_topic_sync_handoff_converges_in_2_RPCs", func(t *testing.T) {
		forumID := "-100996202"
		var topicFetches atomic.Int32
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchPeerDialogReadStateFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerDialogReadState, error) {
				return mtproto.PeerDialogReadState{
					SessionID: forumID, TopMessage: 100, ReadInboxMaxID: 95, UnreadCount: 4,
				}, nil
			},
			fetchForumTopicsByIDFn: func(_ context.Context, _ tgid.Peer, _ []int) ([]mtproto.ForumTopicReadState, error) {
				n := topicFetches.Add(1)
				if n <= 2 {
					return []mtproto.ForumTopicReadState{{
						SessionID: forumID, SubsessionID: "topic:42", TopicID: 42,
						TopMessage: 99, ReadInboxMaxID: 95, UnreadCount: 4,
					}}, nil
				}
				return nil, errors.New("3rd topic RPC offline")
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 996202, Title: "Forum M6 R2",
			IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10,
		})
		_ = st.UpsertTopic(ctx, store.TopicRecord{
			SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
			LastReplyMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10, ReplyCount: 10,
		})
		markThreadCovered(t, st, forumID, 42, 1, store.MaxHistoryMsgID, true)
		_, _ = st.InsertHole(ctx, forumID, 42, 91, 94, true)

		code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
			"sessionID": forumID, "subsessionID": "topic:42", "maxMessageID": "95",
		})
		if code != http.StatusOK {
			t.Fatalf("topic mark_read = (%d, %s)", code, body)
		}
		waitPR2bCondition(t, 3*time.Second, func() bool {
			t42, _, _ := st.GetTopic(ctx, forumID, "topic:42")
			_, hasTail, _ := st.FindHoleTouchingTop(ctx, forumID, 42)
			return t42.UnreadCount == 4 && hasTail
		}, "M6 R2 topic handoff adopts unread=4 & [100,Max] in 2 RPCs")
		if topicFetches.Load() != 2 {
			t.Fatalf("M6 R2 topicFetches = %d, want 2", topicFetches.Load())
		}
	})

	t.Run("c_transient_repush_error_retries_and_converges", func(t *testing.T) {
		dmID := "996203"
		var marks atomic.Int32
		var fetches atomic.Int32
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			markReadFn: func(_ context.Context, _ tgid.Peer, _ int64) error {
				n := marks.Add(1)
				if n == 2 {
					return errors.New("transient repush error")
				}
				return nil
			},
			fetchPeerDialogReadStateFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerDialogReadState, error) {
				n := fetches.Add(1)
				if n <= 2 {
					return mtproto.PeerDialogReadState{
						SessionID: dmID, TopMessage: 100, ReadInboxMaxID: 90, UnreadCount: 10,
					}, nil
				}
				return mtproto.PeerDialogReadState{
					SessionID: dmID, TopMessage: 100, ReadInboxMaxID: 95, UnreadCount: 5,
				}, nil
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 996203, Title: "DM M6 Retry",
			Membership: contract.MembershipJoined, LastMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10,
		})

		code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
			"sessionID": dmID, "maxMessageID": "95",
		})
		if code != http.StatusOK {
			t.Fatalf("mark_read = (%d, %s)", code, body)
		}
		waitPR2bCondition(t, 4*time.Second, func() bool {
			conv, _, _ := st.GetConversation(ctx, dmID)
			return conv.ReadInboxMaxID == 95 && conv.UnreadCount == 5
		}, "M6 R2 transient repush error retries and converges to unread=5")
	})
}

// TestWave1bReviewM7R2SyncDirectoryNewSessionEmitsFreshCreatedAndOldHistory verifies R2 M7 (P1):
// Connected service with NO pre-existing sessions -> SyncDirectory discovers new session A (1m-old 101)
// and new session B (2h-old 201) -> live OnMessage(101) + OnMessage(102) arrive ->
// host receives message.created for 101 (exactly once!) and 102, plus history signal for 201!
func TestWave1bReviewM7R2SyncDirectoryNewSessionEmitsFreshCreatedAndOldHistory(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	dmID := "997201"
	oldDMID := "997202"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	_, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	// NO pre-existing conversations in SQLite! SyncDirectory discovers BOTH brand-new sessions!
	backend.mu.Lock()
	backend.dialogs = mtproto.DialogsResult{
		Conversations: []store.ConversationRecord{
			{SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 997201, Title: "Brand New Fresh DM", Membership: contract.MembershipJoined, LastMsgID: 101, UnreadCount: 1},
			{SessionID: oldDMID, ChatType: contract.ChatTypePrivate, TGID: 997202, Title: "Brand New Old DM", Membership: contract.MembershipJoined, LastMsgID: 201, UnreadCount: 1},
		},
		Messages: []*mapper.MappedMessage{
			{
				Conversation: store.ConversationRecord{SessionID: dmID, LastMsgPreview: "Peer: fresh-101"},
				Message: store.MessageRecord{
					SessionID: dmID, MsgID: 101, SenderID: dmID, SenderName: "Peer",
					TimestampMS: now.Add(-1 * time.Minute).UnixMilli(),
					MsgType:     model.MessageTypeText, Visible: true, Content: "fresh-101",
				},
			},
			{
				Conversation: store.ConversationRecord{SessionID: oldDMID, LastMsgPreview: "OldPeer: stale-201"},
				Message: store.MessageRecord{
					SessionID: oldDMID, MsgID: 201, SenderID: oldDMID, SenderName: "OldPeer",
					TimestampMS: now.Add(-2 * time.Hour).UnixMilli(),
					MsgType:     model.MessageTypeText, Visible: true, Content: "stale-201",
				},
			},
		},
	}
	backend.mu.Unlock()

	if err := svc.SyncDirectory(ctx); err != nil {
		t.Fatalf("SyncDirectory: %v", err)
	}
	// Duplicate live OnMessage(101) + sentinel OnMessage(102).
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 997201, Title: "Brand New Fresh DM"},
		Message: store.MessageRecord{
			SessionID: dmID, MsgID: 101, SenderID: dmID, SenderName: "Peer",
			TimestampMS: now.Add(-1 * time.Minute).UnixMilli(),
			MsgType:     model.MessageTypeText, Visible: true, Content: "fresh-101",
		},
	}, false); err != nil {
		t.Fatalf("live OnMessage(101): %v", err)
	}
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 997201, Title: "Brand New Fresh DM"},
		Message: store.MessageRecord{
			SessionID: dmID, MsgID: 102, SenderID: dmID, SenderName: "Peer",
			TimestampMS: now.UnixMilli(),
			MsgType:     model.MessageTypeText, Visible: true, Content: "fresh-102",
		},
	}, false); err != nil {
		t.Fatalf("live OnMessage(102): %v", err)
	}

	countCreated := func(id string) int {
		n := 0
		for _, ev := range getEvents() {
			if ev.Type != "message.created" {
				continue
			}
			var msg model.Message
			if json.Unmarshal(ev.Data, &msg) == nil && msg.ID == id {
				n++
			}
		}
		return n
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countCreated("102") >= 1 && countPR2bSessionStateEvents(getEvents, oldDMID, "", "history") >= 1
	}, "M7 R2 sentinel 102 and oldDMID history signal")

	if got101 := countCreated("101"); got101 != 1 {
		t.Fatalf("M7 R2 violation: new session fresh 101 emitted message.created %d times, want 1", got101)
	}
	if got201 := countCreated("201"); got201 != 0 {
		t.Fatalf("M7 R2 violation: new session 2h-old 201 emitted message.created %d times, want 0", got201)
	}
}

// TestWave1bReviewM8R2AtomicHoleFillPreviewNeverRestoresDeleted verifies R2 M8 (P1):
// Conversation preview update happens INSIDE the CommitHoleFill write transaction (no second post-commit
// write!), so racing OnDeleteChannel(100) against hole fill returning [100, 99] NEVER restores "Bob: text-100"!
func TestWave1bReviewM8R2AtomicHoleFillPreviewNeverRestoresDeleted(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-5 * time.Minute).UnixMilli()
	sid := "-100998201"

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "m8-r2.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			return mtproto.HistoryPage{
				Messages: []*mapper.MappedMessage{
					{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 100, IsChannelBox: true, SenderID: "1001", SenderName: "Bob", TimestampMS: ts + 100000, MsgType: model.MessageTypeText, Visible: true, Content: "text-100"}},
					{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 99, IsChannelBox: true, SenderID: "1001", SenderName: "Bob", TimestampMS: ts + 99000, MsgType: model.MessageTypeText, Visible: true, Content: "text-99"}},
				},
				RawMinID: 99, RawMaxID: 100, RawCount: 2,
			}, nil
		},
	}
	mgr, err := media.NewManager(media.Options{ServiceCtx: ctx, Store: st, MediaDir: filepath.Join(t.TempDir(), "media")})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	morningSrv, _ := startCaptureMorningServer(t)
	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID: "acct-m8", MorningURL: morningSrv.URL, MorningKey: "test-key",
		Store: st, Media: mgr, Backend: backend, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	defer svc.StopBackground()

	for round := 0; round < 15; round++ {
		_, _ = st.DB().ExecContext(ctx, `DELETE FROM messages WHERE session_id = ?`, sid)
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 998201, Title: "M8 R2",
			Membership: contract.MembershipJoined, LastMsgID: 100, LastMsgPreview: "Bob: text-100",
		})
		for _, id := range []int64{99, 100} {
			_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
				SessionID: sid, MsgID: id, IsChannelBox: true, SenderID: "1001", SenderName: "Bob",
				TimestampMS: ts + id*1000, MsgType: model.MessageTypeText, Visible: true, Content: fmt.Sprintf("text-%d", id),
			})
		}
		_, _ = st.InsertHole(ctx, sid, 0, 1, store.MaxHistoryMsgID, true)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = svc.ReadMessageWindow(ctx, tgchannel.WindowQuery{
				SessionID: sid, ThreadID: 0, Direction: "latest", Limit: 10, AllowRemote: true,
			})
		}()
		go func() {
			defer wg.Done()
			_ = backend.cb.OnDeleteChannel(ctx, sid, []int64{100})
		}()
		wg.Wait()

		m100, ok, _ := st.GetMessage(ctx, sid, 100)
		conv, _, _ := st.GetConversation(ctx, sid)
		if !ok || !m100.IsDeleted || conv.LastMsgID != 99 || conv.LastMsgPreview != "Bob: text-99" {
			t.Fatalf("round %d M8 R2 violation: isDeleted=%v conv=(last=%d preview=%q), want deleted=true (99, 'Bob: text-99')",
				round, m100.IsDeleted, conv.LastMsgID, conv.LastMsgPreview)
		}
	}
}

// TestWave1bReviewM11R2MultiPageOlderBackfillAccumulatesLocalReplyCount verifies R2 M11 (P1):
// Topic 42 summary Last=100, ReplyCount=1 (0 local rows) -> two consecutive SyncConversation(maxPages=1)
// backfilling 96..100 then 91..95 -> replyCount advances 1 -> 5 -> 10 with ZERO COUNT(*)!
func TestWave1bReviewM11R2MultiPageOlderBackfillAccumulatesLocalReplyCount(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()
	forumID := "-100991102"

	makePage := func(from, to int64) mtproto.HistoryPage {
		msgs := make([]*mapper.MappedMessage, 0, to-from+1)
		for id := to; id >= from; id-- {
			msgs = append(msgs, &mapper.MappedMessage{
				Conversation: store.ConversationRecord{SessionID: forumID},
				Message: store.MessageRecord{
					SessionID: forumID, SubsessionID: "topic:42", MsgID: id, IsChannelBox: true,
					SenderID: "1001", SenderName: "Bob", TimestampMS: ts + id*1000,
					MsgType: model.MessageTypeText, Visible: true, Content: fmt.Sprintf("r-%d", id),
				},
			})
		}
		return mtproto.HistoryPage{Messages: msgs, RawMinID: from, RawMaxID: to, RawCount: len(msgs), Exhausted: false}
	}

	var callNum atomic.Int32
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			if callNum.Add(1) == 1 {
				return makePage(96, 100), nil
			}
			return makePage(91, 95), nil
		},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 991102, Title: "Forum M11 R2",
		IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 100,
	})
	_ = st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
		LastReplyMsgID: 100, ReplyCount: 1,
	})
	_ = st.SetConversationTopicsSyncedAt(ctx, forumID, now.UnixMilli())

	readReplyCount := func() int {
		code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": forumID})
		if code != http.StatusOK {
			t.Fatalf("topic.list = (%d, %s)", code, body)
		}
		type respT struct {
			Items []struct {
				SubsessionID string `json:"subsessionID"`
				ReplyCount   int    `json:"replyCount"`
			} `json:"items"`
		}
		for _, it := range decodeToolData[respT](t, body).Items {
			if it.SubsessionID == "topic:42" {
				return it.ReplyCount
			}
		}
		t.Fatal("topic:42 missing")
		return 0
	}

	// Page 1: 96..100 -> fetched=5, replyCount=5!
	res1, err := svc.SyncConversation(ctx, forumID, "topic:42", 1, false)
	if err != nil || res1.FetchedMessages != 5 {
		t.Fatalf("page 1 = (%+v, %v), want fetched=5", res1, err)
	}
	if rc := readReplyCount(); rc != 5 {
		t.Fatalf("M11 R2 after page 1 replyCount = %d, want 5", rc)
	}

	// Page 2: 91..95 -> fetched=5, total visible=10, replyCount=10!
	res2, err := svc.SyncConversation(ctx, forumID, "topic:42", 1, false)
	if err != nil || res2.FetchedMessages != 5 {
		t.Fatalf("page 2 = (%+v, %v), want fetched=5", res2, err)
	}
	if rc := readReplyCount(); rc != 10 {
		t.Fatalf("M11 R2 violation: after page 2 replyCount = %d, want 10", rc)
	}
}

// TestWave1bReviewM12R2DeleteTopicCreationAnchorNeverDecrementsUnread verifies R2 M12 (P1):
// Creating topics 42 & 52 via real mapper + OnMessage, sending inbound reply 53 in topic 42,
// then deleting empty topic 52's creation anchor (and later topic 42's own anchor) MUST NEVER
// decrement parent forum unread or topic 42 unread!
func TestWave1bReviewM12R2DeleteTopicCreationAnchorNeverDecrementsUnread(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	chanID := int64(991202)
	forumPeer, err := tgid.FromChannel(chanID)
	if err != nil {
		t.Fatalf("FromChannel: %v", err)
	}
	forumID := forumPeer.SessionID()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchPeerDialogReadStateFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerDialogReadState, error) {
			return mtproto.PeerDialogReadState{}, errors.New("reconcile RPC failed")
		},
		fetchForumTopicsByIDFn: func(_ context.Context, _ tgid.Peer, _ []int) ([]mtproto.ForumTopicReadState, error) {
			return nil, errors.New("topic reconcile RPC failed")
		},
	}
	st, _, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: chanID, Title: "Forum M12 R2",
		IsForum: true, Membership: contract.MembershipJoined, ReadInboxMaxID: 0, UnreadCount: 0,
	})

	ents := tg.Entities{
		Channels: map[int64]*tg.Channel{
			chanID: {ID: chanID, Title: "Forum M12 R2", Megagroup: true, Forum: true},
		},
		Users: map[int64]*tg.User{
			1001: {ID: 1001, FirstName: "Bob"},
		},
	}
	mapTopicCreate := func(id int, title string) *mapper.MappedMessage {
		ms := &tg.MessageService{
			ID:     id,
			PeerID: &tg.PeerChannel{ChannelID: chanID},
			Date:   int(now.Add(-2 * time.Minute).Unix()),
			Action: &tg.MessageActionTopicCreate{Title: title},
		}
		ms.SetFromID(&tg.PeerUser{UserID: 1001})
		mm, mErr := mapper.MapTGMessage(ctx, ms, ents, 42, "alice", nil)
		if mErr != nil || mm == nil {
			t.Fatalf("MapTGMessage topic create %d failed: %v", id, mErr)
		}
		return mm
	}
	// Create topics 42 & 52 via real mapper + OnMessage!
	if err := backend.cb.OnMessage(ctx, mapTopicCreate(42, "Topic 42"), false); err != nil {
		t.Fatalf("OnMessage create 42: %v", err)
	}
	if err := backend.cb.OnMessage(ctx, mapTopicCreate(52, "Topic 52"), false); err != nil {
		t.Fatalf("OnMessage create 52: %v", err)
	}
	// Send inbound reply 53 in topic 42!
	replyHdr := &tg.MessageReplyHeader{ForumTopic: true}
	replyHdr.SetReplyToMsgID(42)
	replyMsg := &tg.Message{
		ID:      53,
		PeerID:  &tg.PeerChannel{ChannelID: chanID},
		Date:    int(now.Add(-1 * time.Minute).Unix()),
		Message: "inbound reply 53",
	}
	replyMsg.SetFromID(&tg.PeerUser{UserID: 1001})
	replyMsg.SetReplyTo(replyHdr)
	reply53, mErr := mapper.MapTGMessage(ctx, replyMsg, ents, 42, "alice", nil)
	if mErr != nil || reply53 == nil {
		t.Fatalf("MapTGMessage reply 53 failed: %v", mErr)
	}
	if err := backend.cb.OnMessage(ctx, reply53, false); err != nil {
		t.Fatalf("OnMessage reply 53: %v", err)
	}

	convBefore, _, _ := st.GetConversation(ctx, forumID)
	t42Before, _, _ := st.GetTopic(ctx, forumID, "topic:42")
	if convBefore.UnreadCount != 1 || t42Before.UnreadCount != 1 {
		t.Fatalf("initial unread = (parent=%d topic42=%d), want (1, 1)", convBefore.UnreadCount, t42Before.UnreadCount)
	}

	// Delete empty topic 52's creation anchor -> parent forum unread AND topic 42 unread MUST stay 1!
	if err := backend.cb.OnDeleteChannel(ctx, forumID, []int64{52}); err != nil {
		t.Fatalf("OnDeleteChannel(52): %v", err)
	}
	convAfter52, _, _ := st.GetConversation(ctx, forumID)
	t42After52, _, _ := st.GetTopic(ctx, forumID, "topic:42")
	if convAfter52.UnreadCount != 1 || t42After52.UnreadCount != 1 {
		t.Fatalf("M12 R2 violation: deleting topic 52 anchor changed unread to (parent=%d topic42=%d), want (1, 1)",
			convAfter52.UnreadCount, t42After52.UnreadCount)
	}

	// Delete topic 42's own creation anchor -> visible unread reply 53 MUST keep unread=1 on both topic 42 and parent!
	if err := backend.cb.OnDeleteChannel(ctx, forumID, []int64{42}); err != nil {
		t.Fatalf("OnDeleteChannel(42): %v", err)
	}
	convAfter42, _, _ := st.GetConversation(ctx, forumID)
	t42After42, _, _ := st.GetTopic(ctx, forumID, "topic:42")
	if convAfter42.UnreadCount != 1 || t42After42.UnreadCount != 1 {
		t.Fatalf("M12 R2 violation: deleting topic 42 anchor changed unread to (parent=%d topic42=%d), want (1, 1)",
			convAfter42.UnreadCount, t42After42.UnreadCount)
	}
}

// TestWave1bReviewM6R3ParentAndTopicBothRefetchTwoRPCsEach verifies R3 M6 (P1):
// When BOTH parent forum dialog AND topic 42 return stale Top=99 (< local 100) during session.mark_read,
// single-flight reconciliation executes EXACTLY 2 topic RPCs and EXACTLY 2 parent RPCs (never 3!),
// regardless of whether parent finishes before topic or vice versa, and NEVER triggers a 3rd parent RPC!
func TestWave1bReviewM6R3ParentAndTopicBothRefetchTwoRPCsEach(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	runOrder := func(t *testing.T, waitParentBeforeSecondTopic bool) {
		t.Helper()
		forumID := "-100996301"
		var topicFetches atomic.Int32
		var parentFetches atomic.Int32
		var parent3rdHit atomic.Bool
		parentDoneCh := make(chan struct{})
		var parentDoneOnce sync.Once

		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchPeerDialogReadStateFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerDialogReadState, error) {
				n := parentFetches.Add(1)
				if n <= 2 {
					if n == 2 {
						defer parentDoneOnce.Do(func() { close(parentDoneCh) })
					}
					return mtproto.PeerDialogReadState{
						SessionID: forumID, TopMessage: 99, ReadInboxMaxID: 95, UnreadCount: 4,
					}, nil
				}
				parent3rdHit.Store(true)
				return mtproto.PeerDialogReadState{}, errors.New("3rd parent RPC MUST NOT be called")
			},
			fetchForumTopicsByIDFn: func(_ context.Context, _ tgid.Peer, _ []int) ([]mtproto.ForumTopicReadState, error) {
				n := topicFetches.Add(1)
				if waitParentBeforeSecondTopic && n == 2 {
					select {
					case <-parentDoneCh:
					case <-time.After(2 * time.Second):
					}
				}
				if n <= 2 {
					return []mtproto.ForumTopicReadState{{
						SessionID: forumID, SubsessionID: "topic:42", TopicID: 42,
						TopMessage: 99, ReadInboxMaxID: 95, UnreadCount: 4,
					}}, nil
				}
				return nil, errors.New("3rd topic RPC MUST NOT be called")
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 996301, Title: "Forum M6 R3",
			IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10,
		})
		_ = st.UpsertTopic(ctx, store.TopicRecord{
			SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
			LastReplyMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10, ReplyCount: 10,
		})
		markThreadCovered(t, st, forumID, 42, 1, store.MaxHistoryMsgID, true)
		_, _ = st.InsertHole(ctx, forumID, 42, 91, 94, true)

		code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
			"sessionID": forumID, "subsessionID": "topic:42", "maxMessageID": "95",
		})
		if code != http.StatusOK {
			t.Fatalf("mark_read = (%d, %s)", code, body)
		}
		waitPR2bCondition(t, 3*time.Second, func() bool {
			conv, _, _ := st.GetConversation(ctx, forumID)
			t42, _, _ := st.GetTopic(ctx, forumID, "topic:42")
			return conv.UnreadCount == 4 && t42.UnreadCount == 4
		}, "both parent and topic adopt unread=4")
		time.Sleep(350 * time.Millisecond)
		if parent3rdHit.Load() || parentFetches.Load() != 2 || topicFetches.Load() != 2 {
			t.Fatalf("M6 R3 violation: parentFetches=%d topicFetches=%d parent3rdHit=%v, want (2, 2, false)",
				parentFetches.Load(), topicFetches.Load(), parent3rdHit.Load())
		}
	}

	t.Run("default_concurrent_order", func(t *testing.T) { runOrder(t, false) })
	t.Run("parent_finishes_before_second_topic_response", func(t *testing.T) { runOrder(t, true) })
}

// TestWave1bReviewM6R4ParentFailureBackoffRespectedByTopicReconcile verifies R4 M6 Interleaving 2:
// When the 2nd parent query fails (scheduling the 1s exponential backoff retry) and the topic query
// completes 120ms later, awaitOrRunScheduledDialog MUST NOT steal the backoff timer and fire early;
// the 3rd parent query MUST wait for the scheduled backoff delay and then converge to 4/4!
func TestWave1bReviewM6R4ParentFailureBackoffRespectedByTopicReconcile(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	forumID := "-100996402"

	var (
		parentFetches atomic.Int32
		topicFetches  atomic.Int32
		failAtNS      atomic.Int64
		retryAtNS     atomic.Int64
	)
	parentFailedCh := make(chan struct{})
	var parentFailedOnce sync.Once

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchPeerDialogReadStateFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerDialogReadState, error) {
			n := parentFetches.Add(1)
			switch n {
			case 1:
				return mtproto.PeerDialogReadState{
					SessionID: forumID, TopMessage: 99, ReadInboxMaxID: 95, UnreadCount: 4,
				}, nil
			case 2:
				failAtNS.Store(time.Now().UnixNano())
				parentFailedOnce.Do(func() { close(parentFailedCh) })
				return mtproto.PeerDialogReadState{}, errors.New("transient parent 2nd query failure")
			default:
				retryAtNS.CompareAndSwap(0, time.Now().UnixNano())
				return mtproto.PeerDialogReadState{
					SessionID: forumID, TopMessage: 99, ReadInboxMaxID: 95, UnreadCount: 4,
				}, nil
			}
		},
		fetchForumTopicsByIDFn: func(_ context.Context, _ tgid.Peer, _ []int) ([]mtproto.ForumTopicReadState, error) {
			n := topicFetches.Add(1)
			if n == 2 {
				// Wait for 2nd parent query to fail, then wait 120ms (exact Codex R4 repro!) before returning.
				select {
				case <-parentFailedCh:
				case <-time.After(2 * time.Second):
				}
				time.Sleep(120 * time.Millisecond)
			}
			return []mtproto.ForumTopicReadState{{
				SessionID: forumID, SubsessionID: "topic:42", TopicID: 42,
				TopMessage: 99, ReadInboxMaxID: 95, UnreadCount: 4,
			}}, nil
		},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 996402, Title: "Forum M6 R4 Backoff",
		IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10,
	})
	_ = st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Topic 42",
		LastReplyMsgID: 100, ReadInboxMaxID: 90, UnreadCount: 10, ReplyCount: 10,
	})
	markThreadCovered(t, st, forumID, 42, 1, store.MaxHistoryMsgID, true)
	_, _ = st.InsertHole(ctx, forumID, 42, 91, 94, true)

	code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID": forumID, "subsessionID": "topic:42", "maxMessageID": "95",
	})
	if code != http.StatusOK {
		t.Fatalf("mark_read = (%d, %s)", code, body)
	}

	waitPR2bCondition(t, 4*time.Second, func() bool {
		conv, _, _ := st.GetConversation(ctx, forumID)
		t42, _, _ := st.GetTopic(ctx, forumID, "topic:42")
		return conv.UnreadCount == 4 && t42.UnreadCount == 4 && retryAtNS.Load() > 0
	}, "M6 R4 parent retries after backoff and both converge to 4/4")

	elapsed := time.Duration(retryAtNS.Load() - failAtNS.Load())
	if elapsed < 800*time.Millisecond {
		t.Fatalf("M6 R4 violation: topic reconcile stole failure backoff timer! retry fired after only %v (want >= 800ms)", elapsed)
	}
	if parentFetches.Load() != 3 || topicFetches.Load() != 2 {
		t.Fatalf("M6 R4 fetch counts = (parent=%d topic=%d), want (3, 2)", parentFetches.Load(), topicFetches.Load())
	}
}

// TestWave1bReviewM11R3UpgradedDBTopicListShowsBackfilledReplyCount verifies R3 M11 (P1):
// Opening an existing v4 DB that lacked topics.local_reply_count (with reply_count=5 and 10 stored
// visible non-anchor replies, plus another topic with higher summary reply_count=20 and 2 local replies)
// MUST backfill local_reply_count AND raise reply_count=10 while preserving summary reply_count=20!
func TestWave1bReviewM11R3UpgradedDBTopicListShowsBackfilledReplyCount(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()
	forumID := "-100991103"
	dbPath := filepath.Join(t.TempDir(), "upgrade-m11-r3.db")

	// 1. Seed a file DB with 10 visible replies in topic:42 (reply_count=5) and 2 replies in topic:50 (reply_count=20),
	// then drop local_reply_count to simulate opening a pre-local_reply_count DB!
	st1, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open #1: %v", err)
	}
	_, _ = st1.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 991103, Title: "Upgrade M11",
		IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 100,
	})
	_ = st1.SetConversationTopicsSyncedAt(ctx, forumID, now.UnixMilli())
	_ = st1.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Under-reported Topic",
		LastReplyMsgID: 100, ReplyCount: 5,
	})
	_ = st1.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:50", AnchorMsgID: 50, Title: "Summary-higher Topic",
		LastReplyMsgID: 200, ReplyCount: 20,
	})
	for id := int64(91); id <= 100; id++ {
		_, _, _ = st1.UpsertMessage(ctx, store.MessageRecord{
			SessionID: forumID, SubsessionID: "topic:42", MsgID: id, IsChannelBox: true,
			SenderID: "1001", SenderName: "Bob", TimestampMS: ts + id*1000,
			MsgType: model.MessageTypeText, Visible: true, Content: fmt.Sprintf("r-%d", id),
		})
	}
	for id := int64(199); id <= 200; id++ {
		_, _, _ = st1.UpsertMessage(ctx, store.MessageRecord{
			SessionID: forumID, SubsessionID: "topic:50", MsgID: id, IsChannelBox: true,
			SenderID: "1001", SenderName: "Bob", TimestampMS: ts + id*1000,
			MsgType: model.MessageTypeText, Visible: true, Content: fmt.Sprintf("s-%d", id),
		})
	}
	// Drop local_reply_count column so re-opening triggers the exact R3 migration path!
	if _, err := st1.DB().ExecContext(ctx, `ALTER TABLE topics DROP COLUMN local_reply_count`); err != nil {
		t.Fatalf("DROP COLUMN local_reply_count: %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("st1.Close: %v", err)
	}

	// 2. Re-open with Store.Open -> migration backfills local_reply_count AND raises reply_count to MAX!
	st2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open #2: %v", err)
	}
	defer func() { _ = st2.Close() }()

	t42, ok, _ := st2.GetTopic(ctx, forumID, "topic:42")
	if !ok || t42.LocalReplyCount != 10 || t42.ReplyCount != 10 {
		t.Fatalf("M11 R3 topic:42 after migration = (local=%d reply=%d), want (10, 10)", t42.LocalReplyCount, t42.ReplyCount)
	}
	t50, ok, _ := st2.GetTopic(ctx, forumID, "topic:50")
	if !ok || t50.LocalReplyCount != 2 || t50.ReplyCount != 20 {
		t.Fatalf("M11 R3 topic:50 after migration = (local=%d reply=%d), want (2, 20 — preserve higher summary)", t50.LocalReplyCount, t50.ReplyCount)
	}

	// 3. Ordinary topic.list (refresh=false) immediately displays 10 and 20!
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	mgr, err := media.NewManager(media.Options{ServiceCtx: ctx, Store: st2, MediaDir: filepath.Join(t.TempDir(), "media")})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	morningSrv, _ := startCaptureMorningServer(t)
	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID: "acct-m11-r3", MorningURL: morningSrv.URL, MorningKey: "test-key",
		Store: st2, Media: mgr, Backend: backend, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	defer svc.StopBackground()

	code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": forumID})
	if code != http.StatusOK {
		t.Fatalf("topic.list = (%d, %s)", code, body)
	}
	type respT struct {
		Items []struct {
			SubsessionID string `json:"subsessionID"`
			ReplyCount   int    `json:"replyCount"`
		} `json:"items"`
	}
	got := map[string]int{}
	for _, it := range decodeToolData[respT](t, body).Items {
		got[it.SubsessionID] = it.ReplyCount
	}
	if got["topic:42"] != 10 || got["topic:50"] != 20 {
		t.Fatalf("M11 R3 topic.list replyCounts = %+v, want topic:42=10 topic:50=20", got)
	}
}
