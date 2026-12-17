package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io/fs"
	"math"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"neokvm/web"
)

// Stub server for the page. It serves the embedded page files, answers the
// fetches the page makes with harmless JSON, serves a static picture as the
// video stream and runs a recording fake of /keys/ws (docs/keys-web.md).

const picW, picH = 640, 360

func picture() []byte {
	img := image.NewRGBA(image.Rect(0, 0, picW, picH))
	for y := 0; y < picH; y++ {
		for x := 0; x < picW; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 255 / picW), uint8(y * 255 / picH), 90, 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func newHandler(fk *fakeKeys, ev *fakeEvents) http.Handler {
	pic := picture()
	files, err := fs.Sub(web.FS, ".")
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(files)))
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	sendPic := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(pic)
	}
	mux.HandleFunc("/video/stream", sendPic)
	mux.HandleFunc("/video/snapshot", sendPic)
	began := time.Now()
	mux.HandleFunc("/api/video/stats", func(w http.ResponseWriter, r *http.Request) {
		ms := time.Since(began).Milliseconds()
		writeJSON(w, map[string]any{"frames": ms * 60 / 1000, "known": true, "ms": ms, "size": "1920x1080", "fps": 60,
			"source": map[string]any{"captured_fps": 60, "width": 1920, "height": 1080, "online": true}})
	})
	mux.HandleFunc("/api/video/mode", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "size": "1920x1080", "fps": 30})
	})
	mux.HandleFunc("/api/build", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"build": "0123456789abcdef"})
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, ev.snapshot())
	})
	mux.HandleFunc("/api/events", ev.serve)
	mux.HandleFunc("/api/video/capture-port", func(w http.ResponseWriter, r *http.Request) {
		f := ev.get("capture-port")
		writeJSON(w, map[string]any{"ok": f.State == "ok", "detail": f.Detail})
	})
	mux.HandleFunc("/api/video/replug", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			time.Sleep(ev.actionDelay())
			writeJSON(w, map[string]any{"ok": true, "detail": "stub replug"})
			return
		}
		f := ev.get("replug")
		writeJSON(w, map[string]any{"ok": f.State == "ok", "detail": f.Detail})
	})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "detail": "stub"})
	})
	mux.HandleFunc("/keys/ws", fk.serve)
	return ev.record(mux)
}

// ---- fake /api/events (docs/events.md) ----

type feature struct {
	State  string `json:"state"`
	Detail string `json:"detail"`
}

type reqRec struct {
	At           time.Time
	Method, Path string
}

type fakeEvents struct {
	mu     sync.Mutex
	state  map[string]feature
	subs   map[chan map[string]feature]chan struct{} // message queue to drop signal
	opened int
	reqs   []reqRec
	delay  time.Duration // how long a POST card action takes
}

func defaultFeatures() map[string]feature {
	return map[string]feature{
		"video":        {"running", "stub picture"},
		"serial":       {"disabled", "stub"},
		"power":        {"placeholder", "stub"},
		"keyboard":     {"running", "stub"},
		"drive":        {"placeholder", "stub"},
		"capture-port": {"ok", "stub socket"},
		"replug":       {"unavailable", "stub card"},
	}
}

func newFakeEvents() *fakeEvents {
	return &fakeEvents{state: defaultFeatures(), subs: map[chan map[string]feature]chan struct{}{}}
}

// record wraps h and keeps the method and path of every request.
func (ev *fakeEvents) record(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ev.mu.Lock()
		ev.reqs = append(ev.reqs, reqRec{time.Now(), r.Method, r.URL.Path})
		ev.mu.Unlock()
		h.ServeHTTP(w, r)
	})
}

