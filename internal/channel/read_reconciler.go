package channel

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	morningchannel "github.com/vibeidle/morning/pkg/channel"
	"github.com/vibeidle/morning/pkg/errors"

	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

const (
	reconcileDebounceDelay = 250 * time.Millisecond
	reconcileRefetchDelay  = 300 * time.Millisecond
	reconcileMaxRetries    = 5
)

var reconcileRetryBackoffs = []time.Duration{
	1 * time.Second,
	2 * time.Second,
	5 * time.Second,
	15 * time.Second,
	30 * time.Second,
}

// ServerReadApplyResult summarizes the outcome of applyServerDialogReadState / applyServerTopicReadState (SPEC v3 §1.3.3 / R2-3).
type ServerReadApplyResult struct {
	Changed     bool
	Refetch     bool // srv.TopMessage < local.LastMsgID on first observation -> capped 1 refetch
	RepushRead  bool // local read_inbox_max_id > srv.ReadInboxMaxID -> repush MarkRead / MarkTopicRead
	TopInserted bool // TopMappedMessage was newly inserted -> emit message.created or history signal after commit
	InsertedMsg store.MessageRecord
	LocalTop    int64 // local LastMsgID / LastReplyMsgID observed inside the apply tx (for M6 Refetch handoff)
}

type observedTopState struct {
	serverTop int64
	localTop  int64
}

type readReconciler struct {
	u *UserService

	mu                 sync.Mutex
	closed             bool
	dialogTimers       map[string]*time.Timer
	dialogTimerGen     map[string]uint64
	dialogIsBackoff    map[string]bool
	dialogBusy         map[string]bool
	dialogDoneCh       map[string]chan struct{}
	dialogAgain        map[string]bool
	dialogRetry        map[string]int
	dialogLast         map[string]time.Time
	dialogTopObs       map[string]observedTopState
	dialogRepush       map[string]int64 // last repushed read_inbox_max_id to avoid infinite repush loops
	dialogChangedSeq   map[string]uint64
	topicSeenDialogSeq map[string]uint64

	topicTimers   map[string]*time.Timer
	topicTimerGen map[string]uint64
	topicPending  map[string]map[int]struct{}
	topicBusy     map[string]bool
	topicRetry    map[string]int
	topicTopObs   map[string]observedTopState // key: sessionID:topicID
	topicRepush   map[string]int64            // key: sessionID:topicID
}

func newReadReconciler(u *UserService) *readReconciler {
	return &readReconciler{
		u:                  u,
		dialogTimers:       make(map[string]*time.Timer),
		dialogTimerGen:     make(map[string]uint64),
		dialogIsBackoff:    make(map[string]bool),
		dialogBusy:         make(map[string]bool),
		dialogDoneCh:       make(map[string]chan struct{}),
		dialogAgain:        make(map[string]bool),
		dialogRetry:        make(map[string]int),
		dialogLast:         make(map[string]time.Time),
		dialogTopObs:       make(map[string]observedTopState),
		dialogRepush:       make(map[string]int64),
		dialogChangedSeq:   make(map[string]uint64),
		topicSeenDialogSeq: make(map[string]uint64),
		topicTimers:        make(map[string]*time.Timer),
		topicTimerGen:      make(map[string]uint64),
		topicPending:       make(map[string]map[int]struct{}),
		topicBusy:          make(map[string]bool),
		topicRetry:         make(map[string]int),
		topicTopObs:        make(map[string]observedTopState),
		topicRepush:        make(map[string]int64),
	}
}

func (r *readReconciler) Stop() {
	r.mu.Lock()
	r.closed = true
	for k, t := range r.dialogTimers {
		t.Stop()
		delete(r.dialogTimers, k)
		delete(r.dialogIsBackoff, k)
		r.dialogTimerGen[k]++
	}
	for k, t := range r.topicTimers {
		t.Stop()
		delete(r.topicTimers, k)
		r.topicTimerGen[k]++
	}
	r.mu.Unlock()
}

// ScheduleDialog coalesces dialog read-state reconciliation for sessionID with 250ms debounce.
func (r *readReconciler) ScheduleDialog(sessionID string) {
	r.scheduleDialogAfter(sessionID, reconcileDebounceDelay, false)
}

// ScheduleDialogIfDue schedules a lightweight reconcile for sessionID if at least cooldown has elapsed (NB #4).
func (r *readReconciler) ScheduleDialogIfDue(sessionID string, cooldown time.Duration) {
	if sessionID == "" {
		return
	}
	now := r.u.now()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	if last, ok := r.dialogLast[sessionID]; ok && now.Sub(last) < cooldown {
		r.mu.Unlock()
		return
	}
	r.dialogLast[sessionID] = now
	r.mu.Unlock()
	r.scheduleDialogAfter(sessionID, reconcileDebounceDelay, false)
}

func (r *readReconciler) scheduleDialogAfter(sessionID string, delay time.Duration, isBackoff bool) {
	if sessionID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if r.dialogBusy[sessionID] {
		r.dialogAgain[sessionID] = true
		return
	}
	if _, exists := r.dialogTimers[sessionID]; exists {
		return
	}
	gen := r.dialogTimerGen[sessionID] + 1
	r.dialogTimerGen[sessionID] = gen
	r.dialogIsBackoff[sessionID] = isBackoff
	r.dialogTimers[sessionID] = time.AfterFunc(delay, func() {
		r.runDialog(sessionID, gen)
	})
}

func (r *readReconciler) runDialog(sessionID string, timerGen uint64) {
	r.mu.Lock()
	// M6: Verify ownership token BEFORE mutating dialogTimers or claiming the task so an
	// already-fired AfterFunc callback racing with awaitOrRunScheduledDialog / Stop is a safe no-op!
	if r.closed || r.dialogTimerGen[sessionID] != timerGen {
		r.mu.Unlock()
		return
	}
	delete(r.dialogTimers, sessionID)
	delete(r.dialogIsBackoff, sessionID)
	if r.dialogBusy[sessionID] {
		r.mu.Unlock()
		return
	}
	r.dialogBusy[sessionID] = true
	r.dialogDoneCh[sessionID] = make(chan struct{})
	r.mu.Unlock()

	r.runDialogClaimed(sessionID)
}

// runDialogClaimed executes a single claimed dialog reconcile pass (caller MUST have set
// dialogBusy[sessionID]=true and dialogDoneCh[sessionID]=make(chan struct{}) under r.mu).
func (r *readReconciler) runDialogClaimed(sessionID string) {
	finishDialog := func() {
		r.mu.Lock()
		r.dialogBusy[sessionID] = false
		if ch := r.dialogDoneCh[sessionID]; ch != nil {
			delete(r.dialogDoneCh, sessionID)
			close(ch)
		}
		r.mu.Unlock()
	}

	bgCtx := r.u.runContext()
	if bgCtx.Err() != nil {
		finishDialog()
		return
	}

	r.u.gapWG.Add(1)
	defer r.u.gapWG.Done()

	err, nextDelay := r.reconcileDialogOnce(bgCtx, sessionID)

	r.mu.Lock()
	r.dialogBusy[sessionID] = false
	if ch := r.dialogDoneCh[sessionID]; ch != nil {
		delete(r.dialogDoneCh, sessionID)
		close(ch)
	}
	r.dialogLast[sessionID] = r.u.now()
	again := r.dialogAgain[sessionID]
	delete(r.dialogAgain, sessionID)
	closed := r.closed
	var retryDelay time.Duration
	if err != nil {
		attempt := r.dialogRetry[sessionID]
		if attempt < reconcileMaxRetries {
			idx := min(attempt, len(reconcileRetryBackoffs)-1)
			retryDelay = reconcileRetryBackoffs[idx]
			r.dialogRetry[sessionID] = attempt + 1
		}
	} else {
		delete(r.dialogRetry, sessionID)
	}
	r.mu.Unlock()

	if closed || bgCtx.Err() != nil {
		return
	}
	if nextDelay > 0 {
		r.scheduleDialogAfter(sessionID, nextDelay, false)
	} else if retryDelay > 0 {
		r.scheduleDialogAfter(sessionID, retryDelay, true)
	} else if again {
		r.scheduleDialogAfter(sessionID, reconcileDebounceDelay, false)
	}
}

