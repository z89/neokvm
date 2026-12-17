<h1 align="center">neokvm</h1>

<p align="center">
  <img src="https://img.shields.io/badge/go-1.27-9ece6a?style=flat-square&labelColor=1b1a20" alt="go 1.27">
  <img src="https://img.shields.io/badge/platform-linux-9ece6a?style=flat-square&labelColor=1b1a20" alt="linux">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-9ece6a?style=flat-square&labelColor=1b1a20" alt="license MIT"></a>
</p>

neokvm is a custom KVM over IP. it exists because building one from hardware i already owned was more affordable than buying a prebuilt unit.

the host is a ZOTAC ZBOX PI335 pico (Intel Celeron N3350) on debian 13. it runs `neokvmd`, a static go binary with the web page embedded. HDMI comes in through a MacroSilicon MS2131 USB capture card, read by ustreamer as MJPEG and optionally re-encoded to H.264 for WebRTC by ffmpeg. USB keyboard and mouse are emulated by a Waveshare RP2040-Zero running tinyusb firmware, which the host reaches through a Raspberry Pi 3 Model B (ethernet to the host, UART at 115200 baud to the RP2040-Zero). the serial console is a Prolific PL2303 USB to RS232 adapter on the host, shown in the browser with xterm.js.

## ✨ highlights

- 🖥 **HDMI capture** at 1920x1080 and 30fps streams to the browser as MJPEG, or as H.264 over WebRTC.
- ⌨️ **USB keyboard and mouse** emulation covers absolute and relative mouse modes, media keys and text paste.
- 🛡 **dangerous keys** (Control + Alt + Delete, SysRq, the power and sleep keys) reach the target only after a typed confirmation.
- 📟 **a serial console** runs in the browser, with its output logged to disk per boot of the target.
- 🔁 **HDMI hot-plug** from the page makes the target detect its display again without a cable being touched.
- 🔒 **HTTPS and a password login** protect the page.

## 📦 install

```sh
git clone https://github.com/z89/neokvm
cd neokvm
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o dist/neokvmd ./cmd/neokvmd
```

`cmd/keysbridge` and `cmd/keysctl` build the same way. the RP2040-Zero firmware has its own steps in [firmware/keys](firmware/keys/README.md).

## 🚀 usage

```sh
./dist/neokvmd --listen 127.0.0.1:8080 --serial-dev /dev/ttyUSB0 --video-dev /dev/video0
```

then open `http://127.0.0.1:8080/`.

keyboard and mouse need `keysbridge` running on the Raspberry Pi 3, where it relays between `neokvmd` (TCP) and the RP2040-Zero (UART). `--listen` is its own address and `--peer` is the only address it accepts.

```sh
keysbridge --listen 192.0.2.2:7000 --peer 192.0.2.1
neokvmd --keys-addr 192.0.2.2:7000 --tls-dir tls --password-file password
```

without `--password-file` there is no login, and anyone who can reach the listen address has full control of the target. with it, one shared password gives that same control for 24h or until the server restarts. the view only and control states in the page are a convenience between viewers, not access control. the link from the server to `keysbridge` is plain TCP and checks only the peer address. keep both ports on loopback or a private network.

## ⚙️ settings

| flag | default | effect |
| --- | --- | --- |
| `--listen` | `127.0.0.1:8080` | address to serve on |
| `--allow-any-interface` | off | needed to listen on `0.0.0.0`, `::` or an empty host |
| `--tls-dir` | empty | serve HTTPS only, with `cert.pem` and `key.pem` from this directory, made self-signed when both are missing |
| `--tls-name` | none | extra host name or address for a certificate made in `--tls-dir`, repeatable |
| `--password-file` | empty | file with the shared password, mode 600, 8 bytes or more, empty means no login |
| `--serial-dev` | `/dev/ttyUSB0` | serial device for the console |
| `--serial-baud` | `115200` | baud rate |
| `--no-serial` | off | turn the console off |
| `--serial-hold` | off | keep the port open while the server runs, so output is recorded with no console tab open |
| `--serial-log-dir` | empty | directory for the serial history, no size limit |
| `--serial-start-mark` | none | regular expression for a line that begins a run of the target, repeatable |
| `--serial-end-mark` | none | regular expression for a line the target prints when it switches off, repeatable |
| `--video-dev` | `/dev/video0` | capture device for ustreamer |
| `--ustreamer` | `ustreamer` | ustreamer binary |
| `--ustreamer-port` | `8081` | loopback port for the ustreamer child |
| `--no-video` | off | turn video off |
| `--h264` | `off` | H.264 encoder, `off`, `x264`, `vaapi` or `vaapi-swdec` |
| `--h264-kbps` | `8000` | H.264 bit rate in kbit/s |
| `--h264-args` | empty | ffmpeg argument list that replaces the built-in one, with `{src}` `{out}` `{kbps}` `{fps}` |
| `--ffmpeg` | `ffmpeg` | ffmpeg binary |
| `--webrtc-udp` | the `--listen` port | UDP port for WebRTC |
| `--keys-addr` | empty | `keysbridge` address as `HOST:PORT`, empty turns keyboard and mouse off |
| `--status-resample` | `1s` | time between status checks for sources with no event, `0` turns it off |

## ✅ requirements

- go 1.27 to build.
- a linux host (a ZOTAC ZBOX PI335 pico on debian 13 here).
- [ustreamer](https://github.com/pikvm/ustreamer) and a UVC HDMI capture card that outputs MJPEG (a MacroSilicon MS2131 here), for video.
- ffmpeg, only for H.264.
- a USB to RS232 adapter (a Prolific PL2303 here), for the serial console.
- a Waveshare RP2040-Zero flashed with `firmware/keys` and a Raspberry Pi 3 Model B running `keysbridge`, for keyboard and mouse.

## 🧪 tests

```sh
go vet ./... && go test ./...
node --test web/test/
sh test/e2e/run.sh
sh test/browser/run.sh
```

the last one drives the page in headless chromium against a stub server. none of them need hardware.

## 📁 layout

```
cmd/neokvmd       server, flags and routes
cmd/keysbridge    TCP to UART relay for the RP2040-Zero, runs on the Raspberry Pi 3
cmd/keysctl       command line client for the RP2040-Zero firmware
cmd/capchip       HDMI hot-plug control for the MS2131
internal/         serial hub, video, WebRTC, HID, login and status events
web/              the embedded page, xterm.js pinned in web/vendor
firmware/keys/    RP2040-Zero HID firmware (C, tinyusb)
hardware/         parts, state of the build and drawings
deploy/           upload script and udev rule for the ZBOX
test/             end to end and headless browser tests
```

## 📚 docs

- [api](docs/api.md) lists the HTTP routes.
- [serial](docs/serial.md) holds the rules the console follows and how the history is split.
- [keys protocol](docs/keys-protocol.md) is the UART protocol of the RP2040-Zero firmware.
- [keys web](docs/keys-web.md) is the websocket contract between the page and the server for keyboard and mouse.
- [events](docs/events.md) covers the status stream.
- [video](docs/video-webrtc.md) covers H.264 over WebRTC.
- [research](docs/research) compares the feature sets of PiKVM and JetKVM.

## 📄 license

MIT
