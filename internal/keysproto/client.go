package keysproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"time"
)

// Exchange timing from section 2.
const (
	DefaultReplyTimeout = 20 * time.Millisecond
	DefaultResends      = 3
	DefaultHeartbeat    = 100 * time.Millisecond
	DefaultCloseTimeout = time.Second
)

// Flow control and the end of a sequence, from section 9.
const (
	DefaultBusyTimeout  = 2 * time.Second
	DefaultDrainTimeout = 5 * time.Second
	// RetryInterval is the pause before a request answered BUSY is sent
	// again, and between the PINGs of Drain.
	RetryInterval = 2 * time.Millisecond
)

var (
	// ErrLinkFault means a request got no reply after the first send and
	// every resend. The client starts again with HELLO.
	ErrLinkFault = errors.New("keysproto: link fault")
	// ErrClosed means Close or Abandon was called.
	ErrClosed = errors.New("keysproto: client closed")
	// ErrNotDrained means the board still had events waiting for the
	// target when Drain gave up.
	ErrNotDrained = errors.New("keysproto: target did not collect every event in time")
)

// Options tunes a Client. The zero value gives the contract timing.
type Options struct {
	ReplyTimeout time.Duration // wait for a reply before a resend, default 20ms
	Resends      int           // resends with the same seq, default 3; negative means none
	Heartbeat    time.Duration // PING after this much silence, default 100ms
	CloseTimeout time.Duration // bound on the release-all sent by Close, default 1s
	BusyTimeout  time.Duration // how long DoWait sends a request again on BUSY, default 2s
	DrainTimeout time.Duration // how long Drain waits for queued 0, default 5s
	// OnChange is called, in order and from one goroutine, whenever the
	// link state, flags, lock lights or sof_age change. It must not call
	// Close or Abandon.
	OnChange func(State)
}

// State is the latest picture of the board.
type State struct {
	Link    bool    // a HELLO was answered and no link fault since
	Valid   bool    // at least one reply has arrived
	Last    Reply   // the latest reply
	Version Version // from the latest HELLO reply
	Faults  int     // link faults so far
}

// Flags, LEDs and SOFAge of the latest reply.
func (s State) Flags() Flags { return s.Last.Flags }
func (s State) LEDs() LEDs   { return s.Last.LEDs }
func (s State) SOFAge() byte { return s.Last.SOFAge }
func (s State) String() string {
	link := "up"
	if !s.Link {
		link = "down"
	}
	if !s.Valid {
		return fmt.Sprintf("link=%s faults=%d no reply yet", link, s.Faults)
	}
	return fmt.Sprintf("link=%s status=%s flags=%s leds=%s sof_age=%d queued=%d %s faults=%d",
		link, s.Last.Status, s.Last.Flags, s.Last.LEDs, s.Last.SOFAge, s.Last.Queued, s.Version, s.Faults)
}

func (s State) differs(o State) bool {
	return s.Link != o.Link || s.Valid != o.Valid || s.Last.Flags != o.Last.Flags ||
		s.Last.LEDs != o.Last.LEDs || s.Last.SOFAge != o.Last.SOFAge || s.Faults != o.Faults
}

type entry struct {
	req   Request
	done  chan struct{}
	reply Reply
	err   error
}

// Client is the KVM side of section 2. It sends one request at a time,
// resends on silence, keeps the link alive with PING and starts every
// session with HELLO. It is safe for concurrent use.
type Client struct {
	rw  io.ReadWriter
	opt Options

	mu      sync.Mutex
	queue   []*entry
	closing bool
	deadErr error
	state   State

	wake       chan struct{}
	stop       chan struct{}
	rx         chan Reply
	readDone   chan struct{}
	readErr    error
	workerDone chan struct{}

	nmu        sync.Mutex
	nqueue     []State
	nwake      chan struct{}
	nclosed    bool
	notifyDone chan struct{}

	// worker only
	seq       byte
	needHello bool
	lastSend  time.Time
}

