package channel

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	stderrors "errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	morningchannel "github.com/vibeidle/morning/pkg/channel"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/errors"
	"github.com/vibeidle/morning/pkg/mediaref"

	"github.com/gotd/td/telegram"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

const userSkillMarkdown = `# Telegram Channel (User MTProto)

This channel connects a Telegram User account (` + "`user:<user_id>`" + `) to Morning using MTProto (` + "`gotd/td/telegram/user`" + `).

## Standard Capabilities (Tier t3)
- Directory sync via ` + "`sync.pull`" + `, ` + "`contact.get`" + `, and ` + "`group.get`" + ` (with M7 member completeness gating and incremental ` + "`sync.delta`" + `).
- Browse chats with ` + "`session.list`" + ` (filterable by ` + "`contactID`" + `, ` + "`groupID`" + `, ` + "`chatType`" + `, ` + "`archived`" + `, ` + "`folderID`" + `, and ` + "`pinned`" + `), ` + "`session.get`" + `, and forum topics via ` + "`subsession.get`" + `.
- Read, search, and estimate messages via ` + "`message.list`" + `, ` + "`message.get`" + `, ` + "`message.search`" + `, and ` + "`message.estimate`" + `.
- Send text, single media attachments, or 2..10 item albums via ` + "`message.send`" + `.
- Resolve and stream media up to 2 GiB via ` + "`file.resolve`" + ` and ` + "`/files/*`" + ` (pure streaming passthrough for files > 32 MiB).

## Extension Tools (Unprefixed, Wave 1, Wave 2, Wave 3 & Channel View v2)
- ` + "`account.health`" + `, ` + "`message.edit`" + `, ` + "`message.delete`" + `, ` + "`message.react`" + `, ` + "`topic.list`" + `
- ` + "`sync.conversation`" + `, ` + "`folder.list`" + `, ` + "`callback.click`" + `, ` + "`session.mark_read`" + `, ` + "`peer.resolve`" + `
- ` + "`post.comments`" + `, ` + "`poll.vote`" + `, ` + "`message.context`" + `, ` + "`session.open`" + `
- ` + "`peer.profile`" + `, ` + "`peer.presence`" + `, ` + "`group.members`" + `, ` + "`peer.common_groups`" + `, ` + "`peer.online_count`" + `, ` + "`peer.boosts`" + `, ` + "`message.pinned`" + `
- ` + "`peer.notify_set`" + `, ` + "`contact.manage`" + `, ` + "`peer.block`" + `, ` + "`group.invite`" + `, ` + "`session.leave`" + `, ` + "`peer.report`" + `, ` + "`message.report`" + `, ` + "`message.forward`" + `, ` + "`message.pin`" + `, ` + "`peer.share_contact`" + `
- ` + "`peer.shared_counts`" + `, ` + "`peer.shared_media`" + `, ` + "`search.chat`" + `, ` + "`peer.search_public`" + `, ` + "`audio.transcribe`" + `
`

var defaultSyncDeltaBackoffs = []time.Duration{
	500 * time.Millisecond,
	5 * time.Second,
	30 * time.Second,
	60 * time.Second,
}

// UserServiceOptions configures a User MTProto Tier t3 channel service.
type UserServiceOptions struct {
	AccountID           string
	BoundTGID           int64
	Label               string
	MorningURL          string
	MorningKey          string
	StateDir            string
	ProxyKind           string
	Store               *store.Store
	Media               *media.Manager
	Backend             mtproto.UserBackend
	UIProvider          UIProvider
	Logger              zerolog.Logger
	Now                 func() time.Time
	SyncDeltaBackoffs   []time.Duration // defaults to 500ms -> 5s -> 30s -> 60s (N1)
	HistoryFilterBudget time.Duration   // defaults to 8s (SPEC §4.2 N1)
	OnRestartRequested  func(err error)
	OnSyncPullCompleted func(pullCount int) // optional hook used only by testdouble (C7)
}

const (
	botCommandsCacheTTL      = 10 * time.Minute
	botCommandsErrorCacheTTL = 30 * time.Second
)

type botCommandsCacheEntry struct {
	commands  []contract.BotCommand
	fetchedAt time.Time
	isError   bool
}

// SyncConversationResult is returned by sync.conversation and `ctl sync`.
type SyncConversationResult struct {
	FetchedMessages    int    `json:"fetchedMessages"`
	OldestCoveredMsgID string `json:"oldestCoveredMsgID"`
	HistoryExhausted   bool   `json:"historyExhausted"`
}

// UserService hosts one Telegram User MTProto account on morning's pkg/channel.Service (Tier t3).
type UserService struct {
	accountID           string
	boundTGID           int64
	label               string
	store               *store.Store
	media               *media.Manager
	backend             mtproto.UserBackend
	uiProvider          UIProvider
	logger              zerolog.Logger
	now                 func() time.Time
	syncDeltaBackoffs   []time.Duration
	historyFilterBudget time.Duration
	onRestartRequested  func(err error)
	onSyncPullCompleted func(pullCount int)

	svc *morningchannel.Service

	bootstrapOnce sync.Once
	bootstrapDone chan struct{}
	bootstrapped  atomic.Bool
	syncPullCount atomic.Int64

	runMu     sync.Mutex
	runCtx    context.Context
	runCancel context.CancelFunc
	gapWG     sync.WaitGroup

	holeCoord       *holeFillCoordinator
	readReconciler  *readReconciler
	markReadCoord   *markReadCoordinator
	historySignals  *historySignalCoalescer
	tooLongSyncMu   sync.Mutex
	tooLongSyncBusy bool

	dirDeltaMu sync.Mutex
	msgEventMu sync.Mutex

	mu                 sync.RWMutex
	proxyKind          string
	selfProfile        *mtproto.UserProfile
	connectionState    string
	directorySyncState string
	stateDetail        string
	floodWaitUntil     time.Time
	stateGen           uint64
	floodTimer         *time.Timer
	dcID               int
	selfIDReported     bool

	events        *EventBatcher
	deltaRecovery *syncDeltaRecovery

	// In-memory cache of User -> Bot slash commands fetched via users.getFullUser.
	botCmdMu    sync.RWMutex
	botCmdCache map[string]botCommandsCacheEntry

	// Bounded negative LRU cache for deleted/missing same-session reply targets (SPEC v3 §1.4.3 N12).
	replyNegCache *boundedLRU[string, time.Time]

	// In-flight deduplication for non-blocking Step C missing reply target backfill on message.list.
	replyBackfillMu       sync.Mutex
	replyBackfillInFlight map[string][]store.MessageRecord

	// Deduplication + bounded negative LRU cache for legacy video thumbnail backfill (SPEC v3 §1.4.3 N12).
	videoThumbMu        sync.Mutex
	videoThumbAttempted *boundedLRU[string, struct{}]
	videoThumbInFlight  map[string]struct{}

	// Bounded negative LRU cache for groups whose lazy group.get FetchGroupMembers returned
	// Complete=false or a deterministic 4xx error (e.g. CHAT_ADMIN_REQUIRED, CHANNEL_PRIVATE).
	groupMembersPartialCache *boundedLRU[string, struct{}]

	// Pure in-memory presence LRU (max 5000 entries, ZERO SQLite writes, ZERO host events; SPEC v2 §2.4).
	presence *presenceCache

	// 60s in-memory TTL caches for read-only inspector tools (SPEC v2 §4.2).
	profileCacheMu    sync.RWMutex
	profileCache      map[string]profileCacheEntry
	onlineCountMu     sync.RWMutex
	onlineCountCache  map[string]onlineCountCacheEntry
	sharedCountsMu    sync.RWMutex
	sharedCountsCache map[string]sharedCountsCacheEntry
	pinnedCacheMu     sync.RWMutex
	pinnedCache       map[string]pinnedCacheEntry
	peerGen           map[string]peerStateGen
	contactSyncGen    uint64
	lastPin           map[string]lastPinBatch
}

// NewUserService constructs and registers all Tier t3 standard tools, Wave 1 + Wave 2 extension tools,
// ui://manifest, skill://telegram/SKILL.md, and /files/* handler.
func NewUserService(opts UserServiceOptions) (*UserService, error) {
	if opts.AccountID == "" {
		return nil, fmt.Errorf("channel: accountID is required")
	}
	if opts.Store == nil {
		return nil, fmt.Errorf("channel: store is required")
	}
	if opts.Media == nil {
		return nil, fmt.Errorf("channel: media manager is required")
	}
	if opts.Backend == nil {
		return nil, fmt.Errorf("channel: mtproto backend is required")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	backoffs := opts.SyncDeltaBackoffs
	if len(backoffs) == 0 {
		backoffs = defaultSyncDeltaBackoffs
	}
	filterBudget := opts.HistoryFilterBudget
	if filterBudget <= 0 {
		filterBudget = 8 * time.Second
	}
	proxyKind := opts.ProxyKind
	if proxyKind == "" {
		proxyKind = contract.ProxyModeDirect
	}

	u := &UserService{
		accountID:                opts.AccountID,
		boundTGID:                opts.BoundTGID,
		label:                    opts.Label,
		store:                    opts.Store,
		media:                    opts.Media,
		backend:                  opts.Backend,
		uiProvider:               opts.UIProvider,
		logger:                   opts.Logger,
		now:                      opts.Now,
		syncDeltaBackoffs:        backoffs,
		historyFilterBudget:      filterBudget,
		onRestartRequested:       opts.OnRestartRequested,
		onSyncPullCompleted:      opts.OnSyncPullCompleted,
		bootstrapDone:            make(chan struct{}),
		holeCoord:                newHoleFillCoordinator(),
		markReadCoord:            newMarkReadCoordinator(),
		botCmdCache:              make(map[string]botCommandsCacheEntry),
		replyNegCache:            newBoundedLRU[string, time.Time](defaultBoundedLRUCapacity),
		replyBackfillInFlight:    make(map[string][]store.MessageRecord),
		videoThumbAttempted:      newBoundedLRU[string, struct{}](defaultBoundedLRUCapacity),
		videoThumbInFlight:       make(map[string]struct{}),
		groupMembersPartialCache: newBoundedLRU[string, struct{}](defaultBoundedLRUCapacity),
		presence:                 newPresenceCache(defaultPresenceCacheCapacity),
		profileCache:             make(map[string]profileCacheEntry),
		onlineCountCache:         make(map[string]onlineCountCacheEntry),
		sharedCountsCache:        make(map[string]sharedCountsCacheEntry),
		pinnedCache:              make(map[string]pinnedCacheEntry),
		peerGen:                  make(map[string]peerStateGen),
		lastPin:                  make(map[string]lastPinBatch),
		proxyKind:                proxyKind,
		connectionState:          contract.ConnectionStateConnecting,
	}

	// Gate uncached upstream media fetches when auth_expired or frozen (M10).
	opts.Media.SetUpstreamGate(u.checkMediaUpstreamAllowed)

	// Hydrate persisted account_meta for initial channel.info before first connect.
	var selfID, displayName, selfAvatarURL string
	if meta, ok, err := opts.Store.GetAccountMeta(context.Background()); err == nil && ok {
		selfID = strconv.FormatInt(meta.BoundTGID, 10)
		selfAvatarURL = meta.AvatarFileID
		u.selfProfile = &mtproto.UserProfile{
			ID:           meta.BoundTGID,
			Username:     meta.Username,
			FirstName:    meta.FirstName,
			LastName:     meta.LastName,
			PhoneMasked:  meta.PhoneMasked,
			AvatarFileID: meta.AvatarFileID,
		}
		displayName = u.selfProfile.DisplayName(opts.Label)
	} else {
		displayName = opts.Label
		if displayName == "" {
			displayName = opts.AccountID
		}
	}

	svc, err := morningchannel.New(morningchannel.Config{
		MorningURL: opts.MorningURL,
		Key:        opts.MorningKey,
		StateDir:   opts.StateDir,
		Info: model.Info{
			ChannelType: "telegram",
			AccountID:   opts.AccountID,
			SelfID:      selfID,
			DisplayName: displayName,
			AvatarURL:   selfAvatarURL,
			Payload:     u.channelPayloadJSON(),
		},
	})
	if err != nil {
		return nil, err
	}
	u.svc = svc
	u.events = NewEventBatcher(EventBatcherOptions{
		Service:            svc,
		BuildChannelEvent:  u.buildChannelUpdatedEvent,
		OnChannelEventSent: u.onChannelUpdatedSent,
		OnResults:          u.handleEventResults,
		OnOverflowResync:   u.handleEventOverflowResync,
		Logger:             opts.Logger,
	})
	u.deltaRecovery = newSyncDeltaRecovery(u.store, u.events, backoffs)
	u.readReconciler = newReadReconciler(u)
	u.historySignals = newHistorySignalCoalescer(u)

	u.backend.SetCallbacks(mtproto.UpdateCallbacks{
		OnMessage:             u.onIncomingMessage,
		OnDeleteNonChannel:    u.onDeleteNonChannel,
		OnDeleteChannel:       u.onDeleteChannel,
		OnReactionsUpdated:    u.onReactionsUpdated,
		OnPollUpdated:         u.onPollUpdated,
		OnUserUpdated:         u.onUserUpdated,
		OnUserStatus:          u.onUserStatus,
		OnPinnedMessages:      u.onPinnedMessages,
		OnChannelMembership:   u.onChannelMembership,
		OnNotifySettings:      u.onNotifySettings,
		OnPeerBlocked:         u.onPeerBlocked,
		OnReadInbox:           u.onReadInbox,
		OnReadOutbox:          u.onReadOutbox,
		OnTranscribedAudio:    u.onTranscribedAudio,
		OnConversationUpdated: u.onConversationUpdated,
		OnChannelGap:          u.onChannelGap,
		OnTooLong:             u.onTooLong,
		OnStateChanged:        u.onBackendStateChanged,
		OnRestartRequested:    opts.OnRestartRequested,
	})

	if err := u.registerAll(); err != nil {
		return nil, err
	}
	return u, nil
}

// Service returns the underlying morning pkg/channel.Service.
func (u *UserService) Service() *morningchannel.Service {
	return u.svc
}

// SetProxyKind updates the reported proxy mode string.
func (u *UserService) SetProxyKind(kind string) {
	if kind == "" {
		return
	}
	u.mu.Lock()
	u.proxyKind = kind
	u.mu.Unlock()
}

// StateSnapshot returns connection state, detail, floodWaitUntil, username, phoneMasked, dcID, displayName.
func (u *UserService) StateSnapshot() (state, detail string, floodUntil time.Time, username, phoneMasked string, dcID int, displayName string) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	state = u.connectionState
	detail = u.stateDetail
	floodUntil = u.floodWaitUntil
	dcID = u.dcID
	if u.selfProfile != nil {
		username = u.selfProfile.Username
		phoneMasked = u.selfProfile.PhoneMasked
		if dcID == 0 {
			dcID = u.selfProfile.DCID
		}
		displayName = u.selfProfile.DisplayName(u.label)
	}
	if displayName == "" {
		displayName = u.label
		if displayName == "" {
			displayName = u.accountID
		}
	}
	return
}

func (u *UserService) markBootstrapDone() {
	u.bootstrapOnce.Do(func() { close(u.bootstrapDone) })
}

func (u *UserService) onBackendStateChanged(st mtproto.BackendState) {
	u.mu.Lock()
	changed := u.connectionState != st.ConnectionState ||
		u.stateDetail != st.StateDetail ||
		!u.floodWaitUntil.Equal(st.FloodWaitUntil) ||
		(st.DCID > 0 && u.dcID != st.DCID)
	u.connectionState = st.ConnectionState
	u.stateDetail = st.StateDetail
	u.floodWaitUntil = st.FloodWaitUntil
	if st.DCID > 0 {
		u.dcID = st.DCID
	}
	if u.floodTimer != nil {
		u.floodTimer.Stop()
		u.floodTimer = nil
	}
	if changed {
		u.stateGen++
	}
	gen := u.stateGen
	if st.ConnectionState == contract.ConnectionStateFloodWait && !st.FloodWaitUntil.IsZero() {
		delay := st.FloodWaitUntil.Sub(u.now())
		if delay < 0 {
			delay = 0
		}
		u.floodTimer = time.AfterFunc(delay, func() {
			u.expireFloodWait(gen)
		})
	}
	u.mu.Unlock()
	if changed {
		u.scheduleChannelUpdated()
	}
}

func (u *UserService) expireFloodWait(gen uint64) {
	u.mu.Lock()
	if u.stateGen != gen || u.connectionState != contract.ConnectionStateFloodWait {
		u.mu.Unlock()
		return
	}
	u.floodTimer = nil
	u.stateGen++
	u.connectionState = contract.ConnectionStateConnected
	u.stateDetail = ""
	u.floodWaitUntil = time.Time{}
	u.mu.Unlock()
	u.scheduleChannelUpdated()
}

func (u *UserService) stopFloodTimer() {
	u.mu.Lock()
	u.stateGen++
	if u.floodTimer != nil {
		u.floodTimer.Stop()
		u.floodTimer = nil
	}
	u.mu.Unlock()
}

func (u *UserService) scheduleChannelUpdated() {
	if u.events == nil {
		return
	}
	u.events.MarkChannelDirty()
}

func (u *UserService) checkMediaUpstreamAllowed() error {
	u.mu.RLock()
	st := u.connectionState
	u.mu.RUnlock()
	switch st {
	case contract.ConnectionStateAuthExpired:
		return fmt.Errorf("telegram user session expired or revoked; upstream media fetch blocked")
	case contract.ConnectionStateFrozen:
		return fmt.Errorf("telegram user account is frozen; upstream media fetch blocked")
	case contract.ConnectionStateProxyError:
		return fmt.Errorf("proxy error; upstream media fetch blocked")
	default:
		return nil
	}
}

func (u *UserService) requireUpstreamWritable() error {
	u.mu.RLock()
	st := u.connectionState
	detail := u.stateDetail
	u.mu.RUnlock()
	switch st {
	case contract.ConnectionStateAuthExpired:
		return morningchannel.WithErrorMeta(
			morningchannel.ActionRequired("Telegram user session is expired or revoked."),
			contract.ConnectionStateAuthExpired,
			"Sign in again via QR code or phone login.",
		)
	case contract.ConnectionStateFrozen:
		return morningchannel.WithErrorMeta(
			morningchannel.ActionRequired("Telegram user account is frozen."),
			contract.ConnectionStateFrozen,
			detail,
		)
	case contract.ConnectionStateProxyError:
		return morningchannel.WithErrorMeta(
			errors.ErrUnavailable.New("MTProto proxy configuration error."),
			contract.ConnectionStateProxyError,
			detail,
		)
	default:
		return nil
	}
}

// isOnline reports whether upstream MTProto RPCs are currently usable (connected and not auth_expired/frozen/proxy_error).
func (u *UserService) isOnline() bool {
	if u.requireUpstreamWritable() != nil {
		return false
	}
	u.mu.RLock()
	st := u.connectionState
	u.mu.RUnlock()
	if st == contract.ConnectionStateConnected {
		return true
	}
	if st == contract.ConnectionStateConnecting && u.backend != nil {
		return u.backend.State().ConnectionState == contract.ConnectionStateConnected
	}
	return false
}

// Bootstrap starts the MTProto backend, persists account_meta, installs media fetchers,
// and performs initial dialogs/contacts/folders/topics/members synchronization synchronously.
// Safe to call before RunLoop; subsequent calls are no-ops once succeeded.
func (u *UserService) Bootstrap(ctx context.Context) error {
	return u.bootstrap(ctx, false)
}

// BootstrapAsync starts the MTProto backend and commits Stage 1 (contacts, folders, dialogs,
// avatars) synchronously (~2-3s), then runs Stage 2 (group members & forum topics) in the
// background under gapWG so the channel comes online immediately with directorySyncState="syncing".
func (u *UserService) BootstrapAsync(ctx context.Context) error {
	return u.bootstrap(ctx, true)
}

func (u *UserService) bootstrap(ctx context.Context, asyncEnrich bool) error {
	if u.bootstrapped.Load() {
		return nil
	}
	defer u.markBootstrapDone()

	if err := u.backend.Start(ctx); err != nil {
		return err
	}
	u.bootstrapped.Store(true)
	if sf, stf := u.backend.MediaFetchers(); sf != nil || stf != nil {
		if stf != nil {
			u.media.SetStreamFetcher(stf)
		}
		if sf != nil {
			u.media.SetFetcher(sf)
		}
	}

	if self := u.backend.Self(); self != nil {
		u.mu.Lock()
		u.selfProfile = self
		if self.DCID > 0 {
			u.dcID = self.DCID
		}
		if u.boundTGID == 0 {
			u.boundTGID = self.ID
		}
		u.mu.Unlock()

		if err := u.store.UpsertAccountMeta(ctx, store.AccountMeta{
			AccountID:    u.accountID,
			BoundTGID:    self.ID,
			IsBot:        false,
			Username:     self.Username,
			FirstName:    self.FirstName,
			LastName:     self.LastName,
			PhoneMasked:  self.PhoneMasked,
			AvatarFileID: self.AvatarFileID,
			UpdatedAt:    u.now().UnixMilli(),
		}); err != nil {
			return err
		}
	}

	if err := u.SyncDirectory(ctx); err != nil {
		u.logger.Warn().Err(err).Str("account_id", u.accountID).Msg("initial directory sync returned warning")
	}
	return nil
}

func (u *UserService) isDirectorySyncing() bool {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.directorySyncState == "syncing"
}

func (u *UserService) setDirectorySyncState(next string) {
	u.mu.Lock()
	changed := u.directorySyncState != next
	u.directorySyncState = next
	if changed {
		u.stateGen++
	}
	u.mu.Unlock()
	if changed {
		u.scheduleChannelUpdated()
	}
}

// runContext returns the account's active cancellable run context for background tasks (M10).
func (u *UserService) runContext() context.Context {
	u.runMu.Lock()
	defer u.runMu.Unlock()
	if u.runCtx == nil {
		u.runCtx, u.runCancel = context.WithCancel(context.Background())
	}
	return u.runCtx
}

// StopBackground cancels all background workers (reconciler, history signals, event batcher) and waits for exit.
func (u *UserService) StopBackground() {
	u.stopFloodTimer()
	u.cancelDeltaRetry()
	if u.readReconciler != nil {
		u.readReconciler.Stop()
	}
	if u.historySignals != nil {
		u.historySignals.Stop()
	}
	u.runMu.Lock()
	cancel := u.runCancel
	u.runCancel = nil
	u.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if u.events != nil {
		u.events.Close()
	}
	u.gapWG.Wait()
}

// RunLoop runs Bootstrap, waits for the morning tunnel to reach PhaseOnline, reports channel.updated(selfID),
// flushes pending events, and blocks until backend exits or ctx is canceled.
func (u *UserService) RunLoop(ctx context.Context) error {
	runCtx, runCancel := context.WithCancel(ctx)
	u.runMu.Lock()
	prevCancel := u.runCancel
	u.runCtx = runCtx
	u.runCancel = runCancel
	u.runMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	u.events.Start(runCtx)
	defer func() {
		u.stopFloodTimer()
		u.cancelDeltaRetry()
		if u.readReconciler != nil {
			u.readReconciler.Stop()
		}
		if u.historySignals != nil {
			u.historySignals.Stop()
		}
		runCancel()
		u.events.Close()
		u.gapWG.Wait()
	}()

	if err := u.BootstrapAsync(runCtx); err != nil {
		if runCtx.Err() != nil {
			return nil
		}
		u.logger.Warn().Err(err).Str("account_id", u.accountID).Msg("user mtproto bootstrap failed; keeping local read-only service alive")
		<-runCtx.Done()
		return nil
	}

	go func() {
		if !u.waitTunnelOnline(runCtx) {
			return
		}
		u.events.MarkChannelDirty()
		u.events.Flush(runCtx)
	}()

	err := u.backend.Wait(runCtx)
	u.cancelDeltaRetry()
	_ = u.backend.Close()
	if ctx.Err() != nil {
		return nil
	}
	// M1: Before tearing down EventBatcher on a recoverable backend exit (outer ctx alive and tunnel online),
	// perform a bounded Drain (retrying transient 429/503 within 3s budget) so already-committed buffered events
	// (e.g. message.created) are delivered before teardown!
	if u.svc != nil && u.svc.State().Phase == morningchannel.PhaseOnline {
		drainCtx, drainCancel := context.WithTimeout(ctx, 3*time.Second)
		_ = u.events.Drain(drainCtx)
		drainCancel()
	}
	// M11: When updates.Manager exits asynchronously with an apply/storage error via User.Wait,
	// trigger onRestartRequested so the supervisor/runner restarts with backoff and replays from last PTS!
	if err != nil {
		if u.onRestartRequested != nil {
			u.onRestartRequested(err)
		}
		return err
	}
	return nil
}

func (u *UserService) waitTunnelOnline(ctx context.Context) bool {
	if u.svc.State().Phase == morningchannel.PhaseOnline {
		return true
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if u.svc.State().Phase == morningchannel.PhaseOnline {
				return true
			}
		}
	}
}

// mergeDirectoryUser combines multiple Telegram user snapshots for the same user_id inside a
// single directory sync pass so that stripped Min=true stubs or incomplete group-member objects
// never overwrite authoritative contact flags or richer profile fields (M12).
func mergeDirectoryUser(base, incoming store.UserRecord, authoritativeContact bool) store.UserRecord {
	if base.UserID == "" {
		if authoritativeContact {
			incoming.IsContact = true
			incoming.Min = false
		} else if incoming.Min {
			// M11: Min=true stub MUST NOT populate usernames_json.
			incoming.Usernames = nil
		}
		return incoming
	}
	if incoming.Min && !authoritativeContact {
		// M12 / M11: Min=true stub MUST NOT overwrite existing non-empty fields, contact flags, or usernames_json.
		if base.Username == "" {
			base.Username = incoming.Username
		}
		if base.FirstName == "" {
			base.FirstName = incoming.FirstName
		}
		if base.LastName == "" {
			base.LastName = incoming.LastName
		}
		return base
	}
	out := base
	out.Min = out.Min && incoming.Min && !authoritativeContact
	out.IsBot = incoming.IsBot || out.IsBot
	out.IsDeleted = incoming.IsDeleted || out.IsDeleted
	out.BotChatHistory = incoming.BotChatHistory || out.BotChatHistory
	out.BotNoChats = incoming.BotNoChats || out.BotNoChats
	if authoritativeContact {
		out.IsContact = true
		out.IsMutualContact = incoming.IsMutualContact
	} else {
		out.IsContact = out.IsContact || incoming.IsContact
		out.IsMutualContact = out.IsMutualContact || incoming.IsMutualContact
	}
	if incoming.Username != "" {
		out.Username = incoming.Username
	}
	if len(incoming.Usernames) > 0 {
		out.Usernames = slices.Clone(incoming.Usernames)
	}
	if incoming.FirstName != "" {
		out.FirstName = incoming.FirstName
	}
	if incoming.LastName != "" {
		out.LastName = incoming.LastName
	}
	if incoming.Phone != "" {
		out.Phone = incoming.Phone
	}
	if incoming.Bio != "" {
		out.Bio = incoming.Bio
	}
	if incoming.AvatarFileID != "" {
		out.AvatarFileID = incoming.AvatarFileID
	}
	if incoming.UpdatedAt > out.UpdatedAt {
		out.UpdatedAt = incoming.UpdatedAt
	}
	return out
}

