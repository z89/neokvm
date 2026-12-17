package keysproto_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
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

func setup(t *testing.T, cfg fakeboard.Config, f fakeboard.Faults, opt kp.Options) (*kp.Client, *fakeboard.Board, *fakeboard.Conn) {
	t.Helper()
	b := fakeboard.New(cfg)
	conn := fakeboard.NewConn(b, f)
	c := kp.New(conn, opt)
	t.Cleanup(func() { c.Abandon() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c.WaitLink(ctx); err != nil {
		t.Fatalf("no link: %v", err)
	}
	return c, b, conn
}

func typeOf(enc []byte) kp.Type {
	f, err := kp.Decode(enc)
	if err != nil {
		return 0
	}
	return f.Type
}

func do(t *testing.T, c *kp.Client, req kp.Request) kp.Reply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r, err := c.Do(ctx, req)
	if err != nil {
		t.Fatalf("%s: %v", req, err)
	}
	return r
}

func applied(b *fakeboard.Board, types ...kp.Type) []fakeboard.Received {
	var out []fakeboard.Received
	for _, r := range b.Received() {
		if r.Duplicate {
			continue
		}
		if len(types) == 0 {
			out = append(out, r)
			continue
		}
		for _, ty := range types {
			if r.Type == ty {
				out = append(out, r)
			}
		}
	}
	return out
}

func kb(mods byte, keys ...byte) kp.Request {
	r, _ := kp.KeyboardKeys(mods, keys...)
	return r
}

func TestClientHello(t *testing.T) {
	c, b, _ := setup(t, fakeboard.Config{}, fakeboard.Faults{}, kp.Options{})
	s := c.State()
	if !s.Link || s.Version != (kp.Version{Protocol: kp.ProtocolVersion, Major: 0, Minor: 2}) || s.Flags().Fresh() {
		t.Fatalf("state %s", s)
	}
	log := b.Received()
	if log[0].Type != kp.TypeHello || log[0].Seq != 0 {
		t.Fatalf("first request %v", log[0])
	}
	r := do(t, c, kb(kp.ModLeftShift, 0x04))
	if !r.OK() || r.Seq != 1 {
		t.Fatalf("reply %+v", r)
	}
}

func TestClientResendsLostRequest(t *testing.T) {
	var drops atomic.Int32
	f := fakeboard.Faults{Request: func(n int, enc []byte) fakeboard.Fault {
		if typeOf(enc) == kp.TypeKeyboard && drops.Load() < 2 {
			drops.Add(1)
			return fakeboard.Fault{Drop: true}
		}
		return fakeboard.Fault{}
	}}
	c, b, _ := setup(t, fakeboard.Config{}, f, kp.Options{})
	if r := do(t, c, kb(0, 0x04)); !r.OK() {
		t.Fatalf("status %s", r.Status)
	}
	if n := len(applied(b, kp.TypeKeyboard)); n != 1 {
		t.Fatalf("keyboard applied %d times", n)
	}
}

func TestClientDuplicateRule(t *testing.T) {
	// The reply to the first MOUSE_REL is lost, so the client sends the
	// same frame again and the board must not move twice.
	var lost atomic.Bool
	f := fakeboard.Faults{Reply: func(n int, enc []byte) fakeboard.Fault {
		if !lost.Load() {
			fr, _ := kp.Decode(enc)
			if fr.Seq == 1 {
				lost.Store(true)
				return fakeboard.Fault{Drop: true}
			}
		}
		return fakeboard.Fault{}
	}}
	c, b, _ := setup(t, fakeboard.Config{}, f, kp.Options{})
	b.TakeReports()
	if r := do(t, c, kp.MouseRel(10, 0)); !r.OK() || r.Seq != 1 {
		t.Fatalf("reply %+v", r)
	}
	reps := b.TakeReports()
	if len(reps) != 1 || !bytes.Equal(reps[0].Data, []byte{0, 10, 0, 0, 0}) {
		t.Fatalf("reports %v", reps)
	}
	dup := 0
	for _, r := range b.Received() {
		if r.Duplicate && r.Seq == 1 {
			dup++
		}
	}
	if dup != 1 {
		t.Fatalf("%d duplicates, want 1", dup)
	}
}

func TestClientCorruptAndDelay(t *testing.T) {
	var step atomic.Int32
	f := fakeboard.Faults{
		Request: func(n int, enc []byte) fakeboard.Fault {
			if typeOf(enc) == kp.TypeWheel && step.CompareAndSwap(0, 1) {
				return fakeboard.Fault{Corrupt: true}
			}
			return fakeboard.Fault{}
		},
		Reply: func(n int, enc []byte) fakeboard.Fault {
			fr, _ := kp.Decode(enc)
			if fr.Seq == 1 && step.CompareAndSwap(1, 2) {
				return fakeboard.Fault{Corrupt: true}
			}
			if fr.Seq == 2 && step.CompareAndSwap(2, 3) {
				return fakeboard.Fault{Delay: 30 * time.Millisecond}
			}
			return fakeboard.Fault{}
		},
	}
	c, b, _ := setup(t, fakeboard.Config{}, f, kp.Options{})
	b.TakeReports()
	if r := do(t, c, kp.Wheel(2, 0)); !r.OK() || r.Seq != 1 {
		t.Fatalf("wheel reply %+v", r)
	}
	if r := do(t, c, kp.Wheel(-1, 0)); !r.OK() || r.Seq != 2 {
		t.Fatalf("wheel reply %+v", r)
	}
	time.Sleep(40 * time.Millisecond) // let the late reply arrive and be ignored
	if r := do(t, c, kb(0, 0x04)); !r.OK() || r.Seq != 3 {
		t.Fatalf("keyboard reply %+v", r)
	}
	reps := b.TakeReports()
	if len(reps) != 3 || reps[0].Data[3] != 2 || int8(reps[1].Data[3]) != -1 || reps[2].Kind != fakeboard.KindKeyboard {
		t.Fatalf("reports %v", reps)
	}
	if c.State().Faults != 0 {
		t.Fatal("link fault counted")
	}
}

func TestClientLinkFaultAndRecovery(t *testing.T) {
	var cut atomic.Bool
	var sends atomic.Int32
	f := fakeboard.Faults{Request: func(n int, enc []byte) fakeboard.Fault {
		if cut.Load() {
			if typeOf(enc) == kp.TypeKeyboard {
				sends.Add(1)
			}
			return fakeboard.Fault{Drop: true}
		}
		return fakeboard.Fault{}
	}}
	var mu sync.Mutex
	var changes []kp.State
	c, b, _ := setup(t, fakeboard.Config{}, f, kp.Options{
		Heartbeat: time.Hour, // keep PING out of the count
		OnChange: func(s kp.State) {
			mu.Lock()
			changes = append(changes, s)
			mu.Unlock()
		},
	})
	cut.Store(true)
	start := time.Now()
	_, err := c.Do(context.Background(), kb(0, 0x04))
	if !errors.Is(err, kp.ErrLinkFault) {
		t.Fatalf("err %v", err)
	}
	if d := time.Since(start); d < 4*kp.DefaultReplyTimeout {
		t.Fatalf("fault after %v", d)
	}
	if n := sends.Load(); n != 4 {
		t.Fatalf("%d sends, want 4", n)
	}
	if s := c.State(); s.Link || s.Faults != 1 {
		t.Fatalf("state %s", s)
	}
	cut.Store(false)
	before := len(b.Received())
	if r := do(t, c, kb(0, 0x05)); !r.OK() {
		t.Fatalf("after recovery %s", r.Status)
	}
	after := b.Received()[before:]
	if len(after) != 2 || after[0].Type != kp.TypeHello || after[1].Type != kp.TypeKeyboard {
		t.Fatalf("recovery requests %v", after)
	}
	if !c.State().Link {
		t.Fatal("link not up")
	}
	c.Close()
	mu.Lock()
	defer mu.Unlock()
	var sawDown, sawUpAfter bool
	for _, s := range changes {
		if !s.Link && s.Faults == 1 {
			sawDown = true
		}
		if sawDown && s.Link {
			sawUpAfter = true
		}
	}
	if !sawDown || !sawUpAfter {
		t.Fatalf("OnChange missed the fault or the recovery: %v", changes)
	}
}

func TestClientRetriesHelloWhileDown(t *testing.T) {
	var cut atomic.Bool
	f := fakeboard.Faults{Request: func(n int, enc []byte) fakeboard.Fault {
		return fakeboard.Fault{Drop: cut.Load()}
	}}
	c, b, _ := setup(t, fakeboard.Config{}, f, kp.Options{Heartbeat: 30 * time.Millisecond})
	cut.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for c.State().Faults < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cut.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c.WaitLink(ctx); err != nil {
		t.Fatal(err)
	}
	hellos := applied(b, kp.TypeHello)
	if len(hellos) < 2 {
		t.Fatalf("%d HELLOs", len(hellos))
	}
}

func TestClientHeartbeat(t *testing.T) {
	c, b, _ := setup(t, fakeboard.Config{}, fakeboard.Faults{}, kp.Options{})
	do(t, c, kb(0, 0x04))
	time.Sleep(650 * time.Millisecond)
	pings := applied(b, kp.TypePing)
	if len(pings) < 4 || len(pings) > 8 {
		t.Fatalf("%d PINGs in 650ms", len(pings))
	}
	for i := 1; i < len(pings); i++ {
		if d := pings[i].At.Sub(pings[i-1].At); d < 95*time.Millisecond {
			t.Fatalf("PINGs %v apart", d)
		}
	}
	if s := b.Snapshot(); s.Keys[0] != 0x04 || s.Flags.TimedOut() {
		t.Fatalf("held key lost despite heartbeat: %+v", s)
	}
	// Traffic resets the heartbeat: no PING while requests flow.
	n := len(applied(b, kp.TypePing))
	for range 10 {
		do(t, c, kp.MouseRel(1, 0))
		time.Sleep(20 * time.Millisecond)
	}
	if m := len(applied(b, kp.TypePing)); m != n {
		t.Fatalf("%d PINGs during traffic", m-n)
	}
}

func TestClientSilenceRuleOnAbandon(t *testing.T) {
	clk := &clock{t: time.Unix(1000, 0)}
	c, b, _ := setup(t, fakeboard.Config{Now: clk.Now}, fakeboard.Faults{}, kp.Options{})
	do(t, c, kb(kp.ModLeftCtrl, 0x04))
	do(t, c, kp.MouseButtons(kp.ButtonLeft))
	n := len(b.Received())
	if err := c.Abandon(); err != nil {
		t.Fatal(err)
	}
	if got := len(b.Received()); got != n {
		t.Fatalf("Abandon sent %d requests", got-n)
	}
	clk.Add(400 * time.Millisecond)
	if s := b.Snapshot(); s.Released() {
		t.Fatal("released early")
	}
	clk.Add(100 * time.Millisecond)
	if s := b.Snapshot(); !s.Released() || !s.Flags.TimedOut() {
		t.Fatalf("silence rule did not release: %+v", s)
	}
}

func TestClientClose(t *testing.T) {
	c, b, _ := setup(t, fakeboard.Config{}, fakeboard.Faults{}, kp.Options{})
	do(t, c, kb(kp.ModLeftShift, 0x04, 0x05))
	do(t, c, kp.MouseButtons(kp.ButtonLeft|kp.ButtonRight))
	do(t, c, kp.Consumer(0xCD))
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	log := applied(b)
	tail := log[len(log)-3:]
	if tail[0].Type != kp.TypeKeyboard || !bytes.Equal(tail[0].Payload, make([]byte, 7)) ||
		tail[1].Type != kp.TypeMouseButtons || tail[1].Payload[0] != 0 ||
		tail[2].Type != kp.TypeConsumer || !bytes.Equal(tail[2].Payload, []byte{0, 0}) {
		t.Fatalf("close sent %v", tail)
	}
	if s := b.Snapshot(); !s.Released() {
		t.Fatalf("not released: %+v", s)
	}
	if _, err := c.Do(context.Background(), kp.Ping()); !errors.Is(err, kp.ErrClosed) {
		t.Fatalf("Do after Close: %v", err)
	}
	if err := c.Close(); !errors.Is(err, kp.ErrClosed) {
		t.Fatalf("second Close: %v", err)
	}
}

func TestClientCoalescing(t *testing.T) {
	gate := make(chan struct{})
	reached := make(chan struct{})
	var armed atomic.Bool
	f := fakeboard.Faults{Request: func(n int, enc []byte) fakeboard.Fault {
		if typeOf(enc) == kp.TypeKeyboard && armed.CompareAndSwap(true, false) {
			close(reached)
			<-gate
		}
		return fakeboard.Fault{}
	}}
	c, b, _ := setup(t, fakeboard.Config{}, f, kp.Options{Heartbeat: time.Hour})
	var once sync.Once
	open := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(open) // runs before the client is abandoned
	do(t, c, kp.MouseMode(kp.ModeAbsolute))
	start := len(b.Received())
	armed.Store(true)
	first := make(chan error, 1)
	go func() {
		_, err := c.Do(context.Background(), kb(0, 0x04))
		first <- err
	}()
	<-reached

	queue := []kp.Request{
		kp.MouseAbs(1, 1), kp.MouseAbs(2, 2), // merged to 2,2
		kp.KeyboardRelease(),
		kp.MouseAbs(5, 5), kp.MouseAbs(6, 6), // merged to 6,6
		kp.MouseButtons(kp.ButtonLeft),
		kp.MouseAbs(7, 7),
		kp.MouseMode(kp.ModeRelative),
		kp.MouseRel(1, 1), kp.MouseRel(2, 2), kp.MouseRel(-4, 0), // merged to -1,3
		kp.Wheel(1, 0), kp.Wheel(2, -1), // merged to 3,-1
		kp.MouseButtons(0),
		kp.Consumer(0xCD), kp.Consumer(0),
		kp.Wheel(1, 0),
		kp.MouseRel(30000, 0), kp.MouseRel(30000, 0), // too big to merge
		kp.Wheel(100, 0), kp.Wheel(100, 0), // too big to merge
	}
	var waits []func() (kp.Reply, error)
	for _, r := range queue {
		w, err := c.Enqueue(r)
		if err != nil {
			t.Fatal(err)
		}
		waits = append(waits, w)
	}
	if n := c.QueueLen(); n != 16 {
		t.Fatalf("queue length %d, want 16", n)
	}
	open()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	replies := make([]kp.Reply, len(waits))
	for i, w := range waits {
		r, err := w()
		if err != nil {
			t.Fatal(err)
		}
		if !r.OK() {
			t.Fatalf("%s: %s", queue[i], r.Status)
		}
		replies[i] = r
	}
	if replies[0] != replies[1] || replies[8] != replies[10] {
		t.Fatal("merged callers got different replies")
	}
	want := []kp.Request{
		kb(0, 0x04),
		kp.MouseAbs(2, 2),
		kp.KeyboardRelease(),
		kp.MouseAbs(6, 6),
		kp.MouseButtons(kp.ButtonLeft),
		kp.MouseAbs(7, 7),
		kp.MouseMode(kp.ModeRelative),
		kp.MouseRel(-1, 3),
		kp.Wheel(3, -1),
		kp.MouseButtons(0),
		kp.Consumer(0xCD), kp.Consumer(0),
		kp.Wheel(1, 0),
		kp.MouseRel(30000, 0), kp.MouseRel(30000, 0),
		kp.Wheel(100, 0), kp.Wheel(100, 0),
	}
	got := applied(b)[start:]
	if len(got) != len(want) {
		t.Fatalf("board got %d requests, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].Type != want[i].Type || !bytes.Equal(got[i].Payload, want[i].Payload) {
			t.Fatalf("request %d: %s % x, want %s", i, got[i].Type, got[i].Payload, want[i])
		}
	}
}

func TestClientConcurrentCallers(t *testing.T) {
	c, b, _ := setup(t, fakeboard.Config{}, fakeboard.Faults{}, kp.Options{})
	b.TakeReports()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 40 {
				if _, err := c.Do(context.Background(), kp.MouseRel(1, -1)); err != nil {
					t.Error(err)
					return
				}
				if i%10 == 0 {
					if r, err := c.Do(context.Background(), kb(0, byte(0x04+g))); err != nil || !r.OK() {
						t.Error(err)
						return
					}
				}
				_ = c.State()
			}
		}()
	}
	wg.Wait()
	sx, sy := 0, 0
	for _, r := range b.TakeReports() {
		if r.Kind == fakeboard.KindRelMouse {
			sx += int(int8(r.Data[1]))
			sy += int(int8(r.Data[2]))
		}
	}
	if sx != 320 || sy != -320 {
		t.Fatalf("moved %d,%d, want 320,-320", sx, sy)
	}
}

