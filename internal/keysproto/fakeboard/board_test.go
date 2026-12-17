package fakeboard

import (
	"bytes"
	"sync"
	"testing"
	"time"

	kp "neokvm/internal/keysproto"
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

type rig struct {
	t   *testing.T
	b   *Board
	clk *clock
	seq byte
}

func newRig(t *testing.T, cfg Config) *rig {
	clk := &clock{t: time.Unix(1000, 0)}
	cfg.Now = clk.Now
	return &rig{t: t, b: New(cfg), clk: clk}
}

func (r *rig) sendSeq(req kp.Request, seq byte) kp.Reply {
	r.t.Helper()
	wire, err := kp.Frame{Type: req.Type, Seq: seq, Payload: req.Payload}.Encode()
	if err != nil {
		r.t.Fatal(err)
	}
	out := r.b.Feed(wire)
	if out == nil {
		r.t.Fatalf("%s: no reply", req)
	}
	f, err := kp.Decode(out)
	if err != nil {
		r.t.Fatal(err)
	}
	rep, err := kp.ParseReply(f)
	if err != nil {
		r.t.Fatal(err)
	}
	if rep.Seq != seq {
		r.t.Fatalf("reply seq %d, want %d", rep.Seq, seq)
	}
	return rep
}

func (r *rig) send(req kp.Request) kp.Reply {
	r.t.Helper()
	rep := r.sendSeq(req, r.seq)
	r.seq++
	return rep
}

func (r *rig) want(req kp.Request, st kp.Status) kp.Reply {
	r.t.Helper()
	rep := r.send(req)
	if rep.Status != st {
		r.t.Fatalf("%s: status %s, want %s", req, rep.Status, st)
	}
	return rep
}

func kb(mods byte, keys ...byte) kp.Request {
	r, err := kp.KeyboardKeys(mods, keys...)
	if err != nil {
		panic(err)
	}
	return r
}

func TestSection8Exchanges(t *testing.T) {
	// The KEYBOARD reply of section 8 shows queued 1: the target has not
	// collected the report yet. A target that collects by hand shows that.
	r := newRig(t, Config{ManualCollect: true})
	out := r.b.Feed([]byte{0x02, 0x02, 0x03, 0x6d, 0x7b, 0x00})
	if want := []byte{0x02, 0x80, 0x01, 0x02, 0x01, 0x01, 0x01, 0x02, 0x02, 0x04, 0x02, 0x4e, 0xf3, 0x00}; !bytes.Equal(out, want) {
		t.Fatalf("HELLO reply % x, want % x", out, want)
	}
	r.b.Feed([]byte{0x05, 0x01, 0x01, 0x1f, 0x3e, 0x00})
	r.b.SetLEDs(kp.LEDCapsLock)
	out = r.b.Feed([]byte{0x05, 0x10, 0x02, 0x02, 0x04, 0x01, 0x01, 0x01, 0x01, 0x03, 0x68, 0xa2, 0x00})
	if want := []byte{0x03, 0x80, 0x02, 0x03, 0x01, 0x02, 0x04, 0x01, 0x82, 0xd9, 0x00}; !bytes.Equal(out, want) {
		t.Fatalf("KEYBOARD reply % x, want % x", out, want)
	}
	r.b.SetLEDs(0)
	r.b.Feed(mustWire(t, kp.KeyboardRelease(), 9))
	if q := r.b.Queued(); q != 2 {
		t.Fatalf("queued %d after a second state, want 2", q)
	}
	for r.b.Collect() > 0 {
	}
	out = r.b.Feed([]byte{0x05, 0x10, 0x03, 0x05, 0x4c, 0x01, 0x01, 0x01, 0x01, 0x03, 0xad, 0x9b, 0x00})
	if want := []byte{0x05, 0x80, 0x03, 0x01, 0x01, 0x01, 0x01, 0x03, 0x32, 0x48, 0x00}; !bytes.Equal(out, want) {
		t.Fatalf("blocked reply % x, want % x", out, want)
	}
}

func mustWire(t *testing.T, req kp.Request, seq byte) []byte {
	w, err := kp.Frame{Type: req.Type, Seq: seq, Payload: req.Payload}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestSilentOnBadFrames(t *testing.T) {
	r := newRig(t, Config{})
	good := mustWire(t, kp.Ping(), 1)
	bad := append([]byte(nil), good...)
	bad[3] ^= 0x01
	if out := r.b.Feed(bad); out != nil {
		t.Errorf("bad crc answered % x", out)
	}
	unknown := mustWire(t, kp.Request{Type: 0x77}, 2)
	if out := r.b.Feed(unknown); out != nil {
		t.Errorf("unknown type answered")
	}
	reply, _ := kp.Reply{Seq: 3}.Frame().Encode()
	if out := r.b.Feed(reply); out != nil {
		t.Errorf("reply type answered")
	}
	if out := r.b.Feed(append(bytes.Repeat([]byte{7}, 41), good...)); out != nil {
		t.Errorf("overlong run answered")
	}
	if out := r.b.Feed(good); out == nil {
		t.Errorf("good frame after junk not answered")
	}
}

func TestDuplicateRule(t *testing.T) {
	r := newRig(t, Config{})
	r.send(kp.Hello())
	r.b.TakeReports()
	a := r.sendSeq(kp.MouseRel(10, 0), 5)
	b := r.sendSeq(kp.MouseRel(10, 0), 5)
	if a != b {
		t.Fatalf("duplicate reply differs: %+v %+v", a, b)
	}
	if n := len(r.b.TakeReports()); n != 1 {
		t.Fatalf("duplicate applied: %d reports", n)
	}
	// A duplicate gets the stored reply even when the payload differs.
	r.sendSeq(kp.Wheel(1, 0), 5)
	if n := len(r.b.TakeReports()); n != 0 {
		t.Fatalf("duplicate seq applied")
	}
	r.sendSeq(kp.MouseRel(10, 0), 6)
	if n := len(r.b.TakeReports()); n != 1 {
		t.Fatalf("new seq not applied")
	}
	// HELLO is applied whatever its seq.
	r.sendSeq(kp.Keyboard(kp.ModLeftShift, [6]byte{4}), 7)
	r.sendSeq(kp.Hello(), 7)
	if s := r.b.Snapshot(); !s.Released() {
		t.Fatalf("HELLO with the remembered seq was not applied: %+v", s)
	}
	log := r.b.Received()
	dups := 0
	for _, x := range log {
		if x.Duplicate {
			dups++
		}
	}
	if dups != 2 {
		t.Fatalf("%d duplicates logged, want 2", dups)
	}
}

func TestSilenceRule(t *testing.T) {
	r := newRig(t, Config{})
	r.send(kp.Hello())
	if r.send(kb(kp.ModLeftShift, 0x04)).Flags.TimedOut() {
		t.Fatal("TIMED_OUT early")
	}
	r.want(kp.MouseButtons(kp.ButtonLeft), kp.StatusOK)
	r.want(kp.Consumer(0xCD), kp.StatusOK)
	r.b.TakeReports()
	r.clk.Add(499 * time.Millisecond)
	if s := r.b.Snapshot(); s.Released() || s.Flags.TimedOut() {
		t.Fatal("released before 500ms")
	}
	r.clk.Add(time.Millisecond)
	s := r.b.Snapshot()
	if !s.Released() || !s.Flags.TimedOut() {
		t.Fatalf("silence rule did not fire: %+v", s)
	}
	reps := r.b.TakeReports()
	if len(reps) != 3 {
		t.Fatalf("release reports %d, want 3", len(reps))
	}
	// Nothing further is sent.
	r.clk.Add(5 * time.Second)
	if n := len(r.b.TakeReports()); n != 0 {
		t.Fatalf("%d reports after the silence rule", n)
	}
	// A request is accepted again, TIMED_OUT stays until HELLO.
	if rep := r.want(kb(0, 0x05), kp.StatusOK); !rep.Flags.TimedOut() {
		t.Fatal("TIMED_OUT cleared by an input request")
	}
	if rep := r.send(kp.Hello()); rep.Flags.TimedOut() || rep.Flags.Fresh() {
		t.Fatal("HELLO did not clear TIMED_OUT and FRESH")
	}
	// Heartbeats keep it from firing.
	r.want(kb(0, 0x05), kp.StatusOK)
	for range 20 {
		r.clk.Add(100 * time.Millisecond)
		r.send(kp.Ping())
	}
	if s := r.b.Snapshot(); s.Released() || s.Flags.TimedOut() {
		t.Fatal("silence rule fired despite heartbeats")
	}
}

func TestBlocked(t *testing.T) {
	r := newRig(t, Config{})
	r.send(kp.Hello())
	r.want(kb(kp.ModLeftShift, 0x04), kp.StatusOK)
	for _, c := range kp.BlockedCases() {
		r.want(c.Request, kp.StatusBlocked)
	}
	s := r.b.Snapshot()
	if s.Mods != kp.ModLeftShift || s.Keys[0] != 0x04 {
		t.Fatalf("blocked request changed the state: %+v", s)
	}
	r.want(kb(kp.ModLeftCtrl|kp.ModLeftAlt, 0x3B), kp.StatusOK) // Control + Alt + F2
	r.want(kp.KeyboardRelease(), kp.StatusOK)
}

func TestInputRules(t *testing.T) {
	r := newRig(t, Config{})
	r.send(kp.Hello())
	r.want(kp.Request{Type: kp.TypeKeyboard, Payload: []byte{0, 4}}, kp.StatusBadArg)
	r.want(kb(0, 0x02), kp.StatusBadArg)
	r.want(kb(0, 0xE0), kp.StatusBadArg)
	r.want(kp.MouseButtons(0x20), kp.StatusBadArg)
	r.want(kp.MouseMode(2), kp.StatusBadArg)
	r.want(kp.MouseAbs(100, 100), kp.StatusBadArg) // relative mode
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusOK)
	r.want(kp.MouseAbs(32768, 0), kp.StatusBadArg)
	r.want(kp.MouseRel(1, 1), kp.StatusBadArg) // absolute mode
	r.want(kp.Guarded(kp.ActionCtrlAltDel, 0), kp.StatusOK)
	r.b.Snapshot()
	r.clk.Add(GuardHold)
	r.want(kp.MouseAbs(16384, 8192), kp.StatusOK)
	r.want(kp.UpdateMode(), kp.StatusUnsupported)
	r.want(kp.Request{Type: kp.TypePing, Payload: []byte{1}}, kp.StatusBadArg)

	// Relative steps of at most 127.
	r.want(kp.MouseMode(kp.ModeRelative), kp.StatusOK)
	r.b.TakeReports()
	r.want(kp.MouseRel(-300, 5), kp.StatusOK)
	reps := r.b.TakeReports()
	var steps [][]byte
	for _, x := range reps {
		steps = append(steps, x.Data)
	}
	want := [][]byte{{0, 0x81, 5, 0, 0}, {0, 0x81, 0, 0, 0}, {0, 0xD2, 0, 0, 0}}
	if len(steps) != 3 || !bytes.Equal(steps[0], want[0]) || !bytes.Equal(steps[1], want[1]) || !bytes.Equal(steps[2], want[2]) {
		t.Fatalf("steps % x", steps)
	}
}

func TestNotReady(t *testing.T) {
	r := newRig(t, Config{Unconfigured: true})
	if rep := r.send(kp.Hello()); rep.Flags.Configured() {
		t.Fatal("CONFIGURED set")
	}
	r.want(kb(0, 0x04), kp.StatusNotReady)
	r.want(kp.MouseRel(1, 0), kp.StatusNotReady)
	r.want(kp.Consumer(0xCD), kp.StatusNotReady)
	r.want(kp.Guarded(kp.ActionCtrlAltDel, 0), kp.StatusNotReady)
	// Releases are always accepted.
	r.want(kp.KeyboardRelease(), kp.StatusOK)
	r.want(kp.MouseButtons(0), kp.StatusOK)
	r.want(kp.Consumer(0), kp.StatusOK)
	r.b.SetConfigured(true)
	r.want(kb(0, 0x04), kp.StatusOK)
	r.b.SetSuspended(true)
	r.want(kb(0, 0x05), kp.StatusNotReady)
	if s := r.b.Snapshot(); s.Keys[0] != 0x04 {
		t.Fatal("NOT_READY changed the state")
	}
	// USB wake needs suspend and permission.
	r.want(kp.Guarded(kp.ActionUSBWake, 0), kp.StatusNotReady)
	r.b.SetWakeAllowed(true)
	rep := r.want(kp.Guarded(kp.ActionUSBWake, 0), kp.StatusOK)
	if !rep.Flags.Busy() {
		t.Fatal("BUSY not set")
	}
	r.b.SetSuspended(false)
	r.want(kp.Guarded(kp.ActionUSBWake, 0), kp.StatusBusy)
	r.clk.Add(GuardHold)
	r.want(kp.Guarded(kp.ActionUSBWake, 0), kp.StatusNotReady)
}

func TestGuarded(t *testing.T) {
	r := newRig(t, Config{})
	r.send(kp.Hello())
	r.want(kb(kp.ModLeftShift, 0x04), kp.StatusOK)
	r.b.TakeReports()
	bad := kp.Guarded(kp.ActionCtrlAltDel, 0)
	bad.Payload[2] ^= 1
	r.want(bad, kp.StatusBadArg)
	r.want(kp.Guarded(7, 0), kp.StatusBadArg)
	r.want(kp.Guarded(kp.ActionCtrlAltDel, 1), kp.StatusBadArg)
	r.want(kp.Guarded(kp.ActionSysRq, 0x28), kp.StatusBadArg)
	rep := r.want(kp.Guarded(kp.ActionCtrlAltDel, 0), kp.StatusOK)
	if !rep.Flags.Busy() {
		t.Fatal("BUSY flag not set")
	}
	for _, req := range []kp.Request{kb(0, 4), kp.MouseButtons(1), kp.USBReconnect(), kp.UpdateMode()} {
		r.want(req, kp.StatusBusy)
	}
	if rep := r.want(kp.Ping(), kp.StatusOK); !rep.Flags.Busy() {
		t.Fatal("PING during action lost BUSY")
	}
	r.clk.Add(GuardHold - time.Millisecond)
	if s := r.b.Snapshot(); s.Guard == 0 {
		t.Fatal("action ended early")
	}
	r.clk.Add(time.Millisecond)
	if rep := r.send(kp.Ping()); rep.Flags.Busy() {
		t.Fatal("BUSY after 100ms")
	}
	reps := r.b.TakeReports()
	want := [][]byte{{0, 0, 0, 0, 0, 0, 0, 0}, {0x05, 0, 0x4C, 0, 0, 0, 0, 0}, {0, 0, 0, 0, 0, 0, 0, 0}}
	if len(reps) != 3 {
		t.Fatalf("reports %v", reps)
	}
	for i := range want {
		if !bytes.Equal(reps[i].Data, want[i]) {
			t.Fatalf("report %d % x, want % x", i, reps[i].Data, want[i])
		}
	}
	if d := reps[2].At.Sub(reps[1].At); d != GuardHold {
		t.Fatalf("held %v", d)
	}
	// SysRq with a key, system keys, HELLO ends an action.
	r.want(kp.Guarded(kp.ActionSysRq, 0x05), kp.StatusOK)
	r.send(kp.Hello())
	if s := r.b.Snapshot(); s.Guard != 0 || !s.Released() {
		t.Fatalf("HELLO did not end the action: %+v", s)
	}
	reps = r.b.TakeReports()
	if !bytes.Equal(reps[0].Data, []byte{0x04, 0, 0x46, 0x05, 0, 0, 0, 0}) {
		t.Fatalf("sysrq report % x", reps[0].Data)
	}
	r.want(kp.Guarded(kp.ActionSleep, 0), kp.StatusOK)
	r.clk.Add(GuardHold)
	reps = r.b.TakeReports()
	if len(reps) != 2 || reps[0].Kind != KindSystem || reps[0].Data[1] != 2 || reps[1].Data[1] != 0 {
		t.Fatalf("sleep reports %v", reps)
	}
}

func TestLayouts(t *testing.T) {
	r := newRig(t, Config{})
	r.send(kp.Hello())
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusOK)
	r.want(kb(0, 4), kp.StatusOK)
	r.b.TakeReports()
	rep := r.want(kp.USBLayout(kp.LayoutSimple), kp.StatusOK)
	if !rep.Flags.Simple() || rep.Flags.Configured() {
		t.Fatalf("flags after layout change %s", rep.Flags)
	}
	if s := r.b.Snapshot(); !s.Released() || s.Mode != kp.ModeRelative {
		t.Fatalf("layout change: %+v", s)
	}
	r.want(kb(0, 4), kp.StatusNotReady)
	r.clk.Add(DetachTime)
	reps := r.b.TakeReports()
	if len(reps) != 3 || reps[0].Kind != KindKeyboard || reps[1].Kind != KindDetach || reps[2].Kind != KindAttach {
		t.Fatalf("reports %v", reps)
	}
	if d := reps[2].At.Sub(reps[1].At); d != DetachTime {
		t.Fatalf("off the bus for %v", d)
	}
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusUnsupported)
	r.want(kp.MouseAbs(1, 1), kp.StatusUnsupported)
	r.want(kp.Consumer(0xCD), kp.StatusUnsupported)
	r.want(kp.Consumer(0x30), kp.StatusBlocked)
	r.want(kp.Consumer(0), kp.StatusOK)
	r.want(kp.Guarded(kp.ActionPower, 0), kp.StatusUnsupported)
	r.want(kp.MouseRel(3, 3), kp.StatusOK)
	// HELLO does not change the layout.
	if rep := r.send(kp.Hello()); !rep.Flags.Simple() {
		t.Fatal("HELLO changed the layout")
	}
	r.want(kp.USBLayout(2), kp.StatusBadArg)
	r.want(kp.USBLayout(kp.LayoutFull), kp.StatusOK)
	r.clk.Add(DetachTime)
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusOK)
	r.want(kp.USBReconnect(), kp.StatusOK)
	r.want(kp.MouseButtons(1), kp.StatusNotReady)
	r.clk.Add(DetachTime)
	r.want(kp.MouseButtons(1), kp.StatusOK)
	r.b.Restart()
	if rep := r.send(kp.Ping()); !rep.Flags.Fresh() {
		t.Fatal("FRESH not set after restart")
	}
}

