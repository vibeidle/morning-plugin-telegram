package channel

import (
	"context"
	json "encoding/json/v2"
	stderrors "errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tgerr"
	morningchannel "github.com/vibeidle/morning/pkg/channel"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/errors"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

const (
	holeCooldownDuration     = 20 * time.Second
	previewTailHoleThrottle  = 10 * time.Second
	holeFillRPCTimeout       = 15 * time.Second
	defaultMessagePageBudget = 7 << 19 // 3.5 MiB soft target matching morning/pkg/channel.Page
	messageListCursorVersion = 1
)

// messageListCursor is compatible with morning/pkg/channel's pageCursor{v, scope, position}
// while adding optional StepPastHole for offline cross-hole pagination (SPEC v3 §1.2.4 / M1 #4).
type messageListCursor struct {
	Version      int    `json:"v"`
	Scope        string `json:"scope"`
	Position     string `json:"position"`
	StepPastHole bool   `json:"sph,omitempty"`
}

func formatMessageCursorPosition(tsMS, msgID int64) string {
	return fmt.Sprintf("%020d\x1f%020d", max(0, tsMS), msgID)
}

func parseMessageCursorMsgID(pos string) (int64, error) {
	parts := strings.Split(pos, "\x1f")
	if len(parts) != 2 {
		return 0, errors.ErrInvalidArgument.New("Invalid cursor position.")
	}
	id, err := strconv.ParseInt(strings.TrimLeft(parts[1], "0"), 10, 64)
	if err != nil {
		if strings.Trim(parts[1], "0") == "" {
			return 0, nil
		}
		return 0, errors.ErrInvalidArgument.New("Invalid cursor position.")
	}
	return id, nil
}

// WindowQuery describes a unified hole-aware message window read for message.list and message.context (SPEC v3 §1.2.4).
type WindowQuery struct {
	SessionID    string
	SubsessionID string // external subsessionID ("" for main/General, "topic:<N>" for named topics)
	ThreadID     int64  // 0=non-forum, 1=forum General, N=named topic
	IsForum      bool
	Direction    string // "latest" | "older" | "newer" | "around"
	AnchorID     int64  // boundary msg_id for older/newer/around
	Limit        int
	Filters      store.MessageWindowFilter
	AllowRemote  bool
	StepPastHole bool // ONLY honored when offline (Opus R2 §3 Wave 1b #5)
}

// WindowResult holds one hole-safe page of messages (invariant: no hole exists between first and last MsgID).
type WindowResult struct {
	Items               []store.MessageRecord
	TargetFound         bool
	TargetDeleted       bool
	HasOlder            bool
	HasNewer            bool
	OfflineBoundary     bool
	UsedRemoteFill      bool
	RawMinID            int64
	RawMaxID            int64
	StepOlderCursor     *int64 // non-nil when offline pagination stops at an older hole edge
	StepNewerCursor     *int64 // non-nil when offline pagination stops at a newer hole edge
	FallbackOlderCursor *int64 // non-nil when HasOlder && len(Items)==0 (e.g. all-tombstone head fill, M8b)
}

type holeFillCall struct {
	done          chan struct{}
	err           error
	rawMinID      int64
	rawMaxID      int64
	newlyInserted int
}

type holeFillCoordinator struct {
	mu          sync.Mutex
	inFlight    map[string]*holeFillCall
	cooldowns   map[string]time.Time
	previewLast map[string]time.Time
}

func newHoleFillCoordinator() *holeFillCoordinator {
	return &holeFillCoordinator{
		inFlight:    make(map[string]*holeFillCall),
		cooldowns:   make(map[string]time.Time),
		previewLast: make(map[string]time.Time),
	}
}

func holeCooldownKey(sessionID string, threadID, holeUpper int64) string {
	return fmt.Sprintf("%s:%d:%d", sessionID, threadID, holeUpper)
}

func (u *UserService) holeOnCooldown(sessionID string, threadID, holeUpper int64) bool {
	if u.holeCoord == nil {
		return false
	}
	key := holeCooldownKey(sessionID, threadID, holeUpper)
	now := u.now()
	u.holeCoord.mu.Lock()
	until, ok := u.holeCoord.cooldowns[key]
	if ok && !now.Before(until) {
		delete(u.holeCoord.cooldowns, key)
		ok = false
	}
	u.holeCoord.mu.Unlock()
	return ok
}

func (u *UserService) markHoleCooldown(sessionID string, threadID, holeUpper int64) {
	if u.holeCoord == nil {
		return
	}
	key := holeCooldownKey(sessionID, threadID, holeUpper)
	u.holeCoord.mu.Lock()
	u.holeCoord.cooldowns[key] = u.now().Add(holeCooldownDuration)
	u.holeCoord.mu.Unlock()
}

func (u *UserService) shouldInsertPreviewTailHole(sessionID string, threadID int64) bool {
	if u.holeCoord == nil {
		return true
	}
	key := fmt.Sprintf("%s:%d", sessionID, threadID)
	now := u.now()
	u.holeCoord.mu.Lock()
	defer u.holeCoord.mu.Unlock()
	if last, ok := u.holeCoord.previewLast[key]; ok && now.Sub(last) < previewTailHoleThrottle {
		return false
	}
	u.holeCoord.previewLast[key] = now
	return true
}

// isDeterministic4xx reports whether err is a deterministic 4xx RPC error (excluding 401 auth loss
// and 420 FLOOD_WAIT/FROZEN) that must NEVER close a hole and triggers 20s per-hole cooldown (M3c).
func isDeterministic4xx(err error) bool {
	if err == nil {
		return false
	}
	if telegram.IsAuthLost(err) || telegram.IsFrozen(err) {
		return false
	}
	if _, isFlood := mtproto.RetryAfterSeconds(err); isFlood {
		return false
	}
	if rpcErr, ok := tgerr.As(err); ok {
		return rpcErr.Code >= 400 && rpcErr.Code < 500 && rpcErr.Code != 401 && rpcErr.Code != 420
	}
	upper := strings.ToUpper(err.Error())
	return strings.Contains(upper, "MSG_ID_INVALID") ||
		strings.Contains(upper, "TOPIC_ID_INVALID") ||
		strings.Contains(upper, "CHANNEL_PRIVATE") ||
		strings.Contains(upper, "CHANNEL_INVALID") ||
		strings.Contains(upper, "PEER_ID_INVALID") ||
		strings.Contains(upper, "CHAT_ADMIN_REQUIRED") ||
		strings.Contains(upper, "CHAT_WRITE_FORBIDDEN")
}

// rpcSubsessionIDForThread converts internal threadID to the subsessionID argument for UserBackend RPCs:
//   - threadID == 0 -> "" (messages.getHistory)
//   - threadID == 1 -> "topic:1" (messages.getReplies(MsgID: 1), fixing 1B — NEVER exposed externally!)
//   - threadID > 1  -> "topic:<N>" (messages.getReplies(MsgID: N))
func rpcSubsessionIDForThread(threadID int64) string {
	if threadID <= 0 {
		return ""
	}
	if threadID == 1 {
		return store.GeneralTopicSubsessionID
	}
	return fmt.Sprintf("topic:%d", threadID)
}

func msgSubsessionIDForThread(threadID int64) string {
	if threadID <= 1 {
		return ""
	}
	return fmt.Sprintf("topic:%d", threadID)
}

func internalTopicIDForThread(isForum bool, threadID int64) string {
	if !isForum && threadID <= 1 {
		return ""
	}
	if threadID == 1 {
		return store.GeneralTopicSubsessionID
	}
	if threadID > 1 {
		return fmt.Sprintf("topic:%d", threadID)
	}
	return ""
}

// resolveWindowThread validates (sessionID, subsessionID) and computes threadID + conversation metadata.
func (u *UserService) resolveWindowThread(ctx context.Context, sessionID, subsessionID string) (conv store.ConversationRecord, threadID int64, err error) {
	conv, ok, err := u.store.GetConversation(ctx, sessionID)
	if err != nil {
		return store.ConversationRecord{}, 0, errors.ErrInternal.Wrap(err, "Failed to read conversation.")
	}
	if !ok {
		return store.ConversationRecord{}, 0, errors.ErrNotFound.New("Session not found.")
	}
	if subsessionID != "" {
		topID, isTopic, parseErr := tgid.ParseTopicSubsessionID(subsessionID)
		if parseErr != nil || !isTopic {
			return store.ConversationRecord{}, 0, errors.ErrInvalidArgument.New("Invalid subsessionID.")
		}
		return conv, int64(topID), nil
	}
	if conv.IsForum {
		return conv, 1, nil
	}
	return conv, 0, nil
}

// fillHoleSingleflight deduplicates concurrent remote fills for the same (sessionID, threadID, hole, direction)
// using a service-level context + 15s timeout so caller cancellation never aborts shared work (NB #2).
func (u *UserService) fillHoleSingleflight(
	ctx context.Context,
	sessionID string,
	threadID int64,
	isForum bool,
	direction string,
	hole store.HistoryHole,
	anchorID int64,
	limit int,
) error {
	_, _, _, err := u.fillHoleSingleflightMeta(ctx, sessionID, threadID, isForum, direction, hole, anchorID, limit)
	return err
}

func (u *UserService) fillHoleSingleflightMeta(
	ctx context.Context,
	sessionID string,
	threadID int64,
	isForum bool,
	direction string,
	hole store.HistoryHole,
	anchorID int64,
	limit int,
) (int64, int64, int, error) {
	key := fmt.Sprintf("%s:%d:%s:%d:%d:%d", sessionID, threadID, direction, hole.LowerID, hole.UpperID, anchorID)
	u.holeCoord.mu.Lock()
	if existing, ok := u.holeCoord.inFlight[key]; ok {
		u.holeCoord.mu.Unlock()
		select {
		case <-existing.done:
			return existing.rawMinID, existing.rawMaxID, existing.newlyInserted, existing.err
		case <-ctx.Done():
			return 0, 0, 0, ctx.Err()
		}
	}
	call := &holeFillCall{done: make(chan struct{})}
	u.holeCoord.inFlight[key] = call
	u.holeCoord.mu.Unlock()

	go func() {
		defer func() {
			u.holeCoord.mu.Lock()
			delete(u.holeCoord.inFlight, key)
			u.holeCoord.mu.Unlock()
			close(call.done)
		}()
		fillCtx, cancel := context.WithTimeout(mtproto.WithInteractive(u.runContext()), holeFillRPCTimeout)
		defer cancel()
		call.rawMinID, call.rawMaxID, call.newlyInserted, call.err = u.executeHoleFill(fillCtx, sessionID, threadID, isForum, direction, hole, anchorID, limit)
	}()

	select {
	case <-call.done:
		return call.rawMinID, call.rawMaxID, call.newlyInserted, call.err
	case <-ctx.Done():
		return 0, 0, 0, ctx.Err()
	}
}

func (u *UserService) executeHoleFill(
	ctx context.Context,
	sessionID string,
	threadID int64,
	isForum bool,
	direction string,
	hole store.HistoryHole,
	anchorID int64,
	limit int,
) (int64, int64, int, error) {
	peer, err := tgid.ParseSessionID(sessionID)
	if err != nil {
		return 0, 0, 0, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}

	preGen, err := u.store.GetThreadHoleGen(ctx, sessionID, threadID, true)
	if err != nil {
		return 0, 0, 0, err
	}

	rpcSub := rpcSubsessionIDForThread(threadID)
	expectedMsgSub := msgSubsessionIDForThread(threadID)

	var (
		rawMsgs    []*mapper.MappedMessage
		users      []store.UserRecord
		rawMinID   int64
		rawMaxID   int64
		rawCount   int
		exhausted  bool
		isNonSlice bool
	)

	switch direction {
	case "latest":
		hp, fErr := u.backend.FetchHistory(ctx, peer, rpcSub, 0, limit)
		if fErr != nil {
			if isDeterministic4xx(fErr) {
				u.markHoleCooldown(sessionID, threadID, hole.UpperID)
			}
			return 0, 0, 0, fErr
		}
		rawMsgs, users, exhausted, isNonSlice = hp.Messages, hp.Users, hp.Exhausted, hp.IsNonSlice
		rawMinID, rawMaxID, rawCount = hp.RawMinID, hp.RawMaxID, hp.RawCount

	case "older":
		offsetID := 0
		if anchorID > 0 && anchorID < store.MaxHistoryMsgID {
			offsetID = int(anchorID + 1)
		}
		hp, fErr := u.backend.FetchHistory(ctx, peer, rpcSub, offsetID, limit)
		if fErr != nil {
			if isDeterministic4xx(fErr) {
				u.markHoleCooldown(sessionID, threadID, hole.UpperID)
			}
			return 0, 0, 0, fErr
		}
		rawMsgs, users, exhausted, isNonSlice = hp.Messages, hp.Users, hp.Exhausted, hp.IsNonSlice
		rawMinID, rawMaxID, rawCount = hp.RawMinID, hp.RawMaxID, hp.RawCount

	case "newer":
		rpcAnchor := max(int64(0), anchorID-1)
		cr, fErr := u.backend.FetchContextMessages(ctx, peer, rpcSub, rpcAnchor, "newer", limit)
		if fErr != nil {
			if isDeterministic4xx(fErr) {
				u.markHoleCooldown(sessionID, threadID, hole.UpperID)
			}
			return 0, 0, 0, fErr
		}
		rawMsgs, users, exhausted, isNonSlice = cr.Messages, cr.Users, cr.Exhausted, cr.IsNonSlice
		rawMinID, rawMaxID, rawCount = cr.RawMinID, cr.RawMaxID, cr.RawCount

	case "around":
		cr, fErr := u.backend.FetchContextMessages(ctx, peer, rpcSub, anchorID, "around", limit)
		if fErr != nil {
			if isDeterministic4xx(fErr) {
				u.markHoleCooldown(sessionID, threadID, hole.UpperID)
			}
			return 0, 0, 0, fErr
		}
		rawMsgs, users, exhausted, isNonSlice = cr.Messages, cr.Users, cr.Exhausted, cr.IsNonSlice
		rawMinID, rawMaxID, rawCount = cr.RawMinID, cr.RawMaxID, cr.RawCount

	default:
		return 0, 0, 0, fmt.Errorf("channel: unsupported hole fill direction %q", direction)
	}

	// Derive raw bounds from returned mapped messages if a synthetic/fake backend omitted RawMinID/RawMaxID/RawCount.
	for _, mm := range rawMsgs {
		if mm == nil || mm.Message.MsgID <= 0 {
			continue
		}
		if rawCount == 0 {
			rawMinID = mm.Message.MsgID
			rawMaxID = mm.Message.MsgID
		} else {
			if rawMinID == 0 || mm.Message.MsgID < rawMinID {
				rawMinID = mm.Message.MsgID
			}
			if mm.Message.MsgID > rawMaxID {
				rawMaxID = mm.Message.MsgID
			}
		}
	}
	if rawCount == 0 && len(rawMsgs) > 0 {
		rawCount = len(rawMsgs)
	}

	if len(users) > 0 {
		_ = u.upsertUsersAndEmitDeltas(ctx, users)
	}

	toPersist := make([]store.MessageRecord, 0, len(rawMsgs))
	for _, mm := range rawMsgs {
		if mm == nil || mm.Message.MsgID <= 0 {
			continue
		}
		rec := mm.Message
		if rec.SessionID == "" {
			rec.SessionID = sessionID
		}
		if rec.SessionID != sessionID {
			continue
		}
		switch {
		case threadID == 1:
			// Forum General messages live on subsession_id = "" (NEVER "topic:1"); skip messages from other named topics.
			if rec.SubsessionID == store.GeneralTopicSubsessionID {
				rec.SubsessionID = ""
			} else if rec.SubsessionID != "" {
				continue
			}
		case threadID > 1:
			if rec.SubsessionID == "" {
				rec.SubsessionID = expectedMsgSub
			} else if rec.SubsessionID != expectedMsgSub {
				continue
			}
		default:
			// Non-forum: keep exact message subsession (typically "").
		}
		toPersist = append(toPersist, rec)
	}

	// Compute exact punch range per SPEC v3.0-r3 §1.2.2 + R2-2!
	var punchLower, punchUpper, fallbackUpper int64
	switch direction {
	case "latest":
		if rawCount > 0 {
			punchLower = rawMinID
			if exhausted {
				punchLower = 1
			}
			punchUpper = store.MaxHistoryMsgID
			fallbackUpper = rawMaxID
		} else {
			punchLower = 1
			punchUpper = store.MaxHistoryMsgID
			fallbackUpper = 0 // if curGen != preGen, do NOT punch!
		}

	case "older":
		if rawCount > 0 {
			punchLower = rawMinID
			if exhausted {
				punchLower = 1
			}
			punchUpper = anchorID
			fallbackUpper = anchorID
		} else {
			punchLower = 1
			punchUpper = anchorID
			fallbackUpper = anchorID
		}

	case "newer":
		// R2-2: Non-empty newer response punches [anchor, maxRawID] ONLY (NEVER trusting len < limit or exhausted!).
		if rawCount > 0 {
			punchLower = anchorID
			punchUpper = rawMaxID
			fallbackUpper = rawMaxID
		} else {
			punchLower = anchorID
			if hole.UpperID == store.MaxHistoryMsgID {
				punchUpper = store.MaxHistoryMsgID
				fallbackUpper = 0
			} else {
				punchUpper = hole.UpperID
				fallbackUpper = hole.UpperID
			}
		}

	case "around":
		// R2-2: Non-empty around response punches [min(minRawID, A), max(maxRawID, A)] ONLY.
		if rawCount > 0 {
			punchLower = min(rawMinID, anchorID)
			punchUpper = max(rawMaxID, anchorID)
			fallbackUpper = punchUpper
		} else if isNonSlice {
			punchLower = 1
			punchUpper = store.MaxHistoryMsgID
			fallbackUpper = 0
		} else {
			// Empty slice: only punch [A, A], never wipe surrounding holes.
			punchLower = anchorID
			punchUpper = anchorID
			fallbackUpper = anchorID
		}
	}

	internalTopicID := internalTopicIDForThread(isForum, threadID)
	commitReq := store.HoleFillCommit{
		SessionID:              sessionID,
		ThreadID:               threadID,
		IsUser:                 true,
		PreGen:                 preGen,
		Messages:               toPersist,
		PunchLower:             punchLower,
		PunchUpper:             punchUpper,
		FallbackUpper:          fallbackUpper,
		UpdateConversationMeta: true,
		UpdateTopicMeta:        internalTopicID != "",
		InternalTopicID:        internalTopicID,
		TopicAnchorMsgID:       threadID,
	}
	fillRes, err := u.store.CommitHoleFill(ctx, commitReq)
	if err != nil {
		return 0, 0, 0, err
	}
	return rawMinID, rawMaxID, fillRes.NewlyInserted, nil
}

// ReadMessageWindow is the single unified hole-aware window reader serving both message.list and
// message.context (SPEC v3.0-r3 §1.2.4 + R2-1 + R2-2 + Opus R2 §3 #1, #5 + M1/M8/M10).
// Hard invariant: NO returned page EVER crosses an interior hole (HasHoleBetween(first, last) == false),
// enforced by executing every local hole-bound + message + pagination read inside ONE WAL read snapshot (WithReadTx).
func (u *UserService) ReadMessageWindow(ctx context.Context, req WindowQuery) (WindowResult, error) {
	if req.Limit <= 0 {
		req.Limit = 50
	}
	if req.Direction == "" {
		req.Direction = "latest"
	}
	online := req.AllowRemote && u.isOnline()
	msgSub := msgSubsessionIDForThread(req.ThreadID)
	var (
		lastFillErr       error
		usedRemoteFill    bool
		fillRawMinID      int64
		fillRawMaxID      int64
		headFillTried     bool
		interiorFillTried bool
		fillTried         bool
		anchorFillTried   bool
		sideFillTried     bool
	)
	recordFill := func(rMin, rMax int64) {
		usedRemoteFill = true
		if rMin > 0 && (fillRawMinID == 0 || rMin < fillRawMinID) {
			fillRawMinID = rMin
		}
		if rMax > fillRawMaxID {
			fillRawMaxID = rMax
		}
	}

	for attempt := 0; attempt < 3; attempt++ {
		if err := u.store.EnsureThreadInitialized(ctx, req.SessionID, req.ThreadID, true); err != nil {
			return WindowResult{}, err
		}

		switch req.Direction {
		case "latest":
			// a. Fill head hole [h.Lower, MaxInt32] if online & not on cooldown (outside WithReadTx).
			if online && !headFillTried {
				if headHole, ok, err := u.store.FindHoleTouchingTop(ctx, req.SessionID, req.ThreadID); err != nil {
					return WindowResult{}, err
				} else if ok && !u.holeOnCooldown(req.SessionID, req.ThreadID, headHole.UpperID) {
					headFillTried = true
					if rMin, rMax, _, fillErr := u.fillHoleSingleflightMeta(ctx, req.SessionID, req.ThreadID, req.IsForum, "latest", headHole, 0, max(req.Limit, 50)); fillErr == nil {
						recordFill(rMin, rMax)
						continue
					} else {
						lastFillErr = fillErr
					}
				}
			}

			// b. M1: Single WAL read-snapshot transaction for head hole check, interior hole bound,
			// bounded LIMIT rows, and authoritative pagination flags!
			var (
				topBound     int64
				rows         []store.MessageRecord
				blockingHole *store.HistoryHole
				snapRes      WindowResult
			)
			if rErr := u.store.WithReadTx(ctx, func(rCtx context.Context) error {
				topBound = store.MaxHistoryMsgID
				headStillPresent := false
				if headHole, ok, err := u.store.FindHoleTouchingTop(rCtx, req.SessionID, req.ThreadID); err != nil {
					return err
				} else if ok {
					headStillPresent = true
					topBound = headHole.LowerID - 1
				}

				var hasMoreLocalOlder bool
				if topBound >= 1 {
					var minAllowedID int64 = 1
					if h, ok, err := u.store.FindNearestHoleOlder(rCtx, req.SessionID, req.ThreadID, topBound); err != nil {
						return err
					} else if ok {
						hCopy := h
						blockingHole = &hCopy
						minAllowedID = h.UpperID + 1
					}
					if minAllowedID <= topBound {
						var qErr error
						rows, hasMoreLocalOlder, qErr = u.store.QueryMessagesBoundedOlder(rCtx, req.SessionID, msgSub, topBound, minAllowedID, req.Filters, req.Limit)
						if qErr != nil {
							return qErr
						}
					}
				}
				var aErr error
				snapRes, aErr = u.assembleWindowResult(rCtx, req, rows, hasMoreLocalOlder, false, blockingHole, nil, !online || headStillPresent)
				return aErr
			}); rErr != nil {
				return WindowResult{}, rErr
			}

			// c. If truncated by an interior hole while online:
			//   - Normally fill once when we haven't already done a head-hole fill (preserving M3b concurrent gaps!).
			//   - M8b: If a head-hole fill returned 0 visible rows (all tombstones), allow filling the blocking
			//     interior hole once so older history stays reachable!
			wantInteriorFill := (!headFillTried && len(rows) < req.Limit) || (headFillTried && len(rows) == 0)
			if wantInteriorFill && snapRes.HasOlder && blockingHole != nil && online && !interiorFillTried && !u.holeOnCooldown(req.SessionID, req.ThreadID, blockingHole.UpperID) {
				interiorFillTried = true
				anchor := min(topBound, blockingHole.UpperID)
				if rMin, rMax, _, fillErr := u.fillHoleSingleflightMeta(ctx, req.SessionID, req.ThreadID, req.IsForum, "older", *blockingHole, anchor, max(req.Limit, 50)); fillErr == nil {
					recordFill(rMin, rMax)
					continue
				} else {
					lastFillErr = fillErr
				}
			}

			// R2-1 #3: Propagate non-4xx fill errors when result is empty (never silently return empty page).
			if len(rows) == 0 && lastFillErr != nil && !isDeterministic4xx(lastFillErr) {
				return WindowResult{}, lastFillErr
			}

			// M8b: If result is empty (e.g. all filled rows were locally deleted) yet older holes/messages remain,
			// provide a valid non-StepPastHole fallback cursor so older history remains reachable!
			if len(snapRes.Items) == 0 && snapRes.HasOlder && snapRes.StepOlderCursor == nil {
				if blockingHole != nil {
					if online && u.holeOnCooldown(req.SessionID, req.ThreadID, blockingHole.UpperID) {
						snapRes.HasOlder = false
					} else {
						edge := blockingHole.UpperID + 1
						snapRes.FallbackOlderCursor = &edge
					}
				} else if fillRawMinID > 1 {
					edge := fillRawMinID
					snapRes.FallbackOlderCursor = &edge
				}
			}
			snapRes.UsedRemoteFill, snapRes.RawMinID, snapRes.RawMaxID = usedRemoteFill, fillRawMinID, fillRawMaxID
			return snapRes, nil

		case "older": // msg_id < req.AnchorID
			upperBound := req.AnchorID - 1
			if upperBound < 1 {
				return WindowResult{HasNewer: true}, nil
			}
			var (
				effUpper     int64
				insideHole   *store.HistoryHole
				blockingHole *store.HistoryHole
				rows         []store.MessageRecord
				snapRes      WindowResult
				doneEarly    bool
			)
			// M1: Single WAL read-snapshot transaction for older boundary + rows + pagination flags.
			if rErr := u.store.WithReadTx(ctx, func(rCtx context.Context) error {
				effUpper = upperBound
				// Opus R2 §3 Wave 1b #5: ONLY skip enclosing hole when offline! When online, fill it instead.
				if !online && req.StepPastHole {
					if h, ok, err := u.store.FindEnclosingHole(rCtx, req.SessionID, req.ThreadID, effUpper); err != nil {
						return err
					} else if ok {
						effUpper = h.LowerID - 1
						if effUpper < 1 {
							snapRes = WindowResult{HasNewer: true, OfflineBoundary: true}
							doneEarly = true
							return nil
						}
					}
				}
				var minAllowedID int64 = 1
				if h, ok, err := u.store.FindNearestHoleOlder(rCtx, req.SessionID, req.ThreadID, effUpper); err != nil {
					return err
				} else if ok {
					hCopy := h
					blockingHole = &hCopy
					if h.UpperID >= effUpper {
						insideHole = &hCopy
						if !online {
							var bErr error
							snapRes, bErr = u.assembleOfflineHoleBoundary(rCtx, req, "older", h)
							return bErr
						}
						return nil
					}
					minAllowedID = h.UpperID + 1
				}
				var hasMoreLocalOlder bool
				var qErr error
				rows, hasMoreLocalOlder, qErr = u.store.QueryMessagesBoundedOlder(rCtx, req.SessionID, msgSub, effUpper, minAllowedID, req.Filters, req.Limit)
				if qErr != nil {
					return qErr
				}
				var aErr error
				snapRes, aErr = u.assembleWindowResult(rCtx, req, rows, hasMoreLocalOlder, true, blockingHole, nil, !online)
				return aErr
			}); rErr != nil {
				return WindowResult{}, rErr
			}
			if doneEarly {
				return snapRes, nil
			}
			if insideHole != nil {
				if online {
					if req.Filters.StartMS > 0 {
						if oldestTS, tErr := u.store.OldestContinuousMessageTime(ctx, req.SessionID, msgSub, insideHole.UpperID); tErr == nil && oldestTS > 0 && oldestTS < req.Filters.StartMS {
							return WindowResult{
								HasNewer:       true,
								HasOlder:       false,
								UsedRemoteFill: usedRemoteFill,
								RawMinID:       fillRawMinID,
								RawMaxID:       fillRawMaxID,
							}, nil
						}
					}
					if !fillTried && !u.holeOnCooldown(req.SessionID, req.ThreadID, insideHole.UpperID) {
						fillTried = true
						if rMin, rMax, _, fillErr := u.fillHoleSingleflightMeta(ctx, req.SessionID, req.ThreadID, req.IsForum, "older", *insideHole, effUpper, max(req.Limit, 50)); fillErr == nil {
							recordFill(rMin, rMax)
							continue
						} else if !isDeterministic4xx(fillErr) {
							return WindowResult{}, fillErr
						}
					}
					// M10a: Online 4xx cooldown MUST NOT emit repeating StepPastHole cursor!
					// Keep the hole intact in DB and terminate pagination cleanly (HasOlder=false).
					return WindowResult{
						HasNewer:       true,
						HasOlder:       false,
						UsedRemoteFill: usedRemoteFill,
						RawMinID:       fillRawMinID,
						RawMaxID:       fillRawMaxID,
					}, nil
				}
				return snapRes, nil
			}

			if len(rows) < req.Limit && snapRes.HasOlder && blockingHole != nil && online && !fillTried && !u.holeOnCooldown(req.SessionID, req.ThreadID, blockingHole.UpperID) {
				fillTried = true
				if rMin, rMax, _, fillErr := u.fillHoleSingleflightMeta(ctx, req.SessionID, req.ThreadID, req.IsForum, "older", *blockingHole, blockingHole.UpperID, max(req.Limit, 50)); fillErr == nil {
					recordFill(rMin, rMax)
					continue
				} else {
					lastFillErr = fillErr
				}
			}
			if len(rows) == 0 && lastFillErr != nil && !isDeterministic4xx(lastFillErr) {
				return WindowResult{}, lastFillErr
			}
			if len(snapRes.Items) == 0 && snapRes.HasOlder && snapRes.StepOlderCursor == nil {
				if online && blockingHole != nil && u.holeOnCooldown(req.SessionID, req.ThreadID, blockingHole.UpperID) {
					snapRes.HasOlder = false
				} else if blockingHole != nil && blockingHole.UpperID+1 < req.AnchorID {
					edge := blockingHole.UpperID + 1
					snapRes.FallbackOlderCursor = &edge
				} else if fillRawMinID > 1 && fillRawMinID < req.AnchorID {
					edge := fillRawMinID
					snapRes.FallbackOlderCursor = &edge
				}
			}
			snapRes.UsedRemoteFill, snapRes.RawMinID, snapRes.RawMaxID = usedRemoteFill, fillRawMinID, fillRawMaxID
			return snapRes, nil

		case "newer": // msg_id > req.AnchorID (mirror of older)
			lowerBound := req.AnchorID + 1
			if lowerBound < 1 {
				lowerBound = 1
			}
			if lowerBound > store.MaxHistoryMsgID {
				return WindowResult{HasOlder: true}, nil
			}
			var (
				effLower     int64
				insideHole   *store.HistoryHole
				blockingHole *store.HistoryHole
				rows         []store.MessageRecord
				snapRes      WindowResult
				doneEarly    bool
			)
			// M1: Single WAL read-snapshot transaction for newer boundary + rows + pagination flags.
			if rErr := u.store.WithReadTx(ctx, func(rCtx context.Context) error {
				effLower = lowerBound
				if !online && req.StepPastHole {
					if h, ok, err := u.store.FindEnclosingHole(rCtx, req.SessionID, req.ThreadID, effLower); err != nil {
						return err
					} else if ok {
						if h.UpperID >= store.MaxHistoryMsgID {
							snapRes = WindowResult{HasOlder: true, OfflineBoundary: true}
							doneEarly = true
							return nil
						}
						effLower = h.UpperID + 1
					}
				}
				var maxAllowedID int64 = store.MaxHistoryMsgID
				if h, ok, err := u.store.FindNearestHoleNewer(rCtx, req.SessionID, req.ThreadID, effLower); err != nil {
					return err
				} else if ok {
					hCopy := h
					blockingHole = &hCopy
					if h.LowerID <= effLower {
						insideHole = &hCopy
						if !online {
							var bErr error
							snapRes, bErr = u.assembleOfflineHoleBoundary(rCtx, req, "newer", h)
							return bErr
						}
						return nil
					}
					maxAllowedID = h.LowerID - 1
				}
				var hasMoreLocalNewer bool
				var qErr error
				rows, hasMoreLocalNewer, qErr = u.store.QueryMessagesBoundedNewer(rCtx, req.SessionID, msgSub, effLower, maxAllowedID, req.Filters, req.Limit)
				if qErr != nil {
					return qErr
				}
				var aErr error
				snapRes, aErr = u.assembleWindowResult(rCtx, req, rows, true, hasMoreLocalNewer, nil, blockingHole, !online)
				return aErr
			}); rErr != nil {
				return WindowResult{}, rErr
			}
			if doneEarly {
				return snapRes, nil
			}
			if insideHole != nil {
				if online {
					if !fillTried && !u.holeOnCooldown(req.SessionID, req.ThreadID, insideHole.UpperID) {
						fillTried = true
						if rMin, rMax, _, fillErr := u.fillHoleSingleflightMeta(ctx, req.SessionID, req.ThreadID, req.IsForum, "newer", *insideHole, effLower, max(req.Limit, 50)); fillErr == nil {
							recordFill(rMin, rMax)
							continue
						} else if !isDeterministic4xx(fillErr) {
							return WindowResult{}, fillErr
						}
					}
					// M10a: Online 4xx cooldown MUST NOT emit repeating StepPastHole cursor!
					// Mark OfflineBoundary=true so the frontend never mistakes a 4xx-blocked
					// tail hole for reaching the live tail.
					return WindowResult{
						HasOlder:        true,
						HasNewer:        false,
						OfflineBoundary: true,
						UsedRemoteFill:  usedRemoteFill,
						RawMinID:        fillRawMinID,
						RawMaxID:        fillRawMaxID,
					}, nil
				}
				return snapRes, nil
			}

			if len(rows) < req.Limit && blockingHole != nil && online && !fillTried && !u.holeOnCooldown(req.SessionID, req.ThreadID, blockingHole.UpperID) {
				fillTried = true
				if rMin, rMax, _, fillErr := u.fillHoleSingleflightMeta(ctx, req.SessionID, req.ThreadID, req.IsForum, "newer", *blockingHole, blockingHole.LowerID, max(req.Limit, 50)); fillErr == nil {
					recordFill(rMin, rMax)
					continue
				} else {
					lastFillErr = fillErr
				}
			}
			if len(rows) == 0 && lastFillErr != nil && !isDeterministic4xx(lastFillErr) {
				return WindowResult{}, lastFillErr
			}
			snapRes.UsedRemoteFill, snapRes.RawMinID, snapRes.RawMaxID = usedRemoteFill, fillRawMinID, fillRawMaxID
			return snapRes, nil

		case "around":
			var (
				enclosingHole *store.HistoryHole
				olderHole     *store.HistoryHole
				newerHole     *store.HistoryHole
				olderRows     []store.MessageRecord
				targetRow     *store.MessageRecord
				newerRows     []store.MessageRecord
				snapRes       WindowResult
			)
			// M1: Single WAL read-snapshot transaction for around anchor check, both side hole bounds,
			// bounded around query, and HasAnyHoleOlder/Newer flags!
			if rErr := u.store.WithReadTx(ctx, func(rCtx context.Context) error {
				if h, ok, err := u.store.FindEnclosingHole(rCtx, req.SessionID, req.ThreadID, req.AnchorID); err != nil {
					return err
				} else if ok {
					hCopy := h
					enclosingHole = &hCopy
					hasOlder, _ := u.store.HasAnyHoleOlder(rCtx, req.SessionID, req.ThreadID, req.AnchorID-1)
					hasNewer, _ := u.store.HasAnyHoleNewer(rCtx, req.SessionID, req.ThreadID, req.AnchorID+1)
					snapRes = WindowResult{
						HasOlder:        hasOlder,
						HasNewer:        hasNewer,
						OfflineBoundary: true,
					}
					return nil
				}

				olderMin := int64(1)
				if req.AnchorID > 1 {
					if h, ok, err := u.store.FindNearestHoleOlder(rCtx, req.SessionID, req.ThreadID, req.AnchorID-1); err != nil {
						return err
					} else if ok {
						hCopy := h
						olderHole = &hCopy
						olderMin = h.UpperID + 1
					}
				}
				newerMax := store.MaxHistoryMsgID
				if req.AnchorID < store.MaxHistoryMsgID {
					if h, ok, err := u.store.FindNearestHoleNewer(rCtx, req.SessionID, req.ThreadID, req.AnchorID+1); err != nil {
						return err
					} else if ok {
						hCopy := h
						newerHole = &hCopy
						newerMax = h.LowerID - 1
					}
				}

				var (
					targetDeleted     bool
					hasMoreLocalOlder bool
					hasMoreLocalNewer bool
					qErr              error
				)
				olderRows, targetRow, targetDeleted, newerRows, hasMoreLocalOlder, hasMoreLocalNewer, qErr = u.store.QueryMessagesBoundedAround(
					rCtx, req.SessionID, msgSub, req.AnchorID, olderMin, newerMax, req.Limit,
				)
				if qErr != nil {
					return qErr
				}

				items := make([]store.MessageRecord, 0, len(olderRows)+1+len(newerRows))
				items = append(items, olderRows...)
				if targetRow != nil {
					items = append(items, *targetRow)
				}
				items = append(items, newerRows...)

				firstID := req.AnchorID
				lastID := req.AnchorID
				if len(items) > 0 {
					firstID = items[0].MsgID
					lastID = items[len(items)-1].MsgID
				}
				hasHoleOlder, _ := u.store.HasAnyHoleOlder(rCtx, req.SessionID, req.ThreadID, firstID-1)
				hasHoleNewer, _ := u.store.HasAnyHoleNewer(rCtx, req.SessionID, req.ThreadID, lastID+1)
				snapRes = WindowResult{
					Items:           items,
					TargetFound:     targetRow != nil,
					TargetDeleted:   targetDeleted,
					HasOlder:        hasMoreLocalOlder || hasHoleOlder,
					HasNewer:        hasMoreLocalNewer || hasHoleNewer,
					OfflineBoundary: (!online || lastFillErr != nil) && (olderHole != nil || newerHole != nil),
				}
				return nil
			}); rErr != nil {
				return WindowResult{}, rErr
			}

			if enclosingHole != nil {
				if online && !anchorFillTried && !u.holeOnCooldown(req.SessionID, req.ThreadID, enclosingHole.UpperID) {
					anchorFillTried = true
					if rMin, rMax, _, fillErr := u.fillHoleSingleflightMeta(ctx, req.SessionID, req.ThreadID, req.IsForum, "around", *enclosingHole, req.AnchorID, req.Limit); fillErr == nil {
						recordFill(rMin, rMax)
						continue
					} else {
						lastFillErr = fillErr
					}
				}
				if lastFillErr != nil && !isDeterministic4xx(lastFillErr) {
					return WindowResult{}, lastFillErr
				}
				snapRes.UsedRemoteFill, snapRes.RawMinID, snapRes.RawMaxID = usedRemoteFill, fillRawMinID, fillRawMaxID
				return snapRes, nil
			}

			halfBefore := req.Limit / 2
			halfAfter := req.Limit - halfBefore
			if targetRow != nil && halfAfter > 0 {
				halfAfter--
			}

			// If either side was truncated by an adjacent hole while online (and we didn't already
			// run an anchor-hole around fill, preserving R2-2 exact bounds!), fill and re-read once.
			if online && !anchorFillTried && !sideFillTried {
				sideFillTried = true
				filled := false
				if len(olderRows) < halfBefore && olderHole != nil && !u.holeOnCooldown(req.SessionID, req.ThreadID, olderHole.UpperID) {
					anchor := min(req.AnchorID-1, olderHole.UpperID)
					if rMin, rMax, _, fillErr := u.fillHoleSingleflightMeta(ctx, req.SessionID, req.ThreadID, req.IsForum, "older", *olderHole, anchor, req.Limit); fillErr == nil {
						recordFill(rMin, rMax)
						filled = true
					} else {
						lastFillErr = fillErr
					}
				}
				if len(newerRows) < halfAfter && newerHole != nil && !u.holeOnCooldown(req.SessionID, req.ThreadID, newerHole.UpperID) {
					anchor := max(req.AnchorID+1, newerHole.LowerID)
					if rMin, rMax, _, fillErr := u.fillHoleSingleflightMeta(ctx, req.SessionID, req.ThreadID, req.IsForum, "newer", *newerHole, anchor, req.Limit); fillErr == nil {
						recordFill(rMin, rMax)
						filled = true
					} else {
						lastFillErr = fillErr
					}
				}
				if filled {
					continue
				}
			}

			if len(olderRows) == 0 && targetRow == nil && len(newerRows) == 0 && lastFillErr != nil && !isDeterministic4xx(lastFillErr) {
				return WindowResult{}, lastFillErr
			}
			snapRes.OfflineBoundary = (!online || lastFillErr != nil) && (olderHole != nil || newerHole != nil)
			snapRes.UsedRemoteFill, snapRes.RawMinID, snapRes.RawMaxID = usedRemoteFill, fillRawMinID, fillRawMaxID
			return snapRes, nil

		default:
			return WindowResult{}, errors.ErrInvalidArgument.Newf("Unsupported window direction %q.", req.Direction)
		}
	}
	return WindowResult{}, nil
}

func (u *UserService) assembleWindowResult(
	ctx context.Context,
	req WindowQuery,
	rows []store.MessageRecord,
	hasMoreLocalOlder bool,
	hasMoreLocalNewer bool,
	olderBlockingHole *store.HistoryHole,
	newerBlockingHole *store.HistoryHole,
	offline bool,
) (WindowResult, error) {
	msgSub := msgSubsessionIDForThread(req.ThreadID)
	res := WindowResult{
		Items: rows,
	}

	// Compute authoritative HasOlder (SPEC v3 §1.2.4 / M1 #3).
	if req.Direction == "newer" {
		res.HasOlder = hasMoreLocalOlder
	} else {
		firstRef := req.AnchorID
		if len(rows) > 0 {
			firstRef = rows[0].MsgID
		} else if req.Direction == "latest" {
			firstRef = store.MaxHistoryMsgID
		}
		withinStartBound := true
		if req.Filters.StartMS > 0 {
			if len(rows) > 0 && rows[0].TimestampMS < req.Filters.StartMS {
				withinStartBound = false
			} else if olderBlockingHole != nil {
				if oldestTS, tErr := u.store.OldestContinuousMessageTime(ctx, req.SessionID, msgSub, olderBlockingHole.UpperID); tErr == nil && oldestTS > 0 && oldestTS < req.Filters.StartMS {
					withinStartBound = false
				}
			}
		}
		hasHoleOlder := false
		if withinStartBound && firstRef > 1 {
			hasHoleOlder, _ = u.store.HasAnyHoleOlder(ctx, req.SessionID, req.ThreadID, firstRef-1)
		}
		res.HasOlder = hasMoreLocalOlder || hasHoleOlder
		// Offline cross-hole stepping: if stopped at an older hole edge and local messages exist below it.
		// Point StepOlderCursor at hole.UpperID+1 (Opus R2 §3 Wave 1b #5): offline FindEnclosingHole steps past
		// to hole.LowerID-1, while once back online, StepPastHole is ignored and hole.UpperID fills the hole!
		if offline && !hasMoreLocalOlder && olderBlockingHole != nil && olderBlockingHole.LowerID > 1 {
			if below, _, err := u.store.QueryMessagesBoundedOlder(ctx, req.SessionID, msgSub, olderBlockingHole.LowerID-1, 1, req.Filters, 1); err == nil && len(below) > 0 {
				res.OfflineBoundary = true
				res.HasOlder = true
				edge := olderBlockingHole.UpperID + 1
				res.StepOlderCursor = &edge
			}
		}
	}

	// Compute authoritative HasNewer (R2-1 #2: latest ALWAYS has HasNewer = false!).
	switch req.Direction {
	case "latest":
		res.HasNewer = false
	case "older":
		res.HasNewer = hasMoreLocalNewer
	default: // "newer"
		lastRef := req.AnchorID
		if len(rows) > 0 {
			lastRef = rows[len(rows)-1].MsgID
		}
		hasHoleNewer := false
		if lastRef < store.MaxHistoryMsgID {
			hasHoleNewer, _ = u.store.HasAnyHoleNewer(ctx, req.SessionID, req.ThreadID, lastRef+1)
		}
		res.HasNewer = hasMoreLocalNewer || hasHoleNewer
		if offline && !hasMoreLocalNewer && newerBlockingHole != nil && newerBlockingHole.UpperID < store.MaxHistoryMsgID {
			if above, _, err := u.store.QueryMessagesBoundedNewer(ctx, req.SessionID, msgSub, newerBlockingHole.UpperID+1, store.MaxHistoryMsgID, req.Filters, 1); err == nil && len(above) > 0 {
				res.OfflineBoundary = true
				res.HasNewer = true
				edge := newerBlockingHole.LowerID - 1
				res.StepNewerCursor = &edge
			}
		}
	}

	if offline && (olderBlockingHole != nil || newerBlockingHole != nil) && len(rows) < req.Limit {
		res.OfflineBoundary = true
	}
	return res, nil
}

func (u *UserService) assembleOfflineHoleBoundary(
	ctx context.Context,
	req WindowQuery,
	dir string,
	hole store.HistoryHole,
) (WindowResult, error) {
	msgSub := msgSubsessionIDForThread(req.ThreadID)
	res := WindowResult{
		OfflineBoundary: true,
	}
	if dir == "older" {
		res.HasNewer = true
		if hole.LowerID > 1 {
			if below, _, err := u.store.QueryMessagesBoundedOlder(ctx, req.SessionID, msgSub, hole.LowerID-1, 1, req.Filters, 1); err == nil && len(below) > 0 {
				res.HasOlder = true
				edge := hole.UpperID + 1
				res.StepOlderCursor = &edge
			}
		}
	} else {
		res.HasOlder = true
		if hole.UpperID < store.MaxHistoryMsgID {
			if above, _, err := u.store.QueryMessagesBoundedNewer(ctx, req.SessionID, msgSub, hole.UpperID+1, store.MaxHistoryMsgID, req.Filters, 1); err == nil && len(above) > 0 {
				res.HasNewer = true
				edge := hole.LowerID - 1
				res.StepNewerCursor = &edge
			}
		}
	}
	return res, nil
}

// applyMessagePageByteBudget enforces the Channel v1 3.5 MiB soft page budget and 3,670,016 B MaxItemBytes limit
// without requiring a full-conversation load into memory (SPEC v3 §0.2 #1).
func applyMessagePageByteBudget(items []model.Message, recs []store.MessageRecord, reverse bool) ([]model.Message, []store.MessageRecord, bool, error) {
	if len(items) == 0 {
		return []model.Message{}, nil, false, nil
	}
	used := 2 // JSON array brackets "[]"
	if reverse {
		start := len(items)
		trimmed := false
		for i := len(items) - 1; i >= 0; i-- {
			raw, err := json.Marshal(items[i])
			if err != nil {
				return nil, nil, false, err
			}
			if len(raw) > morningchannel.MaxItemBytes {
				return nil, nil, false, errors.ErrInvalidArgument.New("An item exceeds the record byte limit.")
			}
			cost := len(raw)
			if start < len(items) {
				cost++ // comma
			}
			if used+cost > defaultMessagePageBudget {
				if start < len(items) {
					trimmed = true
					break
				}
				start = i
				trimmed = i > 0
				break
			}
			used += cost
			start = i
		}
		return items[start:], recs[start:], trimmed, nil
	}

	end := 0
	trimmed := false
	for i := 0; i < len(items); i++ {
		raw, err := json.Marshal(items[i])
		if err != nil {
			return nil, nil, false, err
		}
		if len(raw) > morningchannel.MaxItemBytes {
			return nil, nil, false, errors.ErrInvalidArgument.New("An item exceeds the record byte limit.")
		}
		cost := len(raw)
		if end > 0 {
			cost++
		}
		if used+cost > defaultMessagePageBudget {
			if end > 0 {
				trimmed = true
				break
			}
			end = i + 1
			trimmed = i+1 < len(items)
			break
		}
		used += cost
		end = i + 1
	}
	return items[:end], recs[:end], trimmed, nil
}

// handleMessageList implements message.list via the unified Postbox hole-aware ReadMessageWindow
// with strict SQL LIMIT queries (SPEC v3 §1.2.4 / N1 / R2-1 / R2-4).
func (u *UserService) handleMessageList(ctx context.Context, call *morningchannel.Call) error {
	var req model.MessageQuery
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.list arguments.")
	}
	if req.Limit < 0 || req.Limit > 500 || (req.After != "" && req.Before != "") || req.After == "END" {
		return errors.ErrInvalidArgument.New("Invalid pagination parameters.")
	}
	startTime, endTime, err := req.TimeRange()
	if err != nil {
		return errors.ErrInvalidArgument.New(err.Error())
	}

	conv, threadID, err := u.resolveWindowThread(ctx, req.SessionID, req.SubsessionID)
	if err != nil {
		return err
	}

	// NB #4: Opening a session with unreadCount > 0 schedules a coalesced lightweight reconcile.
	if req.Before == "END" && conv.UnreadCount > 0 && u.isOnline() && u.readReconciler != nil {
		u.readReconciler.ScheduleDialogIfDue(req.SessionID, 15*time.Second)
	}

	var startMS, endMS int64
	if !startTime.IsZero() {
		startMS = startTime.UnixMilli()
	}
	if !endTime.IsZero() {
		endMS = endTime.UnixMilli()
	}

	effLimit := req.Limit
	if effLimit <= 0 {
		effLimit = 100
	}
	filter := store.MessageWindowFilter{
		StartMS:  startMS,
		EndMS:    endMS,
		MsgType:  req.Type,
		SenderID: req.SenderID,
	}
	scope := fmt.Sprintf("messages:v1:%s|%s|%s|%s|%s|%s",
		req.SessionID, req.SubsessionID, req.Start, req.End, req.Type, req.SenderID)

	// Decode cursor if provided.
	var (
		cursor       messageListCursor
		anchorID     int64
		stepPastHole bool
		direction    string
		reverse      bool
	)
	switch {
	case req.Before == "END":
		direction = "latest"
		reverse = true
	case req.Before != "":
		if err := morningchannel.DecodeCursor(req.Before, &cursor); err != nil {
			return err
		}
		if cursor.Version != messageListCursorVersion || cursor.Scope != scope {
			return errors.ErrInvalidArgument.New("Cursor belongs to another query.")
		}
		id, pErr := parseMessageCursorMsgID(cursor.Position)
		if pErr != nil {
			return pErr
		}
		anchorID = id
		stepPastHole = cursor.StepPastHole
		direction = "older"
		reverse = true
	case req.After != "":
		if err := morningchannel.DecodeCursor(req.After, &cursor); err != nil {
			return err
		}
		if cursor.Version != messageListCursorVersion || cursor.Scope != scope {
			return errors.ErrInvalidArgument.New("Cursor belongs to another query.")
		}
		id, pErr := parseMessageCursorMsgID(cursor.Position)
		if pErr != nil {
			return pErr
		}
		anchorID = id
		stepPastHole = cursor.StepPastHole
		direction = "newer"
		reverse = false
	default:
		// Forward from oldest continuous start (before == "" && after == "").
		direction = "forward_start"
		reverse = false
	}

	// R2-4(a): Non-live sessions (preview/left) requesting latest insert tail hole [prevMax+1, MaxInt32] throttled 10s.
	if direction == "latest" && conv.Membership != contract.MembershipJoined {
		if u.shouldInsertPreviewTailHole(req.SessionID, threadID) {
			prevMax, _ := u.store.MaxStoredMessageID(ctx, req.SessionID, msgSubsessionIDForThread(threadID))
			_, _ = u.store.InsertHole(ctx, req.SessionID, threadID, max(1, prevMax+1), store.MaxHistoryMsgID, true)
		}
	}

	hasFilter := req.Type != "" || req.SenderID != "" || !startTime.IsZero() || !endTime.IsZero()
	online := u.isOnline()

	var win WindowResult
	if direction == "forward_start" {
		win, err = u.readForwardStartWindow(ctx, conv, threadID, filter, effLimit, hasFilter, online)
	} else if hasFilter && (direction == "latest" || direction == "older") {
		win, err = u.readFilteredWindowWithBudget(ctx, WindowQuery{
			SessionID:    req.SessionID,
			SubsessionID: req.SubsessionID,
			ThreadID:     threadID,
			IsForum:      conv.IsForum,
			Direction:    direction,
			AnchorID:     anchorID,
			Limit:        effLimit,
			Filters:      filter,
			AllowRemote:  true,
			StepPastHole: stepPastHole,
		})
	} else {
		win, err = u.ReadMessageWindow(ctx, WindowQuery{
			SessionID:    req.SessionID,
			SubsessionID: req.SubsessionID,
			ThreadID:     threadID,
			IsForum:      conv.IsForum,
			Direction:    direction,
			AnchorID:     anchorID,
			Limit:        effLimit,
			Filters:      filter,
			AllowRemote:  true,
			StepPastHole: stepPastHole,
		})
	}
	if err != nil {
		return u.failUserCall(call, err, nil)
	}

	hydrated := u.hydrateMessageListWithMode(ctx, req.SessionID, conv.Title, win.Items, false, true)
	items, keptRecs, budgetTrimmed, bErr := applyMessagePageByteBudget(hydrated, win.Items, reverse)
	if bErr != nil {
		return bErr
	}
	if budgetTrimmed {
		if reverse {
			win.HasOlder = true
		} else {
			win.HasNewer = true
		}
	}

	var pag model.Pagination
	pag.HasMoreBefore = win.HasOlder
	pag.HasMoreAfter = win.HasNewer
	if direction == "latest" {
		pag.HasMoreAfter = false
	}

	if pag.HasMoreBefore {
		var beforeCur messageListCursor
		if win.StepOlderCursor != nil {
			beforeCur = messageListCursor{
				Version:      messageListCursorVersion,
				Scope:        scope,
				Position:     formatMessageCursorPosition(0, *win.StepOlderCursor),
				StepPastHole: true,
			}
		} else if len(keptRecs) > 0 {
			beforeCur = messageListCursor{
				Version:  messageListCursorVersion,
				Scope:    scope,
				Position: formatMessageCursorPosition(keptRecs[0].TimestampMS, keptRecs[0].MsgID),
			}
		} else if win.FallbackOlderCursor != nil {
			beforeCur = messageListCursor{
				Version:  messageListCursorVersion,
				Scope:    scope,
				Position: formatMessageCursorPosition(0, *win.FallbackOlderCursor),
			}
		}
		if beforeCur.Position != "" {
			if tok, cErr := morningchannel.EncodeCursor(beforeCur); cErr == nil {
				pag.BeforeCursor = tok
			}
		} else {
			pag.HasMoreBefore = false
		}
	}
	if pag.HasMoreAfter {
		var afterCur messageListCursor
		if win.StepNewerCursor != nil {
			afterCur = messageListCursor{
				Version:      messageListCursorVersion,
				Scope:        scope,
				Position:     formatMessageCursorPosition(0, *win.StepNewerCursor),
				StepPastHole: true,
			}
		} else if len(keptRecs) > 0 {
			last := keptRecs[len(keptRecs)-1]
			afterCur = messageListCursor{
				Version:  messageListCursorVersion,
				Scope:    scope,
				Position: formatMessageCursorPosition(last.TimestampMS, last.MsgID),
			}
		}
		if afterCur.Position != "" {
			if tok, cErr := morningchannel.EncodeCursor(afterCur); cErr == nil {
				pag.AfterCursor = tok
			}
		} else {
			pag.HasMoreAfter = false
		}
	}

	u.scheduleVideoThumbBackfill(req.SessionID, conv.Title, keptRecs)

	return call.JSON(model.MessagePage{
		Items:      items,
		Pagination: pag,
		Total:      nil, // SPEC v3 §0.2 #1: omit expensive COUNT(*)
	})
}

