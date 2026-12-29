package channel

import (
	"context"
	json "encoding/json/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/constant"
	"github.com/gotd/td/telegram"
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

const (
	inspectorCacheTTL  = 60 * time.Second
	maxPresenceBatchID = 200
)

// PeerPresenceResponse is returned by peer.presence (SPEC v2 §4.2).
type PeerPresenceResponse struct {
	Items map[string]contract.UserPresence `json:"items"`
}

// GroupMembersResponse is returned by group.members (SPEC v2 §4.2).
type GroupMembersResponse struct {
	Members    []contract.GroupMemberItem `json:"members"`
	TotalCount int                        `json:"totalCount"`
	HasMore    bool                       `json:"hasMore"`
	NextOffset int                        `json:"nextOffset"`
	Hidden     bool                       `json:"hidden,omitempty"`
	Scope      string                     `json:"scope"` // "upstream" | "local_cached" | "admins_only"
}

// CommonGroupsResponse is returned by peer.common_groups (SPEC v2 §4.2).
type CommonGroupsResponse struct {
	Groups    []contract.CommonGroupItem `json:"groups"`
	HasMore   bool                       `json:"hasMore"`
	NextMaxID int64                      `json:"nextMaxID"`
}

// OnlineCountResponse is returned by peer.online_count (SPEC v2 §4.2).
type OnlineCountResponse struct {
	OnlineCount int    `json:"onlineCount"`
	CachedAt    string `json:"cachedAt"`
	Supported   *bool  `json:"supported,omitempty"`
}

// PinnedMessagesResponse is returned by message.pinned (SPEC v2 §4.2).
type PinnedMessagesResponse struct {
	Items      []contract.PinnedMessageSummary `json:"items"`
	TotalCount int                             `json:"totalCount"`
}

type sessionStateUpdatedPayload struct {
	SessionID           string   `json:"sessionID,omitempty"`
	SubsessionID        *string  `json:"subsessionID,omitzero"`
	PeerID              string   `json:"peerID,omitempty"`
	Changed             []string `json:"changed"`
	ReadInboxMaxID      *int64   `json:"readInboxMaxID,omitzero"`
	UnreadCount         *int     `json:"unreadCount,omitzero"`
	TopicReadInboxMaxID *int64   `json:"topicReadInboxMaxID,omitzero"`
	TopicUnreadCount    *int     `json:"topicUnreadCount,omitzero"`
}

type profileCacheEntry struct {
	profile   contract.PeerProfile
	fetchedAt time.Time
}

type onlineCountCacheEntry struct {
	count    int
	cachedAt time.Time
}

type pinnedCacheEntry struct {
	items        []contract.PinnedMessageSummary
	totalCount   int
	fetchedLimit int
	cachedAt     time.Time
}

type lastPinBatch struct {
	pinned  bool
	ids     []int64
	emitted bool
}

type peerStateGen struct {
	contact     uint64
	contactSync uint64
	block       uint64
	mute        uint64
	pin         uint64
	rights      uint64
}

type peerProfileFreshness struct {
	contact bool
	block   bool
	mute    bool
	pin     bool
	rights  bool
}

func pinnedCacheKey(sessionID, subsessionID string) string {
	return sessionID + "\x00" + subsessionID
}

func (u *UserService) isUpstreamOnline() bool {
	u.mu.RLock()
	st := u.connectionState
	u.mu.RUnlock()
	switch st {
	case contract.ConnectionStateAuthExpired,
		contract.ConnectionStateFrozen,
		contract.ConnectionStateProxyError,
		contract.ConnectionStateFloodWait,
		contract.ConnectionStateStopped,
		contract.ConnectionStateReconnecting,
		contract.ConnectionStateConnecting:
		return false
	default:
		return true
	}
}

func (u *UserService) selfUserID() int64 {
	u.mu.RLock()
	prof := u.selfProfile
	u.mu.RUnlock()
	if prof != nil && prof.ID > 0 {
		return prof.ID
	}
	if u.backend != nil {
		if self := u.backend.Self(); self != nil && self.ID > 0 {
			return self.ID
		}
	}
	return u.boundTGID
}

// onUserStatus handles real-time tg.UpdateUserStatus and entity observations:
// updates the in-memory presence LRU ONLY (ZERO SQLite writes, ZERO host events).
func (u *UserService) onUserStatus(userID string, presence contract.UserPresence) {
	if u == nil || userID == "" {
		return
	}
	u.presence.Set(userID, presence)
}

func (u *UserService) observeUserRecordsBotPresence(users []store.UserRecord) {
	if u == nil || len(users) == 0 {
		return
	}
	for _, usr := range users {
		if usr.IsBot && usr.UserID != "" {
			u.presence.Set(usr.UserID, contract.UserPresence{Kind: "bot"})
		}
	}
}

func (u *UserService) peerStateGenerationLocked(key string) peerStateGen {
	g := u.peerGen[key]
	g.contactSync = u.contactSyncGen
	return g
}

func (u *UserService) peerStateGeneration(key string) peerStateGen {
	u.pinnedCacheMu.RLock()
	g := u.peerStateGenerationLocked(key)
	u.pinnedCacheMu.RUnlock()
	return g
}

func (u *UserService) bumpContactGenAndInvalidate(userID string) {
	if userID == "" {
		return
	}
	// Strict lock order: pinnedCacheMu -> profileCacheMu.
	u.pinnedCacheMu.Lock()
	g := u.peerGen[userID]
	g.contact++
	u.peerGen[userID] = g
	u.profileCacheMu.Lock()
	delete(u.profileCache, userID)
	u.profileCacheMu.Unlock()
	u.pinnedCacheMu.Unlock()
}

func (u *UserService) bumpGlobalContactSyncGen() {
	// Strict lock order: pinnedCacheMu -> profileCacheMu.
	u.pinnedCacheMu.Lock()
	u.contactSyncGen++
	u.profileCacheMu.Lock()
	clear(u.profileCache)
	u.profileCacheMu.Unlock()
	u.pinnedCacheMu.Unlock()
}

func (u *UserService) bumpBlockGenAndInvalidate(peerID string) {
	if peerID == "" {
		return
	}
	u.pinnedCacheMu.Lock()
	g := u.peerGen[peerID]
	g.block++
	u.peerGen[peerID] = g
	u.profileCacheMu.Lock()
	delete(u.profileCache, peerID)
	u.profileCacheMu.Unlock()
	u.pinnedCacheMu.Unlock()
}

func (u *UserService) bumpRightsGenAndInvalidate(sessionID string) {
	if sessionID == "" {
		return
	}
	u.pinnedCacheMu.Lock()
	g := u.peerGen[sessionID]
	g.rights++
	u.peerGen[sessionID] = g
	u.profileCacheMu.Lock()
	delete(u.profileCache, sessionID)
	u.profileCacheMu.Unlock()
	u.pinnedCacheMu.Unlock()
}

func (u *UserService) bumpMuteGenAndInvalidate(sessionID string) {
	if sessionID == "" {
		return
	}
	u.pinnedCacheMu.Lock()
	g := u.peerGen[sessionID]
	g.mute++
	u.peerGen[sessionID] = g
	u.profileCacheMu.Lock()
	delete(u.profileCache, sessionID)
	u.profileCacheMu.Unlock()
	u.pinnedCacheMu.Unlock()
}

func (u *UserService) pinGeneration(sessionID string) uint64 {
	return u.peerStateGeneration(sessionID).pin
}

func (u *UserService) emitSessionStateUpdated(ctx context.Context, sessionID, peerID string, changed []string) {
	if len(changed) == 0 {
		return
	}
	payload := sessionStateUpdatedPayload{
		SessionID: sessionID,
		PeerID:    peerID,
		Changed:   changed,
	}
	u.emitEvent(ctx, func() (model.Event, error) {
		return morningchannel.NewEvent(contract.EventSessionStateUpdated, payload)
	})
}

func (u *UserService) emitReadInboxStateUpdated(
	ctx context.Context,
	sessionID string,
	externalSubsessionID string,
	readInboxMaxID int64,
	unreadCount int,
	hasTopic bool,
	topicReadInboxMaxID int64,
	topicUnreadCount int,
) {
	var topicReadPtr *int64
	var topicUnreadPtr *int
	if hasTopic {
		topicReadPtr = &topicReadInboxMaxID
		topicUnreadPtr = &topicUnreadCount
	}
	u.emitReadInboxStateUpdatedPtr(ctx, sessionID, externalSubsessionID, &readInboxMaxID, &unreadCount, hasTopic, topicReadPtr, topicUnreadPtr)
}

// emitReadInboxStateUpdatedPtr emits telegram.session_state.updated with changed=["read_inbox"],
// strictly omitting unreadCount and/or topicUnreadCount whenever their pointer is nil (M5 / M6 #4).
func (u *UserService) emitReadInboxStateUpdatedPtr(
	ctx context.Context,
	sessionID string,
	externalSubsessionID string,
	readInboxMaxID *int64,
	unreadCount *int,
	hasTopic bool,
	topicReadInboxMaxID *int64,
	topicUnreadCount *int,
) {
	sub := store.ExternalTopicSubsessionID(externalSubsessionID)
	payload := sessionStateUpdatedPayload{
		SessionID:      sessionID,
		SubsessionID:   &sub,
		Changed:        []string{"read_inbox"},
		ReadInboxMaxID: readInboxMaxID,
		UnreadCount:    unreadCount,
	}
	if hasTopic {
		payload.TopicReadInboxMaxID = topicReadInboxMaxID
		payload.TopicUnreadCount = topicUnreadCount
	}
	u.emitEvent(ctx, func() (model.Event, error) {
		return morningchannel.NewEvent(contract.EventSessionStateUpdated, payload)
	})
}

func normalizePinIDs(msgIDs []int64) []int64 {
	out := make([]int64, 0, len(msgIDs))
	for _, id := range msgIDs {
		if id > 0 {
			out = append(out, id)
		}
	}
	if len(out) <= 1 {
		return out
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (u *UserService) advancePinGenerationAndInvalidate(sessionID string) (allCachedIDs map[string]struct{}, prevBatch lastPinBatch, hasPrevBatch bool) {
	prefix := sessionID + "\x00"

	// Strict lock order: pinnedCacheMu -> profileCacheMu.
	u.pinnedCacheMu.Lock()
	g := u.peerGen[sessionID]
	g.pin++
	u.peerGen[sessionID] = g
	prevBatch, hasPrevBatch = u.lastPin[sessionID]
	for k, entry := range u.pinnedCache {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if allCachedIDs == nil {
			allCachedIDs = make(map[string]struct{}, len(entry.items))
		}
		for _, item := range entry.items {
			allCachedIDs[item.MessageID] = struct{}{}
		}
		delete(u.pinnedCache, k)
	}
	u.profileCacheMu.Lock()
	delete(u.profileCache, sessionID)
	u.profileCacheMu.Unlock()
	u.pinnedCacheMu.Unlock()
	return allCachedIDs, prevBatch, hasPrevBatch
}

func (u *UserService) recordLastPinBatch(sessionID string, batch lastPinBatch) {
	u.pinnedCacheMu.Lock()
	u.lastPin[sessionID] = batch
	u.pinnedCacheMu.Unlock()
}

// applyPinStateMutation is the single shared state-transition & deduplication helper used by BOTH
// real-time onPinnedMessages (fromTool=false) and interactive message.pin (fromTool=true) (Review M7).
// Guarantees BOTH arrival orders emit at most 1 telegram.session_state.updated { changed: ["pin"] }
// while always incrementing pinGen and invalidating all subsession pinnedCache & profileCache entries.
func (u *UserService) applyPinStateMutation(ctx context.Context, sessionID string, pinned bool, msgIDs []int64, fromTool bool) error {
	if sessionID == "" || len(msgIDs) == 0 {
		return nil
	}
	sortedIDs := normalizePinIDs(msgIDs)
	if len(sortedIDs) == 0 {
		return nil
	}

	// Serialize against handlePeerProfile DB writes via dirDeltaMu (lock order: dirDeltaMu -> pinnedCacheMu -> profileCacheMu).
	u.dirDeltaMu.Lock()
	allCachedIDs, prevBatch, hasPrevBatch := u.advancePinGenerationAndInvalidate(sessionID)
	sameAsLastBatch := hasPrevBatch && prevBatch.pinned == pinned && slices.Equal(prevBatch.ids, sortedIDs)

	conv, exists, err := u.store.GetConversation(ctx, sessionID)
	if err != nil {
		u.dirDeltaMu.Unlock()
		return err
	}

	stateChanged := false
	if pinned {
		maxID := sortedIDs[len(sortedIDs)-1]
		knownPinnedIDs := make(map[string]struct{}, len(allCachedIDs)+1)
		for idStr := range allCachedIDs {
			knownPinnedIDs[idStr] = struct{}{}
		}
		if exists && conv.PinnedMsgID > 0 {
			knownPinnedIDs[strconv.FormatInt(conv.PinnedMsgID, 10)] = struct{}{}
		}

		if exists && maxID > 0 && maxID != conv.PinnedMsgID {
			if _, upErr := u.store.UpdateConversationProfile(ctx, store.ConversationProfilePatch{
				SessionID:   sessionID,
				PinnedMsgID: &maxID,
				UpdatedAt:   u.now().UnixMilli(),
			}); upErr != nil {
				u.dirDeltaMu.Unlock()
				return upErr
			}
			stateChanged = true
		} else if fromTool {
			// Explicit message.pin call: emit ONLY if an identical batch did not already emit (e.g. RT arrived first).
			stateChanged = !(sameAsLastBatch && prevBatch.emitted)
		} else if exists && maxID > 0 && maxID == conv.PinnedMsgID && hasPrevBatch && !sameAsLastBatch {
			// M5: Never emit duplicate events for an identical (pinned, sortedIDs) replay or when
			// every ID is already known pinned across General + all cached topics + conv.PinnedMsgID.
			for _, id := range sortedIDs {
				if _, already := knownPinnedIDs[strconv.FormatInt(id, 10)]; !already {
					stateChanged = true
					break
				}
			}
		}
	} else {
		if exists && conv.PinnedMsgID > 0 && slices.Contains(sortedIDs, conv.PinnedMsgID) {
			zero := int64(0)
			if _, upErr := u.store.UpdateConversationProfile(ctx, store.ConversationProfilePatch{
				SessionID:   sessionID,
				PinnedMsgID: &zero,
				UpdatedAt:   u.now().UnixMilli(),
			}); upErr != nil {
				u.dirDeltaMu.Unlock()
				return upErr
			}
			stateChanged = true
		} else if fromTool {
			stateChanged = !(sameAsLastBatch && prevBatch.emitted)
		} else if len(allCachedIDs) > 0 && !sameAsLastBatch {
			for _, id := range sortedIDs {
				if _, wasPinned := allCachedIDs[strconv.FormatInt(id, 10)]; wasPinned {
					stateChanged = true
					break
				}
			}
		}
	}

	u.recordLastPinBatch(sessionID, lastPinBatch{
		pinned:  pinned,
		ids:     slices.Clone(sortedIDs),
		emitted: stateChanged || (sameAsLastBatch && prevBatch.emitted),
	})
	u.dirDeltaMu.Unlock()

	if stateChanged {
		u.emitSessionStateUpdated(ctx, sessionID, "", []string{"pin"})
	}
	return nil
}

// onPinnedMessages handles tg.UpdatePinnedMessages and tg.UpdatePinnedChannelMessages (SPEC v2 §4.5).
func (u *UserService) onPinnedMessages(ctx context.Context, sessionID string, pinned bool, msgIDs []int64) error {
	return u.applyPinStateMutation(ctx, sessionID, pinned, msgIDs, false)
}

func (u *UserService) lookupPresence(userID string, isBotHint bool, now time.Time) contract.UserPresence {
	if isBotHint {
		return contract.UserPresence{Kind: "bot"}
	}
	if p, ok := u.presence.Get(userID, now); ok {
		return p
	}
	return contract.UserPresence{Kind: "unknown"}
}

// --- UserService PR #2a Extension Tool Handlers ---

func (u *UserService) handlePeerPresence(_ context.Context, call *morningchannel.Call) error {
	var req struct {
		UserIDs []string `json:"userIDs"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.presence arguments.")
	}
	if len(req.UserIDs) > maxPresenceBatchID {
		return errors.ErrInvalidArgument.Newf("peer.presence accepts at most %d userIDs.", maxPresenceBatchID)
	}

	// M7: 100% pure in-memory LRU read (zero SQLite reads or writes on miss).
	now := u.now()
	items := make(map[string]contract.UserPresence, len(req.UserIDs))
	for _, raw := range req.UserIDs {
		uid := strings.TrimSpace(raw)
		if uid == "" {
			continue
		}
		if p, ok := u.presence.Get(uid, now); ok {
			items[uid] = p
		} else {
			items[uid] = contract.UserPresence{Kind: "unknown"}
		}
	}

	return call.JSON(PeerPresenceResponse{Items: items})
}

func (u *UserService) handlePeerProfile(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		PeerID          string `json:"peerID"`
		SourceSessionID string `json:"sourceSessionID,omitempty"`
		SourceMessageID string `json:"sourceMessageID,omitempty"`
		Refresh         bool   `json:"refresh,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.profile arguments.")
	}
	peer, err := tgid.ParseSessionID(req.PeerID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid peerID.")
	}
	peerID := peer.SessionID()
	now := u.now()

	presenceFn := func(uid string, isBot bool) *contract.UserPresence {
		p := u.lookupPresence(uid, isBot, u.now())
		return &p
	}
	botCmdsFn := func(ctx context.Context, conv store.ConversationRecord) []contract.BotCommand {
		return u.getCachedBotCommandsOnly(conv.SessionID)
	}

	// Offline -> return local cached DB record with scope="local_cached" (never fail with 503 if local data exists).
	if !u.isUpstreamOnline() {
		prof, ok, lErr := buildLocalPeerProfile(ctx, u.store, u.selfUserID(), peer, now, "local_cached", presenceFn, botCmdsFn)
		if lErr != nil {
			return errors.ErrInternal.Wrap(lErr, "Failed to read local peer profile.")
		}
		if !ok {
			return errors.ErrNotFound.New("Peer not found in local cache while offline.")
		}
		return call.JSON(prof)
	}

	// 60s per-peer in-memory TTL cache (bypassed when refresh=true).
	if !req.Refresh {
		u.profileCacheMu.RLock()
		cached, hit := u.profileCache[peerID]
		u.profileCacheMu.RUnlock()
		if hit && now.Sub(cached.fetchedAt) < inspectorCacheTTL {
			prof := cached.profile
			if prof.PeerKind == "user" || prof.PeerKind == "bot" {
				p := u.lookupPresence(peerID, prof.PeerKind == "bot", now)
				prof.Presence = &p
			}
			if prof.MuteUntil > 0 {
				prof.Muted = prof.MuteUntil > now.Unix()
			}
			return call.JSON(prof)
		}
	}

	// SPEC §4.1: Enforce non-min user access hash resolution for non-self user/bot peers.
	var resolvedUser *store.UserRecord
	if peer.Kind == tgid.KindUser && peer.PlainID != u.selfUserID() {
		ru, hashErr := u.ensureNonMinUserHash(ctx, peer.PlainID, req.SourceSessionID, req.SourceMessageID)
		if hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
		resolvedUser = ru
	}

	// Capture per-peer state generations BEFORE calling backend so mid-flight contact/block/mute/pin
	// mutations can never be overwritten in SQLite or profileCache by a stale FetchPeerProfile response (M3 / Review M4).
	genBefore := u.peerStateGeneration(peerID)

	res, fetchErr := u.backend.FetchPeerProfile(ctx, peer)
	if fetchErr != nil {
		// On non-fatal upstream failures, degrade cleanly to local cached DB record if present.
		if !telegram.IsFrozen(fetchErr) && !telegram.IsAuthLost(fetchErr) {
			if _, isFlood := mtproto.RetryAfterSeconds(fetchErr); !isFlood {
				if prof, ok, lErr := buildLocalPeerProfile(ctx, u.store, u.selfUserID(), peer, now, "local_cached", presenceFn, botCmdsFn); lErr == nil && ok {
					return call.JSON(prof)
				}
			}
		}
		return u.failUserCall(call, fetchErr, nil)
	}

	if peer.Kind == tgid.KindUser {
		if res.UserPresence != nil {
			u.presence.Set(peerID, *res.UserPresence)
		} else if res.User != nil && res.User.IsBot {
			u.presence.Set(peerID, contract.UserPresence{Kind: "bot"})
		}
	}
	u.observeUserRecordsBotPresence(res.ExtraUsers)
	if res.BotInfo != nil && len(res.BotInfo.Commands) > 0 && peer.Kind == tgid.KindUser {
		u.botCmdMu.Lock()
		u.botCmdCache[peerID] = botCommandsCacheEntry{
			commands:  slices.Clone(res.BotInfo.Commands),
			fetchedAt: now,
		}
		u.botCmdMu.Unlock()
	}

	// Persist profile fields via Store.UpdateUserProfile / Store.UpdateConversationProfile inside dirDeltaMu.
	// Emit sync.delta ONLY when seqChanged == true.
	nowMS := now.UnixMilli()
	var (
		storedUser         store.UserRecord
		hasStoredUser      bool
		storedConv         store.ConversationRecord
		hasStoredConv      bool
		pendingDeltas      []model.SyncDelta
		freshTx            peerProfileFreshness
		memberCountChanged bool
		rightsChanged      bool
	)
	u.dirDeltaMu.Lock()
	genNow := u.peerStateGeneration(peerID)
	freshTx = peerProfileFreshness{
		contact: genNow.contact == genBefore.contact && genNow.contactSync == genBefore.contactSync,
		block:   genNow.block == genBefore.block,
		mute:    genNow.mute == genBefore.mute,
		pin:     genNow.pin == genBefore.pin,
		rights:  genNow.rights == genBefore.rights,
	}
	txErr := u.store.WithTx(ctx, func(txCtx context.Context) error {
		switch peer.Kind {
		case tgid.KindUser:
			userRec := res.User
			if userRec == nil {
				userRec = resolvedUser
			}
			if userRec != nil {
				_, existed, gErr := u.store.GetUser(txCtx, peerID)
				if gErr != nil {
					return gErr
				}
				var seqChanged bool
				if !existed {
					toInsert := *userRec
					toInsert.UserID = peerID
					if freshTx.block {
						toInsert.IsBlocked = res.IsBlocked
					}
					if !freshTx.contact {
						toInsert.IsContact = false
						toInsert.IsMutualContact = false
					}
					toInsert.ProfileSyncedAt = nowMS
					toInsert.UpdatedAt = nowMS
					seqChanged, err = u.store.UpsertUser(txCtx, toInsert)
				} else {
					patch := store.UserProfilePatch{
						UserID:          peerID,
						ProfileSyncedAt: &nowMS,
						UpdatedAt:       nowMS,
					}
					// Review M4: Never overwrite a newer is_blocked written by mid-flight peer.block / OnPeerBlocked.
					if freshTx.block {
						b := res.IsBlocked
						patch.IsBlocked = &b
					}
					if userRec.Username != "" {
						v := userRec.Username
						patch.Username = &v
					}
					if len(userRec.Usernames) > 0 {
						v := slices.Clone(userRec.Usernames)
						patch.Usernames = &v
					}
					// Review M4 & R2-3: Never overwrite newer contact-owned fields (FirstName, LastName, Phone,
					// IsContact, IsMutualContact) written by mid-flight contact.manage / SyncContacts.
					if freshTx.contact {
						if userRec.FirstName != "" {
							v := userRec.FirstName
							patch.FirstName = &v
						}
						if userRec.LastName != "" {
							v := userRec.LastName
							patch.LastName = &v
						}
						if userRec.Phone != "" {
							v := userRec.Phone
							patch.Phone = &v
						}
					}
					if userRec.Bio != "" {
						v := userRec.Bio
						patch.Bio = &v
					}
					if userRec.AvatarFileID != "" {
						v := userRec.AvatarFileID
						patch.AvatarFileID = &v
					}
					if !userRec.Min {
						// Review M4: Never overwrite newer is_contact written by mid-flight contact.manage / SyncContacts.
						if freshTx.contact {
							isContact := userRec.IsContact
							isMutual := userRec.IsMutualContact
							patch.IsContact = &isContact
							patch.IsMutualContact = &isMutual
						}
						isDeleted := userRec.IsDeleted
						botHist := userRec.BotChatHistory
						botNoChats := userRec.BotNoChats
						patch.IsDeleted = &isDeleted
						patch.BotChatHistory = &botHist
						patch.BotNoChats = &botNoChats
					}
					seqChanged, err = u.store.UpdateUserProfile(txCtx, patch)
				}
				if err != nil {
					return err
				}
				storedUser, hasStoredUser, err = u.store.GetUser(txCtx, peerID)
				if err != nil {
					return err
				}
				if seqChanged {
					seq, sErr := u.store.DirectorySeq(txCtx)
					if sErr != nil {
						return sErr
					}
					if !hasStoredUser {
						storedUser = *userRec
					}
					d, dErr := u.buildUserSyncDelta(txCtx, seq, storedUser)
					if dErr != nil {
						return dErr
					}
					pendingDeltas = append(pendingDeltas, d)
				}
			} else {
				storedUser, hasStoredUser, err = u.store.GetUser(txCtx, peerID)
				if err != nil {
					return err
				}
			}

			// Update DM conversation volatile profile fields (mute_until, pinned_msg_id, profile_synced_at) if DM exists.
			if dm, dmOK, dmErr := u.store.GetConversation(txCtx, peerID); dmErr != nil {
				return dmErr
			} else if dmOK {
				dmPatch := store.ConversationProfilePatch{
					SessionID:       peerID,
					ProfileSyncedAt: &nowMS,
					UpdatedAt:       nowMS,
				}
				// Review M4: Preserve newer mute state if peer.notify_set / OnNotifySettings ran mid-flight.
				if res.HasNotify && freshTx.mute {
					m := res.Muted
					mu := res.MuteUntil
					dmPatch.Muted = &m
					dmPatch.MuteUntil = &mu
				}
				// M3: Never overwrite a newer conversations.pinned_msg_id written by mid-flight OnPinned*.
				if freshTx.pin {
					pid := res.PinnedMsgID
					dmPatch.PinnedMsgID = &pid
				}
				if _, upErr := u.store.UpdateConversationProfile(txCtx, dmPatch); upErr != nil {
					return upErr
				}
				storedConv, hasStoredConv, _ = u.store.GetConversation(txCtx, peerID)
				if !hasStoredConv {
					storedConv = dm
					hasStoredConv = true
				}
			}

		case tgid.KindChat, tgid.KindChannel:
			if res.Conversation != nil {
				prevConv, existed, gErr := u.store.GetConversation(txCtx, peerID)
				if gErr != nil {
					return gErr
				}
				var seqChanged bool
				if !existed {
					toInsert := *res.Conversation
					toInsert.SessionID = peerID
					toInsert.TGID = peer.PlainID
					toInsert.ProfileSyncedAt = nowMS
					toInsert.UpdatedAt = nowMS
					toInsert.CanPinMessages = res.CanPinMessages || res.Conversation.CanPinMessages
					toInsert.CanDeleteMessages = res.CanDeleteMessages || res.Conversation.CanDeleteMessages
					if !freshTx.pin {
						toInsert.PinnedMsgID = 0
					}
					if !freshTx.mute {
						toInsert.Muted = false
						toInsert.MuteUntil = 0
					}
					if res.ConversationMembership != "" {
						toInsert.Membership = res.ConversationMembership
					} else {
						toInsert.Membership = contract.MembershipPreview
					}
					seqChanged, err = u.store.UpsertConversationMetadata(txCtx, toInsert)
				} else {
					patch := store.ConversationProfilePatch{
						SessionID:       peerID,
						ProfileSyncedAt: &nowMS,
						UpdatedAt:       nowMS,
					}
					// CRITICAL: NEVER set patch.Membership so existing left/preview/joined is preserved.
					if res.Conversation.Title != "" {
						v := res.Conversation.Title
						patch.Title = &v
					}
					if res.Conversation.Username != "" {
						v := res.Conversation.Username
						patch.Username = &v
					}
					if len(res.Conversation.Usernames) > 0 {
						v := slices.Clone(res.Conversation.Usernames)
						patch.Usernames = &v
					}
					if res.Conversation.AvatarFileID != "" {
						v := res.Conversation.AvatarFileID
						patch.AvatarFileID = &v
					}
					if res.Conversation.Description != "" {
						v := res.Conversation.Description
						patch.Description = &v
					}
					if res.Conversation.MemberCount > 0 {
						v := res.Conversation.MemberCount
						patch.MemberCount = &v
						// B1 self-heal: if authoritative count grew beyond a legacy polluted count
						// that was falsely marked complete (e.g. 11 -> 8378), restore members_partial = true.
						if peer.Kind == tgid.KindChannel && res.Conversation.MemberCount > prevConv.MemberCount && !prevConv.MembersPartial {
							mp := true
							patch.MembersPartial = &mp
						}
					}
					// Opus Gate M2: Preserve newer CanPost/CanPinMessages/CanDeleteMessages if membership/rights changed mid-flight.
					if freshTx.rights {
						canPost := res.CanPost || res.Conversation.CanPost
						patch.CanPost = &canPost
						canPin := res.CanPinMessages || res.Conversation.CanPinMessages
						patch.CanPinMessages = &canPin
						canDel := res.CanDeleteMessages || res.Conversation.CanDeleteMessages
						patch.CanDeleteMessages = &canDel
					}
					isForum := res.Conversation.IsForum
					patch.IsForum = &isForum
					if res.LinkedDiscussionSessionID != "" {
						v := res.LinkedDiscussionSessionID
						patch.LinkedDiscussionSessionID = &v
					}
					// Review M4: Preserve newer mute state if peer.notify_set / OnNotifySettings ran mid-flight.
					if res.HasNotify && freshTx.mute {
						m := res.Muted
						mu := res.MuteUntil
						patch.Muted = &m
						patch.MuteUntil = &mu
					}
					// M3: Preserve newer conversations.pinned_msg_id if OnPinned* ran mid-flight.
					if freshTx.pin {
						pid := res.PinnedMsgID
						patch.PinnedMsgID = &pid
					}
					if peer.Kind == tgid.KindChannel || res.OnlineCount > 0 {
						oc := res.OnlineCount
						patch.OnlineCount = &oc
					}
					if res.InviteLink != "" {
						il := res.InviteLink
						patch.InviteLink = &il
					}
					if peer.Kind == tgid.KindChannel || res.BoostLevel > 0 {
						bl := res.BoostLevel
						patch.BoostLevel = &bl
					}
					seqChanged, err = u.store.UpdateConversationProfile(txCtx, patch)
				}
				if err != nil {
					return err
				}
				storedConv, hasStoredConv, err = u.store.GetConversation(txCtx, peerID)
				if err != nil {
					return err
				}
				if existed && hasStoredConv && prevConv.Membership == contract.MembershipJoined {
					if prevConv.MemberCount != storedConv.MemberCount {
						memberCountChanged = true
					}
					if prevConv.CanDeleteMessages != storedConv.CanDeleteMessages ||
						prevConv.CanPinMessages != storedConv.CanPinMessages ||
						prevConv.CanPost != storedConv.CanPost {
						rightsChanged = true
					}
				}
				if seqChanged {
					seq, sErr := u.store.DirectorySeq(txCtx)
					if sErr != nil {
						return sErr
					}
					if !hasStoredConv {
						storedConv = *res.Conversation
					}
					d, dErr := u.buildConversationSyncDelta(txCtx, seq, prevConv, existed, storedConv)
					if dErr != nil {
						return dErr
					}
					pendingDeltas = append(pendingDeltas, d)
				}
			} else {
				storedConv, hasStoredConv, err = u.store.GetConversation(txCtx, peerID)
				if err != nil {
					return err
				}
			}
		}

		for _, extra := range res.ExtraUsers {
			if extra.UserID == "" {
				continue
			}
			sc, upErr := u.store.UpsertUser(txCtx, extra)
			if upErr != nil {
				return upErr
			}
			if sc {
				seq, sErr := u.store.DirectorySeq(txCtx)
				if sErr != nil {
					return sErr
				}
				su, ok, _ := u.store.GetUser(txCtx, extra.UserID)
				if !ok {
					su = extra
				}
				d, dErr := u.buildUserSyncDelta(txCtx, seq, su)
				if dErr != nil {
					return dErr
				}
				pendingDeltas = append(pendingDeltas, d)
			}
		}
		return nil
	})
	if txErr == nil && len(pendingDeltas) > 0 {
		u.enqueueSyncDeltas(pendingDeltas)
	}
	u.dirDeltaMu.Unlock()
	if txErr != nil {
		return errors.ErrInternal.Wrap(txErr, "Failed to persist peer profile.")
	}
	if memberCountChanged || rightsChanged {
		u.emitSessionStateUpdated(ctx, peerID, "", []string{"profile"})
	}

	prof := u.assembleOnlinePeerProfile(ctx, peer, res, storedUser, hasStoredUser, storedConv, hasStoredConv, freshTx, now)
	// M3 / Review M4: Populate profileCache ONLY if NO state generation (contact/block/mute/pin) advanced since before FetchPeerProfile.
	u.pinnedCacheMu.RLock()
	if u.peerStateGenerationLocked(peerID) == genBefore {
		u.profileCacheMu.Lock()
		u.profileCache[peerID] = profileCacheEntry{profile: prof, fetchedAt: now}
		u.profileCacheMu.Unlock()
	}
	u.pinnedCacheMu.RUnlock()
	return call.JSON(prof)
}

func (u *UserService) assembleOnlinePeerProfile(
	ctx context.Context,
	peer tgid.Peer,
	res mtproto.PeerProfileResult,
	storedUser store.UserRecord,
	hasStoredUser bool,
	storedConv store.ConversationRecord,
	hasStoredConv bool,
	fresh peerProfileFreshness,
	now time.Time,
) contract.PeerProfile {
	peerID := peer.SessionID()
	prof := contract.PeerProfile{
		PeerID: peerID,
	}

	switch peer.Kind {
	case tgid.KindUser:
		usr := storedUser
		if !hasStoredUser && res.User != nil {
			usr = *res.User
		}
		prof.PeerKind = "user"
		if usr.IsBot {
			prof.PeerKind = "bot"
		}
		prof.Title = mapper.UserDisplayName(usr)
		prof.Username = usr.Username
		prof.Usernames = usr.Usernames
		prof.AvatarURL = usr.AvatarFileID
		prof.Bio = usr.Bio
		prof.Phone = usr.Phone
		prof.IsSelf = res.IsSelf || peer.PlainID == u.selfUserID()
		prof.IsContact = usr.IsContact
		prof.IsMutualContact = usr.IsMutualContact
		prof.IsDeleted = usr.IsDeleted
		if !fresh.block && hasStoredUser {
			prof.IsBlocked = storedUser.IsBlocked
		} else {
			prof.IsBlocked = res.IsBlocked
		}
		prof.CanPinMessages = true
		prof.CommonChatsCount = res.CommonChatsCount
		if hasStoredConv && storedConv.Membership == contract.MembershipJoined {
			prof.HasDirectSession = true
			prof.Membership = storedConv.Membership
		}
		if res.HasNotify && fresh.mute {
			prof.MuteUntil = res.MuteUntil
			if res.MuteUntil > 0 {
				prof.Muted = res.MuteUntil > now.Unix()
			} else {
				prof.Muted = res.Muted
			}
		} else if hasStoredConv {
			prof.MuteUntil = storedConv.MuteUntil
			prof.Muted = storedConv.EffectiveMuted(now)
		}
		p := u.lookupPresence(peerID, usr.IsBot, now)
		prof.Presence = &p
		if res.BotInfo != nil {
			prof.BotInfo = res.BotInfo
		} else if usr.IsBot {
			prof.BotInfo = buildLocalBotProfileInfo(usr, u.getCachedBotCommandsOnly(peerID))
		}
		if !fresh.pin && hasStoredConv {
			if storedConv.PinnedMsgID > 0 {
				prof.PinnedMessage = lookupLocalPinnedSummary(ctx, u.store, peerID, storedConv.PinnedMsgID)
			}
		} else {
			pinnedID := res.PinnedMsgID
			if pinnedID == 0 && hasStoredConv {
				pinnedID = storedConv.PinnedMsgID
			}
			if res.PinnedMessage != nil {
				prof.PinnedMessage = res.PinnedMessage
			} else if pinnedID > 0 {
				prof.PinnedMessage = lookupLocalPinnedSummary(ctx, u.store, peerID, pinnedID)
			}
		}

	case tgid.KindChat, tgid.KindChannel:
		conv := storedConv
		if !hasStoredConv && res.Conversation != nil {
			conv = *res.Conversation
		}
		prof.PeerKind = conv.ChatType
		if prof.PeerKind == "" {
			if peer.Kind == tgid.KindChat {
				prof.PeerKind = contract.ChatTypeGroup
			} else {
				prof.PeerKind = contract.ChatTypeSupergroup
			}
		}
		prof.Title = conv.Title
		if prof.Title == "" {
			prof.Title = peerID
		}
		prof.Username = conv.Username
		prof.Usernames = conv.Usernames
		prof.AvatarURL = conv.AvatarFileID
		prof.Bio = conv.Description
		prof.Membership = conv.Membership
		if prof.Membership == "" {
			prof.Membership = res.ConversationMembership
		}
		if res.HasNotify && fresh.mute {
			prof.MuteUntil = res.MuteUntil
			if res.MuteUntil > 0 {
				prof.Muted = res.MuteUntil > now.Unix()
			} else {
				prof.Muted = res.Muted
			}
		} else {
			prof.MuteUntil = conv.MuteUntil
			prof.Muted = conv.EffectiveMuted(now)
		}
		prof.MemberCount = conv.MemberCount
		prof.OnlineCount = conv.OnlineCount
		if res.OnlineCount > 0 {
			prof.OnlineCount = res.OnlineCount
		}
		prof.CanViewMembers = res.CanViewMembers
		prof.CanInviteUsers = res.CanInviteUsers
		if !fresh.rights && hasStoredConv {
			prof.CanPost = storedConv.CanPost
			prof.CanPinMessages = storedConv.CanPinMessages
			prof.CanDeleteMessages = storedConv.CanDeleteMessages
		} else {
			prof.CanPost = res.CanPost || conv.CanPost
			if hasStoredConv {
				prof.CanPinMessages = storedConv.CanPinMessages
				prof.CanDeleteMessages = storedConv.CanDeleteMessages
			} else {
				prof.CanPinMessages = res.CanPinMessages || conv.CanPinMessages
				prof.CanDeleteMessages = res.CanDeleteMessages || conv.CanDeleteMessages
			}
		}
		prof.IsForum = conv.IsForum
		prof.InviteLink = conv.InviteLink
		if res.InviteLink != "" {
			prof.InviteLink = res.InviteLink
		}
		prof.BoostLevel = conv.BoostLevel
		if res.BoostLevel > 0 {
			prof.BoostLevel = res.BoostLevel
		}
		prof.LinkedDiscussionSessionID = conv.LinkedDiscussionSessionID
		if res.LinkedDiscussionSessionID != "" {
			prof.LinkedDiscussionSessionID = res.LinkedDiscussionSessionID
		}
		prof.LinkedDiscussionTitle = res.LinkedDiscussionTitle
		prof.LinkedDiscussionUsername = res.LinkedDiscussionUsername
		if prof.LinkedDiscussionSessionID != "" && prof.LinkedDiscussionTitle == "" {
			if linkedConv, ok, _ := u.store.GetConversation(ctx, prof.LinkedDiscussionSessionID); ok {
				prof.LinkedDiscussionTitle = linkedConv.Title
				prof.LinkedDiscussionUsername = linkedConv.Username
			}
		}
		if !fresh.pin && hasStoredConv {
			if storedConv.PinnedMsgID > 0 {
				prof.PinnedMessage = lookupLocalPinnedSummary(ctx, u.store, peerID, storedConv.PinnedMsgID)
			}
		} else {
			pinnedID := res.PinnedMsgID
			if pinnedID == 0 {
				pinnedID = conv.PinnedMsgID
			}
			if res.PinnedMessage != nil {
				prof.PinnedMessage = res.PinnedMessage
			} else if pinnedID > 0 {
				prof.PinnedMessage = lookupLocalPinnedSummary(ctx, u.store, peerID, pinnedID)
			}
		}
	}

	return prof
}

func (u *UserService) getCachedBotCommandsOnly(sessionID string) []contract.BotCommand {
	u.botCmdMu.RLock()
	entry, ok := u.botCmdCache[sessionID]
	u.botCmdMu.RUnlock()
	if !ok || entry.isError {
		return nil
	}
	return slices.Clone(entry.commands)
}

func (u *UserService) handleGroupMembers(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID string `json:"sessionID"`
		Filter    string `json:"filter,omitempty"`
		Query     string `json:"query,omitempty"`
		Offset    int    `json:"offset,omitempty"`
		Limit     int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid group.members arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil || (peer.Kind != tgid.KindChat && peer.Kind != tgid.KindChannel) {
		return errors.ErrInvalidArgument.New("group.members requires a valid group, supergroup, or channel sessionID.")
	}
	filter := req.Filter
	if filter == "" {
		filter = "recent"
	}
	switch filter {
	case "recent", "admins", "bots", "search":
	default:
		return errors.ErrInvalidArgument.New("filter must be one of recent, admins, bots, search.")
	}
	if req.Offset < 0 {
		return errors.ErrInvalidArgument.New("offset must be >= 0.")
	}
	limit := req.Limit
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return errors.ErrInvalidArgument.New("limit must be between 1 and 200.")
	}

	presenceFn := func(uid string, isBot bool) *contract.UserPresence {
		p := u.lookupPresence(uid, isBot, u.now())
		return &p
	}

	if !u.isUpstreamOnline() {
		resp, lErr := buildLocalGroupMembersPage(ctx, u.store, u.selfUserID(), peer.SessionID(), filter, req.Query, req.Offset, limit, presenceFn, "local_cached")
		if lErr != nil {
			return lErr
		}
		return call.JSON(resp)
	}

	res, fErr := u.backend.FetchGroupMembersPage(ctx, peer, filter, req.Query, req.Offset, limit)
	if fErr != nil {
		if !telegram.IsFrozen(fErr) && !telegram.IsAuthLost(fErr) {
			if _, isFlood := mtproto.RetryAfterSeconds(fErr); !isFlood {
				if resp, lErr := buildLocalGroupMembersPage(ctx, u.store, u.selfUserID(), peer.SessionID(), filter, req.Query, req.Offset, limit, presenceFn, "local_cached"); lErr == nil {
					return call.JSON(resp)
				}
			}
		}
		return u.failUserCall(call, fErr, nil)
	}

	for uid, p := range res.Presences {
		u.presence.Set(uid, p)
	}
	u.observeUserRecordsBotPresence(res.Users)
	for _, m := range res.Members {
		if m.IsBot && m.UserID != "" {
			u.presence.Set(m.UserID, contract.UserPresence{Kind: "bot"})
		}
	}
	if len(res.Users) > 0 {
		_ = u.upsertUsersAndEmitDeltas(ctx, res.Users)
	}

	if res.Hidden {
		totalCount := res.TotalCount
		if totalCount == 0 {
			if conv, ok, _ := u.store.GetConversation(ctx, peer.SessionID()); ok {
				totalCount = conv.MemberCount
			}
		}
		return call.JSON(GroupMembersResponse{
			Members:    []contract.GroupMemberItem{},
			TotalCount: totalCount,
			HasMore:    false,
			NextOffset: 0,
			Hidden:     true,
			Scope:      "upstream",
		})
	}

	members := res.Members
	if members == nil {
		members = []contract.GroupMemberItem{}
	}
	now := u.now()
	for i := range members {
		p := u.lookupPresence(members[i].UserID, members[i].IsBot, now)
		members[i].Presence = &p
	}
	return call.JSON(GroupMembersResponse{
		Members:    members,
		TotalCount: res.TotalCount,
		HasMore:    res.HasMore,
		NextOffset: res.NextOffset,
		Scope:      "upstream",
	})
}

func (u *UserService) handlePeerCommonGroups(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		UserID          string `json:"userID"`
		SourceSessionID string `json:"sourceSessionID,omitempty"`
		SourceMessageID string `json:"sourceMessageID,omitempty"`
		MaxID           int64  `json:"maxID,omitempty"`
		Limit           int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.common_groups arguments.")
	}
	peer, err := tgid.ParseSessionID(req.UserID)
	if err != nil || peer.Kind != tgid.KindUser {
		return errors.ErrInvalidArgument.New("peer.common_groups requires a valid Telegram userID.")
	}
	if req.MaxID < 0 {
		return errors.ErrInvalidArgument.New("maxID must be >= 0.")
	}
	limit := req.Limit
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 100 {
		return errors.ErrInvalidArgument.New("limit must be between 1 and 100.")
	}

	if peer.PlainID != u.selfUserID() {
		resolvedUser, hashErr := u.ensureNonMinUserHash(ctx, peer.PlainID, req.SourceSessionID, req.SourceMessageID)
		if hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
		if resolvedUser != nil {
			_ = u.upsertUsersAndEmitDeltas(ctx, []store.UserRecord{*resolvedUser})
		}
	}

	res, fErr := u.backend.FetchCommonChats(ctx, peer.PlainID, req.MaxID, limit)
	if fErr != nil {
		return u.failUserCall(call, fErr, nil)
	}
	groups := res.Groups
	if groups == nil {
		groups = []contract.CommonGroupItem{}
	}
	return call.JSON(CommonGroupsResponse{
		Groups:    groups,
		HasMore:   res.HasMore,
		NextMaxID: res.NextMaxID,
	})
}