// New starts a client on rw and sends HELLO at once. When rw is an
// io.Closer, Close and Abandon close it.
func New(rw io.ReadWriter, opt Options) *Client {
	if opt.ReplyTimeout <= 0 {
		opt.ReplyTimeout = DefaultReplyTimeout
	}
	if opt.Resends == 0 {
		opt.Resends = DefaultResends
	} else if opt.Resends < 0 {
		opt.Resends = 0
	}
	if opt.Heartbeat <= 0 {
		opt.Heartbeat = DefaultHeartbeat
	}
	if opt.CloseTimeout <= 0 {
		opt.CloseTimeout = DefaultCloseTimeout
	}
	if opt.BusyTimeout <= 0 {
		opt.BusyTimeout = DefaultBusyTimeout
	}
	if opt.DrainTimeout <= 0 {
		opt.DrainTimeout = DefaultDrainTimeout
	}
	c := &Client{
		rw:         rw,
		opt:        opt,
		wake:       make(chan struct{}, 1),
		stop:       make(chan struct{}),
		rx:         make(chan Reply, 16),
		readDone:   make(chan struct{}),
		workerDone: make(chan struct{}),
		nwake:      make(chan struct{}, 1),
		notifyDone: make(chan struct{}),
		needHello:  true,
	}
	go c.read()
	go c.notifier()
	go c.run()
	return c
}

// State returns the latest state.
func (c *Client) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// WaitLink waits until a HELLO has been answered.
func (c *Client) WaitLink(ctx context.Context) (State, error) {
	t := time.NewTicker(2 * time.Millisecond)
	defer t.Stop()
	for {
		c.mu.Lock()
		s, dead, closing := c.state, c.deadErr, c.closing
		c.mu.Unlock()
		if s.Link {
			return s, nil
		}
		if dead != nil {
			return s, dead
		}
		if closing {
			return s, ErrClosed
		}
		select {
		case <-ctx.Done():
			return s, ctx.Err()
		case <-t.C:
		}
	}
}

// Do sends a request and returns its reply. The error is nil when a reply
// arrived, whatever its status (see Reply.Err). While another request is in
// flight a waiting MOUSE_ABS is replaced by a newer one and waiting
// MOUSE_REL and WHEEL values are summed; nothing else is merged, dropped or
// reordered. Once queued a request is sent even when ctx ends first; ctx
// only stops the wait.
func (c *Client) Do(ctx context.Context, req Request) (Reply, error) {
	if err := ctx.Err(); err != nil {
		return Reply{}, err
	}
	e, err := c.enqueue(req, false)
	if err != nil {
		return Reply{}, err
	}
	select {
	case <-e.done:
		return e.reply, e.err
	case <-ctx.Done():
		return Reply{}, ctx.Err()
	}
}

// DoWait is Do with the flow control of section 9. While the board answers
// BUSY it waits RetryInterval and sends the request again as a new request,
// until the status is not BUSY, ctx ends or Options.BusyTimeout has passed.
// On that timeout it returns the last BUSY reply with a nil error, so the
// caller sees the status through Reply.Err.
func (c *Client) DoWait(ctx context.Context, req Request) (Reply, error) {
	deadline := time.Now().Add(c.opt.BusyTimeout)
	for {
		r, err := c.Do(ctx, req)
		if err != nil || r.Status != StatusBusy || !time.Now().Before(deadline) {
			return r, err
		}
		if err := pause(ctx, RetryInterval); err != nil {
			return r, err
		}
	}
}

