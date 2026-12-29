package channel_test

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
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
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func setupPR4BotHarness(
	t *testing.T,
	botID int64,
	nowFn func() time.Time,
	tgHandler http.HandlerFunc,
	bootstrap bool,
) (*store.Store, *tgchannel.BotService, func() []model.Event) {
	t.Helper()
	ctx := context.Background()
	if nowFn == nil {
		fixed := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
		nowFn = func() time.Time { return fixed }
	}

	morningSrv, getEvents := startCaptureMorningServer(t)

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_ = json.MarshalWrite(w, map[string]any{
				"ok": true,
				"result": map[string]any{
					"id":                          botID,
					"is_bot":                      true,
					"first_name":                  "OpsBot",
					"username":                    "ops_bot",
					"can_join_groups":             true,
					"can_read_all_group_messages": true,
				},
			})
			return
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"command":"status","description":"Check status"}]}`))
			return
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
			return
		}
		if tgHandler != nil {
			tgHandler(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(tgSrv.Close)

	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "bot-pr4.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	client, err := botapi.NewClient("7123456:SYNTH_PR4_TEST", botapi.WithBaseURL(tgSrv.URL))
	if err != nil {
		t.Fatalf("botapi.NewClient: %v", err)
	}
	t.Cleanup(client.Close)

	mgr, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(dir, "media"),
		Fetcher:    &media.BotAPIFetcher{Client: client},
	})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}

	svc, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  botID,
		Label:      "Ops Bot",
		MorningURL: morningSrv.URL,
		MorningKey: "test-key",
		StateDir:   filepath.Join(dir, "state"),
		Store:      st,
		Media:      mgr,
		BotClient:  client,
		Logger:     zerolog.Nop(),
		Now:        nowFn,
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- svc.Service().Run(runCtx) }()
	waitForPR4Condition(t, func() bool { return svc.Service().ChannelID() != "" }, "bot service tunnel online")
	t.Cleanup(func() {
		svc.StopBackground()
		cancel()
		<-runDone
	})

	if bootstrap {
		if err := svc.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
	}
	return st, svc, getEvents
}

func waitForPR4Condition(t *testing.T, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func collectPR4EventsByType(getEvents func() []model.Event, evType string) []model.Event {
	var out []model.Event
	for _, ev := range getEvents() {
		if ev.Type == evType {
			out = append(out, ev)
		}
	}
	return out
}

func TestPR4BotPeerProfileOnlineCacheRefreshOfflineAndSyncDelta(t *testing.T) {
	ctx := context.Background()
	curTime := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	var (
		timeMu       sync.Mutex
		getChatCalls atomic.Int32
		countCalls   atomic.Int32
		failGetChat  atomic.Bool
	)
	nowFn := func() time.Time {
		timeMu.Lock()
		defer timeMu.Unlock()
		return curTime
	}

	const (
		groupID      = "-1000000000500"
		discussionID = "-1000000000501"
		leftGroupID  = "-1000000000502"
		dmUserID     = "10001"
	)

	st, svc, getEvents := setupPR4BotHarness(t, 7123456, nowFn, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.UnmarshalRead(r.Body, &body)
		chatID := int64(body["chat_id"].(float64))

		switch {
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			getChatCalls.Add(1)
			if failGetChat.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":500,"description":"upstream error"}`))
				return
			}
			switch chatID {
			case -1000000000500:
				_, _ = w.Write([]byte(`{
					"ok": true,
					"result": {
						"id": -1000000000500,
						"type": "supergroup",
						"title": "Ops HQ",
						"username": "ops_hq",
						"active_usernames": ["ops_hq", "ops_mirror"],
						"is_forum": true,
						"description": "Updated ops description",
						"invite_link": "https://t.me/+synthInvite500",
						"linked_chat_id": -1000000000501,
						"permissions": {"can_send_messages": true, "can_pin_messages": true, "can_invite_users": true},
						"pinned_message": {
							"message_id": 77,
							"date": 1735300000,
							"chat": {"id": -1000000000500, "type": "supergroup", "is_forum": true},
							"from": {"id": 20001, "is_bot": false, "first_name": "Alice", "username": "alice_ops"},
							"text": "Deploy freeze in effect"
						}
					}
				}`))
			case -1000000000502:
				_, _ = w.Write([]byte(`{
					"ok": true,
					"result": {
						"id": -1000000000502,
						"type": "supergroup",
						"title": "Archived Left Group",
						"description": "Left group desc",
						"invite_link": "https://t.me/+left502"
					}
				}`))
			case 10001:
				_, _ = w.Write([]byte(`{
					"ok": true,
					"result": {
						"id": 10001,
						"type": "private",
						"first_name": "Bob",
						"last_name": "Builder",
						"username": "bob_main",
						"active_usernames": ["bob_main", "bob_alt"],
						"bio": "Staff Engineer"
					}
				}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`))
			}
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			countCalls.Add(1)
			if chatID == -1000000000500 {
				_, _ = w.Write([]byte(`{"ok":true,"result":88}`))
			} else {
				_, _ = w.Write([]byte(`{"ok":true,"result":15}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, true)

	// Seed local conversations and DM user.
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  groupID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       500,
		Title:      "Ops Old",
		Membership: contract.MembershipJoined,
		CanPost:    true,
	})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  discussionID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       501,
		Title:      "Ops Discussion",
		Username:   "ops_discuss",
		Membership: contract.MembershipJoined,
	})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  leftGroupID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       502,
		Title:      "Old Left",
		Membership: contract.MembershipLeft,
	})
	_, _ = st.UpsertUser(ctx, store.UserRecord{
		UserID:    dmUserID,
		FirstName: "Bob",
		Username:  "bob_old",
	})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  dmUserID,
		ChatType:   contract.ChatTypePrivate,
		TGID:       10001,
		PeerUserID: dmUserID,
		Title:      "Bob",
		Membership: contract.MembershipJoined,
	})

	seqBefore, _ := st.DirectorySeq(ctx)
	deltasBefore := len(collectPR2bSyncDeltas(getEvents))

	// 1. Online peer.profile on joined supergroup -> hydrates from getChat + getChatMemberCount, persists, emits contiguous sync.delta.
	code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID})
	if code != http.StatusOK {
		t.Fatalf("peer.profile(group) = (%d, %s)", code, body)
	}
	prof := decodeToolData[contract.PeerProfile](t, body)
	if prof.Scope != "bot_limited" || prof.Title != "Ops HQ" || prof.Bio != "Updated ops description" ||
		prof.InviteLink != "https://t.me/+synthInvite500" || prof.MemberCount != 88 ||
		!slices.Equal(prof.Usernames, []string{"ops_hq", "ops_mirror"}) ||
		!prof.CanViewMembers || !prof.CanPinMessages || !prof.CanInviteUsers ||
		prof.LinkedDiscussionSessionID != discussionID || prof.LinkedDiscussionTitle != "Ops Discussion" ||
		prof.LinkedDiscussionUsername != "ops_discuss" ||
		prof.PinnedMessage == nil || prof.PinnedMessage.MessageID != "77" ||
		prof.PinnedMessage.Snippet != "Deploy freeze in effect" || prof.PinnedMessage.SenderUsername != "alice_ops" {
		t.Fatalf("hydrated group PeerProfile mismatch: %+v", prof)
	}
	if getChatCalls.Load() != 1 || countCalls.Load() != 1 {
		t.Fatalf("expected 1 getChat & 1 getChatMemberCount call, got %d & %d", getChatCalls.Load(), countCalls.Load())
	}
	conv, _, _ := st.GetConversation(ctx, groupID)
	if conv.Description != "Updated ops description" || conv.InviteLink != "https://t.me/+synthInvite500" ||
		conv.MemberCount != 88 || conv.PinnedMsgID != 77 || !conv.CanPinMessages ||
		conv.LinkedDiscussionSessionID != discussionID || conv.Membership != contract.MembershipJoined {
		t.Fatalf("persisted group conversation mismatch: %+v", conv)
	}
	seqAfter1, _ := st.DirectorySeq(ctx)
	if seqAfter1 != seqBefore+1 {
		t.Fatalf("directory_seq = %d, want %d", seqAfter1, seqBefore+1)
	}
	waitForPR4Condition(t, func() bool { return len(collectPR2bSyncDeltas(getEvents)) == deltasBefore+1 }, "group profile sync.delta")
	if gotSeq := collectPR2bSyncDeltas(getEvents)[deltasBefore].Seq; gotSeq != seqAfter1 {
		t.Fatalf("sync.delta seq = %d, want %d", gotSeq, seqAfter1)
	}

	// 2. Second call within 60s hits cache (zero HTTP calls, zero seq bump).
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID})
	if code != http.StatusOK || getChatCalls.Load() != 1 {
		t.Fatalf("cached peer.profile = (%d, calls=%d)", code, getChatCalls.Load())
	}

	// 2b. Advancing clock past 60s TTL expires cache and re-fetches getChat.
	timeMu.Lock()
	curTime = curTime.Add(61 * time.Second)
	timeMu.Unlock()
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID})
	if code != http.StatusOK || getChatCalls.Load() != 2 {
		t.Fatalf("post-TTL peer.profile = (%d, calls=%d)", code, getChatCalls.Load())
	}

	// 3. refresh:true bypasses cache, hits getChat, but unchanged projection MUST NOT bump directory_seq or emit sync.delta!
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID, "refresh": true})
	if code != http.StatusOK || getChatCalls.Load() != 3 {
		t.Fatalf("refreshed peer.profile = (%d, calls=%d)", code, getChatCalls.Load())
	}
	seqAfterRefresh, _ := st.DirectorySeq(ctx)
	if seqAfterRefresh != seqAfter1 || len(collectPR2bSyncDeltas(getEvents)) != deltasBefore+1 {
		t.Fatalf("unchanged refresh bumped seq/deltas: seq=%d (want %d) deltas=%d", seqAfterRefresh, seqAfter1, len(collectPR2bSyncDeltas(getEvents)))
	}

	// 4. Online peer.profile on private DM hydrates user bio + active_usernames + canPinMessages=true, emits contiguous sync.delta.
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": dmUserID})
	if code != http.StatusOK {
		t.Fatalf("peer.profile(dm) = (%d, %s)", code, body)
	}
	dmProf := decodeToolData[contract.PeerProfile](t, body)
	if dmProf.Scope != "bot_limited" || dmProf.Bio != "Staff Engineer" ||
		!slices.Equal(dmProf.Usernames, []string{"bob_main", "bob_alt"}) ||
		!dmProf.CanPinMessages || !dmProf.HasDirectSession {
		t.Fatalf("dm PeerProfile = %+v", dmProf)
	}
	seqAfterDM, _ := st.DirectorySeq(ctx)
	if seqAfterDM != seqAfter1+1 {
		t.Fatalf("DM directory_seq = %d, want %d", seqAfterDM, seqAfter1+1)
	}
	waitForPR4Condition(t, func() bool { return len(collectPR2bSyncDeltas(getEvents)) == deltasBefore+2 }, "dm profile sync.delta")
	if gotSeq := collectPR2bSyncDeltas(getEvents)[deltasBefore+1].Seq; gotSeq != seqAfterDM {
		t.Fatalf("DM sync.delta seq = %d, want %d", gotSeq, seqAfterDM)
	}

	// 5. peer.profile on a LEFT group MUST preserve membership="left" and NOT bump directory_seq or emit sync.delta!
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": leftGroupID})
	if code != http.StatusOK {
		t.Fatalf("peer.profile(left) = (%d, %s)", code, body)
	}
	leftProf := decodeToolData[contract.PeerProfile](t, body)
	if leftProf.Membership != contract.MembershipLeft || leftProf.Bio != "Left group desc" {
		t.Fatalf("left group profile = %+v", leftProf)
	}
	leftConv, _, _ := st.GetConversation(ctx, leftGroupID)
	if leftConv.Membership != contract.MembershipLeft {
		t.Fatalf("left group membership overwritten to %q", leftConv.Membership)
	}
	seqAfterLeft, _ := st.DirectorySeq(ctx)
	if seqAfterLeft != seqAfterDM || len(collectPR2bSyncDeltas(getEvents)) != deltasBefore+2 {
		t.Fatalf("left group peer.profile bumped seq/deltas: seq=%d (want %d)", seqAfterLeft, seqAfterDM)
	}

	// 6. Upstream 500 failure on cached peer gracefully degrades to local SQLite with scope="bot_limited".
	failGetChat.Store(true)
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID, "refresh": true})
	if code != http.StatusOK {
		t.Fatalf("upstream failure fallback peer.profile = (%d, %s)", code, body)
	}
	fallbackProf := decodeToolData[contract.PeerProfile](t, body)
	if fallbackProf.Scope != "bot_limited" || fallbackProf.Title != "Ops HQ" || !fallbackProf.CanViewMembers {
		t.Fatalf("fallback profile mismatch: %+v", fallbackProf)
	}
	failGetChat.Store(false)

	// 7. Offline BotService (bootstrap=false) serves local SQLite without calling Telegram.
	var offlineCalls atomic.Int32
	offlineSt, offlineSvc, _ := setupPR4BotHarness(t, 7123456, nowFn, func(w http.ResponseWriter, _ *http.Request) {
		offlineCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}, false)
	_, _ = offlineSt.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:   groupID,
		ChatType:    contract.ChatTypeSupergroup,
		TGID:        500,
		Title:       "Offline Cached Group",
		Description: "Offline bio",
		MemberCount: 19,
		Membership:  contract.MembershipJoined,
	})
	code, body = callUserToolJSON(t, offlineSvc.Service(), "peer.profile", map[string]any{"peerID": groupID})
	if code != http.StatusOK || offlineCalls.Load() != 0 {
		t.Fatalf("offline peer.profile = (%d, calls=%d, body=%s)", code, offlineCalls.Load(), body)
	}
	offProf := decodeToolData[contract.PeerProfile](t, body)
	if offProf.Scope != "bot_limited" || offProf.Title != "Offline Cached Group" || !offProf.CanViewMembers {
		t.Fatalf("offline profile = %+v", offProf)
	}
}

func TestPR4BotGroupMembersOnlineFiltersPaginationBotCanPinAndHidden(t *testing.T) {
	ctx := context.Background()
	const (
		botID     int64 = 7123456
		groupID         = "-1000000000510"
		channelID       = "-1000000000511"
		hidden403       = "-1000000000512"
		hidden400       = "-1000000000513"
	)

	st, svc, getEvents := setupPR4BotHarness(t, botID, nil, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.UnmarshalRead(r.Body, &body)
		chatID := int64(body["chat_id"].(float64))

		switch {
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			_, _ = w.Write([]byte(`{"ok":true,"result":64}`))
		case strings.HasSuffix(r.URL.Path, "/getChatAdministrators"):
			switch chatID {
			case -1000000000510:
				_, _ = w.Write([]byte(`{
					"ok": true,
					"result": [
						{
							"status": "administrator",
							"user": {"id": 10002, "is_bot": false, "first_name": "Bob", "username": "bob_sre"},
							"custom_title": "SRE Lead",
							"can_pin_messages": false
						},
						{
							"status": "creator",
							"user": {"id": 10001, "is_bot": false, "first_name": "Alice", "username": "alice_new"},
							"custom_title": "Founder"
						},
						{
							"status": "administrator",
							"user": {"id": 7123456, "is_bot": true, "first_name": "OpsBot", "username": "ops_bot"},
							"custom_title": "Automation",
							"can_pin_messages": true
						}
					]
				}`))
			case -1000000000511:
				// M3: Broadcast channel requires can_edit_messages=true for pinChatMessage/unpinChatMessage.
				_, _ = w.Write([]byte(`{
					"ok": true,
					"result": [
						{
							"status": "administrator",
							"user": {"id": 7123456, "is_bot": true, "first_name": "OpsBot", "username": "ops_bot"},
							"can_edit_messages": true,
							"can_pin_messages": false
						}
					]
				}`))
			case -1000000000512:
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: bot is not an administrator"}`))
			case -1000000000513:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: CHAT_ADMIN_REQUIRED"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, true)

	// Seed supergroup, broadcast channel, and a directory-projected DM user (10001) whose username will change.
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:      groupID,
		ChatType:       contract.ChatTypeSupergroup,
		TGID:           510,
		Title:          "Ops Supergroup",
		Membership:     contract.MembershipJoined,
		CanPinMessages: false,
	})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:      channelID,
		ChatType:       contract.ChatTypeChannel,
		TGID:           511,
		Title:          "Announcements",
		Membership:     contract.MembershipJoined,
		CanPinMessages: false,
	})
	_, _ = st.UpsertUser(ctx, store.UserRecord{
		UserID:    "10001",
		FirstName: "Alice",
		Username:  "alice_old",
		IsContact: true,
	})

	seqBefore, _ := st.DirectorySeq(ctx)
	deltasBefore := len(collectPR2bSyncDeltas(getEvents))

	// 1. Page 1 of filter="recent" (offset=0, limit=2) -> owner sorted first, totalCount=64 (from getChatMemberCount), hasMore=true.
	code, body := callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
		"sessionID": groupID,
		"filter":    "recent",
		"offset":    0,
		"limit":     2,
	})
	if code != http.StatusOK {
		t.Fatalf("group.members page 1 = (%d, %s)", code, body)
	}
	gm1 := decodeToolData[tgchannel.GroupMembersResponse](t, body)
	if gm1.Scope != "admins_only" || gm1.TotalCount != 64 || !gm1.HasMore || gm1.NextOffset != 2 || len(gm1.Members) != 2 {
		t.Fatalf("group.members page 1 = %+v", gm1)
	}
	if gm1.Members[0].UserID != "10001" || gm1.Members[0].Role != "owner" || gm1.Members[0].CustomTitle != "Founder" {
		t.Fatalf("expected owner 10001 first, got %+v", gm1.Members[0])
	}

	// Verify bot can_pin_messages synced WITHOUT extra directory_seq bump (only +1 for 10001 username change!).
	conv, _, _ := st.GetConversation(ctx, groupID)
	if !conv.CanPinMessages {
		t.Fatal("expected bot can_pin_messages to be synced to true on supergroup")
	}
	seqAfterGroup, _ := st.DirectorySeq(ctx)
	if seqAfterGroup != seqBefore+1 {
		t.Fatalf("directory_seq = %d, want %d (only +1 for 10001 username change)", seqAfterGroup, seqBefore+1)
	}
	// Verify 10001 kept IsContact=true (M5) and sync.delta emitted updated Contacts (NOT RemovedContactIDs!).
	aliceStored, _, _ := st.GetUser(ctx, "10001")
	if !aliceStored.IsContact || aliceStored.Username != "alice_new" {
		t.Fatalf("M5 violation: alice stored = %+v, want IsContact=true username=alice_new", aliceStored)
	}
	waitForPR4Condition(t, func() bool { return len(collectPR2bSyncDeltas(getEvents)) == deltasBefore+1 }, "admin user sync.delta")
	gotDelta := collectPR2bSyncDeltas(getEvents)[deltasBefore]
	if gotDelta.Seq != seqAfterGroup || len(gotDelta.RemovedContactIDs) != 0 || len(gotDelta.Contacts) != 1 || gotDelta.Contacts[0].ID != "10001" {
		t.Fatalf("M5 violation: sync.delta = %+v, want Seq=%d Contacts=[10001] RemovedContactIDs=[]", gotDelta, seqAfterGroup)
	}

	// 2. Page 2 of filter="recent" (offset=2, limit=2) -> remaining 1 admin, hasMore=false.
	code, body = callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
		"sessionID": groupID,
		"filter":    "recent",
		"offset":    2,
		"limit":     2,
	})
	gm2 := decodeToolData[tgchannel.GroupMembersResponse](t, body)
	if code != http.StatusOK || gm2.HasMore || len(gm2.Members) != 1 || gm2.TotalCount != 64 {
		t.Fatalf("group.members page 2 = (%d, %+v)", code, gm2)
	}

	// 3. filter="admins" -> totalCount=3.
	code, body = callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
		"sessionID": groupID,
		"filter":    "admins",
	})
	gmAdmins := decodeToolData[tgchannel.GroupMembersResponse](t, body)
	if code != http.StatusOK || gmAdmins.TotalCount != 3 || len(gmAdmins.Members) != 3 {
		t.Fatalf("group.members(admins) = (%d, %+v)", code, gmAdmins)
	}

	// 4. filter="bots" -> only self bot 7123456.
	code, body = callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
		"sessionID": groupID,
		"filter":    "bots",
	})
	gmBots := decodeToolData[tgchannel.GroupMembersResponse](t, body)
	if code != http.StatusOK || gmBots.TotalCount != 1 || len(gmBots.Members) != 1 ||
		gmBots.Members[0].UserID != "7123456" || !gmBots.Members[0].IsBot || !gmBots.Members[0].IsSelf {
		t.Fatalf("group.members(bots) = (%d, %+v)", code, gmBots)
	}

	// 5. filter="search" matches customTitle ("SRE Lead").
	code, body = callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
		"sessionID": groupID,
		"filter":    "search",
		"query":     "sre lead",
	})
	gmSearch := decodeToolData[tgchannel.GroupMembersResponse](t, body)
	if code != http.StatusOK || gmSearch.TotalCount != 1 || len(gmSearch.Members) != 1 || gmSearch.Members[0].UserID != "10002" {
		t.Fatalf("group.members(search) = (%d, %+v)", code, gmSearch)
	}

	// 6. Broadcast channel: bot has can_edit_messages=true -> sets can_pin_messages=true with ZERO directory_seq bump!
	seqBeforeChan, _ := st.DirectorySeq(ctx)
	code, body = callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
		"sessionID": channelID,
		"filter":    "admins",
	})
	if code != http.StatusOK {
		t.Fatalf("group.members(channel) = (%d, %s)", code, body)
	}
	chConv, _, _ := st.GetConversation(ctx, channelID)
	seqAfterChan, _ := st.DirectorySeq(ctx)
	if !chConv.CanPinMessages || seqAfterChan != seqBeforeChan {
		t.Fatalf("channel canPinMessages=%v seq=%d (want true, %d)", chConv.CanPinMessages, seqAfterChan, seqBeforeChan)
	}

	// 7. Permission errors (403 and 400 CHAT_ADMIN_REQUIRED) return hidden=true, HTTP 200 (never 500!).
	for _, hid := range []string{hidden403, hidden400} {
		code, body = callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
			"sessionID": hid,
		})
		if code != http.StatusOK {
			t.Fatalf("hidden group.members(%s) = (%d, %s), want 200", hid, code, body)
		}
		gmHid := decodeToolData[tgchannel.GroupMembersResponse](t, body)
		if !gmHid.Hidden || gmHid.Scope != "admins_only" || len(gmHid.Members) != 0 || gmHid.TotalCount != 64 || gmHid.HasMore || gmHid.NextOffset != 0 {
			t.Fatalf("hidden group.members(%s) = %+v", hid, gmHid)
		}
	}
}

