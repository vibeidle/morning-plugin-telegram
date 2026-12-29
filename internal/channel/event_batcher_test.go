package channel

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	channelhttp "github.com/vibeidle/morning/pkg/channel/http"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/errors"
)

func makeTestEvent(id int) model.Event {
	return model.Event{
		Type: "message.created",
		Data: jsontext.Value(fmt.Sprintf(`{"id":"%d"}`, id)),
	}
}

func TestEventBatcherCoalesces200EventsZero429(t *testing.T) {
	t.Parallel()

	const totalEvents = 500
	var (
		mu          sync.Mutex
		delivered   []model.Event
		batchSizes  []int
		rate429Hits int
		windowStart = time.Now()
		windowCount int
	)

	batcher := NewEventBatcher(EventBatcherOptions{
		FlushWindow:  40 * time.Millisecond,
		MaxBatchSize: 200,
		RetryInitial: 20 * time.Millisecond,
		RetryMax:     200 * time.Millisecond,
		Logger:       zerolog.Nop(),
		ReportFunc: func(_ context.Context, events []model.Event) ([]model.EventResult, error) {
			mu.Lock()
			defer mu.Unlock()
			now := time.Now()
			if now.Sub(windowStart) >= time.Second {
				windowStart = now
				windowCount = 0
			}
			windowCount++
			if windowCount > 30 {
				rate429Hits++
				return nil, &channelhttp.StatusError{Status: http.StatusTooManyRequests, Code: "common.rate_limited"}
			}
			batchSizes = append(batchSizes, len(events))
			delivered = append(delivered, events...)
			res := make([]model.EventResult, len(events))
			for i := range res {
				res[i] = model.EventResult{Notification: "accepted"}
			}
			return res, nil
		},
	})
	defer batcher.Close()

	for i := 0; i < totalEvents; i++ {
		batcher.Enqueue(makeTestEvent(i))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	batcher.Flush(ctx)

	mu.Lock()
	defer mu.Unlock()
	if rate429Hits != 0 {
		t.Fatalf("rate429Hits = %d, want 0", rate429Hits)
	}
	if len(delivered) != totalEvents {
		t.Fatalf("delivered = %d, want %d (batchSizes=%v)", len(delivered), totalEvents, batchSizes)
	}
	if len(batchSizes) > 5 {
		t.Fatalf("expected coalesced batches (<= 5), got %d batches: %v", len(batchSizes), batchSizes)
	}
	for i, ev := range delivered {
		want := fmt.Sprintf(`{"id":"%d"}`, i)
		if string(ev.Data) != want {
			t.Fatalf("delivered[%d].Data = %s, want %s (FIFO broken)", i, string(ev.Data), want)
		}
	}
}

func TestEventBatcherNonBlockingEnqueueWhileHTTPStalls(t *testing.T) {
	t.Parallel()

	firstCallStarted := make(chan struct{})
	releaseHTTP := make(chan struct{})
	var (
		once      sync.Once
		mu        sync.Mutex
		delivered int
	)

	batcher := NewEventBatcher(EventBatcherOptions{
		FlushWindow:  10 * time.Millisecond,
		MaxBatchSize: 200,
		Logger:       zerolog.Nop(),
		ReportFunc: func(ctx context.Context, events []model.Event) ([]model.EventResult, error) {
			once.Do(func() {
				close(firstCallStarted)
				select {
				case <-releaseHTTP:
				case <-ctx.Done():
				}
			})
			mu.Lock()
			delivered += len(events)
			mu.Unlock()
			res := make([]model.EventResult, len(events))
			return res, nil
		},
	})
	defer batcher.Close()

	batcher.Enqueue(makeTestEvent(0))
	select {
	case <-firstCallStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first HTTP call to start")
	}

	// While HTTP is stalled on releaseHTTP barrier, Enqueue MUST complete deterministically BEFORE releaseHTTP is closed.
	enqueueDone := make(chan struct{})
	go func() {
		for i := 1; i <= 100; i++ {
			batcher.Enqueue(makeTestEvent(i))
		}
		close(enqueueDone)
	}()

	select {
	case <-enqueueDone:
	case <-time.After(5 * time.Second):
		close(releaseHTTP)
		t.Fatal("Enqueue blocked while HTTP POST was stalled on barrier")
	}

	close(releaseHTTP)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	batcher.Flush(ctx)

	mu.Lock()
	got := delivered
	mu.Unlock()
	if got != 101 {
		t.Fatalf("delivered = %d, want 101", got)
	}
}

func TestEventBatcherPartialResultsRequeueTailOnlyNoDuplicates(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		calls          int
		seenIDs        []string
		callbackEvents []model.Event
	)

	batcher := NewEventBatcher(EventBatcherOptions{
		FlushWindow:  20 * time.Millisecond,
		MaxBatchSize: 200,
		RetryInitial: 20 * time.Millisecond,
		RetryMax:     100 * time.Millisecond,
		Logger:       zerolog.Nop(),
		OnResults: func(_ context.Context, sent []model.Event, results []model.EventResult) {
			mu.Lock()
			defer mu.Unlock()
			if len(sent) != len(results) {
				t.Errorf("OnResults mismatch: len(sent)=%d len(results)=%d", len(sent), len(results))
			}
			callbackEvents = append(callbackEvents, sent...)
		},
		ReportFunc: func(_ context.Context, events []model.Event) ([]model.EventResult, error) {
			mu.Lock()
			defer mu.Unlock()
			calls++
			if calls == 1 {
				// Accept first 30 events and fail the rest with retryable 503.
				k := min(30, len(events))
				res := make([]model.EventResult, k)
				for i := 0; i < k; i++ {
					seenIDs = append(seenIDs, string(events[i].Data))
					res[i] = model.EventResult{Notification: "accepted"}
				}
				return res, &channelhttp.StatusError{Status: http.StatusServiceUnavailable, Code: "common.unavailable"}
			}
			res := make([]model.EventResult, len(events))
			for i, ev := range events {
				seenIDs = append(seenIDs, string(ev.Data))
				res[i] = model.EventResult{Notification: "accepted"}
			}
			return res, nil
		},
	})
	defer batcher.Close()

	for i := 0; i < 200; i++ {
		batcher.Enqueue(makeTestEvent(i))
	}

	// Wait for automatic retry timer (no new events enqueued!) to deliver all 200.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(seenIDs)
		mu.Unlock()
		if n == 200 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenIDs) != 200 {
		t.Fatalf("seenIDs = %d, want 200 (calls=%d)", len(seenIDs), calls)
	}
	if len(callbackEvents) != 200 {
		t.Fatalf("OnResults received %d events, want 200", len(callbackEvents))
	}
	for i, raw := range seenIDs {
		want := fmt.Sprintf(`{"id":"%d"}`, i)
		if raw != want {
			t.Fatalf("seenIDs[%d] = %s, want %s (duplicate or out-of-order!)", i, raw, want)
		}
	}
}

