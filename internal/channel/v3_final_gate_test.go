package channel_test

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/vibeidle/morning/pkg/channel/model"

	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func assertHydratedUserMessageUpdated(t *testing.T, label string, ev model.Event, wantMsgID, wantAvatar, wantUsername, wantReplyAuthor, wantReplySnippet, wantReplyFileName string) {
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

// TestUserServiceMessageUpdatedHydration verifies Opus M1: all UserService reaction & poll
// message.updated emitters (onMessageReactions, handleMessageReact + echoed onMessageReactions,
// onPollUpdated, handlePollVote) emit fully hydrated messages preserving reply quote/author/fileName,
// sender avatar, and sender username.
func TestUserServiceMessageUpdatedHydration(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)
	const sessID = "-100777000111"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		votePollFn: func(_ context.Context, _ string, _ int64, optionIDs []string) (*mapper.PollPayload, error) {
			return &mapper.PollPayload{
				PollID:      "poll-9001",
				Question:    "Pick a time",
				TotalVoters: 2,
				Options: []contract.MessagePollOption{
					{OptionID: "0", Text: "10:00", VoterCount: 2, Chosen: true},
					{OptionID: "1", Text: "15:00", VoterCount: 0, Chosen: false},
				},
			}, nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	if _, err := st.UpsertUser(ctx, store.UserRecord{
		UserID:       "10001",
		FirstName:    "Bob",
		LastName:     "Lin",
		Username:     "bob_lin",
		AvatarFileID: "media://avatar_bob.jpg",
	}); err != nil {
		t.Fatalf("seed bob: %v", err)
	}
	if _, err := st.UpsertUser(ctx, store.UserRecord{
		UserID:       "10002",
		FirstName:    "Carol",
		LastName:     "Wu",
		Username:     "carol_wu",
		AvatarFileID: "media://avatar_carol.jpg",
	}); err != nil {
		t.Fatalf("seed carol: %v", err)
	}
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  sessID,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       777000111,
		Title:      "Hydration Group",
		Membership: contract.MembershipJoined,
		CanPost:    true,
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	// Target message 100 with file attachment + text.
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    sessID,
		MsgID:        100,
		IsChannelBox: true,
		SenderID:     "10002",
		SenderName:   "Carol Wu",
		TimestampMS:  now.Add(-3 * time.Minute).UnixMilli(),
		MsgType:      model.MessageTypeFile,
		Visible:      true,
		Content:      "Release checklist attached",
		MediaJSON:    `[{"url":"media://checklist.pdf","type":"file","mimeType":"application/pdf","name":"release-checklist.pdf","size":2048}]`,
	}); err != nil {
		t.Fatalf("seed target 100: %v", err)
	}
	// Message 101: regular text message replying to 100.
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    sessID,
		MsgID:        101,
		IsChannelBox: true,
		SenderID:     "10001",
		SenderName:   "Bob Lin",
		TimestampMS:  now.Add(-2 * time.Minute).UnixMilli(),
		MsgType:      model.MessageTypeText,
		Visible:      true,
		Content:      "Reviewing now",
		ReplyToMsgID: 100,
	}); err != nil {
		t.Fatalf("seed msg 101: %v", err)
	}
	// Message 102: poll message replying to 100.
	pollPayload, err := json.Marshal(contract.MessagePayloadEnvelope{
		Telegram: &contract.MessagePayload{
			Poll: &contract.MessagePoll{
				PollID:      "poll-9001",
				Question:    "Pick a time",
				TotalVoters: 1,
				Options: []contract.MessagePollOption{
					{OptionID: "0", Text: "10:00", VoterCount: 1, Chosen: false},
					{OptionID: "1", Text: "15:00", VoterCount: 0, Chosen: false},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal poll payload: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    sessID,
		MsgID:        102,
		IsChannelBox: true,
		SenderID:     "10001",
		SenderName:   "Bob Lin",
		TimestampMS:  now.Add(-1 * time.Minute).UnixMilli(),
		MsgType:      model.MessageTypeText,
		Visible:      true,
		Content:      "Pick a time",
		ReplyToMsgID: 100,
		PayloadJSON:  string(pollPayload),
	}); err != nil {
		t.Fatalf("seed poll msg 102: %v", err)
	}

	waitMsgUpdated := func(want int) []model.Event {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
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

	backend.mu.RLock()
	cb := backend.cb
	backend.mu.RUnlock()

	// 1. onMessageReactions (live update from another peer).
	if err := cb.OnReactionsUpdated(ctx, sessID, 101, []contract.MessageReaction{
		{Emoji: "🎉", Count: 1, Chosen: false},
	}, false); err != nil {
		t.Fatalf("OnReactionsUpdated: %v", err)
	}
	evts := waitMsgUpdated(1)
	assertHydratedUserMessageUpdated(t, "user.onMessageReactions", evts[0], "101", "media://avatar_bob.jpg", "bob_lin", "Carol Wu", "Release checklist attached", "release-checklist.pdf")

	// 2. handleMessageReact (optimistic) + echoed onMessageReactions.
	code, body := callUserToolJSON(t, svc.Service(), "message.react", map[string]any{
		"sessionID": sessID,
		"messageID": "101",
		"emoji":     "👍",
	})
	if code != http.StatusOK {
		t.Fatalf("message.react = (%d, %s)", code, body)
	}
	evts = waitMsgUpdated(2)
	assertHydratedUserMessageUpdated(t, "user.handleMessageReact", evts[1], "101", "media://avatar_bob.jpg", "bob_lin", "Carol Wu", "Release checklist attached", "release-checklist.pdf")

	if err := cb.OnReactionsUpdated(ctx, sessID, 101, []contract.MessageReaction{
		{Emoji: "🎉", Count: 1, Chosen: false},
		{Emoji: "👍", Count: 1, Chosen: true},
	}, false); err != nil {
		t.Fatalf("OnReactionsUpdated echo: %v", err)
	}
	evts = waitMsgUpdated(3)
	assertHydratedUserMessageUpdated(t, "user.onMessageReactions(echo)", evts[2], "101", "media://avatar_bob.jpg", "bob_lin", "Carol Wu", "Release checklist attached", "release-checklist.pdf")

	// 3. onPollUpdated.
	if err := cb.OnPollUpdated(ctx, mtproto.PollUpdate{
		PollID:         "poll-9001",
		TotalVoters:    3,
		HasTotalVoters: true,
		OptionResults: []mtproto.PollOptionResult{
			{OptionID: "0", VoterCount: 2},
			{OptionID: "1", VoterCount: 1},
		},
	}); err != nil {
		t.Fatalf("OnPollUpdated: %v", err)
	}
	evts = waitMsgUpdated(4)
	assertHydratedUserMessageUpdated(t, "user.onPollUpdated", evts[3], "102", "media://avatar_bob.jpg", "bob_lin", "Carol Wu", "Release checklist attached", "release-checklist.pdf")

	// 4. handlePollVote.
	code, body = callUserToolJSON(t, svc.Service(), "poll.vote", map[string]any{
		"sessionID": sessID,
		"messageID": "102",
		"optionIds": []string{"0"},
	})
	if code != http.StatusOK {
		t.Fatalf("poll.vote = (%d, %s)", code, body)
	}
	evts = waitMsgUpdated(5)
	assertHydratedUserMessageUpdated(t, "user.handlePollVote", evts[4], "102", "media://avatar_bob.jpg", "bob_lin", "Carol Wu", "Release checklist attached", "release-checklist.pdf")
}

// TestVideoThumbBackfillEmitsPerMessageHydratedEvents verifies Opus M1:
// 3+ videos backfilling thumbnails emit 3+ hydrated message.updated events covering every
// backfilled video ID (not coalesced down to 1).
func TestVideoThumbBackfillEmitsPerMessageHydratedEvents(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 14, 30, 0, 0, time.UTC)
	const sessID = "-1008811229"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchMessagesByIDsFn: func(_ context.Context, _ tgid.Peer, _ []int64) (mtproto.FetchMessagesResult, error) {
			return mtproto.FetchMessagesResult{
				Messages: map[int64]*mapper.MappedMessage{
					201: {Message: store.MessageRecord{SessionID: sessID, MsgID: 201, MediaJSON: `[{"url":"media://vid201.mp4","type":"video","mimeType":"video/mp4","size":100,"thumbnail":"media://cov201.jpg"}]`}},
					202: {Message: store.MessageRecord{SessionID: sessID, MsgID: 202, MediaJSON: `[{"url":"media://vid202.mp4","type":"video","mimeType":"video/mp4","size":100,"thumbnail":"media://cov202.jpg"}]`}},
					203: {Message: store.MessageRecord{SessionID: sessID, MsgID: 203, MediaJSON: `[{"url":"media://vid203.mp4","type":"video","mimeType":"video/mp4","size":100,"thumbnail":"media://cov203.jpg"}]`}},
				},
			}, nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	if _, err := st.UpsertUser(ctx, store.UserRecord{
		UserID:       "9001",
		FirstName:    "Bob",
		Username:     "bob_vid",
		AvatarFileID: "media://avatar_bob_vid.jpg",
	}); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID: sessID, ChatType: contract.ChatTypeSupergroup, TGID: 8811229, Title: "Videos",
		LastMsgID: 203, CanPost: true,
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	markThreadCovered(t, st, sessID, 0, 201, 203, true)
	for _, tc := range []struct {
		id  int64
		url string
	}{
		{201, "media://vid201.mp4"},
		{202, "media://vid202.mp4"},
		{203, "media://vid203.mp4"},
	} {
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: sessID, MsgID: tc.id, IsChannelBox: true, SenderID: "9001", SenderName: "Bob",
			TimestampMS: now.UnixMilli() + tc.id*1000, MsgType: model.MessageTypeVideo, Visible: true,
			MediaJSON: `[{"url":"` + tc.url + `","type":"video","mimeType":"video/mp4","size":100}]`,
		}); err != nil {
			t.Fatalf("seed video %d: %v", tc.id, err)
		}
	}

	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sessID,
		"before":    "END",
		"limit":     20,
	})
	if code != http.StatusOK {
		t.Fatalf("message.list = (%d, %s)", code, body)
	}

	wantThumbs := map[string]string{
		"201": "media://cov201.jpg",
		"202": "media://cov202.jpg",
		"203": "media://cov203.jpg",
	}
	seen := make(map[string]model.Message)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, ev := range getEvents() {
			if ev.Type != "message.updated" {
				continue
			}
			var m model.Message
			if json.Unmarshal(ev.Data, &m) == nil {
				seen[m.ID] = m
			}
		}
		if len(seen) >= 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(seen) != 3 {
		t.Fatalf("backfilled message.updated unique IDs = %d, want 3 (seen=%v)", len(seen), seen)
	}
	for id, wantThumb := range wantThumbs {
		m, ok := seen[id]
		if !ok {
			t.Fatalf("missing message.updated for video %s", id)
		}
		if len(m.Media) != 1 || m.Media[0].Thumbnail != wantThumb {
			t.Fatalf("video %s event media = %+v, want thumbnail %q", id, m.Media, wantThumb)
		}
		var env contract.MessagePayloadEnvelope
		if err := json.Unmarshal(m.Payload, &env); err != nil || env.Telegram == nil {
			t.Fatalf("video %s missing payload.telegram: err=%v", id, err)
		}
		if env.Telegram.SenderAvatarURL != "media://avatar_bob_vid.jpg" || env.Telegram.SenderUsername != "bob_vid" {
			t.Fatalf("video %s unhydrated sender metadata: avatar=%q username=%q", id, env.Telegram.SenderAvatarURL, env.Telegram.SenderUsername)
		}
	}
}

