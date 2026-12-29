package channel_test

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/rs/zerolog"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

type readInboxEventPayload struct {
	SessionID           string   `json:"sessionID"`
	SubsessionID        *string  `json:"subsessionID"`
	Changed             []string `json:"changed"`
	ReadInboxMaxID      *int64   `json:"readInboxMaxID"`
	UnreadCount         *int     `json:"unreadCount"`
	TopicReadInboxMaxID *int64   `json:"topicReadInboxMaxID"`
	TopicUnreadCount    *int     `json:"topicUnreadCount"`
}

func collectReadInboxEvents(getEvents func() []model.Event, sessionID string) []readInboxEventPayload {
	var out []readInboxEventPayload
	for _, ev := range getEvents() {
		if ev.Type != contract.EventSessionStateUpdated {
			continue
		}
		var p readInboxEventPayload
		if err := json.Unmarshal(ev.Data, &p); err != nil {
			continue
		}
		if sessionID != "" && p.SessionID != sessionID {
			continue
		}
		for _, c := range p.Changed {
			if c == "read_inbox" {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

func assertNoTopic1LeakedInEvents(t *testing.T, getEvents func() []model.Event) {
	t.Helper()
	for _, ev := range getEvents() {
		if ev.Type == "subsession.updated" {
			var sub model.Subsession
			if err := json.Unmarshal(ev.Data, &sub); err == nil {
				if sub.ID == store.GeneralTopicSubsessionID || sub.ID == "" {
					t.Fatalf("leaked internal/empty subsession.updated event: %+v", sub)
				}
			}
		}
		if ev.Type == contract.EventSessionStateUpdated {
			var p readInboxEventPayload
			if err := json.Unmarshal(ev.Data, &p); err == nil && p.SubsessionID != nil && *p.SubsessionID == store.GeneralTopicSubsessionID {
				t.Fatalf("leaked topic:1 in session_state.updated event: %s", string(ev.Data))
			}
		}
	}
}

func TestV21CrossBoundaryContractMarkReadLastMsgIDAndGeneralMapping(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)
	ts := now.Add(-2 * time.Minute).UnixMilli()
	dmID := "200101"
	forumID := "-1009944001"

	var (
		dmRead, dmUnread   int64 = 100, 2
		genRead, genUnread int64 = 200, 2
		forumConvUnread    int64 = 4
	)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchPeerDialogReadStateFn: func(_ context.Context, peer tgid.Peer) (mtproto.PeerDialogReadState, error) {
			if peer.SessionID() == dmID {
				return mtproto.PeerDialogReadState{
					SessionID: dmID, ReadInboxMaxID: dmRead, UnreadCount: int(dmUnread), TopMessage: 102,
				}, nil
			}
			return mtproto.PeerDialogReadState{
				SessionID: forumID, ReadInboxMaxID: 50, UnreadCount: int(forumConvUnread), TopMessage: 206,
			}, nil
		},
		fetchForumTopicsByIDFn: func(_ context.Context, peer tgid.Peer, topicIDs []int) ([]mtproto.ForumTopicReadState, error) {
			return []mtproto.ForumTopicReadState{{
				SessionID: forumID, TopicID: 1, SubsessionID: store.GeneralTopicSubsessionID,
				ReadInboxMaxID: genRead, UnreadCount: int(genUnread), TopMessage: 203,
			}}, nil
		},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	// Seed DM and Forum with General topic:1 and named topic:50.
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 200101, Title: "Synth DM",
		UnreadCount: 2, ReadInboxMaxID: 100, LastMsgID: 102, CanPost: true,
	}); err != nil {
		t.Fatalf("seed dm: %v", err)
	}
	for id := int64(101); id <= 102; id++ {
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: dmID, MsgID: id, SenderID: dmID, SenderName: "Synth DM",
			TimestampMS: ts + id*1000, MsgType: model.MessageTypeText, Visible: true, Content: "dm",
		}); err != nil {
			t.Fatalf("seed dm msg %d: %v", id, err)
		}
	}

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 9944001, Title: "Synth Forum",
		IsForum: true, UnreadCount: 4, ReadInboxMaxID: 50, LastMsgID: 206, CanPost: true,
	}); err != nil {
		t.Fatalf("seed forum: %v", err)
	}
	if err := st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: store.GeneralTopicSubsessionID, AnchorMsgID: 1, Title: "General",
		UnreadCount: 2, ReadInboxMaxID: 200, LastReplyMsgID: 203,
	}); err != nil {
		t.Fatalf("seed general topic:1: %v", err)
	}
	if err := st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:50", AnchorMsgID: 50, Title: "Topic 50",
		UnreadCount: 2, ReadInboxMaxID: 200, LastReplyMsgID: 204,
	}); err != nil {
		t.Fatalf("seed topic:50: %v", err)
	}
	// Seed General msgs (201, 203) and topic:50 msgs (202, 204, PLUS newer local msg 206 > LastReplyMsgID=204!).
	for _, m := range []struct {
		id  int64
		sub string
	}{
		{201, ""},
		{202, "topic:50"},
		{203, ""},
		{204, "topic:50"},
		{206, "topic:50"},
	} {
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: forumID, MsgID: m.id, IsChannelBox: true, SubsessionID: m.sub,
			SenderID: "200101", SenderName: "Bob", TimestampMS: ts + m.id*1000,
			MsgType: model.MessageTypeText, Visible: true, Content: "forum msg",
		}); err != nil {
			t.Fatalf("seed forum msg %d: %v", m.id, err)
		}
	}

	// 1. session.get exposes lastMsgID in payload.telegram.
	code, body := callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": dmID})
	if code != http.StatusOK {
		t.Fatalf("session.get(dm) = (%d, %s)", code, body)
	}
	sp := decodeSessionTelegramPayload(t, decodeToolData[model.Session](t, body))
	if sp.LastMsgID != 102 {
		t.Fatalf("SessionPayload.LastMsgID = %d, want 102", sp.LastMsgID)
	}

	// 2. topic.list maps internal "topic:1" -> external subsessionID: "" (anchorMessageID: "1").
	code, body = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": forumID})
	if code != http.StatusOK {
		t.Fatalf("topic.list = (%d, %s)", code, body)
	}
	type topicListResp struct {
		Items []struct {
			SubsessionID    string `json:"subsessionID"`
			AnchorMessageID string `json:"anchorMessageID"`
			Title           string `json:"title"`
			UnreadCount     int    `json:"unreadCount"`
			ReadInboxMaxID  int64  `json:"readInboxMaxID"`
		} `json:"items"`
	}
	tl := decodeToolData[topicListResp](t, body)
	var sawGeneral, sawTopic50 bool
	for _, it := range tl.Items {
		if it.SubsessionID == store.GeneralTopicSubsessionID {
			t.Fatalf("topic.list leaked internal topic:1: %+v", it)
		}
		if it.AnchorMessageID == "1" {
			sawGeneral = true
			if it.SubsessionID != "" || it.UnreadCount != 2 || it.ReadInboxMaxID != 200 {
				t.Fatalf("General item in topic.list = %+v, want subsessionID='' unread=2 readInbox=200", it)
			}
		}
		if it.SubsessionID == "topic:50" {
			sawTopic50 = true
		}
	}
	if !sawGeneral || !sawTopic50 {
		t.Fatalf("topic.list missing general=%v or topic:50=%v: %+v", sawGeneral, sawTopic50, tl.Items)
	}

	// 3. subsession.get rejects internal "topic:1".
	code, _ = callUserToolJSON(t, svc.Service(), model.ToolSubsessionGet, map[string]any{
		"sessionID":    forumID,
		"subsessionID": store.GeneralTopicSubsessionID,
	})
	if code != http.StatusNotFound {
		t.Fatalf("subsession.get(topic:1) = %d, want 404", code)
	}

	// 4. Non-forum session.mark_read returns structured response & emits event ONLY on change.
	dmRead, dmUnread = 101, 1
	code, body = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    dmID,
		"maxMessageID": "101",
	})
	if code != http.StatusOK {
		t.Fatalf("dm mark_read(101) = (%d, %s)", code, body)
	}
	type markReadResp struct {
		OK                  bool   `json:"ok"`
		ReadInboxMaxID      int64  `json:"readInboxMaxID"`
		UnreadCount         int    `json:"unreadCount"`
		TopicReadInboxMaxID *int64 `json:"topicReadInboxMaxID"`
		TopicUnreadCount    *int   `json:"topicUnreadCount"`
	}
	dmRes := decodeToolData[markReadResp](t, body)
	if !dmRes.OK || dmRes.ReadInboxMaxID != 101 || dmRes.UnreadCount != 1 || dmRes.TopicReadInboxMaxID != nil || dmRes.TopicUnreadCount != nil {
		t.Fatalf("dm mark_read resp = %+v, want ok=true (101, 1) without topic fields", dmRes)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return len(collectReadInboxEvents(getEvents, dmID)) == 1
	}, "dm read_inbox event")
	evDM := collectReadInboxEvents(getEvents, dmID)[0]
	if evDM.ReadInboxMaxID == nil || *evDM.ReadInboxMaxID != 101 || evDM.UnreadCount == nil || *evDM.UnreadCount != 1 || evDM.TopicReadInboxMaxID != nil {
		t.Fatalf("dm read_inbox event payload = %+v", evDM)
	}

	// Repeat mark_read(101) -> no change -> NO duplicate event!
	code, _ = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    dmID,
		"maxMessageID": "101",
	})
	if code != http.StatusOK {
		t.Fatalf("repeat dm mark_read(101) code = %d", code)
	}
	if n := len(collectReadInboxEvents(getEvents, dmID)); n != 1 {
		t.Fatalf("duplicate dm read_inbox event emitted: count=%d, want 1", n)
	}

	// 5. Forum General session.mark_read (subsessionID: "") calls MarkTopicRead(topMsgID=1, maxID=203),
	// returns topicReadInboxMaxID/topicUnreadCount, emits event with subsessionID="" (NEVER "topic:1").
	genRead, genUnread, forumConvUnread = 203, 0, 2
	code, body = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    forumID,
		"maxMessageID": "203",
	})
	if code != http.StatusOK {
		t.Fatalf("forum General mark_read(203) = (%d, %s)", code, body)
	}
	backend.mu.RLock()
	gotTopID, gotMaxID := backend.markedTopicReadTopID, backend.markedTopicReadMaxID
	backend.mu.RUnlock()
	if backend.markTopicReadCalls.Load() != 1 || gotTopID != 1 || gotMaxID != 203 {
		t.Fatalf("MarkTopicRead for General = (calls=%d, topID=%d, maxID=%d), want (1, 1, 203)", backend.markTopicReadCalls.Load(), gotTopID, gotMaxID)
	}
	genRes := decodeToolData[markReadResp](t, body)
	if !genRes.OK || genRes.ReadInboxMaxID != 50 || genRes.UnreadCount != 2 ||
		genRes.TopicReadInboxMaxID == nil || *genRes.TopicReadInboxMaxID != 203 ||
		genRes.TopicUnreadCount == nil || *genRes.TopicUnreadCount != 0 {
		t.Fatalf("forum General mark_read resp = %+v, want conv=(50,2) topic=(203,0)", genRes)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return len(collectReadInboxEvents(getEvents, forumID)) == 1
	}, "forum General read_inbox event")
	evGen := collectReadInboxEvents(getEvents, forumID)[0]
	if evGen.SubsessionID == nil || *evGen.SubsessionID != "" ||
		evGen.TopicReadInboxMaxID == nil || *evGen.TopicReadInboxMaxID != 203 ||
		evGen.TopicUnreadCount == nil || *evGen.TopicUnreadCount != 0 ||
		evGen.ReadInboxMaxID == nil || *evGen.ReadInboxMaxID != 50 ||
		evGen.UnreadCount == nil || *evGen.UnreadCount != 2 {
		t.Fatalf("forum General read_inbox event = %+v", evGen)
	}

	// 6. Named topic:50 allows maxMessageID=206 (stored locally > LastReplyMsgID=204), rejects 207!
	code, _ = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    forumID,
		"subsessionID": "topic:50",
		"maxMessageID": "207",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("topic:50 maxMessageID=207 (> local max 206) = %d, want 400", code)
	}
	forumConvUnread = 0
	code, body = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    forumID,
		"subsessionID": "topic:50",
		"maxMessageID": "206",
	})
	if code != http.StatusOK {
		t.Fatalf("topic:50 maxMessageID=206 (<= local max 206) = (%d, %s)", code, body)
	}
	t50Res := decodeToolData[markReadResp](t, body)
	if t50Res.TopicReadInboxMaxID == nil || *t50Res.TopicReadInboxMaxID != 206 || t50Res.TopicUnreadCount == nil || *t50Res.TopicUnreadCount != 0 || t50Res.UnreadCount != 0 {
		t.Fatalf("topic:50 mark_read(206) resp = %+v", t50Res)
	}
	assertNoTopic1LeakedInEvents(t, getEvents)
}

