package store

// CurrentSchemaVersion is the authoritative per-account SQLite PRAGMA user_version (SPEC v3 §1.1).
const CurrentSchemaVersion = 4

type tableColumnMigration struct {
	Table  string
	Column string
	DDL    string
}

var v2ColumnMigrations = []tableColumnMigration{
	// 1. users table new columns
	{Table: "users", Column: "usernames_json", DDL: `ALTER TABLE users ADD COLUMN usernames_json TEXT NOT NULL DEFAULT '[]'`},
	{Table: "users", Column: "bot_chat_history", DDL: `ALTER TABLE users ADD COLUMN bot_chat_history INTEGER NOT NULL DEFAULT 0`},
	{Table: "users", Column: "bot_nochats", DDL: `ALTER TABLE users ADD COLUMN bot_nochats INTEGER NOT NULL DEFAULT 0`},
	{Table: "users", Column: "is_blocked", DDL: `ALTER TABLE users ADD COLUMN is_blocked INTEGER NOT NULL DEFAULT 0`},
	{Table: "users", Column: "profile_synced_at", DDL: `ALTER TABLE users ADD COLUMN profile_synced_at INTEGER NOT NULL DEFAULT 0`},

	// 2. conversations table new columns
	{Table: "conversations", Column: "usernames_json", DDL: `ALTER TABLE conversations ADD COLUMN usernames_json TEXT NOT NULL DEFAULT '[]'`},
	{Table: "conversations", Column: "membership", DDL: `ALTER TABLE conversations ADD COLUMN membership TEXT NOT NULL DEFAULT 'joined'`},
	{Table: "conversations", Column: "can_pin_messages", DDL: `ALTER TABLE conversations ADD COLUMN can_pin_messages INTEGER NOT NULL DEFAULT 0`},
	{Table: "conversations", Column: "can_delete_messages", DDL: `ALTER TABLE conversations ADD COLUMN can_delete_messages INTEGER NOT NULL DEFAULT 0`},
	{Table: "conversations", Column: "read_outbox_max_id", DDL: `ALTER TABLE conversations ADD COLUMN read_outbox_max_id INTEGER NOT NULL DEFAULT 0`},
	{Table: "conversations", Column: "mute_until", DDL: `ALTER TABLE conversations ADD COLUMN mute_until INTEGER NOT NULL DEFAULT 0`},
	{Table: "conversations", Column: "pinned_msg_id", DDL: `ALTER TABLE conversations ADD COLUMN pinned_msg_id INTEGER NOT NULL DEFAULT 0`},
	{Table: "conversations", Column: "online_count", DDL: `ALTER TABLE conversations ADD COLUMN online_count INTEGER NOT NULL DEFAULT 0`},
	{Table: "conversations", Column: "invite_link", DDL: `ALTER TABLE conversations ADD COLUMN invite_link TEXT NOT NULL DEFAULT ''`},
	{Table: "conversations", Column: "boost_level", DDL: `ALTER TABLE conversations ADD COLUMN boost_level INTEGER NOT NULL DEFAULT 0`},
	{Table: "conversations", Column: "profile_synced_at", DDL: `ALTER TABLE conversations ADD COLUMN profile_synced_at INTEGER NOT NULL DEFAULT 0`},

	// 3. messages table new columns
	{Table: "messages", Column: "reply_to_is_quote", DDL: `ALTER TABLE messages ADD COLUMN reply_to_is_quote INTEGER NOT NULL DEFAULT 0`},
	{Table: "messages", Column: "reply_to_quote_offset", DDL: `ALTER TABLE messages ADD COLUMN reply_to_quote_offset INTEGER NOT NULL DEFAULT 0`},
	{Table: "messages", Column: "reply_to_quote_entities_json", DDL: `ALTER TABLE messages ADD COLUMN reply_to_quote_entities_json TEXT NOT NULL DEFAULT '[]'`},
	{Table: "messages", Column: "reply_to_snapshot_json", DDL: `ALTER TABLE messages ADD COLUMN reply_to_snapshot_json TEXT NOT NULL DEFAULT ''`},

	// 4. topics table new columns
	{Table: "topics", Column: "read_inbox_max_id", DDL: `ALTER TABLE topics ADD COLUMN read_inbox_max_id INTEGER NOT NULL DEFAULT 0`},
}

// v2IndexMigrations MUST run strictly AFTER all v2ColumnMigrations have completed.
var v2IndexMigrations = []string{
	`CREATE INDEX IF NOT EXISTS idx_conversations_membership ON conversations(membership, last_msg_time_ms DESC, session_id ASC)`,
	`CREATE INDEX IF NOT EXISTS idx_messages_reply_target ON messages(reply_to_msg_id, session_id) WHERE reply_to_msg_id > 0`,
}

