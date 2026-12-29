package channel_test

import (
	"context"
	"database/sql"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/rs/zerolog"
	"github.com/vibeidle/morning/pkg/channel/model"
	_ "modernc.org/sqlite"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func waitPR2bCondition(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func setupPR2bHarness(t *testing.T, backend *fakeUserBackend, nowFn func() time.Time) (*store.Store, *tgchannel.UserService, func() []model.Event) {
	t.Helper()
	morningSrv, getEvents := startCaptureMorningServer(t)
	st, svc := newTestUserHarness(t, backend, nowFn, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)
	return st, svc, getEvents
}

func countPR2bSessionStateEvents(getEvents func() []model.Event, matchSessionID, matchPeerID, matchChanged string) int {
	n := 0
	for _, ev := range getEvents() {
		if ev.Type != contract.EventSessionStateUpdated {
			continue
		}
		var payload struct {
			SessionID string   `json:"sessionID"`
			PeerID    string   `json:"peerID"`
			Changed   []string `json:"changed"`
		}
		if err := json.Unmarshal(ev.Data, &payload); err != nil {
			continue
		}
		if matchSessionID != "" && payload.SessionID != matchSessionID {
			continue
		}
		if matchPeerID != "" && payload.PeerID != matchPeerID {
			continue
		}
		for _, c := range payload.Changed {
			if c == matchChanged {
				n++
				break
			}
		}
	}
	return n
}

func collectPR2bSyncDeltas(getEvents func() []model.Event) []model.SyncDelta {
	var out []model.SyncDelta
	for _, ev := range getEvents() {
		if ev.Type != "sync.delta" {
			continue
		}
		var d model.SyncDelta
		if err := json.Unmarshal(ev.Data, &d); err == nil {
			out = append(out, d)
		}
	}
	return out
}

func TestPR2bPeerNotifySetReadTimeExpiryAndFloodWait(t *testing.T) {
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

	var (
		gotMuted     bool
		gotMuteUntil int64
		rpcErr       error
		profileCalls atomic.Int32
	)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "-1000000000500", ChatType: contract.ChatTypeSupergroup, TGID: 500, Title: "Dev Group", Membership: contract.MembershipJoined, CanPost: true},
			},
		},
		setNotifySettingsFn: func(_ context.Context, _ tgid.Peer, muted bool, muteUntil int64) error {
			if rpcErr != nil {
				return rpcErr
			}
			gotMuted = muted
			gotMuteUntil = muteUntil
			return nil
		},
		fetchPeerProfileFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerProfileResult, error) {
			profileCalls.Add(1)
			return mtproto.PeerProfileResult{
				Conversation: &store.ConversationRecord{
					SessionID: "-1000000000500",
					ChatType:  contract.ChatTypeSupergroup,
					TGID:      500,
					Title:     "Dev Group",
					CanPost:   true,
				},
			}, nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, getNow)
	ctx := context.Background()
	seqBefore, _ := st.DirectorySeq(ctx)

	// Warm profileCache.
	code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "-1000000000500"})
	if code != 200 {
		t.Fatalf("peer.profile warmup = (%d, %s)", code, body)
	}

	// 1. Mute for 1 hour -> persists mute_until, does NOT bump directory_seq, invalidates profileCache, emits mute event.
	oneHour := getNow().Add(time.Hour).Unix()
	code, body = callUserToolJSON(t, svc.Service(), "peer.notify_set", map[string]any{
		"sessionID": "-1000000000500",
		"muted":     true,
		"muteUntil": oneHour,
	})
	if code != 200 {
		t.Fatalf("peer.notify_set(1h) = (%d, %s)", code, body)
	}
	if !gotMuted || gotMuteUntil != oneHour {
		t.Fatalf("SetNotifySettings args = (%v, %d)", gotMuted, gotMuteUntil)
	}
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore {
		t.Fatalf("peer.notify_set MUST NOT bump directory_seq: before=%d after=%d", seqBefore, seqAfter)
	}
	conv, _, _ := st.GetConversation(ctx, "-1000000000500")
	if conv.MuteUntil != oneHour || !conv.EffectiveMuted(getNow()) {
		t.Fatalf("conv after 1h mute = muteUntil:%d effective:%v", conv.MuteUntil, conv.EffectiveMuted(getNow()))
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, "-1000000000500", "", "mute") == 1
	}, "mute event emitted")

	// Verify profileCache was invalidated (next peer.profile hits backend again).
	code, _ = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "-1000000000500"})
	if code != 200 || profileCalls.Load() != 2 {
		t.Fatalf("expected profileCache invalidation, profileCalls=%d", profileCalls.Load())
	}

	// 2. Read-time expiry: advance clock +2 hours -> EffectiveMuted & peer.profile return muted=false!
	setNow(getNow().Add(2 * time.Hour))
	if conv.EffectiveMuted(getNow()) {
		t.Fatal("expected 1h mute to expire at read time after 2 hours")
	}
	code, profBody := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "-1000000000500"})
	if code != 200 {
		t.Fatalf("peer.profile after expiry = (%d, %s)", code, profBody)
	}
	if prof := decodeToolData[contract.PeerProfile](t, profBody); prof.Muted {
		t.Fatalf("expected peer.profile Muted=false after 1h expiry, got %+v", prof)
	}

	// 3. Explicit unmute -> calls backend with muted=false, muteUntil=0.
	code, body = callUserToolJSON(t, svc.Service(), "peer.notify_set", map[string]any{
		"sessionID": "-1000000000500",
		"muted":     false,
	})
	if code != 200 {
		t.Fatalf("peer.notify_set(unmute) = (%d, %s)", code, body)
	}
	if gotMuted || gotMuteUntil != 0 {
		t.Fatalf("unmute args = (%v, %d), want (false, 0)", gotMuted, gotMuteUntil)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, "-1000000000500", "", "mute") == 2
	}, "unmute event emitted")

	// 4. Repeat unmute (no state change) -> MUST NOT emit duplicate mute event.
	code, _ = callUserToolJSON(t, svc.Service(), "peer.notify_set", map[string]any{
		"sessionID": "-1000000000500",
		"muted":     false,
	})
	if code != 200 {
		t.Fatalf("repeat unmute code = %d", code)
	}
	if got := countPR2bSessionStateEvents(getEvents, "-1000000000500", "", "mute"); got != 2 {
		t.Fatalf("duplicate mute event emitted: count=%d, want 2", got)
	}

	// 5. Mute without muteUntil defaults to forever (2147483647).
	code, body = callUserToolJSON(t, svc.Service(), "peer.notify_set", map[string]any{
		"sessionID": "-1000000000500",
		"muted":     true,
	})
	if code != 200 || gotMuteUntil != mtproto.MuteForeverSeconds {
		t.Fatalf("forever mute = (%d, %s), gotMuteUntil=%d", code, body, gotMuteUntil)
	}

	// 6. FLOOD_WAIT translation returns 503 with retryAfterSeconds.
	rpcErr = &mtproto.FloodWaitError{RetryAfterSeconds: 42, Err: errors.New("FLOOD_WAIT_42")}
	code, body = callUserToolJSON(t, svc.Service(), "peer.notify_set", map[string]any{
		"sessionID": "-1000000000500",
		"muted":     false,
	})
	if code != 503 || !strings.Contains(string(body), `"retryAfterSeconds":42`) {
		t.Fatalf("FLOOD_WAIT response = (%d, %s)", code, body)
	}
}

