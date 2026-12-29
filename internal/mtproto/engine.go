package mtproto

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/telegram/user"
	"github.com/gotd/td/tg"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// EngineOptions configures a live gotd/td MTProto User engine.
type EngineOptions struct {
	AppID       int
	AppHash     string
	BoundTGID   int64
	SessionPath string
	Proxy       config.ProxyConfig
	Store       *store.Store
	Media       *media.Manager
	Logger      zerolog.Logger
	// Optional overrides for local tgtest / tests.
	DCList     dcs.List
	PublicKeys []telegram.PublicKey
	Resolver   dcs.Resolver
}

// Engine implements UserBackend over gotd/td/telegram/user with:
//   - LateUpdateHook double-hook binding (M8 / C3)
//   - StopOnApplyError + SQLite UpdatesAdapter + PeersStorage
//   - C4 malformed message degradation (only storage errors halt updates.Manager)
//   - Gap-as-hole synchronous callbacks (SPEC v3 §1.2.3, no gaprecovery background polling)
//   - differenceAwareHandler for M5 difference-replay read protection
//   - AllowCDN: true + fileref.Message media downloader (R7)
type Engine struct {
	opts     EngineOptions
	logger   zerolog.Logger
	lateHook *LateUpdateHook

	mu           sync.RWMutex
	cb           UpdateCallbacks
	u            *user.User
	rawAPI       *tg.Client // optional override for tgmock/invoker unit tests
	self         *UserProfile
	state        BackendState
	stateGen     uint64
	floodTimer   *time.Timer
	mediaFetcher *media.MTProtoFetcher
}

type differenceReplayCtxKey struct{}

// WithDifferenceReplay marks ctx as executing inside a gotd getDifference / getChannelDifference
// replay batch (SPEC v3 §1.3.1 / M5).
func WithDifferenceReplay(ctx context.Context) context.Context {
	return context.WithValue(ctx, differenceReplayCtxKey{}, true)
}

// IsDifferenceReplay reports whether ctx is inside a gotd difference replay batch.
func IsDifferenceReplay(ctx context.Context) bool {
	v, _ := ctx.Value(differenceReplayCtxKey{}).(bool)
	return v
}

type differenceAwareHandler struct {
	next telegram.UpdateHandler
}

// NewDifferenceAwareHandler wraps next so any update batch containing gotd's difference replay
// marker (UpdateNewMessage / UpdateNewChannelMessage with Pts == -1, gotd updates/utils.go:63-82)
// propagates WithDifferenceReplay(ctx) to downstream handlers (SPEC v3 §1.3.1 / M5).
func NewDifferenceAwareHandler(next telegram.UpdateHandler) telegram.UpdateHandler {
	return &differenceAwareHandler{next: next}
}

func (h *differenceAwareHandler) Handle(ctx context.Context, u tg.UpdatesClass) error {
	if batchHasDifferenceMarker(u) {
		ctx = WithDifferenceReplay(ctx)
	}
	return h.next.Handle(ctx, u)
}

func batchHasDifferenceMarker(u tg.UpdatesClass) bool {
	if u == nil {
		return false
	}
	checkUpdate := func(upd tg.UpdateClass) bool {
		switch m := upd.(type) {
		case *tg.UpdateNewMessage:
			return m != nil && m.Pts == -1
		case *tg.UpdateNewChannelMessage:
			return m != nil && m.Pts == -1
		case *tg.UpdateReadHistoryInbox:
			return m != nil && m.Pts == -1
		default:
			return false
		}
	}
	switch v := u.(type) {
	case *tg.Updates:
		for _, upd := range v.Updates {
			if checkUpdate(upd) {
				return true
			}
		}
	case *tg.UpdatesCombined:
		for _, upd := range v.Updates {
			if checkUpdate(upd) {
				return true
			}
		}
	case *tg.UpdateShort:
		return checkUpdate(v.Update)
	}
	return false
}

// NewEngineWithInvoker creates an Engine backed directly by a tg.Invoker (for tgmock unit tests).
func NewEngineWithInvoker(invoker tg.Invoker, st *store.Store, self *UserProfile, logger zerolog.Logger) *Engine {
	return &Engine{
		opts: EngineOptions{
			Store:  st,
			Logger: logger,
		},
		logger:   logger,
		lateHook: NewLateUpdateHook(logger, nil),
		rawAPI:   tg.NewClient(invoker),
		self:     self,
		state:    BackendState{ConnectionState: contract.ConnectionStateConnected},
	}
}

var _ UserBackend = (*Engine)(nil)

// NewEngine constructs an unstarted MTProto Engine.
func NewEngine(opts EngineOptions) (*Engine, error) {
	if opts.AppID <= 0 || strings.TrimSpace(opts.AppHash) == "" {
		return nil, fmt.Errorf("mtproto: appID and appHash are required")
	}
	if opts.Store == nil {
		return nil, fmt.Errorf("mtproto: store is required")
	}
	if opts.SessionPath == "" {
		return nil, fmt.Errorf("mtproto: session path is required")
	}
	e := &Engine{
		opts:   opts,
		logger: opts.Logger,
		state: BackendState{
			ConnectionState: contract.ConnectionStateConnecting,
		},
	}
	return e, nil
}

// SetCallbacks installs the UserService update callbacks before Start.
func (e *Engine) SetCallbacks(cb UpdateCallbacks) {
	e.mu.Lock()
	e.cb = cb
	e.mu.Unlock()
}

func (e *Engine) callbacks() UpdateCallbacks {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.cb
}

func (e *Engine) updateState(st BackendState) {
	e.mu.Lock()
	if st.DCID == 0 {
		st.DCID = e.state.DCID
	}
	if e.floodTimer != nil {
		e.floodTimer.Stop()
		e.floodTimer = nil
	}
	e.stateGen++
	gen := e.stateGen
	e.state = st
	if st.ConnectionState == contract.ConnectionStateFloodWait && !st.FloodWaitUntil.IsZero() {
		delay := time.Until(st.FloodWaitUntil)
		if delay < 0 {
			delay = 0
		}
		e.floodTimer = time.AfterFunc(delay, func() {
			e.clearExpiredFloodWait(gen)
		})
	}
	cb := e.cb.OnStateChanged
	e.mu.Unlock()
	if cb != nil {
		cb(st)
	}
}

func (e *Engine) clearExpiredFloodWait(gen uint64) {
	e.mu.Lock()
	if e.stateGen != gen || e.state.ConnectionState != contract.ConnectionStateFloodWait {
		e.mu.Unlock()
		return
	}
	e.floodTimer = nil
	e.stateGen++
	next := BackendState{
		ConnectionState: contract.ConnectionStateConnected,
		DCID:            e.state.DCID,
	}
	e.state = next
	cb := e.cb.OnStateChanged
	e.mu.Unlock()
	if cb != nil {
		cb(next)
	}
}

// State returns the latest backend connection state snapshot.
func (e *Engine) State() BackendState {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.state
}

// Self returns the authenticated user's profile (nil before Start succeeds).
func (e *Engine) Self() *UserProfile {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.self == nil {
		return nil
	}
	cp := *e.self
	return &cp
}

// MediaFetchers returns the MTProto SourceFetcher and StreamFetcher (AllowCDN: true, R7).
func (e *Engine) MediaFetchers() (media.SourceFetcher, media.StreamFetcher) {
	e.mu.RLock()
	mf := e.mediaFetcher
	e.mu.RUnlock()
	if mf == nil {
		return nil, nil
	}
	return mf, mf
}

// Start creates and starts the underlying gotd/td/telegram/user runtime, binding LateUpdateHook
// immediately after user.New returns (M8 / C3).
func (e *Engine) Start(ctx context.Context) error {
	resolver := e.opts.Resolver
	if resolver == nil {
		var err error
		resolver, err = BuildResolver(e.opts.Proxy)
		if err != nil {
			e.updateState(BackendState{
				ConnectionState: contract.ConnectionStateProxyError,
				StateDetail:     err.Error(),
			})
			return err
		}
	}

	e.lateHook = NewLateUpdateHook(e.logger, func(applyErr error) {
		if cb := e.callbacks().OnRestartRequested; cb != nil {
			cb(applyErr)
		}
	})

	middlewares := BuildMiddlewares(MiddlewareOptions{
		Logger:   e.logger,
		LateHook: e.lateHook,
		OnFrozen: func(err error) {
			e.updateState(BackendState{
				ConnectionState: contract.ConnectionStateFrozen,
				StateDetail:     err.Error(),
			})
		},
		OnAuthLost: func(err error) {
			e.updateState(BackendState{
				ConnectionState: contract.ConnectionStateAuthExpired,
				StateDetail:     err.Error(),
			})
		},
		OnLongFloodWait: func(until time.Time, err error) {
			e.updateState(BackendState{
				ConnectionState: contract.ConnectionStateFloodWait,
				StateDetail:     err.Error(),
				FloodWaitUntil:  until,
			})
		},
	})

	updatesAdapter := store.NewUpdatesAdapter(e.opts.Store)
	peersStorage := store.NewPeersStorage(e.opts.Store)

	dispatcher := tg.NewUpdateDispatcher()
	e.RegisterDispatcher(dispatcher)

	dcList := e.opts.DCList
	if len(dcList.Options) == 0 {
		dcList = DefaultDCList()
	}

	clientOpts := telegram.Options{
		AllowCDN:          true,
		FilePoolSize:      2,
		FileConnRequests:  4,
		DownloadScheduler: &downloader.SchedulerOptions{Min: 1, Start: 4, Max: 8},
		Device:            DefaultDeviceConfig(),
		Resolver:          resolver,
		DCList:            dcList,
		PublicKeys:        e.opts.PublicKeys,
		SessionStorage:    &session.FileStorage{Path: e.opts.SessionPath},
		Middlewares:       middlewares,
		OnAuthLost: func(_ context.Context, err error) error {
			e.updateState(BackendState{
				ConnectionState: contract.ConnectionStateAuthExpired,
				StateDetail:     err.Error(),
			})
			return err
		},
		OnFrozen: func(_ context.Context, st telegram.FreezeState) {
			detail := "account is frozen by Telegram"
			if st.AppealURL != "" {
				detail += " (" + st.AppealURL + ")"
			}
			e.updateState(BackendState{
				ConnectionState: contract.ConnectionStateFrozen,
				StateDetail:     detail,
			})
		},
		OnConnectionStateEvent: func(ev telegram.ConnectionStateEvent) {
			cur := e.State()
			// Never overwrite terminal auth_expired or frozen states with transient connection events.
			if cur.ConnectionState == contract.ConnectionStateAuthExpired || cur.ConnectionState == contract.ConnectionStateFrozen {
				return
			}
			switch ev.State {
			case telegram.ConnectionStateReady:
				e.updateState(BackendState{
					ConnectionState: contract.ConnectionStateConnected,
					DCID:            ev.DC,
				})
			case telegram.ConnectionStateConnecting:
				e.updateState(BackendState{
					ConnectionState: contract.ConnectionStateConnecting,
					DCID:            ev.DC,
				})
			case telegram.ConnectionStateDisconnected:
				e.updateState(BackendState{
					ConnectionState: contract.ConnectionStateReconnecting,
					DCID:            ev.DC,
				})
			}
		},
	}

	u, err := user.New(e.opts.AppID, e.opts.AppHash, user.Options{
		Client:  clientOpts,
		UserID:  e.opts.BoundTGID,
		Handler: NewDifferenceAwareHandler(dispatcher),
		Updates: updates.Config{
			StopOnApplyError: true,
			Storage:          updatesAdapter,
			AccessHasher:     updatesAdapter,
			UserAccessHasher: updatesAdapter,
			OnChannelInaccessible: func(channelID int64) {
				_ = updatesAdapter.MarkChannelInaccessible(context.Background(), channelID)
			},
			OnTooLong: func() {
				// M4: Execute synchronously BEFORE returning to gotd so tail holes are persisted
				// before any subsequent difference messages arrive!
				if cb := e.callbacks().OnTooLong; cb != nil {
					cb(context.Background())
				}
			},
			OnChannelGap: func(gap updates.ChannelGap) {
				// M4: Synchronously map gap.Messages & invoke OnChannelGap without background gaprecovery polling.
				peer, pErr := tgid.FromChannel(gap.ChannelID)
				if pErr != nil {
					return
				}
				cb := e.callbacks().OnChannelGap
				if cb == nil {
					return
				}
				gapCtx := context.Background()
				ents := buildEntities(gap.Users, gap.Chats)
				e.cacheEntities(gapCtx, ents)

				self := e.Self()
				var selfID int64
				var selfUsername string
				if self != nil {
					selfID = self.ID
					selfUsername = self.Username
				}

				mappedUsers := make([]store.UserRecord, 0, len(gap.Users))
				for _, uClass := range gap.Users {
					if usr, ok := uClass.(*tg.User); ok && usr != nil {
						rec := mapper.MapTGUser(usr)
						if ref := e.registerUserAvatar(gapCtx, usr); ref != "" {
							rec.AvatarFileID = ref
						}
						mappedUsers = append(mappedUsers, rec)
					}
				}
				mappedMsgs := make([]*mapper.MappedMessage, 0, len(gap.Messages))
				for _, mc := range gap.Messages {
					m, mErr := mapper.MapTGMessage(gapCtx, mc, ents, selfID, selfUsername, e.opts.Media)
					if mErr != nil {
						e.logger.Warn().Err(mErr).Int64("channel_id", gap.ChannelID).Msg("channel gap skipped malformed message (C4)")
						continue
					}
					mappedMsgs = append(mappedMsgs, m)
				}
				cb(gapCtx, ChannelGapEvent{
					ChannelID:  gap.ChannelID,
					SessionID:  peer.SessionID(),
					LocalPts:   gap.LocalPts,
					RemotePts:  gap.RemotePts,
					TopMessage: int64(gap.TopMessage),
					Messages:   mappedMsgs,
					Users:      mappedUsers,
					BlockPts: func(reason error) {
						updatesAdapter.BlockChannelPts(gap.ChannelID, reason)
					},
				})
			},
		},
		Peers: peers.Options{
			Storage: peersStorage,
		},
	})
	if err != nil {
		return fmt.Errorf("mtproto: create user client: %w", err)
	}

	// M8: Bind LateUpdateHook immediately after user.New returns!
	e.lateHook.Bind(u.Updates())

	if err := u.Start(ctx); err != nil {
		if errors.Is(err, user.ErrNotAuthorized) || telegram.IsAuthLost(err) {
			e.updateState(BackendState{
				ConnectionState: contract.ConnectionStateAuthExpired,
				StateDetail:     err.Error(),
			})
		} else if telegram.IsFrozen(err) {
			e.updateState(BackendState{
				ConnectionState: contract.ConnectionStateFrozen,
				StateDetail:     err.Error(),
			})
		}
		return err
	}

	selfTG := u.Self()
	dcID := 0
	if cfg, ok := loadSessionDC(ctx, e.opts.SessionPath); ok {
		dcID = cfg
	}
	prof := &UserProfile{
		ID:           selfTG.ID,
		Username:     selfTG.Username,
		FirstName:    selfTG.FirstName,
		LastName:     selfTG.LastName,
		Phone:        selfTG.Phone,
		PhoneMasked:  mapper.MaskPhone(selfTG.Phone),
		AvatarFileID: e.registerUserAvatar(ctx, selfTG),
		Premium:      selfTG.Premium,
		DCID:         dcID,
	}

	mf := &media.MTProtoFetcher{
		Downloader: &media.GotdDownloader{
			Client:            u.Client(),
			ResolvePeer:       e.resolveInputPeerBySessionID,
			ResolveAvatarPeer: e.resolveAvatarInputPeerForAsset,
			OnFileReferenceRefreshed: func(rCtx context.Context, asset store.MediaAssetRecord, newRef []byte, newAccessHash int64) error {
				if e.opts.Store == nil {
					return nil
				}
				if err := e.opts.Store.UpdateMediaFileReference(rCtx, asset.FileID, asset.TGFileID, newRef, newAccessHash); err != nil {
					e.logger.Warn().Err(err).Str("file_id", asset.FileID).Int64("tg_file_id", asset.TGFileID).Msg("persist refreshed file_reference failed")
					return err
				}
				return nil
			},
		},
	}

	e.mu.Lock()
	e.u = u
	e.self = prof
	e.mediaFetcher = mf
	e.mu.Unlock()

	if e.opts.Media != nil {
		// Wire StreamFetcher before SourceFetcher so SetFetcher's readiness broadcast sees both wired (S-2).
		e.opts.Media.SetStreamFetcher(mf)
		e.opts.Media.SetFetcher(mf)
	}

	e.updateState(BackendState{
		ConnectionState: contract.ConnectionStateConnected,
		DCID:            dcID,
	})
	return nil
}

