package channel_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/rs/zerolog"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func TestHydrateChannelIdentitySenderAvatarAndEmptyMediaReplySnippet(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	ts := now.Add(-5 * time.Minute).UnixMilli()

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	channelID := "-10011223344"
	discID := "-1009900001001"
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:    channelID,
		ChatType:     contract.ChatTypeChannel,
		TGID:         11223344,
		Title:        "Synthetic Broadcast",
		Username:     "synth_broadcast",
		AvatarFileID: "media://file_synth_ch.jpg",
		CanPost:      false,
	}); err != nil {
		t.Fatalf("UpsertConversationMetadata(channel): %v", err)
	}
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:     discID,
		ChatType:      contract.ChatTypeSupergroup,
		TGID:          9900001001,
		Title:         "Synthetic Broadcast Chat",
		CanPost:       true,
		PinnedMsgID:   100,
		LastMsgID:     103,
		LastMsgTimeMS: ts + 3000,
	}); err != nil {
		t.Fatalf("UpsertConversationMetadata(disc): %v", err)
	}
	markThreadCovered(t, st, discID, 0, 100, 103, true)

	// Message 100: channel-identity post with photo only (no caption), numeric SenderName fallback.
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   discID,
		MsgID:       100,
		SenderID:    channelID,
		SenderName:  channelID,
		TimestampMS: ts,
		MsgType:     model.MessageTypeImage,
		Visible:     true,
		Content:     "",
		MediaJSON:   `[{"type":"image","url":"media://file_post_img.jpg"}]`,
	}); err != nil {
		t.Fatalf("UpsertMessage(100): %v", err)
	}
	// Message 101: reply to media-only message 100.
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    discID,
		MsgID:        101,
		SenderID:     "20001",
		SenderName:   "Bob",
		TimestampMS:  ts + 1000,
		MsgType:      model.MessageTypeText,
		Visible:      true,
		Content:      "replying to image",
		ReplyToMsgID: 100,
	}); err != nil {
		t.Fatalf("UpsertMessage(101): %v", err)
	}
	// Message 102: captioned photo, and 103 replies to 102.
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   discID,
		MsgID:       102,
		SenderID:    channelID,
		SenderName:  "Synthetic Broadcast",
		TimestampMS: ts + 2000,
		MsgType:     model.MessageTypeImage,
		Visible:     true,
		Content:     "Release notes",
		MediaJSON:   `[{"type":"image","url":"media://file_post_img2.jpg"}]`,
	}); err != nil {
		t.Fatalf("UpsertMessage(102): %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    discID,
		MsgID:        103,
		SenderID:     "20001",
		SenderName:   "Bob",
		TimestampMS:  ts + 3000,
		MsgType:      model.MessageTypeText,
		Visible:      true,
		Content:      "thanks",
		ReplyToMsgID: 102,
	}); err != nil {
		t.Fatalf("UpsertMessage(103): %v", err)
	}

	mgr, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(t.TempDir(), "media"),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateStopped},
	}
	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:987654321",
		BoundTGID:  987654321,
		MorningURL: "http://127.0.0.1:18080",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		Store:      st,
		Media:      mgr,
		Backend:    backend,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	t.Cleanup(svc.StopBackground)

	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": discID,
		"before":    "END",
		"limit":     10,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list = (%d, %s)", code, body)
	}
	type msgListResp struct {
		Items []model.Message `json:"items"`
	}
	listResp := decodeToolData[msgListResp](t, body)
	byID := make(map[string]model.Message)
	for _, m := range listResp.Items {
		byID[m.ID] = m
	}

	// B4: Channel-identity message 100 MUST hydrate senderAvatarURL, senderUsername, and non-numeric senderName.
	m100 := byID["100"]
	var env100 contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(m100.Payload), &env100); err != nil || env100.Telegram == nil {
		t.Fatalf("unmarshal m100 payload: %v", err)
	}
	if env100.Telegram.SenderAvatarURL != "media://file_synth_ch.jpg" {
		t.Fatalf("B4: m100 senderAvatarURL = %q, want media://file_synth_ch.jpg", env100.Telegram.SenderAvatarURL)
	}
	if env100.Telegram.SenderUsername != "synth_broadcast" {
		t.Fatalf("B4: m100 senderUsername = %q, want synth_broadcast", env100.Telegram.SenderUsername)
	}
	if m100.SenderName != "Synthetic Broadcast" {
		t.Fatalf("B4: m100 senderName = %q, want Synthetic Broadcast", m100.SenderName)
	}

	// B3: Reply to media-only message 100 MUST have mediaType="image" and snippet="" (NOT "[image]").
	m101 := byID["101"]
	var env101 contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(m101.Payload), &env101)
	if env101.Telegram == nil || env101.Telegram.Reply == nil {
		t.Fatalf("m101 missing Reply")
	}
	if env101.Telegram.Reply.MediaType != model.MessageTypeImage || env101.Telegram.Reply.Snippet != "" {
		t.Fatalf("B3: m101 reply = %+v, want MediaType=image Snippet=\"\"", env101.Telegram.Reply)
	}
	if env101.Telegram.Reply.SenderName != "Synthetic Broadcast" || env101.Telegram.Reply.SenderUsername != "synth_broadcast" {
		t.Fatalf("B4: m101 reply sender = (%q, %q), want (Synthetic Broadcast, synth_broadcast)", env101.Telegram.Reply.SenderName, env101.Telegram.Reply.SenderUsername)
	}

	// B3: Reply to captioned photo 102 MUST preserve caption snippet.
	m103 := byID["103"]
	var env103 contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(m103.Payload), &env103)
	if env103.Telegram == nil || env103.Telegram.Reply == nil || env103.Telegram.Reply.Snippet != "Release notes" {
		t.Fatalf("B3: m103 captioned reply = %+v, want Snippet=\"Release notes\"", env103.Telegram)
	}

	// B3: Local pinned message summary for media-only message 100 MUST have mediaType="image" and snippet="".
	code, pinBody := callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID": discID,
		"limit":     10,
	})
	if code != http.StatusOK {
		t.Fatalf("message.pinned = (%d, %s)", code, pinBody)
	}
	pinResp := decodeToolData[tgchannel.PinnedMessagesResponse](t, pinBody)
	if len(pinResp.Items) != 1 || pinResp.Items[0].MediaType != model.MessageTypeImage || pinResp.Items[0].Snippet != "" {
		t.Fatalf("B3: pinned media-only summary = %+v, want MediaType=image Snippet=\"\"", pinResp.Items)
	}
	if pinResp.Items[0].SenderName != "Synthetic Broadcast" || pinResp.Items[0].SenderUsername != "synth_broadcast" {
		t.Fatalf("B4: pinned channel sender = (%q, %q)", pinResp.Items[0].SenderName, pinResp.Items[0].SenderUsername)
	}
}

