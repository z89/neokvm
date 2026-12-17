// Package auth is an optional shared password login. One password gives
// full control. Sessions are kept in memory only, so they end when the
// server restarts.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// CookieName is the session cookie.
	CookieName = "neokvm_session"
	// SessionTTL is how long a session lasts after login.
	SessionTTL = 24 * time.Hour
	// MaxSessions caps the live sessions. The oldest is dropped when full.
	MaxSessions = 64
	// MaxAttempts is how many logins are checked at the same time.
	MaxAttempts = 2
	maxBody     = 4 << 10
	minPassword = 8
)

// ReadPasswordFile reads the password from path and strips one trailing
// newline. It refuses a missing file, anything but a regular file, a file
// that group or others may use, and a password under 8 bytes. Errors name
// the path, never the content.
func ReadPasswordFile(path string) (string, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("password file %s does not exist", path)
	}
	if err != nil {
		return "", fmt.Errorf("password file %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("password file %s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("password file %s is open to group or others (mode %04o), make it mode 600", path, fi.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("password file %s: %w", path, err)
	}
	s := string(data)
	if strings.HasSuffix(s, "\r\n") {
		s = s[:len(s)-2]
	} else if strings.HasSuffix(s, "\n") {
		s = s[:len(s)-1]
	}
	if len(s) < minPassword {
		return "", fmt.Errorf("password file %s holds fewer than %d bytes", path, minPassword)
	}
	return s, nil
}

// Auth checks the password and the session cookie.
type Auth struct {
	// Delay is the wait before a failed login is answered.
	Delay time.Duration
	// Now is the clock.
	Now func() time.Time

	digest   [sha256.Size]byte
	secure   bool
	attempts chan struct{}

	mu       sync.Mutex
	sessions map[[sha256.Size]byte]time.Time // token digest to expiry
}

// New returns a login for password. secure marks the cookie Secure, for a
// server that answers HTTPS.
func New(password string, secure bool) *Auth {
	return &Auth{
		Delay:    time.Second,
		Now:      time.Now,
		digest:   sha256.Sum256([]byte(password)),
		secure:   secure,
		attempts: make(chan struct{}, MaxAttempts),
		sessions: map[[sha256.Size]byte]time.Time{},
	}
}

// Wrap serves /login and /logout and passes every other request to next
// only with a valid session cookie.
func (a *Auth) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			switch r.Method {
			case http.MethodGet:
				a.page(w, r)
			case http.MethodPost:
				a.login(w, r)
			default:
				w.Header().Set("Allow", "GET, POST")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}
			return
		case "/logout":
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			a.logout(w, r)
			return
		}
		if c, err := r.Cookie(CookieName); err == nil && a.valid(c.Value) {
			next.ServeHTTP(w, r)
			return
		}
		nav := (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			strings.Contains(r.Header.Get("Accept"), "text/html") && r.Header.Get("Upgrade") == ""
		if nav {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		http.Error(w, "login required", http.StatusUnauthorized)
	})
}

const pageHead = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>neokvm login</title>
<style>
body { font-family: sans-serif; background: #1b1a20; color: #ddd; display: flex; justify-content: center; margin-top: 20vh; }
form { display: flex; flex-direction: column; gap: 0.6em; width: 16em; }
input, button { font: inherit; padding: 0.4em; }
p { color: #f77; margin: 0; }
</style>
</head>
<body>
<form method="post" action="/login">
<label for="password">Password</label>
<input id="password" name="password" type="password" autocomplete="current-password" required autofocus>
`

const pageFailed = "<p>Wrong password.</p>\n"

const pageTail = `<button type="submit">Log in</button>
</form>
</body>
</html>
`

func (a *Auth) page(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	body := pageHead
	if r.URL.Query().Get("failed") == "1" {
		body += pageFailed
	}
	body += pageTail
	w.Write([]byte(body))
}

func (a *Auth) login(w http.ResponseWriter, r *http.Request) {
	select {
	case a.attempts <- struct{}{}:
	default:
		http.Error(w, "too many login attempts at once", http.StatusTooManyRequests)
		return
	}
	defer func() { <-a.attempts }()
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad login form", http.StatusBadRequest)
		return
	}
	got := sha256.Sum256([]byte(r.PostForm.Get("password")))
	if subtle.ConstantTimeCompare(got[:], a.digest[:]) != 1 {
		if a.Delay > 0 {
			time.Sleep(a.Delay)
		}
		http.Redirect(w, r, "/login?failed=1", http.StatusSeeOther)
		return
	}
	token, err := a.start()
	if err != nil {
		http.Error(w, "could not start a session", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, a.cookie(token, int(SessionTTL/time.Second)))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *Auth) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(CookieName); err == nil {
		a.mu.Lock()
		delete(a.sessions, sha256.Sum256([]byte(c.Value)))
		a.mu.Unlock()
	}
	w.Header().Set("Cache-Control", "no-store")
	http.SetCookie(w, a.cookie("", -1))
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (a *Auth) cookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     CookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   a.secure,
		SameSite: http.SameSiteStrictMode,
	}
}

// start makes a session and returns its token. Only the token's digest is
// kept, so a map lookup reveals nothing about a token through timing.
func (a *Auth) start() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(b[:])
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.Now()
	a.prune(now)
	for len(a.sessions) >= MaxSessions {
		var oldest [sha256.Size]byte
		var first time.Time
		for k, exp := range a.sessions {
			if first.IsZero() || exp.Before(first) {
				oldest, first = k, exp
			}
		}
		delete(a.sessions, oldest)
	}
	a.sessions[sha256.Sum256([]byte(token))] = now.Add(SessionTTL)
	return token, nil
}

func (a *Auth) valid(token string) bool {
	if token == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prune(a.Now())
	_, ok := a.sessions[sha256.Sum256([]byte(token))]
	return ok
}

// prune drops expired sessions. a.mu must be held.
func (a *Auth) prune(now time.Time) {
	for k, exp := range a.sessions {
		if !now.Before(exp) {
			delete(a.sessions, k)
		}
	}
}
