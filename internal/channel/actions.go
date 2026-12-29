package channel

import (
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"strconv"
	"strings"

	morningchannel "github.com/vibeidle/morning/pkg/channel"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/errors"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func (u *UserService) invalidatePeerProfileCache(peerID string) {
	if peerID == "" {
		return
	}
	u.profileCacheMu.Lock()
	delete(u.profileCache, peerID)
	u.profileCacheMu.Unlock()
}

func (u *UserService) invalidateSessionInspectorCaches(sessionID string) {
	if sessionID == "" {
		return
	}
	prefix := sessionID + "\x00"
	// Strict lock order: pinnedCacheMu -> profileCacheMu.
	u.pinnedCacheMu.Lock()
	for k := range u.pinnedCache {
		if strings.HasPrefix(k, prefix) {
			delete(u.pinnedCache, k)
		}
	}
	u.profileCacheMu.Lock()
	delete(u.profileCache, sessionID)
	u.profileCacheMu.Unlock()
	u.pinnedCacheMu.Unlock()

	u.onlineCountMu.Lock()
	delete(u.onlineCountCache, sessionID)
	u.onlineCountMu.Unlock()

	u.sharedCountsMu.Lock()
	for k := range u.sharedCountsCache {
		if strings.HasPrefix(k, prefix) {
			delete(u.sharedCountsCache, k)
		}
	}
	u.sharedCountsMu.Unlock()
}

// transitionToLeft preserves all local messages, transitions a conversation to membership='left'
// inside dirDeltaMu, emits sync.delta{RemovedGroupIDs} ONLY when previously joined, invalidates
// caches, and emits telegram.session_state.updated { sessionID, changed: ["membership"] } (SPEC v2 §2.3).
func (u *UserService) transitionToLeft(ctx context.Context, sessionID string) error {
	var (
		pending      []model.SyncDelta
		stateChanged bool
	)
	left := contract.MembershipLeft
	u.dirDeltaMu.Lock()
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		prev, existed, gErr := u.store.GetConversation(txCtx, sessionID)
		if gErr != nil {
			return gErr
		}
		if !existed {
			return nil
		}
		if prev.Membership != contract.MembershipLeft {
			stateChanged = true
		}
		seqChanged, upErr := u.store.UpdateConversationProfile(txCtx, store.ConversationProfilePatch{
			SessionID:  sessionID,
			Membership: &left,
			UpdatedAt:  u.now().UnixMilli(),
		})
		if upErr != nil {
			return upErr
		}
		if seqChanged {
			seq, seqErr := u.store.DirectorySeq(txCtx)
			if seqErr != nil {
				return seqErr
			}
			stored, ok, sErr := u.store.GetConversation(txCtx, sessionID)
			if sErr != nil {
				return sErr
			}
			if !ok {
				stored = prev
				stored.Membership = left
			}
			delta, dErr := u.buildConversationSyncDelta(txCtx, seq, prev, true, stored)
			if dErr != nil {
				return dErr
			}
			pending = append(pending, delta)
		}
		return nil
	})
	if err == nil && len(pending) > 0 {
		u.enqueueSyncDeltas(pending)
	}
	if err == nil && stateChanged {
		u.bumpRightsGenAndInvalidate(sessionID)
	}
	u.invalidateSessionInspectorCaches(sessionID)
	u.dirDeltaMu.Unlock()
	if err != nil {
		return err
	}
	if stateChanged {
		u.emitSessionStateUpdated(ctx, sessionID, "", []string{"membership"})
	}
	return nil
}

// --- MTProto Real-Time Update Handlers (SPEC v2 §4.5 & Opus R3 #6) ---

// onChannelMembership handles tg.UpdateChannel and tg.UpdateChat external membership changes.
// Review M1 & M2: Uses single atomic ensureConversationJoined with asyncTrack=true so gotd's
// internalState.Run loop NEVER deadlocks on Manager.TrackChannel and concurrent join paths
// never double-insert or skip directory_seq.
func (u *UserService) onChannelMembership(ctx context.Context, sessionID string, left bool, conv *store.ConversationRecord) error {
	if sessionID == "" {
		return nil
	}
	if left {
		return u.transitionToLeftIfJoined(ctx, sessionID)
	}
	_, err := u.ensureConversationJoined(ctx, sessionID, conv, conv != nil, true)
	if err != nil && errors.Is(err, errors.ErrNotFound) {
		return nil
	}
	return err
}

func (u *UserService) transitionToLeftIfJoined(ctx context.Context, sessionID string) error {
	var (
		pending      []model.SyncDelta
		stateChanged bool
	)
	left := contract.MembershipLeft
	u.dirDeltaMu.Lock()
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		prev, existed, gErr := u.store.GetConversation(txCtx, sessionID)
		if gErr != nil {
			return gErr
		}
		if !existed || prev.Membership != contract.MembershipJoined {
			return nil
		}
		stateChanged = true
		seqChanged, upErr := u.store.UpdateConversationProfile(txCtx, store.ConversationProfilePatch{
			SessionID:  sessionID,
			Membership: &left,
			UpdatedAt:  u.now().UnixMilli(),
		})
		if upErr != nil {
			return upErr
		}
		if seqChanged {
			seq, seqErr := u.store.DirectorySeq(txCtx)
			if seqErr != nil {
				return seqErr
			}
			stored, ok, sErr := u.store.GetConversation(txCtx, sessionID)
			if sErr != nil {
				return sErr
			}
			if !ok {
				stored = prev
				stored.Membership = left
			}
			delta, dErr := u.buildConversationSyncDelta(txCtx, seq, prev, true, stored)
			if dErr != nil {
				return dErr
			}
			pending = append(pending, delta)
		}
		return nil
	})
	if err == nil && len(pending) > 0 {
		u.enqueueSyncDeltas(pending)
	}
	if stateChanged {
		u.invalidateSessionInspectorCaches(sessionID)
	}
	u.dirDeltaMu.Unlock()
	if err != nil {
		return err
	}
	if stateChanged {
		u.emitSessionStateUpdated(ctx, sessionID, "", []string{"membership"})
	}
	return nil
}

