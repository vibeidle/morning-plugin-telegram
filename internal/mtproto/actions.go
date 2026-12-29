package mtproto

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// MuteForeverSeconds is Telegram's canonical "muted forever" sentinel (math.MaxInt32).
const MuteForeverSeconds int64 = math.MaxInt32

// BindUpdateSink binds an UpdateSink into the Engine's LateUpdateHook (used by unit tests on NewEngineWithInvoker).
func (e *Engine) BindUpdateSink(sink UpdateSink) {
	if e == nil || e.lateHook == nil || sink == nil {
		return
	}
	e.lateHook.Bind(sink)
}

// forwardEmbeddedUpdates manually forwards a tg.UpdatesClass embedded inside a non-UpdatesBox RPC result
// (such as tg.MessagesInvitedUsers or tg.MessagesChatInviteJoinResultOk) to the LateUpdateHook,
// because gotd's updhook.UpdateHook middleware only intercepts *tg.UpdatesBox outputs.
func (e *Engine) forwardEmbeddedUpdates(ctx context.Context, upd tg.UpdatesClass) {
	if e == nil || e.lateHook == nil || upd == nil {
		return
	}
	_ = e.lateHook.Handle(ctx, upd)
}

// forwardBoxedUpdatesIfUnwrapped forwards a *tg.UpdatesBox result to LateUpdateHook ONLY when
// running without a live user.User middleware stack (e.g. NewEngineWithInvoker unit tests),
// avoiding double delivery when updhook.UpdateHook is already in the middleware chain.
func (e *Engine) forwardBoxedUpdatesIfUnwrapped(ctx context.Context, upd tg.UpdatesClass) {
	if e == nil || e.lateHook == nil || upd == nil {
		return
	}
	e.mu.RLock()
	hasLiveUser := e.u != nil
	e.mu.RUnlock()
	if hasLiveUser {
		return
	}
	_ = e.lateHook.Handle(ctx, upd)
}

// BuildNotifySettings constructs tg.InputPeerNotifySettings for account.updateNotifySettings (SPEC v2 §4.3 M5).
// CRITICAL (M5): When muted == false, MUST explicitly call settings.SetMuteUntil(0) so TL Flags bit 2
// is set on the wire (a zero struct field without Flags bit 2 is silently ignored by Telegram).
func BuildNotifySettings(muted bool, muteUntil int64) tg.InputPeerNotifySettings {
	var settings tg.InputPeerNotifySettings
	if !muted {
		settings.SetMuteUntil(0)
		return settings
	}
	if muteUntil <= 0 || muteUntil > MuteForeverSeconds {
		muteUntil = MuteForeverSeconds
	}
	settings.SetMuteUntil(int(muteUntil))
	return settings
}

// SetNotifySettings updates per-peer notification mute settings via account.updateNotifySettings (SPEC v2 §4.3).
func (e *Engine) SetNotifySettings(ctx context.Context, peer tgid.Peer, muted bool, muteUntil int64) error {
	api, _, err := e.api()
	if err != nil {
		return err
	}
	inPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return err
	}
	settings := BuildNotifySettings(muted, muteUntil)
	_, err = api.AccountUpdateNotifySettings(WithInteractive(ctx), &tg.AccountUpdateNotifySettingsRequest{
		Peer:     &tg.InputNotifyPeer{Peer: inPeer},
		Settings: settings,
	})
	return err
}

func (e *Engine) resolveInputUser(ctx context.Context, userID int64) (tg.InputUserClass, error) {
	if self := e.Self(); self != nil && self.ID == userID {
		return &tg.InputUserSelf{}, nil
	}
	var accessHash int64
	if e.opts.Store != nil {
		hash, _, err := e.opts.Store.LookupPeerAccessHash(ctx, "user", userID)
		if err != nil {
			return nil, err
		}
		accessHash = hash
	}
	return &tg.InputUser{UserID: userID, AccessHash: accessHash}, nil
}

func (e *Engine) resolveInputChannel(ctx context.Context, channelID int64) (*tg.InputChannel, error) {
	var accessHash int64
	if e.opts.Store != nil {
		hash, _, err := e.opts.Store.LookupPeerAccessHash(ctx, "channel", channelID)
		if err != nil {
			return nil, err
		}
		accessHash = hash
	}
	return &tg.InputChannel{ChannelID: channelID, AccessHash: accessHash}, nil
}

