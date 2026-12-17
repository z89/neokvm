package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	kp "neokvm/internal/keysproto"
	"neokvm/internal/keysproto/fakeboard"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type result struct {
	code     int
	out, err string
	opened   bool
}

func runWith(t *testing.T, b *fakeboard.Board, f fakeboard.Faults, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	opened := false
	code := run(context.Background(), args, &out, &errb, func(string) (io.ReadWriteCloser, error) {
		opened = true
		return fakeboard.NewConn(b, f), nil
	})
	return result{code, out.String(), errb.String(), opened}
}

func finalLine(t *testing.T, r result) string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(r.out), "\n")
	last := lines[len(lines)-1]
	if !strings.HasPrefix(last, "final link=") {
		t.Fatalf("no final state line in %q", r.out)
	}
	return last
}

func TestBlockedTestPasses(t *testing.T) {
	b := fakeboard.New(fakeboard.Config{})
	r := runWith(t, b, fakeboard.Faults{}, "blocked-test")
	if r.code != 0 {
		t.Fatalf("exit %d\n%s%s", r.code, r.out, r.err)
	}
	pass := 0
	for _, l := range strings.Split(r.out, "\n") {
		if strings.HasPrefix(l, "PASS ") {
			pass++
		}
	}
	if pass != len(kp.BlockedCases()) || strings.Contains(r.out, "FAIL") {
		t.Fatalf("%d PASS lines, want %d\n%s", pass, len(kp.BlockedCases()), r.out)
	}
	for _, name := range []string{"rctrl+ralt+kp-delete", "ralt+printscreen", "power", "consumer 0x34 Sleep Mode"} {
		if !strings.Contains(r.out, "PASS "+name+"\n") {
			t.Errorf("no PASS line for %s", name)
		}
	}
	finalLine(t, r)
	if s := b.Snapshot(); !s.Released() {
		t.Fatalf("board not released: %+v", s)
	}
	var log []fakeboard.Received
	for _, x := range b.Received() {
		if !x.Duplicate {
			log = append(log, x)
		}
	}
	// HELLO, the cases, release-all, then the release-all of Close.
	if len(log) != 1+len(kp.BlockedCases())+6 {
		t.Fatalf("%d requests", len(log))
	}
	rel := log[1+len(kp.BlockedCases()):]
	if rel[0].Type != kp.TypeKeyboard || rel[1].Type != kp.TypeMouseButtons || rel[2].Type != kp.TypeConsumer {
		t.Fatalf("release-all %v", rel[:3])
	}
}

// okConn is a broken board that answers OK to everything.
type okConn struct {
	mu     sync.Mutex
	cond   *sync.Cond
	sp     kp.Splitter
	buf    []byte
	closed bool
}

func newOKConn() *okConn {
	c := &okConn{}
	c.cond = sync.NewCond(&c.mu)
	return c
}

func (c *okConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, enc := range c.sp.Write(p) {
		f, err := kp.Decode(enc)
		if err != nil {
			continue
		}
		r := kp.Reply{Seq: f.Seq, Flags: kp.FlagConfigured, HasVersion: f.Type == kp.TypeHello, Version: kp.Version{Protocol: 1}}
		w, _ := r.Frame().Encode()
		c.buf = append(c.buf, w...)
	}
	c.cond.Broadcast()
	return len(p), nil
}