func TestPR4BotMessagePinnedTopicIsolationCacheInvalidationAndStaleInFlightGuard(t *testing.T) {
	ctx := context.Background()
	const forumID = "-1000000000600"

	var (
		getChatCalls atomic.Int32
		pinMode      atomic.Int32 // 0=topic50(250), 1=general(300), 2=stale(100) with barrier
		barrierStart chan struct{}
		barrierWait  chan struct{}
		barrierMu    sync.Mutex
	)

	st, svc, getEvents := setupPR4BotHarness(t, 7123456, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			getChatCalls.Add(1)
			mode := pinMode.Load()
			if mode == 2 {
				barrierMu.Lock()
				startCh := barrierStart
				waitCh := barrierWait
				barrierMu.Unlock()
				if startCh != nil {
					close(startCh)
				}
				if waitCh != nil {
					<-waitCh
				}
				_, _ = w.Write([]byte(`{
					"ok": true,
					"result": {
						"id": -1000000000600,
						"type": "supergroup",
						"title": "Ops Forum",
						"is_forum": true,
						"pinned_message": {
							"message_id": 100,
							"date": 1735300000,
							"chat": {"id": -1000000000600, "type": "supergroup", "is_forum": true},
							"text": "STALE PIN 100"
						}
					}
				}`))
				return
			}
			if mode == 1 {
				_, _ = w.Write([]byte(`{
					"ok": true,
					"result": {
						"id": -1000000000600,
						"type": "supergroup",
						"title": "Ops Forum",
						"is_forum": true,
						"pinned_message": {
							"message_id": 300,
							"date": 1735300500,
							"chat": {"id": -1000000000600, "type": "supergroup", "is_forum": true},
							"from": {"id": 10001, "is_bot": false, "first_name": "Alice", "username": "alice"},
							"text": "General pin 300"
						}
					}
				}`))
				return
			}
			// mode == 0: pinned message belongs to topic:50
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": {
					"id": -1000000000600,
					"type": "supergroup",
					"title": "Ops Forum",
					"is_forum": true,
					"pinned_message": {
						"message_id": 250,
						"message_thread_id": 50,
						"is_topic_message": true,
						"date": 1735300100,
						"chat": {"id": -1000000000600, "type": "supergroup", "is_forum": true},
						"from": {"id": 10001, "is_bot": false, "first_name": "Alice", "username": "alice"},
						"text": "Topic 50 pin"
					}
				}
			}`))
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			_, _ = w.Write([]byte(`{"ok":true,"result":20}`))
		case strings.HasSuffix(r.URL.Path, "/pinChatMessage"),
			strings.HasSuffix(r.URL.Path, "/unpinChatMessage"),
			strings.HasSuffix(r.URL.Path, "/leaveChat"):
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, true)

	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  forumID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       600,
		Title:      "Ops Forum",
		IsForum:    true,
		Membership: contract.MembershipJoined,
	})
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   forumID,
		MsgID:       400,
		SenderID:    "10001",
		SenderName:  "Alice",
		TimestampMS: time.Now().UnixMilli(),
		MsgType:     model.MessageTypeText,
		Visible:     true,
		Content:     "Newer pin 400",
	})

	// 1. Strict General ("") vs topic:50 isolation + 60s cache reuse!
	code, body := callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID": forumID,
	})
	if code != http.StatusOK {
		t.Fatalf("message.pinned(general) = (%d, %s)", code, body)
	}
	genPins := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if genPins.TotalCount != 0 || len(genPins.Items) != 0 {
		t.Fatalf("topic:50 pin leaked into General: %+v", genPins)
	}

	// Second call for topic:50 MUST reuse 60s pinnedCache (still 1 getChat call!) and return 250.
	code, body = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{
		"sessionID":    forumID,
		"subsessionID": "topic:50",
	})
	if code != http.StatusOK || getChatCalls.Load() != 1 {
		t.Fatalf("message.pinned(topic:50) = (%d, calls=%d, body=%s)", code, getChatCalls.Load(), body)
	}
	topicPins := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if topicPins.TotalCount != 1 || len(topicPins.Items) != 1 || topicPins.Items[0].MessageID != "250" || topicPins.Items[0].SubsessionID != "topic:50" {
		t.Fatalf("topic:50 pins = %+v", topicPins)
	}

	// 2. message.pin invalidates cache & emits deduplicated telegram.session_state.updated.
	pinMode.Store(1)
	stateEventsBefore := len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated))
	code, body = callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{
		"sessionID": forumID,
		"messageID": "300",
		"silent":    true,
	})
	if code != http.StatusOK {
		t.Fatalf("message.pin(300) = (%d, %s)", code, body)
	}
	// Repeat identical pin MUST be deduplicated (no duplicate pin event).
	code, _ = callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{
		"sessionID": forumID,
		"messageID": "300",
	})
	if code != http.StatusOK {
		t.Fatalf("repeat message.pin(300) = %d", code)
	}
	waitForPR4Condition(t, func() bool {
		return len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)) == stateEventsBefore+1
	}, "single deduplicated pin event")
	if got := len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)); got != stateEventsBefore+1 {
		t.Fatalf("expected exactly 1 deduplicated pin event, got %d", got-stateEventsBefore)
	}

	// Next message.pinned fetches fresh pin 300 from getChat (cache was invalidated).
	code, body = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": forumID})
	genPins2 := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if code != http.StatusOK || getChatCalls.Load() != 2 || genPins2.TotalCount != 1 || genPins2.Items[0].MessageID != "300" {
		t.Fatalf("post-pin message.pinned = (%d, calls=%d, %+v)", code, getChatCalls.Load(), genPins2)
	}

	// 3. Stale in-flight getChat vs newer message.pin race guard!
	// Invalidate cache by unpinning first, then start blocked getChat (mode=2 returning stale 100).
	_, _ = callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{"sessionID": forumID, "messageID": "300", "unpin": true})

	barrierMu.Lock()
	barrierStart = make(chan struct{})
	barrierWait = make(chan struct{})
	barrierMu.Unlock()
	pinMode.Store(2)

	pinnedDone := make(chan tgchannel.PinnedMessagesResponse, 1)
	go func() {
		_, b := callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": forumID})
		pinnedDone <- decodeToolData[tgchannel.PinnedMessagesResponse](t, b)
	}()

	// Wait until stale getChat is in flight.
	<-barrierStart

	// Now pin 400 while getChat(100) is still in flight!
	code, _ = callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{"sessionID": forumID, "messageID": "400"})
	if code != http.StatusOK {
		t.Fatalf("mid-flight message.pin(400) = %d", code)
	}

	// Unblock stale getChat(100).
	close(barrierWait)
	raceRes := <-pinnedDone

	// SQLite MUST still hold 400 (NEVER overwritten by stale 100) and raceRes MUST NOT return stale 100!
	conv, _, _ := st.GetConversation(ctx, forumID)
	if conv.PinnedMsgID != 400 {
		t.Fatalf("stale getChat overwrote conversations.pinned_msg_id = %d, want 400", conv.PinnedMsgID)
	}
	if len(raceRes.Items) != 1 || raceRes.Items[0].MessageID != "400" {
		t.Fatalf("stale getChat returned %+v instead of fresh pin 400", raceRes)
	}

	// 4. Stale in-flight peer.profile getChat vs newer session.leave race guard!
	barrierMu.Lock()
	barrierStart = make(chan struct{})
	barrierWait = make(chan struct{})
	barrierMu.Unlock()
	pinMode.Store(2)

	profDone := make(chan contract.PeerProfile, 1)
	go func() {
		_, b := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": forumID, "refresh": true})
		profDone <- decodeToolData[contract.PeerProfile](t, b)
	}()
	<-barrierStart

	code, _ = callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": forumID})
	if code != http.StatusOK {
		t.Fatalf("mid-flight session.leave = %d", code)
	}

	close(barrierWait)
	raceProf := <-profDone

	convAfterLeave, _, _ := st.GetConversation(ctx, forumID)
	if convAfterLeave.Membership != contract.MembershipLeft {
		t.Fatalf("stale getChat overwrote membership = %q, want left", convAfterLeave.Membership)
	}
	if raceProf.Membership != contract.MembershipLeft {
		t.Fatalf("race peer.profile returned membership=%q, want left", raceProf.Membership)
	}

	// 5. Offline message.pinned enforces strict General vs topic:50 isolation from SQLite.
	offSt, offSvc, _ := setupPR4BotHarness(t, 7123456, nil, nil, false)
	_, _ = offSt.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:   forumID,
		ChatType:    contract.ChatTypeSupergroup,
		TGID:        600,
		Title:       "Offline Forum",
		IsForum:     true,
		PinnedMsgID: 250,
		Membership:  contract.MembershipJoined,
	})
	_, _, _ = offSt.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    forumID,
		SubsessionID: "topic:50",
		MsgID:        250,
		SenderID:     "10001",
		SenderName:   "Alice",
		TimestampMS:  time.Now().UnixMilli(),
		MsgType:      model.MessageTypeText,
		Visible:      true,
		Content:      "Offline topic 50 pin",
	})
	code, body = callUserToolJSON(t, offSvc.Service(), "message.pinned", map[string]any{"sessionID": forumID})
	offGen := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if code != http.StatusOK || offGen.TotalCount != 0 || len(offGen.Items) != 0 {
		t.Fatalf("offline General leaked topic pin: (%d, %+v)", code, offGen)
	}
	code, body = callUserToolJSON(t, offSvc.Service(), "message.pinned", map[string]any{"sessionID": forumID, "subsessionID": "topic:50"})
	offTopic := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if code != http.StatusOK || offTopic.TotalCount != 1 || len(offTopic.Items) != 1 || offTopic.Items[0].MessageID != "250" {
		t.Fatalf("offline topic:50 pin mismatch: (%d, %+v)", code, offTopic)
	}
}

func TestPR4BotMessageForwardMultiTopicAndOutOfCoverage(t *testing.T) {
	ctx := context.Background()
	const (
		fromID = "-1000000000701" // NOT present in local SQLite!
		toID   = "-1000000000702"
	)

	var (
		mu       sync.Mutex
		requests []botapi.ForwardMessageRequest
		nextID   int64 = 900
	)

	st, svc, getEvents := setupPR4BotHarness(t, 7123456, nil, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/forwardMessage") {
			var req botapi.ForwardMessageRequest
			_ = json.UnmarshalRead(r.Body, &req)
			mu.Lock()
			requests = append(requests, req)
			nextID++
			mid := nextID
			mu.Unlock()
			_ = json.MarshalWrite(w, map[string]any{
				"ok": true,
				"result": map[string]any{
					"message_id":        mid,
					"message_thread_id": req.MessageThreadID,
					"is_topic_message":  req.MessageThreadID > 1,
					"date":              time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC).Unix(),
					"chat": map[string]any{
						"id":       req.ChatID,
						"type":     "supergroup",
						"title":    "Dest Forum",
						"is_forum": true,
					},
					"from": map[string]any{
						"id":         7123456,
						"is_bot":     true,
						"first_name": "OpsBot",
						"username":   "ops_bot",
					},
					"forward_origin": map[string]any{
						"type": "channel",
						"date": 1735299000,
						"chat": map[string]any{
							"id":       req.FromChatID,
							"type":     "channel",
							"title":    "Source Feed",
							"username": "src_feed",
						},
						"message_id": req.MessageID,
					},
					"text": "Forwarded item",
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}, true)

	// Validation: invalid/empty messageIDs and bad toSubsessionID rejected with 400.
	if code, _ := callUserToolJSON(t, svc.Service(), "message.forward", map[string]any{
		"fromSessionID": fromID,
		"toSessionID":   toID,
		"messageIDs":    []string{},
	}); code != http.StatusBadRequest {
		t.Fatalf("empty messageIDs = %d, want 400", code)
	}
	if code, _ := callUserToolJSON(t, svc.Service(), "message.forward", map[string]any{
		"fromSessionID": fromID,
		"toSessionID":   toID,
		"messageIDs":    []string{"0"},
	}); code != http.StatusBadRequest {
		t.Fatalf("non-positive messageID = %d, want 400", code)
	}
	if code, _ := callUserToolJSON(t, svc.Service(), "message.forward", map[string]any{
		"fromSessionID":  fromID,
		"toSessionID":    toID,
		"toSubsessionID": "bad-topic",
		"messageIDs":     []string{"501"},
	}); code != http.StatusBadRequest {
		t.Fatalf("invalid toSubsessionID = %d, want 400", code)
	}

	createdBefore := len(collectPR4EventsByType(getEvents, "message.created"))

	// Forward 2 out-of-coverage source messages into forum topic:40.
	code, body := callUserToolJSON(t, svc.Service(), "message.forward", map[string]any{
		"fromSessionID":  fromID,
		"toSessionID":    toID,
		"toSubsessionID": "topic:40",
		"messageIDs":     []string{"501", "502"},
	})
	if code != http.StatusOK {
		t.Fatalf("message.forward = (%d, %s)", code, body)
	}
	res := decodeToolData[struct {
		OK             bool `json:"ok"`
		ForwardedCount int  `json:"forwardedCount"`
	}](t, body)
	if !res.OK || res.ForwardedCount != 2 {
		t.Fatalf("message.forward result = %+v", res)
	}

	mu.Lock()
	gotReqs := slices.Clone(requests)
	mu.Unlock()
	if len(gotReqs) != 2 || gotReqs[0].MessageID != 501 || gotReqs[1].MessageID != 502 ||
		gotReqs[0].MessageThreadID != 40 || gotReqs[0].FromChatID != -1000000000701 || gotReqs[0].ChatID != -1000000000702 {
		t.Fatalf("forwardMessage wire requests mismatch: %+v", gotReqs)
	}

	// Both forwarded messages must be persisted in SQLite under topic:40 and emit message.created!
	for _, mid := range []int64{901, 902} {
		rec, ok, err := st.GetMessage(ctx, toID, mid)
		if err != nil || !ok || rec.SubsessionID != "topic:40" || rec.Content != "Forwarded item" {
			t.Fatalf("persisted forwarded msg %d = (%+v, ok=%v, err=%v)", mid, rec, ok, err)
		}
	}
	waitForPR4Condition(t, func() bool {
		return len(collectPR4EventsByType(getEvents, "message.created")) >= createdBefore+2
	}, "2 message.created events after forward")
}

func TestPR4BotPinUnpinLeaveMyChatMemberAndSkillTools(t *testing.T) {
	ctx := context.Background()
	const groupID = "-1000000000800"

	var (
		pinCalls   atomic.Int32
		unpinCalls atomic.Int32
		leaveCalls atomic.Int32
		chatCalls  atomic.Int32
	)

	st, svc, getEvents := setupPR4BotHarness(t, 7123456, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			chatCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":-1000000000800,"type":"supergroup","title":"PR4 Group"}}`))
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			_, _ = w.Write([]byte(`{"ok":true,"result":10}`))
		case strings.HasSuffix(r.URL.Path, "/pinChatMessage"):
			pinCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/unpinChatMessage"):
			unpinCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/leaveChat"):
			leaveCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, true)

	// 1. Verify /tools contains ALL 15 Bot extension tools and SKILL.md lists them all.
	toolsReq := httptest.NewRequest(http.MethodGet, "/tools", nil)
	toolsRec := httptest.NewRecorder()
	svc.Service().ServeHTTP(toolsRec, toolsReq)
	if toolsRec.Code != http.StatusOK {
		t.Fatalf("GET /tools = %d", toolsRec.Code)
	}
	var toolsResp struct {
		Data struct {
			Items []model.ToolSpec `json:"items"`
		} `json:"data"`
	}
	_ = json.Unmarshal(toolsRec.Body.Bytes(), &toolsResp)
	toolSet := make(map[string]bool, len(toolsResp.Data.Items))
	for _, spec := range toolsResp.Data.Items {
		toolSet[spec.Name] = true
	}
	allBotExtTools := []string{
		"account.health", "message.edit", "message.delete", "message.react",
		"message.context", "message.pinned", "message.forward", "message.pin",
		"topic.list", "peer.profile", "group.members",
		"peer.shared_counts", "peer.shared_media", "search.chat", "session.leave",
	}
	for _, name := range allBotExtTools {
		if !toolSet[name] {
			t.Fatalf("Bot /tools missing extension tool %q", name)
		}
	}

	skillReq := httptest.NewRequest(http.MethodPost, "/resources/read", strings.NewReader(`{"uri":"skill://telegram/SKILL.md"}`))
	skillReq.Header.Set("Content-Type", "application/json")
	skillRec := httptest.NewRecorder()
	svc.Service().ServeHTTP(skillRec, skillReq)
	if skillRec.Code != http.StatusOK {
		t.Fatalf("POST /resources/read skill://telegram/SKILL.md = (%d, %s)", skillRec.Code, skillRec.Body.String())
	}
	skillBody := skillRec.Body.String()
	for _, name := range allBotExtTools {
		if !strings.Contains(skillBody, name) {
			t.Fatalf("telegram SKILL.md missing Bot tool %q", name)
		}
	}

	// Seed conversation + local message.
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  groupID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       800,
		Title:      "PR4 Group",
		Membership: contract.MembershipJoined,
	})
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   groupID,
		MsgID:       10,
		SenderID:    "10001",
		SenderName:  "Alice",
		TimestampMS: time.Now().UnixMilli(),
		MsgType:     model.MessageTypeText,
		Visible:     true,
		Content:     "Keep me after leave",
	})

	// 2. Pin then Unpin updates conversations.pinned_msg_id and emits pin events.
	code, _ := callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{
		"sessionID": groupID,
		"messageID": "10",
		"silent":    true,
	})
	if code != http.StatusOK || pinCalls.Load() != 1 {
		t.Fatalf("message.pin = (%d, calls=%d)", code, pinCalls.Load())
	}
	c1, _, _ := st.GetConversation(ctx, groupID)
	if c1.PinnedMsgID != 10 {
		t.Fatalf("pinned_msg_id after pin = %d, want 10", c1.PinnedMsgID)
	}

	code, _ = callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{
		"sessionID": groupID,
		"messageID": "10",
		"unpin":     true,
	})
	if code != http.StatusOK || unpinCalls.Load() != 1 {
		t.Fatalf("message.pin(unpin) = (%d, calls=%d)", code, unpinCalls.Load())
	}
	c2, _, _ := st.GetConversation(ctx, groupID)
	if c2.PinnedMsgID != 0 {
		t.Fatalf("pinned_msg_id after unpin = %d, want 0", c2.PinnedMsgID)
	}

	// 3. Warm profileCache, then session.leave -> invalidates cache, preserves local message, emits sync.delta{RemovedGroupIDs} + membership event.
	code, _ = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID})
	if code != http.StatusOK || chatCalls.Load() != 1 {
		t.Fatalf("warm peer.profile = (%d, chatCalls=%d)", code, chatCalls.Load())
	}
	deltasBeforeLeave := len(collectPR2bSyncDeltas(getEvents))
	code, _ = callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": groupID})
	if code != http.StatusOK || leaveCalls.Load() != 1 {
		t.Fatalf("session.leave = (%d, leaveCalls=%d)", code, leaveCalls.Load())
	}
	c3, _, _ := st.GetConversation(ctx, groupID)
	if c3.Membership != contract.MembershipLeft {
		t.Fatalf("membership after leave = %q, want left", c3.Membership)
	}
	if _, ok, _ := st.GetMessage(ctx, groupID, 10); !ok {
		t.Fatal("session.leave MUST preserve local messages")
	}
	waitForPR4Condition(t, func() bool {
		for _, d := range collectPR2bSyncDeltas(getEvents)[deltasBeforeLeave:] {
			if slices.Contains(d.RemovedGroupIDs, groupID) {
				return true
			}
		}
		return false
	}, "RemovedGroupIDs sync.delta after bot session.leave")

	// Next peer.profile must miss cache (chatCalls == 2) because session.leave invalidated it!
	code, _ = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID})
	if code != http.StatusOK || chatCalls.Load() != 2 {
		t.Fatalf("post-leave peer.profile = (%d, chatCalls=%d), want 2", code, chatCalls.Load())
	}

	// 4. my_chat_member re-joining invalidates cache and emits sync.delta{Groups} + membership event!
	deltasBeforeRejoin := len(collectPR2bSyncDeltas(getEvents))
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 99,
		MyChatMember: &botapi.ChatMemberUpdated{
			Chat:          botapi.Chat{ID: -1000000000800, Type: "supergroup", Title: "PR4 Group"},
			NewChatMember: botapi.ChatMember{Status: "member", User: botapi.User{ID: 7123456, IsBot: true}},
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate my_chat_member: %v", err)
	}
	waitForPR4Condition(t, func() bool {
		for _, d := range collectPR2bSyncDeltas(getEvents)[deltasBeforeRejoin:] {
			for _, g := range d.Groups {
				if g.ID == groupID {
					return true
				}
			}
		}
		return false
	}, "Groups sync.delta after my_chat_member rejoin")

	// Next peer.profile must miss cache (chatCalls == 3) because my_chat_member invalidated it!
	code, _ = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID})
	if code != http.StatusOK || chatCalls.Load() != 3 {
		t.Fatalf("post-my_chat_member peer.profile = (%d, chatCalls=%d), want 3", code, chatCalls.Load())
	}
}

