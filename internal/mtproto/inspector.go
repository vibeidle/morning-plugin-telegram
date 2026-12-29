package mtproto

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gotd/td/tg"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// MapTGUserStatus converts a gotd tg.UserStatusClass into a contract.UserPresence (SPEC v2 §3.4).
func MapTGUserStatus(status tg.UserStatusClass, isBot bool) contract.UserPresence {
	if isBot {
		return contract.UserPresence{Kind: "bot"}
	}
	switch s := status.(type) {
	case *tg.UserStatusOnline:
		return contract.UserPresence{
			Kind:      "online",
			ExpiresAt: time.Unix(int64(s.Expires), 0).UTC().Format(time.RFC3339),
		}
	case *tg.UserStatusOffline:
		return contract.UserPresence{
			Kind:       "offline",
			LastSeenAt: time.Unix(int64(s.WasOnline), 0).UTC().Format(time.RFC3339),
		}
	case *tg.UserStatusRecently:
		return contract.UserPresence{Kind: "recently"}
	case *tg.UserStatusLastWeek:
		return contract.UserPresence{Kind: "last_week"}
	case *tg.UserStatusLastMonth:
		return contract.UserPresence{Kind: "last_month"}
	case *tg.UserStatusEmpty:
		return contract.UserPresence{Kind: "hidden"}
	default:
		return contract.UserPresence{Kind: "hidden"}
	}
}

func (e *Engine) observeUsersPresence(users map[int64]*tg.User) {
	if e == nil || len(users) == 0 {
		return
	}
	cb := e.callbacks().OnUserStatus
	if cb == nil {
		return
	}
	for _, u := range users {
		if u == nil || u.ID <= 0 {
			continue
		}
		if u.Bot {
			cb(strconv.FormatInt(u.ID, 10), contract.UserPresence{Kind: "bot"})
			continue
		}
		if u.Min || u.Status == nil {
			continue
		}
		cb(strconv.FormatInt(u.ID, 10), MapTGUserStatus(u.Status, false))
	}
}

func entitiesFromUsersAndChats(users []tg.UserClass, chats []tg.ChatClass) tg.Entities {
	ents := tg.Entities{
		Users:    make(map[int64]*tg.User, len(users)),
		Chats:    make(map[int64]*tg.Chat, len(chats)),
		Channels: make(map[int64]*tg.Channel, len(chats)),
	}
	for _, uc := range users {
		if u, ok := uc.(*tg.User); ok && u != nil {
			ents.Users[u.ID] = u
		}
	}
	for _, cc := range chats {
		switch c := cc.(type) {
		case *tg.Chat:
			if c != nil {
				ents.Chats[c.ID] = c
			}
		case *tg.Channel:
			if c != nil {
				ents.Channels[c.ID] = c
			}
		}
	}
	return ents
}

func extractNotifyMute(ns tg.PeerNotifySettings, now time.Time) (hasNotify bool, muted bool, muteUntil int64) {
	if mu, ok := ns.GetMuteUntil(); ok {
		muteUntil = int64(mu)
		return true, muteUntil > now.Unix(), muteUntil
	}
	if silent, ok := ns.GetSilent(); ok {
		return true, silent, 0
	}
	return false, false, 0
}

func extractExportedInviteLink(inv tg.ExportedChatInviteClass, ok bool) string {
	if !ok || inv == nil {
		return ""
	}
	if exp, isExp := inv.(*tg.ChatInviteExported); isExp && exp != nil && !exp.Revoked {
		return exp.Link
	}
	return ""
}

