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

	"github.com/rs/zerolog"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

type recordedChannelState struct {
	ConnectionState string `json:"connectionState"`
	FloodWaitUntil  string `json:"floodWaitUntil,omitempty"`
}

func extractChannelStates(events []model.Event) []recordedChannelState {
	var out []recordedChannelState
	for _, ev := range events {
		if ev.Type != "channel.updated" || len(ev.Data) == 0 {
			continue
		}
		var info model.ChannelInfo
		if err := json.Unmarshal(ev.Data, &info); err != nil || len(info.Payload) == 0 {
			continue
		}
		var wrap struct {
			Telegram recordedChannelState `json:"telegram"`
		}
		if err := json.Unmarshal(info.Payload, &wrap); err == nil && wrap.Telegram.ConnectionState != "" {
			out = append(out, wrap.Telegram)
		}
	}
	return out
}

func TestOpusGateM1AndM2UserFloodWaitAutoExpiresAndSyncsHost(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "user.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mm, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(tmp, "media"),
	})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}

	morningSrv, getEvents := startCaptureMorningServer(t)

	fb := &fakeUserBackend{
		self: mtproto.UserProfile{
			ID:        100,
			Username:  "alice",
			FirstName: "Alice",
			DCID:      5,
		},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	us, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:100",
		BoundTGID:  100,
		Label:      "Alice",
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

	// Simulate entering flood_wait BEFORE first report (M1 primary user path) with 220ms cooldown.
	fb.mu.RLock()
	onStateChanged := fb.cb.OnStateChanged
	fb.mu.RUnlock()
	if onStateChanged == nil {
		t.Fatal("expected NewUserService to register OnStateChanged callback")
	}
	onStateChanged(mtproto.BackendState{
		ConnectionState: contract.ConnectionStateFloodWait,
		StateDetail:     "FLOOD_WAIT_301",
		FloodWaitUntil:  time.Now().Add(220 * time.Millisecond),
	})

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svcDone := make(chan struct{})
	go func() {
		defer close(svcDone)
		_ = us.Service().Run(runCtx)
	}()
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		_ = us.RunLoop(runCtx)
	}()
	defer func() {
		cancel()
		<-loopDone
		<-svcDone
	}()

	waitCond := func(desc string, fn func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if fn() {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; states=%+v", desc, extractChannelStates(getEvents()))
	}

	// Without manual reconnect or restart, flood_wait must auto-expire back to connected on BOTH local and host!
	waitCond("local and host auto-recover to connected after initial flood_wait expiry", func() bool {
		localState, _, localUntil, _, _, _, _ := us.StateSnapshot()
		if localState != contract.ConnectionStateConnected || !localUntil.IsZero() {
			return false
		}
		states := extractChannelStates(getEvents())
		if len(states) == 0 {
			return false
		}
		last := states[len(states)-1]
		return last.ConnectionState == contract.ConnectionStateConnected && last.FloodWaitUntil == ""
	})

	// Trigger a second flood_wait AFTER connected and verify host sees flood_wait -> connected.
	// Use 1200ms (well above the 200ms state-flush debounce) so CI/race runs never skip reporting flood_wait (R1).
	onStateChanged(mtproto.BackendState{
		ConnectionState: contract.ConnectionStateFloodWait,
		StateDetail:     "FLOOD_WAIT_305",
		FloodWaitUntil:  time.Now().Add(1200 * time.Millisecond),
	})
	waitCond("host observes flood_wait transition", func() bool {
		for _, s := range extractChannelStates(getEvents()) {
			if s.ConnectionState == contract.ConnectionStateFloodWait && s.FloodWaitUntil != "" {
				return true
			}
		}
		return false
	})
	waitCond("host observes second flood_wait expiry back to connected", func() bool {
		localState, _, localUntil, _, _, _, _ := us.StateSnapshot()
		if localState != contract.ConnectionStateConnected || !localUntil.IsZero() {
			return false
		}
		states := extractChannelStates(getEvents())
		last := states[len(states)-1]
		return last.ConnectionState == contract.ConnectionStateConnected && last.FloodWaitUntil == ""
	})

	// Also verify live auth_expired -> connected transitions reach host while tunnel stays connected.
	onStateChanged(mtproto.BackendState{
		ConnectionState: contract.ConnectionStateAuthExpired,
		StateDetail:     "SESSION_REVOKED",
	})
	waitCond("host observes user auth_expired", func() bool {
		states := extractChannelStates(getEvents())
		return len(states) > 0 && states[len(states)-1].ConnectionState == contract.ConnectionStateAuthExpired
	})

	onStateChanged(mtproto.BackendState{
		ConnectionState: contract.ConnectionStateConnected,
	})
	waitCond("host observes user recovery to connected", func() bool {
		states := extractChannelStates(getEvents())
		return len(states) > 0 && states[len(states)-1].ConnectionState == contract.ConnectionStateConnected
	})
}

