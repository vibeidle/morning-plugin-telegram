package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "telegram.db")
	st, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestOpenSchemaAll13TablesAndPragmas(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "telegram.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	info, err := os.Stat(dbPath)
	if err != nil || info.Mode().Perm() != config.FilePerm {
		t.Fatalf("db perm = %v, err = %v", info.Mode().Perm(), err)
	}

	var mode string
	if err := st.DB().QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if strings.ToLower(mode) != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}

	var fk int
	if err := st.DB().QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys = (%d, %v), want (1, nil)", fk, err)
	}

	expectedTables := []string{
		"account_meta",
		"directory_meta",
		"sync_state",
		"channel_sync_state",
		"peer_access_hashes",
		"folders",
		"conversations",
		"group_members",
		"topics",
		"users",
		"messages",
		"messages_fts",
		"media_assets",
	}
	for _, tbl := range expectedTables {
		var name string
		err := st.DB().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, tbl).Scan(&name)
		if err != nil {
			t.Errorf("missing expected table %q: %v", tbl, err)
		}
	}

	// Verify topics.unread_count column works end-to-end.
	if err := st.UpsertTopic(ctx, TopicRecord{
		SessionID:    "-1001234567890",
		SubsessionID: "topic:12",
		AnchorMsgID:  12,
		Title:        "Deployments",
		UnreadCount:  7,
	}); err != nil {
		t.Fatalf("UpsertTopic: %v", err)
	}
	topics, err := st.ListTopics(ctx, "-1001234567890", 10)
	if err != nil || len(topics) != 1 || topics[0].UnreadCount != 7 {
		t.Fatalf("ListTopics = (%+v, %v), want 1 topic with unreadCount=7", topics, err)
	}
}

