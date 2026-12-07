package proxy

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

func (p *Proxy) restrictAdmin(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		policy := p.opts.AdminIPAllowlist
		if policy == nil {
			stored, err := p.store.AdminIPAllowlist()
			if err != nil {
				w.Header().Set("Cache-Control", "no-store")
				writeJSONError(w, http.StatusForbidden, "admin IP access unavailable")
				return
			}
			policy = &stored
		}
		if !policy.Allows(p.adminClientIP(r)) {
			w.Header().Set("Cache-Control", "no-store")
			writeJSONError(w, http.StatusForbidden, "admin access is unavailable from this IP address")
			return
		}
		handler(w, r)
	}
}

// Resolve a network identity strictly for admin authorization. A trusted
// proxy without a valid untrusted hop never counts as the browser's address.
func (p *Proxy) adminClientIP(r *http.Request) netip.Addr {
	peer := parseRemoteIP(r.RemoteAddr)
	if !p.isTrustedProxyIP(peer) {
		ip, _ := netip.AddrFromSlice(peer)
		return ip
	}
	lines := r.Header.Values("X-Forwarded-For")
	for i := len(lines) - 1; i >= 0; i-- {
		chain := strings.Split(lines[i], ",")
		for j := len(chain) - 1; j >= 0; j-- {
			ip := net.ParseIP(strings.TrimSpace(chain[j]))
			if ip == nil {
				return netip.Addr{}
			}
			if !p.isTrustedProxyIP(ip) {
				addr, _ := netip.AddrFromSlice(ip)
				return addr
			}
		}
	}
	return netip.Addr{}
}
