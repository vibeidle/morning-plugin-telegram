package store

import (
	"context"
	"database/sql"
	"errors"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/telegram/updates"
	_ "modernc.org/sqlite"
)

func TestV4MigrationFromV2UserAndBotHolesAndExplainPlan(t *testing.T) {
	ctx := context.Background()

	t.Run("user_db_seeds_holes_including_tail_and_resets_topics_synced_at", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "v2-user-upgrade.db")
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open raw: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, schemaDDL); err != nil {
			t.Fatalf("base schemaDDL: %v", err)
		}
		for _, colMig := range v2ColumnMigrations {
			if _, err := rawDB.ExecContext(ctx, colMig.DDL); err != nil {
				t.Fatalf("v2 col %s.%s: %v", colMig.Table, colMig.Column, err)
			}
		}
		for _, idxDDL := range v2IndexMigrations {
			if _, err := rawDB.ExecContext(ctx, idxDDL); err != nil {
				t.Fatalf("v2 idx: %v", err)
			}
		}
		// User account (account_id starts with "user:")
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO account_meta (id, account_id, bound_tg_id) VALUES (1, 'user:42', 42)`); err != nil {
			t.Fatalf("seed account_meta: %v", err)
		}
		// 1. Covered non-forum DM: oldest=10, head=50, history_exhausted=0 -> holes [1,9] and [51, MaxHistoryMsgID]
		// 2. Exhausted DM: oldest=10, head=50, history_exhausted=1 -> hole [51, MaxHistoryMsgID] ONLY (M3a)
		// 3. Uncovered/dirty group: head_dirty=1 -> full hole [1, MaxHistoryMsgID]
		// 4. Forum with topic:10 covered [20, 40] -> topic thread 10 has [1,19] & [41, MaxHistoryMsgID], topics_synced_at=0
		if _, err := rawDB.ExecContext(ctx, `
			INSERT INTO conversations (session_id, chat_type, tg_id, title, is_forum, last_msg_id, head_covered_msg_id, oldest_covered_msg_id, history_exhausted, head_dirty)
			VALUES
				('1001', 'private', 1001, 'Covered DM', 0, 50, 50, 10, 0, 0),
				('1002', 'private', 1002, 'Exhausted DM', 0, 50, 50, 10, 1, 0),
				('-1003', 'supergroup', 3, 'Dirty Group', 0, 50, 50, 10, 0, 1),
				('-1004', 'supergroup', 4, 'Forum', 1, 40, 40, 20, 0, 0)
		`); err != nil {
			t.Fatalf("seed conversations: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, `
			INSERT INTO topics (session_id, subsession_id, anchor_msg_id, title, last_reply_msg_id, head_covered_msg_id, oldest_covered_msg_id, history_exhausted)
			VALUES
				('-1004', 'topic:10', 10, 'Topic 10', 40, 40, 20, 0),
				('-1004', 'topic:1', 1, 'General', 35, 35, 5, 1)
		`); err != nil {
			t.Fatalf("seed topics: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, `PRAGMA user_version = 2;`); err != nil {
			t.Fatalf("set user_version=2: %v", err)
		}
		_ = rawDB.Close()

		st, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("Open v2->v4: %v", err)
		}
		defer func() { _ = st.Close() }()

		if ver, err := st.SchemaVersion(ctx); err != nil || ver != 4 {
			t.Fatalf("SchemaVersion = (%d, %v), want 4", ver, err)
		}

		// Assert no redundant idx_history_holes_range exists (NB #12).
		var idxCount int
		if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_history_holes_range'`).Scan(&idxCount); err != nil || idxCount != 0 {
			t.Fatalf("redundant idx_history_holes_range should not exist: count=%d err=%v", idxCount, err)
		}

		// 1. Covered DM: [1,9], [51, MaxHistoryMsgID]
		h1, err := st.ListHoles(ctx, "1001", 0)
		if err != nil || len(h1) != 2 || h1[0] != (HistoryHole{SessionID: "1001", ThreadID: 0, LowerID: 1, UpperID: 9}) || h1[1] != (HistoryHole{SessionID: "1001", ThreadID: 0, LowerID: 51, UpperID: MaxHistoryMsgID}) {
			t.Fatalf("1001 holes = (%+v, %v)", h1, err)
		}
		// 2. Exhausted DM: [51, MaxHistoryMsgID] only (M3a)
		h2, err := st.ListHoles(ctx, "1002", 0)
		if err != nil || len(h2) != 1 || h2[0].LowerID != 51 || h2[0].UpperID != MaxHistoryMsgID {
			t.Fatalf("1002 holes = (%+v, %v), want [51, MaxInt32]", h2, err)
		}
		// 3. Dirty group: [1, MaxHistoryMsgID]
		h3, err := st.ListHoles(ctx, "-1003", 0)
		if err != nil || len(h3) != 1 || h3[0].LowerID != 1 || h3[0].UpperID != MaxHistoryMsgID {
			t.Fatalf("-1003 holes = (%+v, %v), want [1, MaxInt32]", h3, err)
		}
		// 4. Forum topic:10 -> [1,19] and [41, MaxHistoryMsgID]; General (thread 1) -> [36, MaxHistoryMsgID]
		hT10, err := st.ListHoles(ctx, "-1004", 10)
		if err != nil || len(hT10) != 2 || hT10[0].UpperID != 19 || hT10[1].LowerID != 41 || hT10[1].UpperID != MaxHistoryMsgID {
			t.Fatalf("-1004 topic:10 holes = (%+v, %v)", hT10, err)
		}
		hGen, err := st.ListHoles(ctx, "-1004", 1)
		if err != nil || len(hGen) != 1 || hGen[0].LowerID != 36 || hGen[0].UpperID != MaxHistoryMsgID {
			t.Fatalf("-1004 topic:1 holes = (%+v, %v)", hGen, err)
		}
		convForum, _, _ := st.GetConversation(ctx, "-1004")
		if convForum.TopicsSyncedAt != 0 {
			t.Fatalf("forum topics_synced_at = %d, want 0", convForum.TopicsSyncedAt)
		}

		// Verify EXPLAIN QUERY PLAN for bounded older/newer queries (zero SCAN messages).
		planOlder := explainQueryPlan(t, st.readDB, `
			SELECT `+messageSelectCols+`
			FROM messages INDEXED BY idx_messages_session_sub_msgid
			WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0 AND msg_id <= ? AND msg_id >= ?
			ORDER BY msg_id DESC
			LIMIT ?
		`, "1001", "", int64(50), int64(1), 50)
		if !strings.Contains(planOlder, "idx_messages_session_sub_msgid") || strings.Contains(planOlder, "SCAN messages") {
			t.Fatalf("bounded older plan = %q, want idx_messages_session_sub_msgid without SCAN", planOlder)
		}
		planNewer := explainQueryPlan(t, st.readDB, `
			SELECT `+messageSelectCols+`
			FROM messages INDEXED BY idx_messages_session_sub_msgid
			WHERE session_id = ? AND subsession_id = ? AND visible = 1 AND is_deleted = 0 AND msg_id >= ? AND msg_id <= ?
			ORDER BY msg_id ASC
			LIMIT ?
		`, "1001", "", int64(10), int64(100), 50)
		if !strings.Contains(planNewer, "idx_messages_session_sub_msgid") || strings.Contains(planNewer, "SCAN messages") {
			t.Fatalf("bounded newer plan = %q, want idx_messages_session_sub_msgid without SCAN", planNewer)
		}
	})

	t.Run("bot_db_inserts_thread_markers_with_zero_holes", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "v2-bot-upgrade.db")
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open raw: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, schemaDDL); err != nil {
			t.Fatalf("base schemaDDL: %v", err)
		}
		for _, colMig := range v2ColumnMigrations {
			if _, err := rawDB.ExecContext(ctx, colMig.DDL); err != nil {
				t.Fatalf("v2 col: %v", err)
			}
		}
		for _, idxDDL := range v2IndexMigrations {
			if _, err := rawDB.ExecContext(ctx, idxDDL); err != nil {
				t.Fatalf("v2 idx: %v", err)
			}
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO account_meta (id, account_id, bound_tg_id) VALUES (1, 'bot:999', 999)`); err != nil {
			t.Fatalf("seed bot account_meta: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO conversations (session_id, chat_type, tg_id, title, last_msg_id) VALUES ('2001', 'private', 2001, 'Bot DM', 15)`); err != nil {
			t.Fatalf("seed bot conv: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, `PRAGMA user_version = 2;`); err != nil {
			t.Fatalf("set user_version=2: %v", err)
		}
		_ = rawDB.Close()

		st, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("Open bot v2->v4: %v", err)
		}
		defer func() { _ = st.Close() }()

		holes, err := st.ListHoles(ctx, "2001", 0)
		if err != nil || len(holes) != 0 {
			t.Fatalf("bot holes = (%+v, %v), want 0 holes", holes, err)
		}
		var threadCount int
		if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM history_threads WHERE session_id = '2001' AND thread_id = 0`).Scan(&threadCount); err != nil || threadCount != 1 {
			t.Fatalf("bot history_threads marker count = (%d, %v), want 1", threadCount, err)
		}
	})
}

func TestEnsureThreadInitializedReadDBFastPath(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "fastpath.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.EnsureThreadInitialized(ctx, "-100555", 0, true); err != nil {
		t.Fatalf("initial EnsureThreadInitialized: %v", err)
	}

	// Hold an active write transaction open; steady-state EnsureThreadInitialized MUST succeed via readDB without blocking!
	txHeld := make(chan struct{})
	releaseTx := make(chan struct{})
	txDone := make(chan error, 1)
	go func() {
		txDone <- st.WithTx(ctx, func(txCtx context.Context) error {
			if _, err := st.InsertHoleTx(txCtx, "-100999", 0, 1, 10, true); err != nil {
				return err
			}
			close(txHeld)
			<-releaseTx
			return nil
		})
	}()

	select {
	case <-txHeld:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for write tx")
	}

	fastCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := st.EnsureThreadInitialized(fastCtx, "-100555", 0, true); err != nil {
		close(releaseTx)
		t.Fatalf("steady-state EnsureThreadInitialized blocked on writeDB: %v", err)
	}
	close(releaseTx)
	if err := <-txDone; err != nil {
		t.Fatalf("write tx: %v", err)
	}
}

func TestCommitHoleFillNoResurrectionAndIncrementalTopicReplyCount(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sid := "-10088001"
	subID := "topic:10"
	if _, err := st.UpsertConversation(ctx, ConversationRecord{
		SessionID: sid, ChatType: "supergroup", TGID: 88001, Title: "Forum", IsForum: true,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := st.UpsertTopic(ctx, TopicRecord{
		SessionID: sid, SubsessionID: subID, AnchorMsgID: 10, Title: "Topic 10", ReplyCount: 1, LastReplyMsgID: 15,
	}); err != nil {
		t.Fatalf("UpsertTopic: %v", err)
	}
	if err := st.EnsureThreadInitialized(ctx, sid, 10, true); err != nil {
		t.Fatalf("EnsureThreadInitialized: %v", err)
	}
	// Existing locally deleted message 12 and existing visible message 15.
	if _, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID: sid, SubsessionID: subID, MsgID: 12, IsChannelBox: true, TimestampMS: 12000, MsgType: "text", Visible: false, IsDeleted: true, Content: "deleted",
	}); err != nil {
		t.Fatalf("seed deleted 12: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID: sid, SubsessionID: subID, MsgID: 15, IsChannelBox: true, TimestampMS: 15000, MsgType: "text", Visible: true, Content: "existing 15",
	}); err != nil {
		t.Fatalf("seed existing 15: %v", err)
	}

	preGen, err := st.GetThreadHoleGen(ctx, sid, 10, true)
	if err != nil {
		t.Fatalf("GetThreadHoleGen: %v", err)
	}
	// Hole fill returns msg 12 (deleted locally!), msg 15 (already exists), and msg 18 (truly new).
	fillRes, err := st.CommitHoleFill(ctx, HoleFillCommit{
		SessionID:        sid,
		ThreadID:         10,
		IsUser:           true,
		PreGen:           preGen,
		PunchLower:       12,
		PunchUpper:       MaxHistoryMsgID,
		FallbackUpper:    18,
		UpdateTopicMeta:  true,
		InternalTopicID:  subID,
		TopicAnchorMsgID: 10,
		Messages: []MessageRecord{
			{SessionID: sid, SubsessionID: subID, MsgID: 12, IsChannelBox: true, TimestampMS: 12000, MsgType: "text", Visible: true, Content: "resurrected?"},
			{SessionID: sid, SubsessionID: subID, MsgID: 15, IsChannelBox: true, TimestampMS: 15000, MsgType: "text", Visible: true, Content: "existing 15 updated"},
			{SessionID: sid, SubsessionID: subID, MsgID: 18, IsChannelBox: true, SenderName: "Bob", TimestampMS: 18000, MsgType: "text", Visible: true, Content: "new 18"},
		},
	})
	if err != nil {
		t.Fatalf("CommitHoleFill: %v", err)
	}
	if fillRes.NewlyInserted != 1 {
		t.Fatalf("CommitHoleFill newlyInserted = %d, want 1 (only msg 18)", fillRes.NewlyInserted)
	}
	if fillRes.MaxAcceptedVisible == nil || fillRes.MaxAcceptedVisible.MsgID != 18 {
		t.Fatalf("CommitHoleFill MaxAcceptedVisible = %+v, want msg 18", fillRes.MaxAcceptedVisible)
	}
	// NB #6: msg 12 MUST remain is_deleted=1, visible=0!
	m12, ok, err := st.GetMessage(ctx, sid, 12)
	if err != nil || !ok || !m12.IsDeleted || m12.Visible {
		t.Fatalf("NB #6 violation: msg 12 resurrected: (%+v, %v, %v)", m12, ok, err)
	}
	// NB #5: topic reply_count incremented by 1 (1 -> 2), last_reply_msg_id -> 18!
	topic, ok, err := st.GetTopic(ctx, sid, subID)
	if err != nil || !ok || topic.ReplyCount != 2 || topic.LastReplyMsgID != 18 {
		t.Fatalf("NB #5 topic after hole fill = (%+v, %v, %v), want ReplyCount=2, LastReplyMsgID=18", topic, ok, err)
	}
	// M11: Server summary with ReplyCount=10, LastReplyMsgID=100 and 0 local rows -> hole fill inserts 101 -> 10->11, replay stays 11!
	sub2 := "topic:40"
	if err := st.UpsertTopic(ctx, TopicRecord{
		SessionID: sid, SubsessionID: sub2, AnchorMsgID: 40, Title: "Topic 40", ReplyCount: 10, LastReplyMsgID: 100,
	}); err != nil {
		t.Fatalf("UpsertTopic(40): %v", err)
	}
	if err := st.EnsureThreadInitialized(ctx, sid, 40, true); err != nil {
		t.Fatalf("EnsureThreadInitialized(40): %v", err)
	}
	preGen40, _ := st.GetThreadHoleGen(ctx, sid, 40, true)
	res40, err := st.CommitHoleFill(ctx, HoleFillCommit{
		SessionID:        sid,
		ThreadID:         40,
		IsUser:           true,
		PreGen:           preGen40,
		PunchLower:       101,
		PunchUpper:       MaxHistoryMsgID,
		FallbackUpper:    101,
		UpdateTopicMeta:  true,
		InternalTopicID:  sub2,
		TopicAnchorMsgID: 40,
		Messages: []MessageRecord{
			{SessionID: sid, SubsessionID: sub2, MsgID: 101, IsChannelBox: true, SenderName: "Alice", TimestampMS: 101000, MsgType: "text", Visible: true, Content: "reply 101"},
		},
	})
	if err != nil || res40.NewlyInserted != 1 {
		t.Fatalf("CommitHoleFill(40): (%+v, %v)", res40, err)
	}
	t40, ok, _ := st.GetTopic(ctx, sid, sub2)
	if !ok || t40.ReplyCount != 11 || t40.LastReplyMsgID != 101 {
		t.Fatalf("M11 topic 40 after inserting 101 = %+v, want ReplyCount=11 LastReplyMsgID=101", t40)
	}
	// Replaying 101 MUST keep ReplyCount == 11 (idempotent)!
	res40Replay, err := st.CommitHoleFill(ctx, HoleFillCommit{
		SessionID:        sid,
		ThreadID:         40,
		IsUser:           true,
		PreGen:           preGen40,
		UpdateTopicMeta:  true,
		InternalTopicID:  sub2,
		TopicAnchorMsgID: 40,
		Messages: []MessageRecord{
			{SessionID: sid, SubsessionID: sub2, MsgID: 101, IsChannelBox: true, SenderName: "Alice", TimestampMS: 101000, MsgType: "text", Visible: true, Content: "reply 101"},
		},
	})
	if err != nil || res40Replay.NewlyInserted != 0 {
		t.Fatalf("CommitHoleFill(40 replay): (%+v, %v)", res40Replay, err)
	}
	t40After, _, _ := st.GetTopic(ctx, sid, sub2)
	if t40After.ReplyCount != 11 {
		t.Fatalf("M11 topic 40 replay inflated ReplyCount to %d, want 11", t40After.ReplyCount)
	}
	// Hole [1, MaxHistoryMsgID] punched [12, MaxHistoryMsgID] -> [1, 11] remains!
	holes, err := st.ListHoles(ctx, sid, 10)
	if err != nil || len(holes) != 1 || holes[0].LowerID != 1 || holes[0].UpperID != 11 {
		t.Fatalf("holes after fill = (%+v, %v), want [1, 11]", holes, err)
	}
}

func TestBatchSessionAndTopicHistorySummaryIgnoresTailHole(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Session A: initialized, only tail hole [51, MaxHistoryMsgID] -> Exhausted=true (Opus R2 §3 Wave 1b #6)!
	// Session B: initialized, interior hole [1, 10] + tail hole [51, MaxHistoryMsgID] -> Exhausted=false.
	// Session C: uninitialized -> Exhausted=false.
	// Session D: initialized, full hole [1, MaxHistoryMsgID] -> Exhausted=false.
	for _, sid := range []string{"A", "B", "C", "D"} {
		if _, err := st.UpsertConversation(ctx, ConversationRecord{SessionID: sid, ChatType: "private", TGID: 1, Title: sid}); err != nil {
			t.Fatalf("seed conv %s: %v", sid, err)
		}
	}
	for _, s := range []struct {
		sid   string
		msgID int64
		ts    int64
	}{
		{"A", 10, 1000}, {"A", 50, 5000},
		{"B", 20, 2000}, {"B", 50, 5000},
	} {
		if _, _, err := st.UpsertMessage(ctx, MessageRecord{
			SessionID: s.sid, MsgID: s.msgID, TimestampMS: s.ts, MsgType: "text", Visible: true, Content: "x",
		}); err != nil {
			t.Fatalf("seed msg: %v", err)
		}
	}

	_ = st.EnsureThreadInitialized(ctx, "A", 0, true)
	_ = st.RemoveHole(ctx, "A", 0, 1, 50, true) // leaves [51, MaxHistoryMsgID]

	_ = st.EnsureThreadInitialized(ctx, "B", 0, true)
	_ = st.RemoveHole(ctx, "B", 0, 11, 50, true) // leaves [1, 10] and [51, MaxHistoryMsgID]

	_ = st.EnsureThreadInitialized(ctx, "D", 0, true) // leaves [1, MaxHistoryMsgID]

	sum, err := st.BatchSessionHistorySummary(ctx, []string{"A", "B", "C", "D"}, false)
	if err != nil {
		t.Fatalf("BatchSessionHistorySummary: %v", err)
	}
	if !sum["A"].Exhausted || sum["A"].OldestContinuousTimeMS != 1000 {
		t.Fatalf("summary A = %+v, want Exhausted=true Oldest=1000", sum["A"])
	}
	if sum["B"].Exhausted || sum["B"].OldestContinuousTimeMS != 2000 {
		t.Fatalf("summary B = %+v, want Exhausted=false Oldest=2000", sum["B"])
	}
	if sum["C"].Exhausted {
		t.Fatalf("summary C = %+v, want Exhausted=false", sum["C"])
	}
	if sum["D"].Exhausted {
		t.Fatalf("summary D = %+v, want Exhausted=false", sum["D"])
	}

	// Bot mode always reports Exhausted=true.
	botSum, err := st.BatchSessionHistorySummary(ctx, []string{"A", "C"}, true)
	if err != nil || !botSum["A"].Exhausted || !botSum["C"].Exhausted {
		t.Fatalf("bot BatchSessionHistorySummary = (%+v, %v), want all Exhausted=true", botSum, err)
	}
}

func TestUpdatesAdapterBlockChannelPts(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	adapter := NewUpdatesAdapter(st)
	if err := adapter.SetState(ctx, 42, updates.State{Pts: 1, Date: 1}); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	if err := adapter.SetChannelPts(ctx, 42, 777, 100); err != nil {
		t.Fatalf("initial SetChannelPts: %v", err)
	}
	// Block channel 777 (simulating persistent OnChannelGap tx failure per Opus R2 §3 Wave 1b #3).
	sentinel := errors.New("gap persistence failed")
	adapter.BlockChannelPts(777, sentinel)
	if err := adapter.SetChannelPts(ctx, 42, 777, 150); !errors.Is(err, sentinel) {
		t.Fatalf("blocked SetChannelPts err = %v, want sentinel", err)
	}
	pts, ok, err := adapter.GetChannelPts(ctx, 42, 777)
	if err != nil || !ok || pts != 100 {
		t.Fatalf("pts after blocked write = (%d, %v, %v), want 100", pts, ok, err)
	}
	// Unrelated channel 888 still succeeds.
	if err := adapter.SetChannelPts(ctx, 42, 888, 200); err != nil {
		t.Fatalf("unrelated channel 888 SetChannelPts: %v", err)
	}
	// Unblock channel 777 -> writes succeed again.
	adapter.UnblockChannelPts(777)
	if err := adapter.SetChannelPts(ctx, 42, 777, 150); err != nil {
		t.Fatalf("unblocked SetChannelPts: %v", err)
	}
}

// TestPostboxHoleAlgebraRandomized10kProperty verifies SPEC v3.0-r3 §4.3:
// 10,000 randomized operations of InsertHole, RemoveHole, CommitHoleFill (with & without concurrent hole_gen bump),
// and PunchLiveMessageTx against an independent boolean reference model on [1, N] + tail [N+1, MaxHistoryMsgID].
func TestPostboxHoleAlgebraRandomized10kProperty(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const (
		sid      = "-100999001"
		threadID = int64(0)
		domain   = 80
		steps    = 10000
	)
	if err := st.EnsureThreadInitialized(ctx, sid, threadID, true); err != nil {
		t.Fatalf("EnsureThreadInitialized: %v", err)
	}

	// Reference model: inHole[i] for i in 1..domain, plus tailInHole for [domain+1, MaxHistoryMsgID].
	inHole := make([]bool, domain+1)
	for i := 1; i <= domain; i++ {
		inHole[i] = true
	}
	tailInHole := true

	rng := rand.New(rand.NewSource(302026))

	assertInvariants := func(step int) {
		t.Helper()
		holes, err := st.ListHoles(ctx, sid, threadID)
		if err != nil {
			t.Fatalf("step %d ListHoles: %v", step, err)
		}
		// 1. Strict non-overlapping, non-adjacent, ordered invariants.
		for i, h := range holes {
			if h.LowerID < 1 || h.LowerID > h.UpperID || h.UpperID > MaxHistoryMsgID {
				t.Fatalf("step %d invalid hole %+v", step, h)
			}
			if i > 0 && holes[i-1].UpperID+1 >= h.LowerID {
				t.Fatalf("step %d overlapping or adjacent holes: %+v and %+v", step, holes[i-1], h)
			}
		}
		// 2. Exact equivalence to boolean reference model.
		actual := make([]bool, domain+1)
		actualTail := false
		for _, h := range holes {
			lo := h.LowerID
			hi := h.UpperID
			if hi == MaxHistoryMsgID {
				actualTail = true
				hi = domain
			}
			if hi > domain {
				t.Fatalf("step %d unexpected upper=%d outside domain=%d and != MaxHistoryMsgID", step, hi, domain)
			}
			for x := lo; x <= hi; x++ {
				if x >= 1 && x <= domain {
					actual[x] = true
				}
			}
		}
		if actualTail != tailInHole {
			t.Fatalf("step %d tail mismatch: actual=%v want=%v holes=%+v", step, actualTail, tailInHole, holes)
		}
		for x := 1; x <= domain; x++ {
			if actual[x] != inHole[x] {
				t.Fatalf("step %d pos=%d mismatch: actual=%v want=%v holes=%+v", step, x, actual[x], inHole[x], holes)
			}
		}
	}

	for step := 1; step <= steps; step++ {
		op := rng.Intn(5)
		switch op {
		case 0: // InsertHole [a, b] or [a, MaxHistoryMsgID]
			a := int64(rng.Intn(domain) + 1)
			b := int64(rng.Intn(domain) + 1)
			if a > b {
				a, b = b, a
			}
			if rng.Intn(4) == 0 {
				b = MaxHistoryMsgID
			}
			if _, err := st.InsertHole(ctx, sid, threadID, a, b, true); err != nil {
				t.Fatalf("step %d InsertHole(%d,%d): %v", step, a, b, err)
			}
			hi := b
			if b == MaxHistoryMsgID {
				tailInHole = true
				hi = domain
			}
			for x := a; x <= hi; x++ {
				inHole[x] = true
			}

		case 1: // RemoveHole [a, b] or [a, MaxHistoryMsgID]
			a := int64(rng.Intn(domain) + 1)
			b := int64(rng.Intn(domain) + 1)
			if a > b {
				a, b = b, a
			}
			if rng.Intn(4) == 0 {
				b = MaxHistoryMsgID
			}
			if err := st.RemoveHole(ctx, sid, threadID, a, b, true); err != nil {
				t.Fatalf("step %d RemoveHole(%d,%d): %v", step, a, b, err)
			}
			hi := b
			if b == MaxHistoryMsgID {
				tailInHole = false
				hi = domain
			}
			for x := a; x <= hi; x++ {
				inHole[x] = false
			}

		case 2: // PunchLiveMessageTx(x)
			x := int64(rng.Intn(domain) + 1)
			if err := st.WithTx(ctx, func(txCtx context.Context) error {
				return st.PunchLiveMessageTx(txCtx, sid, threadID, x, true)
			}); err != nil {
				t.Fatalf("step %d PunchLiveMessageTx(%d): %v", step, x, err)
			}
			if inHole[x] {
				// Check if enclosing hole reaches MaxHistoryMsgID in ref model.
				reachesTail := tailInHole
				if reachesTail {
					for k := x; k <= domain; k++ {
						if !inHole[k] {
							reachesTail = false
							break
						}
					}
				}
				if reachesTail {
					for k := x; k <= domain; k++ {
						inHole[k] = false
					}
					tailInHole = false
				} else {
					inHole[x] = false
				}
			}

		case 3: // CommitHoleFill with matching preGen (reaches head)
			preGen, err := st.GetThreadHoleGen(ctx, sid, threadID, true)
			if err != nil {
				t.Fatalf("step %d GetThreadHoleGen: %v", step, err)
			}
			a := int64(rng.Intn(domain) + 1)
			maxRaw := int64(rng.Intn(domain-int(a)+1)) + a
			if _, err := st.CommitHoleFill(ctx, HoleFillCommit{
				SessionID:     sid,
				ThreadID:      threadID,
				IsUser:        true,
				PreGen:        preGen,
				PunchLower:    a,
				PunchUpper:    MaxHistoryMsgID,
				FallbackUpper: maxRaw,
			}); err != nil {
				t.Fatalf("step %d CommitHoleFill match: %v", step, err)
			}
			for x := a; x <= domain; x++ {
				inHole[x] = false
			}
			tailInHole = false

		case 4: // CommitHoleFill with stale preGen (M3b: concurrent gap happened -> punches only to FallbackUpper!)
			preGen, err := st.GetThreadHoleGen(ctx, sid, threadID, true)
			if err != nil {
				t.Fatalf("step %d GetThreadHoleGen: %v", step, err)
			}
			// Simulate concurrent gap bumping hole_gen at [gapStart, MaxHistoryMsgID]
			gapStart := int64(rng.Intn(domain) + 1)
			if _, err := st.InsertHole(ctx, sid, threadID, gapStart, MaxHistoryMsgID, true); err != nil {
				t.Fatalf("step %d concurrent InsertHole: %v", step, err)
			}
			for x := gapStart; x <= domain; x++ {
				inHole[x] = true
			}
			tailInHole = true

			a := int64(rng.Intn(domain) + 1)
			maxRaw := int64(rng.Intn(domain-int(a)+1)) + a
			if _, err := st.CommitHoleFill(ctx, HoleFillCommit{
				SessionID:     sid,
				ThreadID:      threadID,
				IsUser:        true,
				PreGen:        preGen, // stale!
				PunchLower:    a,
				PunchUpper:    MaxHistoryMsgID,
				FallbackUpper: maxRaw,
			}); err != nil {
				t.Fatalf("step %d CommitHoleFill stale: %v", step, err)
			}
			// Stale gen punches ONLY [a, maxRaw], leaving tail intact!
			for x := a; x <= maxRaw; x++ {
				inHole[x] = false
			}
		}

		// Verify every 50 steps + final step (fast + thorough).
		if step%50 == 0 || step == steps {
			assertInvariants(step)
		}
	}
}