// --- PR #4 Review Must-Fix Regression Tests (M1–M7 + NB #1) ---

func TestPR4ReviewM1ForwardUnknownGroupContiguousSyncDelta(t *testing.T) {
	ctx := context.Background()
	const (
		fromID = "-1000000000701"
		toID   = "-1000000000702"
	)

	var nextID atomic.Int64
	nextID.Store(900)

	st, svc, getEvents := setupPR4BotHarness(t, 7123456, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/forwardMessage"):
			var req botapi.ForwardMessageRequest
			_ = json.UnmarshalRead(r.Body, &req)
			mid := nextID.Add(1)
			_ = json.MarshalWrite(w, map[string]any{
				"ok": true,
				"result": map[string]any{
					"message_id":        mid,
					"message_thread_id": req.MessageThreadID,
					"is_topic_message":  req.MessageThreadID > 1,
					"date":              time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC).Unix(),
					"chat":              map[string]any{"id": req.ChatID, "type": "supergroup", "title": "Unknown Dest Group", "is_forum": true},
					"from":              map[string]any{"id": 7123456, "is_bot": true, "first_name": "OpsBot", "username": "ops_bot"},
					"text":              "Forwarded item",
				},
			})
		case strings.HasSuffix(r.URL.Path, "/leaveChat"):
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, true)

	seq0, _ := st.DirectorySeq(ctx)
	deltas0 := len(collectPR2bSyncDeltas(getEvents))

	// 1. First forward to unknown group -1000000000702 (2 messages):
	// First message inserts group -> seq0+1 (Groups: [-1000000000702]); second message does NOT bump directory_seq!
	code, body := callUserToolJSON(t, svc.Service(), "message.forward", map[string]any{
		"fromSessionID":  fromID,
		"toSessionID":    toID,
		"toSubsessionID": "topic:40",
		"messageIDs":     []string{"501", "502"},
	})
	if code != http.StatusOK {
		t.Fatalf("first forward = (%d, %s)", code, body)
	}
	seq1, _ := st.DirectorySeq(ctx)
	if seq1 != seq0+1 {
		t.Fatalf("M1: directory_seq after first forward = %d, want %d", seq1, seq0+1)
	}
	waitForPR4Condition(t, func() bool { return len(collectPR2bSyncDeltas(getEvents)) == deltas0+1 }, "M1 forward Groups sync.delta")
	d1 := collectPR2bSyncDeltas(getEvents)[deltas0]
	if d1.Seq != seq0+1 || len(d1.Groups) != 1 || d1.Groups[0].ID != toID {
		t.Fatalf("M1: first sync.delta = %+v, want Seq=%d Groups=[%s]", d1, seq0+1, toID)
	}

	// 2. Subsequent forward to same group MUST NOT bump directory_seq or emit another delta.
	code, body = callUserToolJSON(t, svc.Service(), "message.forward", map[string]any{
		"fromSessionID": fromID,
		"toSessionID":   toID,
		"messageIDs":    []string{"503"},
	})
	if code != http.StatusOK {
		t.Fatalf("second forward = (%d, %s)", code, body)
	}
	seq2, _ := st.DirectorySeq(ctx)
	if seq2 != seq1 || len(collectPR2bSyncDeltas(getEvents)) != deltas0+1 {
		t.Fatalf("M1: second forward bumped seq/deltas: seq=%d (want %d) deltas=%d", seq2, seq1, len(collectPR2bSyncDeltas(getEvents))-deltas0)
	}

	// 3. Subsequent session.leave emits contiguous seq0+2 (RemovedGroupIDs: [-1000000000702]).
	code, body = callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": toID})
	if code != http.StatusOK {
		t.Fatalf("session.leave = (%d, %s)", code, body)
	}
	seq3, _ := st.DirectorySeq(ctx)
	if seq3 != seq0+2 {
		t.Fatalf("M1: directory_seq after leave = %d, want %d", seq3, seq0+2)
	}
	waitForPR4Condition(t, func() bool { return len(collectPR2bSyncDeltas(getEvents)) == deltas0+2 }, "M1 leave RemovedGroupIDs sync.delta")
	d2 := collectPR2bSyncDeltas(getEvents)[deltas0+1]
	if d2.Seq != seq0+2 || !slices.Equal(d2.RemovedGroupIDs, []string{toID}) {
		t.Fatalf("M1: leave sync.delta = %+v, want Seq=%d RemovedGroupIDs=[%s]", d2, seq0+2, toID)
	}
}

