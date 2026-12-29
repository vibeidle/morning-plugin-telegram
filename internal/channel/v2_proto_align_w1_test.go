package channel_test

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/vibeidle/morning/pkg/channel/model"

	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func TestW1ForumTopicsReplyCountPreviewBackfillAndLiveUpdate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time { return now }

	forumID := "-1009911223344"
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		topics: []store.TopicRecord{
			{
				SessionID:        forumID,
				SubsessionID:     "topic:50",
				AnchorMsgID:      50,
				Title:            "架构讨论",
				UnreadCount:      3,
				ReplyCount:       3,
				LastReplyMsgID:   120,
				LastReplyTimeMS:  now.Add(-5 * time.Minute).UnixMilli(),
				LastReplyPreview: "Alice: 最新设计已更新",
				CreatedAtMS:      now.Add(-2 * time.Hour).UnixMilli(),
			},
			{
				SessionID:        forumID,
				SubsessionID:     "topic:60",
				AnchorMsgID:      60,
				Title:            "已读话题",
				UnreadCount:      0,
				ReplyCount:       1,
				LastReplyMsgID:   200,
				LastReplyTimeMS:  now.Add(-10 * time.Minute).UnixMilli(),
				LastReplyPreview: "Bob: 全部已确认",
				CreatedAtMS:      now.Add(-3 * time.Hour).UnixMilli(),
			},
		},
		history: []*mapper.MappedMessage{
			{
				Conversation: store.ConversationRecord{SessionID: forumID, LastMsgPreview: "Alice: 最新设计已更新"},
				Message: store.MessageRecord{
					SessionID: forumID, SubsessionID: "topic:50", MsgID: 120,
					IsChannelBox: true, SenderID: "10001", SenderName: "Alice",
					TimestampMS: now.Add(-5 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "最新设计已更新",
				},
			},
			{
				Conversation: store.ConversationRecord{SessionID: forumID, LastMsgPreview: "Bob: 补充压测数据"},
				Message: store.MessageRecord{
					SessionID: forumID, SubsessionID: "topic:50", MsgID: 118,
					IsChannelBox: true, SenderID: "10002", SenderName: "Bob",
					TimestampMS: now.Add(-15 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "补充压测数据",
				},
			},
			{
				Conversation: store.ConversationRecord{SessionID: forumID, LastMsgPreview: "Carol: 方案 A 可行"},
				Message: store.MessageRecord{
					SessionID: forumID, SubsessionID: "topic:50", MsgID: 115,
					IsChannelBox: true, SenderID: "10003", SenderName: "Carol",
					TimestampMS: now.Add(-25 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "方案 A 可行",
				},
			},
			{
				Conversation: store.ConversationRecord{SessionID: forumID, LastMsgPreview: "Dave: 同意推进"},
				Message: store.MessageRecord{
					SessionID: forumID, SubsessionID: "topic:50", MsgID: 110,
					IsChannelBox: true, SenderID: "10004", SenderName: "Dave",
					TimestampMS: now.Add(-35 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "同意推进",
				},
			},
		},
	}

	st, svc, _ := setupPR2bHarness(t, backend, getNow)
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 9911223344,
		Title: "研发群", Membership: contract.MembershipJoined, IsForum: true, CanPost: true,
	})

	// 1. topic.list(refresh=true) returns populated replyCount, lastReplyPreview, lastReplyTime (never 0 / empty).
	code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
		"sessionID": forumID,
		"refresh":   true,
	})
	if code != http.StatusOK {
		t.Fatalf("topic.list(refresh=true) = (%d, %s)", code, body)
	}
	type topicResp struct {
		Items []struct {
			SubsessionID     string `json:"subsessionID"`
			ReplyCount       int    `json:"replyCount"`
			UnreadCount      int    `json:"unreadCount"`
			LastReplyTime    string `json:"lastReplyTime"`
			LastReplyPreview string `json:"lastReplyPreview"`
		} `json:"items"`
	}
	got1 := decodeToolData[topicResp](t, body)
	if len(got1.Items) != 2 {
		t.Fatalf("topic.list len = %d, want 2", len(got1.Items))
	}
	if got1.Items[0].SubsessionID != "topic:50" || got1.Items[0].ReplyCount != 3 ||
		got1.Items[0].LastReplyPreview != "Alice: 最新设计已更新" || got1.Items[0].LastReplyTime == "" {
		t.Fatalf("topic:50 after refresh = %+v", got1.Items[0])
	}
	if got1.Items[1].SubsessionID != "topic:60" || got1.Items[1].ReplyCount != 1 ||
		got1.Items[1].LastReplyPreview != "Bob: 全部已确认" || got1.Items[1].LastReplyTime == "" {
		t.Fatalf("topic:60 after refresh = %+v", got1.Items[1])
	}

	// 2. Backfilling 4 messages into topic:50 updates replyCount to 4 without double-counting msg 120.
	if _, err := svc.SyncConversation(ctx, forumID, "topic:50", 1, false); err != nil {
		t.Fatalf("SyncConversation(topic:50): %v", err)
	}
	code, body = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": forumID})
	if code != http.StatusOK {
		t.Fatalf("topic.list after backfill = (%d, %s)", code, body)
	}
	got2 := decodeToolData[topicResp](t, body)
	if got2.Items[0].ReplyCount != 4 {
		t.Fatalf("topic:50 replyCount after 4-msg backfill = %d, want 4", got2.Items[0].ReplyCount)
	}

	// 3. Refreshing topics again from upstream (which only knows UnreadCount=3) MUST NOT regress replyCount=4!
	code, body = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
		"sessionID": forumID,
		"refresh":   true,
	})
	if code != http.StatusOK {
		t.Fatalf("topic.list(refresh=true #2) = (%d, %s)", code, body)
	}
	got3 := decodeToolData[topicResp](t, body)
	if got3.Items[0].ReplyCount != 4 {
		t.Fatalf("topic:50 replyCount regressed after refresh: got %d, want 4", got3.Items[0].ReplyCount)
	}

	// 4. Live incoming message in topic:50 updates replyCount (4->5), lastReplyPreview, and lastReplyTime.
	liveTS := now.Add(-1 * time.Minute).UnixMilli()
	if err := backend.cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{
			SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 9911223344,
			Title: "研发群", IsForum: true, LastMsgID: 121, LastMsgTimeMS: liveTS, LastMsgPreview: "Eve: 线上已发布",
		},
		Message: store.MessageRecord{
			SessionID: forumID, SubsessionID: "topic:50", MsgID: 121, IsChannelBox: true,
			SenderID: "10005", SenderName: "Eve", TimestampMS: liveTS, MsgType: model.MessageTypeText, Visible: true, Content: "线上已发布",
		},
	}, false); err != nil {
		t.Fatalf("OnMessage(topic:50): %v", err)
	}
	code, body = callUserToolJSON(t, svc.Service(), "subsession.get", map[string]any{
		"sessionID":    forumID,
		"subsessionID": "topic:50",
	})
	if code != http.StatusOK {
		t.Fatalf("subsession.get = (%d, %s)", code, body)
	}
	sub := decodeToolData[model.Subsession](t, body)
	if sub.ReplyCount != 5 || sub.Content != "Eve: 线上已发布" || sub.LastReplyTime.IsZero() {
		t.Fatalf("subsession.get after live message = %+v, want replyCount=5, preview='Eve: 线上已发布'", sub)
	}
}