// SyncDirectory is the SINGLE consolidated directory sync (SPEC v3 §1.4.1 / M7):
// pulls contacts, folders, and dialogs with ZERO Stage 2 FetchGroupMembers / SyncForumTopics scraping,
// persists atomically (preserving directory_seq continuity and M12 contact reconciliation),
// applies server-authoritative read state, and inserts intermediate holes on msg_id jumps without gap backfill.
func (u *UserService) SyncDirectory(ctx context.Context) error {
	u.setDirectorySyncState("syncing")
	defer u.setDirectorySyncState("ready")

	contacts, err := u.backend.SyncContacts(ctx)
	if err != nil {
		return err
	}
	contactUsers := contacts.Users
	activeIDs := make([]string, 0, len(contactUsers))
	for _, usr := range contactUsers {
		activeIDs = append(activeIDs, usr.UserID)
	}

	if folders, fErr := u.backend.SyncFolders(ctx); fErr == nil {
		if rErr := u.store.ReplaceFolders(ctx, folders); rErr != nil {
			return rErr
		}
	} else if mtproto.IsInteractive(ctx) || telegram.IsAuthLost(fErr) || telegram.IsFrozen(fErr) {
		return fErr
	} else if _, isFlood := mtproto.RetryAfterSeconds(fErr); isFlood {
		return fErr
	}

	dialogs, err := u.backend.SyncDialogs(ctx, 100)
	if err != nil {
		return err
	}

	u.observeUserRecordsBotPresence(dialogs.Users)
	u.observeUserRecordsBotPresence(contactUsers)
	mergedUsers := make(map[string]store.UserRecord)
	for _, usr := range dialogs.Users {
		if usr.UserID == "" {
			continue
		}
		mergedUsers[usr.UserID] = mergeDirectoryUser(mergedUsers[usr.UserID], usr, false)
	}
	for _, usr := range contactUsers {
		if usr.UserID == "" {
			continue
		}
		mergedUsers[usr.UserID] = mergeDirectoryUser(mergedUsers[usr.UserID], usr, true)
	}
	sortedUserIDs := make([]string, 0, len(mergedUsers))
	for uid := range mergedUsers {
		sortedUserIDs = append(sortedUserIDs, uid)
	}
	slices.Sort(sortedUserIDs)

	sortedMsgs := make([]*mapper.MappedMessage, 0, len(dialogs.Messages))
	for _, mapped := range dialogs.Messages {
		if mapped != nil {
			sortedMsgs = append(sortedMsgs, mapped)
		}
	}
	slices.SortFunc(sortedMsgs, func(a, b *mapper.MappedMessage) int {
		if c := cmp.Compare(a.Conversation.SessionID, b.Conversation.SessionID); c != 0 {
			return c
		}
		return cmp.Compare(a.Message.MsgID, b.Message.MsgID)
	})

	type syncTopMsgEmission struct {
		sessionID string
		record    store.MessageRecord
	}
	var (
		historyHoleSessions   []string
		rejoinedSessions      []string
		healedProfileSessions []string
		pendingDeltas         []model.SyncDelta
		syncInsertedTopMsgs   []syncTopMsgEmission
	)
	historyHoleSeen := make(map[string]struct{})
	preSyncLastMsg := make(map[string]int64, len(dialogs.Conversations))
	preSyncExists := make(map[string]bool, len(dialogs.Conversations))
	emitDeltas := u.svc.ChannelID() != ""

	u.dirDeltaMu.Lock()
	txErr := u.store.WithTx(ctx, func(txCtx context.Context) error {
		for _, uid := range sortedUserIDs {
			seqChanged, err := u.store.UpsertUser(txCtx, mergedUsers[uid])
			if err != nil {
				return err
			}
			if emitDeltas && seqChanged {
				seq, sErr := u.store.DirectorySeq(txCtx)
				if sErr != nil {
					return sErr
				}
				storedUser, ok, _ := u.store.GetUser(txCtx, uid)
				if !ok {
					storedUser = mergedUsers[uid]
				}
				if d, dErr := u.buildUserSyncDelta(txCtx, seq, storedUser); dErr == nil {
					pendingDeltas = append(pendingDeltas, d)
				}
			}
		}
		if removedIDs, err := u.store.ReconcileContactFlags(txCtx, activeIDs); err != nil {
			return err
		} else if emitDeltas && len(removedIDs) > 0 {
			seq, sErr := u.store.DirectorySeq(txCtx)
			if sErr != nil {
				return sErr
			}
			if d, dErr := u.buildReconciledContactsDelta(txCtx, seq, removedIDs); dErr == nil {
				pendingDeltas = append(pendingDeltas, d)
			}
		}
		u.bumpGlobalContactSyncGen()

		for _, conv := range dialogs.Conversations {
			if conv.Membership == "" {
				conv.Membership = contract.MembershipJoined
			}
			prevConv, prevExists, gErr := u.store.GetConversation(txCtx, conv.SessionID)
			if gErr != nil {
				return gErr
			}
			preSyncExists[conv.SessionID] = prevExists
			if prevExists {
				preSyncLastMsg[conv.SessionID] = prevConv.LastMsgID
			}
			// Preserve prior members_partial=true (and non-zero member_count when dialog omits
			// participants_count) across restarts so directory_seq stays stable (S8 / N1).
			if prevExists && prevConv.MembersPartial && !conv.MembersPartial {
				conv.MembersPartial = true
				if conv.MemberCount == 0 {
					conv.MemberCount = prevConv.MemberCount
				}
			}
			if prevExists && (conv.ChatType == contract.ChatTypeGroup || conv.ChatType == contract.ChatTypeSupergroup || conv.ChatType == contract.ChatTypeChannel) &&
				conv.MemberCount > prevConv.MemberCount && !conv.MembersPartial {
				conv.MembersPartial = true
			}
			// Defer non-joined -> joined membership transition to unified transitionToJoined (M6 / R2-4).
			isRejoin := prevExists && prevConv.Membership != contract.MembershipJoined
			if isRejoin {
				conv.Membership = prevConv.Membership
				rejoinedSessions = append(rejoinedSessions, conv.SessionID)
			}
			seqChanged, err := u.store.UpsertConversationMetadata(txCtx, conv)
			if err != nil {
				return err
			}
			// Apply server-authoritative read state when dialog is at least as fresh as local state (§1.3.3).
			if prevExists && conv.LastMsgID >= prevConv.LastMsgID && conv.ReadInboxMaxID >= prevConv.ReadInboxMaxID {
				if _, sErr := u.store.SetDialogReadTx(txCtx, conv.SessionID, conv.ReadInboxMaxID, conv.UnreadCount, conv.UnreadMentionsCount); sErr != nil {
					return sErr
				}
			} else if prevExists && conv.ReadInboxMaxID > prevConv.ReadInboxMaxID {
				if _, aErr := u.store.AdvanceConversationReadInboxMaxIDTx(txCtx, conv.SessionID, conv.ReadInboxMaxID); aErr != nil {
					return aErr
				}
			}
			if emitDeltas && seqChanged && !isRejoin {
				seq, sErr := u.store.DirectorySeq(txCtx)
				if sErr != nil {
					return sErr
				}
				storedConv, ok, _ := u.store.GetConversation(txCtx, conv.SessionID)
				if !ok {
					storedConv = conv
				}
				if prevExists && prevConv.Membership == contract.MembershipJoined && prevConv.MemberCount != storedConv.MemberCount {
					healedProfileSessions = append(healedProfileSessions, conv.SessionID)
				}
				if d, dErr := u.buildConversationSyncDelta(txCtx, seq, prevConv, prevExists, storedConv); dErr == nil {
					pendingDeltas = append(pendingDeltas, d)
				}
			}
		}

		type insertedTopMsg struct {
			sessionID string
			record    store.MessageRecord
		}
		var insertedTopMsgs []insertedTopMsg
		for _, mapped := range sortedMsgs {
			sid := mapped.Conversation.SessionID
			if sid == "" {
				sid = mapped.Message.SessionID
			}
			existingConv, exists, getErr := u.store.GetConversation(txCtx, sid)
			if getErr != nil {
				return getErr
			}
			isForum := exists && existingConv.IsForum
			tid := store.ThreadIDForConversation(isForum, mapped.Message.SubsessionID)
			// Never resurrect locally deleted rows (NB #6).
			if exMsg, exOK, mErr := u.store.GetMessage(txCtx, sid, mapped.Message.MsgID); mErr != nil {
				return mErr
			} else if exOK && exMsg.IsDeleted {
				continue
			}

			// Insert intermediate hole [prevMax+1, topMsgID-1] if new topMessage jumped ahead of local max!
			prevMax := preSyncLastMsg[sid]
			if preSyncExists[sid] && prevMax > 0 && mapped.Message.MsgID > prevMax+1 {
				if _, hErr := u.store.InsertHoleTx(txCtx, sid, tid, prevMax+1, mapped.Message.MsgID-1, true); hErr != nil {
					return hErr
				}
				if _, seen := historyHoleSeen[sid]; !seen {
					historyHoleSeen[sid] = struct{}{}
					historyHoleSessions = append(historyHoleSessions, sid)
				}
			}

			_, inserted, err := u.store.UpsertMessage(txCtx, mapped.Message)
			if err != nil {
				return err
			}
			// M7: Whoever inserts a message first owns its event (<=10m -> message.created, >10m -> history),
			// for BOTH pre-existing and newly discovered sessions during SyncDirectory!
			if inserted && mapped.Message.Visible && !mapped.Message.IsDeleted {
				insertedTopMsgs = append(insertedTopMsgs, insertedTopMsg{
					sessionID: sid,
					record:    mapped.Message,
				})
			}
			if err := u.store.PunchLiveMessageTx(txCtx, sid, tid, mapped.Message.MsgID, true); err != nil {
				return err
			}
			if err := u.store.UpdateConversationLastMessageTx(txCtx, sid, mapped.Message.MsgID, mapped.Message.TimestampMS, mapped.Conversation.LastMsgPreview); err != nil {
				return err
			}
			if mapped.Message.SubsessionID != "" {
				if err := u.touchTopicActivity(txCtx, mapped.Message, mapped.Message.SubsessionID, mapped.Conversation.LastMsgPreview, inserted, false); err != nil {
					return err
				}
			}
		}
		// Copy insertedTopMsgs to outer slice for post-commit emission (M7).
		syncInsertedTopMsgs = make([]syncTopMsgEmission, 0, len(insertedTopMsgs))
		for _, itm := range insertedTopMsgs {
			syncInsertedTopMsgs = append(syncInsertedTopMsgs, syncTopMsgEmission{
				sessionID: itm.sessionID,
				record:    itm.record,
			})
		}
		return u.store.SetDialogsSyncedAt(txCtx, u.now().UnixMilli())
	})
	if txErr == nil && len(pendingDeltas) > 0 {
		u.enqueueSyncDeltas(pendingDeltas)
	}
	u.dirDeltaMu.Unlock()
	if txErr != nil {
		return txErr
	}

	u.mu.Lock()
	u.stateGen++
	u.mu.Unlock()
	u.scheduleChannelUpdated()

	for _, sid := range healedProfileSessions {
		u.emitSessionStateUpdated(ctx, sid, "", []string{"profile"})
	}
	// M7: Share post-commit top-message emission with readReconciler (<=10m -> message.created, >10m -> history)
	// so SyncDirectory persisting a fresh top message before live updates arrive NEVER swallows message.created!
	for _, itm := range syncInsertedTopMsgs {
		u.emitInsertedMessageOrHistorySignal(ctx, itm.sessionID, itm.record)
	}
	for _, sid := range historyHoleSessions {
		u.scheduleHistoryChangedSignal(sid)
	}
	for _, sid := range rejoinedSessions {
		if _, err := u.transitionToJoined(ctx, sid); err != nil {
			u.logger.Debug().Err(err).Str("session_id", sid).Msg("transitionToJoined during SyncDirectory failed")
		}
	}
	return nil
}

// --- Incoming MTProto Update Callbacks ---

func (u *UserService) onIncomingMessage(ctx context.Context, mapped *mapper.MappedMessage, isEdit bool) error {
	if mapped == nil {
		return nil
	}
	var (
		events       []func() (model.Event, error)
		persistedRec store.MessageRecord
		convTitle    string
		wasInserted  bool
	)
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		existingConv, exists, err := u.store.GetConversation(txCtx, mapped.Conversation.SessionID)
		if err != nil {
			return err
		}
		preTxConv := existingConv
		convExisted := exists
		if !exists {
			convToCreate := mapped.Conversation
			convToCreate.UnreadCount = 0
			convToCreate.UnreadMentionsCount = 0
			if isEdit {
				convToCreate.LastMsgID = 0
				convToCreate.LastMsgTimeMS = 0
				convToCreate.LastMsgPreview = ""
			}
			if _, err := u.store.UpsertConversation(txCtx, convToCreate); err != nil {
				return err
			}
			existingConv = convToCreate
		}
		convTitle = existingConv.Title

		if mapped.SenderUser != nil {
			if _, err := u.store.UpsertUser(txCtx, *mapped.SenderUser); err != nil {
				return err
			}
		}

		_, inserted, err := u.store.UpsertMessage(txCtx, mapped.Message)
		if err != nil {
			return err
		}
		wasInserted = inserted
		if stored, ok, gErr := u.store.GetMessage(txCtx, mapped.Message.SessionID, mapped.Message.MsgID); gErr == nil && ok {
			persistedRec = stored
		} else {
			persistedRec = mapped.Message
		}

		tid := store.ThreadIDForConversation(existingConv.IsForum, mapped.Message.SubsessionID)
		if !isEdit {
			if err := u.store.PunchLiveMessageTx(txCtx, mapped.Conversation.SessionID, tid, mapped.Message.MsgID, true); err != nil {
				return err
			}
			if err := u.store.UpdateConversationLastMessageTx(txCtx, mapped.Conversation.SessionID, mapped.Message.MsgID, mapped.Message.TimestampMS, mapped.Conversation.LastMsgPreview); err != nil {
				return err
			}
		}

		isLiveUnreadIncoming := !isEdit && persistedRec.Visible && !persistedRec.IsDeleted && !persistedRec.IsSelf && inserted

		var internalTopicKey string
		if mapped.TopicEvent != nil {
			internalTopicKey = mapped.TopicEvent.SubsessionID
		} else if mapped.Message.SubsessionID != "" {
			internalTopicKey = mapped.Message.SubsessionID
		} else if existingConv.IsForum {
			internalTopicKey = store.GeneralTopicSubsessionID
		}

		if internalTopicKey != "" {
			preTxTopic, topicExisted, tErr := u.store.GetTopic(txCtx, mapped.Message.SessionID, internalTopicKey)
			if tErr != nil {
				return tErr
			}
			shouldIncTopicUnread := false
			shouldIncConvUnread := false
			if isLiveUnreadIncoming {
				anchorID := preTxTopic.AnchorMsgID
				if !topicExisted {
					if internalTopicKey == store.GeneralTopicSubsessionID {
						anchorID = 1
					} else if parsedAnchor, _, _ := tgid.ParseTopicSubsessionID(internalTopicKey); parsedAnchor > 0 {
						anchorID = int64(parsedAnchor)
					}
				}
				if persistedRec.MsgID != anchorID {
					// NB #7: Forum topic unread AND parent forum unread BOTH check THIS topic's own read_inbox_max_id
					// (NEVER conversations.read_inbox_max_id!).
					if topicExisted {
						shouldIncTopicUnread = persistedRec.MsgID > preTxTopic.LastReplyMsgID && persistedRec.MsgID > preTxTopic.ReadInboxMaxID
						shouldIncConvUnread = persistedRec.MsgID > preTxTopic.ReadInboxMaxID && (!convExisted || persistedRec.MsgID > preTxConv.LastMsgID)
					} else {
						shouldIncTopicUnread = !convExisted || persistedRec.MsgID > preTxConv.LastMsgID
						shouldIncConvUnread = shouldIncTopicUnread
					}
				}
			}

			if mapped.TopicEvent != nil {
				topic, err := u.applyTopicEvent(txCtx, mapped.TopicEvent)
				if err != nil {
					return err
				}
				if shouldIncTopicUnread {
					if _, err := u.store.IncrementTopicActivityTx(txCtx, mapped.Message.SessionID, internalTopicKey, topic.AnchorMsgID, mapped.Message.MsgID, mapped.Message.TimestampMS, mapped.Conversation.LastMsgPreview, false, true); err != nil {
						return err
					}
					topic.UnreadCount++
				}
				if shouldIncConvUnread {
					if err := u.store.IncrementConversationUnread(txCtx, mapped.Message.SessionID, persistedRec.IsMentionSelf); err != nil {
						return err
					}
				}
				if topic.SubsessionID != store.GeneralTopicSubsessionID {
					tCopy := topic
					events = append(events, func() (model.Event, error) {
						return morningchannel.SubsessionUpdated(mapper.TopicToModelSubsession(tCopy))
					})
				}
			} else {
				if err := u.touchTopicActivity(txCtx, mapped.Message, internalTopicKey, mapped.Conversation.LastMsgPreview, inserted, shouldIncTopicUnread); err != nil {
					return err
				}
				if shouldIncConvUnread {
					if err := u.store.IncrementConversationUnread(txCtx, mapped.Message.SessionID, persistedRec.IsMentionSelf); err != nil {
						return err
					}
				}
			}
		} else if isLiveUnreadIncoming {
			if !convExisted || (persistedRec.MsgID > preTxConv.LastMsgID && persistedRec.MsgID > preTxConv.ReadInboxMaxID) {
				if err := u.store.IncrementConversationUnread(txCtx, mapped.Conversation.SessionID, persistedRec.IsMentionSelf); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	var scheduleBackfill func()
	hydrated := u.hydrateMessageListCore(ctx, persistedRec.SessionID, convTitle, []store.MessageRecord{persistedRec}, false, true, &scheduleBackfill)
	modelMsg := mapper.RecordToModelMessage(persistedRec, convTitle)
	if len(hydrated) == 1 {
		modelMsg = hydrated[0]
	}

	for _, build := range events {
		u.emitEvent(ctx, build)
	}
	if isEdit {
		u.emitMessageEventIfNotDeleted(ctx, persistedRec.SessionID, persistedRec.MsgID, func() (model.Event, error) {
			return morningchannel.MessageUpdated(modelMsg)
		})
	} else if wasInserted {
		if u.isWithinRealtimeWindow(modelMsg.Time) {
			u.emitMessageEventIfNotDeleted(ctx, persistedRec.SessionID, persistedRec.MsgID, func() (model.Event, error) {
				return morningchannel.MessageCreated(modelMsg)
			})
		} else {
			// M15: Silent historical message (> 10m old) emits coalesced history signal so open UI refreshes!
			u.scheduleHistoryChangedSignal(persistedRec.SessionID)
		}
	}
	if scheduleBackfill != nil {
		scheduleBackfill()
	}
	return nil
}

func (u *UserService) onDeleteNonChannel(ctx context.Context, msgIDs []int64) error {
	deleted, refreshedTopics, err := u.store.DeleteNonChannelMessagesAndRefresh(ctx, msgIDs)
	if err != nil {
		return err
	}
	affectedSessions := make(map[string]struct{})
	for _, ref := range deleted {
		affectedSessions[ref.SessionID] = struct{}{}
		u.emitMessageRemoved(ctx, ref.SessionID, strconv.FormatInt(ref.MsgID, 10))
	}
	for _, topic := range refreshedTopics {
		if topic.SubsessionID == store.GeneralTopicSubsessionID {
			continue
		}
		t := topic
		u.emitEvent(ctx, func() (model.Event, error) {
			return morningchannel.SubsessionUpdated(mapper.TopicToModelSubsession(t))
		})
	}
	if u.readReconciler != nil {
		for sid := range affectedSessions {
			if conv, ok, _ := u.store.GetConversation(ctx, sid); ok && conv.UnreadCount > 0 {
				u.readReconciler.ScheduleDialog(sid)
			}
		}
	}
	u.cascadeReplyDeletions(ctx, false, "", msgIDs)
	return nil
}

func (u *UserService) onDeleteChannel(ctx context.Context, sessionID string, msgIDs []int64) error {
	deleted, refreshedTopics, err := u.store.DeleteSessionMessagesAndRefresh(ctx, sessionID, msgIDs)
	if err != nil {
		return err
	}
	for _, ref := range deleted {
		u.emitMessageRemoved(ctx, ref.SessionID, strconv.FormatInt(ref.MsgID, 10))
	}
	for _, topic := range refreshedTopics {
		if topic.SubsessionID == store.GeneralTopicSubsessionID {
			continue
		}
		t := topic
		u.emitEvent(ctx, func() (model.Event, error) {
			return morningchannel.SubsessionUpdated(mapper.TopicToModelSubsession(t))
		})
	}
	if u.readReconciler != nil && len(deleted) > 0 {
		if conv, ok, _ := u.store.GetConversation(ctx, sessionID); ok {
			if conv.IsForum {
				for _, topic := range refreshedTopics {
					if topic.AnchorMsgID > 0 {
						u.readReconciler.ScheduleTopic(sessionID, int(topic.AnchorMsgID))
					}
				}
				if conv.UnreadCount > 0 {
					u.readReconciler.ScheduleDialog(sessionID)
				}
			} else if conv.UnreadCount > 0 {
				u.readReconciler.ScheduleDialog(sessionID)
			}
		}
	}
	u.cascadeReplyDeletions(ctx, true, sessionID, msgIDs)
	return nil
}

func (u *UserService) onReactionsUpdated(ctx context.Context, sessionID string, msgID int64, reactions []contract.MessageReaction, min bool) error {
	var (
		updated    bool
		updatedRec store.MessageRecord
		convTitle  string
	)
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		rec, ok, getErr := u.store.GetMessage(txCtx, sessionID, msgID)
		if getErr != nil || !ok {
			return getErr
		}
		var env contract.MessagePayloadEnvelope
		if rec.PayloadJSON != "" {
			_ = json.Unmarshal([]byte(rec.PayloadJSON), &env)
		}
		if env.Telegram == nil {
			env.Telegram = &contract.MessagePayload{}
		}
		nextReactions := append([]contract.MessageReaction(nil), reactions...)
		if min && len(env.Telegram.Reactions) > 0 {
			prevChosen := make(map[string]bool, len(env.Telegram.Reactions))
			for _, pr := range env.Telegram.Reactions {
				if pr.Chosen {
					prevChosen[reactionKey(pr.Emoji, pr.CustomEmojiID)] = true
				}
			}
			for i := range nextReactions {
				nextReactions[i].Chosen = prevChosen[reactionKey(nextReactions[i].Emoji, nextReactions[i].CustomEmojiID)]
			}
		}
		env.Telegram.Reactions = nextReactions
		raw, mErr := json.Marshal(env)
		if mErr != nil {
			return mErr
		}
		if _, upErr := u.store.UpdateMessagePayload(txCtx, sessionID, msgID, string(raw)); upErr != nil {
			return upErr
		}
		rec.PayloadJSON = string(raw)
		updatedRec = rec
		updated = true
		if conv, cOK, _ := u.store.GetConversation(txCtx, sessionID); cOK {
			convTitle = conv.Title
		}
		return nil
	})
	if err != nil || !updated {
		return err
	}
	msgCopy := mapper.RecordToModelMessage(updatedRec, convTitle)
	if hydrated := u.hydrateMessageListWithMode(ctx, updatedRec.SessionID, convTitle, []store.MessageRecord{updatedRec}, false, true); len(hydrated) == 1 {
		msgCopy = hydrated[0]
	}
	u.emitMessageEventIfNotDeleted(ctx, updatedRec.SessionID, updatedRec.MsgID, func() (model.Event, error) {
		return morningchannel.MessageUpdated(msgCopy)
	})
	return nil
}

func (u *UserService) onPollUpdated(ctx context.Context, upd mtproto.PollUpdate) error {
	type updatedCopy struct {
		rec   store.MessageRecord
		title string
	}
	var updatedCopies []updatedCopy
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		// M3: Locate ALL visible, non-deleted message copies sharing this poll_id
		// (e.g. both the broadcast channel post and its auto-forwarded discussion group root).
		var targets []store.MessageRecord
		seen := make(map[string]struct{})
		addTarget := func(r store.MessageRecord) {
			k := fmt.Sprintf("%s:%d", r.SessionID, r.MsgID)
			if _, dup := seen[k]; dup {
				return
			}
			seen[k] = struct{}{}
			targets = append(targets, r)
		}

		if upd.PollID != "" {
			matches, findErr := u.store.FindMessagesByPollID(txCtx, upd.PollID)
			if findErr != nil {
				return findErr
			}
			for _, m := range matches {
				addTarget(m)
			}
		}
		if upd.SessionID != "" && upd.MsgID > 0 {
			rec, ok, getErr := u.store.GetMessage(txCtx, upd.SessionID, upd.MsgID)
			if getErr != nil {
				return getErr
			}
			if ok && rec.Visible && !rec.IsDeleted {
				addTarget(rec)
			}
		}
		if len(targets) == 0 {
			return nil
		}

		titleCache := make(map[string]string)
		for _, rec := range targets {
			var env contract.MessagePayloadEnvelope
			if rec.PayloadJSON != "" {
				_ = json.Unmarshal([]byte(rec.PayloadJSON), &env)
			}
			if env.Telegram == nil {
				env.Telegram = &contract.MessagePayload{}
			}
			merged := mergePollUpdate(env.Telegram.Poll, upd)
			if merged == nil {
				continue
			}
			env.Telegram.Poll = merged
			raw, mErr := json.Marshal(env)
			if mErr != nil {
				return mErr
			}
			if _, upErr := u.store.UpdateMessagePayload(txCtx, rec.SessionID, rec.MsgID, string(raw)); upErr != nil {
				return upErr
			}
			rec.PayloadJSON = string(raw)
			title, ok := titleCache[rec.SessionID]
			if !ok {
				if conv, cOK, _ := u.store.GetConversation(txCtx, rec.SessionID); cOK {
					title = conv.Title
				}
				titleCache[rec.SessionID] = title
			}
			updatedCopies = append(updatedCopies, updatedCopy{rec: rec, title: title})
		}
		return nil
	})
	if err != nil || len(updatedCopies) == 0 {
		return err
	}
	for _, uc := range updatedCopies {
		msgCopy := mapper.RecordToModelMessage(uc.rec, uc.title)
		if hydrated := u.hydrateMessageListWithMode(ctx, uc.rec.SessionID, uc.title, []store.MessageRecord{uc.rec}, false, true); len(hydrated) == 1 {
			msgCopy = hydrated[0]
		}
		u.emitMessageEventIfNotDeleted(ctx, uc.rec.SessionID, uc.rec.MsgID, func() (model.Event, error) {
			return morningchannel.MessageUpdated(msgCopy)
		})
	}
	return nil
}