func TestPR4ReviewM2PreLeaveStaleGetChatNeverOverwritesPostRejoin(t *testing.T) {
	ctx := context.Background()
	const groupID = "-1000000000820"

	firstGetChatEntered := make(chan struct{})
	firstGetChatRelease := make(chan struct{})
	var getChatSeq atomic.Int32

	st, svc, getEvents := setupPR4BotHarness(t, 7123456, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			callNum := getChatSeq.Add(1)
			if callNum == 1 {
				close(firstGetChatEntered)
				<-firstGetChatRelease
				_, _ = w.Write([]byte(`{
					"ok": true,
					"result": {
						"id": -1000000000820,
						"type": "supergroup",
						"title": "Old",
						"description": "Stale old desc",
						"pinned_message": {
							"message_id": 100,
							"date": 1735300000,
							"chat": {"id": -1000000000820, "type": "supergroup"},
							"text": "Old Pin 100"
						}
					}
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": {
					"id": -1000000000820,
					"type": "supergroup",
					"title": "New",
					"description": "Fresh new desc",
					"pinned_message": {
						"message_id": 300,
						"date": 1735300500,
						"chat": {"id": -1000000000820, "type": "supergroup"},
						"text": "New Pin 300"
					}
				}
			}`))
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			_, _ = w.Write([]byte(`{"ok":true,"result":25}`))
		case strings.HasSuffix(r.URL.Path, "/leaveChat"):
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, true)

	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  groupID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       820,
		Title:      "Initial",
		Membership: contract.MembershipJoined,
	})
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   groupID,
		MsgID:       300,
		SenderID:    "10001",
		SenderName:  "Alice",
		TimestampMS: time.Now().UnixMilli(),
		MsgType:     model.MessageTypeText,
		Visible:     true,
		Content:     "New Pin 300",
	})

	// 1. Start first peer.profile(refresh=true) and pause inside getChat (will return Old / pin=100).
	staleDone := make(chan contract.PeerProfile, 1)
	go func() {
		_, b := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID, "refresh": true})
		staleDone <- decodeToolData[contract.PeerProfile](t, b)
	}()
	<-firstGetChatEntered

	// 2. session.leave -> my_chat_member(member) rejoin -> second peer.profile(refresh=true) commits New / pin=300 / joined.
	if code, body := callUserToolJSON(t, svc.Service(), "session.leave", map[string]any{"sessionID": groupID}); code != http.StatusOK {
		t.Fatalf("session.leave = (%d, %s)", code, body)
	}
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 200,
		MyChatMember: &botapi.ChatMemberUpdated{
			Chat:          botapi.Chat{ID: -1000000000820, Type: "supergroup", Title: "Rejoined"},
			NewChatMember: botapi.ChatMember{Status: "member", User: botapi.User{ID: 7123456, IsBot: true}},
		},
	}); err != nil {
		t.Fatalf("rejoin my_chat_member: %v", err)
	}
	if code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID, "refresh": true}); code != http.StatusOK {
		t.Fatalf("second peer.profile = (%d, %s)", code, body)
	}

	seqBeforeRelease, _ := st.DirectorySeq(ctx)
	waitForPR4Condition(t, func() bool {
		ds := collectPR2bSyncDeltas(getEvents)
		return len(ds) > 0 && ds[len(ds)-1].Seq == seqBeforeRelease
	}, "post-rejoin sync.delta settled")
	deltasBeforeRelease := len(collectPR2bSyncDeltas(getEvents))

	// 3. Release stale first getChat (Old / pin=100).
	close(firstGetChatRelease)
	staleProf := <-staleDone

	// Assert SQLite, returned profile, and host sync.delta ALL keep New / 300 / joined with ZERO rollback delta!
	conv, _, _ := st.GetConversation(ctx, groupID)
	if conv.Title != "New" || conv.PinnedMsgID != 300 || conv.Membership != contract.MembershipJoined {
		t.Fatalf("M2 violation: SQLite rolled back to %+v, want New / 300 / joined", conv)
	}
	if staleProf.Title != "New" || staleProf.Membership != contract.MembershipJoined || staleProf.PinnedMessage == nil || staleProf.PinnedMessage.MessageID != "300" {
		t.Fatalf("M2 violation: stale call returned %+v, want New / 300 / joined", staleProf)
	}
	seqAfterRelease, _ := st.DirectorySeq(ctx)
	if seqAfterRelease != seqBeforeRelease || len(collectPR2bSyncDeltas(getEvents)) != deltasBeforeRelease {
		t.Fatalf("M2 violation: stale getChat emitted rollback delta! seq %d->%d deltas %d->%d",
			seqBeforeRelease, seqAfterRelease, deltasBeforeRelease, len(collectPR2bSyncDeltas(getEvents)))
	}
}