// readForwardStartWindow handles message.list(before="", after="") without crossing holes.
func (u *UserService) readForwardStartWindow(
	ctx context.Context,
	conv store.ConversationRecord,
	threadID int64,
	filter store.MessageWindowFilter,
	limit int,
	hasFilter bool,
	online bool,
) (WindowResult, error) {
	if err := u.store.EnsureThreadInitialized(ctx, conv.SessionID, threadID, true); err != nil {
		return WindowResult{}, err
	}
	msgSub := msgSubsessionIDForThread(threadID)

	// If head hole touches top while online, fill it first so we have a valid top segment.
	if headHole, ok, err := u.store.FindHoleTouchingTop(ctx, conv.SessionID, threadID); err != nil {
		return WindowResult{}, err
	} else if ok && online && !u.holeOnCooldown(conv.SessionID, threadID, headHole.UpperID) {
		if fillErr := u.fillHoleSingleflight(ctx, conv.SessionID, threadID, conv.IsForum, "latest", headHole, 0, max(limit, 50)); fillErr != nil && !isDeterministic4xx(fillErr) {
			if maxID, _ := u.store.MaxStoredMessageID(ctx, conv.SessionID, msgSub); maxID == 0 {
				return WindowResult{}, fillErr
			}
		}
	}

	budgetDeadline := u.now().Add(u.historyFilterBudget)
	budgetExhausted := false
	for round := 0; ; round++ {
		var (
			topBound     int64
			olderHole    *store.HistoryHole
			rows         []store.MessageRecord
			hasMoreNewer bool
			oldestTS     int64
		)
		// M1: Single WAL read-snapshot transaction for cursorless forward start!
		if rErr := u.store.WithReadTx(ctx, func(rCtx context.Context) error {
			topBound = store.MaxHistoryMsgID
			if headHole, ok, err := u.store.FindHoleTouchingTop(rCtx, conv.SessionID, threadID); err != nil {
				return err
			} else if ok {
				topBound = headHole.LowerID - 1
			}
			var minAllowedID int64 = 1
			if topBound >= 1 {
				if h, ok, err := u.store.FindNearestHoleOlder(rCtx, conv.SessionID, threadID, topBound); err != nil {
					return err
				} else if ok {
					hCopy := h
					olderHole = &hCopy
					minAllowedID = h.UpperID + 1
				}
			}
			if topBound >= 1 && minAllowedID <= topBound {
				var qErr error
				rows, hasMoreNewer, qErr = u.store.QueryMessagesBoundedNewer(rCtx, conv.SessionID, msgSub, minAllowedID, topBound, filter, limit)
				if qErr != nil {
					return qErr
				}
			}
			if olderHole != nil && filter.StartMS > 0 {
				oldestTS, _ = u.store.OldestContinuousMessageTime(rCtx, conv.SessionID, msgSub, olderHole.UpperID)
			}
			return nil
		}); rErr != nil {
			return WindowResult{}, rErr
		}

		// Check if we should backfill older hole (1 page for unfiltered when < limit; under 8s budget for filtered).
		shouldFillOlder := len(rows) < limit && olderHole != nil && online && !u.holeOnCooldown(conv.SessionID, threadID, olderHole.UpperID)
		if shouldFillOlder && filter.StartMS > 0 {
			if oldestTS > 0 && oldestTS < filter.StartMS {
				shouldFillOlder = false
			}
		}
		if shouldFillOlder && (!hasFilter && round >= 1) {
			shouldFillOlder = false
		}
		if shouldFillOlder {
			fillCtx := ctx
			var cancel context.CancelFunc
			if hasFilter {
				rem := budgetDeadline.Sub(u.now())
				if rem <= 0 {
					budgetExhausted = true
					break
				}
				fillCtx, cancel = context.WithTimeout(ctx, rem)
			}
			fillErr := u.fillHoleSingleflight(fillCtx, conv.SessionID, threadID, conv.IsForum, "older", *olderHole, min(topBound, olderHole.UpperID), max(limit, 50))
			timedOut := hasFilter && stderrors.Is(fillCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
			if cancel != nil {
				cancel()
			}
			if fillErr != nil {
				_, isFlood := mtproto.RetryAfterSeconds(fillErr)
				if hasFilter && !isFlood && !telegram.IsFrozen(fillErr) && !telegram.IsAuthLost(fillErr) &&
					(stderrors.Is(fillErr, context.DeadlineExceeded) || timedOut) {
					budgetExhausted = true
					break
				}
				if len(rows) == 0 && !isDeterministic4xx(fillErr) {
					return WindowResult{}, fillErr
				}
				return WindowResult{
					Items:    rows,
					HasOlder: olderHole != nil,
					HasNewer: hasMoreNewer,
				}, nil
			}
			continue
		}

		if hasFilter && budgetExhausted && len(rows) == 0 && olderHole != nil {
			return WindowResult{}, errors.ErrUnavailable.New("Filtered history backfill timed out before reaching target window; retry.")
		}
		hasOlder := false
		if olderHole != nil {
			withinStart := true
			if filter.StartMS > 0 {
				if len(rows) > 0 && rows[0].TimestampMS < filter.StartMS {
					withinStart = false
				} else if oldestTS > 0 && oldestTS < filter.StartMS {
					withinStart = false
				}
			}
			hasOlder = withinStart
		}
		return WindowResult{
			Items:    rows,
			HasOlder: hasOlder,
			HasNewer: hasMoreNewer,
		}, nil
	}
	return WindowResult{}, errors.ErrUnavailable.New("Filtered history backfill timed out before reaching target window; retry.")
}

// readFilteredWindowWithBudget fills older holes under the 8s HistoryFilterBudget for filtered latest/older queries (SPEC v3 §1.2.4).
func (u *UserService) readFilteredWindowWithBudget(ctx context.Context, req WindowQuery) (WindowResult, error) {
	budgetDeadline := u.now().Add(u.historyFilterBudget)
	budgetExhausted := false
	online := u.isOnline()
	msgSub := msgSubsessionIDForThread(req.ThreadID)

	for {
		win, err := u.ReadMessageWindow(ctx, req)
		if err != nil {
			return WindowResult{}, err
		}
		if len(win.Items) >= req.Limit || !online || !win.HasOlder {
			return win, nil
		}
		upperRef := store.MaxHistoryMsgID
		if req.Direction == "older" {
			upperRef = req.AnchorID - 1
		}
		if len(win.Items) > 0 {
			upperRef = win.Items[0].MsgID - 1
		}
		if upperRef < 1 {
			return win, nil
		}
		hole, hasHole, hErr := u.store.FindNearestHoleOlder(ctx, req.SessionID, req.ThreadID, upperRef)
		if hErr != nil {
			return win, nil
		}
		if !hasHole {
			localReq := req
			localReq.AllowRemote = false
			localReq.StepPastHole = false
			return u.ReadMessageWindow(ctx, localReq)
		}
		if u.holeOnCooldown(req.SessionID, req.ThreadID, hole.UpperID) {
			return win, nil
		}
		if req.Filters.StartMS > 0 {
			oldestTS, _ := u.store.OldestContinuousMessageTime(ctx, req.SessionID, msgSub, hole.UpperID)
			if oldestTS > 0 && oldestTS < req.Filters.StartMS {
				localReq := req
				localReq.AllowRemote = false
				localReq.StepPastHole = false
				return u.ReadMessageWindow(ctx, localReq)
			}
		}
		rem := budgetDeadline.Sub(u.now())
		if rem <= 0 {
			budgetExhausted = true
			break
		}
		callCtx, cancel := context.WithTimeout(ctx, rem)
		fillErr := u.fillHoleSingleflight(callCtx, req.SessionID, req.ThreadID, req.IsForum, "older", hole, min(upperRef, hole.UpperID), max(req.Limit, 50))
		timedOut := stderrors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		cancel()
		if fillErr != nil {
			_, isFlood := mtproto.RetryAfterSeconds(fillErr)
			if !isFlood && !telegram.IsFrozen(fillErr) && !telegram.IsAuthLost(fillErr) &&
				(stderrors.Is(fillErr, context.DeadlineExceeded) || timedOut) {
				budgetExhausted = true
				break
			}
			if len(win.Items) == 0 && !isDeterministic4xx(fillErr) {
				return WindowResult{}, fillErr
			}
			return win, nil
		}
	}
	if budgetExhausted {
		win, err := u.ReadMessageWindow(ctx, WindowQuery{
			SessionID:    req.SessionID,
			SubsessionID: req.SubsessionID,
			ThreadID:     req.ThreadID,
			IsForum:      req.IsForum,
			Direction:    req.Direction,
			AnchorID:     req.AnchorID,
			Limit:        req.Limit,
			Filters:      req.Filters,
			AllowRemote:  false,
		})
		if err == nil && len(win.Items) > 0 {
			return win, nil
		}
		return WindowResult{}, errors.ErrUnavailable.New("Filtered history backfill timed out before reaching target window; retry.")
	}
	return WindowResult{}, nil
}

// handleMessageContext implements message.context using the exact same ReadMessageWindow (SPEC v3 §1.2.4).
func (u *UserService) handleMessageContext(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID    string `json:"sessionID"`
		SubsessionID string `json:"subsessionID,omitempty"`
		MessageID    string `json:"messageID"`
		Direction    string `json:"direction,omitempty"`
		Limit        int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.context arguments.")
	}
	if _, err := tgid.ParseSessionID(req.SessionID); err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	targetMsgID, err := strconv.ParseInt(req.MessageID, 10, 64)
	if err != nil || targetMsgID <= 0 {
		return errors.ErrInvalidArgument.New("Invalid messageID.")
	}
	direction := req.Direction
	if direction == "" {
		direction = "around"
	}
	if direction != "around" && direction != "older" && direction != "newer" {
		return errors.ErrInvalidArgument.New("direction must be one of around, older, newer.")
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 40
	}
	if limit > 100 {
		limit = 100
	}

	conv, threadID, err := u.resolveWindowThread(ctx, req.SessionID, req.SubsessionID)
	if err != nil {
		return err
	}

	win, err := u.ReadMessageWindow(ctx, WindowQuery{
		SessionID:    req.SessionID,
		SubsessionID: req.SubsessionID,
		ThreadID:     threadID,
		IsForum:      conv.IsForum,
		Direction:    direction,
		AnchorID:     targetMsgID,
		Limit:        limit,
		AllowRemote:  true,
	})
	if err != nil {
		// Degrade gracefully to local result on upstream error (Opus R3 #3).
		u.logger.Debug().Err(err).Str("session_id", req.SessionID).Int64("message_id", targetMsgID).Msg("message.context remote fill failed; degrading to local")
		localWin, lErr := u.ReadMessageWindow(ctx, WindowQuery{
			SessionID:    req.SessionID,
			SubsessionID: req.SubsessionID,
			ThreadID:     threadID,
			IsForum:      conv.IsForum,
			Direction:    direction,
			AnchorID:     targetMsgID,
			Limit:        limit,
			AllowRemote:  false,
		})
		if lErr != nil {
			return errors.ErrInternal.Wrap(lErr, "Failed to read local message context.")
		}
		localWin.OfflineBoundary = true
		win = localWin
	}

	hydrated := u.hydrateMessageList(ctx, req.SessionID, conv.Title, win.Items, false)
	if !win.OfflineBoundary {
		u.scheduleVideoThumbBackfill(req.SessionID, conv.Title, win.Items)
	}

	var oldestStr, newestStr string
	if len(win.Items) > 0 {
		oldestStr = strconv.FormatInt(win.Items[0].MsgID, 10)
		newestStr = strconv.FormatInt(win.Items[len(win.Items)-1].MsgID, 10)
	} else if win.UsedRemoteFill && win.RawMinID > 0 && win.RawMaxID > 0 {
		oldestStr = strconv.FormatInt(win.RawMinID, 10)
		newestStr = strconv.FormatInt(win.RawMaxID, 10)
	}
	targetDeleted := win.TargetDeleted
	if direction == "around" && !win.TargetFound && !targetDeleted && !win.OfflineBoundary {
		// If anchorID is NOT in any hole and not present in DB, it is proven absent/deleted!
		if _, inHole, _ := u.store.FindEnclosingHole(ctx, req.SessionID, threadID, targetMsgID); !inHole {
			targetDeleted = true
		}
	}
	source := "local"
	if win.UsedRemoteFill {
		source = "remote_context"
	}

	return call.JSON(MessageContextResponse{
		Items:           hydrated,
		TargetFound:     win.TargetFound,
		TargetDeleted:   targetDeleted,
		HasOlder:        win.HasOlder,
		HasNewer:        win.HasNewer,
		OldestID:        oldestStr,
		NewestID:        newestStr,
		OfflineBoundary: win.OfflineBoundary,
		Source:          source,
	})
}

