package arcade

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
)

// ─── Trusted proxies and the connection scheme ────────────────────────────
//
// Security audit 2026-12, A-1/R07. The session cookie is Secure whenever the
// browser reached the panel over HTTPS. The panel knows that in two ways:
// the connection itself is TLS, or the operator declared the public origin
// (-public-origin). A third is added here for the common shape where TLS
// terminates in a proxy on the same host or network and no public origin is
// set: X-Forwarded-Proto: https, honoured ONLY when the direct peer is an
// address the operator listed in -trusted-proxies. From anyone else the
// header is the caller's claim, not the panel's knowledge, and is ignored:
// honouring it blindly would let a plaintext client ask for a Secure cookie.

// trustedProxies is the operator's list of proxy addresses, as prefixes.
type trustedProxies []netip.Prefix

// parseTrustedProxies reads IPs and CIDRs; a bare IP means that address
// alone. An entry that is neither refuses to start: a typo here would
// silently leave a proxy untrusted and its users with non-Secure cookies.
func parseTrustedProxies(list []string) (trustedProxies, error) {
	var out trustedProxies
	for _, raw := range list {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.Contains(raw, "/") {
			p, err := netip.ParsePrefix(raw)
			if err != nil {
				return nil, err
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(raw)
		if err != nil {
			return nil, err
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// contains reports whether ip, the address the connection actually came
// from, is one of the trusted proxies.
func (t trustedProxies) contains(ip netip.Addr) bool {
	ip = ip.Unmap()
	for _, p := range t {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// forwardedHTTPS reports whether a TRUSTED proxy says the browser used
// https. Only the first hop's value counts (the scheme of the client), and
// only from a peer on the list.
func (t trustedProxies) forwardedHTTPS(r *http.Request) bool {
	if len(t) == 0 {
		return false
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !t.contains(peer.Addr()) {
		return false
	}
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

type secureRequestKey struct{}

func withSecureRequest(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), secureRequestKey{}, true))
}

// requestScheme records, once per request and from the direct peer, whether
// the connection is to be treated as HTTPS. It must be outermost: inside it
// r.RemoteAddr is still the peer the socket came from.
func requestScheme(t trustedProxies, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if t.forwardedHTTPS(r) {
			r = withSecureRequest(r)
		}
		next.ServeHTTP(w, r)
	})
}