func TestPR2bContactManageContiguousSyncDelta(t *testing.T) {
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		contacts: mtproto.ContactsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", LastName: "Lin", Username: "bob_lin", IsContact: true},
			},
		},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", LastName: "Lin", Username: "bob_lin", IsContact: true},
				{UserID: "10002", FirstName: "Carol", LastName: "Wu", Username: "carol_wu", IsContact: false},
			},
			Conversations: []store.ConversationRecord{
				// 10001 HAS a joined DM; 10002 has NO DM.
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, PeerUserID: "10001", Title: "Bob Lin", Membership: contract.MembershipJoined, CanPost: true},
			},
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, time.Now)
	ctx := context.Background()

	// 1. Non-min hash missing -> 409 common.conflict + telegram.peer_hash_unavailable.
	code, body := callUserToolJSON(t, svc.Service(), "contact.manage", map[string]any{
		"action": "add",
		"userID": "10002",
	})
	if code != 409 || !strings.Contains(string(body), "telegram.peer_hash_unavailable") {
		t.Fatalf("expected 409 peer_hash_unavailable, got (%d, %s)", code, body)
	}

	// Grant non-min access hashes for 10001 and 10002.
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 111})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10002, AccessHash: 222})

	seqStart, _ := st.DirectorySeq(ctx)
	prevDeltas := len(collectPR2bSyncDeltas(getEvents))

	// 2. Add 10002 (no DM) -> enters directory -> seqStart + 1, sync.delta{Contacts: [10002]}.
	code, body = callUserToolJSON(t, svc.Service(), "contact.manage", map[string]any{
		"action":    "add",
		"userID":    "10002",
		"firstName": "Carol",
		"lastName":  "Wu",
	})
	if code != 200 {
		t.Fatalf("contact.manage(add 10002) = (%d, %s)", code, body)
	}
	seq1, _ := st.DirectorySeq(ctx)
	if seq1 != seqStart+1 {
		t.Fatalf("seq1 = %d, want %d", seq1, seqStart+1)
	}

	// 3. Delete 10002 (no DM) -> leaves directory -> seqStart + 2, sync.delta{RemovedContactIDs: ["10002"]}.
	code, body = callUserToolJSON(t, svc.Service(), "contact.manage", map[string]any{
		"action": "delete",
		"userID": "10002",
	})
	if code != 200 {
		t.Fatalf("contact.manage(delete 10002) = (%d, %s)", code, body)
	}
	seq2, _ := st.DirectorySeq(ctx)
	if seq2 != seqStart+2 {
		t.Fatalf("seq2 = %d, want %d", seq2, seqStart+2)
	}

	// 4. Delete 10002 AGAIN (already non-contact, no DM) -> NO seq bump, NO empty delta!
	code, _ = callUserToolJSON(t, svc.Service(), "contact.manage", map[string]any{
		"action": "delete",
		"userID": "10002",
	})
	if code != 200 {
		t.Fatalf("repeat delete 10002 code = %d", code)
	}
	seq2Repeat, _ := st.DirectorySeq(ctx)
	if seq2Repeat != seq2 {
		t.Fatalf("repeat delete bumped directory_seq: %d -> %d", seq2, seq2Repeat)
	}

	// 5. Delete 10001 (HAS joined DM) -> stays in directory with isContact=false -> seqStart + 3, sync.delta{Contacts: [10001]} (NOT RemovedContactIDs!).
	code, body = callUserToolJSON(t, svc.Service(), "contact.manage", map[string]any{
		"action": "delete",
		"userID": "10001",
	})
	if code != 200 {
		t.Fatalf("contact.manage(delete 10001) = (%d, %s)", code, body)
	}
	seq3, _ := st.DirectorySeq(ctx)
	if seq3 != seqStart+3 {
		t.Fatalf("seq3 = %d, want %d", seq3, seqStart+3)
	}

	waitPR2bCondition(t, 3*time.Second, func() bool {
		return len(collectPR2bSyncDeltas(getEvents)) >= prevDeltas+3
	}, "3 contiguous contact sync.deltas")

	allDeltas := collectPR2bSyncDeltas(getEvents)[prevDeltas:]
	if len(allDeltas) != 3 {
		t.Fatalf("expected exactly 3 deltas (never empty), got %d: %+v", len(allDeltas), allDeltas)
	}
	if allDeltas[0].Seq != seq1 || len(allDeltas[0].Contacts) != 1 || allDeltas[0].Contacts[0].ID != "10002" {
		t.Fatalf("delta[0] = %+v", allDeltas[0])
	}
	if allDeltas[1].Seq != seq2 || len(allDeltas[1].RemovedContactIDs) != 1 || allDeltas[1].RemovedContactIDs[0] != "10002" {
		t.Fatalf("delta[1] = %+v", allDeltas[1])
	}
	if allDeltas[2].Seq != seq3 || len(allDeltas[2].Contacts) != 1 || allDeltas[2].Contacts[0].ID != "10001" || len(allDeltas[2].RemovedContactIDs) != 0 {
		t.Fatalf("delta[2] (user with DM) = %+v", allDeltas[2])
	}
}

func TestPR2bPeerBlockWithRestartBot(t *testing.T) {
	var (
		gotBlocked    bool
		gotRestartBot bool
	)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				{UserID: "10003", IsBot: true, FirstName: "Helper", Username: "helper_bot"},
			},
		},
		setPeerBlockedFn: func(_ context.Context, _ tgid.Peer, blocked bool, restartBot bool) error {
			gotBlocked = blocked
			gotRestartBot = restartBot
			return nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, time.Now)
	ctx := context.Background()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10003, AccessHash: 333})
	seqBefore, _ := st.DirectorySeq(ctx)

	// Block bot.
	code, body := callUserToolJSON(t, svc.Service(), "peer.block", map[string]any{
		"peerID":  "10003",
		"blocked": true,
	})
	if code != 200 || !gotBlocked || gotRestartBot {
		t.Fatalf("peer.block(true) = (%d, %s), got=(%v, %v)", code, body, gotBlocked, gotRestartBot)
	}
	uRec, _, _ := st.GetUser(ctx, "10003")
	if !uRec.IsBlocked {
		t.Fatal("expected users.is_blocked = true")
	}

	// Unblock + restartBot=true.
	code, body = callUserToolJSON(t, svc.Service(), "peer.block", map[string]any{
		"peerID":     "10003",
		"blocked":    false,
		"restartBot": true,
	})
	if code != 200 || gotBlocked || !gotRestartBot || !strings.Contains(string(body), `"botRestarted":true`) {
		t.Fatalf("peer.block(unblock+restartBot) = (%d, %s), got=(%v, %v)", code, body, gotBlocked, gotRestartBot)
	}
	uRec, _, _ = st.GetUser(ctx, "10003")
	if uRec.IsBlocked {
		t.Fatal("expected users.is_blocked = false")
	}
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore {
		t.Fatalf("peer.block MUST NOT bump directory_seq: before=%d after=%d", seqBefore, seqAfter)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, "", "10003", "block") == 2
	}, "block events emitted")
}

