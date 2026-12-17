package keysweb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	kp "neokvm/internal/keysproto"
	"neokvm/internal/keysproto/fakeboard"
)

// logBuf collects the hub log so a test can check what was logged.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.b, format+"\n", args...)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type rig struct {
	t     *testing.T
	board *fakeboard.Board
	hub   *Hub
	srv   *httptest.Server
	log   *logBuf

	mu       sync.Mutex
	conns    []*fakeboard.Conn
	dials    int
	failNext int // dials to refuse
}

func newRig(t *testing.T, bc fakeboard.Config, mod func(*Config)) *rig {
	t.Helper()
	return newRigFail(t, bc, 0, mod)
}

// newRigFail refuses the first fail dials.
func newRigFail(t *testing.T, bc fakeboard.Config, fail int, mod func(*Config)) *rig {
	t.Helper()
	r := &rig{t: t, board: fakeboard.New(bc), log: &logBuf{}, failNext: fail}
	cfg := Config{
		Addr:    "bridge.test:7000",
		Retry:   50 * time.Millisecond,
		Silence: 300 * time.Millisecond,
		Poll:    20 * time.Millisecond,
		Logf:    r.log.logf,
		Dial: func(ctx context.Context) (io.ReadWriteCloser, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.dials++
			if r.failNext > 0 {
				r.failNext--
				return nil, errors.New("connection refused")
			}
			c := fakeboard.NewConn(r.board, fakeboard.Faults{})
			r.conns = append(r.conns, c)
			return c, nil
		},
	}
	if mod != nil {
		mod(&cfg)
	}
	r.hub = New(cfg)
	r.srv = httptest.NewServer(r.hub)
	t.Cleanup(func() {
		r.hub.Close()
		r.srv.Close()
	})
	return r
}

type wsPage struct {
	// hbMsg, when set, is what heartbeat sends in place of a plain hb.
	hbMsg atomic.Value
	t     *testing.T
	c     *websocket.Conn
	in    chan map[string]any
}

func (r *rig) page() *wsPage {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(r.srv.URL, "http")+"/keys/ws", nil)
	if err != nil {
		r.t.Fatal(err)
	}
	p := &wsPage{t: r.t, c: c, in: make(chan map[string]any, 4096)}
	go func() {
		defer close(p.in)
		for {
			_, data, err := c.Read(context.Background())
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				p.in <- m
			}
		}
	}()
	r.t.Cleanup(func() { c.CloseNow() })
	return p
}

func (p *wsPage) send(v any) {
	p.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := p.c.Write(context.Background(), websocket.MessageText, b); err != nil {
		p.t.Fatal(err)
	}
}

// waitFor reads messages until match accepts one.
func (p *wsPage) waitFor(what string, d time.Duration, match func(map[string]any) bool) map[string]any {
	p.t.Helper()
	deadline := time.After(d)
	for {
		select {
		case m, ok := <-p.in:
			if !ok {
				p.t.Fatalf("connection closed waiting for %s", what)
			}
			if match(m) {
				return m
			}
		case <-deadline:
			p.t.Fatalf("no %s within %s", what, d)
		}
	}
}

func (p *wsPage) state(what string, match func(map[string]any) bool) map[string]any {
	p.t.Helper()
	return p.waitFor(what, 2*time.Second, func(m map[string]any) bool { return m["t"] == "state" && match(m) })
}

func (p *wsPage) reply(forT string) map[string]any {
	p.t.Helper()
	return p.waitFor("reply to "+forT, 3*time.Second, func(m map[string]any) bool {
		return (m["t"] == "ok" || m["t"] == "err") && m["for"] == forT
	})
}

func (p *wsPage) wantErr(forT, code string) map[string]any {
	p.t.Helper()
	m := p.reply(forT)
	if m["t"] != "err" || m["code"] != code {
		p.t.Fatalf("reply to %s: %v, want err %s", forT, m, code)
	}
	return m
}

func (p *wsPage) wantOK(forT string) map[string]any {
	p.t.Helper()
	m := p.reply(forT)
	if m["t"] != "ok" {
		p.t.Fatalf("reply to %s: %v, want ok", forT, m)
	}
	return m
}

// silent fails when a message for forT arrives within d.
func (p *wsPage) silent(forT string, d time.Duration) {
	p.t.Helper()
	deadline := time.After(d)
	for {
		select {
		case m, ok := <-p.in:
			if !ok {
				return
			}
			if m["for"] == forT {
				p.t.Fatalf("unexpected reply %v", m)
			}
		case <-deadline:
			return
		}
	}
}

// heartbeat sends hb every 100ms until the test ends, as a page with
// control does.
func (p *wsPage) heartbeat() {
	ctx, cancel := context.WithCancel(context.Background())
	p.t.Cleanup(cancel)
	go func() {
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				msg, _ := p.hbMsg.Load().(string)
				if msg == "" {
					msg = `{"t":"hb"}`
				}
				if p.c.Write(ctx, websocket.MessageText, []byte(msg)) != nil {
					return
				}
			}
		}
	}()
}

