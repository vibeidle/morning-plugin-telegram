package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/version"
)

// BotVerifyRequest is the stdin/HTTP body for verify-bot.
type BotVerifyRequest struct {
	BotToken string `json:"botToken"`
}

// BotInfoResponse describes a verified Telegram bot.
type BotInfoResponse struct {
	ID                      int64  `json:"id"`
	Username                string `json:"username,omitempty"`
	FirstName               string `json:"firstName"`
	CanJoinGroups           bool   `json:"canJoinGroups"`
	CanReadAllGroupMessages bool   `json:"canReadAllGroupMessages"`
}

// BotVerifyResponse is the response for POST /v1/auth/bot/verify.
type BotVerifyResponse struct {
	OK  bool            `json:"ok"`
	Bot BotInfoResponse `json:"bot"`
}

// BotAddRequest is the stdin/HTTP body for add-bot.
type BotAddRequest struct {
	BotToken string `json:"botToken"`
	Label    string `json:"label,omitempty"`
}

// AccountActionResponse is the response for add-bot and start/stop/reconnect/remove/logout.
type AccountActionResponse struct {
	OK      bool                     `json:"ok"`
	Account *contract.AccountSummary `json:"account,omitempty"`
}

// AccountsListResponse is the response for GET /v1/accounts.
type AccountsListResponse struct {
	OK       bool                      `json:"ok"`
	Accounts []contract.AccountSummary `json:"accounts"`
}

// ResetAccountResponse is the response for POST /v1/accounts/{id}/reset.
type ResetAccountResponse struct {
	OK           bool  `json:"ok"`
	DirectorySeq int64 `json:"directorySeq"`
}

// ProxySetRequest is the stdin/HTTP body for PUT /v1/proxy.
type ProxySetRequest struct {
	Mode     string `json:"mode"`
	Host     string `json:"host,omitempty"`
	Port     int    `json:"port,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Secret   string `json:"secret,omitempty"`
}

// ProxyTestRequest is the stdin/HTTP body for POST /v1/proxy/test.
type ProxyTestRequest struct {
	Mode           string `json:"mode"`
	Host           string `json:"host,omitempty"`
	Port           int    `json:"port,omitempty"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	Secret         string `json:"secret,omitempty"`
	UseSavedSecret bool   `json:"useSavedSecret,omitempty"`
}

// ProxyTestResponse is the response for POST /v1/proxy/test.
type ProxyTestResponse struct {
	OK        bool   `json:"ok"`
	Reachable bool   `json:"reachable"`
	LatencyMS int64  `json:"latencyMs,omitempty"`
	Error     string `json:"error,omitempty"`
	Code      string `json:"code,omitempty"`
}

// StorageCleanRequest is the HTTP body for POST /v1/storage/clean.
type StorageCleanRequest struct {
	Target        string `json:"target"`
	OlderThanDays int    `json:"olderThanDays,omitempty"`
	AccountID     string `json:"accountID,omitempty"`
}

func (d *Daemon) registerControlRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/status", d.handleStatus)
	mux.HandleFunc("GET /v1/doctor", d.handleDoctor)

	mux.HandleFunc("POST /v1/auth/bot/verify", d.handleVerifyBot)
	mux.HandleFunc("POST /v1/auth/bot/add", d.handleAddBot)

	mux.HandleFunc("POST /v1/auth/qr/start", d.handleAuthQRStart)
	mux.HandleFunc("GET /v1/auth/flows/{id}", d.handleAuthFlowPoll)
	mux.HandleFunc("DELETE /v1/auth/flows/{id}", d.handleAuthFlowCancel)
	mux.HandleFunc("POST /v1/auth/phone/start", d.handleAuthPhoneStart)
	mux.HandleFunc("POST /v1/auth/flows/{id}/code", d.handleAuthPhoneCode)
	mux.HandleFunc("POST /v1/auth/flows/{id}/resend", d.handleAuthPhoneResend)
	mux.HandleFunc("POST /v1/auth/flows/{id}/password", d.handleAuth2FA)
	mux.HandleFunc("POST /v1/auth/telethon/import", d.handleAuthTelethonImport)

	mux.HandleFunc("GET /v1/accounts", d.handleListAccounts)
	mux.HandleFunc("POST /v1/accounts/{id}/start", d.handleAccountStart)
	mux.HandleFunc("POST /v1/accounts/{id}/stop", d.handleAccountStop)
	mux.HandleFunc("POST /v1/accounts/{id}/reconnect", d.handleAccountReconnect)
	mux.HandleFunc("POST /v1/accounts/{id}/logout", d.handleAccountLogout)
	mux.HandleFunc("POST /v1/accounts/{id}/reset", d.handleAccountReset)
	mux.HandleFunc("POST /v1/accounts/{id}/sync", d.handleAccountSync)
	mux.HandleFunc("DELETE /v1/accounts/{id}", d.handleAccountRemove)

	mux.HandleFunc("GET /v1/proxy", d.handleProxyGet)
	mux.HandleFunc("PUT /v1/proxy", d.handleProxySet)
	mux.HandleFunc("POST /v1/proxy/test", d.handleProxyTest)

	mux.HandleFunc("GET /v1/storage/stats", d.handleStorageStats)
	mux.HandleFunc("POST /v1/storage/clean", d.handleStorageClean)
}