func TestPR4ReviewM3CanPinDerivationDemotionAndStateUpdatedEvents(t *testing.T) {
	ctx := context.Background()
	const (
		botID     int64 = 7123456
		channelID       = "-1000000000830"
		groupID         = "-1000000000831"
	)

	var (
		channelCanEdit  atomic.Bool
		groupBotIsAdmin atomic.Bool
	)
	groupBotIsAdmin.Store(true)

	st, svc, getEvents := setupPR4BotHarness(t, botID, nil, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.UnmarshalRead(r.Body, &body)
		chatID := int64(body["chat_id"].(float64))

		switch {
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			_, _ = w.Write([]byte(`{"ok":true,"result":12}`))
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": {
					"id": -1000000000831,
					"type": "supergroup",
					"title": "Pin Rights Group",
					"permissions": {"can_send_messages": true, "can_pin_messages": false}
				}
			}`))
		case strings.HasSuffix(r.URL.Path, "/getChatAdministrators"):
			if chatID == -1000000000830 {
				if channelCanEdit.Load() {
					_, _ = w.Write([]byte(`{"ok":true,"result":[{"status":"administrator","user":{"id":7123456,"is_bot":true,"first_name":"OpsBot"},"can_post_messages":true,"can_edit_messages":true}]}`))
				} else {
					_, _ = w.Write([]byte(`{"ok":true,"result":[{"status":"administrator","user":{"id":7123456,"is_bot":true,"first_name":"OpsBot"},"can_post_messages":true,"can_edit_messages":false}]}`))
				}
				return
			}
			if groupBotIsAdmin.Load() {
				_, _ = w.Write([]byte(`{"ok":true,"result":[{"status":"administrator","user":{"id":7123456,"is_bot":true,"first_name":"OpsBot"},"can_pin_messages":true}]}`))
			} else {
				_, _ = w.Write([]byte(`{"ok":true,"result":[{"status":"creator","user":{"id":10001,"is_bot":false,"first_name":"Alice"}}]}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, true)

	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:      channelID,
		ChatType:       contract.ChatTypeChannel,
		TGID:           830,
		Title:          "Broadcast Chan",
		Membership:     contract.MembershipJoined,
		CanPinMessages: false,
	})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:      groupID,
		ChatType:       contract.ChatTypeSupergroup,
		TGID:           831,
		Title:          "Pin Rights Group",
		Membership:     contract.MembershipJoined,
		CanPinMessages: false,
	})

	// (a) Channel with ONLY can_post_messages=true -> canPinMessages MUST be false!
	if code, body := callUserToolJSON(t, svc.Service(), "group.members", map[string]any{"sessionID": channelID}); code != http.StatusOK {
		t.Fatalf("channel group.members (post only) = (%d, %s)", code, body)
	}
	ch1, _, _ := st.GetConversation(ctx, channelID)
	if ch1.CanPinMessages {
		t.Fatal("M3 violation: channel with only can_post_messages MUST have canPinMessages=false")
	}

	// Channel with can_edit_messages=true -> canPinMessages becomes true + emits changed:["profile"]!
	channelCanEdit.Store(true)
	evBefore := len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated))
	if code, body := callUserToolJSON(t, svc.Service(), "group.members", map[string]any{"sessionID": channelID}); code != http.StatusOK {
		t.Fatalf("channel group.members (can_edit) = (%d, %s)", code, body)
	}
	ch2, _, _ := st.GetConversation(ctx, channelID)
	if !ch2.CanPinMessages {
		t.Fatal("M3 violation: channel with can_edit_messages MUST have canPinMessages=true")
	}
	waitForPR4Condition(t, func() bool {
		return len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)) == evBefore+1
	}, "M3 channel canPinMessages profile state event")

	// Unchanged repeat MUST emit 0 events!
	if code, _ := callUserToolJSON(t, svc.Service(), "group.members", map[string]any{"sessionID": channelID}); code != http.StatusOK {
		t.Fatalf("channel group.members repeat = %d", code)
	}
	if got := len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)); got != evBefore+1 {
		t.Fatalf("M3 violation: unchanged group.members emitted extra state events (%d -> %d)", evBefore+1, got)
	}

	// (b) Supergroup: initially false -> group.members grants true (emits changed:["profile"]) -> my_chat_member demotes to member -> false!
	evBefore = len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated))
	if code, _ := callUserToolJSON(t, svc.Service(), "group.members", map[string]any{"sessionID": groupID}); code != http.StatusOK {
		t.Fatalf("group.members grant = %d", code)
	}
	waitForPR4Condition(t, func() bool {
		return len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)) == evBefore+1
	}, "M3 supergroup grant profile event")
	gConv1, _, _ := st.GetConversation(ctx, groupID)
	if !gConv1.CanPinMessages {
		t.Fatal("expected supergroup canPinMessages=true after group.members")
	}

	// Demote bot via my_chat_member(status="member") -> canPinMessages MUST immediately become false even after peer.profile(refresh=true)!
	evBefore = len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated))
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 301,
		MyChatMember: &botapi.ChatMemberUpdated{
			Chat:          botapi.Chat{ID: -1000000000831, Type: "supergroup", Title: "Pin Rights Group"},
			NewChatMember: botapi.ChatMember{Status: "member", User: botapi.User{ID: botID, IsBot: true}},
		},
	}); err != nil {
		t.Fatalf("demote my_chat_member: %v", err)
	}
	waitForPR4Condition(t, func() bool {
		return len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)) == evBefore+1
	}, "M3 demotion profile event")

	code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID, "refresh": true})
	prof := decodeToolData[contract.PeerProfile](t, body)
	if code != http.StatusOK || prof.CanPinMessages {
		t.Fatalf("M3 violation: post-demotion peer.profile(refresh=true) = (%d, canPinMessages=%v), want false", code, prof.CanPinMessages)
	}

	// (c) Also verify demotion discovered solely via group.members (bot absent from admin list)!
	// First promote again via my_chat_member, then remove bot from getChatAdministrators and call group.members.
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 302,
		MyChatMember: &botapi.ChatMemberUpdated{
			Chat:          botapi.Chat{ID: -1000000000831, Type: "supergroup", Title: "Pin Rights Group"},
			NewChatMember: botapi.ChatMember{Status: "administrator", CanPinMessages: true, User: botapi.User{ID: botID, IsBot: true}},
		},
	}); err != nil {
		t.Fatalf("promote my_chat_member: %v", err)
	}
	svc.FlushEvents(ctx)
	groupBotIsAdmin.Store(false)
	evBefore = len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated))
	if code, _ := callUserToolJSON(t, svc.Service(), "group.members", map[string]any{"sessionID": groupID}); code != http.StatusOK {
		t.Fatalf("group.members demotion = %d", code)
	}
	waitForPR4Condition(t, func() bool {
		return len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)) == evBefore+1
	}, "M3 group.members revocation event")
	gConv2, _, _ := st.GetConversation(ctx, groupID)
	if gConv2.CanPinMessages {
		t.Fatal("M3 violation: group.members absent bot MUST revoke sticky canPinMessages=true")
	}
}

