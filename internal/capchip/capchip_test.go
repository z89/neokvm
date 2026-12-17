package capchip

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeChip models the chip's XDATA memory behind the vendor commands. The
// receiver register at 0xE000 is 32 bits wide: byte writes collect in a
// latch and reach the register when byte 3 is written.
type fakeChip struct {
	mem     map[uint16]byte
	latch   [4]byte
	log     [][8]byte
	hold    bool // firmware puts the 0xF063 bit straight back
	badEcho bool
	disturb int  // this many receiver writes get their low byte spoiled
	rxDead  bool // receiver writes never reach the register
}

func newFake() *fakeChip {
	return &fakeChip{mem: map[uint16]byte{
		0xF800: 0x00,
		0xFF00: 0xA7, 0xFF01: 0x13, 0xFF02: 0x0A,
		0xF063: 0x1E,
		0xE000: 0x01, 0xE001: 0x20, 0xE002: 0x00, 0xE003: 0x80,
	}}
}

func (f *fakeChip) Exchange(out [8]byte) ([8]byte, error) {
	f.log = append(f.log, out)
	in := out
	addr := uint16(out[1])<<8 | uint16(out[2])
	switch out[0] {
	case opRead:
		for i := 0; i < 4; i++ {
			in[3+i] = f.mem[addr+uint16(i)]
		}
	case opWrite:
		switch {
		case addr >= 0xE000 && addr <= 0xE003:
			f.latch[addr-0xE000] = out[3]
			if addr == 0xE003 && !f.rxDead {
				if f.disturb > 0 {
					f.disturb--
					f.latch[0] = 0xEE // the firmware used the latch in between
				}
				for i := 0; i < 4; i++ {
					f.mem[0xE000+uint16(i)] = f.latch[i]
				}
			}
		case f.hold && addr == 0xF063:
		default:
			f.mem[addr] = out[3]
		}
	}
	if f.badEcho {
		in[0] = 0
	}
	return in, nil
}

func (f *fakeChip) writes() [][8]byte {
	var w [][8]byte
	for _, c := range f.log {
		if c[0] != opRead {
			w = append(w, c)
		}
	}
	return w
}

func (f *fakeChip) rx() uint32 {
	return le32([4]byte{f.mem[0xE000], f.mem[0xE001], f.mem[0xE002], f.mem[0xE003]})
}

// onlyAllowed fails the test if any write went outside 0xF063 and
// 0xE000..0xE003.
func onlyAllowed(t *testing.T, f *fakeChip) {
	t.Helper()
	for _, c := range f.writes() {
		addr := uint16(c[1])<<8 | uint16(c[2])
		if c[0] != opWrite || (addr != 0xF063 && (addr < 0xE000 || addr > 0xE003)) {
			t.Fatalf("write outside the allowed registers: % X", c)
		}
	}
}

func TestStatusOnlyReads(t *testing.T) {
	f := newFake()
	s, err := New(f).Status(true)
	if err != nil {
		t.Fatal(err)
	}
	if !s.SecondGen() || !s.HPDHigh() || s.RxSys != 0x1E || s.RxSetup != 0x80002001 {
		t.Fatalf("status = %+v", s)
	}
	if len(f.writes()) != 0 {
		t.Fatalf("status wrote: % X", f.writes())
	}
	if want := ([8]byte{0xB5, 0xF0, 0x63}); f.log[2] != want {
		t.Fatalf("read frame = % X, want % X", f.log[2], want)
	}
}

func TestSetHPDChangesOnlyBit3(t *testing.T) {
	f := newFake()
	c := New(f)
	ch, err := c.SetHPD(false, false)
	if err != nil || ch.SysBefore != 0x1E || ch.SysAfter != 0x16 {
		t.Fatalf("low: %+v err %v", ch, err)
	}
	w := f.writes()
	if len(w) != 1 || w[0] != ([8]byte{0xB6, 0xF0, 0x63, 0x16}) {
		t.Fatalf("writes = % X", w)
	}
	ch, err = c.SetHPD(true, false)
	if err != nil || ch.SysBefore != 0x16 || ch.SysAfter != 0x1E {
		t.Fatalf("high: %+v err %v", ch, err)
	}
	// Already high: no further write.
	if ch, err := c.SetHPD(true, false); err != nil || ch.Changed() || len(f.writes()) != 2 {
		t.Fatalf("repeat high: %+v err %v, writes %d", ch, err, len(f.writes()))
	}
	if f.rx() != 0x80002001 {
		t.Fatalf("receiver register touched without rx: %08X", f.rx())
	}
	onlyAllowed(t, f)
}

