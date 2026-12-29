package channel

import (
	"bufio"
	"bytes"
	"context"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	channelhttp "github.com/vibeidle/morning/pkg/channel/http"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/id"
	"github.com/vibeidle/morning/pkg/tunnel"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestM1WebhookConflictSanitizesTokenAndSecretPath(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_WEBHOOK_SECRET_TOKEN_XYZ"
	const secretPath = "/bot" + token + "/notify?secret=topsecret999"

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":"https://hook.example.com` + secretPath + `"}}`))
		}
	}))
	defer tgSrv.Close()

	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	client, _ := botapi.NewClient(token, botapi.WithBaseURL(tgSrv.URL))
	defer client.Close()
	mediaMgr, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(dir, "media")})

	bs, err := NewBotService(BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
		MorningURL: "http://127.0.0.1:1",
		Store:      st,
		Media:      mediaMgr,
		BotClient:  client,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}

	bootErr := bs.Bootstrap(context.Background())
	if bootErr == nil || botapi.KindOf(bootErr) != botapi.ErrKindWebhookConflict {
		t.Fatalf("Bootstrap err = %v, want webhook_conflict", bootErr)
	}
	state, detail, _, _, _ := bs.StateSnapshot()
	if state != contract.ConnectionStateWebhookConflict {
		t.Fatalf("state = %q, want webhook_conflict", state)
	}
	_, infoResp := callToolJSON(t, bs.Service(), model.ToolChannelInfo, map[string]any{})
	all := bootErr.Error() + "\n" + detail + "\n" + string(infoResp.Data)
	for _, secret := range []string{token, "topsecret999", "/notify"} {
		if strings.Contains(all, secret) {
			t.Fatalf("M1 leak: secret %q appeared in webhook conflict state/error/info:\n%s", secret, all)
		}
	}
	if !strings.Contains(detail, "https://hook.example.com") {
		t.Fatalf("expected sanitized host in detail, got %q", detail)
	}
}

func TestM2UpdateBatchContiguousPrefixAndNoSwallowedErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	mediaMgr, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(dir, "media")})
	client, _ := botapi.NewClient("7123456:SYNTH_M2", botapi.WithBaseURL("http://127.0.0.1:1"))
	defer client.Close()

	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	bs, err := NewBotService(BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
		MorningURL: "http://127.0.0.1:1",
		Store:      st,
		Media:      mediaMgr,
		BotClient:  client,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}

	ctx := context.Background()
	// Install trigger to force media_assets insert failure on update 102.
	if _, err := st.DB().ExecContext(ctx, `
		CREATE TRIGGER fail_media_insert BEFORE INSERT ON media_assets
		BEGIN SELECT RAISE(ABORT, 'simulated media write failure'); END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	batch := []botapi.Update{
		{
			UpdateID: 101,
			Message: &botapi.Message{
				MessageID: 1, Date: now.Unix(),
				Chat: botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"},
				From: &botapi.User{ID: 42, FirstName: "Alice"},
				Text: "first ok",
			},
		},
		{
			UpdateID: 102,
			Message: &botapi.Message{
				MessageID: 2, Date: now.Unix(),
				Chat:  botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"},
				From:  &botapi.User{ID: 42, FirstName: "Alice"},
				Photo: []botapi.PhotoSize{{FileID: "pf1", FileUniqueID: "pu1", Width: 100, Height: 100, FileSize: 500}},
			},
		},
		{
			UpdateID: 103,
			Message: &botapi.Message{
				MessageID: 3, Date: now.Unix(),
				Chat: botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"},
				From: &botapi.User{ID: 42, FirstName: "Alice"},
				Text: "third should not commit before second",
			},
		},
	}

	if err := bs.ProcessUpdateBatch(ctx, batch); err == nil {
		t.Fatalf("expected ProcessUpdateBatch to fail on media_assets insert error")
	}
	ss, _ := st.GetSyncState(ctx)
	if ss.BotLastUpdateID != 101 {
		t.Fatalf("bot_last_update_id = %d, want 101 (contiguous prefix only)", ss.BotLastUpdateID)
	}
	if _, ok, _ := st.GetMessage(ctx, "42", 2); ok {
		t.Fatalf("message 2 should not exist after media registration failure")
	}
	if _, ok, _ := st.GetMessage(ctx, "42", 3); ok {
		t.Fatalf("message 3 should not be processed after message 2 failed")
	}

	// Remove fault and replay remaining updates [102, 103] -> both succeed and watermark reaches 103.
	if _, err := st.DB().ExecContext(ctx, `DROP TRIGGER fail_media_insert`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if err := bs.ProcessUpdateBatch(ctx, batch[1:]); err != nil {
		t.Fatalf("replay batch after recovery: %v", err)
	}
	ss, _ = st.GetSyncState(ctx)
	if ss.BotLastUpdateID != 103 {
		t.Fatalf("bot_last_update_id after replay = %d, want 103", ss.BotLastUpdateID)
	}
	m2, ok, _ := st.GetMessage(ctx, "42", 2)
	if !ok || m2.MediaJSON == "[]" {
		t.Fatalf("replayed photo message 2 missing media: ok=%v media=%s", ok, m2.MediaJSON)
	}

	// Also verify topic persistence failure halts watermark advancement.
	if _, err := st.DB().ExecContext(ctx, `
		CREATE TRIGGER fail_topic_insert BEFORE INSERT ON topics
		BEGIN SELECT RAISE(ABORT, 'simulated topic write failure'); END;
	`); err != nil {
		t.Fatalf("create topic trigger: %v", err)
	}
	topicUpd := []botapi.Update{{
		UpdateID: 104,
		Message: &botapi.Message{
			MessageID: 20, MessageThreadID: 20, IsTopicMessage: true, Date: now.Unix(),
			Chat:              botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Forum", IsForum: true},
			From:              &botapi.User{ID: 42, FirstName: "Alice"},
			ForumTopicCreated: &botapi.ForumTopicCreated{Name: "Infra"},
		},
	}}
	if err := bs.ProcessUpdateBatch(ctx, topicUpd); err == nil {
		t.Fatalf("expected topic persistence error to propagate")
	}
	ss, _ = st.GetSyncState(ctx)
	if ss.BotLastUpdateID != 103 {
		t.Fatalf("bot_last_update_id advanced on topic write failure: got %d, want 103", ss.BotLastUpdateID)
	}
}

func TestM3HostUploadedPhotoAndAlbumSendViaMorningResolve(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_M3"

	hostFile1 := id.NewTypeID("file")
	hostFile2 := id.NewTypeID("file")
	ref1 := "media://" + hostFile1 + ".jpg"
	ref2 := "media://" + hostFile2 + ".jpg"

	var hostResolveCalls atomic.Int64
	var sendPhotoCalls atomic.Int64
	var sendAlbumCalls atomic.Int64

	// Local morning host serving POST /files and /host-files/<id>.
	morningSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/files":
			hostResolveCalls.Add(1)
			var req model.FileResolveRequest
			_ = json.UnmarshalRead(r.Body, &req)
			items := make([]model.FileResolveItem, 0, len(req.Refs))
			for _, ref := range req.Refs {
				items = append(items, model.FileResolveItem{
					Ref: ref,
					URL: "/host-files/" + strings.TrimPrefix(ref, "media://"),
				})
			}
			channelhttp.Write(w, r, model.FileResolveResponse{Items: items}, nil)
		case "/host-files/" + hostFile1 + ".jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("HOST_IMG_1"))
		case "/host-files/" + hostFile2 + ".jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("HOST_IMG_2"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer morningSrv.Close()

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case strings.HasSuffix(r.URL.Path, "/sendPhoto"):
			sendPhotoCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":801,"date":1700000001,"chat":{"id":42,"type":"private"},"caption":"one"}}`))
		case strings.HasSuffix(r.URL.Path, "/sendMediaGroup"):
			sendAlbumCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"message_id":802,"date":1700000002,"chat":{"id":42,"type":"private"},"media_group_id":"mg1"},{"message_id":803,"date":1700000002,"chat":{"id":42,"type":"private"},"media_group_id":"mg1"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tgSrv.Close()

	dir := t.TempDir()
	st, _ := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
	defer func() { _ = st.Close() }()
	client, _ := botapi.NewClient(token, botapi.WithBaseURL(tgSrv.URL))
	defer client.Close()
	mediaMgr, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(dir, "media")})

	bs, err := NewBotService(BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
		MorningURL: morningSrv.URL,
		Store:      st,
		Media:      mediaMgr,
		BotClient:  client,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	_ = bs.Bootstrap(context.Background())

	// Local media_assets table is completely empty!
	// 1. Send single host-uploaded photo.
	code, resp := callToolJSON(t, bs.Service(), model.ToolMessageSend, model.SendRequest{
		SessionID: "42",
		Contents: []model.SendContent{{
			Type:    model.MessageTypeImage,
			Content: "one",
			Media:   []model.SendMedia{{URL: ref1, Type: model.MediaTypeImage, Name: "1.jpg", MIMEType: "image/jpeg", Size: 10}},
		}},
	})
	if code != http.StatusOK || sendPhotoCalls.Load() != 1 {
		t.Fatalf("single host photo send = (%d, %+v, calls=%d)", code, resp, sendPhotoCalls.Load())
	}

	// 2. Send two host-uploaded photos as album (1 message slot + 2 albumMessageIDs).
	code, resp = callToolJSON(t, bs.Service(), model.ToolMessageSend, model.SendRequest{
		SessionID: "42",
		Contents: []model.SendContent{{
			Type:    model.MessageTypeImage,
			Content: "album",
			Media: []model.SendMedia{
				{URL: ref1, Type: model.MediaTypeImage, Name: "1.jpg", MIMEType: "image/jpeg", Size: 10},
				{URL: ref2, Type: model.MediaTypeImage, Name: "2.jpg", MIMEType: "image/jpeg", Size: 10},
			},
		}},
	})
	if code != http.StatusOK || sendAlbumCalls.Load() != 1 {
		t.Fatalf("host album send = (%d, %+v, calls=%d)", code, resp, sendAlbumCalls.Load())
	}
	var sr model.SendResult
	_ = json.Unmarshal(resp.Data, &sr)
	if len(sr.Messages) != 1 || sr.Messages[0].ID != "802" || !strings.Contains(string(sr.Data), `"albumMessageIDs":["802","803"]`) {
		t.Fatalf("host album result = %+v", sr)
	}
	if hostResolveCalls.Load() != 3 {
		t.Fatalf("expected 3 host POST /files calls (1 + 2), got %d", hostResolveCalls.Load())
	}
}