func TestPR4ReviewM4OutOfCoverageTopicPinNeverLeaksToGeneralOn403Fallback(t *testing.T) {
	ctx := context.Background()
	const forumID = "-1000000000840"

	var forbidGetChat atomic.Bool

	st, svc, _ := setupPR4BotHarness(t, 7123456, nil, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getChat") {
			if forbidGetChat.Load() {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: bot was kicked"}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": {
					"id": -1000000000840,
					"type": "supergroup",
					"title": "Forum M4",
					"is_forum": true,
					"pinned_message": {
						"message_id": 250,
						"message_thread_id": 50,
						"is_topic_message": true,
						"date": 1735300100,
						"chat": {"id": -1000000000840, "type": "supergroup", "is_forum": true},
						"text": "Topic 50 pin (out of local DB)"
					}
				}
			}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}, true)

	// Seed forum conversation WITHOUT row 250 in local messages table.
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  forumID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       840,
		Title:      "Forum M4",
		IsForum:    true,
		Membership: contract.MembershipJoined,
	})

	// 1. Online message.pinned observes topic:50 / 250.
	code, body := callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": forumID, "subsessionID": "topic:50"})
	p1 := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if code != http.StatusOK || p1.TotalCount != 1 || p1.Items[0].MessageID != "250" {
		t.Fatalf("online topic:50 pin = (%d, %+v)", code, p1)
	}

	// 2. Bot is kicked (my_chat_member left) and getChat now returns 403!
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 400,
		MyChatMember: &botapi.ChatMemberUpdated{
			Chat:          botapi.Chat{ID: -1000000000840, Type: "supergroup", Title: "Forum M4", IsForum: true},
			NewChatMember: botapi.ChatMember{Status: "left", User: botapi.User{ID: 7123456, IsBot: true}},
		},
	}); err != nil {
		t.Fatalf("my_chat_member left: %v", err)
	}
	forbidGetChat.Store(true)

	// 3. Fallback for General ("") MUST return items=[], totalCount=0 (NEVER leak 250 into General!).
	code, body = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": forumID})
	genFallback := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if code != http.StatusOK || genFallback.TotalCount != 0 || len(genFallback.Items) != 0 {
		t.Fatalf("M4 violation: topic:50 pin leaked into General on 403 fallback: (%d, %+v)", code, genFallback)
	}

	// 4. Fallback for topic:50 retains known pin 250 cleanly!
	code, body = callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": forumID, "subsessionID": "topic:50"})
	topicFallback := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if code != http.StatusOK || topicFallback.TotalCount != 1 || len(topicFallback.Items) != 1 || topicFallback.Items[0].MessageID != "250" {
		t.Fatalf("M4: topic:50 fallback = (%d, %+v), want 250", code, topicFallback)
	}
}

