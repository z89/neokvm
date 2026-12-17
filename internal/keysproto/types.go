package keysproto

import (
	"encoding/binary"
	"fmt"
	"strings"
)

// Type is the first byte of a frame.
type Type byte

// Request and reply types from section 3 and 7 of docs/keys-protocol.md.
const (
	TypePing         Type = 0x01
	TypeHello        Type = 0x02
	TypeKeyboard     Type = 0x10
	TypeMouseButtons Type = 0x11
	TypeMouseAbs     Type = 0x12
	TypeMouseRel     Type = 0x13
	TypeWheel        Type = 0x14
	TypeConsumer     Type = 0x15
	TypeMouseMode    Type = 0x16
	TypeGuarded      Type = 0x20
	TypeUSBLayout    Type = 0x30
	TypeUSBReconnect Type = 0x31
	TypeUpdateMode   Type = 0x3F
	TypeReply        Type = 0x80
)

var typeNames = map[Type]string{
	TypePing: "PING", TypeHello: "HELLO", TypeKeyboard: "KEYBOARD",
	TypeMouseButtons: "MOUSE_BUTTONS", TypeMouseAbs: "MOUSE_ABS",
	TypeMouseRel: "MOUSE_REL", TypeWheel: "WHEEL", TypeConsumer: "CONSUMER",
	TypeMouseMode: "MOUSE_MODE", TypeGuarded: "GUARDED",
	TypeUSBLayout: "USB_LAYOUT", TypeUSBReconnect: "USB_RECONNECT",
	TypeUpdateMode: "UPDATE_MODE", TypeReply: "REPLY",
}

func (t Type) String() string {
	if n, ok := typeNames[t]; ok {
		return n
	}
	return fmt.Sprintf("TYPE_0x%02X", byte(t))
}

// IsRequest reports whether t is a request type the board knows.
func (t Type) IsRequest() bool {
	_, ok := typeNames[t]
	return ok && t != TypeReply
}

// IsInput reports whether t is one of the input requests 0x10 to 0x16.
func (t Type) IsInput() bool { return t >= TypeKeyboard && t <= TypeMouseMode }

// PayloadLen is the payload length the contract gives for a request type,
// or -1 when the type has no fixed length (UPDATE_MODE is reserved).
func (t Type) PayloadLen() int {
	switch t {
	case TypePing, TypeHello, TypeUSBReconnect:
		return 0
	case TypeKeyboard:
		return 7
	case TypeMouseButtons, TypeMouseMode, TypeUSBLayout:
		return 1
	case TypeMouseAbs, TypeMouseRel:
		return 4
	case TypeWheel, TypeConsumer:
		return 2
	case TypeGuarded:
		return 3
	}
	return -1
}

// Status is the first reply byte.
type Status byte

// Reply status values (section 7).
const (
	StatusOK          Status = 0
	StatusBlocked     Status = 1
	StatusBadArg      Status = 2
	StatusUnsupported Status = 3
	StatusNotReady    Status = 4
	StatusBusy        Status = 5
)

var statusNames = [...]string{"OK", "BLOCKED", "BAD_ARG", "UNSUPPORTED", "NOT_READY", "BUSY"}

func (s Status) String() string {
	if int(s) < len(statusNames) {
		return statusNames[s]
	}
	return fmt.Sprintf("STATUS_%d", byte(s))
}

// Flags is the reply flag byte.
type Flags byte

// Reply flags (section 7).
const (
	FlagConfigured  Flags = 1 << 0
	FlagSuspended   Flags = 1 << 1
	FlagWakeAllowed Flags = 1 << 2
	FlagKbdBoot     Flags = 1 << 3
	FlagFresh       Flags = 1 << 4
	FlagSimple      Flags = 1 << 5
	FlagTimedOut    Flags = 1 << 6
	FlagBusy        Flags = 1 << 7
)

var flagNames = [...]string{"CONFIGURED", "SUSPENDED", "WAKE_ALLOWED", "KBD_BOOT", "FRESH", "SIMPLE", "TIMED_OUT", "BUSY"}

// Has reports whether every bit of g is set.
func (f Flags) Has(g Flags) bool { return f&g == g }

func (f Flags) Configured() bool  { return f.Has(FlagConfigured) }
func (f Flags) Suspended() bool   { return f.Has(FlagSuspended) }
func (f Flags) WakeAllowed() bool { return f.Has(FlagWakeAllowed) }
func (f Flags) KbdBoot() bool     { return f.Has(FlagKbdBoot) }
func (f Flags) Fresh() bool       { return f.Has(FlagFresh) }
func (f Flags) Simple() bool      { return f.Has(FlagSimple) }
func (f Flags) TimedOut() bool    { return f.Has(FlagTimedOut) }
func (f Flags) Busy() bool        { return f.Has(FlagBusy) }

