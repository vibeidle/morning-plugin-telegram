package botapi

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/proxy"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

// BuildTransport constructs an *http.Transport configured according to proxyCfg.
// Supported modes: system (or empty), direct, socks5, http.
// Mode mtproxy is explicitly rejected with clear guidance because MTProxy only applies to MTProto engines.
func BuildTransport(proxyCfg config.ProxyConfig) (*http.Transport, error) {
	mode := strings.ToLower(strings.TrimSpace(proxyCfg.Mode))
	if mode == "" {
		mode = contract.ProxyModeSystem
	}

	baseDialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	tr := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	switch mode {
	case contract.ProxyModeSystem:
		tr.Proxy = func(req *http.Request) (*url.URL, error) {
			if req == nil || req.URL == nil {
				return nil, nil
			}
			ep := config.ResolveSystemProxy().ForHTTP(req.URL)
			if ep == nil {
				return nil, nil
			}
			return ep.URL(), nil
		}
		tr.DialContext = baseDialer.DialContext
		return tr, nil

	case contract.ProxyModeDirect:
		tr.DialContext = baseDialer.DialContext
		return tr, nil

	case contract.ProxyModeSOCKS5:
		if strings.TrimSpace(proxyCfg.Host) == "" || proxyCfg.Port <= 0 || proxyCfg.Port > 65535 {
			return nil, &APIError{
				Kind:        ErrKindProxyError,
				Description: "SOCKS5 proxy requires a valid host and port (1-65535)",
			}
		}
		addr := net.JoinHostPort(strings.TrimSpace(proxyCfg.Host), strconv.Itoa(proxyCfg.Port))
		var auth *proxy.Auth
		if proxyCfg.Username != "" || proxyCfg.Password != "" {
			auth = &proxy.Auth{
				User:     proxyCfg.Username,
				Password: proxyCfg.Password,
			}
		}
		dialer, err := proxy.SOCKS5("tcp", addr, auth, baseDialer)
		if err != nil {
			return nil, &APIError{
				Kind:        ErrKindProxyError,
				Description: fmt.Sprintf("configure SOCKS5 proxy %s failed", addr),
				Err:         err,
			}
		}
		if ctxDialer, ok := dialer.(proxy.ContextDialer); ok {
			tr.DialContext = ctxDialer.DialContext
		} else {
			tr.DialContext = func(_ context.Context, network, target string) (net.Conn, error) {
				return dialer.Dial(network, target)
			}
		}
		return tr, nil

	case contract.ProxyModeHTTP:
		if strings.TrimSpace(proxyCfg.Host) == "" || proxyCfg.Port <= 0 || proxyCfg.Port > 65535 {
			return nil, &APIError{
				Kind:        ErrKindProxyError,
				Description: "HTTP proxy requires a valid host and port (1-65535)",
			}
		}
		u := &url.URL{
			Scheme: "http",
			Host:   net.JoinHostPort(strings.TrimSpace(proxyCfg.Host), strconv.Itoa(proxyCfg.Port)),
		}
		if proxyCfg.Username != "" || proxyCfg.Password != "" {
			u.User = url.UserPassword(proxyCfg.Username, proxyCfg.Password)
		}
		tr.Proxy = http.ProxyURL(u)
		tr.DialContext = baseDialer.DialContext
		return tr, nil

	case contract.ProxyModeMTProxy:
		return nil, &APIError{
			Kind:        ErrKindProxyUnsupported,
			Description: "MTProxy is only supported by MTProto engines (User / MTProto Bot); Bot HTTPS requires direct, socks5, or http proxy",
		}

	default:
		return nil, &APIError{
			Kind:        ErrKindInvalidArgument,
			Description: fmt.Sprintf("unsupported proxy mode %q", proxyCfg.Mode),
		}
	}
}

// SameHostCheckRedirect blocks cross-host and scheme-downgrade redirects to prevent SSRF and token leaks.
func SameHostCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if len(via) >= 3 {
		return &APIError{
			Kind:        ErrKindRedirectBlocked,
			Description: "too many redirects",
		}
	}
	origin := via[0].URL
	if !strings.EqualFold(req.URL.Host, origin.Host) || !strings.EqualFold(req.URL.Scheme, origin.Scheme) {
		return &APIError{
			Kind:        ErrKindRedirectBlocked,
			Description: fmt.Sprintf("cross-host redirect from %s://%s to %s://%s is blocked", origin.Scheme, origin.Host, req.URL.Scheme, req.URL.Host),
		}
	}
	return nil
}