func mergePollUpdate(existing *contract.MessagePoll, upd mtproto.PollUpdate) *contract.MessagePoll {
	if upd.Poll != nil {
		out := *upd.Poll
		out.Options = append([]contract.MessagePollOption(nil), upd.Poll.Options...)
		if upd.Poll.CorrectOptionIDs != nil {
			out.CorrectOptionIDs = append([]string(nil), upd.Poll.CorrectOptionIDs...)
		} else {
			out.CorrectOptionIDs = []string{}
		}
		// Preserve locally chosen flags when Telegram sends a min update without Chosen bits.
		if upd.Min && existing != nil {
			prevChosen := make(map[string]bool, len(existing.Options))
			for _, o := range existing.Options {
				if o.Chosen {
					prevChosen[o.OptionID] = true
				}
			}
			for i := range out.Options {
				out.Options[i].Chosen = prevChosen[out.Options[i].OptionID]
			}
		}
		return &out
	}
	if existing == nil {
		return nil
	}
	out := *existing
	out.Options = append([]contract.MessagePollOption(nil), existing.Options...)
	if existing.CorrectOptionIDs != nil {
		out.CorrectOptionIDs = append([]string(nil), existing.CorrectOptionIDs...)
	} else {
		out.CorrectOptionIDs = []string{}
	}
	if upd.HasTotalVoters {
		out.TotalVoters = upd.TotalVoters
	}
	if upd.HasSolution {
		out.Solution = upd.Solution
	}
	if len(upd.OptionResults) > 0 || !upd.Min {
		byOpt := make(map[string]mtproto.PollOptionResult, len(upd.OptionResults))
		var correctIDs []string
		for _, r := range upd.OptionResults {
			byOpt[r.OptionID] = r
			if r.Correct {
				correctIDs = append(correctIDs, r.OptionID)
			}
		}
		if len(correctIDs) > 0 {
			out.CorrectOptionIDs = correctIDs
		}
		for i := range out.Options {
			r, found := byOpt[out.Options[i].OptionID]
			if found {
				out.Options[i].VoterCount = r.VoterCount
				if !upd.Min {
					out.Options[i].Chosen = r.Chosen
				}
			} else if !upd.Min {
				out.Options[i].VoterCount = 0
				out.Options[i].Chosen = false
			}
		}
	}
	return &out
}

func (u *UserService) buildUserSyncDelta(ctx context.Context, seq int64, storedUser store.UserRecord) (model.SyncDelta, error) {
	eligible := storedUser.IsContact
	if !eligible && !storedUser.IsDeleted {
		conv, exists, err := u.store.GetConversation(ctx, storedUser.UserID)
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

// buildReconciledContactsDelta constructs the single sync.delta matching ReconcileContactFlags'
// bulk directory_seq bump: users who still have a joined non-deleted DM stay in the directory with
// isContact=false (Contacts), while users without a joined DM leave the directory (RemovedContactIDs) (R2-3).
func (u *UserService) buildReconciledContactsDelta(ctx context.Context, seq int64, removedIDs []string) (model.SyncDelta, error) {
	delta := model.SyncDelta{Seq: seq}
	for _, uid := range removedIDs {
		storedUser, ok, err := u.store.GetUser(ctx, uid)
		if err != nil {
			return model.SyncDelta{}, err
		}
		if !ok {
			delta.RemovedContactIDs = append(delta.RemovedContactIDs, uid)
			continue
		}
		eligible := storedUser.IsContact
		if !eligible && !storedUser.IsDeleted {
			conv, exists, cErr := u.store.GetConversation(ctx, storedUser.UserID)
			if cErr != nil {
				return model.SyncDelta{}, cErr
			}
			if exists && conv.Membership == contract.MembershipJoined &&
				(conv.ChatType == contract.ChatTypePrivate || conv.ChatType == contract.ChatTypeBot) {
				eligible = true
			}
		}
		if eligible {
			delta.Contacts = append(delta.Contacts, mapper.UserToModelContact(storedUser))
		} else {
			delta.RemovedContactIDs = append(delta.RemovedContactIDs, uid)
		}
	}
	return delta, nil
}

// buildConversationSyncDelta builds the exact sync.delta for any conversation mutation that bumped
// directory_seq, covering both private/bot DMs (Contacts) and groups/channels (Groups/RemovedGroupIDs) (R2-2).
func (u *UserService) buildConversationSyncDelta(ctx context.Context, seq int64, prev store.ConversationRecord, existed bool, stored store.ConversationRecord) (model.SyncDelta, error) {
	if stored.ChatType == contract.ChatTypePrivate || stored.ChatType == contract.ChatTypeBot {
		uid := stored.PeerUserID
		if uid == "" {
			uid = stored.SessionID
		}
		storedUser, ok, err := u.store.GetUser(ctx, uid)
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
		return u.buildUserSyncDelta(ctx, seq, storedUser)
	}
	wasInDir := existed && prev.Membership == contract.MembershipJoined
	nowInDir := stored.Membership == contract.MembershipJoined
	if wasInDir && !nowInDir {
		return model.SyncDelta{
			Seq:             seq,
			RemovedGroupIDs: []string{stored.SessionID},
		}, nil
	}
	grp, err := u.buildModelGroup(ctx, stored)
	if err != nil {
		return model.SyncDelta{}, err
	}
	return model.SyncDelta{
		Seq:    seq,
		Groups: []model.Group{grp},
	}, nil
}

func (u *UserService) onUserUpdated(ctx context.Context, user store.UserRecord) error {
	u.observeUserRecordsBotPresence([]store.UserRecord{user})
	var pending []model.SyncDelta
	u.dirDeltaMu.Lock()
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		seqChanged, upErr := u.store.UpsertUser(txCtx, user)
		if upErr != nil {
			return upErr
		}
		if !seqChanged {
			return nil
		}
		seq, seqErr := u.store.DirectorySeq(txCtx)
		if seqErr != nil {
			return seqErr
		}
		storedUser, ok, getErr := u.store.GetUser(txCtx, user.UserID)
		if getErr != nil {
			return getErr
		}
		if !ok {
			storedUser = user
		}
		delta, dErr := u.buildUserSyncDelta(txCtx, seq, storedUser)
		if dErr != nil {
			return dErr
		}
		pending = append(pending, delta)
		return nil
	})
	if err == nil && len(pending) > 0 {
		u.enqueueSyncDeltas(pending)
	}
	u.invalidatePeerProfileCache(user.UserID)
	u.dirDeltaMu.Unlock()
	if err != nil {
		return err
	}
	return nil
}

func (u *UserService) onConversationUpdated(ctx context.Context, conv store.ConversationRecord) error {
	var pending []model.SyncDelta
	u.dirDeltaMu.Lock()
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		prev, existed, gErr := u.store.GetConversation(txCtx, conv.SessionID)
		if gErr != nil {
			return gErr
		}
		seqChanged, upErr := u.store.UpsertConversation(txCtx, conv)
		if upErr != nil {
			return upErr
		}
		if seqChanged {
			stored, ok, sErr := u.store.GetConversation(txCtx, conv.SessionID)
			if sErr != nil {
				return sErr
			}
			if !ok {
				stored = conv
			}
			seq, seqErr := u.store.DirectorySeq(txCtx)
			if seqErr != nil {
				return seqErr
			}
			delta, dErr := u.buildConversationSyncDelta(txCtx, seq, prev, existed, stored)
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
	u.invalidatePeerProfileCache(conv.SessionID)
	u.dirDeltaMu.Unlock()
	if err != nil {
		return err
	}
	return nil
}

// transitionToJoined is the unified helper for transitioning any non-joined conversation to
// membership='joined' (SPEC v3 §1.2.3 / R2-4(b)): atomically sets membership='joined', inserts tail
// holes for the conversation (and all known forum topics + resets topics_synced_at=0), tracks channel,
// emits sync.delta inside dirDeltaMu, and emits telegram.session_state.updated.
func (u *UserService) transitionToJoined(ctx context.Context, sessionID string) (store.ConversationRecord, error) {
	return u.ensureConversationJoined(ctx, sessionID, nil, false, false)
}

// schedulePostJoinTracking runs TrackChannel asynchronously off gotd's internalState.Run
// update dispatch goroutine to prevent Manager.TrackChannel trackQueue deadlock (Review M1).
func (u *UserService) schedulePostJoinTracking(peer tgid.Peer) {
	bgCtx := u.runContext()
	if bgCtx.Err() != nil {
		return
	}
	u.gapWG.Add(1)
	go func() {
		defer u.gapWG.Done()
		if peer.Kind == tgid.KindChannel && u.requireUpstreamWritable() == nil {
			_ = u.backend.TrackChannel(bgCtx, peer)
		}
	}()
}

// ensureConversationJoined atomically checks existence, inserts seedConv (if absent), transitions
// membership -> 'joined', inserts tail holes for conv + all known forum topics (R2-4(b)),
// and emits at most ONE sync.delta{Groups} inside a single dirDeltaMu + WithTx transaction.
func (u *UserService) ensureConversationJoined(
	ctx context.Context,
	sessionID string,
	seedConv *store.ConversationRecord,
	rightsFromSeed bool,
	asyncTrack bool,
) (store.ConversationRecord, error) {
	var (
		finalConv            store.ConversationRecord
		pending              []model.SyncDelta
		membershipChanged    bool
		profileRightsChanged bool
	)
	joined := contract.MembershipJoined
	u.dirDeltaMu.Lock()
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		prev, existed, gErr := u.store.GetConversation(txCtx, sessionID)
		if gErr != nil {
			return gErr
		}
		if !existed {
			if seedConv == nil {
				return errors.ErrNotFound.New("Session not found.")
			}
			toInsert := *seedConv
			toInsert.SessionID = sessionID
			toInsert.Membership = joined
			if toInsert.UpdatedAt == 0 {
				toInsert.UpdatedAt = u.now().UnixMilli()
			}
			seqChanged, upErr := u.store.UpsertConversationMetadata(txCtx, toInsert)
			if upErr != nil {
				return upErr
			}
			membershipChanged = true
			stored, ok, sErr := u.store.GetConversation(txCtx, sessionID)
			if sErr != nil {
				return sErr
			}
			if ok {
				finalConv = stored
			} else {
				finalConv = toInsert
			}
			if seqChanged {
				seq, seqErr := u.store.DirectorySeq(txCtx)
				if seqErr != nil {
					return seqErr
				}
				delta, dErr := u.buildConversationSyncDelta(txCtx, seq, store.ConversationRecord{}, false, finalConv)
				if dErr != nil {
					return dErr
				}
				pending = append(pending, delta)
			}
			return nil
		}

		if prev.Membership == contract.MembershipJoined {
			finalConv = prev
			if rightsFromSeed && seedConv != nil && (seedConv.CanPinMessages != prev.CanPinMessages || seedConv.CanDeleteMessages != prev.CanDeleteMessages || seedConv.CanPost != prev.CanPost) {
				canPin := seedConv.CanPinMessages
				canDel := seedConv.CanDeleteMessages
				canPost := seedConv.CanPost
				seqChanged, upErr := u.store.UpdateConversationProfile(txCtx, store.ConversationProfilePatch{
					SessionID:         sessionID,
					CanPinMessages:    &canPin,
					CanDeleteMessages: &canDel,
					CanPost:           &canPost,
					UpdatedAt:         u.now().UnixMilli(),
				})
				if upErr != nil {
					return upErr
				}
				profileRightsChanged = true
				if stored, ok, sErr := u.store.GetConversation(txCtx, sessionID); sErr == nil && ok {
					finalConv = stored
				} else {
					finalConv.CanPinMessages = canPin
					finalConv.CanDeleteMessages = canDel
					finalConv.CanPost = canPost
				}
				if seqChanged {
					seq, seqErr := u.store.DirectorySeq(txCtx)
					if seqErr != nil {
						return seqErr
					}
					delta, dErr := u.buildConversationSyncDelta(txCtx, seq, prev, true, finalConv)
					if dErr != nil {
						return dErr
					}
					pending = append(pending, delta)
				}
			}
			return nil
		}

		patch := store.ConversationProfilePatch{
			SessionID:  sessionID,
			Membership: &joined,
			UpdatedAt:  u.now().UnixMilli(),
		}
		if rightsFromSeed && seedConv != nil {
			canPin := seedConv.CanPinMessages
			canDel := seedConv.CanDeleteMessages
			canPost := seedConv.CanPost
			patch.CanPinMessages = &canPin
			patch.CanDeleteMessages = &canDel
			patch.CanPost = &canPost
		}
		seqChanged, upErr := u.store.UpdateConversationProfile(txCtx, patch)
		if upErr != nil {
			return upErr
		}
		membershipChanged = true

		// R2-4(b): Insert tail hole [prevMax+1, MaxInt32] in the SAME transaction on rejoin;
		// for forums, insert tail hole for all known topics (including General=1) and reset topics_synced_at = 0!
		if prev.IsForum {
			if err := u.store.SetConversationTopicsSyncedAtTx(txCtx, sessionID, 0); err != nil {
				return err
			}
			tids, tErr := u.store.ListTopicThreadIDs(txCtx, sessionID)
			if tErr != nil {
				return tErr
			}
			for _, tid := range tids {
				prevMax, mErr := u.store.MaxStoredMessageID(txCtx, sessionID, msgSubsessionIDForThread(tid))
				if mErr != nil {
					return mErr
				}
				if _, hErr := u.store.InsertHoleTx(txCtx, sessionID, tid, max(1, prevMax+1), store.MaxHistoryMsgID, true); hErr != nil {
					return hErr
				}
			}
		} else {
			prevMax, mErr := u.store.MaxStoredMessageID(txCtx, sessionID, "")
			if mErr != nil {
				return mErr
			}
			if _, hErr := u.store.InsertHoleTx(txCtx, sessionID, 0, max(1, prevMax+1), store.MaxHistoryMsgID, true); hErr != nil {
				return hErr
			}
		}

		stored, ok, sErr := u.store.GetConversation(txCtx, sessionID)
		if sErr != nil {
			return sErr
		}
		if ok {
			finalConv = stored
		} else {
			finalConv = prev
			finalConv.Membership = joined
			if rightsFromSeed && seedConv != nil {
				finalConv.CanPinMessages = seedConv.CanPinMessages
				finalConv.CanDeleteMessages = seedConv.CanDeleteMessages
				finalConv.CanPost = seedConv.CanPost
			}
		}
		if seqChanged {
			seq, seqErr := u.store.DirectorySeq(txCtx)
			if seqErr != nil {
				return seqErr
			}
			delta, dErr := u.buildConversationSyncDelta(txCtx, seq, prev, true, finalConv)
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
	if membershipChanged {
		u.bumpRightsGenAndInvalidate(sessionID)
		u.invalidateSessionInspectorCaches(sessionID)
	} else if profileRightsChanged {
		u.bumpRightsGenAndInvalidate(sessionID)
	}
	u.dirDeltaMu.Unlock()
	if err != nil {
		return store.ConversationRecord{}, err
	}
	if membershipChanged {
		if peer, pErr := tgid.ParseSessionID(sessionID); pErr == nil {
			if asyncTrack {
				u.schedulePostJoinTracking(peer)
			} else if peer.Kind == tgid.KindChannel && u.requireUpstreamWritable() == nil {
				_ = u.backend.TrackChannel(ctx, peer)
			}
		}
		u.emitEvent(ctx, func() (model.Event, error) {
			return morningchannel.NewEvent(contract.EventSessionStateUpdated, map[string]any{
				"sessionID": sessionID,
				"changed":   []string{"membership", "history"},
			})
		})
	} else if profileRightsChanged {
		u.emitSessionStateUpdated(ctx, sessionID, "", []string{"profile"})
	}
	return finalConv, nil
}

// onChannelGap handles gotd updates.ChannelGap synchronously (SPEC v3 §1.2.3 / M4 / NB #3 / Opus R2 §3 #3, #4):
//   - Inserts tail hole(s), persists gap.Messages (skipping deleted rows), punches exact non-missing range,
//     resets topics_synced_at = 0 for forums, all in ONE atomic transaction (retrying transient SQLite errors 3x).
//   - On persistent tx failure: rolls back channel_sync_state.pts to gap.LocalPts, blocks subsequent
//     SetChannelPts for that channel so StopOnApplyError halts cleanly, and triggers OnRestartRequested.
//   - On success: schedules coalesced dialog reconcile and emits M15 history-changed signal.
func (u *UserService) onChannelGap(ctx context.Context, gap mtproto.ChannelGapEvent) {
	if gap.SessionID == "" {
		return
	}
	if len(gap.Users) > 0 {
		_ = u.upsertUsersAndEmitDeltas(ctx, gap.Users)
	}

	retryDelays := []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond}
	var lastErr error
	for attempt := 0; attempt <= len(retryDelays); attempt++ {
		if attempt > 0 {
			time.Sleep(retryDelays[attempt-1])
		}
		lastErr = u.applyChannelGapTx(ctx, gap)
		if lastErr == nil {
			break
		}
	}

	if lastErr != nil {
		// NB #3 + Opus R2 §3 Wave 1b #3: Roll back pts, block subsequent SetChannelPts writes for this channel,
		// and request clean restart so gotd's !diff.Final loop cannot overwrite the rolled-back pts!
		u.logger.Error().Err(lastErr).Int64("channel_id", gap.ChannelID).Int("local_pts", gap.LocalPts).Msg("channel gap tx failed persistently; rolling back pts and blocking writes")
		_ = u.store.RollbackChannelPts(ctx, gap.ChannelID, gap.LocalPts)
		if gap.BlockPts != nil {
			gap.BlockPts(lastErr)
		}
		if u.onRestartRequested != nil {
			u.onRestartRequested(lastErr)
		}
		return
	}

	if u.readReconciler != nil {
		u.readReconciler.ScheduleDialog(gap.SessionID)
	}
	u.scheduleHistoryChangedSignal(gap.SessionID)
}

func (u *UserService) applyChannelGapTx(ctx context.Context, gap mtproto.ChannelGapEvent) error {
	return u.store.WithTx(ctx, func(txCtx context.Context) error {
		conv, exists, gErr := u.store.GetConversation(txCtx, gap.SessionID)
		if gErr != nil {
			return gErr
		}
		if !exists {
			return nil
		}

		// Sort gap.Messages ascending by MsgID (Opus R2 §3 Wave 1b #4: required for forum PunchLiveMessageTx!).
		sortedMsgs := make([]*mapper.MappedMessage, 0, len(gap.Messages))
		for _, mm := range gap.Messages {
			if mm != nil && mm.Message.MsgID > 0 {
				sortedMsgs = append(sortedMsgs, mm)
			}
		}
		slices.SortFunc(sortedMsgs, func(a, b *mapper.MappedMessage) int {
			return cmp.Compare(a.Message.MsgID, b.Message.MsgID)
		})

		if !conv.IsForum {
			prevMax, mErr := u.store.MaxStoredMessageID(txCtx, gap.SessionID, "")
			if mErr != nil {
				return mErr
			}
			if _, hErr := u.store.InsertHoleTx(txCtx, gap.SessionID, 0, max(1, prevMax+1), store.MaxHistoryMsgID, true); hErr != nil {
				return hErr
			}
			var (
				minRawID int64
				maxMsg   *mapper.MappedMessage
				maxMsgID int64
			)
			for _, mm := range sortedMsgs {
				if mm.Message.SessionID != "" && mm.Message.SessionID != gap.SessionID {
					continue
				}
				if minRawID == 0 || mm.Message.MsgID < minRawID {
					minRawID = mm.Message.MsgID
				}
				if mm.Message.MsgID > maxMsgID {
					maxMsgID = mm.Message.MsgID
					maxMsg = mm
				}
				// NB #6: Never resurrect locally deleted rows.
				if ex, exOK, getErr := u.store.GetMessage(txCtx, gap.SessionID, mm.Message.MsgID); getErr != nil {
					return getErr
				} else if exOK && ex.IsDeleted {
					continue
				}
				if _, _, uErr := u.store.UpsertMessage(txCtx, mm.Message); uErr != nil {
					return uErr
				}
			}
			if minRawID > 0 {
				// Punch [minRawID, MaxInt32], leaving exact missing gap [prevMax+1, minRawID-1]!
				if rErr := u.store.RemoveHoleTx(txCtx, gap.SessionID, 0, minRawID, store.MaxHistoryMsgID, true); rErr != nil {
					return rErr
				}
			}
			topID := max(gap.TopMessage, maxMsgID)
			if topID > 0 {
				var tsMS int64
				var preview string
				if maxMsg != nil && maxMsg.Message.MsgID == topID {
					tsMS = maxMsg.Message.TimestampMS
					preview = maxMsg.Conversation.LastMsgPreview
				}
				if uErr := u.store.UpdateConversationLastMessageTx(txCtx, gap.SessionID, topID, tsMS, preview); uErr != nil {
					return uErr
				}
			}
			return nil
		}

		// Forum channel gap: reset topics_synced_at = 0, insert tail holes for General (1) and all known topics,
		// then persist gap.Messages and call PunchLiveMessageTx in ascending MsgID order (Opus R2 §3 Wave 1b #4!).
		if err := u.store.SetConversationTopicsSyncedAtTx(txCtx, gap.SessionID, 0); err != nil {
			return err
		}
		tids, tErr := u.store.ListTopicThreadIDs(txCtx, gap.SessionID)
		if tErr != nil {
			return tErr
		}
		for _, tid := range tids {
			prevMax, mErr := u.store.MaxStoredMessageID(txCtx, gap.SessionID, msgSubsessionIDForThread(tid))
			if mErr != nil {
				return mErr
			}
			if _, hErr := u.store.InsertHoleTx(txCtx, gap.SessionID, tid, max(1, prevMax+1), store.MaxHistoryMsgID, true); hErr != nil {
				return hErr
			}
		}

		var (
			maxMsg   *mapper.MappedMessage
			maxMsgID int64
		)
		for _, mm := range sortedMsgs {
			if mm.Message.SessionID != "" && mm.Message.SessionID != gap.SessionID {
				continue
			}
			if mm.Message.MsgID > maxMsgID {
				maxMsgID = mm.Message.MsgID
				maxMsg = mm
			}
			tid := store.ThreadIDForConversation(true, mm.Message.SubsessionID)
			if ex, exOK, getErr := u.store.GetMessage(txCtx, gap.SessionID, mm.Message.MsgID); getErr != nil {
				return getErr
			} else if exOK && ex.IsDeleted {
				continue
			}
			_, inserted, uErr := u.store.UpsertMessage(txCtx, mm.Message)
			if uErr != nil {
				return uErr
			}
			// Ascending MsgID order ensures the earliest message in each topic punches [id, MaxInt32]
			// and subsequent newer messages fall outside the hole rather than punching isolated points!
			if pErr := u.store.PunchLiveMessageTx(txCtx, gap.SessionID, tid, mm.Message.MsgID, true); pErr != nil {
				return pErr
			}
			internalTopicKey := mm.Message.SubsessionID
			if internalTopicKey == "" {
				internalTopicKey = store.GeneralTopicSubsessionID
			}
			if tErr := u.touchTopicActivity(txCtx, mm.Message, internalTopicKey, mm.Conversation.LastMsgPreview, inserted, false); tErr != nil {
				return tErr
			}
		}
		topID := max(gap.TopMessage, maxMsgID)
		if topID > 0 {
			var tsMS int64
			var preview string
			if maxMsg != nil && maxMsg.Message.MsgID == topID {
				tsMS = maxMsg.Message.TimestampMS
				preview = maxMsg.Conversation.LastMsgPreview
			}
			if uErr := u.store.UpdateConversationLastMessageTx(txCtx, gap.SessionID, topID, tsMS, preview); uErr != nil {
				return uErr
			}
		}
		return nil
	})
}

// onTooLong handles updates.differenceTooLong synchronously (SPEC v3 §1.2.3 / M4):
// inserts tail holes for all joined non-channel conversations (private, bot, group) in ONE atomic tx,
// emits M15 history signals, then schedules a coalesced async SyncDirectory.
func (u *UserService) onTooLong(ctx context.Context) {
	var affected []string
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		sids, sErr := u.store.ListNonChannelJoinedSessionIDs(txCtx)
		if sErr != nil {
			return sErr
		}
		for _, sid := range sids {
			prevMax, mErr := u.store.MaxStoredMessageID(txCtx, sid, "")
			if mErr != nil {
				return mErr
			}
			if _, hErr := u.store.InsertHoleTx(txCtx, sid, 0, max(1, prevMax+1), store.MaxHistoryMsgID, true); hErr != nil {
				return hErr
			}
		}
		affected = sids
		return nil
	})
	if err != nil {
		u.logger.Warn().Err(err).Msg("OnTooLong synchronous hole insertion failed")
		if ctx.Err() == nil && u.onRestartRequested != nil {
			u.onRestartRequested(err)
		}
		return
	}
	for _, sid := range affected {
		u.scheduleHistoryChangedSignal(sid)
	}

	// Schedule one coalesced async SyncDirectory to refresh previews & authoritative unread counts.
	u.tooLongSyncMu.Lock()
	if u.tooLongSyncBusy {
		u.tooLongSyncMu.Unlock()
		return
	}
	u.tooLongSyncBusy = true
	u.tooLongSyncMu.Unlock()

	bgCtx := u.runContext()
	if bgCtx.Err() != nil {
		u.tooLongSyncMu.Lock()
		u.tooLongSyncBusy = false
		u.tooLongSyncMu.Unlock()
		return
	}
	u.gapWG.Add(1)
	go func() {
		defer u.gapWG.Done()
		defer func() {
			u.tooLongSyncMu.Lock()
			u.tooLongSyncBusy = false
			u.tooLongSyncMu.Unlock()
		}()
		if sErr := u.SyncDirectory(bgCtx); sErr != nil && bgCtx.Err() == nil {
			u.logger.Warn().Err(sErr).Msg("post-OnTooLong SyncDirectory failed")
		}
	}()
}

