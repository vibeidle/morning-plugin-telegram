package mapper

import (
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/gotd/td/telegram/thumbnail"
	"github.com/gotd/td/tg"
	"github.com/vibeidle/morning/pkg/channel/content"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// PollPayload aliases contract.MessagePoll for MTProto vote & poll-update mapping.
type PollPayload = contract.MessagePoll

// MapTGPoll builds or merges a contract.MessagePoll from a Telegram *tg.Poll (optional)
// and tg.PollResults. When results.Min is true, existing Chosen flags are preserved.
func MapTGPoll(poll *tg.Poll, results tg.PollResults, existing *PollPayload) *PollPayload {
	if poll == nil && existing == nil {
		return nil
	}
	votersByOpt := make(map[string]tg.PollAnswerVoters, len(results.Results))
	var correctIDs []string
	for _, r := range results.Results {
		key := string(r.Option)
		votersByOpt[key] = r
		if r.Correct {
			correctIDs = append(correctIDs, key)
		}
	}

	existingChosen := make(map[string]bool)
	if existing != nil {
		for _, opt := range existing.Options {
			if opt.Chosen {
				existingChosen[opt.OptionID] = true
			}
		}
	}

	var out PollPayload
	if poll != nil {
		out = PollPayload{
			PollID:           strconv.FormatInt(poll.ID, 10),
			Question:         poll.Question.Text,
			Closed:           poll.Closed,
			PublicVoters:     poll.PublicVoters,
			MultipleChoice:   poll.MultipleChoice,
			Quiz:             poll.Quiz,
			RevotingDisabled: poll.RevotingDisabled,
			CorrectOptionIDs: []string{},
			Options:          make([]contract.MessagePollOption, 0, len(poll.Answers)),
		}
		if existing != nil {
			out.TotalVoters = existing.TotalVoters
			out.Solution = existing.Solution
			if len(existing.CorrectOptionIDs) > 0 {
				out.CorrectOptionIDs = append([]string(nil), existing.CorrectOptionIDs...)
			}
		}
		if tv, ok := results.GetTotalVoters(); ok {
			out.TotalVoters = tv
		} else if poll != nil && results.TotalVoters > 0 {
			out.TotalVoters = results.TotalVoters
		}
		if sol, ok := results.GetSolution(); ok {
			out.Solution = sol
		} else if results.Solution != "" {
			out.Solution = results.Solution
		}
		if len(correctIDs) > 0 {
			out.CorrectOptionIDs = correctIDs
		}
		for _, ansClass := range poll.Answers {
			ans, ok := ansClass.(*tg.PollAnswer)
			if !ok {
				continue
			}
			optID := string(ans.Option)
			vr, hasVR := votersByOpt[optID]
			chosen := vr.Chosen
			if results.Min {
				chosen = existingChosen[optID]
			}
			voterCount := 0
			if hasVR {
				voterCount = vr.Voters
			}
			out.Options = append(out.Options, contract.MessagePollOption{
				OptionID:   optID,
				Text:       ans.Text.Text,
				VoterCount: voterCount,
				Chosen:     chosen,
			})
		}
		return &out
	}

	// poll == nil: merge results onto existing poll snapshot.
	out = *existing
	out.Options = make([]contract.MessagePollOption, len(existing.Options))
	copy(out.Options, existing.Options)
	if existing.CorrectOptionIDs != nil {
		out.CorrectOptionIDs = append([]string(nil), existing.CorrectOptionIDs...)
	} else {
		out.CorrectOptionIDs = []string{}
	}
	if tv, ok := results.GetTotalVoters(); ok {
		out.TotalVoters = tv
	} else if results.TotalVoters > 0 || (len(results.Results) > 0 && !results.Min) {
		out.TotalVoters = results.TotalVoters
	}
	if sol, ok := results.GetSolution(); ok {
		out.Solution = sol
	} else if results.Solution != "" {
		out.Solution = results.Solution
	}
	if len(correctIDs) > 0 {
		out.CorrectOptionIDs = correctIDs
	}
	hasResultsSlice := len(results.Results) > 0 || !results.Min
	if hasResultsSlice {
		for i := range out.Options {
			optID := out.Options[i].OptionID
			vr, hasVR := votersByOpt[optID]
			if hasVR {
				out.Options[i].VoterCount = vr.Voters
				if !results.Min {
					out.Options[i].Chosen = vr.Chosen
				}
			} else if !results.Min {
				out.Options[i].VoterCount = 0
				out.Options[i].Chosen = false
			}
		}
	}
	return &out
}

// ExtractUsernames collects primary and active extra Fragment/Telegram usernames,
// deduplicating case-insensitively while preserving original casing (SPEC v2 §3.1).
// canonical is all[0] when non-empty.
func ExtractUsernames(primary string, extra []tg.Username) (canonical string, all []string) {
	seen := make(map[string]struct{}, 1+len(extra))
	add := func(raw string) {
		u := strings.TrimPrefix(strings.TrimSpace(raw), "@")
		if u == "" {
			return
		}
		low := strings.ToLower(u)
		if _, dup := seen[low]; dup {
			return
		}
		seen[low] = struct{}{}
		all = append(all, u)
	}
	add(primary)
	for _, item := range extra {
		if item.Active && item.Username != "" {
			add(item.Username)
		}
	}
	if len(all) > 0 {
		canonical = all[0]
	}
	return canonical, all
}

// MaskPhone masks the middle digits of a phone number (e.g. "+8613800131234" -> "+86***1234").
func MaskPhone(phone string) string {
	p := strings.TrimSpace(phone)
	if p == "" {
		return ""
	}
	if !strings.HasPrefix(p, "+") {
		p = "+" + p
	}
	runes := []rune(p)
	if len(runes) <= 5 {
		return p
	}
	prefixLen := 3
	if len(runes) < 8 {
		prefixLen = 2
	}
	suffixLen := 4
	if len(runes)-prefixLen < suffixLen {
		suffixLen = 2
	}
	return string(runes[:prefixLen]) + "***" + string(runes[len(runes)-suffixLen:])
}

// UserDisplayName builds a human-readable display name for a stored user.
func UserDisplayName(u store.UserRecord) string {
	name := strings.TrimSpace(strings.TrimSpace(u.FirstName) + " " + strings.TrimSpace(u.LastName))
	if name != "" {
		return name
	}
	if u.Username != "" {
		return "@" + u.Username
	}
	if u.IsDeleted {
		return "Deleted Account"
	}
	return u.UserID
}

// UserToModelContact converts a store.UserRecord into a morning model.Contact.
func UserToModelContact(u store.UserRecord) model.Contact {
	displayName := UserDisplayName(u)
	phones := []string{}
	if u.Phone != "" {
		phones = append(phones, u.Phone)
	}
	tgMeta := map[string]any{
		"username":        u.Username,
		"isBot":           u.IsBot,
		"isMutualContact": u.IsMutualContact,
		"isDeleted":       u.IsDeleted,
	}
	if len(u.Usernames) > 0 {
		tgMeta["usernames"] = u.Usernames
	}
	payloadRaw, _ := json.Marshal(map[string]any{
		"telegram": tgMeta,
	})
	return model.Contact{
		ID:          u.UserID,
		DisplayName: displayName,
		SortName:    strings.ToLower(displayName),
		Name:        displayName,
		AvatarURL:   u.AvatarFileID,
		Phones:      phones,
		Emails:      []string{},
		Signature:   u.Bio,
		IsContact:   u.IsContact,
		Labels:      []string{},
		Payload:     jsontext.Value(payloadRaw),
	}
}

// GroupToModelGroup converts a store.ConversationRecord and optional complete member list
// into a morning model.Group, strictly enforcing SPEC §4.2 M7 member completeness gating:
// Members is only populated when !conv.MembersPartial && len(members) == conv.MemberCount;
// otherwise Members is omitted and payload.telegram.membersPartial is true.
func GroupToModelGroup(conv store.ConversationRecord, members []store.GroupMemberRecord, usersByID map[string]store.UserRecord) model.Group {
	membersComplete := !conv.MembersPartial && conv.MemberCount > 0 && len(members) == conv.MemberCount
	var modelMembers []model.GroupMember
	if membersComplete {
		modelMembers = make([]model.GroupMember, 0, len(members))
		for _, m := range members {
			name := m.UserID
			if u, ok := usersByID[m.UserID]; ok {
				name = UserDisplayName(u)
			}
			mPayload, _ := json.Marshal(map[string]any{
				"telegram": map[string]any{
					"role":        m.Role,
					"customTitle": m.CustomTitle,
				},
			})
			modelMembers = append(modelMembers, model.GroupMember{
				ContactID:   m.UserID,
				DisplayName: name,
				SortName:    strings.ToLower(name),
				Name:        name,
				NickName:    m.CustomTitle,
				Payload:     jsontext.Value(mPayload),
			})
		}
	}

	// M12: When MembersPartial is explicitly true (even if MemberCount is unknown/0),
	// keep Members empty and membersPartial=true.
	effectivePartial := conv.MembersPartial || (!membersComplete && conv.MemberCount > 0)
	grpMeta := map[string]any{
		"chatType":                  conv.ChatType,
		"username":                  conv.Username,
		"memberCount":               conv.MemberCount,
		"membersPartial":            effectivePartial,
		"canPost":                   conv.CanPost,
		"isForum":                   conv.IsForum,
		"linkedDiscussionSessionID": conv.LinkedDiscussionSessionID,
	}
	if len(conv.Usernames) > 0 {
		grpMeta["usernames"] = conv.Usernames
	}
	payloadRaw, _ := json.Marshal(map[string]any{
		"telegram": grpMeta,
	})

	title := conv.Title
	if title == "" {
		title = conv.SessionID
	}
	return model.Group{
		ID:           conv.SessionID,
		DisplayName:  title,
		SortName:     strings.ToLower(title),
		Name:         title,
		AvatarURL:    conv.AvatarFileID,
		Announcement: conv.Description,
		OwnerID:      conv.OwnerID,
		Members:      modelMembers,
		Payload:      jsontext.Value(payloadRaw),
	}
}

// MapTGUser converts a gotd *tg.User into a store.UserRecord.
func MapTGUser(u *tg.User) store.UserRecord {
	if u == nil {
		return store.UserRecord{}
	}
	canonical, all := ExtractUsernames(u.Username, u.Usernames)
	return store.UserRecord{
		UserID:          strconv.FormatInt(u.ID, 10),
		Min:             u.Min,
		IsBot:           u.Bot,
		IsContact:       u.Contact,
		IsMutualContact: u.MutualContact,
		IsDeleted:       u.Deleted,
		Username:        canonical,
		Usernames:       all,
		FirstName:       u.FirstName,
		LastName:        u.LastName,
		Phone:           u.Phone,
		BotChatHistory:  u.BotChatHistory,
		BotNoChats:      u.BotNochats,
		UpdatedAt:       time.Now().UnixMilli(),
	}
}

// MapTGForumTopic converts a gotd *tg.ForumTopic into a store.TopicRecord.
// General topic (id == 1) is mapped to the internal store key store.GeneralTopicSubsessionID ("topic:1")
// for independent read/unread tracking without leaking "topic:1" externally (SPEC v2.1 §2.3).
func MapTGForumTopic(sessionID string, ft *tg.ForumTopic) (store.TopicRecord, bool) {
	if ft == nil || ft.ID <= 0 {
		return store.TopicRecord{}, false
	}
	var subID string
	title := ft.Title
	if ft.ID == 1 {
		subID = store.GeneralTopicSubsessionID
		if strings.TrimSpace(title) == "" {
			title = "General"
		}
	} else {
		var err error
		subID, err = tgid.FormatTopicSubsessionID(ft.ID)
		if err != nil || subID == "" {
			return store.TopicRecord{}, false
		}
	}
	replyCount := ft.UnreadCount
	if ft.TopMessage > ft.ID && replyCount < 1 {
		replyCount = 1
	}
	return store.TopicRecord{
		SessionID:      sessionID,
		SubsessionID:   subID,
		AnchorMsgID:    int64(ft.ID),
		Title:          title,
		IconColor:      ft.IconColor,
		IconEmojiID:    ft.IconEmojiID,
		Closed:         ft.Closed,
		Pinned:         ft.Pinned,
		Hidden:         ft.Hidden,
		UnreadCount:    ft.UnreadCount,
		ReadInboxMaxID: int64(ft.ReadInboxMaxID),
		ReplyCount:     replyCount,
		LastReplyMsgID: int64(ft.TopMessage),
		CreatedAtMS:    int64(ft.Date) * 1000,
		UpdatedAt:      time.Now().UnixMilli(),
	}, true
}

// MapTGForumTopicWithTopMessage converts a gotd *tg.ForumTopic into a store.TopicRecord and
// associates the last message preview, sender name, and timestamp from messages.getForumTopics.Messages.
func MapTGForumTopicWithTopMessage(
	ctx context.Context,
	sessionID string,
	ft *tg.ForumTopic,
	topMsg tg.MessageClass,
	ents tg.Entities,
	selfID int64,
	selfUsername string,
) (store.TopicRecord, bool) {
	rec, ok := MapTGForumTopic(sessionID, ft)
	if !ok {
		return store.TopicRecord{}, false
	}
	if topMsg == nil {
		return rec, true
	}
	msgForMap := ensureTopicMessagePeer(topMsg, sessionID)
	if mm, err := MapTGMessage(ctx, msgForMap, ents, selfID, selfUsername, nil); err == nil && mm != nil {
		if mm.Message.TimestampMS > 0 {
			rec.LastReplyTimeMS = mm.Message.TimestampMS
		}
		if ft.TopMessage > ft.ID || ft.UnreadCount > 0 {
			rec.LastReplyPreview = mm.Conversation.LastMsgPreview
		}
	}
	return rec, true
}

func ensureTopicMessagePeer(msg tg.MessageClass, sessionID string) tg.MessageClass {
	peer, err := tgid.ParseSessionID(sessionID)
	if err != nil {
		return msg
	}
	var fallbackPeer tg.PeerClass
	switch peer.Kind {
	case tgid.KindChannel:
		fallbackPeer = &tg.PeerChannel{ChannelID: peer.PlainID}
	case tgid.KindChat:
		fallbackPeer = &tg.PeerChat{ChatID: peer.PlainID}
	case tgid.KindUser:
		fallbackPeer = &tg.PeerUser{UserID: peer.PlainID}
	default:
		return msg
	}
	switch m := msg.(type) {
	case *tg.Message:
		if m != nil && m.PeerID == nil {
			cp := *m
			cp.PeerID = fallbackPeer
			return &cp
		}
	case *tg.MessageService:
		if m != nil && m.PeerID == nil {
			cp := *m
			cp.PeerID = fallbackPeer
			return &cp
		}
	}
	return msg
}

// MapTGDialogFilter converts a gotd tg.DialogFilterClass into a store.FolderRecord.
func MapTGDialogFilter(df tg.DialogFilterClass, sortOrder int) (store.FolderRecord, bool) {
	now := time.Now().UnixMilli()
	switch f := df.(type) {
	case *tg.DialogFilter:
		flagsRaw, _ := json.Marshal(store.FolderFlags{
			Contacts:        f.Contacts,
			NonContacts:     f.NonContacts,
			Groups:          f.Groups,
			Broadcasts:      f.Broadcasts,
			Bots:            f.Bots,
			ExcludeMuted:    f.ExcludeMuted,
			ExcludeRead:     f.ExcludeRead,
			ExcludeArchived: f.ExcludeArchived,
		})
		return store.FolderRecord{
			FolderID:          f.ID,
			Title:             f.Title.Text,
			Emoticon:          f.Emoticon,
			Color:             f.Color,
			FlagsJSON:         string(flagsRaw),
			PinnedSessionIDs:  inputPeersToSessionIDs(f.PinnedPeers),
			IncludeSessionIDs: inputPeersToSessionIDs(f.IncludePeers),
			ExcludeSessionIDs: inputPeersToSessionIDs(f.ExcludePeers),
			SortOrder:         sortOrder,
			UpdatedAt:         now,
		}, true
	case *tg.DialogFilterChatlist:
		return store.FolderRecord{
			FolderID:          f.ID,
			Title:             f.Title.Text,
			Emoticon:          f.Emoticon,
			Color:             f.Color,
			FlagsJSON:         "{}",
			PinnedSessionIDs:  inputPeersToSessionIDs(f.PinnedPeers),
			IncludeSessionIDs: inputPeersToSessionIDs(f.IncludePeers),
			ExcludeSessionIDs: []string{},
			SortOrder:         sortOrder,
			UpdatedAt:         now,
		}, true
	default:
		return store.FolderRecord{}, false
	}
}

func inputPeersToSessionIDs(peers []tg.InputPeerClass) []string {
	out := make([]string, 0, len(peers))
	for _, p := range peers {
		switch v := p.(type) {
		case *tg.InputPeerUser:
			if peer, err := tgid.FromUser(v.UserID); err == nil {
				out = append(out, peer.SessionID())
			}
		case *tg.InputPeerChat:
			if peer, err := tgid.FromChat(v.ChatID); err == nil {
				out = append(out, peer.SessionID())
			}
		case *tg.InputPeerChannel:
			if peer, err := tgid.FromChannel(v.ChannelID); err == nil {
				out = append(out, peer.SessionID())
			}
		}
	}
	return out
}

// MapTGMessage converts a gotd tg.MessageClass (*tg.Message or *tg.MessageService) into
// store records strictly following SPEC §4.1-§4.4 and C4/N1/M2/M6 invariants.
func MapTGMessage(
	ctx context.Context,
	msgClass tg.MessageClass,
	ents tg.Entities,
	selfID int64,
	selfUsername string,
	mediaReg MediaRegistrar,
) (*MappedMessage, error) {
	switch m := msgClass.(type) {
	case *tg.Message:
		return mapTGStandardMessage(ctx, m, ents, selfID, selfUsername, mediaReg)
	case *tg.MessageService:
		return mapTGServiceMessage(m, ents, selfID)
	default:
		return nil, fmt.Errorf("mapper: unsupported tg.MessageClass %T", msgClass)
	}
}

func mapTGServiceMessage(m *tg.MessageService, ents tg.Entities, selfID int64) (*MappedMessage, error) {
	if m == nil {
		return nil, fmt.Errorf("mapper: nil tg.MessageService")
	}
	peer, chatType, convTitle, convUsername, convUsernames, isForum, err := resolveTGPeerInfo(m.PeerID, ents)
	if err != nil {
		return nil, err
	}
	sessionID := peer.SessionID()
	senderID, senderName, senderUsername, isSelf, senderUser := resolveTGSender(m.FromID, m.PeerID, m.Out, selfID, ents, convTitle)
	if m.FromID == nil && !(m.Out && selfID > 0) {
		var fallbackUID int64
		switch act := m.Action.(type) {
		case *tg.MessageActionChatAddUser:
			if len(act.Users) == 1 && act.Users[0] > 0 {
				fallbackUID = act.Users[0]
			}
		case *tg.MessageActionChatDeleteUser:
			if act.UserID > 0 {
				fallbackUID = act.UserID
			}
		}
		if fallbackUID > 0 {
			if u, ok := ents.Users[fallbackUID]; ok && u != nil {
				rec := MapTGUser(u)
				senderID = strconv.FormatInt(fallbackUID, 10)
				if name := UserDisplayName(rec); name != "" {
					senderName = name
				} else {
					senderName = senderID
				}
				senderUsername = rec.Username
				senderUser = &rec
				isSelf = m.Out || (selfID > 0 && fallbackUID == selfID)
			}
		}
	}

	contentText := "System message"
	var serviceAction *contract.TGServiceAction
	var topicEv *TopicEvent
	subsessionID := ""
	tsMS := int64(m.Date) * 1000

	switch act := m.Action.(type) {
	case *tg.MessageActionTopicCreate:
		title := act.Title
		color := act.IconColor
		emojiID := act.IconEmojiID
		trimmedTitle := strings.TrimSpace(title)
		if trimmedTitle != "" {
			contentText = fmt.Sprintf("created topic \"%s\"", title)
		} else {
			contentText = "created a new topic"
		}
		serviceAction = &contract.TGServiceAction{
			Kind:  "topic_create",
			Title: title,
		}
		if sub, subErr := tgid.FormatTopicSubsessionID(m.ID); subErr == nil && sub != "" {
			subsessionID = sub
			topicEv = &TopicEvent{
				SessionID:    sessionID,
				SubsessionID: sub,
				AnchorMsgID:  int64(m.ID),
				Title:        &title,
				IconColor:    &color,
				IconEmojiID:  &emojiID,
				CreatedAtMS:  tsMS,
			}
		}
	case *tg.MessageActionTopicEdit:
		contentText = "updated topic info"
		serviceAction = &contract.TGServiceAction{Kind: "topic_edit"}
		if title, has := act.GetTitle(); has && strings.TrimSpace(title) != "" {
			contentText = fmt.Sprintf("changed topic name to \"%s\"", title)
			serviceAction = &contract.TGServiceAction{Kind: "topic_edit_title", Title: title}
		} else if closed, has := act.GetClosed(); has {
			if closed {
				contentText = "closed the topic"
				serviceAction = &contract.TGServiceAction{Kind: "topic_closed"}
			} else {
				contentText = "reopened the topic"
				serviceAction = &contract.TGServiceAction{Kind: "topic_reopened"}
			}
		} else if hidden, has := act.GetHidden(); has {
			if hidden {
				contentText = "hid the General topic"
				serviceAction = &contract.TGServiceAction{Kind: "topic_hidden"}
			} else {
				contentText = "unhid the General topic"
				serviceAction = &contract.TGServiceAction{Kind: "topic_unhidden"}
			}
		}
		if hdr, ok := m.GetReplyTo(); ok {
			if rh, ok := hdr.(*tg.MessageReplyHeader); ok && rh.ForumTopic {
				topID := rh.ReplyToTopID
				if topID == 0 {
					topID = rh.ReplyToMsgID
				}
				if sub, subErr := tgid.FormatTopicSubsessionID(topID); subErr == nil && sub != "" {
					subsessionID = sub
					ev := &TopicEvent{
						SessionID:    sessionID,
						SubsessionID: sub,
						AnchorMsgID:  int64(topID),
						CreatedAtMS:  tsMS,
					}
					if title, has := act.GetTitle(); has {
						ev.Title = &title
					}
					if closed, has := act.GetClosed(); has {
						ev.Closed = &closed
					}
					if hidden, has := act.GetHidden(); has {
						ev.Hidden = &hidden
					}
					topicEv = ev
				}
			}
		}
	default:
		contentText, serviceAction = formatTGServiceAction(m.Action, senderID, ents)
	}

	payloadRaw, _ := json.Marshal(contract.MessagePayloadEnvelope{
		Telegram: &contract.MessagePayload{
			SenderUsername: senderUsername,
			ServiceAction:  serviceAction,
		},
	})
	rec := store.MessageRecord{
		SessionID:    sessionID,
		MsgID:        int64(m.ID),
		IsChannelBox: peer.IsChannelBox(),
		SubsessionID: subsessionID,
		SenderID:     senderID,
		SenderName:   senderName,
		IsSelf:       isSelf,
		TimestampMS:  tsMS,
		MsgType:      model.MessageTypeSystem,
		Visible:      true,
		Content:      contentText,
		TextBytes:    len(contentText),
		MediaJSON:    "[]",
		MentionsJSON: "[]",
		PayloadJSON:  string(payloadRaw),
	}
	conv := store.ConversationRecord{
		SessionID:      sessionID,
		ChatType:       chatType,
		TGID:           peer.PlainID,
		PeerUserID:     peer.ContactID(),
		Title:          convTitle,
		Username:       convUsername,
		Usernames:      convUsernames,
		CanPost:        true,
		IsForum:        isForum,
		LastMsgID:      int64(m.ID),
		LastMsgTimeMS:  tsMS,
		LastMsgPreview: buildPreview(senderName, contentText, model.MessageTypeSystem),
		UpdatedAt:      time.Now().UnixMilli(),
	}
	return &MappedMessage{
		Peer:         peer,
		ChatType:     chatType,
		Conversation: conv,
		Message:      rec,
		SenderUser:   senderUser,
		TopicEvent:   topicEv,
	}, nil
}

func formatTGServiceAction(action tg.MessageActionClass, senderID string, ents tg.Entities) (string, *contract.TGServiceAction) {
	switch act := action.(type) {
	case *tg.MessageActionChatJoinedByRequest:
		return "joined the group by request", &contract.TGServiceAction{Kind: "joined_by_request"}
	case *tg.MessageActionChatJoinedByLink:
		return "joined the group via invite link", &contract.TGServiceAction{Kind: "joined_by_link"}
	case *tg.MessageActionChatAddUser:
		if len(act.Users) == 1 && strconv.FormatInt(act.Users[0], 10) == senderID {
			return "joined the group", &contract.TGServiceAction{Kind: "add_user_self"}
		}
		names := make([]string, 0, len(act.Users))
		for _, uid := range act.Users {
			if u, ok := ents.Users[uid]; ok && u != nil {
				if name := UserDisplayName(MapTGUser(u)); name != "" {
					names = append(names, name)
				}
			}
		}
		if len(names) > 0 {
			return fmt.Sprintf("invited %s to the group", strings.Join(names, ", ")), &contract.TGServiceAction{
				Kind:    "add_users",
				Targets: names,
			}
		}
		return "A new member joined the group", &contract.TGServiceAction{Kind: "add_users_unknown"}
	case *tg.MessageActionChatDeleteUser:
		if strconv.FormatInt(act.UserID, 10) == senderID {
			return "left the group", &contract.TGServiceAction{Kind: "remove_user_self"}
		}
		if u, ok := ents.Users[act.UserID]; ok && u != nil {
			if name := UserDisplayName(MapTGUser(u)); name != "" {
				return fmt.Sprintf("removed %s from the group", name), &contract.TGServiceAction{
					Kind:    "remove_user",
					Targets: []string{name},
				}
			}
		}
		return "A member left the group", &contract.TGServiceAction{Kind: "remove_user_unknown"}
	case *tg.MessageActionChatEditTitle:
		if strings.TrimSpace(act.Title) != "" {
			return fmt.Sprintf("changed group name to \"%s\"", act.Title), &contract.TGServiceAction{
				Kind:  "edit_title",
				Title: act.Title,
			}
		}
		return "changed the group name", &contract.TGServiceAction{Kind: "edit_title"}
	case *tg.MessageActionChatEditPhoto:
		return "updated the group photo", &contract.TGServiceAction{Kind: "edit_photo"}
	case *tg.MessageActionChatDeletePhoto:
		return "removed the group photo", &contract.TGServiceAction{Kind: "delete_photo"}
	case *tg.MessageActionPinMessage:
		return "pinned a message", &contract.TGServiceAction{Kind: "pin_message"}
	case *tg.MessageActionBoostApply:
		if act.Boosts > 0 {
			unit := "times"
			if act.Boosts == 1 {
				unit = "time"
			}
			return fmt.Sprintf("boosted the group %d %s", act.Boosts, unit), &contract.TGServiceAction{
				Kind:  "boost_apply",
				Count: act.Boosts,
			}
		}
		return "boosted the group", &contract.TGServiceAction{Kind: "boost_apply"}
	case *tg.MessageActionSetMessagesTTL:
		if act.Period <= 0 {
			return "disabled auto-delete messages", &contract.TGServiceAction{
				Kind:        "set_messages_ttl",
				DurationSec: 0,
			}
		}
		return fmt.Sprintf("set messages to auto-delete after %s", formatTTLDuration(act.Period)), &contract.TGServiceAction{
			Kind:        "set_messages_ttl",
			DurationSec: act.Period,
		}
	case *tg.MessageActionGroupCall:
		if dur, ok := act.GetDuration(); ok && dur > 0 {
			return fmt.Sprintf("ended a voice/video chat (%s)", formatCallDuration(dur)), &contract.TGServiceAction{
				Kind:        "group_call_end",
				DurationSec: dur,
			}
		}
		return "started a voice/video chat", &contract.TGServiceAction{Kind: "group_call_start"}
	case *tg.MessageActionGroupCallScheduled:
		return "scheduled a voice/video chat", &contract.TGServiceAction{Kind: "group_call_scheduled"}
	case *tg.MessageActionInviteToGroupCall:
		return "invited members to the voice/video chat", &contract.TGServiceAction{Kind: "invite_to_group_call"}
	case *tg.MessageActionChannelCreate:
		if strings.TrimSpace(act.Title) != "" {
			return fmt.Sprintf("created channel \"%s\"", act.Title), &contract.TGServiceAction{
				Kind:  "channel_create",
				Title: act.Title,
			}
		}
		return "created the channel", &contract.TGServiceAction{Kind: "channel_create"}
	case *tg.MessageActionChatCreate:
		if strings.TrimSpace(act.Title) != "" {
			return fmt.Sprintf("created group \"%s\"", act.Title), &contract.TGServiceAction{
				Kind:  "chat_create",
				Title: act.Title,
			}
		}
		return "created the group", &contract.TGServiceAction{Kind: "chat_create"}
	case *tg.MessageActionChatMigrateTo:
		return "Group upgraded to supergroup", &contract.TGServiceAction{Kind: "chat_migrate_to"}
	case *tg.MessageActionChannelMigrateFrom:
		if strings.TrimSpace(act.Title) != "" {
			return fmt.Sprintf("Upgraded from group \"%s\"", act.Title), &contract.TGServiceAction{
				Kind:  "channel_migrate_from",
				Title: act.Title,
			}
		}
		return "Upgraded from a basic group", &contract.TGServiceAction{Kind: "channel_migrate_from"}
	case *tg.MessageActionCustomAction:
		if msg := strings.TrimSpace(act.Message); msg != "" {
			return msg, &contract.TGServiceAction{
				Kind:       "custom",
				CustomText: msg,
			}
		}
		return "System message", &contract.TGServiceAction{Kind: "unknown"}
	case *tg.MessageActionContactSignUp:
		return "joined Telegram", &contract.TGServiceAction{Kind: "contact_sign_up"}
	case *tg.MessageActionScreenshotTaken:
		return "took a screenshot", &contract.TGServiceAction{Kind: "screenshot_taken"}
	case *tg.MessageActionHistoryClear:
		return "cleared the chat history", &contract.TGServiceAction{Kind: "history_clear"}
	case *tg.MessageActionPhoneCall:
		if act.Video {
			return "Video call", &contract.TGServiceAction{Kind: "phone_call", Video: true}
		}
		return "Voice call", &contract.TGServiceAction{Kind: "phone_call", Video: false}
	case *tg.MessageActionSetChatTheme:
		return "changed the chat theme", &contract.TGServiceAction{Kind: "set_chat_theme"}
	case *tg.MessageActionSetChatWallPaper:
		return "changed the chat wallpaper", &contract.TGServiceAction{Kind: "set_chat_wallpaper"}
	default:
		return "System message", &contract.TGServiceAction{Kind: "unknown"}
	}
}

var legacyServiceActionLabels = map[string]string{
	"*tg.MessageActionChatJoinedByRequest": "joined the group by request",
	"*tg.MessageActionChatJoinedByLink":    "joined the group via invite link",
	"*tg.MessageActionChatAddUser":         "A new member joined the group",
	"*tg.MessageActionChatDeleteUser":      "A member left the group",
	"*tg.MessageActionChatEditTitle":       "changed the group name",
	"*tg.MessageActionChatEditPhoto":       "updated the group photo",
	"*tg.MessageActionChatDeletePhoto":     "removed the group photo",
	"*tg.MessageActionPinMessage":          "pinned a message",
	"*tg.MessageActionBoostApply":          "boosted the group",
	"*tg.MessageActionSetMessagesTTL":      "updated auto-delete messages setting",
	"*tg.MessageActionGroupCall":           "started a voice/video chat",
	"*tg.MessageActionGroupCallScheduled":  "scheduled a voice/video chat",
	"*tg.MessageActionInviteToGroupCall":   "invited members to the voice/video chat",
	"*tg.MessageActionChannelCreate":       "created the channel",
	"*tg.MessageActionChatCreate":          "created the group",
	"*tg.MessageActionChatMigrateTo":       "Group upgraded to supergroup",
	"*tg.MessageActionChannelMigrateFrom":  "Upgraded from a basic group",
	"*tg.MessageActionContactSignUp":       "joined Telegram",
	"*tg.MessageActionScreenshotTaken":     "took a screenshot",
	"*tg.MessageActionHistoryClear":        "cleared the chat history",
	"*tg.MessageActionPhoneCall":           "Voice/video call",
	"*tg.MessageActionSetChatTheme":        "changed the chat theme",
	"*tg.MessageActionSetChatWallPaper":    "changed the chat wallpaper",
	"*tg.MessageActionTopicCreate":         "created a new topic",
	"*tg.MessageActionTopicEdit":           "updated topic info",
}

// SanitizeLegacyServiceEventText rewrites legacy pre-upgrade service-event strings of the form
// "Service event: *tg.MessageAction..." (or "<Sender>: Service event: *tg.MessageAction...")
// into human-readable English labels on read without mutating stored SQLite rows.
func SanitizeLegacyServiceEventText(s string) string {
	const marker = "Service event: *tg."
	if !strings.Contains(s, marker) {
		return s
	}
	if strings.HasPrefix(s, marker) {
		actionType := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, "Service event: "), "…"))
		if label, ok := legacyServiceActionLabels[actionType]; ok {
			return label
		}
		return "System message"
	}
	const prefixedMarker = ": Service event: *tg."
	if idx := strings.Index(s, prefixedMarker); idx >= 0 {
		prefix := s[:idx+2]
		actionType := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s[idx+2:], "Service event: "), "…"))
		if label, ok := legacyServiceActionLabels[actionType]; ok {
			return prefix + label
		}
		return prefix + "System message"
	}
	return s
}