func TestEventBatcherBinarySearchPoisonPillIsolation(t *testing.T) {
	t.Parallel()

	permCases := []struct {
		name string
		err  error
	}{
		{name: "http_400", err: &channelhttp.StatusError{Status: http.StatusBadRequest, Code: "common.bad_request"}},
		{name: "http_413", err: &channelhttp.StatusError{Status: http.StatusRequestEntityTooLarge, Code: "common.invalid_argument"}},
		{name: "sdk_invalid_arg", err: errors.ErrInvalidArgument.New("Report exceeds 1 MiB.")},
	}

	for _, tc := range permCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			const total = 200
			const poisonIdx = 137
			poisonData := fmt.Sprintf(`{"id":"%d"}`, poisonIdx)

			var (
				mu        sync.Mutex
				calls     int
				delivered []string
			)

			batcher := NewEventBatcher(EventBatcherOptions{
				FlushWindow:  20 * time.Millisecond,
				MaxBatchSize: 200,
				Logger:       zerolog.Nop(),
				ReportFunc: func(_ context.Context, events []model.Event) ([]model.EventResult, error) {
					mu.Lock()
					defer mu.Unlock()
					calls++
					for _, ev := range events {
						if string(ev.Data) == poisonData {
							return nil, tc.err
						}
					}
					res := make([]model.EventResult, len(events))
					for i, ev := range events {
						delivered = append(delivered, string(ev.Data))
						res[i] = model.EventResult{Notification: "accepted"}
					}
					return res, nil
				},
			})
			defer batcher.Close()

			for i := 0; i < total; i++ {
				batcher.Enqueue(makeTestEvent(i))
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			batcher.Flush(ctx)

			mu.Lock()
			defer mu.Unlock()
			if len(delivered) != total-1 {
				t.Fatalf("delivered = %d, want %d (calls=%d)", len(delivered), total-1, calls)
			}
			// Binary search over 200 items must take ~2*log2(200) (~16-20) calls, NEVER ~200 linear calls!
			if calls > 25 {
				t.Fatalf("poison-pill isolation took %d calls, want <= 25 (must use binary search, not linear)", calls)
			}
			idx := 0
			for i := 0; i < total; i++ {
				if i == poisonIdx {
					continue
				}
				want := fmt.Sprintf(`{"id":"%d"}`, i)
				if delivered[idx] != want {
					t.Fatalf("delivered[%d] = %s, want %s", idx, delivered[idx], want)
				}
				idx++
			}
		})
	}
}

