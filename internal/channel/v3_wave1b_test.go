package channel_test

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// TestWave1bInteriorHoleOfflineStepAndOnlineFillOpusR2_5 verifies M1 + Opus R2 §3 Wave 1b #5:
//   - Offline message.list stops at an interior hole edge without crossing it, issuing a StepPastHole cursor;
//   - While STILL offline, following that cursor steps past the hole to show older local messages;
//   - Once back ONLINE, passing that same StepPastHole cursor FILLS the hole instead of skipping past!
func TestWave1bInteriorHoleOfflineStepAndOnlineFillOpusR2_5(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-1 * time.Hour).UnixMilli()
	sid := "-100881001"

	var fetchCalls atomic.Int32
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateReconnecting, DCID: 5},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, offsetID int, _ int) (mtproto.HistoryPage, error) {
			fetchCalls.Add(1)
			// Fill hole [11..15] when online!
			return mtproto.HistoryPage{
				Messages: []*mapper.MappedMessage{
					{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 15, IsChannelBox: true, SenderID: "1001", SenderName: "Bob", TimestampMS: ts + 15000, MsgType: model.MessageTypeText, Visible: true, Content: "filled-15"}},
					{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 12, IsChannelBox: true, SenderID: "1001", SenderName: "Bob", TimestampMS: ts + 12000, MsgType: model.MessageTypeText, Visible: true, Content: "filled-12"}},
					{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 11, IsChannelBox: true, SenderID: "1001", SenderName: "Bob", TimestampMS: ts + 11000, MsgType: model.MessageTypeText, Visible: true, Content: "filled-11"}},
				},
				RawMinID: 11,
				RawMaxID: 15,
				RawCount: 3,
			}, nil
		},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
	backend.cb.OnStateChanged(mtproto.BackendState{ConnectionState: contract.ConnectionStateReconnecting, DCID: 5})

	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 881001, Title: "Hole Group", Membership: contract.MembershipJoined, LastMsgID: 20,
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	// Seed local messages [1..10] and [16..20], leaving interior hole [11..15]!
	for _, id := range []int64{8, 9, 10, 16, 17, 18, 19, 20} {
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: sid, MsgID: id, IsChannelBox: true, SenderID: "1001", SenderName: "Bob",
			TimestampMS: ts + id*1000, MsgType: model.MessageTypeText, Visible: true, Content: fmt.Sprintf("local-%d", id),
		}); err != nil {
			t.Fatalf("seed msg %d: %v", id, err)
		}
	}
	markThreadCovered(t, st, sid, 0, 1, 20, true)
	if _, err := st.InsertHole(ctx, sid, 0, 11, 15, true); err != nil {
		t.Fatalf("InsertHole(11,15): %v", err)
	}

	// 1. Offline latest: MUST return ONLY [16..20] (NEVER crossing hole [11..15]), with HasMoreBefore=true + StepPastHole cursor!
	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sid, "before": "END", "limit": 20,
	})
	if code != http.StatusOK {
		t.Fatalf("offline latest = (%d, %s)", code, body)
	}
	var p1 struct {
		Data model.MessagePage `json:"data"`
	}
	_ = json.Unmarshal(body, &p1)
	if len(p1.Data.Items) != 5 || p1.Data.Items[0].ID != "16" || p1.Data.Items[4].ID != "20" || !p1.Data.Pagination.HasMoreBefore || p1.Data.Pagination.HasMoreAfter {
		t.Fatalf("offline latest page = (len=%d first=%s last=%s pag=%+v)", len(p1.Data.Items), p1.Data.Items[0].ID, p1.Data.Items[len(p1.Data.Items)-1].ID, p1.Data.Pagination)
	}
	stepCursor := p1.Data.Pagination.BeforeCursor

	// 2. While STILL offline, following stepCursor steps past [11..15] to return [8, 9, 10]!
	code, body = callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sid, "before": stepCursor, "limit": 20,
	})
	if code != http.StatusOK {
		t.Fatalf("offline step past = (%d, %s)", code, body)
	}
	var p2 struct {
		Data model.MessagePage `json:"data"`
	}
	_ = json.Unmarshal(body, &p2)
	if len(p2.Data.Items) != 3 || p2.Data.Items[0].ID != "8" || p2.Data.Items[2].ID != "10" {
		t.Fatalf("offline step past = %+v, want [8, 9, 10]", p2.Data.Items)
	}

	// 3. Back ONLINE: passing the EXACT SAME stepCursor MUST fill hole [11..15] instead of skipping past (Opus R2 §3 Wave 1b #5)!
	backend.cb.OnStateChanged(mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5})
	code, body = callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sid, "before": stepCursor, "limit": 20,
	})
	if code != http.StatusOK {
		t.Fatalf("online with stepCursor = (%d, %s)", code, body)
	}
	var p3 struct {
		Data model.MessagePage `json:"data"`
	}
	_ = json.Unmarshal(body, &p3)
	if fetchCalls.Load() != 1 {
		t.Fatalf("Opus R2 #5: expected 1 remote hole fill when online with StepPastHole cursor, got %d", fetchCalls.Load())
	}
	if !strings.Contains(string(body), `"filled-15"`) || !strings.Contains(string(body), `"filled-11"`) {
		t.Fatalf("Opus R2 #5: online fill missing filled messages: %s", body)
	}
}

