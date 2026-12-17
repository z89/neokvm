// Package keysweb is the server side of docs/keys-web.md: a websocket that
// lets one web page at a time drive the keys board, through a keysproto
// client on one TCP connection to keysbridge.
//
// One goroutine sends every request to the board, from a single queue.
// Control changes put a release into that queue at the moment they happen,
// and every page request carries the control generation it was accepted
// under, so nothing from a page is sent after the release that ended its
// control.
//
// The package never logs a key, a button, a position or text.
package keysweb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"sync"
	"time"

	kp "neokvm/internal/keysproto"
)

// Timing defaults.
const (
	DefaultRetry       = time.Second             // pause before dialling keysbridge again
	DefaultSilence     = 1000 * time.Millisecond // control ends after this long without a message
	DefaultPoll        = 100 * time.Millisecond  // how often queued is read for the state message
	DefaultDialTimeout = 2 * time.Second
	maxQueue           = 1024 // waiting page requests across all pages
	releaseTimeout     = 3 * time.Second
)

// Dialer opens the connection to keysbridge.
type Dialer func(ctx context.Context) (io.ReadWriteCloser, error)

// TCPDialer dials keysbridge at addr.
func TCPDialer(addr string) Dialer {
	return func(ctx context.Context) (io.ReadWriteCloser, error) {
		return kp.DialBridge(ctx, addr, DefaultDialTimeout)
	}
}

// Config sets up a Hub.
type Config struct {
	Addr        string        // keysbridge address, for the log and Status
	Dial        Dialer        // opens the connection, TCPDialer(Addr) when nil
	Retry       time.Duration // default DefaultRetry
	Silence     time.Duration // default DefaultSilence
	Poll        time.Duration // default DefaultPoll
	DialTimeout time.Duration // default DefaultDialTimeout
	Client      kp.Options    // client tuning; OnChange is set by the hub
	Logf        func(format string, args ...any)

	// OnStatus is called after anything Status reports may have changed. It may run
	// with the caller's lock held, so it must not block and must not call back
	// in. Set it before the first use.
	OnStatus func()
}

// Feature states for Status.
const (
	StateBridgeDown = "bridge-down"
	StateLinkDown   = "link-down"
	StateReady      = "ready"
)

type opKind int

const (
	opInput   opKind = iota // a page request
	opText                  // a text job
	opRelease               // release everything
	opMode                  // set the remembered mouse mode on the board
)

// op is one entry of the send queue.
type op struct {
	kind opKind
	p    *page
	gen  uint64
	t    string

	req    kp.Request // kbd, btn, consumer, guarded, layout, reconnect
	ax, ay int        // abs
	dx, dy int        // rel
	wv, wh int        // wheel
	mode   kp.Mode
	layout kp.Layout
	action kp.Action

	states []kp.KeyState
	n      int
	delay  time.Duration
	at     time.Time // when the page message arrived, for the delay figures
	lock   bool      // a kbd state that holds a lock key
	id     *int      // the id of a kbd or consumer message, section 8
	// ctx ends with the control the op was accepted under; a text job has
	// its own child that release also cancels. Forced releases have none.
	ctx    context.Context
	cancel context.CancelFunc
}

// Hub keeps the link to keysbridge and serves /keys/ws.
type Hub struct {
	cfg    Config
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wake   chan struct{}

	mu         sync.Mutex
	closed     bool
	pages      map[*page]struct{}
	nextID     int
	controller *page
	ctlGen     uint64
	ctlCtx     context.Context    // ends when the current control ends
	ctlCancel  context.CancelFunc // nil while no page has control
	ctlChanged time.Time          // last change of control
	lastSeen   time.Time
	silence    *time.Timer

	bridge    bool
	client    *kp.Client
	clientGen uint64
	board     kp.State
	fw        string

	wantMode       kp.Mode // the mode pages asked for, absolute by default
	boardMode      kp.Mode // the mode the board is in, when boardModeKnown
	boardModeKnown bool
	modeOpQueued   bool

	job   *op // the running or waiting text job
	queue []*op

	notified statusKey // what Status read when OnStatus was last called

	// Delay figures since the last stats message, section 7 of the contract.
	lagKbd, lagMouse, lagLock lagStat
	statsAt                   time.Time
	lockAt                    time.Time // arrival of the last lock key press, zero when none waits
	lockFrom                  kp.LEDs   // the lock lights at that moment
}

