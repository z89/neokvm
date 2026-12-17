// Command e2e runs the keyboard and mouse path end to end with the real
// programs and no hardware: a websocket client talks to neokvmd on
// /keys/ws, neokvmd reaches keysbridge over TCP, keysbridge drives a pty,
// and the firmware simulator keys_sim sits on the other end of the pty and
// prints every USB report the simulated target collects. The cases check
// those reports against docs/keys-web.md.
//
// It is started by test/e2e/run.sh, which builds the programs into a temp
// dir and passes their paths.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"
)

var (
	flagSim     = flag.String("sim", "", "keys_sim binary")
	flagBridge  = flag.String("bridge", "", "keysbridge binary")
	flagServer  = flag.String("server", "", "neokvmd binary (empty: run only the parts without the server)")
	flagKeysctl = flag.String("keysctl", "", "keysctl binary for the sanity case (empty: skip it)")
	flagWork    = flag.String("work", "", "work dir for logs and the TLS case")
	flagOnly    = flag.String("only", "", "comma separated case numbers to run (empty: all)")
)

// ---------------------------------------------------------------- processes

// procs holds every process this harness started, so they can be stopped on
// any exit path.
var procs struct {
	sync.Mutex
	list []*exec.Cmd
}

func startProc(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL, Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	procs.Lock()
	procs.list = append(procs.list, cmd)
	procs.Unlock()
	go cmd.Wait()
	return nil
}

func killProc(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	// Kill the whole process group, in case a program started children.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

func stopAll() {
	procs.Lock()
	defer procs.Unlock()
	for _, c := range procs.list {
		killProc(c)
	}
	// Give the waits a moment so no zombie or open log is left behind.
	deadline := time.Now().Add(2 * time.Second)
	for _, c := range procs.list {
		for c.ProcessState == nil && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	procs.list = nil
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// ---------------------------------------------------------------- pty

// openPty returns the master and the slave of a new pty, the slave in raw
// mode. The caller keeps the slave open so the master never reads EIO while
// keysbridge is down.
func openPty() (master, slave *os.File, name string, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, "", err
	}
	fd := int(master.Fd())
	if err = unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		master.Close()
		return nil, nil, "", fmt.Errorf("unlock pty: %w", err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		master.Close()
		return nil, nil, "", fmt.Errorf("pty number: %w", err)
	}
	name = fmt.Sprintf("/dev/pts/%d", n)
	slave, err = os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, "", err
	}
	if err = makeRaw(int(slave.Fd())); err != nil {
		master.Close()
		slave.Close()
		return nil, nil, "", err
	}
	return master, slave, name, nil
}

func makeRaw(fd int) error {
	t, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return err
	}
	t.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	t.Oflag &^= unix.OPOST
	t.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	t.Cflag &^= unix.CSIZE | unix.PARENB
	t.Cflag |= unix.CS8
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	return unix.IoctlSetTermios(fd, unix.TCSETS, t)
}

// ---------------------------------------------------------------- reports

// Report is one USB report the simulated target collected, one line of the
// keys_sim log.
type Report struct {
	Kind    string // KBD, REL, ABS, CONSUMER, SYSTEM, or another word of the log
	Mods    int
	Keys    [6]int
	Buttons int
	X, Y    int
	DX, DY  int
	Wheel   int
	Pan     int
	Usage   int
	Bits    int
	Line    string
}

func (r Report) String() string { return r.Line }

// parseReport reads one keys_sim log line. ok is false for a line that is
// not a report.
func parseReport(line string) (Report, bool) {
	r := Report{Line: line}
	f := strings.Fields(line)
	if len(f) < 2 {
		return r, false
	}
	r.Kind = f[1]
	var ts uint64
	var err error
	switch r.Kind {
	case "KBD":
		_, err = fmt.Sscanf(line, "%d KBD mods=%x keys=%x %x %x %x %x %x", &ts, &r.Mods,
			&r.Keys[0], &r.Keys[1], &r.Keys[2], &r.Keys[3], &r.Keys[4], &r.Keys[5])
	case "REL":
		_, err = fmt.Sscanf(line, "%d REL buttons=%x dx=%d dy=%d wheel=%d pan=%d", &ts, &r.Buttons, &r.DX, &r.DY, &r.Wheel, &r.Pan)
	case "ABS":
		_, err = fmt.Sscanf(line, "%d ABS buttons=%x x=%d y=%d wheel=%d pan=%d", &ts, &r.Buttons, &r.X, &r.Y, &r.Wheel, &r.Pan)
	case "CONSUMER":
		_, err = fmt.Sscanf(line, "%d CONSUMER usage=%x", &ts, &r.Usage)
	case "SYSTEM":
		_, err = fmt.Sscanf(line, "%d SYSTEM bits=%x", &ts, &r.Bits)
	default:
		_, err = fmt.Sscanf(line, "%d", &ts)
	}
	return r, err == nil
}

func (r Report) kbdZero() bool {
	if r.Mods != 0 {
		return false
	}
	for _, k := range r.Keys {
		if k != 0 {
			return false
		}
	}
	return true
}

func (r Report) hasKey(k int) bool {
	for _, x := range r.Keys {
		if x == k {
			return true
		}
	}
	return false
}

// target collects the reports of one keys_sim.
type target struct {
	mu      sync.Mutex
	reports []Report
}

func (t *target) read(rd io.Reader, logf io.Writer) {
	sc := bufio.NewScanner(rd)
	for sc.Scan() {
		line := sc.Text()
		fmt.Fprintln(logf, line)
		if r, ok := parseReport(line); ok {
			t.mu.Lock()
			t.reports = append(t.reports, r)
			t.mu.Unlock()
		}
	}
}

func (t *target) mark() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.reports)
}

