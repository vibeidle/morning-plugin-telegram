package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	morningchannel "github.com/vibeidle/morning/pkg/channel"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/telegramui"
)

type accountRuntime struct {
	accountID string
	entry     config.AccountEntry
	lock      *config.FileLock
	store     *store.Store
	media     *media.Manager
	botClient *botapi.Client
	botSvc    *tgchannel.BotService
	userSvc   *tgchannel.UserService
	cancel    context.CancelFunc
	done      chan struct{}
}

type failedAccountState struct {
	state  string
	detail string
}

// AccountSupervisor manages concurrent Bot (and future User) account runtimes inside the daemon.
type userRestartHandle struct {
	cancel context.CancelFunc
}

type AccountSupervisor struct {
	opts          config.Options
	layout        config.Layout
	logger        zerolog.Logger
	uiProvider    tgchannel.UIProvider
	botAPIBaseURL string // package-internal Go test override only (P5 / M16)

	baseCtx context.Context

	mu           sync.Mutex
	runtimes     map[string]*accountRuntime
	failedStates map[string]failedAccountState
	restarts     map[string]*userRestartHandle
}

func (s *AccountSupervisor) resolveBotBaseURL() string {
	if s.botAPIBaseURL != "" {
		return s.botAPIBaseURL
	}
	return botAPIBaseURLOverride()
}

// NewAccountSupervisor creates an AccountSupervisor rooted at opts.DataDir.
func NewAccountSupervisor(ctx context.Context, opts config.Options, logger zerolog.Logger, uiProvider tgchannel.UIProvider) *AccountSupervisor {
	if ctx == nil {
		ctx = context.Background()
	}
	if uiProvider == nil {
		uiProvider = telegramui.NewProvider()
	}
	return &AccountSupervisor{
		opts:         opts,
		layout:       config.NewLayout(opts.DataDir),
		logger:       logger,
		uiProvider:   uiProvider,
		baseCtx:      ctx,
		runtimes:     make(map[string]*accountRuntime),
		failedStates: make(map[string]failedAccountState),
		restarts:     make(map[string]*userRestartHandle),
	}
}

// StartEnabled starts all enabled accounts found in accounts.json.
func (s *AccountSupervisor) StartEnabled() {
	accs, err := s.layout.LoadAccounts()
	if err != nil {
		s.logger.Error().Err(err).Msg("load accounts.json failed")
		return
	}
	for _, entry := range accs.Accounts {
		if !entry.Enabled {
			continue
		}
		if entry.AccountType != contract.AccountTypeBot && entry.AccountType != contract.AccountTypeUser {
			s.logger.Warn().Str("account_id", entry.ID).Str("account_type", entry.AccountType).Msg("skipping unsupported account type")
			continue
		}
		if err := s.StartAccount(entry.ID); err != nil {
			s.logger.Error().Err(err).Str("account_id", entry.ID).Msg("start enabled account failed")
		}
	}
}

// StopAll gracefully stops all running account runtimes and releases their locks.
func (s *AccountSupervisor) StopAll() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.runtimes))
	for id := range s.runtimes {
		ids = append(ids, id)
	}
	s.mu.Unlock()

	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(accID string) {
			defer wg.Done()
			_ = s.StopAccount(accID)
		}(id)
	}
	wg.Wait()
}

// IsRunning reports whether accountID currently has an active runtime.
func (s *AccountSupervisor) IsRunning(accountID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.runtimes[accountID]
	return ok
}

