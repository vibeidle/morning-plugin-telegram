package channel_test

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// TestOpusGateM1BotIncomingMessageRestoresPreviewAndLeftToJoined verifies BOTH Opus Final Gate M1 paths:
//  1. Unseen group queried via peer.profile (creating membership='preview') receives incoming messages ->
//     restores membership='joined', appears in session.list, emits telegram.session_state.updated{membership}.
//  2. Left group (membership='left' via my_chat_member) ignores bot-self-left service messages and
//     stale pre-leave messages (date < leftAt), then restores membership='joined' on a newer incoming message
//     even when the rejoin my_chat_member update was missed.
func TestOpusGateM1BotIncomingMessageRestoresPreviewAndLeftToJoined(t *testing.T) {
	ctx := context.Background()
	const botID = int64(7123456)
	const previewChatID = int64(-1000000000901)
	const previewSID = "-1000000000901"
	const leftChatID = int64(-1000000000902)
	const leftSID = "-1000000000902"

	fixedNow := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	st, svc, getEvents := setupPR4BotHarness(t, botID, func() time.Time { return fixedNow }, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChat"):
			_ = json.MarshalWrite(w, map[string]any{
				"ok": true,
				"result": map[string]any{
					"id":          previewChatID,
					"type":        "supergroup",
					"title":       "Discussion Preview Group",
					"username":    "disc_preview",
					"description": "Linked discussion group",
				},
			})
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			_, _ = w.Write([]byte(`{"ok":true,"result":12}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}, true)

	// --- Path 1: peer.profile on unseen group creates preview -> incoming messages restore joined ---
	code, body := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{
		"peerID": previewSID,
	})
	if code != http.StatusOK {
		t.Fatalf("peer.profile(preview group) = (%d, %s)", code, body)
	}
	convBefore, ok, err := st.GetConversation(ctx, previewSID)
	if err != nil || !ok || convBefore.Membership != contract.MembershipPreview {
		t.Fatalf("expected preview row after peer.profile, got ok=%v conv=%+v err=%v", ok, convBefore, err)
	}

	// Deliver 3 non-edited messages into that preview group.
	for i := int64(11); i <= 13; i++ {
		if err := svc.ProcessUpdate(ctx, &botapi.Update{
			UpdateID: 100 + i,
			Message: &botapi.Message{
				MessageID: i,
				Date:      fixedNow.Unix() + i,
				Chat: botapi.Chat{
					ID:       previewChatID,
					Type:     "supergroup",
					Title:    "Discussion Preview Group",
					Username: "disc_preview",
				},
				From: &botapi.User{ID: 30001, FirstName: "Alice", Username: "alice"},
				Text: "hello in preview group",
			},
		}); err != nil {
			t.Fatalf("ProcessUpdate(msg=%d): %v", i, err)
		}
	}

	convAfter, ok, err := st.GetConversation(ctx, previewSID)
	if err != nil || !ok {
		t.Fatalf("GetConversation(previewSID): ok=%v err=%v", ok, err)
	}
	if convAfter.Membership != contract.MembershipJoined {
		t.Fatalf("Opus Gate M1 Path 1 violation: membership = %q, want joined", convAfter.Membership)
	}
	if convAfter.LastMsgID != 13 {
		t.Fatalf("expected LastMsgID=13, got %d", convAfter.LastMsgID)
	}
	// Verify session.list includes the restored group.
	code, body = callUserToolJSON(t, svc.Service(), "session.list", map[string]any{})
	if code != http.StatusOK || !strings.Contains(string(body), previewSID) {
		t.Fatalf("Opus Gate M1 Path 1 violation: session.list missing %s: (%d, %s)", previewSID, code, body)
	}
	// Verify telegram.session_state.updated with changed=["membership"] emitted.
	svc.FlushEvents(ctx)
	foundMembershipEvt := false
	for _, ev := range getEvents() {
		if ev.Type != contract.EventSessionStateUpdated {
			continue
		}
		var payload struct {
			SessionID string   `json:"sessionID"`
			Changed   []string `json:"changed"`
		}
		_ = json.Unmarshal(ev.Data, &payload)
		if payload.SessionID == previewSID {
			for _, c := range payload.Changed {
				if c == "membership" {
					foundMembershipEvt = true
				}
			}
		}
	}
	if !foundMembershipEvt {
		t.Fatalf("Opus Gate M1 Path 1 violation: expected telegram.session_state.updated{membership} for %s", previewSID)
	}

	// --- Path 2: Left group ignores bot-self-left & pre-leave stale msg, restores on newer msg ---
	// Seed initial joined group + message at t=1700000020.
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 200,
		Message: &botapi.Message{
			MessageID: 30,
			Date:      1700000020,
			Chat:      botapi.Chat{ID: leftChatID, Type: "supergroup", Title: "Ops Group"},
			From:      &botapi.User{ID: 30001, FirstName: "Alice"},
			Text:      "before kick",
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate(initial joined): %v", err)
	}

	// Bot removed at t=1700000100.
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 201,
		MyChatMember: &botapi.ChatMemberUpdated{
			Chat:          botapi.Chat{ID: leftChatID, Type: "supergroup", Title: "Ops Group"},
			Date:          1700000100,
			NewChatMember: botapi.ChatMember{Status: "left", User: botapi.User{ID: botID, IsBot: true}},
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate(my_chat_member left): %v", err)
	}
	cLeft, _, _ := st.GetConversation(ctx, leftSID)
	if cLeft.Membership != contract.MembershipLeft {
		t.Fatalf("expected left membership, got %q", cLeft.Membership)
	}

	// (a) Bot-self-left service message at t=1700000101 MUST NOT restore joined.
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 202,
		Message: &botapi.Message{
			MessageID:      31,
			Date:           1700000101,
			Chat:           botapi.Chat{ID: leftChatID, Type: "supergroup", Title: "Ops Group"},
			From:           &botapi.User{ID: 30001, FirstName: "Alice"},
			LeftChatMember: &botapi.User{ID: botID, IsBot: true, FirstName: "OpsBot"},
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate(self left service msg): %v", err)
	}
	cStillLeft1, _, _ := st.GetConversation(ctx, leftSID)
	if cStillLeft1.Membership != contract.MembershipLeft {
		t.Fatalf("bot-self-left service message MUST NOT restore joined, got %q", cStillLeft1.Membership)
	}

	// (b) Stale pre-leave message (date=1700000050 < leftAt=1700000100) MUST NOT restore joined.
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 203,
		Message: &botapi.Message{
			MessageID: 32,
			Date:      1700000050,
			Chat:      botapi.Chat{ID: leftChatID, Type: "supergroup", Title: "Ops Group"},
			From:      &botapi.User{ID: 30001, FirstName: "Alice"},
			Text:      "late pre-leave message",
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate(stale pre-leave msg): %v", err)
	}
	cStillLeft2, _, _ := st.GetConversation(ctx, leftSID)
	if cStillLeft2.Membership != contract.MembershipLeft {
		t.Fatalf("stale pre-leave message MUST NOT restore joined, got %q", cStillLeft2.Membership)
	}

	// (c) Rejoin my_chat_member was missed, then a newer message arrives at t=1700000200 -> restores joined!
	if err := svc.ProcessUpdate(ctx, &botapi.Update{
		UpdateID: 204,
		Message: &botapi.Message{
			MessageID: 40,
			Date:      1700000200,
			Chat:      botapi.Chat{ID: leftChatID, Type: "supergroup", Title: "Ops Group"},
			From:      &botapi.User{ID: 30001, FirstName: "Alice"},
			Text:      "welcome back bot",
		},
	}); err != nil {
		t.Fatalf("ProcessUpdate(post-rejoin msg): %v", err)
	}

	cRestored, _, _ := st.GetConversation(ctx, leftSID)
	if cRestored.Membership != contract.MembershipJoined {
		t.Fatalf("Opus Gate M1 Path 2 violation: membership = %q, want joined", cRestored.Membership)
	}
	if cRestored.LastMsgID != 40 {
		t.Fatalf("expected LastMsgID=40, got %d", cRestored.LastMsgID)
	}
	code, body = callUserToolJSON(t, svc.Service(), "session.list", map[string]any{})
	if code != http.StatusOK || !strings.Contains(string(body), leftSID) {
		t.Fatalf("Opus Gate M1 Path 2 violation: session.list missing %s: (%d, %s)", leftSID, code, body)
	}
}

// TestOpusGateM2UserInFlightPeerProfileNeverOverwritesRightsDemotion reproduces Opus Final Gate M2
// (and NB #4 CanPost update): an in-flight peer.profile returning stale canPinMessages=true / canPost=true
// MUST NOT overwrite a mid-flight OnChannelMembership demotion (canPinMessages=false, canPost=false)
// in SQLite, in the returned PeerProfile, or in the 60s profileCache.
func TestOpusGateM2UserInFlightPeerProfileNeverOverwritesRightsDemotion(t *testing.T) {
	ctx := context.Background()
	const chID = "-1000000000600"

	profileStarted := make(chan struct{})
	profileRelease := make(chan struct{})
	var profileCalls atomic.Int32

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, FirstName: "Alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{
					SessionID:      chID,
					ChatType:       contract.ChatTypeSupergroup,
					TGID:           600,
					Title:          "Release Ops",
					Username:       "release_ops",
					Membership:     contract.MembershipJoined,
					CanPost:        true,
					CanPinMessages: true,
				},
			},
		},
		fetchPeerProfileFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerProfileResult, error) {
			n := profileCalls.Add(1)
			if n == 1 {
				close(profileStarted)
				<-profileRelease
				// Stale response captured BEFORE demotion!
				return mtproto.PeerProfileResult{
					Conversation: &store.ConversationRecord{
						SessionID:      chID,
						ChatType:       contract.ChatTypeSupergroup,
						TGID:           600,
						Title:          "Release Ops",
						Username:       "release_ops",
						Membership:     contract.MembershipJoined,
						CanPost:        true,
						CanPinMessages: true,
					},
					CanPost:        true,
					CanPinMessages: true,
				}, nil
			}
			return mtproto.PeerProfileResult{
				Conversation: &store.ConversationRecord{
					SessionID:      chID,
					ChatType:       contract.ChatTypeSupergroup,
					TGID:           600,
					Title:          "Release Ops",
					Username:       "release_ops",
					Membership:     contract.MembershipJoined,
					CanPost:        false,
					CanPinMessages: false,
				},
				CanPost:        false,
				CanPinMessages: false,
			}, nil
		},
	}

	st, svc, getEvents := setupPR2bHarness(t, backend, nil)
	if err := svc.SyncDirectory(ctx); err != nil {
		t.Fatalf("SyncDirectory: %v", err)
	}
	seqBeforeDemotion, err := st.DirectorySeq(ctx)
	if err != nil {
		t.Fatalf("DirectorySeq before demotion: %v", err)
	}
	deltasBeforeDemotion := len(extractOpusSyncDeltas(getEvents()))

	// Start in-flight peer.profile(refresh=true).
	type callRes struct {
		code int
		body []byte
	}
	resCh := make(chan callRes, 1)
	go func() {
		c, b := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{
			"peerID":  chID,
			"refresh": true,
		})
		resCh <- callRes{code: c, body: b}
	}()

	<-profileStarted

	// Mid-flight OnChannelMembership demotes both CanPinMessages and CanPost to false.
	if err := backend.cb.OnChannelMembership(ctx, chID, false, &store.ConversationRecord{
		SessionID:      chID,
		ChatType:       contract.ChatTypeSupergroup,
		TGID:           600,
		Title:          "Release Ops",
		Username:       "release_ops",
		Membership:     contract.MembershipJoined,
		CanPost:        false,
		CanPinMessages: false,
	}); err != nil {
		t.Fatalf("OnChannelMembership demotion: %v", err)
	}
	demoted, _, _ := st.GetConversation(ctx, chID)
	if demoted.CanPinMessages || demoted.CanPost {
		t.Fatalf("expected demoted SQLite canPin=false canPost=false, got canPin=%v canPost=%v", demoted.CanPinMessages, demoted.CanPost)
	}
	// Opus R2 N1: Updating CanPost on an already-joined group bumps directory_seq and MUST emit a contiguous sync.delta.
	seqAfterDemotion, err := st.DirectorySeq(ctx)
	if err != nil {
		t.Fatalf("DirectorySeq after demotion: %v", err)
	}
	if seqAfterDemotion != seqBeforeDemotion+1 {
		t.Fatalf("expected directory_seq %d -> %d after CanPost change, got %d", seqBeforeDemotion, seqBeforeDemotion+1, seqAfterDemotion)
	}
	svc.FlushEvents(ctx)
	allDeltas := extractOpusSyncDeltas(getEvents())
	if len(allDeltas) != deltasBeforeDemotion+1 || allDeltas[len(allDeltas)-1].Seq != seqAfterDemotion {
		t.Fatalf("Opus R2 N1 violation: expected contiguous sync.delta at seq=%d, got %+v", seqAfterDemotion, allDeltas)
	}

	// Release stale peer.profile response.
	close(profileRelease)
	r1 := <-resCh
	if r1.code != http.StatusOK {
		t.Fatalf("peer.profile = (%d, %s)", r1.code, r1.body)
	}

	var parsed struct {
		Data contract.PeerProfile `json:"data"`
	}
	if err := json.Unmarshal(r1.body, &parsed); err != nil {
		t.Fatalf("unmarshal peer.profile: %v", err)
	}
	if parsed.Data.CanPinMessages || parsed.Data.CanPost {
		t.Fatalf("Opus Gate M2 violation: stale response returned canPin=%v canPost=%v, want false/false",
			parsed.Data.CanPinMessages, parsed.Data.CanPost)
	}

	after, _, _ := st.GetConversation(ctx, chID)
	if after.CanPinMessages || after.CanPost {
		t.Fatalf("Opus Gate M2 violation: SQLite overwritten to canPin=%v canPost=%v, want false/false",
			after.CanPinMessages, after.CanPost)
	}

	// Next peer.profile call (without refresh=true) MUST NOT hit a stale 60s cache!
	c2, b2 := callUserToolJSON(t, svc.Service(), "peer.profile", map[string]any{
		"peerID": chID,
	})
	if c2 != http.StatusOK {
		t.Fatalf("second peer.profile = (%d, %s)", c2, b2)
	}
	if profileCalls.Load() < 2 {
		t.Fatalf("Opus Gate M2 violation: stale response polluted 60s profileCache (calls=%d)", profileCalls.Load())
	}
}

func extractOpusSyncDeltas(events []model.Event) []model.SyncDelta {
	var out []model.SyncDelta
	for _, ev := range events {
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