// since returns the reports from mark on, of the kinds given (all when none).
func (t *target) since(mark int, kinds ...string) []Report {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []Report
	for _, r := range t.reports[mark:] {
		if len(kinds) == 0 {
			out = append(out, r)
			continue
		}
		for _, k := range kinds {
			if r.Kind == k {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

// waitFor waits until pred holds for the reports since mark.
func (t *target) waitFor(mark int, d time.Duration, pred func([]Report) bool, kinds ...string) bool {
	end := time.Now().Add(d)
	for {
		if pred(t.since(mark, kinds...)) {
			return true
		}
		if time.Now().After(end) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitQuiet waits until no new report has arrived for quiet, up to max.
func (t *target) waitQuiet(quiet, max time.Duration) {
	end := time.Now().Add(max)
	last := t.mark()
	lastAt := time.Now()
	for time.Now().Before(end) {
		time.Sleep(20 * time.Millisecond)
		if m := t.mark(); m != last {
			last, lastAt = m, time.Now()
		} else if time.Since(lastAt) >= quiet {
			return
		}
	}
}

func describe(rs []Report) string {
	if len(rs) == 0 {
		return "none"
	}
	var b []string
	for i, r := range rs {
		if i == 8 {
			b = append(b, fmt.Sprintf("... %d more", len(rs)-8))
			break
		}
		f := strings.Fields(r.Line)
		b = append(b, strings.Join(f[1:], " "))
	}
	return strings.Join(b, " | ")
}

// ---------------------------------------------------------------- US layout

var usUnshifted = map[int]rune{0x1e: '1', 0x1f: '2', 0x20: '3', 0x21: '4', 0x22: '5', 0x23: '6', 0x24: '7', 0x25: '8', 0x26: '9', 0x27: '0',
	0x28: '\n', 0x2b: '\t', 0x2c: ' ', 0x2d: '-', 0x2e: '=', 0x2f: '[', 0x30: ']', 0x31: '\\', 0x33: ';', 0x34: '\'', 0x35: '`', 0x36: ',', 0x37: '.', 0x38: '/'}
var usShifted = map[int]rune{0x1e: '!', 0x1f: '@', 0x20: '#', 0x21: '$', 0x22: '%', 0x23: '^', 0x24: '&', 0x25: '*', 0x26: '(', 0x27: ')',
	0x2c: ' ', 0x2d: '_', 0x2e: '+', 0x2f: '{', 0x30: '}', 0x31: '|', 0x33: ':', 0x34: '"', 0x35: '~', 0x36: '<', 0x37: '>', 0x38: '?'}

func usChar(key int, shift bool) (rune, bool) {
	if key >= 0x04 && key <= 0x1d {
		c := rune('a' + key - 0x04)
		if shift {
			c -= 'a' - 'A'
		}
		return c, true
	}
	if shift {
		c, ok := usShifted[key]
		return c, ok
	}
	c, ok := usUnshifted[key]
	return c, ok
}

// decodeText turns keyboard reports into the text they type, starting from
// an all released keyboard. It also checks section 9 of the protocol: two
// neighbouring states differ by one key or one modifier bit, so Shift goes
// down as its own event. steps counts the states that broke that rule.
func decodeText(rs []Report) (text string, steps []string) {
	var prevMods int
	prev := map[int]bool{}
	var b strings.Builder
	for _, r := range rs {
		if r.Kind != "KBD" {
			continue
		}
		cur := map[int]bool{}
		for _, k := range r.Keys {
			if k != 0 {
				cur[k] = true
			}
		}
		changes := popcount(prevMods ^ r.Mods)
		var added []int
		for k := range cur {
			if !prev[k] {
				changes++
				added = append(added, k)
			}
		}
		for k := range prev {
			if !cur[k] {
				changes++
			}
		}
		if changes > 1 {
			steps = append(steps, strings.Join(strings.Fields(r.Line)[1:], " "))
		}
		for _, k := range added {
			c, ok := usChar(k, r.Mods&0x22 != 0)
			if !ok {
				c = '?'
			}
			b.WriteRune(c)
		}
		prev, prevMods = cur, r.Mods
	}
	return b.String(), steps
}

func popcount(x int) int {
	n := 0
	for ; x != 0; x &= x - 1 {
		n++
	}
	return n
}

// ---------------------------------------------------------------- chain

// chain is one keys_sim, keysbridge and (optionally) neokvmd.
type chain struct {
	name       string
	dir        string
	tgt        *target
	master     *os.File
	slave      *os.File
	ptyName    string
	sim        *exec.Cmd
	bridge     *exec.Cmd
	server     *exec.Cmd
	bridgePort int
	webPort    int
	tlsDir     string
	scheme     string // http or https
	tlsConfig  *tls.Config
	serverLog  string
	extraArgs  []string // more neokvmd flags
}

func newChain(name string, pollMS int) (*chain, error) {
	c := &chain{name: name, dir: filepath.Join(*flagWork, name), tgt: &target{}, scheme: "http"}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return nil, err
	}
	var err error
	c.master, c.slave, c.ptyName, err = openPty()
	if err != nil {
		return nil, fmt.Errorf("pty: %w", err)
	}
	simLog, err := os.Create(filepath.Join(c.dir, "sim.log"))
	if err != nil {
		return nil, err
	}
	c.sim = exec.Command(*flagSim)
	c.sim.Stdin = c.master
	c.sim.Stdout = c.master
	c.sim.Env = os.Environ()
	if pollMS > 0 {
		c.sim.Env = append(c.sim.Env, fmt.Sprintf("KEYS_SIM_POLL_MS=%d", pollMS))
	}
	pr, err := c.sim.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := startProc(c.sim); err != nil {
		return nil, fmt.Errorf("start keys_sim: %w", err)
	}
	go c.tgt.read(pr, simLog)
	if c.bridgePort, err = freePort(); err != nil {
		return nil, err
	}
	if err := c.startBridge(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *chain) bridgeAddr() string { return fmt.Sprintf("127.0.0.1:%d", c.bridgePort) }

func (c *chain) startBridge() error {
	lf, err := os.OpenFile(filepath.Join(c.dir, "bridge.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	c.bridge = exec.Command(*flagBridge, "--listen", c.bridgeAddr(), "--peer", "127.0.0.1", "--serial-dev", c.ptyName)
	c.bridge.Stdout, c.bridge.Stderr = lf, lf
	if err := startProc(c.bridge); err != nil {
		return fmt.Errorf("start keysbridge: %w", err)
	}
	// Wait until it listens. A plain TCP connect is not a session the bridge
	// would keep, it is closed at once.
	return waitTCP(c.bridgeAddr(), 5*time.Second)
}

func (c *chain) killBridge() {
	killProc(c.bridge)
	for i := 0; i < 200 && c.bridge.ProcessState == nil; i++ {
		time.Sleep(10 * time.Millisecond)
	}
}

func waitTCP(addr string, d time.Duration) error {
	end := time.Now().Add(d)
	for {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			conn.Close()
			return nil
		}
		if time.Now().After(end) {
			return fmt.Errorf("%s not listening after %s: %v", addr, d, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (c *chain) startServer(tlsDir string) error {
	var err error
	if c.webPort, err = freePort(); err != nil {
		return err
	}
	c.serverLog = filepath.Join(c.dir, "server.log")
	lf, err := os.Create(c.serverLog)
	if err != nil {
		return err
	}
	args := []string{"--listen", c.webAddr(), "--no-video", "--no-serial", "--keys-addr", c.bridgeAddr()}
	args = append(args, c.extraArgs...)
	if tlsDir != "" {
		args = append(args, "--tls-dir", tlsDir)
		c.tlsDir = tlsDir
		c.scheme = "https"
	}
	c.server = exec.Command(*flagServer, args...)
	c.server.Dir = c.dir
	c.server.Stdout, c.server.Stderr = lf, lf
	if err := startProc(c.server); err != nil {
		return fmt.Errorf("start neokvmd: %w", err)
	}
	if err := waitTCP(c.webAddr(), 10*time.Second); err != nil {
		return fmt.Errorf("neokvmd: %w (log %s)", err, c.serverLog)
	}
	return nil
}

func (c *chain) webAddr() string { return fmt.Sprintf("127.0.0.1:%d", c.webPort) }

func (c *chain) httpClient() *http.Client {
	tr := &http.Transport{TLSClientConfig: c.tlsConfig}
	return &http.Client{Transport: tr, Timeout: 5 * time.Second}
}

// ---------------------------------------------------------------- ws client

type client struct {
	conn   *websocket.Conn
	mu     sync.Mutex
	cond   *sync.Cond
	msgs   []map[string]any
	closed bool
	hbStop chan struct{}
}

func (c *chain) dial(origin string) (*client, *http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsScheme := "ws"
	if c.scheme == "https" {
		wsScheme = "wss"
	}
	if origin == "" {
		origin = c.scheme + "://" + c.webAddr()
	}
	h := http.Header{}
	h.Set("Origin", origin)
	conn, resp, err := websocket.Dial(ctx, wsScheme+"://"+c.webAddr()+"/keys/ws", &websocket.DialOptions{
		HTTPHeader: h,
		HTTPClient: c.httpClient(),
	})
	if err != nil {
		return nil, resp, err
	}
	cl := &client{conn: conn}
	cl.cond = sync.NewCond(&cl.mu)
	go cl.readLoop()
	return cl, resp, nil
}

func (cl *client) readLoop() {
	for {
		_, data, err := cl.conn.Read(context.Background())
		cl.mu.Lock()
		if err != nil {
			cl.closed = true
			cl.cond.Broadcast()
			cl.mu.Unlock()
			return
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil {
			cl.msgs = append(cl.msgs, m)
		} else {
			cl.msgs = append(cl.msgs, map[string]any{"t": "?unparsed", "raw": string(data)})
		}
		cl.cond.Broadcast()
		cl.mu.Unlock()
	}
}

func (cl *client) send(v map[string]any) error {
	b, _ := json.Marshal(v)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return cl.conn.Write(ctx, websocket.MessageText, b)
}

func (cl *client) mark() int {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	return len(cl.msgs)
}

// wait returns the first message from mark on that pred accepts.
func (cl *client) wait(mark int, d time.Duration, pred func(map[string]any) bool) (map[string]any, bool) {
	end := time.Now().Add(d)
	t := time.AfterFunc(d, func() { cl.mu.Lock(); cl.cond.Broadcast(); cl.mu.Unlock() })
	defer t.Stop()
	cl.mu.Lock()
	defer cl.mu.Unlock()
	for {
		for i := mark; i < len(cl.msgs); i++ {
			if pred(cl.msgs[i]) {
				return cl.msgs[i], true
			}
		}
		if cl.closed || time.Now().After(end) {
			return nil, false
		}
		cl.cond.Wait()
	}
}

func (cl *client) since(mark int) []map[string]any {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	return append([]map[string]any(nil), cl.msgs[mark:]...)
}

func (cl *client) last(t string) map[string]any {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	for i := len(cl.msgs) - 1; i >= 0; i-- {
		if cl.msgs[i]["t"] == t {
			return cl.msgs[i]
		}
	}
	return nil
}

func (cl *client) hbOn() {
	if cl.hbStop != nil {
		return
	}
	stop := make(chan struct{})
	cl.hbStop = stop
	go func() {
		tk := time.NewTicker(200 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				_ = cl.send(map[string]any{"t": "hb"})
			}
		}
	}()
}

func (cl *client) hbOff() {
	if cl.hbStop != nil {
		close(cl.hbStop)
		cl.hbStop = nil
	}
}

func (cl *client) close() {
	cl.hbOff()
	_ = cl.conn.Close(websocket.StatusNormalClosure, "")
	cl.mu.Lock()
	for !cl.closed {
		cl.cond.Wait()
	}
	cl.mu.Unlock()
}

func isT(t string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["t"] == t }
}

func isOK(forT string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["t"] == "ok" && m["for"] == forT }
}

func isErr(forT, code string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["t"] == "err" && m["for"] == forT && m["code"] == code }
}

// answerFor is any ok or err for a request kind.
func answerFor(forT string) func(map[string]any) bool {
	return func(m map[string]any) bool { return (m["t"] == "ok" || m["t"] == "err") && m["for"] == forT }
}

func stateWith(kv map[string]any) func(map[string]any) bool {
	return func(m map[string]any) bool {
		if m["t"] != "state" {
			return false
		}
		for k, v := range kv {
			if m[k] != v {
				return false
			}
		}
		return true
	}
}

func js(m map[string]any) string {
	if m == nil {
		return "nothing"
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func lastMsgs(cl *client, mark int) string {
	ms := cl.since(mark)
	if len(ms) > 4 {
		ms = ms[len(ms)-4:]
	}
	var s []string
	for _, m := range ms {
		s = append(s, js(m))
	}
	if len(s) == 0 {
		return "no messages"
	}
	return strings.Join(s, " ")
}

// ready connects a client and waits for a state with bridge, link and
// configured true.
func (c *chain) ready() (*client, error) {
	cl, _, err := c.dial("")
	if err != nil {
		return nil, fmt.Errorf("dial: %v", err)
	}
	if _, ok := cl.wait(0, 6*time.Second, stateWith(map[string]any{"bridge": true, "link": true, "configured": true})); !ok {
		cl.close()
		return nil, fmt.Errorf("no ready state: %s", lastMsgs(cl, 0))
	}
	return cl, nil
}

// take connects a client, takes control and starts its heartbeat.
func (c *chain) takeClient() (*client, error) {
	cl, err := c.ready()
	if err != nil {
		return nil, err
	}
	if err := takeOn(cl); err != nil {
		cl.close()
		return nil, err
	}
	return cl, nil
}

func takeOn(cl *client) error {
	m := cl.mark()
	if err := cl.send(map[string]any{"t": "take"}); err != nil {
		return err
	}
	if _, ok := cl.wait(m, 2*time.Second, stateWith(map[string]any{"control": true})); !ok {
		return fmt.Errorf("take not granted: %s", lastMsgs(cl, m))
	}
	cl.hbOn()
	return nil
}

// ---------------------------------------------------------------- cases

type result struct {
	n    string
	name string
	err  error
}

var results []result

func run(n, name string, f func() error) {
	if *flagOnly != "" {
		found := false
		for _, s := range strings.Split(*flagOnly, ",") {
			if strings.TrimSpace(s) == n {
				found = true
			}
		}
		if !found {
			return
		}
	}
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		err = f()
	}()
	results = append(results, result{n, name, err})
	if err != nil {
		fmt.Printf("FAIL %s %s: %v\n", n, name, err)
	} else {
		fmt.Printf("PASS %s %s\n", n, name)
	}
}

func skip(n, name, why string) {
	results = append(results, result{n, name, errors.New("not run: " + why)})
	fmt.Printf("FAIL %s %s: not run, %s\n", n, name, why)
}

const settle = 300 * time.Millisecond

func selfTestParser() error {
	lines := []string{
		"123 KBD mods=02 keys=0b 00 00 00 00 00",
		"124 KBD mods=02 keys=00 00 00 00 00 00",
		"125 ABS buttons=01 x=16384 y=200 wheel=-1 pan=0",
		"126 REL buttons=00 dx=-5 dy=7 wheel=2 pan=0",
		"127 CONSUMER usage=00e9",
		"128 SYSTEM bits=01",
		"129 JOIN_BUS",
	}
	var rs []Report
	for _, l := range lines {
		r, ok := parseReport(l)
		if !ok {
			return fmt.Errorf("line not parsed: %q", l)
		}
		rs = append(rs, r)
	}
	if rs[0].Mods != 2 || rs[0].Keys[0] != 0x0b || !rs[1].hasKey(0) || rs[1].hasKey(0x0b) {
		return errors.New("KBD fields wrong")
	}
	if rs[2].Buttons != 1 || rs[2].X != 16384 || rs[2].Y != 200 || rs[2].Wheel != -1 {
		return errors.New("ABS fields wrong")
	}
	if rs[3].DX != -5 || rs[3].DY != 7 || rs[3].Wheel != 2 {
		return errors.New("REL fields wrong")
	}
	if rs[4].Usage != 0xe9 || rs[5].Bits != 1 || rs[6].Kind != "JOIN_BUS" {
		return errors.New("CONSUMER, SYSTEM or bus line wrong")
	}
	if _, ok := parseReport("keys_sim: something else"); ok {
		return errors.New("a non report line parsed")
	}
	// "Hi" with Shift as its own event, then a broken state.
	seq := []string{
		"1 KBD mods=02 keys=00 00 00 00 00 00",
		"2 KBD mods=02 keys=0b 00 00 00 00 00",
		"3 KBD mods=02 keys=00 00 00 00 00 00",
		"4 KBD mods=00 keys=00 00 00 00 00 00",
		"5 KBD mods=00 keys=0c 00 00 00 00 00",
		"6 KBD mods=00 keys=00 00 00 00 00 00",
	}
	var ks []Report
	for _, l := range seq {
		r, _ := parseReport(l)
		ks = append(ks, r)
	}
	if text, steps := decodeText(ks); text != "Hi" || len(steps) != 0 {
		return fmt.Errorf("decode gave %q, steps %v", text, steps)
	}
	bad, _ := parseReport("7 KBD mods=02 keys=0b 00 00 00 00 00")
	if _, steps := decodeText([]Report{bad}); len(steps) != 1 {
		return errors.New("Shift and key in one state not flagged")
	}
	return nil
}

func keysctlSanity(c *chain) error {
	m := c.tgt.mark()
	const text = "Hi 1!"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, *flagKeysctl, "--tcp", c.bridgeAddr(), "type", text).CombinedOutput()
	if err != nil {
		return fmt.Errorf("keysctl type: %v: %s", err, strings.TrimSpace(string(out)))
	}
	var got string
	ok := c.tgt.waitFor(m, 3*time.Second, func(rs []Report) bool {
		got, _ = decodeText(rs)
		return got == text
	}, "KBD")
	if !ok {
		return fmt.Errorf("target typed %q, want %q", got, text)
	}
	_, steps := decodeText(c.tgt.since(m, "KBD"))
	if len(steps) > 0 {
		return fmt.Errorf("states with two changes: %v", steps)
	}
	return nil
}

func casesMain(a *chain) {
	tgt := a.tgt

	run("1", "connect", func() error {
		cl, _, err := a.dial("")
		if err != nil {
			return fmt.Errorf("dial: %v", err)
		}
		defer cl.close()
		first, ok := cl.wait(0, 3*time.Second, func(map[string]any) bool { return true })
		if !ok {
			return errors.New("no message after connect")
		}
		if first["t"] != "state" {
			return fmt.Errorf("first message is not state: %s", js(first))
		}
		if first["bridge"] != true || first["link"] != true || first["configured"] != true || first["control"] != false {
			return fmt.Errorf("first state %s", js(first))
		}
		return nil
	})

	run("2", "input without control", func() error {
		cl, err := a.ready()
		if err != nil {
			return err
		}
		defer cl.close()
		tgt.waitQuiet(settle, 2*time.Second)
		m, cm := tgt.mark(), cl.mark()
		cl.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{4}})
		if _, ok := cl.wait(cm, 2*time.Second, isErr("kbd", "NO_CONTROL")); !ok {
			return fmt.Errorf("no err NO_CONTROL: %s", lastMsgs(cl, cm))
		}
		time.Sleep(settle)
		if rs := tgt.since(m); len(rs) > 0 {
			return fmt.Errorf("target got %s", describe(rs))
		}
		return nil
	})

	run("3", "kbd press and release A", func() error {
		cl, err := a.takeClient()
		if err != nil {
			return err
		}
		defer cl.close()
		tgt.waitQuiet(settle, 2*time.Second)
		m, cm := tgt.mark(), cl.mark()
		cl.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{4}})
		cl.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{}})
		tgt.waitFor(m, 2*time.Second, func(rs []Report) bool { return len(rs) >= 2 }, "KBD")
		time.Sleep(settle)
		rs := tgt.since(m, "KBD")
		if len(rs) != 2 || rs[0].Mods != 0 || !rs[0].hasKey(4) || rs[0].Keys[0] != 4 || !rs[1].kbdZero() {
			return fmt.Errorf("target keyboard reports %s", describe(rs))
		}
		for _, msg := range cl.since(cm) {
			if msg["t"] == "err" {
				return fmt.Errorf("server answered %s", js(msg))
			}
		}
		return nil
	})

	run("4", "abs, press, release", func() error {
		cl, err := a.takeClient()
		if err != nil {
			return err
		}
		defer cl.close()
		if st := cl.last("state"); st == nil || st["mode"] != float64(1) {
			// The contract names no default mode, so set absolute here.
			fmt.Printf("NOTE 4: server mode is not absolute at connect, state %s\n", js(st))
			cm := cl.mark()
			cl.send(map[string]any{"t": "mode", "m": 1})
			if msg, ok := cl.wait(cm, 2*time.Second, answerFor("mode")); !ok || msg["t"] != "ok" {
				return fmt.Errorf("mode 1 answer %s", js(msg))
			}
		}
		tgt.waitQuiet(settle, 2*time.Second)
		m, cm := tgt.mark(), cl.mark()
		cl.send(map[string]any{"t": "abs", "x": 16384, "y": 16384})
		cl.send(map[string]any{"t": "btn", "b": 1})
		cl.send(map[string]any{"t": "btn", "b": 0})
		tgt.waitFor(m, 2*time.Second, func(rs []Report) bool { return len(rs) >= 3 }, "ABS")
		time.Sleep(settle)
		rs := tgt.since(m, "ABS", "REL")
		for _, r := range rs {
			if r.Kind == "ABS" && r.X == 0 && r.Y == 0 && r.Buttons != 0 {
				return fmt.Errorf("click at 0,0: %s", describe(rs))
			}
		}
		if len(rs) != 3 {
			return fmt.Errorf("want 3 mouse reports, got %s", describe(rs))
		}
		want := []int{0, 1, 0}
		for i, r := range rs {
			if r.Kind != "ABS" || r.X != 16384 || r.Y != 16384 || r.Buttons != want[i] {
				return fmt.Errorf("mouse reports %s", describe(rs))
			}
		}
		for _, msg := range cl.since(cm) {
			if msg["t"] == "err" {
				return fmt.Errorf("server answered %s", js(msg))
			}
		}
		return nil
	})

	run("5", "mode, rel, wheel", func() error {
		cl, err := a.takeClient()
		if err != nil {
			return err
		}
		defer cl.close()
		cm := cl.mark()
		cl.send(map[string]any{"t": "mode", "m": 0})
		if msg, ok := cl.wait(cm, 2*time.Second, answerFor("mode")); !ok || msg["t"] != "ok" {
			return fmt.Errorf("mode 0 answer %s", js(msg))
		}
		if _, ok := cl.wait(cm, 2*time.Second, stateWith(map[string]any{"mode": float64(0)})); !ok {
			return fmt.Errorf("no state with mode 0: %s", lastMsgs(cl, cm))
		}
		tgt.waitQuiet(settle, 2*time.Second)
		m := tgt.mark()
		cl.send(map[string]any{"t": "rel", "dx": 20, "dy": -10})
		if !tgt.waitFor(m, 2*time.Second, func(rs []Report) bool { return len(rs) > 0 }, "REL") {
			return fmt.Errorf("no REL report for rel: %s", describe(tgt.since(m)))
		}
		m2 := tgt.mark()
		cl.send(map[string]any{"t": "wheel", "v": 2, "h": 0})
		tgt.waitFor(m2, 2*time.Second, func(rs []Report) bool { return len(rs) > 0 }, "REL")
		time.Sleep(settle)
		rs := tgt.since(m, "REL", "ABS")
		if len(rs) != 2 || rs[0].Kind != "REL" || rs[0].DX != 20 || rs[0].DY != -10 || rs[0].Wheel != 0 ||
			rs[1].Kind != "REL" || rs[1].DX != 0 || rs[1].DY != 0 || rs[1].Wheel != 2 {
			return fmt.Errorf("mouse reports %s", describe(rs))
		}
		cm = cl.mark()
		cl.send(map[string]any{"t": "mode", "m": 1})
		if msg, ok := cl.wait(cm, 2*time.Second, answerFor("mode")); !ok || msg["t"] != "ok" {
			return fmt.Errorf("mode 1 answer %s", js(msg))
		}
		for _, msg := range cl.since(0) {
			if msg["t"] == "err" {
				return fmt.Errorf("server answered %s", js(msg))
			}
		}
		return nil
	})

	run("6", "Control + Alt + Delete as kbd is blocked", func() error {
		cl, err := a.takeClient()
		if err != nil {
			return err
		}
		defer cl.close()
		tgt.waitQuiet(settle, 2*time.Second)
		m, cm := tgt.mark(), cl.mark()
		cl.send(map[string]any{"t": "kbd", "mods": 0x05, "keys": []int{0x4c}})
		if _, ok := cl.wait(cm, 2*time.Second, isErr("kbd", "BLOCKED")); !ok {
			return fmt.Errorf("no err BLOCKED: %s", lastMsgs(cl, cm))
		}
		time.Sleep(settle)
		if rs := tgt.since(m); len(rs) > 0 {
			return fmt.Errorf("target got %s", describe(rs))
		}
		return nil
	})

	run("7", "guarded Control + Alt + Delete", func() error {
		cl, err := a.takeClient()
		if err != nil {
			return err
		}
		defer cl.close()
		tgt.waitQuiet(settle, 2*time.Second)
		m, cm := tgt.mark(), cl.mark()
		cl.send(map[string]any{"t": "guarded", "action": 1, "arg": 0, "word": "restart"})
		if msg, ok := cl.wait(cm, 2*time.Second, answerFor("guarded")); !ok || msg["t"] != "err" || msg["code"] != "CONFIRM" {
			return fmt.Errorf("wrong word answer %s", js(msg))
		}
		time.Sleep(settle)
		if rs := tgt.since(m); len(rs) > 0 {
			return fmt.Errorf("wrong word reached the target: %s", describe(rs))
		}
		m, cm = tgt.mark(), cl.mark()
		cl.send(map[string]any{"t": "guarded", "action": 1, "arg": 0, "word": "RESTART"})
		if msg, ok := cl.wait(cm, 2*time.Second, answerFor("guarded")); !ok || msg["t"] != "ok" {
			return fmt.Errorf("RESTART answer %s", js(msg))
		}
		pressAt := -1
		ok := tgt.waitFor(m, 2*time.Second, func(rs []Report) bool {
			pressAt = -1
			for i, r := range rs {
				if pressAt < 0 && r.Mods&0x11 != 0 && r.Mods&0x44 != 0 && r.hasKey(0x4c) {
					pressAt = i
				}
				if pressAt >= 0 && i > pressAt && r.kbdZero() {
					return true
				}
			}
			return false
		}, "KBD")
		if !ok {
			return fmt.Errorf("target keyboard reports %s", describe(tgt.since(m, "KBD")))
		}
		return nil
	})

	run("8", "text and stopped text", func() error {
		cl, err := a.takeClient()
		if err != nil {
			return err
		}
		defer cl.close()
		tgt.waitQuiet(settle, 2*time.Second)
		const text = "Hello, World 123"
		m, cm := tgt.mark(), cl.mark()
		cl.send(map[string]any{"t": "text", "s": text})
		msg, ok := cl.wait(cm, 10*time.Second, answerFor("text"))
		if !ok || msg["t"] != "ok" || msg["n"] != float64(16) {
			return fmt.Errorf("text answer %s", js(msg))
		}
		var got string
		tgt.waitFor(m, 3*time.Second, func(rs []Report) bool { got, _ = decodeText(rs); return len(got) >= len(text) }, "KBD")
		time.Sleep(settle)
		rs := tgt.since(m, "KBD")
		got, steps := decodeText(rs)
		if got != text {
			return fmt.Errorf("target typed %q", got)
		}
		if len(steps) > 0 {
			return fmt.Errorf("states with more than one change (Shift not its own event): %v", steps)
		}
		if !rs[len(rs)-1].kbdZero() {
			return fmt.Errorf("last state not all up: %s", rs[len(rs)-1])
		}
		// A long slow text, stopped by release.
		long := strings.Repeat("abcdefghij", 50)
		m, cm = tgt.mark(), cl.mark()
		cl.send(map[string]any{"t": "text", "s": long, "slow": true})
		if !tgt.waitFor(m, 3*time.Second, func(rs []Report) bool { return len(rs) >= 6 }, "KBD") {
			return fmt.Errorf("long text did not start: %s", lastMsgs(cl, cm))
		}
		cl.send(map[string]any{"t": "release"})
		msg, ok = cl.wait(cm, 3*time.Second, answerFor("text"))
		if !ok || msg["t"] != "err" || msg["code"] != "STOPPED" {
			return fmt.Errorf("stopped text answer %s", js(msg))
		}
		tgt.waitQuiet(settle, 3*time.Second)
		rs = tgt.since(m, "KBD")
		typed, _ := decodeText(rs)
		if len(typed) >= len(long) {
			return fmt.Errorf("text was not stopped, %d characters typed", len(typed))
		}
		if !rs[len(rs)-1].kbdZero() {
			return fmt.Errorf("after release the last keyboard state is %s", rs[len(rs)-1])
		}
		for _, r := range tgt.since(m, "ABS", "REL", "CONSUMER") {
			if r.Buttons != 0 || r.Usage != 0 {
				return fmt.Errorf("something held after release: %s", r)
			}
		}
		return nil
	})

	run("9", "silence rule", func() error {
		cl, err := a.takeClient()
		if err != nil {
			return err
		}
		defer cl.close()
		tgt.waitQuiet(settle, 2*time.Second)
		m := tgt.mark()
		cl.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{4}})
		cl.hbOff()
		start := time.Now()
		cm := cl.mark()
		if !tgt.waitFor(m, 1*time.Second, func(rs []Report) bool { return len(rs) > 0 && rs[0].hasKey(4) }, "KBD") {
			return fmt.Errorf("press did not arrive: %s", describe(tgt.since(m)))
		}
		msg, ok := cl.wait(cm, 2500*time.Millisecond, stateWith(map[string]any{"control": false}))
		el := time.Since(start)
		if !ok {
			return fmt.Errorf("no control false within 2.5s: %s", lastMsgs(cl, cm))
		}
		if msg["reason"] != "silent" {
			return fmt.Errorf("control ended with %s", js(msg))
		}
		if el < 900*time.Millisecond {
			return fmt.Errorf("silence fired after only %s", el)
		}
		if !tgt.waitFor(m, 1*time.Second, func(rs []Report) bool { return len(rs) >= 2 && rs[len(rs)-1].kbdZero() }, "KBD") {
			return fmt.Errorf("no release at the target: %s", describe(tgt.since(m, "KBD")))
		}
		return nil
	})

	var keep *client // the second client of case 10, used again in case 11
	run("10", "take over", func() error {
		c1, err := a.takeClient()
		if err != nil {
			return err
		}
		defer c1.close()
		tgt.waitQuiet(settle, 2*time.Second)
		m := tgt.mark()
		c1.send(map[string]any{"t": "kbd", "mods": 0x02, "keys": []int{5}})
		if !tgt.waitFor(m, 1*time.Second, func(rs []Report) bool { return len(rs) > 0 && rs[len(rs)-1].hasKey(5) }, "KBD") {
			return fmt.Errorf("hold did not arrive: %s", describe(tgt.since(m)))
		}
		c2, err := a.ready()
		if err != nil {
			return fmt.Errorf("second client: %v", err)
		}
		keep = c2
		c1m := c1.mark()
		if err := takeOn(c2); err != nil {
			return fmt.Errorf("second client: %v", err)
		}
		msg, ok := c1.wait(c1m, 2*time.Second, stateWith(map[string]any{"control": false}))
		if !ok || msg["reason"] != "taken" {
			return fmt.Errorf("first client got %s", js(msg))
		}
		if !tgt.waitFor(m, 1*time.Second, func(rs []Report) bool { return rs[len(rs)-1].kbdZero() }, "KBD") {
			return fmt.Errorf("held keys not released: %s", describe(tgt.since(m, "KBD")))
		}
		return nil
	})

	run("11", "closing the controlling websocket releases", func() error {
		cl := keep
		if cl == nil {
			var err error
			if cl, err = a.takeClient(); err != nil {
				return err
			}
		}
		tgt.waitQuiet(settle, 2*time.Second)
		m := tgt.mark()
		cl.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{6, 7}})
		if !tgt.waitFor(m, 1*time.Second, func(rs []Report) bool { return len(rs) > 0 && rs[len(rs)-1].hasKey(7) }, "KBD") {
			cl.close()
			return fmt.Errorf("hold did not arrive: %s", describe(tgt.since(m)))
		}
		cl.close()
		if !tgt.waitFor(m, 1500*time.Millisecond, func(rs []Report) bool { return rs[len(rs)-1].kbdZero() }, "KBD") {
			return fmt.Errorf("held keys not released: %s", describe(tgt.since(m, "KBD")))
		}
		return nil
	})

	run("12", "keysbridge restart", func() error {
		cl, err := a.ready()
		if err != nil {
			return err
		}
		defer cl.close()
		cm := cl.mark()
		a.killBridge()
		if _, ok := cl.wait(cm, 3*time.Second, stateWith(map[string]any{"bridge": false})); !ok {
			return fmt.Errorf("no state with bridge false: %s", lastMsgs(cl, cm))
		}
		cm = cl.mark()
		start := time.Now()
		if err := a.startBridge(); err != nil {
			return err
		}
		if _, ok := cl.wait(cm, 5*time.Second-time.Since(start), stateWith(map[string]any{"bridge": true, "link": true})); !ok {
			return fmt.Errorf("bridge and link not back within 5s: %s", lastMsgs(cl, cm))
		}
		return nil
	})

	run("13", "foreign Origin refused", func() error {
		cl, resp, err := a.dial("http://evil.example:" + fmt.Sprint(a.webPort))
		if err == nil {
			cl.close()
			return errors.New("websocket with a foreign Origin was accepted")
		}
		if resp != nil && resp.StatusCode != http.StatusForbidden {
			return fmt.Errorf("refused with HTTP %d, want 403", resp.StatusCode)
		}
		// The same host and port is accepted, so the refusal is about Origin.
		ok, _, err := a.dial("")
		if err != nil {
			return fmt.Errorf("same origin also refused: %v", err)
		}
		ok.close()
		return nil
	})
}

