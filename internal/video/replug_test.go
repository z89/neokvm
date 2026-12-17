package video

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"neokvm/internal/capchip"
)

// chipModel is a capture chip behind the vendor commands: plain bytes, with
// the 32 bit receiver register at 0xE000 taking its value on byte 3.
type chipModel struct {
	mem    map[uint16]byte
	latch  [4]byte
	hpd    []bool // receiver hot-plug bit after each change
	closed int
}

func newChipModel() *chipModel {
	return &chipModel{mem: map[uint16]byte{
		0xFF00: 0xA7, 0xFF01: 0x13, 0xFF02: 0x0A,
		0xF063: 0x1E,
		0xE000: 0x01, 0xE003: 0x0F,
	}}
}

func (c *chipModel) Exchange(out [8]byte) ([8]byte, error) {
	in := out
	addr := uint16(out[1])<<8 | uint16(out[2])
	switch out[0] {
	case 0xB5:
		for i := 0; i < 4; i++ {
			in[3+i] = c.mem[addr+uint16(i)]
		}
	case 0xB6:
		if addr >= 0xE000 && addr <= 0xE003 {
			c.latch[addr-0xE000] = out[3]
			if addr == 0xE003 {
				for i := 0; i < 4; i++ {
					c.mem[0xE000+uint16(i)] = c.latch[i]
				}
				c.hpd = append(c.hpd, c.mem[0xE000]&1 != 0)
			}
		} else {
			c.mem[addr] = out[3]
		}
	}
	return in, nil
}

// cardTree builds a fake sysfs with one USB capture card that has one HID
// interface, and returns the sysfs root and the video device path.
func cardTree(t *testing.T, vid, pid string) (string, string) {
	t.Helper()
	root := t.TempDir()
	sys := filepath.Join(root, "sys")
	usb := filepath.Join(sys, "devices", "pci", "usb1", "1-3")
	vdir := filepath.Join(usb, "1-3:1.0", "video4linux", "video0")
	hid := filepath.Join(usb, "1-3:1.4", "0003:345F:2131.0003")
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
	must(os.MkdirAll(filepath.Join(hid, "hidraw", "hidraw2"), 0o755))
	must(os.WriteFile(filepath.Join(hid, "report_descriptor"), make([]byte, 23), 0o644))
	video := filepath.Join(root, "video0")
	must(os.WriteFile(video, nil, 0o644))
	return sys, video
}

func TestReplug(t *testing.T) {
	sys, video := cardTree(t, "345f", "2131")
	chip := newChipModel()
	var opened string
	r := &Replugger{Device: video, SysRoot: sys, LowTime: 10 * time.Millisecond}
	r.open = func(path string) (capchip.Transport, func() error, error) {
		opened = path
		return chip, func() error { chip.closed++; return nil }, nil
	}

	if ok, detail := r.Available(); !ok || !strings.Contains(detail, "MS2131") {
		t.Fatalf("available = %v %q", ok, detail)
	}
	detail, err := r.Replug()
	if err != nil {
		t.Fatal(err)
	}
	if opened != "/dev/hidraw2" || chip.closed != 1 {
		t.Fatalf("opened %q, closed %d times", opened, chip.closed)
	}
	if len(chip.hpd) != 2 || chip.hpd[0] || !chip.hpd[1] {
		t.Fatalf("hot-plug bit went %v, want low then high", chip.hpd)
	}
	if chip.mem[0xF063] != 0x1E || chip.mem[0xE000] != 0x01 {
		t.Fatalf("registers not back: 0xF063=%02X 0xE000=%02X", chip.mem[0xF063], chip.mem[0xE000])
	}
	if !strings.Contains(detail, "plugged back in") {
		t.Fatalf("detail = %q", detail)
	}
}

func TestReplugUnknownCardSendsNothing(t *testing.T) {
	sys, video := cardTree(t, "1234", "5678")
	r := &Replugger{Device: video, SysRoot: sys, LowTime: time.Millisecond}
	r.open = func(string) (capchip.Transport, func() error, error) {
		t.Fatal("an unknown card was opened")
		return nil, nil, nil
	}
	if ok, detail := r.Available(); ok || !strings.Contains(detail, "not available") {
		t.Fatalf("available = %v %q", ok, detail)
	}
	if _, err := r.Replug(); !errors.Is(err, capchip.ErrRefused) {
		t.Fatalf("err = %v, want refused", err)
	}
}

func TestReplugHandler(t *testing.T) {
	sys, video := cardTree(t, "345f", "2131")
	chip := newChipModel()
	r := &Replugger{Device: video, SysRoot: sys, LowTime: time.Millisecond}
	r.open = func(string) (capchip.Transport, func() error, error) {
		return chip, func() error { return nil }, nil
	}
	call := func(method string) (int, cycleReply) {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/api/video/replug", nil))
		var m cycleReply
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
			t.Fatalf("%s: reply is not JSON: %q", method, w.Body.String())
		}
		return w.Code, m
	}
	if code, m := call(http.MethodGet); code != 200 || !m.OK {
		t.Fatalf("GET = %d %+v", code, m)
	}
	if len(chip.hpd) != 0 {
		t.Fatal("GET changed the card")
	}
	if code, m := call(http.MethodPost); code != 200 || !m.OK || len(chip.hpd) != 2 {
		t.Fatalf("POST = %d %+v, changes %v", code, m, chip.hpd)
	}
	if code, m := call(http.MethodDelete); code != http.StatusMethodNotAllowed || m.OK {
		t.Fatalf("DELETE = %d %+v", code, m)
	}

	r.busy = true
	if code, m := call(http.MethodPost); code != http.StatusConflict || m.OK {
		t.Fatalf("busy POST = %d %+v", code, m)
	}
}
