package video

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"neokvm/internal/capchip"
)

// DefaultLowTime is how long the hot-plug line stays low in a replug.
const DefaultLowTime = 2 * time.Second

// ErrReplugBusy is returned while another replug is running.
var ErrReplugBusy = errors.New("a screen replug is already running, wait for it to finish")

// Replugger makes the target see its screen unplugged and plugged back in,
// by pulsing the HDMI hot-plug line of the capture card through the card's
// own chip. The card keeps its power and its USB link. It works only with
// the chip models package capchip knows, and says so for any other card.
type Replugger struct {
	Device  string        // video device, for example /dev/video0
	SysRoot string        // sysfs root, /sys outside tests
	LowTime time.Duration // time the hot-plug line stays low
	Gate    *CardGate     // shared with the other capture card actions, may be nil

	// open opens the chip behind a hidraw node. Tests replace it.
	open func(path string) (capchip.Transport, func() error, error)

	mu   sync.Mutex
	busy bool
}

// NewReplugger returns a Replugger for device using /sys and DefaultLowTime.
func NewReplugger(device string) *Replugger {
	return &Replugger{Device: device, SysRoot: "/sys", LowTime: DefaultLowTime}
}

func openHIDRaw(path string) (capchip.Transport, func() error, error) {
	h, err := capchip.Open(path)
	if err != nil {
		return nil, nil, err
	}
	return h, h.Close, nil
}

// Available reports whether the capture card is one whose hot-plug line can
// be pulsed. It reads sysfs only and sends nothing to the card. The card is
// looked up from the video device on every call.
func (r *Replugger) Available() (bool, string) {
	d, err := capchip.Find(r.SysRoot, r.Device)
	if err != nil {
		return false, "screen replug not available: " + err.Error()
	}
	return true, "screen replug through " + d.Model + " (" + d.USBID + ")"
}

// Replug pulls the hot-plug line low, waits LowTime and sets it high again.
// Only one replug runs at a time.
func (r *Replugger) Replug() (string, error) {
	if !r.Gate.enter() {
		return "", ErrCardBusy
	}
	defer r.Gate.leave()
	r.mu.Lock()
	if r.busy {
		r.mu.Unlock()
		return "", ErrReplugBusy
	}
	r.busy = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.busy = false
		r.mu.Unlock()
	}()

	d, err := capchip.Find(r.SysRoot, r.Device)
	if err != nil {
		return "", err
	}
	open := r.open
	if open == nil {
		open = openHIDRaw
	}
	t, closeFn, err := open(d.Path)
	if err != nil {
		return "", err
	}
	defer closeFn()
	if err := capchip.New(t).Pulse(r.LowTime, true); err != nil {
		return "", err
	}
	return fmt.Sprintf("screen unplugged for %s and plugged back in through %s, the target should send a picture again within a few seconds", r.LowTime, d.Model), nil
}

// ServeHTTP answers GET with JSON {"ok": available, "detail": text} and runs
// one replug for a POST, with the same JSON shape.
func (r *Replugger) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		ok, detail := r.Available()
		replyJSON(w, http.StatusOK, ok, detail)
	case http.MethodPost:
		log.Printf("video: screen replug on %s started", r.Device)
		detail, err := r.Replug()
		if err != nil {
			msg := strings.ReplaceAll(err.Error(), "\n", "; ")
			log.Printf("video: screen replug failed: %s", msg)
			code := http.StatusInternalServerError
			if errors.Is(err, ErrReplugBusy) || errors.Is(err, ErrCardBusy) {
				code = http.StatusConflict
			}
			replyJSON(w, code, false, msg)
			return
		}
		log.Printf("video: screen replug done: %s", detail)
		replyJSON(w, http.StatusOK, true, detail)
	default:
		w.Header().Set("Allow", "GET, POST")
		replyJSON(w, http.StatusMethodNotAllowed, false, "use GET to ask and POST to replug the screen")
	}
}
