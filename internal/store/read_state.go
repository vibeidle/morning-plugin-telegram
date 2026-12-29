package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ConversationReadResult reports the resulting conversation read_inbox state after an update.
type ConversationReadResult struct {
	Changed             bool
	ReadInboxMaxID      int64
	UnreadCount         int
	UnreadMentionsCount int
}

// TopicReadResult reports the resulting topic + parent conversation read_inbox state.
type TopicReadResult struct {
	Changed             bool
	TopicReadInboxMaxID int64
	TopicUnreadCount    int
	ConvReadInboxMaxID  int64
	ConvUnreadCount     int
}

// UpdateConversationLastMessage monotonically advances last_msg_id / last_msg_time_ms / last_msg_preview
// without touching any legacy coverage columns (SPEC v3 §1.1 / §1.2).
func (s *Store) UpdateConversationLastMessage(ctx context.Context, sessionID string, msgID, timestampMS int64, preview string) error {
	return s.UpdateConversationLastMessageTx(ctx, sessionID, msgID, timestampMS, preview)
}

// UpdateConversationLastMessageTx monotonically advances last_msg_* inside an active tx or standalone write.
func (s *Store) UpdateConversationLastMessageTx(ctx context.Context, sessionID string, msgID, timestampMS int64, preview string) error {
	if sessionID == "" || msgID <= 0 {
		return nil
	}
	now := time.Now().UnixMilli()
	_, err := s.w(ctx).ExecContext(ctx, `
		UPDATE conversations
		SET
			last_msg_id = CASE WHEN ? >= last_msg_id THEN ? ELSE last_msg_id END,
			last_msg_time_ms = CASE WHEN ? >= last_msg_id AND ? > 0 THEN ? ELSE last_msg_time_ms END,
			last_msg_preview = CASE WHEN ? >= last_msg_id AND ? != '' THEN ? ELSE last_msg_preview END,
			updated_at = ?
		WHERE session_id = ?
	`,
		msgID, msgID,
		msgID, timestampMS, timestampMS,
		msgID, preview, preview,
		now, sessionID,
	)
	return err
}

// SetConversationTopicsSyncedAt persists conversations.topics_synced_at (0 forces on-demand full topic sync, M7).
func (s *Store) SetConversationTopicsSyncedAt(ctx context.Context, sessionID string, tsMS int64) error {
	return s.SetConversationTopicsSyncedAtTx(ctx, sessionID, tsMS)
}

// SetConversationTopicsSyncedAtTx persists conversations.topics_synced_at inside an active tx or standalone write.
func (s *Store) SetConversationTopicsSyncedAtTx(ctx context.Context, sessionID string, tsMS int64) error {
	if sessionID == "" {
		return nil
	}
	_, err := s.w(ctx).ExecContext(ctx, `
		UPDATE conversations
		SET topics_synced_at = ?, updated_at = ?
		WHERE session_id = ?
	`, tsMS, time.Now().UnixMilli(), sessionID)
	return err
}

// ApplyAuthoritativeDialogRead atomically adopts server-authoritative read_inbox_max_id, unread_count,
// and unread_mentions_count when readInboxMaxID is >= existing read_inbox_max_id (SPEC v3 §1.3.3 / M5).
func (s *Store) ApplyAuthoritativeDialogRead(ctx context.Context, sessionID string, readInboxMaxID int64, unreadCount, unreadMentionsCount int) (ConversationReadResult, error) {
	if sessionID == "" {
		return ConversationReadResult{}, nil
	}
	if unreadCount < 0 {
		unreadCount = 0
	}
	if unreadMentionsCount < 0 {
		unreadMentionsCount = 0
	}
	var res ConversationReadResult
	err := s.WithTx(ctx, func(txCtx context.Context) error {
		prev, existed, gErr := s.GetConversation(txCtx, sessionID)
		if gErr != nil || !existed {
			return gErr
		}
		if readInboxMaxID < prev.ReadInboxMaxID {
			res = ConversationReadResult{
				Changed:             false,
				ReadInboxMaxID:      prev.ReadInboxMaxID,
				UnreadCount:         prev.UnreadCount,
				UnreadMentionsCount: prev.UnreadMentionsCount,
			}
			return nil
		}
		changed, sErr := s.SetDialogReadTx(txCtx, sessionID, readInboxMaxID, unreadCount, unreadMentionsCount)
		if sErr != nil {
			return sErr
		}
		res = ConversationReadResult{
			Changed:             changed,
			ReadInboxMaxID:      readInboxMaxID,
			UnreadCount:         unreadCount,
			UnreadMentionsCount: unreadMentionsCount,
		}
		return nil
	})
	return res, err
}