func (u *UserService) applyTopicEvent(ctx context.Context, ev *mapper.TopicEvent) (store.TopicRecord, error) {
	var (
		topic  store.TopicRecord
		exists bool
		err    error
	)
	if ev.SubsessionID == store.GeneralTopicSubsessionID {
		topic, err = u.store.EnsureGeneralTopicRowTx(ctx, ev.SessionID)
		if err != nil {
			return store.TopicRecord{}, err
		}
		exists = topic.SessionID != ""
	} else {
		topic, exists, err = u.store.GetTopic(ctx, ev.SessionID, ev.SubsessionID)
		if err != nil {
			return store.TopicRecord{}, err
		}
	}
	if !exists {
		topic = store.TopicRecord{
			SessionID:    ev.SessionID,
			SubsessionID: ev.SubsessionID,
			AnchorMsgID:  ev.AnchorMsgID,
			CreatedAtMS:  ev.CreatedAtMS,
		}
	}
	if ev.Title != nil {
		topic.Title = *ev.Title
	}
	if ev.IconColor != nil {
		topic.IconColor = *ev.IconColor
	}
	if ev.IconEmojiID != nil {
		topic.IconEmojiID = *ev.IconEmojiID
	}
	if ev.Closed != nil {
		topic.Closed = *ev.Closed
	}
	if ev.Hidden != nil {
		topic.Hidden = *ev.Hidden
	}
	topic.UpdatedAt = u.now().UnixMilli()
	if err := u.store.UpsertTopic(ctx, topic); err != nil {
		return store.TopicRecord{}, err
	}
	return topic, nil
}

func (u *UserService) touchTopicActivity(ctx context.Context, msg store.MessageRecord, internalTopicKey, preview string, inserted, incrementUnread bool) error {
	var anchorID int64
	if internalTopicKey == store.GeneralTopicSubsessionID {
		anchorID = 1
	} else if parsed, _, _ := tgid.ParseTopicSubsessionID(internalTopicKey); parsed > 0 {
		anchorID = int64(parsed)
	}
	_, err := u.store.IncrementTopicActivityTx(ctx, msg.SessionID, internalTopicKey, anchorID, msg.MsgID, msg.TimestampMS, preview, inserted, incrementUnread)
	return err
}

func (u *UserService) isWithinRealtimeWindow(msgTime time.Time) bool {
	if msgTime.IsZero() {
		return false
	}
	age := u.now().Sub(msgTime)
	return age <= realtimeEventWindow && age >= -5*time.Minute
}

// --- Event Queue & N1 sync.delta Conflict Recovery ---

func (u *UserService) buildChannelUpdatedEvent(dirty bool) (model.Event, uint64, bool, bool) {
	u.mu.RLock()
	needSelf := !u.selfIDReported && u.selfProfile != nil && u.selfProfile.ID > 0
	prof := u.selfProfile
	label := u.label
	genBefore := u.stateGen
	u.mu.RUnlock()

	if !dirty && !needSelf {
		return model.Event{}, 0, false, false
	}
	info := model.ChannelInfo{
		Payload: u.channelPayloadJSON(),
	}
	sentSelfID := false
	if prof != nil && prof.ID > 0 {
		selfID := strconv.FormatInt(prof.ID, 10)
		displayName := prof.DisplayName(label)
		info.SelfID = &selfID
		info.DisplayName = &displayName
		if prof.AvatarFileID != "" {
			av := prof.AvatarFileID
			info.AvatarURL = &av
		}
		sentSelfID = true
	} else if label != "" {
		displayName := label
		info.DisplayName = &displayName
	}
	ev, err := morningchannel.ChannelUpdated(info)
	if err != nil {
		return model.Event{}, 0, false, false
	}
	return ev, genBefore, sentSelfID, true
}

func (u *UserService) onChannelUpdatedSent(genBefore uint64, sentSelfID bool) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if sentSelfID {
		u.selfIDReported = true
	}
	return u.stateGen == genBefore
}

func (u *UserService) handleEventResults(ctx context.Context, sent []model.Event, results []model.EventResult) {
	u.deltaRecovery.HandleResults(ctx, sent, results)
}

func (u *UserService) handleEventOverflowResync(ctx context.Context) {
	u.deltaRecovery.HandleOverflow(ctx)
}

// FlushEvents immediately flushes all queued outbound host events without holding any mutex during HTTP I/O.
func (u *UserService) FlushEvents(ctx context.Context) {
	u.events.Flush(ctx)
}

func (u *UserService) emitEvent(_ context.Context, build func() (model.Event, error)) {
	ev, err := build()
	if err != nil {
		return
	}
	u.events.Enqueue(ev)
}

// emitMessageEventIfNotDeleted serializes the final non-deleted DB check and EventBatcher enqueue
// against delete paths under msgEventMu so a late message.created / message.updated (e.g. after
// async Step C hydration) can never be emitted after message.removed for the same message (R2-1).
func (u *UserService) emitMessageEventIfNotDeleted(ctx context.Context, sessionID string, msgID int64, build func() (model.Event, error)) {
	ev, err := build()
	if err != nil {
		return
	}
	u.msgEventMu.Lock()
	rec, ok, getErr := u.store.GetMessage(ctx, sessionID, msgID)
	if getErr != nil || !ok || rec.IsDeleted {
		u.msgEventMu.Unlock()
		return
	}
	u.events.Enqueue(ev)
	u.msgEventMu.Unlock()
}

// emitMessageRemoved enqueues message.removed under msgEventMu after the DB delete has committed,
// establishing a strict total order with emitMessageEventIfNotDeleted (R2-1).
func (u *UserService) emitMessageRemoved(_ context.Context, sessionID, msgIDStr string) {
	ev, err := morningchannel.MessageRemoved(sessionID, msgIDStr)
	if err != nil {
		return
	}
	u.msgEventMu.Lock()
	u.events.Enqueue(ev)
	u.msgEventMu.Unlock()
}

// enqueueSyncDeltas appends an ordered batch of sync.delta events atomically without network I/O.
func (u *UserService) enqueueSyncDeltas(deltas []model.SyncDelta) {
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
	u.events.Enqueue(evs...)
}

// emitSyncDelta delivers a sync.delta event and triggers N1 conflict recovery if morning returns "conflict".
func (u *UserService) emitSyncDelta(_ context.Context, delta model.SyncDelta) {
	u.enqueueSyncDeltas([]model.SyncDelta{delta})
}

func (u *UserService) cancelDeltaRetry() {
	u.deltaRecovery.Clear()
}

// --- Tool Registration ---

func (u *UserService) registerAll() error {
	manifest := defaultUIManifest()
	if u.uiProvider != nil {
		manifest = u.uiProvider.Manifest()
	}
	if err := u.svc.UI(manifest); err != nil {
		return err
	}
	if err := u.svc.Skill(model.SkillSpec{
		Name:        "telegram",
		Title:       "Telegram Channel",
		Description: "Operate Telegram User MTProto chats, contacts, groups, folders, forum topics, history backfill, and media.",
		Content:     userSkillMarkdown,
	}); err != nil {
		return err
	}
	if err := u.svc.Files(http.HandlerFunc(u.serveFiles)); err != nil {
		return err
	}

	// Standard Tier t3 tools
	if err := u.svc.Handle(model.ToolChannelInfo, u.handleChannelInfo); err != nil {
		return err
	}

	sessionListSchema := jsontext.Value(`{
		"type": "object",
		"properties": {
			"filter": {
				"type": "object",
				"properties": {
					"contactID": { "type": "string", "minLength": 1 },
					"groupID": { "type": "string", "minLength": 1 },
					"chatType": { "type": "string", "enum": ["private", "bot", "group", "supergroup", "channel"] },
					"archived": { "type": "boolean" },
					"folderID": { "type": "integer", "minimum": 1 },
					"pinned": { "type": "boolean" }
				},
				"additionalProperties": false
			}
		}
	}`)
	if err := u.svc.Tool(model.ToolSpec{
		Name:        model.ToolSessionList,
		InputSchema: sessionListSchema,
	}, u.handleSessionList); err != nil {
		return err
	}
	if err := u.svc.Handle(model.ToolSessionGet, u.handleSessionGet); err != nil {
		return err
	}
	if err := u.svc.Handle(model.ToolSubsessionGet, u.handleSubsessionGet); err != nil {
		return err
	}
	if err := u.svc.Handle(model.ToolMessageList, u.handleMessageList); err != nil {
		return err
	}
	if err := u.svc.Handle(model.ToolMessageGet, u.handleMessageGet); err != nil {
		return err
	}
	if err := u.svc.Handle(model.ToolMessageSearch, u.handleMessageSearch); err != nil {
		return err
	}
	if err := u.svc.Handle(model.ToolMessageSend, u.handleMessageSend); err != nil {
		return err
	}
	if err := u.svc.Handle(model.ToolFileResolve, u.handleFileResolve); err != nil {
		return err
	}
	// Tier t3 directory & estimation tools
	if err := u.svc.Handle(model.ToolSyncPull, u.handleSyncPull); err != nil {
		return err
	}
	if err := u.svc.Handle(model.ToolContactGet, u.handleContactGet); err != nil {
		return err
	}
	if err := u.svc.Handle(model.ToolGroupGet, u.handleGroupGet); err != nil {
		return err
	}
	if err := u.svc.Handle(model.ToolMessageEstimate, u.handleMessageEstimate); err != nil {
		return err
	}

	return u.registerExtensionTools()
}