func caseSlow(b *chain) error {
	cl, err := b.takeClient()
	if err != nil {
		return err
	}
	defer cl.close()
	b.tgt.waitQuiet(settle, 2*time.Second)
	base := "The quick brown fox jumps over the lazy dog 0123456789 !@#$%^&*()_+-=[]{};':\",./<>?\\|`~ "
	text := strings.Repeat(base, 3)[:200]
	m, cm := b.tgt.mark(), cl.mark()
	cl.send(map[string]any{"t": "text", "s": text})
	msg, ok := cl.wait(cm, 60*time.Second, answerFor("text"))
	if !ok || msg["t"] != "ok" || msg["n"] != float64(200) {
		return fmt.Errorf("text answer %s", js(msg))
	}
	var got string
	b.tgt.waitFor(m, 10*time.Second, func(rs []Report) bool { got, _ = decodeText(rs); return len(got) >= len(text) }, "KBD")
	b.tgt.waitQuiet(settle, 3*time.Second)
	rs := b.tgt.since(m, "KBD")
	got, steps := decodeText(rs)
	if got != text {
		i := 0
		for i < len(got) && i < len(text) && got[i] == text[i] {
			i++
		}
		return fmt.Errorf("target typed %d characters, first difference at %d", len(got), i)
	}
	if len(steps) > 0 {
		return fmt.Errorf("states with more than one change: %v", steps)
	}
	if !rs[len(rs)-1].kbdZero() {
		return fmt.Errorf("last state not all up: %s", rs[len(rs)-1])
	}
	return nil
}