func extractUsersAndChatsFromUpdates(upd tg.UpdatesClass) ([]tg.UserClass, []tg.ChatClass) {
	switch u := upd.(type) {
	case *tg.Updates:
		return u.Users, u.Chats
	case *tg.UpdatesCombined:
		return u.Users, u.Chats
	default:
		return nil, nil
	}
}

// AddContact adds or updates a Telegram contact via contacts.addContact (SPEC v2 §4.3).
func (e *Engine) AddContact(ctx context.Context, userID int64, firstName, lastName, phone string) (*store.UserRecord, error) {
	api, _, err := e.api()
	if err != nil {
		return nil, err
	}
	inUser, err := e.resolveInputUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	upd, err := api.ContactsAddContact(WithInteractive(ctx), &tg.ContactsAddContactRequest{
		ID:        inUser,
		FirstName: firstName,
		LastName:  lastName,
		Phone:     phone,
	})
	if err != nil {
		return nil, err
	}
	e.forwardBoxedUpdatesIfUnwrapped(ctx, upd)

	rawUsers, rawChats := extractUsersAndChatsFromUpdates(upd)
	if len(rawUsers) > 0 || len(rawChats) > 0 {
		ents := entitiesFromUsersAndChats(rawUsers, rawChats)
		e.cacheEntities(ctx, ents)
		if usr, ok := ents.Users[userID]; ok && usr != nil {
			rec := mapper.MapTGUser(usr)
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			return &rec, nil
		}
	}
	return nil, nil
}

// DeleteContacts removes Telegram contacts via contacts.deleteContacts (SPEC v2 §4.3).
func (e *Engine) DeleteContacts(ctx context.Context, userIDs []int64) error {
	if len(userIDs) == 0 {
		return nil
	}
	api, _, err := e.api()
	if err != nil {
		return err
	}
	inUsers := make([]tg.InputUserClass, 0, len(userIDs))
	for _, uid := range userIDs {
		inUser, uErr := e.resolveInputUser(ctx, uid)
		if uErr != nil {
			return uErr
		}
		inUsers = append(inUsers, inUser)
	}
	upd, err := api.ContactsDeleteContacts(WithInteractive(ctx), inUsers)
	if err != nil {
		return err
	}
	e.forwardBoxedUpdatesIfUnwrapped(ctx, upd)
	return nil
}

// SetPeerBlocked blocks or unblocks a peer via contacts.block / contacts.unblock, and optionally
// restarts a bot via messages.startBot when unblocking with restartBot=true (SPEC v2 §4.3).
func (e *Engine) SetPeerBlocked(ctx context.Context, peer tgid.Peer, blocked bool, restartBot bool) error {
	api, _, err := e.api()
	if err != nil {
		return err
	}
	inPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return err
	}
	interCtx := WithInteractive(ctx)
	if blocked {
		_, err = api.ContactsBlock(interCtx, &tg.ContactsBlockRequest{ID: inPeer})
		return err
	}
	if _, err = api.ContactsUnblock(interCtx, &tg.ContactsUnblockRequest{ID: inPeer}); err != nil {
		return err
	}
	if restartBot && peer.Kind == tgid.KindUser {
		inBot, uErr := e.resolveInputUser(ctx, peer.PlainID)
		if uErr != nil {
			return uErr
		}
		upd, startErr := api.MessagesStartBot(interCtx, &tg.MessagesStartBotRequest{
			Bot:        inBot,
			Peer:       inPeer,
			RandomID:   randomID(),
			StartParam: "",
		})
		if startErr != nil {
			return startErr
		}
		e.forwardBoxedUpdatesIfUnwrapped(ctx, upd)
	}
	return nil
}

func missingInviteeReason(mi tg.MissingInvitee) string {
	switch {
	case mi.PremiumRequiredForPm:
		return "premium_required_for_pm"
	case mi.PremiumWouldAllowInvite:
		return "premium_required"
	default:
		return "privacy_restricted"
	}
}

