package channel_test

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	morningchannel "github.com/vibeidle/morning/pkg/channel"
	channelhttp "github.com/vibeidle/morning/pkg/channel/http"
	"github.com/vibeidle/morning/pkg/channel/model"

	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

const (
	// Mirrors morning/internal/morning/service/channel/events.go:22-25.
	hostEventBatchRate  = 30.0
	hostEventBatchBurst = 30.0
)

// hostTokenBucket mirrors morning/internal/morning/service/channel/events.go:22-82
// (per-channel capacity 30, refill rate 30 req/s; over-limit batch rejected whole with HTTP 429).
type hostTokenBucket struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
	init   bool
}

func newHostTokenBucket(rate, burst float64) *hostTokenBucket {
	return &hostTokenBucket{
		rate:   rate,
		burst:  burst,
		tokens: burst,
	}
}

func (b *hostTokenBucket) allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.init {
		b.last = now
		b.init = true
	} else if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(b.burst, b.tokens+elapsed*b.rate)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func make10kMessageCreatedEvent(t *testing.T, seq int, baseTime time.Time) model.Event {
	t.Helper()
	msg := model.Message{
		ID:         strconv.Itoa(seq),
		SessionID:  "-1000000999001",
		SenderID:   "20001",
		SenderName: "Bob Lin",
		Time:       baseTime.Add(time.Duration(seq) * time.Millisecond),
		Type:       model.MessageTypeText,
		Content:    fmt.Sprintf("msg-%d", seq),
	}
	ev, err := morningchannel.MessageCreated(msg)
	if err != nil {
		t.Fatalf("morningchannel.MessageCreated(%d): %v", seq, err)
	}
	return ev
}

func extractDeliveredMessageIDAndType(t *testing.T, ev model.Event) (string, string) {
	t.Helper()
	var msg struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(ev.Data, &msg); err != nil {
		t.Fatalf("unmarshal event data: %v", err)
	}
	return msg.ID, msg.Type
}

