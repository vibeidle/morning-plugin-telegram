package botapi

import (
	"strings"
	"testing"
)

func TestNewClientInvalidBaseURLNeverLeaksCredentials(t *testing.T) {
	const secret = "s3cr3t-userinfo-xyz"
	const querySecret = "tok-query-999"
	for _, raw := range []string{
		"https://alice:" + secret + "@bad host/bot?token=" + querySecret,
		"ftp://alice:" + secret + "@api.telegram.org/?token=" + querySecret,
	} {
		_, err := NewClient("123456:fake-token", WithBaseURL(raw))
		if err == nil {
			t.Fatalf("NewClient(WithBaseURL(%q)) = nil, want error", raw)
		}
		msg := err.Error()
		if strings.Contains(msg, secret) || strings.Contains(msg, querySecret) {
			t.Errorf("error leaked URL credential/query: %q", msg)
		}
	}
}