func TestM6StartupQueuedMessagesNeverDropBeforeTunnelOnline(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_M6"

	var (
		mu     sync.Mutex
		events []model.Event
	)
	gotAll := make(chan struct{})
	var gotAllOnce sync.Once

	chID := id.NewTypeID("ch")
	mux := http.NewServeMux()
	mux.HandleFunc("/api/channel", func(w http.ResponseWriter, r *http.Request) {
		channelhttp.Write(w, r, model.Registration{
			ChannelID:                chID,
			HeartbeatIntervalSeconds: 30,
			HeartbeatTimeoutSeconds:  90,
		}, nil)
	})
	mux.HandleFunc("/api/channel/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		channelhttp.Write(w, r, model.HeartbeatResponse{Alive: true}, nil)
	})
	mux.HandleFunc("/api/channel/events", func(w http.ResponseWriter, r *http.Request) {
		var req model.EventsReq
		_ = json.UnmarshalRead(r.Body, &req)
		mu.Lock()
		events = append(events, req.Events...)
		count := len(events)
		mu.Unlock()
		results := make([]model.EventResult, len(req.Events))
		for i := range results {
			results[i] = model.EventResult{Notification: "accepted"}
		}
		channelhttp.Write(w, r, map[string]any{"events": results}, nil)
		if count >= 3 {
			gotAllOnce.Do(func() { close(gotAll) })
		}
	})
	mux.HandleFunc("/api/channel/tunnel", func(w http.ResponseWriter, r *http.Request) {
		sess, err := tunnel.Upgrade(w, r)
		if err != nil {
			return
		}
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = sess.Serve(srv) }()
		<-sess.Done()
		_ = srv.Close()
	})
	morningSrv := httptest.NewServer(mux)
	defer morningSrv.Close()

	var pollCount atomic.Int64
	nowUnix := time.Now().Unix()
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			n := pollCount.Add(1)
			switch n {
			case 1:
				_, _ = w.Write([]byte(fmt.Sprintf(`{"ok":true,"result":[{"update_id":1,"message":{"message_id":1,"date":%d,"chat":{"id":42,"type":"private","first_name":"Alice"},"from":{"id":42,"first_name":"Alice"},"text":"startup msg 1"}}]}`, nowUnix)))
			case 2:
				_, _ = w.Write([]byte(fmt.Sprintf(`{"ok":true,"result":[{"update_id":2,"message":{"message_id":2,"date":%d,"chat":{"id":42,"type":"private","first_name":"Alice"},"from":{"id":42,"first_name":"Alice"},"text":"live msg 2"}}]}`, nowUnix)))
			default:
				select {
				case <-r.Context().Done():
				case <-time.After(200 * time.Millisecond):
					_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
				}
			}
		}
	}))
	defer tgSrv.Close()

	dir := t.TempDir()
	st, _ := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
	defer func() { _ = st.Close() }()
	client, _ := botapi.NewClient(token, botapi.WithBaseURL(tgSrv.URL))
	defer client.Close()
	mediaMgr, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(dir, "media")})

	bs, err := NewBotService(BotServiceOptions{
		AccountID:                    "bot:7123456",
		BoundTGID:                    7123456,
		MorningURL:                   morningSrv.URL,
		MorningKey:                   "k",
		Store:                        st,
		Media:                        mediaMgr,
		BotClient:                    client,
		Logger:                       zerolog.Nop(),
		WaitInitialPollOnSessionList: true,
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = bs.Service().Run(ctx) }()
	go func() { defer wg.Done(); _ = bs.RunPoller(ctx) }()

	select {
	case <-gotAll:
	case <-time.After(10 * time.Second):
		cancel()
		wg.Wait()
		t.Fatalf("timed out waiting for [channel.updated, message.created/1, message.created/2]")
	}
	cancel()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(events) < 3 {
		t.Fatalf("got %d events, want >= 3", len(events))
	}
	if events[0].Type != "channel.updated" || !strings.Contains(string(events[0].Data), `"selfID":"7123456"`) {
		t.Fatalf("event[0] = %+v, want channel.updated with selfID", events[0])
	}
	if events[1].Type != "message.created" || !strings.Contains(string(events[1].Data), `"id":"1"`) {
		t.Fatalf("event[1] = %+v, want message.created id=1", events[1])
	}
	if events[2].Type != "message.created" || !strings.Contains(string(events[2].Data), `"id":"2"`) {
		t.Fatalf("event[2] = %+v, want message.created id=2", events[2])
	}
}

