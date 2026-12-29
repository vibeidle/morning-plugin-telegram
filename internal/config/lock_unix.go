//go:build !windows

package config

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func tryLockFile(f *os.File, path string) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return &Error{
				Code:    ErrCodeLockHeld,
				Message: fmt.Sprintf("lock already held: %s", path),
				Err:     err,
			}
		}
		return fmt.Errorf("flock %s: %w", path, err)
	}
	return nil
}

func unlockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