func isTrue(m map[string]any, k string) bool { return m[k] == true }

func (p *wsPage) linked() {
	p.t.Helper()
	p.state("link up", func(m map[string]any) bool { return isTrue(m, "link") && isTrue(m, "bridge") })
}

// take asks for control until it is given. A take within 200ms of the last
// change of control is answered BUSY, so it tries again.
func (p *wsPage) take() {
	p.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		p.send(map[string]any{"t": "take"})
		m := p.waitFor("control", 2*time.Second, func(m map[string]any) bool {
			return (m["t"] == "state" && isTrue(m, "control")) || (m["t"] == "err" && m["for"] == "take")
		})
		if m["t"] == "state" {
			return
		}
		if m["code"] != CodeBusy || time.Now().After(deadline) {
			p.t.Fatalf("take: %v", m)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func eventually(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %s", what, d)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// received returns the requests of one type the board handled.
func (r *rig) received(typ kp.Type) []fakeboard.Received {
	var out []fakeboard.Received
	for _, rc := range r.board.Received() {
		if rc.Type == typ {
			out = append(out, rc)
		}
	}
	return out
}

func TestTakeAndTakeover(t *testing.T) {
	r := newRig(t, fakeboard.Config{}, nil)
	a := r.page()
	a.linked()
	b := r.page()
	b.linked()
	a.state("one other page", func(m map[string]any) bool { return m["others"] == 1.0 })

	a.take()

	b.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{0x04}})
	b.wantErr("kbd", CodeNoControl)

	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{0x05}})
	eventually(t, "key down from a", time.Second, func() bool { return r.board.Snapshot().Keys[0] == 0x05 })

	b.take()
	m := a.state("taken", func(m map[string]any) bool { return !isTrue(m, "control") })
	if m["reason"] != ReasonTaken {
		t.Fatalf("reason %v, want taken", m["reason"])
	}
	eventually(t, "release after takeover", time.Second, func() bool { return r.board.Snapshot().Released() })

	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{0x06}})
	a.wantErr("kbd", CodeNoControl)
	for _, rc := range r.received(kp.TypeKeyboard) {
		if rc.Payload[1] == 0x04 || rc.Payload[1] == 0x06 {
			t.Fatalf("key from a page without control reached the board")
		}
	}

	b.send(map[string]any{"t": "drop"})
	m = b.state("dropped", func(m map[string]any) bool { return !isTrue(m, "control") })
	if m["reason"] != ReasonDrop {
		t.Fatalf("reason %v, want drop", m["reason"])
	}
}

func TestSilenceRule(t *testing.T) {
	r := newRig(t, fakeboard.Config{}, nil)
	a := r.page()
	a.linked()
	a.take()
	a.send(map[string]any{"t": "kbd", "mods": 2, "keys": []int{0x04}})
	a.send(map[string]any{"t": "btn", "b": 1})
	eventually(t, "held", time.Second, func() bool {
		s := r.board.Snapshot()
		return s.Keys[0] == 0x04 && s.Buttons == 1
	})

	// Heartbeats keep control well past the silence time.
	for range 8 {
		time.Sleep(100 * time.Millisecond)
		a.send(map[string]any{"t": "hb"})
	}
	r.hub.mu.Lock()
	held := r.hub.controller != nil
	r.hub.mu.Unlock()
	if !held {
		t.Fatal("control lost while heartbeats arrived")
	}

	start := time.Now()
	m := a.state("silent", func(m map[string]any) bool { return !isTrue(m, "control") })
	if m["reason"] != ReasonSilent {
		t.Fatalf("reason %v, want silent", m["reason"])
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("silence noticed after %s", el)
	}
	eventually(t, "released", time.Second, func() bool { return r.board.Snapshot().Released() })
}

