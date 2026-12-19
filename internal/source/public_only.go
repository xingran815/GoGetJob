package source

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// A JSON-LD slug is a free URL, and since #75 it can come from a web form.
// Without a check, https://router.example/ could lead to a machine of the
// owner's own network, and the answer would show up on the page.

// sharedAddresses is 100.64.0.0/10 (RFC 6598): provider networks, and every
// machine of a tailnet.
var sharedAddresses = netip.MustParsePrefix("100.64.0.0/10")

// newPublicOnlyTransport returns Go's default transport, but it connects
// only to public addresses. The check runs after DNS, on the address that
// is really used, so a name that leads to a private address is refused too.
// A proxy from the environment is checked in the same way.
func newPublicOnlyTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: refusePrivateAddress}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = dialer.DialContext
	return transport
}

// refusePrivateAddress is a net.Dialer.Control: it runs right before each
// connection, and its error stops that connection. address is "ip:port".
func refusePrivateAddress(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("cannot read the address %q: %w", address, err)
	}
	if !isPublicAddress(addrPort.Addr()) {
		return fmt.Errorf("%s is not a public address", addrPort.Addr())
	}
	return nil
}

// isPublicAddress reports whether ip is on the internet: not loopback,
// private, link-local, shared (Tailscale), multicast or unspecified.
func isPublicAddress(ip netip.Addr) bool {
	ip = ip.Unmap() // ::ffff:127.0.0.1 is 127.0.0.1
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !sharedAddresses.Contains(ip)
}