func TestW1SharedLinksExcludesFilenamesAndCleansTrailingQuotes(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time { return now }
	sid := "-1008811223344"

	ents := tg.Entities{
		Users:    map[int64]*tg.User{10001: {ID: 10001, FirstName: "Alice"}},
		Channels: map[int64]*tg.Channel{8811223344: {ID: 8811223344, Title: "Links Test"}},
	}
	mapTG := func(msg *tg.Message) *mapper.MappedMessage {
		mm, err := mapper.MapTGMessage(ctx, msg, ents, 42, "self", nil)
		if err != nil {
			t.Fatalf("MapTGMessage: %v", err)
		}
		return mm
	}

	// Upstream messages.search(InputMessagesFilterURL) includes a false-positive README.md hit and a dirty-quote link.
	mdOnlyMsg := &tg.Message{
		ID:       301,
		PeerID:   &tg.PeerChannel{ChannelID: 8811223344},
		FromID:   &tg.PeerUser{UserID: 10001},
		Date:     int(now.Unix()),
		Message:  "请先看 README.md 和 AGENTS.md",
		Entities: []tg.MessageEntityClass{&tg.MessageEntityURL{Offset: 4, Length: 9}, &tg.MessageEntityURL{Offset: 16, Length: 9}},
	}
	dirtyQuoteMsg := &tg.Message{
		ID:       302,
		PeerID:   &tg.PeerChannel{ChannelID: 8811223344},
		FromID:   &tg.PeerUser{UserID: 10001},
		Date:     int(now.Unix()),
		Message:  `访问 example.com" 查看详情`,
		Entities: []tg.MessageEntityClass{&tg.MessageEntityURL{Offset: 3, Length: 12}},
	}
	wikiMsg := &tg.Message{
		ID:      303,
		PeerID:  &tg.PeerChannel{ChannelID: 8811223344},
		FromID:  &tg.PeerUser{UserID: 10001},
		Date:    int(now.Unix()),
		Message: `参考 (https://en.wikipedia.org/wiki/Go_(programming_language))`,
	}

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		searchMessagesPageFn: func(_ context.Context, req mtproto.MessagesSearchPageRequest) (mtproto.MessagesSearchPageResult, error) {
			return mtproto.MessagesSearchPageResult{
				RawItems: []mtproto.RawSearchMessage{
					{RawID: 303, Mapped: mapTG(wikiMsg)},
					{RawID: 302, Mapped: mapTG(dirtyQuoteMsg)},
					{RawID: 301, Mapped: mapTG(mdOnlyMsg)},
				},
				TotalCount: 3,
				RawMinID:   301,
				RawCount:   3,
				Exact:      true,
			}, nil
		},
	}

	st, svc, _ := setupPR2bHarness(t, backend, getNow)
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 8811223344,
		Title: "Links Test", Membership: contract.MembershipJoined, CanPost: true,
	})

	// 1. Online peer.shared_media(kind="links") filters out README.md/AGENTS.md and cleans example.com" + Wikipedia parens.
	code, body := callUserToolJSON(t, svc.Service(), "peer.shared_media", map[string]any{
		"sessionID": sid,
		"kind":      "links",
	})
	if code != http.StatusOK {
		t.Fatalf("online peer.shared_media(links) = (%d, %s)", code, body)
	}
	resp := decodeToolData[tgchannel.SharedMediaResponse](t, body)
	if len(resp.Items) != 2 {
		t.Fatalf("online links items len = %d, want 2 (README.md filtered out): %+v", len(resp.Items), resp.Items)
	}
	extractLinkURL := func(m model.Message) string {
		var env contract.MessagePayloadEnvelope
		_ = json.Unmarshal(m.Payload, &env)
		if env.Link != nil {
			return env.Link.URL
		}
		return ""
	}
	if got := extractLinkURL(resp.Items[0]); got != "https://en.wikipedia.org/wiki/Go_(programming_language)" {
		t.Fatalf("wiki link URL = %q, want balanced Wikipedia URL", got)
	}
	if got := extractLinkURL(resp.Items[1]); got != "https://example.com" {
		t.Fatalf("dirty quote link URL = %q, want https://example.com", got)
	}

	// 2. Offline/local peer.shared_counts & peer.shared_media(kind="links") also reject pre-existing legacy README.md entities.
	legacyMDPayload, _ := json.Marshal(contract.MessagePayloadEnvelope{
		Telegram: &contract.MessagePayload{
			Entities: []contract.MessageEntity{{Type: "text_link", Offset: 0, Length: 9, URL: "README.md"}},
		},
	})
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: sid, MsgID: 401, IsChannelBox: true, SenderID: "10001", SenderName: "Alice",
		TimestampMS: now.UnixMilli(), MsgType: model.MessageTypeText, Visible: true,
		Content: "README.md 和 AGENTS.md", PayloadJSON: string(legacyMDPayload),
	})
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: sid, MsgID: 402, IsChannelBox: true, SenderID: "10001", SenderName: "Alice",
		TimestampMS: now.Add(time.Second).UnixMilli(), MsgType: model.MessageTypeText, Visible: true,
		Content: `打开 "https://example.com" 以及 https://github.com/org/repo/blob/main/README.md`,
	})
	backend.cb.OnStateChanged(mtproto.BackendState{ConnectionState: contract.ConnectionStateReconnecting})

	code, body = callUserToolJSON(t, svc.Service(), "peer.shared_counts", map[string]any{"sessionID": sid})
	if code != http.StatusOK {
		t.Fatalf("offline peer.shared_counts = (%d, %s)", code, body)
	}
	counts := decodeToolData[tgchannel.SharedCountsResponse](t, body)
	if counts.Counts["links"].Count != 1 {
		t.Fatalf("offline links count = %d, want 1 (legacy README.md excluded)", counts.Counts["links"].Count)
	}

	code, body = callUserToolJSON(t, svc.Service(), "peer.shared_media", map[string]any{
		"sessionID": sid,
		"kind":      "links",
	})
	if code != http.StatusOK {
		t.Fatalf("offline peer.shared_media(links) = (%d, %s)", code, body)
	}
	offResp := decodeToolData[tgchannel.SharedMediaResponse](t, body)
	if len(offResp.Items) != 1 || offResp.Items[0].ID != "402" {
		t.Fatalf("offline links items = %+v, want only msg 402", offResp.Items)
	}
	if got := extractLinkURL(offResp.Items[0]); got != "https://example.com" {
		t.Fatalf("offline cleaned link URL = %q, want https://example.com", got)
	}
}

