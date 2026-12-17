// Package fakeboard is a Go model of the keys board in
// docs/keys-protocol.md (sections 2 to 5 and 7), protocol version 2. It
// answers frames the way the firmware must, keeps the duplicate and silence
// rules, the blocked tables, guarded actions, modes and layouts and the
// event queue, and records the USB reports the target collects. Tests use
// it, and so can a development mode of the server.
//
// Time is read from an injectable clock. Timed rules (the silence rule,
// the end of a guarded action, coming back on the bus, a slow target
// collecting reports) are applied lazily whenever the board is called, so
// with a fake clock a test advances the clock and then calls any method.
//
// The target collects every report at once unless Config.CollectEvery or
// Config.ManualCollect makes it slow. The stall rule of section 3 (an
// interface the target has not read for 250ms stops holding the queue
// back) is not modelled: a slow target in this model always gets every
// report.
package fakeboard

import (
	"encoding/binary"
	"sync"
	"time"

	kp "neokvm/internal/keysproto"
)

// Timing from the contract.
const (
	SilenceTimeout = 500 * time.Millisecond // section 2, guard rule G-2
	GuardHold      = 100 * time.Millisecond // section 5
	DetachTime     = time.Second            // section 3, USB_LAYOUT and USB_RECONNECT
)

// Event queue limits from section 3.
const (
	QueueLen = 64     // places in the event queue
	SumLimit = 262143 // a merged movement sum is held within plus and minus this
)

// Kind tells which USB interface or bus event a Report belongs to.
type Kind int

const (
	KindKeyboard   Kind = iota // 8 bytes: mods, reserved, six keys
	KindRelMouse               // 5 bytes: buttons, x, y, wheel, pan
	KindAbsMouse               // 7 bytes: buttons, x u16, y u16, wheel, pan
	KindConsumer               // 3 bytes: report ID 1, usage u16
	KindSystem                 // 2 bytes: report ID 2, power down, sleep, wake up bits
	KindDetach                 // the board left the bus
	KindAttach                 // the board came back on the bus
	KindRemoteWake             // USB remote wake signal
)

var kindNames = [...]string{"keyboard", "rel-mouse", "abs-mouse", "consumer", "system", "detach", "attach", "remote-wake"}

func (k Kind) String() string {
	if int(k) >= 0 && int(k) < len(kindNames) {
		return kindNames[k]
	}
	return "kind?"
}

// Report is one USB report or bus event.
type Report struct {
	Kind Kind
	Data []byte
	At   time.Time
}

// Received is one valid request the board handled.
type Received struct {
	Type      kp.Type
	Seq       byte
	Payload   []byte
	Duplicate bool // answered from the stored reply, not applied
	Status    kp.Status
	At        time.Time
}

// Config sets up a Board. The zero value is a board whose target has
// configured it and collects every report at once, on the real clock,
// firmware 0.2.
type Config struct {
	Now          func() time.Time
	Unconfigured bool // the target has not configured the board
	FirmwareMajor,
	FirmwareMinor byte
	// NoAutoConfigure keeps the board unconfigured after it comes back on
	// the bus, as if the target were off.
	NoAutoConfigure bool
	// PressLatency delays the press of a guarded action after its reply,
	// as a busy USB endpoint would. A press that cannot go out within
	// GuardHold is dropped and the action ends (section 5).
	PressLatency time.Duration
	// CollectEvery makes the target slow: it collects at most one report
	// per interface every CollectEvery, as a host polling the endpoints at
	// that interval would.
	CollectEvery time.Duration
	// ManualCollect makes the target collect only when the test calls
	// Collect. It wins over CollectEvery.
	ManualCollect bool
}

// The board's USB interfaces in the full layout (section 6). Consumer and
// system reports share the extras interface.
const (
	ifKeyboard = iota
	ifRelMouse
	ifAbsMouse
	ifExtras
	numIfaces
)

func iface(k Kind) int {
	switch k {
	case KindKeyboard:
		return ifKeyboard
	case KindRelMouse:
		return ifRelMouse
	case KindAbsMouse:
		return ifAbsMouse
	}
	return ifExtras
}

// pending is a report handed to an interface that the target has not
// collected yet. ev marks a report of an applied event, which holds the
// queue back and counts in queued.
type pending struct {
	r  Report
	ev bool
}

