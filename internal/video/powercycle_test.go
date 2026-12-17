package video

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSys builds a sysfs tree in a temp directory with the capture card
// (345f:2131) on usb1-port2. With peer set, usb2-port2 is the SuperSpeed
// twin. Ports usb1-port3 and usb2-port3 exist empty for the moved-card test.
type fakeSys struct {
	root, sys, dev, hc string
	port, peer         string
	usbDev             string
}

func newFakeSys(t *testing.T, peer bool) *fakeSys {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	mustDo(t, err)
	f := &fakeSys{root: root, sys: filepath.Join(root, "sys"), dev: filepath.Join(root, "dev")}
	f.hc = filepath.Join(f.sys, "devices", "pci0000:00", "0000:00:14.0")
	for _, n := range []string{"2", "3"} {
		p1 := filepath.Join(f.hc, "usb1", "1-0:1.0", "usb1-port"+n)
		mustDo(t, os.MkdirAll(p1, 0o755))
		mustDo(t, os.WriteFile(filepath.Join(p1, "disable"), []byte("0\n"), 0o644))
		if peer {
			p2 := filepath.Join(f.hc, "usb2", "2-0:1.0", "usb2-port"+n)
			mustDo(t, os.MkdirAll(p2, 0o755))
			mustDo(t, os.WriteFile(filepath.Join(p2, "disable"), []byte("0\n"), 0o644))
			mustDo(t, os.Symlink("../../../usb1/1-0:1.0/usb1-port"+n, filepath.Join(p2, "peer")))
			mustDo(t, os.Symlink("../../../usb2/2-0:1.0/usb2-port"+n, filepath.Join(p1, "peer")))
		}
	}
	mustDo(t, os.MkdirAll(filepath.Join(f.sys, "class", "video4linux"), 0o755))
	mustDo(t, os.MkdirAll(filepath.Join(f.dev, "v4l", "by-id"), 0o755))
	mustDo(t, os.Symlink("../../video0", filepath.Join(f.dev, "v4l", "by-id", "usb-card-video-index0")))
	f.plug(t, "2", peer)
	return f
}

// plug puts the card on socket n (USB device 1-n) as video0.
func (f *fakeSys) plug(t *testing.T, n string, peer bool) {
	t.Helper()
	f.port = filepath.Join(f.hc, "usb1", "1-0:1.0", "usb1-port"+n)
	f.peer = ""
	if peer {
		f.peer = filepath.Join(f.hc, "usb2", "2-0:1.0", "usb2-port"+n)
	}
	f.usbDev = filepath.Join(f.hc, "usb1", "1-"+n)
	v4l := filepath.Join(f.usbDev, "1-"+n+":1.0", "video4linux", "video0")
	mustDo(t, os.MkdirAll(v4l, 0o755))
	mustDo(t, os.WriteFile(filepath.Join(f.usbDev, "idVendor"), []byte("345f\n"), 0o444))
	mustDo(t, os.WriteFile(filepath.Join(f.usbDev, "idProduct"), []byte("2131\n"), 0o444))
	mustDo(t, os.Symlink("../1-0:1.0/usb1-port"+n, filepath.Join(f.usbDev, "port")))
	mustDo(t, os.Symlink("../../../1-"+n+":1.0", filepath.Join(v4l, "device")))
	mustDo(t, os.Symlink("../../devices/pci0000:00/0000:00:14.0/usb1/1-"+n+"/1-"+n+":1.0/video4linux/video0",
		filepath.Join(f.sys, "class", "video4linux", "video0")))
	mustDo(t, os.WriteFile(filepath.Join(f.dev, "video0"), nil, 0o644))
}

// unplug removes the card: device node, class entry and USB device
// directory go, the hub ports stay.
func (f *fakeSys) unplug(t *testing.T) {
	t.Helper()
	mustDo(t, os.RemoveAll(f.usbDev))
	mustDo(t, os.Remove(filepath.Join(f.sys, "class", "video4linux", "video0")))
	mustDo(t, os.Remove(filepath.Join(f.dev, "video0")))
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// recorder logs every write and can fail one chosen write.
type recorder struct {
	mu     sync.Mutex
	writes []string
	failOn string // "path=value" that fails
	failAs error
}

func (r *recorder) write(path, val string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	w := path + "=" + val
	r.writes = append(r.writes, w)
	if w == r.failOn {
		return r.failAs
	}
	return writeSysfs(path, val)
}

func (r *recorder) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.writes...)
}

