package botapi

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrorKind classifies Telegram Bot API and transport errors into stable categories.
type ErrorKind string

const (
	ErrKindUnknown          ErrorKind = "unknown"
	ErrKindAuthExpired      ErrorKind = "auth_expired"
	ErrKindWebhookConflict  ErrorKind = "webhook_conflict"
	ErrKindFloodWait        ErrorKind = "flood_wait"
	ErrKindTooLarge         ErrorKind = "media_too_large"
	ErrKindInvalidArgument  ErrorKind = "invalid_argument"
	ErrKindNotFound         ErrorKind = "not_found"
	ErrKindForbidden        ErrorKind = "forbidden"
	ErrKindBadRequest       ErrorKind = "bad_request"
	ErrKindProxyUnsupported ErrorKind = "proxy_unsupported"
	ErrKindProxyError       ErrorKind = "proxy_error"
	ErrKindRedirectBlocked  ErrorKind = "redirect_blocked"
	ErrKindUpstream         ErrorKind = "upstream_error"
)

// APIError is a sanitized error returned by Client.
type APIError struct {
	Kind        ErrorKind
	Method      string
	HTTPStatus  int
	ErrorCode   int
	Description string
	RetryAfter  int
	Err         error
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("botapi")
	if e.Method != "" {
		b.WriteString(" ")
		b.WriteString(e.Method)
	}
	if e.Kind != "" {
		b.WriteString(" [")
		b.WriteString(string(e.Kind))
		b.WriteString("]")
	}
	if e.HTTPStatus > 0 {
		fmt.Fprintf(&b, " (http %d", e.HTTPStatus)
		if e.ErrorCode > 0 && e.ErrorCode != e.HTTPStatus {
			fmt.Fprintf(&b, ", code %d", e.ErrorCode)
		}
		if e.RetryAfter > 0 {
			fmt.Fprintf(&b, ", retry_after=%ds", e.RetryAfter)
		}
		b.WriteString(")")
	}
	if e.Description != "" {
		b.WriteString(": ")
		b.WriteString(e.Description)
	} else if e.Err != nil {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	return b.String()
}

func (e *APIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// KindOf extracts the ErrorKind from an error if it wraps *APIError.
func KindOf(err error) ErrorKind {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Kind
	}
	return ""
}

// RetryAfterOf extracts the Telegram retry_after seconds if err wraps a flood_wait *APIError.
func RetryAfterOf(err error) int {
	var ae *APIError
	if errors.As(err, &ae) && ae.RetryAfter > 0 {
		return ae.RetryAfter
	}
	return 0
}

// RedactToken strips every occurrence of /bot<token>/, bot<token>, and raw <token> from s.
func RedactToken(s, token string) string {
	if s == "" || token == "" {
		return s
	}
	r := strings.NewReplacer(
		"/bot"+token+"/", "/bot<redacted>/",
		"bot"+token, "bot<redacted>",
		token, "<redacted>",
	)
	return r.Replace(s)
}

// SanitizeWebhookURL strips path, query, fragment, and userinfo from a Telegram webhook URL
// (which commonly embeds a secret token or /bot<token>/ segment) and scrubs any token occurrence.
func SanitizeWebhookURL(rawURL, token string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<redacted>"
	}
	return RedactToken(u.Scheme+"://"+u.Host, token)
}

// SanitizeError recursively scrubs bot tokens from *url.Error and any wrapped error messages.
func SanitizeError(err error, token string) error {
	if err == nil || token == "" {
		return err
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		cleanUE := &url.Error{
			Op:  ue.Op,
			URL: RedactToken(ue.URL, token),
			Err: SanitizeError(ue.Err, token),
		}
		return cleanUE
	}
	var ae *APIError
	if errors.As(err, &ae) {
		clone := *ae
		clone.Description = RedactToken(clone.Description, token)
		clone.Err = SanitizeError(clone.Err, token)
		return &clone
	}
	msg := err.Error()
	clean := RedactToken(msg, token)
	if clean == msg {
		return err
	}
	return &sanitizedError{msg: clean}
}

type sanitizedError struct {
	msg string
}

func (e *sanitizedError) Error() string {
	return e.msg
}