func (u *UserService) registerExtensionTools() error {
	// Wave 1 tools
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "account.health",
		Title:       "Account Health",
		Description: "Return live connection state, DC ID, proxy kind, and storage metrics for this Telegram User account.",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{"type":"object","properties":{},"additionalProperties":false}`),
	}, u.handleAccountHealth); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "message.edit",
		Title:       "Edit Message",
		Description: "Edit text or caption of an existing Telegram message.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"messageID": { "type": "string", "minLength": 1 },
				"content": { "type": "string", "minLength": 1 },
				"parseMode": { "type": "string", "enum": ["", "HTML", "Markdown", "MarkdownV2"] },
				"disableLinkPreview": { "type": "boolean" }
			},
			"required": ["sessionID", "messageID", "content"],
			"additionalProperties": false
		}`),
	}, u.handleMessageEdit); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "message.delete",
		Title:       "Delete Messages",
		Description: "Delete one or more Telegram messages in a session.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"messageIDs": { "type": "array", "minItems": 1, "maxItems": 100, "items": { "type": "string", "minLength": 1 } },
				"revoke": { "type": "boolean" }
			},
			"required": ["sessionID", "messageIDs"],
			"additionalProperties": false
		}`),
	}, u.handleMessageDelete); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "message.react",
		Title:       "React to Message",
		Description: "Set or remove a reaction emoji on a Telegram message.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"messageID": { "type": "string", "minLength": 1 },
				"emoji": { "type": "string" },
				"customEmojiID": { "type": "string" },
				"remove": { "type": "boolean" }
			},
			"required": ["sessionID", "messageID"],
			"additionalProperties": false
		}`),
	}, u.handleMessageReact); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "topic.list",
		Title:       "List Forum Topics",
		Description: "List Forum topics for a supergroup session, optionally refreshing via messages.getForumTopics.",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"refresh": { "type": "boolean" },
				"limit": { "type": "integer", "minimum": 1, "maximum": 200 }
			},
			"required": ["sessionID"],
			"additionalProperties": false
		}`),
	}, u.handleTopicList); err != nil {
		return err
	}

	// Wave 2 tools
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "sync.conversation",
		Title:       "Backfill Conversation History",
		Description: "Fetch earlier message history pages for a conversation or forum topic and extend continuous coverage.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"subsessionID": { "type": "string" },
				"maxPages": { "type": "integer", "minimum": 1, "maximum": 50 },
				"refreshMeta": { "type": "boolean" }
			},
			"required": ["sessionID"],
			"additionalProperties": false
		}`),
	}, u.handleSyncConversation); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "folder.list",
		Title:       "List Dialog Folders",
		Description: "List Telegram Dialog Filters (chat folders), optionally refreshing from Telegram.",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"refresh": { "type": "boolean" }
			},
			"additionalProperties": false
		}`),
	}, u.handleFolderList); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "callback.click",
		Title:       "Click Inline Keyboard Callback",
		Description: "Click a Bot inline keyboard callback button via messages.getBotCallbackAnswer.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"messageID": { "type": "string", "minLength": 1 },
				"callbackData": { "type": "string", "minLength": 1 }
			},
			"required": ["sessionID", "messageID", "callbackData"],
			"additionalProperties": false
		}`),
	}, u.handleCallbackClick); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "session.mark_read",
		Title:       "Mark Session Read",
		Description: "Synchronize the read watermark for a session to Telegram.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"subsessionID": { "type": "string" },
				"maxMessageID": { "type": "string" }
			},
			"required": ["sessionID"],
			"additionalProperties": false
		}`),
	}, u.handleSessionMarkRead); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.resolve",
		Title:       "Resolve Telegram Peer",
		Description: "Resolve an @username, t.me link, phone number, or numeric PeerID into a canonical sessionID.",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"query": { "type": "string", "minLength": 1 }
			},
			"required": ["query"],
			"additionalProperties": false
		}`),
	}, u.handlePeerResolve); err != nil {
		return err
	}

	// Wave 3 tools
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "post.comments",
		Title:       "List Broadcast Post Comments",
		Description: "Fetch paginated comments for a broadcast channel post; every returned message belongs to the linked discussion supergroup sessionID (M2).",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"messageID": { "type": "string", "minLength": 1 },
				"before": { "type": "string" },
				"after": { "type": "string" },
				"limit": { "type": "integer", "minimum": 1, "maximum": 100 }
			},
			"required": ["sessionID", "messageID"],
			"additionalProperties": false
		}`),
	}, u.handlePostComments); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "poll.vote",
		Title:       "Vote on Poll",
		Description: "Cast or retract a vote on a Telegram poll message via messages.sendVote.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"messageID": { "type": "string", "minLength": 1 },
				"optionIds": {
					"type": "array",
					"items": { "type": "string", "minLength": 1 }
				}
			},
			"required": ["sessionID", "messageID", "optionIds"],
			"additionalProperties": false
		}`),
	}, u.handlePollVote); err != nil {
		return err
	}

	// Channel View v2 PR #1 tools
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "message.context",
		Title:       "Fetch Message Context Window",
		Description: "Load messages around, older than, or newer than a target anchor message without mutating main timeline coverage.",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"subsessionID": { "type": "string" },
				"messageID": { "type": "string", "minLength": 1 },
				"direction": { "type": "string", "enum": ["around", "older", "newer"] },
				"limit": { "type": "integer", "minimum": 1, "maximum": 100 }
			},
			"required": ["sessionID", "messageID"],
			"additionalProperties": false
		}`),
	}, u.handleMessageContext); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "session.open",
		Title:       "Open Direct Message Session",
		Description: "Resolve a non-min user access hash and open or return a joined direct message session.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"peerID": { "type": "string", "minLength": 1 },
				"sourceSessionID": { "type": "string" },
				"sourceMessageID": { "type": "string" }
			},
			"required": ["peerID"],
			"additionalProperties": false
		}`),
	}, u.handleSessionOpen); err != nil {
		return err
	}

	// Channel View v2 PR #2a read-only inspector tools
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.profile",
		Title:       "Fetch Peer Profile",
		Description: "Fetch full read-only profile details for a user, bot, group, supergroup, or channel (with 60s cache and offline local_cached fallback).",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"peerID": { "type": "string", "minLength": 1 },
				"sourceSessionID": { "type": "string" },
				"sourceMessageID": { "type": "string" },
				"refresh": { "type": "boolean" }
			},
			"required": ["peerID"],
			"additionalProperties": false
		}`),
	}, u.handlePeerProfile); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.presence",
		Title:       "Query In-Memory User Presence",
		Description: "Batch-read in-memory Telegram user online presence for up to 200 userIDs (zero SQLite writes).",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"userIDs": {
					"type": "array",
					"maxItems": 200,
					"items": { "type": "string" }
				}
			},
			"required": ["userIDs"],
			"additionalProperties": false
		}`),
	}, u.handlePeerPresence); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "group.members",
		Title:       "List Group Members",
		Description: "List and paginate members of a group, supergroup, or channel with role/bot/search filtering.",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"filter": { "type": "string", "enum": ["recent", "admins", "bots", "search"] },
				"query": { "type": "string" },
				"offset": { "type": "integer", "minimum": 0 },
				"limit": { "type": "integer", "minimum": 1, "maximum": 200 }
			},
			"required": ["sessionID"],
			"additionalProperties": false
		}`),
	}, u.handleGroupMembers); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.common_groups",
		Title:       "List Common Groups",
		Description: "List groups in common with a Telegram user via messages.getCommonChats.",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"userID": { "type": "string", "minLength": 1 },
				"sourceSessionID": { "type": "string" },
				"sourceMessageID": { "type": "string" },
				"maxID": { "type": "integer", "minimum": 0 },
				"limit": { "type": "integer", "minimum": 1, "maximum": 100 }
			},
			"required": ["userID"],
			"additionalProperties": false
		}`),
	}, u.handlePeerCommonGroups); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.online_count",
		Title:       "Fetch Group Online Count",
		Description: "Fetch live online member count for a group or supergroup (60s per-session memory cache).",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 }
			},
			"required": ["sessionID"],
			"additionalProperties": false
		}`),
	}, u.handlePeerOnlineCount); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.boosts",
		Title:       "Fetch Channel Boosts Status",
		Description: "Fetch read-only Telegram boost level and progress for a supergroup or broadcast channel.",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 }
			},
			"required": ["sessionID"],
			"additionalProperties": false
		}`),
	}, u.handlePeerBoosts); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "message.pinned",
		Title:       "List Pinned Messages",
		Description: "List pinned messages for a session or forum topic (60s cache invalidated by real-time pin updates).",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"subsessionID": { "type": "string" },
				"limit": { "type": "integer", "minimum": 1, "maximum": 50 }
			},
			"required": ["sessionID"],
			"additionalProperties": false
		}`),
	}, u.handleMessagePinned); err != nil {
		return err
	}

	// Channel View v2 PR #2b write action tools (SPEC v2 §4.3)
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.notify_set",
		Title:       "Set Session Notification Mute",
		Description: "Mute or unmute a Telegram session via account.updateNotifySettings.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"muted": { "type": "boolean" },
				"muteUntil": { "type": "integer", "minimum": 0 }
			},
			"required": ["sessionID", "muted"],
			"additionalProperties": false
		}`),
	}, u.handlePeerNotifySet); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "contact.manage",
		Title:       "Add or Delete Contact",
		Description: "Add or remove a Telegram user from the account's address book contacts.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"action": { "type": "string", "enum": ["add", "delete"] },
				"userID": { "type": "string", "minLength": 1 },
				"sourceSessionID": { "type": "string" },
				"sourceMessageID": { "type": "string" },
				"firstName": { "type": "string" },
				"lastName": { "type": "string" },
				"phone": { "type": "string" }
			},
			"required": ["action", "userID"],
			"additionalProperties": false
		}`),
	}, u.handleContactManage); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.block",
		Title:       "Block or Unblock Peer",
		Description: "Block or unblock a Telegram user or bot (optionally restarting a bot via messages.startBot).",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"peerID": { "type": "string", "minLength": 1 },
				"sourceSessionID": { "type": "string" },
				"sourceMessageID": { "type": "string" },
				"blocked": { "type": "boolean" },
				"restartBot": { "type": "boolean" }
			},
			"required": ["peerID", "blocked"],
			"additionalProperties": false
		}`),
	}, u.handlePeerBlock); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "group.invite",
		Title:       "Invite Users to Group",
		Description: "Invite one or more Telegram users to a group, supergroup, or channel with structured privacy skip reporting.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"userIDs": {
					"type": "array",
					"minItems": 1,
					"maxItems": 100,
					"items": { "type": "string", "minLength": 1 }
				}
			},
			"required": ["sessionID", "userIDs"],
			"additionalProperties": false
		}`),
	}, u.handleGroupInvite); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "session.leave",
		Title:       "Leave or Join Group/Channel",
		Description: "Leave a group/supergroup/channel (preserving local history) or join/rejoin a public supergroup/channel.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"action": { "type": "string", "enum": ["leave", "join"] }
			},
			"required": ["sessionID"],
			"additionalProperties": false
		}`),
	}, u.handleSessionLeave); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.report",
		Title:       "Report Peer",
		Description: "Report a Telegram user, bot, group, supergroup, or channel via account.reportPeer.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"peerID": { "type": "string", "minLength": 1 },
				"sourceSessionID": { "type": "string" },
				"sourceMessageID": { "type": "string" },
				"reason": { "type": "string", "enum": ["spam", "violence", "pornography", "child_abuse", "copyright", "fake", "other"] },
				"message": { "type": "string" }
			},
			"required": ["peerID", "reason"],
			"additionalProperties": false
		}`),
	}, u.handlePeerReport); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "message.report",
		Title:       "Report Messages",
		Description: "Run Telegram's multi-step message report flow via messages.report.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"messageIDs": {
					"type": "array",
					"minItems": 1,
					"maxItems": 100,
					"items": { "type": "string", "minLength": 1 }
				},
				"option": { "type": "string" },
				"message": { "type": "string" }
			},
			"required": ["sessionID", "messageIDs"],
			"additionalProperties": false
		}`),
	}, u.handleMessageReport); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "message.forward",
		Title:       "Forward Messages",
		Description: "Forward one or more messages from one Telegram session to another (including out-of-coverage source IDs).",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"fromSessionID": { "type": "string", "minLength": 1 },
				"toSessionID": { "type": "string", "minLength": 1 },
				"toSubsessionID": { "type": "string" },
				"messageIDs": {
					"type": "array",
					"minItems": 1,
					"maxItems": 100,
					"items": { "type": "string", "minLength": 1 }
				}
			},
			"required": ["fromSessionID", "toSessionID", "messageIDs"],
			"additionalProperties": false
		}`),
	}, u.handleMessageForward); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "message.pin",
		Title:       "Pin or Unpin Message",
		Description: "Pin or unpin a message in a Telegram session via messages.updatePinnedMessage.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"messageID": { "type": "string", "minLength": 1 },
				"unpin": { "type": "boolean" },
				"silent": { "type": "boolean" }
			},
			"required": ["sessionID", "messageID"],
			"additionalProperties": false
		}`),
	}, u.handleMessagePin); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.share_contact",
		Title:       "Share Contact Card",
		Description: "Send a Telegram user's contact card (requires non-empty phone number) to a destination session.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"userID": { "type": "string", "minLength": 1 },
				"sourceSessionID": { "type": "string" },
				"sourceMessageID": { "type": "string" },
				"toSessionID": { "type": "string", "minLength": 1 },
				"toSubsessionID": { "type": "string" }
			},
			"required": ["userID", "toSessionID"],
			"additionalProperties": false
		}`),
	}, u.handlePeerShareContact); err != nil {
		return err
	}

	// Channel View v2 PR #3 shared media, in-chat multi-filter search, public peer discovery & audio transcription (SPEC v2 §4.2, §4.3)
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.shared_counts",
		Title:       "Fetch Shared Media Counts",
		Description: "Fetch shared media category counts (media, files, links, music, voice, gifs, polls) via one messages.getSearchCounters RPC (60s cache; local SQLite fallback when offline).",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"subsessionID": { "type": "string" }
			},
			"required": ["sessionID"],
			"additionalProperties": false
		}`),
	}, u.handlePeerSharedCounts); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.shared_media",
		Title:       "List Shared Media",
		Description: "Paginate shared media, photos, videos, files, links, music, voice notes, GIFs, or polls in a session or forum topic without mutating main timeline coverage.",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"subsessionID": { "type": "string" },
				"kind": { "type": "string", "enum": ["media", "photos", "videos", "files", "links", "music", "voice", "gifs", "polls"] },
				"query": { "type": "string" },
				"offsetID": { "oneOf": [{ "type": "integer", "minimum": 0 }, { "type": "string", "pattern": "^[0-9]+$" }] },
				"limit": { "type": "integer", "minimum": 1, "maximum": 50 }
			},
			"required": ["sessionID", "kind"],
			"additionalProperties": false
		}`),
	}, u.handlePeerSharedMedia); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "search.chat",
		Title:       "Search Within Chat",
		Description: "Multi-filter in-chat search combining query text, sender, media kind, pinned, and @mentions with topicTitle enrichment and pre-filter pagination.",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"subsessionID": { "type": "string" },
				"query": { "type": "string" },
				"fromUserID": { "type": "string" },
				"kind": { "type": "string", "enum": ["all", "media", "photos", "videos", "files", "links", "voice", "music", "gifs", "polls"] },
				"pinned": { "type": "boolean" },
				"mentions": { "type": "boolean" },
				"offsetID": { "oneOf": [{ "type": "integer", "minimum": 0 }, { "type": "string", "pattern": "^[0-9]+$" }] },
				"limit": { "type": "integer", "minimum": 1, "maximum": 50 }
			},
			"required": ["sessionID"],
			"additionalProperties": false
		}`),
	}, u.handleSearchChat); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "peer.search_public",
		Title:       "Search Public @username Peers",
		Description: "Search Telegram's global username directory via contacts.search without inserting non-joined peers or bumping directory_seq.",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"query": { "type": "string", "minLength": 2 },
				"limit": { "type": "integer", "minimum": 1, "maximum": 20 }
			},
			"required": ["query"],
			"additionalProperties": false
		}`),
	}, u.handlePeerSearchPublic); err != nil {
		return err
	}
	if err := u.svc.Tool(model.ToolSpec{
		Name:        "audio.transcribe",
		Title:       "Transcribe Voice Message",
		Description: "Transcribe a Telegram voice message via messages.transcribeAudio and persist completed transcripts without mutating coverage.",
		ReadOnly:    false,
		InputSchema: jsontext.Value(`{
			"type": "object",
			"properties": {
				"sessionID": { "type": "string", "minLength": 1 },
				"messageID": { "type": "string", "minLength": 1 }
			},
			"required": ["sessionID", "messageID"],
			"additionalProperties": false
		}`),
	}, u.handleAudioTranscribe); err != nil {
		return err
	}

	return nil
}

// --- Standard Tool Handlers ---

func (u *UserService) channelPayloadJSON() jsontext.Value {
	u.mu.RLock()
	prof := u.selfProfile
	state := u.connectionState
	dirSyncState := u.directorySyncState
	detail := u.stateDetail
	floodUntil := u.floodWaitUntil
	dcID := u.dcID
	u.mu.RUnlock()

	cp := contract.ChannelPayload{
		AccountType:        contract.AccountTypeUser,
		Engine:             contract.EngineMTProtoUser,
		ConnectionState:    state,
		DirectorySyncState: dirSyncState,
		StateDetail:        detail,
		DCID:               dcID,
	}
	if prof != nil {
		cp.Username = prof.Username
		cp.PhoneMasked = prof.PhoneMasked
		cp.Premium = prof.Premium
		if cp.DCID == 0 {
			cp.DCID = prof.DCID
		}
	}
	if !floodUntil.IsZero() && state == contract.ConnectionStateFloodWait {
		cp.FloodWaitUntil = floodUntil.UTC().Format(time.RFC3339)
	}
	raw, _ := json.Marshal(contract.ChannelPayloadEnvelope{Telegram: &cp})
	return raw
}

func (u *UserService) handleChannelInfo(_ context.Context, call *morningchannel.Call) error {
	u.mu.RLock()
	prof := u.selfProfile
	label := u.label
	u.mu.RUnlock()

	displayName := u.accountID
	if prof != nil {
		displayName = prof.DisplayName(label)
	} else if label != "" {
		displayName = label
	}
	info := model.ChannelInfo{
		DisplayName: &displayName,
		Payload:     u.channelPayloadJSON(),
	}
	if prof != nil && prof.ID > 0 {
		sid := strconv.FormatInt(prof.ID, 10)
		info.SelfID = &sid
		if prof.AvatarFileID != "" {
			av := prof.AvatarFileID
			info.AvatarURL = &av
		}
	}
	return call.JSON(info)
}

type userSessionFilterArgs struct {
	ContactID string `json:"contactID,omitempty"`
	GroupID   string `json:"groupID,omitempty"`
	ChatType  string `json:"chatType,omitempty"`
	Archived  *bool  `json:"archived,omitempty"`
	FolderID  *int   `json:"folderID,omitempty"`
	Pinned    *bool  `json:"pinned,omitempty"`
}

func (u *UserService) handleSessionList(ctx context.Context, call *morningchannel.Call) error {
	var q model.PageQuery
	if err := json.Unmarshal(call.Arguments, &q, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid session.list arguments.")
	}
	filterHash, err := q.FilterHash()
	if err != nil {
		return err
	}
	var f userSessionFilterArgs
	if len(q.Filter) > 0 {
		if err := json.Unmarshal(q.Filter, &f, json.RejectUnknownMembers(true)); err != nil {
			return errors.ErrInvalidArgument.New("Invalid session.list filter.")
		}
	}

	convs, err := u.store.ListConversations(ctx, store.ConversationFilter{
		ContactID: f.ContactID,
		GroupID:   f.GroupID,
		ChatType:  f.ChatType,
		Archived:  f.Archived,
		Pinned:    f.Pinned,
	})
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to list conversations.")
	}

	// Optional folderID filtering using stored Telegram dialog filter rules (M16: distinguishes Contacts vs NonContacts).
	if f.FolderID != nil {
		folder, ok, fErr := u.store.GetFolder(ctx, *f.FolderID)
		if fErr != nil {
			return errors.ErrInternal.Wrap(fErr, "Failed to read folder.")
		}
		if !ok {
			convs = nil
		} else {
			contactFlags, cErr := u.store.ListUserContactFlags(ctx)
			if cErr != nil {
				return errors.ErrInternal.Wrap(cErr, "Failed to read user contact flags.")
			}
			convs = filterConversationsByFolder(convs, folder, contactFlags)
		}
	}

	// M9 #2: Single batched SQL for historySync across all listed conversations (zero N+1).
	sids := make([]string, len(convs))
	for i, c := range convs {
		sids[i] = c.SessionID
	}
	summaries, _ := u.store.BatchSessionHistorySummary(ctx, sids, false)

	sessions := make([]model.Session, 0, len(convs))
	posByID := make(map[string]string, len(convs))
	for _, c := range convs {
		if sum, ok := summaries[c.SessionID]; ok {
			c.HistoryExhausted = sum.Exhausted
			c.OldestMessageTimeMS = sum.OldestContinuousTimeMS
		}
		pinnedRank := 1
		if c.Pinned {
			pinnedRank = 0
		}
		invTime := math.MaxInt64 - c.LastMsgTimeMS
		posByID[c.SessionID] = fmt.Sprintf("%d\x1f%010d\x1f%020d\x1f%s", pinnedRank, c.PinnedOrder, invTime, c.SessionID)
		sessions = append(sessions, mapper.ConversationToModelSession(c))
	}
	slices.SortFunc(sessions, func(a, b model.Session) int {
		return cmp.Compare(posByID[a.ID], posByID[b.ID])
	})

	page, err := morningchannel.Page(sessions, q, "sessions:v1:"+filterHash, func(s model.Session) string { return posByID[s.ID] }, 0)
	if err != nil {
		return err
	}
	return call.JSON(model.SessionPage{
		Items:      page.Items,
		Pagination: page.Pagination,
		Total:      page.Total,
	})
}

func filterConversationsByFolder(convs []store.ConversationRecord, folder store.FolderRecord, contactFlags map[string]bool) []store.ConversationRecord {
	inc := make(map[string]bool, len(folder.IncludeSessionIDs)+len(folder.PinnedSessionIDs))
	for _, id := range folder.IncludeSessionIDs {
		inc[id] = true
	}
	for _, id := range folder.PinnedSessionIDs {
		inc[id] = true
	}
	exc := make(map[string]bool, len(folder.ExcludeSessionIDs))
	for _, id := range folder.ExcludeSessionIDs {
		exc[id] = true
	}
	var flags store.FolderFlags
	if folder.FlagsJSON != "" {
		_ = json.Unmarshal([]byte(folder.FlagsJSON), &flags)
	}

	out := make([]store.ConversationRecord, 0, len(convs))
	for _, c := range convs {
		if exc[c.SessionID] {
			continue
		}
		if inc[c.SessionID] {
			out = append(out, c)
			continue
		}
		if flags.ExcludeMuted && c.Muted {
			continue
		}
		if flags.ExcludeRead && c.UnreadCount == 0 {
			continue
		}
		if flags.ExcludeArchived && c.FolderArchive {
			continue
		}
		// M16: Strictly distinguish Contacts (is_contact=1) vs NonContacts (is_contact=0) for private chats!
		isPrivate := c.ChatType == contract.ChatTypePrivate
		peerUID := c.PeerUserID
		if peerUID == "" {
			peerUID = c.SessionID
		}
		isFriend := contactFlags[peerUID]
		match := (flags.Bots && c.ChatType == contract.ChatTypeBot) ||
			(flags.Groups && (c.ChatType == contract.ChatTypeGroup || c.ChatType == contract.ChatTypeSupergroup)) ||
			(flags.Broadcasts && c.ChatType == contract.ChatTypeChannel) ||
			(isPrivate && flags.Contacts && isFriend) ||
			(isPrivate && flags.NonContacts && !isFriend)
		if match {
			out = append(out, c)
		}
	}
	return out
}

func (u *UserService) getBotCommandsForSession(ctx context.Context, conv store.ConversationRecord) []contract.BotCommand {
	switch conv.ChatType {
	case contract.ChatTypeBot, contract.ChatTypeGroup, contract.ChatTypeSupergroup:
	default:
		return nil
	}
	now := u.now()
	u.botCmdMu.RLock()
	if entry, ok := u.botCmdCache[conv.SessionID]; ok {
		ttl := botCommandsCacheTTL
		if entry.isError {
			ttl = botCommandsErrorCacheTTL
		}
		if now.Sub(entry.fetchedAt) < ttl {
			cmds := slices.Clone(entry.commands)
			u.botCmdMu.RUnlock()
			return cmds
		}
	}
	u.botCmdMu.RUnlock()

	u.mu.RLock()
	st := u.connectionState
	u.mu.RUnlock()
	if st == contract.ConnectionStateAuthExpired ||
		st == contract.ConnectionStateFrozen ||
		st == contract.ConnectionStateProxyError ||
		st == contract.ConnectionStateFloodWait {
		return nil
	}

	peer, err := tgid.ParseSessionID(conv.SessionID)
	if err != nil {
		return nil
	}
	switch conv.ChatType {
	case contract.ChatTypeBot:
		if peer.Kind != tgid.KindUser {
			return nil
		}
	case contract.ChatTypeGroup, contract.ChatTypeSupergroup:
		if peer.Kind != tgid.KindChat && peer.Kind != tgid.KindChannel {
			return nil
		}
	default:
		return nil
	}

	fetchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmds, err := u.backend.FetchBotCommands(fetchCtx, peer)
	if err != nil {
		u.logger.Debug().Err(err).Str("session_id", conv.SessionID).Msg("skipping bot commands fetch")
		u.botCmdMu.Lock()
		u.botCmdCache[conv.SessionID] = botCommandsCacheEntry{
			fetchedAt: u.now(),
			isError:   true,
		}
		u.botCmdMu.Unlock()
		return nil
	}

	u.botCmdMu.Lock()
	u.botCmdCache[conv.SessionID] = botCommandsCacheEntry{
		commands:  slices.Clone(cmds),
		fetchedAt: u.now(),
	}
	u.botCmdMu.Unlock()
	return slices.Clone(cmds)
}

func (u *UserService) handleSessionGet(ctx context.Context, call *morningchannel.Call) error {
	var req model.SessionGet
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid session.get arguments.")
	}
	conv, ok, err := u.store.GetConversation(ctx, req.SessionID)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read conversation.")
	}
	if !ok {
		return errors.ErrNotFound.New("Session not found.")
	}
	if summaries, sErr := u.store.BatchSessionHistorySummary(ctx, []string{conv.SessionID}, false); sErr == nil {
		if sum, found := summaries[conv.SessionID]; found {
			conv.HistoryExhausted = sum.Exhausted
			conv.OldestMessageTimeMS = sum.OldestContinuousTimeMS
		}
	}
	// NB #4: Opening a session with unreadCount > 0 schedules a coalesced lightweight reconcile.
	if conv.UnreadCount > 0 && u.requireUpstreamWritable() == nil && u.readReconciler != nil {
		u.readReconciler.ScheduleDialogIfDue(conv.SessionID, 15*time.Second)
	}
	botCmds := u.getBotCommandsForSession(ctx, conv)
	return call.JSON(mapper.ConversationToModelSessionWithBotCommands(conv, botCmds))
}

func (u *UserService) handleSubsessionGet(ctx context.Context, call *morningchannel.Call) error {
	var req model.SubsessionGet
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid subsession.get arguments.")
	}
	if req.SubsessionID == store.GeneralTopicSubsessionID {
		return errors.ErrNotFound.New("Subsession not found.")
	}
	topic, ok, err := u.store.GetTopic(ctx, req.SessionID, req.SubsessionID)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read subsession.")
	}
	if !ok {
		return errors.ErrNotFound.New("Subsession not found.")
	}
	return call.JSON(mapper.TopicToModelSubsession(topic))
}

func (u *UserService) hydrateMessageList(ctx context.Context, sessionID, sessionName string, records []store.MessageRecord, isRemote bool) []model.Message {
	return u.hydrateMessageListWithMode(ctx, sessionID, sessionName, records, isRemote, false)
}

func (u *UserService) hydrateMessageListWithMode(ctx context.Context, sessionID, sessionName string, records []store.MessageRecord, isRemote bool, asyncRemoteReplies bool) []model.Message {
	return u.hydrateMessageListCore(ctx, sessionID, sessionName, records, isRemote, asyncRemoteReplies, nil)
}

func (u *UserService) hydrateMessageListCore(ctx context.Context, sessionID, sessionName string, records []store.MessageRecord, isRemote bool, asyncRemoteReplies bool, deferBackfill *func()) []model.Message {
	if len(records) == 0 {
		return []model.Message{}
	}
	u.mu.RLock()
	var selfID, selfAvatar, selfUser string
	if u.selfProfile != nil {
		if u.selfProfile.ID > 0 {
			selfID = strconv.FormatInt(u.selfProfile.ID, 10)
		}
		selfAvatar = u.selfProfile.AvatarFileID
		selfUser = u.selfProfile.Username
	}
	u.mu.RUnlock()

	var (
		fetchMissing func(ctx context.Context, targetIDs []int64) (mtproto.FetchMessagesResult, error)
		onMissing    func(missingTargetIDs []int64, referencers []store.MessageRecord)
	)
	if u.requireUpstreamWritable() == nil && sessionID != "" {
		if peer, pErr := tgid.ParseSessionID(sessionID); pErr == nil {
			if asyncRemoteReplies && !isRemote {
				onMissing = func(missingTargetIDs []int64, referencers []store.MessageRecord) {
					idsCopy := append([]int64(nil), missingTargetIDs...)
					refsCopy := append([]store.MessageRecord(nil), referencers...)
					launch := func() {
						u.scheduleReplyTargetBackfill(sessionID, sessionName, peer, selfID, idsCopy, refsCopy)
					}
					if deferBackfill != nil {
						*deferBackfill = launch
					} else {
						launch()
					}
				}
			} else {
				fetchMissing = func(fCtx context.Context, targetIDs []int64) (mtproto.FetchMessagesResult, error) {
					return u.backend.FetchMessagesByIDs(fCtx, peer, targetIDs)
				}
			}
		}
	}

	return hydrateMessageRecords(ctx, hydrateOptions{
		Store:               u.store,
		SessionID:           sessionID,
		SessionName:         sessionName,
		SelfID:              selfID,
		SelfAvatar:          selfAvatar,
		SelfUser:            selfUser,
		IsRemote:            isRemote,
		FetchMissingTargets: fetchMissing,
		OnMissingTargets:    onMissing,
		SaveRemoteUsers:     u.upsertUsersAndEmitDeltas,
		IsNegCached:         u.isReplyTargetNegCached,
		MarkNegCached:       u.markReplyTargetNegCached,
	}, records)
}

func (u *UserService) scheduleReplyTargetBackfill(sessionID, sessionName string, peer tgid.Peer, selfID string, missingTargetIDs []int64, referencers []store.MessageRecord) {
	if sessionID == "" || len(missingTargetIDs) == 0 || len(referencers) == 0 {
		return
	}
	bgCtx := u.runContext()
	if bgCtx.Err() != nil || u.requireUpstreamWritable() != nil {
		return
	}

	refsByTarget := make(map[int64][]store.MessageRecord, len(missingTargetIDs))
	for _, rec := range referencers {
		refsByTarget[rec.ReplyToMsgID] = append(refsByTarget[rec.ReplyToMsgID], rec)
	}

	toFetch := make([]int64, 0, len(missingTargetIDs))
	u.replyBackfillMu.Lock()
	for _, tid := range missingTargetIDs {
		key := sessionID + ":" + strconv.FormatInt(tid, 10)
		if existing, busy := u.replyBackfillInFlight[key]; busy {
			u.replyBackfillInFlight[key] = append(existing, refsByTarget[tid]...)
			continue
		}
		u.replyBackfillInFlight[key] = append([]store.MessageRecord(nil), refsByTarget[tid]...)
		toFetch = append(toFetch, tid)
	}
	u.replyBackfillMu.Unlock()

	if len(toFetch) == 0 {
		return
	}

	u.gapWG.Add(1)
	go func() {
		defer u.gapWG.Done()
		cleaned := false
		clearInFlight := func() {
			if cleaned {
				return
			}
			cleaned = true
			u.replyBackfillMu.Lock()
			for _, tid := range toFetch {
				delete(u.replyBackfillInFlight, sessionID+":"+strconv.FormatInt(tid, 10))
			}
			u.replyBackfillMu.Unlock()
		}
		defer clearInFlight()

		fetchCtx, cancel := context.WithTimeout(bgCtx, replyRemoteTimeout)
		res, fErr := u.backend.FetchMessagesByIDs(fetchCtx, peer, toFetch)
		cancel()
		if fErr != nil || bgCtx.Err() != nil {
			return
		}

		if len(res.Users) > 0 {
			_ = u.upsertUsersAndEmitDeltas(bgCtx, res.Users)
		}

		remoteTargets := make(map[int64]store.MessageRecord, len(res.Messages))
		userIDs := make([]string, 0, len(res.Messages))
		convIDs := make([]string, 0)
		for id, mm := range res.Messages {
			if mm == nil {
				continue
			}
			remoteTargets[id] = mm.Message
			if mm.Message.SenderID != "" {
				if strings.HasPrefix(mm.Message.SenderID, "-") {
					convIDs = append(convIDs, mm.Message.SenderID)
				} else {
					userIDs = append(userIDs, mm.Message.SenderID)
				}
			}
		}

		remoteDeletedIDs := make(map[int64]bool, len(res.MissingIDs))
		for _, mid := range res.MissingIDs {
			remoteDeletedIDs[mid] = true
			u.markReplyTargetNegCached(sessionID, mid)
		}

		if len(remoteTargets) == 0 && len(remoteDeletedIDs) == 0 {
			return
		}

		users := map[string]store.UserRecord{}
		if len(userIDs) > 0 {
			if fetched, err := u.store.GetUsersByIDs(bgCtx, userIDs); err == nil {
				users = fetched
			}
		}
		convs := map[string]store.ConversationRecord{}
		if len(convIDs) > 0 {
			if fetched, err := u.store.GetConversationsByIDs(bgCtx, convIDs); err == nil {
				convs = fetched
			}
		}

		drainRefs := func(removeKeys bool) []store.MessageRecord {
			u.replyBackfillMu.Lock()
			defer u.replyBackfillMu.Unlock()
			var batch []store.MessageRecord
			for _, tid := range toFetch {
				key := sessionID + ":" + strconv.FormatInt(tid, 10)
				if refs := u.replyBackfillInFlight[key]; len(refs) > 0 {
					batch = append(batch, refs...)
				}
				if removeKeys {
					delete(u.replyBackfillInFlight, key)
				} else {
					u.replyBackfillInFlight[key] = nil
				}
			}
			if removeKeys {
				cleaned = true
			}
			return batch
		}

		seenUpdated := make(map[int64]struct{})
		updatedMsgIDs := make([]int64, 0)
		applyRefs := func(refs []store.MessageRecord) {
			seenRef := make(map[int64]struct{}, len(refs))
			for _, rec := range refs {
				if _, dup := seenRef[rec.MsgID]; dup {
					continue
				}
				seenRef[rec.MsgID] = struct{}{}
				var (
					ref      contract.ReplyRef
					resolved bool
				)
				if target, ok := remoteTargets[rec.ReplyToMsgID]; ok {
					ref = buildReplyRefFromTarget(rec, target, users, convs, selfID)
					resolved = true
				} else if remoteDeletedIDs[rec.ReplyToMsgID] {
					ref = contract.ReplyRef{
						MessageID:     strconv.FormatInt(rec.ReplyToMsgID, 10),
						Deleted:       true,
						IsQuote:       rec.ReplyToIsQuote,
						Snippet:       rec.QuoteText,
						QuoteOffset:   rec.ReplyToQuoteOffset,
						QuoteEntities: parseQuoteEntitiesJSON(rec.ReplyToQuoteEntitiesJSON),
					}
					resolved = true
				}
				if !resolved {
					continue
				}
				snapRaw, err := mapper.MarshalReplySnapshotJSON(ref)
				if err != nil {
					continue
				}
				if updated, _, uErr := u.store.UpdateMessageReplySnapshotIfPending(bgCtx, sessionID, rec.MsgID, rec.ReplyToMsgID, snapRaw); uErr == nil && updated {
					if _, dup := seenUpdated[rec.MsgID]; !dup {
						seenUpdated[rec.MsgID] = struct{}{}
						updatedMsgIDs = append(updatedMsgIDs, rec.MsgID)
					}
				}
			}
		}

		// Persist snapshots while keys stay marked in-flight, then drain any late-joined referencers and release keys.
		applyRefs(drainRefs(false))
		if extra := drainRefs(true); len(extra) > 0 {
			applyRefs(extra)
		}

		if len(updatedMsgIDs) == 0 || bgCtx.Err() != nil {
			return
		}

		reloadedMap, err := u.store.GetMessagesByIDs(bgCtx, sessionID, updatedMsgIDs)
		if err != nil || len(reloadedMap) == 0 {
			return
		}
		reloaded := make([]store.MessageRecord, 0, len(reloadedMap))
		for _, rec := range reloadedMap {
			if rec.Visible && !rec.IsDeleted {
				reloaded = append(reloaded, rec)
			}
		}
		if len(reloaded) == 0 {
			return
		}
		sortMessageRecordsAsc(reloaded)

		u.mu.RLock()
		var selfAvatar, selfUser string
		if u.selfProfile != nil {
			selfAvatar = u.selfProfile.AvatarFileID
			selfUser = u.selfProfile.Username
		}
		u.mu.RUnlock()

		hydrated := hydrateMessageRecords(bgCtx, hydrateOptions{
			Store:       u.store,
			SessionID:   sessionID,
			SessionName: sessionName,
			SelfID:      selfID,
			SelfAvatar:  selfAvatar,
			SelfUser:    selfUser,
		}, reloaded)
		for i, m := range hydrated {
			msgCopy := m
			var msgID int64
			if i < len(reloaded) {
				msgID = reloaded[i].MsgID
			} else {
				msgID, _ = strconv.ParseInt(m.ID, 10, 64)
			}
			u.emitMessageEventIfNotDeleted(bgCtx, sessionID, msgID, func() (model.Event, error) {
				return morningchannel.MessageUpdated(msgCopy)
			})
		}
	}()
}

const videoThumbBackfillTimeout = 15 * time.Second

type videoThumbBackfillCandidate struct {
	msgID      int64
	editDateMS int64
	mediaURL   string
	mediaIdx   int
	mediaItems []model.Media
}

// scheduleVideoThumbBackfill queues a deduplicated background MTProto lookup for legacy
// non-deleted video messages on the served page whose Media has no Thumbnail (SPEC v2.1 §3.2 MF-13).
// Each (sessionID, msgID) is attempted at most once per process lifetime after a real MTProto response;
// updates use Store.UpdateMessageMediaThumbIfUnchanged and coalesce to at most 1 refresh event per page.
func (u *UserService) scheduleVideoThumbBackfill(sessionID, sessionName string, records []store.MessageRecord) {
	if sessionID == "" || len(records) == 0 || u.backend == nil || u.requireUpstreamWritable() != nil {
		return
	}
	u.mu.RLock()
	connected := u.connectionState == contract.ConnectionStateConnected
	u.mu.RUnlock()
	if !connected {
		return
	}
	bgCtx := u.runContext()
	if bgCtx.Err() != nil {
		return
	}
	peer, err := tgid.ParseSessionID(sessionID)
	if err != nil {
		return
	}

	var (
		candidates []videoThumbBackfillCandidate
		msgIDs     []int64
	)

	u.videoThumbMu.Lock()
	for _, rec := range records {
		if !rec.Visible || rec.IsDeleted || rec.MsgID <= 0 || rec.MediaJSON == "" || rec.MediaJSON == "[]" {
			continue
		}
		var items []model.Media
		if uErr := json.Unmarshal([]byte(rec.MediaJSON), &items); uErr != nil || len(items) == 0 {
			continue
		}
		idx := -1
		for i, item := range items {
			if item.Type == model.MediaTypeVideo && item.URL != "" && item.Thumbnail == "" {
				idx = i
				break
			}
		}
		if idx < 0 {
			continue
		}
		key := sessionID + ":" + strconv.FormatInt(rec.MsgID, 10)
		if u.videoThumbAttempted.Has(key) {
			continue
		}
		if _, busy := u.videoThumbInFlight[key]; busy {
			continue
		}
		u.videoThumbInFlight[key] = struct{}{}
		candidates = append(candidates, videoThumbBackfillCandidate{
			msgID:      rec.MsgID,
			editDateMS: rec.EditDateMS,
			mediaURL:   items[idx].URL,
			mediaIdx:   idx,
			mediaItems: items,
		})
		msgIDs = append(msgIDs, rec.MsgID)
	}
	u.videoThumbMu.Unlock()

	if len(candidates) == 0 {
		return
	}

	u.gapWG.Add(1)
	go func() {
		defer u.gapWG.Done()
		defer func() {
			u.videoThumbMu.Lock()
			for _, mid := range msgIDs {
				delete(u.videoThumbInFlight, sessionID+":"+strconv.FormatInt(mid, 10))
			}
			u.videoThumbMu.Unlock()
		}()

		fetchCtx, cancel := context.WithTimeout(bgCtx, videoThumbBackfillTimeout)
		res, fErr := u.backend.FetchMessagesByIDs(fetchCtx, peer, msgIDs)
		cancel()
		if fErr != nil || bgCtx.Err() != nil {
			// Transient/offline error: do NOT permanently negative-cache so reconnect can retry.
			return
		}

		// Real MTProto response received: record every queried (sessionID, msgID) in bounded negative LRU
		// so videos genuinely lacking covers on Telegram are not repeatedly re-queried.
		for _, mid := range msgIDs {
			u.videoThumbAttempted.Set(sessionID+":"+strconv.FormatInt(mid, 10), struct{}{})
		}

		var updatedIDs []int64
		for _, cand := range candidates {
			mm := res.Messages[cand.msgID]
			if mm == nil || mm.Message.MediaJSON == "" || mm.Message.MediaJSON == "[]" {
				continue
			}
			// M1: Reject remote message if it was edited after our local snapshot.
			if mm.Message.EditDateMS != cand.editDateMS {
				continue
			}
			var fetchedItems []model.Media
			if uErr := json.Unmarshal([]byte(mm.Message.MediaJSON), &fetchedItems); uErr != nil || len(fetchedItems) == 0 {
				continue
			}
			// M1: Only accept a thumbnail matching the exact local video media identity (URL).
			var newThumb string
			for _, fItem := range fetchedItems {
				if fItem.Type == model.MediaTypeVideo && fItem.URL == cand.mediaURL && fItem.Thumbnail != "" {
					newThumb = fItem.Thumbnail
					break
				}
			}
			if newThumb == "" {
				continue
			}
			patched := append([]model.Media(nil), cand.mediaItems...)
			patched[cand.mediaIdx].Thumbnail = newThumb
			newMediaRaw, mErr := json.Marshal(patched)
			if mErr != nil {
				continue
			}
			updated, uErr := u.store.UpdateMessageMediaThumbIfUnchanged(
				bgCtx,
				sessionID,
				cand.msgID,
				cand.editDateMS,
				cand.mediaURL,
				string(newMediaRaw),
			)
			if uErr == nil && updated {
				updatedIDs = append(updatedIDs, cand.msgID)
			}
		}

		if len(updatedIDs) == 0 || bgCtx.Err() != nil {
			return
		}

		// Emit a hydrated message.updated event for every updated non-deleted visible message
		// so the frontend can patch each cached video thumbnail in place; EventBatcher coalesces
		// the burst into one HTTP batch.
		slices.Sort(updatedIDs)
		for i := len(updatedIDs) - 1; i >= 0; i-- {
			mid := updatedIDs[i]
			rec, ok, gErr := u.store.GetMessage(bgCtx, sessionID, mid)
			if gErr != nil || !ok || !rec.Visible || rec.IsDeleted {
				continue
			}
			hydrated := u.hydrateMessageList(bgCtx, sessionID, sessionName, []store.MessageRecord{rec}, false)
			if len(hydrated) == 0 {
				continue
			}
			msgCopy := hydrated[0]
			u.emitMessageEventIfNotDeleted(bgCtx, sessionID, mid, func() (model.Event, error) {
				return morningchannel.MessageUpdated(msgCopy)
			})
		}
	}()
}

// upsertUsersAndEmitDeltas persists users discovered by remote read paths (message.context,
// message.react out-of-coverage fetch, Step C reply backfill) inside dirDeltaMu so every
// directory_seq increment produces a contiguous sync.delta event without gaps (M5 / §2.4).
func (u *UserService) upsertUsersAndEmitDeltas(ctx context.Context, users []store.UserRecord) error {
	if len(users) == 0 {
		return nil
	}
	u.observeUserRecordsBotPresence(users)
	var pending []model.SyncDelta
	u.dirDeltaMu.Lock()
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		for _, usr := range users {
			if usr.UserID == "" {
				continue
			}
			seqChanged, upErr := u.store.UpsertUser(txCtx, usr)
			if upErr != nil {
				return upErr
			}
			if !seqChanged {
				continue
			}
			seq, seqErr := u.store.DirectorySeq(txCtx)
			if seqErr != nil {
				return seqErr
			}
			storedUser, ok, getErr := u.store.GetUser(txCtx, usr.UserID)
			if getErr != nil {
				return getErr
			}
			if !ok {
				storedUser = usr
			}
			delta, dErr := u.buildUserSyncDelta(txCtx, seq, storedUser)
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
	u.dirDeltaMu.Unlock()
	if err != nil {
		return err
	}
	return nil
}

func (u *UserService) isReplyTargetNegCached(sessionID string, msgID int64) bool {
	key := sessionID + ":" + strconv.FormatInt(msgID, 10)
	ts, ok := u.replyNegCache.Get(key)
	if !ok {
		return false
	}
	if u.now().Sub(ts) >= replyNegCacheTTL {
		u.replyNegCache.Delete(key)
		return false
	}
	return true
}

func (u *UserService) markReplyTargetNegCached(sessionID string, msgID int64) {
	key := sessionID + ":" + strconv.FormatInt(msgID, 10)
	u.replyNegCache.Set(key, u.now())
}

func (u *UserService) cascadeReplyDeletions(ctx context.Context, isChannelBox bool, deletedSessionID string, deletedMsgIDs []int64) {
	affected, err := u.store.MarkReplyTargetsDeleted(ctx, isChannelBox, deletedSessionID, deletedMsgIDs)
	if err != nil || len(affected) == 0 {
		return
	}
	bySession := make(map[string][]store.MessageRecord)
	for _, rec := range affected {
		bySession[rec.SessionID] = append(bySession[rec.SessionID], rec)
	}
	for sid, recs := range bySession {
		conv, _, _ := u.store.GetConversation(ctx, sid)
		hydrated := u.hydrateMessageList(ctx, sid, conv.Title, recs, false)
		for i, m := range hydrated {
			msgCopy := m
			var msgID int64
			if i < len(recs) {
				msgID = recs[i].MsgID
			} else {
				msgID, _ = strconv.ParseInt(m.ID, 10, 64)
			}
			u.emitMessageEventIfNotDeleted(ctx, sid, msgID, func() (model.Event, error) {
				return morningchannel.MessageUpdated(msgCopy)
			})
		}
	}
}

func (u *UserService) handleMessageGet(ctx context.Context, call *morningchannel.Call) error {
	var req model.MessageGet
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.get arguments.")
	}
	msgID, err := strconv.ParseInt(req.MessageID, 10, 64)
	if err != nil || msgID <= 0 {
		return errors.ErrInvalidArgument.New("Invalid messageID.")
	}
	rec, ok, err := u.store.GetMessage(ctx, req.SessionID, msgID)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read message.")
	}
	if !ok || !rec.Visible || rec.IsDeleted {
		return errors.ErrNotFound.New("Message not found.")
	}
	conv, _, _ := u.store.GetConversation(ctx, req.SessionID)
	hydrated := u.hydrateMessageList(ctx, req.SessionID, conv.Title, []store.MessageRecord{rec}, false)
	if len(hydrated) == 1 {
		return call.JSON(hydrated[0])
	}
	return call.JSON(mapper.RecordToModelMessageWithAvatar(rec, conv.Title, u.lookupSingleSenderAvatar(ctx, rec.SenderID, rec.IsSelf)))
}

func (u *UserService) lookupSingleSenderAvatar(ctx context.Context, senderID string, isSelf bool) string {
	if isSelf && !strings.HasPrefix(senderID, "-") {
		u.mu.RLock()
		prof := u.selfProfile
		u.mu.RUnlock()
		if prof != nil && prof.AvatarFileID != "" {
			return prof.AvatarFileID
		}
	}
	if senderID == "" {
		return ""
	}
	if strings.HasPrefix(senderID, "-") {
		if conv, ok, err := u.store.GetConversation(ctx, senderID); err == nil && ok && conv.AvatarFileID != "" {
			return conv.AvatarFileID
		}
		return ""
	}
	if usr, ok, err := u.store.GetUser(ctx, senderID); err == nil && ok && usr.AvatarFileID != "" {
		return usr.AvatarFileID
	}
	return ""
}

func (u *UserService) lookupSenderAvatars(ctx context.Context, records []store.MessageRecord) map[string]string {
	out := make(map[string]string)
	if len(records) == 0 {
		return out
	}
	u.mu.RLock()
	selfAvatar := ""
	selfID := ""
	if u.selfProfile != nil {
		selfAvatar = u.selfProfile.AvatarFileID
		if u.selfProfile.ID > 0 {
			selfID = strconv.FormatInt(u.selfProfile.ID, 10)
		}
	}
	u.mu.RUnlock()
	if selfID != "" && selfAvatar != "" {
		out[selfID] = selfAvatar
	}
	userIDs := make([]string, 0, len(records))
	convIDs := make([]string, 0)
	for _, rec := range records {
		if rec.SenderID == "" {
			continue
		}
		if strings.HasPrefix(rec.SenderID, "-") {
			convIDs = append(convIDs, rec.SenderID)
		} else {
			userIDs = append(userIDs, rec.SenderID)
		}
	}
	if len(userIDs) > 0 {
		if users, err := u.store.GetUsersByIDs(ctx, userIDs); err == nil {
			for uid, usr := range users {
				if usr.AvatarFileID != "" {
					out[uid] = usr.AvatarFileID
				}
			}
		}
	}
	if len(convIDs) > 0 {
		if convs, err := u.store.GetConversationsByIDs(ctx, convIDs); err == nil {
			for cid, conv := range convs {
				if conv.AvatarFileID != "" {
					out[cid] = conv.AvatarFileID
				}
			}
		}
	}
	return out
}

func (u *UserService) handleMessageSearch(ctx context.Context, call *morningchannel.Call) error {
	var req model.MessageSearchQuery
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.search arguments.")
	}
	startTime, endTime, err := req.TimeRange()
	if err != nil {
		return errors.ErrInvalidArgument.New(err.Error())
	}
	var startMS, endMS int64
	if !startTime.IsZero() {
		startMS = startTime.UnixMilli()
	}
	if !endTime.IsZero() {
		endMS = endTime.UnixMilli()
	}

	records, err := u.store.SearchMessagesFiltered(ctx, req.Keyword, req.SessionID, req.SubsessionID, req.SenderID, req.Type, startMS, endMS)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to search messages.")
	}

	sessionNames := make(map[string]string)
	recByKey := make(map[string]store.MessageRecord, len(records))
	msgs := make([]model.Message, 0, len(records))
	posByKey := make(map[string]string, len(records))
	for _, rec := range records {
		name, ok := sessionNames[rec.SessionID]
		if !ok {
			conv, _, _ := u.store.GetConversation(ctx, rec.SessionID)
			name = conv.Title
			sessionNames[rec.SessionID] = name
		}
		idStr := strconv.FormatInt(rec.MsgID, 10)
		key := rec.SessionID + "\x1f" + idStr
		recByKey[key] = rec
		posByKey[key] = fmt.Sprintf("%020d\x1f%s\x1f%020d", rec.TimestampMS, rec.SessionID, rec.MsgID)
		msgs = append(msgs, model.Message{ID: idStr, SessionID: rec.SessionID})
	}
	slices.SortFunc(msgs, func(a, b model.Message) int {
		return cmp.Compare(posByKey[a.SessionID+"\x1f"+a.ID], posByKey[b.SessionID+"\x1f"+b.ID])
	})

	scope := fmt.Sprintf("search:v1:%s|%s|%s|%s|%s|%s|%s",
		req.Keyword, req.SessionID, req.SubsessionID, req.SenderID, req.Start, req.End, req.Type)
	page, err := morningchannel.Page(msgs, model.PageQuery{
		After:  req.After,
		Before: req.Before,
		Limit:  req.Limit,
	}, scope, func(m model.Message) string { return posByKey[m.SessionID+"\x1f"+m.ID] }, 0)
	if err != nil {
		return err
	}
	hydratedItems := make([]model.Message, len(page.Items))
	bySessionIdx := make(map[string][]int)
	bySessionRecs := make(map[string][]store.MessageRecord)
	for i, stub := range page.Items {
		rec := recByKey[stub.SessionID+"\x1f"+stub.ID]
		bySessionIdx[rec.SessionID] = append(bySessionIdx[rec.SessionID], i)
		bySessionRecs[rec.SessionID] = append(bySessionRecs[rec.SessionID], rec)
	}
	for sid, recs := range bySessionRecs {
		hydrated := u.hydrateMessageList(ctx, sid, sessionNames[sid], recs, false)
		for j, idx := range bySessionIdx[sid] {
			if j < len(hydrated) {
				hydratedItems[idx] = hydrated[j]
			}
		}
	}
	page.Items = hydratedItems

	return call.JSON(model.MessagePage{
		Items:      page.Items,
		Pagination: page.Pagination,
		Total:      page.Total,
	})
}

func (u *UserService) handleMessageSend(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req model.SendRequest
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.send arguments.")
	}
	if req.SubsessionID != "" && req.AnchorMessageID != "" {
		return errors.ErrInvalidArgument.New("subsessionID and anchorMessageID are mutually exclusive.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid Telegram sessionID.")
	}
	subsessionID := req.SubsessionID
	if subsessionID != "" {
		if _, _, err := tgid.ParseTopicSubsessionID(subsessionID); err != nil {
			return errors.ErrInvalidArgument.New("Invalid subsessionID.")
		}
	} else if req.AnchorMessageID != "" {
		aid, parseErr := strconv.ParseInt(req.AnchorMessageID, 10, 64)
		if parseErr != nil || aid <= 0 {
			return errors.ErrInvalidArgument.New("Invalid anchorMessageID.")
		}
		if sub, subErr := tgid.FormatTopicSubsessionID(int(aid)); subErr == nil {
			subsessionID = sub
		}
	}

	var opts sendOptions
	if len(req.Options) > 0 {
		if err := json.Unmarshal(req.Options, &opts); err != nil {
			return errors.ErrInvalidArgument.New("Invalid send options.")
		}
	}

	// Pre-validate ALL content blocks before sending (M9 + R6 + SPEC v2 §3.3 quote validation).
	if err := validateSendQuote(opts.Quote, req.Contents); err != nil {
		return err
	}
	replyIDs := make([]int64, len(req.Contents))
	for i, c := range req.Contents {
		if len(c.Media) > botapi.MaxMediaGroupItems {
			return errors.ErrInvalidArgument.Newf("Content block %d has %d media attachments; Telegram albums support at most %d.", i, len(c.Media), botapi.MaxMediaGroupItems)
		}
		if len(c.Media) == 0 && strings.TrimSpace(c.Content) == "" {
			return errors.ErrInvalidArgument.Newf("Content block %d has empty text and no media.", i)
		}
		if c.ReplyToMessageID != "" {
			rid, parseErr := strconv.ParseInt(c.ReplyToMessageID, 10, 64)
			if parseErr != nil || rid <= 0 {
				return errors.ErrInvalidArgument.Newf("Invalid replyToMessageID in block %d.", i)
			}
			replyIDs[i] = rid
		}
		for j, m := range c.Media {
			if strings.TrimSpace(m.URL) == "" {
				return errors.ErrInvalidArgument.Newf("Content block %d media %d has empty URL.", i, j)
			}
			if m.Size > media.MaxMTProtoDownloadBytes {
				return errors.ErrInvalidArgument.Newf("Content block %d media %d exceeds 2 GiB MTProto upload limit.", i, j)
			}
		}
	}

	execCtx := morningchannel.Detach(ctx)
	sentMessages := make([]model.Message, 0, len(req.Contents))
	var albumMessageIDs []string

	failWithPartial := func(rawErr error) error {
		var partial any
		if len(sentMessages) > 0 {
			partial = model.SendResult{
				Messages: sentMessages,
				Data:     mapper.BuildAlbumSendData(albumMessageIDs),
			}
		}
		return u.failUserCall(call, rawErr, partial)
	}

	for idx, c := range req.Contents {
		replyTo := replyIDs[idx]
		switch {
		case len(c.Media) == 0:
			mapped, sendErr := u.backend.SendText(execCtx, mtproto.SendTextRequest{
				Peer:               peer,
				SubsessionID:       subsessionID,
				ReplyToMsgID:       replyTo,
				Quote:              opts.Quote,
				Text:               c.Content,
				ParseMode:          opts.ParseMode,
				DisableLinkPreview: opts.DisableLinkPreview,
			})
			if sendErr != nil {
				return failWithPartial(sendErr)
			}
			mMsg, pErr := u.persistSentMapped(execCtx, mapped)
			if pErr != nil {
				sentMessages = append(sentMessages, mapper.RecordToModelMessage(mapped.Message, mapped.Conversation.Title))
				return failWithPartial(errors.ErrInternal.Wrap(pErr, "Message sent to Telegram but failed to persist locally."))
			}
			sentMessages = append(sentMessages, mMsg)

		case len(c.Media) == 1:
			m := c.Media[0]
			rc, mimeType, openErr := u.svc.OpenFile(execCtx, m.URL, u.media.OpenLocal)
			if openErr != nil {
				return failWithPartial(openErr)
			}
			if mimeType == "" {
				mimeType = m.MIMEType
			}
			mapped, sendErr := u.backend.SendMedia(execCtx, mtproto.SendMediaRequest{
				Peer:         peer,
				SubsessionID: subsessionID,
				ReplyToMsgID: replyTo,
				Quote:        opts.Quote,
				Caption:      c.Content,
				Item: mtproto.SendMediaItem{
					Kind:     normalizeMTProtoMediaKind(m.Type, mimeType),
					FileName: m.Name,
					MIMEType: mimeType,
					Size:     m.Size,
					Reader:   rc,
				},
			})
			_ = rc.Close()
			if sendErr != nil {
				return failWithPartial(sendErr)
			}
			mMsg, pErr := u.persistSentMapped(execCtx, mapped)
			if pErr != nil {
				sentMessages = append(sentMessages, mapper.RecordToModelMessage(mapped.Message, mapped.Conversation.Title))
				return failWithPartial(errors.ErrInternal.Wrap(pErr, "Media sent to Telegram but failed to persist locally."))
			}
			sentMessages = append(sentMessages, mMsg)

		default:
			items := make([]mtproto.SendMediaItem, 0, len(c.Media))
			closers := make([]func(), 0, len(c.Media))
			var openErr error
			for _, m := range c.Media {
				rc, mimeType, err := u.svc.OpenFile(execCtx, m.URL, u.media.OpenLocal)
				if err != nil {
					openErr = err
					break
				}
				closers = append(closers, func() { _ = rc.Close() })
				if mimeType == "" {
					mimeType = m.MIMEType
				}
				items = append(items, mtproto.SendMediaItem{
					Kind:     normalizeMTProtoMediaKind(m.Type, mimeType),
					FileName: m.Name,
					MIMEType: mimeType,
					Size:     m.Size,
					Reader:   rc,
				})
			}
			if openErr != nil {
				for _, fn := range closers {
					fn()
				}
				return failWithPartial(openErr)
			}
			mappedList, sendErr := u.backend.SendAlbum(execCtx, mtproto.SendAlbumRequest{
				Peer:         peer,
				SubsessionID: subsessionID,
				ReplyToMsgID: replyTo,
				Quote:        opts.Quote,
				Caption:      c.Content,
				Items:        items,
			})
			for _, fn := range closers {
				fn()
			}
			if sendErr != nil {
				return failWithPartial(sendErr)
			}
			if len(mappedList) == 0 {
				return failWithPartial(errors.ErrUpstream.New("Telegram sendMultiMedia returned empty result."))
			}
			// R6: record ALL album IDs in SendResult.Data.telegram.albumMessageIDs, emit ONLY first message in slot.
			for _, mm := range mappedList {
				albumMessageIDs = append(albumMessageIDs, strconv.FormatInt(mm.Message.MsgID, 10))
			}
			var firstPersisted model.Message
			for i, mm := range mappedList {
				mMsg, pErr := u.persistSentMapped(execCtx, mm)
				if pErr != nil {
					if i == 0 {
						sentMessages = append(sentMessages, mapper.RecordToModelMessage(mm.Message, mm.Conversation.Title))
					} else {
						sentMessages = append(sentMessages, firstPersisted)
					}
					return failWithPartial(errors.ErrInternal.Wrap(pErr, "Album sent to Telegram but failed to persist locally."))
				}
				if i == 0 {
					firstPersisted = mMsg
				}
			}
			sentMessages = append(sentMessages, firstPersisted)
		}
	}

	return call.Sent(model.SendResult{
		Messages: sentMessages,
		Data:     mapper.BuildAlbumSendData(albumMessageIDs),
	})
}

func normalizeMTProtoMediaKind(mediaType, mimeType string) string {
	switch mediaType {
	case model.MediaTypeImage:
		return "image"
	case model.MediaTypeVideo:
		return "video"
	case model.MediaTypeVoice:
		return "voice"
	}
	mt := strings.ToLower(mimeType)
	switch {
	case strings.HasPrefix(mt, "image/"):
		return "image"
	case strings.HasPrefix(mt, "video/"):
		return "video"
	case strings.HasPrefix(mt, "audio/ogg"):
		return "voice"
	default:
		return "file"
	}
}

func (u *UserService) persistSentMapped(ctx context.Context, mapped *mapper.MappedMessage) (model.Message, error) {
	mapped.Message.IsSelf = true
	var convTitle string
	if err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		existingConv, exists, err := u.store.GetConversation(txCtx, mapped.Conversation.SessionID)
		if err != nil {
			return err
		}
		if !exists {
			if _, err := u.store.UpsertConversation(txCtx, mapped.Conversation); err != nil {
				return err
			}
			existingConv = mapped.Conversation
		}
		convTitle = existingConv.Title
		_, inserted, err := u.store.UpsertMessage(txCtx, mapped.Message)
		if err != nil {
			return err
		}
		tid := store.ThreadIDForConversation(existingConv.IsForum, mapped.Message.SubsessionID)
		if err := u.store.PunchLiveMessageTx(txCtx, mapped.Conversation.SessionID, tid, mapped.Message.MsgID, true); err != nil {
			return err
		}
		if err := u.store.UpdateConversationLastMessageTx(txCtx, mapped.Conversation.SessionID, mapped.Message.MsgID, mapped.Message.TimestampMS, mapped.Conversation.LastMsgPreview); err != nil {
			return err
		}
		outTopicKey := mapped.Message.SubsessionID
		if outTopicKey == "" && existingConv.IsForum {
			outTopicKey = store.GeneralTopicSubsessionID
		}
		if outTopicKey != "" {
			if err := u.touchTopicActivity(txCtx, mapped.Message, outTopicKey, mapped.Conversation.LastMsgPreview, inserted, false); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return model.Message{}, err
	}
	hydrated := u.hydrateMessageList(ctx, mapped.Message.SessionID, convTitle, []store.MessageRecord{mapped.Message}, false)
	if len(hydrated) == 1 {
		return hydrated[0], nil
	}
	return mapper.RecordToModelMessage(mapped.Message, convTitle), nil
}

func (u *UserService) handleFileResolve(ctx context.Context, call *morningchannel.Call) error {
	var req model.FileResolveRequest
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid file.resolve arguments.")
	}
	items := make([]model.FileResolveItem, len(req.Refs))
	remainingIdx := make([]int, 0, len(req.Refs))
	remainingRefs := make([]string, 0, len(req.Refs))

	for i, raw := range req.Refs {
		parsed, parseErr := mediaref.Parse(raw)
		if parseErr != nil {
			items[i] = model.FileResolveItem{Ref: raw, Error: model.FileErrorInvalid}
			continue
		}
		if u.uiProvider != nil {
			if url, ok := u.uiProvider.ResolveFile(parsed.FileID); ok {
				items[i] = model.FileResolveItem{Ref: raw, URL: url}
				continue
			}
		}
		remainingIdx = append(remainingIdx, i)
		remainingRefs = append(remainingRefs, raw)
	}
	if len(remainingRefs) > 0 {
		resolved := u.media.Resolve(ctx, remainingRefs)
		for j, item := range resolved.Items {
			items[remainingIdx[j]] = item
		}
	}
	return call.JSON(model.FileResolveResponse{Items: items})
}

func (u *UserService) serveFiles(w http.ResponseWriter, r *http.Request) {
	rawPath := strings.TrimPrefix(r.URL.Path, "/files/")
	if parsed, err := mediaref.Parse("media://" + strings.TrimLeft(rawPath, "/")); err == nil {
		if u.uiProvider != nil && u.uiProvider.ServeFile(w, r, parsed.FileID) {
			return
		}
	}
	u.media.ServeHTTP(w, r)
}

// --- Tier t3 Standard Directory & Estimate Handlers ---

func (u *UserService) handleSyncPull(ctx context.Context, call *morningchannel.Call) error {
	var req model.SyncPull
	if len(call.Arguments) > 0 {
		if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
			return errors.ErrInvalidArgument.New("Invalid sync.pull arguments.")
		}
	}
	if req.Refresh {
		// M14: Enforce upstream auth/frozen gate on explicit refresh=true, mark interactive so
		// FLOOD_WAIT > 30s returns 503 + retryAfterSeconds immediately, and never swallow errors.
		if err := u.requireUpstreamWritable(); err != nil {
			return err
		}
		if err := u.SyncDirectory(mtproto.WithInteractive(ctx)); err != nil {
			return u.failUserCall(call, err, nil)
		}
	}

	// Capture a single consistent snapshot from SQLite inside a read transaction so
	// seq, contacts, groups, and member counts are mutually consistent and idempotent.
	var (
		seq        int64
		contacts   []model.Contact
		groups     []model.Group
		memberRefs int
	)
	if err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		var err error
		seq, err = u.store.DirectorySeq(txCtx)
		if err != nil {
			return err
		}
		if seq < 1 {
			seq = 1
		}
		rawContacts, err := u.store.ListContacts(txCtx)
		if err != nil {
			return err
		}
		contacts = make([]model.Contact, 0, len(rawContacts))
		for _, c := range rawContacts {
			contacts = append(contacts, mapper.UserToModelContact(c))
		}
		rawGroups, err := u.store.ListGroups(txCtx)
		if err != nil {
			return err
		}
		groups = make([]model.Group, 0, len(rawGroups))
		for _, conv := range rawGroups {
			grp, gErr := u.buildModelGroup(txCtx, conv)
			if gErr != nil {
				return gErr
			}
			memberRefs += len(grp.Members)
			groups = append(groups, grp)
		}
		return nil
	}); err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read directory snapshot.")
	}

	stream, err := call.SSE()
	if err != nil {
		return err
	}
	defer stream.Close()

	if err := stream.Event("sync.header", model.SyncHeader{Seq: seq}); err != nil {
		return err
	}
	for _, c := range contacts {
		if err := stream.Event("sync.contact", c); err != nil {
			return err
		}
	}
	for _, g := range groups {
		if err := stream.Event("sync.group", g); err != nil {
			return err
		}
	}
	if err := stream.Event("sync.trailer", model.SyncTrailer{
		Seq:        seq,
		Contacts:   len(contacts),
		Groups:     len(groups),
		MemberRefs: memberRefs,
	}); err != nil {
		return err
	}
	if err := stream.Done(struct{}{}); err != nil {
		return err
	}

	count := int(u.syncPullCount.Add(1))
	if u.onSyncPullCompleted != nil {
		go u.onSyncPullCompleted(count)
	}
	return nil
}

func (u *UserService) buildModelGroup(ctx context.Context, conv store.ConversationRecord) (model.Group, error) {
	members, err := u.store.ListGroupMembers(ctx, conv.SessionID)
	if err != nil {
		return model.Group{}, err
	}
	usersByID := make(map[string]store.UserRecord, len(members))
	for _, m := range members {
		if usr, ok, err := u.store.GetUser(ctx, m.UserID); err == nil && ok {
			usersByID[m.UserID] = usr
		}
	}
	return mapper.GroupToModelGroup(conv, members, usersByID), nil
}

func (u *UserService) handleContactGet(ctx context.Context, call *morningchannel.Call) error {
	var req model.ContactGet
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid contact.get arguments.")
	}
	usr, ok, err := u.store.GetUser(ctx, req.ContactID)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read contact.")
	}
	if !ok {
		return errors.ErrNotFound.New("Contact not found.")
	}
	return call.JSON(mapper.UserToModelContact(usr))
}

const groupMembersLazyFetchTimeout = 10 * time.Second

func (u *UserService) shouldLazyFetchGroupMembers(conv store.ConversationRecord) bool {
	if u.backend == nil || !u.isOnline() {
		return false
	}
	if u.groupMembersPartialCache.Has(conv.SessionID) {
		return false
	}
	if !conv.MembersPartial {
		return true
	}
	// Never re-scrape broadcast channels already marked partial. For small groups/supergroups
	// marked partial (e.g. after member count grew or discussion discovery), attempt at most once
	// per process unless a fetch succeeds with a complete roster.
	if conv.ChatType == contract.ChatTypeChannel {
		return false
	}
	if conv.ChatType == contract.ChatTypeGroup || (conv.MemberCount > 0 && conv.MemberCount <= 200) {
		return true
	}
	return false
}

func (u *UserService) applyFetchedGroupMembers(ctx context.Context, sessionID string, gm mtproto.GroupMembersResult) {
	if len(gm.Users) > 0 {
		u.observeUserRecordsBotPresence(gm.Users)
	}
	complete := gm.Complete && len(gm.Members) > 0 && (gm.TotalCount == 0 || gm.TotalCount == len(gm.Members))
	if complete {
		u.groupMembersPartialCache.Delete(sessionID)
	} else {
		u.groupMembersPartialCache.Set(sessionID, struct{}{})
	}

	var pendingDeltas []model.SyncDelta
	u.dirDeltaMu.Lock()
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		for _, usr := range gm.Users {
			if usr.UserID == "" {
				continue
			}
			seqChanged, upErr := u.store.UpsertUser(txCtx, usr)
			if upErr != nil {
				return upErr
			}
			if !seqChanged {
				continue
			}
			seq, seqErr := u.store.DirectorySeq(txCtx)
			if seqErr != nil {
				return seqErr
			}
			storedUser, ok, getErr := u.store.GetUser(txCtx, usr.UserID)
			if getErr != nil {
				return getErr
			}
			if !ok {
				storedUser = usr
			}
			delta, dErr := u.buildUserSyncDelta(txCtx, seq, storedUser)
			if dErr != nil {
				return dErr
			}
			pendingDeltas = append(pendingDeltas, delta)
		}

		prevConv, exists, gErr := u.store.GetConversation(txCtx, sessionID)
		if gErr != nil || !exists {
			return gErr
		}

		nextCount := prevConv.MemberCount
		nextPartial := true
		if complete {
			nextCount = len(gm.Members)
			nextPartial = false
		} else if gm.TotalCount > nextCount {
			nextCount = gm.TotalCount
		}

		if complete {
			membersChanged, mErr := u.store.ReplaceGroupMembers(txCtx, sessionID, gm.Members)
			if mErr != nil {
				return mErr
			}
			if membersChanged {
				seq, seqErr := u.store.DirectorySeq(txCtx)
				if seqErr != nil {
					return seqErr
				}
				storedConv, ok, cErr := u.store.GetConversation(txCtx, sessionID)
				if cErr != nil {
					return cErr
				}
				if ok {
					d, dErr := u.buildConversationSyncDelta(txCtx, seq, prevConv, true, storedConv)
					if dErr != nil {
						return dErr
					}
					pendingDeltas = append(pendingDeltas, d)
					prevConv = storedConv
				}
			}
		}

		summaryChanged, sErr := u.store.UpdateConversationMemberSummary(txCtx, sessionID, nextCount, nextPartial, u.now().UnixMilli())
		if sErr != nil {
			return sErr
		}
		if summaryChanged {
			seq, seqErr := u.store.DirectorySeq(txCtx)
			if seqErr != nil {
				return seqErr
			}
			storedConv, ok, cErr := u.store.GetConversation(txCtx, sessionID)
			if cErr != nil {
				return cErr
			}
			if ok {
				d, dErr := u.buildConversationSyncDelta(txCtx, seq, prevConv, true, storedConv)
				if dErr != nil {
					return dErr
				}
				pendingDeltas = append(pendingDeltas, d)
			}
		}
		return nil
	})
	if err == nil && len(pendingDeltas) > 0 {
		u.enqueueSyncDeltas(pendingDeltas)
	}
	u.dirDeltaMu.Unlock()
	if err != nil {
		u.logger.Debug().Err(err).Str("session_id", sessionID).Msg("lazy FetchGroupMembers persist failed")
	}
}

func (u *UserService) handleGroupGet(ctx context.Context, call *morningchannel.Call) error {
	var req model.GroupGet
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid group.get arguments.")
	}
	conv, ok, err := u.store.GetConversation(ctx, req.GroupID)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read group.")
	}
	if !ok || conv.ChatType == contract.ChatTypePrivate || conv.ChatType == contract.ChatTypeBot {
		return errors.ErrNotFound.New("Group not found.")
	}
	grp, err := u.buildModelGroup(ctx, conv)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to load group members.")
	}
	if grp.Members == nil && u.shouldLazyFetchGroupMembers(conv) {
		if peer, pErr := tgid.ParseSessionID(conv.SessionID); pErr == nil && (peer.Kind == tgid.KindChat || peer.Kind == tgid.KindChannel) {
			fetchCtx, cancel := context.WithTimeout(mtproto.WithInteractive(ctx), groupMembersLazyFetchTimeout)
			gm, fErr := u.backend.FetchGroupMembers(fetchCtx, peer)
			cancel()
			if fErr == nil {
				u.applyFetchedGroupMembers(ctx, conv.SessionID, gm)
				if refreshed, rOK, rErr := u.store.GetConversation(ctx, conv.SessionID); rErr == nil && rOK {
					conv = refreshed
				}
				if rebuilt, bErr := u.buildModelGroup(ctx, conv); bErr == nil {
					grp = rebuilt
				}
			} else if isDeterministic4xx(fErr) {
				u.groupMembersPartialCache.Set(conv.SessionID, struct{}{})
			}
		}
	}
	return call.JSON(grp)
}

func parseEstimateBound(raw string, _ bool) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid time %q", raw)
}

func startOfDayUTC(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

// --- Wave 1 & Wave 2 Extension Tool Handlers ---

func (u *UserService) handleAccountHealth(ctx context.Context, call *morningchannel.Call) error {
	stats, err := u.store.Stats(ctx)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to compute account storage stats.")
	}
	u.mu.RLock()
	state := u.connectionState
	floodUntil := u.floodWaitUntil
	proxyKind := u.proxyKind
	dcID := u.dcID
	if dcID == 0 && u.selfProfile != nil {
		dcID = u.selfProfile.DCID
	}
	u.mu.RUnlock()

	res := map[string]any{
		"accountID":       u.accountID,
		"accountType":     contract.AccountTypeUser,
		"engine":          contract.EngineMTProtoUser,
		"connectionState": state,
		"proxyKind":       proxyKind,
		"sessionCount":    stats.SessionCount,
		"messageCount":    stats.MessageCount,
		"mediaCacheBytes": stats.MediaCacheBytes,
		"mediaQuotaBytes": u.media.QuotaBytes(),
	}
	if dcID > 0 {
		res["dcID"] = dcID
	}
	if !floodUntil.IsZero() && state == contract.ConnectionStateFloodWait {
		res["floodWaitUntil"] = floodUntil.UTC().Format(time.RFC3339)
	}
	return call.JSON(res)
}

func (u *UserService) handleMessageEdit(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID          string `json:"sessionID"`
		MessageID          string `json:"messageID"`
		Content            string `json:"content"`
		ParseMode          string `json:"parseMode,omitempty"`
		DisableLinkPreview bool   `json:"disableLinkPreview,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.edit arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	msgID, err := strconv.ParseInt(req.MessageID, 10, 64)
	if err != nil || msgID <= 0 {
		return errors.ErrInvalidArgument.New("Invalid messageID.")
	}
	// M17: Validate parseMode before invoking upstream.
	if _, _, parseErr := mtproto.ParseFormattedText(req.Content, req.ParseMode); parseErr != nil {
		return errors.ErrInvalidArgument.New(parseErr.Error())
	}

	execCtx := morningchannel.Detach(ctx)
	mapped, editErr := u.backend.EditMessage(execCtx, peer, msgID, req.Content, req.ParseMode, req.DisableLinkPreview)
	if editErr != nil {
		return u.failUserCall(call, editErr, nil)
	}
	if _, _, err := u.store.UpsertMessage(execCtx, mapped.Message); err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to persist edited message.")
	}
	// M3: Re-read merged row from SQLite so preserved deleted:true reply snapshots and payload.transcript
	// are kept in both message.updated and the tool response.
	persistedRec := mapped.Message
	if stored, ok, gErr := u.store.GetMessage(execCtx, req.SessionID, msgID); gErr == nil && ok {
		persistedRec = stored
	}
	conv, _, _ := u.store.GetConversation(execCtx, req.SessionID)
	editTopicKey := persistedRec.SubsessionID
	if editTopicKey == "" && conv.IsForum {
		editTopicKey = store.GeneralTopicSubsessionID
	}
	if editTopicKey != "" {
		if _, exists, gErr := u.store.GetTopic(execCtx, persistedRec.SessionID, editTopicKey); gErr == nil && exists {
			_ = u.touchTopicActivity(execCtx, persistedRec, editTopicKey, mapped.Conversation.LastMsgPreview, false, false)
		}
	}
	hydrated := u.hydrateMessageList(execCtx, req.SessionID, conv.Title, []store.MessageRecord{persistedRec}, false)
	modelMsg := mapper.RecordToModelMessage(persistedRec, conv.Title)
	if len(hydrated) == 1 {
		modelMsg = hydrated[0]
	}
	u.emitMessageEventIfNotDeleted(execCtx, req.SessionID, msgID, func() (model.Event, error) {
		return morningchannel.MessageUpdated(modelMsg)
	})
	return call.JSON(map[string]any{"message": modelMsg})
}