func TestUpsertMessageC5StableRowIDAndCleanFTS(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	id1, inserted1, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID:   "12345",
		MsgID:       100,
		TimestampMS: 1000,
		MsgType:     "text",
		Visible:     true,
		Content:     "original alpha phrase",
	})
	if err != nil {
		t.Fatalf("insert UpsertMessage: %v", err)
	}
	if !inserted1 || id1 <= 0 {
		t.Fatalf("got (id=%d, inserted=%v), want (>0, true)", id1, inserted1)
	}

	// Update same (session_id, msg_id): id MUST stay identical and FTS must have no orphan rowids.
	id2, inserted2, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID:   "12345",
		MsgID:       100,
		TimestampMS: 1000,
		EditDateMS:  2000,
		MsgType:     "text",
		Visible:     true,
		Content:     "edited omega sentence",
	})
	if err != nil {
		t.Fatalf("update UpsertMessage: %v", err)
	}
	if inserted2 {
		t.Fatalf("expected inserted=false on update")
	}
	if id2 != id1 {
		t.Fatalf("C5 violation: messages.id changed from %d to %d on upsert", id1, id2)
	}

	var ftsCount int
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages_fts`).Scan(&ftsCount); err != nil {
		t.Fatalf("count messages_fts: %v", err)
	}
	if ftsCount != 1 {
		t.Fatalf("messages_fts count = %d, want 1 (orphan rowid leak!)", ftsCount)
	}
	var ftsRowID int64
	if err := st.DB().QueryRowContext(ctx, `SELECT rowid FROM messages_fts`).Scan(&ftsRowID); err != nil {
		t.Fatalf("select rowid messages_fts: %v", err)
	}
	if ftsRowID != id1 {
		t.Fatalf("messages_fts rowid = %d, want %d", ftsRowID, id1)
	}

	oldHits, err := st.SearchMessages(ctx, SearchOptions{Query: "alpha"})
	if err != nil || len(oldHits) != 0 {
		t.Fatalf("old text should not match after update, got %+v, err=%v", oldHits, err)
	}
	newHits, err := st.SearchMessages(ctx, SearchOptions{Query: "omega"})
	if err != nil || len(newHits) != 1 || newHits[0].ID != id1 {
		t.Fatalf("new text should match stable id=%d, got %+v, err=%v", id1, newHits, err)
	}
}

func TestDeleteNonChannelMessagesPartialIndexAndIsolation(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Verify EXPLAIN QUERY PLAN uses partial index idx_messages_nonchannel_msgid on the exact production SQL.
	rows, err := st.DB().QueryContext(ctx,
		"EXPLAIN QUERY PLAN "+deleteNonChannelSelectSQL(2),
		42, 43,
	)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	var planLines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			_ = rows.Close()
			t.Fatalf("scan plan: %v", err)
		}
		planLines = append(planLines, detail)
	}
	_ = rows.Close()
	plan := strings.Join(planLines, "\n")
	if !strings.Contains(plan, "idx_messages_nonchannel_msgid") {
		t.Fatalf("expected EXPLAIN QUERY PLAN to use idx_messages_nonchannel_msgid, got:\n%s", plan)
	}

	// Insert colliding msg_id=42 in DM (is_channel_box=0), basic chat (is_channel_box=0), and supergroup (is_channel_box=1).
	dmID, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID: "1001", MsgID: 42, IsChannelBox: false, TimestampMS: 100, MsgType: "text", Visible: true, Content: "dm secret message",
	})
	if err != nil {
		t.Fatalf("insert dm: %v", err)
	}
	chatID, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID: "-2002", MsgID: 42, IsChannelBox: false, TimestampMS: 200, MsgType: "text", Visible: true, Content: "basic group message",
	})
	if err != nil {
		t.Fatalf("insert chat: %v", err)
	}
	chID, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID: "-1001234567890", MsgID: 42, IsChannelBox: true, TimestampMS: 300, MsgType: "text", Visible: true, Content: "supergroup message stays",
	})
	if err != nil {
		t.Fatalf("insert supergroup: %v", err)
	}

	deleted, err := st.DeleteNonChannelMessages(ctx, []int64{42, 9999})
	if err != nil {
		t.Fatalf("DeleteNonChannelMessages: %v", err)
	}
	if len(deleted) != 2 {
		t.Fatalf("deleted count = %d (%+v), want 2", len(deleted), deleted)
	}

	// DM and basic chat messages must be hidden & removed from FTS.
	for _, tc := range []struct {
		sess string
		id   int64
	}{{"1001", dmID}, {"-2002", chatID}} {
		m, ok, err := st.GetMessage(ctx, tc.sess, 42)
		if err != nil || !ok {
			t.Fatalf("GetMessage(%s, 42) = (%+v, %v, %v)", tc.sess, m, ok, err)
		}
		if m.Visible || !m.IsDeleted {
			t.Errorf("expected %s/42 to be soft-deleted, got visible=%v is_deleted=%v", tc.sess, m.Visible, m.IsDeleted)
		}
		var cnt int
		if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages_fts WHERE rowid = ?`, tc.id).Scan(&cnt); err != nil || cnt != 0 {
			t.Errorf("expected FTS rowid %d removed, got cnt=%d err=%v", tc.id, cnt, err)
		}
	}

	// Supergroup message with same msg_id=42 MUST remain visible and searchable!
	sg, ok, err := st.GetMessage(ctx, "-1001234567890", 42)
	if err != nil || !ok || !sg.Visible || sg.IsDeleted {
		t.Fatalf("supergroup message 42 was wrongly modified: (%+v, %v, %v)", sg, ok, err)
	}
	hits, err := st.SearchMessages(ctx, SearchOptions{Query: "supergroup"})
	if err != nil || len(hits) != 1 || hits[0].ID != chID {
		t.Fatalf("supergroup message should still be searchable, got %+v, err=%v", hits, err)
	}
}