// Wait blocks until the underlying user client exits or ctx cancels.
func (e *Engine) Wait(ctx context.Context) error {
	e.mu.RLock()
	u := e.u
	e.mu.RUnlock()
	if u == nil {
		return nil
	}
	return u.Wait(ctx)
}

// Close shuts down the gotd/td user client.
func (e *Engine) Close() error {
	e.mu.Lock()
	u := e.u
	e.stateGen++
	if e.floodTimer != nil {
		e.floodTimer.Stop()
		e.floodTimer = nil
	}
	e.mu.Unlock()
	if u != nil {
		return u.Close()
	}
	return nil
}

// RegisterDispatcher attaches MTProto update handlers onto a tg.UpdateDispatcher.
func (e *Engine) RegisterDispatcher(d tg.UpdateDispatcher) {
	handleMsg := func(ctx context.Context, ents tg.Entities, msg tg.MessageClass, isEdit bool) error {
		e.cacheEntities(ctx, ents)
		self := e.Self()
		var selfID int64
		var selfUsername string
		if self != nil {
			selfID = self.ID
			selfUsername = self.Username
		}
		mapped, err := mapper.MapTGMessage(ctx, msg, ents, selfID, selfUsername, e.opts.Media)
		if err != nil {
			// C4: Only storage errors (ErrMediaRegister) return to updates.Manager; malformed messages degrade to log.
			if errors.Is(err, mapper.ErrMediaRegister) {
				return err
			}
			e.logger.Warn().Err(err).Msg("degrading malformed incoming MTProto message (C4)")
			return nil
		}
		if e.opts.Store != nil && mapped.Message.SenderID != "" {
			if uid, parseErr := strconv.ParseInt(mapped.Message.SenderID, 10, 64); parseErr == nil {
				if usr, ok := ents.Users[uid]; ok && usr != nil {
					rec := mapper.MapTGUser(usr)
					if ref := e.registerUserAvatar(ctx, usr); ref != "" {
						rec.AvatarFileID = ref
					}
					_, _ = e.opts.Store.UpsertUser(ctx, rec)
				}
			}
		}
		if cb := e.callbacks().OnMessage; cb != nil {
			return cb(ctx, mapped, isEdit)
		}
		return nil
	}

	d.OnNewMessage(func(ctx context.Context, ents tg.Entities, u *tg.UpdateNewMessage) error {
		return handleMsg(ctx, ents, u.Message, false)
	})
	d.OnNewChannelMessage(func(ctx context.Context, ents tg.Entities, u *tg.UpdateNewChannelMessage) error {
		return handleMsg(ctx, ents, u.Message, false)
	})
	d.OnEditMessage(func(ctx context.Context, ents tg.Entities, u *tg.UpdateEditMessage) error {
		return handleMsg(ctx, ents, u.Message, true)
	})
	d.OnEditChannelMessage(func(ctx context.Context, ents tg.Entities, u *tg.UpdateEditChannelMessage) error {
		return handleMsg(ctx, ents, u.Message, true)
	})
	d.OnDeleteMessages(func(ctx context.Context, _ tg.Entities, u *tg.UpdateDeleteMessages) error {
		if len(u.Messages) == 0 {
			return nil
		}
		ids := make([]int64, len(u.Messages))
		for i, id := range u.Messages {
			ids[i] = int64(id)
		}
		if cb := e.callbacks().OnDeleteNonChannel; cb != nil {
			return cb(ctx, ids)
		}
		return nil
	})
	d.OnDeleteChannelMessages(func(ctx context.Context, _ tg.Entities, u *tg.UpdateDeleteChannelMessages) error {
		if len(u.Messages) == 0 {
			return nil
		}
		peer, err := tgid.FromChannel(u.ChannelID)
		if err != nil {
			return nil
		}
		ids := make([]int64, len(u.Messages))
		for i, id := range u.Messages {
			ids[i] = int64(id)
		}
		if cb := e.callbacks().OnDeleteChannel; cb != nil {
			return cb(ctx, peer.SessionID(), ids)
		}
		return nil
	})
	d.OnMessageReactions(func(ctx context.Context, _ tg.Entities, u *tg.UpdateMessageReactions) error {
		peer, err := tgid.FromTGPeer(u.Peer)
		if err != nil {
			return nil
		}
		reactions := convertReactionCounts(u.Reactions.Results)
		if cb := e.callbacks().OnReactionsUpdated; cb != nil {
			return cb(ctx, peer.SessionID(), int64(u.MsgID), reactions, u.Reactions.Min)
		}
		return nil
	})
	d.OnMessagePoll(func(ctx context.Context, _ tg.Entities, u *tg.UpdateMessagePoll) error {
		if cb := e.callbacks().OnPollUpdated; cb != nil {
			return cb(ctx, convertUpdateMessagePoll(u))
		}
		return nil
	})
	d.OnUserName(func(ctx context.Context, ents tg.Entities, u *tg.UpdateUserName) error {
		e.cacheEntities(ctx, ents)
		if usr, ok := ents.Users[u.UserID]; ok && usr != nil {
			rec := mapper.MapTGUser(usr)
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			if cb := e.callbacks().OnUserUpdated; cb != nil {
				return cb(ctx, rec)
			}
		}
		return nil
	})
	d.OnUserStatus(func(_ context.Context, _ tg.Entities, u *tg.UpdateUserStatus) error {
		if u == nil || u.UserID <= 0 {
			return nil
		}
		if cb := e.callbacks().OnUserStatus; cb != nil {
			cb(strconv.FormatInt(u.UserID, 10), MapTGUserStatus(u.Status, false))
		}
		return nil
	})
	d.OnPinnedMessages(func(ctx context.Context, ents tg.Entities, u *tg.UpdatePinnedMessages) error {
		e.cacheEntities(ctx, ents)
		if u == nil || len(u.Messages) == 0 {
			return nil
		}
		peer, err := tgid.FromTGPeer(u.Peer)
		if err != nil {
			return nil
		}
		ids := make([]int64, len(u.Messages))
		for i, id := range u.Messages {
			ids[i] = int64(id)
		}
		if cb := e.callbacks().OnPinnedMessages; cb != nil {
			return cb(ctx, peer.SessionID(), u.Pinned, ids)
		}
		return nil
	})
	d.OnPinnedChannelMessages(func(ctx context.Context, ents tg.Entities, u *tg.UpdatePinnedChannelMessages) error {
		e.cacheEntities(ctx, ents)
		if u == nil || len(u.Messages) == 0 {
			return nil
		}
		peer, err := tgid.FromChannel(u.ChannelID)
		if err != nil {
			return nil
		}
		ids := make([]int64, len(u.Messages))
		for i, id := range u.Messages {
			ids[i] = int64(id)
		}
		if cb := e.callbacks().OnPinnedMessages; cb != nil {
			return cb(ctx, peer.SessionID(), u.Pinned, ids)
		}
		return nil
	})
	d.OnChannel(func(ctx context.Context, ents tg.Entities, u *tg.UpdateChannel) error {
		e.cacheEntities(ctx, ents)
		if u == nil || u.ChannelID <= 0 {
			return nil
		}
		peer, err := tgid.FromChannel(u.ChannelID)
		if err != nil {
			return nil
		}
		var (
			left bool
			conv *store.ConversationRecord
		)
		if ch, ok := ents.Channels[u.ChannelID]; ok && ch != nil {
			left = ch.Left
			if !left {
				conv = e.buildConversationFromTGChannel(ctx, ch)
			}
		} else {
			// CRITICAL (Opus R3 #6): gotd tg.Entities omits *tg.ChannelForbidden, so actively query
			// channels.getChannels before deciding membership.
			var resolved bool
			left, conv, resolved = e.resolveChannelMembershipFallback(ctx, u.ChannelID)
			if !resolved {
				return nil
			}
		}
		if cb := e.callbacks().OnChannelMembership; cb != nil {
			return cb(ctx, peer.SessionID(), left, conv)
		}
		return nil
	})
	d.OnChat(func(ctx context.Context, ents tg.Entities, u *tg.UpdateChat) error {
		e.cacheEntities(ctx, ents)
		if u == nil || u.ChatID <= 0 {
			return nil
		}
		peer, err := tgid.FromChat(u.ChatID)
		if err != nil {
			return nil
		}
		var (
			left bool
			conv *store.ConversationRecord
		)
		if chat, ok := ents.Chats[u.ChatID]; ok && chat != nil {
			left = chat.Left || chat.Deactivated
			if !left {
				conv = e.buildConversationFromTGChat(ctx, chat)
			}
		} else {
			var resolved bool
			left, conv, resolved = e.resolveChatMembershipFallback(ctx, u.ChatID)
			if !resolved {
				return nil
			}
		}
		if cb := e.callbacks().OnChannelMembership; cb != nil {
			return cb(ctx, peer.SessionID(), left, conv)
		}
		return nil
	})
	d.OnNotifySettings(func(ctx context.Context, _ tg.Entities, u *tg.UpdateNotifySettings) error {
		if u == nil || u.Peer == nil {
			return nil
		}
		// SPEC v2 §4.5: ONLY handle *tg.NotifyPeer; explicitly skip *tg.NotifyForumTopic and global defaults.
		np, ok := u.Peer.(*tg.NotifyPeer)
		if !ok || np == nil || np.Peer == nil {
			return nil
		}
		peer, err := tgid.FromTGPeer(np.Peer)
		if err != nil {
			return nil
		}
		hasNotify, muted, muteUntil := extractNotifyMute(u.NotifySettings, time.Now())
		if !hasNotify {
			return nil
		}
		if cb := e.callbacks().OnNotifySettings; cb != nil {
			return cb(ctx, peer.SessionID(), muted, muteUntil)
		}
		return nil
	})
	d.OnPeerBlocked(func(ctx context.Context, _ tg.Entities, u *tg.UpdatePeerBlocked) error {
		if u == nil || u.PeerID == nil || u.BlockedMyStoriesFrom {
			return nil
		}
		peer, err := tgid.FromTGPeer(u.PeerID)
		if err != nil {
			return nil
		}
		if cb := e.callbacks().OnPeerBlocked; cb != nil {
			return cb(ctx, peer.SessionID(), u.Blocked)
		}
		return nil
	})
	d.OnReadHistoryInbox(func(ctx context.Context, _ tg.Entities, u *tg.UpdateReadHistoryInbox) error {
		if u == nil || u.Peer == nil || u.MaxID <= 0 {
			return nil
		}
		peer, err := tgid.FromTGPeer(u.Peer)
		if err != nil {
			return nil
		}
		topMsgID, _ := u.GetTopMsgID()
		if cb := e.callbacks().OnReadInbox; cb != nil {
			return cb(ctx, ReadInboxUpdate{
				SessionID:          peer.SessionID(),
				TopMsgID:           topMsgID,
				MaxID:              int64(u.MaxID),
				HasStillUnread:     true,
				StillUnreadCount:   u.StillUnreadCount,
				Pts:                u.Pts,
				PtsCount:           u.PtsCount,
				IsChannel:          false,
				InDifferenceReplay: IsDifferenceReplay(ctx),
			})
		}
		return nil
	})
	d.OnReadChannelInbox(func(ctx context.Context, _ tg.Entities, u *tg.UpdateReadChannelInbox) error {
		if u == nil || u.ChannelID <= 0 || u.MaxID <= 0 {
			return nil
		}
		peer, err := tgid.FromChannel(u.ChannelID)
		if err != nil {
			return nil
		}
		if cb := e.callbacks().OnReadInbox; cb != nil {
			return cb(ctx, ReadInboxUpdate{
				SessionID:          peer.SessionID(),
				MaxID:              int64(u.MaxID),
				HasStillUnread:     true,
				StillUnreadCount:   u.StillUnreadCount,
				Pts:                u.Pts,
				IsChannel:          true,
				InDifferenceReplay: IsDifferenceReplay(ctx),
			})
		}
		return nil
	})
	d.OnReadChannelDiscussionInbox(func(ctx context.Context, _ tg.Entities, u *tg.UpdateReadChannelDiscussionInbox) error {
		if u == nil || u.ChannelID <= 0 || u.TopMsgID <= 0 || u.ReadMaxID <= 0 {
			return nil
		}
		peer, err := tgid.FromChannel(u.ChannelID)
		if err != nil {
			return nil
		}
		if cb := e.callbacks().OnReadInbox; cb != nil {
			return cb(ctx, ReadInboxUpdate{
				SessionID:          peer.SessionID(),
				TopMsgID:           u.TopMsgID,
				MaxID:              int64(u.ReadMaxID),
				HasStillUnread:     false,
				IsChannel:          true,
				InDifferenceReplay: IsDifferenceReplay(ctx),
			})
		}
		return nil
	})
	d.OnReadHistoryOutbox(func(ctx context.Context, _ tg.Entities, u *tg.UpdateReadHistoryOutbox) error {
		if u == nil || u.Peer == nil || u.MaxID <= 0 {
			return nil
		}
		peer, err := tgid.FromTGPeer(u.Peer)
		if err != nil {
			return nil
		}
		if cb := e.callbacks().OnReadOutbox; cb != nil {
			return cb(ctx, peer.SessionID(), int64(u.MaxID))
		}
		return nil
	})
	d.OnReadChannelOutbox(func(ctx context.Context, _ tg.Entities, u *tg.UpdateReadChannelOutbox) error {
		if u == nil || u.ChannelID <= 0 || u.MaxID <= 0 {
			return nil
		}
		peer, err := tgid.FromChannel(u.ChannelID)
		if err != nil {
			return nil
		}
		if cb := e.callbacks().OnReadOutbox; cb != nil {
			return cb(ctx, peer.SessionID(), int64(u.MaxID))
		}
		return nil
	})
	d.OnTranscribedAudio(func(ctx context.Context, _ tg.Entities, u *tg.UpdateTranscribedAudio) error {
		if u == nil || u.Peer == nil || u.MsgID <= 0 {
			return nil
		}
		peer, err := tgid.FromTGPeer(u.Peer)
		if err != nil {
			return nil
		}
		if cb := e.callbacks().OnTranscribedAudio; cb != nil {
			return cb(ctx, TranscribeAudioUpdate{
				SessionID:       peer.SessionID(),
				MsgID:           int64(u.MsgID),
				TranscriptionID: u.TranscriptionID,
				Text:            u.Text,
				Pending:         u.Pending,
			})
		}
		return nil
	})
}

func (e *Engine) cacheEntities(ctx context.Context, ents tg.Entities) {
	if e == nil {
		return
	}
	e.observeUsersPresence(ents.Users)
	if e.opts.Store == nil {
		return
	}
	for _, u := range ents.Users {
		if u == nil {
			continue
		}
		canonical, _ := mapper.ExtractUsernames(u.Username, u.Usernames)
		_ = e.opts.Store.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
			PeerKind:     "user",
			TGID:         u.ID,
			AccessHash:   u.AccessHash,
			MinOnly:      u.Min,
			UsernameNorm: canonical,
			Phone:        u.Phone,
		})
	}
	for _, ch := range ents.Channels {
		if ch == nil {
			continue
		}
		canonical, _ := mapper.ExtractUsernames(ch.Username, ch.Usernames)
		_ = e.opts.Store.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
			PeerKind:     "channel",
			TGID:         ch.ID,
			AccessHash:   ch.AccessHash,
			MinOnly:      ch.Min,
			UsernameNorm: canonical,
		})
	}
}

