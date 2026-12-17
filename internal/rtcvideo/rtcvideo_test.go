package rtcvideo

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

var loopback = net.IPv4(127, 0, 0, 1)

// client is a pion peer that offers one recvonly video transceiver and
// hands every RTP packet it receives to got.
type client struct {
	pc     *webrtc.PeerConnection
	got    chan *rtp.Packet
	answer string
}

// dial posts an offer at once, as the page does, and applies the answer.
func dial(t *testing.T, url string) (*client, *http.Response) {
	t.Helper()
	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		t.Fatal(err)
	}
	// Chromium offers this extension; the server answers it with delay 0.
	if err := m.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: playoutURI}, webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatal(err)
	}
	return dialWith(t, url, m)
}

// dialWith is dial with the client's own codecs.
func dialWith(t *testing.T, url string, m *webrtc.MediaEngine) (*client, *http.Response) {
	t.Helper()
	se := webrtc.SettingEngine{}
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetIncludeLoopbackCandidate(true)
	se.SetInterfaceFilter(func(name string) bool { return name == "lo" })
	se.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	api := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(se))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	c := &client{pc: pc, got: make(chan *rtp.Packet, 4096)}
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			p, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			select {
			case c.got <- p:
			default:
			}
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(url, "application/sdp", strings.NewReader(offer.SDP))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return c, resp
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/sdp" {
		t.Fatalf("answer Content-Type %q", ct)
	}
	c.answer = string(body)
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(body)}); err != nil {
		t.Fatal(err)
	}
	return c, resp
}

func newHub(t *testing.T, cfg Config) *Hub {
	t.Helper()
	cfg.IP = loopback
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return h
}

func getJSON(t *testing.T, url string) (bool, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET status %d, Cache-Control %q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	var v struct {
		Available bool
		Detail    string
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v.Available, v.Detail
}

func TestOff(t *testing.T) {
	srv := httptest.NewServer(Off("H.264 is off"))
	defer srv.Close()
	if ok, d := getJSON(t, srv.URL); ok || d != "H.264 is off" {
		t.Fatalf("GET %v %q", ok, d)
	}
	resp, err := http.Post(srv.URL, "application/sdp", strings.NewReader("v=0"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("POST status %d", resp.StatusCode)
	}
}

func TestBadOffer(t *testing.T) {
	h := newHub(t, Config{FFmpeg: "sleep", Template: []string{"60"}, Name: "test", Kbps: 1})
	srv := httptest.NewServer(h)
	defer srv.Close()
	for _, body := range []string{"", "hello", "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\n"} {
		resp, err := http.Post(srv.URL, "application/sdp", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("offer %q: status %d", body, resp.StatusCode)
		}
	}
	if h.encoderPID() != 0 {
		t.Fatal("encoder started for a bad offer")
	}
}

// TestNoH264 offers VP8 only, which the server cannot send.
func TestNoH264(t *testing.T) {
	h := newHub(t, Config{FFmpeg: "sleep", Template: []string{"60"}, Name: "test", Kbps: 1})
	srv := httptest.NewServer(h)
	defer srv.Close()
	m := &webrtc.MediaEngine{}
	vp8 := webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, PayloadType: 96}
	if err := m.RegisterCodec(vp8, webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatal(err)
	}
	if _, resp := dialWith(t, srv.URL, m); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("VP8 only offer: status %d", resp.StatusCode)
	}
	if ok, d := getJSON(t, srv.URL); !ok || !strings.Contains(d, "0 of 4 viewers") {
		t.Fatalf("after a refused offer: %v %q", ok, d)
	}
}