func TestW1PeerProfileMemberCountSyncContiguousSeqAndSessionRefresh(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time { return now }

	groupID := "-1007711223344"
	leftGroupID := "-1007711223355"
	var (
		mu          sync.Mutex
		memberCount = 42
		onlineCount = 7
	)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchPeerProfileFn: func(_ context.Context, peer tgid.Peer) (mtproto.PeerProfileResult, error) {
			mu.Lock()
			mc, oc := memberCount, onlineCount
			mu.Unlock()
			if peer.SessionID() == leftGroupID {
				return mtproto.PeerProfileResult{
					Conversation: &store.ConversationRecord{
						SessionID:   leftGroupID,
						ChatType:    contract.ChatTypeSupergroup,
						TGID:        7711223355,
						Title:       "Left Group",
						MemberCount: 99,
						OnlineCount: 3,
					},
					OnlineCount:            3,
					ConversationMembership: contract.MembershipLeft,
				}, nil
			}
			return mtproto.PeerProfileResult{
				Conversation: &store.ConversationRecord{
					SessionID:   groupID,
					ChatType:    contract.ChatTypeSupergroup,
					TGID:        7711223344,
					Title:       "Ops Group",
					MemberCount: mc,
					OnlineCount: oc,
					CanPost:     true,
				},
				OnlineCount:            oc,
				CanPost:                true,
				ConversationMembership: contract.MembershipJoined,
			}, nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, getNow)
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: groupID, ChatType: contract.ChatTypeSupergroup, TGID: 7711223344,
		Title: "Ops Group", Membership: contract.MembershipJoined, MemberCount: 0, CanPost: true,
	})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: leftGroupID, ChatType: contract.ChatTypeSupergroup, TGID: 7711223355,
		Title: "Left Group", Membership: contract.MembershipLeft, MemberCount: 10, CanPost: false,
	})

	seqBefore, _ := st.DirectorySeq(ctx)
	deltasBefore := len(collectPR2bSyncDeltas(getEvents))
	stateBefore := countPR2bSessionStateEvents(getEvents, groupID, "", "profile")

	// 1. peer.profile fetches MemberCount=42, OnlineCount=7 -> persists to conversations,
	//    updates session.get & session.list, bumps directory_seq contiguously with sync.delta,
	//    and emits telegram.session_state.updated { changed: ["profile"] }.
	code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID})
	if code != http.StatusOK {
		t.Fatalf("peer.profile = (%d, %s)", code, body)
	}
	conv, ok, _ := st.GetConversation(ctx, groupID)
	if !ok || conv.MemberCount != 42 || conv.OnlineCount != 7 {
		t.Fatalf("persisted conversation = (%+v, %v), want MemberCount=42 OnlineCount=7", conv, ok)
	}

	// Verify session.get returns updated memberCount=42.
	code, body = callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": groupID})
	if code != http.StatusOK {
		t.Fatalf("session.get = (%d, %s)", code, body)
	}
	sess := decodeToolData[model.Session](t, body)
	var sessEnv contract.SessionPayloadEnvelope
	if err := json.Unmarshal(sess.Payload, &sessEnv); err != nil || sessEnv.Telegram == nil || sessEnv.Telegram.MemberCount != 42 {
		t.Fatalf("session.get payload memberCount mismatch: %+v (%v)", sessEnv.Telegram, err)
	}

	// Verify session.list returns updated memberCount=42.
	code, body = callUserToolJSON(t, svc.Service(), model.ToolSessionList, map[string]any{"limit": 20})
	if code != http.StatusOK {
		t.Fatalf("session.list = (%d, %s)", code, body)
	}
	page := decodeToolData[model.SessionPage](t, body)
	foundInList := false
	for _, it := range page.Items {
		if it.ID == groupID {
			var listEnv contract.SessionPayloadEnvelope
			_ = json.Unmarshal(it.Payload, &listEnv)
			if listEnv.Telegram == nil || listEnv.Telegram.MemberCount != 42 {
				t.Fatalf("session.list memberCount = %+v, want 42", listEnv.Telegram)
			}
			foundInList = true
		}
	}
	if !foundInList {
		t.Fatalf("group %s not found in session.list", groupID)
	}

	// Verify contiguous directory_seq + sync.delta + telegram.session_state.updated{profile}.
	seqAfter1, _ := st.DirectorySeq(ctx)
	if seqAfter1 != seqBefore+1 {
		t.Fatalf("directory_seq = %d, want %d", seqAfter1, seqBefore+1)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return len(collectPR2bSyncDeltas(getEvents)) == deltasBefore+1 &&
			countPR2bSessionStateEvents(getEvents, groupID, "", "profile") == stateBefore+1
	}, "contiguous sync.delta and profile state event on MemberCount change")
	deltas := collectPR2bSyncDeltas(getEvents)
	if deltas[len(deltas)-1].Seq != seqAfter1 {
		t.Fatalf("sync.delta seq = %d, want %d", deltas[len(deltas)-1].Seq, seqAfter1)
	}

	// 2. Refresh where ONLY OnlineCount changes (7 -> 11) and MemberCount stays 42:
	//    persists OnlineCount=11, MUST NOT bump directory_seq, MUST NOT emit sync.delta or state event.
	mu.Lock()
	onlineCount = 11
	mu.Unlock()
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID, "refresh": true})
	if code != http.StatusOK {
		t.Fatalf("peer.profile(refresh online only) = (%d, %s)", code, body)
	}
	conv2, _, _ := st.GetConversation(ctx, groupID)
	if conv2.OnlineCount != 11 || conv2.MemberCount != 42 {
		t.Fatalf("conv after onlineCount refresh = (%d, %d), want (11, 42)", conv2.OnlineCount, conv2.MemberCount)
	}
	seqAfter2, _ := st.DirectorySeq(ctx)
	if seqAfter2 != seqAfter1 {
		t.Fatalf("OnlineCount-only update bumped directory_seq %d -> %d", seqAfter1, seqAfter2)
	}
	if got := len(collectPR2bSyncDeltas(getEvents)); got != deltasBefore+1 {
		t.Fatalf("OnlineCount-only update emitted extra sync.delta: %d", got)
	}
	if got := countPR2bSessionStateEvents(getEvents, groupID, "", "profile"); got != stateBefore+1 {
		t.Fatalf("OnlineCount-only update emitted extra profile state event: %d", got)
	}

	// 3. Left group peer.profile updates MemberCount in DB without bumping directory_seq or emitting events.
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": leftGroupID})
	if code != http.StatusOK {
		t.Fatalf("peer.profile(left) = (%d, %s)", code, body)
	}
	leftConv, _, _ := st.GetConversation(ctx, leftGroupID)
	if leftConv.MemberCount != 99 || leftConv.Membership != contract.MembershipLeft {
		t.Fatalf("left group after peer.profile = %+v", leftConv)
	}
	seqAfter3, _ := st.DirectorySeq(ctx)
	if seqAfter3 != seqAfter2 {
		t.Fatalf("left group peer.profile bumped directory_seq %d -> %d", seqAfter2, seqAfter3)
	}
	if got := countPR2bSessionStateEvents(getEvents, leftGroupID, "", "profile"); got != 0 {
		t.Fatalf("left group peer.profile emitted profile state event: %d", got)
	}
}