// StartAccount starts a single Bot account runtime (idempotent if already running).
func (s *AccountSupervisor) StartAccount(accountID string) error {
	s.mu.Lock()
	if _, exists := s.runtimes[accountID]; exists {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	accs, err := s.layout.LoadAccounts()
	if err != nil {
		return err
	}
	var entry config.AccountEntry
	found := false
	for _, a := range accs.Accounts {
		if a.ID == accountID {
			entry = a
			found = true
			break
		}
	}
	if !found {
		return &config.Error{
			Code:    "account_not_found",
			Message: fmt.Sprintf("account %s does not exist", accountID),
		}
	}
	if entry.AccountType == contract.AccountTypeUser {
		return s.startUserAccount(accountID, entry, accs)
	}
	if entry.AccountType != contract.AccountTypeBot {
		return &config.Error{
			Code:    "not_implemented",
			Message: fmt.Sprintf("account type %q is not supported in this build", entry.AccountType),
		}
	}

	creds, err := s.layout.LoadCredentials(accountID)
	if err != nil {
		return &config.Error{
			Code:    "credentials_missing",
			Message: fmt.Sprintf("load credentials for %s failed", accountID),
			Err:     err,
		}
	}
	if strings.TrimSpace(creds.BotToken) == "" {
		return &config.Error{
			Code:    "credentials_missing",
			Message: fmt.Sprintf("bot token missing for %s", accountID),
		}
	}

	accLock, err := s.layout.AcquireAccountLock(accountID)
	if err != nil {
		return err
	}
	cleanupOnErr := func() { _ = accLock.Unlock() }

	dbPath, err := s.layout.DBPath(accountID)
	if err != nil {
		cleanupOnErr()
		return err
	}
	mediaDir, err := s.layout.MediaDir(accountID)
	if err != nil {
		cleanupOnErr()
		return err
	}
	stateDir, err := s.layout.StateDir(accountID)
	if err != nil {
		cleanupOnErr()
		return err
	}

	rtCtx, cancel := context.WithCancel(s.baseCtx)
	st, err := store.Open(rtCtx, dbPath)
	if err != nil {
		cancel()
		cleanupOnErr()
		return err
	}

	clientOpts := []botapi.ClientOption{botapi.WithProxy(accs.Proxy)}
	if baseURL := s.resolveBotBaseURL(); baseURL != "" {
		clientOpts = append(clientOpts, botapi.WithBaseURL(baseURL))
	}
	botClient, err := botapi.NewClient(creds.BotToken, clientOpts...)
	if err != nil {
		cancel()
		_ = st.Close()
		cleanupOnErr()
		if k := botapi.KindOf(err); k == botapi.ErrKindProxyUnsupported || k == botapi.ErrKindProxyError {
			s.mu.Lock()
			s.failedStates[accountID] = failedAccountState{
				state:  contract.ConnectionStateProxyError,
				detail: fmt.Sprintf("%s: %s", k, err.Error()),
			}
			s.mu.Unlock()
		}
		return err
	}

	mediaMgr, err := media.NewManager(media.Options{
		ServiceCtx:         rtCtx,
		Store:              st,
		MediaDir:           mediaDir,
		CleanSparseOnStart: true,
		QuotaBytes:         contract.DefaultMediaQuotaBytes,
		Fetcher:            &media.BotAPIFetcher{Client: botClient},
	})
	if err != nil {
		cancel()
		botClient.Close()
		_ = st.Close()
		cleanupOnErr()
		return err
	}

	botSvc, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
		AccountID:  entry.ID,
		BoundTGID:  entry.BoundTGID,
		Label:      entry.Label,
		MorningURL: s.opts.MorningURL,
		MorningKey: s.opts.MorningKey,
		StateDir:   stateDir,
		ProxyKind:  accs.Proxy.Mode,
		Store:      st,
		Media:      mediaMgr,
		BotClient:  botClient,
		UIProvider: s.uiProvider,
		Logger:     s.logger.With().Str("account_id", entry.ID).Logger(),
	})
	if err != nil {
		cancel()
		botClient.Close()
		_ = st.Close()
		cleanupOnErr()
		return err
	}

	rt := &accountRuntime{
		accountID: accountID,
		entry:     entry,
		lock:      accLock,
		store:     st,
		media:     mediaMgr,
		botClient: botClient,
		botSvc:    botSvc,
		cancel:    cancel,
		done:      make(chan struct{}),
	}

	s.mu.Lock()
	if _, dup := s.runtimes[accountID]; dup {
		s.mu.Unlock()
		cancel()
		botClient.Close()
		_ = st.Close()
		_ = accLock.Unlock()
		return nil
	}
	delete(s.failedStates, accountID)
	s.runtimes[accountID] = rt
	s.mu.Unlock()

	go func() {
		defer close(rt.done)
		defer func() {
			if rt.media != nil {
				rt.media.Close()
			}
			rt.botClient.Close()
			_ = rt.store.Close()
			_ = rt.lock.Unlock()
			s.mu.Lock()
			if s.runtimes[accountID] == rt {
				delete(s.runtimes, accountID)
			}
			s.mu.Unlock()
		}()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := rt.botSvc.Service().Run(rtCtx); err != nil && rtCtx.Err() == nil {
				s.logger.Warn().Err(err).Str("account_id", accountID).Msg("morning channel service exited")
			}
		}()
		go func() {
			defer wg.Done()
			if err := rt.botSvc.RunPoller(rtCtx); err != nil && rtCtx.Err() == nil {
				s.logger.Warn().Err(err).Str("account_id", accountID).Msg("bot poller exited")
			}
		}()
		wg.Wait()
	}()

	return nil
}

