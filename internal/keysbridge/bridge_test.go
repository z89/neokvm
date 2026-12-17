package keysbridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// guard bounds every wait. It is only reached when a test fails.
const guard = 2 * time.Second

// fakePort stands in for the serial port. The test plays the board by
// writing to board, and sees what the bridge wrote on writes.
type fakePort struct {
	r      *io.PipeReader
	board  *io.PipeWriter
	writes chan []byte
	mu     sync.Mutex
	closed bool
	done   chan struct{}
}

func newFakePort() *fakePort {
	r, w := io.Pipe()
	return &fakePort{r: r, board: w, writes: make(chan []byte, 64), done: make(chan struct{})}
}

func (p *fakePort) Read(b []byte) (int, error) { return p.r.Read(b) }

func (p *fakePort) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, errors.New("fake port closed")
	}
	p.writes <- append([]byte(nil), b...)
	return len(b), nil
}

func (p *fakePort) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.closed = true
		p.r.CloseWithError(errors.New("fake port closed"))
		close(p.done)
	}
	return nil
}

// fail makes the next Read return an error, as a port that went away.
func (p *fakePort) fail() { p.board.CloseWithError(errors.New("input/output error")) }

// emit plays the board sending b. It returns once the bridge has read it.
func (p *fakePort) emit(t *testing.T, b []byte) {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := p.board.Write(b); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("board write: %v", err)
		}
	case <-time.After(guard):
		t.Fatal("bridge did not read the serial port")
	}
}

// expectWritten waits until the bridge has written exactly want to the
// serial port, in one or more writes.
func (p *fakePort) expectWritten(t *testing.T, want []byte) {
	t.Helper()
	var got []byte
	deadline := time.After(guard)
	for len(got) < len(want) {
		select {
		case b := <-p.writes:
			got = append(got, b...)
		case <-deadline:
			t.Fatalf("serial got %d of %d bytes", len(got), len(want))
		}
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("serial got %q, want %q", got, want)
	}
}

func (p *fakePort) expectNothingWritten(t *testing.T) {
	t.Helper()
	select {
	case b := <-p.writes:
		t.Fatalf("serial got %q with no client", b)
	default:
	}
}

// logLines collects log lines so tests can wait for events.
type logLines struct {
	mu    sync.Mutex
	lines []string
	wake  chan struct{}
}

func (l *logLines) Write(b []byte) (int, error) {
	l.mu.Lock()
	l.lines = append(l.lines, strings.TrimSpace(string(b)))
	l.mu.Unlock()
	select {
	case l.wake <- struct{}{}:
	default:
	}
	return len(b), nil
}

// waitFor waits for the n-th log line (counting from 1) containing sub.
func (l *logLines) waitFor(t *testing.T, sub string, n int) {
	t.Helper()
	deadline := time.After(guard)
	for {
		l.mu.Lock()
		count := 0
		for _, s := range l.lines {
			if strings.Contains(s, sub) {
				count++
			}
		}
		all := strings.Join(l.lines, "\n")
		l.mu.Unlock()
		if count >= n {
			return
		}
		select {
		case <-l.wake:
		case <-deadline:
			t.Fatalf("log line %q (#%d) never came, log:\n%s", sub, n, all)
		}
	}
}

func (l *logLines) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

type harness struct {
	t      *testing.T
	addr   string
	logs   *logLines
	cancel context.CancelFunc
	done   chan error
	opens  chan func() (io.ReadWriteCloser, error)
	stop   chan struct{}
}

