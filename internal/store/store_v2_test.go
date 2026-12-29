package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

func createV0Database(t *testing.T, dbPath string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open v0: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON;`); err != nil {
		t.Fatalf("v0 pragmas: %v", err)
	}
	if _, err := db.Exec(schemaDDL); err != nil {
		t.Fatalf("v0 schemaDDL: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO account_meta (id, account_id, bound_tg_id, username, first_name) VALUES (1, 'user:42', 42, 'alice', 'Alice')`); err != nil {
		t.Fatalf("seed v0 account_meta: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO directory_meta (id, directory_seq, updated_at) VALUES (1, 7, 1000)`); err != nil {
		t.Fatalf("seed v0 directory_meta: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO sync_state (id, pts, qts, date, seq, mtproto_initialized) VALUES (1, 10, 2, 1700000000, 3, 1)`); err != nil {
		t.Fatalf("seed v0 sync_state: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO users (user_id, is_contact, username, first_name, bio) VALUES ('10001', 1, 'bob', 'Bob', 'Original bio')`); err != nil {
		t.Fatalf("seed v0 users: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO conversations (session_id, chat_type, tg_id, title, username, last_msg_id, head_covered_msg_id, oldest_covered_msg_id) VALUES ('-100111', 'supergroup', 111, 'Eng', 'eng_chat', 50, 50, 10)`); err != nil {
		t.Fatalf("seed v0 conversations: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO messages (session_id, msg_id, is_channel_box, sender_id, sender_name, timestamp_ms, msg_type, visible, content, text_bytes, reply_to_msg_id) VALUES ('-100111', 50, 1, '10001', 'Bob', 1700000050000, 'text', 1, 'hello v0', 8, 10)`); err != nil {
		t.Fatalf("seed v0 messages: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO messages_fts (rowid, content) SELECT id, content FROM messages`); err != nil {
		t.Fatalf("seed v0 fts: %v", err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 0;`); err != nil {
		t.Fatalf("set user_version=0: %v", err)
	}
}

func TestV2SchemaMigrationFromV0PreservesData(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v0-upgrade.db")
	createV0Database(t, dbPath)

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open v0->v2: %v", err)
	}
	defer func() { _ = st.Close() }()

	ver, err := st.SchemaVersion(ctx)
	if err != nil || ver != CurrentSchemaVersion {
		t.Fatalf("SchemaVersion = (%d, %v), want (%d, nil)", ver, err, CurrentSchemaVersion)
	}

	meta, ok, err := st.GetAccountMeta(ctx)
	if err != nil || !ok || meta.BoundTGID != 42 || meta.Username != "alice" {
		t.Fatalf("account_meta lost after migration: (%+v, %v, %v)", meta, ok, err)
	}
	seq, err := st.DirectorySeq(ctx)
	if err != nil || seq != 7 {
		t.Fatalf("directory_seq = (%d, %v), want (7, nil)", seq, err)
	}
	usr, ok, err := st.GetUser(ctx, "10001")
	if err != nil || !ok || usr.Bio != "Original bio" {
		t.Fatalf("user lost after migration: (%+v, %v, %v)", usr, ok, err)
	}
	conv, ok, err := st.GetConversation(ctx, "-100111")
	if err != nil || !ok || conv.Membership != "joined" || conv.LastMsgID != 50 {
		t.Fatalf("conversation after migration: (%+v, %v, %v)", conv, ok, err)
	}
	holes, err := st.ListHoles(ctx, "-100111", 0)
	if err != nil || len(holes) != 2 || holes[0].LowerID != 1 || holes[0].UpperID != 9 || holes[1].LowerID != 51 || holes[1].UpperID != MaxHistoryMsgID {
		t.Fatalf("v4 migrated holes = (%+v, %v), want [1,9] and [51,MaxInt32]", holes, err)
	}
	msg, ok, err := st.GetMessage(ctx, "-100111", 50)
	if err != nil || !ok || msg.Content != "hello v0" || msg.ReplyToMsgID != 10 {
		t.Fatalf("message after migration: (%+v, %v, %v)", msg, ok, err)
	}
}

func TestV2SchemaMigrationConcurrentDualOpen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v0-concurrent.db")
	createV0Database(t, dbPath)

	startCh := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	stores := make([]*Store, 2)

	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			st, err := Open(ctx, dbPath)
			stores[idx] = st
			errs[idx] = err
		}(i)
	}
	close(startCh)
	wg.Wait()

	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("concurrent Open[%d] failed: %v", i, errs[i])
		}
		if stores[i] != nil {
			defer func(s *Store) { _ = s.Close() }(stores[i])
		}
	}
	ver, err := stores[0].SchemaVersion(ctx)
	if err != nil || ver != CurrentSchemaVersion {
		t.Fatalf("concurrent migrated user_version = (%d, %v), want %d", ver, err, CurrentSchemaVersion)
	}
	msg, ok, err := stores[1].GetMessage(ctx, "-100111", 50)
	if err != nil || !ok || msg.Content != "hello v0" {
		t.Fatalf("data after concurrent migration = (%+v, %v, %v)", msg, ok, err)
	}
}

func TestV2SchemaFailClosedOnFutureUserVersion(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "future-v99.db")

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE marker (id INTEGER PRIMARY KEY); PRAGMA user_version = 99;`); err != nil {
		t.Fatalf("seed future db: %v", err)
	}
	_ = raw.Close()

	if st, openErr := Open(ctx, dbPath); openErr == nil {
		_ = st.Close()
		t.Fatal("Open(user_version=99) succeeded; want fail-closed error")
	}

	// Verify DB was NOT modified (no tables created, user_version still 99).
	verify, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("reopen verify: %v", err)
	}
	defer func() { _ = verify.Close() }()

	var ver int
	if err := verify.QueryRow(`PRAGMA user_version;`).Scan(&ver); err != nil || ver != 99 {
		t.Fatalf("user_version after rejected Open = (%d, %v), want 99", ver, err)
	}
	var tableCount int
	if err := verify.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'conversations'`).Scan(&tableCount); err != nil || tableCount != 0 {
		t.Fatalf("fail-closed violation: conversations table was created (%d, %v)", tableCount, err)
	}
}

func TestV2ExplainQueryPlanUsesReplyTargetIndex(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "plan.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	checkPlan := func(name string, query string, args ...any) {
		t.Helper()
		rows, err := st.DB().QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("%s EXPLAIN: %v", name, err)
		}
		defer func() { _ = rows.Close() }()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			details = append(details, detail)
		}
		joined := strings.Join(details, " | ")
		if !strings.Contains(joined, "idx_messages_reply_target") {
			t.Fatalf("%s query plan did not use idx_messages_reply_target: %s", name, joined)
		}
	}

	checkPlan("non-channel reply deletion", replyTargetQuerySQL(false, 2), int64(10), int64(20))
	checkPlan("channel+cross-session reply deletion", replyTargetQuerySQL(true, 2), int64(10), int64(20), "-100111", "-100111")
}

func TestV2MembershipPreservationAndProfileProtectionOpusR3_1_2(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "membership.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Seed a joined group and enrich profile columns via UpdateConversationProfile.
	if _, err := st.UpsertConversation(ctx, ConversationRecord{
		SessionID:  "-100777",
		ChatType:   "supergroup",
		TGID:       777,
		Title:      "Platform",
		Username:   "platform_primary",
		Usernames:  []string{"platform_primary", "platform_alt"},
		Membership: "joined",
		CanPost:    true,
	}); err != nil {
		t.Fatalf("seed joined group: %v", err)
	}

	left := "left"
	desc := "Core platform engineering"
	invite := "https://t.me/+secret"
	online := 18
	boost := 3
	pinnedID := int64(999)
	syncedAt := int64(1700001234000)
	if _, err := st.UpdateConversationProfile(ctx, ConversationProfilePatch{
		SessionID:       "-100777",
		Membership:      &left,
		Description:     &desc,
		InviteLink:      &invite,
		OnlineCount:     &online,
		BoostLevel:      &boost,
		PinnedMsgID:     &pinnedID,
		ProfileSyncedAt: &syncedAt,
	}); err != nil {
		t.Fatalf("UpdateConversationProfile: %v", err)
	}

	// Opus R3 #1 & #2: Calling BOTH UpsertConversation AND UpsertConversationMetadata with
	// Membership == "" and empty profile columns MUST preserve membership == "left" and all §2.4 profile columns!
	if _, err := st.UpsertConversation(ctx, ConversationRecord{
		SessionID: "-100777",
		ChatType:  "supergroup",
		TGID:      777,
		Title:     "Platform",
		Username:  "platform_primary",
		CanPost:   true,
	}); err != nil {
		t.Fatalf("UpsertConversation empty membership: %v", err)
	}
	got, ok, err := st.GetConversation(ctx, "-100777")
	if err != nil || !ok {
		t.Fatalf("GetConversation after UpsertConversation: (%+v, %v, %v)", got, ok, err)
	}
	if got.Membership != "left" {
		t.Fatalf("Opus R3 #1 violation (UpsertConversation): membership = %q, want left", got.Membership)
	}
	if got.Description != desc || got.InviteLink != invite || got.OnlineCount != online ||
		got.BoostLevel != boost || got.PinnedMsgID != pinnedID || got.ProfileSyncedAt != syncedAt || len(got.Usernames) != 2 {
		t.Fatalf("Opus R3 #2 violation (UpsertConversation) clobbered profile cols: %+v", got)
	}

	if _, err := st.UpsertConversationMetadata(ctx, ConversationRecord{
		SessionID: "-100777",
		ChatType:  "supergroup",
		TGID:      777,
		Title:     "Platform Renamed",
		Username:  "platform_primary",
		CanPost:   true,
	}); err != nil {
		t.Fatalf("UpsertConversationMetadata empty membership: %v", err)
	}
	got, ok, err = st.GetConversation(ctx, "-100777")
	if err != nil || !ok {
		t.Fatalf("GetConversation after UpsertConversationMetadata: (%+v, %v, %v)", got, ok, err)
	}
	if got.Membership != "left" {
		t.Fatalf("Opus R3 #1 violation (UpsertConversationMetadata): membership = %q, want left", got.Membership)
	}
	if got.Description != desc || got.InviteLink != invite || got.OnlineCount != online ||
		got.BoostLevel != boost || got.PinnedMsgID != pinnedID || got.ProfileSyncedAt != syncedAt || len(got.Usernames) != 2 {
		t.Fatalf("Opus R3 #2 violation (UpsertConversationMetadata) clobbered profile cols: %+v", got)
	}

	// Visibility rules: ListConversations & ListGroups return ONLY membership='joined'.
	if _, err := st.UpsertConversation(ctx, ConversationRecord{
		SessionID:  "-100888",
		ChatType:   "channel",
		TGID:       888,
		Title:      "Preview Channel",
		Membership: "preview",
	}); err != nil {
		t.Fatalf("seed preview channel: %v", err)
	}
	if _, err := st.UpsertConversation(ctx, ConversationRecord{
		SessionID: "-100999",
		ChatType:  "supergroup",
		TGID:      999,
		Title:     "Joined Group",
		// Empty Membership on INSERT MUST default to "joined".
	}); err != nil {
		t.Fatalf("seed default-joined group: %v", err)
	}

	convs, err := st.ListConversations(ctx, ConversationFilter{})
	if err != nil || len(convs) != 1 || convs[0].SessionID != "-100999" || convs[0].Membership != "joined" {
		t.Fatalf("ListConversations visibility = (%+v, %v), want only -100999", convs, err)
	}
	groups, err := st.ListGroups(ctx)
	if err != nil || len(groups) != 1 || groups[0].SessionID != "-100999" {
		t.Fatalf("ListGroups visibility = (%+v, %v), want only -100999", groups, err)
	}
}

func TestV2DirectorySeqVisibilityTransitionsAndEffectiveMuted(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "dirseq.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	assertSeq := func(want int64) {
		t.Helper()
		seq, err := st.DirectorySeq(ctx)
		if err != nil || seq != want {
			t.Fatalf("DirectorySeq = (%d, %v), want %d", seq, err, want)
		}
	}
	assertSeq(1)

	// 1. preview -> preview (insert & update) MUST NOT bump directory_seq.
	changed, err := st.UpsertConversation(ctx, ConversationRecord{
		SessionID:  "-100555",
		ChatType:   "channel",
		TGID:       555,
		Title:      "Public News",
		Membership: "preview",
	})
	if err != nil || changed {
		t.Fatalf("preview insert = (%v, %v), want (false, nil)", changed, err)
	}
	assertSeq(1)

	changed, err = st.UpsertConversationMetadata(ctx, ConversationRecord{
		SessionID:  "-100555",
		ChatType:   "channel",
		TGID:       555,
		Title:      "Public News Updated",
		Membership: "preview",
	})
	if err != nil || changed {
		t.Fatalf("preview->preview update = (%v, %v), want (false, nil)", changed, err)
	}
	assertSeq(1)

	// 2. preview -> joined MUST bump directory_seq: 1 -> 2.
	joined := "joined"
	changed, err = st.UpdateConversationProfile(ctx, ConversationProfilePatch{
		SessionID:  "-100555",
		Membership: &joined,
	})
	if err != nil || !changed {
		t.Fatalf("preview->joined = (%v, %v), want (true, nil)", changed, err)
	}
	assertSeq(2)

	// 3. joined -> joined non-directory profile cols MUST NOT bump directory_seq.
	online := 42
	boost := 2
	futureMute := time.Now().Add(time.Hour).Unix()
	changed, err = st.UpdateConversationProfile(ctx, ConversationProfilePatch{
		SessionID:   "-100555",
		OnlineCount: &online,
		BoostLevel:  &boost,
		MuteUntil:   &futureMute,
	})
	if err != nil || changed {
		t.Fatalf("volatile profile patch = (%v, %v), want (false, nil)", changed, err)
	}
	assertSeq(2)

	// Verify read-time effective muted calculation: future mute_until => Muted=true.
	conv, _, _ := st.GetConversation(ctx, "-100555")
	if !conv.Muted {
		t.Fatal("expected effective Muted=true for future mute_until")
	}
	// Expired mute_until => Muted=false even if conversations.muted column was 1.
	pastMute := time.Now().Add(-time.Minute).Unix()
	mutedCol := true
	_, _ = st.UpdateConversationProfile(ctx, ConversationProfilePatch{
		SessionID: "-100555",
		Muted:     &mutedCol,
		MuteUntil: &pastMute,
	})
	conv, _, _ = st.GetConversation(ctx, "-100555")
	if conv.Muted {
		t.Fatal("expected effective Muted=false for expired mute_until")
	}

	// 4. joined -> left MUST bump directory_seq: 2 -> 3.
	left := "left"
	changed, err = st.UpdateConversationProfile(ctx, ConversationProfilePatch{
		SessionID:  "-100555",
		Membership: &left,
	})
	if err != nil || !changed {
		t.Fatalf("joined->left = (%v, %v), want (true, nil)", changed, err)
	}
	assertSeq(3)

	// 5. left -> joined MUST bump directory_seq: 3 -> 4.
	changed, err = st.UpsertConversationMetadata(ctx, ConversationRecord{
		SessionID:  "-100555",
		ChatType:   "channel",
		TGID:       555,
		Title:      "Public News Updated",
		Membership: "joined",
	})
	if err != nil || !changed {
		t.Fatalf("left->joined = (%v, %v), want (true, nil)", changed, err)
	}
	assertSeq(4)
}

func TestV2UserProfileProtectionAndUpsertMessageRetentionOpusR3_5(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "retention.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// 1. User profile protection.
	if _, err := st.UpsertUser(ctx, UserRecord{
		UserID:    "20001",
		IsContact: true,
		FirstName: "Carol",
		Username:  "carol_main",
		Usernames: []string{"carol_main", "carol_frag"},
	}); err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	bio := "Distributed systems"
	blocked := true
	synced := int64(1700009999000)
	botHist := true
	botNoChats := true
	if _, err := st.UpdateUserProfile(ctx, UserProfilePatch{
		UserID:          "20001",
		Bio:             &bio,
		IsBlocked:       &blocked,
		ProfileSyncedAt: &synced,
		BotChatHistory:  &botHist,
		BotNoChats:      &botNoChats,
	}); err != nil {
		t.Fatalf("UpdateUserProfile: %v", err)
	}

	// UpsertUser with empty bio / Min=true / IsBlocked=false MUST preserve protected columns.
	if _, err := st.UpsertUser(ctx, UserRecord{
		UserID:    "20001",
		Min:       true,
		FirstName: "Carol",
		Bio:       "",
		IsBlocked: false,
	}); err != nil {
		t.Fatalf("UpsertUser min: %v", err)
	}
	usr, ok, err := st.GetUser(ctx, "20001")
	if err != nil || !ok {
		t.Fatalf("GetUser: (%+v, %v, %v)", usr, ok, err)
	}
	if usr.Bio != bio || !usr.IsBlocked || usr.ProfileSyncedAt != synced || !usr.BotChatHistory || !usr.BotNoChats || len(usr.Usernames) != 2 {
		t.Fatalf("UpsertUser clobbered protected columns: %+v", usr)
	}

	// 2. UpsertMessage conflict retention: snapshot deleted:true (Opus R3 #5) + payload.transcript (§2.4).
	delSnapRaw, _ := json.Marshal(contract.ReplyRef{
		MessageID: "10",
		SessionID: "-100900",
		Snippet:   "quoted line",
		Deleted:   true,
	})
	payloadWithTranscript, _ := json.Marshal(contract.MessagePayloadEnvelope{
		Transcript: "Hello from voice transcription",
		Telegram:   &contract.MessagePayload{},
	})
	if _, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID:           "-100111",
		MsgID:               50,
		IsChannelBox:        true,
		TimestampMS:         1000,
		MsgType:             "voice",
		Visible:             true,
		Content:             "v1",
		ReplyToMsgID:        10,
		ReplyToPeerID:       "-100900",
		ReplyToSnapshotJSON: string(delSnapRaw),
		PayloadJSON:         string(payloadWithTranscript),
	}); err != nil {
		t.Fatalf("UpsertMessage initial: %v", err)
	}

	// Edit message: incoming has non-empty snapshot with Deleted=false AND payload without transcript!
	nonDelSnapRaw, _ := json.Marshal(contract.ReplyRef{
		MessageID: "10",
		SessionID: "-100900",
		Snippet:   "quoted line",
		Deleted:   false,
	})
	payloadNoTranscript, _ := json.Marshal(contract.MessagePayloadEnvelope{
		Telegram: &contract.MessagePayload{EditedAt: "2026-12-27T12:00:00Z"},
	})
	if _, _, err := st.UpsertMessage(ctx, MessageRecord{
		SessionID:           "-100111",
		MsgID:               50,
		IsChannelBox:        true,
		TimestampMS:         1000,
		EditDateMS:          2000,
		MsgType:             "voice",
		Visible:             true,
		Content:             "v2 edited",
		ReplyToMsgID:        10,
		ReplyToPeerID:       "-100900",
		ReplyToSnapshotJSON: string(nonDelSnapRaw),
		PayloadJSON:         string(payloadNoTranscript),
	}); err != nil {
		t.Fatalf("UpsertMessage edit: %v", err)
	}

	gotMsg, ok, err := st.GetMessage(ctx, "-100111", 50)
	if err != nil || !ok {
		t.Fatalf("GetMessage: (%+v, %v, %v)", gotMsg, ok, err)
	}
	var mergedSnap contract.ReplyRef
	if err := json.Unmarshal([]byte(gotMsg.ReplyToSnapshotJSON), &mergedSnap); err != nil || !mergedSnap.Deleted {
		t.Fatalf("Opus R3 #5 violation: deleted:true lost on edit: %s", gotMsg.ReplyToSnapshotJSON)
	}
	var mergedEnv contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(gotMsg.PayloadJSON), &mergedEnv); err != nil || mergedEnv.Transcript != "Hello from voice transcription" {
		t.Fatalf("§2.4 violation: transcript lost on edit: %s", gotMsg.PayloadJSON)
	}

	// 3. InsertMessageIgnore MUST NOT overwrite visible=1 row, and inserts new row with visible=0.
	inserted, err := st.InsertMessageIgnore(ctx, MessageRecord{
		SessionID: "-100111", MsgID: 50, MsgType: "text", Visible: true, Content: "clobber",
	})
	if err != nil || inserted {
		t.Fatalf("InsertMessageIgnore on existing = (%v, %v), want (false, nil)", inserted, err)
	}
	existingStill, _, _ := st.GetMessage(ctx, "-100111", 50)
	if !existingStill.Visible || existingStill.Content != "v2 edited" {
		t.Fatalf("InsertMessageIgnore modified existing row: %+v", existingStill)
	}
	inserted, err = st.InsertMessageIgnore(ctx, MessageRecord{
		SessionID: "-100111", MsgID: 5, MsgType: "text", Visible: true, Content: "anchor",
	})
	if err != nil || !inserted {
		t.Fatalf("InsertMessageIgnore new = (%v, %v), want (true, nil)", inserted, err)
	}
	anchor, _, _ := st.GetMessage(ctx, "-100111", 5)
	if anchor.Visible {
		t.Fatal("InsertMessageIgnore must always persist visible = 0")
	}
}

func TestV2MarkReplyTargetsDeletedCrossSessionIsolation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "delcascade.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Seed 4 messages all having reply_to_msg_id = 42:
	// 1. DM (non-channel) same-session reply to 42
	// 2. Channel A same-session reply to 42
	// 3. Channel B cross-session reply to Channel A's 42
	// 4. Channel A cross-session reply to Channel C's 42 (MUST NOT be touched when Channel A's 42 is deleted!)
	seed := []MessageRecord{
		{SessionID: "10001", MsgID: 100, IsChannelBox: false, TimestampMS: 1000, MsgType: "text", Visible: true, Content: "dm reply", ReplyToMsgID: 42},
		{SessionID: "-100A", MsgID: 200, IsChannelBox: true, TimestampMS: 1000, MsgType: "text", Visible: true, Content: "chA same", ReplyToMsgID: 42},
		{SessionID: "-100B", MsgID: 300, IsChannelBox: true, TimestampMS: 1000, MsgType: "text", Visible: true, Content: "chB cross A", ReplyToMsgID: 42, ReplyToPeerID: "-100A"},
		{SessionID: "-100A", MsgID: 400, IsChannelBox: true, TimestampMS: 1000, MsgType: "text", Visible: true, Content: "chA cross C", ReplyToMsgID: 42, ReplyToPeerID: "-100C"},
	}
	for _, m := range seed {
		if _, _, err := st.UpsertMessage(ctx, m); err != nil {
			t.Fatalf("seed %+v: %v", m, err)
		}
	}

	// Delete Channel A's msg 42 -> ONLY #2 (-100A:200) and #3 (-100B:300) should be marked deleted!
	affected, err := st.MarkReplyTargetsDeleted(ctx, true, "-100A", []int64{42})
	if err != nil {
		t.Fatalf("MarkReplyTargetsDeleted channel: %v", err)
	}
	if len(affected) != 2 {
		t.Fatalf("channel cascade affected %d rows, want 2: %+v", len(affected), affected)
	}
	gotDM, _, _ := st.GetMessage(ctx, "10001", 100)
	if gotDM.ReplyToSnapshotJSON != "" {
		t.Fatalf("channel delete leaked into DM reply: %s", gotDM.ReplyToSnapshotJSON)
	}
	gotCrossC, _, _ := st.GetMessage(ctx, "-100A", 400)
	if gotCrossC.ReplyToSnapshotJSON != "" {
		t.Fatalf("channel A delete wrongly hit cross-session reply to channel C: %s", gotCrossC.ReplyToSnapshotJSON)
	}

	// Delete non-channel msg 42 -> ONLY #1 (10001:100) should be marked deleted!
	affectedDM, err := st.MarkReplyTargetsDeleted(ctx, false, "", []int64{42})
	if err != nil {
		t.Fatalf("MarkReplyTargetsDeleted non-channel: %v", err)
	}
	if len(affectedDM) != 1 || affectedDM[0].SessionID != "10001" || affectedDM[0].MsgID != 100 {
		t.Fatalf("non-channel cascade affected = %+v, want [10001:100]", affectedDM)
	}
}

func TestReviewM11MinUserCannotWriteUsernamesIntoEmptySlice(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "m11.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Simulate v0-upgraded user: username="current", usernames_json="[]".
	if _, err := st.UpsertUser(ctx, UserRecord{
		UserID:    "30001",
		IsContact: true,
		FirstName: "Current",
		Username:  "current",
		Usernames: nil,
	}); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	// Min=true stub with active alias "stub" MUST NOT populate usernames_json even when existing is [].
	if _, err := st.UpsertUser(ctx, UserRecord{
		UserID:    "30001",
		Min:       true,
		FirstName: "Current",
		Username:  "stub",
		Usernames: []string{"stub"},
	}); err != nil {
		t.Fatalf("UpsertUser min stub: %v", err)
	}
	got, ok, err := st.GetUser(ctx, "30001")
	if err != nil || !ok {
		t.Fatalf("GetUser after min: (%+v, %v, %v)", got, ok, err)
	}
	if got.Username != "current" || len(got.Usernames) != 0 {
		t.Fatalf("M11 violation: min user polluted usernames: username=%q usernames=%v", got.Username, got.Usernames)
	}

	// Brand-new Min=true user also MUST NOT persist unverified usernames_json.
	if _, err := st.UpsertUser(ctx, UserRecord{
		UserID:    "30002",
		Min:       true,
		FirstName: "NewMin",
		Username:  "min_alias",
		Usernames: []string{"min_alias"},
	}); err != nil {
		t.Fatalf("UpsertUser new min: %v", err)
	}
	got2, _, _ := st.GetUser(ctx, "30002")
	if len(got2.Usernames) != 0 {
		t.Fatalf("M11 violation: new min user persisted usernames=%v, want empty", got2.Usernames)
	}

	// Non-min full entity updates usernames cleanly.
	if _, err := st.UpsertUser(ctx, UserRecord{
		UserID:    "30001",
		Min:       false,
		IsContact: true,
		FirstName: "Current",
		Username:  "current",
		Usernames: []string{"current", "verified_alias"},
	}); err != nil {
		t.Fatalf("UpsertUser full: %v", err)
	}
	got, _, _ = st.GetUser(ctx, "30001")
	if len(got.Usernames) != 2 || got.Usernames[0] != "current" || got.Usernames[1] != "verified_alias" {
		t.Fatalf("full entity failed to update usernames: %v", got.Usernames)
	}
}

// TestReviewR2_1SameVersionV2MissingColumnMigration reproduces Codex Review R2-1:
// an existing PR #2a baseline DB at PRAGMA user_version = 2 WITHOUT conversations.can_pin_messages
// MUST upgrade idempotently on single, repeated, and concurrent dual-connection Open() while keeping
// CurrentSchemaVersion = 2 and preserving existing conversations, messages, and directory_seq.
func TestReviewR2_1SameVersionV2MissingColumnMigration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "baseline-v2-missing-col.db")

	// 1. Create a PR #2a baseline v2 database (all v2 columns EXCEPT can_pin_messages, user_version = 2).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open raw baseline v2: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, schemaDDL); err != nil {
		t.Fatalf("apply base DDL: %v", err)
	}
	for _, colMig := range v2ColumnMigrations {
		if colMig.Table == "conversations" && colMig.Column == "can_pin_messages" {
			continue
		}
		if _, err := rawDB.ExecContext(ctx, colMig.DDL); err != nil {
			t.Fatalf("apply baseline v2 col %s.%s: %v", colMig.Table, colMig.Column, err)
		}
	}
	for _, idxDDL := range v2IndexMigrations {
		if _, err := rawDB.ExecContext(ctx, idxDDL); err != nil {
			t.Fatalf("apply baseline v2 idx: %v", err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO directory_meta (id, directory_seq, updated_at) VALUES (1, 7, 1000)`); err != nil {
		t.Fatalf("seed directory_meta: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO sync_state (id) VALUES (1)`); err != nil {
		t.Fatalf("seed sync_state: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO conversations (session_id, chat_type, tg_id, title, membership, can_post, updated_at)
		VALUES ('-1000000000500', 'supergroup', 500, 'Baseline Group', 'joined', 1, 1000)
	`); err != nil {
		t.Fatalf("seed baseline conversation: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO messages (session_id, msg_id, is_channel_box, timestamp_ms, msg_type, visible, content, text_bytes)
		VALUES ('-1000000000500', 42, 1, 1000, 'text', 1, 'Baseline history', 16)
	`); err != nil {
		t.Fatalf("seed baseline message: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `PRAGMA user_version = 2;`); err != nil {
		t.Fatalf("set user_version=2: %v", err)
	}
	_ = rawDB.Close()

	// 2. Concurrent dual-connection Open() on the baseline v2 DB (must succeed with zero SQLITE_BUSY_SNAPSHOT).
	var (
		wg     sync.WaitGroup
		stores [2]*Store
		errs   [2]error
	)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			stores[idx], errs[idx] = Open(ctx, dbPath)
		}(i)
	}
	close(start)
	wg.Wait()
	for i := 0; i < 2; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent Open[%d] failed: %v", i, errs[i])
		}
		if stores[i] != nil {
			_ = stores[i].Close()
		}
	}

	// 3. Repeated Open() -> ListConversations, GetConversation, UpsertConversationMetadata all succeed,
	// preserving existing directory_seq (7), conversation, and message history with user_version == 2.
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-Open after migration: %v", err)
	}
	defer func() { _ = st.Close() }()

	if ver, err := st.SchemaVersion(ctx); err != nil || ver != CurrentSchemaVersion {
		t.Fatalf("SchemaVersion = (%d, %v), want (%d, nil)", ver, err, CurrentSchemaVersion)
	}
	if seq, err := st.DirectorySeq(ctx); err != nil || seq != 7 {
		t.Fatalf("DirectorySeq = (%d, %v), want (7, nil)", seq, err)
	}
	convs, err := st.ListConversations(ctx, ConversationFilter{})
	if err != nil || len(convs) != 1 || convs[0].SessionID != "-1000000000500" || convs[0].Title != "Baseline Group" {
		t.Fatalf("ListConversations = (%+v, %v)", convs, err)
	}
	gotConv, ok, err := st.GetConversation(ctx, "-1000000000500")
	if err != nil || !ok || gotConv.CanPinMessages {
		t.Fatalf("GetConversation = (%+v, %v, %v)", gotConv, ok, err)
	}
	if gotMsg, mOK, mErr := st.GetMessage(ctx, "-1000000000500", 42); mErr != nil || !mOK || gotMsg.Content != "Baseline history" {
		t.Fatalf("GetMessage(42) = (%+v, %v, %v)", gotMsg, mOK, mErr)
	}
	if _, err := st.UpsertConversationMetadata(ctx, ConversationRecord{
		SessionID:      "-1000000000500",
		ChatType:       "supergroup",
		TGID:           500,
		Title:          "Baseline Group",
		CanPost:        true,
		CanPinMessages: true,
	}); err != nil {
		t.Fatalf("UpsertConversationMetadata after migration: %v", err)
	}
	updated, ok, err := st.GetConversation(ctx, "-1000000000500")
	if err != nil || !ok || !updated.CanPinMessages {
		t.Fatalf("updated conversation = (%+v, %v, %v)", updated, ok, err)
	}
}

func TestUpsertTopicPreservationAndRefreshTopicSummary(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "topic-summary.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sid := "-1001234567890"
	if _, err := st.UpsertConversation(ctx, ConversationRecord{
		SessionID: sid, ChatType: "supergroup", TGID: 1234567890, Title: "Forum", IsForum: true,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}

	// 1. Insert topic with ReplyCount=5, LastReplyPreview="Alice: hello", LastReplyTimeMS=2000.
	if err := st.UpsertTopic(ctx, TopicRecord{
		SessionID:        sid,
		SubsessionID:     "topic:50",
		AnchorMsgID:      50,
		Title:            "Backend",
		UnreadCount:      2,
		ReplyCount:       5,
		LastReplyMsgID:   120,
		LastReplyTimeMS:  2000,
		LastReplyPreview: "Alice: hello",
		CreatedAtMS:      1000,
	}); err != nil {
		t.Fatalf("UpsertTopic #1: %v", err)
	}

	// 2. Subsequent UpsertTopic with lower ReplyCount=0 and empty preview/time MUST NOT wipe existing summary!
	if err := st.UpsertTopic(ctx, TopicRecord{
		SessionID:      sid,
		SubsessionID:   "topic:50",
		AnchorMsgID:    50,
		Title:          "Backend",
		UnreadCount:    1,
		ReplyCount:     0,
		LastReplyMsgID: 120,
	}); err != nil {
		t.Fatalf("UpsertTopic #2: %v", err)
	}
	got, ok, err := st.GetTopic(ctx, sid, "topic:50")
	if err != nil || !ok {
		t.Fatalf("GetTopic = (%+v, %v, %v)", got, ok, err)
	}
	if got.ReplyCount != 5 || got.LastReplyPreview != "Alice: hello" || got.LastReplyTimeMS != 2000 || got.CreatedAtMS != 1000 {
		t.Fatalf("UpsertTopic regressed existing summary: %+v", got)
	}

	// 3. Incremental topic activity update (N6: no COUNT(*) table scan).
	if err := st.WithTx(ctx, func(txCtx context.Context) error {
		_, txErr := st.IncrementTopicActivityTx(txCtx, sid, "topic:50", 50, 130, 3500, "Bob: reply message", true, false)
		return txErr
	}); err != nil {
		t.Fatalf("IncrementTopicActivityTx: %v", err)
	}
	refreshed, ok, err := st.GetTopic(ctx, sid, "topic:50")
	if err != nil || !ok {
		t.Fatalf("GetTopic = (%+v, %v, %v)", refreshed, ok, err)
	}
	if refreshed.ReplyCount != 6 || refreshed.LastReplyMsgID != 130 || refreshed.LastReplyTimeMS != 3500 ||
		refreshed.LastReplyPreview != "Bob: reply message" {
		t.Fatalf("IncrementTopicActivityTx mismatch: %+v", refreshed)
	}
}

func TestV2SameVersionTopicsReadInboxMaxIDMigration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v2-missing-topic-read-inbox.db")

	// 1. Create an existing v2 DB missing ONLY topics.read_inbox_max_id (user_version = 2).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open raw v2: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, schemaDDL); err != nil {
		t.Fatalf("apply base DDL: %v", err)
	}
	for _, colMig := range v2ColumnMigrations {
		if colMig.Table == "topics" && colMig.Column == "read_inbox_max_id" {
			continue
		}
		if _, err := rawDB.ExecContext(ctx, colMig.DDL); err != nil {
			t.Fatalf("apply v2 col %s.%s: %v", colMig.Table, colMig.Column, err)
		}
	}
	for _, idxDDL := range v2IndexMigrations {
		if _, err := rawDB.ExecContext(ctx, idxDDL); err != nil {
			t.Fatalf("apply v2 idx: %v", err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO directory_meta (id, directory_seq, updated_at) VALUES (1, 9, 1000)`); err != nil {
		t.Fatalf("seed directory_meta: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO sync_state (id) VALUES (1)`); err != nil {
		t.Fatalf("seed sync_state: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO topics (session_id, subsession_id, anchor_msg_id, title, unread_count, reply_count, last_reply_msg_id, updated_at)
		VALUES ('-100999', 'topic:60', 60, 'Legacy Topic', 2, 3, 220, 1000)
	`); err != nil {
		t.Fatalf("seed legacy topic: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `PRAGMA user_version = 2;`); err != nil {
		t.Fatalf("set user_version=2: %v", err)
	}
	_ = rawDB.Close()

	// 2. Concurrent dual-connection Open() must idempotently add topics.read_inbox_max_id.
	var (
		wg     sync.WaitGroup
		stores [2]*Store
		errs   [2]error
	)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			stores[idx], errs[idx] = Open(ctx, dbPath)
		}(i)
	}
	close(start)
	wg.Wait()
	for i := 0; i < 2; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent Open[%d] failed: %v", i, errs[i])
		}
		if stores[i] != nil {
			_ = stores[i].Close()
		}
	}

	// 3. Re-open, verify schema version stays 2, existing topic preserved with default 0,
	//    and UpsertTopic updates & preserves non-zero read_inbox_max_id on conflict.
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-Open after migration: %v", err)
	}
	defer func() { _ = st.Close() }()

	if ver, err := st.SchemaVersion(ctx); err != nil || ver != CurrentSchemaVersion {
		t.Fatalf("SchemaVersion = (%d, %v), want (%d, nil)", ver, err, CurrentSchemaVersion)
	}
	got, ok, err := st.GetTopic(ctx, "-100999", "topic:60")
	if err != nil || !ok || got.ReadInboxMaxID != 0 || got.UnreadCount != 2 {
		t.Fatalf("GetTopic after migration = (%+v, %v, %v)", got, ok, err)
	}
	if err := st.UpsertTopic(ctx, TopicRecord{
		SessionID: "-100999", SubsessionID: "topic:60", AnchorMsgID: 60,
		Title: "Legacy Topic", UnreadCount: 2, ReadInboxMaxID: 210, LastReplyMsgID: 220,
	}); err != nil {
		t.Fatalf("UpsertTopic with ReadInboxMaxID=210: %v", err)
	}
	// UpsertTopic with ReadInboxMaxID=0 MUST preserve existing 210.
	if err := st.UpsertTopic(ctx, TopicRecord{
		SessionID: "-100999", SubsessionID: "topic:60", AnchorMsgID: 60,
		Title: "Legacy Topic", UnreadCount: 2, ReadInboxMaxID: 0, LastReplyMsgID: 220,
	}); err != nil {
		t.Fatalf("UpsertTopic with ReadInboxMaxID=0: %v", err)
	}
	topics, err := st.ListTopics(ctx, "-100999", 10)
	if err != nil || len(topics) != 1 || topics[0].ReadInboxMaxID != 210 {
		t.Fatalf("ListTopics after upsert = (%+v, %v), want ReadInboxMaxID=210", topics, err)
	}
}

func TestV2SameVersionConversationsCanDeleteAndReadOutboxMigration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v2-missing-conv-cols.db")

	// 1. Create an existing v2 DB missing ONLY conversations.can_delete_messages & read_outbox_max_id.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open raw v2: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, schemaDDL); err != nil {
		t.Fatalf("apply base DDL: %v", err)
	}
	for _, colMig := range v2ColumnMigrations {
		if colMig.Table == "conversations" && (colMig.Column == "can_delete_messages" || colMig.Column == "read_outbox_max_id") {
			continue
		}
		if _, err := rawDB.ExecContext(ctx, colMig.DDL); err != nil {
			t.Fatalf("apply v2 col %s.%s: %v", colMig.Table, colMig.Column, err)
		}
	}
	for _, idxDDL := range v2IndexMigrations {
		if _, err := rawDB.ExecContext(ctx, idxDDL); err != nil {
			t.Fatalf("apply v2 idx: %v", err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO directory_meta (id, directory_seq, updated_at) VALUES (1, 5, 1000)`); err != nil {
		t.Fatalf("seed directory_meta: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO sync_state (id) VALUES (1)`); err != nil {
		t.Fatalf("seed sync_state: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO conversations (session_id, chat_type, tg_id, peer_user_id, title, membership, can_pin_messages, updated_at)
		VALUES ('10001', 'private', 10001, '10001', 'Bob', 'joined', 1, 1000)
	`); err != nil {
		t.Fatalf("seed legacy dm: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `PRAGMA user_version = 2;`); err != nil {
		t.Fatalf("set user_version=2: %v", err)
	}
	_ = rawDB.Close()

	// 2. Concurrent dual-connection Open() idempotently adds both columns while keeping schema version 2.
	var (
		wg     sync.WaitGroup
		stores [2]*Store
		errs   [2]error
	)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			stores[idx], errs[idx] = Open(ctx, dbPath)
		}(i)
	}
	close(start)
	wg.Wait()
	for i := 0; i < 2; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent Open[%d] failed: %v", i, errs[i])
		}
		if stores[i] != nil {
			_ = stores[i].Close()
		}
	}

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-Open after migration: %v", err)
	}
	defer func() { _ = st.Close() }()

	if ver, err := st.SchemaVersion(ctx); err != nil || ver != CurrentSchemaVersion {
		t.Fatalf("SchemaVersion = (%d, %v), want (%d, nil)", ver, err, CurrentSchemaVersion)
	}

	// 3. Seed user with is_blocked=true and verify GetConversation / ListConversations join it.
	if _, err := st.UpsertUser(ctx, UserRecord{
		UserID:    "10001",
		FirstName: "Bob",
		IsBlocked: true,
		IsDeleted: false,
	}); err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	conv, ok, err := st.GetConversation(ctx, "10001")
	if err != nil || !ok || !conv.PeerIsBlocked || conv.PeerIsDeleted || conv.ReadOutboxMaxID != 0 {
		t.Fatalf("GetConversation after user seed = (%+v, %v, %v)", conv, ok, err)
	}
	list, err := st.ListConversations(ctx, ConversationFilter{})
	if err != nil || len(list) != 1 || !list[0].PeerIsBlocked {
		t.Fatalf("ListConversations = (%+v, %v)", list, err)
	}

	// Update user is_blocked=false & is_deleted=true via UpdateUserProfile -> reflected immediately.
	fVal, tVal := false, true
	if _, err := st.UpdateUserProfile(ctx, UserProfilePatch{
		UserID:    "10001",
		IsBlocked: &fVal,
		IsDeleted: &tVal,
	}); err != nil {
		t.Fatalf("UpdateUserProfile: %v", err)
	}
	conv, ok, err = st.GetConversation(ctx, "10001")
	if err != nil || !ok || conv.PeerIsBlocked || !conv.PeerIsDeleted {
		t.Fatalf("GetConversation after UpdateUserProfile = (%+v, %v, %v)", conv, ok, err)
	}

	// 4. AdvanceReadOutboxMaxID is monotonic & does NOT bump directory_seq.
	seqBefore, err := st.DirectorySeq(ctx)
	if err != nil {
		t.Fatalf("DirectorySeq: %v", err)
	}
	adv, err := st.AdvanceReadOutboxMaxID(ctx, "10001", 301)
	if err != nil || !adv {
		t.Fatalf("AdvanceReadOutboxMaxID(301) = (%v, %v), want (true, nil)", adv, err)
	}
	advDup, err := st.AdvanceReadOutboxMaxID(ctx, "10001", 300)
	if err != nil || advDup {
		t.Fatalf("AdvanceReadOutboxMaxID(300) = (%v, %v), want (false, nil)", advDup, err)
	}
	// UpsertConversationMetadata with ReadOutboxMaxID=0 MUST NOT regress 301.
	if _, err := st.UpsertConversationMetadata(ctx, ConversationRecord{
		SessionID:       "10001",
		ChatType:        "private",
		TGID:            10001,
		PeerUserID:      "10001",
		Title:           "Bob",
		ReadOutboxMaxID: 0,
	}); err != nil {
		t.Fatalf("UpsertConversationMetadata: %v", err)
	}
	// CanDeleteMessages update does NOT bump directory_seq.
	if _, err := st.UpdateConversationProfile(ctx, ConversationProfilePatch{
		SessionID:         "10001",
		CanDeleteMessages: &tVal,
	}); err != nil {
		t.Fatalf("UpdateConversationProfile: %v", err)
	}
	conv, ok, err = st.GetConversation(ctx, "10001")
	if err != nil || !ok || conv.ReadOutboxMaxID != 301 || !conv.CanDeleteMessages {
		t.Fatalf("GetConversation final = (%+v, %v, %v)", conv, ok, err)
	}
	seqAfter, err := st.DirectorySeq(ctx)
	if err != nil || seqAfter != seqBefore {
		t.Fatalf("directory_seq bumped unexpectedly: before=%d after=%d err=%v", seqBefore, seqAfter, err)
	}
}