func (d *Daemon) handleStatus(w http.ResponseWriter, r *http.Request) {
	accs, err := d.layout.LoadAccounts()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error(), "")
		return
	}
	summaries, morningConnected, err := d.supervisor.Summaries(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error(), "")
		return
	}
	writeJSON(w, http.StatusOK, contract.StatusResponse{
		OK:                       true,
		Version:                  version.Version,
		DataDir:                  d.layout.DataDir,
		DaemonReachable:          true,
		MorningConnected:         morningConnected,
		HasBuiltinAPICredentials: config.HasBuiltinAPICredentials(),
		Accounts:                 summaries,
		Proxy:                    accs.Proxy.Summary(),
	})
}

func (d *Daemon) handleDoctor(w http.ResponseWriter, r *http.Request) {
	sockPath := d.layout.ControlSocketPath()
	checks := []contract.DoctorCheck{
		{
			ID:      "socket_path",
			Status:  "ready",
			Summary: fmt.Sprintf("control.sock path length %d/%d", len(sockPath), config.MaxUnixSocketPathLen()),
		},
		{
			ID:      "daemon",
			Status:  "ready",
			Summary: "daemon is running and control.sock is reachable",
		},
	}

	overall := "ready"
	elevate := func(s string) {
		if s == "blocked" || (s == "warn" && overall == "ready") {
			overall = s
		}
	}

	accs, err := d.layout.LoadAccounts()
	if err != nil {
		checks = append(checks, contract.DoctorCheck{
			ID:      "accounts_config",
			Status:  "blocked",
			Summary: "failed to load accounts.json: " + err.Error(),
		})
		elevate("blocked")
	} else {
		if accs.Proxy.Mode == contract.ProxyModeMTProxy {
			checks = append(checks, contract.DoctorCheck{
				ID:      "proxy",
				Status:  "warn",
				Summary: "global proxy is set to mtproxy (not supported by Bot HTTPS accounts)",
				Hint:    "use system, direct, socks5, or http proxy for Bot HTTPS accounts",
			})
			elevate("warn")
		} else {
			summary := accs.Proxy.Summary()
			proxySummaryText := fmt.Sprintf("proxy mode: %s", summary.Mode)
			if summary.Mode == contract.ProxyModeSystem && summary.Effective != "" {
				proxySummaryText = fmt.Sprintf("proxy mode: system (%s)", summary.Effective)
			}
			checks = append(checks, contract.DoctorCheck{
				ID:      "proxy",
				Status:  "ready",
				Summary: proxySummaryText,
			})
		}
	}

	summaries, morningConnected, _ := d.supervisor.Summaries(r.Context())
	switch {
	case len(summaries) == 0:
		checks = append(checks, contract.DoctorCheck{
			ID:      "morning_connection",
			Status:  "warn",
			Summary: "no accounts configured yet",
			Hint:    "add a Bot account with `ctl account add-bot --stdin`",
		})
		elevate("warn")
	case !morningConnected:
		checks = append(checks, contract.DoctorCheck{
			ID:      "morning_connection",
			Status:  "warn",
			Summary: fmt.Sprintf("%d account(s) configured, none connected to morning yet", len(summaries)),
			Hint:    "verify MORNING_CHANNEL_ADDRESS and account status",
		})
		elevate("warn")
	default:
		checks = append(checks, contract.DoctorCheck{
			ID:      "morning_connection",
			Status:  "ready",
			Summary: "connected to morning channel endpoint",
		})
	}

	for _, a := range summaries {
		switch a.ConnectionState {
		case contract.ConnectionStateAuthExpired, contract.ConnectionStateWebhookConflict, contract.ConnectionStateFrozen:
			checks = append(checks, contract.DoctorCheck{
				ID:      "account:" + a.ID,
				Status:  "blocked",
				Summary: fmt.Sprintf("%s is in %s state", a.ID, a.ConnectionState),
				Hint:    a.StateDetail,
			})
			elevate("blocked")
		case contract.ConnectionStateFloodWait, contract.ConnectionStateProxyError, contract.ConnectionStateReconnecting:
			checks = append(checks, contract.DoctorCheck{
				ID:      "account:" + a.ID,
				Status:  "warn",
				Summary: fmt.Sprintf("%s is in %s state", a.ID, a.ConnectionState),
				Hint:    a.StateDetail,
			})
			elevate("warn")
		}
	}

	writeJSON(w, http.StatusOK, contract.DoctorResponse{
		OK:      true,
		Overall: overall,
		Checks:  checks,
	})
}