func TestW1BotPeerProfileMemberCountEmitsSessionStateUpdated(t *testing.T) {
	ctx := context.Background()
	groupID := "-1007722334455"
	var memberCount atomic.Int32
	memberCount.Store(64)

	st, svc, getEvents := setupPR4BotHarness(t, 777001, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":-1007722334455,"type":"supergroup","title":"Bot Ops Group"}}`))
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			raw, _ := json.Marshal(map[string]any{"ok": true, "result": memberCount.Load()})
			_, _ = w.Write(raw)
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}, true)

	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: groupID, ChatType: contract.ChatTypeSupergroup, TGID: 7722334455,
		Title: "Bot Ops Group", Membership: contract.MembershipJoined, MemberCount: 0, CanPost: true, HistoryExhausted: true,
	})

	seqBefore, _ := st.DirectorySeq(ctx)
	stateBefore := countPR2bSessionStateEvents(getEvents, groupID, "", "profile")

	code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID})
	if code != http.StatusOK {
		t.Fatalf("bot peer.profile = (%d, %s)", code, body)
	}
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore+1 {
		t.Fatalf("bot directory_seq = %d, want %d", seqAfter, seqBefore+1)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, groupID, "", "profile") == stateBefore+1
	}, "bot peer.profile MemberCount change state event")

	// Verify session.get reflects MemberCount=64.
	code, body = callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": groupID})
	if code != http.StatusOK {
		t.Fatalf("bot session.get = (%d, %s)", code, body)
	}
	sess := decodeToolData[model.Session](t, body)
	var sessEnv contract.SessionPayloadEnvelope
	if err := json.Unmarshal(sess.Payload, &sessEnv); err != nil || sessEnv.Telegram == nil || sessEnv.Telegram.MemberCount != 64 {
		t.Fatalf("bot session.get memberCount = %+v, want 64", sessEnv.Telegram)
	}
}

