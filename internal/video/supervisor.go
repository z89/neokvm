// Package video runs ustreamer as a child process and proxies its stream.
package video

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Backoff is the wait before ustreamer is started again.
const Backoff = 5 * time.Second

// Supervisor keeps one ustreamer child running.
type Supervisor struct {
	Device string
	Binary string
	Port   int

	// OnStart, when set, runs every time ustreamer is about to start, after
	// the device was found. The server uses it to find the card's USB
	// socket again.
	OnStart func()

	// OnStatus is called after anything Status reports may have changed. It may run
	// with the caller's lock held, so it must not block and must not call back
	// in. Set it before the first use.
	OnStatus func()

	mu     sync.Mutex
	state  string
	detail string
	size   string
	fps    int
	// again holds one token when the child must be started again at once.
	again chan struct{}
}

// NewSupervisor returns a supervisor in the "starting" state.
func NewSupervisor(device, binary string, port int) *Supervisor {
	return &Supervisor{Device: device, Binary: binary, Port: port, state: "starting",
		size: "1920x1080", fps: 30, again: make(chan struct{}, 1)}
}

// Mode returns the picture size and frame rate asked of the capture card.
func (s *Supervisor) Mode() (size string, fps int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.size, s.fps
}

// SetMode changes the picture size and frame rate and starts ustreamer
// again. The card may still deliver less than was asked.
func (s *Supervisor) SetMode(size string, fps int) error {
	if size != "1920x1080" && size != "1280x720" {
		return fmt.Errorf("size must be 1920x1080 or 1280x720")
	}
	if fps != 30 && fps != 50 && fps != 60 {
		return fmt.Errorf("fps must be 30, 50 or 60")
	}
	s.mu.Lock()
	s.size, s.fps = size, fps
	s.mu.Unlock()
	select {
	case s.again <- struct{}{}:
	default:
	}
	return nil
}

// Args are the ustreamer arguments for an MJPEG capture card.
func (s *Supervisor) Args() []string {
	size, fps := s.Mode()
	return []string{
		"--device=" + s.Device,
		"--format=MJPEG",
		"--encoder=HW",
		"--resolution=" + size,
		"--desired-fps=" + strconv.Itoa(fps),
		"--host=127.0.0.1",
		"--port=" + strconv.Itoa(s.Port),
		"--slowdown",
		// A picture equal to the last one is not sent again, at most 30
		// times in a row, so a still screen costs almost no data.
		"--drop-same-frames=30",
	}
}

// Status reports the current state and detail.
func (s *Supervisor) Status() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, s.detail
}

func (s *Supervisor) set(state, detail string) {
	s.mu.Lock()
	s.state, s.detail = state, detail
	s.mu.Unlock()
	s.notify()
}

// notify calls OnStatus when it is set.
func (s *Supervisor) notify() {
	if s.OnStatus != nil {
		s.OnStatus()
	}
}

// Run starts ustreamer and restarts it after Backoff whenever it exits,
// until ctx is cancelled. The child is then killed with its process group.
func (s *Supervisor) Run(ctx context.Context) {
	// Pdeathsig follows the thread that started the child, so keep this
	// goroutine on one thread for its whole life.
	runtime.LockOSThread()
	for {
		atOnce := s.runOnce(ctx)
		if ctx.Err() != nil {
			s.set("stopped", "server stopping")
			return
		}
		if atOnce {
			continue
		}
		select {
		case <-ctx.Done():
			s.set("stopped", "server stopping")
			return
		case <-s.again:
		case <-time.After(Backoff):
		}
	}
}

// stop ends the child with its process group and waits for it.
func stop(cmd *exec.Cmd, waited <-chan error) {
	pgid := cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-waited
	}
}

// runOnce runs the child once. It returns true when the child was stopped
// for a new mode and must start again without the wait.
func (s *Supervisor) runOnce(ctx context.Context) bool {
	bin, err := exec.LookPath(s.Binary)
	if err != nil {
		s.set("unavailable", fmt.Sprintf("ustreamer binary %q not found, retrying every %s", s.Binary, Backoff))
		return false
	}
	// Stat only, the device is never opened by this server.
	if _, err := os.Stat(s.Device); err != nil {
		s.set("unavailable", fmt.Sprintf("capture device %s not found, retrying every %s", s.Device, Backoff))
		return false
	}
	if s.OnStart != nil {
		s.OnStart()
	}
	tail := &lastLine{}
	cmd := exec.Command(bin, s.Args()...)
	cmd.Stdout = tail
	cmd.Stderr = tail
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
	if err := cmd.Start(); err != nil {
		s.set("error", "start ustreamer: "+err.Error())
		return false
	}
	s.set("running", fmt.Sprintf("ustreamer pid %d on %s, port %d", cmd.Process.Pid, s.Device, s.Port))

	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err := <-waited:
		msg := "ustreamer exited"
		if err != nil {
			msg += ": " + err.Error()
		}
		if l := tail.String(); l != "" {
			msg += " (last output: " + l + ")"
		}
		log.Print(msg)
		s.set("restarting", msg+", restarting in "+Backoff.String())
	case <-s.again:
		stop(cmd, waited)
		s.set("restarting", "changing the video mode")
		return true
	case <-ctx.Done():
		stop(cmd, waited)
	}
	return false
}

// lastLine keeps the last non-empty line written to it.
type lastLine struct {
	mu   sync.Mutex
	part []byte
	last string
}

func (l *lastLine) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.part = append(l.part, p...)
	for {
		i := bytes.IndexByte(l.part, '\n')
		if i < 0 {
			break
		}
		if s := strings.TrimSpace(string(l.part[:i])); s != "" {
			l.last = s
		}
		l.part = l.part[i+1:]
	}
	if len(l.part) > 4096 {
		l.part = l.part[len(l.part)-4096:]
	}
	return len(p), nil
}

func (l *lastLine) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s := strings.TrimSpace(string(l.part)); s != "" {
		return s
	}
	return l.last
}