// v3ColumnMigrations adds the denormalized messages.poll_id column for indexed poll lookups (SPEC v3 §1.1.1 / M8).
// MUST NEVER be placed inside base schemaDDL because schemaDDL runs before migrations on existing v2 DBs.
var v3ColumnMigrations = []tableColumnMigration{
	{Table: "messages", Column: "poll_id", DDL: `ALTER TABLE messages ADD COLUMN poll_id TEXT NOT NULL DEFAULT ''`},
}

// v3IndexMigrations MUST run strictly AFTER all v3ColumnMigrations have completed (SPEC v3 §1.1.1 / M8 / N11).
var v3IndexMigrations = []string{
	`CREATE INDEX IF NOT EXISTS idx_messages_session_sub_msgid ON messages(session_id, subsession_id, visible, is_deleted, msg_id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_messages_poll_id ON messages(poll_id) WHERE poll_id != '' AND visible = 1 AND is_deleted = 0`,
	`CREATE INDEX IF NOT EXISTS idx_messages_sender_latest ON messages(sender_id, timestamp_ms DESC, msg_id DESC, session_id) WHERE is_deleted = 0 AND msg_id > 0`,
}

// v4TableMigrations creates Postbox-style history_threads and history_holes tables (SPEC v3 §1.1.1 / M2 / M3b / NB #12).
// Deliberately omits redundant idx_history_holes_range because the PRIMARY KEY (session_id, thread_id, upper_id)
// already covers (session_id, thread_id) prefix scans.
var v4TableMigrations = []string{
	`CREATE TABLE IF NOT EXISTS history_threads (
		session_id TEXT NOT NULL,
		thread_id  INTEGER NOT NULL,
		hole_gen   INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (session_id, thread_id)
	) WITHOUT ROWID`,
	`CREATE TABLE IF NOT EXISTS history_holes (
		session_id TEXT NOT NULL,
		thread_id  INTEGER NOT NULL DEFAULT 0,
		lower_id   INTEGER NOT NULL,
		upper_id   INTEGER NOT NULL,
		PRIMARY KEY (session_id, thread_id, upper_id),
		CHECK (lower_id >= 1 AND lower_id <= upper_id)
	) WITHOUT ROWID`,
}

// v4ColumnMigrations adds conversations.topics_synced_at (M7) and topics.local_reply_count (M11).
// MUST NEVER be placed inside base schemaDDL because schemaDDL runs before migrations on existing v2/v3 DBs.
var v4ColumnMigrations = []tableColumnMigration{
	{Table: "conversations", Column: "topics_synced_at", DDL: `ALTER TABLE conversations ADD COLUMN topics_synced_at INTEGER NOT NULL DEFAULT 0`},
	{Table: "topics", Column: "local_reply_count", DDL: `ALTER TABLE topics ADD COLUMN local_reply_count INTEGER NOT NULL DEFAULT 0`},
}