func TestEventBatcherRetryableErrorsPreserveAllEventsWithTimerRetry(t *testing.T) {
	t.Parallel()

	retryableCases := []struct {
		name string
		err  error
	}{
		{name: "http_401", err: &channelhttp.StatusError{Status: http.StatusUnauthorized, Code: "common.unauthenticated"}},
		{name: "http_403", err: &channelhttp.StatusError{Status: http.StatusForbidden, Code: "common.permission_denied"}},
		{name: "http_404", err: &channelhttp.StatusError{Status: http.StatusNotFound, Code: "common.not_found"}},
		{name: "http_429", err: &channelhttp.StatusError{Status: http.StatusTooManyRequests, Code: "common.rate_limited"}},
		{name: "http_503", err: &channelhttp.StatusError{Status: http.StatusServiceUnavailable, Code: "common.unavailable"}},
		{name: "err_unavailable_offline", err: errors.ErrUnavailable.New("Channel is offline.")},
	}

	for _, tc := range retryableCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var (
				mu        sync.Mutex
				attempts  int
				delivered []string
			)

			batcher := NewEventBatcher(EventBatcherOptions{
				FlushWindow:  15 * time.Millisecond,
				MaxBatchSize: 200,
				RetryInitial: 20 * time.Millisecond,
				RetryMax:     60 * time.Millisecond,
				Logger:       zerolog.Nop(),
				ReportFunc: func(_ context.Context, events []model.Event) ([]model.EventResult, error) {
					mu.Lock()
					defer mu.Unlock()
					attempts++
					if attempts <= 2 {
						return nil, tc.err
					}
					res := make([]model.EventResult, len(events))
					for i, ev := range events {
						delivered = append(delivered, string(ev.Data))
						res[i] = model.EventResult{Notification: "accepted"}
					}
					return res, nil
				},
			})
			defer batcher.Close()

			// Enqueue 5 events once and DO NOT enqueue anything else — timer must retry automatically (N4).
			for i := 0; i < 5; i++ {
				batcher.Enqueue(makeTestEvent(i))
			}

			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				mu.Lock()
				n := len(delivered)
				mu.Unlock()
				if n == 5 {
					break
				}
				time.Sleep(15 * time.Millisecond)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(delivered) != 5 {
				t.Fatalf("%s: delivered = %d, want 5 (attempts=%d) — retryable error must NEVER drop events!", tc.name, len(delivered), attempts)
			}
			for i := 0; i < 5; i++ {
				want := fmt.Sprintf(`{"id":"%d"}`, i)
				if delivered[i] != want {
					t.Fatalf("delivered[%d] = %s, want %s", i, delivered[i], want)
				}
			}
		})
	}
}

