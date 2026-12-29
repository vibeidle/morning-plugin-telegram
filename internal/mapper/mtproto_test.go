package mapper_test

import (
	"context"
	json "encoding/json/v2"
	"strings"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestMaskPhone(t *testing.T) {
	if got := mapper.MaskPhone("+8613800131234"); got != "+86***1234" {
		t.Fatalf("MaskPhone = %q, want +86***1234", got)
	}
	if got := mapper.MaskPhone(""); got != "" {
		t.Fatalf("MaskPhone empty = %q", got)
	}
}

func TestGroupToModelGroupCompletenessGateM7(t *testing.T) {
	users := map[string]store.UserRecord{
		"10001": {UserID: "10001", FirstName: "Bob"},
		"10002": {UserID: "10002", FirstName: "Carol"},
	}

	// Complete group: memberCount == len(members) && !membersPartial -> Members exported.
	completeConv := store.ConversationRecord{
		SessionID:      "-1001234567890",
		ChatType:       contract.ChatTypeSupergroup,
		Title:          "Eng",
		MemberCount:    2,
		MembersPartial: false,
	}
	gComplete := mapper.GroupToModelGroup(completeConv, []store.GroupMemberRecord{
		{SessionID: completeConv.SessionID, UserID: "10001", Role: "admin"},
		{SessionID: completeConv.SessionID, UserID: "10002", Role: "member"},
	}, users)
	if len(gComplete.Members) != 2 {
		t.Fatalf("complete group members = %d, want 2", len(gComplete.Members))
	}

	// Partial group: returned < memberCount -> Members MUST be empty and payload.telegram.membersPartial = true (M7).
	partialConv := store.ConversationRecord{
		SessionID:      "-1009999999999",
		ChatType:       contract.ChatTypeSupergroup,
		Title:          "Large Group",
		MemberCount:    500,
		MembersPartial: false,
	}
	gPartial := mapper.GroupToModelGroup(partialConv, []store.GroupMemberRecord{
		{SessionID: partialConv.SessionID, UserID: "10001", Role: "admin"},
	}, users)
	if len(gPartial.Members) != 0 {
		t.Fatalf("partial group MUST omit Members, got %d", len(gPartial.Members))
	}
	var payload struct {
		Telegram struct {
			MemberCount    int  `json:"memberCount"`
			MembersPartial bool `json:"membersPartial"`
		} `json:"telegram"`
	}
	if err := json.Unmarshal(gPartial.Payload, &payload); err != nil {
		t.Fatalf("decode group payload: %v", err)
	}
	if !payload.Telegram.MembersPartial || payload.Telegram.MemberCount != 500 {
		t.Fatalf("expected membersPartial=true, memberCount=500, got %+v", payload.Telegram)
	}

	// M12: Unknown member count (MemberCount == 0) with MembersPartial == true MUST keep Members empty and membersPartial == true!
	unknownCountConv := store.ConversationRecord{
		SessionID:      "-1008888888888",
		ChatType:       contract.ChatTypeChannel,
		Title:          "Unknown Count Channel",
		MemberCount:    0,
		MembersPartial: true,
	}
	gUnknown := mapper.GroupToModelGroup(unknownCountConv, nil, users)
	if len(gUnknown.Members) != 0 {
		t.Fatalf("M12: unknown-count partial group MUST omit Members, got %d", len(gUnknown.Members))
	}
	var unknownPayload struct {
		Telegram struct {
			MemberCount    int  `json:"memberCount"`
			MembersPartial bool `json:"membersPartial"`
		} `json:"telegram"`
	}
	if err := json.Unmarshal(gUnknown.Payload, &unknownPayload); err != nil {
		t.Fatalf("decode unknown-count group payload: %v", err)
	}
	if !unknownPayload.Telegram.MembersPartial {
		t.Fatalf("M12: expected membersPartial=true when MemberCount=0 & MembersPartial=true, got %+v", unknownPayload.Telegram)
	}
}

func TestMapTGMessageForumReplyCrossSessionAndPoll(t *testing.T) {
	ctx := context.Background()
	ents := tg.Entities{
		Users: map[int64]*tg.User{
			10001: {ID: 10001, FirstName: "Bob", Username: "bob"},
		},
		Channels: map[int64]*tg.Channel{
			1234567890: {ID: 1234567890, Title: "Forum Group", Forum: true},
		},
	}

	// 1. ForumTopic=true && ReplyToTopID==0 -> subsessionID="topic:50", ReplyTo MUST be empty (N1).
	msgTopicRoot := &tg.Message{
		ID:      55,
		PeerID:  &tg.PeerChannel{ChannelID: 1234567890},
		FromID:  &tg.PeerUser{UserID: 10001},
		Date:    1700000000,
		Message: "Topic body",
	}
	msgTopicRoot.SetReplyTo(&tg.MessageReplyHeader{
		ForumTopic:   true,
		ReplyToMsgID: 50,
		ReplyToTopID: 0,
	})
	mapped, err := mapper.MapTGMessage(ctx, msgTopicRoot, ents, 987654321, "alice", nil)
	if err != nil {
		t.Fatalf("MapTGMessage forum root: %v", err)
	}
	if mapped.Message.SubsessionID != "topic:50" || mapped.Message.ReplyToMsgID != 0 {
		t.Fatalf("forum root mapping = (sub=%q, replyTo=%d), want (topic:50, 0)", mapped.Message.SubsessionID, mapped.Message.ReplyToMsgID)
	}

	// 2. Cross-session reply -> ReplyTo MUST be empty, Quote preserved (N1).
	msgCross := &tg.Message{
		ID:      56,
		PeerID:  &tg.PeerChannel{ChannelID: 1234567890},
		FromID:  &tg.PeerUser{UserID: 10001},
		Date:    1700000001,
		Message: "Replying across chats",
	}
	rhCross := &tg.MessageReplyHeader{
		ReplyToMsgID: 10,
		QuoteText:    "quoted snippet",
	}
	rhCross.SetReplyToPeerID(&tg.PeerUser{UserID: 10001})
	msgCross.SetReplyTo(rhCross)
	mappedCross, err := mapper.MapTGMessage(ctx, msgCross, ents, 987654321, "alice", nil)
	if err != nil {
		t.Fatalf("MapTGMessage cross-session: %v", err)
	}
	if mappedCross.Message.ReplyToMsgID != 10 || mappedCross.Message.ReplyToPeerID != "10001" || mappedCross.Message.QuoteText != "quoted snippet" {
		t.Fatalf("cross-session reply record = (replyTo=%d, peer=%q, quote=%q), want (10, 10001, quoted snippet)",
			mappedCross.Message.ReplyToMsgID, mappedCross.Message.ReplyToPeerID, mappedCross.Message.QuoteText)
	}
	crossModel := mapper.RecordToModelMessage(mappedCross.Message, "Eng")
	if crossModel.ReplyTo != "" {
		t.Fatalf("M6 violation: cross-session model.Message.ReplyTo = %q, want empty", crossModel.ReplyTo)
	}
	var crossEnv contract.MessagePayloadEnvelope
	if err := json.Unmarshal(crossModel.Payload, &crossEnv); err != nil {
		t.Fatalf("unmarshal cross-session payload: %v", err)
	}
	if crossEnv.Telegram == nil || crossEnv.Telegram.Reply == nil || crossEnv.Telegram.Reply.SessionID != "10001" || crossEnv.Telegram.Reply.MessageID != "10" {
		t.Fatalf("M6 cross-session payload.telegram.reply = %+v", crossEnv.Telegram)
	}

	// 3. Poll -> model.MessageTypeOther + payload.telegram.poll (N1).
	msgPoll := &tg.Message{
		ID:     57,
		PeerID: &tg.PeerChannel{ChannelID: 1234567890},
		FromID: &tg.PeerUser{UserID: 10001},
		Date:   1700000002,
	}
	msgPoll.SetMedia(&tg.MessageMediaPoll{
		Poll: tg.Poll{
			ID:       9001,
			Question: tg.TextWithEntities{Text: "Lunch?"},
			Answers: []tg.PollAnswerClass{
				&tg.PollAnswer{Option: []byte("0"), Text: tg.TextWithEntities{Text: "Ramen"}},
			},
		},
		Results: tg.PollResults{
			TotalVoters: 3,
			Results:     []tg.PollAnswerVoters{{Option: []byte("0"), Voters: 3, Chosen: true}},
		},
	})
	mappedPoll, err := mapper.MapTGMessage(ctx, msgPoll, ents, 987654321, "alice", nil)
	if err != nil {
		t.Fatalf("MapTGMessage poll: %v", err)
	}
	if mappedPoll.Message.MsgType != model.MessageTypeOther {
		t.Fatalf("poll msg_type = %q, want %q", mappedPoll.Message.MsgType, model.MessageTypeOther)
	}
	var env contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(mappedPoll.Message.PayloadJSON), &env); err != nil {
		t.Fatalf("decode poll payload: %v", err)
	}
	if env.Telegram == nil || env.Telegram.Poll == nil || env.Telegram.Poll.Question != "Lunch?" {
		t.Fatalf("poll payload missing: %+v", env.Telegram)
	}

	// 4. Forum topic General (id=1) mapped to internal "topic:1" (SPEC v2.1 §2.3); non-General mapped.
	if tr, ok := mapper.MapTGForumTopic("-1001234567890", &tg.ForumTopic{ID: 1, Title: "General", UnreadCount: 2, ReadInboxMaxID: 99, TopMessage: 101}); !ok || tr.SubsessionID != "topic:1" || tr.AnchorMsgID != 1 || tr.UnreadCount != 2 || tr.ReadInboxMaxID != 99 {
		t.Fatalf("MapTGForumTopic(1) = (%+v, %v), want internal topic:1", tr, ok)
	}
	if tr, ok := mapper.MapTGForumTopic("-1001234567890", &tg.ForumTopic{ID: 50, Title: "Bugs", UnreadCount: 4}); !ok || tr.SubsessionID != "topic:50" || tr.UnreadCount != 4 {
		t.Fatalf("MapTGForumTopic(50) = (%+v, %v)", tr, ok)
	}
}