func TestBlockedNotSent(t *testing.T) {
	r := newRig(t, fakeboard.Config{}, nil)
	a := r.page()
	a.linked()
	a.take()
	before := len(r.received(kp.TypeKeyboard))
	a.send(map[string]any{"t": "kbd", "mods": int(kp.ModLeftCtrl | kp.ModLeftAlt), "keys": []int{int(kp.UsageDelete)}})
	a.wantErr("kbd", CodeBlocked)
	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{int(kp.UsagePower)}})
	a.wantErr("kbd", CodeBlocked)
	a.send(map[string]any{"t": "consumer", "u": 0x30})
	a.wantErr("consumer", CodeBlocked)
	// Off the allow list: Keyboard Clear 0x9C and Keypad Clear 0xD8 act as
	// Delete on some systems, so with Control and Alt they would be
	// Control + Alt + Delete without the word. Modifier usages 0xE0 to 0xE7
	// belong in mods; the allow list refuses them as BLOCKED before the
	// board could answer BAD_ARG.
	for _, k := range []int{0x9C, 0xD8, 0xE0, 0xE7} {
		a.send(map[string]any{"t": "kbd", "mods": int(kp.ModLeftCtrl | kp.ModLeftAlt), "keys": []int{k}})
		if m := a.wantErr("kbd", CodeBlocked); m["msg"] != "That key is not on the allowed list." {
			t.Fatalf("usage 0x%02X: %v", k, m)
		}
	}
	for _, u := range []int{0xB8, 0x19C} {
		a.send(map[string]any{"t": "consumer", "u": u})
		if m := a.wantErr("consumer", CodeBlocked); m["msg"] != "That media key is not on the allowed list." {
			t.Fatalf("consumer 0x%X: %v", u, m)
		}
	}
	a.send(map[string]any{"t": "consumer", "u": 0xCD})
	a.send(map[string]any{"t": "consumer", "u": 0})
	eventually(t, "play or pause sent", time.Second, func() bool { return len(r.received(kp.TypeConsumer)) >= 2 })
	// A ping round trip later nothing blocked has arrived.
	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{}})
	eventually(t, "release sent", time.Second, func() bool { return len(r.received(kp.TypeKeyboard)) > before })
	for _, rc := range r.received(kp.TypeKeyboard) {
		if _, ok := kp.AllowedKeyboardKeys(rc.Payload[1:]); kp.IsBlockedKeyboard(rc.Payload[0], rc.Payload[1:]) || !ok {
			t.Fatal("a blocked or unlisted keyboard state reached the board")
		}
	}
	for _, rc := range r.received(kp.TypeConsumer) {
		if u := uint16(rc.Payload[0]) | uint16(rc.Payload[1])<<8; u != 0xCD && u != 0 {
			t.Fatalf("media key 0x%X reached the board", u)
		}
	}
}

func TestGuardedWord(t *testing.T) {
	r := newRig(t, fakeboard.Config{}, nil)
	a := r.page()
	a.linked()

	a.send(map[string]any{"t": "guarded", "action": 1, "arg": 0, "word": "RESTART"})
	a.wantErr("guarded", CodeNoControl)

	a.take()
	for _, w := range []string{"restart", "RESTART ", "POWER", ""} {
		a.send(map[string]any{"t": "guarded", "action": 1, "arg": 0, "word": w})
		a.wantErr("guarded", CodeConfirm)
	}
	a.send(map[string]any{"t": "guarded", "action": 6, "arg": 0x01, "word": "SYSRQ"})
	a.wantErr("guarded", CodeBadArg)
	if n := len(r.received(kp.TypeGuarded)); n != 0 {
		t.Fatalf("%d GUARDED sent with a wrong word or arg", n)
	}

	a.send(map[string]any{"t": "guarded", "action": 1, "arg": 0, "word": "RESTART"})
	a.wantOK("guarded")
	g := r.received(kp.TypeGuarded)
	if len(g) != 1 || g[0].Payload[0] != byte(kp.ActionCtrlAltDel) || g[0].Status != kp.StatusOK {
		t.Fatalf("GUARDED on the board: %+v", g)
	}
	if !strings.Contains(r.log.String(), "guarded action ctrl-alt-del") {
		t.Fatalf("guarded action not logged:\n%s", r.log)
	}
	if strings.Contains(r.log.String(), "RESTART") {
		t.Fatal("the word was logged")
	}
}

