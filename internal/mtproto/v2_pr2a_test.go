package mtproto

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/rs/zerolog"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func TestMapTGUserStatusAllVariants(t *testing.T) {
	exp := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	was := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)

	if p := MapTGUserStatus(&tg.UserStatusOnline{Expires: int(exp.Unix())}, false); p.Kind != "online" || p.ExpiresAt != exp.Format(time.RFC3339) {
		t.Fatalf("online = %+v", p)
	}
	if p := MapTGUserStatus(&tg.UserStatusOffline{WasOnline: int(was.Unix())}, false); p.Kind != "offline" || p.LastSeenAt != was.Format(time.RFC3339) {
		t.Fatalf("offline = %+v", p)
	}
	if p := MapTGUserStatus(&tg.UserStatusRecently{}, false); p.Kind != "recently" {
		t.Fatalf("recently = %+v", p)
	}
	if p := MapTGUserStatus(&tg.UserStatusLastWeek{}, false); p.Kind != "last_week" {
		t.Fatalf("last_week = %+v", p)
	}
	if p := MapTGUserStatus(&tg.UserStatusLastMonth{}, false); p.Kind != "last_month" {
		t.Fatalf("last_month = %+v", p)
	}
	if p := MapTGUserStatus(&tg.UserStatusEmpty{}, false); p.Kind != "hidden" {
		t.Fatalf("empty = %+v", p)
	}
	if p := MapTGUserStatus(nil, false); p.Kind != "hidden" {
		t.Fatalf("nil = %+v", p)
	}
	if p := MapTGUserStatus(&tg.UserStatusOnline{Expires: int(exp.Unix())}, true); p.Kind != "bot" {
		t.Fatalf("bot = %+v", p)
	}
}

