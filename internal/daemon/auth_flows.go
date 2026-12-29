package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

const (
	maxConcurrentAuthFlows = 4
	maxAuthAttempts        = 5
	defaultAuthTotalTTL    = 5 * time.Minute
	defaultAuthIdleTTL     = 3 * time.Minute
	defaultTerminalRetain  = 60 * time.Second

	// TelethonImportWarning is returned verbatim on successful StringSession import (SPEC §3.3 / Appendix B.2).
	TelethonImportWarning = "AUTH_KEY_DUPLICATED: stop any other Telethon process using this StringSession immediately to prevent Telegram from revoking the auth key."
)

// AuthQRStartRequest is the stdin/HTTP body for POST /v1/auth/qr/start.
type AuthQRStartRequest struct {
	Label   string `json:"label,omitempty"`
	APIID   int    `json:"apiID,omitempty"`
	APIHash string `json:"apiHash,omitempty"`
}

// AuthPhoneStartRequest is the stdin/HTTP body for POST /v1/auth/phone/start.
type AuthPhoneStartRequest struct {
	Phone   string `json:"phone"`
	Label   string `json:"label,omitempty"`
	APIID   int    `json:"apiID,omitempty"`
	APIHash string `json:"apiHash,omitempty"`
}

// AuthCodeRequest is the stdin/HTTP body for POST /v1/auth/flows/{id}/code.
type AuthCodeRequest struct {
	Code string `json:"code"`
}

// Auth2FARequest is the stdin/HTTP body for POST /v1/auth/flows/{id}/password.
type Auth2FARequest struct {
	Password string `json:"password"`
}

// TelethonImportRequest is the stdin/HTTP body for POST /v1/auth/telethon/import.
type TelethonImportRequest struct {
	StringSession string `json:"stringSession"`
	Label         string `json:"label,omitempty"`
	APIID         int    `json:"apiID,omitempty"`
	APIHash       string `json:"apiHash,omitempty"`
}

// TelethonImportResponse is the response for POST /v1/auth/telethon/import.
type TelethonImportResponse struct {
	OK      bool                     `json:"ok"`
	Account *contract.AccountSummary `json:"account,omitempty"`
	Warning string                   `json:"warning,omitempty"`
}

// SyncAccountRequest is the HTTP body for POST /v1/accounts/{id}/sync.
type SyncAccountRequest struct {
	SessionID string `json:"sessionID,omitempty"`
	MaxPages  int    `json:"maxPages,omitempty"`
}

// SyncAccountResponse is the response for POST /v1/accounts/{id}/sync.
type SyncAccountResponse struct {
	OK                 bool   `json:"ok"`
	FetchedMessages    int    `json:"fetchedMessages"`
	OldestCoveredMsgID string `json:"oldestCoveredMsgID"`
	HistoryExhausted   bool   `json:"historyExhausted"`
}

// AuthorizedUserResult holds the verified user identity and serialized gotd session bytes produced by a login flow.
type AuthorizedUserResult struct {
	User         mtproto.UserProfile
	IsBot        bool
	SessionBytes []byte
}

// QRLoginSession abstracts an active temporary MTProto client performing QR login.
type QRLoginSession interface {
	Poll(ctx context.Context) (state string, qrURI string, expiresAt time.Time, passwordHint string, authRes *AuthorizedUserResult, err error)
	SubmitPassword(ctx context.Context, password string) (authRes *AuthorizedUserResult, err error)
	Close() error
}

// PhoneStepResult represents the result of one step in an interactive phone login session.
type PhoneStepResult struct {
	State              string // need_code | need_password | authorized | failed
	CodeType           string // app | sms | email | call | other
	ResendAfterSeconds int
	PasswordHint       string
	FailureCode        string
	FailureMessage     string
	Authorized         *AuthorizedUserResult
}

// PhoneLoginSession abstracts an active temporary MTProto client running gotd auth.Session.
type PhoneLoginSession interface {
	Start(ctx context.Context) (PhoneStepResult, error)
	SubmitCode(ctx context.Context, code string) (PhoneStepResult, error)
	ResendCode(ctx context.Context) (PhoneStepResult, error)
	SubmitPassword(ctx context.Context, password string) (PhoneStepResult, error)
	Close() error
}

// AuthDriver creates temporary MTProto auth sessions and verifies Telethon imports.
// Default implementation uses live gotd/td; tests inject a deterministic local driver.
type AuthDriver interface {
	StartQR(ctx context.Context, apiID int, apiHash string, proxyCfg config.ProxyConfig) (QRLoginSession, error)
	StartPhone(ctx context.Context, apiID int, apiHash, phone string, proxyCfg config.ProxyConfig) (PhoneLoginSession, error)
	ImportTelethon(ctx context.Context, apiID int, apiHash, stringSession string, proxyCfg config.ProxyConfig) (*AuthorizedUserResult, error)
}

var (
	errAuthCodeInvalid     = errors.New("verification code is invalid")
	errAuthPasswordInvalid = errors.New("incorrect two-factor password")
	errAuthCodeExpired     = errors.New("verification code expired")
)

type loginFlowEntry struct {
	id           string
	kind         string // "qr" | "phone"
	label        string
	apiID        int
	apiHashBytes []byte // zeroed immediately on terminal state
	createdAt    time.Time
	lastActiveAt time.Time
	terminalAt   time.Time
	attempts     int
	summary      contract.AuthFlowResponse

	qrSess    QRLoginSession
	phoneSess PhoneLoginSession
}

func (f *loginFlowEntry) closeAndZeroSecrets() {
	if f.qrSess != nil {
		_ = f.qrSess.Close()
		f.qrSess = nil
	}
	if f.phoneSess != nil {
		_ = f.phoneSess.Close()
		f.phoneSess = nil
	}
	clear(f.apiHashBytes)
	f.apiHashBytes = nil
}

func (f *loginFlowEntry) isTerminal() bool {
	switch f.summary.State {
	case contract.AuthStateAuthorized, contract.AuthStateExpired, contract.AuthStateFailed:
		return true
	default:
		return false
	}
}

// LoginFlowManager manages interactive QR, phone+email, 2FA, and Telethon login flows in daemon memory (SPEC §3.3).
type LoginFlowManager struct {
	layout            config.Layout
	supervisor        *AccountSupervisor
	driver            AuthDriver
	logger            zerolog.Logger
	now               func() time.Time
	totalTTL          time.Duration
	idleTTL           time.Duration
	terminalRetention time.Duration

	mu            sync.Mutex
	flows         map[string]*loginFlowEntry
	pendingSlots  int // M4: reserved under lock before network dial so concurrent StartQR/StartPhone cannot bypass maxConcurrentAuthFlows
	sweepInterval time.Duration
	sweepCancel   context.CancelFunc
	sweepDone     chan struct{}
}

// NewLoginFlowManager creates a LoginFlowManager wired to layout and supervisor,
// starting an autonomous background sweeper for idle/total TTL and terminal summary retention (M4).
func NewLoginFlowManager(layout config.Layout, supervisor *AccountSupervisor, logger zerolog.Logger) *LoginFlowManager {
	return newLoginFlowManagerWithOptions(layout, supervisor, logger, time.Now, 10*time.Second)
}

