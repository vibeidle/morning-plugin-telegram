package channel

import (
	"context"
	json "encoding/json/v2"
	stderrors "errors"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/rs/zerolog"
	morningchannel "github.com/vibeidle/morning/pkg/channel"
	channelhttp "github.com/vibeidle/morning/pkg/channel/http"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/errors"

	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

const (
	defaultEventFlushWindow   = 150 * time.Millisecond
	defaultEventMaxBatchSize  = 200
	defaultEventMaxBatchBytes = (1 << 20) - 256 // headroom under morning SDK 1 MiB EventsReq limit
	defaultEventMaxPending    = 10000
	defaultEventRetryInitial  = 250 * time.Millisecond
	defaultEventRetryMax      = 30 * time.Second // SPEC v3 §1.4.2 backoff cap
)

// EventBatcherOptions configures the shared asynchronous event batcher (SPEC v3 §1.4.2).
type EventBatcherOptions struct {
	Service          *morningchannel.Service
	ReportFunc       func(ctx context.Context, events []model.Event) ([]model.EventResult, error)
	IsOnline         func() bool
	FlushWindow      time.Duration
	MaxBatchSize     int
	MaxBatchBytes    int
	MaxPendingEvents int
	RetryInitial     time.Duration
	RetryMax         time.Duration
	// BuildChannelEvent optionally returns a coalesced channel.updated event to prepend to the batch.
	// dirty indicates MarkChannelDirty() was called since the last confirmed channel.updated.
	BuildChannelEvent func(dirty bool) (ev model.Event, stateGen uint64, sentSelfID bool, ok bool)
	// OnChannelEventSent is called after channel.updated is accepted by host; returning true indicates
	// stateGen is still current so channelDirty may be cleared if no newer MarkChannelDirty arrived.
	OnChannelEventSent func(stateGen uint64, sentSelfID bool) (stillCurrent bool)
	// OnResults receives every confirmed event prefix and its host results (even on partial batch failure).
	OnResults func(ctx context.Context, sent []model.Event, results []model.EventResult)
	// OnOverflowResync is called after delivery succeeds following a pending queue overflow drop.
	OnOverflowResync func(ctx context.Context)
	Logger           zerolog.Logger
}

type flushWaiter struct {
	targetSeq  uint64
	untilEmpty bool // true for Drain(ctx): keeps waiting across transient retryable errors until drained, offline, ctx.Done, or Close
	done       chan struct{}
}

// EventBatcher coalesces channel events on a single lock-free HTTP worker goroutine per service,
// supporting partial-result continuation, binary-search poison-pill isolation, priority-aware
// overflow protection, and timer-driven exponential backoff retry (SPEC v3 §1.4.2 / M10 / N4 / N5).
type EventBatcher struct {
	svc           *morningchannel.Service
	reportFunc    func(ctx context.Context, events []model.Event) ([]model.EventResult, error)
	isOnlineFn    func() bool
	flushWindow   time.Duration
	maxBatchSize  int
	maxBatchBytes int
	maxPending    int
	retryInitial  time.Duration
	retryMax      time.Duration
	buildChEv     func(dirty bool) (ev model.Event, stateGen uint64, sentSelfID bool, ok bool)
	onChEvSent    func(stateGen uint64, sentSelfID bool) (stillCurrent bool)
	onResults     func(ctx context.Context, sent []model.Event, results []model.EventResult)
	onOverflow    func(ctx context.Context)
	logger        zerolog.Logger

	mu              sync.Mutex
	pending         []model.Event
	channelDirty    bool
	channelDirtyGen uint64
	overflowed      bool
	started         bool
	closed          bool
	workerRunning   bool
	workerCtx       context.Context
	workerCancel    context.CancelFunc
	doneCh          chan struct{}
	wg              sync.WaitGroup

	enqueuedSeq  uint64
	flushedSeq   uint64
	flushWaiters []flushWaiter

	wakeCh chan struct{}
}

// NewEventBatcher creates a new shared EventBatcher.
func NewEventBatcher(opts EventBatcherOptions) *EventBatcher {
	flushWindow := opts.FlushWindow
	if flushWindow <= 0 {
		flushWindow = defaultEventFlushWindow
	}
	maxBatchSize := opts.MaxBatchSize
	if maxBatchSize <= 0 || maxBatchSize > defaultEventMaxBatchSize {
		maxBatchSize = defaultEventMaxBatchSize
	}
	maxBatchBytes := opts.MaxBatchBytes
	if maxBatchBytes <= 0 || maxBatchBytes > defaultEventMaxBatchBytes {
		maxBatchBytes = defaultEventMaxBatchBytes
	}
	maxPending := opts.MaxPendingEvents
	if maxPending <= 0 {
		maxPending = defaultEventMaxPending
	}
	retryInitial := opts.RetryInitial
	if retryInitial <= 0 {
		retryInitial = defaultEventRetryInitial
	}
	retryMax := opts.RetryMax
	if retryMax <= 0 {
		retryMax = defaultEventRetryMax
	}
	if retryMax < retryInitial {
		retryMax = retryInitial
	}
	reportFn := opts.ReportFunc
	if reportFn == nil && opts.Service != nil {
		reportFn = opts.Service.ReportEvents
	}
	isOnlineFn := opts.IsOnline
	if isOnlineFn == nil {
		if opts.Service != nil {
			svc := opts.Service
			isOnlineFn = func() bool {
				return svc.State().Phase == morningchannel.PhaseOnline
			}
		} else {
			isOnlineFn = func() bool { return true }
		}
	}

	return &EventBatcher{
		svc:           opts.Service,
		reportFunc:    reportFn,
		isOnlineFn:    isOnlineFn,
		flushWindow:   flushWindow,
		maxBatchSize:  maxBatchSize,
		maxBatchBytes: maxBatchBytes,
		maxPending:    maxPending,
		retryInitial:  retryInitial,
		retryMax:      retryMax,
		buildChEv:     opts.BuildChannelEvent,
		onChEvSent:    opts.OnChannelEventSent,
		onResults:     opts.OnResults,
		onOverflow:    opts.OnOverflowResync,
		logger:        opts.Logger,
		doneCh:        make(chan struct{}),
		wakeCh:        make(chan struct{}, 1),
	}
}

// Start binds the batcher lifecycle to ctx and ensures the background worker is running.
// When ctx is canceled, Close() is triggered automatically.
func (b *EventBatcher) Start(ctx context.Context) {
	if b == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.started = true
	b.ensureWorkerLocked()
	doneCh := b.doneCh
	b.mu.Unlock()
	b.signalWake()

	go func() {
		select {
		case <-ctx.Done():
			b.Close()
		case <-doneCh:
		}
	}()
}

// isCriticalEvent identifies directory/channel state events that MUST be protected ahead of
// ordinary message/session-state events during queue overflow eviction (M4).
func isCriticalEvent(ev model.Event) bool {
	return ev.Type == "sync.delta" || ev.Type == "channel.updated"
}

// trimPendingOverflowLocked drops excess events when len(b.pending) > b.maxPending,
// evicting oldest non-critical events FIRST before ever touching critical events (M4).
func (b *EventBatcher) trimPendingOverflowLocked() {
	excess := len(b.pending) - b.maxPending
	if excess <= 0 {
		return
	}
	kept := make([]model.Event, 0, b.maxPending)
	dropped := 0
	for _, ev := range b.pending {
		if dropped < excess && !isCriticalEvent(ev) {
			dropped++
			continue
		}
		kept = append(kept, ev)
	}
	if len(kept) > b.maxPending {
		// Only reached if >maxPending critical events exist simultaneously: drop oldest excess.
		extra := len(kept) - b.maxPending
		dropped += extra
		trimmed := make([]model.Event, b.maxPending)
		copy(trimmed, kept[extra:])
		kept = trimmed
	}
	b.pending = kept
	b.overflowed = true
	b.logger.Warn().Int("dropped", dropped).Int("cap", b.maxPending).Msg("event batcher queue overflow; oldest non-critical events dropped")
}

// Enqueue appends one or more events in FIFO order without blocking on network I/O (N5).
func (b *EventBatcher) Enqueue(evs ...model.Event) {
	if b == nil || len(evs) == 0 {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.pending = append(b.pending, evs...)
	if len(b.pending) > b.maxPending {
		b.trimPendingOverflowLocked()
	}
	b.enqueuedSeq++
	b.ensureWorkerLocked()
	b.mu.Unlock()
	b.signalWake()
}

// MarkChannelDirty marks channel.updated metadata as dirty so the next batch prepends it.
func (b *EventBatcher) MarkChannelDirty() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.channelDirty = true
	b.channelDirtyGen++
	b.enqueuedSeq++
	b.ensureWorkerLocked()
	b.mu.Unlock()
	b.signalWake()
}

// Flush wakes the background worker and waits without holding any lock until all currently queued
// events have been delivered (or a single retryable error attempt finishes), or ctx expires.
// When the tunnel is offline, Flush returns immediately while preserving queued events for automatic
// delivery upon reconnect (M2). Active HTTP retry backoff (e.g. 429/503) is never bypassed (M3).
func (b *EventBatcher) Flush(ctx context.Context) {
	_ = b.waitFlush(ctx, false)
}

// Drain wakes the background worker and waits without holding any lock until the queue is empty
// (continuing through transient 429/503 backoff retries within ctx's budget), or until the tunnel
// goes offline, ctx is canceled/expired, or Close() is called (M1).
func (b *EventBatcher) Drain(ctx context.Context) error {
	return b.waitFlush(ctx, true)
}

func (b *EventBatcher) waitFlush(ctx context.Context, untilEmpty bool) error {
	if b == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !b.isOnlineFn() {
		// M2: Tunnel offline -> never block caller; queued events remain preserved for reconnect retry.
		return nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	hasWork := len(b.pending) > 0 || b.channelDirty
	if !hasWork && !b.workerRunning {
		// Still check if BuildChannelEvent wants to report initial selfID.
		b.mu.Unlock()
		if b.buildChEv != nil {
			if _, _, _, ok := b.buildChEv(false); !ok {
				return nil
			}
		} else {
			return nil
		}
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return nil
		}
	}
	b.enqueuedSeq++
	targetSeq := b.enqueuedSeq
	done := make(chan struct{})
	b.flushWaiters = append(b.flushWaiters, flushWaiter{
		targetSeq:  targetSeq,
		untilEmpty: untilEmpty,
		done:       done,
	})
	b.ensureWorkerLocked()
	workerRunning := b.workerRunning
	b.mu.Unlock()

	if !workerRunning {
		return nil
	}
	b.signalWake()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-b.doneCh:
		return nil
	}
}

