package channel_test

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func decodeSessionTelegramPayload(t *testing.T, sess model.Session) contract.SessionPayload {
	t.Helper()
	var env contract.SessionPayloadEnvelope
	if err := json.Unmarshal(sess.Payload, &env); err != nil || env.Telegram == nil {
		t.Fatalf("unmarshal session payload for %q: %v (raw=%s)", sess.ID, err, string(sess.Payload))
	}
	return *env.Telegram
}

func TestWave2ReviewM1M2M3UserService(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })

	// Seed Bob (private DM, blocked), SupportBot (bot DM, blocked), Deleted user, and OpenSupergroup (canPin=true, canDelete=false).
	if _, err := st.UpsertUser(ctx, store.UserRecord{
		UserID:    "10001",
		FirstName: "Bob",
		Username:  "bob_lin",
		IsBlocked: true,
	}); err != nil {
		t.Fatalf("seed bob: %v", err)
	}
	if _, err := st.UpsertUser(ctx, store.UserRecord{
		UserID:    "20002",
		IsBot:     true,
		FirstName: "SupportBot",
		Username:  "support_bot",
		IsBlocked: true,
	}); err != nil {
		t.Fatalf("seed bot: %v", err)
	}
	if _, err := st.UpsertUser(ctx, store.UserRecord{
		UserID:    "30003",
		FirstName: "Deleted",
		IsDeleted: true,
	}); err != nil {
		t.Fatalf("seed deleted user: %v", err)
	}
	for _, conv := range []store.ConversationRecord{
		{
			SessionID:      "10001",
			ChatType:       contract.ChatTypePrivate,
			TGID:           10001,
			PeerUserID:     "10001",
			Title:          "Bob",
			Username:       "bob_lin",
			Membership:     contract.MembershipJoined,
			CanPost:        true,
			CanPinMessages: true,
		},
		{
			SessionID:      "20002",
			ChatType:       contract.ChatTypeBot,
			TGID:           20002,
			PeerUserID:     "20002",
			Title:          "SupportBot",
			Username:       "support_bot",
			Membership:     contract.MembershipJoined,
			CanPost:        true,
			CanPinMessages: true,
		},
		{
			SessionID:      "30003",
			ChatType:       contract.ChatTypePrivate,
			TGID:           30003,
			PeerUserID:     "30003",
			Title:          "Deleted",
			Membership:     contract.MembershipJoined,
			CanPost:        true,
			CanPinMessages: true,
		},
		{
			SessionID:         "-1001234567890",
			ChatType:          contract.ChatTypeSupergroup,
			TGID:              1234567890,
			Title:             "Public Community",
			Username:          "public_comm",
			Membership:        contract.MembershipJoined,
			CanPost:           true,
			CanPinMessages:    true,
			CanDeleteMessages: false,
		},
	} {
		if _, err := st.UpsertConversation(ctx, conv); err != nil {
			t.Fatalf("seed conv %s: %v", conv.SessionID, err)
		}
	}

	// --- M2: session.get & session.list expose isBlocked & isDeleted directly without opening peer.profile ---
	code, body := callUserToolJSON(t, svc.Service(), "session.get", map[string]any{"sessionID": "10001"})
	if code != http.StatusOK {
		t.Fatalf("session.get(10001) = (%d, %s)", code, body)
	}
	bobSess := decodeToolData[model.Session](t, body)
	bobTg := decodeSessionTelegramPayload(t, bobSess)
	if !bobTg.IsBlocked || bobTg.IsDeleted {
		t.Fatalf("Bob initial SessionPayload: isBlocked=%v isDeleted=%v, want (true, false)", bobTg.IsBlocked, bobTg.IsDeleted)
	}

	code, body = callUserToolJSON(t, svc.Service(), "session.list", map[string]any{"limit": 20})
	if code != http.StatusOK {
		t.Fatalf("session.list = (%d, %s)", code, body)
	}
	listPage := decodeToolData[model.SessionPage](t, body)
	byID := make(map[string]contract.SessionPayload, len(listPage.Items))
	for _, s := range listPage.Items {
		byID[s.ID] = decodeSessionTelegramPayload(t, s)
	}
	if !byID["10001"].IsBlocked || !byID["20002"].IsBlocked || !byID["30003"].IsDeleted {
		t.Fatalf("session.list M2 flags mismatch: 10001=%+v 20002=%+v 30003=%+v", byID["10001"], byID["20002"], byID["30003"])
	}
	if !byID["-1001234567890"].CanPinMessages || byID["-1001234567890"].CanDeleteMessages {
		t.Fatalf("session.list M1 flags mismatch: %+v", byID["-1001234567890"])
	}

	// Unblock Bob via OnPeerBlocked -> session.get immediately returns isBlocked=false!
	if err := backend.cb.OnPeerBlocked(ctx, "10001", false); err != nil {
		t.Fatalf("OnPeerBlocked(false): %v", err)
	}
	code, body = callUserToolJSON(t, svc.Service(), "session.get", map[string]any{"sessionID": "10001"})
	if code != http.StatusOK {
		t.Fatalf("session.get(10001) after unblock = (%d, %s)", code, body)
	}
	bobSess = decodeToolData[model.Session](t, body)
	if decodeSessionTelegramPayload(t, bobSess).IsBlocked {
		t.Fatal("Bob session.get still has isBlocked=true after OnPeerBlocked(false)")
	}

	// --- M1: OnChannelMembership updates CanDeleteMessages independently without bumping directory_seq ---
	seqBefore, _ := st.DirectorySeq(ctx)
	if err := backend.cb.OnChannelMembership(ctx, "-1001234567890", false, &store.ConversationRecord{
		SessionID:         "-1001234567890",
		ChatType:          contract.ChatTypeSupergroup,
		TGID:              1234567890,
		Title:             "Public Community",
		CanPost:           true,
		CanPinMessages:    true,
		CanDeleteMessages: true,
	}); err != nil {
		t.Fatalf("OnChannelMembership promote delete: %v", err)
	}
	code, body = callUserToolJSON(t, svc.Service(), "session.get", map[string]any{"sessionID": "-1001234567890"})
	if code != http.StatusOK {
		t.Fatalf("session.get(sg) = (%d, %s)", code, body)
	}
	sgSess := decodeToolData[model.Session](t, body)
	sgTg := decodeSessionTelegramPayload(t, sgSess)
	if !sgTg.CanDeleteMessages || !sgTg.CanPinMessages {
		t.Fatalf("sg after promotion: canPin=%v canDelete=%v, want (true, true)", sgTg.CanPinMessages, sgTg.CanDeleteMessages)
	}

	// --- M3: OnReadOutbox advances read_outbox_max_id monotonically, emits read_outbox event, zero directory_seq bump ---
	if err := backend.cb.OnReadOutbox(ctx, "10001", 301); err != nil {
		t.Fatalf("OnReadOutbox(301): %v", err)
	}
	// Duplicate / lower watermark must NOT emit a second event.
	if err := backend.cb.OnReadOutbox(ctx, "10001", 300); err != nil {
		t.Fatalf("OnReadOutbox(300): %v", err)
	}
	code, body = callUserToolJSON(t, svc.Service(), "session.get", map[string]any{"sessionID": "10001"})
	if code != http.StatusOK {
		t.Fatalf("session.get(10001) after read_outbox = (%d, %s)", code, body)
	}
	bobSess = decodeToolData[model.Session](t, body)
	if got := decodeSessionTelegramPayload(t, bobSess).ReadOutboxMaxID; got != 301 {
		t.Fatalf("ReadOutboxMaxID = %d, want 301", got)
	}
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore {
		t.Fatalf("directory_seq changed on M1/M3 rights/outbox updates: before=%d after=%d", seqBefore, seqAfter)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, "10001", "", "read_outbox") == 1
	}, "single read_outbox event from OnReadOutbox")
}