func (f *fakeSys) cycler(rec *recorder) *PowerCycler {
	p := NewPowerCycler(filepath.Join(f.dev, "v4l", "by-id", "usb-card-video-index0"))
	p.SysRoot = f.sys
	p.OffTime = 10 * time.Millisecond
	if rec != nil {
		p.write = rec.write
	}
	return p
}

func sameList(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("writes\n got  %q\n want %q", got, want)
	}
}

func TestDiscoverWithPeer(t *testing.T) {
	f := newFakeSys(t, true)
	pp, err := f.cycler(nil).Discover()
	if err != nil {
		t.Fatal(err)
	}
	if pp.Port != f.port || pp.Peer != f.peer {
		t.Fatalf("got %+v, want port %s peer %s", pp, f.port, f.peer)
	}
}

func TestDiscoverWithoutPeer(t *testing.T) {
	f := newFakeSys(t, false)
	pp, err := f.cycler(nil).Discover()
	if err != nil {
		t.Fatal(err)
	}
	if pp.Port != f.port || pp.Peer != "" {
		t.Fatalf("got %+v, want port %s and no peer", pp, f.port)
	}
}

func TestDiscoverNotUSB(t *testing.T) {
	f := newFakeSys(t, false)
	link := filepath.Join(f.sys, "class", "video4linux", "video0")
	pci := filepath.Join(f.sys, "devices", "pci0000:00", "0000:03:00.0", "video4linux", "video0")
	mustDo(t, os.MkdirAll(pci, 0o755))
	mustDo(t, os.Symlink("../..", filepath.Join(pci, "device")))
	mustDo(t, os.Remove(link))
	mustDo(t, os.Symlink(pci, link))
	_, err := f.cycler(nil).Cycle(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not on USB") {
		t.Fatalf("err = %v, want not on USB", err)
	}
}

func TestCycleWriteOrder(t *testing.T) {
	f := newFakeSys(t, true)
	rec := &recorder{}
	detail, err := f.cycler(rec).Cycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	pd, cd := filepath.Join(f.peer, "disable"), filepath.Join(f.port, "disable")
	sameList(t, rec.got(), []string{pd + "=1", cd + "=1", cd + "=0", pd + "=0"})
	for _, p := range []string{pd, cd} {
		b, _ := os.ReadFile(p)
		if strings.TrimSpace(string(b)) != "0" {
			t.Errorf("%s left as %q", p, b)
		}
	}
	if !strings.Contains(detail, "capture card 345f:2131 on usb1-port2 (peer usb2-port2)") ||
		!strings.Contains(detail, "switched off for 10ms and on again") {
		t.Errorf("detail %q", detail)
	}
}

func TestCycleWithoutPeer(t *testing.T) {
	f := newFakeSys(t, false)
	rec := &recorder{}
	if _, err := f.cycler(rec).Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	cd := filepath.Join(f.port, "disable")
	sameList(t, rec.got(), []string{cd + "=1", cd + "=0"})
}

func TestCycleOffFailureStillSwitchesOn(t *testing.T) {
	f := newFakeSys(t, true)
	pd, cd := filepath.Join(f.peer, "disable"), filepath.Join(f.port, "disable")
	rec := &recorder{failOn: cd + "=1", failAs: errors.New("device busy")}
	_, err := f.cycler(rec).Cycle(context.Background())
	if err == nil || !strings.Contains(err.Error(), cd) {
		t.Fatalf("err = %v, want failure naming %s", err, cd)
	}
	sameList(t, rec.got(), []string{pd + "=1", cd + "=1", pd + "=0"})
}