// awaitOrRunScheduledDialog coordinates single-flight parent dialog reconciliation with runTopics (M6):
//   - If a dialog reconcile is currently in flight, wait for it to finish (0 extra RPCs);
//   - If a failure-backoff retry timer is pending, respect the backoff delay and do NOT run early;
//   - If a normal coalesce/refetch timer is pending, invalidate its AfterFunc token, consume it, and execute now;
//   - If neither is active, the parent dialog has already settled — do NOT fire a redundant RPC!
func (r *readReconciler) awaitOrRunScheduledDialog(ctx context.Context, sessionID string) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	if r.dialogBusy[sessionID] {
		ch := r.dialogDoneCh[sessionID]
		r.mu.Unlock()
		if ch != nil {
			select {
			case <-ch:
			case <-ctx.Done():
			}
		}
		return
	}
	if t := r.dialogTimers[sessionID]; t != nil {
		if r.dialogIsBackoff[sessionID] {
			// M6: Never skip a scheduled failure backoff delay!
			r.mu.Unlock()
			return
		}
		t.Stop()
		delete(r.dialogTimers, sessionID)
		delete(r.dialogIsBackoff, sessionID)
		r.dialogTimerGen[sessionID]++
		r.dialogBusy[sessionID] = true
		r.dialogDoneCh[sessionID] = make(chan struct{})
		r.mu.Unlock()
		r.runDialogClaimed(sessionID)
		return
	}
	r.mu.Unlock()
}

func (r *readReconciler) reconcileDialogOnce(ctx context.Context, sessionID string) (error, time.Duration) {
	if r.u.requireUpstreamWritable() != nil {
		return nil, 0
	}
	peer, err := tgid.ParseSessionID(sessionID)
	if err != nil {
		return nil, 0
	}
	reconcileCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	srv, err := r.u.backend.FetchPeerDialogReadState(reconcileCtx, peer)
	if err != nil {
		return err, 0
	}
	if len(srv.Users) > 0 {
		_ = r.u.upsertUsersAndEmitDeltas(reconcileCtx, srv.Users)
	}

	r.mu.Lock()
	prevObs := r.dialogTopObs[sessionID]
	r.mu.Unlock()

	res, err := r.u.applyServerDialogReadState(reconcileCtx, sessionID, srv, prevObs)
	if err != nil {
		return err, 0
	}

	if res.Changed {
		r.mu.Lock()
		r.dialogChangedSeq[sessionID]++
		r.mu.Unlock()
		if conv, ok, _ := r.u.store.GetConversation(reconcileCtx, sessionID); ok {
			r.u.emitReadInboxStateUpdated(reconcileCtx, sessionID, "", conv.ReadInboxMaxID, conv.UnreadCount, false, 0, 0)
		}
	}

	if res.RepushRead {
		if conv, ok, _ := r.u.store.GetConversation(reconcileCtx, sessionID); ok && conv.ReadInboxMaxID > 0 {
			r.mu.Lock()
			lastPushed := r.dialogRepush[sessionID]
			shouldPush := conv.ReadInboxMaxID > lastPushed
			r.mu.Unlock()
			if shouldPush {
				// M6: Only record dialogRepush AFTER MarkRead succeeds; propagate transient errors
				// into runDialog's bounded exponential backoff retry loop!
				if mErr := r.u.backend.MarkRead(reconcileCtx, peer, conv.ReadInboxMaxID); mErr != nil {
					return mErr, 0
				}
				r.mu.Lock()
				if conv.ReadInboxMaxID > r.dialogRepush[sessionID] {
					r.dialogRepush[sessionID] = conv.ReadInboxMaxID
				}
				r.mu.Unlock()
				return nil, reconcileRefetchDelay
			}
		}
	}

	if res.Refetch {
		localTop := res.LocalTop
		if localTop == 0 {
			if conv, ok, _ := r.u.store.GetConversation(reconcileCtx, sessionID); ok {
				localTop = conv.LastMsgID
			}
		}
		r.mu.Lock()
		r.dialogTopObs[sessionID] = observedTopState{serverTop: srv.TopMessage, localTop: localTop}
		r.mu.Unlock()
		return nil, reconcileRefetchDelay
	}

	r.mu.Lock()
	delete(r.dialogTopObs, sessionID)
	r.mu.Unlock()
	return nil, 0
}

// RecordDialogObservation records an initial Refetch observation from synchronous session.mark_read
// so the next background reconcile satisfies the 2-identical-observations cap in 2 RPCs total (M6).
func (r *readReconciler) RecordDialogObservation(sessionID string, obs observedTopState) {
	if sessionID == "" {
		return
	}
	r.mu.Lock()
	r.dialogTopObs[sessionID] = obs
	r.mu.Unlock()
}

// RecordTopicObservation records an initial topic Refetch observation from synchronous session.mark_read (M6).
func (r *readReconciler) RecordTopicObservation(sessionID string, topicID int, obs observedTopState) {
	if sessionID == "" || topicID <= 0 {
		return
	}
	obsKey := fmt.Sprintf("%s:%d", sessionID, topicID)
	r.mu.Lock()
	r.topicTopObs[obsKey] = obs
	r.mu.Unlock()
}

// isDialogPending reports whether a dialog reconcile for sessionID is already queued or running.
func (r *readReconciler) isDialogPending(sessionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dialogBusy[sessionID] || r.dialogTimers[sessionID] != nil || r.dialogAgain[sessionID]
}

// ScheduleTopic coalesces forum topic read-state reconciliation for (sessionID, topicID).
// Parent forum dialog reconciliation is handled exclusively by ScheduleDialog / runDialog so parent
// RPCs are always single-flight, coalesced, and covered by bounded exponential backoff (M6).
func (r *readReconciler) ScheduleTopic(sessionID string, topicID int) {
	if sessionID == "" || topicID <= 0 {
		return
	}
	r.scheduleTopicAfter(sessionID, []int{topicID}, reconcileDebounceDelay)
}

func (r *readReconciler) scheduleTopicAfter(sessionID string, topicIDs []int, delay time.Duration) {
	if sessionID == "" || len(topicIDs) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	pending := r.topicPending[sessionID]
	if pending == nil {
		pending = make(map[int]struct{}, len(topicIDs))
		r.topicPending[sessionID] = pending
	}
	for _, id := range topicIDs {
		if id > 0 {
			pending[id] = struct{}{}
		}
	}
	if r.topicBusy[sessionID] {
		return
	}
	if _, exists := r.topicTimers[sessionID]; exists {
		return
	}
	gen := r.topicTimerGen[sessionID] + 1
	r.topicTimerGen[sessionID] = gen
	r.topicTimers[sessionID] = time.AfterFunc(delay, func() {
		r.runTopics(sessionID, gen)
	})
}