// schemaDDL is the authoritative per-account SQLite base DDL.
const schemaDDL = `
CREATE TABLE IF NOT EXISTS account_meta (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  account_id TEXT NOT NULL,
  bound_tg_id INTEGER NOT NULL,
  is_bot INTEGER NOT NULL DEFAULT 0,
  username TEXT NOT NULL DEFAULT '',
  first_name TEXT NOT NULL DEFAULT '',
  last_name TEXT NOT NULL DEFAULT '',
  phone_masked TEXT NOT NULL DEFAULT '',
  can_read_all_group_messages INTEGER NOT NULL DEFAULT 0,
  avatar_file_id TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS directory_meta (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  directory_seq INTEGER NOT NULL DEFAULT 1,
  updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS sync_state (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  pts INTEGER NOT NULL DEFAULT 0,
  qts INTEGER NOT NULL DEFAULT 0,
  date INTEGER NOT NULL DEFAULT 0,
  seq INTEGER NOT NULL DEFAULT 0,
  mtproto_initialized INTEGER NOT NULL DEFAULT 0,
  bot_last_update_id INTEGER NOT NULL DEFAULT 0,
  dialogs_synced_at INTEGER NOT NULL DEFAULT 0,
  contacts_hash INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS channel_sync_state (
  channel_id INTEGER PRIMARY KEY,
  pts INTEGER NOT NULL DEFAULT 0,
  access_hash INTEGER NOT NULL DEFAULT 0,
  inaccessible INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS peer_access_hashes (
  peer_kind TEXT NOT NULL,
  tg_id INTEGER NOT NULL,
  access_hash INTEGER NOT NULL DEFAULT 0,
  min_only INTEGER NOT NULL DEFAULT 0,
  username_norm TEXT NOT NULL DEFAULT '',
  phone TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (peer_kind, tg_id)
);
CREATE INDEX IF NOT EXISTS idx_peer_hash_username ON peer_access_hashes(username_norm) WHERE username_norm != '';
CREATE INDEX IF NOT EXISTS idx_peer_hash_phone ON peer_access_hashes(phone) WHERE phone != '';

CREATE TABLE IF NOT EXISTS folders (
  folder_id INTEGER PRIMARY KEY,
  title TEXT NOT NULL DEFAULT '',
  emoticon TEXT NOT NULL DEFAULT '',
  color INTEGER NOT NULL DEFAULT 0,
  flags_json TEXT NOT NULL DEFAULT '{}',
  pinned_peers_json TEXT NOT NULL DEFAULT '[]',
  include_peers_json TEXT NOT NULL DEFAULT '[]',
  exclude_peers_json TEXT NOT NULL DEFAULT '[]',
  sort_order INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS conversations (
  session_id TEXT PRIMARY KEY,
  chat_type TEXT NOT NULL,
  tg_id INTEGER NOT NULL,
  peer_user_id TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL DEFAULT '',
  username TEXT NOT NULL DEFAULT '',
  avatar_file_id TEXT NOT NULL DEFAULT '',
  description TEXT NOT NULL DEFAULT '',
  owner_id TEXT NOT NULL DEFAULT '',
  member_count INTEGER NOT NULL DEFAULT 0,
  members_partial INTEGER NOT NULL DEFAULT 0,
  can_post INTEGER NOT NULL DEFAULT 1,
  is_forum INTEGER NOT NULL DEFAULT 0,
  linked_discussion_session_id TEXT NOT NULL DEFAULT '',
  migrated_to_session_id TEXT NOT NULL DEFAULT '',
  folder_archive INTEGER NOT NULL DEFAULT 0,
  pinned INTEGER NOT NULL DEFAULT 0,
  pinned_order INTEGER NOT NULL DEFAULT 0,
  muted INTEGER NOT NULL DEFAULT 0,
  unread_count INTEGER NOT NULL DEFAULT 0,
  unread_mentions_count INTEGER NOT NULL DEFAULT 0,
  read_inbox_max_id INTEGER NOT NULL DEFAULT 0,
  last_msg_id INTEGER NOT NULL DEFAULT 0,
  last_msg_time_ms INTEGER NOT NULL DEFAULT 0,
  last_msg_preview TEXT NOT NULL DEFAULT '',
  head_dirty INTEGER NOT NULL DEFAULT 0,
  head_covered_msg_id INTEGER NOT NULL DEFAULT 0,
  head_covered_time_ms INTEGER NOT NULL DEFAULT 0,
  oldest_covered_msg_id INTEGER NOT NULL DEFAULT 0,
  oldest_covered_time_ms INTEGER NOT NULL DEFAULT 0,
  history_exhausted INTEGER NOT NULL DEFAULT 0,
  meta_synced_at INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_conversations_order ON conversations(last_msg_time_ms DESC, session_id ASC);
CREATE INDEX IF NOT EXISTS idx_conversations_peer_user ON conversations(peer_user_id) WHERE peer_user_id != '';
CREATE INDEX IF NOT EXISTS idx_conversations_dirty ON conversations(head_dirty, last_msg_time_ms DESC);

CREATE TABLE IF NOT EXISTS group_members (
  session_id TEXT NOT NULL,
  user_id TEXT NOT NULL,
  role TEXT NOT NULL DEFAULT 'member',
  custom_title TEXT NOT NULL DEFAULT '',
  joined_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (session_id, user_id)
);

CREATE TABLE IF NOT EXISTS topics (
  session_id TEXT NOT NULL,
  subsession_id TEXT NOT NULL,
  anchor_msg_id INTEGER NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  icon_color INTEGER NOT NULL DEFAULT 0,
  icon_emoji_id INTEGER NOT NULL DEFAULT 0,
  closed INTEGER NOT NULL DEFAULT 0,
  pinned INTEGER NOT NULL DEFAULT 0,
  hidden INTEGER NOT NULL DEFAULT 0,
  unread_count INTEGER NOT NULL DEFAULT 0,
  reply_count INTEGER NOT NULL DEFAULT 0,
  last_reply_msg_id INTEGER NOT NULL DEFAULT 0,
  last_reply_time_ms INTEGER NOT NULL DEFAULT 0,
  last_reply_preview TEXT NOT NULL DEFAULT '',
  created_at_ms INTEGER NOT NULL DEFAULT 0,
  head_covered_msg_id INTEGER NOT NULL DEFAULT 0,
  oldest_covered_msg_id INTEGER NOT NULL DEFAULT 0,
  oldest_covered_time_ms INTEGER NOT NULL DEFAULT 0,
  history_exhausted INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (session_id, subsession_id)
);
CREATE INDEX IF NOT EXISTS idx_topics_anchor ON topics(session_id, anchor_msg_id);

CREATE TABLE IF NOT EXISTS users (
  user_id TEXT PRIMARY KEY,
  is_bot INTEGER NOT NULL DEFAULT 0,
  is_contact INTEGER NOT NULL DEFAULT 0,
  is_mutual_contact INTEGER NOT NULL DEFAULT 0,
  is_deleted INTEGER NOT NULL DEFAULT 0,
  username TEXT NOT NULL DEFAULT '',
  first_name TEXT NOT NULL DEFAULT '',
  last_name TEXT NOT NULL DEFAULT '',
  phone TEXT NOT NULL DEFAULT '',
  bio TEXT NOT NULL DEFAULT '',
  avatar_file_id TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_users_username ON users(username) WHERE username != '';

CREATE TABLE IF NOT EXISTS messages (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id TEXT NOT NULL,
  msg_id INTEGER NOT NULL,
  is_channel_box INTEGER NOT NULL DEFAULT 0,
  subsession_id TEXT NOT NULL DEFAULT '',
  grouped_id TEXT NOT NULL DEFAULT '',
  sender_id TEXT NOT NULL DEFAULT '',
  sender_name TEXT NOT NULL DEFAULT '',
  is_self INTEGER NOT NULL DEFAULT 0,
  is_mention_self INTEGER NOT NULL DEFAULT 0,
  timestamp_ms INTEGER NOT NULL DEFAULT 0,
  edit_date_ms INTEGER NOT NULL DEFAULT 0,
  msg_type TEXT NOT NULL,
  visible INTEGER NOT NULL DEFAULT 1,
  is_deleted INTEGER NOT NULL DEFAULT 0,
  content TEXT NOT NULL DEFAULT '',
  text_bytes INTEGER NOT NULL DEFAULT 0,
  reply_to_msg_id INTEGER NOT NULL DEFAULT 0,
  reply_to_peer_id TEXT NOT NULL DEFAULT '',
  quote_text TEXT NOT NULL DEFAULT '',
  media_json TEXT NOT NULL DEFAULT '[]',
  mentions_json TEXT NOT NULL DEFAULT '[]',
  payload_json TEXT NOT NULL DEFAULT '',
  UNIQUE (session_id, msg_id)
);
CREATE INDEX IF NOT EXISTS idx_messages_timeline ON messages(session_id, subsession_id, visible, timestamp_ms DESC, msg_id DESC);
CREATE INDEX IF NOT EXISTS idx_messages_nonchannel_msgid ON messages(msg_id) WHERE is_channel_box = 0;
CREATE INDEX IF NOT EXISTS idx_messages_album ON messages(session_id, grouped_id, msg_id ASC) WHERE grouped_id != '';

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
  content,
  tokenize='trigram'
);

CREATE TABLE IF NOT EXISTS media_assets (
  file_id TEXT PRIMARY KEY,
  source_key TEXT NOT NULL UNIQUE,
  session_id TEXT NOT NULL DEFAULT '',
  msg_id INTEGER NOT NULL DEFAULT 0,
  kind TEXT NOT NULL,
  dc_id INTEGER NOT NULL DEFAULT 0,
  tg_file_id INTEGER NOT NULL DEFAULT 0,
  tg_access_hash INTEGER NOT NULL DEFAULT 0,
  file_reference BLOB,
  thumb_size TEXT NOT NULL DEFAULT '',
  bot_file_id TEXT NOT NULL DEFAULT '',
  mime_type TEXT NOT NULL DEFAULT '',
  ext TEXT NOT NULL DEFAULT '',
  file_name TEXT NOT NULL DEFAULT '',
  size_bytes INTEGER NOT NULL DEFAULT 0,
  width INTEGER NOT NULL DEFAULT 0,
  height INTEGER NOT NULL DEFAULT 0,
  duration_ms INTEGER NOT NULL DEFAULT 0,
  sha256 TEXT NOT NULL DEFAULT '',
  local_path TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'pending',
  last_accessed_at INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_media_lru ON media_assets(status, last_accessed_at ASC);
`
