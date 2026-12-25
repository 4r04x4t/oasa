package server

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"onlineaudiostreamarchiver/internal/settings"
)

// clientAddressHeader carries the browser's IP address from the hybrid
// frontend to the worker, so per-IP limits (shared links, failed logins)
// count visitors rather than the frontend. The worker trusts it only on
// requests that carry the frontend's backend secret.
const clientAddressHeader = "X-Oasa-Client-Address"

// forwardedForHeader lists the addresses a request came from; every proxy
// adds the one it saw at the end.
const forwardedForHeader = "X-Forwarded-For"

// trustedProxiesEnv names the proxies in front of the frontend, normally the
// one that ends TLS. X-Forwarded-For counts only when it comes from them.
const trustedProxiesEnv = "OASA_FRONTEND_TRUSTED_PROXIES"

// parseTrustedProxies reads a comma-separated list of IP addresses and CIDR
// ranges.
func parseTrustedProxies(value string) ([]netip.Prefix, error) {
	trusted, err := settings.ParsePrefixes(value)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", trustedProxiesEnv, err)
	}
	return trusted, nil
}

// setClientAddress replaces any client-sent value with the address of the
// visitor.
func setClientAddress(out, in *http.Request, trusted []netip.Prefix) {
	out.Header.Del(clientAddressHeader)
	if client, ok := visitorAddress(in, trusted); ok {
		out.Header.Set(clientAddressHeader, client)
	}
}

// visitorAddress is the connecting address or, behind trusted proxies, the
// nearest address in X-Forwarded-For that is not one of them. Entries further
// left may be forged. ok is false when the connecting address is unknown.
func visitorAddress(in *http.Request, trusted []netip.Prefix) (address string, ok bool) {
	peer, err := netip.ParseAddrPort(in.RemoteAddr)
	if err != nil {
		return "", false
	}
	client := peer.Addr().Unmap()
	hops := strings.Split(strings.Join(in.Header.Values(forwardedForHeader), ","), ",")
	for i := len(hops) - 1; i >= 0 && isTrustedProxy(client, trusted); i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		client = hop.Unmap()
	}
	return client.WithZone("").String(), true
}

// believeTrustedProxies makes the visitor's address the address of a request
// that came through one of the TrustedProxies. The header is removed, so that
// it is used only once.
func (s *Server) believeTrustedProxies(r *http.Request) {
	if len(s.TrustedProxies) == 0 {
		return
	}
	if client, ok := visitorAddress(r, s.TrustedProxies); ok {
		r.RemoteAddr = net.JoinHostPort(client, "0")
	}
	r.Header.Del(forwardedForHeader)
}

func isTrustedProxy(addr netip.Addr, trusted []netip.Prefix) bool {
	return slices.ContainsFunc(trusted, func(p netip.Prefix) bool { return p.Contains(addr.WithZone("")) })
}

// useClientAddress applies the frontend's client address to an
// authenticated request and removes the header. It also removes
// X-Forwarded-For, which names the frontend when a proxy stands between it and
// the worker: OASA_TRUSTED_PROXIES must not replace the visitor's address by
// that.
func useClientAddress(r *http.Request) {
	value := r.Header.Get(clientAddressHeader)
	r.Header.Del(clientAddressHeader)
	r.Header.Del(forwardedForHeader)
	if ip := net.ParseIP(value); ip != nil {
		r.RemoteAddr = net.JoinHostPort(ip.String(), "0")
	}
}