func TestTextJob(t *testing.T) {
	r := newRig(t, fakeboard.Config{}, nil)
	a := r.page()
	a.linked()
	a.take()
	r.board.TakeReports()

	text := "Hello, World! 42"
	a.send(map[string]any{"t": "text", "s": text})
	m := a.wantOK("text")
	if m["n"] != float64(len(text)) {
		t.Fatalf("n %v, want %d", m["n"], len(text))
	}
	strokes, _ := kp.TextStrokes(kp.TextMaps["us"], text)
	want := kp.TextStates(strokes)
	var got []kp.KeyState
	for _, rep := range r.board.TakeReports() {
		if rep.Kind == fakeboard.KindKeyboard {
			var s kp.KeyState
			s.Mods = rep.Data[0]
			copy(s.Keys[:], rep.Data[2:])
			got = append(got, s)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("%d keyboard reports, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("report %d is %+v, want %+v", i, got[i], want[i])
		}
	}
	if strings.Contains(r.log.String(), "Hello") {
		t.Fatal("text was logged")
	}

	// Carriage returns become one Enter: "a\r\nb" and "a\rb" are three
	// characters each.
	for _, s := range []string{"a\r\nb", "a\rb"} {
		r.board.TakeReports()
		a.send(map[string]any{"t": "text", "s": s})
		if m := a.wantOK("text"); m["n"] != 3.0 {
			t.Fatalf("%q: n %v, want 3", s, m["n"])
		}
		enters := 0
		for _, rep := range r.board.TakeReports() {
			if rep.Kind == fakeboard.KindKeyboard && rep.Data[2] == 0x28 {
				enters++
			}
		}
		if enters != 1 {
			t.Fatalf("%q: %d Enter presses, want 1", s, enters)
		}
	}
	a.send(map[string]any{"t": "text", "s": "x\r\n\u00e9"})
	if m := a.wantErr("text", CodeChar); m["at"] != 2.0 {
		t.Fatalf("at %v after normalising, want 2", m["at"])
	}

	a.send(map[string]any{"t": "text", "s": "naïve"})
	m = a.wantErr("text", CodeChar)
	if m["at"] != 2.0 {
		t.Fatalf("at %v, want 2", m["at"])
	}
}

func TestTextJobStops(t *testing.T) {
	r := newRig(t, fakeboard.Config{}, nil)
	a := r.page()
	a.linked()
	a.heartbeat()
	a.take()

	long := strings.Repeat("Ab", 200)
	a.send(map[string]any{"t": "text", "s": long, "slow": true})
	eventually(t, "typing started", time.Second, func() bool { return len(r.received(kp.TypeKeyboard)) > 3 })
	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{4}})
	a.wantErr("kbd", CodeBusy)
	a.send(map[string]any{"t": "text", "s": "x"})
	a.wantErr("text", CodeBusy)
	a.send(map[string]any{"t": "release"})
	a.wantErr("text", CodeStopped)
	eventually(t, "released", time.Second, func() bool { return r.board.Snapshot().Released() })
	n := len(r.received(kp.TypeKeyboard))
	time.Sleep(100 * time.Millisecond)
	if len(r.received(kp.TypeKeyboard)) != n {
		t.Fatal("typing went on after release")
	}

	// Input works again, and the end of control stops a job too.
	a.send(map[string]any{"t": "text", "s": long, "slow": true})
	eventually(t, "typing started again", time.Second, func() bool { return len(r.received(kp.TypeKeyboard)) > n+3 })
	b := r.page()
	b.take()
	a.wantErr("text", CodeStopped)
	eventually(t, "released after takeover", time.Second, func() bool { return r.board.Snapshot().Released() })
}

func TestNoControl(t *testing.T) {
	r := newRig(t, fakeboard.Config{}, nil)
	a := r.page()
	a.linked()
	for _, m := range []map[string]any{
		{"t": "kbd", "mods": 0, "keys": []int{}},
		{"t": "btn", "b": 1},
		{"t": "abs", "x": 1, "y": 1},
		{"t": "rel", "dx": 1, "dy": 1},
		{"t": "wheel", "v": 1, "h": 0},
		{"t": "consumer", "u": 0xE9},
		{"t": "mode", "m": 0},
		{"t": "release"},
		{"t": "text", "s": "a"},
		{"t": "layout", "l": 1},
		{"t": "reconnect"},
	} {
		a.send(m)
		a.wantErr(m["t"].(string), CodeNoControl)
	}
	for _, typ := range []kp.Type{kp.TypeKeyboard, kp.TypeMouseButtons, kp.TypeMouseAbs, kp.TypeMouseRel,
		kp.TypeWheel, kp.TypeConsumer, kp.TypeUSBLayout, kp.TypeUSBReconnect} {
		if n := len(r.received(typ)); n != 0 {
			t.Errorf("%d %s reached the board", n, typ)
		}
	}
}

func TestBadMessages(t *testing.T) {
	r := newRig(t, fakeboard.Config{}, nil)
	a := r.page()
	a.linked()
	a.take()
	for _, raw := range []string{
		`{"t":"nope"}`,
		`{"t":"kbd","keys":[]}`,
		`{"t":"kbd","mods":"1","keys":[]}`,
		`{"t":"kbd","mods":0,"keys":[1,2,3,4,5,6,7]}`,
		`{"t":"kbd","mods":256,"keys":[]}`,
		`{"t":"btn","b":32}`,
		`{"t":"btn","b":1.5}`,
		`{"t":"abs","x":32768,"y":0}`,
		`{"t":"rel","dx":-32769,"dy":0}`,
		`{"t":"wheel","v":-128,"h":0}`,
		`{"t":"mode","m":2}`,
		`{"t":"text","s":""}`,
		`{"t":"text","s":"a","slow":1}`,
		`{"t":"guarded","action":7,"arg":0,"word":"X"}`,
		`{"t":"layout","l":null}`,
	} {
		if err := a.c.Write(context.Background(), websocket.MessageText, []byte(raw)); err != nil {
			t.Fatal(err)
		}
		m := a.waitFor("err for "+raw, 2*time.Second, func(m map[string]any) bool { return m["t"] == "err" })
		if m["code"] != CodeBadMsg {
			t.Fatalf("%s: %v", raw, m)
		}
	}
	a.c.Write(context.Background(), websocket.MessageText, []byte(`not json`))
	a.waitFor("err", 2*time.Second, func(m map[string]any) bool { return m["code"] == CodeBadMsg })
	a.c.Write(context.Background(), websocket.MessageText, []byte(strings.Repeat("a", 5000)))
	a.waitFor("err", 2*time.Second, func(m map[string]any) bool { return m["code"] == CodeBadMsg })
	// The connection stays open and control is kept.
	a.send(map[string]any{"t": "mode", "m": 1})
	a.wantOK("mode")
}