func formatTTLDuration(seconds int) string {
	switch {
	case seconds%86400 == 0 && seconds >= 86400:
		n := seconds / 86400
		if n == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", n)
	case seconds%3600 == 0 && seconds >= 3600:
		n := seconds / 3600
		if n == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", n)
	case seconds%60 == 0 && seconds >= 60:
		n := seconds / 60
		if n == 1 {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", n)
	default:
		if seconds == 1 {
			return "1 second"
		}
		return fmt.Sprintf("%d seconds", seconds)
	}
}

func formatCallDuration(seconds int) string {
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	mins := seconds / 60
	secs := seconds % 60
	if mins < 60 {
		if secs == 0 {
			return fmt.Sprintf("%dm", mins)
		}
		return fmt.Sprintf("%dm %ds", mins, secs)
	}
	hours := mins / 60
	remMins := mins % 60
	if remMins == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh %dm", hours, remMins)
}

func mapTGStandardMessage(
	ctx context.Context,
	m *tg.Message,
	ents tg.Entities,
	selfID int64,
	selfUsername string,
	mediaReg MediaRegistrar,
) (*MappedMessage, error) {
	if m == nil {
		return nil, fmt.Errorf("mapper: nil tg.Message")
	}
	peer, chatType, convTitle, convUsername, convUsernames, isForum, err := resolveTGPeerInfo(m.PeerID, ents)
	if err != nil {
		return nil, err
	}
	sessionID := peer.SessionID()
	senderID, senderName, senderUsername, isSelf, senderUser := resolveTGSender(m.FromID, m.PeerID, m.Out, selfID, ents, convTitle)

	tsMS := int64(m.Date) * 1000
	editMS := int64(m.EditDate) * 1000

	// Reply header & Forum topic subsession rules (SPEC §4.1 N1 & SPEC v2 §3.2 M6):
	// - ForumTopic && ReplyToTopID == 0 -> ReplyToMsgID is topic root, NOT a reply.
	// - ForumTopic && ReplyToTopID > 0  -> subsessionID = "topic:<ReplyToTopID>", replyToMsgID = ReplyToMsgID.
	// - Cross-session reply (ReplyToPeerID != nil) -> DB retains BOTH reply_to_msg_id & reply_to_peer_id,
	//   while RecordToModelMessage* clears top-level model.Message.ReplyTo and populates payload.telegram.reply!
	var (
		subsessionID             string
		replyToMsgID             int64
		replyToPeerID            string
		quoteText                string
		replyToIsQuote           bool
		replyToQuoteOffset       int
		replyToQuoteEntitiesJSON = "[]"
		replyToSnapshotJSON      string
		env                      contract.MessagePayloadEnvelope
	)
	tgPayload := &contract.MessagePayload{
		CanEdit:        isSelf,
		Views:          m.Views,
		Forwards:       m.Forwards,
		PostAuthor:     m.PostAuthor,
		SenderUsername: senderUsername,
	}
	if m.GroupedID != 0 {
		tgPayload.GroupedID = strconv.FormatInt(m.GroupedID, 10)
	}
	if m.EditDate > 0 {
		tgPayload.EditedAt = time.Unix(int64(m.EditDate), 0).UTC().Format(time.RFC3339)
	}

	if hdr, ok := m.GetReplyTo(); ok {
		if rh, ok := hdr.(*tg.MessageReplyHeader); ok {
			if rh.ForumTopic {
				topID := rh.ReplyToTopID
				if topID == 0 {
					// Root message of forum topic: ReplyToMsgID is topic root, MUST NOT set replyToMsgID!
					topID = rh.ReplyToMsgID
				} else if rh.ReplyToMsgID > 0 {
					replyToMsgID = int64(rh.ReplyToMsgID)
				}
				if sub, subErr := tgid.FormatTopicSubsessionID(topID); subErr == nil {
					subsessionID = sub
				}
			} else if rh.ReplyToMsgID > 0 {
				replyToMsgID = int64(rh.ReplyToMsgID)
			}

			var crossSourceTitle string
			if rp, hasPeer := rh.GetReplyToPeerID(); hasPeer && rp != nil {
				if crossPeer, pErr := tgid.FromTGPeer(rp); pErr == nil && crossPeer.SessionID() != sessionID {
					replyToPeerID = crossPeer.SessionID()
					if replyToMsgID == 0 && rh.ReplyToMsgID > 0 {
						replyToMsgID = int64(rh.ReplyToMsgID)
					}
					_, _, fTitle, _, _, _, _ := resolveTGPeerInfo(rp, ents)
					crossSourceTitle = fTitle
				}
			}

			replyToIsQuote = rh.Quote
			quoteText = rh.QuoteText
			replyToQuoteOffset = rh.QuoteOffset
			var quoteEnts []contract.MessageEntity
			if len(rh.QuoteEntities) > 0 {
				quoteEnts, _, _ = convertTGEntities(rh.QuoteText, rh.QuoteEntities, selfID, selfUsername)
				if rawEnts, mErr := json.Marshal(quoteEnts); mErr == nil {
					replyToQuoteEntitiesJSON = string(rawEnts)
				}
			}

			if quoteText != "" {
				env.Quote = &content.Quote{
					Content: quoteText,
				}
				if replyToMsgID > 0 {
					env.Quote.MessageID = strconv.FormatInt(replyToMsgID, 10)
				}
			}

			// Build reply snapshot for cross-session replies or when ReplyFrom/ReplyMedia carries origin metadata.
			replyFrom, hasReplyFrom := rh.GetReplyFrom()
			replyMedia, hasReplyMedia := rh.GetReplyMedia()
			if replyToPeerID != "" || hasReplyFrom || hasReplyMedia {
				snap := contract.ReplyRef{
					SessionID:     replyToPeerID,
					SourceTitle:   crossSourceTitle,
					IsQuote:       replyToIsQuote,
					QuoteOffset:   replyToQuoteOffset,
					QuoteEntities: quoteEnts,
				}
				if replyToMsgID > 0 {
					snap.MessageID = strconv.FormatInt(replyToMsgID, 10)
				}
				if hasReplyFrom {
					snap.SenderName = replyFrom.FromName
					if fp, hasFP := replyFrom.GetFromID(); hasFP && fp != nil {
						if fPeer, pErr := tgid.FromTGPeer(fp); pErr == nil {
							snap.SenderID = fPeer.SessionID()
							_, _, fTitle, fUser, _, _, _ := resolveTGPeerInfo(fp, ents)
							if snap.SenderName == "" {
								snap.SenderName = fTitle
							}
							snap.SenderUsername = fUser
							if selfID > 0 && fPeer.Kind == tgid.KindUser && fPeer.PlainID == selfID {
								snap.ReplyToSelf = true
							}
						}
					}
					if snap.SourceTitle == "" && replyToPeerID != "" && replyFrom.FromName != "" {
						snap.SourceTitle = replyFrom.FromName
					}
				}
				if hasReplyMedia && replyMedia != nil {
					snap.MediaType = tgReplyMediaType(replyMedia)
					if snap.MediaType != model.MessageTypeSticker && snap.MediaType != model.MessageTypeVoice {
						snap.FileName = tgReplyMediaFileName(replyMedia)
					}
				}
				if quoteText != "" {
					snap.Snippet = quoteText
				} else if snap.FileName != "" {
					snap.Snippet = snap.FileName
				}
				if rawSnap, mErr := MarshalReplySnapshotJSON(snap); mErr == nil {
					replyToSnapshotJSON = rawSnap
				}
				tgPayload.Reply = &snap
				if env.Quote == nil {
					env.Quote = &content.Quote{
						MessageID:  snap.MessageID,
						SenderID:   snap.SenderID,
						SenderName: snap.SenderName,
						Type:       snap.MediaType,
						Content:    snap.Snippet,
					}
				} else {
					if env.Quote.SenderID == "" {
						env.Quote.SenderID = snap.SenderID
					}
					if env.Quote.SenderName == "" {
						env.Quote.SenderName = snap.SenderName
					}
				}
			}
		}
	}

	// Broadcast channel discussion replies metadata (M2: NEVER creates comments:* subsession!).
	if replies, ok := m.GetReplies(); ok && replies.Comments {
		mr := &contract.MessageReplies{
			Count:      replies.Replies,
			CanComment: replies.Comments,
		}
		if replies.ChannelID > 0 {
			if discPeer, pErr := tgid.FromChannel(replies.ChannelID); pErr == nil {
				mr.DiscussionSessionID = discPeer.SessionID()
			}
		}
		tgPayload.Replies = mr
	}

	// Forward header.
	if fwd, ok := m.GetFwdFrom(); ok {
		fromID := ""
		fromName := fwd.FromName
		fromUsername := ""
		if fp, has := fwd.GetFromID(); has && fp != nil {
			if fPeer, pErr := tgid.FromTGPeer(fp); pErr == nil {
				fromID = fPeer.SessionID()
				_, _, fTitle, fUser, _, _, _ := resolveTGPeerInfo(fp, ents)
				if fromName == "" {
					fromName = fTitle
				}
				fromUsername = fUser
			}
		}
		fwdDate := ""
		if fwd.Date > 0 {
			fwdDate = time.Unix(int64(fwd.Date), 0).UTC().Format(time.RFC3339)
		}
		fwdMsgID := ""
		if fwd.ChannelPost > 0 {
			fwdMsgID = strconv.FormatInt(int64(fwd.ChannelPost), 10)
		}
		tgPayload.Forward = &contract.MessageForward{
			FromID:       fromID,
			FromName:     fromName,
			FromUsername: fromUsername,
			MessageID:    fwdMsgID,
			Date:         fwdDate,
		}
		env.Forward = BuildStandardForward(tgPayload.Forward)
	}

	// UTF-16 entities & mentions.
	entities, mentions, isMentionSelf := convertTGEntities(m.Message, m.Entities, selfID, selfUsername)
	if m.Mentioned {
		isMentionSelf = true
	}
	tgPayload.Entities = entities

	// Inline keyboard.
	if markup, ok := m.GetReplyMarkup(); ok {
		if kb, ok := markup.(*tg.ReplyInlineMarkup); ok {
			tgPayload.InlineKeyboard = convertTGInlineKeyboard(kb)
		}
	}

	// Reactions.
	if rx, ok := m.GetReactions(); ok {
		tgPayload.Reactions = convertTGReactions(rx.Results)
	}

	// Message type, content, and media (14 standard model.Message.Type values).
	msgType := model.MessageTypeText
	contentText := m.Message
	mediaItems := []model.Media{}

	if med, ok := m.GetMedia(); ok && med != nil {
		var regErr error
		msgType, contentText, mediaItems, regErr = mapTGMedia(ctx, sessionID, int64(m.ID), med, contentText, &env, tgPayload, mediaReg)
		if regErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrMediaRegister, regErr)
		}
	}

	if msgType == model.MessageTypeText && contentText == "" {
		msgType = model.MessageTypeOther
	}

	env.Telegram = tgPayload
	payloadRaw, _ := json.Marshal(env)
	mediaRaw, _ := json.Marshal(mediaItems)
	mentionsRaw, _ := json.Marshal(mentions)

	rec := store.MessageRecord{
		SessionID:                sessionID,
		MsgID:                    int64(m.ID),
		IsChannelBox:             peer.IsChannelBox(),
		SubsessionID:             subsessionID,
		GroupedID:                tgPayload.GroupedID,
		SenderID:                 senderID,
		SenderName:               senderName,
		IsSelf:                   isSelf,
		IsMentionSelf:            isMentionSelf,
		TimestampMS:              tsMS,
		EditDateMS:               editMS,
		MsgType:                  msgType,
		Visible:                  true,
		Content:                  contentText,
		TextBytes:                len(contentText),
		ReplyToMsgID:             replyToMsgID,
		ReplyToPeerID:            replyToPeerID,
		QuoteText:                quoteText,
		ReplyToIsQuote:           replyToIsQuote,
		ReplyToQuoteOffset:       replyToQuoteOffset,
		ReplyToQuoteEntitiesJSON: replyToQuoteEntitiesJSON,
		ReplyToSnapshotJSON:      replyToSnapshotJSON,
		MediaJSON:                string(mediaRaw),
		MentionsJSON:             string(mentionsRaw),
		PayloadJSON:              string(payloadRaw),
	}

	conv := store.ConversationRecord{
		SessionID:      sessionID,
		ChatType:       chatType,
		TGID:           peer.PlainID,
		PeerUserID:     peer.ContactID(),
		Title:          convTitle,
		Username:       convUsername,
		Usernames:      convUsernames,
		CanPost:        true,
		IsForum:        isForum,
		LastMsgID:      int64(m.ID),
		LastMsgTimeMS:  tsMS,
		LastMsgPreview: buildPreview(senderName, contentText, msgType),
		UpdatedAt:      time.Now().UnixMilli(),
	}

	return &MappedMessage{
		Peer:         peer,
		ChatType:     chatType,
		Conversation: conv,
		Message:      rec,
		SenderUser:   senderUser,
	}, nil
}

