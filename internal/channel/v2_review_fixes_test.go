package channel_test

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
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

func TestReviewM1HiddenAnchorCrossDMDeleteRejected(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, PeerUserID: "10001", Title: "Bob", CanPost: true, Membership: contract.MembershipJoined},
				{SessionID: "10002", ChatType: contract.ChatTypePrivate, TGID: 10002, PeerUserID: "10002", Title: "Carol", CanPost: true, Membership: contract.MembershipJoined},
			},
		},
		fetchMessagesByIDsFn: func(_ context.Context, peer tgid.Peer, msgIDs []int64) (mtproto.FetchMessagesResult, error) {
			out := mtproto.FetchMessagesResult{Messages: map[int64]*mapper.MappedMessage{}}
			for _, id := range msgIDs {
				if id == 12 {
					out.Messages[12] = &mapper.MappedMessage{
						Message: store.MessageRecord{
							SessionID:    peer.SessionID(),
							MsgID:        12,
							IsChannelBox: false,
							SenderID:     "10001",
							SenderName:   "Bob",
							TimestampMS:  now.Add(-3 * time.Hour).UnixMilli(),
							MsgType:      model.MessageTypeText,
							Visible:      true,
							Content:      "hidden anchor owned by 10001",
						},
					}
				}
			}
			return out, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// 1. React to out-of-coverage msg 12 in DM 10001 -> stores visible=false anchor owned by 10001.
	code, body := callUserToolJSON(t, svc.Service(), "message.react", map[string]any{
		"sessionID": "10001", "messageID": "12", "emoji": "🔥",
	})
	if code != http.StatusOK {
		t.Fatalf("message.react = (%d, %s)", code, body)
	}
	rec, ok, _ := st.GetMessage(ctx, "10001", 12)
	if !ok || rec.Visible {
		t.Fatalf("expected hidden visible=false anchor in 10001, got (%+v, %v)", rec, ok)
	}

	// 2. M1 counterexample: Attempt to delete msg 12 from DM 10002 MUST fail BEFORE upstream RPC!
	code, body = callUserToolJSON(t, svc.Service(), "message.delete", map[string]any{
		"sessionID":  "10002",
		"messageIDs": []string{"12"},
		"revoke":     true,
	})
	if code == http.StatusOK {
		t.Fatalf("M1 violation: cross-DM delete of hidden anchor returned 200: %s", body)
	}
	if backend.deleteCalls.Load() != 0 {
		t.Fatalf("M1 violation: backend.DeleteMessages called %d times, want 0", backend.deleteCalls.Load())
	}

	// 3. Same-session delete of hidden anchor 12 AND absent anchor 13 still succeed (§4.4).
	code, body = callUserToolJSON(t, svc.Service(), "message.delete", map[string]any{
		"sessionID": "10001", "messageIDs": []string{"12"},
	})
	if code != http.StatusOK || backend.deleteCalls.Load() != 1 {
		t.Fatalf("same-session hidden anchor delete = (%d, %s, calls=%d)", code, body, backend.deleteCalls.Load())
	}
	code, body = callUserToolJSON(t, svc.Service(), "message.delete", map[string]any{
		"sessionID": "10001", "messageIDs": []string{"13"},
	})
	if code != http.StatusOK || backend.deleteCalls.Load() != 2 {
		t.Fatalf("same-session absent anchor delete = (%d, %s, calls=%d)", code, body, backend.deleteCalls.Load())
	}
}

func TestReviewM2SessionOpenRejectsZeroHashAndStaleMinHash(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// Case 1: Non-min entry with AccessHash=0 MUST be rejected by session.open with 409 common.conflict.
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind: "user", TGID: 55555, AccessHash: 0, MinOnly: false,
	})
	code, body := callUserToolJSON(t, svc.Service(), "session.open", map[string]any{"peerID": "55555"})
	if code != http.StatusConflict || !strings.Contains(string(body), "common.conflict") || !strings.Contains(string(body), "telegram.peer_hash_unavailable") {
		t.Fatalf("M2 case 1 (zero hash) = (%d, %s), want 409 telegram.peer_hash_unavailable", code, body)
	}
	if _, exists, _ := st.GetConversation(ctx, "55555"); exists {
		t.Fatal("M2 violation: DM shell created for zero-hash user 55555")
	}

	// Case 2: MinOnly=true hash 111 followed by MinOnly=false, AccessHash=0 MUST NOT promote min_only to 0!
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind: "user", TGID: 55556, AccessHash: 111, MinOnly: true,
	})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind: "user", TGID: 55556, AccessHash: 0, MinOnly: false,
	})
	code, body = callUserToolJSON(t, svc.Service(), "session.open", map[string]any{"peerID": "55556"})
	if code != http.StatusConflict || !strings.Contains(string(body), "telegram.peer_hash_unavailable") {
		t.Fatalf("M2 case 2 (stale min + zero hash) = (%d, %s), want 409 telegram.peer_hash_unavailable", code, body)
	}
	if _, exists, _ := st.GetConversation(ctx, "55556"); exists {
		t.Fatal("M2 violation: DM shell created for stale-min user 55556")
	}
}