func TestPR4ReviewM5GroupMembersPreservesMultiUsernamesIsContactAndAtQuery(t *testing.T) {
	ctx := context.Background()
	const (
		groupID = "-1000000000850"
		aliceID = "10001"
	)

	st, svc, getEvents := setupPR4BotHarness(t, 7123456, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": {
					"id": 10001,
					"type": "private",
					"first_name": "Alice",
					"username": "alice",
					"active_usernames": ["alice", "alice_ops"],
					"bio": "Principal Engineer"
				}
			}`))
		case strings.HasSuffix(r.URL.Path, "/getChatAdministrators"):
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": [
					{
						"status": "creator",
						"user": {"id": 10001, "is_bot": false, "first_name": "Alice", "username": "alice"},
						"custom_title": "Owner"
					}
				]
			}`))
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			_, _ = w.Write([]byte(`{"ok":true,"result":5}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, true)

	_, _ = st.UpsertUser(ctx, store.UserRecord{
		UserID:    aliceID,
		FirstName: "Alice",
		Username:  "alice",
		IsContact: true,
	})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  groupID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       850,
		Title:      "Multi-Username Group",
		Membership: contract.MembershipJoined,
	})

	// 1. peer.profile(10001) syncs active_usernames=["alice", "alice_ops"].
	if code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": aliceID}); code != http.StatusOK {
		t.Fatalf("peer.profile(10001) = (%d, %s)", code, body)
	}
	seqAfterProfile, _ := st.DirectorySeq(ctx)
	waitForPR4Condition(t, func() bool {
		ds := collectPR2bSyncDeltas(getEvents)
		return len(ds) > 0 && ds[len(ds)-1].Seq == seqAfterProfile
	}, "peer.profile sync.delta settled")
	deltasBeforeMembers := len(collectPR2bSyncDeltas(getEvents))

	// 2. group.members returns Alice with only single username="alice" -> MUST preserve ["alice", "alice_ops"] AND IsContact=true!
	code, body := callUserToolJSON(t, svc.Service(), "group.members", map[string]any{"sessionID": groupID})
	if code != http.StatusOK {
		t.Fatalf("group.members = (%d, %s)", code, body)
	}
	gm := decodeToolData[tgchannel.GroupMembersResponse](t, body)
	if len(gm.Members) != 1 || !slices.Equal(gm.Members[0].Usernames, []string{"alice", "alice_ops"}) {
		t.Fatalf("M5 violation: group.members response Usernames = %v, want [alice alice_ops]", gm.Members[0].Usernames)
	}
	aliceAfter, _, _ := st.GetUser(ctx, aliceID)
	if !aliceAfter.IsContact || !slices.Equal(aliceAfter.Usernames, []string{"alice", "alice_ops"}) || aliceAfter.Bio != "Principal Engineer" {
		t.Fatalf("M5 violation: SQLite user clobbered: %+v", aliceAfter)
	}
	// ZERO bogus RemovedContactIDs delta!
	for _, d := range collectPR2bSyncDeltas(getEvents)[deltasBeforeMembers:] {
		if len(d.RemovedContactIDs) > 0 {
			t.Fatalf("M5 violation: bogus RemovedContactIDs emitted: %+v", d)
		}
	}

	// 3. NB #1: Searching with leading "@" ("@alice_ops" and "@alice") matches cleanly!
	for _, q := range []string{"@alice", "@alice_ops"} {
		code, body = callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
			"sessionID": groupID,
			"filter":    "search",
			"query":     q,
		})
		res := decodeToolData[tgchannel.GroupMembersResponse](t, body)
		if code != http.StatusOK || len(res.Members) != 1 || res.Members[0].UserID != aliceID {
			t.Fatalf("NB #1 search(%q) = (%d, %+v), want Alice", q, code, res)
		}
	}
}

func TestPR4ReviewM6ExternalPinServiceMessageUpdatesDBAndDeduplicatesSelfPin(t *testing.T) {
	ctx := context.Background()
	const groupID = "-1000000000860"

	st, svc, getEvents := setupPR4BotHarness(t, 7123456, nil, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pinChatMessage") {
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}, true)

	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  groupID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       860,
		Title:      "External Pin Group",
		Membership: contract.MembershipJoined,
	})

	// 1. External admin pins msg 77 -> service message 78 arrives via ProcessUpdate!
	evBefore := len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated))
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 600,
		Message: &botapi.Message{
			MessageID: 78,
			Date:      time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC).Unix(),
			Chat:      botapi.Chat{ID: -1000000000860, Type: "supergroup", Title: "External Pin Group"},
			From:      &botapi.User{ID: 10001, FirstName: "Alice", Username: "alice"},
			PinnedMessage: &botapi.Message{
				MessageID: 77,
				Date:      time.Date(2026, 12, 27, 13, 55, 0, 0, time.UTC).Unix(),
				Chat:      botapi.Chat{ID: -1000000000860, Type: "supergroup", Title: "External Pin Group"},
				Text:      "External pinned message 77",
			},
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate external pin: %v", err)
	}

	conv, _, _ := st.GetConversation(ctx, groupID)
	if conv.PinnedMsgID != 77 {
		t.Fatalf("M6 violation: SQLite pinned_msg_id = %d, want 77", conv.PinnedMsgID)
	}
	waitForPR4Condition(t, func() bool {
		return len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)) == evBefore+1
	}, "M6 external pin state event")

	// 2. Bot itself pins msg 88 via message.pin, followed by Telegram echoing service message with pinned_message=88 -> MUST deduplicate to 1 total pin event!
	evBeforeSelf := len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated))
	if code, body := callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{
		"sessionID": groupID,
		"messageID": "88",
	}); code != http.StatusOK {
		t.Fatalf("message.pin(88) = (%d, %s)", code, body)
	}
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 601,
		Message: &botapi.Message{
			MessageID: 89,
			Date:      time.Date(2026, 12, 27, 14, 0, 1, 0, time.UTC).Unix(),
			Chat:      botapi.Chat{ID: -1000000000860, Type: "supergroup", Title: "External Pin Group"},
			From:      &botapi.User{ID: 7123456, IsBot: true, FirstName: "OpsBot"},
			PinnedMessage: &botapi.Message{
				MessageID: 88,
				Date:      time.Date(2026, 12, 27, 13, 59, 0, 0, time.UTC).Unix(),
				Chat:      botapi.Chat{ID: -1000000000860, Type: "supergroup", Title: "External Pin Group"},
				Text:      "Bot pinned message 88",
			},
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate echoed bot pin: %v", err)
	}
	waitForPR4Condition(t, func() bool {
		return len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)) == evBeforeSelf+1
	}, "M6 self pin state event")
	if got := len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)); got != evBeforeSelf+1 {
		t.Fatalf("M6 violation: self pin + service msg echo emitted %d events, want exactly 1", got-evBeforeSelf)
	}
}

func TestPR4ReviewM7GetChatMemberCount429PropagatesUnavailableAndRetryAfter(t *testing.T) {
	ctx := context.Background()
	const groupID = "-1000000000870"

	st, svc, _ := setupPR4BotHarness(t, 7123456, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":-1000000000870,"type":"supergroup","title":"Rate Limited Group"}}`))
		case strings.HasSuffix(r.URL.Path, "/getChatAdministrators"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"status":"creator","user":{"id":10001,"is_bot":false,"first_name":"Alice"}}]}`))
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 65","parameters":{"retry_after":65}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, true)

	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  groupID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       870,
		Title:      "Rate Limited Group",
		Membership: contract.MembershipJoined,
	})

	// 1. peer.profile(refresh=true) MUST return 503 common.unavailable with retryAfterSeconds: 65!
	code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID, "refresh": true})
	if code != http.StatusServiceUnavailable || !strings.Contains(string(body), `"common.unavailable"`) || !strings.Contains(string(body), `"retryAfterSeconds":65`) {
		t.Fatalf("M7 violation: peer.profile 429 = (%d, %s), want 503 common.unavailable retryAfterSeconds=65", code, body)
	}

	// 2. group.members MUST return 503 common.unavailable with retryAfterSeconds: 65!
	code, body = callUserToolJSON(t, svc.Service(), "group.members", map[string]any{"sessionID": groupID})
	if code != http.StatusServiceUnavailable || !strings.Contains(string(body), `"common.unavailable"`) || !strings.Contains(string(body), `"retryAfterSeconds":65`) {
		t.Fatalf("M7 violation: group.members 429 = (%d, %s), want 503 common.unavailable retryAfterSeconds=65", code, body)
	}
}

// --- PR #4 Review R2 Interleaving Regression Tests (M3 & M6) ---

func TestPR4ReviewR2M3InFlightGroupMembersNeverOverwritesNewerMyChatMemberDemotion(t *testing.T) {
	ctx := context.Background()
	const (
		botID   int64 = 7123456
		groupID       = "-1000000000880"
	)

	countEntered := make(chan struct{})
	countRelease := make(chan struct{})
	var countPauseOnce sync.Once

	st, svc, getEvents := setupPR4BotHarness(t, botID, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChatAdministrators"):
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": [
					{"status": "administrator", "user": {"id": 7123456, "is_bot": true, "first_name": "OpsBot"}, "can_pin_messages": true}
				]
			}`))
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			countPauseOnce.Do(func() {
				close(countEntered)
				<-countRelease
			})
			_, _ = w.Write([]byte(`{"ok":true,"result":20}`))
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": {
					"id": -1000000000880,
					"type": "supergroup",
					"title": "R2 M3 Group",
					"permissions": {"can_send_messages": true, "can_pin_messages": false}
				}
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, true)

	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:      groupID,
		ChatType:       contract.ChatTypeSupergroup,
		TGID:           880,
		Title:          "R2 M3 Group",
		Membership:     contract.MembershipJoined,
		MemberCount:    20,
		CanPinMessages: false,
	})

	// 1. Promote Bot via my_chat_member(administrator, can_pin_messages=true).
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 700,
		MyChatMember: &botapi.ChatMemberUpdated{
			Chat:          botapi.Chat{ID: -1000000000880, Type: "supergroup", Title: "R2 M3 Group"},
			NewChatMember: botapi.ChatMember{Status: "administrator", CanPinMessages: true, User: botapi.User{ID: botID, IsBot: true}},
		},
	}); err != nil {
		t.Fatalf("promote my_chat_member: %v", err)
	}
	waitForPR4Condition(t, func() bool {
		return len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)) == 1
	}, "promotion profile event")
	evBeforeDemote := len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated))

	// 2. Call group.members(filter="admins") -> pauses inside getChatMemberCount after getChatAdministrators returned can_pin_messages=true.
	gmDone := make(chan int, 1)
	go func() {
		code, _ := callUserToolJSON(t, svc.Service(), "group.members", map[string]any{
			"sessionID": groupID,
			"filter":    "admins",
		})
		gmDone <- code
	}()
	<-countEntered

	// 3. Deliver newer my_chat_member(member) demotion while group.members is still in flight.
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 701,
		MyChatMember: &botapi.ChatMemberUpdated{
			Chat:          botapi.Chat{ID: -1000000000880, Type: "supergroup", Title: "R2 M3 Group"},
			NewChatMember: botapi.ChatMember{Status: "member", User: botapi.User{ID: botID, IsBot: true}},
		},
	}); err != nil {
		t.Fatalf("demote my_chat_member: %v", err)
	}
	waitForPR4Condition(t, func() bool {
		return len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)) == evBeforeDemote+1
	}, "demotion profile event")

	// 4. Release stale in-flight getChatMemberCount and wait for group.members to finish.
	close(countRelease)
	if code := <-gmDone; code != http.StatusOK {
		t.Fatalf("in-flight group.members = %d, want 200", code)
	}

	// 5. Verify SQLite can_pin_messages stays false, peer.profile(refresh=true) returns false,
	// and host received ONLY the 1 demotion event (zero overwrite!).
	conv, _, _ := st.GetConversation(ctx, groupID)
	if conv.CanPinMessages {
		t.Fatal("R2 M3 violation: stale in-flight group.members overwrote SQLite can_pin_messages back to true")
	}
	code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{"peerID": groupID, "refresh": true})
	prof := decodeToolData[contract.PeerProfile](t, body)
	if code != http.StatusOK || prof.CanPinMessages {
		t.Fatalf("R2 M3 violation: peer.profile(refresh=true) = (%d, canPinMessages=%v), want false", code, prof.CanPinMessages)
	}
	if got := len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)); got != evBeforeDemote+1 {
		t.Fatalf("R2 M3 violation: expected exactly 1 demotion state event, got %d", got-evBeforeDemote)
	}
}