func newLoginFlowManagerWithOptions(layout config.Layout, supervisor *AccountSupervisor, logger zerolog.Logger, nowFn func() time.Time, sweepInterval time.Duration) *LoginFlowManager {
	if nowFn == nil {
		nowFn = time.Now
	}
	if sweepInterval <= 0 {
		sweepInterval = 10 * time.Second
	}
	sweepCtx, sweepCancel := context.WithCancel(context.Background())
	m := &LoginFlowManager{
		layout:            layout,
		supervisor:        supervisor,
		driver:            &gotdAuthDriver{logger: logger},
		logger:            logger,
		now:               nowFn,
		totalTTL:          defaultAuthTotalTTL,
		idleTTL:           defaultAuthIdleTTL,
		terminalRetention: defaultTerminalRetain,
		flows:             make(map[string]*loginFlowEntry),
		sweepInterval:     sweepInterval,
		sweepCancel:       sweepCancel,
		sweepDone:         make(chan struct{}),
	}
	go m.runSweeper(sweepCtx)
	return m
}

func (m *LoginFlowManager) runSweeper(ctx context.Context) {
	defer close(m.sweepDone)
	ticker := time.NewTicker(m.sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.mu.Lock()
			m.gcLocked(m.now())
			m.mu.Unlock()
		}
	}
}

// SetDriver overrides the AuthDriver (for deterministic unit tests).
func (m *LoginFlowManager) SetDriver(d AuthDriver) {
	m.mu.Lock()
	m.driver = d
	m.mu.Unlock()
}