// StatsEvery is how often the delay figures go to the page with control.
const StatsEvery = 500 * time.Millisecond

// lockWait bounds the wait for the target to answer a lock key.
const lockWait = time.Second

// deliverWait bounds the wait for an empty board queue after an input
// with an id (section 8).
const deliverWait = time.Second

// errMsg is an err answer to o that repeats its id.
func (o *op) errMsg(code, msg string) []byte { return errID(o.t, code, msg, o.id) }

// lagStat collects delays between two stats messages.
type lagStat struct {
	n        int
	sum, max time.Duration
}

func (s *lagStat) add(d time.Duration) {
	s.n++
	s.sum += d
	if d > s.max {
		s.max = d
	}
}

// take returns the collected figures in milliseconds and empties s.
func (s *lagStat) take() Lag {
	l := Lag{N: s.n}
	if s.n > 0 {
		ms := func(d time.Duration) float64 { return math.Round(float64(d)/float64(time.Millisecond)*10) / 10 }
		l.Avg, l.Max = ms(s.sum/time.Duration(s.n)), ms(s.max)
	}
	*s = lagStat{}
	return l
}

// noteDone records how long an accepted input took from the page message to
// the board's answer. A lock key also starts the wait for its light.
func (h *Hub) noteDone(o *op, c *kp.Client) {
	d := time.Since(o.at)
	h.mu.Lock()
	if !o.p.metrics {
		h.mu.Unlock()
		return
	}
	switch o.t {
	case "kbd", "consumer":
		h.lagKbd.add(d)
	default:
		h.lagMouse.add(d)
	}
	probe := o.lock && h.lockAt.IsZero()
	if probe {
		h.lockAt, h.lockFrom = o.at, h.board.Last.LEDs
	}
	h.mu.Unlock()
	if probe {
		go h.lockProbe(c)
	}
}

// lockProbe asks the board for its state every few milliseconds until the
// lock lights change, so the light delay is not rounded to the heartbeat.
// It sends nothing to the target.
func (h *Hub) lockProbe(c *kp.Client) {
	ctx, cancel := context.WithTimeout(h.ctx, lockWait)
	defer cancel()
	for {
		h.mu.Lock()
		waiting := !h.lockAt.IsZero()
		h.mu.Unlock()
		if !waiting {
			return
		}
		if _, err := c.Do(ctx, kp.Ping()); err != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Millisecond):
			continue
		}
		break
	}
	h.mu.Lock()
	h.lockAt = time.Time{}
	h.mu.Unlock()
}

// pushStatsLocked sends the delay figures to the page with control, when it
// asked for them and there is something to report.
func (h *Hub) pushStatsLocked() {
	if time.Since(h.statsAt) < StatsEvery {
		return
	}
	h.statsAt = time.Now()
	m := StatsMsg{T: "stats", Kbd: h.lagKbd.take(), Mouse: h.lagMouse.take(), Lock: h.lagLock.take()}
	if p := h.controller; p != nil && p.metrics && m.Kbd.N+m.Mouse.N+m.Lock.N > 0 {
		p.push(marshal(m))
	}
}

// statusKey is everything Status reads that can change.
type statusKey struct {
	bridge, link, configured, suspended, simple, control bool
	fw                                                   string
	mode                                                 kp.Mode
	pages                                                int
}