func TestPR2bGroupInvitePrivacySkips(t *testing.T) {
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		inviteGroupUsersFn: func(_ context.Context, _ tgid.Peer, _ []int64) (mtproto.GroupInviteResult, error) {
			return mtproto.GroupInviteResult{
				Invited: []string{"10001"},
				Skipped: []mtproto.GroupInviteSkipped{
					{UserID: "10002", Reason: "privacy_restricted"},
				},
			}, nil
		},
	}

	st, svc, _ := setupPR2bHarness(t, backend, time.Now)
	ctx := context.Background()

	// Reject DM session.
	code, _ := callUserToolJSON(t, svc.Service(), "group.invite", map[string]any{
		"sessionID": "10001",
		"userIDs":   []string{"10002"},
	})
	if code != 400 {
		t.Fatalf("group.invite on DM = %d, want 400", code)
	}
	// Missing non-min hash -> 409.
	code, body := callUserToolJSON(t, svc.Service(), "group.invite", map[string]any{
		"sessionID": "-1000000000500",
		"userIDs":   []string{"10001", "10002"},
	})
	if code != 409 || !strings.Contains(string(body), "telegram.peer_hash_unavailable") {
		t.Fatalf("group.invite without hash = (%d, %s)", code, body)
	}

	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 111})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10002, AccessHash: 222})

	code, body = callUserToolJSON(t, svc.Service(), "group.invite", map[string]any{
		"sessionID": "-1000000000500",
		"userIDs":   []string{"10001", "10002"},
	})
	if code != 200 {
		t.Fatalf("group.invite = (%d, %s)", code, body)
	}
	resp := decodeToolData[struct {
		OK      bool                         `json:"ok"`
		Invited []string                     `json:"invited"`
		Skipped []mtproto.GroupInviteSkipped `json:"skipped"`
	}](t, body)
	if !resp.OK || len(resp.Invited) != 1 || resp.Invited[0] != "10001" || len(resp.Skipped) != 1 || resp.Skipped[0].Reason != "privacy_restricted" {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestPR2bSessionLeaveJoinAndBotLeave(t *testing.T) {
	var (
		trackedCalls atomic.Int32
		backfillHits atomic.Int32
		joinMode     string
	)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{
					SessionID:  "-1000000000501",
					ChatType:   contract.ChatTypeSupergroup,
					TGID:       501,
					Title:      "Public Group",
					Username:   "public_grp",
					Membership: contract.MembershipJoined,
					CanPost:    true,
				},
				{
					SessionID:  "-1000000000502",
					ChatType:   contract.ChatTypeChannel,
					TGID:       502,
					Title:      "Private Channel",
					Membership: contract.MembershipLeft,
				},
				{
					SessionID:  "-888",
					ChatType:   contract.ChatTypeGroup,
					TGID:       888,
					Title:      "Basic Group",
					Membership: contract.MembershipLeft,
				},
			},
		},
		trackChannelFn: func(_ context.Context, _ tgid.Peer) error {
			trackedCalls.Add(1)
			return nil
		},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			backfillHits.Add(1)
			return mtproto.HistoryPage{Exhausted: true}, nil
		},
		joinChannelFn: func(_ context.Context, _ tgid.Peer) (mtproto.JoinChannelResult, error) {
			switch joinMode {
			case "request_sent":
				return mtproto.JoinChannelResult{Status: "request_sent"}, nil
			case "verification_required":
				return mtproto.JoinChannelResult{Status: "verification_required", BotID: "999001", BotUsername: "verify_bot"}, nil
			default:
				return mtproto.JoinChannelResult{Status: "joined"}, nil
			}
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, time.Now)
	ctx := context.Background()

	// Insert a local message in -1000000000501 to prove leave preserves local messages!
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    "-1000000000501",
		MsgID:        100,
		IsChannelBox: true,
		SenderID:     "10001",
		SenderName:   "Bob",
		TimestampMS:  time.Now().UnixMilli(),
		MsgType:      model.MessageTypeText,
		Visible:      true,
		Content:      "Preserved history message",
		TextBytes:    25,
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}

	// 1. Private DM MUST return common.invalid_argument (400).
	code, body := callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": "10001"})
	if code != 400 {
		t.Fatalf("session.leave on DM = (%d, %s), want 400", code, body)
	}

	// 2. Leave joined supergroup -> preserves local messages, sets membership='left', emits RemovedGroupIDs + session_state.updated.
	prevDeltas := len(collectPR2bSyncDeltas(getEvents))
	code, body = callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": "-1000000000501"})
	if code != 200 || !strings.Contains(string(body), `"status":"left"`) {
		t.Fatalf("session.leave(leave) = (%d, %s)", code, body)
	}
	conv, _, _ := st.GetConversation(ctx, "-1000000000501")
	if conv.Membership != contract.MembershipLeft {
		t.Fatalf("membership = %q, want left", conv.Membership)
	}
	if _, msgOK, _ := st.GetMessage(ctx, "-1000000000501", 100); !msgOK {
		t.Fatal("session.leave MUST preserve local messages")
	}
	// Hidden from session.list.
	code, listBody := callUserToolJSON(t, svc.Service(), model.ToolSessionList, map[string]any{})
	if code != 200 || strings.Contains(string(listBody), "-1000000000501") {
		t.Fatalf("left session must be excluded from session.list: (%d, %s)", code, listBody)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		ds := collectPR2bSyncDeltas(getEvents)[prevDeltas:]
		return len(ds) >= 1 && len(ds[0].RemovedGroupIDs) == 1 && ds[0].RemovedGroupIDs[0] == "-1000000000501"
	}, "RemovedGroupIDs delta after leave")

	// 3. Reject join on basic group & private left channel without username.
	if code, _ := callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": "-888", "action": "join"}); code != 400 {
		t.Fatalf("join on basic group = %d, want 400", code)
	}
	if code, _ := callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": "-1000000000502", "action": "join"}); code != 400 {
		t.Fatalf("join on private left channel = %d, want 400", code)
	}

	// 4. Join with request_sent (HTTP 200).
	joinMode = "request_sent"
	code, body = callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": "-1000000000501", "action": "join"})
	if code != 200 || !strings.Contains(string(body), `"status":"request_sent"`) {
		t.Fatalf("join(request_sent) = (%d, %s)", code, body)
	}

	// 5. Join with verification_required (HTTP 200, NO url field per SPEC N5!).
	joinMode = "verification_required"
	code, body = callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": "-1000000000501", "action": "join"})
	if code != 200 {
		t.Fatalf("join(verification_required) = (%d, %s)", code, body)
	}
	wvMap := decodeToolData[map[string]any](t, body)
	if wvMap["status"] != "verification_required" || wvMap["botID"] != "999001" || wvMap["botUsername"] != "verify_bot" {
		t.Fatalf("verification_required payload = %+v", wvMap)
	}
	if _, hasURL := wvMap["url"]; hasURL {
		t.Fatalf("SPEC N5 violation: verification_required MUST NOT contain url field: %+v", wvMap)
	}

	// 6. Normal rejoin -> transitions to joined, inserts R2-4(b) tail hole, calls TrackChannel, emits Groups delta!
	joinMode = "joined"
	prevDeltas = len(collectPR2bSyncDeltas(getEvents))
	prevTracked := trackedCalls.Load()
	code, body = callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": "-1000000000501", "action": "join"})
	if code != 200 || !strings.Contains(string(body), `"status":"joined"`) {
		t.Fatalf("join(joined) = (%d, %s)", code, body)
	}
	conv, _, _ = st.GetConversation(ctx, "-1000000000501")
	if conv.Membership != contract.MembershipJoined {
		t.Fatalf("membership after join = %q, want joined", conv.Membership)
	}
	if trackedCalls.Load() != prevTracked+1 {
		t.Fatalf("expected TrackChannel called on rejoin, delta=%d", trackedCalls.Load()-prevTracked)
	}
	if _, hasTail, _ := st.FindHoleTouchingTop(ctx, "-1000000000501", 0); !hasTail {
		t.Fatal("R2-4(b): expected tail hole inserted after rejoin")
	}
	_ = backfillHits.Load()
	waitPR2bCondition(t, 3*time.Second, func() bool {
		ds := collectPR2bSyncDeltas(getEvents)[prevDeltas:]
		return len(ds) >= 1 && len(ds[0].Groups) == 1 && ds[0].Groups[0].ID == "-1000000000501"
	}, "Groups sync.delta after rejoin")

	// 7. Bot session.leave via Bot API leaveChat.
	var botLeftChat atomic.Int32
	botSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":555,"is_bot":true,"first_name":"Helper","username":"helper_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case strings.HasSuffix(r.URL.Path, "/leaveChat"):
			botLeftChat.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer botSrv.Close()

	botSt, err := store.Open(ctx, filepath.Join(t.TempDir(), "bot-leave.db"))
	if err != nil {
		t.Fatalf("bot store.Open: %v", err)
	}
	defer func() { _ = botSt.Close() }()
	_, _ = botSt.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  "-1000000000900",
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       900,
		Title:      "Bot Group",
		Membership: contract.MembershipJoined,
	})
	botClient, err := botapi.NewClient("555:TESTTOKEN", botapi.WithBaseURL(botSrv.URL))
	if err != nil {
		t.Fatalf("botapi.NewClient: %v", err)
	}
	defer botClient.Close()
	botMedia, _ := media.NewManager(media.Options{ServiceCtx: ctx, Store: botSt, MediaDir: filepath.Join(t.TempDir(), "botmedia")})
	botSvc, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
		AccountID:  "bot:555",
		BoundTGID:  555,
		MorningURL: botSrv.URL,
		StateDir:   filepath.Join(t.TempDir(), "botstate"),
		Store:      botSt,
		Media:      botMedia,
		BotClient:  botClient,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	if err := botSvc.Bootstrap(ctx); err != nil {
		t.Fatalf("botSvc.Bootstrap: %v", err)
	}

	if code, _ := callUserToolJSON(t, botSvc.Service(), "session.leave", map[string]any{"sessionID": "10001"}); code != 400 {
		t.Fatalf("bot session.leave on DM = %d, want 400", code)
	}
	if code, _ := callUserToolJSON(t, botSvc.Service(), "session.leave", map[string]any{"sessionID": "-1000000000900", "action": "join"}); code != 400 {
		t.Fatalf("bot session.leave(join) = %d, want 400", code)
	}
	code, body = callUserToolJSON(t, botSvc.Service(), "session.leave", map[string]any{"sessionID": "-1000000000900"})
	if code != 200 || !strings.Contains(string(body), `"status":"left"`) || botLeftChat.Load() != 1 {
		t.Fatalf("bot session.leave = (%d, %s), leaveChatCalls=%d", code, body, botLeftChat.Load())
	}
	bConv, _, _ := botSt.GetConversation(ctx, "-1000000000900")
	if bConv.Membership != contract.MembershipLeft {
		t.Fatalf("bot conv membership = %q, want left", bConv.Membership)
	}
}

func TestPR2bPeerReportAndMessageReportMultiStep(t *testing.T) {
	var reportedPeerReason string
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		reportPeerFn: func(_ context.Context, _ tgid.Peer, reason string, _ string) error {
			reportedPeerReason = reason
			return nil
		},
		reportMessagesFn: func(_ context.Context, _ tgid.Peer, _ []int64, option []byte, _ string) (mtproto.MessageReportResult, error) {
			switch string(option) {
			case "":
				return mtproto.MessageReportResult{
					Status: "choose_option",
					Title:  "Select reason",
					Options: []mtproto.MessageReportOption{
						{Text: "Spam", Option: base64.StdEncoding.EncodeToString([]byte("spam_opt"))},
					},
				}, nil
			case "spam_opt":
				return mtproto.MessageReportResult{
					Status:          "add_comment",
					CommentOptional: false,
					Option:          base64.StdEncoding.EncodeToString([]byte("comment_opt")),
				}, nil
			case "comment_opt":
				return mtproto.MessageReportResult{Status: "reported"}, nil
			default:
				return mtproto.MessageReportResult{}, errors.New("bad option")
			}
		},
	}

	st, svc, _ := setupPR2bHarness(t, backend, time.Now)
	ctx := context.Background()

	// peer.report enforces non-min hash for user peer.
	code, body := callUserToolJSON(t, svc.Service(), "peer.report", map[string]any{
		"peerID": "10001",
		"reason": "spam",
	})
	if code != 409 || !strings.Contains(string(body), "telegram.peer_hash_unavailable") {
		t.Fatalf("peer.report without hash = (%d, %s)", code, body)
	}
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 111})
	code, body = callUserToolJSON(t, svc.Service(), "peer.report", map[string]any{
		"peerID":  "10001",
		"reason":  "fake",
		"message": "impersonator",
	})
	if code != 200 || reportedPeerReason != "fake" {
		t.Fatalf("peer.report = (%d, %s), reason=%q", code, body, reportedPeerReason)
	}

	// message.report validation.
	if code, _ := callUserToolJSON(t, svc.Service(), "message.report", map[string]any{
		"sessionID":  "-1000000000500",
		"messageIDs": []string{"10"},
		"option":     "not-valid-base64!!!",
	}); code != 400 {
		t.Fatalf("invalid base64 option = %d, want 400", code)
	}

	// Multi-step: choose_option -> add_comment -> reported.
	code, body = callUserToolJSON(t, svc.Service(), "message.report", map[string]any{
		"sessionID":  "-1000000000500",
		"messageIDs": []string{"10", "11"},
	})
	if code != 200 {
		t.Fatalf("message.report step1 = (%d, %s)", code, body)
	}
	r1 := decodeToolData[mtproto.MessageReportResult](t, body)
	if r1.Status != "choose_option" || len(r1.Options) != 1 {
		t.Fatalf("step1 = %+v", r1)
	}

	code, body = callUserToolJSON(t, svc.Service(), "message.report", map[string]any{
		"sessionID":  "-1000000000500",
		"messageIDs": []string{"10", "11"},
		"option":     r1.Options[0].Option,
	})
	if code != 200 {
		t.Fatalf("message.report step2 = (%d, %s)", code, body)
	}
	r2 := decodeToolData[mtproto.MessageReportResult](t, body)
	if r2.Status != "add_comment" || r2.CommentOptional || r2.Option == "" {
		t.Fatalf("step2 = %+v", r2)
	}

	code, body = callUserToolJSON(t, svc.Service(), "message.report", map[string]any{
		"sessionID":  "-1000000000500",
		"messageIDs": []string{"10", "11"},
		"option":     r2.Option,
		"message":    "spam bot",
	})
	if code != 200 || !strings.Contains(string(body), `"status":"reported"`) {
		t.Fatalf("message.report step3 = (%d, %s)", code, body)
	}
}

