package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

func doControlJSON(ctx context.Context, sockPath, method, route string, body any, dst any) error {
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return config.DialControl(ctx, sockPath)
			},
		},
	}

	var reqBody io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, "http://unix"+route, reqBody)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.Do(req)
	if err != nil {
		return &config.Error{
			Code:    config.ErrCodeServiceUnreachable,
			Message: "daemon.lock is held but control.sock is unreachable",
			Hint:    "check whether the daemon process is healthy or restart it",
			Err:     err,
		}
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var er contract.ErrorResponse
		if json.Unmarshal(rawResp, &er) == nil && er.Code != "" {
			return &config.Error{
				Code:    er.Code,
				Message: er.Message,
				Hint:    er.Hint,
			}
		}
		return &config.Error{
			Code:    "control_error",
			Message: fmt.Sprintf("control.sock %s %s returned HTTP %d", method, route, resp.StatusCode),
		}
	}
	if dst != nil && len(rawResp) > 0 {
		return json.Unmarshal(rawResp, dst)
	}
	return nil
}

func readStdinJSON(r io.Reader, dst any) error {
	raw, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return &config.Error{Code: "invalid_argument", Message: "failed to read stdin", Err: err}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return &config.Error{Code: "invalid_argument", Message: "empty JSON input on stdin"}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &config.Error{Code: "invalid_argument", Message: "invalid JSON input on stdin", Err: err}
	}
	return nil
}

// runExclusiveWrite enforces SPEC §2.2 single-writer invariant (M5):
//   - Acquires daemon.lock exclusively before performing offline disk writes so a daemon cannot start concurrently.
//   - If daemon.lock is already held, probes control.sock: if reachable, delegates to onDaemonOnline;
//     if unreachable, fails with service_unreachable and never falls back to offline write.
func runExclusiveWrite(ctx context.Context, layout config.Layout, onDaemonOnline func() error, offlineWrite func() error) error {
	lock, err := layout.AcquireDaemonLock()
	if err == nil {
		defer func() { _ = lock.Unlock() }()
		return offlineWrite()
	}
	if config.CodeOf(err) != config.ErrCodeLockHeld {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	probeErr := config.ProbeControlSocket(probeCtx, layout.ControlSocketPath())
	cancel()
	if probeErr != nil {
		if config.CodeOf(probeErr) == config.ErrCodeSocketPathTooLong {
			return probeErr
		}
		return &config.Error{
			Code:    config.ErrCodeServiceUnreachable,
			Message: "daemon.lock is held but control.sock is unreachable",
			Hint:    "check daemon health or restart the managed telegram-engine service before retrying",
			Err:     probeErr,
		}
	}
	return onDaemonOnline()
}
