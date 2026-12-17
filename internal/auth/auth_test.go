package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testPassword = "correct horse"

// fixture is an Auth with no delay and a clock the test moves.
func fixture(secure bool) (*Auth, http.Handler, *time.Time) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := New(testPassword, secure)
	a.Delay = 0
	a.Now = func() time.Time { return now }
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("inner")) })
	return a, a.Wrap(inner), &now
}

func post(h http.Handler, path, password string) *httptest.ResponseRecorder {
	form := url.Values{"password": {password}}.Encode()
	r := httptest.NewRequest("POST", path, strings.NewReader(form))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func login(t *testing.T, h http.Handler) *http.Cookie {
	t.Helper()
	w := post(h, "/login", testPassword)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("login: %d to %q", w.Code, w.Header().Get("Location"))
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == CookieName {
			return c
		}
	}
	t.Fatal("login set no session cookie")
	return nil
}

// get sends a GET with cookie c (nil for none) and the given headers.
func get(h http.Handler, path string, c *http.Cookie, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	if c != nil {
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

const htmlAccept = "text/html,application/xhtml+xml,*/*;q=0.8"

func TestNoCookie(t *testing.T) {
	_, h, _ := fixture(false)
	if w := get(h, "/", nil, "Accept", htmlAccept); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Errorf("page without cookie: %d to %q", w.Code, w.Header().Get("Location"))
	}
	if w := get(h, "/api/status", nil, "Accept", "application/json"); w.Code != http.StatusUnauthorized {
		t.Errorf("API without cookie: %d", w.Code)
	}
	if w := get(h, "/api/events", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("no Accept without cookie: %d", w.Code)
	}
	if w := get(h, "/keys/ws", nil, "Accept", htmlAccept, "Upgrade", "websocket", "Connection", "Upgrade"); w.Code != http.StatusUnauthorized {
		t.Errorf("websocket without cookie: %d", w.Code)
	}
	if w := post(h, "/api/video/replug", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("POST without cookie: %d", w.Code)
	}
	if w := get(h, "/", &http.Cookie{Name: CookieName, Value: strings.Repeat("ab", 32)}, "Accept", htmlAccept); w.Code != http.StatusSeeOther {
		t.Errorf("unknown cookie: %d", w.Code)
	}
}

func TestLoginPage(t *testing.T) {
	_, h, _ := fixture(false)
	w := get(h, "/login", nil, "Accept", htmlAccept)
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, `autocomplete="current-password"`) || strings.Contains(body, "Wrong password") {
		t.Fatalf("login page %d: %s", w.Code, body)
	}
	if strings.Contains(body, "<script") || strings.Contains(body, "http") {
		t.Error("login page has a script or an outside link")
	}
	if w := get(h, "/login?failed=1", nil); !strings.Contains(w.Body.String(), "Wrong password") {
		t.Error("failed=1 shows no wrong password line")
	}
	for _, c := range []struct{ method, path string }{{"PUT", "/login"}, {"HEAD", "/login"}, {"GET", "/logout"}, {"DELETE", "/logout"}} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(c.method, c.path, nil))
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: %d, want 405", c.method, c.path, w.Code)
		}
	}
}

func TestWrongPassword(t *testing.T) {
	_, h, _ := fixture(false)
	for _, pw := range []string{"", "wrong password", testPassword + " "} {
		w := post(h, "/login", pw)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login?failed=1" {
			t.Errorf("%q: %d to %q", pw, w.Code, w.Header().Get("Location"))
		}
		if len(w.Result().Cookies()) != 0 {
			t.Errorf("%q set a cookie", pw)
		}
	}
	big := strings.NewReader("password=" + strings.Repeat("x", 8<<10))
	r := httptest.NewRequest("POST", "/login", big)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest || len(w.Result().Cookies()) != 0 {
		t.Errorf("oversized body: %d", w.Code)
	}
}

func TestRightPassword(t *testing.T) {
	for _, secure := range []bool{false, true} {
		_, h, _ := fixture(secure)
		c := login(t, h)
		if len(c.Value) != 64 || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.MaxAge != 86400 || c.Secure != secure {
			t.Errorf("secure %v: cookie %+v", secure, c)
		}
		if w := get(h, "/api/status", c); w.Code != http.StatusOK || w.Body.String() != "inner" {
			t.Errorf("secure %v: with cookie %d", secure, w.Code)
		}
		if w := get(h, "/keys/ws", c, "Upgrade", "websocket"); w.Code != http.StatusOK {
			t.Errorf("secure %v: websocket with cookie %d", secure, w.Code)
		}
	}
}