func TestV21LiveIncomingUnreadIncrementNonForumAndForumGeneral(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	ts := now.Add(-1 * time.Minute).UnixMilli()
	dmID := "200201"
	forumID := "-1009955001"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	st, _, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	// 1. Brand-new non-forum DM incoming message -> unread=1, mentions=1.
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 200201, Title: "New Peer", LastMsgPreview: "hi"},
		Message: store.MessageRecord{
			SessionID: dmID, MsgID: 10, SenderID: dmID, SenderName: "New Peer", IsMentionSelf: true,
			TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "@alice hi",
		},
	}, false); err != nil {
		t.Fatalf("OnMessage new dm: %v", err)
	}
	dm, _, _ := st.GetConversation(ctx, dmID)
	if dm.UnreadCount != 1 || dm.UnreadMentionsCount != 1 {
		t.Fatalf("brand-new dm unread = (%d, %d), want (1, 1)", dm.UnreadCount, dm.UnreadMentionsCount)
	}

	// Self message (msg 11), edit (msg 10), old replay (msg 9 <= LastMsgID 10) -> NO increment!
	for _, tc := range []struct {
		id     int64
		isSelf bool
		isEdit bool
	}{
		{11, true, false},
		{10, false, true},
		{9, false, false},
	} {
		if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
			Conversation: store.ConversationRecord{SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 200201, Title: "New Peer", LastMsgPreview: "x"},
			Message: store.MessageRecord{
				SessionID: dmID, MsgID: tc.id, SenderID: dmID, SenderName: "New Peer", IsSelf: tc.isSelf,
				TimestampMS: ts + tc.id*1000, MsgType: model.MessageTypeText, Visible: true, Content: "x",
			},
		}, tc.isEdit); err != nil {
			t.Fatalf("OnMessage(%+v): %v", tc, err)
		}
	}
	dm, _, _ = st.GetConversation(ctx, dmID)
	if dm.UnreadCount != 1 || dm.UnreadMentionsCount != 1 {
		t.Fatalf("after self/edit/old replay: unread=(%d,%d), want (1, 1)", dm.UnreadCount, dm.UnreadMentionsCount)
	}

	// Strictly newer incoming non-self message (msg 12 > LastMsgID 11 && > ReadInboxMaxID 0) -> unread=2.
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 200201, Title: "New Peer", LastMsgPreview: "next"},
		Message: store.MessageRecord{
			SessionID: dmID, MsgID: 12, SenderID: dmID, SenderName: "New Peer",
			TimestampMS: ts + 12000, MsgType: model.MessageTypeText, Visible: true, Content: "next",
		},
	}, false); err != nil {
		t.Fatalf("OnMessage msg 12: %v", err)
	}
	dm, _, _ = st.GetConversation(ctx, dmID)
	if dm.UnreadCount != 2 || dm.UnreadMentionsCount != 1 {
		t.Fatalf("after msg 12: unread=(%d,%d), want (2, 1)", dm.UnreadCount, dm.UnreadMentionsCount)
	}

	// 2. Forum conversation: live incoming messages in General (SubsessionID="") AND named topic:50.
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 9955001, Title: "Live Forum",
		IsForum: true, ReadInboxMaxID: 50, UnreadCount: 0, LastMsgID: 100, CanPost: true,
	}); err != nil {
		t.Fatalf("seed forum: %v", err)
	}
	if err := st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:50", AnchorMsgID: 50, Title: "Dev",
		ReadInboxMaxID: 100, UnreadCount: 0, LastReplyMsgID: 100,
	}); err != nil {
		t.Fatalf("seed topic:50: %v", err)
	}

	// Live incoming General message (msg 101, SubsessionID="") -> creates topic:1 with unread=1 AND parent conv unread=1, mentions=1!
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 9955001, Title: "Live Forum", IsForum: true, LastMsgPreview: "gen msg"},
		Message: store.MessageRecord{
			SessionID: forumID, MsgID: 101, IsChannelBox: true, SubsessionID: "", SenderID: "200201", SenderName: "Bob",
			IsMentionSelf: true, TimestampMS: ts + 101000, MsgType: model.MessageTypeText, Visible: true, Content: "@alice general",
		},
	}, false); err != nil {
		t.Fatalf("OnMessage forum general 101: %v", err)
	}
	// Live incoming topic:50 message (msg 102) -> topic:50 unread=1 AND parent conv unread=2!
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 9955001, Title: "Live Forum", IsForum: true, LastMsgPreview: "t50 msg"},
		Message: store.MessageRecord{
			SessionID: forumID, MsgID: 102, IsChannelBox: true, SubsessionID: "topic:50", SenderID: "200201", SenderName: "Bob",
			TimestampMS: ts + 102000, MsgType: model.MessageTypeText, Visible: true, Content: "topic 50",
		},
	}, false); err != nil {
		t.Fatalf("OnMessage forum topic:50 102: %v", err)
	}

	forum, _, _ := st.GetConversation(ctx, forumID)
	tGen, okGen, _ := st.GetTopic(ctx, forumID, store.GeneralTopicSubsessionID)
	t50, _, _ := st.GetTopic(ctx, forumID, "topic:50")
	if !okGen || tGen.UnreadCount != 1 || t50.UnreadCount != 1 || forum.UnreadCount != 2 || forum.UnreadMentionsCount != 1 {
		t.Fatalf("forum live incoming mismatch: okGen=%v genUnread=%d t50Unread=%d conv=(%d,%d)",
			okGen, tGen.UnreadCount, t50.UnreadCount, forum.UnreadCount, forum.UnreadMentionsCount)
	}
	assertNoTopic1LeakedInEvents(t, getEvents)
}