// AdvanceConversationReadInboxMaxID monotonically advances conversations.read_inbox_max_id
// without guessing or mutating unread_count (SPEC v3 §1.3.3 / M5).
func (s *Store) AdvanceConversationReadInboxMaxID(ctx context.Context, sessionID string, maxID int64) (bool, error) {
	return s.AdvanceConversationReadInboxMaxIDTx(ctx, sessionID, maxID)
}

// AdvanceConversationReadInboxMaxIDTx monotonically advances conversations.read_inbox_max_id inside a tx.
func (s *Store) AdvanceConversationReadInboxMaxIDTx(ctx context.Context, sessionID string, maxID int64) (bool, error) {
	if sessionID == "" || maxID <= 0 {
		return false, nil
	}
	res, err := s.w(ctx).ExecContext(ctx, `
		UPDATE conversations
		SET read_inbox_max_id = ?, updated_at = ?
		WHERE session_id = ? AND ? > read_inbox_max_id
	`, maxID, time.Now().UnixMilli(), sessionID, maxID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SetDialogReadTx sets authoritative read_inbox_max_id, unread_count, and unread_mentions_count inside a tx.
func (s *Store) SetDialogReadTx(txCtx context.Context, sessionID string, readInboxMaxID int64, unreadCount, unreadMentionsCount int) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	if unreadCount < 0 {
		unreadCount = 0
	}
	if unreadMentionsCount < 0 {
		unreadMentionsCount = 0
	}
	prev, existed, err := s.GetConversation(txCtx, sessionID)
	if err != nil || !existed {
		return false, err
	}
	nextRead := max(prev.ReadInboxMaxID, readInboxMaxID)
	changed := nextRead != prev.ReadInboxMaxID ||
		unreadCount != prev.UnreadCount ||
		unreadMentionsCount != prev.UnreadMentionsCount
	if !changed {
		return false, nil
	}
	_, err = s.w(txCtx).ExecContext(txCtx, `
		UPDATE conversations
		SET read_inbox_max_id = ?, unread_count = ?, unread_mentions_count = ?, updated_at = ?
		WHERE session_id = ?
	`, nextRead, unreadCount, unreadMentionsCount, time.Now().UnixMilli(), sessionID)
	return true, err
}

// SetDialogReadAndLastMsgTx atomically sets authoritative dialog read state and advances last_msg_* inside a tx.
func (s *Store) SetDialogReadAndLastMsgTx(
	txCtx context.Context,
	sessionID string,
	readInboxMaxID int64,
	unreadCount, unreadMentionsCount int,
	lastMsgID, lastMsgTimeMS int64,
	lastMsgPreview string,
) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	if unreadCount < 0 {
		unreadCount = 0
	}
	if unreadMentionsCount < 0 {
		unreadMentionsCount = 0
	}
	prev, existed, err := s.GetConversation(txCtx, sessionID)
	if err != nil || !existed {
		return false, err
	}
	nextRead := max(prev.ReadInboxMaxID, readInboxMaxID)
	nextLastID := max(prev.LastMsgID, lastMsgID)
	nextLastTime := prev.LastMsgTimeMS
	nextLastPreview := prev.LastMsgPreview
	if lastMsgID > prev.LastMsgID {
		if lastMsgTimeMS > 0 {
			nextLastTime = lastMsgTimeMS
		}
		if lastMsgPreview != "" {
			nextLastPreview = lastMsgPreview
		}
	} else if lastMsgID == prev.LastMsgID {
		if nextLastTime == 0 && lastMsgTimeMS > 0 {
			nextLastTime = lastMsgTimeMS
		}
		if nextLastPreview == "" && lastMsgPreview != "" {
			nextLastPreview = lastMsgPreview
		}
	}
	readChanged := nextRead != prev.ReadInboxMaxID ||
		unreadCount != prev.UnreadCount ||
		unreadMentionsCount != prev.UnreadMentionsCount
	if !readChanged && nextLastID == prev.LastMsgID && nextLastTime == prev.LastMsgTimeMS && nextLastPreview == prev.LastMsgPreview {
		return false, nil
	}
	_, err = s.w(txCtx).ExecContext(txCtx, `
		UPDATE conversations
		SET read_inbox_max_id = ?, unread_count = ?, unread_mentions_count = ?,
		    last_msg_id = ?, last_msg_time_ms = ?, last_msg_preview = ?, updated_at = ?
		WHERE session_id = ?
	`, nextRead, unreadCount, unreadMentionsCount, nextLastID, nextLastTime, nextLastPreview, time.Now().UnixMilli(), sessionID)
	return readChanged, err
}