func (u *UserService) handlePeerOnlineCount(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID string `json:"sessionID"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.online_count arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil || (peer.Kind != tgid.KindChat && peer.Kind != tgid.KindChannel) {
		return errors.ErrInvalidArgument.New("peer.online_count requires a valid group, supergroup, or channel sessionID.")
	}
	sid := peer.SessionID()
	now := u.now().UTC()

	// Telegram's messages.getOnlines only supports supergroups/channels (InputPeerChannel),
	// not basic groups (InputPeerChat). Return 200 with onlineCount=0, supported=false without RPC.
	if peer.Kind == tgid.KindChat {
		supported := false
		return call.JSON(OnlineCountResponse{
			OnlineCount: 0,
			CachedAt:    now.Format(time.RFC3339),
			Supported:   &supported,
		})
	}

	u.onlineCountMu.RLock()
	cached, hit := u.onlineCountCache[sid]
	u.onlineCountMu.RUnlock()
	if hit && now.Sub(cached.cachedAt) < inspectorCacheTTL {
		return call.JSON(OnlineCountResponse{
			OnlineCount: cached.count,
			CachedAt:    cached.cachedAt.UTC().Format(time.RFC3339),
		})
	}

	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	count, fErr := u.backend.FetchOnlineCount(ctx, peer)
	if fErr != nil {
		return u.failUserCall(call, fErr, nil)
	}

	// Update conversations.online_count (excluded from directoryProjection -> ZERO directory_seq bump).
	_, _ = u.store.UpdateConversationProfile(ctx, store.ConversationProfilePatch{
		SessionID:   sid,
		OnlineCount: &count,
		UpdatedAt:   now.UnixMilli(),
	})

	u.onlineCountMu.Lock()
	u.onlineCountCache[sid] = onlineCountCacheEntry{count: count, cachedAt: now}
	u.onlineCountMu.Unlock()

	return call.JSON(OnlineCountResponse{
		OnlineCount: count,
		CachedAt:    now.Format(time.RFC3339),
	})
}

func (u *UserService) handlePeerBoosts(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID string `json:"sessionID"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.boosts arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil || peer.Kind != tgid.KindChannel {
		return errors.ErrInvalidArgument.New("peer.boosts is only supported for supergroups and channels.")
	}
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}

	res, fErr := u.backend.FetchBoostsStatus(ctx, peer)
	if fErr != nil {
		return u.failUserCall(call, fErr, nil)
	}

	// Update conversations.boost_level (excluded from directoryProjection -> ZERO directory_seq bump).
	level := res.Level
	_, _ = u.store.UpdateConversationProfile(ctx, store.ConversationProfilePatch{
		SessionID:  peer.SessionID(),
		BoostLevel: &level,
		UpdatedAt:  u.now().UnixMilli(),
	})

	return call.JSON(res)
}

