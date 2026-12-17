// Package rtcvideo sends the capture card picture to browsers as H.264
// over WebRTC. While at least one viewer is connected an ffmpeg child reads
// the loopback MJPEG stream of ustreamer, encodes H.264 and sends RTP to a
// local datagram socket. Every packet is forwarded to all viewers.
package rtcvideo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// MaxPacket is the largest RTP packet the encoder may send.
const MaxPacket = 1200

// playoutURI names the RTP header extension that tells a browser how long
// it may hold a picture before showing it. Sent as 0 it means at once,
// which is the largest single cut in delay on Chromium.
const playoutURI = "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay"

// MaxViewers is the default limit of viewers at once.
const MaxViewers = 4

// connectWait is how long a new session may take to connect before it is
// freed.
const connectWait = 15 * time.Second

// Codec is the one codec offered to browsers.
var Codec = webrtc.RTPCodecCapability{
	MimeType:    webrtc.MimeTypeH264,
	ClockRate:   90000,
	SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
}

// Config says where the picture comes from and where viewers reach the
// server.
type Config struct {
	// IP and Port are the one ICE host candidate. Port 0 picks a free port.
	IP   net.IP
	Port int
	// Source is the loopback MJPEG URL ffmpeg reads.
	Source string
	// FFmpeg is the encoder binary and Template its arguments, with the
	// placeholders of Args.
	FFmpeg   string
	Template []string
	// Name says which encoder is used, for the detail text.
	Name string
	Kbps int
	// FPS, when set, gives the frame rate asked of the capture card.
	FPS func() int
	// Viewers is the limit of viewers at once, MaxViewers when 0.
	Viewers int
}

// Hub holds the shared track, the sockets and the viewers. The zero value
// is not usable, make one with New or Off.
type Hub struct {
	cfg Config
	off string

	api     *webrtc.API
	track   *webrtc.TrackLocalStaticRTP
	mux     ice.UDPMux
	iceConn *net.UDPConn
	rtpConn *net.UnixConn
	rtpDir  string
	rtpPath string
	iceAddr string

	mu       sync.Mutex
	peers    map[*webrtc.PeerConnection]struct{}
	pending  int
	stopEnc  func()
	encDone  chan struct{}
	encPID   int
	encState string
	closed   bool
}

// Off returns a hub that answers every request as unavailable, with detail
// as the reason.
func Off(detail string) *Hub { return &Hub{off: detail} }

// New opens the ICE socket and the loopback RTP socket and starts
// forwarding. Nothing is encoded until the first viewer connects.
func New(cfg Config) (*Hub, error) {
	if cfg.IP == nil || cfg.IP.IsUnspecified() {
		return nil, errors.New("no single address to offer viewers")
	}
	if cfg.Viewers == 0 {
		cfg.Viewers = MaxViewers
	}
	h := &Hub{cfg: cfg, peers: map[*webrtc.PeerConnection]struct{}{}, encState: "stopped"}

	network, nt := "udp4", webrtc.NetworkTypeUDP4
	if cfg.IP.To4() == nil {
		network, nt = "udp6", webrtc.NetworkTypeUDP6
	}
	var err error
	h.iceConn, err = net.ListenUDP(network, &net.UDPAddr{IP: cfg.IP, Port: cfg.Port})
	if err != nil {
		return nil, fmt.Errorf("WebRTC UDP socket: %w", err)
	}
	h.iceAddr = h.iceConn.LocalAddr().String()
	// The encoder sends its packets over a datagram socket in a private
	// directory. Unlike loopback UDP it makes the encoder wait when the
	// reader is behind, so a keyframe's burst of packets loses none.
	h.rtpDir, err = os.MkdirTemp("", "neokvm-rtp-")
	if err == nil {
		h.rtpPath = filepath.Join(h.rtpDir, "rtp")
		h.rtpConn, err = net.ListenUnixgram("unixgram", &net.UnixAddr{Name: h.rtpPath, Net: "unixgram"})
	}
	if err != nil {
		h.iceConn.Close()
		os.RemoveAll(h.rtpDir)
		return nil, fmt.Errorf("encoder socket: %w", err)
	}

	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: Codec, PayloadType: 102}, webrtc.RTPCodecTypeVideo); err != nil {
		h.closeSockets()
		return nil, err
	}
	if err := m.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: playoutURI}, webrtc.RTPCodecTypeVideo); err != nil {
		h.closeSockets()
		return nil, err
	}
	ir := &interceptor.Registry{}
	ir.Add(playoutFactory{})
	if err := webrtc.RegisterDefaultInterceptors(m, ir); err != nil {
		h.closeSockets()
		return nil, err
	}
	h.mux = webrtc.NewICEUDPMux(nil, h.iceConn)
	se := webrtc.SettingEngine{}
	se.SetLite(true)
	se.SetICEUDPMux(h.mux)
	se.SetNetworkTypes([]webrtc.NetworkType{nt})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetIncludeLoopbackCandidate(cfg.IP.IsLoopback())
	se.SetICETimeouts(5*time.Second, 10*time.Second, 2*time.Second)
	h.api = webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(ir), webrtc.WithSettingEngine(se))

	h.track, err = webrtc.NewTrackLocalStaticRTP(Codec, "video", "neokvm")
	if err != nil {
		h.closeSockets()
		return nil, err
	}
	go h.forward()
	return h, nil
}

