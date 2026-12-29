package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
)

// Store wraps one per-account SQLite WAL + FTS5 database with separated writer and reader pools (SPEC v3 §1.1.2).
type Store struct {
	writeDB *sql.DB
	readDB  *sql.DB
	dbPath  string
}

// AccountMeta represents the singleton account_meta row.
type AccountMeta struct {
	AccountID               string
	BoundTGID               int64
	IsBot                   bool
	Username                string
	FirstName               string
	LastName                string
	PhoneMasked             string
	CanReadAllGroupMessages bool
	AvatarFileID            string
	UpdatedAt               int64
}

// AccountStats aggregates storage metrics for AccountSummary.
type AccountStats struct {
	SessionCount    int64
	MessageCount    int64
	MediaCacheBytes int64
}

func isMemoryDBPath(dbPath string) bool {
	return dbPath == ":memory:" || strings.Contains(dbPath, "mode=memory") || strings.HasPrefix(dbPath, "file::memory:")
}

func appendDSNParams(dbPath, params string) string {
	if strings.Contains(dbPath, "?") {
		return dbPath + "&" + params
	}
	return dbPath + "?" + params
}

// Open opens or initializes a per-account SQLite database with mandatory PRAGMAs,
// separated writer/reader connection pools (for disk DBs), and 0600 permissions.
func Open(ctx context.Context, dbPath string) (*Store, error) {
	if dbPath == "" {
		return nil, fmt.Errorf("store: empty db path")
	}
	isMem := isMemoryDBPath(dbPath)
	writeDSN := dbPath
	if !isMem {
		parent := filepath.Dir(dbPath)
		if err := os.MkdirAll(parent, config.DirPerm); err != nil {
			return nil, fmt.Errorf("store: create parent dir %s: %w", parent, err)
		}
		if err := os.Chmod(parent, config.DirPerm); err != nil {
			return nil, fmt.Errorf("store: chmod parent dir %s: %w", parent, err)
		}
		// Apply PRAGMAs and _txlock=immediate at open time via modernc.org/sqlite DSN so
		// BeginTx acquires RESERVED immediately without SQLITE_BUSY_SNAPSHOT (SPEC v3 §1.1.2 / M8).
		writeDSN = appendDSNParams(dbPath, "_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_txlock=immediate")
	}

	writeDB, err := sql.Open("sqlite", writeDSN)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite %s: %w", dbPath, err)
	}
	// Single writer connection serializes mutations deterministically without write contention.
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)

	if err := writeDB.PingContext(ctx); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: ping sqlite %s: %w", dbPath, err)
	}

	if _, err := writeDB.ExecContext(ctx, "PRAGMA busy_timeout=5000;"); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: exec PRAGMA busy_timeout=5000;: %w", err)
	}
	if err := ensureWALJournalMode(ctx, writeDB); err != nil {
		_ = writeDB.Close()
		return nil, err
	}
	for _, p := range []string{
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
	} {
		if _, err := writeDB.ExecContext(ctx, p); err != nil {
			_ = writeDB.Close()
			return nil, fmt.Errorf("store: exec %s: %w", p, err)
		}
	}

	// Step 1: Check PRAGMA user_version BEFORE any DDL and fail-closed if DB is newer.
	var schemaVer int
	if err := writeDB.QueryRowContext(ctx, "PRAGMA user_version;").Scan(&schemaVer); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: read user_version: %w", err)
	}
	if schemaVer > CurrentSchemaVersion {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: unsupported database schema version %d (max supported %d)", schemaVer, CurrentSchemaVersion)
	}

	// Step 2: Apply base schema DDL (CREATE TABLE/INDEX IF NOT EXISTS).
	if _, err := writeDB.ExecContext(ctx, schemaDDL); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: apply schema: %w", err)
	}

	// Step 3: Concurrent-safe in-place migration to CurrentSchemaVersion via BEGIN IMMEDIATE.
	needMigrate := schemaVer < CurrentSchemaVersion
	if !needMigrate {
		missing, mErr := hasMissingMigrationColumns(ctx, writeDB)
		if mErr != nil {
			_ = writeDB.Close()
			return nil, fmt.Errorf("store: inspect v%d schema columns: %w", CurrentSchemaVersion, mErr)
		}
		needMigrate = missing
	}
	if needMigrate {
		if err := migrateSchemaToCurrent(ctx, writeDB); err != nil {
			_ = writeDB.Close()
			return nil, fmt.Errorf("store: migrate schema to v%d: %w", CurrentSchemaVersion, err)
		}
	}

	if _, err := writeDB.ExecContext(ctx, `INSERT OR IGNORE INTO directory_meta (id, directory_seq, updated_at) VALUES (1, 1, 0)`); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: init directory_meta: %w", err)
	}
	if _, err := writeDB.ExecContext(ctx, `INSERT OR IGNORE INTO sync_state (id) VALUES (1)`); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: init sync_state: %w", err)
	}

	readDB := writeDB
	if !isMem {
		if err := os.Chmod(dbPath, config.FilePerm); err != nil {
			_ = writeDB.Close()
			return nil, fmt.Errorf("store: chmod db %s: %w", dbPath, err)
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(dbPath + suffix); err == nil {
				_ = os.Chmod(dbPath+suffix, config.FilePerm)
			}
		}

		// Open dedicated read-only pool (no _txlock=immediate, query_only=ON) after WAL & migrations complete.
		readDSN := appendDSNParams(dbPath, "_pragma=busy_timeout(5000)&_pragma=query_only(ON)&_pragma=foreign_keys(ON)")
		rDB, rErr := sql.Open("sqlite", readDSN)
		if rErr != nil {
			_ = writeDB.Close()
			return nil, fmt.Errorf("store: open read sqlite %s: %w", dbPath, rErr)
		}
		rDB.SetMaxOpenConns(4)
		rDB.SetMaxIdleConns(4)
		if pErr := rDB.PingContext(ctx); pErr != nil {
			_ = rDB.Close()
			_ = writeDB.Close()
			return nil, fmt.Errorf("store: ping read sqlite %s: %w", dbPath, pErr)
		}
		readDB = rDB
	}

	return &Store{writeDB: writeDB, readDB: readDB, dbPath: dbPath}, nil
}