func (u *UserService) handleMessagePinned(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID    string `json:"sessionID"`
		SubsessionID string `json:"subsessionID,omitempty"`
		Limit        int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.pinned arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	if req.SubsessionID != "" {
		if _, _, tErr := tgid.ParseTopicSubsessionID(req.SubsessionID); tErr != nil {
			return errors.ErrInvalidArgument.New("Invalid subsessionID.")
		}
	}
	limit := req.Limit
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > 50 {
		return errors.ErrInvalidArgument.New("limit must be between 1 and 50.")
	}

	sid := peer.SessionID()
	cacheKey := pinnedCacheKey(sid, req.SubsessionID)
	now := u.now()

	if !u.isUpstreamOnline() {
		resp, lErr := buildLocalPinnedMessages(ctx, u.store, sid, req.SubsessionID, limit)
		if lErr != nil {
			return lErr
		}
		return call.JSON(resp)
	}

	u.pinnedCacheMu.RLock()
	genBefore := u.peerGen[sid].pin
	cached, hit := u.pinnedCache[cacheKey]
	u.pinnedCacheMu.RUnlock()
	if hit && now.Sub(cached.cachedAt) < inspectorCacheTTL && (cached.fetchedLimit >= limit || len(cached.items) == cached.totalCount) {
		items := cached.items
		if len(items) > limit {
			items = items[:limit]
		}
		if items == nil {
			items = []contract.PinnedMessageSummary{}
		}
		return call.JSON(PinnedMessagesResponse{
			Items:      items,
			TotalCount: cached.totalCount,
		})
	}

	conv, convOK, _ := u.store.GetConversation(ctx, sid)
	isForum := convOK && conv.IsForum
	res, fErr := u.backend.FetchPinnedMessages(ctx, peer, req.SubsessionID, isForum, limit)
	if fErr != nil {
		if !telegram.IsFrozen(fErr) && !telegram.IsAuthLost(fErr) {
			if _, isFlood := mtproto.RetryAfterSeconds(fErr); !isFlood {
				if resp, lErr := buildLocalPinnedMessages(ctx, u.store, sid, req.SubsessionID, limit); lErr == nil {
					return call.JSON(resp)
				}
			}
		}
		return u.failUserCall(call, fErr, nil)
	}

	if len(res.Users) > 0 {
		_ = u.upsertUsersAndEmitDeltas(ctx, res.Users)
	}

	// M4: Strictly enforce requested subsessionID isolation (including General subsessionID == "").
	items := make([]contract.PinnedMessageSummary, 0, len(res.Items))
	dropped := 0
	for _, item := range res.Items {
		if item.SubsessionID != req.SubsessionID {
			dropped++
			continue
		}
		items = append(items, item)
	}
	total := res.TotalCount
	if dropped > 0 {
		if total <= len(res.Items) {
			total = len(items)
		} else {
			total -= dropped
			if len(items) == 0 && len(res.Items) < limit {
				total = 0
			}
		}
	}
	if total < len(items) {
		total = len(items)
	}

	// M3: Populate pinnedCache ONLY if pinGen has not advanced since before FetchPinnedMessages.
	u.pinnedCacheMu.Lock()
	if u.peerGen[sid].pin == genBefore {
		u.pinnedCache[cacheKey] = pinnedCacheEntry{
			items:        slices.Clone(items),
			totalCount:   total,
			fetchedLimit: limit,
			cachedAt:     now,
		}
	}
	u.pinnedCacheMu.Unlock()

	return call.JSON(PinnedMessagesResponse{
		Items:      items,
		TotalCount: total,
	})
}