// handleMessageEstimate checks history_holes over the target range, fills missing holes under budget,
// and returns common.unavailable if the window remains incomplete (SPEC v3 §1.2.5 / M9 #1).
func (u *UserService) handleMessageEstimate(ctx context.Context, call *morningchannel.Call) error {
	var req model.MessageEstimateQuery
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.estimate arguments.")
	}
	conv, threadID, err := u.resolveWindowThread(ctx, req.SessionID, req.SubsessionID)
	if err != nil {
		return err
	}
	if err := u.store.EnsureThreadInitialized(ctx, req.SessionID, threadID, true); err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to initialize thread history.")
	}

	now := u.now().UTC()
	var startTime, endTime time.Time
	if req.Start != "" {
		startTime, err = parseEstimateBound(req.Start, false)
		if err != nil {
			return errors.ErrInvalidArgument.New("Invalid start timestamp.")
		}
	}
	if req.End != "" {
		endTime, err = parseEstimateBound(req.End, true)
		if err != nil {
			return errors.ErrInvalidArgument.New("Invalid end timestamp.")
		}
	} else {
		endTime = now
	}
	if endTime.After(now) {
		endTime = now
	}

	granularity := req.G
	if granularity == "" {
		if !startTime.IsZero() && endTime.Sub(startTime) < 24*time.Hour {
			granularity = "hour"
		} else {
			granularity = "day"
		}
	}
	if granularity != "hour" && granularity != "day" {
		return errors.ErrInvalidArgument.New("Granularity g must be hour or day.")
	}

	var targetStartMS int64
	if !startTime.IsZero() {
		if granularity == "hour" {
			targetStartMS = startTime.UTC().Truncate(time.Hour).UnixMilli()
		} else {
			targetStartMS = startOfDayUTC(startTime).UnixMilli()
		}
	}

	msgSub := msgSubsessionIDForThread(threadID)

	// Check whether target range has zero holes from top down to targetStartMS (or 0 holes total if startTime.IsZero).
	nextMissingHole := func() (*store.HistoryHole, string, int64, bool, error) {
		if headHole, ok, hErr := u.store.FindHoleTouchingTop(ctx, req.SessionID, threadID); hErr != nil {
			return nil, "", 0, false, hErr
		} else if ok {
			return &headHole, "latest", 0, true, nil
		}
		h, ok, hErr := u.store.FindNearestHoleOlder(ctx, req.SessionID, threadID, store.MaxHistoryMsgID)
		if hErr != nil {
			return nil, "", 0, false, hErr
		}
		if !ok {
			return nil, "", 0, false, nil // 0 holes!
		}
		if startTime.IsZero() {
			return &h, "older", h.UpperID, true, nil
		}
		oldestTS, tErr := u.store.OldestContinuousMessageTime(ctx, req.SessionID, msgSub, h.UpperID)
		if tErr != nil {
			return nil, "", 0, false, tErr
		}
		if oldestTS > 0 && oldestTS < targetStartMS {
			return nil, "", 0, false, nil // continuous segment above h already covers targetStartMS!
		}
		return &h, "older", h.UpperID, true, nil
	}

	missingHole, fillDir, fillAnchor, incomplete, hErr := nextMissingHole()
	if hErr != nil {
		return errors.ErrInternal.Wrap(hErr, "Failed to inspect history holes.")
	}
	if incomplete {
		if u.isOnline() {
			budgetDeadline := u.now().Add(u.historyFilterBudget)
			for incomplete && u.now().Before(budgetDeadline) {
				if u.holeOnCooldown(req.SessionID, threadID, missingHole.UpperID) {
					break
				}
				rem := budgetDeadline.Sub(u.now())
				if rem <= 0 {
					break
				}
				callCtx, cancel := context.WithTimeout(ctx, rem)
				fillErr := u.fillHoleSingleflight(callCtx, req.SessionID, threadID, conv.IsForum, fillDir, *missingHole, fillAnchor, 50)
				cancel()
				if fillErr != nil {
					if _, ok := mtproto.RetryAfterSeconds(fillErr); ok || telegram.IsFrozen(fillErr) || telegram.IsAuthLost(fillErr) {
						return u.failUserCall(call, fillErr, nil)
					}
					return errors.ErrUnavailable.Wrap(fillErr, "Message history for requested estimate range is incomplete; retry later.")
				}
				missingHole, fillDir, fillAnchor, incomplete, hErr = nextMissingHole()
				if hErr != nil {
					return errors.ErrInternal.Wrap(hErr, "Failed to inspect history holes.")
				}
			}
		}
		if incomplete {
			return errors.ErrUnavailable.New("Message history for requested estimate range is incomplete; retry later.")
		}
	}

	// Determine safe lower msg_id bound (above any remaining hole below targetStartMS).
	var lowerBound int64 = 1
	if h, ok, _ := u.store.FindNearestHoleOlder(ctx, req.SessionID, threadID, store.MaxHistoryMsgID); ok {
		lowerBound = h.UpperID + 1
	}
	records, err := u.store.QueryMessagesInRange(ctx, req.SessionID, msgSub, lowerBound, store.MaxHistoryMsgID, 0, 0)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to estimate messages.")
	}

	if startTime.IsZero() {
		if len(records) > 0 && records[0].TimestampMS > 0 {
			startTime = time.UnixMilli(records[0].TimestampMS).UTC()
		} else {
			startTime = endTime.Add(-24 * time.Hour)
		}
	}

	var effStart, effEnd time.Time
	var step time.Duration
	if granularity == "hour" {
		step = time.Hour
		effStart = startTime.UTC().Truncate(time.Hour)
		effEnd = endTime.UTC().Truncate(time.Hour)
		if endTime.UTC().After(effEnd) {
			effEnd = effEnd.Add(time.Hour)
		}
		if !effEnd.After(effStart) {
			effEnd = effStart.Add(time.Hour)
		}
		if effEnd.Sub(effStart) > 366*24*time.Hour {
			return errors.ErrInvalidArgument.New("Hour granularity supports at most 366 days.")
		}
	} else {
		step = 24 * time.Hour
		effStart = startOfDayUTC(startTime)
		effEnd = startOfDayUTC(endTime)
		if endTime.UTC().After(effEnd) {
			effEnd = effEnd.Add(24 * time.Hour)
		}
		if !effEnd.After(effStart) {
			effEnd = effStart.Add(24 * time.Hour)
		}
		if effEnd.Sub(effStart) > 3660*24*time.Hour {
			return errors.ErrInvalidArgument.New("Day granularity supports at most 3660 days.")
		}
	}

	buckets := make(map[int64]*model.MessageEstimateItem)
	total := model.MessageEstimateCounts{
		Types: make(map[string]int64),
	}

	for _, rec := range records {
		if rec.TimestampMS <= 0 {
			continue
		}
		t := time.UnixMilli(rec.TimestampMS).UTC()
		if t.Before(effStart) || !t.Before(effEnd) {
			continue
		}
		var bStart time.Time
		if granularity == "hour" {
			bStart = t.Truncate(time.Hour)
		} else {
			bStart = startOfDayUTC(t)
		}
		key := bStart.Unix()
		item, exists := buckets[key]
		if !exists {
			item = &model.MessageEstimateItem{
				Start: bStart,
				End:   bStart.Add(step),
				Types: make(map[string]int64),
			}
			buckets[key] = item
		}
		item.Messages++
		item.Types[rec.MsgType]++
		total.Messages++
		total.Types[rec.MsgType]++
		if rec.MsgType == model.MessageTypeText {
			tb := int64(rec.TextBytes)
			if tb == 0 {
				tb = int64(len(rec.Content))
			}
			item.TextBytes += tb
			total.TextBytes += tb
		}
	}

	keys := make([]int64, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	items := make([]model.MessageEstimateItem, 0, len(keys))
	for _, k := range keys {
		items = append(items, *buckets[k])
	}

	return call.JSON(model.MessageEstimate{
		G:     granularity,
		Start: effStart,
		End:   effEnd,
		Total: total,
		Items: items,
	})
}

