package httpapi

import (
	"net/http"
	"net/netip"
	"strings"
)

// clientAddr returns the address the pre-authentication limiter keys on
// (§9.7). It is the TCP peer, unless the peer is a trusted proxy: then it is
// the rightmost X-Forwarded-For entry that is not a trusted proxy, because
// every entry left of the first untrusted hop could be forged by the client.
// An entry that does not parse stops the walk at the last trusted hop.
func clientAddr(r *http.Request, trusted []netip.Prefix) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{} // not a TCP peer (e.g. tests); one shared key
	}
	client := ap.Addr().Unmap()
	if !isTrusted(client, trusted) {
		return client
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		a, ok := parseHop(hops[i])
		if !ok {
			return client
		}
		client = a
		if !isTrusted(a, trusted) {
			return a
		}
	}
	return client
}

// parseHop reads one X-Forwarded-For entry: an address, an address with a
// port, or a bracketed IPv6 address without a port.
func parseHop(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = s[1 : len(s)-1]
	}
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Unmap(), true
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap(), true
	}
	return netip.Addr{}, false
}

func isTrusted(a netip.Addr, trusted []netip.Prefix) bool {
	for _, p := range trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// limitKey groups IPv6 clients by /64, the block one subscriber usually holds,
// so rotating addresses inside it does not multiply the limit.
func limitKey(a netip.Addr) string {
	if a.Is6() && !a.Is4In6() {
		p, _ := a.WithZone("").Prefix(64) // cannot fail for a valid IPv6 address without zone
		return p.String()
	}
	return a.String()
}