// --- BotService PR #4 Online Inspector Hydration & Cache Helpers ---

type botPeerStateGen struct {
	pin   uint64
	leave uint64
}

type botProfileCacheEntry struct {
	profile   contract.PeerProfile
	fetchedAt time.Time
}

type botPinnedCacheEntry struct {
	pinned    *contract.PinnedMessageSummary
	fetchedAt time.Time
}

func clonePinnedSummary(p *contract.PinnedMessageSummary) *contract.PinnedMessageSummary {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func (b *BotService) isUpstreamOnline() bool {
	b.mu.RLock()
	st := b.connectionState
	b.mu.RUnlock()
	switch st {
	case contract.ConnectionStateAuthExpired,
		contract.ConnectionStateWebhookConflict,
		contract.ConnectionStateFrozen,
		contract.ConnectionStateProxyError,
		contract.ConnectionStateFloodWait,
		contract.ConnectionStateStopped,
		contract.ConnectionStateReconnecting,
		contract.ConnectionStateConnecting:
		return false
	default:
		return true
	}
}

func (b *BotService) selfUserID() int64 {
	b.mu.RLock()
	su := b.selfUser
	b.mu.RUnlock()
	if su != nil && su.ID > 0 {
		return su.ID
	}
	return b.boundTGID
}

func (b *BotService) peerStateGenerationLocked(key string) botPeerStateGen {
	return b.peerGen[key]
}

func (b *BotService) peerStateGeneration(key string) botPeerStateGen {
	b.pinnedCacheMu.RLock()
	g := b.peerGen[key]
	b.pinnedCacheMu.RUnlock()
	return g
}

func (b *BotService) invalidatePeerProfileCache(peerID string) {
	if peerID == "" {
		return
	}
	b.profileCacheMu.Lock()
	delete(b.profileCache, peerID)
	b.profileCacheMu.Unlock()
}

func (b *BotService) bumpLeaveGenAndInvalidate(sessionID string) {
	if sessionID == "" {
		return
	}
	// Strict lock order: pinnedCacheMu -> profileCacheMu.
	b.pinnedCacheMu.Lock()
	g := b.peerGen[sessionID]
	g.leave++
	b.peerGen[sessionID] = g
	delete(b.pinnedCache, sessionID)
	b.profileCacheMu.Lock()
	delete(b.profileCache, sessionID)
	b.profileCacheMu.Unlock()
	b.pinnedCacheMu.Unlock()
}

func (b *BotService) advancePinGenerationAndInvalidate(sessionID string) (prevBatch lastPinBatch, hasPrevBatch bool) {
	if sessionID == "" {
		return lastPinBatch{}, false
	}
	// Strict lock order: pinnedCacheMu -> profileCacheMu.
	b.pinnedCacheMu.Lock()
	g := b.peerGen[sessionID]
	g.pin++
	b.peerGen[sessionID] = g
	prevBatch, hasPrevBatch = b.lastPin[sessionID]
	delete(b.pinnedCache, sessionID)
	b.profileCacheMu.Lock()
	delete(b.profileCache, sessionID)
	b.profileCacheMu.Unlock()
	b.pinnedCacheMu.Unlock()
	return prevBatch, hasPrevBatch
}

func (b *BotService) emitSessionStateUpdated(ctx context.Context, sessionID, peerID string, changed []string) {
	if len(changed) == 0 {
		return
	}
	payload := sessionStateUpdatedPayload{
		SessionID: sessionID,
		PeerID:    peerID,
		Changed:   changed,
	}
	b.emitEvent(ctx, func() (model.Event, error) {
		return morningchannel.NewEvent(contract.EventSessionStateUpdated, payload)
	})
}

func (b *BotService) enqueueSyncDeltas(deltas []model.SyncDelta) {
	if len(deltas) == 0 {
		return
	}
	evs := make([]model.Event, 0, len(deltas))
	for _, delta := range deltas {
		ev, err := morningchannel.SyncDeltaEvent(delta)
		if err != nil {
			continue
		}
		evs = append(evs, ev)
	}
	if len(evs) == 0 {
		return
	}
	b.events.Enqueue(evs...)
}

func (b *BotService) buildUserSyncDelta(ctx context.Context, seq int64, storedUser store.UserRecord) (model.SyncDelta, error) {
	eligible := storedUser.IsContact
	if !eligible && !storedUser.IsDeleted {
		conv, exists, err := b.store.GetConversation(ctx, storedUser.UserID)
		if err != nil {
			return model.SyncDelta{}, err
		}
		if exists && conv.Membership == contract.MembershipJoined &&
			(conv.ChatType == contract.ChatTypePrivate || conv.ChatType == contract.ChatTypeBot) {
			eligible = true
		}
	}
	if !eligible {
		return model.SyncDelta{
			Seq:               seq,
			RemovedContactIDs: []string{storedUser.UserID},
		}, nil
	}
	return model.SyncDelta{
		Seq:      seq,
		Contacts: []model.Contact{mapper.UserToModelContact(storedUser)},
	}, nil
}

func (b *BotService) buildModelGroup(ctx context.Context, conv store.ConversationRecord) (model.Group, error) {
	members, err := b.store.ListGroupMembers(ctx, conv.SessionID)
	if err != nil {
		return model.Group{}, err
	}
	usersByID := make(map[string]store.UserRecord, len(members))
	for _, m := range members {
		if usr, ok, err := b.store.GetUser(ctx, m.UserID); err == nil && ok {
			usersByID[m.UserID] = usr
		}
	}
	return mapper.GroupToModelGroup(conv, members, usersByID), nil
}

func (b *BotService) buildConversationSyncDelta(ctx context.Context, seq int64, prev store.ConversationRecord, existed bool, stored store.ConversationRecord) (model.SyncDelta, error) {
	if stored.ChatType == contract.ChatTypePrivate || stored.ChatType == contract.ChatTypeBot {
		uid := stored.PeerUserID
		if uid == "" {
			uid = stored.SessionID
		}
		storedUser, ok, err := b.store.GetUser(ctx, uid)
		if err != nil {
			return model.SyncDelta{}, err
		}
		if !ok {
			storedUser = store.UserRecord{
				UserID:       uid,
				IsBot:        stored.ChatType == contract.ChatTypeBot,
				Username:     stored.Username,
				Usernames:    stored.Usernames,
				FirstName:    stored.Title,
				AvatarFileID: stored.AvatarFileID,
			}
		}
		return b.buildUserSyncDelta(ctx, seq, storedUser)
	}
	wasInDir := existed && prev.Membership == contract.MembershipJoined
	nowInDir := stored.Membership == contract.MembershipJoined
	if wasInDir && !nowInDir {
		return model.SyncDelta{
			Seq:             seq,
			RemovedGroupIDs: []string{stored.SessionID},
		}, nil
	}
	grp, err := b.buildModelGroup(ctx, stored)
	if err != nil {
		return model.SyncDelta{}, err
	}
	return model.SyncDelta{
		Seq:    seq,
		Groups: []model.Group{grp},
	}, nil
}

func botAdminCanPinMessages(m botapi.ChatMember, chatType string) bool {
	switch m.Status {
	case "creator":
		return true
	case "administrator":
		if chatType == contract.ChatTypeChannel {
			return m.CanEditMessages
		}
		return m.CanPinMessages
	default:
		return false
	}
}

func botAdminCanDeleteMessages(m botapi.ChatMember) bool {
	switch m.Status {
	case "creator":
		return true
	case "administrator":
		return m.CanDeleteMessages
	default:
		return false
	}
}

func (b *BotService) setBotAdminPinRight(sessionID string, canPin bool) {
	if sessionID == "" {
		return
	}
	b.pinnedCacheMu.Lock()
	b.botAdminPinRight[sessionID] = canPin
	b.pinnedCacheMu.Unlock()
}

func (b *BotService) getBotAdminPinRight(sessionID string) (canPin bool, known bool) {
	if sessionID == "" {
		return false, false
	}
	b.pinnedCacheMu.RLock()
	canPin, known = b.botAdminPinRight[sessionID]
	b.pinnedCacheMu.RUnlock()
	return canPin, known
}

func (b *BotService) setBotAdminDeleteRight(sessionID string, canDelete bool) {
	if sessionID == "" {
		return
	}
	b.pinnedCacheMu.Lock()
	b.botAdminDeleteRight[sessionID] = canDelete
	b.pinnedCacheMu.Unlock()
}

func (b *BotService) getBotAdminDeleteRight(sessionID string) (canDelete bool, known bool) {
	if sessionID == "" {
		return false, false
	}
	b.pinnedCacheMu.RLock()
	canDelete, known = b.botAdminDeleteRight[sessionID]
	b.pinnedCacheMu.RUnlock()
	return canDelete, known
}

func (b *BotService) setKnownPinned(sessionID string, summary *contract.PinnedMessageSummary) {
	if sessionID == "" {
		return
	}
	b.pinnedCacheMu.Lock()
	if summary == nil {
		delete(b.knownPinned, sessionID)
	} else {
		b.knownPinned[sessionID] = clonePinnedSummary(summary)
	}
	b.pinnedCacheMu.Unlock()
}

func (b *BotService) getKnownPinned(sessionID string) *contract.PinnedMessageSummary {
	if sessionID == "" {
		return nil
	}
	b.pinnedCacheMu.RLock()
	kp := clonePinnedSummary(b.knownPinned[sessionID])
	b.pinnedCacheMu.RUnlock()
	return kp
}

func (b *BotService) recordPendingSelfPinEcho(sessionID string, msgID int64) {
	if sessionID == "" || msgID <= 0 {
		return
	}
	b.pinnedCacheMu.Lock()
	m := b.pendingSelfPinEcho[sessionID]
	if m == nil {
		m = make(map[int64]int)
		b.pendingSelfPinEcho[sessionID] = m
	}
	m[msgID]++
	b.pinnedCacheMu.Unlock()
}

func (b *BotService) consumePendingSelfPinEcho(sessionID string, msgID int64) bool {
	if sessionID == "" || msgID <= 0 {
		return false
	}
	b.pinnedCacheMu.Lock()
	defer b.pinnedCacheMu.Unlock()
	m := b.pendingSelfPinEcho[sessionID]
	if m == nil || m[msgID] <= 0 {
		return false
	}
	m[msgID]--
	if m[msgID] == 0 {
		delete(m, msgID)
	}
	if len(m) == 0 {
		delete(b.pendingSelfPinEcho, sessionID)
	}
	return true
}

func (b *BotService) buildBotLocalPinnedMessages(ctx context.Context, sessionID, subsessionID string, limit int) (PinnedMessagesResponse, error) {
	if limit <= 0 {
		return PinnedMessagesResponse{Items: []contract.PinnedMessageSummary{}, TotalCount: 0}, nil
	}
	if kp := b.getKnownPinned(sessionID); kp != nil {
		if kp.SubsessionID == subsessionID {
			return PinnedMessagesResponse{
				Items:      []contract.PinnedMessageSummary{*kp},
				TotalCount: 1,
			}, nil
		}
	}

	conv, ok, err := b.store.GetConversation(ctx, sessionID)
	if err != nil {
		return PinnedMessagesResponse{}, errors.ErrInternal.Wrap(err, "Failed to read conversation.")
	}
	if !ok || conv.PinnedMsgID <= 0 {
		return PinnedMessagesResponse{Items: []contract.PinnedMessageSummary{}, TotalCount: 0}, nil
	}
	msg, msgOK, err := b.store.GetMessage(ctx, sessionID, conv.PinnedMsgID)
	if err != nil {
		return PinnedMessagesResponse{}, errors.ErrInternal.Wrap(err, "Failed to read pinned message.")
	}
	if msgOK && !msg.IsDeleted {
		if msg.SubsessionID != subsessionID {
			return PinnedMessagesResponse{Items: []contract.PinnedMessageSummary{}, TotalCount: 0}, nil
		}
		summary := buildPinnedSummaryFromRecord(ctx, b.store, msg)
		return PinnedMessagesResponse{
			Items:      []contract.PinnedMessageSummary{summary},
			TotalCount: 1,
		}, nil
	}
	// M4: In a forum supergroup, when the pinned message row is absent from local SQLite and its
	// subsession is NOT verified as General (""), NEVER fabricate a General pin item.
	if subsessionID != "" || conv.IsForum {
		return PinnedMessagesResponse{Items: []contract.PinnedMessageSummary{}, TotalCount: 0}, nil
	}
	return PinnedMessagesResponse{
		Items: []contract.PinnedMessageSummary{
			{
				MessageID: strconv.FormatInt(conv.PinnedMsgID, 10),
				Snippet:   "",
			},
		},
		TotalCount: 1,
	}, nil
}

func (b *BotService) applyPinStateMutation(ctx context.Context, sessionID string, pinned bool, msgID int64, summary *contract.PinnedMessageSummary) error {
	if sessionID == "" || msgID <= 0 {
		return nil
	}
	ids := []int64{msgID}
	b.dirDeltaMu.Lock()
	prevBatch, hasPrevBatch := b.advancePinGenerationAndInvalidate(sessionID)
	sameAsLastBatch := hasPrevBatch && prevBatch.pinned == pinned && slices.Equal(prevBatch.ids, ids)

	conv, exists, err := b.store.GetConversation(ctx, sessionID)
	if err != nil {
		b.dirDeltaMu.Unlock()
		return err
	}

	// Determine whether this pin belongs to a forum topic (non-General) so we never pollute
	// General's conversations.pinned_msg_id with a topic pin (M4).
	pinSubsession := ""
	if summary != nil {
		pinSubsession = summary.SubsessionID
	} else if pinned {
		if localMsg, ok, gErr := b.store.GetMessage(ctx, sessionID, msgID); gErr == nil && ok && !localMsg.IsDeleted {
			pinSubsession = localMsg.SubsessionID
			s := buildPinnedSummaryFromRecord(ctx, b.store, localMsg)
			summary = &s
		}
	}

	b.pinnedCacheMu.Lock()
	if pinned {
		if summary != nil {
			b.knownPinned[sessionID] = clonePinnedSummary(summary)
		} else {
			delete(b.knownPinned, sessionID)
		}
	} else {
		if kp := b.knownPinned[sessionID]; kp != nil && kp.MessageID == strconv.FormatInt(msgID, 10) {
			delete(b.knownPinned, sessionID)
		}
	}
	b.pinnedCacheMu.Unlock()

	stateChanged := false
	if pinned {
		if exists && pinSubsession == "" && msgID != conv.PinnedMsgID {
			if _, upErr := b.store.UpdateConversationProfile(ctx, store.ConversationProfilePatch{
				SessionID:   sessionID,
				PinnedMsgID: &msgID,
				UpdatedAt:   b.now().UnixMilli(),
			}); upErr != nil {
				b.dirDeltaMu.Unlock()
				return upErr
			}
			stateChanged = true
		} else {
			stateChanged = !(sameAsLastBatch && prevBatch.emitted)
		}
	} else {
		if exists && conv.PinnedMsgID > 0 && conv.PinnedMsgID == msgID {
			zero := int64(0)
			if _, upErr := b.store.UpdateConversationProfile(ctx, store.ConversationProfilePatch{
				SessionID:   sessionID,
				PinnedMsgID: &zero,
				UpdatedAt:   b.now().UnixMilli(),
			}); upErr != nil {
				b.dirDeltaMu.Unlock()
				return upErr
			}
			stateChanged = true
		} else {
			stateChanged = !(sameAsLastBatch && prevBatch.emitted)
		}
	}

	b.pinnedCacheMu.Lock()
	b.lastPin[sessionID] = lastPinBatch{
		pinned:  pinned,
		ids:     ids,
		emitted: stateChanged || (sameAsLastBatch && prevBatch.emitted),
	}
	b.pinnedCacheMu.Unlock()
	b.dirDeltaMu.Unlock()

	if stateChanged {
		b.emitSessionStateUpdated(ctx, sessionID, "", []string{"pin"})
	}
	return nil
}

func mergeBotPrimaryUsername(newPrimary, prevPrimary string, prevAll []string) []string {
	primary := strings.TrimPrefix(strings.TrimSpace(newPrimary), "@")
	if primary == "" {
		return slices.Clone(prevAll)
	}
	prevPrim := strings.TrimPrefix(strings.TrimSpace(prevPrimary), "@")
	seen := make(map[string]struct{}, 1+len(prevAll))
	out := make([]string, 0, 1+len(prevAll))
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
		out = append(out, u)
	}
	// If the primary username did not change (case-insensitively), keep existing order and aliases intact.
	if prevPrim != "" && strings.EqualFold(primary, prevPrim) && len(prevAll) > 0 {
		for _, item := range prevAll {
			add(item)
		}
		add(primary)
		return out
	}
	// Primary username changed (or was newly added): place new primary first and retain any extra Fragment aliases.
	add(primary)
	for _, item := range prevAll {
		if prevPrim != "" && strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(item), "@"), prevPrim) {
			continue
		}
		add(item)
	}
	return out
}