// start runs a bridge on 127.0.0.1. Each serial open takes its result
// from h.opens.
func start(t *testing.T, peer string) *harness {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{
		t:     t,
		addr:  ln.Addr().String(),
		logs:  &logLines{wake: make(chan struct{}, 1)},
		done:  make(chan error, 1),
		opens: make(chan func() (io.ReadWriteCloser, error), 4),
		stop:  make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	cfg := Config{
		Listener: ln,
		Peer:     netip.MustParseAddr(peer),
		Device:   "fake",
		Log:      log.New(h.logs, "", 0),
		Open: func() (io.ReadWriteCloser, error) {
			select {
			case f := <-h.opens:
				return f()
			case <-h.stop:
				return nil, errors.New("test over")
			}
		},
		RetryDelay:   5 * time.Millisecond,
		WriteTimeout: 50 * time.Millisecond,
	}
	go func() { h.done <- Run(ctx, cfg) }()
	t.Cleanup(h.shutdown)
	return h
}

func (h *harness) port(p *fakePort) {
	h.opens <- func() (io.ReadWriteCloser, error) { return p, nil }
}

func (h *harness) openErr(err error) {
	h.opens <- func() (io.ReadWriteCloser, error) { return nil, err }
}

func (h *harness) shutdown() {
	h.cancel()
	select {
	case <-h.stop:
	default:
		close(h.stop)
	}
	select {
	case err := <-h.done:
		if err != nil {
			h.t.Errorf("Run: %v", err)
		}
		h.done <- nil
	case <-time.After(guard):
		h.t.Fatal("Run did not return after cancel")
	}
}

func (h *harness) dial() net.Conn {
	h.t.Helper()
	c, err := net.DialTimeout("tcp", h.addr, guard)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { c.Close() })
	return c
}

func expectRead(t *testing.T, c net.Conn, want []byte) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(guard))
	got := make([]byte, len(want))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("client read: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("client got %q, want %q", got, want)
	}
}

func expectClosed(t *testing.T, c net.Conn) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(guard))
	b := make([]byte, 16)
	n, err := c.Read(b)
	if err == nil || n > 0 {
		t.Fatalf("connection still open: read %d bytes, err %v", n, err)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatal("connection still open after the guard timeout")
	}
}

func TestForwardBothWays(t *testing.T) {
	h := start(t, "127.0.0.1")
	p := newFakePort()
	h.port(p)
	h.logs.waitFor(t, "serial fake open", 1)

	c := h.dial()
	h.logs.waitFor(t, "client connected", 1)

	// Every byte value, including frame delimiters, passes unchanged.
	req := make([]byte, 256)
	for i := range req {
		req[i] = byte(i)
	}
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	p.expectWritten(t, req)

	reply := []byte{0x03, 0x80, 0x01, 0x00, 0xff, 0x00}
	p.emit(t, reply)
	expectRead(t, c, reply)

	secret := []byte("hunter2")
	c.Write(secret)
	p.expectWritten(t, secret)

	c.Close()
	h.logs.waitFor(t, "263 bytes to board, 6 bytes from board", 1)
	if strings.Contains(h.logs.all(), string(secret)) {
		t.Fatal("payload bytes leaked into the log")
	}
}

func TestRefusesWrongPeer(t *testing.T) {
	h := start(t, "127.0.0.2")
	p := newFakePort()
	h.port(p)
	h.logs.waitFor(t, "serial fake open", 1)

	c := h.dial()
	c.Write([]byte("abc"))
	expectClosed(t, c)
	h.logs.waitFor(t, "not the allowed peer", 1)
	p.expectNothingWritten(t)
}

func TestReplacement(t *testing.T) {
	h := start(t, "127.0.0.1")
	p := newFakePort()
	h.port(p)
	h.logs.waitFor(t, "serial fake open", 1)

	a := h.dial()
	h.logs.waitFor(t, "client connected", 1)
	a.Write([]byte("A"))
	p.expectWritten(t, []byte("A"))

	// A half-dead client A never stops B getting in.
	b := h.dial()
	h.logs.waitFor(t, "replaced by", 1)
	expectClosed(t, a)

	b.Write([]byte("B"))
	p.expectWritten(t, []byte("B"))
	p.emit(t, []byte("r"))
	expectRead(t, b, []byte("r"))
}

