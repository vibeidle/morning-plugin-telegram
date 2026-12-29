package channel_test

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func TestV21ReactionsRoundTripPreservesMediaPreviewsAndVoiceCafRef(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	sessID := "300101"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })
	_ = svc

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID: sessID, ChatType: contract.ChatTypePrivate, TGID: 300101, Title: "Peer",
		LastMsgID: 10, CanPost: true,
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	markThreadCovered(t, st, sessID, 0, 10, 10, false)

	origPayload, _ := json.Marshal(contract.MessagePayloadEnvelope{
		Telegram: &contract.MessagePayload{
			MediaPreviews: []contract.MediaPreview{
				{Thumb: "media://file_01k00000000000000000000010.jpg", Stripped: "AQoKAA=="},
			},
			VoiceCafRef: "media://file_01k00000000000000000000011.caf",
		},
	})
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   sessID,
		MsgID:       10,
		SenderID:    sessID,
		SenderName:  "Peer",
		TimestampMS: now.UnixMilli(),
		MsgType:     model.MessageTypeVoice,
		Visible:     true,
		MediaJSON:   `[{"url":"media://file_01k00000000000000000000009.ogg","type":"voice","mimeType":"audio/ogg","size":4096}]`,
		PayloadJSON: string(origPayload),
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	// Trigger live reactions update via backend callback.
	if err := backend.cb.OnReactionsUpdated(ctx, sessID, 10, []contract.MessageReaction{
		{Emoji: "👍", Count: 2, Chosen: true},
	}, false); err != nil {
		t.Fatalf("OnReactionsUpdated: %v", err)
	}

	// 1. Verify SQLite row retained both MediaPreviews and VoiceCafRef alongside updated Reactions.
	rec, ok, err := st.GetMessage(ctx, sessID, 10)
	if err != nil || !ok {
		t.Fatalf("GetMessage = (%v, %v)", ok, err)
	}
	var env contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(rec.PayloadJSON), &env); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if env.Telegram == nil || len(env.Telegram.Reactions) != 1 || env.Telegram.Reactions[0].Emoji != "👍" {
		t.Fatalf("reactions not updated: %+v", env.Telegram)
	}
	if len(env.Telegram.MediaPreviews) != 1 || env.Telegram.MediaPreviews[0].Thumb != "media://file_01k00000000000000000000010.jpg" ||
		env.Telegram.MediaPreviews[0].Stripped != "AQoKAA==" {
		t.Fatalf("MediaPreviews lost on OnReactionsUpdated: %+v", env.Telegram.MediaPreviews)
	}
	if env.Telegram.VoiceCafRef != "media://file_01k00000000000000000000011.caf" {
		t.Fatalf("VoiceCafRef lost on OnReactionsUpdated: %q", env.Telegram.VoiceCafRef)
	}

	// 2. Verify emitted message.updated event also preserves both fields.
	svc.FlushEvents(ctx)
	var foundEvent bool
	for _, ev := range getEvents() {
		if ev.Type != "message.updated" {
			continue
		}
		var m model.Message
		if err := json.Unmarshal(ev.Data, &m); err == nil && m.ID == "10" {
			var evEnv contract.MessagePayloadEnvelope
			_ = json.Unmarshal(m.Payload, &evEnv)
			if evEnv.Telegram != nil && len(evEnv.Telegram.MediaPreviews) == 1 && evEnv.Telegram.VoiceCafRef != "" {
				foundEvent = true
			}
		}
	}
	if !foundEvent {
		t.Fatalf("expected emitted message.updated to preserve MediaPreviews & VoiceCafRef")
	}
}