func caseTLS(c *chain, tlsDir string) error {
	if err := c.startServer(tlsDir); err != nil {
		return err
	}
	certPEM, err := os.ReadFile(filepath.Join(tlsDir, "cert.pem"))
	if err != nil {
		return err
	}
	st, err := os.Stat(filepath.Join(tlsDir, "key.pem"))
	if err != nil {
		return err
	}
	if st.Mode().Perm() != 0o600 {
		return fmt.Errorf("key.pem mode %o, want 600", st.Mode().Perm())
	}
	if dst, err := os.Stat(tlsDir); err != nil || dst.Mode().Perm() != 0o700 {
		return fmt.Errorf("tls dir mode %v, want 700 (%v)", dst.Mode().Perm(), err)
	}
	blk, _ := pem.Decode(certPEM)
	if blk == nil {
		return errors.New("cert.pem holds no PEM block")
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return err
	}
	// Self signed: issuer is the subject and its own key verifies the
	// signature. CheckSignatureFrom would also demand a CA certificate.
	if string(cert.RawIssuer) != string(cert.RawSubject) {
		return errors.New("certificate issuer differs from its subject")
	}
	if err := cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature); err != nil {
		return fmt.Errorf("certificate is not self signed: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	// Verifies the chain against the cert itself and that it names 127.0.0.1.
	c.tlsConfig = &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"}
	resp, err := c.httpClient().Get("https://" + c.webAddr() + "/")
	if err != nil {
		return fmt.Errorf("https GET: %v", err)
	}
	resp.Body.Close()
	if len(resp.TLS.PeerCertificates) == 0 || !resp.TLS.PeerCertificates[0].Equal(cert) {
		return errors.New("served certificate differs from cert.pem")
	}
	plain := &http.Client{Timeout: 3 * time.Second}
	if r, err := plain.Get("http://" + c.webAddr() + "/"); err == nil {
		code := r.StatusCode
		r.Body.Close()
		if code == http.StatusOK {
			return errors.New("plain HTTP answered 200 next to HTTPS")
		}
	}
	cl, err := c.ready()
	if err != nil {
		return fmt.Errorf("wss: %v", err)
	}
	defer cl.close()
	if err := takeOn(cl); err != nil {
		return fmt.Errorf("wss: %v", err)
	}
	m := c.tgt.mark()
	cl.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{4}})
	cl.send(map[string]any{"t": "kbd", "mods": 0, "keys": []int{}})
	if !c.tgt.waitFor(m, 2*time.Second, func(rs []Report) bool { return len(rs) >= 2 && rs[1].kbdZero() }, "KBD") {
		return fmt.Errorf("wss input did not reach the target: %s", describe(c.tgt.since(m, "KBD")))
	}
	fp := sha256.Sum256(cert.Raw)
	lb, _ := os.ReadFile(c.serverLog)
	low := strings.ToLower(strings.ReplaceAll(string(lb), ":", ""))
	if !strings.Contains(low, hex.EncodeToString(fp[:])) {
		fmt.Printf("NOTE 15: the server log does not show the SHA-256 fingerprint in hex (log %s)\n", c.serverLog)
	}
	return nil
}

