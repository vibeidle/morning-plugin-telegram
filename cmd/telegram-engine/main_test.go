package main_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "telegram-engine")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build telegram-engine binary: %v\n%s", err, out)
	}
	return binPath
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "tg-pr1-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func waitForControlSocket(t *testing.T, sockPath string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		err := config.ProbeControlSocket(ctx, sockPath)
		cancel()
		if err == nil {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for control.sock %s", sockPath)
}

func TestDaemonStdinEOFShutdown(t *testing.T) {
	bin := buildTestBinary(t)
	dataDir := shortTempDir(t)
	layout := config.NewLayout(dataDir)

	cmd := exec.Command(bin, "daemon", "--data-dir", dataDir)
	cmd.Env = []string{
		"HOME=" + dataDir,
		"PATH=" + os.Getenv("PATH"),
		"MORNING_SERVICE_SUPERVISED=1",
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}

	waitForControlSocket(t, layout.ControlSocketPath(), 10*time.Second)

	// Verify control.sock has 0600 permissions and daemon.lock is held.
	sockInfo, err := os.Stat(layout.ControlSocketPath())
	if err != nil || sockInfo.Mode().Perm() != config.FilePerm {
		t.Fatalf("control.sock perm = %v, err = %v", sockInfo.Mode().Perm(), err)
	}
	if locked, err := layout.IsDaemonLocked(); err != nil || !locked {
		t.Fatalf("expected daemon.lock held while running, got (%v, %v)", locked, err)
	}

	// Verify `ctl status --json` sees running daemon.
	statusCmd := exec.Command(bin, "ctl", "status", "--json", "--data-dir", dataDir)
	statusOut, err := statusCmd.Output()
	if err != nil {
		t.Fatalf("ctl status while running: %v", err)
	}
	var st contract.StatusResponse
	if err := json.Unmarshal(statusOut, &st); err != nil {
		t.Fatalf("decode ctl status: %v\n%s", err, statusOut)
	}
	if !st.OK || !st.DaemonReachable {
		t.Fatalf("expected daemonReachable=true, got %+v", st)
	}

	// Close stdin pipe -> supervised daemon MUST gracefully exit, remove control.sock, and release daemon.lock.
	if err := stdinPipe.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("daemon exited with error after stdin EOF: %v\nstderr:\n%s", err, stderr.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("daemon did not exit after stdin EOF\nstderr:\n%s", stderr.String())
	}

	if _, err := os.Stat(layout.ControlSocketPath()); !os.IsNotExist(err) {
		t.Fatalf("expected control.sock removed on graceful exit, stat err=%v", err)
	}
	lock, err := layout.AcquireDaemonLock()
	if err != nil {
		t.Fatalf("expected daemon.lock released immediately on exit, got %v", err)
	}
	_ = lock.Unlock()
}

func TestDaemonSIGTERMShutdownAndNonSupervisedIgnoresStdinEOF(t *testing.T) {
	bin := buildTestBinary(t)
	dataDir := shortTempDir(t)
	layout := config.NewLayout(dataDir)

	// Without MORNING_SERVICE_SUPERVISED=1, closing stdin immediately MUST NOT stop daemon.
	cmd := exec.Command(bin, "daemon", "--data-dir", dataDir)
	cmd.Env = []string{
		"HOME=" + dataDir,
		"PATH=" + os.Getenv("PATH"),
	}
	cmd.Stdin = bytes.NewReader(nil) // immediate EOF
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}

	waitForControlSocket(t, layout.ControlSocketPath(), 10*time.Second)

	// Send SIGTERM -> daemon MUST cleanly exit, remove control.sock, and release daemon.lock.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("daemon exited with error on SIGTERM: %v\nstderr:\n%s", err, stderr.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("daemon did not exit on SIGTERM\nstderr:\n%s", stderr.String())
	}

	if _, err := os.Stat(layout.ControlSocketPath()); !os.IsNotExist(err) {
		t.Fatalf("expected control.sock removed after SIGTERM, stat err=%v", err)
	}
	lock, err := layout.AcquireDaemonLock()
	if err != nil {
		t.Fatalf("expected daemon.lock released after SIGTERM, got %v", err)
	}
	_ = lock.Unlock()
}