// EnsureGeneralTopicRowTx ensures the internal "topic:1" row exists for a forum conversation
// WITHOUT running any sibling-topic unread arithmetic or COUNT(*) scans (SPEC v3 §0.1 / §1.3).
func (s *Store) EnsureGeneralTopicRowTx(txCtx context.Context, sessionID string) (TopicRecord, error) {
	if sessionID == "" {
		return TopicRecord{}, fmt.Errorf("store: empty session_id")
	}
	existing, ok, err := s.GetTopic(txCtx, sessionID, GeneralTopicSubsessionID)
	if err != nil || ok {
		return existing, err
	}
	now := time.Now().UnixMilli()
	rec := TopicRecord{
		SessionID:    sessionID,
		SubsessionID: GeneralTopicSubsessionID,
		AnchorMsgID:  1,
		Title:        "General",
		UpdatedAt:    now,
	}
	_, err = s.w(txCtx).ExecContext(txCtx, `
		INSERT OR IGNORE INTO topics (
			session_id, subsession_id, anchor_msg_id, title,
			icon_color, icon_emoji_id, closed, pinned, hidden,
			unread_count, read_inbox_max_id, reply_count,
			last_reply_msg_id, last_reply_time_ms, last_reply_preview,
			created_at_ms, updated_at
		) VALUES (?, ?, 1, 'General', 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, '', 0, ?)
	`, sessionID, GeneralTopicSubsessionID, now)
	if err != nil {
		return TopicRecord{}, err
	}
	stored, ok, err := s.GetTopic(txCtx, sessionID, GeneralTopicSubsessionID)
	if err != nil {
		return TopicRecord{}, err
	}
	if ok {
		return stored, nil
	}
	return rec, nil
}

// AdvanceTopicReadInboxMaxID monotonically advances topics.read_inbox_max_id without altering
// conversations.read_inbox_max_id or guessing unread counts (SPEC v3 §1.3.3).
func (s *Store) AdvanceTopicReadInboxMaxID(ctx context.Context, sessionID, internalSubID string, maxID int64) (bool, TopicRecord, error) {
	var (
		advanced bool
		topic    TopicRecord
	)
	err := s.WithTx(ctx, func(txCtx context.Context) error {
		var txErr error
		advanced, topic, txErr = s.AdvanceTopicReadInboxMaxIDTx(txCtx, sessionID, internalSubID, maxID)
		return txErr
	})
	return advanced, topic, err
}

