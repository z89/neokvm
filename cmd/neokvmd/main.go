// Command neokvmd serves a small KVM web page: capture card video through a
// ustreamer child, a serial console over a websocket, and keyboard and
// mouse input through keysbridge to the keys board.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"neokvm/internal/auth"
	"neokvm/internal/keysweb"
	"neokvm/internal/rtcvideo"
	"neokvm/internal/serialhub"
	"neokvm/internal/statusbus"
	"neokvm/internal/tlscert"
	"neokvm/internal/video"
	"neokvm/web"
)

type config struct {
	listen        string
	allowAny      bool
	serialDev     string
	serialBaud    int
	noSerial      bool
	serialHold    bool
	startMarks    regexList
	endMarks      regexList
	serialLog     string
	videoDev      string
	ustreamer     string
	ustreamerPort int
	noVideo       bool
	h264          string
	h264Kbps      int
	h264Args      string
	ffmpeg        string
	webrtcUDP     int
	keysAddr      string
	tlsDir        string
	tlsNames      stringList
	passwordFile  string
	resample      time.Duration
}

func parseFlags(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("neokvmd", flag.ContinueOnError)
	fs.StringVar(&c.listen, "listen", "127.0.0.1:8080", "address to listen on")
	fs.BoolVar(&c.allowAny, "allow-any-interface", false, "allow a wildcard listen address such as 0.0.0.0 or ::")
	fs.StringVar(&c.serialDev, "serial-dev", "/dev/ttyUSB0", "serial device for the console")
	fs.IntVar(&c.serialBaud, "serial-baud", 115200, "serial baud rate")
	fs.BoolVar(&c.noSerial, "no-serial", false, "disable the serial console")
	fs.BoolVar(&c.serialHold, "serial-hold", false, "keep the serial port open while the server runs, so output is recorded with no console tab open")
	fs.StringVar(&c.serialLog, "serial-log-dir", "", "directory that keeps the serial output, one file per run of the target, no size limit (empty: off)")
	fs.Var(&c.startMarks, "serial-start-mark", "optional regular expression for a line that begins a run of the target (repeatable)")
	fs.Var(&c.endMarks, "serial-end-mark", "optional regular expression for a line the target prints when it switches off (repeatable)")
	fs.StringVar(&c.videoDev, "video-dev", "/dev/video0", "capture device passed to ustreamer")
	fs.StringVar(&c.ustreamer, "ustreamer", "ustreamer", "ustreamer binary")
	fs.IntVar(&c.ustreamerPort, "ustreamer-port", 8081, "local port for the ustreamer child")
	fs.BoolVar(&c.noVideo, "no-video", false, "disable video")
	fs.StringVar(&c.h264, "h264", "off", "H.264 over WebRTC encoder: off, x264, vaapi or vaapi-swdec")
	fs.IntVar(&c.h264Kbps, "h264-kbps", 8000, "H.264 bit rate in kbit/s")
	fs.StringVar(&c.h264Args, "h264-args", "", "complete ffmpeg argument list that replaces the built-in one, split on spaces, with {src} {out} {kbps} {fps} (empty: built-in)")
	fs.StringVar(&c.ffmpeg, "ffmpeg", "ffmpeg", "ffmpeg binary for H.264")
	fs.IntVar(&c.webrtcUDP, "webrtc-udp", 0, "UDP port for WebRTC on the --listen address (0: the --listen port)")
	fs.StringVar(&c.keysAddr, "keys-addr", "", "keysbridge address HOST:PORT for keyboard and mouse input (empty: off)")
	fs.StringVar(&c.tlsDir, "tls-dir", "", "answer HTTPS only, with DIR/cert.pem and DIR/key.pem, made self-signed when both are missing (empty: plain HTTP)")
	fs.Var(&c.tlsNames, "tls-name", "extra host name or address for a certificate made in --tls-dir (repeatable)")
	fs.StringVar(&c.passwordFile, "password-file", "", "file that holds the shared login password, mode 600, at least 8 bytes (empty: no login)")
	fs.DurationVar(&c.resample, "status-resample", time.Second, "time between status resamples of every feature, for sources with no event (0: off)")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if fs.NArg() > 0 {
		return c, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if !c.noSerial && !serialhub.ValidBaud(c.serialBaud) {
		return c, fmt.Errorf("unsupported --serial-baud %d", c.serialBaud)
	}
	if c.resample < 0 {
		return c, fmt.Errorf("bad --status-resample %s", c.resample)
	}
	if c.ustreamerPort < 1 || c.ustreamerPort > 65535 {
		return c, fmt.Errorf("bad --ustreamer-port %d", c.ustreamerPort)
	}
	if c.h264 != "off" && !slices.Contains(rtcvideo.Modes, c.h264) {
		return c, fmt.Errorf("bad --h264 %q, want off, %s", c.h264, strings.Join(rtcvideo.Modes, ", "))
	}
	if c.h264Kbps < 100 || c.h264Kbps > 200000 {
		return c, fmt.Errorf("bad --h264-kbps %d, want 100 to 200000", c.h264Kbps)
	}
	if c.h264Args != "" && c.h264 == "off" {
		return c, fmt.Errorf("--h264-args needs --h264")
	}
	if c.webrtcUDP < 0 || c.webrtcUDP > 65535 {
		return c, fmt.Errorf("bad --webrtc-udp %d", c.webrtcUDP)
	}
	if c.keysAddr != "" {
		if err := checkHostPort(c.keysAddr); err != nil {
			return c, fmt.Errorf("bad --keys-addr %q: %w", c.keysAddr, err)
		}
	}
	if len(c.tlsNames) > 0 && c.tlsDir == "" {
		return c, fmt.Errorf("--tls-name needs --tls-dir")
	}
	if err := checkListen(c.listen, c.allowAny); err != nil {
		return c, err
	}
	if c.tlsDir != "" && len(c.tlsNames) == 0 && unspecifiedHost(c.listen) {
		return c, fmt.Errorf("--listen %q names no address, so a certificate made from it would match nothing; give --tls-name NAME with the name or address browsers use", c.listen)
	}
	return c, nil
}

// unspecifiedHost reports whether the host of addr is empty, 0.0.0.0 or ::.
func unspecifiedHost(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

// checkListen refuses wildcard addresses unless allowAny is set.
func checkListen(addr string, allowAny bool) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("bad --listen %q: %w", addr, err)
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil && port != "" {
		return fmt.Errorf("bad --listen port %q", port)
	}
	if unspecifiedHost(addr) && !allowAny {
		return fmt.Errorf("--listen %q listens on every interface; use a specific address or add --allow-any-interface", addr)
	}
	return nil
}

// checkHostPort accepts HOST:PORT with a non-empty host and a port from 1
// to 65535.
func checkHostPort(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if p, err := strconv.ParseUint(port, 10, 16); host == "" || err != nil || p == 0 {
		return fmt.Errorf("want HOST:PORT")
	}
	return nil
}

// certNames are the names a new certificate carries: the host of --listen
// and every --tls-name.
func certNames(c config) []string {
	host, _, _ := net.SplitHostPort(c.listen)
	return append([]string{host}, c.tlsNames...)
}

// registerKeys serves /keys/ws from hub, or answers 404 when keys are off.
func registerKeys(mux *http.ServeMux, hub *keysweb.Hub) {
	if hub == nil {
		mux.HandleFunc("/keys/ws", http.NotFound)
		return
	}
	mux.Handle("/keys/ws", hub)
}

// keysFeature is the keyboard entry of /api/status.
func keysFeature(hub *keysweb.Hub) feature {
	if hub == nil {
		return feat("off", "started without --keys-addr")
	}
	s, d := hub.Status()
	return feat(s, d)
}

type feature = statusbus.Feature

func feat(state, detail string) feature { return feature{State: state, Detail: detail} }

func main() {
	log.SetFlags(log.LstdFlags)
	cfg, err := parseFlags(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, "neokvmd:", err)
		os.Exit(2)
	}

	password, err := readPassword(cfg, log.Printf)
	if err != nil {
		fmt.Fprintln(os.Stderr, "neokvmd: --password-file:", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var srvTLS *tls.Config
	if cfg.tlsDir != "" {
		srvTLS, err = loadTLS(cfg, log.Printf)
		if err != nil {
			fmt.Fprintln(os.Stderr, "neokvmd: --tls-dir:", err)
			os.Exit(1)
		}
	}

	s, err := newServer(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "neokvmd:", err)
		os.Exit(1)
	}
	mux, keys, hub, sup, bus, rtc := s.mux, s.keys, s.hub, s.sup, s.bus, s.rtc
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); bus.Run(ctx) }()
	if sup != nil {
		wg.Add(1)
		go func() { defer wg.Done(); sup.Run(ctx) }()
	}

	ln, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, "neokvmd:", err)
		os.Exit(1)
	}
	// A Host off the allow list is refused on every route, then cross
	// origin websocket upgrades and POSTs, then requests with no session
	// when a password is set.
	h, err := guard(cfg, mux, ln.Addr(), srvTLS != nil, password)
	if err != nil {
		fmt.Fprintln(os.Stderr, "neokvmd:", err)
		os.Exit(1)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, TLSConfig: srvTLS, ConnContext: video.ConnContext, ErrorLog: log.New(quietTLS{}, "", 0)}
	scheme := "http"
	if srvTLS != nil {
		scheme = "https"
	}
	log.Printf("neokvmd listening on %s://%s", scheme, ln.Addr())

	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		// Open event streams end first, or Shutdown would wait for them.
		bus.Close()
		if hub != nil {
			hub.Close()
		}
		if keys != nil {
			keys.Close()
		}
		srv.Shutdown(sctx)
	}()
	serve := func() error { return srv.Serve(ln) }
	if srvTLS != nil {
		serve = func() error { return srv.ServeTLS(ln, "", "") }
	}
	if err := serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Print(err)
		stop()
	}
	rtc.Close()
	bus.Close()
	if hub != nil {
		hub.Close()
	}
	if keys != nil {
		keys.Close()
	}
	wg.Wait()
	log.Print("neokvmd stopped")
}