func (d *Daemon) handleVerifyBot(w http.ResponseWriter, r *http.Request) {
	var req BotVerifyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_argument", "invalid JSON body", "")
		return
	}
	accs, err := d.layout.LoadAccounts()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error(), "")
		return
	}
	res, err := VerifyBotToken(r.Context(), req.BotToken, accs.Proxy)
	if err != nil {
		writeBotAPIHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (d *Daemon) handleAddBot(w http.ResponseWriter, r *http.Request) {
	var req BotAddRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_argument", "invalid JSON body", "")
		return
	}
	accs, err := d.layout.LoadAccounts()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error(), "")
		return
	}
	accountID, _, err := AddBotAccount(r.Context(), d.layout, req.BotToken, req.Label, accs.Proxy)
	if err != nil {
		writeBotAPIHTTPError(w, err)
		return
	}
	// Start (or restart if updating an existing bot token) inside supervisor.
	_ = d.supervisor.StopAccount(accountID)
	if startErr := d.supervisor.StartAccount(accountID); startErr != nil {
		d.logger.Warn().Err(startErr).Str("account_id", accountID).Msg("bot added but initial start failed")
	}

	summaries, _, _ := d.supervisor.Summaries(r.Context())
	var summary *contract.AccountSummary
	for i := range summaries {
		if summaries[i].ID == accountID {
			cp := summaries[i]
			summary = &cp
			break
		}
	}
	writeJSON(w, http.StatusOK, AccountActionResponse{
		OK:      true,
		Account: summary,
	})
}

func (d *Daemon) handleAuthQRStart(w http.ResponseWriter, r *http.Request) {
	var req AuthQRStartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_argument", "invalid JSON body", "")
		return
	}
	resp, err := d.authFlows.StartQR(r.Context(), req)
	if err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (d *Daemon) handleAuthFlowPoll(w http.ResponseWriter, r *http.Request) {
	flowID := r.PathValue("id")
	resp, err := d.authFlows.PollFlow(r.Context(), flowID)
	if err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (d *Daemon) handleAuthFlowCancel(w http.ResponseWriter, r *http.Request) {
	flowID := r.PathValue("id")
	d.authFlows.CancelFlow(flowID)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (d *Daemon) handleAuthPhoneStart(w http.ResponseWriter, r *http.Request) {
	var req AuthPhoneStartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_argument", "invalid JSON body", "")
		return
	}
	resp, err := d.authFlows.StartPhone(r.Context(), req)
	if err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (d *Daemon) handleAuthPhoneCode(w http.ResponseWriter, r *http.Request) {
	flowID := r.PathValue("id")
	var req AuthCodeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_argument", "invalid JSON body", "")
		return
	}
	resp, err := d.authFlows.SubmitPhoneCode(r.Context(), flowID, req.Code)
	if err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (d *Daemon) handleAuthPhoneResend(w http.ResponseWriter, r *http.Request) {
	flowID := r.PathValue("id")
	resp, err := d.authFlows.ResendPhoneCode(r.Context(), flowID)
	if err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (d *Daemon) handleAuth2FA(w http.ResponseWriter, r *http.Request) {
	flowID := r.PathValue("id")
	var req Auth2FARequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_argument", "invalid JSON body", "")
		return
	}
	resp, err := d.authFlows.Submit2FAPassword(r.Context(), flowID, req.Password)
	if err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (d *Daemon) handleAuthTelethonImport(w http.ResponseWriter, r *http.Request) {
	var req TelethonImportRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_argument", "invalid JSON body", "")
		return
	}
	resp, err := d.authFlows.ImportTelethonSession(r.Context(), req)
	if err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (d *Daemon) handleAccountSync(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	var req SyncAccountRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	res, err := d.supervisor.SyncAccount(r.Context(), accountID, req.SessionID, req.MaxPages)
	if err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, SyncAccountResponse{
		OK:                 true,
		FetchedMessages:    res.FetchedMessages,
		OldestCoveredMsgID: res.OldestCoveredMsgID,
		HistoryExhausted:   res.HistoryExhausted,
	})
}

func (d *Daemon) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	summaries, _, err := d.supervisor.Summaries(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error(), "")
		return
	}
	writeJSON(w, http.StatusOK, AccountsListResponse{
		OK:       true,
		Accounts: summaries,
	})
}

