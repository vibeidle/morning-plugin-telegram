package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// GeneralTopicSubsessionID is the internal topics.subsession_id key used to track a forum's
// General topic (anchor_msg_id = 1) without altering the SQLite schema or leaking "topic:1" externally.
const GeneralTopicSubsessionID = "topic:1"

// topicMessageSubsessionID maps an internal topics.subsession_id key to the corresponding
// messages.subsession_id value ("topic:1" -> "", all other keys unchanged).
func topicMessageSubsessionID(topicKey string) string {
	if topicKey == GeneralTopicSubsessionID {
		return ""
	}
	return topicKey
}

// ExternalTopicSubsessionID maps an internal topics.subsession_id key to the external API
// subsessionID ("topic:1" -> "", all other keys unchanged).
func ExternalTopicSubsessionID(topicKey string) string {
	return topicMessageSubsessionID(topicKey)
}

func marshalUsernamesJSON(usernames []string) string {
	if len(usernames) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(usernames)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func unmarshalUsernamesJSON(raw string) []string {
	if raw == "" || raw == "[]" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil || len(out) == 0 {
		return nil
	}
	return out
}

func normalizeMembership(m string) string {
	switch m {
	case "joined", "left", "preview":
		return m
	default:
		return "joined"
	}
}

// UserRecord mirrors a row in the users table.
// Min is an in-memory flag (from Telegram tg.User.Min) indicating a stripped peer stub whose
// empty/false contact fields MUST NOT overwrite an existing full user row (M12).
type UserRecord struct {
	UserID          string
	Min             bool
	IsBot           bool
	IsContact       bool
	IsMutualContact bool
	IsDeleted       bool
	Username        string
	Usernames       []string
	FirstName       string
	LastName        string
	Phone           string
	Bio             string
	AvatarFileID    string
	BotChatHistory  bool
	BotNoChats      bool
	IsBlocked       bool
	ProfileSyncedAt int64
	UpdatedAt       int64
}

// UserProfilePatch updates dedicated profile columns on an existing user row (SPEC v2 §2.4).
type UserProfilePatch struct {
	UserID          string
	Username        *string
	Usernames       *[]string
	FirstName       *string
	LastName        *string
	Phone           *string
	Bio             *string
	AvatarFileID    *string
	IsContact       *bool
	IsMutualContact *bool
	IsDeleted       *bool
	IsBlocked       *bool
	BotChatHistory  *bool
	BotNoChats      *bool
	ProfileSyncedAt *int64
	UpdatedAt       int64
}

type userProjection struct {
	IsBot           bool
	IsContact       bool
	IsMutualContact bool
	IsDeleted       bool
	Username        string
	UsernamesJSON   string
	FirstName       string
	LastName        string
	Phone           string
	Bio             string
	AvatarFileID    string
}

func (u UserRecord) projection() userProjection {
	return userProjection{
		IsBot:           u.IsBot,
		IsContact:       u.IsContact,
		IsMutualContact: u.IsMutualContact,
		IsDeleted:       u.IsDeleted,
		Username:        u.Username,
		UsernamesJSON:   marshalUsernamesJSON(u.Usernames),
		FirstName:       u.FirstName,
		LastName:        u.LastName,
		Phone:           u.Phone,
		Bio:             u.Bio,
		AvatarFileID:    u.AvatarFileID,
	}
}

// ConversationRecord mirrors a row in the conversations table.
type ConversationRecord struct {
	SessionID                 string
	ChatType                  string
	TGID                      int64
	PeerUserID                string
	Title                     string
	Username                  string
	Usernames                 []string
	Membership                string // "joined" | "left" | "preview" ("" means unspecified on update; defaults to "joined" on insert)
	AvatarFileID              string
	Description               string
	OwnerID                   string
	MemberCount               int
	MembersPartial            bool
	CanPost                   bool
	CanPinMessages            bool
	CanDeleteMessages         bool
	IsForum                   bool
	LinkedDiscussionSessionID string
	MigratedToSessionID       string
	FolderArchive             bool
	Pinned                    bool
	PinnedOrder               int
	Muted                     bool
	MuteUntil                 int64 // Unix seconds; 2147483647 = forever
	PinnedMsgID               int64
	OnlineCount               int
	InviteLink                string
	BoostLevel                int
	ProfileSyncedAt           int64
	UnreadCount               int
	UnreadMentionsCount       int
	ReadInboxMaxID            int64
	ReadOutboxMaxID           int64
	LastMsgID                 int64
	LastMsgTimeMS             int64
	LastMsgPreview            string
	TopicsSyncedAt            int64
	MetaSyncedAt              int64
	UpdatedAt                 int64
	// Transient history summary derived from history_holes + messages (BatchSessionHistorySummary, SPEC v3 §1.2.5 / M9).
	HistoryExhausted    bool
	OldestMessageTimeMS int64
	// Transient peer state joined from users table for private/bot DMs (not stored in conversations).
	PeerIsBlocked bool
	PeerIsDeleted bool
}

// EffectiveMuted computes read-time mute status (SPEC v2 §2.4):
// if mute_until > 0, muted = (mute_until > now.Unix()); otherwise fall back to conversations.muted.
func (c ConversationRecord) EffectiveMuted(now time.Time) bool {
	if c.MuteUntil > 0 {
		return c.MuteUntil > now.Unix()
	}
	return c.Muted
}

// ConversationProfilePatch updates dedicated profile/state columns on an existing conversation row (SPEC v2 §2.4).
type ConversationProfilePatch struct {
	SessionID                 string
	Title                     *string
	Username                  *string
	Usernames                 *[]string
	Membership                *string
	AvatarFileID              *string
	Description               *string
	MemberCount               *int
	MembersPartial            *bool
	CanPost                   *bool
	CanPinMessages            *bool
	CanDeleteMessages         *bool
	IsForum                   *bool
	LinkedDiscussionSessionID *string
	Muted                     *bool
	MuteUntil                 *int64
	PinnedMsgID               *int64
	OnlineCount               *int
	InviteLink                *string
	BoostLevel                *int
	ReadOutboxMaxID           *int64
	ProfileSyncedAt           *int64
	UpdatedAt                 int64
}

// conversationDirectoryProjection captures ONLY external Contact/Group directory fields (M7).
// Volatile session state (last message, unread counts, pinned, archived, muted, mute_until,
// online_count, boost_level, profile_synced_at, pinned_msg_id, invite_link, sync watermarks)
// is intentionally excluded so it never increments directory_seq.
type conversationDirectoryProjection struct {
	ChatType                  string
	PeerUserID                string
	Title                     string
	Username                  string
	UsernamesJSON             string
	AvatarFileID              string
	Description               string
	OwnerID                   string
	MemberCount               int
	MembersPartial            bool
	CanPost                   bool
	IsForum                   bool
	LinkedDiscussionSessionID string
	MigratedToSessionID       string
}

func (c ConversationRecord) directoryProjection() conversationDirectoryProjection {
	if c.ChatType == "private" || c.ChatType == "bot" {
		// For DMs, external contact projection comes from users + existence of DM association.
		return conversationDirectoryProjection{
			ChatType:   c.ChatType,
			PeerUserID: c.PeerUserID,
		}
	}
	return conversationDirectoryProjection{
		ChatType:                  c.ChatType,
		Title:                     c.Title,
		Username:                  c.Username,
		UsernamesJSON:             marshalUsernamesJSON(c.Usernames),
		AvatarFileID:              c.AvatarFileID,
		Description:               c.Description,
		OwnerID:                   c.OwnerID,
		MemberCount:               c.MemberCount,
		MembersPartial:            c.MembersPartial,
		CanPost:                   c.CanPost,
		IsForum:                   c.IsForum,
		LinkedDiscussionSessionID: c.LinkedDiscussionSessionID,
		MigratedToSessionID:       c.MigratedToSessionID,
	}
}

// GroupMemberRecord mirrors a row in group_members.
type GroupMemberRecord struct {
	SessionID   string
	UserID      string
	Role        string
	CustomTitle string
	JoinedAt    int64
}

// TopicRecord mirrors a row in topics (supergroup forum topics only).
type TopicRecord struct {
	SessionID        string
	SubsessionID     string
	AnchorMsgID      int64
	Title            string
	IconColor        int
	IconEmojiID      int64
	Closed           bool
	Pinned           bool
	Hidden           bool
	UnreadCount      int
	ReadInboxMaxID   int64
	ReplyCount       int
	LocalReplyCount  int
	LastReplyMsgID   int64
	LastReplyTimeMS  int64
	LastReplyPreview string
	CreatedAtMS      int64
	UpdatedAt        int64
	// Transient history summary derived from history_holes + messages (BatchTopicHistorySummary, M9).
	HistoryExhausted    bool
	OldestMessageTimeMS int64
}

// DirectorySeq returns the current monotonic directory_seq (initial value 1).
func (s *Store) DirectorySeq(ctx context.Context) (int64, error) {
	var seq int64
	err := s.r(ctx).QueryRowContext(ctx, `SELECT directory_seq FROM directory_meta WHERE id = 1`).Scan(&seq)
	if err != nil {
		return 0, err
	}
	return seq, nil
}

func incrementDirectorySeqTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	now := time.Now().UnixMilli()
	var seq int64
	err := tx.QueryRowContext(ctx, `
		UPDATE directory_meta
		SET directory_seq = directory_seq + 1, updated_at = ?
		WHERE id = 1
		RETURNING directory_seq
	`, now).Scan(&seq)
	return seq, err
}