// AdvanceTopicReadInboxMaxIDTx monotonically advances topics.read_inbox_max_id inside a tx.
func (s *Store) AdvanceTopicReadInboxMaxIDTx(txCtx context.Context, sessionID, internalSubID string, maxID int64) (bool, TopicRecord, error) {
	if sessionID == "" || internalSubID == "" || maxID <= 0 {
		return false, TopicRecord{}, nil
	}
	var (
		topic  TopicRecord
		exists bool
		err    error
	)
	if internalSubID == GeneralTopicSubsessionID {
		topic, err = s.EnsureGeneralTopicRowTx(txCtx, sessionID)
		if err != nil {
			return false, TopicRecord{}, err
		}
		exists = true
	} else {
		topic, exists, err = s.GetTopic(txCtx, sessionID, internalSubID)
		if err != nil || !exists {
			return false, TopicRecord{}, err
		}
	}
	if maxID <= topic.ReadInboxMaxID {
		return false, topic, nil
	}
	_, err = s.w(txCtx).ExecContext(txCtx, `
		UPDATE topics
		SET read_inbox_max_id = ?, updated_at = ?
		WHERE session_id = ? AND subsession_id = ?
	`, maxID, time.Now().UnixMilli(), sessionID, internalSubID)
	if err != nil {
		return false, TopicRecord{}, err
	}
	topic.ReadInboxMaxID = maxID
	return true, topic, nil
}

// SetTopicReadTx sets authoritative read_inbox_max_id and unread_count on a forum topic inside a tx.
func (s *Store) SetTopicReadTx(txCtx context.Context, sessionID, internalSubID string, readInboxMaxID int64, unreadCount int) (bool, error) {
	if sessionID == "" || internalSubID == "" {
		return false, nil
	}
	if unreadCount < 0 {
		unreadCount = 0
	}
	var (
		prev   TopicRecord
		exists bool
		err    error
	)
	if internalSubID == GeneralTopicSubsessionID {
		prev, err = s.EnsureGeneralTopicRowTx(txCtx, sessionID)
		if err != nil {
			return false, err
		}
		exists = true
	} else {
		prev, exists, err = s.GetTopic(txCtx, sessionID, internalSubID)
		if err != nil || !exists {
			return false, err
		}
	}
	nextRead := max(prev.ReadInboxMaxID, readInboxMaxID)
	changed := nextRead != prev.ReadInboxMaxID || unreadCount != prev.UnreadCount
	if !changed {
		return false, nil
	}
	_, err = s.w(txCtx).ExecContext(txCtx, `
		UPDATE topics
		SET read_inbox_max_id = ?, unread_count = ?, updated_at = ?
		WHERE session_id = ? AND subsession_id = ?
	`, nextRead, unreadCount, time.Now().UnixMilli(), sessionID, internalSubID)
	return true, err
}

