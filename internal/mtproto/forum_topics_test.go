package mtproto

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/rs/zerolog"

	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func TestEngineSyncForumTopicsAssociatesTopMessagesAndReplyCount(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "forum-topics.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:   "channel",
		TGID:       777001,
		AccessHash: 998877,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}

	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.MessagesGetForumTopicsRequest)
		if !ok {
			t.Fatalf("unexpected RPC request %T", input)
		}
		if req.Limit != 50 {
			t.Fatalf("limit = %d, want 50", req.Limit)
		}
		resp := &tg.MessagesForumTopics{
			Count: 3,
			Topics: []tg.ForumTopicClass{
				&tg.ForumTopic{ID: 1, Peer: &tg.PeerChannel{ChannelID: 777001}, FromID: &tg.PeerUser{UserID: 2001}, Title: "General", TopMessage: 500, UnreadCount: 2, Date: 1700000000},
				&tg.ForumTopic{ID: 50, Peer: &tg.PeerChannel{ChannelID: 777001}, FromID: &tg.PeerUser{UserID: 2001}, Title: "后端架构", TopMessage: 120, UnreadCount: 4, Date: 1700000010, Pinned: true},
				&tg.ForumTopic{ID: 60, Peer: &tg.PeerChannel{ChannelID: 777001}, FromID: &tg.PeerUser{UserID: 2002}, Title: "已读讨论", TopMessage: 145, UnreadCount: 0, Date: 1700000020},
			},
			Messages: []tg.MessageClass{
				&tg.Message{
					ID:      120,
					PeerID:  &tg.PeerChannel{ChannelID: 777001},
					FromID:  &tg.PeerUser{UserID: 2001},
					Date:    1700001200,
					Message: "接口已经联调完成",
				},
				&tg.Message{
					ID:      145,
					PeerID:  &tg.PeerChannel{ChannelID: 777001},
					FromID:  &tg.PeerUser{UserID: 2002},
					Date:    1700001450,
					Message: "回归全部通过",
				},
			},
			Users: []tg.UserClass{
				&tg.User{ID: 2001, FirstName: "Alice", Username: "alice_dev"},
				&tg.User{ID: 2002, FirstName: "Bob", LastName: "Lin"},
			},
			Chats: []tg.ChatClass{
				&tg.Channel{ID: 777001, Title: "研发大群", Forum: true, Photo: &tg.ChatPhotoEmpty{}},
			},
		}
		var buf bin.Buffer
		if err := resp.Encode(&buf); err != nil {
			return err
		}
		return output.Decode(&buf)
	}}, st, &UserProfile{ID: 42, Username: "selfuser"}, zerolog.Nop())

	peer, err := tgid.FromChannel(777001)
	if err != nil {
		t.Fatalf("FromChannel: %v", err)
	}
	topics, complete, err := eng.SyncForumTopics(ctx, peer, 50)
	if err != nil {
		t.Fatalf("SyncForumTopics: %v", err)
	}
	if !complete {
		t.Fatalf("SyncForumTopics complete = false, want true")
	}
	if len(topics) != 3 {
		t.Fatalf("topics len = %d, want 3 (including General as internal topic:1): %+v", len(topics), topics)
	}

	t1 := topics[0]
	if t1.SubsessionID != store.GeneralTopicSubsessionID || t1.AnchorMsgID != 1 || t1.Title != "General" || t1.UnreadCount != 2 || t1.LastReplyMsgID != 500 {
		t.Fatalf("General topic:1 mismatch: %+v", t1)
	}

	t50 := topics[1]
	if t50.SubsessionID != "topic:50" || t50.ReplyCount != 4 || t50.UnreadCount != 4 ||
		t50.LastReplyMsgID != 120 || t50.LastReplyTimeMS != 1700001200*1000 ||
		!strings.Contains(t50.LastReplyPreview, "Alice") || !strings.Contains(t50.LastReplyPreview, "接口已经联调完成") {
		t.Fatalf("topic:50 mismatch: %+v", t50)
	}

	t60 := topics[2]
	if t60.SubsessionID != "topic:60" || t60.ReplyCount != 1 || t60.UnreadCount != 0 ||
		t60.LastReplyMsgID != 145 || t60.LastReplyTimeMS != 1700001450*1000 ||
		!strings.Contains(t60.LastReplyPreview, "Bob Lin") || !strings.Contains(t60.LastReplyPreview, "回归全部通过") {
		t.Fatalf("topic:60 mismatch: %+v", t60)
	}
}