func classifyTGDocumentMsgType(attrs []tg.DocumentAttributeClass) string {
	var isSticker, isVideo, isAnimated, isVoice bool
	for _, attr := range attrs {
		switch a := attr.(type) {
		case *tg.DocumentAttributeSticker:
			isSticker = true
		case *tg.DocumentAttributeVideo:
			isVideo = true
		case *tg.DocumentAttributeAnimated:
			isAnimated = true
		case *tg.DocumentAttributeAudio:
			if a.Voice {
				isVoice = true
			}
		}
	}
	switch {
	case isSticker:
		return model.MessageTypeSticker
	case isVideo || isAnimated:
		return model.MessageTypeVideo
	case isVoice:
		return model.MessageTypeVoice
	default:
		return model.MessageTypeFile
	}
}

func tgReplyMediaType(med tg.MessageMediaClass) string {
	switch v := med.(type) {
	case *tg.MessageMediaPhoto:
		return model.MessageTypeImage
	case *tg.MessageMediaDocument:
		if doc, ok := v.Document.(*tg.Document); ok && doc != nil {
			return classifyTGDocumentMsgType(doc.Attributes)
		}
		return model.MessageTypeFile
	case *tg.MessageMediaGeo, *tg.MessageMediaVenue:
		return model.MessageTypeLocation
	case *tg.MessageMediaContact:
		return model.MessageTypeContact
	case *tg.MessageMediaWebPage:
		return model.MessageTypeLink
	case *tg.MessageMediaPoll, *tg.MessageMediaDice:
		return model.MessageTypeOther
	default:
		return ""
	}
}

