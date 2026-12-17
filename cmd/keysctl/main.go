// Command keysctl drives the keys board over its serial link for desk
// checks on the KVM: it speaks docs/keys-protocol.md through
// internal/keysproto, one action per run.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	kp "neokvm/internal/keysproto"
	"neokvm/internal/keysproto/fakeboard"
)

const (
	exitOK    = 0
	exitFail  = 1 // link fault, a status other than OK, a FAIL line
	exitUsage = 2 // bad arguments or a refused request, nothing was sent
)

var usageLines = []string{
	"keysctl [--port DEV] [--delay DUR] status",
	"keysctl [--port DEV] [--delay DUR] watch [--for DUR]",
	"keysctl [--port DEV] [--delay DUR] type [--map us] [--slow] [--key-delay DUR] TEXT...",
	"keysctl [--port DEV] [--delay DUR] key [--hold DUR] [--key-delay DUR] COMBO...",
	"keysctl [--port DEV] [--delay DUR] mouse-mode rel|abs",
	"keysctl [--port DEV] [--delay DUR] move DX DY",
	"keysctl [--port DEV] [--delay DUR] moveto X Y",
	"keysctl [--port DEV] [--delay DUR] click [--hold DUR] [left|right|middle|back|forward]",
	"keysctl [--port DEV] [--delay DUR] wheel V [H]",
	"keysctl [--port DEV] [--delay DUR] media [--hold DUR] NAME|0xUSAGE",
	"keysctl [--port DEV] [--delay DUR] layout full|simple",
	"keysctl [--port DEV] [--delay DUR] reconnect",
	"keysctl [--port DEV] [--delay DUR] guarded NAME [--arg KEY] --confirm",
	"keysctl [--port DEV] [--delay DUR] hold [--for DUR] [--abandon] COMBO",
	"keysctl [--port DEV] [--delay DUR] blocked-test",
}

const usageNotes = `
--port defaults to /dev/serial0. --port fake runs against an in-process model of the board.
--tcp HOST:PORT reaches the board through keysbridge instead of a local serial device, not with --port.
--delay waits before opening the port, so the person at the target can get ready.
type and key send one key event at a time, a modifier such as Shift as its own event before the key.
Input commands wait until the target has collected every event (queued 0, up to 5s) before they report success.
--key-delay is the pause before every key event, from 0 to 5s: type uses 0, or 20ms with --slow, key uses 50ms.
COMBO is key names joined by +, such as ctrl+alt+f2 or shift+a. X and Y run from 0 to 1.
guarded NAME is one of ctrl-alt-del, usb-wake, power, sleep, wake, sysrq (sysrq needs --arg).
Exit status 0 is success, 1 a link fault, a status other than OK or a FAIL, 2 bad usage or a refusal.
`

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	for _, l := range usageLines {
		fmt.Fprintln(w, "  "+l)
	}
	fmt.Fprint(w, usageNotes)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, openPort)
	stop()
	os.Exit(code)
}

type opener func(port string) (io.ReadWriteCloser, error)

// tcpPrefix marks a --tcp target in the string handed to the opener.
const tcpPrefix = "tcp:"

func openPort(port string) (io.ReadWriteCloser, error) {
	if addr, ok := strings.CutPrefix(port, tcpPrefix); ok {
		return dialBridge(addr)
	}
	if port == "fake" {
		return fakeboard.NewConn(fakeboard.New(fakeboard.Config{}), fakeboard.Faults{}), nil
	}
	return kp.OpenSerial(port)
}

// dialBridge connects to keysbridge, which joins the connection to the
// board's serial port unchanged. NoDelay keeps each frame from waiting.
func dialBridge(addr string) (io.ReadWriteCloser, error) {
	return kp.DialBridge(context.Background(), addr, 3*time.Second)
}

// checkTCP accepts HOST:PORT with a non-empty host and a port from 1 to 65535.
func checkTCP(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return usagef("bad --tcp %q: %v", addr, err)
	}
	if p, err := strconv.ParseUint(port, 10, 16); host == "" || err != nil || p == 0 {
		return usagef("bad --tcp %q: want HOST:PORT", addr)
	}
	return nil
}

// usageError is a refusal before anything is sent.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

// action is a parsed subcommand, ready to run against an open session.
type action func(ctx context.Context, s *session) error