// CloseAll stops the background sweeper, closes all active temporary login clients, and zeroes in-memory secrets.
func (m *LoginFlowManager) CloseAll() {
	if m.sweepCancel != nil {
		m.sweepCancel()
		<-m.sweepDone
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, f := range m.flows {
		f.closeAndZeroSecrets()
		delete(m.flows, id)
	}
}

func (m *LoginFlowManager) resolveAPICredentials(reqID int, reqHash string) (int, string, config.ProxyConfig, error) {
	accs, err := m.layout.LoadAccounts()
	if err != nil {
		return 0, "", config.ProxyConfig{}, err
	}
	apiID := reqID
	if apiID <= 0 {
		apiID = accs.DefaultAPIID
	}
	apiHash := strings.TrimSpace(reqHash)
	if apiHash == "" {
		apiHash = strings.TrimSpace(accs.DefaultAPIHash)
	}
	if apiID <= 0 || apiHash == "" {
		if bID, bHash, ok := config.BuiltinAPICredentials(); ok {
			if apiID <= 0 {
				apiID = bID
			}
			if apiHash == "" {
				apiHash = bHash
			}
		}
	}
	if apiID <= 0 || apiHash == "" {
		return 0, "", accs.Proxy, &config.Error{
			Code:    "invalid_argument",
			Message: "apiID and apiHash are required (either in stdin JSON, accounts.json defaults, or build-in CI credentials)",
		}
	}
	return apiID, apiHash, accs.Proxy, nil
}

func (m *LoginFlowManager) gcLocked(now time.Time) {
	for id, f := range m.flows {
		if f.isTerminal() {
			if !f.terminalAt.IsZero() && now.Sub(f.terminalAt) > m.terminalRetention {
				f.closeAndZeroSecrets()
				delete(m.flows, id)
			}
			continue
		}
		if now.Sub(f.createdAt) > m.totalTTL || now.Sub(f.lastActiveAt) > m.idleTTL {
			f.summary.OK = true
			f.summary.State = contract.AuthStateExpired
			f.summary.Code = "auth_flow_expired"
			f.summary.Error = "login flow expired"
			f.summary.QRURI = ""
			f.summary.ExpiresAt = ""
			f.terminalAt = now
			f.closeAndZeroSecrets()
		}
	}
}

func (m *LoginFlowManager) activeCountLocked() int {
	n := 0
	for _, f := range m.flows {
		if !f.isTerminal() {
			n++
		}
	}
	return n
}

func newAuthSessionID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

// StartQR starts a new QR login flow and returns the initial pending_scan state.
func (m *LoginFlowManager) StartQR(ctx context.Context, req AuthQRStartRequest) (contract.AuthFlowResponse, error) {
	apiID, apiHash, proxyCfg, err := m.resolveAPICredentials(req.APIID, req.APIHash)
	if err != nil {
		return contract.AuthFlowResponse{}, err
	}

	now := m.now()
	m.mu.Lock()
	m.gcLocked(now)
	// M4: Atomically reserve a concurrency slot BEFORE unlocking to dial Telegram.
	if m.activeCountLocked()+m.pendingSlots >= maxConcurrentAuthFlows {
		m.mu.Unlock()
		return contract.AuthFlowResponse{}, &config.Error{
			Code:    "too_many_auth_flows",
			Message: fmt.Sprintf("maximum of %d concurrent login flows reached", maxConcurrentAuthFlows),
			Hint:    "cancel an existing login flow or wait for it to expire",
		}
	}
	m.pendingSlots++
	driver := m.driver
	m.mu.Unlock()

	slotReleased := false
	releaseSlot := func() {
		if slotReleased {
			return
		}
		slotReleased = true
		m.mu.Lock()
		m.pendingSlots--
		m.mu.Unlock()
	}
	defer releaseSlot()

	qrSess, err := driver.StartQR(ctx, apiID, apiHash, proxyCfg)
	if err != nil {
		// M5: Startup/connect failure returns ok=false so plugin wizard displays concrete failure instead of blank QR box.
		return contract.AuthFlowResponse{
			OK:    false,
			State: contract.AuthStateFailed,
			Code:  "qr_start_failed",
			Error: err.Error(),
		}, nil
	}

	flowID := newAuthSessionID("auth_qr")
	state, qrURI, expiresAt, hint, authRes, pollErr := qrSess.Poll(ctx)
	if pollErr != nil {
		_ = qrSess.Close()
		return contract.AuthFlowResponse{
			OK:            false,
			AuthSessionID: flowID,
			State:         contract.AuthStateFailed,
			Code:          "qr_export_failed",
			Error:         pollErr.Error(),
		}, nil
	}

	entry := &loginFlowEntry{
		id:           flowID,
		kind:         "qr",
		label:        strings.TrimSpace(req.Label),
		apiID:        apiID,
		apiHashBytes: []byte(apiHash),
		createdAt:    now,
		lastActiveAt: now,
		qrSess:       qrSess,
		summary: contract.AuthFlowResponse{
			OK:            true,
			AuthSessionID: flowID,
			State:         state,
			QRURI:         qrURI,
			PasswordHint:  hint,
		},
	}
	if !expiresAt.IsZero() {
		entry.summary.ExpiresAt = expiresAt.UTC().Format(time.RFC3339)
	}

	if state == contract.AuthStateAuthorized && authRes != nil {
		summary, persistErr := m.completeAuthorized(ctx, authRes, entry.label, entry.apiID, string(entry.apiHashBytes))
		entry.closeAndZeroSecrets()
		entry.terminalAt = m.now()
		if persistErr != nil {
			entry.summary.State = contract.AuthStateFailed
			entry.summary.Code = errorCodeOrDefault(persistErr, "persist_failed")
			entry.summary.Error = persistErr.Error()
		} else {
			entry.summary.Account = summary
		}
	}

	m.mu.Lock()
	if !slotReleased {
		slotReleased = true
		m.pendingSlots--
	}
	m.flows[flowID] = entry
	resp := entry.summary
	m.mu.Unlock()
	return resp, nil
}

// PollFlow polls an active or recently-terminated login flow.
func (m *LoginFlowManager) PollFlow(ctx context.Context, flowID string) (contract.AuthFlowResponse, error) {
	now := m.now()
	m.mu.Lock()
	m.gcLocked(now)
	entry, ok := m.flows[flowID]
	if !ok {
		m.mu.Unlock()
		return contract.AuthFlowResponse{
			OK:            true,
			AuthSessionID: flowID,
			State:         contract.AuthStateExpired,
			Code:          "auth_flow_not_found",
			Error:         "login flow not found or expired",
		}, nil
	}
	if entry.isTerminal() || entry.kind != "qr" || entry.qrSess == nil {
		resp := entry.summary
		m.mu.Unlock()
		return resp, nil
	}
	entry.lastActiveAt = now
	qrSess := entry.qrSess
	label := entry.label
	apiID := entry.apiID
	apiHashCopy := string(entry.apiHashBytes)
	m.mu.Unlock()

	state, qrURI, expiresAt, hint, authRes, err := qrSess.Poll(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()
	entry, stillThere := m.flows[flowID]
	if !stillThere || entry.isTerminal() {
		if stillThere {
			return entry.summary, nil
		}
		return contract.AuthFlowResponse{OK: true, AuthSessionID: flowID, State: contract.AuthStateExpired, Code: "auth_flow_expired"}, nil
	}
	if err != nil {
		entry.summary.State = contract.AuthStateFailed
		entry.summary.Code = "qr_poll_failed"
		entry.summary.Error = err.Error()
		entry.summary.QRURI = ""
		entry.summary.ExpiresAt = ""
		entry.terminalAt = m.now()
		entry.closeAndZeroSecrets()
		return entry.summary, nil
	}

	entry.summary.State = state
	entry.summary.QRURI = qrURI
	entry.summary.PasswordHint = hint
	entry.summary.Code = ""
	entry.summary.Error = ""
	if !expiresAt.IsZero() {
		entry.summary.ExpiresAt = expiresAt.UTC().Format(time.RFC3339)
	} else {
		entry.summary.ExpiresAt = ""
	}

	if state == contract.AuthStateAuthorized && authRes != nil {
		// Release lock during disk write & supervisor hot start.
		m.mu.Unlock()
		summary, persistErr := m.completeAuthorized(ctx, authRes, label, apiID, apiHashCopy)
		m.mu.Lock()
		entry.closeAndZeroSecrets()
		entry.terminalAt = m.now()
		if persistErr != nil {
			entry.summary.State = contract.AuthStateFailed
			entry.summary.Code = errorCodeOrDefault(persistErr, "persist_failed")
			entry.summary.Error = persistErr.Error()
		} else {
			entry.summary.Account = summary
			entry.summary.QRURI = ""
			entry.summary.ExpiresAt = ""
		}
	}
	return entry.summary, nil
}

// CancelFlow cancels and cleans up an active login flow.
func (m *LoginFlowManager) CancelFlow(flowID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry, ok := m.flows[flowID]; ok {
		entry.closeAndZeroSecrets()
		delete(m.flows, flowID)
	}
}

// StartPhone begins a phone + verification code login flow (including M9 email states).
func (m *LoginFlowManager) StartPhone(ctx context.Context, req AuthPhoneStartRequest) (contract.AuthFlowResponse, error) {
	phone := strings.TrimSpace(req.Phone)
	if phone == "" {
		return contract.AuthFlowResponse{}, &config.Error{
			Code:    "invalid_argument",
			Message: "phone is required",
		}
	}
	apiID, apiHash, proxyCfg, err := m.resolveAPICredentials(req.APIID, req.APIHash)
	if err != nil {
		return contract.AuthFlowResponse{}, err
	}

	now := m.now()
	m.mu.Lock()
	m.gcLocked(now)
	// M4: Atomically reserve a concurrency slot BEFORE unlocking to dial Telegram.
	if m.activeCountLocked()+m.pendingSlots >= maxConcurrentAuthFlows {
		m.mu.Unlock()
		return contract.AuthFlowResponse{}, &config.Error{
			Code:    "too_many_auth_flows",
			Message: fmt.Sprintf("maximum of %d concurrent login flows reached", maxConcurrentAuthFlows),
		}
	}
	m.pendingSlots++
	driver := m.driver
	m.mu.Unlock()

	slotReleased := false
	releaseSlot := func() {
		if slotReleased {
			return
		}
		slotReleased = true
		m.mu.Lock()
		m.pendingSlots--
		m.mu.Unlock()
	}
	defer releaseSlot()

	flowID := newAuthSessionID("auth_phone")
	phoneSess, err := driver.StartPhone(ctx, apiID, apiHash, phone, proxyCfg)
	if err != nil {
		// M5: Startup/connect failure returns ok=false so plugin wizard displays concrete failure.
		return contract.AuthFlowResponse{
			OK:            false,
			AuthSessionID: flowID,
			State:         contract.AuthStateFailed,
			Code:          "phone_start_failed",
			Error:         err.Error(),
		}, nil
	}

	step, stepErr := phoneSess.Start(ctx)
	if stepErr != nil {
		_ = phoneSess.Close()
		return contract.AuthFlowResponse{
			OK:            false,
			AuthSessionID: flowID,
			State:         contract.AuthStateFailed,
			Code:          classifyAuthRPCError(stepErr, "phone_send_code_failed"),
			Error:         stepErr.Error(),
		}, nil
	}

	entry := &loginFlowEntry{
		id:           flowID,
		kind:         "phone",
		label:        strings.TrimSpace(req.Label),
		apiID:        apiID,
		apiHashBytes: []byte(apiHash),
		createdAt:    now,
		lastActiveAt: now,
		phoneSess:    phoneSess,
		summary: contract.AuthFlowResponse{
			OK:                 true,
			AuthSessionID:      flowID,
			State:              step.State,
			CodeType:           step.CodeType,
			ResendAfterSeconds: step.ResendAfterSeconds,
			PasswordHint:       step.PasswordHint,
			Code:               step.FailureCode,
			Error:              step.FailureMessage,
		},
	}

	if step.State == contract.AuthStateAuthorized && step.Authorized != nil {
		summary, persistErr := m.completeAuthorized(ctx, step.Authorized, entry.label, entry.apiID, string(entry.apiHashBytes))
		entry.closeAndZeroSecrets()
		entry.terminalAt = m.now()
		if persistErr != nil {
			entry.summary.State = contract.AuthStateFailed
			entry.summary.Code = errorCodeOrDefault(persistErr, "persist_failed")
			entry.summary.Error = persistErr.Error()
		} else {
			entry.summary.Account = summary
		}
	} else if entry.isTerminal() {
		entry.closeAndZeroSecrets()
		entry.terminalAt = m.now()
	}

	m.mu.Lock()
	if !slotReleased {
		slotReleased = true
		m.pendingSlots--
	}
	m.flows[flowID] = entry
	resp := entry.summary
	m.mu.Unlock()
	return resp, nil
}

// SubmitPhoneCode submits a phone or email verification code (M9: handles WaitCode and WaitEmailCode transparently).
func (m *LoginFlowManager) SubmitPhoneCode(ctx context.Context, flowID, code string) (contract.AuthFlowResponse, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return contract.AuthFlowResponse{}, &config.Error{Code: "invalid_argument", Message: "code is required"}
	}

	now := m.now()
	m.mu.Lock()
	m.gcLocked(now)
	entry, ok := m.flows[flowID]
	if !ok || entry.summary.State == contract.AuthStateExpired {
		m.mu.Unlock()
		// M5: Phone code endpoint uses Appendix B.2 phone state enum (ok:true, state:"failed", code:"session_expired").
		return contract.AuthFlowResponse{
			OK:            true,
			AuthSessionID: flowID,
			State:         contract.AuthStateFailed,
			Code:          "session_expired",
			Error:         "login session expired; please sign in again",
		}, nil
	}
	if entry.isTerminal() || entry.phoneSess == nil {
		resp := entry.summary
		m.mu.Unlock()
		return resp, nil
	}
	entry.lastActiveAt = now
	phoneSess := entry.phoneSess
	label := entry.label
	apiID := entry.apiID
	apiHashCopy := string(entry.apiHashBytes)
	m.mu.Unlock()

	step, err := phoneSess.SubmitCode(ctx, code)

	m.mu.Lock()
	defer m.mu.Unlock()
	entry, stillThere := m.flows[flowID]
	// M4/M5: If sweeper/cancel terminated the flow while RPC was in flight, NEVER revert it to an active state.
	if !stillThere || entry.summary.State == contract.AuthStateExpired {
		return contract.AuthFlowResponse{
			OK:            true,
			AuthSessionID: flowID,
			State:         contract.AuthStateFailed,
			Code:          "session_expired",
			Error:         "login session expired; please sign in again",
		}, nil
	}
	if entry.isTerminal() {
		return entry.summary, nil
	}
	if err != nil {
		if errors.Is(err, errAuthCodeInvalid) {
			entry.attempts++
			if entry.attempts >= maxAuthAttempts {
				entry.summary.State = contract.AuthStateFailed
				entry.summary.Code = "too_many_attempts"
				entry.summary.Error = "too many invalid verification code attempts"
				entry.terminalAt = m.now()
				entry.closeAndZeroSecrets()
				return entry.summary, nil
			}
			// Keep flow alive for retry!
			entry.summary.State = contract.AuthStateNeedCode
			entry.summary.Code = "code_invalid"
			entry.summary.Error = "verification code is invalid"
			return entry.summary, nil
		}
		entry.summary.State = contract.AuthStateFailed
		entry.summary.Code = classifyAuthRPCError(err, "code_submit_failed")
		entry.summary.Error = err.Error()
		entry.terminalAt = m.now()
		entry.closeAndZeroSecrets()
		return entry.summary, nil
	}

	entry.summary.State = step.State
	entry.summary.CodeType = step.CodeType
	entry.summary.ResendAfterSeconds = step.ResendAfterSeconds
	entry.summary.PasswordHint = step.PasswordHint
	entry.summary.Code = step.FailureCode
	entry.summary.Error = step.FailureMessage

	if step.State == contract.AuthStateAuthorized && step.Authorized != nil {
		m.mu.Unlock()
		summary, persistErr := m.completeAuthorized(ctx, step.Authorized, label, apiID, apiHashCopy)
		m.mu.Lock()
		entry.closeAndZeroSecrets()
		entry.terminalAt = m.now()
		if persistErr != nil {
			entry.summary.State = contract.AuthStateFailed
			entry.summary.Code = errorCodeOrDefault(persistErr, "persist_failed")
			entry.summary.Error = persistErr.Error()
		} else {
			entry.summary.Account = summary
		}
	} else if entry.isTerminal() {
		entry.closeAndZeroSecrets()
		entry.terminalAt = m.now()
	}
	return entry.summary, nil
}

// ResendPhoneCode requests Telegram to resend the verification code via the next available delivery channel.
func (m *LoginFlowManager) ResendPhoneCode(ctx context.Context, flowID string) (contract.AuthFlowResponse, error) {
	now := m.now()
	m.mu.Lock()
	m.gcLocked(now)
	entry, ok := m.flows[flowID]
	if !ok || entry.summary.State == contract.AuthStateExpired {
		m.mu.Unlock()
		// M5: Phone resend endpoint returns Appendix B.2 flow state (ok:true, state:"failed", code:"session_expired")
		// so the plugin wizard resets the phone form without showing a "code resent" toast.
		return contract.AuthFlowResponse{
			OK:            true,
			AuthSessionID: flowID,
			State:         contract.AuthStateFailed,
			Code:          "session_expired",
			Error:         "login session expired; please sign in again",
		}, nil
	}
	if entry.isTerminal() || entry.phoneSess == nil {
		resp := entry.summary
		m.mu.Unlock()
		return resp, nil
	}
	entry.lastActiveAt = now
	phoneSess := entry.phoneSess
	m.mu.Unlock()

	step, err := phoneSess.ResendCode(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()
	entry, stillThere := m.flows[flowID]
	// M4/M5: If sweeper/cancel terminated the flow while RPC was in flight, NEVER revert it to need_code.
	if !stillThere || entry.summary.State == contract.AuthStateExpired {
		return contract.AuthFlowResponse{
			OK:            true,
			AuthSessionID: flowID,
			State:         contract.AuthStateFailed,
			Code:          "session_expired",
			Error:         "login session expired; please sign in again",
		}, nil
	}
	if entry.isTerminal() {
		return entry.summary, nil
	}
	if err != nil {
		// Keep flow alive on cannot-resend (e.g. cooldown not elapsed yet).
		entry.summary.Code = classifyAuthRPCError(err, "resend_unavailable")
		entry.summary.Error = err.Error()
		return entry.summary, nil
	}
	entry.summary.State = step.State
	entry.summary.CodeType = step.CodeType
	entry.summary.ResendAfterSeconds = step.ResendAfterSeconds
	entry.summary.Code = step.FailureCode
	entry.summary.Error = step.FailureMessage
	if entry.isTerminal() {
		entry.closeAndZeroSecrets()
		entry.terminalAt = m.now()
	}
	return entry.summary, nil
}

// Submit2FAPassword submits a 2FA SRP password for either a QR or phone login flow.
func (m *LoginFlowManager) Submit2FAPassword(ctx context.Context, flowID, password string) (contract.AuthFlowResponse, error) {
	if password == "" {
		return contract.AuthFlowResponse{}, &config.Error{Code: "invalid_argument", Message: "password is required"}
	}

	now := m.now()
	m.mu.Lock()
	m.gcLocked(now)
	entry, ok := m.flows[flowID]
	if !ok {
		m.mu.Unlock()
		return contract.AuthFlowResponse{
			OK:            true,
			AuthSessionID: flowID,
			State:         contract.AuthStateExpired,
			Code:          "auth_flow_not_found",
			Error:         "login flow not found or expired",
		}, nil
	}
	if entry.isTerminal() {
		resp := entry.summary
		m.mu.Unlock()
		return resp, nil
	}
	entry.lastActiveAt = now
	kind := entry.kind
	qrSess := entry.qrSess
	phoneSess := entry.phoneSess
	label := entry.label
	apiID := entry.apiID
	apiHashCopy := string(entry.apiHashBytes)
	m.mu.Unlock()

	var (
		authRes *AuthorizedUserResult
		err     error
	)
	switch {
	case kind == "qr" && qrSess != nil:
		authRes, err = qrSess.SubmitPassword(ctx, password)
	case kind == "phone" && phoneSess != nil:
		var step PhoneStepResult
		step, err = phoneSess.SubmitPassword(ctx, password)
		if err == nil {
			authRes = step.Authorized
			if authRes == nil && step.State == contract.AuthStateFailed {
				err = errors.New(step.FailureMessage)
			}
		}
	default:
		return contract.AuthFlowResponse{
			OK:            true,
			AuthSessionID: flowID,
			State:         contract.AuthStateFailed,
			Code:          "wrong_state",
			Error:         "login flow is not awaiting a 2FA password",
		}, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	entry, stillThere := m.flows[flowID]
	// M4: If sweeper/cancel terminated the flow while 2FA RPC was in flight, NEVER revert it to need_password.
	if !stillThere {
		return contract.AuthFlowResponse{OK: false, AuthSessionID: flowID, State: contract.AuthStateExpired, Code: "auth_flow_expired", Error: "login session expired; please sign in again"}, nil
	}
	if entry.isTerminal() {
		return entry.summary, nil
	}
	if err != nil {
		if errors.Is(err, errAuthPasswordInvalid) {
			entry.attempts++
			if entry.attempts >= maxAuthAttempts {
				entry.summary.State = contract.AuthStateFailed
				entry.summary.Code = "too_many_attempts"
				entry.summary.Error = "too many invalid two-factor password attempts"
				entry.terminalAt = m.now()
				entry.closeAndZeroSecrets()
				return entry.summary, nil
			}
			// Keep flow alive for retry!
			entry.summary.State = contract.AuthStateNeedPassword
			entry.summary.Code = "password_invalid"
			entry.summary.Error = "incorrect two-factor password"
			return entry.summary, nil
		}
		entry.summary.State = contract.AuthStateFailed
		entry.summary.Code = classifyAuthRPCError(err, "password_failed")
		entry.summary.Error = err.Error()
		entry.terminalAt = m.now()
		entry.closeAndZeroSecrets()
		return entry.summary, nil
	}

	m.mu.Unlock()
	summary, persistErr := m.completeAuthorized(ctx, authRes, label, apiID, apiHashCopy)
	m.mu.Lock()
	entry.closeAndZeroSecrets()
	entry.terminalAt = m.now()
	if persistErr != nil {
		entry.summary.State = contract.AuthStateFailed
		entry.summary.Code = errorCodeOrDefault(persistErr, "persist_failed")
		entry.summary.Error = persistErr.Error()
	} else {
		entry.summary.State = contract.AuthStateAuthorized
		entry.summary.Account = summary
		entry.summary.Code = ""
		entry.summary.Error = ""
		entry.summary.QRURI = ""
		entry.summary.ExpiresAt = ""
	}
	return entry.summary, nil
}

// ImportTelethonSession decodes and verifies a Telethon StringSession, rejects bots,
// atomically persists credentials/session/accounts, and hot-starts the user account.
func (m *LoginFlowManager) ImportTelethonSession(ctx context.Context, req TelethonImportRequest) (TelethonImportResponse, error) {
	ss := strings.TrimSpace(req.StringSession)
	if ss == "" {
		return TelethonImportResponse{}, &config.Error{Code: "invalid_argument", Message: "stringSession is required"}
	}
	apiID, apiHash, proxyCfg, err := m.resolveAPICredentials(req.APIID, req.APIHash)
	if err != nil {
		return TelethonImportResponse{}, err
	}

	m.mu.Lock()
	driver := m.driver
	m.mu.Unlock()

	authRes, err := driver.ImportTelethon(ctx, apiID, apiHash, ss, proxyCfg)
	if err != nil {
		return TelethonImportResponse{}, err
	}
	summary, err := m.completeAuthorized(ctx, authRes, strings.TrimSpace(req.Label), apiID, apiHash)
	if err != nil {
		return TelethonImportResponse{}, err
	}
	return TelethonImportResponse{
		OK:      true,
		Account: summary,
		Warning: TelethonImportWarning,
	}, nil
}

// completeAuthorized verifies non-Bot & bound_tg_id, atomically persists session.json +
// credentials.json + accounts.json + account_meta, and hot-starts the account in AccountSupervisor.
func (m *LoginFlowManager) completeAuthorized(ctx context.Context, res *AuthorizedUserResult, label string, apiID int, apiHash string) (*contract.AccountSummary, error) {
	if res == nil || res.User.ID <= 0 {
		return nil, &config.Error{Code: "invalid_session", Message: "authorized session returned empty user profile"}
	}
	if res.IsBot {
		return nil, &config.Error{
			Code:    config.ErrCodeAccountConflict,
			Message: "bot sessions cannot be imported as user MTProto accounts",
		}
	}

	accountID := fmt.Sprintf("user:%d", res.User.ID)
	if label == "" {
		label = res.User.DisplayName("")
		if label == "" {
			label = accountID
		}
	}

	lock, err := m.layout.AcquireCredentialsLock(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Unlock() }()

	if _, err := m.layout.EnsureAccountDirs(accountID); err != nil {
		return nil, err
	}

	// Enforce bound_tg_id immutability on BOTH credentials.json AND accounts.json BEFORE any disk write!
	var credGen int64
	if existingCreds, err := m.layout.LoadCredentials(accountID); err == nil {
		if existingCreds.BoundTGID != 0 && existingCreds.BoundTGID != res.User.ID {
			return nil, &config.Error{
				Code:    config.ErrCodeAccountConflict,
				Message: fmt.Sprintf("bound_tg_id mismatch: existing %d vs new %d", existingCreds.BoundTGID, res.User.ID),
			}
		}
		credGen = existingCreds.Generation
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	accs, err := m.layout.LoadAccounts()
	if err != nil {
		return nil, err
	}
	for i := range accs.Accounts {
		if accs.Accounts[i].ID == accountID {
			if accs.Accounts[i].BoundTGID != 0 && accs.Accounts[i].BoundTGID != res.User.ID {
				return nil, &config.Error{
					Code:    config.ErrCodeAccountConflict,
					Message: fmt.Sprintf("bound_tg_id conflict for %s", accountID),
				}
			}
			break
		}
	}

	// Atomically write session.json (0600) first after all binding checks passed.
	if len(res.SessionBytes) > 0 {
		sessPath, err := m.layout.SessionFilePath(accountID)
		if err != nil {
			return nil, err
		}
		if err := config.WriteAtomic(sessPath, res.SessionBytes, config.FilePerm); err != nil {
			return nil, err
		}
	}

	now := m.now().UTC()
	bID, bHash, hasBuiltin := config.BuiltinAPICredentials()
	usingBuiltin := hasBuiltin && apiID == bID && apiHash == bHash
	persistAPIID := apiID
	persistAPIHash := apiHash
	if usingBuiltin {
		// Never persist build-time XOR credentials in plaintext to disk (S7).
		persistAPIID = 0
		persistAPIHash = ""
	}
	if err := m.layout.SaveCredentialsLocked(accountID, credGen, &config.CredentialsFile{
		AccountID:   accountID,
		AccountType: contract.AccountTypeUser,
		BoundTGID:   res.User.ID,
		Engine:      contract.EngineMTProtoUser,
		APIID:       persistAPIID,
		APIHash:     persistAPIHash,
		UpdatedAt:   now,
	}); err != nil {
		return nil, err
	}

	if !usingBuiltin {
		if accs.DefaultAPIID == 0 && apiID > 0 {
			accs.DefaultAPIID = apiID
		}
		if accs.DefaultAPIHash == "" && apiHash != "" {
			accs.DefaultAPIHash = apiHash
		}
	}

	updated := false
	for i := range accs.Accounts {
		if accs.Accounts[i].ID == accountID {
			accs.Accounts[i].Label = label
			accs.Accounts[i].Enabled = true
			accs.Accounts[i].Engine = contract.EngineMTProtoUser
			accs.Accounts[i].UpdatedAt = now
			updated = true
			break
		}
	}
	if !updated {
		accs.Accounts = append(accs.Accounts, config.AccountEntry{
			ID:          accountID,
			AccountType: contract.AccountTypeUser,
			Engine:      contract.EngineMTProtoUser,
			Label:       label,
			Enabled:     true,
			BoundTGID:   res.User.ID,
			CreatedAt:   now,
			UpdatedAt:   now,
		})
	}
	if err := m.layout.SaveAccountsLocked(accs.Generation, accs); err != nil {
		return nil, err
	}

	// Persist account_meta in SQLite so offline/immediate status reflects profile immediately.
	if dbPath, err := m.layout.DBPath(accountID); err == nil {
		if st, err := store.Open(ctx, dbPath); err == nil {
			_ = st.UpsertAccountMeta(ctx, store.AccountMeta{
				AccountID:   accountID,
				BoundTGID:   res.User.ID,
				IsBot:       false,
				Username:    res.User.Username,
				FirstName:   res.User.FirstName,
				LastName:    res.User.LastName,
				PhoneMasked: res.User.PhoneMasked,
				UpdatedAt:   now.UnixMilli(),
			})
			_ = st.Close()
		}
	}

	if m.supervisor != nil {
		_ = m.supervisor.StopAccount(accountID)
		if startErr := m.supervisor.StartAccount(accountID); startErr != nil {
			m.logger.Warn().Err(startErr).Str("account_id", accountID).Msg("user account saved but initial hot-start returned warning")
		}
		summaries, _, _ := m.supervisor.Summaries(ctx)
		for i := range summaries {
			if summaries[i].ID == accountID {
				cp := summaries[i]
				return &cp, nil
			}
		}
	}

	return &contract.AccountSummary{
		ID:              accountID,
		AccountType:     contract.AccountTypeUser,
		Engine:          contract.EngineMTProtoUser,
		DisplayName:     label,
		Username:        res.User.Username,
		PhoneMasked:     res.User.PhoneMasked,
		DCID:            res.User.DCID,
		ConnectionState: contract.ConnectionStateStopped,
		Enabled:         true,
		MediaQuotaBytes: contract.DefaultMediaQuotaBytes,
	}, nil
}

func errorCodeOrDefault(err error, fallback string) string {
	if c := config.CodeOf(err); c != "" {
		return c
	}
	return fallback
}

func classifyAuthRPCError(err error, fallback string) string {
	if err == nil {
		return ""
	}
	switch {
	case tgerr.Is(err, "PHONE_CODE_INVALID", "EMAIL_INVALID", "CODE_INVALID"):
		return "code_invalid"
	case tgerr.Is(err, "PHONE_CODE_EXPIRED"):
		return "code_expired"
	case tgerr.Is(err, "PASSWORD_HASH_INVALID"):
		return "password_invalid"
	case tgerr.Is(err, "PHONE_NUMBER_BANNED"):
		return "phone_banned"
	case tgerr.Is(err, "PHONE_NUMBER_INVALID"):
		return "phone_invalid"
	case errors.Is(err, auth.ErrCannotResend):
		return "resend_not_ready"
	case errors.Is(err, errAuthCodeExpired):
		return "code_expired"
	default:
		if _, ok := tgerr.AsFloodWait(err); ok {
			return "flood_wait"
		}
		return fallback
	}
}

// --- Real gotd/td AuthDriver Implementation ---

type gotdAuthDriver struct {
	logger zerolog.Logger
}

func (d *gotdAuthDriver) newTempClient(ctx context.Context, apiID int, apiHash string, proxyCfg config.ProxyConfig, storage *session.StorageMemory, handler telegram.UpdateHandler) (*telegram.Client, context.CancelFunc, <-chan error, error) {
	resolver, err := mtproto.BuildResolver(proxyCfg)
	if err != nil {
		return nil, nil, nil, err
	}
	client := telegram.NewClient(apiID, apiHash, telegram.Options{
		Device:         mtproto.DefaultDeviceConfig(),
		Resolver:       resolver,
		DCList:         mtproto.DefaultDCList(),
		SessionStorage: storage,
		UpdateHandler:  handler,
		NoUpdates:      handler == nil,
	})
	runCtx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- client.Run(runCtx, func(cCtx context.Context) error {
			close(ready)
			<-cCtx.Done()
			return nil
		})
	}()
	select {
	case <-ready:
		return client, cancel, errCh, nil
	case err := <-errCh:
		cancel()
		return nil, nil, nil, fmt.Errorf("connect temporary MTProto client: %w", err)
	case <-ctx.Done():
		cancel()
		return nil, nil, nil, ctx.Err()
	}
}

func (d *gotdAuthDriver) StartQR(ctx context.Context, apiID int, apiHash string, proxyCfg config.ProxyConfig) (QRLoginSession, error) {
	storage := &session.StorageMemory{}
	dispatcher := tg.NewUpdateDispatcher()
	loggedIn := qrlogin.OnLoginToken(&dispatcher)
	client, cancel, _, err := d.newTempClient(ctx, apiID, apiHash, proxyCfg, storage, dispatcher)
	if err != nil {
		return nil, err
	}
	qr := qrlogin.NewQR(client.API(), apiID, apiHash, qrlogin.Options{
		Migrate: client.MigrateTo,
	})
	return &gotdQRSession{
		client:   client,
		api:      client.API(),
		apiID:    apiID,
		apiHash:  apiHash,
		storage:  storage,
		qr:       qr,
		loggedIn: loggedIn,
		cancel:   cancel,
		now:      time.Now,
	}, nil
}

type gotdQRSession struct {
	client   *telegram.Client
	api      *tg.Client
	apiID    int
	apiHash  string
	storage  *session.StorageMemory
	qr       qrlogin.QR
	loggedIn qrlogin.LoggedIn
	cancel   context.CancelFunc
	now      func() time.Time

	mu           sync.Mutex
	hasToken     bool
	curURI       string
	curExpiresAt time.Time
	needPassword bool
	passwordHint string
}

func (s *gotdQRSession) clockNow() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *gotdQRSession) rawAPI() *tg.Client {
	if s.api != nil {
		return s.api
	}
	return s.client.API()
}

func (s *gotdQRSession) Poll(ctx context.Context) (string, string, time.Time, string, *AuthorizedUserResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.needPassword {
		return contract.AuthStateNeedPassword, "", time.Time{}, s.passwordHint, nil, nil
	}

	// Non-blocking check of UpdateLoginToken latch.
	signaled := false
	if s.loggedIn != nil {
		select {
		case <-s.loggedIn:
			signaled = true
		default:
		}
	}

	// M5: Reuse current valid QR token when neither UpdateLoginToken fired nor curExpiresAt elapsed,
	// avoiding rotating the QR code on every frontend poll!
	if !signaled && s.hasToken && s.clockNow().Before(s.curExpiresAt) {
		return contract.AuthStatePendingScan, s.curURI, s.curExpiresAt, "", nil, nil
	}

	res, err := s.qr.ExportResult(ctx)
	if err != nil {
		if tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
			hint := ""
			if pwd, pErr := s.rawAPI().AccountGetPassword(ctx); pErr == nil {
				hint = pwd.Hint
			}
			s.needPassword = true
			s.passwordHint = hint
			return contract.AuthStateNeedPassword, "", time.Time{}, hint, nil, nil
		}
		return "", "", time.Time{}, "", nil, err
	}

	switch {
	case res.Authorization != nil:
		authRes, err := extractAuthorizedUser(ctx, s.client, s.rawAPI(), s.storage)
		if err != nil {
			return "", "", time.Time{}, "", nil, err
		}
		return contract.AuthStateAuthorized, "", time.Time{}, "", authRes, nil

	case res.MigrateTo != nil:
		if err := s.client.MigrateTo(ctx, res.MigrateTo.DCID); err != nil {
			return "", "", time.Time{}, "", nil, err
		}
		_, err := s.rawAPI().AuthImportLoginToken(ctx, res.MigrateTo.Token)
		if err != nil {
			if tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
				hint := ""
				if pwd, pErr := s.rawAPI().AccountGetPassword(ctx); pErr == nil {
					hint = pwd.Hint
				}
				s.needPassword = true
				s.passwordHint = hint
				return contract.AuthStateNeedPassword, "", time.Time{}, hint, nil, nil
			}
			return "", "", time.Time{}, "", nil, err
		}
		authRes, err := extractAuthorizedUser(ctx, s.client, s.rawAPI(), s.storage)
		if err != nil {
			return "", "", time.Time{}, "", nil, err
		}
		return contract.AuthStateAuthorized, "", time.Time{}, "", authRes, nil

	default:
		s.hasToken = true
		s.curURI = res.Token.URL()
		s.curExpiresAt = res.Token.Expires()
		return contract.AuthStatePendingScan, s.curURI, s.curExpiresAt, "", nil, nil
	}
}