func TestEngineRegisterDispatcherUserStatusAndPinnedUpdates(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "rt-pr2a.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(context.Context, bin.Encoder, bin.Decoder) error {
		return nil
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	var (
		mu             sync.Mutex
		gotStatuses    = map[string]contract.UserPresence{}
		gotPinSessions []string
		gotPinFlags    []bool
		gotPinIDs      [][]int64
	)
	eng.SetCallbacks(UpdateCallbacks{
		OnUserStatus: func(userID string, presence contract.UserPresence) {
			mu.Lock()
			gotStatuses[userID] = presence
			mu.Unlock()
		},
		OnPinnedMessages: func(_ context.Context, sessionID string, pinned bool, msgIDs []int64) error {
			mu.Lock()
			gotPinSessions = append(gotPinSessions, sessionID)
			gotPinFlags = append(gotPinFlags, pinned)
			gotPinIDs = append(gotPinIDs, msgIDs)
			mu.Unlock()
			return nil
		},
	})

	disp := tg.NewUpdateDispatcher()
	eng.RegisterDispatcher(disp)

	exp := time.Date(2026, 12, 27, 16, 0, 0, 0, time.UTC)
	if err := disp.Handle(ctx, &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateUserStatus{
				UserID: 10001,
				Status: &tg.UserStatusOnline{Expires: int(exp.Unix())},
			},
			&tg.UpdatePinnedMessages{
				Pinned:   true,
				Peer:     &tg.PeerChat{ChatID: 888},
				Messages: []int{11, 22},
			},
			&tg.UpdatePinnedChannelMessages{
				Pinned:    false,
				ChannelID: 123456,
				Messages:  []int{99},
			},
		},
	}); err != nil {
		t.Fatalf("disp.Handle: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	st10001, ok := gotStatuses["10001"]
	if !ok || st10001.Kind != "online" || st10001.ExpiresAt != exp.Format(time.RFC3339) {
		t.Fatalf("OnUserStatus(10001) = %+v, ok=%v", st10001, ok)
	}
	// Verify OnUserStatus performed ZERO SQLite writes.
	if _, uOK, _ := st.GetUser(ctx, "10001"); uOK {
		t.Fatal("OnUserStatus must NEVER write to SQLite users table")
	}

	if len(gotPinSessions) != 2 || gotPinSessions[0] != "-888" || !gotPinFlags[0] || len(gotPinIDs[0]) != 2 || gotPinIDs[0][1] != 22 {
		t.Fatalf("UpdatePinnedMessages callback = sessions=%v flags=%v ids=%v", gotPinSessions, gotPinFlags, gotPinIDs)
	}
	if gotPinSessions[1] != "-1000000123456" || gotPinFlags[1] || len(gotPinIDs[1]) != 1 || gotPinIDs[1][0] != 99 {
		t.Fatalf("UpdatePinnedChannelMessages callback = sessions=%v flags=%v ids=%v", gotPinSessions, gotPinFlags, gotPinIDs)
	}
}

func TestEngineFetchPeerProfileUserBotChannelChat(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "profile.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 2001, AccessHash: 2222, MinOnly: false})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 2002, AccessHash: 3333, MinOnly: false})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 9001, AccessHash: 9999, MinOnly: false})

	exp := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	var observedStatuses sync.Map

	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.UsersGetFullUserRequest:
			out := output.(*tg.UsersUserFull)
			switch u := req.ID.(type) {
			case *tg.InputUserSelf:
				out.FullUser = tg.UserFull{ID: 42, About: "My own bio"}
				out.Users = []tg.UserClass{
					&tg.User{ID: 42, Self: true, FirstName: "Alice", Username: "alice"},
				}
			case *tg.InputUser:
				if u.UserID == 2001 {
					ns := tg.PeerNotifySettings{}
					ns.SetMuteUntil(int(exp.Unix()))
					out.FullUser = tg.UserFull{
						ID:               2001,
						About:            "Distributed systems",
						Blocked:          true,
						CommonChatsCount: 4,
						PinnedMsgID:      77,
						NotifySettings:   ns,
					}
					out.Users = []tg.UserClass{
						&tg.User{
							ID:            2001,
							AccessHash:    2222,
							FirstName:     "Bob",
							LastName:      "Lin",
							Username:      "bob_primary",
							Usernames:     []tg.Username{{Username: "bob_frag", Active: true}, {Username: "bob_inactive", Active: false}},
							Phone:         "+8613900001001",
							Contact:       true,
							MutualContact: true,
							Status:        &tg.UserStatusOnline{Expires: int(exp.Unix())},
						},
					}
				} else if u.UserID == 2002 {
					bi := tg.BotInfo{
						Description: "CI bot",
						Commands: []tg.BotCommand{
							{Command: "deploy", Description: "Deploy build"},
						},
					}
					bi.SetCommands(bi.Commands)
					fu := tg.UserFull{ID: 2002, About: "Bot bio"}
					fu.SetBotInfo(bi)
					out.FullUser = fu
					out.Users = []tg.UserClass{
						&tg.User{
							ID:             2002,
							AccessHash:     3333,
							Bot:            true,
							BotChatHistory: true,
							BotNochats:     true,
							FirstName:      "DeployBot",
							Username:       "deploy_bot",
						},
					}
				}
			}
			return nil

		case *tg.ChannelsGetFullChannelRequest:
			out := output.(*tg.MessagesChatFull)
			cf := &tg.ChannelFull{
				ID:                  9001,
				About:               "Official channel",
				ParticipantsCount:   512,
				OnlineCount:         44,
				CanViewParticipants: true,
				PinnedMsgID:         301,
				LinkedChatID:        9002,
			}
			cf.SetExportedInvite(&tg.ChatInviteExported{Link: "https://t.me/+invite9001"})
			out.FullChat = cf
			out.Chats = []tg.ChatClass{
				&tg.Channel{
					ID:        9001,
					Title:     "Release News",
					Username:  "release_news",
					Broadcast: true,
					Left:      true,
					Level:     3,
				},
				&tg.Channel{
					ID:        9002,
					Title:     "Release Discussion",
					Username:  "release_chat",
					Megagroup: true,
				},
			}
			return nil

		case *tg.MessagesGetFullChatRequest:
			out := output.(*tg.MessagesChatFull)
			cf := &tg.ChatFull{
				ID:          505,
				About:       "Weekend hikers",
				PinnedMsgID: 12,
				Participants: &tg.ChatParticipants{
					ChatID: 505,
					Participants: []tg.ChatParticipantClass{
						&tg.ChatParticipantCreator{UserID: 42},
						&tg.ChatParticipant{UserID: 2001},
					},
				},
			}
			cf.SetExportedInvite(&tg.ChatInviteExported{Link: "https://t.me/+hike505"})
			out.FullChat = cf
			out.Chats = []tg.ChatClass{
				&tg.Chat{ID: 505, Title: "Hikers", ParticipantsCount: 2, Creator: true},
			}
			return nil
		default:
			t.Fatalf("unexpected RPC %T", input)
			return nil
		}
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	eng.SetCallbacks(UpdateCallbacks{
		OnUserStatus: func(userID string, presence contract.UserPresence) {
			observedStatuses.Store(userID, presence)
		},
	})

	// 1. User
	uPeer, _ := tgid.FromUser(2001)
	uRes, err := eng.FetchPeerProfile(ctx, uPeer)
	if err != nil {
		t.Fatalf("FetchPeerProfile(user): %v", err)
	}
	if uRes.User == nil || uRes.User.Bio != "Distributed systems" || !uRes.IsBlocked || uRes.CommonChatsCount != 4 || uRes.PinnedMsgID != 77 {
		t.Fatalf("user profile = %+v", uRes)
	}
	if len(uRes.User.Usernames) != 2 || uRes.User.Usernames[1] != "bob_frag" {
		t.Fatalf("user multi-usernames = %v", uRes.User.Usernames)
	}
	if uRes.UserPresence == nil || uRes.UserPresence.Kind != "online" {
		t.Fatalf("user presence = %+v", uRes.UserPresence)
	}
	if _, ok := observedStatuses.Load("2001"); !ok {
		t.Fatal("expected cacheEntities in GetFullUser to emit OnUserStatus")
	}

	// 2. Self user (uses InputUserSelf without peer_access_hashes)
	selfPeer, _ := tgid.FromUser(42)
	selfRes, err := eng.FetchPeerProfile(ctx, selfPeer)
	if err != nil || !selfRes.IsSelf || selfRes.User == nil || selfRes.User.Bio != "My own bio" {
		t.Fatalf("self profile = %+v, err=%v", selfRes, err)
	}

	// 3. Bot
	botPeer, _ := tgid.FromUser(2002)
	botRes, err := eng.FetchPeerProfile(ctx, botPeer)
	if err != nil || botRes.BotInfo == nil || botRes.BotInfo.PrivacyMode != "all_group_messages" || botRes.BotInfo.CanJoinGroups || len(botRes.BotInfo.Commands) != 1 {
		t.Fatalf("bot profile = %+v, err=%v", botRes, err)
	}

	// 4. Broadcast channel (Left=true -> preview)
	chPeer, _ := tgid.FromChannel(9001)
	chRes, err := eng.FetchPeerProfile(ctx, chPeer)
	if err != nil || chRes.Conversation == nil {
		t.Fatalf("channel profile = %+v, err=%v", chRes, err)
	}
	if chRes.ConversationMembership != contract.MembershipPreview || chRes.BoostLevel != 3 || chRes.OnlineCount != 44 || chRes.InviteLink != "https://t.me/+invite9001" {
		t.Fatalf("channel details = %+v", chRes)
	}
	if chRes.LinkedDiscussionSessionID != "-1000000009002" || chRes.LinkedDiscussionTitle != "Release Discussion" || chRes.LinkedDiscussionUsername != "release_chat" {
		t.Fatalf("linked discussion = %+v", chRes)
	}

	// 5. Basic group
	chatPeer, _ := tgid.FromChat(505)
	chatRes, err := eng.FetchPeerProfile(ctx, chatPeer)
	if err != nil || chatRes.Conversation == nil || chatRes.Conversation.Description != "Weekend hikers" || chatRes.InviteLink != "https://t.me/+hike505" {
		t.Fatalf("chat profile = %+v, err=%v", chatRes, err)
	}
}

