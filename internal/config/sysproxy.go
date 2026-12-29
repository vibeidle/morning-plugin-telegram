package config

import (
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpproxy"
)

// ProxyEndpoint describes a resolved HTTP(S) or SOCKS5 proxy endpoint.
type ProxyEndpoint struct {
	Scheme   string // "http" or "socks5"
	Host     string
	Port     int
	Username string
	Password string
}

// Address returns host:port.
func (e *ProxyEndpoint) Address() string {
	if e == nil || e.Host == "" || e.Port <= 0 {
		return ""
	}
	return net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
}

// SafeLabel returns a credential-free scheme://host:port label suitable for UI/logs.
func (e *ProxyEndpoint) SafeLabel() string {
	if e == nil || e.Host == "" || e.Port <= 0 {
		return ""
	}
	return e.Scheme + "://" + e.Address()
}

// URL builds a *url.URL including optional credentials for net/http transport usage.
func (e *ProxyEndpoint) URL() *url.URL {
	if e == nil || e.Host == "" || e.Port <= 0 {
		return nil
	}
	u := &url.URL{
		Scheme: e.Scheme,
		Host:   e.Address(),
	}
	if e.Username != "" || e.Password != "" {
		u.User = url.UserPassword(e.Username, e.Password)
	}
	return u
}

// SystemProxy holds the effective proxy endpoints resolved from environment variables and OS settings.
type SystemProxy struct {
	HTTP    *ProxyEndpoint
	SOCKS5  *ProxyEndpoint
	NoProxy string
}

// EffectiveSummary returns a credential-free human summary of the resolved system proxy
// (e.g. "http://127.0.0.1:6152 · socks5://127.0.0.1:6153", "http://127.0.0.1:6152", or "direct").
func (s SystemProxy) EffectiveSummary() string {
	var parts []string
	if s.HTTP != nil {
		if label := s.HTTP.SafeLabel(); label != "" {
			parts = append(parts, label)
		}
	}
	if s.SOCKS5 != nil {
		if label := s.SOCKS5.SafeLabel(); label != "" {
			if len(parts) == 0 || parts[0] != label {
				parts = append(parts, label)
			}
		}
	}
	if len(parts) == 0 {
		return "direct"
	}
	return strings.Join(parts, " · ")
}

// ShouldBypass returns true when targetURL or host:port should bypass system proxies
// (loopback addresses or entries matching NO_PROXY / OS exception list).
func (s SystemProxy) ShouldBypass(target *url.URL) bool {
	if target == nil {
		return true
	}
	host := strings.TrimSpace(target.Hostname())
	if host == "" {
		return true
	}
	if isLoopbackHost(host) {
		return true
	}
	if strings.TrimSpace(s.NoProxy) == "" {
		return false
	}
	// Delegate RFC/Go NO_PROXY matching to golang.org/x/net/http/httpproxy.
	cfg := httpproxy.Config{
		HTTPProxy:  "http://127.0.0.1:1",
		HTTPSProxy: "http://127.0.0.1:1",
		NoProxy:    s.NoProxy,
	}
	u := *target
	if u.Scheme == "" {
		u.Scheme = "https"
	}
	proxyURL, err := cfg.ProxyFunc()(&u)
	return err == nil && proxyURL == nil
}

// ForHTTP picks the best proxy endpoint for an HTTP(S) request URL, respecting loopback and NO_PROXY.
// Prefers HTTP proxy, falling back to SOCKS5; returns nil when direct should be used.
func (s SystemProxy) ForHTTP(target *url.URL) *ProxyEndpoint {
	if s.ShouldBypass(target) {
		return nil
	}
	if s.HTTP != nil {
		return s.HTTP
	}
	if s.SOCKS5 != nil {
		return s.SOCKS5
	}
	return nil
}