// SetTopicReadAndLastReplyTx atomically sets authoritative topic read state and advances last_reply_* inside a tx.
func (s *Store) SetTopicReadAndLastReplyTx(
	txCtx context.Context,
	sessionID, internalSubID string,
	readInboxMaxID int64,
	unreadCount int,
	lastMsgID, lastTimeMS int64,
	lastPreview string,
) (bool, error) {
	if sessionID == "" || internalSubID == "" {
		return false, nil
	}
	if unreadCount < 0 {
		unreadCount = 0
	}
	var (
		prev   TopicRecord
		exists bool
		err    error
	)
	if internalSubID == GeneralTopicSubsessionID {
		prev, err = s.EnsureGeneralTopicRowTx(txCtx, sessionID)
		if err != nil {
			return false, err
		}
		exists = true
	} else {
		prev, exists, err = s.GetTopic(txCtx, sessionID, internalSubID)
		if err != nil || !exists {
			return false, err
		}
	}
	nextRead := max(prev.ReadInboxMaxID, readInboxMaxID)
	nextLastID := max(prev.LastReplyMsgID, lastMsgID)
	nextLastTime := prev.LastReplyTimeMS
	nextLastPreview := prev.LastReplyPreview
	if lastMsgID > prev.LastReplyMsgID {
		if lastTimeMS > 0 {
			nextLastTime = lastTimeMS
		}
		if lastPreview != "" {
			nextLastPreview = lastPreview
		}
	} else if lastMsgID == prev.LastReplyMsgID {
		if nextLastTime == 0 && lastTimeMS > 0 {
			nextLastTime = lastTimeMS
		}
		if nextLastPreview == "" && lastPreview != "" {
			nextLastPreview = lastPreview
		}
	}
	nextReplyCount := prev.ReplyCount
	if prev.AnchorMsgID > 0 && nextLastID > prev.AnchorMsgID && nextReplyCount < 1 {
		nextReplyCount = 1
	}
	if unreadCount > nextReplyCount {
		nextReplyCount = unreadCount
	}
	readChanged := nextRead != prev.ReadInboxMaxID || unreadCount != prev.UnreadCount
	if !readChanged && nextLastID == prev.LastReplyMsgID && nextLastTime == prev.LastReplyTimeMS &&
		nextLastPreview == prev.LastReplyPreview && nextReplyCount == prev.ReplyCount {
		return false, nil
	}
	_, err = s.w(txCtx).ExecContext(txCtx, `
		UPDATE topics
		SET read_inbox_max_id = ?, unread_count = ?, reply_count = ?,
		    last_reply_msg_id = ?, last_reply_time_ms = ?, last_reply_preview = ?, updated_at = ?
		WHERE session_id = ? AND subsession_id = ?
	`, nextRead, unreadCount, nextReplyCount, nextLastID, nextLastTime, nextLastPreview, time.Now().UnixMilli(), sessionID, internalSubID)
	return readChanged, err
}

// UpdateTopicLastReplyTx monotonically advances topics.last_reply_* inside a tx without mutating read state.
func (s *Store) UpdateTopicLastReplyTx(txCtx context.Context, sessionID, internalSubID string, lastMsgID, lastTimeMS int64, lastPreview string) error {
	if sessionID == "" || internalSubID == "" || lastMsgID <= 0 {
		return nil
	}
	_, err := s.w(txCtx).ExecContext(txCtx, `
		UPDATE topics
		SET
			last_reply_msg_id = CASE WHEN ? >= last_reply_msg_id THEN ? ELSE last_reply_msg_id END,
			last_reply_time_ms = CASE WHEN ? >= last_reply_msg_id AND ? > 0 THEN ? ELSE last_reply_time_ms END,
			last_reply_preview = CASE WHEN ? >= last_reply_msg_id AND ? != '' THEN ? ELSE last_reply_preview END,
			updated_at = ?
		WHERE session_id = ? AND subsession_id = ?
	`,
		lastMsgID, lastMsgID,
		lastMsgID, lastTimeMS, lastTimeMS,
		lastMsgID, lastPreview, lastPreview,
		time.Now().UnixMilli(), sessionID, internalSubID,
	)
	return err
}