func (d *Daemon) handleAccountStart(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	if err := SetAccountEnabled(r.Context(), d.layout, accountID, true); err != nil {
		writeConfigError(w, err)
		return
	}
	if err := d.supervisor.StartAccount(accountID); err != nil {
		writeConfigError(w, err)
		return
	}
	d.writeAccountSummaryResp(w, r, accountID)
}

func (d *Daemon) handleAccountStop(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	if err := SetAccountEnabled(r.Context(), d.layout, accountID, false); err != nil {
		writeConfigError(w, err)
		return
	}
	if err := d.supervisor.StopAccount(accountID); err != nil {
		writeConfigError(w, err)
		return
	}
	d.writeAccountSummaryResp(w, r, accountID)
}

func (d *Daemon) handleAccountReconnect(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	if err := SetAccountEnabled(r.Context(), d.layout, accountID, true); err != nil {
		writeConfigError(w, err)
		return
	}
	if err := d.supervisor.ReconnectAccount(r.Context(), accountID); err != nil {
		writeConfigError(w, err)
		return
	}
	d.writeAccountSummaryResp(w, r, accountID)
}

func (d *Daemon) handleAccountLogout(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	_ = d.supervisor.StopAccount(accountID)
	if err := LogoutAccount(r.Context(), d.layout, accountID); err != nil {
		writeConfigError(w, err)
		return
	}
	d.writeAccountSummaryResp(w, r, accountID)
}

func (d *Daemon) handleAccountRemove(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	purge := r.URL.Query().Get("purge") == "1" || r.URL.Query().Get("purge") == "true"
	_ = d.supervisor.StopAccount(accountID)
	if err := RemoveAccount(r.Context(), d.layout, accountID, purge); err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, AccountActionResponse{OK: true})
}

func (d *Daemon) handleAccountReset(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("id")
	if d.supervisor.IsRunning(accountID) {
		writeErr(w, http.StatusConflict, "account_running", "account must be stopped before reset", "run `ctl account stop --id "+accountID+"` first")
		return
	}
	seq, err := ResetAccount(r.Context(), d.layout, accountID)
	if err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ResetAccountResponse{
		OK:           true,
		DirectorySeq: seq,
	})
}

func (d *Daemon) writeAccountSummaryResp(w http.ResponseWriter, r *http.Request, accountID string) {
	summaries, _, _ := d.supervisor.Summaries(r.Context())
	var summary *contract.AccountSummary
	for i := range summaries {
		if summaries[i].ID == accountID {
			cp := summaries[i]
			summary = &cp
			break
		}
	}
	writeJSON(w, http.StatusOK, AccountActionResponse{
		OK:      true,
		Account: summary,
	})
}

func (d *Daemon) handleProxyGet(w http.ResponseWriter, _ *http.Request) {
	accs, err := d.layout.LoadAccounts()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error(), "")
		return
	}
	// NEVER return plaintext password or secret (SPEC Appendix B).
	writeJSON(w, http.StatusOK, contract.ProxyResponse{
		OK:    true,
		Proxy: accs.Proxy.Summary(),
	})
}

func (d *Daemon) handleProxySet(w http.ResponseWriter, r *http.Request) {
	var req ProxySetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_argument", "invalid JSON body", "")
		return
	}
	proxyCfg, err := SaveProxyConfig(r.Context(), d.layout, req)
	if err != nil {
		writeConfigError(w, err)
		return
	}
	d.supervisor.ReloadProxy(proxyCfg)
	writeJSON(w, http.StatusOK, contract.ProxyResponse{
		OK:    true,
		Proxy: proxyCfg.Summary(),
	})
}

func (d *Daemon) handleProxyTest(w http.ResponseWriter, r *http.Request) {
	var req ProxyTestRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_argument", "invalid JSON body", "")
		return
	}
	res := runProxyTestWithBaseURL(r.Context(), d.layout, req, d.resolveBotBaseURL())
	writeJSON(w, http.StatusOK, res)
}

func (d *Daemon) resolveBotBaseURL() string {
	if d.botAPIBaseURL != "" {
		return d.botAPIBaseURL
	}
	return botAPIBaseURLOverride()
}