func TestEventBatcherPreservesChannelStateGenAndSyncDeltaConflict(t *testing.T) {
	t.Parallel()

	var (
		stateMu       sync.Mutex
		stateGen      uint64 = 1
		channelSends  int
		conflictCount atomic.Int32
	)

	inFlight := make(chan struct{})
	release := make(chan struct{})
	var firstOnce sync.Once

	batcher := NewEventBatcher(EventBatcherOptions{
		FlushWindow:  15 * time.Millisecond,
		MaxBatchSize: 200,
		Logger:       zerolog.Nop(),
		BuildChannelEvent: func(dirty bool) (model.Event, uint64, bool, bool) {
			if !dirty {
				return model.Event{}, 0, false, false
			}
			stateMu.Lock()
			gen := stateGen
			stateMu.Unlock()
			return model.Event{
				Type: "channel.updated",
				Data: jsontext.Value(`{"gen":` + strconv.FormatUint(gen, 10) + `}`),
			}, gen, true, true
		},
		OnChannelEventSent: func(sentGen uint64, _ bool) bool {
			stateMu.Lock()
			defer stateMu.Unlock()
			channelSends++
			return stateGen == sentGen
		},
		OnResults: func(_ context.Context, sent []model.Event, results []model.EventResult) {
			for i, ev := range sent {
				if ev.Type == "sync.delta" && i < len(results) && model.SyncStatus(results[i].Notification) == model.SyncConflict {
					conflictCount.Add(1)
				}
			}
		},
		ReportFunc: func(_ context.Context, events []model.Event) ([]model.EventResult, error) {
			firstOnce.Do(func() {
				close(inFlight)
				<-release
			})
			res := make([]model.EventResult, len(events))
			for i, ev := range events {
				if ev.Type == "sync.delta" {
					res[i] = model.EventResult{Notification: string(model.SyncConflict)}
				} else {
					res[i] = model.EventResult{Notification: string(model.SyncAccepted)}
				}
			}
			return res, nil
		},
	})
	defer batcher.Close()

	batcher.MarkChannelDirty()
	batcher.Enqueue(model.Event{Type: "sync.delta", Data: jsontext.Value(`{"seq":1}`)})

	select {
	case <-inFlight:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first batch in-flight")
	}

	// Mutate stateGen mid-flight while channel.updated(gen=1) is in flight!
	stateMu.Lock()
	stateGen = 2
	stateMu.Unlock()
	batcher.MarkChannelDirty()
	close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	batcher.Flush(ctx)

	stateMu.Lock()
	sends := channelSends
	stateMu.Unlock()
	if sends < 2 {
		t.Fatalf("channelSends = %d, want >= 2 (mid-flight stateGen bump must re-emit channel.updated)", sends)
	}
	if conflictCount.Load() != 1 {
		t.Fatalf("conflictCount = %d, want 1", conflictCount.Load())
	}
}