func TestClientContext(t *testing.T) {
	f := fakeboard.Faults{Request: func(n int, enc []byte) fakeboard.Fault {
		return fakeboard.Fault{Drop: typeOf(enc) == kp.TypeKeyboard}
	}}
	c, b, _ := setup(t, fakeboard.Config{}, f, kp.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	n := len(b.Received())
	if _, err := c.Do(ctx, kp.MouseRel(1, 1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx: %v", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Do(ctx, kb(0, 4)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("Do returned after %v", d)
	}
	for _, r := range b.Received()[n:] {
		if r.Type == kp.TypeMouseRel {
			t.Fatal("request with a cancelled ctx was sent")
		}
	}
}

func TestClientOnChange(t *testing.T) {
	got := make(chan kp.State, 64)
	c, b, _ := setup(t, fakeboard.Config{}, fakeboard.Faults{}, kp.Options{
		OnChange: func(s kp.State) { got <- s },
	})
	b.SetLEDs(kp.LEDCapsLock | kp.LEDNumLock)
	b.SetSOFAge(3)
	deadline := time.After(time.Second)
	for {
		select {
		case s := <-got:
			if s.LEDs() == kp.LEDCapsLock|kp.LEDNumLock && s.SOFAge() == 3 {
				if cs := c.State(); cs.LEDs() != s.LEDs() {
					t.Fatalf("State() %s", cs)
				}
				return
			}
		case <-deadline:
			t.Fatal("no change seen")
		}
	}
}

func TestClientPortClosed(t *testing.T) {
	c, _, conn := setup(t, fakeboard.Config{}, fakeboard.Faults{}, kp.Options{})
	conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := c.Do(ctx, kp.Ping()); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Do on a closed port: %v", err)
	}
}
