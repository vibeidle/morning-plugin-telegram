package channel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestBotServiceMessageReactPersistsOptimisticallyAndIsIdempotent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	defer srv.Close()

	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "telegram.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: "42",
		ChatType:  "private",
		TGID:      42,
		Title:     "Alice",
	}); err != nil {
		t.Fatalf("upsert conversation: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: "42",
		MsgID:     500,
		MsgType:   "text",
		Visible:   true,
		Content:   "hello",
	}); err != nil {
		t.Fatalf("upsert message: %v", err)
	}

	client, err := botapi.NewClient("7123456:SYNTH_REACT", botapi.WithBaseURL(srv.URL))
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

	bs, err := NewBotService(BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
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

	// 1. Add 👍 reaction -> persisted immediately in local DB as chosen=true, count=1.
	code, _ := callToolJSON(t, bs.Service(), "message.react", map[string]any{
		"sessionID": "42",
		"messageID": "500",
		"emoji":     "👍",
	})
	if code != 200 {
		t.Fatalf("message.react add 👍 = %d", code)
	}

	readReactions := func() []contract.MessageReaction {
		rec, ok, err := st.GetMessage(ctx, "42", 500)
		if err != nil || !ok {
			t.Fatalf("GetMessage: ok=%v err=%v", ok, err)
		}
		var env contract.MessagePayloadEnvelope
		if err := json.Unmarshal([]byte(rec.PayloadJSON), &env); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if env.Telegram == nil {
			return nil
		}
		return env.Telegram.Reactions
	}

	got := readReactions()
	if len(got) != 1 || got[0].Emoji != "👍" || got[0].Count != 1 || !got[0].Chosen {
		t.Fatalf("after add 👍 reactions = %+v, want [{👍 1 chosen=true}]", got)
	}

	// 2. Upstream echo for self reaction must be idempotent (no double-counting to count=2).
	if _, err := bs.ingestReactionUpdated(ctx, &botapi.MessageReactionUpdated{
		Chat:        botapi.Chat{ID: 42, Type: "private"},
		MessageID:   500,
		User:        &botapi.User{ID: 7123456, IsBot: true},
		NewReaction: []botapi.ReactionType{{Type: "emoji", Emoji: "👍"}},
	}); err != nil {
		t.Fatalf("ingestReactionUpdated echo: %v", err)
	}
	got = readReactions()
	if len(got) != 1 || got[0].Emoji != "👍" || got[0].Count != 1 || !got[0].Chosen {
		t.Fatalf("after idempotent self echo reactions = %+v, want count=1", got)
	}

	// 3. Switching bot reaction to 🔥 replaces bot's single slot cleanly.
	code, _ = callToolJSON(t, bs.Service(), "message.react", map[string]any{
		"sessionID": "42",
		"messageID": "500",
		"emoji":     "🔥",
	})
	if code != 200 {
		t.Fatalf("message.react switch 🔥 = %d", code)
	}
	got = readReactions()
	if len(got) != 1 || got[0].Emoji != "🔥" || got[0].Count != 1 || !got[0].Chosen {
		t.Fatalf("after switch 🔥 reactions = %+v, want [{🔥 1 chosen=true}]", got)
	}

	// 4. Remove reaction clears it.
	code, _ = callToolJSON(t, bs.Service(), "message.react", map[string]any{
		"sessionID": "42",
		"messageID": "500",
		"emoji":     "🔥",
		"remove":    true,
	})
	if code != 200 {
		t.Fatalf("message.react remove = %d", code)
	}
	if got := readReactions(); len(got) != 0 {
		t.Fatalf("after remove reactions = %+v, want empty", got)
	}
}