// ---------------------------------------------------------------- main

func main() {
	flag.Parse()
	if *flagSim == "" || *flagBridge == "" || *flagWork == "" {
		fmt.Fprintln(os.Stderr, "e2e: --sim, --bridge and --work are required")
		os.Exit(2)
	}
	code := mainRun()
	stopAll()
	os.Exit(code)
}

func mainRun() int {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-sig
		fmt.Println("FAIL interrupted")
		stopAll()
		os.Exit(1)
	}()
	watchdog := time.AfterFunc(5*time.Minute, func() {
		fmt.Println("FAIL harness timeout after 5 minutes")
		stopAll()
		os.Exit(1)
	})
	defer watchdog.Stop()

	run("0a", "report parser self test", selfTestParser)

	a, err := newChain("main", 0)
	if err != nil {
		fmt.Printf("FAIL setup: %v\n", err)
		return 1
	}
	if *flagKeysctl != "" {
		run("0b", "keysctl --tcp through keysbridge and pty to keys_sim", func() error { return keysctlSanity(a) })
	}

	names := []string{"connect", "input without control", "kbd press and release A", "abs, press, release", "mode, rel, wheel",
		"Control + Alt + Delete as kbd is blocked", "guarded Control + Alt + Delete", "text and stopped text", "silence rule",
		"take over", "closing the controlling websocket releases", "keysbridge restart", "foreign Origin refused",
		"slow target, 200 characters", "HTTPS and wss",
		"status events: first message has every key", "api/status equals the first message",
		"status events: keyboard change within 500ms with resample 30s"}
	if *flagServer == "" {
		for i, n := range names {
			skip(fmt.Sprint(i+1), n, "neokvmd was not built")
		}
		return summary()
	}

	if err := a.startServer(""); err != nil {
		fmt.Printf("FAIL setup: %v\n", err)
		return 1
	}
	casesMain(a)
	// Privacy rule of section 1: the log holds no typed text.
	run("extra", "server log holds no typed text", func() error {
		lb, err := os.ReadFile(a.serverLog)
		if err != nil {
			return err
		}
		for _, s := range []string{"Hello, World", "abcdefghij"} {
			if strings.Contains(string(lb), s) {
				return fmt.Errorf("%q found in %s", s, a.serverLog)
			}
		}
		return nil
	})

	run("14", names[13], func() error {
		b, err := newChain("slow", 8)
		if err != nil {
			return err
		}
		if err := b.startServer(""); err != nil {
			return err
		}
		return caseSlow(b)
	})

	run("15", names[14], func() error {
		c, err := newChain("tls", 0)
		if err != nil {
			return err
		}
		return caseTLS(c, filepath.Join(c.dir, "tls-new"))
	})

	run("16", names[15], func() error { return caseEventsFirst(a) })
	run("17", names[16], func() error { return caseStatusEqualsFirst(a) })
	run("18", names[17], func() error {
		d, err := newChain("events", 0)
		if err != nil {
			return err
		}
		d.extraArgs = []string{"--status-resample", "30s"}
		if err := d.startServer(""); err != nil {
			return err
		}
		return caseEventsKeyboard(d)
	})
	return summary()
}

