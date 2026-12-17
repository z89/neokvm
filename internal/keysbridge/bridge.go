// Package keysbridge joins one TCP connection to the serial port of the
// keys board, bytes in both directions, unchanged.
//
// The bridge is deliberately dumb. It never creates, changes, parses or
// delays bytes and never sends a heartbeat of its own, so the board's
// silence rule (release everything after 500ms without a valid frame)
// still holds end to end when the far side or the network dies. It never
// logs byte contents either, since they are keystrokes. Byte counts are
// logged.
package keysbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Opener opens the serial port of the board.
type Opener func() (io.ReadWriteCloser, error)

// Config describes one bridge.
type Config struct {
	Listener net.Listener // accepts the client connections
	Peer     netip.Addr   // the only source address allowed to connect
	Open     Opener       // opens the serial port
	Device   string       // serial device name, only for the log
	Log      *log.Logger  // nil discards the log

	// RetryDelay is the pause between serial open attempts. Zero means 1s.
	RetryDelay time.Duration
	// WriteTimeout bounds one write to the client. Zero means 1s. A client
	// that takes longer is closed so a dead connection never stalls the
	// serial reader.
	WriteTimeout time.Duration
}

// Keepalive settings for the client connection, so a client that vanished
// without a FIN is noticed even when no new client replaces it.
var keepAlive = net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: 2 * time.Second, Count: 3}

var errNotCurrent = errors.New("not the current client")

type client struct {
	conn      net.Conn
	addr      string
	toBoard   atomic.Int64
	fromBoard atomic.Int64
	once      sync.Once
	lg        *log.Logger
}

// close closes the connection and logs it once.
func (c *client) close(reason string) {
	c.once.Do(func() {
		c.conn.Close()
		c.lg.Printf("client %s closed (%s): %d bytes to board, %d bytes from board",
			c.addr, reason, c.toBoard.Load(), c.fromBoard.Load())
	})
}

type bridge struct {
	cfg Config
	lg  *log.Logger

	wmu sync.Mutex // serialises writes to the serial port

	mu     sync.Mutex
	port   io.ReadWriteCloser // nil while the serial port is not open
	client *client            // nil with no client
	closed bool               // shutting down

	wg sync.WaitGroup
}

// Run serves until ctx is done, then closes the listener, the client and
// the serial port and returns nil. It returns an error only when the
// listener fails for another reason.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Listener == nil || cfg.Open == nil || !cfg.Peer.IsValid() {
		return errors.New("keysbridge: listener, opener and peer are required")
	}
	if cfg.RetryDelay <= 0 {
		cfg.RetryDelay = time.Second
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = time.Second
	}
	cfg.Peer = cfg.Peer.Unmap().WithZone("")
	lg := cfg.Log
	if lg == nil {
		lg = log.New(io.Discard, "", 0)
	}
	b := &bridge{cfg: cfg, lg: lg}

	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			cfg.Listener.Close()
		case <-stopWatch:
		}
	}()

	b.wg.Add(1)
	go b.serialLoop(ctx)

	err := b.acceptLoop(ctx)

	close(stopWatch)
	<-watchDone
	cfg.Listener.Close()
	b.mu.Lock()
	b.closed = true
	c, port := b.client, b.port
	b.client, b.port = nil, nil
	b.mu.Unlock()
	if c != nil {
		c.close("shutdown")
	}
	if port != nil {
		port.Close()
	}
	b.wg.Wait()
	lg.Printf("stopped")
	return err
}

func (b *bridge) acceptLoop(ctx context.Context) error {
	for {
		conn, err := b.cfg.Listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			b.lg.Printf("listener error: %v", err)
			return fmt.Errorf("keysbridge: accept: %w", err)
		}
		b.handle(conn)
	}
}

// remoteIP returns the source address of conn without a zone, or an
// invalid Addr.
func remoteIP(conn net.Conn) netip.Addr {
	ra := conn.RemoteAddr()
	if ra == nil {
		return netip.Addr{}
	}
	if ta, ok := ra.(*net.TCPAddr); ok {
		return ta.AddrPort().Addr().Unmap().WithZone("")
	}
	ap, err := netip.ParseAddrPort(ra.String())
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap().WithZone("")
}

func (b *bridge) handle(conn net.Conn) {
	addr := "unknown"
	if ra := conn.RemoteAddr(); ra != nil {
		addr = ra.String()
	}
	if ip := remoteIP(conn); !ip.IsValid() || ip != b.cfg.Peer {
		conn.Close()
		b.lg.Printf("refused connection from %s: not the allowed peer", addr)
		return
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		if err := tc.SetNoDelay(true); err != nil {
			b.lg.Printf("client %s: set TCP_NODELAY: %v", addr, err)
		}
		if err := tc.SetKeepAliveConfig(keepAlive); err != nil {
			b.lg.Printf("client %s: set keepalive: %v", addr, err)
		}
	}
	c := &client{conn: conn, addr: addr, lg: b.lg}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		conn.Close()
		return
	}
	if b.port == nil {
		b.mu.Unlock()
		conn.Close()
		b.lg.Printf("refused connection from %s: serial port not open", addr)
		return
	}
	// Close the old client first, so a half-dead connection never blocks
	// a reconnect. Once it is no longer current its goroutine cannot
	// write to the serial port.
	if old := b.client; old != nil {
		b.lg.Printf("client %s replaced by %s", old.addr, addr)
		old.close("replaced")
	}
	b.client = c
	b.wg.Add(1)
	b.mu.Unlock()

	b.lg.Printf("client connected from %s", addr)
	go b.serveClient(c)
}