// Close stops the background worker cleanly and waits for it to exit without leaking goroutines.
// Safe to call multiple times.
func (b *EventBatcher) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		close(b.doneCh)
		if b.workerCancel != nil {
			b.workerCancel()
		}
		b.resolveAllFlushWaitersLocked()
	}
	b.mu.Unlock()
	b.wg.Wait()
}

func (b *EventBatcher) signalWake() {
	select {
	case b.wakeCh <- struct{}{}:
	default:
	}
}

func (b *EventBatcher) ensureWorkerLocked() {
	if b.closed || b.workerRunning || b.reportFunc == nil {
		return
	}
	// When not explicitly started via Start(ctx) and wired to a morning Service that is currently offline,
	// retain events in memory without spawning a background goroutine (prevents leaks in offline unit tests).
	if !b.started && b.svc != nil && !b.isOnlineFn() {
		return
	}
	b.workerCtx, b.workerCancel = context.WithCancel(context.Background())
	b.workerRunning = true
	b.wg.Add(1)
	go b.run(b.workerCtx)
}

func (b *EventBatcher) resolveFlushWaitersLocked(upToSeq uint64, includeDrain bool) {
	if len(b.flushWaiters) == 0 {
		return
	}
	kept := b.flushWaiters[:0]
	for _, w := range b.flushWaiters {
		if w.targetSeq <= upToSeq && (includeDrain || !w.untilEmpty) {
			close(w.done)
		} else {
			kept = append(kept, w)
		}
	}
	b.flushWaiters = kept
}