func summary() int {
	failed := 0
	for _, r := range results {
		if r.err != nil {
			failed++
		}
	}
	fmt.Printf("%d of %d cases passed\n", len(results)-failed, len(results))
	if failed > 0 {
		return 1
	}
	return 0
}

// ---------------------------------------------------------------- status events

var statusKeys = []string{"video", "serial", "keyboard", "power", "drive", "capture-port", "replug"}

type feat struct {
	State  string `json:"state"`
	Detail string `json:"detail"`
}

// sse is an open /api/events stream. Messages arrive on msgs, comments and
// the retry line are dropped after the first check.
type sse struct {
	cancel context.CancelFunc
	retry  string
	msgs   chan map[string]feat
	errc   chan error
}

func (c *chain) openEvents() (*sse, error) {
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.scheme+"://"+c.webAddr()+"/api/events", nil)
	resp, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: c.tlsConfig}}).Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Cache-Control") != "no-store" {
		resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("HTTP %d, Content-Type %q, Cache-Control %q", resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Cache-Control"))
	}
	s := &sse{cancel: cancel, msgs: make(chan map[string]feat, 64), errc: make(chan error, 1)}
	first := make(chan string, 1)
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		n := 0
		for sc.Scan() {
			l := sc.Text()
			n++
			if n == 1 {
				first <- l
			}
			if !strings.HasPrefix(l, "data: ") {
				continue
			}
			var m map[string]feat
			if err := json.Unmarshal([]byte(l[6:]), &m); err != nil {
				s.errc <- fmt.Errorf("bad data line %q: %v", l, err)
				return
			}
			s.msgs <- m
		}
		close(s.msgs)
	}()
	select {
	case s.retry = <-first:
	case <-time.After(3 * time.Second):
		cancel()
		return nil, errors.New("no first line within 3s")
	}
	return s, nil
}