func (s *AccountSupervisor) startUserAccount(accountID string, entry config.AccountEntry, accs *config.AccountsFile) error {
	accLock, err := s.layout.AcquireAccountLock(accountID)
	if err != nil {
		return err
	}
	cleanupOnErr := func() { _ = accLock.Unlock() }

	dbPath, err := s.layout.DBPath(accountID)
	if err != nil {
		cleanupOnErr()
		return err
	}
	mediaDir, err := s.layout.MediaDir(accountID)
	if err != nil {
		cleanupOnErr()
		return err
	}
	stateDir, err := s.layout.StateDir(accountID)
	if err != nil {
		cleanupOnErr()
		return err
	}
	sessPath, err := s.layout.SessionFilePath(accountID)
	if err != nil {
		cleanupOnErr()
		return err
	}

	rtCtx, cancel := context.WithCancel(s.baseCtx)
	st, err := store.Open(rtCtx, dbPath)
	if err != nil {
		cancel()
		cleanupOnErr()
		return err
	}

	mediaMgr, err := media.NewManager(media.Options{
		ServiceCtx:         rtCtx,
		Store:              st,
		MediaDir:           mediaDir,
		CleanSparseOnStart: true,
		QuotaBytes:         contract.DefaultMediaQuotaBytes,
	})
	if err != nil {
		cancel()
		_ = st.Close()
		cleanupOnErr()
		return err
	}

	backend, onSyncPull := newTestdoubleUserBackend(entry.BoundTGID, st, mediaMgr)
	if backend == nil {
		appID, appHash, credErr := resolveStoredUserAPICreds(s.layout, accountID, accs)
		if credErr != nil {
			cancel()
			_ = st.Close()
			cleanupOnErr()
			return credErr
		}
		if _, statErr := os.Stat(sessPath); errors.Is(statErr, os.ErrNotExist) {
			cancel()
			_ = st.Close()
			cleanupOnErr()
			s.mu.Lock()
			s.failedStates[accountID] = failedAccountState{
				state:  contract.ConnectionStateAuthExpired,
				detail: "session.json is missing; sign in again",
			}
			s.mu.Unlock()
			return &config.Error{
				Code:    "credentials_missing",
				Message: fmt.Sprintf("session.json missing for %s", accountID),
			}
		}
		eng, engErr := mtproto.NewEngine(mtproto.EngineOptions{
			AppID:       appID,
			AppHash:     appHash,
			BoundTGID:   entry.BoundTGID,
			SessionPath: sessPath,
			Proxy:       accs.Proxy,
			Store:       st,
			Media:       mediaMgr,
			Logger:      s.logger.With().Str("account_id", entry.ID).Logger(),
		})
		if engErr != nil {
			cancel()
			_ = st.Close()
			cleanupOnErr()
			return engErr
		}
		backend = eng
	}

	userSvc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:           entry.ID,
		BoundTGID:           entry.BoundTGID,
		Label:               entry.Label,
		MorningURL:          s.opts.MorningURL,
		MorningKey:          s.opts.MorningKey,
		StateDir:            stateDir,
		ProxyKind:           accs.Proxy.Mode,
		Store:               st,
		Media:               mediaMgr,
		Backend:             backend,
		UIProvider:          s.uiProvider,
		Logger:              s.logger.With().Str("account_id", entry.ID).Logger(),
		OnSyncPullCompleted: onSyncPull,
		OnRestartRequested: func(applyErr error) {
			s.logger.Warn().Err(applyErr).Str("account_id", accountID).Msg("scheduling user runtime backoff restart after update apply/storage error (C3/M11)")
			s.scheduleUserRestart(accountID)
		},
	})
	if err != nil {
		cancel()
		_ = st.Close()
		cleanupOnErr()
		return err
	}

	rt := &accountRuntime{
		accountID: accountID,
		entry:     entry,
		lock:      accLock,
		store:     st,
		media:     mediaMgr,
		userSvc:   userSvc,
		cancel:    cancel,
		done:      make(chan struct{}),
	}

	s.mu.Lock()
	if _, dup := s.runtimes[accountID]; dup {
		s.mu.Unlock()
		cancel()
		_ = st.Close()
		_ = accLock.Unlock()
		return nil
	}
	delete(s.failedStates, accountID)
	s.runtimes[accountID] = rt
	s.mu.Unlock()

	go func() {
		defer close(rt.done)
		defer func() {
			if rt.media != nil {
				rt.media.Close()
			}
			_ = rt.store.Close()
			_ = rt.lock.Unlock()
			s.mu.Lock()
			if s.runtimes[accountID] == rt {
				delete(s.runtimes, accountID)
			}
			s.mu.Unlock()
		}()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := rt.userSvc.Service().Run(rtCtx); err != nil && rtCtx.Err() == nil {
				s.logger.Warn().Err(err).Str("account_id", accountID).Msg("morning user channel service exited")
			}
		}()
		go func() {
			defer wg.Done()
			if err := rt.userSvc.RunLoop(rtCtx); err != nil && rtCtx.Err() == nil {
				// M11: updates.Manager exited asynchronously via User.Wait -> cancel this runtime
				// and schedule backoff restart so gotd replays from last committed SQLite PTS!
				s.logger.Warn().Err(err).Str("account_id", accountID).Msg("user mtproto loop exited with error; scheduling backoff restart (M11)")
				cancel()
				s.scheduleUserRestart(accountID)
			}
		}()
		wg.Wait()
	}()

	return nil
}