// server holds the routes and the parts that need closing or running.
type server struct {
	mux  *http.ServeMux
	keys *keysweb.Hub
	hub  *serialhub.Hub
	sup  *video.Supervisor
	bus  *statusbus.Bus
	rtc  *rtcvideo.Hub
}

func (s *server) close() {
	s.rtc.Close()
	s.bus.Close()
	if s.hub != nil {
		s.hub.Close()
	}
	if s.keys != nil {
		s.keys.Close()
	}
}

// Status keys of docs/events.md.
const (
	keyVideo    = "video"
	keySerial   = "serial"
	keyKeyboard = "keyboard"
	keyPower    = "power"
	keyDrive    = "drive"
	keyPort     = "capture-port"
	keyReplug   = "replug"
)

// pokeAfterPost serves h and then pokes keys when the request was a POST.
func pokeAfterPost(h http.Handler, bus *statusbus.Bus, keys ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
		if r.Method == http.MethodPost {
			bus.Poke(keys...)
		}
	})
}

// newServer builds every route from cfg. It starts nothing; main runs the
// video supervisor and the status bus.
func newServer(cfg config) (*server, error) {
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(web.FS))
	bus := statusbus.New(cfg.resample)

	var keys *keysweb.Hub
	if cfg.keysAddr != "" {
		keys = keysweb.New(keysweb.Config{Addr: cfg.keysAddr, OnStatus: func() { bus.Poke(keyKeyboard) }})
	}
	registerKeys(mux, keys)

	var hub *serialhub.Hub
	if cfg.noSerial {
		mux.HandleFunc("/serial/ws", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "serial console disabled", http.StatusServiceUnavailable)
		})
	} else {
		hub = serialhub.New(cfg.serialDev, cfg.serialBaud, serialhub.OpenDevice)
		hub.OnStatus = func() { bus.Poke(keySerial) }
		if cfg.serialLog != "" {
			marks := serialhub.Marks{Start: cfg.startMarks, End: cfg.endMarks}
			if err := hub.EnableHistory(cfg.serialLog, marks); err != nil {
				return nil, fmt.Errorf("serial log %s: %w", cfg.serialLog, err)
			}
		}
		if cfg.serialHold {
			hub.Hold()
		}
		mux.Handle("/serial/ws", hub)
		mux.HandleFunc("GET /serial/logs", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			json.NewEncoder(w).Encode(hub.Sessions())
		})
		mux.HandleFunc("GET /serial/events", func(w http.ResponseWriter, r *http.Request) {
			p := hub.EventsFile()
			if p == "" {
				http.Error(w, "serial history is off, start with --serial-log-dir", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			http.ServeFile(w, r, p)
		})
		// One history file, raw. An empty name means the newest. ServeFile
		// answers Range requests, which is how the viewer pages through a
		// file of any size.
		mux.HandleFunc("GET /serial/log", func(w http.ResponseWriter, r *http.Request) {
			p, ok := hub.SessionFile(r.URL.Query().Get("name"))
			if !ok {
				http.Error(w, "no such serial log (history is on only with --serial-log-dir)", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			http.ServeFile(w, r, p)
		})
	}

	var sup *video.Supervisor
	var portFeature, replugFeature func() feature
	if cfg.noVideo {
		const offDetail = "video disabled, started with --no-video"
		portFeature = func() feature { return feat("unavailable", offDetail) }
		replugFeature = portFeature
		off := func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "video disabled", http.StatusServiceUnavailable)
		}
		mux.HandleFunc("/video/stream", off)
		mux.HandleFunc("/video/snapshot", off)
		videoOff := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "detail": offDetail})
		}
		mux.HandleFunc("/api/video/power-cycle", videoOff)
		mux.HandleFunc("/api/video/capture-port", videoOff)
		mux.HandleFunc("/api/video/replug", videoOff)
		mux.HandleFunc("/api/video/stats", videoOff)
		mux.HandleFunc("/api/video/mode", videoOff)
	} else {
		sup = video.NewSupervisor(cfg.videoDev, cfg.ustreamer, cfg.ustreamerPort)
		up := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.ustreamerPort))}
		meter := video.NewMeter()
		mux.Handle("/video/", video.NewProxy(up, meter))
		mux.Handle("/api/video/stats", video.StatsHandler(sup, meter, up))
		mux.Handle("/api/video/mode", video.ModeHandler(sup))
		// The USB socket is never configured: it is found from the video
		// device on every request and again every time the stream starts.
		pc := video.NewPowerCycler(cfg.videoDev)
		// One capture card action at a time, across both buttons.
		gate := &video.CardGate{}
		pc.Gate = gate
		sup.OnStart = func() {
			pc.Refresh()
			bus.Poke(keyPort, keyReplug)
		}
		sup.OnStatus = func() { bus.Poke(keyVideo, keyPort, keyReplug) }
		// Both handlers refuse other methods with a JSON reply.
		mux.Handle("/api/video/power-cycle", pokeAfterPost(pc, bus, keyPort, keyReplug))
		mux.Handle("/api/video/capture-port", pc.PortHandler())
		// Screen replug through the capture card's chip. The card is looked
		// up from the video device on every request.
		rp := video.NewReplugger(cfg.videoDev)
		rp.Gate = gate
		mux.Handle("/api/video/replug", pokeAfterPost(rp, bus, keyPort, keyReplug))
		// Both read sysfs only, so they take part in the resample.
		portFeature = func() feature { return okFeature(pc.CapturePort()) }
		replugFeature = func() feature { return okFeature(rp.Available()) }
	}

	rtc := newRTC(cfg, sup)
	mux.Handle("/api/video/webrtc", rtc)

	bus.Watch(keyVideo, func() feature {
		if sup == nil {
			return feat("disabled", "started with --no-video")
		}
		s, d := sup.Status()
		return feat(s, d)
	})
	bus.Watch(keySerial, func() feature {
		if hub == nil {
			return feat("disabled", "started with --no-serial")
		}
		s, d := hub.Status()
		if d != "" {
			d += ". "
		}
		d += hub.LogState()
		if ls := hub.LinesState(); ls != "" {
			d += ". " + ls
		}
		return feat(s, d)
	})
	bus.Watch(keyKeyboard, func() feature { return keysFeature(keys) })
	bus.Watch(keyPower, func() feature { return feat("placeholder", "not wired in yet") })
	bus.Watch(keyDrive, func() feature { return feat("placeholder", "hardware not built yet") })
	bus.Watch(keyPort, portFeature)
	bus.Watch(keyReplug, replugFeature)

	mux.Handle("/api/events", bus)
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(bus.Refresh())
	})

	build := buildID()
	mux.HandleFunc("GET /api/build", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]string{"build": build})
	})

	return &server{mux: mux, keys: keys, hub: hub, sup: sup, bus: bus, rtc: rtc}, nil
}