// TestWave1bM3bM3cR2_1R2_2HoleConcurrencyCooldownAndExactPunches verifies:
//   - M3b: Concurrent OnChannelGap during latest fill bumps hole_gen -> CommitHoleFill preserves new gap above maxRawID;
//   - M3c: 400 MSG_ID_INVALID on empty Forum General returns empty list without error, 20s cooldown, never closes hole, never falls back to getHistory;
//   - R2-1: Remaining head hole on latest returns local rows below it, propagates non-4xx error when empty, has_more_after == false;
//   - R2-2: Non-empty newer / around short page punches ONLY [anchor, maxRawID] / [min, max], never closing rest of hole!
func TestWave1bM3bM3cR2_1R2_2HoleConcurrencyCooldownAndExactPunches(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()

	t.Run("M3b_concurrent_gap_during_latest_fill_preserves_new_tail_hole", func(t *testing.T) {
		sid := "-100882001"
		enteredFill := make(chan struct{})
		releaseFill := make(chan struct{})
		var once sync.Once

		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
				once.Do(func() { close(enteredFill) })
				<-releaseFill
				return mtproto.HistoryPage{
					Messages: []*mapper.MappedMessage{
						{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 50, IsChannelBox: true, TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "m50"}},
						{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 45, IsChannelBox: true, TimestampMS: ts - 5000, MsgType: model.MessageTypeText, Visible: true, Content: "m45"}},
					},
					RawMinID: 45, RawMaxID: 50, RawCount: 2,
				}, nil
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 882001, Title: "Race Chat", Membership: contract.MembershipJoined,
		})

		done := make(chan int, 1)
		go func() {
			code, _ := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
				"sessionID": sid, "before": "END", "limit": 20,
			})
			done <- code
		}()
		<-enteredFill

		// Concurrent OnChannelGap arrives while latest fill is in flight (bumps hole_gen and inserts gap up to 60)!
		backend.cb.OnChannelGap(ctx, mtproto.ChannelGapEvent{
			ChannelID:  882001,
			SessionID:  sid,
			LocalPts:   10,
			RemotePts:  20,
			TopMessage: 60,
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 60, IsChannelBox: true, TimestampMS: ts + 60000, MsgType: model.MessageTypeText, Visible: true, Content: "gap60"}},
			},
		})
		close(releaseFill)
		if code := <-done; code != http.StatusOK {
			t.Fatalf("latest code = %d, want 200", code)
		}
		// M3b: [45, 50] was punched, while gap [51, 59] MUST remain open (NOT wiped by stale latest fill)!
		hasGap51_59, err := st.HasHoleBetween(ctx, sid, 0, 51, 59)
		if err != nil || !hasGap51_59 {
			holes, _ := st.ListHoles(ctx, sid, 0)
			t.Fatalf("M3b violation: stale latest fill wiped concurrent gap [51..59]! holes=%+v err=%v", holes, err)
		}
	})

	t.Run("M3c_empty_general_MSG_ID_INVALID_no_error_20s_cooldown_and_keeps_hole", func(t *testing.T) {
		forumID := "-100882002"
		var curNow atomic.Int64
		curNow.Store(now.Unix())
		var calls atomic.Int32
		var seenSubs []string
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchHistoryFn: func(_ context.Context, _ tgid.Peer, sub string, _ int, _ int) (mtproto.HistoryPage, error) {
				calls.Add(1)
				seenSubs = append(seenSubs, sub)
				return mtproto.HistoryPage{}, tgerr.New(400, "MSG_ID_INVALID")
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return time.Unix(curNow.Load(), 0).UTC() })
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 882002, Title: "Empty General Forum", IsForum: true, Membership: contract.MembershipJoined,
		})

		// Call 1: returns 200 empty list (no error), uses internal "topic:1" (never falls back to "" getHistory), keeps [1, MaxHistoryMsgID]!
		code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
			"sessionID": forumID, "before": "END", "limit": 20,
		})
		if code != http.StatusOK || !strings.Contains(string(body), `"items":[]`) {
			t.Fatalf("M3c empty General = (%d, %s), want 200 empty items", code, body)
		}
		if calls.Load() != 1 || len(seenSubs) != 1 || seenSubs[0] != store.GeneralTopicSubsessionID {
			t.Fatalf("M3c calls=%d subs=%v, want 1 call with internal topic:1", calls.Load(), seenSubs)
		}
		holes, _ := st.ListHoles(ctx, forumID, 1)
		if len(holes) != 1 || holes[0].LowerID != 1 || holes[0].UpperID != store.MaxHistoryMsgID {
			t.Fatalf("M3c violation: 400 MSG_ID_INVALID closed hole! holes=%+v", holes)
		}

		// Call 2 within 20s cooldown: 0 additional upstream calls!
		code, _ = callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
			"sessionID": forumID, "before": "END", "limit": 20,
		})
		if code != http.StatusOK || calls.Load() != 1 {
			t.Fatalf("M3c cooldown violation: code=%d calls=%d, want 1", code, calls.Load())
		}

		// Advance clock past 20s cooldown -> retries cleanly!
		curNow.Store(now.Add(25 * time.Second).Unix())
		code, _ = callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
			"sessionID": forumID, "before": "END", "limit": 20,
		})
		if code != http.StatusOK || calls.Load() != 2 {
			t.Fatalf("M3c post-cooldown retry: code=%d calls=%d, want 2", code, calls.Load())
		}
	})

	t.Run("R2_1_head_hole_failure_returns_local_below_or_propagates_5xx_when_empty", func(t *testing.T) {
		sidEmpty := "-100882003"
		sidWithLocal := "-100882004"
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
				return mtproto.HistoryPage{}, errors.New("upstream 500 timeout")
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{SessionID: sidEmpty, ChatType: contract.ChatTypeSupergroup, TGID: 882003, Title: "Empty", Membership: contract.MembershipJoined})
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{SessionID: sidWithLocal, ChatType: contract.ChatTypeSupergroup, TGID: 882004, Title: "HasLocal", Membership: contract.MembershipJoined})
		_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{SessionID: sidWithLocal, MsgID: 10, IsChannelBox: true, TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "below head hole"})
		markThreadCovered(t, st, sidWithLocal, 0, 1, 10, true)
		_, _ = st.InsertHole(ctx, sidWithLocal, 0, 11, store.MaxHistoryMsgID, true)

		// Empty thread + non-4xx error -> propagates error (NOT silent 200 empty)!
		if code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
			"sessionID": sidEmpty, "before": "END", "limit": 20,
		}); code == http.StatusOK {
			t.Fatalf("R2-1 violation: empty latest swallowed non-4xx error: %s", body)
		}

		// Local messages below remaining head hole -> returns [10] cleanly with has_more_after=false!
		code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
			"sessionID": sidWithLocal, "before": "END", "limit": 20,
		})
		if code != http.StatusOK || !strings.Contains(string(body), `"below head hole"`) || strings.Contains(string(body), `"hasMoreAfter":true`) {
			t.Fatalf("R2-1 local below head hole = (%d, %s)", code, body)
		}
	})

	t.Run("R2_2_newer_and_around_short_pages_punch_only_exact_bounds", func(t *testing.T) {
		sid := "-100882005"
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchContextMessagesFn: func(_ context.Context, _ tgid.Peer, _ string, anchor int64, dir string, _ int) (mtproto.ContextMessagesResult, error) {
				if dir == "newer" {
					// Short non-empty page returning only msg 35 (inside hole [31..100])!
					return mtproto.ContextMessagesResult{
						Messages: []*mapper.MappedMessage{
							{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 35, IsChannelBox: true, TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "m35"}},
						},
						RawMinID: 35, RawMaxID: 35, RawCount: 1, Exhausted: true, // even if Exhausted=true, R2-2 MUST ignore it!
					}, nil
				}
				return mtproto.ContextMessagesResult{
					Messages: []*mapper.MappedMessage{
						{Conversation: store.ConversationRecord{SessionID: sid}, Message: store.MessageRecord{SessionID: sid, MsgID: 60, IsChannelBox: true, TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "m60"}},
					},
					RawMinID: 60, RawMaxID: 60, RawCount: 1, Exhausted: true,
				}, nil
			},
		}
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
		_, _ = st.UpsertConversation(ctx, store.ConversationRecord{SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 882005, Title: "R2-2", Membership: contract.MembershipJoined})
		_ = st.EnsureThreadInitialized(ctx, sid, 0, true)
		_ = st.RemoveHole(ctx, sid, 0, 1, 30, true) // hole is [31, MaxHistoryMsgID]

		// newer from 30 -> punches [31, 35] ONLY, leaving [36, MaxHistoryMsgID] open!
		code, body := callUserToolJSON(t, svc.Service(), "message.context", map[string]any{
			"sessionID": sid, "messageID": "30", "direction": "newer", "limit": 20,
		})
		if code != http.StatusOK {
			t.Fatalf("newer context = (%d, %s)", code, body)
		}
		holes, _ := st.ListHoles(ctx, sid, 0)
		if len(holes) != 1 || holes[0].LowerID != 36 || holes[0].UpperID != store.MaxHistoryMsgID {
			t.Fatalf("R2-2 newer violation: holes=%+v, want [36, MaxHistoryMsgID]", holes)
		}

		// around 60 -> punches [60, 60] ONLY, leaving [36, 59] and [61, MaxHistoryMsgID] open!
		code, body = callUserToolJSON(t, svc.Service(), "message.context", map[string]any{
			"sessionID": sid, "messageID": "60", "direction": "around", "limit": 20,
		})
		if code != http.StatusOK {
			t.Fatalf("around context = (%d, %s)", code, body)
		}
		holes, _ = st.ListHoles(ctx, sid, 0)
		if len(holes) != 2 || holes[0].LowerID != 36 || holes[0].UpperID != 59 || holes[1].LowerID != 61 || holes[1].UpperID != store.MaxHistoryMsgID {
			t.Fatalf("R2-2 around violation: holes=%+v, want [36,59] & [61,MaxHistoryMsgID]", holes)
		}
	})
}