// A release during a guarded action is answered OK
// and clears the stored state; the action keeps its own keys.
func TestReleaseDuringAction(t *testing.T) {
	r := newRig(t, Config{})
	r.send(kp.Hello())
	r.want(kp.MouseButtons(kp.ButtonLeft), kp.StatusOK)
	r.want(kp.Consumer(0xCD), kp.StatusOK)
	r.want(kp.Guarded(kp.ActionCtrlAltDel, 0), kp.StatusOK)
	r.b.TakeReports()
	for _, req := range []kp.Request{kp.KeyboardRelease(), kp.MouseButtons(0), kp.Consumer(0)} {
		if rep := r.want(req, kp.StatusOK); !rep.Flags.Busy() {
			t.Fatalf("%s ended the action", req)
		}
	}
	s := r.b.Snapshot()
	if s.Buttons != 0 || s.Consumer != 0 || s.ActionMods != kp.ModLeftCtrl|kp.ModLeftAlt || s.ActionKeys[0] != kp.UsageDelete {
		t.Fatalf("after releases %+v", s)
	}
	reps := r.b.TakeReports()
	if len(reps) != 2 || reps[0].Kind != KindRelMouse || reps[1].Kind != KindConsumer {
		t.Fatalf("release reports %v", reps)
	}
	r.clk.Add(GuardHold)
	reps = r.b.TakeReports()
	if len(reps) != 1 || !bytes.Equal(reps[0].Data, make([]byte, 8)) {
		t.Fatalf("action end %v", reps)
	}
	if !r.b.Snapshot().Released() {
		t.Fatal("not released at the end of the hold")
	}

	// A system key action leaves the keyboard alone, so a release of a held
	// key goes out at once.
	r.want(kb(kp.ModLeftShift, 0x04), kp.StatusOK)
	r.want(kp.Guarded(kp.ActionSleep, 0), kp.StatusOK)
	r.b.TakeReports()
	r.want(kp.KeyboardRelease(), kp.StatusOK)
	reps = r.b.TakeReports()
	if len(reps) != 1 || reps[0].Kind != KindKeyboard || !bytes.Equal(reps[0].Data, make([]byte, 8)) {
		t.Fatalf("keyboard release during sleep action %v", reps)
	}
	if s := r.b.Snapshot(); s.System != 2 || s.Guard != kp.ActionSleep {
		t.Fatalf("sleep action lost its key %+v", s)
	}
}