// event is one accepted input request waiting in the queue. x and y carry
// the MOUSE_ABS position, the MOUSE_REL sums or the WHEEL sums.
type event struct {
	typ   kp.Type
	mods  byte
	keys  [6]byte
	bits  byte // MOUSE_BUTTONS
	x, y  int32
	usage uint16
}

func (e event) release() bool {
	switch e.typ {
	case kp.TypeKeyboard:
		return e.mods == 0 && e.keys == [6]byte{}
	case kp.TypeMouseButtons:
		return e.bits == 0
	case kp.TypeConsumer:
		return e.usage == 0
	}
	return false
}

// Board is the model. It is safe for concurrent use.
type Board struct {
	mu           sync.Mutex
	now          func() time.Time
	fwMaj        byte
	fwMin        byte
	autoConf     bool
	startConf    bool
	pressLatency time.Duration
	collectEvery time.Duration
	manual       bool

	// target side
	configured  bool
	suspended   bool
	wakeAllowed bool
	kbdBoot     bool
	leds        kp.LEDs
	sofAge      byte

	// board side, the stored state set by requests
	fresh    bool
	timedOut bool
	layout   kp.Layout
	mode     kp.Mode
	mods     byte
	keys     [6]byte
	buttons  byte
	absX     uint16
	absY     uint16
	absSet   bool // a MOUSE_ABS set a position since absolute mode began
	consumer uint16
	lastKbd  [8]byte // the last keyboard report that went out

	lastValid time.Time
	armed     bool
	haveLast  bool
	lastSeq   byte
	lastReply []byte

	// the running guarded action and the keys it holds itself
	guard        kp.Action
	guardArg     byte
	guardStart   time.Time
	guardPressed bool
	guardEnd     time.Time
	gMods        byte
	gKeys        [6]byte
	system       byte

	detached      bool
	detachedUntil time.Time

	// the event queue and the reports the target has not collected yet
	queue       []event
	pend        [numIfaces][]pending
	lastCollect [numIfaces]time.Time
	applying    bool // an event is being applied, its reports are marked ev

	evAt    time.Time // while tick applies a timed rule, the time it was due
	split   kp.Splitter
	reports []Report
	log     []Received
}

// New returns a board just after power on: FRESH set, full layout,
// relative mouse.
func New(cfg Config) *Board {
	b := &Board{now: cfg.Now, fwMaj: cfg.FirmwareMajor, fwMin: cfg.FirmwareMinor,
		autoConf: !cfg.NoAutoConfigure, startConf: !cfg.Unconfigured, pressLatency: cfg.PressLatency,
		collectEvery: cfg.CollectEvery, manual: cfg.ManualCollect}
	if b.now == nil {
		b.now = time.Now
	}
	if b.fwMaj == 0 && b.fwMin == 0 {
		b.fwMin = 2
	}
	b.powerOn()
	return b
}

func (b *Board) powerOn() {
	b.configured = b.startConf
	b.suspended, b.wakeAllowed, b.kbdBoot = false, false, false
	b.leds, b.sofAge = 0, 0
	b.fresh, b.timedOut = true, false
	b.layout, b.mode = kp.LayoutFull, kp.ModeRelative
	b.mods, b.keys, b.buttons, b.consumer = 0, [6]byte{}, 0, 0
	b.absX, b.absY, b.absSet = 0, 0, false
	b.lastKbd = [8]byte{}
	b.armed, b.haveLast, b.lastReply = false, false, nil
	b.clearGuard()
	b.detached = false
	b.split = kp.Splitter{}
	b.dropQueue()
	b.dropPending()
	b.lastCollect = [numIfaces]time.Time{}
}

// dropQueue drops every waiting event.
func (b *Board) dropQueue() { b.queue = nil }

// dropPending forgets the reports the target has not collected, as when
// it stops reading the bus.
func (b *Board) dropPending() { b.pend = [numIfaces][]pending{} }

// evPending reports whether a report of an applied event is still waiting
// for the target.
func (b *Board) evPending() bool {
	for _, q := range b.pend {
		for _, p := range q {
			if p.ev {
				return true
			}
		}
	}
	return false
}

// queued is the reply field of section 3: the waiting events, plus 1 while
// a report of an applied event has not been collected, held at 255.
func (b *Board) queued() byte {
	n := len(b.queue)
	if b.evPending() {
		n++
	}
	return byte(min(n, 255))
}