func TestHiddenMembersSupergroupProtectedAndSelfHealed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	ts := now.Add(-5 * time.Minute).UnixMilli()
	groupID := "-1009900002002"

	adminMembers := make([]store.GroupMemberRecord, 0, 20)
	adminUsers := make([]store.UserRecord, 0, 20)
	for i := 1; i <= 20; i++ {
		uid := "7000" + string(rune('0'+i/10)) + string(rune('0'+i%10))
		role := "admin"
		if i == 1 {
			role = "owner"
		}
		adminMembers = append(adminMembers, store.GroupMemberRecord{SessionID: groupID, UserID: uid, Role: role})
		adminUsers = append(adminUsers, store.UserRecord{UserID: uid, FirstName: "Admin", UpdatedAt: ts})
	}

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{
					SessionID:     groupID,
					ChatType:      contract.ChatTypeSupergroup,
					TGID:          9900002002,
					Title:         "Synthetic Supergroup",
					MemberCount:   6400,
					OnlineCount:   310,
					CanPost:       true,
					LastMsgID:     500,
					LastMsgTimeMS: ts,
				},
			},
		},
		members: map[string]mtproto.GroupMembersResult{
			groupID: {
				// Simulate hidden-members supergroup returning only 20 admins!
				TotalCount: 20,
				Complete:   true,
				Users:      adminUsers,
				Members:    adminMembers,
			},
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	// --- Case 1: Hidden-members supergroup (6400 members, 310 online) MUST NOT be overwritten to 20 (Stage 2 deleted per M7!) ---
	if err := svc.BootstrapAsync(ctx); err != nil {
		t.Fatalf("BootstrapAsync: %v", err)
	}
	if backend.fetchGroupMembersCalls.Load() != 0 {
		t.Fatalf("M7 violation: BootstrapAsync called FetchGroupMembers %d times, want 0", backend.fetchGroupMembersCalls.Load())
	}

	conv, ok, err := st.GetConversation(ctx, groupID)
	if err != nil || !ok {
		t.Fatalf("GetConversation: %v %v", ok, err)
	}
	if conv.MemberCount != 6400 {
		t.Fatalf("B1: after BootstrapAsync got member_count=%d, want 6400", conv.MemberCount)
	}

	// --- Case 2: Polluted legacy DB (member_count=11, members_partial=false) self-heals via peer.profile ---
	if _, err := st.UpdateConversationMemberSummary(ctx, groupID, 11, false, now.UnixMilli()); err != nil {
		t.Fatalf("pollute member summary: %v", err)
	}
	if _, err := st.ReplaceGroupMembers(ctx, groupID, adminMembers[:11]); err != nil {
		t.Fatalf("seed polluted members: %v", err)
	}
	seqBeforeProfile, _ := st.DirectorySeq(ctx)
	profileEventsBefore := countPR2bSessionStateEvents(getEvents, groupID, "", "profile")

	backend.fetchPeerProfileFn = func(_ context.Context, _ tgid.Peer) (mtproto.PeerProfileResult, error) {
		return mtproto.PeerProfileResult{
			Conversation: &store.ConversationRecord{
				SessionID:   groupID,
				ChatType:    contract.ChatTypeSupergroup,
				TGID:        9900002002,
				Title:       "Synthetic Supergroup",
				MemberCount: 6400,
				OnlineCount: 520,
				CanPost:     true,
			},
			OnlineCount:    520,
			CanViewMembers: false,
			CanPost:        true,
		}, nil
	}

	code, profBody := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{
		"peerID":  groupID,
		"refresh": true,
	})
	if code != http.StatusOK {
		t.Fatalf("peer.profile = (%d, %s)", code, profBody)
	}
	conv, _, _ = st.GetConversation(ctx, groupID)
	if conv.MemberCount != 6400 || !conv.MembersPartial {
		t.Fatalf("B1 self-heal via peer.profile: got member_count=%d members_partial=%v, want (6400, true)", conv.MemberCount, conv.MembersPartial)
	}
	seqAfterProfile, _ := st.DirectorySeq(ctx)
	if seqAfterProfile <= seqBeforeProfile {
		t.Fatalf("B1 self-heal via peer.profile did not bump directory_seq: before=%d after=%d", seqBeforeProfile, seqAfterProfile)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, groupID, "", "profile") > profileEventsBefore
	}, "telegram.session_state.updated{changed:[profile]} from peer.profile self-heal")

	// --- Case 3: Polluted legacy DB (member_count=11, members_partial=false) self-heals via SyncDialogs ---
	if _, err := st.UpdateConversationMemberSummary(ctx, groupID, 11, false, now.UnixMilli()); err != nil {
		t.Fatalf("pollute member summary again: %v", err)
	}
	seqBeforeSync, _ := st.DirectorySeq(ctx)
	profileEventsBeforeSync := countPR2bSessionStateEvents(getEvents, groupID, "", "profile")

	if err := svc.SyncDirectory(ctx); err != nil {
		t.Fatalf("SyncDirectory: %v", err)
	}
	conv, _, _ = st.GetConversation(ctx, groupID)
	if conv.MemberCount != 6400 || !conv.MembersPartial {
		t.Fatalf("B1 self-heal via SyncDialogs: got member_count=%d members_partial=%v, want (6400, true)", conv.MemberCount, conv.MembersPartial)
	}
	seqAfterSync, _ := st.DirectorySeq(ctx)
	if seqAfterSync <= seqBeforeSync {
		t.Fatalf("B1 self-heal via SyncDialogs did not bump directory_seq: before=%d after=%d", seqBeforeSync, seqAfterSync)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, groupID, "", "profile") > profileEventsBeforeSync
	}, "telegram.session_state.updated{changed:[profile]} from SyncDialogs self-heal")
}