func TestEngineFetchGroupMembersPageAllFiltersAndHidden(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "members.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 7001, AccessHash: 7777, MinOnly: false})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 7002, AccessHash: 7778, MinOnly: false})

	var sawFilters []string
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.ChannelsGetParticipantsRequest:
			ch := req.Channel.(*tg.InputChannel)
			if ch.ChannelID == 7002 {
				return errors.New("rpcDoRequest: rpc error code 400: CHAT_ADMIN_REQUIRED")
			}
			switch f := req.Filter.(type) {
			case *tg.ChannelParticipantsRecent:
				sawFilters = append(sawFilters, "recent")
			case *tg.ChannelParticipantsAdmins:
				sawFilters = append(sawFilters, "admins")
			case *tg.ChannelParticipantsBots:
				sawFilters = append(sawFilters, "bots")
			case *tg.ChannelParticipantsSearch:
				sawFilters = append(sawFilters, "search:"+f.Q)
			}
			box := output.(*tg.ChannelsChannelParticipantsBox)
			box.ChannelParticipants = &tg.ChannelsChannelParticipants{
				Count: 3,
				Participants: []tg.ChannelParticipantClass{
					&tg.ChannelParticipantCreator{UserID: 42, Rank: "Founder"},
					&tg.ChannelParticipantAdmin{UserID: 1001, Rank: "Mod"},
				},
				Users: []tg.UserClass{
					&tg.User{ID: 42, FirstName: "Alice", Username: "alice", Status: &tg.UserStatusRecently{}},
					&tg.User{ID: 1001, AccessHash: 1111, FirstName: "Bob", Username: "bob", Status: &tg.UserStatusLastWeek{}},
				},
			}
			return nil
		case *tg.MessagesGetFullChatRequest:
			out := output.(*tg.MessagesChatFull)
			if req.ChatID == 602 {
				out.FullChat = &tg.ChatFull{ID: 602, Participants: &tg.ChatParticipantsForbidden{ChatID: 602}}
				return nil
			}
			out.FullChat = &tg.ChatFull{
				ID: 601,
				Participants: &tg.ChatParticipants{
					ChatID: 601,
					Participants: []tg.ChatParticipantClass{
						&tg.ChatParticipantCreator{UserID: 42},
						&tg.ChatParticipantAdmin{UserID: 1001},
						&tg.ChatParticipant{UserID: 1002},
					},
				},
			}
			out.Users = []tg.UserClass{
				&tg.User{ID: 42, FirstName: "Alice", Username: "alice"},
				&tg.User{ID: 1001, FirstName: "Bob", Username: "bob"},
				&tg.User{ID: 1002, FirstName: "HelperBot", Username: "helper_bot", Bot: true},
			}
			return nil
		default:
			t.Fatalf("unexpected RPC %T", input)
			return nil
		}
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	chPeer, _ := tgid.FromChannel(7001)
	for _, tc := range []struct {
		filter string
		query  string
	}{
		{"recent", ""},
		{"admins", ""},
		{"bots", ""},
		{"search", "bob"},
	} {
		res, err := eng.FetchGroupMembersPage(ctx, chPeer, tc.filter, tc.query, 0, 2)
		if err != nil {
			t.Fatalf("FetchGroupMembersPage(%s): %v", tc.filter, err)
		}
		if res.TotalCount != 3 || !res.HasMore || res.NextOffset != 2 || len(res.Members) != 2 {
			t.Fatalf("page(%s) = %+v", tc.filter, res)
		}
		if res.Members[0].Role != "owner" || res.Members[0].CustomTitle != "Founder" || !res.Members[0].IsSelf {
			t.Fatalf("member[0] = %+v", res.Members[0])
		}
		if res.Members[1].Role != "admin" || res.Members[1].CustomTitle != "Mod" || res.Members[1].Presence == nil || res.Members[1].Presence.Kind != "last_week" {
			t.Fatalf("member[1] = %+v", res.Members[1])
		}
	}
	if len(sawFilters) != 4 || sawFilters[0] != "recent" || sawFilters[1] != "admins" || sawFilters[2] != "bots" || sawFilters[3] != "search:bob" {
		t.Fatalf("sawFilters = %v", sawFilters)
	}

	// Hidden participants on CHAT_ADMIN_REQUIRED
	hiddenPeer, _ := tgid.FromChannel(7002)
	hiddenRes, err := eng.FetchGroupMembersPage(ctx, hiddenPeer, "recent", "", 0, 50)
	if err != nil || !hiddenRes.Hidden || len(hiddenRes.Members) != 0 {
		t.Fatalf("hidden channel = %+v, err=%v", hiddenRes, err)
	}

	// Basic group filtering & pagination
	chatPeer, _ := tgid.FromChat(601)
	adminsRes, err := eng.FetchGroupMembersPage(ctx, chatPeer, "admins", "", 0, 1)
	if err != nil || adminsRes.TotalCount != 2 || len(adminsRes.Members) != 1 || !adminsRes.HasMore || adminsRes.NextOffset != 1 {
		t.Fatalf("basic group admins page 1 = %+v, err=%v", adminsRes, err)
	}
	botsRes, err := eng.FetchGroupMembersPage(ctx, chatPeer, "bots", "", 0, 10)
	if err != nil || botsRes.TotalCount != 1 || len(botsRes.Members) != 1 || !botsRes.Members[0].IsBot {
		t.Fatalf("basic group bots = %+v, err=%v", botsRes, err)
	}
	searchRes, err := eng.FetchGroupMembersPage(ctx, chatPeer, "search", "helper", 0, 10)
	if err != nil || searchRes.TotalCount != 1 || searchRes.Members[0].UserID != "1002" {
		t.Fatalf("basic group search = %+v, err=%v", searchRes, err)
	}

	// Basic group forbidden
	forbPeer, _ := tgid.FromChat(602)
	forbRes, err := eng.FetchGroupMembersPage(ctx, forbPeer, "recent", "", 0, 10)
	if err != nil || !forbRes.Hidden {
		t.Fatalf("basic group forbidden = %+v, err=%v", forbRes, err)
	}
}

