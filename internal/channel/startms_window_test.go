package channel_test

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibeidle/morning/pkg/channel/model"

	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// TestStartMSOutOfWindowStopsWithoutCrawlingHistory reproduces the production incident where
// a 7-day window [StartMS, EndMS] with 200 in-window messages above 1,000 older (< StartMS)
// messages behind a history hole caused infinite empty-page pagination crawling ancient history.
func TestStartMSOutOfWindowStopsWithoutCrawlingHistory(t *testing.T) {
	t.Parallel()

	type synthMsg struct {
		id   int64
		tsMS int64
	}

	buildTimeline := func() (startTime, endTime time.Time, serverMsgs []synthMsg) {
		endTime = time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
		startTime = endTime.Add(-7 * 24 * time.Hour)

		// IDs 1..1000: strictly older than StartMS (spanning ~10 days prior to StartMS).
		// IDs 1001..1200: inside [StartMS, EndMS).
		serverMsgs = make([]synthMsg, 0, 1200)
		oldBase := startTime.Add(-10 * 24 * time.Hour)
		for id := int64(1); id <= 1000; id++ {
			ts := oldBase.Add(time.Duration(id) * 10 * time.Minute)
			if !ts.Before(startTime) {
				ts = startTime.Add(-time.Duration(1001-id) * time.Second)
			}
			serverMsgs = append(serverMsgs, synthMsg{id: id, tsMS: ts.UnixMilli()})
		}
		for id := int64(1001); id <= 1200; id++ {
			ts := startTime.Add(time.Duration(id-1000) * 30 * time.Minute)
			serverMsgs = append(serverMsgs, synthMsg{id: id, tsMS: ts.UnixMilli()})
		}
		return startTime, endTime, serverMsgs
	}

	makeBackend := func(sid string, tgID int64, serverMsgs []synthMsg, rpcCalls *atomic.Int32) *fakeUserBackend {
		return &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, offsetID int, limit int) (mtproto.HistoryPage, error) {
				rpcCalls.Add(1)
				if limit <= 0 || limit > 100 {
					limit = 100
				}
				hi := len(serverMsgs)
				if offsetID > 0 {
					lo := 0
					for lo < hi {
						mid := (lo + hi) / 2
						if serverMsgs[mid].id < int64(offsetID) {
							lo = mid + 1
						} else {
							hi = mid
						}
					}
				}
				lo := max(0, hi-limit)
				slice := serverMsgs[lo:hi]
				out := make([]*mapper.MappedMessage, 0, len(slice))
				for i := len(slice) - 1; i >= 0; i-- {
					sm := slice[i]
					out = append(out, &mapper.MappedMessage{
						Conversation: store.ConversationRecord{SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: tgID},
						Message: store.MessageRecord{
							SessionID:    sid,
							MsgID:        sm.id,
							IsChannelBox: true,
							SenderID:     "20001",
							SenderName:   "Bob",
							TimestampMS:  sm.tsMS,
							MsgType:      model.MessageTypeText,
							Visible:      true,
							Content:      fmt.Sprintf("msg-%d", sm.id),
							MediaJSON:    "[]",
							MentionsJSON: "[]",
							PayloadJSON:  "{}",
						},
					})
				}
				var rawMin, rawMax int64
				if len(out) > 0 {
					rawMax = out[0].Message.MsgID
					rawMin = out[len(out)-1].Message.MsgID
				}
				return mtproto.HistoryPage{
					Messages:   out,
					RawMinID:   rawMin,
					RawMaxID:   rawMax,
					RawCount:   len(out),
					Exhausted:  len(out) < limit || lo == 0,
					IsNonSlice: len(out) == 0 && offsetID == 0,
				}, nil
			},
		}
	}

	t.Run("Page1ReturnsWindowThenOlderPageCrossesStartMSAndTerminates", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const sid = "-1000000888001"
		startTime, endTime, serverMsgs := buildTimeline()

		var rpcCalls atomic.Int32
		backend := makeBackend(sid, 888001, serverMsgs, &rpcCalls)
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time {
			return endTime.Add(1 * time.Hour)
		})
		if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID:  sid,
			ChatType:   contract.ChatTypeSupergroup,
			TGID:       888001,
			Title:      "StartMS Boundary Group",
			Membership: contract.MembershipJoined,
			LastMsgID:  1200,
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// Limit 200 matches all 200 in-window messages on page 1, leaving hole [1, 1000] below so
		// page 1 returns HasMoreBefore=true, BeforeCursor=1001. Page 2 probes [1, 1000], fetches
		// 901..1000 (< StartMS), and MUST terminate immediately with HasMoreBefore=false, BeforeCursor="".
		cursor := "END"
		seenIDs := make(map[int64]bool, 200)
		var pages int
		var reachedEnd bool

		for step := 0; step < 15; step++ {
			code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
				"sessionID": sid,
				"start":     startTime.Format(time.RFC3339),
				"end":       endTime.Format(time.RFC3339),
				"before":    cursor,
				"limit":     200,
			})
			if code != http.StatusOK {
				t.Fatalf("page %d message.list = (%d, %s)", step, code, body)
			}
			var resp struct {
				Data model.MessagePage `json:"data"`
			}
			if err := json.Unmarshal(body, &resp); err != nil {
				t.Fatalf("page %d unmarshal: %v", step, err)
			}
			page := resp.Data
			pages++
			for _, it := range page.Items {
				id, _ := strconv.ParseInt(it.ID, 10, 64)
				if id < 1001 || id > 1200 {
					t.Fatalf("page %d returned out-of-window msg %d", step, id)
				}
				if seenIDs[id] {
					t.Fatalf("page %d duplicate msg %d", step, id)
				}
				seenIDs[id] = true
			}
			if !page.Pagination.HasMoreBefore {
				if page.Pagination.BeforeCursor != "" {
					t.Fatalf("terminal page %d has HasMoreBefore=false but non-empty BeforeCursor=%q", step, page.Pagination.BeforeCursor)
				}
				reachedEnd = true
				break
			}
			if page.Pagination.BeforeCursor == "" {
				t.Fatalf("page %d HasMoreBefore=true with empty BeforeCursor", step)
			}
			cursor = page.Pagination.BeforeCursor
		}

		if !reachedEnd {
			t.Fatalf("pagination did not terminate within 15 pages (rpcCalls=%d)", rpcCalls.Load())
		}
		if pages > 3 {
			t.Fatalf("expected <= 3 total pages, got %d (rpcCalls=%d)", pages, rpcCalls.Load())
		}
		if len(seenIDs) != 200 {
			t.Fatalf("collected %d in-window messages, want 200", len(seenIDs))
		}
		if calls := rpcCalls.Load(); calls > 4 {
			t.Fatalf("expected <= 4 FetchHistory RPCs, got %d (crawled past StartMS!)", calls)
		}

		// Verify ancient out-of-window messages (1..900) were NOT pulled into local SQLite.
		for _, oldID := range []int64{1, 500, 900} {
			if _, ok, err := st.GetMessage(ctx, sid, oldID); err != nil {
				t.Fatalf("GetMessage(%d): %v", oldID, err)
			} else if ok {
				t.Fatalf("out-of-window old message %d should NOT have been backfilled into local store", oldID)
			}
		}

		// Re-opening the same 7-day window with limit=500 (> 200) MUST NOT issue any extra RPC
		// into the remaining hole [1, 900] because messages 901..1000 already prove < StartMS.
		callsBeforeRefresh := rpcCalls.Load()
		code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
			"sessionID": sid,
			"start":     startTime.Format(time.RFC3339),
			"end":       endTime.Format(time.RFC3339),
			"before":    "END",
			"limit":     500,
		})
		if code != http.StatusOK {
			t.Fatalf("refresh message.list = (%d, %s)", code, body)
		}
		var refreshResp struct {
			Data model.MessagePage `json:"data"`
		}
		if err := json.Unmarshal(body, &refreshResp); err != nil {
			t.Fatalf("refresh unmarshal: %v", err)
		}
		if len(refreshResp.Data.Items) != 200 {
			t.Fatalf("refresh items = %d, want 200", len(refreshResp.Data.Items))
		}
		if refreshResp.Data.Pagination.HasMoreBefore || refreshResp.Data.Pagination.BeforeCursor != "" {
			t.Fatalf("refresh pagination = %+v, want HasMoreBefore=false and empty BeforeCursor", refreshResp.Data.Pagination)
		}
		if gotDelta := rpcCalls.Load() - callsBeforeRefresh; gotDelta != 0 {
			t.Fatalf("refresh issued %d redundant FetchHistory RPCs into < StartMS hole, want 0", gotDelta)
		}
	})

	t.Run("ColdLimit500StopsAfterCrossingStartMS", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const sid = "-1000000888002"
		startTime, endTime, serverMsgs := buildTimeline()

		var rpcCalls atomic.Int32
		backend := makeBackend(sid, 888002, serverMsgs, &rpcCalls)
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time {
			return endTime.Add(1 * time.Hour)
		})
		if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID:  sid,
			ChatType:   contract.ChatTypeSupergroup,
			TGID:       888002,
			Title:      "Cold Limit 500 Group",
			Membership: contract.MembershipJoined,
			LastMsgID:  1200,
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
			"sessionID": sid,
			"start":     startTime.Format(time.RFC3339),
			"end":       endTime.Format(time.RFC3339),
			"before":    "END",
			"limit":     500,
		})
		if code != http.StatusOK {
			t.Fatalf("message.list = (%d, %s)", code, body)
		}
		var resp struct {
			Data model.MessagePage `json:"data"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(resp.Data.Items) != 200 {
			t.Fatalf("items = %d, want 200", len(resp.Data.Items))
		}
		if resp.Data.Pagination.HasMoreBefore || resp.Data.Pagination.BeforeCursor != "" {
			t.Fatalf("pagination = %+v, want HasMoreBefore=false and empty BeforeCursor", resp.Data.Pagination)
		}
		if calls := rpcCalls.Load(); calls != 3 {
			t.Fatalf("rpcCalls = %d, want 3 (1101..1200, 1001..1100, 901..1000)", calls)
		}
		if _, ok, _ := st.GetMessage(ctx, sid, 900); ok {
			t.Fatalf("msg 900 should NOT have been fetched")
		}
	})

	t.Run("OlderCursorIntoHoleAlreadyPastStartMSDoesZeroRPC", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const sid = "-1000000888003"
		startTime, endTime, serverMsgs := buildTimeline()

		var rpcCalls atomic.Int32
		backend := makeBackend(sid, 888003, serverMsgs, &rpcCalls)
		st, svc, _ := setupPR2bHarness(t, backend, func() time.Time {
			return endTime.Add(1 * time.Hour)
		})
		if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID:  sid,
			ChatType:   contract.ChatTypeSupergroup,
			TGID:       888003,
			Title:      "InsideHole StartMS Guard Group",
			Membership: contract.MembershipJoined,
			LastMsgID:  1200,
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}
		if err := st.EnsureThreadInitialized(ctx, sid, 0, true); err != nil {
			t.Fatalf("EnsureThreadInitialized: %v", err)
		}

		// Seed local messages 901..1200 and punch [901, MaxHistoryMsgID], leaving hole [1, 900].
		msgs := make([]store.MessageRecord, 0, 300)
		for _, sm := range serverMsgs[900:] {
			msgs = append(msgs, store.MessageRecord{
				SessionID:    sid,
				MsgID:        sm.id,
				IsChannelBox: true,
				SenderID:     "20001",
				SenderName:   "Bob",
				TimestampMS:  sm.tsMS,
				MsgType:      model.MessageTypeText,
				Visible:      true,
				Content:      fmt.Sprintf("msg-%d", sm.id),
				MediaJSON:    "[]",
				MentionsJSON: "[]",
				PayloadJSON:  "{}",
			})
		}
		preGen, err := st.GetThreadHoleGen(ctx, sid, 0, true)
		if err != nil {
			t.Fatalf("GetThreadHoleGen: %v", err)
		}
		if _, err := st.CommitHoleFill(ctx, store.HoleFillCommit{
			SessionID:     sid,
			ThreadID:      0,
			IsUser:        true,
			PreGen:        preGen,
			Messages:      msgs,
			PunchLower:    901,
			PunchUpper:    store.MaxHistoryMsgID,
			FallbackUpper: 1200,
		}); err != nil {
			t.Fatalf("CommitHoleFill: %v", err)
		}

		// Directly query ReadMessageWindow(older, anchor=1001) with blockingHole [1, 900]
		// below < StartMS messages 901..1000, AND anchor=901 landing directly inside hole [1, 900].
		for _, anchorID := range []int64{1001, 901} {
			win, err := svc.ReadMessageWindow(ctx, tgchannel.WindowQuery{
				SessionID:   sid,
				ThreadID:    0,
				Direction:   "older",
				AnchorID:    anchorID,
				Limit:       100,
				AllowRemote: true,
				Filters: store.MessageWindowFilter{
					StartMS: startTime.UnixMilli(),
					EndMS:   endTime.UnixMilli(),
				},
			})
			if err != nil {
				t.Fatalf("ReadMessageWindow(older, anchor=%d): %v", anchorID, err)
			}
			if len(win.Items) != 0 || win.HasOlder || win.FallbackOlderCursor != nil || win.StepOlderCursor != nil {
				t.Fatalf("anchor=%d unexpected window result = %+v, want empty with HasOlder=false and nil cursors", anchorID, win)
			}
		}
		if calls := rpcCalls.Load(); calls != 0 {
			t.Fatalf("expected 0 FetchHistory RPCs when hole [1, 900] is already past StartMS, got %d", calls)
		}
	})
}

// TestStartMSDeletedTombstoneEmptyPageStillAdvances verifies that an all-deleted 100-message
// gap inside [StartMS, EndMS) does NOT prematurely stop reverse pagination, and all in-window
// visible messages above and below the deleted gap are returned before terminating cleanly.
func TestStartMSDeletedTombstoneEmptyPageStillAdvances(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	const sid = "-1000000888010"
	endTime := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-7 * 24 * time.Hour)

	// Server layout:
	//   - IDs 1..100:   older than StartMS (visible, out of window)
	//   - IDs 101..200: in-window [StartMS, EndMS) (100 visible messages)
	//   - IDs 201..300: in-window [StartMS, EndMS) (100 DELETED messages -> empty page!)
	//   - IDs 301..400: in-window [StartMS, EndMS) (100 visible messages)
	msgTimestampMS := func(id int64) int64 {
		if id <= 100 {
			return startTime.Add(-time.Duration(101-id) * time.Minute).UnixMilli()
		}
		return startTime.Add(time.Duration(id-100) * 10 * time.Minute).UnixMilli()
	}

	var rpcCalls atomic.Int32
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, offsetID int, limit int) (mtproto.HistoryPage, error) {
			rpcCalls.Add(1)
			if limit <= 0 || limit > 100 {
				limit = 100
			}
			upper := int64(400)
			if offsetID > 0 && int64(offsetID-1) < upper {
				upper = int64(offsetID - 1)
			}
			if upper < 1 {
				return mtproto.HistoryPage{Exhausted: true}, nil
			}
			lower := max(int64(1), upper-int64(limit)+1)
			out := make([]*mapper.MappedMessage, 0, upper-lower+1)
			for id := upper; id >= lower; id-- {
				isDel := id >= 201 && id <= 300
				out = append(out, &mapper.MappedMessage{
					Conversation: store.ConversationRecord{SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 888010},
					Message: store.MessageRecord{
						SessionID:    sid,
						MsgID:        id,
						IsChannelBox: true,
						SenderID:     "20001",
						SenderName:   "Bob",
						TimestampMS:  msgTimestampMS(id),
						MsgType:      model.MessageTypeText,
						Visible:      !isDel,
						IsDeleted:    isDel,
						Content:      fmt.Sprintf("msg-%d", id),
						MediaJSON:    "[]",
						MentionsJSON: "[]",
						PayloadJSON:  "{}",
					},
				})
			}
			return mtproto.HistoryPage{
				Messages:  out,
				RawMinID:  lower,
				RawMaxID:  upper,
				RawCount:  len(out),
				Exhausted: lower == 1,
			}, nil
		},
	}

	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time {
		return endTime.Add(1 * time.Hour)
	})
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  sid,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       888010,
		Title:      "In-Window Deleted Gap Group",
		Membership: contract.MembershipJoined,
		LastMsgID:  400,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	t.Run("SingleStepReadMessageWindowKeepsFallbackOlderCursorOnTombstones", func(t *testing.T) {
		// Step 1: Fetch latest 100 (301..400).
		w1, err := svc.ReadMessageWindow(ctx, tgchannel.WindowQuery{
			SessionID:   sid,
			ThreadID:    0,
			Direction:   "latest",
			Limit:       100,
			AllowRemote: true,
			Filters: store.MessageWindowFilter{
				StartMS: startTime.UnixMilli(),
				EndMS:   endTime.UnixMilli(),
			},
		})
		if err != nil {
			t.Fatalf("ReadMessageWindow(latest): %v", err)
		}
		if len(w1.Items) != 100 || !w1.HasOlder {
			t.Fatalf("w1 = (len=%d, HasOlder=%v), want (100, true)", len(w1.Items), w1.HasOlder)
		}

		// Step 2: Single ReadMessageWindow(older, anchor=301) fills 201..300 (all deleted tombstones).
		// Because all visible messages above hole [1, 200] are >= StartMS, HasOlder MUST stay true
		// and FallbackOlderCursor MUST advance to 201!
		w2, err := svc.ReadMessageWindow(ctx, tgchannel.WindowQuery{
			SessionID:   sid,
			ThreadID:    0,
			Direction:   "older",
			AnchorID:    301,
			Limit:       100,
			AllowRemote: true,
			Filters: store.MessageWindowFilter{
				StartMS: startTime.UnixMilli(),
				EndMS:   endTime.UnixMilli(),
			},
		})
		if err != nil {
			t.Fatalf("ReadMessageWindow(older, 301): %v", err)
		}
		if len(w2.Items) != 0 {
			t.Fatalf("w2 len = %d, want 0 (all-deleted tombstone page)", len(w2.Items))
		}
		if !w2.HasOlder || w2.FallbackOlderCursor == nil || *w2.FallbackOlderCursor != 201 {
			t.Fatalf("w2 = (HasOlder=%v, FallbackOlderCursor=%v), want (true, 201)", w2.HasOlder, w2.FallbackOlderCursor)
		}
	})

	t.Run("HandleMessageListReversePaginationReadsAll200InWindowMessages", func(t *testing.T) {
		cursor := "END"
		seen := make(map[int64]bool, 200)
		var reachedEnd bool

		for step := 0; step < 10; step++ {
			code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
				"sessionID": sid,
				"start":     startTime.Format(time.RFC3339),
				"end":       endTime.Format(time.RFC3339),
				"before":    cursor,
				"limit":     100,
			})
			if code != http.StatusOK {
				t.Fatalf("step %d message.list = (%d, %s)", step, code, body)
			}
			var resp struct {
				Data model.MessagePage `json:"data"`
			}
			if err := json.Unmarshal(body, &resp); err != nil {
				t.Fatalf("step %d unmarshal: %v", step, err)
			}
			page := resp.Data
			for _, it := range page.Items {
				id, _ := strconv.ParseInt(it.ID, 10, 64)
				if seen[id] {
					t.Fatalf("step %d duplicate msg %d", step, id)
				}
				seen[id] = true
			}
			if !page.Pagination.HasMoreBefore {
				if page.Pagination.BeforeCursor != "" {
					t.Fatalf("terminal page has non-empty BeforeCursor=%q", page.Pagination.BeforeCursor)
				}
				reachedEnd = true
				break
			}
			if page.Pagination.BeforeCursor == "" {
				t.Fatalf("step %d HasMoreBefore=true with empty BeforeCursor", step)
			}
			cursor = page.Pagination.BeforeCursor
		}

		if !reachedEnd {
			t.Fatalf("reverse pagination did not reach HasMoreBefore=false")
		}
		if len(seen) != 200 {
			t.Fatalf("collected %d in-window messages across deleted gap, want 200", len(seen))
		}
		for id := int64(101); id <= 200; id++ {
			if !seen[id] {
				t.Fatalf("missing lower in-window msg %d after deleted gap", id)
			}
		}
		for id := int64(301); id <= 400; id++ {
			if !seen[id] {
				t.Fatalf("missing upper in-window msg %d", id)
			}
		}
	})
}

// TestHistoryWindowMessageEstimateStartMSSameSecondBoundary verifies handleMessageEstimate uses
// strict oldestTS < targetStartMS (not <=) so same-second messages inside an older hole are not dropped.
func TestHistoryWindowMessageEstimateStartMSSameSecondBoundary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const sid = "-1000000888020"

	targetStart := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	endTime := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)

	// Server has:
	//   - IDs 1..90:   targetStart - 10s (strictly before targetStart)
	//   - IDs 91..100: EXACTLY targetStart (10 same-second messages sitting inside hole [1, 100]!)
	//   - IDs 101..200: already locally cached, starting at EXACTLY targetStart (101 at targetStart, 102..200 later)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, offsetID int, limit int) (mtproto.HistoryPage, error) {
			if limit <= 0 || limit > 100 {
				limit = 100
			}
			upper := int64(200)
			if offsetID > 0 && int64(offsetID-1) < upper {
				upper = int64(offsetID - 1)
			}
			if upper < 1 {
				return mtproto.HistoryPage{Exhausted: true}, nil
			}
			lower := max(int64(1), upper-int64(limit)+1)
			out := make([]*mapper.MappedMessage, 0, upper-lower+1)
			for id := upper; id >= lower; id-- {
				ts := targetStart
				if id <= 90 {
					ts = targetStart.Add(-10 * time.Second)
				} else if id >= 102 {
					ts = targetStart.Add(time.Duration(id-101) * time.Minute)
				}
				out = append(out, &mapper.MappedMessage{
					Conversation: store.ConversationRecord{SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 888020},
					Message: store.MessageRecord{
						SessionID:    sid,
						MsgID:        id,
						IsChannelBox: true,
						SenderID:     "20001",
						SenderName:   "Bob",
						TimestampMS:  ts.UnixMilli(),
						MsgType:      model.MessageTypeText,
						Visible:      true,
						Content:      fmt.Sprintf("msg-%d", id),
						MediaJSON:    "[]",
						MentionsJSON: "[]",
						PayloadJSON:  "{}",
					},
				})
			}
			return mtproto.HistoryPage{
				Messages:  out,
				RawMinID:  lower,
				RawMaxID:  upper,
				RawCount:  len(out),
				Exhausted: lower == 1,
			}, nil
		},
	}

	st, svc, _ := setupPR2bHarness(t, backend, func() time.Time {
		return endTime.Add(1 * time.Hour)
	})
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  sid,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       888020,
		Title:      "Estimate Same-Second Boundary",
		Membership: contract.MembershipJoined,
		LastMsgID:  200,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := st.EnsureThreadInitialized(ctx, sid, 0, true); err != nil {
		t.Fatalf("EnsureThreadInitialized: %v", err)
	}

	// Pre-populate 101..200 with msg 101 at exact targetStart, leaving hole [1, 100].
	cached := make([]store.MessageRecord, 0, 100)
	for id := int64(101); id <= 200; id++ {
		ts := targetStart
		if id >= 102 {
			ts = targetStart.Add(time.Duration(id-101) * time.Minute)
		}
		cached = append(cached, store.MessageRecord{
			SessionID:    sid,
			MsgID:        id,
			IsChannelBox: true,
			SenderID:     "20001",
			SenderName:   "Bob",
			TimestampMS:  ts.UnixMilli(),
			MsgType:      model.MessageTypeText,
			Visible:      true,
			Content:      fmt.Sprintf("msg-%d", id),
			MediaJSON:    "[]",
			MentionsJSON: "[]",
			PayloadJSON:  "{}",
		})
	}
	preGen, err := st.GetThreadHoleGen(ctx, sid, 0, true)
	if err != nil {
		t.Fatalf("GetThreadHoleGen: %v", err)
	}
	if _, err := st.CommitHoleFill(ctx, store.HoleFillCommit{
		SessionID:     sid,
		ThreadID:      0,
		IsUser:        true,
		PreGen:        preGen,
		Messages:      cached,
		PunchLower:    101,
		PunchUpper:    store.MaxHistoryMsgID,
		FallbackUpper: 200,
	}); err != nil {
		t.Fatalf("CommitHoleFill: %v", err)
	}

	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageEstimate, map[string]any{
		"sessionID": sid,
		"start":     targetStart.Format(time.RFC3339),
		"end":       endTime.Format(time.RFC3339),
		"g":         "day",
	})
	if code != http.StatusOK {
		t.Fatalf("message.estimate = (%d, %s)", code, body)
	}
	var resp struct {
		Data model.MessageEstimate `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("unmarshal estimate: %v", err)
	}
	if resp.Data.Total.Messages != 110 {
		t.Fatalf("Total.Messages = %d, want 110 (100 cached + 10 same-second messages inside hole [1, 100])", resp.Data.Total.Messages)
	}
}

