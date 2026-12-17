package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

// A minimal client for the Chrome DevTools protocol over one websocket,
// using flat sessions for page targets.

type browser struct {
	cmd *exec.Cmd
	c   *websocket.Conn

	mu      sync.Mutex
	next    int64
	pending map[int64]chan cdpReply
	subs    []func(method, session string, params json.RawMessage)
}

type cdpReply struct {
	Result json.RawMessage
	Err    error
}

// startBrowser runs headless chromium with its own profile under dir. The
// process gets its own process group so stop() can end every child.
func startBrowser(bin, dir string, extra ...string) (*browser, error) {
	profile := filepath.Join(dir, "profile")
	xdg := filepath.Join(dir, "xdg")
	for _, d := range []string{profile, xdg} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	_ = os.Remove(filepath.Join(profile, "DevToolsActivePort"))
	args := append([]string{
		"--headless=new",
		"--remote-debugging-port=0",
		"--user-data-dir=" + profile,
		"--no-first-run",
		"--no-default-browser-check",
		"--password-store=basic",
		"--use-mock-keychain",
		"--disable-background-networking",
		"--disable-component-update",
		"--disable-sync",
		"--disable-extensions",
		"--disable-default-apps",
		"--disable-domain-reliability",
		"--disable-client-side-phishing-detection",
		"--no-pings",
		"--metrics-recording-only",
		"--disable-features=Translate,MediaRouter,OptimizationHints,AutofillServerCommunication",
		"--window-size=1280,800",
	}, extra...)
	args = append(args, "about:blank")
	cmd := exec.Command(bin, args...)
	// Keep the browser away from the session's display, bus and flags file.
	var env []string
	for _, e := range os.Environ() {
		k := e[:strings.IndexByte(e, '=')+1]
		switch k {
		case "DISPLAY=", "WAYLAND_DISPLAY=", "DBUS_SESSION_BUS_ADDRESS=", "XDG_CONFIG_HOME=":
			continue
		}
		env = append(env, e)
	}
	cmd.Env = append(env, "XDG_CONFIG_HOME="+xdg)
	logf, err := os.Create(filepath.Join(dir, "chromium.log"))
	if err != nil {
		return nil, err
	}
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	b := &browser{cmd: cmd, pending: map[int64]chan cdpReply{}}

	var port, path string
	deadline := time.Now().Add(20 * time.Second)
	for {
		data, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(lines) == 2 {
				port, path = lines[0], lines[1]
				break
			}
		}
		if time.Now().After(deadline) {
			b.stop()
			return nil, errors.New("chromium did not write DevToolsActivePort, see chromium.log")
		}
		time.Sleep(50 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://127.0.0.1:"+port+path, nil)
	if err != nil {
		b.stop()
		return nil, err
	}
	c.SetReadLimit(64 << 20)
	b.c = c
	go b.readLoop()
	return b, nil
}

func (b *browser) readLoop() {
	for {
		_, data, err := b.c.Read(context.Background())
		if err != nil {
			b.mu.Lock()
			for id, ch := range b.pending {
				ch <- cdpReply{Err: err}
				delete(b.pending, id)
			}
			b.mu.Unlock()
			return
		}
		var m struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Sess   string          `json:"sessionId"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if m.ID != 0 {
			b.mu.Lock()
			ch := b.pending[m.ID]
			delete(b.pending, m.ID)
			b.mu.Unlock()
			if ch != nil {
				r := cdpReply{Result: m.Result}
				if m.Error != nil {
					r.Err = fmt.Errorf("cdp %d: %s", m.Error.Code, m.Error.Message)
				}
				ch <- r
			}
			continue
		}
		b.mu.Lock()
		subs := append([]func(string, string, json.RawMessage){}, b.subs...)
		b.mu.Unlock()
		for _, s := range subs {
			s(m.Method, m.Sess, m.Params)
		}
	}
}

func (b *browser) on(fn func(method, session string, params json.RawMessage)) {
	b.mu.Lock()
	b.subs = append(b.subs, fn)
	b.mu.Unlock()
}

func (b *browser) call(session, method string, params any, out any) error {
	b.mu.Lock()
	b.next++
	id := b.next
	ch := make(chan cdpReply, 1)
	b.pending[id] = ch
	b.mu.Unlock()
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if session != "" {
		msg["sessionId"] = session
	}
	data, _ := json.Marshal(msg)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := b.c.Write(ctx, websocket.MessageText, data); err != nil {
		return err
	}
	select {
	case r := <-ch:
		if r.Err != nil {
			return fmt.Errorf("%s: %w", method, r.Err)
		}
		if out != nil {
			return json.Unmarshal(r.Result, out)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%s: no answer", method)
	}
}

// stop ends the browser and every process in its group.
func (b *browser) stop() {
	if b.c != nil {
		_ = b.call("", "Browser.close", nil, nil)
		_ = b.c.CloseNow()
	}
	if b.cmd == nil || b.cmd.Process == nil {
		return
	}
	pgid := b.cmd.Process.Pid
	done := make(chan struct{})
	go func() { _ = b.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			<-done
		}
	}
	// Children that outlived the main process.
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}

// ---- page ----

type page struct {
	b   *browser
	sid string
	tid string
}

func (b *browser) newPage() (*page, error) {
	var t struct {
		TargetID string `json:"targetId"`
	}
	if err := b.call("", "Target.createTarget", map[string]any{"url": "about:blank"}, &t); err != nil {
		return nil, err
	}
	var a struct {
		SessionID string `json:"sessionId"`
	}
	if err := b.call("", "Target.attachToTarget", map[string]any{"targetId": t.TargetID, "flatten": true}, &a); err != nil {
		return nil, err
	}
	p := &page{b: b, sid: a.SessionID, tid: t.TargetID}
	for _, d := range []string{"Page.enable", "Runtime.enable", "Log.enable"} {
		if err := p.call(d, nil, nil); err != nil {
			return nil, err
		}
	}
	err := p.call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": 1280, "height": 800, "deviceScaleFactor": 1, "mobile": false,
	}, nil)
	return p, err
}

func (p *page) call(method string, params any, out any) error {
	return p.b.call(p.sid, method, params, out)
}

// eval runs expr in the page, awaiting a promise, and decodes the value.
func (p *page) eval(expr string, out any) error {
	var r struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		Exc *struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	err := p.call("Runtime.evaluate", map[string]any{
		"expression": expr, "returnByValue": true, "awaitPromise": true, "userGesture": false,
	}, &r)
	if err != nil {
		return err
	}
	if r.Exc != nil {
		return fmt.Errorf("eval %q: %s %s", expr, r.Exc.Text, r.Exc.Exception.Description)
	}
	if out != nil && len(r.Result.Value) > 0 {
		return json.Unmarshal(r.Result.Value, out)
	}
	return nil
}

func (p *page) mouse(typ string, x, y float64, button string, buttons, clicks int) error {
	return p.call("Input.dispatchMouseEvent", map[string]any{
		"type": typ, "x": x, "y": y, "button": button, "buttons": buttons, "clickCount": clicks,
	}, nil)
}

func (p *page) wheel(x, y, dx, dy float64) error {
	return p.call("Input.dispatchMouseEvent", map[string]any{
		"type": "mouseWheel", "x": x, "y": y, "deltaX": dx, "deltaY": dy, "button": "none", "buttons": 0,
	}, nil)
}

var buttonBits = map[string]int{"left": 1, "right": 2, "middle": 4}

func (p *page) clickAt(x, y float64, button string) error {
	if err := p.mouse("mouseMoved", x, y, "none", 0, 0); err != nil {
		return err
	}
	if err := p.mouse("mousePressed", x, y, button, buttonBits[button], 1); err != nil {
		return err
	}
	return p.mouse("mouseReleased", x, y, button, 0, 1)
}

type rect struct{ X, Y, W, H float64 }

func (r rect) cx() float64 { return r.X + r.W/2 }
func (r rect) cy() float64 { return r.Y + r.H/2 }

// rectOf scrolls the element into view and returns its box.
func (p *page) rectOf(sel string) (rect, error) {
	var r rect
	err := p.eval(fmt.Sprintf(`(() => { const e = document.querySelector(%q);
		if (!e) throw new Error("no element " + %q);
		for (let d = e.closest("details"); d; d = d.parentElement.closest("details")) d.open = true;
		e.scrollIntoView({block: "center", inline: "center"});
		const b = e.getBoundingClientRect();
		return {X: b.left, Y: b.top, W: b.width, H: b.height}; })()`, sel, sel), &r)
	return r, err
}

func (p *page) click(sel string) error {
	r, err := p.rectOf(sel)
	if err != nil {
		return err
	}
	return p.clickAt(r.cx(), r.cy(), "left")
}

// key describes one key for Input.dispatchKeyEvent.
type key struct {
	Key, Code, Text string
	VK, Loc         int
}

var keys = map[string]key{
	"Shift":   {Key: "Shift", Code: "ShiftLeft", VK: 16, Loc: 1},
	"Control": {Key: "Control", Code: "ControlLeft", VK: 17, Loc: 1},
	"Alt":     {Key: "Alt", Code: "AltLeft", VK: 18, Loc: 1},
	"Delete":  {Key: "Delete", Code: "Delete", VK: 46},
	"Escape":  {Key: "Escape", Code: "Escape", VK: 27},
}

func letter(c byte) key {
	return key{Key: string(c), Code: "Key" + strings.ToUpper(string(c)), VK: int(c - 'a' + 'A'), Text: string(c)}
}

// keyEvent sends keyDown or keyUp. mods is the CDP modifier mask (Alt 1,
// Control 2, Meta 4, Shift 8).
func (p *page) keyEvent(down bool, k key, mods int, repeat bool) error {
	typ := "keyUp"
	params := map[string]any{
		"key": k.Key, "code": k.Code, "windowsVirtualKeyCode": k.VK,
		"nativeVirtualKeyCode": k.VK, "modifiers": mods, "location": k.Loc,
	}
	if down {
		typ = "rawKeyDown"
		if k.Text != "" {
			typ = "keyDown"
			t := k.Text
			if mods&8 != 0 {
				t = strings.ToUpper(t)
				params["key"] = t
			}
			params["text"] = t
			params["unmodifiedText"] = k.Text
		}
		params["autoRepeat"] = repeat
	}
	params["type"] = typ
	return p.call("Input.dispatchKeyEvent", params, nil)
}

func (p *page) insertText(s string) error {
	return p.call("Input.insertText", map[string]any{"text": s}, nil)
}