func TestMapTGForumTopicWithTopMessage(t *testing.T) {
	ctx := context.Background()
	ents := tg.Entities{
		Users: map[int64]*tg.User{
			10001: {ID: 10001, FirstName: "Alice", Username: "alice"},
			10002: {ID: 10002, FirstName: "Bob"},
		},
		Channels: map[int64]*tg.Channel{
			1234567890: {ID: 1234567890, Title: "Forum", Forum: true},
		},
	}

	// 1. Topic with unread messages & top text message.
	ftUnread := &tg.ForumTopic{ID: 50, Title: "API", TopMessage: 120, UnreadCount: 5, Date: 1700000000}
	topMsg1 := &tg.Message{
		ID:      120,
		PeerID:  &tg.PeerChannel{ChannelID: 1234567890},
		FromID:  &tg.PeerUser{UserID: 10001},
		Date:    1700001200,
		Message: "接口已上线",
	}
	rec1, ok := mapper.MapTGForumTopicWithTopMessage(ctx, "-1001234567890", ftUnread, topMsg1, ents, 99, "me")
	if !ok {
		t.Fatal("expected ok=true for topic 50")
	}
	if rec1.ReplyCount != 5 || rec1.LastReplyMsgID != 120 || rec1.LastReplyTimeMS != 1700001200*1000 ||
		rec1.LastReplyPreview != "Alice: 接口已上线" {
		t.Fatalf("topic 50 = %+v", rec1)
	}

	// 2. Topic with UnreadCount == 0 but TopMessage > ID -> ReplyCount >= 1 and preview populated.
	ftRead := &tg.ForumTopic{ID: 60, Title: "Done", TopMessage: 200, UnreadCount: 0, Date: 1700000100}
	topMsg2 := &tg.Message{
		ID:      200,
		FromID:  &tg.PeerUser{UserID: 10002}, // nil PeerID tests defensive fallback
		Date:    1700002000,
		Message: "已解决",
	}
	rec2, ok := mapper.MapTGForumTopicWithTopMessage(ctx, "-1001234567890", ftRead, topMsg2, ents, 99, "me")
	if !ok {
		t.Fatal("expected ok=true for topic 60")
	}
	if rec2.ReplyCount != 1 || rec2.LastReplyTimeMS != 1700002000*1000 || rec2.LastReplyPreview != "Bob: 已解决" {
		t.Fatalf("topic 60 = %+v", rec2)
	}

	// 3. Brand-new topic with TopMessage == ID and UnreadCount == 0 -> ReplyCount == 0, empty preview.
	ftEmpty := &tg.ForumTopic{ID: 70, Title: "New", TopMessage: 70, UnreadCount: 0, Date: 1700003000}
	topMsg3 := &tg.MessageService{
		ID:     70,
		PeerID: &tg.PeerChannel{ChannelID: 1234567890},
		FromID: &tg.PeerUser{UserID: 10001},
		Date:   1700003000,
		Action: &tg.MessageActionTopicCreate{Title: "New"},
	}
	rec3, ok := mapper.MapTGForumTopicWithTopMessage(ctx, "-1001234567890", ftEmpty, topMsg3, ents, 99, "me")
	if !ok {
		t.Fatal("expected ok=true for topic 70")
	}
	if rec3.ReplyCount != 0 || rec3.LastReplyPreview != "" || rec3.LastReplyTimeMS != 1700003000*1000 {
		t.Fatalf("topic 70 = %+v", rec3)
	}
}

