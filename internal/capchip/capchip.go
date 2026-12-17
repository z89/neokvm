// Package capchip talks to the chip inside a MacroSilicon MS2130 or MS2131
// USB HDMI capture card through the card's own USB HID vendor interface.
//
// It exists for one job: pulling the card's HDMI hot-plug line (HPD) low and
// high again, so the video source sees its screen unplugged and plugged back
// in without anyone touching a cable and without cutting the card's power.
//
// The package is deliberately narrow. It can read four named registers and
// change one bit in each of two registers. It has no general write, no flash
// access and no firmware patching. The register addresses come from public
// reverse-engineering notes, not from the chip maker.
package capchip

import (
	"errors"
	"fmt"
	"time"
)

// Vendor command bytes of the chip's HID interface.
const (
	opRead  = 0xB5 // read 4 bytes of XDATA at a 16 bit address
	opWrite = 0xB6 // write 1 byte of XDATA at a 16 bit address
)

// Registers this package may touch.
const (
	regChipType = 0xF800 // 0x00 on the MS2130 family
	regRxSys    = 0xF063 // bit 3: HDMI input HPD pin control
	regRxSetup  = 0xE000 // bit 0: HDMI receiver HPD assert, 32 bit register
	regGenID    = 0xFF00 // A7 13 0A or B7 13 0A on the second chip generation
)

const (
	hpdBit   = 0x08 // bit 3 of regRxSys
	rxHPDBit = 0x01 // bit 0 of regRxSetup
	rxTries  = 3    // attempts at the 4 byte receiver write
)

// ErrRefused means a safety check stopped the request before any write.
var ErrRefused = errors.New("refused")

// Transport sends one 8 byte vendor command and returns the 8 byte answer.
type Transport interface {
	Exchange(out [8]byte) ([8]byte, error)
}

// Chip is one capture chip reached through t.
type Chip struct {
	t Transport
}

// New returns a Chip on t.
func New(t Transport) *Chip { return &Chip{t: t} }

// read4 reads the 4 bytes at addr.
func (c *Chip) read4(addr uint16) ([4]byte, error) {
	var res [4]byte
	out := [8]byte{opRead, byte(addr >> 8), byte(addr)}
	in, err := c.t.Exchange(out)
	if err != nil {
		return res, fmt.Errorf("read 0x%04X: %w", addr, err)
	}
	if in[0] != out[0] || in[1] != out[1] || in[2] != out[2] {
		return res, fmt.Errorf("read 0x%04X: the card answered % X, which does not repeat the request", addr, in[:])
	}
	copy(res[:], in[3:7])
	return res, nil
}

// write1 writes one byte. It is the only write in the package and accepts
// only regRxSys and the four bytes of regRxSetup.
func (c *Chip) write1(addr uint16, val byte) error {
	if addr != regRxSys && (addr < regRxSetup || addr > regRxSetup+3) {
		return fmt.Errorf("%w: 0x%04X is not a register this tool may write", ErrRefused, addr)
	}
	out := [8]byte{opWrite, byte(addr >> 8), byte(addr), val}
	in, err := c.t.Exchange(out)
	if err != nil {
		return fmt.Errorf("write 0x%04X: %w", addr, err)
	}
	if in[0] != out[0] || in[1] != out[1] || in[2] != out[2] {
		return fmt.Errorf("write 0x%04X: the card answered % X, which does not repeat the request", addr, in[:])
	}
	return nil
}

func le32(b [4]byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}

// rxSetup reads the receiver register twice and wants the same value both
// times, so a value caught in the middle of a change is not used.
func (c *Chip) rxSetup() (uint32, error) {
	a, err := c.read4(regRxSetup)
	if err != nil {
		return 0, err
	}
	b, err := c.read4(regRxSetup)
	if err != nil {
		return 0, err
	}
	if a != b {
		return 0, fmt.Errorf("0x%04X read %08X then %08X, not stable", regRxSetup, le32(a), le32(b))
	}
	return le32(a), nil
}

// writeRxSetup writes the 32 bit receiver register as four byte writes in
// rising order. The chip takes the value over when the last byte arrives.
// The card's own firmware uses the same register block between those four
// commands and can disturb the write, so the value is read back and the
// write repeated up to rxTries times.
func (c *Chip) writeRxSetup(want uint32) (uint32, error) {
	var got uint32
	for try := 0; try < rxTries; try++ {
		for i := 0; i < 4; i++ {
			if err := c.write1(regRxSetup+uint16(i), byte(want>>(8*i))); err != nil {
				return got, err
			}
		}
		var err error
		if got, err = c.rxSetup(); err == nil && got == want {
			return got, nil
		}
	}
	return got, fmt.Errorf("0x%04X reads %08X after %d writes of %08X", regRxSetup, got, rxTries, want)
}

// Status is what the read-only registers say.
type Status struct {
	ChipType byte    // regChipType
	GenID    [3]byte // regGenID
	RxSys    byte    // regRxSys
	RxSetup  uint32  // regRxSetup, only when asked for
	HasRx    bool
}

// SecondGen reports whether the generation ID is the one this package knows.
func (s Status) SecondGen() bool {
	return (s.GenID[0] == 0xA7 || s.GenID[0] == 0xB7) && s.GenID[1] == 0x13 && s.GenID[2] == 0x0A
}

