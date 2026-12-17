package fakeboard

import (
	"errors"
	"io"
	"sync"
	"time"

	kp "neokvm/internal/keysproto"
)

// Fault is what happens to one frame on the in-memory link.
type Fault struct {
	Drop    bool          // the frame never arrives
	Corrupt bool          // one bit is flipped, so the crc fails
	Delay   time.Duration // the frame arrives this much later
}

// Faults decides the fate of each frame. n counts frames in that direction
// from 0. Either function may be nil.
type Faults struct {
	Request func(n int, enc []byte) Fault
	Reply   func(n int, enc []byte) Fault
}

// Conn is an in-memory serial link to a Board, as seen from the KVM side.
// It can drop, corrupt and delay frames in both directions.
type Conn struct {
	b *Board

	mu     sync.Mutex
	cond   *sync.Cond
	faults Faults
	rbuf   []byte
	closed bool
	split  kp.Splitter
	nreq   int
	nrep   int
}

// ErrConnClosed is returned by a closed Conn.
var ErrConnClosed = errors.New("fakeboard: connection closed")

// NewConn connects to b.
func NewConn(b *Board, f Faults) *Conn {
	c := &Conn{b: b, faults: f}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// SetFaults replaces the fault functions.
func (c *Conn) SetFaults(f Faults) {
	c.mu.Lock()
	c.faults = f
	c.mu.Unlock()
}

// Write sends bytes to the board.
func (c *Conn) Write(p []byte) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, ErrConnClosed
	}
	frames := c.split.Write(p)
	type job struct {
		enc []byte
		f   Fault
	}
	jobs := make([]job, 0, len(frames))
	for _, enc := range frames {
		var f Fault
		if c.faults.Request != nil {
			f = c.faults.Request(c.nreq, enc)
		}
		c.nreq++
		jobs = append(jobs, job{enc, f})
	}
	c.mu.Unlock()
	for _, j := range jobs {
		c.deliver(j.enc, j.f, c.toBoard)
	}
	return len(p), nil
}

func (c *Conn) deliver(enc []byte, f Fault, to func([]byte)) {
	if f.Drop {
		return
	}
	if f.Corrupt {
		enc = corrupt(enc)
	}
	if f.Delay > 0 {
		time.AfterFunc(f.Delay, func() { to(enc) })
		return
	}
	to(enc)
}

// corrupt flips one bit of the last byte, never making a 0x00.
func corrupt(enc []byte) []byte {
	out := append([]byte(nil), enc...)
	i := len(out) - 1
	if out[i]^0x10 != 0 {
		out[i] ^= 0x10
	} else {
		out[i] ^= 0x20
	}
	return out
}

func (c *Conn) toBoard(enc []byte) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return
	}
	reply := c.b.HandleFrame(enc)
	if reply == nil {
		return
	}
	reply = reply[:len(reply)-1] // without the delimiter
	c.mu.Lock()
	var f Fault
	if c.faults.Reply != nil {
		f = c.faults.Reply(c.nrep, reply)
	}
	c.nrep++
	c.mu.Unlock()
	c.deliver(reply, f, c.toKVM)
}

func (c *Conn) toKVM(enc []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.rbuf = append(c.rbuf, enc...)
	c.rbuf = append(c.rbuf, 0)
	c.cond.Broadcast()
}

// Inject puts raw bytes on the line towards the KVM side.
func (c *Conn) Inject(p []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rbuf = append(c.rbuf, p...)
	c.cond.Broadcast()
}

// Read returns bytes from the board.
func (c *Conn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.rbuf) == 0 && !c.closed {
		c.cond.Wait()
	}
	if len(c.rbuf) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.rbuf)
	c.rbuf = c.rbuf[n:]
	return n, nil
}

// Close ends the link. A pending Read returns io.EOF.
func (c *Conn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.rbuf = nil
	c.cond.Broadcast()
	return nil
}