func classifyInviteSkipError(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	msg := err.Error()
	switch {
	case tgerr.Is(err, "USER_PRIVACY_RESTRICTED") || strings.Contains(msg, "USER_PRIVACY_RESTRICTED"):
		return "privacy_restricted", true
	case tgerr.Is(err, "USER_ALREADY_PARTICIPANT") || strings.Contains(msg, "USER_ALREADY_PARTICIPANT"):
		return "already_participant", true
	case tgerr.Is(err, "USER_NOT_MUTUAL_CONTACT") || strings.Contains(msg, "USER_NOT_MUTUAL_CONTACT"):
		return "not_mutual_contact", true
	case tgerr.Is(err, "USER_CHANNELS_TOO_MUCH") || strings.Contains(msg, "USER_CHANNELS_TOO_MUCH"):
		return "too_many_channels", true
	case tgerr.Is(err, "USER_KICKED") || strings.Contains(msg, "USER_KICKED"):
		return "user_kicked", true
	case tgerr.Is(err, "USER_BOT") || strings.Contains(msg, "USER_BOT"),
		tgerr.Is(err, "BOTS_TOO_MUCH") || strings.Contains(msg, "BOTS_TOO_MUCH"),
		tgerr.Is(err, "USER_IS_BLOCKED") || strings.Contains(msg, "USER_IS_BLOCKED"),
		tgerr.Is(err, "INPUT_USER_DEACTIVATED") || strings.Contains(msg, "INPUT_USER_DEACTIVATED"),
		tgerr.Is(err, "USERS_TOO_MUCH") || strings.Contains(msg, "USERS_TOO_MUCH"):
		return "not_allowed", true
	default:
		return "", false
	}
}

// InviteGroupUsers invites users into a supergroup/channel (channels.inviteToChannel) or basic group
// (messages.addChatUser), reporting MissingInvitees / privacy skips cleanly and forwarding embedded
// Updates to LateUpdateHook (SPEC v2 §4.3).
func (e *Engine) InviteGroupUsers(ctx context.Context, peer tgid.Peer, userIDs []int64) (GroupInviteResult, error) {
	if len(userIDs) == 0 {
		return GroupInviteResult{Invited: []string{}, Skipped: []GroupInviteSkipped{}}, nil
	}
	api, _, err := e.api()
	if err != nil {
		return GroupInviteResult{}, err
	}
	interCtx := WithInteractive(ctx)

	switch peer.Kind {
	case tgid.KindChannel:
		inCh, err := e.resolveInputChannel(ctx, peer.PlainID)
		if err != nil {
			return GroupInviteResult{}, err
		}
		inUsers := make([]tg.InputUserClass, 0, len(userIDs))
		for _, uid := range userIDs {
			iu, uErr := e.resolveInputUser(ctx, uid)
			if uErr != nil {
				return GroupInviteResult{}, uErr
			}
			inUsers = append(inUsers, iu)
		}
		res, err := api.ChannelsInviteToChannel(interCtx, &tg.ChannelsInviteToChannelRequest{
			Channel: inCh,
			Users:   inUsers,
		})
		if err != nil {
			if len(userIDs) == 1 {
				if reason, ok := classifyInviteSkipError(err); ok {
					return GroupInviteResult{
						Invited: []string{},
						Skipped: []GroupInviteSkipped{{UserID: strconv.FormatInt(userIDs[0], 10), Reason: reason}},
					}, nil
				}
			}
			return GroupInviteResult{}, err
		}
		if res != nil {
			// CRITICAL: MessagesInvitedUsers is not *tg.UpdatesBox; must manually forward Updates to LateUpdateHook.
			e.forwardEmbeddedUpdates(ctx, res.Updates)
		}
		skippedByID := make(map[int64]string)
		skipped := make([]GroupInviteSkipped, 0)
		if res != nil {
			for _, mi := range res.MissingInvitees {
				reason := missingInviteeReason(mi)
				skippedByID[mi.UserID] = reason
				skipped = append(skipped, GroupInviteSkipped{
					UserID: strconv.FormatInt(mi.UserID, 10),
					Reason: reason,
				})
			}
		}
		invited := make([]string, 0, len(userIDs))
		for _, uid := range userIDs {
			if _, isSkipped := skippedByID[uid]; !isSkipped {
				invited = append(invited, strconv.FormatInt(uid, 10))
			}
		}
		return GroupInviteResult{Invited: invited, Skipped: skipped}, nil

	case tgid.KindChat:
		invited := make([]string, 0, len(userIDs))
		skipped := make([]GroupInviteSkipped, 0)
		for _, uid := range userIDs {
			iu, uErr := e.resolveInputUser(ctx, uid)
			if uErr != nil {
				return GroupInviteResult{}, uErr
			}
			res, addErr := api.MessagesAddChatUser(interCtx, &tg.MessagesAddChatUserRequest{
				ChatID:   peer.PlainID,
				UserID:   iu,
				FwdLimit: 0,
			})
			if addErr != nil {
				if reason, ok := classifyInviteSkipError(addErr); ok {
					skipped = append(skipped, GroupInviteSkipped{
						UserID: strconv.FormatInt(uid, 10),
						Reason: reason,
					})
					continue
				}
				return GroupInviteResult{}, addErr
			}
			if res != nil {
				e.forwardEmbeddedUpdates(ctx, res.Updates)
				var matchedMissing *tg.MissingInvitee
				for i := range res.MissingInvitees {
					if res.MissingInvitees[i].UserID == uid {
						matchedMissing = &res.MissingInvitees[i]
						break
					}
				}
				if matchedMissing != nil {
					skipped = append(skipped, GroupInviteSkipped{
						UserID: strconv.FormatInt(uid, 10),
						Reason: missingInviteeReason(*matchedMissing),
					})
					continue
				}
			}
			invited = append(invited, strconv.FormatInt(uid, 10))
		}
		return GroupInviteResult{Invited: invited, Skipped: skipped}, nil

	default:
		return GroupInviteResult{}, fmt.Errorf("mtproto: InviteGroupUsers requires a group or channel peer")
	}
}