func TestExpiry(t *testing.T) {
	_, h, now := fixture(false)
	c := login(t, h)
	*now = now.Add(SessionTTL - time.Second)
	if w := get(h, "/api/status", c); w.Code != http.StatusOK {
		t.Fatalf("before expiry: %d", w.Code)
	}
	*now = now.Add(time.Second)
	if w := get(h, "/api/status", c); w.Code != http.StatusUnauthorized {
		t.Fatalf("after expiry: %d", w.Code)
	}
}

func TestLogout(t *testing.T) {
	_, h, _ := fixture(true)
	c := login(t, h)
	other := login(t, h)
	r := httptest.NewRequest("POST", "/logout", nil)
	r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Fatalf("logout: %d to %q", w.Code, w.Header().Get("Location"))
	}
	cleared := w.Result().Cookies()
	if len(cleared) != 1 || cleared[0].Name != CookieName || cleared[0].Value != "" || cleared[0].MaxAge >= 0 {
		t.Errorf("logout cookie %+v", cleared)
	}
	if w := get(h, "/api/status", c); w.Code != http.StatusUnauthorized {
		t.Errorf("after logout: %d", w.Code)
	}
	if w := get(h, "/api/status", other); w.Code != http.StatusOK {
		t.Errorf("other session after logout: %d", w.Code)
	}
}

func TestSessionCap(t *testing.T) {
	a, h, now := fixture(false)
	var cookies []*http.Cookie
	for range MaxSessions + 1 {
		cookies = append(cookies, login(t, h))
		*now = now.Add(time.Second)
	}
	if len(a.sessions) != MaxSessions {
		t.Fatalf("%d live sessions", len(a.sessions))
	}
	if w := get(h, "/api/status", cookies[0]); w.Code != http.StatusUnauthorized {
		t.Errorf("oldest session kept: %d", w.Code)
	}
	for i, c := range cookies[1:] {
		if w := get(h, "/api/status", c); w.Code != http.StatusOK {
			t.Fatalf("session %d dropped: %d", i+1, w.Code)
		}
	}
}

func TestConcurrentAttempts(t *testing.T) {
	a, h, _ := fixture(false)
	// Two attempts in progress hold both slots.
	for range MaxAttempts {
		a.attempts <- struct{}{}
	}
	if w := post(h, "/login", testPassword); w.Code != http.StatusTooManyRequests || len(w.Result().Cookies()) != 0 {
		t.Fatalf("third attempt: %d", w.Code)
	}
	<-a.attempts
	if w := post(h, "/login", "wrong password"); w.Code != http.StatusSeeOther {
		t.Fatalf("attempt with a free slot: %d", w.Code)
	}
	<-a.attempts
	if len(a.attempts) != 0 {
		t.Fatalf("a finished attempt kept its slot")
	}
	login(t, h)
}

func TestReadPasswordFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range []struct{ content, want string }{
		{"password", "password"},
		{"password\n", "password"},
		{"password\r\n", "password"},
		{"password\n\n", "password\n"},
		{" pass word \n", " pass word "},
	} {
		got, err := ReadPasswordFile(write("ok", c.content, 0o600))
		if err != nil || got != c.want {
			t.Errorf("%q: %q, %v", c.content, got, err)
		}
	}
	if got, err := ReadPasswordFile(write("ro", "password", 0o400)); err != nil || got != "password" {
		t.Errorf("mode 400: %q, %v", got, err)
	}

	secret := "s3cret-value"
	refused := map[string]string{
		"missing":    filepath.Join(dir, "missing"),
		"directory":  dir,
		"group read": write("group", secret, 0o640),
		"other read": write("other", secret, 0o604),
		"group mode": write("groupw", secret, 0o620),
		"short":      write("short", "1234567", 0o600),
		"short nl":   write("shortnl", "1234567\n", 0o600),
		"empty":      write("empty", "", 0o600),
	}
	for name, p := range refused {
		_, err := ReadPasswordFile(p)
		if err == nil {
			t.Errorf("%s accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), p) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: error %q", name, err)
		}
	}
}