func (s *gotdQRSession) SubmitPassword(ctx context.Context, password string) (*AuthorizedUserResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	authClient := auth.NewClient(s.rawAPI(), crypto.DefaultRand(), s.apiID, s.apiHash)
	if _, err := authClient.Password(ctx, password); err != nil {
		// M3: gotd auth.Client.Password converts PASSWORD_HASH_INVALID to sentinel auth.ErrPasswordInvalid!
		if errors.Is(err, auth.ErrPasswordInvalid) || tgerr.Is(err, "PASSWORD_HASH_INVALID") {
			return nil, errAuthPasswordInvalid
		}
		return nil, err
	}
	return extractAuthorizedUser(ctx, s.client, s.rawAPI(), s.storage)
}

func (s *gotdQRSession) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	return nil
}

func (d *gotdAuthDriver) StartPhone(ctx context.Context, apiID int, apiHash, phone string, proxyCfg config.ProxyConfig) (PhoneLoginSession, error) {
	storage := &session.StorageMemory{}
	client, cancel, _, err := d.newTempClient(ctx, apiID, apiHash, proxyCfg, storage, nil)
	if err != nil {
		return nil, err
	}
	authClient := auth.NewClient(client.API(), crypto.DefaultRand(), apiID, apiHash)
	sess := auth.NewSession(authClient, phone, auth.SessionOptions{})
	return &gotdPhoneSession{
		client:  client,
		api:     client.API(),
		storage: storage,
		sess:    sess,
		cancel:  cancel,
	}, nil
}

