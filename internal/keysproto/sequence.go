package keysproto

import "time"

// Key event timing. The values are the ones PiKVM uses: no pause between the
// events of pasted text, 20 ms before every event when the slow option is on,
// 50 ms before every event of a shortcut, and an upper bound of 5 s.
const (
	TypeDelayFast = 0
	TypeDelaySlow = 20 * time.Millisecond
	ShortcutDelay = 50 * time.Millisecond
	MaxKeyDelay   = 5 * time.Second
)

// Stroke is one key press that types a character: the modifiers that must be
// down and the usage code of the key.
type Stroke struct {
	Mods  byte
	Usage byte
}

// KeyState is one full keyboard state. A sequence of states is sent one
// KEYBOARD request each, so the target sees one key event at a time.
type KeyState struct {
	Mods byte
	Keys [6]byte
}

// Request builds the KEYBOARD request for the state.
func (k KeyState) Request() Request { return Keyboard(k.Mods, k.Keys) }

// TextStates returns the keyboard states that type strokes, one key event per
// state. A modifier goes down as its own event before the key that needs it,
// stays down across following strokes that need it and comes up as its own
// event when a stroke does not need it. The last state has every key up.
func TextStates(strokes []Stroke) []KeyState {
	var out []KeyState
	var held byte
	setMods := func(want byte) {
		for bit := byte(1); bit != 0; bit <<= 1 {
			if (held^want)&bit != 0 {
				held ^= bit
				out = append(out, KeyState{Mods: held})
			}
		}
	}
	for _, st := range strokes {
		setMods(st.Mods)
		out = append(out, KeyState{Mods: held, Keys: [6]byte{st.Usage}}, KeyState{Mods: held})
	}
	setMods(0)
	return out
}

// ShortcutStates returns the keyboard states that press a combination one key
// at a time and release it in the reverse order: the modifiers in the order
// given, then the keys, then the keys back up, then the modifiers. mods holds
// one modifier bit per entry. At most six keys are used. pressed is the number
// of states that press, so a caller can hold the full combination after
// states[pressed-1].
func ShortcutStates(mods []byte, keys []byte) (states []KeyState, pressed int) {
	if len(keys) > 6 {
		keys = keys[:6]
	}
	var cur KeyState
	for _, m := range mods {
		if cur.Mods&m == m {
			continue
		}
		cur.Mods |= m
		states = append(states, cur)
	}
	for i, k := range keys {
		cur.Keys[i] = k
		states = append(states, cur)
	}
	pressed = len(states)
	for i := len(keys) - 1; i >= 0; i-- {
		cur.Keys[i] = 0
		states = append(states, cur)
	}
	for i := len(mods) - 1; i >= 0; i-- {
		if cur.Mods&mods[i] == 0 {
			continue
		}
		cur.Mods &^= mods[i]
		states = append(states, cur)
	}
	if pressed == 0 || states[len(states)-1] != (KeyState{}) {
		states = append(states, KeyState{})
	}
	return states, pressed
}

// BlockedState returns the name of the section 4 case the first blocked state
// of a sequence falls under, or "" when every state is allowed.
func BlockedState(states []KeyState) string {
	for _, s := range states {
		if why := BlockedKeyboard(s.Mods, s.Keys[:]); why != "" {
			return why
		}
	}
	return ""
}