func TestBoardErrorsAndNoLink(t *testing.T) {
	r := newRig(t, fakeboard.Config{Unconfigured: true, NoAutoConfigure: true}, nil)
	a := r.page()
	a.linked()
	a.take()
	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{4}})
	a.wantErr("kbd", CodeNotReady)
	a.send(map[string]any{"t": "reconnect"})
	a.wantOK("reconnect")

	r2 := newRig(t, fakeboard.Config{}, func(c *Config) {
		c.Dial = func(ctx context.Context) (io.ReadWriteCloser, error) { return nil, errors.New("refused") }
	})
	b := r2.page()
	b.state("bridge down", func(m map[string]any) bool { return !isTrue(m, "bridge") && !isTrue(m, "link") })
	b.take()
	b.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{4}})
	b.wantErr("kbd", CodeNoLink)
	if s, _ := r2.hub.Status(); s != StateBridgeDown {
		t.Fatalf("status %s", s)
	}
}

func TestModeAndLayout(t *testing.T) {
	r := newRig(t, fakeboard.Config{}, nil)
	a := r.page()
	a.linked()
	eventually(t, "absolute after link", time.Second, func() bool { return r.board.Snapshot().Mode == kp.ModeAbsolute })
	a.heartbeat()
	a.take()
	a.send(map[string]any{"t": "abs", "x": 100, "y": 200})
	eventually(t, "position", time.Second, func() bool { s := r.board.Snapshot(); return s.X == 100 && s.Y == 200 })

	a.send(map[string]any{"t": "layout", "l": 1})
	a.wantOK("layout")
	a.state("simple and relative", func(m map[string]any) bool {
		return isTrue(m, "simple") && m["mode"] == 0.0 && isTrue(m, "configured")
	})
	a.send(map[string]any{"t": "rel", "dx": 3, "dy": 4})
	a.silent("rel", 100*time.Millisecond)

	a.send(map[string]any{"t": "layout", "l": 0})
	a.wantOK("layout")
	// Back in the full layout the remembered absolute mode is set again
	// once the target has configured the board.
	eventually(t, "absolute again", 3*time.Second, func() bool { return r.board.Snapshot().Mode == kp.ModeAbsolute })
	a.state("full and absolute", func(m map[string]any) bool { return !isTrue(m, "simple") && m["mode"] == 1.0 })

	a.send(map[string]any{"t": "mode", "m": 0})
	a.wantOK("mode")
	if r.board.Snapshot().Mode != kp.ModeRelative {
		t.Fatal("mode 0 not applied")
	}
	if st, _ := r.hub.Status(); st != StateReady {
		t.Fatalf("status %s", st)
	}
}

func TestBridgeReconnect(t *testing.T) {
	r := newRigFail(t, fakeboard.Config{}, 2, nil)
	a := r.page()
	a.linked()
	r.mu.Lock()
	if r.dials != 3 {
		t.Errorf("%d dials, want 3", r.dials)
	}
	first := r.conns[0]
	r.mu.Unlock()
	eventually(t, "absolute", time.Second, func() bool { return r.board.Snapshot().Mode == kp.ModeAbsolute })
	a.take()
	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{4}})
	eventually(t, "key down", time.Second, func() bool { return r.board.Snapshot().Keys[0] == 4 })

	modes := len(r.received(kp.TypeMouseMode))
	hellos := len(r.received(kp.TypeHello))
	first.Close()
	m := a.state("link lost", func(m map[string]any) bool { return !isTrue(m, "control") })
	if m["reason"] != ReasonLink || isTrue(m, "bridge") || isTrue(m, "link") {
		t.Fatalf("state %v, want reason link with bridge and link down", m)
	}
	a.linked()
	r.mu.Lock()
	if len(r.conns) != 2 {
		t.Fatalf("%d connections, want 2", len(r.conns))
	}
	r.mu.Unlock()
	if len(r.received(kp.TypeHello)) <= hellos {
		t.Fatal("no HELLO on the new link")
	}
	// HELLO released the held key and set relative; the hub sets absolute again.
	eventually(t, "mode set again", time.Second, func() bool {
		return len(r.received(kp.TypeMouseMode)) > modes && r.board.Snapshot().Mode == kp.ModeAbsolute
	})
	if !r.board.Snapshot().Released() {
		t.Fatal("key still held after the new link")
	}
	a.take()
	a.send(map[string]any{"t": "abs", "x": 5, "y": 6})
	eventually(t, "position", time.Second, func() bool { s := r.board.Snapshot(); return s.X == 5 && s.Y == 6 })
	log := r.log.String()
	if !strings.Contains(log, "connection to keysbridge") || strings.Count(log, "connected to keysbridge") < 2 {
		t.Fatalf("log:\n%s", log)
	}
}

