package daemon_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	channelhttp "github.com/vibeidle/morning/pkg/channel/http"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/id"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/daemon"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestM4AccountLockBlocksResetAndRemovePurge(t *testing.T) {
	t.Parallel()
	dataDir := shortTempDir(t)
	layout := config.NewLayout(dataDir)
	ctx := context.Background()

	const accID = "bot:7123456"
	if _, err := layout.EnsureAccountDirs(accID); err != nil {
		t.Fatalf("EnsureAccountDirs: %v", err)
	}
	if err := layout.SaveAccounts(ctx, 0, &config.AccountsFile{
		Proxy: config.ProxyConfig{Mode: contract.ProxyModeDirect},
		Accounts: []config.AccountEntry{{
			ID:          accID,
			AccountType: contract.AccountTypeBot,
			Engine:      contract.EngineBotAPI,
			Enabled:     true,
			BoundTGID:   7123456,
		}},
	}); err != nil {
		t.Fatalf("SaveAccounts: %v", err)
	}
	dbPath, _ := layout.DBPath(accID)
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_ = st.UpsertAccountMeta(ctx, store.AccountMeta{AccountID: accID, BoundTGID: 7123456, IsBot: true, Username: "ops_bot"})
	_, _, _ = st.UpsertMessage(ctx, store.MessageRecord{SessionID: "42", MsgID: 1, TimestampMS: 1000, MsgType: "text", Visible: true, Content: "keep me"})
	_ = st.Close()

	// Simulate standalone `serve --account bot:7123456` holding exclusive account.lock.
	accLock, err := layout.AcquireAccountLock(accID)
	if err != nil {
		t.Fatalf("AcquireAccountLock: %v", err)
	}

	// 1. Offline ResetAccount MUST be rejected with lock_held!
	if _, err := daemon.ResetAccount(ctx, layout, accID); config.CodeOf(err) != config.ErrCodeLockHeld {
		t.Fatalf("ResetAccount while locked err = %v (code=%q), want lock_held", err, config.CodeOf(err))
	}
	// 2. Offline RemoveAccount(..., purge=true) MUST be rejected with lock_held!
	if err := daemon.RemoveAccount(ctx, layout, accID, true); config.CodeOf(err) != config.ErrCodeLockHeld {
		t.Fatalf("RemoveAccount(purge=true) while locked err = %v (code=%q), want lock_held", err, config.CodeOf(err))
	}

	// Verify data is still intact.
	st2, _ := store.Open(ctx, dbPath)
	if _, ok, _ := st2.GetMessage(ctx, "42", 1); !ok {
		t.Fatalf("message was deleted despite lock_held rejection")
	}
	_ = st2.Close()

	// Release standalone lock -> ResetAccount succeeds, preserves bound_tg_id, bumps directory_seq by 1.
	_ = accLock.Unlock()
	seq, err := daemon.ResetAccount(ctx, layout, accID)
	if err != nil || seq != 2 {
		t.Fatalf("ResetAccount after unlock = (%d, %v), want (2, nil)", seq, err)
	}
	st3, _ := store.Open(ctx, dbPath)
	meta, ok, _ := st3.GetAccountMeta(ctx)
	if !ok || meta.BoundTGID != 7123456 {
		t.Fatalf("bound_tg_id lost after reset: (%+v, %v)", meta, ok)
	}
	_ = st3.Close()
}

func newFakeLocalBotServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/":
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"Ops","username":"ops_bot"}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestM14MorningConnectedRequiresOnlineTunnelPhase(t *testing.T) {
	t.Parallel()
	tgSrv := newFakeLocalBotServer(t)

	// Morning server accepts registration (giving a valid channelID) but rejects /api/channel/tunnel with 503.
	chID := id.NewTypeID("ch")
	morningSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/channel":
			channelhttp.Write(w, r, model.Registration{
				ChannelID:                chID,
				HeartbeatIntervalSeconds: 30,
				HeartbeatTimeoutSeconds:  90,
			}, nil)
		case "/api/channel/heartbeat":
			channelhttp.Write(w, r, model.HeartbeatResponse{Alive: true}, nil)
		case "/api/channel/tunnel":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer morningSrv.Close()

	dataDir := shortTempDir(t)
	layout := config.NewLayout(dataDir)
	ctx := context.Background()

	const accID = "bot:7123456"
	if _, err := layout.EnsureAccountDirs(accID); err != nil {
		t.Fatalf("EnsureAccountDirs: %v", err)
	}
	_ = layout.SaveCredentials(ctx, accID, 0, &config.CredentialsFile{
		AccountID:   accID,
		AccountType: contract.AccountTypeBot,
		BoundTGID:   7123456,
		Engine:      contract.EngineBotAPI,
		BotToken:    "7123456:SYNTH_M14",
	})
	_ = layout.SaveAccounts(ctx, 0, &config.AccountsFile{
		Proxy: config.ProxyConfig{Mode: contract.ProxyModeDirect},
		Accounts: []config.AccountEntry{{
			ID:          accID,
			AccountType: contract.AccountTypeBot,
			Engine:      contract.EngineBotAPI,
			Label:       "Ops",
			Enabled:     true,
			BoundTGID:   7123456,
		}},
	})

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, err := daemon.New(config.Options{
		DataDir:    dataDir,
		MorningURL: morningSrv.URL,
		MorningKey: "k",
	}, zerolog.Nop(), bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	daemon.SetTestBotAPIBaseURL(d, tgSrv.URL)
	done := make(chan error, 1)
	go func() { done <- d.Run(runCtx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pCtx, pCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err := config.ProbeControlSocket(pCtx, layout.ControlSocketPath())
		pCancel()
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	client := unixHTTPClient(layout.ControlSocketPath())
	// Wait until registration succeeds (ChannelID populated) while tunnel remains 503.
	var st contract.StatusResponse
	regDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(regDeadline) {
		resp, err := client.Get("http://unix/v1/status")
		if err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&st)
			_ = resp.Body.Close()
			if len(st.Accounts) == 1 && st.Accounts[0].ChannelID == chID {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(st.Accounts) != 1 || st.Accounts[0].ChannelID != chID {
		t.Fatalf("expected registered ChannelID %q, got %+v", chID, st.Accounts)
	}
	if st.MorningConnected {
		t.Fatalf("M14: morningConnected=true despite /api/channel/tunnel returning 503!")
	}

	docResp, err := client.Get("http://unix/v1/doctor")
	if err != nil {
		t.Fatalf("GET /v1/doctor: %v", err)
	}
	var doc contract.DoctorResponse
	_ = json.NewDecoder(docResp.Body).Decode(&doc)
	_ = docResp.Body.Close()
	if doc.Overall == "ready" {
		t.Fatalf("M14: doctor reported overall=ready despite unavailable tunnel: %+v", doc)
	}

	cancel()
	<-done
}

func TestM15MTProxyReloadMarksBotProxyErrorAndScopesSavedSecret(t *testing.T) {
	t.Parallel()
	tgSrv := newFakeLocalBotServer(t)

	dataDir := shortTempDir(t)
	layout := config.NewLayout(dataDir)
	ctx := context.Background()

	const accID = "bot:7123456"
	_, _ = layout.EnsureAccountDirs(accID)
	_ = layout.SaveCredentials(ctx, accID, 0, &config.CredentialsFile{
		AccountID:   accID,
		AccountType: contract.AccountTypeBot,
		BoundTGID:   7123456,
		Engine:      contract.EngineBotAPI,
		BotToken:    "7123456:SYNTH_M15",
	})
	_ = layout.SaveAccounts(ctx, 0, &config.AccountsFile{
		Proxy: config.ProxyConfig{Mode: contract.ProxyModeDirect},
		Accounts: []config.AccountEntry{{
			ID:          accID,
			AccountType: contract.AccountTypeBot,
			Engine:      contract.EngineBotAPI,
			Label:       "Ops",
			Enabled:     true,
			BoundTGID:   7123456,
		}},
	})

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, err := daemon.New(config.Options{
		DataDir:    dataDir,
		MorningURL: "http://127.0.0.1:1",
	}, zerolog.Nop(), bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	daemon.SetTestBotAPIBaseURL(d, tgSrv.URL)
	done := make(chan error, 1)
	go func() { done <- d.Run(runCtx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pCtx, pCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err := config.ProbeControlSocket(pCtx, layout.ControlSocketPath())
		pCancel()
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	client := unixHTTPClient(layout.ControlSocketPath())
	// Wait for runtime to start under direct proxy.
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		resp, err := client.Get("http://unix/v1/status")
		if err == nil {
			var st contract.StatusResponse
			_ = json.NewDecoder(resp.Body).Decode(&st)
			_ = resp.Body.Close()
			if len(st.Accounts) == 1 && st.Accounts[0].ConnectionState != contract.ConnectionStateStopped {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Switch global proxy to mtproxy -> Bot HTTPS MUST stop old runtime and enter proxy_error!
	putReq, _ := http.NewRequest(http.MethodPut, "http://unix/v1/proxy", strings.NewReader(`{"mode":"mtproxy","host":"127.0.0.1","port":443,"secret":"dd00112233445566778899aabbccddeeff"}`))
	putResp, err := client.Do(putReq)
	if err != nil {
		t.Fatalf("PUT /v1/proxy mtproxy: %v", err)
	}
	_, _ = io.ReadAll(putResp.Body)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /v1/proxy mtproxy status = %d", putResp.StatusCode)
	}

	stResp, err := client.Get("http://unix/v1/status")
	if err != nil {
		t.Fatalf("GET /v1/status: %v", err)
	}
	var st contract.StatusResponse
	_ = json.NewDecoder(stResp.Body).Decode(&st)
	_ = stResp.Body.Close()
	if len(st.Accounts) != 1 || st.Accounts[0].ConnectionState != contract.ConnectionStateProxyError || !strings.Contains(st.Accounts[0].StateDetail, "proxy_unsupported") {
		t.Fatalf("M15 bot account after switching to mtproxy = %+v, want proxy_error + proxy_unsupported", st.Accounts)
	}

	// Verify useSavedSecret does NOT leak saved HTTP proxy password to a different endpoint!
	var sawLeakedSecret atomic.Bool
	otherProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Proxy-Authorization"); auth != "" {
			if raw, ok := strings.CutPrefix(auth, "Basic "); ok {
				if decoded, err := base64.StdEncoding.DecodeString(raw); err == nil {
					if strings.Contains(string(decoded), "SECRET_PROXY_A") {
						sawLeakedSecret.Store(true)
					}
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer otherProxy.Close()

	// Save HTTP proxy A with password.
	putA, _ := http.NewRequest(http.MethodPut, "http://unix/v1/proxy", strings.NewReader(`{"mode":"http","host":"127.0.0.1","port":19999,"username":"u","password":"SECRET_PROXY_A"}`))
	respA, _ := client.Do(putA)
	_ = respA.Body.Close()

	// Test proxy B (different port!) with useSavedSecret=true -> proxy B must NOT receive SECRET_PROXY_A!
	bu, _ := url.Parse(otherProxy.URL)
	bPort, _ := strconv.Atoi(bu.Port())
	testBody := `{"mode":"http","host":"` + bu.Hostname() + `","port":` + strconv.Itoa(bPort) + `,"username":"u","useSavedSecret":true}`
	testResp, err := client.Post("http://unix/v1/proxy/test", "application/json", strings.NewReader(testBody))
	if err != nil {
		t.Fatalf("POST /v1/proxy/test: %v", err)
	}
	_, _ = io.ReadAll(testResp.Body)
	_ = testResp.Body.Close()
	if sawLeakedSecret.Load() {
		t.Fatalf("M15: useSavedSecret leaked saved proxy password SECRET_PROXY_A to a different proxy port!")
	}

	cancel()
	<-done
}

func TestM13CrossProcessCleanTempFilesSkipsLockedAccount(t *testing.T) {
	t.Parallel()
	tgSrv := newFakeLocalBotServer(t)

	dataDir := shortTempDir(t)
	layout := config.NewLayout(dataDir)
	ctx := context.Background()

	const accID = "bot:7123456"
	if _, err := layout.EnsureAccountDirs(accID); err != nil {
		t.Fatalf("EnsureAccountDirs: %v", err)
	}
	_ = layout.SaveAccounts(ctx, 0, &config.AccountsFile{
		Proxy: config.ProxyConfig{Mode: contract.ProxyModeDirect},
		Accounts: []config.AccountEntry{{
			ID:          accID,
			AccountType: contract.AccountTypeBot,
			Engine:      contract.EngineBotAPI,
			Enabled:     false, // disabled in daemon so external standalone `serve` owns account.lock
			BoundTGID:   7123456,
		}},
	})
	dbPath, _ := layout.DBPath(accID)
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_ = st.Close()

	mediaDir, _ := layout.MediaDir(accID)
	activeTmp := filepath.Join(mediaDir, ".file_active.tmp-99999")
	if err := os.WriteFile(activeTmp, []byte("12345"), 0o600); err != nil {
		t.Fatalf("write active temp: %v", err)
	}

	// Simulate standalone `serve --account bot:7123456` holding account.lock while downloading.
	accLock, err := layout.AcquireAccountLock(accID)
	if err != nil {
		t.Fatalf("AcquireAccountLock: %v", err)
	}

	// 1. Offline CleanStorageOffline(temp_files) MUST skip locked account!
	res, err := daemon.CleanStorageOffline(ctx, layout, "temp_files", 0, accID)
	if err != nil {
		t.Fatalf("CleanStorageOffline: %v", err)
	}
	if res.RemovedFiles != 0 {
		t.Fatalf("M13 offline clean removed %d file(s) from locked account, want 0", res.RemovedFiles)
	}
	if _, err := os.Stat(activeTmp); err != nil {
		t.Fatalf("M13 active temp file disappeared during offline clean: %v", err)
	}

	// 2. Daemon POST /v1/storage/clean(temp_files) for an account locked by external serve MUST also skip it!
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, err := daemon.New(config.Options{
		DataDir:    dataDir,
		MorningURL: "http://127.0.0.1:1",
	}, zerolog.Nop(), bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	daemon.SetTestBotAPIBaseURL(d, tgSrv.URL)
	done := make(chan error, 1)
	go func() { done <- d.Run(runCtx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pCtx, pCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err := config.ProbeControlSocket(pCtx, layout.ControlSocketPath())
		pCancel()
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	client := unixHTTPClient(layout.ControlSocketPath())
	clResp, err := client.Post("http://unix/v1/storage/clean", "application/json", strings.NewReader(`{"target":"temp_files","accountID":"`+accID+`"}`))
	if err != nil {
		t.Fatalf("POST /v1/storage/clean: %v", err)
	}
	var cl daemon.StorageCleanResponse
	_ = json.NewDecoder(clResp.Body).Decode(&cl)
	_ = clResp.Body.Close()
	if clResp.StatusCode != http.StatusOK || cl.RemovedFiles != 0 {
		t.Fatalf("M13 daemon clean removed %d file(s) from externally locked account, want 0", cl.RemovedFiles)
	}
	if _, err := os.Stat(activeTmp); err != nil {
		t.Fatalf("M13 active temp file disappeared during daemon clean: %v", err)
	}

	cancel()
	<-done

	// 3. After external serve stops and releases account.lock, orphan temp file IS cleaned!
	_ = accLock.Unlock()
	resAfter, err := daemon.CleanStorageOffline(ctx, layout, "temp_files", 0, accID)
	if err != nil || resAfter.RemovedFiles != 1 {
		t.Fatalf("M13 clean after unlock = (%+v, %v), want RemovedFiles=1", resAfter, err)
	}
	if _, err := os.Stat(activeTmp); !os.IsNotExist(err) {
		t.Fatalf("orphan temp file still exists after unlock clean")
	}
}

type staticChunkStreamFetcher struct {
	totalSize int64
}

func (s *staticChunkStreamFetcher) OpenStream(_ context.Context, _ store.MediaAssetRecord, offset, length int64) (io.ReadCloser, int64, string, error) {
	if length < 0 || offset+length > s.totalSize {
		length = s.totalSize - offset
	}
	return io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{0x42}, int(length)))), s.totalSize, "video/webm", nil
}

// Wave 2 M8: Offline CleanStorageOffline(media_cache, 30, accID) MUST NOT delete live .sparse/ files
// belonging to a running account holding account.lock!
func TestWave2M8OfflineCleanMediaCachePreservesLockedAccountSparseFiles(t *testing.T) {
	t.Parallel()
	dataDir := shortTempDir(t)
	layout := config.NewLayout(dataDir)
	ctx := context.Background()

	const accID = "user:888001"
	if _, err := layout.EnsureAccountDirs(accID); err != nil {
		t.Fatalf("EnsureAccountDirs: %v", err)
	}
	if err := layout.SaveAccounts(ctx, 0, &config.AccountsFile{
		Proxy: config.ProxyConfig{Mode: contract.ProxyModeDirect},
		Accounts: []config.AccountEntry{{
			ID:          accID,
			AccountType: contract.AccountTypeUser,
			Engine:      contract.EngineMTProtoUser,
			Enabled:     true,
			BoundTGID:   888001,
		}},
	}); err != nil {
		t.Fatalf("SaveAccounts: %v", err)
	}

	// Simulate an active account process holding account.lock and running media.Manager.
	accLock, err := layout.AcquireAccountLock(accID)
	if err != nil {
		t.Fatalf("AcquireAccountLock: %v", err)
	}
	defer func() { _ = accLock.Unlock() }()

	dbPath, _ := layout.DBPath(accID)
	mediaDir, _ := layout.MediaDir(accID)
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	svcCtx, cancel := context.WithCancel(ctx)
	sf := &staticChunkStreamFetcher{totalSize: 80 << 20}
	mgr, err := media.NewManager(media.Options{
		ServiceCtx:    svcCtx,
		Store:         st,
		MediaDir:      mediaDir,
		QuotaBytes:    64 << 20,
		Fetcher:       &media.MTProtoFetcher{},
		StreamFetcher: sf,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewManager: %v", err)
	}
	defer func() {
		cancel()
		mgr.Close()
	}()

	_, asset, err := mgr.Register(ctx, media.RegisterInput{
		SourceKey: "tg:doc:m8_locked_sparse",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: 80 << 20,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
	req.Header.Set("Range", "bytes=0-1")
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("Range bytes=0-1 = %d, want 206", rec.Code)
	}
	mgr.WaitBackground()

	sparseDir := filepath.Join(mediaDir, ".sparse")
	before, err := os.ReadDir(sparseDir)
	if err != nil || len(before) != 1 {
		t.Fatalf("expected 1 live .sparse file before offline clean, got %d (err=%v)", len(before), err)
	}

	// Run offline CleanStorageOffline("media_cache", 30, accID) while account.lock is held!
	res, err := daemon.CleanStorageOffline(ctx, layout, "media_cache", 30, accID)
	if err != nil || !res.OK {
		t.Fatalf("CleanStorageOffline = (%+v, %v)", res, err)
	}

	after, err := os.ReadDir(sparseDir)
	if err != nil || len(after) != 1 {
		t.Fatalf("M8 violation: live .sparse file count changed from 1 to %d (err=%v) after offline media_cache clean!", len(after), err)
	}
}