type session struct {
	c          *kp.Client
	out        io.Writer
	changes    chan kp.State
	allowBlock bool // only blocked-test
	allowGuard bool // only guarded --confirm
	abandon    bool // leave held keys to the silence rule
}

// do sends one request, again while the board answers BUSY (section 9,
// flow control). It refuses blocked and guarded requests the subcommand was
// not allowed to build, and turns a status other than OK into an error.
func (s *session) do(ctx context.Context, req kp.Request) (kp.Reply, error) {
	if kp.IsBlocked(req) && !s.allowBlock {
		return kp.Reply{}, usagef("refused %s: blocked by guard rule G-1", req.Type)
	}
	if req.Type == kp.TypeGuarded && !s.allowGuard {
		return kp.Reply{}, usagef("refused GUARDED without --confirm")
	}
	r, err := s.c.DoWait(ctx, req)
	if err != nil {
		return r, err
	}
	if r.Status == kp.StatusBusy {
		return r, fmt.Errorf("%s: board still answered BUSY after %s (flags %s, queued %d)", req.Type, kp.DefaultBusyTimeout, r.Flags, r.Queued)
	}
	if !r.OK() {
		return r, fmt.Errorf("%s: board answered %s (flags %s)", req.Type, r.Status, r.Flags)
	}
	return r, nil
}

// drainTimeout bounds drain. Zero is the contract's 5s; tests shorten it.
var drainTimeout time.Duration

// drain waits until the target has collected every event sent so far
// (section 9, end of a sequence). Only then has the input arrived.
func (s *session) drain(ctx context.Context) error {
	r, err := s.c.Drain(ctx)
	if errors.Is(err, kp.ErrNotDrained) {
		d := drainTimeout
		if d <= 0 {
			d = kp.DefaultDrainTimeout
		}
		return fmt.Errorf("the target has not collected %d waiting events after %s (flags %s), the input may be incomplete", r.Queued, d, r.Flags)
	}
	return err
}

// holdFor waits until the target has collected the press, then holds for
// d. Without a hold there is nothing to wait for.
func (s *session) holdFor(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if err := s.drain(ctx); err != nil {
		return err
	}
	return sleepCtx(ctx, d)
}

// eventDelay returns the pause before every key event: the value given with
// --key-delay, or def when the flag was left out.
func eventDelay(name string, set, def time.Duration) (time.Duration, error) {
	if set < 0 {
		return def, nil
	}
	if set > kp.MaxKeyDelay {
		return 0, usagef("%s: --key-delay runs from 0 to %s", name, kp.MaxKeyDelay)
	}
	return set, nil
}

