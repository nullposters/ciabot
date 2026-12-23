package media

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// newTransport is how the bot itself asks for anything here: over https alone, and only at public
// addresses. The address is checked as a connection is made, after the name is resolved, so it holds
// for every redirect and whatever a name resolves to. No proxy is used: one would do the resolving.
func newTransport(maxHeader int64) http.RoundTripper {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: publicOnly}
	return httpsOnly{&http.Transport{
		DialContext:            d.DialContext,
		ForceAttemptHTTP2:      true,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  30 * time.Second,
		IdleConnTimeout:        30 * time.Second,
		MaxResponseHeaderBytes: maxHeader,
	}}
}

// httpsOnly refuses a request that isn't https: the first one, and each redirect.
type httpsOnly struct{ next http.RoundTripper }

func (h httpsOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, fmt.Errorf("not an https address: %s", req.URL.Scheme)
	}
	return h.next.RoundTrip(req)
}

var errNotPublic = errors.New("not a public address")

// publicOnly is a net.Dialer's Control: it refuses to connect to an address that isn't public.
func publicOnly(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !public(ap.Addr()) || onLocalNetwork(ap.Addr()) {
		return errNotPublic
	}
	return nil
}

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, s := range list {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

var (
	// special4 are the IPv4 ranges that aren't public (IANA's special-purpose registry, multicast and
	// the reserved top), and the address a cloud gives its own services on every machine.
	special4 = prefixes("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"168.63.129.16/32")
	// global6 is all of IPv6 that's handed out as public; special6 are the parts of it that aren't.
	// 2001::/23 and 2002::/16 hold the tunnels that wrap an IPv4 address.
	global6  = netip.MustParsePrefix("2000::/3")
	special6 = prefixes("2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20")
	// nat64 is IPv4 as a host with IPv6 alone sees it: the last four bytes are the address.
	nat64 = netip.MustParsePrefix("64:ff9b::/96")
)

// public reports whether a is an address on the public internet.
func public(a netip.Addr) bool {
	a = a.Unmap()
	if a.Zone() != "" {
		return false
	}
	if nat64.Contains(a) {
		b := a.As16()
		a = netip.AddrFrom4([4]byte(b[12:]))
	}
	special := special4
	if a.Is6() {
		if !global6.Contains(a) {
			return false
		}
		special = special6
	}
	for _, p := range special {
		if p.Contains(a) {
			return false
		}
	}
	return a.IsValid()
}

// interfaceAddrs are this machine's addresses, each with its network; a variable for tests.
var interfaceAddrs = net.InterfaceAddrs

// onLocalNetwork reports whether a is this machine or on a network it's attached to: with IPv6 those
// have public addresses too. It's false when the system doesn't say.
func onLocalNetwork(a netip.Addr) bool {
	a = a.Unmap()
	addrs, _ := interfaceAddrs()
	for _, n := range addrs {
		if p, err := netip.ParsePrefix(n.String()); err == nil && p.Bits() > 0 && p.Contains(a) {
			return true
		}
	}
	return false
}