// UpsertUser writes a user row and increments directory_seq iff the user belongs to the
// external Contact directory (is_contact = 1 or has a joined private/bot DM conversation) and its
// external Contact projection enters, leaves, or changes (SPEC §4.2 M7 & SPEC v2 §2.4).
// Profile-dedicated columns (is_blocked, profile_synced_at) are NEVER overwritten by UpsertUser,
// bio is never cleared to empty, and bot_chat_history/bot_nochats/usernames_json are protected.
func (s *Store) UpsertUser(ctx context.Context, u UserRecord) (seqChanged bool, err error) {
	if u.UserID == "" {
		return false, fmt.Errorf("store: empty user_id")
	}
	if u.UpdatedAt == 0 {
		u.UpdatedAt = time.Now().UnixMilli()
	}

	var changed bool
	err = s.WithTx(ctx, func(txCtx context.Context) error {
		tx := txFromContext(txCtx)

		var prev UserRecord
		var isBot, isContact, isMutual, isDeleted, botChatHistory, botNoChats int
		var prevUsernamesJSON string
		scanErr := tx.QueryRowContext(txCtx, `
		SELECT is_bot, is_contact, is_mutual_contact, is_deleted,
		       username, usernames_json, first_name, last_name, phone, bio, avatar_file_id,
		       bot_chat_history, bot_nochats
		FROM users WHERE user_id = ?
	`, u.UserID).Scan(
			&isBot, &isContact, &isMutual, &isDeleted,
			&prev.Username, &prevUsernamesJSON, &prev.FirstName, &prev.LastName, &prev.Phone, &prev.Bio, &prev.AvatarFileID,
			&botChatHistory, &botNoChats,
		)
		var existed bool
		switch {
		case errors.Is(scanErr, sql.ErrNoRows):
			existed = false
		case scanErr != nil:
			return scanErr
		default:
			existed = true
			prev.IsBot = isBot != 0
			prev.IsContact = isContact != 0
			prev.IsMutualContact = isMutual != 0
			prev.IsDeleted = isDeleted != 0
			prev.Usernames = unmarshalUsernamesJSON(prevUsernamesJSON)
			prev.BotChatHistory = botChatHistory != 0
			prev.BotNoChats = botNoChats != 0
		}

		// M12 / M11: A Telegram min=true stub user MUST NEVER clobber existing contact flags, phone,
		// bot capability flags, usernames_json (even when existing usernames_json is '[]'), or non-empty display fields.
		if u.Min {
			if existed {
				u.IsContact = prev.IsContact
				u.IsMutualContact = prev.IsMutualContact
				u.BotChatHistory = prev.BotChatHistory
				u.BotNoChats = prev.BotNoChats
				u.Usernames = prev.Usernames
				if prev.Phone != "" || u.Phone == "" {
					u.Phone = prev.Phone
				}
				if prev.Bio != "" || u.Bio == "" {
					u.Bio = prev.Bio
				}
				if prev.AvatarFileID != "" || u.AvatarFileID == "" {
					u.AvatarFileID = prev.AvatarFileID
				}
				if prev.Username != "" || u.Username == "" {
					u.Username = prev.Username
				}
				if prev.FirstName != "" || u.FirstName == "" {
					u.FirstName = prev.FirstName
				}
				if prev.LastName != "" || u.LastName == "" {
					u.LastName = prev.LastName
				}
			} else {
				u.Usernames = nil
			}
		}
		// SPEC v2 §2.4: Never clear bio, usernames_json, or lazy avatar ref when incoming omits them.
		if existed && u.Bio == "" && prev.Bio != "" {
			u.Bio = prev.Bio
		}
		if existed && len(u.Usernames) == 0 && len(prev.Usernames) > 0 {
			u.Usernames = prev.Usernames
		}
		if existed && u.AvatarFileID == "" && prev.AvatarFileID != "" {
			u.AvatarFileID = prev.AvatarFileID
		}

		var dmDummy int
		dmErr := tx.QueryRowContext(txCtx, `
		SELECT 1 FROM conversations
		WHERE peer_user_id = ? AND chat_type IN ('private', 'bot') AND membership = 'joined'
		LIMIT 1
	`, u.UserID).Scan(&dmDummy)
		if dmErr != nil && !errors.Is(dmErr, sql.ErrNoRows) {
			return dmErr
		}
		hasDM := dmErr == nil

		usernamesJSON := marshalUsernamesJSON(u.Usernames)

		if _, execErr := tx.ExecContext(txCtx, `
		INSERT INTO users (
			user_id, is_bot, is_contact, is_mutual_contact, is_deleted,
			username, usernames_json, first_name, last_name, phone, bio, avatar_file_id,
			bot_chat_history, bot_nochats, is_blocked, profile_synced_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET
			is_bot = excluded.is_bot,
			is_contact = excluded.is_contact,
			is_mutual_contact = excluded.is_mutual_contact,
			is_deleted = excluded.is_deleted,
			username = excluded.username,
			usernames_json = CASE WHEN excluded.usernames_json != '' AND excluded.usernames_json != '[]' THEN excluded.usernames_json ELSE users.usernames_json END,
			first_name = excluded.first_name,
			last_name = excluded.last_name,
			phone = excluded.phone,
			bio = CASE WHEN excluded.bio != '' THEN excluded.bio ELSE users.bio END,
			avatar_file_id = CASE WHEN excluded.avatar_file_id != '' THEN excluded.avatar_file_id ELSE users.avatar_file_id END,
			bot_chat_history = excluded.bot_chat_history,
			bot_nochats = excluded.bot_nochats,
			updated_at = excluded.updated_at
	`,
			u.UserID,
			boolToInt(u.IsBot),
			boolToInt(u.IsContact),
			boolToInt(u.IsMutualContact),
			boolToInt(u.IsDeleted),
			u.Username,
			usernamesJSON,
			u.FirstName,
			u.LastName,
			u.Phone,
			u.Bio,
			u.AvatarFileID,
			boolToInt(u.BotChatHistory),
			boolToInt(u.BotNoChats),
			boolToInt(u.IsBlocked),
			u.ProfileSyncedAt,
			u.UpdatedAt,
		); execErr != nil {
			return execErr
		}

		wasInDirectory := existed && (prev.IsContact || (!prev.IsDeleted && hasDM))
		nowInDirectory := u.IsContact || (!u.IsDeleted && hasDM)
		switch {
		case !wasInDirectory && !nowInDirectory:
			changed = false
		case wasInDirectory != nowInDirectory:
			changed = true
		default:
			changed = prev.projection() != u.projection()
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

// UpdateUserProfile applies a partial profile update to an existing user row without touching
// unspecified fields, and bumps directory_seq iff the external Contact projection changed (SPEC v2 §2.4).
func (s *Store) UpdateUserProfile(ctx context.Context, patch UserProfilePatch) (seqChanged bool, err error) {
	if patch.UserID == "" {
		return false, fmt.Errorf("store: empty user_id")
	}
	if patch.UpdatedAt == 0 {
		patch.UpdatedAt = time.Now().UnixMilli()
	}

	var changed bool
	err = s.WithTx(ctx, func(txCtx context.Context) error {
		prev, existed, gErr := s.GetUser(txCtx, patch.UserID)
		if gErr != nil {
			return gErr
		}
		if !existed {
			return nil
		}

		next := prev
		next.UpdatedAt = patch.UpdatedAt
		if patch.Username != nil {
			next.Username = *patch.Username
		}
		if patch.Usernames != nil {
			next.Usernames = slices.Clone(*patch.Usernames)
		}
		if patch.FirstName != nil {
			next.FirstName = *patch.FirstName
		}
		if patch.LastName != nil {
			next.LastName = *patch.LastName
		}
		if patch.Phone != nil {
			next.Phone = *patch.Phone
		}
		if patch.Bio != nil {
			next.Bio = *patch.Bio
		}
		if patch.AvatarFileID != nil && *patch.AvatarFileID != "" {
			next.AvatarFileID = *patch.AvatarFileID
		}
		if patch.IsContact != nil {
			next.IsContact = *patch.IsContact
		}
		if patch.IsMutualContact != nil {
			next.IsMutualContact = *patch.IsMutualContact
		}
		if patch.IsDeleted != nil {
			next.IsDeleted = *patch.IsDeleted
		}
		if patch.IsBlocked != nil {
			next.IsBlocked = *patch.IsBlocked
		}
		if patch.BotChatHistory != nil {
			next.BotChatHistory = *patch.BotChatHistory
		}
		if patch.BotNoChats != nil {
			next.BotNoChats = *patch.BotNoChats
		}
		if patch.ProfileSyncedAt != nil {
			next.ProfileSyncedAt = *patch.ProfileSyncedAt
		}

		tx := txFromContext(txCtx)
		var dmDummy int
		dmErr := tx.QueryRowContext(txCtx, `
			SELECT 1 FROM conversations
			WHERE peer_user_id = ? AND chat_type IN ('private', 'bot') AND membership = 'joined'
			LIMIT 1
		`, patch.UserID).Scan(&dmDummy)
		if dmErr != nil && !errors.Is(dmErr, sql.ErrNoRows) {
			return dmErr
		}
		hasDM := dmErr == nil

		if _, execErr := tx.ExecContext(txCtx, `
			UPDATE users SET
				is_contact = ?,
				is_mutual_contact = ?,
				is_deleted = ?,
				username = ?,
				usernames_json = ?,
				first_name = ?,
				last_name = ?,
				phone = ?,
				bio = ?,
				avatar_file_id = ?,
				bot_chat_history = ?,
				bot_nochats = ?,
				is_blocked = ?,
				profile_synced_at = ?,
				updated_at = ?
			WHERE user_id = ?
		`,
			boolToInt(next.IsContact),
			boolToInt(next.IsMutualContact),
			boolToInt(next.IsDeleted),
			next.Username,
			marshalUsernamesJSON(next.Usernames),
			next.FirstName,
			next.LastName,
			next.Phone,
			next.Bio,
			next.AvatarFileID,
			boolToInt(next.BotChatHistory),
			boolToInt(next.BotNoChats),
			boolToInt(next.IsBlocked),
			next.ProfileSyncedAt,
			next.UpdatedAt,
			patch.UserID,
		); execErr != nil {
			return execErr
		}

		wasInDirectory := prev.IsContact || (!prev.IsDeleted && hasDM)
		nowInDirectory := next.IsContact || (!next.IsDeleted && hasDM)
		switch {
		case !wasInDirectory && !nowInDirectory:
			changed = false
		case wasInDirectory != nowInDirectory:
			changed = true
		default:
			changed = prev.projection() != next.projection()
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

// UpsertConversation writes a conversation row and increments directory_seq ONLY when
// external Contact/Group directory visibility or projection fields change (SPEC v2 §2.3, §2.4, Opus R3 #1 & #2).
// CRITICAL (Opus R3 #1): c.Membership is NEVER mutated before SQL; empty membership defaults to
// 'joined' ONLY on INSERT via COALESCE(NULLIF(?, ”), 'joined'), while ON CONFLICT preserves
// conversations.membership unless the caller explicitly passed a non-empty c.Membership.
func (s *Store) UpsertConversation(ctx context.Context, c ConversationRecord) (seqChanged bool, err error) {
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
			owner_id = excluded.owner_id,
			member_count = excluded.member_count,
			members_partial = excluded.members_partial,
			can_post = excluded.can_post,
			can_pin_messages = excluded.can_pin_messages,
			can_delete_messages = excluded.can_delete_messages,
			is_forum = excluded.is_forum,
			linked_discussion_session_id = excluded.linked_discussion_session_id,
			migrated_to_session_id = excluded.migrated_to_session_id,
			folder_archive = excluded.folder_archive,
			pinned = excluded.pinned,
			pinned_order = excluded.pinned_order,
			muted = excluded.muted,
			mute_until = excluded.mute_until,
			read_outbox_max_id = MAX(conversations.read_outbox_max_id, excluded.read_outbox_max_id),
			last_msg_id = MAX(conversations.last_msg_id, excluded.last_msg_id),
			last_msg_time_ms = CASE
				WHEN excluded.last_msg_id > conversations.last_msg_id THEN excluded.last_msg_time_ms
				WHEN excluded.last_msg_id = conversations.last_msg_id AND excluded.last_msg_time_ms > 0 THEN excluded.last_msg_time_ms
				ELSE conversations.last_msg_time_ms
			END,
			last_msg_preview = CASE
				WHEN excluded.last_msg_id > conversations.last_msg_id THEN excluded.last_msg_preview
				WHEN excluded.last_msg_id = conversations.last_msg_id AND excluded.last_msg_preview != '' THEN excluded.last_msg_preview
				ELSE conversations.last_msg_preview
			END,
			meta_synced_at = excluded.meta_synced_at,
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
			if effective.Description == "" {
				effective.Description = prev.Description
			}
			if len(effective.Usernames) == 0 {
				effective.Usernames = prev.Usernames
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

// UpdateConversationProfile applies a partial profile/state update to an existing conversation row
// without clobbering unspecified fields, bumping directory_seq only on visibility or directory projection changes.
func (s *Store) UpdateConversationProfile(ctx context.Context, patch ConversationProfilePatch) (seqChanged bool, err error) {
	if patch.SessionID == "" {
		return false, fmt.Errorf("store: empty session_id")
	}
	if patch.UpdatedAt == 0 {
		patch.UpdatedAt = time.Now().UnixMilli()
	}

	var changed bool
	err = s.WithTx(ctx, func(txCtx context.Context) error {
		prev, existed, gErr := s.GetConversation(txCtx, patch.SessionID)
		if gErr != nil {
			return gErr
		}
		if !existed {
			return nil
		}

		next := prev
		next.UpdatedAt = patch.UpdatedAt
		if patch.Title != nil {
			next.Title = *patch.Title
		}
		if patch.Username != nil {
			next.Username = *patch.Username
		}
		if patch.Usernames != nil {
			next.Usernames = slices.Clone(*patch.Usernames)
		}
		if patch.Membership != nil && *patch.Membership != "" {
			next.Membership = *patch.Membership
		}
		if patch.AvatarFileID != nil && *patch.AvatarFileID != "" {
			next.AvatarFileID = *patch.AvatarFileID
		}
		if patch.Description != nil {
			next.Description = *patch.Description
		}
		if patch.MemberCount != nil {
			next.MemberCount = *patch.MemberCount
		}
		if patch.MembersPartial != nil {
			next.MembersPartial = *patch.MembersPartial
		}
		if patch.CanPost != nil {
			next.CanPost = *patch.CanPost
		}
		if patch.CanPinMessages != nil {
			next.CanPinMessages = *patch.CanPinMessages
		}
		if patch.CanDeleteMessages != nil {
			next.CanDeleteMessages = *patch.CanDeleteMessages
		}
		if patch.IsForum != nil {
			next.IsForum = *patch.IsForum
		}
		if patch.LinkedDiscussionSessionID != nil {
			next.LinkedDiscussionSessionID = *patch.LinkedDiscussionSessionID
		}
		if patch.Muted != nil {
			next.Muted = *patch.Muted
		}
		if patch.MuteUntil != nil {
			next.MuteUntil = *patch.MuteUntil
		}
		if patch.PinnedMsgID != nil {
			next.PinnedMsgID = *patch.PinnedMsgID
		}
		if patch.OnlineCount != nil {
			next.OnlineCount = *patch.OnlineCount
		}
		if patch.InviteLink != nil {
			next.InviteLink = *patch.InviteLink
		}
		if patch.BoostLevel != nil {
			next.BoostLevel = *patch.BoostLevel
		}
		if patch.ReadOutboxMaxID != nil && *patch.ReadOutboxMaxID > next.ReadOutboxMaxID {
			next.ReadOutboxMaxID = *patch.ReadOutboxMaxID
		}
		if patch.ProfileSyncedAt != nil {
			next.ProfileSyncedAt = *patch.ProfileSyncedAt
		}

		tx := txFromContext(txCtx)
		if _, execErr := tx.ExecContext(txCtx, `
			UPDATE conversations SET
				title = ?,
				username = ?,
				usernames_json = ?,
				membership = ?,
				avatar_file_id = ?,
				description = ?,
				member_count = ?,
				members_partial = ?,
				can_post = ?,
				can_pin_messages = ?,
				can_delete_messages = ?,
				is_forum = ?,
				linked_discussion_session_id = ?,
				muted = ?,
				mute_until = ?,
				pinned_msg_id = ?,
				online_count = ?,
				invite_link = ?,
				boost_level = ?,
				read_outbox_max_id = ?,
				profile_synced_at = ?,
				updated_at = ?
			WHERE session_id = ?
		`,
			next.Title,
			next.Username,
			marshalUsernamesJSON(next.Usernames),
			normalizeMembership(next.Membership),
			next.AvatarFileID,
			next.Description,
			next.MemberCount,
			boolToInt(next.MembersPartial),
			boolToInt(next.CanPost),
			boolToInt(next.CanPinMessages),
			boolToInt(next.CanDeleteMessages),
			boolToInt(next.IsForum),
			next.LinkedDiscussionSessionID,
			boolToInt(next.Muted),
			next.MuteUntil,
			next.PinnedMsgID,
			next.OnlineCount,
			next.InviteLink,
			next.BoostLevel,
			next.ReadOutboxMaxID,
			next.ProfileSyncedAt,
			next.UpdatedAt,
			patch.SessionID,
		); execErr != nil {
			return execErr
		}

		wasInDirectory := normalizeMembership(prev.Membership) == "joined"
		nowInDirectory := normalizeMembership(next.Membership) == "joined"
		switch {
		case !wasInDirectory && !nowInDirectory:
			changed = false
		case wasInDirectory != nowInDirectory:
			changed = true
		default:
			changed = prev.directoryProjection() != next.directoryProjection()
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

// ReplaceGroupMembers replaces the local member roster of sessionID and increments directory_seq
// ONLY when the externally exported Group.Members projection changes (SPEC §4.2 M7: only groups with
// members_partial == 0 && len(members) == member_count export Members; partial/incomplete groups export empty Members).
func (s *Store) ReplaceGroupMembers(ctx context.Context, sessionID string, members []GroupMemberRecord) (seqChanged bool, err error) {
	if sessionID == "" {
		return false, fmt.Errorf("store: empty session_id")
	}

	var changed bool
	err = s.WithTx(ctx, func(txCtx context.Context) error {
		tx := txFromContext(txCtx)

		var memberCount, membersPartialInt int
		var membership string
		convErr := tx.QueryRowContext(txCtx, `
			SELECT member_count, members_partial, membership FROM conversations WHERE session_id = ?
		`, sessionID).Scan(&memberCount, &membersPartialInt, &membership)
		if convErr != nil && !errors.Is(convErr, sql.ErrNoRows) {
			return convErr
		}
		convExists := convErr == nil && normalizeMembership(membership) == "joined"
		membersPartial := membersPartialInt != 0

		rows, qErr := tx.QueryContext(txCtx, `
			SELECT user_id, role, custom_title, joined_at
			FROM group_members WHERE session_id = ?
			ORDER BY user_id ASC
		`, sessionID)
		if qErr != nil {
			return qErr
		}
		var prev []GroupMemberRecord
		for rows.Next() {
			var m GroupMemberRecord
			m.SessionID = sessionID
			if scanErr := rows.Scan(&m.UserID, &m.Role, &m.CustomTitle, &m.JoinedAt); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			prev = append(prev, m)
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		if cErr := rows.Close(); cErr != nil {
			return cErr
		}

		next := make([]GroupMemberRecord, len(members))
		for i, m := range members {
			m.SessionID = sessionID
			if m.Role == "" {
				m.Role = "member"
			}
			next[i] = m
		}
		slices.SortFunc(next, func(a, b GroupMemberRecord) int {
			return strings.Compare(a.UserID, b.UserID)
		})

		if !slices.Equal(prev, next) {
			if _, execErr := tx.ExecContext(txCtx, `DELETE FROM group_members WHERE session_id = ?`, sessionID); execErr != nil {
				return execErr
			}
			for _, m := range next {
				if _, execErr := tx.ExecContext(txCtx, `
					INSERT INTO group_members (session_id, user_id, role, custom_title, joined_at)
					VALUES (?, ?, ?, ?, ?)
				`, sessionID, m.UserID, m.Role, m.CustomTitle, m.JoinedAt); execErr != nil {
					return execErr
				}
			}
		}

		var prevExported, nextExported []GroupMemberRecord
		if convExists && !membersPartial {
			if len(prev) == memberCount {
				prevExported = prev
			}
			if len(next) == memberCount {
				nextExported = next
			}
		}

		changed = !slices.Equal(prevExported, nextExported)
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

// UpsertTopic inserts or updates a supergroup forum topic's structural metadata,
// preserving existing read_inbox_max_id / unread_count on conflict (authoritative read state
// updates flow through SetTopicReadTx / SetTopicReadAndLastReplyTx, SPEC v3 §1.3).
func (s *Store) UpsertTopic(ctx context.Context, t TopicRecord) error {
	if t.SessionID == "" || t.SubsessionID == "" {
		return fmt.Errorf("store: invalid topic key (%q, %q)", t.SessionID, t.SubsessionID)
	}
	if t.UpdatedAt == 0 {
		t.UpdatedAt = time.Now().UnixMilli()
	}
	if t.UnreadCount > t.ReplyCount {
		t.ReplyCount = t.UnreadCount
	}
	if t.AnchorMsgID > 0 && t.LastReplyMsgID > t.AnchorMsgID && t.ReplyCount < 1 {
		t.ReplyCount = 1
	}
	_, err := s.w(ctx).ExecContext(ctx, `
		INSERT INTO topics (
			session_id, subsession_id, anchor_msg_id, title, icon_color, icon_emoji_id,
			closed, pinned, hidden, unread_count, read_inbox_max_id, reply_count, local_reply_count,
			last_reply_msg_id, last_reply_time_ms, last_reply_preview, created_at_ms,
			updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, subsession_id) DO UPDATE SET
			anchor_msg_id = CASE WHEN excluded.anchor_msg_id > 0 THEN excluded.anchor_msg_id ELSE topics.anchor_msg_id END,
			title = CASE WHEN excluded.title != '' THEN excluded.title ELSE topics.title END,
			icon_color = excluded.icon_color,
			icon_emoji_id = excluded.icon_emoji_id,
			closed = excluded.closed,
			pinned = excluded.pinned,
			hidden = excluded.hidden,
			read_inbox_max_id = MAX(topics.read_inbox_max_id, excluded.read_inbox_max_id),
			local_reply_count = MAX(topics.local_reply_count, excluded.local_reply_count),
			reply_count = MAX(
				topics.reply_count,
				topics.local_reply_count,
				excluded.reply_count,
				CASE WHEN MAX(topics.last_reply_msg_id, excluded.last_reply_msg_id) > CASE WHEN excluded.anchor_msg_id > 0 THEN excluded.anchor_msg_id ELSE topics.anchor_msg_id END
				      AND CASE WHEN excluded.anchor_msg_id > 0 THEN excluded.anchor_msg_id ELSE topics.anchor_msg_id END > 0
				     THEN 1 ELSE 0 END
			),
			last_reply_msg_id = MAX(topics.last_reply_msg_id, excluded.last_reply_msg_id),
			last_reply_time_ms = CASE
				WHEN excluded.last_reply_msg_id > topics.last_reply_msg_id THEN excluded.last_reply_time_ms
				WHEN excluded.last_reply_msg_id = topics.last_reply_msg_id AND excluded.last_reply_time_ms > 0 THEN excluded.last_reply_time_ms
				ELSE topics.last_reply_time_ms
			END,
			last_reply_preview = CASE
				WHEN excluded.last_reply_msg_id > topics.last_reply_msg_id THEN excluded.last_reply_preview
				WHEN excluded.last_reply_msg_id = topics.last_reply_msg_id AND excluded.last_reply_preview != '' THEN excluded.last_reply_preview
				ELSE topics.last_reply_preview
			END,
			created_at_ms = CASE WHEN excluded.created_at_ms > 0 THEN excluded.created_at_ms ELSE topics.created_at_ms END,
			updated_at = excluded.updated_at
	`,
		t.SessionID, t.SubsessionID, t.AnchorMsgID, t.Title, t.IconColor, t.IconEmojiID,
		boolToInt(t.Closed), boolToInt(t.Pinned), boolToInt(t.Hidden), t.UnreadCount, t.ReadInboxMaxID, t.ReplyCount, t.LocalReplyCount,
		t.LastReplyMsgID, t.LastReplyTimeMS, t.LastReplyPreview, t.CreatedAtMS,
		t.UpdatedAt,
	)
	return err
}

// ListTopics lists forum topics for sessionID ordered by pinned DESC, last_reply_time_ms DESC.
func (s *Store) ListTopics(ctx context.Context, sessionID string, limit int) ([]TopicRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.r(ctx).QueryContext(ctx, `
		SELECT session_id, subsession_id, anchor_msg_id, title, icon_color, icon_emoji_id,
		       closed, pinned, hidden, unread_count, read_inbox_max_id, reply_count, local_reply_count,
		       last_reply_msg_id, last_reply_time_ms, last_reply_preview, created_at_ms,
		       updated_at
		FROM topics
		WHERE session_id = ?
		ORDER BY pinned DESC, last_reply_time_ms DESC, anchor_msg_id DESC
		LIMIT ?
	`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []TopicRecord
	for rows.Next() {
		var t TopicRecord
		var closed, pinned, hidden int
		if err := rows.Scan(
			&t.SessionID, &t.SubsessionID, &t.AnchorMsgID, &t.Title, &t.IconColor, &t.IconEmojiID,
			&closed, &pinned, &hidden, &t.UnreadCount, &t.ReadInboxMaxID, &t.ReplyCount, &t.LocalReplyCount,
			&t.LastReplyMsgID, &t.LastReplyTimeMS, &t.LastReplyPreview, &t.CreatedAtMS,
			&t.UpdatedAt,
		); err != nil {
			return nil, err
		}
		t.Closed = closed != 0
		t.Pinned = pinned != 0
		t.Hidden = hidden != 0
		out = append(out, t)
	}
	return out, rows.Err()
}

// ResetKeepBinding clears all local messages, conversations, topics, users, media metadata,
// folders, history holes, and sync state while preserving account_meta (bound_tg_id) and incrementing directory_seq + 1.
func (s *Store) ResetKeepBinding(ctx context.Context) (newDirectorySeq int64, err error) {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	tables := []string{
		"messages_fts",
		"messages",
		"history_holes",
		"history_threads",
		"topics",
		"group_members",
		"conversations",
		"users",
		"media_assets",
		"folders",
		"channel_sync_state",
		"peer_access_hashes",
	}
	for _, tbl := range tables {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
			return 0, fmt.Errorf("store: reset clear %s: %w", tbl, err)
		}
	}

	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		UPDATE sync_state
		SET pts = 0, qts = 0, date = 0, seq = 0,
		    mtproto_initialized = 0, bot_last_update_id = 0,
		    dialogs_synced_at = 0, contacts_hash = 0, updated_at = ?
		WHERE id = 1
	`, now); err != nil {
		return 0, fmt.Errorf("store: reset sync_state: %w", err)
	}

	newDirectorySeq, err = incrementDirectorySeqTx(ctx, tx)
	if err != nil {
		return 0, fmt.Errorf("store: reset bump directory_seq: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return newDirectorySeq, nil
}