// ForMTProto picks the best proxy endpoint for an MTProto TCP target ("host:port"),
// respecting loopback and NO_PROXY. Prefers SOCKS5, falling back to HTTP CONNECT.
func (s SystemProxy) ForMTProto(targetAddr string) *ProxyEndpoint {
	host, port, err := net.SplitHostPort(strings.TrimSpace(targetAddr))
	if err != nil {
		host = strings.TrimSpace(targetAddr)
		port = "443"
	}
	if host == "" {
		return nil
	}
	u := &url.URL{
		Scheme: "https",
		Host:   net.JoinHostPort(host, port),
	}
	if s.ShouldBypass(u) {
		return nil
	}
	if s.SOCKS5 != nil {
		return s.SOCKS5
	}
	if s.HTTP != nil {
		return s.HTTP
	}
	return nil
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// ParseProxyEndpoint parses a proxy URL string such as "http://127.0.0.1:6152",
// "socks5://user:pass@127.0.0.1:6153", "socks5h://127.0.0.1:1080", or "127.0.0.1:8080".
func ParseProxyEndpoint(raw string) *ProxyEndpoint {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	switch scheme {
	case "http", "https":
		scheme = "http"
	case "socks5", "socks5h":
		scheme = "socks5"
	default:
		return nil
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return nil
	}
	portStr := u.Port()
	var port int
	if portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p <= 0 || p > 65535 {
			return nil
		}
		port = p
	} else {
		switch scheme {
		case "http":
			port = 80
		case "socks5":
			port = 1080
		}
	}
	ep := &ProxyEndpoint{
		Scheme: scheme,
		Host:   host,
		Port:   port,
	}
	if u.User != nil {
		ep.Username = u.User.Username()
		ep.Password, _ = u.User.Password()
	}
	return ep
}

var (
	sysProxyMu    sync.Mutex
	sysProxyCache struct {
		loadedAt time.Time
		osProxy  SystemProxy
	}
	osProxyTTL = 5 * time.Second

	// Test seams (overridable in unit tests within package config).
	lookupEnvFunc   = os.LookupEnv
	readOSProxyFunc = readOSProxy
)

// ResetSystemProxyCache clears the cached OS proxy probe (used by tests).
func ResetSystemProxyCache() {
	sysProxyMu.Lock()
	defer sysProxyMu.Unlock()
	sysProxyCache.loadedAt = time.Time{}
	sysProxyCache.osProxy = SystemProxy{}
}

// ResolveSystemProxy resolves effective proxy endpoints from environment variables
// (HTTPS_PROXY / HTTP_PROXY / ALL_PROXY / NO_PROXY) with OS system proxy fallback
// (e.g. macOS scutil --proxy when launched as a GUI app without shell proxy env).
// When any proxy environment variable is configured, the environment overrides OS settings.
func ResolveSystemProxy() SystemProxy {
	envProxy := resolveEnvProxy(lookupEnvFunc)
	if envProxy.HTTP != nil || envProxy.SOCKS5 != nil {
		return envProxy
	}

	osProxy := getCachedOSProxy()
	osProxy.NoProxy = mergeNoProxy(envProxy.NoProxy, osProxy.NoProxy)
	return osProxy
}

func getCachedOSProxy() SystemProxy {
	sysProxyMu.Lock()
	if !sysProxyCache.loadedAt.IsZero() && time.Since(sysProxyCache.loadedAt) < osProxyTTL {
		cached := sysProxyCache.osProxy
		sysProxyMu.Unlock()
		return cached
	}
	reader := readOSProxyFunc
	sysProxyMu.Unlock()

	fresh := reader()

	sysProxyMu.Lock()
	sysProxyCache.osProxy = fresh
	sysProxyCache.loadedAt = time.Now()
	sysProxyMu.Unlock()
	return fresh
}

func resolveEnvProxy(getenv func(string) (string, bool)) SystemProxy {
	get := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := getenv(k); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}

	var out SystemProxy
	assign := func(raw string) {
		ep := ParseProxyEndpoint(raw)
		if ep == nil {
			return
		}
		switch ep.Scheme {
		case "http":
			if out.HTTP == nil {
				out.HTTP = ep
			}
		case "socks5":
			if out.SOCKS5 == nil {
				out.SOCKS5 = ep
			}
		}
	}

	assign(get("HTTPS_PROXY", "https_proxy"))
	assign(get("HTTP_PROXY", "http_proxy"))
	assign(get("ALL_PROXY", "all_proxy"))
	out.NoProxy = get("NO_PROXY", "no_proxy")
	return out
}

func mergeNoProxy(a, b string) string {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "," + b
	}
}

