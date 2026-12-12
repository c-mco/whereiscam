package netutil

import (
	"fmt"
	"net"
	"net/http"
	"strings"
)

// TrustedProxies is an allow-list of reverse proxy addresses whose forwarded
// headers (Remote-User, CF-Connecting-IP, X-Forwarded-For) may be believed.
type TrustedProxies struct {
	nets []*net.IPNet
}

// ParseTrustedProxies accepts bare IPs or CIDRs. An empty list trusts nothing.
func ParseTrustedProxies(entries []string) (*TrustedProxies, error) {
	tp := &TrustedProxies{}
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if !strings.Contains(e, "/") {
			ip := net.ParseIP(e)
			if ip == nil {
				return nil, fmt.Errorf("invalid trusted proxy %q", e)
			}
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			e = fmt.Sprintf("%s/%d", ip.String(), bits)
		}
		_, n, err := net.ParseCIDR(e)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy %q: %w", e, err)
		}
		tp.nets = append(tp.nets, n)
	}
	return tp, nil
}

// Trusts reports whether the request's direct peer is a trusted proxy.
func (tp *TrustedProxies) Trusts(r *http.Request) bool {
	if tp == nil || len(tp.nets) == 0 {
		return false
	}
	ip := net.ParseIP(remoteHost(r))
	if ip == nil {
		return false
	}
	for _, n := range tp.nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// ClientIP returns the originating client IP.
//
// When the request came from a trusted proxy, or from a private or loopback
// address (a proxy on the same machine or network, such as nginx in Docker),
// it prefers CF-Connecting-IP: the site is reached through Cloudflare's
// tunnel, and Cloudflare sets that header to the real visitor on every
// request. What the proxy chain itself reports can't be relied on there: on
// stewart it has been Docker's gateway for everyone, and after nginx was
// recreated, one outside address for all tunnel traffic. Either way every
// visitor would share one rate limit. Then, from a trusted proxy only, it
// falls back to X-Real-IP, which the proxy overwrites with the address it saw,
// then the last X-Forwarded-For hop (appended by the proxy). Earlier XFF
// entries are client-controlled, and a CF-Connecting-IP from an outside peer
// is ignored, so callers out on the internet can't dodge per-IP limits.
func (tp *TrustedProxies) ClientIP(r *http.Request) string {
	peer := remoteHost(r)
	trusted := tp.Trusts(r)
	if trusted || isLocal(peer) {
		if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); net.ParseIP(ip) != nil {
			return ip
		}
	}
	if trusted {
		if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); net.ParseIP(ip) != nil {
			return ip
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			hops := strings.Split(xff, ",")
			if last := strings.TrimSpace(hops[len(hops)-1]); net.ParseIP(last) != nil {
				return last
			}
		}
	}
	return peer
}

func isLocal(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsPrivate() || ip.IsLoopback())
}

func remoteHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}