// LeaveSession leaves a supergroup/channel (channels.leaveChannel) or basic group
// (messages.deleteChatUser(InputUserSelf)) (SPEC v2 §4.3).
func (e *Engine) LeaveSession(ctx context.Context, peer tgid.Peer) error {
	api, _, err := e.api()
	if err != nil {
		return err
	}
	interCtx := WithInteractive(ctx)
	switch peer.Kind {
	case tgid.KindChannel:
		inCh, err := e.resolveInputChannel(ctx, peer.PlainID)
		if err != nil {
			return err
		}
		upd, err := api.ChannelsLeaveChannel(interCtx, inCh)
		if err != nil {
			return err
		}
		e.forwardBoxedUpdatesIfUnwrapped(ctx, upd)
		return nil
	case tgid.KindChat:
		upd, err := api.MessagesDeleteChatUser(interCtx, &tg.MessagesDeleteChatUserRequest{
			ChatID: peer.PlainID,
			UserID: &tg.InputUserSelf{},
		})
		if err != nil {
			return err
		}
		e.forwardBoxedUpdatesIfUnwrapped(ctx, upd)
		return nil
	default:
		return fmt.Errorf("mtproto: LeaveSession is not supported on private DM peer")
	}
}

// channelCanPinMessages computes whether the authenticated user can pin/unpin messages in a
// supergroup or broadcast channel (Review M8).
func channelCanPinMessages(ch *tg.Channel) bool {
	if ch == nil {
		return false
	}
	if ch.Megagroup {
		return ch.Creator || ch.AdminRights.PinMessages || (!ch.Left && !ch.DefaultBannedRights.PinMessages && !ch.BannedRights.PinMessages)
	}
	// Broadcast channel: creator, or admin with edit_messages or post_messages.
	return ch.Creator || ch.AdminRights.EditMessages || ch.AdminRights.PostMessages
}

// chatCanPinMessages computes whether the authenticated user can pin/unpin messages in a basic group (Review M8).
func chatCanPinMessages(chat *tg.Chat) bool {
	if chat == nil {
		return false
	}
	return chat.Creator || chat.AdminRights.PinMessages || (!chat.Deactivated && !chat.Left && !chat.DefaultBannedRights.PinMessages)
}

// channelCanDeleteMessages computes whether the authenticated user has explicit admin/creator rights
// to delete other members' messages in a supergroup or broadcast channel.
// DefaultBannedRights MUST NEVER grant delete permission.
func channelCanDeleteMessages(ch *tg.Channel) bool {
	if ch == nil {
		return false
	}
	return ch.Creator || ch.AdminRights.DeleteMessages
}

