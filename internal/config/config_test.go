package config

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

func TestResolveOptionsPrecedence(t *testing.T) {
	envMap := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	// Lowest tier: derived from HOME when MORNING_HOME unset.
	opts := ResolveOptions(FlagValues{}, envMap(map[string]string{
		"HOME": "/synthetic/home",
	}))
	if opts.MorningHome != "/synthetic/home/.morning" {
		t.Fatalf("MorningHome = %q", opts.MorningHome)
	}
	if opts.DataDir != "/synthetic/home/.morning/data/plugins/telegram" {
		t.Fatalf("DataDir = %q", opts.DataDir)
	}
	if opts.MorningURL != "unix:///synthetic/home/.morning/run/channel.sock" {
		t.Fatalf("MorningURL = %q", opts.MorningURL)
	}
	if opts.Supervised {
		t.Fatalf("expected Supervised=false")
	}

	// MORNING_HOME + plugin/channel env vars.
	opts = ResolveOptions(FlagValues{}, envMap(map[string]string{
		"MORNING_HOME":               "/opt/morning",
		"MORNING_PLUGIN_DATA_DIR":    "/var/data/plugin-tg",
		"TELEGRAM_MORNING_URL":       "http://127.0.0.1:18080",
		"TELEGRAM_MORNING_KEY":       "tg-key",
		"MORNING_SERVICE_SUPERVISED": "1",
	}))
	if opts.DataDir != "/var/data/plugin-tg" || opts.MorningURL != "http://127.0.0.1:18080" || opts.MorningKey != "tg-key" || !opts.Supervised {
		t.Fatalf("unexpected plugin env opts: %+v", opts)
	}

	// Higher env tier: TELEGRAM_DATA_DIR > MORNING_PLUGIN_DATA_DIR, MORNING_CHANNEL_ADDRESS > TELEGRAM_MORNING_URL, MORNING_API_KEY > TELEGRAM_MORNING_KEY.
	opts = ResolveOptions(FlagValues{}, envMap(map[string]string{
		"MORNING_HOME":            "/opt/morning",
		"MORNING_PLUGIN_DATA_DIR": "/var/data/plugin-tg",
		"TELEGRAM_DATA_DIR":       "/var/data/tg-override",
		"TELEGRAM_MORNING_URL":    "http://127.0.0.1:18080",
		"MORNING_CHANNEL_ADDRESS": "unix:///run/morning-channel.sock",
		"TELEGRAM_MORNING_KEY":    "tg-key",
		"MORNING_API_KEY":         "morning-key",
	}))
	if opts.DataDir != "/var/data/tg-override" || opts.MorningURL != "unix:///run/morning-channel.sock" || opts.MorningKey != "morning-key" {
		t.Fatalf("unexpected higher env opts: %+v", opts)
	}

	// Highest tier: CLI flags override everything.
	opts = ResolveOptions(FlagValues{
		DataDir:    "/cli/data",
		MorningURL: "unix:///cli/channel.sock",
		MorningKey: "cli-key",
	}, envMap(map[string]string{
		"TELEGRAM_DATA_DIR":       "/var/data/tg-override",
		"MORNING_CHANNEL_ADDRESS": "unix:///run/morning-channel.sock",
		"MORNING_API_KEY":         "morning-key",
	}))
	if opts.DataDir != "/cli/data" || opts.MorningURL != "unix:///cli/channel.sock" || opts.MorningKey != "cli-key" {
		t.Fatalf("unexpected flag override opts: %+v", opts)
	}
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "tgcfg-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestValidateSocketPath(t *testing.T) {
	maxLen := MaxUnixSocketPathLen()
	if maxLen < 100 {
		t.Fatalf("unexpected MaxUnixSocketPathLen: %d", maxLen)
	}
	exact := strings.Repeat("a", maxLen)
	if err := ValidateSocketPath(exact); err != nil {
		t.Fatalf("expected exact length %d to pass, got %v", maxLen, err)
	}
	tooLong := strings.Repeat("a", maxLen+1)
	err := ValidateSocketPath(tooLong)
	if err == nil || CodeOf(err) != ErrCodeSocketPathTooLong {
		t.Fatalf("expected socket_path_too_long, got %v", err)
	}

	// Verify CheckOfflineWriteAllowed surfaces socket_path_too_long when daemon.lock is held in an oversized dir.
	longDir := shortTempDir(t) + "/" + strings.Repeat("x", maxLen)
	longLayout := NewLayout(longDir)
	lock, err := longLayout.AcquireDaemonLock()
	if err != nil {
		t.Fatalf("longLayout.AcquireDaemonLock: %v", err)
	}
	defer func() { _ = lock.Unlock() }()
	if err := longLayout.CheckOfflineWriteAllowed(context.Background()); CodeOf(err) != ErrCodeSocketPathTooLong {
		t.Fatalf("CheckOfflineWriteAllowed on oversized path = %v, want socket_path_too_long", err)
	}
}