func TestCycleCancelledStillSwitchesOn(t *testing.T) {
	f := newFakeSys(t, true)
	rec := &recorder{}
	p := f.cycler(rec)
	p.OffTime = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := p.Cycle(ctx)
	if err == nil || !strings.Contains(err.Error(), "cut short") {
		t.Fatalf("err = %v", err)
	}
	pd, cd := filepath.Join(f.peer, "disable"), filepath.Join(f.port, "disable")
	sameList(t, rec.got(), []string{pd + "=1", cd + "=1", cd + "=0", pd + "=0"})
}

func TestCyclePermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	f := newFakeSys(t, false)
	cd := filepath.Join(f.port, "disable")
	mustDo(t, os.Chmod(cd, 0o444))
	rec := &recorder{}
	_, err := f.cycler(rec).Cycle(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no write access to "+cd) {
		t.Fatalf("err = %v", err)
	}
	if len(rec.got()) != 0 {
		t.Fatalf("wrote %q although a file was not writable", rec.got())
	}
	// The same message when the write itself is refused.
	mustDo(t, os.Chmod(cd, 0o644))
	rec = &recorder{failOn: cd + "=1", failAs: os.ErrPermission}
	_, err = f.cycler(rec).Cycle(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no write access to "+cd) {
		t.Fatalf("err = %v", err)
	}
}

func TestCycleMissingDisableFile(t *testing.T) {
	f := newFakeSys(t, true)
	mustDo(t, os.Remove(filepath.Join(f.port, "disable")))
	rec := &recorder{}
	_, err := f.cycler(rec).Cycle(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no disable file") || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("err = %v", err)
	}
	if len(rec.got()) != 0 {
		t.Fatalf("wrote %q although a disable file was missing", rec.got())
	}
}

func TestCycleBusy(t *testing.T) {
	f := newFakeSys(t, false)
	rec := &recorder{}
	p := f.cycler(rec)
	p.OffTime = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := p.Cycle(ctx); done <- err }()
	cd := filepath.Join(f.port, "disable")
	deadline := time.Now().Add(5 * time.Second)
	for len(rec.got()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("first cycle never switched the port off")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := p.Cycle(context.Background()); !errors.Is(err, ErrBusy) {
		t.Fatalf("second cycle err = %v, want ErrBusy", err)
	}
	cancel()
	<-done
	sameList(t, rec.got(), []string{cd + "=1", cd + "=0"})
	p.OffTime = 10 * time.Millisecond
	if _, err := p.Cycle(context.Background()); err != nil {
		t.Fatalf("cycle after the first finished: %v", err)
	}
}

func TestCycleRepeatAfterDeviceVanished(t *testing.T) {
	f := newFakeSys(t, true)
	rec := &recorder{}
	p := f.cycler(rec)
	if _, err := p.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The card did not come back, the hub ports stay.
	f.unplug(t)
	rec.writes = nil
	detail, err := p.Cycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "socket found earlier") {
		t.Errorf("detail %q does not say the remembered port was used", detail)
	}
	pd, cd := filepath.Join(f.peer, "disable"), filepath.Join(f.port, "disable")
	sameList(t, rec.got(), []string{pd + "=1", cd + "=1", cd + "=0", pd + "=0"})

	// A fresh cycler has nothing remembered and says the device is missing.
	if _, err := f.cycler(nil).Cycle(context.Background()); err == nil || !strings.Contains(err.Error(), "capture card not found and no earlier port is remembered") {
		t.Fatalf("err = %v", err)
	}
}

func TestPowerCycleHandler(t *testing.T) {
	f := newFakeSys(t, true)
	p := f.cycler(&recorder{})

	decode := func(w *httptest.ResponseRecorder) cycleReply {
		t.Helper()
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("content type %q", ct)
		}
		var r cycleReply
		mustDo(t, json.Unmarshal(w.Body.Bytes(), &r))
		return r
	}

	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/video/power-cycle", nil))
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("GET: code %d, Allow %q", w.Code, w.Header().Get("Allow"))
	}
	if r := decode(w); r.OK || r.Detail == "" {
		t.Fatalf("GET reply %+v", r)
	}

	w = httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/video/power-cycle", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("POST: code %d body %s", w.Code, w.Body)
	}
	if r := decode(w); !r.OK || !strings.Contains(r.Detail, "switched off") {
		t.Fatalf("POST reply %+v", r)
	}

	mustDo(t, os.Remove(filepath.Join(f.port, "disable")))
	w = httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/video/power-cycle", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("failing POST: code %d", w.Code)
	}
	if r := decode(w); r.OK || !strings.Contains(r.Detail, "no disable file") {
		t.Fatalf("failing POST reply %+v", r)
	}
}