// chatCanDeleteMessages computes whether the authenticated user has explicit creator or admin rights
// to delete other members' messages in a basic group (ordinary members are false).
func chatCanDeleteMessages(chat *tg.Chat) bool {
	if chat == nil {
		return false
	}
	if chat.Creator {
		return true
	}
	if rights, ok := chat.GetAdminRights(); ok && rights.DeleteMessages {
		return true
	}
	return false
}

func (e *Engine) buildConversationFromTGChannel(ctx context.Context, ch *tg.Channel) *store.ConversationRecord {
	if ch == nil || ch.ID <= 0 {
		return nil
	}
	peer, err := tgid.FromChannel(ch.ID)
	if err != nil {
		return nil
	}
	sid := peer.SessionID()
	chatType := contract.ChatTypeSupergroup
	if ch.Broadcast && !ch.Megagroup {
		chatType = contract.ChatTypeChannel
	}
	canonical, all := mapper.ExtractUsernames(ch.Username, ch.Usernames)
	canPost := ch.Creator || ch.AdminRights.PostMessages || (!ch.Left && !ch.DefaultBannedRights.SendMessages && !ch.BannedRights.SendMessages)
	if chatType == contract.ChatTypeChannel {
		canPost = ch.Creator || ch.AdminRights.PostMessages
	}
	conv := store.ConversationRecord{
		SessionID:         sid,
		ChatType:          chatType,
		TGID:              ch.ID,
		Title:             ch.Title,
		Username:          canonical,
		Usernames:         all,
		MemberCount:       ch.ParticipantsCount,
		CanPost:           canPost,
		CanPinMessages:    channelCanPinMessages(ch),
		CanDeleteMessages: channelCanDeleteMessages(ch),
		IsForum:           ch.Forum,
		BoostLevel:        ch.Level,
		AvatarFileID:      e.registerChatAvatar(ctx, sid, ch.Photo),
		UpdatedAt:         time.Now().UnixMilli(),
	}
	return &conv
}

func (e *Engine) buildConversationFromTGChat(ctx context.Context, chat *tg.Chat) *store.ConversationRecord {
	if chat == nil || chat.ID <= 0 {
		return nil
	}
	peer, err := tgid.FromChat(chat.ID)
	if err != nil {
		return nil
	}
	sid := peer.SessionID()
	conv := store.ConversationRecord{
		SessionID:         sid,
		ChatType:          contract.ChatTypeGroup,
		TGID:              chat.ID,
		Title:             chat.Title,
		MemberCount:       chat.ParticipantsCount,
		CanPost:           !chat.Left && !chat.Deactivated && !chat.DefaultBannedRights.SendMessages,
		CanPinMessages:    chatCanPinMessages(chat),
		CanDeleteMessages: chatCanDeleteMessages(chat),
		AvatarFileID:      e.registerChatAvatar(ctx, sid, chat.Photo),
		UpdatedAt:         time.Now().UnixMilli(),
	}
	return &conv
}

