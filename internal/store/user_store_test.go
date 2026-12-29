package store_test

import (
	"context"
	"testing"

	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestUserStoreFoldersContactsGroupsCoverageAndNonChannelDelete(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// 1. Folders replace / list / get
	if err := st.ReplaceFolders(ctx, []store.FolderRecord{
		{
			FolderID:          2,
			Title:             "Work",
			Emoticon:          "💼",
			PinnedSessionIDs:  []string{"-1001234567890"},
			IncludeSessionIDs: []string{"-1001234567890", "10001"},
			ExcludeSessionIDs: []string{},
			SortOrder:         1,
		},
	}); err != nil {
		t.Fatalf("ReplaceFolders: %v", err)
	}
	folders, err := st.ListFolders(ctx)
	if err != nil || len(folders) != 1 || folders[0].Title != "Work" || len(folders[0].IncludeSessionIDs) != 2 {
		t.Fatalf("ListFolders = (%+v, %v)", folders, err)
	}
	if f, ok, err := st.GetFolder(ctx, 2); err != nil || !ok || f.Emoticon != "💼" {
		t.Fatalf("GetFolder = (%+v, %v, %v)", f, ok, err)
	}

	// 2. Contacts directory filter: only is_contact=1 or DM peers (M7)
	if _, err := st.UpsertUser(ctx, store.UserRecord{UserID: "10001", FirstName: "Bob", IsContact: true}); err != nil {
		t.Fatalf("UpsertUser Bob: %v", err)
	}
	if _, err := st.UpsertUser(ctx, store.UserRecord{UserID: "10002", FirstName: "Carol", IsContact: false}); err != nil {
		t.Fatalf("UpsertUser Carol: %v", err)
	}
	if _, err := st.UpsertUser(ctx, store.UserRecord{UserID: "10003", FirstName: "Stranger", IsContact: false}); err != nil {
		t.Fatalf("UpsertUser Stranger: %v", err)
	}
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  "10002",
		ChatType:   "private",
		TGID:       10002,
		PeerUserID: "10002",
		Title:      "Carol",
	}); err != nil {
		t.Fatalf("UpsertConversation DM Carol: %v", err)
	}
	contacts, err := st.ListContacts(ctx)
	if err != nil || len(contacts) != 2 {
		t.Fatalf("ListContacts = (%+v, %v), want 2 (Bob + DM Carol, excluding Stranger)", contacts, err)
	}

	// 3. Groups & members + history_holes gap tracking
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:      "-1001234567890",
		ChatType:       "supergroup",
		TGID:           1234567890,
		Title:          "Eng",
		MemberCount:    2,
		MembersPartial: false,
	}); err != nil {
		t.Fatalf("UpsertConversation Eng: %v", err)
	}
	if _, err := st.ReplaceGroupMembers(ctx, "-1001234567890", []store.GroupMemberRecord{
		{UserID: "10001", Role: "admin"},
		{UserID: "10002", Role: "member"},
	}); err != nil {
		t.Fatalf("ReplaceGroupMembers: %v", err)
	}
	groups, err := st.ListGroups(ctx)
	if err != nil || len(groups) != 1 {
		t.Fatalf("ListGroups = (%+v, %v)", groups, err)
	}
	members, err := st.ListGroupMembers(ctx, "-1001234567890")
	if err != nil || len(members) != 2 {
		t.Fatalf("ListGroupMembers = (%+v, %v)", members, err)
	}

	// Initialize thread -> [1, MaxHoleMsgID]; PunchLiveMessageTx(25) keeps [1, 24] open and opens tail hole?
	// Specifically PunchLiveMessageTx on [1, MaxHoleMsgID] trims to [1, 24]!
	if err := st.EnsureThreadInitialized(ctx, "-1001234567890", 0, true); err != nil {
		t.Fatalf("EnsureThreadInitialized: %v", err)
	}
	if err := st.WithTx(ctx, func(txCtx context.Context) error {
		return st.PunchLiveMessageTx(txCtx, "-1001234567890", 0, 25, true)
	}); err != nil {
		t.Fatalf("PunchLiveMessageTx: %v", err)
	}
	holes, err := st.ListHoles(ctx, "-1001234567890", 0)
	if err != nil || len(holes) != 1 || holes[0].LowerID != 1 || holes[0].UpperID != 24 {
		t.Fatalf("expected [1, 24] after PunchLiveMessageTx(25), got (%+v, %v)", holes, err)
	}

	// 4. M3: Non-channel delete with refresh must NOT touch colliding channel msg_id
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    "10002",
		MsgID:        42,
		IsChannelBox: false,
		SenderName:   "Carol",
		TimestampMS:  1000,
		MsgType:      "text",
		Visible:      true,
		Content:      "hello carol",
	}); err != nil {
		t.Fatalf("UpsertMessage DM: %v", err)
	}
	if err := st.UpdateConversationLastMessage(ctx, "10002", 42, 1000, "Carol: hello carol"); err != nil {
		t.Fatalf("UpdateConversationLastMessage DM: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:    "-1001234567890",
		MsgID:        42,
		IsChannelBox: true,
		SenderName:   "Bob",
		TimestampMS:  2000,
		MsgType:      "text",
		Visible:      true,
		Content:      "hello supergroup",
	}); err != nil {
		t.Fatalf("UpsertMessage Channel: %v", err)
	}

	deleted, _, err := st.DeleteNonChannelMessagesAndRefresh(ctx, []int64{42})
	if err != nil {
		t.Fatalf("DeleteNonChannelMessagesAndRefresh: %v", err)
	}
	if len(deleted) != 1 || deleted[0].SessionID != "10002" {
		t.Fatalf("deleted = %+v, want only DM 10002", deleted)
	}
	dmConv, _, _ := st.GetConversation(ctx, "10002")
	if dmConv.LastMsgID != 0 || dmConv.LastMsgPreview != "" {
		t.Fatalf("expected DM preview cleared after deleting sole message, got %+v", dmConv)
	}
	chMsg, ok, _ := st.GetMessage(ctx, "-1001234567890", 42)
	if !ok || !chMsg.Visible || chMsg.IsDeleted {
		t.Fatalf("channel msg_id=42 must remain untouched: %+v", chMsg)
	}

	// 5. Media asset MTProto fields update on conflict
	saved, err := st.UpsertMediaAsset(ctx, store.MediaAssetRecord{
		FileID:        "file_01test",
		SourceKey:     "tg:doc:999",
		Kind:          "file",
		DCID:          5,
		TGFileID:      999,
		TGAccessHash:  123456,
		FileReference: []byte{1, 2, 3},
	})
	if err != nil {
		t.Fatalf("UpsertMediaAsset: %v", err)
	}
	updated, err := st.UpsertMediaAsset(ctx, store.MediaAssetRecord{
		FileID:        "file_02ignored",
		SourceKey:     "tg:doc:999",
		Kind:          "file",
		DCID:          5,
		TGFileID:      999,
		TGAccessHash:  123456,
		FileReference: []byte{4, 5, 6},
	})
	if err != nil || updated.FileID != saved.FileID || len(updated.FileReference) != 3 || updated.FileReference[0] != 4 {
		t.Fatalf("UpsertMediaAsset conflict update = (%+v, %v)", updated, err)
	}

	// 6. Peer access hash lookups
	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:     "user",
		TGID:         10001,
		AccessHash:   777888,
		UsernameNorm: "@Bob_Dev",
		Phone:        "+8613800138000",
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}
	if rec, ok, err := st.LookupPeerByUsername(ctx, "bob_dev"); err != nil || !ok || rec.AccessHash != 777888 {
		t.Fatalf("LookupPeerByUsername = (%+v, %v, %v)", rec, ok, err)
	}
	if rec, ok, err := st.LookupPeerByPhone(ctx, "+8613800138000"); err != nil || !ok || rec.TGID != 10001 {
		t.Fatalf("LookupPeerByPhone = (%+v, %v, %v)", rec, ok, err)
	}
}