// notifyLocked calls OnStatus when anything Status reads changed since the
// last call, so heartbeat replies and queue counts do not call it.
func (h *Hub) notifyLocked() {
	f := h.board.Last.Flags
	k := statusKey{
		bridge: h.bridge, link: h.board.Link,
		configured: f.Configured(), suspended: f.Suspended(), simple: f.Simple(),
		control: h.controller != nil, fw: h.fw, mode: h.effectiveModeLocked(), pages: len(h.pages),
	}
	if k == h.notified {
		return
	}
	h.notified = k
	if h.cfg.OnStatus != nil {
		h.cfg.OnStatus()
	}
}

// New starts a hub: it dials keysbridge at once and again 1s after every
// failure or lost connection.
func New(cfg Config) *Hub {
	h := newHub(cfg)
	h.wg.Add(3)
	go h.dialLoop()
	go h.sender()
	go h.poller()
	return h
}

func newHub(cfg Config) *Hub {
	if cfg.Dial == nil {
		cfg.Dial = TCPDialer(cfg.Addr)
	}
	if cfg.Retry <= 0 {
		cfg.Retry = DefaultRetry
	}
	if cfg.Silence <= 0 {
		cfg.Silence = DefaultSilence
	}
	if cfg.Poll <= 0 {
		cfg.Poll = DefaultPoll
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = DefaultDialTimeout
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	h := &Hub{cfg: cfg, wake: make(chan struct{}, 1), pages: map[*page]struct{}{}, wantMode: kp.ModeAbsolute}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	return h
}

func (h *Hub) logf(format string, args ...any) { h.cfg.Logf(format, args...) }

// Close stops the hub. The keysproto client sends release everything on
// its way out, and every page is disconnected.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	pages := make([]*page, 0, len(h.pages))
	for p := range h.pages {
		pages = append(pages, p)
	}
	if h.silence != nil {
		h.silence.Stop()
	}
	h.mu.Unlock()
	h.cancel()
	for _, p := range pages {
		p.cancel()
	}
	h.wg.Wait()
}

// Status gives the feature state for /api/status.
func (h *Hub) Status() (state, detail string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case !h.bridge:
		return StateBridgeDown, fmt.Sprintf("no connection to keysbridge at %s, trying again every %s", h.cfg.Addr, h.cfg.Retry)
	case !h.board.Link:
		return StateLinkDown, fmt.Sprintf("connected to keysbridge at %s, the keys board does not answer", h.cfg.Addr)
	}
	f := h.board.Last.Flags
	target := "target ready"
	switch {
	case !f.Configured():
		target = "the target has not configured the board"
	case f.Suspended():
		target = "the target has suspended the bus"
	}
	layout := "full"
	if f.Simple() {
		layout = "simple"
	}
	ctl := "no page has control"
	if h.controller != nil {
		ctl = "a page has control"
	}
	return StateReady, fmt.Sprintf("firmware %s, %s, %s layout, mouse %s, %s, %d page(s) connected",
		h.fw, target, layout, h.effectiveModeLocked(), ctl, len(h.pages))
}

// watchConn closes dead when a read fails, which is how the hub learns
// that the connection to keysbridge is gone.
type watchConn struct {
	rwc  io.ReadWriteCloser
	once sync.Once
	dead chan struct{}
}

func (w *watchConn) Read(p []byte) (int, error) {
	n, err := w.rwc.Read(p)
	if err != nil {
		w.once.Do(func() { close(w.dead) })
	}
	return n, err
}

func (w *watchConn) Write(p []byte) (int, error) { return w.rwc.Write(p) }
func (w *watchConn) Close() error                { return w.rwc.Close() }

// pause waits d or until the hub stops. It returns false when stopped.
func (h *Hub) pause(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-h.ctx.Done():
		return false
	}
}

