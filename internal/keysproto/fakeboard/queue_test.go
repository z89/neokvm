package fakeboard

import (
	"testing"
	"time"

	kp "neokvm/internal/keysproto"
)

// keyboardReports returns the keyboard reports among reps.
func keyboardReports(reps []Report) []Report {
	var out []Report
	for _, r := range reps {
		if r.Kind == KindKeyboard {
			out = append(out, r)
		}
	}
	return out
}

// TestQueueSlowTarget sends 65 states at once to a target that reads the
// keyboard every 8ms. Every state reaches it as its own report, in order.
func TestQueueSlowTarget(t *testing.T) {
	r := newRig(t, Config{CollectEvery: 8 * time.Millisecond})
	r.send(kp.Hello())
	for i := range 65 {
		rep := r.want(kb(0, byte(0x04+i%26)), kp.StatusOK)
		if want := byte(i + 1); rep.Queued != want {
			t.Fatalf("state %d: queued %d, want %d", i, rep.Queued, want)
		}
	}
	// One report waits and the queue holds 64 events, so the 66th state
	// has no room, nor has a release.
	if rep := r.want(kb(0, 0x1E), kp.StatusBusy); rep.Queued != 65 {
		t.Fatalf("queued %d when full", rep.Queued)
	}
	if rep := r.want(kp.KeyboardRelease(), kp.StatusBusy); rep.Queued != 65 {
		t.Fatalf("release on a full queue: queued %d", rep.Queued)
	}
	for range 65 {
		r.clk.Add(8 * time.Millisecond)
		r.send(kp.Ping())
	}
	if rep := r.send(kp.Ping()); rep.Queued != 0 {
		t.Fatalf("queued %d after 65 reads", rep.Queued)
	}
	reps := keyboardReports(r.b.TakeReports())
	if len(reps) != 65 {
		t.Fatalf("%d keyboard reports, want 65", len(reps))
	}
	for i, rp := range reps {
		if rp.Data[2] != byte(0x04+i%26) {
			t.Fatalf("report %d holds 0x%02x", i, rp.Data[2])
		}
		if i > 0 && rp.At.Sub(reps[i-1].At) != 8*time.Millisecond {
			t.Fatalf("report %d read %s after the one before", i, rp.At.Sub(reps[i-1].At))
		}
	}
}

func TestQueueMergesMovement(t *testing.T) {
	r := newRig(t, Config{ManualCollect: true})
	r.send(kp.Hello())
	r.want(kp.MouseRel(10, 0), kp.StatusOK) // applied, its report waits
	r.want(kp.MouseRel(100, 1), kp.StatusOK)
	r.want(kp.MouseRel(100, 2), kp.StatusOK) // added to the waiting MOUSE_REL
	r.want(kp.Wheel(1, 0), kp.StatusOK)
	if rep := r.want(kp.Wheel(2, -1), kp.StatusOK); rep.Queued != 3 {
		t.Fatalf("queued %d, want 3 (2 waiting, 1 not collected)", rep.Queued)
	}
	r.want(kp.MouseButtons(kp.ButtonLeft), kp.StatusOK)
	// MOUSE_REL after another kind takes a new place.
	if rep := r.want(kp.MouseRel(1, 1), kp.StatusOK); rep.Queued != 5 {
		t.Fatalf("queued %d, want 5", rep.Queued)
	}
	for r.b.Collect() > 0 {
	}
	var got [][]byte
	for _, rp := range r.b.TakeReports() {
		got = append(got, rp.Data)
	}
	want := [][]byte{
		{0, 10, 0, 0, 0},
		{0, 127, 3, 0, 0}, {0, 73, 0, 0, 0}, // 200, 3 in steps of 127
		{0, 0, 0, 3, 0xFF},
		{1, 0, 0, 0, 0},
		{1, 1, 1, 0, 0},
	}
	if len(got) != len(want) {
		t.Fatalf("reports % x, want % x", got, want)
	}
	for i := range want {
		if string(got[i]) != string(want[i]) {
			t.Fatalf("report %d % x, want % x", i, got[i], want[i])
		}
	}
}