func (d *Daemon) handleStorageStats(w http.ResponseWriter, r *http.Request) {
	filterID := strings.TrimSpace(r.URL.Query().Get("account"))
	res, err := ComputeStorageStats(d.layout, filterID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error(), "")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (d *Daemon) handleStorageClean(w http.ResponseWriter, r *http.Request) {
	var req StorageCleanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_argument", "invalid JSON body", "")
		return
	}
	if req.Target != "media_cache" && req.Target != "temp_files" {
		writeErr(w, http.StatusBadRequest, "invalid_argument", "target must be media_cache or temp_files", "")
		return
	}

	accs, err := d.layout.LoadAccounts()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error(), "")
		return
	}

	var out StorageCleanResponse
	out.OK = true
	for _, entry := range accs.Accounts {
		if req.AccountID != "" && entry.ID != req.AccountID {
			continue
		}
		stats, err := d.supervisor.CleanAccountMedia(r.Context(), entry.ID, req.Target, req.OlderThanDays)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal_error", err.Error(), "")
			return
		}
		out.FreedBytes += stats.FreedBytes
		out.RemovedFiles += stats.RemovedFiles
	}
	writeJSON(w, http.StatusOK, out)
}

// --- Shared Control Operations (used by both control.sock handlers and offline CLI) ---

// VerifyBotToken verifies a Bot API token using getMe and returns bot metadata (never echoes token).
func VerifyBotToken(ctx context.Context, token string, proxyCfg config.ProxyConfig) (BotVerifyResponse, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return BotVerifyResponse{}, &config.Error{
			Code:    "invalid_argument",
			Message: "botToken is required",
		}
	}
	clientOpts := []botapi.ClientOption{botapi.WithProxy(proxyCfg)}
	if baseURL := botAPIBaseURLOverride(); baseURL != "" {
		clientOpts = append(clientOpts, botapi.WithBaseURL(baseURL))
	}
	client, err := botapi.NewClient(token, clientOpts...)
	if err != nil {
		return BotVerifyResponse{}, err
	}
	defer client.Close()

	me, err := client.GetMe(ctx)
	if err != nil {
		return BotVerifyResponse{}, err
	}
	if !me.IsBot {
		return BotVerifyResponse{}, &config.Error{
			Code:    config.ErrCodeAccountConflict,
			Message: "provided credentials do not belong to a Telegram Bot",
		}
	}
	return BotVerifyResponse{
		OK: true,
		Bot: BotInfoResponse{
			ID:                      me.ID,
			Username:                me.Username,
			FirstName:               me.FirstName,
			CanJoinGroups:           me.CanJoinGroups,
			CanReadAllGroupMessages: me.CanReadAllGroupMessages,
		},
	}, nil
}

// AddBotAccount verifies token via getMe and atomically persists accounts.json + credentials.json + account_meta.
func AddBotAccount(ctx context.Context, layout config.Layout, token, label string, proxyCfg config.ProxyConfig) (string, BotInfoResponse, error) {
	verified, err := VerifyBotToken(ctx, token, proxyCfg)
	if err != nil {
		return "", BotInfoResponse{}, err
	}
	bot := verified.Bot
	accountID := fmt.Sprintf("bot:%d", bot.ID)
	if strings.TrimSpace(label) == "" {
		if bot.Username != "" {
			label = fmt.Sprintf("%s (@%s)", bot.FirstName, bot.Username)
		} else {
			label = bot.FirstName
		}
	}

	lock, err := layout.AcquireCredentialsLock(ctx)
	if err != nil {
		return "", BotInfoResponse{}, err
	}
	defer func() { _ = lock.Unlock() }()

	if _, err := layout.EnsureAccountDirs(accountID); err != nil {
		return "", BotInfoResponse{}, err
	}

	// Save credentials.json (preserving generation monotonicity).
	var credGen int64
	if existingCreds, err := layout.LoadCredentials(accountID); err == nil {
		credGen = existingCreds.Generation
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", BotInfoResponse{}, err
	}

	now := time.Now().UTC()
	if err := layout.SaveCredentialsLocked(accountID, credGen, &config.CredentialsFile{
		AccountID:   accountID,
		AccountType: contract.AccountTypeBot,
		BoundTGID:   bot.ID,
		Engine:      contract.EngineBotAPI,
		BotToken:    strings.TrimSpace(token),
		UpdatedAt:   now,
	}); err != nil {
		return "", BotInfoResponse{}, err
	}

	accs, err := layout.LoadAccounts()
	if err != nil {
		return "", BotInfoResponse{}, err
	}
	updated := false
	for i := range accs.Accounts {
		if accs.Accounts[i].ID == accountID {
			if accs.Accounts[i].BoundTGID != 0 && accs.Accounts[i].BoundTGID != bot.ID {
				return "", BotInfoResponse{}, &config.Error{
					Code:    config.ErrCodeAccountConflict,
					Message: fmt.Sprintf("bound_tg_id conflict for %s", accountID),
				}
			}
			accs.Accounts[i].Label = label
			accs.Accounts[i].Enabled = true
			accs.Accounts[i].Engine = contract.EngineBotAPI
			accs.Accounts[i].UpdatedAt = now
			updated = true
			break
		}
	}
	if !updated {
		accs.Accounts = append(accs.Accounts, config.AccountEntry{
			ID:          accountID,
			AccountType: contract.AccountTypeBot,
			Engine:      contract.EngineBotAPI,
			Label:       label,
			Enabled:     true,
			BoundTGID:   bot.ID,
			CreatedAt:   now,
			UpdatedAt:   now,
		})
	}
	if err := layout.SaveAccountsLocked(accs.Generation, accs); err != nil {
		return "", BotInfoResponse{}, err
	}

	// Seed account_meta in SQLite so offline status immediately displays bot metadata.
	if dbPath, err := layout.DBPath(accountID); err == nil {
		if st, err := store.Open(ctx, dbPath); err == nil {
			_ = st.UpsertAccountMeta(ctx, store.AccountMeta{
				AccountID:               accountID,
				BoundTGID:               bot.ID,
				IsBot:                   true,
				Username:                bot.Username,
				FirstName:               bot.FirstName,
				CanReadAllGroupMessages: bot.CanReadAllGroupMessages,
				UpdatedAt:               now.UnixMilli(),
			})
			_ = st.Close()
		}
	}

	return accountID, bot, nil
}