func tgReplyMediaFileName(med tg.MessageMediaClass) string {
	docMed, ok := med.(*tg.MessageMediaDocument)
	if !ok || docMed == nil {
		return ""
	}
	doc, ok := docMed.Document.(*tg.Document)
	if !ok || doc == nil {
		return ""
	}
	for _, attr := range doc.Attributes {
		if fn, ok := attr.(*tg.DocumentAttributeFilename); ok {
			if name := strings.TrimSpace(fn.FileName); name != "" {
				return name
			}
		}
	}
	return ""
}

func resolveTGPeerInfo(p tg.PeerClass, ents tg.Entities) (peer tgid.Peer, chatType, title, username string, usernames []string, isForum bool, err error) {
	peer, err = tgid.FromTGPeer(p)
	if err != nil {
		return tgid.Peer{}, "", "", "", nil, false, err
	}
	switch v := p.(type) {
	case *tg.PeerUser:
		chatType = contract.ChatTypePrivate
		title = peer.SessionID()
		if u, ok := ents.Users[v.UserID]; ok && u != nil {
			if u.Bot {
				chatType = contract.ChatTypeBot
			}
			username, usernames = ExtractUsernames(u.Username, u.Usernames)
			rec := MapTGUser(u)
			title = UserDisplayName(rec)
		}
	case *tg.PeerChat:
		chatType = contract.ChatTypeGroup
		title = peer.SessionID()
		if c, ok := ents.Chats[v.ChatID]; ok && c != nil {
			title = c.Title
		}
	case *tg.PeerChannel:
		chatType = contract.ChatTypeSupergroup
		title = peer.SessionID()
		if ch, ok := ents.Channels[v.ChannelID]; ok && ch != nil {
			if ch.Broadcast {
				chatType = contract.ChatTypeChannel
			} else {
				chatType = contract.ChatTypeSupergroup
			}
			title = ch.Title
			username, usernames = ExtractUsernames(ch.Username, ch.Usernames)
			isForum = ch.Forum
		}
	}
	return peer, chatType, title, username, usernames, isForum, nil
}

