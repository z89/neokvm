package keysproto_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	kp "neokvm/internal/keysproto"
	"neokvm/internal/keysproto/fakeboard"
)

func ctxFor(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func keyboardReports(b *fakeboard.Board) []fakeboard.Report {
	var out []fakeboard.Report
	for _, r := range b.Reports() {
		if r.Kind == fakeboard.KindKeyboard {
			out = append(out, r)
		}
	}
	return out
}

// TestClientBurstToSlowTarget sends 130 keyboard states with no pause to a
// target that reads the keyboard only every 8ms. Every state arrives as
// its own report, in order.
//
// A version 1 board applied each state at once and kept one report per
// interface, so a state the target had not read yet was overwritten by the
// next one: at 8ms per read and replies every fraction of a millisecond,
// most of these 130 states would never have reached the target. The queue
// answers BUSY when full, DoWait sends again, and Drain waits until the
// target has read the last one.
func TestClientBurstToSlowTarget(t *testing.T) {
	c, b, _ := setup(t, fakeboard.Config{CollectEvery: 8 * time.Millisecond}, fakeboard.Faults{}, kp.Options{})
	var strokes []kp.Stroke
	for i := range 65 {
		strokes = append(strokes, kp.Stroke{Usage: byte(0x04 + i%26)})
	}
	states := kp.TextStates(strokes)
	if len(states) < 100 {
		t.Fatalf("only %d states", len(states))
	}
	ctx := ctxFor(t, 10*time.Second)
	sawBusy := false
	for _, st := range states {
		r, err := c.DoWait(ctx, st.Request())
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Err(); err != nil {
			t.Fatalf("state: %v", err)
		}
		sawBusy = sawBusy || r.Queued >= fakeboard.QueueLen
	}
	if !sawBusy {
		t.Fatal("the queue never filled, the test does not show flow control")
	}
	r, err := c.Drain(ctx)
	if err != nil || r.Queued != 0 {
		t.Fatalf("drain: queued %d, %v", r.Queued, err)
	}
	reps := keyboardReports(b)
	if len(reps) != len(states) {
		t.Fatalf("%d keyboard reports, want %d", len(reps), len(states))
	}
	for i, st := range states {
		if reps[i].Data[0] != st.Mods || [6]byte(reps[i].Data[2:]) != st.Keys {
			t.Fatalf("report %d differs from state %d", i, i)
		}
	}
}

// TestClientDoWaitFullQueue fills the queue of a target that reads only
// when told, sees BUSY from Do, and gets the request through with DoWait.
func TestClientDoWaitFullQueue(t *testing.T) {
	c, b, _ := setup(t, fakeboard.Config{ManualCollect: true}, fakeboard.Faults{}, kp.Options{BusyTimeout: 40 * time.Millisecond})
	for i := range fakeboard.QueueLen + 1 {
		if r := do(t, c, kb(0, byte(0x04+i%26))); !r.OK() {
			t.Fatalf("state %d: %s", i, r.Status)
		}
	}
	last := kb(kp.ModLeftShift, 0x1E)
	if r := do(t, c, last); r.Status != kp.StatusBusy {
		t.Fatalf("full queue answered %s", r.Status)
	}
	// DoWait gives up after BusyTimeout with the BUSY reply and no error.
	start := time.Now()
	r, err := c.DoWait(ctxFor(t, 2*time.Second), last)
	if err != nil || r.Status != kp.StatusBusy {
		t.Fatalf("DoWait on a full queue: %s, %v", r.Status, err)
	}
	if d := time.Since(start); d < 40*time.Millisecond {
		t.Fatalf("DoWait gave up after %s", d)
	}
	var se *kp.StatusError
	if !errors.As(r.Err(), &se) || se.Status != kp.StatusBusy {
		t.Fatalf("Err %v", r.Err())
	}
	// With room made while it waits, DoWait gets the request through.
	done := make(chan kp.Reply, 1)
	go func() {
		r, _ := c.DoWait(context.Background(), last)
		done <- r
	}()
	time.Sleep(10 * time.Millisecond)
	select {
	case r := <-done:
		t.Fatalf("DoWait returned %s before the target read anything", r.Status)
	default:
	}
	b.Collect()
	select {
	case r := <-done:
		if !r.OK() {
			t.Fatalf("DoWait after a read: %s", r.Status)
		}
	case <-time.After(time.Second):
		t.Fatal("DoWait did not return")
	}
	for b.Collect() > 0 {
	}
	reps := keyboardReports(b)
	if n := len(reps); n != fakeboard.QueueLen+2 || reps[n-1].Data[0] != kp.ModLeftShift {
		t.Fatalf("%d keyboard reports, the last one not the retried state", n)
	}
}

func TestClientDrain(t *testing.T) {
	c, _, _ := setup(t, fakeboard.Config{ManualCollect: true}, fakeboard.Faults{}, kp.Options{DrainTimeout: 30 * time.Millisecond})
	do(t, c, kb(0, 0x04))
	do(t, c, kp.KeyboardRelease())
	// Nobody reads: Drain gives up with ErrNotDrained and the last reply.
	r, err := c.Drain(ctxFor(t, time.Second))
	if !errors.Is(err, kp.ErrNotDrained) || r.Queued != 2 {
		t.Fatalf("drain without reads: queued %d, %v", r.Queued, err)
	}
	// ctx ends first.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if _, err := c.Drain(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain with a short ctx: %v", err)
	}
	// Drain returns once the target has read everything, not before.
	done := make(chan error, 1)
	var got kp.Reply
	c2, b2, _ := setup(t, fakeboard.Config{ManualCollect: true}, fakeboard.Faults{}, kp.Options{})
	do(t, c2, kb(0, 0x04))
	do(t, c2, kp.KeyboardRelease())
	go func() {
		var err error
		got, err = c2.Drain(context.Background())
		done <- err
	}()
	for i := range 2 {
		time.Sleep(10 * time.Millisecond)
		select {
		case <-done:
			t.Fatalf("Drain returned after %d of 2 reads", i)
		default:
		}
		b2.Collect()
	}
	select {
	case err := <-done:
		if err != nil || got.Queued != 0 {
			t.Fatalf("drain: queued %d, %v", got.Queued, err)
		}
	case <-time.After(time.Second):
		t.Fatal("Drain did not return")
	}
}