// fakePage is a page with no websocket, for tests of the queue.
func fakePage(h *Hub) *page {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextID++
	p := &page{id: h.nextID, out: make(chan []byte, outQueue)}
	p.ctx, p.cancel = context.WithCancel(h.ctx)
	h.pages[p] = struct{}{}
	return p
}

func TestMerging(t *testing.T) {
	// No goroutines run, so the queue keeps what was submitted.
	h := newHub(Config{Logf: func(string, ...any) {}})
	defer h.cancel()
	p := fakePage(h)
	h.take(p)
	send := func(s string) { h.handle(p, []byte(s)) }
	send(`{"t":"abs","x":1,"y":1}`)
	send(`{"t":"abs","x":2,"y":3}`)
	send(`{"t":"rel","dx":10,"dy":-5}`)
	send(`{"t":"rel","dx":7,"dy":1}`)
	send(`{"t":"rel","dx":32760,"dy":0}`) // the sum would leave int16
	send(`{"t":"wheel","v":1,"h":0}`)
	send(`{"t":"wheel","v":2,"h":-1}`)
	send(`{"t":"kbd","mods":0,"keys":[4]}`)
	send(`{"t":"wheel","v":1,"h":0}`)
	send(`{"t":"abs","x":9,"y":9}`)
	send(`{"t":"btn","b":1}`)
	send(`{"t":"abs","x":10,"y":10}`)
	send(`{"t":"abs","x":11,"y":12}`)

	h.mu.Lock()
	q := h.queue
	h.mu.Unlock()
	want := []string{"abs 2 3", "rel 17 -4", "rel 32760 0", "wheel 3 -1", "kbd", "wheel 1 0", "abs 9 9", "btn", "abs 11 12"}
	var got []string
	for _, o := range q {
		switch o.t {
		case "abs":
			got = append(got, fmt.Sprintf("abs %d %d", o.ax, o.ay))
		case "rel":
			got = append(got, fmt.Sprintf("rel %d %d", o.dx, o.dy))
		case "wheel":
			got = append(got, fmt.Sprintf("wheel %d %d", o.wv, o.wh))
		default:
			got = append(got, o.t)
		}
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("queue\n got %v\nwant %v", got, want)
	}

	// A takeover puts a release behind the old page's entries, and a new
	// controller's abs is not merged into the old page's abs.
	p2 := fakePage(h)
	h.mu.Lock()
	h.ctlChanged = time.Time{} // past the 200ms gap between changes
	h.mu.Unlock()
	h.take(p2)
	h.handle(p2, []byte(`{"t":"abs","x":1,"y":1}`))
	h.mu.Lock()
	q = h.queue
	h.mu.Unlock()
	if n := len(q); n != len(want)+2 || q[n-2].kind != opRelease || q[n-1].p != p2 {
		t.Fatalf("after takeover the queue ends %v %v", q[n-2].kind, q[n-1].t)
	}
}

func TestOriginRefused(t *testing.T) {
	r := newRig(t, fakeboard.Config{}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(r.srv.URL, "http") + "/keys/ws"
	_, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"http://elsewhere.example"}}})
	if err == nil {
		t.Fatal("cross origin upgrade accepted")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("response %v", resp)
	}
	c, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {r.srv.URL}}})
	if err != nil {
		t.Fatalf("same origin refused: %v", err)
	}
	c.CloseNow()
}

// guardedThenEnd makes the board answer BUSY to GUARDED (a key the target
// never collects keeps queued above 0), ends control with end, then lets
// the target collect so the board would accept GUARDED again. The request
// must never be accepted, and a request queued behind it is never sent.
func guardedThenEnd(t *testing.T, end func(r *rig, a *wsPage)) {
	r := newRig(t, fakeboard.Config{ManualCollect: true}, nil)
	a := r.page()
	a.linked()
	eventually(t, "absolute", time.Second, func() bool { return r.board.Snapshot().Mode == kp.ModeAbsolute })
	a.heartbeat()
	a.take()
	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{4}})
	eventually(t, "queued", time.Second, func() bool { return r.board.Queued() > 0 })
	a.send(map[string]any{"t": "guarded", "action": 1, "arg": 0, "word": "RESTART"})
	a.send(map[string]any{"t": "layout", "l": 1})
	eventually(t, "GUARDED answered BUSY", time.Second, func() bool {
		g := r.received(kp.TypeGuarded)
		return len(g) > 0 && g[len(g)-1].Status == kp.StatusBusy
	})
	end(r, a)
	a.wantErr("guarded", CodeStopped)
	a.wantErr("layout", CodeStopped)
	for i := 0; i < 200 && r.board.Queued() > 0; i++ {
		r.board.Collect()
		time.Sleep(2 * time.Millisecond)
	}
	if q := r.board.Queued(); q != 0 {
		t.Fatalf("queued %d after collecting", q)
	}
	time.Sleep(300 * time.Millisecond)
	for _, g := range r.received(kp.TypeGuarded) {
		if g.Status != kp.StatusBusy {
			t.Fatalf("GUARDED reached the board as %s after control ended", g.Status)
		}
	}
	if n := len(r.received(kp.TypeUSBLayout)); n != 0 {
		t.Fatalf("%d USB_LAYOUT sent after control ended", n)
	}
	if strings.Contains(r.log.String(), "guarded action ctrl-alt-del:") {
		t.Fatalf("a stopped action was logged as run:\n%s", r.log)
	}
}