// ensureWALJournalMode enables WAL mode without failing on transient SQLITE_BUSY
// when two processes open the same database concurrently.
func ensureWALJournalMode(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&mode); err == nil && strings.EqualFold(strings.TrimSpace(mode), "wal") {
		return nil
	}
	var lastErr error
	for attempt := 0; attempt < 40; attempt++ {
		if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=WAL;"); err == nil {
			return nil
		} else {
			lastErr = err
			if !strings.Contains(strings.ToLower(err.Error()), "locked") && !strings.Contains(strings.ToLower(err.Error()), "busy") {
				return fmt.Errorf("store: exec PRAGMA journal_mode=WAL;: %w", err)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("store: exec PRAGMA journal_mode=WAL;: %w", ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	return fmt.Errorf("store: exec PRAGMA journal_mode=WAL;: %w", lastErr)
}

func loadTableColumns(ctx context.Context, q interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, table string) (map[string]bool, error) {
	rows, qErr := q.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s);", table))
	if qErr != nil {
		return nil, qErr
	}
	cols := make(map[string]bool)
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notnull int
			dflt    sql.NullString
			pk      int
		)
		if sErr := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); sErr != nil {
			_ = rows.Close()
			return nil, sErr
		}
		cols[name] = true
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return nil, rErr
	}
	if cErr := rows.Close(); cErr != nil {
		return nil, cErr
	}
	return cols, nil
}