// scheduleUserRestart deduplicates restart requests for accountID and retries StartAccount
// with exponential backoff (1s -> 2s -> ... -> 30s) until recovered or stopped (M11).
func (s *AccountSupervisor) scheduleUserRestart(accountID string) {
	s.mu.Lock()
	if _, active := s.restarts[accountID]; active {
		s.mu.Unlock()
		return
	}
	retryCtx, retryCancel := context.WithCancel(s.baseCtx)
	handle := &userRestartHandle{cancel: retryCancel}
	s.restarts[accountID] = handle
	s.mu.Unlock()

	go func() {
		defer func() {
			s.mu.Lock()
			if s.restarts[accountID] == handle {
				delete(s.restarts, accountID)
			}
			s.mu.Unlock()
			retryCancel()
		}()

		// Stop any stale runtime first so locks and DB handles are released cleanly.
		s.mu.Lock()
		rt, running := s.runtimes[accountID]
		s.mu.Unlock()
		if running && rt != nil {
			rt.cancel()
			<-rt.done
		}

		backoff := time.Second
		for retryCtx.Err() == nil {
			timer := time.NewTimer(backoff)
			select {
			case <-retryCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			// Check account is still enabled before restarting.
			accs, err := s.layout.LoadAccounts()
			if err != nil {
				return
			}
			enabled := false
			for _, a := range accs.Accounts {
				if a.ID == accountID && a.Enabled {
					enabled = true
					break
				}
			}
			if !enabled {
				return
			}
			if err := s.StartAccount(accountID); err == nil {
				return
			} else {
				s.logger.Warn().Err(err).Str("account_id", accountID).Dur("next_backoff", min(backoff*2, 30*time.Second)).Msg("user restart attempt failed; backing off")
			}
			backoff = min(backoff*2, 30*time.Second)
		}
	}()
}

// StopAccount stops a running account runtime and cancels any pending restart loop.
func (s *AccountSupervisor) StopAccount(accountID string) error {
	s.mu.Lock()
	delete(s.failedStates, accountID)
	if h, ok := s.restarts[accountID]; ok {
		h.cancel()
		delete(s.restarts, accountID)
	}
	rt, ok := s.runtimes[accountID]
	s.mu.Unlock()
	if !ok {
		return nil
	}
	rt.cancel()
	<-rt.done
	return nil
}

// ReconnectAccount restarts an account runtime (clearing active Bot webhook if in webhook_conflict).
func (s *AccountSupervisor) ReconnectAccount(ctx context.Context, accountID string) error {
	s.mu.Lock()
	rt, running := s.runtimes[accountID]
	var needDeleteWebhook bool
	if running && rt.botSvc != nil {
		st, _, _, _, _ := rt.botSvc.StateSnapshot()
		needDeleteWebhook = st == contract.ConnectionStateWebhookConflict
	}
	s.mu.Unlock()

	if err := s.StopAccount(accountID); err != nil {
		return err
	}

	if needDeleteWebhook {
		if creds, err := s.layout.LoadCredentials(accountID); err == nil && creds.BotToken != "" {
			if accs, err := s.layout.LoadAccounts(); err == nil {
				clientOpts := []botapi.ClientOption{botapi.WithProxy(accs.Proxy)}
				if baseURL := s.resolveBotBaseURL(); baseURL != "" {
					clientOpts = append(clientOpts, botapi.WithBaseURL(baseURL))
				}
				if c, err := botapi.NewClient(creds.BotToken, clientOpts...); err == nil {
					_ = c.DeleteWebhook(ctx, false)
					c.Close()
				}
			}
		}
	}

	return s.StartAccount(accountID)
}

// ReloadProxy hot-reloads proxy settings on all Bot account runtimes.
// M15: If proxyCfg is incompatible with Bot HTTPS (e.g. mtproxy), immediately stops active Bot
// runtimes instead of keeping the old direct line alive and marks them proxy_error.
func (s *AccountSupervisor) ReloadProxy(proxyCfg config.ProxyConfig) {
	s.mu.Lock()
	rts := make([]*accountRuntime, 0, len(s.runtimes))
	for _, rt := range s.runtimes {
		rts = append(rts, rt)
	}
	prevFailed := make([]string, 0, len(s.failedStates))
	for id, fs := range s.failedStates {
		if fs.state == contract.ConnectionStateProxyError {
			prevFailed = append(prevFailed, id)
		}
	}
	s.mu.Unlock()

	for _, rt := range rts {
		if rt.entry.AccountType == contract.AccountTypeUser {
			// Restart user MTProto runtime so the new dcs.Resolver takes effect cleanly.
			if rt.userSvc != nil {
				rt.userSvc.SetProxyKind(proxyCfg.Mode)
			}
			_ = s.StopAccount(rt.accountID)
			if err := s.StartAccount(rt.accountID); err != nil {
				s.mu.Lock()
				s.failedStates[rt.accountID] = failedAccountState{
					state:  contract.ConnectionStateProxyError,
					detail: err.Error(),
				}
				s.mu.Unlock()
			}
			continue
		}
		creds, err := s.layout.LoadCredentials(rt.accountID)
		if err != nil || creds.BotToken == "" {
			continue
		}
		clientOpts := []botapi.ClientOption{botapi.WithProxy(proxyCfg)}
		if baseURL := s.resolveBotBaseURL(); baseURL != "" {
			clientOpts = append(clientOpts, botapi.WithBaseURL(baseURL))
		}
		newClient, err := botapi.NewClient(creds.BotToken, clientOpts...)
		if err != nil {
			s.logger.Warn().Err(err).Str("account_id", rt.accountID).Msg("proxy incompatible with Bot HTTPS; stopping runtime and marking proxy_error")
			_ = s.StopAccount(rt.accountID)
			k := botapi.KindOf(err)
			if k == "" {
				k = botapi.ErrKindProxyError
			}
			s.mu.Lock()
			s.failedStates[rt.accountID] = failedAccountState{
				state:  contract.ConnectionStateProxyError,
				detail: fmt.Sprintf("%s: %s", k, err.Error()),
			}
			s.mu.Unlock()
			continue
		}
		rt.botSvc.SetClient(newClient, proxyCfg.Mode)
	}

	// If proxy is now valid for Bot HTTPS, recover enabled accounts previously parked in proxy_error.
	if proxyCfg.Mode != contract.ProxyModeMTProxy && len(prevFailed) > 0 {
		accs, err := s.layout.LoadAccounts()
		if err != nil {
			return
		}
		enabledSet := make(map[string]bool, len(accs.Accounts))
		for _, a := range accs.Accounts {
			if a.Enabled && a.AccountType == contract.AccountTypeBot {
				enabledSet[a.ID] = true
			}
		}
		for _, id := range prevFailed {
			if enabledSet[id] {
				_ = s.StartAccount(id)
			}
		}
	}
}

// SyncAccount triggers directory or conversation history sync for a running User account (`ctl sync`).
func (s *AccountSupervisor) SyncAccount(ctx context.Context, accountID, sessionID string, maxPages int) (tgchannel.SyncConversationResult, error) {
	s.mu.Lock()
	rt, running := s.runtimes[accountID]
	s.mu.Unlock()
	if !running {
		return tgchannel.SyncConversationResult{}, &config.Error{
			Code:    "account_not_running",
			Message: fmt.Sprintf("account %s is not running", accountID),
			Hint:    "start the account before running `ctl sync`",
		}
	}
	if rt.userSvc == nil {
		return tgchannel.SyncConversationResult{}, &config.Error{
			Code:    "not_supported",
			Message: fmt.Sprintf("history sync is only supported for user MTProto accounts (got %s)", rt.entry.AccountType),
		}
	}
	return rt.userSvc.SyncConversation(ctx, sessionID, "", maxPages, true)
}

// CleanAccountMedia runs media cache cleaning on an account (using active runtime if running, else offline).
// M13: For temp_files when no in-process runtime owns accountID, acquires non-blocking account.lock first
// and skips accounts locked by an external process (e.g. standalone `serve --account`).
func (s *AccountSupervisor) CleanAccountMedia(ctx context.Context, accountID, target string, olderThanDays int) (media.CleanStats, error) {
	s.mu.Lock()
	rt, running := s.runtimes[accountID]
	s.mu.Unlock()

	if running {
		return rt.media.Clean(ctx, target, olderThanDays)
	}

	if target == "temp_files" {
		accLock, lockErr := s.layout.AcquireAccountLock(accountID)
		if lockErr != nil {
			if config.CodeOf(lockErr) == config.ErrCodeLockHeld {
				return media.CleanStats{}, nil
			}
			return media.CleanStats{}, lockErr
		}
		defer func() { _ = accLock.Unlock() }()
	}

	dbPath, err := s.layout.DBPath(accountID)
	if err != nil {
		return media.CleanStats{}, err
	}
	mediaDir, err := s.layout.MediaDir(accountID)
	if err != nil {
		return media.CleanStats{}, err
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return media.CleanStats{}, err
	}
	defer func() { _ = st.Close() }()

	mgr, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   mediaDir,
	})
	if err != nil {
		return media.CleanStats{}, err
	}
	defer mgr.Close()
	return mgr.Clean(ctx, target, olderThanDays)
}