func (h *Hub) dialLoop() {
	defer h.wg.Done()
	failing := false
	for {
		dctx, cancel := context.WithTimeout(h.ctx, h.cfg.DialTimeout)
		rwc, err := h.cfg.Dial(dctx)
		cancel()
		if h.ctx.Err() != nil {
			if err == nil {
				rwc.Close()
			}
			return
		}
		if err != nil {
			if !failing {
				h.logf("keys: cannot reach keysbridge at %s: %v; trying again every %s", h.cfg.Addr, err, h.cfg.Retry)
				failing = true
			}
			if !h.pause(h.cfg.Retry) {
				return
			}
			continue
		}
		failing = false
		w := &watchConn{rwc: rwc, dead: make(chan struct{})}

		h.mu.Lock()
		h.clientGen++
		gen := h.clientGen
		opt := h.cfg.Client
		opt.OnChange = func(s kp.State) { h.onBoard(gen, s) }
		c := kp.New(w, opt)
		h.client, h.bridge, h.board, h.boardModeKnown = c, true, kp.State{}, false
		h.logf("keys: connected to keysbridge at %s", h.cfg.Addr)
		h.broadcastLocked()
		h.mu.Unlock()

		select {
		case <-w.dead:
		case <-h.ctx.Done():
		}

		h.mu.Lock()
		h.clientGen++ // late OnChange calls of c are ignored from here
		h.client, h.bridge, h.board, h.boardModeKnown = nil, false, kp.State{}, false
		h.endControlLocked(ReasonLink)
		h.broadcastLocked()
		h.mu.Unlock()

		if h.ctx.Err() != nil {
			c.Close()
			return
		}
		h.logf("keys: connection to keysbridge at %s lost", h.cfg.Addr)
		c.Abandon()
		if !h.pause(h.cfg.Retry) {
			return
		}
	}
}

func (h *Hub) onBoard(gen uint64, s kp.State) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if gen != h.clientGen || h.client == nil {
		return
	}
	h.applyBoardLocked(s)
}

func (h *Hub) applyBoardLocked(s kp.State) {
	old := h.board
	h.board = s
	if !h.lockAt.IsZero() && s.Link && s.Last.LEDs != h.lockFrom {
		if d := time.Since(h.lockAt); d < lockWait {
			h.lagLock.add(d)
		}
		h.lockAt = time.Time{}
	}
	if s.Link && !old.Link {
		h.fw = fmt.Sprintf("%d.%d", s.Version.Major, s.Version.Minor)
		h.logf("keys: board link up, firmware %s, protocol %d", h.fw, s.Version.Protocol)
		// HELLO sets relative mode.
		h.boardMode, h.boardModeKnown = kp.ModeRelative, true
	}
	if !s.Link && old.Link {
		h.logf("keys: board link down")
		h.boardModeKnown = false
		h.endControlLocked(ReasonLink)
	}
	if s.Link {
		h.queueModeLocked()
	}
	h.broadcastLocked()
}

// poller copies queued from the client, which reports it without calling
// OnChange.
func (h *Hub) poller() {
	defer h.wg.Done()
	t := time.NewTicker(h.cfg.Poll)
	defer t.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-t.C:
		}
		h.mu.Lock()
		if h.client != nil && h.board.Link && len(h.pages) > 0 {
			if q := h.client.State().Last.Queued; q != h.board.Last.Queued {
				h.board.Last.Queued = q
				h.broadcastLocked()
			}
		}
		h.pushStatsLocked()
		h.mu.Unlock()
	}
}

// effectiveModeLocked is the mode the server holds: the remembered one, or
// relative in the simple layout.
func (h *Hub) effectiveModeLocked() kp.Mode {
	if h.board.Link && h.board.Last.Flags.Simple() {
		return kp.ModeRelative
	}
	return h.wantMode
}

// queueModeLocked asks the sender to set the mouse mode when the board is
// in another mode and can take MOUSE_MODE.
func (h *Hub) queueModeLocked() {
	if h.modeOpQueued || (h.boardModeKnown && h.boardMode == h.effectiveModeLocked()) {
		return
	}
	f := h.board.Last.Flags
	if !f.Configured() || f.Suspended() || f.Busy() {
		return
	}
	h.modeOpQueued = true
	h.enqueueLocked(&op{kind: opMode}, true)
}

