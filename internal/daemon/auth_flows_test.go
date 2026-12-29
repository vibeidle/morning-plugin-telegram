package daemon

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
)

type fakeQRSession struct {
	mu           sync.Mutex
	pollStep     int
	closed       bool
	passwordWant string
	authResult   *AuthorizedUserResult
}

func (f *fakeQRSession) Poll(_ context.Context) (string, string, time.Time, string, *AuthorizedUserResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pollStep++
	switch f.pollStep {
	case 1:
		return contract.AuthStatePendingScan, "tg://login?token=TESTQR1", time.Now().Add(30 * time.Second), "", nil, nil
	default:
		return contract.AuthStateNeedPassword, "", time.Time{}, "favorite city", nil, nil
	}
}

func (f *fakeQRSession) SubmitPassword(_ context.Context, password string) (*AuthorizedUserResult, error) {
	if password != f.passwordWant {
		return nil, errAuthPasswordInvalid
	}
	return f.authResult, nil
}

func (f *fakeQRSession) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

type fakePhoneSession struct {
	startStep  PhoneStepResult
	codeWant   string
	passWant   string
	authResult *AuthorizedUserResult
	closed     bool
}

func (f *fakePhoneSession) Start(_ context.Context) (PhoneStepResult, error) {
	return f.startStep, nil
}

func (f *fakePhoneSession) SubmitCode(_ context.Context, code string) (PhoneStepResult, error) {
	if code != f.codeWant {
		return PhoneStepResult{}, errAuthCodeInvalid
	}
	if f.passWant != "" {
		return PhoneStepResult{
			State:        contract.AuthStateNeedPassword,
			PasswordHint: "pet name",
		}, nil
	}
	return PhoneStepResult{
		State:      contract.AuthStateAuthorized,
		Authorized: f.authResult,
	}, nil
}

func (f *fakePhoneSession) ResendCode(_ context.Context) (PhoneStepResult, error) {
	return PhoneStepResult{
		State:              contract.AuthStateNeedCode,
		CodeType:           contract.CodeTypeSMS,
		ResendAfterSeconds: 45,
	}, nil
}

func (f *fakePhoneSession) SubmitPassword(_ context.Context, password string) (PhoneStepResult, error) {
	if password != f.passWant {
		return PhoneStepResult{}, errAuthPasswordInvalid
	}
	return PhoneStepResult{
		State:      contract.AuthStateAuthorized,
		Authorized: f.authResult,
	}, nil
}

func (f *fakePhoneSession) Close() error {
	f.closed = true
	return nil
}

type fakeAuthDriver struct {
	qrFactory       func() QRLoginSession
	phoneFactory    func(phone string) PhoneLoginSession
	telethonHandler func(ss string) (*AuthorizedUserResult, error)
}

func (d *fakeAuthDriver) StartQR(_ context.Context, _ int, _ string, _ config.ProxyConfig) (QRLoginSession, error) {
	return d.qrFactory(), nil
}
func (d *fakeAuthDriver) StartPhone(_ context.Context, _ int, _, phone string, _ config.ProxyConfig) (PhoneLoginSession, error) {
	return d.phoneFactory(phone), nil
}
func (d *fakeAuthDriver) ImportTelethon(_ context.Context, _ int, _, ss string, _ config.ProxyConfig) (*AuthorizedUserResult, error) {
	return d.telethonHandler(ss)
}