// TestStartMSConcurrentTombstoneBackfillPreservesInWindowSnapshot reproduces M1:
// Request A finishes ReadMessageWindow across an all-deleted tombstone page (201..300) and
// pauses before readFilteredWindowWithBudget inspects the remaining hole [1..200].
// Concurrently, Request B with the same cursor backfills 101..200 (containing 101..149 < StartMS,
// 150..160 == StartMS, and 161..200 in-window) shrinking the hole to [1..100].
// When Request A resumes and observes oldestTS < StartMS above [1..100], it MUST re-read a fresh
// local snapshot instead of returning its stale empty win with HasOlder=false, so BOTH Request A
// and Request B return all 51 in-window messages (150..200) and terminate cleanly.
func TestStartMSConcurrentTombstoneBackfillPreservesInWindowSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const sid = "-1000000888030"

	endTime := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	startTime := endTime.Add(-7 * 24 * time.Hour)

	// Server layout:
	//   - IDs 1..149:   strictly older than StartMS
	//   - IDs 150..160: exact StartMS (11 same-second boundary messages)
	//   - IDs 161..200: in-window (40 visible messages) -> 150..200 = 51 in-window messages
	//   - IDs 201..300: in-window DELETED tombstones (100 deleted messages -> empty page)
	//   - IDs 301..400: in-window (100 visible messages)
	msgTimestampMS := func(id int64) int64 {
		switch {
		case id <= 149:
			return startTime.Add(-time.Duration(150-id) * time.Minute).UnixMilli()
		case id <= 160:
			return startTime.UnixMilli()
		default:
			return startTime.Add(time.Duration(id-160) * 10 * time.Minute).UnixMilli()
		}
	}

	var fetchedTombstones atomic.Bool
	var pausedReqA atomic.Bool
	reqAPaused := make(chan struct{})
	resumeReqA := make(chan struct{})

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, offsetID int, limit int) (mtproto.HistoryPage, error) {
			if limit <= 0 || limit > 100 {
				limit = 100
			}
			upper := int64(400)
			if offsetID > 0 && int64(offsetID-1) < upper {
				upper = int64(offsetID - 1)
			}
			if upper < 1 {
				return mtproto.HistoryPage{Exhausted: true}, nil
			}
			lower := max(int64(1), upper-int64(limit)+1)
			out := make([]*mapper.MappedMessage, 0, upper-lower+1)
			for id := upper; id >= lower; id-- {
				isDel := id >= 201 && id <= 300
				out = append(out, &mapper.MappedMessage{
					Conversation: store.ConversationRecord{SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 888030},
					Message: store.MessageRecord{
						SessionID:    sid,
						MsgID:        id,
						IsChannelBox: true,
						SenderID:     "20001",
						SenderName:   "Bob",
						TimestampMS:  msgTimestampMS(id),
						MsgType:      model.MessageTypeText,
						Visible:      !isDel,
						IsDeleted:    isDel,
						Content:      fmt.Sprintf("msg-%d", id),
						MediaJSON:    "[]",
						MentionsJSON: "[]",
						PayloadJSON:  "{}",
					},
				})
			}
			if offsetID == 301 {
				fetchedTombstones.Store(true)
			}
			return mtproto.HistoryPage{
				Messages:  out,
				RawMinID:  lower,
				RawMaxID:  upper,
				RawCount:  len(out),
				Exhausted: lower == 1,
			}, nil
		},
	}

	nowFn := func() time.Time {
		if fetchedTombstones.Load() && pausedReqA.CompareAndSwap(false, true) {
			close(reqAPaused)
			<-resumeReqA
		}
		return endTime.Add(1 * time.Hour)
	}

	st, svc, _ := setupPR2bHarness(t, backend, nowFn)
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  sid,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       888030,
		Title:      "Concurrent Tombstone Snapshot Group",
		Membership: contract.MembershipJoined,
		LastMsgID:  400,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	// Page 1: Before:"END" limit=100 returns 301..400 and cursor(301), leaving hole [1..300].
	code1, body1 := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sid,
		"start":     startTime.Format(time.RFC3339),
		"end":       endTime.Format(time.RFC3339),
		"before":    "END",
		"limit":     100,
	})
	if code1 != http.StatusOK {
		t.Fatalf("page 1 message.list = (%d, %s)", code1, body1)
	}
	var resp1 struct {
		Data model.MessagePage `json:"data"`
	}
	if err := json.Unmarshal(body1, &resp1); err != nil {
		t.Fatalf("page 1 unmarshal: %v", err)
	}
	if len(resp1.Data.Items) != 100 || !resp1.Data.Pagination.HasMoreBefore || resp1.Data.Pagination.BeforeCursor == "" {
		t.Fatalf("unexpected page 1: len=%d pag=%+v", len(resp1.Data.Items), resp1.Data.Pagination)
	}
	sharedCursor := resp1.Data.Pagination.BeforeCursor

	type callResult struct {
		code int
		body []byte
	}
	reqADone := make(chan callResult, 1)
	go func() {
		c, b := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
			"sessionID": sid,
			"start":     startTime.Format(time.RFC3339),
			"end":       endTime.Format(time.RFC3339),
			"before":    sharedCursor,
			"limit":     100,
		})
		reqADone <- callResult{code: c, body: b}
	}()

	// Wait until Request A has filled 201..300 tombstones and paused right before returning its
	// empty ReadMessageWindow snapshot to readFilteredWindowWithBudget.
	<-reqAPaused

	// Run Request B with the exact same cursor; B fills 101..200 (shrinking hole to [1..100])
	// and reads 150..200 cleanly.
	codeB, bodyB := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": sid,
		"start":     startTime.Format(time.RFC3339),
		"end":       endTime.Format(time.RFC3339),
		"before":    sharedCursor,
		"limit":     100,
	})

	// Resume Request A now that [101..200] is committed and hole is [1..100].
	close(resumeReqA)
	resA := <-reqADone

	assertPage := func(label string, code int, body []byte) {
		t.Helper()
		if code != http.StatusOK {
			t.Fatalf("%s message.list = (%d, %s)", label, code, body)
		}
		var resp struct {
			Data model.MessagePage `json:"data"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("%s unmarshal: %v", label, err)
		}
		page := resp.Data
		if len(page.Items) != 51 {
			t.Fatalf("%s items = %d, want 51 (IDs 150..200); pag=%+v", label, len(page.Items), page.Pagination)
		}
		for i, it := range page.Items {
			wantID := strconv.FormatInt(int64(150+i), 10)
			if it.ID != wantID {
				t.Fatalf("%s items[%d].ID = %q, want %q", label, i, it.ID, wantID)
			}
		}
		if page.Pagination.HasMoreBefore || page.Pagination.BeforeCursor != "" {
			t.Fatalf("%s pagination = %+v, want HasMoreBefore=false and empty BeforeCursor", label, page.Pagination)
		}
	}

	assertPage("RequestB", codeB, bodyB)
	assertPage("RequestA", resA.code, resA.body)

	// Confirm 1..100 were never crawled past StartMS.
	if _, ok, _ := st.GetMessage(ctx, sid, 100); ok {
		t.Fatalf("msg 100 (< StartMS) should NOT have been fetched")
	}
}