// enqueueLocked adds o to the send queue. An abs replaces a waiting abs of
// the same page and control, and rel and wheel add to a waiting one, when
// it is the last entry. It returns false when the queue is full; force
// ignores the limit.
func (h *Hub) enqueueLocked(o *op, force bool) bool {
	// A release still waiting covers another one, so forced releases never
	// pile up.
	if n := len(h.queue); n > 0 && o.kind == opRelease && h.queue[n-1].kind == opRelease {
		return true
	}
	if n := len(h.queue); n > 0 && o.kind == opInput {
		t := h.queue[n-1]
		if t.kind == opInput && t.p == o.p && t.gen == o.gen && t.t == o.t {
			switch o.t {
			case "abs":
				t.ax, t.ay, t.at = o.ax, o.ay, o.at
				return true
			case "rel":
				sx, sy := t.dx+o.dx, t.dy+o.dy
				if sx >= math.MinInt16 && sx <= math.MaxInt16 && sy >= math.MinInt16 && sy <= math.MaxInt16 {
					t.dx, t.dy = sx, sy
					return true
				}
			case "wheel":
				sv, sh := t.wv+o.wv, t.wh+o.wh
				if sv >= -127 && sv <= 127 && sh >= -127 && sh <= 127 {
					t.wv, t.wh = sv, sh
					return true
				}
			}
		}
	}
	if !force && len(h.queue) >= maxQueue {
		return false
	}
	h.queue = append(h.queue, o)
	select {
	case h.wake <- struct{}{}:
	default:
	}
	return true
}

// take gives control to p, taking it over from another page.
func (h *Hub) take(p *page) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.controller == p {
		return
	}
	if _, ok := h.pages[p]; !ok {
		return
	}
	if h.controller != nil {
		h.endControlLocked(ReasonTaken)
	}
	h.controller = p
	h.ctlGen++
	h.ctlCtx, h.ctlCancel = context.WithCancel(h.ctx)
	h.ctlChanged = time.Now()
	h.lastSeen = time.Now()
	h.armSilenceLocked(h.cfg.Silence)
	h.logf("keys: page %d has control", p.id)
	h.broadcastLocked()
}

func (h *Hub) drop(p *page) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.controller == p {
		h.endControlLocked(ReasonDrop)
	}
}

// endControlLocked ends control for any reason: it stops a text job and
// queues release everything.
func (h *Hub) endControlLocked(reason string) {
	p := h.controller
	if p == nil {
		return
	}
	h.controller = nil
	h.ctlGen++
	if h.ctlCancel != nil {
		// Stops every op accepted under this control, queued or running.
		h.ctlCancel()
		h.ctlCancel = nil
	}
	h.ctlChanged = time.Now()
	if h.silence != nil {
		h.silence.Stop()
		h.silence = nil
	}
	if h.job != nil {
		h.job.cancel()
		h.job = nil
	}
	h.enqueueLocked(&op{kind: opRelease}, true)
	if reason != reasonClosed {
		p.reason = reason
	}
	h.logf("keys: page %d lost control (%s)", p.id, reason)
	h.broadcastLocked()
}

func (h *Hub) armSilenceLocked(d time.Duration) {
	gen := h.ctlGen
	h.silence = time.AfterFunc(d, func() { h.silenceCheck(gen) })
}

func (h *Hub) silenceCheck(gen uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.controller == nil || h.ctlGen != gen {
		return
	}
	if left := h.cfg.Silence - time.Since(h.lastSeen); left > 0 {
		h.armSilenceLocked(left)
		return
	}
	h.endControlLocked(ReasonSilent)
}

// release handles the page's release message.
func (h *Hub) release(p *page) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.controller != p {
		p.push(errMsg("release", CodeNoControl, noControlText))
		return
	}
	if h.job != nil {
		h.job.cancel()
		h.job = nil
	}
	h.enqueueLocked(&op{kind: opRelease}, true)
}