func TestSetHPDWithReceiver(t *testing.T) {
	f := newFake()
	c := New(f)
	ch, err := c.SetHPD(false, true)
	if err != nil || ch.SysAfter != 0x16 || ch.RxBefore != 0x80002001 || ch.RxAfter != 0x80002000 {
		t.Fatalf("low: %v err %v", ch, err)
	}
	// 0xF063 first, then the four receiver bytes in rising order.
	want := [][8]byte{
		{0xB6, 0xF0, 0x63, 0x16},
		{0xB6, 0xE0, 0x00, 0x00}, {0xB6, 0xE0, 0x01, 0x20}, {0xB6, 0xE0, 0x02, 0x00}, {0xB6, 0xE0, 0x03, 0x80},
	}
	w := f.writes()
	if len(w) != len(want) {
		t.Fatalf("writes = % X", w)
	}
	for i := range want {
		if w[i] != want[i] {
			t.Fatalf("write %d = % X, want % X", i, w[i], want[i])
		}
	}
	ch, err = c.SetHPD(true, true)
	if err != nil || ch.SysAfter != 0x1E || ch.RxAfter != 0x80002001 || f.rx() != 0x80002001 {
		t.Fatalf("high: %v err %v", ch, err)
	}
	onlyAllowed(t, f)
}

func TestReceiverWriteIsRepeatedWhenDisturbed(t *testing.T) {
	f := newFake()
	f.disturb = 1
	ch, err := New(f).SetHPD(false, true)
	if err != nil || ch.RxAfter != 0x80002000 || f.rx() != 0x80002000 {
		t.Fatalf("%v err %v, register %08X", ch, err, f.rx())
	}
}

func TestReceiverWriteGivesUpAndPutsOldValueBack(t *testing.T) {
	f := newFake()
	f.disturb = rxTries // every attempt at the new value is spoiled
	ch, err := New(f).SetHPD(false, true)
	if err == nil {
		t.Fatal("no error")
	}
	if ch.RxAfter != 0x80002001 || f.rx() != 0x80002001 {
		t.Fatalf("old value not restored: %v, register %08X", ch, f.rx())
	}

	f = newFake()
	f.rxDead = true
	if _, err := New(f).SetHPD(false, true); err == nil || f.rx() != 0x80002001 {
		t.Fatalf("dead receiver: err %v, register %08X", err, f.rx())
	}
}

func TestUnstableReceiverReadStopsBeforeAnyWrite(t *testing.T) {
	f := newFake()
	c := New(&flip{fakeChip: f})
	_, err := c.SetHPD(false, true)
	if !errors.Is(err, ErrRefused) || len(f.writes()) != 0 {
		t.Fatalf("err %v, writes % X", err, f.writes())
	}
}

// flip changes the receiver register between two reads.
type flip struct {
	*fakeChip
}

func (f *flip) Exchange(out [8]byte) ([8]byte, error) {
	in, err := f.fakeChip.Exchange(out)
	if out[0] == opRead && out[1] == 0xE0 {
		f.mem[0xE001] ^= 0x04
	}
	return in, err
}

func TestWriteOutsideAllowedRegistersIsRefused(t *testing.T) {
	f := newFake()
	c := New(f)
	for _, addr := range []uint16{0xFFFF, 0xF015, 0xE004, 0xDFFF, 0x7F02} {
		if err := c.write1(addr, 1); !errors.Is(err, ErrRefused) {
			t.Errorf("0x%04X: err = %v, want ErrRefused", addr, err)
		}
	}
	if len(f.log) != 0 {
		t.Fatalf("a refused write reached the card: % X", f.log)
	}
}

func TestSetHPDRefusesUnknownGeneration(t *testing.T) {
	f := newFake()
	f.mem[0xFF00] = 0xC7 // third generation
	_, err := New(f).SetHPD(false, true)
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v, want ErrRefused", err)
	}
	if len(f.writes()) != 0 {
		t.Fatalf("wrote despite refusal: % X", f.writes())
	}
	if err := New(f).Pulse(time.Millisecond, true); !errors.Is(err, ErrRefused) || len(f.writes()) != 0 {
		t.Fatalf("pulse: err %v, writes %d", err, len(f.writes()))
	}
}