// newRTC makes the H.264 over WebRTC hub, or one that tells the page why
// there is none. Its one ICE candidate is the --listen address, so that
// must be an IP address.
func newRTC(cfg config, sup *video.Supervisor) *rtcvideo.Hub {
	if cfg.noVideo {
		return rtcvideo.Off("video disabled, started with --no-video")
	}
	if cfg.h264 == "off" {
		return rtcvideo.Off("H.264 is off, start with --h264 x264, vaapi or vaapi-swdec")
	}
	host, port, err := net.SplitHostPort(cfg.listen)
	if err != nil {
		return rtcvideo.Off("bad --listen: " + err.Error())
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return rtcvideo.Off(fmt.Sprintf("--listen host %q is not an IP address, so there is no address to offer viewers", host))
	}
	if ip.IsUnspecified() {
		return rtcvideo.Off(fmt.Sprintf("--listen %q names no single address to offer viewers", cfg.listen))
	}
	udp := cfg.webrtcUDP
	if udp == 0 {
		udp, _ = strconv.Atoi(port)
	}
	bin, err := exec.LookPath(cfg.ffmpeg)
	if err != nil {
		return rtcvideo.Off(fmt.Sprintf("ffmpeg binary %q not found", cfg.ffmpeg))
	}
	tpl, err := rtcvideo.Template(cfg.h264)
	if err != nil {
		return rtcvideo.Off(err.Error())
	}
	name := cfg.h264
	if cfg.h264Args != "" {
		tpl = strings.Fields(cfg.h264Args)
		name += " with --h264-args"
	}
	h, err := rtcvideo.New(rtcvideo.Config{
		IP:       ip,
		Port:     udp,
		Source:   fmt.Sprintf("http://127.0.0.1:%d/stream", cfg.ustreamerPort),
		FFmpeg:   bin,
		Template: tpl,
		Name:     name,
		Kbps:     cfg.h264Kbps,
		FPS: func() int {
			_, fps := sup.Mode()
			return fps
		},
	})
	if err != nil {
		log.Print("H.264 over WebRTC off: ", err)
		return rtcvideo.Off(err.Error())
	}
	return h
}