// Drain sends PING every RetryInterval until a reply shows Queued 0, the
// point at which the target has collected every event accepted so far
// (section 9, end of a sequence). It gives up when ctx ends, returning
// ctx.Err(), or after Options.DrainTimeout, returning ErrNotDrained. Both
// come with the last reply. A version 1 board always reads as Queued 0, so
// one PING is enough there.
func (c *Client) Drain(ctx context.Context) (Reply, error) {
	deadline := time.Now().Add(c.opt.DrainTimeout)
	for {
		r, err := c.Do(ctx, Ping())
		if err != nil || r.Queued == 0 {
			return r, err
		}
		if !time.Now().Before(deadline) {
			return r, ErrNotDrained
		}
		if err := pause(ctx, RetryInterval); err != nil {
			return r, err
		}
	}
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) enqueue(req Request, internal bool) (*entry, error) {
	if len(req.Payload) > MaxPayload {
		return nil, fmt.Errorf("keysproto: payload of %d bytes, at most %d", len(req.Payload), MaxPayload)
	}
	req.Payload = append([]byte(nil), req.Payload...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing && !internal {
		return nil, ErrClosed
	}
	if c.deadErr != nil {
		return nil, c.deadErr
	}
	if n := len(c.queue); n > 0 && !internal {
		if t := c.queue[n-1]; merge(&t.req, req) {
			return t, nil
		}
	}
	e := &entry{req: req, done: make(chan struct{})}
	c.queue = append(c.queue, e)
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return e, nil
}

// merge folds req into the waiting request t when both are of a type that
// may be coalesced. It only ever looks at the tail of the queue, so the
// order of other requests is kept.
func merge(t *Request, req Request) bool {
	if t.Type != req.Type {
		return false
	}
	switch req.Type {
	case TypeMouseAbs:
		if len(req.Payload) != 4 || len(t.Payload) != 4 {
			return false
		}
		t.Payload = req.Payload
		return true
	case TypeMouseRel:
		ax, ay, ok1 := t.RelValues()
		bx, by, ok2 := req.RelValues()
		sx, sy := int(ax)+int(bx), int(ay)+int(by)
		if !ok1 || !ok2 || sx < math.MinInt16 || sx > math.MaxInt16 || sy < math.MinInt16 || sy > math.MaxInt16 {
			return false
		}
		*t = MouseRel(int16(sx), int16(sy))
		return true
	case TypeWheel:
		av, ah, ok1 := t.WheelValues()
		bv, bh, ok2 := req.WheelValues()
		sv, sh := int(av)+int(bv), int(ah)+int(bh)
		if !ok1 || !ok2 || sv < math.MinInt8 || sv > math.MaxInt8 || sh < math.MinInt8 || sh > math.MaxInt8 {
			return false
		}
		*t = Wheel(int8(sv), int8(sh))
		return true
	}
	return false
}

func (c *Client) pop() *entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) == 0 {
		return nil
	}
	e := c.queue[0]
	c.queue[0] = nil
	c.queue = c.queue[1:]
	return e
}

func (c *Client) failQueue(err error) {
	c.mu.Lock()
	q := c.queue
	c.queue = nil
	c.mu.Unlock()
	for _, e := range q {
		e.err = err
		close(e.done)
	}
}

func (c *Client) die(err error) {
	c.mu.Lock()
	if c.deadErr == nil {
		c.deadErr = err
	}
	c.mu.Unlock()
	c.failQueue(err)
}

var errStopped = errors.New("keysproto: stopped")

// run is the single sender.
func (c *Client) run() {
	defer close(c.workerDone)
	for {
		if c.needHello {
			if _, err := c.exchange(Hello()); err != nil {
				if !errors.Is(err, ErrLinkFault) {
					c.finish(err)
					return
				}
				c.failQueue(err)
				if !c.idle(c.opt.Heartbeat) {
					c.finish(errStopped)
					return
				}
				continue
			}
		}
		e := c.pop()
		if e == nil {
			if wait := c.opt.Heartbeat - time.Since(c.lastSend); wait > 0 {
				if !c.idle(wait) {
					c.finish(errStopped)
					return
				}
				continue
			}
			if _, err := c.exchange(Ping()); err != nil && !errors.Is(err, ErrLinkFault) {
				c.finish(err)
				return
			}
			continue
		}
		e.reply, e.err = c.exchange(e.req)
		err := e.err
		if errors.Is(err, errStopped) {
			e.err = ErrClosed
		}
		close(e.done)
		if err != nil {
			if !errors.Is(err, ErrLinkFault) {
				c.finish(err)
				return
			}
			c.failQueue(err)
		}
	}
}

func (c *Client) finish(err error) {
	if errors.Is(err, errStopped) {
		err = ErrClosed
		select {
		case <-c.readDone:
			err = c.readErr
		case <-c.stop:
		default:
		}
	}
	c.die(err)
}

// idle waits for a new request or d. It returns false when the client stops.
func (c *Client) idle(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-c.wake:
	case <-t.C:
	case <-c.stop:
		return false
	case <-c.readDone:
		return false
	}
	return true
}

