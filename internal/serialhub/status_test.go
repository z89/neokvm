package serialhub

import (
	"sync/atomic"
	"testing"
	"time"
)

// Every change Status, LogState or LinesState can report calls OnStatus.
func TestOnStatusCalledOnEveryChange(t *testing.T) {
	old := linePoll
	linePoll = 2 * time.Millisecond
	defer func() { linePoll = old }()
	lp := &linePort{fakePort: newFakePort(), l: Lines{CTS: true}}
	h := newTestHub("/dev/fake0", func(string, int) (Port, error) { return lp, nil })
	var n atomic.Int64
	h.OnStatus = func() { n.Add(1) }
	rose := func(what string, f func(), done func() bool) {
		t.Helper()
		before := n.Load()
		f()
		deadline := time.Now().Add(5 * time.Second)
		for !done() {
			if time.Now().After(deadline) {
				t.Fatalf("%s: change not seen", what)
			}
			time.Sleep(2 * time.Millisecond)
		}
		if n.Load() <= before {
			t.Fatalf("%s: hook not called", what)
		}
	}
	always := func() bool { return true }
	rose("history on", func() {
		if err := h.EnableHistory(t.TempDir(), testMarks); err != nil {
			t.Fatal(err)
		}
	}, always)
	c := NewClient()
	rose("join and open", func() { _ = h.Join(c) }, func() bool { st, _ := h.Status(); return st == StateOpen })
	for deadline := time.Now().Add(5 * time.Second); h.LinesState() == ""; time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("lines never known")
		}
	}
	rose("lines change", func() { lp.set(Lines{DSR: true}) }, func() bool {
		return h.LinesState() == "control lines: CTS off, DSR on, DCD off, RI off"
	})
	rose("log starts", func() { emitWait(t, h, lp.fakePort, bootLine) }, always)
	rose("power off", func() { h.SetPower(false, "test") }, always)
	rose("leave and close port", func() { h.Leave(c) }, func() bool { st, _ := h.Status(); return st != StateOpen })
	rose("close", h.Close, always)
}

// A nil hook is skipped.
func TestOnStatusNil(t *testing.T) {
	o := &fakeOpener{}
	h := newTestHub("/dev/fake0", o.open)
	c := NewClient()
	if err := h.Join(c); err != nil {
		t.Fatal(err)
	}
	h.SetPower(true, "test")
	h.Leave(c)
	h.Close()
}