func hasMissingMigrationColumns(ctx context.Context, db *sql.DB) (bool, error) {
	tableCols := make(map[string]map[string]bool)
	checkList := func(migs []tableColumnMigration) (bool, error) {
		for _, colMig := range migs {
			cols, ok := tableCols[colMig.Table]
			if !ok {
				loaded, err := loadTableColumns(ctx, db, colMig.Table)
				if err != nil {
					return false, err
				}
				tableCols[colMig.Table] = loaded
				cols = loaded
			}
			if !cols[colMig.Column] {
				return true, nil
			}
		}
		return false, nil
	}
	if missing, err := checkList(v2ColumnMigrations); err != nil || missing {
		return missing, err
	}
	if missing, err := checkList(v3ColumnMigrations); err != nil || missing {
		return missing, err
	}
	if missing, err := checkList(v4ColumnMigrations); err != nil || missing {
		return missing, err
	}
	for _, tbl := range []string{"history_threads", "history_holes"} {
		var name string
		err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, tbl).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

// migrateSchemaToCurrent performs a concurrent-safe incremental migration up to CurrentSchemaVersion (v4)
// under BEGIN IMMEDIATE (SPEC v3 §1.1.1 / M8 / M3a / M7).
func migrateSchemaToCurrent(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE;"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK;")
		}
	}()

	var ver int
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version;").Scan(&ver); err != nil {
		return err
	}
	if ver > CurrentSchemaVersion {
		return fmt.Errorf("unsupported database schema version %d (max supported %d)", ver, CurrentSchemaVersion)
	}

	tableCols := make(map[string]map[string]bool)
	loadCols := func(table string) (map[string]bool, error) {
		if cols, ok := tableCols[table]; ok {
			return cols, nil
		}
		cols, err := loadTableColumns(ctx, conn, table)
		if err != nil {
			return nil, err
		}
		tableCols[table] = cols
		return cols, nil
	}

	applyColumns := func(migs []tableColumnMigration) (bool, error) {
		addedAny := false
		for _, colMig := range migs {
			cols, cErr := loadCols(colMig.Table)
			if cErr != nil {
				return false, cErr
			}
			if cols[colMig.Column] {
				continue
			}
			if _, execErr := conn.ExecContext(ctx, colMig.DDL); execErr != nil {
				return false, fmt.Errorf("alter %s.%s: %w", colMig.Table, colMig.Column, execErr)
			}
			cols[colMig.Column] = true
			addedAny = true
		}
		return addedAny, nil
	}

	// v0..v1 -> v2 columns & indexes
	addedV2, err := applyColumns(v2ColumnMigrations)
	if err != nil {
		return err
	}
	if ver < 2 || addedV2 {
		for _, idxDDL := range v2IndexMigrations {
			if _, execErr := conn.ExecContext(ctx, idxDDL); execErr != nil {
				return fmt.Errorf("create v2 index: %w", execErr)
			}
		}
	}

	// v2 -> v3 columns, indexes, and one-time poll_id backfill (guarded with json_valid per Opus R2 §3 #3)
	addedV3, err := applyColumns(v3ColumnMigrations)
	if err != nil {
		return err
	}
	if ver < 3 || addedV3 {
		for _, idxDDL := range v3IndexMigrations {
			if _, execErr := conn.ExecContext(ctx, idxDDL); execErr != nil {
				return fmt.Errorf("create v3 index: %w", execErr)
			}
		}
	}
	if ver < 3 {
		if _, execErr := conn.ExecContext(ctx, `
			UPDATE messages
			SET poll_id = COALESCE(json_extract(payload_json, '$.telegram.poll.pollId'), '')
			WHERE poll_id = '' AND payload_json LIKE '%pollId%' AND json_valid(payload_json)
		`); execErr != nil {
			return fmt.Errorf("backfill messages.poll_id: %w", execErr)
		}
	}

	// v3 -> v4 Postbox history_threads + history_holes tables, conversations.topics_synced_at,
	// and deterministic one-time hole seeding (SPEC v3 §1.1.1 / M2 / M3a / M7).
	for _, tblDDL := range v4TableMigrations {
		if _, execErr := conn.ExecContext(ctx, tblDDL); execErr != nil {
			return fmt.Errorf("create v4 table: %w", execErr)
		}
	}
	addedV4Cols, err := applyColumns(v4ColumnMigrations)
	if err != nil {
		return err
	}
	if ver < 4 || addedV4Cols {
		// One-time schema migration backfill of topics.local_reply_count so upgraded DBs start with exact
		// O(1) incremental lower bounds (zero COUNT(*) at runtime, M11).
		if _, execErr := conn.ExecContext(ctx, `
			UPDATE topics
			SET local_reply_count = (
				SELECT COUNT(*)
				FROM messages m
				WHERE m.session_id = topics.session_id
				  AND m.subsession_id = CASE WHEN topics.subsession_id = 'topic:1' THEN '' ELSE topics.subsession_id END
				  AND m.visible = 1 AND m.is_deleted = 0
				  AND m.msg_id != topics.anchor_msg_id
			)
		`); execErr != nil {
			return fmt.Errorf("backfill topics.local_reply_count: %w", execErr)
		}
		if _, execErr := conn.ExecContext(ctx, `
			UPDATE topics
			SET reply_count = local_reply_count
			WHERE local_reply_count > reply_count
		`); execErr != nil {
			return fmt.Errorf("raise topics.reply_count from local_reply_count: %w", execErr)
		}
	}
	if ver < 4 {
		if err := seedHistoryHolesV4Tx(ctx, conn); err != nil {
			return fmt.Errorf("seed v4 history holes: %w", err)
		}
	}

	if ver < CurrentSchemaVersion {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d;", CurrentSchemaVersion)); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT;"); err != nil {
		return err
	}
	committed = true
	return nil
}