// JoinChannel joins a supergroup or broadcast channel via channels.joinChannel (SPEC v2 §4.3 / Layer 237).
// Handles MessagesChatInviteJoinResultOk (forwarding embedded Updates to LateUpdateHook),
// MessagesChatInviteJoinResultWebView (returning verification_required with botID/botUsername, NO url),
// and INVITE_REQUEST_SENT RPC errors (returning request_sent cleanly).
func (e *Engine) JoinChannel(ctx context.Context, peer tgid.Peer) (JoinChannelResult, error) {
	if peer.Kind != tgid.KindChannel {
		return JoinChannelResult{}, fmt.Errorf("mtproto: JoinChannel requires a supergroup or channel peer")
	}
	api, _, err := e.api()
	if err != nil {
		return JoinChannelResult{}, err
	}
	inCh, err := e.resolveInputChannel(ctx, peer.PlainID)
	if err != nil {
		return JoinChannelResult{}, err
	}
	res, err := api.ChannelsJoinChannel(WithInteractive(ctx), &tg.ChannelsJoinChannelRequest{
		Channel: inCh,
	})
	if err != nil {
		if tgerr.Is(err, "INVITE_REQUEST_SENT") || strings.Contains(err.Error(), "INVITE_REQUEST_SENT") {
			return JoinChannelResult{Status: "request_sent"}, nil
		}
		if tgerr.Is(err, "USER_ALREADY_PARTICIPANT") || strings.Contains(err.Error(), "USER_ALREADY_PARTICIPANT") {
			return JoinChannelResult{Status: "joined"}, nil
		}
		return JoinChannelResult{}, err
	}

	switch v := res.(type) {
	case *tg.MessagesChatInviteJoinResultOk:
		// CRITICAL: MessagesChatInviteJoinResultOk is not *tg.UpdatesBox; manually forward Updates to LateUpdateHook.
		e.forwardEmbeddedUpdates(ctx, v.Updates)
		var conv *store.ConversationRecord
		rawUsers, rawChats := extractUsersAndChatsFromUpdates(v.Updates)
		if len(rawUsers) > 0 || len(rawChats) > 0 {
			ents := entitiesFromUsersAndChats(rawUsers, rawChats)
			e.cacheEntities(ctx, ents)
			if ch, ok := ents.Channels[peer.PlainID]; ok && ch != nil {
				conv = e.buildConversationFromTGChannel(ctx, ch)
			}
		}
		return JoinChannelResult{
			Status: "joined",
			Conv:   conv,
		}, nil

	case *tg.MessagesChatInviteJoinResultWebView:
		ents := entitiesFromUsersAndChats(v.Users, nil)
		e.cacheEntities(ctx, ents)
		botUsername := ""
		if botUser, ok := ents.Users[v.BotID]; ok && botUser != nil {
			botUsername, _ = mapper.ExtractUsernames(botUser.Username, botUser.Usernames)
		}
		return JoinChannelResult{
			Status:      "verification_required",
			BotID:       strconv.FormatInt(v.BotID, 10),
			BotUsername: botUsername,
		}, nil

	default:
		return JoinChannelResult{}, fmt.Errorf("mtproto: unexpected channels.joinChannel result %T", res)
	}
}

func mapReportReason(reason string) (tg.ReportReasonClass, error) {
	switch reason {
	case "spam":
		return &tg.InputReportReasonSpam{}, nil
	case "violence":
		return &tg.InputReportReasonViolence{}, nil
	case "pornography":
		return &tg.InputReportReasonPornography{}, nil
	case "child_abuse":
		return &tg.InputReportReasonChildAbuse{}, nil
	case "copyright":
		return &tg.InputReportReasonCopyright{}, nil
	case "fake":
		return &tg.InputReportReasonFake{}, nil
	case "other":
		return &tg.InputReportReasonOther{}, nil
	default:
		return nil, fmt.Errorf("unsupported report reason %q", reason)
	}
}

// ReportPeer reports a user, bot, group, supergroup, or channel via account.reportPeer (SPEC v2 §4.3).
func (e *Engine) ReportPeer(ctx context.Context, peer tgid.Peer, reason string, message string) error {
	tgReason, err := mapReportReason(reason)
	if err != nil {
		return err
	}
	api, _, err := e.api()
	if err != nil {
		return err
	}
	inPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return err
	}
	_, err = api.AccountReportPeer(WithInteractive(ctx), &tg.AccountReportPeerRequest{
		Peer:    inPeer,
		Reason:  tgReason,
		Message: message,
	})
	return err
}

// ReportMessages runs one step of Telegram's multi-step message report flow via messages.report (SPEC v2 §4.3).
func (e *Engine) ReportMessages(ctx context.Context, peer tgid.Peer, msgIDs []int64, option []byte, message string) (MessageReportResult, error) {
	if len(msgIDs) == 0 {
		return MessageReportResult{}, fmt.Errorf("mtproto: messageIDs must be non-empty")
	}
	api, _, err := e.api()
	if err != nil {
		return MessageReportResult{}, err
	}
	inPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return MessageReportResult{}, err
	}
	ids := make([]int, len(msgIDs))
	for i, id := range msgIDs {
		ids[i] = int(id)
	}
	if option == nil {
		option = []byte{}
	}
	res, err := api.MessagesReport(WithInteractive(ctx), &tg.MessagesReportRequest{
		Peer:    inPeer,
		ID:      ids,
		Option:  option,
		Message: message,
	})
	if err != nil {
		return MessageReportResult{}, err
	}
	switch v := res.(type) {
	case *tg.ReportResultChooseOption:
		opts := make([]MessageReportOption, 0, len(v.Options))
		for _, o := range v.Options {
			opts = append(opts, MessageReportOption{
				Text:   o.Text,
				Option: base64.StdEncoding.EncodeToString(o.Option),
			})
		}
		return MessageReportResult{
			Status:  "choose_option",
			Title:   v.Title,
			Options: opts,
		}, nil
	case *tg.ReportResultAddComment:
		out := MessageReportResult{
			Status:          "add_comment",
			CommentOptional: v.Optional,
		}
		if len(v.Option) > 0 {
			out.Option = base64.StdEncoding.EncodeToString(v.Option)
		}
		return out, nil
	case *tg.ReportResultReported:
		return MessageReportResult{
			Status: "reported",
		}, nil
	default:
		return MessageReportResult{}, fmt.Errorf("mtproto: unexpected messages.report result %T", res)
	}
}