func TestV21HistoricalVideoThumbBackfillSafetyCoalescingAndNegCache(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 15, 30, 0, 0, time.UTC)
	sessID := "-1008811223"

	var fetchCalls atomic.Int32
	fetchEntered := make(chan struct{})
	fetchRelease := make(chan struct{})
	var enteredOnce sync.Once

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchMessagesByIDsFn: func(_ context.Context, peer tgid.Peer, msgIDs []int64) (mtproto.FetchMessagesResult, error) {
			fetchCalls.Add(1)
			enteredOnce.Do(func() { close(fetchEntered) })
			<-fetchRelease
			return mtproto.FetchMessagesResult{
				Messages: map[int64]*mapper.MappedMessage{
					// Video 101 gains a cover thumbnail.
					101: {Message: store.MessageRecord{
						SessionID: sessID, MsgID: 101,
						MediaJSON: `[{"url":"media://file_vid101.mp4","type":"video","mimeType":"video/mp4","size":200000,"thumbnail":"media://file_cov101.jpg"}]`,
					}},
					// Video 102 gains a cover thumbnail.
					102: {Message: store.MessageRecord{
						SessionID: sessID, MsgID: 102,
						MediaJSON: `[{"url":"media://file_vid102.mp4","type":"video","mimeType":"video/mp4","size":300000,"thumbnail":"media://file_cov102.jpg"}]`,
					}},
					// Video 103 genuinely has no cover on Telegram.
					103: {Message: store.MessageRecord{
						SessionID: sessID, MsgID: 103,
						MediaJSON: `[{"url":"media://file_vid103.mp4","type":"video","mimeType":"video/mp4","size":400000}]`,
					}},
					// Video 104 will be edited concurrently before fetchRelease unblocks!
					104: {Message: store.MessageRecord{
						SessionID: sessID, MsgID: 104,
						MediaJSON: `[{"url":"media://file_vid104.mp4","type":"video","mimeType":"video/mp4","size":500000,"thumbnail":"media://file_cov104.jpg"}]`,
					}},
					// Video 105 will be deleted concurrently before fetchRelease unblocks!
					105: {Message: store.MessageRecord{
						SessionID: sessID, MsgID: 105,
						MediaJSON: `[{"url":"media://file_vid105.mp4","type":"video","mimeType":"video/mp4","size":600000,"thumbnail":"media://file_cov105.jpg"}]`,
					}},
				},
			}, nil
		},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID: sessID, ChatType: contract.ChatTypeSupergroup, TGID: 8811223, Title: "Media Group",
		LastMsgID: 105, CanPost: true,
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	markThreadCovered(t, st, sessID, 0, 101, 105, true)
	for id := int64(101); id <= 105; id++ {
		mediaJSON := `[{"url":"media://file_vid` + string(rune('0'+id/100)) + string(rune('0'+(id/10)%10)) + string(rune('0'+id%10)) + `.mp4","type":"video","mimeType":"video/mp4","size":200000}]`
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: sessID, MsgID: id, IsChannelBox: true, SenderID: "9001", SenderName: "Bob",
			TimestampMS: now.UnixMilli() + id*1000, MsgType: model.MessageTypeVideo, Visible: true,
			MediaJSON: mediaJSON,
		}); err != nil {
			t.Fatalf("seed video %d: %v", id, err)
		}
	}

	// 1. First message.list returns immediately while FetchMessagesByIDs is blocked in background.
	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sessID,
		"before":    "END",
		"limit":     20,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list = (%d, %s)", code, body)
	}

	<-fetchEntered

	// Concurrently edit msg 104 (bump edit_date_ms) and soft-delete msg 105 before backfill writes!
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: sessID, MsgID: 104, IsChannelBox: true, SenderID: "9001", SenderName: "Bob",
		TimestampMS: now.UnixMilli() + 104*1000, EditDateMS: now.UnixMilli() + 999_000,
		MsgType: model.MessageTypeVideo, Visible: true, Content: "edited caption",
		MediaJSON: `[{"url":"media://file_vid104.mp4","type":"video","mimeType":"video/mp4","size":200000}]`,
	}); err != nil {
		t.Fatalf("edit msg 104: %v", err)
	}
	if _, err := st.DeleteChannelMessages(ctx, sessID, []int64{105}); err != nil {
		t.Fatalf("delete msg 105: %v", err)
	}

	// Unblock background backfill and wait for it to finish.
	close(fetchRelease)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r102, _, _ := st.GetMessage(ctx, sessID, 102)
		if r102.MediaJSON != "" && r102.MediaJSON != `[{"url":"media://file_vid102.mp4","type":"video","mimeType":"video/mp4","size":200000}]` {
			// Wait until BOTH updated videos (101 and 102) emit their own hydrated message.updated events.
			seenIDs := make(map[string]bool)
			for _, ev := range getEvents() {
				if ev.Type != "message.updated" {
					continue
				}
				var m model.Message
				if json.Unmarshal(ev.Data, &m) == nil {
					seenIDs[m.ID] = true
				}
			}
			if seenIDs["101"] && seenIDs["102"] {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Verify 101 & 102 gained thumbnails.
	for _, tc := range []struct {
		id    int64
		thumb string
	}{
		{101, "media://file_cov101.jpg"},
		{102, "media://file_cov102.jpg"},
	} {
		rec, _, _ := st.GetMessage(ctx, sessID, tc.id)
		var items []model.Media
		_ = json.Unmarshal([]byte(rec.MediaJSON), &items)
		if len(items) != 1 || items[0].Thumbnail != tc.thumb {
			t.Fatalf("msg %d media = %+v, want thumbnail %q", tc.id, items, tc.thumb)
		}
	}

	// Verify 103 remained without thumbnail, 104 (edited) was NOT clobbered, 105 (deleted) was NOT resurrected!
	rec103, _, _ := st.GetMessage(ctx, sessID, 103)
	var items103 []model.Media
	_ = json.Unmarshal([]byte(rec103.MediaJSON), &items103)
	if items103[0].Thumbnail != "" {
		t.Fatalf("msg 103 unexpectedly got thumbnail: %+v", items103)
	}
	rec104, _, _ := st.GetMessage(ctx, sessID, 104)
	var items104 []model.Media
	_ = json.Unmarshal([]byte(rec104.MediaJSON), &items104)
	if items104[0].Thumbnail != "" || rec104.Content != "edited caption" {
		t.Fatalf("edited msg 104 was clobbered: content=%q media=%+v", rec104.Content, items104)
	}
	rec105, _, _ := st.GetMessage(ctx, sessID, 105)
	if !rec105.IsDeleted || rec105.Visible {
		t.Fatalf("deleted msg 105 was resurrected: is_deleted=%v visible=%v", rec105.IsDeleted, rec105.Visible)
	}

	// Verify BOTH updated videos (101 and 102) emitted their own hydrated message.updated events
	// carrying their respective thumbnails, and 103/104/105 did NOT emit message.updated.
	msgUpdatedByID := make(map[string]model.Message)
	var msgUpdatedCount int
	for _, ev := range getEvents() {
		if ev.Type != "message.updated" {
			continue
		}
		msgUpdatedCount++
		var m model.Message
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			t.Fatalf("unmarshal message.updated: %v", err)
		}
		msgUpdatedByID[m.ID] = m
	}
	if msgUpdatedCount != 2 {
		t.Fatalf("message.updated events = %d, want 2 (101 and 102)", msgUpdatedCount)
	}
	for _, tc := range []struct {
		id    string
		thumb string
	}{
		{"101", "media://file_cov101.jpg"},
		{"102", "media://file_cov102.jpg"},
	} {
		m, ok := msgUpdatedByID[tc.id]
		if !ok {
			t.Fatalf("missing message.updated event for video %s", tc.id)
		}
		if len(m.Media) != 1 || m.Media[0].Thumbnail != tc.thumb {
			t.Fatalf("event msg %s media = %+v, want thumbnail %q", tc.id, m.Media, tc.thumb)
		}
	}
	for _, forbiddenID := range []string{"103", "104", "105"} {
		if _, exists := msgUpdatedByID[forbiddenID]; exists {
			t.Fatalf("unexpected message.updated event for msg %s", forbiddenID)
		}
	}

	// 2. Re-listing the same page MUST trigger 0 additional FetchMessagesByIDs calls (permanent per-process negative cache!).
	code, body = callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sessID,
		"before":    "END",
		"limit":     20,
	})
	if code != http.StatusOK {
		t.Fatalf("second message.list = (%d, %s)", code, body)
	}
	time.Sleep(50 * time.Millisecond)
	if got := fetchCalls.Load(); got != 1 {
		t.Fatalf("FetchMessagesByIDs calls after re-listing = %d, want 1 (negative cache must prevent re-query)", got)
	}
}

