// Package serialhub shares one serial port between websocket clients.
//
// Safety rules, kept on purpose because the port is a live server console:
// the port is opened only while a client is connected (or, with Hold, for as
// long as the server runs), only the configured path is opened, an exclusive
// flock is taken without waiting, no break is ever sent, the hub never writes
// bytes of its own to the port, and only armed clients can send bytes.
package serialhub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// RingSize is how much recent output is replayed to a client that joins.
const RingSize = 64 << 10

// minOpenGap stops repeated open attempts from hammering the device.
const minOpenGap = time.Second

// Port states.
const (
	StateClosed = "closed"
	StateOpen   = "open"
	StateBusy   = "busy"
	StateError  = "error"
	StateMiss   = "missing"
)

// Msg is one message queued for a client.
type Msg struct {
	Binary bool
	Data   []byte
}

// Client is one connected viewer. It starts view-only.
type Client struct {
	out    chan Msg
	done   chan struct{}
	armed  bool // guarded by Hub.mu
	kicked bool // guarded by Hub.mu
}

// NewClient returns an unarmed client.
func NewClient() *Client {
	return &Client{out: make(chan Msg, 1024), done: make(chan struct{})}
}

// Out delivers messages for this client.
func (c *Client) Out() <-chan Msg { return c.out }

// Done is closed when the hub drops the client (too slow, or shutdown).
func (c *Client) Done() <-chan struct{} { return c.done }

type portConn struct {
	p    Port
	wq   chan []byte
	done chan struct{}
}

// Hub owns the serial port and the connected clients.
type Hub struct {
	path string
	baud int
	open Opener
	now  func() time.Time

	// OnStatus is called after anything Status reports may have changed. It may run
	// with the caller's lock held, so it must not block and must not call back
	// in. Set it before the first use. It also
	// covers LogState and LinesState.
	OnStatus func()

	mu      sync.Mutex
	clients map[*Client]struct{}
	cur     *portConn
	ring    *ring
	state   string
	detail  string
	lastTry time.Time
	pending bool // a deferred open is scheduled
	closed  bool

	hold       bool          // keep the port open with no clients
	stop       chan struct{} // closed by Close
	slog       *sessionLog   // history files, nil when off
	recorded   int64         // bytes recorded since the start
	lines      Lines         // input control lines of the open port
	linesKnown bool
	lastInput  time.Time // when a client last sent bytes to the port
}

// holdRetry is how often a held port is reopened after it failed or was busy.
const holdRetry = 5 * time.Second

// Hold opens the port now and keeps it open while the server runs, with or
// without clients, so that output is recorded when no console tab is open.
// A failed or busy port is tried again every few seconds. Opening sends no
// bytes.
func (h *Hub) Hold() {
	h.mu.Lock()
	if h.hold || h.closed {
		h.mu.Unlock()
		return
	}
	h.hold = true
	h.tryOpenLocked()
	h.mu.Unlock()
	go func() {
		t := time.NewTicker(holdRetry)
		defer t.Stop()
		for {
			select {
			case <-h.stop:
				return
			case <-t.C:
				h.mu.Lock()
				if !h.closed && h.cur == nil {
					h.tryOpenLocked()
				}
				h.mu.Unlock()
			}
		}
	}()
}

// recordLocked stores output in the replay history and the history files and
// sends it to every client. own marks text the hub made itself. It never
// writes to the port.
func (h *Hub) recordLocked(data []byte, own bool) {
	h.ring.Write(data)
	h.recorded += int64(len(data))
	if h.slog != nil {
		before := h.logKeyLocked()
		now := h.now()
		typed := !h.lastInput.IsZero() && now.Sub(h.lastInput) < inputQuiet
		h.slog.write(data, own, now, typed)
		if h.logKeyLocked() != before {
			h.notify()
		}
	}
	msg := Msg{Binary: true, Data: append([]byte(nil), data...)}
	for c := range h.clients {
		h.sendLocked(c, msg)
	}
}

// New returns a hub for one device path. Nothing is opened until a client joins.
func New(path string, baud int, open Opener) *Hub {
	return &Hub{
		path: path, baud: baud, open: open, now: time.Now,
		clients: map[*Client]struct{}{},
		ring:    newRing(RingSize),
		state:   StateClosed,
		stop:    make(chan struct{}),
	}
}

// ErrStopped is returned by Join after Close.
var ErrStopped = errors.New("serial hub stopped")

