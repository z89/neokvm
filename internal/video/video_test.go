package video

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestProxyStreamsMultipart checks that the first part reaches the client
// while the upstream is still holding the response open.
func TestProxyStreamsMultipart(t *testing.T) {
	release := make(chan struct{})
	gotPath := make(chan string, 2)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath <- r.URL.Path
		if r.URL.Path == "/snapshot" {
			w.Header().Set("Content-Type", "image/jpeg")
			io.WriteString(w, "JPEGDATA")
			return
		}
		w.Header().Set("Content-Type", "multipart/x-mixed-replace;boundary=frame")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "--frame\r\nContent-Type: image/jpeg\r\nContent-Length: 5\r\n\r\nAAAAA\r\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, "--frame\r\nContent-Type: image/jpeg\r\nContent-Length: 5\r\n\r\nBBBBB\r\n")
	}))
	defer up.Close()
	upURL, _ := url.Parse(up.URL)

	front := httptest.NewServer(NewProxy(upURL, nil))
	defer front.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", front.URL+"/video/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if p := <-gotPath; p != "/stream" {
		t.Fatalf("upstream path %q, want /stream", p)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "multipart/x-mixed-replace") {
		t.Fatalf("content type %q", ct)
	}
	br := bufio.NewReader(resp.Body)
	var first strings.Builder
	for !strings.Contains(first.String(), "AAAAA") {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("first part not streamed before upstream finished: %v", err)
		}
		first.WriteString(line)
	}
	close(release)
	rest, _ := io.ReadAll(br)
	if !strings.Contains(string(rest), "BBBBB") {
		t.Fatalf("second part missing: %q", rest)
	}

	sresp, err := http.Get(front.URL + "/video/snapshot")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(sresp.Body)
	sresp.Body.Close()
	if string(body) != "JPEGDATA" || <-gotPath != "/snapshot" {
		t.Fatalf("snapshot proxy returned %q", body)
	}
}

func TestProxyUpstreamDown(t *testing.T) {
	front := httptest.NewServer(NewProxy(&url.URL{Scheme: "http", Host: "127.0.0.1:1"}, nil))
	defer front.Close()
	resp, err := http.Get(front.URL + "/video/snapshot")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", resp.StatusCode)
	}
}

func TestSupervisorArgsAndMissingBinary(t *testing.T) {
	s := NewSupervisor("/dev/video9", "ustreamer-does-not-exist-here", 8099)
	want := "--device=/dev/video9 --format=MJPEG --encoder=HW --resolution=1920x1080 --desired-fps=30 --host=127.0.0.1 --port=8099 --slowdown --drop-same-frames=30"
	if got := strings.Join(s.Args(), " "); got != want {
		t.Fatalf("args %q", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		st, d := s.Status()
		if st == "unavailable" && strings.Contains(d, "not found") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status %s %q", st, d)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

// TestSupervisorOnStatus checks that every state change calls the hook and
// that a nil hook is skipped.
func TestSupervisorOnStatus(t *testing.T) {
	s := NewSupervisor("/dev/video9", "ustreamer-does-not-exist-here", 8099)
	s.set("running", "nil hook")
	var n atomic.Int32
	s.OnStatus = func() { n.Add(1) }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.Run(ctx)
	if st, _ := s.Status(); st != "stopped" {
		t.Fatalf("status %s", st)
	}
	if n.Load() < 2 {
		t.Fatalf("hook called %d times, want 2 or more", n.Load())
	}
}

// A viewer that reads slowly is sent the newest picture, not the backlog.
func TestLatestBodyDropsBacklog(t *testing.T) {
	pr, pw := io.Pipe()
	b := newLatest(pr, "")
	defer b.Close()
	part := func(s string) string {
		return "Content-Type: image/jpeg\r\nContent-Length: " + strconv.Itoa(len(s)) + "\r\n\r\n" + s + "\r\n--frame\r\n"
	}
	io.WriteString(pw, "--frame\r\n"+part("one"))
	buf := make([]byte, 4096)
	n, err := b.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "one") {
		t.Fatalf("first part: %q, %v", buf[:n], err)
	}
	for _, s := range []string{"two", "three", "four"} {
		io.WriteString(pw, part(s))
	}
	// The pump has taken all three once a fifth write is accepted.
	io.WriteString(pw, part("five"))
	pw.Close()
	rest, _ := io.ReadAll(b)
	got := string(rest)
	if strings.Contains(got, "two") || strings.Contains(got, "three") || !strings.Contains(got, "five") {
		t.Fatalf("backlog not dropped: %q", got)
	}
	if !strings.HasSuffix(got, "five\r\n--frame\r\n") {
		t.Fatalf("part not whole: %q", got)
	}
}

// Parts with no length pass through whole and in order.
func TestLatestBodyRawFallback(t *testing.T) {
	in := "--frame\r\nContent-Type: image/jpeg\r\n\r\nAAAAA\r\n--frame\r\nContent-Type: image/jpeg\r\n\r\nBBBBB\r\n"
	b := newLatest(io.NopCloser(strings.NewReader(in)), "")
	out, err := io.ReadAll(b)
	if err != nil || string(out) != in {
		t.Fatalf("raw fallback changed the stream: %q, %v", out, err)
	}
}

// With early headers every picture is followed by the next part's headers.
func TestLatestBodyEarlyHeaders(t *testing.T) {
	in := "--frame\r\nContent-Type: image/jpeg\r\nContent-Length: 3\r\nX-Timestamp: 1.0\r\n\r\nONE\r\n--frame\r\n" +
		"Content-Type: image/jpeg\r\nContent-Length: 3\r\n\r\nTWO\r\n--frame\r\n"
	pr, pw := io.Pipe()
	b := newLatest(pr, "frame")
	defer b.Close()
	next := "--frame\r\nContent-Type: image/jpeg\r\n\r\n"
	buf := make([]byte, 4096)
	io.WriteString(pw, in[:strings.Index(in, "Content-Type: image/jpeg\r\nContent-Length: 3\r\n\r\nTWO")])
	n, err := b.Read(buf)
	if got, want := string(buf[:n]), next+"ONE\r\n"+next; err != nil || got != want {
		t.Fatalf("first picture %q, %v, want %q", got, err, want)
	}
	io.WriteString(pw, in[strings.Index(in, "Content-Type: image/jpeg\r\nContent-Length: 3\r\n\r\nTWO"):])
	n, err = b.Read(buf)
	if got, want := string(buf[:n]), "TWO\r\n"+next; err != nil || got != want {
		t.Fatalf("second picture %q, %v, want %q", got, err, want)
	}
}