// FetchPeerProfile fetches full profile details for a user, bot, basic group, supergroup, or channel (SPEC v2 §4.2).
func (e *Engine) FetchPeerProfile(ctx context.Context, peer tgid.Peer) (PeerProfileResult, error) {
	api, _, err := e.api()
	if err != nil {
		return PeerProfileResult{}, err
	}
	now := time.Now()
	self := e.Self()

	switch peer.Kind {
	case tgid.KindUser:
		var inUser tg.InputUserClass
		if self != nil && self.ID == peer.PlainID {
			inUser = &tg.InputUserSelf{}
		} else {
			var accessHash int64
			if e.opts.Store != nil {
				hash, _, lookupErr := e.opts.Store.LookupPeerAccessHash(ctx, "user", peer.PlainID)
				if lookupErr != nil {
					return PeerProfileResult{}, lookupErr
				}
				accessHash = hash
			}
			inUser = &tg.InputUser{UserID: peer.PlainID, AccessHash: accessHash}
		}

		res, err := api.UsersGetFullUser(WithInteractive(ctx), inUser)
		if err != nil {
			return PeerProfileResult{}, err
		}
		ents := entitiesFromUsersAndChats(res.Users, res.Chats)
		e.cacheEntities(ctx, ents)

		out := PeerProfileResult{
			IsBlocked:        res.FullUser.Blocked,
			CommonChatsCount: res.FullUser.CommonChatsCount,
			PinnedMsgID:      int64(res.FullUser.PinnedMsgID),
			CanPinMessages:   true,
		}
		out.HasNotify, out.Muted, out.MuteUntil = extractNotifyMute(res.FullUser.NotifySettings, now)

		usr := ents.Users[peer.PlainID]
		if usr != nil {
			rec := mapper.MapTGUser(usr)
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			rec.Bio = res.FullUser.About
			rec.IsBlocked = res.FullUser.Blocked
			rec.ProfileSyncedAt = now.UnixMilli()
			out.User = &rec
			out.IsSelf = usr.Self || (self != nil && self.ID == usr.ID)

			if usr.Bot {
				p := contract.UserPresence{Kind: "bot"}
				out.UserPresence = &p
				privacyMode := "commands_only"
				if usr.BotChatHistory {
					privacyMode = "all_group_messages"
				} else if usr.Min {
					privacyMode = "unknown"
				}
				bi := &contract.BotProfileInfo{
					PrivacyMode:   privacyMode,
					CanJoinGroups: !usr.BotNochats,
				}
				if rawBI, hasBI := res.FullUser.GetBotInfo(); hasBI {
					bi.Description = rawBI.Description
					if cmds, hasCmds := rawBI.GetCommands(); hasCmds && len(cmds) > 0 {
						bi.Commands = make([]contract.BotCommand, 0, len(cmds))
						for _, c := range cmds {
							name := strings.TrimPrefix(strings.TrimSpace(c.Command), "/")
							if name == "" {
								continue
							}
							bi.Commands = append(bi.Commands, contract.BotCommand{
								Command:     name,
								Description: c.Description,
							})
						}
					}
				}
				out.BotInfo = bi
			} else if !usr.Min && usr.Status != nil {
				p := MapTGUserStatus(usr.Status, false)
				out.UserPresence = &p
			}
		} else {
			out.IsSelf = self != nil && self.ID == peer.PlainID
		}
		return out, nil

	case tgid.KindChannel:
		var accessHash int64
		if e.opts.Store != nil {
			hash, _, lookupErr := e.opts.Store.LookupPeerAccessHash(ctx, "channel", peer.PlainID)
			if lookupErr != nil {
				return PeerProfileResult{}, lookupErr
			}
			accessHash = hash
		}
		res, err := api.ChannelsGetFullChannel(WithInteractive(ctx), &tg.InputChannel{
			ChannelID:  peer.PlainID,
			AccessHash: accessHash,
		})
		if err != nil {
			return PeerProfileResult{}, err
		}
		ents := entitiesFromUsersAndChats(res.Users, res.Chats)
		e.cacheEntities(ctx, ents)

		sid := peer.SessionID()
		conv := store.ConversationRecord{
			SessionID:       sid,
			ChatType:        contract.ChatTypeSupergroup,
			TGID:            peer.PlainID,
			CanPost:         true,
			ProfileSyncedAt: now.UnixMilli(),
			UpdatedAt:       now.UnixMilli(),
		}
		out := PeerProfileResult{
			CanPost: true,
		}

		if ch := ents.Channels[peer.PlainID]; ch != nil {
			if ch.Broadcast && !ch.Megagroup {
				conv.ChatType = contract.ChatTypeChannel
			}
			conv.Title = ch.Title
			canonical, all := mapper.ExtractUsernames(ch.Username, ch.Usernames)
			conv.Username = canonical
			conv.Usernames = all
			conv.IsForum = ch.Forum
			conv.MemberCount = ch.ParticipantsCount
			conv.BoostLevel = ch.Level
			if ref := e.registerChatAvatar(ctx, sid, ch.Photo); ref != "" {
				conv.AvatarFileID = ref
			}
			if ch.Left {
				out.ConversationMembership = contract.MembershipPreview
			} else {
				out.ConversationMembership = contract.MembershipJoined
			}
			if ch.Broadcast && !ch.Megagroup {
				conv.CanPost = ch.Creator || ch.AdminRights.PostMessages
			} else {
				conv.CanPost = ch.Creator || ch.AdminRights.PostMessages || (!ch.Left && !ch.DefaultBannedRights.SendMessages && !ch.BannedRights.SendMessages)
			}
			conv.CanPinMessages = channelCanPinMessages(ch)
			conv.CanDeleteMessages = channelCanDeleteMessages(ch)
			out.CanPost = conv.CanPost
			out.CanPinMessages = conv.CanPinMessages
			out.CanDeleteMessages = conv.CanDeleteMessages
			out.CanInviteUsers = ch.Creator || ch.AdminRights.InviteUsers ||
				(!ch.Broadcast && !ch.Left && !ch.DefaultBannedRights.InviteUsers && !ch.BannedRights.InviteUsers)
			out.BoostLevel = ch.Level
		}

		if cf, ok := res.FullChat.(*tg.ChannelFull); ok && cf != nil {
			conv.Description = cf.About
			if cf.ParticipantsCount > 0 {
				conv.MemberCount = cf.ParticipantsCount
			}
			conv.OnlineCount = cf.OnlineCount
			conv.PinnedMsgID = int64(cf.PinnedMsgID)
			inv, hasInv := cf.GetExportedInvite()
			conv.InviteLink = extractExportedInviteLink(inv, hasInv)

			out.OnlineCount = cf.OnlineCount
			out.PinnedMsgID = int64(cf.PinnedMsgID)
			out.InviteLink = conv.InviteLink
			out.CanViewMembers = cf.CanViewParticipants && !cf.ParticipantsHidden
			out.HasNotify, out.Muted, out.MuteUntil = extractNotifyMute(cf.NotifySettings, now)
			if out.HasNotify {
				conv.Muted = out.Muted
				conv.MuteUntil = out.MuteUntil
			}

			if cf.LinkedChatID > 0 {
				if linkedPeer, lErr := tgid.FromChannel(cf.LinkedChatID); lErr == nil {
					conv.LinkedDiscussionSessionID = linkedPeer.SessionID()
					out.LinkedDiscussionSessionID = linkedPeer.SessionID()
				}
				if linkedCh := ents.Channels[cf.LinkedChatID]; linkedCh != nil {
					out.LinkedDiscussionTitle = linkedCh.Title
					linkedCanonical, _ := mapper.ExtractUsernames(linkedCh.Username, linkedCh.Usernames)
					out.LinkedDiscussionUsername = linkedCanonical
				}
			}
		}

		out.Conversation = &conv
		return out, nil

	case tgid.KindChat:
		res, err := api.MessagesGetFullChat(WithInteractive(ctx), peer.PlainID)
		if err != nil {
			return PeerProfileResult{}, err
		}
		ents := entitiesFromUsersAndChats(res.Users, res.Chats)
		e.cacheEntities(ctx, ents)

		sid := peer.SessionID()
		conv := store.ConversationRecord{
			SessionID:       sid,
			ChatType:        contract.ChatTypeGroup,
			TGID:            peer.PlainID,
			CanPost:         true,
			ProfileSyncedAt: now.UnixMilli(),
			UpdatedAt:       now.UnixMilli(),
		}
		out := PeerProfileResult{
			CanPost: true,
		}

		if chat := ents.Chats[peer.PlainID]; chat != nil {
			conv.Title = chat.Title
			conv.MemberCount = chat.ParticipantsCount
			if ref := e.registerChatAvatar(ctx, sid, chat.Photo); ref != "" {
				conv.AvatarFileID = ref
			}
			if chat.Left {
				out.ConversationMembership = contract.MembershipLeft
			} else {
				out.ConversationMembership = contract.MembershipJoined
			}
			conv.CanPost = !chat.Left && !chat.Deactivated && !chat.DefaultBannedRights.SendMessages
			conv.CanPinMessages = chatCanPinMessages(chat)
			conv.CanDeleteMessages = chatCanDeleteMessages(chat)
			out.CanPost = conv.CanPost
			out.CanPinMessages = conv.CanPinMessages
			out.CanDeleteMessages = conv.CanDeleteMessages
			out.CanViewMembers = !chat.Left && !chat.Deactivated
			out.CanInviteUsers = chat.Creator || chat.AdminRights.InviteUsers ||
				(!chat.Left && !chat.Deactivated && !chat.DefaultBannedRights.InviteUsers)
		}

		if cf, ok := res.FullChat.(*tg.ChatFull); ok && cf != nil {
			conv.Description = cf.About
			conv.PinnedMsgID = int64(cf.PinnedMsgID)
			inv, hasInv := cf.GetExportedInvite()
			conv.InviteLink = extractExportedInviteLink(inv, hasInv)

			out.PinnedMsgID = int64(cf.PinnedMsgID)
			out.InviteLink = conv.InviteLink
			out.HasNotify, out.Muted, out.MuteUntil = extractNotifyMute(cf.NotifySettings, now)
			if out.HasNotify {
				conv.Muted = out.Muted
				conv.MuteUntil = out.MuteUntil
			}
			if parts, ok := cf.Participants.(*tg.ChatParticipants); ok && len(parts.Participants) > 0 {
				if conv.MemberCount == 0 {
					conv.MemberCount = len(parts.Participants)
				}
			} else if _, forbidden := cf.Participants.(*tg.ChatParticipantsForbidden); forbidden {
				out.CanViewMembers = false
			}
		}

		out.Conversation = &conv
		return out, nil

	default:
		return PeerProfileResult{}, fmt.Errorf("mtproto: unsupported peer kind %v", peer.Kind)
	}
}

