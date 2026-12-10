package server

import (
	"net"
	"net/http"
)

// clientAddressHeader carries the browser's IP address from the hybrid
// frontend to the worker, so per-IP limits (shared links, failed logins)
// count visitors rather than the frontend. The worker trusts it only on
// requests that carry the frontend's backend secret.
const clientAddressHeader = "X-Oasa-Client-Address"

// setClientAddress replaces any client-sent value with the address the
// frontend saw.
func setClientAddress(out, in *http.Request) {
	out.Header.Del(clientAddressHeader)
	if host, _, err := net.SplitHostPort(in.RemoteAddr); err == nil && net.ParseIP(host) != nil {
		out.Header.Set(clientAddressHeader, host)
	}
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