type gotdPhoneSession struct {
	client  *telegram.Client
	api     *tg.Client
	storage *session.StorageMemory
	sess    *auth.Session
	cancel  context.CancelFunc
	mu      sync.Mutex
}

func (s *gotdPhoneSession) rawAPI() *tg.Client {
	if s.api != nil {
		return s.api
	}
	if s.client != nil {
		return s.client.API()
	}
	return nil
}

func (s *gotdPhoneSession) Start(ctx context.Context) (PhoneStepResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.sess.Start(ctx)
	if err != nil {
		return PhoneStepResult{}, err
	}
	return s.translateState(ctx, st)
}

func (s *gotdPhoneSession) SubmitCode(ctx context.Context, code string) (PhoneStepResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		st  auth.State
		err error
	)
	// M9: Route WaitEmailCode to EmailCode() and WaitCode to Code() transparently.
	if _, isEmail := s.sess.State().(auth.WaitEmailCode); isEmail {
		st, err = s.sess.EmailCode(ctx, code)
	} else {
		st, err = s.sess.Code(ctx, code)
	}
	if err != nil {
		if tgerr.Is(err, "PHONE_CODE_INVALID", "EMAIL_INVALID", "CODE_INVALID") {
			return PhoneStepResult{}, errAuthCodeInvalid
		}
		if tgerr.Is(err, "PHONE_CODE_EXPIRED") {
			return PhoneStepResult{}, errAuthCodeExpired
		}
		return PhoneStepResult{}, err
	}
	return s.translateState(ctx, st)
}