func TestCtlOfflineUnreachableAndSocketPathTooLong(t *testing.T) {
	bin := buildTestBinary(t)
	dataDir := shortTempDir(t)
	layout := config.NewLayout(dataDir)

	// 1. Offline ctl status -> exit 0, daemonReachable=false.
	out, err := exec.Command(bin, "ctl", "status", "--json", "--data-dir", dataDir).Output()
	if err != nil {
		t.Fatalf("offline ctl status: %v", err)
	}
	var st contract.StatusResponse
	if err := json.Unmarshal(out, &st); err != nil || !st.OK || st.DaemonReachable {
		t.Fatalf("offline ctl status = (%+v, %v)", st, err)
	}

	// 2. Offline ctl doctor -> exit 0, overall=warn.
	docOut, err := exec.Command(bin, "ctl", "doctor", "--json", "--data-dir", dataDir).Output()
	if err != nil {
		t.Fatalf("offline ctl doctor: %v", err)
	}
	var doc contract.DoctorResponse
	if err := json.Unmarshal(docOut, &doc); err != nil || !doc.OK || doc.Overall != "warn" {
		t.Fatalf("offline ctl doctor = (%+v, %v)", doc, err)
	}

	// 3. Held daemon.lock + unreachable control.sock -> exit non-zero, stderr code=service_unreachable.
	lock, err := layout.AcquireDaemonLock()
	if err != nil {
		t.Fatalf("AcquireDaemonLock: %v", err)
	}
	defer func() { _ = lock.Unlock() }()

	unreachCmd := exec.Command(bin, "ctl", "status", "--json", "--data-dir", dataDir)
	var unreachStderr bytes.Buffer
	unreachCmd.Stderr = &unreachStderr
	if err := unreachCmd.Run(); err == nil {
		t.Fatalf("expected non-zero exit for unreachable daemon")
	}
	var errResp contract.ErrorResponse
	if err := json.Unmarshal(unreachStderr.Bytes(), &errResp); err != nil {
		t.Fatalf("decode stderr error: %v\nraw: %s", err, unreachStderr.String())
	}
	if errResp.Code != config.ErrCodeServiceUnreachable {
		t.Fatalf("error code = %q, want %q", errResp.Code, config.ErrCodeServiceUnreachable)
	}

	// 4. Oversized --data-dir -> daemon fails fast with socket_path_too_long.
	longDir := filepath.Join(dataDir, strings.Repeat("x", config.MaxUnixSocketPathLen()))
	longCmd := exec.Command(bin, "daemon", "--data-dir", longDir)
	var longStderr bytes.Buffer
	longCmd.Stderr = &longStderr
	if err := longCmd.Run(); err == nil {
		t.Fatalf("expected daemon to fail with socket_path_too_long")
	}
	var longErr contract.ErrorResponse
	if err := json.Unmarshal(longStderr.Bytes(), &longErr); err != nil {
		t.Fatalf("decode socket_path_too_long stderr: %v\nraw: %s", err, longStderr.String())
	}
	if longErr.Code != config.ErrCodeSocketPathTooLong {
		t.Fatalf("error code = %q, want %q", longErr.Code, config.ErrCodeSocketPathTooLong)
	}

	// 5. version --json.
	verOut, err := exec.Command(bin, "version", "--json").Output()
	if err != nil {
		t.Fatalf("version --json: %v", err)
	}
	var ver map[string]any
	if err := json.Unmarshal(verOut, &ver); err != nil || ver["ok"] != true || ver["version"] == "" {
		t.Fatalf("version --json = (%+v, %v)", ver, err)
	}

	// 6. serve --account with unconfigured account returns structured account_not_found.
	serveCmd := exec.Command(bin, "serve", "--account", "bot:7123456", "--data-dir", dataDir)
	var serveStderr bytes.Buffer
	serveCmd.Stderr = &serveStderr
	if err := serveCmd.Run(); err == nil {
		t.Fatalf("expected serve with missing account to return non-zero")
	}
	var serveErr contract.ErrorResponse
	if err := json.Unmarshal(serveStderr.Bytes(), &serveErr); err != nil || serveErr.Code != "account_not_found" {
		t.Fatalf("serve missing account stderr = (%+v, %v)", serveErr, err)
	}
}