func (e *Engine) api() (*tg.Client, *user.User, error) {
	e.mu.RLock()
	u := e.u
	raw := e.rawAPI
	e.mu.RUnlock()
	if raw != nil {
		return raw, u, nil
	}
	if u == nil {
		return nil, nil, fmt.Errorf("mtproto: user engine is not started")
	}
	return u.API(), u, nil
}

func (e *Engine) resolveInputPeer(ctx context.Context, peer tgid.Peer) (tg.InputPeerClass, error) {
	switch peer.Kind {
	case tgid.KindUser:
		if e.opts.Store != nil {
			hash, ok, err := e.opts.Store.LookupPeerAccessHash(ctx, "user", peer.PlainID)
			if err != nil {
				return nil, err
			}
			if ok {
				return &tg.InputPeerUser{UserID: peer.PlainID, AccessHash: hash}, nil
			}
		}
		if self := e.Self(); self != nil && self.ID == peer.PlainID {
			return &tg.InputPeerSelf{}, nil
		}
		return nil, fmt.Errorf("mtproto: missing non-min access hash for user %d", peer.PlainID)
	case tgid.KindChat:
		return &tg.InputPeerChat{ChatID: peer.PlainID}, nil
	case tgid.KindChannel:
		if e.opts.Store != nil {
			hash, ok, err := e.opts.Store.LookupPeerAccessHash(ctx, "channel", peer.PlainID)
			if err != nil {
				return nil, err
			}
			if ok {
				return &tg.InputPeerChannel{ChannelID: peer.PlainID, AccessHash: hash}, nil
			}
		}
		return nil, fmt.Errorf("mtproto: missing non-min access hash for channel %d", peer.PlainID)
	default:
		return nil, fmt.Errorf("mtproto: unsupported peer kind %v", peer.Kind)
	}
}

func (e *Engine) resolveInputPeerBySessionID(ctx context.Context, sessionID string) (tg.InputPeerClass, error) {
	peer, err := tgid.ParseSessionID(sessionID)
	if err != nil {
		return nil, err
	}
	return e.resolveInputPeer(ctx, peer)
}

// resolveAvatarInputPeer resolves an InputPeer exclusively for read-only avatar photo downloads
// (InputPeerPhotoFileLocation). It prefers min_only=0 hashes, safely falls back to non-zero min_only=1
// hashes (explicitly permitted by MTProto for avatar photos), and for users without any stored hash
// attempts InputPeerUserFromMessage using the latest stored group/channel message.
func (e *Engine) resolveAvatarInputPeer(ctx context.Context, peerKind string, tgID int64) (tg.InputPeerClass, error) {
	switch peerKind {
	case "chat":
		return &tg.InputPeerChat{ChatID: tgID}, nil
	case "user":
		if e.opts.Store != nil {
			if hash, ok, err := e.opts.Store.LookupPeerAccessHash(ctx, "user", tgID); err != nil {
				return nil, err
			} else if ok {
				return &tg.InputPeerUser{UserID: tgID, AccessHash: hash}, nil
			}
			if hash, _, ok, err := e.opts.Store.LookupPeerAccessHashAny(ctx, "user", tgID); err != nil {
				return nil, err
			} else if ok {
				return &tg.InputPeerUser{UserID: tgID, AccessHash: hash}, nil
			}
		}
		if self := e.Self(); self != nil && self.ID == tgID {
			return &tg.InputPeerSelf{}, nil
		}
		if e.opts.Store != nil {
			srcSess, srcMsgID, found, err := e.opts.Store.FindLatestUserSourceMessage(ctx, strconv.FormatInt(tgID, 10))
			if err == nil && found && srcSess != "" && srcMsgID > 0 {
				if srcPeer, pErr := tgid.ParseSessionID(srcSess); pErr == nil && srcPeer.Kind != tgid.KindUser {
					srcKind := "chat"
					if srcPeer.Kind == tgid.KindChannel {
						srcKind = "channel"
					}
					if srcInputPeer, rErr := e.resolveAvatarInputPeer(ctx, srcKind, srcPeer.PlainID); rErr == nil && srcInputPeer != nil {
						return &tg.InputPeerUserFromMessage{
							Peer:   srcInputPeer,
							MsgID:  int(srcMsgID),
							UserID: tgID,
						}, nil
					}
				}
			}
		}
		return nil, fmt.Errorf("mtproto: missing avatar access hash for user %d", tgID)
	case "channel":
		if e.opts.Store != nil {
			if hash, ok, err := e.opts.Store.LookupPeerAccessHash(ctx, "channel", tgID); err != nil {
				return nil, err
			} else if ok {
				return &tg.InputPeerChannel{ChannelID: tgID, AccessHash: hash}, nil
			}
			if hash, _, ok, err := e.opts.Store.LookupPeerAccessHashAny(ctx, "channel", tgID); err != nil {
				return nil, err
			} else if ok {
				return &tg.InputPeerChannel{ChannelID: tgID, AccessHash: hash}, nil
			}
		}
		return nil, fmt.Errorf("mtproto: missing avatar access hash for channel %d", tgID)
	default:
		return nil, fmt.Errorf("mtproto: unsupported avatar peer kind %q", peerKind)
	}
}

func (e *Engine) resolveAvatarInputPeerForAsset(ctx context.Context, asset store.MediaAssetRecord) (tg.InputPeerClass, error) {
	peer, err := tgid.ParseSessionID(asset.SessionID)
	if err != nil {
		return nil, err
	}
	var peerKind string
	switch peer.Kind {
	case tgid.KindUser:
		peerKind = "user"
	case tgid.KindChat:
		peerKind = "chat"
	case tgid.KindChannel:
		peerKind = "channel"
	default:
		return nil, fmt.Errorf("mtproto: unsupported peer kind %v", peer.Kind)
	}
	return e.resolveAvatarInputPeer(ctx, peerKind, peer.PlainID)
}

// SyncDialogs pages messages.getDialogs (ExcludePinned: true on continuation pages, SPEC §4.2 N1)
// following gotd/td/telegram/query/dialogs/iter.go termination rules (M13: honors MessagesDialogsSlice.Count,
// does NOT stop early on short slices or at page 20) and calls updates.Manager.TrackChannel for every
// active supergroup/broadcast channel.
func (e *Engine) SyncDialogs(ctx context.Context, limit int) (DialogsResult, error) {
	api, u, err := e.api()
	if err != nil {
		return DialogsResult{}, err
	}
	if limit <= 0 {
		limit = 100
	}

	var out DialogsResult
	seenSess := make(map[string]struct{})
	seenUsers := make(map[string]struct{})

	offsetDate := 0
	offsetID := 0
	var offsetPeer tg.InputPeerClass = &tg.InputPeerEmpty{}
	excludePinned := false
	received := 0

	self := e.Self()
	var selfID int64
	var selfUsername string
	if self != nil {
		selfID = self.ID
		selfUsername = self.Username
	}

	for {
		batchOffsetDate := offsetDate
		batchOffsetID := offsetID
		batchOffsetPeerKey := inputPeerKey(offsetPeer)

		res, err := api.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
			ExcludePinned: excludePinned,
			OffsetDate:    offsetDate,
			OffsetID:      offsetID,
			OffsetPeer:    offsetPeer,
			Limit:         limit,
		})
		if err != nil {
			return out, err
		}

		var (
			dialogs   []tg.DialogClass
			msgs      []tg.MessageClass
			chats     []tg.ChatClass
			users     []tg.UserClass
			lastBatch bool
		)
		switch d := res.(type) {
		case *tg.MessagesDialogs:
			dialogs, msgs, chats, users = d.Dialogs, d.Messages, d.Chats, d.Users
			lastBatch = true
		case *tg.MessagesDialogsSlice:
			dialogs, msgs, chats, users = d.Dialogs, d.Messages, d.Chats, d.Users
			received += len(dialogs)
			// M13: A short page does NOT mean EOF; stop only on empty page or reaching slice.Count.
			lastBatch = len(dialogs) == 0 || (d.Count > 0 && received >= d.Count)
		default:
			return out, nil
		}

		ents := buildEntities(users, chats)
		e.cacheEntities(ctx, ents)

		msgByPeer := make(map[string]tg.MessageClass, len(msgs))
		msgDateByKey := make(map[string]int, len(msgs))
		for _, mc := range msgs {
			switch m := mc.(type) {
			case *tg.Message:
				if p, pErr := tgid.FromTGPeer(m.PeerID); pErr == nil {
					sid := p.SessionID()
					msgByPeer[sid] = m
					msgDateByKey[fmt.Sprintf("%s:%d", sid, m.ID)] = m.Date
				}
			case *tg.MessageService:
				if p, pErr := tgid.FromTGPeer(m.PeerID); pErr == nil {
					sid := p.SessionID()
					msgByPeer[sid] = m
					msgDateByKey[fmt.Sprintf("%s:%d", sid, m.ID)] = m.Date
				}
			}
			if mapped, mErr := mapper.MapTGMessage(ctx, mc, ents, selfID, selfUsername, e.opts.Media); mErr == nil {
				out.Messages = append(out.Messages, mapped)
			}
		}

		userAvatars := make(map[int64]string, len(users))
		for _, uClass := range users {
			if usr, ok := uClass.(*tg.User); ok && usr != nil {
				rec := mapper.MapTGUser(usr)
				if ref := e.registerUserAvatar(ctx, usr); ref != "" {
					rec.AvatarFileID = ref
					userAvatars[usr.ID] = ref
				}
				if _, dup := seenUsers[rec.UserID]; !dup {
					seenUsers[rec.UserID] = struct{}{}
					out.Users = append(out.Users, rec)
				}
			}
		}

		var (
			lastNonPinnedDate int
			lastNonPinnedID   int
			lastNonPinnedPeer tg.InputPeerClass
		)

		pinnedOrder := 0
		for _, dc := range dialogs {
			dlg, ok := dc.(*tg.Dialog)
			if !ok {
				continue
			}
			peer, err := tgid.FromTGPeer(dlg.Peer)
			if err != nil {
				continue
			}
			sid := peer.SessionID()
			if _, dup := seenSess[sid]; !dup {
				seenSess[sid] = struct{}{}
				conv := buildConversationFromDialog(dlg, peer, ents, &pinnedOrder)
				switch p := dlg.Peer.(type) {
				case *tg.PeerUser:
					if ref := userAvatars[p.UserID]; ref != "" {
						conv.AvatarFileID = ref
					}
				case *tg.PeerChat:
					if c, ok := ents.Chats[p.ChatID]; ok && c != nil {
						if ref := e.registerChatAvatar(ctx, sid, c.Photo); ref != "" {
							conv.AvatarFileID = ref
						}
					}
				case *tg.PeerChannel:
					if ch, ok := ents.Channels[p.ChannelID]; ok && ch != nil {
						if ref := e.registerChatAvatar(ctx, sid, ch.Photo); ref != "" {
							conv.AvatarFileID = ref
						}
					}
				}
				if topMsg, ok := msgByPeer[sid]; ok {
					switch m := topMsg.(type) {
					case *tg.Message:
						conv.LastMsgID = int64(m.ID)
						conv.LastMsgTimeMS = int64(m.Date) * 1000
						conv.LastMsgPreview = m.Message
					case *tg.MessageService:
						conv.LastMsgID = int64(m.ID)
						conv.LastMsgTimeMS = int64(m.Date) * 1000
					}
				}
				out.Conversations = append(out.Conversations, conv)
			}

			// SPEC §4.2 N1: TrackChannel for every supergroup/broadcast channel with pts & access_hash!
			if u != nil {
				if chPeer, ok := dlg.Peer.(*tg.PeerChannel); ok {
					if ch, exists := ents.Channels[chPeer.ChannelID]; exists && ch != nil && !ch.Min {
						pts := dlg.Pts
						if pts <= 0 {
							pts = 1
						}
						_ = u.Updates().TrackChannel(ctx, ch.ID, ch.AccessHash, pts)
					}
				}
			}

			if !dlg.Pinned && dlg.TopMessage > 0 {
				if dt := msgDateByKey[fmt.Sprintf("%s:%d", sid, dlg.TopMessage)]; dt > 0 {
					lastNonPinnedDate = dt
					lastNonPinnedID = dlg.TopMessage
					if ip, ipErr := e.resolveInputPeer(ctx, peer); ipErr == nil {
						lastNonPinnedPeer = ip
					}
				}
			}
		}

		if lastBatch || lastNonPinnedPeer == nil {
			break
		}
		// Loop guard: stop if cursor failed to advance.
		if lastNonPinnedDate == batchOffsetDate && lastNonPinnedID == batchOffsetID && inputPeerKey(lastNonPinnedPeer) == batchOffsetPeerKey {
			break
		}
		offsetDate = lastNonPinnedDate
		offsetID = lastNonPinnedID
		offsetPeer = lastNonPinnedPeer
		excludePinned = true
	}

	return out, nil
}

func inputPeerKey(p tg.InputPeerClass) string {
	switch v := p.(type) {
	case *tg.InputPeerUser:
		return fmt.Sprintf("u:%d", v.UserID)
	case *tg.InputPeerChat:
		return fmt.Sprintf("c:%d", v.ChatID)
	case *tg.InputPeerChannel:
		return fmt.Sprintf("ch:%d", v.ChannelID)
	default:
		return "empty"
	}
}

func buildConversationFromDialog(dlg *tg.Dialog, peer tgid.Peer, ents tg.Entities, pinnedOrder *int) store.ConversationRecord {
	muteUntil := int64(dlg.NotifySettings.MuteUntil)
	conv := store.ConversationRecord{
		SessionID:           peer.SessionID(),
		TGID:                peer.PlainID,
		PeerUserID:          peer.ContactID(),
		Membership:          contract.MembershipJoined,
		Pinned:              dlg.Pinned,
		FolderArchive:       dlg.FolderID == 1,
		MuteUntil:           muteUntil,
		Muted:               muteUntil > time.Now().Unix(),
		UnreadCount:         dlg.UnreadCount,
		UnreadMentionsCount: dlg.UnreadMentionsCount,
		ReadInboxMaxID:      int64(dlg.ReadInboxMaxID),
		ReadOutboxMaxID:     int64(dlg.ReadOutboxMaxID),
		LastMsgID:           int64(dlg.TopMessage),
		CanPost:             true,
		UpdatedAt:           time.Now().UnixMilli(),
	}
	if dlg.Pinned {
		*pinnedOrder++
		conv.PinnedOrder = *pinnedOrder
	}
	switch p := dlg.Peer.(type) {
	case *tg.PeerUser:
		conv.ChatType = contract.ChatTypePrivate
		conv.CanPinMessages = true
		conv.Title = conv.SessionID
		if usr, ok := ents.Users[p.UserID]; ok && usr != nil {
			if usr.Bot {
				conv.ChatType = contract.ChatTypeBot
			}
			canonical, all := mapper.ExtractUsernames(usr.Username, usr.Usernames)
			conv.Username = canonical
			conv.Usernames = all
			conv.Title = mapper.UserDisplayName(mapper.MapTGUser(usr))
		}
	case *tg.PeerChat:
		conv.ChatType = contract.ChatTypeGroup
		conv.Title = conv.SessionID
		if c, ok := ents.Chats[p.ChatID]; ok && c != nil {
			conv.Title = c.Title
			conv.MemberCount = c.ParticipantsCount
			conv.CanPost = !c.Left && !c.Deactivated && !c.DefaultBannedRights.SendMessages
			conv.CanPinMessages = chatCanPinMessages(c)
			conv.CanDeleteMessages = chatCanDeleteMessages(c)
		}
	case *tg.PeerChannel:
		conv.ChatType = contract.ChatTypeSupergroup
		conv.Title = conv.SessionID
		if ch, ok := ents.Channels[p.ChannelID]; ok && ch != nil {
			if ch.Broadcast && !ch.Megagroup {
				conv.ChatType = contract.ChatTypeChannel
			}
			conv.Title = ch.Title
			canonical, all := mapper.ExtractUsernames(ch.Username, ch.Usernames)
			conv.Username = canonical
			conv.Usernames = all
			conv.IsForum = ch.Forum
			conv.MemberCount = ch.ParticipantsCount
			if ch.Broadcast && !ch.Megagroup && !ch.Creator && !ch.AdminRights.PostMessages {
				conv.CanPost = false
			}
			conv.CanPinMessages = channelCanPinMessages(ch)
			conv.CanDeleteMessages = channelCanDeleteMessages(ch)
		}
	}
	return conv
}