func TestGuardedStopsOnDrop(t *testing.T) {
	guardedThenEnd(t, func(r *rig, a *wsPage) { a.send(map[string]any{"t": "drop"}) })
}

func TestGuardedStopsOnTakeover(t *testing.T) {
	guardedThenEnd(t, func(r *rig, a *wsPage) { r.page().take() })
}

func TestQueueBounded(t *testing.T) {
	h := newHub(Config{Logf: func(string, ...any) {}})
	defer h.cancel()
	p, p2 := fakePage(h), fakePage(h)
	allowTake := func() {
		h.mu.Lock()
		h.ctlChanged = time.Time{}
		h.mu.Unlock()
	}
	for i := range 5000 {
		allowTake()
		h.take(p)
		h.handle(p, []byte(`{"t":"release"}`))
		h.handle(p, []byte(`{"t":"drop"}`))
		allowTake()
		h.take(p2)
		allowTake()
		h.take(p) // takeover
		if i%2 == 0 {
			h.handle(p, []byte(`{"t":"release"}`))
		}
	}
	for range 5000 {
		h.handle(p, []byte(`{"t":"release"}`))
	}
	h.mu.Lock()
	n := len(h.queue)
	h.mu.Unlock()
	if n > 2 {
		t.Fatalf("%d entries queued after 5000 cycles", n)
	}
}

// OnStatus is called on bridge and link up and down, page count, control,
// mouse mode and layout changes. A nil hook is skipped.
func TestOnStatus(t *testing.T) {
	var n atomic.Int64
	r := newRig(t, fakeboard.Config{}, func(c *Config) { c.OnStatus = func() { n.Add(1) } })
	rose := func(what string, f func(), done func() bool) {
		t.Helper()
		before := n.Load()
		f()
		eventually(t, what, 3*time.Second, func() bool { return done() && n.Load() > before })
	}
	ready := func() bool { st, _ := r.hub.Status(); return st == StateReady }
	always := func() bool { return true }
	// The hub dials at once, so the count may already have risen.
	eventually(t, "bridge and link up", 3*time.Second, func() bool { return ready() && n.Load() > 0 })
	var a *wsPage
	rose("page joins", func() { a = r.page() }, always)
	a.linked()
	a.heartbeat()
	rose("control", a.take, always)
	rose("mouse mode", func() { a.send(map[string]any{"t": "mode", "m": 0}); a.wantOK("mode") }, always)
	rose("layout", func() { a.send(map[string]any{"t": "layout", "l": 1}); a.wantOK("layout") }, func() bool {
		_, d := r.hub.Status()
		return strings.Contains(d, "simple layout")
	})
	r.mu.Lock()
	first := r.conns[0]
	r.mu.Unlock()
	rose("bridge down", func() { first.Close() }, func() bool { return !ready() })

	nr := newRig(t, fakeboard.Config{}, nil)
	eventually(t, "nil hook ready", 3*time.Second, func() bool { st, _ := nr.hub.Status(); return st == StateReady })
}

func TestDelayFigures(t *testing.T) {
	r := newRig(t, fakeboard.Config{}, nil)
	p := r.page()
	p.linked()
	p.take()

	// A plain hb gets no answer and no stats.
	p.heartbeat()
	p.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{0x04}})
	quiet := time.After(StatsEvery + 200*time.Millisecond)
