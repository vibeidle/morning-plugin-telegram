package store_test

import (
	"context"
	"testing"

	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestLookupPeerAccessHashAnyPreservesMinOnlyBoundary(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	// 1. min_only=1 with non-zero hash: strict LookupPeerAccessHash MUST reject, LookupPeerAccessHashAny MUST return it.
	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:   "user",
		TGID:       990001001,
		AccessHash: 777000111222333,
		MinOnly:    true,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash(min_only=1): %v", err)
	}
	if h, ok, err := st.LookupPeerAccessHash(ctx, "user", 990001001); err != nil || ok || h != 0 {
		t.Fatalf("strict LookupPeerAccessHash(min_only=1) = (%d, %v, %v), want (0, false, nil)", h, ok, err)
	}
	h, minOnly, ok, err := st.LookupPeerAccessHashAny(ctx, "user", 990001001)
	if err != nil || !ok || !minOnly || h != 777000111222333 {
		t.Fatalf("LookupPeerAccessHashAny(min_only=1) = (%d, min=%v, ok=%v, err=%v), want (777000111222333, true, true, nil)", h, minOnly, ok, err)
	}

	// 2. Zero hash MUST NOT be returned by either lookup; later non-zero min hash fills it without clearing min_only.
	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:   "user",
		TGID:       9001,
		AccessHash: 0,
		MinOnly:    true,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash(zero): %v", err)
	}
	if h, minOnly, ok, err := st.LookupPeerAccessHashAny(ctx, "user", 9001); err != nil || ok || h != 0 || minOnly {
		t.Fatalf("LookupPeerAccessHashAny(zero) = (%d, %v, %v, %v), want (0, false, false, nil)", h, minOnly, ok, err)
	}
	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:   "user",
		TGID:       9001,
		AccessHash: 777888,
		MinOnly:    true,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash(fill min hash): %v", err)
	}
	if h, ok, err := st.LookupPeerAccessHash(ctx, "user", 9001); err != nil || ok || h != 0 {
		t.Fatalf("strict LookupPeerAccessHash(9001) = (%d, %v, %v), want (0, false, nil)", h, ok, err)
	}
	if h, minOnly, ok, err := st.LookupPeerAccessHashAny(ctx, "user", 9001); err != nil || !ok || !minOnly || h != 777888 {
		t.Fatalf("LookupPeerAccessHashAny(9001) = (%d, %v, %v, %v), want (777888, true, true, nil)", h, minOnly, ok, err)
	}

	// 3. Promoting to min_only=0 makes both lookups return the non-min hash.
	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:   "user",
		TGID:       990001001,
		AccessHash: 999000111,
		MinOnly:    false,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash(promote): %v", err)
	}
	if h, ok, err := st.LookupPeerAccessHash(ctx, "user", 990001001); err != nil || !ok || h != 999000111 {
		t.Fatalf("strict LookupPeerAccessHash(promoted) = (%d, %v, %v), want (999000111, true, nil)", h, ok, err)
	}
	if h, minOnly, ok, err := st.LookupPeerAccessHashAny(ctx, "user", 990001001); err != nil || !ok || minOnly || h != 999000111 {
		t.Fatalf("LookupPeerAccessHashAny(promoted) = (%d, %v, %v, %v), want (999000111, false, true, nil)", h, minOnly, ok, err)
	}

	// 4. FindLatestUserSourceMessage returns the most recent group/channel message from a user.
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   "-1009900001001",
		MsgID:       12000,
		SenderID:    "555444",
		SenderName:  "Member",
		TimestampMS: 1700000001000,
		MsgType:     model.MessageTypeText,
		Visible:     true,
		Content:     "first",
	}); err != nil {
		t.Fatalf("UpsertMessage(1): %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   "-1009900001001",
		MsgID:       12100,
		SenderID:    "555444",
		SenderName:  "Member",
		TimestampMS: 1700000002000,
		MsgType:     model.MessageTypeText,
		Visible:     true,
		Content:     "second",
	}); err != nil {
		t.Fatalf("UpsertMessage(2): %v", err)
	}
	srcSess, srcMsgID, found, err := st.FindLatestUserSourceMessage(ctx, "555444")
	if err != nil || !found || srcSess != "-1009900001001" || srcMsgID != 12100 {
		t.Fatalf("FindLatestUserSourceMessage = (%q, %d, %v, %v), want (-1009900001001, 12100, true, nil)", srcSess, srcMsgID, found, err)
	}
}

func TestGetConversationsByIDs(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:    "-10011223344",
		ChatType:     contract.ChatTypeChannel,
		TGID:         11223344,
		Title:        "Synthetic Broadcast",
		Username:     "synth_broadcast",
		AvatarFileID: "media://file_synth_chan.jpg",
	}); err != nil {
		t.Fatalf("UpsertConversationMetadata: %v", err)
	}
	got, err := st.GetConversationsByIDs(ctx, []string{"-10011223344", "-100999999", "-10011223344"})
	if err != nil {
		t.Fatalf("GetConversationsByIDs: %v", err)
	}
	if len(got) != 1 || got["-10011223344"].AvatarFileID != "media://file_synth_chan.jpg" || got["-10011223344"].Username != "synth_broadcast" {
		t.Fatalf("GetConversationsByIDs = %+v", got)
	}
}