// SyncContacts fetches address-book contacts via contacts.getContacts.
func (e *Engine) SyncContacts(ctx context.Context) (ContactsResult, error) {
	api, _, err := e.api()
	if err != nil {
		return ContactsResult{}, err
	}
	res, err := api.ContactsGetContacts(ctx, 0)
	if err != nil {
		return ContactsResult{}, err
	}
	var out ContactsResult
	contacts, ok := res.(*tg.ContactsContacts)
	if !ok {
		return out, nil
	}
	ents := buildEntities(contacts.Users, nil)
	e.cacheEntities(ctx, ents)
	for _, uClass := range contacts.Users {
		if usr, ok := uClass.(*tg.User); ok && usr != nil {
			rec := mapper.MapTGUser(usr)
			rec.IsContact = true
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			out.Users = append(out.Users, rec)
		}
	}
	return out, nil
}

// registerUserAvatar registers a lazy-loaded media:// reference for a Telegram user's profile photo
// without performing any network download during directory sync.
func (e *Engine) registerUserAvatar(ctx context.Context, usr *tg.User) string {
	if e == nil || e.opts.Media == nil || usr == nil || usr.Photo == nil {
		return ""
	}
	photo, ok := usr.Photo.(*tg.UserProfilePhoto)
	if !ok || photo == nil || photo.PhotoID == 0 {
		return ""
	}
	sid := strconv.FormatInt(usr.ID, 10)
	ref, _, err := e.opts.Media.Register(ctx, media.RegisterInput{
		SourceKey: fmt.Sprintf("avatar:user:%d:%d", usr.ID, photo.PhotoID),
		SessionID: sid,
		Kind:      "avatar",
		DCID:      photo.DCID,
		TGFileID:  photo.PhotoID,
		MIMEType:  "image/jpeg",
		Ext:       ".jpg",
	})
	if err != nil {
		return ""
	}
	return ref
}

// registerChatAvatar registers a lazy-loaded media:// reference for a Telegram chat/channel photo
// without performing any network download during directory sync.
func (e *Engine) registerChatAvatar(ctx context.Context, sessionID string, photoClass tg.ChatPhotoClass) string {
	if e == nil || e.opts.Media == nil || sessionID == "" || photoClass == nil {
		return ""
	}
	photo, ok := photoClass.(*tg.ChatPhoto)
	if !ok || photo == nil || photo.PhotoID == 0 {
		return ""
	}
	ref, _, err := e.opts.Media.Register(ctx, media.RegisterInput{
		SourceKey: fmt.Sprintf("avatar:chat:%s:%d", sessionID, photo.PhotoID),
		SessionID: sessionID,
		Kind:      "avatar",
		DCID:      photo.DCID,
		TGFileID:  photo.PhotoID,
		MIMEType:  "image/jpeg",
		Ext:       ".jpg",
	})
	if err != nil {
		return ""
	}
	return ref
}

// SyncFolders fetches Telegram Dialog Filters via messages.getDialogFilters.
func (e *Engine) SyncFolders(ctx context.Context) ([]store.FolderRecord, error) {
	api, _, err := e.api()
	if err != nil {
		return nil, err
	}
	res, err := api.MessagesGetDialogFilters(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]store.FolderRecord, 0, len(res.Filters))
	for i, df := range res.Filters {
		if rec, ok := mapper.MapTGDialogFilter(df, i); ok {
			out = append(out, rec)
		}
	}
	return out, nil
}

// SyncForumTopics fetches supergroup forum topics via messages.getForumTopics (TL Layer 237),
// paginating across >100 topics via (OffsetDate, OffsetID, OffsetTopic) when limit == 0 or > 100 (SPEC v3 §1.4.1 / M7 / M9).
// complete is true ONLY when pagination genuinely reaches the end (empty page or len(seen) >= server Count),
// never when pagination stalls on a duplicate cursor or makes zero progress.
func (e *Engine) SyncForumTopics(ctx context.Context, peer tgid.Peer, maxLimit int) ([]store.TopicRecord, bool, error) {
	api, _, err := e.api()
	if err != nil {
		return nil, false, err
	}
	inputPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return nil, false, err
	}

	var selfID int64
	var selfUsername string
	if self := e.Self(); self != nil {
		selfID = self.ID
		selfUsername = self.Username
	}

	var (
		out         []store.TopicRecord
		seenTopicID = make(map[int]struct{})
		offsetDate  int
		offsetID    int
		offsetTopic int
		complete    bool
	)

	for {
		pageLimit := 100
		if maxLimit > 0 {
			remaining := maxLimit - len(out)
			if remaining <= 0 {
				break
			}
			if remaining < pageLimit {
				pageLimit = remaining
			}
		}

		res, err := api.MessagesGetForumTopics(ctx, &tg.MessagesGetForumTopicsRequest{
			Peer:        inputPeer,
			OffsetDate:  offsetDate,
			OffsetID:    offsetID,
			OffsetTopic: offsetTopic,
			Limit:       pageLimit,
		})
		if err != nil {
			return nil, false, err
		}
		if len(res.Topics) == 0 {
			complete = true
			break
		}
		ents := entitiesFromUsersAndChats(res.Users, res.Chats)
		e.cacheEntities(ctx, ents)

		msgByID := make(map[int]tg.MessageClass, len(res.Messages))
		msgDateByID := make(map[int]int, len(res.Messages))
		for _, mc := range res.Messages {
			switch m := mc.(type) {
			case *tg.Message:
				if m != nil && m.ID > 0 {
					msgByID[m.ID] = m
					msgDateByID[m.ID] = m.Date
				}
			case *tg.MessageService:
				if m != nil && m.ID > 0 {
					msgByID[m.ID] = m
					msgDateByID[m.ID] = m.Date
				}
			}
		}

		var (
			lastFT        *tg.ForumTopic
			addedThisPage int
		)
		for _, tc := range res.Topics {
			ft, ok := tc.(*tg.ForumTopic)
			if !ok || ft == nil {
				continue
			}
			lastFT = ft
			if _, dup := seenTopicID[ft.ID]; dup {
				continue
			}
			seenTopicID[ft.ID] = struct{}{}
			addedThisPage++
			if rec, ok := mapper.MapTGForumTopicWithTopMessage(ctx, peer.SessionID(), ft, msgByID[ft.TopMessage], ents, selfID, selfUsername); ok {
				out = append(out, rec)
			}
		}

		if res.Count > 0 && len(seenTopicID) >= res.Count {
			complete = true
			break
		}
		if maxLimit > 0 && len(out) >= maxLimit {
			complete = res.Count > 0 && len(seenTopicID) >= res.Count
			break
		}
		// M9: Non-empty page with no advancing topic or zero new unique topics -> stalled (complete = false!).
		if lastFT == nil || addedThisPage == 0 {
			complete = false
			break
		}
		nextOffsetTopic := lastFT.ID
		nextOffsetID := lastFT.TopMessage
		nextOffsetDate := lastFT.Date
		if !res.OrderByCreateDate {
			if d, ok := msgDateByID[lastFT.TopMessage]; ok && d > 0 {
				nextOffsetDate = d
			}
		}
		// Anti-infinite-loop guard if server stops advancing pagination cursor (complete stays false!).
		if nextOffsetTopic == offsetTopic && nextOffsetID == offsetID && nextOffsetDate == offsetDate {
			complete = false
			break
		}
		offsetTopic = nextOffsetTopic
		offsetID = nextOffsetID
		offsetDate = nextOffsetDate
	}
	return out, complete, nil
}

// FetchPeerDialogReadState fetches server-authoritative dialog read state via messages.getPeerDialogs (SPEC v3 §1.3.2).
func (e *Engine) FetchPeerDialogReadState(ctx context.Context, peer tgid.Peer) (PeerDialogReadState, error) {
	api, _, err := e.api()
	if err != nil {
		return PeerDialogReadState{}, err
	}
	inputPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return PeerDialogReadState{}, err
	}
	res, err := api.MessagesGetPeerDialogs(WithInteractive(ctx), []tg.InputDialogPeerClass{
		&tg.InputDialogPeer{Peer: inputPeer},
	})
	if err != nil {
		return PeerDialogReadState{}, err
	}
	ents := entitiesFromUsersAndChats(res.Users, res.Chats)
	e.cacheEntities(ctx, ents)

	var selfID int64
	var selfUsername string
	if self := e.Self(); self != nil {
		selfID = self.ID
		selfUsername = self.Username
	}

	var users []store.UserRecord
	for _, uc := range res.Users {
		if usr, ok := uc.(*tg.User); ok && usr != nil {
			rec := mapper.MapTGUser(usr)
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			users = append(users, rec)
		}
	}

	msgByID := make(map[int]tg.MessageClass, len(res.Messages))
	mappedByID := make(map[int]*mapper.MappedMessage, len(res.Messages))
	for _, mc := range res.Messages {
		switch m := mc.(type) {
		case *tg.Message:
			if m != nil && m.ID > 0 {
				msgByID[m.ID] = m
			}
		case *tg.MessageService:
			if m != nil && m.ID > 0 {
				msgByID[m.ID] = m
			}
		}
		if mm, mErr := mapper.MapTGMessage(ctx, mc, ents, selfID, selfUsername, e.opts.Media); mErr == nil {
			if mm.Message.SessionID == peer.SessionID() {
				mappedByID[int(mm.Message.MsgID)] = mm
			}
		}
	}

	var topics []store.TopicRecord
	if rawTopics, ok := res.GetTopics(); ok {
		for _, tc := range rawTopics {
			if ft, ok := tc.(*tg.ForumTopic); ok && ft != nil {
				if rec, ok := mapper.MapTGForumTopicWithTopMessage(ctx, peer.SessionID(), ft, msgByID[ft.TopMessage], ents, selfID, selfUsername); ok {
					topics = append(topics, rec)
				}
			}
		}
	}

	targetSID := peer.SessionID()
	for _, dc := range res.Dialogs {
		dlg, ok := dc.(*tg.Dialog)
		if !ok || dlg == nil {
			continue
		}
		dlgPeer, pErr := tgid.FromTGPeer(dlg.Peer)
		if pErr != nil || dlgPeer.SessionID() != targetSID {
			continue
		}
		pts, _ := dlg.GetPts()
		out := PeerDialogReadState{
			SessionID:           targetSID,
			ReadInboxMaxID:      int64(dlg.ReadInboxMaxID),
			ReadOutboxMaxID:     int64(dlg.ReadOutboxMaxID),
			UnreadCount:         dlg.UnreadCount,
			UnreadMentionsCount: dlg.UnreadMentionsCount,
			TopMessage:          int64(dlg.TopMessage),
			Pts:                 pts,
			Topics:              topics,
			Users:               users,
		}
		if mm := mappedByID[dlg.TopMessage]; mm != nil {
			out.TopMappedMessage = mm
			out.TopTimeMS = mm.Message.TimestampMS
			out.TopPreview = mm.Conversation.LastMsgPreview
		}
		return out, nil
	}
	return PeerDialogReadState{}, fmt.Errorf("mtproto: dialog not found in getPeerDialogs for %s", targetSID)
}

// FetchForumTopicsByID fetches server-authoritative topic read state via messages.getForumTopicsByID (SPEC v3 §1.3.2).
func (e *Engine) FetchForumTopicsByID(ctx context.Context, peer tgid.Peer, topicIDs []int) ([]ForumTopicReadState, error) {
	if len(topicIDs) == 0 {
		return nil, nil
	}
	api, _, err := e.api()
	if err != nil {
		return nil, err
	}
	inputPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return nil, err
	}
	res, err := api.MessagesGetForumTopicsByID(WithInteractive(ctx), &tg.MessagesGetForumTopicsByIDRequest{
		Peer:   inputPeer,
		Topics: topicIDs,
	})
	if err != nil {
		return nil, err
	}
	ents := entitiesFromUsersAndChats(res.Users, res.Chats)
	e.cacheEntities(ctx, ents)

	var selfID int64
	var selfUsername string
	if self := e.Self(); self != nil {
		selfID = self.ID
		selfUsername = self.Username
	}

	var users []store.UserRecord
	for _, uc := range res.Users {
		if usr, ok := uc.(*tg.User); ok && usr != nil {
			rec := mapper.MapTGUser(usr)
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			users = append(users, rec)
		}
	}

	msgByID := make(map[int]tg.MessageClass, len(res.Messages))
	mappedByID := make(map[int]*mapper.MappedMessage, len(res.Messages))
	for _, mc := range res.Messages {
		switch m := mc.(type) {
		case *tg.Message:
			if m != nil && m.ID > 0 {
				msgByID[m.ID] = m
			}
		case *tg.MessageService:
			if m != nil && m.ID > 0 {
				msgByID[m.ID] = m
			}
		}
		if mm, mErr := mapper.MapTGMessage(ctx, mc, ents, selfID, selfUsername, e.opts.Media); mErr == nil {
			if mm.Message.SessionID == peer.SessionID() {
				mappedByID[int(mm.Message.MsgID)] = mm
			}
		}
	}

	out := make([]ForumTopicReadState, 0, len(res.Topics))
	for _, tc := range res.Topics {
		ft, ok := tc.(*tg.ForumTopic)
		if !ok || ft == nil || ft.ID <= 0 {
			continue
		}
		rec, ok := mapper.MapTGForumTopicWithTopMessage(ctx, peer.SessionID(), ft, msgByID[ft.TopMessage], ents, selfID, selfUsername)
		if !ok {
			continue
		}
		state := ForumTopicReadState{
			SessionID:           peer.SessionID(),
			TopicID:             ft.ID,
			SubsessionID:        fmt.Sprintf("topic:%d", ft.ID),
			TopMessage:          int64(ft.TopMessage),
			TopTimeMS:           rec.LastReplyTimeMS,
			TopPreview:          rec.LastReplyPreview,
			ReadInboxMaxID:      int64(ft.ReadInboxMaxID),
			UnreadCount:         ft.UnreadCount,
			UnreadMentionsCount: ft.UnreadMentionsCount,
			Topic:               rec,
			Users:               users,
		}
		if mm := mappedByID[ft.TopMessage]; mm != nil {
			cp := *mm
			if ft.ID == 1 {
				cp.Message.SubsessionID = ""
			} else {
				cp.Message.SubsessionID = fmt.Sprintf("topic:%d", ft.ID)
			}
			state.TopMappedMessage = &cp
		}
		out = append(out, state)
	}
	return out, nil
}

// parseInternalReplyTopicID parses an internal topic key for messages.getReplies, accepting both
// named topics ("topic:<N>", N>1) and internal General ("topic:1" -> topID = 1, SPEC v3 §1.2.1 / 1B).
func parseInternalReplyTopicID(subsessionID string) (int, error) {
	if subsessionID == store.GeneralTopicSubsessionID {
		return 1, nil
	}
	topID, _, err := tgid.ParseTopicSubsessionID(subsessionID)
	return topID, err
}