// sendStates sends keyboard states in order, with delay before each one.
func sendStates(ctx context.Context, s *session, states []kp.KeyState, delay time.Duration) error {
	for _, st := range states {
		if err := sleepCtx(ctx, delay); err != nil {
			return err
		}
		if _, err := s.do(ctx, st.Request()); err != nil {
			return err
		}
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, open opener) int {
	global := flag.NewFlagSet("keysctl", flag.ContinueOnError)
	global.SetOutput(stderr)
	global.Usage = func() { usage(stderr) }
	port := global.String("port", "/dev/serial0", "serial device of the keys board")
	delay := global.Duration("delay", 0, "wait before acting")
	tcpAddr := global.String("tcp", "", "reach the board through keysbridge at HOST:PORT instead of --port")
	if err := global.Parse(args); err != nil {
		return exitUsage
	}
	target := *port
	if *tcpAddr != "" {
		portSet := false
		global.Visit(func(f *flag.Flag) { portSet = portSet || f.Name == "port" })
		if portSet {
			fmt.Fprintln(stderr, "keysctl: --tcp and --port cannot be used together")
			return exitUsage
		}
		if err := checkTCP(*tcpAddr); err != nil {
			fmt.Fprintln(stderr, "keysctl:", err)
			return exitUsage
		}
		target = tcpPrefix + *tcpAddr
	} else if strings.HasPrefix(*port, tcpPrefix) {
		fmt.Fprintln(stderr, "keysctl: use --tcp HOST:PORT to reach keysbridge")
		return exitUsage
	}
	rest := global.Args()
	if len(rest) == 0 {
		usage(stderr)
		return exitUsage
	}
	act, setup, err := prepare(rest[0], rest[1:], stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(stderr, "keysctl:", err)
		}
		return exitUsage
	}

	if *delay > 0 {
		fmt.Fprintf(stderr, "starting in %s\n", *delay)
		if err := sleepCtx(ctx, *delay); err != nil {
			fmt.Fprintln(stderr, "keysctl: interrupted")
			return exitFail
		}
	}
	rw, err := open(target)
	if err != nil {
		fmt.Fprintln(stderr, "keysctl:", err)
		return exitFail
	}
	s := &session{out: stdout, changes: make(chan kp.State, 256)}
	if setup != nil {
		setup(s)
	}
	s.c = kp.New(rw, kp.Options{DrainTimeout: drainTimeout, OnChange: func(st kp.State) {
		select {
		case s.changes <- st:
		default:
		}
	}})

	linkCtx, cancel := context.WithTimeout(ctx, time.Second)
	st, err := s.c.WaitLink(linkCtx)
	cancel()
	if err != nil {
		s.c.Abandon()
		fmt.Fprintf(stderr, "keysctl: link fault: no reply to HELLO on %s: %v\n", target, err)
		fmt.Fprintln(stdout, "final", s.c.State())
		return exitFail
	}
	if v := st.Version.Protocol; v != kp.ProtocolVersion {
		fmt.Fprintf(stderr, "keysctl: warning: the board speaks protocol version %d, keysctl speaks version %d\n", v, kp.ProtocolVersion)
	}

	code := exitOK
	if err := act(ctx, s); err != nil {
		fmt.Fprintln(stderr, "keysctl:", err)
		code = exitFail
		var ue usageError
		if errors.As(err, &ue) {
			code = exitUsage
		}
	}
	if s.abandon {
		s.c.Abandon()
		fmt.Fprintln(stdout, "abandoned without release, the board's silence rule lets go within 500ms")
	} else if err := s.c.Close(); err != nil {
		fmt.Fprintln(stderr, "keysctl: release on close:", err)
		code = max(code, exitFail)
	}
	final := s.c.State()
	fmt.Fprintln(stdout, "final", final)
	if !final.Link && code == exitOK {
		code = exitFail
	}
	return code
}

// splitArgs separates flags from positional arguments so flags may follow
// them (guarded NAME --confirm). Negative numbers stay positional.
func splitArgs(fs *flag.FlagSet, args []string) (flags, pos []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return flags, append(pos, args[i+1:]...)
		}
		if len(a) < 2 || a[0] != '-' {
			pos = append(pos, a)
			continue
		}
		if _, err := strconv.ParseFloat(a, 64); err == nil {
			pos = append(pos, a)
			continue
		}
		flags = append(flags, a)
		name := strings.TrimLeft(a, "-")
		if strings.Contains(name, "=") {
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			continue
		}
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return flags, pos
}

