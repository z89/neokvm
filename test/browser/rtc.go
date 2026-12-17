package main

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net"
	"net/http"
	"os/exec"
	"time"

	"neokvm/internal/rtcvideo"
)

// The H.264 case runs the real WebRTC hub with ffmpeg's software encoder
// behind the stub page server, fed by a made-up MJPEG stream.

const rtcW, rtcH = 640, 360

// mjpegSource serves a picture that changes every 33ms as multipart MJPEG
// with Content-Length on every part, the way ustreamer does.
func mjpegSource() http.Handler {
	frames := make([][]byte, 30)
	for i := range frames {
		img := image.NewYCbCr(image.Rect(0, 0, rtcW, rtcH), image.YCbCrSubsampleRatio422)
		for y := 0; y < rtcH; y++ {
			for x := 0; x < rtcW; x++ {
				img.Y[y*img.YStride+x] = uint8(x + y + i*8)
			}
		}
		var b bytes.Buffer
		if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 80}); err != nil {
			panic(err)
		}
		frames[i] = b.Bytes()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "multipart/x-mixed-replace;boundary=frame")
		w.WriteHeader(http.StatusOK)
		for i := 0; ; i++ {
			fr := frames[i%len(frames)]
			if _, err := fmt.Fprintf(w, "--frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(fr)); err != nil {
				return
			}
			if _, err := w.Write(append(fr, '\r', '\n')); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(33 * time.Millisecond):
			}
		}
	})
}

var errSkip = errors.New("skipped")

func rtcCase(e *env, stub http.Handler) error {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		fmt.Println("     no ffmpeg here, H.264 case not run")
		return errSkip
	}
	ln, port := listen()
	tpl, err := rtcvideo.Template("x264")
	if err != nil {
		return err
	}
	hub, err := rtcvideo.New(rtcvideo.Config{
		IP: net.IPv4(127, 0, 0, 1), Source: "http://127.0.0.1:" + port + "/source",
		FFmpeg: "ffmpeg", Template: tpl, Name: "x264", Kbps: 2000,
	})
	if err != nil {
		ln.Close()
		return err
	}
	defer hub.Close()
	mux := http.NewServeMux()
	mux.Handle("/api/video/webrtc", hub)
	mux.Handle("/source", mjpegSource())
	mux.Handle("/", stub)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	e.fk.reset()
	e.ev.reset()
	e.n++
	url := fmt.Sprintf("http://127.0.0.1:%s/?case=%d#keys", port, e.n)
	if err := e.p.call("Page.navigate", map[string]any{"url": url}, nil); err != nil {
		return err
	}
	state := `[KVMStream.mode(), document.getElementById("video-rtc").hidden, document.getElementById("video-img").hidden,
		document.getElementById("video-rtc").videoWidth, KVMStream.frames(), document.getElementById("video-state").textContent].join("|")`
	// Some environments give a headless browser no WebRTC sockets at all. Two
	// connections in one page show it: without one candidate between them
	// nothing here can pass, so the case is skipped, loudly.
	e.str(`(function () { window.__rtc = ""; (async () => {
		const a = new RTCPeerConnection(), b = new RTCPeerConnection();
		let n = 0;
		a.onicecandidate = (ev) => { if (ev.candidate) n++; };
		a.createDataChannel("x");
		const o = await a.createOffer();
		await a.setLocalDescription(o);
		await b.setRemoteDescription(o);
		await new Promise((r) => setTimeout(r, 1500));
		a.close(); b.close();
		window.__rtc = n > 0 ? "ok" : "none";
	})().catch(() => { window.__rtc = "none"; }); return ""; })()`)
	_ = e.waitJS(5*time.Second, `window.__rtc !== ""`)
	if e.str(`window.__rtc`) != "ok" {
		fmt.Println("     SKIPPED: this browser gathers no WebRTC candidates here, the H.264 case was not run")
		return errSkip
	}
	if err := e.waitJS(15*time.Second, `document.readyState === "complete" && window.KVMStream && KVMStream.mode() === "h264" &&
		document.getElementById("video-rtc").videoWidth === `+fmt.Sprint(rtcW)+` && KVMStream.frames() > 20`); err != nil {
		_, d := hub.Available()
		return fmt.Errorf("%v, no H.264 picture: %s; server: %s", err, e.str(state), d)
	}
	if got, want := e.str(`KVMPicture.el().id + "|" + JSON.stringify(KVMPicture.size()) + "|" + document.getElementById("video-img").hidden`),
		fmt.Sprintf(`video-rtc|{"w":%d,"h":%d}|true`, rtcW, rtcH); got != want {
		return fmt.Errorf("picture %q, want %q", got, want)
	}
	// Frames keep coming.
	before := e.str(`String(KVMStream.frames())`)
	if err := e.waitJS(3*time.Second, `KVMStream.frames() > `+before+` + 20`); err != nil {
		return fmt.Errorf("%v, frames stopped at %s", err, e.str(`String(KVMStream.frames())`))
	}
	// Picking MJPEG closes the connection and shows the img.
	e.str(`(function () { const s = document.getElementById("video-stream"); s.value = "mjpeg"; s.dispatchEvent(new Event("change")); return ""; })()`)
	if err := e.waitJS(5*time.Second, `KVMStream.mode() === "mjpeg" && document.getElementById("video-rtc").hidden &&
		!document.getElementById("video-img").hidden && document.getElementById("video-img").naturalWidth > 0`); err != nil {
		return fmt.Errorf("%v, MJPEG not shown after the switch: %s", err, e.str(state))
	}
	if err := waitFor(5*time.Second, "viewer freed", func() (bool, error) {
		_, d := hub.Available()
		return bytes.Contains([]byte(d), []byte("0 of ")), nil
	}); err != nil {
		_, d := hub.Available()
		return fmt.Errorf("%v: %s", err, d)
	}
	e.str(`(localStorage.removeItem("neokvm.stream"), "")`)
	return nil
}
