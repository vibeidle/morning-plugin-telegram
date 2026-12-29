package channel_test

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/rs/zerolog"
	"github.com/vibeidle/morning/pkg/channel/content"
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

func mustPayloadJSON(t *testing.T, env contract.MessagePayloadEnvelope) string {
	t.Helper()
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return string(raw)
}

func mustMediaJSON(t *testing.T, items []model.Media) string {
	t.Helper()
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal media: %v", err)
	}
	return string(raw)
}

func seedPR3LocalMessages(t *testing.T, ctx context.Context, st *store.Store, sessionID string) {
	t.Helper()
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:   sessionID,
		ChatType:    contract.ChatTypeSupergroup,
		TGID:        1234567890,
		Title:       "Engineering Forum",
		Membership:  contract.MembershipJoined,
		IsForum:     true,
		PinnedMsgID: 12,
		UpdatedAt:   time.Now().UnixMilli(),
	})
	markThreadCovered(t, st, sessionID, 1, 10, 20, false)
	_ = st.UpsertTopic(ctx, store.TopicRecord{
		SessionID:    sessionID,
		SubsessionID: "topic:42",
		AnchorMsgID:  42,
		Title:        "Release Engineering",
	})

	msgs := []store.MessageRecord{
		// General (subsessionID == "")
		{
			SessionID: sessionID, MsgID: 10, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
			TimestampMS: 1000, MsgType: model.MessageTypeImage, Visible: true, Content: "photo caption",
			MediaJSON: mustMediaJSON(t, []model.Media{{Type: model.MediaTypeImage, URL: "media://img1", MIMEType: "image/jpeg"}}),
		},
		{
			SessionID: sessionID, MsgID: 11, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
			TimestampMS: 1100, MsgType: model.MessageTypeVideo, Visible: true, Content: "demo clip",
			MediaJSON: mustMediaJSON(t, []model.Media{{Type: model.MediaTypeVideo, URL: "media://vid1", MIMEType: "video/mp4"}}),
		},
		{
			SessionID: sessionID, MsgID: 12, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
			TimestampMS: 1200, MsgType: model.MessageTypeFile, Visible: true, IsMentionSelf: true, Content: "quarterly spec",
			MediaJSON: mustMediaJSON(t, []model.Media{{Type: model.MediaTypeFile, URL: "media://doc1", Name: "spec.pdf", MIMEType: "application/pdf"}}),
		},
		{
			SessionID: sessionID, MsgID: 13, IsChannelBox: true, SenderID: "10002", SenderName: "Carol",
			TimestampMS: 1300, MsgType: model.MessageTypeFile, Visible: true, Content: "soundtrack",
			MediaJSON: mustMediaJSON(t, []model.Media{{Type: model.MediaTypeFile, URL: "media://aud1", Name: "track.mp3", MIMEType: "audio/mpeg", DurationMilliseconds: 180000}}),
		},
		{
			SessionID: sessionID, MsgID: 14, IsChannelBox: true, SenderID: "10002", SenderName: "Carol",
			TimestampMS: 1400, MsgType: model.MessageTypeVoice, Visible: true, Content: "",
			MediaJSON: mustMediaJSON(t, []model.Media{{Type: model.MediaTypeVoice, URL: "media://voc1", MIMEType: "audio/ogg"}}),
		},
		{
			SessionID: sessionID, MsgID: 15, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
			TimestampMS: 1500, MsgType: model.MessageTypeVideo, Visible: true, Content: "",
			MediaJSON:   mustMediaJSON(t, []model.Media{{Type: model.MediaTypeVideo, URL: "media://gif1", MIMEType: "video/mp4"}}),
			PayloadJSON: mustPayloadJSON(t, contract.MessagePayloadEnvelope{Telegram: &contract.MessagePayload{IsAnimation: true}}),
		},
		{
			SessionID: sessionID, MsgID: 16, IsChannelBox: true, SenderID: "10002", SenderName: "Carol",
			TimestampMS: 1600, MsgType: model.MessageTypeOther, Visible: true, Content: "[Poll] Ship Friday?",
			PayloadJSON: mustPayloadJSON(t, contract.MessagePayloadEnvelope{Telegram: &contract.MessagePayload{
				Poll: &contract.MessagePoll{PollID: "p1", Question: "Ship Friday?"},
			}}),
		},
		{
			SessionID: sessionID, MsgID: 17, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
			TimestampMS: 1700, MsgType: model.MessageTypeLink, Visible: true, Content: "https://example.com/release",
			PayloadJSON: mustPayloadJSON(t, contract.MessagePayloadEnvelope{Link: &content.Link{URL: "https://example.com/release", Title: "Release Notes"}}),
		},
		// Hidden (visible=0) and Deleted (is_deleted=1) rows must NEVER be counted or returned in local queries!
		{
			SessionID: sessionID, MsgID: 18, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
			TimestampMS: 1800, MsgType: model.MessageTypeImage, Visible: false, Content: "scattered anchor photo",
		},
		{
			SessionID: sessionID, MsgID: 19, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
			TimestampMS: 1900, MsgType: model.MessageTypeImage, Visible: true, IsDeleted: true, Content: "deleted photo",
		},
		// Topic message (topic:42)
		{
			SessionID: sessionID, SubsessionID: "topic:42", MsgID: 20, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
			TimestampMS: 2000, MsgType: model.MessageTypeFile, Visible: true, Content: "deploy checklist",
			MediaJSON: mustMediaJSON(t, []model.Media{{Type: model.MediaTypeFile, URL: "media://doc2", Name: "deploy.md", MIMEType: "text/markdown"}}),
		},
	}
	for _, m := range msgs {
		if _, _, err := st.UpsertMessage(ctx, m); err != nil {
			t.Fatalf("UpsertMessage(%d): %v", m.MsgID, err)
		}
	}
}