// onNotifySettings handles tg.UpdateNotifySettings (*tg.NotifyPeer only; SPEC v2 §4.5).
// Updates conversations.muted / mute_until WITHOUT bumping directory_seq, invalidates profileCache,
// and emits telegram.session_state.updated { sessionID, changed: ["mute"] } ONLY if mute state changed.
func (u *UserService) onNotifySettings(ctx context.Context, sessionID string, muted bool, muteUntil int64) error {
	if sessionID == "" {
		return nil
	}
	now := u.now()
	effectiveMuted := muted
	if muteUntil > 0 {
		effectiveMuted = muteUntil > now.Unix()
	}

	var changed bool
	u.dirDeltaMu.Lock()
	conv, exists, err := u.store.GetConversation(ctx, sessionID)
	if err != nil {
		u.dirDeltaMu.Unlock()
		return err
	}
	if exists {
		prevMuted := conv.EffectiveMuted(now)
		prevMuteUntil := conv.MuteUntil
		if prevMuted != effectiveMuted || prevMuteUntil != muteUntil {
			if _, upErr := u.store.UpdateConversationProfile(ctx, store.ConversationProfilePatch{
				SessionID: sessionID,
				Muted:     &effectiveMuted,
				MuteUntil: &muteUntil,
				UpdatedAt: now.UnixMilli(),
			}); upErr != nil {
				u.dirDeltaMu.Unlock()
				return upErr
			}
			u.bumpMuteGenAndInvalidate(sessionID)
			changed = true
		}
	}
	u.dirDeltaMu.Unlock()

	if changed {
		u.emitSessionStateUpdated(ctx, sessionID, "", []string{"mute"})
	}
	return nil
}

// onPeerBlocked handles tg.UpdatePeerBlocked (main blocklist only; SPEC v2 §4.5).
// Updates users.is_blocked WITHOUT bumping directory_seq, invalidates profileCache,
// and emits telegram.session_state.updated { peerID, changed: ["block"] } ONLY if is_blocked changed.
func (u *UserService) onPeerBlocked(ctx context.Context, peerID string, blocked bool) error {
	if peerID == "" {
		return nil
	}
	var changed bool
	u.dirDeltaMu.Lock()
	usr, exists, err := u.store.GetUser(ctx, peerID)
	if err != nil {
		u.dirDeltaMu.Unlock()
		return err
	}
	if exists && usr.IsBlocked != blocked {
		if _, upErr := u.store.UpdateUserProfile(ctx, store.UserProfilePatch{
			UserID:    peerID,
			IsBlocked: &blocked,
			UpdatedAt: u.now().UnixMilli(),
		}); upErr != nil {
			u.dirDeltaMu.Unlock()
			return upErr
		}
		u.bumpBlockGenAndInvalidate(peerID)
		changed = true
	}
	u.dirDeltaMu.Unlock()

	if changed {
		u.emitSessionStateUpdated(ctx, "", peerID, []string{"block"})
	}
	return nil
}

// onReadOutbox handles tg.UpdateReadHistoryOutbox / tg.UpdateReadChannelOutbox.
// Monotonically advances conversations.read_outbox_max_id WITHOUT bumping directory_seq
// and emits telegram.session_state.updated { sessionID, changed: ["read_outbox"] } when advanced.
func (u *UserService) onReadOutbox(ctx context.Context, sessionID string, maxID int64) error {
	if sessionID == "" || maxID <= 0 {
		return nil
	}
	advanced, err := u.store.AdvanceReadOutboxMaxID(ctx, sessionID, maxID)
	if err != nil {
		return err
	}
	if advanced {
		u.emitSessionStateUpdated(ctx, sessionID, "", []string{"read_outbox"})
	}
	return nil
}

// --- PR #2b Write Tool Handlers (SPEC v2 §4.3) ---

