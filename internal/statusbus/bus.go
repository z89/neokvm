// Package statusbus works out feature status on demand and pushes the
// changes to pages as Server-Sent Events, as docs/events.md describes.
//
// Parts of the server call Poke from their OnStatus hooks. Poke never
// blocks and takes only the bus's own short lock, which is never held while
// a compute function runs. Run recomputes the poked keys (and every key on
// each resample tick) and sends only the keys whose state or detail changed.
package statusbus

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// Feature is the status of one part of the server.
type Feature struct {
	State  string `json:"state"`
	Detail string `json:"detail"`
}

// Defaults for the Bus fields.
const (
	DefaultKeepAlive = 15 * time.Second
	DefaultQueue     = 8
	writeTimeout     = 10 * time.Second
)

type entry struct {
	fn    func() Feature
	val   Feature
	have  bool
	seq   uint64 // round that stored val
	dirty bool
}

type sub struct {
	q    chan []byte
	kick chan struct{}
}

// Bus holds the watched keys, their last values and the open streams.
type Bus struct {
	// KeepAlive is the time between ": keep" comments while nothing
	// changes. Queue is the per connection message queue; a connection
	// whose queue is full is dropped. Set both before the first use.
	KeepAlive time.Duration
	Queue     int

	resample time.Duration
	wake     chan struct{}
	done     chan struct{}

	mu     sync.Mutex
	order  []string
	keys   map[string]*entry
	subs   map[*sub]struct{}
	seq    uint64
	closed bool
}

// New returns a bus that recomputes every key each resample (0 turns the
// resample off).
func New(resample time.Duration) *Bus {
	return &Bus{
		KeepAlive: DefaultKeepAlive,
		Queue:     DefaultQueue,
		resample:  resample,
		wake:      make(chan struct{}, 1),
		done:      make(chan struct{}),
		keys:      map[string]*entry{},
		subs:      map[*sub]struct{}{},
	}
}

// Watch adds key, worked out by fn. fn is called from Run, Refresh and
// ServeHTTP with no bus lock held, so it may take its source's locks.
func (b *Bus) Watch(key string, fn func() Feature) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.keys[key]; !ok {
		b.order = append(b.order, key)
	}
	b.keys[key] = &entry{fn: fn, dirty: true}
	b.signal()
}

// Poke marks keys for recomputing. It never blocks, and pokes that arrive
// before Run gets to them are merged into one recompute. Unknown keys are
// ignored.
func (b *Bus) Poke(keys ...string) {
	b.mu.Lock()
	for _, k := range keys {
		if e, ok := b.keys[k]; ok {
			e.dirty = true
		}
	}
	b.mu.Unlock()
	b.signal()
}

func (b *Bus) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// Run recomputes poked keys and, every resample, all keys, until ctx ends.
// Then it closes the bus.
func (b *Bus) Run(ctx context.Context) {
	defer b.Close()
	var tick <-chan time.Time
	if b.resample > 0 {
		t := time.NewTicker(b.resample)
		defer t.Stop()
		tick = t.C
	}
	b.round(b.all())
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.done:
			return
		case <-b.wake:
			b.round(b.takeDirty())
		case <-tick:
			b.round(b.all())
		}
	}
}

// Close ends every open stream and makes Run return. It is safe to call
// more than once.
func (b *Bus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed = true
		close(b.done)
	}
}

func (b *Bus) all() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, e := range b.keys {
		e.dirty = false
	}
	return append([]string(nil), b.order...)
}

func (b *Bus) takeDirty() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, k := range b.order {
		if e := b.keys[k]; e.dirty {
			e.dirty = false
			out = append(out, k)
		}
	}
	return out
}

// round computes keys with no lock held, stores the results and sends the
// changed ones. A round that finishes after a newer round does not
// overwrite the newer values.
func (b *Bus) round(keys []string) {
	if len(keys) == 0 {
		return
	}
	b.mu.Lock()
	b.seq++
	seq := b.seq
	fns := make([]func() Feature, len(keys))
	for i, k := range keys {
		fns[i] = b.keys[k].fn
	}
	b.mu.Unlock()

	vals := make([]Feature, len(keys))
	for i, fn := range fns {
		vals[i] = fn()
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	changed := map[string]Feature{}
	for i, k := range keys {
		e := b.keys[k]
		if e.seq > seq {
			continue
		}
		e.seq = seq
		if e.have && e.val == vals[i] {
			continue
		}
		e.val, e.have = vals[i], true
		changed[k] = vals[i]
	}
	if len(changed) == 0 || len(b.subs) == 0 {
		return
	}
	msg, _ := json.Marshal(changed)
	for s := range b.subs {
		select {
		case s.q <- msg:
		default:
			// The page does not read: drop it, it reconnects and gets
			// the full state again.
			delete(b.subs, s)
			close(s.kick)
		}
	}
}

// Snapshot returns the last stored value of every key that has one.
func (b *Bus) Snapshot() map[string]Feature {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snapshotLocked()
}

func (b *Bus) snapshotLocked() map[string]Feature {
	out := make(map[string]Feature, len(b.keys))
	for k, e := range b.keys {
		if e.have {
			out[k] = e.val
		}
	}
	return out
}

// Refresh recomputes every key now, sends what changed to the open streams
// and returns the full state.
func (b *Bus) Refresh() map[string]Feature {
	b.round(b.allNoClear())
	return b.Snapshot()
}

func (b *Bus) allNoClear() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.order...)
}

// subscribe registers a stream and returns it with the full state, taken
// under the same lock so no change falls between the two.
func (b *Bus) subscribe() (*sub, map[string]Feature, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, nil, false
	}
	n := b.Queue
	if n < 1 {
		n = DefaultQueue
	}
	s := &sub{q: make(chan []byte, n), kick: make(chan struct{})}
	b.subs[s] = struct{}{}
	return s, b.snapshotLocked(), true
}

func (b *Bus) unsubscribe(s *sub) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.subs[s]; ok {
		delete(b.subs, s)
		close(s.kick)
	}
}

// ServeHTTP serves the event stream of docs/events.md for GET and answers
// 405 to any other method.
func (b *Bus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "use GET for the status event stream", http.StatusMethodNotAllowed)
		return
	}
	b.Refresh()
	s, first, ok := b.subscribe()
	if !ok {
		http.Error(w, "server is stopping", http.StatusServiceUnavailable)
		return
	}
	defer b.unsubscribe(s)

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	write := func(p []byte) bool {
		rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		if _, err := w.Write(p); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	msg, _ := json.Marshal(first)
	if !write([]byte("retry: 1000\n\n")) || !write(dataLine(msg)) {
		return
	}
	keep := b.KeepAlive
	if keep <= 0 {
		keep = DefaultKeepAlive
	}
	t := time.NewTimer(keep)
	defer t.Stop()
	for {
		select {
		case <-b.done:
			return
		case <-r.Context().Done():
			return
		case <-s.kick:
			return
		case m := <-s.q:
			if !write(dataLine(m)) {
				return
			}
			t.Reset(keep)
		case <-t.C:
			if !write([]byte(": keep\n\n")) {
				return
			}
			t.Reset(keep)
		}
	}
}

func dataLine(msg []byte) []byte {
	out := make([]byte, 0, len(msg)+8)
	out = append(out, "data: "...)
	out = append(out, msg...)
	return append(out, '\n', '\n')
}