func TestPR3PeerSharedCountsCachingInexactOfflineAndBot(t *testing.T) {
	ctx := context.Background()
	nowVal := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	var nowMu sync.RWMutex
	getNow := func() time.Time {
		nowMu.RLock()
		defer nowMu.RUnlock()
		return nowVal
	}
	setNow := func(ts time.Time) {
		nowMu.Lock()
		nowVal = ts
		nowMu.Unlock()
	}

	var rpcCalls atomic.Int32
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchSharedCountsFn: func(_ context.Context, _ tgid.Peer, subsessionID string) (mtproto.SharedCountsResult, error) {
			rpcCalls.Add(1)
			if subsessionID == "topic:42" {
				return mtproto.SharedCountsResult{
					Counts: map[string]contract.SharedCountEntry{
						"media": {Count: 1},
						"files": {Count: 5},
						"links": {Count: 0},
						"music": {Count: 0},
						"voice": {Count: 2, Inexact: true},
						"gifs":  {Count: 0},
						"polls": {Count: 1},
					},
				}, nil
			}
			return mtproto.SharedCountsResult{
				Counts: map[string]contract.SharedCountEntry{
					"media": {Count: 120, Inexact: true},
					"files": {Count: 8},
					"links": {Count: 14},
					"music": {Count: 3},
					"voice": {Count: 6},
					"gifs":  {Count: 2},
					"polls": {Count: 4},
				},
			}, nil
		},
	}

	st, svc, _ := setupPR2bHarness(t, backend, getNow)
	sid := "-1001234567890"
	seedPR3LocalMessages(t, ctx, st, sid)

	// 1. User online: fetches once, preserves inexact, caches 60s per (sessionID, subsessionID).
	code, body := callUserToolJSON(t, svc.Service(), "peer.shared_counts", map[string]any{
		"sessionID": sid,
	})
	if code != http.StatusOK {
		t.Fatalf("peer.shared_counts status = %d, body = %s", code, string(body))
	}
	resp := decodeToolData[tgchannel.SharedCountsResponse](t, body)
	if resp.Scope != "upstream" || resp.Counts["media"].Count != 120 || !resp.Counts["media"].Inexact || resp.Counts["polls"].Count != 4 {
		t.Fatalf("unexpected upstream counts: %+v", resp)
	}
	if rpcCalls.Load() != 1 {
		t.Fatalf("rpcCalls = %d, want 1", rpcCalls.Load())
	}

	// Within 60s: served from cache (still 1 RPC).
	setNow(nowVal.Add(30 * time.Second))
	code, _ = callUserToolJSON(t, svc.Service(), "peer.shared_counts", map[string]any{"sessionID": sid})
	if code != http.StatusOK || rpcCalls.Load() != 1 {
		t.Fatalf("expected cache hit: code=%d rpcCalls=%d", code, rpcCalls.Load())
	}

	// Different subsessionID ("topic:42") has its own cache key.
	code, body = callUserToolJSON(t, svc.Service(), "peer.shared_counts", map[string]any{
		"sessionID":    sid,
		"subsessionID": "topic:42",
	})
	if code != http.StatusOK || rpcCalls.Load() != 2 {
		t.Fatalf("topic:42 counts: code=%d rpcCalls=%d body=%s", code, rpcCalls.Load(), string(body))
	}
	topicResp := decodeToolData[tgchannel.SharedCountsResponse](t, body)
	if topicResp.Counts["files"].Count != 5 || !topicResp.Counts["voice"].Inexact {
		t.Fatalf("unexpected topic counts: %+v", topicResp)
	}

	// After 61s: cache expires and triggers fresh RPC.
	setNow(nowVal.Add(61 * time.Second))
	code, _ = callUserToolJSON(t, svc.Service(), "peer.shared_counts", map[string]any{"sessionID": sid})
	if code != http.StatusOK || rpcCalls.Load() != 3 {
		t.Fatalf("expected cache expiry: code=%d rpcCalls=%d", code, rpcCalls.Load())
	}

	// 2. User offline: falls back to local SQLite with scope="local_cached", ignoring visible=0 and is_deleted=1.
	backend.cb.OnStateChanged(mtproto.BackendState{ConnectionState: contract.ConnectionStateReconnecting})
	code, body = callUserToolJSON(t, svc.Service(), "peer.shared_counts", map[string]any{"sessionID": sid})
	if code != http.StatusOK {
		t.Fatalf("offline peer.shared_counts status = %d body = %s", code, string(body))
	}
	offlineResp := decodeToolData[tgchannel.SharedCountsResponse](t, body)
	if offlineResp.Scope != "local_cached" {
		t.Fatalf("offline scope = %q, want local_cached", offlineResp.Scope)
	}
	// General has: 1 photo + 1 video = 2 media, 1 file (spec.pdf), 1 music (track.mp3), 1 voice, 1 gif, 1 poll, 1 link.
	if offlineResp.Counts["media"].Count != 2 ||
		offlineResp.Counts["files"].Count != 1 ||
		offlineResp.Counts["music"].Count != 1 ||
		offlineResp.Counts["voice"].Count != 1 ||
		offlineResp.Counts["gifs"].Count != 1 ||
		offlineResp.Counts["polls"].Count != 1 ||
		offlineResp.Counts["links"].Count != 1 {
		t.Fatalf("unexpected offline local counts: %+v", offlineResp.Counts)
	}

	// 3. Bot service: local counts with scope="local_since_join".
	botStore, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("bot store.Open: %v", err)
	}
	defer func() { _ = botStore.Close() }()
	seedPR3LocalMessages(t, ctx, botStore, sid)

	botMedia, err := media.NewManager(media.Options{ServiceCtx: ctx, Store: botStore, MediaDir: filepath.Join(t.TempDir(), "bmedia")})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	botClient, err := botapi.NewClient("10003:TESTTOKEN", botapi.WithBaseURL("http://127.0.0.1:1"))
	if err != nil {
		t.Fatalf("botapi.NewClient: %v", err)
	}
	defer botClient.Close()
	botSvc, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
		AccountID:  "bot:10003",
		BoundTGID:  10003,
		MorningURL: "http://127.0.0.1:1",
		StateDir:   filepath.Join(t.TempDir(), "bstate"),
		Store:      botStore,
		Media:      botMedia,
		BotClient:  botClient,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}

	code, body = callUserToolJSON(t, botSvc.Service(), "peer.shared_counts", map[string]any{"sessionID": sid})
	if code != http.StatusOK {
		t.Fatalf("bot peer.shared_counts status = %d body = %s", code, string(body))
	}
	botResp := decodeToolData[tgchannel.SharedCountsResponse](t, body)
	if botResp.Scope != "local_since_join" || botResp.Counts["media"].Count != 2 || botResp.Counts["files"].Count != 1 {
		t.Fatalf("unexpected bot counts: %+v", botResp)
	}
	// Topic counts on Bot only see topic:42's 1 file.
	code, body = callUserToolJSON(t, botSvc.Service(), "peer.shared_counts", map[string]any{
		"sessionID":    sid,
		"subsessionID": "topic:42",
	})
	if code != http.StatusOK {
		t.Fatalf("bot topic counts status = %d", code)
	}
	botTopicResp := decodeToolData[tgchannel.SharedCountsResponse](t, body)
	if botTopicResp.Counts["files"].Count != 1 || botTopicResp.Counts["media"].Count != 0 {
		t.Fatalf("unexpected bot topic counts: %+v", botTopicResp)
	}
	// Bot peer.shared_media returns scope="local_since_join".
	code, body = callUserToolJSON(t, botSvc.Service(), "peer.shared_media", map[string]any{
		"sessionID": sid,
		"kind":      "polls",
	})
	if code != http.StatusOK {
		t.Fatalf("bot peer.shared_media status = %d body = %s", code, string(body))
	}
	botMediaResp := decodeToolData[tgchannel.SharedMediaResponse](t, body)
	if botMediaResp.Scope != "local_since_join" || len(botMediaResp.Items) != 1 || botMediaResp.Items[0].ID != "16" || botMediaResp.TotalCount != 1 {
		t.Fatalf("unexpected bot peer.shared_media: %+v", botMediaResp)
	}
}

