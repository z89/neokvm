package main

import (
	"fmt"
	"strconv"
	"strings"

	kp "neokvm/internal/keysproto"
)

// textMaps maps a layout name to the strokes that type each character on a
// target set to that keyboard layout. The maps live in internal/keysproto.
var textMaps = kp.TextMaps

var modNames = map[string]byte{
	"ctrl": kp.ModLeftCtrl, "control": kp.ModLeftCtrl, "lctrl": kp.ModLeftCtrl, "rctrl": kp.ModRightCtrl,
	"shift": kp.ModLeftShift, "lshift": kp.ModLeftShift, "rshift": kp.ModRightShift,
	"alt": kp.ModLeftAlt, "lalt": kp.ModLeftAlt, "option": kp.ModLeftAlt, "ralt": kp.ModRightAlt, "altgr": kp.ModRightAlt,
	"super": kp.ModLeftGUI, "lsuper": kp.ModLeftGUI, "win": kp.ModLeftGUI, "meta": kp.ModLeftGUI,
	"gui": kp.ModLeftGUI, "cmd": kp.ModLeftGUI, "rsuper": kp.ModRightGUI,
}

var keyNames = func() map[string]byte {
	m := map[string]byte{
		"enter": 0x28, "return": 0x28, "esc": 0x29, "escape": 0x29, "backspace": 0x2A,
		"tab": 0x2B, "space": 0x2C, "minus": 0x2D, "equal": 0x2E, "leftbrace": 0x2F,
		"rightbrace": 0x30, "backslash": 0x31, "semicolon": 0x33, "apostrophe": 0x34,
		"quote": 0x34, "grave": 0x35, "backtick": 0x35, "comma": 0x36, "dot": 0x37,
		"period": 0x37, "slash": 0x38, "capslock": 0x39, "printscreen": 0x46,
		"print": 0x46, "prtsc": 0x46, "sysrq": 0x46, "scrolllock": 0x47, "pause": 0x48,
		"break": 0x48, "insert": 0x49, "ins": 0x49, "home": 0x4A, "pageup": 0x4B,
		"pgup": 0x4B, "delete": 0x4C, "del": 0x4C, "end": 0x4D, "pagedown": 0x4E,
		"pgdn": 0x4E, "right": 0x4F, "left": 0x50, "down": 0x51, "up": 0x52,
		"numlock": 0x53, "kpslash": 0x54, "kpasterisk": 0x55, "kpminus": 0x56,
		"kpplus": 0x57, "kpenter": 0x58, "kp0": 0x62, "kpdot": 0x63, "kpdelete": 0x63,
		"compose": 0x65, "menu": 0x65, "application": 0x65, "power": 0x66,
	}
	for i := range 26 {
		m[string(rune('a'+i))] = byte(0x04 + i)
	}
	for i, r := range "1234567890" {
		m[string(r)] = byte(0x1E + i)
	}
	for i := 1; i <= 9; i++ {
		m[fmt.Sprintf("kp%d", i)] = byte(0x58 + i)
	}
	for i := 1; i <= 12; i++ {
		m[fmt.Sprintf("f%d", i)] = byte(0x39 + i)
	}
	for i := 13; i <= 24; i++ {
		m[fmt.Sprintf("f%d", i)] = byte(0x68 + i - 13)
	}
	return m
}()

// keyUsage reads a key name or a 0x usage.
func keyUsage(name string) (byte, error) {
	if u, ok := keyNames[name]; ok {
		return u, nil
	}
	if strings.HasPrefix(name, "0x") {
		v, err := strconv.ParseUint(name[2:], 16, 8)
		if err == nil && v >= 0x04 && v < 0xE0 {
			return byte(v), nil
		}
	}
	return 0, fmt.Errorf("unknown key %q", name)
}

// combo is a keyboard state built from a name such as ctrl+alt+f2.
type combo struct {
	text     string
	mods     byte
	modOrder []byte // the modifiers in the order they were written
	keys     []byte
}

// states returns the key events that press the combination one key at a
// time and release it in the reverse order.
func (c combo) states() ([]kp.KeyState, int) { return kp.ShortcutStates(c.modOrder, c.keys) }

func (c combo) request() kp.Request {
	r, _ := kp.KeyboardKeys(c.mods, c.keys...)
	return r
}

// parseCombo reads a combination and refuses one that section 4 blocks.
func parseCombo(s string) (combo, error) {
	c := combo{text: s}
	if s == "" {
		return c, fmt.Errorf("empty key combination")
	}
	for _, part := range strings.Split(strings.ToLower(s), "+") {
		if m, ok := modNames[part]; ok {
			c.mods |= m
			c.modOrder = append(c.modOrder, m)
			continue
		}
		u, err := keyUsage(part)
		if err != nil {
			return c, fmt.Errorf("%s: %w", s, err)
		}
		c.keys = append(c.keys, u)
	}
	if len(c.keys) > 6 {
		return c, fmt.Errorf("%s: %d keys, the board holds at most 6", s, len(c.keys))
	}
	if why := kp.BlockedKeyboard(c.mods, c.keys); why != "" {
		return c, fmt.Errorf("%s: refused, %s is blocked by guard rule G-1 (use the guarded subcommand)", s, why)
	}
	return c, nil
}

var mediaNames = map[string]uint16{
	"play": 0xCD, "pause": 0xCD, "play-pause": 0xCD, "playpause": 0xCD,
	"next": 0xB5, "prev": 0xB6, "previous": 0xB6, "stop": 0xB7, "eject": 0xB8,
	"mute": 0xE2, "vol-up": 0xE9, "volup": 0xE9, "vol-down": 0xEA, "voldown": 0xEA,
}

func mediaUsage(name string) (uint16, error) {
	name = strings.ToLower(name)
	u, ok := mediaNames[name]
	if !ok {
		if !strings.HasPrefix(name, "0x") {
			return 0, fmt.Errorf("unknown media key %q", name)
		}
		v, err := strconv.ParseUint(name[2:], 16, 16)
		if err != nil || v == 0 {
			return 0, fmt.Errorf("bad usage %q", name)
		}
		u = uint16(v)
	}
	if kp.IsBlockedConsumer(u) {
		return 0, fmt.Errorf("refused, Consumer usage 0x%02X is blocked by guard rule G-1 (use the guarded subcommand)", u)
	}
	return u, nil
}

var buttonNames = map[string]byte{
	"left": kp.ButtonLeft, "right": kp.ButtonRight, "middle": kp.ButtonMiddle,
	"back": kp.ButtonBack, "forward": kp.ButtonForward,
}

var guardedNames = map[string]kp.Action{
	"ctrl-alt-del": kp.ActionCtrlAltDel, "cad": kp.ActionCtrlAltDel,
	"usb-wake": kp.ActionUSBWake, "power": kp.ActionPower, "sleep": kp.ActionSleep,
	"wake": kp.ActionWake, "sysrq": kp.ActionSysRq,
}