func TestV21InboundOnReadInboxEndToEnd(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	ts := now.Add(-2 * time.Minute).UnixMilli()
	dmID := "200301"
	forumID := "-1009966001"

	var (
		reconcileMu    sync.Mutex
		srvForumUnread       = 1
		srvT60Read     int64 = 202
		srvT60Unread         = 0
		srvGenRead     int64 = 203
		srvGenUnread         = 0
	)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchPeerDialogReadStateFn: func(_ context.Context, peer tgid.Peer) (mtproto.PeerDialogReadState, error) {
			reconcileMu.Lock()
			u := srvForumUnread
			reconcileMu.Unlock()
			return mtproto.PeerDialogReadState{
				SessionID: peer.SessionID(), ReadInboxMaxID: 50, UnreadCount: u, TopMessage: 203,
			}, nil
		},
		fetchForumTopicsByIDFn: func(_ context.Context, peer tgid.Peer, topicIDs []int) ([]mtproto.ForumTopicReadState, error) {
			reconcileMu.Lock()
			defer reconcileMu.Unlock()
			var out []mtproto.ForumTopicReadState
			for _, tid := range topicIDs {
				if tid == 60 {
					out = append(out, mtproto.ForumTopicReadState{
						SessionID: forumID, TopicID: 60, SubsessionID: "topic:60",
						ReadInboxMaxID: srvT60Read, UnreadCount: srvT60Unread, TopMessage: 202,
					})
				} else if tid == 1 {
					out = append(out, mtproto.ForumTopicReadState{
						SessionID: forumID, TopicID: 1, SubsessionID: store.GeneralTopicSubsessionID,
						ReadInboxMaxID: srvGenRead, UnreadCount: srvGenUnread, TopMessage: 203,
					})
				}
			}
			return out, nil
		},
	}
	st, _, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 200301, Title: "Sync Peer",
		ReadInboxMaxID: 100, UnreadCount: 3, LastMsgID: 103,
	}); err != nil {
		t.Fatalf("seed dm: %v", err)
	}
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 9966001, Title: "Sync Forum",
		IsForum: true, ReadInboxMaxID: 50, UnreadCount: 3, LastMsgID: 203,
	}); err != nil {
		t.Fatalf("seed forum: %v", err)
	}
	if err := st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:60", AnchorMsgID: 60, Title: "Topic 60",
		ReadInboxMaxID: 200, UnreadCount: 2, LastReplyMsgID: 202,
	}); err != nil {
		t.Fatalf("seed topic:60: %v", err)
	}
	for id := int64(201); id <= 202; id++ {
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: forumID, MsgID: id, IsChannelBox: true, SubsessionID: "topic:60",
			SenderID: dmID, SenderName: "Bob", TimestampMS: ts + id*1000, MsgType: model.MessageTypeText, Visible: true, Content: "m",
		}); err != nil {
			t.Fatalf("seed msg %d: %v", id, err)
		}
	}

	// 1. Unknown session -> returns nil, emits no event.
	if err := backend.cb.OnReadInbox(ctx, mtproto.ReadInboxUpdate{
		SessionID: "999888", MaxID: 50, HasStillUnread: true, StillUnreadCount: 0,
	}); err != nil {
		t.Fatalf("unknown session returned error: %v", err)
	}

	// 2. Unknown discussion thread (channel comment thread TopMsgID=999) -> returns nil, emits no event!
	if err := backend.cb.OnReadInbox(ctx, mtproto.ReadInboxUpdate{
		SessionID: forumID, TopMsgID: 999, MaxID: 500, HasStillUnread: false,
	}); err != nil {
		t.Fatalf("unknown discussion thread returned error: %v", err)
	}

	// 3. Conversation-level UpdateReadHistoryInbox caught up -> adopts stillUnread=0 and emits event.
	if err := backend.cb.OnReadInbox(ctx, mtproto.ReadInboxUpdate{
		SessionID: dmID, MaxID: 103, HasStillUnread: true, StillUnreadCount: 0,
	}); err != nil {
		t.Fatalf("OnReadInbox(dm): %v", err)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return len(collectReadInboxEvents(getEvents, dmID)) == 1
	}, "dm inbound read_inbox event")

	// 4. Forum discussion UpdateReadChannelDiscussionInbox for topic:60 -> updates topic:60 & parent unread, leaves conv.ReadInboxMaxID=50!
	if err := backend.cb.OnReadInbox(ctx, mtproto.ReadInboxUpdate{
		SessionID: forumID, TopMsgID: 60, MaxID: 202, HasStillUnread: false,
	}); err != nil {
		t.Fatalf("OnReadInbox(forum topic:60): %v", err)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		evs := collectReadInboxEvents(getEvents, forumID)
		for _, ev := range evs {
			if ev.SubsessionID != nil && *ev.SubsessionID == "topic:60" &&
				ev.TopicReadInboxMaxID != nil && *ev.TopicReadInboxMaxID == 202 &&
				ev.TopicUnreadCount != nil && *ev.TopicUnreadCount == 0 &&
				ev.UnreadCount != nil && *ev.UnreadCount == 1 {
				return true
			}
		}
		return false
	}, "forum topic:60 server-reconciled read_inbox event")

	// 5. Forum General UpdateReadChannelDiscussionInbox (TopMsgID=1) -> reconciles General & parent conv, emits subsessionID="" (NEVER "topic:1")!
	reconcileMu.Lock()
	srvForumUnread = 0
	reconcileMu.Unlock()
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: forumID, MsgID: 203, IsChannelBox: true, SubsessionID: "",
		SenderID: dmID, SenderName: "Bob", TimestampMS: ts + 203000, MsgType: model.MessageTypeText, Visible: true, Content: "gen",
	}); err != nil {
		t.Fatalf("seed gen msg 203: %v", err)
	}
	if err := backend.cb.OnReadInbox(ctx, mtproto.ReadInboxUpdate{
		SessionID: forumID, TopMsgID: 1, MaxID: 203, HasStillUnread: false,
	}); err != nil {
		t.Fatalf("OnReadInbox(forum General): %v", err)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		evs := collectReadInboxEvents(getEvents, forumID)
		for _, ev := range evs {
			if ev.SubsessionID != nil && *ev.SubsessionID == "" &&
				ev.TopicReadInboxMaxID != nil && *ev.TopicReadInboxMaxID == 203 &&
				ev.TopicUnreadCount != nil && *ev.TopicUnreadCount == 0 &&
				ev.UnreadCount != nil && *ev.UnreadCount == 0 {
				return true
			}
		}
		return false
	}, "forum General server-reconciled read_inbox event")
	assertNoTopic1LeakedInEvents(t, getEvents)
}