func (u *UserService) handlePeerNotifySet(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID string `json:"sessionID"`
		Muted     bool   `json:"muted"`
		MuteUntil int64  `json:"muteUntil,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.notify_set arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	sessionID := peer.SessionID()

	muteUntil := req.MuteUntil
	if !req.Muted {
		muteUntil = 0
	} else if muteUntil <= 0 || muteUntil > mtproto.MuteForeverSeconds {
		muteUntil = mtproto.MuteForeverSeconds
	}

	execCtx := morningchannel.Detach(ctx)
	if peer.Kind == tgid.KindUser && peer.PlainID != u.selfUserID() {
		if _, hashErr := u.ensureNonMinUserHash(execCtx, peer.PlainID, "", ""); hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
	}

	if err := u.backend.SetNotifySettings(execCtx, peer, req.Muted, muteUntil); err != nil {
		return u.failUserCall(call, err, nil)
	}

	now := u.now()
	effectiveMuted := req.Muted && (muteUntil == 0 || muteUntil > now.Unix())
	var stateChanged bool
	u.dirDeltaMu.Lock()
	conv, exists, gErr := u.store.GetConversation(execCtx, sessionID)
	if gErr != nil {
		u.dirDeltaMu.Unlock()
		return errors.ErrInternal.Wrap(gErr, "Failed to read conversation for peer.notify_set.")
	}
	if exists {
		prevMuted := conv.EffectiveMuted(now)
		prevMuteUntil := conv.MuteUntil
		if prevMuted != effectiveMuted || prevMuteUntil != muteUntil {
			if _, upErr := u.store.UpdateConversationProfile(execCtx, store.ConversationProfilePatch{
				SessionID: sessionID,
				Muted:     &effectiveMuted,
				MuteUntil: &muteUntil,
				UpdatedAt: now.UnixMilli(),
			}); upErr != nil {
				u.dirDeltaMu.Unlock()
				return errors.ErrInternal.Wrap(upErr, "Failed to persist conversation mute state.")
			}
			stateChanged = true
		}
	}
	u.bumpMuteGenAndInvalidate(sessionID)
	u.dirDeltaMu.Unlock()

	if stateChanged {
		u.emitSessionStateUpdated(execCtx, sessionID, "", []string{"mute"})
	}
	return call.JSON(map[string]any{
		"ok":        true,
		"sessionID": sessionID,
		"muted":     effectiveMuted,
		"muteUntil": muteUntil,
	})
}

func (u *UserService) handleContactManage(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		Action          string `json:"action"`
		UserID          string `json:"userID"`
		SourceSessionID string `json:"sourceSessionID,omitempty"`
		SourceMessageID string `json:"sourceMessageID,omitempty"`
		FirstName       string `json:"firstName,omitempty"`
		LastName        string `json:"lastName,omitempty"`
		Phone           string `json:"phone,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid contact.manage arguments.")
	}
	if req.Action != "add" && req.Action != "delete" {
		return errors.ErrInvalidArgument.New("contact.manage action must be 'add' or 'delete'.")
	}
	peer, err := tgid.ParseSessionID(req.UserID)
	if err != nil || peer.Kind != tgid.KindUser {
		return errors.ErrInvalidArgument.New("contact.manage requires a valid Telegram userID.")
	}
	userID := peer.SessionID()

	execCtx := morningchannel.Detach(ctx)
	resolvedUser, hashErr := u.ensureNonMinUserHash(execCtx, peer.PlainID, req.SourceSessionID, req.SourceMessageID)
	if hashErr != nil {
		return u.failUserCall(call, hashErr, nil)
	}

	var addedUser *store.UserRecord
	firstName := strings.TrimSpace(req.FirstName)
	lastName := strings.TrimSpace(req.LastName)
	phone := strings.TrimSpace(req.Phone)

	switch req.Action {
	case "add":
		if firstName == "" {
			if existing, ok, _ := u.store.GetUser(execCtx, userID); ok {
				if existing.FirstName != "" {
					firstName = existing.FirstName
					if lastName == "" {
						lastName = existing.LastName
					}
				} else if existing.Username != "" {
					firstName = existing.Username
				}
				if phone == "" {
					phone = existing.Phone
				}
			}
		}
		if firstName == "" && resolvedUser != nil {
			if resolvedUser.FirstName != "" {
				firstName = resolvedUser.FirstName
				if lastName == "" {
					lastName = resolvedUser.LastName
				}
			} else if resolvedUser.Username != "" {
				firstName = resolvedUser.Username
			}
			if phone == "" {
				phone = resolvedUser.Phone
			}
		}
		if firstName == "" {
			firstName = userID
		}
		addedUser, err = u.backend.AddContact(execCtx, peer.PlainID, firstName, lastName, phone)
		if err != nil {
			return u.failUserCall(call, err, nil)
		}
	case "delete":
		if err := u.backend.DeleteContacts(execCtx, []int64{peer.PlainID}); err != nil {
			return u.failUserCall(call, err, nil)
		}
	}

	nowMS := u.now().UnixMilli()
	var (
		pendingDeltas []model.SyncDelta
		stateChanged  bool
	)
	u.dirDeltaMu.Lock()
	txErr := u.store.WithTx(execCtx, func(txCtx context.Context) error {
		prev, existed, gErr := u.store.GetUser(txCtx, userID)
		if gErr != nil {
			return gErr
		}
		var seqChanged bool
		switch req.Action {
		case "add":
			isContact := true
			if !existed {
				rec := store.UserRecord{
					UserID:    userID,
					FirstName: firstName,
					LastName:  lastName,
					Phone:     phone,
					IsContact: true,
					UpdatedAt: nowMS,
				}
				if resolvedUser != nil {
					rec = *resolvedUser
					rec.UserID = userID
					rec.IsContact = true
					if firstName != "" {
						rec.FirstName = firstName
					}
					if lastName != "" {
						rec.LastName = lastName
					}
					if phone != "" {
						rec.Phone = phone
					}
					rec.UpdatedAt = nowMS
				}
				if addedUser != nil {
					if addedUser.FirstName != "" {
						rec.FirstName = addedUser.FirstName
					}
					if addedUser.LastName != "" {
						rec.LastName = addedUser.LastName
					}
					if addedUser.Phone != "" {
						rec.Phone = addedUser.Phone
					}
					if addedUser.Username != "" {
						rec.Username = addedUser.Username
					}
					if len(addedUser.Usernames) > 0 {
						rec.Usernames = addedUser.Usernames
					}
					if addedUser.AvatarFileID != "" {
						rec.AvatarFileID = addedUser.AvatarFileID
					}
					rec.IsMutualContact = addedUser.IsMutualContact
				}
				seqChanged, err = u.store.UpsertUser(txCtx, rec)
				stateChanged = true
			} else {
				patch := store.UserProfilePatch{
					UserID:    userID,
					IsContact: &isContact,
					UpdatedAt: nowMS,
				}
				if firstName != "" {
					fn := firstName
					patch.FirstName = &fn
				}
				if req.LastName != "" || lastName != "" {
					ln := lastName
					patch.LastName = &ln
				}
				if phone != "" {
					ph := phone
					patch.Phone = &ph
				}
				if addedUser != nil {
					if addedUser.Username != "" {
						un := addedUser.Username
						patch.Username = &un
					}
					if len(addedUser.Usernames) > 0 {
						uns := addedUser.Usernames
						patch.Usernames = &uns
					}
					if addedUser.AvatarFileID != "" {
						av := addedUser.AvatarFileID
						patch.AvatarFileID = &av
					}
					im := addedUser.IsMutualContact
					patch.IsMutualContact = &im
				}
				seqChanged, err = u.store.UpdateUserProfile(txCtx, patch)
				stateChanged = !prev.IsContact || prev.FirstName != firstName || (lastName != "" && prev.LastName != lastName) || (phone != "" && prev.Phone != phone)
			}
			if err != nil {
				return err
			}

		case "delete":
			if existed {
				isContact := false
				isMutual := false
				seqChanged, err = u.store.UpdateUserProfile(txCtx, store.UserProfilePatch{
					UserID:          userID,
					IsContact:       &isContact,
					IsMutualContact: &isMutual,
					UpdatedAt:       nowMS,
				})
				if err != nil {
					return err
				}
				stateChanged = prev.IsContact
			}
		}

		if seqChanged {
			seq, sErr := u.store.DirectorySeq(txCtx)
			if sErr != nil {
				return sErr
			}
			storedUser, ok, uErr := u.store.GetUser(txCtx, userID)
			if uErr != nil {
				return uErr
			}
			if !ok {
				storedUser = store.UserRecord{UserID: userID}
			}
			delta, dErr := u.buildUserSyncDelta(txCtx, seq, storedUser)
			if dErr != nil {
				return dErr
			}
			pendingDeltas = append(pendingDeltas, delta)
		}
		return nil
	})
	if txErr == nil && len(pendingDeltas) > 0 {
		u.enqueueSyncDeltas(pendingDeltas)
	}
	u.bumpContactGenAndInvalidate(userID)
	u.dirDeltaMu.Unlock()
	if txErr != nil {
		return errors.ErrInternal.Wrap(txErr, "Failed to update local contact state.")
	}
	if stateChanged {
		u.emitSessionStateUpdated(execCtx, "", userID, []string{"profile"})
	}

	return call.JSON(map[string]any{
		"ok":        true,
		"action":    req.Action,
		"userID":    userID,
		"isContact": req.Action == "add",
	})
}