// FetchGroupMembersPage fetches paginated, filtered group/supergroup/channel members (SPEC v2 §4.2).
func (e *Engine) FetchGroupMembersPage(ctx context.Context, peer tgid.Peer, filter, query string, offset, limit int) (GroupMembersPageResult, error) {
	api, _, err := e.api()
	if err != nil {
		return GroupMembersPageResult{}, err
	}
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	self := e.Self()
	var selfID int64
	if self != nil {
		selfID = self.ID
	}

	buildMemberItem := func(uid int64, role, customTitle string, usersByID map[int64]store.UserRecord, presences map[string]contract.UserPresence) contract.GroupMemberItem {
		uidStr := strconv.FormatInt(uid, 10)
		item := contract.GroupMemberItem{
			UserID:      uidStr,
			Name:        uidStr,
			Role:        role,
			CustomTitle: customTitle,
			IsSelf:      selfID > 0 && uid == selfID,
		}
		if rec, ok := usersByID[uid]; ok {
			item.Name = mapper.UserDisplayName(rec)
			item.Username = rec.Username
			item.Usernames = rec.Usernames
			item.AvatarURL = rec.AvatarFileID
			item.IsBot = rec.IsBot
		}
		if p, ok := presences[uidStr]; ok {
			pCopy := p
			item.Presence = &pCopy
		}
		return item
	}

	switch peer.Kind {
	case tgid.KindChannel:
		var accessHash int64
		if e.opts.Store != nil {
			hash, _, lookupErr := e.opts.Store.LookupPeerAccessHash(ctx, "channel", peer.PlainID)
			if lookupErr != nil {
				return GroupMembersPageResult{}, lookupErr
			}
			accessHash = hash
		}
		inCh := &tg.InputChannel{ChannelID: peer.PlainID, AccessHash: accessHash}

		var tgFilter tg.ChannelParticipantsFilterClass
		switch filter {
		case "admins":
			tgFilter = &tg.ChannelParticipantsAdmins{}
		case "bots":
			tgFilter = &tg.ChannelParticipantsBots{}
		case "search":
			tgFilter = &tg.ChannelParticipantsSearch{Q: query}
		default:
			tgFilter = &tg.ChannelParticipantsRecent{}
		}

		res, err := api.ChannelsGetParticipants(WithInteractive(ctx), &tg.ChannelsGetParticipantsRequest{
			Channel: inCh,
			Filter:  tgFilter,
			Offset:  offset,
			Limit:   limit,
		})
		if err != nil {
			msg := err.Error()
			if strings.Contains(msg, "CHAT_ADMIN_REQUIRED") || strings.Contains(msg, "PARTICIPANTS_HIDDEN") {
				return GroupMembersPageResult{
					Members: []contract.GroupMemberItem{},
					Hidden:  true,
				}, nil
			}
			return GroupMembersPageResult{}, err
		}
		cp, ok := res.(*tg.ChannelsChannelParticipants)
		if !ok {
			return GroupMembersPageResult{Members: []contract.GroupMemberItem{}}, nil
		}

		ents := entitiesFromUsersAndChats(cp.Users, cp.Chats)
		e.cacheEntities(ctx, ents)

		usersByID := make(map[int64]store.UserRecord, len(ents.Users))
		outUsers := make([]store.UserRecord, 0, len(ents.Users))
		presences := make(map[string]contract.UserPresence, len(ents.Users))
		for uid, usr := range ents.Users {
			rec := mapper.MapTGUser(usr)
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			usersByID[uid] = rec
			outUsers = append(outUsers, rec)
			if usr.Bot {
				presences[strconv.FormatInt(uid, 10)] = contract.UserPresence{Kind: "bot"}
			} else if !usr.Min && usr.Status != nil {
				presences[strconv.FormatInt(uid, 10)] = MapTGUserStatus(usr.Status, false)
			}
		}

		members := make([]contract.GroupMemberItem, 0, len(cp.Participants))
		for _, p := range cp.Participants {
			var uid int64
			role := "member"
			customTitle := ""
			switch v := p.(type) {
			case *tg.ChannelParticipant:
				uid = v.UserID
			case *tg.ChannelParticipantSelf:
				uid = v.UserID
			case *tg.ChannelParticipantAdmin:
				uid = v.UserID
				role = "admin"
				customTitle = v.Rank
			case *tg.ChannelParticipantCreator:
				uid = v.UserID
				role = "owner"
				customTitle = v.Rank
			}
			if uid > 0 {
				members = append(members, buildMemberItem(uid, role, customTitle, usersByID, presences))
			}
		}
		nextOffset := offset + len(members)
		hasMore := false
		if len(members) > 0 {
			if cp.Count > 0 {
				hasMore = nextOffset < cp.Count
			} else {
				hasMore = len(members) >= limit
			}
		}
		totalCount := cp.Count
		if totalCount < len(members) {
			totalCount = len(members)
		}
		return GroupMembersPageResult{
			Members:    members,
			Users:      outUsers,
			Presences:  presences,
			TotalCount: totalCount,
			HasMore:    hasMore,
			NextOffset: nextOffset,
		}, nil

	case tgid.KindChat:
		full, err := api.MessagesGetFullChat(WithInteractive(ctx), peer.PlainID)
		if err != nil {
			msg := err.Error()
			if strings.Contains(msg, "CHAT_ADMIN_REQUIRED") {
				return GroupMembersPageResult{
					Members: []contract.GroupMemberItem{},
					Hidden:  true,
				}, nil
			}
			return GroupMembersPageResult{}, err
		}
		ents := entitiesFromUsersAndChats(full.Users, full.Chats)
		e.cacheEntities(ctx, ents)

		usersByID := make(map[int64]store.UserRecord, len(ents.Users))
		outUsers := make([]store.UserRecord, 0, len(ents.Users))
		presences := make(map[string]contract.UserPresence, len(ents.Users))
		for uid, usr := range ents.Users {
			rec := mapper.MapTGUser(usr)
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			usersByID[uid] = rec
			outUsers = append(outUsers, rec)
			if usr.Bot {
				presences[strconv.FormatInt(uid, 10)] = contract.UserPresence{Kind: "bot"}
			} else if !usr.Min && usr.Status != nil {
				presences[strconv.FormatInt(uid, 10)] = MapTGUserStatus(usr.Status, false)
			}
		}

		cf, ok := full.FullChat.(*tg.ChatFull)
		if !ok || cf == nil {
			return GroupMembersPageResult{Members: []contract.GroupMemberItem{}}, nil
		}
		if _, forbidden := cf.Participants.(*tg.ChatParticipantsForbidden); forbidden {
			return GroupMembersPageResult{
				Members: []contract.GroupMemberItem{},
				Hidden:  true,
			}, nil
		}
		parts, ok := cf.Participants.(*tg.ChatParticipants)
		if !ok || parts == nil {
			return GroupMembersPageResult{Members: []contract.GroupMemberItem{}}, nil
		}

		qLower := strings.ToLower(strings.TrimSpace(query))
		filtered := make([]contract.GroupMemberItem, 0, len(parts.Participants))
		for _, p := range parts.Participants {
			var uid int64
			role := "member"
			switch v := p.(type) {
			case *tg.ChatParticipant:
				uid = v.UserID
			case *tg.ChatParticipantAdmin:
				uid = v.UserID
				role = "admin"
			case *tg.ChatParticipantCreator:
				uid = v.UserID
				role = "owner"
			}
			if uid <= 0 {
				continue
			}
			item := buildMemberItem(uid, role, "", usersByID, presences)
			switch filter {
			case "admins":
				if item.Role != "owner" && item.Role != "admin" {
					continue
				}
			case "bots":
				if !item.IsBot {
					continue
				}
			case "search":
				if qLower != "" && !matchesMemberQuery(item, qLower) {
					continue
				}
			}
			filtered = append(filtered, item)
		}

		totalCount := len(filtered)
		if offset >= totalCount {
			return GroupMembersPageResult{
				Members:    []contract.GroupMemberItem{},
				Users:      outUsers,
				Presences:  presences,
				TotalCount: totalCount,
				HasMore:    false,
				NextOffset: offset,
			}, nil
		}
		end := offset + limit
		if end > totalCount {
			end = totalCount
		}
		page := filtered[offset:end]
		return GroupMembersPageResult{
			Members:    page,
			Users:      outUsers,
			Presences:  presences,
			TotalCount: totalCount,
			HasMore:    end < totalCount,
			NextOffset: end,
		}, nil

	default:
		return GroupMembersPageResult{}, fmt.Errorf("mtproto: FetchGroupMembersPage requires chat or channel peer")
	}
}