func TestW1TopicSummaryMismatchAndDeleteReplyCountZero(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time { return now }

	forumID := "-1009911223355"
	oldTS := int64(1700000000000) // 2023-11-14T22:13:20Z
	newTS := int64(1700000060000) // 2023-11-14T22:14:20Z

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		topics: []store.TopicRecord{
			{
				SessionID:      forumID,
				SubsessionID:   "topic:50",
				AnchorMsgID:    50,
				Title:          "回填同步测试",
				UnreadCount:    1,
				ReplyCount:     1,
				LastReplyMsgID: 120, // metadata has TopMessage=120 without topMsg preview/time
				CreatedAtMS:    oldTS - 60_000,
			},
			{
				SessionID:        forumID,
				SubsessionID:     "topic:60",
				AnchorMsgID:      60,
				Title:            "部分回填保护",
				UnreadCount:      2,
				ReplyCount:       2,
				LastReplyMsgID:   220,
				LastReplyTimeMS:  newTS,
				LastReplyPreview: "Alice: top-220",
				CreatedAtMS:      oldTS - 60_000,
			},
		},
		history: []*mapper.MappedMessage{
			{
				Conversation: store.ConversationRecord{SessionID: forumID, LastMsgPreview: "Alice: new"},
				Message: store.MessageRecord{
					SessionID: forumID, SubsessionID: "topic:50", MsgID: 120,
					IsChannelBox: true, SenderID: "10001", SenderName: "Alice",
					TimestampMS: newTS, MsgType: model.MessageTypeText, Visible: true, Content: "new",
				},
			},
			{
				Conversation: store.ConversationRecord{SessionID: forumID, LastMsgPreview: "Alice: old"},
				Message: store.MessageRecord{
					SessionID: forumID, SubsessionID: "topic:50", MsgID: 115,
					IsChannelBox: true, SenderID: "10001", SenderName: "Alice",
					TimestampMS: oldTS, MsgType: model.MessageTypeText, Visible: true, Content: "old",
				},
			},
		},
	}

	st, svc, _ := setupPR2bHarness(t, backend, getNow)
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 9911223355,
		Title: "研发群", Membership: contract.MembershipJoined, IsForum: true, CanPost: true,
	})

	// Seed local older message 115 in topic:50 and older message 210 in topic:60 before topic.list(refresh=true).
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: forumID, SubsessionID: "topic:50", MsgID: 115,
		IsChannelBox: true, SenderID: "10001", SenderName: "Alice",
		TimestampMS: oldTS, MsgType: model.MessageTypeText, Visible: true, Content: "old",
	}); err != nil {
		t.Fatalf("seed msg 115: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: forumID, SubsessionID: "topic:60", MsgID: 210,
		IsChannelBox: true, SenderID: "10002", SenderName: "Bob",
		TimestampMS: oldTS, MsgType: model.MessageTypeText, Visible: true, Content: "older-210",
	}); err != nil {
		t.Fatalf("seed msg 210: %v", err)
	}

	type topicItem struct {
		SubsessionID     string `json:"subsessionID"`
		ReplyCount       int    `json:"replyCount"`
		UnreadCount      int    `json:"unreadCount"`
		LastReplyTime    string `json:"lastReplyTime"`
		LastReplyPreview string `json:"lastReplyPreview"`
	}
	type topicResp struct {
		Items []topicItem `json:"items"`
	}
	findTopic := func(items []topicItem, sub string) topicItem {
		for _, it := range items {
			if it.SubsessionID == sub {
				return it
			}
		}
		t.Fatalf("topic %s not found in %+v", sub, items)
		return topicItem{}
	}

	// 1. topic.list(refresh=true):
	//    - topic:50 has TopMessage=120 without preview/time -> MUST NOT masquerade older msg 115 as 120's summary.
	//    - topic:60 has valid summary for TopMessage=220 -> MUST preserve "Alice: top-220" despite older local msg 210.
	code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
		"sessionID": forumID,
		"refresh":   true,
	})
	if code != http.StatusOK {
		t.Fatalf("topic.list(refresh=true) = (%d, %s)", code, body)
	}
	gotRefresh := decodeToolData[topicResp](t, body)
	t50Before := findTopic(gotRefresh.Items, "topic:50")
	if t50Before.LastReplyPreview == "Alice: old" {
		t.Fatalf("topic:50 attached older msg 115 preview to TopMessage=120: %+v", t50Before)
	}
	t60 := findTopic(gotRefresh.Items, "topic:60")
	if t60.LastReplyPreview != "Alice: top-220" || t60.LastReplyTime != time.UnixMilli(newTS).UTC().Format(time.RFC3339) {
		t.Fatalf("topic:60 valid summary overwritten by older local msg: %+v", t60)
	}

	// Also simulate an upgraded DB row where topic:50 already had a mismatched old preview/time on LastReplyMsgID=120.
	if err := st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:50", AnchorMsgID: 50, Title: "回填同步测试",
		UnreadCount: 1, ReplyCount: 1, LastReplyMsgID: 120, LastReplyTimeMS: oldTS, LastReplyPreview: "Alice: old",
		CreatedAtMS: oldTS - 60_000,
	}); err != nil {
		t.Fatalf("seed mismatched topic:50: %v", err)
	}

	// 2. Backfill topic:50 with msg 120 ("Alice: new", newTS) + msg 115 ("Alice: old", oldTS).
	if _, err := svc.SyncConversation(ctx, forumID, "topic:50", 1, false); err != nil {
		t.Fatalf("SyncConversation(topic:50): %v", err)
	}
	code, body = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
		"sessionID": forumID,
		"refresh":   false,
	})
	if code != http.StatusOK {
		t.Fatalf("topic.list after backfill = (%d, %s)", code, body)
	}
	t50After := findTopic(decodeToolData[topicResp](t, body).Items, "topic:50")
	wantNewTime := time.UnixMilli(newTS).UTC().Format(time.RFC3339)
	if t50After.ReplyCount != 2 || t50After.LastReplyPreview != "Alice: new" || t50After.LastReplyTime != wantNewTime {
		t.Fatalf("topic:50 after backfill = %+v, want replyCount=2 preview='Alice: new' time=%s", t50After, wantNewTime)
	}

	// 3. Delete all replies [120, 115] via OnDeleteChannel -> repeated topic.list(refresh=false) and subsession.get MUST stay replyCount=0.
	if err := backend.cb.OnDeleteChannel(ctx, forumID, []int64{120, 115}); err != nil {
		t.Fatalf("OnDeleteChannel: %v", err)
	}
	for round := 1; round <= 2; round++ {
		code, body = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
			"sessionID": forumID,
			"refresh":   false,
		})
		if code != http.StatusOK {
			t.Fatalf("topic.list after delete #%d = (%d, %s)", round, code, body)
		}
		t50Del := findTopic(decodeToolData[topicResp](t, body).Items, "topic:50")
		if t50Del.ReplyCount != 0 || t50Del.LastReplyPreview != "" {
			t.Fatalf("topic:50 after delete #%d = %+v, want replyCount=0 preview=''", round, t50Del)
		}
	}
	code, body = callUserToolJSON(t, svc.Service(), "subsession.get", map[string]any{
		"sessionID":    forumID,
		"subsessionID": "topic:50",
	})
	if code != http.StatusOK {
		t.Fatalf("subsession.get after delete = (%d, %s)", code, body)
	}
	sub := decodeToolData[model.Subsession](t, body)
	if sub.ReplyCount != 0 || sub.Content != "" {
		t.Fatalf("subsession.get after delete = %+v, want replyCount=0 content=''", sub)
	}
}