func (u *UserService) handlePeerBlock(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		PeerID          string `json:"peerID"`
		SourceSessionID string `json:"sourceSessionID,omitempty"`
		SourceMessageID string `json:"sourceMessageID,omitempty"`
		Blocked         bool   `json:"blocked"`
		RestartBot      bool   `json:"restartBot,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.block arguments.")
	}
	peer, err := tgid.ParseSessionID(req.PeerID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid peerID.")
	}
	peerID := peer.SessionID()

	execCtx := morningchannel.Detach(ctx)
	var resolvedUser *store.UserRecord
	if peer.Kind == tgid.KindUser && peer.PlainID != u.selfUserID() {
		ru, hashErr := u.ensureNonMinUserHash(execCtx, peer.PlainID, req.SourceSessionID, req.SourceMessageID)
		if hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
		resolvedUser = ru
	}

	if err := u.backend.SetPeerBlocked(execCtx, peer, req.Blocked, req.RestartBot); err != nil {
		return u.failUserCall(call, err, nil)
	}

	nowMS := u.now().UnixMilli()
	var (
		stateChanged  bool
		pendingDeltas []model.SyncDelta
	)
	u.dirDeltaMu.Lock()
	txErr := u.store.WithTx(execCtx, func(txCtx context.Context) error {
		if peer.Kind != tgid.KindUser {
			stateChanged = true
			return nil
		}
		prev, existed, gErr := u.store.GetUser(txCtx, peerID)
		if gErr != nil {
			return gErr
		}
		if existed {
			if prev.IsBlocked != req.Blocked {
				// UpdateUserProfile does NOT bump directory_seq for is_blocked.
				if _, upErr := u.store.UpdateUserProfile(txCtx, store.UserProfilePatch{
					UserID:    peerID,
					IsBlocked: &req.Blocked,
					UpdatedAt: nowMS,
				}); upErr != nil {
					return upErr
				}
				stateChanged = true
			}
		} else if resolvedUser != nil {
			rec := *resolvedUser
			rec.UserID = peerID
			rec.IsBlocked = req.Blocked
			rec.UpdatedAt = nowMS
			seqChanged, upErr := u.store.UpsertUser(txCtx, rec)
			if upErr != nil {
				return upErr
			}
			stateChanged = true
			if seqChanged {
				seq, sErr := u.store.DirectorySeq(txCtx)
				if sErr != nil {
					return sErr
				}
				d, dErr := u.buildUserSyncDelta(txCtx, seq, rec)
				if dErr != nil {
					return dErr
				}
				pendingDeltas = append(pendingDeltas, d)
			}
		} else {
			stateChanged = true
		}
		return nil
	})
	if txErr == nil && len(pendingDeltas) > 0 {
		u.enqueueSyncDeltas(pendingDeltas)
	}
	u.bumpBlockGenAndInvalidate(peerID)
	u.dirDeltaMu.Unlock()
	if txErr != nil {
		return errors.ErrInternal.Wrap(txErr, "Failed to persist peer block state.")
	}
	if stateChanged || (!req.Blocked && req.RestartBot) {
		u.emitSessionStateUpdated(execCtx, "", peerID, []string{"block"})
	}

	return call.JSON(map[string]any{
		"ok":           true,
		"peerID":       peerID,
		"blocked":      req.Blocked,
		"botRestarted": !req.Blocked && req.RestartBot && peer.Kind == tgid.KindUser,
	})
}

func (u *UserService) handleGroupInvite(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID string   `json:"sessionID"`
		UserIDs   []string `json:"userIDs"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid group.invite arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil || (peer.Kind != tgid.KindChannel && peer.Kind != tgid.KindChat) {
		return errors.ErrInvalidArgument.New("group.invite requires a group, supergroup, or channel sessionID.")
	}
	if len(req.UserIDs) == 0 {
		return errors.ErrInvalidArgument.New("group.invite requires at least one userID.")
	}

	seen := make(map[int64]struct{}, len(req.UserIDs))
	targetUIDs := make([]int64, 0, len(req.UserIDs))
	for _, raw := range req.UserIDs {
		up, pErr := tgid.ParseSessionID(raw)
		if pErr != nil || up.Kind != tgid.KindUser {
			return errors.ErrInvalidArgument.Newf("Invalid userID %q.", raw)
		}
		if _, dup := seen[up.PlainID]; dup {
			continue
		}
		seen[up.PlainID] = struct{}{}
		targetUIDs = append(targetUIDs, up.PlainID)
	}

	execCtx := morningchannel.Detach(ctx)
	selfID := u.selfUserID()
	for _, uid := range targetUIDs {
		if uid == selfID {
			continue
		}
		if _, hashErr := u.ensureNonMinUserHash(execCtx, uid, "", ""); hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
	}

	res, err := u.backend.InviteGroupUsers(execCtx, peer, targetUIDs)
	if err != nil {
		return u.failUserCall(call, err, nil)
	}
	if res.Invited == nil {
		res.Invited = []string{}
	}
	if res.Skipped == nil {
		res.Skipped = []mtproto.GroupInviteSkipped{}
	}
	u.invalidatePeerProfileCache(peer.SessionID())

	return call.JSON(map[string]any{
		"ok":      true,
		"invited": res.Invited,
		"skipped": res.Skipped,
	})
}

