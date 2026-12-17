package main

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ---- helpers ----

func waitFor(d time.Duration, what string, fn func() (bool, error)) error {
	end := time.Now().Add(d)
	for {
		ok, err := fn()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if time.Now().After(end) {
			return errors.New("timed out waiting for " + what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *env) waitJS(d time.Duration, expr string) error {
	return waitFor(d, expr, func() (bool, error) {
		var ok bool
		err := e.p.eval("!!("+expr+")", &ok)
		return ok, err
	})
}

func (e *env) str(expr string) string {
	var s string
	if err := e.p.eval("String("+expr+")", &s); err != nil {
		return "error: " + err.Error()
	}
	return s
}

// load opens a fresh copy of the page at #keys on base and waits until the
// page has its keys websocket, its state and the picture.
func (e *env) loadAt(base string) error {
	before := e.fk.count()
	e.n++
	url := fmt.Sprintf("%s/?case=%d#keys", base, e.n)
	if err := e.p.call("Page.navigate", map[string]any{"url": url}, nil); err != nil {
		return err
	}
	if err := waitFor(5*time.Second, "keys websocket", func() (bool, error) {
		return e.fk.count() > before, nil
	}); err != nil {
		return err
	}
	e.conn = e.fk.conn(e.fk.count())
	// The side sections start closed. The cases written before them expect
	// every control to be on screen.
	if !e.sideClosed {
		_ = e.p.eval(`document.querySelectorAll(".keys-side details").forEach((d) => { d.open = true; })`, nil)
	}
	return e.waitJS(5*time.Second, `document.readyState === "complete" &&
		document.getElementById("video-img").naturalWidth > 0 &&
		document.getElementById("keys-state").textContent.includes("Num")`)
}

func (e *env) load() error {
	e.fk.reset()
	e.ev.reset()
	if err := e.loadAt(e.base); err != nil {
		return err
	}
	e.clearConsole()
	return nil
}

// take loads the page and waits for the control it takes by itself.
func (e *env) take() error {
	if err := e.load(); err != nil {
		return err
	}
	if err := waitFor(2*time.Second, "control on the server", func() (bool, error) {
		return e.fk.isOwner(e.conn), nil
	}); err != nil {
		return err
	}
	return e.waitJS(2*time.Second, `document.getElementById("keys-control-state").textContent === "you have control"`)
}

func (e *env) imgRect() (rect, error) { return e.p.rectOf("#video-img") }

// focusPicture clicks the picture, waits for focus and forgets the
// messages the click made.
func (e *env) focusPicture() error {
	r, err := e.imgRect()
	if err != nil {
		return err
	}
	if err := e.p.clickAt(r.cx(), r.cy(), "left"); err != nil {
		return err
	}
	if err := e.waitJS(2*time.Second, `document.activeElement === document.querySelector("#video-box .video-frame")`); err != nil {
		return err
	}
	time.Sleep(150 * time.Millisecond)
	e.fk.clear(e.conn)
	return nil
}

// of returns the recorded messages of the given kinds, or all but hb.
func (e *env) of(kinds ...string) []rec {
	var out []rec
	for _, r := range e.fk.msgs(e.conn) {
		if len(kinds) == 0 && r.T == "hb" {
			continue
		}
		if len(kinds) > 0 && !contains(kinds, r.T) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// waitN waits for at least n messages of the kinds, then a short settle
// time so extra messages would show up too.
func (e *env) waitN(n int, kinds ...string) []rec {
	_ = waitFor(2*time.Second, "messages", func() (bool, error) { return len(e.of(kinds...)) >= n, nil })
	time.Sleep(200 * time.Millisecond)
	return e.of(kinds...)
}

func num(r rec, k string) float64 { v, _ := r.Msg[k].(float64); return v }

func mustAtoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func kbdStr(rs []rec) string {
	var parts []string
	for _, r := range rs {
		ks, _ := r.Msg["keys"].([]any)
		var hex []string
		for _, k := range ks {
			hex = append(hex, fmt.Sprintf("%#02x", int(k.(float64))))
		}
		parts = append(parts, fmt.Sprintf("%d[%s]", int(num(r, "mods")), strings.Join(hex, " ")))
	}
	return strings.Join(parts, ",")
}

func expectKbd(rs []rec, want string) error {
	if got := kbdStr(rs); got != want {
		return fmt.Errorf("kbd got %q want %q", got, want)
	}
	return nil
}

func kindsStr(rs []rec) string {
	var parts []string
	for _, r := range rs {
		parts = append(parts, r.T)
	}
	return strings.Join(parts, ",")
}

func (e *env) press(k key, mods int) error  { return e.p.keyEvent(true, k, mods, false) }
func (e *env) lift(k key, mods int) error   { return e.p.keyEvent(false, k, mods, false) }
func (e *env) repeat(k key, mods int) error { return e.p.keyEvent(true, k, mods, true) }

// buttonRect finds a button by its text inside a container.
func (e *env) buttonRect(container, text string) (rect, error) {
	var r rect
	err := e.p.eval(fmt.Sprintf(`(() => {
		const b = Array.from(document.querySelectorAll(%q + " button")).find((x) => x.textContent === %q);
		if (!b) throw new Error("no button " + %q);
		b.scrollIntoView({block: "center"});
		const q = b.getBoundingClientRect();
		return {X: q.left, Y: q.top, W: q.width, H: q.height}; })()`, container, text, text), &r)
	return r, err
}

func (e *env) clickButton(container, text string) error {
	r, err := e.buttonRect(container, text)
	if err != nil {
		return err
	}
	return e.p.clickAt(r.cx(), r.cy(), "left")
}

func (e *env) lastMsg() string {
	return e.str(`(document.getElementById("keys-msgs").lastElementChild || {}).textContent`)
}

const absMax = 32767.0

// expectAbs moves the pointer to (x, y) and checks one abs near (wx, wy).
func (e *env) expectAbs(x, y, wx, wy, tol float64) error {
	e.fk.clear(e.conn)
	if err := e.p.mouse("mouseMoved", x, y, "none", 0, 0); err != nil {
		return err
	}
	rs := e.waitN(1, "abs")
	if len(rs) != 1 {
		return fmt.Errorf("move to %.1f,%.1f gave %d abs", x, y, len(rs))
	}
	gx, gy := num(rs[0], "x"), num(rs[0], "y")
	if math.Abs(gx-wx) > tol || math.Abs(gy-wy) > tol {
		return fmt.Errorf("move to %.1f,%.1f gave abs %v,%v want %.0f,%.0f", x, y, gx, gy, wx, wy)
	}
	return nil
}

func (e *env) expectNoAbs(x, y float64) error {
	e.fk.clear(e.conn)
	if err := e.p.mouse("mouseMoved", x, y, "none", 0, 0); err != nil {
		return err
	}
	time.Sleep(250 * time.Millisecond)
	if rs := e.of("abs"); len(rs) != 0 {
		return fmt.Errorf("move to %.1f,%.1f outside the picture gave abs %v,%v", x, y, num(rs[0], "x"), num(rs[0], "y"))
	}
	return nil
}

// ---- cases ----

type tcase struct {
	name string
	fn   func(*env) error
}

var cases = []tcase{
	{"tab renders with the picture and no console error", func(e *env) error {
		if err := e.load(); err != nil {
			return err
		}
		if err := e.waitJS(time.Second, `document.getElementById("tab-keys").classList.contains("active") &&
			document.querySelector("#tab-keys #video-img") !== null`); err != nil {
			return err
		}
		var r rect
		r, err := e.imgRect()
		if err != nil {
			return err
		}
		if nw := e.str(`document.getElementById("video-img").naturalWidth`); nw != fmt.Sprint(picW) || r.W < 1 || r.H < 1 {
			return fmt.Errorf("picture natural width %s, box %.0fx%.0f", nw, r.W, r.H)
		}
		time.Sleep(600 * time.Millisecond) // the first status message and render
		if s := e.str(`document.getElementById("keys-state").textContent`); !strings.Contains(s, "link ready") {
			return fmt.Errorf("state line %q", s)
		}
		return nil
	}},

	{"overview table fills from the first status message", func(e *env) error {
		if err := e.load(); err != nil {
			return err
		}
		if err := e.waitJS(2*time.Second, statusRowsJS+" === "+jsq(defaultRows)); err != nil {
			return fmt.Errorf("%v, rows %q", err, e.str(statusRowsJS))
		}
		if n := e.str(`document.getElementById("status-note").textContent`); !noteRe.MatchString(n) {
			return fmt.Errorf("note %q", n)
		}
		if s := e.str(`document.getElementById("video-power-cycle").title`); s != "Capture card: stub socket" {
			return fmt.Errorf("socket title %q", s)
		}
		return nil
	}},
	{"a pushed change to one key shows in its row within 500ms", func(e *env) error {
		if err := e.load(); err != nil {
			return err
		}
		if err := e.waitJS(2*time.Second, statusRowsJS+" === "+jsq(defaultRows)); err != nil {
			return err
		}
		e.ev.push(map[string]feature{"serial": {"running", "stub tty, log on"}})
		want := strings.Replace(defaultRows, "Serial console|disabled|stub", "Serial console|running|stub tty, log on", 1)
		if err := e.waitJS(500*time.Millisecond, statusRowsJS+" === "+jsq(want)); err != nil {
			return fmt.Errorf("%v, rows %q", err, e.str(statusRowsJS))
		}
		if c := e.str(`document.querySelector("#status tbody tr:nth-child(2) td:nth-child(2)").className`); c != "st-running" {
			return fmt.Errorf("state class %q", c)
		}
		e.ev.push(map[string]feature{"video": {"failed", "no device"}})
		if err := e.waitJS(500*time.Millisecond, `document.getElementById("video-state").textContent === "video failed: no device"`); err != nil {
			return fmt.Errorf("%v, video line %q", err, e.str(`document.getElementById("video-state").textContent`))
		}
		e.ev.push(map[string]feature{"capture-port": {"ok", "socket 1-4"}})
		return e.waitJS(500*time.Millisecond, `document.getElementById("video-power-cycle").title === "Capture card: socket 1-4"`)
	}},
	{"no status polling over 4s, one event stream", func(e *env) error {
		e.fk.reset()
		e.ev.reset()
		e.ev.clearReqs()
		start := time.Now()
		if err := e.loadAt(e.base); err != nil {
			return err
		}
		e.clearConsole()
		// Leave and come back to the picture, which used to fetch the card state.
		_ = e.p.eval(`pickTab("overview")`, nil)
		time.Sleep(300 * time.Millisecond)
		_ = e.p.eval(`pickTab("keys")`, nil)
		time.Sleep(time.Until(start.Add(4 * time.Second)))
		streams := 0
		for _, r := range e.ev.requests() {
			switch {
			case r.Path == "/api/events":
				streams++
			case r.Method == "GET" && (r.Path == "/api/status" || r.Path == "/api/video/capture-port" || r.Path == "/api/video/replug"):
				return fmt.Errorf("page made GET %s", r.Path)
			}
		}
		if streams != 1 {
			return fmt.Errorf("%d requests to /api/events", streams)
		}
		if n := e.ev.openNow(); n != 1 {
			return fmt.Errorf("%d open event streams", n)
		}
		return nil
	}},
	{"dropped event stream shows the note, reconnects and shows state again", func(e *env) error {
		if err := e.load(); err != nil {
			return err
		}
		if err := e.waitJS(2*time.Second, statusRowsJS+" === "+jsq(defaultRows)); err != nil {
			return err
		}
		if err := e.p.eval(`window.__notes = [];
			new MutationObserver(() => window.__notes.push(document.getElementById("status-note").textContent))
				.observe(document.getElementById("status-note"), {childList: true, characterData: true, subtree: true})`, nil); err != nil {
			return err
		}
		before := e.ev.openCount()
		e.ev.dropAll()
		if err := e.waitJS(2*time.Second, `window.__notes.includes("server not reachable, reconnecting")`); err != nil {
			return fmt.Errorf("%v, notes %s", err, e.str(`JSON.stringify(window.__notes)`))
		}
		// Changed while the page is away, so only the full first message has it.
		e.ev.push(map[string]feature{"power": {"placeholder", "changed while away"}})
		if err := waitFor(4*time.Second, "a new event stream", func() (bool, error) { return e.ev.openCount() > before, nil }); err != nil {
			return err
		}
		want := strings.Replace(defaultRows, "Power|placeholder|stub", "Power|placeholder|changed while away", 1)
		if err := e.waitJS(2*time.Second, statusRowsJS+" === "+jsq(want)); err != nil {
			return fmt.Errorf("%v, rows %q", err, e.str(statusRowsJS))
		}
		if err := e.waitJS(time.Second, `window.__notes.includes("live")`); err != nil {
			return fmt.Errorf("%v, notes %s", err, e.str(`JSON.stringify(window.__notes)`))
		}
		if n := e.str(`document.getElementById("status-note").textContent`); !noteRe.MatchString(n) {
			return fmt.Errorf("note %q", n)
		}
		if n := e.ev.openNow(); n != 1 {
			return fmt.Errorf("%d open event streams", n)
		}
		return nil
	}},
	{"replug button follows the replug key", func(e *env) error {
		if err := e.load(); err != nil {
			return err
		}
		btn := `document.getElementById("video-replug")`
		state := func(disabled bool, title string) string {
			return fmt.Sprintf(`%s.disabled === %v && %s.title === %q`, btn, disabled, btn, title)
		}
		got := func() string { return e.str(btn+".disabled") + " " + e.str(btn+".title") }
		if err := e.waitJS(2*time.Second, state(true, "stub card")); err != nil {
			return fmt.Errorf("%v, button %s", err, got())
		}
		e.ev.push(map[string]feature{"replug": {"ok", "card ready"}})
		if err := e.waitJS(500*time.Millisecond, state(false, "card ready")); err != nil {
			return fmt.Errorf("%v, button %s", err, got())
		}
		e.ev.push(map[string]feature{"replug": {"unavailable", "no card"}})
		if err := e.waitJS(500*time.Millisecond, state(true, "no card")); err != nil {
			return fmt.Errorf("%v, button %s", err, got())
		}
		// While a card action runs the button stays off, and afterwards it
		// takes the last pushed value.
		e.ev.push(map[string]feature{"replug": {"ok", "card ready"}})
		if err := e.waitJS(500*time.Millisecond, state(false, "card ready")); err != nil {
			return fmt.Errorf("%v, button %s", err, got())
		}
		e.ev.setDelay(800 * time.Millisecond)
		e.ev.clearReqs()
		if err := e.clickButton("#video-box", "Replug screen"); err != nil {
			return err
		}
		if err := e.waitJS(500*time.Millisecond, `document.getElementById("video-power").textContent === "replugging the screen"`); err != nil {
			return err
		}
		e.ev.push(map[string]feature{"replug": {"ok", "card ready again"}})
		if err := e.waitJS(500*time.Millisecond, state(true, "card ready again")); err != nil {
			return fmt.Errorf("%v, button during the action %s", err, got())
		}
		if err := e.waitJS(2*time.Second, `document.getElementById("video-power").textContent === "screen replug done: stub replug"`); err != nil {
			return err
		}
		if err := e.waitJS(200*time.Millisecond, state(false, "card ready again")); err != nil {
			return fmt.Errorf("%v, button after the action %s", err, got())
		}
		if err := e.clickButton("#video-box", "Replug screen"); err != nil {
			return err
		}
		if err := e.waitJS(500*time.Millisecond, state(true, "card ready again")); err != nil {
			return err
		}
		e.ev.push(map[string]feature{"replug": {"unavailable", "card gone"}})
		if err := e.waitJS(2*time.Second, `document.getElementById("video-power").textContent === "screen replug done: stub replug"`); err != nil {
			return err
		}
		if err := e.waitJS(200*time.Millisecond, state(true, "card gone")); err != nil {
			return fmt.Errorf("%v, button after the action %s", err, got())
		}
		for _, r := range e.ev.requests() {
			// The frame counter asks once a second by design, it is not status.
			if r.Method == "GET" && strings.HasPrefix(r.Path, "/api/") && r.Path != "/api/events" && r.Path != "/api/video/stats" {
				return fmt.Errorf("page made GET %s", r.Path)
			}
		}
		return nil
	}},
	{"opening the tab takes control with no click", func(e *env) error {
		if err := e.load(); err != nil {
			return err
		}
		if err := waitFor(2*time.Second, "control on the server", func() (bool, error) { return e.fk.isOwner(e.conn), nil }); err != nil {
			return err
		}
		if err := e.waitJS(time.Second, `document.getElementById("keys-control-state").textContent === "you have control" &&
			document.getElementById("keys-frame-note").hidden`); err != nil {
			return fmt.Errorf("%v, state %q, note %q", err, e.str(`document.getElementById("keys-control-state").textContent`), e.str(frameNoteJS))
		}
		if e.str(`document.getElementById("keys-control")`) != "null" {
			return errors.New("the Take control button is still on the page")
		}
		time.Sleep(600 * time.Millisecond)
		if k := kindsStr(e.of()); k != "take" {
			return fmt.Errorf("sent %q", k)
		}
		return nil
	}},

	{"the delay figures show the round trip and the server's stats", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		// fig reads one figure as "value unit|note".
		fpsPill := `document.getElementById("fps-note").title + "|" + document.getElementById("fps-val").textContent`
		fig := func(k string) string {
			return `(() => { const el = document.querySelector('#keys-stats [data-k="` + k + `"]'); if (!el) return "missing";
				const t = (c) => { const p = el.querySelector(c); return p ? p.textContent : ""; };
				return t(".stat-val") + " " + t(".stat-unit") + "|" + t(".stat-note"); })()`
		}
		if err := e.waitJS(3*time.Second, `/^[0-9.]+ ms\|max [0-9.]+ ms$/.test(`+fig("rtt")+`)`); err != nil {
			return fmt.Errorf("%v, round trip %q", err, e.str(fig("rtt")))
		}
		if got := e.str(fig("kbd")); got != "– ms|" {
			return fmt.Errorf("keyboard figure before any key %q", got)
		}
		if err := e.waitJS(4*time.Second, `/^(59|60|61) fps\|card 60 fps · 1920x1080$/.test(`+fig("fps")+`) &&
			/^video (59|60|61) fps \(card 60 fps, 1920x1080\)$/.test(document.getElementById("fps-note").title) &&
			/^(59|60|61)$/.test(document.getElementById("fps-val").textContent)`); err != nil {
			return fmt.Errorf("%v, video figure %q, top bar %q", err, e.str(fig("fps")), e.str(fpsPill))
		}
		if got := e.str(`document.querySelector('#keys-stats [data-k="fps"]').className`); got != "stat lv-plain" {
			return fmt.Errorf("video figure classes %q, want the good colour", got)
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		if err := e.press(letter('a'), 0); err != nil {
			return err
		}
		if err := e.lift(letter('a'), 0); err != nil {
			return err
		}
		e.fk.send(e.conn, map[string]any{"t": "stats",
			"kbd": map[string]any{"n": 2, "avg": 3.0, "max": 5.0}, "mouse": map[string]any{"n": 0, "avg": 0, "max": 0},
			"lock": map[string]any{"n": 1, "avg": 20.0, "max": 20.0}})
		if err := e.waitJS(3*time.Second, `/^[0-9.]+ ms\|max [0-9.]+ ms$/.test(`+fig("kbd")+`) &&
			`+fig("srvk")+` === "3.0 ms|max 5.0 ms" &&
			/^[0-9.]+ ms\|$/.test(`+fig("lock")+`)`); err != nil {
			return fmt.Errorf("%v, keyboard %q, server %q, lock %q", err, e.str(fig("kbd")), e.str(fig("srvk")), e.str(fig("lock")))
		}
		if e.str(`String(document.getElementById("keys-frame-stats").hidden)`) != "true" {
			return errors.New("the in-picture figures show outside full screen")
		}
		// The switch in the top bar hides every figure and brings them back.
		shown := `String(document.getElementById("keys-stats").hidden) + "|" + String(document.getElementById("fps-note").hidden)`
		e.str(`(document.getElementById("metrics-on").click(), "")`)
		if got := e.str(shown); got != "true|true" {
			return fmt.Errorf("with metrics off: %q", got)
		}
		e.str(`(document.getElementById("metrics-on").click(), "")`)
		if err := e.waitJS(4*time.Second, `document.getElementById("keys-stats").hidden === false &&
			document.getElementById("fps-note").hidden === false &&
			/^video (59|60|61) fps/.test(document.getElementById("fps-note").title) && `+fig("kbd")+` === "– ms|"`); err != nil {
			return fmt.Errorf("%v, with metrics back on: %q, keyboard %q", err, e.str(shown), e.str(fig("kbd")))
		}
		return nil
	}},

	{"the video bar lists modes from highest to lowest and the frame pill follows the metrics switch", func(e *env) error {
		if err := e.load(); err != nil {
			return err
		}
		modes := `Array.from(document.querySelectorAll("#video-mode option")).map((o) => o.value).join(" ")`
		if got, want := e.str(modes), "1920x1080@60 1920x1080@50 1920x1080@30 1280x720@60 1280x720@50 1280x720@30"; got != want {
			return fmt.Errorf("modes %q, want %q", got, want)
		}
		if got := e.str(`String(document.getElementById("video-port") === null)`); got != "true" {
			return errors.New("the old socket line is still on the page")
		}
		if got := e.str(`document.getElementById("video-power-cycle").title`); !strings.HasPrefix(got, "Capture card") {
			return fmt.Errorf("restart button title %q", got)
		}
		pill := `String(document.getElementById("fps-note").hidden) + "|" + document.getElementById("fps-note").className + "|" + document.getElementById("fps-val").textContent`
		if err := e.waitJS(4*time.Second, `/^false\|pill lv-plain\|(59|60|61)$/.test(`+pill+`)`); err != nil {
			return fmt.Errorf("%v, pill with metrics on %q", err, e.str(pill))
		}
		e.str(`(document.getElementById("metrics-on").click(), "")`)
		got := e.str(pill)
		e.str(`(document.getElementById("metrics-on").click(), "")`)
		if !strings.HasPrefix(got, "true|") {
			return fmt.Errorf("pill with metrics off %q", got)
		}
		return nil
	}},

	{"the side sections start closed, in order of use, and remember what was opened", func(e *env) error {
		const forget = `localStorage.removeItem("neokvm.side.open")`
		e.sideClosed = true
		defer func() {
			e.sideClosed = false
			_ = e.p.eval(forget, nil)
		}()
		if err := e.load(); err != nil {
			return err
		}
		_ = e.p.eval(forget, nil)
		if err := e.load(); err != nil {
			return err
		}
		sides := `Array.from(document.querySelectorAll(".keys-side details.side")).map((d) => d.id + (d.open ? "+" : "-")).join(" ")`
		if got, want := e.str(sides), "side-shortcuts- side-text- side-guarded- side-media- side-usb-"; got != want {
			return fmt.Errorf("sections on a first visit %q, want %q", got, want)
		}
		if got := e.str(`String(document.getElementById("keys-text").checkVisibility())`); got != "false" {
			return fmt.Errorf("the text box of a closed section is visible: %s", got)
		}
		_ = e.p.eval(`document.querySelector("#side-text summary").click()`, nil)
		if err := e.waitJS(time.Second, `localStorage.getItem("neokvm.side.open") === '["side-text"]'`); err != nil {
			return fmt.Errorf("%v, stored %q", err, e.str(`String(localStorage.getItem("neokvm.side.open"))`))
		}
		if err := e.load(); err != nil {
			return err
		}
		if got, want := e.str(sides), "side-shortcuts- side-text+ side-guarded- side-media- side-usb-"; got != want {
			return fmt.Errorf("sections after a reload %q, want %q", got, want)
		}
		if got := e.str(`Array.from(document.querySelectorAll("#keys-sc-console button")).map((b) => b.textContent + "=" + b.title).join(",")`); !strings.HasPrefix(got, "F1=Control + Alt + F1,F2=") || !strings.HasSuffix(got, "F12=Control + Alt + F12") {
			return fmt.Errorf("console buttons %q", got)
		}
		return nil
	}},

	{"after reason link the page takes control back, at most once per 500ms", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.watchFrameNote(); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		start := time.Now()
		e.fk.revoke(e.conn, "link")
		if err := waitFor(1500*time.Millisecond, "a take after the link loss", func() (bool, error) { return len(e.takes()) > 0, nil }); err != nil {
			return err
		}
		first := e.takes()[0].Sub(start)
		// A link that keeps failing: the server ends control every 100ms.
		for time.Since(start) < 2*time.Second {
			e.fk.revoke(e.conn, "link")
			time.Sleep(100 * time.Millisecond)
		}
		ts := e.takes()
		var min time.Duration = time.Hour
		for i := 1; i < len(ts); i++ {
			if d := ts[i].Sub(ts[i-1]); d < min {
				min = d
			}
		}
		e.note("first take after %v, %d takes in 2s, shortest gap %v", first.Round(time.Millisecond), len(ts), min.Round(time.Millisecond))
		if len(ts) < 2 || len(ts) > 5 || min < 450*time.Millisecond {
			return errors.New("take timing out of range")
		}
		if err := waitFor(time.Second, "control back", func() (bool, error) { return e.fk.isOwner(e.conn), nil }); err != nil {
			return err
		}
		if err := e.waitJS(time.Second, `document.getElementById("keys-control-state").textContent === "you have control" &&
			document.getElementById("keys-frame-note").hidden`); err != nil {
			return err
		}
		want := "no control: the link to the keys board was lost, taking it back"
		if s := e.str(`JSON.stringify(window.__fnotes)`); !strings.Contains(s, jsq(want)) {
			return fmt.Errorf("in-frame note showed %s", s)
		}
		return nil
	}},

	{"after reason taken nothing is taken for 2s, a press on the picture takes it back", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		e.fk.revoke(e.conn, "taken")
		want := "another page has control, click the picture to take it back"
		if err := e.waitJS(time.Second, `document.getElementById("keys-control-state").textContent === `+jsq(want)); err != nil {
			return err
		}
		if n := e.str(frameNoteJS); n != want {
			return fmt.Errorf("in-frame note %q", n)
		}
		e.fk.clear(e.conn)
		r, _ := e.imgRect()
		_ = e.p.mouse("mouseMoved", r.cx()+5, r.cy()+5, "none", 0, 0)
		_ = e.clickButton("#keys-media", "Mute")
		time.Sleep(2 * time.Second)
		if k := kindsStr(e.of()); k != "" {
			return fmt.Errorf("sent %q without a press on the picture", k)
		}
		if n := e.str(frameNoteJS); n != want {
			return fmt.Errorf("in-frame note %q", n)
		}
		_ = e.p.clickAt(r.cx(), r.cy(), "left")
		if k := kindsStr(e.waitN(1)); k != "take" {
			return fmt.Errorf("press sent %q", k)
		}
		if err := e.waitJS(time.Second, `document.getElementById("keys-control-state").textContent === "you have control" &&
			document.getElementById("keys-frame-note").hidden`); err != nil {
			return fmt.Errorf("%v, note %q", err, e.str(frameNoteJS))
		}
		// A key with the picture focused takes it back as well, and is not sent.
		e.fk.revoke(e.conn, "taken")
		if err := e.waitJS(time.Second, `document.getElementById("keys-control-state").textContent === `+jsq(want)); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		_ = e.press(letter('a'), 0)
		_ = e.lift(letter('a'), 0)
		if k := kindsStr(e.waitN(1)); k != "take" {
			return fmt.Errorf("key sent %q", k)
		}
		return waitFor(time.Second, "control back", func() (bool, error) { return e.fk.isOwner(e.conn), nil })
	}},

	{"hb about every 250ms after take", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		time.Sleep(1600 * time.Millisecond)
		rs := e.fk.msgs(e.conn)
		var hbs []time.Time
		for _, r := range rs {
			if r.T != "hb" {
				return fmt.Errorf("unexpected %s", r.T)
			}
			hbs = append(hbs, r.At)
		}
		if len(hbs) < 5 || len(hbs) > 8 {
			return fmt.Errorf("%d hb in 1.6s", len(hbs))
		}
		var max time.Duration
		for i := 1; i < len(hbs); i++ {
			if d := hbs[i].Sub(hbs[i-1]); d > max {
				max = d
			}
		}
		mean := hbs[len(hbs)-1].Sub(hbs[0]) / time.Duration(len(hbs)-1)
		e.note("%d hb, mean %v, longest gap %v", len(hbs), mean.Round(time.Millisecond), max.Round(time.Millisecond))
		if mean < 200*time.Millisecond || mean > 300*time.Millisecond || max > 450*time.Millisecond {
			return errors.New("hb timing out of range")
		}
		return nil
	}},

	{"key A down and up", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		_ = e.press(letter('a'), 0)
		_ = e.lift(letter('a'), 0)
		return expectKbd(e.waitN(2, "kbd"), "0[0x04],0[]")
	}},

	{"Shift + A", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		_ = e.press(keys["Shift"], 8)
		_ = e.press(letter('a'), 8)
		_ = e.lift(letter('a'), 8)
		_ = e.lift(keys["Shift"], 0)
		return expectKbd(e.waitN(4, "kbd"), "2[],2[0x04],2[],0[]")
	}},

	{"auto repeat is ignored", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		_ = e.press(letter('a'), 0)
		for i := 0; i < 3; i++ {
			_ = e.repeat(letter('a'), 0)
		}
		_ = e.lift(letter('a'), 0)
		return expectKbd(e.waitN(2, "kbd"), "0[0x04],0[]")
	}},

	{"a seventh key is ignored", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		for c := byte('a'); c <= 'g'; c++ {
			_ = e.press(letter(c), 0)
		}
		for c := byte('a'); c <= 'g'; c++ {
			_ = e.lift(letter(c), 0)
		}
		return expectKbd(e.waitN(12, "kbd"),
			"0[0x04],0[0x04 0x05],0[0x04 0x05 0x06],0[0x04 0x05 0x06 0x07],0[0x04 0x05 0x06 0x07 0x08],"+
				"0[0x04 0x05 0x06 0x07 0x08 0x09],0[0x05 0x06 0x07 0x08 0x09],0[0x06 0x07 0x08 0x09],"+
				"0[0x07 0x08 0x09],0[0x08 0x09],0[0x09],0[]")
	}},

	{"keys typed into the paste box send no kbd", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		if err := e.p.click("#keys-text"); err != nil {
			return err
		}
		for _, c := range []byte("hi") {
			_ = e.press(letter(c), 0)
			_ = e.lift(letter(c), 0)
		}
		time.Sleep(300 * time.Millisecond)
		if rs := e.of("kbd"); len(rs) != 0 {
			return fmt.Errorf("sent %s", kbdStr(rs))
		}
		if v := e.str(`document.getElementById("keys-text").value`); v != "hi" {
			return fmt.Errorf("paste box holds %q", v)
		}
		return nil
	}},

	{"Control + Alt + Delete is not sent and points to the guarded section", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		_ = e.press(keys["Control"], 2)
		_ = e.press(keys["Alt"], 3)
		_ = e.press(keys["Delete"], 3)
		_ = e.lift(keys["Delete"], 3)
		_ = e.lift(keys["Alt"], 2)
		_ = e.lift(keys["Control"], 0)
		if err := expectKbd(e.waitN(4, "kbd"), "1[],5[],1[],0[]"); err != nil {
			return err
		}
		if m := e.lastMsg(); !strings.Contains(m, "Guarded actions") {
			return fmt.Errorf("message %q", m)
		}
		return nil
	}},

	{"absolute pointer move is in range and scaled", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		r, err := e.imgRect()
		if err != nil {
			return err
		}
		tol := 1.5 * absMax / r.W
		for _, f := range [][2]float64{{0.25, 0.5}, {0.75, 0.25}, {0.5, 0.9}} {
			if err := e.expectAbs(r.X+f[0]*r.W, r.Y+f[1]*r.H, f[0]*absMax, f[1]*absMax, tol); err != nil {
				return err
			}
		}
		if err := e.expectAbs(r.X+0.2, r.Y+0.2, 0, 0, tol); err != nil {
			return err
		}
		if err := e.expectAbs(r.X+r.W-0.2, r.Y+r.H-0.2, absMax, absMax, tol); err != nil {
			return err
		}
		f, err := e.p.rectOf("#video-box .video-frame")
		if err != nil {
			return err
		}
		if r.X-f.X < 20 {
			return fmt.Errorf("frame has no room beside the picture (%.0f)", r.X-f.X)
		}
		return e.expectNoAbs(r.X-10, r.cy())
	}},

	{"motion is sent without waiting for an animation frame", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		// No animation frame ever runs from here on.
		_ = e.p.eval(`window.requestAnimationFrame = () => 0`, nil)
		r, err := e.imgRect()
		if err != nil {
			return err
		}
		e.fk.clear(e.conn)
		// Two moves close together: the first goes at once, the second
		// when 4ms are over, and nothing waits for a frame.
		for _, f := range []float64{0.3, 0.6} {
			if err := e.p.mouse("mouseMoved", r.X+f*r.W, r.cy(), "none", 0, 0); err != nil {
				return err
			}
		}
		rs := e.waitN(2, "abs")
		if len(rs) < 1 || len(rs) > 2 {
			return fmt.Errorf("%d abs for two moves: %s", len(rs), msgsJSON(rs))
		}
		if x := num(rs[len(rs)-1], "x"); math.Abs(x-0.6*absMax) > 1.5*absMax/r.W {
			return fmt.Errorf("last abs x %v, want about %.0f", x, 0.6*absMax)
		}
		// A button change still sends the pending motion first, on the
		// press and on the release.
		e.fk.clear(e.conn)
		if err := e.p.mouse("mousePressed", r.X+0.4*r.W, r.cy(), "left", 1, 1); err != nil {
			return err
		}
		if err := e.p.mouse("mouseReleased", r.X+0.4*r.W, r.cy(), "left", 0, 1); err != nil {
			return err
		}
		if got := kindsStr(e.waitN(3, "abs", "btn")); !regexp.MustCompile(`^(abs,)+btn,(abs,)*btn$`).MatchString(got) {
			return fmt.Errorf("click sent %s", got)
		}
		return nil
	}},

	{"absolute pointer on a letterboxed picture", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.p.eval(`(() => { const i = document.getElementById("video-img");
			i.style.width = "800px"; i.style.height = "200px"; })()`, nil); err != nil {
			return err
		}
		time.Sleep(100 * time.Millisecond)
		r, err := e.imgRect()
		if err != nil {
			return err
		}
		if math.Abs(r.W-800) > 1 || math.Abs(r.H-200) > 1 {
			return fmt.Errorf("box %.0fx%.0f", r.W, r.H)
		}
		dh := r.H
		dw := float64(picW) * dh / float64(picH)
		left := r.X + (r.W-dw)/2
		tol := 1.5 * absMax / dw
		if err := e.expectAbs(r.cx(), r.cy(), absMax/2, absMax/2, tol); err != nil {
			return err
		}
		if err := e.expectAbs(left+0.1*dw, r.Y+0.9*dh, 0.1*absMax, 0.9*absMax, tol); err != nil {
			return err
		}
		if err := e.expectAbs(left+0.95*dw, r.Y+0.05*dh, 0.95*absMax, 0.05*absMax, tol); err != nil {
			return err
		}
		return e.expectNoAbs(r.X+20, r.cy())
	}},

	{"buttons left right middle give btn 1 2 4 and 0", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		r, err := e.imgRect()
		if err != nil {
			return err
		}
		_ = e.p.mouse("mouseMoved", r.cx(), r.cy(), "none", 0, 0)
		time.Sleep(100 * time.Millisecond)
		e.fk.clear(e.conn)
		for _, b := range []string{"left", "right", "middle"} {
			_ = e.p.mouse("mousePressed", r.cx(), r.cy(), b, buttonBits[b], 1)
			_ = e.p.mouse("mouseReleased", r.cx(), r.cy(), b, 0, 1)
		}
		rs := e.waitN(6, "btn")
		var got []string
		for _, x := range rs {
			got = append(got, fmt.Sprint(num(x, "b")))
		}
		if g := strings.Join(got, ","); g != "1,0,2,0,4,0" {
			return fmt.Errorf("btn %s", g)
		}
		if h := e.str(`location.hash`); h != "#keys" {
			return fmt.Errorf("page left the tab, hash %s", h)
		}
		return nil
	}},

	{"wheel up gives positive v", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		r, err := e.imgRect()
		if err != nil {
			return err
		}
		_ = e.p.mouse("mouseMoved", r.cx(), r.cy(), "none", 0, 0)
		time.Sleep(100 * time.Millisecond)
		e.fk.clear(e.conn)
		_ = e.p.wheel(r.cx(), r.cy(), 0, -100)
		rs := e.waitN(1, "wheel")
		if len(rs) != 1 || num(rs[0], "v") != 1 || num(rs[0], "h") != 0 {
			return fmt.Errorf("up gave %v", msgsJSON(rs))
		}
		e.fk.clear(e.conn)
		_ = e.p.wheel(r.cx(), r.cy(), 0, 300)
		rs = e.waitN(1, "wheel")
		if len(rs) != 1 || num(rs[0], "v") != -3 {
			return fmt.Errorf("down gave %v", msgsJSON(rs))
		}
		return nil
	}},

	{"window blur sends release while a key is held", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		_ = e.p.eval(`window.__ev = []; addEventListener("blur", () => window.__ev.push("blur"));
			document.addEventListener("visibilitychange", () => window.__ev.push(document.visibilityState))`, nil)
		_ = e.press(letter('a'), 0)
		if err := expectKbd(e.waitN(1, "kbd"), "0[0x04]"); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		// A real window blur: open a second browser window and bring it to
		// the front, so this page loses focus but stays visible.
		var t struct {
			TargetID string `json:"targetId"`
		}
		real := false
		if err := e.b.call("", "Target.createTarget", map[string]any{"url": "about:blank", "newWindow": true}, &t); err == nil {
			_ = e.b.call("", "Target.activateTarget", map[string]any{"targetId": t.TargetID}, nil)
			time.Sleep(300 * time.Millisecond)
			ev := e.str(`window.__ev.join(",")`)
			real = ev == "blur"
			if !real {
				e.note("second window gave events %q", ev)
			}
			_ = e.b.call("", "Target.closeTarget", map[string]any{"targetId": t.TargetID}, nil)
			_ = e.b.call("", "Target.activateTarget", map[string]any{"targetId": e.p.tid}, nil)
		}
		if !real {
			e.note("used a dispatched blur event")
			e.fk.clear(e.conn)
			_ = e.p.eval(`window.dispatchEvent(new FocusEvent("blur"))`, nil)
		}
		rs := e.waitN(1)
		if k := kindsStr(rs); k != "release" {
			return fmt.Errorf("after blur sent %q", k)
		}
		return nil
	}},

	{"picture blur sends release while a key is held", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		_ = e.press(letter('a'), 0)
		e.waitN(1, "kbd")
		e.fk.clear(e.conn)
		if err := e.p.click("#keys-text"); err != nil {
			return err
		}
		if k := kindsStr(e.waitN(1)); k != "release" {
			return fmt.Errorf("after blur sent %q", k)
		}
		_ = e.lift(letter('a'), 0)
		time.Sleep(150 * time.Millisecond)
		if k := kindsStr(e.of()); k != "release" {
			return fmt.Errorf("key up after blur sent %q", k)
		}
		return nil
	}},

	{"leaving the tab sends release and drop", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		_ = e.press(letter('a'), 0)
		e.waitN(1, "kbd")
		e.fk.clear(e.conn)
		if err := e.p.click(`#tabs button[data-tab="video"]`); err != nil {
			return err
		}
		if err := waitFor(2*time.Second, "socket close", func() (bool, error) { return !e.fk.isOpen(e.conn), nil }); err != nil {
			return err
		}
		k := kindsStr(e.of())
		if !strings.HasSuffix(k, "release,drop") || strings.Count(k, "drop") != 1 {
			return fmt.Errorf("sent %q", k)
		}
		if k != "release,drop" {
			e.note("sent %s", k)
		}
		if e.fk.isOwner(e.conn) {
			return errors.New("server still sees control")
		}
		return nil
	}},

	{"ready-made shortcut buttons send their keys and the release", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if got := e.str(`document.querySelectorAll(".keys-side details.sub").length + "|" +
			Array.from(document.querySelectorAll("#keys-sc-general button")).find((b) => b.textContent === "Switch window").title`); got != "6|Alt + Tab" {
			return fmt.Errorf("groups and title %q", got)
		}
		e.fk.clear(e.conn)
		if err := e.clickButton("#keys-sc-general", "Switch window"); err != nil {
			return err
		}
		rs := e.waitN(3, "kbd")
		if err := expectKbd(rs, "4[],4[0x2b],0[]"); err != nil {
			return err
		}
		if d := rs[2].At.Sub(rs[0].At); d < 70*time.Millisecond || d > 300*time.Millisecond {
			return fmt.Errorf("steps took %v", d)
		}
		// One shortcut, one id on each of its states.
		if id := num(rs[0], "id"); id < 1 || num(rs[1], "id") != id || num(rs[2], "id") != id {
			return fmt.Errorf("ids %v", msgsJSON(rs))
		}
		// macOS: Super stands for Command.
		e.fk.clear(e.conn)
		if err := e.clickButton("#keys-sc-macos", "Copy"); err != nil {
			return err
		}
		if err := expectKbd(e.waitN(3, "kbd"), "8[],8[0x06],0[]"); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		if err := e.clickButton("#keys-sc-console", "F12"); err != nil {
			return err
		}
		return expectKbd(e.waitN(4, "kbd"), "1[],5[],5[0x45],0[]")
	}},

	{"the builder sends a three key combination and clears its toggles", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		for _, b := range []string{"Control", "Alt"} {
			if err := e.clickButton("#keys-build-mods", b); err != nil {
				return err
			}
		}
		pressed := `Array.from(document.querySelectorAll("#keys-build-mods button")).map((b) => b.getAttribute("aria-pressed")).join(",")`
		if got := e.str(pressed); got != "true,true,false,false" {
			return fmt.Errorf("toggles before the key %q", got)
		}
		if len(e.of("kbd")) != 0 {
			return errors.New("a modifier toggle sent a key")
		}
		if err := e.clickButton("#keys-build-fn", "F2"); err != nil {
			return err
		}
		if err := expectKbd(e.waitN(4, "kbd"), "1[],5[],5[0x3b],0[]"); err != nil {
			return err
		}
		if got := e.str(pressed); got != "false,false,false,false" {
			return fmt.Errorf("toggles after the key %q", got)
		}
		return e.waitJS(2*time.Second, `document.getElementById("keys-msgs").lastElementChild.textContent.startsWith("Control + Alt + F2: delivered to the target's USB port")`)
	}},

	{"a guarded combination built from buttons is not sent", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		for _, b := range []string{"Control", "Alt"} {
			if err := e.clickButton("#keys-build-mods", b); err != nil {
				return err
			}
		}
		if err := e.clickButton("#keys-build-named", "Delete"); err != nil {
			return err
		}
		if err := e.clickButton("#keys-build-mods", "Alt"); err != nil {
			return err
		}
		if err := e.clickButton("#keys-build-named", "Print Screen"); err != nil {
			return err
		}
		time.Sleep(300 * time.Millisecond)
		if rs := e.of("kbd"); len(rs) != 0 {
			return fmt.Errorf("sent %s", kbdStr(rs))
		}
		got := e.str(`Array.from(document.getElementById("keys-msgs").children).slice(-2).map((l) => l.className + " " + l.textContent).join("|")`)
		if !strings.HasPrefix(got, "err Control + Alt + Delete: not delivered, refused by a guard.") || !strings.Contains(got, "Guarded actions") ||
			!strings.Contains(got, "|err Alt + Print Screen: not delivered, refused by a guard.") {
			return fmt.Errorf("messages %q", got)
		}
		if got := e.str(`Array.from(document.querySelectorAll("#keys-build-mods button")).map((b) => b.getAttribute("aria-pressed")).join(",")`); got != "false,false,false,false" {
			return fmt.Errorf("toggles %q", got)
		}
		return nil
	}},

	{"a shortcut result shows delivery and the screen in one line", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		lines := `document.getElementById("keys-msgs").childElementCount`
		last := `document.getElementById("keys-msgs").lastElementChild.textContent`
		// Delivered, and the still stub picture does not change.
		before := e.str(lines)
		if err := e.clickButton("#keys-sc-general", "Copy"); err != nil {
			return err
		}
		if err := e.waitJS(time.Second, last+` === "Control + C: delivered to the target's USB port, checking the screen"`); err != nil {
			return fmt.Errorf("%v, line %q", err, e.str(last))
		}
		if err := e.waitJS(3*time.Second, last+` === "Control + C: delivered to the target's USB port, no change on the screen within 1.5s, the target may have ignored it"`); err != nil {
			return fmt.Errorf("%v, line %q", err, e.str(last))
		}
		if got := e.str(lines); got != fmt.Sprint(mustAtoi(before)+1) {
			return fmt.Errorf("%s lines after one shortcut, %s before", got, before)
		}
		// Delivered, and the picture changes after the click.
		if err := e.clickButton("#keys-sc-general", "Paste"); err != nil {
			return err
		}
		_ = e.p.eval(`(() => { const c = document.createElement("canvas"); c.width = 64; c.height = 36;
			const x = c.getContext("2d"); x.fillStyle = "#f00"; x.fillRect(0, 0, 64, 36);
			document.getElementById("video-img").src = c.toDataURL(); })()`, nil)
		if err := e.waitJS(3*time.Second, `/^Control \+ V: delivered to the target's USB port, screen changed after [0-9]+ ms$/.test(`+last+`)`); err != nil {
			return fmt.Errorf("%v, line %q", err, e.str(last))
		}
		// Not delivered, with the reason.
		e.fk.setInputErr("NOT_READY")
		if err := e.clickButton("#keys-media", "Mute"); err != nil {
			return err
		}
		if err := e.waitJS(2*time.Second, last+` === "Mute: not delivered, target USB not set up" &&
			document.getElementById("keys-msgs").lastElementChild.className === "err"`); err != nil {
			return fmt.Errorf("%v, line %q", err, e.str(last))
		}
		e.fk.setInputErr("NO_LINK")
		if err := e.clickButton("#keys-sc-general", "Undo"); err != nil {
			return err
		}
		if err := e.waitJS(2*time.Second, last+` === "Control + Z: not delivered, board link down"`); err != nil {
			return fmt.Errorf("%v, line %q", err, e.str(last))
		}
		return nil
	}},

	{"shortcut box ctrl+shift+esc", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.p.click("#keys-shortcut-text"); err != nil {
			return err
		}
		_ = e.p.insertText("ctrl+shift+esc")
		e.fk.clear(e.conn)
		if err := e.p.click("#keys-shortcut-send"); err != nil {
			return err
		}
		want := "1[],3[],3[0x29],0[]"
		if err := expectKbd(e.waitN(4, "kbd"), want); err != nil {
			return err
		}
		if err := e.waitJS(time.Second, `document.getElementById("keys-msgs").lastElementChild.textContent.startsWith("Control + Shift + Escape: delivered to the target's USB port")`); err != nil {
			return fmt.Errorf("%v, message %q", err, e.lastMsg())
		}
		// Enter in the box sends it as well.
		if err := e.p.click("#keys-shortcut-text"); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		enter := key{Key: "Enter", Code: "Enter", VK: 13, Text: "\r"}
		_ = e.press(enter, 0)
		_ = e.lift(enter, 0)
		return expectKbd(e.waitN(4, "kbd"), want)
	}},

	{"typed paste sends text with slow", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.p.click("#keys-text"); err != nil {
			return err
		}
		const s = "Hello, world!\nsecond line"
		_ = e.p.insertText(s)
		if err := e.p.click("#keys-text-slow"); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		if err := e.p.click("#keys-text-type"); err != nil {
			return err
		}
		rs := e.waitN(1)
		if len(rs) != 1 || rs[0].T != "text" || rs[0].Msg["s"] != s || rs[0].Msg["slow"] != true {
			return fmt.Errorf("sent %v", msgsJSON(rs))
		}
		return e.waitJS(time.Second, `document.getElementById("keys-text-out").textContent === "typed 25 characters"`)
	}},

	{"media key sends consumer then 0", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		if err := e.clickButton("#keys-media", "Volume up"); err != nil {
			return err
		}
		rs := e.waitN(2)
		if len(rs) != 2 || rs[0].T != "consumer" || num(rs[0], "u") != 0xe9 || rs[1].T != "consumer" || num(rs[1], "u") != 0 {
			return fmt.Errorf("sent %v", msgsJSON(rs))
		}
		return nil
	}},

	{"guarded Send needs the exact word each time", func(e *env) error {
		if err := e.load(); err != nil {
			return err
		}
		if err := waitFor(2*time.Second, "control on the server", func() (bool, error) { return e.fk.isOwner(e.conn), nil }); err != nil {
			return err
		}
		e.fk.revoke(e.conn, "taken")
		if err := e.waitJS(time.Second, `document.getElementById("keys-control-state").textContent.startsWith("another page")`); err != nil {
			return err
		}
		var dis []bool
		_ = e.p.eval(`Array.from(document.querySelectorAll("#keys-guarded button")).map((b) => b.disabled)`, &dis)
		for i, d := range dis {
			if !d {
				return fmt.Errorf("row %d Send enabled without control", i+1)
			}
		}
		if err := e.p.click("#video-img"); err != nil {
			return err
		}
		if err := e.waitJS(2*time.Second, `document.getElementById("keys-control-state").textContent === "you have control"`); err != nil {
			return err
		}
		words := []string{"RESTART", "USBWAKE", "POWER", "SLEEP", "WAKE", "SYSRQ"}
		for i, w := range words {
			row := fmt.Sprintf(`#keys-guarded .guarded-row:nth-child(%d)`, i+1)
			btnDisabled := func() bool { return e.str(`document.querySelector(`+jsq(row+" button")+`).disabled`) == "true" }
			if !btnDisabled() {
				return fmt.Errorf("%s: Send enabled before the word", w)
			}
			if err := e.p.click(row + " input"); err != nil {
				return err
			}
			_ = e.p.insertText(strings.ToLower(w))
			if !btnDisabled() {
				return fmt.Errorf("%s: Send enabled by the word in small letters", w)
			}
			_ = e.p.eval(`(() => { const i = document.querySelector(`+jsq(row+" input")+`); i.select(); })()`, nil)
			_ = e.p.insertText(w[:len(w)-1])
			if !btnDisabled() {
				return fmt.Errorf("%s: Send enabled by a part of the word", w)
			}
			_ = e.p.insertText(w[len(w)-1:])
			arg := 0.0
			if w == "SYSRQ" {
				if !btnDisabled() {
					return errors.New("SYSRQ: Send enabled without a key")
				}
				// Picks SysRq + S (0x16) with arrow keys on the focused select.
				// Typing a letter does not work, every option starts with SysRq.
				_ = e.p.eval(`document.querySelector(`+jsq(row+" select")+`).focus()`, nil)
				down := key{Key: "ArrowDown", Code: "ArrowDown", VK: 40}
				for n := 0; n < 0x16-0x04+1; n++ {
					_ = e.press(down, 0)
					_ = e.lift(down, 0)
				}
				if v := e.str(`document.querySelector(` + jsq(row+" select") + `).value`); v != "22" {
					e.note("arrow keys on the select picked %q, set it by script", v)
					_ = e.p.eval(`(() => { const s = document.querySelector(`+jsq(row+" select")+`);
						s.value = "22"; s.dispatchEvent(new Event("change")); })()`, nil)
				}
				arg = 0x16
			}
			if btnDisabled() {
				return fmt.Errorf("%s: Send still disabled with the word", w)
			}
			e.fk.clear(e.conn)
			if err := e.p.click(row + " button"); err != nil {
				return err
			}
			rs := e.waitN(1)
			if len(rs) != 1 || rs[0].T != "guarded" || num(rs[0], "action") != float64(i+1) ||
				rs[0].Msg["word"] != w || num(rs[0], "arg") != arg {
				return fmt.Errorf("%s: sent %v", w, msgsJSON(rs))
			}
			if v := e.str(`document.querySelector(` + jsq(row+" input") + `).value`); v != "" {
				return fmt.Errorf("%s: box holds %q after Send", w, v)
			}
			if !btnDisabled() {
				return fmt.Errorf("%s: Send enabled after Send", w)
			}
			if err := e.waitJS(time.Second, `document.getElementById("keys-msgs").lastElementChild.textContent.startsWith("guarded action sent")`); err != nil {
				return fmt.Errorf("%s: %v", w, err)
			}
		}
		return nil
	}},

	{"mode switch sends mode", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		_ = e.p.eval(`document.getElementById("keys-mode").focus()`, nil)
		down := key{Key: "ArrowDown", Code: "ArrowDown", VK: 40}
		_ = e.press(down, 0)
		_ = e.lift(down, 0)
		if v := e.str(`document.getElementById("keys-mode").value`); v != "0" {
			e.note("arrow key on the select left %q, changed it by script", v)
			_ = e.p.eval(`(() => { const s = document.getElementById("keys-mode");
				s.value = "0"; s.dispatchEvent(new Event("change")); })()`, nil)
		}
		rs := e.waitN(1)
		if len(rs) != 1 || rs[0].T != "mode" || num(rs[0], "m") != 0 {
			return fmt.Errorf("sent %v", msgsJSON(rs))
		}
		return e.waitJS(time.Second, `document.getElementById("keys-focus-hint").textContent === "click the picture to lock the mouse to it"`)
	}},

	{"err shows as one line", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		before := e.str(`document.getElementById("keys-msgs").childElementCount`)
		e.fk.send(e.conn, map[string]any{"t": "err", "for": "kbd", "code": "BLOCKED", "msg": "The board refused this key."})
		if err := e.waitJS(time.Second, `document.getElementById("keys-msgs").childElementCount === `+before+` + 1`); err != nil {
			return err
		}
		var got struct {
			Text, Class string
			Lines       int
		}
		_ = e.p.eval(`(() => { const l = document.getElementById("keys-msgs").lastElementChild;
			const h = parseFloat(getComputedStyle(l).lineHeight);
			return {Text: l.textContent, Class: l.className, Lines: Math.round(l.getBoundingClientRect().height / h)}; })()`, &got)
		if got.Text != "kbd BLOCKED: The board refused this key." || got.Class != "err" || got.Lines != 1 {
			return fmt.Errorf("line %+v", got)
		}
		return nil
	}},

	{"page reconnects after the server closes the socket", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		old := e.conn
		before := e.fk.count()
		e.fk.closeConn(old)
		if err := e.waitJS(time.Second, `document.getElementById("keys-control-state").textContent === "control lost: the connection to the server closed" &&
			!document.getElementById("keys-frame-note").hidden`); err != nil {
			return err
		}
		if n := e.str(frameNoteJS); n != "not connected to the server" {
			e.note("in-frame note %q", n)
		}
		if err := waitFor(5*time.Second, "a new keys websocket", func() (bool, error) { return e.fk.count() > before, nil }); err != nil {
			return err
		}
		e.conn = e.fk.conn(e.fk.count())
		if err := waitFor(2*time.Second, "control on the new socket", func() (bool, error) { return e.fk.isOwner(e.conn), nil }); err != nil {
			return err
		}
		if err := e.waitJS(time.Second, `document.getElementById("keys-control-state").textContent === "you have control" &&
			document.getElementById("keys-frame-note").hidden`); err != nil {
			return err
		}
		if k := kindsStr(e.of()); k != "take" {
			return fmt.Errorf("new socket sent %q", k)
		}
		return nil
	}},
	{"a drag past the picture edge clamps and keeps the button", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		r, err := e.imgRect()
		if err != nil {
			return err
		}
		_ = e.p.mouse("mouseMoved", r.cx(), r.cy(), "none", 0, 0)
		time.Sleep(100 * time.Millisecond)
		e.fk.clear(e.conn)
		_ = e.p.mouse("mousePressed", r.cx(), r.cy(), "left", 1, 1)
		_ = e.p.mouse("mouseMoved", r.X-15, r.cy(), "left", 1, 0)
		time.Sleep(150 * time.Millisecond)
		_ = e.p.mouse("mouseReleased", r.X-15, r.cy(), "left", 0, 1)
		rs := e.waitN(3, "btn", "abs")
		var got []string
		for _, x := range rs {
			if x.T == "btn" {
				got = append(got, fmt.Sprintf("btn %v", num(x, "b")))
			} else {
				got = append(got, fmt.Sprintf("abs %v", num(x, "x")))
			}
		}
		// The press lands on the pressed position, the drag on the clamped
		// edge, and the button stays down until the release.
		g := strings.Join(got, ",")
		if !strings.HasPrefix(g, "abs 16384,btn 1,abs 0,") || !strings.HasSuffix(g, "btn 0") ||
			strings.Count(g, "btn 0") != 1 {
			return fmt.Errorf("got %s", g)
		}
		return nil
	}},

	{"relative mode under pointer lock sends rel", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		_ = e.p.eval(`document.getElementById("keys-mode").focus()`, nil)
		down := key{Key: "ArrowDown", Code: "ArrowDown", VK: 40}
		_ = e.press(down, 0)
		_ = e.lift(down, 0)
		if err := e.waitJS(time.Second, `document.getElementById("keys-focus-hint").textContent === "click the picture to lock the mouse to it"`); err != nil {
			return err
		}
		r, err := e.imgRect()
		if err != nil {
			return err
		}
		_ = e.p.clickAt(r.cx(), r.cy(), "left")
		if err := e.waitJS(time.Second, `document.pointerLockElement === document.querySelector("#video-box .video-frame")`); err != nil {
			return fmt.Errorf("pointer lock: %v, last message %q", err, e.lastMsg())
		}
		e.fk.clear(e.conn)
		_ = e.p.mouse("mouseMoved", r.cx()+30, r.cy()+10, "none", 0, 0)
		rs := e.waitN(1, "rel")
		if len(rs) != 1 || num(rs[0], "dx") != 30 || num(rs[0], "dy") != 10 {
			return fmt.Errorf("move gave %v", msgsJSON(rs))
		}
		e.fk.clear(e.conn)
		_ = e.p.mouse("mousePressed", r.cx()+30, r.cy()+10, "left", 1, 1)
		_ = e.p.mouse("mouseReleased", r.cx()+30, r.cy()+10, "left", 0, 1)
		_ = e.p.wheel(r.cx()+30, r.cy()+10, 0, -100)
		if k := kindsStr(e.waitN(3)); k != "btn,btn,wheel" {
			return fmt.Errorf("click and wheel gave %s", k)
		}
		if len(e.of("abs")) != 0 {
			return errors.New("abs sent in relative mode")
		}
		_ = e.p.eval(`document.exitPointerLock()`, nil)
		return e.waitJS(time.Second, `document.pointerLockElement === null &&
			document.getElementById("keys-focus-hint").textContent === "click the picture to lock the mouse to it"`)
	}},

	{"full screen button shows the picture and keeps keys on it", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.p.click("#keys-fullscreen"); err != nil {
			return err
		}
		if err := e.waitJS(time.Second, `document.fullscreenElement === document.querySelector("#video-box .video-frame") &&
			document.activeElement === document.fullscreenElement`); err != nil {
			return fmt.Errorf("%v, last message %q", err, e.lastMsg())
		}
		e.fk.clear(e.conn)
		_ = e.press(letter('a'), 0)
		_ = e.lift(letter('a'), 0)
		if err := expectKbd(e.waitN(2, "kbd"), "0[0x04],0[]"); err != nil {
			return err
		}
		// A key whose target is another element still goes to the target.
		e.fk.clear(e.conn)
		_ = e.p.eval(`(() => { const t = document.getElementById("keys-shortcut-text");
			t.dispatchEvent(new KeyboardEvent("keydown", {code: "KeyB", key: "b", bubbles: true}));
			t.dispatchEvent(new KeyboardEvent("keyup", {code: "KeyB", key: "b", bubbles: true})); })()`, nil)
		if err := expectKbd(e.waitN(2, "kbd"), "0[0x05],0[]"); err != nil {
			return fmt.Errorf("key aimed at another element: %v", err)
		}
		// The frame takes the focus back.
		_ = e.p.eval(`document.getElementById("keys-shortcut-text").focus()`, nil)
		if err := e.waitJS(time.Second, `document.activeElement === document.querySelector("#video-box .video-frame")`); err != nil {
			return fmt.Errorf("focus not taken back: %v", err)
		}
		// A link loss keeps full screen, and keys work again without a click.
		e.fk.revoke(e.conn, "link")
		if err := waitFor(1500*time.Millisecond, "control back", func() (bool, error) { return e.fk.isOwner(e.conn), nil }); err != nil {
			return err
		}
		if err := e.waitJS(time.Second, `document.getElementById("keys-control-state").textContent === "you have control" &&
			document.fullscreenElement === document.querySelector("#video-box .video-frame")`); err != nil {
			return fmt.Errorf("after link loss: %v", err)
		}
		e.fk.clear(e.conn)
		_ = e.press(letter('c'), 0)
		_ = e.lift(letter('c'), 0)
		if err := expectKbd(e.waitN(2, "kbd"), "0[0x06],0[]"); err != nil {
			return fmt.Errorf("after link loss: %v", err)
		}
		// Entering full screen takes control back after another page took it.
		_ = e.p.eval(`document.fullscreenElement && document.exitFullscreen()`, nil)
		if err := e.waitJS(time.Second, `document.fullscreenElement === null`); err != nil {
			return err
		}
		e.fk.revoke(e.conn, "taken")
		if err := e.waitJS(time.Second, `document.getElementById("keys-control-state").textContent.startsWith("another page")`); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		if err := e.p.click("#keys-fullscreen"); err != nil {
			return err
		}
		if k := kindsStr(e.waitN(1)); k != "take" {
			return fmt.Errorf("entering full screen sent %q", k)
		}
		_ = e.p.eval(`document.fullscreenElement && document.exitFullscreen()`, nil)
		return e.waitJS(time.Second, `document.fullscreenElement === null`)
	}},

	{"Stop ends a running text job and keys wait for it", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		e.fk.setHoldText(true)
		if err := e.p.click("#keys-text"); err != nil {
			return err
		}
		_ = e.p.insertText("abc")
		e.fk.clear(e.conn)
		if err := e.p.click("#keys-text-type"); err != nil {
			return err
		}
		if err := e.waitJS(time.Second, `document.getElementById("keys-control-state").textContent === "you have control, typing text"`); err != nil {
			return err
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		_ = e.press(letter('a'), 0)
		_ = e.lift(letter('a'), 0)
		_ = e.clickButton("#keys-media", "Mute")
		time.Sleep(200 * time.Millisecond)
		if k := kindsStr(e.of()); k != "" {
			return fmt.Errorf("sent %s during the text job", k)
		}
		if err := e.p.click("#keys-text-stop"); err != nil {
			return err
		}
		if k := kindsStr(e.waitN(1)); k != "release" {
			return fmt.Errorf("Stop sent %q", k)
		}
		if err := e.waitJS(time.Second, `document.getElementById("keys-text-out").textContent.startsWith("STOPPED")`); err != nil {
			return err
		}
		return e.waitJS(time.Second, `document.getElementById("keys-control-state").textContent === "you have control"`)
	}},

	{"layout and reconnect ask first, then send", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		e.mu.Lock()
		e.dialogs = nil
		e.mu.Unlock()
		_ = e.p.eval(`document.getElementById("keys-layout").focus()`, nil)
		down := key{Key: "ArrowDown", Code: "ArrowDown", VK: 40}
		_ = e.press(down, 0)
		_ = e.lift(down, 0)
		e.fk.clear(e.conn)
		if err := e.p.click("#keys-layout-apply"); err != nil {
			return err
		}
		rs := e.waitN(1)
		if len(rs) != 1 || rs[0].T != "layout" || num(rs[0], "l") != 1 {
			return fmt.Errorf("layout sent %v", msgsJSON(rs))
		}
		if err := e.waitJS(time.Second, `document.getElementById("keys-msgs").lastElementChild.textContent.startsWith("USB layout changed") &&
			document.getElementById("keys-state").textContent.includes("layout simple")`); err != nil {
			return err
		}
		e.fk.clear(e.conn)
		if err := e.p.click("#keys-reconnect"); err != nil {
			return err
		}
		if k := kindsStr(e.waitN(1)); k != "reconnect" {
			return fmt.Errorf("reconnect sent %q", k)
		}
		if err := e.waitJS(time.Second, `document.getElementById("keys-msgs").lastElementChild.textContent === "USB reconnect done"`); err != nil {
			return err
		}
		e.mu.Lock()
		n := len(e.dialogs)
		e.mu.Unlock()
		if n != 2 {
			return fmt.Errorf("%d confirm dialogs", n)
		}
		return nil
	}},
	{"another tab in front lets go of control and keeps video and socket, coming back takes control", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		if err := e.focusPicture(); err != nil {
			return err
		}
		src := e.str(`document.getElementById("video-img").getAttribute("src") || ""`)
		if src == "" {
			return fmt.Errorf("no picture address before the test")
		}
		_ = e.press(letter('a'), 0)
		e.waitN(1, "kbd")
		e.fk.clear(e.conn)
		before := e.fk.count()
		var t struct {
			TargetID string `json:"targetId"`
		}
		if err := e.b.call("", "Target.createTarget", map[string]any{"url": "about:blank"}, &t); err != nil {
			return err
		}
		_ = e.b.call("", "Target.activateTarget", map[string]any{"targetId": t.TargetID}, nil)
		err := waitFor(2*time.Second, "control given up", func() (bool, error) { return !e.fk.isOwner(e.conn), nil })
		time.Sleep(1200 * time.Millisecond) // hidden: no retake, no reconnect
		k := kindsStr(e.of())
		open, n, owner := e.fk.isOpen(e.conn), e.fk.count(), e.fk.isOwner(e.conn)
		hiddenSrc := e.str(`document.getElementById("video-img").getAttribute("src") || ""`)
		_ = e.b.call("", "Target.closeTarget", map[string]any{"targetId": t.TargetID}, nil)
		_ = e.b.call("", "Target.activateTarget", map[string]any{"targetId": e.p.tid}, nil)
		if err != nil {
			return fmt.Errorf("%v, sent %q", err, k)
		}
		if !strings.HasSuffix(k, "release,drop") || strings.Contains(k, "take") {
			return fmt.Errorf("hidden sent %q", k)
		}
		if !open || n != before || owner {
			return fmt.Errorf("hidden: socket open %v, sockets %d (was %d), owner %v", open, n, before, owner)
		}
		if hiddenSrc != src {
			return fmt.Errorf("hidden: picture address went from %q to %q", src, hiddenSrc)
		}
		if err := waitFor(2*time.Second, "control back on the same socket", func() (bool, error) { return e.fk.isOwner(e.conn), nil }); err != nil {
			return err
		}
		if err := e.waitJS(2*time.Second, `document.getElementById("keys-control-state").textContent === "you have control"`); err != nil {
			return err
		}
		if got := e.fk.count(); got != before {
			return fmt.Errorf("%d keys sockets after coming back, want %d", got, before)
		}
		if got := e.str(`document.getElementById("video-img").getAttribute("src") || ""`); got != src {
			return fmt.Errorf("picture address went from %q to %q", src, got)
		}
		return nil
	}},

	{"hidden past the grace time closes video and socket, coming back reconnects", func(e *env) error {
		if err := e.take(); err != nil {
			return err
		}
		src := e.str(`document.getElementById("video-img").getAttribute("src") || ""`)
		before := e.fk.count()
		// The grace timer is the only long timer: keep its callback so the
		// test can run it at once.
		_ = e.p.eval(`(() => { const real = window.setTimeout; window.__grace = null;
			window.setTimeout = (f, ms, ...a) => { if (ms >= 60000) { window.__grace = f; return 0; } return real(f, ms, ...a); }; })()`, nil)
		var t struct {
			TargetID string `json:"targetId"`
		}
		if err := e.b.call("", "Target.createTarget", map[string]any{"url": "about:blank"}, &t); err != nil {
			return err
		}
		_ = e.b.call("", "Target.activateTarget", map[string]any{"targetId": t.TargetID}, nil)
		err := waitFor(2*time.Second, "control given up", func() (bool, error) { return !e.fk.isOwner(e.conn), nil })
		if err == nil {
			if e.str(`typeof window.__grace`) != "function" {
				err = fmt.Errorf("no grace timer was set")
			} else {
				_ = e.p.eval(`window.__grace()`, nil)
				err = waitFor(2*time.Second, "socket close", func() (bool, error) { return !e.fk.isOpen(e.conn), nil })
			}
		}
		goneSrc := e.str(`document.getElementById("video-img").getAttribute("src") || ""`)
		_ = e.b.call("", "Target.closeTarget", map[string]any{"targetId": t.TargetID}, nil)
		_ = e.b.call("", "Target.activateTarget", map[string]any{"targetId": e.p.tid}, nil)
		if err != nil {
			return err
		}
		if goneSrc != "" {
			return fmt.Errorf("picture still loading from %q after the grace time", goneSrc)
		}
		if err := waitFor(3*time.Second, "a new keys websocket", func() (bool, error) { return e.fk.count() > before, nil }); err != nil {
			return err
		}
		e.conn = e.fk.conn(e.fk.count())
		if err := waitFor(2*time.Second, "control on the new socket", func() (bool, error) { return e.fk.isOwner(e.conn), nil }); err != nil {
			return err
		}
		got := e.str(`document.getElementById("video-img").getAttribute("src") || ""`)
		if got == "" || got == src {
			return fmt.Errorf("picture address after coming back is %q, was %q", got, src)
		}
		return e.waitJS(2*time.Second, `document.getElementById("keys-control-state").textContent === "you have control"`)
	}},
}