func (r *readReconciler) runTopics(sessionID string, timerGen uint64) {
	r.mu.Lock()
	if r.closed || r.topicTimerGen[sessionID] != timerGen {
		r.mu.Unlock()
		return
	}
	delete(r.topicTimers, sessionID)
	if r.topicBusy[sessionID] {
		r.mu.Unlock()
		return
	}
	pendingMap := r.topicPending[sessionID]
	delete(r.topicPending, sessionID)
	if len(pendingMap) == 0 {
		r.mu.Unlock()
		return
	}
	topicIDs := make([]int, 0, len(pendingMap))
	for id := range pendingMap {
		topicIDs = append(topicIDs, id)
	}
	slices.Sort(topicIDs)
	r.topicBusy[sessionID] = true
	r.mu.Unlock()

	bgCtx := r.u.runContext()
	if bgCtx.Err() != nil {
		r.mu.Lock()
		r.topicBusy[sessionID] = false
		r.mu.Unlock()
		return
	}

	r.u.gapWG.Add(1)
	defer r.u.gapWG.Done()

	err, refetchIDs := r.reconcileTopicsOnce(bgCtx, sessionID, topicIDs)

	r.mu.Lock()
	r.topicBusy[sessionID] = false
	closed := r.closed
	morePending := len(r.topicPending[sessionID]) > 0
	var retryDelay time.Duration
	if err != nil {
		attempt := r.topicRetry[sessionID]
		if attempt < reconcileMaxRetries {
			idx := min(attempt, len(reconcileRetryBackoffs)-1)
			retryDelay = reconcileRetryBackoffs[idx]
			r.topicRetry[sessionID] = attempt + 1
		}
	} else {
		delete(r.topicRetry, sessionID)
	}
	r.mu.Unlock()

	if closed || bgCtx.Err() != nil {
		return
	}
	if retryDelay > 0 {
		r.scheduleTopicAfter(sessionID, topicIDs, retryDelay)
	} else if len(refetchIDs) > 0 {
		r.scheduleTopicAfter(sessionID, refetchIDs, reconcileRefetchDelay)
	} else if morePending {
		r.mu.Lock()
		if !r.closed && !r.topicBusy[sessionID] && r.topicTimers[sessionID] == nil {
			gen := r.topicTimerGen[sessionID] + 1
			r.topicTimerGen[sessionID] = gen
			r.topicTimers[sessionID] = time.AfterFunc(reconcileDebounceDelay, func() {
				r.runTopics(sessionID, gen)
			})
		}
		r.mu.Unlock()
	}
}

func (r *readReconciler) reconcileTopicsOnce(ctx context.Context, sessionID string, topicIDs []int) (error, []int) {
	if r.u.requireUpstreamWritable() != nil {
		return nil, nil
	}
	conv, ok, err := r.u.store.GetConversation(ctx, sessionID)
	if err != nil || !ok || !conv.IsForum {
		// M6: Topic reconciler is strictly guarded by conv.IsForum!
		return nil, nil
	}
	peer, err := tgid.ParseSessionID(sessionID)
	if err != nil {
		return nil, nil
	}
	reconcileCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	states, err := r.u.backend.FetchForumTopicsByID(reconcileCtx, peer, topicIDs)
	if err != nil {
		return err, nil
	}

	// M6: Join or consume any scheduled/in-flight single-flight parent dialog reconcile BEFORE emitting
	// combined topic events so parent unreadCount is consistent with ZERO duplicate parent RPCs!
	// Track dialogChangedSeq so even if runDialog completed right before runTopics began, parentChanged
	// still reflects the parent update and emits the combined topic+parent read_inbox event!
	parentChanged := false
	if conv.IsForum {
		r.awaitOrRunScheduledDialog(reconcileCtx, sessionID)
		r.mu.Lock()
		curSeq := r.dialogChangedSeq[sessionID]
		if curSeq != r.topicSeenDialogSeq[sessionID] {
			parentChanged = true
			r.topicSeenDialogSeq[sessionID] = curSeq
		}
		r.mu.Unlock()
	}

	var refetchIDs []int
	for _, st := range states {
		if len(st.Users) > 0 {
			_ = r.u.upsertUsersAndEmitDeltas(reconcileCtx, st.Users)
		}
		obsKey := fmt.Sprintf("%s:%d", sessionID, st.TopicID)
		r.mu.Lock()
		prevObs := r.topicTopObs[obsKey]
		r.mu.Unlock()

		res, aErr := r.u.applyServerTopicReadState(reconcileCtx, sessionID, st, prevObs)
		if aErr != nil {
			return aErr, nil
		}
		if res.Changed || parentChanged {
			latestConv, _, _ := r.u.store.GetConversation(reconcileCtx, sessionID)
			latestTopic, _, _ := r.u.store.GetTopic(reconcileCtx, sessionID, st.SubsessionID)
			var (
				parentReadPtr   *int64
				parentUnreadPtr *int
				topicUnreadPtr  *int
			)
			if !r.isDialogPending(sessionID) {
				pr := latestConv.ReadInboxMaxID
				pu := latestConv.UnreadCount
				parentReadPtr = &pr
				parentUnreadPtr = &pu
			}
			if !res.Refetch && !res.RepushRead {
				v := latestTopic.UnreadCount
				topicUnreadPtr = &v
			}
			r.u.emitReadInboxStateUpdatedPtr(
				reconcileCtx,
				sessionID,
				store.ExternalTopicSubsessionID(st.SubsessionID),
				parentReadPtr,
				parentUnreadPtr,
				true,
				&latestTopic.ReadInboxMaxID,
				topicUnreadPtr,
			)
		}
		if res.RepushRead {
			if latestTopic, ok, _ := r.u.store.GetTopic(reconcileCtx, sessionID, st.SubsessionID); ok && latestTopic.ReadInboxMaxID > 0 {
				r.mu.Lock()
				lastPushed := r.topicRepush[obsKey]
				shouldPush := latestTopic.ReadInboxMaxID > lastPushed
				r.mu.Unlock()
				if shouldPush {
					// M6: Only record topicRepush AFTER MarkTopicRead succeeds; propagate transient error to retry loop!
					if mErr := r.u.backend.MarkTopicRead(reconcileCtx, peer, st.TopicID, latestTopic.ReadInboxMaxID); mErr != nil {
						return mErr, nil
					}
					r.mu.Lock()
					if latestTopic.ReadInboxMaxID > r.topicRepush[obsKey] {
						r.topicRepush[obsKey] = latestTopic.ReadInboxMaxID
					}
					r.mu.Unlock()
					refetchIDs = append(refetchIDs, st.TopicID)
				}
			}
		}
		if res.Refetch {
			localTop := res.LocalTop
			if localTop == 0 {
				if t, ok, _ := r.u.store.GetTopic(reconcileCtx, sessionID, st.SubsessionID); ok {
					localTop = t.LastReplyMsgID
				}
			}
			r.mu.Lock()
			r.topicTopObs[obsKey] = observedTopState{serverTop: st.TopMessage, localTop: localTop}
			r.mu.Unlock()
			refetchIDs = append(refetchIDs, st.TopicID)
		} else {
			r.mu.Lock()
			delete(r.topicTopObs, obsKey)
			r.mu.Unlock()
		}
	}

	return nil, refetchIDs
}