// FetchHistory fetches one page of historical messages via messages.getHistory or messages.getReplies.
// Supports internal "topic:1" for Forum General (calling messages.getReplies(MsgID: 1), fixing 1B).
// SPEC §4.2 N1: NEVER marks exhausted solely because len(msgs) < limit
// unless Telegram returned zero messages or a non-sliced MessagesMessages response.
func (e *Engine) FetchHistory(ctx context.Context, peer tgid.Peer, subsessionID string, offsetID int, limit int) (HistoryPage, error) {
	api, _, err := e.api()
	if err != nil {
		return HistoryPage{}, err
	}
	inputPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return HistoryPage{}, err
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	var res tg.MessagesMessagesClass
	if subsessionID != "" {
		topID, parseErr := parseInternalReplyTopicID(subsessionID)
		if parseErr != nil {
			return HistoryPage{}, parseErr
		}
		res, err = api.MessagesGetReplies(ctx, &tg.MessagesGetRepliesRequest{
			Peer:     inputPeer,
			MsgID:    topID,
			OffsetID: offsetID,
			Limit:    limit,
		})
	} else {
		res, err = api.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
			Peer:     inputPeer,
			OffsetID: offsetID,
			Limit:    limit,
		})
	}
	if err != nil {
		return HistoryPage{}, err
	}

	var (
		msgs          []tg.MessageClass
		chats         []tg.ChatClass
		users         []tg.UserClass
		exhausted     bool
		isChannelMsgs bool
		isNonSlice    bool
	)
	switch v := res.(type) {
	case *tg.MessagesMessages:
		msgs, chats, users = v.Messages, v.Chats, v.Users
		exhausted = true
		isNonSlice = true
	case *tg.MessagesMessagesSlice:
		msgs, chats, users = v.Messages, v.Chats, v.Users
		exhausted = len(msgs) == 0
	case *tg.MessagesChannelMessages:
		msgs, chats, users = v.Messages, v.Chats, v.Users
		exhausted = len(msgs) == 0
		isChannelMsgs = true
	default:
		return HistoryPage{Exhausted: true}, nil
	}

	ents := buildEntities(users, chats)
	e.cacheEntities(ctx, ents)

	self := e.Self()
	var selfID int64
	var selfUsername string
	if self != nil {
		selfID = self.ID
		selfUsername = self.Username
	}

	out := HistoryPage{IsNonSlice: isNonSlice}
	for _, uClass := range users {
		if usr, ok := uClass.(*tg.User); ok && usr != nil {
			rec := mapper.MapTGUser(usr)
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			out.Users = append(out.Users, rec)
		}
	}
	minID := 0
	var minRawID, maxRawID int64
	for _, mc := range msgs {
		var rawID int64
		switch mv := mc.(type) {
		case *tg.Message:
			if mv != nil {
				rawID = int64(mv.ID)
			}
		case *tg.MessageService:
			if mv != nil {
				rawID = int64(mv.ID)
			}
		case *tg.MessageEmpty:
			if mv != nil {
				rawID = int64(mv.ID)
			}
		}
		if rawID > 0 {
			out.RawCount++
			if minRawID == 0 || rawID < minRawID {
				minRawID = rawID
			}
			if rawID > maxRawID {
				maxRawID = rawID
			}
		}
		mapped, mErr := mapper.MapTGMessage(ctx, mc, ents, selfID, selfUsername, e.opts.Media)
		if mErr != nil {
			if errors.Is(mErr, mapper.ErrMediaRegister) {
				return HistoryPage{}, mErr
			}
			continue
		}
		out.Messages = append(out.Messages, mapped)
		if minID == 0 || int(mapped.Message.MsgID) < minID {
			minID = int(mapped.Message.MsgID)
		}
	}
	out.RawMinID = minRawID
	out.RawMaxID = maxRawID
	// SPEC §4.2 N1: Never mark exhausted solely because len(msgs) < limit.
	// However, for MessagesChannelMessages, reaching genesis message ID 1 proves the beginning of the channel has been reached.
	out.Exhausted = exhausted || (isChannelMsgs && minRawID == 1)
	out.NextID = minID
	return out, nil
}

// FetchMessagesByIDs fetches specific messages by ID via channels.getMessages or messages.getMessages (SPEC v2 §3.2 Step C & §4.4).
func (e *Engine) FetchMessagesByIDs(ctx context.Context, peer tgid.Peer, msgIDs []int64) (FetchMessagesResult, error) {
	api, _, err := e.api()
	if err != nil {
		return FetchMessagesResult{}, err
	}
	seen := make(map[int64]struct{}, len(msgIDs))
	unique := make([]int64, 0, len(msgIDs))
	for _, id := range msgIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	out := FetchMessagesResult{
		Messages: make(map[int64]*mapper.MappedMessage, len(unique)),
	}
	if len(unique) == 0 {
		return out, nil
	}

	inputIDs := make([]tg.InputMessageClass, 0, len(unique))
	for _, id := range unique {
		inputIDs = append(inputIDs, &tg.InputMessageID{ID: int(id)})
	}

	var res tg.MessagesMessagesClass
	if peer.Kind == tgid.KindChannel {
		inPeer, pErr := e.resolveInputPeer(ctx, peer)
		if pErr != nil {
			return FetchMessagesResult{}, pErr
		}
		inCh, ok := inPeer.(*tg.InputPeerChannel)
		if !ok {
			return FetchMessagesResult{}, fmt.Errorf("mtproto: unexpected input peer %T for channel", inPeer)
		}
		res, err = api.ChannelsGetMessages(WithInteractive(ctx), &tg.ChannelsGetMessagesRequest{
			Channel: &tg.InputChannel{ChannelID: inCh.ChannelID, AccessHash: inCh.AccessHash},
			ID:      inputIDs,
		})
	} else {
		res, err = api.MessagesGetMessages(WithInteractive(ctx), inputIDs)
	}
	if err != nil {
		return FetchMessagesResult{}, err
	}

	var (
		msgs  []tg.MessageClass
		chats []tg.ChatClass
		users []tg.UserClass
	)
	switch v := res.(type) {
	case *tg.MessagesMessages:
		msgs, chats, users = v.Messages, v.Chats, v.Users
	case *tg.MessagesMessagesSlice:
		msgs, chats, users = v.Messages, v.Chats, v.Users
	case *tg.MessagesChannelMessages:
		msgs, chats, users = v.Messages, v.Chats, v.Users
	default:
		out.MissingIDs = unique
		return out, nil
	}

	ents := buildEntities(users, chats)
	e.cacheEntities(ctx, ents)

	self := e.Self()
	var selfID int64
	var selfUsername string
	if self != nil {
		selfID = self.ID
		selfUsername = self.Username
	}
	for _, uClass := range users {
		if usr, ok := uClass.(*tg.User); ok && usr != nil {
			rec := mapper.MapTGUser(usr)
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			out.Users = append(out.Users, rec)
		}
	}

	missingSet := make(map[int64]bool)
	for _, mc := range msgs {
		if empty, isEmpty := mc.(*tg.MessageEmpty); isEmpty && empty != nil {
			if empty.ID > 0 {
				missingSet[int64(empty.ID)] = true
			}
			continue
		}
		mapped, mErr := mapper.MapTGMessage(ctx, mc, ents, selfID, selfUsername, e.opts.Media)
		if mErr != nil {
			continue
		}
		if mapped.Message.SessionID != peer.SessionID() {
			continue
		}
		out.Messages[mapped.Message.MsgID] = mapped
	}
	for _, id := range unique {
		if _, found := out.Messages[id]; !found || missingSet[id] {
			out.MissingIDs = append(out.MissingIDs, id)
		}
	}
	return out, nil
}

// FetchContextMessages fetches a remote context window around/older/newer than anchorMsgID (SPEC v2 §4.2).
// RawMinID and RawMaxID are recorded BEFORE any subsession filtering so pagination never stalls.
func (e *Engine) FetchContextMessages(ctx context.Context, peer tgid.Peer, subsessionID string, anchorMsgID int64, direction string, limit int) (ContextMessagesResult, error) {
	api, _, err := e.api()
	if err != nil {
		return ContextMessagesResult{}, err
	}
	inputPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return ContextMessagesResult{}, err
	}
	if limit <= 0 {
		limit = 40
	}
	if limit > 100 {
		limit = 100
	}
	if direction == "" {
		direction = "around"
	}

	var offsetID, addOffset, minID int
	switch direction {
	case "older":
		offsetID = int(anchorMsgID)
		addOffset = 0
	case "newer":
		if anchorMsgID <= 0 {
			offsetID = 1
			minID = 0
		} else {
			offsetID = int(anchorMsgID)
			minID = int(anchorMsgID)
		}
		addOffset = -limit
	default: // "around"
		offsetID = int(anchorMsgID)
		addOffset = -limit / 2
	}

	var res tg.MessagesMessagesClass
	if subsessionID != "" {
		topID, parseErr := parseInternalReplyTopicID(subsessionID)
		if parseErr != nil {
			return ContextMessagesResult{}, parseErr
		}
		res, err = api.MessagesGetReplies(WithInteractive(ctx), &tg.MessagesGetRepliesRequest{
			Peer:      inputPeer,
			MsgID:     topID,
			OffsetID:  offsetID,
			AddOffset: addOffset,
			MinID:     minID,
			Limit:     limit,
		})
	} else {
		res, err = api.MessagesGetHistory(WithInteractive(ctx), &tg.MessagesGetHistoryRequest{
			Peer:      inputPeer,
			OffsetID:  offsetID,
			AddOffset: addOffset,
			MinID:     minID,
			Limit:     limit,
		})
	}
	if err != nil {
		return ContextMessagesResult{}, err
	}

	var (
		msgs       []tg.MessageClass
		chats      []tg.ChatClass
		users      []tg.UserClass
		exhausted  bool
		isNonSlice bool
	)
	switch v := res.(type) {
	case *tg.MessagesMessages:
		msgs, chats, users = v.Messages, v.Chats, v.Users
		exhausted = true
		isNonSlice = true
	case *tg.MessagesMessagesSlice:
		msgs, chats, users = v.Messages, v.Chats, v.Users
		exhausted = len(msgs) == 0
	case *tg.MessagesChannelMessages:
		msgs, chats, users = v.Messages, v.Chats, v.Users
		exhausted = len(msgs) == 0
	default:
		return ContextMessagesResult{Exhausted: true}, nil
	}

	ents := buildEntities(users, chats)
	e.cacheEntities(ctx, ents)

	self := e.Self()
	var selfID int64
	var selfUsername string
	if self != nil {
		selfID = self.ID
		selfUsername = self.Username
	}

	out := ContextMessagesResult{
		Exhausted:  exhausted,
		IsNonSlice: isNonSlice,
	}
	for _, uClass := range users {
		if usr, ok := uClass.(*tg.User); ok && usr != nil {
			rec := mapper.MapTGUser(usr)
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			out.Users = append(out.Users, rec)
		}
	}

	for _, mc := range msgs {
		var rawID int64
		switch m := mc.(type) {
		case *tg.Message:
			rawID = int64(m.ID)
		case *tg.MessageService:
			rawID = int64(m.ID)
		}
		if rawID > 0 {
			out.RawCount++
			if out.RawMinID == 0 || rawID < out.RawMinID {
				out.RawMinID = rawID
			}
			if rawID > out.RawMaxID {
				out.RawMaxID = rawID
			}
		}
		mapped, mErr := mapper.MapTGMessage(ctx, mc, ents, selfID, selfUsername, e.opts.Media)
		if mErr != nil {
			if errors.Is(mErr, mapper.ErrMediaRegister) {
				return ContextMessagesResult{}, mErr
			}
			continue
		}
		out.Messages = append(out.Messages, mapped)
	}
	return out, nil
}

// ResolveUserAccessHashFromMessage resolves a non-min user entity and caches its access_hash via
// tg.InputUserFromMessage + users.GetUsers (SPEC v2 §4.1 M4).
func (e *Engine) ResolveUserAccessHashFromMessage(ctx context.Context, targetUserID int64, sourcePeer tgid.Peer, sourceMsgID int64) (*store.UserRecord, error) {
	if targetUserID <= 0 || sourceMsgID <= 0 {
		return nil, fmt.Errorf("mtproto: invalid InputUserFromMessage arguments")
	}
	api, _, err := e.api()
	if err != nil {
		return nil, err
	}
	sourceInputPeer, err := e.resolveInputPeer(ctx, sourcePeer)
	if err != nil {
		return nil, err
	}
	users, err := api.UsersGetUsers(WithInteractive(ctx), []tg.InputUserClass{
		&tg.InputUserFromMessage{
			Peer:   sourceInputPeer,
			MsgID:  int(sourceMsgID),
			UserID: targetUserID,
		},
	})
	if err != nil {
		return nil, err
	}
	ents := buildEntities(users, nil)
	e.cacheEntities(ctx, ents)

	usr, ok := ents.Users[targetUserID]
	if !ok || usr == nil || usr.Min || usr.AccessHash == 0 {
		return nil, fmt.Errorf("mtproto: unable to obtain non-min non-zero access hash for user %d", targetUserID)
	}
	rec := mapper.MapTGUser(usr)
	if ref := e.registerUserAvatar(ctx, usr); ref != "" {
		rec.AvatarFileID = ref
	}
	return &rec, nil
}

// TrackChannel registers a supergroup/channel with gotd updates.Manager so live updates arrive (SPEC v2 §2.3).
func (e *Engine) TrackChannel(ctx context.Context, peer tgid.Peer) error {
	if peer.Kind != tgid.KindChannel {
		return nil
	}
	_, u, err := e.api()
	if err != nil || u == nil || e.opts.Store == nil {
		return nil
	}
	hash, ok, err := e.opts.Store.LookupPeerAccessHash(ctx, "channel", peer.PlainID)
	if err != nil || !ok {
		return err
	}
	return u.Updates().TrackChannel(ctx, peer.PlainID, hash, 1)
}