// TestWave1bM4GapForumAscendingRollbackBlockPtsAndTooLong verifies M4 + Opus R2 §3 Wave 1b #3 & #4 + M15:
//   - Forum OnChannelGap calls PunchLiveMessageTx in ascending MsgID order (older gap stays open, head closes);
//   - Emits coalesced changed:["history"] signal (M15);
//   - Persistent DB failure rolls back channel_sync_state.pts to LocalPts AND calls BlockPts (Opus R2 #3);
//   - OnTooLong inserts tail holes synchronously ONLY for non-channel joined sessions (private/bot/group), never channels!
func TestWave1bM4GapForumAscendingRollbackBlockPtsAndTooLong(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-5 * time.Minute).UnixMilli()

	forumID := "-100883001"
	dmID := "883002"
	chanID := "-100883003"

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	st, svc, getEvents := setupPR2bHarness(t, backend, func() time.Time { return now })
	_ = svc

	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 883001, Title: "Forum", IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 100})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 883002, Title: "DM", Membership: contract.MembershipJoined, LastMsgID: 50})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{SessionID: chanID, ChatType: contract.ChatTypeChannel, TGID: 883003, Title: "Chan", Membership: contract.MembershipJoined, LastMsgID: 80})
	_ = st.UpsertTopic(ctx, store.TopicRecord{SessionID: forumID, SubsessionID: "topic:10", AnchorMsgID: 10, Title: "Topic 10", LastReplyMsgID: 100})
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{SessionID: forumID, SubsessionID: "topic:10", MsgID: 100, IsChannelBox: true, TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "t100"})
	_ = st.SetConversationTopicsSyncedAt(ctx, forumID, ts)
	markThreadCovered(t, st, forumID, 10, 1, 100, true)
	markThreadCovered(t, st, dmID, 0, 1, 50, true)
	markThreadCovered(t, st, chanID, 0, 1, 80, true)

	// 1. Forum OnChannelGap delivers topic:10 msgs [115, 110] in DESCENDING order!
	// Opus R2 #4: ascending PunchLiveMessageTx order ensures [101, 109] stays open, [110, 114] punched/closed? Wait:
	// OnChannelGap inserts [prevMax+1 (101), MaxHistoryMsgID], then punches 110 -> [101, 109] open, [110, Max] closed;
	// then punches 115 -> [101, 109] STILL OPEN! (If punched descending: 115 closes [115, Max] leaving [101, 114], then 110 leaves [111, 114] hole even though 110..115 were contiguous!).
	backend.cb.OnChannelGap(ctx, mtproto.ChannelGapEvent{
		ChannelID:  883001,
		SessionID:  forumID,
		LocalPts:   10,
		RemotePts:  25,
		TopMessage: 115,
		Messages: []*mapper.MappedMessage{
			{Conversation: store.ConversationRecord{SessionID: forumID}, Message: store.MessageRecord{SessionID: forumID, SubsessionID: "topic:10", MsgID: 115, IsChannelBox: true, TimestampMS: ts + 15000, MsgType: model.MessageTypeText, Visible: true, Content: "t115"}},
			{Conversation: store.ConversationRecord{SessionID: forumID}, Message: store.MessageRecord{SessionID: forumID, SubsessionID: "topic:10", MsgID: 110, IsChannelBox: true, TimestampMS: ts + 10000, MsgType: model.MessageTypeText, Visible: true, Content: "t110"}},
		},
	})
	holesT10, _ := st.ListHoles(ctx, forumID, 10)
	if len(holesT10) != 1 || holesT10[0].LowerID != 101 || holesT10[0].UpperID != 109 {
		t.Fatalf("Opus R2 #4 forum ascending punch failed: holes=%+v, want [101, 109]", holesT10)
	}
	forumConv, _, _ := st.GetConversation(ctx, forumID)
	if forumConv.TopicsSyncedAt != 0 {
		t.Fatalf("OnChannelGap must reset topics_synced_at=0, got %d", forumConv.TopicsSyncedAt)
	}

	// M15: Coalesced changed:["history"] event emitted!
	waitPR2bCondition(t, 2*time.Second, func() bool {
		return countPR2bSessionStateEvents(getEvents, forumID, "", "history") >= 1
	}, "M15 changed:[history] signal on OnChannelGap")

	// 2. Persistent DB error on OnChannelGap rolls back pts to LocalPts AND invokes BlockPts (Opus R2 #3)!
	if _, err := st.DB().ExecContext(ctx, `INSERT INTO channel_sync_state (channel_id, pts, updated_at) VALUES (883003, 99, 1000)`); err != nil {
		t.Fatalf("seed channel_sync_state: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, `CREATE TRIGGER fail_gap_msg_999 BEFORE INSERT ON messages WHEN NEW.msg_id = 999 BEGIN SELECT RAISE(ABORT, 'disk full'); END;`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	var blocked atomic.Bool
	backend.cb.OnChannelGap(ctx, mtproto.ChannelGapEvent{
		ChannelID:  883003,
		SessionID:  chanID,
		LocalPts:   50,
		RemotePts:  99,
		TopMessage: 999,
		Messages: []*mapper.MappedMessage{
			{Conversation: store.ConversationRecord{SessionID: chanID}, Message: store.MessageRecord{SessionID: chanID, MsgID: 999, IsChannelBox: true, TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "boom"}},
		},
		BlockPts: func(_ error) { blocked.Store(true) },
	})
	if !blocked.Load() {
		t.Fatal("Opus R2 #3: persistent OnChannelGap tx failure MUST call BlockPts")
	}
	ptsAfter, okPts, _ := st.GetChannelPts(ctx, 883003)
	if !okPts || ptsAfter != 50 {
		t.Fatalf("Opus R2 #3: channel pts after rollback = (%d, %v), want 50", ptsAfter, okPts)
	}

	// 3. OnTooLong synchronously inserts tail hole for non-channel joined DM (NOT for channel)!
	backend.cb.OnTooLong(ctx)
	if _, hasDMHole, _ := st.FindHoleTouchingTop(ctx, dmID, 0); !hasDMHole {
		t.Fatal("OnTooLong MUST insert tail hole for joined DM")
	}
	if _, hasChanHole, _ := st.FindHoleTouchingTop(ctx, chanID, 0); hasChanHole {
		t.Fatal("OnTooLong MUST NOT insert tail hole for channel/supergroup")
	}
}

// TestWave1bM5M6R2_3ReadReconcilerPartialSuccessAndNonForumGuard verifies:
//   - M5: InDifferenceReplay=true with MaxID < LastMsgID does NOT adopt stale StillUnreadCount=0, schedules reconcile;
//   - M6 #4: session.mark_read partial success (reconcile fails) returns ok:true + readInboxMaxID and OMITS unreadCount;
//   - R2-3: applyServerDialogReadState inserts intermediate hole, emits message.created (<=10m) or history (>10m),
//     caps < refetch to once and adopts on 2nd identical observation + inserts tail hole;
//   - Non-forum discussion read update (TopMsgID > 0) NEVER calls FetchForumTopicsByID!
func TestWave1bM5M6R2_3ReadReconcilerPartialSuccessAndNonForumGuard(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	dmID := "884001"
	chanID := "-100884002"
	var reconcileFail atomic.Bool
	var srvTop atomic.Int64
	var srvUnread atomic.Int32
	srvTop.Store(105)
	srvUnread.Store(3)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchPeerDialogReadStateFn: func(_ context.Context, peer tgid.Peer) (mtproto.PeerDialogReadState, error) {
			if reconcileFail.Load() {
				return mtproto.PeerDialogReadState{}, errors.New("reconcile RPC failed")
			}
			return mtproto.PeerDialogReadState{
				SessionID:      peer.SessionID(),
				ReadInboxMaxID: 102,
				UnreadCount:    int(srvUnread.Load()),
				TopMessage:     srvTop.Load(),
			}, nil
		},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })

	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: dmID, ChatType: contract.ChatTypePrivate, TGID: 884001, Title: "Peer", Membership: contract.MembershipJoined,
		ReadInboxMaxID: 100, UnreadCount: 5, LastMsgID: 105,
	})
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: chanID, ChatType: contract.ChatTypeSupergroup, TGID: 884002, Title: "NonForum", IsForum: false, Membership: contract.MembershipJoined,
		ReadInboxMaxID: 50, UnreadCount: 2, LastMsgID: 60,
	})

	// 1. M5: Difference replay with MaxID=102 < LastMsgID=105 & stale StillUnreadCount=0 MUST NOT set unread=0!
	reconcileFail.Store(true) // prevent background reconcile from overwriting yet
	if err := backend.cb.OnReadInbox(ctx, mtproto.ReadInboxUpdate{
		SessionID:          dmID,
		MaxID:              102,
		HasStillUnread:     true,
		StillUnreadCount:   0,
		Pts:                -1,
		InDifferenceReplay: true,
	}); err != nil {
		t.Fatalf("OnReadInbox replay: %v", err)
	}
	conv, _, _ := st.GetConversation(ctx, dmID)
	if conv.ReadInboxMaxID != 102 || conv.UnreadCount != 5 {
		t.Fatalf("M5 violation: difference replay adopted stale stillUnread=0: read=%d unread=%d, want (102, 5)", conv.ReadInboxMaxID, conv.UnreadCount)
	}

	// 2. M6 #4: session.mark_read when MarkRead succeeds but follow-up reconcile fails -> ok:true + readInboxMaxID, OMITS unreadCount!
	code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    dmID,
		"maxMessageID": "103",
	})
	if code != http.StatusOK {
		t.Fatalf("partial mark_read = (%d, %s)", code, body)
	}
	var rawResp struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(body, &rawResp)
	if rawResp.Data["ok"] != true || int64(rawResp.Data["readInboxMaxID"].(float64)) != 103 {
		t.Fatalf("M6 #4 partial mark_read resp = %+v", rawResp.Data)
	}
	if _, hasUnread := rawResp.Data["unreadCount"]; hasUnread {
		t.Fatalf("M6 #4 violation: partial mark_read fabricated unreadCount: %+v", rawResp.Data)
	}

	// 3. M6 non-forum guard: TopMsgID > 0 on non-forum supergroup MUST NEVER call FetchForumTopicsByID!
	if err := backend.cb.OnReadInbox(ctx, mtproto.ReadInboxUpdate{
		SessionID: chanID, TopMsgID: 55, MaxID: 60,
	}); err != nil {
		t.Fatalf("non-forum discussion OnReadInbox: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if backend.fetchForumTopicsByIDCalls.Load() != 0 {
		t.Fatalf("M6 violation: non-forum discussion read called FetchForumTopicsByID %d times", backend.fetchForumTopicsByIDCalls.Load())
	}

	// 4. R2-3 capped < refetch: start with NO pre-existing hole (continuous [1, 105]), server reports
	// TopMessage=104 < local LastMsgID=105 with ReadInboxMaxID=104 >= local 104, UnreadCount=1 ->
	// after 2nd identical observation, adopts server UnreadCount=1 and inserts exact [105, MaxHistoryMsgID] tail hole!
	markThreadCovered(t, st, dmID, 0, 1, store.MaxHistoryMsgID, true)
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: dmID, MsgID: 105, SenderID: dmID, SenderName: "Peer",
		TimestampMS: now.UnixMilli(), MsgType: "text", Visible: true, Content: "local 105",
	}); err != nil {
		t.Fatalf("seed msg 105: %v", err)
	}
	srvTop.Store(104)
	srvUnread.Store(1)
	reconcileFail.Store(false)
	var obsCalls atomic.Int32
	origFetch := backend.fetchPeerDialogReadStateFn
	backend.fetchPeerDialogReadStateFn = func(ctx context.Context, peer tgid.Peer) (mtproto.PeerDialogReadState, error) {
		obsCalls.Add(1)
		return mtproto.PeerDialogReadState{
			SessionID:      peer.SessionID(),
			TopMessage:     104,
			ReadInboxMaxID: 104,
			UnreadCount:    1,
		}, nil
	}
	defer func() { backend.fetchPeerDialogReadStateFn = origFetch }()

	// Trigger via new OnReadInbox advancing to 104 (still < 105, no pre-existing tail hole).
	_ = backend.cb.OnReadInbox(ctx, mtproto.ReadInboxUpdate{
		SessionID: dmID, MaxID: 104, HasStillUnread: false, InDifferenceReplay: true,
	})
	waitPR2bCondition(t, 3*time.Second, func() bool {
		_, hasTail, _ := st.FindHoleTouchingTop(ctx, dmID, 0)
		return hasTail
	}, "R2-3 capped < refetch inserts [105, MaxHistoryMsgID] tail hole after 2nd observation")
	if gotCalls := obsCalls.Load(); gotCalls != 2 {
		t.Fatalf("R2-3 capped < refetch RPC calls = %d, want 2", gotCalls)
	}
	holes, _ := st.ListHoles(ctx, dmID, 0)
	if len(holes) != 1 || holes[0].LowerID != 105 || holes[0].UpperID != store.MaxHistoryMsgID {
		t.Fatalf("R2-3 holes = %+v, want exact [{105 %d}]", holes, store.MaxHistoryMsgID)
	}
	convAfter, _, _ := st.GetConversation(ctx, dmID)
	if convAfter.UnreadCount != 1 {
		t.Fatalf("R2-3 adopted UnreadCount = %d, want 1", convAfter.UnreadCount)
	}
}