func TestReviewM3EditCrossSessionReplyPreservesDeletedInEventAndReturn(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	morningSrv, getEvents := startCaptureMorningServer(t)

	ents := tg.Entities{
		Users: map[int64]*tg.User{
			10001: {ID: 10001, FirstName: "Bob", Username: "bob"},
		},
		Channels: map[int64]*tg.Channel{
			20001: {ID: 20001, Title: "Target Group"},
			20002: {ID: 20002, Title: "Source Channel", Broadcast: true},
		},
	}
	buildCrossMsg := func(text string, editDate int) *mapper.MappedMessage {
		m := &tg.Message{
			ID:       88,
			PeerID:   &tg.PeerChannel{ChannelID: 20001},
			FromID:   &tg.PeerUser{UserID: 10001},
			Date:     int(now.Unix()),
			EditDate: editDate,
			Message:  text,
		}
		rh := &tg.MessageReplyHeader{
			ReplyToMsgID: 55,
			Quote:        true,
			QuoteText:    "quoted line",
		}
		rh.SetReplyToPeerID(&tg.PeerChannel{ChannelID: 20002})
		rf := tg.MessageFwdHeader{Date: int(now.Add(-time.Minute).Unix())}
		rf.SetFromID(&tg.PeerUser{UserID: 10001})
		rh.SetReplyFrom(rf)
		m.SetReplyTo(rh)
		mapped, err := mapper.MapTGMessage(ctx, m, ents, 987654321, "alice", nil)
		if err != nil {
			t.Fatalf("MapTGMessage: %v", err)
		}
		return mapped
	}

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "-1000000020001", ChatType: contract.ChatTypeSupergroup, TGID: 20001, Title: "Target Group", CanPost: true, Membership: contract.MembershipJoined},
				{SessionID: "-1000000020002", ChatType: contract.ChatTypeChannel, TGID: 20002, Title: "Source Channel", CanPost: true, Membership: contract.MembershipJoined},
			},
		},
		editMessageFn: func(_ context.Context, _ tgid.Peer, _ int64, text, _ string, _ bool) (*mapper.MappedMessage, error) {
			return buildCrossMsg(text, int(now.Add(20*time.Second).Unix())), nil
		},
	}
	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	// 1. Ingest msg 88 cross-quoting 20002:55, then delete 20002:55 via OnDeleteChannel.
	if err := backend.cb.OnMessage(ctx, buildCrossMsg("initial text", 0), false); err != nil {
		t.Fatalf("OnMessage initial: %v", err)
	}
	svc.FlushEvents(ctx)
	evBefore := len(getEvents())
	if err := backend.cb.OnDeleteChannel(ctx, "-1000000020002", []int64{55}); err != nil {
		t.Fatalf("OnDeleteChannel: %v", err)
	}

	// 2. Edit msg 88 via OnMessage(..., true) with fresh non-deleted snapshot from Telegram.
	if err := backend.cb.OnMessage(ctx, buildCrossMsg("edited text", int(now.Add(10*time.Second).Unix())), true); err != nil {
		t.Fatalf("OnMessage edit: %v", err)
	}
	svc.FlushEvents(ctx)

	// Both emitted message.updated events for msg 88 MUST have reply.deleted == true!
	var deletedFlags []bool
	for _, ev := range getEvents()[evBefore:] {
		if ev.Type == "message.updated" {
			var um model.Message
			if json.Unmarshal(ev.Data, &um) == nil && um.ID == "88" {
				var env contract.MessagePayloadEnvelope
				_ = json.Unmarshal(um.Payload, &env)
				if env.Telegram != nil && env.Telegram.Reply != nil {
					deletedFlags = append(deletedFlags, env.Telegram.Reply.Deleted)
				}
			}
		}
	}
	if len(deletedFlags) != 2 || !deletedFlags[0] || !deletedFlags[1] {
		t.Fatalf("M3 violation (User OnMessage edit): emitted reply.deleted flags = %v, want [true, true]", deletedFlags)
	}

	// 3. Also verify active message.edit tool preserves reply.deleted == true in return value and event!
	evBefore = len(getEvents())
	code, body := callUserToolJSON(t, svc.Service(), "message.edit", map[string]any{
		"sessionID": "-1000000020001", "messageID": "88", "content": "edited via tool",
	})
	if code != http.StatusOK {
		t.Fatalf("message.edit = (%d, %s)", code, body)
	}
	var editResp struct {
		Data struct {
			Message model.Message `json:"message"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body, &editResp)
	var retEnv contract.MessagePayloadEnvelope
	_ = json.Unmarshal(editResp.Data.Message.Payload, &retEnv)
	if retEnv.Telegram == nil || retEnv.Telegram.Reply == nil || !retEnv.Telegram.Reply.Deleted {
		t.Fatalf("M3 violation (User message.edit return): reply.deleted lost: %s", string(editResp.Data.Message.Payload))
	}
	dbRec, _, _ := st.GetMessage(ctx, "-1000000020001", 88)
	if !strings.Contains(dbRec.ReplyToSnapshotJSON, `"deleted":true`) {
		t.Fatalf("DB snapshot lost deleted:true: %s", dbRec.ReplyToSnapshotJSON)
	}

	// 4. Bot edit path (ProcessUpdate EditedMessage) also preserves deleted:true!
	botSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":999,"is_bot":true,"first_name":"Bot","username":"test_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer botSrv.Close()

	botMorning, getBotEvents := startCaptureMorningServer(t)
	dir := t.TempDir()
	bst, _ := store.Open(ctx, filepath.Join(dir, "bot-m3.db"))
	defer func() { _ = bst.Close() }()
	bmgr, _ := media.NewManager(media.Options{Store: bst, MediaDir: filepath.Join(dir, "media")})
	bclient, _ := botapi.NewClient("TOKEN", botapi.WithBaseURL(botSrv.URL))
	defer bclient.Close()

	bs, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
		AccountID:  "bot:999",
		BoundTGID:  999,
		MorningURL: botMorning.URL,
		MorningKey: "test-key",
		StateDir:   filepath.Join(dir, "state"),
		Store:      bst,
		Media:      bmgr,
		BotClient:  bclient,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	if err := bs.Bootstrap(ctx); err != nil {
		t.Fatalf("Bot Bootstrap: %v", err)
	}
	bRunCtx, bRunCancel := context.WithCancel(ctx)
	t.Cleanup(bRunCancel)
	go func() { _ = bs.Service().Run(bRunCtx) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && bs.Service().ChannelID() == "" {
		time.Sleep(15 * time.Millisecond)
	}

	makeBotCrossMsg := func(text string, editDate int64) *botapi.Message {
		return &botapi.Message{
			MessageID: 88,
			Date:      now.Unix(),
			EditDate:  editDate,
			Chat:      botapi.Chat{ID: -1000000020001, Type: "supergroup", Title: "Target"},
			From:      &botapi.User{ID: 10001, FirstName: "Bob"},
			Text:      text,
			ExternalReply: &botapi.ExternalReplyInfo{
				Chat:      &botapi.Chat{ID: -1000000020002, Type: "channel", Title: "Src"},
				MessageID: 55,
			},
			Quote: &botapi.TextQuote{Text: "quoted line"},
		}
	}
	if err := bs.ProcessUpdate(ctx, &botapi.Update{UpdateID: 1, Message: makeBotCrossMsg("v1", 0)}); err != nil {
		t.Fatalf("Bot initial msg: %v", err)
	}
	if _, err := bst.MarkReplyTargetsDeleted(ctx, true, "-1000000020002", []int64{55}); err != nil {
		t.Fatalf("MarkReplyTargetsDeleted bot: %v", err)
	}
	bs.FlushEvents(ctx)
	bEvBefore := len(getBotEvents())
	if err := bs.ProcessUpdate(ctx, &botapi.Update{UpdateID: 2, EditedMessage: makeBotCrossMsg("v2", now.Add(5*time.Second).Unix())}); err != nil {
		t.Fatalf("Bot edited msg: %v", err)
	}
	bs.FlushEvents(ctx)
	sawBotDeleted := false
	for _, ev := range getBotEvents()[bEvBefore:] {
		if ev.Type == "message.updated" {
			var um model.Message
			if json.Unmarshal(ev.Data, &um) == nil && um.ID == "88" {
				var env contract.MessagePayloadEnvelope
				_ = json.Unmarshal(um.Payload, &env)
				if env.Telegram != nil && env.Telegram.Reply != nil && env.Telegram.Reply.Deleted {
					sawBotDeleted = true
				}
			}
		}
	}
	if !sawBotDeleted {
		t.Fatal("M3 violation (Bot EditedMessage): emitted message.updated lost reply.deleted=true")
	}
}

func TestReviewM4LateRemoteBackfillDoesNotOverwriteDeletedSnapshot(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	const chanID = "-1000000000501"
	var backend *fakeUserBackend
	backend = &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: chanID, ChatType: contract.ChatTypeSupergroup, TGID: 501, Title: "Eng", CanPost: true, Membership: contract.MembershipJoined},
			},
		},
		fetchMessagesByIDsFn: func(fCtx context.Context, _ tgid.Peer, msgIDs []int64) (mtproto.FetchMessagesResult, error) {
			// M4 race: Target msg 50 is deleted AFTER remote fetched its old body but BEFORE backfill returns!
			if err := backend.cb.OnDeleteChannel(fCtx, chanID, []int64{50}); err != nil {
				t.Errorf("concurrent OnDeleteChannel: %v", err)
			}
			return mtproto.FetchMessagesResult{
				Messages: map[int64]*mapper.MappedMessage{
					50: {
						Message: store.MessageRecord{
							SessionID:   chanID,
							MsgID:       50,
							SenderID:    "10001",
							SenderName:  "Bob",
							TimestampMS: now.Add(-1 * time.Hour).UnixMilli(),
							MsgType:     model.MessageTypeText,
							Content:     "old reply",
						},
					},
					51: {
						Message: store.MessageRecord{
							SessionID:   chanID,
							MsgID:       51,
							SenderID:    "10001",
							SenderName:  "Bob",
							TimestampMS: now.Add(-1 * time.Hour).UnixMilli(),
							MsgType:     model.MessageTypeText,
							Content:     "sentinel reply target",
						},
					},
				},
			}, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// Msg 100 replies to locally missing msg 50; msg 101 replies to sentinel msg 51 in the same batch.
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: chanID, MsgID: 100, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
		TimestampMS: now.Add(-5 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true,
		Content: "replying to 50", ReplyToMsgID: 50,
	})
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: chanID, MsgID: 101, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
		TimestampMS: now.Add(-4 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true,
		Content: "replying to 51", ReplyToMsgID: 51,
	})
	markThreadCovered(t, st, chanID, 0, 100, 101, true)

	code, body := callUserToolJSON(t, svc.Service(), "message.list", map[string]any{
		"sessionID": chanID, "before": "END", "limit": 20,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list = (%d, %s)", code, body)
	}

	// Wait for the background Step C goroutine to finish persisting the batch (observed via sentinel msg 101).
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		sentinelRec, _, _ := st.GetMessage(ctx, chanID, 101)
		if sentinelRec.ReplyToSnapshotJSON != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if sentinelRec, _, _ := st.GetMessage(ctx, chanID, 101); sentinelRec.ReplyToSnapshotJSON == "" {
		t.Fatal("timed out waiting for background Step C batch to finish")
	}

	// Verify DB row for msg 100 kept deleted:true!
	dbRec, _, _ := st.GetMessage(ctx, chanID, 100)
	var dbSnap contract.ReplyRef
	if err := json.Unmarshal([]byte(dbRec.ReplyToSnapshotJSON), &dbSnap); err != nil || !dbSnap.Deleted {
		t.Fatalf("M4 violation (DB): stale backfill overwrote deleted:true: %s", dbRec.ReplyToSnapshotJSON)
	}

	// Verify subsequent message.list response also reports deleted:true!
	code, body = callUserToolJSON(t, svc.Service(), "message.list", map[string]any{
		"sessionID": chanID, "before": "END", "limit": 20,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list 2 = (%d, %s)", code, body)
	}
	var pageResp struct {
		Data model.MessagePage `json:"data"`
	}
	_ = json.Unmarshal(body, &pageResp)
	if len(pageResp.Data.Items) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(pageResp.Data.Items))
	}
	var respEnv contract.MessagePayloadEnvelope
	_ = json.Unmarshal(pageResp.Data.Items[0].Payload, &respEnv)
	if respEnv.Telegram == nil || respEnv.Telegram.Reply == nil || !respEnv.Telegram.Reply.Deleted {
		t.Fatalf("M4 violation (list response): stale backfill overwrote deleted:true: %+v", respEnv.Telegram)
	}
}

func TestReviewM5RemoteReadUserUpsertEmitsContiguousSyncDelta(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	morningSrv, getEvents := startCaptureMorningServer(t)

	var remoteName atomic.Value
	remoteName.Store("Robert")

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		contacts: mtproto.ContactsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", Username: "bob", IsContact: true},
			},
		},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "-1000000000601", ChatType: contract.ChatTypeSupergroup, TGID: 601, Title: "Eng", CanPost: true, Membership: contract.MembershipJoined},
			},
		},
		fetchContextMessagesFn: func(_ context.Context, _ tgid.Peer, _ string, _ int64, _ string, _ int) (mtproto.ContextMessagesResult, error) {
			name := remoteName.Load().(string)
			return mtproto.ContextMessagesResult{
				Messages: []*mapper.MappedMessage{
					{Message: store.MessageRecord{SessionID: "-1000000000601", MsgID: 50, SenderID: "10001", SenderName: name, TimestampMS: now.Add(-1 * time.Hour).UnixMilli(), MsgType: model.MessageTypeText, Content: "hi"}},
				},
				Users: []store.UserRecord{
					{UserID: "10001", FirstName: name, Username: "bob", IsContact: true},
				},
				RawMinID:  50,
				RawMaxID:  50,
				RawCount:  1,
				Exhausted: true,
			}, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	seqBefore, _ := st.DirectorySeq(ctx)
	evBefore := len(getEvents())

	// 1. Remote message.context renames Bob -> Robert (seqBefore -> seqBefore+1) and MUST emit sync.delta!
	code, body := callUserToolJSON(t, svc.Service(), "message.context", map[string]any{
		"sessionID": "-1000000000601", "messageID": "50", "direction": "around", "limit": 10,
	})
	if code != http.StatusOK {
		t.Fatalf("message.context = (%d, %s)", code, body)
	}
	seqMid, _ := st.DirectorySeq(ctx)
	if seqMid != seqBefore+1 {
		t.Fatalf("DirectorySeq after remote rename = %d, want %d", seqMid, seqBefore+1)
	}

	// 2. Subsequent OnUserUpdated renames Robert -> Robert2 (seqBefore+1 -> seqBefore+2).
	if err := backend.cb.OnUserUpdated(ctx, store.UserRecord{
		UserID: "10001", FirstName: "Robert2", Username: "bob", IsContact: true,
	}); err != nil {
		t.Fatalf("OnUserUpdated: %v", err)
	}
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore+2 {
		t.Fatalf("DirectorySeq after OnUserUpdated = %d, want %d", seqAfter, seqBefore+2)
	}
	svc.FlushEvents(ctx)

	var deltaSeqs []int64
	for _, ev := range getEvents()[evBefore:] {
		if ev.Type == "sync.delta" {
			var d model.SyncDelta
			if json.Unmarshal(ev.Data, &d) == nil {
				deltaSeqs = append(deltaSeqs, d.Seq)
			}
		}
	}
	if len(deltaSeqs) != 2 || deltaSeqs[0] != seqBefore+1 || deltaSeqs[1] != seqBefore+2 {
		t.Fatalf("M5 violation: expected contiguous sync.delta seqs [%d, %d], got %v", seqBefore+1, seqBefore+2, deltaSeqs)
	}

	// 3. Repeated identical user value keeps directory_seq unchanged and emits no extra delta!
	remoteName.Store("Robert2")
	code, _ = callUserToolJSON(t, svc.Service(), "message.context", map[string]any{
		"sessionID": "-1000000000601", "messageID": "50", "direction": "around", "limit": 10,
	})
	if code != http.StatusOK {
		t.Fatalf("repeat message.context = %d", code)
	}
	seqStable, _ := st.DirectorySeq(ctx)
	if seqStable != seqAfter {
		t.Fatalf("repeat identical value bumped directory_seq %d -> %d", seqAfter, seqStable)
	}
}

func TestReviewM6SyncDialogsRejoinEmitsGroupDeltaAndSessionState(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	morningSrv, getEvents := startCaptureMorningServer(t)

	const groupID = "-1000000020004"
	var tracked atomic.Int32
	var fetched atomic.Int32

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		trackChannelFn: func(_ context.Context, peer tgid.Peer) error {
			if peer.SessionID() == groupID {
				tracked.Add(1)
			}
			return nil
		},
		fetchHistoryFn: func(_ context.Context, peer tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			if peer.SessionID() == groupID {
				fetched.Add(1)
			}
			return mtproto.HistoryPage{Exhausted: true}, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	// Seed a preview supergroup locally with existing coverage (head_covered_msg_id = 50).
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  groupID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       20004,
		Title:      "Rejoined Supergroup",
		Membership: contract.MembershipPreview,
		CanPost:    true,
	}); err != nil {
		t.Fatalf("seed preview supergroup: %v", err)
	}
	markThreadCovered(t, st, "-1000000020004", 0, 10, 50, false)

	// Now Telegram SyncDialogs returns this supergroup as joined!
	backend.mu.Lock()
	backend.dialogs = mtproto.DialogsResult{
		Conversations: []store.ConversationRecord{
			{
				SessionID:  groupID,
				ChatType:   contract.ChatTypeSupergroup,
				TGID:       20004,
				Title:      "Rejoined Supergroup",
				Membership: contract.MembershipJoined,
				CanPost:    true,
			},
		},
	}
	backend.mu.Unlock()

	seqBefore, _ := st.DirectorySeq(ctx)
	evBefore := len(getEvents())

	// Exercise the real SyncConversation("", "", 1, true) directory-refresh entry point!
	if _, err := svc.SyncConversation(ctx, "", "", 1, true); err != nil {
		t.Fatalf("SyncConversation directory refresh: %v", err)
	}

	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore+1 {
		t.Fatalf("M6 DirectorySeq = %d -> %d, want +1", seqBefore, seqAfter)
	}
	code, getBody := callUserToolJSON(t, svc.Service(), "session.get", map[string]any{"sessionID": groupID})
	if code != http.StatusOK || !strings.Contains(string(getBody), `"membership":"joined"`) {
		t.Fatalf("session.get after rejoin = (%d, %s)", code, getBody)
	}

	svc.FlushEvents(ctx)
	var sawGroupDelta, sawSessionState bool
	for _, ev := range getEvents()[evBefore:] {
		if ev.Type == "sync.delta" {
			var d model.SyncDelta
			if json.Unmarshal(ev.Data, &d) == nil && d.Seq == seqAfter {
				for _, g := range d.Groups {
					if g.ID == groupID {
						sawGroupDelta = true
					}
				}
			}
		}
		if ev.Type == "telegram.session_state.updated" {
			var p struct {
				SessionID string   `json:"sessionID"`
				Changed   []string `json:"changed"`
			}
			if json.Unmarshal(ev.Data, &p) == nil && p.SessionID == groupID {
				for _, c := range p.Changed {
					if c == "membership" {
						sawSessionState = true
					}
				}
			}
		}
	}
	if !sawGroupDelta {
		t.Fatal("M6 violation: SyncConversation directory refresh did not emit sync.delta{Groups} for rejoined preview supergroup")
	}
	if !sawSessionState {
		t.Fatal("M6 violation: SyncConversation directory refresh did not emit telegram.session_state.updated for rejoined supergroup")
	}
	if tracked.Load() != 1 {
		t.Fatalf("M6 violation: expected TrackChannel called once, got %d", tracked.Load())
	}
	if _, hasTail, _ := st.FindHoleTouchingTop(ctx, "-1000000020004", 0); !hasTail {
		t.Fatal("M6/R2-4(b) violation: rejoined supergroup did not insert tail hole")
	}
	_ = fetched.Load()
}

func TestReviewM7LocalContextBoundaryFilteredByTopicHasOlderAndFetchesRemote(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	const forumID = "-1000000000602"
	var remoteOlderCalls atomic.Int32
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 602, Title: "Forum", IsForum: true, CanPost: true, Membership: contract.MembershipJoined},
			},
		},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, offsetID int, limit int) (mtproto.HistoryPage, error) {
			if offsetID == 100 {
				remoteOlderCalls.Add(1)
				return mtproto.HistoryPage{
					Messages: []*mapper.MappedMessage{
						{Message: store.MessageRecord{SessionID: forumID, MsgID: 98, SenderID: "10001", SenderName: "Bob", TimestampMS: now.Add(-32 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "remote 98"}},
						{Message: store.MessageRecord{SessionID: forumID, MsgID: 99, SenderID: "10001", SenderName: "Bob", TimestampMS: now.Add(-31 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "remote 99"}},
					},
					RawMinID:  98,
					RawMaxID:  99,
					RawCount:  2,
					Exhausted: false,
				}, nil
			}
			return mtproto.HistoryPage{Exhausted: true}, nil
		},
		fetchContextMessagesFn: func(_ context.Context, _ tgid.Peer, _ string, anchor int64, dir string, limit int) (mtproto.ContextMessagesResult, error) {
			if dir == "older" && anchor == 101 {
				remoteOlderCalls.Add(1)
				return mtproto.ContextMessagesResult{
					Messages: []*mapper.MappedMessage{
						{Message: store.MessageRecord{SessionID: forumID, MsgID: 98, SenderID: "10001", SenderName: "Bob", TimestampMS: now.Add(-32 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Content: "remote 98"}},
						{Message: store.MessageRecord{SessionID: forumID, MsgID: 99, SenderID: "10001", SenderName: "Bob", TimestampMS: now.Add(-31 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Content: "remote 99"}},
					},
					RawMinID:  98,
					RawMaxID:  100,
					RawCount:  3,
					Exhausted: false,
				}, nil
			}
			return mtproto.ContextMessagesResult{Exhausted: true}, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// Exact M7 counterexample: coverage 100..110 (!history_exhausted), 100 belongs to topic:42, 101..110 are main timeline!
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: forumID, SubsessionID: "topic:42", MsgID: 100, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
		TimestampMS: now.Add(-20 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "topic 42 msg 100",
	})
	for id := int64(101); id <= 110; id++ {
		_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: forumID, MsgID: id, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
			TimestampMS: now.Add(time.Duration(id-120) * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "main msg",
		})
	}
	markThreadCovered(t, st, forumID, 1, 100, 110, false)

	// Step 1: around 103, limit=4 -> local returns 101..104 with oldestID="101" AND MUST have hasOlder=true!
	code, body := callUserToolJSON(t, svc.Service(), "message.context", map[string]any{
		"sessionID": forumID, "messageID": "103", "direction": "around", "limit": 4,
	})
	if code != http.StatusOK {
		t.Fatalf("around 103 = (%d, %s)", code, body)
	}
	var resp struct {
		Data tgchannel.MessageContextResponse `json:"data"`
	}
	_ = json.Unmarshal(body, &resp)
	if resp.Data.Source != "local" || resp.Data.OldestID != "101" || !resp.Data.HasOlder {
		t.Fatalf("M7 violation: around 103 = %+v, want source=local oldestID=101 hasOlder=true", resp.Data)
	}

	// Step 2: Follow-up direction="older" from oldestID="101" MUST cross local boundary and fetch 99, 98 from remote!
	code, body = callUserToolJSON(t, svc.Service(), "message.context", map[string]any{
		"sessionID": forumID, "messageID": "101", "direction": "older", "limit": 4,
	})
	if code != http.StatusOK {
		t.Fatalf("older from 101 = (%d, %s)", code, body)
	}
	resp.Data = tgchannel.MessageContextResponse{}
	_ = json.Unmarshal(body, &resp)
	if resp.Data.Source != "remote_context" || remoteOlderCalls.Load() != 1 || len(resp.Data.Items) != 2 || resp.Data.Items[1].ID != "99" {
		t.Fatalf("M7 violation on follow-up older: calls=%d resp=%+v", remoteOlderCalls.Load(), resp.Data)
	}
}

func TestReviewR2_1DeleteDuringEditHydrationDropsStaleUpdated(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	morningSrv, getEvents := startCaptureMorningServer(t)

	const groupID = "-1000000020101"
	fetchStarted := make(chan struct{})
	releaseFetch := make(chan struct{})

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: groupID, ChatType: contract.ChatTypeSupergroup, TGID: 20101, Title: "Eng", CanPost: true, Membership: contract.MembershipJoined},
			},
		},
		fetchMessagesByIDsFn: func(_ context.Context, _ tgid.Peer, msgIDs []int64) (mtproto.FetchMessagesResult, error) {
			close(fetchStarted)
			<-releaseFetch
			return mtproto.FetchMessagesResult{
				Messages: map[int64]*mapper.MappedMessage{
					50: {
						Message: store.MessageRecord{
							SessionID:   groupID,
							MsgID:       50,
							SenderID:    "10001",
							SenderName:  "Bob",
							TimestampMS: now.Add(-1 * time.Hour).UnixMilli(),
							MsgType:     model.MessageTypeText,
							Content:     "old reply target 50",
						},
					},
				},
			}, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	// Seed msg 100 replying to locally missing msg 50.
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: groupID, MsgID: 100, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
		TimestampMS: now.Add(-2 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true,
		Content: "original", ReplyToMsgID: 50,
	})
	markThreadCovered(t, st, groupID, 0, 100, 100, true)

	evBefore := len(getEvents())

	// Start edit of msg 100 in background; its Step C FetchMessagesByIDs pauses on releaseFetch.
	editDone := make(chan error, 1)
	go func() {
		editDone <- backend.cb.OnMessage(ctx, &mapper.MappedMessage{
			Conversation: store.ConversationRecord{
				SessionID: groupID, ChatType: contract.ChatTypeSupergroup, TGID: 20101, Title: "Eng",
			},
			Message: store.MessageRecord{
				SessionID: groupID, MsgID: 100, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
				TimestampMS: now.Add(-2 * time.Minute).UnixMilli(), EditDateMS: now.UnixMilli(),
				MsgType: model.MessageTypeText, Visible: true, Content: "edit", ReplyToMsgID: 50,
			},
		}, true)
	}()

	<-fetchStarted

	// While edit hydration is paused, delete referencing msg 100 via real message.delete tool!
	code, body := callUserToolJSON(t, svc.Service(), "message.delete", map[string]any{
		"sessionID":  groupID,
		"messageIDs": []string{"100"},
		"revoke":     true,
	})
	if code != http.StatusOK {
		close(releaseFetch)
		t.Fatalf("message.delete(100) = (%d, %s)", code, body)
	}

	// Release paused remote FetchMessagesByIDs and deterministically wait for async reply backfill to persist its snapshot.
	close(releaseFetch)
	if err := <-editDone; err != nil {
		t.Fatalf("OnMessage edit returned err: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok, _ := st.GetMessage(ctx, groupID, 100); ok && rec.ReplyToSnapshotJSON != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	svc.FlushEvents(ctx)

	dbRec, ok, _ := st.GetMessage(ctx, groupID, 100)
	if !ok || !dbRec.IsDeleted {
		t.Fatalf("expected msg 100 to remain is_deleted=true in SQLite, got (%+v, %v)", dbRec, ok)
	}

	var msg100Events []string
	for _, ev := range getEvents()[evBefore:] {
		switch ev.Type {
		case "message.removed":
			var p model.MessageRemoved
			if json.Unmarshal(ev.Data, &p) == nil && p.SessionID == groupID && p.ID == "100" {
				msg100Events = append(msg100Events, ev.Type)
			}
		case "message.updated", "message.created":
			var m model.Message
			if json.Unmarshal(ev.Data, &m) == nil && m.SessionID == groupID && m.ID == "100" {
				msg100Events = append(msg100Events, ev.Type)
			}
		}
	}
	if len(msg100Events) == 0 || msg100Events[len(msg100Events)-1] != "message.removed" {
		t.Fatalf("R2-1 violation: msg 100 event sequence = %v, want final event message.removed with no trailing message.updated", msg100Events)
	}
	removedIdx := -1
	for i, typ := range msg100Events {
		if typ == "message.removed" {
			removedIdx = i
		} else if removedIdx >= 0 && typ == "message.updated" {
			t.Fatalf("R2-1 violation: stale message.updated emitted AFTER message.removed for deleted msg 100: %v", msg100Events)
		}
	}
}

func TestReviewR2_2SyncDialogsNewDMAndRejoinEmitsContiguousDeltas(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	morningSrv, getEvents := startCaptureMorningServer(t)

	const groupID = "-1000000020004"
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	// Seed preview supergroup 20004 (directory_seq stays 1 because preview does not bump seq).
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  groupID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       20004,
		Title:      "Preview Group",
		Membership: contract.MembershipPreview,
		CanPost:    true,
	}); err != nil {
		t.Fatalf("seed preview group: %v", err)
	}
	seqBefore, _ := st.DirectorySeq(ctx)
	if seqBefore != 1 {
		t.Fatalf("expected initial directory_seq=1, got %d", seqBefore)
	}

	// SyncDialogs simultaneously returns rejoined group 20004 AND new private DM 10002 (non-contact Carol).
	backend.mu.Lock()
	backend.dialogs = mtproto.DialogsResult{
		Users: []store.UserRecord{
			{UserID: "10002", FirstName: "Carol", Username: "carol", IsContact: false},
		},
		Conversations: []store.ConversationRecord{
			{SessionID: groupID, ChatType: contract.ChatTypeSupergroup, TGID: 20004, Title: "Preview Group", Membership: contract.MembershipJoined, CanPost: true},
			{SessionID: "10002", ChatType: contract.ChatTypePrivate, TGID: 10002, PeerUserID: "10002", Title: "Carol", Membership: contract.MembershipJoined, CanPost: true},
		},
	}
	backend.mu.Unlock()

	evBefore := len(getEvents())
	if _, err := svc.SyncConversation(ctx, "", "", 1, true); err != nil {
		t.Fatalf("SyncConversation: %v", err)
	}

	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != 3 {
		t.Fatalf("expected directory_seq=3 (1->2 new DM, 2->3 rejoined group), got %d", seqAfter)
	}
	svc.FlushEvents(ctx)

	var deltas []model.SyncDelta
	for _, ev := range getEvents()[evBefore:] {
		if ev.Type == "sync.delta" {
			var d model.SyncDelta
			if json.Unmarshal(ev.Data, &d) == nil {
				deltas = append(deltas, d)
			}
		}
	}
	if len(deltas) != 2 {
		t.Fatalf("R2-2 violation: expected 2 contiguous sync.delta events (seq 2 and 3), got %d: %+v", len(deltas), deltas)
	}
	if deltas[0].Seq != 2 || len(deltas[0].Contacts) != 1 || deltas[0].Contacts[0].ID != "10002" {
		t.Fatalf("R2-2 violation: first delta = %+v, want seq=2 with full contact 10002", deltas[0])
	}
	if deltas[1].Seq != 3 || len(deltas[1].Groups) != 1 || deltas[1].Groups[0].ID != groupID {
		t.Fatalf("R2-2 violation: second delta = %+v, want seq=3 with full group %s", deltas[1], groupID)
	}
}

func TestReviewR2_3SyncDirectoryRemovedContactsEmitsRemovalsAndDMContactUpdate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	t.Run("contact without DM removed plus preview group rejoined", func(t *testing.T) {
		morningSrv, getEvents := startCaptureMorningServer(t)

		const groupID = "-1000000020004"
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			contacts: mtproto.ContactsResult{
				Users: []store.UserRecord{
					{UserID: "10001", FirstName: "Bob", Username: "bob", IsContact: true},
				},
			},
		}

		st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
			opts.MorningURL = morningSrv.URL
			opts.MorningKey = "test-key"
		})
		connectTestUserServiceToMorning(t, svc)

		if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID:  groupID,
			ChatType:   contract.ChatTypeSupergroup,
			TGID:       20004,
			Title:      "Preview Group",
			Membership: contract.MembershipPreview,
			CanPost:    true,
		}); err != nil {
			t.Fatalf("seed preview group: %v", err)
		}
		seqBefore, _ := st.DirectorySeq(ctx) // seq == 2 (initial 1 + Bob contact)
		if seqBefore != 2 {
			t.Fatalf("expected initial directory_seq=2, got %d", seqBefore)
		}

		// Next sync: contacts empty (Bob removed, no DM) AND preview group 20004 rejoins.
		backend.mu.Lock()
		backend.contacts = mtproto.ContactsResult{}
		backend.dialogs = mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: groupID, ChatType: contract.ChatTypeSupergroup, TGID: 20004, Title: "Preview Group", Membership: contract.MembershipJoined, CanPost: true},
			},
		}
		backend.mu.Unlock()

		evBefore := len(getEvents())
		if _, err := svc.SyncConversation(ctx, "", "", 1, true); err != nil {
			t.Fatalf("SyncConversation: %v", err)
		}
		svc.FlushEvents(ctx)

		var deltas []model.SyncDelta
		for _, ev := range getEvents()[evBefore:] {
			if ev.Type == "sync.delta" {
				var d model.SyncDelta
				if json.Unmarshal(ev.Data, &d) == nil {
					deltas = append(deltas, d)
				}
			}
		}
		if len(deltas) != 2 {
			t.Fatalf("R2-3a violation: expected 2 sync.delta events (seq 3 and 4), got %d: %+v", len(deltas), deltas)
		}
		if deltas[0].Seq != 3 || len(deltas[0].RemovedContactIDs) != 1 || deltas[0].RemovedContactIDs[0] != "10001" {
			t.Fatalf("R2-3a violation: seq 3 delta = %+v, want removedContactIDs=[\"10001\"]", deltas[0])
		}
		if deltas[1].Seq != 4 || len(deltas[1].Groups) != 1 || deltas[1].Groups[0].ID != groupID {
			t.Fatalf("R2-3a violation: seq 4 delta = %+v, want groups=[%s]", deltas[1], groupID)
		}
	})

	t.Run("contact WITH joined DM removed emits contact with isContact=false", func(t *testing.T) {
		morningSrv, getEvents := startCaptureMorningServer(t)

		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			contacts: mtproto.ContactsResult{
				Users: []store.UserRecord{
					{UserID: "10001", FirstName: "Bob", Username: "bob", IsContact: true},
				},
			},
			dialogs: mtproto.DialogsResult{
				Conversations: []store.ConversationRecord{
					{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, PeerUserID: "10001", Title: "Bob", Membership: contract.MembershipJoined, CanPost: true},
				},
			},
		}

		st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
			opts.MorningURL = morningSrv.URL
			opts.MorningKey = "test-key"
		})
		connectTestUserServiceToMorning(t, svc)

		seqBefore, _ := st.DirectorySeq(ctx)

		// Remove Bob from contacts while keeping his joined DM dialog (without re-emitting Bob in dialogs.Users
		// so ReconcileContactFlags performs the contact removal).
		backend.mu.Lock()
		backend.contacts = mtproto.ContactsResult{}
		backend.mu.Unlock()

		evBefore := len(getEvents())
		if _, err := svc.SyncConversation(ctx, "", "", 1, true); err != nil {
			t.Fatalf("SyncConversation: %v", err)
		}
		svc.FlushEvents(ctx)

		var deltas []model.SyncDelta
		for _, ev := range getEvents()[evBefore:] {
			if ev.Type == "sync.delta" {
				var d model.SyncDelta
				if json.Unmarshal(ev.Data, &d) == nil {
					deltas = append(deltas, d)
				}
			}
		}
		if len(deltas) != 1 {
			t.Fatalf("R2-3b violation: expected 1 sync.delta event, got %d: %+v", len(deltas), deltas)
		}
		d := deltas[0]
		if d.Seq != seqBefore+1 || len(d.RemovedContactIDs) != 0 || len(d.Contacts) != 1 || d.Contacts[0].ID != "10001" {
			t.Fatalf("R2-3b violation: delta = %+v, want seq=%d with updated contact 10001 and no removedContactIDs", d, seqBefore+1)
		}
		if d.Contacts[0].IsContact {
			t.Fatalf("R2-3b violation: expected contact IsContact=false, got %+v", d.Contacts[0])
		}
	})
}

func TestReviewR2_4AroundSmallLimitsPreserveHasNewerUntilTrueHead(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	const forumID = "-1000000000603"
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 603, Title: "Forum", IsForum: true, CanPost: true, Membership: contract.MembershipJoined},
			},
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// Coverage 100..110 (!history_exhausted), 100 in topic:42, 101..110 main timeline.
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: forumID, SubsessionID: "topic:42", MsgID: 100, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
		TimestampMS: now.Add(-20 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "topic 42 msg 100",
	})
	for id := int64(101); id <= 110; id++ {
		_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: forumID, MsgID: id, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
			TimestampMS: now.Add(time.Duration(id-120) * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "main msg",
		})
	}
	markThreadCovered(t, st, forumID, 1, 100, 110, false)

	// R2-4: around 103 for limit=1, 2, 3, 4 MUST ALL return source=local AND hasNewer=true (and hasOlder=true)!
	for _, limit := range []int{1, 2, 3, 4} {
		code, body := callUserToolJSON(t, svc.Service(), "message.context", map[string]any{
			"sessionID": forumID, "messageID": "103", "direction": "around", "limit": limit,
		})
		if code != http.StatusOK {
			t.Fatalf("around 103 limit=%d = (%d, %s)", limit, code, body)
		}
		var resp struct {
			Data tgchannel.MessageContextResponse `json:"data"`
		}
		_ = json.Unmarshal(body, &resp)
		if resp.Data.Source != "local" || !resp.Data.TargetFound || !resp.Data.HasNewer || !resp.Data.HasOlder {
			t.Fatalf("R2-4 violation at limit=%d: got %+v, want source=local targetFound=true hasOlder=true hasNewer=true", limit, resp.Data)
		}
		if len(resp.Data.Items) != limit {
			t.Fatalf("R2-4 limit=%d returned %d items, want %d", limit, len(resp.Data.Items), limit)
		}
	}

	// Reaching true head (110) MUST return hasNewer=false for limit=1, 2, 3, 4!
	for _, limit := range []int{1, 2, 3, 4} {
		code, body := callUserToolJSON(t, svc.Service(), "message.context", map[string]any{
			"sessionID": forumID, "messageID": "110", "direction": "around", "limit": limit,
		})
		if code != http.StatusOK {
			t.Fatalf("around 110 limit=%d = (%d, %s)", limit, code, body)
		}
		var resp struct {
			Data tgchannel.MessageContextResponse `json:"data"`
		}
		_ = json.Unmarshal(body, &resp)
		if resp.Data.Source != "local" || resp.Data.HasNewer {
			t.Fatalf("R2-4 head violation at limit=%d: got %+v, want source=local hasNewer=false", limit, resp.Data)
		}
	}
}
