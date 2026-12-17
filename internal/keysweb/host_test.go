package keysweb

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func tcpAddr(t *testing.T, s string) net.Addr {
	t.Helper()
	a, err := net.ResolveTCPAddr("tcp", s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestHostAllow(t *testing.T) {
	cases := []struct {
		name       string
		bound      string // listener address after Listen
		listenHost string // host of --listen as given
		names      []string
		tls        bool
		ok, bad    []string
	}{
		{
			name: "ipv4 literal", bound: "100.64.0.5:8080", listenHost: "100.64.0.5",
			ok: []string{"100.64.0.5:8080", "100.64.0.5:08080", "[::ffff:100.64.0.5]:8080"},
			bad: []string{"100.64.0.5:8081", "100.64.0.5", "100.64.0.6:8080", "localhost:8080",
				"127.0.0.1:8080", "[::1]:8080", "evil.example:8080", "evil.example", "",
				":8080", "100.64.0.5:", "100.64.0.5:x", "100.64.0.5:99999", "[100.64.0.5]:8080",
				"100.64.0.5:8080:1", "100.64.0.5 :8080"},
		},
		{
			name: "ipv4 with names, https", bound: "100.64.0.5:8080", listenHost: "100.64.0.5",
			names: []string{"kvmbox", "Kvm.Example.", "10.0.0.9"}, tls: true,
			ok: []string{"100.64.0.5:8080", "kvmbox:8080", "KVMBOX:8080", "kvmbox.:8080",
				"kvm.example:8080", "KVM.EXAMPLE.:8080", "10.0.0.9:8080"},
			bad: []string{"kvmbox", "kvmbox:443", "kvmbox:8081", "kvmbox.lan:8080", "kvmbox..:8080",
				"evil.example:8080", "localhost:8080", "10.0.0.10:8080"},
		},
		{
			name: "default port http", bound: "10.0.0.5:80", listenHost: "10.0.0.5",
			names: []string{"kvmbox"},
			ok:    []string{"10.0.0.5", "10.0.0.5:80", "kvmbox", "kvmbox:80", "KvmBox."},
			bad:   []string{"10.0.0.5:443", "evil.example", "kvmbox:443"},
		},
		{
			name: "default port https", bound: "10.0.0.5:443", listenHost: "10.0.0.5", tls: true,
			ok:  []string{"10.0.0.5", "10.0.0.5:443"},
			bad: []string{"10.0.0.5:80", "evil.example"},
		},
		{
			name: "no port on a non default port", bound: "10.0.0.5:8080", listenHost: "10.0.0.5", tls: true,
			bad: []string{"10.0.0.5"},
		},
		{
			name: "ipv6 literal", bound: "[fd00::5]:8080", listenHost: "fd00::5",
			ok:  []string{"[fd00::5]:8080", "[FD00::5]:8080", "[fd00:0::5]:8080"},
			bad: []string{"fd00::5:8080", "fd00::5", "[fd00::5]", "[fd00::6]:8080", "[fd00::5:8080", "[::1]:8080", "localhost:8080"},
		},
		{
			name: "ipv4 loopback", bound: "127.0.0.1:8080", listenHost: "127.0.0.1",
			ok:  []string{"127.0.0.1:8080", "localhost:8080", "LocalHost.:8080", "[::1]:8080"},
			bad: []string{"127.0.0.2:8080", "localhost", "localhost:8081", "evil.example:8080", "[::2]:8080"},
		},
		{
			name: "ipv6 loopback", bound: "[::1]:8080", listenHost: "::1",
			ok:  []string{"[::1]:8080", "localhost:8080", "127.0.0.1:8080"},
			bad: []string{"::1:8080", "evil.example:8080"},
		},
		{
			name: "listen on localhost name", bound: "127.0.0.1:8080", listenHost: "localhost",
			ok: []string{"localhost:8080", "127.0.0.1:8080", "[::1]:8080"},
		},
		{
			name: "port 0 resolved by the listener", bound: "127.0.0.1:41234", listenHost: "127.0.0.1",
			ok:  []string{"127.0.0.1:41234", "localhost:41234"},
			bad: []string{"127.0.0.1:0", "127.0.0.1", "localhost:0"},
		},
		{
			name: "ipv4 wildcard", bound: "0.0.0.0:8080", listenHost: "0.0.0.0", names: []string{"kvmbox"},
			ok: []string{"192.168.1.20:8080", "10.1.2.3:8080", "127.0.0.1:8080", "[fd00::1]:8080",
				"kvmbox:8080", "KVMBOX.:8080"},
			bad: []string{"192.168.1.20:8081", "192.168.1.20", "evil.example:8080", "localhost:8080",
				"0.0.0.0.evil.example:8080", ""},
		},
		{
			name: "ipv6 wildcard", bound: "[::]:8080", listenHost: "",
			ok:  []string{"[fd00::1]:8080", "10.0.0.1:8080"},
			bad: []string{"kvmbox:8080", "evil.example:8080", "fd00::1"},
		},
		{
			name: "wildcard names only with the bound port", bound: "[::]:443", listenHost: "::", names: []string{"kvmbox"}, tls: true,
			ok:  []string{"kvmbox", "kvmbox:443", "10.0.0.1", "[fd00::1]"},
			bad: []string{"kvmbox:8443", "other"},
		},
	}
	for _, c := range cases {
		a, err := NewHostAllow(tcpAddr(t, c.bound), c.listenHost, c.names, c.tls)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		for _, h := range c.ok {
			if !a.Allowed(h) {
				t.Errorf("%s: Host %q refused", c.name, h)
			}
		}
		for _, h := range c.bad {
			if a.Allowed(h) {
				t.Errorf("%s: Host %q allowed", c.name, h)
			}
		}
	}
}

func TestCheckHost(t *testing.T) {
	a, err := NewHostAllow(tcpAddr(t, "100.64.0.5:8080"), "100.64.0.5", []string{"kvmbox"}, false)
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	a.Logf = func(f string, args ...any) { logs = append(logs, fmt.Sprintf(f, args...)) }
	reached := 0
	h := CheckHost(a, CheckOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached++ })))
	for _, c := range []struct {
		method, path, host, origin string
		upgrade                    bool
		code                       int
	}{
		{"GET", "/", "evil.example:8080", "", false, http.StatusMisdirectedRequest},
		{"GET", "/secret?token=abc", "evil.example:8080", "", false, http.StatusMisdirectedRequest},
		{"POST", "/api/video/replug", "evil.example:8080", "http://evil.example:8080", false, http.StatusMisdirectedRequest},
		{"GET", "/keys/ws", "evil.example:8080", "http://evil.example:8080", true, http.StatusMisdirectedRequest},
		{"HEAD", "/", "", "", false, http.StatusMisdirectedRequest},
		{"GET", "/", "100.64.0.5:8080", "", false, http.StatusOK},
		{"POST", "/api/video/replug", "kvmbox:8080", "http://kvmbox:8080", false, http.StatusOK},
		{"GET", "/keys/ws", "100.64.0.5:8080", "http://100.64.0.5:8080", true, http.StatusOK},
		// The origin check still runs behind the host check.
		{"POST", "/api/video/replug", "100.64.0.5:8080", "http://evil.example:8080", false, http.StatusForbidden},
	} {
		r := httptest.NewRequest(c.method, c.path, nil)
		r.Host = c.host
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
			t.Errorf("%s %s Host %q: %d, want %d", c.method, c.path, c.host, w.Code, c.code)
		}
		if c.code == http.StatusMisdirectedRequest && strings.TrimSpace(w.Body.String()) != HostRefused {
			t.Errorf("%s %s Host %q: body %q", c.method, c.path, c.host, w.Body.String())
		}
	}
	if reached != 3 {
		t.Errorf("handler reached %d times, want 3", reached)
	}
	// evil.example:8080 four times and the empty host once: two lines.
	if len(logs) != 2 {
		t.Fatalf("logs %q", logs)
	}
	for _, l := range logs {
		if strings.Contains(l, "/") || strings.Contains(l, "token") {
			t.Errorf("log line holds a path or query: %q", l)
		}
	}
	if !strings.Contains(logs[0], "evil.example:8080") {
		t.Errorf("log line %q does not name the host", logs[0])
	}
}

func TestHostLogCap(t *testing.T) {
	a, err := NewHostAllow(tcpAddr(t, "127.0.0.1:8080"), "127.0.0.1", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	a.Logf = func(f string, args ...any) { logs = append(logs, fmt.Sprintf(f, args...)) }
	h := CheckHost(a, http.NotFoundHandler())
	for round := 0; round < 2; round++ {
		for i := 0; i < 100; i++ {
			r := httptest.NewRequest("GET", "/", nil)
			r.Host = fmt.Sprintf("n%d.example:8080", i)
			h.ServeHTTP(httptest.NewRecorder(), r)
		}
	}
	if len(logs) != maxLoggedHosts+1 {
		t.Fatalf("%d log lines, want %d", len(logs), maxLoggedHosts+1)
	}
	if len(a.logged) != maxLoggedHosts {
		t.Fatalf("remembered %d hosts", len(a.logged))
	}
}
