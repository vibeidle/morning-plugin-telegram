package daemon

// SetTestBotAPIBaseURL injects a local Bot API httptest.Server URL for Go tests without exposing
// any production CLI flag or environment variable (P5 / M16).
func SetTestBotAPIBaseURL(d *Daemon, baseURL string) {
	if d != nil {
		d.botAPIBaseURL = baseURL
	}
}
