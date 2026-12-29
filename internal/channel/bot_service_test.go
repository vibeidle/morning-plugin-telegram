package channel

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

type stubUIProvider struct {
	fileID string
	body   string
}

func (s *stubUIProvider) Manifest() model.UIManifest {
	return model.UIManifest{
		BuiltinView: "conversation",
		UI: &model.CustomUI{
			Document: "media://" + s.fileID + ".html",
			SHA256:   strings.Repeat("0", 64),
			Bridge:   1,
			Header:   model.CustomUIHeaderView,
		},
	}
}

func (s *stubUIProvider) ServeFile(w http.ResponseWriter, _ *http.Request, fileID string) bool {
	if fileID != s.fileID {
		return false
	}
	w.Header().Set("Content-Type", "text/html")
	_, _ = w.Write([]byte(s.body))
	return true
}

func (s *stubUIProvider) ResolveFile(fileID string) (string, bool) {
	if fileID != s.fileID {
		return "", false
	}
	return "", true
}

type toolCallEnvelope struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Data    jsontext.Value `json:"data"`
}

func callToolJSON(t *testing.T, svc http.Handler, name string, args any) (int, toolCallEnvelope) {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	body, err := json.Marshal(map[string]any{
		"callID":    id.NewTypeID("call"),
		"name":      name,
		"arguments": jsontext.Value(rawArgs),
		"stream":    false,
	})
	if err != nil {
		t.Fatalf("marshal call: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/call", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)

	var resp toolCallEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal tool response (%d): %v\nbody=%s", rec.Code, err, rec.Body.String())
	}
	return rec.Code, resp
}

