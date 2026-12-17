// Command browser proves the Keys and mouse tab of the web page in headless
// chromium. It runs a stub server with a recording fake of /keys/ws, drives
// the page through the DevTools protocol with real input events and prints
// one PASS or FAIL line per case. Run it through test/browser/run.sh.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

type env struct {
	b    *browser
	p    *page
	fk   *fakeKeys
	ev   *fakeEvents
	base string
	// sideClosed leaves the side sections of the keys tab as the page set them.
	sideClosed bool
	host       string // base with a non-loopback host name, mapped to 127.0.0.1
	tls        string // https base with a non-loopback host name
	conn       *kconn
	n          int

	mu      sync.Mutex
	console []string
	notes   []string
	dialogs []string
}

func main() {
	dir := flag.String("dir", "", "scratch directory for the browser profile and logs")
	bin := flag.String("chromium", "chromium", "chromium binary")
	only := flag.String("only", "", "run only the cases whose name contains this text")
	flag.Parse()
	onlyCases = *only
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "usage: browser -dir DIR")
		os.Exit(2)
	}
	os.Exit(run(*dir, *bin))
}

func listen() (net.Listener, string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return ln, port
}

// selfSigned makes a throwaway certificate for the https stub.
func selfSigned(names ...string) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: names[0]},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		DNSNames:     names,
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

const fakeHost = "kvm.test"

// onlyCases is the -only flag.
var onlyCases string

func run(dir, bin string) int {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Println("FAIL setup:", err)
		return 1
	}
	fk := newFakeKeys()
	ev := newFakeEvents()
	h := newHandler(fk, ev)
	ln, port := listen()
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	tln, tport := listen()
	tsrv := &http.Server{Handler: h, ErrorLog: log.New(io.Discard, "", 0), TLSConfig: &tls.Config{Certificates: []tls.Certificate{selfSigned(fakeHost)}}}
	go func() { _ = tsrv.ServeTLS(tln, "", "") }()
	defer tsrv.Close()

	// Every name except the fake host fails to resolve, so the browser
	// reaches nothing beyond this machine.
	b, err := startBrowser(bin, dir,
		// The H.264 case reaches its server on 127.0.0.1.
		"--allow-loopback-in-peer-connection",
		"--host-resolver-rules=MAP "+fakeHost+" 127.0.0.1, MAP * ~NOTFOUND, EXCLUDE localhost, EXCLUDE 127.0.0.1")
	if err != nil {
		fmt.Println("FAIL start chromium:", err)
		return 1
	}
	defer b.stop()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; b.stop(); os.Exit(1) }()

	p, err := b.newPage()
	if err != nil {
		fmt.Println("FAIL open page:", err)
		return 1
	}
	e := &env{b: b, p: p, fk: fk, ev: ev,
		base: "http://127.0.0.1:" + port,
		host: "http://" + fakeHost + ":" + port,
		tls:  "https://" + fakeHost + ":" + tport,
	}
	b.on(e.onEvent)

	cases := append(cases[:len(cases):len(cases)], tcase{"H.264 over WebRTC plays in the page and MJPEG takes over on request", func(e *env) error {
		if err := rtcCase(e, h); err != errSkip {
			return err
		}
		return nil
	}})
	failed := 0
	for _, c := range cases {
		if !strings.Contains(c.name, onlyCases) {
			continue
		}
		e.mu.Lock()
		e.notes = nil
		e.mu.Unlock()
		err := runCase(e, c.fn)
		if err == nil {
			err = e.consoleErr()
		}
		if v := fk.takeViolations(); err == nil && len(v) > 0 {
			err = fmt.Errorf("contract violations: %s", strings.Join(v, "; "))
		}
		e.mu.Lock()
		notes := strings.Join(e.notes, "; ")
		e.mu.Unlock()
		if notes != "" {
			notes = " (" + notes + ")"
		}
		if err != nil {
			failed++
			fmt.Printf("FAIL %s: %v%s\n", c.name, err, notes)
		} else {
			fmt.Printf("PASS %s%s\n", c.name, notes)
		}
	}
	probes(e)
	if failed > 0 {
		fmt.Printf("%d of %d cases failed\n", failed, len(cases))
		return 1
	}
	fmt.Printf("all %d cases passed\n", len(cases))
	return 0
}

func runCase(e *env, fn func(*env) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return fn(e)
}

func (e *env) note(format string, a ...any) {
	e.mu.Lock()
	e.notes = append(e.notes, fmt.Sprintf(format, a...))
	e.mu.Unlock()
}

func (e *env) onEvent(method, sess string, params json.RawMessage) {
	if sess != e.p.sid {
		return
	}
	var line string
	switch method {
	case "Page.javascriptDialogOpening":
		var m struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(params, &m)
		e.mu.Lock()
		e.dialogs = append(e.dialogs, m.Message)
		e.mu.Unlock()
		// Answered from another goroutine, this one reads the replies.
		go func() { _ = e.p.call("Page.handleJavaScriptDialog", map[string]any{"accept": true}, nil) }()
		return
	case "Runtime.exceptionThrown":
		var m struct {
			D struct {
				Text string `json:"text"`
				Exc  struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		_ = json.Unmarshal(params, &m)
		line = "exception: " + m.D.Text + " " + m.D.Exc.Description
	case "Runtime.consoleAPICalled":
		var m struct {
			Type string `json:"type"`
			Args []struct {
				Value       any    `json:"value"`
				Description string `json:"description"`
			} `json:"args"`
		}
		_ = json.Unmarshal(params, &m)
		if m.Type != "error" && m.Type != "assert" && m.Type != "warning" {
			return
		}
		var parts []string
		for _, a := range m.Args {
			parts = append(parts, fmt.Sprint(a.Value, a.Description))
		}
		line = "console." + m.Type + ": " + strings.Join(parts, " ")
	case "Log.entryAdded":
		var m struct {
			Entry struct {
				Level, Text, URL string
			} `json:"entry"`
		}
		_ = json.Unmarshal(params, &m)
		if m.Entry.Level != "error" && m.Entry.Level != "warning" {
			return
		}
		line = "log " + m.Entry.Level + ": " + m.Entry.Text + " " + m.Entry.URL
	default:
		return
	}
	e.mu.Lock()
	e.console = append(e.console, line)
	e.mu.Unlock()
}

func (e *env) consoleErr() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.console) == 0 {
		return nil
	}
	c := e.console
	e.console = nil
	return fmt.Errorf("console: %s", strings.Join(c, " | "))
}

func (e *env) clearConsole() {
	e.mu.Lock()
	e.console = nil
	e.mu.Unlock()
}