// serveClient copies bytes from the client to the serial port.
func (b *bridge) serveClient(c *client) {
	defer b.wg.Done()
	buf := make([]byte, 512)
	reason := "closed by client"
	for {
		n, err := c.conn.Read(buf)
		if n > 0 {
			if werr := b.toSerial(c, buf[:n]); werr != nil {
				reason = "no longer current"
				if !errors.Is(werr, errNotCurrent) {
					reason = "serial write failed"
				}
				break
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				reason = "read error: " + err.Error()
			}
			break
		}
	}
	b.mu.Lock()
	if b.client == c {
		b.client = nil
	}
	b.mu.Unlock()
	c.close(reason)
}

// toSerial writes p to the serial port if c is still the current client.
func (b *bridge) toSerial(c *client, p []byte) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()
	b.mu.Lock()
	port, current := b.port, b.client == c
	b.mu.Unlock()
	if !current || port == nil {
		return errNotCurrent
	}
	n, err := port.Write(p)
	c.toBoard.Add(int64(n))
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		b.serialFailed(port, fmt.Errorf("write: %w", err))
	}
	return err
}

// toClient hands bytes read from the serial port to the current client,
// or drops them when there is none.
func (b *bridge) toClient(p []byte) {
	b.mu.Lock()
	c := b.client
	b.mu.Unlock()
	if c == nil {
		return
	}
	c.conn.SetWriteDeadline(time.Now().Add(b.cfg.WriteTimeout))
	n, err := c.conn.Write(p)
	c.fromBoard.Add(int64(n))
	if err != nil {
		b.mu.Lock()
		if b.client == c {
			b.client = nil
		}
		b.mu.Unlock()
		c.close("write error: " + err.Error())
	}
}

// serialFailed takes port out of service, closes the client and logs the
// error. Only the first caller for a given port does anything.
func (b *bridge) serialFailed(port io.ReadWriteCloser, err error) {
	b.mu.Lock()
	if b.port != port {
		b.mu.Unlock()
		return
	}
	b.port = nil
	c := b.client
	b.client = nil
	closed := b.closed
	b.mu.Unlock()
	port.Close()
	if !closed {
		b.lg.Printf("serial error on %s: %v; retrying every %s", b.cfg.Device, err, b.cfg.RetryDelay)
	}
	if c != nil {
		c.close("serial port failed")
	}
}

// serialLoop keeps the serial port open, reading it all the time so the
// board is never blocked by a full buffer.
func (b *bridge) serialLoop(ctx context.Context) {
	defer b.wg.Done()
	var lastErr string
	timer := time.NewTimer(0)
	defer timer.Stop()
	<-timer.C
	for {
		port, err := b.cfg.Open()
		if err != nil {
			// Log the first failure and every change, not one line a second.
			if msg := err.Error(); msg != lastErr {
				b.lg.Printf("serial open failed: %v; retrying every %s", err, b.cfg.RetryDelay)
				lastErr = msg
			}
		} else {
			lastErr = ""
			b.mu.Lock()
			if b.closed {
				b.mu.Unlock()
				port.Close()
				return
			}
			b.port = port
			b.mu.Unlock()
			b.lg.Printf("serial %s open", b.cfg.Device)
			b.readSerial(port)
		}
		timer.Reset(b.cfg.RetryDelay)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

func (b *bridge) readSerial(port io.ReadWriteCloser) {
	buf := make([]byte, 512)
	for {
		n, err := port.Read(buf)
		if n > 0 {
			b.toClient(buf[:n])
		}
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			b.serialFailed(port, fmt.Errorf("read: %w", err))
			return
		}
	}
}

// CheckListen refuses an address with an empty or wildcard host, or with
// a port that is missing or out of range.
func CheckListen(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("bad --listen %q: %w", addr, err)
	}
	if p, err := strconv.ParseUint(port, 10, 16); err != nil || p == 0 {
		return fmt.Errorf("bad --listen port %q", port)
	}
	if host == "" {
		return fmt.Errorf("--listen %q has no host; give the address of the link to the KVM", addr)
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.Unmap().IsUnspecified() {
		return fmt.Errorf("--listen %q listens on every interface; give the address of the link to the KVM", addr)
	}
	return nil
}

// ParsePeer parses the --peer address: one IP literal, not a wildcard.
func ParsePeer(s string) (netip.Addr, error) {
	if s == "" {
		return netip.Addr{}, errors.New("--peer is required")
	}
	ip, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("bad --peer %q: want one IP address", s)
	}
	ip = ip.Unmap().WithZone("")
	if ip.IsUnspecified() {
		return netip.Addr{}, fmt.Errorf("bad --peer %q: a wildcard address matches nobody", s)
	}
	return ip, nil
}
