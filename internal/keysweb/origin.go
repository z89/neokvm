package keysweb

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

// SameOrigin reports whether the Origin header of r names the same host and
// port as its Host header. A request with no Origin header passes, since
// browsers always send one on a websocket upgrade and on a cross site POST.
// A missing port counts as the default port of the scheme.
func SameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	reqScheme := "http"
	if r.TLS != nil {
		reqScheme = "https"
	}
	return strings.EqualFold(hostPort(u.Host, u.Scheme), hostPort(r.Host, reqScheme))
}

func hostPort(hp, scheme string) string {
	if _, _, err := net.SplitHostPort(hp); err == nil {
		return hp
	}
	port := "80"
	if scheme == "https" {
		port = "443"
	}
	return net.JoinHostPort(strings.Trim(hp, "[]"), port)
}

// CheckOrigin wraps next and answers 403 to a websocket upgrade or a POST
// whose Origin names another host and port than Host.
func CheckOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrade := strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
		if (upgrade || r.Method == http.MethodPost) && !SameOrigin(r) {
			http.Error(w, "request from another origin refused", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