func TestLoginFlowManagerQRPhoneM9AttemptsConcurrencyAndTelethon(t *testing.T) {
	ctx := context.Background()
	layout := config.NewLayout(t.TempDir())
	if err := layout.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}

	authUser := &AuthorizedUserResult{
		User: mtproto.UserProfile{
			ID:          987654321,
			Username:    "alice",
			FirstName:   "Alice",
			LastName:    "Chen",
			Phone:       "+8613800131234",
			PhoneMasked: "+86***1234",
			DCID:        5,
		},
		SessionBytes: []byte(`{"Version":1,"Data":{"DC":5}}`),
	}

	var lastQR *fakeQRSession
	mgr := NewLoginFlowManager(layout, nil, zerolog.Nop())
	defer mgr.CloseAll()
	mgr.SetDriver(&fakeAuthDriver{
		qrFactory: func() QRLoginSession {
			lastQR = &fakeQRSession{passwordWant: "correct-2fa", authResult: authUser}
			return lastQR
		},
		phoneFactory: func(phone string) PhoneLoginSession {
			switch phone {
			case "+8610000000001": // M9 WaitEmailCode
				return &fakePhoneSession{
					startStep:  PhoneStepResult{State: contract.AuthStateNeedCode, CodeType: contract.CodeTypeEmail, ResendAfterSeconds: 60},
					codeWant:   "654321",
					authResult: authUser,
				}
			case "+8610000000002": // M9 WaitEmailAddress -> terminal failed
				return &fakePhoneSession{
					startStep: PhoneStepResult{State: contract.AuthStateFailed, FailureCode: "email_setup_required", FailureMessage: "bind email or use QR"},
				}
			case "+8610000000003": // M9 WaitPayment -> terminal failed
				return &fakePhoneSession{
					startStep: PhoneStepResult{State: contract.AuthStateFailed, FailureCode: "sms_payment_required", FailureMessage: "paid sms required"},
				}
			case "+8610000000004": // M9 WaitRegistration -> terminal failed
				return &fakePhoneSession{
					startStep: PhoneStepResult{State: contract.AuthStateFailed, FailureCode: "account_not_registered", FailureMessage: "not registered"},
				}
			default:
				return &fakePhoneSession{
					startStep:  PhoneStepResult{State: contract.AuthStateNeedCode, CodeType: contract.CodeTypeApp, ResendAfterSeconds: 60},
					codeWant:   "12345",
					passWant:   "secret-2fa",
					authResult: authUser,
				}
			}
		},
		telethonHandler: func(ss string) (*AuthorizedUserResult, error) {
			if ss == "bot-session" {
				return &AuthorizedUserResult{
					IsBot:        true,
					User:         mtproto.UserProfile{ID: 777777, Username: "some_bot"},
					SessionBytes: []byte(`{}`),
				}, nil
			}
			return authUser, nil
		},
	})

	// 1. QR login: pending_scan -> need_password -> wrong password stays alive -> right password authorizes & closes client!
	qrStart, err := mgr.StartQR(ctx, AuthQRStartRequest{APIID: 12345, APIHash: "synth_hash_123"})
	if err != nil || qrStart.State != contract.AuthStatePendingScan || qrStart.QRURI == "" {
		t.Fatalf("StartQR = (%+v, %v)", qrStart, err)
	}
	qrPoll, err := mgr.PollFlow(ctx, qrStart.AuthSessionID)
	if err != nil || qrPoll.State != contract.AuthStateNeedPassword || qrPoll.PasswordHint != "favorite city" {
		t.Fatalf("PollFlow(2FA) = (%+v, %v)", qrPoll, err)
	}
	bad2FA, err := mgr.Submit2FAPassword(ctx, qrStart.AuthSessionID, "wrong-pass")
	if err != nil || bad2FA.State != contract.AuthStateNeedPassword || bad2FA.Code != "password_invalid" {
		t.Fatalf("Submit2FAPassword(wrong) = (%+v, %v)", bad2FA, err)
	}
	good2FA, err := mgr.Submit2FAPassword(ctx, qrStart.AuthSessionID, "correct-2fa")
	if err != nil || good2FA.State != contract.AuthStateAuthorized || good2FA.Account == nil || good2FA.Account.ID != "user:987654321" {
		t.Fatalf("Submit2FAPassword(good) = (%+v, %v)", good2FA, err)
	}
	if !lastQR.closed {
		t.Fatal("expected temporary QR client to be closed immediately on terminal state")
	}

	// 2. M9 Email code flow: WaitEmailCode -> SubmitPhoneCode wrong (stays alive) -> right -> authorized.
	emailStart, err := mgr.StartPhone(ctx, AuthPhoneStartRequest{Phone: "+8610000000001", APIID: 12345, APIHash: "synth_hash_123"})
	if err != nil || emailStart.State != contract.AuthStateNeedCode || emailStart.CodeType != contract.CodeTypeEmail {
		t.Fatalf("StartPhone(email) = (%+v, %v)", emailStart, err)
	}
	badCode, err := mgr.SubmitPhoneCode(ctx, emailStart.AuthSessionID, "000000")
	if err != nil || badCode.State != contract.AuthStateNeedCode || badCode.Code != "code_invalid" {
		t.Fatalf("SubmitPhoneCode(wrong) = (%+v, %v)", badCode, err)
	}
	goodCode, err := mgr.SubmitPhoneCode(ctx, emailStart.AuthSessionID, "654321")
	if err != nil || goodCode.State != contract.AuthStateAuthorized {
		t.Fatalf("SubmitPhoneCode(good email) = (%+v, %v)", goodCode, err)
	}

	// 3. M9 Terminal unsupported states: WaitEmailAddress / WaitPayment / WaitRegistration.
	for _, tc := range []struct {
		phone string
		code  string
	}{
		{"+8610000000002", "email_setup_required"},
		{"+8610000000003", "sms_payment_required"},
		{"+8610000000004", "account_not_registered"},
	} {
		resp, err := mgr.StartPhone(ctx, AuthPhoneStartRequest{Phone: tc.phone, APIID: 12345, APIHash: "synth_hash_123"})
		if err != nil || resp.State != contract.AuthStateFailed || resp.Code != tc.code {
			t.Fatalf("StartPhone(%s) = (%+v, %v), want failed/%s", tc.phone, resp, err, tc.code)
		}
	}

	// 4. Max 5 wrong code attempts terminates flow with too_many_attempts.
	bruteStart, err := mgr.StartPhone(ctx, AuthPhoneStartRequest{Phone: "+8613900009999", APIID: 12345, APIHash: "synth_hash_123"})
	if err != nil {
		t.Fatalf("StartPhone(brute): %v", err)
	}
	for i := 1; i <= 4; i++ {
		r, err := mgr.SubmitPhoneCode(ctx, bruteStart.AuthSessionID, "bad")
		if err != nil || r.State != contract.AuthStateNeedCode || r.Code != "code_invalid" {
			t.Fatalf("attempt %d = (%+v, %v)", i, r, err)
		}
	}
	r5, err := mgr.SubmitPhoneCode(ctx, bruteStart.AuthSessionID, "bad")
	if err != nil || r5.State != contract.AuthStateFailed || r5.Code != "too_many_attempts" {
		t.Fatalf("attempt 5 = (%+v, %v), want failed/too_many_attempts", r5, err)
	}

	// 5. Max 4 concurrent active flows enforced.
	var activeIDs []string
	for i := 0; i < 4; i++ {
		r, err := mgr.StartQR(ctx, AuthQRStartRequest{APIID: 12345, APIHash: "synth_hash_123"})
		if err != nil {
			t.Fatalf("StartQR #%d: %v", i, err)
		}
		activeIDs = append(activeIDs, r.AuthSessionID)
	}
	if _, err := mgr.StartQR(ctx, AuthQRStartRequest{APIID: 12345, APIHash: "synth_hash_123"}); config.CodeOf(err) != "too_many_auth_flows" {
		t.Fatalf("expected 5th concurrent flow to fail with too_many_auth_flows, got %v", err)
	}
	for _, id := range activeIDs {
		mgr.CancelFlow(id)
	}

	// 6. Telethon StringSession import: rejects bot session; accepts user session with AUTH_KEY_DUPLICATED warning.
	if _, err := mgr.ImportTelethonSession(ctx, TelethonImportRequest{StringSession: "bot-session", APIID: 12345, APIHash: "synth_hash_123"}); config.CodeOf(err) != config.ErrCodeAccountConflict {
		t.Fatalf("expected bot Telethon import to fail with common.conflict, got %v", err)
	}
	impResp, err := mgr.ImportTelethonSession(ctx, TelethonImportRequest{StringSession: "1valid-session", APIID: 12345, APIHash: "synth_hash_123"})
	if err != nil || !impResp.OK || impResp.Account == nil || !strings.Contains(impResp.Warning, "AUTH_KEY_DUPLICATED") {
		t.Fatalf("ImportTelethonSession = (%+v, %v)", impResp, err)
	}
}

