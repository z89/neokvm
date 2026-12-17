package keysproto

import "fmt"

// HID keyboard usages named by the blocked table and the guarded actions.
const (
	UsageDelete       byte = 0x4C
	UsageKeypadDelete byte = 0x63
	UsagePrintScreen  byte = 0x46
	UsagePower        byte = 0x66
)

const (
	modCtrl = ModLeftCtrl | ModRightCtrl
	modAlt  = ModLeftAlt | ModRightAlt
)

func holds(keys []byte, u byte) bool {
	for _, k := range keys {
		if k == u {
			return true
		}
	}
	return false
}

// BlockedKeyboard returns the name of the section 4 case a keyboard state
// falls under, or "" when it is allowed.
func BlockedKeyboard(mods byte, keys []byte) string {
	switch {
	case mods&modCtrl != 0 && mods&modAlt != 0 && (holds(keys, UsageDelete) || holds(keys, UsageKeypadDelete)):
		return "Control + Alt + Delete"
	case mods&modAlt != 0 && holds(keys, UsagePrintScreen):
		return "SysRq"
	case holds(keys, UsagePower):
		return "Power key"
	}
	return ""
}

// IsBlockedKeyboard reports whether section 4 blocks a keyboard state.
func IsBlockedKeyboard(mods byte, keys []byte) bool { return BlockedKeyboard(mods, keys) != "" }

// IsBlockedConsumer reports whether section 4 blocks a Consumer usage
// (0x30 to 0x34: Power, Reset, Sleep, Sleep After, Sleep Mode).
func IsBlockedConsumer(usage uint16) bool { return usage >= 0x30 && usage <= 0x34 }

// IsBlocked reports whether a request is one section 4 blocks.
func IsBlocked(r Request) bool {
	switch r.Type {
	case TypeKeyboard:
		return len(r.Payload) == 7 && IsBlockedKeyboard(r.Payload[0], r.Payload[1:])
	case TypeConsumer:
		return len(r.Payload) == 2 && IsBlockedConsumer(uint16(r.Payload[0])|uint16(r.Payload[1])<<8)
	}
	return false
}

// BlockedCase is one request the board must answer BLOCKED.
type BlockedCase struct {
	Name    string
	Request Request
}

// BlockedCases lists every blocked case of section 4: both Control keys
// with both Alt keys and both Delete keys, SysRq with either Alt, the Power
// key, a blocked key in the last place, and every blocked Consumer usage.
func BlockedCases() []BlockedCase {
	var cs []BlockedCase
	kb := func(name string, mods byte, keys ...byte) {
		r, err := KeyboardKeys(mods, keys...)
		if err != nil {
			panic(err)
		}
		cs = append(cs, BlockedCase{Name: name, Request: r})
	}
	ctrls := []struct {
		n string
		m byte
	}{{"lctrl", ModLeftCtrl}, {"rctrl", ModRightCtrl}}
	alts := []struct {
		n string
		m byte
	}{{"lalt", ModLeftAlt}, {"ralt", ModRightAlt}}
	dels := []struct {
		n string
		u byte
	}{{"delete", UsageDelete}, {"kp-delete", UsageKeypadDelete}}
	for _, c := range ctrls {
		for _, a := range alts {
			for _, d := range dels {
				kb(fmt.Sprintf("%s+%s+%s", c.n, a.n, d.n), c.m|a.m, d.u)
			}
		}
	}
	kb("lctrl+lalt+lshift+delete", ModLeftCtrl|ModLeftAlt|ModLeftShift, UsageDelete)
	kb("lctrl+lalt+delete in place 6", ModLeftCtrl|ModLeftAlt, 0x04, 0x05, 0x06, 0x07, 0x08, UsageDelete)
	for _, a := range alts {
		kb(a.n+"+printscreen", a.m, UsagePrintScreen)
	}
	kb("lalt+printscreen+b", ModLeftAlt, UsagePrintScreen, 0x05)
	kb("ralt+printscreen+b in place 6", ModRightAlt, 0x04, 0x06, 0x07, 0x08, 0x05, UsagePrintScreen)
	kb("power", 0, UsagePower)
	kb("lshift+power", ModLeftShift, UsagePower)
	kb("power in place 6", 0, 0x04, 0x05, 0x06, 0x07, 0x08, UsagePower)
	names := []string{"Power", "Reset", "Sleep", "Sleep After", "Sleep Mode"}
	for i, n := range names {
		u := uint16(0x30 + i)
		cs = append(cs, BlockedCase{Name: fmt.Sprintf("consumer 0x%02X %s", u, n), Request: Consumer(u)})
	}
	return cs
}