func (s *sse) next(d time.Duration) (map[string]feat, error) {
	select {
	case m, ok := <-s.msgs:
		if !ok {
			return nil, errors.New("stream ended")
		}
		return m, nil
	case err := <-s.errc:
		return nil, err
	case <-time.After(d):
		return nil, fmt.Errorf("no message within %s", d)
	}
}

func (s *sse) close() { s.cancel() }

func caseEventsFirst(c *chain) error {
	s, err := c.openEvents()
	if err != nil {
		return err
	}
	defer s.close()
	if s.retry != "retry: 1000" {
		return fmt.Errorf("first line %q, want retry: 1000", s.retry)
	}
	m, err := s.next(3 * time.Second)
	if err != nil {
		return err
	}
	for _, k := range statusKeys {
		if _, ok := m[k]; !ok {
			return fmt.Errorf("first message lacks %q: %v", k, m)
		}
	}
	if len(m) != len(statusKeys) {
		return fmt.Errorf("first message has %d keys, want %d: %v", len(m), len(statusKeys), m)
	}
	if m["capture-port"].State != "unavailable" || m["replug"].State != "unavailable" || m["video"].State != "disabled" {
		return fmt.Errorf("with --no-video want video disabled, capture-port and replug unavailable: %v", m)
	}
	// Other methods get 405.
	resp, err := c.httpClient().Post(c.scheme+"://"+c.webAddr()+"/api/events", "text/plain", nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		return fmt.Errorf("POST /api/events got HTTP %d, want 405", resp.StatusCode)
	}
	return nil
}