func testSRPAccountPassword(t *testing.T, hint string) *tg.AccountPassword {
	t.Helper()
	mustHex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatalf("decode hex: %v", err)
		}
		return b
	}
	algo := &tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{
		Salt1: mustHex("4D11FB6BEC38F9D2546BB0F61E4F1C99A1BC0DB8F0D5F35B1291B37B213123D7ED48F3C6794D495B"),
		Salt2: mustHex("A1B181AAFE88188680AE32860D60BB01"),
		G:     3,
		P: mustHex("C71CAEB9C6B1C9048E6C522F70F13F73980D40238E3E21C14934D037563D930F" +
			"48198A0AA7C14058229493D22530F4DBFA336F6E0AC925139543AED44CCE7C37" +
			"20FD51F69458705AC68CD4FE6B6B13ABDC9746512969328454F18FAF8C595F64" +
			"2477FE96BB2A941D5BCD1D4AC8CC49880708FA9B378E3C4F3A9060BEE67CF9A4" +
			"A4A695811051907E162753B56B0F6B410DBA74D8A84B2A14B3144E0EF1284754" +
			"FD17ED950D5965B4B9DD46582DB1178D169C6BC465B0D6FF9CA3928FEF5B9AE4" +
			"E418FC15E83EBEA0F87FA9FF5EED70050DED2849F47BF959D956850CE929851F" +
			"0D8115F635B105EE2E4E15D04B2454BF6F4FADF034B10403119CD8E3B92FCC5B"),
	}
	pwd := &tg.AccountPassword{
		HasPassword:   true,
		Hint:          hint,
		NewAlgo:       algo,
		NewSecureAlgo: &tg.SecurePasswordKdfAlgoPBKDF2HMACSHA512iter100000{},
		SRPID:         1,
	}
	pwd.SetCurrentAlgo(algo)
	pwd.SetSRPB(bytes.Repeat([]byte{0x02}, 256))
	return pwd
}

