package store_test

import (
	"context"
	"testing"

	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestSchemaVersionIs4(t *testing.T) {
	if store.CurrentSchemaVersion != 4 {
		t.Fatalf("CurrentSchemaVersion = %d, want 4 (SPEC v3.0-r3 §1.1)", store.CurrentSchemaVersion)
	}
}

func TestServerAuthoritativeReadPrimitivesAndDeleteRefresh(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Unknown session -> Changed=false, err=nil.
	if res, err := st.ApplyAuthoritativeDialogRead(ctx, "999999", 50, 0, 0); err != nil || res.Changed {
		t.Fatalf("unknown session = (%+v, %v), want unchanged nil", res, err)
	}

	sid := "100601"
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:           sid,
		ChatType:            contract.ChatTypePrivate,
		TGID:                100601,
		Title:               "Synthetic Peer",
		UnreadCount:         5,
		UnreadMentionsCount: 2,
		ReadInboxMaxID:      100,
		LastMsgID:           105,
	}); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	for id := int64(101); id <= 105; id++ {
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID:     sid,
			MsgID:         id,
			SenderID:      sid,
			SenderName:    "Peer",
			IsMentionSelf: id == 102 || id == 105,
			TimestampMS:   1700000000000 + id*1000,
			MsgType:       model.MessageTypeText,
			Visible:       true,
			Content:       "m",
		}); err != nil {
			t.Fatalf("seed msg %d: %v", id, err)
		}
	}

	// CountUnreadAfter counts local incoming visible messages > watermark.
	unreadAfter102, mentionsAfter102, err := st.CountUnreadAfter(ctx, sid, "", 102, 0)
	if err != nil || unreadAfter102 != 3 || mentionsAfter102 != 1 {
		t.Fatalf("CountUnreadAfter(102) = (%d, %d, %v), want (3, 1, nil)", unreadAfter102, mentionsAfter102, err)
	}

	// SetDialogReadTx writes exact server-authoritative values without local formula clamping.
	var changed bool
	if err := st.WithTx(ctx, func(txCtx context.Context) error {
		var txErr error
		changed, txErr = st.SetDialogReadTx(txCtx, sid, 102, 3, 1)
		return txErr
	}); err != nil {
		t.Fatalf("SetDialogReadTx: %v", err)
	}
	convRead, _, _ := st.GetConversation(ctx, sid)
	if !changed || convRead.ReadInboxMaxID != 102 || convRead.UnreadCount != 3 || convRead.UnreadMentionsCount != 1 {
		t.Fatalf("SetDialogReadTx = (changed=%v, %+v), want changed (102, 3, 1)", changed, convRead)
	}

	// M12: First-time delete of unread inbound message 105 (> watermark 102) decrements unread 3 -> 2 and mentions 1 -> 0;
	// repeating the same delete is strictly idempotent (stays 2, 0).
	if _, _, err := st.DeleteNonChannelMessagesAndRefresh(ctx, []int64{105}); err != nil {
		t.Fatalf("DeleteNonChannelMessagesAndRefresh(105): %v", err)
	}
	conv, ok, err := st.GetConversation(ctx, sid)
	if err != nil || !ok {
		t.Fatalf("GetConversation: (%+v, %v, %v)", conv, ok, err)
	}
	if conv.LastMsgID != 104 || conv.UnreadCount != 2 || conv.UnreadMentionsCount != 0 {
		t.Fatalf("after delete 105: last=%d unread=%d mentions=%d, want (104, 2, 0)", conv.LastMsgID, conv.UnreadCount, conv.UnreadMentionsCount)
	}
	if _, _, err := st.DeleteNonChannelMessagesAndRefresh(ctx, []int64{105}); err != nil {
		t.Fatalf("repeat DeleteNonChannelMessagesAndRefresh(105): %v", err)
	}
	convRepeat, _, _ := st.GetConversation(ctx, sid)
	if convRepeat.UnreadCount != 2 {
		t.Fatalf("repeat delete decremented unread again: %d, want 2", convRepeat.UnreadCount)
	}

	// M12 + NB #7: Forum topic delete decrements topic & parent unread using THAT topic's own read_inbox_max_id.
	forumID := "-1009933001"
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 9933001, Title: "Forum Delete Test",
		IsForum: true, ReadInboxMaxID: 50, UnreadCount: 3, LastMsgID: 105,
	}); err != nil {
		t.Fatalf("seed forum: %v", err)
	}
	if err := st.UpsertTopic(ctx, store.TopicRecord{
		SessionID: forumID, SubsessionID: "topic:20", AnchorMsgID: 20, Title: "Topic 20",
		ReadInboxMaxID: 102, UnreadCount: 1, ReplyCount: 2, LastReplyMsgID: 105,
	}); err != nil {
		t.Fatalf("seed topic:20: %v", err)
	}
	for _, mid := range []int64{102, 105} {
		if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
			SessionID: forumID, MsgID: mid, IsChannelBox: true, SubsessionID: "topic:20",
			SenderID: "20001", SenderName: "Bob", TimestampMS: mid * 1000,
			MsgType: "text", Visible: true, Content: "reply",
		}); err != nil {
			t.Fatalf("seed forum msg %d: %v", mid, err)
		}
	}
	// Deleting 105 (> topic watermark 102) decrements topic unread 1->0 and parent unread 3->2;
	// deleting 102 (<= topic watermark 102, even though > parent watermark 50!) does NOT decrement unread!
	if _, _, err := st.DeleteSessionMessagesAndRefresh(ctx, forumID, []int64{105}); err != nil {
		t.Fatalf("DeleteSessionMessagesAndRefresh(105): %v", err)
	}
	t20, ok, err := st.GetTopic(ctx, forumID, "topic:20")
	if err != nil || !ok {
		t.Fatalf("GetTopic: (%+v, %v, %v)", t20, ok, err)
	}
	forumConv, _, _ := st.GetConversation(ctx, forumID)
	if t20.LastReplyMsgID != 102 || t20.ReplyCount != 1 || t20.UnreadCount != 0 || forumConv.UnreadCount != 2 {
		t.Fatalf("after forum delete 105: topic=(last=%d reply=%d unread=%d) parentUnread=%d, want (102, 1, 0) parent=2",
			t20.LastReplyMsgID, t20.ReplyCount, t20.UnreadCount, forumConv.UnreadCount)
	}
	if _, _, err := st.DeleteSessionMessagesAndRefresh(ctx, forumID, []int64{102}); err != nil {
		t.Fatalf("DeleteSessionMessagesAndRefresh(102): %v", err)
	}
	forumConv2, _, _ := st.GetConversation(ctx, forumID)
	if forumConv2.UnreadCount != 2 {
		t.Fatalf("deleting read topic msg 102 (<= topic watermark 102, > parent 50) changed parentUnread to %d, want 2", forumConv2.UnreadCount)
	}
}
