package video

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
)

// SendBuffer is the socket send buffer asked for on a connection that
// carries the stream. The kernel's own choice grows to several megabytes,
// which on a slow link is seconds of pictures queued behind each other.
const SendBuffer = 128 << 10

// maxPart is the largest picture the newest-only stage will hold.
const maxPart = 32 << 20

var errRaw = errors.New("stream parts carry no length")

// latestBody passes on whole parts of a multipart stream and keeps only the
// newest part that has not been read yet. A viewer on a slow link is then
// sent fewer pictures, not older ones. A stream whose parts carry no
// Content-Length passes through unchanged.
//
// With early set, every picture is followed at once by the boundary line and
// the headers of the next part. A Chromium browser draws a picture only when
// it has read the headers that follow it, so without this each picture is
// shown one picture late.
type latestBody struct {
	up    io.ReadCloser
	r     *bufio.Reader
	early []byte // boundary line and next headers, nil when off

	mu   sync.Mutex
	cond *sync.Cond
	next []byte // newest whole part not taken yet
	err  error

	cur []byte // part being read
}

// newLatest wraps up. A boundary that is not empty switches early headers on.
func newLatest(up io.ReadCloser, boundary string) *latestBody {
	b := &latestBody{up: up, r: bufio.NewReaderSize(up, 64<<10)}
	if boundary != "" {
		b.early = []byte("--" + boundary + "\r\nContent-Type: image/jpeg\r\n\r\n")
	}
	b.cond = sync.NewCond(&b.mu)
	go b.pump()
	return b
}

func (b *latestBody) pump() {
	first := true
	for {
		part, body, err := readPart(b.r)
		if err == nil && b.early != nil {
			// The part's own headers go; the ones sent early stand for them.
			out := make([]byte, 0, len(b.early)*2+len(body)+2)
			if first {
				out = append(out, b.early...)
			}
			out = append(append(append(out, body...), '\r', '\n'), b.early...)
			part = out
		}
		first = false
		b.mu.Lock()
		if len(part) > 0 {
			b.next = part
		}
		b.err = err
		b.cond.Broadcast()
		b.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (b *latestBody) Read(p []byte) (int, error) {
	if len(b.cur) == 0 {
		b.mu.Lock()
		for b.next == nil && b.err == nil {
			b.cond.Wait()
		}
		b.cur, b.next = b.next, nil
		err := b.err
		b.mu.Unlock()
		if len(b.cur) == 0 {
			if err == errRaw {
				// The pump has stopped, so the reader is free.
				return b.r.Read(p)
			}
			return 0, err
		}
	}
	n := copy(p, b.cur)
	b.cur = b.cur[n:]
	return n, nil
}

func (b *latestBody) Close() error { return b.up.Close() }

// readPart reads one part: its boundary line, its headers, its body and,
// when already received, the boundary line that follows. body is the
// picture inside part. With errRaw the bytes returned are what was read
// before the stream proved unparsable.
func readPart(r *bufio.Reader) (part, body []byte, err error) {
	length, seen := -1, false
	for {
		line, err := r.ReadSlice('\n')
		part = append(part, line...)
		if err == bufio.ErrBufferFull {
			return part, nil, errRaw
		}
		if err != nil {
			return nil, nil, err
		}
		text := bytes.TrimRight(line, "\r\n")
		if len(text) == 0 {
			if seen {
				break
			}
			continue
		}
		name, value, ok := bytes.Cut(text, []byte(":"))
		if !ok || bytes.HasPrefix(text, []byte("--")) {
			continue
		}
		seen = true
		if bytes.EqualFold(bytes.TrimSpace(name), []byte("Content-Length")) {
			n, err := strconv.Atoi(string(bytes.TrimSpace(value)))
			if err != nil || n < 0 || n > maxPart {
				return part, nil, errRaw
			}
			length = n
		}
	}
	if length < 0 {
		return part, nil, errRaw
	}
	head := len(part)
	part = append(part, make([]byte, length)...)
	if _, err := io.ReadFull(r, part[head:]); err != nil {
		return nil, nil, err
	}
	// The closing line break and the next boundary line end the picture
	// for a browser, so they go with it when they are already here.
	for i := 0; i < 2; i++ {
		if r.Buffered() < 2 {
			break
		}
		peek, _ := r.Peek(r.Buffered())
		end := bytes.IndexByte(peek, '\n')
		if end < 0 {
			break
		}
		line := bytes.TrimRight(peek[:end+1], "\r\n")
		if len(line) != 0 && !bytes.HasPrefix(line, []byte("--")) {
			break
		}
		part = append(part, peek[:end+1]...)
		r.Discard(end + 1)
		if len(line) != 0 {
			break
		}
	}
	return part, part[head : head+length], nil
}

type connKey struct{}

// ConnContext is for http.Server.ConnContext. It lets the stream handler
// reach the connection of its request.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, connKey{}, c)
}

// shortQueue asks for a small send buffer on the connection of r.
func shortQueue(r *http.Request) {
	c, _ := r.Context().Value(connKey{}).(net.Conn)
	if t, ok := c.(interface{ NetConn() net.Conn }); ok {
		c = t.NetConn()
	}
	if s, ok := c.(interface{ SetWriteBuffer(int) error }); ok {
		s.SetWriteBuffer(SendBuffer)
	}
}