// IncrementTopicActivityTx incrementally updates a forum topic's reply_count, unread_count, and
// last_reply_* on a live message without running COUNT(*) full scans (SPEC v3 §1.3.3 / N6 / NB #7).
func (s *Store) IncrementTopicActivityTx(
	txCtx context.Context,
	sessionID, internalSubID string,
	anchorMsgID, msgID, tsMS int64,
	preview string,
	incReply, incUnread bool,
) (TopicRecord, error) {
	if sessionID == "" || internalSubID == "" {
		return TopicRecord{}, nil
	}
	var (
		topic  TopicRecord
		exists bool
		err    error
	)
	if internalSubID == GeneralTopicSubsessionID {
		topic, err = s.EnsureGeneralTopicRowTx(txCtx, sessionID)
		if err != nil {
			return TopicRecord{}, err
		}
		exists = true
	} else {
		topic, exists, err = s.GetTopic(txCtx, sessionID, internalSubID)
		if err != nil {
			return TopicRecord{}, err
		}
	}
	now := time.Now().UnixMilli()
	if !exists {
		title := internalSubID
		if internalSubID == GeneralTopicSubsessionID {
			title = "General"
			anchorMsgID = 1
		}
		topic = TopicRecord{
			SessionID:    sessionID,
			SubsessionID: internalSubID,
			AnchorMsgID:  anchorMsgID,
			Title:        title,
			CreatedAtMS:  tsMS,
			UpdatedAt:    now,
		}
		if incReply && msgID != anchorMsgID {
			topic.ReplyCount = 1
			topic.LocalReplyCount = 1
		}
		if incUnread && msgID != anchorMsgID {
			topic.UnreadCount = 1
		}
		if msgID > 0 && msgID != anchorMsgID {
			topic.LastReplyMsgID = msgID
			topic.LastReplyTimeMS = tsMS
			topic.LastReplyPreview = preview
			if topic.ReplyCount < 1 {
				topic.ReplyCount = 1
			}
		}
		if err := s.UpsertTopic(txCtx, topic); err != nil {
			return TopicRecord{}, err
		}
		return topic, nil
	}

	if incReply && msgID != topic.AnchorMsgID {
		topic.LocalReplyCount++
		topic.ReplyCount = max(topic.ReplyCount+1, topic.LocalReplyCount)
	}
	if incUnread && msgID != topic.AnchorMsgID {
		topic.UnreadCount++
	}
	if msgID > topic.LastReplyMsgID && msgID != topic.AnchorMsgID {
		topic.LastReplyMsgID = msgID
		if tsMS > 0 {
			topic.LastReplyTimeMS = tsMS
		}
		if preview != "" {
			topic.LastReplyPreview = preview
		}
	} else if msgID == topic.LastReplyMsgID && msgID > 0 && preview != "" {
		topic.LastReplyPreview = preview
	}
	if topic.AnchorMsgID > 0 && topic.LastReplyMsgID > topic.AnchorMsgID && topic.ReplyCount < 1 {
		topic.ReplyCount = 1
	}
	if topic.UnreadCount > topic.ReplyCount {
		topic.ReplyCount = topic.UnreadCount
	}
	if topic.LocalReplyCount > topic.ReplyCount {
		topic.ReplyCount = topic.LocalReplyCount
	}
	topic.UpdatedAt = now
	_, err = s.w(txCtx).ExecContext(txCtx, `
		UPDATE topics
		SET unread_count = ?, reply_count = ?, local_reply_count = ?,
		    last_reply_msg_id = ?, last_reply_time_ms = ?, last_reply_preview = ?, updated_at = ?
		WHERE session_id = ? AND subsession_id = ?
	`, topic.UnreadCount, topic.ReplyCount, topic.LocalReplyCount, topic.LastReplyMsgID, topic.LastReplyTimeMS, topic.LastReplyPreview, topic.UpdatedAt, sessionID, internalSubID)
	return topic, err
}

// IncrementTopicLocalReplyCountTx increments topics.local_reply_count (and raises reply_count if needed)
// inside an active tx when a non-anchor visible reply is newly inserted outside CommitHoleFill (M11).
func (s *Store) IncrementTopicLocalReplyCountTx(txCtx context.Context, sessionID, internalSubID string, delta int) error {
	if sessionID == "" || internalSubID == "" || delta <= 0 {
		return nil
	}
	_, err := s.w(txCtx).ExecContext(txCtx, `
		UPDATE topics
		SET local_reply_count = local_reply_count + ?,
		    reply_count = MAX(reply_count, local_reply_count + ?),
		    updated_at = ?
		WHERE session_id = ? AND subsession_id = ?
	`, delta, delta, time.Now().UnixMilli(), sessionID, internalSubID)
	return err
}