// pump applies waiting events, oldest first, while the target has
// collected every report of the earlier ones.
func (b *Board) pump() {
	for len(b.queue) > 0 && !b.evPending() {
		e := b.queue[0]
		b.queue = b.queue[1:]
		b.applyEvent(e)
	}
}

// offer puts an accepted event in the queue, merging movement with the
// newest waiting event, and answers BUSY when there is no room.
func (b *Board) offer(e event) kp.Status {
	if n := len(b.queue); n > 0 {
		t := &b.queue[n-1]
		if t.typ == e.typ {
			switch e.typ {
			case kp.TypeMouseRel, kp.TypeWheel:
				t.x, t.y = sum(t.x, e.x), sum(t.y, e.y)
				return kp.StatusOK
			case kp.TypeMouseAbs:
				t.x, t.y = e.x, e.y
				return kp.StatusOK
			}
		}
	}
	if len(b.queue) >= QueueLen {
		return kp.StatusBusy
	}
	b.queue = append(b.queue, e)
	b.pump()
	return kp.StatusOK
}

func sum(a, c int32) int32 { return max(-SumLimit, min(SumLimit, a+c)) }

// applyEvent sends one event to the target.
func (b *Board) applyEvent(e event) {
	b.applying = true
	defer func() { b.applying = false }()
	switch e.typ {
	case kp.TypeKeyboard:
		// A release clears the stored state. A running action keeps its
		// own keys, so the report only changes when no action holds any.
		b.mods, b.keys = e.mods, e.keys
		b.emitKeyboard()
	case kp.TypeMouseButtons:
		if e.bits == 0 {
			b.releaseButtons()
			return
		}
		b.buttons = e.bits
		b.emitMouse(0, 0, 0, 0)
	case kp.TypeMouseAbs:
		b.absX, b.absY, b.absSet = uint16(e.x), uint16(e.y), true
		b.emitMouse(0, 0, 0, 0)
	case kp.TypeMouseRel:
		x, y := int(e.x), int(e.y)
		for x != 0 || y != 0 {
			sx, sy := step(x), step(y)
			b.emitMouse(int8(sx), int8(sy), 0, 0)
			x -= sx
			y -= sy
		}
	case kp.TypeWheel:
		v, h := int(e.x), int(e.y)
		for v != 0 || h != 0 {
			sv, sh := wheelStep(v), wheelStep(h)
			b.emitMouse(0, 0, int8(sv), int8(sh))
			v -= sv
			h -= sh
		}
	case kp.TypeConsumer:
		if e.usage == 0 {
			changed := b.consumer != 0
			b.consumer = 0
			if changed && b.layout == kp.LayoutFull {
				b.emitConsumer()
			}
			return
		}
		b.consumer = e.usage
		b.emitConsumer()
	}
}

// release takes a release request (step 2 of the order of checks). While
// a guarded action runs or the target is not ready the queue is empty and
// the release is applied at once. Otherwise it takes its place in the
// queue, and a full queue answers BUSY.
func (b *Board) release(e event) kp.Status {
	if b.busy() || !b.ready() {
		b.applyEvent(e)
		return kp.StatusOK
	}
	return b.offer(e)
}

func (b *Board) clearGuard() {
	b.guard, b.guardArg, b.guardPressed = 0, 0, false
	b.gMods, b.gKeys, b.system = 0, [6]byte{}, 0
}

func (b *Board) ready() bool { return b.configured && !b.suspended && !b.detached }

func (b *Board) busy() bool { return b.guard != 0 }

// emit hands a report to its interface. Nothing reaches a target that has
// not configured the board or has suspended the bus. A target that
// collects at once records it straight away, a slow one when it collects.
func (b *Board) emit(k Kind, data []byte) bool {
	if !b.ready() {
		return false
	}
	if !b.manual && b.collectEvery <= 0 {
		b.event(k, data)
		return true
	}
	i := iface(k)
	b.pend[i] = append(b.pend[i], pending{r: Report{Kind: k, Data: data, At: b.at()}, ev: b.applying})
	return true
}

func (b *Board) at() time.Time {
	if b.evAt.IsZero() {
		return b.now()
	}
	return b.evAt
}