const noControlText = "This page does not have control."

// submit queues a page request after the control, text job and check
// tests. check runs under the lock and returns an error message or nil.
func (h *Hub) submit(p *page, o *op, check func() []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.controller != p {
		p.push(o.errMsg(CodeNoControl, noControlText))
		return
	}
	if h.job != nil {
		p.push(o.errMsg(CodeBusy, "A text job is running."))
		return
	}
	if check != nil {
		if m := check(); m != nil {
			p.push(m)
			return
		}
	}
	o.p, o.gen, o.ctx, o.at = p, h.ctlGen, h.ctlCtx, time.Now()
	if o.kind == opText {
		o.ctx, o.cancel = context.WithCancel(h.ctlCtx)
		h.job = o
	}
	if !h.enqueueLocked(o, false) {
		if o.kind == opText {
			o.cancel()
			h.job = nil
		}
		p.push(o.errMsg(CodeBusy, "Too many messages are waiting."))
	}
}

func (h *Hub) sender() {
	defer h.wg.Done()
	for {
		h.mu.Lock()
		var o *op
		if len(h.queue) > 0 {
			o = h.queue[0]
			h.queue[0] = nil
			h.queue = h.queue[1:]
		}
		h.mu.Unlock()
		if o == nil {
			select {
			case <-h.wake:
			case <-h.ctx.Done():
				return
			}
			continue
		}
		if h.ctx.Err() != nil {
			return
		}
		switch o.kind {
		case opRelease:
			h.sendRelease()
		case opMode:
			h.mu.Lock()
			h.modeOpQueued = false
			h.mu.Unlock()
			h.ensureMode()
		default:
			h.runPage(o)
		}
	}
}

// linked returns the client when the board answers.
func (h *Hub) linked() *kp.Client {
	h.mu.Lock()
	c := h.client
	h.mu.Unlock()
	if c == nil || !c.State().Link {
		return nil
	}
	return c
}

func (h *Hub) sendRelease() {
	c := h.linked()
	if c == nil {
		return // the board's silence rule lets go
	}
	ctx, cancel := context.WithTimeout(h.ctx, releaseTimeout)
	defer cancel()
	for _, req := range []kp.Request{kp.KeyboardRelease(), kp.MouseButtons(0), kp.Consumer(0)} {
		c.DoWait(ctx, req)
	}
}

// ensureMode sets the effective mouse mode on the board when it differs.
// The board answers NOT_READY while the target is not ready; the next
// state change queues another try.
func (h *Hub) ensureMode() {
	h.mu.Lock()
	c := h.client
	want := h.effectiveModeLocked()
	done := h.boardModeKnown && h.boardMode == want
	h.mu.Unlock()
	if done || c == nil {
		return
	}
	st := c.State()
	if f := st.Last.Flags; !st.Link || !f.Configured() || f.Suspended() || f.Busy() {
		return
	}
	r, err := c.DoWait(h.ctx, kp.MouseMode(want))
	if err != nil || !r.OK() {
		return
	}
	h.mu.Lock()
	if h.client == c {
		h.boardMode, h.boardModeKnown = want, true
		h.broadcastLocked()
	}
	h.mu.Unlock()
}

func (h *Hub) endJob(o *op) {
	h.mu.Lock()
	if h.job == o {
		h.job = nil
	}
	h.mu.Unlock()
	if o.cancel != nil {
		o.cancel()
	}
}

// stopped answers an op that control ending (or release) stopped, unless
// the page has gone.
func (h *Hub) stopped(o *op) {
	h.mu.Lock()
	_, present := h.pages[o.p]
	h.mu.Unlock()
	if !present {
		return
	}
	msg := "Stopped because control ended."
	if o.kind == opText {
		msg = "The text job was stopped."
	}
	o.p.push(o.errMsg(CodeStopped, msg))
}