func TestWave2ReviewM1BotServiceCanDeleteMessagesSync(t *testing.T) {
	ctx := context.Background()
	const botID = int64(7123456)
	const groupID = int64(-10088001)

	st, svc, _ := setupPR4BotHarness(t, botID, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChatAdministrators"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"status":"administrator","user":{"id":7123456,"is_bot":true,"first_name":"OpsBot"},"can_pin_messages":true,"can_delete_messages":false}]}`))
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			_, _ = w.Write([]byte(`{"ok":true,"result":42}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}, true)

	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:         "-10088001",
		ChatType:          contract.ChatTypeSupergroup,
		TGID:              88001,
		Title:             "Bot Ops Group",
		Membership:        contract.MembershipJoined,
		CanPost:           true,
		CanPinMessages:    false,
		CanDeleteMessages: true, // stale true to prove GetChatAdministrators clears it to false
	}); err != nil {
		t.Fatalf("seed bot group: %v", err)
	}

	seqBefore, _ := st.DirectorySeq(ctx)
	code, body := callUserToolJSON(t, svc.Service(), "group.members", map[string]any{"sessionID": "-10088001"})
	if code != http.StatusOK {
		t.Fatalf("group.members = (%d, %s)", code, body)
	}
	code, body = callUserToolJSON(t, svc.Service(), "session.get", map[string]any{"sessionID": "-10088001"})
	if code != http.StatusOK {
		t.Fatalf("session.get = (%d, %s)", code, body)
	}
	sess := decodeToolData[model.Session](t, body)
	tgPayload := decodeSessionTelegramPayload(t, sess)
	if !tgPayload.CanPinMessages || tgPayload.CanDeleteMessages {
		t.Fatalf("bot after getChatAdministrators: canPin=%v canDelete=%v, want (true, false)", tgPayload.CanPinMessages, tgPayload.CanDeleteMessages)
	}

	// Promote bot via my_chat_member with can_delete_messages=true, can_pin_messages=false -> syncs cleanly!
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 9001,
		MyChatMember: &botapi.ChatMemberUpdated{
			Chat: botapi.Chat{ID: groupID, Type: "supergroup", Title: "Bot Ops Group"},
			From: botapi.User{ID: 10001, FirstName: "Owner"},
			Date: 1735300000,
			NewChatMember: botapi.ChatMember{
				Status:            "administrator",
				CanPinMessages:    false,
				CanDeleteMessages: true,
				User:              botapi.User{ID: botID, IsBot: true, FirstName: "OpsBot"},
			},
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate(my_chat_member): %v", err)
	}
	code, body = callUserToolJSON(t, svc.Service(), "session.get", map[string]any{"sessionID": "-10088001"})
	if code != http.StatusOK {
		t.Fatalf("session.get after my_chat_member = (%d, %s)", code, body)
	}
	sess = decodeToolData[model.Session](t, body)
	tgPayload = decodeSessionTelegramPayload(t, sess)
	if tgPayload.CanPinMessages || !tgPayload.CanDeleteMessages {
		t.Fatalf("bot after my_chat_member: canPin=%v canDelete=%v, want (false, true)", tgPayload.CanPinMessages, tgPayload.CanDeleteMessages)
	}
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore {
		t.Fatalf("bot rights sync bumped directory_seq: before=%d after=%d", seqBefore, seqAfter)
	}
}

func TestWave2ReviewM1aPeerProfileRightsSync(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC)
	const sessionID = "-1007711223344"

	currentCanDelete := true
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchPeerProfileFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerProfileResult, error) {
			return mtproto.PeerProfileResult{
				Conversation: &store.ConversationRecord{
					SessionID:         sessionID,
					ChatType:          contract.ChatTypeSupergroup,
					TGID:              7711223344,
					Title:             "Moderated Supergroup",
					MemberCount:       42,
					CanPost:           true,
					CanPinMessages:    true,
					CanDeleteMessages: currentCanDelete,
				},
				CanPost:           true,
				CanPinMessages:    true,
				CanDeleteMessages: currentCanDelete,
			}, nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:         sessionID,
		ChatType:          contract.ChatTypeSupergroup,
		TGID:              7711223344,
		Title:             "Moderated Supergroup",
		Membership:        contract.MembershipJoined,
		MemberCount:       42,
		CanPost:           true,
		CanPinMessages:    true,
		CanDeleteMessages: true,
	}); err != nil {
		t.Fatalf("seed joined supergroup: %v", err)
	}

	seqBefore, _ := st.DirectorySeq(ctx)

	// 1. Revoke delete right (true -> false) with unchanged member count -> emits 1 profile event.
	currentCanDelete = false
	code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{
		"peerID":  sessionID,
		"refresh": true,
	})
	if code != http.StatusOK {
		t.Fatalf("peer.profile revoke = (%d, %s)", code, body)
	}
	code, body = callUserToolJSON(t, svc.Service(), "session.get", map[string]any{"sessionID": sessionID})
	if code != http.StatusOK {
		t.Fatalf("session.get after revoke = (%d, %s)", code, body)
	}
	if decodeSessionTelegramPayload(t, decodeToolData[model.Session](t, body)).CanDeleteMessages {
		t.Fatal("expected CanDeleteMessages=false after revoke via peer.profile")
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, sessionID, "", "profile") == 1
	}, "1 profile event on delete-right revoke")

	// 2. Same-value refresh (false -> false) -> emits 0 new profile events.
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{
		"peerID":  sessionID,
		"refresh": true,
	})
	if code != http.StatusOK {
		t.Fatalf("peer.profile repeat(false) = (%d, %s)", code, body)
	}
	if err := backend.cb.OnReadOutbox(ctx, sessionID, 100); err != nil {
		t.Fatalf("OnReadOutbox barrier 1: %v", err)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, sessionID, "", "read_outbox") == 1
	}, "read_outbox barrier 1")
	if got := countPR2bSessionStateEvents(getEvents, sessionID, "", "profile"); got != 1 {
		t.Fatalf("profile events after same-value refresh(false) = %d, want 1", got)
	}

	// 3. Promote delete right (false -> true) with unchanged member count -> emits 1 more profile event (total 2).
	currentCanDelete = true
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{
		"peerID":  sessionID,
		"refresh": true,
	})
	if code != http.StatusOK {
		t.Fatalf("peer.profile promote = (%d, %s)", code, body)
	}
	code, body = callUserToolJSON(t, svc.Service(), "session.get", map[string]any{"sessionID": sessionID})
	if code != http.StatusOK {
		t.Fatalf("session.get after promote = (%d, %s)", code, body)
	}
	if !decodeSessionTelegramPayload(t, decodeToolData[model.Session](t, body)).CanDeleteMessages {
		t.Fatal("expected CanDeleteMessages=true after promote via peer.profile")
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, sessionID, "", "profile") == 2
	}, "2nd profile event on delete-right promote")

	// 4. Same-value refresh (true -> true) -> emits 0 new profile events.
	code, body = callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{
		"peerID":  sessionID,
		"refresh": true,
	})
	if code != http.StatusOK {
		t.Fatalf("peer.profile repeat(true) = (%d, %s)", code, body)
	}
	if err := backend.cb.OnReadOutbox(ctx, sessionID, 101); err != nil {
		t.Fatalf("OnReadOutbox barrier 2: %v", err)
	}
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, sessionID, "", "read_outbox") == 2
	}, "read_outbox barrier 2")
	if got := countPR2bSessionStateEvents(getEvents, sessionID, "", "profile"); got != 2 {
		t.Fatalf("profile events after same-value refresh(true) = %d, want 2", got)
	}

	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore {
		t.Fatalf("peer.profile rights sync bumped directory_seq: before=%d after=%d", seqBefore, seqAfter)
	}
}
