package tools

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

type staticResolver map[string][]netip.Addr

func (r staticResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	return r[host], nil
}

func TestResolvePublicIPsRejectsPrivateDNSResult(t *testing.T) {
	resolver := staticResolver{"example.test": {netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("127.0.0.1")}}
	if _, err := resolvePublicIPs(context.Background(), resolver, "example.test"); err == nil {
		t.Fatal("expected private DNS result rejection")
	}
}

func TestBrowserProxyRejectsPrivateConnectTarget(t *testing.T) {
	proxy := &browserProxy{resolver: staticResolver{"private.test": {netip.MustParseAddr("10.0.0.1")}}}
	if _, err := proxy.dialPublicHost(context.Background(), "https", "private.test", "443"); err == nil {
		t.Fatal("expected private CONNECT target rejection")
	}
}

func TestBrowserProxyRejectsPrivateHTTPRequest(t *testing.T) {
	proxy, err := newBrowserProxy(staticResolver{"private.test": {netip.MustParseAddr("10.0.0.1")}})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	proxyAddress, _ := url.Parse(proxy.URL())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyAddress)}}
	response, err := client.Get("http://private.test/resource")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", response.StatusCode)
	}
}

func TestBrowserProxyRejectsPrivateCONNECTRequest(t *testing.T) {
	proxy, err := newBrowserProxy(staticResolver{"private.test": {netip.MustParseAddr("10.0.0.1")}})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	connection, err := net.Dial("tcp", strings.TrimPrefix(proxy.URL(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if _, err := connection.Write([]byte("CONNECT private.test:443 HTTP/1.1\r\nHost: private.test:443\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(connection), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", response.StatusCode)
	}
}

func TestBrowserProxyTunnelsThroughUpstreamProxyToValidatedIP(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	connectTarget := make(chan string, 1)
	go func() {
		client, err := upstream.Accept()
		if err != nil {
			return
		}
		defer client.Close()
		request, err := http.ReadRequest(bufio.NewReader(client))
		if err != nil {
			return
		}
		connectTarget <- request.Method + " " + request.Host
		_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\nok"))
	}()

	var askedScheme, askedHost string
	proxy := &browserProxy{
		resolver: staticResolver{"site.test": {netip.MustParseAddr("203.0.113.7")}},
		dialer:   &net.Dialer{},
		proxyFor: func(scheme, host string) (*url.URL, error) {
			askedScheme, askedHost = scheme, host
			return &url.URL{Scheme: "http", Host: upstream.Addr().String()}, nil
		},
	}
	connection, err := proxy.dialPublicHost(context.Background(), "https", "site.test", "443")
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	buffer := make([]byte, 2)
	if _, err := connection.Read(buffer); err != nil || string(buffer) != "ok" {
		t.Fatalf("read = %q, %v", buffer, err)
	}
	if got := <-connectTarget; got != "CONNECT 203.0.113.7:443" {
		t.Fatalf("upstream request = %q", got)
	}
	if askedScheme != "https" || askedHost != "site.test:443" {
		t.Fatalf("proxy lookup = %s %s", askedScheme, askedHost)
	}
}