// collect lets the target read the oldest report of interface i, then
// applies whatever events that frees.
func (b *Board) collect(i int, at time.Time) {
	p := b.pend[i][0]
	b.pend[i][0] = pending{}
	b.pend[i] = b.pend[i][1:]
	p.r.At = at
	b.reports = append(b.reports, p.r)
	b.lastCollect[i] = at
	b.pump()
}

// collectDue is when a slow target reads the oldest report of interface i.
func (b *Board) collectDue(i int) time.Time {
	t := b.pend[i][0].r.At
	if b.lastCollect[i].After(t) {
		t = b.lastCollect[i]
	}
	return t.Add(b.collectEvery)
}

func (b *Board) event(k Kind, data []byte) {
	b.reports = append(b.reports, Report{Kind: k, Data: data, At: b.at()})
}

// emitKeyboard sends the keyboard as the target should see it: the keys a
// running action holds itself, otherwise the stored state. A report only
// goes out when it differs from the last one.
func (b *Board) emitKeyboard() {
	var d [8]byte
	if b.gMods != 0 || b.gKeys != [6]byte{} {
		d[0] = b.gMods
		copy(d[2:], b.gKeys[:])
	} else {
		d[0] = b.mods
		copy(d[2:], b.keys[:])
	}
	if d == b.lastKbd {
		return
	}
	if b.emit(KindKeyboard, append([]byte(nil), d[:]...)) {
		b.lastKbd = d
	}
}

// emitMouse sends on the mouse of the active mode. In absolute mode
// nothing goes out until a MOUSE_ABS has set a position in that mode.
func (b *Board) emitMouse(dx, dy, v, h int8) {
	if b.mode == kp.ModeAbsolute {
		if !b.absSet {
			return
		}
		d := make([]byte, 7)
		d[0] = b.buttons
		binary.LittleEndian.PutUint16(d[1:], b.absX)
		binary.LittleEndian.PutUint16(d[3:], b.absY)
		d[5], d[6] = byte(v), byte(h)
		b.emit(KindAbsMouse, d)
		return
	}
	b.emit(KindRelMouse, []byte{b.buttons, byte(dx), byte(dy), byte(v), byte(h)})
}

func (b *Board) emitConsumer() {
	d := []byte{1, 0, 0}
	binary.LittleEndian.PutUint16(d[1:], b.consumer)
	b.emit(KindConsumer, d)
}

func (b *Board) emitSystem() { b.emit(KindSystem, []byte{2, b.system}) }

func (b *Board) releaseKeyboard() {
	b.mods, b.keys = 0, [6]byte{}
	b.emitKeyboard()
}

func (b *Board) releaseButtons() {
	if b.buttons != 0 {
		b.buttons = 0
		b.emitMouse(0, 0, 0, 0)
	}
}

// releaseAll lets go of every key, button, media key and system key, and
// ends a running action.
func (b *Board) releaseAll() {
	sys := b.system
	b.clearGuard()
	b.releaseKeyboard()
	b.releaseButtons()
	if b.consumer != 0 {
		b.consumer = 0
		b.emitConsumer()
	}
	if sys != 0 {
		b.emitSystem()
	}
}

// tick applies every timed rule that is due, earliest first.
func (b *Board) tick() {
	now := b.now()
	for {
		const (
			none = iota
			guardPress
			guardEnd
			silence
			attach
			collect
		)
		which, at, ci := none, time.Time{}, 0
		consider := func(w int, t time.Time) {
			if !now.Before(t) && (which == none || t.Before(at)) {
				which, at = w, t
			}
		}
		if !b.manual && b.collectEvery > 0 {
			for i := range b.pend {
				if len(b.pend[i]) == 0 {
					continue
				}
				if t := b.collectDue(i); !now.Before(t) && (which == none || t.Before(at)) {
					which, at, ci = collect, t, i
				}
			}
		}
		if b.guard != 0 {
			if b.guardPressed {
				consider(guardEnd, b.guardEnd)
			} else {
				consider(guardPress, b.guardStart.Add(min(b.pressLatency, GuardHold)))
			}
		}
		if b.armed {
			consider(silence, b.lastValid.Add(SilenceTimeout))
		}
		if b.detached {
			consider(attach, b.detachedUntil)
		}
		if which == none {
			b.evAt = time.Time{}
			return
		}
		b.evAt = at
		switch which {
		case guardPress:
			b.press(at)
		case guardEnd:
			b.endGuard()
		case silence:
			b.armed = false
			b.dropQueue()
			b.releaseAll()
			b.timedOut = true
		case collect:
			b.collect(ci, at)
		case attach:
			b.detached = false
			b.lastKbd = [8]byte{}
			b.event(KindAttach, nil)
			if b.autoConf {
				b.configured = true
			}
		}
	}
}