func (u *UserService) handleSessionLeave(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID string `json:"sessionID"`
		Action    string `json:"action,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid session.leave arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	if peer.Kind == tgid.KindUser {
		return errors.ErrInvalidArgument.New("session.leave is not supported on private direct message sessions.")
	}
	action := req.Action
	if action == "" {
		action = "leave"
	}
	if action != "leave" && action != "join" {
		return errors.ErrInvalidArgument.New("session.leave action must be 'leave' or 'join'.")
	}

	sessionID := peer.SessionID()
	execCtx := morningchannel.Detach(ctx)

	if action == "leave" {
		if err := u.backend.LeaveSession(execCtx, peer); err != nil {
			return u.failUserCall(call, err, nil)
		}
		if err := u.transitionToLeft(execCtx, sessionID); err != nil {
			return errors.ErrInternal.Wrap(err, "Failed to update local session membership.")
		}
		return call.JSON(map[string]any{
			"status": "left",
		})
	}

	// action == "join"
	if peer.Kind != tgid.KindChannel {
		return errors.ErrInvalidArgument.New("Basic groups cannot be rejoined directly; a new invite link is required.")
	}
	existing, exists, gErr := u.store.GetConversation(execCtx, sessionID)
	if gErr != nil {
		return errors.ErrInternal.Wrap(gErr, "Failed to read local conversation.")
	}
	if exists && existing.Membership == contract.MembershipLeft && existing.Username == "" && len(existing.Usernames) == 0 {
		return errors.ErrInvalidArgument.New("Private groups and channels without a public username require a new invite link.")
	}

	res, err := u.backend.JoinChannel(execCtx, peer)
	if err != nil {
		if strings.Contains(err.Error(), "CHANNEL_PRIVATE") {
			return errors.ErrPermissionDenied.New("Channel is private and requires a new invite link.")
		}
		return u.failUserCall(call, err, nil)
	}

	switch res.Status {
	case "request_sent":
		return call.JSON(map[string]any{
			"status": "request_sent",
		})
	case "verification_required":
		// SPEC N5: Explicitly omit any url field; return botID and optional botUsername only.
		resp := map[string]any{
			"status": "verification_required",
			"botID":  res.BotID,
		}
		if res.BotUsername != "" {
			resp["botUsername"] = res.BotUsername
		}
		return call.JSON(resp)
	case "joined":
		seed := &store.ConversationRecord{
			SessionID:  sessionID,
			ChatType:   contract.ChatTypeSupergroup,
			TGID:       peer.PlainID,
			Title:      sessionID,
			Membership: contract.MembershipJoined,
			CanPost:    true,
			UpdatedAt:  u.now().UnixMilli(),
		}
		if res.Conv != nil {
			cp := *res.Conv
			cp.SessionID = sessionID
			cp.TGID = peer.PlainID
			cp.Membership = contract.MembershipJoined
			seed = &cp
		}
		// Review M2 & R2-2: Single atomic transaction handles insert-if-absent OR non-joined -> joined
		// transition (propagating authoritative CanPinMessages/CanPost when res.Conv != nil) OR
		// idempotent/rights-refresh update if OnChannelMembership already joined while RPC was in flight.
		finalConv, err := u.ensureConversationJoined(execCtx, sessionID, seed, res.Conv != nil, false)
		if err != nil {
			return errors.ErrInternal.Wrap(err, "Failed to transition conversation to joined.")
		}
		sess := mapper.ConversationToModelSessionWithBotCommands(finalConv, nil)
		return call.JSON(map[string]any{
			"status":  "joined",
			"session": sess,
		})
	default:
		return errors.ErrUpstream.Newf("Unexpected join channel status %q.", res.Status)
	}
}

func (u *UserService) handlePeerReport(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		PeerID          string `json:"peerID"`
		SourceSessionID string `json:"sourceSessionID,omitempty"`
		SourceMessageID string `json:"sourceMessageID,omitempty"`
		Reason          string `json:"reason"`
		Message         string `json:"message,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.report arguments.")
	}
	peer, err := tgid.ParseSessionID(req.PeerID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid peerID.")
	}
	switch req.Reason {
	case "spam", "violence", "pornography", "child_abuse", "copyright", "fake", "other":
	default:
		return errors.ErrInvalidArgument.Newf("Unsupported peer.report reason %q.", req.Reason)
	}

	execCtx := morningchannel.Detach(ctx)
	if peer.Kind == tgid.KindUser && peer.PlainID != u.selfUserID() {
		if _, hashErr := u.ensureNonMinUserHash(execCtx, peer.PlainID, req.SourceSessionID, req.SourceMessageID); hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
	}

	if err := u.backend.ReportPeer(execCtx, peer, req.Reason, req.Message); err != nil {
		return u.failUserCall(call, err, nil)
	}
	return call.JSON(map[string]any{"ok": true})
}