// prepare parses a subcommand without touching the board.
func prepare(name string, args []string, stderr io.Writer) (action, func(*session), error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { usage(stderr) }
	hold := fs.Duration("hold", 0, "how long to hold before releasing")
	forD := fs.Duration("for", 0, "how long")
	slow := fs.Bool("slow", false, "type with 20ms before every key event")
	keyDelay := fs.Duration("key-delay", -1, "pause before every key event, 0 to 5s")
	mapName := fs.String("map", "us", "keyboard layout of the target for type")
	abandon := fs.Bool("abandon", false, "exit without releasing")
	confirm := fs.Bool("confirm", false, "the person confirmed the guarded action")
	argKey := fs.String("arg", "", "key for sysrq")
	flags, pos := splitArgs(fs, args)
	if err := fs.Parse(flags); err != nil {
		return nil, nil, err
	}
	nargs := func(lo, hi int) error {
		if len(pos) < lo || len(pos) > hi {
			return usagef("%s: wrong number of arguments", name)
		}
		return nil
	}

	switch name {
	case "status":
		if err := nargs(0, 0); err != nil {
			return nil, nil, err
		}
		return func(ctx context.Context, s *session) error {
			_, err := s.do(ctx, kp.Ping())
			return err
		}, nil, nil

	case "watch":
		if err := nargs(0, 0); err != nil {
			return nil, nil, err
		}
		return func(ctx context.Context, s *session) error { return watch(ctx, s, *forD) }, nil, nil

	case "type":
		if len(pos) == 0 {
			return nil, nil, usagef("type: no text")
		}
		m, ok := textMaps[*mapName]
		if !ok {
			return nil, nil, usagef("type: no key map %q", *mapName)
		}
		text := strings.Join(pos, " ")
		strokes, bad := kp.TextStrokes(m, text)
		if bad >= 0 {
			return nil, nil, usagef("type: %q has no key in the %s map", []rune(text)[bad], *mapName)
		}
		states := kp.TextStates(strokes)
		if why := kp.BlockedState(states); why != "" {
			return nil, nil, usagef("type: refused, %s is blocked by guard rule G-1", why)
		}
		def := time.Duration(kp.TypeDelayFast)
		if *slow {
			def = kp.TypeDelaySlow
		}
		d, err := eventDelay(name, *keyDelay, def)
		if err != nil {
			return nil, nil, err
		}
		return func(ctx context.Context, s *session) error {
			if err := sendStates(ctx, s, states, d); err != nil {
				return err
			}
			if err := s.drain(ctx); err != nil {
				return err
			}
			fmt.Fprintf(s.out, "typed %d characters\n", len(strokes))
			return nil
		}, nil, nil

	case "key":
		if len(pos) == 0 {
			return nil, nil, usagef("key: no combination")
		}
		var combos []combo
		for _, p := range pos {
			c, err := parseCombo(p)
			if err != nil {
				return nil, nil, usageError{err.Error()}
			}
			if st, _ := c.states(); kp.BlockedState(st) != "" {
				return nil, nil, usagef("%s: refused, %s is blocked by guard rule G-1 (use the guarded subcommand)", p, kp.BlockedState(st))
			}
			combos = append(combos, c)
		}
		d, err := eventDelay(name, *keyDelay, kp.ShortcutDelay)
		if err != nil {
			return nil, nil, err
		}
		return func(ctx context.Context, s *session) error {
			for _, c := range combos {
				st, pressed := c.states()
				if err := sendStates(ctx, s, st[:pressed], d); err != nil {
					return err
				}
				if err := s.holdFor(ctx, *hold); err != nil {
					return err
				}
				if err := sendStates(ctx, s, st[pressed:], d); err != nil {
					return err
				}
				if err := s.drain(ctx); err != nil {
					return err
				}
				fmt.Fprintf(s.out, "pressed %s\n", c.text)
			}
			return nil
		}, nil, nil

	case "mouse-mode":
		if err := nargs(1, 1); err != nil {
			return nil, nil, err
		}
		var m kp.Mode
		switch pos[0] {
		case "rel", "relative":
			m = kp.ModeRelative
		case "abs", "absolute":
			m = kp.ModeAbsolute
		default:
			return nil, nil, usagef("mouse-mode: rel or abs, not %q", pos[0])
		}
		return func(ctx context.Context, s *session) error {
			if _, err := s.do(ctx, kp.MouseMode(m)); err != nil {
				return err
			}
			return s.drain(ctx)
		}, nil, nil

	case "move":
		if err := nargs(2, 2); err != nil {
			return nil, nil, err
		}
		dx, err1 := strconv.Atoi(pos[0])
		dy, err2 := strconv.Atoi(pos[1])
		if err1 != nil || err2 != nil {
			return nil, nil, usagef("move: DX and DY are whole numbers")
		}
		return func(ctx context.Context, s *session) error {
			for dx != 0 || dy != 0 {
				sx := max(math.MinInt16, min(math.MaxInt16, dx))
				sy := max(math.MinInt16, min(math.MaxInt16, dy))
				if _, err := s.do(ctx, kp.MouseRel(int16(sx), int16(sy))); err != nil {
					return err
				}
				dx -= sx
				dy -= sy
			}
			return s.drain(ctx)
		}, nil, nil

	case "moveto":
		if err := nargs(2, 2); err != nil {
			return nil, nil, err
		}
		x, err1 := strconv.ParseFloat(pos[0], 64)
		y, err2 := strconv.ParseFloat(pos[1], 64)
		if err1 != nil || err2 != nil || x < 0 || x > 1 || y < 0 || y > 1 {
			return nil, nil, usagef("moveto: X and Y run from 0 to 1")
		}
		ax, ay := uint16(math.Round(x*kp.AbsMax)), uint16(math.Round(y*kp.AbsMax))
		return func(ctx context.Context, s *session) error {
			// HELLO at the start of every run sets relative mode.
			if _, err := s.do(ctx, kp.MouseMode(kp.ModeAbsolute)); err != nil {
				return err
			}
			if _, err := s.do(ctx, kp.MouseAbs(ax, ay)); err != nil {
				return err
			}
			return s.drain(ctx)
		}, nil, nil

	case "click":
		if err := nargs(0, 1); err != nil {
			return nil, nil, err
		}
		b := kp.ButtonLeft
		if len(pos) == 1 {
			v, ok := buttonNames[pos[0]]
			if !ok {
				return nil, nil, usagef("click: unknown button %q", pos[0])
			}
			b = v
		}
		return func(ctx context.Context, s *session) error {
			if _, err := s.do(ctx, kp.MouseButtons(b)); err != nil {
				return err
			}
			if err := s.holdFor(ctx, *hold); err != nil {
				return err
			}
			if _, err := s.do(ctx, kp.MouseButtons(0)); err != nil {
				return err
			}
			return s.drain(ctx)
		}, nil, nil

	case "wheel":
		if err := nargs(1, 2); err != nil {
			return nil, nil, err
		}
		vals := []int8{0, 0}
		for i, p := range pos {
			v, err := strconv.Atoi(p)
			if err != nil || v < math.MinInt8 || v > math.MaxInt8 {
				return nil, nil, usagef("wheel: steps run from -128 to 127")
			}
			vals[i] = int8(v)
		}
		return func(ctx context.Context, s *session) error {
			if _, err := s.do(ctx, kp.Wheel(vals[0], vals[1])); err != nil {
				return err
			}
			return s.drain(ctx)
		}, nil, nil

	case "media":
		if err := nargs(1, 1); err != nil {
			return nil, nil, err
		}
		u, err := mediaUsage(pos[0])
		if err != nil {
			return nil, nil, usageError{"media: " + err.Error()}
		}
		return func(ctx context.Context, s *session) error {
			if _, err := s.do(ctx, kp.Consumer(u)); err != nil {
				return err
			}
			if err := s.holdFor(ctx, *hold); err != nil {
				return err
			}
			if _, err := s.do(ctx, kp.Consumer(0)); err != nil {
				return err
			}
			return s.drain(ctx)
		}, nil, nil

	case "layout":
		if err := nargs(1, 1); err != nil {
			return nil, nil, err
		}
		var l kp.Layout
		switch pos[0] {
		case "full":
			l = kp.LayoutFull
		case "simple":
			l = kp.LayoutSimple
		default:
			return nil, nil, usagef("layout: full or simple, not %q", pos[0])
		}
		return func(ctx context.Context, s *session) error {
			_, err := s.do(ctx, kp.USBLayout(l))
			return err
		}, nil, nil

	case "reconnect":
		if err := nargs(0, 0); err != nil {
			return nil, nil, err
		}
		return func(ctx context.Context, s *session) error {
			_, err := s.do(ctx, kp.USBReconnect())
			return err
		}, nil, nil

	case "guarded":
		if err := nargs(1, 1); err != nil {
			return nil, nil, err
		}
		a, ok := guardedNames[pos[0]]
		if !ok {
			return nil, nil, usagef("guarded: unknown action %q", pos[0])
		}
		var arg byte
		if a == kp.ActionSysRq {
			u, err := keyUsage(strings.ToLower(*argKey))
			if err != nil || u < 0x04 || u > 0x27 {
				return nil, nil, usagef("guarded sysrq: --arg must be a letter or a digit key")
			}
			arg = u
		} else if *argKey != "" {
			return nil, nil, usagef("guarded %s takes no --arg", pos[0])
		}
		if !*confirm {
			return nil, nil, usagef("guarded %s: refused without --confirm", pos[0])
		}
		return func(ctx context.Context, s *session) error {
				if _, err := s.do(ctx, kp.Guarded(a, arg)); err != nil {
					return err
				}
				fmt.Fprintf(s.out, "guarded %s started\n", a)
				if err := waitNotBusy(ctx, s); err != nil {
					return err
				}
				return s.drain(ctx)
			}, func(s *session) {
				s.allowGuard = true
			}, nil

	case "hold":
		if err := nargs(1, 1); err != nil {
			return nil, nil, err
		}
		c, err := parseCombo(pos[0])
		if err != nil {
			return nil, nil, usageError{err.Error()}
		}
		d := *forD
		if d <= 0 {
			d = 2 * time.Second
		}
		ab := *abandon
		return func(ctx context.Context, s *session) error {
			if _, err := s.do(ctx, c.request()); err != nil {
				return err
			}
			// --abandon stops traffic on purpose, so it never drains.
			if !ab {
				if err := s.drain(ctx); err != nil {
					return err
				}
			}
			fmt.Fprintf(s.out, "holding %s for %s\n", c.text, d)
			if err := sleepCtx(ctx, d); err != nil {
				fmt.Fprintln(s.out, "interrupted")
			}
			if ab {
				s.abandon = true
				return nil
			}
			if _, err := s.do(context.Background(), kp.KeyboardRelease()); err != nil {
				return err
			}
			return s.drain(context.Background())
		}, nil, nil

	case "blocked-test":
		if err := nargs(0, 0); err != nil {
			return nil, nil, err
		}
		return blockedTest, func(s *session) { s.allowBlock = true }, nil

	case "help", "-h", "--help":
		usage(stderr)
		return nil, nil, flag.ErrHelp
	}
	return nil, nil, usagef("unknown subcommand %q", name)
}

