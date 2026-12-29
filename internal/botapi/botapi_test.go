package botapi

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

func TestTokenNeverLeaksInErrors(t *testing.T) {
	t.Parallel()
	const syntheticToken = "999111222:SYNTHETIC_SECRET_TOKEN_XYZ_987654"

	// 1. Network error (*url.Error with full /bot<token>/getMe URL).
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	c, err := NewClient(syntheticToken, WithBaseURL(closedURL))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	_, err = c.GetMe(context.Background())
	if err == nil {
		t.Fatalf("expected error from closed server")
	}
	if strings.Count(err.Error(), syntheticToken) != 0 {
		t.Fatalf("synthetic token leaked in network error: %s", err.Error())
	}

	// 2. API error whose description echoes the token + HTTP error + redirect error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized for /bot` + syntheticToken + `/getMe"}`))
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			http.Redirect(w, r, "https://evil.invalid/steal/bot"+syntheticToken, http.StatusFound)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("raw leak bot" + syntheticToken))
		}
	}))
	defer srv.Close()

	c2, err := NewClient(syntheticToken, WithBaseURL(srv.URL))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c2.Close()

	_, err = c2.GetMe(context.Background())
	if err == nil || KindOf(err) != ErrKindAuthExpired {
		t.Fatalf("GetMe 401 err = (%v, kind=%q), want auth_expired", err, KindOf(err))
	}
	if strings.Count(err.Error(), syntheticToken) != 0 {
		t.Fatalf("synthetic token leaked in API error: %s", err.Error())
	}

	_, err = c2.GetChat(context.Background(), 123)
	if err == nil || KindOf(err) != ErrKindRedirectBlocked {
		t.Fatalf("cross-host redirect err = (%v, kind=%q), want redirect_blocked", err, KindOf(err))
	}
	if strings.Count(err.Error(), syntheticToken) != 0 {
		t.Fatalf("synthetic token leaked in redirect error: %s", err.Error())
	}

	_, err = c2.GetWebhookInfo(context.Background())
	if err == nil {
		t.Fatalf("expected 500 error")
	}
	if strings.Count(err.Error(), syntheticToken) != 0 {
		t.Fatalf("synthetic token leaked in 500 error: %s", err.Error())
	}
}

func TestErrorClassification(t *testing.T) {
	t.Parallel()
	const token = "123456:SYNTH_CLASSIFY"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":404,"description":"Not Found"}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":409,"description":"Conflict: can't use getUpdates method while webhook is active"}`))
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 42","parameters":{"retry_after":42}}`))
		}
	}))
	defer srv.Close()

	c, err := NewClient(token, WithBaseURL(srv.URL))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	if _, err := c.GetMe(context.Background()); KindOf(err) != ErrKindAuthExpired {
		t.Fatalf("404 on getMe -> kind=%q, want auth_expired", KindOf(err))
	}
	if _, err := c.GetUpdates(context.Background(), GetUpdatesRequest{}); KindOf(err) != ErrKindWebhookConflict {
		t.Fatalf("409 on getUpdates -> kind=%q, want webhook_conflict", KindOf(err))
	}
	_, err = c.SendMessage(context.Background(), SendMessageRequest{ChatID: 1, Text: "hi"})
	if KindOf(err) != ErrKindFloodWait || RetryAfterOf(err) != 42 {
		t.Fatalf("429 on sendMessage -> (kind=%q, retryAfter=%d), want (flood_wait, 42)", KindOf(err), RetryAfterOf(err))
	}
}

