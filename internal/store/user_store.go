package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// FolderRecord mirrors a row in the folders table (Telegram Dialog Filters).
type FolderRecord struct {
	FolderID          int
	Title             string
	Emoticon          string
	Color             int
	FlagsJSON         string
	PinnedSessionIDs  []string
	IncludeSessionIDs []string
	ExcludeSessionIDs []string
	SortOrder         int
	UpdatedAt         int64
}

// FolderFlags holds optional Telegram dialogFilter category flags stored in flags_json.
type FolderFlags struct {
	Contacts        bool `json:"contacts,omitempty"`
	NonContacts     bool `json:"nonContacts,omitempty"`
	Groups          bool `json:"groups,omitempty"`
	Broadcasts      bool `json:"broadcasts,omitempty"`
	Bots            bool `json:"bots,omitempty"`
	ExcludeMuted    bool `json:"excludeMuted,omitempty"`
	ExcludeRead     bool `json:"excludeRead,omitempty"`
	ExcludeArchived bool `json:"excludeArchived,omitempty"`
}

// PeerAccessRecord mirrors a row in peer_access_hashes.
type PeerAccessRecord struct {
	PeerKind     string
	TGID         int64
	AccessHash   int64
	MinOnly      bool
	UsernameNorm string
	Phone        string
	UpdatedAt    int64
}

// MessageEstimateRow aggregates visible messages in a time bucket.
type MessageEstimateRow struct {
	BucketStartMS int64
	MsgType       string
	Count         int64
	TextBytes     int64
}