func (f Flags) String() string {
	var parts []string
	for i, n := range flagNames {
		if f&(1<<i) != 0 {
			parts = append(parts, n)
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, "|")
}

// LEDs is the lock light byte from the target.
type LEDs byte

// Lock lights (section 7).
const (
	LEDNumLock    LEDs = 1 << 0
	LEDCapsLock   LEDs = 1 << 1
	LEDScrollLock LEDs = 1 << 2
	LEDCompose    LEDs = 1 << 3
	LEDKana       LEDs = 1 << 4
)

var ledNames = [...]string{"NUM", "CAPS", "SCROLL", "COMPOSE", "KANA"}

func (l LEDs) String() string {
	var parts []string
	for i, n := range ledNames {
		if l&(1<<i) != 0 {
			parts = append(parts, n)
		}
	}
	if extra := l &^ 0x1F; extra != 0 {
		parts = append(parts, fmt.Sprintf("0x%02X", byte(extra)))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, "|")
}

// Mode is the mouse mode.
type Mode byte

const (
	ModeRelative Mode = 0
	ModeAbsolute Mode = 1
)

func (m Mode) String() string {
	switch m {
	case ModeRelative:
		return "relative"
	case ModeAbsolute:
		return "absolute"
	}
	return fmt.Sprintf("mode_%d", byte(m))
}

// Layout is the USB layout (section 6).
type Layout byte

const (
	LayoutFull   Layout = 0
	LayoutSimple Layout = 1
)

func (l Layout) String() string {
	switch l {
	case LayoutFull:
		return "full"
	case LayoutSimple:
		return "simple"
	}
	return fmt.Sprintf("layout_%d", byte(l))
}

// Action is a guarded action (section 5).
type Action byte

const (
	ActionCtrlAltDel Action = 1
	ActionUSBWake    Action = 2
	ActionPower      Action = 3
	ActionSleep      Action = 4
	ActionWake       Action = 5
	ActionSysRq      Action = 6
)

func (a Action) String() string {
	switch a {
	case ActionCtrlAltDel:
		return "ctrl-alt-del"
	case ActionUSBWake:
		return "usb-wake"
	case ActionPower:
		return "power"
	case ActionSleep:
		return "sleep"
	case ActionWake:
		return "wake"
	case ActionSysRq:
		return "sysrq"
	}
	return fmt.Sprintf("action_%d", byte(a))
}

// USB HID modifier bits.
const (
	ModLeftCtrl   byte = 1 << 0
	ModLeftShift  byte = 1 << 1
	ModLeftAlt    byte = 1 << 2
	ModLeftGUI    byte = 1 << 3
	ModRightCtrl  byte = 1 << 4
	ModRightShift byte = 1 << 5
	ModRightAlt   byte = 1 << 6
	ModRightGUI   byte = 1 << 7
)

// Mouse button bits.
const (
	ButtonLeft    byte = 1 << 0
	ButtonRight   byte = 1 << 1
	ButtonMiddle  byte = 1 << 2
	ButtonBack    byte = 1 << 3
	ButtonForward byte = 1 << 4
)

// AbsMax is the largest MOUSE_ABS coordinate.
const AbsMax = 32767

// Request is a frame from the KVM side without its seq.
type Request struct {
	Type    Type
	Payload []byte
}

func (r Request) String() string {
	return fmt.Sprintf("%s % x", r.Type, r.Payload)
}

// Ping builds PING.
func Ping() Request { return Request{Type: TypePing} }

// Hello builds HELLO.
func Hello() Request { return Request{Type: TypeHello} }

// Keyboard builds KEYBOARD with the full keyboard state.
func Keyboard(mods byte, keys [6]byte) Request {
	p := make([]byte, 7)
	p[0] = mods
	copy(p[1:], keys[:])
	return Request{Type: TypeKeyboard, Payload: p}
}

// KeyboardKeys builds KEYBOARD from up to six usage codes.
func KeyboardKeys(mods byte, keys ...byte) (Request, error) {
	if len(keys) > 6 {
		return Request{}, fmt.Errorf("keysproto: %d keys, at most 6", len(keys))
	}
	var k [6]byte
	copy(k[:], keys)
	return Keyboard(mods, k), nil
}

// KeyboardRelease builds KEYBOARD with every key up.
func KeyboardRelease() Request { return Keyboard(0, [6]byte{}) }

// MouseButtons builds MOUSE_BUTTONS with the full button state.
func MouseButtons(buttons byte) Request {
	return Request{Type: TypeMouseButtons, Payload: []byte{buttons}}
}

// MouseAbs builds MOUSE_ABS.
func MouseAbs(x, y uint16) Request {
	p := make([]byte, 4)
	binary.LittleEndian.PutUint16(p[0:], x)
	binary.LittleEndian.PutUint16(p[2:], y)
	return Request{Type: TypeMouseAbs, Payload: p}
}

// MouseRel builds MOUSE_REL.
func MouseRel(dx, dy int16) Request {
	p := make([]byte, 4)
	binary.LittleEndian.PutUint16(p[0:], uint16(dx))
	binary.LittleEndian.PutUint16(p[2:], uint16(dy))
	return Request{Type: TypeMouseRel, Payload: p}
}

// Wheel builds WHEEL.
func Wheel(v, h int8) Request {
	return Request{Type: TypeWheel, Payload: []byte{byte(v), byte(h)}}
}

// Consumer builds CONSUMER. Usage 0 releases the media key.
func Consumer(usage uint16) Request {
	p := make([]byte, 2)
	binary.LittleEndian.PutUint16(p, usage)
	return Request{Type: TypeConsumer, Payload: p}
}

// MouseMode builds MOUSE_MODE.
func MouseMode(m Mode) Request {
	return Request{Type: TypeMouseMode, Payload: []byte{byte(m)}}
}

// Guarded builds GUARDED with inv set to action XOR 0xFF.
func Guarded(a Action, arg byte) Request {
	return Request{Type: TypeGuarded, Payload: []byte{byte(a), arg, byte(a) ^ 0xFF}}
}

// USBLayout builds USB_LAYOUT.
func USBLayout(l Layout) Request {
	return Request{Type: TypeUSBLayout, Payload: []byte{byte(l)}}
}

// USBReconnect builds USB_RECONNECT.
func USBReconnect() Request { return Request{Type: TypeUSBReconnect} }

// UpdateMode builds UPDATE_MODE, which version 1 answers UNSUPPORTED.
func UpdateMode() Request { return Request{Type: TypeUpdateMode} }

// RelValues returns dx and dy of a MOUSE_REL request.
func (r Request) RelValues() (dx, dy int16, ok bool) {
	if r.Type != TypeMouseRel || len(r.Payload) != 4 {
		return 0, 0, false
	}
	return int16(binary.LittleEndian.Uint16(r.Payload[0:])), int16(binary.LittleEndian.Uint16(r.Payload[2:])), true
}

// WheelValues returns v and h of a WHEEL request.
func (r Request) WheelValues() (v, h int8, ok bool) {
	if r.Type != TypeWheel || len(r.Payload) != 2 {
		return 0, 0, false
	}
	return int8(r.Payload[0]), int8(r.Payload[1]), true
}

// ProtocolVersion is the protocol version of docs/keys-protocol.md this
// package speaks.
const ProtocolVersion = 2

// Version is the protocol and firmware version from a HELLO reply.
type Version struct {
	Protocol byte
	Major    byte
	Minor    byte
}

func (v Version) String() string {
	return fmt.Sprintf("proto=%d fw=%d.%d", v.Protocol, v.Major, v.Minor)
}

// Reply is a decoded reply frame.
type Reply struct {
	Seq    byte
	Status Status
	Flags  Flags
	LEDs   LEDs
	SOFAge byte
	// Queued is the number of events the board still has to hand to the
	// target (section 3, event queue). A version 1 board sends no such
	// field and it reads as 0.
	Queued byte
	// HasVersion is true when the reply carried the HELLO version bytes.
	HasVersion bool
	Version    Version
}

// OK reports whether the status is OK.
func (r Reply) OK() bool { return r.Status == StatusOK }

// Err returns nil for OK and a *StatusError otherwise.
func (r Reply) Err() error {
	if r.Status == StatusOK {
		return nil
	}
	return &StatusError{Status: r.Status}
}

func (r Reply) String() string {
	s := fmt.Sprintf("status=%s flags=%s leds=%s sof_age=%d queued=%d", r.Status, r.Flags, r.LEDs, r.SOFAge, r.Queued)
	if r.HasVersion {
		s += " " + r.Version.String()
	}
	return s
}

// StatusError is a reply that was not OK.
type StatusError struct{ Status Status }

func (e *StatusError) Error() string { return "keysproto: board answered " + e.Status.String() }

// Payload returns the reply payload bytes in the version 2 layout.
func (r Reply) Payload() []byte {
	p := []byte{byte(r.Status), byte(r.Flags), byte(r.LEDs), r.SOFAge, r.Queued}
	if r.HasVersion {
		p = append(p, r.Version.Protocol, r.Version.Major, r.Version.Minor)
	}
	return p
}

// Frame returns the reply as an unencoded frame.
func (r Reply) Frame() Frame {
	return Frame{Type: TypeReply, Seq: r.Seq, Payload: r.Payload()}
}

// ParseReply reads a reply frame. It accepts the version 2 layout, a
// payload of 5 bytes or 8 bytes when the version is included, and the
// version 1 layout without queued, 4 or 7 bytes, which reads as Queued 0.
func ParseReply(f Frame) (Reply, error) {
	if f.Type != TypeReply {
		return Reply{}, fmt.Errorf("keysproto: frame type %s is not a reply", f.Type)
	}
	n := len(f.Payload)
	if n != 4 && n != 5 && n != 7 && n != 8 {
		return Reply{}, fmt.Errorf("keysproto: reply payload of %d bytes", n)
	}
	r := Reply{
		Seq:    f.Seq,
		Status: Status(f.Payload[0]),
		Flags:  Flags(f.Payload[1]),
		LEDs:   LEDs(f.Payload[2]),
		SOFAge: f.Payload[3],
	}
	v := 4 // where the version bytes start
	if n == 5 || n == 8 {
		r.Queued = f.Payload[4]
		v = 5
	}
	if n == 7 || n == 8 {
		r.HasVersion = true
		r.Version = Version{f.Payload[v], f.Payload[v+1], f.Payload[v+2]}
	}
	return r, nil
}
