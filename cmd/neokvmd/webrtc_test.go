package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

func TestH264Flags(t *testing.T) {
	c, err := parseFlags(nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.h264 != "off" || c.h264Kbps != 8000 || c.h264Args != "" || c.ffmpeg != "ffmpeg" || c.webrtcUDP != 0 {
		t.Fatalf("defaults %q %d %q %q %d", c.h264, c.h264Kbps, c.h264Args, c.ffmpeg, c.webrtcUDP)
	}
	for _, m := range []string{"off", "x264", "vaapi", "vaapi-swdec"} {
		if _, err := parseFlags([]string{"--h264", m}); err != nil {
			t.Errorf("--h264 %s: %v", m, err)
		}
	}
	for _, bad := range [][]string{
		{"--h264", "nvenc"},
		{"--h264-kbps", "0"},
		{"--webrtc-udp", "70000"},
		{"--h264-args", "-i {src} {out}"},
	} {
		if _, err := parseFlags(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if _, err := parseFlags([]string{"--h264", "x264", "--h264-args", "-i {src} -f rtp {out}"}); err != nil {
		t.Fatal(err)
	}
}

// webrtcState asks /api/video/webrtc of a server built from args.
func webrtcState(t *testing.T, args ...string) (bool, string, *server) {
	t.Helper()
	cfg, err := parseFlags(append([]string{"--no-serial"}, args...))
	if err != nil {
		t.Fatal(err)
	}
	s, err := newServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/video/webrtc", nil))
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("GET %d %v", w.Code, w.Header())
	}
	var v struct {
		Available *bool  `json:"available"`
		Detail    string `json:"detail"`
	}
	if err := json.NewDecoder(w.Body).Decode(&v); err != nil || v.Available == nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return *v.Available, v.Detail, s
}

func TestWebRTCUnavailable(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--listen", "127.0.0.1:0"}, "--h264"},
		{[]string{"--listen", "127.0.0.1:0", "--h264", "x264", "--no-video"}, "--no-video"},
		{[]string{"--listen", "localhost:0", "--h264", "x264"}, "not an IP address"},
		{[]string{"--listen", "0.0.0.0:0", "--allow-any-interface", "--h264", "x264"}, "no single address"},
		{[]string{"--listen", "127.0.0.1:0", "--h264", "x264", "--ffmpeg", "/nonexistent/ffmpeg"}, "not found"},
	} {
		ok, detail, s := webrtcState(t, c.args...)
		if ok || !strings.Contains(detail, c.want) {
			t.Errorf("%v: available %v, detail %q", c.args, ok, detail)
		}
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/video/webrtc", strings.NewReader("v=0")))
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
			t.Errorf("%v: POST %d %v", c.args, w.Code, w.Header())
		}
	}
}

func TestWebRTCAvailable(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	ok, detail, s := webrtcState(t, "--listen", "127.0.0.1:0", "--h264", "x264")
	if !ok || !strings.Contains(detail, "x264") || !strings.Contains(detail, "127.0.0.1:") {
		t.Fatalf("available %v, detail %q", ok, detail)
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/video/webrtc", strings.NewReader("not sdp")))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad offer: %d", w.Code)
	}
}