func TestPR3PeerSharedMediaPaginationStepETranscriptAndInvariants(t *testing.T) {
	ctx := context.Background()
	sid := "-1001234567890"

	var sawReqs []mtproto.MessagesSearchPageRequest
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		searchMessagesPageFn: func(_ context.Context, req mtproto.MessagesSearchPageRequest) (mtproto.MessagesSearchPageResult, error) {
			sawReqs = append(sawReqs, req)
			switch {
			case req.FilterKind == "photos" && req.OffsetID == 0:
				// Page 1 returns ONLY topic:42 messages -> General ("") filters them all out,
				// but nextOffsetID MUST still be pre-filter rawMinID (199) and hasMore=true!
				return mtproto.MessagesSearchPageResult{
					RawItems: []mtproto.RawSearchMessage{
						{RawID: 200, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{
							SessionID: sid, SubsessionID: "topic:42", MsgID: 200, SenderID: "10001", SenderName: "Bob",
							TimestampMS: 5000, MsgType: model.MessageTypeImage, Visible: true, Content: "topic photo 1",
						}}},
						{RawID: 199, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{
							SessionID: sid, SubsessionID: "topic:42", MsgID: 199, SenderID: "10001", SenderName: "Bob",
							TimestampMS: 4900, MsgType: model.MessageTypeImage, Visible: true, Content: "topic photo 2",
						}}},
					},
					Users: []store.UserRecord{
						{UserID: "30001", FirstName: "Dave", Username: "dave_new", IsContact: true, UpdatedAt: time.Now().UnixMilli()},
						{UserID: "30002", FirstName: "Eve", Username: "eve_new", IsContact: true, UpdatedAt: time.Now().UnixMilli()},
					},
					TotalCount: 3,
					RawMinID:   199,
					RawCount:   2,
					Exact:      false,
				}, nil
			case req.FilterKind == "photos" && req.OffsetID == 199:
				return mtproto.MessagesSearchPageResult{
					RawItems: []mtproto.RawSearchMessage{
						{RawID: 150, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{
							SessionID: sid, SubsessionID: "", MsgID: 150, SenderID: "30001", SenderName: "30001",
							TimestampMS: 4500, MsgType: model.MessageTypeImage, Visible: true, Content: "general photo",
						}}},
					},
					TotalCount: 3,
					RawMinID:   150,
					RawCount:   1,
					Exact:      false,
				}, nil
			case req.FilterKind == "voice":
				// Remote voice message (500) without transcript on wire -> Step E must merge local transcript!
				return mtproto.MessagesSearchPageResult{
					RawItems: []mtproto.RawSearchMessage{
						{RawID: 500, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{
							SessionID: sid, SubsessionID: "", MsgID: 500, SenderID: "10001", SenderName: "Bob",
							TimestampMS: 6000, MsgType: model.MessageTypeVoice, Visible: true,
							PayloadJSON: mustPayloadJSON(t, contract.MessagePayloadEnvelope{Telegram: &contract.MessagePayload{}}),
						}}},
					},
					TotalCount: 1,
					RawMinID:   500,
					RawCount:   1,
					Exact:      true,
				}, nil
			default:
				return mtproto.MessagesSearchPageResult{Exact: true}, nil
			}
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, nil)
	seedPR3LocalMessages(t, ctx, st, sid)

	// Seed a visible=0 scattered anchor for voice msg 500 with a persisted transcript to test Step E merge.
	if _, err := st.InsertMessageIgnore(ctx, store.MessageRecord{
		SessionID: sid, MsgID: 500, IsChannelBox: true, SenderID: "10001", SenderName: "Bob",
		TimestampMS: 6000, MsgType: model.MessageTypeVoice, Visible: false,
		PayloadJSON: mustPayloadJSON(t, contract.MessagePayloadEnvelope{
			Transcript: "Persisted local voice transcript",
			Telegram:   &contract.MessagePayload{},
		}),
	}); err != nil {
		t.Fatalf("InsertMessageIgnore(500): %v", err)
	}

	// Validation: invalid kind and out-of-range limit rejected.
	if code, _ := callUserToolJSON(t, svc.Service(), "peer.shared_media", map[string]any{
		"sessionID": sid, "kind": "stickers",
	}); code != http.StatusBadRequest {
		t.Fatalf("invalid kind status = %d, want 400", code)
	}
	if code, _ := callUserToolJSON(t, svc.Service(), "peer.shared_media", map[string]any{
		"sessionID": sid, "kind": "photos", "limit": 51,
	}); code != http.StatusBadRequest {
		t.Fatalf("limit=51 status = %d, want 400", code)
	}

	seqBefore, _ := st.DirectorySeq(ctx)
	convBefore, _, _ := st.GetConversation(ctx, sid)

	// Page 1: filtered empty by General isolation, yet nextOffsetID=199 and hasMore=true!
	code, body := callUserToolJSON(t, svc.Service(), "peer.shared_media", map[string]any{
		"sessionID": sid,
		"kind":      "photos",
		"limit":     2,
	})
	if code != http.StatusOK {
		t.Fatalf("peer.shared_media page 1 status = %d body = %s", code, string(body))
	}
	page1 := decodeToolData[tgchannel.SharedMediaResponse](t, body)
	if page1.Scope != "upstream" || len(page1.Items) != 0 || page1.NextOffsetID != 199 || !page1.HasMore {
		t.Fatalf("unexpected page1: items=%d nextOffsetID=%d hasMore=%v scope=%q", len(page1.Items), page1.NextOffsetID, page1.HasMore, page1.Scope)
	}

	// Page 2 using string offsetID ("199") matching the React bridge (and verifying string/int compatibility).
	code, body = callUserToolJSON(t, svc.Service(), "peer.shared_media", map[string]any{
		"sessionID": sid,
		"kind":      "photos",
		"offsetID":  "199",
		"limit":     2,
	})
	if code != http.StatusOK {
		t.Fatalf("peer.shared_media page 2 status = %d body = %s", code, string(body))
	}
	page2 := decodeToolData[tgchannel.SharedMediaResponse](t, body)
	if len(page2.Items) != 1 || page2.Items[0].ID != "150" || page2.Items[0].SenderName != "Dave" || page2.HasMore {
		t.Fatalf("unexpected page2: %+v", page2)
	}

	// Verify directory_seq strictly advanced for both directory-projected contacts and emitted contiguous sync.delta events.
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore+2 {
		t.Fatalf("directory_seq = %d, want %d (+2 for 2 new directory contacts)", seqAfter, seqBefore+2)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		ds := collectPR2bSyncDeltas(getEvents)
		return len(ds) > 0 && ds[len(ds)-1].Seq >= seqAfter
	}, "contiguous sync.delta events for shared_media users")
	deltas := collectPR2bSyncDeltas(getEvents)
	var sawSeq1, sawSeq2 bool
	for i, d := range deltas {
		if i > 0 && d.Seq != deltas[i-1].Seq+1 {
			t.Fatalf("non-contiguous directory_seq gap: %d -> %d", deltas[i-1].Seq, d.Seq)
		}
		if d.Seq == seqBefore+1 {
			sawSeq1 = true
		}
		if d.Seq == seqBefore+2 {
			sawSeq2 = true
		}
	}
	if !sawSeq1 || !sawSeq2 {
		t.Fatalf("expected sync.delta seqs %d and %d in %+v", seqBefore+1, seqBefore+2, deltas)
	}

	// Voice kind: Step E MUST merge local payload.transcript onto remote voice message 500!
	code, body = callUserToolJSON(t, svc.Service(), "peer.shared_media", map[string]any{
		"sessionID": sid,
		"kind":      "voice",
	})
	if code != http.StatusOK {
		t.Fatalf("peer.shared_media(voice) status = %d body = %s", code, string(body))
	}
	voiceResp := decodeToolData[tgchannel.SharedMediaResponse](t, body)
	if len(voiceResp.Items) != 1 {
		t.Fatalf("voice items len = %d, want 1", len(voiceResp.Items))
	}
	var voiceEnv contract.MessagePayloadEnvelope
	if err := json.Unmarshal(voiceResp.Items[0].Payload, &voiceEnv); err != nil {
		t.Fatalf("unmarshal voice payload: %v", err)
	}
	if voiceEnv.Transcript != "Persisted local voice transcript" {
		t.Fatalf("Step E transcript = %q, want %q", voiceEnv.Transcript, "Persisted local voice transcript")
	}

	// STRICT INVARIANT: Remote results NEVER written to main timeline and coverage NEVER mutated!
	if _, exists, _ := st.GetMessage(ctx, sid, 150); exists {
		t.Fatal("remote shared_media message 150 must NOT be written into SQLite messages")
	}
	_ = convBefore
	holesAfter, _ := st.ListHoles(ctx, sid, 1)
	if len(holesAfter) != 1 || holesAfter[0].LowerID != 1 || holesAfter[0].UpperID != 9 {
		t.Fatalf("shared_media mutated holes: %+v, want [1,9]", holesAfter)
	}

	// Offline fallback: local pagination + query filter.
	backend.cb.OnStateChanged(mtproto.BackendState{ConnectionState: contract.ConnectionStateReconnecting})
	code, body = callUserToolJSON(t, svc.Service(), "peer.shared_media", map[string]any{
		"sessionID": sid,
		"kind":      "media",
		"limit":     1,
	})
	if code != http.StatusOK {
		t.Fatalf("offline shared_media status = %d body = %s", code, string(body))
	}
	offPage1 := decodeToolData[tgchannel.SharedMediaResponse](t, body)
	if offPage1.Scope != "local_cached" || len(offPage1.Items) != 1 || offPage1.Items[0].ID != "11" || !offPage1.HasMore || offPage1.NextOffsetID != 11 || offPage1.TotalCount != 2 {
		t.Fatalf("unexpected offline page1: %+v", offPage1)
	}
	code, body = callUserToolJSON(t, svc.Service(), "peer.shared_media", map[string]any{
		"sessionID": sid,
		"kind":      "media",
		"offsetID":  offPage1.NextOffsetID,
		"limit":     1,
	})
	offPage2 := decodeToolData[tgchannel.SharedMediaResponse](t, body)
	if len(offPage2.Items) != 1 || offPage2.Items[0].ID != "10" || offPage2.HasMore {
		t.Fatalf("unexpected offline page2: %+v", offPage2)
	}
}