func (ev *fakeEvents) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no flush", http.StatusInternalServerError)
		return
	}
	q := make(chan map[string]feature, 16)
	drop := make(chan struct{})
	ev.mu.Lock()
	ev.opened++
	first := make(map[string]feature, len(ev.state))
	for k, v := range ev.state {
		first[k] = v
	}
	ev.subs[q] = drop
	ev.mu.Unlock()
	defer func() {
		ev.mu.Lock()
		delete(ev.subs, q)
		ev.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	write := func(m map[string]feature) bool {
		b, _ := json.Marshal(m)
		_, err := fmt.Fprintf(w, "data: %s\n\n", b)
		fl.Flush()
		return err == nil
	}
	_, _ = fmt.Fprint(w, "retry: 1000\n\n")
	if !write(first) {
		return
	}
	keep := time.NewTicker(15 * time.Second)
	defer keep.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-drop:
			return
		case m := <-q:
			if !write(m) {
				return
			}
		case <-keep.C:
			_, _ = fmt.Fprint(w, ": keep\n\n")
			fl.Flush()
		}
	}
}

// push merges a partial message into the state and sends the keys whose
// state or detail changed to every open stream.
func (ev *fakeEvents) push(m map[string]feature) {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	ch := map[string]feature{}
	for k, v := range m {
		if old, ok := ev.state[k]; ok && old == v {
			continue
		}
		ev.state[k] = v
		ch[k] = v
	}
	if len(ch) == 0 {
		return
	}
	for q := range ev.subs {
		select {
		case q <- ch:
		default: // a page that does not read is dropped
			close(ev.subs[q])
			delete(ev.subs, q)
		}
	}
}

// dropAll ends every open stream, as a server restart does.
func (ev *fakeEvents) dropAll() {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	for q, d := range ev.subs {
		close(d)
		delete(ev.subs, q)
	}
}

func (ev *fakeEvents) reset() {
	ev.push(defaultFeatures())
	ev.mu.Lock()
	ev.delay = 0
	ev.mu.Unlock()
}

func (ev *fakeEvents) get(k string) feature {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	return ev.state[k]
}

func (ev *fakeEvents) snapshot() map[string]feature {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	m := make(map[string]feature, len(ev.state))
	for k, v := range ev.state {
		m[k] = v
	}
	return m
}

func (ev *fakeEvents) setDelay(d time.Duration) {
	ev.mu.Lock()
	ev.delay = d
	ev.mu.Unlock()
}

func (ev *fakeEvents) actionDelay() time.Duration {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	return ev.delay
}

func (ev *fakeEvents) openCount() int {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	return ev.opened
}

func (ev *fakeEvents) openNow() int {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	return len(ev.subs)
}

func (ev *fakeEvents) clearReqs() {
	ev.mu.Lock()
	ev.reqs = nil
	ev.mu.Unlock()
}

func (ev *fakeEvents) requests() []reqRec {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	return append([]reqRec(nil), ev.reqs...)
}

// ---- fake /keys/ws ----

type rec struct {
	At  time.Time
	T   string
	Msg map[string]any
}

type kconn struct {
	id     int
	c      *websocket.Conn
	wmu    sync.Mutex
	msgs   []rec // guarded by fakeKeys.mu
	lastRx time.Time
	open   bool
}

type fakeKeys struct {
	mu         sync.Mutex
	conns      []*kconn
	owner      *kconn
	mode       int
	simple     bool
	holdText   bool   // when set, a text job runs until release
	inputErr   string // when set, kbd and consumer with an id get err with this code
	textJob    *kconn // the page whose held text job runs
	violations []string
	silent     int
}

func newFakeKeys() *fakeKeys {
	f := &fakeKeys{mode: 1}
	go f.silenceLoop()
	return f
}

var inputKinds = map[string]bool{
	"kbd": true, "btn": true, "abs": true, "rel": true, "wheel": true,
	"consumer": true, "mode": true, "release": true, "text": true,
	"guarded": true, "layout": true, "reconnect": true,
}

var guardedWords = map[int]string{1: "RESTART", 2: "USBWAKE", 3: "POWER", 4: "SLEEP", 5: "WAKE", 6: "SYSRQ"}

