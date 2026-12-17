package video

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// DefaultOffTime is how long the capture card's USB socket stays switched off.
const DefaultOffTime = 2 * time.Second

// ErrBusy is returned while another USB socket restart is running.
var ErrBusy = errors.New("a USB socket restart of the capture card is already running, wait for it to finish")

var (
	usbInterfaceName = regexp.MustCompile(`^\d+-\d+(\.\d+)*:\d+\.\d+$`)
	usbDeviceName    = regexp.MustCompile(`^\d+-\d+(\.\d+)*$`)
)

// PortPaths describe the capture card and its USB socket. Port and Peer are
// sysfs hub port directories. Peer is the SuperSpeed or high speed twin of
// the same socket, or "" when the port has none. No socket is ever configured:
// these always come from the video device through sysfs.
type PortPaths struct {
	Port    string
	Peer    string
	Vendor  string // idVendor of the USB device, "" when unreadable
	Product string // idProduct of the USB device, "" when unreadable
}

// String is the plain description, for example
// "capture card 345f:2131 on usb1-port3".
func (pp PortPaths) String() string {
	id := "with unknown USB ID"
	if pp.Vendor != "" && pp.Product != "" {
		id = pp.Vendor + ":" + pp.Product
	}
	s := "capture card " + id + " on " + filepath.Base(pp.Port)
	if pp.Peer != "" {
		s += " (peer " + filepath.Base(pp.Peer) + ")"
	}
	return s
}

// PowerCycler switches the USB socket of the capture card off and on through
// the hub port's sysfs disable file. Whether the card loses power depends on
// the hub: some cut 5 V, others only drop the USB data link.
type PowerCycler struct {
	Device  string        // video device, for example /dev/video0, may be a symlink
	SysRoot string        // sysfs root, /sys outside tests
	OffTime time.Duration // time the socket stays off
	Gate    *CardGate     // shared with the other capture card actions, may be nil

	// write puts val into the sysfs file at path. Tests replace it.
	write func(path, val string) error

	mu   sync.Mutex
	busy bool
	last *PortPaths // result of the last discovery that succeeded
}

// NewPowerCycler returns a cycler for device using /sys and DefaultOffTime.
func NewPowerCycler(device string) *PowerCycler {
	return &PowerCycler{Device: device, SysRoot: "/sys", OffTime: DefaultOffTime}
}

// Discover finds the hub port (and its peer) that the video device hangs off.
// It only reads sysfs.
func (p *PowerCycler) Discover() (PortPaths, error) {
	real, err := filepath.EvalSymlinks(p.Device)
	if err != nil {
		return PortPaths{}, fmt.Errorf("capture device %s not found", p.Device)
	}
	name := filepath.Base(real)
	cls := filepath.Join(p.SysRoot, "class", "video4linux", name)
	iface, err := filepath.EvalSymlinks(filepath.Join(cls, "device"))
	if err != nil {
		return PortPaths{}, fmt.Errorf("capture device %s (%s) has no sysfs device link under %s, it is not a video4linux device", p.Device, name, cls)
	}
	dev := filepath.Dir(iface)
	if !usbInterfaceName.MatchString(filepath.Base(iface)) || !usbDeviceName.MatchString(filepath.Base(dev)) {
		return PortPaths{}, fmt.Errorf("capture device %s is not on USB (its sysfs device is %s), so there is no USB socket to switch off", p.Device, iface)
	}
	port, err := filepath.EvalSymlinks(filepath.Join(dev, "port"))
	if err != nil {
		return PortPaths{}, fmt.Errorf("USB device %s has no port link, the kernel does not expose its hub port", dev)
	}
	pp := PortPaths{Port: port, Vendor: readID(dev, "idVendor"), Product: readID(dev, "idProduct")}
	peer, err := filepath.EvalSymlinks(filepath.Join(port, "peer"))
	switch {
	case err == nil:
		pp.Peer = peer
	case !errors.Is(err, fs.ErrNotExist):
		return PortPaths{}, fmt.Errorf("read peer link of %s: %w", port, err)
	}
	return pp, nil
}