// press sends the press of the running action. The 100ms hold counts from
// here. A press that cannot go out within GuardHold of the reply is
// dropped and the action ends.
func (b *Board) press(at time.Time) {
	a := b.guard
	if at.Sub(b.guardStart) >= GuardHold {
		b.clearGuard()
		return
	}
	if a == kp.ActionUSBWake {
		if !(b.configured && !b.detached && b.suspended) {
			b.clearGuard()
			return
		}
		b.event(KindRemoteWake, nil)
		b.suspended = false // the target answers the wake by resuming the bus
	} else {
		if !b.ready() {
			b.clearGuard()
			return
		}
		switch a {
		case kp.ActionCtrlAltDel:
			b.gMods, b.gKeys = kp.ModLeftCtrl|kp.ModLeftAlt, [6]byte{kp.UsageDelete}
			b.emitKeyboard()
		case kp.ActionSysRq:
			b.gMods, b.gKeys = kp.ModLeftAlt, [6]byte{kp.UsagePrintScreen, b.guardArg}
			b.emitKeyboard()
		case kp.ActionPower, kp.ActionSleep, kp.ActionWake:
			b.system = 1 << (a - kp.ActionPower)
			b.emitSystem()
		}
	}
	b.guardPressed, b.guardEnd = true, at.Add(GuardHold)
}

// endGuard releases the keys the action holds itself.
func (b *Board) endGuard() {
	sys := b.system
	b.clearGuard()
	b.emitKeyboard()
	if sys != 0 {
		b.emitSystem()
	}
}

func (b *Board) flags() kp.Flags {
	var f kp.Flags
	set := func(v bool, g kp.Flags) {
		if v {
			f |= g
		}
	}
	set(b.configured && !b.detached, kp.FlagConfigured)
	set(b.suspended, kp.FlagSuspended)
	set(b.wakeAllowed, kp.FlagWakeAllowed)
	set(b.kbdBoot, kp.FlagKbdBoot)
	set(b.fresh, kp.FlagFresh)
	set(b.layout == kp.LayoutSimple, kp.FlagSimple)
	set(b.timedOut, kp.FlagTimedOut)
	set(b.guard != 0, kp.FlagBusy)
	return f
}

// HandleFrame takes one encoded frame (without or with its 0x00) and
// returns the reply bytes on the wire, or nil when the board stays silent.
func (b *Board) HandleFrame(enc []byte) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.handle(enc)
}

func (b *Board) handle(enc []byte) []byte {
	b.tick()
	f, err := kp.Decode(enc)
	if err != nil || !f.Type.IsRequest() {
		return nil
	}
	now := b.now()
	b.lastValid, b.armed = now, true
	// The duplicate rule covers every answered request, whatever its status.
	if f.Type != kp.TypeHello && b.haveLast && f.Seq == b.lastSeq {
		b.log = append(b.log, Received{Type: f.Type, Seq: f.Seq, Payload: f.Payload,
			Duplicate: true, Status: kp.Status(b.storedStatus()), At: now})
		return append([]byte(nil), b.lastReply...)
	}
	status, version := b.apply(f)
	b.tick() // a press with no latency goes out at once
	r := kp.Reply{Seq: f.Seq, Status: status, Flags: b.flags(), LEDs: b.leds, SOFAge: b.sofAge, Queued: b.queued()}
	if version {
		r.HasVersion = true
		r.Version = kp.Version{Protocol: kp.ProtocolVersion, Major: b.fwMaj, Minor: b.fwMin}
	}
	wire, err := r.Frame().Encode()
	if err != nil {
		return nil
	}
	b.haveLast, b.lastSeq, b.lastReply = true, f.Seq, wire
	b.log = append(b.log, Received{Type: f.Type, Seq: f.Seq, Payload: f.Payload, Status: status, At: now})
	return append([]byte(nil), wire...)
}