// buildID names the running program: the first 16 hex digits of the SHA-256
// of its own file, the same figure push-run.sh prints.
func buildID() string {
	path, err := os.Executable()
	if err != nil {
		return "unknown"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "unknown"
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))[:16]
}

// okFeature turns the {ok, detail} answer of the capture card GET routes
// into a feature.
func okFeature(ok bool, detail string) feature {
	if ok {
		return feat("ok", detail)
	}
	return feat("unavailable", detail)
}

// readPassword reads --password-file, or logs that there is no login.
func readPassword(cfg config, logf func(string, ...any)) (string, error) {
	if cfg.passwordFile == "" {
		logf("no password is set (--password-file), so anyone who can reach %s has full control", cfg.listen)
		return "", nil
	}
	return auth.ReadPasswordFile(cfg.passwordFile)
}

// guard wraps the routes with the checks that run on every request: the
// Host allow list first, then the origin check, which trusts Host, then the
// frame headers, then the login when password is not empty. bound is the
// listener's address, so a --listen port of 0 is already resolved.
func guard(cfg config, routes http.Handler, bound net.Addr, useTLS bool, password string) (http.Handler, error) {
	host, _, err := net.SplitHostPort(cfg.listen)
	if err != nil {
		return nil, err
	}
	allow, err := keysweb.NewHostAllow(bound, host, cfg.tlsNames, useTLS)
	if err != nil {
		return nil, err
	}
	if password != "" {
		routes = auth.New(password, useTLS).Wrap(routes)
	}
	return keysweb.CheckHost(allow, keysweb.CheckOrigin(noFrame(routes))), nil
}