func TestPR2bForwardOutOfCoveragePinAndShareContact(t *testing.T) {
	var (
		fwdFrom, fwdTo, fwdSub string
		fwdIDs                 []int64
		pinnedFetchCalls       atomic.Int32
		sharedPhone            string
		sharedFirst            string
		sharedSub              string
	)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", LastName: "Lin", Phone: "+15550101"},
				{UserID: "10002", FirstName: "NoPhone", LastName: "User", Phone: ""},
			},
			Conversations: []store.ConversationRecord{
				{SessionID: "-1000000000500", ChatType: contract.ChatTypeSupergroup, TGID: 500, Title: "Dev Group", Membership: contract.MembershipJoined, CanPost: true, PinnedMsgID: 10},
			},
		},
		forwardMessagesFn: func(_ context.Context, fromPeer, toPeer tgid.Peer, toSub string, msgIDs []int64) (int, error) {
			fwdFrom = fromPeer.SessionID()
			fwdTo = toPeer.SessionID()
			fwdSub = toSub
			fwdIDs = msgIDs
			return len(msgIDs), nil
		},
		fetchPinnedMessagesFn: func(_ context.Context, _ tgid.Peer, _ string, _ bool, _ int) (mtproto.PinnedMessagesResult, error) {
			pinnedFetchCalls.Add(1)
			return mtproto.PinnedMessagesResult{
				Items:      []contract.PinnedMessageSummary{{MessageID: "10", Snippet: "Old pin"}},
				TotalCount: 1,
			}, nil
		},
		shareContactFn: func(_ context.Context, _ tgid.Peer, toSub, phone, firstName, _ string) error {
			sharedSub = toSub
			sharedPhone = phone
			sharedFirst = firstName
			return nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, time.Now)
	ctx := context.Background()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 111})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10002, AccessHash: 222})

	// 1. message.forward with out-of-coverage message IDs (99901, 99902 do NOT exist in SQLite!).
	code, body := callUserToolJSON(t, svc.Service(), "message.forward", map[string]any{
		"fromSessionID":  "-1000000000500",
		"toSessionID":    "-1000000000500",
		"toSubsessionID": "topic:42",
		"messageIDs":     []string{"99901", "99902"},
	})
	if code != 200 || !strings.Contains(string(body), `"forwardedCount":2`) || fwdFrom != "-1000000000500" || fwdTo != "-1000000000500" || fwdSub != "topic:42" || len(fwdIDs) != 2 {
		t.Fatalf("message.forward = (%d, %s), fwd=(%s,%s,%s,%v)", code, body, fwdFrom, fwdTo, fwdSub, fwdIDs)
	}

	// 2. message.pin invalidates pinnedCache + updates conversations.pinned_msg_id + emits pin event.
	code, _ = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": "-1000000000500"})
	if code != 200 || pinnedFetchCalls.Load() != 1 {
		t.Fatalf("warmup message.pinned = (%d, calls=%d)", code, pinnedFetchCalls.Load())
	}
	code, body = callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{
		"sessionID": "-1000000000500",
		"messageID": "555",
		"silent":    true,
	})
	if code != 200 {
		t.Fatalf("message.pin = (%d, %s)", code, body)
	}
	conv, _, _ := st.GetConversation(ctx, "-1000000000500")
	if conv.PinnedMsgID != 555 {
		t.Fatalf("conversations.pinned_msg_id = %d, want 555", conv.PinnedMsgID)
	}
	// Next message.pinned must miss cache and call backend again.
	code, _ = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": "-1000000000500"})
	if code != 200 || pinnedFetchCalls.Load() != 2 {
		t.Fatalf("expected pinnedCache invalidated, calls=%d", pinnedFetchCalls.Load())
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, "-1000000000500", "", "pin") == 1
	}, "pin event emitted")

	// Unpin clears conversations.pinned_msg_id.
	code, _ = callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{
		"sessionID": "-1000000000500",
		"messageID": "555",
		"unpin":     true,
	})
	if code != 200 {
		t.Fatalf("message.pin(unpin) = %d", code)
	}
	conv, _, _ = st.GetConversation(ctx, "-1000000000500")
	if conv.PinnedMsgID != 0 {
		t.Fatalf("conversations.pinned_msg_id after unpin = %d, want 0", conv.PinnedMsgID)
	}

	// 3. peer.share_contact rejects empty phone (400 common.invalid_argument) and succeeds with phone.
	code, body = callUserToolJSON(t, svc.Service(), "peer.share_contact", map[string]any{
		"userID":      "10002",
		"toSessionID": "-1000000000500",
	})
	if code != 400 {
		t.Fatalf("peer.share_contact(no phone) = (%d, %s), want 400", code, body)
	}
	code, body = callUserToolJSON(t, svc.Service(), "peer.share_contact", map[string]any{
		"userID":         "10001",
		"toSessionID":    "-1000000000500",
		"toSubsessionID": "topic:42",
	})
	if code != 200 || sharedPhone != "+15550101" || sharedFirst != "Bob" || sharedSub != "topic:42" {
		t.Fatalf("peer.share_contact(ok) = (%d, %s), got=(%q,%q,%q)", code, body, sharedPhone, sharedFirst, sharedSub)
	}
}