func TestEngineFetchCommonChatsOnlineCountBoostsAndPinned(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "common-boosts-pin.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 3001, AccessHash: 3111, MinOnly: false})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 8001, AccessHash: 8111, MinOnly: false})

	var sawTopMsgID int
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.MessagesGetCommonChatsRequest:
			box := output.(*tg.MessagesChatsBox)
			if req.MaxID == 0 {
				box.Chats = &tg.MessagesChatsSlice{
					Count: 3,
					Chats: []tg.ChatClass{
						&tg.Channel{ID: 8010, AccessHash: 80101, Title: "Shared Supergroup", Username: "shared_sg", Megagroup: true, ParticipantsCount: 20},
						&tg.Chat{ID: 8011, Title: "Shared Basic", ParticipantsCount: 5},
					},
				}
			} else {
				box.Chats = &tg.MessagesChatsSlice{
					Count: 3,
					Chats: []tg.ChatClass{
						&tg.Chat{ID: 8012, Title: "Third Group", ParticipantsCount: 4},
					},
				}
			}
			return nil

		case *tg.MessagesGetOnlinesRequest:
			out := output.(*tg.ChatOnlines)
			out.Onlines = 37
			return nil

		case *tg.PremiumGetBoostsStatusRequest:
			out := output.(*tg.PremiumBoostsStatus)
			out.Level = 2
			out.CurrentLevelBoosts = 10
			out.Boosts = 14
			out.NextLevelBoosts = 20
			out.MyBoost = true
			out.MyBoostSlots = []int{1, 2}
			out.BoostURL = "https://t.me/boost/test_ch"
			return nil

		case *tg.MessagesSearchRequest:
			if _, ok := req.Filter.(*tg.InputMessagesFilterPinned); !ok {
				t.Fatalf("expected InputMessagesFilterPinned, got %T", req.Filter)
			}
			sawTopMsgID = req.TopMsgID
			box := output.(*tg.MessagesMessagesBox)
			m1 := &tg.Message{
				ID:      501,
				PeerID:  &tg.PeerChannel{ChannelID: 8001},
				FromID:  &tg.PeerUser{UserID: 3001},
				Date:    1700001000,
				Message: "Pinned announcement #1",
			}
			m1.SetReplyTo(&tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: 50})
			box.Messages = &tg.MessagesChannelMessages{
				Count:    2,
				Messages: []tg.MessageClass{m1},
				Users: []tg.UserClass{
					&tg.User{ID: 3001, AccessHash: 3111, FirstName: "Bob", Username: "bob_pin"},
				},
			}
			return nil

		default:
			t.Fatalf("unexpected RPC %T", input)
			return nil
		}
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	// 1. Common chats pagination & verify NO conversations inserted
	p1, err := eng.FetchCommonChats(ctx, 3001, 0, 2)
	if err != nil || len(p1.Groups) != 2 || !p1.HasMore || p1.NextMaxID != 8011 {
		t.Fatalf("common chats p1 = %+v, err=%v", p1, err)
	}
	if p1.Groups[0].SessionID != "-1000000008010" || p1.Groups[0].Username != "shared_sg" || p1.Groups[1].SessionID != "-8011" {
		t.Fatalf("common chats items = %+v", p1.Groups)
	}
	p2, err := eng.FetchCommonChats(ctx, 3001, p1.NextMaxID, 2)
	if err != nil || len(p2.Groups) != 1 || p2.HasMore || p2.NextMaxID != 8012 {
		t.Fatalf("common chats p2 = %+v, err=%v", p2, err)
	}
	// Verify channel hash was cached, and NO conversations row was created as joined.
	if hash, ok, _ := st.LookupPeerAccessHash(ctx, "channel", 8010); !ok || hash != 80101 {
		t.Fatalf("expected common group channel hash cached, got ok=%v hash=%d", ok, hash)
	}
	convs, _ := st.ListConversations(ctx, store.ConversationFilter{IncludeAllMemberships: true})
	if len(convs) != 0 {
		t.Fatalf("FetchCommonChats must not insert conversations, got %d", len(convs))
	}

	// 2. Online count
	chPeer, _ := tgid.FromChannel(8001)
	onlines, err := eng.FetchOnlineCount(ctx, chPeer)
	if err != nil || onlines != 37 {
		t.Fatalf("FetchOnlineCount = %d, err=%v", onlines, err)
	}

	// 3. Boosts status (valid on channel, rejected on DM)
	boosts, err := eng.FetchBoostsStatus(ctx, chPeer)
	if err != nil || boosts.Level != 2 || boosts.Boosts != 14 || boosts.MyBoostCount != 2 || boosts.BoostURL != "https://t.me/boost/test_ch" {
		t.Fatalf("FetchBoostsStatus = %+v, err=%v", boosts, err)
	}
	dmPeer, _ := tgid.FromUser(3001)
	if _, err := eng.FetchBoostsStatus(ctx, dmPeer); err == nil {
		t.Fatal("expected FetchBoostsStatus to reject non-channel peer")
	}

	// 4. Pinned messages with forum TopMsgID
	pins, err := eng.FetchPinnedMessages(ctx, chPeer, "topic:50", true, 20)
	if err != nil || sawTopMsgID != 50 || pins.TotalCount != 2 || len(pins.Items) != 1 {
		t.Fatalf("FetchPinnedMessages = %+v, topMsgID=%d, err=%v", pins, sawTopMsgID, err)
	}
	if pins.Items[0].MessageID != "501" || pins.Items[0].SenderUsername != "bob_pin" || pins.Items[0].SubsessionID != "topic:50" || pins.Items[0].Snippet != "Pinned announcement #1" {
		t.Fatalf("pinned item = %+v", pins.Items[0])
	}

	// 5. M4 regression: General topic ("") in a forum MUST filter out pinned messages belonging to topic:50 and return empty list + totalCount=0.
	generalPins, err := eng.FetchPinnedMessages(ctx, chPeer, "", true, 20)
	if err != nil || sawTopMsgID != 0 {
		t.Fatalf("FetchPinnedMessages(general) err=%v topMsgID=%d", err, sawTopMsgID)
	}
	if len(generalPins.Items) != 0 || generalPins.TotalCount != 0 {
		t.Fatalf("M4 violation: General topic returned topic:50 pins: %+v", generalPins)
	}
}