func TestEventBatcherOverflowResyncAndGracefulClose(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		delivered      []string
		overflowResync atomic.Int32
	)
	gate := make(chan struct{})
	var firstOnce sync.Once

	batcher := NewEventBatcher(EventBatcherOptions{
		FlushWindow:      10 * time.Millisecond,
		MaxBatchSize:     5,
		MaxPendingEvents: 10,
		Logger:           zerolog.Nop(),
		OnOverflowResync: func(_ context.Context) {
			overflowResync.Add(1)
		},
		ReportFunc: func(_ context.Context, events []model.Event) ([]model.EventResult, error) {
			firstOnce.Do(func() {
				<-gate
			})
			mu.Lock()
			defer mu.Unlock()
			res := make([]model.EventResult, len(events))
			for i, ev := range events {
				delivered = append(delivered, string(ev.Data))
				res[i] = model.EventResult{Notification: "accepted"}
			}
			return res, nil
		},
	})

	// Enqueue 1 event to trigger first batch blocked on gate, then overflow pending (>10).
	batcher.Enqueue(makeTestEvent(0))
	time.Sleep(25 * time.Millisecond)
	for i := 1; i <= 25; i++ {
		batcher.Enqueue(makeTestEvent(i))
	}
	close(gate)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	batcher.Flush(ctx)

	if overflowResync.Load() != 1 {
		t.Fatalf("overflowResync = %d, want 1", overflowResync.Load())
	}
	mu.Lock()
	got := len(delivered)
	mu.Unlock()
	if got == 0 || got >= 26 {
		t.Fatalf("delivered = %d, want overflow-bounded count < 26", got)
	}

	// Idempotent Close must not panic or hang.
	batcher.Close()
	batcher.Close()
}

func TestEventBatcherOverflowProtectsCriticalEventsAtDefault10kCap(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		fail503        atomic.Bool
		sawCritical    bool
		deliveredCount int
		overflowResync atomic.Int32
	)
	fail503.Store(true)

	batcher := NewEventBatcher(EventBatcherOptions{
		FlushWindow:  10 * time.Millisecond,
		MaxBatchSize: 200,
		RetryInitial: 20 * time.Millisecond,
		RetryMax:     60 * time.Millisecond,
		Logger:       zerolog.Nop(),
		OnOverflowResync: func(_ context.Context) {
			overflowResync.Add(1)
		},
		ReportFunc: func(_ context.Context, events []model.Event) ([]model.EventResult, error) {
			if fail503.Load() {
				return nil, &channelhttp.StatusError{Status: http.StatusServiceUnavailable, Code: "common.unavailable"}
			}
			mu.Lock()
			defer mu.Unlock()
			res := make([]model.EventResult, len(events))
			for i, ev := range events {
				deliveredCount++
				if ev.Type == "sync.delta" && string(ev.Data) == `{"seq":2}` {
					sawCritical = true
				}
				res[i] = model.EventResult{Notification: "accepted"}
			}
			return res, nil
		},
	})
	defer batcher.Close()

	// Enqueue 1 critical sync.delta followed by 10,005 ordinary message.created events (exceeding default 10,000 cap).
	batcher.Enqueue(model.Event{Type: "sync.delta", Data: jsontext.Value(`{"seq":2}`)})
	msgs := make([]model.Event, 10005)
	for i := range msgs {
		msgs[i] = makeTestEvent(i)
	}
	batcher.Enqueue(msgs...)

	// Recover and flush.
	fail503.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	batcher.Flush(ctx)

	mu.Lock()
	gotCritical := sawCritical
	gotCount := deliveredCount
	mu.Unlock()
	if !gotCritical {
		t.Fatal("M4 violation: critical sync.delta was evicted during 10,005-message overflow")
	}
	if gotCount != defaultEventMaxPending {
		t.Fatalf("deliveredCount = %d, want %d", gotCount, defaultEventMaxPending)
	}
	if overflowResync.Load() != 1 {
		t.Fatalf("overflowResync = %d, want 1", overflowResync.Load())
	}
}