// M1: Forum old-delta OnMessage (msgID <= preTxConv.LastMsgID) MUST evaluate parent conversation
// unread/mention increment independently of shouldIncTopicUnread for BOTH General and named topics.
func TestV21ForumOldDeltaDoesNotIncrementParentUnreadOrMentionsM1(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	ts := now.Add(-1 * time.Minute).UnixMilli()

	cases := []struct {
		name         string
		topicKey     string
		anchorMsgID  int64
		msgSubID     string
		topicTitle   string
		forumTGID    int64
		forumSession string
	}{
		{
			name:         "general_topic",
			topicKey:     store.GeneralTopicSubsessionID,
			anchorMsgID:  1,
			msgSubID:     "",
			topicTitle:   "General",
			forumTGID:    9971001,
			forumSession: "-1009971001",
		},
		{
			name:         "named_topic_50",
			topicKey:     "topic:50",
			anchorMsgID:  50,
			msgSubID:     "topic:50",
			topicTitle:   "Topic 50",
			forumTGID:    9971002,
			forumSession: "-1009971002",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &fakeUserBackend{
				self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
				state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			}
			st, _, _ := setupPR2bHarness(t, backend, func() time.Time { return now })

			if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
				SessionID:           tc.forumSession,
				ChatType:            contract.ChatTypeSupergroup,
				TGID:                tc.forumTGID,
				Title:               "M1 Forum",
				IsForum:             true,
				LastMsgID:           105,
				ReadInboxMaxID:      100,
				UnreadCount:         2,
				UnreadMentionsCount: 0,
				CanPost:             true,
			}); err != nil {
				t.Fatalf("seed forum: %v", err)
			}
			if err := st.UpsertTopic(ctx, store.TopicRecord{
				SessionID:      tc.forumSession,
				SubsessionID:   tc.topicKey,
				AnchorMsgID:    tc.anchorMsgID,
				Title:          tc.topicTitle,
				LastReplyMsgID: 100,
				ReadInboxMaxID: 100,
				UnreadCount:    0,
			}); err != nil {
				t.Fatalf("seed topic %s: %v", tc.topicKey, err)
			}

			// First-time insert of old message 104 (<= parent LastMsgID 105) with mention.
			if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
				Conversation: store.ConversationRecord{
					SessionID:      tc.forumSession,
					ChatType:       contract.ChatTypeSupergroup,
					TGID:           tc.forumTGID,
					Title:          "M1 Forum",
					IsForum:        true,
					LastMsgPreview: "Bob: @alice old 104",
				},
				Message: store.MessageRecord{
					SessionID:     tc.forumSession,
					MsgID:         104,
					IsChannelBox:  true,
					SubsessionID:  tc.msgSubID,
					SenderID:      "200901",
					SenderName:    "Bob",
					IsMentionSelf: true,
					TimestampMS:   ts,
					MsgType:       model.MessageTypeText,
					Visible:       true,
					Content:       "@alice old 104",
				},
			}, false); err != nil {
				t.Fatalf("OnMessage(104): %v", err)
			}

			conv, _, _ := st.GetConversation(ctx, tc.forumSession)
			if conv.UnreadCount != 2 || conv.UnreadMentionsCount != 0 || conv.LastMsgID != 105 {
				t.Fatalf("M1 %s: parent conv = (unread=%d, mentions=%d, last=%d), want (2, 0, 105)",
					tc.name, conv.UnreadCount, conv.UnreadMentionsCount, conv.LastMsgID)
			}
		})
	}
}

