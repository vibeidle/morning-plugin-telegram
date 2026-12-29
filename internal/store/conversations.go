package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ConversationFilter filters ListConversations queries.
type ConversationFilter struct {
	ContactID             string
	GroupID               string
	ChatType              string
	Archived              *bool
	Pinned                *bool
	IncludeAllMemberships bool // when false (default), returns ONLY membership = 'joined'
}

const conversationSelectCols = `c.session_id, c.chat_type, c.tg_id, c.peer_user_id, c.title, c.username, c.usernames_json, c.membership, c.avatar_file_id,
		       c.description, c.owner_id, c.member_count, c.members_partial, c.can_post, c.can_pin_messages, c.can_delete_messages, c.is_forum,
		       c.linked_discussion_session_id, c.migrated_to_session_id,
		       c.folder_archive, c.pinned, c.pinned_order, c.muted, c.mute_until,
		       c.pinned_msg_id, c.online_count, c.invite_link, c.boost_level, c.profile_synced_at,
		       c.unread_count, c.unread_mentions_count,
		       c.read_inbox_max_id, c.read_outbox_max_id, c.last_msg_id, c.last_msg_time_ms, c.last_msg_preview,
		       c.topics_synced_at, c.meta_synced_at, c.updated_at,
		       COALESCE(u.is_blocked, 0), COALESCE(u.is_deleted, 0)`

const conversationFromJoin = `FROM conversations c
		LEFT JOIN users u ON c.chat_type IN ('private', 'bot') AND u.user_id = CASE WHEN c.peer_user_id != '' THEN c.peer_user_id ELSE c.session_id END`

// GetConversation returns a single conversation by session_id (supports joined, left, and preview).
func (s *Store) GetConversation(ctx context.Context, sessionID string) (ConversationRecord, bool, error) {
	row := s.r(ctx).QueryRowContext(ctx, `
		SELECT `+conversationSelectCols+`
		`+conversationFromJoin+`
		WHERE c.session_id = ?
	`, sessionID)
	rec, err := scanConversationRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ConversationRecord{}, false, nil
	}
	if err != nil {
		return ConversationRecord{}, false, err
	}
	return rec, true, nil
}