func (b *EventBatcher) resolveAllFlushWaitersLocked() {
	for _, w := range b.flushWaiters {
		close(w.done)
	}
	b.flushWaiters = nil
}

func stopTimer(t *time.Timer) {
	if t == nil {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func (b *EventBatcher) run(ctx context.Context) {
	defer b.wg.Done()
	defer func() {
		b.mu.Lock()
		b.workerRunning = false
		b.resolveAllFlushWaitersLocked()
		b.mu.Unlock()
	}()

	var (
		coalesceTimer *time.Timer
		coalesceCh    <-chan time.Time
		retryTimer    *time.Timer
		retryCh       <-chan time.Time
		retryFromHTTP bool // M3: HTTP backoff timer MUST NEVER be bypassed by Flush() or wakeCh
		retryBackoff  time.Duration
		retryDue      bool
		coalesceDue   bool
	)
	defer func() {
		stopTimer(coalesceTimer)
		stopTimer(retryTimer)
	}()

	for {
		if ctx.Err() != nil {
			return
		}

		b.mu.Lock()
		closed := b.closed
		started := b.started
		pendingLen := len(b.pending)
		dirty := b.channelDirty
		hasFlushWaiters := len(b.flushWaiters) > 0
		curSeq := b.enqueuedSeq
		b.mu.Unlock()

		if closed {
			return
		}

		needChannelEv := dirty
		if !needChannelEv && b.buildChEv != nil && (pendingLen > 0 || hasFlushWaiters) {
			if _, _, _, ok := b.buildChEv(false); ok {
				needChannelEv = true
			}
		}
		hasWork := pendingLen > 0 || needChannelEv

		if !hasWork {
			stopTimer(coalesceTimer)
			coalesceTimer = nil
			coalesceCh = nil
			coalesceDue = false
			stopTimer(retryTimer)
			retryTimer = nil
			retryCh = nil
			retryFromHTTP = false
			retryBackoff = 0
			retryDue = false

			b.mu.Lock()
			b.flushedSeq = curSeq
			b.resolveFlushWaitersLocked(curSeq, true)
			if !b.started && b.svc != nil && len(b.pending) == 0 && !b.channelDirty && len(b.flushWaiters) == 0 {
				b.workerRunning = false
				b.mu.Unlock()
				return
			}
			b.mu.Unlock()

			select {
			case <-ctx.Done():
				return
			case <-b.wakeCh:
				continue
			}
		}

		if !b.isOnlineFn() {
			stopTimer(coalesceTimer)
			coalesceTimer = nil
			coalesceCh = nil
			coalesceDue = false

			// M2: Unblock any Flush() callers while offline, keeping queued events intact for reconnect.
			b.mu.Lock()
			b.resolveAllFlushWaitersLocked()
			if !started && b.svc != nil {
				b.workerRunning = false
				b.mu.Unlock()
				return
			}
			b.mu.Unlock()

			if retryTimer == nil {
				wait := nextRetryDelay(retryBackoff, b.retryInitial, b.retryMax)
				retryBackoff = wait
				retryFromHTTP = false
				retryTimer = time.NewTimer(addJitter(wait, b.retryMax))
				retryCh = retryTimer.C
			}
			select {
			case <-ctx.Done():
				return
			case <-retryCh:
				retryTimer = nil
				retryCh = nil
				retryFromHTTP = false
				continue
			case <-b.wakeCh:
				if b.isOnlineFn() && !retryFromHTTP {
					stopTimer(retryTimer)
					retryTimer = nil
					retryCh = nil
					retryBackoff = 0
					retryDue = true
				}
				continue
			}
		}

		// M3: When HTTP backoff timer is active (e.g. after 429/503), NEVER bypass it on Flush() or wakeCh!
		// New events continue coalescing in b.pending until retryTimer expires.
		if retryTimer != nil {
			if !retryFromHTTP {
				// Offline poll timer can be cleared immediately now that tunnel is back online.
				stopTimer(retryTimer)
				retryTimer = nil
				retryCh = nil
				retryBackoff = 0
				retryDue = true
			} else {
				select {
				case <-ctx.Done():
					return
				case <-retryCh:
					retryTimer = nil
					retryCh = nil
					retryFromHTTP = false
					retryDue = true
				case <-b.wakeCh:
					continue
				}
			}
		}

		// Coalesce window: wait up to flushWindow unless batch is already full (>= maxBatchSize),
		// Flush() was requested, or a timer just fired.
		immediate := pendingLen >= b.maxBatchSize || hasFlushWaiters || retryDue || coalesceDue
		if !immediate {
			if coalesceTimer == nil {
				coalesceTimer = time.NewTimer(b.flushWindow)
				coalesceCh = coalesceTimer.C
			}
			select {
			case <-ctx.Done():
				return
			case <-coalesceCh:
				coalesceTimer = nil
				coalesceCh = nil
				coalesceDue = true
			case <-b.wakeCh:
				continue
			}
		}

		// Ready to send a batch (never holding b.mu during HTTP!).
		stopTimer(coalesceTimer)
		coalesceTimer = nil
		coalesceCh = nil
		coalesceDue = false
		stopTimer(retryTimer)
		retryTimer = nil
		retryCh = nil
		retryFromHTTP = false
		retryDue = false

		batch, hasChPrefix, chStateGen, chSentSelfID, snapDirtyGen, batchSeq := b.popNextBatch()
		if len(batch) == 0 {
			b.mu.Lock()
			b.flushedSeq = batchSeq
			b.resolveFlushWaitersLocked(batchSeq, true)
			b.mu.Unlock()
			continue
		}

		retryErr, hadSuccess := b.deliverBatch(ctx, batch, hasChPrefix, chStateGen, chSentSelfID, snapDirtyGen)
		if retryErr != nil {
			if ctx.Err() != nil {
				return
			}
			if hadSuccess {
				retryBackoff = b.retryInitial
			} else {
				retryBackoff = nextRetryDelay(retryBackoff, b.retryInitial, b.retryMax)
			}
			// Unblock single-round Flush() callers after an unsuccessful attempt, while keeping Drain()
			// waiters waiting across backoff retries until empty, offline, ctx.Done, or Close (M1).
			b.mu.Lock()
			b.resolveFlushWaitersLocked(batchSeq, false)
			b.mu.Unlock()

			retryFromHTTP = true
			retryTimer = time.NewTimer(addJitter(retryBackoff, b.retryMax))
			retryCh = retryTimer.C
			continue
		}

		// Batch delivered cleanly (or poison pill isolated & dropped): reset backoff.
		retryBackoff = 0
		var needOverflowResync bool
		b.mu.Lock()
		if len(b.pending) == 0 && !b.channelDirty {
			if b.overflowed {
				b.overflowed = false
				needOverflowResync = true
			}
			if !needOverflowResync || b.onOverflow == nil {
				b.flushedSeq = batchSeq
				b.resolveFlushWaitersLocked(batchSeq, true)
			}
		}
		b.mu.Unlock()

		if needOverflowResync && b.onOverflow != nil {
			// Invoke before resolving Flush waiters so any fullSyncRequired enqueued by onOverflow
			// is drained in the next iteration before Flush() returns!
			b.onOverflow(ctx)
		}
		// Leave coalesceDue=false: full batches (>=maxBatchSize) and Flush() waiters still drain immediately,
		// while partial tails (<maxBatchSize) coalesce up to flushWindow to prevent burst 429s.
	}
}

func (b *EventBatcher) popNextBatch() (batch []model.Event, hasChPrefix bool, chStateGen uint64, chSentSelfID bool, snapDirtyGen uint64, batchSeq uint64) {
	b.mu.Lock()
	dirty := b.channelDirty
	snapDirtyGen = b.channelDirtyGen
	b.mu.Unlock()

	var chEv model.Event
	if b.buildChEv != nil {
		if ev, gen, sentSelf, ok := b.buildChEv(dirty); ok {
			chEv = ev
			chStateGen = gen
			chSentSelfID = sentSelf
			hasChPrefix = true
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	batchSeq = b.enqueuedSeq
	batchBytes := len(`{"events":[]}`)
	budget := b.maxBatchSize

	if hasChPrefix {
		batch = append(batch, chEv)
		batchBytes += eventEncodedSize(chEv)
		budget--
	}

	take := 0
	for take < budget && take < len(b.pending) {
		evSize := eventEncodedSize(b.pending[take])
		extra := evSize
		if len(batch) > 0 {
			extra++ // JSON array comma separator
		}
		if len(batch) > 0 && batchBytes+extra > b.maxBatchBytes {
			break
		}
		batch = append(batch, b.pending[take])
		batchBytes += extra
		take++
	}

	if take > 0 {
		if take >= len(b.pending) {
			b.pending = nil
		} else {
			rest := make([]model.Event, len(b.pending)-take)
			copy(rest, b.pending[take:])
			b.pending = rest
		}
	}

	return batch, hasChPrefix, chStateGen, chSentSelfID, snapDirtyGen, batchSeq
}

func (b *EventBatcher) requeueFront(events []model.Event, hasChPrefix bool) {
	pendingPart := events
	if hasChPrefix && len(pendingPart) > 0 {
		// channel.updated is rebuilt fresh from live state; never re-queue it into pending.
		pendingPart = pendingPart[1:]
	}
	if len(pendingPart) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	combined := make([]model.Event, 0, len(pendingPart)+len(b.pending))
	combined = append(combined, pendingPart...)
	combined = append(combined, b.pending...)
	b.pending = combined
	if len(b.pending) > b.maxPending {
		b.trimPendingOverflowLocked()
	}
}

func (b *EventBatcher) clearChannelDirtyIfCurrent(snapDirtyGen, chStateGen uint64, chSentSelfID, forceClear bool) {
	stillCurrent := true
	if !forceClear && b.onChEvSent != nil {
		stillCurrent = b.onChEvSent(chStateGen, chSentSelfID)
	}
	b.mu.Lock()
	if stillCurrent && b.channelDirtyGen == snapDirtyGen {
		b.channelDirty = false
	}
	b.mu.Unlock()
}

func (b *EventBatcher) deliverBatch(
	ctx context.Context,
	batch []model.Event,
	hasChPrefix bool,
	chStateGen uint64,
	chSentSelfID bool,
	snapDirtyGen uint64,
) (retryErr error, hadSuccess bool) {
	unsent, unsentHasCh, retryErr, hadSuccess := b.deliverOrBisect(ctx, batch, hasChPrefix, chStateGen, chSentSelfID, snapDirtyGen)
	if len(unsent) > 0 {
		b.requeueFront(unsent, unsentHasCh)
	}
	return retryErr, hadSuccess
}

func (b *EventBatcher) deliverOrBisect(
	ctx context.Context,
	events []model.Event,
	hasChPrefix bool,
	chStateGen uint64,
	chSentSelfID bool,
	snapDirtyGen uint64,
) (unsent []model.Event, unsentHasCh bool, retryErr error, hadSuccess bool) {
	if len(events) == 0 {
		return nil, false, nil, false
	}

	results, err := b.reportFunc(ctx, events)
	k := min(len(results), len(events))
	if k > 0 {
		hadSuccess = true
		if hasChPrefix {
			b.clearChannelDirtyIfCurrent(snapDirtyGen, chStateGen, chSentSelfID, false)
		}
		if b.onResults != nil {
			b.onResults(ctx, events[:k], results[:k])
		}
	}

	if err == nil {
		if k == len(events) {
			return nil, false, nil, true
		}
		// Partial results without explicit error: treat remaining tail as retryable.
		return events[k:], hasChPrefix && k == 0, errors.ErrUpstream.New("incomplete event results"), hadSuccess
	}

	rem := events[k:]
	remHasCh := hasChPrefix && k == 0
	if len(rem) == 0 {
		return nil, false, nil, hadSuccess
	}

	// Retryable errors (401, 403, 404, 429, 5xx, ErrUnavailable, network/timeout): NEVER drop events!
	if !isPermanentEventError(err) {
		return rem, remHasCh, err, hadSuccess
	}

	// Permanent (event-self) error: HTTP 400, HTTP 413, or SDK ErrInvalidArgument.
	// Isolate poison-pill event(s) via binary search (Opus R2 §3 #1 & #2).
	if len(rem) == 1 {
		b.logger.Warn().
			Err(err).
			Str("event_type", rem[0].Type).
			Msg("dropping poison-pill event after permanent error")
		if remHasCh {
			b.clearChannelDirtyIfCurrent(snapDirtyGen, chStateGen, chSentSelfID, true)
		}
		return nil, false, nil, hadSuccess
	}

	if ctx.Err() != nil {
		return rem, remHasCh, ctx.Err(), hadSuccess
	}

	mid := len(rem) / 2
	left := rem[:mid]
	right := rem[mid:]

	leftUnsent, leftUnsentCh, leftRetryErr, leftOK := b.deliverOrBisect(ctx, left, remHasCh, chStateGen, chSentSelfID, snapDirtyGen)
	hadSuccess = hadSuccess || leftOK
	if leftRetryErr != nil {
		combined := make([]model.Event, 0, len(leftUnsent)+len(right))
		combined = append(combined, leftUnsent...)
		combined = append(combined, right...)
		return combined, leftUnsentCh, leftRetryErr, hadSuccess
	}

	rightUnsent, rightUnsentCh, rightRetryErr, rightOK := b.deliverOrBisect(ctx, right, false, chStateGen, chSentSelfID, snapDirtyGen)
	hadSuccess = hadSuccess || rightOK
	return rightUnsent, rightUnsentCh, rightRetryErr, hadSuccess
}

// isPermanentEventError classifies ONLY event-self permanent errors (Opus R2 §3 Wave 1a #1):
// HTTP 400, HTTP 413, and SDK local ErrInvalidArgument.
// Auth/offline/not-found/rate-limit/5xx errors (401, 403, 404, 429, 5xx, ErrUnavailable) are ALL retryable!
func isPermanentEventError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *channelhttp.StatusError
	if stderrors.As(err, &statusErr) {
		return statusErr.Status == http.StatusBadRequest ||
			statusErr.Status == http.StatusRequestEntityTooLarge
	}
	return errors.Is(err, errors.ErrInvalidArgument)
}

func nextRetryDelay(cur, initial, maxDelay time.Duration) time.Duration {
	if cur <= 0 {
		return initial
	}
	next := cur * 2
	if next > maxDelay {
		return maxDelay
	}
	return next
}

func addJitter(d, maxDelay time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	if maxDelay > 0 && d >= maxDelay {
		return maxDelay
	}
	// +0..25% jitter to prevent synchronized retry bursts, strictly clamped to <= maxDelay (M3).
	extra := time.Duration(rand.Int64N(int64(d/4) + 1))
	out := d + extra
	if maxDelay > 0 && out > maxDelay {
		return maxDelay
	}
	return out
}

// syncDeltaRecovery enforces N1 deduplicated fullSyncRequired recovery for BOTH UserService and BotService,
// routing all recovery notifications through the shared EventBatcher worker (M4).
type syncDeltaRecovery struct {
	store    *store.Store
	events   *EventBatcher
	backoffs []time.Duration

	mu          sync.Mutex
	active      bool
	inFlight    bool
	inFlightSeq int64
	attempt     int
	seq         int64
	timer       *time.Timer
}

func newSyncDeltaRecovery(st *store.Store, events *EventBatcher, backoffs []time.Duration) *syncDeltaRecovery {
	if len(backoffs) == 0 {
		backoffs = defaultSyncDeltaBackoffs
	}
	cp := make([]time.Duration, len(backoffs))
	copy(cp, backoffs)
	return &syncDeltaRecovery{
		store:    st,
		events:   events,
		backoffs: cp,
	}
}

func (r *syncDeltaRecovery) backoffFor(attempt int) time.Duration {
	if len(r.backoffs) == 0 {
		return 500 * time.Millisecond
	}
	if attempt >= len(r.backoffs) {
		return r.backoffs[len(r.backoffs)-1]
	}
	return r.backoffs[attempt]
}

// Schedule schedules at most ONE pending fullSyncRequired notification after the initial N1 backoff.
func (r *syncDeltaRecovery) Schedule(seq int64) {
	if r == nil || r.events == nil {
		return
	}
	r.mu.Lock()
	if seq > r.seq {
		r.seq = seq
	}
	if r.active {
		r.mu.Unlock()
		return
	}
	r.active = true
	r.inFlight = false
	r.attempt = 0
	delay := r.backoffFor(0)
	r.timer = time.AfterFunc(delay, r.enqueueOnce)
	r.mu.Unlock()
}

// ScheduleImmediate enqueues one deduplicated fullSyncRequired notification immediately through EventBatcher
// (used on overflow recovery so the notification drains without waiting for the initial conflict delay).
func (r *syncDeltaRecovery) ScheduleImmediate(ctx context.Context, seq int64) {
	if r == nil || r.events == nil {
		return
	}
	r.mu.Lock()
	if seq > r.seq {
		r.seq = seq
	}
	if r.active {
		if r.inFlight {
			r.mu.Unlock()
			return
		}
		if r.timer != nil {
			r.timer.Stop()
			r.timer = nil
		}
		r.inFlight = true
		targetSeq := r.seq
		r.mu.Unlock()
		r.enqueueSeq(ctx, targetSeq)
		return
	}
	r.active = true
	r.inFlight = true
	r.attempt = 0
	targetSeq := r.seq
	r.mu.Unlock()
	r.enqueueSeq(ctx, targetSeq)
}

func (r *syncDeltaRecovery) enqueueOnce() {
	r.mu.Lock()
	if !r.active || r.inFlight {
		r.mu.Unlock()
		return
	}
	r.inFlight = true
	r.timer = nil
	targetSeq := r.seq
	r.mu.Unlock()

	r.enqueueSeq(context.Background(), targetSeq)
}

func (r *syncDeltaRecovery) enqueueSeq(ctx context.Context, targetSeq int64) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.store != nil {
		if curSeq, err := r.store.DirectorySeq(ctx); err == nil && curSeq > targetSeq {
			targetSeq = curSeq
		}
	}
	if targetSeq < 1 {
		targetSeq = 1
	}
	r.mu.Lock()
	if !r.active {
		r.mu.Unlock()
		return
	}
	if targetSeq > r.seq {
		r.seq = targetSeq
	}
	r.inFlightSeq = targetSeq
	r.mu.Unlock()

	ev, err := morningchannel.SyncDeltaEvent(model.SyncDelta{
		Seq:              targetSeq,
		FullSyncRequired: true,
	})
	if err != nil {
		r.Clear()
		return
	}
	r.events.Enqueue(ev)
}

// HandleResults processes confirmed EventBatcher results for sync.delta events (M4 / N1).
// Normal sync.delta conflicts only merge pending seq and schedule a timer when no recovery is active;
// ONLY a recovery (fullSyncRequired:true) result may complete or advance an in-flight recovery attempt.
func (r *syncDeltaRecovery) HandleResults(ctx context.Context, sent []model.Event, results []model.EventResult) {
	if r == nil {
		return
	}
	for i, ev := range sent {
		if ev.Type != "sync.delta" || i >= len(results) {
			continue
		}
		evSeq, isRecovery := parseSyncDeltaMeta(ev)
		status := model.SyncStatus(results[i].Notification)

		if isRecovery {
			switch status {
			case model.SyncAccepted, model.SyncDuplicate:
				r.onRecoveryConfirmed(evSeq)
			default: // SyncConflict, SyncRejected, or unknown
				var curSeq int64
				if r.store != nil {
					curSeq, _ = r.store.DirectorySeq(ctx)
				}
				r.onRecoveryFailed(max(curSeq, evSeq))
			}
			continue
		}

		// Normal (fullSyncRequired=false) sync.delta result:
		switch status {
		case model.SyncAccepted, model.SyncDuplicate:
			r.onNormalAccepted(evSeq)
		case model.SyncConflict:
			var curSeq int64
			if r.store != nil {
				curSeq, _ = r.store.DirectorySeq(ctx)
			}
			r.onNormalConflict(max(curSeq, evSeq))
		}
	}
}

func (r *syncDeltaRecovery) onNormalAccepted(evSeq int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active || r.inFlight {
		return
	}
	if evSeq >= r.seq {
		if r.timer != nil {
			r.timer.Stop()
			r.timer = nil
		}
		r.active = false
		r.attempt = 0
	}
}

func (r *syncDeltaRecovery) onNormalConflict(seq int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if seq > r.seq {
		r.seq = seq
	}
	// M4: Never clear inFlight or arm a second timer while a recovery is already active (scheduled or in-flight).
	if r.active || r.inFlight || r.timer != nil {
		return
	}
	r.active = true
	r.inFlight = false
	r.inFlightSeq = 0
	r.attempt = 0
	r.timer = time.AfterFunc(r.backoffFor(0), r.enqueueOnce)
}

func (r *syncDeltaRecovery) onRecoveryConfirmed(confirmedSeq int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inFlight = false
	r.inFlightSeq = 0
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	// If a newer normal conflict arrived with a higher seq while this recovery was in flight,
	// schedule one clean follow-up recovery for the newer seq; otherwise mark fully recovered.
	if r.active && r.seq > confirmedSeq {
		r.attempt = 0
		r.timer = time.AfterFunc(r.backoffFor(0), r.enqueueOnce)
		return
	}
	r.active = false
	r.attempt = 0
}

func (r *syncDeltaRecovery) onRecoveryFailed(seq int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if seq > r.seq {
		r.seq = seq
	}
	r.active = true
	r.inFlight = false
	r.inFlightSeq = 0
	r.attempt++
	if r.timer != nil {
		r.timer.Stop()
	}
	r.timer = time.AfterFunc(r.backoffFor(r.attempt), r.enqueueOnce)
}

// HandleOverflow triggers immediate deduplicated fullSyncRequired recovery after queue overflow.
func (r *syncDeltaRecovery) HandleOverflow(ctx context.Context) {
	if r == nil || r.store == nil {
		return
	}
	if seq, err := r.store.DirectorySeq(ctx); err == nil && seq > 0 {
		r.ScheduleImmediate(ctx, seq)
	}
}

// Clear stops any pending recovery timer and resets active state.
func (r *syncDeltaRecovery) Clear() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	r.active = false
	r.inFlight = false
	r.inFlightSeq = 0
	r.attempt = 0
	r.mu.Unlock()
}

func parseSyncDeltaMeta(ev model.Event) (seq int64, fullSyncRequired bool) {
	if ev.Type != "sync.delta" || len(ev.Data) == 0 {
		return 0, false
	}
	var d struct {
		Seq              int64 `json:"seq"`
		FullSyncRequired bool  `json:"fullSyncRequired"`
	}
	if json.Unmarshal(ev.Data, &d) != nil {
		return 0, false
	}
	return d.Seq, d.FullSyncRequired
}