func readID(dir, name string) string {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// paths runs Discover and remembers the result. When the device is gone, for
// example after a restart it did not come back from, the paths remembered
// from the last successful discovery are used so the restart can be repeated.
// remembered reports that the earlier paths were used.
func (p *PowerCycler) paths() (pp PortPaths, remembered bool, err error) {
	pp, err = p.Discover()
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == nil {
		p.last = &pp
		return pp, false, nil
	}
	if p.last != nil {
		return *p.last, true, err
	}
	return PortPaths{}, false, fmt.Errorf("capture card not found and no earlier port is remembered: %w", err)
}

// Refresh discovers the socket again and remembers it, so a card moved to
// another socket is followed. The supervisor calls it every time the stream
// starts. A failed discovery keeps the earlier result.
func (p *PowerCycler) Refresh() {
	p.paths()
}

// CapturePort discovers the card now and describes it. found is false when
// the card is not present, whether or not an earlier socket is remembered.
func (p *PowerCycler) CapturePort() (found bool, detail string) {
	pp, remembered, err := p.paths()
	switch {
	case err == nil:
		return true, pp.String()
	case remembered:
		return false, "capture card not found (" + err.Error() + "), last seen: " + pp.String() + ", a USB socket restart uses that socket"
	}
	return false, err.Error()
}

// order lists the disable files in switch-off order: peer first, then port.
func (pp PortPaths) order() []string {
	var out []string
	if pp.Peer != "" {
		out = append(out, filepath.Join(pp.Peer, "disable"))
	}
	return append(out, filepath.Join(pp.Port, "disable"))
}

// checkDisable reports a missing or unwritable disable file before anything
// is switched off.
func checkDisable(path string) error {
	if _, err := os.Stat(path); err != nil {
		return explain(path, "1", err)
	}
	if err := syscall.Access(path, 2 /* W_OK */); err != nil {
		return explain(path, "1", err)
	}
	return nil
}

func explain(path, val string, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("no disable file %s: the kernel or this hub does not support switching the port off", path)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("permission denied: the server user has no write access to %s", path)
	}
	return fmt.Errorf("write %q to %s: %w", val, path, err)
}

func writeSysfs(path, val string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(val)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Cycle switches the socket off, waits OffTime and switches it on again. The
// port is found from the video device on every call. The "0" writes are
// always attempted for every file that took a "1", even when a later "1"
// write failed or ctx is cancelled. Only one cycle runs at a time.
func (p *PowerCycler) Cycle(ctx context.Context) (string, error) {
	if !p.Gate.enter() {
		return "", ErrCardBusy
	}
	defer p.Gate.leave()
	p.mu.Lock()
	if p.busy {
		p.mu.Unlock()
		return "", ErrBusy
	}
	p.busy = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.busy = false
		p.mu.Unlock()
	}()

	write := p.write
	if write == nil {
		write = writeSysfs
	}
	// Every path is resolved here, before anything is switched off, since
	// the device directory disappears once the port is off.
	pp, remembered, err := p.paths()
	note := ""
	switch {
	case remembered:
		note = "capture card not found (" + err.Error() + "), used the socket found earlier. "
	case err != nil:
		return "", err
	}
	files := pp.order()
	for _, f := range files {
		if err := checkDisable(f); err != nil {
			return "", err
		}
	}

	var off []string
	var offErr error
	for _, f := range files {
		if err := write(f, "1"); err != nil {
			offErr = explain(f, "1", err)
			break
		}
		off = append(off, f)
	}
	cut := false
	if offErr == nil {
		t := time.NewTimer(p.OffTime)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			cut = true
		}
	}
	var onErrs []error
	for i := len(off) - 1; i >= 0; i-- {
		if err := write(off[i], "0"); err != nil {
			onErrs = append(onErrs, fmt.Errorf("socket may still be off: %w", explain(off[i], "0", err)))
		}
	}

	if offErr != nil || len(onErrs) > 0 {
		return "", errors.Join(append([]error{offErr}, onErrs...)...)
	}
	if cut {
		return "", fmt.Errorf("USB socket restart cut short because the request was cancelled, %s switched on again", pp)
	}
	return fmt.Sprintf("%s%s: USB socket switched off for %s and on again", note, pp, p.OffTime), nil
}

type cycleReply struct {
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

func replyJSON(w http.ResponseWriter, code int, ok bool, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(cycleReply{OK: ok, Detail: detail})
}

// ServeHTTP runs one USB socket restart for a POST and replies with JSON
// {"ok": bool, "detail": text}. Other methods are refused.
func (p *PowerCycler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		replyJSON(w, http.StatusMethodNotAllowed, false, "use POST to restart the capture card USB socket")
		return
	}
	log.Printf("video: USB socket restart of the capture card on %s started", p.Device)
	detail, err := p.Cycle(r.Context())
	if err != nil {
		msg := strings.ReplaceAll(err.Error(), "\n", "; ")
		log.Printf("video: USB socket restart failed: %s", msg)
		code := http.StatusInternalServerError
		if errors.Is(err, ErrBusy) || errors.Is(err, ErrCardBusy) {
			code = http.StatusConflict
		}
		replyJSON(w, code, false, msg)
		return
	}
	log.Printf("video: USB socket restart done: %s", detail)
	replyJSON(w, http.StatusOK, true, detail)
}

// PortHandler answers GET with JSON {"ok": found, "detail": text} describing
// the capture card and its USB socket, found again on every request.
func (p *PowerCycler) PortHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", http.MethodGet)
			replyJSON(w, http.StatusMethodNotAllowed, false, "use GET to read the capture card socket")
			return
		}
		found, detail := p.CapturePort()
		replyJSON(w, http.StatusOK, found, detail)
	})
}
