package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"neokvm/internal/keysweb"
	"neokvm/internal/tlscert"
)

func TestWildcardListenRefused(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:8080", "[::]:8080", ":8080", "[::0]:80", "0.0.0.0:0"} {
		if err := checkListen(addr, false); err == nil {
			t.Errorf("%q accepted without --allow-any-interface", addr)
		}
		if err := checkListen(addr, true); err != nil {
			t.Errorf("%q refused with --allow-any-interface: %v", addr, err)
		}
	}
	for _, addr := range []string{"127.0.0.1:8080", "[::1]:8080", "192.168.1.20:80", "localhost:8080"} {
		if err := checkListen(addr, false); err != nil {
			t.Errorf("%q refused: %v", addr, err)
		}
	}
	if err := checkListen("nonsense", false); err == nil {
		t.Error("address without a port accepted")
	}
}

func TestDefaultFlags(t *testing.T) {
	c, err := parseFlags(nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.listen != "127.0.0.1:8080" || c.serialDev != "/dev/ttyUSB0" || c.serialBaud != 115200 ||
		c.videoDev != "/dev/video0" || c.ustreamer != "ustreamer" || c.ustreamerPort != 8081 {
		t.Fatalf("defaults %+v", c)
	}
	if _, err := parseFlags([]string{"--listen", "0.0.0.0:8080"}); err == nil {
		t.Fatal("wildcard listen accepted by parseFlags")
	}
}

func TestKeysAndTLSFlags(t *testing.T) {
	c, err := parseFlags([]string{"--keys-addr", "10.0.0.2:7000", "--tls-dir", "/tmp/x", "--tls-name", "kvm.example", "--tls-name", "10.0.0.9"})
	if err != nil {
		t.Fatal(err)
	}
	if c.keysAddr != "10.0.0.2:7000" || c.tlsDir != "/tmp/x" || len(c.tlsNames) != 2 {
		t.Fatalf("parsed %+v", c)
	}
	if n := certNames(c); len(n) != 3 || n[0] != "127.0.0.1" || n[1] != "kvm.example" || n[2] != "10.0.0.9" {
		t.Fatalf("cert names %v", n)
	}
	for _, bad := range [][]string{
		{"--keys-addr", "nohost"},
		{"--keys-addr", ":7000"},
		{"--keys-addr", "host:0"},
		{"--keys-addr", "host:99999"},
		{"--tls-name", "kvm.example"},
	} {
		if _, err := parseFlags(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	d, err := parseFlags(nil)
	if err != nil || d.keysAddr != "" || d.tlsDir != "" {
		t.Fatalf("defaults %+v %v", d, err)
	}
}

func TestKeysOff(t *testing.T) {
	mux := http.NewServeMux()
	registerKeys(mux, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/keys/ws", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("/keys/ws with keys off: %d", w.Code)
	}
	if f := keysFeature(nil); f.State != "off" {
		t.Fatalf("status %+v", f)
	}
}

func TestOriginOnRoutes(t *testing.T) {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, r *http.Request) {}
	mux.HandleFunc("/serial/ws", ok)
	mux.HandleFunc("/api/video/replug", ok)
	registerKeys(mux, nil)
	h := keysweb.CheckOrigin(mux)
	for _, c := range []struct {
		method, path, origin string
		upgrade              bool
		code                 int
	}{
		{"POST", "/api/video/replug", "http://elsewhere.example:8080", false, http.StatusForbidden},
		{"POST", "/api/video/replug", "http://kvm.example:8080", false, http.StatusOK},
		{"POST", "/api/video/replug", "", false, http.StatusOK},
		{"GET", "/serial/ws", "http://elsewhere.example:8080", true, http.StatusForbidden},
		{"GET", "/serial/ws", "http://kvm.example:8080", true, http.StatusOK},
		{"GET", "/keys/ws", "http://elsewhere.example:8080", true, http.StatusForbidden},
	} {
		r := httptest.NewRequest(c.method, "http://kvm.example:8080"+c.path, nil)
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.upgrade {
			r.Header.Set("Upgrade", "websocket")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("%s %s origin %q: %d, want %d", c.method, c.path, c.origin, w.Code, c.code)
		}
	}
}

// TestServeTLS serves the way main does with --tls-dir: a certificate
// from tlscert in TLSConfig and ServeTLS with empty file names.
func TestServeTLS(t *testing.T) {
	cfg, err := parseFlags([]string{"--listen", "127.0.0.1:0", "--tls-dir", t.TempDir(), "--tls-name", "kvm.example"})
	if err != nil {
		t.Fatal(err)
	}
	cert, made, err := tlscert.Load(cfg.tlsDir, certNames(cfg))
	if err != nil || !made {
		t.Fatalf("made %v: %v", made, err)
	}
	ln, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]feature{"keyboard": keysFeature(nil)})
	})
	srv := &http.Server{Handler: keysweb.CheckOrigin(mux), TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
	done := make(chan error, 1)
	go func() { done <- srv.ServeTLS(ln, "", "") }()
	defer func() {
		srv.Close()
		<-done
	}()

	pool := x509.NewCertPool()
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	pool.AddCert(leaf)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	defer client.CloseIdleConnections()
	resp, err := client.Get("https://" + ln.Addr().String() + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]feature
	json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if st["keyboard"].State != "off" {
		t.Fatalf("status %+v", st)
	}
	plain, err := http.Get("http://" + ln.Addr().String() + "/api/status")
	if err == nil {
		plain.Body.Close()
		if plain.StatusCode == http.StatusOK {
			t.Fatal("plain HTTP answered on the HTTPS port")
		}
	}
}