// Summaries builds AccountSummary entries for all configured accounts, plus whether any is connected to morning.
func (s *AccountSupervisor) Summaries(ctx context.Context) ([]contract.AccountSummary, bool, error) {
	accs, err := s.layout.LoadAccounts()
	if err != nil {
		return nil, false, err
	}

	s.mu.Lock()
	runningMap := make(map[string]*accountRuntime, len(s.runtimes))
	for k, v := range s.runtimes {
		runningMap[k] = v
	}
	failedMap := make(map[string]failedAccountState, len(s.failedStates))
	for k, v := range s.failedStates {
		failedMap[k] = v
	}
	s.mu.Unlock()

	out := make([]contract.AccountSummary, 0, len(accs.Accounts))
	morningConnected := false

	for _, entry := range accs.Accounts {
		summary := contract.AccountSummary{
			ID:              entry.ID,
			AccountType:     entry.AccountType,
			Engine:          entry.Engine,
			DisplayName:     entry.Label,
			ConnectionState: contract.ConnectionStateStopped,
			Enabled:         entry.Enabled,
			MediaQuotaBytes: contract.DefaultMediaQuotaBytes,
		}
		if summary.DisplayName == "" {
			summary.DisplayName = entry.ID
		}

		if rt, ok := runningMap[entry.ID]; ok {
			if rt.botSvc != nil {
				state, detail, floodUntil, username, displayName := rt.botSvc.StateSnapshot()
				summary.ConnectionState = state
				summary.StateDetail = detail
				if !floodUntil.IsZero() && state == contract.ConnectionStateFloodWait {
					summary.FloodWaitUntil = floodUntil.UTC().Format(time.RFC3339)
				}
				summary.Username = username
				if displayName != "" {
					summary.DisplayName = displayName
				}
				if chID := rt.botSvc.Service().ChannelID(); chID != "" {
					summary.ChannelID = chID
				}
				if rt.botSvc.Service().State().Phase == morningchannel.PhaseOnline {
					morningConnected = true
				}
			} else if rt.userSvc != nil {
				state, detail, floodUntil, username, phoneMasked, dcID, displayName := rt.userSvc.StateSnapshot()
				summary.ConnectionState = state
				summary.StateDetail = detail
				if !floodUntil.IsZero() && state == contract.ConnectionStateFloodWait {
					summary.FloodWaitUntil = floodUntil.UTC().Format(time.RFC3339)
				}
				summary.Username = username
				summary.PhoneMasked = phoneMasked
				summary.DCID = dcID
				if displayName != "" {
					summary.DisplayName = displayName
				}
				if chID := rt.userSvc.Service().ChannelID(); chID != "" {
					summary.ChannelID = chID
				}
				if rt.userSvc.Service().State().Phase == morningchannel.PhaseOnline {
					morningConnected = true
				}
			}
			if stats, statErr := rt.store.Stats(ctx); statErr == nil {
				summary.SessionCount = stats.SessionCount
				summary.MessageCount = stats.MessageCount
				summary.MediaCacheBytes = stats.MediaCacheBytes
			}
		} else {
			hydrateStoppedAccountSummary(ctx, s.layout, &summary)
			if fs, ok := failedMap[entry.ID]; ok {
				summary.ConnectionState = fs.state
				summary.StateDetail = fs.detail
			}
		}

		out = append(out, summary)
	}
	return out, morningConnected, nil
}