// SyncConversation backfills up to maxPages of holes for sessionID (or refreshes directory when sessionID == "").
func (u *UserService) SyncConversation(ctx context.Context, sessionID, subsessionID string, maxPages int, refreshMeta bool) (SyncConversationResult, error) {
	if err := u.requireUpstreamWritable(); err != nil {
		return SyncConversationResult{}, err
	}
	if maxPages <= 0 {
		maxPages = 5
	}
	if maxPages > 50 {
		maxPages = 50
	}
	if sessionID == "" {
		if err := u.SyncDirectory(mtproto.WithInteractive(ctx)); err != nil {
			return SyncConversationResult{}, err
		}
		return SyncConversationResult{}, nil
	}

	peer, err := tgid.ParseSessionID(sessionID)
	if err != nil {
		return SyncConversationResult{}, errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	conv, threadID, err := u.resolveWindowThread(ctx, sessionID, subsessionID)
	if err != nil {
		return SyncConversationResult{}, err
	}
	if err := u.store.EnsureThreadInitialized(ctx, sessionID, threadID, true); err != nil {
		return SyncConversationResult{}, err
	}

	if refreshMeta && conv.IsForum {
		topics, complete, tErr := u.backend.SyncForumTopics(mtproto.WithInteractive(ctx), peer, 0)
		if tErr != nil {
			return SyncConversationResult{}, tErr
		}
		// M4 & M9: Guard stale topic snapshots against overwriting newer local unread, and only write
		// topics_synced_at when full pagination genuinely completed.
		if txErr := u.persistSyncedTopics(ctx, sessionID, topics, complete); txErr != nil {
			return SyncConversationResult{}, txErr
		}
	}

	var fetched int
	msgSub := msgSubsessionIDForThread(threadID)

	for page := 0; page < maxPages; page++ {
		var (
			targetHole store.HistoryHole
			found      bool
			fillDir    string
			fillAnchor int64
		)
		if h, ok, hErr := u.store.FindHoleTouchingTop(ctx, sessionID, threadID); hErr != nil {
			return SyncConversationResult{}, hErr
		} else if ok {
			targetHole, found, fillDir, fillAnchor = h, true, "latest", 0
		} else if h, ok, hErr := u.store.FindNearestHoleOlder(ctx, sessionID, threadID, store.MaxHistoryMsgID); hErr != nil {
			return SyncConversationResult{}, hErr
		} else if ok {
			targetHole, found, fillDir, fillAnchor = h, true, "older", h.UpperID
		}
		if !found {
			break
		}
		// M10b: Share the 20s 4xx cooldown gate with message.list / message.context!
		if u.holeOnCooldown(sessionID, threadID, targetHole.UpperID) {
			break
		}
		// M11: Reuse exact newlyInserted returned by CommitHoleFill (ZERO COUNT(*) scans!).
		_, _, newlyInserted, fillErr := u.fillHoleSingleflightMeta(ctx, sessionID, threadID, conv.IsForum, fillDir, targetHole, fillAnchor, 50)
		if fillErr != nil {
			if isDeterministic4xx(fillErr) {
				break
			}
			return SyncConversationResult{}, fillErr
		}
		fetched += newlyInserted
	}

	// Determine oldest continuous message ID and whether history is exhausted.
	var maxHoleUpper int64
	exhausted := true
	if h, ok, _ := u.store.FindNearestHoleOlder(ctx, sessionID, threadID, store.MaxHistoryMsgID); ok {
		if h.UpperID < store.MaxHistoryMsgID || h.LowerID == 1 {
			exhausted = false
			if h.UpperID < store.MaxHistoryMsgID {
				maxHoleUpper = h.UpperID
			}
		}
	}
	var oldestStr string
	if oldestRows, _, qErr := u.store.QueryMessagesBoundedNewer(ctx, sessionID, msgSub, maxHoleUpper+1, store.MaxHistoryMsgID, store.MessageWindowFilter{}, 1); qErr == nil && len(oldestRows) > 0 {
		oldestStr = strconv.FormatInt(oldestRows[0].MsgID, 10)
	}
	return SyncConversationResult{
		FetchedMessages:    fetched,
		OldestCoveredMsgID: oldestStr,
		HistoryExhausted:   exhausted,
	}, nil
}