func TestPR3SearchChatEmptyGuardMultiFilterPaginationAndTopicTitle(t *testing.T) {
	ctx := context.Background()
	sid := "-1001234567890"

	var searchCalls atomic.Int32
	var seenRequests []mtproto.MessagesSearchPageRequest
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		searchMessagesPageFn: func(_ context.Context, req mtproto.MessagesSearchPageRequest) (mtproto.MessagesSearchPageResult, error) {
			searchCalls.Add(1)
			seenRequests = append(seenRequests, req)

			// Topic search case: topic:42
			if req.SubsessionID == "topic:42" {
				return mtproto.MessagesSearchPageResult{
					RawItems: []mtproto.RawSearchMessage{
						{RawID: 420, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{
							SessionID: sid, SubsessionID: "topic:42", MsgID: 420, SenderID: "10001", SenderName: "Bob",
							TimestampMS: 9000, MsgType: model.MessageTypeText, Visible: true, Content: "deploy checklist ready",
						}}},
					},
					TotalCount: 1,
					RawMinID:   420,
					RawCount:   1,
					Exact:      true,
				}, nil
			}

			// Multi-page multi-filter case (pinned=true + kind="files" + fromUserID=10001, limit=2):
			// Page 1 (offset 0): raw IDs 100 (photo - drop), 99 (topic:42 file - drop by General isolation) -> 0 hits, rawMin=99
			// Page 2 (offset 99): raw IDs 98 (file match #1!), 97 (text - drop) -> 1 hit, rawMin=97
			// Page 3 (offset 97): raw IDs 96 (text - drop), 95 (text - drop) -> 0 hits, rawMin=95
			// Page 4 (offset 95): raw IDs 94 (text - drop), 93 (text - drop) -> 0 hits, rawMin=93
			// Page 5 (offset 93): raw IDs 92 (text - drop), 91 (text - drop) -> 0 hits, rawMin=91
			// Must stop after 5 pages with matched=[98], nextOffsetID=91 (PRE-FILTER minimum raw scanned ID, NOT 98!), hasMore=true!
			switch req.OffsetID {
			case 0:
				return mtproto.MessagesSearchPageResult{
					RawItems: []mtproto.RawSearchMessage{
						{RawID: 100, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{
							SessionID: sid, MsgID: 100, SenderID: "10001", MsgType: model.MessageTypeImage, Visible: true,
						}}},
						{RawID: 99, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{
							SessionID: sid, SubsessionID: "topic:42", MsgID: 99, SenderID: "10001", MsgType: model.MessageTypeFile, Visible: true,
							MediaJSON: mustMediaJSON(t, []model.Media{{Type: model.MediaTypeFile, URL: "media://f99", MIMEType: "application/pdf"}}),
						}}},
					},
					TotalCount: 20, RawMinID: 99, RawCount: 2,
				}, nil
			case 99:
				return mtproto.MessagesSearchPageResult{
					RawItems: []mtproto.RawSearchMessage{
						{RawID: 98, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{
							SessionID: sid, MsgID: 98, SenderID: "10001", SenderName: "Bob", MsgType: model.MessageTypeFile, Visible: true, Content: "pinned spec",
							MediaJSON: mustMediaJSON(t, []model.Media{{Type: model.MediaTypeFile, URL: "media://f98", Name: "pinned.pdf", MIMEType: "application/pdf"}}),
						}}},
						{RawID: 97, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{
							SessionID: sid, MsgID: 97, SenderID: "10001", MsgType: model.MessageTypeText, Visible: true, Content: "plain pinned",
						}}},
					},
					TotalCount: 20, RawMinID: 97, RawCount: 2,
				}, nil
			case 97:
				return mtproto.MessagesSearchPageResult{
					RawItems: []mtproto.RawSearchMessage{
						{RawID: 96, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{SessionID: sid, MsgID: 96, SenderID: "10001", MsgType: model.MessageTypeText, Visible: true}}},
						{RawID: 95, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{SessionID: sid, MsgID: 95, SenderID: "10001", MsgType: model.MessageTypeText, Visible: true}}},
					},
					TotalCount: 20, RawMinID: 95, RawCount: 2,
				}, nil
			case 95:
				return mtproto.MessagesSearchPageResult{
					RawItems: []mtproto.RawSearchMessage{
						{RawID: 94, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{SessionID: sid, MsgID: 94, SenderID: "10001", MsgType: model.MessageTypeText, Visible: true}}},
						{RawID: 93, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{SessionID: sid, MsgID: 93, SenderID: "10001", MsgType: model.MessageTypeText, Visible: true}}},
					},
					TotalCount: 20, RawMinID: 93, RawCount: 2,
				}, nil
			case 93:
				return mtproto.MessagesSearchPageResult{
					RawItems: []mtproto.RawSearchMessage{
						{RawID: 92, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{SessionID: sid, MsgID: 92, SenderID: "10001", MsgType: model.MessageTypeText, Visible: true}}},
						{RawID: 91, Mapped: &mapper.MappedMessage{Message: store.MessageRecord{SessionID: sid, MsgID: 91, SenderID: "10001", MsgType: model.MessageTypeText, Visible: true}}},
					},
					TotalCount: 20, RawMinID: 91, RawCount: 2,
				}, nil
			default:
				return mtproto.MessagesSearchPageResult{Exact: true}, nil
			}
		},
	}

	st, svc, _ := setupPR2bHarness(t, backend, nil)
	seedPR3LocalMessages(t, ctx, st, sid)

	// 1. M9 All-empty guard: returns source="empty" with ZERO upstream RPCs.
	code, body := callUserToolJSON(t, svc.Service(), "search.chat", map[string]any{
		"sessionID": sid,
		"query":     "   ",
		"kind":      "all",
	})
	if code != http.StatusOK {
		t.Fatalf("empty search.chat status = %d body = %s", code, string(body))
	}
	emptyResp := decodeToolData[tgchannel.SearchChatResponse](t, body)
	if emptyResp.Source != "empty" || len(emptyResp.Items) != 0 || emptyResp.HasMore {
		t.Fatalf("unexpected empty response: %+v", emptyResp)
	}
	if searchCalls.Load() != 0 {
		t.Fatalf("empty search.chat must invoke 0 RPCs, got %d", searchCalls.Load())
	}

	// 2. §4.1 non-min access hash enforcement on fromUserID (user 10001 currently has min_only=1!).
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 12345, MinOnly: true})
	code, body = callUserToolJSON(t, svc.Service(), "search.chat", map[string]any{
		"sessionID":  sid,
		"fromUserID": "10001",
	})
	if code != http.StatusConflict {
		t.Fatalf("min_only fromUserID status = %d, want 409; body=%s", code, string(body))
	}
	if !strings.Contains(string(body), "telegram.peer_hash_unavailable") {
		t.Fatalf("expected telegram.peer_hash_unavailable in %s", string(body))
	}
	if searchCalls.Load() != 0 {
		t.Fatalf("unresolved fromUserID must invoke 0 RPCs, got %d", searchCalls.Load())
	}

	// Upgrade user 10001 to non-min access hash.
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 12345, MinOnly: false})

	// 3. Multi-filter combination (pinned + kind="files" + fromUserID="10001") across 5 pages:
	//    primary filter MUST be "pinned", nextOffsetID MUST be 91 (pre-filter min raw ID, NOT 98!).
	code, body = callUserToolJSON(t, svc.Service(), "search.chat", map[string]any{
		"sessionID":  sid,
		"fromUserID": "10001",
		"kind":       "files",
		"pinned":     true,
		"limit":      2,
	})
	if code != http.StatusOK {
		t.Fatalf("multi-filter search.chat status = %d body = %s", code, string(body))
	}
	multiResp := decodeToolData[tgchannel.SearchChatResponse](t, body)
	if searchCalls.Load() != 5 {
		t.Fatalf("expected 5 page RPCs, got %d", searchCalls.Load())
	}
	if seenRequests[0].FilterKind != "pinned" || seenRequests[0].FromUserID != 10001 {
		t.Fatalf("primary filter = %q fromUserID = %d, want pinned / 10001", seenRequests[0].FilterKind, seenRequests[0].FromUserID)
	}
	if multiResp.Source != "upstream" || len(multiResp.Items) != 1 || multiResp.Items[0].Message.ID != "98" {
		t.Fatalf("unexpected multiResp items: %+v", multiResp)
	}
	if multiResp.NextOffsetID != 91 || !multiResp.HasMore {
		t.Fatalf("NextOffsetID = %d HasMore = %v, want 91 / true (pre-filter raw min ID!)", multiResp.NextOffsetID, multiResp.HasMore)
	}

	// 4. topicTitle enrichment from topics table even when >100 higher-ranked topics exist (M4 regression).
	for i := 0; i < 105; i++ {
		tid := int64(1000 + i)
		if err := st.UpsertTopic(ctx, store.TopicRecord{
			SessionID:       sid,
			SubsessionID:    fmt.Sprintf("topic:%d", tid),
			AnchorMsgID:     tid,
			Title:           fmt.Sprintf("Busy Topic %d", i),
			Pinned:          true,
			LastReplyTimeMS: 100000 + int64(i),
		}); err != nil {
			t.Fatalf("UpsertTopic(%d): %v", tid, err)
		}
	}
	code, body = callUserToolJSON(t, svc.Service(), "search.chat", map[string]any{
		"sessionID":    sid,
		"subsessionID": "topic:42",
		"query":        "deploy",
	})
	if code != http.StatusOK {
		t.Fatalf("topic search.chat status = %d body = %s", code, string(body))
	}
	topicResp := decodeToolData[tgchannel.SearchChatResponse](t, body)
	if len(topicResp.Items) != 1 || topicResp.Items[0].Message.SubsessionID != "topic:42" || topicResp.Items[0].TopicTitle != "Release Engineering" {
		t.Fatalf("expected topicTitle='Release Engineering' beyond 100-topic cap, got %+v", topicResp.Items)
	}

	// 5. Offline local combined predicate search (pinned + files + mentions + fromUserID).
	backend.cb.OnStateChanged(mtproto.BackendState{ConnectionState: contract.ConnectionStateReconnecting})
	code, body = callUserToolJSON(t, svc.Service(), "search.chat", map[string]any{
		"sessionID":  sid,
		"fromUserID": "10001",
		"kind":       "files",
		"pinned":     true,
		"mentions":   true,
	})
	if code != http.StatusOK {
		t.Fatalf("offline search.chat status = %d body = %s", code, string(body))
	}
	localResp := decodeToolData[tgchannel.SearchChatResponse](t, body)
	if localResp.Source != "local" || len(localResp.Items) != 1 || localResp.Items[0].Message.ID != "12" {
		t.Fatalf("unexpected offline search.chat: %+v", localResp)
	}

	// Offline topic search also attaches topicTitle.
	code, body = callUserToolJSON(t, svc.Service(), "search.chat", map[string]any{
		"sessionID":    sid,
		"subsessionID": "topic:42",
		"query":        "deploy",
	})
	localTopicResp := decodeToolData[tgchannel.SearchChatResponse](t, body)
	if localTopicResp.Source != "local" || len(localTopicResp.Items) != 1 || localTopicResp.Items[0].TopicTitle != "Release Engineering" {
		t.Fatalf("unexpected offline topic search: %+v", localTopicResp)
	}

	// 6. Bot service local search + empty guard (also with >100 higher-ranked topics for M4).
	botStore, _ := store.Open(ctx, ":memory:")
	defer func() { _ = botStore.Close() }()
	seedPR3LocalMessages(t, ctx, botStore, sid)
	for i := 0; i < 105; i++ {
		tid := int64(1000 + i)
		if err := botStore.UpsertTopic(ctx, store.TopicRecord{
			SessionID:       sid,
			SubsessionID:    fmt.Sprintf("topic:%d", tid),
			AnchorMsgID:     tid,
			Title:           fmt.Sprintf("Bot Busy Topic %d", i),
			Pinned:          true,
			LastReplyTimeMS: 100000 + int64(i),
		}); err != nil {
			t.Fatalf("bot UpsertTopic(%d): %v", tid, err)
		}
	}
	botMedia, _ := media.NewManager(media.Options{ServiceCtx: ctx, Store: botStore, MediaDir: filepath.Join(t.TempDir(), "bmedia2")})
	botClient2, err := botapi.NewClient("10003:TESTTOKEN", botapi.WithBaseURL("http://127.0.0.1:1"))
	if err != nil {
		t.Fatalf("botapi.NewClient: %v", err)
	}
	defer botClient2.Close()
	botSvc, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
		AccountID:  "bot:10003",
		BoundTGID:  10003,
		MorningURL: "http://127.0.0.1:1",
		StateDir:   filepath.Join(t.TempDir(), "bstate2"),
		Store:      botStore,
		Media:      botMedia,
		BotClient:  botClient2,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	code, body = callUserToolJSON(t, botSvc.Service(), "search.chat", map[string]any{"sessionID": sid})
	botEmpty := decodeToolData[tgchannel.SearchChatResponse](t, body)
	if code != http.StatusOK || botEmpty.Source != "empty" {
		t.Fatalf("bot empty search = %d %+v", code, botEmpty)
	}
	code, body = callUserToolJSON(t, botSvc.Service(), "search.chat", map[string]any{
		"sessionID":    sid,
		"subsessionID": "topic:42",
		"kind":         "files",
	})
	botLocal := decodeToolData[tgchannel.SearchChatResponse](t, body)
	if code != http.StatusOK || botLocal.Source != "local" || len(botLocal.Items) != 1 || botLocal.Items[0].TopicTitle != "Release Engineering" {
		t.Fatalf("bot local search = %d %+v", code, botLocal)
	}
}

