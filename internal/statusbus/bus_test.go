package statusbus

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// src is a settable feature source that counts its calls.
type src struct {
	mu    sync.Mutex
	f     Feature
	calls atomic.Int64
}

func (s *src) set(state, detail string) {
	s.mu.Lock()
	s.f = Feature{state, detail}
	s.mu.Unlock()
}

func (s *src) get() Feature {
	s.calls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.f
}

type stream struct {
	resp  *http.Response
	lines chan string
}

func open(t *testing.T, url string) *stream {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("status %d, headers %v", resp.StatusCode, resp.Header)
	}
	s := &stream{resp: resp, lines: make(chan string, 100)}
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			s.lines <- sc.Text()
		}
		close(s.lines)
	}()
	t.Cleanup(func() { resp.Body.Close() })
	return s
}

// next returns the next non-blank line, or "" on timeout or end.
func (s *stream) next(d time.Duration) string {
	tm := time.After(d)
	for {
		select {
		case l, ok := <-s.lines:
			if !ok {
				return ""
			}
			if l != "" {
				return l
			}
		case <-tm:
			return ""
		}
	}
}

func (s *stream) data(t *testing.T, d time.Duration) map[string]Feature {
	t.Helper()
	l := s.next(d)
	if !strings.HasPrefix(l, "data: ") {
		t.Fatalf("want a data line, got %q", l)
	}
	var m map[string]Feature
	if err := json.Unmarshal([]byte(l[6:]), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func setup(t *testing.T, resample time.Duration) (*Bus, *src, *src, string) {
	a, b := &src{f: Feature{"up", "a1"}}, &src{f: Feature{"up", "b1"}}
	bus := New(resample)
	bus.Watch("a", a.get)
	bus.Watch("b", b.get)
	ctx, cancel := context.WithCancel(context.Background())
	go bus.Run(ctx)
	srv := httptest.NewServer(bus)
	t.Cleanup(func() { cancel(); bus.Close(); srv.Close() })
	return bus, a, b, srv.URL
}

func TestFirstMessageFullThenOnlyChanges(t *testing.T) {
	bus, a, _, url := setup(t, 0)
	s := open(t, url)
	if l := s.next(time.Second); l != "retry: 1000" {
		t.Fatalf("first line %q", l)
	}
	first := s.data(t, time.Second)
	if len(first) != 2 || first["a"] != (Feature{"up", "a1"}) || first["b"] != (Feature{"up", "b1"}) {
		t.Fatalf("first message %v", first)
	}
	a.set("down", "a2")
	bus.Poke("a")
	m := s.data(t, time.Second)
	if len(m) != 1 || m["a"] != (Feature{"down", "a2"}) {
		t.Fatalf("change message %v", m)
	}
}

func TestNoMessageWhenUnchanged(t *testing.T) {
	bus, a, _, url := setup(t, 20*time.Millisecond)
	s := open(t, url)
	s.next(time.Second)
	s.data(t, time.Second)
	n := a.calls.Load()
	for i := 0; i < 5; i++ {
		bus.Poke("a", "b")
	}
	if l := s.next(300 * time.Millisecond); l != "" {
		t.Fatalf("unexpected line %q", l)
	}
	if a.calls.Load() <= n {
		t.Fatal("resample did not recompute")
	}
}

func TestResampleSendsChange(t *testing.T) {
	_, _, b, url := setup(t, 20*time.Millisecond)
	s := open(t, url)
	s.next(time.Second)
	s.data(t, time.Second)
	b.set("gone", "b2")
	m := s.data(t, time.Second)
	if len(m) != 1 || m["b"] != (Feature{"gone", "b2"}) {
		t.Fatalf("resample message %v", m)
	}
}

func TestKeepAlive(t *testing.T) {
	bus := New(0)
	bus.KeepAlive = 50 * time.Millisecond
	bus.Watch("a", func() Feature { return Feature{"x", "y"} })
	srv := httptest.NewServer(bus)
	defer srv.Close()
	defer bus.Close()
	s := open(t, srv.URL)
	s.next(time.Second)
	s.data(t, time.Second)
	if l := s.next(time.Second); l != ": keep" {
		t.Fatalf("want keep comment, got %q", l)
	}
}

func TestBurstMerged(t *testing.T) {
	a := &src{f: Feature{"up", "1"}}
	bus := New(0)
	bus.Watch("a", a.get)
	// No Run yet: pokes pile up and must not block.
	for i := 0; i < 1000; i++ {
		bus.Poke("a")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go bus.Run(ctx)
	deadline := time.Now().Add(time.Second)
	for a.calls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if n := a.calls.Load(); n < 1 || n > 2 {
		t.Fatalf("1000 pokes before Run computed %d times, want 1 or 2", n)
	}
}

func TestPokeDoesNotBlockWithoutRun(t *testing.T) {
	bus := New(0)
	bus.Watch("a", func() Feature { return Feature{} })
	done := make(chan struct{})
	go func() {
		for i := 0; i < 10000; i++ {
			bus.Poke("a", "unknown")
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Poke blocked")
	}
}

func TestSlowSubscriberDropped(t *testing.T) {
	a := &src{f: Feature{"s", "0"}}
	bus := New(0)
	bus.Queue = 2
	bus.Watch("a", a.get)
	s, _, ok := bus.subscribe()
	if !ok {
		t.Fatal("subscribe refused")
	}
	for i := 1; i <= 3; i++ {
		a.set("s", string(rune('0'+i)))
		bus.Refresh()
	}
	select {
	case <-s.kick:
	default:
		t.Fatal("subscriber with a full queue was not dropped")
	}
	bus.mu.Lock()
	n := len(bus.subs)
	bus.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d subscribers left", n)
	}
}

func TestCloseEndsServeHTTP(t *testing.T) {
	bus, _, _, url := setup(t, 0)
	s := open(t, url)
	s.next(time.Second)
	s.data(t, time.Second)
	bus.Close()
	select {
	case l, ok := <-s.lines:
		for ok {
			l, ok = <-s.lines
		}
		_ = l
	case <-time.After(2 * time.Second):
		t.Fatal("stream still open after Close")
	}
}

func TestMethodNotAllowed(t *testing.T) {
	_, _, _, url := setup(t, 0)
	resp, err := http.Post(url, "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST got %d", resp.StatusCode)
	}
}

// A compute function may take the lock its source holds while poking.
func TestPokeUnderSourceLock(t *testing.T) {
	var mu sync.Mutex
	bus := New(0)
	bus.Watch("a", func() Feature { mu.Lock(); defer mu.Unlock(); return Feature{"x", ""} })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go bus.Run(ctx)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			mu.Lock()
			bus.Poke("a")
			mu.Unlock()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("deadlock")
	}
}
