package rtcvideo

import (
	"bytes"
	"fmt"
	"log"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Restart is the wait before an encoder that exited is started again while
// viewers remain.
const Restart = time.Second

// Modes are the values of --h264 that encode.
var Modes = []string{"x264", "vaapi", "vaapi-swdec"}

// Parts shared by every template, measured with libx264 on a stub MJPEG
// source:
//   - -fflags nobuffer is left out, it threw away the first picture and
//     saved no time.
//   - -flags low_delay keeps the decoder from holding a picture back.
//   - mpjpeg stamps pictures in 1/25s steps, so two pictures 10ms apart got
//     one timestamp. The setpts filter stamps each picture again with the
//     wall clock in 1/90000s, the RTP clock, and the encoder keeps that
//     time base.
//   - A keyframe is forced on the first picture at or after each whole
//     second of that clock, so a new viewer or a loss recovers within 1s
//     whatever the frame rate, and a still screen with no new pictures
//     costs nothing.
const (
	input = "-hide_banner -loglevel error -nostdin -flags low_delay -probesize 32 -analyzeduration 0 " +
		"-use_wallclock_as_timestamps 1"
	stamp  = "settb=1/90000,setpts=(RTCTIME-RTCSTART)*0.09"
	output = "-enc_time_base:v 1/90000 -fps_mode passthrough -g 600 -bf 0 -force_key_frames expr:gte(t,n_forced) "
	// One RTP packet per datagram, at most MaxPacket bytes.
	send = " -f rtp -rtpflags skip_rtcp -packetsize 1200 -type datagram {out}"
	rate = "-b:v {kbps}k -maxrate {kbps}k -bufsize {kbps}k"
	// The GPU encoder, set for the free Intel driver: the low power
	// encoder is the only one it has on older chips, and without extra
	// firmware that one has no bitrate control, so the quality is fixed
	// and --h264-kbps does not apply. No B frames, one picture in flight.
	vaapi = "-c:v h264_vaapi -low_power 1 -profile:v constrained_baseline -async_depth 1 -sei 0 -rc_mode CQP -qp 26 "
)

// templates are the built-in ffmpeg argument lists, split on spaces.
var templates = map[string]string{
	// Software decode and libx264, constrained baseline. x264 writes SPS
	// and PPS before every IDR picture.
	"x264": input + " -f mpjpeg -i {src} -an -vf " + stamp + " -pix_fmt yuv420p " +
		"-c:v libx264 -preset ultrafast -tune zerolatency -profile:v baseline -forced-idr 1 " + output + rate + send,
	// JPEG decode on the GPU, scaled to nv12 there and encoded there.
	"vaapi": input + " -hwaccel vaapi -hwaccel_device /dev/dri/renderD128 -hwaccel_output_format vaapi " +
		"-f mpjpeg -i {src} -an -vf scale_vaapi=format=nv12," + stamp + " " +
		vaapi + output + send,
	// JPEG decode in software, uploaded as nv12 and encoded on the GPU.
	"vaapi-swdec": input + " -init_hw_device vaapi=va:/dev/dri/renderD128 -filter_hw_device va " +
		"-f mpjpeg -i {src} -an -vf format=nv12,hwupload," + stamp + " " +
		vaapi + output + send,
}

// Template returns the built-in argument template of an --h264 mode.
func Template(mode string) ([]string, error) {
	t, ok := templates[mode]
	if !ok {
		return nil, fmt.Errorf("unknown H.264 mode %q, want one of %s", mode, strings.Join(Modes, ", "))
	}
	return strings.Fields(t), nil
}

// Args fills the placeholders {src} {out} {kbps} {fps} in a template.
func Args(template []string, src, out string, kbps, fps int) []string {
	r := strings.NewReplacer("{src}", src, "{out}", out, "{kbps}", strconv.Itoa(kbps), "{fps}", strconv.Itoa(fps))
	args := make([]string, len(template))
	for i, a := range template {
		args[i] = r.Replace(a)
	}
	return args
}

// runEncoder keeps one encoder child running until stop is closed, then
// kills it with its process group. It waits for prev, the run before it,
// to end first, so two encoders never send at once.
func (h *Hub) runEncoder(stop, prev <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	// Pdeathsig follows the thread that started the child, so keep this
	// goroutine on one thread for its whole life.
	runtime.LockOSThread()
	if prev != nil {
		<-prev
	}
	last := ""
	for !closed(stop) {
		msg := h.encodeOnce(stop)
		if closed(stop) {
			break
		}
		// ffmpeg ends when ustreamer restarts, every second while it is
		// down, so the same reason is logged once.
		if msg != last {
			log.Print(msg)
			last = msg
		}
		h.setEncoder(0, msg+", restarting in "+Restart.String())
		select {
		case <-stop:
		case <-time.After(Restart):
		}
	}
	h.setEncoder(0, "stopped")
}

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// encodeOnce runs the child once and returns why it ended.
func (h *Hub) encodeOnce(stop <-chan struct{}) string {
	fps := 30
	if h.cfg.FPS != nil {
		fps = h.cfg.FPS()
	}
	out := "unix:" + h.rtpPath
	args := Args(h.cfg.Template, h.cfg.Source, out, h.cfg.Kbps, fps)
	tail := &lastLine{}
	cmd := exec.Command(h.cfg.FFmpeg, args...)
	// Standard output carries only the session description, not errors.
	cmd.Stderr = tail
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
	if err := cmd.Start(); err != nil {
		return "start encoder: " + err.Error()
	}
	h.setEncoder(cmd.Process.Pid, fmt.Sprintf("encoder pid %d", cmd.Process.Pid))
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err := <-waited:
		msg := "encoder exited"
		if err != nil {
			msg += ": " + err.Error()
		}
		if l := tail.String(); l != "" {
			msg += " (last output: " + l + ")"
		}
		return msg
	case <-stop:
		// The encoder keeps no state worth a slow exit.
		pgid := cmd.Process.Pid
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		select {
		case <-waited:
		case <-time.After(time.Second):
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			<-waited
		}
		return "stopped"
	}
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