// exchange sends one request with the next seq and waits for its reply,
// resending the same frame up to Resends times.
func (c *Client) exchange(req Request) (Reply, error) {
	seq := c.seq
	c.seq++
	frame, err := Frame{Type: req.Type, Seq: seq, Payload: req.Payload}.Encode()
	if err != nil {
		return Reply{}, err
	}
	for drained := false; !drained; {
		select {
		case <-c.rx:
		default:
			drained = true
		}
	}
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	var lastErr error
	for range c.opt.Resends + 1 {
		select {
		case <-c.stop:
			return Reply{}, errStopped
		default:
		}
		if _, err := c.rw.Write(frame); err != nil {
			lastErr = err
			select {
			case <-c.readDone:
				return Reply{}, c.readErr
			default:
			}
			break
		}
		c.lastSend = time.Now()
		timer.Reset(c.opt.ReplyTimeout)
	wait:
		for {
			select {
			case r := <-c.rx:
				if r.Seq != seq {
					continue
				}
				c.update(req, r)
				return r, nil
			case <-timer.C:
				break wait
			case <-c.stop:
				return Reply{}, errStopped
			case <-c.readDone:
				return Reply{}, c.readErr
			}
		}
	}
	c.needHello = true
	c.mu.Lock()
	old := c.state
	c.state.Link = false
	c.state.Faults++
	s := c.state
	c.mu.Unlock()
	if s.differs(old) {
		c.notify(s)
	}
	if lastErr != nil {
		return Reply{}, fmt.Errorf("%w: %s seq %d: write: %v", ErrLinkFault, req.Type, seq, lastErr)
	}
	return Reply{}, fmt.Errorf("%w: %s seq %d unanswered after %d sends", ErrLinkFault, req.Type, seq, c.opt.Resends+1)
}

func (c *Client) update(req Request, r Reply) {
	if req.Type == TypeHello {
		c.needHello = false
	}
	c.mu.Lock()
	old := c.state
	c.state.Valid = true
	c.state.Last = r
	if req.Type == TypeHello {
		c.state.Link = true
		if r.HasVersion {
			c.state.Version = r.Version
		}
	}
	s := c.state
	c.mu.Unlock()
	if s.differs(old) {
		c.notify(s)
	}
}

func (c *Client) read() {
	defer close(c.readDone)
	buf := make([]byte, 256)
	var sp Splitter
	for {
		n, err := c.rw.Read(buf)
		for _, enc := range sp.Write(buf[:n]) {
			f, ferr := Decode(enc)
			if ferr != nil || f.Type != TypeReply {
				continue
			}
			r, perr := ParseReply(f)
			if perr != nil {
				continue
			}
			select {
			case c.rx <- r:
			default:
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			c.readErr = fmt.Errorf("keysproto: read: %w", err)
			return
		}
	}
}

func (c *Client) notify(s State) {
	if c.opt.OnChange == nil {
		return
	}
	c.nmu.Lock()
	c.nqueue = append(c.nqueue, s)
	c.nmu.Unlock()
	select {
	case c.nwake <- struct{}{}:
	default:
	}
}

func (c *Client) notifier() {
	defer close(c.notifyDone)
	for {
		c.nmu.Lock()
		q, closed := c.nqueue, c.nclosed
		c.nqueue = nil
		c.nmu.Unlock()
		for _, s := range q {
			c.opt.OnChange(s)
		}
		if len(q) > 0 {
			continue
		}
		if closed {
			return
		}
		<-c.nwake
	}
}

// Close sends release-all for the keyboard, the mouse buttons and the
// media key, then stops the client. A release answered BUSY (a full queue
// on the board) is sent again until CloseTimeout. It returns the first
// error among those releases.
func (c *Client) Close() error { return c.shutdown(false) }

// Abandon stops the client without sending anything more. The board's
// silence rule releases whatever is held 500ms later.
func (c *Client) Abandon() error { return c.shutdown(true) }

func (c *Client) shutdown(abandon bool) error {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return ErrClosed
	}
	c.closing = true
	c.mu.Unlock()

	var first error
	if !abandon {
		ctx, cancel := context.WithTimeout(context.Background(), c.opt.CloseTimeout)
		for _, req := range []Request{KeyboardRelease(), MouseButtons(0), Consumer(0)} {
			var err error
			for {
				var e *entry
				e, err = c.enqueue(req, true)
				if err == nil {
					select {
					case <-e.done:
						err = e.err
						if err == nil {
							err = e.reply.Err()
						}
					case <-ctx.Done():
						err = ctx.Err()
					}
				}
				var se *StatusError
				if !errors.As(err, &se) || se.Status != StatusBusy || pause(ctx, RetryInterval) != nil {
					break
				}
			}
			if err != nil && first == nil {
				first = fmt.Errorf("release %s: %w", req.Type, err)
			}
		}
		cancel()
	}
	close(c.stop)
	closer, ok := c.rw.(io.Closer)
	if ok {
		if err := closer.Close(); err != nil && first == nil {
			first = err
		}
	}
	<-c.workerDone
	c.die(ErrClosed)
	if ok {
		<-c.readDone
	}
	c.nmu.Lock()
	c.nclosed = true
	c.nmu.Unlock()
	select {
	case c.nwake <- struct{}{}:
	default:
	}
	<-c.notifyDone
	return first
}
