package serialhub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"
)

// fakePort is an in-memory port. Test code feeds output with emit and reads
// what the hub wrote from writes.
type fakePort struct {
	pr     *io.PipeReader
	pw     *io.PipeWriter
	writes chan []byte
	mu     sync.Mutex
	closed bool
}

func newFakePort() *fakePort {
	pr, pw := io.Pipe()
	return &fakePort{pr: pr, pw: pw, writes: make(chan []byte, 16)}
}

func (f *fakePort) Read(p []byte) (int, error) { return f.pr.Read(p) }
func (f *fakePort) Write(p []byte) (int, error) {
	f.writes <- append([]byte(nil), p...)
	return len(p), nil
}
func (f *fakePort) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	f.pr.Close()
	return nil
}
func (f *fakePort) isClosed() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.closed }
func (f *fakePort) emit(t *testing.T, s string) {
	t.Helper()
	if _, err := f.pw.Write([]byte(s)); err != nil {
		t.Fatalf("emit: %v", err)
	}
}

type fakeOpener struct {
	mu    sync.Mutex
	paths []string
	ports []*fakePort
	err   error
}

func (o *fakeOpener) open(path string, baud int) (Port, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.paths = append(o.paths, path)
	if o.err != nil {
		return nil, o.err
	}
	p := newFakePort()
	o.ports = append(o.ports, p)
	return p, nil
}

func (o *fakeOpener) count() int { o.mu.Lock(); defer o.mu.Unlock(); return len(o.paths) }
func (o *fakeOpener) last() *fakePort {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.ports[len(o.ports)-1]
}

// newTestHub returns a hub whose clock moves past the reopen gap on every call.
func newTestHub(path string, open Opener) *Hub {
	h := New(path, 115200, open)
	var mu sync.Mutex
	t0 := time.Unix(0, 0)
	h.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		t0 = t0.Add(10 * time.Second)
		return t0
	}
	return h
}

func recv(t *testing.T, c *Client) Msg {
	t.Helper()
	select {
	case m := <-c.Out():
		return m
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a message")
	}
	return Msg{}
}