func resolveTGSender(fromID, peerID tg.PeerClass, out bool, selfID int64, ents tg.Entities, fallbackTitle string) (senderID, senderName, senderUsername string, isSelf bool, senderUser *store.UserRecord) {
	if fromID != nil {
		if p, err := tgid.FromTGPeer(fromID); err == nil {
			senderID = p.SessionID()
			switch v := fromID.(type) {
			case *tg.PeerUser:
				if selfID > 0 && v.UserID == selfID {
					isSelf = true
				}
				if u, ok := ents.Users[v.UserID]; ok && u != nil {
					rec := MapTGUser(u)
					senderName = UserDisplayName(rec)
					senderUsername = rec.Username
					senderUser = &rec
				} else {
					senderName = senderID
				}
			case *tg.PeerChannel:
				if ch, ok := ents.Channels[v.ChannelID]; ok && ch != nil {
					senderName = ch.Title
					senderUsername, _ = ExtractUsernames(ch.Username, ch.Usernames)
				} else {
					senderName = senderID
				}
			case *tg.PeerChat:
				if c, ok := ents.Chats[v.ChatID]; ok && c != nil {
					senderName = c.Title
				} else {
					senderName = senderID
				}
			}
		}
	} else if out && selfID > 0 {
		isSelf = true
		senderID = strconv.FormatInt(selfID, 10)
		if u, ok := ents.Users[selfID]; ok && u != nil {
			rec := MapTGUser(u)
			senderName = UserDisplayName(rec)
			senderUsername = rec.Username
			senderUser = &rec
		} else {
			senderName = senderID
		}
	} else if peerID != nil {
		if p, err := tgid.FromTGPeer(peerID); err == nil {
			senderID = p.SessionID()
			senderName = fallbackTitle
			if uPeer, ok := peerID.(*tg.PeerUser); ok {
				if u, ok := ents.Users[uPeer.UserID]; ok && u != nil {
					rec := MapTGUser(u)
					senderName = UserDisplayName(rec)
					senderUsername = rec.Username
					senderUser = &rec
				}
			} else if chPeer, ok := peerID.(*tg.PeerChannel); ok {
				if ch, ok := ents.Channels[chPeer.ChannelID]; ok && ch != nil {
					senderUsername, _ = ExtractUsernames(ch.Username, ch.Usernames)
				}
			}
		}
	}
	if out {
		isSelf = true
	}
	return senderID, senderName, senderUsername, isSelf, senderUser
}