func TestRealGotdQRAndPhone2FAWrongPasswordKeepsFlowAliveM3(t *testing.T) {
	ctx := context.Background()
	layout := config.NewLayout(t.TempDir())
	if err := layout.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}

	makeStorage := func() *session.StorageMemory {
		st := &session.StorageMemory{}
		_ = st.StoreSession(ctx, []byte(`{"Version":1,"Data":{"DC":5}}`))
		return st
	}

	// Subtest 1: Real gotdQRSession (qrlogin + auth.Client.Password -> real auth.ErrPasswordInvalid!)
	t.Run("RealGotdQR2FARetryAndSuccess", func(t *testing.T) {
		var checkAttempts atomic.Int32
		inv := telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
			switch input.(type) {
			case *tg.AuthExportLoginTokenRequest:
				return tgerr.New(401, "SESSION_PASSWORD_NEEDED")
			case *tg.AccountGetPasswordRequest:
				if out, ok := output.(*tg.AccountPassword); ok {
					*out = *testSRPAccountPassword(t, "qr-hint")
				}
				return nil
			case *tg.AuthCheckPasswordRequest:
				n := checkAttempts.Add(1)
				if n <= 3 {
					return tgerr.New(400, "PASSWORD_HASH_INVALID")
				}
				if out, ok := output.(*tg.AuthAuthorizationBox); ok {
					out.Authorization = &tg.AuthAuthorization{
						User: &tg.User{ID: 987654321, Username: "alice", FirstName: "Alice", Phone: "8613800131234"},
					}
				}
				return nil
			case *tg.UsersGetUsersRequest:
				if out, ok := output.(*tg.UserClassVector); ok {
					out.Elems = []tg.UserClass{
						&tg.User{ID: 987654321, Username: "alice", FirstName: "Alice", Phone: "8613800131234"},
					}
				}
				return nil
			default:
				return fmt.Errorf("unexpected QR RPC %T", input)
			}
		})

		api := tg.NewClient(inv)
		qrSess := &gotdQRSession{
			api:     api,
			apiID:   12345,
			apiHash: "synth_hash_123",
			storage: makeStorage(),
			qr:      qrlogin.NewQR(api, 12345, "synth_hash_123", qrlogin.Options{}),
			now:     time.Now,
		}

		mgr := NewLoginFlowManager(layout, nil, zerolog.Nop())
		defer mgr.CloseAll()
		mgr.SetDriver(&fakeAuthDriver{
			qrFactory: func() QRLoginSession { return qrSess },
		})

		startResp, err := mgr.StartQR(ctx, AuthQRStartRequest{APIID: 12345, APIHash: "synth_hash_123"})
		if err != nil || startResp.State != contract.AuthStateNeedPassword || startResp.PasswordHint != "qr-hint" {
			t.Fatalf("StartQR = (%+v, %v), want need_password/qr-hint", startResp, err)
		}
		for i := 1; i <= 3; i++ {
			r, err := mgr.Submit2FAPassword(ctx, startResp.AuthSessionID, "wrong-pass")
			if err != nil || r.State != contract.AuthStateNeedPassword || r.Code != "password_invalid" {
				t.Fatalf("M3 QR attempt %d = (%+v, %v), want need_password/password_invalid", i, r, err)
			}
		}
		okResp, err := mgr.Submit2FAPassword(ctx, startResp.AuthSessionID, "right-pass")
		if err != nil || okResp.State != contract.AuthStateAuthorized || okResp.Account == nil || okResp.Account.ID != "user:987654321" {
			t.Fatalf("M3 QR attempt 4 (correct) = (%+v, %v), want authorized", okResp, err)
		}
	})

	// Subtest 2: Real gotdPhoneSession (auth.Session.Password -> real auth.ErrPasswordInvalid! 5th wrong terminates!)
	t.Run("RealGotdPhone2FAFourRetriesThenFifthTerminates", func(t *testing.T) {
		inv := telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
			switch input.(type) {
			case *tg.AuthSendCodeRequest:
				if out, ok := output.(*tg.AuthSentCodeBox); ok {
					out.SentCode = &tg.AuthSentCode{
						Type:          &tg.AuthSentCodeTypeApp{Length: 5},
						PhoneCodeHash: "hash123",
					}
				}
				return nil
			case *tg.AuthSignInRequest:
				return tgerr.New(401, "SESSION_PASSWORD_NEEDED")
			case *tg.AccountGetPasswordRequest:
				if out, ok := output.(*tg.AccountPassword); ok {
					*out = *testSRPAccountPassword(t, "phone-hint")
				}
				return nil
			case *tg.AuthCheckPasswordRequest:
				return tgerr.New(400, "PASSWORD_HASH_INVALID")
			default:
				return fmt.Errorf("unexpected phone RPC %T", input)
			}
		})

		api := tg.NewClient(inv)
		authClient := auth.NewClient(api, crypto.DefaultRand(), 12345, "synth_hash_123")
		phoneSess := &gotdPhoneSession{
			api:     api,
			storage: makeStorage(),
			sess:    auth.NewSession(authClient, "+8613800131234", auth.SessionOptions{}),
		}

		mgr := NewLoginFlowManager(layout, nil, zerolog.Nop())
		defer mgr.CloseAll()
		mgr.SetDriver(&fakeAuthDriver{
			phoneFactory: func(_ string) PhoneLoginSession { return phoneSess },
		})

		startResp, err := mgr.StartPhone(ctx, AuthPhoneStartRequest{Phone: "+8613800131234", APIID: 12345, APIHash: "synth_hash_123"})
		if err != nil || startResp.State != contract.AuthStateNeedCode {
			t.Fatalf("StartPhone = (%+v, %v)", startResp, err)
		}
		codeResp, err := mgr.SubmitPhoneCode(ctx, startResp.AuthSessionID, "12345")
		if err != nil || codeResp.State != contract.AuthStateNeedPassword || codeResp.PasswordHint != "phone-hint" {
			t.Fatalf("SubmitPhoneCode = (%+v, %v), want need_password/phone-hint", codeResp, err)
		}
		for i := 1; i <= 4; i++ {
			r, err := mgr.Submit2FAPassword(ctx, startResp.AuthSessionID, "bad-2fa")
			if err != nil || r.State != contract.AuthStateNeedPassword || r.Code != "password_invalid" {
				t.Fatalf("M3 phone 2FA attempt %d = (%+v, %v), want need_password/password_invalid", i, r, err)
			}
		}
		r5, err := mgr.Submit2FAPassword(ctx, startResp.AuthSessionID, "bad-2fa")
		if err != nil || r5.State != contract.AuthStateFailed || r5.Code != "too_many_attempts" {
			t.Fatalf("M3 phone 2FA attempt 5 = (%+v, %v), want failed/too_many_attempts", r5, err)
		}
	})
}