func (f *fakeKeys) serve(w http.ResponseWriter, r *http.Request) {
	// Default options refuse an Origin that is not the request's host.
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	f.mu.Lock()
	kc := &kconn{id: len(f.conns) + 1, c: c, lastRx: time.Now(), open: true}
	f.conns = append(f.conns, kc)
	f.mu.Unlock()
	f.broadcastState(nil, "")
	ctx := context.Background()
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			break
		}
		if typ != websocket.MessageText {
			f.violation(kc, "binary frame")
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			f.violation(kc, "not JSON: "+string(data))
			f.send(kc, map[string]any{"t": "err", "code": "BAD_MSG", "msg": "Not valid JSON."})
			continue
		}
		f.handle(kc, m)
	}
	f.mu.Lock()
	kc.open = false
	lost := f.owner == kc
	if lost {
		f.owner = nil
	}
	f.mu.Unlock()
	f.broadcastState(nil, "")
}

func (f *fakeKeys) violation(kc *kconn, s string) {
	f.mu.Lock()
	f.violations = append(f.violations, fmt.Sprintf("conn %d: %s", kc.id, s))
	f.mu.Unlock()
}

func (f *fakeKeys) send(kc *kconn, v any) {
	b, _ := json.Marshal(v)
	kc.wmu.Lock()
	defer kc.wmu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = kc.c.Write(ctx, websocket.MessageText, b)
}

func (f *fakeKeys) stateFor(kc *kconn, reason string) map[string]any {
	others := 0
	for _, o := range f.conns {
		if o.open && o != kc {
			others++
		}
	}
	m := map[string]any{
		"t": "state", "control": f.owner == kc, "bridge": true, "link": true,
		"configured": true, "suspended": false, "wake_allowed": true,
		"kbd_boot": false, "simple": f.simple, "busy": false,
		"num": false, "caps": false, "scroll": false, "mode": f.mode,
		"queued": 0, "fw": "stub-1", "others": others,
	}
	if reason != "" {
		m["reason"] = reason
	}
	return m
}

// broadcastState sends state to every open page. lostBy, when set, gets the
// reason field.
func (f *fakeKeys) broadcastState(lostBy *kconn, reason string) {
	f.mu.Lock()
	type out struct {
		kc *kconn
		m  map[string]any
	}
	var outs []out
	for _, kc := range f.conns {
		if !kc.open {
			continue
		}
		r := ""
		if kc == lostBy {
			r = reason
		}
		outs = append(outs, out{kc, f.stateFor(kc, r)})
	}
	f.mu.Unlock()
	for _, o := range outs {
		f.send(o.kc, o.m)
	}
}

func isInt(v any, lo, hi float64) bool {
	n, ok := v.(float64)
	return ok && n == math.Trunc(n) && n >= lo && n <= hi
}

// validate checks a page message against section 3 of the contract.
func validate(m map[string]any) string {
	t, _ := m["t"].(string)
	need := func(k string, lo, hi float64) string {
		if !isInt(m[k], lo, hi) {
			return fmt.Sprintf("%s: field %s %v not an integer in %v..%v", t, k, m[k], lo, hi)
		}
		return ""
	}
	first := func(s ...string) string {
		for _, x := range s {
			if x != "" {
				return x
			}
		}
		return ""
	}
	switch t {
	case "take", "drop", "hb", "release", "reconnect":
		return ""
	case "kbd":
		ks, ok := m["keys"].([]any)
		if !ok || len(ks) > 6 {
			return fmt.Sprintf("kbd: keys %v", m["keys"])
		}
		for _, k := range ks {
			if !isInt(k, 0, 255) {
				return fmt.Sprintf("kbd: key %v", k)
			}
		}
		return first(need("mods", 0, 255), optID(m))
	case "btn":
		return need("b", 0, 31)
	case "abs":
		return first(need("x", 0, 32767), need("y", 0, 32767))
	case "rel":
		return first(need("dx", -32768, 32767), need("dy", -32768, 32767))
	case "wheel":
		return first(need("v", -127, 127), need("h", -127, 127))
	case "consumer":
		return first(need("u", 0, 65535), optID(m))
	case "mode":
		return need("m", 0, 1)
	case "layout":
		return need("l", 0, 1)
	case "text":
		s, ok := m["s"].(string)
		n := utf8.RuneCountInString(s)
		if !ok || n < 1 || n > 4096 {
			return fmt.Sprintf("text: s of %d characters", n)
		}
		if v, has := m["slow"]; has {
			if _, ok := v.(bool); !ok {
				return "text: slow not a boolean"
			}
		}
		return ""
	case "guarded":
		if _, ok := m["word"].(string); !ok {
			return "guarded: word not a string"
		}
		if _, ok := m["arg"].(float64); !ok {
			return "guarded: arg not a number"
		}
		return need("action", 1, 6)
	}
	return fmt.Sprintf("unknown t %q", t)
}

