// Package netguard decides which addresses OASA's outbound web connections
// may reach when they follow addresses it did not configure itself (search
// results, redirects, playlist entries): only the public internet, never
// loopback, private, link-local, multicast or documentation ranges. The
// stream finder, the server observer and the title connections share these
// rules; OASA_STREAM_FINDER_ALLOW_PRIVATE switches them off.
package netguard

import (
	"errors"
	"net"
	"net/netip"
)

// ErrBlockedAddress is returned when a request would reach a loopback,
// private, link-local or otherwise non-public address.
var ErrBlockedAddress = errors.New("address is not on the public internet")

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("2001:db8::/32"),
}

// PublicAddress reports whether addr is on the public internet.
func PublicAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// CheckDial accepts the "ip:port" address of a connection about to be made
// (a net.Dialer Control hook sees every resolved address, so a DNS answer
// pointing inward is refused too). It returns ErrBlockedAddress for a
// non-public address, and for an address that is not a literal IP.
func CheckDial(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !PublicAddress(addr) {
		return ErrBlockedAddress
	}
	return nil
}

// CheckHost refuses a URL host that is a literal non-public IP address. A
// host name passes: CheckDial decides once it is resolved.
func CheckHost(host string) error {
	if addr, err := netip.ParseAddr(host); err == nil && !PublicAddress(addr) {
		return ErrBlockedAddress
	}
	return nil
}