// FetchPostComments resolves a broadcast channel post's linked discussion thread via
// messages.getDiscussionMessage (when not yet known locally) and pages comments bidirectionally
// via messages.getReplies. Every returned comment belongs strictly to DiscussionSessionID (M2).
func (e *Engine) FetchPostComments(ctx context.Context, channelSessionID string, postMsgID int64, beforeID int64, afterID int64, limit int) (PostCommentsResult, error) {
	if postMsgID <= 0 {
		return PostCommentsResult{}, fmt.Errorf("mtproto: postMsgID must be positive")
	}
	if beforeID > 0 && afterID > 0 {
		return PostCommentsResult{}, fmt.Errorf("mtproto: beforeID and afterID are mutually exclusive")
	}
	channelPeer, err := tgid.ParseSessionID(channelSessionID)
	if err != nil {
		return PostCommentsResult{}, err
	}
	api, _, err := e.api()
	if err != nil {
		return PostCommentsResult{}, err
	}
	channelInputPeer, err := e.resolveInputPeer(ctx, channelPeer)
	if err != nil {
		return PostCommentsResult{}, err
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	interCtx := WithInteractive(ctx)
	var out PostCommentsResult
	seenUsers := make(map[string]struct{})
	addUser := func(u *tg.User) {
		if u == nil {
			return
		}
		rec := mapper.MapTGUser(u)
		if ref := e.registerUserAvatar(ctx, u); ref != "" {
			rec.AvatarFileID = ref
		}
		if _, dup := seenUsers[rec.UserID]; !dup {
			seenUsers[rec.UserID] = struct{}{}
			out.Users = append(out.Users, rec)
		}
	}

	self := e.Self()
	var selfID int64
	var selfUsername string
	if self != nil {
		selfID = self.ID
		selfUsername = self.Username
	}

	// Reuse locally cached discussion metadata if already known (especially on pagination calls).
	if e.opts.Store != nil {
		if postRec, ok, getErr := e.opts.Store.GetMessage(ctx, channelSessionID, postMsgID); getErr == nil && ok && postRec.PayloadJSON != "" {
			var env contract.MessagePayloadEnvelope
			if json.Unmarshal([]byte(postRec.PayloadJSON), &env) == nil && env.Telegram != nil && env.Telegram.Replies != nil {
				if env.Telegram.Replies.DiscussionSessionID != "" {
					out.DiscussionSessionID = env.Telegram.Replies.DiscussionSessionID
				}
				if env.Telegram.Replies.DiscussionRootMessageID != "" {
					if rid, pErr := strconv.ParseInt(env.Telegram.Replies.DiscussionRootMessageID, 10, 64); pErr == nil && rid > 0 {
						out.DiscussionRootMsgID = rid
					}
				}
			}
		}
	}

	// Resolve linked discussion group & root message when not yet known.
	if out.DiscussionSessionID == "" || out.DiscussionRootMsgID == 0 {
		disc, dErr := api.MessagesGetDiscussionMessage(interCtx, &tg.MessagesGetDiscussionMessageRequest{
			Peer:  channelInputPeer,
			MsgID: int(postMsgID),
		})
		if dErr != nil {
			return PostCommentsResult{}, dErr
		}
		discEnts := buildEntities(disc.Users, disc.Chats)
		e.cacheEntities(ctx, discEnts)
		for _, uc := range disc.Users {
			if u, ok := uc.(*tg.User); ok {
				addUser(u)
			}
		}
		var rootMsg tg.MessageClass
		for _, mc := range disc.Messages {
			var peerClass tg.PeerClass
			switch m := mc.(type) {
			case *tg.Message:
				peerClass = m.PeerID
			case *tg.MessageService:
				peerClass = m.PeerID
			}
			if peerClass != nil {
				if p, pErr := tgid.FromTGPeer(peerClass); pErr == nil && p.SessionID() != channelSessionID {
					rootMsg = mc
					break
				}
			}
		}
		if rootMsg == nil && len(disc.Messages) > 0 {
			rootMsg = disc.Messages[0]
		}
		if rootMsg != nil {
			if mappedRoot, mErr := mapper.MapTGMessage(ctx, rootMsg, discEnts, selfID, selfUsername, e.opts.Media); mErr == nil {
				mappedRoot.Message.SubsessionID = ""
				out.DiscussionSessionID = mappedRoot.Message.SessionID
				out.DiscussionRootMsgID = mappedRoot.Message.MsgID
				out.DiscussionRootMessage = mappedRoot
				conv := mappedRoot.Conversation
				// Determine membership from Telegram Channel.Left flag (SPEC v2 §2.3).
				if mappedRoot.Peer.Kind == tgid.KindChannel {
					if ch, ok := discEnts.Channels[mappedRoot.Peer.PlainID]; ok && ch != nil && ch.Left {
						conv.Membership = contract.MembershipPreview
					} else {
						conv.Membership = contract.MembershipJoined
					}
				}
				// Zero coverage bounds so persisting discussion metadata never fakes continuous timeline coverage,
				// and mark MembersPartial=true since getDiscussionMessage does not fetch the member roster (M7).
				conv.MembersPartial = true
				conv.LastMsgID = 0
				conv.LastMsgTimeMS = 0
				conv.LastMsgPreview = ""
				out.DiscussionConversation = &conv
			}
		}
	}

	// Request limit+1 when limit < 100 so exact end-of-thread detection works without an extra empty page (M2).
	fetchLimit := limit + 1
	if fetchLimit > 100 {
		fetchLimit = 100
	}

	repliesReq := &tg.MessagesGetRepliesRequest{
		Peer:  channelInputPeer,
		MsgID: int(postMsgID),
		Limit: fetchLimit,
	}
	if afterID > 0 {
		// Telegram MTProto forward pagination: negative AddOffset shifts the window to messages newer than OffsetID.
		repliesReq.OffsetID = int(afterID)
		repliesReq.AddOffset = -fetchLimit
		repliesReq.MinID = int(afterID)
	} else {
		repliesReq.OffsetID = int(beforeID)
	}

	extractReplies := func(res tg.MessagesMessagesClass) (mappedList []*mapper.MappedMessage, totalCount int, sliceResult bool, err error) {
		var (
			msgs  []tg.MessageClass
			chats []tg.ChatClass
			users []tg.UserClass
		)
		switch v := res.(type) {
		case *tg.MessagesMessages:
			msgs, chats, users = v.Messages, v.Chats, v.Users
			totalCount = len(msgs)
		case *tg.MessagesMessagesSlice:
			msgs, chats, users = v.Messages, v.Chats, v.Users
			totalCount = v.Count
			sliceResult = true
		case *tg.MessagesChannelMessages:
			msgs, chats, users = v.Messages, v.Chats, v.Users
			totalCount = v.Count
			sliceResult = true
		default:
			return nil, 0, false, nil
		}

		ents := buildEntities(users, chats)
		e.cacheEntities(ctx, ents)
		for _, uc := range users {
			if u, ok := uc.(*tg.User); ok {
				addUser(u)
			}
		}

		for _, mc := range msgs {
			mapped, mErr := mapper.MapTGMessage(ctx, mc, ents, selfID, selfUsername, e.opts.Media)
			if mErr != nil {
				if errors.Is(mErr, mapper.ErrMediaRegister) {
					return nil, 0, false, mErr
				}
				continue
			}
			// M2 invariant: comments belong strictly to the linked discussion supergroup, never the broadcast channel or comments:*.
			if mapped.Message.SessionID == channelSessionID {
				continue
			}
			if out.DiscussionSessionID == "" {
				out.DiscussionSessionID = mapped.Message.SessionID
			}
			if mapped.Message.SessionID != out.DiscussionSessionID {
				continue
			}
			if out.DiscussionRootMsgID > 0 && mapped.Message.MsgID == out.DiscussionRootMsgID {
				continue
			}
			mapped.Message.SubsessionID = ""
			if out.DiscussionConversation == nil {
				conv := mapped.Conversation
				conv.MembersPartial = true
				conv.LastMsgID = 0
				conv.LastMsgTimeMS = 0
				conv.LastMsgPreview = ""
				out.DiscussionConversation = &conv
			}
			mappedList = append(mappedList, mapped)
		}
		return mappedList, totalCount, sliceResult, nil
	}

	repliesRes, err := api.MessagesGetReplies(interCtx, repliesReq)
	if err != nil {
		return PostCommentsResult{}, err
	}
	rawMapped, totalCount, sliceResult, err := extractReplies(repliesRes)
	if err != nil {
		return PostCommentsResult{}, err
	}

	// Filter strictly by direction boundary and sort ascending by MsgID.
	filtered := make([]*mapper.MappedMessage, 0, len(rawMapped))
	seenIDs := make(map[int64]struct{}, len(rawMapped))
	for _, cm := range rawMapped {
		if afterID > 0 && cm.Message.MsgID <= afterID {
			continue
		}
		if beforeID > 0 && cm.Message.MsgID >= beforeID {
			continue
		}
		if _, dup := seenIDs[cm.Message.MsgID]; dup {
			continue
		}
		seenIDs[cm.Message.MsgID] = struct{}{}
		filtered = append(filtered, cm)
	}
	slices.SortFunc(filtered, func(a, b *mapper.MappedMessage) int {
		return cmp.Compare(a.Message.MsgID, b.Message.MsgID)
	})

	out.TotalCount = totalCount

	if afterID > 0 {
		// Forward direction: keep the oldest `limit` comments > afterID (immediately following the cursor).
		if len(filtered) > limit {
			out.HasMoreAfter = true
			filtered = filtered[:limit]
		} else if limit == 100 && len(filtered) == 100 && sliceResult {
			// When limit hits Telegram's 100-item per-RPC cap, issue a 1-item forward probe to check exact boundary.
			maxID := filtered[len(filtered)-1].Message.MsgID
			probeRes, pErr := api.MessagesGetReplies(interCtx, &tg.MessagesGetRepliesRequest{
				Peer:      channelInputPeer,
				MsgID:     int(postMsgID),
				OffsetID:  int(maxID),
				AddOffset: -1,
				Limit:     1,
				MinID:     int(maxID),
			})
			if pErr != nil {
				return out, pErr
			}
			if probeMapped, _, _, eErr := extractReplies(probeRes); eErr == nil {
				for _, pm := range probeMapped {
					if pm.Message.MsgID > maxID {
						out.HasMoreAfter = true
						break
					}
				}
			}
		}
		out.HasMoreBefore = len(filtered) > 0
	} else {
		// Initial or backward (before) direction: keep the newest `limit` comments (< beforeID if set).
		if len(filtered) > limit {
			out.HasMoreBefore = true
			filtered = filtered[len(filtered)-limit:]
		} else if limit == 100 && len(filtered) == 100 && sliceResult {
			// When limit hits Telegram's 100-item per-RPC cap, issue a 1-item backward probe to check exact boundary.
			minID := filtered[0].Message.MsgID
			probeRes, pErr := api.MessagesGetReplies(interCtx, &tg.MessagesGetRepliesRequest{
				Peer:     channelInputPeer,
				MsgID:    int(postMsgID),
				OffsetID: int(minID),
				Limit:    1,
			})
			if pErr != nil {
				return out, pErr
			}
			if probeMapped, _, _, eErr := extractReplies(probeRes); eErr == nil {
				for _, pm := range probeMapped {
					if pm.Message.MsgID < minID {
						out.HasMoreBefore = true
						break
					}
				}
			}
		}
		out.HasMoreAfter = beforeID > 0 && len(filtered) > 0
	}

	out.Comments = filtered
	if len(filtered) > 0 {
		out.NextOffsetID = filtered[0].Message.MsgID
		out.AfterOffsetID = filtered[len(filtered)-1].Message.MsgID
	}
	return out, nil
}

// FetchGroupMembers fetches group members and enforces M7 completeness:
// Complete is true ONLY when returned == totalCount (participants_count).
func (e *Engine) FetchGroupMembers(ctx context.Context, peer tgid.Peer) (GroupMembersResult, error) {
	api, _, err := e.api()
	if err != nil {
		return GroupMembersResult{}, err
	}
	sid := peer.SessionID()

	switch peer.Kind {
	case tgid.KindChat:
		full, err := api.MessagesGetFullChat(ctx, peer.PlainID)
		if err != nil {
			return GroupMembersResult{}, err
		}
		var out GroupMembersResult
		userEntities := make(map[int64]*tg.User, len(full.Users))
		for _, uClass := range full.Users {
			if usr, ok := uClass.(*tg.User); ok && usr != nil {
				userEntities[usr.ID] = usr
			}
		}
		// Cache group member access hashes so lazy avatar downloads succeed for non-contact members (S3).
		e.cacheEntities(ctx, tg.Entities{Users: userEntities})
		for _, uClass := range full.Users {
			if usr, ok := uClass.(*tg.User); ok && usr != nil {
				rec := mapper.MapTGUser(usr)
				if ref := e.registerUserAvatar(ctx, usr); ref != "" {
					rec.AvatarFileID = ref
				}
				out.Users = append(out.Users, rec)
			}
		}
		if cf, ok := full.FullChat.(*tg.ChatFull); ok {
			if parts, ok := cf.Participants.(*tg.ChatParticipants); ok {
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
					if uid > 0 {
						out.Members = append(out.Members, store.GroupMemberRecord{
							SessionID: sid,
							UserID:    strconv.FormatInt(uid, 10),
							Role:      role,
						})
					}
				}
				out.TotalCount = len(out.Members)
				out.Complete = true
			}
		}
		return out, nil

	case tgid.KindChannel:
		hash, _, err := e.opts.Store.LookupPeerAccessHash(ctx, "channel", peer.PlainID)
		if err != nil {
			return GroupMembersResult{}, err
		}
		inCh := &tg.InputChannel{ChannelID: peer.PlainID, AccessHash: hash}
		res, err := api.ChannelsGetParticipants(ctx, &tg.ChannelsGetParticipantsRequest{
			Channel: inCh,
			Filter:  &tg.ChannelParticipantsRecent{},
			Offset:  0,
			Limit:   200,
		})
		if err != nil {
			return GroupMembersResult{}, err
		}
		var out GroupMembersResult
		cp, ok := res.(*tg.ChannelsChannelParticipants)
		if !ok {
			return out, nil
		}
		out.TotalCount = cp.Count
		userEntities := make(map[int64]*tg.User, len(cp.Users))
		for _, uClass := range cp.Users {
			if usr, ok := uClass.(*tg.User); ok && usr != nil {
				userEntities[usr.ID] = usr
			}
		}
		// Cache supergroup/channel participant access hashes so lazy avatar downloads succeed (S3).
		e.cacheEntities(ctx, tg.Entities{Users: userEntities})
		for _, uClass := range cp.Users {
			if usr, ok := uClass.(*tg.User); ok && usr != nil {
				rec := mapper.MapTGUser(usr)
				if ref := e.registerUserAvatar(ctx, usr); ref != "" {
					rec.AvatarFileID = ref
				}
				out.Users = append(out.Users, rec)
			}
		}
		hasRegularMember := false
		for _, p := range cp.Participants {
			var uid int64
			role := "member"
			customTitle := ""
			switch v := p.(type) {
			case *tg.ChannelParticipant:
				uid = v.UserID
				hasRegularMember = true
			case *tg.ChannelParticipantSelf:
				uid = v.UserID
				hasRegularMember = true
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
				out.Members = append(out.Members, store.GroupMemberRecord{
					SessionID:   sid,
					UserID:      strconv.FormatInt(uid, 10),
					Role:        role,
					CustomTitle: customTitle,
				})
			}
		}
		// B1: Hidden-members supergroups return ONLY admins/creator from channels.GetParticipants
		// with cp.Count equal to the admin count. NEVER mark Complete=true when all returned
		// participants are owner/admin or when a larger authoritative member/online count is known.
		knownCount := 0
		if e.opts.Store != nil {
			if existing, ok, gErr := e.opts.Store.GetConversation(ctx, sid); gErr == nil && ok {
				knownCount = max(existing.MemberCount, existing.OnlineCount)
			}
		}
		allAdmins := len(out.Members) > 0 && !hasRegularMember
		out.Complete = out.TotalCount > 0 &&
			len(out.Members) == out.TotalCount &&
			!allAdmins &&
			(knownCount == 0 || out.TotalCount >= knownCount)
		return out, nil

	default:
		return GroupMembersResult{}, fmt.Errorf("mtproto: FetchGroupMembers requires chat or channel peer")
	}
}

// FetchBotCommands fetches slash commands exposed by a Telegram Bot peer (via users.getFullUser)
// or by bots present in a basic group (messages.getFullChat) / supergroup (channels.getFullChannel).
func (e *Engine) FetchBotCommands(ctx context.Context, peer tgid.Peer) ([]contract.BotCommand, error) {
	api, _, err := e.api()
	if err != nil {
		return nil, err
	}

	switch peer.Kind {
	case tgid.KindUser:
		var accessHash int64
		if e.opts.Store != nil {
			hash, _, lookupErr := e.opts.Store.LookupPeerAccessHash(ctx, "user", peer.PlainID)
			if lookupErr != nil {
				return nil, lookupErr
			}
			accessHash = hash
		}
		res, err := api.UsersGetFullUser(WithInteractive(ctx), &tg.InputUser{
			UserID:     peer.PlainID,
			AccessHash: accessHash,
		})
		if err != nil {
			return nil, err
		}
		botInfo, ok := res.FullUser.GetBotInfo()
		if !ok {
			return nil, nil
		}
		cmds, ok := botInfo.GetCommands()
		if !ok || len(cmds) == 0 {
			return nil, nil
		}
		out := make([]contract.BotCommand, 0, len(cmds))
		for _, c := range cmds {
			name := strings.TrimPrefix(strings.TrimSpace(c.Command), "/")
			if name == "" {
				continue
			}
			out = append(out, contract.BotCommand{
				Command:     name,
				Description: c.Description,
			})
		}
		return out, nil

	case tgid.KindChat:
		res, err := api.MessagesGetFullChat(WithInteractive(ctx), peer.PlainID)
		if err != nil {
			return nil, err
		}
		cf, ok := res.FullChat.(*tg.ChatFull)
		if !ok || cf == nil {
			return nil, nil
		}
		botInfos, ok := cf.GetBotInfo()
		if !ok || len(botInfos) == 0 {
			return nil, nil
		}
		return collectGroupBotCommands(botInfos, res.Users), nil

	case tgid.KindChannel:
		if e.opts.Store == nil {
			return nil, nil
		}
		hash, ok, lookupErr := e.opts.Store.LookupPeerAccessHash(ctx, "channel", peer.PlainID)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if !ok || hash == 0 {
			return nil, nil
		}
		res, err := api.ChannelsGetFullChannel(WithInteractive(ctx), &tg.InputChannel{
			ChannelID:  peer.PlainID,
			AccessHash: hash,
		})
		if err != nil {
			return nil, err
		}
		cf, ok := res.FullChat.(*tg.ChannelFull)
		if !ok || cf == nil {
			return nil, nil
		}
		botInfos := cf.GetBotInfo()
		if len(botInfos) == 0 {
			return nil, nil
		}
		return collectGroupBotCommands(botInfos, res.Users), nil

	default:
		return nil, fmt.Errorf("mtproto: FetchBotCommands requires user, chat, or channel peer")
	}
}