func TestMapTGServiceMessageEnglishAndStructuredAction(t *testing.T) {
	ctx := context.Background()
	ents := tg.Entities{
		Users: map[int64]*tg.User{
			10001: {ID: 10001, FirstName: "Alice"},
			10002: {ID: 10002, FirstName: "Bob"},
		},
		Channels: map[int64]*tg.Channel{
			1234567890: {ID: 1234567890, Title: "Core Team", Forum: true},
		},
	}

	endedCall := &tg.MessageActionGroupCall{}
	endedCall.SetDuration(125)

	topicRename := &tg.MessageActionTopicEdit{}
	topicRename.SetTitle("New Topic")
	topicClose := &tg.MessageActionTopicEdit{}
	topicClose.SetClosed(true)
	topicReopen := &tg.MessageActionTopicEdit{}
	topicReopen.SetClosed(false)
	topicHide := &tg.MessageActionTopicEdit{}
	topicHide.SetHidden(true)
	topicUnhide := &tg.MessageActionTopicEdit{}
	topicUnhide.SetHidden(false)
	topicPlainEdit := &tg.MessageActionTopicEdit{}

	cases := []struct {
		name         string
		action       tg.MessageActionClass
		wantExact    string
		wantContains string
		wantKind     string
		wantAction   *contract.TGServiceAction
	}{
		{name: "JoinedByRequest", action: &tg.MessageActionChatJoinedByRequest{}, wantExact: "joined the group by request", wantKind: "joined_by_request"},
		{name: "JoinedByLink", action: &tg.MessageActionChatJoinedByLink{InviterID: 10002}, wantExact: "joined the group via invite link", wantKind: "joined_by_link"},
		{name: "AddUserSelf", action: &tg.MessageActionChatAddUser{Users: []int64{10001}}, wantExact: "joined the group", wantKind: "add_user_self"},
		{name: "AddUserInvite", action: &tg.MessageActionChatAddUser{Users: []int64{10002}}, wantExact: "invited Bob to the group", wantKind: "add_users", wantAction: &contract.TGServiceAction{Kind: "add_users", Targets: []string{"Bob"}}},
		{name: "AddUserUnknown", action: &tg.MessageActionChatAddUser{Users: []int64{99999}}, wantExact: "A new member joined the group", wantKind: "add_users_unknown"},
		{name: "DeleteUserSelf", action: &tg.MessageActionChatDeleteUser{UserID: 10001}, wantExact: "left the group", wantKind: "remove_user_self"},
		{name: "DeleteUserKick", action: &tg.MessageActionChatDeleteUser{UserID: 10002}, wantExact: "removed Bob from the group", wantKind: "remove_user", wantAction: &contract.TGServiceAction{Kind: "remove_user", Targets: []string{"Bob"}}},
		{name: "DeleteUserUnknown", action: &tg.MessageActionChatDeleteUser{UserID: 99999}, wantExact: "A member left the group", wantKind: "remove_user_unknown"},
		{name: "EditTitle", action: &tg.MessageActionChatEditTitle{Title: "Architecture"}, wantExact: `changed group name to "Architecture"`, wantKind: "edit_title", wantAction: &contract.TGServiceAction{Kind: "edit_title", Title: "Architecture"}},
		{name: "EditPhoto", action: &tg.MessageActionChatEditPhoto{}, wantExact: "updated the group photo", wantKind: "edit_photo"},
		{name: "DeletePhoto", action: &tg.MessageActionChatDeletePhoto{}, wantExact: "removed the group photo", wantKind: "delete_photo"},
		{name: "PinMessage", action: &tg.MessageActionPinMessage{}, wantExact: "pinned a message", wantKind: "pin_message"},
		{name: "TopicCreate", action: &tg.MessageActionTopicCreate{Title: "Release Tracking"}, wantExact: `created topic "Release Tracking"`, wantKind: "topic_create", wantAction: &contract.TGServiceAction{Kind: "topic_create", Title: "Release Tracking"}},
		{name: "TopicRename", action: topicRename, wantExact: `changed topic name to "New Topic"`, wantKind: "topic_edit_title", wantAction: &contract.TGServiceAction{Kind: "topic_edit_title", Title: "New Topic"}},
		{name: "TopicClose", action: topicClose, wantExact: "closed the topic", wantKind: "topic_closed"},
		{name: "TopicReopen", action: topicReopen, wantExact: "reopened the topic", wantKind: "topic_reopened"},
		{name: "TopicHidden", action: topicHide, wantExact: "hid the General topic", wantKind: "topic_hidden"},
		{name: "TopicUnhidden", action: topicUnhide, wantExact: "unhid the General topic", wantKind: "topic_unhidden"},
		{name: "TopicEdit", action: topicPlainEdit, wantExact: "updated topic info", wantKind: "topic_edit"},
		{name: "BoostApply", action: &tg.MessageActionBoostApply{Boosts: 3}, wantExact: "boosted the group 3 times", wantKind: "boost_apply", wantAction: &contract.TGServiceAction{Kind: "boost_apply", Count: 3}},
		{name: "TTLDisable", action: &tg.MessageActionSetMessagesTTL{Period: 0}, wantExact: "disabled auto-delete messages", wantKind: "set_messages_ttl", wantAction: &contract.TGServiceAction{Kind: "set_messages_ttl", DurationSec: 0}},
		{name: "TTLEnable", action: &tg.MessageActionSetMessagesTTL{Period: 86400}, wantExact: "set messages to auto-delete after 1 day", wantKind: "set_messages_ttl", wantAction: &contract.TGServiceAction{Kind: "set_messages_ttl", DurationSec: 86400}},
		{name: "GroupCallStart", action: &tg.MessageActionGroupCall{}, wantExact: "started a voice/video chat", wantKind: "group_call_start"},
		{name: "GroupCallEnd", action: endedCall, wantContains: "ended a voice/video chat (2m 5s)", wantKind: "group_call_end", wantAction: &contract.TGServiceAction{Kind: "group_call_end", DurationSec: 125}},
		{name: "GroupCallScheduled", action: &tg.MessageActionGroupCallScheduled{}, wantExact: "scheduled a voice/video chat", wantKind: "group_call_scheduled"},
		{name: "ChannelCreate", action: &tg.MessageActionChannelCreate{Title: "Announcements"}, wantExact: `created channel "Announcements"`, wantKind: "channel_create", wantAction: &contract.TGServiceAction{Kind: "channel_create", Title: "Announcements"}},
		{name: "ChatCreate", action: &tg.MessageActionChatCreate{Title: "Temp Group"}, wantExact: `created group "Temp Group"`, wantKind: "chat_create", wantAction: &contract.TGServiceAction{Kind: "chat_create", Title: "Temp Group"}},
		{name: "ChatMigrateTo", action: &tg.MessageActionChatMigrateTo{ChannelID: 999}, wantExact: "Group upgraded to supergroup", wantKind: "chat_migrate_to"},
		{name: "ChannelMigrateFrom", action: &tg.MessageActionChannelMigrateFrom{Title: "Old Group"}, wantExact: `Upgraded from group "Old Group"`, wantKind: "channel_migrate_from", wantAction: &contract.TGServiceAction{Kind: "channel_migrate_from", Title: "Old Group"}},
		{name: "CustomAction", action: &tg.MessageActionCustomAction{Message: "Custom notice"}, wantExact: "Custom notice", wantKind: "custom", wantAction: &contract.TGServiceAction{Kind: "custom", CustomText: "Custom notice"}},
		{name: "PhoneCallVideo", action: &tg.MessageActionPhoneCall{Video: true}, wantExact: "Video call", wantKind: "phone_call", wantAction: &contract.TGServiceAction{Kind: "phone_call", Video: true}},
		{name: "PhoneCallVoice", action: &tg.MessageActionPhoneCall{Video: false}, wantExact: "Voice call", wantKind: "phone_call", wantAction: &contract.TGServiceAction{Kind: "phone_call", Video: false}},
		{name: "UnknownFallback", action: &tg.MessageActionBotAllowed{}, wantExact: "System message", wantKind: "unknown"},
		{name: "NilFallback", action: nil, wantExact: "System message", wantKind: "unknown"},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := &tg.MessageService{
				ID:     1000 + i,
				PeerID: &tg.PeerChannel{ChannelID: 1234567890},
				FromID: &tg.PeerUser{UserID: 10001},
				Date:   1700000000 + i,
				Action: tc.action,
			}
			mapped, err := mapper.MapTGMessage(ctx, msg, ents, 99, "me", nil)
			if err != nil {
				t.Fatalf("MapTGMessage(%s): %v", tc.name, err)
			}
			got := mapped.Message.Content
			if strings.Contains(got, "*tg.") || strings.Contains(got, "Service event") {
				t.Fatalf("%s leaked Go type name: %q", tc.name, got)
			}
			if tc.wantExact != "" && got != tc.wantExact {
				t.Fatalf("%s content = %q, want %q", tc.name, got, tc.wantExact)
			}
			if tc.wantContains != "" && !strings.Contains(got, tc.wantContains) {
				t.Fatalf("%s content = %q, want substring %q", tc.name, got, tc.wantContains)
			}

			// Verify RecordToModelMessageWithAvatar round-trip preserves payload.telegram.serviceAction.
			modelMsg := mapper.RecordToModelMessageWithAvatar(mapped.Message, "Core Team", "media://file_avatar_1")
			var env contract.MessagePayloadEnvelope
			if err := json.Unmarshal(modelMsg.Payload, &env); err != nil {
				t.Fatalf("%s unmarshal round-trip payload: %v", tc.name, err)
			}
			if env.Telegram == nil || env.Telegram.ServiceAction == nil {
				t.Fatalf("%s missing serviceAction after round-trip: %+v", tc.name, env.Telegram)
			}
			gotAct := env.Telegram.ServiceAction
			if gotAct.Kind != tc.wantKind {
				t.Fatalf("%s serviceAction.kind = %q, want %q", tc.name, gotAct.Kind, tc.wantKind)
			}
			if tc.wantAction != nil {
				if gotAct.Title != tc.wantAction.Title ||
					gotAct.Count != tc.wantAction.Count ||
					gotAct.DurationSec != tc.wantAction.DurationSec ||
					gotAct.Video != tc.wantAction.Video ||
					gotAct.CustomText != tc.wantAction.CustomText ||
					strings.Join(gotAct.Targets, ",") != strings.Join(tc.wantAction.Targets, ",") {
					t.Fatalf("%s serviceAction = %+v, want %+v", tc.name, gotAct, tc.wantAction)
				}
			}
			if env.Telegram.SenderAvatarURL != "media://file_avatar_1" {
				t.Fatalf("%s senderAvatarURL = %q, want media://file_avatar_1", tc.name, env.Telegram.SenderAvatarURL)
			}
		})
	}
}