func TestNothingWrittenWithoutClient(t *testing.T) {
	h := start(t, "127.0.0.1")
	p := newFakePort()
	h.port(p)
	h.logs.waitFor(t, "serial fake open", 1)

	// The board's output is read and dropped with no client.
	p.emit(t, []byte("stale reply"))
	p.expectNothingWritten(t)

	c := h.dial()
	h.logs.waitFor(t, "client connected", 1)
	c.Write([]byte("x"))
	p.expectWritten(t, []byte("x"))
	c.Close()
	h.logs.waitFor(t, "closed by client", 1)

	p.emit(t, []byte("more"))
	p.expectNothingWritten(t)
}

func TestSerialFailureAndRecovery(t *testing.T) {
	h := start(t, "127.0.0.1")
	h.openErr(errors.New("open fake: no such file"))
	h.logs.waitFor(t, "serial open failed", 1)

	// While the port is down a client is closed at once. The next open
	// attempt is waiting on h.opens, so the port is down for sure.
	c := h.dial()
	expectClosed(t, c)
	h.logs.waitFor(t, "serial port not open", 1)

	p1 := newFakePort()
	h.port(p1)
	h.logs.waitFor(t, "serial fake open", 1)
	c1 := h.dial()
	h.logs.waitFor(t, "client connected", 1)
	c1.Write([]byte("1"))
	p1.expectWritten(t, []byte("1"))

	// The port errors: the client is closed and the port reopened.
	p1.fail()
	h.logs.waitFor(t, "serial error", 1)
	expectClosed(t, c1)
	select {
	case <-p1.done:
	case <-time.After(guard):
		t.Fatal("failed port was not closed")
	}

	p2 := newFakePort()
	h.port(p2)
	h.logs.waitFor(t, "serial fake open", 2)
	c2 := h.dial()
	h.logs.waitFor(t, "client connected", 2)
	c2.Write([]byte("2"))
	p2.expectWritten(t, []byte("2"))
	p2.emit(t, []byte("ok"))
	expectRead(t, c2, []byte("ok"))
}

func TestShutdown(t *testing.T) {
	h := start(t, "127.0.0.1")
	p := newFakePort()
	h.port(p)
	h.logs.waitFor(t, "serial fake open", 1)
	c := h.dial()
	h.logs.waitFor(t, "client connected", 1)

	h.shutdown()
	expectClosed(t, c)
	select {
	case <-p.done:
	default:
		t.Fatal("serial port still open after shutdown")
	}
	if _, err := net.DialTimeout("tcp", h.addr, guard); err == nil {
		t.Fatal("listener still accepting after shutdown")
	}
	if !strings.Contains(h.logs.all(), "stopped") {
		t.Fatal("no stop line in the log")
	}
}

func TestCheckListen(t *testing.T) {
	good := []string{"10.0.0.1:7000", "[fd00::1]:7000", "127.0.0.1:1", "bridge.example:7000"}
	bad := []string{"", ":7000", "0.0.0.0:7000", "[::]:7000", "[::ffff:0.0.0.0]:7000", "10.0.0.1", "10.0.0.1:0", "10.0.0.1:x", "10.0.0.1:70000"}
	for _, a := range good {
		if err := CheckListen(a); err != nil {
			t.Errorf("CheckListen(%q): %v", a, err)
		}
	}
	for _, a := range bad {
		if err := CheckListen(a); err == nil {
			t.Errorf("CheckListen(%q) accepted", a)
		}
	}
}

func TestParsePeer(t *testing.T) {
	for _, s := range []string{"10.0.0.2", "fd00::2", "::ffff:10.0.0.2"} {
		if _, err := ParsePeer(s); err != nil {
			t.Errorf("ParsePeer(%q): %v", s, err)
		}
	}
	if ip, _ := ParsePeer("::ffff:10.0.0.2"); ip != netip.MustParseAddr("10.0.0.2") {
		t.Errorf("mapped address not unmapped: %v", ip)
	}
	for _, s := range []string{"", "0.0.0.0", "::", "bridge.example", "10.0.0.0/24"} {
		if _, err := ParsePeer(s); err == nil {
			t.Errorf("ParsePeer(%q) accepted", s)
		}
	}
}
