package keysproto

import "testing"

func TestAllowedKeyboardUsage(t *testing.T) {
	allowed := []byte{0, 0x04, 0x1D, 0x27, 0x28, 0x39, 0x46, 0x4C, 0x63, 0x64, 0x65,
		0x67, 0x68, 0x73, 0x75, 0x77, 0x79, 0x7E, 0x85, 0x87, 0x8B, 0x90, 0x94, 0xB6, 0xB7}
	for _, u := range allowed {
		if !AllowedKeyboardUsage(u) {
			t.Errorf("usage 0x%02X should be allowed", u)
		}
	}
	refused := []byte{0x01, 0x02, 0x03,
		0x66,       // Keyboard Power
		0x74, 0x76, // Execute, Menu
		0x78,             // Stop
		0x7F, 0x80, 0x81, // Mute, Volume Up, Volume Down
		0x86,       // keypad equals sign (AS/400)
		0x8C,       // International 6
		0x95,       // Language 6
		0x9A,       // SysReq or Attention
		0x9C,       // Keyboard Clear, Delete on Linux
		0xA4,       // ExSel
		0xD8,       // Keypad Clear, Delete on Linux
		0xDD, 0xDF, // end of the keypad block
		0xE0, 0xE7, // modifiers do not belong in keys
		0xE8, 0xF8, 0xFF,
	}
	for _, u := range refused {
		if AllowedKeyboardUsage(u) {
			t.Errorf("usage 0x%02X should be refused", u)
		}
	}
}

func TestAllowedKeyboardKeys(t *testing.T) {
	if bad, ok := AllowedKeyboardKeys([]byte{0x04, 0, 0, 0, 0, 0}); !ok || bad != 0 {
		t.Errorf("plain A refused, bad 0x%02X", bad)
	}
	if bad, ok := AllowedKeyboardKeys([]byte{0x04, 0x05, 0x06, 0x07, 0x08, 0x9C}); ok || bad != 0x9C {
		t.Errorf("0x9C in place 6: ok %v bad 0x%02X", ok, bad)
	}
	if bad, ok := AllowedKeyboardKeys([]byte{0xD8}); ok || bad != 0xD8 {
		t.Errorf("0xD8: ok %v bad 0x%02X", ok, bad)
	}
}

// Every blocked usage of section 4 that is a single key must also be off
// the allow list or be caught by the blocked table, so the two never
// disagree in the unsafe direction.
func TestAllowListAgainstBlockedTable(t *testing.T) {
	if AllowedKeyboardUsage(UsagePower) {
		t.Error("the Power key must not be on the allow list")
	}
	for u := uint16(0x30); u <= 0x34; u++ {
		if AllowedConsumerUsage(u) {
			t.Errorf("blocked Consumer usage 0x%02X is on the allow list", u)
		}
	}
}

func TestAllowedConsumerUsage(t *testing.T) {
	for _, u := range []uint16{0, 0xB5, 0xB6, 0xB7, 0xCD, 0xE2, 0xE9, 0xEA} {
		if !AllowedConsumerUsage(u) {
			t.Errorf("Consumer usage 0x%X should be allowed", u)
		}
	}
	for _, u := range []uint16{0x30, 0x31, 0x32, 0x33, 0x34, 0xB8, 0x19C, 0x1A6, 0x221, 0x223, 0x6F, 0x70, 0xFFFF} {
		if AllowedConsumerUsage(u) {
			t.Errorf("Consumer usage 0x%X should be refused", u)
		}
	}
}
