package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func explainQueryPlan(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("query plan rows err: %v", err)
	}
	return strings.Join(details, " | ")
}

func TestV3SchemaMigrationFromV2WithMalformedPayloadAndIndexes(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v2_upgrade.db")

	// Seed a synthetic v2 database (no poll_id column, user_version = 2) with:
	// - valid poll messages (compact JSON and whitespace JSON)
	// - a malformed payload_json row containing "pollId" to verify json_valid() guard
	// - regular non-poll messages
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw v2 db: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, schemaDDL); err != nil {
		_ = rawDB.Close()
		t.Fatalf("apply base schemaDDL: %v", err)
	}
	for _, colMig := range v2ColumnMigrations {
		if _, err := rawDB.ExecContext(ctx, colMig.DDL); err != nil {
			_ = rawDB.Close()
			t.Fatalf("apply v2 column %s.%s: %v", colMig.Table, colMig.Column, err)
		}
	}
	for _, idxDDL := range v2IndexMigrations {
		if _, err := rawDB.ExecContext(ctx, idxDDL); err != nil {
			_ = rawDB.Close()
			t.Fatalf("apply v2 index: %v", err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO messages (session_id, msg_id, subsession_id, sender_id, timestamp_ms, msg_type, visible, is_deleted, content, payload_json)
		VALUES
			('-1009001', 10, '', '5001', 1700000010000, 'other', 1, 0, 'Poll 1', '{"telegram":{"poll":{"pollId":"poll_v2_alpha","question":"Q1"}}}'),
			('-1009002', 20, '', '5001', 1700000020000, 'other', 1, 0, 'Poll 2', '{"telegram": {"poll": {"pollId": "poll_v2_beta", "question": "Q2"}}}'),
			('-1009001', 30, '', '5002', 1700000030000, 'text',  1, 0, 'Corrupt row', '{"telegram":{"poll":{"pollId":"broken"'),
			('-1009001', 40, '', '5002', 1700000040000, 'text',  1, 0, 'Normal msg', '{"telegram":{}}')
	`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v2 messages: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `PRAGMA user_version = 2;`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("set user_version=2: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v2 db: %v", err)
	}

	// Open with Store.Open -> must upgrade cleanly from v2 to CurrentSchemaVersion (v4) without failing on corrupt row.
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open v2 -> v4 upgrade failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	if CurrentSchemaVersion != 4 {
		t.Fatalf("CurrentSchemaVersion = %d, want 4", CurrentSchemaVersion)
	}
	ver, err := st.SchemaVersion(ctx)
	if err != nil || ver != CurrentSchemaVersion {
		t.Fatalf("SchemaVersion = (%d, %v), want (%d, nil)", ver, err, CurrentSchemaVersion)
	}

	// Verify backfilled polls are found via poll_id index.
	gotAlpha, err := st.FindMessagesByPollID(ctx, "poll_v2_alpha")
	if err != nil || len(gotAlpha) != 1 || gotAlpha[0].MsgID != 10 {
		t.Fatalf("FindMessagesByPollID(poll_v2_alpha) = (%+v, %v), want 1 msg id=10", gotAlpha, err)
	}
	gotBeta, err := st.FindMessagesByPollID(ctx, "poll_v2_beta")
	if err != nil || len(gotBeta) != 1 || gotBeta[0].MsgID != 20 {
		t.Fatalf("FindMessagesByPollID(poll_v2_beta) = (%+v, %v), want 1 msg id=20", gotBeta, err)
	}
	// Malformed row must remain intact with empty poll_id (not crash migration, not falsely matched).
	gotBroken, err := st.FindMessagesByPollID(ctx, "broken")
	if err != nil || len(gotBroken) != 0 {
		t.Fatalf("FindMessagesByPollID(broken) = (%+v, %v), want 0", gotBroken, err)
	}
	corruptRec, ok, err := st.GetMessage(ctx, "-1009001", 30)
	if err != nil || !ok || corruptRec.Content != "Corrupt row" {
		t.Fatalf("GetMessage(corrupt row) = (%+v, %v, %v)", corruptRec, ok, err)
	}

	// Verify UpsertMessage, InsertMessageIgnore, and UpdateMessagePayload maintain poll_id.
	if _, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID:   "-1009001",
		MsgID:       50,
		SenderID:    "5003",
		TimestampMS: 1700000050000,
		MsgType:     "other",
		Visible:     true,
		Content:     "New poll",
		PayloadJSON: `{"telegram":{"poll":{"pollId":"poll_v3_new"}}}`,
	}); err != nil {
		t.Fatalf("UpsertMessage poll: %v", err)
	}
	if recs, err := st.FindMessagesByPollID(ctx, "poll_v3_new"); err != nil || len(recs) != 1 || recs[0].MsgID != 50 {
		t.Fatalf("FindMessagesByPollID(poll_v3_new) = (%+v, %v)", recs, err)
	}

	// UpdateMessagePayload updates poll_id cleanly.
	if ok, err := st.UpdateMessagePayload(ctx, "-1009001", 50, `{"telegram":{"poll":{"pollId":"poll_v3_updated"}}}`); err != nil || !ok {
		t.Fatalf("UpdateMessagePayload = (%v, %v)", ok, err)
	}
	if recs, err := st.FindMessagesByPollID(ctx, "poll_v3_new"); err != nil || len(recs) != 0 {
		t.Fatalf("old poll_id should no longer match: (%+v, %v)", recs, err)
	}
	if recs, err := st.FindMessagesByPollID(ctx, "poll_v3_updated"); err != nil || len(recs) != 1 || recs[0].MsgID != 50 {
		t.Fatalf("updated poll_id should match msg 50: (%+v, %v)", recs, err)
	}

	// Verify EXPLAIN QUERY PLAN uses all 3 new v3 indexes (zero full SCAN messages).
	planPoll := explainQueryPlan(t, st.readDB, `
		SELECT `+messageSelectCols+`
		FROM messages
		WHERE poll_id = ? AND poll_id != '' AND visible = 1 AND is_deleted = 0
		ORDER BY id ASC
	`, "poll_v3_updated")
	if !strings.Contains(planPoll, "idx_messages_poll_id") || strings.Contains(planPoll, "SCAN messages") {
		t.Fatalf("FindMessagesByPollID plan = %q, want USING INDEX idx_messages_poll_id without SCAN", planPoll)
	}

	planSender := explainQueryPlan(t, st.readDB, `
		SELECT session_id, msg_id
		FROM messages
		WHERE sender_id = ? AND session_id != ? AND msg_id > 0 AND is_deleted = 0
		ORDER BY timestamp_ms DESC, msg_id DESC
		LIMIT 1
	`, "5001", "5001")
	if !strings.Contains(planSender, "idx_messages_sender_latest") || strings.Contains(planSender, "SCAN messages") {
		t.Fatalf("FindLatestUserSourceMessage plan = %q, want USING INDEX idx_messages_sender_latest without SCAN", planSender)
	}

	planTimeline := explainQueryPlan(t, st.readDB, `
		SELECT `+messageSelectCols+`
		FROM messages
		WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0 AND msg_id < ?
		ORDER BY msg_id DESC
		LIMIT 50
	`, "-1009001", "", int64(100))
	if !strings.Contains(planTimeline, "idx_messages_session_sub_msgid") || strings.Contains(planTimeline, "SCAN messages") {
		t.Fatalf("session/sub/msgid plan = %q, want USING INDEX idx_messages_session_sub_msgid without SCAN", planTimeline)
	}

	// Reopen DB to verify v3 migration is fully idempotent.
	if err := st.Close(); err != nil {
		t.Fatalf("close st: %v", err)
	}
	st2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen upgraded v3 db: %v", err)
	}
	defer func() { _ = st2.Close() }()
	if ver, err := st2.SchemaVersion(ctx); err != nil || ver != CurrentSchemaVersion {
		t.Fatalf("reopen SchemaVersion = (%d, %v), want %d", ver, err, CurrentSchemaVersion)
	}
}

func TestDualPoolConcurrentReadersNotBlockedByActiveWriteTx(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "dual_pool.db")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if st.writeDB == nil || st.readDB == nil || st.writeDB == st.readDB {
		t.Fatalf("disk Store must use separate writeDB and readDB pools")
	}

	// Seed committed baseline rows.
	if _, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID:   "-100777",
		MsgID:       1,
		SenderID:    "42",
		TimestampMS: 1700000001000,
		MsgType:     "text",
		Visible:     true,
		Content:     "committed baseline",
		PayloadJSON: `{"telegram":{"poll":{"pollId":"poll_pool_1"}}}`,
	}); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	if _, err := st.UpsertConversation(ctx, ConversationRecord{
		SessionID: "-100777",
		ChatType:  "supergroup",
		TGID:      777,
		Title:     "Synthetic Pool Chat",
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}

	// Hold an active write transaction open while 4 concurrent readers query readDB.
	txStarted := make(chan struct{})
	releaseTx := make(chan struct{})
	txDone := make(chan error, 1)

	go func() {
		txDone <- st.WithTx(ctx, func(txCtx context.Context) error {
			if _, _, err := st.UpsertMessage(txCtx, MessageRecord{
				SessionID:   "-100777",
				MsgID:       2,
				SenderID:    "42",
				TimestampMS: 1700000002000,
				MsgType:     "text",
				Visible:     true,
				Content:     "uncommitted write",
			}); err != nil {
				return err
			}
			close(txStarted)
			<-releaseTx
			return nil
		})
	}()

	select {
	case <-txStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for write tx to start")
	}

	// Spawn 4 concurrent readers while write tx holds the SQLite write lock.
	const numReaders = 4
	var wg sync.WaitGroup
	errCh := make(chan error, numReaders)
	readersDone := make(chan struct{})

	for i := 0; i < numReaders; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()

			rec, ok, err := st.GetMessage(rCtx, "-100777", 1)
			if err != nil || !ok || rec.Content != "committed baseline" {
				errCh <- fmt.Errorf("reader %d GetMessage(1) = (%+v, %v, %v)", idx, rec, ok, err)
				return
			}
			// Must NOT see uncommitted msg 2 while write tx is still open.
			if _, seen, err := st.GetMessage(rCtx, "-100777", 2); err != nil || seen {
				errCh <- fmt.Errorf("reader %d unexpectedly saw uncommitted msg 2: seen=%v err=%v", idx, seen, err)
				return
			}
			polls, err := st.FindMessagesByPollID(rCtx, "poll_pool_1")
			if err != nil || len(polls) != 1 {
				errCh <- fmt.Errorf("reader %d FindMessagesByPollID = (%d, %v)", idx, len(polls), err)
				return
			}
			if _, err := st.Stats(rCtx); err != nil {
				errCh <- fmt.Errorf("reader %d Stats: %v", idx, err)
				return
			}
			if _, ok, err := NewUpdatesAdapter(st).GetState(rCtx, 100); err != nil || ok {
				errCh <- fmt.Errorf("reader %d GetState = (%v, %v)", idx, ok, err)
				return
			}
		}(i)
	}
	go func() {
		wg.Wait()
		close(readersDone)
	}()

	select {
	case <-readersDone:
	case <-time.After(3 * time.Second):
		close(releaseTx)
		t.Fatal("concurrent readDB readers were blocked by active writeDB transaction")
	}
	close(releaseTx)

	if err := <-txDone; err != nil {
		t.Fatalf("write tx failed: %v", err)
	}
	close(errCh)
	for rErr := range errCh {
		t.Fatalf("reader error: %v", rErr)
	}

	// After commit, readers must immediately see msg 2.
	rec2, ok, err := st.GetMessage(ctx, "-100777", 2)
	if err != nil || !ok || rec2.Content != "uncommitted write" {
		t.Fatalf("post-commit GetMessage(2) = (%+v, %v, %v)", rec2, ok, err)
	}
}

func TestMemoryStoreSharesSinglePool(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	if st.writeDB == nil || st.readDB != st.writeDB {
		t.Fatalf(":memory: store must alias readDB == writeDB")
	}
	if _, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID:   "100",
		MsgID:       1,
		SenderID:    "100",
		TimestampMS: 1700000001000,
		MsgType:     "text",
		Visible:     true,
		Content:     "mem ok",
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	rec, ok, err := st.GetMessage(ctx, "100", 1)
	if err != nil || !ok || rec.Content != "mem ok" {
		t.Fatalf("GetMessage(:memory:) = (%+v, %v, %v)", rec, ok, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close(:memory:): %v", err)
	}
}

type schemaColumnSpec struct {
	Name    string
	Type    string
	NotNull int
	Default string
	HasDef  bool
	PK      int
}

type dbSchemaSnapshot struct {
	Tables  map[string]map[string]schemaColumnSpec
	Indexes map[string]string
}

func normalizeIndexDDL(raw string) string {
	fields := strings.Fields(raw)
	out := make([]string, 0, len(fields))
	for i := 0; i < len(fields); i++ {
		if i+2 < len(fields) &&
			strings.EqualFold(fields[i], "IF") &&
			strings.EqualFold(fields[i+1], "NOT") &&
			strings.EqualFold(fields[i+2], "EXISTS") {
			i += 2
			continue
		}
		out = append(out, fields[i])
	}
	return strings.Join(out, " ")
}

func inspectSQLiteSchema(t *testing.T, ctx context.Context, db *sql.DB) dbSchemaSnapshot {
	t.Helper()
	snap := dbSchemaSnapshot{
		Tables:  make(map[string]map[string]schemaColumnSpec),
		Indexes: make(map[string]string),
	}

	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatalf("query tables: %v", err)
	}
	var tableNames []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			t.Fatalf("scan table name: %v", err)
		}
		if strings.HasPrefix(name, "sqlite_") || strings.HasPrefix(name, "messages_fts_") {
			continue
		}
		tableNames = append(tableNames, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("table rows err: %v", err)
	}
	_ = rows.Close()

	for _, tbl := range tableNames {
		colRows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s);", tbl))
		if err != nil {
			t.Fatalf("PRAGMA table_info(%s): %v", tbl, err)
		}
		cols := make(map[string]schemaColumnSpec)
		for colRows.Next() {
			var (
				cid     int
				name    string
				ctype   string
				notnull int
				dflt    sql.NullString
				pk      int
			)
			if err := colRows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				_ = colRows.Close()
				t.Fatalf("scan table_info(%s): %v", tbl, err)
			}
			cols[name] = schemaColumnSpec{
				Name:    name,
				Type:    strings.ToUpper(strings.TrimSpace(ctype)),
				NotNull: notnull,
				Default: dflt.String,
				HasDef:  dflt.Valid,
				PK:      pk,
			}
		}
		if err := colRows.Err(); err != nil {
			_ = colRows.Close()
			t.Fatalf("table_info(%s) err: %v", tbl, err)
		}
		_ = colRows.Close()
		snap.Tables[tbl] = cols
	}

	idxRows, err := db.QueryContext(ctx, `SELECT name, sql FROM sqlite_master WHERE type = 'index' AND sql IS NOT NULL ORDER BY name`)
	if err != nil {
		t.Fatalf("query indexes: %v", err)
	}
	for idxRows.Next() {
		var name, sqlText string
		if err := idxRows.Scan(&name, &sqlText); err != nil {
			_ = idxRows.Close()
			t.Fatalf("scan index: %v", err)
		}
		snap.Indexes[name] = normalizeIndexDDL(sqlText)
	}
	if err := idxRows.Err(); err != nil {
		_ = idxRows.Close()
		t.Fatalf("index rows err: %v", err)
	}
	_ = idxRows.Close()
	return snap
}

// TestSchemaV4Invariants verifies store.Open creates schema v4 with all 15 expected
// tables, WITHOUT ROWID hole tables, FTS5 trigram search, and critical indexes.
func TestSchemaV4Invariants(t *testing.T) {
	ctx := context.Background()

	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:): %v", err)
	}
	defer func() { _ = st.Close() }()

	var userVer int
	if err := st.writeDB.QueryRowContext(ctx, `PRAGMA user_version;`).Scan(&userVer); err != nil {
		t.Fatalf("query user_version: %v", err)
	}
	if userVer != CurrentSchemaVersion {
		t.Fatalf("user_version = %d, want %d", userVer, CurrentSchemaVersion)
	}

	got := inspectSQLiteSchema(t, ctx, st.writeDB)
	wantTables := []string{
		"account_meta",
		"channel_sync_state",
		"conversations",
		"directory_meta",
		"folders",
		"group_members",
		"history_holes",
		"history_threads",
		"media_assets",
		"messages",
		"messages_fts",
		"peer_access_hashes",
		"sync_state",
		"topics",
		"users",
	}
	gotTables := make([]string, 0, len(got.Tables))
	for k := range got.Tables {
		gotTables = append(gotTables, k)
	}
	sort.Strings(gotTables)
	if !reflect.DeepEqual(gotTables, wantTables) {
		t.Fatalf("tables = %v, want %v", gotTables, wantTables)
	}

	for _, idxName := range []string{
		"idx_conversations_order",
		"idx_conversations_membership",
		"idx_messages_timeline",
		"idx_messages_nonchannel_msgid",
		"idx_messages_session_sub_msgid",
		"idx_messages_poll_id",
		"idx_messages_sender_latest",
		"idx_media_lru",
		"idx_topics_anchor",
	} {
		if _, ok := got.Indexes[idxName]; !ok {
			t.Errorf("missing required index %q", idxName)
		}
	}

	for _, tbl := range []string{"history_threads", "history_holes"} {
		var tblSQL string
		if err := st.writeDB.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, tbl).Scan(&tblSQL); err != nil {
			t.Fatalf("query DDL for %s: %v", tbl, err)
		}
		if !strings.Contains(strings.ToUpper(tblSQL), "WITHOUT ROWID") {
			t.Errorf("table %s must be WITHOUT ROWID, got: %s", tbl, tblSQL)
		}
	}

	var ftsSQL string
	if err := st.writeDB.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'messages_fts'`).Scan(&ftsSQL); err != nil {
		t.Fatalf("query DDL for messages_fts: %v", err)
	}
	if !strings.Contains(strings.ToLower(ftsSQL), "fts5") || !strings.Contains(strings.ToLower(ftsSQL), "trigram") {
		t.Errorf("messages_fts must use fts5 trigram tokenizer, got: %s", ftsSQL)
	}
}