func extractBotUsernames(primary string, active []string) (canonical string, all []string) {
	seen := make(map[string]struct{}, 1+len(active))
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
	for _, item := range active {
		add(item)
	}
	if len(all) > 0 {
		canonical = all[0]
	}
	return canonical, all
}

func buildPinnedSummaryFromBotMessage(pm *botapi.Message, chatIsForum bool) contract.PinnedMessageSummary {
	if pm == nil {
		return contract.PinnedMessageSummary{}
	}
	subsessionID := ""
	if pm.MessageThreadID > 1 && (chatIsForum || pm.Chat.IsForum || pm.IsTopicMessage) {
		if sub, err := tgid.FormatTopicSubsessionID(int(pm.MessageThreadID)); err == nil {
			subsessionID = sub
		}
	}
	var senderName, senderUsername string
	switch {
	case pm.From != nil:
		senderName = pm.From.DisplayName()
		senderUsername = pm.From.Username
	case pm.SenderChat != nil:
		senderName = mapper.ChatTitle(*pm.SenderChat)
		senderUsername = pm.SenderChat.Username
	case pm.Chat.Type == contract.ChatTypeChannel:
		senderName = mapper.ChatTitle(pm.Chat)
		senderUsername = pm.Chat.Username
	}
	mediaType := ""
	switch {
	case len(pm.Photo) > 0:
		mediaType = model.MessageTypeImage
	case pm.Video != nil || pm.Animation != nil || pm.VideoNote != nil:
		mediaType = model.MessageTypeVideo
	case pm.Voice != nil:
		mediaType = model.MessageTypeVoice
	case pm.Document != nil || pm.Audio != nil:
		mediaType = model.MessageTypeFile
	case pm.Sticker != nil:
		mediaType = model.MessageTypeSticker
	case pm.Location != nil || pm.Venue != nil:
		mediaType = model.MessageTypeLocation
	case pm.Contact != nil:
		mediaType = model.MessageTypeContact
	}
	text := strings.TrimSpace(pm.Text)
	if text == "" {
		text = strings.TrimSpace(pm.Caption)
	}
	if text == "" && pm.Poll != nil {
		text = "[Poll] " + pm.Poll.Question
	}
	if text == "" && pm.Sticker != nil && pm.Sticker.Emoji != "" {
		text = pm.Sticker.Emoji
	}
	snippet := truncateSnippet(text, 160)
	var ts string
	if pm.Date > 0 {
		ts = time.Unix(pm.Date, 0).UTC().Format(time.RFC3339)
	}
	return contract.PinnedMessageSummary{
		MessageID:      strconv.FormatInt(pm.MessageID, 10),
		SubsessionID:   subsessionID,
		SenderName:     senderName,
		SenderUsername: senderUsername,
		MediaType:      mediaType,
		Snippet:        snippet,
		Time:           ts,
	}
}

func isBotAdminListPermissionError(err error) bool {
	if err == nil {
		return false
	}
	kind := botapi.KindOf(err)
	if kind == botapi.ErrKindForbidden {
		return true
	}
	if kind == botapi.ErrKindBadRequest {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "chat_admin_required") ||
			strings.Contains(lower, "not enough rights") ||
			strings.Contains(lower, "administrator") ||
			strings.Contains(lower, "inaccessible") ||
			strings.Contains(lower, "permission") ||
			strings.Contains(lower, "forbidden") {
			return true
		}
	}
	return false
}

func isFatalBotAPIError(err error) bool {
	switch botapi.KindOf(err) {
	case botapi.ErrKindAuthExpired, botapi.ErrKindWebhookConflict, botapi.ErrKindFloodWait:
		return true
	default:
		return false
	}
}