func (s *gotdPhoneSession) ResendCode(ctx context.Context) (PhoneStepResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.sess.Resend(ctx, "")
	if err != nil {
		return PhoneStepResult{}, err
	}
	return s.translateState(ctx, st)
}

func (s *gotdPhoneSession) SubmitPassword(ctx context.Context, password string) (PhoneStepResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pwBytes := []byte(password)
	defer clear(pwBytes)
	st, err := s.sess.Password(ctx, auth.PasswordHashFor(pwBytes))
	if err != nil {
		// M3: gotd Session.Password returns auth.ErrPasswordInvalid on PASSWORD_HASH_INVALID!
		if errors.Is(err, auth.ErrPasswordInvalid) || tgerr.Is(err, "PASSWORD_HASH_INVALID") {
			return PhoneStepResult{}, errAuthPasswordInvalid
		}
		return PhoneStepResult{}, err
	}
	return s.translateState(ctx, st)
}

func (s *gotdPhoneSession) translateState(ctx context.Context, st auth.State) (PhoneStepResult, error) {
	switch v := st.(type) {
	case auth.WaitCode:
		codeType := contract.CodeTypeOther
		switch v.Type.(type) {
		case *tg.AuthSentCodeTypeApp:
			codeType = contract.CodeTypeApp
		case *tg.AuthSentCodeTypeSMS, *tg.AuthSentCodeTypeFragmentSMS, *tg.AuthSentCodeTypeFirebaseSMS:
			codeType = contract.CodeTypeSMS
		case *tg.AuthSentCodeTypeCall, *tg.AuthSentCodeTypeFlashCall, *tg.AuthSentCodeTypeMissedCall:
			codeType = contract.CodeTypeCall
		}
		resendSecs := 0
		if !v.ResendAfter.IsZero() {
			if d := time.Until(v.ResendAfter); d > 0 {
				resendSecs = int(d.Seconds())
			}
		}
		return PhoneStepResult{
			State:              contract.AuthStateNeedCode,
			CodeType:           codeType,
			ResendAfterSeconds: resendSecs,
		}, nil

	case auth.WaitEmailCode:
		// M9: WaitEmailCode reuses `ctl auth phone code` with codeType="email".
		return PhoneStepResult{
			State:    contract.AuthStateNeedCode,
			CodeType: contract.CodeTypeEmail,
		}, nil

	case auth.WaitEmailAddress:
		// M9: Terminal failed guiding user to QR login.
		return PhoneStepResult{
			State:          contract.AuthStateFailed,
			FailureCode:    "email_setup_required",
			FailureMessage: "Telegram requires binding a login email; please sign in via QR code",
		}, nil

	case auth.WaitPayment:
		// M9: Terminal failed guiding user to QR login.
		return PhoneStepResult{
			State:          contract.AuthStateFailed,
			FailureCode:    "sms_payment_required",
			FailureMessage: "Telegram requires SMS payment verification; please sign in via QR code",
		}, nil

	case auth.WaitRegistration:
		// M9: Terminal failed guiding user to QR login.
		return PhoneStepResult{
			State:          contract.AuthStateFailed,
			FailureCode:    "account_not_registered",
			FailureMessage: "Phone number is not registered on Telegram; please sign in via QR code",
		}, nil

	case auth.WaitPassword:
		return PhoneStepResult{
			State:        contract.AuthStateNeedPassword,
			PasswordHint: v.Hint,
		}, nil

	case auth.Ready:
		authRes, err := extractAuthorizedUser(ctx, s.client, s.rawAPI(), s.storage)
		if err != nil {
			return PhoneStepResult{}, err
		}
		return PhoneStepResult{
			State:      contract.AuthStateAuthorized,
			Authorized: authRes,
		}, nil

	default:
		return PhoneStepResult{
			State:          contract.AuthStateFailed,
			FailureCode:    "unexpected_auth_state",
			FailureMessage: fmt.Sprintf("unexpected auth state %T", st),
		}, nil
	}
}

