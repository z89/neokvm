package keysweb

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSameOrigin(t *testing.T) {
	cases := []struct {
		host, origin string
		tls, ok      bool
	}{
		{"kvm.example:8443", "", true, true},
		{"kvm.example:8080", "http://kvm.example:8080", false, true},
		{"KVM.example:8080", "http://kvm.EXAMPLE:8080", false, true},
		{"kvm.example", "http://kvm.example", false, true},
		{"kvm.example", "http://kvm.example:80", false, true},
		{"kvm.example", "https://kvm.example", true, true},
		{"[::1]:8080", "http://[::1]:8080", false, true},
		{"10.0.0.5:8080", "http://10.0.0.5:8080", false, true},
		{"kvm.example:8080", "http://kvm.example:8081", false, false},
		{"kvm.example:8080", "http://other.example:8080", false, false},
		{"kvm.example", "https://kvm.example", false, false},
		{"kvm.example:8080", "null", false, false},
		{"kvm.example:8080", "file://", false, false},
		{"kvm.example:8080", "ftp://kvm.example:8080", false, false},
		{"kvm.example:8080", "http://kvm.example:8080.evil.example", false, false},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.tls {
			r.TLS = &tls.ConnectionState{}
		}
		if got := SameOrigin(r); got != c.ok {
			t.Errorf("host %q origin %q tls %v: %v, want %v", c.host, c.origin, c.tls, got, c.ok)
		}
	}
}

func TestCheckOrigin(t *testing.T) {
	h := CheckOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	cases := []struct {
		method, origin string
		upgrade        bool
		code           int
	}{
		{"POST", "http://elsewhere.example", false, http.StatusForbidden},
		{"GET", "http://elsewhere.example", true, http.StatusForbidden},
		{"GET", "http://elsewhere.example", false, http.StatusOK}, // a plain GET changes nothing
		{"POST", "http://kvm.example:8080", false, http.StatusOK},
		{"GET", "http://kvm.example:8080", true, http.StatusOK},
		{"POST", "", false, http.StatusOK},
		{"GET", "", true, http.StatusOK},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, "http://kvm.example:8080/api/video/replug", nil)
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.upgrade {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("%s origin %q upgrade %v: %d, want %d", c.method, c.origin, c.upgrade, w.Code, c.code)
		}
	}
}