// SetAccountEnabled toggles Enabled in accounts.json under credentials.lock.
func SetAccountEnabled(ctx context.Context, layout config.Layout, accountID string, enabled bool) error {
	lock, err := layout.AcquireCredentialsLock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()

	accs, err := layout.LoadAccounts()
	if err != nil {
		return err
	}
	found := false
	for i := range accs.Accounts {
		if accs.Accounts[i].ID == accountID {
			accs.Accounts[i].Enabled = enabled
			accs.Accounts[i].UpdatedAt = time.Now().UTC()
			found = true
			break
		}
	}
	if !found {
		return &config.Error{Code: "account_not_found", Message: fmt.Sprintf("account %s not found", accountID)}
	}
	return layout.SaveAccountsLocked(accs.Generation, accs)
}

// LogoutAccount disables the account and clears its stored credentials token/session while keeping local DB history.
func LogoutAccount(ctx context.Context, layout config.Layout, accountID string) error {
	lock, err := layout.AcquireCredentialsLock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()

	accs, err := layout.LoadAccounts()
	if err != nil {
		return err
	}
	found := false
	for i := range accs.Accounts {
		if accs.Accounts[i].ID == accountID {
			accs.Accounts[i].Enabled = false
			accs.Accounts[i].UpdatedAt = time.Now().UTC()
			found = true
			break
		}
	}
	if !found {
		return &config.Error{Code: "account_not_found", Message: fmt.Sprintf("account %s not found", accountID)}
	}
	if err := layout.SaveAccountsLocked(accs.Generation, accs); err != nil {
		return err
	}

	if creds, err := layout.LoadCredentials(accountID); err == nil {
		creds.BotToken = ""
		creds.APIHash = ""
		creds.UpdatedAt = time.Now().UTC()
		if err := layout.SaveCredentialsLocked(accountID, creds.Generation, creds); err != nil {
			return err
		}
	}
	if sessPath, err := layout.SessionFilePath(accountID); err == nil {
		_ = os.Remove(sessPath)
	}
	return nil
}

