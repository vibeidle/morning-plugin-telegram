package mtproto

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	updhook "github.com/gotd/td/telegram/updates/hook"
	"github.com/gotd/td/tg"
)

const (
	// DefaultInteractiveFloodWaitMax is the max FLOOD_WAIT automatically slept once on interactive paths (N2).
	DefaultInteractiveFloodWaitMax = 30 * time.Second
	// DefaultBackgroundFloodWaitMax is the max FLOOD_WAIT waited in background before switching to flood_wait state (N2).
	DefaultBackgroundFloodWaitMax = 300 * time.Second
)

type interactiveCtxKey struct{}

// WithInteractive marks ctx as an interactive user/agent RPC call (FLOOD_WAIT <= 30s waits once, >30s fails fast).
func WithInteractive(ctx context.Context) context.Context {
	return context.WithValue(ctx, interactiveCtxKey{}, true)
}

// IsInteractive reports whether ctx was marked interactive via WithInteractive.
func IsInteractive(ctx context.Context) bool {
	v, _ := ctx.Value(interactiveCtxKey{}).(bool)
	return v
}

// FloodWaitError wraps a Telegram FLOOD_WAIT error with its structured retry duration.
type FloodWaitError struct {
	RetryAfterSeconds int
	Err               error
}

func (e *FloodWaitError) Error() string {
	return fmt.Sprintf("flood wait (%ds): %v", e.RetryAfterSeconds, e.Err)
}

func (e *FloodWaitError) Unwrap() error {
	return e.Err
}

// RetryAfterSeconds extracts retry-after seconds if err wraps *FloodWaitError or tgerr FLOOD_WAIT.
func RetryAfterSeconds(err error) (int, bool) {
	var fwe *FloodWaitError
	if errors.As(err, &fwe) {
		return fwe.RetryAfterSeconds, true
	}
	if d, ok := telegram.AsFloodWait(err); ok {
		secs := int(d.Seconds())
		if secs < 1 {
			secs = 1
		}
		return secs, true
	}
	return 0, false
}

// UpdateSink is the subset of *updates.Manager bound into LateUpdateHook after user.New returns (M8).
type UpdateSink interface {
	Handle(ctx context.Context, u tg.UpdatesClass) error
	HandleAffected(ctx context.Context, channelID int64, pts, ptsCount int) error
}

// LateUpdateHook bridges telegram.Options.Middlewares (fixed before user.New) to u.Updates()
// (created inside user.New) strictly satisfying SPEC §3.2 M8 and C3:
//   - Bound immediately after user.New returns via Bind(u.Updates()).
//   - C3 anti-resending invariant: any error returned by the update manager is logged and
//     forwarded asynchronously to onApplyError (to trigger account supervisor restart),
//     and NEVER returned to the RPC caller!
type LateUpdateHook struct {
	sink         atomic.Pointer[UpdateSink]
	logger       zerolog.Logger
	onApplyError func(err error)
}

var _ updhook.AffectedHandler = (*LateUpdateHook)(nil)

// NewLateUpdateHook creates an unbound LateUpdateHook ready to pass to telegram.Options.Middlewares.
func NewLateUpdateHook(logger zerolog.Logger, onApplyError func(err error)) *LateUpdateHook {
	return &LateUpdateHook{
		logger:       logger,
		onApplyError: onApplyError,
	}
}

// Bind connects the hook to the live updates manager immediately after user.New returns.
func (h *LateUpdateHook) Bind(sink UpdateSink) {
	if sink == nil {
		return
	}
	h.sink.Store(&sink)
}

// Bound reports whether Bind has been called.
func (h *LateUpdateHook) Bound() bool {
	return h.sink.Load() != nil
}

// Handle implements updhook.UpdateHook callback.
// C3: NEVER returns an error to the RPC invoker after a Telegram RPC succeeded.
func (h *LateUpdateHook) Handle(ctx context.Context, u tg.UpdatesClass) error {
	ptr := h.sink.Load()
	if ptr == nil || *ptr == nil {
		return nil
	}
	if err := (*ptr).Handle(ctx, u); err != nil {
		h.logger.Error().Err(err).Msg("late update hook apply failed; requesting async supervisor restart (C3)")
		if h.onApplyError != nil {
			go h.onApplyError(err)
		}
	}
	return nil
}

// HandleAffected implements updhook.AffectedHandler.
// C3: NEVER returns an error to the RPC invoker after a Telegram RPC succeeded.
func (h *LateUpdateHook) HandleAffected(ctx context.Context, channelID int64, pts, ptsCount int) error {
	ptr := h.sink.Load()
	if ptr == nil || *ptr == nil {
		return nil
	}
	if err := (*ptr).HandleAffected(ctx, channelID, pts, ptsCount); err != nil {
		h.logger.Error().Err(err).Int64("channel_id", channelID).Msg("late affected hook apply failed; requesting async supervisor restart (C3)")
		if h.onApplyError != nil {
			go h.onApplyError(err)
		}
	}
	return nil
}