func TestSearchMessagesFTS5AndEscapedLIKE(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	msgs := []MessageRecord{
		{SessionID: "1", MsgID: 1, TimestampMS: 100, MsgType: "text", Visible: true, Content: "Deploying morning-plugin-telegram v1.0"},
		{SessionID: "1", MsgID: 2, TimestampMS: 200, MsgType: "text", Visible: true, Content: "中文全量消息搜索测试"},
		{SessionID: "1", MsgID: 3, TimestampMS: 300, MsgType: "text", Visible: true, Content: "100% ready"},
		{SessionID: "1", MsgID: 4, TimestampMS: 400, MsgType: "text", Visible: true, Content: "foo_bar token"},
		{SessionID: "1", MsgID: 5, TimestampMS: 500, MsgType: "text", Visible: true, Content: "ordinary text"},
		{SessionID: "1", MsgID: 6, TimestampMS: 600, MsgType: "text", Visible: false, IsDeleted: true, Content: "hidden morning-plugin-telegram 100%"},
	}
	for _, m := range msgs {
		if _, _, err := st.UpsertMessage(ctx, m); err != nil {
			t.Fatalf("insert msg %d: %v", m.MsgID, err)
		}
	}

	// >=3 runes English trigram with punctuation.
	got, err := st.SearchMessages(ctx, SearchOptions{Query: "morning-plugin"})
	if err != nil || len(got) != 1 || got[0].MsgID != 1 {
		t.Fatalf("trigram English search = (%+v, %v), want msg 1", got, err)
	}

	// >=3 runes CJK trigram.
	got, err = st.SearchMessages(ctx, SearchOptions{Query: "消息搜索"})
	if err != nil || len(got) != 1 || got[0].MsgID != 2 {
		t.Fatalf("trigram CJK search = (%+v, %v), want msg 2", got, err)
	}

	// <3 runes LIKE with '%' MUST be escaped (only match msg 3, NOT all messages!).
	got, err = st.SearchMessages(ctx, SearchOptions{Query: "%"})
	if err != nil || len(got) != 1 || got[0].MsgID != 3 {
		t.Fatalf("escaped %% search = (%+v, %v), want only msg 3", got, err)
	}

	// <3 runes LIKE with '_' MUST be escaped (only match msg 4, NOT every message!).
	got, err = st.SearchMessages(ctx, SearchOptions{Query: "_"})
	if err != nil || len(got) != 1 || got[0].MsgID != 4 {
		t.Fatalf("escaped _ search = (%+v, %v), want only msg 4", got, err)
	}

	// <3 runes 2-char CJK LIKE.
	got, err = st.SearchMessages(ctx, SearchOptions{Query: "中文"})
	if err != nil || len(got) != 1 || got[0].MsgID != 2 {
		t.Fatalf("2-rune CJK LIKE search = (%+v, %v), want msg 2", got, err)
	}
}