func TestV21HistoricalVideoThumbBackfillOfflineNoNegativeCache(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 15, 45, 0, 0, time.UTC)
	sessID := "-1008811224"

	var fetchCalls atomic.Int32
	doneCh := make(chan struct{})
	var doneOnce sync.Once

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateReconnecting, DCID: 5},
		fetchMessagesByIDsFn: func(_ context.Context, _ tgid.Peer, _ []int64) (mtproto.FetchMessagesResult, error) {
			fetchCalls.Add(1)
			doneOnce.Do(func() { close(doneCh) })
			return mtproto.FetchMessagesResult{
				Messages: map[int64]*mapper.MappedMessage{
					201: {Message: store.MessageRecord{
						SessionID: sessID, MsgID: 201,
						MediaJSON: `[{"url":"media://file_vid201.mp4","type":"video","mimeType":"video/mp4","size":200000,"thumbnail":"media://file_cov201.jpg"}]`,
					}},
				},
			}, nil
		},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
	backend.cb.OnStateChanged(mtproto.BackendState{ConnectionState: contract.ConnectionStateReconnecting, DCID: 5})

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID: sessID, ChatType: contract.ChatTypeSupergroup, TGID: 8811224, Title: "Offline Group",
		LastMsgID: 201, CanPost: true,
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	markThreadCovered(t, st, sessID, 0, 201, 201, true)
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: sessID, MsgID: 201, IsChannelBox: true, SenderID: "9001", SenderName: "Bob",
		TimestampMS: now.UnixMilli(), MsgType: model.MessageTypeVideo, Visible: true,
		MediaJSON: `[{"url":"media://file_vid201.mp4","type":"video","mimeType":"video/mp4","size":200000}]`,
	}); err != nil {
		t.Fatalf("seed video 201: %v", err)
	}

	// 1. Offline -> message.list is a clean no-op for backfill (0 RPCs, NOT negative-cached).
	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sessID,
		"before":    "END",
		"limit":     20,
	})
	if code != http.StatusOK {
		t.Fatalf("offline message.list = (%d, %s)", code, body)
	}
	time.Sleep(40 * time.Millisecond)
	if fetchCalls.Load() != 0 {
		t.Fatalf("offline backfill made %d FetchMessagesByIDs calls, want 0", fetchCalls.Load())
	}

	// 2. Reconnect -> next message.list backfills cleanly!
	backend.cb.OnStateChanged(mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5})
	code, body = callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sessID,
		"before":    "END",
		"limit":     20,
	})
	if code != http.StatusOK {
		t.Fatalf("online message.list = (%d, %s)", code, body)
	}

	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-reconnect video thumb backfill")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec, _, _ := st.GetMessage(ctx, sessID, 201)
		var items []model.Media
		_ = json.Unmarshal([]byte(rec.MediaJSON), &items)
		if len(items) == 1 && items[0].Thumbnail == "media://file_cov201.jpg" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("video 201 thumbnail was not persisted after reconnect")
}