func (h *Hub) runPage(o *op) {
	h.mu.Lock()
	own := h.controller == o.p && h.ctlGen == o.gen
	h.mu.Unlock()
	if !own || o.ctx.Err() != nil {
		// Control ended while the op waited: it is never sent.
		if o.kind == opText {
			h.endJob(o)
		}
		h.stopped(o)
		return
	}
	c := h.linked()
	if c == nil {
		if o.kind == opText {
			h.endJob(o)
		}
		o.p.push(o.errMsg(CodeNoLink, "There is no link to the keys board."))
		return
	}
	if o.kind == opText {
		h.runText(o, c)
		return
	}
	// Every request below waits on o.ctx, so a BUSY retry stops the moment
	// control ends. A cancelled op is answered STOPPED and not logged as run.
	var req kp.Request
	switch o.t {
	case "kbd", "btn", "consumer", "guarded", "layout", "reconnect":
		req = o.req
	case "abs":
		h.ensureMode()
		req = kp.MouseAbs(uint16(o.ax), uint16(o.ay))
	case "rel":
		h.ensureMode()
		req = kp.MouseRel(int16(o.dx), int16(o.dy))
	case "wheel":
		req = kp.Wheel(int8(o.wv), int8(o.wh))
	case "mode":
		req = kp.MouseMode(o.mode)
	default:
		return
	}
	if o.ctx.Err() != nil {
		h.stopped(o)
		return
	}
	r, err := c.DoWait(o.ctx, req)
	if err != nil && o.ctx.Err() != nil {
		h.stopped(o)
		return
	}
	switch o.t {
	case "mode":
		if err == nil && r.OK() {
			h.mu.Lock()
			h.wantMode = o.mode
			if h.client == c {
				h.boardMode, h.boardModeKnown = o.mode, true
			}
			h.logf("keys: page %d set the mouse mode to %s", o.p.id, o.mode)
			h.broadcastLocked()
			h.mu.Unlock()
		}
		h.answer(o, r, err, true)
	case "guarded":
		h.logf("keys: page %d guarded action %s: %s", o.p.id, o.action, resultText(r, err))
		h.answer(o, r, err, true)
	case "layout":
		h.logf("keys: page %d USB layout %s: %s", o.p.id, o.layout, resultText(r, err))
		if err == nil && r.OK() && o.layout == kp.LayoutSimple {
			h.mu.Lock()
			if h.client == c {
				h.boardMode, h.boardModeKnown = kp.ModeRelative, true
			}
			h.mu.Unlock()
		}
		h.answer(o, r, err, true)
	case "reconnect":
		h.logf("keys: page %d USB reconnect: %s", o.p.id, resultText(r, err))
		h.answer(o, r, err, true)
	default:
		h.answer(o, r, err, false)
		if err == nil && r.OK() {
			h.noteDone(o, c)
			if o.id != nil && r.Queued == 0 {
				o.p.push(okDelivered(o.t, *o.id, 0))
			} else if o.id != nil {
				go h.delivered(o, c, r.Queued)
			}
		}
	}
}

// delivered answers an input with an id once the board's queue is empty,
// or after deliverWait with the count still waiting. It runs beside the
// sender, so later input is not held up.
func (h *Hub) delivered(o *op, c *kp.Client, q byte) {
	ctx, cancel := context.WithTimeout(h.ctx, deliverWait)
	defer cancel()
	// A failed ping leaves the count the board gave when it took the event.
	if r, err := c.Drain(ctx); err == nil || r.Queued > 0 {
		q = r.Queued
	}
	o.p.push(okDelivered(o.t, *o.id, int(q)))
}

func resultText(r kp.Reply, err error) string {
	if err != nil {
		return "no answer"
	}
	return r.Status.String()
}