func (c *okConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.buf) == 0 && !c.closed {
		c.cond.Wait()
	}
	if len(c.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

func (c *okConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.cond.Broadcast()
	c.mu.Unlock()
	return nil
}

func TestBlockedTestFailsOnBrokenBoard(t *testing.T) {
	var out, errb bytes.Buffer
	code := run(context.Background(), []string{"blocked-test"}, &out, &errb, func(string) (io.ReadWriteCloser, error) {
		return newOKConn(), nil
	})
	if code == 0 {
		t.Fatal("exit 0 against a board that blocks nothing")
	}
	if n := strings.Count(out.String(), "FAIL "); n != len(kp.BlockedCases()) {
		t.Fatalf("%d FAIL lines\n%s", n, out.String())
	}
	if strings.Contains(out.String(), "PASS") {
		t.Fatal("PASS against a board that blocks nothing")
	}
}

func TestRefusals(t *testing.T) {
	for _, args := range [][]string{
		{"key", "ctrl+alt+delete"},
		{"key", "rctrl+ralt+kpdot"},
		{"key", "a", "alt+printscreen"},
		{"key", "power"},
		{"hold", "--for", "1s", "lalt+sysrq+b"},
		{"media", "0x30"},
		{"media", "0x34"},
		{"guarded", "ctrl-alt-del"},
		{"guarded", "sysrq", "--arg", "b"},
		{"guarded", "sysrq", "--confirm"},
		{"wheel", "200"},
		{"moveto", "1.5", "0"},
		{"type", "é"},
		{"bogus"},
	} {
		b := fakeboard.New(fakeboard.Config{})
		r := runWith(t, b, fakeboard.Faults{}, args...)
		if r.code != 2 || r.opened {
			t.Errorf("%v: exit %d, opened %v", args, r.code, r.opened)
		}
	}
}

func reportsOf(b *fakeboard.Board, k fakeboard.Kind) [][]byte {
	var out [][]byte
	for _, r := range b.Reports() {
		if r.Kind == k {
			out = append(out, r.Data)
		}
	}
	return out
}

func TestTypeAndKey(t *testing.T) {
	b := fakeboard.New(fakeboard.Config{})
	r := runWith(t, b, fakeboard.Faults{}, "type", "Hi!")
	if r.code != 0 {
		t.Fatalf("exit %d %s", r.code, r.err)
	}
	kbd := reportsOf(b, fakeboard.KindKeyboard)
	sh := kp.ModLeftShift
	want := [][]byte{
		{sh, 0, 0, 0, 0, 0, 0, 0}, {sh, 0, 0x0B, 0, 0, 0, 0, 0}, {sh, 0, 0, 0, 0, 0, 0, 0},
		make([]byte, 8), {0, 0, 0x0C, 0, 0, 0, 0, 0}, make([]byte, 8),
		{sh, 0, 0, 0, 0, 0, 0, 0}, {sh, 0, 0x1E, 0, 0, 0, 0, 0}, {sh, 0, 0, 0, 0, 0, 0, 0},
		make([]byte, 8),
	}
	if len(kbd) != len(want) {
		t.Fatalf("keyboard reports % x", kbd)
	}
	for i := range want {
		if !bytes.Equal(kbd[i], want[i]) {
			t.Fatalf("keyboard reports % x", kbd)
		}
	}
	b = fakeboard.New(fakeboard.Config{})
	r = runWith(t, b, fakeboard.Faults{}, "key", "--hold", "150ms", "ctrl+alt+f2")
	if r.code != 0 {
		t.Fatalf("exit %d %s", r.code, r.err)
	}
	kbd = reportsOf(b, fakeboard.KindKeyboard)
	wantKey := [][]byte{
		{0x01, 0, 0, 0, 0, 0, 0, 0}, {0x05, 0, 0, 0, 0, 0, 0, 0}, {0x05, 0, 0x3B, 0, 0, 0, 0, 0},
		{0x05, 0, 0, 0, 0, 0, 0, 0}, {0x01, 0, 0, 0, 0, 0, 0, 0}, make([]byte, 8),
	}
	if len(kbd) != len(wantKey) {
		t.Fatalf("ctrl+alt+f2 % x", kbd)
	}
	for i := range wantKey {
		if !bytes.Equal(kbd[i], wantKey[i]) {
			t.Fatalf("ctrl+alt+f2 % x", kbd)
		}
	}
	if r2 := runWith(t, fakeboard.New(fakeboard.Config{}), fakeboard.Faults{}, "type", "--key-delay", "6s", "a"); r2.code != 2 {
		t.Fatalf("--key-delay 6s: exit %d %s", r2.code, r2.err)
	}
	if r2 := runWith(t, fakeboard.New(fakeboard.Config{}), fakeboard.Faults{}, "key", "alt+printscreen+b"); r2.code != 2 {
		t.Fatalf("alt+printscreen+b: exit %d %s", r2.code, r2.err)
	}
	if !strings.Contains(finalLine(t, r), "status=OK") {
		t.Fatal(r.out)
	}
}

func TestMouse(t *testing.T) {
	b := fakeboard.New(fakeboard.Config{})
	if r := runWith(t, b, fakeboard.Faults{}, "move", "-10", "5"); r.code != 0 {
		t.Fatalf("move exit %d %s", r.code, r.err)
	}
	if rel := reportsOf(b, fakeboard.KindRelMouse); !bytes.Equal(rel[0], []byte{0, 0xF6, 5, 0, 0}) {
		t.Fatalf("move % x", rel)
	}
	if r := runWith(t, b, fakeboard.Faults{}, "moveto", "0.5", "0.25"); r.code != 0 {
		t.Fatalf("moveto exit %d %s", r.code, r.err)
	}
	if s := b.Snapshot(); s.X != 16384 || s.Y != 8192 || s.Mode != kp.ModeAbsolute {
		t.Fatalf("moveto %+v", s)
	}
	for _, args := range [][]string{{"click", "right"}, {"wheel", "-3", "1"}, {"mouse-mode", "abs"}, {"media", "mute"}, {"status"}, {"reconnect"}} {
		if r := runWith(t, b, fakeboard.Faults{}, args...); r.code != 0 {
			t.Fatalf("%v exit %d %s", args, r.code, r.err)
		}
	}
}

func TestGuardedAndLayout(t *testing.T) {
	b := fakeboard.New(fakeboard.Config{})
	r := runWith(t, b, fakeboard.Faults{}, "guarded", "ctrl-alt-del", "--confirm")
	if r.code != 0 {
		t.Fatalf("exit %d %s %s", r.code, r.out, r.err)
	}
	kbd := reportsOf(b, fakeboard.KindKeyboard)
	if !bytes.Equal(kbd[0], []byte{0x05, 0, 0x4C, 0, 0, 0, 0, 0}) {
		t.Fatalf("guarded % x", kbd)
	}
	r = runWith(t, b, fakeboard.Faults{}, "guarded", "sysrq", "--arg", "b", "--confirm")
	if r.code != 0 {
		t.Fatalf("sysrq exit %d %s", r.code, r.err)
	}
	r = runWith(t, b, fakeboard.Faults{}, "layout", "simple")
	if r.code != 0 {
		t.Fatalf("layout exit %d %s", r.code, r.err)
	}
	if !strings.Contains(finalLine(t, r), "SIMPLE") {
		t.Fatal(r.out)
	}
	// In the simple layout the power key is UNSUPPORTED: non-zero exit.
	time.Sleep(fakeboard.DetachTime)
	r = runWith(t, b, fakeboard.Faults{}, "guarded", "power", "--confirm")
	if r.code != 1 || !strings.Contains(r.err, "UNSUPPORTED") {
		t.Fatalf("power in simple layout: exit %d %s", r.code, r.err)
	}
}

func TestNonOKExits(t *testing.T) {
	b := fakeboard.New(fakeboard.Config{Unconfigured: true})
	r := runWith(t, b, fakeboard.Faults{}, "key", "a")
	if r.code != 1 || !strings.Contains(r.err, "NOT_READY") {
		t.Fatalf("exit %d %s", r.code, r.err)
	}
	finalLine(t, r)
	dead := fakeboard.Faults{Request: func(int, []byte) fakeboard.Fault { return fakeboard.Fault{Drop: true} }}
	r = runWith(t, fakeboard.New(fakeboard.Config{}), dead, "status")
	if r.code != 1 || !strings.Contains(r.err, "link fault") || !strings.Contains(finalLine(t, r), "link=down") {
		t.Fatalf("dead link: exit %d %s %s", r.code, r.out, r.err)
	}
}

func TestHoldAbandon(t *testing.T) {
	clk := &clock{t: time.Unix(1000, 0)}
	b := fakeboard.New(fakeboard.Config{Now: clk.Now})
	r := runWith(t, b, fakeboard.Faults{}, "hold", "--for", "250ms", "--abandon", "shift+a")
	if r.code != 0 {
		t.Fatalf("exit %d %s", r.code, r.err)
	}
	if s := b.Snapshot(); s.Mods != kp.ModLeftShift || s.Keys[0] != 0x04 {
		t.Fatalf("not held after abandon: %+v", s)
	}
	pings := 0
	for _, x := range b.Received() {
		if x.Type == kp.TypePing {
			pings++
		}
	}
	if pings < 1 {
		t.Fatal("no heartbeat while holding")
	}
	clk.Add(fakeboard.SilenceTimeout)
	if s := b.Snapshot(); !s.Released() || !s.Flags.TimedOut() {
		t.Fatalf("silence rule did not release: %+v", s)
	}

	b = fakeboard.New(fakeboard.Config{})
	r = runWith(t, b, fakeboard.Faults{}, "hold", "--for", "50ms", "ctrl+c")
	if r.code != 0 || !b.Snapshot().Released() {
		t.Fatalf("hold without abandon: exit %d", r.code)
	}
}

func TestWatch(t *testing.T) {
	b := fakeboard.New(fakeboard.Config{})
	go func() {
		time.Sleep(120 * time.Millisecond)
		b.SetLEDs(kp.LEDCapsLock)
	}()
	r := runWith(t, b, fakeboard.Faults{}, "watch", "--for", "400ms")
	if r.code != 0 {
		t.Fatalf("exit %d %s", r.code, r.err)
	}
	if !strings.Contains(r.out, "leds=CAPS") {
		t.Fatalf("no lock light change in\n%s", r.out)
	}
}

func TestSplitArgs(t *testing.T) {
	var out bytes.Buffer
	_, _, err := prepare("move", []string{"-10", "-5"}, &out)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = prepare("guarded", []string{"power", "--confirm"}, &out)
	if err != nil {
		t.Fatal(err)
	}
	var ue usageError
	if _, _, err = prepare("guarded", []string{"power"}, &out); !errors.As(err, &ue) {
		t.Fatalf("guarded without --confirm: %v", err)
	}
}

func TestTCPFlag(t *testing.T) {
	for _, args := range [][]string{
		{"--tcp", "127.0.0.1:7000", "--port", "/dev/serial0", "status"},
		{"--port", "fake", "--tcp", "127.0.0.1:7000", "status"},
		{"--tcp", "127.0.0.1", "status"},
		{"--tcp", ":7000", "status"},
		{"--tcp", "127.0.0.1:0", "status"},
		{"--tcp", "127.0.0.1:70000", "status"},
		{"--port", "tcp:127.0.0.1:7000", "status"},
	} {
		r := runWith(t, fakeboard.New(fakeboard.Config{}), fakeboard.Faults{}, args...)
		if r.code != 2 || r.opened {
			t.Errorf("%v: exit %d, opened %v", args, r.code, r.opened)
		}
	}

	var out, errb bytes.Buffer
	var target string
	code := run(context.Background(), []string{"--tcp", "bridge.example:7000", "status"}, &out, &errb,
		func(p string) (io.ReadWriteCloser, error) {
			target = p
			return fakeboard.NewConn(fakeboard.New(fakeboard.Config{}), fakeboard.Faults{}), nil
		})
	if code != 0 || target != "tcp:bridge.example:7000" {
		t.Fatalf("exit %d, opener got %q, stderr %q", code, target, errb.String())
	}
}

// TestTCPEndToEnd runs keysctl with the real opener against a local
// listener that joins the connection to a model of the board, the way
// keysbridge joins it to the serial port.
func TestTCPEndToEnd(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	b := fakeboard.New(fakeboard.Config{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		fc := fakeboard.NewConn(b, fakeboard.Faults{})
		go func() { io.Copy(conn, fc); conn.Close() }()
		io.Copy(fc, conn)
		fc.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--tcp", ln.Addr().String(), "key", "a"}, &out, &errb, openPort)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if len(reportsOf(b, fakeboard.KindKeyboard)) == 0 {
		t.Fatal("no keyboard report reached the board")
	}
}
