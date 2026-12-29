package config

import (
	"errors"
	"fmt"
)

const (
	ErrCodeServiceUnreachable = "service_unreachable"
	ErrCodeSocketPathTooLong  = "socket_path_too_long"
	ErrCodeGenerationConflict = "generation_conflict"
	ErrCodeLockHeld           = "lock_held"
	ErrCodeDaemonRunning      = "daemon_running"
	ErrCodeAccountConflict    = "common.conflict"
	ErrCodeInvalidAccountID   = "invalid_account_id"
)

// Error is a structured configuration/locking error with a stable machine code.
type Error struct {
	Code    string
	Message string
	Hint    string
	Err     error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error {
	return e.Err
}

// CodeOf extracts the structured error code if err wraps a *config.Error.
func CodeOf(err error) string {
	var ce *Error
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}