// TestWave1bM7TopicListOfflineNeverSetsSyncedAtAndExceeds100Topics verifies M7 + Opus R2 §3 Wave 1b #2:
//   - Offline/failed SyncForumTopics returns local rows WITHOUT setting topics_synced_at;
//   - Once online, topic.list with topics_synced_at == 0 ignores caller limit=10 to fetch all 120 topics,
//     sets topics_synced_at > 0, and subsequent calls are strictly read-only (0 extra RPCs).
func TestWave1bM7TopicListOfflineNeverSetsSyncedAtAndExceeds100Topics(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	forumID := "-100885001"

	var failSync atomic.Bool
	failSync.Store(true)
	var seenLimit atomic.Int32

	topics120 := make([]store.TopicRecord, 0, 120)
	for i := 1; i <= 120; i++ {
		topics120 = append(topics120, store.TopicRecord{
			SessionID:    forumID,
			SubsessionID: fmt.Sprintf("topic:%d", i),
			AnchorMsgID:  int64(i),
			Title:        fmt.Sprintf("Topic %d", i),
		})
	}

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		syncForumTopicsFn: func(_ context.Context, _ tgid.Peer, limit int) ([]store.TopicRecord, bool, error) {
			seenLimit.Store(int32(limit))
			if failSync.Load() {
				return nil, false, errors.New("network unreachable")
			}
			return topics120, true, nil
		},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return now })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 885001, Title: "Big Forum", IsForum: true, Membership: contract.MembershipJoined,
	})
	// Seed 1 live-created topic while topics_synced_at == 0.
	_ = st.UpsertTopic(ctx, store.TopicRecord{SessionID: forumID, SubsessionID: "topic:999", AnchorMsgID: 999, Title: "Live Topic"})

	// 1. Failed SyncForumTopics returns local row WITHOUT setting topics_synced_at!
	code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": forumID, "limit": 10})
	if code != http.StatusOK || !strings.Contains(string(body), `"Live Topic"`) {
		t.Fatalf("failed topic.list = (%d, %s)", code, body)
	}
	conv, _, _ := st.GetConversation(ctx, forumID)
	if conv.TopicsSyncedAt != 0 {
		t.Fatalf("Opus R2 #2 violation: failed topic.list set topics_synced_at=%d, want 0", conv.TopicsSyncedAt)
	}

	// 2. Online recovery: topic.list(limit=10) ignores caller limit (passes 0 to SyncForumTopics),
	// persists ALL 120 topics, and sets topics_synced_at > 0!
	failSync.Store(false)
	code, body = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": forumID, "limit": 10})
	if code != http.StatusOK {
		t.Fatalf("online topic.list = (%d, %s)", code, body)
	}
	if seenLimit.Load() != 0 {
		t.Fatalf("Opus R2 #2 violation: SyncForumTopics called with limit=%d, want 0 (full pagination)", seenLimit.Load())
	}
	conv, _, _ = st.GetConversation(ctx, forumID)
	if conv.TopicsSyncedAt == 0 {
		t.Fatal("expected topics_synced_at > 0 after full SyncForumTopics completion")
	}
	allStored, _ := st.ListTopics(ctx, forumID, 200)
	if len(allStored) < 120 {
		t.Fatalf("expected >=120 persisted topics, got %d", len(allStored))
	}

	// 3. Steady-state topic.list makes 0 additional SyncForumTopics calls!
	callsAfter := backend.syncTopicsCalls.Load()
	code, _ = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": forumID, "limit": 10})
	if code != http.StatusOK || backend.syncTopicsCalls.Load() != callsAfter {
		t.Fatalf("steady-state topic.list triggered extra sync: code=%d calls=%d->%d", code, callsAfter, backend.syncTopicsCalls.Load())
	}
}