// TestEventBatcher10kBurstZero429NoLoss verifies M7 / EventBatcher (351f8e8) against the exact
// morning host per-channel token bucket (capacity=30, refill=30 req/s, events.go:22-82) using
// real SDK MessageCreated payloads, default EventBatcher settings, and synctest virtual clock:
//  1. SustainedHighRate10kZero429: 10,000 events paced across bursts -> 0 HTTP 429s, 50 batches,
//     10,000/10,000 strict FIFO delivery, zero drops.
//  2. InstantaneousBurst10kBounded429Backoff: 10,000 events enqueued instantaneously (50 batches >
//     burst capacity 30) -> bounded backoff with zero 429 retry storm (rate429Hits <= 5),
//     10,000/10,000 strict FIFO delivery, zero drops.
func TestEventBatcher10kBurstZero429NoLoss(t *testing.T) {
	t.Parallel()
	baseTime := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	t.Run("SustainedHighRate10kZero429", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const (
				totalEvents = 10000
				burstCount  = 100
				burstSize   = 100
			)
			events := make([]model.Event, totalEvents)
			for i := 0; i < totalEvents; i++ {
				events[i] = make10kMessageCreatedEvent(t, i, baseTime)
			}

			limiter := newHostTokenBucket(hostEventBatchRate, hostEventBatchBurst)
			var (
				mu          sync.Mutex
				attempts    int
				delivered   []model.Event
				batchSizes  []int
				rate429Hits int
			)
			var overflowCount atomic.Int32

			// Zero-valued FlushWindow/MaxBatchSize/MaxPendingEvents/RetryInitial/RetryMax exercise production defaults.
			batcher := tgchannel.NewEventBatcher(tgchannel.EventBatcherOptions{
				Logger: zerolog.Nop(),
				OnOverflowResync: func(_ context.Context) {
					overflowCount.Add(1)
				},
				ReportFunc: func(_ context.Context, batch []model.Event) ([]model.EventResult, error) {
					mu.Lock()
					defer mu.Unlock()
					attempts++
					if !limiter.allow(time.Now()) {
						rate429Hits++
						return nil, &channelhttp.StatusError{Status: http.StatusTooManyRequests, Code: "common.rate_limited"}
					}
					batchSizes = append(batchSizes, len(batch))
					delivered = append(delivered, batch...)
					res := make([]model.EventResult, len(batch))
					for i := range res {
						res[i] = model.EventResult{Notification: "accepted"}
					}
					return res, nil
				},
			})
			defer batcher.Close()

			for b := 0; b < burstCount; b++ {
				start := b * burstSize
				batcher.Enqueue(events[start : start+burstSize]...)
				// 2 bursts of 100 coalesce into 1 batch of 200 every 50ms (~20 req/s < 30 req/s host bucket).
				time.Sleep(25 * time.Millisecond)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if err := batcher.Drain(ctx); err != nil {
				t.Fatalf("synctest Drain(10k sustained) failed: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			t.Logf("SustainedHighRate10kZero429: attempts=%d acceptedBatches=%d rate429Hits=%d delivered=%d",
				attempts, len(batchSizes), rate429Hits, len(delivered))
			if rate429Hits != 0 {
				t.Fatalf("rate429Hits = %d, want 0 (attempts=%d batches=%d)", rate429Hits, attempts, len(batchSizes))
			}
			if len(batchSizes) != 50 {
				t.Fatalf("acceptedBatches = %d, want 50", len(batchSizes))
			}
			if overflowCount.Load() != 0 {
				t.Fatalf("overflowCount = %d, want 0", overflowCount.Load())
			}
			if len(delivered) != totalEvents {
				t.Fatalf("delivered = %d, want %d", len(delivered), totalEvents)
			}
			for i, ev := range delivered {
				if ev.Type != "message.created" {
					t.Fatalf("delivered[%d].Type = %q, want message.created", i, ev.Type)
				}
				gotID, gotType := extractDeliveredMessageIDAndType(t, ev)
				wantID := strconv.Itoa(i)
				if gotID != wantID || gotType != model.MessageTypeText {
					t.Fatalf("delivered[%d] = (id=%q, type=%q), want (id=%q, type=%q)", i, gotID, gotType, wantID, model.MessageTypeText)
				}
			}
		})
	})

	t.Run("InstantaneousBurst10kBounded429Backoff", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const totalEvents = 10000
			events := make([]model.Event, totalEvents)
			for i := 0; i < totalEvents; i++ {
				events[i] = make10kMessageCreatedEvent(t, i, baseTime)
			}

			limiter := newHostTokenBucket(hostEventBatchRate, hostEventBatchBurst)
			var (
				mu          sync.Mutex
				attempts    int
				delivered   []model.Event
				batchSizes  []int
				rate429Hits int
			)
			var overflowCount atomic.Int32

			// Zero-valued FlushWindow/MaxBatchSize/MaxPendingEvents/RetryInitial/RetryMax exercise production defaults.
			batcher := tgchannel.NewEventBatcher(tgchannel.EventBatcherOptions{
				Logger: zerolog.Nop(),
				OnOverflowResync: func(_ context.Context) {
					overflowCount.Add(1)
				},
				ReportFunc: func(_ context.Context, batch []model.Event) ([]model.EventResult, error) {
					mu.Lock()
					defer mu.Unlock()
					attempts++
					if !limiter.allow(time.Now()) {
						rate429Hits++
						return nil, &channelhttp.StatusError{Status: http.StatusTooManyRequests, Code: "common.rate_limited"}
					}
					batchSizes = append(batchSizes, len(batch))
					delivered = append(delivered, batch...)
					res := make([]model.EventResult, len(batch))
					for i := range res {
						res[i] = model.EventResult{Notification: "accepted"}
					}
					return res, nil
				},
			})
			defer batcher.Close()

			// Enqueue all 10,000 events instantaneously (50 batches > host burst capacity 30).
			batcher.Enqueue(events...)

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if err := batcher.Drain(ctx); err != nil {
				t.Fatalf("synctest Drain(10k instantaneous burst) failed: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			t.Logf("InstantaneousBurst10kBounded429Backoff: attempts=%d acceptedBatches=%d rate429Hits=%d delivered=%d",
				attempts, len(batchSizes), rate429Hits, len(delivered))
			if len(batchSizes) != 50 {
				t.Fatalf("acceptedBatches = %d, want 50", len(batchSizes))
			}
			// 50 instantaneous batches exceed burst=30, so bounded backoff should produce a small handful of 429s (<= 5),
			// never a 429 retry storm.
			if rate429Hits == 0 || rate429Hits > 5 {
				t.Fatalf("rate429Hits = %d, want in [1, 5] (attempts=%d acceptedBatches=%d)", rate429Hits, attempts, len(batchSizes))
			}
			if attempts != len(batchSizes)+rate429Hits {
				t.Fatalf("attempts = %d, want acceptedBatches(%d)+rate429Hits(%d)", attempts, len(batchSizes), rate429Hits)
			}
			if overflowCount.Load() != 0 {
				t.Fatalf("overflowCount = %d, want 0", overflowCount.Load())
			}
			if len(delivered) != totalEvents {
				t.Fatalf("delivered = %d, want %d", len(delivered), totalEvents)
			}
			for i, ev := range delivered {
				if ev.Type != "message.created" {
					t.Fatalf("delivered[%d].Type = %q, want message.created", i, ev.Type)
				}
				gotID, gotType := extractDeliveredMessageIDAndType(t, ev)
				wantID := strconv.Itoa(i)
				if gotID != wantID || gotType != model.MessageTypeText {
					t.Fatalf("delivered[%d] = (id=%q, type=%q), want (id=%q, type=%q)", i, gotID, gotType, wantID, model.MessageTypeText)
				}
			}
		})
	})
}