func TestDirectorySeqProjectionAndResetKeepBinding(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if err := st.UpsertAccountMeta(ctx, AccountMeta{
		AccountID: "user:987654",
		BoundTGID: 987654,
		Username:  "alice",
	}); err != nil {
		t.Fatalf("UpsertAccountMeta: %v", err)
	}

	seq, err := st.DirectorySeq(ctx)
	if err != nil || seq != 1 {
		t.Fatalf("initial directory_seq = (%d, %v), want (1, nil)", seq, err)
	}

	// New group conversation increments directory_seq: 1 -> 2.
	conv := ConversationRecord{
		SessionID: "-1001234567890",
		ChatType:  "supergroup",
		TGID:      1234567890,
		Title:     "Engineering",
		CanPost:   true,
	}
	changed, err := st.UpsertConversation(ctx, conv)
	if err != nil || !changed {
		t.Fatalf("first UpsertConversation = (%v, %v), want (true, nil)", changed, err)
	}
	seq, _ = st.DirectorySeq(ctx)
	if seq != 2 {
		t.Fatalf("directory_seq = %d, want 2", seq)
	}

	// Volatile fields (last_msg, unread, pinned, archived, muted) MUST NOT increment directory_seq.
	conv.LastMsgID = 500
	conv.LastMsgTimeMS = 999999
	conv.LastMsgPreview = "hello"
	conv.UnreadCount = 12
	conv.Pinned = true
	conv.PinnedOrder = 1
	conv.FolderArchive = true
	conv.Muted = true
	changed, err = st.UpsertConversation(ctx, conv)
	if err != nil || changed {
		t.Fatalf("volatile UpsertConversation = (%v, %v), want (false, nil)", changed, err)
	}
	seq, _ = st.DirectorySeq(ctx)
	if seq != 2 {
		t.Fatalf("directory_seq after volatile update = %d, want 2", seq)
	}

	// External Group projection change (title) MUST increment directory_seq: 2 -> 3.
	conv.Title = "Engineering Platform"
	changed, err = st.UpsertConversation(ctx, conv)
	if err != nil || !changed {
		t.Fatalf("title change UpsertConversation = (%v, %v), want (true, nil)", changed, err)
	}
	seq, _ = st.DirectorySeq(ctx)
	if seq != 3 {
		t.Fatalf("directory_seq after title change = %d, want 3", seq)
	}

	// User contact projection change: 3 -> 4, identical re-upsert keeps 4.
	u := UserRecord{UserID: "1001", IsContact: true, FirstName: "Bob"}
	changed, err = st.UpsertUser(ctx, u)
	if err != nil || !changed {
		t.Fatalf("first UpsertUser = (%v, %v)", changed, err)
	}
	changed, err = st.UpsertUser(ctx, u)
	if err != nil || changed {
		t.Fatalf("identical UpsertUser = (%v, %v), want (false, nil)", changed, err)
	}
	seq, _ = st.DirectorySeq(ctx)
	if seq != 4 {
		t.Fatalf("directory_seq = %d, want 4", seq)
	}

	// Add message & members before reset.
	if _, err := st.ReplaceGroupMembers(ctx, conv.SessionID, []GroupMemberRecord{{UserID: "1001", Role: "admin"}}); err != nil {
		t.Fatalf("ReplaceGroupMembers: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID: conv.SessionID, MsgID: 1, IsChannelBox: true, TimestampMS: 100, MsgType: "text", Visible: true, Content: "hello world",
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}

	seqBeforeReset, _ := st.DirectorySeq(ctx)
	newSeq, err := st.ResetKeepBinding(ctx)
	if err != nil {
		t.Fatalf("ResetKeepBinding: %v", err)
	}
	if newSeq != seqBeforeReset+1 {
		t.Fatalf("ResetKeepBinding seq = %d, want %d", newSeq, seqBeforeReset+1)
	}

	// Verify bound_tg_id preserved while business tables are empty.
	meta, ok, err := st.GetAccountMeta(ctx)
	if err != nil || !ok || meta.BoundTGID != 987654 {
		t.Fatalf("account_meta after reset = (%+v, %v, %v), want bound_tg_id=987654", meta, ok, err)
	}
	stats, err := st.Stats(ctx)
	if err != nil || stats.SessionCount != 0 || stats.MessageCount != 0 {
		t.Fatalf("stats after reset = (%+v, %v), want zeroes", stats, err)
	}
}

func TestGotdUpdatesAndPeersAdapters(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	const selfID int64 = 987654
	if err := st.UpsertAccountMeta(ctx, AccountMeta{
		AccountID: "user:987654",
		BoundTGID: selfID,
	}); err != nil {
		t.Fatalf("UpsertAccountMeta: %v", err)
	}

	upd := NewUpdatesAdapter(st)
	ps := NewPeersStorage(st)

	// Uninitialized state checks.
	if _, found, err := upd.GetState(ctx, selfID); err != nil || found {
		t.Fatalf("uninitialized GetState = (%v, %v), want (false, nil)", found, err)
	}
	if err := upd.SetPts(ctx, selfID, 10); err == nil {
		t.Fatalf("expected SetPts error before SetState")
	}
	if err := upd.SetChannelPts(ctx, selfID, 555, 1); err == nil {
		t.Fatalf("expected SetChannelPts error before SetState")
	}
	if err := upd.ForEachChannels(ctx, selfID, func(context.Context, int64, int) error { return nil }); err == nil {
		t.Fatalf("expected ForEachChannels error before SetState")
	}

	// Save access hashes before SetState.
	if err := upd.SetChannelAccessHash(ctx, selfID, 555, 999888); err != nil {
		t.Fatalf("SetChannelAccessHash: %v", err)
	}
	if err := upd.SetUserAccessHash(ctx, selfID, 1001, 777666); err != nil {
		t.Fatalf("SetUserAccessHash: %v", err)
	}

	// Initialize state.
	initState := updates.State{Pts: 10, Qts: 2, Date: 1700000000, Seq: 3}
	if err := upd.SetState(ctx, selfID, initState); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	gotState, found, err := upd.GetState(ctx, selfID)
	if err != nil || !found || gotState != initState {
		t.Fatalf("GetState = (%+v, %v, %v), want (%+v, true, nil)", gotState, found, err, initState)
	}

	// Individual setters.
	if err := upd.SetPts(ctx, selfID, 11); err != nil {
		t.Fatalf("SetPts: %v", err)
	}
	if err := upd.SetQts(ctx, selfID, 3); err != nil {
		t.Fatalf("SetQts: %v", err)
	}
	if err := upd.SetDate(ctx, selfID, 1700000010); err != nil {
		t.Fatalf("SetDate: %v", err)
	}
	if err := upd.SetSeq(ctx, selfID, 4); err != nil {
		t.Fatalf("SetSeq: %v", err)
	}
	if err := upd.SetDateSeq(ctx, selfID, 1700000020, 5); err != nil {
		t.Fatalf("SetDateSeq: %v", err)
	}
	gotState, found, err = upd.GetState(ctx, selfID)
	wantState := updates.State{Pts: 11, Qts: 3, Date: 1700000020, Seq: 5}
	if err != nil || !found || gotState != wantState {
		t.Fatalf("GetState after updates = (%+v, %v, %v), want %+v", gotState, found, err, wantState)
	}

	// Channel pts + re-entrant ForEachChannels (callback calls SetChannelPts without deadlock!).
	if err := upd.SetChannelPts(ctx, selfID, 555, 20); err != nil {
		t.Fatalf("SetChannelPts(555): %v", err)
	}
	if err := upd.SetChannelPts(ctx, selfID, 666, 30); err != nil {
		t.Fatalf("SetChannelPts(666): %v", err)
	}
	visited := map[int64]int{}
	err = upd.ForEachChannels(ctx, selfID, func(ctx context.Context, channelID int64, pts int) error {
		visited[channelID] = pts
		// Re-entrant write inside callback must not deadlock on single-conn SQLite.
		return upd.SetChannelPts(ctx, selfID, channelID, pts+1)
	})
	if err != nil {
		t.Fatalf("ForEachChannels: %v", err)
	}
	if visited[555] != 20 || visited[666] != 30 {
		t.Fatalf("visited = %+v", visited)
	}
	if pts, ok, err := upd.GetChannelPts(ctx, selfID, 555); err != nil || !ok || pts != 21 {
		t.Fatalf("GetChannelPts(555) = (%d, %v, %v), want (21, true, nil)", pts, ok, err)
	}

	// Re-calling SetState resets channel pts while preserving channel access hash.
	if err := upd.SetState(ctx, selfID, initState); err != nil {
		t.Fatalf("second SetState: %v", err)
	}
	if _, ok, err := upd.GetChannelPts(ctx, selfID, 555); err != nil || ok {
		t.Fatalf("expected channel pts cleared after SetState, got (%v, %v)", ok, err)
	}
	if hash, ok, err := upd.GetChannelAccessHash(ctx, selfID, 555); err != nil || !ok || hash != 999888 {
		t.Fatalf("channel access hash must survive SetState: (%d, %v, %v)", hash, ok, err)
	}

	// Cross-visibility with peers.Storage.
	chVal, ok, err := ps.Find(ctx, peers.Key{Prefix: "channel_", ID: 555})
	if err != nil || !ok || chVal.AccessHash != 999888 {
		t.Fatalf("peers.Storage.Find channel 555 = (%+v, %v, %v)", chVal, ok, err)
	}
	uKey := peers.Key{Prefix: "users_", ID: 2002}
	uVal := peers.Value{AccessHash: 444333}
	if err := ps.Save(ctx, uKey, uVal); err != nil {
		t.Fatalf("peers.Storage.Save: %v", err)
	}
	if hash, ok, err := upd.GetUserAccessHash(ctx, selfID, 2002); err != nil || !ok || hash != 444333 {
		t.Fatalf("updates.GetUserAccessHash(2002) = (%d, %v, %v)", hash, ok, err)
	}

	if err := ps.SavePhone(ctx, "+8613800138000", uKey); err != nil {
		t.Fatalf("SavePhone: %v", err)
	}
	gotKey, gotVal, found, err := ps.FindPhone(ctx, "+8613800138000")
	if err != nil || !found || gotKey != uKey || gotVal != uVal {
		t.Fatalf("FindPhone = (%+v, %+v, %v, %v)", gotKey, gotVal, found, err)
	}

	if h, err := ps.GetContactsHash(ctx); err != nil || h != 0 {
		t.Fatalf("initial GetContactsHash = (%d, %v)", h, err)
	}
	if err := ps.SaveContactsHash(ctx, 123456789); err != nil {
		t.Fatalf("SaveContactsHash: %v", err)
	}
	if h, err := ps.GetContactsHash(ctx); err != nil || h != 123456789 {
		t.Fatalf("GetContactsHash = (%d, %v), want 123456789", h, err)
	}
}

type fakeUpdatesAPI struct {
	getStateCalls atomic.Int32
	onGetState    func()
}

func (f *fakeUpdatesAPI) UpdatesGetState(context.Context) (*tg.UpdatesState, error) {
	f.getStateCalls.Add(1)
	if f.onGetState != nil {
		f.onGetState()
	}
	return &tg.UpdatesState{Pts: 99, Qts: 9, Date: 1700009999, Seq: 9}, nil
}

func (f *fakeUpdatesAPI) UpdatesGetDifference(context.Context, *tg.UpdatesGetDifferenceRequest) (tg.UpdatesDifferenceClass, error) {
	return nil, errors.New("unexpected UpdatesGetDifference")
}

func (f *fakeUpdatesAPI) UpdatesGetChannelDifference(context.Context, *tg.UpdatesGetChannelDifferenceRequest) (tg.UpdatesChannelDifferenceClass, error) {
	return nil, errors.New("unexpected UpdatesGetChannelDifference")
}

func TestUpdatesAdapterSQLiteReadErrorPropagatesWithoutReset(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "telegram.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const selfID int64 = 987654
	if err := st.UpsertAccountMeta(ctx, AccountMeta{
		AccountID: "user:987654",
		BoundTGID: selfID,
	}); err != nil {
		t.Fatalf("UpsertAccountMeta: %v", err)
	}

	upd := NewUpdatesAdapter(st)
	if err := upd.SetState(ctx, selfID, updates.State{Pts: 10, Qts: 2, Date: 1700000000, Seq: 3}); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	if err := upd.SetChannelAccessHash(ctx, selfID, 555, 999888); err != nil {
		t.Fatalf("SetChannelAccessHash: %v", err)
	}
	if err := upd.SetChannelPts(ctx, selfID, 555, 20); err != nil {
		t.Fatalf("SetChannelPts: %v", err)
	}

	// Release st's idle connections (both writer and reader pools) so the second connection can acquire WAL EXCLUSIVE locking mode.
	st.DB().SetMaxIdleConns(0)
	if st.readDB != nil && st.readDB != st.writeDB {
		st.readDB.SetMaxIdleConns(0)
	}

	// Acquire an exclusive lock on the same SQLite DB from a second connection to force genuine SQLITE_BUSY on reads.
	blocker, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open blocker conn: %v", err)
	}
	defer func() { _ = blocker.Close() }()

	blockerConn, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatalf("blocker.Conn: %v", err)
	}
	defer func() { _ = blockerConn.Close() }()

	if _, err := blockerConn.ExecContext(ctx, `PRAGMA locking_mode=EXCLUSIVE;`); err != nil {
		t.Fatalf("PRAGMA locking_mode=EXCLUSIVE: %v", err)
	}
	if _, err := blockerConn.ExecContext(ctx, `BEGIN EXCLUSIVE; UPDATE directory_meta SET updated_at = updated_at WHERE id = 1;`); err != nil {
		t.Fatalf("BEGIN EXCLUSIVE write: %v", err)
	}
	var unlocked atomic.Bool
	unlockBlocker := func() {
		if unlocked.Swap(true) {
			return
		}
		_, _ = blockerConn.ExecContext(context.Background(), `ROLLBACK;`)
		_, _ = blockerConn.ExecContext(context.Background(), `PRAGMA locking_mode=NORMAL;`)
		_ = blockerConn.Close()
		_ = blocker.Close()
	}
	defer unlockBlocker()

	// All adapter read methods must surface the SQLite error rather than folding it to (found=false, err=nil).
	if _, found, err := upd.GetState(ctx, selfID); err == nil || found {
		t.Fatalf("GetState under exclusive lock = (found=%v, err=%v), want non-nil error", found, err)
	}
	if _, found, err := upd.GetChannelPts(ctx, selfID, 555); err == nil || found {
		t.Fatalf("GetChannelPts under exclusive lock = (found=%v, err=%v), want non-nil error", found, err)
	}
	if _, found, err := upd.GetChannelAccessHash(ctx, selfID, 555); err == nil || found {
		t.Fatalf("GetChannelAccessHash under exclusive lock = (found=%v, err=%v), want non-nil error", found, err)
	}
	if _, found, err := upd.GetUserAccessHash(ctx, selfID, 1001); err == nil || found {
		t.Fatalf("GetUserAccessHash under exclusive lock = (found=%v, err=%v), want non-nil error", found, err)
	}

	// Running a real gotd updates.Manager with Forget=false under lock must abort without calling
	// UpdatesGetState and without wiping persisted pts / channel_sync_state.
	api := &fakeUpdatesAPI{onGetState: unlockBlocker}
	mgr := updates.New(updates.Config{
		Handler:          telegram.UpdateHandlerFunc(func(context.Context, tg.UpdatesClass) error { return nil }),
		Storage:          upd,
		AccessHasher:     upd,
		UserAccessHasher: upd,
	})
	if err := mgr.Run(ctx, api, selfID, updates.AuthOptions{Forget: false}); err == nil {
		t.Fatalf("expected updates.Manager.Run to return error while SQLite is locked")
	}
	if calls := api.getStateCalls.Load(); calls != 0 {
		t.Fatalf("UpdatesGetState called %d times under read failure, want 0", calls)
	}

	// Release exclusive lock and verify original user pts (10) and channel 555 pts (20) are intact.
	unlockBlocker()
	stAfter, found, err := upd.GetState(ctx, selfID)
	if err != nil || !found || stAfter.Pts != 10 {
		t.Fatalf("GetState after unlock = (%+v, %v, %v), want pts=10", stAfter, found, err)
	}
	chPts, found, err := upd.GetChannelPts(ctx, selfID, 555)
	if err != nil || !found || chPts != 20 {
		t.Fatalf("GetChannelPts(555) after unlock = (%d, %v, %v), want pts=20", chPts, found, err)
	}
}