func hydrateStoppedAccountSummary(ctx context.Context, layout config.Layout, summary *contract.AccountSummary) {
	dbPath, err := layout.DBPath(summary.ID)
	if err != nil {
		return
	}
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return
	}
	defer func() { _ = st.Close() }()

	if meta, ok, err := st.GetAccountMeta(ctx); err == nil && ok {
		summary.Username = meta.Username
		summary.PhoneMasked = meta.PhoneMasked
		name := strings.TrimSpace(meta.FirstName + " " + meta.LastName)
		if name != "" && meta.Username != "" {
			summary.DisplayName = fmt.Sprintf("%s (@%s)", name, meta.Username)
		} else if name != "" {
			summary.DisplayName = name
		} else if meta.Username != "" {
			summary.DisplayName = "@" + meta.Username
		}
	}
	if stats, err := st.Stats(ctx); err == nil {
		summary.SessionCount = stats.SessionCount
		summary.MessageCount = stats.MessageCount
		summary.MediaCacheBytes = stats.MediaCacheBytes
	}
}

// RunServe runs a single Bot or User account worker in the foreground (`telegram-engine serve --account <id>`).
func RunServe(ctx context.Context, opts config.Options, accountID string, logger zerolog.Logger, uiProvider tgchannel.UIProvider) error {
	if uiProvider == nil {
		uiProvider = telegramui.NewProvider()
	}
	accountType, boundTGID, _, err := config.ParseAccountID(accountID)
	if err != nil {
		return err
	}
	if accountType == contract.AccountTypeUser {
		return runServeUser(ctx, opts, accountID, boundTGID, logger, uiProvider)
	}
	if accountType != contract.AccountTypeBot {
		return &config.Error{
			Code:    "not_implemented",
			Message: fmt.Sprintf("single-account serve for %q is not implemented", accountID),
		}
	}

	layout := config.NewLayout(opts.DataDir)
	accs, err := layout.LoadAccounts()
	if err != nil {
		return err
	}

	var label string
	found := false
	for _, a := range accs.Accounts {
		if a.ID == accountID {
			label = a.Label
			found = true
			break
		}
	}

	creds, credErr := layout.LoadCredentials(accountID)
	if credErr != nil {
		if !found {
			return &config.Error{
				Code:    "account_not_found",
				Message: fmt.Sprintf("account %s not found in %s", accountID, layout.DataDir),
			}
		}
		return &config.Error{
			Code:    "credentials_missing",
			Message: fmt.Sprintf("credentials missing for %s", accountID),
			Err:     credErr,
		}
	}
	if strings.TrimSpace(creds.BotToken) == "" {
		return &config.Error{
			Code:    "credentials_missing",
			Message: fmt.Sprintf("bot token missing for %s", accountID),
		}
	}

	accLock, err := layout.AcquireAccountLock(accountID)
	if err != nil {
		return err
	}
	defer func() { _ = accLock.Unlock() }()

	dbPath, err := layout.DBPath(accountID)
	if err != nil {
		return err
	}
	mediaDir, err := layout.MediaDir(accountID)
	if err != nil {
		return err
	}
	stateDir, err := layout.StateDir(accountID)
	if err != nil {
		return err
	}

	runCtx, stopSignals := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()
	runCtx, cancel := context.WithCancel(runCtx)
	defer cancel()

	st, err := store.Open(runCtx, dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	clientOpts := []botapi.ClientOption{botapi.WithProxy(accs.Proxy)}
	if baseURL := botAPIBaseURLOverride(); baseURL != "" {
		clientOpts = append(clientOpts, botapi.WithBaseURL(baseURL))
	}
	botClient, err := botapi.NewClient(creds.BotToken, clientOpts...)
	if err != nil {
		return err
	}
	defer botClient.Close()

	mediaMgr, err := media.NewManager(media.Options{
		ServiceCtx:         runCtx,
		Store:              st,
		MediaDir:           mediaDir,
		CleanSparseOnStart: true,
		QuotaBytes:         contract.DefaultMediaQuotaBytes,
		Fetcher:            &media.BotAPIFetcher{Client: botClient},
	})
	if err != nil {
		return err
	}
	defer mediaMgr.Close()

	botSvc, err := tgchannel.NewBotService(tgchannel.BotServiceOptions{
		AccountID:                    accountID,
		BoundTGID:                    boundTGID,
		Label:                        label,
		MorningURL:                   opts.MorningURL,
		MorningKey:                   opts.MorningKey,
		StateDir:                     stateDir,
		ProxyKind:                    accs.Proxy.Mode,
		Store:                        st,
		Media:                        mediaMgr,
		BotClient:                    botClient,
		UIProvider:                   uiProvider,
		Logger:                       logger.With().Str("account_id", accountID).Logger(),
		WaitInitialPollOnSessionList: true,
	})
	if err != nil {
		return err
	}

	// M6: Run read-only Bootstrap (getMe/getMyCommands/getWebhookInfo) before opening the tunnel,
	// NEVER pre-drain getUpdates before PhaseOnline so startup message.created events are never dropped!
	bootCtx, cancelBoot := context.WithTimeout(runCtx, 5*time.Second)
	_ = botSvc.Bootstrap(bootCtx)
	cancelBoot()

	errCh := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = botSvc.RunPoller(runCtx)
	}()

	go func() {
		errCh <- botSvc.Service().Run(runCtx)
	}()

	var runErr error
	select {
	case runErr = <-errCh:
		cancel()
	case <-runCtx.Done():
		runErr = <-errCh
	}
	wg.Wait()
	return runErr
}