func TestM7M8M9M10M11M12Regressions(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_M7_M12"

	var (
		mu           sync.Mutex
		sendMode     string
		sendCalls    int
		getFileCalls int
	)

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			mu.Lock()
			getFileCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_id":"f1","file_unique_id":"fu1","file_size":4,"file_path":"a.jpg"}}`))
		case strings.HasSuffix(r.URL.Path, "/editMessageText"):
			var req botapi.EditMessageTextRequest
			_ = json.UnmarshalRead(r.Body, &req)
			_, _ = w.Write([]byte(fmt.Sprintf(`{"ok":true,"result":{"message_id":%d,"date":1700000003,"edit_date":1700000100,"chat":{"id":%d,"type":"private"},"text":%q}}`, req.MessageID, req.ChatID, req.Text)))
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var req botapi.SendMessageRequest
			_ = json.UnmarshalRead(r.Body, &req)
			mu.Lock()
			sendCalls++
			callNum := sendCalls
			mode := sendMode
			mu.Unlock()
			switch mode {
			case "partial_fail":
				if req.Text == "block2" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: block2 rejected"}`))
					return
				}
				_, _ = w.Write([]byte(fmt.Sprintf(`{"ok":true,"result":{"message_id":701,"date":1700000200,"chat":{"id":42,"type":"private"},"text":%q}}`, req.Text)))
			case "flood_retry_1s":
				if callNum == 1 {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":1}}`))
					return
				}
				_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":702,"date":1700000201,"chat":{"id":42,"type":"private"},"text":"after retry"}}`))
			case "flood_42s":
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":42}}`))
			default:
				_, _ = w.Write([]byte(fmt.Sprintf(`{"ok":true,"result":{"message_id":%d,"date":1700000200,"chat":{"id":42,"type":"private"},"text":%q}}`, 700+callNum, req.Text)))
			}
		case strings.HasSuffix(r.URL.Path, "/deleteMessage"), strings.HasSuffix(r.URL.Path, "/deleteMessages"):
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tgSrv.Close()

	dir := t.TempDir()
	st, _ := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
	defer func() { _ = st.Close() }()
	client, _ := botapi.NewClient(token, botapi.WithBaseURL(tgSrv.URL))
	defer client.Close()
	mediaMgr, _ := media.NewManager(media.Options{
		Store:    st,
		MediaDir: filepath.Join(dir, "media"),
		Fetcher:  &media.BotAPIFetcher{Client: client},
	})

	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	bs, err := NewBotService(BotServiceOptions{
		AccountID:                    "bot:7123456",
		BoundTGID:                    7123456,
		MorningURL:                   "http://127.0.0.1:1",
		Store:                        st,
		Media:                        mediaMgr,
		BotClient:                    client,
		Logger:                       zerolog.Nop(),
		Now:                          func() time.Time { return now },
		InteractiveFloodWaitMax:      30 * time.Second,
		BackgroundFloodWaitThreshold: 300 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	ctx := context.Background()
	_ = bs.Bootstrap(ctx)

	// --- M7 (Wave 1b M9 #4): Bot message.list has no HeadCoveredMsgID coverage gate ---
	_ = bs.ProcessUpdate(ctx, &botapi.Update{UpdateID: 1, Message: &botapi.Message{MessageID: 11, Date: now.Unix() - 20, Chat: botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"}, From: &botapi.User{ID: 42, FirstName: "Alice"}, Text: "msg 11"}})
	_ = bs.ProcessUpdate(ctx, &botapi.Update{UpdateID: 2, Message: &botapi.Message{MessageID: 15, Date: now.Unix() - 10, Chat: botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"}, From: &botapi.User{ID: 42, FirstName: "Alice"}, Text: "msg 15"}})

	code, _ := callToolJSON(t, bs.Service(), "message.edit", map[string]any{"sessionID": "42", "messageID": "3", "content": "edited old 3"})
	if code != http.StatusOK {
		t.Fatalf("M7 message.edit old 3 = %d", code)
	}
	code, getResp := callToolJSON(t, bs.Service(), model.ToolMessageGet, map[string]any{"sessionID": "42", "messageID": "3"})
	if code != http.StatusOK || !strings.Contains(string(getResp.Data), "edited old 3") {
		t.Fatalf("M7 message.get(42, 3) = (%d, %s)", code, string(getResp.Data))
	}
	code, listResp := callToolJSON(t, bs.Service(), model.ToolMessageList, map[string]any{"sessionID": "42", "limit": 20})
	var mp model.MessagePage
	_ = json.Unmarshal(listResp.Data, &mp)
	if code != http.StatusOK || len(mp.Items) != 3 || mp.Items[0].ID != "3" || mp.Items[1].ID != "11" || mp.Items[2].ID != "15" {
		t.Fatalf("M7/M9#4 Bot message.list(42) = %+v, want [3, 11, 15]", mp.Items)
	}

	// Session 66 receives ONLY an edited_message -> readable via both message.get and message.list (no coverage gate in Bot mode).
	_ = bs.ProcessUpdate(ctx, &botapi.Update{UpdateID: 3, EditedMessage: &botapi.Message{MessageID: 5, Date: now.Unix() - 50, EditDate: now.Unix(), Chat: botapi.Chat{ID: 66, Type: "private", FirstName: "Carol"}, From: &botapi.User{ID: 66, FirstName: "Carol"}, Text: "isolated edit"}})
	code, _ = callToolJSON(t, bs.Service(), model.ToolMessageGet, map[string]any{"sessionID": "66", "messageID": "5"})
	if code != http.StatusOK {
		t.Fatalf("M7 message.get(66, 5) = %d, want 200", code)
	}
	code, listResp66 := callToolJSON(t, bs.Service(), model.ToolMessageList, map[string]any{"sessionID": "66", "limit": 20})
	var mp66 model.MessagePage
	_ = json.Unmarshal(listResp66.Data, &mp66)
	if code != http.StatusOK || len(mp66.Items) != 1 || mp66.Items[0].ID != "5" {
		t.Fatalf("M7/M9#4 Bot session 66 message.list = %+v, want [5]", mp66.Items)
	}

	// --- M8: Same-second cross-session search pagination & literal whitespace ---
	sameTS := now.Unix() - 5
	_ = bs.ProcessUpdate(ctx, &botapi.Update{UpdateID: 4, Message: &botapi.Message{MessageID: 10, Date: sameTS, Chat: botapi.Chat{ID: 90, Type: "private", FirstName: "S90"}, From: &botapi.User{ID: 90, FirstName: "S90"}, Text: "samekey"}})
	_ = bs.ProcessUpdate(ctx, &botapi.Update{UpdateID: 5, Message: &botapi.Message{MessageID: 11, Date: sameTS, Chat: botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"}, From: &botapi.User{ID: 42, FirstName: "Alice"}, Text: "samekey"}})
	_ = bs.ProcessUpdate(ctx, &botapi.Update{UpdateID: 6, Message: &botapi.Message{MessageID: 12, Date: sameTS, Chat: botapi.Chat{ID: 420, Type: "private", FirstName: "S420"}, From: &botapi.User{ID: 420, FirstName: "S420"}, Text: "samekey!"}})

	// Forward pagination with limit=1 must visit ALL 3 items with zero misses!
	var visited []string
	var after string
	for range 5 {
		args := map[string]any{"keyword": "samekey", "limit": 1}
		if after != "" {
			args["after"] = after
		}
		code, sResp := callToolJSON(t, bs.Service(), model.ToolMessageSearch, args)
		if code != http.StatusOK {
			t.Fatalf("M8 search forward = %d (%s)", code, string(sResp.Data))
		}
		var page model.MessagePage
		_ = json.Unmarshal(sResp.Data, &page)
		for _, it := range page.Items {
			visited = append(visited, it.SessionID+"/"+it.ID)
		}
		if !page.Pagination.HasMoreAfter {
			break
		}
		after = page.Pagination.AfterCursor
	}
	if len(visited) != 3 || visited[0] != "42/11" || visited[1] != "420/12" || visited[2] != "90/10" {
		t.Fatalf("M8 forward search visited = %v, want [42/11 420/12 90/10]", visited)
	}

	// Literal whitespace MUST NOT be trimmed (" samekey " matches 0 of ["samekey", "samekey!"]).
	code, wsResp := callToolJSON(t, bs.Service(), model.ToolMessageSearch, map[string]any{"keyword": " samekey "})
	var wsPage model.MessagePage
	_ = json.Unmarshal(wsResp.Data, &wsPage)
	if code != http.StatusOK || len(wsPage.Items) != 0 {
		t.Fatalf("M8 literal whitespace search matched %d items, want 0", len(wsPage.Items))
	}

	// --- M9: Multi-block send partial result (JSON + SSE) & pre-validation ---
	mu.Lock()
	sendMode = "partial_fail"
	sendCalls = 0
	mu.Unlock()

	// Pre-validation: block 2 has 11 media -> fails BEFORE block 1 is sent!
	eleven := make([]model.SendMedia, 11)
	for i := range eleven {
		eleven[i] = model.SendMedia{URL: "media://" + id.NewTypeID("file") + ".jpg", Type: model.MediaTypeImage}
	}
	code, _ = callToolJSON(t, bs.Service(), model.ToolMessageSend, model.SendRequest{
		SessionID: "42",
		Contents: []model.SendContent{
			{Type: model.MessageTypeText, Content: "block1"},
			{Type: model.MessageTypeImage, Media: eleven},
		},
	})
	mu.Lock()
	preValCalls := sendCalls
	mu.Unlock()
	if code != http.StatusBadRequest || preValCalls != 0 {
		t.Fatalf("M9 pre-validation: code=%d sendCalls=%d, want (400, 0)", code, preValCalls)
	}

	// JSON partial failure preserves block 1 (ID 701).
	code, partJSON := callToolJSON(t, bs.Service(), model.ToolMessageSend, model.SendRequest{
		SessionID: "42",
		Contents: []model.SendContent{
			{Type: model.MessageTypeText, Content: "block1"},
			{Type: model.MessageTypeText, Content: "block2"},
		},
	})
	if code != http.StatusBadRequest || !strings.Contains(string(partJSON.Data), `"id":"701"`) {
		t.Fatalf("M9 JSON partial failure = (%d, %s), want 400 with partial msg 701", code, string(partJSON.Data))
	}

	// Streaming SSE partial failure emits error frame carrying partial msg 701.
	streamBody, _ := json.Marshal(map[string]any{
		"callID": id.NewTypeID("call"),
		"name":   model.ToolMessageSend,
		"arguments": model.SendRequest{
			SessionID: "42",
			Contents: []model.SendContent{
				{Type: model.MessageTypeText, Content: "block1"},
				{Type: model.MessageTypeText, Content: "block2"},
			},
		},
		"stream": true,
	})
	sReq := httptest.NewRequest(http.MethodPost, "/call", bytes.NewReader(streamBody))
	sReq.Header.Set("Content-Type", "application/json")
	sRec := httptest.NewRecorder()
	bs.Service().ServeHTTP(sRec, sReq)
	var sawErrorFrame bool
	scanner := bufio.NewScanner(strings.NewReader(sRec.Body.String()))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data:") && strings.Contains(line, `"id":"701"`) {
			sawErrorFrame = true
		}
	}
	if !sawErrorFrame {
		t.Fatalf("M9 SSE partial failure missing msg 701:\n%s", sRec.Body.String())
	}

	// --- M11: Interactive 429 retry_after=1 auto-retries once & retry_after=42 returns structured retryAfterSeconds ---
	mu.Lock()
	sendMode = "flood_retry_1s"
	sendCalls = 0
	mu.Unlock()
	code, _ = callToolJSON(t, bs.Service(), model.ToolMessageSend, model.SendRequest{
		SessionID: "42",
		Contents:  []model.SendContent{{Type: model.MessageTypeText, Content: "retry me"}},
	})
	mu.Lock()
	retryCalls := sendCalls
	mu.Unlock()
	stSnap, _, _, _, _ := bs.StateSnapshot()
	if code != http.StatusOK || retryCalls != 2 || stSnap != contract.ConnectionStateConnected {
		t.Fatalf("M11 <=30s retry: code=%d calls=%d state=%q, want (200, 2, connected)", code, retryCalls, stSnap)
	}

	mu.Lock()
	sendMode = "flood_42s"
	sendCalls = 0
	mu.Unlock()
	code, fwResp := callToolJSON(t, bs.Service(), model.ToolMessageSend, model.SendRequest{
		SessionID: "42",
		Contents:  []model.SendContent{{Type: model.MessageTypeText, Content: "long flood"}},
	})
	mu.Lock()
	longCalls := sendCalls
	mu.Unlock()
	if code != http.StatusServiceUnavailable || longCalls != 1 || !strings.Contains(string(fwResp.Data), `"retryAfterSeconds":42`) {
		t.Fatalf("M11 >30s flood: code=%d calls=%d data=%s, want (503, 1, retryAfterSeconds:42)", code, longCalls, string(fwResp.Data))
	}

	// --- M12: message.delete refreshes conversation preview, topic summary, and scopes to exact sessionID ---
	// DM 100 and DM 200 both have msg_id=80; deleting 100/80 MUST clear 100's preview and NOT touch 200/80!
	_ = bs.ProcessUpdate(ctx, &botapi.Update{UpdateID: 7, Message: &botapi.Message{MessageID: 80, Date: now.Unix(), Chat: botapi.Chat{ID: 100, Type: "private", FirstName: "DM100"}, From: &botapi.User{ID: 100, FirstName: "DM100"}, Text: "secret dm100"}})
	_ = bs.ProcessUpdate(ctx, &botapi.Update{UpdateID: 8, Message: &botapi.Message{MessageID: 80, Date: now.Unix(), Chat: botapi.Chat{ID: 200, Type: "private", FirstName: "DM200"}, From: &botapi.User{ID: 200, FirstName: "DM200"}, Text: "keep dm200"}})
	code, _ = callToolJSON(t, bs.Service(), "message.delete", map[string]any{"sessionID": "100", "messageIDs": []string{"80"}})
	if code != http.StatusOK {
		t.Fatalf("M12 delete 100/80 = %d", code)
	}
	_, sess100Resp := callToolJSON(t, bs.Service(), model.ToolSessionGet, map[string]any{"sessionID": "100"})
	var sess100 model.Session
	_ = json.Unmarshal(sess100Resp.Data, &sess100)
	if sess100.Content != "" {
		t.Fatalf("M12 deleted sole DM message still in session.get.content: %q", sess100.Content)
	}
	code200, _ := callToolJSON(t, bs.Service(), model.ToolMessageGet, map[string]any{"sessionID": "200", "messageID": "80"})
	if code200 != http.StatusOK {
		t.Fatalf("M12 deleting 100/80 collaterally deleted 200/80 (code=%d)", code200)
	}

	// Forum topic 20 with sole reply 35 -> delete 35 -> topic.list shows replyCount=0, lastReplyPreview=""!
	_ = bs.ProcessUpdate(ctx, &botapi.Update{UpdateID: 9, Message: &botapi.Message{MessageID: 20, MessageThreadID: 20, IsTopicMessage: true, Date: now.Unix(), Chat: botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Forum", IsForum: true}, From: &botapi.User{ID: 42, FirstName: "Alice"}, ForumTopicCreated: &botapi.ForumTopicCreated{Name: "Topic20"}}})
	_ = bs.ProcessUpdate(ctx, &botapi.Update{UpdateID: 10, Message: &botapi.Message{MessageID: 35, MessageThreadID: 20, IsTopicMessage: true, Date: now.Unix(), Chat: botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Forum", IsForum: true}, From: &botapi.User{ID: 42, FirstName: "Alice"}, Text: "topic msg"}})
	code, _ = callToolJSON(t, bs.Service(), "message.delete", map[string]any{"sessionID": "-1001234567890", "messageIDs": []string{"35"}})
	if code != http.StatusOK {
		t.Fatalf("M12 delete topic reply 35 = %d", code)
	}
	_, topicResp := callToolJSON(t, bs.Service(), "topic.list", map[string]any{"sessionID": "-1001234567890"})
	if !strings.Contains(string(topicResp.Data), `"replyCount":0`) || strings.Contains(string(topicResp.Data), `"topic msg"`) {
		t.Fatalf("M12 topic.list stale after delete: %s", string(topicResp.Data))
	}

	// --- M10: auth_expired blocks uncached GET /files/* with 503 and 0 getFile calls ---
	_, uncachedAsset, _ := mediaMgr.Register(ctx, media.RegisterInput{SourceKey: "bot:m10_svc", Kind: model.MediaTypeImage, BotFileID: "f1", Ext: "jpg", SizeBytes: 4})
	bs.setState(contract.ConnectionStateAuthExpired, "revoked", time.Time{})
	rec := httptest.NewRecorder()
	bs.Service().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+uncachedAsset.FileID+".jpg", nil))
	mu.Lock()
	gfCalls := getFileCalls
	mu.Unlock()
	if rec.Code != http.StatusServiceUnavailable || gfCalls != 0 {
		t.Fatalf("M10 auth_expired GET /files = (%d, getFileCalls=%d), want (503, 0)", rec.Code, gfCalls)
	}
}

func TestM11BackgroundFloodWaitThreshold(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_M11_BG"

	chID := id.NewTypeID("ch")
	mux := http.NewServeMux()
	mux.HandleFunc("/api/channel", func(w http.ResponseWriter, r *http.Request) {
		channelhttp.Write(w, r, model.Registration{
			ChannelID:                chID,
			HeartbeatIntervalSeconds: 30,
			HeartbeatTimeoutSeconds:  90,
		}, nil)
	})
	mux.HandleFunc("/api/channel/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		channelhttp.Write(w, r, model.HeartbeatResponse{Alive: true}, nil)
	})
	mux.HandleFunc("/api/channel/events", func(w http.ResponseWriter, r *http.Request) {
		var req model.EventsReq
		_ = json.UnmarshalRead(r.Body, &req)
		results := make([]model.EventResult, len(req.Events))
		for i := range results {
			results[i] = model.EventResult{Notification: "accepted"}
		}
		channelhttp.Write(w, r, map[string]any{"events": results}, nil)
	})
	mux.HandleFunc("/api/channel/tunnel", func(w http.ResponseWriter, r *http.Request) {
		sess, err := tunnel.Upgrade(w, r)
		if err != nil {
			return
		}
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = sess.Serve(srv) }()
		<-sess.Done()
		_ = srv.Close()
	})
	morningSrv := httptest.NewServer(mux)
	defer morningSrv.Close()

	// Return retry_after=10 on getUpdates with BackgroundFloodWaitThreshold=2s -> must enter flood_wait with floodWaitUntil!
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":10}}`))
		}
	}))
	defer tgSrv.Close()

	dir := t.TempDir()
	st, _ := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
	defer func() { _ = st.Close() }()
	client, _ := botapi.NewClient(token, botapi.WithBaseURL(tgSrv.URL))
	defer client.Close()
	mediaMgr, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(dir, "media")})

	bs, err := NewBotService(BotServiceOptions{
		AccountID:                    "bot:7123456",
		BoundTGID:                    7123456,
		MorningURL:                   morningSrv.URL,
		MorningKey:                   "k",
		Store:                        st,
		Media:                        mediaMgr,
		BotClient:                    client,
		Logger:                       zerolog.Nop(),
		BackgroundFloodWaitThreshold: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = bs.Service().Run(ctx) }()
	go func() { defer wg.Done(); _ = bs.RunPoller(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	var enteredFlood bool
	var until time.Time
	for time.Now().Before(deadline) {
		state, _, fu, _, _ := bs.StateSnapshot()
		if state == contract.ConnectionStateFloodWait && !fu.IsZero() {
			enteredFlood = true
			until = fu
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel()
	wg.Wait()

	if !enteredFlood || until.IsZero() {
		t.Fatalf("M11 background >threshold flood_wait did not enter flood_wait with floodWaitUntil")
	}
}

func TestM2AtomicTopicAndReactionRollbackOnReplay(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_M2_ATOMIC"

	var (
		mu     sync.Mutex
		events []model.Event
	)
	chID := id.NewTypeID("ch")
	mux := http.NewServeMux()
	mux.HandleFunc("/api/channel", func(w http.ResponseWriter, r *http.Request) {
		channelhttp.Write(w, r, model.Registration{ChannelID: chID, HeartbeatIntervalSeconds: 30, HeartbeatTimeoutSeconds: 90}, nil)
	})
	mux.HandleFunc("/api/channel/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		channelhttp.Write(w, r, model.HeartbeatResponse{Alive: true}, nil)
	})
	mux.HandleFunc("/api/channel/events", func(w http.ResponseWriter, r *http.Request) {
		var req model.EventsReq
		_ = json.UnmarshalRead(r.Body, &req)
		mu.Lock()
		events = append(events, req.Events...)
		mu.Unlock()
		results := make([]model.EventResult, len(req.Events))
		for i := range results {
			results[i] = model.EventResult{Notification: "accepted"}
		}
		channelhttp.Write(w, r, map[string]any{"events": results}, nil)
	})
	mux.HandleFunc("/api/channel/tunnel", func(w http.ResponseWriter, r *http.Request) {
		sess, err := tunnel.Upgrade(w, r)
		if err != nil {
			return
		}
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = sess.Serve(srv) }()
		<-sess.Done()
		_ = srv.Close()
	})
	morningSrv := httptest.NewServer(mux)
	defer morningSrv.Close()

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		}
	}))
	defer tgSrv.Close()

	dir := t.TempDir()
	st, _ := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
	defer func() { _ = st.Close() }()
	client, _ := botapi.NewClient(token, botapi.WithBaseURL(tgSrv.URL))
	defer client.Close()
	mediaMgr, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(dir, "media")})

	now := time.Now().UTC()
	bs, err := NewBotService(BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
		MorningURL: morningSrv.URL,
		MorningKey: "k",
		Store:      st,
		Media:      mediaMgr,
		BotClient:  client,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- bs.Service().Run(runCtx) }()

	// Wait for online tunnel.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if bs.Service().State().Phase == "online" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = bs.Bootstrap(runCtx)

	// Setup topic:20 and message 19.
	if err := bs.ProcessUpdate(runCtx, &botapi.Update{
		UpdateID: 102,
		Message: &botapi.Message{
			MessageID: 19, Date: now.Unix(),
			Chat: botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Forum", IsForum: true},
			From: &botapi.User{ID: 42, FirstName: "Alice"},
			Text: "base msg 19",
		},
	}); err != nil {
		t.Fatalf("seed msg 19: %v", err)
	}
	if err := bs.ProcessUpdate(runCtx, &botapi.Update{
		UpdateID: 103,
		Message: &botapi.Message{
			MessageID: 20, MessageThreadID: 20, IsTopicMessage: true, Date: now.Unix(),
			Chat:              botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Forum", IsForum: true},
			From:              &botapi.User{ID: 42, FirstName: "Alice"},
			ForumTopicCreated: &botapi.ForumTopicCreated{Name: "Topic20"},
		},
	}); err != nil {
		t.Fatalf("seed topic 20: %v", err)
	}

	// --- Part A: Topics write fails on update 104 -> entire tx rolls back, replay recovers replyCount=1 & emits message.created once! ---
	if _, err := st.DB().ExecContext(runCtx, `
		CREATE TRIGGER fail_topic_update BEFORE UPDATE ON topics
		BEGIN SELECT RAISE(ABORT, 'simulated topic update failure'); END;
	`); err != nil {
		t.Fatalf("create topic trigger: %v", err)
	}
	replyUpd := &botapi.Update{
		UpdateID: 104,
		Message: &botapi.Message{
			MessageID: 35, MessageThreadID: 20, IsTopicMessage: true, Date: now.Unix(),
			Chat: botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Forum", IsForum: true},
			From: &botapi.User{ID: 42, FirstName: "Alice"},
			Text: "topic reply 35",
		},
	}
	if err := bs.ProcessUpdate(runCtx, replyUpd); err == nil {
		t.Fatalf("expected topic update failure on update 104")
	}
	// Message 35 MUST NOT exist after rollback and watermark stays 103.
	if _, exists, _ := st.GetMessage(runCtx, "-1001234567890", 35); exists {
		t.Fatalf("M2 atomic rollback failed: message 35 persisted despite topic update failure")
	}
	if ss, _ := st.GetSyncState(runCtx); ss.BotLastUpdateID != 103 {
		t.Fatalf("watermark = %d, want 103", ss.BotLastUpdateID)
	}

	_, _ = st.DB().ExecContext(runCtx, `DROP TRIGGER fail_topic_update`)
	if err := bs.ProcessUpdate(runCtx, replyUpd); err != nil {
		t.Fatalf("replay update 104 after recovery: %v", err)
	}
	topic, ok, _ := st.GetTopic(runCtx, "-1001234567890", "topic:20")
	if !ok || topic.ReplyCount != 1 || !strings.Contains(topic.LastReplyPreview, "topic reply 35") {
		t.Fatalf("M2 replayed topic = (%+v, %v), want replyCount=1 and preview containing 'topic reply 35'", topic, ok)
	}

	// Count message.created events for msg 35 -> MUST be exactly 1!
	bs.FlushEvents(runCtx)
	mu.Lock()
	created35 := 0
	for _, ev := range events {
		if ev.Type == "message.created" && strings.Contains(string(ev.Data), `"id":"35"`) {
			created35++
		}
	}
	mu.Unlock()
	if created35 != 1 {
		t.Fatalf("M2 message.created count for msg 35 = %d, want 1", created35)
	}

	// --- Part B: sync_state fails on reaction update 105 -> reaction rolls back, replay gives count=1 (never 2)! ---
	if _, err := st.DB().ExecContext(runCtx, `
		CREATE TRIGGER fail_sync_state BEFORE UPDATE ON sync_state
		BEGIN SELECT RAISE(ABORT, 'simulated sync_state failure'); END;
	`); err != nil {
		t.Fatalf("create sync_state trigger: %v", err)
	}
	reactUpd := &botapi.Update{
		UpdateID: 105,
		MessageReaction: &botapi.MessageReactionUpdated{
			Chat:        botapi.Chat{ID: -1001234567890, Type: "supergroup"},
			MessageID:   19,
			User:        &botapi.User{ID: 42, FirstName: "Alice"},
			Date:        now.Unix(),
			NewReaction: []botapi.ReactionType{{Type: "emoji", Emoji: "👍"}},
		},
	}
	if err := bs.ProcessUpdate(runCtx, reactUpd); err == nil {
		t.Fatalf("expected sync_state failure on reaction update 105")
	}
	_, _ = st.DB().ExecContext(runCtx, `DROP TRIGGER fail_sync_state`)
	if err := bs.ProcessUpdate(runCtx, reactUpd); err != nil {
		t.Fatalf("replay reaction update 105: %v", err)
	}
	rec19, ok, _ := st.GetMessage(runCtx, "-1001234567890", 19)
	if !ok {
		t.Fatalf("msg 19 missing")
	}
	var env contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(rec19.PayloadJSON), &env)
	if env.Telegram == nil || len(env.Telegram.Reactions) != 1 || env.Telegram.Reactions[0].Count != 1 {
		t.Fatalf("M2 reaction after replay = %+v, want single reaction with count=1", env.Telegram)
	}

	// Flush all pending batched events after recovery before shutting down the tunnel.
	bs.FlushEvents(runCtx)

	cancel()
	<-runDone
}