// The order of checks in section 3.
func TestOrderOfChecks(t *testing.T) {
	r := newRig(t, Config{})
	r.send(kp.Hello())
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusOK)
	r.want(kp.Guarded(kp.ActionPower, 0), kp.StatusOK)
	// a guarded action runs
	for _, c := range []struct {
		req  kp.Request
		want kp.Status
		why  string
	}{
		{kb(0, 0x02), kp.StatusBadArg, "1 before 4"},
		{kp.Request{Type: kp.TypeKeyboard, Payload: []byte{0}}, kp.StatusBadArg, "1 before 4"},
		{kp.MouseAbs(40000, 0), kp.StatusBadArg, "1 before 4"},
		{kp.MouseMode(3), kp.StatusBadArg, "1 before 4"},
		{kp.MouseButtons(0x80), kp.StatusBadArg, "1 before 4"},
		{kp.KeyboardRelease(), kp.StatusOK, "2 before 4"},
		{kb(kp.ModRightCtrl|kp.ModRightAlt, kp.UsageKeypadDelete), kp.StatusBlocked, "3 before 4"},
		{kp.Consumer(0x30), kp.StatusBlocked, "3 before 4"},
		{kp.MouseRel(1, 1), kp.StatusBusy, "4 before 6"},
		{kp.MouseAbs(1, 1), kp.StatusBusy, "4"},
		{kp.Guarded(kp.ActionCtrlAltDel, 0), kp.StatusBusy, "guarded BUSY"},
		{kp.Request{Type: kp.TypeGuarded, Payload: []byte{1, 0, 0}}, kp.StatusBadArg, "guarded BAD_ARG before BUSY"},
		{kp.Request{Type: kp.TypeUSBLayout}, kp.StatusBadArg, "layout length"},
		{kp.USBLayout(kp.LayoutSimple), kp.StatusBusy, "layout BUSY"},
		{kp.Request{Type: kp.TypeUSBReconnect, Payload: []byte{1}}, kp.StatusBadArg, "reconnect length"},
		{kp.UpdateMode(), kp.StatusBusy, "4 before 5"},
		{kp.Request{Type: kp.TypePing, Payload: []byte{1}}, kp.StatusBadArg, "PING payload"},
	} {
		if rep := r.send(c.req); rep.Status != c.want {
			t.Errorf("%s (%s): %s, want %s", c.req, c.why, rep.Status, c.want)
		}
	}
	r.clk.Add(GuardHold)
	r.want(kp.MouseButtons(1), kp.StatusOK) // the action is over
	r.want(kp.USBLayout(kp.LayoutSimple), kp.StatusOK)
	r.clk.Add(DetachTime)
	r.want(kp.Guarded(kp.ActionPower, 0), kp.StatusUnsupported)
	r.want(kp.Guarded(kp.ActionCtrlAltDel, 0), kp.StatusOK)
	r.want(kp.Consumer(0xCD), kp.StatusBusy)             // 4 before 5
	r.want(kp.Guarded(kp.ActionPower, 0), kp.StatusBusy) // guarded BUSY before UNSUPPORTED
	r.want(kp.Request{Type: kp.TypeUSBLayout, Payload: []byte{9}}, kp.StatusBadArg)
	r.clk.Add(GuardHold)
	r.b.SetConfigured(false)
	for _, c := range []struct {
		req  kp.Request
		want kp.Status
	}{
		{kp.Consumer(0xCD), kp.StatusUnsupported}, // 5 before 7
		{kp.MouseAbs(1, 1), kp.StatusUnsupported}, // 5 before 6 and 7
		{kp.MouseMode(kp.ModeAbsolute), kp.StatusUnsupported},
		{kp.Guarded(kp.ActionPower, 0), kp.StatusUnsupported},      // guarded UNSUPPORTED before NOT_READY
		{kb(kp.ModLeftAlt, kp.UsagePrintScreen), kp.StatusBlocked}, // 3 before 7
		{kp.Guarded(kp.ActionCtrlAltDel, 0), kp.StatusNotReady},
		{kb(0, 4), kp.StatusNotReady},
	} {
		if rep := r.send(c.req); rep.Status != c.want {
			t.Errorf("simple, unconfigured %s: %s, want %s", c.req, rep.Status, c.want)
		}
	}
	r.want(kp.USBLayout(kp.LayoutFull), kp.StatusOK)
	r.clk.Add(DetachTime)
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusOK)
	r.b.SetConfigured(false)
	r.want(kp.MouseRel(1, 1), kp.StatusBadArg) // 6 before 7
	r.want(kp.MouseAbs(1, 1), kp.StatusNotReady)
	// A HELLO with a payload is BAD_ARG and not applied.
	r.b.SetConfigured(true)
	r.want(kb(0, 4), kp.StatusOK)
	if rep := r.want(kp.Request{Type: kp.TypeHello, Payload: []byte{0}}, kp.StatusBadArg); rep.HasVersion {
		t.Fatal("version in a BAD_ARG reply")
	}
	if s := r.b.Snapshot(); s.Keys[0] != 4 || s.Mode != kp.ModeAbsolute {
		t.Fatalf("HELLO with a payload was applied: %+v", s)
	}
}

