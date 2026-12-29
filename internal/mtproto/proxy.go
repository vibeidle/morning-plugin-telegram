package mtproto

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/proxy"

	"github.com/gotd/td/mtproxy"
	"github.com/gotd/td/telegram/dcs"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

// ParseMTProxySecret decodes a hex or base64url MTProxy secret and validates it with gotd's mtproxy parser.
// M1: NEVER wrap or forward gotd's raw ParseSecret error because gotd formats secret bytes with %q.
func ParseMTProxySecret(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("mtproxy secret is required")
	}
	var decoded []byte
	if b, err := hex.DecodeString(s); err == nil && len(b) > 0 {
		decoded = b
	} else if b, err := base64.RawURLEncoding.DecodeString(s); err == nil && len(b) > 0 {
		decoded = b
	} else if b, err := base64.URLEncoding.DecodeString(s); err == nil && len(b) > 0 {
		decoded = b
	} else {
		return nil, fmt.Errorf("invalid mtproxy secret format or length")
	}
	if _, err := mtproxy.ParseSecret(decoded); err != nil {
		return nil, fmt.Errorf("invalid mtproxy secret format or length")
	}
	return decoded, nil
}

// BuildResolver constructs a gotd dcs.Resolver for system (default), direct, socks5,
// http (CONNECT tunnel + Obfuscated2), or mtproxy mode.
func BuildResolver(proxyCfg config.ProxyConfig) (dcs.Resolver, error) {
	mode := strings.ToLower(strings.TrimSpace(proxyCfg.Mode))
	if mode == "" {
		mode = contract.ProxyModeSystem
	}

	baseDialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	switch mode {
	case contract.ProxyModeSystem:
		dialFn := func(ctx context.Context, network, target string) (net.Conn, error) {
			ep := config.ResolveSystemProxy().ForMTProto(target)
			if ep == nil {
				return baseDialer.DialContext(ctx, network, target)
			}
			switch ep.Scheme {
			case "socks5":
				var auth *proxy.Auth
				if ep.Username != "" || ep.Password != "" {
					auth = &proxy.Auth{
						User:     ep.Username,
						Password: ep.Password,
					}
				}
				dialer, err := proxy.SOCKS5("tcp", ep.Address(), auth, baseDialer)
				if err != nil {
					return nil, fmt.Errorf("configure system socks5 proxy %s: %w", ep.Address(), err)
				}
				if ctxDialer, ok := dialer.(proxy.ContextDialer); ok {
					return ctxDialer.DialContext(ctx, network, target)
				}
				return dialer.Dial(network, target)
			case "http":
				return newHTTPConnectDialer(baseDialer, ep.Address(), ep.Username, ep.Password)(ctx, network, target)
			default:
				return baseDialer.DialContext(ctx, network, target)
			}
		}
		return dcs.Plain(dcs.PlainOptions{
			Dial:       dialFn,
			Obfuscated: true,
		}), nil

	case contract.ProxyModeDirect:
		return dcs.Plain(dcs.PlainOptions{
			Dial:       baseDialer.DialContext,
			Obfuscated: true,
		}), nil

	case contract.ProxyModeSOCKS5:
		if strings.TrimSpace(proxyCfg.Host) == "" || proxyCfg.Port <= 0 || proxyCfg.Port > 65535 {
			return nil, fmt.Errorf("socks5 proxy requires valid host and port (1-65535)")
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
			return nil, fmt.Errorf("configure socks5 proxy %s: %w", addr, err)
		}
		dialFn := func(ctx context.Context, network, target string) (net.Conn, error) {
			if ctxDialer, ok := dialer.(proxy.ContextDialer); ok {
				return ctxDialer.DialContext(ctx, network, target)
			}
			return dialer.Dial(network, target)
		}
		return dcs.Plain(dcs.PlainOptions{
			Dial:       dialFn,
			Obfuscated: true,
		}), nil

	case contract.ProxyModeHTTP:
		if strings.TrimSpace(proxyCfg.Host) == "" || proxyCfg.Port <= 0 || proxyCfg.Port > 65535 {
			return nil, fmt.Errorf("http proxy requires valid host and port (1-65535)")
		}
		proxyAddr := net.JoinHostPort(strings.TrimSpace(proxyCfg.Host), strconv.Itoa(proxyCfg.Port))
		connectDialer := newHTTPConnectDialer(baseDialer, proxyAddr, proxyCfg.Username, proxyCfg.Password)
		// SPEC §3.2: HTTP proxy uses HTTP CONNECT tunnel + dcs.Plain(Obfuscated: true), NEVER dcs.HTTP.
		return dcs.Plain(dcs.PlainOptions{
			Dial:       connectDialer,
			Obfuscated: true,
		}), nil

	case contract.ProxyModeMTProxy:
		if strings.TrimSpace(proxyCfg.Host) == "" || proxyCfg.Port <= 0 || proxyCfg.Port > 65535 {
			return nil, fmt.Errorf("mtproxy requires valid host and port (1-65535)")
		}
		secret, err := ParseMTProxySecret(proxyCfg.Secret)
		if err != nil {
			return nil, err
		}
		addr := net.JoinHostPort(strings.TrimSpace(proxyCfg.Host), strconv.Itoa(proxyCfg.Port))
		res, err := dcs.MTProxy(addr, secret, dcs.MTProxyOptions{
			Dial: baseDialer.DialContext,
		})
		if err != nil {
			// M1: never forward gotd mtproxy error which may contain secret bytes.
			return nil, fmt.Errorf("invalid mtproxy configuration")
		}
		return res, nil

	default:
		return nil, fmt.Errorf("unsupported proxy mode %q", proxyCfg.Mode)
	}
}