// ForwardMessages forwards one or more messages via messages.forwardMessages without requiring
// source messages to exist in local SQLite coverage (SPEC v2 §4.3).
func (e *Engine) ForwardMessages(ctx context.Context, fromPeer, toPeer tgid.Peer, toSubsessionID string, msgIDs []int64) (int, error) {
	if len(msgIDs) == 0 {
		return 0, fmt.Errorf("mtproto: messageIDs must be non-empty")
	}
	api, _, err := e.api()
	if err != nil {
		return 0, err
	}
	fromInputPeer, err := e.resolveInputPeer(ctx, fromPeer)
	if err != nil {
		return 0, err
	}
	toInputPeer, err := e.resolveInputPeer(ctx, toPeer)
	if err != nil {
		return 0, err
	}
	ids := make([]int, len(msgIDs))
	randIDs := make([]int64, len(msgIDs))
	for i, id := range msgIDs {
		ids[i] = int(id)
		randIDs[i] = randomID()
	}
	tgReq := &tg.MessagesForwardMessagesRequest{
		FromPeer: fromInputPeer,
		ID:       ids,
		RandomID: randIDs,
		ToPeer:   toInputPeer,
	}
	if toSubsessionID != "" {
		if tid, _, pErr := tgid.ParseTopicSubsessionID(toSubsessionID); pErr == nil && tid > 1 {
			tgReq.SetTopMsgID(tid)
		}
	}
	upd, err := api.MessagesForwardMessages(WithInteractive(ctx), tgReq)
	if err != nil {
		return 0, err
	}
	e.forwardBoxedUpdatesIfUnwrapped(ctx, upd)

	count := 0
	for _, item := range extractUpdateItems(upd) {
		switch item.(type) {
		case *tg.UpdateNewMessage, *tg.UpdateNewChannelMessage:
			count++
		}
	}
	if count == 0 {
		for _, item := range extractUpdateItems(upd) {
			if _, ok := item.(*tg.UpdateMessageID); ok {
				count++
			}
		}
	}
	if count == 0 {
		count = len(msgIDs)
	}
	return count, nil
}

// UpdatePinnedMessage pins or unpins a message via messages.updatePinnedMessage (SPEC v2 §4.3).
func (e *Engine) UpdatePinnedMessage(ctx context.Context, peer tgid.Peer, msgID int64, unpin, silent bool) error {
	if msgID <= 0 {
		return fmt.Errorf("mtproto: msgID must be positive")
	}
	api, _, err := e.api()
	if err != nil {
		return err
	}
	inPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return err
	}
	upd, err := api.MessagesUpdatePinnedMessage(WithInteractive(ctx), &tg.MessagesUpdatePinnedMessageRequest{
		Silent: silent,
		Unpin:  unpin,
		Peer:   inPeer,
		ID:     int(msgID),
	})
	if err != nil {
		return err
	}
	e.forwardBoxedUpdatesIfUnwrapped(ctx, upd)
	return nil
}

// ShareContact sends a contact card via messages.sendMedia + InputMediaContact (SPEC v2 §4.3).
func (e *Engine) ShareContact(ctx context.Context, toPeer tgid.Peer, toSubsessionID string, phone, firstName, lastName string) error {
	if strings.TrimSpace(phone) == "" {
		return fmt.Errorf("mtproto: phone number is required to share contact")
	}
	api, _, err := e.api()
	if err != nil {
		return err
	}
	toInputPeer, err := e.resolveInputPeer(ctx, toPeer)
	if err != nil {
		return err
	}
	tgReq := &tg.MessagesSendMediaRequest{
		Peer: toInputPeer,
		Media: &tg.InputMediaContact{
			PhoneNumber: phone,
			FirstName:   firstName,
			LastName:    lastName,
		},
		RandomID: randomID(),
	}
	if rt := buildReplyTo(toSubsessionID, 0, nil); rt != nil {
		tgReq.SetReplyTo(rt)
	}
	upd, err := api.MessagesSendMedia(WithInteractive(ctx), tgReq)
	if err != nil {
		return err
	}
	e.forwardBoxedUpdatesIfUnwrapped(ctx, upd)
	return nil
}