func TestDirectorySeqM2NonDirectoryUsersAndPartialMembers(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	assertSeq := func(want int64) {
		t.Helper()
		got, err := st.DirectorySeq(ctx)
		if err != nil {
			t.Fatalf("DirectorySeq: %v", err)
		}
		if got != want {
			t.Fatalf("directory_seq = %d, want %d", got, want)
		}
	}

	assertSeq(1)

	// 1. Non-contact user without DM must NOT bump directory_seq on insert or rename.
	changed, err := st.UpsertUser(ctx, UserRecord{UserID: "101", IsContact: false, FirstName: "Stranger"})
	if err != nil || changed {
		t.Fatalf("stranger insert = (%v, %v), want (false, nil)", changed, err)
	}
	assertSeq(1)

	changed, err = st.UpsertUser(ctx, UserRecord{UserID: "101", IsContact: false, FirstName: "StrangerRenamed"})
	if err != nil || changed {
		t.Fatalf("stranger rename = (%v, %v), want (false, nil)", changed, err)
	}
	assertSeq(1)

	// 2. Promoting stranger to contact MUST bump directory_seq, and subsequent contact rename bumps it too.
	changed, err = st.UpsertUser(ctx, UserRecord{UserID: "101", IsContact: true, FirstName: "StrangerRenamed"})
	if err != nil || !changed {
		t.Fatalf("stranger->contact = (%v, %v), want (true, nil)", changed, err)
	}
	assertSeq(2)

	changed, err = st.UpsertUser(ctx, UserRecord{UserID: "101", IsContact: true, FirstName: "Alice"})
	if err != nil || !changed {
		t.Fatalf("contact rename = (%v, %v), want (true, nil)", changed, err)
	}
	assertSeq(3)

	// 3. Stranger gaining a private DM enters directory via UpsertConversation; subsequent rename bumps directory_seq.
	changed, err = st.UpsertUser(ctx, UserRecord{UserID: "102", IsContact: false, FirstName: "Bob"})
	if err != nil || changed {
		t.Fatalf("stranger 102 insert = (%v, %v), want (false, nil)", changed, err)
	}
	assertSeq(3)

	changed, err = st.UpsertConversation(ctx, ConversationRecord{
		SessionID:  "102",
		ChatType:   "private",
		TGID:       102,
		PeerUserID: "102",
		Title:      "Bob",
		CanPost:    true,
	})
	if err != nil || !changed {
		t.Fatalf("create DM for 102 = (%v, %v), want (true, nil)", changed, err)
	}
	assertSeq(4)

	changed, err = st.UpsertUser(ctx, UserRecord{UserID: "102", IsContact: false, FirstName: "Bob Lin"})
	if err != nil || !changed {
		t.Fatalf("DM peer rename = (%v, %v), want (true, nil)", changed, err)
	}
	assertSeq(5)

	// 4. Supergroup with MembersPartial=true: replacing local members MUST NOT bump directory_seq.
	changed, err = st.UpsertConversation(ctx, ConversationRecord{
		SessionID:      "-1001234567890",
		ChatType:       "supergroup",
		TGID:           1234567890,
		Title:          "Large Group",
		MemberCount:    42,
		MembersPartial: true,
		CanPost:        true,
	})
	if err != nil || !changed {
		t.Fatalf("create partial supergroup = (%v, %v), want (true, nil)", changed, err)
	}
	assertSeq(6)

	changed, err = st.ReplaceGroupMembers(ctx, "-1001234567890", []GroupMemberRecord{{UserID: "101"}})
	if err != nil || changed {
		t.Fatalf("partial supergroup members [101] = (%v, %v), want (false, nil)", changed, err)
	}
	assertSeq(6)

	changed, err = st.ReplaceGroupMembers(ctx, "-1001234567890", []GroupMemberRecord{{UserID: "102"}})
	if err != nil || changed {
		t.Fatalf("partial supergroup members [102] = (%v, %v), want (false, nil)", changed, err)
	}
	assertSeq(6)

	// 5. Full-member group (MembersPartial=false): incomplete member count does not bump, complete roster bumps,
	// identical complete roster does not bump, member swap on complete roster bumps.
	changed, err = st.UpsertConversation(ctx, ConversationRecord{
		SessionID:      "-420001",
		ChatType:       "group",
		TGID:           420001,
		Title:          "Small Team",
		MemberCount:    2,
		MembersPartial: false,
		CanPost:        true,
	})
	if err != nil || !changed {
		t.Fatalf("create small group = (%v, %v), want (true, nil)", changed, err)
	}
	assertSeq(7)

	changed, err = st.ReplaceGroupMembers(ctx, "-420001", []GroupMemberRecord{{UserID: "101"}})
	if err != nil || changed {
		t.Fatalf("incomplete roster (1/2) = (%v, %v), want (false, nil)", changed, err)
	}
	assertSeq(7)

	changed, err = st.ReplaceGroupMembers(ctx, "-420001", []GroupMemberRecord{{UserID: "101", Role: "admin"}, {UserID: "102"}})
	if err != nil || !changed {
		t.Fatalf("complete roster (2/2) = (%v, %v), want (true, nil)", changed, err)
	}
	assertSeq(8)

	changed, err = st.ReplaceGroupMembers(ctx, "-420001", []GroupMemberRecord{{UserID: "102"}, {UserID: "101", Role: "admin"}})
	if err != nil || changed {
		t.Fatalf("identical complete roster = (%v, %v), want (false, nil)", changed, err)
	}
	assertSeq(8)

	changed, err = st.ReplaceGroupMembers(ctx, "-420001", []GroupMemberRecord{{UserID: "101", Role: "admin"}, {UserID: "103"}})
	if err != nil || !changed {
		t.Fatalf("changed complete roster = (%v, %v), want (true, nil)", changed, err)
	}
	assertSeq(9)
}