func newHTTPConnectDialer(base *net.Dialer, proxyAddr, username, password string) dcs.DialFunc {
	return func(ctx context.Context, network, targetAddr string) (net.Conn, error) {
		conn, err := base.DialContext(ctx, network, proxyAddr)
		if err != nil {
			return nil, fmt.Errorf("dial http proxy %s: %w", proxyAddr, err)
		}
		if dl, ok := ctx.Deadline(); ok {
			_ = conn.SetDeadline(dl)
		}
		req := &http.Request{
			Method: http.MethodConnect,
			URL:    &url.URL{Opaque: targetAddr},
			Host:   targetAddr,
			Header: make(http.Header),
		}
		req.Header.Set("Proxy-Connection", "Keep-Alive")
		if username != "" || password != "" {
			creds := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
			req.Header.Set("Proxy-Authorization", "Basic "+creds)
		}
		if err := req.Write(conn); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("write HTTP CONNECT to %s: %w", proxyAddr, err)
		}
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("read HTTP CONNECT response from %s: %w", proxyAddr, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			_ = conn.Close()
			return nil, fmt.Errorf("http proxy %s rejected CONNECT with status %d", proxyAddr, resp.StatusCode)
		}
		_ = conn.SetDeadline(time.Time{})
		if br.Buffered() > 0 {
			return &bufferedConn{Conn: conn, r: br}, nil
		}
		return conn, nil
	}
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// DefaultDCList returns dcs.Test() when TELEGRAM_MTPROTO_TEST_DC=1 is explicitly set
// for protocol-level integration against Telegram's official test DC cluster; otherwise dcs.Prod().
func DefaultDCList() dcs.List {
	if strings.TrimSpace(os.Getenv("TELEGRAM_MTPROTO_TEST_DC")) == "1" {
		return dcs.Test()
	}
	return dcs.Prod()
}

// TestMTProxy validates an MTProxy configuration and performs a real TCP + MTProxy handshake probe,
// returning the round-trip latency in milliseconds.
func TestMTProxy(ctx context.Context, cfg config.ProxyConfig) (int64, error) {
	resolver, err := BuildResolver(cfg)
	if err != nil {
		return 0, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	start := time.Now()
	conn, err := resolver.Primary(probeCtx, 2, DefaultDCList())
	if err != nil {
		return 0, fmt.Errorf("mtproxy handshake failed: %w", err)
	}
	_ = conn.Close()
	return time.Since(start).Milliseconds(), nil
}