func TestEngineFetchPinnedMessagesGeneralCrossPagePaginationM4(t *testing.T) {
	ctx := context.Background()

	makeTopicMsg := func(id int, topicID int) *tg.Message {
		m := &tg.Message{
			ID:      id,
			PeerID:  &tg.PeerChannel{ChannelID: 8001},
			FromID:  &tg.PeerUser{UserID: 3001},
			Date:    1700000000 + id,
			Message: "Pin in topic",
		}
		if topicID > 1 {
			m.SetReplyTo(&tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: topicID})
		}
		return m
	}

	runCase := func(t *testing.T, allDesc []*tg.Message, limit int, serverPageCap int) PinnedMessagesResult {
		t.Helper()
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "m4-pins.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 8001, AccessHash: 8111, MinOnly: false})

		eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
			req, ok := input.(*tg.MessagesSearchRequest)
			if !ok {
				t.Fatalf("unexpected RPC %T", input)
			}
			if _, ok := req.Filter.(*tg.InputMessagesFilterPinned); !ok {
				t.Fatalf("expected InputMessagesFilterPinned, got %T", req.Filter)
			}
			pageLim := req.Limit
			if serverPageCap > 0 && pageLim > serverPageCap {
				pageLim = serverPageCap
			}
			var slice []tg.MessageClass
			for _, m := range allDesc {
				if req.OffsetID > 0 && m.ID >= req.OffsetID {
					continue
				}
				slice = append(slice, m)
				if len(slice) >= pageLim {
					break
				}
			}
			box := output.(*tg.MessagesMessagesBox)
			box.Messages = &tg.MessagesChannelMessages{
				Count:    len(allDesc),
				Messages: slice,
				Users:    []tg.UserClass{&tg.User{ID: 3001, AccessHash: 3111, FirstName: "Bob", Username: "bob"}},
			}
			return nil
		}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

		chPeer, _ := tgid.FromChannel(8001)
		res, err := eng.FetchPinnedMessages(ctx, chPeer, "", true, limit)
		if err != nil {
			t.Fatalf("FetchPinnedMessages(limit=%d): %v", limit, err)
		}
		return res
	}

	// Case 1: [501(topic:50), 500(General)], limit=1 (both full page and server-capped 1-per-page!) -> returns [500], totalCount=1.
	for _, capPerPage := range []int{0, 1} {
		res := runCase(t, []*tg.Message{makeTopicMsg(501, 50), makeTopicMsg(500, 0)}, 1, capPerPage)
		if len(res.Items) != 1 || res.Items[0].MessageID != "500" || res.TotalCount != 1 {
			t.Fatalf("Case 1 (cap=%d): got %+v, want items=[500] totalCount=1", capPerPage, res)
		}
	}

	// Case 2: [501(topic:50), 500(topic:50)], limit=1 -> returns [], totalCount=0.
	for _, capPerPage := range []int{0, 1} {
		res := runCase(t, []*tg.Message{makeTopicMsg(501, 50), makeTopicMsg(500, 50)}, 1, capPerPage)
		if len(res.Items) != 0 || res.TotalCount != 0 {
			t.Fatalf("Case 2 (cap=%d): got %+v, want items=[] totalCount=0", capPerPage, res)
		}
	}

	// Case 3: 50 items in topic:50 + 51st item (id=100) in General -> both limit=20 and limit=50 find 100 with totalCount=1.
	msgs50Plus1 := make([]*tg.Message, 0, 51)
	for i := 0; i < 50; i++ {
		msgs50Plus1 = append(msgs50Plus1, makeTopicMsg(200-i, 50))
	}
	msgs50Plus1 = append(msgs50Plus1, makeTopicMsg(100, 0))
	for _, lim := range []int{20, 50} {
		res := runCase(t, msgs50Plus1, lim, 0)
		if len(res.Items) != 1 || res.Items[0].MessageID != "100" || res.TotalCount != 1 {
			t.Fatalf("Case 3 (limit=%d): got %+v, want items=[100] totalCount=1", lim, res)
		}
	}

	// Case 4: 51 items ALL in topic:50 -> both limit=20 and limit=50 return [] with totalCount=0.
	msgs51Topic := make([]*tg.Message, 0, 51)
	for i := 0; i < 51; i++ {
		msgs51Topic = append(msgs51Topic, makeTopicMsg(200-i, 50))
	}
	for _, lim := range []int{20, 50} {
		res := runCase(t, msgs51Topic, lim, 0)
		if len(res.Items) != 0 || res.TotalCount != 0 {
			t.Fatalf("Case 4 (limit=%d): got %+v, want items=[] totalCount=0", lim, res)
		}
	}

	// Case 5 (R3 M4): 50 items in General on page 1 + 51st item in topic:50 on page 2 -> totalCount MUST be 50 (not 51).
	msgs50GenPlus1Topic := make([]*tg.Message, 0, 51)
	for i := 0; i < 50; i++ {
		msgs50GenPlus1Topic = append(msgs50GenPlus1Topic, makeTopicMsg(200-i, 0))
	}
	msgs50GenPlus1Topic = append(msgs50GenPlus1Topic, makeTopicMsg(100, 50))
	for _, lim := range []int{20, 50} {
		res := runCase(t, msgs50GenPlus1Topic, lim, 0)
		if len(res.Items) != lim || res.TotalCount != 50 {
			t.Fatalf("Case 5 (limit=%d): got len=%d totalCount=%d, want len=%d totalCount=50", lim, len(res.Items), res.TotalCount, lim)
		}
	}

	// Case 6 (R3 M4): server-capped 1-per-page, [501(General), 500(topic:50)], limit=1 -> items=[501], totalCount=1 (not 2).
	resCap1 := runCase(t, []*tg.Message{makeTopicMsg(501, 0), makeTopicMsg(500, 50)}, 1, 1)
	if len(resCap1.Items) != 1 || resCap1.Items[0].MessageID != "501" || resCap1.TotalCount != 1 {
		t.Fatalf("Case 6 (cap=1): got %+v, want items=[501] totalCount=1", resCap1)
	}
}