func TestPermissionsAndThreeLayerLocks(t *testing.T) {
	// Use a short /tmp directory so control.sock fits within Darwin's 103B sun_path limit under default TMPDIR.
	layout := NewLayout(shortTempDir(t))
	if err := layout.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	checkMode := func(path string, want os.FileMode) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("mode(%s) = %04o, want %04o", path, got, want)
		}
	}
	checkMode(layout.DataDir, DirPerm)
	checkMode(layout.AccountsRootDir(), DirPerm)

	// 1. daemon.lock
	dLock, err := layout.AcquireDaemonLock()
	if err != nil {
		t.Fatalf("AcquireDaemonLock: %v", err)
	}
	checkMode(layout.DaemonLockPath(), FilePerm)

	if _, err := layout.AcquireDaemonLock(); CodeOf(err) != ErrCodeLockHeld {
		t.Fatalf("second AcquireDaemonLock = %v, want lock_held", err)
	}
	if locked, err := layout.IsDaemonLocked(); err != nil || !locked {
		t.Fatalf("IsDaemonLocked = (%v, %v), want (true, nil)", locked, err)
	}

	// daemon.lock held + control.sock missing => service_unreachable.
	if err := layout.CheckOfflineWriteAllowed(context.Background()); CodeOf(err) != ErrCodeServiceUnreachable {
		t.Fatalf("CheckOfflineWriteAllowed without socket = %v, want service_unreachable", err)
	}

	// When control.sock IS reachable while daemon.lock is held => daemon_running.
	shortLayout := NewLayout(shortTempDir(t))
	sLock, err := shortLayout.AcquireDaemonLock()
	if err != nil {
		t.Fatalf("shortLayout.AcquireDaemonLock: %v", err)
	}
	defer func() { _ = sLock.Unlock() }()
	ln, err := net.Listen("unix", shortLayout.ControlSocketPath())
	if err != nil {
		t.Fatalf("listen control.sock: %v", err)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(shortLayout.ControlSocketPath())
	}()
	if err := ProbeControlSocket(context.Background(), shortLayout.ControlSocketPath()); err != nil {
		t.Fatalf("ProbeControlSocket on live socket: %v", err)
	}
	if err := shortLayout.CheckOfflineWriteAllowed(context.Background()); CodeOf(err) != ErrCodeDaemonRunning {
		t.Fatalf("CheckOfflineWriteAllowed with live socket = %v, want daemon_running", err)
	}

	if err := dLock.Unlock(); err != nil {
		t.Fatalf("Unlock daemon.lock: %v", err)
	}
	if err := layout.CheckOfflineWriteAllowed(context.Background()); err != nil {
		t.Fatalf("CheckOfflineWriteAllowed after unlock = %v, want nil", err)
	}

	// 2. account.lock
	accLock, err := layout.AcquireAccountLock("bot:7123456")
	if err != nil {
		t.Fatalf("AcquireAccountLock: %v", err)
	}
	accDir, _ := layout.AccountDir("bot:7123456")
	checkMode(accDir, DirPerm)
	checkMode(accLock.Path(), FilePerm)
	if _, err := layout.AcquireAccountLock("bot:7123456"); CodeOf(err) != ErrCodeLockHeld {
		t.Fatalf("second AcquireAccountLock = %v, want lock_held", err)
	}
	_ = accLock.Unlock()

	// 3. credentials.lock blocking wait
	cLock, err := layout.AcquireCredentialsLock(context.Background())
	if err != nil {
		t.Fatalf("AcquireCredentialsLock: %v", err)
	}
	checkMode(layout.CredentialsLockPath(), FilePerm)

	acquired := make(chan *FileLock, 1)
	go func() {
		l2, err := layout.AcquireCredentialsLock(context.Background())
		if err == nil {
			acquired <- l2
		}
	}()
	time.AfterFunc(60*time.Millisecond, func() { _ = cLock.Unlock() })

	select {
	case l2 := <-acquired:
		_ = l2.Unlock()
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for credentials.lock acquisition")
	}
}