// Join adds a client, opens the port if needed and replays recent output.
func (h *Hub) Join(c *Client) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrStopped
	}
	h.clients[c] = struct{}{}
	h.notify()
	// History first. The ring is kept across port closes, so a client that
	// joins later still sees what the port printed earlier.
	if b := h.ring.Bytes(); len(b) > 0 {
		h.sendLocked(c, Msg{Binary: true, Data: b})
	}
	if h.cur == nil {
		if h.tryOpenLocked() {
			return nil // state already broadcast
		}
		h.scheduleOpenLocked()
	}
	h.sendLocked(c, h.stateMsgLocked(c))
	return nil
}

// Leave removes a client. The port closes when the last client leaves.
func (h *Hub) Leave(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.clients[c]; !ok {
		return
	}
	delete(h.clients, c)
	c.armed = false
	if len(h.clients) == 0 && !h.hold {
		if h.cur != nil {
			h.closePortLocked(StateClosed, "")
		} else if h.state != StateClosed {
			h.state, h.detail = StateClosed, ""
		}
	}
	h.notify()
}

// SetArmed arms or disarms a client and tells it the result.
func (h *Hub) SetArmed(c *Client, on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.clients[c]; !ok {
		return
	}
	c.armed = on
	h.sendLocked(c, h.stateMsgLocked(c))
}

// Reopen tries to open the port again after a failure.
func (h *Hub) Reopen(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.clients[c]; !ok {
		return
	}
	if h.cur == nil {
		if h.tryOpenLocked() {
			return
		}
		h.scheduleOpenLocked()
	}
	h.sendLocked(c, h.stateMsgLocked(c))
}

// Input forwards bytes from a client to the port. Bytes from an unarmed
// client, or sent while the port is closed, are dropped. It reports whether
// the bytes were queued.
func (h *Hub) Input(c *Client, data []byte) bool {
	h.mu.Lock()
	if _, ok := h.clients[c]; !ok || !c.armed || h.cur == nil || len(data) == 0 {
		h.mu.Unlock()
		return false
	}
	pc := h.cur
	h.lastInput = h.now()
	h.mu.Unlock()
	buf := append([]byte(nil), data...)
	select {
	case pc.wq <- buf:
		return true
	case <-pc.done:
		return false
	}
}

// Status reports the port state for the status page.
func (h *Hub) Status() (state, detail string) {
	h.mu.Lock()
	state, detail = h.state, h.detail
	n := len(h.clients)
	h.mu.Unlock()
	if state == StateClosed {
		if _, err := os.Stat(h.path); err != nil {
			return StateMiss, fmt.Sprintf("%s not found", h.path)
		}
		return StateClosed, fmt.Sprintf("%s present, opens when a console tab is connected", h.path)
	}
	if state == StateOpen {
		detail = fmt.Sprintf("%s at %d baud, %d client(s)", h.path, h.baud, n)
	}
	return state, detail
}

// Close closes the port and drops every client.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		close(h.stop)
	}
	h.closed = true
	if h.cur != nil {
		h.closePortLocked(StateClosed, "server stopping")
	}
	if h.slog != nil {
		h.slog.close()
	}
	for c := range h.clients {
		h.kickLocked(c)
	}
	h.notify()
}

// consoleNote returns the bytes that show a notice of our own in the
// console. They go to the clients and the history, never to the port.
//
// The notice is drawn on a row of its own above the line the cursor is on.
// That line (a prompt, with whatever is typed after it) moves down one row
// unchanged and the cursor goes back to where it was on it, so typing
// carries on as before. Nothing is sent to the target to redraw a prompt.
//
//	ESC D  ESC M   make room: scroll up one row when on the last row
//	ESC 7          save the cursor and the text attributes
//	ESC [ L  CR    open a blank row here; the current line moves down
//	ESC [ ? 7 l    no wrapping, so a long notice cannot run into the line below
//	ESC [ 0 m      plain text
//	ESC [ ? 7 h    wrapping back on
//	ESC 8  ESC [ B back to the saved place, then down one row to the moved line
func consoleNote(text string) []byte {
	return []byte("\x1bD\x1bM\x1b7\x1b[L\r\x1b[?7l\x1b[0m[neokvm: " + text + "]\x1b[?7h\x1b8\x1b[B")
}

// reopenMark marks the place where output was missed while the port was closed.
var reopenMark = consoleNote("port reopened, output while it was closed is not shown")

