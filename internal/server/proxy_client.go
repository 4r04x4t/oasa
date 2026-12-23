package server

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

// clientAddressHeader carries the browser's IP address from the hybrid
// frontend to the worker, so per-IP limits (shared links, failed logins)
// count visitors rather than the frontend. The worker trusts it only on
// requests that carry the frontend's backend secret.
const clientAddressHeader = "X-Oasa-Client-Address"

// trustedProxiesEnv names the proxies in front of the frontend, normally the
// one that ends TLS. X-Forwarded-For counts only when it comes from them.
const trustedProxiesEnv = "OASA_FRONTEND_TRUSTED_PROXIES"

// parseTrustedProxies reads a comma-separated list of IP addresses and CIDR
// ranges.
func parseTrustedProxies(value string) ([]netip.Prefix, error) {
	var trusted []netip.Prefix
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(part)
		if addr, addrErr := netip.ParseAddr(part); addrErr == nil {
			prefix, err = addr.Prefix(addr.BitLen())
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not an IP address or CIDR range", trustedProxiesEnv, part)
		}
		trusted = append(trusted, prefix)
	}
	return trusted, nil
}

// setClientAddress replaces any client-sent value with the address the
// frontend saw or, behind trusted proxies, with the nearest address in
// X-Forwarded-For that is not one of them. Entries further left may be forged.
func setClientAddress(out, in *http.Request, trusted []netip.Prefix) {
	out.Header.Del(clientAddressHeader)
	peer, err := netip.ParseAddrPort(in.RemoteAddr)
	if err != nil {
		return
	}
	client := peer.Addr().Unmap()
	hops := strings.Split(strings.Join(in.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0 && isTrustedProxy(client, trusted); i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		client = hop.Unmap()
	}
	out.Header.Set(clientAddressHeader, client.WithZone("").String())
}

func isTrustedProxy(addr netip.Addr, trusted []netip.Prefix) bool {
	return slices.ContainsFunc(trusted, func(p netip.Prefix) bool { return p.Contains(addr.WithZone("")) })
}

// useClientAddress applies the frontend's client address to an
// authenticated request and removes the header.
func useClientAddress(r *http.Request) {
	value := r.Header.Get(clientAddressHeader)
	r.Header.Del(clientAddressHeader)
	if ip := net.ParseIP(value); ip != nil {
		r.RemoteAddr = net.JoinHostPort(ip.String(), "0")
	}
}
