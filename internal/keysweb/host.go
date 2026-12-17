package keysweb

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
)

// HostRefused is the body of the 421 answer to a request whose Host header
// is not on the allow list.
const HostRefused = "neokvmd: this address name is not allowed here. Use the address the server listens on, or start the server with --tls-name NAME."

// maxLoggedHosts caps how many distinct refused Host values are remembered
// for logging.
const maxLoggedHosts = 32

// HostAllow is the list of Host header values the server answers. It stops
// DNS rebinding: a page on another site that points its own name at this
// server sends that name as Host, and same-origin checks alone would pass.
type HostAllow struct {
	port     int                 // bound port
	tls      bool                // scheme is https
	ips      map[netip.Addr]bool // IP literals allowed with the bound port
	names    map[string]bool     // names allowed with the bound port
	anyIP    bool                // listening on every interface
	loopback bool                // listening on a loopback address

	// Logf logs a refusal. It defaults to log.Printf.
	Logf func(format string, args ...any)

	mu      sync.Mutex
	logged  map[string]bool
	capNote bool
}

// NewHostAllow builds the allow list from the address the listener is
// bound to (so a --listen port of 0 is already resolved), the host part of
// --listen as given, the --tls-name values, and whether the server answers
// HTTPS.
//
// The bound IP and port are always allowed. A loopback bound IP also allows
// localhost, 127.0.0.1 and [::1]. An unspecified bound IP (0.0.0.0, ::)
// allows any IP literal. Every name in names, and the --listen host when it
// is a name, is allowed. All of these only with the bound port; a Host with
// no port counts as the default port of the scheme.
func NewHostAllow(bound net.Addr, listenHost string, names []string, tls bool) (*HostAllow, error) {
	ap, err := netip.ParseAddrPort(bound.String())
	if err != nil {
		return nil, fmt.Errorf("listener address %q: %w", bound.String(), err)
	}
	a := &HostAllow{
		port:   int(ap.Port()),
		tls:    tls,
		ips:    map[netip.Addr]bool{},
		names:  map[string]bool{},
		logged: map[string]bool{},
		Logf:   log.Printf,
	}
	ip := canonIP(ap.Addr())
	switch {
	case ip.IsUnspecified():
		a.anyIP = true
	case ip.IsLoopback():
		a.loopback = true
		a.ips[ip] = true
	default:
		a.ips[ip] = true
	}
	for _, n := range append([]string{listenHost}, names...) {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if ip, err := netip.ParseAddr(strings.Trim(n, "[]")); err == nil {
			if ip = canonIP(ip); !ip.IsUnspecified() {
				a.ips[ip] = true
			}
			continue
		}
		if name, ok := canonName(n); ok {
			a.names[name] = true
		}
	}
	return a, nil
}

// Allowed reports whether host, the Host header of a request, is on the
// list.
func (a *HostAllow) Allowed(host string) bool {
	h, port, ok := splitHost(host)
	if !ok {
		return false
	}
	if port < 0 {
		port = 80
		if a.tls {
			port = 443
		}
	}
	if port != a.port {
		return false
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		ip = canonIP(ip)
		if a.anyIP || a.ips[ip] {
			return true
		}
		return a.loopback && (ip == netip.AddrFrom4([4]byte{127, 0, 0, 1}) || ip == netip.IPv6Loopback())
	}
	name, ok := canonName(h)
	if !ok {
		return false
	}
	return a.names[name] || (a.loopback && name == "localhost")
}

// splitHost splits a Host header into its host and port. port is -1 when
// the header has none. An IPv6 address must be in brackets, and an IPv4
// address or a name must not be.
func splitHost(hp string) (host string, port int, ok bool) {
	if hp == "" {
		return "", 0, false
	}
	rest := ""
	if hp[0] == '[' {
		end := strings.IndexByte(hp, ']')
		if end < 0 {
			return "", 0, false
		}
		host, rest = hp[1:end], hp[end+1:]
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() {
			return "", 0, false
		}
	} else {
		switch strings.Count(hp, ":") {
		case 0:
			host = hp
		case 1:
			i := strings.IndexByte(hp, ':')
			host, rest = hp[:i], hp[i:]
		default:
			return "", 0, false
		}
		if host == "" {
			return "", 0, false
		}
		if ip, err := netip.ParseAddr(host); err == nil && !ip.Is4() {
			return "", 0, false
		}
	}
	if rest == "" {
		return host, -1, true
	}
	if rest[0] != ':' || len(rest) == 1 {
		return "", 0, false
	}
	for _, c := range rest[1:] {
		if c < '0' || c > '9' {
			return "", 0, false
		}
	}
	p, err := strconv.ParseUint(rest[1:], 10, 16)
	if err != nil {
		return "", 0, false
	}
	return host, int(p), true
}

// canonName lowercases a DNS name and drops one trailing dot. It refuses
// an empty name and any character a host name cannot hold.
func canonName(n string) (string, bool) {
	n = strings.ToLower(strings.TrimSuffix(n, "."))
	if n == "" || len(n) > 253 {
		return "", false
	}
	for _, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_') {
			return "", false
		}
	}
	if strings.HasPrefix(n, ".") || strings.Contains(n, "..") {
		return "", false
	}
	return n, true
}

// canonIP drops the zone and turns an IPv4-mapped IPv6 address into IPv4.
func canonIP(ip netip.Addr) netip.Addr {
	return ip.WithZone("").Unmap()
}

// CheckHost wraps next and answers 421 to any request whose Host header is
// not on the allow list, whatever the method or route. It goes outside
// CheckOrigin, which trusts Host.
func CheckHost(a *HostAllow, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.Allowed(r.Host) {
			a.logRefusal(r.Host)
			http.Error(w, HostRefused, http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// logRefusal logs the refused host, once per distinct value, and stops
// remembering new values after maxLoggedHosts. Only the host is logged,
// never the path or the query.
func (a *HostAllow) logRefusal(host string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.logged[host] {
		return
	}
	if len(a.logged) >= maxLoggedHosts {
		if !a.capNote {
			a.capNote = true
			a.Logf("refused requests for %d host names; further host names are not logged", maxLoggedHosts)
		}
		return
	}
	a.logged[host] = true
	shown := host
	if len(shown) > 256 {
		shown = shown[:256] + "..."
	}
	a.Logf("refused a request for host %q: not on the allow list (use the listen address or --tls-name)", shown)
}
