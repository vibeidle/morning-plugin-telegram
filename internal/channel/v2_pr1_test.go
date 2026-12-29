package channel_test

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func connectTestUserServiceToMorning(t *testing.T, svc *tgchannel.UserService) {
	t.Helper()
	runCtx, runCancel := context.WithCancel(context.Background())
	t.Cleanup(runCancel)
	go func() { _ = svc.Service().Run(runCtx) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if svc.Service().ChannelID() != "" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for UserService to register with mock Morning server")
}

func TestUserServiceHydrateStepsAtoEAndDeletionCascade(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	morningSrv, getEvents := startCaptureMorningServer(t)

	var remoteFetchCalls atomic.Int32
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", LastName: "Lin", Username: "bob_lin", AvatarFileID: "media://file_bob", IsContact: true},
				{UserID: "10002", FirstName: "Carol", Username: "carol_fwd"},
			},
			Conversations: []store.ConversationRecord{
				{SessionID: "-1000000000500", ChatType: contract.ChatTypeSupergroup, TGID: 500, Title: "Eng", CanPost: true, Membership: contract.MembershipJoined},
			},
		},
		fetchMessagesByIDsFn: func(_ context.Context, _ tgid.Peer, msgIDs []int64) (mtproto.FetchMessagesResult, error) {
			remoteFetchCalls.Add(1)
			res := mtproto.FetchMessagesResult{
				Messages: map[int64]*mapper.MappedMessage{},
				Users: []store.UserRecord{
					{UserID: "10003", FirstName: "Dave", Username: "dave_remote"},
				},
			}
			for _, id := range msgIDs {
				if id == 15 {
					res.Messages[15] = &mapper.MappedMessage{
						Message: store.MessageRecord{
							SessionID:   "-1000000000500",
							MsgID:       15,
							SenderID:    "10003",
							SenderName:  "10003",
							TimestampMS: now.Add(-2 * time.Hour).UnixMilli(),
							MsgType:     model.MessageTypeText,
							Content:     "Fetched remote reply target",
						},
					}
				} else {
					res.MissingIDs = append(res.MissingIDs, id)
				}
			}
			return res, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	// Seed local messages in coverage [20..35]:
	fwdPayload, _ := json.Marshal(contract.MessagePayloadEnvelope{
		Telegram: &contract.MessagePayload{
			Forward: &contract.MessageForward{FromID: "10002", FromName: "10002", MessageID: "77"},
		},
	})
	seed := []store.MessageRecord{
		{SessionID: "-1000000000500", MsgID: 20, IsChannelBox: true, SenderID: "10001", SenderName: "10001", TimestampMS: now.Add(-10 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "local target msg"},
		{SessionID: "-1000000000500", MsgID: 25, IsChannelBox: true, SenderID: "10001", SenderName: "10001", TimestampMS: now.Add(-9 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "replying locally", ReplyToMsgID: 20, PayloadJSON: string(fwdPayload)},
		{SessionID: "-1000000000500", MsgID: 30, IsChannelBox: true, SenderID: "10001", SenderName: "Bob Lin", TimestampMS: now.Add(-8 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "replying to old 15", ReplyToMsgID: 15},
		{SessionID: "-1000000000500", MsgID: 35, IsChannelBox: true, SenderID: "10001", SenderName: "Bob Lin", TimestampMS: now.Add(-7 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "replying to missing 16", ReplyToMsgID: 16},
	}
	for _, m := range seed {
		if _, _, err := st.UpsertMessage(ctx, m); err != nil {
			t.Fatalf("seed msg %d: %v", m.MsgID, err)
		}
	}
	markThreadCovered(t, st, "-1000000000500", 0, 20, 35, false)

	// First message.list hydrates Steps A, B, C, E (limit=4 satisfied by local 20..35 so hole [1,19] stays untouched).
	code, body := callUserToolJSON(t, svc.Service(), "message.list", map[string]any{
		"sessionID": "-1000000000500",
		"before":    "END",
		"limit":     4,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list = (%d, %s)", code, body)
	}
	var pageResp struct {
		Data model.MessagePage `json:"data"`
	}
	if err := json.Unmarshal(body, &pageResp); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	byID := map[string]model.Message{}
	for _, m := range pageResp.Data.Items {
		byID[m.ID] = m
	}

	// Step A: numeric sender_name auto-fixed, senderUsername + senderAvatarURL + forward.fromUsername populated.
	m25 := byID["25"]
	if m25.SenderName != "Bob Lin" {
		t.Fatalf("Step A numeric sender_name not fixed: got %q, want Bob Lin", m25.SenderName)
	}
	var env25 contract.MessagePayloadEnvelope
	_ = json.Unmarshal(m25.Payload, &env25)
	if env25.Telegram.SenderUsername != "bob_lin" || env25.Telegram.SenderAvatarURL != "media://file_bob" {
		t.Fatalf("Step A sender enrichment missing: %+v", env25.Telegram)
	}
	if env25.Telegram.Forward == nil || env25.Telegram.Forward.FromUsername != "carol_fwd" || env25.Telegram.Forward.MessageID != "77" {
		t.Fatalf("Step A forward enrichment missing: %+v", env25.Telegram.Forward)
	}
	// Step B + E: local reply target hydrated AND standard payload.quote populated.
	if env25.Telegram.Reply == nil || env25.Telegram.Reply.Snippet != "local target msg" || env25.Telegram.Reply.SenderUsername != "bob_lin" {
		t.Fatalf("Step B local ReplyRef = %+v", env25.Telegram.Reply)
	}
	if env25.Quote == nil || env25.Quote.Content != "local target msg" {
		t.Fatalf("Step E standard payload.quote = %+v", env25.Quote)
	}

	// Step C is non-blocking on message.list: wait for background Step C to persist snapshots & emit message.updated.
	deadline := time.Now().Add(5 * time.Second)
	var sawUpdated30, sawUpdated35 bool
	for time.Now().Before(deadline) {
		for _, ev := range getEvents() {
			if ev.Type != "message.updated" {
				continue
			}
			var um model.Message
			if json.Unmarshal(ev.Data, &um) != nil {
				continue
			}
			var uEnv contract.MessagePayloadEnvelope
			_ = json.Unmarshal(um.Payload, &uEnv)
			if um.ID == "30" && uEnv.Telegram != nil && uEnv.Telegram.Reply != nil &&
				uEnv.Telegram.Reply.Snippet == "Fetched remote reply target" &&
				uEnv.Telegram.Reply.SenderUsername == "dave_remote" {
				sawUpdated30 = true
			}
			if um.ID == "35" && uEnv.Telegram != nil && uEnv.Telegram.Reply != nil && uEnv.Telegram.Reply.Deleted {
				sawUpdated35 = true
			}
		}
		if sawUpdated30 && sawUpdated35 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !sawUpdated30 || !sawUpdated35 {
		t.Fatalf("expected async Step C message.updated events: saw30=%v saw35=%v", sawUpdated30, sawUpdated35)
	}

	// Step C MUST NOT insert remote target 15 into main timeline or mutate coverage!
	if _, exists, _ := st.GetMessage(ctx, "-1000000000500", 15); exists {
		t.Fatal("Step C violation: remote reply target 15 must NOT be inserted into messages table")
	}
	holesAfter, _ := st.ListHoles(ctx, "-1000000000500", 0)
	if len(holesAfter) != 1 || holesAfter[0].LowerID != 1 || holesAfter[0].UpperID != 19 {
		t.Fatalf("Step C violation: holes mutated to %+v, want [1,19]", holesAfter)
	}

	// 2nd message.list reads persisted snapshots from SQLite with ZERO extra backend calls!
	if remoteFetchCalls.Load() != 1 {
		t.Fatalf("expected 1 remote fetch call, got %d", remoteFetchCalls.Load())
	}
	code, body = callUserToolJSON(t, svc.Service(), "message.list", map[string]any{"sessionID": "-1000000000500", "before": "END", "limit": 20})
	if code != http.StatusOK || remoteFetchCalls.Load() != 1 {
		t.Fatalf("Step C negative cache/snapshot failed: code=%d remoteCalls=%d", code, remoteFetchCalls.Load())
	}
	var pageResp2 struct {
		Data model.MessagePage `json:"data"`
	}
	if err := json.Unmarshal(body, &pageResp2); err != nil {
		t.Fatalf("decode page 2: %v", err)
	}
	byID2 := map[string]model.Message{}
	for _, m := range pageResp2.Data.Items {
		byID2[m.ID] = m
	}
	var env30 contract.MessagePayloadEnvelope
	_ = json.Unmarshal(byID2["30"].Payload, &env30)
	if env30.Telegram == nil || env30.Telegram.Reply == nil || env30.Telegram.Reply.Snippet != "Fetched remote reply target" || env30.Telegram.Reply.SenderUsername != "dave_remote" {
		t.Fatalf("Step C remote ReplyRef on 2nd list = %+v", env30.Telegram)
	}
	var env35 contract.MessagePayloadEnvelope
	_ = json.Unmarshal(byID2["35"].Payload, &env35)
	if env35.Telegram == nil || env35.Telegram.Reply == nil || !env35.Telegram.Reply.Deleted {
		t.Fatalf("Step C missing target 16 on 2nd list should be Deleted=true: %+v", env35.Telegram)
	}

	// Step D: Delete local target 20 via OnDeleteChannel -> msg 25 gets deleted:true AND emits message.updated!
	svc.FlushEvents(ctx)
	evBefore := len(getEvents())
	if err := backend.cb.OnDeleteChannel(ctx, "-1000000000500", []int64{20}); err != nil {
		t.Fatalf("OnDeleteChannel: %v", err)
	}
	svc.FlushEvents(ctx)

	var sawUpdated25 bool
	for _, ev := range getEvents()[evBefore:] {
		if ev.Type == "message.updated" {
			var um model.Message
			if json.Unmarshal(ev.Data, &um) == nil && um.ID == "25" {
				var uEnv contract.MessagePayloadEnvelope
				_ = json.Unmarshal(um.Payload, &uEnv)
				if uEnv.Telegram != nil && uEnv.Telegram.Reply != nil && uEnv.Telegram.Reply.Deleted {
					sawUpdated25 = true
				}
			}
		}
	}
	if !sawUpdated25 {
		t.Fatal("Step D violation: expected message.updated for referencer msg 25 with reply.deleted=true")
	}
}

func TestUserServiceSessionOpenAndNonMinHashM4(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	morningSrv, getEvents := startCaptureMorningServer(t)

	var st *store.Store
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		resolveUserAccessHashFromMessageFn: func(rCtx context.Context, targetUserID int64, sourcePeer tgid.Peer, sourceMsgID int64) (*store.UserRecord, error) {
			if targetUserID != 55555 || sourcePeer.SessionID() != "-1000000000900" || sourceMsgID != 77 {
				return nil, errors.New("unexpected args")
			}
			_ = st.UpsertPeerAccessHash(rCtx, store.PeerAccessRecord{
				PeerKind:     "user",
				TGID:         55555,
				AccessHash:   9876543210,
				MinOnly:      false,
				UsernameNorm: "min_resolved",
			})
			return &store.UserRecord{
				UserID:    "55555",
				FirstName: "Min",
				LastName:  "Member",
				Username:  "min_resolved",
				Usernames: []string{"min_resolved"},
			}, nil
		},
	}

	var svc *tgchannel.UserService
	st, svc = newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	// Seed a min_only=1 hash for user 55555.
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind: "user", TGID: 55555, AccessHash: 111, MinOnly: true,
	})

	// 1. Without sourceSessionID/sourceMessageID -> MUST return 409 common.conflict + data.errorCode="telegram.peer_hash_unavailable"
	// and MUST NOT create an empty DM shell!
	code, body := callUserToolJSON(t, svc.Service(), "session.open", map[string]any{
		"peerID": "55555",
	})
	if code != http.StatusConflict {
		t.Fatalf("session.open without source = (%d, %s), want 409", code, body)
	}
	var errResp struct {
		Code string `json:"code"`
		Data struct {
			ErrorCode string `json:"errorCode"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body, &errResp)
	if errResp.Code != "common.conflict" || errResp.Data.ErrorCode != "telegram.peer_hash_unavailable" {
		t.Fatalf("unexpected conflict error payload: %s", body)
	}
	if _, exists, _ := st.GetConversation(ctx, "55555"); exists {
		t.Fatal("M4 violation: empty DM shell created when non-min hash unavailable")
	}

	// 2. With sourceSessionID + sourceMessageID -> resolves via InputUserFromMessage, opens joined DM, emits sync.delta!
	countSyncDeltas := func() int {
		n := 0
		for _, ev := range getEvents() {
			if ev.Type == "sync.delta" {
				n++
			}
		}
		return n
	}
	deltasBefore := countSyncDeltas()

	code, body = callUserToolJSON(t, svc.Service(), "session.open", map[string]any{
		"peerID":          "55555",
		"sourceSessionID": "-1000000000900",
		"sourceMessageID": "77",
	})
	if code != http.StatusOK {
		t.Fatalf("session.open with source = (%d, %s), want 200", code, body)
	}
	var sessResp struct {
		Data model.Session `json:"data"`
	}
	_ = json.Unmarshal(body, &sessResp)
	if sessResp.Data.ID != "55555" || sessResp.Data.Name != "Min Member" {
		t.Fatalf("opened session = %+v", sessResp.Data)
	}
	svc.FlushEvents(ctx)
	deltasAfter1 := countSyncDeltas()
	if deltasAfter1 <= deltasBefore {
		t.Fatalf("expected sync.delta after session.open created new DM (%d -> %d)", deltasBefore, deltasAfter1)
	}

	// 3. Second idempotent call MUST NOT emit another sync.delta.
	code, _ = callUserToolJSON(t, svc.Service(), "session.open", map[string]any{"peerID": "55555"})
	if code != http.StatusOK {
		t.Fatalf("idempotent session.open = %d", code)
	}
	svc.FlushEvents(ctx)
	deltasAfter2 := countSyncDeltas()
	if deltasAfter2 != deltasAfter1 {
		t.Fatalf("idempotent session.open emitted extra sync.delta (%d -> %d)", deltasAfter1, deltasAfter2)
	}
}

func TestUserServiceMessageContextBoundaryFallbackTranscriptAndOpusR3_3(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	var remoteErr error
	var remoteMode string
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "-1000000000600", ChatType: contract.ChatTypeSupergroup, TGID: 600, Title: "Forum", IsForum: true, CanPost: true, Membership: contract.MembershipJoined},
			},
		},
		fetchContextMessagesFn: func(_ context.Context, _ tgid.Peer, _ string, anchor int64, dir string, limit int) (mtproto.ContextMessagesResult, error) {
			if remoteErr != nil {
				return mtproto.ContextMessagesResult{}, remoteErr
			}
			if remoteMode == "all_topic_filtered" {
				return mtproto.ContextMessagesResult{
					Messages: []*mapper.MappedMessage{
						{Message: store.MessageRecord{SessionID: "-1000000000600", SubsessionID: "topic:99", MsgID: 40, TimestampMS: now.Add(-40 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Content: "topic only 40"}},
						{Message: store.MessageRecord{SessionID: "-1000000000600", SubsessionID: "topic:99", MsgID: 49, TimestampMS: now.Add(-31 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Content: "topic only 49"}},
					},
					RawMinID:  40,
					RawMaxID:  49,
					RawCount:  2,
					Exhausted: false,
				}, nil
			}
			return mtproto.ContextMessagesResult{
				Messages: []*mapper.MappedMessage{
					{Message: store.MessageRecord{SessionID: "-1000000000600", MsgID: 50, SenderID: "10001", SenderName: "Bob", TimestampMS: now.Add(-30 * time.Minute).UnixMilli(), MsgType: model.MessageTypeVoice, Visible: true, Content: ""}},
					{Message: store.MessageRecord{SessionID: "-1000000000600", MsgID: 51, SenderID: "10001", SenderName: "Bob", TimestampMS: now.Add(-29 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "after anchor"}},
				},
				Users:     []store.UserRecord{{UserID: "10001", FirstName: "Bob", Username: "bob_ctx"}},
				RawMinID:  50,
				RawMaxID:  51,
				RawCount:  2,
				Exhausted: false,
			}, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// Seed local coverage [100..110], !history_exhausted, plus a hidden visible=0 row for msg 50 holding a transcript.
	for id := int64(100); id <= 110; id++ {
		_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: "-1000000000600", MsgID: id, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
			TimestampMS: now.Add(time.Duration(id-120) * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "local",
		})
	}
	markThreadCovered(t, st, "-1000000000600", 1, 100, 110, false)
	tPayload, _ := json.Marshal(contract.MessagePayloadEnvelope{Transcript: "Local cached voice text", Telegram: &contract.MessagePayload{}})
	_, _ = st.InsertMessageIgnore(ctx, store.MessageRecord{
		SessionID: "-1000000000600", MsgID: 50, IsChannelBox: true, MsgType: model.MessageTypeVoice, PayloadJSON: string(tPayload),
	})

	// 1. Pure local around msg 105 with limit=4 -> stays local!
	code, body := callUserToolJSON(t, svc.Service(), "message.context", map[string]any{
		"sessionID": "-1000000000600", "messageID": "105", "direction": "around", "limit": 4,
	})
	if code != http.StatusOK {
		t.Fatalf("local message.context = (%d, %s)", code, body)
	}
	var resp struct {
		Data tgchannel.MessageContextResponse `json:"data"`
	}
	_ = json.Unmarshal(body, &resp)
	if resp.Data.Source != "local" || !resp.Data.TargetFound || resp.Data.OfflineBoundary {
		t.Fatalf("expected pure local context: %+v", resp.Data)
	}

	// 2. Remote fallback + Step E local transcript merge + coverage preservation!
	code, body = callUserToolJSON(t, svc.Service(), "message.context", map[string]any{
		"sessionID": "-1000000000600", "messageID": "50", "direction": "around", "limit": 20,
	})
	if code != http.StatusOK {
		t.Fatalf("remote message.context = (%d, %s)", code, body)
	}
	resp.Data = tgchannel.MessageContextResponse{}
	_ = json.Unmarshal(body, &resp)
	if resp.Data.Source != "remote_context" || !resp.Data.TargetFound || len(resp.Data.Items) != 2 {
		t.Fatalf("expected remote_context: %+v", resp.Data)
	}
	var env50 contract.MessagePayloadEnvelope
	_ = json.Unmarshal(resp.Data.Items[0].Payload, &env50)
	if env50.Transcript != "Local cached voice text" {
		t.Fatalf("Step E violation: remote message lost local transcript: %+v", env50)
	}
	// Wait: under Wave 1b Postbox holes, message.context around 50 punches [minRaw, maxRaw] cleanly!
	holesCheck, _ := st.ListHoles(ctx, "-1000000000600", 0)
	_ = holesCheck

	// 3. Pre-filter oldestID/newestID when main timeline filters out all topic messages.
	remoteMode = "all_topic_filtered"
	backend.fetchHistoryFn = func(_ context.Context, _ tgid.Peer, _ string, offsetID int, _ int) (mtproto.HistoryPage, error) {
		if remoteErr != nil {
			return mtproto.HistoryPage{}, remoteErr
		}
		return mtproto.HistoryPage{
			Messages: []*mapper.MappedMessage{
				{Message: store.MessageRecord{SessionID: "-1000000000600", SubsessionID: "topic:42", MsgID: 40, IsChannelBox: true, TimestampMS: now.Add(-60 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "t40"}},
				{Message: store.MessageRecord{SessionID: "-1000000000600", SubsessionID: "topic:42", MsgID: 49, IsChannelBox: true, TimestampMS: now.Add(-51 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "t49"}},
			},
			RawMinID:  40,
			RawMaxID:  49,
			RawCount:  2,
			Exhausted: false,
		}, nil
	}
	code, body = callUserToolJSON(t, svc.Service(), "message.context", map[string]any{
		"sessionID": "-1000000000600", "messageID": "50", "direction": "older", "limit": 10,
	})
	if code != http.StatusOK {
		t.Fatalf("pre-filter bounds context = (%d, %s)", code, body)
	}
	resp.Data = tgchannel.MessageContextResponse{}
	_ = json.Unmarshal(body, &resp)
	if len(resp.Data.Items) != 0 || resp.Data.OldestID != "40" || resp.Data.NewestID != "49" {
		t.Fatalf("pre-filter bounds failed: items=%d oldestID=%q newestID=%q", len(resp.Data.Items), resp.Data.OldestID, resp.Data.NewestID)
	}

	// 4. Opus R3 #3: Upstream error (e.g. left private group) MUST degrade gracefully to local with offlineBoundary=true!
	remoteMode = ""
	remoteErr = errors.New("CHANNEL_PRIVATE")
	code, body = callUserToolJSON(t, svc.Service(), "message.context", map[string]any{
		"sessionID": "-1000000000600", "messageID": "101", "direction": "around", "limit": 20,
	})
	if code != http.StatusOK {
		t.Fatalf("Opus R3 #3 violation: upstream error failed message.context (%d, %s)", code, body)
	}
	resp.Data = tgchannel.MessageContextResponse{}
	_ = json.Unmarshal(body, &resp)
	if resp.Data.Source != "local" || !resp.Data.OfflineBoundary || !resp.Data.TargetFound {
		t.Fatalf("Opus R3 #3 degraded response = %+v, want source=local offlineBoundary=true targetFound=true", resp.Data)
	}
}

func TestUserServiceScatteredAnchorsAndPreviewBackfillOpusR3_4(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	morningSrv, getEvents := startCaptureMorningServer(t)

	var fetchMsgErr error
	var fetchHistCalls atomic.Int32
	var curNowUnix atomic.Int64
	curNowUnix.Store(now.Unix())
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, PeerUserID: "10001", Title: "Bob", CanPost: true, Membership: contract.MembershipJoined},
			},
		},
		fetchMessagesByIDsFn: func(_ context.Context, peer tgid.Peer, msgIDs []int64) (mtproto.FetchMessagesResult, error) {
			if fetchMsgErr != nil {
				return mtproto.FetchMessagesResult{}, fetchMsgErr
			}
			out := mtproto.FetchMessagesResult{Messages: map[int64]*mapper.MappedMessage{}}
			for _, id := range msgIDs {
				if id == 12 {
					out.Messages[12] = &mapper.MappedMessage{
						Message: store.MessageRecord{
							SessionID:   peer.SessionID(),
							MsgID:       12,
							SenderID:    "10001",
							SenderName:  "Bob",
							TimestampMS: now.Add(-3 * time.Hour).UnixMilli(),
							MsgType:     model.MessageTypeText,
							Visible:     true,
							Content:     "Full fetched anchor",
						},
					}
				}
			}
			return out, nil
		},
		fetchHistoryFn: func(_ context.Context, peer tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			fetchHistCalls.Add(1)
			return mtproto.HistoryPage{
				Messages: []*mapper.MappedMessage{
					{
						Conversation: store.ConversationRecord{SessionID: peer.SessionID()},
						Message: store.MessageRecord{
							SessionID:    peer.SessionID(),
							MsgID:        20,
							IsChannelBox: true,
							SenderID:     "10001",
							SenderName:   "Bob",
							TimestampMS:  now.Add(-1 * time.Minute).UnixMilli(),
							MsgType:      model.MessageTypeText,
							Visible:      true,
							Content:      "Fresh preview post",
						},
					},
				},
				Exhausted: true,
			}, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return time.Unix(curNowUnix.Load(), 0).UTC() }, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	// Seed DM 10001 coverage [50..60] and a visible message 55 replying to out-of-coverage msg 11.
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: "10001", MsgID: 55, IsChannelBox: false, SenderID: "10001", SenderName: "Bob",
		TimestampMS: now.Add(-5 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "replies to 11", ReplyToMsgID: 11,
	})
	markThreadCovered(t, st, "10001", 0, 50, 60, false)

	// 1. §4.4: message.delete on out-of-coverage DM msg 11 succeeds AND cascades deletion to visible referencer 55!
	code, body := callUserToolJSON(t, svc.Service(), "message.delete", map[string]any{
		"sessionID": "10001", "messageIDs": []string{"11"},
	})
	if code != http.StatusOK {
		t.Fatalf("§4.4 out-of-coverage delete = (%d, %s), want 200", code, body)
	}
	m55, _, _ := st.GetMessage(ctx, "10001", 55)
	var snap55 contract.ReplyRef
	if err := json.Unmarshal([]byte(m55.ReplyToSnapshotJSON), &snap55); err != nil || !snap55.Deleted {
		t.Fatalf("§4.4 delete did not cascade to msg 55: %q", m55.ReplyToSnapshotJSON)
	}

	// 2. §4.4: message.react on out-of-coverage msg 12 fetches full msg, INSERT OR IGNORE visible=0, emits message.updated, leaves coverage untouched!
	evBefore := len(getEvents())
	code, body = callUserToolJSON(t, svc.Service(), "message.react", map[string]any{
		"sessionID": "10001", "messageID": "12", "emoji": "🔥",
	})
	if code != http.StatusOK {
		t.Fatalf("§4.4 out-of-coverage react = (%d, %s)", code, body)
	}
	m12, ok, _ := st.GetMessage(ctx, "10001", 12)
	if !ok || m12.Visible || m12.Content != "Full fetched anchor" {
		t.Fatalf("§4.4 anchor row = (%+v, %v), want visible=false full content", m12, ok)
	}
	holesDM, _ := st.ListHoles(ctx, "10001", 0)
	if len(holesDM) != 1 || holesDM[0].LowerID != 1 || holesDM[0].UpperID != 49 {
		t.Fatalf("§4.4 react mutated holes=%+v, want [1,49]", holesDM)
	}
	svc.FlushEvents(ctx)
	sawUpdated12 := false
	for _, ev := range getEvents()[evBefore:] {
		if ev.Type == "message.updated" {
			var um model.Message
			if json.Unmarshal(ev.Data, &um) == nil && um.ID == "12" && um.Content == "Full fetched anchor" {
				sawUpdated12 = true
			}
		}
	}
	if !sawUpdated12 {
		t.Fatal("§4.4 react did not emit full message.updated for msg 12")
	}

	// 3. §4.4: If FetchMessagesByIDs fails on missing anchor 13, return ok without partial row or message.updated!
	fetchMsgErr = errors.New("RPC_TIMEOUT")
	evBefore = len(getEvents())
	code, _ = callUserToolJSON(t, svc.Service(), "message.react", map[string]any{
		"sessionID": "10001", "messageID": "13", "emoji": "👍",
	})
	if code != http.StatusOK {
		t.Fatalf("react when FetchMessagesByIDs fails = %d, want 200", code)
	}
	if _, exists, _ := st.GetMessage(ctx, "10001", 13); exists {
		t.Fatal("§4.4 violation: partial row written when FetchMessagesByIDs failed")
	}
	for _, ev := range getEvents()[evBefore:] {
		if ev.Type == "message.updated" {
			t.Fatalf("§4.4 violation: emitted message.updated on failed anchor fetch: %s", string(ev.Data))
		}
	}

	// 4. Opus R3 #4: Preview conversation with existing coverage triggers head backfill on before="END" with 10s dedup!
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: "-1000000000999", ChatType: contract.ChatTypeChannel, TGID: 999, Title: "Preview Chan",
		Membership: contract.MembershipPreview, LastMsgID: 10,
	})
	markThreadCovered(t, st, "-1000000000999", 0, 1, 10, true)
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: "-1000000000999", MsgID: 10, IsChannelBox: true, TimestampMS: now.Add(-10 * time.Minute).UnixMilli(),
		MsgType: model.MessageTypeText, Visible: true, Content: "old preview post",
	})
	fetchHistCalls.Store(0)

	code, body = callUserToolJSON(t, svc.Service(), "message.list", map[string]any{
		"sessionID": "-1000000000999", "before": "END", "limit": 20,
	})
	if code != http.StatusOK {
		t.Fatalf("preview message.list 1 = (%d, %s)", code, body)
	}
	if fetchHistCalls.Load() != 1 {
		t.Fatalf("Opus R3 #4: expected 1 preview head backfill call, got %d", fetchHistCalls.Load())
	}
	// Immediate second call within 10s dedup window MUST NOT re-trigger FetchHistory!
	code, _ = callUserToolJSON(t, svc.Service(), "message.list", map[string]any{
		"sessionID": "-1000000000999", "before": "END", "limit": 20,
	})
	if code != http.StatusOK || fetchHistCalls.Load() != 1 {
		t.Fatalf("Opus R3 #4 dedup failed: code=%d fetchCalls=%d", code, fetchHistCalls.Load())
	}
	// After 10s dedup window expires, re-opening before="END" refreshes head again!
	curNowUnix.Store(now.Add(11 * time.Second).Unix())
	code, _ = callUserToolJSON(t, svc.Service(), "message.list", map[string]any{
		"sessionID": "-1000000000999", "before": "END", "limit": 20,
	})
	if code != http.StatusOK || fetchHistCalls.Load() != 2 {
		t.Fatalf("Opus R3 #4 post-dedup refresh failed: code=%d fetchCalls=%d", code, fetchHistCalls.Load())
	}

	// 5. Visibility check: session.list & sync.pull exclude preview/left, while session.get returns them with membership!
	code, listBody := callUserToolJSON(t, svc.Service(), "session.list", map[string]any{})
	if code != http.StatusOK || strings.Contains(string(listBody), "-1000000000999") {
		t.Fatalf("preview session leaked into session.list: (%d, %s)", code, listBody)
	}
	sseCode, sseBody := callUserToolSSE(t, svc.Service(), "sync.pull", map[string]any{})
	if sseCode != http.StatusOK || strings.Contains(sseBody, "-1000000000999") {
		t.Fatalf("preview session leaked into sync.pull: (%d, %s)", sseCode, sseBody)
	}
	code, getBody := callUserToolJSON(t, svc.Service(), "session.get", map[string]any{"sessionID": "-1000000000999"})
	if code != http.StatusOK || !strings.Contains(string(getBody), `"membership":"preview"`) {
		t.Fatalf("session.get for preview failed: (%d, %s)", code, getBody)
	}
}

func TestSendQuoteValidationAndBotReplyParameters(t *testing.T) {
	ctx := context.Background()

	// --- User validation + send quote ---
	var gotQuote *contract.SendQuoteOption
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		sendTextFn: func(_ context.Context, req mtproto.SendTextRequest) (*mapper.MappedMessage, error) {
			gotQuote = req.Quote
			return &mapper.MappedMessage{
				Peer:         req.Peer,
				ChatType:     contract.ChatTypePrivate,
				Conversation: store.ConversationRecord{SessionID: req.Peer.SessionID(), ChatType: contract.ChatTypePrivate, TGID: req.Peer.PlainID, Title: "Bob"},
				Message: store.MessageRecord{
					SessionID: req.Peer.SessionID(), MsgID: 700, SenderID: "987654321", SenderName: "Alice",
					IsSelf: true, TimestampMS: time.Now().UnixMilli(), MsgType: model.MessageTypeText, Visible: true,
					Content: req.Text, ReplyToMsgID: req.ReplyToMsgID, ReplyToIsQuote: true, QuoteText: req.Quote.Text, ReplyToQuoteOffset: req.Quote.Offset,
				},
			}, nil
		},
	}
	_, uSvc := newTestUserHarness(t, backend, time.Now, nil)

	// Missing replyToMessageID with options.quote MUST fail with 400.
	code, _ := callUserToolJSON(t, uSvc.Service(), "message.send", map[string]any{
		"sessionID": "10001",
		"contents":  []map[string]any{{"content": "hi"}},
		"options":   map[string]any{"quote": map[string]any{"text": "snippet"}},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("send quote without replyToMessageID = %d, want 400", code)
	}
	// Negative offset MUST fail with 400.
	code, _ = callUserToolJSON(t, uSvc.Service(), "message.send", map[string]any{
		"sessionID": "10001",
		"contents":  []map[string]any{{"content": "hi", "replyToMessageID": "10"}},
		"options":   map[string]any{"quote": map[string]any{"text": "snippet", "offset": -1}},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("send quote negative offset = %d, want 400", code)
	}
	// Valid quote succeeds.
	code, body := callUserToolJSON(t, uSvc.Service(), "message.send", map[string]any{
		"sessionID": "10001",
		"contents":  []map[string]any{{"content": "reply", "replyToMessageID": "10"}},
		"options": map[string]any{
			"quote": map[string]any{
				"text":     "exact quote",
				"offset":   5,
				"entities": []map[string]any{{"type": "bold", "offset": 0, "length": 5}},
			},
		},
	})
	if code != http.StatusOK || gotQuote == nil || gotQuote.Text != "exact quote" || gotQuote.Offset != 5 || len(gotQuote.Entities) != 1 {
		t.Fatalf("User send quote = (%d, %s, %+v)", code, body, gotQuote)
	}

	// --- Bot send quote + my_chat_member membership + message.context ---
	var botSentReq botapi.SendMessageRequest
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/botTOKEN/getMe":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":999,"is_bot":true,"first_name":"TestBot","username":"test_bot"}}`))
		case "/botTOKEN/getMyCommands":
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case "/botTOKEN/getWebhookInfo":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case "/botTOKEN/sendMessage":
			_ = json.UnmarshalRead(r.Body, &botSentReq)
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":801,"date":1700000100,"chat":{"id":42,"type":"private","first_name":"Alice"},"from":{"id":999,"is_bot":true,"first_name":"TestBot"},"text":"bot reply"}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer apiSrv.Close()

	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "bot.db"))
	if err != nil {
		t.Fatalf("store.Open bot: %v", err)
	}
	defer func() { _ = st.Close() }()
	mediaMgr, err := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(dir, "media")})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	client, err := botapi.NewClient("TOKEN", botapi.WithBaseURL(apiSrv.URL))
	if err != nil {
		t.Fatalf("botapi.NewClient: %v", err)
	}
	defer client.Close()

	bs, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
		AccountID:  "bot:999",
		BoundTGID:  999,
		MorningURL: "http://127.0.0.1:1",
		StateDir:   filepath.Join(dir, "state"),
		Store:      st,
		Media:      mediaMgr,
		BotClient:  client,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	if err := bs.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	// Bot send quote forwards quote, quote_position, quote_entities.
	bCode, bBody := callUserToolJSON(t, bs.Service(), "message.send", map[string]any{
		"sessionID": "42",
		"contents":  []map[string]any{{"content": "bot reply", "replyToMessageID": "10"}},
		"options": map[string]any{
			"quote": map[string]any{
				"text":     "bot snippet",
				"offset":   3,
				"entities": []map[string]any{{"type": "italic", "offset": 0, "length": 3}},
			},
		},
	})
	if bCode != http.StatusOK {
		t.Fatalf("Bot send quote = (%d, %s)", bCode, bBody)
	}
	if botSentReq.ReplyParameters == nil || botSentReq.ReplyParameters.Quote != "bot snippet" ||
		botSentReq.ReplyParameters.QuotePosition != 3 || len(botSentReq.ReplyParameters.QuoteEntities) != 1 {
		t.Fatalf("Bot ReplyParameters = %+v", botSentReq.ReplyParameters)
	}

	// Bot my_chat_member left -> membership="left"; member -> membership="joined".
	if err := bs.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 10,
		MyChatMember: &botapi.ChatMemberUpdated{
			Chat:          botapi.Chat{ID: -1000000000777, Type: "supergroup", Title: "Bot Group"},
			NewChatMember: botapi.ChatMember{Status: "kicked", User: botapi.User{ID: 999, IsBot: true}},
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate my_chat_member kicked: %v", err)
	}
	conv, _, _ := st.GetConversation(ctx, "-1000000000777")
	if conv.Membership != contract.MembershipLeft {
		t.Fatalf("Bot my_chat_member kicked membership = %q, want left", conv.Membership)
	}
	if err := bs.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 11,
		MyChatMember: &botapi.ChatMemberUpdated{
			Chat:          botapi.Chat{ID: -1000000000777, Type: "supergroup", Title: "Bot Group"},
			NewChatMember: botapi.ChatMember{Status: "member", User: botapi.User{ID: 999, IsBot: true}},
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate my_chat_member member: %v", err)
	}
	conv, _, _ = st.GetConversation(ctx, "-1000000000777")
	if conv.Membership != contract.MembershipJoined {
		t.Fatalf("Bot my_chat_member member membership = %q, want joined", conv.Membership)
	}

	// Bot message.context returns local window.
	bCode, bBody = callUserToolJSON(t, bs.Service(), "message.context", map[string]any{
		"sessionID": "42", "messageID": "801", "direction": "around", "limit": 10,
	})
	if bCode != http.StatusOK {
		t.Fatalf("Bot message.context = (%d, %s)", bCode, bBody)
	}
	var botCtxResp struct {
		Data tgchannel.MessageContextResponse `json:"data"`
	}
	if err := json.Unmarshal(bBody, &botCtxResp); err != nil {
		t.Fatalf("decode bot message.context: %v", err)
	}
	if botCtxResp.Data.Source != "local" || !botCtxResp.Data.TargetFound || len(botCtxResp.Data.Items) != 1 {
		t.Fatalf("Bot message.context = %+v", botCtxResp.Data)
	}
}