// MiddlewareOptions configures the 5-layer MTProto middleware chain (SPEC §3.2 M8 & N2).
type MiddlewareOptions struct {
	Logger              zerolog.Logger
	LateHook            *LateUpdateHook
	RateLimitPerSec     float64       // defaults to 20 req/s
	RateLimitBurst      int           // defaults to 40
	InteractiveFloodMax time.Duration // defaults to 30s
	BackgroundFloodMax  time.Duration // defaults to 300s
	Now                 func() time.Time
	Sleep               func(ctx context.Context, d time.Duration) error
	OnFrozen            func(err error)
	OnAuthLost          func(err error)
	OnLongFloodWait     func(until time.Time, err error)
}

// BuildMiddlewares returns the canonical MTProto middleware chain in exact SPEC §3.2 order:
// Logging -> RateLimit -> FloodWait -> updhook.UpdateHook(late.Handle) -> updhook.AffectedHook(late).
func BuildMiddlewares(opts MiddlewareOptions) []telegram.Middleware {
	if opts.RateLimitPerSec <= 0 {
		opts.RateLimitPerSec = 20
	}
	if opts.RateLimitBurst <= 0 {
		opts.RateLimitBurst = 40
	}
	if opts.InteractiveFloodMax <= 0 {
		opts.InteractiveFloodMax = DefaultInteractiveFloodWaitMax
	}
	if opts.BackgroundFloodMax <= 0 {
		opts.BackgroundFloodMax = DefaultBackgroundFloodWaitMax
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Sleep == nil {
		opts.Sleep = sleepContext
	}
	if opts.LateHook == nil {
		opts.LateHook = NewLateUpdateHook(opts.Logger, nil)
	}

	return []telegram.Middleware{
		loggingMiddleware{logger: opts.Logger},
		newTokenBucketMiddleware(opts.RateLimitPerSec, opts.RateLimitBurst, opts.Now, opts.Sleep),
		&floodWaitMiddleware{
			logger:              opts.Logger,
			interactiveFloodMax: opts.InteractiveFloodMax,
			backgroundFloodMax:  opts.BackgroundFloodMax,
			now:                 opts.Now,
			sleep:               opts.Sleep,
			onFrozen:            opts.OnFrozen,
			onAuthLost:          opts.OnAuthLost,
			onLongFloodWait:     opts.OnLongFloodWait,
		},
		updhook.UpdateHook(opts.LateHook.Handle),
		updhook.AffectedHook(opts.LateHook),
	}
}

type loggingMiddleware struct {
	logger zerolog.Logger
}

func (m loggingMiddleware) Handle(next tg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		start := time.Now()
		err := next.Invoke(ctx, input, output)
		if err != nil {
			m.logger.Debug().Err(err).Dur("took", time.Since(start)).Str("rpc", rpcName(input)).Msg("mtproto rpc failed")
		}
		return err
	}
}

func rpcName(input bin.Encoder) string {
	if named, ok := input.(interface{ TypeName() string }); ok {
		return named.TypeName()
	}
	return fmt.Sprintf("%T", input)
}

type tokenBucketMiddleware struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
}

func newTokenBucketMiddleware(rate float64, burst int, now func() time.Time, sleep func(context.Context, time.Duration) error) *tokenBucketMiddleware {
	return &tokenBucketMiddleware{
		rate:   rate,
		burst:  float64(burst),
		tokens: float64(burst),
		last:   now(),
		now:    now,
		sleep:  sleep,
	}
}

func (m *tokenBucketMiddleware) Handle(next tg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		for {
			wait := m.take()
			if wait <= 0 {
				break
			}
			if err := m.sleep(ctx, wait); err != nil {
				return err
			}
		}
		return next.Invoke(ctx, input, output)
	}
}

func (m *tokenBucketMiddleware) take() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	elapsed := now.Sub(m.last).Seconds()
	if elapsed > 0 {
		m.tokens = min(m.burst, m.tokens+elapsed*m.rate)
		m.last = now
	}
	if m.tokens >= 1 {
		m.tokens--
		return 0
	}
	needed := (1 - m.tokens) / m.rate
	return time.Duration(needed * float64(time.Second))
}

type floodWaitMiddleware struct {
	logger              zerolog.Logger
	interactiveFloodMax time.Duration
	backgroundFloodMax  time.Duration
	now                 func() time.Time
	sleep               func(ctx context.Context, d time.Duration) error
	onFrozen            func(err error)
	onAuthLost          func(err error)
	onLongFloodWait     func(until time.Time, err error)

	cooldownMu      sync.Mutex
	bgCooldownUntil time.Time
}

