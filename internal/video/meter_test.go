package video

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type chunks struct{ parts []string }

func (c *chunks) Read(p []byte) (int, error) {
	if len(c.parts) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.parts[0])
	c.parts = c.parts[1:]
	return n, nil
}
func (c *chunks) Close() error { return nil }

// TestMeterCountsSplitMarks checks that a boundary cut across reads counts
// once, that nothing is counted when no page asks, and that Close forgets
// the viewer.
func TestMeterCountsSplitMarks(t *testing.T) {
	m := NewMeter()
	const ct = "multipart/x-mixed-replace;boundary=frame"
	body := m.wrap(&chunks{parts: []string{"--fra", "me\r\nA\r\n-", "-", "frame\r\nB\r\n--frame\r\nC", "--frame--frame"}}, "v1", ct)
	if _, ok := m.Frames("v1"); !ok {
		t.Fatal("viewer not known")
	}
	if _, err := io.ReadAll(body); err != nil {
		t.Fatal(err)
	}
	if n, _ := m.Frames("v1"); n != 5 {
		t.Fatalf("counted %d marks, want 5", n)
	}
	body.Close()
	if _, ok := m.Frames("v1"); ok {
		t.Fatal("viewer still known after Close")
	}

	idle := NewMeter()
	b2 := idle.wrap(&chunks{parts: []string{"--frame\r\nA"}}, "v2", ct)
	io.ReadAll(b2)
	if n, ok := idle.Frames("v2"); !ok || n != 0 {
		t.Fatalf("counted %d with no page asking, known %v", n, ok)
	}
	if got := m.wrap(&chunks{}, "", ct); got == nil {
		t.Fatal("nil body")
	} else if _, ok := got.(*countBody); ok {
		t.Fatal("a stream without id is counted")
	}
}

// TestStatsAndMode checks the two handlers against a fake ustreamer.
func TestStatsAndMode(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/state":
			io.WriteString(w, `{"ok":true,"result":{"source":{"resolution":{"width":1280,"height":720},"online":true,"desired_fps":60,"captured_fps":59}}}`)
		case "/stream":
			w.Header().Set("Content-Type", "multipart/x-mixed-replace;boundary=frame")
			for i := 0; i < 3; i++ {
				io.WriteString(w, "--frame\r\nContent-Type: image/jpeg\r\n\r\nAAAAA\r\n")
				w.(http.Flusher).Flush()
			}
			<-r.Context().Done()
		}
	}))
	defer up.Close()
	upURL, _ := url.Parse(up.URL)
	sup := NewSupervisor("/dev/video9", "ustreamer-does-not-exist-here", 8099)
	m := NewMeter()
	mux := http.NewServeMux()
	mux.Handle("/video/", NewProxy(upURL, m))
	mux.Handle("/api/video/stats", StatsHandler(sup, m, upURL))
	mux.Handle("/api/video/mode", ModeHandler(sup))
	front := httptest.NewServer(mux)
	defer front.Close()

	get := func(path string) map[string]any {
		t.Helper()
		resp, err := http.Get(front.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if s := get("/api/video/stats?id=abc"); s["known"] != false || s["size"] != "1920x1080" || s["fps"] != float64(30) {
		t.Fatalf("stats before a stream %v", s)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", front.URL+"/video/stream?id=abc", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	go io.Copy(io.Discard, resp.Body)
	deadline := time.Now().Add(2 * time.Second)
	for {
		s := get("/api/video/stats?id=abc")
		src, _ := s["source"].(map[string]any)
		if s["known"] == true && s["frames"] == float64(3) && src["captured_fps"] == float64(59) && src["width"] == float64(1280) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stats %v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}

	post := func(body string) (int, map[string]any) {
		t.Helper()
		resp, err := http.Post(front.URL+"/api/video/mode", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if code, out := post(`{"size":"640x480","fps":60}`); code != 400 || out["ok"] != false {
		t.Fatalf("bad size answered %d %v", code, out)
	}
	if code, out := post(`{"size":"1280x720","fps":24}`); code != 400 || out["ok"] != false {
		t.Fatalf("bad fps answered %d %v", code, out)
	}
	if code, out := post(`{"size":"1280x720","fps":60}`); code != 200 || out["size"] != "1280x720" || out["fps"] != float64(60) {
		t.Fatalf("good mode answered %d %v", code, out)
	}
	if got := strings.Join(sup.Args(), " "); !strings.Contains(got, "--resolution=1280x720 --desired-fps=60") {
		t.Fatalf("args %q", got)
	}
	if m := get("/api/video/mode"); m["size"] != "1280x720" || m["fps"] != float64(60) {
		t.Fatalf("mode %v", m)
	}
}

// TestSetModeRestartsChild checks that a new mode ends the running child
// and starts another at once, without the backoff wait.
func TestSetModeRestartsChild(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-ustreamer")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dev := filepath.Join(dir, "video0")
	os.WriteFile(dev, nil, 0o600)
	s := NewSupervisor(dev, bin, 8099)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	running := func() string {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			st, d := s.Status()
			if st == "running" {
				return d
			}
			if time.Now().After(deadline) {
				t.Fatalf("status %s %q", st, d)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	first := running()
	if err := s.SetMode("1920x1080", 60); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if st, d := s.Status(); st == "running" && d != first {
			break
		}
		if time.Now().After(deadline) {
			st, d := s.Status()
			t.Fatalf("no new child within 2s: %s %q", st, d)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}