// resolveChannelMembershipFallback queries channels.getChannels when UpdateChannel arrives without
// a *tg.Channel in tg.Entities (CRITICAL Opus R3 #6: gotd tg.Entities omits *tg.ChannelForbidden).
// Returns (left, conv, resolved). resolved==false means a transient error occurred and caller must skip.
func (e *Engine) resolveChannelMembershipFallback(ctx context.Context, channelID int64) (left bool, conv *store.ConversationRecord, resolved bool) {
	api, _, err := e.api()
	if err != nil {
		return false, nil, false
	}
	inCh, err := e.resolveInputChannel(ctx, channelID)
	if err != nil {
		return false, nil, false
	}
	res, err := api.ChannelsGetChannels(ctx, []tg.InputChannelClass{inCh})
	if err != nil {
		msg := err.Error()
		if tgerr.Is(err, "CHANNEL_PRIVATE") || tgerr.Is(err, "CHANNEL_INVALID") ||
			strings.Contains(msg, "CHANNEL_PRIVATE") || strings.Contains(msg, "CHANNEL_INVALID") {
			return true, nil, true
		}
		e.logger.Debug().Err(err).Int64("channel_id", channelID).Msg("channels.getChannels fallback failed on UpdateChannel")
		return false, nil, false
	}
	var chats []tg.ChatClass
	switch v := res.(type) {
	case *tg.MessagesChats:
		chats = v.Chats
	case *tg.MessagesChatsSlice:
		chats = v.Chats
	}
	for _, cc := range chats {
		switch c := cc.(type) {
		case *tg.ChannelForbidden:
			if c != nil && c.ID == channelID {
				return true, nil, true
			}
		case *tg.Channel:
			if c != nil && c.ID == channelID {
				e.cacheEntities(ctx, entitiesFromUsersAndChats(nil, []tg.ChatClass{c}))
				if c.Left {
					return true, nil, true
				}
				return false, e.buildConversationFromTGChannel(ctx, c), true
			}
		}
	}
	return true, nil, true
}

// resolveChatMembershipFallback queries messages.getChats when UpdateChat arrives without a *tg.Chat
// in tg.Entities (Opus R3 #6).
func (e *Engine) resolveChatMembershipFallback(ctx context.Context, chatID int64) (left bool, conv *store.ConversationRecord, resolved bool) {
	api, _, err := e.api()
	if err != nil {
		return false, nil, false
	}
	res, err := api.MessagesGetChats(ctx, []int64{chatID})
	if err != nil {
		msg := err.Error()
		if tgerr.Is(err, "CHAT_ID_INVALID") || tgerr.Is(err, "CHAT_FORBIDDEN") ||
			strings.Contains(msg, "CHAT_ID_INVALID") || strings.Contains(msg, "CHAT_FORBIDDEN") {
			return true, nil, true
		}
		e.logger.Debug().Err(err).Int64("chat_id", chatID).Msg("messages.getChats fallback failed on UpdateChat")
		return false, nil, false
	}
	var chats []tg.ChatClass
	switch v := res.(type) {
	case *tg.MessagesChats:
		chats = v.Chats
	case *tg.MessagesChatsSlice:
		chats = v.Chats
	}
	for _, cc := range chats {
		switch c := cc.(type) {
		case *tg.ChatForbidden:
			if c != nil && c.ID == chatID {
				return true, nil, true
			}
		case *tg.ChatEmpty:
			if c != nil && c.ID == chatID {
				return true, nil, true
			}
		case *tg.Chat:
			if c != nil && c.ID == chatID {
				if c.Left || c.Deactivated {
					return true, nil, true
				}
				return false, e.buildConversationFromTGChat(ctx, c), true
			}
		}
	}
	return true, nil, true
}