func TestOpusGateM2BotLiveAuthExpiredAndFloodRecoverySyncsHost(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_M2_LIVE_STATE"

	var mode atomic.Int32 // 0=ok, 1=flood_wait(1s), 2=401
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			if mode.Load() == 2 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			switch mode.Load() {
			case 1:
				mode.Store(0) // return to ok after 1 flood_wait
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 1","parameters":{"retry_after":1}}`))
				return
			case 2:
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
				return
			}
			time.Sleep(40 * time.Millisecond)
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tgSrv.Close()

	morningSrv, getEvents := startCaptureMorningServer(t)

	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "bot.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mm, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(tmp, "media"),
	})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}

	client, err := botapi.NewClient(token, botapi.WithBaseURL(tgSrv.URL))
	if err != nil {
		t.Fatalf("botapi.NewClient: %v", err)
	}

	bs, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
		AccountID:                    "bot:7123456",
		BoundTGID:                    7123456,
		Label:                        "Ops Bot",
		MorningURL:                   morningSrv.URL,
		MorningKey:                   "test-key",
		StateDir:                     filepath.Join(tmp, "state"),
		Store:                        st,
		Media:                        mm,
		BotClient:                    client,
		PollTimeout:                  1,
		BackgroundFloodWaitThreshold: 100 * time.Millisecond, // shortened threshold for test
		Logger:                       zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svcDone := make(chan struct{})
	go func() {
		defer close(svcDone)
		_ = bs.Service().Run(runCtx)
	}()
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		_ = bs.RunPoller(runCtx)
	}()
	defer func() {
		cancel()
		<-pollDone
		<-svcDone
	}()

	waitCond := func(desc string, fn func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if fn() {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; states=%+v", desc, extractChannelStates(getEvents()))
	}

	// 1. Wait for initial connected state on host.
	waitCond("host observes bot connected", func() bool {
		states := extractChannelStates(getEvents())
		return len(states) > 0 && states[len(states)-1].ConnectionState == contract.ConnectionStateConnected
	})

	// 2. Trigger 1s flood_wait (> 100ms threshold) -> host observes flood_wait -> auto-recovers to connected!
	mode.Store(1)
	waitCond("host observes bot flood_wait", func() bool {
		for _, s := range extractChannelStates(getEvents()) {
			if s.ConnectionState == contract.ConnectionStateFloodWait && s.FloodWaitUntil != "" {
				return true
			}
		}
		return false
	})
	waitCond("host observes bot recover from flood_wait to connected", func() bool {
		states := extractChannelStates(getEvents())
		last := states[len(states)-1]
		return last.ConnectionState == contract.ConnectionStateConnected && last.FloodWaitUntil == ""
	})

	// 3. Revoke Bot token -> getUpdates returns 401 -> host MUST receive channel.updated(auth_expired) without reconnecting!
	mode.Store(2)
	waitCond("host observes bot auth_expired", func() bool {
		states := extractChannelStates(getEvents())
		return len(states) > 0 && states[len(states)-1].ConnectionState == contract.ConnectionStateAuthExpired
	})
}
