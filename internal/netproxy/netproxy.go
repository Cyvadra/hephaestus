// Package netproxy holds the outbound proxy policy shared by every HTTP
// client in the process: DeepSeek's official API and the channels (the QQ
// bot API and the notification webhook) are always reached directly, and
// every other destination follows the standard proxy environment
// (HTTPS_PROXY, HTTP_PROXY, NO_PROXY and their lowercase forms), which
// ecosystem.config.cjs fills from HEPHAESTUS_PROXY_URL.
package netproxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	xproxy "golang.org/x/net/proxy"
)

// directHosts, and their subdomains, are reached without a proxy whatever
// the environment says: DeepSeek's official API, and the QQ bot API that the
// GoQQBot SDK calls for tokens, OpenAPI requests and its WebSocket gateway.
var directHosts = []string{
	"api.deepseek.com",
	"api.bot.qq.com",
	"api.sgroup.qq.com",
}

// IsDirect reports whether host (without port) bypasses the proxy.
func IsDirect(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	for _, direct := range directHosts {
		if host == direct || strings.HasSuffix(host, "."+direct) {
			return true
		}
	}
	return false
}

// Func is an http.Transport Proxy function implementing the policy.
func Func(req *http.Request) (*url.URL, error) {
	if req.URL != nil && IsDirect(req.URL.Hostname()) {
		return nil, nil
	}
	return http.ProxyFromEnvironment(req)
}

// Install applies the policy to http.DefaultTransport, which every client
// built without an explicit Transport uses, and to gorilla/websocket's
// DefaultDialer, which the QQ SDK dials its gateway with.
func Install() {
	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		transport.Proxy = Func
	}
	websocket.DefaultDialer.Proxy = Func
}

// DirectTransport returns a transport with http.DefaultTransport's settings
// that never uses a proxy, for clients whose destinations are not known in
// advance but must connect directly (channel webhooks and attachments).
func DirectTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return transport
}

// For returns the proxy a request with scheme to host would use, or nil for
// a direct connection.
func For(scheme, host string) (*url.URL, error) {
	return Func(&http.Request{URL: &url.URL{Scheme: scheme, Host: host}})
}

// DialVia opens a TCP connection to address through proxyURL: HTTP(S)
// proxies are tunnelled with CONNECT, SOCKS5 proxies through x/net/proxy.
// A nil proxyURL dials address directly.
func DialVia(ctx context.Context, dialer *net.Dialer, proxyURL *url.URL, address string) (net.Conn, error) {
	if proxyURL == nil {
		return dialer.DialContext(ctx, "tcp", address)
	}
	switch strings.ToLower(proxyURL.Scheme) {
	case "http", "https":
		return dialConnect(ctx, dialer, proxyURL, address)
	case "socks5", "socks5h":
		socks, err := xproxy.FromURL(proxyURL, dialer)
		if err != nil {
			return nil, err
		}
		if contextDialer, ok := socks.(xproxy.ContextDialer); ok {
			return contextDialer.DialContext(ctx, "tcp", address)
		}
		return socks.Dial("tcp", address)
	default:
		return nil, fmt.Errorf("netproxy: unsupported proxy scheme %q", proxyURL.Scheme)
	}
}

func dialConnect(ctx context.Context, dialer *net.Dialer, proxyURL *url.URL, address string) (net.Conn, error) {
	proxyAddress := proxyURL.Host
	if proxyURL.Port() == "" {
		port := "80"
		if strings.EqualFold(proxyURL.Scheme, "https") {
			port = "443"
		}
		proxyAddress = net.JoinHostPort(proxyURL.Hostname(), port)
	}
	conn, err := dialer.DialContext(ctx, "tcp", proxyAddress)
	if err != nil {
		return nil, fmt.Errorf("netproxy: dial proxy: %w", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)
	// The callback gets its own copy: conn is replaced by the TLS
	// connection below, and the raw one carries every deadline anyway.
	raw := conn
	stop := context.AfterFunc(ctx, func() { _ = raw.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	if strings.EqualFold(proxyURL.Scheme, "https") {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: proxyURL.Hostname()})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, fmt.Errorf("netproxy: proxy TLS handshake: %w", err)
		}
		conn = tlsConn
	}

	request := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: address},
		Host:   address,
		Header: make(http.Header),
	}
	if user := proxyURL.User; user != nil {
		password, _ := user.Password()
		credentials := base64.StdEncoding.EncodeToString([]byte(user.Username() + ":" + password))
		request.Header.Set("Proxy-Authorization", "Basic "+credentials)
	}
	if err := request.Write(conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("netproxy: send CONNECT: %w", err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("netproxy: read CONNECT response: %w", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("netproxy: proxy refused CONNECT %s: %s", address, response.Status)
	}
	if ctx.Err() != nil {
		conn.Close()
		return nil, ctx.Err()
	}
	_ = conn.SetDeadline(time.Time{})
	if reader.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: reader}, nil
	}
	return conn, nil
}

// bufferedConn returns bytes the CONNECT reader read past the response
// before reading from the connection itself.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