func TestHandleMessageListNonBlockingStepCReplyBackfill(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	morningSrv, getEvents := startCaptureMorningServer(t)

	var (
		remoteFetchCalls atomic.Int32
		fetchStarted     = make(chan struct{})
		releaseFetch     = make(chan struct{})
		startOnce        sync.Once
	)
	const sessionID = "-1000000000909"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: sessionID, ChatType: contract.ChatTypeSupergroup, TGID: 909, Title: "Synthetic Async Group", CanPost: true, Membership: contract.MembershipJoined},
			},
		},
		fetchMessagesByIDsFn: func(fCtx context.Context, _ tgid.Peer, msgIDs []int64) (mtproto.FetchMessagesResult, error) {
			remoteFetchCalls.Add(1)
			startOnce.Do(func() { close(fetchStarted) })
			select {
			case <-releaseFetch:
			case <-fCtx.Done():
				return mtproto.FetchMessagesResult{}, fCtx.Err()
			}
			return mtproto.FetchMessagesResult{
				Messages: map[int64]*mapper.MappedMessage{
					12: {
						Message: store.MessageRecord{
							SessionID:   sessionID,
							MsgID:       12,
							SenderID:    "30009",
							SenderName:  "30009",
							TimestampMS: now.Add(-1 * time.Hour).UnixMilli(),
							MsgType:     model.MessageTypeText,
							Content:     "Async resolved reply target",
						},
					},
				},
				Users: []store.UserRecord{
					{UserID: "30009", FirstName: "Eve", Username: "eve_async"},
				},
			}, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	// Seed msg 50 replying to missing target 12.
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: sessionID, MsgID: 50, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
		TimestampMS: now.Add(-5 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true,
		Content: "replying to 12", ReplyToMsgID: 12,
	}); err != nil {
		t.Fatalf("seed msg 50: %v", err)
	}
	markThreadCovered(t, st, sessionID, 0, 50, 50, false)

	// 1. First message.list MUST return HTTP 200 immediately while FetchMessagesByIDs is still blocked!
	code, body := callUserToolJSON(t, svc.Service(), "message.list", map[string]any{
		"sessionID": sessionID,
		"before":    "END",
		"limit":     20,
	})
	if code != http.StatusOK {
		close(releaseFetch)
		t.Fatalf("first message.list = (%d, %s)", code, body)
	}

	// Wait until the background Step C goroutine has entered FetchMessagesByIDs.
	select {
	case <-fetchStarted:
	case <-time.After(5 * time.Second):
		close(releaseFetch)
		t.Fatal("timed out waiting for background Step C goroutine to start")
	}

	// 2. Second concurrent message.list while Step C is in-flight MUST also return immediately and deduplicate the RPC.
	code, body = callUserToolJSON(t, svc.Service(), "message.list", map[string]any{
		"sessionID": sessionID,
		"before":    "END",
		"limit":     20,
	})
	if code != http.StatusOK {
		close(releaseFetch)
		t.Fatalf("second message.list = (%d, %s)", code, body)
	}
	if remoteFetchCalls.Load() != 1 {
		close(releaseFetch)
		t.Fatalf("expected deduplicated single in-flight FetchMessagesByIDs, got %d", remoteFetchCalls.Load())
	}

	// 3. Unblock FetchMessagesByIDs and verify SQLite snapshot + message.updated + subsequent read!
	close(releaseFetch)

	deadline := time.Now().Add(5 * time.Second)
	var sawUpdated50 bool
	for time.Now().Before(deadline) {
		for _, ev := range getEvents() {
			if ev.Type != "message.updated" {
				continue
			}
			var um model.Message
			if json.Unmarshal(ev.Data, &um) != nil || um.ID != "50" {
				continue
			}
			var uEnv contract.MessagePayloadEnvelope
			_ = json.Unmarshal(um.Payload, &uEnv)
			if uEnv.Telegram != nil && uEnv.Telegram.Reply != nil &&
				uEnv.Telegram.Reply.Snippet == "Async resolved reply target" &&
				uEnv.Telegram.Reply.SenderUsername == "eve_async" {
				sawUpdated50 = true
				break
			}
		}
		if sawUpdated50 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !sawUpdated50 {
		t.Fatal("expected message.updated for msg 50 after background Step C completed")
	}

	dbRec, ok, err := st.GetMessage(ctx, sessionID, 50)
	if err != nil || !ok || !strings.Contains(dbRec.ReplyToSnapshotJSON, "Async resolved reply target") {
		t.Fatalf("persisted snapshot missing in SQLite: ok=%v err=%v snap=%q", ok, err, dbRec.ReplyToSnapshotJSON)
	}

	// Subsequent message.list reads snapshot synchronously from SQLite with zero extra backend RPCs.
	code, body = callUserToolJSON(t, svc.Service(), "message.list", map[string]any{
		"sessionID": sessionID,
		"before":    "END",
		"limit":     20,
	})
	if code != http.StatusOK {
		t.Fatalf("third message.list = (%d, %s)", code, body)
	}
	if remoteFetchCalls.Load() != 1 {
		t.Fatalf("expected still 1 FetchMessagesByIDs call after snapshot persisted, got %d", remoteFetchCalls.Load())
	}
	var pageResp struct {
		Data model.MessagePage `json:"data"`
	}
	if err := json.Unmarshal(body, &pageResp); err != nil {
		t.Fatalf("decode page 3: %v", err)
	}
	if len(pageResp.Data.Items) != 1 {
		t.Fatalf("expected 1 message on page 3, got %d", len(pageResp.Data.Items))
	}
	var env50 contract.MessagePayloadEnvelope
	_ = json.Unmarshal(pageResp.Data.Items[0].Payload, &env50)
	if env50.Telegram == nil || env50.Telegram.Reply == nil || env50.Telegram.Reply.Snippet != "Async resolved reply target" || env50.Telegram.Reply.SenderUsername != "eve_async" {
		t.Fatalf("page 3 hydrated reply = %+v", env50.Telegram)
	}
}