func recvState(t *testing.T, c *Client) stateJSON {
	t.Helper()
	for {
		m := recv(t, c)
		if m.Binary {
			continue
		}
		var s stateJSON
		if err := json.Unmarshal(m.Data, &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
}

func recvBinary(t *testing.T, c *Client) []byte {
	t.Helper()
	for {
		if m := recv(t, c); m.Binary {
			return m.Data
		}
	}
}

func TestUnarmedInputDroppedArmedInputReachesPort(t *testing.T) {
	o := &fakeOpener{}
	h := newTestHub("/dev/fake0", o.open)
	a, b := NewClient(), NewClient()
	h.Join(a)
	h.Join(b)
	if s := recvState(t, a); s.Armed || s.Port != StateOpen {
		t.Fatalf("new client state = %+v, want open and unarmed", s)
	}
	p := o.last()

	if h.Input(a, []byte("nope")) {
		t.Fatal("unarmed input was accepted")
	}
	h.SetArmed(a, true)
	for s := recvState(t, a); !s.Armed; s = recvState(t, a) {
	}
	if h.Input(b, []byte("still no")) {
		t.Fatal("input from the other, unarmed client was accepted")
	}
	if !h.Input(a, []byte("yes")) {
		t.Fatal("armed input was dropped")
	}
	select {
	case w := <-p.writes:
		if string(w) != "yes" {
			t.Fatalf("port got %q, want only %q", w, "yes")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("armed input never reached the port")
	}
	h.SetArmed(a, false)
	if h.Input(a, []byte("after disarm")) {
		t.Fatal("input accepted after disarm")
	}
	select {
	case w := <-p.writes:
		t.Fatalf("unexpected write %q", w)
	case <-time.After(100 * time.Millisecond):
	}
	if got := o.paths; len(got) != 1 || got[0] != "/dev/fake0" {
		t.Fatalf("opened %v, want only the configured path once", got)
	}
}

func TestRingReplayToJoiningClient(t *testing.T) {
	o := &fakeOpener{}
	h := newTestHub("/dev/fake0", o.open)
	a := NewClient()
	h.Join(a)
	p := o.last()
	p.emit(t, "boot log ")
	p.emit(t, "login: ")
	var got []byte
	for len(got) < len("boot log login: ") {
		got = append(got, recvBinary(t, a)...)
	}

	b := NewClient()
	h.Join(b)
	first := recv(t, b)
	if !first.Binary || string(first.Data) != "boot log login: " {
		t.Fatalf("replay = %q (binary %v), want the buffered output", first.Data, first.Binary)
	}
	if s := recvState(t, b); s.Port != StateOpen || s.Armed {
		t.Fatalf("state after replay = %+v", s)
	}
}

func TestRingKeepsLast64KiB(t *testing.T) {
	r := newRing(RingSize)
	var all bytes.Buffer
	for i := 0; all.Len() < 3*RingSize; i++ {
		chunk := []byte(fmt.Sprintf("line %06d %s\n", i, strings.Repeat("x", i%97)))
		all.Write(chunk)
		r.Write(chunk)
	}
	want := all.Bytes()[all.Len()-RingSize:]
	if !bytes.Equal(r.Bytes(), want) {
		t.Fatal("ring does not hold the last 64 KiB")
	}
	big := bytes.Repeat([]byte("y"), RingSize+10)
	big[len(big)-1] = 'z'
	r.Write(big)
	if b := r.Bytes(); len(b) != RingSize || b[len(b)-1] != 'z' {
		t.Fatal("oversized write not truncated to the newest bytes")
	}
}

func TestPortClosesWhenLastClientLeaves(t *testing.T) {
	o := &fakeOpener{}
	h := newTestHub("/dev/fake0", o.open)
	if o.count() != 0 {
		t.Fatal("port opened with no clients")
	}
	a, b := NewClient(), NewClient()
	h.Join(a)
	h.Join(b)
	if o.count() != 1 {
		t.Fatalf("opened %d times, want 1", o.count())
	}
	p := o.last()
	h.Leave(a)
	if p.isClosed() {
		t.Fatal("port closed while a client is still connected")
	}
	h.Leave(b)
	if !p.isClosed() {
		t.Fatal("port still open after the last client left")
	}
	if st, _ := h.Status(); st == StateOpen {
		t.Fatal("status still says open")
	}
	c := NewClient()
	h.Join(c)
	if o.count() != 2 {
		t.Fatal("port not reopened for a new client")
	}
	h.Leave(c)
}

func TestReadErrorClosesPortWithoutRetry(t *testing.T) {
	o := &fakeOpener{}
	h := newTestHub("/dev/fake0", o.open)
	a := NewClient()
	h.Join(a)
	recvState(t, a)
	p := o.last()
	p.pw.CloseWithError(errors.New("device removed"))
	s := recvState(t, a)
	if s.Port != StateError || !strings.Contains(s.Detail, "device removed") {
		t.Fatalf("state = %+v, want an error naming the cause", s)
	}
	time.Sleep(50 * time.Millisecond)
	if o.count() != 1 {
		t.Fatal("hub retried the open on its own")
	}
	h.Reopen(a)
	if s := recvState(t, a); s.Port != StateOpen || o.count() != 2 {
		t.Fatalf("reopen failed: %+v, opens %d", s, o.count())
	}
	h.Leave(a)
}

// openPTY returns the master side and the slave path of a new pseudo-terminal.
func openPTY(t *testing.T) (*os.File, string) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminal support: %v", err)
	}
	t.Cleanup(func() { m.Close() })
	rc, err := m.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	var ierr error
	rc.Control(func(fd uintptr) {
		if ierr = unix.IoctlSetPointerInt(int(fd), unix.TIOCSPTLCK, 0); ierr != nil {
			return
		}
		n, ierr = unix.IoctlGetInt(int(fd), unix.TIOCGPTN)
	})
	if ierr != nil {
		t.Fatal(ierr)
	}
	return m, fmt.Sprintf("/dev/pts/%d", n)
}

func TestLockBusyReported(t *testing.T) {
	_, slave := openPTY(t)
	holder, err := os.OpenFile(slave, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := unix.Flock(int(holder.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	h := newTestHub(slave, OpenDevice)
	a := NewClient()
	start := time.Now()
	h.Join(a)
	if time.Since(start) > time.Second {
		t.Fatal("join waited for the lock")
	}
	s := recvState(t, a)
	if s.Port != StateBusy || s.Detail != "in use by another program" {
		t.Fatalf("state = %+v, want busy", s)
	}
	if st, d := h.Status(); st != StateBusy || d != "in use by another program" {
		t.Fatalf("status = %s %q", st, d)
	}

	unix.Flock(int(holder.Fd()), unix.LOCK_UN)
	h.Reopen(a)
	if s := recvState(t, a); s.Port != StateOpen {
		t.Fatalf("after unlock state = %+v, want open", s)
	}
	h.Leave(a)
	if err := unix.Flock(int(holder.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatalf("hub kept the lock after the last client left: %v", err)
	}
}

// TestWebsocketOverPTY runs the whole path: websocket, hub, real opener and
// a pseudo-terminal standing in for the serial adapter.
func TestWebsocketOverPTY(t *testing.T) {
	master, slave := openPTY(t)
	h := New(slave, 115200, OpenDevice)
	srv := httptest.NewServer(h)
	defer srv.Close()
	defer h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	readState := func() stateJSON {
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if typ == websocket.MessageText {
				var s stateJSON
				json.Unmarshal(data, &s)
				return s
			}
		}
	}
	if s := readState(); s.Port != StateOpen || s.Armed {
		t.Fatalf("initial state %+v", s)
	}

	// Server output reaches the client.
	if _, err := master.Write([]byte("login: ")); err != nil {
		t.Fatal(err)
	}
	typ, data, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || string(data) != "login: " {
		t.Fatalf("got %v %q %v", typ, data, err)
	}

	// Unarmed bytes are dropped, armed bytes arrive.
	conn.Write(ctx, websocket.MessageBinary, []byte("DROPPED"))
	conn.Write(ctx, websocket.MessageText, []byte(`{"type":"arm"}`))
	if s := readState(); !s.Armed {
		t.Fatal("arm not acknowledged")
	}
	conn.Write(ctx, websocket.MessageBinary, []byte("ok\r"))

	master.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 64)
	n, err := master.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "ok\r" {
		t.Fatalf("pty got %q, want only the armed bytes", buf[:n])
	}
}

// A client that joins inside the open limit must still end up on an open
// port, without asking again. Uses the real clock.
func TestJoinInsideOpenLimitOpensLater(t *testing.T) {
	o := &fakeOpener{}
	h := New("/dev/fake0", 115200, o.open)
	a := NewClient()
	h.Join(a)
	if s := recvState(t, a); s.Port != StateOpen {
		t.Fatalf("first join: port %q, want open", s.Port)
	}
	h.Leave(a)
	b := NewClient()
	h.Join(b) // well inside one second of the first open
	if s := recvState(t, b); s.Port != StateClosed {
		t.Fatalf("second join: port %q, want closed while the limit holds", s.Port)
	}
	if s := recvState(t, b); s.Port != StateOpen {
		t.Fatalf("deferred open: port %q, want open", s.Port)
	}
	if o.count() != 2 {
		t.Fatalf("opened %d times, want 2", o.count())
	}
	h.Leave(b)
}

// Output is kept while the port is closed and replayed, with a mark, to a
// client that joins later.
func TestHistoryKeptAcrossPortClose(t *testing.T) {
	o := &fakeOpener{}
	h := newTestHub("/dev/fake0", o.open)
	a := NewClient()
	h.Join(a)
	o.last().emit(t, "host login: ")
	if got := string(recvBinary(t, a)); got != "host login: " {
		t.Fatalf("live output %q", got)
	}
	h.Leave(a)
	b := NewClient()
	h.Join(b)
	if got := string(recvBinary(t, b)); got != "host login: " {
		t.Fatalf("replayed history %q, want the earlier output", got)
	}
	if got := string(recvBinary(t, b)); got != string(reopenMark) {
		t.Fatalf("after history got %q, want the reopen mark", got)
	}
	h.Leave(b)
}

// With Hold the port opens with no clients, stays open when the last client
// leaves, and output printed with no client connected reaches a later client.
func TestHoldKeepsPortOpenAndRecords(t *testing.T) {
	o := &fakeOpener{}
	h := newTestHub("/dev/fake0", o.open)
	h.Hold()
	defer h.Close()
	if o.count() != 1 {
		t.Fatalf("opened %d times at Hold, want 1", o.count())
	}
	p := o.last()
	p.emit(t, "boot text\r\n")
	a := NewClient()
	deadline := time.Now().Add(2 * time.Second)
	recorded := func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.ring.Bytes()) > 0 }
	for !recorded() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	h.Join(a)
	if got := string(recvBinary(t, a)); got != "boot text\r\n" {
		t.Fatalf("history %q, want the output printed with no client", got)
	}
	h.Leave(a)
	if p.isClosed() {
		t.Fatal("held port closed when the last client left")
	}
	if o.count() != 1 {
		t.Fatalf("opened %d times, want 1", o.count())
	}
}

// logFiles returns the history files in dir, oldest first, with their text.
func logFiles(t *testing.T, dir string) (names, texts []string) {
	t.Helper()
	for _, n := range sessionNames(dir) {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		names, texts = append(names, n), append(texts, string(b))
	}
	return
}

// histHub returns a held hub that records to dir, and its port.
func histHub(t *testing.T, dir string) (*Hub, *fakePort) {
	t.Helper()
	o := &fakeOpener{}
	h := newTestHub("/dev/fake0", o.open)
	if err := h.EnableHistory(dir, testMarks); err != nil {
		t.Fatal(err)
	}
	h.Hold()
	return h, o.last()
}

// emitWait feeds output and waits until the hub has recorded all of it.
func emitWait(t *testing.T, h *Hub, p *fakePort, s string) {
	t.Helper()
	total := func() int64 { h.mu.Lock(); defer h.mu.Unlock(); return h.recorded }
	want := total() + int64(len(s))
	p.emit(t, s)
	deadline := time.Now().Add(5 * time.Second)
	for total() < want {
		if time.Now().After(deadline) {
			t.Fatalf("hub recorded %d bytes, want %d", total(), want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

const (
	bootLine = "[    0.000000] Linux version 6.1.0-example\r\n"
	downLine = "[  300.000000] reboot: Power down\r\n"
)

// testMarks are the marks of one example target. The recorder itself holds
// no such text.
var testMarks = Marks{
	Start: []*regexp.Regexp{regexp.MustCompile(`\[ *\d+\.\d{6}\] Linux version \d`)},
	End:   []*regexp.Regexp{regexp.MustCompile(`\] reboot: (Power down|System halted)`)},
}

// The history survives a restart: a new hub on the same directory replays
// what the old one recorded and goes on in the same file.
func TestHistorySurvivesRestart(t *testing.T) {
	dir := t.TempDir() + "/logs"
	h, p := histHub(t, dir)
	emitWait(t, h, p, "host login: ")
	h.Close()

	names, texts := logFiles(t, dir)
	if len(names) != 1 || !strings.HasSuffix(texts[0], "host login: ") {
		t.Fatalf("files %v, text %q", names, texts)
	}
	if fi, _ := os.Stat(filepath.Join(dir, names[0])); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}
	h2, p2 := histHub(t, dir)
	defer h2.Close()
	b := NewClient()
	h2.Join(b)
	if got := string(recvBinary(t, b)); !strings.Contains(got, "host login: \x1bD\x1bM\x1b7\x1b[L\r\x1b[?7l\x1b[0m[neokvm: port reopened") || !strings.HasSuffix(got, "not shown]\x1b[?7h\x1b8\x1b[B") {
		t.Fatalf("after restart got %q, want the recorded output", got)
	}
	emitWait(t, h2, p2, "more\r\n")
	if names, _ := logFiles(t, dir); len(names) != 1 {
		t.Fatalf("restart made a new file: %v", names)
	}
}

// A kernel boot line starts a new file, also when it follows an unfinished
// line such as a login prompt. The boot line itself goes to the new file.
func TestBootStartsNewLog(t *testing.T) {
	dir := t.TempDir()
	h, p := histHub(t, dir)
	defer h.Close()
	emitWait(t, h, p, bootLine+"[    9.000000] first boot\r\nhost login: ")
	emitWait(t, h, p, bootLine+"[    1.000000] second boot\r\n")
	names, texts := logFiles(t, dir)
	if len(names) != 2 {
		t.Fatalf("files %v, want 2", names)
	}
	if !strings.Contains(texts[0], "first boot\r\nhost login: \r\n[neokvm: log ended ") || strings.Contains(texts[0], "second boot") {
		t.Fatalf("first file %q", texts[0])
	}
	if !strings.HasPrefix(texts[1], "[neokvm: log started ") || !strings.HasSuffix(texts[1], ": start mark matched]\r\n"+bootLine+"[    1.000000] second boot\r\n") {
		t.Fatalf("second file %q", texts[1])
	}
	if strings.Count(texts[0], "Linux version") != 1 {
		t.Fatalf("boot line not moved out of the first file: %q", texts[0])
	}
}

// A power-down line ends the file. The next boot makes exactly one new file.
func TestPowerDownEndsLog(t *testing.T) {
	dir := t.TempDir()
	h, p := histHub(t, dir)
	emitWait(t, h, p, bootLine+downLine)
	_, texts := logFiles(t, dir)
	if len(texts) != 1 || !strings.Contains(texts[0], "[neokvm: log ended ") {
		t.Fatalf("after power down: %q", texts)
	}
	h.Close()

	// The ended state survives a restart of the server.
	h2, p2 := histHub(t, dir)
	defer h2.Close()
	emitWait(t, h2, p2, "GRUB menu\r\n"+bootLine+"[    2.000000] up\r\n")
	names, texts := logFiles(t, dir)
	if len(names) != 2 {
		t.Fatalf("files %v, want 2", names)
	}
	if strings.Contains(texts[0], "GRUB") || !strings.Contains(texts[1], "first output after the last log ended]\r\nGRUB menu\r\n"+bootLine) {
		t.Fatalf("files %q", texts)
	}
}

// Stray bytes from a port that lost power do not start the next log. They are
// kept and go into it once text arrives.
func TestStrayBytesAfterPowerDownDoNotStartLog(t *testing.T) {
	dir := t.TempDir()
	h, p := histHub(t, dir)
	defer h.Close()
	emitWait(t, h, p, bootLine+downLine)
	emitWait(t, h, p, "\x00")
	emitWait(t, h, p, "\xff\x00")
	names, _ := logFiles(t, dir)
	if len(names) != 1 {
		t.Fatalf("stray bytes started a log: %v", names)
	}
	ev, err := os.ReadFile(filepath.Join(dir, eventsName))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(ev), "kept back until text arrives, first bytes: 00\n"); n != 1 {
		t.Fatalf("journal has %d kept-back lines, want 1: %q", n, ev)
	}
	emitWait(t, h, p, "  Booting `Example OS'\r\n"+bootLine)
	names, texts := logFiles(t, dir)
	if len(names) != 2 {
		t.Fatalf("files %v, want 2", names)
	}
	if !strings.Contains(texts[1], "first output after the last log ended]\r\n\x00\xff\x00  Booting `Example OS'\r\n"+bootLine) {
		t.Fatalf("second file %q", texts[1])
	}
}

// With no marks set the recorder knows no operating system: boot and
// power-down text of any kind stays in one file.
func TestNoMarksNeverSplitsOnText(t *testing.T) {
	dir := t.TempDir()
	o := &fakeOpener{}
	h := newTestHub("/dev/fake0", o.open)
	if err := h.EnableHistory(dir, Marks{}); err != nil {
		t.Fatal(err)
	}
	h.Hold()
	defer h.Close()
	p := o.last()
	emitWait(t, h, p, bootLine+downLine+bootLine+"SAC>\r\n")
	if names, _ := logFiles(t, dir); len(names) != 1 {
		t.Fatalf("files %v, want 1", names)
	}
}

// Power reports from a hardware signal bound the logs with no marks set and
// whatever the target prints.
func TestPowerReportsBoundLogs(t *testing.T) {
	dir := t.TempDir()
	o := &fakeOpener{}
	h := newTestHub("/dev/fake0", o.open)
	if err := h.EnableHistory(dir, Marks{}); err != nil {
		t.Fatal(err)
	}
	h.Hold()
	defer h.Close()
	p := o.last()
	h.SetPower(true, "power LED")
	emitWait(t, h, p, "firmware text\r\nSAC>\r\n")
	h.SetPower(false, "power LED")
	emitWait(t, h, p, "\x00")
	names, texts := logFiles(t, dir)
	if len(names) != 1 || !strings.Contains(texts[0], "SAC>\r\n\r\n[neokvm: log ended ") || !strings.HasSuffix(texts[0], ": power off reported by power LED]\r\n") {
		t.Fatalf("after power off: %v %q", names, texts)
	}
	h.SetPower(true, "power LED")
	emitWait(t, h, p, "second run\r\n")
	names, texts = logFiles(t, dir)
	if len(names) != 2 || !strings.Contains(texts[1], ": power on reported by power LED]\r\n\x00second run\r\n") {
		t.Fatalf("after power on: %v %q", names, texts)
	}
	ev, _ := os.ReadFile(filepath.Join(dir, eventsName))
	for _, want := range []string{"power on reported by power LED\n", "power off reported by power LED\n", ": power on reported by power LED\n"} {
		if !strings.Contains(string(ev), want) {
			t.Fatalf("journal lacks %q: %q", want, ev)
		}
	}
}

// A boot line printed right after a client typed is command output, such as
// dmesg, and does not split the log.
func TestTypedDmesgDoesNotSplit(t *testing.T) {
	dir := t.TempDir()
	h, p := histHub(t, dir)
	defer h.Close()
	clock := time.Unix(1000, 0)
	var cmu sync.Mutex
	h.mu.Lock()
	h.now = func() time.Time { cmu.Lock(); defer cmu.Unlock(); return clock }
	h.mu.Unlock()
	c := NewClient()
	h.Join(c)
	h.SetArmed(c, true)
	emitWait(t, h, p, bootLine+"$ ")
	if !h.Input(c, []byte("dmesg\r")) {
		t.Fatal("input not queued")
	}
	<-p.writes
	emitWait(t, h, p, "dmesg\r\n"+bootLine+"$ ")
	if names, _ := logFiles(t, dir); len(names) != 1 {
		t.Fatalf("typed dmesg split the log: %v", names)
	}
	cmu.Lock()
	clock = clock.Add(time.Minute)
	cmu.Unlock()
	emitWait(t, h, p, bootLine)
	if names, _ := logFiles(t, dir); len(names) != 2 {
		t.Fatalf("a real boot later did not split the log: %v", names)
	}
}

// A log has no size limit and is never rotated.
func TestLogHasNoSizeLimit(t *testing.T) {
	dir := t.TempDir()
	h, p := histHub(t, dir)
	defer h.Close()
	line := strings.Repeat("x", 1022) + "\r\n"
	chunk := strings.Repeat(line, 1024) // 1 MiB
	for i := 0; i < 10; i++ {
		emitWait(t, h, p, chunk)
	}
	names, texts := logFiles(t, dir)
	if len(names) != 1 || len(texts[0]) < 10<<20 {
		t.Fatalf("files %v, size %d, want one file of 10 MiB or more", names, len(texts[0]))
	}
}

// Recording pauses when the disk is nearly full and says so.
func TestLowDiskPausesRecording(t *testing.T) {
	old := MinFree
	MinFree = 1 << 62
	defer func() { MinFree = old }()
	dir := t.TempDir()
	h, p := histHub(t, dir)
	defer h.Close()
	emitWait(t, h, p, bootLine)
	if names, _ := logFiles(t, dir); len(names) != 0 {
		t.Fatalf("recorded with no free space allowed: %v", names)
	}
	if st := h.LogState(); !strings.HasPrefix(st, "history paused: disk space low") {
		t.Fatalf("state %q", st)
	}
}

// Only names the hub makes are served.
func TestSessionFileRejectsOtherNames(t *testing.T) {
	dir := t.TempDir()
	h, p := histHub(t, dir)
	defer h.Close()
	emitWait(t, h, p, "x\r\n")
	if _, ok := h.SessionFile(""); !ok {
		t.Fatal("newest log not found")
	}
	for _, n := range []string{"../hub.go", "/etc/passwd", "serial-1.log", "serial-20260101-000000.log/..", "x"} {
		if _, ok := h.SessionFile(n); ok {
			t.Fatalf("accepted %q", n)
		}
	}
	if s := h.Sessions(); len(s) != 1 || !s[0].Current {
		t.Fatalf("sessions %+v", s)
	}
}

// linePort is a fake port that also reports control lines.
type linePort struct {
	*fakePort
	lmu sync.Mutex
	l   Lines
}

func (p *linePort) Lines() (Lines, error) { p.lmu.Lock(); defer p.lmu.Unlock(); return p.l, nil }
func (p *linePort) set(l Lines)           { p.lmu.Lock(); p.l = l; p.lmu.Unlock() }

// Control line changes are written to the event journal, with the state at
// port open first, and they never start or end a log.
func TestLineChangesGoToEventJournal(t *testing.T) {
	old := linePoll
	linePoll = 2 * time.Millisecond
	defer func() { linePoll = old }()
	dir := t.TempDir()
	lp := &linePort{fakePort: newFakePort(), l: Lines{CTS: true, DSR: true, DCD: true}}
	h := newTestHub("/dev/fake0", func(string, int) (Port, error) { return lp, nil })
	if err := h.EnableHistory(dir, Marks{}); err != nil {
		t.Fatal(err)
	}
	h.Hold()
	defer h.Close()
	journal := func() string { b, _ := os.ReadFile(filepath.Join(dir, eventsName)); return string(b) }
	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(journal(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("journal %q, want %q", journal(), want)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	waitFor("control lines at port open: CTS on, DSR on, DCD on, RI off\n")
	lp.set(Lines{})
	waitFor("control lines changed: CTS off, DSR off, DCD off, RI off\n")
	if got := h.LinesState(); got != "control lines: CTS off, DSR off, DCD off, RI off" {
		t.Fatalf("state %q", got)
	}
	if names, _ := logFiles(t, dir); len(names) != 0 {
		t.Fatalf("a line change made a log: %v", names)
	}
}

// The journal also records which log started and ended, and why.
func TestJournalRecordsLogStartAndEnd(t *testing.T) {
	dir := t.TempDir()
	h, p := histHub(t, dir)
	defer h.Close()
	emitWait(t, h, p, bootLine+downLine)
	b, _ := os.ReadFile(filepath.Join(dir, eventsName))
	names, _ := logFiles(t, dir)
	if len(names) != 1 || !strings.Contains(string(b), "log started "+names[0]+": first output\n") || !strings.Contains(string(b), "log ended "+names[0]+": end mark matched\n") {
		t.Fatalf("journal %q, logs %v", b, names)
	}
}