// M3: Legacy DB missing General ("topic:1") row receives a new General message before mark_read:
// touchTopicActivity MUST initialize topic:1 from existing General messages & sibling balance
// without double-counting the new message, so mark_read zeroes both General and parent unread.
func TestV21MissingGeneralTopicRowInitializedBeforeIncomingMessageM3(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 17, 10, 0, 0, time.UTC)
	ts := now.Add(-1 * time.Minute).UnixMilli()
	forumID := "-1009973001"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchPeerDialogReadStateFn: func(_ context.Context, peer tgid.Peer) (mtproto.PeerDialogReadState, error) {
			return mtproto.PeerDialogReadState{
				SessionID: forumID, ReadInboxMaxID: 106, UnreadCount: 0, TopMessage: 106,
			}, nil
		},
		fetchForumTopicsByIDFn: func(_ context.Context, peer tgid.Peer, topicIDs []int) ([]mtproto.ForumTopicReadState, error) {
			return []mtproto.ForumTopicReadState{{
				SessionID: forumID, TopicID: 1, SubsessionID: store.GeneralTopicSubsessionID,
				ReadInboxMaxID: 106, UnreadCount: 0, TopMessage: 106,
			}}, nil
		},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:      forumID,
		ChatType:       contract.ChatTypeSupergroup,
		TGID:           9973001,
		Title:          "Legacy Forum",
		IsForum:        true,
		UnreadCount:    2,
		ReadInboxMaxID: 100,
		LastMsgID:      105,
		CanPost:        true,
	}); err != nil {
		t.Fatalf("seed forum: %v", err)
	}
	for _, id := range []int64{104, 105} {
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID:    forumID,
			MsgID:        id,
			IsChannelBox: true,
			SubsessionID: "",
			SenderID:     "200902",
			SenderName:   "Bob",
			TimestampMS:  ts + id*1000,
			MsgType:      model.MessageTypeText,
			Visible:      true,
			Content:      "existing general",
		}); err != nil {
			t.Fatalf("seed general msg %d: %v", id, err)
		}
	}

	// Confirm legacy state has no topic:1 row yet.
	if _, exists, _ := st.GetTopic(ctx, forumID, store.GeneralTopicSubsessionID); exists {
		t.Fatalf("expected no topic:1 row before OnMessage")
	}

	// Incoming General message 106 arrives before any mark_read.
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{
			SessionID:      forumID,
			ChatType:       contract.ChatTypeSupergroup,
			TGID:           9973001,
			Title:          "Legacy Forum",
			IsForum:        true,
			LastMsgPreview: "Bob: general 106",
		},
		Message: store.MessageRecord{
			SessionID:    forumID,
			MsgID:        106,
			IsChannelBox: true,
			SubsessionID: "",
			SenderID:     "200902",
			SenderName:   "Bob",
			TimestampMS:  ts + 106000,
			MsgType:      model.MessageTypeText,
			Visible:      true,
			Content:      "general 106",
		},
	}, false); err != nil {
		t.Fatalf("OnMessage(106): %v", err)
	}

	genBefore, okGen, _ := st.GetTopic(ctx, forumID, store.GeneralTopicSubsessionID)
	convBefore, _, _ := st.GetConversation(ctx, forumID)
	if !okGen || genBefore.UnreadCount != 1 || convBefore.UnreadCount != 3 {
		t.Fatalf("M3 after OnMessage(106): okGen=%v genUnread=%d convUnread=%d, want (true, 1, 3)",
			okGen, genBefore.UnreadCount, convBefore.UnreadCount)
	}

	// Now mark General read up to 106 -> BOTH topicUnreadCount and parent unreadCount MUST become 0!
	code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    forumID,
		"maxMessageID": "106",
	})
	if code != http.StatusOK {
		t.Fatalf("session.mark_read(106) = (%d, %s)", code, body)
	}
	type markReadResp struct {
		OK               bool `json:"ok"`
		UnreadCount      int  `json:"unreadCount"`
		TopicUnreadCount *int `json:"topicUnreadCount"`
	}
	resp := decodeToolData[markReadResp](t, body)
	if !resp.OK || resp.UnreadCount != 0 || resp.TopicUnreadCount == nil || *resp.TopicUnreadCount != 0 {
		t.Fatalf("M3 mark_read resp = %+v, want unreadCount=0 topicUnreadCount=0", resp)
	}
	convAfter, _, _ := st.GetConversation(ctx, forumID)
	genAfter, _, _ := st.GetTopic(ctx, forumID, store.GeneralTopicSubsessionID)
	if convAfter.UnreadCount != 0 || genAfter.UnreadCount != 0 {
		t.Fatalf("M3 DB after mark_read(106): convUnread=%d genUnread=%d, want (0, 0)",
			convAfter.UnreadCount, genAfter.UnreadCount)
	}
	assertNoTopic1LeakedInEvents(t, getEvents)
}