func TestM6PendingEventsExceed200DrainsInChunksAfterRecovery(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_M6_200"

	var (
		mu            sync.Mutex
		failEvents    atomic.Bool
		deliveredMsgs = make(map[string]int)
		maxBatchSeen  int
	)

	chID := id.NewTypeID("ch")
	mux := http.NewServeMux()
	mux.HandleFunc("/api/channel", func(w http.ResponseWriter, r *http.Request) {
		channelhttp.Write(w, r, model.Registration{ChannelID: chID, HeartbeatIntervalSeconds: 30, HeartbeatTimeoutSeconds: 90}, nil)
	})
	mux.HandleFunc("/api/channel/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		channelhttp.Write(w, r, model.HeartbeatResponse{Alive: true}, nil)
	})
	mux.HandleFunc("/api/channel/events", func(w http.ResponseWriter, r *http.Request) {
		if failEvents.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"common.unavailable","message":"temporarily down"}`))
			return
		}
		var req model.EventsReq
		_ = json.UnmarshalRead(r.Body, &req)
		mu.Lock()
		if len(req.Events) > maxBatchSeen {
			maxBatchSeen = len(req.Events)
		}
		for _, ev := range req.Events {
			if ev.Type == "message.created" {
				var m model.Message
				_ = json.Unmarshal(ev.Data, &m)
				deliveredMsgs[m.ID]++
			}
		}
		mu.Unlock()
		results := make([]model.EventResult, len(req.Events))
		for i := range results {
			results[i] = model.EventResult{Notification: "accepted"}
		}
		channelhttp.Write(w, r, map[string]any{"events": results}, nil)
	})
	mux.HandleFunc("/api/channel/tunnel", func(w http.ResponseWriter, r *http.Request) {
		sess, err := tunnel.Upgrade(w, r)
		if err != nil {
			return
		}
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = sess.Serve(srv) }()
		<-sess.Done()
		_ = srv.Close()
	})
	morningSrv := httptest.NewServer(mux)
	defer morningSrv.Close()

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		}
	}))
	defer tgSrv.Close()

	dir := t.TempDir()
	st, _ := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
	defer func() { _ = st.Close() }()
	client, _ := botapi.NewClient(token, botapi.WithBaseURL(tgSrv.URL))
	defer client.Close()
	mediaMgr, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(dir, "media")})

	now := time.Now().UTC()
	bs, err := NewBotService(BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
		MorningURL: morningSrv.URL,
		MorningKey: "k",
		Store:      st,
		Media:      mediaMgr,
		BotClient:  client,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- bs.Service().Run(runCtx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if bs.Service().State().Phase == "online" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = bs.Bootstrap(runCtx)

	// Deliver initial msg 1 successfully.
	_ = bs.ProcessUpdate(runCtx, &botapi.Update{
		UpdateID: 1,
		Message:  &botapi.Message{MessageID: 1, Date: now.Unix(), Chat: botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"}, From: &botapi.User{ID: 42, FirstName: "Alice"}, Text: "msg 1"},
	})

	// Simulate 220 consecutive 503 responses (> 200 SDK batch cap AND > 1 MiB encoded JSON payload).
	longText := strings.Repeat("春风", 1000)
	failEvents.Store(true)
	for i := int64(2); i <= 221; i++ {
		if err := bs.ProcessUpdate(runCtx, &botapi.Update{
			UpdateID: i,
			Message:  &botapi.Message{MessageID: i, Date: now.Unix(), Chat: botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"}, From: &botapi.User{ID: 42, FirstName: "Alice"}, Text: fmt.Sprintf("%s #%d", longText, i)},
		}); err != nil {
			t.Fatalf("ProcessUpdate %d: %v", i, err)
		}
	}

	// Recover /api/channel/events to 200 and deliver 5 more live messages (222..226).
	failEvents.Store(false)
	for i := int64(222); i <= 226; i++ {
		if err := bs.ProcessUpdate(runCtx, &botapi.Update{
			UpdateID: i,
			Message:  &botapi.Message{MessageID: i, Date: now.Unix(), Chat: botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"}, From: &botapi.User{ID: 42, FirstName: "Alice"}, Text: fmt.Sprintf("live %d", i)},
		}); err != nil {
			t.Fatalf("ProcessUpdate %d: %v", i, err)
		}
	}

	// Flush all pending batched events after recovery before shutting down the tunnel.
	bs.FlushEvents(runCtx)

	cancel()
	<-runDone

	mu.Lock()
	defer mu.Unlock()
	if maxBatchSeen > 200 {
		t.Fatalf("M6 exceeded SDK 200-event batch cap: saw %d", maxBatchSeen)
	}
	if len(deliveredMsgs) != 226 {
		t.Fatalf("M6 delivered %d unique message.created events, want all 226", len(deliveredMsgs))
	}
}

func TestM9ConfirmedIDsPreservedWhenLocalSQLitePersistFails(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_M9_DBFAIL"

	var sendSeq atomic.Int64
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var req botapi.SendMessageRequest
			_ = json.UnmarshalRead(r.Body, &req)
			idNum := int64(155)
			if sendSeq.Add(1)%2 == 0 {
				idNum = 156
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{"ok":true,"result":{"message_id":%d,"date":1700000100,"chat":{"id":42,"type":"private"},"text":%q}}`, idNum, req.Text)))
		case strings.HasSuffix(r.URL.Path, "/sendMediaGroup"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"message_id":921,"date":1700000200,"chat":{"id":42,"type":"private"},"media_group_id":"alb9","caption":"a"},{"message_id":922,"date":1700000200,"chat":{"id":42,"type":"private"},"media_group_id":"alb9"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tgSrv.Close()

	dir := t.TempDir()
	ctx := context.Background()
	st, _ := store.Open(ctx, filepath.Join(dir, "telegram.db"))
	defer func() { _ = st.Close() }()
	client, _ := botapi.NewClient(token, botapi.WithBaseURL(tgSrv.URL))
	defer client.Close()
	mediaMgr, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(dir, "media")})

	bs, err := NewBotService(BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
		MorningURL: "http://127.0.0.1:1",
		Store:      st,
		Media:      mediaMgr,
		BotClient:  client,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	_ = bs.Bootstrap(ctx)

	// Force SQLite to reject msg_id 156 (second text block) and msg_id 922 (second album item).
	if _, err := st.DB().ExecContext(ctx, `
		CREATE TRIGGER fail_msg_156_922 BEFORE INSERT ON messages
		WHEN NEW.msg_id IN (156, 922)
		BEGIN SELECT RAISE(ABORT, 'simulated sqlite write failure'); END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	// 1. Two text blocks: Telegram confirms 155 and 156; SQLite rejects 156 -> JSON 500 MUST return BOTH 155 and 156!
	code, resp := callToolJSON(t, bs.Service(), model.ToolMessageSend, model.SendRequest{
		SessionID: "42",
		Contents: []model.SendContent{
			{Type: model.MessageTypeText, Content: "first"},
			{Type: model.MessageTypeText, Content: "second"},
		},
	})
	if code != http.StatusInternalServerError || !strings.Contains(string(resp.Data), `"id":"155"`) || !strings.Contains(string(resp.Data), `"id":"156"`) {
		t.Fatalf("M9 text DB-fail JSON = (%d, %s), want 500 with both confirmed IDs 155 and 156", code, string(resp.Data))
	}

	// 2. Two-photo album: Telegram confirms 921 and 922; SQLite rejects 922 -> JSON and SSE MUST preserve 921 & ["921","922"]!
	img1Ref, img1Asset, _ := mediaMgr.Register(ctx, media.RegisterInput{SourceKey: "local:m9_1", Kind: model.MediaTypeImage, Ext: "jpg", MIMEType: "image/jpeg"})
	img2Ref, img2Asset, _ := mediaMgr.Register(ctx, media.RegisterInput{SourceKey: "local:m9_2", Kind: model.MediaTypeImage, Ext: "jpg", MIMEType: "image/jpeg"})
	p1 := filepath.Join(mediaMgr.MediaDir(), img1Asset.FileID+".jpg")
	p2 := filepath.Join(mediaMgr.MediaDir(), img2Asset.FileID+".jpg")
	_ = writeBytes(p1, []byte("img1"))
	_ = writeBytes(p2, []byte("img2"))
	_ = st.MarkMediaCached(ctx, img1Asset.FileID, p1, 4, "h1", "image/jpeg", "jpg", time.Now().UnixMilli())
	_ = st.MarkMediaCached(ctx, img2Asset.FileID, p2, 4, "h2", "image/jpeg", "jpg", time.Now().UnixMilli())

	albumReq := model.SendRequest{
		SessionID: "42",
		Contents: []model.SendContent{{
			Type:    model.MessageTypeImage,
			Content: "album",
			Media: []model.SendMedia{
				{URL: img1Ref, Type: model.MediaTypeImage, Name: "1.jpg", MIMEType: "image/jpeg", Size: 4},
				{URL: img2Ref, Type: model.MediaTypeImage, Name: "2.jpg", MIMEType: "image/jpeg", Size: 4},
			},
		}},
	}
	code, albumResp := callToolJSON(t, bs.Service(), model.ToolMessageSend, albumReq)
	if code != http.StatusInternalServerError || !strings.Contains(string(albumResp.Data), `"id":"921"`) || !strings.Contains(string(albumResp.Data), `"albumMessageIDs":["921","922"]`) {
		t.Fatalf("M9 album DB-fail JSON = (%d, %s), want 500 with slot 921 and albumMessageIDs [921,922]", code, string(albumResp.Data))
	}

	// Verify SSE streaming failure also carries confirmed album IDs [921, 922].
	streamBody, _ := json.Marshal(map[string]any{
		"callID":    id.NewTypeID("call"),
		"name":      model.ToolMessageSend,
		"arguments": albumReq,
		"stream":    true,
	})
	sReq := httptest.NewRequest(http.MethodPost, "/call", bytes.NewReader(streamBody))
	sReq.Header.Set("Content-Type", "application/json")
	sRec := httptest.NewRecorder()
	bs.Service().ServeHTTP(sRec, sReq)
	bodyStr := sRec.Body.String()
	if !strings.Contains(bodyStr, `"id":"921"`) || !strings.Contains(bodyStr, `"albumMessageIDs":["921","922"]`) {
		t.Fatalf("M9 album DB-fail SSE missing confirmed IDs:\n%s", bodyStr)
	}
}

// M5: Bot forum receiving a General message and deleting it MUST NOT expose internal "topic:1"
// in topic.list; General MUST appear with subsessionID: "" and anchorMessageID: "1".
func TestBotForumTopicListHidesInternalTopic1AfterGeneralDeleteM5(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_M5_TOPIC1"

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case strings.HasSuffix(r.URL.Path, "/deleteMessage"), strings.HasSuffix(r.URL.Path, "/deleteMessages"):
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tgSrv.Close()

	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(dir, "bot-m5.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	client, err := botapi.NewClient(token, botapi.WithBaseURL(tgSrv.URL))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	mediaMgr, err := media.NewManager(media.Options{
		Store:    st,
		MediaDir: filepath.Join(dir, "media"),
		Fetcher:  &media.BotAPIFetcher{Client: client},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	now := time.Date(2026, 12, 28, 17, 40, 0, 0, time.UTC)
	bs, err := NewBotService(BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
		MorningURL: "http://127.0.0.1:1",
		Store:      st,
		Media:      mediaMgr,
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

	const forumChatID int64 = -1009975001
	const forumSessionID = "-1009975001"
	if err := bs.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 1,
		Message: &botapi.Message{
			MessageID: 36,
			Date:      now.Unix(),
			Chat:      botapi.Chat{ID: forumChatID, Type: "supergroup", Title: "Bot Forum", IsForum: true},
			From:      &botapi.User{ID: 42, FirstName: "Alice"},
			Text:      "general msg 36",
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate(36): %v", err)
	}

	code, delResp := callToolJSON(t, bs.Service(), "message.delete", map[string]any{
		"sessionID":  forumSessionID,
		"messageIDs": []string{"36"},
	})
	if code != http.StatusOK {
		t.Fatalf("message.delete(36) = (%d, %s), want 200", code, string(delResp.Data))
	}

	code, listResp := callToolJSON(t, bs.Service(), "topic.list", map[string]any{
		"sessionID": forumSessionID,
	})
	if code != http.StatusOK {
		t.Fatalf("topic.list = (%d, %s), want 200", code, string(listResp.Data))
	}
	var parsed struct {
		Items []struct {
			SubsessionID    string `json:"subsessionID"`
			AnchorMessageID string `json:"anchorMessageID"`
			Title           string `json:"title"`
		} `json:"items"`
	}
	if err := json.Unmarshal(listResp.Data, &parsed); err != nil {
		t.Fatalf("unmarshal topic.list: %v (%s)", err, string(listResp.Data))
	}
	var sawGeneral bool
	for _, it := range parsed.Items {
		if it.SubsessionID == store.GeneralTopicSubsessionID {
			t.Fatalf("M5: Bot topic.list leaked internal topic:1: %+v", it)
		}
		if it.AnchorMessageID == "1" {
			sawGeneral = true
			if it.SubsessionID != "" {
				t.Fatalf("M5: General item subsessionID = %q, want empty string", it.SubsessionID)
			}
		}
	}
	if !sawGeneral {
		t.Fatalf("M5: General item missing from Bot topic.list: %+v", parsed.Items)
	}
}