func TestSessionOnlineCountReadInboxAndIncrementalMarkRead(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	ts := now.Add(-5 * time.Minute).UnixMilli()
	groupID := "-1009900001001"

	var srvTopicRead, srvTopicUnread, srvConvUnread int64 = 100, 2, 4
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchPeerDialogReadStateFn: func(_ context.Context, peer tgid.Peer) (mtproto.PeerDialogReadState, error) {
			return mtproto.PeerDialogReadState{
				SessionID:      peer.SessionID(),
				ReadInboxMaxID: 100,
				UnreadCount:    int(srvConvUnread),
				TopMessage:     104,
			}, nil
		},
		fetchForumTopicsByIDFn: func(_ context.Context, peer tgid.Peer, topicIDs []int) ([]mtproto.ForumTopicReadState, error) {
			return []mtproto.ForumTopicReadState{{
				SessionID:      peer.SessionID(),
				TopicID:        10,
				SubsessionID:   "topic:10",
				ReadInboxMaxID: srvTopicRead,
				UnreadCount:    int(srvTopicUnread),
				TopMessage:     104,
			}}, nil
		},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:      groupID,
		ChatType:       contract.ChatTypeSupergroup,
		TGID:           9900001001,
		Title:          "Synthetic Broadcast Chat",
		IsForum:        true,
		MemberCount:    2450,
		OnlineCount:    128,
		UnreadCount:    4,
		ReadInboxMaxID: 100,
		LastMsgID:      104,
		CanPost:        true,
	}); err != nil {
		t.Fatalf("UpsertConversationMetadata: %v", err)
	}
	_ = st.SetConversationTopicsSyncedAt(ctx, groupID, now.UnixMilli())
	if err := st.UpsertTopic(ctx, store.TopicRecord{
		SessionID:      groupID,
		SubsessionID:   "topic:10",
		AnchorMsgID:    10,
		Title:          "Topic A",
		UnreadCount:    2,
		ReadInboxMaxID: 100,
		LastReplyMsgID: 104,
	}); err != nil {
		t.Fatalf("UpsertTopic: %v", err)
	}
	for id := int64(101); id <= 104; id++ {
		subID := ""
		if id == 102 || id == 104 {
			subID = "topic:10"
		}
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID:    groupID,
			MsgID:        id,
			SubsessionID: subID,
			SenderID:     "20001",
			SenderName:   "Bob",
			TimestampMS:  ts + id*1000,
			MsgType:      model.MessageTypeText,
			Visible:      true,
			Content:      "hello",
		}); err != nil {
			t.Fatalf("UpsertMessage(%d): %v", id, err)
		}
	}

	// 1. session.get MUST expose onlineCount=128 and readInboxMaxID=100, and topic.list MUST expose topic readInboxMaxID=100.
	code, getBody := callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": groupID})
	if code != http.StatusOK {
		t.Fatalf("session.get = (%d, %s)", code, getBody)
	}
	sess := decodeToolData[model.Session](t, getBody)
	sp := decodeSessionTelegramPayload(t, sess)
	if sp.OnlineCount != 128 || sp.ReadInboxMaxID != 100 {
		t.Fatalf("P2/P3: session.get onlineCount=%d readInboxMaxID=%d, want (128, 100)", sp.OnlineCount, sp.ReadInboxMaxID)
	}
	assertTopicListReadInbox := func(wantReadInbox int64, wantUnread int) {
		t.Helper()
		tCode, tBody := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": groupID})
		if tCode != http.StatusOK {
			t.Fatalf("topic.list = (%d, %s)", tCode, tBody)
		}
		type topicListReadInboxResp struct {
			Items []struct {
				SubsessionID   string `json:"subsessionID"`
				UnreadCount    int    `json:"unreadCount"`
				ReadInboxMaxID int64  `json:"readInboxMaxID"`
			} `json:"items"`
		}
		tl := decodeToolData[topicListReadInboxResp](t, tBody)
		if len(tl.Items) != 1 || tl.Items[0].SubsessionID != "topic:10" {
			t.Fatalf("topic.list items = %+v, want single topic:10", tl.Items)
		}
		if tl.Items[0].ReadInboxMaxID != wantReadInbox || tl.Items[0].UnreadCount != wantUnread {
			t.Fatalf("M3: topic.list readInboxMaxID=%d unreadCount=%d, want (%d, %d)",
				tl.Items[0].ReadInboxMaxID, tl.Items[0].UnreadCount, wantReadInbox, wantUnread)
		}
	}
	assertTopicListReadInbox(100, 2)

	// 2. Incremental session.mark_read(maxMessageID=102, subsessionID=topic:10) calls MarkTopicRead,
	// reconciles server-authoritative counts (topic=(102,1), conv=(100,3)),
	// leaves conv.readInboxMaxID untouched (MF-8), and emits read_inbox event.
	srvTopicRead, srvTopicUnread, srvConvUnread = 102, 1, 3
	code, mrBody := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    groupID,
		"subsessionID": "topic:10",
		"maxMessageID": "102",
	})
	if code != http.StatusOK {
		t.Fatalf("session.mark_read(102) = (%d, %s)", code, mrBody)
	}
	if backend.markTopicReadCalls.Load() != 1 || backend.markReadCalls.Load() != 0 {
		t.Fatalf("expected 1 MarkTopicRead and 0 MarkRead, got (%d, %d)", backend.markTopicReadCalls.Load(), backend.markReadCalls.Load())
	}
	conv, _, _ := st.GetConversation(ctx, groupID)
	if conv.ReadInboxMaxID != 100 || conv.UnreadCount != 3 {
		t.Fatalf("after incremental topic mark_read(102): conv=(%d,%d), want (100, 3) (MF-8 preserves conv.ReadInboxMaxID)", conv.ReadInboxMaxID, conv.UnreadCount)
	}
	topic, _, _ := st.GetTopic(ctx, groupID, "topic:10")
	if topic.ReadInboxMaxID != 102 || topic.UnreadCount != 1 {
		t.Fatalf("topic after incremental mark_read(102): readInbox=%d unread=%d, want (102, 1)", topic.ReadInboxMaxID, topic.UnreadCount)
	}
	assertTopicListReadInbox(102, 1)
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, groupID, "", "read_inbox") >= 1
	}, "telegram.session_state.updated{changed:[read_inbox]}")

	// 3. Catching up topic:10 to 104 zeros topic:10 unreadCount and leaves General's 2 unread intact on parent conv.
	srvTopicRead, srvTopicUnread, srvConvUnread = 104, 0, 2
	code, mrBody = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    groupID,
		"subsessionID": "topic:10",
		"maxMessageID": "104",
	})
	if code != http.StatusOK {
		t.Fatalf("session.mark_read(104) = (%d, %s)", code, mrBody)
	}
	conv, _, _ = st.GetConversation(ctx, groupID)
	topic, _, _ = st.GetTopic(ctx, groupID, "topic:10")
	if conv.ReadInboxMaxID != 100 || conv.UnreadCount != 2 || topic.ReadInboxMaxID != 104 || topic.UnreadCount != 0 {
		t.Fatalf("after catchup mark_read(104): conv=(%d,%d) topic=(%d,%d), want (100,2)/(104,0)", conv.ReadInboxMaxID, conv.UnreadCount, topic.ReadInboxMaxID, topic.UnreadCount)
	}
	assertTopicListReadInbox(104, 0)
}