// TestForward sends RTP to the loopback socket and expects it at a peer
// connected through the handler. The encoder is a sleep, so nothing else
// sends.
func TestForward(t *testing.T) {
	h := newHub(t, Config{FFmpeg: "sleep", Template: []string{"60"}, Name: "test", Kbps: 1, Viewers: 1})
	srv := httptest.NewServer(h)
	defer srv.Close()
	if ok, d := getJSON(t, srv.URL); !ok {
		t.Fatalf("not available: %s", d)
	}
	c, resp := dial(t, srv.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST status %d", resp.StatusCode)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("answer without Cache-Control: no-store")
	}
	// pion repeats the candidate for component 2, the same address.
	port := fmt.Sprint(h.iceConn.LocalAddr().(*net.UDPAddr).Port)
	if !strings.Contains(c.answer, "a=ice-lite") || strings.Count(c.answer, " 1 udp ") != 1 || strings.Contains(c.answer, " tcp ") || !strings.Contains(c.answer, " 127.0.0.1 "+port+" typ host") {
		t.Fatalf("answer is not ICE lite with one host candidate on 127.0.0.1:%s:\n%s", port, c.answer)
	}
	// A second viewer is over the limit of 1.
	if _, r2 := dial(t, srv.URL); r2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("second viewer status %d", r2.StatusCode)
	}
	out, err := net.Dial("unixgram", h.rtpPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	payload := []byte{0x65, 1, 2, 3, 4}
	deadline := time.After(5 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for seq := uint16(0); ; seq++ {
		select {
		case p := <-c.got:
			if !bytes.Equal(p.Payload, payload) {
				t.Fatalf("payload %x", p.Payload)
			}
			if ids := p.GetExtensionIDs(); len(ids) != 1 || !bytes.Equal(p.GetExtension(ids[0]), []byte{0, 0, 0}) {
				t.Fatalf("playout delay 0 not on the packet: extensions %v", ids)
			}
			goto closed
		case <-tick.C:
			b, _ := (&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: seq, Timestamp: uint32(seq) * 3000, SSRC: 7, Marker: true}, Payload: payload}).Marshal()
			out.Write(b)
		case <-deadline:
			t.Fatal("no RTP at the peer within 5s")
		}
	}
closed:
	pid := h.encoderPID()
	if pid == 0 {
		t.Fatal("encoder not started")
	}
	c.pc.Close()
	waitGone(t, pid, 2*time.Second)
	if ok, d := getJSON(t, srv.URL); !ok || !strings.Contains(d, "0 of 1 viewers") {
		t.Fatalf("after close: %v %q", ok, d)
	}
}