// applyServerDialogReadState is the SINGLE authoritative dialog read-state merger shared by
// readReconciler, session.mark_read, and SyncDirectory (SPEC v3.0-r3 §1.3.3 / M6 / R2-3).
func (u *UserService) applyServerDialogReadState(
	ctx context.Context,
	sessionID string,
	srv mtproto.PeerDialogReadState,
	prevObs observedTopState,
) (ServerReadApplyResult, error) {
	var out ServerReadApplyResult
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		local, ok, gErr := u.store.GetConversation(txCtx, sessionID)
		if gErr != nil || !ok {
			return gErr
		}
		out.LocalTop = local.LastMsgID
		switch {
		case srv.TopMessage > local.LastMsgID:
			// R2-3 #1: Insert gap hole [local.LastMsgID+1, srv.TopMessage-1] BEFORE writing TopMappedMessage.
			if local.LastMsgID > 0 && srv.TopMessage > local.LastMsgID+1 {
				tid := int64(0)
				if local.IsForum && srv.TopMappedMessage != nil {
					tid = store.ThreadIDForConversation(true, srv.TopMappedMessage.Message.SubsessionID)
				}
				if _, hErr := u.store.InsertHoleTx(txCtx, sessionID, tid, local.LastMsgID+1, srv.TopMessage-1, true); hErr != nil {
					return hErr
				}
			}
			// R2-3 #2 & #5: Persist TopMappedMessage (never resurrecting deleted rows, never ignoring errors).
			if srv.TopMappedMessage != nil && srv.TopMappedMessage.Message.MsgID > 0 {
				ex, exOK, getErr := u.store.GetMessage(txCtx, sessionID, srv.TopMappedMessage.Message.MsgID)
				if getErr != nil {
					return getErr
				}
				if !exOK || !ex.IsDeleted {
					_, inserted, uErr := u.store.UpsertMessage(txCtx, srv.TopMappedMessage.Message)
					if uErr != nil {
						return uErr
					}
					tid := store.ThreadIDForConversation(local.IsForum, srv.TopMappedMessage.Message.SubsessionID)
					if pErr := u.store.PunchLiveMessageTx(txCtx, sessionID, tid, srv.TopMappedMessage.Message.MsgID, true); pErr != nil {
						return pErr
					}
					if inserted {
						out.TopInserted = true
						out.InsertedMsg = srv.TopMappedMessage.Message
					}
				}
			}
			if srv.ReadInboxMaxID >= local.ReadInboxMaxID {
				ch, sErr := u.store.SetDialogReadAndLastMsgTx(
					txCtx, sessionID,
					srv.ReadInboxMaxID, srv.UnreadCount, srv.UnreadMentionsCount,
					srv.TopMessage, srv.TopTimeMS, srv.TopPreview,
				)
				if sErr != nil {
					return sErr
				}
				out.Changed = ch
				return nil
			}
			// R2-3 #4: Local read watermark ahead of server -> update last_msg and return RepushRead = true.
			if uErr := u.store.UpdateConversationLastMessageTx(txCtx, sessionID, srv.TopMessage, srv.TopTimeMS, srv.TopPreview); uErr != nil {
				return uErr
			}
			out.RepushRead = true
			return nil

		case srv.TopMessage == local.LastMsgID:
			if srv.ReadInboxMaxID >= local.ReadInboxMaxID {
				ch, sErr := u.store.SetDialogReadTx(txCtx, sessionID, srv.ReadInboxMaxID, srv.UnreadCount, srv.UnreadMentionsCount)
				if sErr != nil {
					return sErr
				}
				out.Changed = ch
				return nil
			}
			// R2-3 #4: Local read watermark ahead of server -> keep local watermark & set RepushRead = true.
			out.RepushRead = true
			return nil

		default: // srv.TopMessage < local.LastMsgID
			// R2-3 #3: Cap refetch to once; if 2 consecutive reconciles see same srv.TopMessage
			// without local advancing, adopt server value and insert tail hole [srv.TopMessage+1, MaxInt32].
			if prevObs.serverTop == srv.TopMessage && prevObs.localTop == local.LastMsgID {
				if srv.ReadInboxMaxID >= local.ReadInboxMaxID {
					ch, sErr := u.store.SetDialogReadTx(txCtx, sessionID, srv.ReadInboxMaxID, srv.UnreadCount, srv.UnreadMentionsCount)
					if sErr != nil {
						return sErr
					}
					out.Changed = ch
				} else {
					out.RepushRead = true
				}
				tid := int64(0)
				if local.IsForum {
					tid = 1
				}
				if _, hErr := u.store.InsertHoleTx(txCtx, sessionID, tid, srv.TopMessage+1, store.MaxHistoryMsgID, true); hErr != nil {
					return hErr
				}
				return nil
			}
			if srv.ReadInboxMaxID > local.ReadInboxMaxID {
				if _, aErr := u.store.AdvanceConversationReadInboxMaxIDTx(txCtx, sessionID, srv.ReadInboxMaxID); aErr != nil {
					return aErr
				}
			}
			out.Refetch = true
			return nil
		}
	})
	if err != nil {
		return ServerReadApplyResult{}, err
	}
	// R2-3 #2: After tx commit, emit message.created (<=10m) or history signal so events are never swallowed.
	if out.TopInserted {
		u.emitInsertedMessageOrHistorySignal(ctx, sessionID, out.InsertedMsg)
	}
	return out, nil
}