func matchesMemberQuery(item contract.GroupMemberItem, qLower string) bool {
	if strings.Contains(strings.ToLower(item.Name), qLower) ||
		strings.Contains(strings.ToLower(item.Username), qLower) ||
		strings.Contains(strings.ToLower(item.UserID), qLower) {
		return true
	}
	for _, un := range item.Usernames {
		if strings.Contains(strings.ToLower(un), qLower) {
			return true
		}
	}
	return false
}

// FetchCommonChats fetches groups in common with a user via messages.getCommonChats (SPEC v2 §4.2).
// Caches peer_access_hashes and avatars only; does NOT insert non-joined conversations as joined.
func (e *Engine) FetchCommonChats(ctx context.Context, userID int64, maxID int64, limit int) (CommonChatsResult, error) {
	api, _, err := e.api()
	if err != nil {
		return CommonChatsResult{}, err
	}
	if limit <= 0 {
		limit = 50
	}
	var accessHash int64
	if e.opts.Store != nil {
		hash, _, lookupErr := e.opts.Store.LookupPeerAccessHash(ctx, "user", userID)
		if lookupErr != nil {
			return CommonChatsResult{}, lookupErr
		}
		accessHash = hash
	}

	res, err := api.MessagesGetCommonChats(WithInteractive(ctx), &tg.MessagesGetCommonChatsRequest{
		UserID: &tg.InputUser{UserID: userID, AccessHash: accessHash},
		MaxID:  maxID,
		Limit:  limit,
	})
	if err != nil {
		return CommonChatsResult{}, err
	}

	var (
		rawChats []tg.ChatClass
		isSlice  bool
		sliceCnt int
	)
	switch v := res.(type) {
	case *tg.MessagesChats:
		rawChats = v.Chats
	case *tg.MessagesChatsSlice:
		rawChats = v.Chats
		isSlice = true
		sliceCnt = v.Count
	}

	ents := entitiesFromUsersAndChats(nil, rawChats)
	e.cacheEntities(ctx, ents)

	groups := make([]contract.CommonGroupItem, 0, len(rawChats))
	var lastChatID int64
	for _, cc := range rawChats {
		switch c := cc.(type) {
		case *tg.Chat:
			if c == nil {
				continue
			}
			peer, pErr := tgid.FromChat(c.ID)
			if pErr != nil {
				continue
			}
			sid := peer.SessionID()
			avatar := e.registerChatAvatar(ctx, sid, c.Photo)
			groups = append(groups, contract.CommonGroupItem{
				SessionID:   sid,
				ChatType:    contract.ChatTypeGroup,
				Title:       c.Title,
				AvatarURL:   avatar,
				MemberCount: c.ParticipantsCount,
			})
			lastChatID = c.ID
		case *tg.Channel:
			if c == nil {
				continue
			}
			peer, pErr := tgid.FromChannel(c.ID)
			if pErr != nil {
				continue
			}
			sid := peer.SessionID()
			canonical, _ := mapper.ExtractUsernames(c.Username, c.Usernames)
			avatar := e.registerChatAvatar(ctx, sid, c.Photo)
			chatType := contract.ChatTypeSupergroup
			if c.Broadcast && !c.Megagroup {
				chatType = contract.ChatTypeChannel
			}
			groups = append(groups, contract.CommonGroupItem{
				SessionID:   sid,
				ChatType:    chatType,
				Title:       c.Title,
				Username:    canonical,
				AvatarURL:   avatar,
				MemberCount: c.ParticipantsCount,
			})
			lastChatID = c.ID
		}
	}

	hasMore := false
	if isSlice && len(groups) > 0 && len(groups) >= limit {
		if maxID > 0 || sliceCnt > len(groups) {
			hasMore = true
		}
	}
	return CommonChatsResult{
		Groups:    groups,
		HasMore:   hasMore,
		NextMaxID: lastChatID,
	}, nil
}