func TestMapTGMessageEntityMentionNamePreservesUserID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ents := tg.Entities{
		Users: map[int64]*tg.User{
			10001: {ID: 10001, FirstName: "Alice"},
			20002: {ID: 20002, FirstName: "Bob"},
		},
		Channels: map[int64]*tg.Channel{
			1234567890: {ID: 1234567890, Title: "Core Team"},
		},
	}
	msg := &tg.Message{
		ID:      501,
		PeerID:  &tg.PeerChannel{ChannelID: 1234567890},
		FromID:  &tg.PeerUser{UserID: 10001},
		Date:    1700000501,
		Message: "Hi Bob!",
		Entities: []tg.MessageEntityClass{
			&tg.MessageEntityMentionName{Offset: 3, Length: 3, UserID: 20002},
		},
	}
	mapped, err := mapper.MapTGMessage(ctx, msg, ents, 99, "me", nil)
	if err != nil {
		t.Fatalf("MapTGMessage: %v", err)
	}
	var env contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(mapped.Message.PayloadJSON), &env); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if env.Telegram == nil || len(env.Telegram.Entities) != 1 {
		t.Fatalf("expected 1 entity, got %+v", env.Telegram)
	}
	got := env.Telegram.Entities[0]
	if got.Type != "mention" || got.Offset != 3 || got.Length != 3 || got.UserID != "20002" {
		t.Fatalf("entity = %+v, want Type=mention Offset=3 Length=3 UserID=20002", got)
	}
	var mentions []model.Mention
	if err := json.Unmarshal([]byte(mapped.Message.MentionsJSON), &mentions); err != nil {
		t.Fatalf("unmarshal mentions: %v", err)
	}
	if len(mentions) != 1 || mentions[0].ContactID != "20002" || mentions[0].Name != "Bob" {
		t.Fatalf("mentions = %+v", mentions)
	}
}