func TestPR3PeerSearchPublicValidationJoinedCheckAndZeroDirSeq(t *testing.T) {
	ctx := context.Background()
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		searchPublicPeersFn: func(_ context.Context, query string, limit int) (mtproto.PublicPeersResult, error) {
			return mtproto.PublicPeersResult{
				Items: []contract.PublicPeerItem{
					{PeerID: "-1001111", PeerKind: contract.ChatTypeChannel, Title: "Joined Channel", Username: "joined_ch", MemberCount: 100},
					{PeerID: "-1002222", PeerKind: contract.ChatTypeChannel, Title: "Preview Channel", Username: "preview_ch", MemberCount: 200},
					{PeerID: "-1003333", PeerKind: contract.ChatTypeSupergroup, Title: "Left Group", Username: "left_grp", MemberCount: 50},
					{PeerID: "-1004444", PeerKind: contract.ChatTypeChannel, Title: "Brand New Public", Username: "new_pub", MemberCount: 999},
				},
			}, nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, nil)

	// Seed conversations with joined / preview / left states (and leave -1004444 absent).
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: "-1001111", ChatType: contract.ChatTypeChannel, TGID: 1111, Title: "Joined Channel", Membership: contract.MembershipJoined,
	})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: "-1002222", ChatType: contract.ChatTypeChannel, TGID: 2222, Title: "Preview Channel", Membership: contract.MembershipPreview,
	})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: "-1003333", ChatType: contract.ChatTypeSupergroup, TGID: 3333, Title: "Left Group", Membership: contract.MembershipLeft,
	})

	// 1. Reject len(trimmed query) < 2 and limit > 20.
	for _, q := range []string{"", " ", "a", " a "} {
		if code, _ := callUserToolJSON(t, svc.Service(), "peer.search_public", map[string]any{"query": q}); code != http.StatusBadRequest {
			t.Fatalf("query %q status = %d, want 400", q, code)
		}
	}
	if code, _ := callUserToolJSON(t, svc.Service(), "peer.search_public", map[string]any{"query": "ab", "limit": 21}); code != http.StatusBadRequest {
		t.Fatalf("limit=21 status = %d, want 400", code)
	}

	seqBefore, _ := st.DirectorySeq(ctx)
	deltasBefore := len(collectPR2bSyncDeltas(getEvents))

	// 2. Valid public search cross-checks SQLite membership='joined' and does NOT bump directory_seq or insert non-joined peers.
	code, body := callUserToolJSON(t, svc.Service(), "peer.search_public", map[string]any{
		"query": "ch",
		"limit": 10,
	})
	if code != http.StatusOK {
		t.Fatalf("peer.search_public status = %d body = %s", code, string(body))
	}
	resp := decodeToolData[tgchannel.SearchPublicPeersResponse](t, body)
	if len(resp.Items) != 4 {
		t.Fatalf("items len = %d, want 4", len(resp.Items))
	}
	if !resp.Items[0].AlreadyJoined || resp.Items[1].AlreadyJoined || resp.Items[2].AlreadyJoined || resp.Items[3].AlreadyJoined {
		t.Fatalf("alreadyJoined flags = [%v,%v,%v,%v], want [true,false,false,false]",
			resp.Items[0].AlreadyJoined, resp.Items[1].AlreadyJoined, resp.Items[2].AlreadyJoined, resp.Items[3].AlreadyJoined)
	}
	if _, exists, _ := st.GetConversation(ctx, "-1004444"); exists {
		t.Fatal("non-joined channel -1004444 must NOT be inserted into conversations")
	}
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore {
		t.Fatalf("directory_seq bumped from %d to %d", seqBefore, seqAfter)
	}
	if len(collectPR2bSyncDeltas(getEvents)) != deltasBefore {
		t.Fatal("peer.search_public must NOT emit sync.delta")
	}
}