func TestEngineFetchPinnedMessagesNonForumSinglePage(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "nonforum-pins.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 8002, AccessHash: 8222, MinOnly: false})

	allDesc := make([]*tg.Message, 0, 120)
	for i := 120; i >= 1; i-- {
		allDesc = append(allDesc, &tg.Message{
			ID:      i,
			PeerID:  &tg.PeerChannel{ChannelID: 8002},
			FromID:  &tg.PeerUser{UserID: 3001},
			Date:    1700000000 + i,
			Message: "Synthetic pinned announcement",
		})
	}

	rpcCalls := 0
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.MessagesSearchRequest)
		if !ok {
			t.Fatalf("unexpected RPC %T", input)
		}
		rpcCalls++
		var slice []tg.MessageClass
		for _, m := range allDesc {
			if req.OffsetID > 0 && m.ID >= req.OffsetID {
				continue
			}
			slice = append(slice, m)
			if len(slice) >= req.Limit {
				break
			}
		}
		box := output.(*tg.MessagesMessagesBox)
		box.Messages = &tg.MessagesChannelMessages{
			Count:    len(allDesc),
			Messages: slice,
			Users:    []tg.UserClass{&tg.User{ID: 3001, AccessHash: 3111, FirstName: "Bob", Username: "bob"}},
		}
		return nil
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	chPeer, _ := tgid.FromChannel(8002)
	res, err := eng.FetchPinnedMessages(ctx, chPeer, "", false, 20)
	if err != nil {
		t.Fatalf("FetchPinnedMessages(non-forum): %v", err)
	}
	if rpcCalls != 1 {
		t.Fatalf("non-forum channel made %d messages.search RPCs, want exactly 1", rpcCalls)
	}
	if len(res.Items) != 20 || res.TotalCount != 120 {
		t.Fatalf("non-forum FetchPinnedMessages = len=%d totalCount=%d, want len=20 totalCount=120", len(res.Items), res.TotalCount)
	}
}