// CountUnreadAfter counts visible, non-deleted, non-self messages strictly after readInboxMaxID
// (excluding excludeAnchorID when > 0). Used ONLY when history_holes proves zero holes exist in
// the unread window (SPEC v3 §1.3.3).
func (s *Store) CountUnreadAfter(ctx context.Context, sessionID, subsessionID string, readInboxMaxID, excludeAnchorID int64) (unread int, mentions int, err error) {
	if sessionID == "" {
		return 0, 0, nil
	}
	if excludeAnchorID > 0 {
		err = s.r(ctx).QueryRowContext(ctx, `
			SELECT
				COUNT(*),
				COALESCE(SUM(CASE WHEN is_mention_self != 0 THEN 1 ELSE 0 END), 0)
			FROM messages
			WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0
			  AND is_self = 0 AND msg_id > ? AND msg_id != ?
		`, sessionID, subsessionID, readInboxMaxID, excludeAnchorID).Scan(&unread, &mentions)
		return unread, mentions, err
	}
	err = s.r(ctx).QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN is_mention_self != 0 THEN 1 ELSE 0 END), 0)
		FROM messages
		WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0
		  AND is_self = 0 AND msg_id > ?
	`, sessionID, subsessionID, readInboxMaxID).Scan(&unread, &mentions)
	return unread, mentions, err
}

// GetCommonPts returns the persisted common-box pts from sync_state (SPEC v3 §1.3.3 / M5).
func (s *Store) GetCommonPts(ctx context.Context) (int, bool, error) {
	var pts, init int
	err := s.r(ctx).QueryRowContext(ctx, `SELECT pts, mtproto_initialized FROM sync_state WHERE id = 1`).Scan(&pts, &init)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if init == 0 {
		return 0, false, nil
	}
	return pts, true, nil
}

// GetChannelPts returns the persisted per-channel pts from channel_sync_state (SPEC v3 §1.3.3 / M5).
func (s *Store) GetChannelPts(ctx context.Context, channelID int64) (int, bool, error) {
	var pts int
	err := s.r(ctx).QueryRowContext(ctx, `SELECT pts FROM channel_sync_state WHERE channel_id = ?`, channelID).Scan(&pts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return pts, true, nil
}

// RollbackChannelPts restores channel_sync_state.pts to localPts when OnChannelGap fails
// persistently after retries (SPEC v3 §1.2.3 / NB #3).
func (s *Store) RollbackChannelPts(ctx context.Context, channelID int64, localPts int) error {
	if channelID <= 0 || localPts <= 0 {
		return nil
	}
	_, err := s.w(ctx).ExecContext(ctx, `
		UPDATE channel_sync_state
		SET pts = ?, updated_at = ?
		WHERE channel_id = ?
	`, localPts, time.Now().UnixMilli(), channelID)
	return err
}

// ListNonChannelJoinedSessionIDs returns all joined non-channel conversations
// (chat_type IN ('private', 'bot', 'group')) for synchronous OnTooLong hole insertion (SPEC v3 §1.2.3 / M4).
func (s *Store) ListNonChannelJoinedSessionIDs(ctx context.Context) ([]string, error) {
	rows, err := s.r(ctx).QueryContext(ctx, `
		SELECT session_id
		FROM conversations
		WHERE membership = 'joined' AND chat_type IN ('private', 'bot', 'group')
		ORDER BY session_id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		out = append(out, sid)
	}
	return out, rows.Err()
}

// ListTopicThreadIDs returns all known forum thread_ids for sessionID (always including General = 1).
func (s *Store) ListTopicThreadIDs(ctx context.Context, sessionID string) ([]int64, error) {
	rows, err := s.r(ctx).QueryContext(ctx, `
		SELECT subsession_id, anchor_msg_id
		FROM topics
		WHERE session_id = ?
		ORDER BY anchor_msg_id ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	seen := map[int64]bool{1: true}
	out := []int64{1}
	for rows.Next() {
		var subID string
		var anchorID int64
		if err := rows.Scan(&subID, &anchorID); err != nil {
			return nil, err
		}
		tid := anchorID
		if subID == GeneralTopicSubsessionID || tid <= 0 {
			tid = 1
		}
		if !seen[tid] {
			seen[tid] = true
			out = append(out, tid)
		}
	}
	return out, rows.Err()
}