// The duplicate rule covers every answered request.
func TestDuplicateAnyStatus(t *testing.T) {
	r := newRig(t, Config{})
	r.send(kp.Hello())
	cases := []struct {
		req  kp.Request
		want kp.Status
	}{
		{kb(kp.ModLeftCtrl|kp.ModLeftAlt, kp.UsageDelete), kp.StatusBlocked},
		{kb(0, 0x01), kp.StatusBadArg},
		{kp.UpdateMode(), kp.StatusUnsupported},
	}
	for i, c := range cases {
		seq := byte(20 + i)
		if rep := r.sendSeq(c.req, seq); rep.Status != c.want {
			t.Fatalf("%s: %s", c.req, rep.Status)
		}
		// Same seq, now a request that would be applied: the stored reply
		// comes back and nothing changes.
		if rep := r.sendSeq(kb(0, 0x04), seq); rep.Status != c.want {
			t.Fatalf("duplicate of %s answered %s", c.req, rep.Status)
		}
		if s := r.b.Snapshot(); s.Keys[0] != 0 {
			t.Fatalf("duplicate applied after %s", c.req)
		}
	}
	// BUSY is stored as well and comes back after the action ended.
	r.sendSeq(kp.Guarded(kp.ActionCtrlAltDel, 0), 30)
	if rep := r.sendSeq(kp.MouseRel(5, 0), 31); rep.Status != kp.StatusBusy {
		t.Fatalf("not BUSY: %s", rep.Status)
	}
	r.clk.Add(GuardHold)
	if rep := r.sendSeq(kp.MouseRel(5, 0), 31); rep.Status != kp.StatusBusy || !rep.Flags.Busy() {
		t.Fatalf("stored BUSY reply not repeated: %+v", rep)
	}
	dups := 0
	for _, x := range r.b.Received() {
		if x.Duplicate {
			dups++
		}
	}
	if dups != 4 {
		t.Fatalf("%d duplicates, want 4", dups)
	}
}

