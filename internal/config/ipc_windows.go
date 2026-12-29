//go:build windows

package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// MaxUnixSocketPathLen returns the maximum control endpoint length on Windows (named pipe limit).
func MaxUnixSocketPathLen() int {
	return 256
}

// ValidateSocketPath verifies that the Windows named pipe endpoint is non-empty and within limits.
func ValidateSocketPath(pipePath string) error {
	trimmed := strings.TrimSpace(pipePath)
	if trimmed == "" {
		return &Error{
			Code:    ErrCodeSocketPathTooLong,
			Message: "control pipe path is empty",
		}
	}
	if len(trimmed) > MaxUnixSocketPathLen() {
		return &Error{
			Code:    ErrCodeSocketPathTooLong,
			Message: fmt.Sprintf("control pipe path length %d exceeds limit %d: %s", len(trimmed), MaxUnixSocketPathLen(), trimmed),
		}
	}
	return nil
}

func currentUserSID() (*windows.SID, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	if tu == nil || tu.User.Sid == nil || !tu.User.Sid.IsValid() {
		return nil, errors.New("invalid current user SID")
	}
	return tu.User.Sid, nil
}

type tokenOwner struct {
	Owner *windows.SID
}

func currentTokenOwnerSID() (*windows.SID, error) {
	token := windows.GetCurrentProcessToken()
	var n uint32 = 64
	for {
		buf := make([]byte, n)
		err := windows.GetTokenInformation(token, windows.TokenOwner, &buf[0], uint32(len(buf)), &n)
		if err == nil {
			owner := (*tokenOwner)(unsafe.Pointer(&buf[0])).Owner
			if owner == nil || !owner.IsValid() {
				return nil, errors.New("invalid current token owner SID")
			}
			return owner.Copy()
		}
		if err != windows.ERROR_INSUFFICIENT_BUFFER || n == 0 {
			return nil, err
		}
	}
}

func namedPipeSDDL(withML bool) (string, error) {
	userSID, err := currentUserSID()
	if err != nil {
		return "", err
	}
	sddl := "D:P(A;;GA;;;" + userSID.String() + ")(A;;GA;;;SY)(A;;GA;;;BA)"
	if ownerSID, err := currentTokenOwnerSID(); err == nil &&
		!ownerSID.Equals(userSID) &&
		!ownerSID.IsWellKnown(windows.WinLocalSystemSid) &&
		!ownerSID.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		sddl += "(A;;GA;;;" + ownerSID.String() + ")"
	}
	if withML {
		sddl += "S:(ML;;NRNW;;;ME)"
	}
	return sddl, nil
}

func isSDDLFallbackError(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) ||
		errors.Is(err, windows.ERROR_INVALID_SECURITY_DESCR)
}

func controlSocketPath(dataDir string) string {
	sid := ""
	if userSID, err := currentUserSID(); err == nil {
		sid = userSID.String()
	}
	cleanDir := strings.ToLower(filepath.Clean(dataDir))
	sum := sha256.Sum256([]byte(sid + "\x00" + cleanDir))
	return `\\.\pipe\morning-telegram-ipc-` + hex.EncodeToString(sum[:8])
}

// ListenControl creates a per-user Windows named pipe listener for the local daemon control server.
func ListenControl(pipePath string) (net.Listener, error) {
	sddl, err := namedPipeSDDL(true)
	if err != nil {
		return nil, fmt.Errorf("inspect current user SID: %w", err)
	}
	ln, err := winio.ListenPipe(pipePath, &winio.PipeConfig{SecurityDescriptor: sddl})
	if err != nil && isSDDLFallbackError(err) {
		if fallback, fbErr := namedPipeSDDL(false); fbErr == nil {
			ln, err = winio.ListenPipe(pipePath, &winio.PipeConfig{SecurityDescriptor: fallback})
		}
	}
	if err != nil {
		return nil, fmt.Errorf("listen control pipe %s: %w", pipePath, err)
	}
	return ln, nil
}

// CleanupControl is a no-op on Windows because the kernel destroys named pipes when all handles close.
func CleanupControl(string) {}

// DialControl connects to the local daemon control named pipe.
func DialControl(ctx context.Context, pipePath string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, pipePath)
}