func TestEngineFetchHistoryGenesisExhaustedAndN1(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "history-genesis.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 8003, AccessHash: 8333, MinOnly: false})
	chPeer, _ := tgid.FromChannel(8003)

	makeChannelBatch := func(minID, count int) *tg.MessagesChannelMessages {
		msgs := make([]tg.MessageClass, 0, count)
		for id := minID + count - 1; id >= minID; id-- {
			if id == 1 {
				msgs = append(msgs, &tg.MessageService{
					ID:     1,
					PeerID: &tg.PeerChannel{ChannelID: 8003},
					Date:   1700000001,
					Action: &tg.MessageActionChannelCreate{Title: "Synthetic Channel"},
				})
				continue
			}
			msgs = append(msgs, &tg.Message{
				ID:      id,
				PeerID:  &tg.PeerChannel{ChannelID: 8003},
				FromID:  &tg.PeerUser{UserID: 3001},
				Date:    1700000000 + id,
				Message: "Synthetic message",
			})
		}
		return &tg.MessagesChannelMessages{
			Count:    minID + count - 1,
			Messages: msgs,
			Users:    []tg.UserClass{&tg.User{ID: 3001, AccessHash: 3111, FirstName: "Bob", Username: "bob"}},
			Chats:    []tg.ChatClass{&tg.Channel{ID: 8003, AccessHash: 8333, Title: "Synthetic Channel"}},
		}
	}

	// Case 1: Channel returns 21 messages down to genesis msgID=1 with limit=50 -> Exhausted=true.
	engGenesis := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		if _, ok := input.(*tg.MessagesGetHistoryRequest); !ok {
			t.Fatalf("unexpected RPC %T", input)
		}
		output.(*tg.MessagesMessagesBox).Messages = makeChannelBatch(1, 21)
		return nil
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	pageGenesis, err := engGenesis.FetchHistory(ctx, chPeer, "", 0, 50)
	if err != nil {
		t.Fatalf("FetchHistory(genesis): %v", err)
	}
	if !pageGenesis.Exhausted {
		t.Fatalf("expected Exhausted=true when channel history reaches genesis msgID=1, got %+v", pageGenesis)
	}

	// Case 2 (SPEC §4.2 N1): Channel returns 21 messages down to msgID=50 with limit=50 -> MUST keep Exhausted=false!
	engShortSlice := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		if _, ok := input.(*tg.MessagesGetHistoryRequest); !ok {
			t.Fatalf("unexpected RPC %T", input)
		}
		output.(*tg.MessagesMessagesBox).Messages = makeChannelBatch(50, 21)
		return nil
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	pageShort, err := engShortSlice.FetchHistory(ctx, chPeer, "", 0, 50)
	if err != nil {
		t.Fatalf("FetchHistory(short slice): %v", err)
	}
	if pageShort.Exhausted {
		t.Fatalf("SPEC §4.2 N1 violation: marked Exhausted=true solely because len(msgs)=21 < limit=50 (minID=50)")
	}

	// Case 3: Exact non-slice *tg.MessagesMessages -> Exhausted=true.
	engExact := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		if _, ok := input.(*tg.MessagesGetHistoryRequest); !ok {
			t.Fatalf("unexpected RPC %T", input)
		}
		output.(*tg.MessagesMessagesBox).Messages = &tg.MessagesMessages{
			Messages: []tg.MessageClass{
				&tg.Message{ID: 55, PeerID: &tg.PeerChannel{ChannelID: 8003}, FromID: &tg.PeerUser{UserID: 3001}, Date: 1700000055, Message: "Exact"},
			},
			Users: []tg.UserClass{&tg.User{ID: 3001, AccessHash: 3111, FirstName: "Bob", Username: "bob"}},
			Chats: []tg.ChatClass{&tg.Channel{ID: 8003, AccessHash: 8333, Title: "Synthetic Channel"}},
		}
		return nil
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	pageExact, err := engExact.FetchHistory(ctx, chPeer, "", 0, 50)
	if err != nil {
		t.Fatalf("FetchHistory(exact): %v", err)
	}
	if !pageExact.Exhausted {
		t.Fatalf("expected Exhausted=true for non-slice *tg.MessagesMessages")
	}
}

func TestEngineFetchOnlineCountBasicGroupNoRPC(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "basic-group-online.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	rpcCalls := 0
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, _ bin.Decoder) error {
		rpcCalls++
		t.Fatalf("unexpected RPC %T for basic group FetchOnlineCount", input)
		return nil
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	chatPeer, err := tgid.FromChat(9001)
	if err != nil {
		t.Fatalf("FromChat: %v", err)
	}
	count, err := eng.FetchOnlineCount(ctx, chatPeer)
	if err != nil || count != 0 || rpcCalls != 0 {
		t.Fatalf("FetchOnlineCount(KindChat) = (%d, %v, rpcCalls=%d), want (0, nil, 0)", count, err, rpcCalls)
	}
}
