package updater

import (
	"strings"
	"testing"
)

func TestValidateDownloadURLNeverLeaksCredentials(t *testing.T) {
	const secret = "s3cr3t-userinfo-xyz"
	const querySecret = "tok-query-999"
	for _, raw := range []string{
		"https://alice:" + secret + "@bad host/file.tar.gz?token=" + querySecret,
		"https://alice:" + secret + "@example.com/file.tar.gz?token=" + querySecret,
		"http://alice:" + secret + "@example.com/file.tar.gz?token=" + querySecret,
	} {
		err := validateDownloadURL(raw)
		if err == nil {
			t.Fatalf("validateDownloadURL(%q) = nil, want error", raw)
		}
		msg := err.Error()
		if strings.Contains(msg, secret) || strings.Contains(msg, querySecret) {
			t.Errorf("validateDownloadURL error leaked credential/query: %q", msg)
		}
	}
}