// GetConversationsByIDs fetches stored conversations in a single batched query keyed by session_id.
func (s *Store) GetConversationsByIDs(ctx context.Context, sessionIDs []string) (map[string]ConversationRecord, error) {
	if len(sessionIDs) == 0 {
		return map[string]ConversationRecord{}, nil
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
		return map[string]ConversationRecord{}, nil
	}
	out := make(map[string]ConversationRecord, len(unique))
	const chunkSize = 400
	for start := 0; start < len(unique); start += chunkSize {
		end := min(start+chunkSize, len(unique))
		chunk := unique[start:end]
		var sb strings.Builder
		sb.WriteString(`SELECT ` + conversationSelectCols + ` ` + conversationFromJoin + ` WHERE c.session_id IN (`)
		args := make([]any, len(chunk))
		for i, id := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteByte('?')
			args[i] = id
		}
		sb.WriteByte(')')
		rows, err := s.r(ctx).QueryContext(ctx, sb.String(), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			rec, scanErr := scanConversationRow(rows)
			if scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			out[rec.SessionID] = rec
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

// ListConversations returns conversations matching filter ordered by pinned DESC, last_msg_time_ms DESC, session_id ASC.
// Unless filter.IncludeAllMemberships is true, returns ONLY membership = 'joined' (SPEC v2 §2.3).
func (s *Store) ListConversations(ctx context.Context, filter ConversationFilter) ([]ConversationRecord, error) {
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`
		SELECT ` + conversationSelectCols + `
		` + conversationFromJoin + `
		WHERE 1=1
	`)
	if !filter.IncludeAllMemberships {
		sb.WriteString(` AND c.membership = 'joined'`)
	}
	if filter.ContactID != "" {
		sb.WriteString(` AND c.chat_type IN ('private', 'bot') AND (c.peer_user_id = ? OR c.session_id = ?)`)
		args = append(args, filter.ContactID, filter.ContactID)
	}
	if filter.GroupID != "" {
		sb.WriteString(` AND c.chat_type IN ('group', 'supergroup', 'channel') AND c.session_id = ?`)
		args = append(args, filter.GroupID)
	}
	if filter.ChatType != "" {
		sb.WriteString(` AND c.chat_type = ?`)
		args = append(args, filter.ChatType)
	}
	if filter.Archived != nil {
		sb.WriteString(` AND c.folder_archive = ?`)
		args = append(args, boolToInt(*filter.Archived))
	}
	if filter.Pinned != nil {
		sb.WriteString(` AND c.pinned = ?`)
		args = append(args, boolToInt(*filter.Pinned))
	}
	sb.WriteString(` ORDER BY c.pinned DESC, c.pinned_order ASC, c.last_msg_time_ms DESC, c.session_id ASC`)

	rows, err := s.r(ctx).QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []ConversationRecord
	for rows.Next() {
		rec, err := scanConversationRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetTopic retrieves a single forum topic by (session_id, subsession_id).
func (s *Store) GetTopic(ctx context.Context, sessionID, subsessionID string) (TopicRecord, bool, error) {
	var t TopicRecord
	var closed, pinned, hidden int
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT session_id, subsession_id, anchor_msg_id, title, icon_color, icon_emoji_id,
		       closed, pinned, hidden, unread_count, read_inbox_max_id, reply_count, local_reply_count,
		       last_reply_msg_id, last_reply_time_ms, last_reply_preview, created_at_ms,
		       updated_at
		FROM topics
		WHERE session_id = ? AND subsession_id = ?
	`, sessionID, subsessionID).Scan(
		&t.SessionID, &t.SubsessionID, &t.AnchorMsgID, &t.Title, &t.IconColor, &t.IconEmojiID,
		&closed, &pinned, &hidden, &t.UnreadCount, &t.ReadInboxMaxID, &t.ReplyCount, &t.LocalReplyCount,
		&t.LastReplyMsgID, &t.LastReplyTimeMS, &t.LastReplyPreview, &t.CreatedAtMS,
		&t.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return TopicRecord{}, false, nil
	}
	if err != nil {
		return TopicRecord{}, false, err
	}
	t.Closed = closed != 0
	t.Pinned = pinned != 0
	t.Hidden = hidden != 0
	return t, true, nil
}

// GetUser retrieves a user by user_id.
func (s *Store) GetUser(ctx context.Context, userID string) (UserRecord, bool, error) {
	row := s.r(ctx).QueryRowContext(ctx, `
		SELECT user_id, is_bot, is_contact, is_mutual_contact, is_deleted,
		       username, usernames_json, first_name, last_name, phone, bio, avatar_file_id,
		       bot_chat_history, bot_nochats, is_blocked, profile_synced_at, updated_at
		FROM users
		WHERE user_id = ?
	`, userID)
	u, err := scanUserRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return UserRecord{}, false, nil
	}
	if err != nil {
		return UserRecord{}, false, err
	}
	return u, true, nil
}

func scanUserRow(r rowScanner) (UserRecord, error) {
	var u UserRecord
	var isBot, isContact, isMutual, isDeleted, botChatHistory, botNoChats, isBlocked int
	var usernamesJSON string
	if err := r.Scan(
		&u.UserID, &isBot, &isContact, &isMutual, &isDeleted,
		&u.Username, &usernamesJSON, &u.FirstName, &u.LastName, &u.Phone, &u.Bio, &u.AvatarFileID,
		&botChatHistory, &botNoChats, &isBlocked, &u.ProfileSyncedAt, &u.UpdatedAt,
	); err != nil {
		return UserRecord{}, err
	}
	u.IsBot = isBot != 0
	u.IsContact = isContact != 0
	u.IsMutualContact = isMutual != 0
	u.IsDeleted = isDeleted != 0
	u.Usernames = unmarshalUsernamesJSON(usernamesJSON)
	u.BotChatHistory = botChatHistory != 0
	u.BotNoChats = botNoChats != 0
	u.IsBlocked = isBlocked != 0
	return u, nil
}

// GetUsersByIDs fetches stored users in a single batched query keyed by user_id.
func (s *Store) GetUsersByIDs(ctx context.Context, userIDs []string) (map[string]UserRecord, error) {
	if len(userIDs) == 0 {
		return map[string]UserRecord{}, nil
	}
	seen := make(map[string]struct{}, len(userIDs))
	unique := make([]string, 0, len(userIDs))
	for _, id := range userIDs {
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
		return map[string]UserRecord{}, nil
	}
	out := make(map[string]UserRecord, len(unique))
	// Chunk by 400 to stay comfortably under SQLite bind parameter limits.
	const chunkSize = 400
	for start := 0; start < len(unique); start += chunkSize {
		end := min(start+chunkSize, len(unique))
		chunk := unique[start:end]
		var sb strings.Builder
		sb.WriteString(`
			SELECT user_id, is_bot, is_contact, is_mutual_contact, is_deleted,
			       username, usernames_json, first_name, last_name, phone, bio, avatar_file_id,
			       bot_chat_history, bot_nochats, is_blocked, profile_synced_at, updated_at
			FROM users WHERE user_id IN (`)
		args := make([]any, len(chunk))
		for i, id := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteByte('?')
			args[i] = id
		}
		sb.WriteByte(')')
		rows, err := s.r(ctx).QueryContext(ctx, sb.String(), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			u, scanErr := scanUserRow(rows)
			if scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			out[u.UserID] = u
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return nil, rErr
		}
		_ = rows.Close()
	}
	return out, nil
}

// MessageListOptions filters ListMessages queries.
type MessageListOptions struct {
	SessionID    string
	SubsessionID string
	StartMS      int64 // inclusive; 0 means unbounded
	EndMS        int64 // exclusive; 0 means unbounded
	MsgType      string
	SenderID     string
}

// ListMessages returns visible messages in chronological ascending order (timestamp_ms ASC, msg_id ASC).
func (s *Store) ListMessages(ctx context.Context, opts MessageListOptions) ([]MessageRecord, error) {
	if opts.SessionID == "" {
		return nil, fmt.Errorf("store: ListMessages requires session_id")
	}
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`
		SELECT ` + messageSelectCols + `
		FROM messages
		WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0
	`)
	args = append(args, opts.SessionID, opts.SubsessionID)

	if opts.StartMS > 0 {
		sb.WriteString(` AND timestamp_ms >= ?`)
		args = append(args, opts.StartMS)
	}
	if opts.EndMS > 0 {
		sb.WriteString(` AND timestamp_ms < ?`)
		args = append(args, opts.EndMS)
	}
	if opts.MsgType != "" {
		sb.WriteString(` AND msg_type = ?`)
		args = append(args, opts.MsgType)
	}
	if opts.SenderID != "" {
		sb.WriteString(` AND sender_id = ?`)
		args = append(args, opts.SenderID)
	}
	sb.WriteString(` ORDER BY timestamp_ms ASC, msg_id ASC`)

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
	return out, rows.Err()
}

// MessageContextOptions configures a local context window query around/before/after an anchor message.
type MessageContextOptions struct {
	SessionID    string
	SubsessionID string
	AnchorMsgID  int64
	Direction    string // "around" | "older" | "newer"
	Limit        int
}

// MessageContextLocalResult returns the local context window slice plus boundary metadata.
type MessageContextLocalResult struct {
	Items             []MessageRecord
	TargetFound       bool
	TargetDeleted     bool
	HasMoreLocalOlder bool
	HasMoreLocalNewer bool
	OlderCount        int
	NewerCount        int
}

// ListMessagesContext queries visible messages relative to AnchorMsgID in chronological ascending order
// using strict SQL LIMIT (N1).
func (s *Store) ListMessagesContext(ctx context.Context, opts MessageContextOptions) (MessageContextLocalResult, error) {
	if opts.SessionID == "" || opts.AnchorMsgID <= 0 {
		return MessageContextLocalResult{}, fmt.Errorf("store: ListMessagesContext requires session_id and positive anchor_msg_id")
	}
	dir := opts.Direction
	if dir == "" {
		dir = "around"
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 40
	}

	var res MessageContextLocalResult
	switch dir {
	case "older":
		if opts.AnchorMsgID <= 1 {
			return res, nil
		}
		older, hasMore, err := s.QueryMessagesBoundedOlder(ctx, opts.SessionID, opts.SubsessionID, opts.AnchorMsgID-1, 1, MessageWindowFilter{}, limit)
		if err != nil {
			return MessageContextLocalResult{}, err
		}
		res.Items = older
		res.OlderCount = len(older)
		res.HasMoreLocalOlder = hasMore
		return res, nil

	case "newer":
		newer, hasMore, err := s.QueryMessagesBoundedNewer(ctx, opts.SessionID, opts.SubsessionID, opts.AnchorMsgID+1, MaxHistoryMsgID, MessageWindowFilter{}, limit)
		if err != nil {
			return MessageContextLocalResult{}, err
		}
		res.Items = newer
		res.NewerCount = len(newer)
		res.HasMoreLocalNewer = hasMore
		return res, nil

	default: // "around"
		older, target, targetDeleted, newer, hasOlder, hasNewer, err := s.QueryMessagesBoundedAround(
			ctx, opts.SessionID, opts.SubsessionID, opts.AnchorMsgID, 1, MaxHistoryMsgID, limit,
		)
		if err != nil {
			return MessageContextLocalResult{}, err
		}
		res.TargetFound = target != nil
		res.TargetDeleted = targetDeleted
		res.OlderCount = len(older)
		res.NewerCount = len(newer)
		res.HasMoreLocalOlder = hasOlder
		res.HasMoreLocalNewer = hasNewer
		items := make([]MessageRecord, 0, len(older)+1+len(newer))
		items = append(items, older...)
		if target != nil {
			items = append(items, *target)
		}
		items = append(items, newer...)
		res.Items = items
		return res, nil
	}
}

// SearchMessagesFiltered searches visible messages with full protocol filter support
// (keyword, sessionID, subsessionID, senderID, startMS, endMS, msgType) in total ascending order
// (timestamp_ms ASC, session_id ASC, msg_id ASC), preserving literal whitespace in keyword (M8).
func (s *Store) SearchMessagesFiltered(ctx context.Context, keyword, sessionID, subsessionID, senderID, msgType string, startMS, endMS int64) ([]MessageRecord, error) {
	if keyword == "" {
		return nil, nil
	}
	var (
		sb   strings.Builder
		args []any
	)
	// Use FTS5 trigram only when the trimmed core has >=3 runes; always enforce exact literal substring
	// match (preserving leading/trailing spaces) via case-insensitive post-check below (M8).
	trimmed := strings.TrimSpace(keyword)
	if len([]rune(trimmed)) >= 3 {
		sb.WriteString(`
			SELECT ` + messageSelectColsAliased + `
			FROM messages m
			JOIN messages_fts f ON f.rowid = m.id
			WHERE m.visible = 1 AND m.is_deleted = 0 AND f.content MATCH ?
		`)
		args = append(args, quoteFTS5Phrase(trimmed))
	} else {
		sb.WriteString(`
			SELECT ` + messageSelectColsAliased + `
			FROM messages m
			WHERE m.visible = 1 AND m.is_deleted = 0 AND m.content LIKE ? ESCAPE '\'
		`)
		args = append(args, "%"+escapeLIKE(keyword)+"%")
	}

	if sessionID != "" {
		sb.WriteString(` AND m.session_id = ?`)
		args = append(args, sessionID)
	}
	if subsessionID != "" {
		sb.WriteString(` AND m.subsession_id = ?`)
		args = append(args, subsessionID)
	}
	if senderID != "" {
		sb.WriteString(` AND m.sender_id = ?`)
		args = append(args, senderID)
	}
	if msgType != "" {
		sb.WriteString(` AND m.msg_type = ?`)
		args = append(args, msgType)
	}
	if startMS > 0 {
		sb.WriteString(` AND m.timestamp_ms >= ?`)
		args = append(args, startMS)
	}
	if endMS > 0 {
		sb.WriteString(` AND m.timestamp_ms < ?`)
		args = append(args, endMS)
	}
	sb.WriteString(` ORDER BY m.timestamp_ms ASC, m.session_id ASC, m.msg_id ASC`)

	rows, err := s.r(ctx).QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	needleLower := strings.ToLower(keyword)
	var out []MessageRecord
	for rows.Next() {
		rec, err := scanMessageRow(rows)
		if err != nil {
			return nil, err
		}
		// Enforce literal substring match preserving leading/trailing whitespace (M8).
		if !strings.Contains(strings.ToLower(rec.Content), needleLower) {
			continue
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// UpdateMessagePayload updates a message's payload_json (and denormalized poll_id) without altering its rowid or FTS index.
func (s *Store) UpdateMessagePayload(ctx context.Context, sessionID string, msgID int64, payloadJSON string) (bool, error) {
	pollID := extractPollIDFromPayloadJSON(payloadJSON)
	res, err := s.w(ctx).ExecContext(ctx, `
		UPDATE messages
		SET payload_json = ?, poll_id = ?
		WHERE session_id = ? AND msg_id = ?
	`, payloadJSON, pollID, sessionID, msgID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteSessionMessagesAndRefresh soft-deletes the exact (session_id, msg_id) records, removes their
// FTS rows by rowid, and synchronously recomputes conversation last_msg preview, unread/mention counts,
// and affected topic summaries (M12 / SPEC v2.1 §2.1 R2-3).
func (s *Store) DeleteSessionMessagesAndRefresh(ctx context.Context, sessionID string, msgIDs []int64) (deleted []DeletedMessageRef, refreshedTopics []TopicRecord, err error) {
	if sessionID == "" || len(msgIDs) == 0 {
		return nil, nil, nil
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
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
		`SELECT id, session_id, msg_id, subsession_id, is_self, is_mention_self, visible, is_deleted FROM messages WHERE session_id = ? AND msg_id IN (%s)`,
		strings.Join(placeholders, ","),
	)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	type candidate struct {
		ref           DeletedMessageRef
		subsessionID  string
		isSelf        bool
		isMentionSelf bool
		wasActive     bool
	}
	var matched []candidate
	affectedSubIDs := make(map[string]struct{})
	var deletedActive []deletedSessionMessage
	for rows.Next() {
		var c candidate
		var isSelf, isMention, vis, del int
		if err := rows.Scan(&c.ref.ID, &c.ref.SessionID, &c.ref.MsgID, &c.subsessionID, &isSelf, &isMention, &vis, &del); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		c.isSelf = isSelf != 0
		c.isMentionSelf = isMention != 0
		c.wasActive = vis != 0 && del == 0
		affectedSubIDs[c.subsessionID] = struct{}{}
		if c.wasActive {
			deletedActive = append(deletedActive, deletedSessionMessage{
				msgID:         c.ref.MsgID,
				subsessionID:  c.subsessionID,
				isSelf:        c.isSelf,
				isMentionSelf: c.isMentionSelf,
			})
		}
		matched = append(matched, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	if len(matched) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, nil, err
		}
		return nil, nil, nil
	}

	for _, c := range matched {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET visible = 0, is_deleted = 1 WHERE id = ?`, c.ref.ID); err != nil {
			return nil, nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages_fts WHERE rowid = ?`, c.ref.ID); err != nil {
			return nil, nil, err
		}
		if c.wasActive {
			deleted = append(deleted, c.ref)
		}
	}

	now := time.Now().UnixMilli()
	refreshedTopics, err = refreshConversationAfterDeleteTx(ctx, tx, sessionID, deletedActive, affectedSubIDs, now)
	if err != nil {
		return nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return deleted, refreshedTopics, nil
}

type deletedSessionMessage struct {
	msgID         int64
	subsessionID  string
	isSelf        bool
	isMentionSelf bool
}

// refreshConversationAfterDeleteTx updates last_msg_* (via LIMIT 1) and applies lightweight
// optimistic unread decrements after soft-deletion WITHOUT COUNT(*) scans or legacy coverage
// heuristics (SPEC v3 §1.3.3). Forum sessions evaluate each deleted message strictly against
// that topic's own read_inbox_max_id (NB #7).
func refreshConversationAfterDeleteTx(
	ctx context.Context,
	q dbQuerier,
	sessionID string,
	deletedActive []deletedSessionMessage,
	affectedRawSubIDs map[string]struct{},
	now int64,
) ([]TopicRecord, error) {
	var (
		convExists         bool
		isForumInt         int
		convReadInboxMaxID int64
		convUnread         int
		convUnreadMentions int
	)
	convErr := q.QueryRowContext(ctx, `
		SELECT is_forum, read_inbox_max_id, unread_count, unread_mentions_count
		FROM conversations
		WHERE session_id = ?
	`, sessionID).Scan(&isForumInt, &convReadInboxMaxID, &convUnread, &convUnreadMentions)
	switch {
	case errors.Is(convErr, sql.ErrNoRows):
		convExists = false
	case convErr != nil:
		return nil, convErr
	default:
		convExists = true
	}
	isForum := isForumInt != 0

	var (
		lastID      int64
		lastTimeMS  int64
		lastSender  string
		lastContent string
		lastType    string
		lastPreview string
	)
	rowErr := q.QueryRowContext(ctx, `
		SELECT msg_id, timestamp_ms, sender_name, content, msg_type
		FROM messages
		WHERE session_id = ? AND visible = 1 AND is_deleted = 0
		ORDER BY msg_id DESC
		LIMIT 1
	`, sessionID).Scan(&lastID, &lastTimeMS, &lastSender, &lastContent, &lastType)
	if rowErr != nil && !errors.Is(rowErr, sql.ErrNoRows) {
		return nil, rowErr
	}
	if rowErr == nil {
		lastPreview = formatStoredPreview(lastSender, lastContent, lastType)
	}

	var refreshedTopics []TopicRecord
	if convExists && isForum {
		topicSet := make(map[string]struct{})
		for rawSub := range affectedRawSubIDs {
			key := rawSub
			if key == "" {
				key = GeneralTopicSubsessionID
			}
			topicSet[key] = struct{}{}
		}
		deletedByTopic := make(map[string][]deletedSessionMessage)
		for _, dm := range deletedActive {
			key := dm.subsessionID
			if key == "" {
				key = GeneralTopicSubsessionID
			}
			topicSet[key] = struct{}{}
			deletedByTopic[key] = append(deletedByTopic[key], dm)
		}
		topicKeys := make([]string, 0, len(topicSet))
		for k := range topicSet {
			topicKeys = append(topicKeys, k)
		}
		slices.Sort(topicKeys)

		totalUnreadDec := 0
		totalMentionsDec := 0
		for _, topicKey := range topicKeys {
			topic, uDec, mDec, ok, tErr := refreshTopicAfterDeleteTx(ctx, q, sessionID, topicKey, deletedByTopic[topicKey], now)
			if tErr != nil {
				return nil, tErr
			}
			totalUnreadDec += uDec
			totalMentionsDec += mDec
			if ok {
				refreshedTopics = append(refreshedTopics, topic)
			}
		}

		// SPEC v3 §1.3.3 / M12: atomically decrement unread for first-time deleted unread inbound
		// messages (evaluated per-topic against each topic's read_inbox_max_id, NB #7); readReconciler reconciles with server.
		nextUnread := max(0, convUnread-totalUnreadDec)
		nextMentions := max(0, convUnreadMentions-totalMentionsDec)
		if _, err := q.ExecContext(ctx, `
			UPDATE conversations
			SET last_msg_id = ?, last_msg_time_ms = ?, last_msg_preview = ?,
			    unread_count = ?, unread_mentions_count = ?, updated_at = ?
			WHERE session_id = ?
		`, lastID, lastTimeMS, lastPreview, nextUnread, nextMentions, now, sessionID); err != nil {
			return nil, err
		}
		return refreshedTopics, nil
	}

	if convExists {
		// SPEC v3 §1.3.3 / M12: decrement unread for first-time deleted visible non-self messages > read_inbox_max_id.
		unreadDec := 0
		mentionsDec := 0
		for _, dm := range deletedActive {
			if !dm.isSelf && dm.msgID > convReadInboxMaxID {
				unreadDec++
				if dm.isMentionSelf {
					mentionsDec++
				}
			}
		}
		nextUnread := max(0, convUnread-unreadDec)
		nextMentions := max(0, convUnreadMentions-mentionsDec)
		if _, err := q.ExecContext(ctx, `
			UPDATE conversations
			SET last_msg_id = ?, last_msg_time_ms = ?, last_msg_preview = ?,
			    unread_count = ?, unread_mentions_count = ?, updated_at = ?
			WHERE session_id = ?
		`, lastID, lastTimeMS, lastPreview, nextUnread, nextMentions, now, sessionID); err != nil {
			return nil, err
		}
	}

	// Refresh any non-empty affected topics (e.g. legacy/test topics on non-forum row).
	deletedByTopic := make(map[string][]deletedSessionMessage)
	for _, dm := range deletedActive {
		if dm.subsessionID != "" {
			deletedByTopic[dm.subsessionID] = append(deletedByTopic[dm.subsessionID], dm)
		}
	}
	var nonEmptySubs []string
	for subID := range affectedRawSubIDs {
		if subID != "" {
			nonEmptySubs = append(nonEmptySubs, subID)
		}
	}
	slices.Sort(nonEmptySubs)
	for _, subID := range nonEmptySubs {
		topic, _, _, ok, tErr := refreshTopicAfterDeleteTx(ctx, q, sessionID, subID, deletedByTopic[subID], now)
		if tErr != nil {
			return nil, tErr
		}
		if ok {
			refreshedTopics = append(refreshedTopics, topic)
		}
	}
	return refreshedTopics, nil
}

func refreshTopicAfterDeleteTx(
	ctx context.Context,
	q dbQuerier,
	sessionID, subID string,
	deletedActive []deletedSessionMessage,
	now int64,
) (TopicRecord, int, int, bool, error) {
	var t TopicRecord
	var closed, pinned, hidden int
	err := q.QueryRowContext(ctx, `
		SELECT session_id, subsession_id, anchor_msg_id, title, icon_color, icon_emoji_id,
		       closed, pinned, hidden, unread_count, read_inbox_max_id, reply_count, local_reply_count,
		       last_reply_msg_id, last_reply_time_ms, last_reply_preview, created_at_ms,
		       updated_at
		FROM topics
		WHERE session_id = ? AND subsession_id = ?
	`, sessionID, subID).Scan(
		&t.SessionID, &t.SubsessionID, &t.AnchorMsgID, &t.Title, &t.IconColor, &t.IconEmojiID,
		&closed, &pinned, &hidden, &t.UnreadCount, &t.ReadInboxMaxID, &t.ReplyCount, &t.LocalReplyCount,
		&t.LastReplyMsgID, &t.LastReplyTimeMS, &t.LastReplyPreview, &t.CreatedAtMS,
		&t.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return TopicRecord{}, 0, 0, false, nil
	}
	if err != nil {
		return TopicRecord{}, 0, 0, false, err
	}
	t.Closed = closed != 0
	t.Pinned = pinned != 0
	t.Hidden = hidden != 0

	msgSubID := topicMessageSubsessionID(subID)
	var (
		rMsgID   int64
		rTimeMS  int64
		rSender  string
		rContent string
		rType    string
		rPreview string
	)
	rErr := q.QueryRowContext(ctx, `
		SELECT msg_id, timestamp_ms, sender_name, content, msg_type
		FROM messages
		WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0 AND msg_id != ?
		ORDER BY msg_id DESC
		LIMIT 1
	`, sessionID, msgSubID, t.AnchorMsgID).Scan(&rMsgID, &rTimeMS, &rSender, &rContent, &rType)
	if rErr != nil && !errors.Is(rErr, sql.ErrNoRows) {
		return TopicRecord{}, 0, 0, false, rErr
	}
	if rErr == nil {
		rPreview = formatStoredPreview(rSender, rContent, rType)
	}

	deletedTop := false
	deletedReplies := 0
	unreadDec := 0
	mentionsDec := 0
	anchorID := t.AnchorMsgID
	if anchorID <= 0 {
		anchorID = ThreadIDForConversation(true, subID)
	}
	for _, dm := range deletedActive {
		// M12: Topic creation/anchor messages are excluded from inbound unread increments (user_service.go:1144),
		// so deleting an anchor message MUST also be excluded from BOTH reply_count and unread_count decrements!
		isAnchor := dm.msgID == anchorID || dm.subsessionID == fmt.Sprintf("topic:%d", dm.msgID)
		if !isAnchor {
			deletedReplies++
			// NB #7 / M12: evaluate forum unread decrement strictly against this topic's own read_inbox_max_id.
			if !dm.isSelf && dm.msgID > t.ReadInboxMaxID {
				unreadDec++
				if dm.isMentionSelf {
					mentionsDec++
				}
			}
		}
		if t.LastReplyMsgID > 0 && dm.msgID == t.LastReplyMsgID {
			deletedTop = true
		}
	}

	next := t
	next.UnreadCount = max(0, next.UnreadCount-unreadDec)
	next.LocalReplyCount = max(0, next.LocalReplyCount-deletedReplies)
	next.ReplyCount = max(0, next.ReplyCount-deletedReplies)
	if deletedTop || rMsgID > next.LastReplyMsgID {
		next.LastReplyMsgID = rMsgID
		next.LastReplyTimeMS = rTimeMS
		next.LastReplyPreview = rPreview
	}
	if next.LastReplyMsgID == 0 {
		next.LastReplyTimeMS = 0
		next.LastReplyPreview = ""
	}
	if next.AnchorMsgID > 0 && next.LastReplyMsgID > next.AnchorMsgID && next.ReplyCount < 1 {
		next.ReplyCount = 1
	}
	if next.LastReplyMsgID > 0 && next.UnreadCount > next.ReplyCount {
		next.ReplyCount = next.UnreadCount
	}
	if next.LocalReplyCount > next.ReplyCount {
		next.ReplyCount = next.LocalReplyCount
	}
	next.UpdatedAt = now
	if _, err := q.ExecContext(ctx, `
		UPDATE topics
		SET unread_count = ?, reply_count = ?, local_reply_count = ?, last_reply_msg_id = ?, last_reply_time_ms = ?, last_reply_preview = ?, updated_at = ?
		WHERE session_id = ? AND subsession_id = ?
	`, next.UnreadCount, next.ReplyCount, next.LocalReplyCount, next.LastReplyMsgID, next.LastReplyTimeMS, next.LastReplyPreview, next.UpdatedAt, sessionID, subID); err != nil {
		return TopicRecord{}, 0, 0, false, err
	}
	return next, unreadDec, mentionsDec, true, nil
}

func formatStoredPreview(senderName, contentText, msgType string) string {
	text := strings.TrimSpace(contentText)
	if text == "" {
		text = "[" + msgType + "]"
	}
	runes := []rune(text)
	if len(runes) > 120 {
		text = string(runes[:120]) + "…"
	}
	if senderName != "" {
		return senderName + ": " + text
	}
	return text
}

// AdvanceReadOutboxMaxID monotonically advances conversations.read_outbox_max_id when maxID is strictly higher.
func (s *Store) AdvanceReadOutboxMaxID(ctx context.Context, sessionID string, maxID int64) (bool, error) {
	if sessionID == "" || maxID <= 0 {
		return false, nil
	}
	now := time.Now().UnixMilli()
	res, err := s.w(ctx).ExecContext(ctx, `
		UPDATE conversations
		SET read_outbox_max_id = ?, updated_at = ?
		WHERE session_id = ? AND ? > read_outbox_max_id
	`, maxID, now, sessionID, maxID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func scanConversationRow(r rowScanner) (ConversationRecord, error) {
	var c ConversationRecord
	var usernamesJSON string
	var membersPartial, canPost, canPinMessages, canDeleteMessages, isForum, folderArchive, pinned, muted int
	var peerIsBlocked, peerIsDeleted int
	err := r.Scan(
		&c.SessionID, &c.ChatType, &c.TGID, &c.PeerUserID, &c.Title, &c.Username, &usernamesJSON, &c.Membership, &c.AvatarFileID,
		&c.Description, &c.OwnerID, &c.MemberCount, &membersPartial, &canPost, &canPinMessages, &canDeleteMessages, &isForum,
		&c.LinkedDiscussionSessionID, &c.MigratedToSessionID,
		&folderArchive, &pinned, &c.PinnedOrder, &muted, &c.MuteUntil,
		&c.PinnedMsgID, &c.OnlineCount, &c.InviteLink, &c.BoostLevel, &c.ProfileSyncedAt,
		&c.UnreadCount, &c.UnreadMentionsCount,
		&c.ReadInboxMaxID, &c.ReadOutboxMaxID, &c.LastMsgID, &c.LastMsgTimeMS, &c.LastMsgPreview,
		&c.TopicsSyncedAt, &c.MetaSyncedAt, &c.UpdatedAt,
		&peerIsBlocked, &peerIsDeleted,
	)
	if err != nil {
		return ConversationRecord{}, err
	}
	c.Usernames = unmarshalUsernamesJSON(usernamesJSON)
	c.Membership = normalizeMembership(c.Membership)
	c.MembersPartial = membersPartial != 0
	c.CanPost = canPost != 0
	c.CanPinMessages = canPinMessages != 0
	c.CanDeleteMessages = canDeleteMessages != 0
	c.IsForum = isForum != 0
	c.FolderArchive = folderArchive != 0
	c.Pinned = pinned != 0
	c.Muted = muted != 0
	if c.MuteUntil > 0 {
		c.Muted = c.MuteUntil > time.Now().Unix()
	}
	c.PeerIsBlocked = peerIsBlocked != 0
	c.PeerIsDeleted = peerIsDeleted != 0
	return c, nil
}