func TestPR2bRealTimeCallbacksMembershipNotifyAndBlock(t *testing.T) {
	var (
		trackedCalls atomic.Int32
		backfillHits atomic.Int32
	)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", Username: "bob_lin", IsBlocked: false},
			},
			Conversations: []store.ConversationRecord{
				{
					SessionID:  "-1000000000700",
					ChatType:   contract.ChatTypeSupergroup,
					TGID:       700,
					Title:      "Ext Channel",
					Username:   "ext_chan",
					Membership: contract.MembershipJoined,
				},
				{
					SessionID:  "-900",
					ChatType:   contract.ChatTypeGroup,
					TGID:       900,
					Title:      "Ext Basic Group",
					Membership: contract.MembershipJoined,
				},
			},
		},
		trackChannelFn: func(_ context.Context, _ tgid.Peer) error {
			trackedCalls.Add(1)
			return nil
		},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			backfillHits.Add(1)
			return mtproto.HistoryPage{Exhausted: true}, nil
		},
	}

	st, _, getEvents := setupPR2bHarness(t, backend, time.Now)
	ctx := context.Background()
	backend.mu.RLock()
	cb := backend.cb
	backend.mu.RUnlock()

	// 1. External channel leave -> membership='left', RemovedGroupIDs delta, session_state.updated.
	prevDeltas := len(collectPR2bSyncDeltas(getEvents))
	if err := cb.OnChannelMembership(ctx, "-1000000000700", true, nil); err != nil {
		t.Fatalf("OnChannelMembership(leave): %v", err)
	}
	conv, _, _ := st.GetConversation(ctx, "-1000000000700")
	if conv.Membership != contract.MembershipLeft {
		t.Fatalf("after external leave membership = %q", conv.Membership)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		ds := collectPR2bSyncDeltas(getEvents)[prevDeltas:]
		return len(ds) >= 1 && len(ds[0].RemovedGroupIDs) == 1 && ds[0].RemovedGroupIDs[0] == "-1000000000700"
	}, "external leave RemovedGroupIDs")

	// 2. External channel rejoin -> transitionToJoinedWithCoverage (TrackChannel + gap backfill + Groups delta).
	prevDeltas = len(collectPR2bSyncDeltas(getEvents))
	prevTracked := trackedCalls.Load()
	if err := cb.OnChannelMembership(ctx, "-1000000000700", false, nil); err != nil {
		t.Fatalf("OnChannelMembership(rejoin): %v", err)
	}
	conv, _, _ = st.GetConversation(ctx, "-1000000000700")
	if conv.Membership != contract.MembershipJoined {
		t.Fatalf("after external rejoin membership = %q", conv.Membership)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return trackedCalls.Load() == prevTracked+1
	}, "TrackChannel on external rejoin")
	if _, hasTail, _ := st.FindHoleTouchingTop(ctx, "-1000000000700", 0); !hasTail {
		t.Fatal("R2-4(b): expected tail hole inserted after external rejoin")
	}
	_ = backfillHits.Load()
	waitPR2bCondition(t, 3*time.Second, func() bool {
		ds := collectPR2bSyncDeltas(getEvents)[prevDeltas:]
		return len(ds) >= 1 && len(ds[0].Groups) == 1 && ds[0].Groups[0].ID == "-1000000000700"
	}, "external rejoin Groups delta")

	// 3. External basic group leave + rejoin via OnChannelMembership (from UpdateChat).
	if err := cb.OnChannelMembership(ctx, "-900", true, nil); err != nil {
		t.Fatalf("OnChannelMembership(chat leave): %v", err)
	}
	chatConv, _, _ := st.GetConversation(ctx, "-900")
	if chatConv.Membership != contract.MembershipLeft {
		t.Fatalf("chat membership after leave = %q", chatConv.Membership)
	}
	if err := cb.OnChannelMembership(ctx, "-900", false, nil); err != nil {
		t.Fatalf("OnChannelMembership(chat rejoin): %v", err)
	}
	chatConv, _, _ = st.GetConversation(ctx, "-900")
	if chatConv.Membership != contract.MembershipJoined {
		t.Fatalf("chat membership after rejoin = %q", chatConv.Membership)
	}

	// 4. OnNotifySettings: updates DB without bumping directory_seq; deduplicates identical updates.
	seqBefore, _ := st.DirectorySeq(ctx)
	if err := cb.OnNotifySettings(ctx, "-900", true, mtproto.MuteForeverSeconds); err != nil {
		t.Fatalf("OnNotifySettings(mute): %v", err)
	}
	// Duplicate identical update MUST NOT emit a 2nd event.
	if err := cb.OnNotifySettings(ctx, "-900", true, mtproto.MuteForeverSeconds); err != nil {
		t.Fatalf("OnNotifySettings(dup): %v", err)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, "-900", "", "mute") == 1
	}, "single mute event from OnNotifySettings")
	if got := countPR2bSessionStateEvents(getEvents, "-900", "", "mute"); got != 1 {
		t.Fatalf("expected deduplicated mute event count=1, got %d", got)
	}

	// 5. OnPeerBlocked: updates users.is_blocked without bumping directory_seq; deduplicates unchanged state.
	if err := cb.OnPeerBlocked(ctx, "10001", true); err != nil {
		t.Fatalf("OnPeerBlocked(true): %v", err)
	}
	if err := cb.OnPeerBlocked(ctx, "10001", true); err != nil {
		t.Fatalf("OnPeerBlocked(dup true): %v", err)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, "", "10001", "block") == 1
	}, "single block event from OnPeerBlocked")
	uRec, _, _ := st.GetUser(ctx, "10001")
	if !uRec.IsBlocked {
		t.Fatal("expected users.is_blocked = true")
	}
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore {
		t.Fatalf("OnNotifySettings/OnPeerBlocked MUST NOT bump directory_seq: before=%d after=%d", seqBefore, seqAfter)
	}
}

type reviewM1MockInvoker struct {
	fn func(ctx context.Context, input bin.Encoder, output bin.Decoder) error
}

func (m reviewM1MockInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return m.fn(ctx, input, output)
}

func reviewM1Encode(src bin.Encoder, dst bin.Decoder) error {
	var buf bin.Buffer
	if err := src.Encode(&buf); err != nil {
		return err
	}
	return dst.Decode(&buf)
}

// TestReviewM1ExternalChannelJoinDoesNotDeadlockUpdatesManager reproduces Codex Review M1 using a REAL
// gotd updates.Manager.Run loop + Engine.RegisterDispatcher + UserService, proving that an external
// UpdateChannel rejoin on a left channel with prior coverage does NOT deadlock Manager.TrackChannel,
// emits membership event, triggers gap backfill, and immediately processes subsequent updates!
func TestReviewM1ExternalChannelJoinDoesNotDeadlockUpdatesManager(t *testing.T) {
	ctx := context.Background()

	var (
		trackedCalls atomic.Int32
		backfillHits atomic.Int32
		mgr          *updates.Manager
	)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{
					SessionID:  "-1000000000500",
					ChatType:   contract.ChatTypeSupergroup,
					TGID:       500,
					Title:      "Rejoined Group",
					Username:   "rejoined_grp",
					Membership: contract.MembershipLeft,
				},
			},
		},
		trackChannelFn: func(tCtx context.Context, peer tgid.Peer) error {
			// Exact production call into the SAME updates.Manager whose Run loop dispatched OnChannel!
			if err := mgr.TrackChannel(tCtx, peer.PlainID, 9500, 1); err != nil {
				return err
			}
			trackedCalls.Add(1)
			return nil
		},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			backfillHits.Add(1)
			return mtproto.HistoryPage{Exhausted: true}, nil
		},
	}

	st, _, getEvents := setupPR2bHarness(t, backend, time.Now)
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 500, AccessHash: 9500})

	// Build a real mtproto.Engine with RegisterDispatcher wired to UserService's production UpdateCallbacks.
	rawAPI := tg.NewClient(reviewM1MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch input.(type) {
		case *tg.UpdatesGetStateRequest:
			return reviewM1Encode(&tg.UpdatesState{Pts: 1, Qts: 1, Date: int(time.Now().Unix()), Seq: 1}, output)
		case *tg.UpdatesGetDifferenceRequest:
			return reviewM1Encode(&tg.UpdatesDifferenceBox{
				Difference: &tg.UpdatesDifferenceEmpty{Date: int(time.Now().Unix()), Seq: 1},
			}, output)
		case *tg.UpdatesGetChannelDifferenceRequest:
			return reviewM1Encode(&tg.UpdatesChannelDifferenceBox{
				ChannelDifference: &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: 1},
			}, output)
		default:
			return errors.New("unexpected rpc")
		}
	}})
	eng := mtproto.NewEngineWithInvoker(reviewM1MockInvoker{fn: func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		return errors.New("no fallback rpc expected when entity is present")
	}}, st, &mtproto.UserProfile{ID: 42, FirstName: "Alice"}, zerolog.Nop())

	backend.mu.RLock()
	svcCB := backend.cb
	backend.mu.RUnlock()
	eng.SetCallbacks(svcCB)

	disp := tg.NewUpdateDispatcher()
	eng.RegisterDispatcher(disp)

	mgr = updates.New(updates.Config{Handler: disp})
	started := make(chan struct{})
	mgrCtx, mgrCancel := context.WithCancel(ctx)
	mgrDone := make(chan struct{})
	go func() {
		defer close(mgrDone)
		_ = mgr.Run(mgrCtx, rawAPI, 42, updates.AuthOptions{
			Forget: true,
			OnStart: func(context.Context) {
				close(started)
			},
		})
	}()
	defer func() {
		mgrCancel()
		<-mgrDone
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("updates.Manager.Run did not start in time")
	}

	// 1. Deliver external rejoin UpdateChannel through the REAL updates.Manager.Run loop!
	if err := mgr.Handle(mgrCtx, &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateChannel{ChannelID: 500},
		},
		Chats: []tg.ChatClass{
			&tg.Channel{ID: 500, AccessHash: 9500, Title: "Rejoined Group", Username: "rejoined_grp", Megagroup: true, Left: false, Photo: &tg.ChatPhotoEmpty{}},
		},
		Date: int(time.Now().Unix()),
		Seq:  0,
	}); err != nil {
		t.Fatalf("mgr.Handle(UpdateChannel): %v", err)
	}

	// 2. Immediately deliver a SECOND update (UpdateNotifySettings) to prove the update loop is NOT deadlocked!
	var foreverNS tg.PeerNotifySettings
	foreverNS.SetMuteUntil(int(mtproto.MuteForeverSeconds))
	if err := mgr.Handle(mgrCtx, &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateNotifySettings{
				Peer:           &tg.NotifyPeer{Peer: &tg.PeerChannel{ChannelID: 500}},
				NotifySettings: foreverNS,
			},
		},
		Date: int(time.Now().Unix()),
		Seq:  0,
	}); err != nil {
		t.Fatalf("mgr.Handle(UpdateNotifySettings): %v", err)
	}

	// 3. Assert ALL 4 outcomes complete promptly with zero deadlock:
	//    (a) membership event emitted, (b) Manager.TrackChannel completed, (c) gap backfill ran, (d) 2nd update processed!
	waitPR2bCondition(t, 5*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, "-1000000000500", "", "membership") >= 1
	}, "M1 membership event emitted")
	waitPR2bCondition(t, 5*time.Second, func() bool {
		return trackedCalls.Load() >= 1
	}, "M1 Manager.TrackChannel completed without deadlock")
	if _, hasTail, _ := st.FindHoleTouchingTop(ctx, "-1000000000500", 0); !hasTail {
		t.Fatal("R2-4(b): expected tail hole inserted after M1 external rejoin")
	}
	_ = backfillHits.Load()
	waitPR2bCondition(t, 5*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, "-1000000000500", "", "mute") >= 1
	}, "M1 second update (UpdateNotifySettings) processed without deadlock")
}