// ParseScutilProxy parses macOS `scutil --proxy` output into a SystemProxy.
// Exported for cross-platform deterministic unit testing.
func ParseScutilProxy(output string) SystemProxy {
	var (
		httpEnable, httpsEnable, socksEnable bool
		httpHost, httpsHost, socksHost       string
		httpPort, httpsPort, socksPort       int
		exceptions                           []string
		inExceptions                         bool
	)

	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if inExceptions {
			if line == "}" {
				inExceptions = false
				continue
			}
			if _, val, ok := strings.Cut(line, ":"); ok {
				entry := strings.TrimSpace(val)
				if entry != "" {
					exceptions = append(exceptions, entry)
				}
			}
			continue
		}
		if strings.HasPrefix(line, "ExceptionsList") && strings.Contains(line, "{") {
			inExceptions = true
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "HTTPEnable":
			httpEnable = val == "1"
		case "HTTPProxy":
			httpHost = val
		case "HTTPPort":
			httpPort, _ = strconv.Atoi(val)
		case "HTTPSEnable":
			httpsEnable = val == "1"
		case "HTTPSProxy":
			httpsHost = val
		case "HTTPSPort":
			httpsPort, _ = strconv.Atoi(val)
		case "SOCKSEnable":
			socksEnable = val == "1"
		case "SOCKSProxy":
			socksHost = val
		case "SOCKSPort":
			socksPort, _ = strconv.Atoi(val)
		}
	}

	var out SystemProxy
	if httpsEnable && httpsHost != "" && httpsPort > 0 && httpsPort <= 65535 {
		out.HTTP = &ProxyEndpoint{Scheme: "http", Host: httpsHost, Port: httpsPort}
	} else if httpEnable && httpHost != "" && httpPort > 0 && httpPort <= 65535 {
		out.HTTP = &ProxyEndpoint{Scheme: "http", Host: httpHost, Port: httpPort}
	}
	if socksEnable && socksHost != "" && socksPort > 0 && socksPort <= 65535 {
		out.SOCKS5 = &ProxyEndpoint{Scheme: "socks5", Host: socksHost, Port: socksPort}
	}
	if len(exceptions) > 0 {
		out.NoProxy = strings.Join(exceptions, ",")
	}
	return out
}

// ParseWindowsProxy parses Windows WinINet registry values (`ProxyServer` and `ProxyOverride`)
// into a SystemProxy. Exported for cross-platform deterministic unit testing.
// Supported ProxyServer forms:
//   - "127.0.0.1:7890" (applies to HTTP(S))
//   - "http=127.0.0.1:7890;https=127.0.0.1:7890;socks=127.0.0.1:7891"
func ParseWindowsProxy(proxyServer, proxyOverride string) SystemProxy {
	var out SystemProxy
	raw := strings.TrimSpace(proxyServer)
	if raw == "" {
		return out
	}

	if !strings.Contains(raw, "=") {
		ep := ParseProxyEndpoint(raw)
		if ep != nil {
			switch ep.Scheme {
			case "socks5":
				out.SOCKS5 = ep
			default:
				out.HTTP = ep
			}
		}
	} else {
		var httpEP, httpsEP, socksEP *ProxyEndpoint
		for _, entry := range strings.Split(raw, ";") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			k, v, ok := strings.Cut(entry, "=")
			if !ok {
				continue
			}
			k = strings.ToLower(strings.TrimSpace(k))
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			switch k {
			case "https":
				httpsEP = ParseProxyEndpoint(v)
			case "http":
				httpEP = ParseProxyEndpoint(v)
			case "socks", "socks5":
				if !strings.Contains(v, "://") {
					v = "socks5://" + v
				}
				socksEP = ParseProxyEndpoint(v)
			}
		}
		if httpsEP != nil {
			out.HTTP = httpsEP
		} else if httpEP != nil {
			out.HTTP = httpEP
		}
		if socksEP != nil {
			out.SOCKS5 = socksEP
		}
	}

	var bypass []string
	for _, item := range strings.Split(proxyOverride, ";") {
		item = strings.TrimSpace(item)
		if item == "" || strings.EqualFold(item, "<local>") {
			continue
		}
		bypass = append(bypass, item)
	}
	if len(bypass) > 0 {
		out.NoProxy = strings.Join(bypass, ",")
	}
	return out
}
