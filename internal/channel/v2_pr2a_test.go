package channel_test

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func decodeToolData[T any](t *testing.T, body []byte) T {
	t.Helper()
	var env struct {
		Data T `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode tool response data (%s): %v", string(body), err)
	}
	return env.Data
}

func TestUserServicePeerPresenceLRUExpiryZeroSQLiteZeroEvents(t *testing.T) {
	ctx := context.Background()
	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	morningSrv, getEvents := startCaptureMorningServer(t)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		members: map[string]mtproto.GroupMembersResult{
			"-1000000000501": {TotalCount: 250, Complete: false},
		},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				{UserID: "10003", IsBot: true, FirstName: "HelperBot", Username: "helper_bot"},
			},
		},
	}

	st, svc := newTestUserHarness(t, backend, nowFn, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	eventsBefore := len(getEvents())
	seqBefore, _ := st.DirectorySeq(ctx)

	// Fire OnUserStatus for >5000 users to test LRU eviction + online expiry with ZERO SQLite writes and ZERO host events.
	expAt := curNow.Add(5 * time.Minute)
	wasAt := curNow.Add(-2 * time.Hour)
	backend.mu.RLock()
	onStatus := backend.cb.OnUserStatus
	backend.mu.RUnlock()
	if onStatus == nil {
		t.Fatal("OnUserStatus callback not wired on backend")
	}

	// Immediately after Bootstrap (SyncDialogs observed bot 10003 in memory), 10003 is "bot" in LRU.
	code, body := callUserToolJSON(t, svc.Service(), "peer.presence", map[string]any{
		"userIDs": []string{"10003"},
	})
	if code != http.StatusOK {
		t.Fatalf("peer.presence(initial bot) code=%d body=%s", code, body)
	}
	if initResp := decodeToolData[tgchannel.PeerPresenceResponse](t, body); initResp.Items["10003"].Kind != "bot" {
		t.Fatalf("10003 observed during SyncDialogs = %+v, want bot", initResp.Items["10003"])
	}

	// Insert 5005 entries so the oldest (uid "500001".."500005") are evicted when capacity=5000.
	for i := 1; i <= 5005; i++ {
		onStatus(strconv.Itoa(500000+i), contract.UserPresence{Kind: "recently"})
	}
	onStatus("10001", contract.UserPresence{Kind: "online", ExpiresAt: expAt.Format(time.RFC3339)})
	onStatus("10002", contract.UserPresence{Kind: "offline", LastSeenAt: wasAt.Format(time.RFC3339)})
	onStatus("10003", contract.UserPresence{Kind: "bot"})

	// Verify ZERO SQLite writes and ZERO host events from OnUserStatus!
	if _, ok, _ := st.GetUser(ctx, "10001"); ok {
		t.Fatal("OnUserStatus must NEVER write to SQLite users table")
	}
	if seqAfter, _ := st.DirectorySeq(ctx); seqAfter != seqBefore {
		t.Fatalf("OnUserStatus bumped directory_seq %d -> %d", seqBefore, seqAfter)
	}
	if len(getEvents()) != eventsBefore {
		t.Fatalf("OnUserStatus must emit ZERO host events, got %d new events", len(getEvents())-eventsBefore)
	}

	// Seed a SQLite-only bot (999998) that is NEVER observed in memory -> peer.presence MUST return "unknown" (M7: zero SQLite reads!).
	if _, err := st.UpsertUser(ctx, store.UserRecord{UserID: "999998", IsBot: true, FirstName: "DBOnlyBot", Username: "db_only_bot"}); err != nil {
		t.Fatalf("UpsertUser(999998): %v", err)
	}

	// Query peer.presence before expiry.
	code, body = callUserToolJSON(t, svc.Service(), "peer.presence", map[string]any{
		"userIDs": []string{"10001", "10002", "10003", "500001", "999998", "999999"},
	})
	if code != http.StatusOK {
		t.Fatalf("peer.presence code=%d body=%s", code, body)
	}
	resp := decodeToolData[tgchannel.PeerPresenceResponse](t, body)
	if resp.Items["10001"].Kind != "online" || resp.Items["10001"].ExpiresAt != expAt.Format(time.RFC3339) {
		t.Fatalf("10001 before expiry = %+v", resp.Items["10001"])
	}
	if resp.Items["10002"].Kind != "offline" || resp.Items["10002"].LastSeenAt != wasAt.Format(time.RFC3339) {
		t.Fatalf("10002 = %+v", resp.Items["10002"])
	}
	// Observed Bot entity (via SyncDialogs in memory) returns "bot".
	if resp.Items["10003"].Kind != "bot" {
		t.Fatalf("10003 observed bot = %+v, want bot", resp.Items["10003"])
	}
	// M7: SQLite-only Bot ID never observed in memory MUST return "unknown" (proving zero SQLite reads!).
	if resp.Items["999998"].Kind != "unknown" {
		t.Fatalf("M7 violation: SQLite-only bot 999998 = %+v, want unknown (zero SQLite reads)", resp.Items["999998"])
	}
	// Evicted oldest entry falls back to unknown.
	if resp.Items["500001"].Kind != "unknown" {
		t.Fatalf("500001 evicted = %+v, want unknown", resp.Items["500001"])
	}
	if resp.Items["999999"].Kind != "unknown" {
		t.Fatalf("999999 never seen = %+v, want unknown", resp.Items["999999"])
	}

	// Advance clock to exact expiry (now >= expiresAt) -> online dynamically degrades to offline with lastSeenAt == expiresAt!
	clockMu.Lock()
	curNow = expAt
	clockMu.Unlock()

	code, body = callUserToolJSON(t, svc.Service(), "peer.presence", map[string]any{
		"userIDs": []string{"10001"},
	})
	if code != http.StatusOK {
		t.Fatalf("peer.presence after expiry code=%d body=%s", code, body)
	}
	resp2 := decodeToolData[tgchannel.PeerPresenceResponse](t, body)
	if resp2.Items["10001"].Kind != "offline" || resp2.Items["10001"].LastSeenAt != expAt.Format(time.RFC3339) || resp2.Items["10001"].ExpiresAt != "" {
		t.Fatalf("10001 after expiry = %+v, want offline with lastSeenAt=%s", resp2.Items["10001"], expAt.Format(time.RFC3339))
	}

	// Reject > 200 userIDs with common.invalid_argument (HTTP 400).
	tooMany := make([]string, 201)
	for i := range tooMany {
		tooMany[i] = strconv.Itoa(i + 1)
	}
	code, body = callUserToolJSON(t, svc.Service(), "peer.presence", map[string]any{
		"userIDs": tooMany,
	})
	if code != http.StatusBadRequest || !strings.Contains(string(body), "invalid_argument") {
		t.Fatalf("peer.presence(>200) = code=%d body=%s, want 400 invalid_argument", code, body)
	}
}

func TestUserServicePeerProfileHashResolutionCacheSeqDisciplineAndOffline(t *testing.T) {
	ctx := context.Background()
	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	morningSrv, getEvents := startCaptureMorningServer(t)

	var (
		profileCalls atomic.Int32
		omitBioNext  atomic.Bool
	)
	var stRef *store.Store
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		members: map[string]mtproto.GroupMembersResult{
			"-1000000000501": {TotalCount: 250, Complete: false},
		},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", LastName: "Lin", Username: "bob_lin", IsContact: true},
				{UserID: "10003", IsBot: true, FirstName: "Helper", Username: "helper_bot"},
			},
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, PeerUserID: "10001", Title: "Bob Lin", Membership: contract.MembershipJoined, CanPost: true},
				{SessionID: "-1000000000900", ChatType: contract.ChatTypeSupergroup, TGID: 900, Title: "Preview Group", Membership: contract.MembershipPreview, CanPost: true},
				{SessionID: "-1000000000901", ChatType: contract.ChatTypeSupergroup, TGID: 901, Title: "Left Group", Membership: contract.MembershipLeft, CanPost: false},
			},
		},
		resolveUserAccessHashFromMessageFn: func(ctx context.Context, targetUserID int64, sourcePeer tgid.Peer, sourceMsgID int64) (*store.UserRecord, error) {
			if targetUserID == 10001 && sourcePeer.SessionID() == "-1000000000900" && sourceMsgID == 55 {
				_ = stRef.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
					PeerKind: "user", TGID: 10001, AccessHash: 999999, MinOnly: false,
				})
				return &store.UserRecord{UserID: "10001", FirstName: "Bob", LastName: "Lin", Username: "bob_lin", IsContact: true}, nil
			}
			return nil, fmt.Errorf("hash not resolvable")
		},
		fetchPeerProfileFn: func(_ context.Context, peer tgid.Peer) (mtproto.PeerProfileResult, error) {
			profileCalls.Add(1)
			switch peer.SessionID() {
			case "10001":
				bio := "Senior Go engineer"
				if omitBioNext.Load() {
					bio = ""
				}
				p := contract.UserPresence{Kind: "online", ExpiresAt: curNow.Add(10 * time.Minute).Format(time.RFC3339)}
				return mtproto.PeerProfileResult{
					User: &store.UserRecord{
						UserID:          "10001",
						FirstName:       "Bob",
						LastName:        "Lin",
						Username:        "bob_lin",
						Usernames:       []string{"bob_lin", "bob_frag"},
						Phone:           "+8613900001001",
						Bio:             bio,
						IsContact:       true,
						IsMutualContact: true,
					},
					UserPresence:     &p,
					IsBlocked:        false,
					CommonChatsCount: 3,
					HasNotify:        true,
					Muted:            true,
					MuteUntil:        curNow.Add(30 * time.Minute).Unix(),
				}, nil
			case "-1000000000900":
				return mtproto.PeerProfileResult{
					Conversation: &store.ConversationRecord{
						SessionID:   "-1000000000900",
						ChatType:    contract.ChatTypeSupergroup,
						TGID:        900,
						Title:       "Preview Group Updated",
						Description: "Public preview description",
						MemberCount: 88,
						CanPost:     true,
					},
					ConversationMembership: contract.MembershipPreview,
					CanViewMembers:         true,
					CanInviteUsers:         false,
					CanPost:                true,
					OnlineCount:            12,
					BoostLevel:             2,
				}, nil
			case "-1000000000901":
				return mtproto.PeerProfileResult{
					Conversation: &store.ConversationRecord{
						SessionID:   "-1000000000901",
						ChatType:    contract.ChatTypeSupergroup,
						TGID:        901,
						Title:       "Left Group",
						Description: "Historical group",
						MemberCount: 15,
						CanPost:     false,
					},
					ConversationMembership: contract.MembershipJoined, // must NOT overwrite existing "left"!
					CanPost:                false,
				}, nil
			case "-1000000000902":
				return mtproto.PeerProfileResult{
					Conversation: &store.ConversationRecord{
						SessionID:   "-1000000000902",
						ChatType:    contract.ChatTypeChannel,
						TGID:        902,
						Title:       "Brand New Preview Channel",
						Username:    "new_preview",
						Description: "Never joined",
						MemberCount: 500,
						CanPost:     false,
					},
					ConversationMembership: contract.MembershipPreview,
					CanPost:                false,
				}, nil
			default:
				return mtproto.PeerProfileResult{}, fmt.Errorf("not found")
			}
		},
	}

	st, svc := newTestUserHarness(t, backend, nowFn, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	stRef = st
	connectTestUserServiceToMorning(t, svc)

	// Seed only a min-only hash for 10001 -> must fail with 409 telegram.peer_hash_unavailable when no source msg provided.
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 111, MinOnly: true})

	code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "10001"})
	if code != http.StatusConflict || !strings.Contains(string(body), "telegram.peer_hash_unavailable") {
		t.Fatalf("min-only peer.profile without source = code=%d body=%s, want 409 telegram.peer_hash_unavailable", code, body)
	}

	// Provide sourceSessionID + sourceMessageID -> resolves non-min hash via InputUserFromMessage and succeeds!
	seqBefore, _ := st.DirectorySeq(ctx)
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{
		"peerID":          "10001",
		"sourceSessionID": "-1000000000900",
		"sourceMessageID": "55",
	})
	if code != http.StatusOK {
		t.Fatalf("peer.profile with source = code=%d body=%s", code, body)
	}
	prof := decodeToolData[contract.PeerProfile](t, body)
	if prof.Bio != "Senior Go engineer" || prof.CommonChatsCount != 3 || !prof.HasDirectSession || !prof.Muted || prof.Presence == nil || prof.Presence.Kind != "online" {
		t.Fatalf("profile = %+v", prof)
	}
	if len(prof.Usernames) != 2 || prof.Usernames[1] != "bob_frag" {
		t.Fatalf("usernames = %v", prof.Usernames)
	}
	// First call filled bio + usernames -> directory_seq bumped by exactly 1.
	seqAfterFirst, _ := st.DirectorySeq(ctx)
	if seqAfterFirst != seqBefore+1 {
		t.Fatalf("expected directory_seq +1 on initial bio/usernames fill, got %d -> %d", seqBefore, seqAfterFirst)
	}

	// Second call within 60s -> served from memory cache (profileCalls remains 1).
	code, _ = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "10001"})
	if code != http.StatusOK || profileCalls.Load() != 1 {
		t.Fatalf("expected 60s cache hit: code=%d calls=%d", code, profileCalls.Load())
	}

	// Third call with refresh=true AND backend omitting bio -> MUST NOT clear bio AND MUST NOT bump directory_seq!
	omitBioNext.Store(true)
	eventsBeforeRepeat := len(getEvents())
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "10001", "refresh": true})
	if code != http.StatusOK || profileCalls.Load() != 2 {
		t.Fatalf("refresh=true: code=%d calls=%d", code, profileCalls.Load())
	}
	profRepeat := decodeToolData[contract.PeerProfile](t, body)
	if profRepeat.Bio != "Senior Go engineer" {
		t.Fatalf("bio was cleared on repeat peer.profile: got %q", profRepeat.Bio)
	}
	if storedBob, _, _ := st.GetUser(ctx, "10001"); storedBob.Bio != "Senior Go engineer" {
		t.Fatalf("stored bio was cleared: got %q", storedBob.Bio)
	}
	if seqNow, _ := st.DirectorySeq(ctx); seqNow != seqAfterFirst {
		t.Fatalf("repeated unchanged peer.profile bumped directory_seq %d -> %d", seqAfterFirst, seqNow)
	}
	if len(getEvents()) != eventsBeforeRepeat {
		t.Fatalf("repeated unchanged peer.profile emitted spurious events: %d -> %d", eventsBeforeRepeat, len(getEvents()))
	}

	// Preview group (existing AND brand-new) MUST NOT bump directory_seq, and left group MUST stay left!
	seqBeforePreview, _ := st.DirectorySeq(ctx)
	eventsBeforePreview := len(getEvents())
	for _, gid := range []string{"-1000000000900", "-1000000000901", "-1000000000902"} {
		c, b := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": gid})
		if c != http.StatusOK {
			t.Fatalf("peer.profile(%s) code=%d body=%s", gid, c, b)
		}
	}
	if seqAfterPreview, _ := st.DirectorySeq(ctx); seqAfterPreview != seqBeforePreview {
		t.Fatalf("preview/left peer.profile bumped directory_seq %d -> %d", seqBeforePreview, seqAfterPreview)
	}
	if len(getEvents()) != eventsBeforePreview {
		t.Fatalf("preview/left peer.profile emitted sync.delta events: %d -> %d", eventsBeforePreview, len(getEvents()))
	}
	if leftConv, _, _ := st.GetConversation(ctx, "-1000000000901"); leftConv.Membership != contract.MembershipLeft {
		t.Fatalf("left group membership overwritten to %q", leftConv.Membership)
	}
	if newPrev, ok, _ := st.GetConversation(ctx, "-1000000000902"); !ok || newPrev.Membership != contract.MembershipPreview {
		t.Fatalf("new preview channel membership = %q (ok=%v)", newPrev.Membership, ok)
	}

	// Offline fallback: set state to stopped -> MUST return local_cached (HTTP 200, NEVER 503) and compute expired mute!
	clockMu.Lock()
	curNow = curNow.Add(45 * time.Minute) // past the 30m muteUntil!
	clockMu.Unlock()
	backend.mu.RLock()
	onState := backend.cb.OnStateChanged
	backend.mu.RUnlock()
	onState(mtproto.BackendState{ConnectionState: contract.ConnectionStateStopped})

	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "10001"})
	if code != http.StatusOK {
		t.Fatalf("offline peer.profile code=%d body=%s, want 200 local_cached", code, body)
	}
	offlineProf := decodeToolData[contract.PeerProfile](t, body)
	if offlineProf.Scope != "local_cached" || offlineProf.Bio != "Senior Go engineer" || offlineProf.Muted {
		t.Fatalf("offline profile = %+v (want scope=local_cached, bio preserved, expired mute=false)", offlineProf)
	}
}

func TestUserServiceGroupMembersFiltersPaginationHiddenAndSeqContiguity(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	morningSrv, getEvents := startCaptureMorningServer(t)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		members: map[string]mtproto.GroupMembersResult{
			"-1000000000501": {TotalCount: 250, Complete: false},
		},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", Username: "bob_old", IsContact: true},
			},
			Conversations: []store.ConversationRecord{
				{SessionID: "-1000000000500", ChatType: contract.ChatTypeSupergroup, TGID: 500, Title: "Eng", MemberCount: 4, Membership: contract.MembershipJoined, CanPost: true},
				{SessionID: "-1000000000501", ChatType: contract.ChatTypeChannel, TGID: 501, Title: "Private Broadcast", MemberCount: 250, Membership: contract.MembershipJoined},
			},
		},
		fetchGroupMembersPageFn: func(_ context.Context, peer tgid.Peer, filter, query string, offset, limit int) (mtproto.GroupMembersPageResult, error) {
			if peer.SessionID() == "-1000000000501" {
				return mtproto.GroupMembersPageResult{Members: []contract.GroupMemberItem{}, Hidden: true}, nil
			}
			all := []contract.GroupMemberItem{
				{UserID: "987654321", Name: "Alice", Username: "alice", Role: "owner", IsSelf: true},
				{UserID: "10001", Name: "Bob", Username: "bob_new", Role: "admin", CustomTitle: "Lead"},
				{UserID: "10002", Name: "Carol", Username: "carol", Role: "member"},
				{UserID: "10003", Name: "Bot", Username: "helper_bot", Role: "member", IsBot: true},
			}
			var filtered []contract.GroupMemberItem
			for _, m := range all {
				switch filter {
				case "admins":
					if m.Role != "owner" && m.Role != "admin" {
						continue
					}
				case "bots":
					if !m.IsBot {
						continue
					}
				case "search":
					if query != "" && !strings.Contains(strings.ToLower(m.Name+m.Username), strings.ToLower(query)) {
						continue
					}
				}
				filtered = append(filtered, m)
			}
			end := min(offset+limit, len(filtered))
			var page []contract.GroupMemberItem
			if offset < len(filtered) {
				page = filtered[offset:end]
			}
			return mtproto.GroupMembersPageResult{
				Members: page,
				Users: []store.UserRecord{
					{UserID: "10001", FirstName: "Bob", Username: "bob_new", IsContact: true},
				},
				Presences: map[string]contract.UserPresence{
					"10001": {Kind: "recently"},
				},
				TotalCount: len(filtered),
				HasMore:    end < len(filtered),
				NextOffset: end,
			}, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	seqBefore, _ := st.DirectorySeq(ctx)

	// Paginate page 1 (limit=2)
	code, body := callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
		"sessionID": "-1000000000500",
		"filter":    "recent",
		"offset":    0,
		"limit":     2,
	})
	if code != http.StatusOK {
		t.Fatalf("group.members p1 code=%d body=%s", code, body)
	}
	p1 := decodeToolData[tgchannel.GroupMembersResponse](t, body)
	if p1.Scope != "upstream" || p1.TotalCount != 4 || !p1.HasMore || p1.NextOffset != 2 || len(p1.Members) != 2 {
		t.Fatalf("p1 = %+v", p1)
	}
	if p1.Members[1].Presence == nil || p1.Members[1].Presence.Kind != "recently" {
		t.Fatalf("expected presence populated on member 10001, got %+v", p1.Members[1].Presence)
	}
	// Contact 10001 username changed bob_old -> bob_new -> contiguous directory_seq +1 + sync.delta emitted!
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore+1 {
		t.Fatalf("expected directory_seq +1, got %d -> %d", seqBefore, seqAfter)
	}
	svc.FlushEvents(ctx)
	var foundDelta bool
	for _, ev := range getEvents() {
		if ev.Type == "sync.delta" {
			var d model.SyncDelta
			if json.Unmarshal(ev.Data, &d) == nil && d.Seq == seqAfter {
				foundDelta = true
			}
		}
	}
	if !foundDelta {
		t.Fatalf("expected sync.delta with seq=%d when group.members updated contact user", seqAfter)
	}

	// Filters: admins, bots, search
	for _, tc := range []struct {
		filter string
		query  string
		wantN  int
	}{
		{"admins", "", 2},
		{"bots", "", 1},
		{"search", "carol", 1},
	} {
		c, b := callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
			"sessionID": "-1000000000500",
			"filter":    tc.filter,
			"query":     tc.query,
		})
		if c != http.StatusOK {
			t.Fatalf("filter %s code=%d body=%s", tc.filter, c, b)
		}
		r := decodeToolData[tgchannel.GroupMembersResponse](t, b)
		if len(r.Members) != tc.wantN {
			t.Fatalf("filter %s len=%d, want %d", tc.filter, len(r.Members), tc.wantN)
		}
	}

	// Hidden participants returns HTTP 200 with hidden: true and totalCount from local conversation!
	code, body = callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
		"sessionID": "-1000000000501",
	})
	if code != http.StatusOK {
		t.Fatalf("hidden group.members code=%d body=%s", code, body)
	}
	hiddenResp := decodeToolData[tgchannel.GroupMembersResponse](t, body)
	if !hiddenResp.Hidden || hiddenResp.TotalCount != 250 || len(hiddenResp.Members) != 0 || hiddenResp.Scope != "upstream" {
		t.Fatalf("hiddenResp = %+v", hiddenResp)
	}

	// Offline fallback reads local SQLite group_members with scope="local_cached".
	_, _ = st.ReplaceGroupMembers(ctx, "-1000000000500", []store.GroupMemberRecord{
		{SessionID: "-1000000000500", UserID: "10001", Role: "admin", CustomTitle: "Lead"},
	})
	backend.mu.RLock()
	onState := backend.cb.OnStateChanged
	backend.mu.RUnlock()
	onState(mtproto.BackendState{ConnectionState: contract.ConnectionStateReconnecting})

	code, body = callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
		"sessionID": "-1000000000500",
	})
	if code != http.StatusOK {
		t.Fatalf("offline group.members code=%d body=%s", code, body)
	}
	offResp := decodeToolData[tgchannel.GroupMembersResponse](t, body)
	if offResp.Scope != "local_cached" || len(offResp.Members) != 1 || offResp.Members[0].UserID != "10001" {
		t.Fatalf("offResp = %+v", offResp)
	}
}

func TestUserServiceCommonGroupsOnlineCountBoostsAndPinnedRealtime(t *testing.T) {
	ctx := context.Background()
	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	morningSrv, getEvents := startCaptureMorningServer(t)

	var (
		onlineCalls atomic.Int32
		pinnedCalls atomic.Int32
	)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		members: map[string]mtproto.GroupMembersResult{
			"-1000000000501": {TotalCount: 250, Complete: false},
		},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{
					SessionID:  "-1000000000500",
					ChatType:   contract.ChatTypeSupergroup,
					TGID:       500,
					Title:      "Eng Forum",
					Membership: contract.MembershipJoined,
					CanPost:    true,
					IsForum:    true,
				},
			},
		},
		fetchCommonChatsFn: func(_ context.Context, userID int64, maxID int64, limit int) (mtproto.CommonChatsResult, error) {
			if maxID == 0 {
				return mtproto.CommonChatsResult{
					Groups: []contract.CommonGroupItem{
						{SessionID: "-1000000000777", ChatType: contract.ChatTypeSupergroup, Title: "Shared SG", Username: "shared_sg", MemberCount: 30},
					},
					HasMore:   true,
					NextMaxID: 777,
				}, nil
			}
			return mtproto.CommonChatsResult{
				Groups: []contract.CommonGroupItem{
					{SessionID: "-888", ChatType: contract.ChatTypeGroup, Title: "Shared Basic", MemberCount: 5},
				},
				HasMore:   false,
				NextMaxID: 888,
			}, nil
		},
		fetchOnlineCountFn: func(_ context.Context, _ tgid.Peer) (int, error) {
			n := int(onlineCalls.Add(1))
			return 10 + n, nil
		},
		fetchBoostsStatusFn: func(_ context.Context, _ tgid.Peer) (mtproto.BoostsStatusResult, error) {
			return mtproto.BoostsStatusResult{
				Level:              3,
				CurrentLevelBoosts: 20,
				Boosts:             27,
				NextLevelBoosts:    30,
				MyBoostCount:       2,
				BoostURL:           "https://t.me/boost/eng_forum",
			}, nil
		},
		fetchPinnedMessagesFn: func(_ context.Context, _ tgid.Peer, subsessionID string, _ bool, _ int) (mtproto.PinnedMessagesResult, error) {
			n := pinnedCalls.Add(1)
			return mtproto.PinnedMessagesResult{
				Items: []contract.PinnedMessageSummary{
					{MessageID: strconv.Itoa(int(100 + n)), SubsessionID: subsessionID, SenderName: "Alice", Snippet: fmt.Sprintf("Pinned #%d", n)},
					{MessageID: "90", SubsessionID: subsessionID, SenderName: "Bob", Snippet: "Older pin"},
				},
				TotalCount: 2,
				Users: []store.UserRecord{
					{UserID: "20001", FirstName: "PinSender", Username: "pin_sender"},
				},
			}, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, nowFn, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	// --- 1. peer.common_groups ---
	// Without non-min hash -> 409 telegram.peer_hash_unavailable
	code, body := callUserToolJSON(t, svc.Service(), "peer.common_groups", map[string]any{"userID": "10001"})
	if code != http.StatusConflict || !strings.Contains(string(body), "telegram.peer_hash_unavailable") {
		t.Fatalf("peer.common_groups without hash = code=%d body=%s", code, body)
	}
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 12345, MinOnly: false})
	seqBefore, _ := st.DirectorySeq(ctx)

	code, body = callUserToolJSON(t, svc.Service(), "peer.common_groups", map[string]any{"userID": "10001", "limit": 1})
	if code != http.StatusOK {
		t.Fatalf("peer.common_groups p1 = code=%d body=%s", code, body)
	}
	cg1 := decodeToolData[tgchannel.CommonGroupsResponse](t, body)
	if len(cg1.Groups) != 1 || !cg1.HasMore || cg1.NextMaxID != 777 {
		t.Fatalf("cg1 = %+v", cg1)
	}
	code, body = callUserToolJSON(t, svc.Service(), "peer.common_groups", map[string]any{"userID": "10001", "maxID": 777, "limit": 1})
	if code != http.StatusOK {
		t.Fatalf("peer.common_groups p2 = code=%d body=%s", code, body)
	}
	cg2 := decodeToolData[tgchannel.CommonGroupsResponse](t, body)
	if len(cg2.Groups) != 1 || cg2.HasMore || cg2.NextMaxID != 888 {
		t.Fatalf("cg2 = %+v", cg2)
	}
	if seqAfterCG, _ := st.DirectorySeq(ctx); seqAfterCG != seqBefore {
		t.Fatalf("peer.common_groups bumped directory_seq %d -> %d", seqBefore, seqAfterCG)
	}

	// --- 2. peer.online_count (60s cache + zero directory_seq bump) ---
	code, body = callUserToolJSON(t, svc.Service(), "peer.online_count", map[string]any{"sessionID": "-1000000000500"})
	if code != http.StatusOK {
		t.Fatalf("peer.online_count = code=%d body=%s", code, body)
	}
	oc1 := decodeToolData[tgchannel.OnlineCountResponse](t, body)
	if oc1.OnlineCount != 11 || oc1.CachedAt == "" {
		t.Fatalf("oc1 = %+v", oc1)
	}
	// Cached hit within 60s
	code, body = callUserToolJSON(t, svc.Service(), "peer.online_count", map[string]any{"sessionID": "-1000000000500"})
	if code != http.StatusOK || onlineCalls.Load() != 1 {
		t.Fatalf("expected online_count cache hit, calls=%d", onlineCalls.Load())
	}
	// Advance 61s -> refreshes
	clockMu.Lock()
	curNow = curNow.Add(61 * time.Second)
	clockMu.Unlock()
	code, body = callUserToolJSON(t, svc.Service(), "peer.online_count", map[string]any{"sessionID": "-1000000000500"})
	oc2 := decodeToolData[tgchannel.OnlineCountResponse](t, body)
	if code != http.StatusOK || oc2.OnlineCount != 12 || onlineCalls.Load() != 2 {
		t.Fatalf("oc2 = %+v, calls=%d", oc2, onlineCalls.Load())
	}
	if conv, _, _ := st.GetConversation(ctx, "-1000000000500"); conv.OnlineCount != 12 {
		t.Fatalf("conversations.online_count = %d, want 12", conv.OnlineCount)
	}
	if seqNow, _ := st.DirectorySeq(ctx); seqNow != seqBefore {
		t.Fatalf("peer.online_count bumped directory_seq %d -> %d", seqBefore, seqNow)
	}

	// --- 3. peer.boosts (read-only + zero directory_seq bump + invalid on DM) ---
	code, body = callUserToolJSON(t, svc.Service(), "peer.boosts", map[string]any{"sessionID": "10001"})
	if code != http.StatusBadRequest || !strings.Contains(string(body), "invalid_argument") {
		t.Fatalf("peer.boosts on DM = code=%d body=%s, want 400 invalid_argument", code, body)
	}
	code, body = callUserToolJSON(t, svc.Service(), "peer.boosts", map[string]any{"sessionID": "-1000000000500"})
	if code != http.StatusOK {
		t.Fatalf("peer.boosts = code=%d body=%s", code, body)
	}
	boosts := decodeToolData[mtproto.BoostsStatusResult](t, body)
	if boosts.Level != 3 || boosts.Boosts != 27 || boosts.MyBoostCount != 2 || boosts.BoostURL != "https://t.me/boost/eng_forum" {
		t.Fatalf("boosts = %+v", boosts)
	}
	if conv, _, _ := st.GetConversation(ctx, "-1000000000500"); conv.BoostLevel != 3 {
		t.Fatalf("conversations.boost_level = %d, want 3", conv.BoostLevel)
	}
	if seqNow, _ := st.DirectorySeq(ctx); seqNow != seqBefore {
		t.Fatalf("peer.boosts bumped directory_seq %d -> %d", seqBefore, seqNow)
	}

	// --- 4. message.pinned (multi-pin + forum topic + 60s cache + RT OnPinnedMessages invalidation) ---
	code, body = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID":    "-1000000000500",
		"subsessionID": "topic:50",
		"limit":        20,
	})
	if code != http.StatusOK {
		t.Fatalf("message.pinned = code=%d body=%s", code, body)
	}
	pins1 := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if pins1.TotalCount != 2 || len(pins1.Items) != 2 || pins1.Items[0].SubsessionID != "topic:50" {
		t.Fatalf("pins1 = %+v", pins1)
	}
	// Holes untouched by message.pinned!
	if holes, err := st.ListHoles(ctx, "-1000000000500", 50); err != nil || len(holes) != 0 {
		t.Fatalf("message.pinned unexpectedly created/mutated holes: (%+v, %v)", holes, err)
	}
	// Cache hit within 60s
	code, _ = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID":    "-1000000000500",
		"subsessionID": "topic:50",
	})
	if code != http.StatusOK || pinnedCalls.Load() != 1 {
		t.Fatalf("expected message.pinned cache hit, calls=%d", pinnedCalls.Load())
	}

	// Fire OnPinnedMessages -> invalidates cache immediately, updates pinned_msg_id, emits telegram.session_state.updated!
	backend.mu.RLock()
	onPinned := backend.cb.OnPinnedMessages
	backend.mu.RUnlock()
	if onPinned == nil {
		t.Fatal("OnPinnedMessages callback not wired")
	}
	if err := onPinned(ctx, "-1000000000500", true, []int64{250}); err != nil {
		t.Fatalf("onPinned: %v", err)
	}
	svc.FlushEvents(ctx)
	if conv, _, _ := st.GetConversation(ctx, "-1000000000500"); conv.PinnedMsgID != 250 {
		t.Fatalf("conversations.pinned_msg_id = %d, want 250", conv.PinnedMsgID)
	}

	countStateEvents := func() int {
		n := 0
		for _, ev := range getEvents() {
			if ev.Type == contract.EventSessionStateUpdated {
				var p struct {
					SessionID string   `json:"sessionID"`
					Changed   []string `json:"changed"`
				}
				if json.Unmarshal(ev.Data, &p) == nil && p.SessionID == "-1000000000500" && len(p.Changed) == 1 && p.Changed[0] == "pin" {
					n++
				}
			}
		}
		return n
	}
	if got := countStateEvents(); got != 1 {
		t.Fatalf("expected 1 telegram.session_state.updated pin event, got %d", got)
	}

	// Duplicate identical OnPinnedMessages MUST NOT emit a duplicate event!
	if err := onPinned(ctx, "-1000000000500", true, []int64{250}); err != nil {
		t.Fatalf("duplicate onPinned: %v", err)
	}
	if got := countStateEvents(); got != 1 {
		t.Fatalf("duplicate onPinned emitted spurious event: count=%d, want 1", got)
	}

	// Next message.pinned call bypasses invalidated cache and calls backend again!
	code, _ = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID":    "-1000000000500",
		"subsessionID": "topic:50",
	})
	if code != http.StatusOK || pinnedCalls.Load() != 2 {
		t.Fatalf("expected invalidated message.pinned cache to refetch: code=%d calls=%d", code, pinnedCalls.Load())
	}

	// M5 regression: after reading topic:50 (caching two other pins [102, 90]), delivering the
	// identical OnPinnedMessages(..., true, [250]) MUST NOT emit a 2nd changed=["pin"] event!
	if err := onPinned(ctx, "-1000000000500", true, []int64{250}); err != nil {
		t.Fatalf("M5 repeat onPinned after topic read: %v", err)
	}
	if got := countStateEvents(); got != 1 {
		t.Fatalf("M5 violation: duplicate onPinned after reading another topic emitted extra event: count=%d, want 1", got)
	}

	// Offline fallback reads local conversations.pinned_msg_id + local message.
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   "-1000000000500",
		MsgID:       250,
		SenderID:    "20001",
		SenderName:  "PinSender",
		TimestampMS: curNow.UnixMilli(),
		MsgType:     model.MessageTypeText,
		Visible:     true,
		Content:     "Locally cached pinned notice",
	})
	backend.mu.RLock()
	onState := backend.cb.OnStateChanged
	backend.mu.RUnlock()
	onState(mtproto.BackendState{ConnectionState: contract.ConnectionStateStopped})

	code, body = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID": "-1000000000500",
	})
	if code != http.StatusOK {
		t.Fatalf("offline message.pinned code=%d body=%s", code, body)
	}
	offPins := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if offPins.TotalCount != 1 || len(offPins.Items) != 1 || offPins.Items[0].MessageID != "250" || offPins.Items[0].Snippet != "Locally cached pinned notice" {
		t.Fatalf("offPins = %+v", offPins)
	}

	// M4 offline regression: if local pinned message 250 belongs to topic:50, requesting General ("")
	// MUST return empty list & totalCount=0 (and requesting topic:50 returns it).
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    "-1000000000500",
		SubsessionID: "topic:50",
		MsgID:        250,
		SenderID:     "20001",
		SenderName:   "PinSender",
		TimestampMS:  curNow.UnixMilli(),
		MsgType:      model.MessageTypeText,
		Visible:      true,
		Content:      "Topic 50 pinned notice",
	})
	code, body = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID": "-1000000000500",
	})
	if code != http.StatusOK {
		t.Fatalf("M4 offline general message.pinned code=%d body=%s", code, body)
	}
	offGeneral := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if offGeneral.TotalCount != 0 || len(offGeneral.Items) != 0 {
		t.Fatalf("M4 violation: offline General returned topic:50 pin: %+v", offGeneral)
	}
	code, body = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID":    "-1000000000500",
		"subsessionID": "topic:50",
	})
	if code != http.StatusOK {
		t.Fatalf("M4 offline topic:50 message.pinned code=%d body=%s", code, body)
	}
	offTopic := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if offTopic.TotalCount != 1 || len(offTopic.Items) != 1 || offTopic.Items[0].MessageID != "250" {
		t.Fatalf("M4 offline topic:50 = %+v", offTopic)
	}
}

func TestUserServiceInFlightPinnedAndProfileDoNotOverwriteNewerOnPinnedM3(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	pinEntered := make(chan struct{})
	pinRelease := make(chan struct{})
	var pinCallCount atomic.Int32

	profEntered := make(chan struct{})
	profRelease := make(chan struct{})
	var profCallCount atomic.Int32

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{
					SessionID:   "-1000000000600",
					ChatType:    contract.ChatTypeSupergroup,
					TGID:        600,
					Title:       "Race Group",
					Membership:  contract.MembershipJoined,
					PinnedMsgID: 101,
					CanPost:     true,
				},
			},
		},
		fetchPinnedMessagesFn: func(_ context.Context, _ tgid.Peer, subsessionID string, _ bool, _ int) (mtproto.PinnedMessagesResult, error) {
			n := pinCallCount.Add(1)
			if n == 1 {
				close(pinEntered)
				<-pinRelease
				return mtproto.PinnedMessagesResult{
					Items: []contract.PinnedMessageSummary{
						{MessageID: "101", SubsessionID: subsessionID, Snippet: "Stale 101"},
						{MessageID: "90", SubsessionID: subsessionID, Snippet: "Older 90"},
					},
					TotalCount: 2,
				}, nil
			}
			return mtproto.PinnedMessagesResult{
				Items: []contract.PinnedMessageSummary{
					{MessageID: "102", SubsessionID: subsessionID, Snippet: "Fresh 102"},
				},
				TotalCount: 1,
			}, nil
		},
		fetchPeerProfileFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerProfileResult, error) {
			n := profCallCount.Add(1)
			if n == 1 {
				close(profEntered)
				<-profRelease
				return mtproto.PeerProfileResult{
					Conversation: &store.ConversationRecord{
						SessionID:   "-1000000000600",
						ChatType:    contract.ChatTypeSupergroup,
						TGID:        600,
						Title:       "Race Group",
						PinnedMsgID: 101,
						CanPost:     true,
					},
					CanPost:     true,
					PinnedMsgID: 101,
				}, nil
			}
			return mtproto.PeerProfileResult{
				Conversation: &store.ConversationRecord{
					SessionID:   "-1000000000600",
					ChatType:    contract.ChatTypeSupergroup,
					TGID:        600,
					Title:       "Race Group",
					PinnedMsgID: 102,
					CanPost:     true,
				},
				CanPost:     true,
				PinnedMsgID: 102,
			}, nil
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)
	backend.mu.RLock()
	onPinned := backend.cb.OnPinnedMessages
	backend.mu.RUnlock()

	// --- Race 1: In-flight message.pinned vs OnPinnedMessages(..., true, [102]) ---
	var (
		pinWG     sync.WaitGroup
		staleCode int
		staleBody []byte
		profWG    sync.WaitGroup
		profCode  int
		profBody  []byte
	)
	pinWG.Add(1)
	go func() {
		defer pinWG.Done()
		staleCode, staleBody = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
			"sessionID": "-1000000000600",
		})
	}()
	<-pinEntered

	// Also start in-flight peer.profile BEFORE OnPinnedMessages arrives!
	profWG.Add(1)
	go func() {
		defer profWG.Done()
		profCode, profBody = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{
			"peerID": "-1000000000600",
		})
	}()
	<-profEntered

	// Deliver newer OnPinnedMessages(..., true, [102]) while BOTH calls are in-flight.
	if err := onPinned(ctx, "-1000000000600", true, []int64{102}); err != nil {
		t.Fatalf("onPinned(102): %v", err)
	}

	// Release stale responses.
	close(pinRelease)
	close(profRelease)
	pinWG.Wait()
	profWG.Wait()

	if staleCode != http.StatusOK {
		t.Fatalf("first message.pinned code=%d body=%s", staleCode, staleBody)
	}
	if profCode != http.StatusOK {
		t.Fatalf("first peer.profile code=%d body=%s", profCode, profBody)
	}

	// Verify SQLite conversations.pinned_msg_id remained 102 (NOT overwritten back to stale 101!).
	if conv, _, _ := st.GetConversation(ctx, "-1000000000600"); conv.PinnedMsgID != 102 {
		t.Fatalf("M3 violation: SQLite pinned_msg_id = %d, want 102", conv.PinnedMsgID)
	}

	// Verify next message.pinned call does NOT hit stale cache -> invokes backend a 2nd time and returns [102]!
	code, body := callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID": "-1000000000600",
	})
	if code != http.StatusOK {
		t.Fatalf("second message.pinned code=%d body=%s", code, body)
	}
	freshPins := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if pinCallCount.Load() != 2 || len(freshPins.Items) != 1 || freshPins.Items[0].MessageID != "102" {
		t.Fatalf("M3 violation: second message.pinned = %+v (calls=%d), want fresh [102] with 2 calls", freshPins, pinCallCount.Load())
	}

	// Verify next peer.profile call does NOT hit stale cache -> invokes backend a 2nd time and returns pinned 102!
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{
		"peerID": "-1000000000600",
	})
	if code != http.StatusOK {
		t.Fatalf("second peer.profile code=%d body=%s", code, body)
	}
	freshProf := decodeToolData[contract.PeerProfile](t, body)
	if profCallCount.Load() != 2 || freshProf.PinnedMessage == nil || freshProf.PinnedMessage.MessageID != "102" {
		t.Fatalf("M3 violation: second peer.profile = %+v (calls=%d), want fresh pinned 102 with 2 calls", freshProf, profCallCount.Load())
	}
}

func TestBotServicePR2aReadOnlyInspectorTools(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "bot-pr2a.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	mgr, err := media.NewManager(media.Options{ServiceCtx: ctx, Store: st, MediaDir: filepath.Join(t.TempDir(), "media")})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	client, err := botapi.NewClient("123456:TESTTOKEN", botapi.WithBaseURL("http://127.0.0.1:1"))
	if err != nil {
		t.Fatalf("botapi.NewClient: %v", err)
	}
	defer client.Close()

	svc, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
		AccountID:  "bot:123456",
		BoundTGID:  123456,
		MorningURL: "http://127.0.0.1:1",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		Store:      st,
		Media:      mgr,
		BotClient:  client,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}
	t.Cleanup(svc.StopBackground)

	// Seed local conversation, users, members, and pinned message.
	_, _ = st.UpsertUser(ctx, store.UserRecord{UserID: "10001", FirstName: "Bob", Username: "bob_admin", Bio: "Admin bio"})
	_, _ = st.UpsertUser(ctx, store.UserRecord{UserID: "10002", FirstName: "HelperBot", Username: "helper_bot", IsBot: true})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:   "-1000000000500",
		ChatType:    contract.ChatTypeSupergroup,
		TGID:        500,
		Title:       "Bot Ops Group",
		Username:    "bot_ops",
		Description: "Operations channel",
		MemberCount: 12,
		PinnedMsgID: 42,
		Membership:  contract.MembershipJoined,
		CanPost:     true,
	})
	_, _ = st.ReplaceGroupMembers(ctx, "-1000000000500", []store.GroupMemberRecord{
		{SessionID: "-1000000000500", UserID: "10001", Role: "admin", CustomTitle: "Ops"},
		{SessionID: "-1000000000500", UserID: "10002", Role: "member"},
	})
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   "-1000000000500",
		MsgID:       42,
		SenderID:    "10001",
		SenderName:  "Bob",
		TimestampMS: now.UnixMilli(),
		MsgType:     model.MessageTypeText,
		Visible:     true,
		Content:     "Runbook link",
	})

	// 1. peer.profile (bot_limited)
	code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": "-1000000000500"})
	if code != http.StatusOK {
		t.Fatalf("bot peer.profile code=%d body=%s", code, body)
	}
	prof := decodeToolData[contract.PeerProfile](t, body)
	if prof.Scope != "bot_limited" || prof.Title != "Bot Ops Group" || prof.PinnedMessage == nil || prof.PinnedMessage.MessageID != "42" {
		t.Fatalf("bot profile = %+v", prof)
	}

	// 2. group.members (admins_only)
	code, body = callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
		"sessionID": "-1000000000500",
		"filter":    "admins",
	})
	if code != http.StatusOK {
		t.Fatalf("bot group.members code=%d body=%s", code, body)
	}
	gm := decodeToolData[tgchannel.GroupMembersResponse](t, body)
	if gm.Scope != "admins_only" || gm.TotalCount != 1 || len(gm.Members) != 1 || gm.Members[0].UserID != "10001" {
		t.Fatalf("bot group.members = %+v", gm)
	}

	// 3. message.pinned (local fallback)
	code, body = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID": "-1000000000500",
	})
	if code != http.StatusOK {
		t.Fatalf("bot message.pinned code=%d body=%s", code, body)
	}
	pins := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if pins.TotalCount != 1 || len(pins.Items) != 1 || pins.Items[0].Snippet != "Runbook link" || pins.Items[0].SenderUsername != "bob_admin" {
		t.Fatalf("bot message.pinned = %+v", pins)
	}
}

func TestUserServicePinnedMultiIDReplayDedupAcrossCachedTopicsM5(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	morningSrv, getEvents := startCaptureMorningServer(t)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{
					SessionID:  "-1000000000700",
					ChatType:   contract.ChatTypeSupergroup,
					TGID:       700,
					Title:      "Multi-Topic Forum",
					Membership: contract.MembershipJoined,
					IsForum:    true,
					CanPost:    true,
				},
			},
		},
		fetchPinnedMessagesFn: func(_ context.Context, _ tgid.Peer, subsessionID string, _ bool, _ int) (mtproto.PinnedMessagesResult, error) {
			if subsessionID == "topic:50" {
				return mtproto.PinnedMessagesResult{
					Items: []contract.PinnedMessageSummary{
						{MessageID: "250", SubsessionID: "topic:50", Snippet: "Topic pin 250"},
						{MessageID: "249", SubsessionID: "topic:50", Snippet: "Topic pin 249"},
					},
					TotalCount: 2,
				}, nil
			}
			return mtproto.PinnedMessagesResult{
				Items: []contract.PinnedMessageSummary{
					{MessageID: "101", SubsessionID: "", Snippet: "General pin 101"},
					{MessageID: "90", SubsessionID: "", Snippet: "General pin 90"},
				},
				TotalCount: 2,
			}, nil
		},
	}

	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
		opts.MorningURL = morningSrv.URL
		opts.MorningKey = "test-key"
	})
	connectTestUserServiceToMorning(t, svc)

	backend.mu.RLock()
	onPinned := backend.cb.OnPinnedMessages
	backend.mu.RUnlock()

	countPinEvents := func() int {
		n := 0
		for _, ev := range getEvents() {
			if ev.Type == contract.EventSessionStateUpdated {
				var p struct {
					SessionID string   `json:"sessionID"`
					Changed   []string `json:"changed"`
				}
				if json.Unmarshal(ev.Data, &p) == nil && p.SessionID == "-1000000000700" && len(p.Changed) == 1 && p.Changed[0] == "pin" {
					n++
				}
			}
		}
		return n
	}

	// 1. Initial multi-ID pin [249, 250] -> emits 1 event.
	if err := onPinned(ctx, "-1000000000700", true, []int64{249, 250}); err != nil {
		t.Fatalf("initial onPinned([249, 250]): %v", err)
	}
	svc.FlushEvents(ctx)
	if got := countPinEvents(); got != 1 {
		t.Fatalf("after initial pin: count=%d, want 1", got)
	}

	// 2. Populate complete caches for BOTH topic:50 ([250, 249]) and General ([101, 90]).
	if code, body := callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID":    "-1000000000700",
		"subsessionID": "topic:50",
	}); code != http.StatusOK {
		t.Fatalf("message.pinned(topic:50) code=%d body=%s", code, body)
	}
	if code, body := callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID": "-1000000000700",
	}); code != http.StatusOK {
		t.Fatalf("message.pinned(general) code=%d body=%s", code, body)
	}

	// 3. Replay identical batch [249, 250] -> MUST remain 1 event (NOT 2)!
	if err := onPinned(ctx, "-1000000000700", true, []int64{249, 250}); err != nil {
		t.Fatalf("replay onPinned([249, 250]): %v", err)
	}
	svc.FlushEvents(ctx)
	if got := countPinEvents(); got != 1 {
		t.Fatalf("M5 violation: multi-ID replay across cached topics emitted extra event: count=%d, want 1", got)
	}

	// 4. Single-ID repeat [250] -> MUST remain 1 event!
	if err := onPinned(ctx, "-1000000000700", true, []int64{250}); err != nil {
		t.Fatalf("single-ID repeat onPinned([250]): %v", err)
	}
	svc.FlushEvents(ctx)
	if got := countPinEvents(); got != 1 {
		t.Fatalf("M5 violation: single-ID repeat emitted extra event: count=%d, want 1", got)
	}

	// 5. Genuine new pin [251] -> MUST emit event #2!
	if err := onPinned(ctx, "-1000000000700", true, []int64{251}); err != nil {
		t.Fatalf("new pin onPinned([251]): %v", err)
	}
	svc.FlushEvents(ctx)
	if got := countPinEvents(); got != 2 {
		t.Fatalf("genuine new pin [251] count=%d, want 2", got)
	}
}

func TestUserServicePeerOnlineCountBasicGroupNoRPC(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	var onlineCalls atomic.Int32

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{
					SessionID:  "-90001",
					ChatType:   contract.ChatTypeGroup,
					TGID:       90001,
					Title:      "Synthetic Basic Group",
					Membership: contract.MembershipJoined,
					CanPost:    true,
				},
			},
		},
		fetchOnlineCountFn: func(_ context.Context, _ tgid.Peer) (int, error) {
			onlineCalls.Add(1)
			return 0, fmt.Errorf("messages.getOnlines must not be called on KindChat")
		},
	}

	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	code, body := callUserToolJSON(t, svc.Service(), "peer.online_count", map[string]any{
		"sessionID": "-90001",
	})
	if code != http.StatusOK {
		t.Fatalf("peer.online_count on basic group = code=%d body=%s, want 200", code, body)
	}
	if onlineCalls.Load() != 0 {
		t.Fatalf("peer.online_count on basic group made %d upstream RPCs, want 0", onlineCalls.Load())
	}
	oc := decodeToolData[tgchannel.OnlineCountResponse](t, body)
	if oc.OnlineCount != 0 || oc.Supported == nil || *oc.Supported {
		t.Fatalf("peer.online_count basic group response = %+v, want onlineCount=0 supported=false", oc)
	}
}

func TestUserServiceMessagePinnedPassesIsForumFlag(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	var (
		mu          sync.Mutex
		sawIsForum  = map[string]bool{}
		pinnedCalls atomic.Int32
	)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{
					SessionID:  "-1000000000801",
					ChatType:   contract.ChatTypeChannel,
					TGID:       801,
					Title:      "Synthetic Broadcast",
					Membership: contract.MembershipJoined,
					IsForum:    false,
				},
				{
					SessionID:  "-1000000000802",
					ChatType:   contract.ChatTypeSupergroup,
					TGID:       802,
					Title:      "Synthetic Forum",
					Membership: contract.MembershipJoined,
					IsForum:    true,
				},
			},
		},
		fetchPinnedMessagesFn: func(_ context.Context, peer tgid.Peer, _ string, isForum bool, _ int) (mtproto.PinnedMessagesResult, error) {
			pinnedCalls.Add(1)
			mu.Lock()
			sawIsForum[peer.SessionID()] = isForum
			mu.Unlock()
			return mtproto.PinnedMessagesResult{
				Items:      []contract.PinnedMessageSummary{{MessageID: "1", Snippet: "Pin"}},
				TotalCount: 1,
			}, nil
		},
	}

	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	if code, body := callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": "-1000000000801"}); code != http.StatusOK {
		t.Fatalf("message.pinned(broadcast) = (%d, %s)", code, body)
	}
	if code, body := callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": "-1000000000802"}); code != http.StatusOK {
		t.Fatalf("message.pinned(forum) = (%d, %s)", code, body)
	}
	if pinnedCalls.Load() != 2 {
		t.Fatalf("pinnedCalls = %d, want 2", pinnedCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if sawIsForum["-1000000000801"] {
		t.Fatal("expected isForum=false for non-forum channel")
	}
	if !sawIsForum["-1000000000802"] {
		t.Fatal("expected isForum=true for forum supergroup")
	}
}
