package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestStorePR2SyncStateConversationsMessagesAndMedia(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "telegram.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// 1. Sync state monotonic bot_last_update_id.
	if err := st.SetBotLastUpdateID(ctx, 100); err != nil {
		t.Fatalf("SetBotLastUpdateID: %v", err)
	}
	if err := st.SetBotLastUpdateID(ctx, 50); err != nil {
		t.Fatalf("SetBotLastUpdateID lower: %v", err)
	}
	ss, err := st.GetSyncState(ctx)
	if err != nil || ss.BotLastUpdateID != 100 {
		t.Fatalf("GetSyncState = (%+v, %v), want BotLastUpdateID=100", ss, err)
	}

	// 2. Conversations + filters + Bot coverage bounds.
	_, err = st.UpsertConversation(ctx, ConversationRecord{
		SessionID:        "42",
		ChatType:         "private",
		TGID:             42,
		PeerUserID:       "42",
		Title:            "Alice",
		Pinned:           true,
		HistoryExhausted: true,
	})
	if err != nil {
		t.Fatalf("UpsertConversation DM: %v", err)
	}
	_, err = st.UpsertConversation(ctx, ConversationRecord{
		SessionID:        "-1001234567890",
		ChatType:         "supergroup",
		TGID:             1234567890,
		Title:            "Forum",
		IsForum:          true,
		FolderArchive:    true,
		HistoryExhausted: true,
	})
	if err != nil {
		t.Fatalf("UpsertConversation group: %v", err)
	}

	pinnedTrue := true
	convs, err := st.ListConversations(ctx, ConversationFilter{Pinned: &pinnedTrue})
	if err != nil || len(convs) != 1 || convs[0].SessionID != "42" {
		t.Fatalf("ListConversations pinned=true: (%+v, %v)", convs, err)
	}
	convs, err = st.ListConversations(ctx, ConversationFilter{GroupID: "-1001234567890"})
	if err != nil || len(convs) != 1 || convs[0].SessionID != "-1001234567890" {
		t.Fatalf("ListConversations groupID: (%+v, %v)", convs, err)
	}

	// 3. Messages listing, bounded queries & search (Bot has no coverage gate).
	for _, m := range []MessageRecord{
		{SessionID: "42", MsgID: 5, TimestampMS: 1000, MsgType: "text", Visible: true, Content: "outside older"},
		{SessionID: "42", MsgID: 10, TimestampMS: 2000, MsgType: "text", Visible: true, Content: "hello world alpha"},
		{SessionID: "42", MsgID: 12, TimestampMS: 3000, MsgType: "text", Visible: true, Content: "hi"},
	} {
		if _, _, err := st.UpsertMessage(ctx, m); err != nil {
			t.Fatalf("UpsertMessage %d: %v", m.MsgID, err)
		}
	}
	if err := st.UpdateConversationLastMessage(ctx, "42", 10, 2000, "Alice: hello"); err != nil {
		t.Fatalf("UpdateConversationLastMessage 10: %v", err)
	}
	if err := st.UpdateConversationLastMessage(ctx, "42", 12, 3000, "Alice: hi"); err != nil {
		t.Fatalf("UpdateConversationLastMessage 12: %v", err)
	}
	conv, ok, err := st.GetConversation(ctx, "42")
	if err != nil || !ok || conv.LastMsgID != 12 || conv.LastMsgPreview != "Alice: hi" {
		t.Fatalf("GetConversation = (%+v, %v, %v)", conv, ok, err)
	}
	msgs, err := st.ListMessages(ctx, MessageListOptions{
		SessionID: "42",
	})
	if err != nil || len(msgs) != 3 || msgs[0].MsgID != 5 || msgs[2].MsgID != 12 {
		t.Fatalf("ListMessages = (%+v, %v)", msgs, err)
	}
	bounded, hasMore, err := st.QueryMessagesBoundedOlder(ctx, "42", "", 13, 1, MessageWindowFilter{}, 2)
	if err != nil || !hasMore || len(bounded) != 2 || bounded[0].MsgID != 10 || bounded[1].MsgID != 12 {
		t.Fatalf("QueryMessagesBoundedOlder = (%+v, hasMore=%v, err=%v)", bounded, hasMore, err)
	}

	// Short (<3 runes) and >=3 runes filtered search.
	shortRes, err := st.SearchMessagesFiltered(ctx, "hi", "42", "", "", "", 0, 0)
	if err != nil || len(shortRes) != 1 || shortRes[0].MsgID != 12 {
		t.Fatalf("SearchMessagesFiltered short = (%+v, %v)", shortRes, err)
	}
	ftsRes, err := st.SearchMessagesFiltered(ctx, "alpha", "42", "", "", "", 0, 0)
	if err != nil || len(ftsRes) != 1 || ftsRes[0].MsgID != 10 {
		t.Fatalf("SearchMessagesFiltered fts = (%+v, %v)", ftsRes, err)
	}

	// 4. Media asset upsert deduplication & LRU queries.
	a1, err := st.UpsertMediaAsset(ctx, MediaAssetRecord{
		FileID: "file_a", SourceKey: "bot:u1", Kind: "image", BotFileID: "bf1", SizeBytes: 100, LastAccessedAt: 1000,
	})
	if err != nil || a1.FileID != "file_a" {
		t.Fatalf("UpsertMediaAsset a1 = (%+v, %v)", a1, err)
	}
	// Duplicate source_key keeps original file_id.
	a1dup, err := st.UpsertMediaAsset(ctx, MediaAssetRecord{
		FileID: "file_other", SourceKey: "bot:u1", Kind: "image", BotFileID: "bf1_new", SizeBytes: 100,
	})
	if err != nil || a1dup.FileID != "file_a" || a1dup.BotFileID != "bf1_new" {
		t.Fatalf("UpsertMediaAsset dup = (%+v, %v)", a1dup, err)
	}
	if err := st.MarkMediaCached(ctx, "file_a", "/tmp/a.jpg", 100, "sha", "image/jpeg", "jpg", 2000); err != nil {
		t.Fatalf("MarkMediaCached: %v", err)
	}
	total, err := st.TotalCachedMediaBytes(ctx)
	if err != nil || total != 100 {
		t.Fatalf("TotalCachedMediaBytes = (%d, %v)", total, err)
	}
}