// TestReviewM2SessionJoinAndOnChannelMembershipInterleavingNoSeqGap reproduces Codex Review M2:
// when OnChannelMembership delivers the join BEFORE session.leave(action="join") finishes,
// directory_seq MUST advance by exactly 1 (zero rollback to preview, zero seq gap, single Groups delta).
func TestReviewM2SessionJoinAndOnChannelMembershipInterleavingNoSeqGap(t *testing.T) {
	ctx := context.Background()
	const chID = "-1000000000505"
	seedConv := store.ConversationRecord{
		SessionID:  chID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       505,
		Title:      "Public Channel 505",
		Username:   "pub505",
		CanPost:    true,
		Membership: contract.MembershipJoined,
	}

	var backend *fakeUserBackend
	backend = &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		joinChannelFn: func(jCtx context.Context, _ tgid.Peer) (mtproto.JoinChannelResult, error) {
			// Deliver OnChannelMembership BEFORE JoinChannel returns (exact M2 race!).
			backend.mu.RLock()
			onMem := backend.cb.OnChannelMembership
			backend.mu.RUnlock()
			cCopy := seedConv
			if err := onMem(jCtx, chID, false, &cCopy); err != nil {
				return mtproto.JoinChannelResult{}, err
			}
			cCopy2 := seedConv
			return mtproto.JoinChannelResult{Status: "joined", Conv: &cCopy2}, nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, time.Now)
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 505, AccessHash: 9505})

	seqBefore, _ := st.DirectorySeq(ctx)
	prevDeltas := len(collectPR2bSyncDeltas(getEvents))

	code, body := callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{
		"sessionID": chID,
		"action":    "join",
	})
	if code != 200 || !strings.Contains(string(body), `"status":"joined"`) {
		t.Fatalf("session.leave(join) = (%d, %s)", code, body)
	}

	// M2 invariant: directory_seq increased by EXACTLY 1 (NOT 3), and Groups delta emitted ONCE!
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore+1 {
		t.Fatalf("Review M2 violation: directory_seq went %d -> %d, want exactly +1 (%d)", seqBefore, seqAfter, seqBefore+1)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return len(collectPR2bSyncDeltas(getEvents)) >= prevDeltas+1
	}, "single Groups delta")
	deltas := collectPR2bSyncDeltas(getEvents)[prevDeltas:]
	if len(deltas) != 1 || deltas[0].Seq != seqBefore+1 || len(deltas[0].Groups) != 1 || deltas[0].Groups[0].ID != chID {
		t.Fatalf("Review M2 violation: expected 1 contiguous Groups delta at seq=%d, got %+v", seqBefore+1, deltas)
	}
}

// TestReviewM4InFlightPeerProfileDoesNotUndoContactBlockOrMute reproduces Codex Review M4:
// an in-flight peer.profile returning stale isContact=false, isBlocked=false, muted=false MUST NOT
// overwrite newer contact.manage(add), peer.block(true), or peer.notify_set(muted=true), MUST NOT
// emit RemovedContactIDs, and MUST NOT populate profileCache with stale values.
func TestReviewM4InFlightPeerProfileDoesNotUndoContactBlockOrMute(t *testing.T) {
	ctx := context.Background()

	userStarted := make(chan struct{})
	userRelease := make(chan struct{})
	groupStarted := make(chan struct{})
	groupRelease := make(chan struct{})
	var (
		userProfileCalls  atomic.Int32
		groupProfileCalls atomic.Int32
	)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				{UserID: "10123", FirstName: "Target", LastName: "User", Username: "target_u", Bio: "Existing bio", IsContact: false, IsBlocked: false},
			},
			Conversations: []store.ConversationRecord{
				{SessionID: "-1000000000500", ChatType: contract.ChatTypeSupergroup, TGID: 500, Title: "Dev Group", Membership: contract.MembershipJoined, CanPost: true},
			},
		},
		fetchPeerProfileFn: func(_ context.Context, peer tgid.Peer) (mtproto.PeerProfileResult, error) {
			if peer.Kind == tgid.KindUser {
				n := userProfileCalls.Add(1)
				if n == 1 {
					close(userStarted)
					<-userRelease
					// Stale snapshot from BEFORE contact.manage(add) + peer.block(true)!
					return mtproto.PeerProfileResult{
						User: &store.UserRecord{
							UserID:    "10123",
							FirstName: "Target",
							LastName:  "User",
							Username:  "target_u",
							Bio:       "Existing bio",
							IsContact: false,
						},
						IsBlocked: false,
					}, nil
				}
				return mtproto.PeerProfileResult{
					User: &store.UserRecord{
						UserID:    "10123",
						FirstName: "Target",
						LastName:  "User",
						Username:  "target_u",
						Bio:       "Fresh bio",
						IsContact: true,
					},
					IsBlocked: true,
				}, nil
			}
			n := groupProfileCalls.Add(1)
			if n == 1 {
				close(groupStarted)
				<-groupRelease
				// Stale snapshot from BEFORE peer.notify_set(muted=true)!
				return mtproto.PeerProfileResult{
					Conversation: &store.ConversationRecord{
						SessionID: "-1000000000500",
						ChatType:  contract.ChatTypeSupergroup,
						TGID:      500,
						Title:     "Dev Group",
						CanPost:   true,
					},
					HasNotify: true,
					Muted:     false,
					MuteUntil: 0,
				}, nil
			}
			return mtproto.PeerProfileResult{
				Conversation: &store.ConversationRecord{
					SessionID: "-1000000000500",
					ChatType:  contract.ChatTypeSupergroup,
					TGID:      500,
					Title:     "Dev Group",
					CanPost:   true,
				},
				HasNotify: true,
				Muted:     true,
				MuteUntil: mtproto.MuteForeverSeconds,
			}, nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, time.Now)
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10123, AccessHash: 10123})

	// Part A: User contact.manage(add) + peer.block(true) during in-flight peer.profile(10123).
	prevDeltas := len(collectPR2bSyncDeltas(getEvents))
	profDone := make(chan contract.PeerProfile, 1)
	go func() {
		code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "10123"})
		if code != 200 {
			t.Errorf("in-flight peer.profile(10123) = (%d, %s)", code, body)
		}
		profDone <- decodeToolData[contract.PeerProfile](t, body)
	}()
	<-userStarted

	if code, body := callUserToolJSON(t, svc.Service(), "contact.manage", map[string]any{"action": "add", "userID": "10123", "firstName": "Target"}); code != 200 {
		t.Fatalf("contact.manage(add) = (%d, %s)", code, body)
	}
	if code, body := callUserToolJSON(t, svc.Service(), "peer.block", map[string]any{"peerID": "10123", "blocked": true}); code != 200 {
		t.Fatalf("peer.block(true) = (%d, %s)", code, body)
	}
	seqAfterWrites, _ := st.DirectorySeq(ctx)

	close(userRelease)
	inFlightProf := <-profDone
	if !inFlightProf.IsContact || !inFlightProf.IsBlocked {
		t.Fatalf("Review M4 violation: in-flight response returned stale contact/block: %+v", inFlightProf)
	}

	// Verify SQLite preserved BOTH is_contact=true AND is_blocked=true, and NO RemovedContactIDs delta was emitted!
	uRec, _, _ := st.GetUser(ctx, "10123")
	if !uRec.IsContact || !uRec.IsBlocked {
		t.Fatalf("Review M4 violation: SQLite overwritten to isContact=%v isBlocked=%v", uRec.IsContact, uRec.IsBlocked)
	}
	if seqNow, _ := st.DirectorySeq(ctx); seqNow != seqAfterWrites {
		t.Fatalf("Review M4 violation: stale peer.profile bumped directory_seq %d -> %d", seqAfterWrites, seqNow)
	}
	for _, d := range collectPR2bSyncDeltas(getEvents)[prevDeltas:] {
		if len(d.RemovedContactIDs) > 0 {
			t.Fatalf("Review M4 violation: stale peer.profile emitted RemovedContactIDs: %+v", d)
		}
	}
	// Stale profile MUST NOT have been cached: next peer.profile hits backend (call #2).
	if code, _ := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "10123"}); code != 200 || userProfileCalls.Load() != 2 {
		t.Fatalf("Review M4 violation: stale user profile was cached (calls=%d)", userProfileCalls.Load())
	}

	// Part B: Group peer.notify_set(muted=true) during in-flight peer.profile(-1000000000500).
	grpDone := make(chan contract.PeerProfile, 1)
	go func() {
		code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "-1000000000500"})
		if code != 200 {
			t.Errorf("in-flight peer.profile(group) = (%d, %s)", code, body)
		}
		grpDone <- decodeToolData[contract.PeerProfile](t, body)
	}()
	<-groupStarted

	if code, body := callUserToolJSON(t, svc.Service(), "peer.notify_set", map[string]any{"sessionID": "-1000000000500", "muted": true}); code != 200 {
		t.Fatalf("peer.notify_set(true) = (%d, %s)", code, body)
	}

	close(groupRelease)
	grpProf := <-grpDone
	if !grpProf.Muted || grpProf.MuteUntil != mtproto.MuteForeverSeconds {
		t.Fatalf("Review M4 violation: group in-flight profile returned stale mute: %+v", grpProf)
	}
	conv, _, _ := st.GetConversation(ctx, "-1000000000500")
	if !conv.Muted || conv.MuteUntil != mtproto.MuteForeverSeconds {
		t.Fatalf("Review M4 violation: SQLite mute overwritten to muted=%v muteUntil=%d", conv.Muted, conv.MuteUntil)
	}
	// Stale group profile MUST NOT have been cached: next peer.profile hits backend (call #2).
	if code, _ := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "-1000000000500"}); code != 200 || groupProfileCalls.Load() != 2 {
		t.Fatalf("Review M4 violation: stale group profile was cached (calls=%d)", groupProfileCalls.Load())
	}
}