// FetchOnlineCount fetches the current online user count for a supergroup/channel via messages.getOnlines.
// Telegram's messages.getOnlines only supports InputPeerChannel, not basic group InputPeerChat.
func (e *Engine) FetchOnlineCount(ctx context.Context, peer tgid.Peer) (int, error) {
	if peer.Kind != tgid.KindChannel {
		return 0, nil
	}
	api, _, err := e.api()
	if err != nil {
		return 0, err
	}
	inPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return 0, err
	}
	res, err := api.MessagesGetOnlines(WithInteractive(ctx), inPeer)
	if err != nil {
		return 0, err
	}
	return res.Onlines, nil
}

// FetchBoostsStatus fetches read-only boost status for a supergroup or broadcast channel via premium.getBoostsStatus.
func (e *Engine) FetchBoostsStatus(ctx context.Context, peer tgid.Peer) (BoostsStatusResult, error) {
	if peer.Kind != tgid.KindChannel {
		return BoostsStatusResult{}, fmt.Errorf("mtproto: FetchBoostsStatus requires supergroup or channel peer")
	}
	api, _, err := e.api()
	if err != nil {
		return BoostsStatusResult{}, err
	}
	inPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return BoostsStatusResult{}, err
	}
	res, err := api.PremiumGetBoostsStatus(WithInteractive(ctx), inPeer)
	if err != nil {
		return BoostsStatusResult{}, err
	}
	myBoostCount := len(res.MyBoostSlots)
	if myBoostCount == 0 && res.MyBoost {
		myBoostCount = 1
	}
	return BoostsStatusResult{
		Level:              res.Level,
		CurrentLevelBoosts: res.CurrentLevelBoosts,
		Boosts:             res.Boosts,
		NextLevelBoosts:    res.NextLevelBoosts,
		MyBoostCount:       myBoostCount,
		BoostURL:           res.BoostURL,
	}, nil
}