func (b *Board) storedStatus() byte {
	f, err := kp.Decode(b.lastReply)
	if err != nil || len(f.Payload) == 0 {
		return 0xFF
	}
	return f.Payload[0]
}

// apply runs one request through the order of checks in section 3.
func (b *Board) apply(f kp.Frame) (kp.Status, bool) {
	p := f.Payload
	switch f.Type {
	case kp.TypeHello:
		if len(p) != 0 {
			return kp.StatusBadArg, false
		}
		b.dropQueue()
		b.releaseAll()
		b.setMode(kp.ModeRelative)
		b.fresh, b.timedOut = false, false
		return kp.StatusOK, true
	case kp.TypePing:
		if len(p) != 0 {
			return kp.StatusBadArg, false
		}
		return kp.StatusOK, false
	}
	if n := f.Type.PayloadLen(); n >= 0 && len(p) != n {
		return kp.StatusBadArg, false
	}
	switch f.Type {
	case kp.TypeKeyboard:
		return b.keyboard(p[0], p[1:]), false
	case kp.TypeMouseButtons:
		return b.mouseButtons(p[0]), false
	case kp.TypeMouseAbs:
		return b.mouseAbs(binary.LittleEndian.Uint16(p), binary.LittleEndian.Uint16(p[2:])), false
	case kp.TypeMouseRel:
		return b.mouseRel(int16(binary.LittleEndian.Uint16(p)), int16(binary.LittleEndian.Uint16(p[2:]))), false
	case kp.TypeWheel:
		return b.wheel(int8(p[0]), int8(p[1])), false
	case kp.TypeConsumer:
		return b.consumerKey(binary.LittleEndian.Uint16(p)), false
	case kp.TypeMouseMode:
		return b.mouseMode(kp.Mode(p[0])), false
	case kp.TypeGuarded:
		return b.guarded(kp.Action(p[0]), p[1], p[2]), false
	case kp.TypeUSBLayout:
		l := kp.Layout(p[0])
		switch {
		case l != kp.LayoutFull && l != kp.LayoutSimple:
			return kp.StatusBadArg, false
		case b.busy():
			return kp.StatusBusy, false
		}
		if l != b.layout {
			b.dropQueue()
			b.releaseAll()
			b.layout = l
			if l == kp.LayoutSimple {
				b.setMode(kp.ModeRelative)
			}
			b.detach()
		}
		return kp.StatusOK, false
	case kp.TypeUSBReconnect:
		if b.busy() {
			return kp.StatusBusy, false
		}
		b.dropQueue()
		b.releaseAll()
		b.detach()
		return kp.StatusOK, false
	}
	if b.busy() { // UPDATE_MODE
		return kp.StatusBusy, false
	}
	return kp.StatusUnsupported, false
}

func (b *Board) setMode(m kp.Mode) {
	if m != b.mode {
		b.absSet = false
	}
	b.mode = m
}

func (b *Board) detach() {
	b.dropQueue()
	b.dropPending()
	b.event(KindDetach, nil)
	b.detached, b.detachedUntil = true, b.now().Add(DetachTime)
	b.configured, b.suspended, b.wakeAllowed, b.kbdBoot, b.leds = false, false, false, false, 0
}

// The input handlers run the order of checks of section 3. An accepted
// event goes through offer (step 8), a release request through release.

func (b *Board) keyboard(mods byte, keys []byte) kp.Status {
	for _, k := range keys {
		if (k >= 0x01 && k <= 0x03) || k >= 0xE0 {
			return kp.StatusBadArg
		}
	}
	e := event{typ: kp.TypeKeyboard, mods: mods}
	copy(e.keys[:], keys)
	switch {
	case e.release():
		return b.release(e)
	case kp.IsBlockedKeyboard(mods, keys):
		return kp.StatusBlocked
	case b.busy():
		return kp.StatusBusy
	case !b.ready():
		return kp.StatusNotReady
	}
	return b.offer(e)
}

func (b *Board) mouseButtons(v byte) kp.Status {
	e := event{typ: kp.TypeMouseButtons, bits: v}
	switch {
	case v&0xE0 != 0:
		return kp.StatusBadArg
	case v == 0:
		return b.release(e)
	case b.busy():
		return kp.StatusBusy
	case !b.ready():
		return kp.StatusNotReady
	}
	return b.offer(e)
}