func TestPR3AudioTranscribeSyncAsyncScatteredAnchorErrorsAndEditRetention(t *testing.T) {
	ctx := context.Background()
	sid := "10001"

	var (
		transcribeErr error
		transcribeRes contract.TranscribeResult
		fetchByIDsFn  func(ctx context.Context, peer tgid.Peer, msgIDs []int64) (mtproto.FetchMessagesResult, error)
	)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		transcribeAudioFn: func(_ context.Context, _ tgid.Peer, _ int64) (contract.TranscribeResult, error) {
			if transcribeErr != nil {
				return contract.TranscribeResult{}, transcribeErr
			}
			return transcribeRes, nil
		},
		fetchMessagesByIDsFn: func(ctx context.Context, peer tgid.Peer, msgIDs []int64) (mtproto.FetchMessagesResult, error) {
			if fetchByIDsFn != nil {
				return fetchByIDsFn(ctx, peer, msgIDs)
			}
			return mtproto.FetchMessagesResult{}, nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, nil)
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  sid,
		ChatType:   contract.ChatTypePrivate,
		TGID:       10001,
		Title:      "Bob",
		Membership: contract.MembershipJoined,
	})
	markThreadCovered(t, st, sid, 0, 100, 105, false)
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: sid, MsgID: 101, SenderID: "10001", SenderName: "Bob",
		TimestampMS: 1000, MsgType: model.MessageTypeVoice, Visible: true,
		PayloadJSON: mustPayloadJSON(t, contract.MessagePayloadEnvelope{Telegram: &contract.MessagePayload{}}),
	})
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: sid, MsgID: 102, SenderID: "10001", SenderName: "Bob",
		TimestampMS: 1100, MsgType: model.MessageTypeVoice, Visible: true,
		PayloadJSON: mustPayloadJSON(t, contract.MessagePayloadEnvelope{Telegram: &contract.MessagePayload{}}),
	})
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: sid, MsgID: 103, SenderID: "10001", SenderName: "Bob",
		TimestampMS: 1200, MsgType: model.MessageTypeVoice, Visible: false, IsDeleted: true,
		PayloadJSON: mustPayloadJSON(t, contract.MessagePayloadEnvelope{Telegram: &contract.MessagePayload{}}),
	})

	countMsgUpdated := func(msgID string) int {
		n := 0
		for _, ev := range getEvents() {
			if ev.Type != "message.updated" {
				continue
			}
			var m model.Message
			if json.Unmarshal(ev.Data, &m) == nil && m.SessionID == sid && m.ID == msgID {
				n++
			}
		}
		return n
	}

	// 1. Synchronous "done" on existing local row (101) with trialRemaining=0.
	remZero := 0
	transcribeRes = contract.TranscribeResult{
		Status:         "done",
		Text:           "Sync voice transcript",
		TrialRemaining: &remZero,
		TrialResetAt:   "2027-01-01T00:00:00Z",
	}
	code, body := callUserToolJSON(t, svc.Service(), "audio.transcribe", map[string]any{
		"sessionID": sid,
		"messageID": "101",
	})
	if code != http.StatusOK {
		t.Fatalf("audio.transcribe(101) status = %d body = %s", code, string(body))
	}
	if !strings.Contains(string(body), `"trialRemaining":0`) {
		t.Fatalf("expected explicit trialRemaining:0 in JSON, got %s", string(body))
	}
	rec101, ok, _ := st.GetMessage(ctx, sid, 101)
	if !ok || !rec101.Visible {
		t.Fatalf("rec101 ok=%v visible=%v", ok, rec101.Visible)
	}
	var env101 contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(rec101.PayloadJSON), &env101)
	if env101.Transcript != "Sync voice transcript" {
		t.Fatalf("rec101 transcript = %q", env101.Transcript)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool { return countMsgUpdated("101") == 1 }, "message.updated for 101")

	// Subsequent edit (UpsertMessage without transcript) MUST preserve completed transcript (§2.4)!
	_, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: sid, MsgID: 101, SenderID: "10001", SenderName: "Bob",
		TimestampMS: 1000, EditDateMS: 2000, MsgType: model.MessageTypeVoice, Visible: true, Content: "edited caption",
		PayloadJSON: mustPayloadJSON(t, contract.MessagePayloadEnvelope{Telegram: &contract.MessagePayload{EditedAt: "2026-12-27T12:05:00Z"}}),
	})
	if err != nil {
		t.Fatalf("UpsertMessage edit: %v", err)
	}
	rec101AfterEdit, _, _ := st.GetMessage(ctx, sid, 101)
	var env101Edit contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(rec101AfterEdit.PayloadJSON), &env101Edit)
	if env101Edit.Transcript != "Sync voice transcript" {
		t.Fatalf("edit wiped transcript: got %q", env101Edit.Transcript)
	}

	// 2. Async pending -> UpdateTranscribedAudio(Pending=true) ignored -> Pending=false persisted -> stale Pending=true does NOT clobber!
	transcribeRes = contract.TranscribeResult{Status: "pending", Text: "part..."}
	code, _ = callUserToolJSON(t, svc.Service(), "audio.transcribe", map[string]any{
		"sessionID": sid,
		"messageID": "102",
	})
	if code != http.StatusOK {
		t.Fatalf("audio.transcribe(102) status = %d", code)
	}
	// Pending update must be ignored.
	if err := backend.cb.OnTranscribedAudio(ctx, mtproto.TranscribeAudioUpdate{
		SessionID: sid, MsgID: 102, TranscriptionID: 1, Text: "partial only", Pending: true,
	}); err != nil {
		t.Fatalf("OnTranscribedAudio(pending): %v", err)
	}
	rec102, _, _ := st.GetMessage(ctx, sid, 102)
	var env102 contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(rec102.PayloadJSON), &env102)
	if env102.Transcript != "" || countMsgUpdated("102") != 0 {
		t.Fatalf("pending update must not persist or emit: transcript=%q events=%d", env102.Transcript, countMsgUpdated("102"))
	}
	// Final update persists and emits message.updated.
	if err := backend.cb.OnTranscribedAudio(ctx, mtproto.TranscribeAudioUpdate{
		SessionID: sid, MsgID: 102, TranscriptionID: 1, Text: "Final async transcript", Pending: false,
	}); err != nil {
		t.Fatalf("OnTranscribedAudio(done): %v", err)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool { return countMsgUpdated("102") == 1 }, "message.updated for 102")
	// Late Pending=true update must NOT overwrite completed transcript.
	_ = backend.cb.OnTranscribedAudio(ctx, mtproto.TranscribeAudioUpdate{
		SessionID: sid, MsgID: 102, TranscriptionID: 1, Text: "stale partial", Pending: true,
	})
	rec102, _, _ = st.GetMessage(ctx, sid, 102)
	_ = json.Unmarshal([]byte(rec102.PayloadJSON), &env102)
	if env102.Transcript != "Final async transcript" {
		t.Fatalf("stale pending clobbered transcript: got %q", env102.Transcript)
	}

	// 3. Out-of-coverage scattered anchor (msg 50, NOT in SQLite):
	//    fetches full original message via FetchMessagesByIDs, inserts visible=0 via InsertMessageIgnore,
	//    emits message.updated, ZERO coverage mutation!
	fetchByIDsFn = func(_ context.Context, _ tgid.Peer, ids []int64) (mtproto.FetchMessagesResult, error) {
		return mtproto.FetchMessagesResult{
			Messages: map[int64]*mapper.MappedMessage{
				50: {Message: store.MessageRecord{
					SessionID: sid, MsgID: 50, SenderID: "10001", SenderName: "Bob",
					TimestampMS: 500, MsgType: model.MessageTypeVoice, Visible: true, Content: "original caption",
					PayloadJSON: mustPayloadJSON(t, contract.MessagePayloadEnvelope{Telegram: &contract.MessagePayload{}}),
				}},
			},
		}, nil
	}
	transcribeRes = contract.TranscribeResult{Status: "done", Text: "Scattered anchor transcript"}
	code, _ = callUserToolJSON(t, svc.Service(), "audio.transcribe", map[string]any{
		"sessionID": sid,
		"messageID": "50",
	})
	if code != http.StatusOK {
		t.Fatalf("audio.transcribe(50) status = %d", code)
	}
	rec50, ok50, _ := st.GetMessage(ctx, sid, 50)
	if !ok50 || rec50.Visible || rec50.Content != "original caption" {
		t.Fatalf("rec50 = (ok=%v visible=%v content=%q), want (true, false, 'original caption')", ok50, rec50.Visible, rec50.Content)
	}
	var env50 contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(rec50.PayloadJSON), &env50)
	if env50.Transcript != "Scattered anchor transcript" {
		t.Fatalf("rec50 transcript = %q", env50.Transcript)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool { return countMsgUpdated("50") == 1 }, "message.updated for scattered anchor 50")
	holesAfter50, _ := st.ListHoles(ctx, sid, 0)
	if len(holesAfter50) != 1 || holesAfter50[0].LowerID != 1 || holesAfter50[0].UpperID != 99 {
		t.Fatalf("scattered anchor mutated holes: %+v, want [1,99]", holesAfter50)
	}

	// 4. Out-of-coverage scattered anchor (msg 49) when FetchMessagesByIDs FAILS:
	//    returns tool result cleanly, writes NO partial row, emits NO message.updated!
	fetchByIDsFn = func(_ context.Context, _ tgid.Peer, _ []int64) (mtproto.FetchMessagesResult, error) {
		return mtproto.FetchMessagesResult{}, errors.New("rpc unavailable")
	}
	transcribeRes = contract.TranscribeResult{Status: "done", Text: "Orphan transcript"}
	code, body = callUserToolJSON(t, svc.Service(), "audio.transcribe", map[string]any{
		"sessionID": sid,
		"messageID": "49",
	})
	if code != http.StatusOK || !strings.Contains(string(body), "Orphan transcript") {
		t.Fatalf("audio.transcribe(49) status=%d body=%s", code, string(body))
	}
	if _, exists49, _ := st.GetMessage(ctx, sid, 49); exists49 {
		t.Fatal("failed FetchMessagesByIDs MUST NOT write any partial row for msg 49")
	}
	if countMsgUpdated("49") != 0 {
		t.Fatal("failed FetchMessagesByIDs MUST NOT emit message.updated for msg 49")
	}

	// 5. Deleted local row (103): must NOT be resurrected and must NOT emit message.updated.
	transcribeRes = contract.TranscribeResult{Status: "done", Text: "Should not resurrect"}
	code, _ = callUserToolJSON(t, svc.Service(), "audio.transcribe", map[string]any{
		"sessionID": sid,
		"messageID": "103",
	})
	if code != http.StatusOK {
		t.Fatalf("audio.transcribe(103) status=%d", code)
	}
	rec103, _, _ := st.GetMessage(ctx, sid, 103)
	if !rec103.IsDeleted || countMsgUpdated("103") != 0 {
		t.Fatalf("deleted message 103 must not be resurrected or emit: deleted=%v events=%d", rec103.IsDeleted, countMsgUpdated("103"))
	}

	// 6. Error mapping: PREMIUM_ACCOUNT_REQUIRED -> 403 common.permission_denied / telegram.premium_required.
	transcribeErr = &tgerr.Error{Code: 403, Message: "PREMIUM_ACCOUNT_REQUIRED", Type: "PREMIUM_ACCOUNT_REQUIRED"}
	code, body = callUserToolJSON(t, svc.Service(), "audio.transcribe", map[string]any{
		"sessionID": sid,
		"messageID": "101",
	})
	if code != http.StatusForbidden || !strings.Contains(string(body), "telegram.premium_required") {
		t.Fatalf("PREMIUM_ACCOUNT_REQUIRED -> status=%d body=%s, want 403 + telegram.premium_required", code, string(body))
	}

	// 7. Error mapping: trial/quota exceeded -> 429 common.resource_exhausted / telegram.transcribe_quota_exceeded.
	transcribeErr = &tgerr.Error{Code: 400, Message: "TRANSCRIBE_AUDIO_TRIAL_EXCEEDED", Type: "TRANSCRIBE_AUDIO_TRIAL_EXCEEDED"}
	code, body = callUserToolJSON(t, svc.Service(), "audio.transcribe", map[string]any{
		"sessionID": sid,
		"messageID": "101",
	})
	if code != http.StatusTooManyRequests || !strings.Contains(string(body), "telegram.transcribe_quota_exceeded") {
		t.Fatalf("TRIAL_EXCEEDED -> status=%d body=%s, want 429 + telegram.transcribe_quota_exceeded", code, string(body))
	}

	// 8. Error mapping: FLOOD_WAIT -> 503 common.unavailable + retryAfterSeconds.
	transcribeErr = &tgerr.Error{Code: 420, Message: "FLOOD_WAIT_30", Type: "FLOOD_WAIT", Argument: 30}
	code, body = callUserToolJSON(t, svc.Service(), "audio.transcribe", map[string]any{
		"sessionID": sid,
		"messageID": "101",
	})
	if code != http.StatusServiceUnavailable || !strings.Contains(string(body), `"retryAfterSeconds":30`) {
		t.Fatalf("FLOOD_WAIT -> status=%d body=%s, want 503 + retryAfterSeconds:30", code, string(body))
	}
}

