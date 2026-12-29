package mtproto

import (
	"context"
	json "encoding/json/v2"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func TestWave2ReviewM1CanDeleteMessagesAndM3ReadOutbox(t *testing.T) {
	// --- M1: CanDeleteMessages is strictly independent from CanPinMessages & DefaultBannedRights ---
	pinnedOrder := 0

	// 1. Public supergroup allowing ordinary members to pin: canPinMessages=true, canDeleteMessages=false!
	openSupergroupPeer, _ := tgid.FromChannel(1234567890)
	openSupergroup := &tg.Channel{
		ID:        1234567890,
		Megagroup: true,
		Username:  "public_comm",
		Title:     "Public Community",
		Creator:   false,
	}
	openConv := buildConversationFromDialog(
		&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 1234567890}},
		openSupergroupPeer,
		tg.Entities{Channels: map[int64]*tg.Channel{1234567890: openSupergroup}},
		&pinnedOrder,
	)
	if !openConv.CanPinMessages || openConv.CanDeleteMessages {
		t.Fatalf("open supergroup ordinary member: CanPinMessages=%v CanDeleteMessages=%v, want (true, false)", openConv.CanPinMessages, openConv.CanDeleteMessages)
	}
	openSess := mapper.ConversationToModelSession(openConv)
	var openEnv contract.SessionPayloadEnvelope
	if err := json.Unmarshal(openSess.Payload, &openEnv); err != nil || openEnv.Telegram == nil {
		t.Fatalf("unmarshal open supergroup session payload: %v", err)
	}
	if !openEnv.Telegram.CanPinMessages || openEnv.Telegram.CanDeleteMessages {
		t.Fatalf("open supergroup SessionPayload: CanPinMessages=%v CanDeleteMessages=%v, want (true, false)", openEnv.Telegram.CanPinMessages, openEnv.Telegram.CanDeleteMessages)
	}

	// 2. Supergroup admin with AdminRights.DeleteMessages=true (even without PinMessages) -> CanDeleteMessages=true!
	delAdminPeer, _ := tgid.FromChannel(1234567891)
	delAdmin := &tg.Channel{
		ID:                  1234567891,
		Megagroup:           true,
		Title:               "Moderated Group",
		DefaultBannedRights: tg.ChatBannedRights{PinMessages: true},
		AdminRights:         tg.ChatAdminRights{DeleteMessages: true},
	}
	delAdminConv := buildConversationFromDialog(
		&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 1234567891}},
		delAdminPeer,
		tg.Entities{Channels: map[int64]*tg.Channel{1234567891: delAdmin}},
		&pinnedOrder,
	)
	if delAdminConv.CanPinMessages || !delAdminConv.CanDeleteMessages {
		t.Fatalf("delete-only admin: CanPinMessages=%v CanDeleteMessages=%v, want (false, true)", delAdminConv.CanPinMessages, delAdminConv.CanDeleteMessages)
	}

	// 3. Broadcast channel: post-only admin can pin but NOT delete; creator can delete.
	postOnlyChan := &tg.Channel{ID: 1234567892, Broadcast: true, AdminRights: tg.ChatAdminRights{PostMessages: true}}
	if !channelCanPinMessages(postOnlyChan) || channelCanDeleteMessages(postOnlyChan) {
		t.Fatalf("post-only channel admin: pin=%v delete=%v, want (true, false)", channelCanPinMessages(postOnlyChan), channelCanDeleteMessages(postOnlyChan))
	}
	creatorChan := &tg.Channel{ID: 1234567893, Broadcast: true, Creator: true}
	if !channelCanDeleteMessages(creatorChan) {
		t.Fatal("channel creator should have CanDeleteMessages=true")
	}

	// 4. Basic group (tg.Chat): ordinary member can pin if not banned, but CanDeleteMessages=false; creator=true.
	basicMemberPeer, _ := tgid.FromChat(801)
	basicMemberChat := &tg.Chat{ID: 801, Title: "Small Group", Creator: false}
	basicMemberConv := buildConversationFromDialog(
		&tg.Dialog{Peer: &tg.PeerChat{ChatID: 801}},
		basicMemberPeer,
		tg.Entities{Chats: map[int64]*tg.Chat{801: basicMemberChat}},
		&pinnedOrder,
	)
	if !basicMemberConv.CanPinMessages || basicMemberConv.CanDeleteMessages {
		t.Fatalf("basic group ordinary member: CanPinMessages=%v CanDeleteMessages=%v, want (true, false)", basicMemberConv.CanPinMessages, basicMemberConv.CanDeleteMessages)
	}
	if !chatCanDeleteMessages(&tg.Chat{ID: 802, Creator: true}) {
		t.Fatal("basic group creator should have CanDeleteMessages=true")
	}

	// 4b. Basic group non-creator admin with explicit DeleteMessages right -> CanDeleteMessages=true;
	// revoking DeleteMessages while keeping PinMessages -> CanDeleteMessages=false, CanPinMessages=true.
	basicAdminPeer, _ := tgid.FromChat(803)
	basicAdminChat := &tg.Chat{ID: 803, Title: "Admin Basic Group", Creator: false}
	basicAdminChat.SetAdminRights(tg.ChatAdminRights{DeleteMessages: true, PinMessages: true})
	basicAdminConv := buildConversationFromDialog(
		&tg.Dialog{Peer: &tg.PeerChat{ChatID: 803}},
		basicAdminPeer,
		tg.Entities{Chats: map[int64]*tg.Chat{803: basicAdminChat}},
		&pinnedOrder,
	)
	if !basicAdminConv.CanPinMessages || !basicAdminConv.CanDeleteMessages {
		t.Fatalf("basic group admin with delete+pin: CanPinMessages=%v CanDeleteMessages=%v, want (true, true)", basicAdminConv.CanPinMessages, basicAdminConv.CanDeleteMessages)
	}
	basicAdminSess := mapper.ConversationToModelSession(basicAdminConv)
	var basicAdminEnv contract.SessionPayloadEnvelope
	if err := json.Unmarshal(basicAdminSess.Payload, &basicAdminEnv); err != nil || basicAdminEnv.Telegram == nil {
		t.Fatalf("unmarshal basic admin session payload: %v", err)
	}
	if !basicAdminEnv.Telegram.CanPinMessages || !basicAdminEnv.Telegram.CanDeleteMessages {
		t.Fatalf("basic group admin SessionPayload: CanPinMessages=%v CanDeleteMessages=%v, want (true, true)", basicAdminEnv.Telegram.CanPinMessages, basicAdminEnv.Telegram.CanDeleteMessages)
	}

	basicPinOnlyPeer, _ := tgid.FromChat(804)
	basicPinOnlyChat := &tg.Chat{ID: 804, Title: "Pin-Only Admin Group", Creator: false}
	basicPinOnlyChat.SetAdminRights(tg.ChatAdminRights{DeleteMessages: false, PinMessages: true})
	basicPinOnlyConv := buildConversationFromDialog(
		&tg.Dialog{Peer: &tg.PeerChat{ChatID: 804}},
		basicPinOnlyPeer,
		tg.Entities{Chats: map[int64]*tg.Chat{804: basicPinOnlyChat}},
		&pinnedOrder,
	)
	if !basicPinOnlyConv.CanPinMessages || basicPinOnlyConv.CanDeleteMessages {
		t.Fatalf("basic group pin-only admin: CanPinMessages=%v CanDeleteMessages=%v, want (true, false)", basicPinOnlyConv.CanPinMessages, basicPinOnlyConv.CanDeleteMessages)
	}

	// 5. buildConversationFromTGChannel / buildConversationFromTGChat carry CanDeleteMessages.
	eng := &Engine{}
	if got := eng.buildConversationFromTGChannel(context.Background(), openSupergroup); got == nil || !got.CanPinMessages || got.CanDeleteMessages {
		t.Fatalf("buildConversationFromTGChannel(open) = %+v", got)
	}
	if got := eng.buildConversationFromTGChannel(context.Background(), delAdmin); got == nil || !got.CanDeleteMessages {
		t.Fatalf("buildConversationFromTGChannel(delAdmin) = %+v", got)
	}
	if got := eng.buildConversationFromTGChat(context.Background(), basicMemberChat); got == nil || !got.CanPinMessages || got.CanDeleteMessages {
		t.Fatalf("buildConversationFromTGChat(member) = %+v", got)
	}
	if got := eng.buildConversationFromTGChat(context.Background(), basicAdminChat); got == nil || !got.CanPinMessages || !got.CanDeleteMessages {
		t.Fatalf("buildConversationFromTGChat(admin) = %+v", got)
	}
	if got := eng.buildConversationFromTGChat(context.Background(), basicPinOnlyChat); got == nil || !got.CanPinMessages || got.CanDeleteMessages {
		t.Fatalf("buildConversationFromTGChat(pinOnlyAdmin) = %+v", got)
	}

	// --- M3: ReadOutboxMaxID from tg.Dialog -> SessionPayload + OnReadHistoryOutbox / OnReadChannelOutbox ---
	dmPeer, _ := tgid.FromUser(10001)
	dmEnts := tg.Entities{Users: map[int64]*tg.User{10001: {ID: 10001, FirstName: "Bob", Username: "bob_lin"}}}

	dmUnreadConv := buildConversationFromDialog(
		&tg.Dialog{Peer: &tg.PeerUser{UserID: 10001}, ReadOutboxMaxID: 0},
		dmPeer,
		dmEnts,
		&pinnedOrder,
	)
	dmUnreadSess := mapper.ConversationToModelSession(dmUnreadConv)
	var unreadEnv contract.SessionPayloadEnvelope
	if err := json.Unmarshal(dmUnreadSess.Payload, &unreadEnv); err != nil || unreadEnv.Telegram == nil {
		t.Fatalf("unmarshal dm unread session: %v", err)
	}
	if unreadEnv.Telegram.ReadOutboxMaxID != 0 {
		t.Fatalf("dm ReadOutboxMaxID = %d, want 0", unreadEnv.Telegram.ReadOutboxMaxID)
	}

	dmReadConv := buildConversationFromDialog(
		&tg.Dialog{Peer: &tg.PeerUser{UserID: 10001}, ReadOutboxMaxID: 301},
		dmPeer,
		dmEnts,
		&pinnedOrder,
	)
	dmReadSess := mapper.ConversationToModelSession(dmReadConv)
	var readEnv contract.SessionPayloadEnvelope
	if err := json.Unmarshal(dmReadSess.Payload, &readEnv); err != nil || readEnv.Telegram == nil {
		t.Fatalf("unmarshal dm read session: %v", err)
	}
	if readEnv.Telegram.ReadOutboxMaxID != 301 {
		t.Fatalf("dm ReadOutboxMaxID = %d, want 301", readEnv.Telegram.ReadOutboxMaxID)
	}

	// Dispatcher invokes OnReadOutbox for both UpdateReadHistoryOutbox and UpdateReadChannelOutbox.
	type readEvent struct {
		sessionID string
		maxID     int64
	}
	var gotEvents []readEvent
	eng.SetCallbacks(UpdateCallbacks{
		OnReadOutbox: func(_ context.Context, sessionID string, maxID int64) error {
			gotEvents = append(gotEvents, readEvent{sessionID: sessionID, maxID: maxID})
			return nil
		},
	})
	disp := tg.NewUpdateDispatcher()
	eng.RegisterDispatcher(disp)

	if err := disp.Handle(context.Background(), &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateReadHistoryOutbox{
				Peer:  &tg.PeerUser{UserID: 10001},
				MaxID: 301,
			},
			&tg.UpdateReadChannelOutbox{
				ChannelID: 1234567890,
				MaxID:     777,
			},
		},
	}); err != nil {
		t.Fatalf("dispatcher.Handle read outbox updates: %v", err)
	}
	if len(gotEvents) != 2 ||
		gotEvents[0] != (readEvent{sessionID: "10001", maxID: 301}) ||
		gotEvents[1] != (readEvent{sessionID: "-1001234567890", maxID: 777}) {
		t.Fatalf("OnReadOutbox events = %+v, want [(10001,301) (-1001234567890,777)]", gotEvents)
	}
}