func TestFindMessageByPollID(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "poll.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID:    "-1001987654321",
		MsgID:        301,
		IsChannelBox: true,
		MsgType:      "other",
		Visible:      true,
		Content:      "[Poll] Lunch?",
		PayloadJSON:  `{"telegram":{"views":500,"poll":{"pollId":"9001","question":"Lunch?"}}}`,
	}); err != nil {
		t.Fatalf("UpsertMessage channel post: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID:    "-1001987654322",
		MsgID:        800,
		IsChannelBox: true,
		MsgType:      "other",
		Visible:      true,
		Content:      "[Poll] Lunch?",
		PayloadJSON:  `{"telegram":{"poll":{"pollId":"9001","question":"Lunch?"}}}`,
	}); err != nil {
		t.Fatalf("UpsertMessage discussion root: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID:   "10001",
		MsgID:       104,
		MsgType:     "other",
		Visible:     false,
		IsDeleted:   true,
		Content:     "[Poll] Deleted",
		PayloadJSON: `{"telegram":{"poll":{"pollId":"9001","question":"Deleted"}}}`,
	}); err != nil {
		t.Fatalf("UpsertMessage deleted: %v", err)
	}

	gotAll, err := st.FindMessagesByPollID(ctx, "9001")
	if err != nil || len(gotAll) != 2 {
		t.Fatalf("FindMessagesByPollID(9001) = (%d, %v), want 2 visible copies", len(gotAll), err)
	}
	if gotAll[0].SessionID != "-1001987654321" || gotAll[0].MsgID != 301 || gotAll[1].SessionID != "-1001987654322" || gotAll[1].MsgID != 800 {
		t.Fatalf("unexpected FindMessagesByPollID copies: %+v", gotAll)
	}
	got, ok, err := st.FindMessageByPollID(ctx, "9001")
	if err != nil || !ok || got.SessionID != "-1001987654321" || got.MsgID != 301 {
		t.Fatalf("FindMessageByPollID(9001) = (%+v, %v, %v)", got, ok, err)
	}
	if _, ok, err := st.FindMessageByPollID(ctx, "9999"); err != nil || ok {
		t.Fatalf("FindMessageByPollID(missing) = (%v, %v), want (false, nil)", ok, err)
	}
}