type pr3MockInvoker struct {
	fn func(ctx context.Context, input bin.Encoder, output bin.Decoder) error
}

func (m pr3MockInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return m.fn(ctx, input, output)
}

func TestPR3EndToEndEngineDispatcherTranscribedAudio(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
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

	eng := mtproto.NewEngineWithInvoker(pr3MockInvoker{fn: func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		return errors.New("unexpected rpc")
	}}, st, &mtproto.UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	morningSrv, getEvents := startCaptureMorningServer(t)
	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:42",
		BoundTGID:  42,
		MorningURL: morningSrv.URL,
		MorningKey: "test-key",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		Store:      st,
		Media:      mgr,
		Backend:    eng,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	t.Cleanup(svc.StopBackground)
	connectTestUserServiceToMorning(t, svc)

	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", Membership: contract.MembershipJoined,
	})
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: "10001", MsgID: 88, SenderID: "10001", SenderName: "Bob",
		TimestampMS: 1000, MsgType: model.MessageTypeVoice, Visible: true,
		PayloadJSON: mustPayloadJSON(t, contract.MessagePayloadEnvelope{Telegram: &contract.MessagePayload{}}),
	})

	disp := tg.NewUpdateDispatcher()
	eng.RegisterDispatcher(disp)

	if err := disp.Handle(ctx, &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateTranscribedAudio{
				Pending:         false,
				Peer:            &tg.PeerUser{UserID: 10001},
				MsgID:           88,
				TranscriptionID: 7777,
				Text:            "End-to-end dispatcher transcript",
			},
		},
	}); err != nil {
		t.Fatalf("disp.Handle: %v", err)
	}

	rec, ok, _ := st.GetMessage(ctx, "10001", 88)
	if !ok {
		t.Fatal("expected msg 88 in store")
	}
	var env contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(rec.PayloadJSON), &env)
	if env.Transcript != "End-to-end dispatcher transcript" {
		t.Fatalf("transcript = %q, want End-to-end dispatcher transcript", env.Transcript)
	}

	waitPR2bCondition(t, 2*time.Second, func() bool {
		for _, ev := range getEvents() {
			if ev.Type != "message.updated" {
				continue
			}
			var m model.Message
			if json.Unmarshal(ev.Data, &m) == nil && m.SessionID == "10001" && m.ID == "88" {
				var p contract.MessagePayloadEnvelope
				if json.Unmarshal(m.Payload, &p) == nil && p.Transcript == "End-to-end dispatcher transcript" {
					return true
				}
			}
		}
		return false
	}, "end-to-end message.updated with transcript")
}