func runServeUser(ctx context.Context, opts config.Options, accountID string, boundTGID int64, logger zerolog.Logger, uiProvider tgchannel.UIProvider) error {
	layout := config.NewLayout(opts.DataDir)
	accs, err := layout.LoadAccounts()
	if err != nil {
		return err
	}
	var label string
	for _, a := range accs.Accounts {
		if a.ID == accountID {
			label = a.Label
			break
		}
	}

	if _, err := layout.EnsureAccountDirs(accountID); err != nil {
		return err
	}
	accLock, err := layout.AcquireAccountLock(accountID)
	if err != nil {
		return err
	}
	defer func() { _ = accLock.Unlock() }()

	dbPath, err := layout.DBPath(accountID)
	if err != nil {
		return err
	}
	mediaDir, err := layout.MediaDir(accountID)
	if err != nil {
		return err
	}
	stateDir, err := layout.StateDir(accountID)
	if err != nil {
		return err
	}
	sessPath, err := layout.SessionFilePath(accountID)
	if err != nil {
		return err
	}

	runCtx, stopSignals := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()
	runCtx, cancel := context.WithCancel(runCtx)
	defer cancel()

	st, err := store.Open(runCtx, dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	mediaMgr, err := media.NewManager(media.Options{
		ServiceCtx:         runCtx,
		Store:              st,
		MediaDir:           mediaDir,
		CleanSparseOnStart: true,
		QuotaBytes:         contract.DefaultMediaQuotaBytes,
	})
	if err != nil {
		return err
	}
	defer mediaMgr.Close()

	// M11: Run user account loop with automatic backoff restart if updates.Manager exits via User.Wait
	// OR LateUpdateHook triggers OnRestartRequested on storage/apply failure, replaying from last committed SQLite PTS.
	return runUserServeBackoffLoop(runCtx, time.Second, 30*time.Second, func(attemptCtx context.Context, requestRestart func(error)) error {
		backend, onSyncPull, bErr := buildServeUserBackend(layout, accs, accountID, boundTGID, sessPath, st, mediaMgr, logger)
		if bErr != nil {
			return &fatalServeError{err: bErr}
		}

		userSvc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
			AccountID:           accountID,
			BoundTGID:           boundTGID,
			Label:               label,
			MorningURL:          opts.MorningURL,
			MorningKey:          opts.MorningKey,
			StateDir:            stateDir,
			ProxyKind:           accs.Proxy.Mode,
			Store:               st,
			Media:               mediaMgr,
			Backend:             backend,
			UIProvider:          uiProvider,
			Logger:              logger.With().Str("account_id", accountID).Logger(),
			OnSyncPullCompleted: onSyncPull,
			OnRestartRequested: func(applyErr error) {
				logger.Warn().Err(applyErr).Str("account_id", accountID).Msg("standalone user serve restarting after apply error (M11)")
				requestRestart(applyErr)
			},
		})
		if err != nil {
			return &fatalServeError{err: err}
		}

		bootCtx, cancelBoot := context.WithTimeout(attemptCtx, 15*time.Second)
		if bootErr := userSvc.Bootstrap(bootCtx); bootErr != nil {
			logger.Warn().Err(bootErr).Str("account_id", accountID).Msg("user bootstrap returned warning")
		}
		cancelBoot()

		loopErrCh := make(chan error, 1)
		svcErrCh := make(chan error, 1)
		go func() {
			loopErrCh <- userSvc.RunLoop(attemptCtx)
		}()
		go func() {
			svcErrCh <- userSvc.Service().Run(attemptCtx)
		}()

		var (
			svcErr  error
			loopErr error
		)
		select {
		case svcErr = <-svcErrCh:
			requestRestart(nil) // stop sibling loop if not already canceled
			loopErr = <-loopErrCh
		case loopErr = <-loopErrCh:
			if loopErr != nil && attemptCtx.Err() == nil {
				requestRestart(loopErr)
			} else {
				requestRestart(nil)
			}
			svcErr = <-svcErrCh
		case <-attemptCtx.Done():
			svcErr = <-svcErrCh
			loopErr = <-loopErrCh
		}
		if loopErr != nil {
			return loopErr
		}
		return svcErr
	}, logger, accountID)
}