loop:
	for {
		select {
		case m := <-p.in:
			if m["t"] == "hb" || m["t"] == "stats" {
				t.Fatalf("unasked message %v", m)
			}
		case <-quiet:
			break loop
		}
	}

	p.hbMsg.Store(`{"t":"hb","n":7}`)
	m := p.waitFor("hb echo", time.Second, func(m map[string]any) bool { return m["t"] == "hb" })
	if m["n"] != 7.0 {
		t.Fatalf("hb echo n %v, want 7", m["n"])
	}

	p.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{}})
	p.send(map[string]any{"t": "abs", "x": 10, "y": 10})
	seen := map[string]bool{}
	p.waitFor("stats with kbd and mouse", 3*time.Second, func(m map[string]any) bool {
		if m["t"] != "stats" {
			return false
		}
		for _, k := range []string{"kbd", "mouse"} {
			if l, _ := m[k].(map[string]any); l != nil && l["n"].(float64) > 0 {
				if l["max"].(float64) < l["avg"].(float64) || l["avg"].(float64) < 0 {
					t.Errorf("%s figures out of order: %v", k, l)
				}
				seen[k] = true
			}
		}
		return seen["kbd"] && seen["mouse"]
	})

	// A lock key press is timed until the target changes the light.
	p.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{0x39}})
	eventually(t, "caps lock down", time.Second, func() bool { return r.board.Snapshot().Keys[0] == 0x39 })
	time.Sleep(30 * time.Millisecond)
	r.board.SetLEDs(kp.LEDCapsLock)
	m = p.waitFor("stats with lock", 3*time.Second, func(m map[string]any) bool {
		l, _ := m["lock"].(map[string]any)
		return m["t"] == "stats" && l != nil && l["n"] == 1.0
	})
	if ms := m["lock"].(map[string]any)["avg"].(float64); ms < 25 || ms > 500 {
		t.Fatalf("lock light delay %v ms, want about 30", ms)
	}

	// A plain hb switches the figures off again.
	p.hbMsg.Store(`{"t":"hb"}`)
	time.Sleep(StatsEvery + 250*time.Millisecond)
	for len(p.in) > 0 {
		<-p.in
	}
	p.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{}})
	quiet = time.After(StatsEvery + 200*time.Millisecond)
	for {
		select {
		case m := <-p.in:
			if m["t"] == "hb" || m["t"] == "stats" {
				t.Fatalf("message after the figures were switched off: %v", m)
			}
		case <-quiet:
			return
		}
	}
}

// TestDeliveredID covers section 8: a kbd or consumer message with an id is
// answered once the board's queue is empty, or after deliverWait with the
// count still waiting, and a refusal repeats the id.
func TestDeliveredID(t *testing.T) {
	r := newRig(t, fakeboard.Config{ManualCollect: true}, nil)
	a := r.page()
	a.linked()
	eventually(t, "absolute", time.Second, func() bool { return r.board.Snapshot().Mode == kp.ModeAbsolute })
	a.heartbeat()
	a.take()
	delivered := func(id float64, d time.Duration) map[string]any {
		t.Helper()
		return a.waitFor("delivery answer", d, func(m map[string]any) bool {
			return m["for"] == "kbd" && m["id"] == id
		})
	}

	// Without an id nothing is answered, as before.
	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{4}})
	a.silent("kbd", 300*time.Millisecond)
	for i := 0; i < 200 && r.board.Queued() > 0; i++ {
		r.board.Collect()
		time.Sleep(2 * time.Millisecond)
	}

	// The answer waits until the target has collected the event.
	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{}, "id": 7})
	eventually(t, "queued", time.Second, func() bool { return r.board.Queued() > 0 })
	a.silent("kbd", 150*time.Millisecond)
	start := time.Now()
	for i := 0; i < 200 && r.board.Queued() > 0; i++ {
		r.board.Collect()
		time.Sleep(2 * time.Millisecond)
	}
	m := delivered(7, time.Second)
	if m["t"] != "ok" || m["queued"] != 0.0 {
		t.Fatalf("answer %v, want ok with queued 0", m)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("answer %s after the queue emptied", d)
	}

	// A target that collects nothing: the answer comes after deliverWait
	// with the count still waiting.
	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{5}, "id": 8})
	m = delivered(8, deliverWait+time.Second)
	if q, _ := m["queued"].(float64); m["t"] != "ok" || q < 1 {
		t.Fatalf("answer %v, want ok with queued above 0", m)
	}
	for i := 0; i < 200 && r.board.Queued() > 0; i++ {
		r.board.Collect()
		time.Sleep(2 * time.Millisecond)
	}

	// Refusals repeat the id.
	a.send(map[string]any{"t": "kbd", "mods": 5, "keys": []int{0x4c}, "id": 9})
	if m := delivered(9, time.Second); m["t"] != "err" || m["code"] != CodeBlocked {
		t.Fatalf("answer %v, want err BLOCKED", m)
	}
	a.send(map[string]any{"t": "kbd", "mods": 300, "keys": []int{}, "id": 10})
	if m := delivered(10, time.Second); m["t"] != "err" || m["code"] != CodeBadMsg {
		t.Fatalf("answer %v, want err BAD_MSG", m)
	}
	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{}, "id": -1})
	if m := a.wantErr("kbd", CodeBadMsg); m["id"] != nil {
		t.Fatalf("a bad id was repeated: %v", m)
	}
	a.send(map[string]any{"t": "consumer", "u": 0xe9, "id": 11})
	for i := 0; i < 200 && r.board.Queued() > 0; i++ {
		r.board.Collect()
		time.Sleep(5 * time.Millisecond)
	}
	m = a.waitFor("consumer answer", 2*time.Second, func(m map[string]any) bool { return m["for"] == "consumer" })
	if m["t"] != "ok" || m["id"] != 11.0 {
		t.Fatalf("consumer answer %v", m)
	}

	// The target not ready: NOT_READY with the id.
	r.board.SetConfigured(false)
	a.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{4}, "id": 12})
	if m := delivered(12, 3*time.Second); m["t"] != "err" || m["code"] != CodeNotReady {
		t.Fatalf("answer %v, want err NOT_READY", m)
	}
}