// optID checks the optional id of kbd and consumer (section 8).
func optID(m map[string]any) string {
	if v, ok := m["id"]; ok && !isInt(v, 0, 1<<30) {
		return fmt.Sprintf("%v: id %v", m["t"], v)
	}
	return ""
}

func (f *fakeKeys) handle(kc *kconn, m map[string]any) {
	t, _ := m["t"].(string)
	f.mu.Lock()
	kc.msgs = append(kc.msgs, rec{At: time.Now(), T: t, Msg: m})
	kc.lastRx = time.Now()
	f.mu.Unlock()

	if bad := validate(m); bad != "" {
		f.violation(kc, bad)
		f.send(kc, map[string]any{"t": "err", "for": t, "code": "BAD_MSG", "msg": "The message is not valid."})
		return
	}
	switch t {
	case "hb":
		// An hb with n is echoed, as the server does for the delay figures.
		if n, ok := m["n"]; ok {
			f.send(kc, map[string]any{"t": "hb", "n": n})
		}
		return
	case "take":
		f.mu.Lock()
		prev := f.owner
		f.owner = kc
		f.mu.Unlock()
		if prev != nil && prev != kc {
			f.broadcastState(prev, "taken")
		} else {
			f.broadcastState(nil, "")
		}
		return
	case "drop":
		f.mu.Lock()
		had := f.owner == kc
		if had {
			f.owner = nil
		}
		f.mu.Unlock()
		if had {
			f.broadcastState(kc, "drop")
		}
		return
	}
	if !inputKinds[t] {
		return
	}
	f.mu.Lock()
	has := f.owner == kc
	f.mu.Unlock()
	if !has {
		f.send(kc, map[string]any{"t": "err", "for": t, "code": "NO_CONTROL", "msg": "This page does not have control."})
		return
	}
	f.mu.Lock()
	job := f.textJob == kc
	if job && t == "release" {
		f.textJob = nil
	}
	f.mu.Unlock()
	if job {
		if t == "release" {
			f.send(kc, map[string]any{"t": "err", "for": "text", "code": "STOPPED", "msg": "The text job was stopped."})
		} else {
			f.violation(kc, t+" sent while a text job runs")
			f.send(kc, map[string]any{"t": "err", "for": t, "code": "BUSY", "msg": "Text is being typed."})
		}
		return
	}
	switch t {
	case "kbd":
		mods := int(m["mods"].(float64))
		del := false
		for _, k := range m["keys"].([]any) {
			if u := int(k.(float64)); u == 0x4c || u == 0x63 {
				del = true
			}
		}
		if mods&0x11 != 0 && mods&0x44 != 0 && del {
			f.send(kc, withID(m, map[string]any{"t": "err", "for": t, "code": "BLOCKED", "msg": "Control + Alt + Delete is blocked."}))
			return
		}
		f.delivered(kc, m)
	case "consumer":
		f.delivered(kc, m)
	case "mode":
		f.mu.Lock()
		f.mode = int(m["m"].(float64))
		f.mu.Unlock()
		f.send(kc, map[string]any{"t": "ok", "for": t})
		f.broadcastState(nil, "")
	case "layout":
		f.mu.Lock()
		f.simple = m["l"].(float64) == 1
		f.mu.Unlock()
		f.send(kc, map[string]any{"t": "ok", "for": t})
		f.broadcastState(nil, "")
	case "reconnect":
		f.send(kc, map[string]any{"t": "ok", "for": t})
	case "text":
		f.mu.Lock()
		hold := f.holdText
		if hold {
			f.textJob = kc
		}
		f.mu.Unlock()
		if !hold {
			f.send(kc, map[string]any{"t": "ok", "for": t, "n": utf8.RuneCountInString(m["s"].(string))})
		}
	case "guarded":
		a := int(m["action"].(float64))
		arg := m["arg"].(float64)
		switch {
		case m["word"] != guardedWords[a]:
			f.send(kc, map[string]any{"t": "err", "for": t, "code": "CONFIRM", "msg": "The word is wrong."})
		case a == 6 && !isInt(arg, 0x04, 0x27), a != 6 && arg != 0:
			f.send(kc, map[string]any{"t": "err", "for": t, "code": "BAD_ARG", "msg": "The argument is wrong."})
		default:
			f.send(kc, map[string]any{"t": "ok", "for": t})
		}
	}
}