func TestSetHPDReportsHeldBit(t *testing.T) {
	f := newFake()
	f.hold = true
	ch, err := New(f).SetHPD(false, false)
	if err == nil || ch.SysBefore != 0x1E || ch.SysAfter != 0x1E {
		t.Fatalf("%+v err %v", ch, err)
	}
}

func TestBadEchoIsAnError(t *testing.T) {
	f := newFake()
	f.badEcho = true
	if _, err := New(f).Status(false); err == nil {
		t.Fatal("no error for an answer that does not repeat the request")
	}
}

func TestPulseEndsHigh(t *testing.T) {
	f := newFake()
	if err := New(f).Pulse(time.Millisecond, true); err != nil {
		t.Fatal(err)
	}
	if f.mem[0xF063] != 0x1E || f.rx() != 0x80002001 {
		t.Fatalf("after pulse: 0xF063 = %02X, 0xE000 = %08X", f.mem[0xF063], f.rx())
	}
	onlyAllowed(t, f)
}

// tree builds a fake sysfs with one USB capture card and returns the sysfs
// root and the video device path.
func tree(t *testing.T, vid, pid string, descLen, hidCount int) (string, string) {
	t.Helper()
	root := t.TempDir()
	sys := filepath.Join(root, "sys")
	usb := filepath.Join(sys, "devices", "pci", "usb1", "1-3")
	vdir := filepath.Join(usb, "1-3:1.0", "video4linux", "video0")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(vdir, 0o755))
	must(os.Symlink(filepath.Join(usb, "1-3:1.0"), filepath.Join(vdir, "device")))
	must(os.MkdirAll(filepath.Join(sys, "class", "video4linux"), 0o755))
	must(os.Symlink(vdir, filepath.Join(sys, "class", "video4linux", "video0")))
	must(os.WriteFile(filepath.Join(usb, "idVendor"), []byte(vid+"\n"), 0o644))
	must(os.WriteFile(filepath.Join(usb, "idProduct"), []byte(pid+"\n"), 0o644))
	for i := 0; i < hidCount; i++ {
		hid := filepath.Join(usb, "1-3:1."+string(rune('4'+i)), "0003:345F:2131.000"+string(rune('3'+i)))
		must(os.MkdirAll(filepath.Join(hid, "hidraw", "hidraw"+string(rune('2'+i))), 0o755))
		must(os.WriteFile(filepath.Join(hid, "report_descriptor"), make([]byte, descLen), 0o644))
		// The kernel also links each HID interface from the USB device's
		// firmware node. That link must not count as a second interface.
		must(os.MkdirAll(filepath.Join(usb, "firmware_node"), 0o755))
		must(os.Symlink(hid, filepath.Join(usb, "firmware_node", "physical_node"+string(rune('3'+i)))))
	}
	dev := filepath.Join(root, "dev")
	must(os.MkdirAll(dev, 0o755))
	video := filepath.Join(dev, "video0")
	must(os.WriteFile(video, nil, 0o644))
	return sys, video
}

func TestFind(t *testing.T) {
	sys, video := tree(t, "345f", "2131", 23, 1)
	d, err := Find(sys, video)
	if err != nil {
		t.Fatal(err)
	}
	if d.Path != "/dev/hidraw2" || d.USBID != "345f:2131" || d.Model != "MS2131" || d.DescLen != 23 {
		t.Fatalf("device = %+v", d)
	}
}

func TestFindRefusals(t *testing.T) {
	cases := []struct {
		name          string
		vid, pid      string
		descLen, hids int
		refused       bool
	}{
		{"third generation descriptor", "345f", "2131", 54, 1, true},
		{"S model ID", "345f", "2133", 23, 1, true},
		{"other maker", "1234", "5678", 23, 1, true},
		{"no HID interface", "345f", "2131", 23, 0, false},
		{"two HID interfaces", "345f", "2131", 23, 2, false},
	}
	for _, c := range cases {
		sys, video := tree(t, c.vid, c.pid, c.descLen, c.hids)
		_, err := Find(sys, video)
		if err == nil {
			t.Errorf("%s: no error", c.name)
			continue
		}
		if errors.Is(err, ErrRefused) != c.refused {
			t.Errorf("%s: err = %v, refused want %v", c.name, err, c.refused)
		}
	}
	if _, err := Find(t.TempDir(), "/nonexistent/video9"); err == nil {
		t.Error("missing video device: no error")
	}
}