func TestW1LegacyServiceEventSanitizedOnRead(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time { return now }
	sid := "-1001234567890"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	st, svc, _ := setupPR2bHarness(t, backend, getNow)

	// Seed legacy pre-upgrade conversation preview, topic preview, and system messages containing raw Go type names.
	ts99 := now.Add(-10 * time.Minute).UnixMilli()
	ts100 := now.Add(-9 * time.Minute).UnixMilli()
	ts101 := now.Add(-8 * time.Minute).UnixMilli()
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:      sid,
		ChatType:       contract.ChatTypeSupergroup,
		TGID:           1234567890,
		Title:          "Legacy Group",
		Membership:     contract.MembershipJoined,
		IsForum:        true,
		CanPost:        true,
		LastMsgID:      101,
		LastMsgTimeMS:  ts101,
		LastMsgPreview: "Alice: Service event: *tg.MessageActionChatJoinedByRequest",
	}); err != nil {
		t.Fatalf("seed legacy conv: %v", err)
	}
	markThreadCovered(t, st, sid, 1, 99, 101, true)
	markThreadCovered(t, st, sid, 50, 99, 101, true)
	if err := st.UpsertTopic(ctx, store.TopicRecord{
		SessionID:        sid,
		SubsessionID:     "topic:50",
		AnchorMsgID:      50,
		Title:            "Legacy Topic",
		ReplyCount:       1,
		LastReplyMsgID:   99,
		LastReplyTimeMS:  ts99,
		LastReplyPreview: "Alice: Service event: *tg.MessageActionPinMessage",
		CreatedAtMS:      ts99 - 60_000,
	}); err != nil {
		t.Fatalf("seed legacy topic: %v", err)
	}
	for _, msg := range []store.MessageRecord{
		{
			SessionID: sid, MsgID: 99, IsChannelBox: true, SenderID: "10001", SenderName: "Alice",
			TimestampMS: ts99, MsgType: model.MessageTypeSystem, Visible: true,
			Content: "Service event: *tg.MessageActionChatJoinedByRequest",
		},
		{
			SessionID: sid, MsgID: 100, IsChannelBox: true, SenderID: "10002", SenderName: "Bob",
			TimestampMS: ts100, MsgType: model.MessageTypeSystem, Visible: true,
			Content: "Service event: *tg.MessageActionSomeFutureUnknownEvent",
		},
		{
			SessionID: sid, MsgID: 101, IsChannelBox: true, SenderID: "10003", SenderName: "Carol",
			TimestampMS: ts101, MsgType: model.MessageTypeText, Visible: true,
			Content: "Literal text quoting Service event: *tg.MessageActionChatJoinedByRequest",
		},
	} {
		if _, _, err := st.UpsertMessage(ctx, msg); err != nil {
			t.Fatalf("seed msg %d: %v", msg.MsgID, err)
		}
	}

	// 1. message.list(before="END") MUST sanitize legacy system messages while leaving normal text untouched.
	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sid,
		"before":    "END",
		"limit":     10,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list = (%d, %s)", code, body)
	}
	type msgListResp struct {
		Items []model.Message `json:"items"`
	}
	list := decodeToolData[msgListResp](t, body)
	if len(list.Items) != 3 {
		t.Fatalf("message.list len = %d, want 3", len(list.Items))
	}
	byID := map[string]model.Message{}
	for _, m := range list.Items {
		byID[m.ID] = m
	}
	if got := byID["99"].Content; got != "joined the group by request" || strings.Contains(got, "*tg.") {
		t.Fatalf("msg 99 content = %q, want readable English joined-by-request text", got)
	}
	if got := byID["100"].Content; got != "System message" || strings.Contains(got, "*tg.") {
		t.Fatalf("msg 100 content = %q, want fallback 'System message'", got)
	}
	if got := byID["101"].Content; got != "Literal text quoting Service event: *tg.MessageActionChatJoinedByRequest" {
		t.Fatalf("normal text msg 101 was unexpectedly altered: %q", got)
	}

	// 2. session.get MUST sanitize legacy LastMsgPreview.
	code, body = callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": sid})
	if code != http.StatusOK {
		t.Fatalf("session.get = (%d, %s)", code, body)
	}
	sess := decodeToolData[model.Session](t, body)
	if sess.Content != "Alice: joined the group by request" || strings.Contains(sess.Content, "*tg.") {
		t.Fatalf("session.get content = %q, want 'Alice: joined the group by request'", sess.Content)
	}

	// 3. subsession.get & topic.list MUST sanitize legacy LastReplyPreview.
	code, body = callUserToolJSON(t, svc.Service(), "subsession.get", map[string]any{
		"sessionID":    sid,
		"subsessionID": "topic:50",
	})
	if code != http.StatusOK {
		t.Fatalf("subsession.get = (%d, %s)", code, body)
	}
	sub := decodeToolData[model.Subsession](t, body)
	if sub.Content != "Alice: pinned a message" || strings.Contains(sub.Content, "*tg.") {
		t.Fatalf("subsession.get content = %q, want 'Alice: pinned a message'", sub.Content)
	}
	code, body = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
		"sessionID": sid,
		"refresh":   false,
	})
	if code != http.StatusOK {
		t.Fatalf("topic.list = (%d, %s)", code, body)
	}
	if strings.Contains(string(body), "*tg.") || !strings.Contains(string(body), "Alice: pinned a message") {
		t.Fatalf("topic.list did not sanitize legacy preview: %s", body)
	}
}

