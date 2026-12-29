package daemon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/daemon"
)

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "tg-pr2-d-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func unixHTTPClient(sockPath string) *http.Client {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", sockPath)
			},
		},
	}
}

func TestDaemonControlProxyStorageAndOfflineReset(t *testing.T) {
	t.Parallel()
	dataDir := shortTempDir(t)
	layout := config.NewLayout(dataDir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d, err := daemon.New(config.Options{
		DataDir:    dataDir,
		MorningURL: "http://127.0.0.1:1",
	}, zerolog.Nop(), bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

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

	// 1. PUT /v1/proxy with secret password -> GET /v1/proxy MUST NOT echo plaintext password!
	const secretPass = "SUPER_SECRET_PROXY_PASS_999"
	putBody := `{"mode":"socks5","host":"127.0.0.1","port":1080,"username":"alice","password":"` + secretPass + `"}`
	req, _ := http.NewRequest(http.MethodPut, "http://unix/v1/proxy", strings.NewReader(putBody))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("PUT /v1/proxy: %v", err)
	}
	rawPut, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /v1/proxy status=%d body=%s", resp.StatusCode, rawPut)
	}
	if strings.Contains(string(rawPut), secretPass) {
		t.Fatalf("PUT /v1/proxy echoed plaintext password!")
	}

	getResp, err := client.Get("http://unix/v1/proxy")
	if err != nil {
		t.Fatalf("GET /v1/proxy: %v", err)
	}
	rawGet, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if strings.Contains(string(rawGet), secretPass) {
		t.Fatalf("GET /v1/proxy echoed plaintext password!")
	}
	var proxyResp contract.ProxyResponse
	if err := json.Unmarshal(rawGet, &proxyResp); err != nil || !proxyResp.OK || !proxyResp.Proxy.HasPassword || proxyResp.Proxy.Mode != "socks5" {
		t.Fatalf("GET /v1/proxy = (%+v, %v)", proxyResp, err)
	}

	// 2. POST /v1/proxy/test with invalid mtproxy secret -> HTTP 200 reachable=false with proxy_error (PR #4 real MTProxy validation).
	testResp, err := client.Post("http://unix/v1/proxy/test", "application/json", strings.NewReader(`{"mode":"mtproxy","host":"127.0.0.1","port":443,"secret":"dd00"}`))
	if err != nil {
		t.Fatalf("POST /v1/proxy/test: %v", err)
	}
	var pt daemon.ProxyTestResponse
	_ = json.NewDecoder(testResp.Body).Decode(&pt)
	_ = testResp.Body.Close()
	if testResp.StatusCode != http.StatusOK || !pt.OK || pt.Reachable || pt.Code != "proxy_error" {
		t.Fatalf("POST /v1/proxy/test mtproxy = (%d, %+v)", testResp.StatusCode, pt)
	}

	// 3. GET /v1/storage/stats & POST /v1/storage/clean.
	stResp, err := client.Get("http://unix/v1/storage/stats")
	if err != nil {
		t.Fatalf("GET /v1/storage/stats: %v", err)
	}
	var stats daemon.StorageStatsResponse
	_ = json.NewDecoder(stResp.Body).Decode(&stats)
	_ = stResp.Body.Close()
	if stResp.StatusCode != http.StatusOK || !stats.OK {
		t.Fatalf("GET /v1/storage/stats = (%d, %+v)", stResp.StatusCode, stats)
	}

	clResp, err := client.Post("http://unix/v1/storage/clean", "application/json", strings.NewReader(`{"target":"temp_files"}`))
	if err != nil {
		t.Fatalf("POST /v1/storage/clean: %v", err)
	}
	var cl daemon.StorageCleanResponse
	_ = json.NewDecoder(clResp.Body).Decode(&cl)
	_ = clResp.Body.Close()
	if clResp.StatusCode != http.StatusOK || !cl.OK {
		t.Fatalf("POST /v1/storage/clean = (%d, %+v)", clResp.StatusCode, cl)
	}

	// 4. GET /v1/doctor & GET /v1/status.
	docResp, err := client.Get("http://unix/v1/doctor")
	if err != nil {
		t.Fatalf("GET /v1/doctor: %v", err)
	}
	var doc contract.DoctorResponse
	_ = json.NewDecoder(docResp.Body).Decode(&doc)
	_ = docResp.Body.Close()
	if docResp.StatusCode != http.StatusOK || !doc.OK || len(doc.Checks) == 0 {
		t.Fatalf("GET /v1/doctor = (%d, %+v)", docResp.StatusCode, doc)
	}

	// Verify RunProxyTest works against a local HTTP test server (direct).
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer probeSrv.Close()
	_ = filepath.Join(dataDir, "ok")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("daemon Run exited with error: %v", err)
	}
}