func TestV21HistoricalVideoThumbBackfillRejectsReplacedRemoteVideoM1(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)
	sessID := "-1008811225"

	fetchEntered := make(chan struct{})
	fetchRelease := make(chan struct{})
	var enteredOnce sync.Once

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchMessagesByIDsFn: func(_ context.Context, _ tgid.Peer, _ []int64) (mtproto.FetchMessagesResult, error) {
			enteredOnce.Do(func() { close(fetchEntered) })
			<-fetchRelease
			return mtproto.FetchMessagesResult{
				Messages: map[int64]*mapper.MappedMessage{
					// Exact M1 repro: remote 101 was edited/replaced with video B (newer EditDateMS + different URL)
					// before the edit synced locally. MUST NOT write B's thumbnail onto local video A!
					101: {Message: store.MessageRecord{
						SessionID:  sessID,
						MsgID:      101,
						EditDateMS: now.UnixMilli() + 60_000,
						MediaJSON:  `[{"url":"media://file_replaced101.mp4","type":"video","mimeType":"video/mp4","size":250000,"thumbnail":"media://file_replaced101.jpg"}]`,
					}},
					// Same-page 102 matches both EditDateMS and URL -> MUST still backfill normally!
					102: {Message: store.MessageRecord{
						SessionID:  sessID,
						MsgID:      102,
						EditDateMS: 0,
						MediaJSON:  `[{"url":"media://file_vid102.mp4","type":"video","mimeType":"video/mp4","size":300000,"thumbnail":"media://file_cov102.jpg"}]`,
					}},
					// Remote 103 has matching EditDateMS == 0 but a different video URL -> MUST also be rejected!
					103: {Message: store.MessageRecord{
						SessionID:  sessID,
						MsgID:      103,
						EditDateMS: 0,
						MediaJSON:  `[{"url":"media://file_other103.mp4","type":"video","mimeType":"video/mp4","size":350000,"thumbnail":"media://file_other103.jpg"}]`,
					}},
				},
			}, nil
		},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID: sessID, ChatType: contract.ChatTypeSupergroup, TGID: 8811225, Title: "M1 Group",
		LastMsgID: 103, CanPost: true,
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	markThreadCovered(t, st, sessID, 0, 101, 103, true)
	for _, m := range []struct {
		id  int64
		url string
	}{
		{101, "media://file_vid101.mp4"},
		{102, "media://file_vid102.mp4"},
		{103, "media://file_vid103.mp4"},
	} {
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: sessID, MsgID: m.id, IsChannelBox: true, SenderID: "9001", SenderName: "Bob",
			TimestampMS: now.UnixMilli() + m.id*1000, EditDateMS: 0,
			MsgType: model.MessageTypeVideo, Visible: true,
			MediaJSON: `[{"url":"` + m.url + `","type":"video","mimeType":"video/mp4","size":200000}]`,
		}); err != nil {
			t.Fatalf("seed video %d: %v", m.id, err)
		}
	}

	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sessID,
		"before":    "END",
		"limit":     20,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list = (%d, %s)", code, body)
	}
	<-fetchEntered
	close(fetchRelease)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r102, _, _ := st.GetMessage(ctx, sessID, 102)
		var items102 []model.Media
		_ = json.Unmarshal([]byte(r102.MediaJSON), &items102)
		if len(items102) == 1 && items102[0].Thumbnail == "media://file_cov102.jpg" {
			foundEv := false
			for _, ev := range getEvents() {
				if ev.Type == "message.updated" {
					foundEv = true
					break
				}
			}
			if foundEv {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Verify 102 backfilled cleanly.
	r102, _, _ := st.GetMessage(ctx, sessID, 102)
	var items102 []model.Media
	_ = json.Unmarshal([]byte(r102.MediaJSON), &items102)
	if len(items102) != 1 || items102[0].URL != "media://file_vid102.mp4" || items102[0].Thumbnail != "media://file_cov102.jpg" {
		t.Fatalf("msg 102 = %+v, want file_vid102.mp4 with file_cov102.jpg", items102)
	}

	// Verify 101 and 103 kept their original URLs with EMPTY Thumbnail (NO cross-video cover leak!).
	for _, tc := range []struct {
		id  int64
		url string
	}{
		{101, "media://file_vid101.mp4"},
		{103, "media://file_vid103.mp4"},
	} {
		rec, _, _ := st.GetMessage(ctx, sessID, tc.id)
		var items []model.Media
		_ = json.Unmarshal([]byte(rec.MediaJSON), &items)
		if len(items) != 1 || items[0].URL != tc.url || items[0].Thumbnail != "" {
			t.Fatalf("M1 violation on msg %d: got %+v, want url=%q with empty Thumbnail", tc.id, items, tc.url)
		}
	}
}