// v1Conn turns the replies of the fake board into the version 1 layout:
// no queued byte, protocol 1 in the HELLO reply.
type v1Conn struct {
	*fakeboard.Conn
	sp  kp.Splitter
	buf []byte
}

func (v *v1Conn) Read(p []byte) (int, error) {
	for len(v.buf) == 0 {
		tmp := make([]byte, 256)
		n, err := v.Conn.Read(tmp)
		for _, enc := range v.sp.Write(tmp[:n]) {
			f, ferr := kp.Decode(enc)
			if ferr != nil {
				continue
			}
			pl := append([]byte(nil), f.Payload[:4]...)
			if len(f.Payload) == 8 {
				pl = append(pl, 1, f.Payload[6], f.Payload[7])
			}
			f.Payload = pl
			w, _ := f.Encode()
			v.buf = append(v.buf, w...)
		}
		if err != nil {
			return 0, err
		}
	}
	n := copy(p, v.buf)
	v.buf = v.buf[n:]
	return n, nil
}

func TestClientVersion1Board(t *testing.T) {
	b := fakeboard.New(fakeboard.Config{ManualCollect: true, FirmwareMinor: 1})
	c := kp.New(&v1Conn{Conn: fakeboard.NewConn(b, fakeboard.Faults{})}, kp.Options{Heartbeat: time.Hour})
	t.Cleanup(func() { c.Abandon() })
	s, err := c.WaitLink(ctxFor(t, 2*time.Second))
	if err != nil || s.Version != (kp.Version{Protocol: 1, Major: 0, Minor: 1}) {
		t.Fatalf("link %s, %v", s, err)
	}
	do(t, c, kb(0, 0x04))
	before := len(applied(b, kp.TypePing))
	r, err := c.Drain(ctxFor(t, time.Second))
	if err != nil || r.Queued != 0 {
		t.Fatalf("drain: %v", err)
	}
	if n := len(applied(b, kp.TypePing)) - before; n != 1 {
		t.Fatalf("drain sent %d PINGs to a version 1 board, want 1", n)
	}
}

// TestClientModeAndGuardedWaitForQueue shows MOUSE_MODE and GUARDED
// answered BUSY while events wait, and DoWait getting them through once
// the target has read everything.
func TestClientModeAndGuardedWaitForQueue(t *testing.T) {
	c, b, _ := setup(t, fakeboard.Config{ManualCollect: true}, fakeboard.Faults{}, kp.Options{})
	for _, req := range []kp.Request{kp.MouseMode(kp.ModeAbsolute), kp.Guarded(kp.ActionCtrlAltDel, 0)} {
		do(t, c, kb(0, 0x04))
		do(t, c, kp.KeyboardRelease())
		if r := do(t, c, req); r.Status != kp.StatusBusy || r.Queued == 0 {
			t.Fatalf("%s with events waiting: %s queued %d", req.Type, r.Status, r.Queued)
		}
		done := make(chan kp.Reply, 1)
		go func() {
			r, _ := c.DoWait(context.Background(), req)
			done <- r
		}()
		for range 2 {
			time.Sleep(5 * time.Millisecond)
			b.Collect()
		}
		select {
		case r := <-done:
			if !r.OK() || req.Type == kp.TypeGuarded && !r.Flags.Busy() {
				t.Fatalf("%s after the reads: %s flags %s", req.Type, r.Status, r.Flags)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s: DoWait did not return", req.Type)
		}
	}
	if s := b.Snapshot(); s.Mode != kp.ModeAbsolute {
		t.Fatalf("snapshot %+v", s)
	}
}

func TestStateShowsQueued(t *testing.T) {
	c, _, _ := setup(t, fakeboard.Config{ManualCollect: true}, fakeboard.Faults{}, kp.Options{})
	do(t, c, kb(0, 0x04))
	if s := c.State().String(); !strings.Contains(s, "sof_age=0 queued=1 ") {
		t.Fatalf("state %q", s)
	}
}