type barrierAuthDriver struct {
	mu            sync.Mutex
	entered       chan struct{}
	release       chan struct{}
	failDial      bool
	createdSesses []*notifyingQRSession
}

type notifyingQRSession struct {
	closedCh chan struct{}
	once     sync.Once
}

func (n *notifyingQRSession) Poll(_ context.Context) (string, string, time.Time, string, *AuthorizedUserResult, error) {
	return contract.AuthStatePendingScan, "tg://login?token=BARRIER", time.Now().Add(30 * time.Second), "", nil, nil
}
func (n *notifyingQRSession) SubmitPassword(_ context.Context, _ string) (*AuthorizedUserResult, error) {
	return nil, errAuthPasswordInvalid
}
func (n *notifyingQRSession) Close() error {
	n.once.Do(func() { close(n.closedCh) })
	return nil
}

func (b *barrierAuthDriver) StartQR(_ context.Context, _ int, _ string, _ config.ProxyConfig) (QRLoginSession, error) {
	if b.entered != nil {
		b.entered <- struct{}{}
	}
	if b.release != nil {
		<-b.release
	}
	if b.failDial {
		return nil, errors.New("synthetic dial refused")
	}
	s := &notifyingQRSession{closedCh: make(chan struct{})}
	b.mu.Lock()
	b.createdSesses = append(b.createdSesses, s)
	b.mu.Unlock()
	return s, nil
}
func (b *barrierAuthDriver) StartPhone(_ context.Context, _ int, _, _ string, _ config.ProxyConfig) (PhoneLoginSession, error) {
	if b.entered != nil {
		b.entered <- struct{}{}
	}
	if b.release != nil {
		<-b.release
	}
	if b.failDial {
		return nil, errors.New("synthetic dial refused")
	}
	return &fakePhoneSession{
		startStep: PhoneStepResult{State: contract.AuthStateNeedCode, CodeType: contract.CodeTypeApp},
	}, nil
}
func (b *barrierAuthDriver) ImportTelethon(_ context.Context, _ int, _, _ string, _ config.ProxyConfig) (*AuthorizedUserResult, error) {
	return nil, errors.New("unused")
}