func TestW1TopicPartialDeleteAndEditedTopMessage(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time { return now }

	forumID := "-1009911223366"
	channelPlainID := int64(9911223366)
	oldDateSec := 1700000000
	topDateSec := 1700000060
	editDateSec := 1700000120
	topTS := int64(topDateSec) * 1000
	wantTopTime := time.UnixMilli(topTS).UTC().Format(time.RFC3339)

	ents := tg.Entities{
		Users: map[int64]*tg.User{
			10001: {ID: 10001, FirstName: "Alice", Username: "alice"},
			10002: {ID: 10002, FirstName: "Bob", Username: "bob"},
		},
	}

	ft := &tg.ForumTopic{
		ID:             60,
		Title:          "部分回填话题",
		Date:           oldDateSec - 60,
		TopMessage:     220,
		ReadInboxMaxID: 210,
		UnreadCount:    1,
	}
	topMsgOriginal := &tg.Message{
		ID:      220,
		PeerID:  &tg.PeerChannel{ChannelID: channelPlainID},
		FromID:  &tg.PeerUser{UserID: 10001},
		Date:    topDateSec,
		Message: "top-220",
	}
	topicOriginal, ok := mapper.MapTGForumTopicWithTopMessage(ctx, forumID, ft, topMsgOriginal, ents, 987654321, "self")
	if !ok {
		t.Fatalf("MapTGForumTopicWithTopMessage(original) failed")
	}

	backend := &fakeUserBackend{
		self:   mtproto.UserProfile{ID: 987654321, Username: "self", FirstName: "Self"},
		state:  mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		topics: []store.TopicRecord{topicOriginal},
	}

	st, svc, _ := setupPR2bHarness(t, backend, getNow)
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: channelPlainID,
		Title: "研发群", Membership: contract.MembershipJoined, IsForum: true, CanPost: true,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	// Seed only read older msg 210 locally (historyExhausted=false, TopMessage=220 not fetched locally).
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: forumID, SubsessionID: "topic:60", MsgID: 210,
		IsChannelBox: true, SenderID: "10002", SenderName: "Bob",
		TimestampMS: int64(oldDateSec) * 1000, MsgType: model.MessageTypeText, Visible: true, Content: "older-210",
	}); err != nil {
		t.Fatalf("seed msg 210: %v", err)
	}

	type topicItem struct {
		SubsessionID     string `json:"subsessionID"`
		ReplyCount       int    `json:"replyCount"`
		UnreadCount      int    `json:"unreadCount"`
		LastReplyTime    string `json:"lastReplyTime"`
		LastReplyPreview string `json:"lastReplyPreview"`
	}
	type topicResp struct {
		Items []topicItem `json:"items"`
	}
	findTopic60 := func(body []byte) topicItem {
		resp := decodeToolData[topicResp](t, body)
		for _, it := range resp.Items {
			if it.SubsessionID == "topic:60" {
				return it
			}
		}
		t.Fatalf("topic:60 not found in %+v", resp.Items)
		return topicItem{}
	}

	// Counterexample A:
	// 1) topic.list(refresh=true) persists topic:60 (unreadCount=1, topMsg=220 "Alice: top-220").
	code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
		"sessionID": forumID,
		"refresh":   true,
	})
	if code != http.StatusOK {
		t.Fatalf("topic.list(refresh=true) = (%d, %s)", code, body)
	}
	beforeDel := findTopic60(body)
	if beforeDel.UnreadCount != 1 || beforeDel.ReplyCount < 1 || beforeDel.LastReplyPreview != "Alice: top-220" || beforeDel.LastReplyTime != wantTopTime {
		t.Fatalf("before delete topic:60 = %+v, want unread=1 reply>=1 preview='Alice: top-220' time=%s", beforeDel, wantTopTime)
	}

	// 2) Delete read older msg 210 via OnDeleteChannel -> MUST preserve unreadCount=1, replyCount>=1, preview & time of 220!
	if err := backend.cb.OnDeleteChannel(ctx, forumID, []int64{210}); err != nil {
		t.Fatalf("OnDeleteChannel(210): %v", err)
	}
	code, body = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
		"sessionID": forumID,
		"refresh":   false,
	})
	if code != http.StatusOK {
		t.Fatalf("topic.list(refresh=false) after delete = (%d, %s)", code, body)
	}
	afterDel := findTopic60(body)
	if afterDel.UnreadCount != 1 || afterDel.ReplyCount < 1 || afterDel.LastReplyPreview != "Alice: top-220" || afterDel.LastReplyTime != wantTopTime {
		t.Fatalf("counterexample A failed: after deleting read msg 210, topic:60 = %+v, want unread=1 reply>=1 preview='Alice: top-220' time=%s", afterDel, wantTopTime)
	}

	// Counterexample B:
	// Seed local stale copy of msg 220 ("top-220", original date 1700000060).
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: forumID, SubsessionID: "topic:60", MsgID: 220,
		IsChannelBox: true, SenderID: "10001", SenderName: "Alice",
		TimestampMS: topTS, MsgType: model.MessageTypeText, Visible: true, Content: "top-220",
	}); err != nil {
		t.Fatalf("seed local stale msg 220: %v", err)
	}

	// Upstream edits msg 220 (same ID=220, same Date=1700000060, EditDate=1700000120, content="corrected-220").
	topMsgEdited := &tg.Message{
		ID:       220,
		PeerID:   &tg.PeerChannel{ChannelID: channelPlainID},
		FromID:   &tg.PeerUser{UserID: 10001},
		Date:     topDateSec,
		EditDate: editDateSec,
		Message:  "corrected-220",
	}
	topMsgEdited.Flags.Set(15) // EditDate flag
	topicEdited, ok := mapper.MapTGForumTopicWithTopMessage(ctx, forumID, ft, topMsgEdited, ents, 987654321, "self")
	if !ok {
		t.Fatalf("MapTGForumTopicWithTopMessage(edited) failed")
	}
	backend.topics = []store.TopicRecord{topicEdited}

	// topic.list(refresh=true) MUST return the upstream edited preview "Alice: corrected-220" (NOT overwritten by stale local "Alice: top-220").
	code, body = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
		"sessionID": forumID,
		"refresh":   true,
	})
	if code != http.StatusOK {
		t.Fatalf("topic.list(refresh=true) after upstream edit = (%d, %s)", code, body)
	}
	afterEditRefresh := findTopic60(body)
	if afterEditRefresh.LastReplyPreview != "Alice: corrected-220" || afterEditRefresh.LastReplyTime != wantTopTime {
		t.Fatalf("counterexample B failed: topic.list(refresh=true) = %+v, want preview='Alice: corrected-220' time=%s", afterEditRefresh, wantTopTime)
	}

	// Subsequent topic.list(refresh=false) MUST keep "Alice: corrected-220".
	code, body = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
		"sessionID": forumID,
		"refresh":   false,
	})
	if code != http.StatusOK {
		t.Fatalf("topic.list(refresh=false) after upstream edit = (%d, %s)", code, body)
	}
	afterEditRead := findTopic60(body)
	if afterEditRead.LastReplyPreview != "Alice: corrected-220" || afterEditRead.LastReplyTime != wantTopTime {
		t.Fatalf("counterexample B failed on refresh=false: topic:60 = %+v, want preview='Alice: corrected-220' time=%s", afterEditRead, wantTopTime)
	}
}