// playoutFactory makes the interceptor that marks every outgoing packet
// with a playout delay of 0 to 0, for viewers that agreed to the extension.
type playoutFactory struct{}

func (playoutFactory) NewInterceptor(string) (interceptor.Interceptor, error) {
	return &playout{}, nil
}

type playout struct{ interceptor.NoOp }

func (*playout) BindLocalStream(info *interceptor.StreamInfo, w interceptor.RTPWriter) interceptor.RTPWriter {
	id := 0
	for _, e := range info.RTPHeaderExtensions {
		if e.URI == playoutURI {
			id = e.ID
		}
	}
	if id == 0 {
		return w
	}
	// Minimum and maximum delay, 12 bits each, both 0.
	zero := []byte{0, 0, 0}
	return interceptor.RTPWriterFunc(func(h *rtp.Header, payload []byte, a interceptor.Attributes) (int, error) {
		if err := h.SetExtension(uint8(id), zero); err != nil {
			return 0, err
		}
		return w.Write(h, payload, a)
	})
}

func (h *Hub) closeSockets() {
	if h.mux != nil {
		h.mux.Close()
	}
	h.iceConn.Close()
	h.rtpConn.Close()
	os.RemoveAll(h.rtpDir)
}

// Close ends every session, stops the encoder, waits up to 2s for it to
// exit and closes the sockets.
func (h *Hub) Close() {
	if h == nil || h.off != "" {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	peers := make([]*webrtc.PeerConnection, 0, len(h.peers))
	for pc := range h.peers {
		peers = append(peers, pc)
	}
	if h.stopEnc != nil {
		h.stopEnc()
		h.stopEnc = nil
	}
	done := h.encDone
	h.mu.Unlock()
	for _, pc := range peers {
		pc.Close()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	h.closeSockets()
}

// Available reports whether viewers can connect, and why or why not.
func (h *Hub) Available() (bool, string) {
	if h.off != "" {
		return false, h.off
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return true, fmt.Sprintf("H.264 over WebRTC with %s at %dkbps, UDP %s, %d of %d viewers, encoder %s",
		h.cfg.Name, h.cfg.Kbps, h.iceAddr, len(h.peers), h.cfg.Viewers, h.encState)
}

// ServeHTTP answers GET with {"available","detail"} and POST with an SDP
// answer to the SDP offer in the body.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		ok, detail := h.Available()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"available": ok, "detail": detail})
	case http.MethodPost:
		if h.off != "" {
			http.Error(w, h.off, http.StatusServiceUnavailable)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err != nil {
			http.Error(w, "read offer: "+err.Error(), http.StatusBadRequest)
			return
		}
		answer, code, err := h.answer(string(body))
		if err != nil {
			http.Error(w, err.Error(), code)
			return
		}
		w.Header().Set("Content-Type", "application/sdp")
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, answer)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// answer makes a session for offer and returns its SDP answer, or an HTTP
// status and the reason.
func (h *Hub) answer(offer string) (string, int, error) {
	if !strings.Contains(offer, "m=video") {
		return "", http.StatusBadRequest, errors.New("the offer has no video section")
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return "", http.StatusServiceUnavailable, errors.New("server stopping")
	}
	if len(h.peers)+h.pending >= h.cfg.Viewers {
		h.mu.Unlock()
		return "", http.StatusServiceUnavailable, fmt.Errorf("%d viewers already connected, the limit", h.cfg.Viewers)
	}
	h.pending++
	h.mu.Unlock()
	pc, sdp, code, err := h.session(offer)
	h.mu.Lock()
	h.pending--
	if err == nil && h.closed {
		code, err = http.StatusServiceUnavailable, errors.New("server stopping")
	}
	if err != nil {
		h.mu.Unlock()
		if pc != nil {
			pc.Close()
		}
		return "", code, err
	}
	h.peers[pc] = struct{}{}
	h.mu.Unlock()
	return sdp, 0, nil
}

// session builds the peer connection for offer. On error the returned
// connection, when not nil, must be closed by the caller.
func (h *Hub) session(offer string) (*webrtc.PeerConnection, string, int, error) {
	pc, err := h.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, "", http.StatusInternalServerError, err
	}
	bad := func(what string, err error) (*webrtc.PeerConnection, string, int, error) {
		return pc, "", http.StatusBadRequest, fmt.Errorf("%s: %w", what, err)
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return bad("bad offer", err)
	}
	sender, err := pc.AddTrack(h.track)
	if err != nil {
		return bad("add track", err)
	}
	ans, err := pc.CreateAnswer(nil)
	if err != nil {
		return bad("create answer", err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(ans); err != nil {
		return bad("set answer", err)
	}
	if len(sender.GetParameters().Codecs) == 0 {
		return bad("bad offer", errors.New("no H.264 the server can send"))
	}
	// The only candidate is the mux socket, so gathering ends at once.
	select {
	case <-gathered:
	case <-time.After(2 * time.Second):
		return pc, "", http.StatusInternalServerError, errors.New("ICE gathering did not finish")
	}

	// RTCP must be read for the interceptors to work.
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(buf); err != nil {
				return
			}
		}
	}()
	// A browser that closes the connection ends DTLS while ICE still
	// looks fine, so both are watched.
	sender.Transport().OnStateChange(func(s webrtc.DTLSTransportState) {
		if s == webrtc.DTLSTransportStateClosed || s == webrtc.DTLSTransportStateFailed {
			h.drop(pc)
		}
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		switch s {
		case webrtc.PeerConnectionStateConnected:
			h.connected(pc)
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			h.drop(pc)
		}
	})
	time.AfterFunc(connectWait, func() {
		if pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
			h.drop(pc)
		}
	})
	return pc, pc.LocalDescription().SDP, 0, nil
}

// connected starts the encoder for the first viewer that connects. It is
// not started at the offer, since the keyframe it makes at once would reach
// no one and the viewer would wait for the next.
func (h *Hub) connected(pc *webrtc.PeerConnection) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.peers[pc]; ok && h.stopEnc == nil && !h.closed {
		h.startEncoder()
	}
}