func collectGroupBotCommands(botInfos []tg.BotInfo, users []tg.UserClass) []contract.BotCommand {
	usernames := make(map[int64]string, len(users))
	for _, uClass := range users {
		if usr, ok := uClass.(*tg.User); ok && usr != nil {
			if uname, _ := mapper.ExtractUsernames(usr.Username, usr.Usernames); uname != "" {
				usernames[usr.ID] = uname
			}
		}
	}
	type cmdKey struct {
		cmd string
		bot string
	}
	seen := make(map[cmdKey]struct{})
	var out []contract.BotCommand
	for _, bi := range botInfos {
		cmds, ok := bi.GetCommands()
		if !ok || len(cmds) == 0 {
			continue
		}
		botUsername := ""
		if uid, hasUID := bi.GetUserID(); hasUID && uid > 0 {
			botUsername = usernames[uid]
		}
		for _, c := range cmds {
			name := strings.TrimPrefix(strings.TrimSpace(c.Command), "/")
			if name == "" {
				continue
			}
			key := cmdKey{
				cmd: strings.ToLower(name),
				bot: strings.ToLower(botUsername),
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, contract.BotCommand{
				Command:     name,
				Description: c.Description,
				BotUsername: botUsername,
			})
		}
	}
	return out
}

func randomID() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	v := int64(binary.LittleEndian.Uint64(b[:]) & 0x7fffffffffffffff)
	if v == 0 {
		v = time.Now().UnixNano()
	}
	return v
}

func buildReplyTo(subsessionID string, replyToMsgID int64, quote *contract.SendQuoteOption) tg.InputReplyToClass {
	var topID int
	if subsessionID != "" {
		if tid, _, err := tgid.ParseTopicSubsessionID(subsessionID); err == nil && tid > 1 {
			topID = tid
		}
	}
	if replyToMsgID <= 0 && topID <= 0 {
		return nil
	}
	r := &tg.InputReplyToMessage{}
	if replyToMsgID > 0 {
		r.ReplyToMsgID = int(replyToMsgID)
		if topID > 0 && topID != int(replyToMsgID) {
			r.SetTopMsgID(topID)
		}
		if quote != nil && quote.Text != "" {
			r.SetQuoteText(quote.Text)
			if quote.Offset > 0 {
				r.SetQuoteOffset(quote.Offset)
			}
			if len(quote.Entities) > 0 {
				r.SetQuoteEntities(contractEntitiesToTG(quote.Entities))
			}
		}
	} else {
		r.ReplyToMsgID = topID
	}
	return r
}

func contractEntitiesToTG(ents []contract.MessageEntity) []tg.MessageEntityClass {
	if len(ents) == 0 {
		return nil
	}
	out := make([]tg.MessageEntityClass, 0, len(ents))
	for _, e := range ents {
		switch e.Type {
		case "bold":
			out = append(out, &tg.MessageEntityBold{Offset: e.Offset, Length: e.Length})
		case "italic":
			out = append(out, &tg.MessageEntityItalic{Offset: e.Offset, Length: e.Length})
		case "underline":
			out = append(out, &tg.MessageEntityUnderline{Offset: e.Offset, Length: e.Length})
		case "strikethrough":
			out = append(out, &tg.MessageEntityStrike{Offset: e.Offset, Length: e.Length})
		case "code":
			out = append(out, &tg.MessageEntityCode{Offset: e.Offset, Length: e.Length})
		case "pre":
			out = append(out, &tg.MessageEntityPre{Offset: e.Offset, Length: e.Length, Language: e.Language})
		case "text_link":
			out = append(out, &tg.MessageEntityTextURL{Offset: e.Offset, Length: e.Length, URL: e.URL})
		case "spoiler":
			out = append(out, &tg.MessageEntitySpoiler{Offset: e.Offset, Length: e.Length})
		case "blockquote":
			out = append(out, &tg.MessageEntityBlockquote{Offset: e.Offset, Length: e.Length})
		case "custom_emoji":
			if id, err := strconv.ParseInt(e.CustomEmojiRef, 10, 64); err == nil && id != 0 {
				out = append(out, &tg.MessageEntityCustomEmoji{Offset: e.Offset, Length: e.Length, DocumentID: id})
			}
		}
	}
	return out
}

// SendText sends a text message via messages.sendMessage on the interactive path.
func (e *Engine) SendText(ctx context.Context, req SendTextRequest) (*mapper.MappedMessage, error) {
	api, _, err := e.api()
	if err != nil {
		return nil, err
	}
	plainText, entities, err := ParseFormattedText(req.Text, req.ParseMode)
	if err != nil {
		return nil, err
	}
	inputPeer, err := e.resolveInputPeer(ctx, req.Peer)
	if err != nil {
		return nil, err
	}
	tgReq := &tg.MessagesSendMessageRequest{
		NoWebpage: req.DisableLinkPreview,
		Peer:      inputPeer,
		Message:   plainText,
		RandomID:  randomID(),
	}
	if len(entities) > 0 {
		tgReq.SetEntities(entities)
	}
	if rt := buildReplyTo(req.SubsessionID, req.ReplyToMsgID, req.Quote); rt != nil {
		tgReq.SetReplyTo(rt)
	}
	upd, err := api.MessagesSendMessage(WithInteractive(ctx), tgReq)
	if err != nil {
		return nil, err
	}
	return e.extractSingleSentMessage(ctx, upd, req.Peer, plainText, req.SubsessionID, req.ReplyToMsgID, req.Quote)
}

// SendMedia uploads and sends a single media attachment via messages.sendMedia.
func (e *Engine) SendMedia(ctx context.Context, req SendMediaRequest) (*mapper.MappedMessage, error) {
	api, _, err := e.api()
	if err != nil {
		return nil, err
	}
	inputPeer, err := e.resolveInputPeer(ctx, req.Peer)
	if err != nil {
		return nil, err
	}
	inMedia, err := e.uploadInputMedia(ctx, api, req.Item)
	if err != nil {
		return nil, err
	}
	tgReq := &tg.MessagesSendMediaRequest{
		Peer:     inputPeer,
		Media:    inMedia,
		Message:  req.Caption,
		RandomID: randomID(),
	}
	if rt := buildReplyTo(req.SubsessionID, req.ReplyToMsgID, req.Quote); rt != nil {
		tgReq.SetReplyTo(rt)
	}
	upd, err := api.MessagesSendMedia(WithInteractive(ctx), tgReq)
	if err != nil {
		return nil, err
	}
	return e.extractSingleSentMessage(ctx, upd, req.Peer, req.Caption, req.SubsessionID, req.ReplyToMsgID, req.Quote)
}

// SendAlbum uploads 2..10 attachments, promotes each via messages.uploadMedia into an existing
// InputMediaPhoto / InputMediaDocument reference (M6: TL forbids raw InputMediaUploaded* in
// sendMultiMedia), and sends them as a grouped album via messages.sendMultiMedia.
func (e *Engine) SendAlbum(ctx context.Context, req SendAlbumRequest) ([]*mapper.MappedMessage, error) {
	api, _, err := e.api()
	if err != nil {
		return nil, err
	}
	inputPeer, err := e.resolveInputPeer(ctx, req.Peer)
	if err != nil {
		return nil, err
	}
	interCtx := WithInteractive(ctx)
	multi := make([]tg.InputSingleMedia, 0, len(req.Items))
	for i, item := range req.Items {
		uploadedMedia, err := e.uploadInputMedia(interCtx, api, item)
		if err != nil {
			return nil, err
		}
		// M6: Telegram TL requires messages.uploadMedia before messages.sendMultiMedia.
		msgMedia, err := api.MessagesUploadMedia(interCtx, &tg.MessagesUploadMediaRequest{
			Peer:  inputPeer,
			Media: uploadedMedia,
		})
		if err != nil {
			return nil, fmt.Errorf("mtproto: messages.uploadMedia for album item %d: %w", i, err)
		}
		readyMedia, err := messageMediaToInputMedia(msgMedia)
		if err != nil {
			return nil, fmt.Errorf("mtproto: convert uploaded album item %d: %w", i, err)
		}
		capText := ""
		if i == 0 {
			capText = req.Caption
		}
		multi = append(multi, tg.InputSingleMedia{
			Media:    readyMedia,
			RandomID: randomID(),
			Message:  capText,
		})
	}
	tgReq := &tg.MessagesSendMultiMediaRequest{
		Peer:       inputPeer,
		MultiMedia: multi,
	}
	if rt := buildReplyTo(req.SubsessionID, req.ReplyToMsgID, req.Quote); rt != nil {
		tgReq.SetReplyTo(rt)
	}
	upd, err := api.MessagesSendMultiMedia(interCtx, tgReq)
	if err != nil {
		return nil, err
	}
	return e.extractMultiSentMessages(ctx, upd, req.Peer)
}

func messageMediaToInputMedia(mm tg.MessageMediaClass) (tg.InputMediaClass, error) {
	switch v := mm.(type) {
	case *tg.MessageMediaPhoto:
		photo, ok := v.Photo.(*tg.Photo)
		if !ok || photo == nil {
			return nil, fmt.Errorf("messages.uploadMedia returned empty photo")
		}
		return &tg.InputMediaPhoto{ID: photo.AsInput()}, nil
	case *tg.MessageMediaDocument:
		doc, ok := v.Document.(*tg.Document)
		if !ok || doc == nil {
			return nil, fmt.Errorf("messages.uploadMedia returned empty document")
		}
		return &tg.InputMediaDocument{ID: doc.AsInput()}, nil
	default:
		return nil, fmt.Errorf("messages.uploadMedia returned unsupported media type %T", mm)
	}
}

func (e *Engine) uploadInputMedia(ctx context.Context, api *tg.Client, item SendMediaItem) (tg.InputMediaClass, error) {
	name := item.FileName
	if name == "" {
		name = "attachment"
	}
	up := uploader.NewUploader(api)
	var (
		inputFile tg.InputFileClass
		err       error
	)
	if item.Size > 0 {
		inputFile, err = up.FromReader(ctx, name, io.LimitReader(item.Reader, item.Size))
	} else {
		inputFile, err = up.FromReader(ctx, name, item.Reader)
	}
	if err != nil {
		return nil, err
	}
	if item.Kind == "image" {
		return &tg.InputMediaUploadedPhoto{File: inputFile}, nil
	}
	mimeType := item.MIMEType
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	attrs := []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: name}}
	switch item.Kind {
	case "voice":
		attrs = append(attrs, &tg.DocumentAttributeAudio{Voice: true})
	case "video":
		attrs = append(attrs, &tg.DocumentAttributeVideo{SupportsStreaming: true})
	}
	return &tg.InputMediaUploadedDocument{
		File:       inputFile,
		MimeType:   mimeType,
		Attributes: attrs,
	}, nil
}

// EditMessage edits an existing message via messages.editMessage, parsing parseMode into Telegram entities (M17).
func (e *Engine) EditMessage(ctx context.Context, peer tgid.Peer, msgID int64, text, parseMode string, disableLinkPreview bool) (*mapper.MappedMessage, error) {
	api, _, err := e.api()
	if err != nil {
		return nil, err
	}
	plainText, entities, err := ParseFormattedText(text, parseMode)
	if err != nil {
		return nil, err
	}
	inputPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return nil, err
	}
	req := &tg.MessagesEditMessageRequest{
		NoWebpage: disableLinkPreview,
		Peer:      inputPeer,
		ID:        int(msgID),
	}
	req.SetMessage(plainText)
	if len(entities) > 0 {
		req.SetEntities(entities)
	}
	upd, err := api.MessagesEditMessage(WithInteractive(ctx), req)
	if err != nil {
		return nil, err
	}
	return e.extractSingleSentMessage(ctx, upd, peer, plainText, "", 0, nil)
}

// DeleteMessages deletes messages via channels.deleteMessages (for channels/supergroups) or messages.deleteMessages.
func (e *Engine) DeleteMessages(ctx context.Context, peer tgid.Peer, msgIDs []int64, revoke bool) error {
	api, _, err := e.api()
	if err != nil {
		return err
	}
	ids := make([]int, len(msgIDs))
	for i, id := range msgIDs {
		ids[i] = int(id)
	}
	if peer.Kind == tgid.KindChannel {
		hash, _, err := e.opts.Store.LookupPeerAccessHash(ctx, "channel", peer.PlainID)
		if err != nil {
			return err
		}
		_, err = api.ChannelsDeleteMessages(WithInteractive(ctx), &tg.ChannelsDeleteMessagesRequest{
			Channel: &tg.InputChannel{ChannelID: peer.PlainID, AccessHash: hash},
			ID:      ids,
		})
		return err
	}
	_, err = api.MessagesDeleteMessages(WithInteractive(ctx), &tg.MessagesDeleteMessagesRequest{
		Revoke: revoke,
		ID:     ids,
	})
	return err
}

// SendReaction sets or clears a reaction on a message via messages.sendReaction.
func (e *Engine) SendReaction(ctx context.Context, peer tgid.Peer, msgID int64, emoji string, customEmojiID int64, remove bool) error {
	api, _, err := e.api()
	if err != nil {
		return err
	}
	inputPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return err
	}
	req := &tg.MessagesSendReactionRequest{
		Peer:  inputPeer,
		MsgID: int(msgID),
	}
	if !remove {
		var rx []tg.ReactionClass
		if customEmojiID > 0 {
			rx = append(rx, &tg.ReactionCustomEmoji{DocumentID: customEmojiID})
		} else if emoji != "" {
			rx = append(rx, &tg.ReactionEmoji{Emoticon: emoji})
		}
		req.SetReaction(rx)
	}
	upd, err := api.MessagesSendReaction(WithInteractive(ctx), req)
	if err != nil {
		return err
	}
	// When running without live gotd/td updhook (e.g. direct invoker tests), dispatch inline reaction updates.
	e.mu.RLock()
	hasLiveUser := e.u != nil
	cb := e.cb.OnReactionsUpdated
	e.mu.RUnlock()
	if !hasLiveUser && cb != nil {
		for _, item := range extractUpdateItems(upd) {
			if rxUpd, ok := item.(*tg.UpdateMessageReactions); ok {
				if p, pErr := tgid.FromTGPeer(rxUpd.Peer); pErr == nil {
					_ = cb(ctx, p.SessionID(), int64(rxUpd.MsgID), convertReactionCounts(rxUpd.Reactions.Results), rxUpd.Reactions.Min)
				}
			}
		}
	}
	return nil
}

// VotePoll casts or retracts a vote on a Telegram poll via messages.sendVote and returns the
// updated poll payload mapped into contract.MessagePoll.
func (e *Engine) VotePoll(ctx context.Context, sessionID string, msgID int64, optionIDs []string) (*mapper.PollPayload, error) {
	if msgID <= 0 {
		return nil, fmt.Errorf("mtproto: msgID must be positive")
	}
	peer, err := tgid.ParseSessionID(sessionID)
	if err != nil {
		return nil, err
	}
	api, _, err := e.api()
	if err != nil {
		return nil, err
	}
	inputPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return nil, err
	}
	rawOpts := make([][]byte, 0, len(optionIDs))
	for _, id := range optionIDs {
		rawOpts = append(rawOpts, []byte(id))
	}
	upd, err := api.MessagesSendVote(WithInteractive(ctx), &tg.MessagesSendVoteRequest{
		Peer:    inputPeer,
		MsgID:   int(msgID),
		Options: rawOpts,
	})
	if err != nil {
		return nil, err
	}

	var existing *mapper.PollPayload
	if e.opts.Store != nil {
		if rec, ok, getErr := e.opts.Store.GetMessage(ctx, sessionID, msgID); getErr == nil && ok && rec.PayloadJSON != "" {
			var env contract.MessagePayloadEnvelope
			if json.Unmarshal([]byte(rec.PayloadJSON), &env) == nil && env.Telegram != nil {
				existing = env.Telegram.Poll
			}
		}
	}

	for _, item := range extractUpdateItems(upd) {
		switch v := item.(type) {
		case *tg.UpdateMessagePoll:
			var pollPtr *tg.Poll
			if p, ok := v.GetPoll(); ok {
				pollPtr = &p
			}
			if mapped := mapper.MapTGPoll(pollPtr, v.Results, existing); mapped != nil {
				return mapped, nil
			}
		case *tg.UpdateEditMessage:
			if m, ok := v.Message.(*tg.Message); ok {
				if med, ok := m.GetMedia(); ok {
					if mp, ok := med.(*tg.MessageMediaPoll); ok {
						return mapper.MapTGPoll(&mp.Poll, mp.Results, existing), nil
					}
				}
			}
		case *tg.UpdateEditChannelMessage:
			if m, ok := v.Message.(*tg.Message); ok {
				if med, ok := m.GetMedia(); ok {
					if mp, ok := med.(*tg.MessageMediaPoll); ok {
						return mapper.MapTGPoll(&mp.Poll, mp.Results, existing), nil
					}
				}
			}
		}
	}
	return nil, fmt.Errorf("mtproto: messages.sendVote returned no poll update in %T", upd)
}