func TestW1TopicPartialDeleteUnreadCounts(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time { return now }

	forumID := "-1009911223377"
	channelPlainID := int64(9911223377)
	date210 := 1700000000
	date219 := 1700000030
	date220 := 1700000060

	ents := tg.Entities{
		Users: map[int64]*tg.User{
			10001: {ID: 10001, FirstName: "Alice", Username: "alice"},
		},
	}

	ft := &tg.ForumTopic{
		ID:             60,
		Title:          "部分回填未读删除",
		Date:           date210 - 60,
		TopMessage:     220,
		ReadInboxMaxID: 210,
		UnreadCount:    2,
	}
	topMsg220 := &tg.Message{
		ID:      220,
		PeerID:  &tg.PeerChannel{ChannelID: channelPlainID},
		FromID:  &tg.PeerUser{UserID: 10001},
		Date:    date220,
		Message: "unread-220",
	}
	topicRec, ok := mapper.MapTGForumTopicWithTopMessage(ctx, forumID, ft, topMsg220, ents, 987654321, "self")
	if !ok {
		t.Fatalf("MapTGForumTopicWithTopMessage failed")
	}

	type topicItem struct {
		SubsessionID     string `json:"subsessionID"`
		ReplyCount       int    `json:"replyCount"`
		UnreadCount      int    `json:"unreadCount"`
		LastReplyTime    string `json:"lastReplyTime"`
		LastReplyPreview string `json:"lastReplyPreview"`
	}
	type topicResp struct {
		Items []topicItem `json:"items"`
	}
	type subPayload struct {
		Telegram struct {
			UnreadCount int `json:"unreadCount"`
		} `json:"telegram"`
	}

	setupFixture := func(t *testing.T) (*tgchannel.UserService, *fakeUserBackend) {
		t.Helper()
		backend := &fakeUserBackend{
			self:   mtproto.UserProfile{ID: 987654321, Username: "self", FirstName: "Self"},
			state:  mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			topics: []store.TopicRecord{topicRec},
			fetchHistoryFn: func(_ context.Context, _ tgid.Peer, subsessionID string, _ int, _ int) (mtproto.HistoryPage, error) {
				if subsessionID != "topic:60" {
					return mtproto.HistoryPage{Exhausted: true}, nil
				}
				return mtproto.HistoryPage{
					Messages: []*mapper.MappedMessage{
						{
							Conversation: store.ConversationRecord{SessionID: forumID, LastMsgPreview: "Alice: unread-220"},
							Message: store.MessageRecord{
								SessionID: forumID, SubsessionID: "topic:60", MsgID: 220,
								IsChannelBox: true, SenderID: "10001", SenderName: "Alice", IsSelf: false,
								TimestampMS: int64(date220) * 1000, MsgType: model.MessageTypeText, Visible: true, Content: "unread-220",
							},
						},
						{
							Conversation: store.ConversationRecord{SessionID: forumID, LastMsgPreview: "Alice: unread-219"},
							Message: store.MessageRecord{
								SessionID: forumID, SubsessionID: "topic:60", MsgID: 219,
								IsChannelBox: true, SenderID: "10001", SenderName: "Alice", IsSelf: false,
								TimestampMS: int64(date219) * 1000, MsgType: model.MessageTypeText, Visible: true, Content: "unread-219",
							},
						},
						{
							Conversation: store.ConversationRecord{SessionID: forumID, LastMsgPreview: "Alice: read-210"},
							Message: store.MessageRecord{
								SessionID: forumID, SubsessionID: "topic:60", MsgID: 210,
								IsChannelBox: true, SenderID: "10001", SenderName: "Alice", IsSelf: false,
								TimestampMS: int64(date210) * 1000, MsgType: model.MessageTypeText, Visible: true, Content: "read-210",
							},
						},
					},
					NextID:    210,
					Exhausted: false,
				}, nil
			},
		}

		st, svc, _ := setupPR2bHarness(t, backend, getNow)
		if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: channelPlainID,
			Title: "研发群", Membership: contract.MembershipJoined, IsForum: true, CanPost: true,
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		if _, err := svc.SyncConversation(ctx, forumID, "topic:60", 1, true); err != nil {
			t.Fatalf("SyncConversation(topic:60): %v", err)
		}
		code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
			"sessionID": forumID,
			"refresh":   true,
		})
		if code != http.StatusOK {
			t.Fatalf("topic.list(refresh=true) = (%d, %s)", code, body)
		}
		resp := decodeToolData[topicResp](t, body)
		if len(resp.Items) != 1 || resp.Items[0].UnreadCount != 2 || resp.Items[0].ReplyCount != 3 {
			t.Fatalf("initial topic:60 = %+v, want unreadCount=2 replyCount=3", resp.Items)
		}
		return svc, backend
	}

	readTopic60 := func(t *testing.T, svc *tgchannel.UserService) topicItem {
		t.Helper()
		code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{
			"sessionID": forumID,
			"refresh":   false,
		})
		if code != http.StatusOK {
			t.Fatalf("topic.list(refresh=false) = (%d, %s)", code, body)
		}
		resp := decodeToolData[topicResp](t, body)
		for _, it := range resp.Items {
			if it.SubsessionID == "topic:60" {
				return it
			}
		}
		t.Fatalf("topic:60 not found in %+v", resp.Items)
		return topicItem{}
	}

	t.Run("sequential_delete_updates_reply_count_and_preview_without_local_unread_fabrication", func(t *testing.T) {
		svc, backend := setupFixture(t)

		// Delete non-top unread 219 -> replyCount=2, preview stays unread-220 (unread stays server-authoritative until reconcile).
		if err := backend.cb.OnDeleteChannel(ctx, forumID, []int64{219}); err != nil {
			t.Fatalf("OnDeleteChannel(219): %v", err)
		}
		got := readTopic60(t, svc)
		if got.ReplyCount != 2 || got.LastReplyPreview != "Alice: unread-220" {
			t.Fatalf("after deleting 219: %+v, want replyCount=2 preview='Alice: unread-220'", got)
		}

		// Delete top unread 220 -> preview falls back to Alice: read-210.
		if err := backend.cb.OnDeleteChannel(ctx, forumID, []int64{220}); err != nil {
			t.Fatalf("OnDeleteChannel(220): %v", err)
		}
		got = readTopic60(t, svc)
		if got.LastReplyPreview != "Alice: read-210" {
			t.Fatalf("after deleting 220: %+v, want preview='Alice: read-210'", got)
		}

		// Duplicate delete [219, 220] -> idempotent.
		if err := backend.cb.OnDeleteChannel(ctx, forumID, []int64{219, 220}); err != nil {
			t.Fatalf("duplicate OnDeleteChannel([219,220]): %v", err)
		}
		got = readTopic60(t, svc)
		if got.LastReplyPreview != "Alice: read-210" {
			t.Fatalf("after duplicate delete: %+v, want preview='Alice: read-210'", got)
		}
	})

	t.Run("batch_delete_and_repeated_reads", func(t *testing.T) {
		svc, backend := setupFixture(t)

		if err := backend.cb.OnDeleteChannel(ctx, forumID, []int64{219, 220}); err != nil {
			t.Fatalf("OnDeleteChannel([219,220]): %v", err)
		}
		for round := 1; round <= 2; round++ {
			got := readTopic60(t, svc)
			if got.LastReplyPreview != "Alice: read-210" {
				t.Fatalf("batch delete topic.list #%d = %+v, want preview='Alice: read-210'", round, got)
			}
		}

		code, body := callUserToolJSON(t, svc.Service(), "subsession.get", map[string]any{
			"sessionID":    forumID,
			"subsessionID": "topic:60",
		})
		if code != http.StatusOK {
			t.Fatalf("subsession.get = (%d, %s)", code, body)
		}
		sub := decodeToolData[model.Subsession](t, body)
		var sp subPayload
		if err := json.Unmarshal(sub.Payload, &sp); err != nil {
			t.Fatalf("unmarshal subsession payload: %v", err)
		}
		if sub.Content != "Alice: read-210" {
			t.Fatalf("subsession.get = (content=%q), want 'Alice: read-210'", sub.Content)
		}
	})

	t.Run("delete_read_old_message_preserves_unread_count", func(t *testing.T) {
		svc, backend := setupFixture(t)

		if err := backend.cb.OnDeleteChannel(ctx, forumID, []int64{210}); err != nil {
			t.Fatalf("OnDeleteChannel(210): %v", err)
		}
		got := readTopic60(t, svc)
		if got.UnreadCount != 2 || got.ReplyCount != 2 || got.LastReplyPreview != "Alice: unread-220" {
			t.Fatalf("after deleting read 210: %+v, want unreadCount=2 replyCount=2 preview='Alice: unread-220'", got)
		}
	})
}