func TestCtlFullBotLifecycleAndProxyStorageWithDaemon(t *testing.T) {
	// Build testdouble binary to point Bot API at local httptest.Server (P5).
	binPath := filepath.Join(t.TempDir(), "telegram-engine-td")
	buildCmd := exec.Command("go", "build", "-tags", "testdouble", "-o", binPath, ".")
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build testdouble binary: %v\n%s", err, out)
	}

	const synthToken = "7123456:SYNTH_CTL_LIFECYCLE_TOKEN"
	botSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/":
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"OpsBot","username":"ops_bot","can_join_groups":true,"can_read_all_group_messages":true}}`))
		case strings.HasSuffix(r.URL.Path, "/getMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"command":"status","description":"Check status"}]}`))
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"url":""}}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer botSrv.Close()

	dataDir := shortTempDir(t)
	layout := config.NewLayout(dataDir)

	baseEnv := []string{
		"HOME=" + dataDir,
		"PATH=" + os.Getenv("PATH"),
		"TELEGRAM_TESTDOUBLE_BOT_API_URL=" + botSrv.URL,
		"MORNING_CHANNEL_ADDRESS=http://127.0.0.1:1",
	}

	daemonCmd := exec.Command(binPath, "daemon", "--data-dir", dataDir)
	daemonCmd.Env = append(baseEnv, "MORNING_SERVICE_SUPERVISED=1")
	stdinPipe, err := daemonCmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = stdinPipe.Close()
		_ = daemonCmd.Wait()
	})
	waitForControlSocket(t, layout.ControlSocketPath(), 10*time.Second)

	runCtl := func(stdin string, args ...string) string {
		t.Helper()
		fullArgs := append([]string{"ctl", "--json", "--data-dir", dataDir}, args...)
		c := exec.Command(binPath, fullArgs...)
		c.Env = baseEnv
		if stdin != "" {
			c.Stdin = strings.NewReader(stdin)
		}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("ctl %v failed: %v\noutput:\n%s", args, err, out)
		}
		if strings.Contains(string(out), synthToken) {
			t.Fatalf("bot token leaked in ctl %v output!", args)
		}
		return string(out)
	}

	// 1. verify-bot --stdin
	verifyOut := runCtl(`{"botToken":"`+synthToken+`"}`, "account", "verify-bot", "--stdin")
	if !strings.Contains(verifyOut, `"username": "ops_bot"`) {
		t.Fatalf("verify-bot output = %s", verifyOut)
	}

	// 2. add-bot --stdin
	addOut := runCtl(`{"botToken":"`+synthToken+`","label":"Ops Bot"}`, "account", "add-bot", "--stdin")
	if !strings.Contains(addOut, `"id": "bot:7123456"`) {
		t.Fatalf("add-bot output = %s", addOut)
	}

	// 3. account list + status
	listOut := runCtl("", "account", "list")
	if !strings.Contains(listOut, `"bot:7123456"`) {
		t.Fatalf("account list output = %s", listOut)
	}

	// 4. stop -> reset --force -> start -> reconnect
	_ = runCtl("", "account", "stop", "--id", "bot:7123456")
	resetOut := runCtl("", "account", "reset", "--id", "bot:7123456", "--force")
	if !strings.Contains(resetOut, `"directorySeq": 2`) {
		t.Fatalf("account reset output = %s", resetOut)
	}
	_ = runCtl("", "account", "start", "--id", "bot:7123456")
	_ = runCtl("", "account", "reconnect", "--id", "bot:7123456")

	// 5. proxy set/get/test (no plaintext password in proxy get!)
	const secretPass = "SYNTH_PROXY_SECRET_777"
	setProxyOut := runCtl(`{"mode":"http","host":"127.0.0.1","port":8080,"username":"u","password":"`+secretPass+`"}`, "proxy", "set", "--stdin")
	if strings.Contains(setProxyOut, secretPass) || !strings.Contains(setProxyOut, `"hasPassword": true`) {
		t.Fatalf("proxy set output = %s", setProxyOut)
	}
	getProxyOut := runCtl("", "proxy", "get")
	if strings.Contains(getProxyOut, secretPass) || !strings.Contains(getProxyOut, `"hasPassword": true`) {
		t.Fatalf("proxy get output = %s", getProxyOut)
	}
	testProxyOut := runCtl(`{"mode":"direct"}`, "proxy", "test", "--stdin")
	if !strings.Contains(testProxyOut, `"reachable": true`) {
		t.Fatalf("proxy test direct output = %s", testProxyOut)
	}
	_ = runCtl(`{"mode":"direct"}`, "proxy", "set", "--stdin")

	// 6. storage stats & clean
	statsOut := runCtl("", "storage", "stats")
	if !strings.Contains(statsOut, `"bot:7123456"`) {
		t.Fatalf("storage stats output = %s", statsOut)
	}
	cleanOut := runCtl("", "storage", "clean", "--target", "media_cache")
	if !strings.Contains(cleanOut, `"ok": true`) {
		t.Fatalf("storage clean output = %s", cleanOut)
	}

	// 7. logout & remove --purge
	_ = runCtl("", "account", "logout", "--id", "bot:7123456")
	_ = runCtl("", "account", "remove", "--id", "bot:7123456", "--purge")
	listAfter := runCtl("", "account", "list")
	if strings.Contains(listAfter, `"bot:7123456"`) {
		t.Fatalf("account still present after remove: %s", listAfter)
	}
}