// No absolute report until a MOUSE_ABS set a
// position in absolute mode.
func TestAbsoluteNeedsPosition(t *testing.T) {
	r := newRig(t, Config{})
	r.send(kp.Hello())
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusOK)
	r.b.TakeReports()
	r.want(kp.MouseButtons(kp.ButtonLeft), kp.StatusOK)
	r.want(kp.Wheel(1, 0), kp.StatusOK)
	r.want(kp.MouseButtons(0), kp.StatusOK)
	r.want(kp.MouseButtons(kp.ButtonLeft), kp.StatusOK)
	if reps := r.b.TakeReports(); len(reps) != 0 {
		t.Fatalf("absolute reports before a position: %v", reps)
	}
	r.want(kp.MouseAbs(1000, 2000), kp.StatusOK)
	reps := r.b.TakeReports()
	if len(reps) != 1 || !bytes.Equal(reps[0].Data, []byte{1, 0xE8, 0x03, 0xD0, 0x07, 0, 0}) {
		t.Fatalf("first absolute report %v", reps)
	}
	// Leaving absolute mode forgets the position.
	r.want(kp.MouseButtons(0), kp.StatusOK)
	r.want(kp.MouseMode(kp.ModeRelative), kp.StatusOK)
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusOK)
	r.b.TakeReports()
	r.want(kp.MouseButtons(kp.ButtonRight), kp.StatusOK)
	if reps := r.b.TakeReports(); len(reps) != 0 {
		t.Fatalf("click at the old position after a mode change: %v", reps)
	}
	// HELLO sets relative mode, so absolute starts again without a position.
	r.want(kp.MouseAbs(5, 5), kp.StatusOK)
	r.send(kp.Hello())
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusOK)
	r.b.TakeReports()
	r.want(kp.MouseButtons(kp.ButtonLeft), kp.StatusOK)
	if reps := r.b.TakeReports(); len(reps) != 0 {
		t.Fatalf("click after HELLO without a position: %v", reps)
	}
}