func (u *UserService) handleMessageReport(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID  string   `json:"sessionID"`
		MessageIDs []string `json:"messageIDs"`
		Option     string   `json:"option,omitempty"`
		Message    string   `json:"message,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.report arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	if len(req.MessageIDs) == 0 {
		return errors.ErrInvalidArgument.New("message.report requires at least one messageID.")
	}
	ids := make([]int64, 0, len(req.MessageIDs))
	for _, raw := range req.MessageIDs {
		v, pErr := strconv.ParseInt(raw, 10, 64)
		if pErr != nil || v <= 0 {
			return errors.ErrInvalidArgument.Newf("Invalid messageID %q.", raw)
		}
		ids = append(ids, v)
	}
	optionBytes := []byte{}
	if req.Option != "" {
		decoded, dErr := base64.StdEncoding.DecodeString(req.Option)
		if dErr != nil {
			return errors.ErrInvalidArgument.New("Invalid base64 option.")
		}
		optionBytes = decoded
	}

	execCtx := morningchannel.Detach(ctx)
	if peer.Kind == tgid.KindUser && peer.PlainID != u.selfUserID() {
		if _, hashErr := u.ensureNonMinUserHash(execCtx, peer.PlainID, "", ""); hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
	}

	res, err := u.backend.ReportMessages(execCtx, peer, ids, optionBytes, req.Message)
	if err != nil {
		return u.failUserCall(call, err, nil)
	}
	return call.JSON(res)
}

func (u *UserService) handleMessageForward(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		FromSessionID  string   `json:"fromSessionID"`
		ToSessionID    string   `json:"toSessionID"`
		ToSubsessionID string   `json:"toSubsessionID,omitempty"`
		MessageIDs     []string `json:"messageIDs"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.forward arguments.")
	}
	fromPeer, err := tgid.ParseSessionID(req.FromSessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid fromSessionID.")
	}
	toPeer, err := tgid.ParseSessionID(req.ToSessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid toSessionID.")
	}
	if req.ToSubsessionID != "" {
		if _, _, pErr := tgid.ParseTopicSubsessionID(req.ToSubsessionID); pErr != nil {
			return errors.ErrInvalidArgument.New("Invalid toSubsessionID.")
		}
	}
	if len(req.MessageIDs) == 0 {
		return errors.ErrInvalidArgument.New("message.forward requires at least one messageID.")
	}
	ids := make([]int64, 0, len(req.MessageIDs))
	for _, raw := range req.MessageIDs {
		v, pErr := strconv.ParseInt(raw, 10, 64)
		if pErr != nil || v <= 0 {
			return errors.ErrInvalidArgument.Newf("Invalid messageID %q.", raw)
		}
		ids = append(ids, v)
	}

	execCtx := morningchannel.Detach(ctx)
	selfID := u.selfUserID()
	if fromPeer.Kind == tgid.KindUser && fromPeer.PlainID != selfID {
		if _, hashErr := u.ensureNonMinUserHash(execCtx, fromPeer.PlainID, "", ""); hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
	}
	if toPeer.Kind == tgid.KindUser && toPeer.PlainID != selfID {
		if _, hashErr := u.ensureNonMinUserHash(execCtx, toPeer.PlainID, "", ""); hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
	}

	// SPEC v2 §4.3: Do NOT require source messages to exist in local DB; forward msg_ids directly.
	count, err := u.backend.ForwardMessages(execCtx, fromPeer, toPeer, req.ToSubsessionID, ids)
	if err != nil {
		return u.failUserCall(call, err, nil)
	}
	return call.JSON(map[string]any{
		"ok":             true,
		"forwardedCount": count,
	})
}