func TestPR4ReviewR2M6DelayedSelfPinEchoNeverUndoesSubsequentUnpin(t *testing.T) {
	ctx := context.Background()
	const (
		botID   int64 = 7123456
		groupID       = "-1000000000890"
	)

	st, svc, getEvents := setupPR4BotHarness(t, botID, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/pinChatMessage"),
			strings.HasSuffix(r.URL.Path, "/unpinChatMessage"):
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: test 403 fallback"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}, true)

	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  groupID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       890,
		Title:      "R2 M6 Group",
		Membership: contract.MembershipJoined,
	})

	evBefore := len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated))

	// 1. Bot pins 88, then immediately unpins 88.
	if code, body := callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{
		"sessionID": groupID,
		"messageID": "88",
	}); code != http.StatusOK {
		t.Fatalf("message.pin(88) = (%d, %s)", code, body)
	}
	if code, body := callUserToolJSON(t, svc.Service(), "message.pin", map[string]any{
		"sessionID": groupID,
		"messageID": "88",
		"unpin":     true,
	}); code != http.StatusOK {
		t.Fatalf("message.pin(88, unpin=true) = (%d, %s)", code, body)
	}
	waitForPR4Condition(t, func() bool {
		return len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)) == evBefore+2
	}, "2 pin+unpin state events")

	// 2. Delayed self-pin service message 89 (from=botID, pinned_message.id=88) arrives via getUpdates polling!
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 800,
		Message: &botapi.Message{
			MessageID: 89,
			Date:      time.Date(2026, 12, 27, 14, 0, 5, 0, time.UTC).Unix(),
			Chat:      botapi.Chat{ID: -1000000000890, Type: "supergroup", Title: "R2 M6 Group"},
			From:      &botapi.User{ID: botID, IsBot: true, FirstName: "OpsBot"},
			PinnedMessage: &botapi.Message{
				MessageID: 88,
				Date:      time.Date(2026, 12, 27, 13, 59, 0, 0, time.UTC).Unix(),
				Chat:      botapi.Chat{ID: -1000000000890, Type: "supergroup", Title: "R2 M6 Group"},
				Text:      "Delayed echo for unpinned 88",
			},
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate delayed self pin echo: %v", err)
	}

	// 3. Assert SQLite pinned_msg_id stays 0, total changed:["pin"] events == 2, and 403 fallback message.pinned returns []!
	conv, _, _ := st.GetConversation(ctx, groupID)
	if conv.PinnedMsgID != 0 {
		t.Fatalf("R2 M6 violation: delayed self-pin echo restored pinned_msg_id = %d, want 0", conv.PinnedMsgID)
	}
	if got := len(collectPR4EventsByType(getEvents, contract.EventSessionStateUpdated)); got != evBefore+2 {
		t.Fatalf("R2 M6 violation: delayed self-pin echo emitted extra state events (%d -> %d)", evBefore+2, got)
	}
	code, body := callUserToolJSON(t, svc.Service(), "message.pinned", map[string]any{"sessionID": groupID})
	pins := decodeToolData[tgchannel.PinnedMessagesResponse](t, body)
	if code != http.StatusOK || pins.TotalCount != 0 || len(pins.Items) != 0 {
		t.Fatalf("R2 M6 violation: 403 fallback message.pinned = (%d, %+v), want empty", code, pins)
	}
}