func TestM5OfflineAddBotHandsOffWhenDaemonStartsMidGetMe(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "telegram-engine-td-m5")
	buildCmd := exec.Command("go", "build", "-tags", "testdouble", "-o", binPath, ".")
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build testdouble binary: %v\n%s", err, out)
	}

	const synthToken = "7123456:SYNTH_M5_HANDOFF"
	firstGetMeArrived := make(chan struct{})
	releaseFirstGetMe := make(chan struct{})
	var firstPaused bool
	var mu = make(chan struct{}, 1)
	mu <- struct{}{}

	botSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			<-mu
			pause := !firstPaused
			firstPaused = true
			mu <- struct{}{}
			if pause {
				close(firstGetMeArrived)
				<-releaseFirstGetMe
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":7123456,"is_bot":true,"first_name":"OpsBot","username":"ops_bot"}}`))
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
	defer botSrv.Close()

	dataDir := shortTempDir(t)
	layout := config.NewLayout(dataDir)
	baseEnv := []string{
		"HOME=" + dataDir,
		"PATH=" + os.Getenv("PATH"),
		"TELEGRAM_TESTDOUBLE_BOT_API_URL=" + botSrv.URL,
		"MORNING_CHANNEL_ADDRESS=http://127.0.0.1:1",
	}

	// Start offline `ctl account add-bot --stdin` while daemon is NOT running; it blocks on getMe.
	addCmd := exec.Command(binPath, "ctl", "account", "add-bot", "--stdin", "--json", "--data-dir", dataDir)
	addCmd.Env = baseEnv
	addCmd.Stdin = strings.NewReader(`{"botToken":"` + synthToken + `","label":"Ops"}`)
	var addOut bytes.Buffer
	addCmd.Stdout = &addOut
	addCmd.Stderr = &addOut
	if err := addCmd.Start(); err != nil {
		t.Fatalf("start add-bot: %v", err)
	}

	<-firstGetMeArrived

	// While add-bot is paused on getMe, start daemon and wait until control.sock is reachable.
	daemonCmd := exec.Command(binPath, "daemon", "--data-dir", dataDir)
	daemonCmd.Env = append(baseEnv, "MORNING_SERVICE_SUPERVISED=1")
	stdinPipe, err := daemonCmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = stdinPipe.Close()
		_ = daemonCmd.Wait()
	})
	waitForControlSocket(t, layout.ControlSocketPath(), 10*time.Second)

	// Release add-bot's getMe -> CLI MUST notice daemon.lock and hand off over control.sock so daemon starts the account!
	close(releaseFirstGetMe)
	if err := addCmd.Wait(); err != nil {
		t.Fatalf("add-bot failed after handoff: %v\noutput:\n%s", err, addOut.String())
	}

	// Verify daemon owns and started the account (NOT stuck in connectionState=stopped).
	deadline := time.Now().Add(5 * time.Second)
	var lastStatus contract.StatusResponse
	for time.Now().Before(deadline) {
		out, err := exec.Command(binPath, "ctl", "status", "--json", "--data-dir", dataDir).Output()
		if err == nil && json.Unmarshal(out, &lastStatus) == nil {
			if len(lastStatus.Accounts) == 1 && lastStatus.Accounts[0].ConnectionState != contract.ConnectionStateStopped {
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("M5: account added during daemon startup was not started by daemon: %+v", lastStatus)
}

func TestCtlUserAuthCommandsAndSyncWithDaemon(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "telegram-engine-td")
	buildCmd := exec.Command("go", "build", "-tags", "testdouble", "-o", binPath, ".")
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build testdouble binary: %v\n%s", err, out)
	}

	dataDir := shortTempDir(t)
	layout := config.NewLayout(dataDir)

	// Pre-register a synthetic user:987654321 account in accounts.json.
	if _, err := layout.EnsureAccountDirs("user:987654321"); err != nil {
		t.Fatalf("EnsureAccountDirs: %v", err)
	}
	if err := layout.SaveAccounts(context.Background(), 0, &config.AccountsFile{
		Proxy: config.ProxyConfig{Mode: contract.ProxyModeDirect},
		Accounts: []config.AccountEntry{
			{
				ID:          "user:987654321",
				AccountType: contract.AccountTypeUser,
				Engine:      contract.EngineMTProtoUser,
				Label:       "Alice Chen",
				Enabled:     true,
				BoundTGID:   987654321,
			},
		},
	}); err != nil {
		t.Fatalf("SaveAccounts: %v", err)
	}

	baseEnv := []string{
		"HOME=" + dataDir,
		"PATH=" + os.Getenv("PATH"),
		"TELEGRAM_TESTDOUBLE_USER=1",
	}

	daemonCmd := exec.Command(binPath, "daemon", "--data-dir", dataDir)
	daemonCmd.Env = append(baseEnv, "MORNING_SERVICE_SUPERVISED=1")
	stdinPipe, err := daemonCmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = stdinPipe.Close()
		_ = daemonCmd.Wait()
	})
	waitForControlSocket(t, layout.ControlSocketPath(), 10*time.Second)

	// Wait until user:987654321 reaches connected state inside daemon.
	deadline := time.Now().Add(5 * time.Second)
	connected := false
	for time.Now().Before(deadline) {
		out, err := exec.Command(binPath, "ctl", "status", "--json", "--data-dir", dataDir).Output()
		if err == nil {
			var st contract.StatusResponse
			if json.Unmarshal(out, &st) == nil && len(st.Accounts) == 1 && st.Accounts[0].ConnectionState == contract.ConnectionStateConnected {
				connected = true
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !connected {
		t.Fatal("user:987654321 did not reach connected state inside daemon")
	}

	// 1. ctl sync --account user:987654321 --session 10001 --max-pages 2 --json
	syncCmd := exec.Command(binPath, "ctl", "sync", "--account", "user:987654321", "--session", "10001", "--max-pages", "2", "--json", "--data-dir", dataDir)
	syncOut, err := syncCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ctl sync failed: %v\n%s", err, syncOut)
	}
	if !strings.Contains(string(syncOut), `"fetchedMessages": 1`) || !strings.Contains(string(syncOut), `"historyExhausted": true`) {
		t.Fatalf("unexpected ctl sync output:\n%s", syncOut)
	}

	// 2. ctl auth qr poll --id nonexistent --json returns exit 0 with state="expired" (SPEC Appendix B.2).
	pollCmd := exec.Command(binPath, "ctl", "auth", "qr", "poll", "--id", "nonexistent", "--json", "--data-dir", dataDir)
	pollOut, err := pollCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ctl auth qr poll expected exit 0, got %v\n%s", err, pollOut)
	}
	if !strings.Contains(string(pollOut), `"state": "expired"`) {
		t.Fatalf("unexpected ctl auth qr poll output:\n%s", pollOut)
	}

	// 3. ctl auth phone start without --stdin fails with invalid_argument.
	noStdinCmd := exec.Command(binPath, "ctl", "auth", "phone", "start", "--json", "--data-dir", dataDir)
	var noStdinErr bytes.Buffer
	noStdinCmd.Stderr = &noStdinErr
	if err := noStdinCmd.Run(); err == nil {
		t.Fatal("expected ctl auth phone start without --stdin to exit non-zero")
	}
	if !strings.Contains(noStdinErr.String(), `"invalid_argument"`) {
		t.Fatalf("expected invalid_argument stderr, got %s", noStdinErr.String())
	}
}
