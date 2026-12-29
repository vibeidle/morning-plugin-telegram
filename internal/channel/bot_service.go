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
	"time"

	"github.com/rs/zerolog"
	morningchannel "github.com/vibeidle/morning/pkg/channel"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/errors"
	"github.com/vibeidle/morning/pkg/mediaref"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

const (
	// realtimeEventWindow is the R5 freshness threshold for emitting message.created events.
	realtimeEventWindow = 10 * time.Minute
	pollTimeoutSeconds  = 25

	// SPEC §3.2 N2 flood_wait thresholds.
	defaultInteractiveFloodWaitMax      = 30 * time.Second
	defaultBackgroundFloodWaitThreshold = 300 * time.Second
)

// BotServiceOptions configures a Bot HTTPS Tier t2 channel service.
type BotServiceOptions struct {
	AccountID                    string
	BoundTGID                    int64
	Label                        string
	MorningURL                   string
	MorningKey                   string
	StateDir                     string
	ProxyKind                    string
	Store                        *store.Store
	Media                        *media.Manager
	BotClient                    *botapi.Client
	UIProvider                   UIProvider
	Logger                       zerolog.Logger
	Now                          func() time.Time
	PollTimeout                  int             // seconds; defaults to 25
	SyncDeltaBackoffs            []time.Duration // defaults to 500ms -> 5s -> 30s -> 60s (N1)
	EventMaxPending              int             // defaults to 10000
	InteractiveFloodWaitMax      time.Duration   // defaults to 30s (SPEC N2)
	BackgroundFloodWaitThreshold time.Duration   // defaults to 300s (SPEC N2)
	WaitInitialPollOnSessionList bool            // wait briefly for first post-online poll in serve mode
}

// BotService hosts one Telegram Bot HTTPS account on morning's pkg/channel.Service (Tier t2).
type BotService struct {
	accountID                    string
	boundTGID                    int64
	label                        string
	store                        *store.Store
	media                        *media.Manager
	uiProvider                   UIProvider
	logger                       zerolog.Logger
	now                          func() time.Time
	pollTimeout                  int
	interactiveFloodWaitMax      time.Duration
	backgroundFloodWaitThreshold time.Duration
	waitInitialPollOnSessionList bool

	svc *morningchannel.Service

	initialPollOnce sync.Once
	initialPollDone chan struct{}

	runMu     sync.Mutex
	runCtx    context.Context
	runCancel context.CancelFunc
	bgWG      sync.WaitGroup

	mu              sync.RWMutex
	botClient       *botapi.Client
	proxyKind       string
	selfUser        *botapi.User
	botCommands     []contract.BotCommand
	connectionState string
	stateDetail     string
	floodWaitUntil  time.Time
	stateGen        uint64
	floodTimer      *time.Timer
	selfIDReported  bool

	events        *EventBatcher
	deltaRecovery *syncDeltaRecovery

	// PR #4: Bot online profile/pinned caches, per-session generation guards, and directory delta serialization.
	// Strict lock order: dirDeltaMu -> SQLite Tx -> pinnedCacheMu -> profileCacheMu.
	dirDeltaMu          sync.Mutex
	pinnedCacheMu       sync.RWMutex
	profileCacheMu      sync.RWMutex
	peerGen             map[string]botPeerStateGen
	profileCache        map[string]botProfileCacheEntry
	pinnedCache         map[string]botPinnedCacheEntry
	knownPinned         map[string]*contract.PinnedMessageSummary
	botAdminPinRight    map[string]bool
	botAdminDeleteRight map[string]bool
	pendingSelfPinEcho  map[string]map[int64]int
	lastPin             map[string]lastPinBatch
	leftAtSec           map[string]int64
}

// NewBotService constructs and registers all Bot t2 standard tools, Wave 1 unprefixed extension tools,
// ui://manifest, skill://telegram/SKILL.md, and /files/* handler.
func NewBotService(opts BotServiceOptions) (*BotService, error) {
	if opts.AccountID == "" {
		return nil, fmt.Errorf("channel: accountID is required")
	}
	if opts.Store == nil {
		return nil, fmt.Errorf("channel: store is required")
	}
	if opts.Media == nil {
		return nil, fmt.Errorf("channel: media manager is required")
	}
	if opts.BotClient == nil {
		return nil, fmt.Errorf("channel: botapi client is required")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.PollTimeout <= 0 {
		opts.PollTimeout = pollTimeoutSeconds
	}
	if opts.InteractiveFloodWaitMax <= 0 {
		opts.InteractiveFloodWaitMax = defaultInteractiveFloodWaitMax
	}
	if opts.BackgroundFloodWaitThreshold <= 0 {
		opts.BackgroundFloodWaitThreshold = defaultBackgroundFloodWaitThreshold
	}
	proxyKind := opts.ProxyKind
	if proxyKind == "" {
		proxyKind = contract.ProxyModeDirect
	}

	b := &BotService{
		accountID:                    opts.AccountID,
		boundTGID:                    opts.BoundTGID,
		label:                        opts.Label,
		store:                        opts.Store,
		media:                        opts.Media,
		botClient:                    opts.BotClient,
		proxyKind:                    proxyKind,
		uiProvider:                   opts.UIProvider,
		logger:                       opts.Logger,
		now:                          opts.Now,
		pollTimeout:                  opts.PollTimeout,
		interactiveFloodWaitMax:      opts.InteractiveFloodWaitMax,
		backgroundFloodWaitThreshold: opts.BackgroundFloodWaitThreshold,
		waitInitialPollOnSessionList: opts.WaitInitialPollOnSessionList,
		initialPollDone:              make(chan struct{}),
		connectionState:              contract.ConnectionStateConnecting,
		peerGen:                      make(map[string]botPeerStateGen),
		profileCache:                 make(map[string]botProfileCacheEntry),
		pinnedCache:                  make(map[string]botPinnedCacheEntry),
		knownPinned:                  make(map[string]*contract.PinnedMessageSummary),
		botAdminPinRight:             make(map[string]bool),
		botAdminDeleteRight:          make(map[string]bool),
		pendingSelfPinEcho:           make(map[string]map[int64]int),
		lastPin:                      make(map[string]lastPinBatch),
		leftAtSec:                    make(map[string]int64),
	}

	// Gate uncached upstream media fetches when account is auth_expired/frozen/etc. (M10).
	opts.Media.SetUpstreamGate(b.checkMediaUpstreamAllowed)

	// Load persisted account_meta if available to hydrate displayName/selfID before first getMe.
	var selfID, displayName string
	if meta, ok, err := opts.Store.GetAccountMeta(context.Background()); err == nil && ok {
		selfID = strconv.FormatInt(meta.BoundTGID, 10)
		b.selfUser = &botapi.User{
			ID:                      meta.BoundTGID,
			IsBot:                   meta.IsBot,
			Username:                meta.Username,
			FirstName:               meta.FirstName,
			LastName:                meta.LastName,
			CanReadAllGroupMessages: meta.CanReadAllGroupMessages,
		}
		displayName = formatBotDisplayName(b.selfUser, opts.Label)
	} else {
		displayName = opts.Label
		if displayName == "" {
			displayName = opts.AccountID
		}
	}

	payload := b.channelPayloadJSON()

	svc, err := morningchannel.New(morningchannel.Config{
		MorningURL: opts.MorningURL,
		Key:        opts.MorningKey,
		StateDir:   opts.StateDir,
		Info: model.Info{
			ChannelType: "telegram",
			AccountID:   opts.AccountID,
			SelfID:      selfID,
			DisplayName: displayName,
			Payload:     payload,
		},
	})
	if err != nil {
		return nil, err
	}
	b.svc = svc
	b.events = NewEventBatcher(EventBatcherOptions{
		Service:            svc,
		MaxPendingEvents:   opts.EventMaxPending,
		BuildChannelEvent:  b.buildChannelUpdatedEvent,
		OnChannelEventSent: b.onChannelUpdatedSent,
		OnResults:          b.handleEventResults,
		OnOverflowResync:   b.handleEventOverflowResync,
		Logger:             opts.Logger,
	})
	b.deltaRecovery = newSyncDeltaRecovery(b.store, b.events, opts.SyncDeltaBackoffs)

	if err := b.registerAll(); err != nil {
		return nil, err
	}
	return b, nil
}

// Service exposes the underlying morning pkg/channel.Service (useful for Run, ChannelID, State, ServeHTTP tests).
func (b *BotService) Service() *morningchannel.Service {
	return b.svc
}

// SetClient hot-swaps the underlying botapi.Client and proxyKind (e.g. after proxy update).
func (b *BotService) SetClient(client *botapi.Client, proxyKind string) {
	b.mu.Lock()
	old := b.botClient
	b.botClient = client
	if proxyKind != "" {
		b.proxyKind = proxyKind
	}
	b.mu.Unlock()
	b.media.SetFetcher(&media.BotAPIFetcher{Client: client})
	if old != nil && old != client {
		old.Close()
	}
}

func (b *BotService) getClient() *botapi.Client {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.botClient
}

// StateSnapshot returns the current connection state, detail, floodWaitUntil, username, and displayName.
func (b *BotService) StateSnapshot() (state, detail string, floodWaitUntil time.Time, username, displayName string) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	state = b.connectionState
	detail = b.stateDetail
	floodWaitUntil = b.floodWaitUntil
	if b.selfUser != nil {
		username = b.selfUser.Username
		displayName = formatBotDisplayName(b.selfUser, b.label)
	} else {
		displayName = b.label
		if displayName == "" {
			displayName = b.accountID
		}
	}
	return state, detail, floodWaitUntil, username, displayName
}

func (b *BotService) runContext() context.Context {
	b.runMu.Lock()
	defer b.runMu.Unlock()
	if b.runCtx == nil {
		b.runCtx, b.runCancel = context.WithCancel(context.Background())
	}
	return b.runCtx
}

// StopBackground cancels background flood-wait timers and event-batcher workers and waits for exit.
func (b *BotService) StopBackground() {
	b.stopFloodTimer()
	b.deltaRecovery.Clear()
	b.runMu.Lock()
	cancel := b.runCancel
	b.runCancel = nil
	b.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if b.events != nil {
		b.events.Close()
	}
	b.bgWG.Wait()
}

func (b *BotService) stopFloodTimer() {
	b.mu.Lock()
	b.stateGen++
	if b.floodTimer != nil {
		b.floodTimer.Stop()
		b.floodTimer = nil
	}
	b.mu.Unlock()
}

func (b *BotService) setState(state, detail string, floodUntil time.Time) {
	b.mu.Lock()
	changed := b.connectionState != state ||
		b.stateDetail != detail ||
		!b.floodWaitUntil.Equal(floodUntil)
	b.connectionState = state
	b.stateDetail = detail
	b.floodWaitUntil = floodUntil
	if b.floodTimer != nil {
		b.floodTimer.Stop()
		b.floodTimer = nil
	}
	if changed {
		b.stateGen++
	}
	gen := b.stateGen
	if state == contract.ConnectionStateFloodWait && !floodUntil.IsZero() {
		delay := floodUntil.Sub(b.now())
		if delay < 0 {
			delay = 0
		}
		b.floodTimer = time.AfterFunc(delay, func() {
			b.expireFloodWait(gen)
		})
	}
	b.mu.Unlock()
	if changed {
		b.scheduleChannelUpdated()
	}
}

func (b *BotService) expireFloodWait(gen uint64) {
	b.mu.Lock()
	if b.stateGen != gen || b.connectionState != contract.ConnectionStateFloodWait {
		b.mu.Unlock()
		return
	}
	b.floodTimer = nil
	b.stateGen++
	b.connectionState = contract.ConnectionStateConnected
	b.stateDetail = ""
	b.floodWaitUntil = time.Time{}
	b.mu.Unlock()
	b.scheduleChannelUpdated()
}

func (b *BotService) scheduleChannelUpdated() {
	if b.events == nil {
		return
	}
	b.events.MarkChannelDirty()
}

func (b *BotService) markInitialPollDone() {
	b.initialPollOnce.Do(func() {
		close(b.initialPollDone)
	})
}

func (b *BotService) checkMediaUpstreamAllowed() error {
	b.mu.RLock()
	st := b.connectionState
	b.mu.RUnlock()
	switch st {
	case contract.ConnectionStateAuthExpired:
		return fmt.Errorf("bot token is invalid or revoked; upstream media fetch blocked")
	case contract.ConnectionStateFrozen:
		return fmt.Errorf("account is frozen; upstream media fetch blocked")
	case contract.ConnectionStateProxyError:
		return fmt.Errorf("proxy configuration invalid for Bot HTTPS; upstream media fetch blocked")
	default:
		return nil
	}
}