// RemoveAccount unregisters an account from accounts.json and optionally purges its directory.
// M4: When purge=true, acquires exclusive account.lock first so a running standalone serve process blocks deletion.
func RemoveAccount(ctx context.Context, layout config.Layout, accountID string, purge bool) error {
	var accLock *config.FileLock
	if purge {
		if dir, err := layout.AccountDir(accountID); err == nil {
			if _, statErr := os.Stat(dir); statErr == nil {
				l, lockErr := layout.AcquireAccountLock(accountID)
				if lockErr != nil {
					if config.CodeOf(lockErr) == config.ErrCodeLockHeld {
						return &config.Error{
							Code:    config.ErrCodeLockHeld,
							Message: fmt.Sprintf("account %s is currently locked by a running process", accountID),
							Hint:    "stop the running account or standalone serve process before removing with --purge",
							Err:     lockErr,
						}
					}
					return lockErr
				}
				accLock = l
			}
		}
	}
	defer func() {
		if accLock != nil {
			_ = accLock.Unlock()
		}
	}()

	lock, err := layout.AcquireCredentialsLock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()

	accs, err := layout.LoadAccounts()
	if err != nil {
		return err
	}
	next := make([]config.AccountEntry, 0, len(accs.Accounts))
	found := false
	for _, a := range accs.Accounts {
		if a.ID == accountID {
			found = true
			continue
		}
		next = append(next, a)
	}
	if !found {
		return &config.Error{Code: "account_not_found", Message: fmt.Sprintf("account %s not found", accountID)}
	}
	accs.Accounts = next
	if err := layout.SaveAccountsLocked(accs.Generation, accs); err != nil {
		return err
	}
	if purge {
		if dir, err := layout.AccountDir(accountID); err == nil {
			if accLock != nil {
				_ = accLock.Unlock()
				accLock = nil
			}
			_ = os.RemoveAll(dir)
		}
	}
	return nil
}

// ResetAccount clears local messages/conversations/topics/media while keeping bound_tg_id and bumping directory_seq + 1.
// M4: Acquires exclusive account.lock before resetting so a running standalone serve or daemon runtime blocks reset.
func ResetAccount(ctx context.Context, layout config.Layout, accountID string) (int64, error) {
	if _, _, _, err := config.ParseAccountID(accountID); err != nil {
		return 0, err
	}
	dbPath, err := layout.DBPath(accountID)
	if err != nil {
		return 0, err
	}
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return 0, &config.Error{Code: "account_not_found", Message: fmt.Sprintf("account database for %s does not exist", accountID)}
	}

	accLock, err := layout.AcquireAccountLock(accountID)
	if err != nil {
		if config.CodeOf(err) == config.ErrCodeLockHeld {
			return 0, &config.Error{
				Code:    config.ErrCodeLockHeld,
				Message: fmt.Sprintf("account %s is currently locked by a running process", accountID),
				Hint:    "stop the running account or standalone serve process before resetting",
				Err:     err,
			}
		}
		return 0, err
	}
	defer func() { _ = accLock.Unlock() }()

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = st.Close() }()

	seq, err := st.ResetKeepBinding(ctx)
	if err != nil {
		return 0, err
	}
	if mediaDir, err := layout.MediaDir(accountID); err == nil {
		removeMediaFiles(mediaDir)
	}
	return seq, nil
}

// SaveProxyConfig validates and persists global proxy configuration under credentials.lock.
func SaveProxyConfig(ctx context.Context, layout config.Layout, req ProxySetRequest) (config.ProxyConfig, error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = contract.ProxyModeSystem
	}
	switch mode {
	case contract.ProxyModeSystem, contract.ProxyModeDirect:
	case contract.ProxyModeSOCKS5, contract.ProxyModeHTTP:
		if strings.TrimSpace(req.Host) == "" || req.Port <= 0 || req.Port > 65535 {
			return config.ProxyConfig{}, &config.Error{
				Code:    "invalid_argument",
				Message: fmt.Sprintf("%s proxy requires host and port (1-65535)", mode),
			}
		}
	case contract.ProxyModeMTProxy:
		if strings.TrimSpace(req.Host) == "" || req.Port <= 0 || req.Port > 65535 {
			return config.ProxyConfig{}, &config.Error{
				Code:    "invalid_argument",
				Message: "mtproxy requires host and port (1-65535)",
			}
		}
	default:
		return config.ProxyConfig{}, &config.Error{
			Code:    "invalid_argument",
			Message: fmt.Sprintf("unsupported proxy mode %q", req.Mode),
		}
	}

	lock, err := layout.AcquireCredentialsLock(ctx)
	if err != nil {
		return config.ProxyConfig{}, err
	}
	defer func() { _ = lock.Unlock() }()

	accs, err := layout.LoadAccounts()
	if err != nil {
		return config.ProxyConfig{}, err
	}

	next := config.ProxyConfig{
		Mode: mode,
	}
	if mode != contract.ProxyModeSystem && mode != contract.ProxyModeDirect {
		next.Host = strings.TrimSpace(req.Host)
		next.Port = req.Port
		next.Username = strings.TrimSpace(req.Username)
		next.Password = req.Password
		next.Secret = req.Secret
		// Preserve saved secrets when unchanged and omitted in update.
		if next.Password == "" && accs.Proxy.Mode == mode && accs.Proxy.Host == next.Host && accs.Proxy.Port == next.Port {
			next.Password = accs.Proxy.Password
		}
		if next.Secret == "" && accs.Proxy.Mode == mode && accs.Proxy.Host == next.Host && accs.Proxy.Port == next.Port {
			next.Secret = accs.Proxy.Secret
		}
	}
	accs.Proxy = next
	if err := layout.SaveAccountsLocked(accs.Generation, accs); err != nil {
		return config.ProxyConfig{}, err
	}
	return next, nil
}

