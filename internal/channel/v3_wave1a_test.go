package channel_test

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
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

// TestAsyncReplyHydrationDoesNotBlockIncomingMessage verifies N3:
// onIncomingMessage with a missing remote reply target MUST NOT block gotd's serial update loop
// on FetchMessagesByIDs, emits message.created immediately, and emits message.updated once async backfill completes.
func TestAsyncReplyHydrationDoesNotBlockIncomingMessage(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "telegram.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	mm, err := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(tmp, "media")})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	defer mm.Close()

	morningSrv, getEvents := startCaptureMorningServer(t)

	fetchStarted := make(chan struct{})
	releaseFetch := make(chan struct{})
	var fetchOnce sync.Once

	fb := &fakeUserBackend{
		self: mtproto.UserProfile{ID: 700, FirstName: "Self", Username: "self_n3"},
		state: mtproto.BackendState{
			ConnectionState: contract.ConnectionStateConnected,
			DCID:            2,
		},
		fetchMessagesByIDsFn: func(fCtx context.Context, _ tgid.Peer, _ []int64) (mtproto.FetchMessagesResult, error) {
			fetchOnce.Do(func() {
				close(fetchStarted)
			})
			select {
			case <-releaseFetch:
				return mtproto.FetchMessagesResult{
					Messages: map[int64]*mapper.MappedMessage{
						55: {
							Message: store.MessageRecord{
								SessionID:   "8001",
								MsgID:       55,
								SenderID:    "8001",
								SenderName:  "Alice",
								TimestampMS: time.Now().Add(-5 * time.Minute).UnixMilli(),
								MsgType:     model.MessageTypeFile,
								Visible:     true,
								MediaJSON:   `[{"type":"file","url":"media://file_spec_doc","name":"quarterly-report.pdf"}]`,
							},
						},
					},
					Users: []store.UserRecord{{UserID: "8001", FirstName: "Alice", Username: "alice_n3"}},
				}, nil
			case <-fCtx.Done():
				return mtproto.FetchMessagesResult{}, fCtx.Err()
			}
		},
	}

	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:700",
		BoundTGID:  700,
		Label:      "Self",
		MorningURL: morningSrv.URL,
		MorningKey: "test-key",
		StateDir:   filepath.Join(tmp, "state"),
		Store:      st,
		Media:      mm,
		Backend:    fb,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	defer svc.StopBackground()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = svc.Service().Run(runCtx) }()
	go func() { _ = svc.RunLoop(runCtx) }()

	// Wait for channel tunnel online.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if svc.Service().State().Phase == "online" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	now := time.Now()
	incoming := mapper.MappedMessage{
		Conversation: store.ConversationRecord{
			SessionID:      "8001",
			ChatType:       contract.ChatTypePrivate,
			TGID:           8001,
			PeerUserID:     "8001",
			Title:          "Alice",
			Membership:     contract.MembershipJoined,
			LastMsgID:      88,
			LastMsgTimeMS:  now.UnixMilli(),
			LastMsgPreview: "See attached",
		},
		Message: store.MessageRecord{
			SessionID:    "8001",
			MsgID:        88,
			SenderID:     "8001",
			SenderName:   "Alice",
			TimestampMS:  now.UnixMilli(),
			MsgType:      model.MessageTypeText,
			Visible:      true,
			Content:      "See attached",
			ReplyToMsgID: 55, // Missing locally -> triggers async backfill
		},
	}

	// onIncomingMessage MUST return immediately even while FetchMessagesByIDs is completely blocked!
	fb.mu.RLock()
	onMessage := fb.cb.OnMessage
	fb.mu.RUnlock()

	// onIncomingMessage MUST return BEFORE releaseFetch is ever closed (deterministic RPC barrier proof, N3).
	done := make(chan error, 1)
	go func() {
		done <- onMessage(ctx, &incoming, false)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("OnMessage failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		close(releaseFetch)
		t.Fatal("OnMessage blocked on remote FetchMessagesByIDs barrier (N3 regression)")
	}

	// Async backfill should have started in background.
	select {
	case <-fetchStarted:
	case <-time.After(3 * time.Second):
		close(releaseFetch)
		t.Fatal("expected async FetchMessagesByIDs backfill to be triggered")
	}

	// message.created must already be emitted even before FetchMessagesByIDs unblocks!
	createdIdx := -1
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for idx, ev := range getEvents() {
			if ev.Type == "message.created" && strings.Contains(string(ev.Data), `"id":"88"`) {
				createdIdx = idx
				break
			}
		}
		if createdIdx >= 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if createdIdx < 0 {
		close(releaseFetch)
		t.Fatal("expected message.created to be emitted before remote reply fetch finishes")
	}

	// Now unblock remote reply fetch -> async backfill must emit message.updated strictly AFTER message.created!
	close(releaseFetch)

	var updatedMsg *model.Message
	updatedIdx := -1
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for idx, ev := range getEvents() {
			if ev.Type != "message.updated" || !strings.Contains(string(ev.Data), `"id":"88"`) {
				continue
			}
			var um model.Message
			if json.Unmarshal(ev.Data, &um) == nil && um.ID == "88" {
				m := um
				updatedMsg = &m
				updatedIdx = idx
				break
			}
		}
		if updatedMsg != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if updatedMsg == nil {
		t.Fatal("expected async reply backfill to emit message.updated for msg 88")
	}
	if updatedIdx <= createdIdx {
		t.Fatalf("event order violated: updatedIdx=%d <= createdIdx=%d", updatedIdx, createdIdx)
	}
	var env contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(updatedMsg.Payload), &env); err != nil || env.Telegram == nil || env.Telegram.Reply == nil {
		t.Fatalf("hydrated message.updated missing reply payload: %s", string(updatedMsg.Payload))
	}
	if env.Telegram.Reply.FileName != "quarterly-report.pdf" {
		t.Fatalf("Reply.FileName = %q, want quarterly-report.pdf", env.Telegram.Reply.FileName)
	}
	if env.Telegram.Reply.Snippet != "quarterly-report.pdf" {
		t.Fatalf("Reply.Snippet = %q, want quarterly-report.pdf fallback", env.Telegram.Reply.Snippet)
	}
}