func (u *UserService) handleMessageDelete(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID  string   `json:"sessionID"`
		MessageIDs []string `json:"messageIDs"`
		Revoke     bool     `json:"revoke,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.delete arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	ids := make([]int64, 0, len(req.MessageIDs))
	for _, rawID := range req.MessageIDs {
		v, parseErr := strconv.ParseInt(rawID, 10, 64)
		if parseErr != nil || v <= 0 {
			return errors.ErrInvalidArgument.Newf("Invalid messageID %q.", rawID)
		}
		ids = append(ids, v)
	}

	// M2 + SPEC v2 §4.4: Telegram's non-channel messages.deleteMessages has NO peer parameter.
	// Reject if msg_id is known locally to belong to a DIFFERENT non-channel session, while allowing
	// deletion of out-of-coverage scattered anchors that are not yet in local DB (§4.4)!
	if !peer.IsChannelBox() {
		for _, id := range ids {
			ownerSession, found, lookupErr := u.store.LookupNonChannelMessageSession(ctx, id)
			if lookupErr != nil {
				return errors.ErrInternal.Wrap(lookupErr, "Failed to verify message session ownership.")
			}
			if found && ownerSession != req.SessionID {
				return errors.ErrNotFound.Newf("Message %d does not belong to session %s.", id, req.SessionID)
			}
		}
	}

	execCtx := morningchannel.Detach(ctx)
	if delErr := u.backend.DeleteMessages(execCtx, peer, ids, req.Revoke); delErr != nil {
		return u.failUserCall(call, delErr, nil)
	}
	_, refreshedTopics, err := u.store.DeleteSessionMessagesAndRefresh(execCtx, req.SessionID, ids)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to update local store after deleting messages.")
	}
	deletedIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		s := strconv.FormatInt(id, 10)
		deletedIDs = append(deletedIDs, s)
		u.emitMessageRemoved(execCtx, req.SessionID, s)
	}
	for _, topic := range refreshedTopics {
		if topic.SubsessionID == store.GeneralTopicSubsessionID {
			continue
		}
		t := topic
		u.emitEvent(execCtx, func() (model.Event, error) {
			return morningchannel.SubsessionUpdated(mapper.TopicToModelSubsession(t))
		})
	}
	// SPEC v2 §3.2 Step D & §4.4: always cascade reply deletions even when target wasn't in local DB.
	u.cascadeReplyDeletions(execCtx, peer.IsChannelBox(), req.SessionID, ids)
	return call.JSON(map[string]any{"deletedIDs": deletedIDs})
}

func (u *UserService) handleMessageReact(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID     string `json:"sessionID"`
		MessageID     string `json:"messageID"`
		Emoji         string `json:"emoji,omitempty"`
		CustomEmojiID string `json:"customEmojiID,omitempty"`
		Remove        bool   `json:"remove,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.react arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	msgID, err := strconv.ParseInt(req.MessageID, 10, 64)
	if err != nil || msgID <= 0 {
		return errors.ErrInvalidArgument.New("Invalid messageID.")
	}
	var customID int64
	if !req.Remove {
		if req.CustomEmojiID != "" {
			v, parseErr := strconv.ParseInt(req.CustomEmojiID, 10, 64)
			if parseErr != nil || v <= 0 {
				return errors.ErrInvalidArgument.New("Invalid customEmojiID.")
			}
			customID = v
		} else if req.Emoji == "" {
			return errors.ErrInvalidArgument.New("Either emoji, customEmojiID, or remove=true is required.")
		}
	}
	execCtx := morningchannel.Detach(ctx)
	if err := u.backend.SendReaction(execCtx, peer, msgID, req.Emoji, customID, req.Remove); err != nil {
		return u.failUserCall(call, err, nil)
	}

	// SPEC v2 §4.4: For an out-of-coverage scattered anchor absent from local DB, fetch the full
	// message via FetchMessagesByIDs and INSERT OR IGNORE with visible=0 (never mutating coverage
	// or overwriting visible=1). If upstream fetch fails, return ok without writing partial row or emitting message.updated!
	_, exists, _ := u.store.GetMessage(execCtx, req.SessionID, msgID)
	if !exists {
		fetched, fErr := u.backend.FetchMessagesByIDs(execCtx, peer, []int64{msgID})
		if fErr != nil {
			return call.JSON(map[string]any{"ok": true})
		}
		mm := fetched.Messages[msgID]
		if mm == nil {
			return call.JSON(map[string]any{"ok": true})
		}
		if len(fetched.Users) > 0 {
			_ = u.upsertUsersAndEmitDeltas(execCtx, fetched.Users)
		}
		anchorRec := mm.Message
		anchorRec.Visible = false
		if _, insErr := u.store.InsertMessageIgnore(execCtx, anchorRec); insErr != nil {
			return call.JSON(map[string]any{"ok": true})
		}
	}

	// Engine.SendReaction sends a single-element replacement list; mirror single-slot semantics locally (S2).
	if updatedMsg, ok, err := applyOptimisticMessageReaction(execCtx, u.store, req.SessionID, msgID, req.Emoji, req.CustomEmojiID, req.Remove, true); err == nil && ok {
		if rec, rOK, rErr := u.store.GetMessage(execCtx, req.SessionID, msgID); rErr == nil && rOK {
			conv, _, _ := u.store.GetConversation(execCtx, req.SessionID)
			if hydrated := u.hydrateMessageList(execCtx, req.SessionID, conv.Title, []store.MessageRecord{rec}, false); len(hydrated) == 1 {
				updatedMsg = hydrated[0]
			}
		}
		u.emitMessageEventIfNotDeleted(execCtx, req.SessionID, msgID, func() (model.Event, error) {
			return morningchannel.MessageUpdated(updatedMsg)
		})
	}
	return call.JSON(map[string]any{"ok": true})
}