// TestUserServiceGroupGetLazyFetchGroupMembers verifies Sol Issue 1:
//  1. Cold-start group with empty group_members lazily calls FetchGroupMembers once on group.get,
//     returns non-nil complete Members, persists them in SQLite, keeps directory_seq strictly
//     contiguous, and serves subsequent group.get calls with 0 additional FetchGroupMembers calls.
//  2. Large/partial broadcast channel (Complete=false, 120 members) never shrinks MemberCount,
//     persists MembersPartial=true, keeps directory_seq contiguous, and does not refetch on repeat calls.
func TestUserServiceGroupGetLazyFetchGroupMembers(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)

	const (
		groupID     = "-1001234567890"
		broadcastID = "-1001987654321"
	)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		members: map[string]mtproto.GroupMembersResult{
			groupID: {
				Members: []store.GroupMemberRecord{
					{SessionID: groupID, UserID: "42", Role: "owner"},
					{SessionID: groupID, UserID: "10001", Role: "admin"},
					{SessionID: groupID, UserID: "10002", Role: "member"},
				},
				Users: []store.UserRecord{
					{UserID: "42", FirstName: "Alice", Username: "alice"},
					{UserID: "10001", FirstName: "Bob", LastName: "Lin", Username: "bob_lin", IsContact: true},
					{UserID: "10002", FirstName: "Carol", LastName: "Wu", Username: "carol_wu", IsContact: true},
				},
				TotalCount: 3,
				Complete:   true,
			},
			broadcastID: {
				// Simulate Telegram returning admins-only slice (TotalCount=5 < 120, Complete=false).
				TotalCount: 5,
				Complete:   false,
			},
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	// Seed cold-start group & broadcast channel with ZERO group_members rows.
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:      groupID,
		ChatType:       contract.ChatTypeSupergroup,
		TGID:           1234567890,
		Title:          "Engineering Forum",
		MemberCount:    3,
		MembersPartial: false,
		Membership:     contract.MembershipJoined,
		IsForum:        true,
	}); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:      broadcastID,
		ChatType:       contract.ChatTypeChannel,
		TGID:           1987654321,
		Title:          "Release Announcements",
		MemberCount:    120,
		MembersPartial: false, // simulate SyncDialogs before FetchGroupMembers ever ran
		Membership:     contract.MembershipJoined,
	}); err != nil {
		t.Fatalf("seed broadcast: %v", err)
	}

	baseSeq, err := st.DirectorySeq(ctx)
	if err != nil {
		t.Fatalf("DirectorySeq(base): %v", err)
	}

	// --- Subtest 1: Cold-start complete group ---
	code, body := callUserToolJSON(t, svc.Service(), model.ToolGroupGet, map[string]any{
		"groupID": groupID,
	})
	if code != http.StatusOK {
		t.Fatalf("first group.get(%s) = (%d, %s)", groupID, code, body)
	}
	var env1 struct {
		Data model.Group `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env1); err != nil {
		t.Fatalf("unmarshal group.get(1): %v", err)
	}
	if len(env1.Data.Members) != 3 {
		t.Fatalf("first group.get(%s) Members len = %d, want 3 (Members=%+v)", groupID, len(env1.Data.Members), env1.Data.Members)
	}
	if got := backend.fetchGroupMembersCalls.Load(); got != 1 {
		t.Fatalf("FetchGroupMembers calls after 1st group.get = %d, want 1", got)
	}

	// Verify persisted in SQLite.
	persistedMembers, err := st.ListGroupMembers(ctx, groupID)
	if err != nil {
		t.Fatalf("ListGroupMembers: %v", err)
	}
	if len(persistedMembers) != 3 {
		t.Fatalf("persisted group_members len = %d, want 3", len(persistedMembers))
	}

	// Second group.get MUST return complete 3 Members with 0 additional FetchGroupMembers calls.
	code, body = callUserToolJSON(t, svc.Service(), model.ToolGroupGet, map[string]any{
		"groupID": groupID,
	})
	if code != http.StatusOK {
		t.Fatalf("second group.get(%s) = (%d, %s)", groupID, code, body)
	}
	var env2 struct {
		Data model.Group `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env2); err != nil {
		t.Fatalf("unmarshal group.get(2): %v", err)
	}
	if len(env2.Data.Members) != 3 {
		t.Fatalf("second group.get(%s) Members len = %d, want 3", groupID, len(env2.Data.Members))
	}
	if got := backend.fetchGroupMembersCalls.Load(); got != 1 {
		t.Fatalf("FetchGroupMembers calls after 2nd group.get = %d, want 1 (must not refetch)", got)
	}

	// --- Subtest 2: Large/partial broadcast channel ---
	code, body = callUserToolJSON(t, svc.Service(), model.ToolGroupGet, map[string]any{
		"groupID": broadcastID,
	})
	if code != http.StatusOK {
		t.Fatalf("first group.get(%s) = (%d, %s)", broadcastID, code, body)
	}
	var envB1 struct {
		Data model.Group `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &envB1); err != nil {
		t.Fatalf("unmarshal broadcast group.get(1): %v", err)
	}
	if envB1.Data.Members != nil {
		t.Fatalf("partial broadcast Members = %+v, want nil", envB1.Data.Members)
	}
	convB, ok, err := st.GetConversation(ctx, broadcastID)
	if err != nil || !ok {
		t.Fatalf("GetConversation(%s): ok=%v err=%v", broadcastID, ok, err)
	}
	if convB.MemberCount != 120 {
		t.Fatalf("broadcast MemberCount = %d, want 120 (must not shrink to 5)", convB.MemberCount)
	}
	if !convB.MembersPartial {
		t.Fatalf("broadcast MembersPartial = false, want true")
	}
	callsAfterBroadcast1 := backend.fetchGroupMembersCalls.Load()
	if callsAfterBroadcast1 != 2 {
		t.Fatalf("FetchGroupMembers calls after 1st broadcast group.get = %d, want 2", callsAfterBroadcast1)
	}

	// Repeated call on partial broadcast MUST NOT refetch.
	code, body = callUserToolJSON(t, svc.Service(), model.ToolGroupGet, map[string]any{
		"groupID": broadcastID,
	})
	if code != http.StatusOK {
		t.Fatalf("second group.get(%s) = (%d, %s)", broadcastID, code, body)
	}
	if got := backend.fetchGroupMembersCalls.Load(); got != callsAfterBroadcast1 {
		t.Fatalf("FetchGroupMembers calls after 2nd broadcast group.get = %d, want %d (must not loop refetch)", got, callsAfterBroadcast1)
	}

	// Verify directory_seq deltas emitted from baseSeq+1..finalSeq are strictly contiguous with ZERO gaps.
	finalSeq, err := st.DirectorySeq(ctx)
	if err != nil {
		t.Fatalf("DirectorySeq(final): %v", err)
	}
	if finalSeq <= baseSeq {
		t.Fatalf("expected directory_seq to advance past %d, got %d", baseSeq, finalSeq)
	}
	wantDeltas := int(finalSeq - baseSeq)
	var deltas []model.SyncDelta
	var lastCount atomic.Int32
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		deltas = collectPR2bSyncDeltas(getEvents)
		lastCount.Store(int32(len(deltas)))
		if len(deltas) >= wantDeltas {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(deltas) < wantDeltas {
		t.Fatalf("collected %d sync.delta events, want at least %d (baseSeq=%d finalSeq=%d)", len(deltas), wantDeltas, baseSeq, finalSeq)
	}
	seenSeqs := make(map[int64]bool, len(deltas))
	for _, d := range deltas {
		seenSeqs[d.Seq] = true
	}
	for s := baseSeq + 1; s <= finalSeq; s++ {
		if !seenSeqs[s] {
			t.Fatalf("directory_seq gap detected: missing sync.delta for seq=%d (baseSeq=%d finalSeq=%d)", s, baseSeq, finalSeq)
		}
	}
}

// TestUserServiceGroupGetLazyFetchInteractiveTimeoutAndNegativeCache verifies Opus R2 N1 & N2:
//  1. handleGroupGet passes an interactive context (mtproto.IsInteractive == true) with a deadline <= 10s,
//     and returns the local Group cleanly when FetchGroupMembers times out or errors.
//  2. Deterministic 4xx (e.g. CHAT_ADMIN_REQUIRED) is negative-cached: 5 repeated group.get calls
//     invoke FetchGroupMembers only once.
//  3. Transient errors (context.DeadlineExceeded, 500 INTERNAL, 420 FLOOD_WAIT) are NOT negative-cached:
//     subsequent group.get calls retry and succeed when the backend recovers.
func TestUserServiceGroupGetLazyFetchInteractiveTimeoutAndNegativeCache(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 2, 0, 0, 0, time.UTC)

	const (
		timeoutGroupID   = "-1002111111111"
		forbiddenGroupID = "-1002222222222"
		transientGroupID = "-1002333333333"
	)

	var (
		mu                  sync.Mutex
		observedInteractive bool
		observedHasDeadline bool
		observedRemaining   time.Duration
		forbiddenCalls      int
		transientCalls      int
	)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchGroupMembersFn: func(fCtx context.Context, peer tgid.Peer) (mtproto.GroupMembersResult, error) {
			sid := peer.SessionID()
			switch sid {
			case timeoutGroupID:
				dl, hasDL := fCtx.Deadline()
				mu.Lock()
				observedInteractive = mtproto.IsInteractive(fCtx)
				observedHasDeadline = hasDL
				if hasDL {
					observedRemaining = time.Until(dl)
				}
				mu.Unlock()
				return mtproto.GroupMembersResult{}, context.DeadlineExceeded
			case forbiddenGroupID:
				mu.Lock()
				forbiddenCalls++
				mu.Unlock()
				return mtproto.GroupMembersResult{}, tgerr.New(400, "CHAT_ADMIN_REQUIRED")
			case transientGroupID:
				mu.Lock()
				transientCalls++
				attempt := transientCalls
				mu.Unlock()
				switch attempt {
				case 1:
					return mtproto.GroupMembersResult{}, context.DeadlineExceeded
				case 2:
					return mtproto.GroupMembersResult{}, tgerr.New(500, "INTERNAL")
				case 3:
					return mtproto.GroupMembersResult{}, tgerr.New(420, "FLOOD_WAIT_10")
				default:
					return mtproto.GroupMembersResult{
						Members: []store.GroupMemberRecord{
							{SessionID: transientGroupID, UserID: "42", Role: "owner"},
							{SessionID: transientGroupID, UserID: "10001", Role: "member"},
						},
						Users: []store.UserRecord{
							{UserID: "42", FirstName: "Alice", Username: "alice"},
							{UserID: "10001", FirstName: "Bob", Username: "bob"},
						},
						TotalCount: 2,
						Complete:   true,
					}, nil
				}
			default:
				return mtproto.GroupMembersResult{}, nil
			}
		},
	}

	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })

	for _, conv := range []store.ConversationRecord{
		{
			SessionID:   timeoutGroupID,
			ChatType:    contract.ChatTypeSupergroup,
			TGID:        2111111111,
			Title:       "Timeout Group",
			MemberCount: 15,
			Membership:  contract.MembershipJoined,
		},
		{
			SessionID:   forbiddenGroupID,
			ChatType:    contract.ChatTypeChannel,
			TGID:        2222222222,
			Title:       "Forbidden Channel",
			MemberCount: 80,
			Membership:  contract.MembershipJoined,
		},
		{
			SessionID:   transientGroupID,
			ChatType:    contract.ChatTypeSupergroup,
			TGID:        2333333333,
			Title:       "Transient Recovery Group",
			MemberCount: 2,
			Membership:  contract.MembershipJoined,
		},
	} {
		if _, err := st.UpsertConversation(ctx, conv); err != nil {
			t.Fatalf("seed %s: %v", conv.SessionID, err)
		}
	}

	// 1. Interactive ctx + <= 10s deadline + clean local grp fallback on timeout.
	code, body := callUserToolJSON(t, svc.Service(), model.ToolGroupGet, map[string]any{
		"groupID": timeoutGroupID,
	})
	if code != http.StatusOK {
		t.Fatalf("timeout group.get = (%d, %s), want 200 with local grp", code, body)
	}
	var envTimeout struct {
		Data model.Group `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &envTimeout); err != nil {
		t.Fatalf("unmarshal timeout group.get: %v", err)
	}
	if envTimeout.Data.ID != timeoutGroupID || envTimeout.Data.Name != "Timeout Group" || envTimeout.Data.Members != nil {
		t.Fatalf("timeout group.get data = %+v, want local group with nil Members", envTimeout.Data)
	}
	mu.Lock()
	gotInteractive := observedInteractive
	gotHasDL := observedHasDeadline
	gotRem := observedRemaining
	mu.Unlock()
	if !gotInteractive {
		t.Fatal("handleGroupGet MUST mark FetchGroupMembers ctx with mtproto.WithInteractive")
	}
	if !gotHasDL || gotRem <= 0 || gotRem > 10*time.Second {
		t.Fatalf("handleGroupGet FetchGroupMembers deadline remaining = %v (hasDeadline=%v), want (0, 10s]", gotRem, gotHasDL)
	}

	// 2. Deterministic 4xx (CHAT_ADMIN_REQUIRED) is negative-cached across 5 calls.
	for i := 0; i < 5; i++ {
		code, body = callUserToolJSON(t, svc.Service(), model.ToolGroupGet, map[string]any{
			"groupID": forbiddenGroupID,
		})
		if code != http.StatusOK {
			t.Fatalf("forbidden group.get #%d = (%d, %s)", i+1, code, body)
		}
	}
	mu.Lock()
	gotForbiddenCalls := forbiddenCalls
	mu.Unlock()
	if gotForbiddenCalls != 1 {
		t.Fatalf("deterministic 4xx FetchGroupMembers calls = %d, want 1 (must be negative-cached)", gotForbiddenCalls)
	}

	// 3. Transient errors (timeout, 500, 420 FLOOD_WAIT) are NOT negative-cached and retry to success.
	for attempt := 1; attempt <= 3; attempt++ {
		code, body = callUserToolJSON(t, svc.Service(), model.ToolGroupGet, map[string]any{
			"groupID": transientGroupID,
		})
		if code != http.StatusOK {
			t.Fatalf("transient group.get attempt %d = (%d, %s)", attempt, code, body)
		}
		var envTmp struct {
			Data model.Group `json:"data"`
		}
		if err := json.Unmarshal([]byte(body), &envTmp); err != nil {
			t.Fatalf("unmarshal transient attempt %d: %v", attempt, err)
		}
		if envTmp.Data.Members != nil {
			t.Fatalf("transient attempt %d unexpectedly had Members=%+v", attempt, envTmp.Data.Members)
		}
	}
	// 4th attempt succeeds and hydrates members.
	code, body = callUserToolJSON(t, svc.Service(), model.ToolGroupGet, map[string]any{
		"groupID": transientGroupID,
	})
	if code != http.StatusOK {
		t.Fatalf("transient recovery group.get = (%d, %s)", code, body)
	}
	var envRecovered struct {
		Data model.Group `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &envRecovered); err != nil {
		t.Fatalf("unmarshal recovered group.get: %v", err)
	}
	if len(envRecovered.Data.Members) != 2 {
		t.Fatalf("recovered group.get Members len = %d, want 2", len(envRecovered.Data.Members))
	}
	mu.Lock()
	gotTransientCalls := transientCalls
	mu.Unlock()
	if gotTransientCalls != 4 {
		t.Fatalf("transient FetchGroupMembers calls = %d, want 4", gotTransientCalls)
	}
}

// TestUserServiceOnTooLongHoleInsertFailureRequestsRestart verifies Opus R1 S3:
//   - When onTooLong fails to insert tail holes while ctx is live, it invokes onRestartRequested
//     and returns early without starting post-OnTooLong SyncDirectory.
//   - When ctx is already cancelled, onRestartRequested is NOT invoked.
func TestUserServiceOnTooLongHoleInsertFailureRequestsRestart(t *testing.T) {
	now := time.Date(2026, 12, 29, 2, 10, 0, 0, time.UTC)

	t.Run("live_ctx_triggers_restart", func(t *testing.T) {
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		}
		var (
			restartCalls atomic.Int32
			restartErrMu sync.Mutex
			restartErr   error
		)
		st, _ := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
			opts.OnRestartRequested = func(err error) {
				restartCalls.Add(1)
				restartErrMu.Lock()
				restartErr = err
				restartErrMu.Unlock()
			}
		})

		// Close store so u.store.WithTx inside onTooLong fails while ctx is still live.
		if err := st.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}

		backend.mu.RLock()
		cb := backend.cb
		backend.mu.RUnlock()

		beforeDialogs := backend.syncDialogsCalls.Load()
		cb.OnTooLong(context.Background())

		if got := restartCalls.Load(); got != 1 {
			t.Fatalf("onRestartRequested calls = %d, want 1", got)
		}
		restartErrMu.Lock()
		gotErr := restartErr
		restartErrMu.Unlock()
		if gotErr == nil {
			t.Fatal("onRestartRequested received nil error, want non-nil hole insertion error")
		}
		if afterDialogs := backend.syncDialogsCalls.Load(); afterDialogs != beforeDialogs {
			t.Fatalf("SyncDialogs called %d times after failed OnTooLong, want 0", afterDialogs-beforeDialogs)
		}
	})

	t.Run("cancelled_ctx_does_not_trigger_restart", func(t *testing.T) {
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		}
		var restartCalls atomic.Int32
		st, _ := newTestUserHarness(t, backend, func() time.Time { return now }, func(opts *tgchannel.UserServiceOptions) {
			opts.OnRestartRequested = func(_ error) {
				restartCalls.Add(1)
			}
		})
		if err := st.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}

		backend.mu.RLock()
		cb := backend.cb
		backend.mu.RUnlock()

		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		cb.OnTooLong(cancelledCtx)

		if got := restartCalls.Load(); got != 0 {
			t.Fatalf("onRestartRequested calls on cancelled ctx = %d, want 0", got)
		}
	})
}