func TestLoginFlowManagerConcurrencyLimitAndAutonomousSweeperM4(t *testing.T) {
	ctx := context.Background()
	layout := config.NewLayout(t.TempDir())
	if err := layout.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}

	// 1. Concurrent StartQR/StartPhone barrier test: 6 simultaneous requests -> strictly 4 admitted, 2 rejected!
	t.Run("ConcurrentSlotReservation", func(t *testing.T) {
		drv := &barrierAuthDriver{
			entered: make(chan struct{}, 10),
			release: make(chan struct{}),
		}
		mgr := NewLoginFlowManager(layout, nil, zerolog.Nop())
		defer mgr.CloseAll()
		mgr.SetDriver(drv)

		var (
			wg       sync.WaitGroup
			admitted atomic.Int32
			rejected atomic.Int32
		)
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				var err error
				if idx%2 == 0 {
					_, err = mgr.StartQR(ctx, AuthQRStartRequest{APIID: 12345, APIHash: "synth_hash"})
				} else {
					_, err = mgr.StartPhone(ctx, AuthPhoneStartRequest{Phone: "+8613800130001", APIID: 12345, APIHash: "synth_hash"})
				}
				if err == nil {
					admitted.Add(1)
				} else if config.CodeOf(err) == "too_many_auth_flows" {
					rejected.Add(1)
				} else {
					t.Errorf("unexpected error on goroutine %d: %v", idx, err)
				}
			}(i)
		}

		// Wait until all 4 allowed slots are inside driver dial, then release barrier.
		for i := 0; i < 4; i++ {
			select {
			case <-drv.entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for slot %d to enter driver", i)
			}
		}
		close(drv.release)
		wg.Wait()

		if admitted.Load() != 4 || rejected.Load() != 2 {
			t.Fatalf("M4 violation: admitted=%d rejected=%d, want (4, 2)", admitted.Load(), rejected.Load())
		}
	})

	// 2. Autonomous background sweeper closes idle flows, zeroes apiHashBytes, and purges terminal summary without any new requests!
	t.Run("AutonomousSweeperIdleAndTerminalCleanup", func(t *testing.T) {
		var clockUnix atomic.Int64
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		clockUnix.Store(base.UnixNano())

		mgr := newLoginFlowManagerWithOptions(layout, nil, zerolog.Nop(), func() time.Time {
			return time.Unix(0, clockUnix.Load()).UTC()
		}, 15*time.Millisecond)
		defer mgr.CloseAll()

		drv := &barrierAuthDriver{}
		mgr.SetDriver(drv)

		resp, err := mgr.StartQR(ctx, AuthQRStartRequest{APIID: 12345, APIHash: "secret_hash_must_zero"})
		if err != nil || !resp.OK {
			t.Fatalf("StartQR = (%+v, %v)", resp, err)
		}
		drv.mu.Lock()
		sess := drv.createdSesses[0]
		drv.mu.Unlock()

		// Advance clock past idle TTL (3m) WITHOUT calling any LoginFlowManager method!
		clockUnix.Store(base.Add(3*time.Minute + 5*time.Second).UnixNano())
		select {
		case <-sess.closedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("M4 violation: autonomous sweeper did not close idle QR client after 3m")
		}

		mgr.mu.Lock()
		entry, exists := mgr.flows[resp.AuthSessionID]
		apiHashLen := 0
		if exists {
			apiHashLen = len(entry.apiHashBytes)
		}
		mgr.mu.Unlock()
		if !exists || apiHashLen != 0 || entry.summary.State != contract.AuthStateExpired {
			t.Fatalf("M4 violation: expected expired flow with zeroed apiHashBytes, exists=%v hashLen=%d", exists, apiHashLen)
		}

		// Advance clock past 60s terminal retention -> entry must be autonomously removed!
		clockUnix.Store(base.Add(4*time.Minute + 10*time.Second).UnixNano())
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mgr.mu.Lock()
			_, stillThere := mgr.flows[resp.AuthSessionID]
			mgr.mu.Unlock()
			if !stillThere {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal("M4 violation: autonomous sweeper did not purge terminal flow summary after 60s")
	})
}