// RunProxyTest probes proxy connectivity and returns ProxyTestResponse (the sole place returning proxy test errors).
func RunProxyTest(ctx context.Context, layout config.Layout, req ProxyTestRequest) ProxyTestResponse {
	return runProxyTestWithBaseURL(ctx, layout, req, botAPIBaseURLOverride())
}

func runProxyTestWithBaseURL(ctx context.Context, layout config.Layout, req ProxyTestRequest, targetBaseURL string) ProxyTestResponse {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = contract.ProxyModeSystem
	}
	cfg := config.ProxyConfig{
		Mode:     mode,
		Host:     strings.TrimSpace(req.Host),
		Port:     req.Port,
		Username: strings.TrimSpace(req.Username),
		Password: req.Password,
		Secret:   req.Secret,
	}
	if req.UseSavedSecret {
		if accs, err := layout.LoadAccounts(); err == nil {
			// M15: Only reuse saved password/secret when mode, host, port (and username for non-mtproxy) match saved proxy.
			sameEndpoint := accs.Proxy.Mode == cfg.Mode &&
				accs.Proxy.Host == cfg.Host &&
				accs.Proxy.Port == cfg.Port &&
				(cfg.Mode == contract.ProxyModeMTProxy || accs.Proxy.Username == cfg.Username)
			if sameEndpoint {
				if cfg.Password == "" {
					cfg.Password = accs.Proxy.Password
				}
				if cfg.Secret == "" {
					cfg.Secret = accs.Proxy.Secret
				}
			}
		}
	}

	if cfg.Mode == contract.ProxyModeMTProxy {
		latencyMS, err := mtproto.TestMTProxy(ctx, cfg)
		if err != nil {
			return ProxyTestResponse{
				OK:        true,
				Reachable: false,
				Error:     err.Error(),
				Code:      "proxy_error",
			}
		}
		return ProxyTestResponse{
			OK:        true,
			Reachable: true,
			LatencyMS: latencyMS,
		}
	}

	latencyMS, err := botapi.TestProxy(ctx, cfg, targetBaseURL)
	if err != nil {
		code := string(botapi.KindOf(err))
		if code == "" {
			code = "proxy_error"
		}
		return ProxyTestResponse{
			OK:        true,
			Reachable: false,
			Error:     err.Error(),
			Code:      code,
		}
	}
	return ProxyTestResponse{
		OK:        true,
		Reachable: true,
		LatencyMS: latencyMS,
	}
}

func writeErr(w http.ResponseWriter, status int, code, msg, hint string) {
	writeJSON(w, status, contract.ErrorResponse{
		Code:    code,
		Message: msg,
		Hint:    hint,
	})
}

func writeConfigError(w http.ResponseWriter, err error) {
	var ce *config.Error
	if errors.As(err, &ce) {
		status := http.StatusBadRequest
		switch ce.Code {
		case "account_not_found":
			status = http.StatusNotFound
		case config.ErrCodeAccountConflict, config.ErrCodeGenerationConflict, config.ErrCodeLockHeld:
			status = http.StatusConflict
		}
		writeErr(w, status, ce.Code, ce.Message, ce.Hint)
		return
	}
	writeBotAPIHTTPError(w, err)
}

func writeBotAPIHTTPError(w http.ResponseWriter, err error) {
	var ce *config.Error
	if errors.As(err, &ce) {
		writeConfigError(w, err)
		return
	}
	kind := botapi.KindOf(err)
	status := http.StatusBadGateway
	code := string(kind)
	switch kind {
	case botapi.ErrKindAuthExpired:
		status = http.StatusUnauthorized
	case botapi.ErrKindWebhookConflict:
		status = http.StatusConflict
	case botapi.ErrKindFloodWait:
		status = http.StatusTooManyRequests
	case botapi.ErrKindInvalidArgument, botapi.ErrKindBadRequest, botapi.ErrKindProxyUnsupported, botapi.ErrKindTooLarge:
		status = http.StatusBadRequest
	case botapi.ErrKindNotFound:
		status = http.StatusNotFound
	case "":
		code = "internal_error"
		status = http.StatusInternalServerError
	}
	writeErr(w, status, code, err.Error(), "")
}