func convertTGEntities(text string, raw []tg.MessageEntityClass, selfID int64, selfUsername string) ([]contract.MessageEntity, []model.Mention, bool) {
	if len(raw) == 0 {
		return nil, []model.Mention{}, false
	}
	out := make([]contract.MessageEntity, 0, len(raw))
	mentions := make([]model.Mention, 0)
	isMentionSelf := false
	selfNorm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(selfUsername), "@"))

	for _, e := range raw {
		switch v := e.(type) {
		case *tg.MessageEntityBold:
			out = append(out, contract.MessageEntity{Type: "bold", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityItalic:
			out = append(out, contract.MessageEntity{Type: "italic", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityUnderline:
			out = append(out, contract.MessageEntity{Type: "underline", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityStrike:
			out = append(out, contract.MessageEntity{Type: "strikethrough", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityCode:
			out = append(out, contract.MessageEntity{Type: "code", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityPre:
			out = append(out, contract.MessageEntity{Type: "pre", Offset: v.Offset, Length: v.Length, Language: v.Language})
		case *tg.MessageEntityTextURL:
			u := CleanURL(v.URL)
			if u == "" {
				u = strings.TrimSpace(v.URL)
			}
			out = append(out, contract.MessageEntity{Type: "text_link", Offset: v.Offset, Length: v.Length, URL: u})
		case *tg.MessageEntityURL:
			rawURL := SliceUTF16(text, v.Offset, v.Length)
			if normURL, ok := NormalizeLinkURL(rawURL, false); ok {
				entLen := v.Length
				if trimmedRaw := CleanURL(rawURL); trimmedRaw != "" && strings.HasPrefix(rawURL, trimmedRaw) {
					entLen = len(utf16.Encode([]rune(trimmedRaw)))
				}
				out = append(out, contract.MessageEntity{Type: "text_link", Offset: v.Offset, Length: entLen, URL: normURL})
			}
		case *tg.MessageEntitySpoiler:
			out = append(out, contract.MessageEntity{Type: "spoiler", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityBlockquote:
			out = append(out, contract.MessageEntity{Type: "blockquote", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityBotCommand:
			out = append(out, contract.MessageEntity{Type: "bot_command", Offset: v.Offset, Length: v.Length})
		case *tg.MessageEntityCustomEmoji:
			out = append(out, contract.MessageEntity{Type: "custom_emoji", Offset: v.Offset, Length: v.Length, CustomEmojiRef: strconv.FormatInt(v.DocumentID, 10)})
		case *tg.MessageEntityMention:
			out = append(out, contract.MessageEntity{Type: "mention", Offset: v.Offset, Length: v.Length})
			tok := SliceUTF16(text, v.Offset, v.Length)
			uname := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(tok), "@"))
			m := model.Mention{Name: tok}
			if selfNorm != "" && uname == selfNorm {
				m.IsSelf = true
				m.ContactID = strconv.FormatInt(selfID, 10)
				isMentionSelf = true
			}
			mentions = append(mentions, m)
		case *tg.MessageEntityMentionName:
			ent := contract.MessageEntity{Type: "mention", Offset: v.Offset, Length: v.Length}
			if v.UserID > 0 {
				ent.UserID = strconv.FormatInt(v.UserID, 10)
			}
			out = append(out, ent)
			tok := SliceUTF16(text, v.Offset, v.Length)
			m := model.Mention{
				Name:      tok,
				ContactID: strconv.FormatInt(v.UserID, 10),
			}
			if selfID > 0 && v.UserID == selfID {
				m.IsSelf = true
				isMentionSelf = true
			}
			mentions = append(mentions, m)
		}
	}
	return out, mentions, isMentionSelf
}

func convertTGInlineKeyboard(kb *tg.ReplyInlineMarkup) [][]contract.InlineKeyboardButton {
	if kb == nil || len(kb.Rows) == 0 {
		return nil
	}
	rows := make([][]contract.InlineKeyboardButton, 0, len(kb.Rows))
	for _, r := range kb.Rows {
		row := make([]contract.InlineKeyboardButton, 0, len(r.Buttons))
		for _, btn := range r.Buttons {
			switch b := btn.Type.(type) {
			case *tg.InlineButtonTypeURL:
				row = append(row, contract.InlineKeyboardButton{Text: btn.Text, Kind: "url", URL: b.URL})
			case *tg.InlineButtonTypeCallback:
				row = append(row, contract.InlineKeyboardButton{Text: btn.Text, Kind: "callback", CallbackData: string(b.Data)})
			case *tg.InlineButtonTypeCopy:
				row = append(row, contract.InlineKeyboardButton{Text: btn.Text, Kind: "copy_text", CopyText: b.CopyText})
			case *tg.InlineButtonTypeSwitchInline:
				row = append(row, contract.InlineKeyboardButton{Text: btn.Text, Kind: "switch_inline"})
			case *tg.InlineButtonTypeWebView:
				row = append(row, contract.InlineKeyboardButton{Text: btn.Text, Kind: "web_app", URL: b.URL})
			default:
				row = append(row, contract.InlineKeyboardButton{Text: btn.Text, Kind: "unsupported"})
			}
		}
		if len(row) > 0 {
			rows = append(rows, row)
		}
	}
	return rows
}

func convertTGReactions(results []tg.ReactionCount) []contract.MessageReaction {
	if len(results) == 0 {
		return nil
	}
	out := make([]contract.MessageReaction, 0, len(results))
	for _, rc := range results {
		_, chosen := rc.GetChosenOrder()
		item := contract.MessageReaction{
			Count:  rc.Count,
			Chosen: chosen,
		}
		switch r := rc.Reaction.(type) {
		case *tg.ReactionEmoji:
			item.Emoji = r.Emoticon
		case *tg.ReactionCustomEmoji:
			item.CustomEmojiID = strconv.FormatInt(r.DocumentID, 10)
		}
		out = append(out, item)
	}
	return out
}

func mapTGMedia(
	ctx context.Context,
	sessionID string,
	msgID int64,
	med tg.MessageMediaClass,
	caption string,
	env *contract.MessagePayloadEnvelope,
	tgPayload *contract.MessagePayload,
	mediaReg MediaRegistrar,
) (msgType, contentText string, items []model.Media, err error) {
	items = []model.Media{}
	contentText = caption

	switch v := med.(type) {
	case *tg.MessageMediaPhoto:
		tgPayload.HasMediaSpoiler = v.Spoiler
		msgType = model.MessageTypeImage
		if photo, ok := v.Photo.(*tg.Photo); ok && photo != nil {
			thumbSize, w, h, size := pickLargestTGPhotoSize(photo.Sizes)
			if mediaReg != nil {
				ref, _, regErr := mediaReg.Register(ctx, media.RegisterInput{
					SourceKey:     fmt.Sprintf("tg:photo:%d:%s", photo.ID, thumbSize),
					SessionID:     sessionID,
					MsgID:         msgID,
					Kind:          "image",
					DCID:          photo.DCID,
					TGFileID:      photo.ID,
					TGAccessHash:  photo.AccessHash,
					FileReference: photo.FileReference,
					ThumbSize:     thumbSize,
					MIMEType:      "image/jpeg",
					Ext:           "jpg",
					SizeBytes:     size,
					Width:         w,
					Height:        h,
				})
				if regErr != nil {
					return "", "", nil, regErr
				}
				idx := len(items)
				items = append(items, model.Media{
					Type:     "image",
					URL:      ref,
					MIMEType: "image/jpeg",
					Size:     size,
					Width:    w,
					Height:   h,
				})

				// SPEC v2.1 §3.1: 3-tier image previews live exclusively in payload.telegram.mediaPreviews[i],
				// never polluting model.Media.Thumbnail (Channel v1 video-cover semantics).
				preview := contract.MediaPreview{
					Stripped: extractRawStrippedBase64(photo.Sizes),
				}
				if medCand, ok := pickMediumTGPhotoThumb(photo.Sizes, thumbSize, w, h, size); ok {
					if medRef, _, mErr := registerTGPhotoThumb(ctx, sessionID, msgID, photo, medCand, mediaReg); mErr == nil && medRef != "" {
						preview.Thumb = medRef
					}
				}
				setMediaPreview(tgPayload, idx, preview)
			}
		}

	case *tg.MessageMediaDocument:
		tgPayload.HasMediaSpoiler = v.Spoiler
		msgType = model.MessageTypeFile
		if doc, ok := v.Document.(*tg.Document); ok && doc != nil {
			kind := "file"
			fileName := ""
			var w, h int
			var durMS int64
			stickerAlt := ""
			var isSticker, isVideo, isAnimated, isVoice bool

			for _, attr := range doc.Attributes {
				switch a := attr.(type) {
				case *tg.DocumentAttributeFilename:
					fileName = a.FileName
				case *tg.DocumentAttributeVideo:
					isVideo = true
					w = a.W
					h = a.H
					durMS = int64(a.Duration * 1000)
					if a.RoundMessage {
						tgPayload.IsVideoNote = true
					}
				case *tg.DocumentAttributeAnimated:
					isAnimated = true
					tgPayload.IsAnimation = true
				case *tg.DocumentAttributeAudio:
					durMS = int64(a.Duration * 1000)
					if a.Voice {
						isVoice = true
						if len(a.Waveform) > 0 {
							wf := make([]int, len(a.Waveform))
							for i, b := range a.Waveform {
								wf[i] = int(b)
							}
							tgPayload.Waveform = wf
						}
					}
				case *tg.DocumentAttributeSticker:
					isSticker = true
					stickerAlt = a.Alt
				case *tg.DocumentAttributeImageSize:
					w = a.W
					h = a.H
				}
			}
			switch {
			case isSticker:
				kind = "sticker"
				msgType = model.MessageTypeSticker
				tgPayload.IsAnimation = false
			case isVideo || isAnimated:
				kind = "video"
				msgType = model.MessageTypeVideo
			case isVoice:
				kind = "voice"
				msgType = model.MessageTypeVoice
			}
			if msgType == model.MessageTypeSticker && contentText == "" {
				contentText = stickerAlt
			}
			if mediaReg != nil {
				ref, _, regErr := mediaReg.Register(ctx, media.RegisterInput{
					SourceKey:     fmt.Sprintf("tg:doc:%d", doc.ID),
					SessionID:     sessionID,
					MsgID:         msgID,
					Kind:          kind,
					DCID:          doc.DCID,
					TGFileID:      doc.ID,
					TGAccessHash:  doc.AccessHash,
					FileReference: doc.FileReference,
					MIMEType:      doc.MimeType,
					FileName:      fileName,
					SizeBytes:     doc.Size,
					Width:         w,
					Height:        h,
					DurationMS:    durMS,
				})
				if regErr != nil {
					return "", "", nil, regErr
				}

				idx := len(items)
				thumbRef := ""
				switch kind {
				case "video":
					// SPEC v2.1 §3.2: Layer 195+ custom VideoCover takes priority over doc.Thumbs.
					var stripped string
					if coverPhoto, ok := v.VideoCover.(*tg.Photo); ok && coverPhoto != nil {
						if coverCand, ok := pickPreferredPhotoThumb(coverPhoto.Sizes); ok {
							if cRef, _, cErr := registerTGPhotoThumb(ctx, sessionID, msgID, coverPhoto, coverCand, mediaReg); cErr == nil && cRef != "" {
								thumbRef = cRef
							}
						}
						stripped = extractRawStrippedBase64(coverPhoto.Sizes)
					}
					if thumbRef == "" && len(doc.Thumbs) > 0 {
						if tRef, tErr := registerTGDocumentThumb(ctx, sessionID, msgID, doc, kind, mediaReg); tErr == nil {
							thumbRef = tRef
						}
					}
					if stripped == "" && len(doc.Thumbs) > 0 {
						stripped = extractRawStrippedBase64(doc.Thumbs)
					}
					if stripped != "" {
						setMediaPreview(tgPayload, idx, contract.MediaPreview{Stripped: stripped})
					}
				case "sticker":
					if len(doc.Thumbs) > 0 {
						if tRef, tErr := registerTGDocumentThumb(ctx, sessionID, msgID, doc, kind, mediaReg); tErr == nil {
							thumbRef = tRef
						}
					}
				case "file":
					// SPEC v2.1 §3.2: Image original-file documents populate mediaPreviews[i] without touching media.Thumbnail.
					if strings.HasPrefix(strings.ToLower(strings.TrimSpace(doc.MimeType)), "image/") && len(doc.Thumbs) > 0 {
						preview := contract.MediaPreview{
							Stripped: extractRawStrippedBase64(doc.Thumbs),
						}
						if imgCand, ok := pickPreferredDocImageThumb(doc.Thumbs); ok {
							if tRef, tErr := registerTGDocumentThumbCandidate(ctx, sessionID, msgID, doc, imgCand, mediaReg); tErr == nil && tRef != "" {
								preview.Thumb = tRef
							}
						}
						setMediaPreview(tgPayload, idx, preview)
					}
				case "voice":
					// SPEC v2.1 §3.4: Register separate derived CAF fileID for legacy macOS WebKit fallback (C-5).
					if isOggOpusVoice(doc.MimeType, fileName) {
						cafRef, _, cafErr := mediaReg.Register(ctx, media.RegisterInput{
							SourceKey:     fmt.Sprintf("tg:doc:%d:caf", doc.ID),
							SessionID:     sessionID,
							MsgID:         msgID,
							Kind:          "voice_caf",
							DCID:          doc.DCID,
							TGFileID:      doc.ID,
							TGAccessHash:  doc.AccessHash,
							FileReference: doc.FileReference,
							MIMEType:      "audio/x-caf",
							Ext:           "caf",
							SizeBytes:     0, // lazily muxed; never copy Ogg size here (C-5)
							DurationMS:    durMS,
						})
						if cafErr == nil && cafRef != "" {
							tgPayload.VoiceCafRef = cafRef
						}
					}
				}

				items = append(items, model.Media{
					Type:                 kind,
					URL:                  ref,
					Thumbnail:            thumbRef,
					MIMEType:             doc.MimeType,
					Name:                 fileName,
					Size:                 doc.Size,
					Width:                w,
					Height:               h,
					DurationMilliseconds: durMS,
				})
			}
		}

	case *tg.MessageMediaWebPage:
		if wp, ok := v.Webpage.(*tg.WebPage); ok && wp != nil {
			cleanWPURL := CleanURL(wp.URL)
			if cleanWPURL == "" {
				cleanWPURL = wp.URL
			}
			link := &content.Link{
				URL:         cleanWPURL,
				Title:       wp.Title,
				Description: wp.Description,
				Source:      wp.SiteName,
			}
			// SPEC v2.1 §3.2: Populate content.Link.Thumbnail from wp.Photo medium thumb.
			if mediaReg != nil {
				if wpPhoto, ok := wp.Photo.(*tg.Photo); ok && wpPhoto != nil {
					if wpCand, ok := pickPreferredPhotoThumb(wpPhoto.Sizes); ok {
						if wpThumbRef, _, tErr := registerTGPhotoThumb(ctx, sessionID, msgID, wpPhoto, wpCand, mediaReg); tErr == nil && wpThumbRef != "" {
							link.Thumbnail = wpThumbRef
						}
					}
				}
			}
			env.Link = link
		}
		if strings.TrimSpace(caption) == "" {
			msgType = model.MessageTypeLink
			if env.Link != nil {
				contentText = env.Link.URL
			}
		} else {
			msgType = model.MessageTypeText
		}

	case *tg.MessageMediaGeo:
		msgType = model.MessageTypeLocation
		if gp, ok := v.Geo.(*tg.GeoPoint); ok && gp != nil {
			env.Location = &content.Location{
				Latitude:  gp.Lat,
				Longitude: gp.Long,
			}
			if contentText == "" {
				contentText = fmt.Sprintf("Location (%.5f, %.5f)", gp.Lat, gp.Long)
			}
		}

	case *tg.MessageMediaVenue:
		msgType = model.MessageTypeLocation
		loc := &content.Location{
			Name:    v.Title,
			Address: v.Address,
		}
		if gp, ok := v.Geo.(*tg.GeoPoint); ok && gp != nil {
			loc.Latitude = gp.Lat
			loc.Longitude = gp.Long
		}
		env.Location = loc
		if contentText == "" {
			contentText = v.Title
		}

	case *tg.MessageMediaContact:
		msgType = model.MessageTypeContact
		name := strings.TrimSpace(v.FirstName + " " + v.LastName)
		contactID := ""
		if v.UserID > 0 {
			contactID = strconv.FormatInt(v.UserID, 10)
		}
		env.Contact = &content.Contact{
			ContactID: contactID,
			Name:      name,
		}
		if contentText == "" {
			contentText = strings.TrimSpace(name + " " + v.PhoneNumber)
		}

	case *tg.MessageMediaPoll:
		msgType = model.MessageTypeOther
		tgPayload.Poll = MapTGPoll(&v.Poll, v.Results, nil)
		if contentText == "" {
			contentText = fmt.Sprintf("[Poll] %s", v.Poll.Question.Text)
		}

	case *tg.MessageMediaDice:
		msgType = model.MessageTypeOther
		if contentText == "" {
			contentText = fmt.Sprintf("%s %d", v.Emoticon, v.Value)
		}

	default:
		msgType = model.MessageTypeOther
		if contentText == "" {
			contentText = "[Unsupported Telegram media]"
		}
	}

	return msgType, contentText, items, nil
}

func progressiveMaxSize(sizes []int) int64 {
	var maxS int64
	for _, b := range sizes {
		if int64(b) > maxS {
			maxS = int64(b)
		}
	}
	return maxS
}

func isOggOpusVoice(mimeType, fileName string) bool {
	m := strings.ToLower(strings.TrimSpace(mimeType))
	if m == "" || m == "audio/ogg" || m == "audio/opus" || strings.HasPrefix(m, "audio/ogg;") || strings.HasPrefix(m, "audio/opus;") {
		return true
	}
	fn := strings.ToLower(strings.TrimSpace(fileName))
	return strings.HasSuffix(fn, ".ogg") || strings.HasSuffix(fn, ".oga") || strings.HasSuffix(fn, ".opus")
}

func setMediaPreview(tgPayload *contract.MessagePayload, idx int, p contract.MediaPreview) {
	if tgPayload == nil || idx < 0 || (p.Thumb == "" && p.Stripped == "") {
		return
	}
	if len(tgPayload.MediaPreviews) <= idx {
		grown := make([]contract.MediaPreview, idx+1)
		copy(grown, tgPayload.MediaPreviews)
		tgPayload.MediaPreviews = grown
	}
	tgPayload.MediaPreviews[idx] = p
}

// extractRawStrippedBase64 returns the raw base64-encoded bytes of tg.PhotoStrippedSize
// WITHOUT expanding to full JPEG (SPEC v2.1 §3.1 S-5).
func extractRawStrippedBase64(sizes []tg.PhotoSizeClass) string {
	for _, s := range sizes {
		if v, ok := s.(*tg.PhotoStrippedSize); ok && v != nil && len(v.Bytes) >= 3 {
			return base64.StdEncoding.EncodeToString(v.Bytes)
		}
	}
	return ""
}

func pickLargestTGPhotoSize(sizes []tg.PhotoSizeClass) (thumbSize string, w, h int, size int64) {
	for _, s := range sizes {
		switch v := s.(type) {
		case *tg.PhotoSize:
			if int64(v.Size) >= size {
				thumbSize = v.Type
				w = v.W
				h = v.H
				size = int64(v.Size)
			}
		case *tg.PhotoSizeProgressive:
			maxS := progressiveMaxSize(v.Sizes)
			if maxS >= size {
				thumbSize = v.Type
				w = v.W
				h = v.H
				size = maxS
			}
		}
	}
	if thumbSize == "" {
		thumbSize = "x"
	}
	return thumbSize, w, h, size
}

type tgDocThumbCandidate struct {
	thumbType   string
	width       int
	height      int
	sizeBytes   int64
	mimeType    string
	ext         string
	inlineBytes []byte
}

func photoThumbFromClass(s tg.PhotoSizeClass) (tgDocThumbCandidate, bool) {
	switch v := s.(type) {
	case *tg.PhotoSize:
		if v == nil || v.Type == "" || v.Type == "v" {
			return tgDocThumbCandidate{}, false
		}
		return tgDocThumbCandidate{
			thumbType: v.Type,
			width:     v.W,
			height:    v.H,
			sizeBytes: int64(v.Size),
			mimeType:  "image/jpeg",
			ext:       "jpg",
		}, true
	case *tg.PhotoSizeProgressive:
		if v == nil || v.Type == "" || v.Type == "v" {
			return tgDocThumbCandidate{}, false
		}
		return tgDocThumbCandidate{
			thumbType: v.Type,
			width:     v.W,
			height:    v.H,
			sizeBytes: progressiveMaxSize(v.Sizes),
			mimeType:  "image/jpeg",
			ext:       "jpg",
		}, true
	case *tg.PhotoCachedSize:
		if v == nil || len(v.Bytes) == 0 {
			return tgDocThumbCandidate{}, false
		}
		tType := v.Type
		if tType == "" {
			tType = "cached"
		}
		m, ext := detectThumbMIMEAndExt(v.Bytes, "image/jpeg", "jpg")
		return tgDocThumbCandidate{
			thumbType:   tType,
			width:       v.W,
			height:      v.H,
			sizeBytes:   int64(len(v.Bytes)),
			mimeType:    m,
			ext:         ext,
			inlineBytes: v.Bytes,
		}, true
	default:
		return tgDocThumbCandidate{}, false
	}
}

// pickMediumTGPhotoThumb chooses Tier 2 medium thumbnail for a message photo (SPEC v2.1 §3.1 S-4):
// priority "x" (<=800px) -> "m" (<=320px) -> PhotoCachedSize, strictly distinct from and smaller than full photo.
func pickMediumTGPhotoThumb(sizes []tg.PhotoSizeClass, fullType string, fullW, fullH int, fullSize int64) (tgDocThumbCandidate, bool) {
	qualifies := func(c tgDocThumbCandidate) bool {
		if c.thumbType == "" || c.thumbType == fullType {
			return false
		}
		if fullSize > 0 && c.sizeBytes > 0 {
			return c.sizeBytes < fullSize
		}
		if fullW > 0 && fullH > 0 && c.width > 0 && c.height > 0 {
			return c.width*c.height < fullW*fullH
		}
		return fullSize == 0
	}

	var (
		candX, candM, candCached tgDocThumbCandidate
		hasX, hasM, hasCached    bool
	)
	for _, s := range sizes {
		c, ok := photoThumbFromClass(s)
		if !ok || !qualifies(c) {
			continue
		}
		if len(c.inlineBytes) > 0 {
			if !hasCached || len(c.inlineBytes) > len(candCached.inlineBytes) {
				candCached = c
				hasCached = true
			}
			continue
		}
		switch c.thumbType {
		case "x":
			candX = c
			hasX = true
		case "m":
			candM = c
			hasM = true
		}
	}
	switch {
	case hasX:
		return candX, true
	case hasM:
		return candM, true
	case hasCached:
		return candCached, true
	default:
		return tgDocThumbCandidate{}, false
	}
}

// pickPreferredPhotoThumb chooses a cover/preview thumbnail from a standalone tg.Photo
// (WebPage.Photo or Layer 195+ VideoCover): priority "x" -> "m" -> PhotoCachedSize -> largest PhotoSize/Progressive.
func pickPreferredPhotoThumb(sizes []tg.PhotoSizeClass) (tgDocThumbCandidate, bool) {
	var (
		candX, candM, candCached, candLargest tgDocThumbCandidate
		hasX, hasM, hasCached, hasLargest     bool
	)
	for _, s := range sizes {
		c, ok := photoThumbFromClass(s)
		if !ok {
			continue
		}
		if len(c.inlineBytes) > 0 {
			if !hasCached || len(c.inlineBytes) > len(candCached.inlineBytes) {
				candCached = c
				hasCached = true
			}
			continue
		}
		switch c.thumbType {
		case "x":
			candX = c
			hasX = true
		case "m":
			candM = c
			hasM = true
		}
		if !hasLargest || c.sizeBytes > candLargest.sizeBytes || (c.sizeBytes == candLargest.sizeBytes && c.width*c.height > candLargest.width*candLargest.height) {
			candLargest = c
			hasLargest = true
		}
	}
	switch {
	case hasX:
		return candX, true
	case hasM:
		return candM, true
	case hasCached:
		return candCached, true
	case hasLargest:
		return candLargest, true
	default:
		return tgDocThumbCandidate{}, false
	}
}

// pickPreferredDocImageThumb chooses a downloadable/cached thumbnail from doc.Thumbs for image
// original-file documents (never expanding PhotoStrippedSize into Tier 2 Thumb).
func pickPreferredDocImageThumb(thumbs []tg.PhotoSizeClass) (tgDocThumbCandidate, bool) {
	return pickPreferredPhotoThumb(thumbs)
}

func registerTGPhotoThumb(
	ctx context.Context,
	sessionID string,
	msgID int64,
	photo *tg.Photo,
	cand tgDocThumbCandidate,
	mediaReg MediaRegistrar,
) (string, store.MediaAssetRecord, error) {
	return mediaReg.Register(ctx, media.RegisterInput{
		SourceKey:     fmt.Sprintf("tg:photo:%d:%s", photo.ID, cand.thumbType),
		SessionID:     sessionID,
		MsgID:         msgID,
		Kind:          "thumb",
		DCID:          photo.DCID,
		TGFileID:      photo.ID,
		TGAccessHash:  photo.AccessHash,
		FileReference: photo.FileReference,
		ThumbSize:     cand.thumbType,
		MIMEType:      cand.mimeType,
		Ext:           cand.ext,
		SizeBytes:     cand.sizeBytes,
		Width:         cand.width,
		Height:        cand.height,
		InlineBytes:   cand.inlineBytes,
	})
}

func pickBestTGDocumentThumb(thumbs []tg.PhotoSizeClass, docKind string) (tgDocThumbCandidate, bool) {
	var (
		bestRemote   tgDocThumbCandidate
		hasRemote    bool
		bestCached   tgDocThumbCandidate
		hasCached    bool
		bestStripped tgDocThumbCandidate
		hasStripped  bool
	)

	defaultMIME, defaultExt := "image/jpeg", "jpg"
	if docKind == "sticker" {
		defaultMIME, defaultExt = "image/webp", "webp"
	}

	for _, s := range thumbs {
		switch v := s.(type) {
		case *tg.PhotoSize:
			if v == nil || v.Type == "" || v.Type == "v" {
				continue
			}
			sz := int64(v.Size)
			if !hasRemote || sz > bestRemote.sizeBytes || (sz == bestRemote.sizeBytes && v.W*v.H > bestRemote.width*bestRemote.height) {
				bestRemote = tgDocThumbCandidate{
					thumbType: v.Type,
					width:     v.W,
					height:    v.H,
					sizeBytes: sz,
					mimeType:  defaultMIME,
					ext:       defaultExt,
				}
				hasRemote = true
			}
		case *tg.PhotoSizeProgressive:
			if v == nil || v.Type == "" || v.Type == "v" {
				continue
			}
			var maxS int64
			for _, b := range v.Sizes {
				if int64(b) > maxS {
					maxS = int64(b)
				}
			}
			if !hasRemote || maxS > bestRemote.sizeBytes || (maxS == bestRemote.sizeBytes && v.W*v.H > bestRemote.width*bestRemote.height) {
				bestRemote = tgDocThumbCandidate{
					thumbType: v.Type,
					width:     v.W,
					height:    v.H,
					sizeBytes: maxS,
					mimeType:  defaultMIME,
					ext:       defaultExt,
				}
				hasRemote = true
			}
		case *tg.PhotoCachedSize:
			if v == nil || len(v.Bytes) == 0 {
				continue
			}
			if !hasCached || len(v.Bytes) > len(bestCached.inlineBytes) {
				m, ext := detectThumbMIMEAndExt(v.Bytes, defaultMIME, defaultExt)
				tType := v.Type
				if tType == "" {
					tType = "cached"
				}
				bestCached = tgDocThumbCandidate{
					thumbType:   tType,
					width:       v.W,
					height:      v.H,
					sizeBytes:   int64(len(v.Bytes)),
					mimeType:    m,
					ext:         ext,
					inlineBytes: v.Bytes,
				}
				hasCached = true
			}
		case *tg.PhotoStrippedSize:
			if v == nil || len(v.Bytes) < 3 || hasStripped {
				continue
			}
			if expanded, err := thumbnail.Expand(v.Bytes); err == nil && len(expanded) > 0 {
				tType := v.Type
				if tType == "" {
					tType = "i"
				}
				bestStripped = tgDocThumbCandidate{
					thumbType:   tType,
					sizeBytes:   int64(len(expanded)),
					mimeType:    "image/jpeg",
					ext:         "jpg",
					inlineBytes: expanded,
				}
				hasStripped = true
			}
		}
	}

	switch {
	case hasRemote:
		return bestRemote, true
	case hasCached:
		return bestCached, true
	case hasStripped:
		return bestStripped, true
	default:
		return tgDocThumbCandidate{}, false
	}
}

func detectThumbMIMEAndExt(data []byte, fallbackMIME, fallbackExt string) (string, string) {
	sample := data
	if len(sample) > 512 {
		sample = sample[:512]
	}
	switch http.DetectContentType(sample) {
	case "image/webp":
		return "image/webp", "webp"
	case "image/jpeg":
		return "image/jpeg", "jpg"
	case "image/png":
		return "image/png", "png"
	default:
		return fallbackMIME, fallbackExt
	}
}

func registerTGDocumentThumb(
	ctx context.Context,
	sessionID string,
	msgID int64,
	doc *tg.Document,
	docKind string,
	mediaReg MediaRegistrar,
) (string, error) {
	cand, ok := pickBestTGDocumentThumb(doc.Thumbs, docKind)
	if !ok {
		return "", nil
	}
	return registerTGDocumentThumbCandidate(ctx, sessionID, msgID, doc, cand, mediaReg)
}

func registerTGDocumentThumbCandidate(
	ctx context.Context,
	sessionID string,
	msgID int64,
	doc *tg.Document,
	cand tgDocThumbCandidate,
	mediaReg MediaRegistrar,
) (string, error) {
	ref, _, err := mediaReg.Register(ctx, media.RegisterInput{
		SourceKey:     fmt.Sprintf("tg:doc:%d:thumb:%s", doc.ID, cand.thumbType),
		SessionID:     sessionID,
		MsgID:         msgID,
		Kind:          "thumb",
		DCID:          doc.DCID,
		TGFileID:      doc.ID,
		TGAccessHash:  doc.AccessHash,
		FileReference: doc.FileReference,
		ThumbSize:     cand.thumbType,
		MIMEType:      cand.mimeType,
		Ext:           cand.ext,
		SizeBytes:     cand.sizeBytes,
		Width:         cand.width,
		Height:        cand.height,
		InlineBytes:   cand.inlineBytes,
	})
	if err != nil {
		return "", err
	}
	return ref, nil
}