func TestLoginFlowStartFailureQRTokenReuseAndPhoneExpiredM5(t *testing.T) {
	ctx := context.Background()
	layout := config.NewLayout(t.TempDir())
	if err := layout.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}

	// 1. StartQR & StartPhone dial failures return OK: false, State: "failed", Code != "", Error != "" (and release slot).
	mgr := NewLoginFlowManager(layout, nil, zerolog.Nop())
	defer mgr.CloseAll()
	mgr.SetDriver(&barrierAuthDriver{failDial: true})

	qrFail, err := mgr.StartQR(ctx, AuthQRStartRequest{APIID: 12345, APIHash: "synth_hash"})
	if err != nil || qrFail.OK || qrFail.State != contract.AuthStateFailed || qrFail.Code == "" || qrFail.Error == "" {
		t.Fatalf("M5 StartQR failure = (%+v, %v), want ok=false state=failed", qrFail, err)
	}
	phoneFail, err := mgr.StartPhone(ctx, AuthPhoneStartRequest{Phone: "+8613800131234", APIID: 12345, APIHash: "synth_hash"})
	if err != nil || phoneFail.OK || phoneFail.State != contract.AuthStateFailed || phoneFail.Code == "" || phoneFail.Error == "" {
		t.Fatalf("M5 StartPhone failure = (%+v, %v), want ok=false state=failed", phoneFail, err)
	}

	// 2. Phone code & resend on expired/missing flow return OK: true, State: "failed", Code: "session_expired" (Appendix B.2).
	codeExp, err := mgr.SubmitPhoneCode(ctx, "auth_phone_missing", "12345")
	if err != nil || !codeExp.OK || codeExp.State != contract.AuthStateFailed || codeExp.Code != "session_expired" {
		t.Fatalf("M5 SubmitPhoneCode(missing) = (%+v, %v), want ok=true failed/session_expired", codeExp, err)
	}
	resendExp, err := mgr.ResendPhoneCode(ctx, "auth_phone_missing")
	if err != nil || !resendExp.OK || resendExp.State != contract.AuthStateFailed || resendExp.Code != "session_expired" {
		t.Fatalf("M5 ResendPhoneCode(missing) = (%+v, %v), want ok=true failed/session_expired", resendExp, err)
	}

	// 3. Real gotdQRSession.Poll reuses valid QR token without re-calling AuthExportLoginToken on every poll,
	//    rotates after expiry, and immediately refreshes when UpdateLoginToken fires!
	var (
		clockMu     sync.Mutex
		curNow      = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
		exportCalls atomic.Int32
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	inv := telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch input.(type) {
		case *tg.AuthExportLoginTokenRequest:
			n := exportCalls.Add(1)
			out := output.(*tg.AuthLoginTokenBox)
			if n <= 2 {
				out.LoginToken = &tg.AuthLoginToken{
					Expires: int(nowFn().Add(30 * time.Second).Unix()),
					Token:   []byte(fmt.Sprintf("tok-%d", n)),
				}
				return nil
			}
			out.LoginToken = &tg.AuthLoginTokenSuccess{
				Authorization: &tg.AuthAuthorization{
					User: &tg.User{ID: 987654321, Username: "alice", FirstName: "Alice"},
				},
			}
			return nil
		case *tg.UsersGetUsersRequest:
			out := output.(*tg.UserClassVector)
			out.Elems = []tg.UserClass{
				&tg.User{ID: 987654321, Username: "alice", FirstName: "Alice"},
			}
			return nil
		default:
			return fmt.Errorf("unexpected QR poll RPC %T", input)
		}
	})

	api := tg.NewClient(inv)
	dispatcher := tg.NewUpdateDispatcher()
	loggedIn := qrlogin.OnLoginToken(&dispatcher)
	stMem := &session.StorageMemory{}
	_ = stMem.StoreSession(ctx, []byte(`{"Version":1,"Data":{"DC":5}}`))
	qrSess := &gotdQRSession{
		api:      api,
		apiID:    12345,
		apiHash:  "synth_hash",
		storage:  stMem,
		qr:       qrlogin.NewQR(api, 12345, "synth_hash", qrlogin.Options{}),
		loggedIn: loggedIn,
		now:      nowFn,
	}

	st1, uri1, exp1, _, _, err := qrSess.Poll(ctx)
	if err != nil || st1 != contract.AuthStatePendingScan || uri1 == "" || exportCalls.Load() != 1 {
		t.Fatalf("Poll #1 = (%s, %s, %v, calls=%d, err=%v)", st1, uri1, exp1, exportCalls.Load(), err)
	}

	// Poll #2 before expiry -> MUST reuse cached QR URI with ZERO extra AuthExportLoginToken RPC!
	clockMu.Lock()
	curNow = curNow.Add(10 * time.Second)
	clockMu.Unlock()
	st2, uri2, exp2, _, _, err := qrSess.Poll(ctx)
	if err != nil || st2 != contract.AuthStatePendingScan || uri2 != uri1 || !exp2.Equal(exp1) || exportCalls.Load() != 1 {
		t.Fatalf("M5 violation: Poll #2 rotated QR prematurely: uri=(%q vs %q), calls=%d, err=%v", uri2, uri1, exportCalls.Load(), err)
	}

	// Poll #3 after expiry -> MUST refresh in the same flow (exportCalls=2, new URI)!
	clockMu.Lock()
	curNow = curNow.Add(25 * time.Second)
	clockMu.Unlock()
	st3, uri3, _, _, _, err := qrSess.Poll(ctx)
	if err != nil || st3 != contract.AuthStatePendingScan || uri3 == uri1 || exportCalls.Load() != 2 {
		t.Fatalf("M5 Poll #3 after expiry = (%s, %s, calls=%d, err=%v)", st3, uri3, exportCalls.Load(), err)
	}

	// Simulate Telegram UpdateLoginToken signal -> Poll #4 MUST immediately call ExportResult even before expiry and complete auth!
	if err := dispatcher.Handle(ctx, &tg.UpdateShort{Update: &tg.UpdateLoginToken{}}); err != nil {
		t.Fatalf("dispatch UpdateLoginToken: %v", err)
	}
	st4, _, _, _, authRes, err := qrSess.Poll(ctx)
	if err != nil || st4 != contract.AuthStateAuthorized || authRes == nil || authRes.User.ID != 987654321 || exportCalls.Load() != 3 {
		t.Fatalf("M5 Poll #4 after UpdateLoginToken = (%s, %+v, calls=%d, err=%v)", st4, authRes, exportCalls.Load(), err)
	}
}

type blockingPhoneSession struct {
	entered chan struct{}
	release chan struct{}
	step    PhoneStepResult
	retErr  error
}

func (b *blockingPhoneSession) Start(_ context.Context) (PhoneStepResult, error) {
	return PhoneStepResult{State: contract.AuthStateNeedCode, CodeType: contract.CodeTypeApp}, nil
}
func (b *blockingPhoneSession) SubmitCode(_ context.Context, _ string) (PhoneStepResult, error) {
	b.entered <- struct{}{}
	<-b.release
	return b.step, b.retErr
}
func (b *blockingPhoneSession) ResendCode(_ context.Context) (PhoneStepResult, error) {
	b.entered <- struct{}{}
	<-b.release
	return b.step, b.retErr
}
func (b *blockingPhoneSession) SubmitPassword(_ context.Context, _ string) (PhoneStepResult, error) {
	b.entered <- struct{}{}
	<-b.release
	return b.step, b.retErr
}
func (b *blockingPhoneSession) Close() error { return nil }