// M1: Invalid/unknown subsessionID or topic with no LastReplyMsgID MUST fail before upstream MarkRead,
// and local DB failure MUST roll back BOTH conversation and topic updates and emit NO read_inbox event.
func TestSessionMarkReadValidatesSubsessionAndCommitsAtomically(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC)
	forumID := "-1001234567890"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:      forumID,
		ChatType:       contract.ChatTypeSupergroup,
		TGID:           1234567890,
		Title:          "Forum",
		IsForum:        true,
		UnreadCount:    4,
		ReadInboxMaxID: 100,
		LastMsgID:      104,
		CanPost:        true,
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	if err := st.UpsertTopic(ctx, store.TopicRecord{
		SessionID:      forumID,
		SubsessionID:   "topic:10",
		AnchorMsgID:    10,
		Title:          "Topic 10",
		UnreadCount:    2,
		ReadInboxMaxID: 100,
		LastReplyMsgID: 104,
	}); err != nil {
		t.Fatalf("seed topic:10: %v", err)
	}
	if err := st.UpsertTopic(ctx, store.TopicRecord{
		SessionID:      forumID,
		SubsessionID:   "topic:20",
		AnchorMsgID:    20,
		Title:          "Empty Topic",
		UnreadCount:    0,
		ReadInboxMaxID: 0,
		LastReplyMsgID: 0,
	}); err != nil {
		t.Fatalf("seed topic:20: %v", err)
	}

	// 1. Invalid format "garbage" -> error before upstream MarkRead, DB unchanged.
	code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    forumID,
		"subsessionID": "garbage",
	})
	if code == http.StatusOK {
		t.Fatalf("mark_read(garbage) unexpectedly succeeded: %s", body)
	}
	// 2. Non-existent topic "topic:999" -> error before upstream MarkRead, DB unchanged.
	code, body = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    forumID,
		"subsessionID": "topic:999",
	})
	if code == http.StatusOK {
		t.Fatalf("mark_read(topic:999) unexpectedly succeeded: %s", body)
	}
	// 3. Existing topic:20 with LastReplyMsgID == 0 and omitted maxMessageID -> 400 before upstream MarkRead.
	code, body = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    forumID,
		"subsessionID": "topic:20",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("mark_read(topic:20 omitted max) = (%d, %s), want 400", code, body)
	}
	// 3b. Existing empty topic:20 with explicit maxMessageID="104" -> 400 before upstream MarkRead!
	code, body = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    forumID,
		"subsessionID": "topic:20",
		"maxMessageID": "104",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("mark_read(topic:20 explicit maxMessageID=104) = (%d, %s), want 400", code, body)
	}
	// 3c. Existing topic:10 with out-of-bounds maxMessageID > max(LastReplyMsgID, maxStored) (105 > 104) -> 400 before upstream MarkTopicRead!
	code, body = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    forumID,
		"subsessionID": "topic:10",
		"maxMessageID": "105",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("mark_read(topic:10 out-of-bounds maxMessageID=105) = (%d, %s), want 400", code, body)
	}
	// 3d. Internal "topic:1" MUST be rejected externally with 400 (boundary hiding, SPEC v2.1 §2.3).
	code, body = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    forumID,
		"subsessionID": "topic:1",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("mark_read(topic:1 external) = (%d, %s), want 400", code, body)
	}

	if backend.markReadCalls.Load() != 0 || backend.markTopicReadCalls.Load() != 0 {
		t.Fatalf("upstream markRead/markTopicRead called (%d, %d) for invalid subsession requests, want (0, 0)",
			backend.markReadCalls.Load(), backend.markTopicReadCalls.Load())
	}
	conv, _, _ := st.GetConversation(ctx, forumID)
	topic10, _, _ := st.GetTopic(ctx, forumID, "topic:10")
	topic20, _, _ := st.GetTopic(ctx, forumID, "topic:20")
	if conv.ReadInboxMaxID != 100 || conv.UnreadCount != 4 || topic10.ReadInboxMaxID != 100 || topic10.UnreadCount != 2 || topic20.ReadInboxMaxID != 0 {
		t.Fatalf("state mutated on rejected requests: conv=(%d,%d) topic10=(%d,%d) topic20=(%d)",
			conv.ReadInboxMaxID, conv.UnreadCount, topic10.ReadInboxMaxID, topic10.UnreadCount, topic20.ReadInboxMaxID)
	}
	if countPR2bSessionStateEvents(getEvents, forumID, "", "read_inbox") != 0 {
		t.Fatalf("read_inbox event emitted on rejected requests")
	}

	// 4. Inject SQLite failure on topics update: MUST return error, roll back conversations update, and emit NO read_inbox event.
	if _, err := st.DB().ExecContext(ctx, `CREATE TRIGGER fail_topic BEFORE UPDATE OF read_inbox_max_id ON topics BEGIN SELECT RAISE(ABORT, 'readonly'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	code, body = callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    forumID,
		"subsessionID": "topic:10",
	})
	if code == http.StatusOK {
		t.Fatalf("mark_read under topics write failure unexpectedly succeeded: %s", body)
	}
	conv, _, _ = st.GetConversation(ctx, forumID)
	topic10, _, _ = st.GetTopic(ctx, forumID, "topic:10")
	if conv.ReadInboxMaxID != 100 || conv.UnreadCount != 4 || topic10.ReadInboxMaxID != 100 || topic10.UnreadCount != 2 {
		t.Fatalf("tx did not roll back atomically: conv=(%d,%d) topic=(%d,%d), want (100,4)/(100,2)",
			conv.ReadInboxMaxID, conv.UnreadCount, topic10.ReadInboxMaxID, topic10.UnreadCount)
	}
	if countPR2bSessionStateEvents(getEvents, forumID, "", "read_inbox") != 0 {
		t.Fatalf("read_inbox event emitted despite tx rollback")
	}
}

// M5 + M6: Outgoing channel-identity message (Out=true, negative SenderID) MUST hydrate channel avatar/username
// (never personal self avatar/username) while preserving IsSelf=true; and legacy "[image]" placeholders in
// persisted cross-session and same-session snapshots MUST be sanitized to "" without touching real text or explicit quotes.
func TestOutgoingChannelIdentityAndLegacySnapshotSanitization(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)
	ts := now.Add(-5 * time.Minute).UnixMilli()

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	senderChanID := "-1001122334455"
	groupID := "-1001234567890"
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:    senderChanID,
		ChatType:     contract.ChatTypeChannel,
		TGID:         1122334455,
		Title:        "Sender Channel",
		Username:     "senderchan",
		AvatarFileID: "media://file_chan.jpg",
	}); err != nil {
		t.Fatalf("seed sender channel: %v", err)
	}
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:     groupID,
		ChatType:      contract.ChatTypeSupergroup,
		TGID:          1234567890,
		Title:         "Discussion Group",
		CanPost:       true,
		LastMsgID:     204,
		LastMsgTimeMS: ts + 4000,
	}); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	markThreadCovered(t, st, groupID, 0, 200, 204, true)

	// M5: MapTGMessage with Out=true and FromID=PeerChannel(1122334455) without sender channel entity in batch.
	tgMsg := &tg.Message{
		ID:      200,
		Out:     true,
		PeerID:  &tg.PeerChannel{ChannelID: 1234567890},
		FromID:  &tg.PeerChannel{ChannelID: 1122334455},
		Date:    int(ts / 1000),
		Message: "posted as channel",
	}
	mapped, err := mapper.MapTGMessage(ctx, tgMsg, tg.Entities{}, 987654321, "personal", nil)
	if err != nil {
		t.Fatalf("MapTGMessage: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, mapped.Message); err != nil {
		t.Fatalf("UpsertMessage(200): %v", err)
	}

	// M6: Legacy cross-session reply snapshot with "[image]" placeholder (not explicit quote).
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:           groupID,
		MsgID:               201,
		SenderID:            "20001",
		SenderName:          "Bob",
		TimestampMS:         ts + 1000,
		MsgType:             model.MessageTypeText,
		Visible:             true,
		Content:             "cross-session reply",
		ReplyToMsgID:        8,
		ReplyToPeerID:       senderChanID,
		ReplyToSnapshotJSON: `{"sessionID":"-1001122334455","messageID":"8","senderID":"-1001122334455","senderName":"Sender Channel","mediaType":"image","snippet":"[image]"}`,
		PayloadJSON:         `{"quote":{"messageID":"8","type":"image","content":"[image]"},"telegram":{}}`,
	}); err != nil {
		t.Fatalf("UpsertMessage(201): %v", err)
	}
	// M6: Legacy same-session missing-target snapshot with "[video]" placeholder.
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:           groupID,
		MsgID:               202,
		SenderID:            "20001",
		SenderName:          "Bob",
		TimestampMS:         ts + 2000,
		MsgType:             model.MessageTypeText,
		Visible:             true,
		Content:             "missing target reply",
		ReplyToMsgID:        7,
		ReplyToSnapshotJSON: `{"messageID":"7","senderID":"20001","senderName":"Bob","mediaType":"video","snippet":"[video]"}`,
	}); err != nil {
		t.Fatalf("UpsertMessage(202): %v", err)
	}
	// M6: Explicit quote whose quoted text happens to be "[image]" MUST NOT be stripped!
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:           groupID,
		MsgID:               203,
		SenderID:            "20001",
		SenderName:          "Bob",
		TimestampMS:         ts + 3000,
		MsgType:             model.MessageTypeText,
		Visible:             true,
		Content:             "explicit quote",
		ReplyToMsgID:        9,
		ReplyToPeerID:       senderChanID,
		ReplyToIsQuote:      true,
		QuoteText:           "[image]",
		ReplyToSnapshotJSON: `{"sessionID":"-1001122334455","messageID":"9","mediaType":"image","snippet":"[image]","isQuote":true}`,
	}); err != nil {
		t.Fatalf("UpsertMessage(203): %v", err)
	}
	// M6: Real caption text MUST NOT be stripped!
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:           groupID,
		MsgID:               204,
		SenderID:            "20001",
		SenderName:          "Bob",
		TimestampMS:         ts + 4000,
		MsgType:             model.MessageTypeText,
		Visible:             true,
		Content:             "captioned cross reply",
		ReplyToMsgID:        10,
		ReplyToPeerID:       senderChanID,
		ReplyToSnapshotJSON: `{"sessionID":"-1001122334455","messageID":"10","mediaType":"image","snippet":"Real caption"}`,
	}); err != nil {
		t.Fatalf("UpsertMessage(204): %v", err)
	}

	mgr, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(t.TempDir(), "media"),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	backend := &fakeUserBackend{
		self: mtproto.UserProfile{
			ID:           987654321,
			Username:     "personal",
			FirstName:    "Me",
			AvatarFileID: "media://file_personal.jpg",
			DCID:         5,
		},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateStopped},
	}
	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:987654321",
		BoundTGID:  987654321,
		MorningURL: "http://127.0.0.1:18080",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		Store:      st,
		Media:      mgr,
		Backend:    backend,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	t.Cleanup(svc.StopBackground)

	// M5 check via message.get.
	code, getBody := callUserToolJSON(t, svc.Service(), model.ToolMessageGet, map[string]any{
		"sessionID": groupID,
		"messageID": "200",
	})
	if code != http.StatusOK {
		t.Fatalf("message.get(200) = (%d, %s)", code, getBody)
	}
	m200 := decodeToolData[model.Message](t, getBody)
	var env200 contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(m200.Payload), &env200); err != nil || env200.Telegram == nil {
		t.Fatalf("unmarshal m200 payload: %v", err)
	}
	if !m200.IsSelf {
		t.Fatalf("M5: expected IsSelf=true preserved for Out=true channel message")
	}
	if m200.SenderID != senderChanID || m200.SenderName != "Sender Channel" {
		t.Fatalf("M5: sender = (%q, %q), want (%q, Sender Channel)", m200.SenderID, m200.SenderName, senderChanID)
	}
	if env200.Telegram.SenderAvatarURL != "media://file_chan.jpg" || env200.Telegram.SenderUsername != "senderchan" {
		t.Fatalf("M5: Out=true channel identity leaked personal profile: avatar=%q username=%q, want (media://file_chan.jpg, senderchan)",
			env200.Telegram.SenderAvatarURL, env200.Telegram.SenderUsername)
	}

	// M6 checks via message.list.
	code, listBody := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": groupID,
		"before":    "END",
		"limit":     10,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list = (%d, %s)", code, listBody)
	}
	type msgListResp struct {
		Items []model.Message `json:"items"`
	}
	listResp := decodeToolData[msgListResp](t, listBody)
	byID := make(map[string]model.Message)
	for _, m := range listResp.Items {
		byID[m.ID] = m
	}

	var env201 contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(byID["201"].Payload), &env201)
	if env201.Telegram == nil || env201.Telegram.Reply == nil || env201.Telegram.Reply.Snippet != "" {
		t.Fatalf("M6: cross-session legacy [image] not stripped: %+v", env201.Telegram)
	}
	if env201.Quote != nil && env201.Quote.Content != "" {
		t.Fatalf("M6: cross-session legacy quote.content not stripped: %+v", env201.Quote)
	}

	var env202 contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(byID["202"].Payload), &env202)
	if env202.Telegram == nil || env202.Telegram.Reply == nil || env202.Telegram.Reply.Snippet != "" {
		t.Fatalf("M6: same-session missing-target legacy [video] not stripped: %+v", env202.Telegram)
	}

	var env203 contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(byID["203"].Payload), &env203)
	if env203.Telegram == nil || env203.Telegram.Reply == nil || !env203.Telegram.Reply.IsQuote || env203.Telegram.Reply.Snippet != "[image]" {
		t.Fatalf("M6: explicit quote [image] was wrongly stripped: %+v", env203.Telegram)
	}

	var env204 contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(byID["204"].Payload), &env204)
	if env204.Telegram == nil || env204.Telegram.Reply == nil || env204.Telegram.Reply.Snippet != "Real caption" {
		t.Fatalf("M6: real caption was wrongly stripped: %+v", env204.Telegram)
	}
}

// M6 (R2): BotService.ProcessUpdate receiving photo replies with caption "", "[image]", and "caption"
// (target missing locally, no explicit quote) MUST read back "", "[image]", and "caption" via message.get
// without leaking internal _v metadata.
func TestBotProcessUpdatePreservesLiteralImageCaption(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tgSrv.Close()

	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "bot.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	client, err := botapi.NewClient("7123456:SYNTH_R2_TEST", botapi.WithBaseURL(tgSrv.URL))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	mgr, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(dir, "media"),
		Fetcher:    &media.BotAPIFetcher{Client: client},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	bs, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
		Label:      "Ops Bot",
		MorningURL: "http://127.0.0.1:18080",
		StateDir:   filepath.Join(dir, "state"),
		Store:      st,
		Media:      mgr,
		BotClient:  client,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	if err := bs.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	chat := botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"}
	from := &botapi.User{ID: 42, FirstName: "Alice"}

	cases := []struct {
		updateID     int64
		msgID        int64
		repliedMsgID int64
		caption      string
		wantSnippet  string
	}{
		{updateID: 1, msgID: 11, repliedMsgID: 7, caption: "", wantSnippet: ""},
		{updateID: 2, msgID: 12, repliedMsgID: 8, caption: "[image]", wantSnippet: "[image]"},
		{updateID: 3, msgID: 13, repliedMsgID: 9, caption: "caption", wantSnippet: "caption"},
	}

	for _, tc := range cases {
		upd := botapi.Update{
			UpdateID: tc.updateID,
			Message: &botapi.Message{
				MessageID: tc.msgID,
				Date:      now.Unix() + tc.updateID,
				Chat:      chat,
				From:      from,
				Text:      "reply",
				ReplyToMessage: &botapi.Message{
					MessageID: tc.repliedMsgID,
					Date:      now.Unix() - 10,
					Chat:      chat,
					From:      from,
					Photo:     []botapi.PhotoSize{{FileID: "p1", FileUniqueID: "pu1", Width: 640, Height: 480}},
					Caption:   tc.caption,
				},
			},
		}
		if err := bs.ProcessUpdate(ctx, &upd); err != nil {
			t.Fatalf("ProcessUpdate(%d): %v", tc.msgID, err)
		}
	}

	for _, tc := range cases {
		code, body := callUserToolJSON(t, bs.Service(), model.ToolMessageGet, map[string]any{
			"sessionID": "42",
			"messageID": strconv.FormatInt(tc.msgID, 10),
		})
		if code != http.StatusOK {
			t.Fatalf("message.get(%d) = (%d, %s)", tc.msgID, code, body)
		}
		if strings.Contains(string(body), `"_v"`) {
			t.Fatalf("message.get(%d) leaked internal _v field: %s", tc.msgID, body)
		}
		msg := decodeToolData[model.Message](t, body)
		var env contract.MessagePayloadEnvelope
		if err := json.Unmarshal([]byte(msg.Payload), &env); err != nil {
			t.Fatalf("unmarshal payload(%d): %v", tc.msgID, err)
		}
		if env.Telegram == nil || env.Telegram.Reply == nil {
			t.Fatalf("message.get(%d) missing telegram.reply: %s", tc.msgID, string(msg.Payload))
		}
		if env.Telegram.Reply.MediaType != model.MessageTypeImage {
			t.Fatalf("msg %d Reply.MediaType = %q, want image", tc.msgID, env.Telegram.Reply.MediaType)
		}
		if env.Telegram.Reply.Snippet != tc.wantSnippet {
			t.Fatalf("msg %d (caption=%q) Reply.Snippet = %q, want %q", tc.msgID, tc.caption, env.Telegram.Reply.Snippet, tc.wantSnippet)
		}
		gotQuote := ""
		if env.Quote != nil {
			gotQuote = env.Quote.Content
		}
		if gotQuote != tc.wantSnippet {
			t.Fatalf("msg %d (caption=%q) quote.content = %q, want %q", tc.msgID, tc.caption, gotQuote, tc.wantSnippet)
		}
	}
}

// M1 & M2 (R3):
// 1. Passing maxMessageID < topic.AnchorMsgID (e.g. topic:103, maxMessageID=102) MUST fail 400 before MarkRead.
// 2. Interleaved main-timeline msg 105 + topic:10 msg 106:
//   - Late lower-watermark same-top snapshot (100,5,106) arriving after (104,1,106) MUST keep topic unread=1.
//   - Lower-watermark interleaved SyncDirectory snapshot (100,5,106) after local mark_read(104) MUST yield session unread=2, topic unread=1.
func TestWaveAR3TopicLowerBoundAndInterleavedUnread(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
	ts := now.Add(-2 * time.Minute).UnixMilli()
	forumID := "-1001234567890"

	t.Run("M1_reject_max_before_topic_anchor", func(t *testing.T) {
		fb := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		}
		st, us, getEvents := setupPR2bHarness(t, fb, func() time.Time { return now })
		if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
			SessionID:      forumID,
			ChatType:       contract.ChatTypeSupergroup,
			TGID:           1234567890,
			Title:          "Forum",
			IsForum:        true,
			UnreadCount:    4,
			ReadInboxMaxID: 100,
			LastMsgID:      104,
			LastMsgTimeMS:  ts,
			CanPost:        true,
		}); err != nil {
			t.Fatalf("seed conv: %v", err)
		}
		if err := st.UpsertTopic(ctx, store.TopicRecord{
			SessionID:      forumID,
			SubsessionID:   "topic:103",
			AnchorMsgID:    103,
			Title:          "Topic 103",
			UnreadCount:    1,
			ReadInboxMaxID: 0,
			LastReplyMsgID: 104,
		}); err != nil {
			t.Fatalf("seed topic:103: %v", err)
		}
		eventsBefore := len(getEvents())

		code, body := callUserToolJSON(t, us.Service(), "session.mark_read", map[string]any{
			"sessionID":    forumID,
			"subsessionID": "topic:103",
			"maxMessageID": "102",
		})
		if code != http.StatusBadRequest {
			t.Fatalf("mark_read(topic:103, max=102) = (%d, %s), want 400", code, body)
		}
		if markCalls := fb.markReadCalls.Load(); markCalls != 0 {
			t.Fatalf("upstream MarkRead calls = %d, want 0", markCalls)
		}
		conv, _, _ := st.GetConversation(ctx, forumID)
		if conv.ReadInboxMaxID != 100 || conv.UnreadCount != 4 {
			t.Fatalf("conv = (%d, %d), want (100, 4)", conv.ReadInboxMaxID, conv.UnreadCount)
		}
		topic, _, _ := st.GetTopic(ctx, forumID, "topic:103")
		if topic.ReadInboxMaxID != 0 || topic.UnreadCount != 1 {
			t.Fatalf("topic = (%d, %d), want (0, 1)", topic.ReadInboxMaxID, topic.UnreadCount)
		}
		if got := len(getEvents()); got != eventsBefore {
			t.Fatalf("unexpected events emitted: before=%d after=%d", eventsBefore, got)
		}
	})
}