func (u *UserService) handleMessagePin(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID string `json:"sessionID"`
		MessageID string `json:"messageID"`
		Unpin     bool   `json:"unpin,omitempty"`
		Silent    bool   `json:"silent,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.pin arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	msgID, err := strconv.ParseInt(req.MessageID, 10, 64)
	if err != nil || msgID <= 0 {
		return errors.ErrInvalidArgument.New("Invalid messageID.")
	}
	sessionID := peer.SessionID()

	execCtx := morningchannel.Detach(ctx)
	if peer.Kind == tgid.KindUser && peer.PlainID != u.selfUserID() {
		if _, hashErr := u.ensureNonMinUserHash(execCtx, peer.PlainID, "", ""); hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
	}

	if err := u.backend.UpdatePinnedMessage(execCtx, peer, msgID, req.Unpin, req.Silent); err != nil {
		return u.failUserCall(call, err, nil)
	}

	// Review M7: Share the exact pinGen + cache invalidation + deduplication path with onPinnedMessages
	// so BOTH arrival orders (RT before RPC return, and RPC return before RT) emit exactly 1 pin event.
	if err := u.applyPinStateMutation(execCtx, sessionID, !req.Unpin, []int64{msgID}, true); err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to update conversation pinned_msg_id.")
	}
	return call.JSON(map[string]any{"ok": true})
}

func (u *UserService) handlePeerShareContact(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		UserID          string `json:"userID"`
		SourceSessionID string `json:"sourceSessionID,omitempty"`
		SourceMessageID string `json:"sourceMessageID,omitempty"`
		ToSessionID     string `json:"toSessionID"`
		ToSubsessionID  string `json:"toSubsessionID,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.share_contact arguments.")
	}
	userPeer, err := tgid.ParseSessionID(req.UserID)
	if err != nil || userPeer.Kind != tgid.KindUser {
		return errors.ErrInvalidArgument.New("peer.share_contact requires a valid Telegram userID.")
	}
	toPeer, err := tgid.ParseSessionID(req.ToSessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid toSessionID.")
	}
	if req.ToSubsessionID != "" {
		if _, _, pErr := tgid.ParseTopicSubsessionID(req.ToSubsessionID); pErr != nil {
			return errors.ErrInvalidArgument.New("Invalid toSubsessionID.")
		}
	}

	execCtx := morningchannel.Detach(ctx)
	selfID := u.selfUserID()
	var resolvedUser *store.UserRecord
	if userPeer.PlainID != selfID {
		ru, hashErr := u.ensureNonMinUserHash(execCtx, userPeer.PlainID, req.SourceSessionID, req.SourceMessageID)
		if hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
		resolvedUser = ru
	}
	if toPeer.Kind == tgid.KindUser && toPeer.PlainID != selfID {
		if _, hashErr := u.ensureNonMinUserHash(execCtx, toPeer.PlainID, "", ""); hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
	}

	var phone, firstName, lastName, username string
	if storedUser, ok, gErr := u.store.GetUser(execCtx, userPeer.SessionID()); gErr == nil && ok {
		phone = strings.TrimSpace(storedUser.Phone)
		firstName = storedUser.FirstName
		lastName = storedUser.LastName
		username = storedUser.Username
	}
	if resolvedUser != nil {
		if phone == "" {
			phone = strings.TrimSpace(resolvedUser.Phone)
		}
		if firstName == "" {
			firstName = resolvedUser.FirstName
		}
		if lastName == "" {
			lastName = resolvedUser.LastName
		}
		if username == "" {
			username = resolvedUser.Username
		}
	}
	if userPeer.PlainID == selfID {
		if self := u.backend.Self(); self != nil {
			if phone == "" {
				phone = strings.TrimSpace(self.Phone)
			}
			if firstName == "" {
				firstName = self.FirstName
			}
			if lastName == "" {
				lastName = self.LastName
			}
			if username == "" {
				username = self.Username
			}
		}
	}
	if phone == "" {
		return errors.ErrInvalidArgument.New("Cannot share contact: target user has no phone number.")
	}
	if firstName == "" {
		if lastName != "" {
			firstName = lastName
			lastName = ""
		} else if username != "" {
			firstName = username
		} else {
			firstName = userPeer.SessionID()
		}
	}

	if err := u.backend.ShareContact(execCtx, toPeer, req.ToSubsessionID, phone, firstName, lastName); err != nil {
		return u.failUserCall(call, err, nil)
	}
	return call.JSON(map[string]any{"ok": true})
}

// --- BotService PR #2b / PR #4 Write Tool Handlers (SPEC v2 §4.3) ---