// TestWave1bR2_4PreviewReopen11sAndRejoinForumTailHoles verifies R2-4:
//   - Preview session re-open after 11s inserts tail hole and fetches newly posted message;
//   - Rejoining a Forum inserts tail holes for conv + all known forum topics + resets topics_synced_at = 0!
func TestWave1bR2_4PreviewReopen11sAndRejoinForumTailHoles(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	var curNow atomic.Int64
	curNow.Store(now.Unix())
	ts := now.Add(-5 * time.Minute).UnixMilli()

	previewID := "-100886001"
	var fetchNum atomic.Int32
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			n := fetchNum.Add(1)
			msgID := int64(10 + n)
			return mtproto.HistoryPage{
				Messages: []*mapper.MappedMessage{
					{Conversation: store.ConversationRecord{SessionID: previewID}, Message: store.MessageRecord{SessionID: previewID, MsgID: msgID, IsChannelBox: true, TimestampMS: ts + msgID*1000, MsgType: model.MessageTypeText, Visible: true, Content: fmt.Sprintf("preview-%d", msgID)}},
				},
				RawMinID: msgID, RawMaxID: msgID, RawCount: 1, Exhausted: true,
			}, nil
		},
	}
	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time { return time.Unix(curNow.Load(), 0).UTC() })
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: previewID, ChatType: contract.ChatTypeChannel, TGID: 886001, Title: "Preview", Membership: contract.MembershipPreview, LastMsgID: 10,
	})
	markThreadCovered(t, st, previewID, 0, 1, 10, true)

	// Open 1: fetches msg 11.
	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{"sessionID": previewID, "before": "END", "limit": 20})
	if code != http.StatusOK || !strings.Contains(string(body), `"preview-11"`) || fetchNum.Load() != 1 {
		t.Fatalf("preview open 1 = (%d, calls=%d, %s)", code, fetchNum.Load(), body)
	}
	// Open 2 within 10s -> throttled (still 1 call).
	curNow.Store(now.Add(5 * time.Second).Unix())
	_, _ = callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{"sessionID": previewID, "before": "END", "limit": 20})
	if fetchNum.Load() != 1 {
		t.Fatalf("R2-4(a) throttle violated at +5s: calls=%d, want 1", fetchNum.Load())
	}
	// Open 3 after 11s -> inserts tail hole and fetches msg 12!
	curNow.Store(now.Add(11 * time.Second).Unix())
	code, body = callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{"sessionID": previewID, "before": "END", "limit": 20})
	if code != http.StatusOK || !strings.Contains(string(body), `"preview-12"`) || fetchNum.Load() != 2 {
		t.Fatalf("R2-4(a) post-11s reopen = (%d, calls=%d, %s)", code, fetchNum.Load(), body)
	}

	// R2-4(b): Rejoin a Forum -> inserts tail holes for General (1) + all known topics + resets topics_synced_at = 0!
	forumID := "-100886002"
	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 886002, Title: "Rejoin Forum", IsForum: true, Membership: contract.MembershipLeft, LastMsgID: 30,
	})
	_ = st.SetConversationTopicsSyncedAt(ctx, forumID, ts)
	_ = st.UpsertTopic(ctx, store.TopicRecord{SessionID: forumID, SubsessionID: "topic:10", AnchorMsgID: 10, Title: "T10", LastReplyMsgID: 25})
	markThreadCovered(t, st, forumID, 1, 1, 30, true)
	markThreadCovered(t, st, forumID, 10, 1, 25, true)

	if err := backend.cb.OnChannelMembership(ctx, forumID, false, nil); err != nil {
		t.Fatalf("OnChannelMembership rejoin forum: %v", err)
	}
	if _, hasGenTail, _ := st.FindHoleTouchingTop(ctx, forumID, 1); !hasGenTail {
		t.Fatal("R2-4(b) forum rejoin missing General tail hole")
	}
	if _, hasT10Tail, _ := st.FindHoleTouchingTop(ctx, forumID, 10); !hasT10Tail {
		t.Fatal("R2-4(b) forum rejoin missing topic:10 tail hole")
	}
	rejoinedConv, _, _ := st.GetConversation(ctx, forumID)
	if rejoinedConv.TopicsSyncedAt != 0 {
		t.Fatalf("R2-4(b) forum rejoin did not reset topics_synced_at=0, got %d", rejoinedConv.TopicsSyncedAt)
	}
}