func TestInFlightSubmitResendAnd2FANeverResurrectExpiredFlowM4(t *testing.T) {
	ctx := context.Background()
	layout := config.NewLayout(t.TempDir())
	if err := layout.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}

	runCase := func(t *testing.T, op string, invoke func(mgr *LoginFlowManager, flowID string) (contract.AuthFlowResponse, error), wantOK bool, wantState string) {
		t.Helper()
		var clockUnix atomic.Int64
		base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		clockUnix.Store(base.UnixNano())

		mgr := newLoginFlowManagerWithOptions(layout, nil, zerolog.Nop(), func() time.Time {
			return time.Unix(0, clockUnix.Load()).UTC()
		}, time.Hour)
		defer mgr.CloseAll()

		sess := &blockingPhoneSession{
			entered: make(chan struct{}, 1),
			release: make(chan struct{}),
			step:    PhoneStepResult{State: contract.AuthStateNeedCode, CodeType: contract.CodeTypeSMS},
		}
		if op == "2fa" {
			sess.retErr = errAuthPasswordInvalid
		}
		mgr.SetDriver(&fakeAuthDriver{
			phoneFactory: func(_ string) PhoneLoginSession { return sess },
		})

		started, err := mgr.StartPhone(ctx, AuthPhoneStartRequest{Phone: "+8613800131234", APIID: 12345, APIHash: "synth_hash"})
		if err != nil || !started.OK {
			t.Fatalf("StartPhone: (%+v, %v)", started, err)
		}

		resCh := make(chan contract.AuthFlowResponse, 1)
		go func() {
			r, _ := invoke(mgr, started.AuthSessionID)
			resCh <- r
		}()

		select {
		case <-sess.entered:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not enter RPC", op)
		}

		// Expire the flow while RPC is in flight (simulate sweeper running gcLocked).
		clockUnix.Store(base.Add(4 * time.Minute).UnixNano())
		mgr.mu.Lock()
		mgr.gcLocked(time.Unix(0, clockUnix.Load()).UTC())
		mgr.mu.Unlock()

		// Now let the in-flight RPC return an active state (need_code / need_password).
		close(sess.release)
		got := <-resCh
		if got.OK != wantOK || got.State != wantState {
			t.Fatalf("M4 %s returned (%+v), want ok=%v state=%s", op, got, wantOK, wantState)
		}

		// Verify stored flow entry stayed terminal (expired) and was NOT resurrected to active!
		mgr.mu.Lock()
		entry := mgr.flows[started.AuthSessionID]
		mgr.mu.Unlock()
		if entry != nil && !entry.isTerminal() {
			t.Fatalf("M4 violation: %s resurrected expired flow back to %+v", op, entry.summary)
		}
	}

	t.Run("SubmitPhoneCode", func(t *testing.T) {
		runCase(t, "code", func(m *LoginFlowManager, id string) (contract.AuthFlowResponse, error) {
			return m.SubmitPhoneCode(ctx, id, "12345")
		}, true, contract.AuthStateFailed)
	})
	t.Run("ResendPhoneCode", func(t *testing.T) {
		runCase(t, "resend", func(m *LoginFlowManager, id string) (contract.AuthFlowResponse, error) {
			return m.ResendPhoneCode(ctx, id)
		}, true, contract.AuthStateFailed)
	})
	t.Run("Submit2FAPassword", func(t *testing.T) {
		runCase(t, "2fa", func(m *LoginFlowManager, id string) (contract.AuthFlowResponse, error) {
			return m.Submit2FAPassword(ctx, id, "wrong")
		}, true, contract.AuthStateExpired)
	})
}

func TestRunUserServeBackoffLoopRestartsOnLateUpdateHookCallbackM11(t *testing.T) {
	outerCtx, outerCancel := context.WithCancel(context.Background())
	defer outerCancel()

	var attempts atomic.Int32
	secondStarted := make(chan struct{})

	done := make(chan error, 1)
	go func() {
		done <- runUserServeBackoffLoop(outerCtx, 5*time.Millisecond, 20*time.Millisecond, func(attemptCtx context.Context, requestRestart func(error)) error {
			n := attempts.Add(1)
			if n == 1 {
				// Simulate LateUpdateHook C3 callback requesting restart while RunLoop/Service exit nil after attemptCtx cancels!
				requestRestart(errors.New("sqlite disk full during late update hook"))
				<-attemptCtx.Done()
				return nil
			}
			close(secondStarted)
			<-attemptCtx.Done()
			return nil
		}, zerolog.Nop(), "user:987654321")
	}()

	select {
	case <-secondStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("M11 violation: standalone serve loop exited instead of restarting after OnRestartRequested callback")
	}

	// Only outer cancellation should terminate the loop cleanly with nil!
	outerCancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected clean nil exit on outer ctx cancel, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve loop did not exit on outer ctx cancel")
	}
	if attempts.Load() < 2 {
		t.Fatalf("expected >= 2 attempts, got %d", attempts.Load())
	}
}
