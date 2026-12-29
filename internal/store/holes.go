package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// MaxHistoryMsgID is the inclusive upper bound of the Telegram 32-bit message ID timeline.
const MaxHistoryMsgID int64 = math.MaxInt32

// HistoryHole represents a closed interval [LowerID, UpperID] of un-fetched message IDs
// for a single (SessionID, ThreadID) timeline (SPEC v3 §1.2).
// Invariant: 1 <= LowerID <= UpperID <= MaxHistoryMsgID, and for any two holes in the same
// thread, h[i].UpperID + 1 < h[i+1].LowerID (strictly disjoint and non-adjacent).
type HistoryHole struct {
	SessionID string
	ThreadID  int64
	LowerID   int64
	UpperID   int64
}

// HoleFillCommit specifies an atomic hole-fill write + optimistic hole punch (SPEC v3 §1.2.2 / M3b / NB #5 / NB #6).
type HoleFillCommit struct {
	SessionID              string
	ThreadID               int64
	IsUser                 bool
	PreGen                 int64           // history_threads.hole_gen read BEFORE the remote RPC
	Messages               []MessageRecord // messages to persist (deleted local rows are NEVER resurrected, NB #6)
	PunchLower             int64           // inclusive lower bound to punch (<= 0 means do not punch)
	PunchUpper             int64           // inclusive upper bound to punch (may be MaxHistoryMsgID)
	FallbackUpper          int64           // fallback upper bound when PunchUpper == MaxHistoryMsgID and curGen != PreGen
	UpdateConversationMeta bool            // when true, atomically update conversations.last_msg_* inside the SAME tx (M8)
	UpdateTopicMeta        bool            // when true, incrementally update topics.reply_count / local_reply_count / last_reply_* (NB #5 / M11)
	InternalTopicID        string          // "topic:1" | "topic:<N>"
	TopicAnchorMsgID       int64           // anchor msg_id excluded from reply_count
}

// HoleFillResult reports the exact accepted writes from CommitHoleFill (M8a, M11).
type HoleFillResult struct {
	NewlyInserted      int
	MaxAcceptedVisible *MessageRecord
}

// MessageWindowFilter filters bounded SQL LIMIT message queries (SPEC v3 §1.2.4 / N1).
type MessageWindowFilter struct {
	StartMS  int64 // inclusive; 0 = unbounded
	EndMS    int64 // exclusive; 0 = unbounded
	MsgType  string
	SenderID string
}

// HistorySummary reports derived history completeness and earliest continuous timestamp (SPEC v3 §1.2.5 / M9).
type HistorySummary struct {
	Exhausted              bool
	OldestContinuousTimeMS int64
}