// FetchPinnedMessages fetches pinned messages for a session (or forum topic via TopMsgID)
// using messages.search + InputMessagesFilterPinned without mutating main timeline coverage (SPEC v2 §4.2).
// When isForum && subsessionID == "" (General / main timeline in a Forum supergroup), paginates forward across
// full-chat pinned pages whenever other-topic pins are filtered out so General pins beyond page 1 are
// never missed and totalCount never counts other-topic pins (M4). For non-forum channels/supergroups,
// basic groups, DMs, and explicit forum topics, stops after page 1 and uses rawTotal for exact totalCount.
func (e *Engine) FetchPinnedMessages(ctx context.Context, peer tgid.Peer, subsessionID string, isForum bool, limit int) (PinnedMessagesResult, error) {
	api, _, err := e.api()
	if err != nil {
		return PinnedMessagesResult{}, err
	}
	if limit <= 0 {
		limit = 20
	}
	inPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return PinnedMessagesResult{}, err
	}

	var topMsgID int
	if subsessionID != "" {
		if tid, _, pErr := tgid.ParseTopicSubsessionID(subsessionID); pErr == nil && tid > 1 {
			topMsgID = tid
		}
	}

	self := e.Self()
	var selfID int64
	var selfUsername string
	if self != nil {
		selfID = self.ID
		selfUsername = self.Username
	}

	const maxGeneralPinPages = 10
	pageSize := limit
	maxPages := 1
	isForumGeneral := isForum && subsessionID == ""
	if isForumGeneral {
		if pageSize < 50 {
			pageSize = 50
		}
		if pageSize > 100 {
			pageSize = 100
		}
		maxPages = maxGeneralPinPages
	}

	items := make([]contract.PinnedMessageSummary, 0, limit)
	usersByID := make(map[string]store.UserRecord)
	seenMsgIDs := make(map[int]struct{})
	var (
		offsetID        int
		rawTotal        int
		scannedRawTotal int
		exhausted       bool
	)

	for page := 0; page < maxPages; page++ {
		req := &tg.MessagesSearchRequest{
			Peer:     inPeer,
			Filter:   &tg.InputMessagesFilterPinned{},
			OffsetID: offsetID,
			Limit:    pageSize,
		}
		if topMsgID > 0 {
			req.SetTopMsgID(topMsgID)
		}

		res, err := api.MessagesSearch(WithInteractive(ctx), req)
		if err != nil {
			return PinnedMessagesResult{}, err
		}

		var (
			rawMsgs  []tg.MessageClass
			rawUsers []tg.UserClass
			rawChats []tg.ChatClass
			isExact  bool
			pageCnt  int
		)
		switch v := res.(type) {
		case *tg.MessagesMessages:
			rawMsgs, rawUsers, rawChats, pageCnt, isExact = v.Messages, v.Users, v.Chats, len(v.Messages), true
		case *tg.MessagesMessagesSlice:
			rawMsgs, rawUsers, rawChats, pageCnt = v.Messages, v.Users, v.Chats, v.Count
		case *tg.MessagesChannelMessages:
			rawMsgs, rawUsers, rawChats, pageCnt = v.Messages, v.Users, v.Chats, v.Count
		}
		if pageCnt > rawTotal {
			rawTotal = pageCnt
		}

		ents := entitiesFromUsersAndChats(rawUsers, rawChats)
		e.cacheEntities(ctx, ents)

		for _, usr := range ents.Users {
			rec := mapper.MapTGUser(usr)
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			usersByID[rec.UserID] = rec
		}

		if len(rawMsgs) == 0 {
			exhausted = true
			break
		}

		minRawID := 0
		newRawOnPage := 0
		for _, m := range rawMsgs {
			rawID := 0
			switch mv := m.(type) {
			case *tg.Message:
				rawID = mv.ID
			case *tg.MessageService:
				rawID = mv.ID
			case *tg.MessageEmpty:
				rawID = mv.ID
			}
			if rawID > 0 {
				if minRawID == 0 || rawID < minRawID {
					minRawID = rawID
				}
				if _, dup := seenMsgIDs[rawID]; dup {
					continue
				}
				seenMsgIDs[rawID] = struct{}{}
				newRawOnPage++
				scannedRawTotal++
			}

			var mediaReg mapper.MediaRegistrar
			if e.opts.Media != nil {
				mediaReg = e.opts.Media
			}
			mm, mErr := mapper.MapTGMessage(ctx, m, ents, selfID, selfUsername, mediaReg)
			if mErr != nil || mm == nil {
				continue
			}
			rec := mm.Message
			subID := rec.SubsessionID
			// M4: Enforce strict subsession isolation so General ("") never mixes pins from other Forum topics.
			if subsessionID == "" {
				if subID != "" {
					continue
				}
			} else {
				if subID == "" {
					subID = subsessionID
				} else if subID != subsessionID {
					continue
				}
			}
			senderName := rec.SenderName
			senderUsername := ""
			if sp, parseErr := tgid.ParseSessionID(rec.SenderID); parseErr == nil {
				switch sp.Kind {
				case tgid.KindUser:
					if usr, ok := ents.Users[sp.PlainID]; ok && usr != nil {
						canonical, _ := mapper.ExtractUsernames(usr.Username, usr.Usernames)
						senderUsername = canonical
						if isAllDigits(senderName) {
							senderName = mapper.UserDisplayName(mapper.MapTGUser(usr))
						}
					}
				case tgid.KindChannel:
					if ch, ok := ents.Channels[sp.PlainID]; ok && ch != nil {
						canonical, _ := mapper.ExtractUsernames(ch.Username, ch.Usernames)
						senderUsername = canonical
						if isAllDigits(senderName) && ch.Title != "" {
							senderName = ch.Title
						}
					} else if e.opts.Store != nil {
						if conv, ok, _ := e.opts.Store.GetConversation(ctx, rec.SenderID); ok {
							senderUsername = conv.Username
							if isAllDigits(senderName) && conv.Title != "" {
								senderName = conv.Title
							}
						}
					}
				case tgid.KindChat:
					if c, ok := ents.Chats[sp.PlainID]; ok && c != nil {
						if isAllDigits(senderName) && c.Title != "" {
							senderName = c.Title
						}
					} else if e.opts.Store != nil {
						if conv, ok, _ := e.opts.Store.GetConversation(ctx, rec.SenderID); ok {
							if isAllDigits(senderName) && conv.Title != "" {
								senderName = conv.Title
							}
						}
					}
				}
			}
			mediaType := ""
			if rec.MsgType != "" && rec.MsgType != model.MessageTypeText && rec.MsgType != model.MessageTypeOther {
				mediaType = rec.MsgType
			}
			snippet := truncatePinnedSnippet(rec.Content, 160)
			var ts string
			if rec.TimestampMS > 0 {
				ts = time.UnixMilli(rec.TimestampMS).UTC().Format(time.RFC3339)
			}
			items = append(items, contract.PinnedMessageSummary{
				MessageID:      strconv.FormatInt(rec.MsgID, 10),
				SubsessionID:   subID,
				SenderName:     senderName,
				SenderUsername: senderUsername,
				MediaType:      mediaType,
				Snippet:        snippet,
				Time:           ts,
			})
		}

		if isExact || newRawOnPage == 0 || minRawID == 0 || (offsetID > 0 && minRawID >= offsetID) {
			exhausted = true
			break
		}
		if len(rawMsgs) < pageSize && (rawTotal == 0 || scannedRawTotal >= rawTotal) {
			exhausted = true
			break
		}
		// Only continue multi-page pagination for Forum General ("") where Telegram returns pins
		// across all topics and we must filter out other-topic pins. Non-forum channels/supergroups,
		// basic groups, DMs, and explicit forum topics (subsessionID != "") are exact on page 1 via rawTotal.
		if !isForumGeneral {
			break
		}
		offsetID = minRawID
	}

	outUsers := make([]store.UserRecord, 0, len(usersByID))
	for _, rec := range usersByID {
		outUsers = append(outUsers, rec)
	}

	var total int
	switch {
	case exhausted:
		// Exhausted every pinned message in the session/topic: len(items) is exact.
		total = len(items)
	case isForumGeneral:
		// Hit page cap on Forum General without exhausting: never inflate with unverified other-topic pins.
		total = len(items)
	default:
		total = rawTotal
		if total < len(items) {
			total = len(items)
		}
	}
	if len(items) > limit {
		items = items[:limit]
	}

	return PinnedMessagesResult{
		Items:      items,
		TotalCount: total,
		Users:      outUsers,
	}, nil
}

func isAllDigits(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	for i, r := range s {
		if i == 0 && r == '-' {
			continue
		}
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func truncatePinnedSnippet(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}