func TestAdvanceConversationAndTopicReadInboxMonotonic(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	sid := "-100888777666"
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:           sid,
		ChatType:            contract.ChatTypeSupergroup,
		TGID:                888777666,
		Title:               "Active Group",
		IsForum:             true,
		UnreadCount:         5,
		UnreadMentionsCount: 2,
		ReadInboxMaxID:      100,
		LastMsgID:           105,
	}); err != nil {
		t.Fatalf("UpsertConversationMetadata: %v", err)
	}
	if err := st.UpsertTopic(ctx, store.TopicRecord{
		SessionID:      sid,
		SubsessionID:   "topic:10",
		AnchorMsgID:    10,
		Title:          "General Dev",
		UnreadCount:    3,
		ReadInboxMaxID: 100,
		LastReplyMsgID: 105,
	}); err != nil {
		t.Fatalf("UpsertTopic: %v", err)
	}

	// Monotonic read_inbox_max_id advance without fabricating unreadCount.
	changed, err := st.AdvanceConversationReadInboxMaxID(ctx, sid, 103)
	if err != nil || !changed {
		t.Fatalf("AdvanceConversationReadInboxMaxID(103) = (%v, %v), want (true, nil)", changed, err)
	}
	conv, _, _ := st.GetConversation(ctx, sid)
	if conv.ReadInboxMaxID != 103 || conv.UnreadCount != 5 {
		t.Fatalf("conv after advance(103) = (read=%d, unread=%d), want (103, 5)", conv.ReadInboxMaxID, conv.UnreadCount)
	}
	// Lower maxID is a strict no-op.
	changed, err = st.AdvanceConversationReadInboxMaxID(ctx, sid, 101)
	if err != nil || changed {
		t.Fatalf("AdvanceConversationReadInboxMaxID(101) = (%v, %v), want (false, nil)", changed, err)
	}

	// Server-authoritative apply writes exact unreadCount & mentionsCount.
	res, err := st.ApplyAuthoritativeDialogRead(ctx, sid, 105, 0, 0)
	if err != nil || !res.Changed || res.ReadInboxMaxID != 105 || res.UnreadCount != 0 || res.UnreadMentionsCount != 0 {
		t.Fatalf("ApplyAuthoritativeDialogRead(105, 0, 0) = (%+v, %v)", res, err)
	}

	// Topic monotonic advance + server-authoritative SetTopicReadTx.
	tChanged, tRec, err := st.AdvanceTopicReadInboxMaxID(ctx, sid, "topic:10", 103)
	if err != nil || !tChanged || tRec.ReadInboxMaxID != 103 || tRec.UnreadCount != 3 {
		t.Fatalf("AdvanceTopicReadInboxMaxID(103) = (%v, %+v, %v)", tChanged, tRec, err)
	}
	if err := st.WithTx(ctx, func(txCtx context.Context) error {
		var sErr error
		tChanged, sErr = st.SetTopicReadTx(txCtx, sid, "topic:10", 105, 0)
		return sErr
	}); err != nil {
		t.Fatalf("SetTopicReadTx: %v", err)
	}
	topic, _, _ := st.GetTopic(ctx, sid, "topic:10")
	if !tChanged || topic.ReadInboxMaxID != 105 || topic.UnreadCount != 0 {
		t.Fatalf("SetTopicReadTx(105, 0) = (changed=%v, %+v)", tChanged, topic)
	}
}

func TestUpsertMediaAssetPreservesCachedSniffedMIME(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	first, err := st.UpsertMediaAsset(ctx, store.MediaAssetRecord{
		FileID:    "file_thumb_1122",
		SourceKey: "tg:doc:1122:thumb:s",
		Kind:      "thumb",
		TGFileID:  1122,
		ThumbSize: "s",
		MIMEType:  "image/webp",
		Ext:       "webp",
	})
	if err != nil {
		t.Fatalf("first UpsertMediaAsset: %v", err)
	}
	if err := st.MarkMediaCached(ctx, first.FileID, "/tmp/file_thumb_1122.jpg", 256, "deadbeef", "image/jpeg", "jpg", 1700000000000); err != nil {
		t.Fatalf("MarkMediaCached: %v", err)
	}

	// Second registration with default image/webp MUST NOT overwrite cached sniffed image/jpeg.
	second, err := st.UpsertMediaAsset(ctx, store.MediaAssetRecord{
		FileID:    "file_thumb_1122_dup",
		SourceKey: "tg:doc:1122:thumb:s",
		Kind:      "thumb",
		TGFileID:  1122,
		ThumbSize: "s",
		MIMEType:  "image/webp",
		Ext:       "webp",
	})
	if err != nil {
		t.Fatalf("second UpsertMediaAsset: %v", err)
	}
	if second.FileID != first.FileID {
		t.Fatalf("expected reused FileID %q, got %q", first.FileID, second.FileID)
	}
	if second.MIMEType != "image/jpeg" {
		t.Fatalf("UpsertMediaAsset clobbered sniffed MIMEType: got %q, want image/jpeg", second.MIMEType)
	}
}