func (b *BotService) handleSessionLeave(ctx context.Context, call *morningchannel.Call) error {
	if err := b.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID string `json:"sessionID"`
		Action    string `json:"action,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid session.leave arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	if peer.Kind == tgid.KindUser {
		return errors.ErrInvalidArgument.New("session.leave is not supported on private direct message sessions.")
	}
	action := req.Action
	if action == "" {
		action = "leave"
	}
	if action != "leave" {
		return errors.ErrInvalidArgument.New("Bot accounts only support session.leave with action='leave'.")
	}

	sessionID := peer.SessionID()
	execCtx := morningchannel.Detach(ctx)
	if err := b.doInteractive(execCtx, func() error {
		return b.getClient().LeaveChat(execCtx, int64(peer.TDLibID))
	}); err != nil {
		return b.failBotCall(call, err, nil)
	}

	var (
		stateChanged  bool
		pendingDeltas []model.SyncDelta
	)
	left := contract.MembershipLeft
	b.dirDeltaMu.Lock()
	var leftAt int64
	txErr := b.store.WithTx(execCtx, func(txCtx context.Context) error {
		prev, exists, gErr := b.store.GetConversation(txCtx, sessionID)
		if gErr != nil {
			return gErr
		}
		if !exists {
			return nil
		}
		stateChanged = prev.Membership != contract.MembershipLeft
		leftAt = b.now().Unix()
		if prevSec := prev.LastMsgTimeMS / 1000; prevSec > leftAt {
			leftAt = prevSec
		}
		seqChanged, upErr := b.store.UpdateConversationProfile(txCtx, store.ConversationProfilePatch{
			SessionID:  sessionID,
			Membership: &left,
			UpdatedAt:  b.now().UnixMilli(),
		})
		if upErr != nil {
			return upErr
		}
		if seqChanged {
			seq, sErr := b.store.DirectorySeq(txCtx)
			if sErr != nil {
				return sErr
			}
			stored, ok, sGErr := b.store.GetConversation(txCtx, sessionID)
			if sGErr != nil {
				return sGErr
			}
			if !ok {
				stored = prev
				stored.Membership = left
			}
			delta, dErr := b.buildConversationSyncDelta(txCtx, seq, prev, true, stored)
			if dErr != nil {
				return dErr
			}
			pendingDeltas = append(pendingDeltas, delta)
		}
		return nil
	})
	if txErr == nil {
		if len(pendingDeltas) > 0 {
			b.enqueueSyncDeltas(pendingDeltas)
		}
		if leftAt > 0 {
			b.setLeftAtSec(sessionID, leftAt)
		}
		b.bumpLeaveGenAndInvalidate(sessionID)
	}
	b.dirDeltaMu.Unlock()
	if txErr != nil {
		return errors.ErrInternal.Wrap(txErr, "Failed to update local conversation membership.")
	}
	if stateChanged {
		b.emitSessionStateUpdated(execCtx, sessionID, "", []string{"membership"})
	}
	return call.JSON(map[string]any{"status": "left"})
}

func (b *BotService) handleMessageForward(ctx context.Context, call *morningchannel.Call) error {
	if err := b.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		FromSessionID  string   `json:"fromSessionID"`
		ToSessionID    string   `json:"toSessionID"`
		ToSubsessionID string   `json:"toSubsessionID,omitempty"`
		MessageIDs     []string `json:"messageIDs"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.forward arguments.")
	}
	fromPeer, err := tgid.ParseSessionID(req.FromSessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid fromSessionID.")
	}
	toPeer, err := tgid.ParseSessionID(req.ToSessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid toSessionID.")
	}
	var threadID int64
	if req.ToSubsessionID != "" {
		tid, _, pErr := tgid.ParseTopicSubsessionID(req.ToSubsessionID)
		if pErr != nil {
			return errors.ErrInvalidArgument.New("Invalid toSubsessionID.")
		}
		threadID = int64(tid)
	}
	if len(req.MessageIDs) == 0 || len(req.MessageIDs) > 100 {
		return errors.ErrInvalidArgument.New("message.forward requires 1..100 messageIDs.")
	}
	ids := make([]int64, 0, len(req.MessageIDs))
	for _, raw := range req.MessageIDs {
		v, pErr := strconv.ParseInt(raw, 10, 64)
		if pErr != nil || v <= 0 {
			return errors.ErrInvalidArgument.Newf("Invalid messageID %q.", raw)
		}
		ids = append(ids, v)
	}

	execCtx := morningchannel.Detach(ctx)
	client := b.getClient()
	fromChatID := int64(fromPeer.TDLibID)
	toChatID := int64(toPeer.TDLibID)
	forwardedCount := 0

	// SPEC v2 §4.3: Do NOT require source messages to exist in local DB; forward msg_ids directly.
	for _, msgID := range ids {
		var forwarded *botapi.Message
		fwdErr := b.doInteractive(execCtx, func() error {
			var fErr error
			forwarded, fErr = client.ForwardMessage(execCtx, botapi.ForwardMessageRequest{
				ChatID:          toChatID,
				MessageThreadID: threadID,
				FromChatID:      fromChatID,
				MessageID:       msgID,
			})
			return fErr
		})
		if fwdErr != nil {
			var partial any
			if forwardedCount > 0 {
				partial = map[string]any{"forwardedCount": forwardedCount}
			}
			return b.failBotCall(call, fwdErr, partial)
		}
		if forwarded != nil {
			if threadID > 1 {
				forwarded.Chat.IsForum = true
				if forwarded.MessageThreadID <= 1 {
					forwarded.MessageThreadID = threadID
				}
			}
			mMsg, pErr := b.persistSentMessage(execCtx, forwarded)
			if pErr != nil {
				var partial any
				if forwardedCount > 0 {
					partial = map[string]any{"forwardedCount": forwardedCount}
				}
				return b.failBotCall(call, errors.ErrInternal.Wrap(pErr, "Message forwarded to Telegram but failed to persist locally."), partial)
			}
			if rec, ok, gErr := b.store.GetMessage(execCtx, mMsg.SessionID, forwarded.MessageID); gErr == nil && ok {
				if hydrated := b.hydrateMessageList(execCtx, mMsg.SessionID, mMsg.SessionName, []store.MessageRecord{rec}); len(hydrated) == 1 {
					mMsg = hydrated[0]
				}
			}
			msgCopy := mMsg
			b.emitEvent(execCtx, func() (model.Event, error) {
				return morningchannel.MessageCreated(msgCopy)
			})
		}
		forwardedCount++
	}

	return call.JSON(map[string]any{
		"ok":             true,
		"forwardedCount": forwardedCount,
	})
}

func (b *BotService) handleMessagePin(ctx context.Context, call *morningchannel.Call) error {
	if err := b.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID string `json:"sessionID"`
		MessageID string `json:"messageID"`
		Unpin     bool   `json:"unpin,omitempty"`
		Silent    bool   `json:"silent,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.pin arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	msgID, err := strconv.ParseInt(req.MessageID, 10, 64)
	if err != nil || msgID <= 0 {
		return errors.ErrInvalidArgument.New("Invalid messageID.")
	}
	sessionID := peer.SessionID()
	chatID := int64(peer.TDLibID)

	execCtx := morningchannel.Detach(ctx)
	pinErr := b.doInteractive(execCtx, func() error {
		if req.Unpin {
			return b.getClient().UnpinChatMessage(execCtx, chatID, msgID)
		}
		return b.getClient().PinChatMessage(execCtx, chatID, msgID, req.Silent)
	})
	if pinErr != nil {
		return b.failBotCall(call, pinErr, nil)
	}

	if !req.Unpin {
		b.recordPendingSelfPinEcho(sessionID, msgID)
	}
	if err := b.applyPinStateMutation(execCtx, sessionID, !req.Unpin, msgID, nil); err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to update conversation pinned_msg_id.")
	}
	return call.JSON(map[string]any{"ok": true})
}
