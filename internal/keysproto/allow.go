package keysproto

// The allow lists below are the server side limit on what a web page may
// send as plain input. They are narrower than the board's own range check
// on purpose. Operating systems map some rarely used usages onto keys that
// end a session (for example Keyboard Clear 0x9C and Keypad Clear 0xD8 are
// Delete on one common system, and Consumer Eject 0xB8 with modifiers
// restarts another). A page has no reason to send a usage no physical
// keyboard key produces, so anything outside these lists is refused before
// it reaches the board. The blocked table of section 4 still applies on
// top of this.

// AllowedKeyboardUsage reports whether a page may send this HID keyboard
// usage in the keys of a keyboard state. 0 is an empty place.
func AllowedKeyboardUsage(u byte) bool {
	switch {
	case u == 0:
		return true
	case u >= 0x04 && u <= 0x65: // letters to Menu, the main block of every layout
		return true
	case u >= 0x67 && u <= 0x73: // keypad equals, F13 to F24
		return true
	case u == 0x75, u == 0x77: // Help, Select
		return true
	case u >= 0x79 && u <= 0x7E: // Again, Undo, Cut, Copy, Paste, Find
		return true
	case u == 0x85: // keypad comma
		return true
	case u >= 0x87 && u <= 0x8B: // International 1 to 5
		return true
	case u >= 0x90 && u <= 0x94: // Language 1 to 5
		return true
	case u == 0xB6, u == 0xB7: // keypad left and right parenthesis
		return true
	}
	return false
}

// AllowedKeyboardKeys reports whether every key of a keyboard state is on
// the allow list. When one is not, it returns that usage.
func AllowedKeyboardKeys(keys []byte) (bad byte, ok bool) {
	for _, k := range keys {
		if !AllowedKeyboardUsage(k) {
			return k, false
		}
	}
	return 0, true
}

// AllowedConsumerUsage reports whether a page may send this Consumer usage.
// 0 is the release.
func AllowedConsumerUsage(u uint16) bool {
	switch u {
	case 0,
		0xB5, // Scan Next Track
		0xB6, // Scan Previous Track
		0xB7, // Stop
		0xCD, // Play or Pause
		0xE2, // Mute
		0xE9, // Volume Increment
		0xEA: // Volume Decrement
		return true
	}
	return false
}
