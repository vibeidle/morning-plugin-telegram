package channel

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/rs/zerolog"
	channelhttp "github.com/vibeidle/morning/pkg/channel/http"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/id"
	"github.com/vibeidle/morning/pkg/tunnel"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func startInternalCaptureMorningServer(t *testing.T) (*httptest.Server, func() []model.Event) {
	t.Helper()
	var (
		mu     sync.Mutex
		events []model.Event
	)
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
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, func() []model.Event {
		mu.Lock()
		defer mu.Unlock()
		return append([]model.Event(nil), events...)
	}
}

func assertHydratedMessageEvent(t *testing.T, label string, ev model.Event, wantMsgID, wantAvatar, wantUsername, wantReplyAuthor, wantReplySnippet, wantReplyFileName string) {
	t.Helper()
	var msg model.Message
	if err := json.Unmarshal(ev.Data, &msg); err != nil {
		t.Fatalf("%s: unmarshal message.updated: %v", label, err)
	}
	if msg.ID != wantMsgID {
		t.Fatalf("%s: msg.ID = %q, want %q", label, msg.ID, wantMsgID)
	}
	var env contract.MessagePayloadEnvelope
	if err := json.Unmarshal(msg.Payload, &env); err != nil {
		t.Fatalf("%s: unmarshal payload: %v", label, err)
	}
	if env.Telegram == nil {
		t.Fatalf("%s: missing payload.telegram", label)
	}
	if env.Telegram.SenderAvatarURL != wantAvatar {
		t.Fatalf("%s: senderAvatarURL = %q, want %q", label, env.Telegram.SenderAvatarURL, wantAvatar)
	}
	if env.Telegram.SenderUsername != wantUsername {
		t.Fatalf("%s: senderUsername = %q, want %q", label, env.Telegram.SenderUsername, wantUsername)
	}
	if env.Telegram.Reply == nil {
		t.Fatalf("%s: missing hydrated payload.telegram.reply", label)
	}
	if env.Telegram.Reply.SenderName != wantReplyAuthor {
		t.Fatalf("%s: reply.senderName = %q, want %q", label, env.Telegram.Reply.SenderName, wantReplyAuthor)
	}
	if env.Telegram.Reply.Snippet != wantReplySnippet {
		t.Fatalf("%s: reply.snippet = %q, want %q", label, env.Telegram.Reply.Snippet, wantReplySnippet)
	}
	if env.Telegram.Reply.FileName != wantReplyFileName {
		t.Fatalf("%s: reply.fileName = %q, want %q", label, env.Telegram.Reply.FileName, wantReplyFileName)
	}
}