// answer turns a reply into ok or err. Input requests get no ok.
func (h *Hub) answer(o *op, r kp.Reply, err error, always bool) {
	if err != nil {
		msg := "The keys board did not answer."
		switch o.t {
		case "guarded", "layout", "reconnect":
			msg = "No reply from the keys board. The action may or may not have run. Check the target before sending it again."
		}
		o.p.push(o.errMsg(CodeNoLink, msg))
		return
	}
	if r.OK() {
		if always {
			o.p.push(okMsg(o.t))
		}
		return
	}
	code, msg := statusCode(r.Status)
	o.p.push(o.errMsg(code, msg))
}

func statusCode(s kp.Status) (string, string) {
	switch s {
	case kp.StatusBlocked:
		return CodeBlocked, "The keys board refused this input as blocked."
	case kp.StatusBadArg:
		return CodeBadArg, "The keys board refused a value of this request."
	case kp.StatusUnsupported:
		return CodeUnsupported, "The keys board cannot do this in its current layout or version."
	case kp.StatusNotReady:
		return CodeNotReady, "The target has not configured the keys board or is asleep."
	case kp.StatusBusy:
		return CodeBusy, "The keys board stayed busy, try again."
	}
	return CodeBadArg, fmt.Sprintf("The keys board answered with the unknown status %d.", byte(s))
}

func (h *Hub) runText(o *op, c *kp.Client) {
	defer h.endJob(o)
	ctx := o.ctx
	stopped := func() { h.stopped(o) }
	for _, st := range o.states {
		if o.delay > 0 {
			t := time.NewTimer(o.delay)
			select {
			case <-t.C:
			case <-ctx.Done():
			}
			t.Stop()
		}
		if ctx.Err() != nil {
			stopped()
			return
		}
		r, err := c.DoWait(ctx, st.Request())
		if ctx.Err() != nil {
			stopped()
			return
		}
		if err != nil {
			o.p.push(errMsg("text", CodeNoLink, "The keys board did not answer."))
			return
		}
		if !r.OK() {
			code, msg := statusCode(r.Status)
			o.p.push(errMsg("text", code, msg))
			// A modifier may be held mid text.
			rctx, cancel := context.WithTimeout(h.ctx, releaseTimeout)
			c.DoWait(rctx, kp.KeyboardRelease())
			cancel()
			return
		}
	}
	// Wait until the target has collected the text, as keysctl type does.
	_, err := c.Drain(ctx)
	if ctx.Err() != nil {
		stopped()
		return
	}
	if err != nil && !errors.Is(err, kp.ErrNotDrained) {
		o.p.push(errMsg("text", CodeNoLink, "The keys board did not answer."))
		return
	}
	o.p.push(okText(o.n))
}

// stateLocked builds the state message for p.
func (h *Hub) stateLocked(p *page) StateMsg {
	s := StateMsg{
		T:       "state",
		Control: h.controller == p,
		Bridge:  h.bridge,
		Link:    h.board.Link,
		Mode:    int(h.effectiveModeLocked()),
		FW:      h.fw,
		Others:  len(h.pages) - 1,
	}
	if s.Others < 0 {
		s.Others = 0
	}
	if h.board.Link {
		f, l := h.board.Last.Flags, h.board.Last.LEDs
		s.Configured, s.Suspended, s.WakeAllowed = f.Configured(), f.Suspended(), f.WakeAllowed()
		s.KbdBoot, s.Simple, s.Busy = f.KbdBoot(), f.Simple(), f.Busy()
		s.Num, s.Caps, s.Scroll = l&kp.LEDNumLock != 0, l&kp.LEDCapsLock != 0, l&kp.LEDScrollLock != 0
		s.Queued = int(h.board.Last.Queued)
	}
	return s
}

// broadcastLocked sends a state message to every page whose state changed,
// and to a page that just lost control, with the reason.
func (h *Hub) broadcastLocked() {
	for p := range h.pages {
		s := h.stateLocked(p)
		if p.reason != "" && !s.Control {
			s.Reason = p.reason
		} else if p.sent && s == p.last {
			continue
		}
		p.reason = ""
		p.push(marshal(s))
		s.Reason = ""
		p.last, p.sent = s, true
	}
	h.notifyLocked()
}
