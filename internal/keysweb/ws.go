package keysweb

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/coder/websocket"

	kp "neokvm/internal/keysproto"
)

const (
	outQueue     = 512             // messages waiting for a page; a page that falls this far behind is dropped
	writeTimeout = 5 * time.Second // one websocket write
	readLimit    = 64 << 10        // a text of 4096 characters fits even when every one is escaped
)

// guardWords are the confirmation words of section 5, by action.
var guardWords = map[kp.Action]string{
	kp.ActionCtrlAltDel: "RESTART",
	kp.ActionUSBWake:    "USBWAKE",
	kp.ActionPower:      "POWER",
	kp.ActionSleep:      "SLEEP",
	kp.ActionWake:       "WAKE",
	kp.ActionSysRq:      "SYSRQ",
}

// page is one connected websocket.
type page struct {
	id     int
	conn   *websocket.Conn
	out    chan []byte
	ctx    context.Context
	cancel context.CancelFunc

	// guarded by Hub.mu
	last    StateMsg
	sent    bool
	reason  string
	metrics bool // the page sent an hb with n, so it gets stats messages
}

// push queues a message without blocking. A page whose queue is full is
// disconnected.
func (p *page) push(b []byte) {
	select {
	case p.out <- b:
	default:
		p.cancel()
	}
}

func (p *page) writer() {
	for {
		select {
		case b := <-p.out:
			ctx, cancel := context.WithTimeout(p.ctx, writeTimeout)
			err := p.conn.Write(ctx, websocket.MessageText, b)
			cancel()
			if err != nil {
				p.cancel()
				p.conn.CloseNow()
				return
			}
		case <-p.ctx.Done():
			p.conn.CloseNow()
			return
		}
	}
}

func marshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// ServeHTTP serves /keys/ws. It refuses an upgrade whose Origin names
// another host and port than Host.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !SameOrigin(r) {
		http.Error(w, "request from another origin refused", http.StatusForbidden)
		return
	}
	// The library's own same origin check stays on as well.
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(readLimit)
	p := h.join(conn, r.RemoteAddr)
	if p == nil {
		conn.Close(websocket.StatusGoingAway, "server stopping")
		return
	}
	defer h.leave(p)
	go p.writer()
	for {
		typ, data, err := conn.Read(p.ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			h.touch(p)
			p.push(errMsg("", CodeBadMsg, "Messages are JSON objects in text frames."))
			continue
		}
		h.handle(p, data)
	}
}

func (h *Hub) join(conn *websocket.Conn, remote string) *page {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.nextID++
	p := &page{id: h.nextID, conn: conn, out: make(chan []byte, outQueue)}
	p.ctx, p.cancel = context.WithCancel(h.ctx)
	h.pages[p] = struct{}{}
	h.logf("keys: page %d connected from %s, %d page(s) connected", p.id, remote, len(h.pages))
	h.broadcastLocked()
	return p
}

func (h *Hub) leave(p *page) {
	h.mu.Lock()
	delete(h.pages, p)
	if h.controller == p {
		h.endControlLocked(reasonClosed)
	}
	h.logf("keys: page %d disconnected, %d page(s) connected", p.id, len(h.pages))
	h.broadcastLocked()
	h.mu.Unlock()
	p.cancel()
}

// touch records a message from p for the silence rule.
func (h *Hub) touch(p *page) {
	h.mu.Lock()
	if h.controller == p {
		h.lastSeen = time.Now()
	}
	h.mu.Unlock()
}