// TestColdGroup10kBackfillBeforeEndWithHolesBudgetAndDeletedPages verifies M7 / history_holes (4e112f9):
//  1. 10,000 synthetic messages in a cold group with same-second clusters (including at the exact Start
//     boundary), deleted-ID gaps, newer-than-End tail messages, and mid-backfill budget exhaustion
//     are completely fetched via Before:"END" reverse pagination (limit=500, ~20 pages) with zero
//     duplicates, zero gaps, continuous cursors, accurate ordering, and HasMoreBefore==false on final page.
//  2. All-deleted tombstone empty pages emit HasMoreBefore==true with an advancing cursor instead of
//     falsely terminating pagination, and subsequent pages retrieve all older visible messages.
//  3. Forwarded messages hydrated through message.list expose standard payload.forward.title.
func TestColdGroup10kBackfillBeforeEndWithHolesBudgetAndDeletedPages(t *testing.T) {
	t.Parallel()

	t.Run("ReverseBackfill10kWithSameSecondAndBudgetRecovery", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		const (
			sid             = "-1000000999001"
			targetCount     = 10000
			pageLimit       = 500
			deletedGapStart = int64(4501)
			deletedGapEnd   = int64(4800) // 300 deleted IDs on server
			outOfWindowTail = int64(5)    // 5 messages >= End to offset 100-msg RPC boundaries against Start
		)
		// Server has:
		//   - IDs 1..4500 (4,500 visible in-window messages)
		//   - IDs 4501..4800 (deleted on server)
		//   - IDs 4801..10300 (5,500 visible in-window messages)
		//   - IDs 10301..10305 (5 visible messages newer than End)
		// Total in-window visible messages = 10,000.
		const (
			maxInWindowID = int64(10300)
			maxServerID   = maxInWindowID + outOfWindowTail
		)

		baseTime := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
		startTime := baseTime
		type synthMsg struct {
			id   int64
			tsMS int64
		}

		serverMsgs := make([]synthMsg, 0, targetCount+int(outOfWindowTail))
		expectedInWindow := make([]synthMsg, 0, targetCount)

		// Build monotonically non-decreasing timestamps with same-second clusters:
		// - IDs 1..10 ALL share exact startTime (tests same-second StartMS boundary across RPC splits!)
		// - Every 50th index shares the same second across 4 consecutive messages (including across 500-msg boundaries).
		curSec := int64(0)
		inWindowIdx := 0
		for id := int64(1); id <= maxInWindowID; id++ {
			if id >= deletedGapStart && id <= deletedGapEnd {
				continue
			}
			var tsMS int64
			switch {
			case id <= 10:
				tsMS = startTime.UnixMilli()
			default:
				if inWindowIdx%50 >= 4 {
					curSec++
				}
				tsMS = startTime.Add(time.Duration(curSec) * time.Second).UnixMilli()
			}
			sm := synthMsg{id: id, tsMS: tsMS}
			serverMsgs = append(serverMsgs, sm)
			expectedInWindow = append(expectedInWindow, sm)
			inWindowIdx++
		}
		if len(expectedInWindow) != targetCount {
			t.Fatalf("setup mismatch: expectedInWindow=%d, want %d", len(expectedInWindow), targetCount)
		}

		endTime := time.UnixMilli(expectedInWindow[len(expectedInWindow)-1].tsMS).UTC().Add(10 * time.Second)
		for id := maxInWindowID + 1; id <= maxServerID; id++ {
			tsMS := endTime.Add(time.Duration(id-maxInWindowID) * time.Second).UnixMilli()
			serverMsgs = append(serverMsgs, synthMsg{id: id, tsMS: tsMS})
		}

		// Index for O(log N) FetchHistory slicing.
		nowMu := sync.Mutex{}
		curNow := endTime.Add(1 * time.Hour)
		getNow := func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return curNow
		}
		advanceNow := func(d time.Duration) {
			nowMu.Lock()
			curNow = curNow.Add(d)
			nowMu.Unlock()
		}

		// Pre-build a forwarded payload on msg 10300 to also validate hydration of payload.forward.title.
		fwdPayloadRaw, _ := json.Marshal(contract.MessagePayloadEnvelope{
			Telegram: &contract.MessagePayload{
				Forward: &contract.MessageForward{
					FromID:   "20001",
					FromName: "20001", // numeric at ingest; hydrated via users table to "Bob Lin"
				},
			},
		})

		var rpcCalls atomic.Int32
		var triggeredPartialBudget atomic.Bool
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, offsetID int, limit int) (mtproto.HistoryPage, error) {
				callNum := rpcCalls.Add(1)
				if limit <= 0 || limit > 100 {
					limit = 100
				}

				// Simulate mid-backfill budget exhaustion on RPC #32 (mid-way through page ~7, after 200 items filled):
				// advance fake clock past the 8s historyFilterBudget so readFilteredWindowWithBudget returns a partial page
				// cleanly with HasMoreBefore=true and preserves all punched history_holes!
				if callNum == 32 && triggeredPartialBudget.CompareAndSwap(false, true) {
					advanceNow(10 * time.Second)
				}

				// Binary search upper bound in sorted serverMsgs.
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
				// MTProto messages.getHistory returns newest-first.
				for i := len(slice) - 1; i >= 0; i-- {
					sm := slice[i]
					pJSON := "{}"
					if sm.id == maxInWindowID {
						pJSON = string(fwdPayloadRaw)
					}
					out = append(out, &mapper.MappedMessage{
						Conversation: store.ConversationRecord{SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 999001},
						Message: store.MessageRecord{
							SessionID:    sid,
							MsgID:        sm.id,
							IsChannelBox: true,
							SenderID:     "20001",
							SenderName:   "Bob Lin",
							TimestampMS:  sm.tsMS,
							MsgType:      model.MessageTypeText,
							Visible:      true,
							Content:      fmt.Sprintf("m-%d", sm.id),
							MediaJSON:    "[]",
							MentionsJSON: "[]",
							PayloadJSON:  pJSON,
						},
					})
				}
				var rawMin, rawMax int64
				if len(out) > 0 {
					rawMax = out[0].Message.MsgID
					rawMin = out[len(out)-1].Message.MsgID
				}
				exhausted := len(out) < limit || lo == 0
				return mtproto.HistoryPage{
					Messages:   out,
					RawMinID:   rawMin,
					RawMaxID:   rawMax,
					RawCount:   len(out),
					Exhausted:  exhausted,
					IsNonSlice: len(out) == 0 && offsetID == 0,
				}, nil
			},
		}

		st, svc, _ := setupPR2bHarness(t, backend, getNow)
		if _, err := st.UpsertUser(ctx, store.UserRecord{
			UserID:    "20001",
			FirstName: "Bob",
			LastName:  "Lin",
			Username:  "bob_lin",
		}); err != nil {
			t.Fatalf("UpsertUser: %v", err)
		}
		if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID:  sid,
			ChatType:   contract.ChatTypeSupergroup,
			TGID:       999001,
			Title:      "Cold 10k Group",
			Membership: contract.MembershipJoined,
			LastMsgID:  maxServerID,
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		// Execute full reverse pagination from Before: "END" with limit=500 across [startTime, endTime).
		cursor := "END"
		seenCursors := map[string]bool{"END": true}
		seenIDs := make(map[int64]bool, targetCount)
		var pages [][]model.Message
		var fullPages int
		var sawPartialBudgetPage bool
		var sawHydratedForward bool
		var reachedEnd bool
		var prevPageOldestID int64

		for pageIdx := 0; pageIdx < 60; pageIdx++ {
			code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
				"sessionID": sid,
				"start":     startTime.Format(time.RFC3339),
				"end":       endTime.Format(time.RFC3339),
				"before":    cursor,
				"limit":     pageLimit,
			})
			if code == http.StatusServiceUnavailable {
				// Budget-exhausted retryable 503 preserves hole progress; retry same cursor.
				continue
			}
			if code != http.StatusOK {
				t.Fatalf("page %d message.list(before=%q) = (%d, %s)", pageIdx, cursor, code, body)
			}
			var resp struct {
				Data model.MessagePage `json:"data"`
			}
			if err := json.Unmarshal(body, &resp); err != nil {
				t.Fatalf("page %d unmarshal: %v", pageIdx, err)
			}
			page := resp.Data
			if pageIdx == 0 && page.Pagination.HasMoreAfter {
				t.Fatalf("first Before:END page must have HasMoreAfter=false")
			}
			if len(page.Items) > pageLimit {
				t.Fatalf("page %d len=%d exceeds limit=%d", pageIdx, len(page.Items), pageLimit)
			}
			if len(page.Items) == pageLimit {
				fullPages++
			} else if page.Pagination.HasMoreBefore && len(page.Items) > 0 {
				sawPartialBudgetPage = true
			}

			// Verify strict ascending ID order inside each page and strict reverse monotonicity across pages.
			var pageFirstID, pageLastID int64
			for i, item := range page.Items {
				id, err := strconv.ParseInt(item.ID, 10, 64)
				if err != nil {
					t.Fatalf("page %d item[%d] invalid id %q", pageIdx, i, item.ID)
				}
				if i == 0 {
					pageFirstID = id
				}
				if i > 0 && id <= pageLastID {
					t.Fatalf("page %d non-ascending IDs: %d <= %d", pageIdx, id, pageLastID)
				}
				pageLastID = id
				if seenIDs[id] {
					t.Fatalf("page %d duplicate message ID %d", pageIdx, id)
				}
				seenIDs[id] = true

				if id == maxInWindowID {
					var env contract.MessagePayloadEnvelope
					if err := json.Unmarshal(item.Payload, &env); err != nil {
						t.Fatalf("unmarshal hydrated forward payload: %v", err)
					}
					if env.Forward == nil || env.Forward.Title != "Bob Lin" {
						t.Fatalf("hydrated payload.forward = %+v, want Title=Bob Lin", env.Forward)
					}
					if env.Telegram == nil || env.Telegram.Forward == nil || env.Telegram.Forward.FromName != "Bob Lin" || env.Telegram.Forward.FromUsername != "bob_lin" {
						t.Fatalf("hydrated payload.telegram.forward = %+v", env.Telegram)
					}
					sawHydratedForward = true
				}
			}
			if prevPageOldestID > 0 && len(page.Items) > 0 && pageLastID >= prevPageOldestID {
				t.Fatalf("page %d overlap/out-of-order across pages: lastID=%d >= prevOldestID=%d", pageIdx, pageLastID, prevPageOldestID)
			}
			if len(page.Items) > 0 {
				prevPageOldestID = pageFirstID
			}
			pages = append(pages, page.Items)

			if !page.Pagination.HasMoreBefore {
				reachedEnd = true
				break
			}
			nextCursor := page.Pagination.BeforeCursor
			if nextCursor == "" {
				t.Fatalf("page %d HasMoreBefore=true but BeforeCursor is empty", pageIdx)
			}
			if seenCursors[nextCursor] {
				t.Fatalf("page %d cursor loop detected: %q", pageIdx, nextCursor)
			}
			seenCursors[nextCursor] = true
			cursor = nextCursor
		}

		if !reachedEnd {
			t.Fatalf("reverse backfill exited loop cap without observing terminal HasMoreBefore=false")
		}

		// Reconstruct chronological order by prepending pages in reverse order.
		collected := make([]model.Message, 0, targetCount)
		for i := len(pages) - 1; i >= 0; i-- {
			collected = append(collected, pages[i]...)
		}

		if len(collected) != targetCount {
			t.Fatalf("collected %d messages across %d pages (fullPages=%d, rpcCalls=%d), want exact %d (missing same-second or hole messages!)",
				len(collected), len(pages), fullPages, rpcCalls.Load(), targetCount)
		}
		if fullPages < 18 {
			t.Fatalf("expected >= 18 full 500-msg pages (20-page scale), got %d full pages across %d total pages", fullPages, len(pages))
		}
		if !sawPartialBudgetPage {
			t.Fatalf("expected mid-backfill budget exhaustion to produce a recoverable partial page")
		}
		if !sawHydratedForward {
			t.Fatalf("expected msg %d hydrated standard payload.forward.title check to run", maxInWindowID)
		}

		// Verify exact 1:1 ID and timestamp match across all 10,000 messages in chronological order.
		for i, want := range expectedInWindow {
			got := collected[i]
			gotID, _ := strconv.ParseInt(got.ID, 10, 64)
			if gotID != want.id {
				t.Fatalf("collected[%d].ID = %d, want %d", i, gotID, want.id)
			}
			if got.Time.UnixMilli() != want.tsMS {
				t.Fatalf("collected[%d] (id=%d) time = %d, want %d", i, gotID, got.Time.UnixMilli(), want.tsMS)
			}
		}

		// Confirm history_holes has zero remaining holes across [1..MaxHistoryMsgID].
		holes, err := st.ListHoles(ctx, sid, 0)
		if err != nil {
			t.Fatalf("ListHoles: %v", err)
		}
		if len(holes) != 0 {
			t.Fatalf("expected 0 remaining history holes after full cold backfill, got %+v", holes)
		}
	})

	t.Run("DeletedMessagesEmptyPageAdvancesCursorWithoutFalseEnd", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const sid = "-1000000999002"
		baseTS := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC).UnixMilli()

		// Server has IDs 1..300, where IDs 101..200 were locally deleted (tombstones) and server
		// returns them on FetchHistory(offsetID=201, limit=100), producing an all-tombstone empty page.
		// Visible messages: 1..100 and 201..300 (200 total).
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 42, Username: "alice", FirstName: "Alice", DCID: 5},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
			fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, offsetID int, limit int) (mtproto.HistoryPage, error) {
				if limit <= 0 || limit > 100 {
					limit = 100
				}
				upper := int64(300)
				if offsetID > 0 && int64(offsetID-1) < upper {
					upper = int64(offsetID - 1)
				}
				if upper < 1 {
					return mtproto.HistoryPage{Exhausted: true}, nil
				}
				lower := max(int64(1), upper-int64(limit)+1)
				out := make([]*mapper.MappedMessage, 0, upper-lower+1)
				for id := upper; id >= lower; id-- {
					isDel := id >= 101 && id <= 200
					out = append(out, &mapper.MappedMessage{
						Conversation: store.ConversationRecord{SessionID: sid, ChatType: contract.ChatTypeSupergroup, TGID: 999002},
						Message: store.MessageRecord{
							SessionID:    sid,
							MsgID:        id,
							IsChannelBox: true,
							SenderID:     "20001",
							SenderName:   "Bob",
							TimestampMS:  baseTS + id*1000,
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
			return time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
		})
		if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
			SessionID:  sid,
			ChatType:   contract.ChatTypeSupergroup,
			TGID:       999002,
			Title:      "Deleted Empty Page Group",
			Membership: contract.MembershipJoined,
			LastMsgID:  300,
		}); err != nil {
			t.Fatalf("UpsertConversation: %v", err)
		}

		cursor := "END"
		seenCursors := map[string]bool{"END": true}
		var sawEmptyContinuingPage bool
		var reachedEnd bool
		var gotIDs []int64

		for step := 0; step < 10; step++ {
			code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
				"sessionID": sid,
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
			if len(page.Items) == 0 && page.Pagination.HasMoreBefore && page.Pagination.BeforeCursor != "" {
				sawEmptyContinuingPage = true
			}
			for _, it := range page.Items {
				id, _ := strconv.ParseInt(it.ID, 10, 64)
				gotIDs = append(gotIDs, id)
			}
			if !page.Pagination.HasMoreBefore {
				reachedEnd = true
				break
			}
			next := page.Pagination.BeforeCursor
			if next == "" || seenCursors[next] {
				t.Fatalf("step %d stalled/invalid cursor %q (HasMoreBefore=%v)", step, next, page.Pagination.HasMoreBefore)
			}
			seenCursors[next] = true
			cursor = next
		}

		if !reachedEnd {
			t.Fatalf("deleted-empty-page walk exited loop cap without observing terminal HasMoreBefore=false")
		}

		if !sawEmptyContinuingPage {
			t.Fatalf("expected at least one all-deleted empty page with HasMoreBefore=true and advancing BeforeCursor")
		}
		if len(gotIDs) != 200 {
			t.Fatalf("collected %d visible messages across deleted empty page, want 200", len(gotIDs))
		}
	})
}