// M4: Forum General session.mark_read (subsessionID omitted) MUST reject maxMessageID > upperBound
// before calling MarkTopicRead so future incoming General messages still increment unread.
func TestV21ForumGeneralMarkReadRejectsOutOfBoundsMaxMessageIDM4(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 17, 20, 0, 0, time.UTC)
	ts := now.Add(-1 * time.Minute).UnixMilli()
	forumID := "-1009974001"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:      forumID,
		ChatType:       contract.ChatTypeSupergroup,
		TGID:           9974001,
		Title:          "M4 Forum",
		IsForum:        true,
		UnreadCount:    1,
		ReadInboxMaxID: 100,
		LastMsgID:      106,
		CanPost:        true,
	}); err != nil {
		t.Fatalf("seed forum: %v", err)
	}
	if err := st.UpsertTopic(ctx, store.TopicRecord{
		SessionID:      forumID,
		SubsessionID:   store.GeneralTopicSubsessionID,
		AnchorMsgID:    1,
		Title:          "General",
		UnreadCount:    1,
		ReadInboxMaxID: 100,
		LastReplyMsgID: 106,
	}); err != nil {
		t.Fatalf("seed general topic: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    forumID,
		MsgID:        106,
		IsChannelBox: true,
		SubsessionID: "",
		SenderID:     "200903",
		SenderName:   "Bob",
		TimestampMS:  ts,
		MsgType:      model.MessageTypeText,
		Visible:      true,
		Content:      "general 106",
	}); err != nil {
		t.Fatalf("seed msg 106: %v", err)
	}

	// Out-of-bounds maxMessageID="9999" with subsessionID omitted MUST be rejected with 400!
	code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    forumID,
		"maxMessageID": "9999",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("M4 General mark_read(9999) = (%d, %s), want 400", code, body)
	}
	if backend.markTopicReadCalls.Load() != 0 {
		t.Fatalf("M4 MarkTopicRead called %d times for out-of-bounds General request, want 0", backend.markTopicReadCalls.Load())
	}
	gen, _, _ := st.GetTopic(ctx, forumID, store.GeneralTopicSubsessionID)
	if gen.ReadInboxMaxID != 100 || gen.UnreadCount != 1 {
		t.Fatalf("M4 General topic mutated on rejected request: read=%d unread=%d, want (100, 1)", gen.ReadInboxMaxID, gen.UnreadCount)
	}

	// Subsequent live General message 107 MUST increment General unread properly (1 -> 2).
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{
			SessionID:      forumID,
			ChatType:       contract.ChatTypeSupergroup,
			TGID:           9974001,
			Title:          "M4 Forum",
			IsForum:        true,
			LastMsgPreview: "Bob: general 107",
		},
		Message: store.MessageRecord{
			SessionID:    forumID,
			MsgID:        107,
			IsChannelBox: true,
			SubsessionID: "",
			SenderID:     "200903",
			SenderName:   "Bob",
			TimestampMS:  ts + 1000,
			MsgType:      model.MessageTypeText,
			Visible:      true,
			Content:      "general 107",
		},
	}, false); err != nil {
		t.Fatalf("OnMessage(107): %v", err)
	}
	gen, _, _ = st.GetTopic(ctx, forumID, store.GeneralTopicSubsessionID)
	if gen.UnreadCount != 2 || gen.LastReplyMsgID != 107 {
		t.Fatalf("M4 General after msg 107 = (unread=%d, last=%d), want (2, 107)", gen.UnreadCount, gen.LastReplyMsgID)
	}
}

type noopTGInvoker struct{}

func (noopTGInvoker) Invoke(_ context.Context, _ bin.Encoder, _ bin.Decoder) error { return nil }