func TestEventBatcherJitteredRetryDelayNeverExceedsRetryMax(t *testing.T) {
	t.Parallel()

	// Verify addJitter strictly clamps output to <= maxDelay across boundary values.
	maxDelay := 30 * time.Second
	for _, base := range []time.Duration{
		250 * time.Millisecond,
		16 * time.Second,
		25 * time.Second,
		29 * time.Second,
		30 * time.Second,
		40 * time.Second,
	} {
		for iter := 0; iter < 200; iter++ {
			got := addJitter(base, maxDelay)
			if got > maxDelay {
				t.Fatalf("addJitter(%v, %v) = %v, exceeds maxDelay %v", base, maxDelay, got, maxDelay)
			}
			if base <= maxDelay && got < base {
				t.Fatalf("addJitter(%v, %v) = %v, below base %v", base, maxDelay, got, base)
			}
		}
	}

	// Verify EventBatcher.Drain retries transient 503 within ctx budget and delivers queued events.
	var attempts atomic.Int32
	var delivered atomic.Int32
	batcher := NewEventBatcher(EventBatcherOptions{
		FlushWindow:  150 * time.Millisecond,
		MaxBatchSize: 200,
		RetryInitial: 25 * time.Millisecond,
		RetryMax:     50 * time.Millisecond,
		Logger:       zerolog.Nop(),
		ReportFunc: func(_ context.Context, events []model.Event) ([]model.EventResult, error) {
			if attempts.Add(1) == 1 {
				return nil, &channelhttp.StatusError{Status: http.StatusServiceUnavailable, Code: "common.unavailable"}
			}
			delivered.Add(int32(len(events)))
			res := make([]model.EventResult, len(events))
			for i := range res {
				res[i] = model.EventResult{Notification: "accepted"}
			}
			return res, nil
		},
	})
	defer batcher.Close()

	batcher.Enqueue(makeTestEvent(7))
	drainCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := batcher.Drain(drainCtx); err != nil {
		t.Fatalf("Drain returned err: %v", err)
	}
	if delivered.Load() != 1 || attempts.Load() != 2 {
		t.Fatalf("Drain after transient 503: delivered=%d attempts=%d, want (1, 2)", delivered.Load(), attempts.Load())
	}

	// Verify full EventBatcher retry loop under virtual clock (testing/synctest) NEVER exceeds 30s cap
	// across 12 consecutive 429/503 failures!
	synctest.Test(t, func(t *testing.T) {
		var (
			mu         sync.Mutex
			timestamps []time.Time
			calls      int
		)
		b := NewEventBatcher(EventBatcherOptions{
			FlushWindow:  150 * time.Millisecond,
			MaxBatchSize: 200,
			RetryInitial: 250 * time.Millisecond,
			RetryMax:     30 * time.Second,
			Logger:       zerolog.Nop(),
			ReportFunc: func(_ context.Context, events []model.Event) ([]model.EventResult, error) {
				mu.Lock()
				timestamps = append(timestamps, time.Now())
				calls++
				c := calls
				mu.Unlock()
				if c <= 12 {
					if c%2 == 1 {
						return nil, &channelhttp.StatusError{Status: http.StatusTooManyRequests, Code: "common.rate_limited"}
					}
					return nil, &channelhttp.StatusError{Status: http.StatusServiceUnavailable, Code: "common.unavailable"}
				}
				res := make([]model.EventResult, len(events))
				for i := range res {
					res[i] = model.EventResult{Notification: "accepted"}
				}
				return res, nil
			},
		})
		defer b.Close()

		b.Enqueue(makeTestEvent(1))
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer drainCancel()
		if err := b.Drain(drainCtx); err != nil {
			t.Fatalf("synctest Drain failed: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(timestamps) != 13 {
			t.Fatalf("expected 13 attempts (12 failures + 1 success), got %d", len(timestamps))
		}
		for i := 1; i < len(timestamps); i++ {
			gap := timestamps[i].Sub(timestamps[i-1])
			if gap > 30*time.Second {
				t.Fatalf("M3 violation: retry interval #%d = %v, exceeds 30s RetryMax", i, gap)
			}
		}
	})
}