// ClickCallback clicks a bot inline keyboard callback button via messages.getBotCallbackAnswer.
func (e *Engine) ClickCallback(ctx context.Context, peer tgid.Peer, msgID int64, data []byte) (CallbackResult, error) {
	api, _, err := e.api()
	if err != nil {
		return CallbackResult{}, err
	}
	inputPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return CallbackResult{}, err
	}
	req := &tg.MessagesGetBotCallbackAnswerRequest{
		Peer:  inputPeer,
		MsgID: int(msgID),
	}
	req.SetData(data)
	ans, err := api.MessagesGetBotCallbackAnswer(WithInteractive(ctx), req)
	if err != nil {
		return CallbackResult{}, err
	}
	return CallbackResult{
		Message: ans.Message,
		URL:     ans.URL,
		Alert:   ans.Alert,
	}, nil
}

// MarkRead synchronizes read watermark to Telegram via channels.readHistory or messages.readHistory.
func (e *Engine) MarkRead(ctx context.Context, peer tgid.Peer, maxMsgID int64) error {
	api, _, err := e.api()
	if err != nil {
		return err
	}
	if peer.Kind == tgid.KindChannel {
		hash, _, err := e.opts.Store.LookupPeerAccessHash(ctx, "channel", peer.PlainID)
		if err != nil {
			return err
		}
		_, err = api.ChannelsReadHistory(WithInteractive(ctx), &tg.ChannelsReadHistoryRequest{
			Channel: &tg.InputChannel{ChannelID: peer.PlainID, AccessHash: hash},
			MaxID:   int(maxMsgID),
		})
		return err
	}
	inputPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return err
	}
	_, err = api.MessagesReadHistory(WithInteractive(ctx), &tg.MessagesReadHistoryRequest{
		Peer:  inputPeer,
		MaxID: int(maxMsgID),
	})
	return err
}

// MarkTopicRead synchronizes a forum topic's (including General with topMsgID == 1) read watermark
// to Telegram via messages.readDiscussion (SPEC v2.1 §2.3).
func (e *Engine) MarkTopicRead(ctx context.Context, peer tgid.Peer, topMsgID int, maxID int64) error {
	api, _, err := e.api()
	if err != nil {
		return err
	}
	inputPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return err
	}
	_, err = api.MessagesReadDiscussion(WithInteractive(ctx), &tg.MessagesReadDiscussionRequest{
		Peer:      inputPeer,
		MsgID:     topMsgID,
		ReadMaxID: int(maxID),
	})
	return err
}

// ResolvePeer resolves @username, t.me/<username>[/<msgID>], phone number, or numeric PeerID.
func (e *Engine) ResolvePeer(ctx context.Context, query string) (ResolvedPeerResult, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return ResolvedPeerResult{}, fmt.Errorf("empty peer query")
	}

	// Direct numeric sessionID check first.
	if peer, err := tgid.ParseSessionID(q); err == nil {
		res := ResolvedPeerResult{
			SessionID: peer.SessionID(),
			ContactID: peer.ContactID(),
			GroupID:   peer.GroupID(),
			Title:     peer.SessionID(),
		}
		if conv, ok, _ := e.opts.Store.GetConversation(ctx, peer.SessionID()); ok {
			res.ChatType = conv.ChatType
			res.Title = conv.Title
			res.Username = conv.Username
		}
		return res, nil
	}

	// Extract username & optional messageID from t.me links.
	var messageID string
	if strings.HasPrefix(q, "https://") || strings.HasPrefix(q, "http://") || strings.HasPrefix(q, "t.me/") {
		rawURL := q
		if strings.HasPrefix(rawURL, "t.me/") {
			rawURL = "https://" + rawURL
		}
		if u, err := url.Parse(rawURL); err == nil {
			parts := strings.Split(strings.Trim(u.Path, "/"), "/")
			if len(parts) >= 1 && parts[0] != "" {
				q = "@" + parts[0]
			}
			if len(parts) >= 2 {
				if _, numErr := strconv.ParseInt(parts[1], 10, 64); numErr == nil {
					messageID = parts[1]
				}
			}
		}
	}

	api, _, err := e.api()
	if err != nil {
		return ResolvedPeerResult{}, err
	}

	var resolved *tg.ContactsResolvedPeer
	if strings.HasPrefix(q, "+") || isDigitsOnly(q) {
		resolved, err = api.ContactsResolvePhone(WithInteractive(ctx), strings.TrimPrefix(q, "+"))
	} else {
		uname := strings.TrimPrefix(q, "@")
		resolved, err = api.ContactsResolveUsername(WithInteractive(ctx), &tg.ContactsResolveUsernameRequest{
			Username: uname,
		})
	}
	if err != nil {
		return ResolvedPeerResult{}, err
	}

	ents := buildEntities(resolved.Users, resolved.Chats)
	e.cacheEntities(ctx, ents)

	peer, err := tgid.FromTGPeer(resolved.Peer)
	if err != nil {
		return ResolvedPeerResult{}, err
	}
	out := ResolvedPeerResult{
		SessionID: peer.SessionID(),
		ContactID: peer.ContactID(),
		GroupID:   peer.GroupID(),
		MessageID: messageID,
		Title:     peer.SessionID(),
	}
	switch p := resolved.Peer.(type) {
	case *tg.PeerUser:
		out.ChatType = contract.ChatTypePrivate
		if usr, ok := ents.Users[p.UserID]; ok && usr != nil {
			if usr.Bot {
				out.ChatType = contract.ChatTypeBot
			}
			rec := mapper.MapTGUser(usr)
			if ref := e.registerUserAvatar(ctx, usr); ref != "" {
				rec.AvatarFileID = ref
			}
			out.Title = mapper.UserDisplayName(rec)
			out.Username = rec.Username
			out.Usernames = rec.Usernames
			out.User = &rec
			conv := store.ConversationRecord{
				SessionID:      peer.SessionID(),
				ChatType:       out.ChatType,
				TGID:           peer.PlainID,
				PeerUserID:     peer.ContactID(),
				Title:          out.Title,
				Username:       rec.Username,
				Usernames:      rec.Usernames,
				Membership:     contract.MembershipJoined,
				CanPost:        true,
				CanPinMessages: true,
			}
			out.Conv = &conv
		}
	case *tg.PeerChat:
		out.ChatType = contract.ChatTypeGroup
		if c, ok := ents.Chats[p.ChatID]; ok && c != nil {
			out.Title = c.Title
			membership := contract.MembershipJoined
			if c.Left {
				membership = contract.MembershipPreview
			}
			conv := store.ConversationRecord{
				SessionID:         peer.SessionID(),
				ChatType:          out.ChatType,
				TGID:              peer.PlainID,
				Title:             c.Title,
				Membership:        membership,
				MemberCount:       c.ParticipantsCount,
				CanPost:           !c.Left && !c.Deactivated && !c.DefaultBannedRights.SendMessages,
				CanPinMessages:    chatCanPinMessages(c),
				CanDeleteMessages: chatCanDeleteMessages(c),
			}
			out.Conv = &conv
		}
	case *tg.PeerChannel:
		out.ChatType = contract.ChatTypeSupergroup
		if ch, ok := ents.Channels[p.ChannelID]; ok && ch != nil {
			if ch.Broadcast {
				out.ChatType = contract.ChatTypeChannel
			}
			out.Title = ch.Title
			canonical, all := mapper.ExtractUsernames(ch.Username, ch.Usernames)
			out.Username = canonical
			out.Usernames = all
			membership := contract.MembershipJoined
			if ch.Left {
				membership = contract.MembershipPreview
			}
			conv := store.ConversationRecord{
				SessionID:         peer.SessionID(),
				ChatType:          out.ChatType,
				TGID:              peer.PlainID,
				Title:             ch.Title,
				Username:          canonical,
				Usernames:         all,
				Membership:        membership,
				IsForum:           ch.Forum,
				MemberCount:       ch.ParticipantsCount,
				CanPost:           !ch.Broadcast || ch.Creator || !ch.AdminRights.Zero(),
				CanPinMessages:    channelCanPinMessages(ch),
				CanDeleteMessages: channelCanDeleteMessages(ch),
			}
			out.Conv = &conv
		}
	}
	return out, nil
}

func (e *Engine) extractSingleSentMessage(ctx context.Context, upd tg.UpdatesClass, peer tgid.Peer, fallbackText, subsessionID string, replyToMsgID int64, quote *contract.SendQuoteOption) (*mapper.MappedMessage, error) {
	msgs, err := e.extractMultiSentMessages(ctx, upd, peer)
	if err == nil && len(msgs) > 0 {
		return msgs[0], nil
	}
	// Fallback for *tg.UpdateShortSentMessage which only carries ID + Date + Entities.
	if short, ok := upd.(*tg.UpdateShortSentMessage); ok {
		self := e.Self()
		var selfID int64
		var selfName string
		if self != nil {
			selfID = self.ID
			selfName = self.DisplayName("")
		}
		m := &tg.Message{
			Out:      true,
			ID:       short.ID,
			PeerID:   peerToTGPeer(peer),
			Date:     short.Date,
			Message:  fallbackText,
			Entities: short.Entities,
		}
		if selfID > 0 {
			m.SetFromID(&tg.PeerUser{UserID: selfID})
		}
		if replyToMsgID > 0 {
			rh := &tg.MessageReplyHeader{ReplyToMsgID: int(replyToMsgID)}
			// M6: Preserve partial quote fields on UpdateShortSentMessage fallback.
			if quote != nil && quote.Text != "" {
				rh.Quote = true
				rh.SetQuoteText(quote.Text)
				if quote.Offset > 0 {
					rh.SetQuoteOffset(quote.Offset)
				}
				if len(quote.Entities) > 0 {
					rh.SetQuoteEntities(contractEntitiesToTG(quote.Entities))
				}
			}
			m.SetReplyTo(rh)
		}
		ents := tg.Entities{Users: map[int64]*tg.User{}}
		if selfID > 0 {
			ents.Users[selfID] = &tg.User{ID: selfID, FirstName: selfName}
		}
		mapped, mErr := mapper.MapTGMessage(ctx, m, ents, selfID, "", e.opts.Media)
		if mErr == nil {
			mapped.Message.SubsessionID = subsessionID
			mapped.Message.IsSelf = true
			return mapped, nil
		}
	}
	return nil, fmt.Errorf("mtproto: failed to extract sent message from %T", upd)
}

func (e *Engine) extractMultiSentMessages(ctx context.Context, upd tg.UpdatesClass, _ tgid.Peer) ([]*mapper.MappedMessage, error) {
	self := e.Self()
	var selfID int64
	var selfUsername string
	if self != nil {
		selfID = self.ID
		selfUsername = self.Username
	}
	var (
		updatesList []tg.UpdateClass
		ents        tg.Entities
	)
	switch u := upd.(type) {
	case *tg.Updates:
		updatesList = u.Updates
		ents = buildEntities(u.Users, u.Chats)
	case *tg.UpdatesCombined:
		updatesList = u.Updates
		ents = buildEntities(u.Users, u.Chats)
	default:
		return nil, fmt.Errorf("no full updates container in %T", upd)
	}
	var out []*mapper.MappedMessage
	for _, item := range updatesList {
		var mc tg.MessageClass
		switch v := item.(type) {
		case *tg.UpdateNewMessage:
			mc = v.Message
		case *tg.UpdateNewChannelMessage:
			mc = v.Message
		case *tg.UpdateEditMessage:
			mc = v.Message
		case *tg.UpdateEditChannelMessage:
			mc = v.Message
		}
		if mc == nil {
			continue
		}
		if mapped, err := mapper.MapTGMessage(ctx, mc, ents, selfID, selfUsername, e.opts.Media); err == nil {
			mapped.Message.IsSelf = true
			out = append(out, mapped)
		}
	}
	return out, nil
}

func peerToTGPeer(p tgid.Peer) tg.PeerClass {
	switch p.Kind {
	case tgid.KindUser:
		return &tg.PeerUser{UserID: p.PlainID}
	case tgid.KindChat:
		return &tg.PeerChat{ChatID: p.PlainID}
	case tgid.KindChannel:
		return &tg.PeerChannel{ChannelID: p.PlainID}
	default:
		return &tg.PeerUser{UserID: p.PlainID}
	}
}

func buildEntities(users []tg.UserClass, chats []tg.ChatClass) tg.Entities {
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
			ents.Chats[c.ID] = c
		case *tg.Channel:
			ents.Channels[c.ID] = c
		}
	}
	return ents
}

func loadSessionDC(ctx context.Context, path string) (int, bool) {
	loader := session.Loader{Storage: &session.FileStorage{Path: path}}
	data, err := loader.Load(ctx)
	if err != nil || data == nil {
		return 0, false
	}
	return data.DC, data.DC > 0
}

func extractUpdateItems(upd tg.UpdatesClass) []tg.UpdateClass {
	switch u := upd.(type) {
	case *tg.Updates:
		return u.Updates
	case *tg.UpdatesCombined:
		return u.Updates
	case *tg.UpdateShort:
		return []tg.UpdateClass{u.Update}
	default:
		return nil
	}
}

func convertReactionCounts(results []tg.ReactionCount) []contract.MessageReaction {
	out := make([]contract.MessageReaction, 0, len(results))
	for _, rc := range results {
		_, chosen := rc.GetChosenOrder()
		item := contract.MessageReaction{Count: rc.Count, Chosen: chosen}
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

func convertUpdateMessagePoll(u *tg.UpdateMessagePoll) PollUpdate {
	upd := PollUpdate{
		PollID: strconv.FormatInt(u.PollID, 10),
		Min:    u.Results.Min,
	}
	if peerClass, ok := u.GetPeer(); ok && peerClass != nil {
		if peer, pErr := tgid.FromTGPeer(peerClass); pErr == nil {
			upd.SessionID = peer.SessionID()
		}
	}
	if mid, ok := u.GetMsgID(); ok && mid > 0 {
		upd.MsgID = int64(mid)
	}
	if p, ok := u.GetPoll(); ok {
		upd.Poll = mapper.MapTGPoll(&p, u.Results, nil)
	}
	if tv, ok := u.Results.GetTotalVoters(); ok {
		upd.TotalVoters = tv
		upd.HasTotalVoters = true
	} else if u.Results.TotalVoters > 0 {
		upd.TotalVoters = u.Results.TotalVoters
		upd.HasTotalVoters = true
	}
	if sol, ok := u.Results.GetSolution(); ok {
		upd.Solution = sol
		upd.HasSolution = true
	} else if u.Results.Solution != "" {
		upd.Solution = u.Results.Solution
		upd.HasSolution = true
	}
	if len(u.Results.Results) > 0 {
		upd.OptionResults = make([]PollOptionResult, 0, len(u.Results.Results))
		for _, r := range u.Results.Results {
			upd.OptionResults = append(upd.OptionResults, PollOptionResult{
				OptionID:   string(r.Option),
				VoterCount: r.Voters,
				Chosen:     r.Chosen,
				Correct:    r.Correct,
			})
		}
	}
	return upd
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