func TestProxyModesAndMTProxyRejection(t *testing.T) {
	t.Parallel()

	// MTProxy must return clear guidance error for Bot HTTPS.
	_, err := NewClient("123:SYNTH", WithProxy(config.ProxyConfig{
		Mode:   contract.ProxyModeMTProxy,
		Host:   "127.0.0.1",
		Port:   443,
		Secret: "dd000102030405060708090a0b0c0d0e0f",
	}))
	if err == nil || KindOf(err) != ErrKindProxyUnsupported {
		t.Fatalf("MTProxy err = (%v, kind=%q), want proxy_unsupported", err, KindOf(err))
	}
	if !strings.Contains(err.Error(), "MTProto") {
		t.Fatalf("expected MTProxy guidance message, got %q", err.Error())
	}

	// HTTP proxy routes request through proxy server.
	var sawProxyRequest bool
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawProxyRequest = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"ProxyBot","username":"proxy_bot"}}`))
	}))
	defer proxySrv.Close()

	pu, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	port, _ := strconv.Atoi(pu.Port())

	c, err := NewClient("7123456:SYNTH_PROXY",
		WithBaseURL("http://telegram.example.invalid"),
		WithProxy(config.ProxyConfig{
			Mode: contract.ProxyModeHTTP,
			Host: pu.Hostname(),
			Port: port,
		}),
	)
	if err != nil {
		t.Fatalf("NewClient with http proxy: %v", err)
	}
	defer c.Close()

	me, err := c.GetMe(context.Background())
	if err != nil {
		t.Fatalf("GetMe via HTTP proxy: %v", err)
	}
	if !sawProxyRequest || me.ID != 7123456 || !me.IsBot {
		t.Fatalf("unexpected GetMe via proxy: saw=%v me=%+v", sawProxyRequest, me)
	}

	// SOCKS5 proxy config builds cleanly.
	tr, err := BuildTransport(config.ProxyConfig{
		Mode:     contract.ProxyModeSOCKS5,
		Host:     "127.0.0.1",
		Port:     1080,
		Username: "u",
		Password: "p",
	})
	if err != nil || tr == nil {
		t.Fatalf("BuildTransport socks5: (%v, %v)", tr, err)
	}
	tr.CloseIdleConnections()
}

func TestProxySystemModeRoutesViaEnvAndBypassesLoopback(t *testing.T) {
	var sawProxyRequest bool
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawProxyRequest = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123457,"is_bot":true,"first_name":"SysProxyBot","username":"sys_proxy_bot"}}`))
	}))
	defer proxySrv.Close()

	var sawDirectLoopback bool
	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawDirectLoopback = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123458,"is_bot":true,"first_name":"LoopBot","username":"loop_bot"}}`))
	}))
	defer loopSrv.Close()

	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("https_proxy", proxySrv.URL)
	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("http_proxy", proxySrv.URL)
	t.Setenv("ALL_PROXY", "")
	t.Setenv("all_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	config.ResetSystemProxyCache()
	defer config.ResetSystemProxyCache()

	// Non-loopback host in system mode routes through system/env proxy.
	c, err := NewClient("7123457:SYNTH_SYS",
		WithBaseURL("http://telegram.example.invalid"),
		WithProxy(config.ProxyConfig{Mode: contract.ProxyModeSystem}),
	)
	if err != nil {
		t.Fatalf("NewClient system mode: %v", err)
	}
	defer c.Close()

	me, err := c.GetMe(context.Background())
	if err != nil {
		t.Fatalf("GetMe via system proxy: %v", err)
	}
	if !sawProxyRequest || me.ID != 7123457 {
		t.Fatalf("expected system proxy routing: saw=%v me=%+v", sawProxyRequest, me)
	}

	// Loopback host bypasses system proxy and hits local server directly.
	sawProxyRequest = false
	loopClient, err := NewClient("7123458:SYNTH_LOOP",
		WithBaseURL(loopSrv.URL),
		WithProxy(config.ProxyConfig{Mode: contract.ProxyModeSystem}),
	)
	if err != nil {
		t.Fatalf("NewClient loopback system mode: %v", err)
	}
	defer loopClient.Close()

	meLoop, err := loopClient.GetMe(context.Background())
	if err != nil {
		t.Fatalf("GetMe loopback in system mode: %v", err)
	}
	if sawProxyRequest || !sawDirectLoopback || meLoop.ID != 7123458 {
		t.Fatalf("expected loopback bypass: sawProxy=%v sawDirect=%v me=%+v", sawProxyRequest, sawDirectLoopback, meLoop)
	}
}

func TestProxyProbeHandlesCrossHostRedirectAndProxyErrors(t *testing.T) {
	t.Parallel()

	// Real https://api.telegram.org/ responds with 302 -> https://core.telegram.org/bots.
	// TestProxy must treat that 302 as reachable without following the cross-host redirect.
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://core.telegram.org/bots")
		w.WriteHeader(http.StatusFound)
	}))
	defer redirectSrv.Close()

	latency, err := TestProxy(context.Background(), config.ProxyConfig{Mode: contract.ProxyModeDirect}, redirectSrv.URL)
	if err != nil || latency < 0 {
		t.Fatalf("TestProxy against 302 redirect = (%d, %v), want reachable", latency, err)
	}

	// 407 Proxy Auth Required and 502 Bad Gateway must fail as proxy_error.
	for _, status := range []int{http.StatusProxyAuthRequired, http.StatusBadGateway} {
		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}))
		_, err := TestProxy(context.Background(), config.ProxyConfig{Mode: contract.ProxyModeDirect}, errSrv.URL)
		errSrv.Close()
		if err == nil || KindOf(err) != ErrKindProxyError {
			t.Fatalf("TestProxy HTTP %d = %v (kind=%q), want proxy_error", status, err, KindOf(err))
		}
	}
}

func TestGetUpdatesAllowedUpdatesP8AndMethods(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_METHODS"

	var receivedAllowed []string
	var answeredCallbackID string
	var deletedMsgID int64
	var editedText string
	var mediaGroupCount int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		switch {
		case path == "/bot"+token+"/getMe":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot","can_join_groups":true,"can_read_all_group_messages":true}}`))
		case path == "/bot"+token+"/getMyCommands":
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"command":"status","description":"Check status"}]}`))
		case path == "/bot"+token+"/getUpdates":
			var req GetUpdatesRequest
			if err := json.UnmarshalRead(r.Body, &req); err != nil {
				t.Errorf("decode getUpdates: %v", err)
			}
			receivedAllowed = req.AllowedUpdates
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":101,"message":{"message_id":10,"date":1700000000,"chat":{"id":42,"type":"private"},"from":{"id":42,"is_bot":false,"first_name":"Alice"},"text":"hello"}}]}`))
		case path == "/bot"+token+"/getWebhookInfo":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":"","has_custom_certificate":false,"pending_update_count":0}}`))
		case path == "/bot"+token+"/deleteWebhook":
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case path == "/bot"+token+"/getFile":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_id":"fid1","file_unique_id":"fuid1","file_size":5,"file_path":"photos/a.jpg"}}`))
		case path == "/file/bot"+token+"/photos/a.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("hello"))
		case path == "/bot"+token+"/sendMessage":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":20,"date":1700000001,"chat":{"id":42,"type":"private"},"text":"hi"}}`))
		case path == "/bot"+token+"/sendPhoto",
			path == "/bot"+token+"/sendVideo",
			path == "/bot"+token+"/sendVoice",
			path == "/bot"+token+"/sendAudio",
			path == "/bot"+token+"/sendDocument":
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				t.Errorf("ParseMultipartForm %s: %v", path, err)
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":21,"date":1700000002,"chat":{"id":42,"type":"private"},"caption":"cap"}}`))
		case path == "/bot"+token+"/sendMediaGroup":
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				t.Errorf("ParseMultipartForm sendMediaGroup: %v", err)
			}
			var media []map[string]any
			_ = json.Unmarshal([]byte(r.FormValue("media")), &media)
			mediaGroupCount = len(media)
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"message_id":30,"date":1700000003,"chat":{"id":42,"type":"private"},"media_group_id":"grp1"},{"message_id":31,"date":1700000003,"chat":{"id":42,"type":"private"},"media_group_id":"grp1"}]}`))
		case path == "/bot"+token+"/editMessageText":
			var req EditMessageTextRequest
			_ = json.UnmarshalRead(r.Body, &req)
			editedText = req.Text
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":20,"date":1700000001,"edit_date":1700000010,"chat":{"id":42,"type":"private"},"text":"updated"}}`))
		case path == "/bot"+token+"/editMessageCaption":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":21,"date":1700000002,"edit_date":1700000011,"chat":{"id":42,"type":"private"},"caption":"updated cap"}}`))
		case path == "/bot"+token+"/deleteMessage":
			var req map[string]int64
			_ = json.UnmarshalRead(r.Body, &req)
			deletedMsgID = req["message_id"]
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case path == "/bot"+token+"/setMessageReaction":
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case path == "/bot"+token+"/answerCallbackQuery":
			var req AnswerCallbackQueryRequest
			_ = json.UnmarshalRead(r.Body, &req)
			answeredCallbackID = req.CallbackQueryID
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case path == "/bot"+token+"/getChat":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":-1001234567890,"type":"supergroup","title":"Forum","is_forum":true}}`))
		case path == "/bot"+token+"/getForumTopicIconStickers":
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"file_id":"s1","file_unique_id":"su1","emoji":"🔥","custom_emoji_id":"999"}]}`))
		default:
			t.Errorf("unexpected path %s", path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClient(token, WithBaseURL(srv.URL))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()
	ctx := context.Background()

	me, err := c.GetMe(ctx)
	if err != nil || me.ID != 7123456 || !me.CanReadAllGroupMessages {
		t.Fatalf("GetMe = (%+v, %v)", me, err)
	}
	cmds, err := c.GetMyCommands(ctx)
	if err != nil || len(cmds) != 1 || cmds[0].Command != "status" {
		t.Fatalf("GetMyCommands = (%+v, %v)", cmds, err)
	}
	updates, err := c.GetUpdates(ctx, GetUpdatesRequest{Offset: 100})
	if err != nil || len(updates) != 1 || updates[0].UpdateID != 101 {
		t.Fatalf("GetUpdates = (%+v, %v)", updates, err)
	}
	if !slices.Equal(receivedAllowed, DefaultAllowedUpdates) {
		t.Fatalf("allowed_updates = %v, want %v", receivedAllowed, DefaultAllowedUpdates)
	}
	wh, err := c.GetWebhookInfo(ctx)
	if err != nil || wh.URL != "" {
		t.Fatalf("GetWebhookInfo = (%+v, %v)", wh, err)
	}
	if err := c.DeleteWebhook(ctx, false); err != nil {
		t.Fatalf("DeleteWebhook: %v", err)
	}
	f, err := c.GetFile(ctx, "fid1")
	if err != nil || f.FilePath != "photos/a.jpg" {
		t.Fatalf("GetFile = (%+v, %v)", f, err)
	}
	rc, _, ct, err := c.DownloadFile(ctx, f.FilePath)
	if err != nil {
		t.Fatalf("DownloadFile: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "hello" || ct != "image/jpeg" {
		t.Fatalf("DownloadFile data=%q ct=%q", data, ct)
	}

	if _, err := c.SendMessage(ctx, SendMessageRequest{ChatID: 42, Text: "hi"}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	for _, fn := range []func(context.Context, SendMediaRequest) (*Message, error){
		c.SendPhoto, c.SendVideo, c.SendVoice, c.SendAudio, c.SendDocument,
	} {
		if _, err := fn(ctx, SendMediaRequest{
			ChatID:  42,
			Caption: "cap",
			File:    InputFile{FileName: "test.bin", Size: 4, Reader: bytes.NewReader([]byte("test"))},
		}); err != nil {
			t.Fatalf("send media: %v", err)
		}
	}

	msgs, err := c.SendMediaGroup(ctx, SendMediaGroupRequest{
		ChatID: 42,
		Media: []MediaGroupItem{
			{Type: "photo", Caption: "c1", File: InputFile{FileName: "1.jpg", Size: 2, Reader: bytes.NewReader([]byte("aa"))}},
			{Type: "photo", File: InputFile{FileName: "2.jpg", Size: 2, Reader: bytes.NewReader([]byte("bb"))}},
		},
	})
	if err != nil || len(msgs) != 2 || mediaGroupCount != 2 {
		t.Fatalf("SendMediaGroup = (%d, count=%d, %v)", len(msgs), mediaGroupCount, err)
	}

	if _, err := c.EditMessageText(ctx, EditMessageTextRequest{ChatID: 42, MessageID: 20, Text: "updated"}); err != nil || editedText != "updated" {
		t.Fatalf("EditMessageText = (%q, %v)", editedText, err)
	}
	if _, err := c.EditMessageCaption(ctx, EditMessageCaptionRequest{ChatID: 42, MessageID: 21, Caption: "updated cap"}); err != nil {
		t.Fatalf("EditMessageCaption: %v", err)
	}
	if err := c.DeleteMessage(ctx, 42, 20); err != nil || deletedMsgID != 20 {
		t.Fatalf("DeleteMessage = (%d, %v)", deletedMsgID, err)
	}
	if err := c.SetMessageReaction(ctx, SetMessageReactionRequest{
		ChatID:    42,
		MessageID: 20,
		Reaction:  []ReactionType{{Type: "emoji", Emoji: "👍"}},
	}); err != nil {
		t.Fatalf("SetMessageReaction: %v", err)
	}
	if err := c.AnswerCallbackQuery(ctx, AnswerCallbackQueryRequest{CallbackQueryID: "cb_1"}); err != nil || answeredCallbackID != "cb_1" {
		t.Fatalf("AnswerCallbackQuery = (%q, %v)", answeredCallbackID, err)
	}
	chat, err := c.GetChat(ctx, -1001234567890)
	if err != nil || !chat.IsForum {
		t.Fatalf("GetChat = (%+v, %v)", chat, err)
	}
	stickers, err := c.GetForumTopicIconStickers(ctx)
	if err != nil || len(stickers) != 1 || stickers[0].CustomEmojiID != "999" {
		t.Fatalf("GetForumTopicIconStickers = (%+v, %v)", stickers, err)
	}
}

func TestSizeAndAlbumLimits(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_LIMITS"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/getFile") {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_id":"big","file_unique_id":"bigu","file_size":20971521,"file_path":"docs/big.bin"}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/docs/big.bin") {
			w.Header().Set("Content-Length", strconv.FormatInt(MaxDownloadBytes+1, 10))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c, err := NewClient(token, WithBaseURL(srv.URL))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()
	ctx := context.Background()

	// GetFile > 20 MiB rejected.
	if _, err := c.GetFile(ctx, "big"); KindOf(err) != ErrKindTooLarge {
		t.Fatalf("GetFile >20MiB kind=%q, want media_too_large", KindOf(err))
	}
	// DownloadFile Content-Length > 20 MiB rejected.
	if _, _, _, err := c.DownloadFile(ctx, "docs/big.bin"); KindOf(err) != ErrKindTooLarge {
		t.Fatalf("DownloadFile >20MiB kind=%q, want media_too_large", KindOf(err))
	}
	// SendPhoto > 10 MiB rejected.
	if _, err := c.SendPhoto(ctx, SendMediaRequest{
		ChatID: 1,
		File:   InputFile{FileName: "big.jpg", Size: MaxPhotoUploadBytes + 1, FileRef: "ref"},
	}); KindOf(err) != ErrKindTooLarge {
		t.Fatalf("SendPhoto >10MiB kind=%q, want media_too_large", KindOf(err))
	}
	// SendDocument > 50 MiB rejected.
	if _, err := c.SendDocument(ctx, SendMediaRequest{
		ChatID: 1,
		File:   InputFile{FileName: "big.zip", Size: MaxMediaUploadBytes + 1, FileRef: "ref"},
	}); KindOf(err) != ErrKindTooLarge {
		t.Fatalf("SendDocument >50MiB kind=%q, want media_too_large", KindOf(err))
	}
	// SendMediaGroup < 2 or > 10 rejected (R6: never silently slices).
	if _, err := c.SendMediaGroup(ctx, SendMediaGroupRequest{
		ChatID: 1,
		Media:  []MediaGroupItem{{Type: "photo", File: InputFile{FileRef: "r1"}}},
	}); KindOf(err) != ErrKindInvalidArgument {
		t.Fatalf("SendMediaGroup 1 item kind=%q, want invalid_argument", KindOf(err))
	}
	eleven := make([]MediaGroupItem, 11)
	for i := range eleven {
		eleven[i] = MediaGroupItem{Type: "photo", File: InputFile{FileRef: "r"}}
	}
	if _, err := c.SendMediaGroup(ctx, SendMediaGroupRequest{ChatID: 1, Media: eleven}); KindOf(err) != ErrKindInvalidArgument {
		t.Fatalf("SendMediaGroup 11 items kind=%q, want invalid_argument", KindOf(err))
	}
}
