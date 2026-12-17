package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	kp "neokvm/internal/keysproto"
	"neokvm/internal/keysproto/fakeboard"
)

// TestTypeSlowTarget types a long text to a target that reads the keyboard
// every 4ms. The queue fills, BUSY is answered and sent again, and keysctl
// exits 0 only after the target has read every state, in order.
func TestTypeSlowTarget(t *testing.T) {
	b := fakeboard.New(fakeboard.Config{CollectEvery: 4 * time.Millisecond})
	text := "The Quick Brown Fox Jumps Over The Lazy Dog, 0123456789 times!"
	r := runWith(t, b, fakeboard.Faults{}, "type", text)
	if r.code != 0 {
		t.Fatalf("exit %d\n%s%s", r.code, r.out, r.err)
	}
	if r.err != "" {
		t.Fatalf("stderr %q", r.err)
	}
	var strokes []kp.Stroke
	for _, c := range text {
		strokes = append(strokes, textMaps["us"][c])
	}
	states := kp.TextStates(strokes)
	if len(states) <= fakeboard.QueueLen+1 {
		t.Fatalf("only %d states, the queue never fills", len(states))
	}
	kbd := reportsOf(b, fakeboard.KindKeyboard)
	if len(kbd) != len(states) {
		t.Fatalf("%d keyboard reports, want %d", len(kbd), len(states))
	}
	for i, st := range states {
		want := append([]byte{st.Mods, 0}, st.Keys[:]...)
		if !bytes.Equal(kbd[i], want) {
			t.Fatalf("report %d differs from state %d", i, i)
		}
	}
	busy := 0
	for _, x := range b.Received() {
		if x.Type == kp.TypeKeyboard && x.Status == kp.StatusBusy {
			busy++
		}
	}
	if busy == 0 {
		t.Fatal("no BUSY answered, the test does not show flow control")
	}
	if !strings.Contains(finalLine(t, r), "queued=0") {
		t.Fatal(r.out)
	}
}

// TestDrainTimeoutFails runs against a target that never reads, so the
// events never leave the queue and keysctl must not report success.
func TestDrainTimeoutFails(t *testing.T) {
	old := drainTimeout
	drainTimeout = 50 * time.Millisecond
	t.Cleanup(func() { drainTimeout = old })
	b := fakeboard.New(fakeboard.Config{ManualCollect: true})
	r := runWith(t, b, fakeboard.Faults{}, "key", "a")
	if r.code != 1 || !strings.Contains(r.err, "has not collected") || strings.Contains(r.out, "pressed a") {
		t.Fatalf("exit %d\n%s%s", r.code, r.out, r.err)
	}
}

// TestKeyHoldDrainsFirst checks that the hold of key --hold counts from
// the moment the target has read the press.
func TestKeyHoldDrainsFirst(t *testing.T) {
	b := fakeboard.New(fakeboard.Config{CollectEvery: 20 * time.Millisecond})
	r := runWith(t, b, fakeboard.Faults{}, "key", "--hold", "100ms", "--key-delay", "0", "ctrl+c")
	if r.code != 0 {
		t.Fatalf("exit %d %s", r.code, r.err)
	}
	var press, release time.Time
	for _, rp := range b.Reports() {
		if rp.Kind != fakeboard.KindKeyboard {
			continue
		}
		if rp.Data[2] == 0x06 {
			press = rp.At
		} else if !press.IsZero() && release.IsZero() {
			release = rp.At
		}
	}
	if press.IsZero() || release.IsZero() {
		t.Fatal("no press and release")
	}
	if d := release.Sub(press); d < 100*time.Millisecond {
		t.Fatalf("target saw the key held %s, want at least 100ms", d)
	}
}

func TestProtocolWarning(t *testing.T) {
	var out, errb bytes.Buffer
	code := run(context.Background(), []string{"status"}, &out, &errb, func(string) (io.ReadWriteCloser, error) {
		return newOKConn(), nil
	})
	want := "keysctl: warning: the board speaks protocol version 1, keysctl speaks version 2\n"
	if code != 0 || errb.String() != want {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	r := runWith(t, fakeboard.New(fakeboard.Config{}), fakeboard.Faults{}, "status")
	if r.code != 0 || r.err != "" {
		t.Fatalf("version 2 board: exit %d, stderr %q", r.code, r.err)
	}
}
