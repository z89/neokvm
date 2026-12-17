package keysproto

import (
	"reflect"
	"testing"
)

func ks(mods byte, keys ...byte) KeyState {
	var k KeyState
	k.Mods = mods
	copy(k.Keys[:], keys)
	return k
}

func TestTextStates(t *testing.T) {
	sh := ModLeftShift
	// "HIa!" : Shift stays down across H and I, comes up before a, goes down for !
	got := TextStates([]Stroke{{sh, 0x0B}, {sh, 0x0C}, {0, 0x04}, {sh, 0x1E}})
	want := []KeyState{
		ks(sh), ks(sh, 0x0B), ks(sh), ks(sh, 0x0C), ks(sh),
		ks(0), ks(0, 0x04), ks(0),
		ks(sh), ks(sh, 0x1E), ks(sh), ks(0),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if TextStates(nil) != nil {
		t.Fatal("no strokes must give no states")
	}
	// every pair of neighbours differs by exactly one key or one modifier bit
	prev := KeyState{}
	for i, s := range got {
		if changes(prev, s) != 1 {
			t.Fatalf("state %d changes %d things", i, changes(prev, s))
		}
		prev = s
	}
	if prev != (KeyState{}) {
		t.Fatal("last state must have every key up")
	}
}

func TestTextStatesTwoModifiers(t *testing.T) {
	both := ModLeftShift | ModRightAlt
	got := TextStates([]Stroke{{both, 0x08}, {ModRightAlt, 0x09}})
	want := []KeyState{
		ks(ModLeftShift), ks(both), ks(both, 0x08), ks(both),
		ks(ModRightAlt), ks(ModRightAlt, 0x09), ks(ModRightAlt), ks(0),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestShortcutStates(t *testing.T) {
	got, pressed := ShortcutStates([]byte{ModLeftCtrl, ModLeftAlt}, []byte{0x3B})
	want := []KeyState{
		ks(ModLeftCtrl), ks(ModLeftCtrl | ModLeftAlt), ks(ModLeftCtrl|ModLeftAlt, 0x3B),
		ks(ModLeftCtrl | ModLeftAlt), ks(ModLeftCtrl), ks(0),
	}
	if !reflect.DeepEqual(got, want) || pressed != 3 {
		t.Fatalf("got %v pressed %d", got, pressed)
	}
	got, pressed = ShortcutStates(nil, []byte{0x04})
	if !reflect.DeepEqual(got, []KeyState{ks(0, 0x04), ks(0)}) || pressed != 1 {
		t.Fatalf("single key: %v pressed %d", got, pressed)
	}
	got, pressed = ShortcutStates([]byte{ModLeftGUI}, nil)
	if !reflect.DeepEqual(got, []KeyState{ks(ModLeftGUI), ks(0)}) || pressed != 1 {
		t.Fatalf("modifier only: %v pressed %d", got, pressed)
	}
	got, _ = ShortcutStates([]byte{ModLeftCtrl, ModLeftCtrl}, []byte{0x04, 0x05})
	if got[len(got)-1] != (KeyState{}) || len(got) != 6 {
		t.Fatalf("repeated modifier: %v", got)
	}
}

func TestBlockedState(t *testing.T) {
	st, _ := ShortcutStates([]byte{ModLeftCtrl, ModLeftAlt}, []byte{UsageDelete})
	if BlockedState(st) != "Control + Alt + Delete" {
		t.Fatalf("got %q", BlockedState(st))
	}
	// blocked only in a middle state: Print Screen pressed while Alt is down
	st, _ = ShortcutStates([]byte{ModLeftAlt}, []byte{UsagePrintScreen, 0x05})
	if BlockedState(st) != "SysRq" {
		t.Fatalf("got %q", BlockedState(st))
	}
	st, _ = ShortcutStates([]byte{ModLeftCtrl, ModLeftAlt}, []byte{0x3B})
	if BlockedState(st) != "" {
		t.Fatalf("ctrl+alt+f2 must pass, got %q", BlockedState(st))
	}
}

func changes(a, b KeyState) int {
	n := 0
	for bit := byte(1); bit != 0; bit <<= 1 {
		if (a.Mods^b.Mods)&bit != 0 {
			n++
		}
	}
	for i := range a.Keys {
		if a.Keys[i] != b.Keys[i] {
			n++
		}
	}
	return n
}