// noFrame tells the browser never to show the page inside another site's
// frame and never to guess a content type, on every response.
func noFrame(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// loadTLS loads or makes the certificate in cfg.tlsDir and logs its
// fingerprint, and a warning when a reused certificate lacks a name this
// start asks for.
func loadTLS(cfg config, logf func(string, ...any)) (*tls.Config, error) {
	names := certNames(cfg)
	cert, made, err := tlscert.Load(cfg.tlsDir, names)
	if err != nil {
		return nil, err
	}
	if made {
		logf("made a self-signed certificate in %s", cfg.tlsDir)
	} else if missing, err := tlscert.Missing(cert, names); err != nil {
		return nil, err
	} else if len(missing) > 0 {
		logf("warning: the certificate in %s does not name %s; the pair is reused as it is, delete both %s and %s to make a new one",
			cfg.tlsDir, strings.Join(missing, ", "), tlscert.CertFile, tlscert.KeyFile)
	}
	logf("certificate SHA-256 fingerprint %s", tlscert.Fingerprint(cert))
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

// regexList is a repeatable flag that holds compiled regular expressions.
type regexList []*regexp.Regexp

func (l *regexList) String() string { return fmt.Sprint(len(*l), " pattern(s)") }

func (l *regexList) Set(v string) error {
	re, err := regexp.Compile(v)
	if err != nil {
		return err
	}
	*l = append(*l, re)
	return nil
}

// stringList is a repeatable flag of plain strings.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	if v == "" {
		return fmt.Errorf("empty value")
	}
	*l = append(*l, v)
	return nil
}

// quietTLS is the HTTP server's error log. It drops the "TLS handshake
// error" lines, which a browser causes on every connection it opens before
// it applies the exception for a self-signed certificate, and which an old
// http:// tab causes on every poll. They say nothing about the server.
type quietTLS struct{}

func (quietTLS) Write(p []byte) (int, error) {
	if !strings.Contains(string(p), "TLS handshake error") {
		log.Print(strings.TrimRight(string(p), "\n"))
	}
	return len(p), nil
}