// persistSyncedTopics atomically persists fetched forum topics while:
//   - M2: Recording a hole [maxPersisted+1, srvTop] whenever summary TopMessage exceeds persisted rows;
//   - M4: Guarding stale topic snapshots against overwriting newer local unread/last_reply state;
//   - M9: Writing topics_synced_at ONLY when pagination genuinely reached the end.
func (u *UserService) persistSyncedTopics(ctx context.Context, sessionID string, fetched []store.TopicRecord, complete bool) error {
	var staleTopicIDs []int
	err := u.store.WithTx(ctx, func(txCtx context.Context) error {
		for _, t := range fetched {
			prev, prevOK, gErr := u.store.GetTopic(txCtx, t.SessionID, t.SubsessionID)
			if gErr != nil {
				return gErr
			}
			srvTop := t.LastReplyMsgID
			srvRead := t.ReadInboxMaxID
			srvUnread := t.UnreadCount
			// M2: Never advance LastReplyMsgID past persisted messages without leaving a hole covering
			// [maxPersisted+1, srvTop] so subsequent reads or reconciles never lose the gap!
			if srvTop > 0 {
				threadID := store.ThreadIDForConversation(true, t.SubsessionID)
				msgSub := msgSubsessionIDForThread(threadID)
				maxPersisted, mErr := u.store.MaxStoredMessageID(txCtx, t.SessionID, msgSub)
				if mErr != nil {
					return mErr
				}
				if srvTop > maxPersisted {
					if _, hErr := u.store.InsertHoleTx(txCtx, t.SessionID, threadID, maxPersisted+1, srvTop, true); hErr != nil {
						return hErr
					}
				}
			}
			if upErr := u.store.UpsertTopic(txCtx, t); upErr != nil {
				return upErr
			}
			if !prevOK {
				if _, rErr := u.store.SetTopicReadTx(txCtx, t.SessionID, t.SubsessionID, srvRead, srvUnread); rErr != nil {
					return rErr
				}
				continue
			}
			// M4: Compare incoming snapshot top & watermark against pre-existing local topic!
			// If a live message arrived while SyncForumTopics was in flight (srvTop < prev.LastReplyMsgID)
			// or local read watermark is ahead (srvRead < prev.ReadInboxMaxID), DO NOT overwrite unread_count!
			if srvTop < prev.LastReplyMsgID || srvRead < prev.ReadInboxMaxID {
				if srvRead > prev.ReadInboxMaxID {
					if _, _, aErr := u.store.AdvanceTopicReadInboxMaxIDTx(txCtx, t.SessionID, t.SubsessionID, srvRead); aErr != nil {
						return aErr
					}
				}
				if t.AnchorMsgID > 0 {
					staleTopicIDs = append(staleTopicIDs, int(t.AnchorMsgID))
				}
				continue
			}
			if _, rErr := u.store.SetTopicReadTx(txCtx, t.SessionID, t.SubsessionID, srvRead, srvUnread); rErr != nil {
				return rErr
			}
		}
		// M9 / Opus R2 §3 Wave 1b #2: ONLY write topics_synced_at when full pagination genuinely completed!
		if complete {
			return u.store.SetConversationTopicsSyncedAtTx(txCtx, sessionID, u.now().UnixMilli())
		}
		return nil
	})
	if err != nil {
		return err
	}
	if u.readReconciler != nil {
		for _, tid := range staleTopicIDs {
			u.readReconciler.ScheduleTopic(sessionID, tid)
		}
	}
	return nil
}

// handleTopicList serves topic.list with strictly read-only steady-state reads (N6),
// on-demand full >100 topic pagination when topics_synced_at == 0 (M7 / Opus R2 §3 #2),
// and single-query BatchTopicHistorySummary (M9 #3).
func (u *UserService) handleTopicList(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID string `json:"sessionID"`
		Refresh   bool   `json:"refresh,omitempty"`
		Limit     int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid topic.list arguments.")
	}
	conv, ok, err := u.store.GetConversation(ctx, req.SessionID)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read conversation.")
	} else if !ok {
		return errors.ErrNotFound.New("Session not found.")
	}

	if req.Refresh {
		if err := u.requireUpstreamWritable(); err != nil {
			return err
		}
		peer, pErr := tgid.ParseSessionID(req.SessionID)
		if pErr != nil {
			return errors.ErrInvalidArgument.New("Invalid sessionID.")
		}
		// Ignore caller req.Limit so full forum topic list paginates across >100 topics (Opus R2 §3 #2).
		fetched, complete, fErr := u.backend.SyncForumTopics(mtproto.WithInteractive(ctx), peer, 0)
		if fErr != nil {
			return u.failUserCall(call, fErr, nil)
		}
		if err := u.persistSyncedTopics(ctx, req.SessionID, fetched, complete); err != nil {
			return errors.ErrInternal.Wrap(err, "Failed to persist refreshed topics.")
		}
	} else if conv.IsForum && conv.TopicsSyncedAt == 0 && u.isOnline() {
		// M7: Trigger on-demand full topic sync whenever topics_synced_at == 0 (even if live messages created 1 topic).
		// On offline/error, gracefully fall back to local rows WITHOUT setting topics_synced_at!
		if peer, pErr := tgid.ParseSessionID(req.SessionID); pErr == nil {
			if fetched, complete, fErr := u.backend.SyncForumTopics(mtproto.WithInteractive(ctx), peer, 0); fErr == nil {
				if pErr := u.persistSyncedTopics(ctx, req.SessionID, fetched, complete); pErr != nil {
					return errors.ErrInternal.Wrap(pErr, "Failed to persist synced topics.")
				}
			}
		}
	}

	// Steady-state read path: strictly read-only on readDB (ZERO RefreshTopicSummary write tx loop, N6!).
	listLimit := req.Limit
	if listLimit <= 0 {
		listLimit = 500
	}
	topics, err := u.store.ListTopics(ctx, req.SessionID, listLimit)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to list topics.")
	}
	summaries, _ := u.store.BatchTopicHistorySummary(ctx, req.SessionID, false)

	type topicItem struct {
		SubsessionID      string `json:"subsessionID"`
		AnchorMessageID   string `json:"anchorMessageID"`
		Title             string `json:"title"`
		IconColor         int    `json:"iconColor"`
		IconEmojiID       int64  `json:"iconEmojiID"`
		Closed            bool   `json:"closed"`
		Pinned            bool   `json:"pinned"`
		Hidden            bool   `json:"hidden"`
		UnreadCount       int    `json:"unreadCount"`
		ReadInboxMaxID    int64  `json:"readInboxMaxID,omitempty"`
		ReplyCount        int    `json:"replyCount"`
		LastReplyTime     string `json:"lastReplyTime,omitempty"`
		LastReplyPreview  string `json:"lastReplyPreview"`
		OldestMessageTime string `json:"oldestMessageTime,omitempty"`
		HistoryExhausted  bool   `json:"historyExhausted,omitempty"`
	}
	items := make([]topicItem, 0, len(topics))
	for _, t := range topics {
		lastTime := ""
		if t.LastReplyTimeMS > 0 {
			lastTime = time.UnixMilli(t.LastReplyTimeMS).UTC().Format(time.RFC3339)
		}
		var oldestTime string
		var exhausted bool
		if sum, found := summaries[t.SubsessionID]; found {
			exhausted = sum.Exhausted
			if sum.OldestContinuousTimeMS > 0 {
				oldestTime = time.UnixMilli(sum.OldestContinuousTimeMS).UTC().Format(time.RFC3339)
			}
		}
		items = append(items, topicItem{
			SubsessionID:      store.ExternalTopicSubsessionID(t.SubsessionID),
			AnchorMessageID:   strconv.FormatInt(t.AnchorMsgID, 10),
			Title:             t.Title,
			IconColor:         t.IconColor,
			IconEmojiID:       t.IconEmojiID,
			Closed:            t.Closed,
			Pinned:            t.Pinned,
			Hidden:            t.Hidden,
			UnreadCount:       t.UnreadCount,
			ReadInboxMaxID:    t.ReadInboxMaxID,
			ReplyCount:        t.ReplyCount,
			LastReplyTime:     lastTime,
			LastReplyPreview:  mapper.SanitizeLegacyServiceEventText(t.LastReplyPreview),
			OldestMessageTime: oldestTime,
			HistoryExhausted:  exhausted,
		})
	}
	return call.JSON(map[string]any{"items": items})
}

func (u *UserService) handleSyncConversation(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID    string `json:"sessionID"`
		SubsessionID string `json:"subsessionID,omitempty"`
		MaxPages     int    `json:"maxPages,omitempty"`
		RefreshMeta  bool   `json:"refreshMeta,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid sync.conversation arguments.")
	}
	res, err := u.SyncConversation(ctx, req.SessionID, req.SubsessionID, req.MaxPages, req.RefreshMeta)
	if err != nil {
		return u.failUserCall(call, err, nil)
	}
	return call.JSON(res)
}

func (u *UserService) handleFolderList(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		Refresh bool `json:"refresh,omitempty"`
	}
	if len(call.Arguments) > 0 {
		if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
			return errors.ErrInvalidArgument.New("Invalid folder.list arguments.")
		}
	}
	if req.Refresh {
		// M14: Enforce auth_expired/frozen gate on explicit refresh=true and propagate upstream errors.
		if err := u.requireUpstreamWritable(); err != nil {
			return err
		}
		folders, fErr := u.backend.SyncFolders(mtproto.WithInteractive(ctx))
		if fErr != nil {
			return u.failUserCall(call, fErr, nil)
		}
		if rErr := u.store.ReplaceFolders(ctx, folders); rErr != nil {
			return errors.ErrInternal.Wrap(rErr, "Failed to persist refreshed folders.")
		}
	}
	folders, err := u.store.ListFolders(ctx)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to list folders.")
	}

	type folderItem struct {
		FolderID          int      `json:"folderID"`
		Title             string   `json:"title"`
		Emoticon          string   `json:"emoticon"`
		PinnedSessionIDs  []string `json:"pinnedSessionIDs"`
		IncludeSessionIDs []string `json:"includeSessionIDs"`
		ExcludeSessionIDs []string `json:"excludeSessionIDs"`
	}
	items := make([]folderItem, 0, len(folders))
	for _, f := range folders {
		items = append(items, folderItem{
			FolderID:          f.FolderID,
			Title:             f.Title,
			Emoticon:          f.Emoticon,
			PinnedSessionIDs:  f.PinnedSessionIDs,
			IncludeSessionIDs: f.IncludeSessionIDs,
			ExcludeSessionIDs: f.ExcludeSessionIDs,
		})
	}
	return call.JSON(map[string]any{"items": items})
}

func (u *UserService) handleCallbackClick(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID    string `json:"sessionID"`
		MessageID    string `json:"messageID"`
		CallbackData string `json:"callbackData"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid callback.click arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	msgID, err := strconv.ParseInt(req.MessageID, 10, 64)
	if err != nil || msgID <= 0 {
		return errors.ErrInvalidArgument.New("Invalid messageID.")
	}
	res, err := u.backend.ClickCallback(ctx, peer, msgID, []byte(req.CallbackData))
	if err != nil {
		return u.failUserCall(call, err, nil)
	}
	return call.JSON(res)
}

func (u *UserService) handlePeerResolve(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.resolve arguments.")
	}
	res, err := u.backend.ResolvePeer(ctx, req.Query)
	if err != nil {
		return u.failUserCall(call, err, nil)
	}
	var pendingDeltas []model.SyncDelta
	u.dirDeltaMu.Lock()
	_ = u.store.WithTx(ctx, func(txCtx context.Context) error {
		if res.User != nil {
			if seqChanged, upErr := u.store.UpsertUser(txCtx, *res.User); upErr == nil && seqChanged {
				if seq, sErr := u.store.DirectorySeq(txCtx); sErr == nil {
					storedUser, ok, _ := u.store.GetUser(txCtx, res.User.UserID)
					if !ok {
						storedUser = *res.User
					}
					if d, dErr := u.buildUserSyncDelta(txCtx, seq, storedUser); dErr == nil {
						pendingDeltas = append(pendingDeltas, d)
					}
				}
			}
		}
		if res.Conv != nil {
			if prev, exists, _ := u.store.GetConversation(txCtx, res.Conv.SessionID); !exists {
				// SPEC v2 §2.3: New preview conversations do NOT bump directory_seq or emit sync.delta.
				if seqChanged, upErr := u.store.UpsertConversation(txCtx, *res.Conv); upErr == nil && seqChanged {
					if seq, sErr := u.store.DirectorySeq(txCtx); sErr == nil {
						if d, dErr := u.buildConversationSyncDelta(txCtx, seq, prev, exists, *res.Conv); dErr == nil {
							pendingDeltas = append(pendingDeltas, d)
						}
					}
				}
			}
		}
		return nil
	})
	if len(pendingDeltas) > 0 {
		u.enqueueSyncDeltas(pendingDeltas)
	}
	u.dirDeltaMu.Unlock()
	return call.JSON(res)
}

type postCommentsCursor struct {
	Version             int    `json:"v"`
	Scope               string `json:"scope"`
	OffsetMsgID         int64  `json:"offsetMsgID"`
	DiscussionSessionID string `json:"discussionSessionID,omitempty"`
}

type postCommentsResponse struct {
	model.MessagePage
	DiscussionSessionID     string `json:"discussionSessionID,omitempty"`
	DiscussionRootMessageID string `json:"discussionRootMessageID,omitempty"`
}