func TestCycleFollowsMovedCard(t *testing.T) {
	f := newFakeSys(t, true)
	rec := &recorder{}
	p := f.cycler(rec)
	if _, err := p.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.unplug(t)
	f.plug(t, "3", true)
	if found, d := p.CapturePort(); !found || d != "capture card 345f:2131 on usb1-port3 (peer usb2-port3)" {
		t.Fatalf("capture port %v %q", found, d)
	}
	rec.writes = nil
	detail, err := p.Cycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "usb1-port3") || strings.Contains(detail, "port2") {
		t.Errorf("detail %q", detail)
	}
	pd, cd := filepath.Join(f.peer, "disable"), filepath.Join(f.port, "disable")
	sameList(t, rec.got(), []string{pd + "=1", cd + "=1", cd + "=0", pd + "=0"})
}

func TestRefreshRemembersMovedCard(t *testing.T) {
	f := newFakeSys(t, false)
	p := f.cycler(&recorder{})
	p.Refresh()
	f.unplug(t)
	f.plug(t, "3", false)
	p.Refresh()
	f.unplug(t)
	found, d := p.CapturePort()
	if found || !strings.Contains(d, "capture card not found") || !strings.Contains(d, "last seen: capture card 345f:2131 on usb1-port3") {
		t.Fatalf("capture port %v %q", found, d)
	}
}

func TestCapturePortHandler(t *testing.T) {
	f := newFakeSys(t, true)
	p := f.cycler(nil)
	get := func(method string) (int, cycleReply) {
		t.Helper()
		w := httptest.NewRecorder()
		p.PortHandler().ServeHTTP(w, httptest.NewRequest(method, "/api/video/capture-port", nil))
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("content type %q", ct)
		}
		var r cycleReply
		mustDo(t, json.Unmarshal(w.Body.Bytes(), &r))
		return w.Code, r
	}
	if code, r := get(http.MethodPost); code != http.StatusMethodNotAllowed || r.OK {
		t.Fatalf("POST: %d %+v", code, r)
	}
	if code, r := get(http.MethodGet); code != http.StatusOK || !r.OK || r.Detail != "capture card 345f:2131 on usb1-port2 (peer usb2-port2)" {
		t.Fatalf("GET: %d %+v", code, r)
	}
	f.unplug(t)
	if _, r := get(http.MethodGet); r.OK || !strings.Contains(r.Detail, "last seen: capture card 345f:2131 on usb1-port2") {
		t.Fatalf("GET after unplug: %+v", r)
	}
	if _, r := get(http.MethodGet); r.OK || !strings.HasPrefix(r.Detail, "capture card not found") {
		t.Fatalf("GET after unplug: %+v", r)
	}
	p2 := f.cycler(nil)
	w := httptest.NewRecorder()
	p2.PortHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/video/capture-port", nil))
	var r cycleReply
	mustDo(t, json.Unmarshal(w.Body.Bytes(), &r))
	if r.OK || !strings.HasPrefix(r.Detail, "capture card not found and no earlier port is remembered") {
		t.Fatalf("GET with nothing remembered: %+v", r)
	}
}

func TestSupervisorCallsOnStart(t *testing.T) {
	bin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no true binary")
	}
	dev := filepath.Join(t.TempDir(), "video0")
	mustDo(t, os.WriteFile(dev, nil, 0o644))
	s := NewSupervisor(dev, bin, 8099)
	started := make(chan struct{}, 4)
	s.OnStart = func() { started <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("OnStart not called")
	}
	cancel()
	<-done
}
