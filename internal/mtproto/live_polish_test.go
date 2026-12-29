package mtproto

import (
	"context"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/rs/zerolog"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func TestResolveInputPeerStrictAndAvatarMinHashFallback(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(context.Context, bin.Encoder, bin.Decoder) error {
		return nil
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	// Seed a min_only=1 user hash.
	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:   "user",
		TGID:       990001001,
		AccessHash: 777000111222333,
		MinOnly:    true,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash(min): %v", err)
	}

	// 1. Strict resolveInputPeer MUST fail instead of silently sending AccessHash: 0!
	if ip, err := eng.resolveInputPeer(ctx, tgid.Peer{Kind: tgid.KindUser, PlainID: 990001001}); err == nil {
		t.Fatalf("resolveInputPeer(min_only user) unexpectedly succeeded with %#v, want error", ip)
	}

	// 2. Avatar resolver MUST succeed using the non-zero min hash (never AccessHash: 0!).
	avPeer, err := eng.resolveAvatarInputPeer(ctx, "user", 990001001)
	if err != nil {
		t.Fatalf("resolveAvatarInputPeer(min_only user): %v", err)
	}
	uPeer, ok := avPeer.(*tg.InputPeerUser)
	if !ok || uPeer.UserID != 990001001 || uPeer.AccessHash != 777000111222333 {
		t.Fatalf("resolveAvatarInputPeer(min_only user) = %#v", avPeer)
	}

	// 3. When user has NO hash at all, fallback to InputPeerUserFromMessage via latest stored group/channel message.
	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:   "channel",
		TGID:       9900001001,
		AccessHash: 555666777,
		MinOnly:    false,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash(channel): %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID:   "-1009900001001",
		MsgID:       12059,
		SenderID:    "66778899",
		SenderName:  "NoHashUser",
		TimestampMS: 1700000100000,
		MsgType:     model.MessageTypeText,
		Visible:     true,
		Content:     "hello from group",
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	fromMsgPeer, err := eng.resolveAvatarInputPeer(ctx, "user", 66778899)
	if err != nil {
		t.Fatalf("resolveAvatarInputPeer(from message): %v", err)
	}
	fm, ok := fromMsgPeer.(*tg.InputPeerUserFromMessage)
	if !ok || fm.UserID != 66778899 || fm.MsgID != 12059 {
		t.Fatalf("expected InputPeerUserFromMessage(user=66778899, msg=12059), got %#v", fromMsgPeer)
	}
	if ch, ok := fm.Peer.(*tg.InputPeerChannel); !ok || ch.ChannelID != 9900001001 || ch.AccessHash != 555666777 {
		t.Fatalf("unexpected source peer on InputPeerUserFromMessage: %#v", fm.Peer)
	}

	// 4. Completely unknown user (no hash, no message) MUST return error (never AccessHash: 0!).
	if ip, err := eng.resolveAvatarInputPeer(ctx, "user", 999999111); err == nil {
		t.Fatalf("resolveAvatarInputPeer(unknown user) unexpectedly succeeded with %#v", ip)
	}
}

func TestFetchGroupMembersHiddenAdminsOnlyNotComplete(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:   "channel",
		TGID:       9900002002,
		AccessHash: 444555666,
		MinOnly:    false,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID:   "-1009900002002",
		ChatType:    contract.ChatTypeSupergroup,
		TGID:        9900002002,
		Title:       "Synthetic Supergroup",
		MemberCount: 6400,
		OnlineCount: 310,
	}); err != nil {
		t.Fatalf("UpsertConversationMetadata: %v", err)
	}

	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch input.(type) {
		case *tg.ChannelsGetParticipantsRequest:
			parts := make([]tg.ChannelParticipantClass, 0, 20)
			users := make([]tg.UserClass, 0, 20)
			for i := int64(1); i <= 20; i++ {
				if i == 1 {
					parts = append(parts, &tg.ChannelParticipantCreator{UserID: 1000 + i})
				} else {
					parts = append(parts, &tg.ChannelParticipantAdmin{UserID: 1000 + i})
				}
				users = append(users, &tg.User{ID: 1000 + i, FirstName: "Admin"})
			}
			resp := &tg.ChannelsChannelParticipants{
				Count:        20,
				Participants: parts,
				Users:        users,
			}
			var buf bin.Buffer
			if err := resp.Encode(&buf); err != nil {
				return err
			}
			return output.Decode(&buf)
		default:
			t.Fatalf("unexpected RPC %T", input)
			return nil
		}
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	res, err := eng.FetchGroupMembers(ctx, tgid.Peer{Kind: tgid.KindChannel, PlainID: 9900002002})
	if err != nil {
		t.Fatalf("FetchGroupMembers: %v", err)
	}
	if res.Complete {
		t.Fatalf("FetchGroupMembers marked Complete=true for admin-only hidden-members supergroup (count=%d, len=%d)", res.TotalCount, len(res.Members))
	}
}

func TestFetchPinnedMessagesMediaOnlyEmptySnippet(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:   "channel",
		TGID:       9900001001,
		AccessHash: 999888777,
		MinOnly:    false,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}

	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch input.(type) {
		case *tg.MessagesSearchRequest:
			m1 := &tg.Message{
				ID:     201,
				PeerID: &tg.PeerChannel{ChannelID: 9900001001},
				FromID: &tg.PeerChannel{ChannelID: 9900001001},
				Date:   1700000100,
			}
			m1.SetMedia(&tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 1}})
			m2 := &tg.Message{
				ID:      200,
				PeerID:  &tg.PeerChannel{ChannelID: 9900001001},
				FromID:  &tg.PeerChannel{ChannelID: 9900001001},
				Date:    1700000090,
				Message: "Pinned caption",
			}
			m2.SetMedia(&tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 2}})
			ch := &tg.Channel{
				ID:    9900001001,
				Title: "Synthetic Broadcast",
				Photo: &tg.ChatPhotoEmpty{},
			}
			ch.SetUsername("synth_broadcast")
			resp := &tg.MessagesChannelMessages{
				Count:    2,
				Messages: []tg.MessageClass{m1, m2},
				Chats:    []tg.ChatClass{ch},
			}
			var buf bin.Buffer
			if err := resp.Encode(&buf); err != nil {
				return err
			}
			return output.Decode(&buf)
		default:
			t.Fatalf("unexpected RPC %T", input)
			return nil
		}
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	res, err := eng.FetchPinnedMessages(ctx, tgid.Peer{Kind: tgid.KindChannel, PlainID: 9900001001}, "", false, 10)
	if err != nil {
		t.Fatalf("FetchPinnedMessages: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 pinned items, got %+v", res.Items)
	}
	if res.Items[0].MediaType != model.MessageTypeImage || res.Items[0].Snippet != "" {
		t.Fatalf("media-only pinned item = %+v, want MediaType=image Snippet=\"\"", res.Items[0])
	}
	if res.Items[0].SenderName != "Synthetic Broadcast" || res.Items[0].SenderUsername != "synth_broadcast" {
		t.Fatalf("online pinned channel sender = (%q, %q), want (Synthetic Broadcast, synth_broadcast)", res.Items[0].SenderName, res.Items[0].SenderUsername)
	}
	if res.Items[1].MediaType != model.MessageTypeImage || res.Items[1].Snippet != "Pinned caption" {
		t.Fatalf("captioned pinned item = %+v, want Snippet=\"Pinned caption\"", res.Items[1])
	}
}