// ReplaceFolders atomically replaces the folders table with the provided list.
func (s *Store) ReplaceFolders(ctx context.Context, folders []FolderRecord) error {
	now := time.Now().UnixMilli()
	return s.WithTx(ctx, func(txCtx context.Context) error {
		q := s.w(txCtx)
		if _, err := q.ExecContext(txCtx, `DELETE FROM folders`); err != nil {
			return err
		}
		for i, f := range folders {
			if f.FlagsJSON == "" {
				f.FlagsJSON = "{}"
			}
			pinnedRaw, err := json.Marshal(nonNilStrings(f.PinnedSessionIDs))
			if err != nil {
				return err
			}
			includeRaw, err := json.Marshal(nonNilStrings(f.IncludeSessionIDs))
			if err != nil {
				return err
			}
			excludeRaw, err := json.Marshal(nonNilStrings(f.ExcludeSessionIDs))
			if err != nil {
				return err
			}
			sortOrder := f.SortOrder
			if sortOrder == 0 {
				sortOrder = i
			}
			upd := f.UpdatedAt
			if upd == 0 {
				upd = now
			}
			if _, err := q.ExecContext(txCtx, `
				INSERT INTO folders (
					folder_id, title, emoticon, color, flags_json,
					pinned_peers_json, include_peers_json, exclude_peers_json,
					sort_order, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`,
				f.FolderID, f.Title, f.Emoticon, f.Color, f.FlagsJSON,
				string(pinnedRaw), string(includeRaw), string(excludeRaw),
				sortOrder, upd,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListFolders returns all dialog folders ordered by sort_order ASC, folder_id ASC.
func (s *Store) ListFolders(ctx context.Context) ([]FolderRecord, error) {
	rows, err := s.r(ctx).QueryContext(ctx, `
		SELECT folder_id, title, emoticon, color, flags_json,
		       pinned_peers_json, include_peers_json, exclude_peers_json,
		       sort_order, updated_at
		FROM folders
		ORDER BY sort_order ASC, folder_id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []FolderRecord
	for rows.Next() {
		rec, err := scanFolderRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetFolder retrieves a single folder by folder_id.
func (s *Store) GetFolder(ctx context.Context, folderID int) (FolderRecord, bool, error) {
	row := s.r(ctx).QueryRowContext(ctx, `
		SELECT folder_id, title, emoticon, color, flags_json,
		       pinned_peers_json, include_peers_json, exclude_peers_json,
		       sort_order, updated_at
		FROM folders
		WHERE folder_id = ?
	`, folderID)
	rec, err := scanFolderRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return FolderRecord{}, false, nil
	}
	if err != nil {
		return FolderRecord{}, false, err
	}
	return rec, true, nil
}

func scanFolderRow(r rowScanner) (FolderRecord, error) {
	var f FolderRecord
	var pinnedRaw, includeRaw, excludeRaw string
	if err := r.Scan(
		&f.FolderID, &f.Title, &f.Emoticon, &f.Color, &f.FlagsJSON,
		&pinnedRaw, &includeRaw, &excludeRaw,
		&f.SortOrder, &f.UpdatedAt,
	); err != nil {
		return FolderRecord{}, err
	}
	_ = json.Unmarshal([]byte(pinnedRaw), &f.PinnedSessionIDs)
	_ = json.Unmarshal([]byte(includeRaw), &f.IncludeSessionIDs)
	_ = json.Unmarshal([]byte(excludeRaw), &f.ExcludeSessionIDs)
	f.PinnedSessionIDs = nonNilStrings(f.PinnedSessionIDs)
	f.IncludeSessionIDs = nonNilStrings(f.IncludeSessionIDs)
	f.ExcludeSessionIDs = nonNilStrings(f.ExcludeSessionIDs)
	return f, nil
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// ListContacts returns all users eligible for the external Contact directory:
// address-book contacts (is_contact = 1) OR active (non-deleted) joined private/bot DM peers (SPEC §4.2 M7).
func (s *Store) ListContacts(ctx context.Context) ([]UserRecord, error) {
	rows, err := s.r(ctx).QueryContext(ctx, `
		SELECT u.user_id, u.is_bot, u.is_contact, u.is_mutual_contact, u.is_deleted,
		       u.username, u.usernames_json, u.first_name, u.last_name, u.phone, u.bio, u.avatar_file_id,
		       u.bot_chat_history, u.bot_nochats, u.is_blocked, u.profile_synced_at, u.updated_at
		FROM users u
		WHERE u.is_contact = 1
		   OR (
		       u.is_deleted = 0
		       AND EXISTS (
		           SELECT 1 FROM conversations c
		           WHERE c.peer_user_id = u.user_id AND c.chat_type IN ('private', 'bot') AND c.membership = 'joined'
		       )
		   )
		ORDER BY u.user_id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []UserRecord
	for rows.Next() {
		u, scanErr := scanUserRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ListGroups returns all joined group, supergroup, and channel conversations ordered by session_id ASC (SPEC v2 §2.3).
func (s *Store) ListGroups(ctx context.Context) ([]ConversationRecord, error) {
	rows, err := s.r(ctx).QueryContext(ctx, `
		SELECT `+conversationSelectCols+`
		`+conversationFromJoin+`
		WHERE c.chat_type IN ('group', 'supergroup', 'channel') AND c.membership = 'joined'
		ORDER BY c.session_id ASC
	`)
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

// ListGroupMembers returns stored members for a group session ordered by user_id ASC.
func (s *Store) ListGroupMembers(ctx context.Context, sessionID string) ([]GroupMemberRecord, error) {
	rows, err := s.r(ctx).QueryContext(ctx, `
		SELECT session_id, user_id, role, custom_title, joined_at
		FROM group_members
		WHERE session_id = ?
		ORDER BY user_id ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []GroupMemberRecord
	for rows.Next() {
		var m GroupMemberRecord
		if err := rows.Scan(&m.SessionID, &m.UserID, &m.Role, &m.CustomTitle, &m.JoinedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// UpsertConversationMetadata inserts a new conversation or updates ONLY metadata fields on conflict,
// preserving existing read_inbox/unread state (authoritative updates flow through applyServerDialogReadState),
// profile-dedicated columns (SPEC v2 §2.4), topics_synced_at, and membership (Opus R3 #1 & #2).
// Increments directory_seq only when external directory visibility or projection changes.
func (s *Store) UpsertConversationMetadata(ctx context.Context, c ConversationRecord) (seqChanged bool, err error) {
	if c.SessionID == "" || c.ChatType == "" {
		return false, fmt.Errorf("store: invalid conversation (%q, %q)", c.SessionID, c.ChatType)
	}
	if c.UpdatedAt == 0 {
		c.UpdatedAt = time.Now().UnixMilli()
	}

	var changed bool
	err = s.WithTx(ctx, func(txCtx context.Context) error {
		tx := txFromContext(txCtx)

		var prev ConversationRecord
		var prevUsernamesJSON string
		var membersPartial, canPost, isForum int
		scanErr := tx.QueryRowContext(txCtx, `
			SELECT chat_type, peer_user_id, title, username, usernames_json, membership, avatar_file_id, description,
			       owner_id, member_count, members_partial, can_post, is_forum,
			       linked_discussion_session_id, migrated_to_session_id
			FROM conversations WHERE session_id = ?
		`, c.SessionID).Scan(
			&prev.ChatType, &prev.PeerUserID, &prev.Title, &prev.Username, &prevUsernamesJSON, &prev.Membership,
			&prev.AvatarFileID, &prev.Description,
			&prev.OwnerID, &prev.MemberCount, &membersPartial, &canPost, &isForum,
			&prev.LinkedDiscussionSessionID, &prev.MigratedToSessionID,
		)
		var existed bool
		switch {
		case errors.Is(scanErr, sql.ErrNoRows):
			existed = false
		case scanErr != nil:
			return scanErr
		default:
			existed = true
			prev.Usernames = unmarshalUsernamesJSON(prevUsernamesJSON)
			prev.MembersPartial = membersPartial != 0
			prev.CanPost = canPost != 0
			prev.IsForum = isForum != 0
		}

		usernamesJSON := marshalUsernamesJSON(c.Usernames)

		if _, execErr := tx.ExecContext(txCtx, `
			INSERT INTO conversations (
				session_id, chat_type, tg_id, peer_user_id, title, username, usernames_json, membership, avatar_file_id,
				description, owner_id, member_count, members_partial, can_post, can_pin_messages, can_delete_messages, is_forum,
				linked_discussion_session_id, migrated_to_session_id,
				folder_archive, pinned, pinned_order, muted, mute_until,
				pinned_msg_id, online_count, invite_link, boost_level, profile_synced_at,
				unread_count, unread_mentions_count,
				read_inbox_max_id, read_outbox_max_id, last_msg_id, last_msg_time_ms, last_msg_preview,
				meta_synced_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, COALESCE(NULLIF(?, ''), 'joined'), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(session_id) DO UPDATE SET
				chat_type = excluded.chat_type,
				tg_id = excluded.tg_id,
				peer_user_id = excluded.peer_user_id,
				title = excluded.title,
				username = excluded.username,
				usernames_json = CASE WHEN excluded.usernames_json != '' AND excluded.usernames_json != '[]' THEN excluded.usernames_json ELSE conversations.usernames_json END,
				membership = CASE WHEN ? != '' THEN ? ELSE conversations.membership END,
				avatar_file_id = CASE WHEN excluded.avatar_file_id != '' THEN excluded.avatar_file_id ELSE conversations.avatar_file_id END,
				description = CASE WHEN excluded.description != '' THEN excluded.description ELSE conversations.description END,
				owner_id = CASE WHEN excluded.owner_id != '' THEN excluded.owner_id ELSE conversations.owner_id END,
				member_count = CASE WHEN excluded.member_count > 0 OR excluded.members_partial != 0 THEN excluded.member_count ELSE conversations.member_count END,
				members_partial = CASE WHEN excluded.member_count > 0 OR excluded.members_partial != 0 THEN excluded.members_partial ELSE conversations.members_partial END,
				can_post = excluded.can_post,
				can_pin_messages = excluded.can_pin_messages,
				can_delete_messages = excluded.can_delete_messages,
				is_forum = excluded.is_forum,
				linked_discussion_session_id = CASE WHEN excluded.linked_discussion_session_id != '' THEN excluded.linked_discussion_session_id ELSE conversations.linked_discussion_session_id END,
				migrated_to_session_id = CASE WHEN excluded.migrated_to_session_id != '' THEN excluded.migrated_to_session_id ELSE conversations.migrated_to_session_id END,
				folder_archive = excluded.folder_archive,
				pinned = excluded.pinned,
				pinned_order = excluded.pinned_order,
				muted = excluded.muted,
				mute_until = excluded.mute_until,
				read_outbox_max_id = MAX(conversations.read_outbox_max_id, excluded.read_outbox_max_id),
				meta_synced_at = CASE WHEN excluded.meta_synced_at > 0 THEN excluded.meta_synced_at ELSE conversations.meta_synced_at END,
				updated_at = excluded.updated_at
		`,
			c.SessionID, c.ChatType, c.TGID, c.PeerUserID, c.Title, c.Username, usernamesJSON, c.Membership, c.AvatarFileID,
			c.Description, c.OwnerID, c.MemberCount, boolToInt(c.MembersPartial), boolToInt(c.CanPost), boolToInt(c.CanPinMessages), boolToInt(c.CanDeleteMessages), boolToInt(c.IsForum),
			c.LinkedDiscussionSessionID, c.MigratedToSessionID,
			boolToInt(c.FolderArchive), boolToInt(c.Pinned), c.PinnedOrder, boolToInt(c.Muted), c.MuteUntil,
			c.PinnedMsgID, c.OnlineCount, c.InviteLink, c.BoostLevel, c.ProfileSyncedAt,
			c.UnreadCount, c.UnreadMentionsCount,
			c.ReadInboxMaxID, c.ReadOutboxMaxID, c.LastMsgID, c.LastMsgTimeMS, c.LastMsgPreview,
			c.MetaSyncedAt, c.UpdatedAt,
			c.Membership, c.Membership,
		); execErr != nil {
			return execErr
		}

		effective := c
		if existed {
			if effective.AvatarFileID == "" {
				effective.AvatarFileID = prev.AvatarFileID
			}
			if effective.MemberCount == 0 && !effective.MembersPartial {
				effective.MemberCount = prev.MemberCount
				effective.MembersPartial = prev.MembersPartial
			}
			if effective.Description == "" {
				effective.Description = prev.Description
			}
			if len(effective.Usernames) == 0 {
				effective.Usernames = prev.Usernames
			}
			if effective.OwnerID == "" {
				effective.OwnerID = prev.OwnerID
			}
			if effective.LinkedDiscussionSessionID == "" {
				effective.LinkedDiscussionSessionID = prev.LinkedDiscussionSessionID
			}
			if effective.MigratedToSessionID == "" {
				effective.MigratedToSessionID = prev.MigratedToSessionID
			}
			if effective.Membership == "" {
				effective.Membership = prev.Membership
			}
		} else if effective.Membership == "" {
			effective.Membership = "joined"
		}

		wasInDirectory := existed && normalizeMembership(prev.Membership) == "joined"
		nowInDirectory := normalizeMembership(effective.Membership) == "joined"
		switch {
		case !wasInDirectory && !nowInDirectory:
			changed = false
		case wasInDirectory != nowInDirectory:
			changed = true
		default:
			changed = prev.directoryProjection() != effective.directoryProjection()
		}
		if changed {
			if _, seqErr := incrementDirectorySeqTx(txCtx, tx); seqErr != nil {
				return seqErr
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// UpdateConversationMemberSummary updates ONLY member_count, members_partial, and updated_at
// for an existing conversation, leaving unread counts, pins, mutes, and titles untouched (M3).
func (s *Store) UpdateConversationMemberSummary(ctx context.Context, sessionID string, memberCount int, membersPartial bool, updatedAt int64) (seqChanged bool, err error) {
	if updatedAt <= 0 {
		updatedAt = time.Now().UnixMilli()
	}
	var changed bool
	err = s.WithTx(ctx, func(txCtx context.Context) error {
		prev, existed, gErr := s.GetConversation(txCtx, sessionID)
		if gErr != nil {
			return gErr
		}
		if !existed {
			return nil
		}
		nextCount := prev.MemberCount
		if memberCount > 0 {
			nextCount = memberCount
		}
		nextPartial := membersPartial
		if prev.MemberCount == nextCount && prev.MembersPartial == nextPartial {
			return nil
		}
		tx := txFromContext(txCtx)
		if _, execErr := tx.ExecContext(txCtx, `
			UPDATE conversations
			SET member_count = ?, members_partial = ?, updated_at = ?
			WHERE session_id = ?
		`, nextCount, boolToInt(nextPartial), updatedAt, sessionID); execErr != nil {
			return execErr
		}
		next := prev
		next.MemberCount = nextCount
		next.MembersPartial = nextPartial
		if normalizeMembership(prev.Membership) == "joined" && prev.directoryProjection() != next.directoryProjection() {
			changed = true
			if _, seqErr := incrementDirectorySeqTx(txCtx, tx); seqErr != nil {
				return seqErr
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// ReconcileContactFlags clears is_contact (and is_mutual_contact) on any users previously marked
// is_contact = 1 that are absent from activeContactIDs, bumping directory_seq once if any user
// left or changed directory projection (M12 / R2-3). Returns the sorted list of affected user IDs.
func (s *Store) ReconcileContactFlags(ctx context.Context, activeContactIDs []string) (removedIDs []string, err error) {
	active := make(map[string]struct{}, len(activeContactIDs))
	for _, id := range activeContactIDs {
		active[id] = struct{}{}
	}
	err = s.WithTx(ctx, func(txCtx context.Context) error {
		tx := txFromContext(txCtx)
		rows, qErr := tx.QueryContext(txCtx, `SELECT user_id FROM users WHERE is_contact = 1 ORDER BY user_id ASC`)
		if qErr != nil {
			return qErr
		}
		var stale []string
		for rows.Next() {
			var uid string
			if scanErr := rows.Scan(&uid); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			if _, keep := active[uid]; !keep {
				stale = append(stale, uid)
			}
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		if cErr := rows.Close(); cErr != nil {
			return cErr
		}
		if len(stale) == 0 {
			return nil
		}
		now := time.Now().UnixMilli()
		for _, uid := range stale {
			if _, execErr := tx.ExecContext(txCtx, `
				UPDATE users
				SET is_contact = 0, is_mutual_contact = 0, updated_at = ?
				WHERE user_id = ?
			`, now, uid); execErr != nil {
				return execErr
			}
		}
		removedIDs = stale
		if _, seqErr := incrementDirectorySeqTx(txCtx, tx); seqErr != nil {
			return seqErr
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return removedIDs, nil
}

// ListUserContactFlags returns a map of user_id -> is_contact for all stored users (M16).
func (s *Store) ListUserContactFlags(ctx context.Context) (map[string]bool, error) {
	rows, err := s.r(ctx).QueryContext(ctx, `SELECT user_id, is_contact FROM users`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]bool)
	for rows.Next() {
		var uid string
		var isContact int
		if err := rows.Scan(&uid, &isContact); err != nil {
			return nil, err
		}
		out[uid] = isContact != 0
	}
	return out, rows.Err()
}

// IncrementConversationUnread increments unread_count by 1 (and unread_mentions_count by 1 when isMention is true).
func (s *Store) IncrementConversationUnread(ctx context.Context, sessionID string, isMention bool) error {
	if sessionID == "" {
		return nil
	}
	now := time.Now().UnixMilli()
	_, err := s.w(ctx).ExecContext(ctx, `
		UPDATE conversations
		SET
			unread_count = unread_count + 1,
			unread_mentions_count = unread_mentions_count + ?,
			updated_at = ?
		WHERE session_id = ?
	`, boolToInt(isMention), now, sessionID)
	return err
}

// MaxStoredTopicMessageID returns the highest visible, non-deleted local msg_id for an internal topic key
// (mapping General "topic:1" -> messages.subsession_id = "").
func (s *Store) MaxStoredTopicMessageID(ctx context.Context, sessionID, internalSubID string) (int64, error) {
	if sessionID == "" || internalSubID == "" {
		return 0, nil
	}
	return s.MaxStoredMessageID(ctx, sessionID, topicMessageSubsessionID(internalSubID))
}

// DeleteNonChannelMessagesAndRefresh uses the partial index idx_messages_nonchannel_msgid
// (WHERE is_channel_box = 0 AND msg_id IN (...)) to soft-delete non-channel messages,
// remove their messages_fts rows by rowid, and synchronously refresh affected conversation
// previews, unread/mention counts, and topic summaries (M3 / M12 / SPEC v2.1 §2.1 R2-3).
func (s *Store) DeleteNonChannelMessagesAndRefresh(ctx context.Context, msgIDs []int64) (deleted []DeletedMessageRef, refreshedTopics []TopicRecord, err error) {
	if len(msgIDs) == 0 {
		return nil, nil, nil
	}
	err = s.WithTx(ctx, func(txCtx context.Context) error {
		q := s.w(txCtx)
		args := make([]any, len(msgIDs))
		for i, id := range msgIDs {
			args[i] = id
		}
		placeholders := make([]string, len(msgIDs))
		for i := range placeholders {
			placeholders[i] = "?"
		}
		query := fmt.Sprintf(
			`SELECT id, session_id, msg_id, subsession_id, is_self, is_mention_self, visible, is_deleted FROM messages WHERE is_channel_box = 0 AND msg_id IN (%s)`,
			strings.Join(placeholders, ","),
		)
		rows, qErr := q.QueryContext(txCtx, query, args...)
		if qErr != nil {
			return qErr
		}
		type candidate struct {
			ref           DeletedMessageRef
			subsessionID  string
			isSelf        bool
			isMentionSelf bool
			wasActive     bool
		}
		var matched []candidate
		affectedSessions := make(map[string]struct{})
		deletedBySession := make(map[string][]deletedSessionMessage)
		affectedTopicsBySession := make(map[string]map[string]struct{})
		for rows.Next() {
			var c candidate
			var isSelf, isMention, vis, del int
			if scanErr := rows.Scan(&c.ref.ID, &c.ref.SessionID, &c.ref.MsgID, &c.subsessionID, &isSelf, &isMention, &vis, &del); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			c.isSelf = isSelf != 0
			c.isMentionSelf = isMention != 0
			c.wasActive = vis != 0 && del == 0
			affectedSessions[c.ref.SessionID] = struct{}{}
			if affectedTopicsBySession[c.ref.SessionID] == nil {
				affectedTopicsBySession[c.ref.SessionID] = make(map[string]struct{})
			}
			affectedTopicsBySession[c.ref.SessionID][c.subsessionID] = struct{}{}
			if c.wasActive {
				deletedBySession[c.ref.SessionID] = append(deletedBySession[c.ref.SessionID], deletedSessionMessage{
					msgID:         c.ref.MsgID,
					subsessionID:  c.subsessionID,
					isSelf:        c.isSelf,
					isMentionSelf: c.isMentionSelf,
				})
			}
			matched = append(matched, c)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			_ = rows.Close()
			return rowsErr
		}
		if closeErr := rows.Close(); closeErr != nil {
			return closeErr
		}
		if len(matched) == 0 {
			return nil
		}

		for _, c := range matched {
			if _, execErr := q.ExecContext(txCtx, `UPDATE messages SET visible = 0, is_deleted = 1 WHERE id = ?`, c.ref.ID); execErr != nil {
				return execErr
			}
			if _, execErr := q.ExecContext(txCtx, `DELETE FROM messages_fts WHERE rowid = ?`, c.ref.ID); execErr != nil {
				return execErr
			}
			if c.wasActive {
				deleted = append(deleted, c.ref)
			}
		}

		now := time.Now().UnixMilli()
		for sessionID := range affectedSessions {
			topics, recErr := refreshConversationAfterDeleteTx(
				txCtx, q, sessionID,
				deletedBySession[sessionID],
				affectedTopicsBySession[sessionID],
				now,
			)
			if recErr != nil {
				return recErr
			}
			refreshedTopics = append(refreshedTopics, topics...)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return deleted, refreshedTopics, nil
}

// EstimateMessages returns per-message (timestamp_ms, msg_type, text_bytes) records within the
// continuous coverage range for message.estimate bucketing.
func (s *Store) EstimateMessages(ctx context.Context, opts MessageListOptions) ([]MessageRecord, error) {
	return s.ListMessages(ctx, opts)
}

// UpsertPeerAccessHash stores or updates a peer access hash with optional normalized username and phone.
// M2: access_hash and min_only are updated atomically ONLY when incoming min_only == 0 && access_hash != 0
// so a zero access_hash can never promote an existing min_only=1 stub or masquerade as a valid non-min hash.
func (s *Store) UpsertPeerAccessHash(ctx context.Context, rec PeerAccessRecord) error {
	if rec.PeerKind == "" || rec.TGID <= 0 {
		return fmt.Errorf("store: invalid peer access key (%q, %d)", rec.PeerKind, rec.TGID)
	}
	if rec.UpdatedAt == 0 {
		rec.UpdatedAt = time.Now().UnixMilli()
	}
	normUser := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(rec.UsernameNorm), "@"))
	phone := strings.TrimSpace(rec.Phone)
	insertMinOnly := rec.MinOnly || rec.AccessHash == 0
	_, err := s.w(ctx).ExecContext(ctx, `
		INSERT INTO peer_access_hashes (peer_kind, tg_id, access_hash, min_only, username_norm, phone, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(peer_kind, tg_id) DO UPDATE SET
			access_hash = CASE
				WHEN excluded.min_only = 0 AND excluded.access_hash != 0 THEN excluded.access_hash
				WHEN peer_access_hashes.access_hash = 0 AND excluded.access_hash != 0 THEN excluded.access_hash
				ELSE peer_access_hashes.access_hash
			END,
			min_only = CASE WHEN excluded.min_only = 0 AND excluded.access_hash != 0 THEN 0 ELSE peer_access_hashes.min_only END,
			username_norm = CASE WHEN excluded.username_norm != '' THEN excluded.username_norm ELSE peer_access_hashes.username_norm END,
			phone = CASE WHEN excluded.phone != '' THEN excluded.phone ELSE peer_access_hashes.phone END,
			updated_at = excluded.updated_at
	`, rec.PeerKind, rec.TGID, rec.AccessHash, boolToInt(insertMinOnly), normUser, phone, rec.UpdatedAt)
	return err
}

// LookupPeerAccessHash looks up a valid non-min, non-zero access hash by (peer_kind, tg_id) (M2).
func (s *Store) LookupPeerAccessHash(ctx context.Context, peerKind string, tgID int64) (int64, bool, error) {
	var hash int64
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT access_hash FROM peer_access_hashes
		WHERE peer_kind = ? AND tg_id = ? AND min_only = 0 AND access_hash != 0
	`, peerKind, tgID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return hash, true, nil
}

// LookupPeerAccessHashAny looks up any non-zero access hash by (peer_kind, tg_id), including
// min_only = 1 rows. Callers MUST restrict min_only = 1 hashes to MTProto avatar/photo downloads
// (InputPeerPhotoFileLocation); write/message operations MUST continue using LookupPeerAccessHash.
func (s *Store) LookupPeerAccessHashAny(ctx context.Context, peerKind string, tgID int64) (hash int64, minOnly bool, ok bool, err error) {
	var minInt int
	err = s.r(ctx).QueryRowContext(ctx, `
		SELECT access_hash, min_only FROM peer_access_hashes
		WHERE peer_kind = ? AND tg_id = ? AND access_hash != 0
	`, peerKind, tgID).Scan(&hash, &minInt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, err
	}
	return hash, minInt != 0, true, nil
}

// FindLatestUserSourceMessage returns the most recent stored group/channel message authored by userID
// for InputPeerUserFromMessage fallback when peer_access_hashes has no hash for that user.
func (s *Store) FindLatestUserSourceMessage(ctx context.Context, userID string) (sessionID string, msgID int64, ok bool, err error) {
	if userID == "" {
		return "", 0, false, nil
	}
	err = s.r(ctx).QueryRowContext(ctx, `
		SELECT session_id, msg_id
		FROM messages
		WHERE sender_id = ? AND session_id != ? AND msg_id > 0 AND is_deleted = 0
		ORDER BY timestamp_ms DESC, msg_id DESC
		LIMIT 1
	`, userID, userID).Scan(&sessionID, &msgID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	return sessionID, msgID, true, nil
}

// LookupPeerByUsername finds a peer by normalized lowercase username.
func (s *Store) LookupPeerByUsername(ctx context.Context, username string) (PeerAccessRecord, bool, error) {
	norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(username), "@"))
	if norm == "" {
		return PeerAccessRecord{}, false, nil
	}
	var rec PeerAccessRecord
	var minOnly int
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT peer_kind, tg_id, access_hash, min_only, username_norm, phone, updated_at
		FROM peer_access_hashes
		WHERE username_norm = ?
		ORDER BY min_only ASC, updated_at DESC
		LIMIT 1
	`, norm).Scan(&rec.PeerKind, &rec.TGID, &rec.AccessHash, &minOnly, &rec.UsernameNorm, &rec.Phone, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PeerAccessRecord{}, false, nil
	}
	if err != nil {
		return PeerAccessRecord{}, false, err
	}
	rec.MinOnly = minOnly != 0
	return rec, true, nil
}

// LookupPeerByPhone finds a peer by phone number.
func (s *Store) LookupPeerByPhone(ctx context.Context, phone string) (PeerAccessRecord, bool, error) {
	clean := strings.TrimSpace(phone)
	if clean == "" {
		return PeerAccessRecord{}, false, nil
	}
	var rec PeerAccessRecord
	var minOnly int
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT peer_kind, tg_id, access_hash, min_only, username_norm, phone, updated_at
		FROM peer_access_hashes
		WHERE phone = ?
		ORDER BY min_only ASC, updated_at DESC
		LIMIT 1
	`, clean).Scan(&rec.PeerKind, &rec.TGID, &rec.AccessHash, &minOnly, &rec.UsernameNorm, &rec.Phone, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PeerAccessRecord{}, false, nil
	}
	if err != nil {
		return PeerAccessRecord{}, false, err
	}
	rec.MinOnly = minOnly != 0
	return rec, true, nil
}
