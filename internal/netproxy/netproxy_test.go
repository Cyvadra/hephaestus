package netproxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestFuncBypassesDirectHostsOnly(t *testing.T) {
	// http.ProxyFromEnvironment reads the environment once per process, so
	// this is the only test that may consult it.
	t.Setenv("HTTPS_PROXY", "http://proxy.example:7890")
	t.Setenv("HTTP_PROXY", "http://proxy.example:7890")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")

	cases := map[string]bool{
		"https://api.deepseek.com/chat/completions":     false,
		"https://API.DeepSeek.com./v1/tools/search":     false,
		"https://api.anthropic.com/v1/messages":         true,
		"https://api.search.brave.com/res/v1/web":       true,
		"https://chat.deepseek.com/":                    true,
		"https://api.deepseek.com.evil.example/path":    true,
		"https://api.bot.qq.com/app/getAppAccessToken":  false,
		"https://api.sgroup.qq.com/v2/users/x/messages": false,
		"wss://api.sgroup.qq.com/websocket":             false,
		"https://sandbox.api.sgroup.qq.com/gateway":     false,
		"https://www.qq.com/":                           true,
		"https://evilapi.sgroup.qq.com.example/":        true,
	}
	for raw, wantProxy := range cases {
		target, _ := url.Parse(raw)
		got, err := Func(&http.Request{URL: target})
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if (got != nil) != wantProxy {
			t.Errorf("%s: proxy = %v, want proxied %v", raw, got, wantProxy)
		}
	}
}

func TestDialViaHTTPConnect(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		conn, err := target.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("hello"))
	}()

	proxyListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyListener.Close()
	gotTarget := make(chan string, 1)
	gotAuth := make(chan string, 1)
	go func() {
		client, err := proxyListener.Accept()
		if err != nil {
			return
		}
		defer client.Close()
		request, err := http.ReadRequest(bufio.NewReader(client))
		if err != nil {
			return
		}
		gotTarget <- request.Host
		gotAuth <- request.Header.Get("Proxy-Authorization")
		upstream, err := net.Dial("tcp", request.Host)
		if err != nil {
			return
		}
		defer upstream.Close()
		_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		_, _ = io.Copy(client, upstream)
	}()

	proxyURL := &url.URL{Scheme: "http", Host: proxyListener.Addr().String(), User: url.UserPassword("u", "p")}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := DialVia(ctx, &net.Dialer{}, proxyURL, target.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	body, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "hello" {
		t.Fatalf("body = %q", body)
	}
	if got := <-gotTarget; got != target.Addr().String() {
		t.Fatalf("CONNECT target = %q", got)
	}
	if got := <-gotAuth; got != "Basic dTpw" {
		t.Fatalf("Proxy-Authorization = %q", got)
	}
}

func TestDialViaRefusedConnect(t *testing.T) {
	proxyListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyListener.Close()
	go func() {
		client, err := proxyListener.Accept()
		if err != nil {
			return
		}
		defer client.Close()
		_, _ = http.ReadRequest(bufio.NewReader(client))
		_, _ = client.Write([]byte("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n"))
	}()
	proxyURL := &url.URL{Scheme: "http", Host: proxyListener.Addr().String()}
	if _, err := DialVia(context.Background(), &net.Dialer{}, proxyURL, "203.0.113.1:443"); err == nil {
		t.Fatal("expected refused CONNECT to fail")
	}
}

func TestDialViaRejectsUnknownScheme(t *testing.T) {
	if _, err := DialVia(context.Background(), &net.Dialer{}, &url.URL{Scheme: "ftp", Host: "x:1"}, "203.0.113.1:443"); err == nil {
		t.Fatal("expected unsupported scheme error")
	}
}

func TestDirectTransportNeverProxies(t *testing.T) {
	Install()
	if DirectTransport().Proxy != nil {
		t.Fatal("DirectTransport has a proxy function")
	}
	if http.DefaultTransport.(*http.Transport).Proxy == nil {
		t.Fatal("DirectTransport changed http.DefaultTransport")
	}
}