type fatalServeError struct {
	err error
}

func (e *fatalServeError) Error() string { return e.err.Error() }
func (e *fatalServeError) Unwrap() error { return e.err }

func buildServeUserBackend(
	layout config.Layout,
	accs *config.AccountsFile,
	accountID string,
	boundTGID int64,
	sessPath string,
	st *store.Store,
	mediaMgr *media.Manager,
	logger zerolog.Logger,
) (mtproto.UserBackend, func(int), error) {
	if b, cb := newTestdoubleUserBackend(boundTGID, st, mediaMgr); b != nil {
		return b, cb, nil
	}
	appID, appHash, credErr := resolveStoredUserAPICreds(layout, accountID, accs)
	if credErr != nil {
		return nil, nil, credErr
	}
	if _, statErr := os.Stat(sessPath); errors.Is(statErr, os.ErrNotExist) {
		return nil, nil, &config.Error{
			Code:    "credentials_missing",
			Message: fmt.Sprintf("session.json missing for %s", accountID),
		}
	}
	eng, engErr := mtproto.NewEngine(mtproto.EngineOptions{
		AppID:       appID,
		AppHash:     appHash,
		BoundTGID:   boundTGID,
		SessionPath: sessPath,
		Proxy:       accs.Proxy,
		Store:       st,
		Media:       mediaMgr,
		Logger:      logger.With().Str("account_id", accountID).Logger(),
	})
	if engErr != nil {
		return nil, nil, engErr
	}
	return eng, nil, nil
}

// resolveStoredUserAPICreds returns the effective MTProto API ID/Hash for a stored User account,
// preferring explicit per-account credentials and falling back to build-time XOR credentials (S7)
// and legacy accounts.json defaults.
func resolveStoredUserAPICreds(layout config.Layout, accountID string, accs *config.AccountsFile) (int, string, error) {
	creds, credErr := layout.LoadCredentials(accountID)
	if credErr != nil && !errors.Is(credErr, os.ErrNotExist) {
		return 0, "", &config.Error{
			Code:    "credentials_missing",
			Message: fmt.Sprintf("MTProto API credentials missing for %s", accountID),
			Err:     credErr,
		}
	}
	var appID int
	var appHash string
	if credErr == nil && creds != nil {
		appID = creds.APIID
		appHash = strings.TrimSpace(creds.APIHash)
	}
	if appID <= 0 || appHash == "" {
		if bID, bHash, ok := config.BuiltinAPICredentials(); ok {
			if appID <= 0 {
				appID = bID
			}
			if appHash == "" {
				appHash = bHash
			}
		}
	}
	if (appID <= 0 || appHash == "") && accs != nil {
		if appID <= 0 {
			appID = accs.DefaultAPIID
		}
		if appHash == "" {
			appHash = strings.TrimSpace(accs.DefaultAPIHash)
		}
	}
	if appID <= 0 || appHash == "" {
		return 0, "", &config.Error{
			Code:    "credentials_missing",
			Message: fmt.Sprintf("MTProto API credentials missing for %s", accountID),
			Err:     credErr,
		}
	}
	return appID, appHash, nil
}

// runUserServeBackoffLoop executes runAttempt repeatedly with exponential backoff whenever
// requestRestart(nonNilErr) is triggered (e.g. LateUpdateHook C3 apply error) or runAttempt
// returns a non-fatal error while outer ctx is still active (M11). Only fatal setup errors
// or outer ctx cancellation terminate the loop.
func runUserServeBackoffLoop(
	ctx context.Context,
	initialBackoff time.Duration,
	maxBackoff time.Duration,
	runAttempt func(attemptCtx context.Context, requestRestart func(error)) error,
	logger zerolog.Logger,
	accountID string,
) error {
	if initialBackoff <= 0 {
		initialBackoff = time.Second
	}
	if maxBackoff < initialBackoff {
		maxBackoff = initialBackoff
	}
	backoff := initialBackoff
	for {
		attemptCtx, attemptCancel := context.WithCancel(ctx)
		var restartRequested atomic.Bool
		requestRestart := func(reason error) {
			if reason != nil {
				restartRequested.Store(true)
			}
			attemptCancel()
		}

		attemptErr := runAttempt(attemptCtx, requestRestart)
		attemptCancel()

		var fatal *fatalServeError
		if errors.As(attemptErr, &fatal) {
			return fatal.err
		}
		if ctx.Err() != nil {
			return nil
		}
		if !restartRequested.Load() && attemptErr == nil {
			return nil
		}

		logger.Warn().Err(attemptErr).Str("account_id", accountID).Dur("retry_in", backoff).Msg("standalone user serve restarting with backoff (M11)")
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}