// scheduleOpenLocked arranges one open attempt for when the open limit allows
// it. Without it a client that joins inside the limit would stay on a closed
// port until it asked again.
func (h *Hub) scheduleOpenLocked() {
	if h.pending || h.closed {
		return
	}
	d := minOpenGap - h.now().Sub(h.lastTry)
	if d < 10*time.Millisecond {
		d = 10 * time.Millisecond
	}
	h.pending = true
	time.AfterFunc(d, h.deferredOpen)
}

func (h *Hub) deferredOpen() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pending = false
	if h.closed || h.cur != nil || len(h.clients) == 0 {
		return
	}
	if !h.tryOpenLocked() {
		h.scheduleOpenLocked()
	}
}

func (h *Hub) tryOpenLocked() bool {
	if !h.lastTry.IsZero() && h.now().Sub(h.lastTry) < minOpenGap {
		return false
	}
	h.lastTry = h.now()
	p, err := h.open(h.path, h.baud)
	if err != nil {
		if errors.Is(err, ErrBusy) {
			h.state, h.detail = StateBusy, ErrBusy.Error()
		} else {
			h.state, h.detail = StateError, err.Error()
		}
		h.broadcastStateLocked()
		h.notify()
		return true
	}
	pc := &portConn{p: p, wq: make(chan []byte, 64), done: make(chan struct{})}
	h.cur = pc
	if len(h.ring.Bytes()) > 0 {
		h.recordLocked(reopenMark, true)
	}
	h.state, h.detail = StateOpen, ""
	go h.readLoop(pc)
	go h.writeLoop(pc)
	if lr, ok := p.(LineReader); ok {
		go h.lineLoop(pc, lr)
	}
	h.broadcastStateLocked()
	h.notify()
	return true
}

func (h *Hub) closePortLocked(state, detail string) {
	pc := h.cur
	h.cur = nil
	close(pc.done)
	pc.p.Close()
	h.linesKnown = false
	h.state, h.detail = state, detail
	h.broadcastStateLocked()
	h.notify()
}

// notify calls OnStatus when it is set.
func (h *Hub) notify() {
	if h.OnStatus != nil {
		h.OnStatus()
	}
}

// logKey is what LogState reads from the recorder.
type logKey struct {
	on, paused, open, ended bool
	why, name               string
}

func (h *Hub) logKeyLocked() logKey {
	s := h.slog
	if s == nil {
		return logKey{}
	}
	return logKey{on: true, paused: s.paused, open: s.f != nil, ended: s.ended, why: s.why, name: s.name}
}

func (h *Hub) readLoop(pc *portConn) {
	buf := make([]byte, 4096)
	for {
		n, err := pc.p.Read(buf)
		if n > 0 {
			h.output(pc, buf[:n])
		}
		if err != nil {
			h.portFailed(pc, "read", err)
			return
		}
		if n == 0 {
			h.portFailed(pc, "read", io.EOF)
			return
		}
	}
}

func (h *Hub) writeLoop(pc *portConn) {
	for {
		select {
		case b := <-pc.wq:
			if _, err := pc.p.Write(b); err != nil {
				h.portFailed(pc, "write", err)
				return
			}
		case <-pc.done:
			return
		}
	}
}

func (h *Hub) output(pc *portConn, data []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cur != pc {
		return
	}
	h.recordLocked(data, false)
}

// portFailed closes the port after an error. It does not retry; a client
// reopens it with a reconnect or a reopen message.
func (h *Hub) portFailed(pc *portConn, op string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cur != pc {
		return
	}
	h.closePortLocked(StateError, fmt.Sprintf("port closed after %s error: %v", op, err))
}

func (h *Hub) sendLocked(c *Client, m Msg) {
	if c.kicked {
		return
	}
	select {
	case c.out <- m:
	default:
		h.kickLocked(c) // too slow to keep up
	}
}

func (h *Hub) kickLocked(c *Client) {
	if !c.kicked {
		c.kicked = true
		close(c.done)
	}
}

func (h *Hub) broadcastStateLocked() {
	for c := range h.clients {
		h.sendLocked(c, h.stateMsgLocked(c))
	}
}

type stateJSON struct {
	Type    string `json:"type"`
	Port    string `json:"port"`
	Detail  string `json:"detail"`
	Armed   bool   `json:"armed"`
	Device  string `json:"device"`
	Baud    int    `json:"baud"`
	Clients int    `json:"clients"`
}

func (h *Hub) stateMsgLocked(c *Client) Msg {
	b, _ := json.Marshal(stateJSON{
		Type: "state", Port: h.state, Detail: h.detail, Armed: c.armed,
		Device: h.path, Baud: h.baud, Clients: len(h.clients),
	})
	return Msg{Data: b}
}