// seedHistoryHolesV4Tx performs the deterministic v3 -> v4 hole initialization (SPEC v3 §1.1.1 / M3a):
//   - Bot accounts (is_bot = 1): write history_threads markers only, 0 holes.
//   - User accounts (is_bot = 0):
//   - Non-forum conversations: thread_id = 0; preserve valid continuous coverage by seeding
//     [1, oldest-1] (when !exhausted && oldest > 1) and ALWAYS seeding tail hole [head+1, MaxInt32];
//     otherwise seed [1, MaxInt32].
//   - Forum conversations: reset topics_synced_at = 0; seed each known topic + General (thread_id = 1)
//     using the same rule (ALWAYS including tail hole [head+1, MaxInt32]).
func seedHistoryHolesV4Tx(ctx context.Context, conn *sql.Conn) error {
	var (
		isBotInt  int
		accountID string
	)
	if err := conn.QueryRowContext(ctx, `SELECT is_bot, account_id FROM account_meta WHERE id = 1`).Scan(&isBotInt, &accountID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	isBot := isBotInt != 0 || strings.HasPrefix(accountID, "bot:")

	type convSeed struct {
		sessionID string
		isForum   bool
		headDirty bool
		headID    int64
		oldestID  int64
		exhausted bool
	}
	rows, err := conn.QueryContext(ctx, `
		SELECT session_id, is_forum, head_dirty, head_covered_msg_id, oldest_covered_msg_id, history_exhausted
		FROM conversations
	`)
	if err != nil {
		return err
	}
	var convs []convSeed
	for rows.Next() {
		var c convSeed
		var isForum, headDirty, exhausted int
		if sErr := rows.Scan(&c.sessionID, &isForum, &headDirty, &c.headID, &c.oldestID, &exhausted); sErr != nil {
			_ = rows.Close()
			return sErr
		}
		c.isForum = isForum != 0
		c.headDirty = headDirty != 0
		c.exhausted = exhausted != 0
		convs = append(convs, c)
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return rErr
	}
	if cErr := rows.Close(); cErr != nil {
		return cErr
	}

	type topicSeed struct {
		sessionID    string
		subsessionID string
		anchorID     int64
		headID       int64
		oldestID     int64
		exhausted    bool
	}
	tRows, err := conn.QueryContext(ctx, `
		SELECT session_id, subsession_id, anchor_msg_id, head_covered_msg_id, oldest_covered_msg_id, history_exhausted
		FROM topics
	`)
	if err != nil {
		return err
	}
	topicsBySession := make(map[string][]topicSeed)
	var allTopics []topicSeed
	for tRows.Next() {
		var ts topicSeed
		var exhausted int
		if sErr := tRows.Scan(&ts.sessionID, &ts.subsessionID, &ts.anchorID, &ts.headID, &ts.oldestID, &exhausted); sErr != nil {
			_ = tRows.Close()
			return sErr
		}
		ts.exhausted = exhausted != 0
		topicsBySession[ts.sessionID] = append(topicsBySession[ts.sessionID], ts)
		allTopics = append(allTopics, ts)
	}
	if rErr := tRows.Err(); rErr != nil {
		_ = tRows.Close()
		return rErr
	}
	if cErr := tRows.Close(); cErr != nil {
		return cErr
	}

	insertThread := func(sid string, tid int64) error {
		_, e := conn.ExecContext(ctx, `INSERT OR IGNORE INTO history_threads (session_id, thread_id, hole_gen) VALUES (?, ?, 0)`, sid, tid)
		return e
	}
	insertHole := func(sid string, tid, lower, upper int64) error {
		if lower < 1 {
			lower = 1
		}
		if upper > MaxHistoryMsgID {
			upper = MaxHistoryMsgID
		}
		if lower > upper {
			return nil
		}
		_, e := conn.ExecContext(ctx, `INSERT OR IGNORE INTO history_holes (session_id, thread_id, lower_id, upper_id) VALUES (?, ?, ?, ?)`, sid, tid, lower, upper)
		return e
	}

	if isBot {
		for _, c := range convs {
			if err := insertThread(c.sessionID, 0); err != nil {
				return err
			}
		}
		for _, ts := range allTopics {
			tid := ts.anchorID
			if ts.subsessionID == GeneralTopicSubsessionID || tid <= 0 {
				tid = 1
			}
			if err := insertThread(ts.sessionID, tid); err != nil {
				return err
			}
		}
		return nil
	}

	seedUserThread := func(sid string, tid int64, headDirty bool, oldestID, headID int64, exhausted bool) error {
		if err := insertThread(sid, tid); err != nil {
			return err
		}
		if !headDirty && oldestID > 0 && headID >= oldestID {
			if !exhausted && oldestID > 1 {
				if err := insertHole(sid, tid, 1, oldestID-1); err != nil {
					return err
				}
			}
			// M3a: ALWAYS insert tail open hole [head+1, MaxInt32] so post-upgrade tail sync never drops offline messages.
			if headID < MaxHistoryMsgID {
				if err := insertHole(sid, tid, headID+1, MaxHistoryMsgID); err != nil {
					return err
				}
			}
			return nil
		}
		return insertHole(sid, tid, 1, MaxHistoryMsgID)
	}

	for _, c := range convs {
		if !c.isForum {
			if err := seedUserThread(c.sessionID, 0, c.headDirty, c.oldestID, c.headID, c.exhausted); err != nil {
				return err
			}
			continue
		}
		if _, err := conn.ExecContext(ctx, `UPDATE conversations SET topics_synced_at = 0 WHERE session_id = ?`, c.sessionID); err != nil {
			return err
		}
		hasGeneral := false
		for _, ts := range topicsBySession[c.sessionID] {
			tid := ts.anchorID
			if ts.subsessionID == GeneralTopicSubsessionID || tid <= 0 {
				tid = 1
			}
			if tid == 1 {
				hasGeneral = true
			}
			if err := seedUserThread(c.sessionID, tid, c.headDirty, ts.oldestID, ts.headID, ts.exhausted); err != nil {
				return err
			}
		}
		if !hasGeneral {
			if err := seedUserThread(c.sessionID, 1, true, 0, 0, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// SchemaVersion returns the current SQLite PRAGMA user_version.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var ver int
	if err := s.r(ctx).QueryRowContext(ctx, "PRAGMA user_version;").Scan(&ver); err != nil {
		return 0, err
	}
	return ver, nil
}

// Close closes the underlying SQLite reader and writer pools cleanly.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var err error
	if s.readDB != nil && s.readDB != s.writeDB {
		err = s.readDB.Close()
	}
	if s.writeDB != nil {
		if wErr := s.writeDB.Close(); err == nil {
			err = wErr
		}
	}
	return err
}

// DB exposes the underlying writer *sql.DB for advanced queries or diagnostics.
func (s *Store) DB() *sql.DB {
	return s.writeDB
}

// UpsertAccountMeta inserts or updates account_meta, rejecting any attempt to change bound_tg_id.
func (s *Store) UpsertAccountMeta(ctx context.Context, meta AccountMeta) error {
	if meta.AccountID == "" || meta.BoundTGID <= 0 {
		return fmt.Errorf("store: invalid account_meta (%q, %d)", meta.AccountID, meta.BoundTGID)
	}
	if meta.UpdatedAt == 0 {
		meta.UpdatedAt = time.Now().UnixMilli()
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var existingBound int64
	err = tx.QueryRowContext(ctx, `SELECT bound_tg_id FROM account_meta WHERE id = 1`).Scan(&existingBound)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && existingBound != meta.BoundTGID {
		return &config.Error{
			Code:    config.ErrCodeAccountConflict,
			Message: fmt.Sprintf("bound_tg_id mismatch: existing %d vs new %d", existingBound, meta.BoundTGID),
		}
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO account_meta (
			id, account_id, bound_tg_id, is_bot, username, first_name, last_name,
			phone_masked, can_read_all_group_messages, avatar_file_id, updated_at
		) VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			account_id = excluded.account_id,
			is_bot = excluded.is_bot,
			username = excluded.username,
			first_name = excluded.first_name,
			last_name = excluded.last_name,
			phone_masked = excluded.phone_masked,
			can_read_all_group_messages = excluded.can_read_all_group_messages,
			avatar_file_id = excluded.avatar_file_id,
			updated_at = excluded.updated_at
	`,
		meta.AccountID,
		meta.BoundTGID,
		boolToInt(meta.IsBot),
		meta.Username,
		meta.FirstName,
		meta.LastName,
		meta.PhoneMasked,
		boolToInt(meta.CanReadAllGroupMessages),
		meta.AvatarFileID,
		meta.UpdatedAt,
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// GetAccountMeta returns the singleton account_meta row if initialized.
func (s *Store) GetAccountMeta(ctx context.Context) (AccountMeta, bool, error) {
	var m AccountMeta
	var isBot, canRead int
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT account_id, bound_tg_id, is_bot, username, first_name, last_name,
		       phone_masked, can_read_all_group_messages, avatar_file_id, updated_at
		FROM account_meta WHERE id = 1
	`).Scan(
		&m.AccountID,
		&m.BoundTGID,
		&isBot,
		&m.Username,
		&m.FirstName,
		&m.LastName,
		&m.PhoneMasked,
		&canRead,
		&m.AvatarFileID,
		&m.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountMeta{}, false, nil
	}
	if err != nil {
		return AccountMeta{}, false, err
	}
	m.IsBot = isBot != 0
	m.CanReadAllGroupMessages = canRead != 0
	return m, true, nil
}

// Stats computes live session/message counts and cached media byte size for this account.
func (s *Store) Stats(ctx context.Context) (AccountStats, error) {
	var st AccountStats
	if err := s.r(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM conversations`).Scan(&st.SessionCount); err != nil {
		return st, err
	}
	if err := s.r(ctx).QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE visible = 1`).Scan(&st.MessageCount); err != nil {
		return st, err
	}
	if err := s.r(ctx).QueryRowContext(ctx, `SELECT COALESCE(SUM(size_bytes), 0) FROM media_assets WHERE status = 'cached'`).Scan(&st.MediaCacheBytes); err != nil {
		return st, err
	}
	return st, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