func (b *BotService) handlePeerProfile(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		PeerID          string `json:"peerID"`
		SourceSessionID string `json:"sourceSessionID,omitempty"`
		SourceMessageID string `json:"sourceMessageID,omitempty"`
		Refresh         bool   `json:"refresh,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.profile arguments.")
	}
	peer, err := tgid.ParseSessionID(req.PeerID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid peerID.")
	}
	peerID := peer.SessionID()
	now := b.now()
	selfID := b.selfUserID()

	// Offline / degraded -> graceful local SQLite fallback with scope="bot_limited".
	if !b.isUpstreamOnline() {
		prof, ok, lErr := buildLocalPeerProfile(ctx, b.store, selfID, peer, now, "bot_limited", nil, nil)
		if lErr != nil {
			return errors.ErrInternal.Wrap(lErr, "Failed to read local peer profile.")
		}
		if !ok {
			return errors.ErrNotFound.New("Peer not found.")
		}
		return call.JSON(prof)
	}

	// 60s per-peer in-memory cache (bypassed when refresh=true).
	if !req.Refresh {
		b.profileCacheMu.RLock()
		cached, hit := b.profileCache[peerID]
		b.profileCacheMu.RUnlock()
		if hit && now.Sub(cached.fetchedAt) < inspectorCacheTTL {
			prof := cached.profile
			if prof.MuteUntil > 0 {
				prof.Muted = prof.MuteUntil > now.Unix()
			}
			return call.JSON(prof)
		}
	}

	// Capture per-session generation BEFORE calling getChat so in-flight message.pin / session.leave / my_chat_member
	// mutations can never be clobbered by a stale getChat response (M2).
	genBefore := b.peerStateGeneration(peerID)

	client := b.getClient()
	chatID := int64(peer.TDLibID)

	var info *botapi.ChatFullInfo
	fetchErr := b.doInteractive(ctx, func() error {
		var cErr error
		info, cErr = client.GetChat(ctx, chatID)
		return cErr
	})
	if fetchErr != nil {
		if !isFatalBotAPIError(fetchErr) {
			if prof, ok, lErr := buildLocalPeerProfile(ctx, b.store, selfID, peer, now, "bot_limited", nil, nil); lErr == nil && ok {
				return call.JSON(prof)
			}
		}
		return b.failBotCall(call, fetchErr, nil)
	}

	var memberCount int
	if peer.Kind == tgid.KindChat || peer.Kind == tgid.KindChannel {
		var cnt int
		cntErr := b.doInteractive(ctx, func() error {
			var cErr error
			cnt, cErr = client.GetChatMemberCount(ctx, chatID)
			return cErr
		})
		if cntErr != nil {
			// M7: Never swallow interactive 429 flood_wait or fatal auth/webhook errors from getChatMemberCount.
			if isFatalBotAPIError(cntErr) {
				return b.failBotCall(call, cntErr, nil)
			}
		} else if cnt > 0 {
			memberCount = cnt
		}
	}

	canonicalUsername, allUsernames := extractBotUsernames(info.Username, info.ActiveUsernames)
	var mappedPinned *contract.PinnedMessageSummary
	var fetchedGeneralPinnedMsgID int64
	hasGeneralPinnedUpdate := true
	if info.PinnedMessage != nil && info.PinnedMessage.MessageID > 0 {
		s := buildPinnedSummaryFromBotMessage(info.PinnedMessage, info.IsForum)
		mappedPinned = &s
		if s.SubsessionID == "" {
			fetchedGeneralPinnedMsgID = info.PinnedMessage.MessageID
		} else {
			// M4: Topic pin belongs to s.SubsessionID; do NOT overwrite General's conversations.pinned_msg_id.
			hasGeneralPinnedUpdate = false
		}
	}

	var linkedSessionID string
	if info.LinkedChatID != 0 {
		if lp, lErr := tgid.FromTDLib(constant.TDLibPeerID(info.LinkedChatID)); lErr == nil {
			linkedSessionID = lp.SessionID()
		}
	}

	nowMS := now.UnixMilli()
	var (
		storedUser         store.UserRecord
		hasStoredUser      bool
		storedConv         store.ConversationRecord
		hasStoredConv      bool
		pendingDeltas      []model.SyncDelta
		pinFresh           bool
		leaveFresh         bool
		canPinChanged      bool
		memberCountChanged bool
	)

	b.dirDeltaMu.Lock()
	genNow := b.peerStateGeneration(peerID)
	leaveFresh = genNow.leave == genBefore.leave
	pinFresh = genNow.pin == genBefore.pin && leaveFresh

	// M2: If leaveGen advanced while getChat was in flight (e.g. session.leave or my_chat_member),
	// this getChat response is strictly stale: do NOT write SQLite, do NOT emit rollback sync.delta,
	// and do NOT cache it; return the authoritative current local profile instead.
	if !leaveFresh {
		b.dirDeltaMu.Unlock()
		if prof, ok, lErr := buildLocalPeerProfile(ctx, b.store, selfID, peer, now, "bot_limited", nil, nil); lErr == nil && ok {
			if prof.PinnedMessage == nil {
				if kp := b.getKnownPinned(peerID); kp != nil {
					prof.PinnedMessage = kp
				}
			}
			return call.JSON(prof)
		}
		return errors.ErrNotFound.New("Peer state changed while refreshing.")
	}

	txErr := b.store.WithTx(ctx, func(txCtx context.Context) error {
		switch peer.Kind {
		case tgid.KindUser:
			_, existed, gErr := b.store.GetUser(txCtx, peerID)
			if gErr != nil {
				return gErr
			}
			var seqChanged bool
			if !existed {
				toInsert := store.UserRecord{
					UserID:          peerID,
					IsBot:           selfID > 0 && peer.PlainID == selfID,
					Username:        canonicalUsername,
					Usernames:       allUsernames,
					FirstName:       info.FirstName,
					LastName:        info.LastName,
					Bio:             info.Bio,
					ProfileSyncedAt: nowMS,
					UpdatedAt:       nowMS,
				}
				seqChanged, err = b.store.UpsertUser(txCtx, toInsert)
			} else {
				patch := store.UserProfilePatch{
					UserID:          peerID,
					ProfileSyncedAt: &nowMS,
					UpdatedAt:       nowMS,
				}
				if canonicalUsername != "" {
					v := canonicalUsername
					patch.Username = &v
				}
				if len(allUsernames) > 0 {
					v := slices.Clone(allUsernames)
					patch.Usernames = &v
				}
				if info.FirstName != "" {
					v := info.FirstName
					patch.FirstName = &v
				}
				if info.LastName != "" {
					v := info.LastName
					patch.LastName = &v
				}
				if info.Bio != "" {
					v := info.Bio
					patch.Bio = &v
				}
				seqChanged, err = b.store.UpdateUserProfile(txCtx, patch)
			}
			if err != nil {
				return err
			}
			storedUser, hasStoredUser, err = b.store.GetUser(txCtx, peerID)
			if err != nil {
				return err
			}
			if seqChanged {
				seq, sErr := b.store.DirectorySeq(txCtx)
				if sErr != nil {
					return sErr
				}
				d, dErr := b.buildUserSyncDelta(txCtx, seq, storedUser)
				if dErr != nil {
					return dErr
				}
				pendingDeltas = append(pendingDeltas, d)
			}

			if dm, dmOK, dmErr := b.store.GetConversation(txCtx, peerID); dmErr != nil {
				return dmErr
			} else if dmOK {
				dmPatch := store.ConversationProfilePatch{
					SessionID:       peerID,
					ProfileSyncedAt: &nowMS,
					UpdatedAt:       nowMS,
				}
				if canonicalUsername != "" {
					v := canonicalUsername
					dmPatch.Username = &v
				}
				if len(allUsernames) > 0 {
					v := slices.Clone(allUsernames)
					dmPatch.Usernames = &v
				}
				if pinFresh && hasGeneralPinnedUpdate {
					pid := fetchedGeneralPinnedMsgID
					dmPatch.PinnedMsgID = &pid
				}
				dmSeqChanged, upErr := b.store.UpdateConversationProfile(txCtx, dmPatch)
				if upErr != nil {
					return upErr
				}
				storedConv, hasStoredConv, _ = b.store.GetConversation(txCtx, peerID)
				if !hasStoredConv {
					storedConv = dm
					hasStoredConv = true
				}
				if dmSeqChanged {
					seq, sErr := b.store.DirectorySeq(txCtx)
					if sErr != nil {
						return sErr
					}
					d, dErr := b.buildConversationSyncDelta(txCtx, seq, dm, true, storedConv)
					if dErr != nil {
						return dErr
					}
					pendingDeltas = append(pendingDeltas, d)
				}
			}

		case tgid.KindChat, tgid.KindChannel:
			prevConv, existed, gErr := b.store.GetConversation(txCtx, peerID)
			if gErr != nil {
				return gErr
			}
			chatType := info.Type
			switch chatType {
			case contract.ChatTypeGroup, contract.ChatTypeSupergroup, contract.ChatTypeChannel:
			default:
				if peer.Kind == tgid.KindChat {
					chatType = contract.ChatTypeGroup
				} else {
					chatType = contract.ChatTypeSupergroup
				}
			}
			title := mapper.ChatTitle(botapi.Chat{
				ID:        info.ID,
				Type:      info.Type,
				Title:     info.Title,
				Username:  canonicalUsername,
				FirstName: info.FirstName,
				LastName:  info.LastName,
				IsForum:   info.IsForum,
			})
			// M3: Never OR old can_pin_messages with new permissions. Prefer authoritative admin right
			// observed via getChatAdministrators / my_chat_member; otherwise use ChatFullInfo.Permissions.
			var canPin bool
			if knownAdminPin, hasAdminPin := b.getBotAdminPinRight(peerID); hasAdminPin {
				canPin = knownAdminPin
			} else if chatType == contract.ChatTypeChannel {
				canPin = existed && prevConv.CanPinMessages
			} else if info.Permissions != nil {
				canPin = info.Permissions.CanPinMessages
			} else if existed {
				canPin = prevConv.CanPinMessages
			}
			var canDelete bool
			if knownAdminDel, hasAdminDel := b.getBotAdminDeleteRight(peerID); hasAdminDel {
				canDelete = knownAdminDel
			} else if existed {
				canDelete = prevConv.CanDeleteMessages
			}

			var seqChanged bool
			if !existed {
				toInsert := store.ConversationRecord{
					SessionID:                 peerID,
					ChatType:                  chatType,
					TGID:                      peer.PlainID,
					Title:                     title,
					Username:                  canonicalUsername,
					Usernames:                 allUsernames,
					Membership:                contract.MembershipPreview,
					Description:               info.Description,
					MemberCount:               memberCount,
					CanPost:                   info.Permissions != nil && info.Permissions.CanSendMessages,
					CanPinMessages:            canPin,
					CanDeleteMessages:         canDelete,
					IsForum:                   info.IsForum,
					LinkedDiscussionSessionID: linkedSessionID,
					InviteLink:                info.InviteLink,
					HistoryExhausted:          true,
					ProfileSyncedAt:           nowMS,
					UpdatedAt:                 nowMS,
				}
				if pinFresh && hasGeneralPinnedUpdate {
					toInsert.PinnedMsgID = fetchedGeneralPinnedMsgID
				}
				seqChanged, err = b.store.UpsertConversation(txCtx, toInsert)
				if err != nil {
					return err
				}
			} else {
				// CRITICAL: NEVER set patch.Membership so existing joined/left/preview is strictly preserved.
				patch := store.ConversationProfilePatch{
					SessionID:       peerID,
					ProfileSyncedAt: &nowMS,
					UpdatedAt:       nowMS,
				}
				if title != "" {
					v := title
					patch.Title = &v
				}
				if canonicalUsername != "" {
					v := canonicalUsername
					patch.Username = &v
				}
				if len(allUsernames) > 0 {
					v := slices.Clone(allUsernames)
					patch.Usernames = &v
				}
				if info.Description != "" {
					v := info.Description
					patch.Description = &v
				}
				if info.InviteLink != "" {
					v := info.InviteLink
					patch.InviteLink = &v
				}
				if memberCount > 0 {
					v := memberCount
					patch.MemberCount = &v
				}
				isForum := info.IsForum
				patch.IsForum = &isForum
				if linkedSessionID != "" {
					v := linkedSessionID
					patch.LinkedDiscussionSessionID = &v
				}
				if prevConv.CanPinMessages != canPin {
					cp := canPin
					patch.CanPinMessages = &cp
					canPinChanged = true
				}
				if prevConv.CanDeleteMessages != canDelete {
					cd := canDelete
					patch.CanDeleteMessages = &cd
					canPinChanged = true
				}
				if pinFresh && hasGeneralPinnedUpdate {
					pid := fetchedGeneralPinnedMsgID
					patch.PinnedMsgID = &pid
				}
				seqChanged, err = b.store.UpdateConversationProfile(txCtx, patch)
				if err != nil {
					return err
				}
			}

			storedConv, hasStoredConv, err = b.store.GetConversation(txCtx, peerID)
			if err != nil {
				return err
			}
			if existed && hasStoredConv && prevConv.MemberCount != storedConv.MemberCount && storedConv.Membership == contract.MembershipJoined {
				memberCountChanged = true
			}
			if seqChanged {
				seq, sErr := b.store.DirectorySeq(txCtx)
				if sErr != nil {
					return sErr
				}
				d, dErr := b.buildConversationSyncDelta(txCtx, seq, prevConv, existed, storedConv)
				if dErr != nil {
					return dErr
				}
				pendingDeltas = append(pendingDeltas, d)
			}
		}
		return nil
	})
	if txErr == nil {
		if len(pendingDeltas) > 0 {
			b.enqueueSyncDeltas(pendingDeltas)
		}
		if pinFresh {
			b.setKnownPinned(peerID, mappedPinned)
		}
	}
	b.dirDeltaMu.Unlock()
	if txErr != nil {
		return errors.ErrInternal.Wrap(txErr, "Failed to persist bot peer profile.")
	}
	if canPinChanged || memberCountChanged {
		b.emitSessionStateUpdated(ctx, peerID, "", []string{"profile"})
	}

	prof := contract.PeerProfile{
		PeerID: peerID,
		Scope:  "bot_limited",
	}
	switch peer.Kind {
	case tgid.KindUser:
		isBot := storedUser.IsBot || (hasStoredConv && storedConv.ChatType == contract.ChatTypeBot) || (selfID > 0 && peer.PlainID == selfID)
		prof.PeerKind = "user"
		if isBot {
			prof.PeerKind = "bot"
		}
		if hasStoredUser {
			prof.Title = mapper.UserDisplayName(storedUser)
			prof.Username = storedUser.Username
			prof.Usernames = storedUser.Usernames
			prof.AvatarURL = storedUser.AvatarFileID
			prof.Bio = storedUser.Bio
			prof.Phone = storedUser.Phone
			prof.IsContact = storedUser.IsContact
			prof.IsMutualContact = storedUser.IsMutualContact
			prof.IsDeleted = storedUser.IsDeleted
			prof.IsBlocked = storedUser.IsBlocked
		} else {
			prof.Title = mapper.ChatTitle(botapi.Chat{
				ID:        info.ID,
				Type:      info.Type,
				FirstName: info.FirstName,
				LastName:  info.LastName,
				Username:  canonicalUsername,
			})
			prof.Username = canonicalUsername
			prof.Usernames = allUsernames
			prof.Bio = info.Bio
		}
		prof.IsSelf = selfID > 0 && peer.PlainID == selfID
		prof.CanPinMessages = true
		if hasStoredConv {
			prof.HasDirectSession = storedConv.Membership == contract.MembershipJoined
			prof.Membership = storedConv.Membership
			prof.Muted = storedConv.EffectiveMuted(now)
			prof.MuteUntil = storedConv.MuteUntil
		}
		if !pinFresh && hasStoredConv {
			if storedConv.PinnedMsgID > 0 {
				prof.PinnedMessage = lookupLocalPinnedSummary(ctx, b.store, peerID, storedConv.PinnedMsgID)
			}
		} else if mappedPinned != nil {
			prof.PinnedMessage = clonePinnedSummary(mappedPinned)
		}
		if isBot {
			var cmds []contract.BotCommand
			if selfID > 0 && peer.PlainID == selfID {
				b.mu.RLock()
				cmds = slices.Clone(b.botCommands)
				if b.selfUser != nil {
					privacy := "commands_only"
					if b.selfUser.CanReadAllGroupMessages {
						privacy = "all_group_messages"
					}
					prof.BotInfo = &contract.BotProfileInfo{
						Description:   prof.Bio,
						PrivacyMode:   privacy,
						CanJoinGroups: b.selfUser.CanJoinGroups,
						Commands:      cmds,
					}
				}
				b.mu.RUnlock()
			}
			if prof.BotInfo == nil {
				prof.BotInfo = buildLocalBotProfileInfo(storedUser, cmds)
			}
		}

	case tgid.KindChat, tgid.KindChannel:
		chatType := storedConv.ChatType
		if chatType == "" {
			chatType = info.Type
		}
		if chatType == "" {
			if peer.Kind == tgid.KindChat {
				chatType = contract.ChatTypeGroup
			} else {
				chatType = contract.ChatTypeSupergroup
			}
		}
		prof.PeerKind = chatType
		if hasStoredConv {
			prof.Title = storedConv.Title
			prof.Username = storedConv.Username
			prof.Usernames = storedConv.Usernames
			prof.AvatarURL = storedConv.AvatarFileID
			prof.Bio = storedConv.Description
			prof.Membership = storedConv.Membership
			prof.Muted = storedConv.EffectiveMuted(now)
			prof.MuteUntil = storedConv.MuteUntil
			prof.MemberCount = storedConv.MemberCount
			prof.CanPost = storedConv.CanPost
			prof.CanPinMessages = storedConv.CanPinMessages
			prof.CanDeleteMessages = storedConv.CanDeleteMessages
			prof.IsForum = storedConv.IsForum
			prof.InviteLink = storedConv.InviteLink
			prof.LinkedDiscussionSessionID = storedConv.LinkedDiscussionSessionID
		} else {
			prof.Title = mapper.ChatTitle(botapi.Chat{
				ID:       info.ID,
				Type:     info.Type,
				Title:    info.Title,
				Username: canonicalUsername,
				IsForum:  info.IsForum,
			})
			prof.Username = canonicalUsername
			prof.Usernames = allUsernames
			prof.Bio = info.Description
			prof.Membership = contract.MembershipPreview
			prof.MemberCount = memberCount
			prof.CanPost = info.Permissions != nil && info.Permissions.CanSendMessages
			prof.CanPinMessages = info.Permissions != nil && info.Permissions.CanPinMessages
			prof.IsForum = info.IsForum
			prof.InviteLink = info.InviteLink
			prof.LinkedDiscussionSessionID = linkedSessionID
		}
		if prof.Title == "" {
			prof.Title = peerID
		}
		if memberCount > 0 {
			prof.MemberCount = memberCount
		}
		prof.CanViewMembers = true
		if info.Permissions != nil && info.Permissions.CanInviteUsers {
			prof.CanInviteUsers = true
		}
		if prof.LinkedDiscussionSessionID != "" {
			if linkedConv, ok, _ := b.store.GetConversation(ctx, prof.LinkedDiscussionSessionID); ok {
				prof.LinkedDiscussionTitle = linkedConv.Title
				prof.LinkedDiscussionUsername = linkedConv.Username
			}
		}
		if !pinFresh && hasStoredConv {
			if storedConv.PinnedMsgID > 0 {
				prof.PinnedMessage = lookupLocalPinnedSummary(ctx, b.store, peerID, storedConv.PinnedMsgID)
			}
		} else if mappedPinned != nil {
			prof.PinnedMessage = clonePinnedSummary(mappedPinned)
		}
	}

	// Populate both profileCache and pinnedCache ONLY if NO pin/leave generation advanced mid-flight.
	b.pinnedCacheMu.Lock()
	if b.peerStateGenerationLocked(peerID) == genBefore {
		b.pinnedCache[peerID] = botPinnedCacheEntry{
			pinned:    clonePinnedSummary(mappedPinned),
			fetchedAt: now,
		}
		b.profileCacheMu.Lock()
		b.profileCache[peerID] = botProfileCacheEntry{
			profile:   prof,
			fetchedAt: now,
		}
		b.profileCacheMu.Unlock()
	}
	b.pinnedCacheMu.Unlock()

	return call.JSON(prof)
}

func (b *BotService) handleGroupMembers(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID string `json:"sessionID"`
		Filter    string `json:"filter,omitempty"`
		Query     string `json:"query,omitempty"`
		Offset    int    `json:"offset,omitempty"`
		Limit     int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid group.members arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil || (peer.Kind != tgid.KindChat && peer.Kind != tgid.KindChannel) {
		return errors.ErrInvalidArgument.New("group.members requires a valid group, supergroup, or channel sessionID.")
	}
	filter := req.Filter
	if filter == "" {
		filter = "recent"
	}
	switch filter {
	case "recent", "admins", "bots", "search":
	default:
		return errors.ErrInvalidArgument.New("filter must be one of recent, admins, bots, search.")
	}
	if req.Offset < 0 {
		return errors.ErrInvalidArgument.New("offset must be >= 0.")
	}
	limit := req.Limit
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return errors.ErrInvalidArgument.New("limit must be between 1 and 200.")
	}

	sessionID := peer.SessionID()
	botID := b.selfUserID()

	// Offline fallback serves local admins from SQLite with scope="admins_only".
	if !b.isUpstreamOnline() {
		resp, lErr := buildLocalGroupMembersPage(ctx, b.store, botID, sessionID, filter, req.Query, req.Offset, limit, nil, "admins_only")
		if lErr != nil {
			return lErr
		}
		return call.JSON(resp)
	}

	// Capture per-session membership generation BEFORE calling getChatAdministrators & getChatMemberCount
	// so a concurrent my_chat_member demotion / session.leave is NEVER overwritten by stale admin rights (R2 M3).
	genBefore := b.peerStateGeneration(sessionID)

	client := b.getClient()
	chatID := int64(peer.TDLibID)

	var admins []botapi.ChatMember
	adminErr := b.doInteractive(ctx, func() error {
		var cErr error
		admins, cErr = client.GetChatAdministrators(ctx, chatID)
		return cErr
	})

	if adminErr != nil {
		if isBotAdminListPermissionError(adminErr) {
			var memberCount int
			countErr := b.doInteractive(ctx, func() error {
				var cErr error
				memberCount, cErr = client.GetChatMemberCount(ctx, chatID)
				return cErr
			})
			if countErr != nil {
				// M7: Propagate 429 flood_wait / fatal errors from getChatMemberCount.
				if isFatalBotAPIError(countErr) {
					return b.failBotCall(call, countErr, nil)
				}
				memberCount = 0
			}
			totalCount := memberCount
			if totalCount == 0 {
				if conv, ok, _ := b.store.GetConversation(ctx, sessionID); ok {
					totalCount = conv.MemberCount
				}
			}
			return call.JSON(GroupMembersResponse{
				Members:    []contract.GroupMemberItem{},
				TotalCount: totalCount,
				HasMore:    false,
				NextOffset: 0,
				Hidden:     true,
				Scope:      "admins_only",
			})
		}
		if !isFatalBotAPIError(adminErr) {
			if resp, lErr := buildLocalGroupMembersPage(ctx, b.store, botID, sessionID, filter, req.Query, req.Offset, limit, nil, "admins_only"); lErr == nil {
				return call.JSON(resp)
			}
		}
		return b.failBotCall(call, adminErr, nil)
	}

	var memberCount int
	countErr := b.doInteractive(ctx, func() error {
		var cErr error
		memberCount, cErr = client.GetChatMemberCount(ctx, chatID)
		return cErr
	})
	if countErr != nil {
		// M7: Never swallow interactive 429 flood_wait or fatal auth/webhook errors from getChatMemberCount.
		if isFatalBotAPIError(countErr) {
			return b.failBotCall(call, countErr, nil)
		}
		memberCount = 0
	}

	nowMS := b.now().UnixMilli()
	conv, convExists, _ := b.store.GetConversation(ctx, sessionID)
	chatType := conv.ChatType
	if chatType == "" {
		if peer.Kind == tgid.KindChat {
			chatType = contract.ChatTypeGroup
		} else {
			chatType = contract.ChatTypeSupergroup
		}
	}

	type adminUserInput struct {
		userID string
		user   botapi.User
	}
	var (
		botCanPin    bool
		botCanDelete bool
		adminUsers   = make([]adminUserInput, 0, len(admins))
		allItems     = make([]contract.GroupMemberItem, 0, len(admins))
	)
	for _, m := range admins {
		uidStr := strconv.FormatInt(m.User.ID, 10)
		role := "admin"
		if m.Status == "creator" {
			role = "owner"
		}
		var usernames []string
		if m.User.Username != "" {
			usernames = []string{m.User.Username}
		}
		adminUsers = append(adminUsers, adminUserInput{
			userID: uidStr,
			user:   m.User,
		})
		allItems = append(allItems, contract.GroupMemberItem{
			UserID:      uidStr,
			Name:        m.User.DisplayName(),
			Username:    m.User.Username,
			Usernames:   usernames,
			Role:        role,
			CustomTitle: m.CustomTitle,
			IsBot:       m.User.IsBot,
			IsSelf:      botID > 0 && m.User.ID == botID,
		})
		if botID > 0 && m.User.ID == botID {
			// M3: Broadcast channels require can_edit_messages (or creator); groups/supergroups require can_pin_messages (or creator).
			botCanPin = botAdminCanPinMessages(m, chatType)
			botCanDelete = botAdminCanDeleteMessages(m)
		}
	}

	// M5: Preserve existing multi-usernames, is_contact, bio, phone, etc. for already-stored admin users
	// by patching via UpdateUserProfile instead of clobbering with a single-username / IsContact=false UpsertUser.
	// M3 (R2): Only sync bot can_pin_messages when leaveGen has NOT advanced since before GetChatAdministrators.
	var (
		pendingDeltas []model.SyncDelta
		storedUsers   = make(map[string]store.UserRecord, len(adminUsers))
		canPinChanged bool
	)
	b.dirDeltaMu.Lock()
	leaveFresh := b.peerStateGeneration(sessionID).leave == genBefore.leave
	txErr := b.store.WithTx(ctx, func(txCtx context.Context) error {
		for _, in := range adminUsers {
			if in.userID == "" {
				continue
			}
			prev, existed, gErr := b.store.GetUser(txCtx, in.userID)
			if gErr != nil {
				return gErr
			}
			var seqChanged bool
			if !existed {
				var usernames []string
				if in.user.Username != "" {
					usernames = []string{in.user.Username}
				}
				seqChanged, err = b.store.UpsertUser(txCtx, store.UserRecord{
					UserID:    in.userID,
					IsBot:     in.user.IsBot,
					Username:  in.user.Username,
					Usernames: usernames,
					FirstName: in.user.FirstName,
					LastName:  in.user.LastName,
					UpdatedAt: nowMS,
				})
			} else {
				patch := store.UserProfilePatch{
					UserID:    in.userID,
					UpdatedAt: nowMS,
				}
				if in.user.FirstName != "" {
					fn := in.user.FirstName
					patch.FirstName = &fn
				}
				if in.user.LastName != "" || (in.user.FirstName != "" && prev.LastName != "" && in.user.LastName == "") {
					ln := in.user.LastName
					patch.LastName = &ln
				}
				if in.user.Username != "" {
					un := in.user.Username
					patch.Username = &un
					merged := mergeBotPrimaryUsername(in.user.Username, prev.Username, prev.Usernames)
					if len(merged) > 0 {
						patch.Usernames = &merged
					}
				}
				seqChanged, err = b.store.UpdateUserProfile(txCtx, patch)
			}
			if err != nil {
				return err
			}
			su, ok, sGErr := b.store.GetUser(txCtx, in.userID)
			if sGErr != nil {
				return sGErr
			}
			if ok {
				storedUsers[in.userID] = su
			}
			if seqChanged {
				seq, sErr := b.store.DirectorySeq(txCtx)
				if sErr != nil {
					return sErr
				}
				d, dErr := b.buildUserSyncDelta(txCtx, seq, storedUsers[in.userID])
				if dErr != nil {
					return dErr
				}
				pendingDeltas = append(pendingDeltas, d)
			}
		}

		// Record authoritative Bot pin/delete permissions ONLY if no newer my_chat_member / session.leave ran mid-flight (R2 M3).
		if leaveFresh && botID > 0 {
			curConv, ok, gErr := b.store.GetConversation(txCtx, sessionID)
			if gErr != nil {
				return gErr
			}
			if ok && (curConv.CanPinMessages != botCanPin || curConv.CanDeleteMessages != botCanDelete) {
				cp := botCanPin
				cd := botCanDelete
				// can_pin_messages and can_delete_messages are excluded from directoryProjection() -> ZERO directory_seq bump.
				if _, upErr := b.store.UpdateConversationProfile(txCtx, store.ConversationProfilePatch{
					SessionID:         sessionID,
					CanPinMessages:    &cp,
					CanDeleteMessages: &cd,
					UpdatedAt:         nowMS,
				}); upErr != nil {
					return upErr
				}
				canPinChanged = true
			}
		}
		return nil
	})
	if txErr == nil {
		if len(pendingDeltas) > 0 {
			b.enqueueSyncDeltas(pendingDeltas)
		}
		if leaveFresh && botID > 0 {
			b.setBotAdminPinRight(sessionID, botCanPin)
			b.setBotAdminDeleteRight(sessionID, botCanDelete)
		}
		if canPinChanged {
			b.invalidatePeerProfileCache(sessionID)
		}
	}
	b.dirDeltaMu.Unlock()
	if txErr != nil {
		return errors.ErrInternal.Wrap(txErr, "Failed to persist bot group administrators.")
	}
	// M3: Notify frontend immediately when can_pin_messages actually changed (zero events when unchanged).
	if canPinChanged {
		b.emitSessionStateUpdated(ctx, sessionID, "", []string{"profile"})
	}

	// Hydrate persisted avatars / full multi-usernames onto items and sort owners before admins.
	for i := range allItems {
		if su, ok := storedUsers[allItems[i].UserID]; ok {
			if su.AvatarFileID != "" {
				allItems[i].AvatarURL = su.AvatarFileID
			}
			if len(su.Usernames) > 0 {
				allItems[i].Usernames = slices.Clone(su.Usernames)
			}
		}
	}
	slices.SortStableFunc(allItems, func(a, c contract.GroupMemberItem) int {
		if a.Role == c.Role {
			return 0
		}
		if a.Role == "owner" {
			return -1
		}
		if c.Role == "owner" {
			return 1
		}
		return 0
	})

	qLower := strings.ToLower(strings.TrimSpace(req.Query))
	filtered := make([]contract.GroupMemberItem, 0, len(allItems))
	for _, item := range allItems {
		switch filter {
		case "recent", "admins":
			// All returned items are administrators/creator.
		case "bots":
			if !item.IsBot {
				continue
			}
		case "search":
			if qLower != "" && !matchesLocalMemberQuery(item, qLower) {
				continue
			}
		}
		filtered = append(filtered, item)
	}

	totalCount := len(filtered)
	if filter == "recent" {
		if memberCount > totalCount {
			totalCount = memberCount
		} else if memberCount == 0 && convExists && conv.MemberCount > totalCount {
			totalCount = conv.MemberCount
		}
	}

	if req.Offset >= len(filtered) {
		return call.JSON(GroupMembersResponse{
			Members:    []contract.GroupMemberItem{},
			TotalCount: totalCount,
			HasMore:    false,
			NextOffset: req.Offset,
			Scope:      "admins_only",
		})
	}
	end := min(req.Offset+limit, len(filtered))
	return call.JSON(GroupMembersResponse{
		Members:    filtered[req.Offset:end],
		TotalCount: totalCount,
		HasMore:    end < len(filtered),
		NextOffset: end,
		Scope:      "admins_only",
	})
}

func (b *BotService) handleMessagePinned(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID    string `json:"sessionID"`
		SubsessionID string `json:"subsessionID,omitempty"`
		Limit        int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.pinned arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	if req.SubsessionID != "" {
		if _, _, tErr := tgid.ParseTopicSubsessionID(req.SubsessionID); tErr != nil {
			return errors.ErrInvalidArgument.New("Invalid subsessionID.")
		}
	}
	limit := req.Limit
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > 50 {
		return errors.ErrInvalidArgument.New("limit must be between 1 and 50.")
	}

	sid := peer.SessionID()
	now := b.now()

	if !b.isUpstreamOnline() {
		resp, lErr := b.buildBotLocalPinnedMessages(ctx, sid, req.SubsessionID, limit)
		if lErr != nil {
			return lErr
		}
		return call.JSON(resp)
	}

	// Reuse 60s pinnedCache (also warmed by peer.profile, invalidated by message.pin / session.leave / my_chat_member).
	b.pinnedCacheMu.RLock()
	genBefore := b.peerGen[sid]
	cached, hit := b.pinnedCache[sid]
	b.pinnedCacheMu.RUnlock()
	if hit && now.Sub(cached.fetchedAt) < inspectorCacheTTL {
		if cached.pinned != nil && cached.pinned.SubsessionID == req.SubsessionID {
			return call.JSON(PinnedMessagesResponse{
				Items:      []contract.PinnedMessageSummary{*cached.pinned},
				TotalCount: 1,
			})
		}
		return call.JSON(PinnedMessagesResponse{
			Items:      []contract.PinnedMessageSummary{},
			TotalCount: 0,
		})
	}

	var info *botapi.ChatFullInfo
	fetchErr := b.doInteractive(ctx, func() error {
		var cErr error
		info, cErr = b.getClient().GetChat(ctx, int64(peer.TDLibID))
		return cErr
	})
	if fetchErr != nil {
		if !isFatalBotAPIError(fetchErr) {
			if resp, lErr := b.buildBotLocalPinnedMessages(ctx, sid, req.SubsessionID, limit); lErr == nil {
				return call.JSON(resp)
			}
		}
		return b.failBotCall(call, fetchErr, nil)
	}

	var pinnedSummary *contract.PinnedMessageSummary
	var generalPinnedMsgID int64
	hasGeneralPinnedUpdate := true
	if info.PinnedMessage != nil && info.PinnedMessage.MessageID > 0 {
		s := buildPinnedSummaryFromBotMessage(info.PinnedMessage, info.IsForum)
		pinnedSummary = &s
		if s.SubsessionID == "" {
			generalPinnedMsgID = info.PinnedMessage.MessageID
		} else {
			// M4: Never persist a forum topic pin ID into General's conversations.pinned_msg_id.
			hasGeneralPinnedUpdate = false
		}
	}

	// M2: Guard against BOTH mid-flight message.pin AND session.leave / my_chat_member:
	// never let a stale getChat overwrite SQLite or populate pinnedCache / knownPinned.
	b.dirDeltaMu.Lock()
	fresh := b.peerStateGeneration(sid) == genBefore
	if fresh {
		if hasGeneralPinnedUpdate {
			if conv, ok, gErr := b.store.GetConversation(ctx, sid); gErr == nil && ok && conv.PinnedMsgID != generalPinnedMsgID {
				pid := generalPinnedMsgID
				// pinned_msg_id is excluded from directoryProjection() -> ZERO directory_seq bump.
				_, _ = b.store.UpdateConversationProfile(ctx, store.ConversationProfilePatch{
					SessionID:   sid,
					PinnedMsgID: &pid,
					UpdatedAt:   now.UnixMilli(),
				})
			}
		}
		b.pinnedCacheMu.Lock()
		if b.peerGen[sid] == genBefore {
			b.pinnedCache[sid] = botPinnedCacheEntry{
				pinned:    clonePinnedSummary(pinnedSummary),
				fetchedAt: now,
			}
			if pinnedSummary != nil {
				b.knownPinned[sid] = clonePinnedSummary(pinnedSummary)
			} else {
				delete(b.knownPinned, sid)
			}
		}
		b.pinnedCacheMu.Unlock()
	}
	b.dirDeltaMu.Unlock()

	if !fresh {
		resp, lErr := b.buildBotLocalPinnedMessages(ctx, sid, req.SubsessionID, limit)
		if lErr != nil {
			return lErr
		}
		return call.JSON(resp)
	}

	// Strict General ("") vs forum topic ("topic:<id>") isolation.
	if pinnedSummary != nil && pinnedSummary.SubsessionID == req.SubsessionID {
		return call.JSON(PinnedMessagesResponse{
			Items:      []contract.PinnedMessageSummary{*pinnedSummary},
			TotalCount: 1,
		})
	}
	return call.JSON(PinnedMessagesResponse{
		Items:      []contract.PinnedMessageSummary{},
		TotalCount: 0,
	})
}

// --- Shared Local Fallbacks (User Offline + Bot Local) ---

func buildLocalBotProfileInfo(u store.UserRecord, cmds []contract.BotCommand) *contract.BotProfileInfo {
	privacyMode := "unknown"
	if u.BotChatHistory {
		privacyMode = "all_group_messages"
	} else if u.ProfileSyncedAt > 0 {
		privacyMode = "commands_only"
	}
	return &contract.BotProfileInfo{
		PrivacyMode:   privacyMode,
		CanJoinGroups: !u.BotNoChats,
		Commands:      cmds,
	}
}

func buildLocalPeerProfile(
	ctx context.Context,
	st *store.Store,
	selfID int64,
	peer tgid.Peer,
	now time.Time,
	scope string,
	presenceFn func(uid string, isBot bool) *contract.UserPresence,
	botCmdsFn func(ctx context.Context, conv store.ConversationRecord) []contract.BotCommand,
) (contract.PeerProfile, bool, error) {
	peerID := peer.SessionID()
	switch peer.Kind {
	case tgid.KindUser:
		usr, hasUser, err := st.GetUser(ctx, peerID)
		if err != nil {
			return contract.PeerProfile{}, false, err
		}
		conv, hasConv, err := st.GetConversation(ctx, peerID)
		if err != nil {
			return contract.PeerProfile{}, false, err
		}
		if !hasUser && !hasConv {
			return contract.PeerProfile{}, false, nil
		}
		isBot := usr.IsBot || (hasConv && conv.ChatType == contract.ChatTypeBot)
		peerKind := "user"
		if isBot {
			peerKind = "bot"
		}
		title := peerID
		if hasUser {
			title = mapper.UserDisplayName(usr)
		} else if conv.Title != "" {
			title = conv.Title
		}
		username := usr.Username
		usernames := usr.Usernames
		avatarURL := usr.AvatarFileID
		if username == "" && hasConv {
			username = conv.Username
		}
		if len(usernames) == 0 && hasConv {
			usernames = conv.Usernames
		}
		if avatarURL == "" && hasConv {
			avatarURL = conv.AvatarFileID
		}
		prof := contract.PeerProfile{
			PeerID:          peerID,
			PeerKind:        peerKind,
			Title:           title,
			Username:        username,
			Usernames:       usernames,
			AvatarURL:       avatarURL,
			Bio:             usr.Bio,
			Phone:           usr.Phone,
			IsSelf:          selfID > 0 && peer.PlainID == selfID,
			IsContact:       usr.IsContact,
			IsMutualContact: usr.IsMutualContact,
			IsDeleted:       usr.IsDeleted,
			IsBlocked:       usr.IsBlocked,
			CanPinMessages:  true,
			Scope:           scope,
		}
		if hasConv {
			prof.HasDirectSession = conv.Membership == contract.MembershipJoined
			prof.Membership = conv.Membership
			prof.Muted = conv.EffectiveMuted(now)
			prof.MuteUntil = conv.MuteUntil
			if conv.PinnedMsgID > 0 {
				prof.PinnedMessage = lookupLocalPinnedSummary(ctx, st, peerID, conv.PinnedMsgID)
			}
		}
		if presenceFn != nil {
			prof.Presence = presenceFn(peerID, isBot)
		}
		if isBot {
			var cmds []contract.BotCommand
			if botCmdsFn != nil && hasConv {
				cmds = botCmdsFn(ctx, conv)
			}
			prof.BotInfo = buildLocalBotProfileInfo(usr, cmds)
		}
		return prof, true, nil

	case tgid.KindChat, tgid.KindChannel:
		conv, hasConv, err := st.GetConversation(ctx, peerID)
		if err != nil {
			return contract.PeerProfile{}, false, err
		}
		if !hasConv {
			return contract.PeerProfile{}, false, nil
		}
		prof := contract.PeerProfile{
			PeerID:                    peerID,
			PeerKind:                  conv.ChatType,
			Title:                     conv.Title,
			Username:                  conv.Username,
			Usernames:                 conv.Usernames,
			AvatarURL:                 conv.AvatarFileID,
			Bio:                       conv.Description,
			Membership:                conv.Membership,
			Muted:                     conv.EffectiveMuted(now),
			MuteUntil:                 conv.MuteUntil,
			MemberCount:               conv.MemberCount,
			OnlineCount:               conv.OnlineCount,
			CanViewMembers:            scope == "bot_limited",
			CanPost:                   conv.CanPost,
			CanPinMessages:            conv.CanPinMessages,
			CanDeleteMessages:         conv.CanDeleteMessages,
			IsForum:                   conv.IsForum,
			InviteLink:                conv.InviteLink,
			LinkedDiscussionSessionID: conv.LinkedDiscussionSessionID,
			BoostLevel:                conv.BoostLevel,
			Scope:                     scope,
		}
		if prof.Title == "" {
			prof.Title = peerID
		}
		if conv.LinkedDiscussionSessionID != "" {
			if linkedConv, ok, _ := st.GetConversation(ctx, conv.LinkedDiscussionSessionID); ok {
				prof.LinkedDiscussionTitle = linkedConv.Title
				prof.LinkedDiscussionUsername = linkedConv.Username
			}
		}
		if conv.PinnedMsgID > 0 {
			prof.PinnedMessage = lookupLocalPinnedSummary(ctx, st, peerID, conv.PinnedMsgID)
		}
		return prof, true, nil

	default:
		return contract.PeerProfile{}, false, nil
	}
}

func buildLocalGroupMembersPage(
	ctx context.Context,
	st *store.Store,
	selfID int64,
	sessionID, filter, query string,
	offset, limit int,
	presenceFn func(uid string, isBot bool) *contract.UserPresence,
	scope string,
) (GroupMembersResponse, error) {
	conv, ok, err := st.GetConversation(ctx, sessionID)
	if err != nil {
		return GroupMembersResponse{}, errors.ErrInternal.Wrap(err, "Failed to read conversation.")
	}
	if !ok {
		return GroupMembersResponse{}, errors.ErrNotFound.New("Session not found.")
	}
	storedMembers, err := st.ListGroupMembers(ctx, sessionID)
	if err != nil {
		return GroupMembersResponse{}, errors.ErrInternal.Wrap(err, "Failed to list local group members.")
	}
	uids := make([]string, 0, len(storedMembers))
	for _, m := range storedMembers {
		uids = append(uids, m.UserID)
	}
	usersByID, err := st.GetUsersByIDs(ctx, uids)
	if err != nil {
		return GroupMembersResponse{}, errors.ErrInternal.Wrap(err, "Failed to load group member users.")
	}

	selfStr := ""
	if selfID > 0 {
		selfStr = strconv.FormatInt(selfID, 10)
	}
	qLower := strings.ToLower(strings.TrimSpace(query))
	filtered := make([]contract.GroupMemberItem, 0, len(storedMembers))
	for _, m := range storedMembers {
		item := contract.GroupMemberItem{
			UserID:      m.UserID,
			Name:        m.UserID,
			Role:        m.Role,
			CustomTitle: m.CustomTitle,
			IsSelf:      selfStr != "" && m.UserID == selfStr,
		}
		if item.Role == "" {
			item.Role = "member"
		}
		if usr, hasUsr := usersByID[m.UserID]; hasUsr {
			item.Name = mapper.UserDisplayName(usr)
			item.Username = usr.Username
			item.Usernames = usr.Usernames
			item.AvatarURL = usr.AvatarFileID
			item.IsBot = usr.IsBot
		}
		if presenceFn != nil {
			item.Presence = presenceFn(item.UserID, item.IsBot)
		}
		if scope == "admins_only" && item.Role != "owner" && item.Role != "admin" {
			continue
		}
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
			if qLower != "" && !matchesLocalMemberQuery(item, qLower) {
				continue
			}
		}
		filtered = append(filtered, item)
	}

	totalCount := len(filtered)
	if scope == "admins_only" && filter == "recent" && conv.MemberCount > totalCount {
		totalCount = conv.MemberCount
	}
	if offset >= len(filtered) {
		return GroupMembersResponse{
			Members:    []contract.GroupMemberItem{},
			TotalCount: totalCount,
			HasMore:    false,
			NextOffset: offset,
			Scope:      scope,
		}, nil
	}
	end := min(offset+limit, len(filtered))
	return GroupMembersResponse{
		Members:    filtered[offset:end],
		TotalCount: totalCount,
		HasMore:    end < len(filtered),
		NextOffset: end,
		Scope:      scope,
	}, nil
}

func matchesLocalMemberQuery(item contract.GroupMemberItem, qLower string) bool {
	qClean := strings.TrimPrefix(strings.TrimSpace(qLower), "@")
	if qClean == "" {
		return true
	}
	if strings.Contains(strings.ToLower(item.Name), qClean) ||
		strings.Contains(strings.ToLower(item.Username), qClean) ||
		strings.Contains(strings.ToLower(item.UserID), qClean) ||
		strings.Contains(strings.ToLower(item.CustomTitle), qClean) {
		return true
	}
	for _, un := range item.Usernames {
		if strings.Contains(strings.ToLower(un), qClean) {
			return true
		}
	}
	return false
}

func lookupLocalPinnedSummary(ctx context.Context, st *store.Store, sessionID string, pinnedMsgID int64) *contract.PinnedMessageSummary {
	if pinnedMsgID <= 0 {
		return nil
	}
	msg, ok, err := st.GetMessage(ctx, sessionID, pinnedMsgID)
	if err != nil || !ok || msg.IsDeleted {
		return &contract.PinnedMessageSummary{
			MessageID: strconv.FormatInt(pinnedMsgID, 10),
			Snippet:   "",
		}
	}
	summary := buildPinnedSummaryFromRecord(ctx, st, msg)
	return &summary
}

func buildPinnedSummaryFromRecord(ctx context.Context, st *store.Store, msg store.MessageRecord) contract.PinnedMessageSummary {
	senderName := msg.SenderName
	senderUsername := ""
	if msg.SenderID != "" {
		if strings.HasPrefix(msg.SenderID, "-") {
			if conv, ok, err := st.GetConversation(ctx, msg.SenderID); err == nil && ok {
				senderUsername = conv.Username
				if isNumericName(senderName) || senderName == msg.SenderID {
					if conv.Title != "" && !isNumericName(conv.Title) {
						senderName = conv.Title
					}
				}
			}
		} else if usr, ok, err := st.GetUser(ctx, msg.SenderID); err == nil && ok {
			senderUsername = usr.Username
			if isNumericName(senderName) || senderName == msg.SenderID {
				if dn := mapper.UserDisplayName(usr); dn != "" && !isNumericName(dn) {
					senderName = dn
				}
			}
		}
	}
	mediaType := ""
	if msg.MsgType != "" && msg.MsgType != model.MessageTypeText && msg.MsgType != model.MessageTypeOther {
		mediaType = msg.MsgType
	}
	snippet := truncateSnippet(msg.Content, 160)
	var ts string
	if msg.TimestampMS > 0 {
		ts = time.UnixMilli(msg.TimestampMS).UTC().Format(time.RFC3339)
	}
	return contract.PinnedMessageSummary{
		MessageID:      strconv.FormatInt(msg.MsgID, 10),
		SubsessionID:   msg.SubsessionID,
		SenderName:     senderName,
		SenderUsername: senderUsername,
		MediaType:      mediaType,
		Snippet:        snippet,
		Time:           ts,
	}
}

func buildLocalPinnedMessages(ctx context.Context, st *store.Store, sessionID, subsessionID string, limit int) (PinnedMessagesResponse, error) {
	conv, ok, err := st.GetConversation(ctx, sessionID)
	if err != nil {
		return PinnedMessagesResponse{}, errors.ErrInternal.Wrap(err, "Failed to read conversation.")
	}
	if !ok || conv.PinnedMsgID <= 0 || limit <= 0 {
		return PinnedMessagesResponse{Items: []contract.PinnedMessageSummary{}, TotalCount: 0}, nil
	}
	msg, msgOK, err := st.GetMessage(ctx, sessionID, conv.PinnedMsgID)
	if err != nil {
		return PinnedMessagesResponse{}, errors.ErrInternal.Wrap(err, "Failed to read pinned message.")
	}
	if msgOK && !msg.IsDeleted {
		// M4: Always enforce exact subsession ownership (including General subsessionID == "").
		if msg.SubsessionID != subsessionID {
			return PinnedMessagesResponse{Items: []contract.PinnedMessageSummary{}, TotalCount: 0}, nil
		}
		summary := buildPinnedSummaryFromRecord(ctx, st, msg)
		return PinnedMessagesResponse{
			Items:      []contract.PinnedMessageSummary{summary},
			TotalCount: 1,
		}, nil
	}
	if subsessionID != "" {
		return PinnedMessagesResponse{Items: []contract.PinnedMessageSummary{}, TotalCount: 0}, nil
	}
	return PinnedMessagesResponse{
		Items: []contract.PinnedMessageSummary{
			{
				MessageID: strconv.FormatInt(conv.PinnedMsgID, 10),
				Snippet:   "",
			},
		},
		TotalCount: 1,
	}, nil
}