// TestHostRefusedEndToEnd serves the routes main builds on 127.0.0.1:0 and
// sends a Host naming another site, as a rebound DNS name would.
func TestHostRefusedEndToEnd(t *testing.T) {
	cfg, err := parseFlags([]string{"--listen", "127.0.0.1:0", "--no-serial", "--no-video"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := newServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	ln, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		t.Fatal(err)
	}
	h, err := guard(cfg, s.mux, ln.Addr(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	defer func() {
		srv.Close()
		<-done
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	send := func(method, path, host string, upgrade bool) int {
		r, err := http.NewRequest(method, "http://"+ln.Addr().String()+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Host = host
		r.Header.Set("Origin", "http://"+host)
		if upgrade {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
			r.Header.Set("Sec-WebSocket-Version", "13")
			r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusMisdirectedRequest && strings.TrimSpace(string(body)) != keysweb.HostRefused {
			t.Errorf("421 body %q", body)
		}
		return resp.StatusCode
	}
	for _, c := range []struct {
		method, path string
		upgrade      bool
	}{{"GET", "/", false}, {"POST", "/api/video/replug", false}, {"GET", "/keys/ws", true}} {
		if code := send(c.method, c.path, "evil.example:"+port, c.upgrade); code != http.StatusMisdirectedRequest {
			t.Errorf("%s %s Host evil.example: %d, want 421", c.method, c.path, code)
		}
		for _, good := range []string{"127.0.0.1:" + port, "localhost:" + port} {
			if code := send(c.method, c.path, good, c.upgrade); code == http.StatusMisdirectedRequest || code == http.StatusForbidden {
				t.Errorf("%s %s Host %s: %d", c.method, c.path, good, code)
			}
		}
	}
}

// TestPasswordOnRoutes builds the routes main builds and checks them with
// and without --password-file.
func TestPasswordOnRoutes(t *testing.T) {
	pwFile := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(pwFile, []byte("test password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bound := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}
	send := func(h http.Handler, path, accept string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "http://127.0.0.1:8080"+path, nil)
		r.Header.Set("Accept", accept)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, withPassword := range []bool{true, false} {
		args := []string{"--listen", "127.0.0.1:8080", "--no-serial", "--no-video"}
		if withPassword {
			args = append(args, "--password-file", pwFile)
		}
		cfg, err := parseFlags(args)
		if err != nil {
			t.Fatal(err)
		}
		var logged []string
		password, err := readPassword(cfg, func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) })
		if err != nil {
			t.Fatal(err)
		}
		if withPassword != (len(logged) == 0) || withPassword != (password == "test password") {
			t.Fatalf("password file %v: password set %v, log %q", withPassword, password != "", logged)
		}
		s, err := newServer(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer s.close()
		h, err := guard(cfg, s.mux, bound, false, password)
		if err != nil {
			t.Fatal(err)
		}
		page := send(h, "/", "text/html,*/*;q=0.8")
		api := send(h, "/api/build", "application/json")
		if withPassword {
			if page.Code != http.StatusSeeOther || page.Header().Get("Location") != "/login" {
				t.Errorf("with password, / answered %d to %q", page.Code, page.Header().Get("Location"))
			}
			if page.Header().Get("X-Frame-Options") != "DENY" {
				t.Error("with password, the redirect lacks the frame headers")
			}
			if api.Code != http.StatusUnauthorized {
				t.Errorf("with password, /api/build answered %d", api.Code)
			}
			if login := send(h, "/login", "text/html"); login.Code != http.StatusOK || login.Header().Get("X-Frame-Options") != "DENY" {
				t.Errorf("login page %d, frame headers %q", login.Code, login.Header().Get("X-Frame-Options"))
			}
		} else {
			if page.Code != http.StatusOK || !strings.HasPrefix(page.Header().Get("Content-Type"), "text/html") {
				t.Errorf("without password, / answered %d %q", page.Code, page.Header().Get("Content-Type"))
			}
			if api.Code != http.StatusOK {
				t.Errorf("without password, /api/build answered %d", api.Code)
			}
		}
	}
}

func TestWildcardTLSNeedsName(t *testing.T) {
	dir := t.TempDir()
	for _, l := range []string{"0.0.0.0:8443", "[::]:8443", ":8443"} {
		_, err := parseFlags([]string{"--listen", l, "--allow-any-interface", "--tls-dir", dir})
		if err == nil || !strings.Contains(err.Error(), "--tls-name") {
			t.Errorf("%s with --tls-dir and no --tls-name: %v", l, err)
		}
		if _, err := parseFlags([]string{"--listen", l, "--allow-any-interface", "--tls-dir", dir, "--tls-name", "kvmbox"}); err != nil {
			t.Errorf("%s with --tls-name: %v", l, err)
		}
		if _, err := parseFlags([]string{"--listen", l, "--allow-any-interface"}); err != nil {
			t.Errorf("%s without TLS: %v", l, err)
		}
	}
}

func TestReusedCertWarnsOnMissingNames(t *testing.T) {
	dir := t.TempDir()
	var logs []string
	logf := func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	first, _ := parseFlags([]string{"--tls-dir", dir, "--tls-name", "kvmbox"})
	if _, err := loadTLS(first, logf); err != nil {
		t.Fatal(err)
	}
	logs = nil
	if _, err := loadTLS(first, logf); err != nil || len(logs) != 1 {
		t.Fatalf("same names: %v %q", err, logs)
	}
	logs = nil
	more, _ := parseFlags([]string{"--tls-dir", dir, "--tls-name", "kvmbox", "--tls-name", "kvm.example"})
	if _, err := loadTLS(more, logf); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 || !strings.Contains(logs[0], "kvm.example") || strings.Contains(logs[0], "kvmbox,") ||
		!strings.Contains(logs[0], "reused as it is") || !strings.Contains(logs[0], "delete both") {
		t.Fatalf("logs %q", logs)
	}
}