func jsq(s string) string { return fmt.Sprintf("%q", s) }

const frameNoteJS = `(() => { const n = document.getElementById("keys-frame-note");
	return n.hidden ? "hidden" : n.textContent; })()`

// watchFrameNote records every text the in-frame note shows in window.__fnotes.
func (e *env) watchFrameNote() error {
	return e.p.eval(`window.__fnotes = [];
		new MutationObserver(() => { const n = document.getElementById("keys-frame-note");
			if (!n.hidden) window.__fnotes.push(n.textContent); })
			.observe(document.getElementById("keys-frame-note"), {childList: true, characterData: true, subtree: true, attributes: true})`, nil)
}

// takes returns the arrival times of the take messages on the current socket.
func (e *env) takes() []time.Time {
	var out []time.Time
	for _, r := range e.of("take") {
		out = append(out, r.At)
	}
	return out
}

// statusRowsJS reads the Overview table as label|state|detail rows.
const statusRowsJS = `Array.from(document.querySelectorAll("#status tbody tr")).map((r) =>
	Array.from(r.cells).map((c) => c.textContent).join("|")).join(";")`

const defaultRows = "Video|running|stub picture;Serial console|disabled|stub;Power|placeholder|stub;" +
	"Keys and mouse|running|stub;Virtual drive|placeholder|stub"