func TestMapTGServiceActionActorFallbackWhenFromIDNil(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ents := tg.Entities{
		Users: map[int64]*tg.User{
			10001: {ID: 10001, FirstName: "Alice", Username: "alice"},
			10002: {ID: 10002, FirstName: "Bob", Username: "bob_u"},
		},
		Channels: map[int64]*tg.Channel{
			1234567890: {ID: 1234567890, Title: "Core Team"},
		},
	}

	t.Run("AddSingleUserNilFromID", func(t *testing.T) {
		msg := &tg.MessageService{
			ID:     2001,
			PeerID: &tg.PeerChannel{ChannelID: 1234567890},
			Date:   1700001001,
			Action: &tg.MessageActionChatAddUser{Users: []int64{10002}},
		}
		mapped, err := mapper.MapTGMessage(ctx, msg, ents, 99, "me", nil)
		if err != nil {
			t.Fatalf("MapTGMessage: %v", err)
		}
		if mapped.Message.SenderID != "10002" || mapped.Message.SenderName != "Bob" {
			t.Fatalf("sender = (%q, %q), want (10002, Bob)", mapped.Message.SenderID, mapped.Message.SenderName)
		}
		if mapped.Message.Content != "joined the group" {
			t.Fatalf("content = %q, want %q", mapped.Message.Content, "joined the group")
		}
	})

	t.Run("DeleteUserNilFromID", func(t *testing.T) {
		msg := &tg.MessageService{
			ID:     2002,
			PeerID: &tg.PeerChannel{ChannelID: 1234567890},
			Date:   1700001002,
			Action: &tg.MessageActionChatDeleteUser{UserID: 10002},
		}
		mapped, err := mapper.MapTGMessage(ctx, msg, ents, 99, "me", nil)
		if err != nil {
			t.Fatalf("MapTGMessage: %v", err)
		}
		if mapped.Message.SenderID != "10002" || mapped.Message.SenderName != "Bob" {
			t.Fatalf("sender = (%q, %q), want (10002, Bob)", mapped.Message.SenderID, mapped.Message.SenderName)
		}
		if mapped.Message.Content != "left the group" {
			t.Fatalf("content = %q, want %q", mapped.Message.Content, "left the group")
		}
	})

	t.Run("AddMultiUsersNilFromIDKeepsGroupFallback", func(t *testing.T) {
		msg := &tg.MessageService{
			ID:     2003,
			PeerID: &tg.PeerChannel{ChannelID: 1234567890},
			Date:   1700001003,
			Action: &tg.MessageActionChatAddUser{Users: []int64{10001, 10002}},
		}
		mapped, err := mapper.MapTGMessage(ctx, msg, ents, 99, "me", nil)
		if err != nil {
			t.Fatalf("MapTGMessage: %v", err)
		}
		if mapped.Message.SenderID != "-1001234567890" || mapped.Message.SenderName != "Core Team" {
			t.Fatalf("sender = (%q, %q), want (-1001234567890, Core Team)", mapped.Message.SenderID, mapped.Message.SenderName)
		}
		if mapped.Message.Content != "invited Alice, Bob to the group" {
			t.Fatalf("content = %q, want %q", mapped.Message.Content, "invited Alice, Bob to the group")
		}
	})
}