func (u *UserService) handlePostComments(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID string `json:"sessionID"`
		MessageID string `json:"messageID"`
		Before    string `json:"before,omitempty"`
		After     string `json:"after,omitempty"`
		Limit     int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid post.comments arguments.")
	}
	if _, err := tgid.ParseSessionID(req.SessionID); err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	postMsgID, err := strconv.ParseInt(req.MessageID, 10, 64)
	if err != nil || postMsgID <= 0 {
		return errors.ErrInvalidArgument.New("Invalid messageID.")
	}
	if req.Before != "" && req.After != "" {
		return errors.ErrInvalidArgument.New("before and after cursors are mutually exclusive.")
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}

	scope := fmt.Sprintf("post.comments:v1:%s:%d", req.SessionID, postMsgID)
	var (
		beforeMsgID int64
		afterMsgID  int64
	)
	if req.Before != "" {
		var cur postCommentsCursor
		if err := morningchannel.DecodeCursor(req.Before, &cur); err != nil || cur.Version != 1 || cur.Scope != scope || cur.OffsetMsgID <= 0 {
			return errors.ErrInvalidArgument.New("Invalid before cursor.")
		}
		beforeMsgID = cur.OffsetMsgID
	}
	if req.After != "" {
		var cur postCommentsCursor
		if err := morningchannel.DecodeCursor(req.After, &cur); err != nil || cur.Version != 1 || cur.Scope != scope || cur.OffsetMsgID <= 0 {
			return errors.ErrInvalidArgument.New("Invalid after cursor.")
		}
		afterMsgID = cur.OffsetMsgID
	}

	res, err := u.backend.FetchPostComments(mtproto.WithInteractive(ctx), req.SessionID, postMsgID, beforeMsgID, afterMsgID, limit)
	if err != nil {
		return u.failUserCall(call, err, nil)
	}
	if res.DiscussionSessionID != "" && res.DiscussionSessionID == req.SessionID {
		return errors.ErrUpstream.New("Discussion sessionID must not equal broadcast channel sessionID.")
	}

	// Filter comments strictly to linked discussion group (M2: never broadcast channel or comments:*).
	validComments := make([]*mapper.MappedMessage, 0, len(res.Comments))
	for _, cm := range res.Comments {
		if cm == nil {
			continue
		}
		if cm.Message.SessionID == "" || cm.Message.SessionID == req.SessionID {
			continue
		}
		if res.DiscussionSessionID != "" && cm.Message.SessionID != res.DiscussionSessionID {
			continue
		}
		if res.DiscussionSessionID == "" {
			res.DiscussionSessionID = cm.Message.SessionID
		}
		cm.Message.SubsessionID = ""
		validComments = append(validComments, cm)
	}

	// Safely persist discussion metadata and comments WITHOUT modifying the discussion group's
	// continuous coverage range (SPEC §4.2: scattered comment rows must never expand coverage).
	// M6: Capture every directory_seq increment inside the transaction and emit ordered sync.delta
	// events after commit so host directory_seq never skips or hits conflict.
	var (
		discussionTitle string
		pendingDeltas   []model.SyncDelta
	)
	u.dirDeltaMu.Lock()
	txErr := u.store.WithTx(ctx, func(txCtx context.Context) error {
		for _, usr := range res.Users {
			if usr.UserID == "" {
				continue
			}
			seqChanged, upErr := u.store.UpsertUser(txCtx, usr)
			if upErr != nil {
				return upErr
			}
			if seqChanged {
				seq, seqErr := u.store.DirectorySeq(txCtx)
				if seqErr != nil {
					return seqErr
				}
				storedUser, ok, getErr := u.store.GetUser(txCtx, usr.UserID)
				if getErr != nil {
					return getErr
				}
				if !ok {
					storedUser = usr
				}
				delta, dErr := u.buildUserSyncDelta(txCtx, seq, storedUser)
				if dErr != nil {
					return dErr
				}
				pendingDeltas = append(pendingDeltas, delta)
			}
		}
		if res.DiscussionSessionID != "" {
			if existingConv, exists, getErr := u.store.GetConversation(txCtx, res.DiscussionSessionID); getErr != nil {
				return getErr
			} else if exists {
				discussionTitle = existingConv.Title
			} else if res.DiscussionConversation != nil {
				discConv := *res.DiscussionConversation
				discConv.SessionID = res.DiscussionSessionID
				// Zero coverage bounds on newly discovered discussion conversation;
				// mark MembersPartial=true since member roster wasn't fetched (M7).
				discConv.MembersPartial = true
				discConv.LastMsgID = 0
				discConv.LastMsgTimeMS = 0
				discConv.LastMsgPreview = ""
				seqChanged, upErr := u.store.UpsertConversationMetadata(txCtx, discConv)
				if upErr != nil {
					return upErr
				}
				discussionTitle = discConv.Title
				if seqChanged && discConv.ChatType != contract.ChatTypePrivate && discConv.ChatType != contract.ChatTypeBot {
					seq, seqErr := u.store.DirectorySeq(txCtx)
					if seqErr != nil {
						return seqErr
					}
					grp, gErr := u.buildModelGroup(txCtx, discConv)
					if gErr != nil {
						return gErr
					}
					pendingDeltas = append(pendingDeltas, model.SyncDelta{
						Seq:    seq,
						Groups: []model.Group{grp},
					})
				}
			}

			// Update broadcast channel's linked_discussion_session_id if empty.
			if chConv, chOK, chErr := u.store.GetConversation(txCtx, req.SessionID); chErr != nil {
				return chErr
			} else if chOK && chConv.LinkedDiscussionSessionID == "" {
				chConv.LinkedDiscussionSessionID = res.DiscussionSessionID
				seqChanged, upErr := u.store.UpsertConversationMetadata(txCtx, chConv)
				if upErr != nil {
					return upErr
				}
				if seqChanged && chConv.ChatType != contract.ChatTypePrivate && chConv.ChatType != contract.ChatTypeBot {
					seq, seqErr := u.store.DirectorySeq(txCtx)
					if seqErr != nil {
						return seqErr
					}
					grp, gErr := u.buildModelGroup(txCtx, chConv)
					if gErr != nil {
						return gErr
					}
					pendingDeltas = append(pendingDeltas, model.SyncDelta{
						Seq:    seq,
						Groups: []model.Group{grp},
					})
				}
			}

			// Enrich broadcast post's payload.telegram.replies with resolved discussionSessionID & root ID.
			if postRec, pOK, pErr := u.store.GetMessage(txCtx, req.SessionID, postMsgID); pErr != nil {
				return pErr
			} else if pOK {
				var env contract.MessagePayloadEnvelope
				if postRec.PayloadJSON != "" {
					_ = json.Unmarshal([]byte(postRec.PayloadJSON), &env)
				}
				if env.Telegram == nil {
					env.Telegram = &contract.MessagePayload{}
				}
				if env.Telegram.Replies == nil {
					env.Telegram.Replies = &contract.MessageReplies{CanComment: true}
				}
				env.Telegram.Replies.CanComment = true
				env.Telegram.Replies.DiscussionSessionID = res.DiscussionSessionID
				if res.DiscussionRootMsgID > 0 {
					env.Telegram.Replies.DiscussionRootMessageID = strconv.FormatInt(res.DiscussionRootMsgID, 10)
				}
				if res.TotalCount > env.Telegram.Replies.Count {
					env.Telegram.Replies.Count = res.TotalCount
				}
				if raw, mErr := json.Marshal(env); mErr == nil {
					if _, upErr := u.store.UpdateMessagePayload(txCtx, req.SessionID, postMsgID, string(raw)); upErr != nil {
						return upErr
					}
				}
			}
		}

		if res.DiscussionRootMessage != nil && res.DiscussionSessionID != "" && res.DiscussionRootMessage.Message.SessionID == res.DiscussionSessionID {
			res.DiscussionRootMessage.Message.SubsessionID = ""
			if _, _, upErr := u.store.UpsertMessage(txCtx, res.DiscussionRootMessage.Message); upErr != nil {
				return upErr
			}
		}
		for _, cm := range validComments {
			if _, _, upErr := u.store.UpsertMessage(txCtx, cm.Message); upErr != nil {
				return upErr
			}
		}
		return nil
	})
	if txErr == nil && len(pendingDeltas) > 0 {
		// M6a: Enqueue all transaction deltas under dirDeltaMu before unlocking so concurrent
		// directory updates cannot interleave out-of-order sequence numbers.
		u.enqueueSyncDeltas(pendingDeltas)
	}
	u.dirDeltaMu.Unlock()
	if txErr != nil {
		return errors.ErrInternal.Wrap(txErr, "Failed to persist post comments.")
	}

	// Sort chronologically ascending by (TimestampMS, MsgID).
	slices.SortFunc(validComments, func(a, b *mapper.MappedMessage) int {
		if c := cmp.Compare(a.Message.TimestampMS, b.Message.TimestampMS); c != 0 {
			return c
		}
		return cmp.Compare(a.Message.MsgID, b.Message.MsgID)
	})

	filteredRecs := make([]store.MessageRecord, 0, len(validComments))
	var oldestMsgID, newestMsgID int64
	for _, cm := range validComments {
		if afterMsgID > 0 && cm.Message.MsgID <= afterMsgID {
			continue
		}
		if beforeMsgID > 0 && cm.Message.MsgID >= beforeMsgID {
			continue
		}
		rec := cm.Message
		rec.SubsessionID = ""
		filteredRecs = append(filteredRecs, rec)
		if oldestMsgID == 0 || rec.MsgID < oldestMsgID {
			oldestMsgID = rec.MsgID
		}
		if rec.MsgID > newestMsgID {
			newestMsgID = rec.MsgID
		}
	}
	items := u.hydrateMessageList(ctx, res.DiscussionSessionID, discussionTitle, filteredRecs, true)
	for i := range items {
		items[i].SubsessionID = ""
	}

	var pag model.Pagination
	if res.HasMoreBefore && len(items) > 0 {
		nextOff := res.NextOffsetID
		if nextOff <= 0 {
			nextOff = oldestMsgID
		}
		if nextOff > 0 {
			if cursor, cErr := morningchannel.EncodeCursor(postCommentsCursor{
				Version:             1,
				Scope:               scope,
				OffsetMsgID:         nextOff,
				DiscussionSessionID: res.DiscussionSessionID,
			}); cErr == nil {
				pag.HasMoreBefore = true
				pag.BeforeCursor = cursor
			}
		}
	}
	if res.HasMoreAfter && len(items) > 0 {
		afterOff := res.AfterOffsetID
		if afterOff <= 0 {
			afterOff = newestMsgID
		}
		if afterOff > 0 {
			if cursor, cErr := morningchannel.EncodeCursor(postCommentsCursor{
				Version:             1,
				Scope:               scope,
				OffsetMsgID:         afterOff,
				DiscussionSessionID: res.DiscussionSessionID,
			}); cErr == nil {
				pag.HasMoreAfter = true
				pag.AfterCursor = cursor
			}
		}
	}

	var totalPtr *int64
	if res.TotalCount > 0 {
		tc := int64(res.TotalCount)
		totalPtr = &tc
	}
	rootIDStr := ""
	if res.DiscussionRootMsgID > 0 {
		rootIDStr = strconv.FormatInt(res.DiscussionRootMsgID, 10)
	}
	return call.JSON(postCommentsResponse{
		MessagePage: model.MessagePage{
			Items:      items,
			Pagination: pag,
			Total:      totalPtr,
		},
		DiscussionSessionID:     res.DiscussionSessionID,
		DiscussionRootMessageID: rootIDStr,
	})
}

func (u *UserService) handlePollVote(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID string   `json:"sessionID"`
		MessageID string   `json:"messageID"`
		OptionIDs []string `json:"optionIds"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid poll.vote arguments.")
	}
	if _, err := tgid.ParseSessionID(req.SessionID); err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	msgID, err := strconv.ParseInt(req.MessageID, 10, 64)
	if err != nil || msgID <= 0 {
		return errors.ErrInvalidArgument.New("Invalid messageID.")
	}
	if req.OptionIDs == nil {
		return errors.ErrInvalidArgument.New("optionIds is required.")
	}
	seenOpts := make(map[string]struct{}, len(req.OptionIDs))
	dedupOpts := make([]string, 0, len(req.OptionIDs))
	for _, oid := range req.OptionIDs {
		if oid == "" {
			return errors.ErrInvalidArgument.New("optionIds must not contain empty values.")
		}
		if _, dup := seenOpts[oid]; !dup {
			seenOpts[oid] = struct{}{}
			dedupOpts = append(dedupOpts, oid)
		}
	}

	// Validate against local poll metadata when available for immediate, clear error messages.
	if localRec, ok, getErr := u.store.GetMessage(ctx, req.SessionID, msgID); getErr == nil && ok && localRec.PayloadJSON != "" {
		var env contract.MessagePayloadEnvelope
		if json.Unmarshal([]byte(localRec.PayloadJSON), &env) == nil && env.Telegram != nil && env.Telegram.Poll != nil {
			poll := env.Telegram.Poll
			if poll.Closed {
				return errors.ErrInvalidArgument.New("Poll is closed and no longer accepts votes.")
			}
			hasVoted := slices.ContainsFunc(poll.Options, func(o contract.MessagePollOption) bool { return o.Chosen })
			// M5: Reject revote or vote retraction locally when RevotingDisabled or Quiz is already voted.
			if hasVoted && (poll.RevotingDisabled || poll.Quiz) {
				return errors.ErrInvalidArgument.New("This poll does not allow changing or retracting a vote.")
			}
			if len(dedupOpts) == 0 && poll.Quiz {
				return errors.ErrInvalidArgument.New("Cannot retract a vote on a quiz poll.")
			}
			if len(dedupOpts) > 1 && !poll.MultipleChoice {
				return errors.ErrInvalidArgument.New("Single-choice poll accepts at most one optionId.")
			}
			if len(poll.Options) > 0 {
				validOpts := make(map[string]struct{}, len(poll.Options))
				for _, o := range poll.Options {
					validOpts[o.OptionID] = struct{}{}
				}
				for _, oid := range dedupOpts {
					if _, exists := validOpts[oid]; !exists {
						return errors.ErrInvalidArgument.Newf("Unknown poll optionId %q.", oid)
					}
				}
			}
		}
	}

	execCtx := mtproto.WithInteractive(morningchannel.Detach(ctx))
	updatedPoll, voteErr := u.backend.VotePoll(execCtx, req.SessionID, msgID, dedupOpts)
	if voteErr != nil {
		return u.failUserCall(call, voteErr, nil)
	}

	// Persist updated poll atomically into ALL local message copies sharing this poll_id and emit message.updated.
	type updatedCopy struct {
		rec   store.MessageRecord
		title string
	}
	var updatedCopies []updatedCopy
	if updatedPoll != nil {
		if txErr := u.store.WithTx(execCtx, func(txCtx context.Context) error {
			var targets []store.MessageRecord
			seen := make(map[string]struct{})
			addTarget := func(r store.MessageRecord) {
				k := fmt.Sprintf("%s:%d", r.SessionID, r.MsgID)
				if _, dup := seen[k]; dup {
					return
				}
				seen[k] = struct{}{}
				targets = append(targets, r)
			}
			if rec, ok, getErr := u.store.GetMessage(txCtx, req.SessionID, msgID); getErr != nil {
				return getErr
			} else if ok {
				addTarget(rec)
			}
			if updatedPoll.PollID != "" {
				if matches, findErr := u.store.FindMessagesByPollID(txCtx, updatedPoll.PollID); findErr != nil {
					return findErr
				} else {
					for _, m := range matches {
						addTarget(m)
					}
				}
			}
			titleCache := make(map[string]string)
			for _, rec := range targets {
				var env contract.MessagePayloadEnvelope
				if rec.PayloadJSON != "" {
					_ = json.Unmarshal([]byte(rec.PayloadJSON), &env)
				}
				if env.Telegram == nil {
					env.Telegram = &contract.MessagePayload{}
				}
				env.Telegram.Poll = updatedPoll
				raw, mErr := json.Marshal(env)
				if mErr != nil {
					return mErr
				}
				if _, upErr := u.store.UpdateMessagePayload(txCtx, rec.SessionID, rec.MsgID, string(raw)); upErr != nil {
					return upErr
				}
				rec.PayloadJSON = string(raw)
				title, ok := titleCache[rec.SessionID]
				if !ok {
					if conv, cOK, _ := u.store.GetConversation(txCtx, rec.SessionID); cOK {
						title = conv.Title
					}
					titleCache[rec.SessionID] = title
				}
				updatedCopies = append(updatedCopies, updatedCopy{rec: rec, title: title})
			}
			return nil
		}); txErr != nil {
			return errors.ErrInternal.Wrap(txErr, "Failed to persist voted poll state.")
		}
	}
	for _, uc := range updatedCopies {
		msgCopy := mapper.RecordToModelMessage(uc.rec, uc.title)
		if hydrated := u.hydrateMessageListWithMode(execCtx, uc.rec.SessionID, uc.title, []store.MessageRecord{uc.rec}, false, true); len(hydrated) == 1 {
			msgCopy = hydrated[0]
		}
		u.emitMessageEventIfNotDeleted(execCtx, uc.rec.SessionID, uc.rec.MsgID, func() (model.Event, error) {
			return morningchannel.MessageUpdated(msgCopy)
		})
	}

	return call.JSON(map[string]any{
		"ok":   true,
		"poll": updatedPoll,
	})
}

// ensureNonMinUserHash guarantees that peer_access_hashes contains a non-min access hash for targetUserID (SPEC v2 §4.1).
// If missing or min_only=1 and sourceSessionID + sourceMessageID are supplied, resolves via InputUserFromMessage + users.GetUsers.
// Returns common.conflict with data.errorCode="telegram.peer_hash_unavailable" if still unavailable.
func (u *UserService) ensureNonMinUserHash(ctx context.Context, targetUserID int64, sourceSessionID, sourceMessageID string) (*store.UserRecord, error) {
	if targetUserID <= 0 {
		return nil, errors.ErrInvalidArgument.New("Invalid user peerID.")
	}
	if hash, ok, err := u.store.LookupPeerAccessHash(ctx, "user", targetUserID); err != nil {
		return nil, errors.ErrInternal.Wrap(err, "Failed to query peer_access_hashes.")
	} else if ok && hash != 0 {
		return nil, nil
	}

	if sourceSessionID != "" && sourceMessageID != "" {
		srcPeer, pErr := tgid.ParseSessionID(sourceSessionID)
		srcMsgID, mErr := strconv.ParseInt(sourceMessageID, 10, 64)
		if pErr == nil && mErr == nil && srcMsgID > 0 && u.requireUpstreamWritable() == nil {
			resolved, rErr := u.backend.ResolveUserAccessHashFromMessage(ctx, targetUserID, srcPeer, srcMsgID)
			if rErr == nil && resolved != nil {
				// M2: Require valid non-min AND non-zero access_hash in peer_access_hashes.
				if hash, ok, _ := u.store.LookupPeerAccessHash(ctx, "user", targetUserID); ok && hash != 0 {
					return resolved, nil
				}
			} else if rErr != nil {
				if telegram.IsFrozen(rErr) || telegram.IsAuthLost(rErr) {
					return nil, rErr
				}
				if _, isFlood := mtproto.RetryAfterSeconds(rErr); isFlood {
					return nil, rErr
				}
			}
		}
	}

	return nil, &structuredToolError{
		err:  errors.ErrConflict.New("Unable to obtain a non-min Telegram access hash for this user."),
		data: map[string]any{"errorCode": "telegram.peer_hash_unavailable"},
	}
}

func (u *UserService) handleSessionOpen(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		PeerID          string `json:"peerID"`
		SourceSessionID string `json:"sourceSessionID,omitempty"`
		SourceMessageID string `json:"sourceMessageID,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid session.open arguments.")
	}
	peer, err := tgid.ParseSessionID(req.PeerID)
	if err != nil || peer.Kind != tgid.KindUser {
		return errors.ErrInvalidArgument.New("session.open requires a valid Telegram user peerID.")
	}

	execCtx := morningchannel.Detach(ctx)
	resolvedUser, hashErr := u.ensureNonMinUserHash(execCtx, peer.PlainID, req.SourceSessionID, req.SourceMessageID)
	if hashErr != nil {
		return u.failUserCall(call, hashErr, nil)
	}

	var (
		finalConv     store.ConversationRecord
		pendingDeltas []model.SyncDelta
	)
	u.dirDeltaMu.Lock()
	txErr := u.store.WithTx(execCtx, func(txCtx context.Context) error {
		if resolvedUser != nil && resolvedUser.UserID != "" {
			if seqChanged, upErr := u.store.UpsertUser(txCtx, *resolvedUser); upErr != nil {
				return upErr
			} else if seqChanged {
				if seq, sErr := u.store.DirectorySeq(txCtx); sErr == nil {
					storedUser, ok, _ := u.store.GetUser(txCtx, resolvedUser.UserID)
					if !ok {
						storedUser = *resolvedUser
					}
					if d, dErr := u.buildUserSyncDelta(txCtx, seq, storedUser); dErr == nil {
						pendingDeltas = append(pendingDeltas, d)
					}
				}
			}
		}

		existing, exists, gErr := u.store.GetConversation(txCtx, peer.SessionID())
		if gErr != nil {
			return gErr
		}
		if exists && existing.Membership == contract.MembershipJoined {
			finalConv = existing
			return nil
		}

		storedUser, hasUser, uErr := u.store.GetUser(txCtx, peer.SessionID())
		if uErr != nil {
			return uErr
		}
		chatType := contract.ChatTypePrivate
		title := peer.SessionID()
		var username, avatar string
		var usernames []string
		if hasUser {
			if storedUser.IsBot {
				chatType = contract.ChatTypeBot
			}
			title = mapper.UserDisplayName(storedUser)
			username = storedUser.Username
			usernames = storedUser.Usernames
			avatar = storedUser.AvatarFileID
		} else if !exists {
			// Ensure a minimal user row exists so sync.delta Contacts payload is complete.
			storedUser = store.UserRecord{
				UserID:    peer.SessionID(),
				UpdatedAt: u.now().UnixMilli(),
			}
			_, _ = u.store.UpsertUser(txCtx, storedUser)
		}

		conv := store.ConversationRecord{
			SessionID:      peer.SessionID(),
			ChatType:       chatType,
			TGID:           peer.PlainID,
			PeerUserID:     peer.ContactID(),
			Title:          title,
			Username:       username,
			Usernames:      usernames,
			Membership:     contract.MembershipJoined,
			AvatarFileID:   avatar,
			CanPost:        true,
			CanPinMessages: true,
			UpdatedAt:      u.now().UnixMilli(),
		}
		seqChanged, upErr := u.store.UpsertConversationMetadata(txCtx, conv)
		if upErr != nil {
			return upErr
		}
		if reloaded, ok, rErr := u.store.GetConversation(txCtx, peer.SessionID()); rErr == nil && ok {
			finalConv = reloaded
		} else {
			finalConv = conv
		}
		if seqChanged {
			seq, sErr := u.store.DirectorySeq(txCtx)
			if sErr != nil {
				return sErr
			}
			if usr, ok, _ := u.store.GetUser(txCtx, peer.SessionID()); ok {
				storedUser = usr
			}
			if d, dErr := u.buildUserSyncDelta(txCtx, seq, storedUser); dErr == nil {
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
		return errors.ErrInternal.Wrap(txErr, "Failed to open direct message session.")
	}

	if finalConv.UnreadCount > 0 && u.readReconciler != nil {
		// NB #4: Opening a session with unreadCount > 0 triggers a coalesced lightweight reconcile.
		u.readReconciler.ScheduleDialogIfDue(finalConv.SessionID, 15*time.Second)
	}
	if summaries, sErr := u.store.BatchSessionHistorySummary(execCtx, []string{finalConv.SessionID}, false); sErr == nil {
		if sum, found := summaries[finalConv.SessionID]; found {
			finalConv.HistoryExhausted = sum.Exhausted
			finalConv.OldestMessageTimeMS = sum.OldestContinuousTimeMS
		}
	}

	botCmds := u.getBotCommandsForSession(execCtx, finalConv)
	return call.JSON(mapper.ConversationToModelSessionWithBotCommands(finalConv, botCmds))
}

func (u *UserService) failUserCall(call *morningchannel.Call, rawErr error, partial any) error {
	var structErr *structuredToolError
	if stderrors.As(rawErr, &structErr) {
		if failErr := call.Fail(structErr.err, structErr.data); failErr != nil {
			return structErr.err
		}
		return nil
	}
	translated, retryAfter := u.translateUserError(rawErr)
	var data any = partial
	if retryAfter > 0 {
		if partial == nil {
			data = map[string]any{"retryAfterSeconds": retryAfter}
		} else if raw, mErr := json.Marshal(partial); mErr == nil {
			var merged map[string]jsontext.Value
			if json.Unmarshal(raw, &merged) == nil && merged != nil {
				if encoded, eErr := json.Marshal(retryAfter); eErr == nil {
					merged["retryAfterSeconds"] = encoded
				}
				data = merged
			}
		}
	}
	if data == nil {
		return translated
	}
	if failErr := call.Fail(translated, data); failErr != nil {
		return translated
	}
	return nil
}

func (u *UserService) translateUserError(err error) (error, int) {
	if err == nil {
		return nil, 0
	}
	if telegram.IsFrozen(err) {
		u.onBackendStateChanged(mtproto.BackendState{
			ConnectionState: contract.ConnectionStateFrozen,
			StateDetail:     err.Error(),
		})
		return morningchannel.WithErrorMeta(
			morningchannel.ActionRequired("Telegram account is frozen."),
			contract.ConnectionStateFrozen,
			err.Error(),
		), 0
	}
	if telegram.IsAuthLost(err) {
		u.onBackendStateChanged(mtproto.BackendState{
			ConnectionState: contract.ConnectionStateAuthExpired,
			StateDetail:     err.Error(),
		})
		return morningchannel.WithErrorMeta(
			morningchannel.ActionRequired("Telegram user session expired or revoked."),
			contract.ConnectionStateAuthExpired,
			"Re-authenticate via QR code or phone login.",
		), 0
	}
	if ra, ok := mtproto.RetryAfterSeconds(err); ok {
		return morningchannel.WithErrorMeta(
			errors.ErrUnavailable.Newf("Telegram rate limited; retry after %ds.", ra),
			contract.ConnectionStateFloodWait,
			fmt.Sprintf("Wait %d seconds before retrying.", ra),
		), ra
	}
	if stderrors.Is(err, mtproto.ErrUnsupportedParseMode) || stderrors.Is(err, mtproto.ErrInvalidMarkup) {
		return errors.ErrInvalidArgument.New(err.Error()), 0
	}
	errMsg := err.Error()
	for _, pollCode := range []string{"MESSAGE_POLL_CLOSED", "REVOTE_NOT_ALLOWED", "OPTION_INVALID", "OPTIONS_TOO_MUCH", "POLL_VOTE_REQUIRED", "POLL_UNSUPPORTED"} {
		if strings.Contains(errMsg, pollCode) {
			return errors.ErrInvalidArgument.New(errMsg), 0
		}
	}
	if stderrors.Is(err, errors.ErrInvalidArgument) || stderrors.Is(err, errors.ErrNotFound) || stderrors.Is(err, errors.ErrUnavailable) {
		return err, 0
	}
	return errors.ErrUpstream.New(err.Error()), 0
}