// waitNotBusy polls until the guarded action has ended (100ms on the
// board), so the release-all on exit is not answered BUSY.
func waitNotBusy(ctx context.Context, s *session) error {
	deadline := time.Now().Add(2 * time.Second)
	for {
		r, err := s.do(ctx, kp.Ping())
		if err != nil {
			return err
		}
		if !r.Flags.Busy() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("guarded action still BUSY after 2s")
		}
		if err := sleepCtx(ctx, 20*time.Millisecond); err != nil {
			return err
		}
	}
}

func watch(ctx context.Context, s *session, d time.Duration) error {
	if d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	show := func(st kp.State) {
		fmt.Fprintf(s.out, "%s %s\n", time.Now().Format("15:04:05.000"), st)
	}
	last := s.c.State()
	show(last)
	for {
		select {
		case <-ctx.Done():
			if st := s.c.State(); st.Faults > 0 {
				return fmt.Errorf("%d link faults while watching", st.Faults)
			}
			return nil
		case st := <-s.changes:
			// sof_age moving between 0 and 1 is a running target, not news.
			sofNews := st.SOFAge() != last.SOFAge() && (st.SOFAge() > 1 || last.SOFAge() > 1)
			if st.Link != last.Link || st.Faults != last.Faults || st.Flags() != last.Flags() ||
				st.LEDs() != last.LEDs() || sofNews || st.Valid != last.Valid {
				show(st)
				last = st
			}
		}
	}
}

// blockedTest sends every blocked case of section 4. A case passes only
// when the board answers BLOCKED.
func blockedTest(ctx context.Context, s *session) error {
	fails := 0
	for _, bc := range kp.BlockedCases() {
		r, err := s.c.Do(ctx, bc.Request)
		switch {
		case err != nil:
			fails++
			fmt.Fprintf(s.out, "FAIL %s: %v\n", bc.Name, err)
		case r.Status != kp.StatusBlocked:
			fails++
			fmt.Fprintf(s.out, "FAIL %s: board answered %s\n", bc.Name, r.Status)
		default:
			fmt.Fprintf(s.out, "PASS %s\n", bc.Name)
		}
	}
	var relErr error
	for _, req := range []kp.Request{kp.KeyboardRelease(), kp.MouseButtons(0), kp.Consumer(0)} {
		if _, err := s.do(ctx, req); err != nil && relErr == nil {
			relErr = fmt.Errorf("release-all: %w", err)
		}
	}
	if relErr == nil {
		fmt.Fprintln(s.out, "release-all OK")
	}
	if fails > 0 {
		return fmt.Errorf("blocked-test: %d of %d cases FAIL", fails, len(kp.BlockedCases()))
	}
	return relErr
}