var noteRe = regexp.MustCompile(`^live, last change \d\d:\d\d:\d\d$`)

func msgsJSON(rs []rec) string {
	var parts []string
	for _, r := range rs {
		parts = append(parts, fmt.Sprint(r.Msg))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// ---- probes, reported and not judged ----

func probes(e *env) {
	report := func(label, base string) {
		e.fk.reset()
		if err := e.loadAt(base); err != nil {
			fmt.Printf("INFO %s: page did not load: %v\n", label, err)
			return
		}
		fmt.Printf("INFO %s: isSecureContext=%s keyboard.lock=%s\n", label,
			e.str(`window.isSecureContext`),
			e.str(`typeof (navigator.keyboard && navigator.keyboard.lock)`))
	}
	report("http on 127.0.0.1", e.base)
	report("http on a host name", e.host)

	ign := e.b.call("", "Security.setIgnoreCertificateErrors", map[string]any{"ignore": true}, nil)
	if ign != nil {
		ign = e.p.call("Security.setIgnoreCertificateErrors", map[string]any{"ignore": true}, nil)
	}
	if ign != nil {
		fmt.Println("INFO https: Security.setIgnoreCertificateErrors failed:", ign)
	} else {
		report("https self signed, errors ignored", e.tls)
		e.clearConsole()
	}

	var kl string
	_ = e.p.eval(`navigator.keyboard && navigator.keyboard.lock ?
		navigator.keyboard.lock(["Tab"]).then(() => "resolved", (err) => "rejected: " + err.message) : "absent"`, &kl)
	fmt.Printf("INFO keyboard.lock() from script on the https page: %s\n", kl)
	e.clearConsole()
	_ = e.p.call("Page.navigate", map[string]any{"url": "about:blank"}, nil)
}