func (s *gotdPhoneSession) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	return nil
}

func (d *gotdAuthDriver) ImportTelethon(ctx context.Context, apiID int, apiHash, stringSession string, proxyCfg config.ProxyConfig) (*AuthorizedUserResult, error) {
	data, err := session.TelethonSession(stringSession)
	if err != nil {
		return nil, &config.Error{
			Code:    "invalid_argument",
			Message: "invalid Telethon StringSession",
			Err:     err,
		}
	}
	storage := &session.StorageMemory{}
	loader := session.Loader{Storage: storage}
	if err := loader.Save(ctx, data); err != nil {
		return nil, err
	}

	// Connect temporary client to hydrate tg.Config / server salt and verify Self() is a non-Bot user.
	client, cancel, _, err := d.newTempClient(ctx, apiID, apiHash, proxyCfg, storage, nil)
	if err != nil {
		return nil, err
	}
	defer cancel()

	return extractAuthorizedUser(ctx, client, client.API(), storage)
}

func extractAuthorizedUser(ctx context.Context, client *telegram.Client, api *tg.Client, storage *session.StorageMemory) (*AuthorizedUserResult, error) {
	var (
		self *tg.User
		err  error
	)
	if client != nil {
		self, err = client.Self(ctx)
		if err != nil {
			return nil, fmt.Errorf("fetch authenticated Telegram profile: %w", err)
		}
	} else if api != nil {
		users, uErr := api.UsersGetUsers(ctx, []tg.InputUserClass{&tg.InputUserSelf{}})
		if uErr != nil {
			return nil, fmt.Errorf("fetch authenticated Telegram profile: %w", uErr)
		}
		for _, uc := range users {
			if u, ok := uc.(*tg.User); ok {
				self = u
				break
			}
		}
		if self == nil {
			return nil, errors.New("authenticated Telegram self profile not returned")
		}
	} else {
		return nil, errors.New("missing Telegram client/API for self profile lookup")
	}
	var rawBytes []byte
	dcID := 0
	if storage != nil {
		var loadErr error
		rawBytes, loadErr = storage.LoadSession(ctx)
		if loadErr != nil {
			return nil, fmt.Errorf("export authenticated session bytes: %w", loadErr)
		}
		if data, dErr := (&session.Loader{Storage: storage}).Load(ctx); dErr == nil && data != nil {
			dcID = data.DC
		}
	}
	return &AuthorizedUserResult{
		IsBot: self.Bot,
		User: mtproto.UserProfile{
			ID:          self.ID,
			Username:    self.Username,
			FirstName:   self.FirstName,
			LastName:    self.LastName,
			Phone:       self.Phone,
			PhoneMasked: mapper.MaskPhone(self.Phone),
			Premium:     self.Premium,
			DCID:        dcID,
		},
		SessionBytes: rawBytes,
	}, nil
}