// M6: Older out-of-order UpdateReadChannelInbox (104, 2) arriving after (105, 2) through real
// tg.UpdateDispatcher -> mtproto.Engine.RegisterDispatcher -> UserService -> SQLite MUST NOT wipe unread to 0.
func TestV21StaleUpdateReadChannelInboxPreservesAdoptedUnreadM6(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 17, 30, 0, 0, time.UTC)
	const chID int64 = 9976001
	peer, err := tgid.FromChannel(chID)
	if err != nil {
		t.Fatalf("FromChannel: %v", err)
	}
	sessionID := peer.SessionID()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	st, _, _ := setupPR2bHarness(t, backend, func() time.Time { return now })

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:      sessionID,
		ChatType:       contract.ChatTypeChannel,
		TGID:           chID,
		Title:          "M6 Channel",
		IsForum:        false,
		LastMsgID:      105,
		ReadInboxMaxID: 100,
		UnreadCount:    5,
	}); err != nil {
		t.Fatalf("seed channel: %v", err)
	}

	eng := mtproto.NewEngineWithInvoker(noopTGInvoker{}, st, &mtproto.UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())
	eng.SetCallbacks(backend.cb)
	dispatcher := tg.NewUpdateDispatcher()
	eng.RegisterDispatcher(dispatcher)

	// 1. Dispatch (MaxID=105, StillUnreadCount=2) -> adopts (read=105, unread=2).
	if err := dispatcher.Handle(ctx, &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateReadChannelInbox{
				ChannelID:        chID,
				MaxID:            105,
				StillUnreadCount: 2,
			},
		},
	}); err != nil {
		t.Fatalf("Handle(105, 2): %v", err)
	}
	conv, _, _ := st.GetConversation(ctx, sessionID)
	if conv.ReadInboxMaxID != 105 || conv.UnreadCount != 2 {
		t.Fatalf("M6 after (105, 2) = (read=%d, unread=%d), want (105, 2)", conv.ReadInboxMaxID, conv.UnreadCount)
	}

	// 2. Dispatch older out-of-order (MaxID=104, StillUnreadCount=2) -> strict no-op, preserves (105, 2)!
	if err := dispatcher.Handle(ctx, &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateReadChannelInbox{
				ChannelID:        chID,
				MaxID:            104,
				StillUnreadCount: 2,
			},
		},
	}); err != nil {
		t.Fatalf("Handle(104, 2): %v", err)
	}
	conv, _, _ = st.GetConversation(ctx, sessionID)
	if conv.ReadInboxMaxID != 105 || conv.UnreadCount != 2 {
		t.Fatalf("M6 after stale (104, 2) = (read=%d, unread=%d), want (105, 2)", conv.ReadInboxMaxID, conv.UnreadCount)
	}
}

// M1 (R2): When topic.list(refresh=true) syncs topic:50 ahead of parent conversation
// (topic last=102, read=100, unread=1; parent last=read=100, unread=0, mentions=0),
// live OnMessage(102, mention) MUST increment parent unread & mentions independently of
// shouldIncTopicUnread, while still preserving topic-already-read and replay protection.
func TestV21ForumTopicSyncedBeforeOnMessageIncrementsParentM1R2(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC)
	ts := now.Add(-1 * time.Minute).UnixMilli()

	t.Run("topic_synced_ahead_of_parent", func(t *testing.T) {
		forumID := "-1009978001"
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			topics: []store.TopicRecord{
				{
					SessionID:      forumID,
					SubsessionID:   "topic:50",
					AnchorMsgID:    50,
					Title:          "Topic 50",
					LastReplyMsgID: 102,
					ReadInboxMaxID: 100,
					UnreadCount:    1,
				},
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })

		if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
			SessionID:           forumID,
			ChatType:            contract.ChatTypeSupergroup,
			TGID:                9978001,
			Title:               "M1 R2 Forum",
			IsForum:             true,
			LastMsgID:           100,
			ReadInboxMaxID:      100,
			UnreadCount:         0,
			UnreadMentionsCount: 0,
			CanPost:             true,
		}); err != nil {
			t.Fatalf("seed forum: %v", err)
		}

		// Sync topic:50 first via topic.list(refresh=true).
		code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
			"sessionID": forumID,
			"refresh":   true,
		})
		if code != http.StatusOK {
			t.Fatalf("topic.list(refresh=true) = (%d, %s)", code, body)
		}

		msg102 := &mapper.MappedMessage{
			Conversation: store.ConversationRecord{
				SessionID:      forumID,
				ChatType:       contract.ChatTypeSupergroup,
				TGID:           9978001,
				Title:          "M1 R2 Forum",
				IsForum:        true,
				LastMsgPreview: "Bob: @alice msg 102",
			},
			Message: store.MessageRecord{
				SessionID:     forumID,
				MsgID:         102,
				IsChannelBox:  true,
				SubsessionID:  "topic:50",
				SenderID:      "200910",
				SenderName:    "Bob",
				IsMentionSelf: true,
				TimestampMS:   ts,
				MsgType:       model.MessageTypeText,
				Visible:       true,
				Content:       "@alice msg 102",
			},
		}
		if err := backend.cb.OnMessage(ctx, msg102, false); err != nil {
			t.Fatalf("OnMessage(102): %v", err)
		}

		t50, _, _ := st.GetTopic(ctx, forumID, "topic:50")
		conv, _, _ := st.GetConversation(ctx, forumID)
		if t50.UnreadCount != 1 {
			t.Fatalf("M1 R2 topic:50 unread = %d, want 1", t50.UnreadCount)
		}
		if conv.LastMsgID != 102 || conv.UnreadCount != 1 || conv.UnreadMentionsCount != 1 {
			t.Fatalf("M1 R2 parent conv = (last=%d, unread=%d, mentions=%d), want (102, 1, 1)",
				conv.LastMsgID, conv.UnreadCount, conv.UnreadMentionsCount)
		}

		// Replay of msg 102 MUST NOT double-increment topic or parent.
		if err := backend.cb.OnMessage(ctx, msg102, false); err != nil {
			t.Fatalf("replay OnMessage(102): %v", err)
		}
		t50, _, _ = st.GetTopic(ctx, forumID, "topic:50")
		conv, _, _ = st.GetConversation(ctx, forumID)
		if t50.UnreadCount != 1 || conv.UnreadCount != 1 || conv.UnreadMentionsCount != 1 {
			t.Fatalf("M1 R2 replay mutated counts: topic=%d conv=(%d,%d), want 1/(1,1)",
				t50.UnreadCount, conv.UnreadCount, conv.UnreadMentionsCount)
		}
	})

	t.Run("topic_already_read_past_message", func(t *testing.T) {
		forumID := "-1009978002"
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		}
		st, _, _ := setupPR2bHarness(t, backend, func() time.Time { return now })

		if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
			SessionID:           forumID,
			ChatType:            contract.ChatTypeSupergroup,
			TGID:                9978002,
			Title:               "M1 R2 Read Topic Forum",
			IsForum:             true,
			LastMsgID:           100,
			ReadInboxMaxID:      100,
			UnreadCount:         0,
			UnreadMentionsCount: 0,
			CanPost:             true,
		}); err != nil {
			t.Fatalf("seed forum: %v", err)
		}
		if err := st.UpsertTopic(ctx, store.TopicRecord{
			SessionID:      forumID,
			SubsessionID:   "topic:50",
			AnchorMsgID:    50,
			Title:          "Topic 50",
			LastReplyMsgID: 102,
			ReadInboxMaxID: 102,
			UnreadCount:    0,
		}); err != nil {
			t.Fatalf("seed topic:50: %v", err)
		}

		if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
			Conversation: store.ConversationRecord{
				SessionID:      forumID,
				ChatType:       contract.ChatTypeSupergroup,
				TGID:           9978002,
				Title:          "M1 R2 Read Topic Forum",
				IsForum:        true,
				LastMsgPreview: "Bob: @alice msg 102",
			},
			Message: store.MessageRecord{
				SessionID:     forumID,
				MsgID:         102,
				IsChannelBox:  true,
				SubsessionID:  "topic:50",
				SenderID:      "200910",
				SenderName:    "Bob",
				IsMentionSelf: true,
				TimestampMS:   ts,
				MsgType:       model.MessageTypeText,
				Visible:       true,
				Content:       "@alice msg 102",
			},
		}, false); err != nil {
			t.Fatalf("OnMessage(102): %v", err)
		}

		t50, _, _ := st.GetTopic(ctx, forumID, "topic:50")
		conv, _, _ := st.GetConversation(ctx, forumID)
		if t50.UnreadCount != 0 || conv.UnreadCount != 0 || conv.UnreadMentionsCount != 0 {
			t.Fatalf("M1 R2 already-read topic incremented unread: topic=%d conv=(%d,%d), want 0/(0,0)",
				t50.UnreadCount, conv.UnreadCount, conv.UnreadMentionsCount)
		}
	})
}

