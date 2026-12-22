package media

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "1.1.1.1": true, "172.15.255.255": true, "172.32.0.1": true, "100.63.255.255": true, "100.128.0.1": true, "223.255.255.255": true,
		"2606:4700::1111": true, "2a00:1450::1": true, "::ffff:8.8.8.8": true, "64:ff9b::8.8.8.8": true,

		"0.0.0.0": false, "0.1.2.3": false, "10.0.0.1": false, "100.64.0.1": false, "100.127.255.255": false, "127.0.0.1": false, "127.1.2.3": false,
		"169.254.169.254": false, "172.16.0.1": false, "172.31.255.255": false, "192.0.0.1": false, "192.0.2.1": false, "192.88.99.1": false,
		"192.168.1.1": false, "198.18.0.1": false, "198.19.255.255": false, "198.51.100.1": false, "203.0.113.1": false, "224.0.0.1": false,
		"239.255.255.255": false, "240.0.0.1": false, "255.255.255.255": false, "168.63.129.16": false,

		"::": false, "::1": false, "::127.0.0.1": false, "fe80::1": false, "fe80::1%eth0": false, "2606:4700::1111%eth0": false, "fc00::1": false,
		"fd00:ec2::254": false, "fec0::1": false, "ff02::1": false, "100::1": false, "2001:db8::1": false, "2001::1": false, "2001:10::1": false,
		"2002:7f00:1::": false, "2002:808:808::": false, "3fff::1": false, "5f00::1": false, "64:ff9b:1::1": false,
		"::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false, "::ffff:169.254.169.254": false,
		"64:ff9b::127.0.0.1": false, "64:ff9b::10.0.0.1": false, "64:ff9b::a9fe:a9fe": false,
	} {
		if got := public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("public(%s) = %v, want %v", addr, got, want)
		}
	}
	if public(netip.Addr{}) {
		t.Error("public of no address = true")
	}
	for _, addr := range []string{"", "8.8.8.8", "example.com:443", "127.0.0.1:443", "[::1]:443"} {
		if publicOnly("tcp", addr, nil) == nil {
			t.Errorf("publicOnly(%q) = nil, want it refused", addr)
		}
	}
	if err := publicOnly("tcp", "8.8.8.8:443", nil); err != nil {
		t.Errorf("publicOnly of a public address = %v", err)
	}
}

func TestRequestsOnlyGoToPublicAddresses(t *testing.T) {
	// The fetcher's own client and transport, as New makes them.
	var reached atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.Write(mp4("avc1"))
	})
	secure, plain := httptest.NewTLSServer(handler), httptest.NewServer(handler)
	defer secure.Close()
	defer plain.Close()
	port := func(s *httptest.Server) string {
		return s.Listener.Addr().String()[strings.LastIndexByte(s.Listener.Addr().String(), ':'):]
	}

	addresses := map[string]string{ // and what the error says
		secure.URL + "/v.mp4":                                  errNotPublic.Error(),
		"https://localhost" + port(secure) + "/v.mp4":          errNotPublic.Error(), // known once it's resolved
		"https://[::ffff:127.0.0.1]" + port(secure) + "/v.mp4": errNotPublic.Error(),
		"https://0.0.0.0" + port(secure) + "/v.mp4":            errNotPublic.Error(),
		plain.URL + "/v.mp4":                                   "not an https address",
		"http://localhost" + port(plain) + "/v.mp4":            "not an https address",
	}
	for addr, want := range addresses {
		f := New(Tools{})
		if _, err := f.download(context.Background(), format{URL: addr}, 1<<20); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("download of %s = %v, want %q", addr, err, want)
		}
		if _, err := f.openStream(context.Background(), format{URL: addr}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("openStream of %s = %v, want %q", addr, err, want)
		}
		if _, err := f.location(context.Background(), addr); err == nil {
			t.Errorf("location(%s) = nil, want it refused", addr)
		}

		// The same after a redirect from somewhere public.
		own := f.http.Transport
		f.http.Transport = roundTripper(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "cdn.test" {
				return own.RoundTrip(r)
			}
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {addr}}, Body: http.NoBody, Request: r}, nil
		})
		if _, err := f.download(context.Background(), format{URL: "https://cdn.test/v.mp4"}, 1<<20); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("download after a redirect to %s = %v, want %q", addr, err, want)
		}
	}
	if n := reached.Load(); n != 0 {
		t.Errorf("%d requests reached a server on this machine", n)
	}
}

func TestNoProxy(t *testing.T) {
	// A proxy would look the names up itself.
	f := New(Tools{})
	for name, rt := range map[string]http.RoundTripper{"http": f.http.Transport, "redirects": f.redirects} {
		tr, ok := rt.(httpsOnly).next.(*http.Transport)
		if !ok || tr.Proxy != nil {
			t.Errorf("%s uses a proxy", name)
		}
	}
}

func TestAttachedNetworks(t *testing.T) {
	// A network this machine is on isn't the internet, though its addresses may be public ones.
	defer func(old func() ([]net.Addr, error)) { interfaceAddrs = old }(interfaceAddrs)
	interfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("8.8.4.4"), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.ParseIP("2606:4700::1"), Mask: net.CIDRMask(64, 128)},
		}, nil
	}
	for address, refused := range map[string]bool{
		"8.8.4.4:443": true, "8.8.4.200:443": true, "[::ffff:8.8.4.200]:443": true, "[2606:4700::abcd]:443": true,
		"8.8.8.8:443": false, "[2606:4700:0:1::1]:443": false,
	} {
		if err := publicOnly("tcp", address, nil); errors.Is(err, errNotPublic) != refused {
			t.Errorf("publicOnly(%s) = %v, want it refused: %v", address, err, refused)
		}
	}
}
