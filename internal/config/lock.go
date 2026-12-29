package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// FileLock holds an exclusive advisory flock on a 0600 lock file.
type FileLock struct {
	mu     sync.Mutex
	file   *os.File
	path   string
	closed bool
}

// AcquireTry acquires an exclusive non-blocking lock on path.
// If another holder already owns the lock, returns *Error with Code=ErrCodeLockHeld.
func AcquireTry(path string) (*FileLock, error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	if err := tryLockFile(f, path); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &FileLock{file: f, path: path}, nil
}

// AcquireBlocking acquires an exclusive lock on path, respecting context cancellation.
func AcquireBlocking(ctx context.Context, path string) (*FileLock, error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	for {
		err := tryLockFile(f, path)
		if err == nil {
			return &FileLock{file: f, path: path}, nil
		}
		if CodeOf(err) != ErrCodeLockHeld {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// Unlock releases the lock and closes the underlying file descriptor.
func (l *FileLock) Unlock() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	unlockErr := unlockFile(l.file)
	closeErr := l.file.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}

// Path returns the lock file path.
func (l *FileLock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

func openLockFile(path string) (*os.File, error) {
	if err := ensureDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, FilePerm)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", path, err)
	}
	if err := f.Chmod(FilePerm); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("chmod lock file %s: %w", path, err)
	}
	return f, nil
}

// AcquireDaemonLock acquires the singleton daemon.lock (non-blocking).
func (l Layout) AcquireDaemonLock() (*FileLock, error) {
	if err := l.EnsureRoot(); err != nil {
		return nil, err
	}
	return AcquireTry(l.DaemonLockPath())
}

// AcquireCredentialsLock acquires the credentials.lock mutex (blocking with ctx).
func (l Layout) AcquireCredentialsLock(ctx context.Context) (*FileLock, error) {
	if err := l.EnsureRoot(); err != nil {
		return nil, err
	}
	return AcquireBlocking(ctx, l.CredentialsLockPath())
}

// AcquireAccountLock acquires the per-account account.lock (non-blocking).
func (l Layout) AcquireAccountLock(accountID string) (*FileLock, error) {
	if _, err := l.EnsureAccountDirs(accountID); err != nil {
		return nil, err
	}
	p, err := l.AccountLockPath(accountID)
	if err != nil {
		return nil, err
	}
	return AcquireTry(p)
}

// IsDaemonLocked reports whether daemon.lock is currently held by another open file description.
func (l Layout) IsDaemonLocked() (bool, error) {
	lockPath := l.DaemonLockPath()
	if _, err := os.Stat(lockPath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	lock, err := AcquireTry(lockPath)
	if err != nil {
		if CodeOf(err) == ErrCodeLockHeld {
			return true, nil
		}
		return false, err
	}
	_ = lock.Unlock()
	return false, nil
}

// ProbeControlSocket checks whether the local daemon control endpoint is accepting connections.
func ProbeControlSocket(ctx context.Context, sockPath string) error {
	if err := ValidateSocketPath(sockPath); err != nil {
		return err
	}
	conn, err := DialControl(ctx, sockPath)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

// CheckOfflineWriteAllowed enforces SPEC §2.2 single-writer rules for offline CLI mutations:
//   - If daemon.lock is held and control.sock is unreachable -> service_unreachable (never fall back to offline write).
//   - If daemon.lock is held and control.sock is reachable -> daemon_running (caller must route via control.sock).
//   - Only when daemon.lock is NOT held is offline write under credentials.lock permitted.
func (l Layout) CheckOfflineWriteAllowed(ctx context.Context) error {
	locked, err := l.IsDaemonLocked()
	if err != nil {
		return err
	}
	if !locked {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := ProbeControlSocket(probeCtx, l.ControlSocketPath()); err != nil {
		if CodeOf(err) == ErrCodeSocketPathTooLong {
			return err
		}
		return &Error{
			Code:    ErrCodeServiceUnreachable,
			Message: "daemon.lock is held but control.sock is unreachable",
			Hint:    "check daemon health or restart the managed telegram-engine service before retrying",
			Err:     err,
		}
	}
	return &Error{
		Code:    ErrCodeDaemonRunning,
		Message: "daemon is running; perform writes through control.sock",
	}
}