func (b *Board) mouseAbs(x, y uint16) kp.Status {
	switch {
	case x > kp.AbsMax || y > kp.AbsMax:
		return kp.StatusBadArg
	case b.busy():
		return kp.StatusBusy
	case b.layout == kp.LayoutSimple:
		return kp.StatusUnsupported
	case b.mode != kp.ModeAbsolute:
		return kp.StatusBadArg
	case !b.ready():
		return kp.StatusNotReady
	}
	return b.offer(event{typ: kp.TypeMouseAbs, x: int32(x), y: int32(y)})
}

func step(v int) int {
	return max(-127, min(127, v))
}

func wheelStep(v int) int {
	return max(-128, min(127, v))
}

func (b *Board) mouseRel(dx, dy int16) kp.Status {
	switch {
	case b.busy():
		return kp.StatusBusy
	case b.mode != kp.ModeRelative:
		return kp.StatusBadArg
	case !b.ready():
		return kp.StatusNotReady
	}
	return b.offer(event{typ: kp.TypeMouseRel, x: int32(dx), y: int32(dy)})
}

func (b *Board) wheel(v, h int8) kp.Status {
	switch {
	case b.busy():
		return kp.StatusBusy
	case !b.ready():
		return kp.StatusNotReady
	}
	return b.offer(event{typ: kp.TypeWheel, x: int32(v), y: int32(h)})
}

func (b *Board) consumerKey(u uint16) kp.Status {
	e := event{typ: kp.TypeConsumer, usage: u}
	switch {
	case u == 0:
		return b.release(e)
	case kp.IsBlockedConsumer(u):
		return kp.StatusBlocked
	case b.busy():
		return kp.StatusBusy
	case b.layout == kp.LayoutSimple:
		return kp.StatusUnsupported
	case !b.ready():
		return kp.StatusNotReady
	}
	return b.offer(e)
}

// mouseMode is not queued. It is answered BUSY while queued is not 0, so it
// keeps its place in the order (step 8).
func (b *Board) mouseMode(m kp.Mode) kp.Status {
	switch {
	case m != kp.ModeRelative && m != kp.ModeAbsolute:
		return kp.StatusBadArg
	case b.busy():
		return kp.StatusBusy
	case m == kp.ModeAbsolute && b.layout == kp.LayoutSimple:
		return kp.StatusUnsupported
	case !b.ready():
		return kp.StatusNotReady
	case b.queued() != 0:
		return kp.StatusBusy
	}
	b.releaseButtons()
	b.setMode(m)
	return kp.StatusOK
}

// guarded checks in the order BAD_ARG, BUSY, UNSUPPORTED, NOT_READY.
func (b *Board) guarded(a kp.Action, arg, inv byte) kp.Status {
	if inv != byte(a)^0xFF || a < kp.ActionCtrlAltDel || a > kp.ActionSysRq {
		return kp.StatusBadArg
	}
	if a == kp.ActionSysRq {
		if arg < 0x04 || arg > 0x27 {
			return kp.StatusBadArg
		}
	} else if arg != 0 {
		return kp.StatusBadArg
	}
	if b.busy() || b.queued() != 0 {
		return kp.StatusBusy
	}
	if a >= kp.ActionPower && a <= kp.ActionWake && b.layout == kp.LayoutSimple {
		return kp.StatusUnsupported
	}
	if a == kp.ActionUSBWake {
		if !(b.configured && !b.detached && b.suspended && b.wakeAllowed) {
			return kp.StatusNotReady
		}
	} else if !b.ready() {
		return kp.StatusNotReady
	}
	if a == kp.ActionCtrlAltDel || a == kp.ActionSysRq {
		b.releaseKeyboard()
	}
	b.guard, b.guardArg, b.guardStart, b.guardPressed = a, arg, b.now(), false
	return kp.StatusOK
}

// Feed takes bytes from the KVM side and returns the reply bytes.
func (b *Board) Feed(p []byte) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []byte
	for _, enc := range b.split.Write(p) {
		out = append(out, b.handle(enc)...)
	}
	return out
}

func (b *Board) locked(fn func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tick()
	fn()
}