func TestBotServiceToolsUIProviderR6AndUnregistered404(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_CHAN_TEST"

	var (
		mu           sync.Mutex
		answeredCB   string
		albumCount   int
		deletedIDs   []int64
		reactedEmoji string
		editedText   string
	)

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot","can_read_all_group_messages":true}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"command":"status","description":"Check status"}]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case strings.HasSuffix(r.URL.Path, "/answerCallbackQuery"):
			var req botapi.AnswerCallbackQueryRequest
			_ = json.UnmarshalRead(r.Body, &req)
			mu.Lock()
			answeredCB = req.CallbackQueryID
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":500,"date":1700000100,"chat":{"id":42,"type":"private"},"text":"sent hi"}}`))
		case strings.HasSuffix(r.URL.Path, "/sendMediaGroup"):
			_ = r.ParseMultipartForm(4 << 20)
			var m []map[string]any
			_ = json.Unmarshal([]byte(r.FormValue("media")), &m)
			mu.Lock()
			albumCount = len(m)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"message_id":601,"date":1700000200,"chat":{"id":42,"type":"private"},"media_group_id":"alb1","caption":"album cap"},{"message_id":602,"date":1700000200,"chat":{"id":42,"type":"private"},"media_group_id":"alb1"}]}`))
		case strings.HasSuffix(r.URL.Path, "/editMessageText"):
			var req botapi.EditMessageTextRequest
			_ = json.UnmarshalRead(r.Body, &req)
			mu.Lock()
			editedText = req.Text
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":500,"date":1700000100,"edit_date":1700000110,"chat":{"id":42,"type":"private"},"text":"` + req.Text + `"}}`))
		case strings.HasSuffix(r.URL.Path, "/deleteMessage"):
			var req map[string]int64
			_ = json.UnmarshalRead(r.Body, &req)
			mu.Lock()
			deletedIDs = append(deletedIDs, req["message_id"])
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/setMessageReaction"):
			var req botapi.SetMessageReactionRequest
			_ = json.UnmarshalRead(r.Body, &req)
			mu.Lock()
			if len(req.Reaction) > 0 {
				reactedEmoji = req.Reaction[0].Emoji
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tgSrv.Close()

	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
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

	uiFileID := id.NewTypeID("file")
	uiProv := &stubUIProvider{fileID: uiFileID, body: "<html>telegram-ui</html>"}

	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	bs, err := NewBotService(BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
		Label:      "Ops Bot",
		MorningURL: "http://127.0.0.1:1",
		StateDir:   filepath.Join(dir, "state"),
		Store:      st,
		Media:      mediaMgr,
		BotClient:  client,
		UIProvider: uiProv,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	ctx := context.Background()
	if err := bs.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	// 1. GET /tools must include Bot t2 + Wave 1 unprefixed tools and NEVER include sync.pull/folder.list/callback.click.
	toolsReq := httptest.NewRequest(http.MethodGet, "/tools", nil)
	toolsRec := httptest.NewRecorder()
	bs.Service().ServeHTTP(toolsRec, toolsReq)
	if toolsRec.Code != http.StatusOK {
		t.Fatalf("GET /tools status = %d", toolsRec.Code)
	}
	var toolsResp struct {
		Data struct {
			Items []model.ToolSpec `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(toolsRec.Body.Bytes(), &toolsResp); err != nil {
		t.Fatalf("decode /tools: %v", err)
	}
	toolSet := make(map[string]bool)
	for _, spec := range toolsResp.Data.Items {
		toolSet[spec.Name] = true
	}
	for _, want := range []string{
		"channel.info", "session.list", "session.get", "subsession.get",
		"message.list", "message.get", "message.search", "message.send", "file.resolve",
		"account.health", "message.edit", "message.delete", "message.react", "topic.list",
	} {
		if !toolSet[want] {
			t.Fatalf("missing required Bot tool %q in /tools", want)
		}
	}
	for _, forbidden := range []string{"sync.pull", "folder.list", "callback.click", "telegram.message.edit"} {
		if toolSet[forbidden] {
			t.Fatalf("forbidden tool %q appeared in Bot /tools", forbidden)
		}
		code, resp := callToolJSON(t, bs.Service(), forbidden, map[string]any{})
		if code != http.StatusNotFound || resp.Code != "channel.tool_not_found" {
			t.Fatalf("calling forbidden %q = (%d, %q), want (404, channel.tool_not_found)", forbidden, code, resp.Code)
		}
	}

	// 2. CallbackQuery auto-answers immediately.
	if err := bs.ProcessUpdate(ctx, &botapi.Update{
		UpdateID:      1,
		CallbackQuery: &botapi.CallbackQuery{ID: "cb_999", From: botapi.User{ID: 42, FirstName: "Alice"}},
	}); err != nil {
		t.Fatalf("ProcessUpdate callback: %v", err)
	}
	mu.Lock()
	gotCB := answeredCB
	mu.Unlock()
	if gotCB != "cb_999" {
		t.Fatalf("answered callback = %q, want cb_999", gotCB)
	}

	// 3. Ingest message + forum topic -> query via session.list, topic.list, message.list, message.search, account.health.
	if err := bs.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 2,
		Message: &botapi.Message{
			MessageID: 10,
			Date:      now.Add(-time.Minute).Unix(),
			Chat:      botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"},
			From:      &botapi.User{ID: 42, FirstName: "Alice"},
			Text:      "hello morning telegram",
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate dm: %v", err)
	}
	if err := bs.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 3,
		Message: &botapi.Message{
			MessageID:         20,
			MessageThreadID:   20,
			IsTopicMessage:    true,
			Date:              now.Unix(),
			Chat:              botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Dev Forum", IsForum: true},
			From:              &botapi.User{ID: 42, FirstName: "Alice"},
			ForumTopicCreated: &botapi.ForumTopicCreated{Name: "Backend"},
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate forum topic: %v", err)
	}

	code, resp := callToolJSON(t, bs.Service(), "topic.list", map[string]any{"sessionID": "-1001234567890"})
	if code != http.StatusOK || !strings.Contains(string(resp.Data), `"Backend"`) {
		t.Fatalf("topic.list = (%d, %+v)", code, resp)
	}

	// Verify standard read tools: session.list (+ FilterHash tamper), session.get, subsession.get, message.list, message.get, message.search.
	code, resp = callToolJSON(t, bs.Service(), model.ToolSessionList, map[string]any{"limit": 1})
	if code != http.StatusOK {
		t.Fatalf("session.list(limit=1) = (%d, %+v)", code, resp)
	}
	var sp model.SessionPage
	if err := json.Unmarshal(resp.Data, &sp); err != nil || len(sp.Items) != 1 || !sp.Pagination.HasMoreAfter || sp.Pagination.AfterCursor == "" {
		t.Fatalf("session.list page 1 = (%+v, %v)", sp, err)
	}
	// Reusing unfiltered cursor with filter.contactID MUST fail with 400.
	code, _ = callToolJSON(t, bs.Service(), model.ToolSessionList, map[string]any{
		"after":  sp.Pagination.AfterCursor,
		"limit":  1,
		"filter": map[string]any{"contactID": "42"},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("session.list filter_hash tamper = %d, want 400", code)
	}
	code, resp = callToolJSON(t, bs.Service(), model.ToolSessionGet, map[string]any{"sessionID": "42"})
	if code != http.StatusOK || !strings.Contains(string(resp.Data), `"Alice"`) {
		t.Fatalf("session.get(42) = (%d, %+v)", code, resp)
	}
	code, resp = callToolJSON(t, bs.Service(), model.ToolSubsessionGet, map[string]any{"sessionID": "-1001234567890", "subsessionID": "topic:20"})
	if code != http.StatusOK || !strings.Contains(string(resp.Data), `"Backend"`) {
		t.Fatalf("subsession.get(topic:20) = (%d, %+v)", code, resp)
	}
	code, resp = callToolJSON(t, bs.Service(), model.ToolMessageList, map[string]any{"sessionID": "42", "limit": 20})
	if code != http.StatusOK || !strings.Contains(string(resp.Data), `"hello morning telegram"`) {
		t.Fatalf("message.list(42) = (%d, %+v)", code, resp)
	}
	code, resp = callToolJSON(t, bs.Service(), model.ToolMessageGet, map[string]any{"sessionID": "42", "messageID": "10"})
	if code != http.StatusOK || !strings.Contains(string(resp.Data), `"hello morning telegram"`) {
		t.Fatalf("message.get(42, 10) = (%d, %+v)", code, resp)
	}
	code, resp = callToolJSON(t, bs.Service(), model.ToolMessageSearch, map[string]any{"keyword": "telegram"})
	if code != http.StatusOK || !strings.Contains(string(resp.Data), `"hello morning telegram"`) {
		t.Fatalf("message.search(telegram) = (%d, %+v)", code, resp)
	}

	code, resp = callToolJSON(t, bs.Service(), "account.health", map[string]any{})
	if code != http.StatusOK || !strings.Contains(string(resp.Data), `"bot_api"`) {
		t.Fatalf("account.health = (%d, %+v)", code, resp)
	}

	// 4. message.send R6 album > 10 returns 400 invalid_argument (never slices).
	eleven := make([]model.SendMedia, 11)
	for i := range eleven {
		eleven[i] = model.SendMedia{URL: "media://" + id.NewTypeID("file") + ".jpg", Type: model.MediaTypeImage}
	}
	code, resp = callToolJSON(t, bs.Service(), model.ToolMessageSend, model.SendRequest{
		SessionID: "42",
		Contents:  []model.SendContent{{Type: model.MessageTypeImage, Media: eleven}},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("send >10 album = (%d, %+v), want 400", code, resp)
	}

	// 5. message.send R6 album of 2 cached files -> SendResult.Messages has 1 item + Data.telegram.albumMessageIDs has 2 IDs.
	img1Ref, img1Asset, _ := mediaMgr.Register(ctx, media.RegisterInput{SourceKey: "local:a1", Kind: model.MediaTypeImage, Ext: "jpg", MIMEType: "image/jpeg"})
	img2Ref, img2Asset, _ := mediaMgr.Register(ctx, media.RegisterInput{SourceKey: "local:a2", Kind: model.MediaTypeImage, Ext: "jpg", MIMEType: "image/jpeg"})
	p1 := filepath.Join(mediaMgr.MediaDir(), img1Asset.FileID+".jpg")
	p2 := filepath.Join(mediaMgr.MediaDir(), img2Asset.FileID+".jpg")
	_ = writeBytes(p1, []byte("img1"))
	_ = writeBytes(p2, []byte("img2"))
	_ = st.MarkMediaCached(ctx, img1Asset.FileID, p1, 4, "h1", "image/jpeg", "jpg", now.UnixMilli())
	_ = st.MarkMediaCached(ctx, img2Asset.FileID, p2, 4, "h2", "image/jpeg", "jpg", now.UnixMilli())

	code, resp = callToolJSON(t, bs.Service(), model.ToolMessageSend, model.SendRequest{
		SessionID: "42",
		Contents: []model.SendContent{{
			Type:    model.MessageTypeImage,
			Content: "album cap",
			Media: []model.SendMedia{
				{URL: img1Ref, Type: model.MediaTypeImage, Name: "1.jpg", MIMEType: "image/jpeg", Size: 4},
				{URL: img2Ref, Type: model.MediaTypeImage, Name: "2.jpg", MIMEType: "image/jpeg", Size: 4},
			},
		}},
	})
	if code != http.StatusOK {
		t.Fatalf("send 2-item album = (%d, %+v)", code, resp)
	}
	var sendRes model.SendResult
	_ = json.Unmarshal(resp.Data, &sendRes)
	if len(sendRes.Messages) != 1 || sendRes.Messages[0].ID != "601" || albumCount != 2 {
		t.Fatalf("R6 album sendRes = %+v, albumCount=%d", sendRes, albumCount)
	}
	if !strings.Contains(string(sendRes.Data), `"albumMessageIDs":["601","602"]`) {
		t.Fatalf("R6 albumMessageIDs missing in Data: %s", string(sendRes.Data))
	}

	// 6. message.edit, message.react, message.delete.
	code, _ = callToolJSON(t, bs.Service(), "message.edit", map[string]any{"sessionID": "42", "messageID": "500", "content": "new text"})
	if code != http.StatusOK || editedText != "new text" {
		t.Fatalf("message.edit = (%d, %q)", code, editedText)
	}
	code, _ = callToolJSON(t, bs.Service(), "message.react", map[string]any{"sessionID": "42", "messageID": "500", "emoji": "🔥"})
	if code != http.StatusOK || reactedEmoji != "🔥" {
		t.Fatalf("message.react = (%d, %q)", code, reactedEmoji)
	}
	code, _ = callToolJSON(t, bs.Service(), "message.delete", map[string]any{"sessionID": "42", "messageIDs": []string{"500"}})
	if code != http.StatusOK || len(deletedIDs) != 1 || deletedIDs[0] != 500 {
		t.Fatalf("message.delete = (%d, %v)", code, deletedIDs)
	}

	// Wave 3 User-only tools (post.comments, poll.vote) MUST return 404 channel.tool_not_found on Bot accounts.
	for _, userOnlyTool := range []string{"post.comments", "poll.vote"} {
		code, resp = callToolJSON(t, bs.Service(), userOnlyTool, map[string]any{
			"sessionID": "42",
			"messageID": "500",
			"optionIds": []string{"0"},
		})
		if code != http.StatusNotFound || resp.Code != "channel.tool_not_found" {
			t.Fatalf("bot %s = (%d, %q), want (404, channel.tool_not_found)", userOnlyTool, code, resp.Code)
		}
	}

	// 7. UIProvider short-circuits /files/* and file.resolve even when account is auth_expired!
	bs.setState(contract.ConnectionStateAuthExpired, "token revoked", time.Time{})
	uiReq := httptest.NewRequest(http.MethodGet, "/files/"+uiFileID+".html", nil)
	uiRec := httptest.NewRecorder()
	bs.Service().ServeHTTP(uiRec, uiReq)
	if uiRec.Code != http.StatusOK || uiRec.Body.String() != "<html>telegram-ui</html>" {
		t.Fatalf("UIProvider /files short-circuit while auth_expired = (%d, %q)", uiRec.Code, uiRec.Body.String())
	}
	code, resp = callToolJSON(t, bs.Service(), model.ToolFileResolve, model.FileResolveRequest{
		Refs: []string{"media://" + uiFileID + ".html"},
	})
	if code != http.StatusOK || !strings.Contains(string(resp.Data), uiFileID) {
		t.Fatalf("UIProvider file.resolve while auth_expired = (%d, %+v)", code, resp)
	}

	// Write tool while auth_expired MUST return 503 channel.action_required!
	code, resp = callToolJSON(t, bs.Service(), model.ToolMessageSend, model.SendRequest{
		SessionID: "42",
		Contents:  []model.SendContent{{Type: model.MessageTypeText, Content: "blocked"}},
	})
	if code != http.StatusServiceUnavailable || resp.Code != "channel.action_required" {
		t.Fatalf("write while auth_expired = (%d, %q), want (503, channel.action_required)", code, resp.Code)
	}
}

func TestR5RealtimeWindowAndSelfIDFirstEventOrder(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_R5"

	var (
		mu             sync.Mutex
		recordedEvents []model.Event
	)

	// Minimal reverse yamux morning server capturing /api/channel/events.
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
		recordedEvents = append(recordedEvents, req.Events...)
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
	st, err := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	client, _ := botapi.NewClient(token, botapi.WithBaseURL(tgSrv.URL))
	defer client.Close()
	mediaMgr, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(dir, "media")})

	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	bs, err := NewBotService(BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
		MorningURL: morningSrv.URL,
		MorningKey: "test-key",
		StateDir:   filepath.Join(dir, "state"),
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

	// Wait for tunnel to connect.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if bs.Service().ChannelID() != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if bs.Service().ChannelID() == "" {
		t.Fatalf("tunnel did not connect")
	}
	// Give the tunnel session a brief moment to settle after registration.
	time.Sleep(50 * time.Millisecond)

	if err := bs.Bootstrap(runCtx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	// 1. Old message (> 10 minutes ago) MUST NOT emit message.created!
	_ = bs.ProcessUpdate(runCtx, &botapi.Update{
		UpdateID: 1,
		Message: &botapi.Message{
			MessageID: 1,
			Date:      now.Add(-15 * time.Minute).Unix(),
			Chat:      botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"},
			From:      &botapi.User{ID: 42, FirstName: "Alice"},
			Text:      "stale backlog",
		},
	})

	// 2. Fresh message (<= 10 minutes ago) MUST emit channel.updated(selfID) FIRST, then message.created!
	_ = bs.ProcessUpdate(runCtx, &botapi.Update{
		UpdateID: 2,
		Message: &botapi.Message{
			MessageID: 2,
			Date:      now.Add(-2 * time.Minute).Unix(),
			Chat:      botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"},
			From:      &botapi.User{ID: 42, FirstName: "Alice"},
			Text:      "fresh message",
		},
	})

	// 3. Re-ingesting the same fresh message (not inserted) MUST NOT emit duplicate message.created!
	_ = bs.ProcessUpdate(runCtx, &botapi.Update{
		UpdateID: 3,
		Message: &botapi.Message{
			MessageID: 2,
			Date:      now.Add(-2 * time.Minute).Unix(),
			Chat:      botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"},
			From:      &botapi.User{ID: 42, FirstName: "Alice"},
			Text:      "fresh message",
		},
	})

	bs.FlushEvents(runCtx)
	cancel()
	<-runDone

	mu.Lock()
	defer mu.Unlock()
	if len(recordedEvents) != 2 {
		t.Fatalf("recorded events = %d (%+v), want exactly 2 [channel.updated, message.created]", len(recordedEvents), recordedEvents)
	}
	if recordedEvents[0].Type != "channel.updated" || !strings.Contains(string(recordedEvents[0].Data), `"selfID":"7123456"`) {
		t.Fatalf("first event MUST be channel.updated with selfID, got %+v", recordedEvents[0])
	}
	if recordedEvents[1].Type != "message.created" || !strings.Contains(string(recordedEvents[1].Data), `"id":"2"`) {
		t.Fatalf("second event MUST be message.created for msg 2, got %+v", recordedEvents[1])
	}
}

func writeBytes(path string, data []byte) error {
	return os.WriteFile(path, data, 0o600)
}
