package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

const messageSelectCols = `id, session_id, msg_id, is_channel_box, subsession_id, grouped_id,
		       sender_id, sender_name, is_self, is_mention_self,
		       timestamp_ms, edit_date_ms, msg_type, visible, is_deleted,
		       content, text_bytes, reply_to_msg_id, reply_to_peer_id, quote_text,
		       reply_to_is_quote, reply_to_quote_offset, reply_to_quote_entities_json, reply_to_snapshot_json,
		       media_json, mentions_json, payload_json`

const messageSelectColsAliased = `m.id, m.session_id, m.msg_id, m.is_channel_box, m.subsession_id, m.grouped_id,
			       m.sender_id, m.sender_name, m.is_self, m.is_mention_self,
			       m.timestamp_ms, m.edit_date_ms, m.msg_type, m.visible, m.is_deleted,
			       m.content, m.text_bytes, m.reply_to_msg_id, m.reply_to_peer_id, m.quote_text,
			       m.reply_to_is_quote, m.reply_to_quote_offset, m.reply_to_quote_entities_json, m.reply_to_snapshot_json,
			       m.media_json, m.mentions_json, m.payload_json`

// MessageRecord mirrors a row in the messages table.
type MessageRecord struct {
	ID                       int64
	SessionID                string
	MsgID                    int64
	IsChannelBox             bool
	SubsessionID             string
	GroupedID                string
	SenderID                 string
	SenderName               string
	IsSelf                   bool
	IsMentionSelf            bool
	TimestampMS              int64
	EditDateMS               int64
	MsgType                  string
	Visible                  bool
	IsDeleted                bool
	Content                  string
	TextBytes                int
	ReplyToMsgID             int64
	ReplyToPeerID            string
	QuoteText                string
	ReplyToIsQuote           bool
	ReplyToQuoteOffset       int
	ReplyToQuoteEntitiesJSON string
	ReplyToSnapshotJSON      string
	MediaJSON                string
	MentionsJSON             string
	PayloadJSON              string
}

// DeletedMessageRef identifies a message hidden by a delete operation.
type DeletedMessageRef struct {
	ID        int64
	SessionID string
	MsgID     int64
}

// SearchOptions filters SearchMessages queries.
type SearchOptions struct {
	Query        string
	SessionID    string
	SubsessionID string
	Limit        int
	Offset       int
}