// TestBotServiceMessageUpdatedHydration verifies Opus M1: all 3 BotService message.updated
// emitters (ingestReactionUpdated, ingestReactionCountUpdated, handleMessageReact) emit
// fully hydrated messages carrying sender avatar/username and reply quote/author/fileName.
func TestBotServiceMessageUpdatedHydration(t *testing.T) {
	ctx := context.Background()
	const (
		token     = "7123456:SYNTH_HYDRATE"
		sessionID = "-1001234567890"
		chatTGID  = int64(-1001234567890)
	)

	morningSrv, getEvents := startInternalCaptureMorningServer(t)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case strings.HasSuffix(r.URL.Path, "/setMessageReaction"):
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer tgSrv.Close()

	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "telegram.db"))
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

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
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

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = bs.Service().Run(runCtx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if bs.Service().ChannelID() != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if bs.Service().ChannelID() == "" {
		t.Fatalf("bot tunnel did not connect")
	}
	if err := bs.Bootstrap(runCtx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	// Seed users, conversation, reply target (with fileName + content), and replying message.
	if _, err := st.UpsertUser(ctx, store.UserRecord{
		UserID:       "10001",
		FirstName:    "Bob",
		LastName:     "Lin",
		Username:     "bob_lin",
		AvatarFileID: "media://avatar_bob.jpg",
	}); err != nil {
		t.Fatalf("upsert sender user: %v", err)
	}
	if _, err := st.UpsertUser(ctx, store.UserRecord{
		UserID:       "10002",
		FirstName:    "Carol",
		LastName:     "Wu",
		Username:     "carol_wu",
		AvatarFileID: "media://avatar_carol.jpg",
	}); err != nil {
		t.Fatalf("upsert target user: %v", err)
	}
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  sessionID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       1234567890,
		Title:      "Engineering",
		Membership: contract.MembershipJoined,
	}); err != nil {
		t.Fatalf("upsert conv: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    sessionID,
		MsgID:        100,
		IsChannelBox: true,
		SenderID:     "10002",
		SenderName:   "Carol Wu",
		TimestampMS:  now.Add(-2 * time.Minute).UnixMilli(),
		MsgType:      model.MessageTypeFile,
		Visible:      true,
		Content:      "Architecture spec attached",
		MediaJSON:    `[{"url":"media://doc_100.pdf","type":"file","mimeType":"application/pdf","name":"design-v3.pdf","size":4096}]`,
	}); err != nil {
		t.Fatalf("upsert target msg: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    sessionID,
		MsgID:        101,
		IsChannelBox: true,
		SenderID:     "10001",
		SenderName:   "Bob Lin",
		TimestampMS:  now.Add(-1 * time.Minute).UnixMilli(),
		MsgType:      model.MessageTypeText,
		Visible:      true,
		Content:      "Looks great!",
		ReplyToMsgID: 100,
	}); err != nil {
		t.Fatalf("upsert reply msg: %v", err)
	}

	waitMsgUpdatedCount := func(want int) []model.Event {
		t.Helper()
		waitUntil := time.Now().Add(5 * time.Second)
		for time.Now().Before(waitUntil) {
			var out []model.Event
			for _, ev := range getEvents() {
				if ev.Type == "message.updated" {
					out = append(out, ev)
				}
			}
			if len(out) >= want {
				return out
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d message.updated events", want)
		return nil
	}

	// 1. ingestReactionUpdated via ProcessUpdate.
	if err := bs.ProcessUpdate(runCtx, &botapi.Update{
		UpdateID: 10,
		MessageReaction: &botapi.MessageReactionUpdated{
			Chat:        botapi.Chat{ID: chatTGID, Type: "supergroup", Title: "Engineering"},
			MessageID:   101,
			User:        &botapi.User{ID: 10002, FirstName: "Carol"},
			NewReaction: []botapi.ReactionType{{Type: "emoji", Emoji: "👍"}},
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate(MessageReaction): %v", err)
	}
	evts := waitMsgUpdatedCount(1)
	assertHydratedMessageEvent(t, "bot.ingestReactionUpdated", evts[0], "101", "media://avatar_bob.jpg", "bob_lin", "Carol Wu", "Architecture spec attached", "design-v3.pdf")

	// 2. ingestReactionCountUpdated via ProcessUpdate.
	if err := bs.ProcessUpdate(runCtx, &botapi.Update{
		UpdateID: 11,
		MessageReactionCount: &botapi.MessageReactionCountUpdated{
			Chat:      botapi.Chat{ID: chatTGID, Type: "supergroup", Title: "Engineering"},
			MessageID: 101,
			Reactions: []botapi.ReactionCount{{Type: botapi.ReactionType{Type: "emoji", Emoji: "🔥"}, TotalCount: 3}},
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate(MessageReactionCount): %v", err)
	}
	evts = waitMsgUpdatedCount(2)
	assertHydratedMessageEvent(t, "bot.ingestReactionCountUpdated", evts[1], "101", "media://avatar_bob.jpg", "bob_lin", "Carol Wu", "Architecture spec attached", "design-v3.pdf")

	// 3. handleMessageReact via /call message.react.
	code, resp := callToolJSON(t, bs.Service(), "message.react", map[string]any{
		"sessionID": sessionID,
		"messageID": "101",
		"emoji":     "❤️",
	})
	if code != http.StatusOK {
		t.Fatalf("bot message.react = (%d, %+v)", code, resp)
	}
	evts = waitMsgUpdatedCount(3)
	assertHydratedMessageEvent(t, "bot.handleMessageReact", evts[2], "101", "media://avatar_bob.jpg", "bob_lin", "Carol Wu", "Architecture spec attached", "design-v3.pdf")
}

type failingNewerContextBackend struct {
	stubJoinBackend
	err   error
	calls int
}

func (b *failingNewerContextBackend) State() mtproto.BackendState {
	return mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5}
}

func (b *failingNewerContextBackend) FetchContextMessages(_ context.Context, _ tgid.Peer, _ string, _ int64, _ string, _ int) (mtproto.ContextMessagesResult, error) {
	b.calls++
	return mtproto.ContextMessagesResult{}, b.err
}

// TestHistoryWindowNewer4xxAndCooldownSetOfflineBoundary verifies Opus S1:
// when ReadMessageWindow direction="newer" hits an online deterministic 4xx (or its cooldown)
// on a tail hole, it returns HasOlder=true, HasNewer=false, AND OfflineBoundary=true so the
// frontend never mistakes a 4xx-blocked tail hole for reaching the live tail.
func TestHistoryWindowNewer4xxAndCooldownSetOfflineBoundary(t *testing.T) {
	ctx := context.Background()
	const sid = "-1000000999888"

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	be := &failingNewerContextBackend{
		err: tgerr.New(400, "CHANNEL_PRIVATE"),
	}
	mgr, err := media.NewManager(media.Options{ServiceCtx: ctx, Store: st, MediaDir: filepath.Join(t.TempDir(), "media")})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	svc, err := NewUserService(UserServiceOptions{
		AccountID:  "user:42",
		BoundTGID:  42,
		MorningURL: "http://127.0.0.1:1",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		Store:      st,
		Media:      mgr,
		Backend:    be,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	t.Cleanup(svc.StopBackground)
	svc.mu.Lock()
	svc.connectionState = contract.ConnectionStateConnected
	svc.mu.Unlock()

	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  sid,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       999888,
		Title:      "Private Group",
		Membership: contract.MembershipJoined,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	// Thread initialized with covered [1..50] and a tail hole [51, MaxHistoryMsgID].
	if err := st.EnsureThreadInitialized(ctx, sid, 0, false); err != nil {
		t.Fatalf("EnsureThreadInitialized: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    sid,
		MsgID:        50,
		IsChannelBox: true,
		SenderID:     "20001",
		SenderName:   "Peer",
		TimestampMS:  1700000050000,
		MsgType:      model.MessageTypeText,
		Visible:      true,
		Content:      "last cached message before tail hole",
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	if _, err := st.InsertHole(ctx, sid, 0, 51, store.MaxHistoryMsgID, true); err != nil {
		t.Fatalf("InsertHole: %v", err)
	}

	// Call 1: hits deterministic 4xx on tail hole [51, MaxHistoryMsgID].
	win1, err := svc.ReadMessageWindow(ctx, WindowQuery{
		SessionID:   sid,
		ThreadID:    0,
		Direction:   "newer",
		AnchorID:    50,
		Limit:       20,
		AllowRemote: true,
	})
	if err != nil {
		t.Fatalf("ReadMessageWindow(4xx): %v", err)
	}
	if !win1.HasOlder || win1.HasNewer || !win1.OfflineBoundary {
		t.Fatalf("4xx window = {HasOlder:%v HasNewer:%v OfflineBoundary:%v}, want {true, false, true}", win1.HasOlder, win1.HasNewer, win1.OfflineBoundary)
	}
	if be.calls != 1 {
		t.Fatalf("expected 1 remote fill attempt on 4xx, got %d", be.calls)
	}

	// Call 2: immediate retry hits 20s per-hole cooldown (0 additional RPCs) and MUST ALSO return OfflineBoundary=true.
	win2, err := svc.ReadMessageWindow(ctx, WindowQuery{
		SessionID:   sid,
		ThreadID:    0,
		Direction:   "newer",
		AnchorID:    50,
		Limit:       20,
		AllowRemote: true,
	})
	if err != nil {
		t.Fatalf("ReadMessageWindow(cooldown): %v", err)
	}
	if !win2.HasOlder || win2.HasNewer || !win2.OfflineBoundary {
		t.Fatalf("cooldown window = {HasOlder:%v HasNewer:%v OfflineBoundary:%v}, want {true, false, true}", win2.HasOlder, win2.HasNewer, win2.OfflineBoundary)
	}
	if be.calls != 1 {
		t.Fatalf("expected cooldown to suppress extra remote call, got %d calls", be.calls)
	}
}