func TestAccountsAndCredentialsGenerationAndBoundTGID(t *testing.T) {
	ctx := context.Background()
	layout := NewLayout(t.TempDir())

	// Initial accounts.json load returns generation 0.
	accs, err := layout.LoadAccounts()
	if err != nil || accs.Generation != 0 {
		t.Fatalf("initial LoadAccounts = (%+v, %v)", accs, err)
	}

	accs.DefaultAPIID = 12345
	accs.DefaultAPIHash = "hash-secret"
	accs.Proxy = ProxyConfig{
		Mode:     contract.ProxyModeSOCKS5,
		Host:     "127.0.0.1",
		Port:     1080,
		Username: "u",
		Password: "secret-password",
	}
	accs.Accounts = []AccountEntry{{
		ID:          "bot:7123456",
		AccountType: contract.AccountTypeBot,
		Engine:      contract.EngineBotAPI,
		Enabled:     true,
		BoundTGID:   7123456,
	}}
	if err := layout.SaveAccounts(ctx, 0, accs); err != nil {
		t.Fatalf("SaveAccounts(gen=0): %v", err)
	}
	if accs.Generation != 1 {
		t.Fatalf("Generation after save = %d, want 1", accs.Generation)
	}

	info, err := os.Stat(layout.AccountsFilePath())
	if err != nil || info.Mode().Perm() != FilePerm {
		t.Fatalf("accounts.json perm = %v, err = %v", info.Mode().Perm(), err)
	}

	// Stale generation write must fail with generation_conflict.
	if err := layout.SaveAccounts(ctx, 0, accs); CodeOf(err) != ErrCodeGenerationConflict {
		t.Fatalf("stale SaveAccounts = %v, want generation_conflict", err)
	}

	// Proxy summary never echoes password/secret.
	summary := accs.Proxy.Summary()
	rawSummary, _ := json.Marshal(summary)
	if strings.Contains(string(rawSummary), "secret-password") {
		t.Fatalf("ProxySummary leaked password: %s", rawSummary)
	}
	if !summary.HasPassword || summary.HasSecret {
		t.Fatalf("unexpected ProxySummary flags: %+v", summary)
	}

	// Credentials generation & bound_tg_id enforcement.
	creds := &CredentialsFile{
		AccountID: "bot:7123456",
		BoundTGID: 7123456,
		Engine:    contract.EngineBotAPI,
		BotToken:  "7123456:SYNTHETIC_TOKEN",
	}
	if err := layout.SaveCredentials(ctx, "bot:7123456", 0, creds); err != nil {
		t.Fatalf("SaveCredentials(gen=0): %v", err)
	}
	if creds.Generation != 1 {
		t.Fatalf("creds generation = %d, want 1", creds.Generation)
	}
	credPath, _ := layout.CredentialsFilePath("bot:7123456")
	credInfo, err := os.Stat(credPath)
	if err != nil || credInfo.Mode().Perm() != FilePerm {
		t.Fatalf("credentials.json perm = %v, err = %v", credInfo.Mode().Perm(), err)
	}

	// Stale generation fails.
	if err := layout.SaveCredentials(ctx, "bot:7123456", 0, creds); CodeOf(err) != ErrCodeGenerationConflict {
		t.Fatalf("stale SaveCredentials = %v, want generation_conflict", err)
	}

	// Cross-account bound_tg_id mismatch fails with common.conflict.
	badCreds := &CredentialsFile{
		AccountID: "bot:7123456",
		BoundTGID: 9999999,
		Engine:    contract.EngineBotAPI,
		BotToken:  "9999999:OTHER",
	}
	if err := layout.SaveCredentials(ctx, "bot:7123456", 1, badCreds); CodeOf(err) != ErrCodeAccountConflict {
		t.Fatalf("cross-account SaveCredentials = %v, want common.conflict", err)
	}
}
