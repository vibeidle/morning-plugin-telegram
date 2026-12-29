package channel

import (
	"context"
	"sync"
	"time"

	morningchannel "github.com/vibeidle/morning/pkg/channel"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

const historySignalDebounce = 250 * time.Millisecond

// historySignalCoalescer coalesces per-sessionID telegram.session_state.updated { changed: ["history"] }
// events with 250ms debounce so gap/tooLong/silent-history writes refresh open UI windows without storms (SPEC v3 §1.4.5 / M15).
type historySignalCoalescer struct {
	u      *UserService
	mu     sync.Mutex
	closed bool
	timers map[string]*time.Timer
}

func newHistorySignalCoalescer(u *UserService) *historySignalCoalescer {
	return &historySignalCoalescer{
		u:      u,
		timers: make(map[string]*time.Timer),
	}
}

func (c *historySignalCoalescer) Schedule(sessionID string) {
	if sessionID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if _, exists := c.timers[sessionID]; exists {
		return
	}
	c.timers[sessionID] = time.AfterFunc(historySignalDebounce, func() {
		c.mu.Lock()
		delete(c.timers, sessionID)
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return
		}
		bgCtx := c.u.runContext()
		if bgCtx.Err() != nil {
			return
		}
		c.u.emitEvent(bgCtx, func() (model.Event, error) {
			return morningchannel.NewEvent(contract.EventSessionStateUpdated, map[string]any{
				"sessionID": sessionID,
				"changed":   []string{"history"},
			})
		})
	})
}

func (c *historySignalCoalescer) Stop() {
	c.mu.Lock()
	c.closed = true
	for k, t := range c.timers {
		t.Stop()
		delete(c.timers, k)
	}
	c.mu.Unlock()
}

// scheduleHistoryChangedSignal schedules a coalesced M15 history-changed event for sessionID.
func (u *UserService) scheduleHistoryChangedSignal(sessionID string) {
	if u.historySignals != nil {
		u.historySignals.Schedule(sessionID)
	}
}

// emitInsertedMessageOrHistorySignal implements R2-3 #2 / M15: when a newly inserted message is
// persisted (via readReconciler TopMappedMessage or onIncomingMessage), emit message.created if
// within the 10-minute realtime window, otherwise emit a coalesced "history" state signal.
func (u *UserService) emitInsertedMessageOrHistorySignal(ctx context.Context, sessionID string, rec store.MessageRecord) {
	if !rec.Visible || rec.IsDeleted {
		return
	}
	conv, _, _ := u.store.GetConversation(ctx, sessionID)
	var scheduleBackfill func()
	hydrated := u.hydrateMessageListCore(ctx, sessionID, conv.Title, []store.MessageRecord{rec}, false, true, &scheduleBackfill)
	modelMsg := mapper.RecordToModelMessage(rec, conv.Title)
	if len(hydrated) == 1 {
		modelMsg = hydrated[0]
	}
	if u.isWithinRealtimeWindow(modelMsg.Time) {
		u.emitMessageEventIfNotDeleted(ctx, sessionID, rec.MsgID, func() (model.Event, error) {
			return morningchannel.MessageCreated(modelMsg)
		})
	} else {
		u.scheduleHistoryChangedSignal(sessionID)
	}
	if scheduleBackfill != nil {
		scheduleBackfill()
	}
}