// HPDHigh reports whether the HPD control bit is set.
func (s Status) HPDHigh() bool { return s.RxSys&hpdBit != 0 }

func (s Status) String() string {
	gen := "not the known generation, writes are refused"
	if s.SecondGen() {
		gen = "second generation, as expected"
	}
	hpd := "low (source sees no screen)"
	if s.HPDHigh() {
		hpd = "high (source sees a screen)"
	}
	out := fmt.Sprintf("chip type 0xF800 = %02X\ngeneration 0xFF00 = % X (%s)\nHPD control 0xF063 = %02X, bit 3 %s",
		s.ChipType, s.GenID[:], gen, s.RxSys, hpd)
	if s.HasRx {
		out += fmt.Sprintf("\nreceiver 0xE000 = %08X, bit 0 = %d", s.RxSetup, s.RxSetup&1)
	}
	return out
}

// Status reads the chip type, the generation ID and the HPD control
// register. With rx it also reads the HDMI receiver register. It never
// writes.
func (c *Chip) Status(rx bool) (Status, error) {
	var s Status
	b, err := c.read4(regChipType)
	if err != nil {
		return s, err
	}
	s.ChipType = b[0]
	if b, err = c.read4(regGenID); err != nil {
		return s, err
	}
	copy(s.GenID[:], b[:3])
	if b, err = c.read4(regRxSys); err != nil {
		return s, err
	}
	s.RxSys = b[0]
	if rx {
		if b, err = c.read4(regRxSetup); err != nil {
			return s, err
		}
		s.RxSetup = le32(b)
		s.HasRx = true
	}
	return s, nil
}

// Change is what one SetHPD call did.
type Change struct {
	SysBefore, SysAfter byte   // regRxSys
	Rx                  bool   // the receiver register was part of the request
	RxBefore, RxAfter   uint32 // regRxSetup
}

func (ch Change) String() string {
	out := fmt.Sprintf("0xF063 before %02X, after %02X", ch.SysBefore, ch.SysAfter)
	if ch.Rx {
		out += fmt.Sprintf("\n0xE000 before %08X, after %08X", ch.RxBefore, ch.RxAfter)
	}
	return out
}

// Changed reports whether any register value is different afterwards.
func (ch Change) Changed() bool {
	return ch.SysBefore != ch.SysAfter || (ch.Rx && ch.RxBefore != ch.RxAfter)
}

// SetHPD sets (high) or clears (low) the HPD control bit of regRxSys and
// leaves every other bit as it was. With rx it does the same to bit 0 of the
// receiver register regRxSetup, after regRxSys, which is the order the open
// firmware for this chip uses.
//
// Nothing is written when the generation ID is unknown. A bit that already
// has the wanted value is not written again. If the receiver write cannot be
// made to stick, the value read before the change is written back.
func (c *Chip) SetHPD(high, rx bool) (Change, error) {
	ch := Change{Rx: rx}
	s, err := c.Status(false)
	if err != nil {
		return ch, err
	}
	ch.SysBefore, ch.SysAfter = s.RxSys, s.RxSys
	if !s.SecondGen() {
		return ch, fmt.Errorf("%w: generation ID % X is not one this tool knows, nothing was written", ErrRefused, s.GenID[:])
	}
	if rx {
		// Read before anything is written, so a receiver register that
		// cannot be read stops the request with the card untouched.
		if ch.RxBefore, err = c.rxSetup(); err != nil {
			return ch, fmt.Errorf("%w: %v, nothing was written", ErrRefused, err)
		}
		ch.RxAfter = ch.RxBefore
	}

	want := ch.SysBefore &^ hpdBit
	if high {
		want = ch.SysBefore | hpdBit
	}
	if want != ch.SysBefore {
		werr := c.write1(regRxSys, want)
		b, rerr := c.read4(regRxSys)
		if rerr != nil {
			return ch, errors.Join(werr, rerr)
		}
		ch.SysAfter = b[0]
		if werr != nil {
			return ch, werr
		}
		if ch.SysAfter != want {
			return ch, fmt.Errorf("wrote %02X to 0x%04X but it reads back %02X, the card's firmware may be holding the bit", want, regRxSys, ch.SysAfter)
		}
	}
	if !rx {
		return ch, nil
	}

	wantRx := ch.RxBefore &^ rxHPDBit
	if high {
		wantRx = ch.RxBefore | rxHPDBit
	}
	if wantRx == ch.RxBefore {
		return ch, nil
	}
	if ch.RxAfter, err = c.writeRxSetup(wantRx); err != nil {
		var undo error
		if ch.RxAfter, undo = c.writeRxSetup(ch.RxBefore); undo != nil {
			undo = fmt.Errorf("putting the old value back also failed: %w", undo)
		}
		return ch, errors.Join(err, undo)
	}
	return ch, nil
}

// Pulse pulls HPD low, waits for low and sets it high again. The high write
// is attempted even when the low write reported an error.
func (c *Chip) Pulse(low time.Duration, rx bool) error {
	_, lowErr := c.SetHPD(false, rx)
	if errors.Is(lowErr, ErrRefused) {
		return lowErr
	}
	time.Sleep(low)
	_, highErr := c.SetHPD(true, rx)
	if highErr != nil {
		highErr = fmt.Errorf("HPD may still be low: %w", highErr)
	}
	return errors.Join(lowErr, highErr)
}