func TestQueueMergesAbsoluteAndHoldsSums(t *testing.T) {
	r := newRig(t, Config{ManualCollect: true})
	r.send(kp.Hello())
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusOK)
	r.want(kp.MouseAbs(1, 1), kp.StatusOK)
	r.want(kp.MouseAbs(2, 2), kp.StatusOK)
	if rep := r.want(kp.MouseAbs(300, 400), kp.StatusOK); rep.Queued != 2 {
		t.Fatalf("queued %d, want 2", rep.Queued)
	}
	for r.b.Collect() > 0 {
	}
	if s := r.b.Snapshot(); s.X != 300 || s.Y != 400 {
		t.Fatalf("position %d,%d", s.X, s.Y)
	}
	if n := len(r.b.TakeReports()); n != 2 {
		t.Fatalf("%d reports, want 2", n)
	}
	r.want(kp.MouseMode(kp.ModeRelative), kp.StatusOK)
	r.want(kp.MouseRel(1, 0), kp.StatusOK)
	for range 10 {
		r.want(kp.MouseRel(32767, -32768), kp.StatusOK)
	}
	r.b.mu.Lock()
	e := r.b.queue[0]
	r.b.mu.Unlock()
	if e.x != SumLimit || e.y != -SumLimit {
		t.Fatalf("sum %d,%d, want held at %d", e.x, e.y, SumLimit)
	}
}

func TestQueueBusyForModeAndGuarded(t *testing.T) {
	r := newRig(t, Config{ManualCollect: true})
	r.send(kp.Hello())
	r.want(kb(0, 0x04), kp.StatusOK)
	r.want(kp.KeyboardRelease(), kp.StatusOK)
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusBusy)
	r.want(kp.Guarded(kp.ActionCtrlAltDel, 0), kp.StatusBusy)
	// Bad arguments still come first.
	r.want(kp.Request{Type: kp.TypeGuarded, Payload: []byte{1, 0, 0}}, kp.StatusBadArg)
	r.want(kp.MouseMode(7), kp.StatusBadArg)
	r.b.Collect()
	if q := r.b.Queued(); q != 1 {
		t.Fatalf("queued %d, want 1", q)
	}
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusBusy)
	r.b.Collect()
	r.want(kp.MouseMode(kp.ModeAbsolute), kp.StatusOK)
	r.want(kp.Guarded(kp.ActionCtrlAltDel, 0), kp.StatusOK)
}

func TestQueueEmptied(t *testing.T) {
	fill := func(r *rig) {
		r.t.Helper()
		r.send(kp.Hello())
		for r.b.Collect() > 0 {
		}
		for i := range 5 {
			r.want(kb(0, byte(0x04+i)), kp.StatusOK)
		}
		if q := r.b.Queued(); q != 5 {
			r.t.Fatalf("queued %d, want 5", q)
		}
	}
	for _, tc := range []struct {
		name string
		do   func(r *rig)
	}{
		{"HELLO", func(r *rig) { r.send(kp.Hello()) }},
		{"silence", func(r *rig) { r.clk.Add(SilenceTimeout) }},
		{"layout", func(r *rig) { r.want(kp.USBLayout(kp.LayoutSimple), kp.StatusOK) }},
		{"reconnect", func(r *rig) { r.want(kp.USBReconnect(), kp.StatusOK) }},
		{"bus reset", func(r *rig) { r.b.BusReset() }},
		{"unconfigured", func(r *rig) { r.b.SetConfigured(false) }},
		{"suspended", func(r *rig) { r.b.SetSuspended(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, Config{ManualCollect: true})
			fill(r)
			tc.do(r)
			for r.b.Collect() > 0 {
			}
			r.b.mu.Lock()
			n := len(r.b.queue)
			r.b.mu.Unlock()
			if n != 0 {
				t.Fatalf("%d events still waiting", n)
			}
			for _, rp := range keyboardReports(r.b.TakeReports()) {
				if rp.Data[2] > 0x04 {
					t.Fatalf("a dropped event reached the target: % x", rp.Data)
				}
			}
			s := r.b.Snapshot()
			// A suspended bus keeps the stored state, the other cases release.
			if s.Queued != 0 || tc.name != "suspended" && (s.Mods != 0 || s.Keys != [6]byte{}) {
				t.Fatalf("after %s: %+v", tc.name, s)
			}
		})
	}
}

// TestQueueNotReady checks that input is refused while the target is not
// ready and that a release is applied at once.
func TestQueueNotReady(t *testing.T) {
	r := newRig(t, Config{ManualCollect: true})
	r.send(kp.Hello())
	r.b.SetSuspended(true)
	if rep := r.want(kb(0, 0x04), kp.StatusNotReady); rep.Queued != 0 {
		t.Fatalf("queued %d", rep.Queued)
	}
	if rep := r.want(kp.KeyboardRelease(), kp.StatusOK); rep.Queued != 0 {
		t.Fatalf("release while suspended: queued %d", rep.Queued)
	}
}