// applyServerTopicReadState applies server-authoritative ForumTopic read state with identical R2-3 guards.
func (u *UserService) applyServerTopicReadState(
	ctx context.Context,
	sessionID string,
	srv mtproto.ForumTopicReadState,
	prevObs observedTopState,
) (ServerReadApplyResult, error) {
	var out ServerReadApplyResult
	internalSubID := srv.SubsessionID
	if internalSubID == "" {
		internalSubID = fmt.Sprintf("topic:%d", srv.TopicID)
	}
	threadID := int64(srv.TopicID)
	if threadID <= 0 {
		threadID = store.ThreadIDForConversation(true, internalSubID)
	}

	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		// M2: Read pre-existing local topic BEFORE upserting metadata so UpsertTopic's MAX(last_reply_msg_id)
		// NEVER overwrites the comparison baseline!
		local, existed, gErr := u.store.GetTopic(txCtx, sessionID, internalSubID)
		if gErr != nil {
			return gErr
		}
		if srv.Topic.SessionID != "" && srv.Topic.SubsessionID != "" {
			metaTopic := srv.Topic
			if existed {
				// Preserve local progress/read counters for R2-3 comparison; only refresh metadata fields.
				metaTopic.LastReplyMsgID = local.LastReplyMsgID
				metaTopic.LastReplyTimeMS = local.LastReplyTimeMS
				metaTopic.LastReplyPreview = local.LastReplyPreview
				metaTopic.ReadInboxMaxID = local.ReadInboxMaxID
				metaTopic.UnreadCount = local.UnreadCount
				metaTopic.ReplyCount = local.ReplyCount
			} else {
				// Brand-new topic row: start at 0 so srv.TopMessage > 0 runs full top-message persist & punch!
				metaTopic.LastReplyMsgID = 0
				metaTopic.LastReplyTimeMS = 0
				metaTopic.LastReplyPreview = ""
				metaTopic.ReadInboxMaxID = 0
				metaTopic.UnreadCount = 0
				metaTopic.ReplyCount = 0
			}
			if err := u.store.UpsertTopic(txCtx, metaTopic); err != nil {
				return err
			}
			if !existed {
				local, existed, gErr = u.store.GetTopic(txCtx, sessionID, internalSubID)
				if gErr != nil {
					return gErr
				}
			}
		} else if !existed && internalSubID == store.GeneralTopicSubsessionID {
			genRow, err := u.store.EnsureGeneralTopicRowTx(txCtx, sessionID)
			if err != nil {
				return err
			}
			local = genRow
			existed = true
		}
		if !existed {
			return nil
		}
		out.LocalTop = local.LastReplyMsgID
		msgSub := msgSubsessionIDForThread(threadID)

		// Helper shared by > and == branches (M2): even when topic.list(refresh=true) already bumped
		// LastReplyMsgID to srv.TopMessage, persist TopMappedMessage if missing, ensure gap hole
		// [maxPersisted+1, srv.TopMessage-1] exists, punch srv.TopMessage, and increment local_reply_count!
		persistTopMappedIfMissing := func() error {
			if srv.TopMappedMessage == nil || srv.TopMappedMessage.Message.MsgID <= 0 {
				return nil
			}
			msg := srv.TopMappedMessage.Message
			if threadID == 1 && msg.SubsessionID == store.GeneralTopicSubsessionID {
				msg.SubsessionID = ""
			} else if threadID > 1 && msg.SubsessionID == "" {
				msg.SubsessionID = internalSubID
			}
			ex, exOK, getErr := u.store.GetMessage(txCtx, sessionID, msg.MsgID)
			if getErr != nil {
				return getErr
			}
			if exOK && ex.IsDeleted {
				return nil
			}
			if !exOK {
				maxStored, mErr := u.store.MaxStoredMessageID(txCtx, sessionID, msgSub)
				if mErr != nil {
					return mErr
				}
				if maxStored > 0 && msg.MsgID > maxStored+1 {
					if _, hErr := u.store.InsertHoleTx(txCtx, sessionID, threadID, maxStored+1, msg.MsgID-1, true); hErr != nil {
						return hErr
					}
				}
			}
			_, inserted, uErr := u.store.UpsertMessage(txCtx, msg)
			if uErr != nil {
				return uErr
			}
			if pErr := u.store.PunchLiveMessageTx(txCtx, sessionID, threadID, msg.MsgID, true); pErr != nil {
				return pErr
			}
			if inserted {
				out.TopInserted = true
				out.InsertedMsg = msg
				if msg.Visible && !msg.IsDeleted && msg.MsgID != local.AnchorMsgID {
					if lErr := u.store.IncrementTopicLocalReplyCountTx(txCtx, sessionID, internalSubID, 1); lErr != nil {
						return lErr
					}
				}
			}
			return nil
		}

		switch {
		case srv.TopMessage > local.LastReplyMsgID:
			if local.LastReplyMsgID > 0 && srv.TopMessage > local.LastReplyMsgID+1 {
				if _, hErr := u.store.InsertHoleTx(txCtx, sessionID, threadID, local.LastReplyMsgID+1, srv.TopMessage-1, true); hErr != nil {
					return hErr
				}
			}
			if pErr := persistTopMappedIfMissing(); pErr != nil {
				return pErr
			}
			if srv.ReadInboxMaxID >= local.ReadInboxMaxID {
				ch, sErr := u.store.SetTopicReadAndLastReplyTx(
					txCtx, sessionID, internalSubID,
					srv.ReadInboxMaxID, srv.UnreadCount,
					srv.TopMessage, srv.TopTimeMS, srv.TopPreview,
				)
				if sErr != nil {
					return sErr
				}
				out.Changed = ch
				return nil
			}
			if uErr := u.store.UpdateTopicLastReplyTx(txCtx, sessionID, internalSubID, srv.TopMessage, srv.TopTimeMS, srv.TopPreview); uErr != nil {
				return uErr
			}
			out.RepushRead = true
			return nil

		case srv.TopMessage == local.LastReplyMsgID:
			// M2: Even when summary already bumped LastReplyMsgID == srv.TopMessage, persist missing TopMappedMessage!
			if pErr := persistTopMappedIfMissing(); pErr != nil {
				return pErr
			}
			if srv.ReadInboxMaxID >= local.ReadInboxMaxID {
				ch, sErr := u.store.SetTopicReadAndLastReplyTx(
					txCtx, sessionID, internalSubID,
					srv.ReadInboxMaxID, srv.UnreadCount,
					srv.TopMessage, srv.TopTimeMS, srv.TopPreview,
				)
				if sErr != nil {
					return sErr
				}
				out.Changed = ch
				return nil
			}
			out.RepushRead = true
			return nil

		default: // srv.TopMessage < local.LastReplyMsgID
			if prevObs.serverTop == srv.TopMessage && prevObs.localTop == local.LastReplyMsgID {
				if srv.ReadInboxMaxID >= local.ReadInboxMaxID {
					ch, sErr := u.store.SetTopicReadTx(txCtx, sessionID, internalSubID, srv.ReadInboxMaxID, srv.UnreadCount)
					if sErr != nil {
						return sErr
					}
					out.Changed = ch
				} else {
					out.RepushRead = true
				}
				if _, hErr := u.store.InsertHoleTx(txCtx, sessionID, threadID, srv.TopMessage+1, store.MaxHistoryMsgID, true); hErr != nil {
					return hErr
				}
				return nil
			}
			if srv.ReadInboxMaxID > local.ReadInboxMaxID {
				if _, _, aErr := u.store.AdvanceTopicReadInboxMaxIDTx(txCtx, sessionID, internalSubID, srv.ReadInboxMaxID); aErr != nil {
					return aErr
				}
			}
			out.Refetch = true
			return nil
		}
	})
	if err != nil {
		return ServerReadApplyResult{}, err
	}
	if out.TopInserted {
		u.emitInsertedMessageOrHistorySignal(ctx, sessionID, out.InsertedMsg)
	}
	return out, nil
}

// onReadInbox handles inbound tg.UpdateReadHistoryInbox, tg.UpdateReadChannelInbox, and
// tg.UpdateReadChannelDiscussionInbox with server-authoritative M5/M6 semantics (SPEC v3 §1.3.3).
func (u *UserService) onReadInbox(ctx context.Context, upd mtproto.ReadInboxUpdate) error {
	if upd.SessionID == "" || upd.MaxID <= 0 {
		return nil
	}
	conv, ok, err := u.store.GetConversation(ctx, upd.SessionID)
	if err != nil || !ok {
		return err
	}

	// Branch A: Forum topic / discussion thread read update.
	if upd.TopMsgID > 0 {
		if !conv.IsForum {
			// M6: Non-forum broadcast discussion comment thread read updates MUST NOT call getForumTopicsByID.
			return nil
		}
		internalSubID := fmt.Sprintf("topic:%d", upd.TopMsgID)
		advanced, topicState, err := u.store.AdvanceTopicReadInboxMaxID(ctx, upd.SessionID, internalSubID, upd.MaxID)
		if err != nil {
			return err
		}
		if advanced {
			if u.readReconciler != nil {
				u.readReconciler.ScheduleTopic(upd.SessionID, upd.TopMsgID)
				u.readReconciler.ScheduleDialog(upd.SessionID)
			}
			u.emitReadInboxStateUpdated(
				ctx,
				upd.SessionID,
				store.ExternalTopicSubsessionID(internalSubID),
				conv.ReadInboxMaxID,
				conv.UnreadCount,
				true,
				topicState.ReadInboxMaxID,
				topicState.UnreadCount,
			)
		}
		return nil
	}

	// Branch B: Dialog-level read update.
	if upd.MaxID < conv.ReadInboxMaxID {
		return nil // Monotonic: never regress.
	}

	canAdoptStillUnread := false
	if upd.HasStillUnread {
		if upd.MaxID >= conv.LastMsgID {
			canAdoptStillUnread = true
		} else if !upd.InDifferenceReplay {
			// M5: Only adopt StillUnreadCount directly on live (non-difference-replay) updates whose pts matches local state.
			if upd.IsChannel {
				localPts, found, _ := u.store.GetChannelPts(ctx, conv.TGID)
				canAdoptStillUnread = found && upd.Pts > 0 && upd.Pts == localPts
			} else {
				localPts, found, _ := u.store.GetCommonPts(ctx)
				// gotd dispatches applyPts BEFORE SetPts: single live update satisfies upd.Pts - upd.PtsCount == localPts.
				canAdoptStillUnread = found && upd.Pts > 0 && (upd.Pts-upd.PtsCount == localPts)
			}
		}
	}

	if canAdoptStillUnread {
		res, err := u.store.ApplyAuthoritativeDialogRead(ctx, upd.SessionID, upd.MaxID, upd.StillUnreadCount, min(conv.UnreadMentionsCount, upd.StillUnreadCount))
		if err != nil {
			return err
		}
		if res.Changed {
			u.emitReadInboxStateUpdated(ctx, upd.SessionID, "", res.ReadInboxMaxID, res.UnreadCount, false, 0, 0)
		}
		return nil
	}

	// Difference replay with MaxID < LastMsgID, or live pts mismatch: advance watermark monotonically & schedule reconcile!
	advanced, err := u.store.AdvanceConversationReadInboxMaxID(ctx, upd.SessionID, upd.MaxID)
	if err != nil {
		return err
	}
	if u.readReconciler != nil {
		u.readReconciler.ScheduleDialog(upd.SessionID)
	}
	if advanced {
		u.emitReadInboxStateUpdated(ctx, upd.SessionID, "", max(conv.ReadInboxMaxID, upd.MaxID), conv.UnreadCount, false, 0, 0)
	}
	return nil
}