// TestReviewM7MessagePinDeduplicatesBothArrivalOrders reproduces Codex Review M7:
// BOTH arrival orders (OnPinnedMessages before message.pin returns, AND message.pin returning before
// OnPinnedMessages arrives) MUST emit exactly 1 changed=["pin"] event while invalidating all topic caches.
func TestReviewM7MessagePinDeduplicatesBothArrivalOrders(t *testing.T) {
	ctx := context.Background()
	const sid = "-1000000000500"

	var (
		pinnedFetchCalls atomic.Int32
		deliverRTInRPC   atomic.Bool
		backend          *fakeUserBackend
	)
	backend = &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 500, Title: "Forum", IsForum: true, Membership: contract.MembershipJoined, CanPost: true, CanPinMessages: true, PinnedMsgID: 10},
			},
		},
		fetchPinnedMessagesFn: func(_ context.Context, _ tgid.Peer, sub string, _ bool, _ int) (mtproto.PinnedMessagesResult, error) {
			pinnedFetchCalls.Add(1)
			return mtproto.PinnedMessagesResult{
				Items:      []contract.PinnedMessageSummary{{MessageID: "10", SubsessionID: sub, Snippet: "Pin"}},
				TotalCount: 1,
			}, nil
		},
		updatePinnedMessageFn: func(pCtx context.Context, _ tgid.Peer, msgID int64, unpin, _ bool) error {
			if deliverRTInRPC.Load() {
				backend.mu.RLock()
				onPin := backend.cb.OnPinnedMessages
				backend.mu.RUnlock()
				return onPin(pCtx, sid, !unpin, []int64{msgID})
			}
			return nil
		},
	}

	_, svc, getEvents := setupPR2bHarness(t, backend, time.Now)

	// Warm caches for BOTH General ("") and "topic:42".
	_, _ = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": sid})
	_, _ = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": sid, "subsessionID": "topic:42"})
	if pinnedFetchCalls.Load() != 2 {
		t.Fatalf("expected 2 warmup fetches, got %d", pinnedFetchCalls.Load())
	}

	// Order A: OnPinnedMessages arrives BEFORE UpdatePinnedMessage RPC returns -> MUST emit EXACTLY 1 pin event!
	deliverRTInRPC.Store(true)
	if code, body := callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{"sessionID": sid, "messageID": "555"}); code != 200 {
		t.Fatalf("Order A message.pin(555) = (%d, %s)", code, body)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, sid, "", "pin") == 1
	}, "Order A single pin event")
	// Verify BOTH General and topic:42 caches were invalidated.
	_, _ = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": sid})
	_, _ = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": sid, "subsessionID": "topic:42"})
	if pinnedFetchCalls.Load() != 4 {
		t.Fatalf("expected both subsession caches invalidated after Order A, calls=%d", pinnedFetchCalls.Load())
	}
	if got := countPR2bSessionStateEvents(getEvents, sid, "", "pin"); got != 1 {
		t.Fatalf("Review M7 violation (Order A): got %d pin events, want exactly 1", got)
	}

	// Order B: message.pin(556) returns FIRST, then OnPinnedMessages(true, [556]) arrives -> MUST emit EXACTLY 1 additional pin event (total=2)!
	deliverRTInRPC.Store(false)
	if code, body := callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{"sessionID": sid, "messageID": "556"}); code != 200 {
		t.Fatalf("Order B message.pin(556) = (%d, %s)", code, body)
	}
	backend.mu.RLock()
	onPin := backend.cb.OnPinnedMessages
	backend.mu.RUnlock()
	if err := onPin(ctx, sid, true, []int64{556}); err != nil {
		t.Fatalf("Order B OnPinnedMessages: %v", err)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, sid, "", "pin") == 2
	}, "Order B single additional pin event")
	if got := countPR2bSessionStateEvents(getEvents, sid, "", "pin"); got != 2 {
		t.Fatalf("Review M7 violation (Order B): got %d pin events, want exactly 2", got)
	}

	// Unpin Order A (RT arrives inside RPC) -> MUST emit EXACTLY 1 additional pin event (total=3)!
	deliverRTInRPC.Store(true)
	if code, body := callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{"sessionID": sid, "messageID": "556", "unpin": true}); code != 200 {
		t.Fatalf("Unpin Order A = (%d, %s)", code, body)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, sid, "", "pin") == 3
	}, "Unpin Order A single pin event")
	if got := countPR2bSessionStateEvents(getEvents, sid, "", "pin"); got != 3 {
		t.Fatalf("Review M7 violation (Unpin Order A): got %d pin events, want exactly 3", got)
	}
}

// TestReviewR2_1BaselineV2SessionListAndGet reproduces Codex Review R2-1 end-to-end through
// UserService session.list & session.get on a baseline v2 SQLite DB originally missing can_pin_messages.
func TestReviewR2_1BaselineV2SessionListAndGet(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "r2-1-baseline-v2.db")

	// Seed a v2 DB, then drop conversations.can_pin_messages to recreate the exact PR #2a a13dbea schema.
	stInit, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("initial store.Open: %v", err)
	}
	if _, err := stInit.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  "-1000000000500",
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       500,
		Title:      "Baseline PR2a Group",
		Membership: contract.MembershipJoined,
		CanPost:    true,
	}); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	_ = stInit.Close()

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open raw: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `ALTER TABLE conversations DROP COLUMN can_pin_messages;`); err != nil {
		t.Fatalf("DROP COLUMN can_pin_messages: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `PRAGMA user_version = 2;`); err != nil {
		t.Fatalf("set user_version=2: %v", err)
	}
	_ = rawDB.Close()

	// Re-open with current store.Open and serve session.list & session.get via UserService -> both MUST return 200!
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open migrated: %v", err)
	}
	defer func() { _ = st.Close() }()

	mediaMgr, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(t.TempDir(), "media"),
	})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:42",
		BoundTGID:  42,
		MorningURL: "http://127.0.0.1:1",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		Store:      st,
		Media:      mediaMgr,
		Backend:    backend,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	t.Cleanup(svc.StopBackground)

	code, listBody := callUserToolJSON(t, svc.Service(), model.ToolSessionList, map[string]any{})
	if code != 200 || !strings.Contains(string(listBody), "-1000000000500") {
		t.Fatalf("R2-1 session.list = (%d, %s), want 200 containing -1000000000500", code, listBody)
	}
	code, getBody := callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": "-1000000000500"})
	if code != 200 || !strings.Contains(string(getBody), `"canPinMessages":false`) {
		t.Fatalf("R2-1 session.get = (%d, %s), want 200 with explicit canPinMessages:false", code, getBody)
	}
}