func (b *BotService) requireUpstreamWritable() error {
	b.mu.RLock()
	st := b.connectionState
	detail := b.stateDetail
	b.mu.RUnlock()
	switch st {
	case contract.ConnectionStateAuthExpired:
		return morningchannel.WithErrorMeta(
			morningchannel.ActionRequired("Bot token is invalid or revoked."),
			contract.ConnectionStateAuthExpired,
			"Update the bot token in Telegram plugin settings.",
		)
	case contract.ConnectionStateWebhookConflict:
		return morningchannel.WithErrorMeta(
			morningchannel.ActionRequired("Bot webhook conflicts with getUpdates polling."),
			contract.ConnectionStateWebhookConflict,
			"Delete the external webhook or reconnect to clear it.",
		)
	case contract.ConnectionStateFrozen:
		return morningchannel.WithErrorMeta(
			morningchannel.ActionRequired("Telegram account is frozen."),
			contract.ConnectionStateFrozen,
			detail,
		)
	case contract.ConnectionStateProxyError:
		return morningchannel.WithErrorMeta(
			errors.ErrUnavailable.New("Bot HTTPS cannot use the configured proxy."),
			contract.ConnectionStateProxyError,
			detail,
		)
	default:
		return nil
	}
}

func (b *BotService) registerAll() error {
	manifest := defaultUIManifest()
	if b.uiProvider != nil {
		manifest = b.uiProvider.Manifest()
	}
	if err := b.svc.UI(manifest); err != nil {
		return err
	}
	if err := b.svc.Skill(model.SkillSpec{
		Name:        "telegram",
		Title:       "Telegram Channel",
		Description: "Operate Telegram Bot chats, forum topics, media attachments, edits, deletions, and reactions.",
		Content:     telegramSkillMarkdown,
	}); err != nil {
		return err
	}

	if err := b.svc.Files(http.HandlerFunc(b.serveFiles)); err != nil {
		return err
	}

	if err := b.svc.Handle(model.ToolChannelInfo, b.handleChannelInfo); err != nil {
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
					"pinned": { "type": "boolean" }
				},
				"additionalProperties": false
			}
		}
	}`)
	if err := b.svc.Tool(model.ToolSpec{
		Name:        model.ToolSessionList,
		InputSchema: sessionListSchema,
	}, b.handleSessionList); err != nil {
		return err
	}
	if err := b.svc.Handle(model.ToolSessionGet, b.handleSessionGet); err != nil {
		return err
	}
	if err := b.svc.Handle(model.ToolSubsessionGet, b.handleSubsessionGet); err != nil {
		return err
	}
	if err := b.svc.Handle(model.ToolMessageList, b.handleMessageList); err != nil {
		return err
	}
	if err := b.svc.Handle(model.ToolMessageGet, b.handleMessageGet); err != nil {
		return err
	}
	if err := b.svc.Handle(model.ToolMessageSearch, b.handleMessageSearch); err != nil {
		return err
	}
	if err := b.svc.Handle(model.ToolMessageSend, b.handleMessageSend); err != nil {
		return err
	}
	if err := b.svc.Handle(model.ToolFileResolve, b.handleFileResolve); err != nil {
		return err
	}

	return b.registerExtensionTools()
}

func (b *BotService) registerExtensionTools() error {
	if err := b.svc.Tool(model.ToolSpec{
		Name:        "account.health",
		Title:       "Account Health",
		Description: "Return live connection state, privacy mode, proxy kind, and storage metrics for this Telegram account.",
		ReadOnly:    true,
		InputSchema: jsontext.Value(`{"type":"object","properties":{},"additionalProperties":false}`),
	}, b.handleAccountHealth); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
		Name:        "message.edit",
		Title:       "Edit Message",
		Description: "Edit text or caption of an existing Telegram message sent by this bot.",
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
	}, b.handleMessageEdit); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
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
	}, b.handleMessageDelete); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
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
	}, b.handleMessageReact); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
		Name:        "topic.list",
		Title:       "List Forum Topics",
		Description: "List known Forum topics for a supergroup session.",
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
	}, b.handleTopicList); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
		Name:        "message.context",
		Title:       "Fetch Message Context Window",
		Description: "Load local messages around, older than, or newer than a target anchor message.",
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
	}, b.handleMessageContext); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
		Name:        "peer.profile",
		Title:       "Fetch Peer Profile",
		Description: "Hydrate profile details via Bot API getChat + getChatMemberCount (60s cache, scope: bot_limited) with local fallback.",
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
	}, b.handlePeerProfile); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
		Name:        "group.members",
		Title:       "List Group Members",
		Description: "Hydrate group administrators via Bot API getChatAdministrators + getChatMemberCount with filtering and pagination (scope: admins_only) and local fallback.",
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
	}, b.handleGroupMembers); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
		Name:        "message.pinned",
		Title:       "List Pinned Messages",
		Description: "Hydrate the current pinned message via Bot API getChat (60s cache with strict topic isolation) with local fallback.",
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
	}, b.handleMessagePinned); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
		Name:        "message.forward",
		Title:       "Forward Messages",
		Description: "Forward one or more messages from one Telegram session to another via Bot API forwardMessage (supports out-of-coverage source IDs).",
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
	}, b.handleMessageForward); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
		Name:        "message.pin",
		Title:       "Pin or Unpin Message",
		Description: "Pin or unpin a message in a Telegram session via Bot API pinChatMessage / unpinChatMessage.",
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
	}, b.handleMessagePin); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
		Name:        "session.leave",
		Title:       "Leave Group or Channel",
		Description: "Leave a group, supergroup, or channel via Bot API leaveChat (preserving local messages).",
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
	}, b.handleSessionLeave); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
		Name:        "peer.shared_counts",
		Title:       "Fetch Shared Media Counts",
		Description: "Count locally observed shared media categories (media, files, links, music, voice, gifs, polls) since the bot joined.",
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
	}, b.handlePeerSharedCounts); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
		Name:        "peer.shared_media",
		Title:       "List Shared Media",
		Description: "Paginate locally observed shared media, photos, videos, files, links, music, voice notes, GIFs, or polls since the bot joined.",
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
	}, b.handlePeerSharedMedia); err != nil {
		return err
	}

	if err := b.svc.Tool(model.ToolSpec{
		Name:        "search.chat",
		Title:       "Search Within Chat",
		Description: "Multi-filter local in-chat search over messages observed since the bot joined.",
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
	}, b.handleSearchChat); err != nil {
		return err
	}

	return nil
}

// Bootstrap verifies the bot via getMe, validates bound_tg_id, fetches getMyCommands, and checks getWebhookInfo.
func (b *BotService) Bootstrap(ctx context.Context) error {
	client := b.getClient()
	me, err := client.GetMe(ctx)
	if err != nil {
		b.applyBackgroundErrorState(err)
		return err
	}
	if !me.IsBot {
		return &config.Error{
			Code:    config.ErrCodeAccountConflict,
			Message: fmt.Sprintf("Telegram account %d is not a bot", me.ID),
		}
	}
	if b.boundTGID > 0 && me.ID != b.boundTGID {
		return &config.Error{
			Code:    config.ErrCodeAccountConflict,
			Message: fmt.Sprintf("bot getMe id %d does not match bound_tg_id %d", me.ID, b.boundTGID),
		}
	}

	if err := b.store.UpsertAccountMeta(ctx, store.AccountMeta{
		AccountID:               b.accountID,
		BoundTGID:               me.ID,
		IsBot:                   true,
		Username:                me.Username,
		FirstName:               me.FirstName,
		LastName:                me.LastName,
		CanReadAllGroupMessages: me.CanReadAllGroupMessages,
		UpdatedAt:               b.now().UnixMilli(),
	}); err != nil {
		return err
	}

	cmds, cmdErr := client.GetMyCommands(ctx)
	var mappedCmds []contract.BotCommand
	if cmdErr == nil {
		mappedCmds = make([]contract.BotCommand, 0, len(cmds))
		for _, c := range cmds {
			mappedCmds = append(mappedCmds, contract.BotCommand{
				Command:     c.Command,
				Description: c.Description,
			})
		}
	}

	b.mu.Lock()
	b.selfUser = me
	if b.boundTGID == 0 {
		b.boundTGID = me.ID
	}
	if cmdErr == nil {
		b.botCommands = mappedCmds
	}
	b.mu.Unlock()

	// M1: sanitize webhook URL (strip path/query/secret/token) before storing in stateDetail or errors.
	if wh, whErr := client.GetWebhookInfo(ctx); whErr == nil && strings.TrimSpace(wh.URL) != "" {
		safeHost := client.SanitizeWebhookURL(wh.URL)
		detail := fmt.Sprintf("external webhook is active at %s; delete the webhook or reconnect to switch to getUpdates polling", safeHost)
		b.setState(contract.ConnectionStateWebhookConflict, detail, time.Time{})
		return &botapi.APIError{
			Kind:        botapi.ErrKindWebhookConflict,
			Method:      "getWebhookInfo",
			Description: detail,
		}
	}

	b.setState(contract.ConnectionStateConnected, "", time.Time{})
	return nil
}

// waitTunnelOnline blocks until the morning SDK tunnel reaches PhaseOnline or ctx is canceled (M6).
func (b *BotService) waitTunnelOnline(ctx context.Context) bool {
	if b.svc.State().Phase == morningchannel.PhaseOnline {
		return true
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if b.svc.State().Phase == morningchannel.PhaseOnline {
				return true
			}
		}
	}
}

// RunPoller runs the Bot API bootstrap + getUpdates long-polling loop until ctx is canceled.
// M6: Waits for the morning yamux tunnel to reach PhaseOnline and emits channel.updated(selfID)
// before consuming getUpdates so startup realtime messages are never dropped.
func (b *BotService) RunPoller(ctx context.Context) error {
	runCtx, runCancel := context.WithCancel(ctx)
	b.runMu.Lock()
	prevCancel := b.runCancel
	b.runCtx = runCtx
	b.runCancel = runCancel
	b.runMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	b.events.Start(runCtx)
	defer func() {
		b.stopFloodTimer()
		b.deltaRecovery.Clear()
		runCancel()
		b.events.Close()
		b.bgWG.Wait()
		b.markInitialPollDone()
	}()

	backoff := time.Second
	for runCtx.Err() == nil {
		if err := b.Bootstrap(runCtx); err != nil {
			if runCtx.Err() != nil {
				return nil
			}
			kind := botapi.KindOf(err)
			if kind == botapi.ErrKindAuthExpired || kind == botapi.ErrKindWebhookConflict {
				b.markInitialPollDone()
				b.logger.Warn().Err(err).Str("account_id", b.accountID).Str("state", string(kind)).Msg("bot requires manual action; pausing poller")
				<-runCtx.Done()
				return nil
			}
			if config.CodeOf(err) == config.ErrCodeAccountConflict {
				b.markInitialPollDone()
				b.setState(contract.ConnectionStateAuthExpired, err.Error(), time.Time{})
				b.logger.Error().Err(err).Str("account_id", b.accountID).Msg("bound_tg_id mismatch; halting poller")
				<-runCtx.Done()
				return nil
			}
			wait := backoff
			if kind == botapi.ErrKindFloodWait {
				if ra := botapi.RetryAfterOf(err); ra > 0 {
					wait = time.Duration(ra) * time.Second
				}
			}
			b.logger.Warn().Err(err).Dur("retry_in", wait).Str("account_id", b.accountID).Msg("bot bootstrap failed; retrying")
			if !sleepCtx(runCtx, wait) {
				return nil
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		// M6: Wait for morning tunnel online BEFORE pulling getUpdates so events are never lost!
		if !b.waitTunnelOnline(runCtx) {
			return nil
		}
		b.events.MarkChannelDirty()
		b.events.Flush(runCtx)
		backoff = time.Second
		firstPoll := true

		for runCtx.Err() == nil {
			if b.svc.State().Phase != morningchannel.PhaseOnline {
				if !b.waitTunnelOnline(runCtx) {
					return nil
				}
				b.events.MarkChannelDirty()
				b.events.Flush(runCtx)
			}

			st, err := b.store.GetSyncState(runCtx)
			if err != nil {
				b.logger.Error().Err(err).Msg("load sync_state failed")
				if !sleepCtx(ctx, time.Second) {
					return nil
				}
				continue
			}

			var offset int64
			if st.BotLastUpdateID > 0 {
				offset = st.BotLastUpdateID + 1
			}
			reqTimeout := b.pollTimeout
			if firstPoll {
				// First post-online sweep uses timeout=0 to immediately drain startup backlog.
				reqTimeout = 0
			}
			updates, err := b.getClient().GetUpdates(ctx, botapi.GetUpdatesRequest{
				Offset:  offset,
				Limit:   100,
				Timeout: reqTimeout,
			})
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				kind := botapi.KindOf(err)
				if kind == botapi.ErrKindAuthExpired || kind == botapi.ErrKindWebhookConflict {
					b.applyBackgroundErrorState(err)
					b.markInitialPollDone()
					b.logger.Warn().Err(err).Str("account_id", b.accountID).Msg("bot polling halted due to auth/webhook conflict")
					<-ctx.Done()
					return nil
				}
				if kind == botapi.ErrKindFloodWait {
					// M11 (N2): background <=300s waits without flipping to flood_wait state; >300s enters flood_wait.
					ra := botapi.RetryAfterOf(err)
					wait := time.Duration(ra) * time.Second
					if wait <= 0 {
						wait = time.Second
					}
					if wait > b.backgroundFloodWaitThreshold {
						b.setState(contract.ConnectionStateFloodWait, err.Error(), b.now().Add(wait))
					}
					b.logger.Warn().Err(err).Dur("retry_in", wait).Str("account_id", b.accountID).Msg("getUpdates rate limited; backing off")
					if !sleepCtx(ctx, wait) {
						return nil
					}
					continue
				}
				b.applyBackgroundErrorState(err)
				b.logger.Warn().Err(err).Dur("retry_in", backoff).Str("account_id", b.accountID).Msg("getUpdates failed; retrying")
				if !sleepCtx(ctx, backoff) {
					return nil
				}
				backoff = min(backoff*2, 30*time.Second)
				continue
			}

			b.setState(contract.ConnectionStateConnected, "", time.Time{})
			backoff = time.Second

			// M2: Process batch strictly in contiguous prefix order; abort on first storage failure.
			if err := b.ProcessUpdateBatch(ctx, updates); err != nil {
				b.logger.Error().Err(err).Str("account_id", b.accountID).Msg("update batch halted on storage failure; will retry from last committed offset")
				if firstPoll {
					firstPoll = false
					b.markInitialPollDone()
				}
				if !sleepCtx(ctx, time.Second) {
					return nil
				}
				continue
			}
			if firstPoll {
				firstPoll = false
				b.markInitialPollDone()
			}
		}
	}
	return nil
}

// ProcessUpdateBatch processes a slice of updates in order and stops immediately on the first error,
// guaranteeing that bot_last_update_id only advances across the contiguous successfully committed prefix (M2).
func (b *BotService) ProcessUpdateBatch(ctx context.Context, updates []botapi.Update) error {
	for i := range updates {
		if err := b.ProcessUpdate(ctx, &updates[i]); err != nil {
			return err
		}
	}
	return nil
}

// ProcessUpdate ingests a single Bot API Update atomically in one SQLite transaction (M2)
// and emits R5-compliant Morning events only after the transaction commits.
func (b *BotService) ProcessUpdate(ctx context.Context, upd *botapi.Update) error {
	if upd == nil {
		return nil
	}

	// CallbackQuery side effect hits Bot API (network) before touching SQLite.
	if upd.CallbackQuery != nil {
		if err := b.getClient().AnswerCallbackQuery(ctx, botapi.AnswerCallbackQueryRequest{
			CallbackQueryID: upd.CallbackQuery.ID,
		}); err != nil {
			b.logger.Warn().Err(err).Str("callback_id", upd.CallbackQuery.ID).Msg("answerCallbackQuery failed")
		}
		if upd.UpdateID > 0 {
			return b.store.SetBotLastUpdateID(ctx, upd.UpdateID)
		}
		return nil
	}

	var (
		deferredEvents        []func() (model.Event, error)
		pendingDeltas         []model.SyncDelta
		myChatMemberSessionID string
		myChatMemberCanPin    bool
		myChatMemberCanDelete bool
		hasMyChatMemberRights bool
		myChatMemberLeftSec   int64
		myChatMemberIsLeft    bool
		restoredSessionID     string
		pinnedServiceMsg      *botapi.Message
	)
	if upd.Message != nil && upd.Message.PinnedMessage != nil && upd.Message.PinnedMessage.MessageID > 0 {
		pinnedServiceMsg = upd.Message
	} else if upd.ChannelPost != nil && upd.ChannelPost.PinnedMessage != nil && upd.ChannelPost.PinnedMessage.MessageID > 0 {
		pinnedServiceMsg = upd.ChannelPost
	}

	holdDirDeltaMu := upd.MyChatMember != nil || upd.Message != nil || upd.ChannelPost != nil
	if holdDirDeltaMu {
		b.dirDeltaMu.Lock()
	}
	err := b.store.WithTx(ctx, func(txCtx context.Context) error {
		var procErr error
		switch {
		case upd.Message != nil:
			deferredEvents, pendingDeltas, restoredSessionID, procErr = b.ingestBotMessage(txCtx, upd.Message, false)

		case upd.ChannelPost != nil:
			deferredEvents, pendingDeltas, restoredSessionID, procErr = b.ingestBotMessage(txCtx, upd.ChannelPost, false)

		case upd.EditedMessage != nil:
			deferredEvents, _, _, procErr = b.ingestBotMessage(txCtx, upd.EditedMessage, true)

		case upd.EditedChannelPost != nil:
			deferredEvents, _, _, procErr = b.ingestBotMessage(txCtx, upd.EditedChannelPost, true)

		case upd.MessageReaction != nil:
			deferredEvents, procErr = b.ingestReactionUpdated(txCtx, upd.MessageReaction)

		case upd.MessageReactionCount != nil:
			deferredEvents, procErr = b.ingestReactionCountUpdated(txCtx, upd.MessageReactionCount)

		case upd.MyChatMember != nil:
			deferredEvents, pendingDeltas, myChatMemberSessionID, myChatMemberCanPin, myChatMemberCanDelete, hasMyChatMemberRights, myChatMemberIsLeft, myChatMemberLeftSec, procErr = b.ingestMyChatMember(txCtx, upd.MyChatMember)
		}
		if procErr != nil {
			return procErr
		}
		if upd.UpdateID > 0 {
			if err := b.store.SetBotLastUpdateID(txCtx, upd.UpdateID); err != nil {
				return err
			}
		}
		return nil
	})
	if holdDirDeltaMu {
		if err == nil {
			if len(pendingDeltas) > 0 {
				b.enqueueSyncDeltas(pendingDeltas)
			}
			if myChatMemberSessionID != "" {
				if hasMyChatMemberRights {
					b.setBotAdminPinRight(myChatMemberSessionID, myChatMemberCanPin)
					b.setBotAdminDeleteRight(myChatMemberSessionID, myChatMemberCanDelete)
				}
				if myChatMemberIsLeft {
					b.setLeftAtSec(myChatMemberSessionID, myChatMemberLeftSec)
				} else {
					b.clearLeftAtSec(myChatMemberSessionID)
				}
				b.bumpLeaveGenAndInvalidate(myChatMemberSessionID)
			}
			if restoredSessionID != "" {
				b.clearLeftAtSec(restoredSessionID)
				b.bumpLeaveGenAndInvalidate(restoredSessionID)
			}
		}
		b.dirDeltaMu.Unlock()
	}
	if err != nil {
		return err
	}

	if pinnedServiceMsg != nil {
		if p, _, pErr := mapper.PeerFromBotChat(pinnedServiceMsg.Chat, false); pErr == nil {
			sid := p.SessionID()
			pinnedMsgID := pinnedServiceMsg.PinnedMessage.MessageID
			botID := b.selfUserID()
			isSelfEcho := botID > 0 && pinnedServiceMsg.From != nil && pinnedServiceMsg.From.ID == botID
			if !(isSelfEcho && b.consumePendingSelfPinEcho(sid, pinnedMsgID)) {
				summary := buildPinnedSummaryFromBotMessage(pinnedServiceMsg.PinnedMessage, pinnedServiceMsg.Chat.IsForum)
				if summary.SubsessionID == "" && pinnedServiceMsg.MessageThreadID > 1 && (pinnedServiceMsg.Chat.IsForum || pinnedServiceMsg.IsTopicMessage) {
					if sub, sErr := tgid.FormatTopicSubsessionID(int(pinnedServiceMsg.MessageThreadID)); sErr == nil {
						summary.SubsessionID = sub
					}
				}
				_ = b.applyPinStateMutation(ctx, sid, true, pinnedMsgID, &summary)
			}
		}
	}
	// Emit events only after the SQLite transaction has committed atomically.
	for _, build := range deferredEvents {
		b.emitEvent(ctx, build)
	}
	return nil
}

func (b *BotService) setLeftAtSec(sessionID string, sec int64) {
	if sessionID == "" || sec <= 0 {
		return
	}
	b.pinnedCacheMu.Lock()
	b.leftAtSec[sessionID] = sec
	b.pinnedCacheMu.Unlock()
}

func (b *BotService) clearLeftAtSec(sessionID string) {
	if sessionID == "" {
		return
	}
	b.pinnedCacheMu.Lock()
	delete(b.leftAtSec, sessionID)
	b.pinnedCacheMu.Unlock()
}

func (b *BotService) getLeftAtSec(sessionID string) int64 {
	if sessionID == "" {
		return 0
	}
	b.pinnedCacheMu.RLock()
	v := b.leftAtSec[sessionID]
	b.pinnedCacheMu.RUnlock()
	return v
}

func (b *BotService) ingestBotMessage(ctx context.Context, msg *botapi.Message, isEdit bool) ([]func() (model.Event, error), []model.SyncDelta, string, error) {
	b.mu.RLock()
	selfUser := b.selfUser
	b.mu.RUnlock()

	mapped, err := mapper.MapBotMessage(ctx, msg, selfUser, b.media)
	if err != nil {
		// M2: Storage errors (media_assets registration failure) MUST NOT be swallowed.
		if stderrors.Is(err, mapper.ErrMediaRegister) {
			return nil, nil, "", err
		}
		// C4: pure malformed message degrades to log rather than poison-pill loop.
		b.logger.Warn().Err(err).Int64("msg_id", msg.MessageID).Msg("failed to map bot message")
		return nil, nil, "", nil
	}

	var (
		pendingDeltas     []model.SyncDelta
		restoredSessionID string
		events            []func() (model.Event, error)
	)

	// Ensure conversation row exists (preserving any previously synced metadata).
	existingConv, exists, err := b.store.GetConversation(ctx, mapped.Conversation.SessionID)
	if err != nil {
		return nil, nil, "", err
	}
	if !exists {
		convToCreate := mapped.Conversation
		if isEdit {
			convToCreate.LastMsgID = 0
			convToCreate.LastMsgTimeMS = 0
			convToCreate.LastMsgPreview = ""
		}
		if _, uErr := b.store.UpsertConversation(ctx, convToCreate); uErr != nil {
			return nil, nil, "", uErr
		}
		existingConv = convToCreate
	} else {
		// Opus Gate M1: When a non-edited incoming message arrives for a preview or left chat,
		// restore membership to joined so the chat reappears in session.list, excluding bot-self-left
		// service messages and messages older than the leave timestamp.
		shouldRestoreJoined := false
		if !isEdit && existingConv.Membership != contract.MembershipJoined {
			botSelfID := b.selfUserID()
			isSelfRemovedMsg := botSelfID > 0 && msg.LeftChatMember != nil && msg.LeftChatMember.ID == botSelfID
			isPreLeaveStale := false
			if existingConv.Membership == contract.MembershipLeft && msg.Date > 0 {
				leftSec := b.getLeftAtSec(existingConv.SessionID)
				if leftSec > 0 && msg.Date < leftSec {
					isPreLeaveStale = true
				} else if existingConv.LastMsgTimeMS > 0 && msg.Date*1000 < existingConv.LastMsgTimeMS {
					isPreLeaveStale = true
				}
			}
			if !isSelfRemovedMsg && !isPreLeaveStale {
				shouldRestoreJoined = true
			}
		}

		metaChanged := existingConv.Title != mapped.Conversation.Title || existingConv.Username != mapped.Conversation.Username || existingConv.IsForum != mapped.Conversation.IsForum
		if metaChanged || shouldRestoreJoined {
			existingConv.Title = mapped.Conversation.Title
			existingConv.Username = mapped.Conversation.Username
			existingConv.IsForum = mapped.Conversation.IsForum
			existingConv.HistoryExhausted = true
			if shouldRestoreJoined {
				existingConv.Membership = contract.MembershipJoined
				existingConv.CanPost = true
			}
			if _, uErr := b.store.UpsertConversation(ctx, existingConv); uErr != nil {
				return nil, nil, "", uErr
			}
			if shouldRestoreJoined {
				restoredSessionID = existingConv.SessionID
				sidCopy := existingConv.SessionID
				events = append(events, func() (model.Event, error) {
					return morningchannel.NewEvent(contract.EventSessionStateUpdated, map[string]any{
						"sessionID": sidCopy,
						"changed":   []string{"membership"},
					})
				})
			}
		}
	}

	if mapped.SenderUser != nil {
		if _, err := b.store.UpsertUser(ctx, *mapped.SenderUser); err != nil {
			return nil, nil, "", err
		}
	}

	_, inserted, err := b.store.UpsertMessage(ctx, mapped.Message)
	if err != nil {
		return nil, nil, "", err
	}
	// M3: Re-read merged row so preserved deleted:true reply snapshots and payload.transcript
	// are faithfully reflected in emitted message.updated / message.created events.
	persistedRec := mapped.Message
	if stored, ok, gErr := b.store.GetMessage(ctx, mapped.Message.SessionID, mapped.Message.MsgID); gErr == nil && ok {
		persistedRec = stored
	}

	if !isEdit {
		if err := b.store.UpdateConversationLastMessageTx(ctx, mapped.Conversation.SessionID, mapped.Message.MsgID, mapped.Message.TimestampMS, mapped.Conversation.LastMsgPreview); err != nil {
			return nil, nil, "", err
		}
		tid := store.ThreadIDForConversation(existingConv.IsForum, mapped.Message.SubsessionID)
		_ = b.store.EnsureThreadInitialized(ctx, mapped.Conversation.SessionID, tid, false)
	}

	// Handle forum topic service events or topic activity tracking (M2: atomic inside tx).
	if mapped.TopicEvent != nil {
		topic, err := b.applyTopicEvent(ctx, mapped.TopicEvent)
		if err != nil {
			return nil, nil, "", err
		}
		if topic.SubsessionID != store.GeneralTopicSubsessionID {
			tCopy := topic
			events = append(events, func() (model.Event, error) {
				return morningchannel.SubsessionUpdated(mapper.TopicToModelSubsession(tCopy))
			})
		}
	} else if mapped.Message.SubsessionID != "" || mapped.Conversation.IsForum || existingConv.IsForum {
		if err := b.touchTopicActivity(ctx, mapped.Message, mapped.Conversation.LastMsgPreview, inserted); err != nil {
			return nil, nil, "", err
		}
	}

	// Queue Morning events (R5) to emit after transaction commit.
	hydrated := b.hydrateMessageList(ctx, persistedRec.SessionID, existingConv.Title, []store.MessageRecord{persistedRec})
	modelMsg := mapper.RecordToModelMessage(persistedRec, existingConv.Title)
	if len(hydrated) == 1 {
		modelMsg = hydrated[0]
	}
	if isEdit {
		events = append(events, func() (model.Event, error) {
			return morningchannel.MessageUpdated(modelMsg)
		})
	} else if inserted && b.isWithinRealtimeWindow(modelMsg.Time) {
		events = append(events, func() (model.Event, error) {
			return morningchannel.MessageCreated(modelMsg)
		})
	}

	return events, pendingDeltas, restoredSessionID, nil
}

func (b *BotService) isWithinRealtimeWindow(msgTime time.Time) bool {
	if msgTime.IsZero() {
		return false
	}
	age := b.now().Sub(msgTime)
	return age <= realtimeEventWindow && age >= -5*time.Minute
}

func (b *BotService) applyTopicEvent(ctx context.Context, ev *mapper.TopicEvent) (store.TopicRecord, error) {
	topic, exists, err := b.store.GetTopic(ctx, ev.SessionID, ev.SubsessionID)
	if err != nil {
		return store.TopicRecord{}, err
	}
	if !exists {
		topic = store.TopicRecord{
			SessionID:        ev.SessionID,
			SubsessionID:     ev.SubsessionID,
			AnchorMsgID:      ev.AnchorMsgID,
			CreatedAtMS:      ev.CreatedAtMS,
			HistoryExhausted: true,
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
	topic.UpdatedAt = b.now().UnixMilli()
	if err := b.store.UpsertTopic(ctx, topic); err != nil {
		return store.TopicRecord{}, err
	}
	return topic, nil
}

func (b *BotService) touchTopicActivity(ctx context.Context, msg store.MessageRecord, preview string, inserted bool) error {
	subID := msg.SubsessionID
	if subID == "" {
		subID = store.GeneralTopicSubsessionID
	}
	topic, exists, err := b.store.GetTopic(ctx, msg.SessionID, subID)
	if err != nil {
		return err
	}
	if !exists {
		var anchorID int64
		title := subID
		if subID == store.GeneralTopicSubsessionID {
			anchorID = 1
			title = "General"
		} else {
			parsed, _, _ := tgid.ParseTopicSubsessionID(subID)
			anchorID = int64(parsed)
		}
		topic = store.TopicRecord{
			SessionID:        msg.SessionID,
			SubsessionID:     subID,
			AnchorMsgID:      anchorID,
			Title:            title,
			CreatedAtMS:      msg.TimestampMS,
			HistoryExhausted: true,
		}
	}
	if inserted {
		if msg.MsgID != topic.AnchorMsgID && msg.MsgID > topic.LastReplyMsgID {
			topic.ReplyCount++
		}
		if msg.MsgID > topic.LastReplyMsgID {
			topic.LastReplyMsgID = msg.MsgID
			topic.LastReplyTimeMS = msg.TimestampMS
			topic.LastReplyPreview = preview
		} else if msg.MsgID == topic.LastReplyMsgID {
			if topic.LastReplyTimeMS == 0 && msg.TimestampMS > 0 {
				topic.LastReplyTimeMS = msg.TimestampMS
			}
			if topic.LastReplyPreview == "" && preview != "" {
				topic.LastReplyPreview = preview
			}
		}
	} else if msg.MsgID == topic.LastReplyMsgID {
		topic.LastReplyPreview = preview
		if topic.LastReplyTimeMS == 0 && msg.TimestampMS > 0 {
			topic.LastReplyTimeMS = msg.TimestampMS
		}
	}
	topic.UpdatedAt = b.now().UnixMilli()
	return b.store.UpsertTopic(ctx, topic)
}

func (b *BotService) ingestReactionUpdated(ctx context.Context, r *botapi.MessageReactionUpdated) ([]func() (model.Event, error), error) {
	peer, _, err := mapper.PeerFromBotChat(r.Chat, false)
	if err != nil {
		return nil, nil
	}
	sessionID := peer.SessionID()
	rec, ok, err := b.store.GetMessage(ctx, sessionID, r.MessageID)
	if err != nil || !ok {
		return nil, err
	}

	var env contract.MessagePayloadEnvelope
	if rec.PayloadJSON != "" {
		_ = json.Unmarshal([]byte(rec.PayloadJSON), &env)
	}
	if env.Telegram == nil {
		env.Telegram = &contract.MessagePayload{}
	}

	b.mu.RLock()
	selfID := int64(0)
	if b.selfUser != nil {
		selfID = b.selfUser.ID
	}
	b.mu.RUnlock()
	isSelfActor := r.User != nil && selfID > 0 && r.User.ID == selfID

	counts := make(map[string]*contract.MessageReaction)
	for i := range env.Telegram.Reactions {
		rx := env.Telegram.Reactions[i]
		key := reactionKey(rx.Emoji, rx.CustomEmojiID)
		counts[key] = &rx
	}
	for _, oldR := range r.OldReaction {
		key := reactionKey(oldR.Emoji, oldR.CustomEmojiID)
		if cur, exists := counts[key]; exists {
			if isSelfActor && !cur.Chosen {
				continue
			}
			cur.Count--
			if isSelfActor {
				cur.Chosen = false
			}
			if cur.Count <= 0 {
				delete(counts, key)
			}
		}
	}
	for _, newR := range r.NewReaction {
		key := reactionKey(newR.Emoji, newR.CustomEmojiID)
		cur, exists := counts[key]
		if !exists {
			cur = &contract.MessageReaction{
				Emoji:         newR.Emoji,
				CustomEmojiID: newR.CustomEmojiID,
			}
			counts[key] = cur
		} else if isSelfActor && cur.Chosen {
			continue
		}
		cur.Count++
		if isSelfActor {
			cur.Chosen = true
		}
	}

	next := make([]contract.MessageReaction, 0, len(counts))
	for _, v := range counts {
		next = append(next, *v)
	}
	env.Telegram.Reactions = next

	raw, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	if _, err := b.store.UpdateMessagePayload(ctx, sessionID, r.MessageID, string(raw)); err != nil {
		return nil, err
	}
	rec.PayloadJSON = string(raw)

	conv, _, _ := b.store.GetConversation(ctx, sessionID)
	msgCopy := mapper.RecordToModelMessage(rec, conv.Title)
	if hydrated := b.hydrateMessageList(ctx, rec.SessionID, conv.Title, []store.MessageRecord{rec}); len(hydrated) == 1 {
		msgCopy = hydrated[0]
	}
	return []func() (model.Event, error){
		func() (model.Event, error) {
			return morningchannel.MessageUpdated(msgCopy)
		},
	}, nil
}

func (b *BotService) ingestReactionCountUpdated(ctx context.Context, r *botapi.MessageReactionCountUpdated) ([]func() (model.Event, error), error) {
	peer, _, err := mapper.PeerFromBotChat(r.Chat, false)
	if err != nil {
		return nil, nil
	}
	sessionID := peer.SessionID()
	rec, ok, err := b.store.GetMessage(ctx, sessionID, r.MessageID)
	if err != nil || !ok {
		return nil, err
	}

	var env contract.MessagePayloadEnvelope
	if rec.PayloadJSON != "" {
		_ = json.Unmarshal([]byte(rec.PayloadJSON), &env)
	}
	if env.Telegram == nil {
		env.Telegram = &contract.MessagePayload{}
	}

	next := make([]contract.MessageReaction, 0, len(r.Reactions))
	for _, rc := range r.Reactions {
		next = append(next, contract.MessageReaction{
			Emoji:         rc.Type.Emoji,
			CustomEmojiID: rc.Type.CustomEmojiID,
			Count:         rc.TotalCount,
		})
	}
	env.Telegram.Reactions = next

	raw, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	if _, err := b.store.UpdateMessagePayload(ctx, sessionID, r.MessageID, string(raw)); err != nil {
		return nil, err
	}
	rec.PayloadJSON = string(raw)

	conv, _, _ := b.store.GetConversation(ctx, sessionID)
	msgCopy := mapper.RecordToModelMessage(rec, conv.Title)
	if hydrated := b.hydrateMessageList(ctx, rec.SessionID, conv.Title, []store.MessageRecord{rec}); len(hydrated) == 1 {
		msgCopy = hydrated[0]
	}
	return []func() (model.Event, error){
		func() (model.Event, error) {
			return morningchannel.MessageUpdated(msgCopy)
		},
	}, nil
}

func (b *BotService) ingestMyChatMember(ctx context.Context, m *botapi.ChatMemberUpdated) ([]func() (model.Event, error), []model.SyncDelta, string, bool, bool, bool, bool, int64, error) {
	peer, chatType, err := mapper.PeerFromBotChat(m.Chat, false)
	if err != nil {
		return nil, nil, "", false, false, false, false, 0, nil
	}
	sessionID := peer.SessionID()
	status := m.NewChatMember.Status
	canPost := status != "left" && status != "kicked"
	canPin := botAdminCanPinMessages(m.NewChatMember, chatType)
	canDelete := botAdminCanDeleteMessages(m.NewChatMember)
	hasRights := peer.Kind == tgid.KindChat || peer.Kind == tgid.KindChannel
	if peer.Kind == tgid.KindUser {
		canPin = true
		canDelete = false
	}
	membership := ""
	switch status {
	case "left", "kicked":
		membership = contract.MembershipLeft
	case "member", "administrator", "creator", "restricted":
		membership = contract.MembershipJoined
	}
	isLeft := membership == contract.MembershipLeft
	prev, ok, err := b.store.GetConversation(ctx, sessionID)
	if err != nil {
		return nil, nil, sessionID, canPin, canDelete, hasRights, isLeft, 0, err
	}
	leftSec := int64(0)
	if isLeft {
		if m.Date > 0 {
			leftSec = m.Date
		} else {
			leftSec = b.now().Unix()
			if prevSec := prev.LastMsgTimeMS / 1000; prevSec > leftSec {
				leftSec = prevSec
			}
		}
	}
	next := prev
	if !ok {
		next = store.ConversationRecord{
			SessionID:         sessionID,
			ChatType:          chatType,
			TGID:              peer.PlainID,
			PeerUserID:        peer.ContactID(),
			Title:             mapper.ChatTitle(m.Chat),
			Username:          m.Chat.Username,
			Membership:        membership,
			CanPost:           canPost,
			CanPinMessages:    canPin,
			CanDeleteMessages: canDelete,
			IsForum:           m.Chat.IsForum,
			HistoryExhausted:  true,
			UpdatedAt:         b.now().UnixMilli(),
		}
	} else {
		next.Title = mapper.ChatTitle(m.Chat)
		next.Username = m.Chat.Username
		if membership != "" {
			next.Membership = membership
		}
		next.CanPost = canPost
		next.CanPinMessages = canPin
		next.CanDeleteMessages = canDelete
		next.IsForum = m.Chat.IsForum
		next.HistoryExhausted = true
		next.UpdatedAt = b.now().UnixMilli()
	}
	seqChanged, err := b.store.UpsertConversation(ctx, next)
	if err != nil {
		return nil, nil, sessionID, canPin, canDelete, hasRights, isLeft, leftSec, err
	}

	var pendingDeltas []model.SyncDelta
	if seqChanged {
		seq, sErr := b.store.DirectorySeq(ctx)
		if sErr != nil {
			return nil, nil, sessionID, canPin, canDelete, hasRights, isLeft, leftSec, sErr
		}
		stored, sOK, gErr := b.store.GetConversation(ctx, sessionID)
		if gErr != nil {
			return nil, nil, sessionID, canPin, canDelete, hasRights, isLeft, leftSec, gErr
		}
		if !sOK {
			stored = next
		}
		d, dErr := b.buildConversationSyncDelta(ctx, seq, prev, ok, stored)
		if dErr != nil {
			return nil, nil, sessionID, canPin, canDelete, hasRights, isLeft, leftSec, dErr
		}
		pendingDeltas = append(pendingDeltas, d)
	}

	var events []func() (model.Event, error)
	if ok {
		var changed []string
		if membership != "" && prev.Membership != membership {
			changed = append(changed, "membership")
		}
		if prev.CanPinMessages != canPin || prev.CanDeleteMessages != canDelete {
			changed = append(changed, "profile")
		}
		if len(changed) > 0 {
			sid := sessionID
			ch := changed
			events = append(events, func() (model.Event, error) {
				return morningchannel.NewEvent(contract.EventSessionStateUpdated, sessionStateUpdatedPayload{
					SessionID: sid,
					Changed:   ch,
				})
			})
		}
	}
	return events, pendingDeltas, sessionID, canPin, canDelete, hasRights, isLeft, leftSec, nil
}

func (b *BotService) buildChannelUpdatedEvent(dirty bool) (model.Event, uint64, bool, bool) {
	b.mu.RLock()
	needSelf := !b.selfIDReported && b.selfUser != nil
	selfUser := b.selfUser
	label := b.label
	genBefore := b.stateGen
	b.mu.RUnlock()

	if !dirty && !needSelf {
		return model.Event{}, 0, false, false
	}
	info := model.ChannelInfo{
		Payload: b.channelPayloadJSON(),
	}
	sentSelfID := false
	if selfUser != nil {
		selfID := strconv.FormatInt(selfUser.ID, 10)
		displayName := formatBotDisplayName(selfUser, label)
		info.SelfID = &selfID
		info.DisplayName = &displayName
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

func (b *BotService) onChannelUpdatedSent(genBefore uint64, sentSelfID bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if sentSelfID {
		b.selfIDReported = true
	}
	return b.stateGen == genBefore
}

func (b *BotService) handleEventResults(ctx context.Context, sent []model.Event, results []model.EventResult) {
	b.deltaRecovery.HandleResults(ctx, sent, results)
}

func (b *BotService) handleEventOverflowResync(ctx context.Context) {
	b.deltaRecovery.HandleOverflow(ctx)
}

// FlushEvents immediately flushes all queued outbound host events without holding any mutex during HTTP I/O.
func (b *BotService) FlushEvents(ctx context.Context) {
	b.events.Flush(ctx)
}

func (b *BotService) emitEvent(_ context.Context, build func() (model.Event, error)) {
	ev, err := build()
	if err != nil {
		return
	}
	b.events.Enqueue(ev)
}

func eventEncodedSize(ev model.Event) int {
	raw, err := json.Marshal(ev)
	if err != nil {
		return 0
	}
	return len(raw)
}

func (b *BotService) applyBackgroundErrorState(err error) {
	switch botapi.KindOf(err) {
	case botapi.ErrKindAuthExpired:
		b.setState(contract.ConnectionStateAuthExpired, err.Error(), time.Time{})
	case botapi.ErrKindWebhookConflict:
		b.setState(contract.ConnectionStateWebhookConflict, err.Error(), time.Time{})
	case botapi.ErrKindFloodWait:
		ra := botapi.RetryAfterOf(err)
		wait := time.Duration(ra) * time.Second
		if wait > b.backgroundFloodWaitThreshold {
			b.setState(contract.ConnectionStateFloodWait, err.Error(), b.now().Add(wait))
		}
	case botapi.ErrKindProxyError, botapi.ErrKindProxyUnsupported:
		b.setState(contract.ConnectionStateProxyError, err.Error(), time.Time{})
	default:
		b.setState(contract.ConnectionStateReconnecting, err.Error(), time.Time{})
	}
}

func (b *BotService) channelPayloadJSON() jsontext.Value {
	b.mu.RLock()
	u := b.selfUser
	cmds := append([]contract.BotCommand(nil), b.botCommands...)
	state := b.connectionState
	detail := b.stateDetail
	floodUntil := b.floodWaitUntil
	b.mu.RUnlock()

	cp := contract.ChannelPayload{
		AccountType:     contract.AccountTypeBot,
		Engine:          contract.EngineBotAPI,
		BotCommands:     cmds,
		ConnectionState: state,
		StateDetail:     detail,
	}
	if u != nil {
		cp.Username = u.Username
		canRead := u.CanReadAllGroupMessages
		cp.CanReadAllGroupMessages = &canRead
		cp.Premium = u.IsPremium
	}
	if !floodUntil.IsZero() && state == contract.ConnectionStateFloodWait {
		cp.FloodWaitUntil = floodUntil.UTC().Format(time.RFC3339)
	}
	raw, _ := json.Marshal(contract.ChannelPayloadEnvelope{Telegram: &cp})
	return raw
}

// --- Interactive Flood-Wait Helper (M11 / N2) ---

// doInteractive executes an interactive Telegram write call; if Telegram returns 429 with
// retry_after <= InteractiveFloodWaitMax (30s), it waits once and retries automatically without
// switching connectionState to flood_wait.
func (b *BotService) doInteractive(ctx context.Context, fn func() error) error {
	err := fn()
	if err == nil {
		return nil
	}
	if botapi.KindOf(err) != botapi.ErrKindFloodWait {
		return err
	}
	ra := botapi.RetryAfterOf(err)
	if ra <= 0 || time.Duration(ra)*time.Second > b.interactiveFloodWaitMax {
		return err
	}
	if !sleepCtx(ctx, time.Duration(ra)*time.Second) {
		return ctx.Err()
	}
	return fn()
}

// --- Standard Tool Handlers ---

func (b *BotService) handleChannelInfo(_ context.Context, call *morningchannel.Call) error {
	b.mu.RLock()
	u := b.selfUser
	label := b.label
	b.mu.RUnlock()

	displayName := formatBotDisplayName(u, label)
	info := model.ChannelInfo{
		DisplayName: &displayName,
		Payload:     b.channelPayloadJSON(),
	}
	if u != nil && u.ID > 0 {
		sid := strconv.FormatInt(u.ID, 10)
		info.SelfID = &sid
	}
	return call.JSON(info)
}

type sessionFilterArgs struct {
	ContactID string `json:"contactID,omitempty"`
	GroupID   string `json:"groupID,omitempty"`
	ChatType  string `json:"chatType,omitempty"`
	Archived  *bool  `json:"archived,omitempty"`
	Pinned    *bool  `json:"pinned,omitempty"`
}

func (b *BotService) handleSessionList(ctx context.Context, call *morningchannel.Call) error {
	if b.waitInitialPollOnSessionList {
		select {
		case <-b.initialPollDone:
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}

	var q model.PageQuery
	if err := json.Unmarshal(call.Arguments, &q, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid session.list arguments.")
	}
	filterHash, err := q.FilterHash()
	if err != nil {
		return err
	}

	var f sessionFilterArgs
	if len(q.Filter) > 0 {
		if err := json.Unmarshal(q.Filter, &f, json.RejectUnknownMembers(true)); err != nil {
			return errors.ErrInvalidArgument.New("Invalid session.list filter.")
		}
	}

	convs, err := b.store.ListConversations(ctx, store.ConversationFilter{
		ContactID: f.ContactID,
		GroupID:   f.GroupID,
		ChatType:  f.ChatType,
		Archived:  f.Archived,
		Pinned:    f.Pinned,
	})
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to list conversations.")
	}

	sids := make([]string, len(convs))
	for i, c := range convs {
		sids[i] = c.SessionID
	}
	summaries, _ := b.store.BatchSessionHistorySummary(ctx, sids, true)

	sessions := make([]model.Session, 0, len(convs))
	posByID := make(map[string]string, len(convs))
	for _, c := range convs {
		if sum, ok := summaries[c.SessionID]; ok {
			c.HistoryExhausted = sum.Exhausted
			c.OldestMessageTimeMS = sum.OldestContinuousTimeMS
		} else {
			c.HistoryExhausted = true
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

func (b *BotService) handleSessionGet(ctx context.Context, call *morningchannel.Call) error {
	var req model.SessionGet
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid session.get arguments.")
	}
	conv, ok, err := b.store.GetConversation(ctx, req.SessionID)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read conversation.")
	}
	if !ok {
		return errors.ErrNotFound.New("Session not found.")
	}
	if summaries, sErr := b.store.BatchSessionHistorySummary(ctx, []string{conv.SessionID}, true); sErr == nil {
		if sum, found := summaries[conv.SessionID]; found {
			conv.HistoryExhausted = sum.Exhausted
			conv.OldestMessageTimeMS = sum.OldestContinuousTimeMS
		} else {
			conv.HistoryExhausted = true
		}
	} else {
		conv.HistoryExhausted = true
	}
	return call.JSON(mapper.ConversationToModelSession(conv))
}

func (b *BotService) handleSubsessionGet(ctx context.Context, call *morningchannel.Call) error {
	var req model.SubsessionGet
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid subsession.get arguments.")
	}
	if req.SubsessionID == store.GeneralTopicSubsessionID {
		return errors.ErrNotFound.New("Subsession not found.")
	}
	topic, ok, err := b.store.GetTopic(ctx, req.SessionID, req.SubsessionID)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read subsession.")
	}
	if !ok {
		return errors.ErrNotFound.New("Subsession not found.")
	}
	return call.JSON(mapper.TopicToModelSubsession(topic))
}

func (b *BotService) hydrateMessageList(ctx context.Context, sessionID, sessionName string, records []store.MessageRecord) []model.Message {
	if len(records) == 0 {
		return []model.Message{}
	}
	b.mu.RLock()
	var selfID, selfUser string
	if b.selfUser != nil {
		selfID = strconv.FormatInt(b.selfUser.ID, 10)
		selfUser = b.selfUser.Username
	}
	b.mu.RUnlock()
	return hydrateMessageRecords(ctx, hydrateOptions{
		Store:       b.store,
		SessionID:   sessionID,
		SessionName: sessionName,
		SelfID:      selfID,
		SelfUser:    selfUser,
		IsRemote:    false,
	}, records)
}

func (b *BotService) cascadeReplyDeletions(ctx context.Context, isChannelBox bool, deletedSessionID string, deletedMsgIDs []int64) {
	affected, err := b.store.MarkReplyTargetsDeleted(ctx, isChannelBox, deletedSessionID, deletedMsgIDs)
	if err != nil || len(affected) == 0 {
		return
	}
	bySession := make(map[string][]store.MessageRecord)
	for _, rec := range affected {
		bySession[rec.SessionID] = append(bySession[rec.SessionID], rec)
	}
	for sid, recs := range bySession {
		conv, _, _ := b.store.GetConversation(ctx, sid)
		hydrated := b.hydrateMessageList(ctx, sid, conv.Title, recs)
		for _, m := range hydrated {
			msgCopy := m
			b.emitEvent(ctx, func() (model.Event, error) {
				return morningchannel.MessageUpdated(msgCopy)
			})
		}
	}
}

// handleMessageList serves Bot message.list with strict SQL LIMIT queries and zero legacy coverage gates (SPEC v3 §1.2.5 / M9 #4 / N1).
func (b *BotService) handleMessageList(ctx context.Context, call *morningchannel.Call) error {
	var req model.MessageQuery
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.list arguments.")
	}
	if req.Limit < 0 || req.Limit > 500 || (req.After != "" && req.Before != "") || req.After == "END" {
		return errors.ErrInvalidArgument.New("Invalid pagination parameters.")
	}
	startTime, endTime, err := req.TimeRange()
	if err != nil {
		return errors.ErrInvalidArgument.New(err.Error())
	}

	conv, ok, err := b.store.GetConversation(ctx, req.SessionID)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read conversation.")
	}
	if !ok {
		return errors.ErrNotFound.New("Session not found.")
	}

	var startMS, endMS int64
	if !startTime.IsZero() {
		startMS = startTime.UnixMilli()
	}
	if !endTime.IsZero() {
		endMS = endTime.UnixMilli()
	}

	effLimit := req.Limit
	if effLimit <= 0 {
		effLimit = 100
	}
	filter := store.MessageWindowFilter{
		StartMS:  startMS,
		EndMS:    endMS,
		MsgType:  req.Type,
		SenderID: req.SenderID,
	}
	scope := fmt.Sprintf("messages:v1:%s|%s|%s|%s|%s|%s",
		req.SessionID, req.SubsessionID, req.Start, req.End, req.Type, req.SenderID)

	var (
		records       []store.MessageRecord
		hasMoreBefore bool
		hasMoreAfter  bool
		reverse       bool
	)

	switch {
	case req.Before == "END":
		reverse = true
		records, hasMoreBefore, err = b.store.QueryMessagesBoundedOlder(ctx, req.SessionID, req.SubsessionID, store.MaxHistoryMsgID, 1, filter, effLimit)
	case req.Before != "":
		reverse = true
		var cur messageListCursor
		if err = morningchannel.DecodeCursor(req.Before, &cur); err != nil {
			return err
		}
		if cur.Version != messageListCursorVersion || cur.Scope != scope {
			return errors.ErrInvalidArgument.New("Cursor belongs to another query.")
		}
		anchorID, pErr := parseMessageCursorMsgID(cur.Position)
		if pErr != nil {
			return pErr
		}
		if anchorID > 1 {
			records, hasMoreBefore, err = b.store.QueryMessagesBoundedOlder(ctx, req.SessionID, req.SubsessionID, anchorID-1, 1, filter, effLimit)
		}
		if err == nil && len(records) > 0 {
			newerProbe, _, nErr := b.store.QueryMessagesBoundedNewer(ctx, req.SessionID, req.SubsessionID, records[len(records)-1].MsgID+1, store.MaxHistoryMsgID, filter, 1)
			if nErr == nil && len(newerProbe) > 0 {
				hasMoreAfter = true
			}
		}
	case req.After != "":
		reverse = false
		var cur messageListCursor
		if err = morningchannel.DecodeCursor(req.After, &cur); err != nil {
			return err
		}
		if cur.Version != messageListCursorVersion || cur.Scope != scope {
			return errors.ErrInvalidArgument.New("Cursor belongs to another query.")
		}
		anchorID, pErr := parseMessageCursorMsgID(cur.Position)
		if pErr != nil {
			return pErr
		}
		records, hasMoreAfter, err = b.store.QueryMessagesBoundedNewer(ctx, req.SessionID, req.SubsessionID, anchorID+1, store.MaxHistoryMsgID, filter, effLimit)
		if err == nil && len(records) > 0 && records[0].MsgID > 1 {
			olderProbe, _, oErr := b.store.QueryMessagesBoundedOlder(ctx, req.SessionID, req.SubsessionID, records[0].MsgID-1, 1, filter, 1)
			if oErr == nil && len(olderProbe) > 0 {
				hasMoreBefore = true
			}
		}
	default:
		reverse = false
		records, hasMoreAfter, err = b.store.QueryMessagesBoundedNewer(ctx, req.SessionID, req.SubsessionID, 1, store.MaxHistoryMsgID, filter, effLimit)
	}
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to list messages.")
	}

	hydrated := b.hydrateMessageList(ctx, req.SessionID, conv.Title, records)
	items, keptRecs, budgetTrimmed, bErr := applyMessagePageByteBudget(hydrated, records, reverse)
	if bErr != nil {
		return bErr
	}
	if budgetTrimmed {
		if reverse {
			hasMoreBefore = true
		} else {
			hasMoreAfter = true
		}
	}

	var pag model.Pagination
	pag.HasMoreBefore = hasMoreBefore
	pag.HasMoreAfter = hasMoreAfter
	if pag.HasMoreBefore && len(keptRecs) > 0 {
		if tok, cErr := morningchannel.EncodeCursor(messageListCursor{
			Version:  messageListCursorVersion,
			Scope:    scope,
			Position: formatMessageCursorPosition(keptRecs[0].TimestampMS, keptRecs[0].MsgID),
		}); cErr == nil {
			pag.BeforeCursor = tok
		}
	}
	if pag.HasMoreAfter && len(keptRecs) > 0 {
		last := keptRecs[len(keptRecs)-1]
		if tok, cErr := morningchannel.EncodeCursor(messageListCursor{
			Version:  messageListCursorVersion,
			Scope:    scope,
			Position: formatMessageCursorPosition(last.TimestampMS, last.MsgID),
		}); cErr == nil {
			pag.AfterCursor = tok
		}
	}

	return call.JSON(model.MessagePage{
		Items:      items,
		Pagination: pag,
		Total:      nil,
	})
}

func (b *BotService) handleMessageGet(ctx context.Context, call *morningchannel.Call) error {
	var req model.MessageGet
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.get arguments.")
	}
	msgID, err := strconv.ParseInt(req.MessageID, 10, 64)
	if err != nil || msgID <= 0 {
		return errors.ErrInvalidArgument.New("Invalid messageID.")
	}
	rec, ok, err := b.store.GetMessage(ctx, req.SessionID, msgID)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read message.")
	}
	if !ok || !rec.Visible || rec.IsDeleted {
		return errors.ErrNotFound.New("Message not found.")
	}
	conv, _, _ := b.store.GetConversation(ctx, req.SessionID)
	hydrated := b.hydrateMessageList(ctx, req.SessionID, conv.Title, []store.MessageRecord{rec})
	if len(hydrated) == 1 {
		return call.JSON(hydrated[0])
	}
	return call.JSON(mapper.RecordToModelMessage(rec, conv.Title))
}

func (b *BotService) handleMessageSearch(ctx context.Context, call *morningchannel.Call) error {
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

	records, err := b.store.SearchMessagesFiltered(ctx, req.Keyword, req.SessionID, req.SubsessionID, req.SenderID, req.Type, startMS, endMS)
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
			conv, _, _ := b.store.GetConversation(ctx, rec.SessionID)
			name = conv.Title
			sessionNames[rec.SessionID] = name
		}
		idStr := strconv.FormatInt(rec.MsgID, 10)
		key := rec.SessionID + "\x1f" + idStr
		recByKey[key] = rec
		// M8: \x1f < '-' < '0' guarantees cursor ordering matches SQLite ORDER BY (timestamp_ms, session_id, msg_id).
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
		hydrated := b.hydrateMessageList(ctx, sid, sessionNames[sid], recs)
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

type sendOptions struct {
	ParseMode          string                    `json:"parseMode,omitempty"`
	DisableLinkPreview bool                      `json:"disableLinkPreview,omitempty"`
	Quote              *contract.SendQuoteOption `json:"quote,omitempty"`
}

func (b *BotService) handleMessageSend(ctx context.Context, call *morningchannel.Call) error {
	if err := b.requireUpstreamWritable(); err != nil {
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
	chatID := int64(peer.TDLibID)

	var threadID int64
	if req.SubsessionID != "" {
		tid, _, parseErr := tgid.ParseTopicSubsessionID(req.SubsessionID)
		if parseErr != nil {
			return errors.ErrInvalidArgument.New("Invalid subsessionID.")
		}
		threadID = int64(tid)
	} else if req.AnchorMessageID != "" {
		aid, parseErr := strconv.ParseInt(req.AnchorMessageID, 10, 64)
		if parseErr != nil || aid <= 0 {
			return errors.ErrInvalidArgument.New("Invalid anchorMessageID.")
		}
		threadID = aid
	}

	var opts sendOptions
	if len(req.Options) > 0 {
		if err := json.Unmarshal(req.Options, &opts); err != nil {
			return errors.ErrInvalidArgument.New("Invalid send options.")
		}
	}

	// M9 + R6 + SPEC v2 §3.3: Pre-validate ALL content blocks and optional quote before sending.
	if err := validateSendQuote(opts.Quote, req.Contents); err != nil {
		return err
	}
	replyParamsList := make([]*botapi.ReplyParameters, len(req.Contents))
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
			rp := &botapi.ReplyParameters{
				MessageID:                rid,
				AllowSendingWithoutReply: true,
			}
			if opts.Quote != nil {
				rp.Quote = opts.Quote.Text
				rp.QuotePosition = opts.Quote.Offset
				rp.QuoteEntities = contractEntitiesToBot(opts.Quote.Entities)
			}
			replyParamsList[i] = rp
		}
		for j, m := range c.Media {
			if strings.TrimSpace(m.URL) == "" {
				return errors.ErrInvalidArgument.Newf("Content block %d media %d has empty URL.", i, j)
			}
			kind := chooseBotMediaKind(m.Type, m.MIMEType)
			maxSize := botapi.MaxMediaUploadBytes
			if kind == "photo" {
				maxSize = botapi.MaxPhotoUploadBytes
			}
			if m.Size > maxSize {
				return errors.ErrInvalidArgument.Newf("Content block %d media %d exceeds Telegram Bot API upload limit (%d bytes).", i, j, maxSize)
			}
		}
	}

	execCtx := morningchannel.Detach(ctx)
	client := b.getClient()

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
		return b.failBotCall(call, rawErr, partial)
	}

	for idx, c := range req.Contents {
		replyParams := replyParamsList[idx]

		switch {
		case len(c.Media) == 0:
			var lpo *botapi.LinkPreviewOptions
			if opts.DisableLinkPreview {
				lpo = &botapi.LinkPreviewOptions{IsDisabled: true}
			}
			var msg *botapi.Message
			sendErr := b.doInteractive(execCtx, func() error {
				var err error
				msg, err = client.SendMessage(execCtx, botapi.SendMessageRequest{
					ChatID:             chatID,
					MessageThreadID:    threadID,
					Text:               c.Content,
					ParseMode:          opts.ParseMode,
					LinkPreviewOptions: lpo,
					ReplyParameters:    replyParams,
				})
				return err
			})
			if sendErr != nil {
				return failWithPartial(sendErr)
			}
			// M9: Record Telegram-confirmed message ID immediately BEFORE local SQLite persistence.
			slot := len(sentMessages)
			sentMessages = append(sentMessages, b.confirmedModelMessage(msg, req.SessionID))
			mMsg, err := b.persistSentMessage(execCtx, msg)
			if err != nil {
				return failWithPartial(errors.ErrInternal.Wrap(err, "Message sent to Telegram but failed to persist locally."))
			}
			sentMessages[slot] = mMsg

		case len(c.Media) == 1:
			m := c.Media[0]
			var msg *botapi.Message
			sendErr := b.doInteractive(execCtx, func() error {
				rc, mimeType, openErr := b.svc.OpenFile(execCtx, m.URL, b.media.OpenLocal)
				if openErr != nil {
					return openErr
				}
				defer func() { _ = rc.Close() }()
				if mimeType == "" {
					mimeType = m.MIMEType
				}
				sendReq := botapi.SendMediaRequest{
					ChatID:          chatID,
					MessageThreadID: threadID,
					Caption:         c.Content,
					ParseMode:       opts.ParseMode,
					ReplyParameters: replyParams,
					File: botapi.InputFile{
						FileName: m.Name,
						MIMEType: mimeType,
						Size:     m.Size,
						Reader:   rc,
					},
				}
				var err error
				switch chooseBotMediaKind(m.Type, mimeType) {
				case "photo":
					msg, err = client.SendPhoto(execCtx, sendReq)
				case "video":
					msg, err = client.SendVideo(execCtx, sendReq)
				case "voice":
					msg, err = client.SendVoice(execCtx, sendReq)
				case "audio":
					msg, err = client.SendAudio(execCtx, sendReq)
				default:
					msg, err = client.SendDocument(execCtx, sendReq)
				}
				return err
			})
			if sendErr != nil {
				return failWithPartial(sendErr)
			}
			// M9: Record Telegram-confirmed message ID immediately BEFORE local SQLite persistence.
			slot := len(sentMessages)
			sentMessages = append(sentMessages, b.confirmedModelMessage(msg, req.SessionID))
			mMsg, err := b.persistSentMessage(execCtx, msg)
			if err != nil {
				return failWithPartial(errors.ErrInternal.Wrap(err, "Media message sent to Telegram but failed to persist locally."))
			}
			sentMessages[slot] = mMsg

		default:
			var msgs []botapi.Message
			sendErr := b.doInteractive(execCtx, func() error {
				items := make([]botapi.MediaGroupItem, 0, len(c.Media))
				closers := make([]func(), 0, len(c.Media))
				defer func() {
					for _, fn := range closers {
						fn()
					}
				}()
				for itemIdx, m := range c.Media {
					rc, mimeType, openErr := b.svc.OpenFile(execCtx, m.URL, b.media.OpenLocal)
					if openErr != nil {
						return openErr
					}
					closers = append(closers, func() { _ = rc.Close() })
					if mimeType == "" {
						mimeType = m.MIMEType
					}
					kind := chooseBotMediaKind(m.Type, mimeType)
					if kind == "voice" {
						kind = "audio"
					}
					caption := ""
					parseMode := ""
					if itemIdx == 0 {
						caption = c.Content
						parseMode = opts.ParseMode
					}
					items = append(items, botapi.MediaGroupItem{
						Type:      kind,
						Caption:   caption,
						ParseMode: parseMode,
						File: botapi.InputFile{
							FileName: m.Name,
							MIMEType: mimeType,
							Size:     m.Size,
							Reader:   rc,
						},
					})
				}
				var err error
				msgs, err = client.SendMediaGroup(execCtx, botapi.SendMediaGroupRequest{
					ChatID:          chatID,
					MessageThreadID: threadID,
					ReplyParameters: replyParams,
					Media:           items,
				})
				return err
			})
			if sendErr != nil {
				return failWithPartial(sendErr)
			}
			if len(msgs) == 0 {
				return failWithPartial(errors.ErrUpstream.New("Telegram sendMediaGroup returned empty result."))
			}
			// M9: Record ALL Telegram-confirmed album IDs and the first slot immediately BEFORE local SQLite writes.
			for mIdx := range msgs {
				albumMessageIDs = append(albumMessageIDs, strconv.FormatInt(msgs[mIdx].MessageID, 10))
			}
			slot := len(sentMessages)
			sentMessages = append(sentMessages, b.confirmedModelMessage(&msgs[0], req.SessionID))
			for mIdx := range msgs {
				persisted, pErr := b.persistSentMessage(execCtx, &msgs[mIdx])
				if pErr != nil {
					return failWithPartial(errors.ErrInternal.Wrap(pErr, "Album sent to Telegram but failed to persist locally."))
				}
				if mIdx == 0 {
					sentMessages[slot] = persisted
				}
			}
		}
	}

	result := model.SendResult{
		Messages: sentMessages,
		Data:     mapper.BuildAlbumSendData(albumMessageIDs),
	}
	return call.Sent(result)
}

// confirmedModelMessage builds an in-memory model.Message snapshot from a Telegram-confirmed
// botapi.Message without touching SQLite so confirmed IDs are never lost if local persistence fails (M9).
func (b *BotService) confirmedModelMessage(msg *botapi.Message, fallbackSessionID string) model.Message {
	b.mu.RLock()
	selfUser := b.selfUser
	b.mu.RUnlock()

	cp := *msg
	if cp.From == nil && selfUser != nil {
		u := *selfUser
		cp.From = &u
	}
	if mapped, err := mapper.MapBotMessage(context.Background(), &cp, selfUser, nil); err == nil {
		mapped.Message.IsSelf = true
		return mapper.RecordToModelMessage(mapped.Message, mapper.ChatTitle(cp.Chat))
	}
	var senderID, senderName string
	if cp.From != nil {
		senderID = strconv.FormatInt(cp.From.ID, 10)
		senderName = cp.From.DisplayName()
	}
	var msgTime time.Time
	if cp.Date > 0 {
		msgTime = time.Unix(cp.Date, 0).UTC()
	}
	text := cp.Text
	if text == "" {
		text = cp.Caption
	}
	return model.Message{
		ID:         strconv.FormatInt(cp.MessageID, 10),
		SessionID:  fallbackSessionID,
		SenderID:   senderID,
		SenderName: senderName,
		IsSelf:     true,
		Time:       msgTime,
		Type:       model.MessageTypeText,
		Content:    text,
		Media:      []model.Media{},
		Mentions:   []model.Mention{},
	}
}

func (b *BotService) persistSentMessage(ctx context.Context, msg *botapi.Message) (model.Message, error) {
	b.mu.RLock()
	selfUser := b.selfUser
	b.mu.RUnlock()

	if msg.From == nil && selfUser != nil {
		cp := *selfUser
		msg.From = &cp
	}
	mapped, err := mapper.MapBotMessage(ctx, msg, selfUser, b.media)
	if err != nil {
		return model.Message{}, err
	}
	mapped.Message.IsSelf = true

	var (
		existingConv  store.ConversationRecord
		pendingDeltas []model.SyncDelta
	)
	b.dirDeltaMu.Lock()
	txErr := b.store.WithTx(ctx, func(txCtx context.Context) error {
		conv, exists, gErr := b.store.GetConversation(txCtx, mapped.Conversation.SessionID)
		if gErr != nil {
			return gErr
		}
		if !exists {
			seqChanged, upErr := b.store.UpsertConversation(txCtx, mapped.Conversation)
			if upErr != nil {
				return upErr
			}
			stored, ok, sErr := b.store.GetConversation(txCtx, mapped.Conversation.SessionID)
			if sErr != nil {
				return sErr
			}
			if !ok {
				stored = mapped.Conversation
			}
			existingConv = stored
			if seqChanged {
				seq, seqErr := b.store.DirectorySeq(txCtx)
				if seqErr != nil {
					return seqErr
				}
				delta, dErr := b.buildConversationSyncDelta(txCtx, seq, store.ConversationRecord{}, false, stored)
				if dErr != nil {
					return dErr
				}
				pendingDeltas = append(pendingDeltas, delta)
			}
		} else {
			existingConv = conv
		}
		_, inserted, uErr := b.store.UpsertMessage(txCtx, mapped.Message)
		if uErr != nil {
			return uErr
		}
		if cErr := b.store.UpdateConversationLastMessageTx(txCtx, mapped.Conversation.SessionID, mapped.Message.MsgID, mapped.Message.TimestampMS, mapped.Conversation.LastMsgPreview); cErr != nil {
			return cErr
		}
		if mapped.Message.SubsessionID != "" {
			if tErr := b.touchTopicActivity(txCtx, mapped.Message, mapped.Conversation.LastMsgPreview, inserted); tErr != nil {
				return tErr
			}
		}
		return nil
	})
	if txErr == nil && len(pendingDeltas) > 0 {
		b.enqueueSyncDeltas(pendingDeltas)
	}
	b.dirDeltaMu.Unlock()
	if txErr != nil {
		return model.Message{}, txErr
	}

	return mapper.RecordToModelMessage(mapped.Message, existingConv.Title), nil
}

// persistEditedMessage updates an edited message in SQLite WITHOUT expanding conversation coverage bounds (M7).
func (b *BotService) persistEditedMessage(ctx context.Context, msg *botapi.Message) (model.Message, error) {
	b.mu.RLock()
	selfUser := b.selfUser
	b.mu.RUnlock()

	if msg.From == nil && selfUser != nil {
		cp := *selfUser
		msg.From = &cp
	}
	mapped, err := mapper.MapBotMessage(ctx, msg, selfUser, b.media)
	if err != nil {
		return model.Message{}, err
	}
	mapped.Message.IsSelf = true

	existingConv, exists, err := b.store.GetConversation(ctx, mapped.Conversation.SessionID)
	if err != nil {
		return model.Message{}, err
	}
	if !exists {
		conv := mapped.Conversation
		conv.LastMsgID = 0
		conv.LastMsgTimeMS = 0
		conv.LastMsgPreview = ""
		if _, err := b.store.UpsertConversation(ctx, conv); err != nil {
			return model.Message{}, err
		}
		existingConv = conv
	}
	if _, _, err := b.store.UpsertMessage(ctx, mapped.Message); err != nil {
		return model.Message{}, err
	}
	// M3: Re-read merged row so preserved deleted:true reply snapshots and payload.transcript
	// are preserved in message.edit responses and message.updated events.
	persistedRec := mapped.Message
	if stored, ok, gErr := b.store.GetMessage(ctx, mapped.Message.SessionID, mapped.Message.MsgID); gErr == nil && ok {
		persistedRec = stored
	}
	if persistedRec.SubsessionID != "" {
		if _, exists, gErr := b.store.GetTopic(ctx, persistedRec.SessionID, persistedRec.SubsessionID); gErr == nil && exists {
			_ = b.touchTopicActivity(ctx, persistedRec, mapped.Conversation.LastMsgPreview, false)
		}
	}
	if hydrated := b.hydrateMessageList(ctx, persistedRec.SessionID, existingConv.Title, []store.MessageRecord{persistedRec}); len(hydrated) == 1 {
		return hydrated[0], nil
	}
	return mapper.RecordToModelMessage(persistedRec, existingConv.Title), nil
}

func (b *BotService) handleFileResolve(ctx context.Context, call *morningchannel.Call) error {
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
		if b.uiProvider != nil {
			if url, ok := b.uiProvider.ResolveFile(parsed.FileID); ok {
				items[i] = model.FileResolveItem{Ref: raw, URL: url}
				continue
			}
		}
		remainingIdx = append(remainingIdx, i)
		remainingRefs = append(remainingRefs, raw)
	}

	if len(remainingRefs) > 0 {
		resolved := b.media.Resolve(ctx, remainingRefs)
		for j, item := range resolved.Items {
			items[remainingIdx[j]] = item
		}
	}

	return call.JSON(model.FileResolveResponse{Items: items})
}

func (b *BotService) serveFiles(w http.ResponseWriter, r *http.Request) {
	rawPath := strings.TrimPrefix(r.URL.Path, "/files/")
	if parsed, err := mediaref.Parse("media://" + strings.TrimLeft(rawPath, "/")); err == nil {
		if b.uiProvider != nil && b.uiProvider.ServeFile(w, r, parsed.FileID) {
			return
		}
	}
	b.media.ServeHTTP(w, r)
}

// --- Wave 1 Unprefixed Extension Tool Handlers ---

func (b *BotService) handleAccountHealth(ctx context.Context, call *morningchannel.Call) error {
	stats, err := b.store.Stats(ctx)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to compute account storage stats.")
	}
	b.mu.RLock()
	state := b.connectionState
	floodUntil := b.floodWaitUntil
	proxyKind := b.proxyKind
	var canRead *bool
	if b.selfUser != nil {
		v := b.selfUser.CanReadAllGroupMessages
		canRead = &v
	}
	b.mu.RUnlock()

	res := map[string]any{
		"accountID":       b.accountID,
		"accountType":     contract.AccountTypeBot,
		"engine":          contract.EngineBotAPI,
		"connectionState": state,
		"proxyKind":       proxyKind,
		"sessionCount":    stats.SessionCount,
		"messageCount":    stats.MessageCount,
		"mediaCacheBytes": stats.MediaCacheBytes,
		"mediaQuotaBytes": b.media.QuotaBytes(),
	}
	if canRead != nil {
		res["canReadAllGroupMessages"] = *canRead
	}
	if !floodUntil.IsZero() && state == contract.ConnectionStateFloodWait {
		res["floodWaitUntil"] = floodUntil.UTC().Format(time.RFC3339)
	}
	return call.JSON(res)
}

func (b *BotService) handleMessageEdit(ctx context.Context, call *morningchannel.Call) error {
	if err := b.requireUpstreamWritable(); err != nil {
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

	existing, found, _ := b.store.GetMessage(ctx, req.SessionID, msgID)
	execCtx := morningchannel.Detach(ctx)
	client := b.getClient()

	var edited *botapi.Message
	editErr := b.doInteractive(execCtx, func() error {
		var err error
		if found && existing.MsgType != model.MessageTypeText && existing.MsgType != model.MessageTypeLink {
			edited, err = client.EditMessageCaption(execCtx, botapi.EditMessageCaptionRequest{
				ChatID:    int64(peer.TDLibID),
				MessageID: msgID,
				Caption:   req.Content,
				ParseMode: req.ParseMode,
			})
		} else {
			var lpo *botapi.LinkPreviewOptions
			if req.DisableLinkPreview {
				lpo = &botapi.LinkPreviewOptions{IsDisabled: true}
			}
			edited, err = client.EditMessageText(execCtx, botapi.EditMessageTextRequest{
				ChatID:             int64(peer.TDLibID),
				MessageID:          msgID,
				Text:               req.Content,
				ParseMode:          req.ParseMode,
				LinkPreviewOptions: lpo,
			})
		}
		return err
	})
	if editErr != nil {
		return b.failBotCall(call, editErr, nil)
	}

	// M7: Persist edited message WITHOUT expanding conversation coverage bounds.
	modelMsg, err := b.persistEditedMessage(execCtx, edited)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to persist edited message.")
	}
	b.emitEvent(execCtx, func() (model.Event, error) {
		return morningchannel.MessageUpdated(modelMsg)
	})
	return call.JSON(map[string]any{"message": modelMsg})
}

func (b *BotService) handleMessageDelete(ctx context.Context, call *morningchannel.Call) error {
	if err := b.requireUpstreamWritable(); err != nil {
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

	execCtx := morningchannel.Detach(ctx)
	delErr := b.doInteractive(execCtx, func() error {
		return b.getClient().DeleteMessages(execCtx, int64(peer.TDLibID), ids)
	})
	if delErr != nil {
		return b.failBotCall(call, delErr, nil)
	}

	// M12: Delete strictly by (session_id, msg_id), never ignore DB errors, and synchronously
	// refresh conversation last_msg preview and affected topic reply_count/last_reply_preview.
	_, refreshedTopics, err := b.store.DeleteSessionMessagesAndRefresh(execCtx, req.SessionID, ids)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to update local store after deleting messages.")
	}

	deletedIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		s := strconv.FormatInt(id, 10)
		deletedIDs = append(deletedIDs, s)
		b.emitEvent(execCtx, func() (model.Event, error) {
			return morningchannel.MessageRemoved(req.SessionID, s)
		})
	}
	for _, topic := range refreshedTopics {
		if topic.SubsessionID == store.GeneralTopicSubsessionID {
			continue
		}
		t := topic
		b.emitEvent(execCtx, func() (model.Event, error) {
			return morningchannel.SubsessionUpdated(mapper.TopicToModelSubsession(t))
		})
	}
	b.cascadeReplyDeletions(execCtx, peer.IsChannelBox(), req.SessionID, ids)
	return call.JSON(map[string]any{"deletedIDs": deletedIDs})
}

func (b *BotService) handleMessageContext(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID    string `json:"sessionID"`
		SubsessionID string `json:"subsessionID,omitempty"`
		MessageID    string `json:"messageID"`
		Direction    string `json:"direction,omitempty"`
		Limit        int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid message.context arguments.")
	}
	if _, err := tgid.ParseSessionID(req.SessionID); err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	targetMsgID, err := strconv.ParseInt(req.MessageID, 10, 64)
	if err != nil || targetMsgID <= 0 {
		return errors.ErrInvalidArgument.New("Invalid messageID.")
	}
	direction := req.Direction
	if direction == "" {
		direction = "around"
	}
	if direction != "around" && direction != "older" && direction != "newer" {
		return errors.ErrInvalidArgument.New("direction must be one of around, older, newer.")
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 40
	}
	if limit > 100 {
		limit = 100
	}

	conv, ok, err := b.store.GetConversation(ctx, req.SessionID)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read conversation.")
	}
	if !ok {
		return errors.ErrNotFound.New("Session not found.")
	}

	localRes, err := b.store.ListMessagesContext(ctx, store.MessageContextOptions{
		SessionID:    req.SessionID,
		SubsessionID: req.SubsessionID,
		AnchorMsgID:  targetMsgID,
		Direction:    direction,
		Limit:        limit,
	})
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read local message context.")
	}
	hydrated := b.hydrateMessageList(ctx, req.SessionID, conv.Title, localRes.Items)
	var oldestStr, newestStr string
	if len(localRes.Items) > 0 {
		oldestStr = strconv.FormatInt(localRes.Items[0].MsgID, 10)
		newestStr = strconv.FormatInt(localRes.Items[len(localRes.Items)-1].MsgID, 10)
	}
	hasOlder := localRes.HasMoreLocalOlder
	hasNewer := localRes.HasMoreLocalNewer
	if direction == "older" {
		hasNewer = true
	}
	if direction == "newer" {
		hasOlder = true
	}
	return call.JSON(MessageContextResponse{
		Items:         hydrated,
		TargetFound:   localRes.TargetFound,
		TargetDeleted: localRes.TargetDeleted,
		HasOlder:      hasOlder,
		HasNewer:      hasNewer,
		OldestID:      oldestStr,
		NewestID:      newestStr,
		Source:        "local",
	})
}

func (b *BotService) handleMessageReact(ctx context.Context, call *morningchannel.Call) error {
	if err := b.requireUpstreamWritable(); err != nil {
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

	reactions := []botapi.ReactionType{}
	if !req.Remove {
		switch {
		case req.CustomEmojiID != "":
			reactions = append(reactions, botapi.ReactionType{Type: "custom_emoji", CustomEmojiID: req.CustomEmojiID})
		case req.Emoji != "":
			reactions = append(reactions, botapi.ReactionType{Type: "emoji", Emoji: req.Emoji})
		default:
			return errors.ErrInvalidArgument.New("Either emoji, customEmojiID, or remove=true is required.")
		}
	}

	execCtx := morningchannel.Detach(ctx)
	reactErr := b.doInteractive(execCtx, func() error {
		return b.getClient().SetMessageReaction(execCtx, botapi.SetMessageReactionRequest{
			ChatID:    int64(peer.TDLibID),
			MessageID: msgID,
			Reaction:  reactions,
		})
	})
	if reactErr != nil {
		return b.failBotCall(call, reactErr, nil)
	}
	// Telegram Bot API does not echo message_reaction updates back for the bot's own
	// setMessageReaction call; persist the chosen reaction locally and emit message.updated
	// so the Morning Channel View immediately reflects it.
	if updatedMsg, ok, err := applyOptimisticMessageReaction(execCtx, b.store, req.SessionID, msgID, req.Emoji, req.CustomEmojiID, req.Remove, true); err == nil && ok {
		if rec, rOK, rErr := b.store.GetMessage(execCtx, req.SessionID, msgID); rErr == nil && rOK {
			conv, _, _ := b.store.GetConversation(execCtx, req.SessionID)
			if hydrated := b.hydrateMessageList(execCtx, req.SessionID, conv.Title, []store.MessageRecord{rec}); len(hydrated) == 1 {
				updatedMsg = hydrated[0]
			}
		}
		b.emitEvent(execCtx, func() (model.Event, error) {
			return morningchannel.MessageUpdated(updatedMsg)
		})
	}
	return call.JSON(map[string]any{"ok": true})
}

func applyOptimisticMessageReaction(
	ctx context.Context,
	st *store.Store,
	sessionID string,
	msgID int64,
	emoji, customEmojiID string,
	remove bool,
	singleSlot bool,
) (model.Message, bool, error) {
	var (
		out   model.Message
		found bool
	)
	err := st.WithTx(ctx, func(txCtx context.Context) error {
		rec, ok, gErr := st.GetMessage(txCtx, sessionID, msgID)
		if gErr != nil || !ok {
			return gErr
		}
		var env contract.MessagePayloadEnvelope
		if rec.PayloadJSON != "" {
			_ = json.Unmarshal([]byte(rec.PayloadJSON), &env)
		}
		if env.Telegram == nil {
			env.Telegram = &contract.MessagePayload{}
		}
		env.Telegram.Reactions = applyOptimisticReactions(env.Telegram.Reactions, emoji, customEmojiID, remove, singleSlot)
		raw, mErr := json.Marshal(env)
		if mErr != nil {
			return mErr
		}
		if _, uErr := st.UpdateMessagePayload(txCtx, sessionID, msgID, string(raw)); uErr != nil {
			return uErr
		}
		rec.PayloadJSON = string(raw)
		conv, _, _ := st.GetConversation(txCtx, sessionID)
		out = mapper.RecordToModelMessage(rec, conv.Title)
		found = true
		return nil
	})
	if err != nil || !found {
		return model.Message{}, false, err
	}
	return out, true, nil
}

func applyOptimisticReactions(prev []contract.MessageReaction, emoji, customEmojiID string, remove, singleSlot bool) []contract.MessageReaction {
	list := make([]contract.MessageReaction, len(prev))
	copy(list, prev)
	targetKey := reactionKey(emoji, customEmojiID)

	dropAt := func(idx int) {
		list = append(list[:idx], list[idx+1:]...)
	}

	if remove {
		if targetKey == "" {
			for i := len(list) - 1; i >= 0; i-- {
				if !list[i].Chosen {
					continue
				}
				list[i].Chosen = false
				list[i].Count--
				if list[i].Count <= 0 {
					dropAt(i)
				}
			}
			return list
		}
		for i := range list {
			if reactionKey(list[i].Emoji, list[i].CustomEmojiID) == targetKey {
				if list[i].Chosen {
					list[i].Chosen = false
					list[i].Count--
					if list[i].Count <= 0 {
						dropAt(i)
					}
				}
				break
			}
		}
		return list
	}

	if targetKey == "" {
		return list
	}
	for i := range list {
		if reactionKey(list[i].Emoji, list[i].CustomEmojiID) == targetKey && list[i].Chosen {
			return list
		}
	}
	if singleSlot {
		for i := len(list) - 1; i >= 0; i-- {
			if !list[i].Chosen {
				continue
			}
			list[i].Chosen = false
			list[i].Count--
			if list[i].Count <= 0 {
				dropAt(i)
			}
		}
	}
	for i := range list {
		if reactionKey(list[i].Emoji, list[i].CustomEmojiID) == targetKey {
			list[i].Chosen = true
			list[i].Count++
			return list
		}
	}
	return append(list, contract.MessageReaction{
		Emoji:         emoji,
		CustomEmojiID: customEmojiID,
		Count:         1,
		Chosen:        true,
	})
}

func (b *BotService) handleTopicList(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID string `json:"sessionID"`
		Refresh   bool   `json:"refresh,omitempty"`
		Limit     int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid topic.list arguments.")
	}
	if _, ok, err := b.store.GetConversation(ctx, req.SessionID); err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to read conversation.")
	} else if !ok {
		return errors.ErrNotFound.New("Session not found.")
	}

	topics, err := b.store.ListTopics(ctx, req.SessionID, req.Limit)
	if err != nil {
		return errors.ErrInternal.Wrap(err, "Failed to list topics.")
	}

	type topicItem struct {
		SubsessionID     string `json:"subsessionID"`
		AnchorMessageID  string `json:"anchorMessageID"`
		Title            string `json:"title"`
		IconColor        int    `json:"iconColor"`
		IconEmojiID      int64  `json:"iconEmojiID"`
		Closed           bool   `json:"closed"`
		Pinned           bool   `json:"pinned"`
		Hidden           bool   `json:"hidden"`
		UnreadCount      int    `json:"unreadCount"`
		ReadInboxMaxID   int64  `json:"readInboxMaxID,omitempty"`
		ReplyCount       int    `json:"replyCount"`
		LastReplyTime    string `json:"lastReplyTime,omitempty"`
		LastReplyPreview string `json:"lastReplyPreview"`
	}

	items := make([]topicItem, 0, len(topics))
	for _, t := range topics {
		lastTime := ""
		if t.LastReplyTimeMS > 0 {
			lastTime = time.UnixMilli(t.LastReplyTimeMS).UTC().Format(time.RFC3339)
		}
		items = append(items, topicItem{
			SubsessionID:     store.ExternalTopicSubsessionID(t.SubsessionID),
			AnchorMessageID:  strconv.FormatInt(t.AnchorMsgID, 10),
			Title:            t.Title,
			IconColor:        t.IconColor,
			IconEmojiID:      t.IconEmojiID,
			Closed:           t.Closed,
			Pinned:           t.Pinned,
			Hidden:           t.Hidden,
			UnreadCount:      t.UnreadCount,
			ReadInboxMaxID:   t.ReadInboxMaxID,
			ReplyCount:       t.ReplyCount,
			LastReplyTime:    lastTime,
			LastReplyPreview: mapper.SanitizeLegacyServiceEventText(t.LastReplyPreview),
		})
	}
	return call.JSON(map[string]any{"items": items})
}

// failBotCall writes a structured failure response via Call.Fail (supporting both JSON and SSE streaming),
// preserving partial SendResult (M9) and structured retryAfterSeconds on 429 flood_wait (M11).
func (b *BotService) failBotCall(call *morningchannel.Call, rawErr error, partial any) error {
	translated, retryAfter := b.translateInteractiveError(rawErr)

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
	if call.Stream {
		if _, sseErr := call.SSE(); sseErr == nil {
			_ = call.Fail(translated, data)
			return nil
		}
	}
	if failErr := call.Fail(translated, data); failErr != nil {
		return translated
	}
	return nil
}

func (b *BotService) translateInteractiveError(err error) (error, int) {
	if err == nil {
		return nil, 0
	}
	kind := botapi.KindOf(err)
	switch kind {
	case botapi.ErrKindAuthExpired:
		b.setState(contract.ConnectionStateAuthExpired, err.Error(), time.Time{})
		return morningchannel.WithErrorMeta(
			morningchannel.ActionRequired("Bot token is invalid or revoked."),
			contract.ConnectionStateAuthExpired,
			"Update the bot token in Telegram settings.",
		), 0
	case botapi.ErrKindWebhookConflict:
		b.setState(contract.ConnectionStateWebhookConflict, err.Error(), time.Time{})
		return morningchannel.WithErrorMeta(
			morningchannel.ActionRequired("External webhook conflicts with Bot API polling."),
			contract.ConnectionStateWebhookConflict,
			"Remove the webhook before retrying.",
		), 0
	case botapi.ErrKindFloodWait:
		// M11: Interactive 429 returns common.unavailable (503) with structured retryAfterSeconds.
		ra := botapi.RetryAfterOf(err)
		if time.Duration(ra)*time.Second > b.backgroundFloodWaitThreshold {
			b.setState(contract.ConnectionStateFloodWait, err.Error(), b.now().Add(time.Duration(ra)*time.Second))
		}
		return morningchannel.WithErrorMeta(
			errors.ErrUnavailable.Newf("Telegram rate limited; retry after %ds.", ra),
			contract.ConnectionStateFloodWait,
			fmt.Sprintf("Wait %d seconds before retrying.", ra),
		), ra
	case botapi.ErrKindTooLarge, botapi.ErrKindInvalidArgument, botapi.ErrKindBadRequest:
		return errors.ErrInvalidArgument.New(err.Error()), 0
	case botapi.ErrKindForbidden:
		return errors.ErrPermissionDenied.New(err.Error()), 0
	case botapi.ErrKindNotFound:
		return errors.ErrNotFound.New(err.Error()), 0
	default:
		var ae *botapi.APIError
		if stderrors.As(err, &ae) {
			return errors.ErrUpstream.New(ae.Error()), 0
		}
		return err, 0
	}
}

func chooseBotMediaKind(mediaType, mimeType string) string {
	switch strings.ToLower(mediaType) {
	case model.MediaTypeImage:
		return "photo"
	case model.MediaTypeVideo:
		return "video"
	case model.MediaTypeVoice:
		return "voice"
	}
	mt := strings.ToLower(mimeType)
	switch {
	case strings.HasPrefix(mt, "image/") && !strings.Contains(mt, "gif") && !strings.Contains(mt, "webp"):
		return "photo"
	case strings.HasPrefix(mt, "video/"):
		return "video"
	case strings.HasPrefix(mt, "audio/ogg"):
		return "voice"
	case strings.HasPrefix(mt, "audio/"):
		return "audio"
	default:
		return "document"
	}
}

func reactionKey(emoji, customID string) string {
	if customID != "" {
		return "custom:" + customID
	}
	return "emoji:" + emoji
}

func formatBotDisplayName(u *botapi.User, fallback string) string {
	if u == nil {
		return fallback
	}
	name := u.DisplayName()
	if u.Username != "" && !strings.Contains(name, "@"+u.Username) {
		if name != "" {
			return fmt.Sprintf("%s (@%s)", name, u.Username)
		}
		return "@" + u.Username
	}
	if name != "" {
		return name
	}
	return fallback
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