func getStatus(c *chain) (map[string]feat, error) {
	resp, err := c.httpClient().Get(c.scheme + "://" + c.webAddr() + "/api/status")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var m map[string]feat
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

func caseStatusEqualsFirst(c *chain) error {
	var last string
	// A real change between the two reads would make them differ, so one
	// retry is allowed.
	for try := 0; try < 2; try++ {
		s, err := c.openEvents()
		if err != nil {
			return err
		}
		m, err := s.next(3 * time.Second)
		s.close()
		if err != nil {
			return err
		}
		st, err := getStatus(c)
		if err != nil {
			return err
		}
		a, _ := json.Marshal(m)
		b, _ := json.Marshal(st)
		if string(a) == string(b) {
			return nil
		}
		last = fmt.Sprintf("events %s, status %s", a, b)
	}
	return errors.New(last)
}

func caseEventsKeyboard(c *chain) error {
	// Wait until the server sees the bridge and the board.
	end := time.Now().Add(6 * time.Second)
	for {
		st, err := getStatus(c)
		if err == nil && st["keyboard"].State == "ready" {
			break
		}
		if time.Now().After(end) {
			return fmt.Errorf("keyboard not ready within 6s: %v %v", st, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	s, err := c.openEvents()
	if err != nil {
		return err
	}
	defer s.close()
	first, err := s.next(3 * time.Second)
	if err != nil {
		return err
	}
	if first["keyboard"].State != "ready" {
		return fmt.Errorf("first message keyboard %v, want ready", first["keyboard"])
	}
	start := time.Now()
	c.killBridge()
	for {
		left := 500*time.Millisecond - time.Since(start)
		if left <= 0 {
			return errors.New("no keyboard change on the stream within 500ms of the bridge going away")
		}
		m, err := s.next(left)
		if err != nil {
			return fmt.Errorf("keyboard change within 500ms: %v", err)
		}
		if f, ok := m["keyboard"]; ok {
			if f.State == "ready" {
				return fmt.Errorf("keyboard change still ready: %v", f)
			}
			return nil
		}
	}
}