// markReadCoalescer serializes and coalesces concurrent session.mark_read calls per (sessionID, threadID) (SPEC v3 §1.3.3).
type markReadSlot struct {
	mu           sync.Mutex
	inFlight     bool
	pendingMaxID int64
	waiters      []chan markReadOutcome
}

type markReadOutcome struct {
	resp map[string]any
	err  error
}

type markReadCoordinator struct {
	mu    sync.Mutex
	slots map[string]*markReadSlot
}

func newMarkReadCoordinator() *markReadCoordinator {
	return &markReadCoordinator{
		slots: make(map[string]*markReadSlot),
	}
}

func (c *markReadCoordinator) getSlot(key string) *markReadSlot {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.slots[key]
	if s == nil {
		s = &markReadSlot{}
		c.slots[key] = s
	}
	return s
}

func (c *markReadCoordinator) Do(ctx context.Context, key string, maxID int64, exec func(ctx context.Context, effectiveMaxID int64) (map[string]any, error)) (map[string]any, error) {
	slot := c.getSlot(key)
	slot.mu.Lock()
	if slot.inFlight {
		if maxID > slot.pendingMaxID {
			slot.pendingMaxID = maxID
		}
		ch := make(chan markReadOutcome, 1)
		slot.waiters = append(slot.waiters, ch)
		slot.mu.Unlock()
		select {
		case out := <-ch:
			return out.resp, out.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	slot.inFlight = true
	curMax := maxID
	slot.mu.Unlock()

	for {
		resp, err := exec(ctx, curMax)

		slot.mu.Lock()
		waiters := slot.waiters
		nextMax := slot.pendingMaxID
		slot.waiters = nil
		slot.pendingMaxID = 0
		if nextMax > curMax && err == nil {
			// Coalesced higher maxID arrived while in flight: execute one more pass for waiters!
			curMax = nextMax
			slot.waiters = waiters
			slot.mu.Unlock()
			continue
		}
		slot.inFlight = false
		slot.mu.Unlock()

		for _, ch := range waiters {
			ch <- markReadOutcome{resp: resp, err: err}
		}
		return resp, err
	}
}

// handleSessionMarkRead implements coalesced, server-authoritative session.mark_read with
// M6 #4 partial-success semantics (when MarkRead succeeds but follow-up reconcile fails,
// returns ok:true + new readInboxMaxID and OMITS unreadCount while scheduling background retry!).
func (u *UserService) handleSessionMarkRead(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID    string `json:"sessionID"`
		SubsessionID string `json:"subsessionID,omitempty"`
		MaxMessageID string `json:"maxMessageID,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid session.mark_read arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	conv, convExists, err := u.store.GetConversation(ctx, req.SessionID)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read conversation.")
	}

	isForumTopic := (convExists && conv.IsForum) || req.SubsessionID != ""
	if isForumTopic {
		var (
			internalSubID string
			externalSubID string
			topMsgID      int
			topicAnchorID int64
			topic         store.TopicRecord
			upperBound    int64
		)
		if req.SubsessionID != "" {
			parsedAnchorID, isTopic, parseErr := tgid.ParseTopicSubsessionID(req.SubsessionID)
			if parseErr != nil || !isTopic {
				return errors.ErrInvalidArgument.New("Invalid subsessionID.")
			}
			internalSubID = req.SubsessionID
			externalSubID = req.SubsessionID
			topMsgID = parsedAnchorID
			topicAnchorID = int64(parsedAnchorID)
			var ok bool
			topic, ok, err = u.store.GetTopic(ctx, req.SessionID, internalSubID)
			if err != nil {
				return errors.ErrInternal.Wrap(err, "Failed to read topic.")
			}
			if !ok {
				return errors.ErrNotFound.New("Topic not found.")
			}
			if topic.AnchorMsgID > 0 {
				topicAnchorID = topic.AnchorMsgID
				topMsgID = int(topic.AnchorMsgID)
			}
			maxStored, mErr := u.store.MaxStoredTopicMessageID(ctx, req.SessionID, internalSubID)
			if mErr != nil {
				return errors.ErrInternal.Wrap(mErr, "Failed to inspect topic messages.")
			}
			upperBound = max(topic.LastReplyMsgID, maxStored)
			if upperBound <= 0 {
				return errors.ErrInvalidArgument.New("Topic has no known message to mark read.")
			}
		} else {
			internalSubID = store.GeneralTopicSubsessionID
			externalSubID = ""
			topMsgID = 1
			topicAnchorID = 1
			topic, _, err = u.store.GetTopic(ctx, req.SessionID, internalSubID)
			if err != nil {
				return errors.ErrInternal.Wrap(err, "Failed to read general topic.")
			}
			maxStored, mErr := u.store.MaxStoredTopicMessageID(ctx, req.SessionID, internalSubID)
			if mErr != nil {
				return errors.ErrInternal.Wrap(mErr, "Failed to inspect general topic messages.")
			}
			upperBound = max(topic.LastReplyMsgID, maxStored)
			if upperBound <= 0 && conv.LastMsgID > 0 {
				upperBound = conv.LastMsgID
			}
			if upperBound <= 0 {
				return errors.ErrInvalidArgument.New("Topic has no known message to mark read.")
			}
		}

		var maxID int64
		if req.MaxMessageID != "" {
			v, parseErr := strconv.ParseInt(req.MaxMessageID, 10, 64)
			if parseErr != nil || v <= 0 {
				return errors.ErrInvalidArgument.New("Invalid maxMessageID.")
			}
			if topicAnchorID > 0 && v < topicAnchorID {
				return errors.ErrInvalidArgument.New("maxMessageID precedes topic anchor message.")
			}
			if v > upperBound {
				return errors.ErrInvalidArgument.New("maxMessageID exceeds topic last reply message.")
			}
			maxID = v
		} else {
			maxID = upperBound
		}

		slotKey := fmt.Sprintf("%s:%d", req.SessionID, topMsgID)
		resp, execErr := u.markReadCoord.Do(ctx, slotKey, maxID, func(runCtx context.Context, effMaxID int64) (map[string]any, error) {
			return u.executeTopicMarkRead(runCtx, peer, req.SessionID, internalSubID, externalSubID, topMsgID, topicAnchorID, effMaxID)
		})
		if execErr != nil {
			return u.failUserCall(call, execErr, nil)
		}
		return call.JSON(resp)
	}

	var maxID int64
	if req.MaxMessageID != "" {
		v, parseErr := strconv.ParseInt(req.MaxMessageID, 10, 64)
		if parseErr != nil || v <= 0 {
			return errors.ErrInvalidArgument.New("Invalid maxMessageID.")
		}
		maxID = v
	} else if convExists {
		maxID = conv.LastMsgID
	}

	slotKey := fmt.Sprintf("%s:0", req.SessionID)
	resp, execErr := u.markReadCoord.Do(ctx, slotKey, maxID, func(runCtx context.Context, effMaxID int64) (map[string]any, error) {
		return u.executeDialogMarkRead(runCtx, peer, req.SessionID, effMaxID)
	})
	if execErr != nil {
		return u.failUserCall(call, execErr, nil)
	}
	return call.JSON(resp)
}

func (u *UserService) executeDialogMarkRead(ctx context.Context, peer tgid.Peer, sessionID string, maxID int64) (map[string]any, error) {
	if err := u.backend.MarkRead(ctx, peer, maxID); err != nil {
		return nil, err
	}

	// Ensure thread is initialized outside/before the atomic check so history_holes is authoritative.
	_ = u.store.EnsureThreadInitialized(ctx, sessionID, 0, true)

	// M3: Perform latest LastMsgID lookup, hole check, watermark advance, and conditional fast-path
	// unread update atomically inside ONE write transaction so concurrent OnMessage(N+1) is never wiped!
	var (
		convExists    bool
		prevRead      int64
		newRead       int64
		fastPathDone  bool
		fastChanged   bool
		fastUnread    int
		fastReadMaxID int64
	)
	if txErr := u.store.WithTx(ctx, func(txCtx context.Context) error {
		latestConv, exists, gErr := u.store.GetConversation(txCtx, sessionID)
		if gErr != nil {
			return gErr
		}
		if !exists {
			return nil
		}
		convExists = true
		prevRead = latestConv.ReadInboxMaxID
		effMaxID := maxID
		if effMaxID == 0 {
			effMaxID = latestConv.LastMsgID
		}
		newRead = max(prevRead, effMaxID)
		if newRead > prevRead {
			if _, aErr := u.store.AdvanceConversationReadInboxMaxIDTx(txCtx, sessionID, newRead); aErr != nil {
				return aErr
			}
		}

		// Fast path 1: read up to or past latest LastMsgID inside THIS tx -> unread is provably 0!
		if maxID == 0 || (latestConv.LastMsgID > 0 && newRead >= latestConv.LastMsgID) {
			ch, sErr := u.store.SetDialogReadTx(txCtx, sessionID, newRead, 0, 0)
			if sErr != nil {
				return sErr
			}
			fastPathDone = true
			fastChanged = ch || newRead > prevRead
			fastReadMaxID = newRead
			fastUnread = 0
			return nil
		}

		// Fast path 2: zero holes in (prevRead, newRead] and (newRead, latestConv.LastMsgID] inside THIS tx!
		hole1, hErr1 := u.store.HasHoleBetween(txCtx, sessionID, 0, prevRead+1, newRead)
		if hErr1 != nil {
			return hErr1
		}
		hole2, hErr2 := u.store.HasHoleBetween(txCtx, sessionID, 0, newRead+1, latestConv.LastMsgID)
		if hErr2 != nil {
			return hErr2
		}
		if !hole1 && !hole2 {
			remUnread, remMentions, cErr := u.store.CountUnreadAfter(txCtx, sessionID, "", newRead, 0)
			if cErr != nil {
				return cErr
			}
			ch, sErr := u.store.SetDialogReadTx(txCtx, sessionID, newRead, remUnread, remMentions)
			if sErr != nil {
				return sErr
			}
			fastPathDone = true
			fastChanged = ch || newRead > prevRead
			fastReadMaxID = newRead
			fastUnread = remUnread
		}
		return nil
	}); txErr != nil {
		return nil, errors.ErrInternal.Wrap(txErr, "Failed to persist read inbox state.")
	}
	if !convExists {
		return map[string]any{"ok": true, "readInboxMaxID": maxID}, nil
	}
	if fastPathDone {
		if fastChanged {
			u.emitReadInboxStateUpdated(ctx, sessionID, "", fastReadMaxID, fastUnread, false, 0, 0)
		}
		return map[string]any{
			"ok":             true,
			"readInboxMaxID": fastReadMaxID,
			"unreadCount":    fastUnread,
		}, nil
	}

	// Authoritative path (holes exist, e.g. 8,539 unread): fetch PeerDialogReadState from server!
	srv, fErr := u.backend.FetchPeerDialogReadState(ctx, peer)
	if fErr != nil {
		// M6 #4: Upstream MarkRead succeeded, follow-up reconcile failed -> return ok:true + newRead,
		// STRICTLY OMIT unreadCount in BOTH response and event, and schedule background retry!
		if u.readReconciler != nil {
			u.readReconciler.ScheduleDialog(sessionID)
		}
		u.emitReadInboxStateUpdatedPtr(ctx, sessionID, "", &newRead, nil, false, nil, nil)
		return map[string]any{
			"ok":             true,
			"readInboxMaxID": newRead,
		}, nil
	}
	if len(srv.Users) > 0 {
		_ = u.upsertUsersAndEmitDeltas(ctx, srv.Users)
	}
	applyRes, aErr := u.applyServerDialogReadState(ctx, sessionID, srv, observedTopState{})
	if aErr != nil || applyRes.Refetch || applyRes.RepushRead {
		// M6: Server lagged behind local watermark (RepushRead) or top (Refetch) or merge errored ->
		// DO NOT return stale unreadCount; hand off initial Refetch observation so background completes
		// the 2-identical-observations cap in 2 RPCs total, omit unreadCount, and schedule background!
		if u.readReconciler != nil {
			if aErr == nil && applyRes.Refetch {
				u.readReconciler.RecordDialogObservation(sessionID, observedTopState{
					serverTop: srv.TopMessage,
					localTop:  applyRes.LocalTop,
				})
			}
			u.readReconciler.ScheduleDialog(sessionID)
		}
		u.emitReadInboxStateUpdatedPtr(ctx, sessionID, "", &newRead, nil, false, nil, nil)
		return map[string]any{
			"ok":             true,
			"readInboxMaxID": newRead,
		}, nil
	}
	updatedConv, ok, _ := u.store.GetConversation(ctx, sessionID)
	if !ok {
		return map[string]any{"ok": true, "readInboxMaxID": newRead}, nil
	}
	if applyRes.Changed || newRead > prevRead {
		u.emitReadInboxStateUpdated(ctx, sessionID, "", updatedConv.ReadInboxMaxID, updatedConv.UnreadCount, false, 0, 0)
	}
	return map[string]any{
		"ok":             true,
		"readInboxMaxID": updatedConv.ReadInboxMaxID,
		"unreadCount":    updatedConv.UnreadCount,
	}, nil
}

func (u *UserService) executeTopicMarkRead(
	ctx context.Context,
	peer tgid.Peer,
	sessionID, internalSubID, externalSubID string,
	topMsgID int,
	topicAnchorID, maxID int64,
) (map[string]any, error) {
	if err := u.backend.MarkTopicRead(ctx, peer, topMsgID, maxID); err != nil {
		return nil, err
	}

	threadID := int64(topMsgID)
	_ = u.store.EnsureThreadInitialized(ctx, sessionID, threadID, true)

	// M3: Atomically re-read latest topic top, advance watermark, check holes, and write fast-path unread in ONE tx!
	var (
		newTopicRead     int64
		topicUnreadKnown bool
		topicUnreadVal   int
	)
	if txErr := u.store.WithTx(ctx, func(txCtx context.Context) error {
		var (
			latestTopic store.TopicRecord
			exists      bool
			gErr        error
		)
		if internalSubID == store.GeneralTopicSubsessionID {
			latestTopic, gErr = u.store.EnsureGeneralTopicRowTx(txCtx, sessionID)
			if gErr != nil {
				return gErr
			}
			exists = true
		} else {
			latestTopic, exists, gErr = u.store.GetTopic(txCtx, sessionID, internalSubID)
			if gErr != nil {
				return gErr
			}
		}
		prevTopicRead := latestTopic.ReadInboxMaxID
		maxStored, _ := u.store.MaxStoredTopicMessageID(txCtx, sessionID, internalSubID)
		topicTop := max(latestTopic.LastReplyMsgID, maxStored)
		effMaxID := maxID
		if effMaxID == 0 {
			effMaxID = topicTop
		}
		newTopicRead = max(prevTopicRead, effMaxID)
		if exists && newTopicRead > prevTopicRead {
			if _, _, aErr := u.store.AdvanceTopicReadInboxMaxIDTx(txCtx, sessionID, internalSubID, newTopicRead); aErr != nil {
				return aErr
			}
		}
		if !exists {
			return nil
		}

		// Fast path 1: read up to or past latest topicTop inside THIS tx -> unread is provably 0!
		if maxID == 0 || (topicTop > 0 && newTopicRead >= topicTop) {
			if _, sErr := u.store.SetTopicReadTx(txCtx, sessionID, internalSubID, newTopicRead, 0); sErr != nil {
				return sErr
			}
			topicUnreadKnown = true
			topicUnreadVal = 0
			return nil
		}

		// Fast path 2: zero holes in (prevTopicRead, newTopicRead] and (newTopicRead, topicTop] inside THIS tx!
		hole1, hErr1 := u.store.HasHoleBetween(txCtx, sessionID, threadID, prevTopicRead+1, newTopicRead)
		if hErr1 != nil {
			return hErr1
		}
		hole2, hErr2 := u.store.HasHoleBetween(txCtx, sessionID, threadID, newTopicRead+1, topicTop)
		if hErr2 != nil {
			return hErr2
		}
		if !hole1 && !hole2 {
			msgSub := ""
			if internalSubID != store.GeneralTopicSubsessionID {
				msgSub = internalSubID
			}
			remUnread, _, cErr := u.store.CountUnreadAfter(txCtx, sessionID, msgSub, newTopicRead, topicAnchorID)
			if cErr != nil {
				return cErr
			}
			if _, sErr := u.store.SetTopicReadTx(txCtx, sessionID, internalSubID, newTopicRead, remUnread); sErr != nil {
				return sErr
			}
			topicUnreadKnown = true
			topicUnreadVal = remUnread
		}
		return nil
	}); txErr != nil {
		return nil, errors.ErrInternal.Wrap(txErr, "Failed to persist topic read watermark.")
	}

	if !topicUnreadKnown {
		if states, fErr := u.backend.FetchForumTopicsByID(ctx, peer, []int{topMsgID}); fErr == nil {
			for _, st := range states {
				if st.TopicID == topMsgID {
					// M6: Check BOTH merge error AND Refetch / RepushRead before adopting topicUnreadCount,
					// and hand off initial Refetch observation to readReconciler!
					topicRes, aErr := u.applyServerTopicReadState(ctx, sessionID, st, observedTopState{})
					if aErr == nil && topicRes.Refetch && u.readReconciler != nil {
						u.readReconciler.RecordTopicObservation(sessionID, topMsgID, observedTopState{
							serverTop: st.TopMessage,
							localTop:  topicRes.LocalTop,
						})
					}
					if aErr == nil && !topicRes.Refetch && !topicRes.RepushRead {
						if updatedTopic, ok, _ := u.store.GetTopic(ctx, sessionID, internalSubID); ok {
							topicUnreadKnown = true
							topicUnreadVal = updatedTopic.UnreadCount
							newTopicRead = updatedTopic.ReadInboxMaxID
						}
					}
					break
				}
			}
		}
	}

	// Reconcile parent forum dialog to obtain authoritative parent unreadCount!
	parentKnown := false
	var parentRead int64
	var parentUnread int
	if srv, fErr := u.backend.FetchPeerDialogReadState(ctx, peer); fErr == nil {
		if len(srv.Users) > 0 {
			_ = u.upsertUsersAndEmitDeltas(ctx, srv.Users)
		}
		// M6: Check BOTH merge error AND Refetch / RepushRead before adopting parent unreadCount,
		// and hand off initial Refetch observation to readReconciler!
		parentRes, aErr := u.applyServerDialogReadState(ctx, sessionID, srv, observedTopState{})
		if aErr == nil && parentRes.Refetch && u.readReconciler != nil {
			u.readReconciler.RecordDialogObservation(sessionID, observedTopState{
				serverTop: srv.TopMessage,
				localTop:  parentRes.LocalTop,
			})
		}
		if aErr == nil && !parentRes.Refetch && !parentRes.RepushRead {
			if updatedConv, ok, _ := u.store.GetConversation(ctx, sessionID); ok {
				parentKnown = true
				parentRead = updatedConv.ReadInboxMaxID
				parentUnread = updatedConv.UnreadCount
			}
		}
	}

	if !topicUnreadKnown || !parentKnown {
		// M5 & M6: Schedule background reconcile for any unconfirmed component and STRICTLY OMIT
		// unknown unreadCount / topicUnreadCount in BOTH HTTP response AND emitted read_inbox event!
		if u.readReconciler != nil {
			if !topicUnreadKnown {
				u.readReconciler.ScheduleTopic(sessionID, topMsgID)
			}
			if !parentKnown {
				u.readReconciler.ScheduleDialog(sessionID)
			}
		}
		resp := map[string]any{
			"ok":                  true,
			"topicReadInboxMaxID": newTopicRead,
		}
		var (
			parentReadPtr   *int64
			parentUnreadPtr *int
			topicUnreadPtr  *int
		)
		if topicUnreadKnown {
			resp["topicUnreadCount"] = topicUnreadVal
			topicUnreadPtr = &topicUnreadVal
		}
		if parentKnown {
			resp["readInboxMaxID"] = parentRead
			resp["unreadCount"] = parentUnread
			parentReadPtr = &parentRead
			parentUnreadPtr = &parentUnread
		}
		u.emitReadInboxStateUpdatedPtr(ctx, sessionID, externalSubID, parentReadPtr, parentUnreadPtr, true, &newTopicRead, topicUnreadPtr)
		return resp, nil
	}

	u.emitReadInboxStateUpdated(ctx, sessionID, externalSubID, parentRead, parentUnread, true, newTopicRead, topicUnreadVal)
	return map[string]any{
		"ok":                  true,
		"readInboxMaxID":      parentRead,
		"unreadCount":         parentUnread,
		"topicReadInboxMaxID": newTopicRead,
		"topicUnreadCount":    topicUnreadVal,
	}, nil
}

// Ensure unused imports don't creep in; also keep strconv referenced cleanly if needed.
var _ = strconv.Itoa
var _ = json.Marshal
