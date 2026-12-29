package config

import (
	"net/url"
	"strings"
	"testing"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

func TestParseScutilProxy(t *testing.T) {
	sample := `<dictionary> {
  ExceptionsList : <array> {
    0 : 127.0.0.1
    1 : 192.168.0.0/16
    2 : localhost
    3 : *.local
  }
  HTTPEnable : 1
  HTTPPort : 6152
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 6152
  HTTPSProxy : 127.0.0.1
  SOCKSEnable : 1
  SOCKSPort : 6153
  SOCKSProxy : 127.0.0.1
}`
	got := ParseScutilProxy(sample)
	if got.HTTP == nil || got.HTTP.SafeLabel() != "http://127.0.0.1:6152" {
		t.Fatalf("HTTP = %+v, want http://127.0.0.1:6152", got.HTTP)
	}
	if got.SOCKS5 == nil || got.SOCKS5.SafeLabel() != "socks5://127.0.0.1:6153" {
		t.Fatalf("SOCKS5 = %+v, want socks5://127.0.0.1:6153", got.SOCKS5)
	}
	if !strings.Contains(got.NoProxy, "localhost") || !strings.Contains(got.NoProxy, "*.local") {
		t.Fatalf("NoProxy = %q, expected exceptions list", got.NoProxy)
	}
	if got.EffectiveSummary() != "http://127.0.0.1:6152 · socks5://127.0.0.1:6153" {
		t.Fatalf("EffectiveSummary = %q", got.EffectiveSummary())
	}

	// Disabled entries must not produce endpoints.
	disabled := `<dictionary> {
  HTTPEnable : 0
  HTTPPort : 6152
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 0
  SOCKSEnable : 0
}`
	gotDisabled := ParseScutilProxy(disabled)
	if gotDisabled.HTTP != nil || gotDisabled.SOCKS5 != nil {
		t.Fatalf("disabled scutil produced endpoints: %+v", gotDisabled)
	}
	if gotDisabled.EffectiveSummary() != "direct" {
		t.Fatalf("disabled EffectiveSummary = %q, want direct", gotDisabled.EffectiveSummary())
	}
}

func TestResolveSystemProxyPrecedenceAndRedaction(t *testing.T) {
	origLookup := lookupEnvFunc
	origOS := readOSProxyFunc
	t.Cleanup(func() {
		lookupEnvFunc = origLookup
		readOSProxyFunc = origOS
		ResetSystemProxyCache()
	})

	// Case 1: Env has credentials; EffectiveSummary must redact credentials.
	envMap := map[string]string{
		"https_proxy": "http://alice:super-secret-pass@127.0.0.1:6152",
		"all_proxy":   "socks5://bob:another-secret@127.0.0.1:6153",
		"no_proxy":    "internal.example.com",
	}
	lookupEnvFunc = func(k string) (string, bool) {
		v, ok := envMap[k]
		return v, ok
	}
	readOSProxyFunc = func() SystemProxy {
		t.Fatal("OS proxy probe should not run when env already sets both HTTP and SOCKS5")
		return SystemProxy{}
	}
	ResetSystemProxyCache()

	sp := ResolveSystemProxy()
	summary := sp.EffectiveSummary()
	if strings.Contains(summary, "super-secret-pass") || strings.Contains(summary, "another-secret") || strings.Contains(summary, "alice") {
		t.Fatalf("EffectiveSummary leaked credentials: %q", summary)
	}
	if summary != "http://127.0.0.1:6152 · socks5://127.0.0.1:6153" {
		t.Fatalf("EffectiveSummary = %q", summary)
	}

	// ForHTTP prefers HTTP, bypasses loopback and NO_PROXY.
	tgURL, _ := url.Parse("https://api.telegram.org/bot123/getMe")
	if ep := sp.ForHTTP(tgURL); ep == nil || ep.SafeLabel() != "http://127.0.0.1:6152" || ep.Password != "super-secret-pass" {
		t.Fatalf("ForHTTP(api.telegram.org) = %+v", ep)
	}
	loopURL, _ := url.Parse("http://127.0.0.1:18080/bot123/getMe")
	if ep := sp.ForHTTP(loopURL); ep != nil {
		t.Fatalf("ForHTTP(loopback) = %+v, want nil bypass", ep)
	}
	noProxyURL, _ := url.Parse("https://internal.example.com/test")
	if ep := sp.ForHTTP(noProxyURL); ep != nil {
		t.Fatalf("ForHTTP(no_proxy) = %+v, want nil bypass", ep)
	}

	// ForMTProto prefers SOCKS5 and bypasses loopback.
	if ep := sp.ForMTProto("149.154.167.50:443"); ep == nil || ep.SafeLabel() != "socks5://127.0.0.1:6153" || ep.Password != "another-secret" {
		t.Fatalf("ForMTProto(DC2) = %+v", ep)
	}
	if ep := sp.ForMTProto("127.0.0.1:4430"); ep != nil {
		t.Fatalf("ForMTProto(loopback) = %+v, want nil bypass", ep)
	}

	// Case 2: Empty env falls back to OS system proxy (GUI app launched from launchd).
	lookupEnvFunc = func(string) (string, bool) { return "", false }
	readOSProxyFunc = func() SystemProxy {
		return SystemProxy{
			HTTP:   &ProxyEndpoint{Scheme: "http", Host: "127.0.0.1", Port: 7890},
			SOCKS5: &ProxyEndpoint{Scheme: "socks5", Host: "127.0.0.1", Port: 7891},
		}
	}
	ResetSystemProxyCache()

	spOS := ResolveSystemProxy()
	if spOS.EffectiveSummary() != "http://127.0.0.1:7890 · socks5://127.0.0.1:7891" {
		t.Fatalf("OS fallback EffectiveSummary = %q", spOS.EffectiveSummary())
	}

	// Default ProxyConfig.Summary() uses system mode and includes Effective.
	ps := (ProxyConfig{}).Summary()
	if ps.Mode != contract.ProxyModeSystem {
		t.Fatalf("default ProxyConfig.Summary().Mode = %q, want system", ps.Mode)
	}
	if ps.Effective != "http://127.0.0.1:7890 · socks5://127.0.0.1:7891" {
		t.Fatalf("default ProxyConfig.Summary().Effective = %q", ps.Effective)
	}
}

func TestParseWindowsProxy(t *testing.T) {
	// Single host:port form
	single := ParseWindowsProxy("127.0.0.1:7890", "localhost;*.corp.local;<local>")
	if single.HTTP == nil || single.HTTP.SafeLabel() != "http://127.0.0.1:7890" {
		t.Fatalf("single HTTP = %+v, want http://127.0.0.1:7890", single.HTTP)
	}
	if single.SOCKS5 != nil {
		t.Fatalf("single SOCKS5 = %+v, want nil", single.SOCKS5)
	}
	if single.NoProxy != "localhost,*.corp.local" {
		t.Fatalf("single NoProxy = %q, want localhost,*.corp.local", single.NoProxy)
	}

	// Per-scheme form
	multi := ParseWindowsProxy("http=127.0.0.1:7890;https=127.0.0.1:7892;socks=127.0.0.1:7891", "")
	if multi.HTTP == nil || multi.HTTP.SafeLabel() != "http://127.0.0.1:7892" {
		t.Fatalf("multi HTTP = %+v, want https endpoint 7892", multi.HTTP)
	}
	if multi.SOCKS5 == nil || multi.SOCKS5.SafeLabel() != "socks5://127.0.0.1:7891" {
		t.Fatalf("multi SOCKS5 = %+v, want socks5://127.0.0.1:7891", multi.SOCKS5)
	}
	if multi.EffectiveSummary() != "http://127.0.0.1:7892 · socks5://127.0.0.1:7891" {
		t.Fatalf("multi EffectiveSummary = %q", multi.EffectiveSummary())
	}
}