// TestQuotedFileRealFilenameExtractionAndNB8 verifies Issue #4 and NB #8:
// - Local replied file/audio (empty caption & with caption) extracts real FileName (and fallback Snippet when empty).
// - Cross-session MTProto MessageMediaDocument extracts DocumentAttributeFilename.
// - Bot reply to Document/Audio extracts FileName.
// - NB #8: v2 snapshot (_v:2) with literal "[image]" caption is preserved; legacy snapshot without _v is still sanitized.
func TestQuotedFileRealFilenameExtractionAndNB8(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "telegram.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	mm, err := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(tmp, "media")})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	defer mm.Close()

	fb := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 900, FirstName: "Self"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 2},
	}
	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:900",
		BoundTGID:  900,
		Label:      "Self",
		MorningURL: "http://127.0.0.1:1",
		Store:      st,
		Media:      mm,
		Backend:    fb,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	defer svc.StopBackground()

	sid := "-100999001"
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  sid,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       999001,
		Title:      "Files Group",
		Membership: contract.MembershipJoined,
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	markThreadCovered(t, st, sid, 0, 1, 20, true)

	// Target 1: file with empty caption.
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   sid,
		MsgID:       1,
		SenderID:    "1001",
		SenderName:  "Bob",
		TimestampMS: 1700000001000,
		MsgType:     model.MessageTypeFile,
		Visible:     true,
		Content:     "",
		MediaJSON:   `[{"type":"file","url":"media://file_1","name":"design-spec.pdf"}]`,
	}); err != nil {
		t.Fatalf("seed target 1: %v", err)
	}
	// Target 2: file WITH caption.
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   sid,
		MsgID:       2,
		SenderID:    "1001",
		SenderName:  "Bob",
		TimestampMS: 1700000002000,
		MsgType:     model.MessageTypeFile,
		Visible:     true,
		Content:     "Please review v3",
		MediaJSON:   `[{"type":"file","url":"media://file_2","name":"roadmap.docx"}]`,
	}); err != nil {
		t.Fatalf("seed target 2: %v", err)
	}
	// Target 3: audio file (mapped to model.MessageTypeFile / model.MediaTypeFile with audio mimeType) with empty caption.
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   sid,
		MsgID:       3,
		SenderID:    "1001",
		SenderName:  "Bob",
		TimestampMS: 1700000003000,
		MsgType:     model.MessageTypeFile,
		Visible:     true,
		Content:     "",
		MediaJSON:   `[{"type":"file","mimeType":"audio/mpeg","url":"media://file_3","name":"standup.mp3"}]`,
	}); err != nil {
		t.Fatalf("seed target 3: %v", err)
	}

	// Replies to targets 1, 2, 3.
	for _, r := range []struct {
		id, replyTo int64
	}{{11, 1}, {12, 2}, {13, 3}} {
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID:    sid,
			MsgID:        r.id,
			SenderID:     "900",
			SenderName:   "Self",
			IsSelf:       true,
			TimestampMS:  1700000010000 + r.id*1000,
			MsgType:      model.MessageTypeText,
			Visible:      true,
			Content:      "reply",
			ReplyToMsgID: r.replyTo,
		}); err != nil {
			t.Fatalf("seed reply %d: %v", r.id, err)
		}
	}

	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sid,
		"before":    "END",
		"limit":     20,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list = (%d, %s)", code, body)
	}
	type msgListResp struct {
		Items []model.Message `json:"items"`
	}
	items := decodeToolData[msgListResp](t, body).Items
	byID := make(map[string]model.Message, len(items))
	for _, m := range items {
		byID[m.ID] = m
	}

	checkLocalReply := func(msgID, wantFileName, wantSnippet string) {
		t.Helper()
		var env contract.MessagePayloadEnvelope
		if err := json.Unmarshal([]byte(byID[msgID].Payload), &env); err != nil || env.Telegram == nil || env.Telegram.Reply == nil {
			t.Fatalf("msg %s missing reply payload: %s", msgID, string(byID[msgID].Payload))
		}
		if env.Telegram.Reply.FileName != wantFileName {
			t.Errorf("msg %s Reply.FileName = %q, want %q", msgID, env.Telegram.Reply.FileName, wantFileName)
		}
		if env.Telegram.Reply.Snippet != wantSnippet {
			t.Errorf("msg %s Reply.Snippet = %q, want %q", msgID, env.Telegram.Reply.Snippet, wantSnippet)
		}
	}
	checkLocalReply("11", "design-spec.pdf", "design-spec.pdf")
	checkLocalReply("12", "roadmap.docx", "Please review v3")
	checkLocalReply("13", "standup.mp3", "standup.mp3")

	// Cross-session MTProto MessageMediaDocument reply snapshot with DocumentAttributeFilename.
	ents := tg.Entities{
		Users: map[int64]*tg.User{1001: {ID: 1001, FirstName: "Bob"}},
	}
	rh := &tg.MessageReplyHeader{ReplyToMsgID: 77}
	rh.SetReplyToPeerID(&tg.PeerChannel{ChannelID: 888001})
	rh.SetReplyMedia(&tg.MessageMediaDocument{
		Document: &tg.Document{
			ID:       5050,
			MimeType: "application/pdf",
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeFilename{FileName: "architecture-v3.pdf"},
			},
		},
	})
	tgMsg := &tg.Message{
		ID:      150,
		PeerID:  &tg.PeerUser{UserID: 1001},
		Date:    1700000500,
		Message: "check this doc",
	}
	tgMsg.SetReplyTo(rh)
	mappedTG, err := mapper.MapTGMessage(ctx, tgMsg, ents, 900, "self", nil)
	if err != nil {
		t.Fatalf("MapTGMessage: %v", err)
	}
	var tgEnv contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(mappedTG.Message.PayloadJSON), &tgEnv); err != nil || tgEnv.Telegram == nil || tgEnv.Telegram.Reply == nil {
		t.Fatalf("cross-session doc reply payload invalid: %s", mappedTG.Message.PayloadJSON)
	}
	if tgEnv.Telegram.Reply.FileName != "architecture-v3.pdf" {
		t.Fatalf("cross-session Reply.FileName = %q, want architecture-v3.pdf", tgEnv.Telegram.Reply.FileName)
	}
	if tgEnv.Telegram.Reply.Snippet != "architecture-v3.pdf" {
		t.Fatalf("cross-session Reply.Snippet = %q, want architecture-v3.pdf fallback", tgEnv.Telegram.Reply.Snippet)
	}
	// Verify contract.DecodeStrict accepts ReplyRef with fileName.
	var strictRef contract.ReplyRef
	if err := contract.DecodeStrict([]byte(`{"messageID":"77","mediaType":"file","fileName":"architecture-v3.pdf","snippet":"architecture-v3.pdf"}`), &strictRef); err != nil {
		t.Fatalf("contract.DecodeStrict(ReplyRef with fileName) failed: %v", err)
	}
	if strictRef.FileName != "architecture-v3.pdf" {
		t.Fatalf("strictRef.FileName = %q, want architecture-v3.pdf", strictRef.FileName)
	}

	// Bot reply to Document extracts FileName and fallback Snippet.
	botMsg := &botapi.Message{
		MessageID: 201,
		Date:      1700000600,
		Chat:      botapi.Chat{ID: -100123456, Type: "supergroup", Title: "Bot Group"},
		From:      &botapi.User{ID: 1001, FirstName: "Bob"},
		Text:      "got it",
		ReplyToMessage: &botapi.Message{
			MessageID: 200,
			Date:      1700000590,
			Chat:      botapi.Chat{ID: -100123456, Type: "supergroup", Title: "Bot Group"},
			From:      &botapi.User{ID: 1001, FirstName: "Bob"},
			Document:  &botapi.Document{FileID: "doc_1", FileName: "invoice-2026.pdf", MIMEType: "application/pdf"},
		},
	}
	mappedBot, err := mapper.MapBotMessage(ctx, botMsg, &botapi.User{ID: 555, IsBot: true}, nil)
	if err != nil {
		t.Fatalf("MapBotMessage: %v", err)
	}
	botSnap, ok := mapper.UnmarshalReplySnapshotJSON(mappedBot.Message.ReplyToSnapshotJSON)
	if !ok || botSnap.FileName != "invoice-2026.pdf" || botSnap.Snippet != "invoice-2026.pdf" {
		t.Fatalf("Bot document reply snapshot = (%+v, %v), want FileName & Snippet = invoice-2026.pdf", botSnap, ok)
	}

	// NB #8: v2 snapshot (_v:2) with literal "[image]" caption MUST be preserved (threshold fixed at < 2).
	v2Raw := `{"_v":2,"messageID":"42","mediaType":"image","snippet":"[image]"}`
	v2Decoded, ok := mapper.UnmarshalReplySnapshotJSON(v2Raw)
	if !ok || v2Decoded.Snippet != "[image]" {
		t.Fatalf("NB #8 violation: v2 literal [image] caption was altered: (%+v, %v)", v2Decoded, ok)
	}
	legacyRaw := `{"messageID":"42","mediaType":"image","snippet":"[image]"}`
	legacyDecoded, ok := mapper.UnmarshalReplySnapshotJSON(legacyRaw)
	if !ok || legacyDecoded.Snippet != "" {
		t.Fatalf("legacy placeholder [image] should still sanitize to empty: (%+v, %v)", legacyDecoded, ok)
	}
}