// handle reads one page message.
func (h *Hub) handle(p *page, data []byte) {
	h.touch(p)
	f, t, err := parse(data)
	if err != nil {
		p.push(errMsg(t, CodeBadMsg, err.Error()))
		return
	}
	bad := func(err error) { p.push(errMsg(t, CodeBadMsg, err.Error())) }
	switch t {
	case "take":
		h.take(p)
	case "drop":
		h.drop(p)
	case "hb":
		// An hb with n is answered at once, so the page can time the
		// round trip. Such a page also gets the stats messages, until it
		// sends an hb without n again.
		raw, ok := f["n"]
		n := 0
		if ok {
			var err error
			if n, err = rawInt("n", raw, 0, 1<<30); err != nil {
				bad(err)
				return
			}
		}
		h.mu.Lock()
		p.metrics = ok
		h.mu.Unlock()
		if ok {
			p.push([]byte(fmt.Sprintf(`{"t":"hb","n":%d}`, n)))
		}
	case "release":
		h.release(p)

	case "kbd":
		id, err := f.optID()
		if err != nil {
			bad(err)
			return
		}
		o := &op{t: t, id: id}
		mods, err := f.integer("mods", 0, 255)
		if err != nil {
			p.push(o.errMsg(CodeBadMsg, err.Error()))
			return
		}
		keys, err := f.keys()
		if err != nil {
			p.push(o.errMsg(CodeBadMsg, err.Error()))
			return
		}
		for _, k := range keys {
			o.lock = o.lock || k == 0x39 || k == 0x47 || k == 0x53 // Caps, Scroll, Num Lock
		}
		o.req = kp.Keyboard(byte(mods), keys)
		h.submit(p, o, func() []byte {
			if why := kp.BlockedKeyboard(byte(mods), keys[:]); why != "" {
				return o.errMsg(CodeBlocked, why+" is blocked here, use the guarded action.")
			}
			// The allow list also refuses the modifier usages 0xE0 to 0xE7,
			// which belong in mods.
			if _, ok := kp.AllowedKeyboardKeys(keys[:]); !ok {
				return o.errMsg(CodeBlocked, "That key is not on the allowed list.")
			}
			return nil
		})

	case "btn":
		b, err := f.integer("b", 0, 31)
		if err != nil {
			bad(err)
			return
		}
		h.submit(p, &op{t: t, req: kp.MouseButtons(byte(b))}, nil)

	case "abs":
		x, err := f.integer("x", 0, kp.AbsMax)
		if err != nil {
			bad(err)
			return
		}
		y, err := f.integer("y", 0, kp.AbsMax)
		if err != nil {
			bad(err)
			return
		}
		h.submit(p, &op{t: t, ax: x, ay: y}, nil)

	case "rel":
		dx, err := f.integer("dx", -32768, 32767)
		if err != nil {
			bad(err)
			return
		}
		dy, err := f.integer("dy", -32768, 32767)
		if err != nil {
			bad(err)
			return
		}
		h.submit(p, &op{t: t, dx: dx, dy: dy}, nil)

	case "wheel":
		v, err := f.integer("v", -127, 127)
		if err != nil {
			bad(err)
			return
		}
		hz, err := f.integer("h", -127, 127)
		if err != nil {
			bad(err)
			return
		}
		h.submit(p, &op{t: t, wv: v, wh: hz}, nil)

	case "consumer":
		id, err := f.optID()
		if err != nil {
			bad(err)
			return
		}
		o := &op{t: t, id: id}
		u, err := f.integer("u", 0, 65535)
		if err != nil {
			p.push(o.errMsg(CodeBadMsg, err.Error()))
			return
		}
		o.req = kp.Consumer(uint16(u))
		h.submit(p, o, func() []byte {
			if kp.IsBlockedConsumer(uint16(u)) {
				return o.errMsg(CodeBlocked, "This media key is blocked here, use the guarded action.")
			}
			if !kp.AllowedConsumerUsage(uint16(u)) {
				return o.errMsg(CodeBlocked, "That media key is not on the allowed list.")
			}
			return nil
		})

	case "mode":
		m, err := f.integer("m", 0, 1)
		if err != nil {
			bad(err)
			return
		}
		h.submit(p, &op{t: t, mode: kp.Mode(m)}, nil)

	case "text":
		s, err := f.text()
		if err != nil {
			bad(err)
			return
		}
		slow, err := f.optBool("slow")
		if err != nil {
			bad(err)
			return
		}
		strokes, at := kp.TextStrokes(kp.TextMaps["us"], s)
		var states []kp.KeyState
		if at < 0 {
			states = kp.TextStates(strokes)
		}
		delay := time.Duration(kp.TypeDelayFast)
		if slow {
			delay = kp.TypeDelaySlow
		}
		h.submit(p, &op{kind: opText, t: t, states: states, n: len(strokes), delay: delay}, func() []byte {
			if at >= 0 {
				return errChar(at)
			}
			if why := kp.BlockedState(states); why != "" {
				return errMsg(t, CodeBlocked, why+" is blocked here, use the guarded action.")
			}
			return nil
		})

	case "guarded":
		a, err := f.integer("action", 1, 6)
		if err != nil {
			bad(err)
			return
		}
		arg, err := f.integer("arg", 0, 255)
		if err != nil {
			bad(err)
			return
		}
		word, err := f.str("word")
		if err != nil {
			bad(err)
			return
		}
		action := kp.Action(a)
		h.submit(p, &op{t: t, action: action, req: kp.Guarded(action, byte(arg))}, func() []byte {
			if action == kp.ActionSysRq {
				if arg < 0x04 || arg > 0x27 {
					return errMsg(t, CodeBadArg, "SysRq needs a letter or digit key usage from 0x04 to 0x27.")
				}
			} else if arg != 0 {
				return errMsg(t, CodeBadArg, "This action takes arg 0.")
			}
			if word != guardWords[action] {
				h.logf("keys: page %d guarded action %s refused, wrong word", p.id, action)
				return errMsg(t, CodeConfirm, "The confirmation word is wrong.")
			}
			return nil
		})

	case "layout":
		l, err := f.integer("l", 0, 1)
		if err != nil {
			bad(err)
			return
		}
		h.submit(p, &op{t: t, layout: kp.Layout(l), req: kp.USBLayout(kp.Layout(l))}, nil)

	case "reconnect":
		h.submit(p, &op{t: t, req: kp.USBReconnect()}, nil)

	default:
		p.push(errMsg(t, CodeBadMsg, "Unknown message type."))
	}
}