// UpsertMessage inserts or updates a message strictly using ON CONFLICT(session_id, msg_id) DO UPDATE (C5).
// It never uses INSERT OR REPLACE so messages.id remains stable and messages_fts never leaks orphan rowids.
// Preserves non-empty reply_to_snapshot_json (and deleted:true per Opus R3 #5) and existing payload.transcript (§2.4).
// Returns the stable messages.id and whether the row was freshly inserted.
func (s *Store) UpsertMessage(ctx context.Context, msg MessageRecord) (id int64, inserted bool, err error) {
	if msg.SessionID == "" || msg.MsgID <= 0 {
		return 0, false, fmt.Errorf("store: invalid message key (%q, %d)", msg.SessionID, msg.MsgID)
	}
	if msg.MsgType == "" {
		msg.MsgType = "other"
	}
	if msg.MediaJSON == "" {
		msg.MediaJSON = "[]"
	}
	if msg.MentionsJSON == "" {
		msg.MentionsJSON = "[]"
	}
	if msg.ReplyToQuoteEntitiesJSON == "" {
		msg.ReplyToQuoteEntitiesJSON = "[]"
	}
	if msg.TextBytes == 0 && msg.Content != "" {
		msg.TextBytes = len(msg.Content)
	}

	err = s.WithTx(ctx, func(txCtx context.Context) error {
		tx := txFromContext(txCtx)
		var existingID int64
		var existingSnapshot, existingPayload string
		scanErr := tx.QueryRowContext(txCtx, `
			SELECT id, reply_to_snapshot_json, payload_json
			FROM messages
			WHERE session_id = ? AND msg_id = ?
		`, msg.SessionID, msg.MsgID).Scan(&existingID, &existingSnapshot, &existingPayload)
		switch {
		case errors.Is(scanErr, sql.ErrNoRows):
			inserted = true
		case scanErr != nil:
			return scanErr
		default:
			inserted = false
			msg.ReplyToSnapshotJSON = mergeReplySnapshotOnConflict(existingSnapshot, msg.ReplyToSnapshotJSON)
			msg.PayloadJSON = mergePayloadTranscriptOnConflict(existingPayload, msg.PayloadJSON)
		}

		pollID := extractPollIDFromPayloadJSON(msg.PayloadJSON)
		if scanErr = tx.QueryRowContext(txCtx, `
		INSERT INTO messages (
			session_id, msg_id, is_channel_box, subsession_id, grouped_id,
			sender_id, sender_name, is_self, is_mention_self,
			timestamp_ms, edit_date_ms, msg_type, visible, is_deleted,
			content, text_bytes, reply_to_msg_id, reply_to_peer_id, quote_text,
			reply_to_is_quote, reply_to_quote_offset, reply_to_quote_entities_json, reply_to_snapshot_json,
			media_json, mentions_json, payload_json, poll_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, msg_id) DO UPDATE SET
			is_channel_box = excluded.is_channel_box,
			subsession_id = excluded.subsession_id,
			grouped_id = excluded.grouped_id,
			sender_id = excluded.sender_id,
			sender_name = excluded.sender_name,
			is_self = excluded.is_self,
			is_mention_self = excluded.is_mention_self,
			timestamp_ms = excluded.timestamp_ms,
			edit_date_ms = excluded.edit_date_ms,
			msg_type = excluded.msg_type,
			visible = excluded.visible,
			is_deleted = excluded.is_deleted,
			content = excluded.content,
			text_bytes = excluded.text_bytes,
			reply_to_msg_id = excluded.reply_to_msg_id,
			reply_to_peer_id = excluded.reply_to_peer_id,
			quote_text = excluded.quote_text,
			reply_to_is_quote = excluded.reply_to_is_quote,
			reply_to_quote_offset = excluded.reply_to_quote_offset,
			reply_to_quote_entities_json = excluded.reply_to_quote_entities_json,
			reply_to_snapshot_json = CASE WHEN excluded.reply_to_snapshot_json != '' THEN excluded.reply_to_snapshot_json ELSE messages.reply_to_snapshot_json END,
			media_json = excluded.media_json,
			mentions_json = excluded.mentions_json,
			payload_json = excluded.payload_json,
			poll_id = excluded.poll_id
		RETURNING id
	`,
			msg.SessionID,
			msg.MsgID,
			boolToInt(msg.IsChannelBox),
			msg.SubsessionID,
			msg.GroupedID,
			msg.SenderID,
			msg.SenderName,
			boolToInt(msg.IsSelf),
			boolToInt(msg.IsMentionSelf),
			msg.TimestampMS,
			msg.EditDateMS,
			msg.MsgType,
			boolToInt(msg.Visible),
			boolToInt(msg.IsDeleted),
			msg.Content,
			msg.TextBytes,
			msg.ReplyToMsgID,
			msg.ReplyToPeerID,
			msg.QuoteText,
			boolToInt(msg.ReplyToIsQuote),
			msg.ReplyToQuoteOffset,
			msg.ReplyToQuoteEntitiesJSON,
			msg.ReplyToSnapshotJSON,
			msg.MediaJSON,
			msg.MentionsJSON,
			msg.PayloadJSON,
			pollID,
		).Scan(&id); scanErr != nil {
			return scanErr
		}

		if !inserted {
			if _, execErr := tx.ExecContext(txCtx, `DELETE FROM messages_fts WHERE rowid = ?`, id); execErr != nil {
				return execErr
			}
		}
		if msg.Visible && !msg.IsDeleted && msg.Content != "" {
			if _, execErr := tx.ExecContext(txCtx, `INSERT INTO messages_fts (rowid, content) VALUES (?, ?)`, id, msg.Content); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return id, inserted, nil
}

type storedReplySnapshot struct {
	Version int `json:"_v,omitempty"`
	contract.ReplyRef
}

// mergeReplySnapshotOnConflict retains non-empty existing snapshots when incoming is empty,
// and preserves Deleted=true (and internal _v version) from existing snapshot even when incoming supplies a non-empty snapshot (Opus R3 #5).
func mergeReplySnapshotOnConflict(existing, incoming string) string {
	if incoming == "" {
		return existing
	}
	if existing == "" {
		return incoming
	}
	var prevSnap storedReplySnapshot
	if err := json.Unmarshal([]byte(existing), &prevSnap); err != nil || !prevSnap.Deleted {
		return incoming
	}
	var nextSnap storedReplySnapshot
	if err := json.Unmarshal([]byte(incoming), &nextSnap); err != nil {
		return existing
	}
	if !nextSnap.Deleted {
		nextSnap.Deleted = true
		if prevSnap.Version > nextSnap.Version {
			nextSnap.Version = prevSnap.Version
		}
		if raw, err := json.Marshal(nextSnap); err == nil {
			return string(raw)
		}
	}
	return incoming
}

// mergePayloadTranscriptOnConflict preserves an existing non-empty payload.transcript
// if the incoming payload_json has no transcript (SPEC v2 §2.4).
func mergePayloadTranscriptOnConflict(existing, incoming string) string {
	if existing == "" {
		return incoming
	}
	var prevEnv contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(existing), &prevEnv); err != nil || prevEnv.Transcript == "" {
		return incoming
	}
	var nextEnv contract.MessagePayloadEnvelope
	if incoming != "" {
		if err := json.Unmarshal([]byte(incoming), &nextEnv); err != nil {
			return incoming
		}
	}
	if nextEnv.Transcript != "" {
		return incoming
	}
	nextEnv.Transcript = prevEnv.Transcript
	if raw, err := json.Marshal(nextEnv); err == nil {
		return string(raw)
	}
	return incoming
}

// extractPollIDFromPayloadJSON extracts payload.telegram.poll.pollId for the denormalized messages.poll_id column.
func extractPollIDFromPayloadJSON(payloadJSON string) string {
	if !strings.Contains(payloadJSON, "pollId") {
		return ""
	}
	var env struct {
		Telegram *struct {
			Poll *struct {
				PollID string `json:"pollId"`
			} `json:"poll"`
		} `json:"telegram"`
	}
	if err := json.Unmarshal([]byte(payloadJSON), &env); err != nil || env.Telegram == nil || env.Telegram.Poll == nil {
		return ""
	}
	return strings.TrimSpace(env.Telegram.Poll.PollID)
}

// InsertMessageIgnore inserts an out-of-coverage scattered anchor message with visible = 0 using
// INSERT OR IGNORE so an existing visible = 1 row is NEVER overwritten and coverage is never mutated (SPEC v2 §4.4).
func (s *Store) InsertMessageIgnore(ctx context.Context, msg MessageRecord) (bool, error) {
	if msg.SessionID == "" || msg.MsgID <= 0 {
		return false, fmt.Errorf("store: invalid message key (%q, %d)", msg.SessionID, msg.MsgID)
	}
	if msg.MsgType == "" {
		msg.MsgType = "other"
	}
	if msg.MediaJSON == "" {
		msg.MediaJSON = "[]"
	}
	if msg.MentionsJSON == "" {
		msg.MentionsJSON = "[]"
	}
	if msg.ReplyToQuoteEntitiesJSON == "" {
		msg.ReplyToQuoteEntitiesJSON = "[]"
	}
	if msg.TextBytes == 0 && msg.Content != "" {
		msg.TextBytes = len(msg.Content)
	}
	pollID := extractPollIDFromPayloadJSON(msg.PayloadJSON)
	res, err := s.w(ctx).ExecContext(ctx, `
		INSERT OR IGNORE INTO messages (
			session_id, msg_id, is_channel_box, subsession_id, grouped_id,
			sender_id, sender_name, is_self, is_mention_self,
			timestamp_ms, edit_date_ms, msg_type, visible, is_deleted,
			content, text_bytes, reply_to_msg_id, reply_to_peer_id, quote_text,
			reply_to_is_quote, reply_to_quote_offset, reply_to_quote_entities_json, reply_to_snapshot_json,
			media_json, mentions_json, payload_json, poll_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		msg.SessionID,
		msg.MsgID,
		boolToInt(msg.IsChannelBox),
		msg.SubsessionID,
		msg.GroupedID,
		msg.SenderID,
		msg.SenderName,
		boolToInt(msg.IsSelf),
		boolToInt(msg.IsMentionSelf),
		msg.TimestampMS,
		msg.EditDateMS,
		msg.MsgType,
		boolToInt(msg.IsDeleted),
		msg.Content,
		msg.TextBytes,
		msg.ReplyToMsgID,
		msg.ReplyToPeerID,
		msg.QuoteText,
		boolToInt(msg.ReplyToIsQuote),
		msg.ReplyToQuoteOffset,
		msg.ReplyToQuoteEntitiesJSON,
		msg.ReplyToSnapshotJSON,
		msg.MediaJSON,
		msg.MentionsJSON,
		msg.PayloadJSON,
		pollID,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// GetMessagesByIDs batch-fetches messages by (session_id, msg_id) including deleted rows (for Step B/E hydration).
func (s *Store) GetMessagesByIDs(ctx context.Context, sessionID string, msgIDs []int64) (map[int64]MessageRecord, error) {
	if sessionID == "" || len(msgIDs) == 0 {
		return map[int64]MessageRecord{}, nil
	}
	seen := make(map[int64]struct{}, len(msgIDs))
	unique := make([]int64, 0, len(msgIDs))
	for _, id := range msgIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return map[int64]MessageRecord{}, nil
	}
	out := make(map[int64]MessageRecord, len(unique))
	const chunkSize = 400
	for start := 0; start < len(unique); start += chunkSize {
		end := min(start+chunkSize, len(unique))
		chunk := unique[start:end]
		var sb strings.Builder
		sb.WriteString(`SELECT ` + messageSelectCols + ` FROM messages WHERE session_id = ? AND msg_id IN (`)
		args := make([]any, 0, len(chunk)+1)
		args = append(args, sessionID)
		for i, id := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteByte('?')
			args = append(args, id)
		}
		sb.WriteByte(')')
		rows, err := s.r(ctx).QueryContext(ctx, sb.String(), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			rec, scanErr := scanMessageRow(rows)
			if scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			out[rec.MsgID] = rec
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return nil, rErr
		}
		_ = rows.Close()
	}
	return out, nil
}

// LookupNonChannelMessageSession returns the owning session_id if msgID exists anywhere in the local
// non-channel inbox (including hidden visible=0 scattered anchors, M1 / §4.4).
func (s *Store) LookupNonChannelMessageSession(ctx context.Context, msgID int64) (string, bool, error) {
	if msgID <= 0 {
		return "", false, nil
	}
	var sessionID string
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT session_id FROM messages
		WHERE is_channel_box = 0 AND msg_id = ?
		LIMIT 1
	`, msgID).Scan(&sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return sessionID, true, nil
}

// UpdateMessageMediaThumbIfUnchanged conditionally updates media_json for a legacy non-deleted
// video message ONLY when is_deleted = 0, edit_date_ms still matches expectedEditDateMS, and the
// existing media_json contains a video item with URL == expectedMediaURL and an empty thumbnail
// (SPEC v2.1 §3.2 / MF-13). Never resurrects deleted messages or overwrites newer edits.
func (s *Store) UpdateMessageMediaThumbIfUnchanged(
	ctx context.Context,
	sessionID string,
	msgID int64,
	expectedEditDateMS int64,
	expectedMediaURL string,
	newMediaJSON string,
) (bool, error) {
	if sessionID == "" || msgID <= 0 || expectedMediaURL == "" || newMediaJSON == "" {
		return false, nil
	}
	type mediaThumbCheckItem struct {
		Type      string `json:"type"`
		URL       string `json:"url"`
		Thumbnail string `json:"thumbnail"`
	}
	var updated bool
	err := s.WithTx(ctx, func(txCtx context.Context) error {
		q := s.w(txCtx)
		var (
			existingMediaJSON string
			editDateMS        int64
			isDeleted         int
		)
		scanErr := q.QueryRowContext(txCtx, `
			SELECT media_json, edit_date_ms, is_deleted
			FROM messages
			WHERE session_id = ? AND msg_id = ?
		`, sessionID, msgID).Scan(&existingMediaJSON, &editDateMS, &isDeleted)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil
		}
		if scanErr != nil {
			return scanErr
		}
		if isDeleted != 0 || editDateMS != expectedEditDateMS {
			return nil
		}
		var existingItems []mediaThumbCheckItem
		if uErr := json.Unmarshal([]byte(existingMediaJSON), &existingItems); uErr != nil {
			return nil
		}
		eligible := false
		for _, item := range existingItems {
			if item.Type == "video" && item.URL == expectedMediaURL && item.Thumbnail == "" {
				eligible = true
				break
			}
		}
		if !eligible {
			return nil
		}
		res, execErr := q.ExecContext(txCtx, `
			UPDATE messages
			SET media_json = ?
			WHERE session_id = ? AND msg_id = ? AND is_deleted = 0 AND edit_date_ms = ?
		`, newMediaJSON, sessionID, msgID, expectedEditDateMS)
		if execErr != nil {
			return execErr
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated = true
		}
		return nil
	})
	return updated, err
}

// UpdateMessageReplySnapshotIfPending conditionally writes reply_to_snapshot_json ONLY when the
// referencing row still points to expectedReplyToMsgID (same-session) AND has an empty snapshot (M4).
// If the conditional update loses a race (e.g. concurrent deletion already wrote deleted:true),
// updated is false and currentSnapshot contains the authoritative snapshot currently in SQLite.
func (s *Store) UpdateMessageReplySnapshotIfPending(ctx context.Context, sessionID string, msgID, expectedReplyToMsgID int64, snapshotJSON string) (updated bool, currentSnapshot string, err error) {
	err = s.WithTx(ctx, func(txCtx context.Context) error {
		q := s.w(txCtx)
		res, execErr := q.ExecContext(txCtx, `
			UPDATE messages
			SET reply_to_snapshot_json = ?
			WHERE session_id = ?
			  AND msg_id = ?
			  AND reply_to_msg_id = ?
			  AND reply_to_peer_id = ''
			  AND reply_to_snapshot_json = ''
		`, snapshotJSON, sessionID, msgID, expectedReplyToMsgID)
		if execErr != nil {
			return execErr
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated = true
			currentSnapshot = snapshotJSON
			return nil
		}
		scanErr := q.QueryRowContext(txCtx, `
			SELECT reply_to_snapshot_json
			FROM messages
			WHERE session_id = ? AND msg_id = ?
		`, sessionID, msgID).Scan(&currentSnapshot)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil
		}
		return scanErr
	})
	return updated, currentSnapshot, err
}

func replyTargetQuerySQL(isChannelBox bool, count int) string {
	placeholders := make([]string, count)
	for i := range placeholders {
		placeholders[i] = "?"
	}
	inClause := strings.Join(placeholders, ",")
	if !isChannelBox {
		return fmt.Sprintf(`
			SELECT `+messageSelectCols+`
			FROM messages
			WHERE reply_to_msg_id > 0
			  AND reply_to_msg_id IN (%s)
			  AND is_channel_box = 0
			  AND reply_to_peer_id = ''
		`, inClause)
	}
	return fmt.Sprintf(`
		SELECT `+messageSelectCols+`
		FROM messages
		WHERE reply_to_msg_id > 0
		  AND reply_to_msg_id IN (%s)
		  AND ((session_id = ? AND reply_to_peer_id = '') OR reply_to_peer_id = ?)
	`, inClause)
}

// MarkReplyTargetsDeleted marks reply_to_snapshot_json as deleted:true on all messages referencing
// deletedMsgIDs, strictly isolating non-channel vs channel/supergroup sessions using idx_messages_reply_target (SPEC v2 §3.2 Step D).
// Returns every modified referencing message that has visible = 1 and is_deleted = 0 so callers can emit message.updated.
func (s *Store) MarkReplyTargetsDeleted(ctx context.Context, isChannelBox bool, deletedSessionID string, deletedMsgIDs []int64) ([]MessageRecord, error) {
	if len(deletedMsgIDs) == 0 {
		return nil, nil
	}
	if isChannelBox && deletedSessionID == "" {
		return nil, nil
	}

	var updatedVisible []MessageRecord
	err := s.WithTx(ctx, func(txCtx context.Context) error {
		q := s.w(txCtx)
		args := make([]any, 0, len(deletedMsgIDs)+2)
		for _, id := range deletedMsgIDs {
			args = append(args, id)
		}
		if isChannelBox {
			args = append(args, deletedSessionID, deletedSessionID)
		}
		rows, qErr := q.QueryContext(txCtx, replyTargetQuerySQL(isChannelBox, len(deletedMsgIDs)), args...)
		if qErr != nil {
			return qErr
		}
		var refs []MessageRecord
		for rows.Next() {
			rec, scanErr := scanMessageRow(rows)
			if scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			refs = append(refs, rec)
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		if cErr := rows.Close(); cErr != nil {
			return cErr
		}

		for _, rec := range refs {
			var snap storedReplySnapshot
			if rec.ReplyToSnapshotJSON != "" {
				_ = json.Unmarshal([]byte(rec.ReplyToSnapshotJSON), &snap)
			} else {
				snap.Version = 2
			}
			if snap.Deleted {
				continue
			}
			snap.Deleted = true
			if snap.MessageID == "" && rec.ReplyToMsgID > 0 {
				snap.MessageID = strconv.FormatInt(rec.ReplyToMsgID, 10)
			}
			if snap.SessionID == "" && rec.ReplyToPeerID != "" {
				snap.SessionID = rec.ReplyToPeerID
			}
			if rec.ReplyToIsQuote {
				snap.IsQuote = true
				if snap.Snippet == "" {
					snap.Snippet = rec.QuoteText
				}
				if snap.QuoteOffset == 0 {
					snap.QuoteOffset = rec.ReplyToQuoteOffset
				}
			}
			raw, mErr := json.Marshal(snap)
			if mErr != nil {
				return mErr
			}
			if _, execErr := q.ExecContext(txCtx, `UPDATE messages SET reply_to_snapshot_json = ? WHERE id = ?`, string(raw), rec.ID); execErr != nil {
				return execErr
			}
			rec.ReplyToSnapshotJSON = string(raw)
			if rec.Visible && !rec.IsDeleted {
				updatedVisible = append(updatedVisible, rec)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updatedVisible, nil
}

// GetMessage retrieves one message by (session_id, msg_id).
func (s *Store) GetMessage(ctx context.Context, sessionID string, msgID int64) (MessageRecord, bool, error) {
	row := s.r(ctx).QueryRowContext(ctx, `
		SELECT `+messageSelectCols+`
		FROM messages
		WHERE session_id = ? AND msg_id = ?
	`, sessionID, msgID)
	rec, err := scanMessageRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return MessageRecord{}, false, nil
	}
	if err != nil {
		return MessageRecord{}, false, err
	}
	return rec, true, nil
}

// FindMessagesByPollID locates all visible, non-deleted messages carrying
// payload.telegram.poll.pollId == pollID using partial index idx_messages_poll_id (SPEC v3 §1.1.1 / M8).
func (s *Store) FindMessagesByPollID(ctx context.Context, pollID string) ([]MessageRecord, error) {
	pollID = strings.TrimSpace(pollID)
	if pollID == "" {
		return nil, nil
	}
	rows, err := s.r(ctx).QueryContext(ctx, `
		SELECT `+messageSelectCols+`
		FROM messages
		WHERE poll_id = ? AND poll_id != '' AND visible = 1 AND is_deleted = 0
		ORDER BY id ASC
	`, pollID)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// FindMessageByPollID locates the first visible message carrying payload.telegram.poll.pollId == pollID.
func (s *Store) FindMessageByPollID(ctx context.Context, pollID string) (MessageRecord, bool, error) {
	recs, err := s.FindMessagesByPollID(ctx, pollID)
	if err != nil || len(recs) == 0 {
		return MessageRecord{}, false, err
	}
	return recs[0], true, nil
}

func deleteNonChannelSelectSQL(count int) string {
	placeholders := make([]string, count)
	for i := range placeholders {
		placeholders[i] = "?"
	}
	return fmt.Sprintf(
		`SELECT id, session_id, msg_id, visible, is_deleted FROM messages WHERE is_channel_box = 0 AND msg_id IN (%s)`,
		strings.Join(placeholders, ","),
	)
}

// DeleteNonChannelMessages soft-deletes messages in the common (non-channel) message box
// (private, bot, basic group) using the partial index idx_messages_nonchannel_msgid (M3).
// Supergroup/channel messages with colliding msg_id (is_channel_box = 1) are never touched.
func (s *Store) DeleteNonChannelMessages(ctx context.Context, msgIDs []int64) ([]DeletedMessageRef, error) {
	if len(msgIDs) == 0 {
		return nil, nil
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	args := make([]any, len(msgIDs))
	for i, id := range msgIDs {
		args[i] = id
	}

	query := deleteNonChannelSelectSQL(len(msgIDs))
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		ref       DeletedMessageRef
		wasActive bool
	}
	var matched []candidate
	for rows.Next() {
		var c candidate
		var vis, del int
		if err := rows.Scan(&c.ref.ID, &c.ref.SessionID, &c.ref.MsgID, &vis, &del); err != nil {
			_ = rows.Close()
			return nil, err
		}
		c.wasActive = vis != 0 && del == 0
		matched = append(matched, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	var deleted []DeletedMessageRef
	for _, c := range matched {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET visible = 0, is_deleted = 1 WHERE id = ?`, c.ref.ID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages_fts WHERE rowid = ?`, c.ref.ID); err != nil {
			return nil, err
		}
		if c.wasActive {
			deleted = append(deleted, c.ref)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return deleted, nil
}

// DeleteChannelMessages soft-deletes messages within a specific channel/supergroup session.
func (s *Store) DeleteChannelMessages(ctx context.Context, sessionID string, msgIDs []int64) ([]DeletedMessageRef, error) {
	if sessionID == "" || len(msgIDs) == 0 {
		return nil, nil
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	placeholders := make([]string, len(msgIDs))
	args := make([]any, 0, len(msgIDs)+1)
	args = append(args, sessionID)
	for i, id := range msgIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}

	query := fmt.Sprintf(
		`SELECT id, session_id, msg_id, visible, is_deleted FROM messages WHERE session_id = ? AND msg_id IN (%s)`,
		strings.Join(placeholders, ","),
	)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		ref       DeletedMessageRef
		wasActive bool
	}
	var matched []candidate
	for rows.Next() {
		var c candidate
		var vis, del int
		if err := rows.Scan(&c.ref.ID, &c.ref.SessionID, &c.ref.MsgID, &vis, &del); err != nil {
			_ = rows.Close()
			return nil, err
		}
		c.wasActive = vis != 0 && del == 0
		matched = append(matched, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	var deleted []DeletedMessageRef
	for _, c := range matched {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET visible = 0, is_deleted = 1 WHERE id = ?`, c.ref.ID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages_fts WHERE rowid = ?`, c.ref.ID); err != nil {
			return nil, err
		}
		if c.wasActive {
			deleted = append(deleted, c.ref)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return deleted, nil
}

// ListVisibleSessionMessages returns all visible, non-deleted messages for a (session_id, subsession_id)
// ordered newest-first (msg_id DESC). Used for offline User & Bot shared counts, shared media, and chat search.
func (s *Store) ListVisibleSessionMessages(ctx context.Context, sessionID, subsessionID string) ([]MessageRecord, error) {
	if sessionID == "" {
		return nil, nil
	}
	rows, err := s.r(ctx).QueryContext(ctx, `
		SELECT `+messageSelectCols+`
		FROM messages
		WHERE session_id = ?
		  AND subsession_id = ?
		  AND visible = 1
		  AND is_deleted = 0
		ORDER BY msg_id DESC
	`, sessionID, subsessionID)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// SearchMessages searches visible messages using FTS5 trigram (>=3 runes) or escaped LIKE (<3 runes).
func (s *Store) SearchMessages(ctx context.Context, opts SearchOptions) ([]MessageRecord, error) {
	q := strings.TrimSpace(opts.Query)
	if q == "" {
		return nil, nil
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}

	var (
		sb   strings.Builder
		args []any
	)

	if utf8.RuneCountInString(q) >= 3 {
		sb.WriteString(`
			SELECT ` + messageSelectColsAliased + `
			FROM messages m
			JOIN messages_fts f ON f.rowid = m.id
			WHERE m.visible = 1 AND f.content MATCH ?
		`)
		args = append(args, quoteFTS5Phrase(q))
	} else {
		sb.WriteString(`
			SELECT ` + messageSelectColsAliased + `
			FROM messages m
			WHERE m.visible = 1 AND m.content LIKE ? ESCAPE '\'
		`)
		args = append(args, "%"+escapeLIKE(q)+"%")
	}

	if opts.SessionID != "" {
		sb.WriteString(` AND m.session_id = ?`)
		args = append(args, opts.SessionID)
	}
	if opts.SubsessionID != "" {
		sb.WriteString(` AND m.subsession_id = ?`)
		args = append(args, opts.SubsessionID)
	}
	sb.WriteString(` ORDER BY m.timestamp_ms DESC, m.msg_id DESC LIMIT ? OFFSET ?`)
	args = append(args, limit, offset)

	rows, err := s.r(ctx).QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []MessageRecord
	for rows.Next() {
		rec, err := scanMessageRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func quoteFTS5Phrase(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func escapeLIKE(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMessageRow(r rowScanner) (MessageRecord, error) {
	var rec MessageRecord
	var isChannelBox, isSelf, isMentionSelf, visible, isDeleted, replyToIsQuote int
	err := r.Scan(
		&rec.ID,
		&rec.SessionID,
		&rec.MsgID,
		&isChannelBox,
		&rec.SubsessionID,
		&rec.GroupedID,
		&rec.SenderID,
		&rec.SenderName,
		&isSelf,
		&isMentionSelf,
		&rec.TimestampMS,
		&rec.EditDateMS,
		&rec.MsgType,
		&visible,
		&isDeleted,
		&rec.Content,
		&rec.TextBytes,
		&rec.ReplyToMsgID,
		&rec.ReplyToPeerID,
		&rec.QuoteText,
		&replyToIsQuote,
		&rec.ReplyToQuoteOffset,
		&rec.ReplyToQuoteEntitiesJSON,
		&rec.ReplyToSnapshotJSON,
		&rec.MediaJSON,
		&rec.MentionsJSON,
		&rec.PayloadJSON,
	)
	if err != nil {
		return MessageRecord{}, err
	}
	rec.IsChannelBox = isChannelBox != 0
	rec.IsSelf = isSelf != 0
	rec.IsMentionSelf = isMentionSelf != 0
	rec.Visible = visible != 0
	rec.IsDeleted = isDeleted != 0
	rec.ReplyToIsQuote = replyToIsQuote != 0
	return rec, nil
}