// ThreadIDForConversation maps (isForum, subsessionID) into the internal history_holes.thread_id space:
//   - Non-forum with "" -> 0
//   - Forum General ("" or "topic:1") -> 1
//   - Named forum topic ("topic:<N>") -> N
func ThreadIDForConversation(isForum bool, subsessionID string) int64 {
	if subsessionID == "" {
		if isForum {
			return 1
		}
		return 0
	}
	if subsessionID == GeneralTopicSubsessionID {
		return 1
	}
	if rest, ok := strings.CutPrefix(subsessionID, "topic:"); ok {
		if n, err := strconv.ParseInt(rest, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	if isForum {
		return 1
	}
	return 0
}

// EnsureThreadInitialized guarantees (sessionID, threadID) has an explicit history_threads marker.
// Fast path (Opus R2 §3 Wave 1b #1): checks readDB FIRST so steady-state reads never contend on writeDB.
// Only opens a write transaction when the marker is absent, inserting [1, MaxHistoryMsgID] for User accounts (M2).
func (s *Store) EnsureThreadInitialized(ctx context.Context, sessionID string, threadID int64, isUser bool) error {
	if sessionID == "" {
		return fmt.Errorf("store: empty session_id")
	}
	var marker int
	err := s.r(ctx).QueryRowContext(ctx,
		`SELECT 1 FROM history_threads WHERE session_id = ? AND thread_id = ?`,
		sessionID, threadID,
	).Scan(&marker)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return s.WithTx(ctx, func(txCtx context.Context) error {
		_, txErr := s.ensureThreadInitializedTx(txCtx, sessionID, threadID, isUser)
		return txErr
	})
}

// GetThreadHoleGen returns the current hole_gen for (sessionID, threadID), initializing the thread
// if needed. Uses readDB fast path when already initialized.
func (s *Store) GetThreadHoleGen(ctx context.Context, sessionID string, threadID int64, isUser bool) (int64, error) {
	if sessionID == "" {
		return 0, fmt.Errorf("store: empty session_id")
	}
	var gen int64
	err := s.r(ctx).QueryRowContext(ctx,
		`SELECT hole_gen FROM history_threads WHERE session_id = ? AND thread_id = ?`,
		sessionID, threadID,
	).Scan(&gen)
	if err == nil {
		return gen, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	err = s.WithTx(ctx, func(txCtx context.Context) error {
		var txErr error
		gen, txErr = s.ensureThreadInitializedTx(txCtx, sessionID, threadID, isUser)
		return txErr
	})
	return gen, err
}

// ensureThreadInitializedTx ensures (sessionID, threadID) exists in history_threads inside an active write tx.
// On first creation for a User account, unconditionally inserts [1, MaxHistoryMsgID] regardless of any
// scattered/pre-existing rows in messages (SPEC v3 §1.2.1 / M2).
func (s *Store) ensureThreadInitializedTx(ctx context.Context, sessionID string, threadID int64, isUser bool) (int64, error) {
	q := s.w(ctx)
	res, err := q.ExecContext(ctx,
		`INSERT OR IGNORE INTO history_threads (session_id, thread_id, hole_gen) VALUES (?, ?, 0)`,
		sessionID, threadID,
	)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		if isUser {
			if _, err := q.ExecContext(ctx,
				`INSERT INTO history_holes (session_id, thread_id, lower_id, upper_id) VALUES (?, ?, 1, ?)`,
				sessionID, threadID, MaxHistoryMsgID,
			); err != nil {
				return 0, err
			}
		}
		return 0, nil
	}
	var holeGen int64
	err = q.QueryRowContext(ctx,
		`SELECT hole_gen FROM history_threads WHERE session_id = ? AND thread_id = ?`,
		sessionID, threadID,
	).Scan(&holeGen)
	return holeGen, err
}

// InsertHole inserts [lowerID, upperID] into history_holes, merging overlapping/adjacent holes
// and incrementing history_threads.hole_gen atomically.
func (s *Store) InsertHole(ctx context.Context, sessionID string, threadID, lowerID, upperID int64, isUser bool) (int64, error) {
	var gen int64
	err := s.WithTx(ctx, func(txCtx context.Context) error {
		var txErr error
		gen, txErr = s.InsertHoleTx(txCtx, sessionID, threadID, lowerID, upperID, isUser)
		return txErr
	})
	return gen, err
}

// InsertHoleTx inserts [lowerID, upperID] inside an active write transaction, merging overlapping/adjacent
// holes and incrementing history_threads.hole_gen (SPEC v3 §1.2.2 / M3b).
func (s *Store) InsertHoleTx(txCtx context.Context, sessionID string, threadID, lowerID, upperID int64, isUser bool) (int64, error) {
	if sessionID == "" {
		return 0, fmt.Errorf("store: empty session_id")
	}
	gen, err := s.ensureThreadInitializedTx(txCtx, sessionID, threadID, isUser)
	if err != nil || !isUser {
		return gen, err
	}
	if lowerID < 1 {
		lowerID = 1
	}
	if upperID > MaxHistoryMsgID {
		upperID = MaxHistoryMsgID
	}
	if lowerID > upperID {
		return gen, nil
	}

	adjLower := lowerID - 1
	if adjLower < 1 {
		adjLower = 1
	}
	adjUpper := upperID
	if adjUpper < MaxHistoryMsgID {
		adjUpper++
	}

	q := s.w(txCtx)
	rows, err := q.QueryContext(txCtx, `
		SELECT lower_id, upper_id
		FROM history_holes
		WHERE session_id = ? AND thread_id = ? AND upper_id >= ? AND lower_id <= ?
		ORDER BY upper_id ASC
	`, sessionID, threadID, adjLower, adjUpper)
	if err != nil {
		return 0, err
	}
	mergedLower := lowerID
	mergedUpper := upperID
	matched := 0
	for rows.Next() {
		var l, u int64
		if scanErr := rows.Scan(&l, &u); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		if l < mergedLower {
			mergedLower = l
		}
		if u > mergedUpper {
			mergedUpper = u
		}
		matched++
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return 0, rErr
	}
	if cErr := rows.Close(); cErr != nil {
		return 0, cErr
	}

	if matched > 0 {
		if _, err := q.ExecContext(txCtx, `
			DELETE FROM history_holes
			WHERE session_id = ? AND thread_id = ? AND upper_id >= ? AND lower_id <= ?
		`, sessionID, threadID, adjLower, adjUpper); err != nil {
			return 0, err
		}
	}
	if _, err := q.ExecContext(txCtx, `
		INSERT INTO history_holes (session_id, thread_id, lower_id, upper_id)
		VALUES (?, ?, ?, ?)
	`, sessionID, threadID, mergedLower, mergedUpper); err != nil {
		return 0, err
	}

	var newGen int64
	err = q.QueryRowContext(txCtx, `
		UPDATE history_threads
		SET hole_gen = hole_gen + 1
		WHERE session_id = ? AND thread_id = ?
		RETURNING hole_gen
	`, sessionID, threadID).Scan(&newGen)
	return newGen, err
}

// RemoveHole punches [lowerID, upperID] out of history_holes, splitting or trimming intersecting holes.
func (s *Store) RemoveHole(ctx context.Context, sessionID string, threadID, lowerID, upperID int64, isUser bool) error {
	return s.WithTx(ctx, func(txCtx context.Context) error {
		return s.RemoveHoleTx(txCtx, sessionID, threadID, lowerID, upperID, isUser)
	})
}

// RemoveHoleTx punches [lowerID, upperID] inside an active write transaction.
func (s *Store) RemoveHoleTx(txCtx context.Context, sessionID string, threadID, lowerID, upperID int64, isUser bool) error {
	if sessionID == "" {
		return fmt.Errorf("store: empty session_id")
	}
	if _, err := s.ensureThreadInitializedTx(txCtx, sessionID, threadID, isUser); err != nil {
		return err
	}
	if !isUser {
		return nil
	}
	return s.removeHoleTx(txCtx, sessionID, threadID, lowerID, upperID)
}

func (s *Store) removeHoleTx(txCtx context.Context, sessionID string, threadID, lowerID, upperID int64) error {
	if lowerID < 1 {
		lowerID = 1
	}
	if upperID > MaxHistoryMsgID {
		upperID = MaxHistoryMsgID
	}
	if lowerID > upperID {
		return nil
	}

	q := s.w(txCtx)
	rows, err := q.QueryContext(txCtx, `
		SELECT lower_id, upper_id
		FROM history_holes
		WHERE session_id = ? AND thread_id = ? AND upper_id >= ? AND lower_id <= ?
		ORDER BY upper_id ASC
	`, sessionID, threadID, lowerID, upperID)
	if err != nil {
		return err
	}
	var overlapping []HistoryHole
	for rows.Next() {
		var h HistoryHole
		h.SessionID = sessionID
		h.ThreadID = threadID
		if scanErr := rows.Scan(&h.LowerID, &h.UpperID); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		overlapping = append(overlapping, h)
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return rErr
	}
	if cErr := rows.Close(); cErr != nil {
		return cErr
	}
	if len(overlapping) == 0 {
		return nil
	}

	if _, err := q.ExecContext(txCtx, `
		DELETE FROM history_holes
		WHERE session_id = ? AND thread_id = ? AND upper_id >= ? AND lower_id <= ?
	`, sessionID, threadID, lowerID, upperID); err != nil {
		return err
	}

	for _, h := range overlapping {
		if h.LowerID < lowerID {
			if _, err := q.ExecContext(txCtx, `
				INSERT INTO history_holes (session_id, thread_id, lower_id, upper_id)
				VALUES (?, ?, ?, ?)
			`, sessionID, threadID, h.LowerID, lowerID-1); err != nil {
				return err
			}
		}
		if h.UpperID > upperID {
			if _, err := q.ExecContext(txCtx, `
				INSERT INTO history_holes (session_id, thread_id, lower_id, upper_id)
				VALUES (?, ?, ?, ?)
			`, sessionID, threadID, upperID+1, h.UpperID); err != nil {
				return err
			}
		}
	}
	return nil
}

// CommitHoleFill atomically persists hole-filled messages (never resurrecting locally deleted rows, NB #6),
// punches the hole with optimistic hole_gen verification (M3b), and incrementally updates topic reply_count (NB #5 / M11).
func (s *Store) CommitHoleFill(ctx context.Context, req HoleFillCommit) (HoleFillResult, error) {
	if req.SessionID == "" {
		return HoleFillResult{}, fmt.Errorf("store: CommitHoleFill requires session_id")
	}
	var out HoleFillResult
	err := s.WithTx(ctx, func(txCtx context.Context) error {
		curGen, err := s.ensureThreadInitializedTx(txCtx, req.SessionID, req.ThreadID, req.IsUser)
		if err != nil {
			return err
		}
		var (
			topicNewReplyIDs       []int64
			topicBatchVisibleCount int
			latestTopicMsg         MessageRecord
		)
		for _, msg := range req.Messages {
			// NB #6: Hole fill MUST NEVER resurrect locally soft-deleted (is_deleted = 1) rows!
			existing, ok, gErr := s.GetMessage(txCtx, msg.SessionID, msg.MsgID)
			if gErr != nil {
				return gErr
			}
			if ok && existing.IsDeleted {
				continue
			}
			_, inserted, uErr := s.UpsertMessage(txCtx, msg)
			if uErr != nil {
				return uErr
			}
			if msg.Visible && !msg.IsDeleted {
				if out.MaxAcceptedVisible == nil || msg.MsgID > out.MaxAcceptedVisible.MsgID {
					recCopy := msg
					out.MaxAcceptedVisible = &recCopy
				}
				if req.UpdateTopicMeta && msg.MsgID != req.TopicAnchorMsgID {
					topicBatchVisibleCount++
				}
			}
			if inserted && msg.Visible && !msg.IsDeleted {
				out.NewlyInserted++
				if req.UpdateTopicMeta && msg.MsgID != req.TopicAnchorMsgID {
					topicNewReplyIDs = append(topicNewReplyIDs, msg.MsgID)
				}
			}
			if req.UpdateTopicMeta && msg.Visible && !msg.IsDeleted && msg.MsgID != req.TopicAnchorMsgID && msg.MsgID > latestTopicMsg.MsgID {
				latestTopicMsg = msg
			}
		}

		// M3b: Optimistic hole_gen check — only punch through MaxHistoryMsgID if no concurrent gap
		// incremented hole_gen while the remote RPC was in flight!
		effUpper := req.PunchUpper
		if effUpper == MaxHistoryMsgID && curGen != req.PreGen {
			effUpper = req.FallbackUpper
		}
		if req.IsUser && req.PunchLower > 0 && req.PunchLower <= effUpper {
			if err := s.removeHoleTx(txCtx, req.SessionID, req.ThreadID, req.PunchLower, effUpper); err != nil {
				return err
			}
		}

		// M8: Update conversation preview atomically INSIDE the SAME write transaction using ONLY
		// accepted non-deleted visible records so concurrent deletes can never be overwritten!
		if req.UpdateConversationMeta && out.MaxAcceptedVisible != nil && out.MaxAcceptedVisible.MsgID > 0 {
			preview := formatStoredPreview(out.MaxAcceptedVisible.SenderName, out.MaxAcceptedVisible.Content, out.MaxAcceptedVisible.MsgType)
			if uErr := s.UpdateConversationLastMessageTx(txCtx, req.SessionID, out.MaxAcceptedVisible.MsgID, out.MaxAcceptedVisible.TimestampMS, preview); uErr != nil {
				return uErr
			}
		}

		// NB #5 / M11: Incrementally update topic local_reply_count, reply_count, and latest preview WITHOUT COUNT(*).
		if req.UpdateTopicMeta && req.InternalTopicID != "" && (len(topicNewReplyIDs) > 0 || topicBatchVisibleCount > 0 || latestTopicMsg.MsgID > 0) {
			if err := s.incrementTopicFromHoleFillTx(txCtx, req.SessionID, req.InternalTopicID, topicNewReplyIDs, topicBatchVisibleCount, latestTopicMsg); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

func (s *Store) incrementTopicFromHoleFillTx(txCtx context.Context, sessionID, internalTopicID string, newReplyIDs []int64, batchVisibleCount int, latestMsg MessageRecord) error {
	topic, exists, err := s.GetTopic(txCtx, sessionID, internalTopicID)
	if err != nil || !exists {
		return err
	}
	// M11 / NB #5: Pure O(1) incremental reply_count + local_reply_count update (ZERO COUNT(*)).
	// local_reply_count accumulates every newly inserted visible non-anchor reply across multi-page fills;
	// reply_count is MAX(oldReplyCount + newlyInsertedAboveOldLast, local_reply_count) so:
	//   - Backfilling multiple older pages (96..100, 91..95) raises local_reply_count 0->5->10 -> reply_count=10;
	//   - Filling a new reply 101 above summary Last=100, ReplyCount=10 raises reply_count 10->11 (replay stays 11).
	newAboveOldLast := 0
	for _, id := range newReplyIDs {
		if id > topic.LastReplyMsgID {
			newAboveOldLast++
		}
	}
	nextLocalCount := max(topic.LocalReplyCount+len(newReplyIDs), batchVisibleCount)
	nextReplyCount := max(topic.ReplyCount+newAboveOldLast, nextLocalCount)
	nextLastID := topic.LastReplyMsgID
	nextLastTime := topic.LastReplyTimeMS
	nextLastPreview := topic.LastReplyPreview
	if latestMsg.MsgID > nextLastID {
		nextLastID = latestMsg.MsgID
		nextLastTime = latestMsg.TimestampMS
		nextLastPreview = formatStoredPreview(latestMsg.SenderName, latestMsg.Content, latestMsg.MsgType)
	} else if latestMsg.MsgID > 0 && latestMsg.MsgID == nextLastID {
		if latestMsg.TimestampMS > nextLastTime || nextLastTime == 0 {
			nextLastTime = latestMsg.TimestampMS
		}
		if p := formatStoredPreview(latestMsg.SenderName, latestMsg.Content, latestMsg.MsgType); p != "" {
			nextLastPreview = p
		}
	}
	if topic.AnchorMsgID > 0 && nextLastID > topic.AnchorMsgID && nextReplyCount < 1 {
		nextReplyCount = 1
	}
	if nextReplyCount == topic.ReplyCount && nextLocalCount == topic.LocalReplyCount && nextLastID == topic.LastReplyMsgID && nextLastTime == topic.LastReplyTimeMS && nextLastPreview == topic.LastReplyPreview {
		return nil
	}
	_, err = s.w(txCtx).ExecContext(txCtx, `
		UPDATE topics
		SET reply_count = ?, local_reply_count = ?, last_reply_msg_id = ?, last_reply_time_ms = ?, last_reply_preview = ?, updated_at = ?
		WHERE session_id = ? AND subsession_id = ?
	`, nextReplyCount, nextLocalCount, nextLastID, nextLastTime, nextLastPreview, time.Now().UnixMilli(), sessionID, internalTopicID)
	return err
}

// PunchLiveMessageTx updates history_holes when a single live (non-edit) message arrives (SPEC v3 §1.2.2 / M3b):
//   - If enclosed in a tail hole [lower, MaxHistoryMsgID], punches [msgID, MaxHistoryMsgID] (preserving [lower, msgID-1]).
//   - If enclosed in an interior hole, punches only [msgID, msgID] (preserving both sides).
func (s *Store) PunchLiveMessageTx(txCtx context.Context, sessionID string, threadID, msgID int64, isUser bool) error {
	if sessionID == "" || msgID <= 0 {
		return nil
	}
	if _, err := s.ensureThreadInitializedTx(txCtx, sessionID, threadID, isUser); err != nil {
		return err
	}
	if !isUser {
		return nil
	}
	hole, found, err := s.findEnclosingHoleTx(txCtx, sessionID, threadID, msgID)
	if err != nil || !found {
		return err
	}
	if hole.UpperID == MaxHistoryMsgID {
		return s.removeHoleTx(txCtx, sessionID, threadID, msgID, MaxHistoryMsgID)
	}
	return s.removeHoleTx(txCtx, sessionID, threadID, msgID, msgID)
}

func (s *Store) findEnclosingHoleTx(txCtx context.Context, sessionID string, threadID, msgID int64) (HistoryHole, bool, error) {
	var h HistoryHole
	h.SessionID = sessionID
	h.ThreadID = threadID
	err := s.w(txCtx).QueryRowContext(txCtx, `
		SELECT lower_id, upper_id
		FROM history_holes
		WHERE session_id = ? AND thread_id = ? AND upper_id >= ? AND lower_id <= ?
		ORDER BY upper_id ASC
		LIMIT 1
	`, sessionID, threadID, msgID, msgID).Scan(&h.LowerID, &h.UpperID)
	if errors.Is(err, sql.ErrNoRows) {
		return HistoryHole{}, false, nil
	}
	if err != nil {
		return HistoryHole{}, false, err
	}
	return h, true, nil
}

// ListHoles returns all holes for (sessionID, threadID) ordered by upper_id ASC.
func (s *Store) ListHoles(ctx context.Context, sessionID string, threadID int64) ([]HistoryHole, error) {
	rows, err := s.r(ctx).QueryContext(ctx, `
		SELECT lower_id, upper_id
		FROM history_holes
		WHERE session_id = ? AND thread_id = ?
		ORDER BY upper_id ASC
	`, sessionID, threadID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []HistoryHole
	for rows.Next() {
		var h HistoryHole
		h.SessionID = sessionID
		h.ThreadID = threadID
		if err := rows.Scan(&h.LowerID, &h.UpperID); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// FindHoleTouchingTop returns the tail hole [lower, MaxHistoryMsgID] if one exists.
func (s *Store) FindHoleTouchingTop(ctx context.Context, sessionID string, threadID int64) (HistoryHole, bool, error) {
	var h HistoryHole
	h.SessionID = sessionID
	h.ThreadID = threadID
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT lower_id, upper_id
		FROM history_holes
		WHERE session_id = ? AND thread_id = ? AND upper_id = ?
		LIMIT 1
	`, sessionID, threadID, MaxHistoryMsgID).Scan(&h.LowerID, &h.UpperID)
	if errors.Is(err, sql.ErrNoRows) {
		return HistoryHole{}, false, nil
	}
	if err != nil {
		return HistoryHole{}, false, err
	}
	return h, true, nil
}

// FindEnclosingHole returns the hole containing msgID, if any.
func (s *Store) FindEnclosingHole(ctx context.Context, sessionID string, threadID, msgID int64) (HistoryHole, bool, error) {
	if msgID < 1 {
		return HistoryHole{}, false, nil
	}
	var h HistoryHole
	h.SessionID = sessionID
	h.ThreadID = threadID
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT lower_id, upper_id
		FROM history_holes
		WHERE session_id = ? AND thread_id = ? AND upper_id >= ? AND lower_id <= ?
		ORDER BY upper_id ASC
		LIMIT 1
	`, sessionID, threadID, msgID, msgID).Scan(&h.LowerID, &h.UpperID)
	if errors.Is(err, sql.ErrNoRows) {
		return HistoryHole{}, false, nil
	}
	if err != nil {
		return HistoryHole{}, false, err
	}
	return h, true, nil
}

// FindNearestHoleOlder returns the highest hole with lower_id <= upperBound (R2-1: MAY contain upperBound).
func (s *Store) FindNearestHoleOlder(ctx context.Context, sessionID string, threadID, upperBound int64) (HistoryHole, bool, error) {
	if upperBound < 1 {
		return HistoryHole{}, false, nil
	}
	var h HistoryHole
	h.SessionID = sessionID
	h.ThreadID = threadID
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT lower_id, upper_id
		FROM history_holes
		WHERE session_id = ? AND thread_id = ? AND lower_id <= ?
		ORDER BY upper_id DESC
		LIMIT 1
	`, sessionID, threadID, upperBound).Scan(&h.LowerID, &h.UpperID)
	if errors.Is(err, sql.ErrNoRows) {
		return HistoryHole{}, false, nil
	}
	if err != nil {
		return HistoryHole{}, false, err
	}
	return h, true, nil
}

// FindNearestHoleNewer returns the lowest hole with upper_id >= lowerBound (R2-1: MAY contain lowerBound).
func (s *Store) FindNearestHoleNewer(ctx context.Context, sessionID string, threadID, lowerBound int64) (HistoryHole, bool, error) {
	if lowerBound > MaxHistoryMsgID {
		return HistoryHole{}, false, nil
	}
	if lowerBound < 1 {
		lowerBound = 1
	}
	var h HistoryHole
	h.SessionID = sessionID
	h.ThreadID = threadID
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT lower_id, upper_id
		FROM history_holes
		WHERE session_id = ? AND thread_id = ? AND upper_id >= ?
		ORDER BY upper_id ASC
		LIMIT 1
	`, sessionID, threadID, lowerBound).Scan(&h.LowerID, &h.UpperID)
	if errors.Is(err, sql.ErrNoRows) {
		return HistoryHole{}, false, nil
	}
	if err != nil {
		return HistoryHole{}, false, err
	}
	return h, true, nil
}

// HasHoleBetween reports whether any hole intersects the closed interval [lowerID, upperID].
func (s *Store) HasHoleBetween(ctx context.Context, sessionID string, threadID, lowerID, upperID int64) (bool, error) {
	if lowerID < 1 {
		lowerID = 1
	}
	if upperID > MaxHistoryMsgID {
		upperID = MaxHistoryMsgID
	}
	if lowerID > upperID {
		return false, nil
	}
	var dummy int
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT 1
		FROM history_holes
		WHERE session_id = ? AND thread_id = ? AND upper_id >= ? AND lower_id <= ?
		LIMIT 1
	`, sessionID, threadID, lowerID, upperID).Scan(&dummy)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// HasAnyHoleOlder reports whether any hole starts at or below upperBound.
func (s *Store) HasAnyHoleOlder(ctx context.Context, sessionID string, threadID, upperBound int64) (bool, error) {
	if upperBound < 1 {
		return false, nil
	}
	return s.HasHoleBetween(ctx, sessionID, threadID, 1, upperBound)
}

// HasAnyHoleNewer reports whether any hole ends at or above lowerBound.
func (s *Store) HasAnyHoleNewer(ctx context.Context, sessionID string, threadID, lowerBound int64) (bool, error) {
	if lowerBound > MaxHistoryMsgID {
		return false, nil
	}
	return s.HasHoleBetween(ctx, sessionID, threadID, lowerBound, MaxHistoryMsgID)
}

// QueryMessagesBoundedOlder returns up to limit visible, non-deleted messages with
// lowerInclusive <= msg_id <= upperInclusive, ordered chronologically ascending (msg_id ASC),
// using idx_messages_session_sub_msgid with strict SQL LIMIT (limit+1) (SPEC v3 §1.2.4 / N1).
func (s *Store) QueryMessagesBoundedOlder(
	ctx context.Context,
	sessionID, subsessionID string,
	upperInclusive, lowerInclusive int64,
	filter MessageWindowFilter,
	limit int,
) (rows []MessageRecord, hasMore bool, err error) {
	if limit <= 0 {
		return nil, false, nil
	}
	if lowerInclusive < 1 {
		lowerInclusive = 1
	}
	if upperInclusive < lowerInclusive {
		return nil, false, nil
	}
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT ` + messageSelectCols + ` FROM messages INDEXED BY idx_messages_session_sub_msgid WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0 AND msg_id <= ? AND msg_id >= ?`)
	args = append(args, sessionID, subsessionID, upperInclusive, lowerInclusive)
	appendWindowFilterSQL(&sb, &args, filter)
	sb.WriteString(` ORDER BY msg_id DESC LIMIT ?`)
	args = append(args, limit+1)

	sqlRows, qErr := s.r(ctx).QueryContext(ctx, sb.String(), args...)
	if qErr != nil {
		return nil, false, qErr
	}
	defer func() { _ = sqlRows.Close() }()

	recs := make([]MessageRecord, 0, min(limit+1, 128))
	for sqlRows.Next() {
		rec, scanErr := scanMessageRow(sqlRows)
		if scanErr != nil {
			return nil, false, scanErr
		}
		recs = append(recs, rec)
	}
	if err := sqlRows.Err(); err != nil {
		return nil, false, err
	}
	if len(recs) > limit {
		hasMore = true
		recs = recs[:limit]
	}
	for i, j := 0, len(recs)-1; i < j; i, j = i+1, j-1 {
		recs[i], recs[j] = recs[j], recs[i]
	}
	return recs, hasMore, nil
}

// QueryMessagesBoundedNewer returns up to limit visible, non-deleted messages with
// lowerInclusive <= msg_id <= upperInclusive, ordered chronologically ascending (msg_id ASC),
// using idx_messages_session_sub_msgid with strict SQL LIMIT (limit+1) (SPEC v3 §1.2.4 / N1).
func (s *Store) QueryMessagesBoundedNewer(
	ctx context.Context,
	sessionID, subsessionID string,
	lowerInclusive, upperInclusive int64,
	filter MessageWindowFilter,
	limit int,
) (rows []MessageRecord, hasMore bool, err error) {
	if limit <= 0 {
		return nil, false, nil
	}
	if lowerInclusive < 1 {
		lowerInclusive = 1
	}
	if upperInclusive > MaxHistoryMsgID {
		upperInclusive = MaxHistoryMsgID
	}
	if lowerInclusive > upperInclusive {
		return nil, false, nil
	}
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT ` + messageSelectCols + ` FROM messages INDEXED BY idx_messages_session_sub_msgid WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0 AND msg_id >= ? AND msg_id <= ?`)
	args = append(args, sessionID, subsessionID, lowerInclusive, upperInclusive)
	appendWindowFilterSQL(&sb, &args, filter)
	sb.WriteString(` ORDER BY msg_id ASC LIMIT ?`)
	args = append(args, limit+1)

	sqlRows, qErr := s.r(ctx).QueryContext(ctx, sb.String(), args...)
	if qErr != nil {
		return nil, false, qErr
	}
	defer func() { _ = sqlRows.Close() }()

	recs := make([]MessageRecord, 0, min(limit+1, 128))
	for sqlRows.Next() {
		rec, scanErr := scanMessageRow(sqlRows)
		if scanErr != nil {
			return nil, false, scanErr
		}
		recs = append(recs, rec)
	}
	if err := sqlRows.Err(); err != nil {
		return nil, false, err
	}
	if len(recs) > limit {
		hasMore = true
		recs = recs[:limit]
	}
	return recs, hasMore, nil
}

// QueryMessagesBoundedAround returns a bounded window around anchorID clamped to [olderMin, newerMax]
// without crossing any holes, using strict SQL LIMIT queries (SPEC v3 §1.2.4 / N1).
func (s *Store) QueryMessagesBoundedAround(
	ctx context.Context,
	sessionID, subsessionID string,
	anchorID, olderMin, newerMax int64,
	limit int,
) (older []MessageRecord, target *MessageRecord, targetDeleted bool, newer []MessageRecord, hasMoreOlder bool, hasMoreNewer bool, err error) {
	if limit <= 0 {
		limit = 40
	}
	if rec, ok, gErr := s.GetMessage(ctx, sessionID, anchorID); gErr != nil {
		return nil, nil, false, nil, false, false, gErr
	} else if ok {
		if rec.IsDeleted {
			targetDeleted = true
		} else if rec.Visible && rec.SubsessionID == subsessionID {
			rCopy := rec
			target = &rCopy
		}
	}
	halfBefore := limit / 2
	halfAfter := limit - halfBefore
	if target != nil && halfAfter > 0 {
		halfAfter--
	}
	if anchorID > 1 && olderMin <= anchorID-1 {
		if halfBefore > 0 {
			older, hasMoreOlder, err = s.QueryMessagesBoundedOlder(ctx, sessionID, subsessionID, anchorID-1, olderMin, MessageWindowFilter{}, halfBefore)
			if err != nil {
				return nil, nil, false, nil, false, false, err
			}
		} else {
			var probe int
			pErr := s.r(ctx).QueryRowContext(ctx, `
				SELECT 1 FROM messages INDEXED BY idx_messages_session_sub_msgid
				WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0 AND msg_id <= ? AND msg_id >= ?
				LIMIT 1
			`, sessionID, subsessionID, anchorID-1, olderMin).Scan(&probe)
			if pErr == nil {
				hasMoreOlder = true
			} else if !errors.Is(pErr, sql.ErrNoRows) {
				return nil, nil, false, nil, false, false, pErr
			}
		}
	}
	if anchorID < MaxHistoryMsgID && anchorID+1 <= newerMax {
		if halfAfter > 0 {
			newer, hasMoreNewer, err = s.QueryMessagesBoundedNewer(ctx, sessionID, subsessionID, anchorID+1, newerMax, MessageWindowFilter{}, halfAfter)
			if err != nil {
				return nil, nil, false, nil, false, false, err
			}
		} else {
			var probe int
			pErr := s.r(ctx).QueryRowContext(ctx, `
				SELECT 1 FROM messages INDEXED BY idx_messages_session_sub_msgid
				WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0 AND msg_id >= ? AND msg_id <= ?
				LIMIT 1
			`, sessionID, subsessionID, anchorID+1, newerMax).Scan(&probe)
			if pErr == nil {
				hasMoreNewer = true
			} else if !errors.Is(pErr, sql.ErrNoRows) {
				return nil, nil, false, nil, false, false, pErr
			}
		}
	}
	return older, target, targetDeleted, newer, hasMoreOlder, hasMoreNewer, nil
}

// QueryMessagesInRange returns all visible, non-deleted messages within [lowerInclusive, upperInclusive]
// (and optional time bounds) ordered by msg_id ASC. Used by message.estimate after hole continuity is verified.
func (s *Store) QueryMessagesInRange(
	ctx context.Context,
	sessionID, subsessionID string,
	lowerInclusive, upperInclusive int64,
	startMS, endMS int64,
) ([]MessageRecord, error) {
	if lowerInclusive < 1 {
		lowerInclusive = 1
	}
	if upperInclusive > MaxHistoryMsgID {
		upperInclusive = MaxHistoryMsgID
	}
	if lowerInclusive > upperInclusive {
		return nil, nil
	}
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT ` + messageSelectCols + ` FROM messages INDEXED BY idx_messages_session_sub_msgid WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0 AND msg_id >= ? AND msg_id <= ?`)
	args = append(args, sessionID, subsessionID, lowerInclusive, upperInclusive)
	if startMS > 0 {
		sb.WriteString(` AND timestamp_ms >= ?`)
		args = append(args, startMS)
	}
	if endMS > 0 {
		sb.WriteString(` AND timestamp_ms < ?`)
		args = append(args, endMS)
	}
	sb.WriteString(` ORDER BY msg_id ASC`)

	rows, err := s.r(ctx).QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []MessageRecord
	for rows.Next() {
		rec, scanErr := scanMessageRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func appendWindowFilterSQL(sb *strings.Builder, args *[]any, filter MessageWindowFilter) {
	if filter.StartMS > 0 {
		sb.WriteString(` AND timestamp_ms >= ?`)
		*args = append(*args, filter.StartMS)
	}
	if filter.EndMS > 0 {
		sb.WriteString(` AND timestamp_ms < ?`)
		*args = append(*args, filter.EndMS)
	}
	if filter.MsgType != "" {
		sb.WriteString(` AND msg_type = ?`)
		*args = append(*args, filter.MsgType)
	}
	if filter.SenderID != "" {
		sb.WriteString(` AND sender_id = ?`)
		*args = append(*args, filter.SenderID)
	}
}

// MaxStoredMessageID returns the highest visible, non-deleted msg_id for (sessionID, subsessionID)
// using idx_messages_session_sub_msgid (LIMIT 1).
func (s *Store) MaxStoredMessageID(ctx context.Context, sessionID, subsessionID string) (int64, error) {
	if sessionID == "" {
		return 0, nil
	}
	var maxID int64
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT msg_id
		FROM messages
		WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0
		ORDER BY msg_id DESC
		LIMIT 1
	`, sessionID, subsessionID).Scan(&maxID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return maxID, err
}

// OldestContinuousMessageTime returns the earliest timestamp_ms among visible, non-deleted messages
// strictly above minMsgIDExclusive in (sessionID, subsessionID).
func (s *Store) OldestContinuousMessageTime(ctx context.Context, sessionID, subsessionID string, minMsgIDExclusive int64) (int64, error) {
	if sessionID == "" {
		return 0, nil
	}
	var ts int64
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT timestamp_ms
		FROM messages
		WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0 AND msg_id > ?
		ORDER BY msg_id ASC
		LIMIT 1
	`, sessionID, subsessionID, minMsgIDExclusive).Scan(&ts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return ts, err
}

// BatchSessionHistorySummary computes historySync summaries (exhausted & oldestContinuousTimeMS)
// for sessionIDs in a single batched SQL query (zero N+1 queries, SPEC v3 §1.2.5 / M9 #2).
// Per Opus R2 §3 Wave 1b #6, a tail open hole [lower > 1, MaxHistoryMsgID] is ignored when
// computing Exhausted so upgraded sessions with complete history still report complete.
func (s *Store) BatchSessionHistorySummary(ctx context.Context, sessionIDs []string, isBot bool) (map[string]HistorySummary, error) {
	out := make(map[string]HistorySummary, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(sessionIDs))
	unique := make([]string, 0, len(sessionIDs))
	for _, id := range sessionIDs {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return out, nil
	}

	const chunkSize = 400
	for start := 0; start < len(unique); start += chunkSize {
		end := min(start+chunkSize, len(unique))
		chunk := unique[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)+4)
		for i, id := range chunk {
			placeholders[i] = "?"
			args = append(args, id)
		}
		query := fmt.Sprintf(`
			SELECT
				c.session_id,
				EXISTS(
					SELECT 1 FROM history_threads ht
					WHERE ht.session_id = c.session_id
					  AND ht.thread_id = CASE WHEN c.is_forum != 0 THEN 1 ELSE 0 END
				) AS thread_init,
				COALESCE((
					SELECT MAX(h.upper_id)
					FROM history_holes h
					WHERE h.session_id = c.session_id
					  AND h.thread_id = CASE WHEN c.is_forum != 0 THEN 1 ELSE 0 END
					  AND h.upper_id < %d
				), 0) AS max_interior_upper,
				EXISTS(
					SELECT 1 FROM history_holes h
					WHERE h.session_id = c.session_id
					  AND h.thread_id = CASE WHEN c.is_forum != 0 THEN 1 ELSE 0 END
					  AND h.lower_id = 1 AND h.upper_id = %d
				) AS has_full_hole,
				COALESCE((
					SELECT m.timestamp_ms
					FROM messages m
					WHERE m.session_id = c.session_id
					  AND m.subsession_id = ''
					  AND m.visible = 1
					  AND m.is_deleted = 0
					  AND m.msg_id > COALESCE((
						SELECT MAX(h.upper_id)
						FROM history_holes h
						WHERE h.session_id = c.session_id
						  AND h.thread_id = CASE WHEN c.is_forum != 0 THEN 1 ELSE 0 END
						  AND h.upper_id < %d
					  ), 0)
					ORDER BY m.msg_id ASC
					LIMIT 1
				), 0) AS oldest_ts
			FROM conversations c
			WHERE c.session_id IN (%s)
		`, MaxHistoryMsgID, MaxHistoryMsgID, MaxHistoryMsgID, strings.Join(placeholders, ","))

		rows, err := s.r(ctx).QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				sid              string
				threadInit       int
				maxInteriorUpper int64
				hasFullHole      int
				oldestTS         int64
			)
			if scanErr := rows.Scan(&sid, &threadInit, &maxInteriorUpper, &hasFullHole, &oldestTS); scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			if isBot {
				out[sid] = HistorySummary{
					Exhausted:              true,
					OldestContinuousTimeMS: oldestTS,
				}
				continue
			}
			// User account: uninitialized thread implicitly has [1, MaxHistoryMsgID];
			// full hole [1, MaxHistoryMsgID] or any non-tail hole (upper_id < MaxHistoryMsgID) means not exhausted.
			if threadInit == 0 || hasFullHole != 0 {
				out[sid] = HistorySummary{
					Exhausted:              false,
					OldestContinuousTimeMS: 0,
				}
				continue
			}
			out[sid] = HistorySummary{
				Exhausted:              maxInteriorUpper == 0,
				OldestContinuousTimeMS: oldestTS,
			}
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return nil, rErr
		}
		if cErr := rows.Close(); cErr != nil {
			return nil, cErr
		}
	}
	return out, nil
}

// BatchTopicHistorySummary computes historyExhausted & oldestContinuousTimeMS for all topics
// of sessionID in a single SQL query (SPEC v3 §1.2.5 / M9 #3).
func (s *Store) BatchTopicHistorySummary(ctx context.Context, sessionID string, isBot bool) (map[string]HistorySummary, error) {
	out := make(map[string]HistorySummary)
	if sessionID == "" {
		return out, nil
	}
	query := fmt.Sprintf(`
		SELECT
			t.subsession_id,
			EXISTS(
				SELECT 1 FROM history_threads ht
				WHERE ht.session_id = t.session_id
				  AND ht.thread_id = CASE WHEN t.subsession_id = 'topic:1' OR t.anchor_msg_id <= 0 THEN 1 ELSE t.anchor_msg_id END
			) AS thread_init,
			COALESCE((
				SELECT MAX(h.upper_id)
				FROM history_holes h
				WHERE h.session_id = t.session_id
				  AND h.thread_id = CASE WHEN t.subsession_id = 'topic:1' OR t.anchor_msg_id <= 0 THEN 1 ELSE t.anchor_msg_id END
				  AND h.upper_id < %d
			), 0) AS max_interior_upper,
			EXISTS(
				SELECT 1 FROM history_holes h
				WHERE h.session_id = t.session_id
				  AND h.thread_id = CASE WHEN t.subsession_id = 'topic:1' OR t.anchor_msg_id <= 0 THEN 1 ELSE t.anchor_msg_id END
				  AND h.lower_id = 1 AND h.upper_id = %d
			) AS has_full_hole,
			COALESCE((
				SELECT m.timestamp_ms
				FROM messages m
				WHERE m.session_id = t.session_id
				  AND m.subsession_id = CASE WHEN t.subsession_id = 'topic:1' THEN '' ELSE t.subsession_id END
				  AND m.visible = 1
				  AND m.is_deleted = 0
				  AND m.msg_id > COALESCE((
					SELECT MAX(h.upper_id)
					FROM history_holes h
					WHERE h.session_id = t.session_id
					  AND h.thread_id = CASE WHEN t.subsession_id = 'topic:1' OR t.anchor_msg_id <= 0 THEN 1 ELSE t.anchor_msg_id END
					  AND h.upper_id < %d
				  ), 0)
				ORDER BY m.msg_id ASC
				LIMIT 1
			), 0) AS oldest_ts
		FROM topics t
		WHERE t.session_id = ?
	`, MaxHistoryMsgID, MaxHistoryMsgID, MaxHistoryMsgID)

	rows, err := s.r(ctx).QueryContext(ctx, query, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			subID            string
			threadInit       int
			maxInteriorUpper int64
			hasFullHole      int
			oldestTS         int64
		)
		if scanErr := rows.Scan(&subID, &threadInit, &maxInteriorUpper, &hasFullHole, &oldestTS); scanErr != nil {
			return nil, scanErr
		}
		if isBot {
			out[subID] = HistorySummary{
				Exhausted:              true,
				OldestContinuousTimeMS: oldestTS,
			}
			continue
		}
		if threadInit == 0 || hasFullHole != 0 {
			out[subID] = HistorySummary{
				Exhausted:              false,
				OldestContinuousTimeMS: 0,
			}
			continue
		}
		out[subID] = HistorySummary{
			Exhausted:              maxInteriorUpper == 0,
			OldestContinuousTimeMS: oldestTS,
		}
	}
	return out, rows.Err()
}