// TestRestart expects an encoder that exits while a viewer remains to be
// started again after Restart.
func TestRestart(t *testing.T) {
	h := newHub(t, Config{FFmpeg: "sh", Template: []string{"-c", "sleep 0.2"}, Name: "test", Kbps: 1})
	srv := httptest.NewServer(h)
	defer srv.Close()
	c, resp := dial(t, srv.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST status %d", resp.StatusCode)
	}
	var pids []int
	end := time.Now().Add(4 * time.Second)
	for len(pids) < 2 && time.Now().Before(end) {
		if p := h.encoderPID(); p != 0 && (len(pids) == 0 || pids[len(pids)-1] != p) {
			pids = append(pids, p)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(pids) < 2 {
		t.Fatalf("encoder not started again, pids %v, state %s", pids, h.encoderState())
	}
	c.pc.Close()
}

// waitGone fails unless process pid has exited and was reaped within d.
func waitGone(t *testing.T, pid int, d time.Duration) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("encoder pid %d still there %s after the peer closed", pid, d)
}

func TestRewriter(t *testing.T) {
	var r rewriter
	now := time.Now()
	p := &rtp.Packet{Header: rtp.Header{SSRC: 1, SequenceNumber: 65535, Timestamp: 1000}}
	r.fix(p, now)
	if p.SequenceNumber != 65535 || p.Timestamp != 1000 {
		t.Fatalf("first run changed: %d %d", p.SequenceNumber, p.Timestamp)
	}
	q := &rtp.Packet{Header: rtp.Header{SSRC: 2, SequenceNumber: 500, Timestamp: 7}}
	r.fix(q, now.Add(time.Second))
	if q.SequenceNumber != 0 || q.Timestamp != 1000+90001 {
		t.Fatalf("second run: seq %d ts %d", q.SequenceNumber, q.Timestamp)
	}
	q2 := &rtp.Packet{Header: rtp.Header{SSRC: 2, SequenceNumber: 501, Timestamp: 3007}}
	r.fix(q2, now.Add(time.Second))
	if q2.SequenceNumber != 1 || q2.Timestamp != 1000+90001+3000 {
		t.Fatalf("second run, next packet: seq %d ts %d", q2.SequenceNumber, q2.Timestamp)
	}
}

func TestArgs(t *testing.T) {
	for _, m := range Modes {
		tpl, err := Template(m)
		if err != nil {
			t.Fatal(err)
		}
		a := strings.Join(Args(tpl, "http://s/stream", "rtp://o", 8000, 30), " ")
		for _, want := range []string{"-i http://s/stream", " rtp://o", "-packetsize 1200 -type datagram", "-f rtp", "-use_wallclock_as_timestamps 1", "-fps_mode passthrough"} {
			if !strings.Contains(a, want) {
				t.Errorf("%s: %q lacks %q", m, a, want)
			}
		}
		if strings.Contains(a, "{") {
			t.Errorf("%s: placeholder left in %q", m, a)
		}
	}
	if _, err := Template("off"); err == nil {
		t.Fatal("Template(off) accepted")
	}
}

// mjpegStub serves a picture that changes every 33ms as multipart MJPEG
// with Content-Length on every part, the way ustreamer does.
func mjpegStub(t *testing.T) string {
	t.Helper()
	frames := make([][]byte, 30)
	for i := range frames {
		img := image.NewYCbCr(image.Rect(0, 0, 320, 240), image.YCbCrSubsampleRatio422)
		for y := 0; y < 240; y++ {
			for x := 0; x < 320; x++ {
				img.Y[y*img.YStride+x] = uint8(x + y + i*8)
			}
		}
		var b bytes.Buffer
		if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 80}); err != nil {
			t.Fatal(err)
		}
		frames[i] = b.Bytes()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const boundary = "boundarydonotcross"
		w.Header().Set("Content-Type", "multipart/x-mixed-replace;boundary="+boundary)
		w.WriteHeader(200)
		f := w.(http.Flusher)
		for i := 0; ; i++ {
			fr := frames[i%len(frames)]
			if _, err := fmt.Fprintf(w, "--%s\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", boundary, len(fr)); err != nil {
				return
			}
			if _, err := w.Write(append(fr, '\r', '\n')); err != nil {
				return
			}
			f.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(33 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/stream"
}

// nalTypes lists the H.264 NAL unit types that start in one RTP payload.
func nalTypes(p []byte) []byte {
	if len(p) < 1 {
		return nil
	}
	switch t := p[0] & 0x1f; t {
	case 24: // STAP-A
		var out []byte
		for b := p[1:]; len(b) > 2; {
			n := int(b[0])<<8 | int(b[1])
			if n == 0 || len(b) < 2+n {
				break
			}
			out = append(out, b[2]&0x1f)
			b = b[2+n:]
		}
		return out
	case 28: // FU-A, only its first fragment starts a NAL
		if len(p) > 1 && p[1]&0x80 != 0 {
			return []byte{p[1] & 0x1f}
		}
		return nil
	default:
		return []byte{t}
	}
}

// TestEncoderX264 runs the built-in x264 template against an MJPEG stub and
// expects H.264 with SPS at a peer, then the encoder gone after the peer
// closes. It logs the time to the first keyframe and the keyframe spacing.
func TestEncoderX264(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	tpl, _ := Template("x264")
	h := newHub(t, Config{Source: mjpegStub(t), FFmpeg: bin, Template: tpl, Name: "x264", Kbps: 2000})
	srv := httptest.NewServer(h)
	defer srv.Close()

	start := time.Now()
	c, resp := dial(t, srv.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST status %d", resp.StatusCode)
	}
	connected := make(chan time.Time, 1)
	c.pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			connected <- time.Now()
		}
	})
	var keys []time.Time
	var first time.Time
	var pkts int
	deadline := time.After(5 * time.Second)
	for len(keys) < 3 {
		select {
		case p := <-c.got:
			if pkts++; pkts == 1 {
				first = time.Now()
			}
			for _, n := range nalTypes(p.Payload) {
				if n == 7 {
					keys = append(keys, time.Now())
				}
			}
		case <-deadline:
			if len(keys) == 0 {
				t.Fatalf("no SPS within 5s (%d packets; encoder %s)", pkts, h.encoderState())
			}
			t.Fatalf("only %d keyframes within 5s", len(keys))
		}
	}
	var conn time.Time
	select {
	case conn = <-connected:
	default:
	}
	t.Logf("POST to first SPS %s (connected after %s, first packet after %s); next keyframes after %s and %s; %d packets",
		keys[0].Sub(start).Round(time.Millisecond), conn.Sub(start).Round(time.Millisecond), first.Sub(start).Round(time.Millisecond),
		keys[1].Sub(keys[0]).Round(time.Millisecond), keys[2].Sub(keys[1]).Round(time.Millisecond), pkts)

	pid := h.encoderPID()
	if pid == 0 {
		t.Fatal("no encoder pid")
	}
	c.pc.Close()
	closedAt := time.Now()
	waitGone(t, pid, 2*time.Second)
	t.Logf("encoder gone %s after the peer closed", time.Since(closedAt).Round(time.Millisecond))
}

func (h *Hub) encoderPID() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.encPID
}

func (h *Hub) encoderState() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.encState
}
