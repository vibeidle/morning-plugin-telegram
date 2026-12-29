//go:build !windows

package config

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// MaxUnixSocketPathLen returns the maximum byte length for a Unix domain socket path
// on the current platform (103 on Darwin, 107 on Linux).
func MaxUnixSocketPathLen() int {
	var raw syscall.RawSockaddrUnix
	return len(raw.Path) - 1
}

// ValidateSocketPath verifies that sockPath fits within the platform sun_path limit (P9).
func ValidateSocketPath(sockPath string) error {
	if strings.TrimSpace(sockPath) == "" {
		return &Error{
			Code:    ErrCodeSocketPathTooLong,
			Message: "control socket path is empty",
		}
	}
	maxLen := MaxUnixSocketPathLen()
	if len(sockPath) > maxLen {
		return &Error{
			Code:    ErrCodeSocketPathTooLong,
			Message: fmt.Sprintf("control socket path length %d exceeds platform limit %d: %s", len(sockPath), maxLen, sockPath),
			Hint:    "shorten MORNING_HOME or pass a shorter --data-dir",
		}
	}
	return nil
}

func controlSocketPath(dataDir string) string {
	return filepath.Join(dataDir, "control.sock")
}

// ListenControl removes any stale Unix domain socket (caller must hold daemon.lock),
// listens on sockPath, and restricts permissions to 0600.
func ListenControl(sockPath string) (net.Listener, error) {
	if err := os.Remove(sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale control.sock: %w", err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listen control.sock: %w", err)
	}
	if err := os.Chmod(sockPath, FilePerm); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("chmod control.sock: %w", err)
	}
	return ln, nil
}

// CleanupControl removes the Unix domain socket file on graceful daemon shutdown.
func CleanupControl(sockPath string) {
	_ = os.Remove(sockPath)
}

// DialControl connects to the local daemon control Unix domain socket.
func DialControl(ctx context.Context, sockPath string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	return dialer.DialContext(ctx, "unix", sockPath)
}
