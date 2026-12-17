package video

import (
	"context"
	"errors"
	"testing"
)

// While one capture card action holds the gate, the other is refused before
// it touches anything, and both work again once the gate is free.
func TestCardGateSharedByBothActions(t *testing.T) {
	gate := &CardGate{}
	wrote := false
	pc := &PowerCycler{Device: "/dev/video0", SysRoot: t.TempDir(), Gate: gate,
		write: func(string, string) error { wrote = true; return nil }}
	rp := &Replugger{Device: "/dev/video0", SysRoot: t.TempDir(), Gate: gate}

	if !gate.enter() {
		t.Fatal("free gate refused")
	}
	if _, err := pc.Cycle(context.Background()); !errors.Is(err, ErrCardBusy) {
		t.Fatalf("Cycle with gate held: %v, want ErrCardBusy", err)
	}
	if _, err := rp.Replug(); !errors.Is(err, ErrCardBusy) {
		t.Fatalf("Replug with gate held: %v, want ErrCardBusy", err)
	}
	if wrote {
		t.Fatal("a refused action wrote to the socket")
	}
	gate.leave()

	// Gate free: both get past it and fail later, on the empty sysfs tree.
	if _, err := pc.Cycle(context.Background()); err == nil || errors.Is(err, ErrCardBusy) {
		t.Fatalf("Cycle with gate free: %v", err)
	}
	if _, err := rp.Replug(); err == nil || errors.Is(err, ErrCardBusy) {
		t.Fatalf("Replug with gate free: %v", err)
	}
	if !gate.enter() {
		t.Fatal("gate still held after both actions returned")
	}
	gate.leave()

	var none *CardGate
	if !none.enter() {
		t.Fatal("nil gate refused")
	}
	none.leave()
}
