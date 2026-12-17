package serialhub

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Lines is the state of the four input control lines of a serial port. They
// are driven by the machine on the far end, so they show whether it is
// powered and has its port in use, with no text needed.
type Lines struct{ CTS, DSR, DCD, RI bool }

func (l Lines) String() string {
	on := func(b bool) string {
		if b {
			return "on"
		}
		return "off"
	}
	return fmt.Sprintf("CTS %s, DSR %s, DCD %s, RI %s", on(l.CTS), on(l.DSR), on(l.DCD), on(l.RI))
}

// LineReader is implemented by ports that can report their control lines.
// Reading them sends nothing and changes nothing on the port.
type LineReader interface {
	Lines() (Lines, error)
}

// linePoll is how often the control lines are read while the port is open.
var linePoll = 250 * time.Millisecond

type devicePort struct{ *os.File }

func (d devicePort) Lines() (Lines, error) {
	rc, err := d.File.SyscallConn()
	if err != nil {
		return Lines{}, err
	}
	var bits int
	var ierr error
	if err := rc.Control(func(fd uintptr) { bits, ierr = unix.IoctlGetInt(int(fd), unix.TIOCMGET) }); err != nil {
		return Lines{}, err
	}
	if ierr != nil {
		return Lines{}, ierr
	}
	return Lines{
		CTS: bits&unix.TIOCM_CTS != 0, DSR: bits&unix.TIOCM_DSR != 0,
		DCD: bits&unix.TIOCM_CAR != 0, RI: bits&unix.TIOCM_RNG != 0,
	}, nil
}

// lineLoop watches the control lines of an open port. A change counts once
// two readings in a row agree. Changes go to the event journal. It only
// observes: nothing is sent and no log is started or ended by it.
func (h *Hub) lineLoop(pc *portConn, lr LineReader) {
	t := time.NewTicker(linePoll)
	defer t.Stop()
	var cand Lines
	have := false
	for {
		select {
		case <-pc.done:
			return
		case <-t.C:
		}
		l, err := lr.Lines()
		if err != nil {
			return // this device cannot report its lines
		}
		if !have || l != cand {
			cand, have = l, true
			continue
		}
		h.mu.Lock()
		if h.cur != pc {
			h.mu.Unlock()
			return
		}
		if !h.linesKnown || h.lines != l {
			what := "control lines changed: "
			if !h.linesKnown {
				what = "control lines at port open: "
			}
			h.lines, h.linesKnown = l, true
			if h.slog != nil {
				h.slog.event(h.now(), what+l.String())
			}
			h.notify()
		}
		h.mu.Unlock()
	}
}

// LinesState describes the control lines for the status page, or "" when
// they are not known.
func (h *Hub) LinesState() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.linesKnown {
		return ""
	}
	return "control lines: " + h.lines.String()
}