// SetConfigured sets whether the target has configured the board. A change
// empties the queue and releases everything (section 3, the rule on reset
// and reconfiguration).
func (b *Board) SetConfigured(v bool) {
	b.locked(func() {
		if v != b.configured {
			b.dropQueue()
			b.releaseAll()
			b.configured = v
			b.lastKbd = [8]byte{}
			if !v {
				b.dropPending()
			}
		}
	})
}

// SetSuspended sets whether the target has suspended the bus. Suspending
// empties the queue.
func (b *Board) SetSuspended(v bool) {
	b.locked(func() {
		b.suspended = v
		if v {
			b.dropQueue()
			b.dropPending()
		}
	})
}

// SetWakeAllowed sets whether the target allows remote wake.
func (b *Board) SetWakeAllowed(v bool) { b.locked(func() { b.wakeAllowed = v }) }

// SetKbdBoot sets whether the target put the keyboard in boot protocol.
func (b *Board) SetKbdBoot(v bool) { b.locked(func() { b.kbdBoot = v }) }

// SetLEDs sets the lock lights as the target last reported them.
func (b *Board) SetLEDs(l kp.LEDs) { b.locked(func() { b.leds = l }) }

// SetSOFAge sets the reported sof_age.
func (b *Board) SetSOFAge(a byte) { b.locked(func() { b.sofAge = a }) }

// BusReset models the target resetting the bus: the board empties the
// queue, forgets the reports not yet collected and releases everything.
func (b *Board) BusReset() {
	b.locked(func() {
		b.dropQueue()
		b.dropPending()
		b.releaseAll()
	})
}

// Collect lets a slow target read the oldest report of every interface
// once, then applies the events that frees. It returns how many reports
// were collected.
func (b *Board) Collect() int {
	n := 0
	b.locked(func() {
		at := b.now()
		for i := range b.pend {
			if len(b.pend[i]) > 0 {
				b.collect(i, at)
				n++
			}
		}
	})
	return n
}

// Queued is the queued field the next reply would carry.
func (b *Board) Queued() byte {
	var q byte
	b.locked(func() { q = b.queued() })
	return q
}

// Restart models a watchdog restart: everything back to power on, FRESH set.
func (b *Board) Restart() { b.locked(b.powerOn) }

// Reports returns a copy of every report recorded so far.
func (b *Board) Reports() []Report {
	var r []Report
	b.locked(func() { r = append(r, b.reports...) })
	return r
}

// TakeReports returns the recorded reports and forgets them.
func (b *Board) TakeReports() []Report {
	var r []Report
	b.locked(func() { r, b.reports = b.reports, nil })
	return r
}

// Received returns a copy of the request log.
func (b *Board) Received() []Received {
	var r []Received
	b.locked(func() { r = append(r, b.log...) })
	return r
}

// Snapshot is the board's state at one moment. Mods, Keys, Buttons and
// Consumer are the stored state set by requests. ActionMods, ActionKeys
// and System are what a running guarded action holds itself.
type Snapshot struct {
	Flags      kp.Flags
	LEDs       kp.LEDs
	Layout     kp.Layout
	Mode       kp.Mode
	Mods       byte
	Keys       [6]byte
	Buttons    byte
	X, Y       uint16
	AbsSet     bool
	Consumer   uint16
	Guard      kp.Action
	ActionMods byte
	ActionKeys [6]byte
	System     byte
	Queued     byte
}

// Released reports whether no key, button, media key or system key is held.
func (s Snapshot) Released() bool {
	return s.Mods == 0 && s.Keys == [6]byte{} && s.Buttons == 0 && s.Consumer == 0 &&
		s.ActionMods == 0 && s.ActionKeys == [6]byte{} && s.System == 0
}

// Snapshot returns the current state after applying due timed rules.
func (b *Board) Snapshot() Snapshot {
	var s Snapshot
	b.locked(func() {
		s = Snapshot{Flags: b.flags(), LEDs: b.leds, Layout: b.layout, Mode: b.mode,
			Mods: b.mods, Keys: b.keys, Buttons: b.buttons, X: b.absX, Y: b.absY,
			AbsSet: b.absSet, Consumer: b.consumer, Guard: b.guard,
			ActionMods: b.gMods, ActionKeys: b.gKeys, System: b.system, Queued: b.queued()}
	})
	return s
}