// withID copies the id of request m into answer a.
func withID(m, a map[string]any) map[string]any {
	if v, ok := m["id"]; ok {
		a["id"] = v
	}
	return a
}

// delivered answers a kbd or consumer with an id as section 8 says, with an
// empty queue, or with the err the case set.
func (f *fakeKeys) delivered(kc *kconn, m map[string]any) {
	if _, ok := m["id"]; !ok {
		return
	}
	f.mu.Lock()
	code := f.inputErr
	f.mu.Unlock()
	t := m["t"].(string)
	if code != "" {
		f.send(kc, withID(m, map[string]any{"t": "err", "for": t, "code": code, "msg": "Stub refusal."}))
		return
	}
	f.send(kc, withID(m, map[string]any{"t": "ok", "for": t, "queued": 0}))
}

// silenceLoop ends control when the owner sends nothing for 1000ms.
func (f *fakeKeys) silenceLoop() {
	for range time.Tick(50 * time.Millisecond) {
		f.mu.Lock()
		o := f.owner
		silent := o != nil && time.Since(o.lastRx) > time.Second
		if silent {
			f.owner = nil
			f.silent++
		}
		f.mu.Unlock()
		if silent {
			f.broadcastState(o, "silent")
		}
	}
}

// ---- script and inspection helpers for the cases ----

func (f *fakeKeys) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

func (f *fakeKeys) conn(i int) *kconn {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i < 1 || i > len(f.conns) {
		return nil
	}
	return f.conns[i-1]
}

func (f *fakeKeys) msgs(kc *kconn) []rec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rec(nil), kc.msgs...)
}

func (f *fakeKeys) clear(kc *kconn) {
	f.mu.Lock()
	kc.msgs = nil
	f.mu.Unlock()
}

func (f *fakeKeys) isOwner(kc *kconn) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.owner == kc
}

func (f *fakeKeys) isOpen(kc *kconn) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return kc.open
}

// revoke ends control of kc with the given reason, as if another page took it.
func (f *fakeKeys) revoke(kc *kconn, reason string) {
	f.mu.Lock()
	if f.owner == kc {
		f.owner = nil
	}
	f.mu.Unlock()
	f.broadcastState(kc, reason)
}

func (f *fakeKeys) closeConn(kc *kconn) {
	_ = kc.c.Close(websocket.StatusGoingAway, "test closes the socket")
}

func (f *fakeKeys) takeViolations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := f.violations
	f.violations = nil
	return v
}

func (f *fakeKeys) reset() {
	f.mu.Lock()
	f.mode = 1
	f.simple = false
	f.holdText = false
	f.inputErr = ""
	f.textJob = nil
	f.mu.Unlock()
}

func (f *fakeKeys) setHoldText(on bool) {
	f.mu.Lock()
	f.holdText = on
	f.mu.Unlock()
}

func (f *fakeKeys) setInputErr(code string) {
	f.mu.Lock()
	f.inputErr = code
	f.mu.Unlock()
}