// drop frees one session and stops the encoder after the last one.
func (h *Hub) drop(pc *webrtc.PeerConnection) {
	h.mu.Lock()
	_, ok := h.peers[pc]
	delete(h.peers, pc)
	if ok && len(h.peers) == 0 && h.stopEnc != nil {
		h.stopEnc()
		h.stopEnc = nil
	}
	h.mu.Unlock()
	if ok {
		// Close calls back into drop through the state handlers, which
		// then find nothing to do.
		go pc.Close()
	}
}

// startEncoder starts the encoder loop. It runs with h.mu held.
func (h *Hub) startEncoder() {
	stop := make(chan struct{})
	done := make(chan struct{})
	h.stopEnc = sync.OnceFunc(func() { close(stop) })
	go h.runEncoder(stop, h.encDone, done)
	h.encDone = done
	h.encState = "starting"
}

// setEncoder records the encoder's pid (0 when none) and state.
func (h *Hub) setEncoder(pid int, state string) {
	h.mu.Lock()
	h.encPID, h.encState = pid, state
	h.mu.Unlock()
}

// forward sends every packet from the encoder to the shared track until
// the socket is closed.
func (h *Hub) forward() {
	buf := make([]byte, 1600)
	var fix rewriter
	for {
		n, err := h.rtpConn.Read(buf)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				log.Print("rtcvideo: ", err)
			}
			return
		}
		// RTCP from the encoder is not sent on.
		if n < 2 || (buf[1] >= 200 && buf[1] <= 204) {
			continue
		}
		var p rtp.Packet
		if p.Unmarshal(buf[:n]) != nil {
			continue
		}
		fix.fix(&p, time.Now())
		if err := h.track.WriteRTP(&p); err != nil && !errors.Is(err, io.ErrClosedPipe) {
			log.Print("rtcvideo: ", err)
		}
	}
}

// rewriter keeps sequence numbers and timestamps going on across encoder
// runs. Each run starts with a random SSRC, sequence number and timestamp;
// viewers keep one stream.
type rewriter struct {
	started bool
	ssrc    uint32
	seqOff  uint16
	tsOff   uint32
	lastSeq uint16
	lastTS  uint32
	lastAt  time.Time
}

func (r *rewriter) fix(p *rtp.Packet, now time.Time) {
	if r.started && p.SSRC != r.ssrc {
		r.seqOff = r.lastSeq + 1 - p.SequenceNumber
		gap := uint32(now.Sub(r.lastAt).Seconds()*90000) + 1
		r.tsOff = r.lastTS + gap - p.Timestamp
	}
	r.started, r.ssrc = true, p.SSRC
	p.SequenceNumber += r.seqOff
	p.Timestamp += r.tsOff
	r.lastSeq, r.lastTS, r.lastAt = p.SequenceNumber, p.Timestamp, now
}