// M2 (R2): Non-forum supergroup after channel gap-fill (live 103 -> backfill 101, 102(mention), 103)
// MUST reconcile authoritative unread=3, mentions=1 on the first SyncDirectory even when read_inbox_max_id > 0.
func TestV21NonForumGapFillReconcilesUnreadAndMentionsOnSyncDirectoryM2R2(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 18, 10, 0, 0, time.UTC)
	ts := now.Add(-1 * time.Minute).UnixMilli()
	groupID := "-1009979001"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:           groupID,
		ChatType:            contract.ChatTypeSupergroup,
		TGID:                9979001,
		Title:               "M2 R2 Supergroup",
		IsForum:             false,
		LastMsgID:           100,
		ReadInboxMaxID:      100,
		UnreadCount:         0,
		UnreadMentionsCount: 0,
		CanPost:             true,
	}); err != nil {
		t.Fatalf("seed supergroup: %v", err)
	}
	markThreadCovered(t, st, groupID, 0, 100, 100, false)

	mkMsg := func(id int64, mention bool) *mapper.MappedMessage {
		return &mapper.MappedMessage{
			Conversation: store.ConversationRecord{
				SessionID:      groupID,
				ChatType:       contract.ChatTypeSupergroup,
				TGID:           9979001,
				Title:          "M2 R2 Supergroup",
				IsForum:        false,
				LastMsgPreview: "Bob: msg",
			},
			Message: store.MessageRecord{
				SessionID:     groupID,
				MsgID:         id,
				IsChannelBox:  true,
				SenderID:      "200911",
				SenderName:    "Bob",
				IsMentionSelf: mention,
				TimestampMS:   ts + id*1000,
				MsgType:       model.MessageTypeText,
				Visible:       true,
				Content:       "msg",
			},
		}
	}

	// 1. Channel gap delivers latest message 103 via OnChannelGap (leaving [101, 102] as hole).
	backend.cb.OnChannelGap(ctx, mtproto.ChannelGapEvent{
		ChannelID:  9979001,
		SessionID:  groupID,
		LocalPts:   10,
		RemotePts:  15,
		TopMessage: 103,
		Messages:   []*mapper.MappedMessage{mkMsg(103, false)},
	})

	// 2. SyncDirectory returns authoritative (last=103, read=100, unread=3, mentions=1).
	backend.mu.Lock()
	backend.dialogs = mtproto.DialogsResult{
		Conversations: []store.ConversationRecord{
			{
				SessionID:           groupID,
				ChatType:            contract.ChatTypeSupergroup,
				TGID:                9979001,
				Title:               "M2 R2 Supergroup",
				IsForum:             false,
				LastMsgID:           103,
				ReadInboxMaxID:      100,
				UnreadCount:         3,
				UnreadMentionsCount: 1,
				LastMsgTimeMS:       ts + 103000,
				CanPost:             true,
			},
		},
	}
	backend.mu.Unlock()

	if err := svc.SyncDirectory(ctx); err != nil {
		t.Fatalf("SyncDirectory: %v", err)
	}

	code, body := callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": groupID})
	if code != http.StatusOK {
		t.Fatalf("session.get = (%d, %s)", code, body)
	}
	sp := decodeSessionTelegramPayload(t, decodeToolData[model.Session](t, body))
	if sp.UnreadCount != 3 || sp.UnreadMentionsCount != 1 || sp.LastMsgID != 103 {
		t.Fatalf("M2 R2 session.get after SyncDirectory = (unread=%d, mentions=%d, last=%d), want (3, 1, 103)",
			sp.UnreadCount, sp.UnreadMentionsCount, sp.LastMsgID)
	}
}