var errBackgroundFloodCooldown = errors.New("background requests paused during flood_wait cooldown")

func (m *floodWaitMiddleware) checkBackgroundCooldown() (int, bool) {
	m.cooldownMu.Lock()
	defer m.cooldownMu.Unlock()
	if m.bgCooldownUntil.IsZero() {
		return 0, false
	}
	now := m.now()
	if !now.Before(m.bgCooldownUntil) {
		m.bgCooldownUntil = time.Time{}
		return 0, false
	}
	rem := int(m.bgCooldownUntil.Sub(now).Seconds())
	if rem < 1 {
		rem = 1
	}
	return rem, true
}

func (m *floodWaitMiddleware) setBackgroundCooldown(until time.Time) {
	m.cooldownMu.Lock()
	if until.After(m.bgCooldownUntil) {
		m.bgCooldownUntil = until
	}
	m.cooldownMu.Unlock()
}

func (m *floodWaitMiddleware) Handle(next tg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		// M14: Enforce active background flood_wait cooldown until floodWaitUntil elapses.
		if !IsInteractive(ctx) {
			if rem, active := m.checkBackgroundCooldown(); active {
				return &FloodWaitError{
					RetryAfterSeconds: rem,
					Err:               errBackgroundFloodCooldown,
				}
			}
		}

		err := next.Invoke(ctx, input, output)
		if err == nil {
			return nil
		}

		// SPEC §3.2 N2: MUST check IsFrozen FIRST! FROZEN_METHOD_INVALID (420) is NEVER FLOOD_WAIT and MUST NOT retry.
		if telegram.IsFrozen(err) {
			if m.onFrozen != nil {
				m.onFrozen(err)
			}
			return err
		}

		// Auth lost errors -> auth_expired, never retry.
		if telegram.IsAuthLost(err) {
			if m.onAuthLost != nil {
				m.onAuthLost(err)
			}
			return err
		}

		wait, isFlood := telegram.AsFloodWait(err)
		if !isFlood {
			return err
		}

		secs := int(wait.Seconds())
		if secs < 1 {
			secs = 1
		}

		if IsInteractive(ctx) {
			if wait > m.interactiveFloodMax {
				return &FloodWaitError{RetryAfterSeconds: secs, Err: err}
			}
			if sleepErr := m.sleep(ctx, wait); sleepErr != nil {
				return sleepErr
			}
			retryErr := next.Invoke(ctx, input, output)
			if retryErr == nil {
				return nil
			}
			if telegram.IsFrozen(retryErr) {
				if m.onFrozen != nil {
					m.onFrozen(retryErr)
				}
				return retryErr
			}
			if telegram.IsAuthLost(retryErr) {
				if m.onAuthLost != nil {
					m.onAuthLost(retryErr)
				}
				return retryErr
			}
			if retryWait, ok := telegram.AsFloodWait(retryErr); ok {
				rSecs := int(retryWait.Seconds())
				if rSecs < 1 {
					rSecs = 1
				}
				return &FloodWaitError{RetryAfterSeconds: rSecs, Err: retryErr}
			}
			return retryErr
		}

		// Background path: loop so if a short wait (<=300s) retries and hits a long FLOOD_WAIT (>300s),
		// we still set bgCooldownUntil, notify onLongFloodWait, and block subsequent background calls (M14)!
		const maxBgShortRetries = 3
		for retry := 0; ; retry++ {
			if wait > m.backgroundFloodMax {
				until := m.now().Add(wait)
				m.setBackgroundCooldown(until)
				if m.onLongFloodWait != nil {
					m.onLongFloodWait(until, err)
				}
				return &FloodWaitError{RetryAfterSeconds: secs, Err: err}
			}
			if retry >= maxBgShortRetries {
				return &FloodWaitError{RetryAfterSeconds: secs, Err: err}
			}
			if sleepErr := m.sleep(ctx, wait); sleepErr != nil {
				return sleepErr
			}
			err = next.Invoke(ctx, input, output)
			if err == nil {
				return nil
			}
			if telegram.IsFrozen(err) {
				if m.onFrozen != nil {
					m.onFrozen(err)
				}
				return err
			}
			if telegram.IsAuthLost(err) {
				if m.onAuthLost != nil {
					m.onAuthLost(err)
				}
				return err
			}
			wait, isFlood = telegram.AsFloodWait(err)
			if !isFlood {
				return err
			}
			secs = int(wait.Seconds())
			if secs < 1 {
				secs = 1
			}
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