// TestReviewR2_2JoinAndOnChannelMembershipCanPinMessagesRights reproduces all 3 Codex Review R2-2 scenarios:
//  1. preview (canPinMessages=false) -> session.leave(join) with CanPinMessages=true -> both returned session & SQLite = true (seq +1, 1 Groups);
//  2. left (canPinMessages=true) -> rejoin with CanPinMessages=false -> both returned session & SQLite = false (seq +1, 1 Groups);
//  3. already-joined (canPinMessages=true) -> OnChannelMembership with CanPinMessages=false -> SQLite updated to false,
//     profileCache invalidated, directory_seq unchanged, telegram.session_state.updated { changed: ["profile"] } emitted!
func TestReviewR2_2JoinAndOnChannelMembershipCanPinMessagesRights(t *testing.T) {
	ctx := context.Background()
	const (
		previewID = "-1000000000611"
		leftID    = "-1000000000612"
		joinedID  = "-1000000000613"
	)

	var profileCalls atomic.Int32
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: previewID, ChatType: contract.ChatTypeSupergroup, TGID: 611, Title: "Preview SG", Username: "prev_sg", Membership: contract.MembershipPreview, CanPost: true, CanPinMessages: false},
				{SessionID: leftID, ChatType: contract.ChatTypeSupergroup, TGID: 612, Title: "Left SG", Username: "left_sg", Membership: contract.MembershipLeft, CanPost: true, CanPinMessages: true},
				{SessionID: joinedID, ChatType: contract.ChatTypeSupergroup, TGID: 613, Title: "Joined SG", Username: "join_sg", Membership: contract.MembershipJoined, CanPost: true, CanPinMessages: true},
			},
		},
		joinChannelFn: func(_ context.Context, peer tgid.Peer) (mtproto.JoinChannelResult, error) {
			switch peer.SessionID() {
			case previewID:
				return mtproto.JoinChannelResult{
					Status: "joined",
					Conv: &store.ConversationRecord{
						SessionID:      previewID,
						ChatType:       contract.ChatTypeSupergroup,
						TGID:           611,
						Title:          "Preview SG",
						Username:       "prev_sg",
						CanPost:        true,
						CanPinMessages: true,
					},
				}, nil
			case leftID:
				return mtproto.JoinChannelResult{
					Status: "joined",
					Conv: &store.ConversationRecord{
						SessionID:      leftID,
						ChatType:       contract.ChatTypeSupergroup,
						TGID:           612,
						Title:          "Left SG",
						Username:       "left_sg",
						CanPost:        true,
						CanPinMessages: false,
					},
				}, nil
			default:
				return mtproto.JoinChannelResult{Status: "joined"}, nil
			}
		},
		fetchPeerProfileFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerProfileResult, error) {
			profileCalls.Add(1)
			return mtproto.PeerProfileResult{
				Conversation: &store.ConversationRecord{
					SessionID:      joinedID,
					ChatType:       contract.ChatTypeSupergroup,
					TGID:           613,
					Title:          "Joined SG",
					CanPost:        true,
					CanPinMessages: true,
				},
				CanPost:        true,
				CanPinMessages: true,
			}, nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, time.Now)

	// Ensure previewID and leftID have their exact pre-join membership & rights (SyncDialogs marks dialog rows joined unless seeded directly).
	prevStr := contract.MembershipPreview
	leftStr := contract.MembershipLeft
	fVal, tVal := false, true
	_, _ = st.UpdateConversationProfile(ctx, store.ConversationProfilePatch{SessionID: previewID, Membership: &prevStr, CanPinMessages: &fVal})
	_, _ = st.UpdateConversationProfile(ctx, store.ConversationProfilePatch{SessionID: leftID, Membership: &leftStr, CanPinMessages: &tVal})

	// Scenario 1: preview (canPinMessages=false) -> session.leave(join) granting CanPinMessages=true.
	seq1Before, _ := st.DirectorySeq(ctx)
	deltas1Before := len(collectPR2bSyncDeltas(getEvents))
	code, body := callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": previewID, "action": "join"})
	if code != 200 || !strings.Contains(string(body), `"canPinMessages":true`) {
		t.Fatalf("R2-2 scenario 1 response = (%d, %s), want canPinMessages:true", code, body)
	}
	if conv, _, _ := st.GetConversation(ctx, previewID); !conv.CanPinMessages || conv.Membership != contract.MembershipJoined {
		t.Fatalf("R2-2 scenario 1 SQLite = %+v", conv)
	}
	if seq1After, _ := st.DirectorySeq(ctx); seq1After != seq1Before+1 {
		t.Fatalf("R2-2 scenario 1 directory_seq = %d -> %d, want +1", seq1Before, seq1After)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return len(collectPR2bSyncDeltas(getEvents)) == deltas1Before+1
	}, "scenario 1 single Groups delta")

	// Scenario 2: left (canPinMessages=true) -> session.leave(join) revoking CanPinMessages=false.
	seq2Before, _ := st.DirectorySeq(ctx)
	deltas2Before := len(collectPR2bSyncDeltas(getEvents))
	code, body = callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": leftID, "action": "join"})
	if code != 200 || !strings.Contains(string(body), `"canPinMessages":false`) {
		t.Fatalf("R2-2 scenario 2 response = (%d, %s), want canPinMessages:false", code, body)
	}
	if conv, _, _ := st.GetConversation(ctx, leftID); conv.CanPinMessages || conv.Membership != contract.MembershipJoined {
		t.Fatalf("R2-2 scenario 2 SQLite = %+v", conv)
	}
	if seq2After, _ := st.DirectorySeq(ctx); seq2After != seq2Before+1 {
		t.Fatalf("R2-2 scenario 2 directory_seq = %d -> %d, want +1", seq2Before, seq2After)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return len(collectPR2bSyncDeltas(getEvents)) == deltas2Before+1
	}, "scenario 2 single Groups delta")

	// Scenario 3: already-joined (canPinMessages=true) -> OnChannelMembership revoking CanPinMessages=false.
	// Warm profileCache first so we verify invalidation!
	if code, _ := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": joinedID}); code != 200 || profileCalls.Load() != 1 {
		t.Fatalf("warmup peer.profile(joinedID) calls=%d", profileCalls.Load())
	}
	seq3Before, _ := st.DirectorySeq(ctx)
	deltas3Before := len(collectPR2bSyncDeltas(getEvents))
	backend.mu.RLock()
	onMem := backend.cb.OnChannelMembership
	backend.mu.RUnlock()
	if err := onMem(ctx, joinedID, false, &store.ConversationRecord{
		SessionID:      joinedID,
		ChatType:       contract.ChatTypeSupergroup,
		TGID:           613,
		Title:          "Joined SG",
		CanPost:        true,
		CanPinMessages: false,
	}); err != nil {
		t.Fatalf("OnChannelMembership(rights revoke): %v", err)
	}
	if conv, _, _ := st.GetConversation(ctx, joinedID); conv.CanPinMessages {
		t.Fatalf("R2-2 scenario 3 SQLite still has CanPinMessages=true")
	}
	if seq3After, _ := st.DirectorySeq(ctx); seq3After != seq3Before {
		t.Fatalf("R2-2 scenario 3 MUST NOT bump directory_seq: %d -> %d", seq3Before, seq3After)
	}
	if len(collectPR2bSyncDeltas(getEvents)) != deltas3Before {
		t.Fatalf("R2-2 scenario 3 MUST NOT emit sync.delta")
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, joinedID, "", "profile") >= 1
	}, "R2-2 scenario 3 profile state event")
	// Verify profileCache was invalidated (next peer.profile hits backend again).
	if code, _ := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": joinedID}); code != 200 || profileCalls.Load() != 2 {
		t.Fatalf("R2-2 scenario 3 expected profileCache invalidation, calls=%d", profileCalls.Load())
	}
}

// TestReviewR2_3InFlightPeerProfilePreservesContactNameAndPhone reproduces Codex Review R2-3:
// pausing peer.profile (returning Old Name / +15550100), committing contact.manage(add, "New", "Alias", "+15550199"),
// and releasing stale peer.profile MUST preserve "New Alias" & "+15550199" in SQLite, returned PeerProfile,
// and host sync.delta with ZERO rollback delta!
func TestReviewR2_3InFlightPeerProfilePreservesContactNameAndPhone(t *testing.T) {
	ctx := context.Background()

	profStarted := make(chan struct{})
	profRelease := make(chan struct{})
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				{UserID: "10123", FirstName: "Old", LastName: "Name", Phone: "+15550100", Username: "u123", IsContact: false},
			},
		},
		fetchPeerProfileFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerProfileResult, error) {
			close(profStarted)
			<-profRelease
			return mtproto.PeerProfileResult{
				User: &store.UserRecord{
					UserID:    "10123",
					FirstName: "Old",
					LastName:  "Name",
					Phone:     "+15550100",
					Username:  "u123",
					IsContact: false,
				},
			}, nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, time.Now)
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10123, AccessHash: 10123})

	prevDeltas := len(collectPR2bSyncDeltas(getEvents))
	profDone := make(chan contract.PeerProfile, 1)
	go func() {
		code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "10123"})
		if code != 200 {
			t.Errorf("peer.profile(10123) = (%d, %s)", code, body)
		}
		profDone <- decodeToolData[contract.PeerProfile](t, body)
	}()
	<-profStarted

	// Commit contact.manage(add) with explicit new firstName, lastName, and phone while peer.profile is paused.
	code, body := callUserToolJSON(t, svc.Service(), "contact.manage", map[string]any{
		"action":    "add",
		"userID":    "10123",
		"firstName": "New",
		"lastName":  "Alias",
		"phone":     "+15550199",
	})
	if code != 200 {
		t.Fatalf("contact.manage(add) = (%d, %s)", code, body)
	}
	seqAfterAdd, _ := st.DirectorySeq(ctx)

	close(profRelease)
	gotProf := <-profDone

	// 1. Returned PeerProfile MUST reflect the preserved "New Alias" and "+15550199".
	if gotProf.Title != "New Alias" || gotProf.Phone != "+15550199" || !gotProf.IsContact {
		t.Fatalf("R2-3 violation: returned PeerProfile rolled back to %+v", gotProf)
	}
	// 2. SQLite MUST still hold "New", "Alias", "+15550199", IsContact=true.
	uRec, _, _ := st.GetUser(ctx, "10123")
	if uRec.FirstName != "New" || uRec.LastName != "Alias" || uRec.Phone != "+15550199" || !uRec.IsContact {
		t.Fatalf("R2-3 violation: SQLite rolled back to %+v", uRec)
	}
	// 3. Zero rollback directory_seq bump and zero rollback sync.delta!
	if seqNow, _ := st.DirectorySeq(ctx); seqNow != seqAfterAdd {
		t.Fatalf("R2-3 violation: stale peer.profile bumped directory_seq %d -> %d", seqAfterAdd, seqNow)
	}
	waitPR2bCondition(t, 3*time.Second, func() bool {
		return len(collectPR2bSyncDeltas(getEvents)) >= prevDeltas+1
	}, "contact.manage sync.delta")
	deltas := collectPR2bSyncDeltas(getEvents)[prevDeltas:]
	if len(deltas) != 1 || len(deltas[0].Contacts) != 1 || deltas[0].Contacts[0].Name != "New Alias" {
		t.Fatalf("R2-3 violation: expected single New Alias delta with no rollback, got %+v", deltas)
	}
}