// The hold counts from the press report.
func TestHoldFromPress(t *testing.T) {
	r := newRig(t, Config{PressLatency: 30 * time.Millisecond})
	r.send(kp.Hello())
	r.b.TakeReports()
	start := r.clk.Now()
	if rep := r.want(kp.Guarded(kp.ActionCtrlAltDel, 0), kp.StatusOK); !rep.Flags.Busy() {
		t.Fatal("BUSY not set")
	}
	if reps := r.b.TakeReports(); len(reps) != 0 {
		t.Fatalf("press before its latency %v", reps)
	}
	r.clk.Add(30 * time.Millisecond)
	r.clk.Add(99 * time.Millisecond)
	if s := r.b.Snapshot(); !s.Flags.Busy() {
		t.Fatal("action ended before 100ms from the press")
	}
	r.clk.Add(time.Millisecond)
	if s := r.b.Snapshot(); s.Flags.Busy() || !s.Released() {
		t.Fatalf("action not over 100ms after the press: %+v", s)
	}
	reps := r.b.TakeReports()
	if len(reps) != 2 || !reps[0].At.Equal(start.Add(30*time.Millisecond)) || reps[1].At.Sub(reps[0].At) != GuardHold {
		t.Fatalf("press and release %v", reps)
	}

	// A press that cannot go out within 100ms is dropped.
	r = newRig(t, Config{PressLatency: GuardHold})
	r.send(kp.Hello())
	r.b.TakeReports()
	r.want(kp.Guarded(kp.ActionPower, 0), kp.StatusOK)
	r.clk.Add(GuardHold - time.Millisecond)
	if !r.b.Snapshot().Flags.Busy() {
		t.Fatal("not BUSY while the press waits")
	}
	r.clk.Add(time.Millisecond)
	if s := r.b.Snapshot(); s.Flags.Busy() || s.System != 0 {
		t.Fatalf("dropped press still running: %+v", s)
	}
	if reps := r.b.TakeReports(); len(reps) != 0 {
		t.Fatalf("dropped press sent %v", reps)
	}

	// Action 2 keeps BUSY for 100ms.
	r = newRig(t, Config{})
	r.send(kp.Hello())
	r.b.SetSuspended(true)
	r.b.SetWakeAllowed(true)
	r.want(kp.Guarded(kp.ActionUSBWake, 0), kp.StatusOK)
	r.clk.Add(GuardHold - time.Millisecond)
	if !r.b.Snapshot().Flags.Busy() {
		t.Fatal("wake not BUSY at 99ms")
	}
	r.clk.Add(time.Millisecond)
	if r.b.Snapshot().Flags.Busy() {
		t.Fatal("wake BUSY after 100ms")
	}
}
