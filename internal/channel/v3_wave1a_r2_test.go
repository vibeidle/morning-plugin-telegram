package channel_test

import (
	"context"
	json "encoding/json/v2"
	"errors"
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
	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

// startControllableMorningServer starts a local Morning HTTP + yamux tunnel server whose
// /api/channel/events handler can be dynamically controlled by onEvents.
func startControllableMorningServer(
	t *testing.T,
	onEvents func(events []model.Event) (status int, code string, results []model.EventResult),
) (*httptest.Server, func() []model.Event) {
	t.Helper()
	var (
		mu       sync.Mutex
		recorded []model.Event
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
	mux.HandleFunc("/api/channel/events", func(w http.ResponseWriter, r *http.Request) {
		var req model.EventsReq
		_ = json.UnmarshalRead(r.Body, &req)
		if onEvents != nil {
			status, code, results := onEvents(req.Events)
			if status != http.StatusOK {
				resp := channelhttp.Response{
					Code:    code,
					Message: "simulated host error",
				}
				if len(results) > 0 {
					resp.Data = map[string]any{"events": results}
				}
				channelhttp.WriteResponse(w, r, status, resp)
				return
			}
			mu.Lock()
			recorded = append(recorded, req.Events...)
			mu.Unlock()
			if results == nil {
				results = make([]model.EventResult, len(req.Events))
				for i := range results {
					results[i] = model.EventResult{Notification: "accepted"}
				}
			}
			channelhttp.Write(w, r, map[string]any{"events": results}, nil)
			return
		}
		mu.Lock()
		recorded = append(recorded, req.Events...)
		mu.Unlock()
		results := make([]model.EventResult, len(req.Events))
		for i := range results {
			results[i] = model.EventResult{Notification: "accepted"}
		}
		channelhttp.Write(w, r, map[string]any{"events": results}, nil)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, func() []model.Event {
		mu.Lock()
		defer mu.Unlock()
		out := make([]model.Event, len(recorded))
		copy(out, recorded)
		return out
	}
}

// TestM1RunLoopDrainsBufferedEventsBeforeRecoverableRestart reproduces Codex M1:
// Online host -> OnMessage commits msg 7 -> backend Wait immediately returns a recoverable apply error
// (within the 150ms coalesce window) -> RunLoop MUST drain buffered message.created before closing EventBatcher.
func TestM1RunLoopDrainsBufferedEventsBeforeRecoverableRestart(t *testing.T) {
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

	failWait := make(chan error, 1)
	fb := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 701, FirstName: "Self", Username: "self_m1"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 2},
		waitFn: func(wCtx context.Context) error {
			select {
			case err := <-failWait:
				return err
			case <-wCtx.Done():
				return nil
			}
		},
	}

	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:701",
		BoundTGID:  701,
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

	loopErrCh := make(chan error, 1)
	go func() { loopErrCh <- svc.RunLoop(runCtx) }()

	// Wait until channel tunnel is online and initial selfID channel.updated is confirmed.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		foundSelf := false
		for _, ev := range getEvents() {
			if ev.Type == "channel.updated" && strings.Contains(string(ev.Data), `"selfID":"701"`) {
				foundSelf = true
				break
			}
		}
		if foundSelf && svc.Service().State().Phase == "online" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Commit msg 7 via real OnMessage callback, then IMMEDIATELY trigger recoverable Wait error.
	now := time.Now()
	fb.mu.RLock()
	onMessage := fb.cb.OnMessage
	fb.mu.RUnlock()
	if err := onMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{
			SessionID:      "8007",
			ChatType:       contract.ChatTypePrivate,
			TGID:           8007,
			PeerUserID:     "8007",
			Title:          "Bob",
			Membership:     contract.MembershipJoined,
			LastMsgID:      7,
			LastMsgTimeMS:  now.UnixMilli(),
			LastMsgPreview: "critical msg 7",
		},
		Message: store.MessageRecord{
			SessionID:   "8007",
			MsgID:       7,
			SenderID:    "8007",
			SenderName:  "Bob",
			TimestampMS: now.UnixMilli(),
			MsgType:     model.MessageTypeText,
			Visible:     true,
			Content:     "critical msg 7",
		},
	}, false); err != nil {
		t.Fatalf("OnMessage(7): %v", err)
	}

	failWait <- errors.New("simulated updates apply error")
	select {
	case loopErr := <-loopErrCh:
		if loopErr == nil {
			t.Fatal("expected RunLoop to return apply error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunLoop did not exit after backend Wait error")
	}

	// Msg 7 MUST have been drained to the online host before EventBatcher closed!
	createdCount := 0
	for _, ev := range getEvents() {
		if ev.Type == "message.created" && strings.Contains(string(ev.Data), `"id":"7"`) {
			createdCount++
		}
	}
	if createdCount != 1 {
		t.Fatalf("M1 violation: host received %d message.created events for msg 7 after recoverable restart, want 1", createdCount)
	}
}

// TestM2OfflineOnUserUpdatedDoesNotBlockAndDeliversOnReconnect reproduces Codex M2:
// Started UserService.RunLoop with Morning offline -> OnUserUpdated MUST return immediately
// without blocking gotd's serial callback, and MUST auto-deliver sync.delta once reconnected.
func TestM2OfflineOnUserUpdatedDoesNotBlockAndDeliversOnReconnect(t *testing.T) {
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

	// Create capture server but DO NOT start svc.Service().Run yet so tunnel stays offline!
	morningSrv, getEvents := startCaptureMorningServer(t)

	fb := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 702, FirstName: "Self", Username: "self_m2"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 2},
	}

	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:702",
		BoundTGID:  702,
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
	go func() { _ = svc.RunLoop(runCtx) }()

	// Wait until BootstrapAsync completes so backend callbacks are live while tunnel is STILL offline.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok, _ := st.GetAccountMeta(ctx); ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	fb.mu.RLock()
	onUserUpdated := fb.cb.OnUserUpdated
	fb.mu.RUnlock()

	// Call OnUserUpdated while tunnel is offline; must complete cleanly BEFORE tunnel ever starts!
	cbDone := make(chan error, 1)
	go func() {
		cbDone <- onUserUpdated(ctx, store.UserRecord{
			UserID:    "82828",
			FirstName: "OfflineContact",
			IsContact: true,
		})
	}()

	select {
	case err := <-cbDone:
		if err != nil {
			t.Fatalf("OnUserUpdated while offline failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("M2 violation: OnUserUpdated blocked while tunnel was offline")
	}

	// Explicit FlushEvents while offline must also return cleanly without dropping queued events.
	flushDone := make(chan struct{})
	go func() {
		svc.FlushEvents(ctx)
		close(flushDone)
	}()
	select {
	case <-flushDone:
	case <-time.After(5 * time.Second):
		t.Fatal("M2 violation: FlushEvents blocked while tunnel was offline")
	}

	// Now connect the tunnel -> queued sync.delta for 82828 MUST be delivered automatically!
	go func() { _ = svc.Service().Run(runCtx) }()

	foundDelta := false
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, ev := range getEvents() {
			if ev.Type == "sync.delta" && strings.Contains(string(ev.Data), "82828") {
				foundDelta = true
				break
			}
		}
		if foundDelta {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !foundDelta {
		t.Fatal("M2 violation: queued sync.delta for 82828 was not delivered after tunnel came online")
	}
}

// TestM3RapidUpdatesRespect429BackoffAndCoalesce reproduces Codex M3:
// Host returns HTTP 429 on sync.delta -> 40 rapid contact name updates MUST NOT bypass
// the 250ms retry backoff with 40 immediate failed HTTP requests; after 429 clears,
// queued tail MUST deliver automatically in coalesced order without new events.
func TestM3RapidUpdatesRespect429BackoffAndCoalesce(t *testing.T) {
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

	var (
		reject429   atomic.Bool
		attempts429 atomic.Int32
		first429Ch  = make(chan struct{})
		first429    sync.Once
	)
	morningSrv, getEvents := startControllableMorningServer(t, func(events []model.Event) (int, string, []model.EventResult) {
		if reject429.Load() {
			for _, ev := range events {
				if ev.Type == "sync.delta" {
					attempts429.Add(1)
					first429.Do(func() { close(first429Ch) })
					return http.StatusTooManyRequests, "common.rate_limited", nil
				}
			}
		}
		return http.StatusOK, channelhttp.CodeOK, nil
	})

	fb := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 703, FirstName: "Self", Username: "self_m3"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 2},
	}

	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:703",
		BoundTGID:  703,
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

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if svc.Service().State().Phase == "online" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	fb.mu.RLock()
	onUserUpdated := fb.cb.OnUserUpdated
	fb.mu.RUnlock()

	// Turn on HTTP 429 for sync.delta and fire 40 rapid contact updates.
	reject429.Store(true)
	for i := 1; i <= 40; i++ {
		if err := onUserUpdated(ctx, store.UserRecord{
			UserID:    "83838",
			FirstName: fmt.Sprintf("Name_%02d", i),
			IsContact: true,
		}); err != nil {
			t.Fatalf("OnUserUpdated %d: %v", i, err)
		}
	}

	// Wait for the first 429 attempt to hit the host.
	select {
	case <-first429Ch:
	case <-time.After(5 * time.Second):
		t.Fatal("expected initial sync.delta batch to hit host 429")
	}

	// Immediately sample attempts right after the 40 updates completed: MUST be bounded (<= 2), NEVER 40!
	got429 := attempts429.Load()
	if got429 > 2 {
		t.Fatalf("M3 violation: 40 rapid updates fired %d 429 requests (bypassed backoff!)", got429)
	}

	// Lift 429 WITHOUT sending any new events -> automatic retry timer MUST deliver Name_40!
	reject429.Store(false)
	deliveredFinal := false
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, ev := range getEvents() {
			if ev.Type == "sync.delta" && strings.Contains(string(ev.Data), "Name_40") {
				deliveredFinal = true
				break
			}
		}
		if deliveredFinal {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !deliveredFinal {
		t.Fatal("M3 violation: queued contact update Name_40 did not auto-deliver after 429 cleared")
	}
}

// TestM4BotOverflowPreservesSyncDeltaAndConflictTriggersFullSyncRequired reproduces Codex M4:
// (a) Bot MyChatMember + 503 + >10,000 messages -> sync.delta is protected during overflow AND overflow triggers fullSyncRequired;
// (b) Bot MyChatMember sync.delta receiving SyncConflict -> Bot emits deduplicated fullSyncRequired: true with current directory_seq.
func TestM4BotOverflowPreservesSyncDeltaAndConflictTriggersFullSyncRequired(t *testing.T) {
	t.Run("overflow_preserves_sync_delta_and_triggers_full_sync_required", func(t *testing.T) {
		ctx := context.Background()
		tmp := t.TempDir()
		st, err := store.Open(ctx, filepath.Join(tmp, "bot_m4_overflow.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		mm, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(tmp, "media")})
		defer mm.Close()

		tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/getMe") {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		}))
		defer tgSrv.Close()
		botClient, _ := botapi.NewClient("7123456:SYNTH_M4", botapi.WithBaseURL(tgSrv.URL))
		defer botClient.Close()

		var fail503 atomic.Bool
		fail503.Store(true)
		morningSrv, getEvents := startControllableMorningServer(t, func(events []model.Event) (int, string, []model.EventResult) {
			if fail503.Load() {
				return http.StatusServiceUnavailable, "common.unavailable", nil
			}
			return http.StatusOK, channelhttp.CodeOK, nil
		})

		now := time.Now()
		bs, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
			AccountID:         "bot:7123456",
			BoundTGID:         7123456,
			Label:             "Ops",
			MorningURL:        morningSrv.URL,
			MorningKey:        "test-key",
			StateDir:          filepath.Join(tmp, "state"),
			Store:             st,
			Media:             mm,
			BotClient:         botClient,
			Logger:            zerolog.Nop(),
			Now:               func() time.Time { return now },
			SyncDeltaBackoffs: []time.Duration{20 * time.Millisecond, 40 * time.Millisecond},
			EventMaxPending:   32,
		})
		if err != nil {
			t.Fatalf("NewBotService: %v", err)
		}
		defer bs.StopBackground()

		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() { _ = bs.Service().Run(runCtx) }()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if bs.Service().State().Phase == "online" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if err := bs.Bootstrap(runCtx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		// 1. Ingest MyChatMember (emits critical sync.delta for joined supergroup).
		if err := bs.ProcessUpdate(runCtx, &botapi.Update{
			UpdateID: 1,
			MyChatMember: &botapi.ChatMemberUpdated{
				Chat:          botapi.Chat{ID: -1000000000910, Type: "supergroup", Title: "M4 Overflow Group"},
				NewChatMember: botapi.ChatMember{Status: "member", User: botapi.User{ID: 7123456, IsBot: true}},
			},
		}); err != nil {
			t.Fatalf("MyChatMember: %v", err)
		}

		// 2. Flood ordinary message updates beyond EventMaxPending while host returns 503.
		batch := make([]botapi.Update, 60)
		for j := range batch {
			uid := int64(2 + j)
			batch[j] = botapi.Update{
				UpdateID: uid,
				Message: &botapi.Message{
					MessageID: uid,
					Date:      now.Unix(),
					Chat:      botapi.Chat{ID: 42, Type: "private", FirstName: "Alice"},
					From:      &botapi.User{ID: 42, FirstName: "Alice"},
					Text:      "flood",
				},
			}
		}
		if err := bs.ProcessUpdateBatch(runCtx, batch); err != nil {
			t.Fatalf("ProcessUpdateBatch overflow flood: %v", err)
		}

		// 3. Recover host and flush!
		fail503.Store(false)
		bs.FlushEvents(runCtx)

		// Verify BOTH: critical sync.delta was preserved (NOT evicted by ordinary messages) AND fullSyncRequired fired on overflow!
		var sawGroupDelta, sawFullSync bool
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			sawGroupDelta = false
			sawFullSync = false
			for _, ev := range getEvents() {
				if ev.Type != "sync.delta" {
					continue
				}
				var d model.SyncDelta
				if json.Unmarshal(ev.Data, &d) == nil {
					if d.FullSyncRequired {
						sawFullSync = true
					}
					for _, g := range d.Groups {
						if g.ID == "-1000000000910" {
							sawGroupDelta = true
						}
					}
				}
			}
			if sawGroupDelta && sawFullSync {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !sawGroupDelta {
			t.Fatal("M4 violation: critical sync.delta was evicted during ordinary message overflow")
		}
		if !sawFullSync {
			t.Fatal("M4 violation: BotService did not emit sync.delta{fullSyncRequired:true} after overflow recovery")
		}
	})

	t.Run("bot_sync_delta_conflict_triggers_deduplicated_full_sync_required", func(t *testing.T) {
		ctx := context.Background()
		tmp := t.TempDir()
		st, err := store.Open(ctx, filepath.Join(tmp, "bot_m4_conflict.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		mm, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(tmp, "media")})
		defer mm.Close()

		tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/getMe") {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		}))
		defer tgSrv.Close()
		botClient, _ := botapi.NewClient("7123456:SYNTH_M4C", botapi.WithBaseURL(tgSrv.URL))
		defer botClient.Close()

		morningSrv, getEvents := startControllableMorningServer(t, func(events []model.Event) (int, string, []model.EventResult) {
			results := make([]model.EventResult, len(events))
			for i, ev := range events {
				if ev.Type == "sync.delta" {
					var d model.SyncDelta
					if json.Unmarshal(ev.Data, &d) == nil && !d.FullSyncRequired {
						results[i] = model.EventResult{Notification: string(model.SyncConflict)}
						continue
					}
				}
				results[i] = model.EventResult{Notification: string(model.SyncAccepted)}
			}
			return http.StatusOK, channelhttp.CodeOK, results
		})

		now := time.Now()
		bs, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
			AccountID:         "bot:7123456",
			BoundTGID:         7123456,
			Label:             "Ops",
			MorningURL:        morningSrv.URL,
			MorningKey:        "test-key",
			StateDir:          filepath.Join(tmp, "state"),
			Store:             st,
			Media:             mm,
			BotClient:         botClient,
			Logger:            zerolog.Nop(),
			Now:               func() time.Time { return now },
			SyncDeltaBackoffs: []time.Duration{20 * time.Millisecond, 40 * time.Millisecond},
			EventMaxPending:   32,
		})
		if err != nil {
			t.Fatalf("NewBotService: %v", err)
		}
		defer bs.StopBackground()

		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() { _ = bs.Service().Run(runCtx) }()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if bs.Service().State().Phase == "online" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if err := bs.Bootstrap(runCtx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		if err := bs.ProcessUpdate(runCtx, &botapi.Update{
			UpdateID: 1,
			MyChatMember: &botapi.ChatMemberUpdated{
				Chat:          botapi.Chat{ID: -1000000000911, Type: "supergroup", Title: "M4 Conflict Group"},
				NewChatMember: botapi.ChatMember{Status: "member", User: botapi.User{ID: 7123456, IsBot: true}},
			},
		}); err != nil {
			t.Fatalf("MyChatMember: %v", err)
		}
		bs.FlushEvents(runCtx)

		wantSeq, err := st.DirectorySeq(ctx)
		if err != nil || wantSeq < 2 {
			t.Fatalf("DirectorySeq = (%d, %v), want >= 2", wantSeq, err)
		}

		var fullSyncSeq int64
		var fullSyncCount int
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			fullSyncCount = 0
			fullSyncSeq = 0
			for _, ev := range getEvents() {
				if ev.Type != "sync.delta" {
					continue
				}
				var d model.SyncDelta
				if json.Unmarshal(ev.Data, &d) == nil && d.FullSyncRequired {
					fullSyncCount++
					fullSyncSeq = d.Seq
				}
			}
			if fullSyncCount >= 1 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if fullSyncCount != 1 || fullSyncSeq != wantSeq {
			t.Fatalf("M4 conflict recovery: count=%d seq=%d, want count=1 seq=%d", fullSyncCount, fullSyncSeq, wantSeq)
		}
	})
}

// TestM5BotLocalCachedVideoReplyPreservesFileName reproduces Codex M5:
// Bot caches video msg 1 (type=video, name=clip.mp4), then receives reply text msg 2 ->
// BOTH emitted message.created AND message.list MUST preserve telegram.reply.fileName == "clip.mp4",
// while preserving caption & quote text on captioned/quoted replies.
func TestM5BotLocalCachedVideoReplyPreservesFileName(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "bot_m5.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	mm, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(tmp, "media")})
	defer mm.Close()

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/getMe") {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	defer tgSrv.Close()
	botClient, _ := botapi.NewClient("7123456:SYNTH_M5", botapi.WithBaseURL(tgSrv.URL))
	defer botClient.Close()

	morningSrv, getEvents := startCaptureMorningServer(t)
	now := time.Now()
	bs, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
		Label:      "Ops",
		MorningURL: morningSrv.URL,
		MorningKey: "test-key",
		StateDir:   filepath.Join(tmp, "state"),
		Store:      st,
		Media:      mm,
		BotClient:  botClient,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	defer bs.StopBackground()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = bs.Service().Run(runCtx) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if bs.Service().State().Phase == "online" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err := bs.Bootstrap(runCtx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	chat := botapi.Chat{ID: -1000000000955, Type: "supergroup", Title: "Video Chat"}
	sender := &botapi.User{ID: 1001, FirstName: "Alice"}

	videoMsg := &botapi.Message{
		MessageID: 1,
		Date:      now.Add(-10 * time.Second).Unix(),
		Chat:      chat,
		From:      sender,
		Video: &botapi.Video{
			FileID:       "vid_file_1",
			FileUniqueID: "vid_uniq_1",
			FileName:     "clip.mp4",
			MIMEType:     "video/mp4",
			Width:        1280,
			Height:       720,
			Duration:     5,
		},
	}
	captionedVideoMsg := &botapi.Message{
		MessageID: 3,
		Date:      now.Add(-8 * time.Second).Unix(),
		Chat:      chat,
		From:      sender,
		Caption:   "Demo recording",
		Video: &botapi.Video{
			FileID:       "vid_file_3",
			FileUniqueID: "vid_uniq_3",
			FileName:     "demo.mp4",
			MIMEType:     "video/mp4",
			Width:        1280,
			Height:       720,
			Duration:     8,
		},
	}
	if err := bs.ProcessUpdateBatch(runCtx, []botapi.Update{
		{UpdateID: 1, Message: videoMsg},
		{UpdateID: 2, Message: &botapi.Message{
			MessageID:      2,
			Date:           now.Add(-5 * time.Second).Unix(),
			Chat:           chat,
			From:           sender,
			Text:           "nice clip",
			ReplyToMessage: videoMsg,
		}},
		{UpdateID: 3, Message: captionedVideoMsg},
		{UpdateID: 4, Message: &botapi.Message{
			MessageID:      4,
			Date:           now.Add(-3 * time.Second).Unix(),
			Chat:           chat,
			From:           sender,
			Text:           "reply to captioned video",
			ReplyToMessage: captionedVideoMsg,
		}},
	}); err != nil {
		t.Fatalf("ProcessUpdateBatch: %v", err)
	}
	bs.FlushEvents(runCtx)

	// 1. Check emitted message.created event for msg 2 and msg 4.
	var evMsg2, evMsg4 *model.Message
	for _, ev := range getEvents() {
		if ev.Type != "message.created" {
			continue
		}
		var m model.Message
		if json.Unmarshal(ev.Data, &m) == nil {
			if m.ID == "2" {
				cp := m
				evMsg2 = &cp
			} else if m.ID == "4" {
				cp := m
				evMsg4 = &cp
			}
		}
	}
	if evMsg2 == nil || evMsg4 == nil {
		t.Fatalf("missing message.created events: msg2=%v msg4=%v", evMsg2 != nil, evMsg4 != nil)
	}
	checkReply := func(label string, m model.Message, wantFile, wantSnippet string) {
		t.Helper()
		var env contract.MessagePayloadEnvelope
		if err := json.Unmarshal(m.Payload, &env); err != nil || env.Telegram == nil || env.Telegram.Reply == nil {
			t.Fatalf("%s missing reply payload: %s", label, string(m.Payload))
		}
		if env.Telegram.Reply.FileName != wantFile {
			t.Errorf("%s Reply.FileName = %q, want %q", label, env.Telegram.Reply.FileName, wantFile)
		}
		if env.Telegram.Reply.Snippet != wantSnippet {
			t.Errorf("%s Reply.Snippet = %q, want %q", label, env.Telegram.Reply.Snippet, wantSnippet)
		}
	}
	checkReply("event msg 2", *evMsg2, "clip.mp4", "clip.mp4")
	checkReply("event msg 4", *evMsg4, "demo.mp4", "Demo recording")

	// 2. Check message.list returns the exact same Reply.FileName & Reply.Snippet!
	code, body := callUserToolJSON(t, bs.Service(), model.ToolMessageList, map[string]any{
		"sessionID": "-1000000000955",
		"before":    "END",
		"limit":     10,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list = (%d, %s)", code, body)
	}
	type msgListResp struct {
		Items []model.Message `json:"items"`
	}
	byID := make(map[string]model.Message)
	for _, m := range decodeToolData[msgListResp](t, body).Items {
		byID[m.ID] = m
	}
	checkReply("list msg 2", byID["2"], "clip.mp4", "clip.mp4")
	checkReply("list msg 4", byID["4"], "demo.mp4", "Demo recording")
}

// TestM1RunLoopDrainRetriesTransient503BeforeRecoverableRestart reproduces Codex M1 R2:
// Online host -> OnMessage commits msg 7 -> backend Wait immediately returns apply error ->
// first ReportEvents carrying message.created returns HTTP 503, second succeeds ->
// RunLoop's bounded Drain MUST retry within the 3s budget and deliver msg 7 exactly once!
func TestM1RunLoopDrainRetriesTransient503BeforeRecoverableRestart(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "telegram_m1_503.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	mm, err := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(tmp, "media")})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	defer mm.Close()

	var msgAttempts atomic.Int32
	morningSrv, getEvents := startControllableMorningServer(t, func(events []model.Event) (int, string, []model.EventResult) {
		for _, ev := range events {
			if ev.Type == "message.created" {
				if msgAttempts.Add(1) == 1 {
					return http.StatusServiceUnavailable, "common.unavailable", nil
				}
			}
		}
		return http.StatusOK, channelhttp.CodeOK, nil
	})

	failWait := make(chan error, 1)
	fb := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 707, FirstName: "Self", Username: "self_m1_503"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 2},
		waitFn: func(wCtx context.Context) error {
			select {
			case err := <-failWait:
				return err
			case <-wCtx.Done():
				return nil
			}
		},
	}

	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:707",
		BoundTGID:  707,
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

	loopErrCh := make(chan error, 1)
	go func() { loopErrCh <- svc.RunLoop(runCtx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		foundSelf := false
		for _, ev := range getEvents() {
			if ev.Type == "channel.updated" && strings.Contains(string(ev.Data), `"selfID":"707"`) {
				foundSelf = true
				break
			}
		}
		if foundSelf && svc.Service().State().Phase == "online" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	now := time.Now()
	fb.mu.RLock()
	onMessage := fb.cb.OnMessage
	fb.mu.RUnlock()
	if err := onMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{
			SessionID:      "8007",
			ChatType:       contract.ChatTypePrivate,
			TGID:           8007,
			PeerUserID:     "8007",
			Title:          "Bob",
			Membership:     contract.MembershipJoined,
			LastMsgID:      7,
			LastMsgTimeMS:  now.UnixMilli(),
			LastMsgPreview: "critical msg 7",
		},
		Message: store.MessageRecord{
			SessionID:   "8007",
			MsgID:       7,
			SenderID:    "8007",
			SenderName:  "Bob",
			TimestampMS: now.UnixMilli(),
			MsgType:     model.MessageTypeText,
			Visible:     true,
			Content:     "critical msg 7",
		},
	}, false); err != nil {
		t.Fatalf("OnMessage(7): %v", err)
	}

	failWait <- errors.New("simulated updates apply error")
	select {
	case loopErr := <-loopErrCh:
		if loopErr == nil {
			t.Fatal("expected RunLoop to return apply error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunLoop did not exit within 5s after backend Wait error")
	}

	createdCount := 0
	for _, ev := range getEvents() {
		if ev.Type == "message.created" && strings.Contains(string(ev.Data), `"id":"7"`) {
			createdCount++
		}
	}
	if createdCount != 1 || msgAttempts.Load() != 2 {
		t.Fatalf("M1 R2 violation: createdCount=%d attempts=%d, want (1, 2)", createdCount, msgAttempts.Load())
	}
}

// TestM4DelayedNormalConflictWhileRecoveryInFlightNeverDuplicates reproduces Codex M4 R2:
//  1. Normal sync.delta(seq=2) returns conflict -> schedules recovery.
//  2. Normal sync.delta(seq=3) conflict response is delayed until AFTER sync.delta(seq=3, fullSyncRequired=true)
//     is already in-flight and waiting for host acceptance.
//  3. Delayed normal seq=3 conflict MUST NOT reset inFlight or enqueue a duplicate seq=3 recovery notification!
//  4. Also verifies that if the recovery notification ITSELF returns conflict, it DOES retry per N1.
func TestM4DelayedNormalConflictWhileRecoveryInFlightNeverDuplicates(t *testing.T) {
	t.Run("delayed_normal_conflict_does_not_duplicate_in_flight_recovery", func(t *testing.T) {
		ctx := context.Background()
		tmp := t.TempDir()
		st, err := store.Open(ctx, filepath.Join(tmp, "bot_m4_r2.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		mm, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(tmp, "media")})
		defer mm.Close()

		tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/getMe") {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		}))
		defer tgSrv.Close()
		botClient, _ := botapi.NewClient("7123456:SYNTH_M4R2", botapi.WithBaseURL(tgSrv.URL))
		defer botClient.Close()

		recoveryStarted := make(chan struct{})
		releaseRecovery := make(chan struct{})
		var recoveryOnce sync.Once
		var fullSyncSent atomic.Int32

		morningSrv, getEvents := startControllableMorningServer(t, func(events []model.Event) (int, string, []model.EventResult) {
			results := make([]model.EventResult, len(events))
			for i, ev := range events {
				if ev.Type == "sync.delta" {
					var d model.SyncDelta
					if json.Unmarshal(ev.Data, &d) == nil {
						if d.FullSyncRequired {
							fullSyncSent.Add(1)
							recoveryOnce.Do(func() {
								close(recoveryStarted)
								<-releaseRecovery
							})
							results[i] = model.EventResult{Notification: string(model.SyncAccepted)}
							continue
						}
						if d.Seq == 3 {
							// Delay normal seq=3 conflict past the 40ms recovery timer so seq=3 recovery
							// is already enqueued with inFlight=true BEFORE seq=3 conflict returns (exact Codex M4 R2 timeline!).
							time.Sleep(80 * time.Millisecond)
						}
						results[i] = model.EventResult{Notification: string(model.SyncConflict)}
						continue
					}
				}
				results[i] = model.EventResult{Notification: string(model.SyncAccepted)}
			}
			return http.StatusOK, channelhttp.CodeOK, results
		})

		now := time.Now()
		bs, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
			AccountID:         "bot:7123456",
			BoundTGID:         7123456,
			Label:             "Ops",
			MorningURL:        morningSrv.URL,
			MorningKey:        "test-key",
			StateDir:          filepath.Join(tmp, "state"),
			Store:             st,
			Media:             mm,
			BotClient:         botClient,
			Logger:            zerolog.Nop(),
			Now:               func() time.Time { return now },
			SyncDeltaBackoffs: []time.Duration{40 * time.Millisecond, 60 * time.Millisecond},
		})
		if err != nil {
			t.Fatalf("NewBotService: %v", err)
		}
		defer bs.StopBackground()

		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() { _ = bs.Service().Run(runCtx) }()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if bs.Service().State().Phase == "online" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if err := bs.Bootstrap(runCtx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		// Group 1 -> normal sync.delta(seq=2) -> conflict -> schedules recovery in 40ms.
		if err := bs.ProcessUpdate(runCtx, &botapi.Update{
			UpdateID: 1,
			MyChatMember: &botapi.ChatMemberUpdated{
				Chat:          botapi.Chat{ID: -1000000000921, Type: "supergroup", Title: "Group One"},
				NewChatMember: botapi.ChatMember{Status: "member", User: botapi.User{ID: 7123456, IsBot: true}},
			},
		}); err != nil {
			t.Fatalf("MyChatMember 1: %v", err)
		}
		bs.FlushEvents(runCtx)

		// Group 2 -> normal sync.delta(seq=3) arrives right around recovery enqueue, getting conflict too.
		if err := bs.ProcessUpdate(runCtx, &botapi.Update{
			UpdateID: 2,
			MyChatMember: &botapi.ChatMemberUpdated{
				Chat:          botapi.Chat{ID: -1000000000922, Type: "supergroup", Title: "Group Two"},
				NewChatMember: botapi.ChatMember{Status: "member", User: botapi.User{ID: 7123456, IsBot: true}},
			},
		}); err != nil {
			t.Fatalf("MyChatMember 2: %v", err)
		}

		// Wait until first fullSyncRequired is in-flight inside host handler.
		select {
		case <-recoveryStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("expected fullSyncRequired recovery to start")
		}

		// Hold in-flight recovery open longer than 2x second backoff (60ms) so any buggy reset+re-enqueue would fire!
		time.Sleep(180 * time.Millisecond)
		close(releaseRecovery)
		bs.FlushEvents(runCtx)
		// Wait another full backoff window to ensure no trailing duplicate fires.
		time.Sleep(120 * time.Millisecond)
		bs.FlushEvents(runCtx)

		var fullSyncSeqs []int64
		for _, ev := range getEvents() {
			if ev.Type != "sync.delta" {
				continue
			}
			var d model.SyncDelta
			if json.Unmarshal(ev.Data, &d) == nil && d.FullSyncRequired {
				fullSyncSeqs = append(fullSyncSeqs, d.Seq)
			}
		}
		if len(fullSyncSeqs) != 1 || fullSyncSeqs[0] != 3 {
			t.Fatalf("M4 R2 violation: fullSyncRequired seqs = %v (sent=%d), want exactly [3]", fullSyncSeqs, fullSyncSent.Load())
		}
	})

	t.Run("recovery_conflict_itself_retries_until_accepted", func(t *testing.T) {
		ctx := context.Background()
		tmp := t.TempDir()
		st, err := store.Open(ctx, filepath.Join(tmp, "bot_m4_r2_retry.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		mm, _ := media.NewManager(media.Options{Store: st, MediaDir: filepath.Join(tmp, "media")})
		defer mm.Close()

		tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/getMe") {
				_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		}))
		defer tgSrv.Close()
		botClient, _ := botapi.NewClient("7123456:SYNTH_M4R2B", botapi.WithBaseURL(tgSrv.URL))
		defer botClient.Close()

		var recoveryAttempts atomic.Int32
		morningSrv, _ := startControllableMorningServer(t, func(events []model.Event) (int, string, []model.EventResult) {
			results := make([]model.EventResult, len(events))
			for i, ev := range events {
				if ev.Type == "sync.delta" {
					var d model.SyncDelta
					if json.Unmarshal(ev.Data, &d) == nil {
						if d.FullSyncRequired {
							if recoveryAttempts.Add(1) == 1 {
								results[i] = model.EventResult{Notification: string(model.SyncConflict)}
								continue
							}
							results[i] = model.EventResult{Notification: string(model.SyncAccepted)}
							continue
						}
						results[i] = model.EventResult{Notification: string(model.SyncConflict)}
						continue
					}
				}
				results[i] = model.EventResult{Notification: string(model.SyncAccepted)}
			}
			return http.StatusOK, channelhttp.CodeOK, results
		})

		now := time.Now()
		bs, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
			AccountID:         "bot:7123456",
			BoundTGID:         7123456,
			Label:             "Ops",
			MorningURL:        morningSrv.URL,
			MorningKey:        "test-key",
			StateDir:          filepath.Join(tmp, "state"),
			Store:             st,
			Media:             mm,
			BotClient:         botClient,
			Logger:            zerolog.Nop(),
			Now:               func() time.Time { return now },
			SyncDeltaBackoffs: []time.Duration{25 * time.Millisecond, 35 * time.Millisecond},
		})
		if err != nil {
			t.Fatalf("NewBotService: %v", err)
		}
		defer bs.StopBackground()

		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() { _ = bs.Service().Run(runCtx) }()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if bs.Service().State().Phase == "online" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if err := bs.Bootstrap(runCtx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		if err := bs.ProcessUpdate(runCtx, &botapi.Update{
			UpdateID: 1,
			MyChatMember: &botapi.ChatMemberUpdated{
				Chat:          botapi.Chat{ID: -1000000000923, Type: "supergroup", Title: "Retry Group"},
				NewChatMember: botapi.ChatMember{Status: "member", User: botapi.User{ID: 7123456, IsBot: true}},
			},
		}); err != nil {
			t.Fatalf("MyChatMember: %v", err)
		}

		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && recoveryAttempts.Load() < 2 {
			time.Sleep(20 * time.Millisecond)
		}
		if recoveryAttempts.Load() != 2 {
			t.Fatalf("recoveryAttempts = %d, want 2 (1st conflict -> 2nd accepted)", recoveryAttempts.Load())
		}
	})
}
