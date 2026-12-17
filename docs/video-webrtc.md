# H.264 over WebRTC

with `--h264` the server also sends the capture card picture as H.264 over WebRTC, beside the MJPEG stream.

ustreamer stays the only owner of the card. while a viewer is connected, an ffmpeg child reads ustreamer's loopback MJPEG stream (`http://127.0.0.1:<ustreamer-port>/stream`), encodes H.264 and sends RTP to a unix datagram socket that neokvmd opened in a private temporary directory. neokvmd forwards every packet to all viewers through one shared track.

## route

`GET /api/video/webrtc` answers `200` with JSON.

```json
{"available": true, "detail": "H.264 over WebRTC with x264 at 8000kbps, UDP 10.0.0.5:8080, 0 of 4 viewers, encoder stopped"}
```

`available` is false, with the reason in `detail`, under `--h264 off` (the default) or `--no-video`, when the `--listen` host is not an IP address or is `0.0.0.0` or `::`, or when ffmpeg is not found or the UDP port cannot be opened.

`POST /api/video/webrtc` takes an SDP offer and answers `201` with the SDP answer, both `Content-Type: application/sdp`. it answers `503` text with the reason when H.264 is unavailable or 4 viewers are connected, and `400` for an offer that is not SDP, has no video section or offers no H.264 the server can send. every answer carries `Cache-Control: no-store`.

the browser offers one recvonly video transceiver and posts at once, without waiting for ICE gathering. a session ends when the browser closes it, when ICE fails, or when it has not connected within 15s.

## network

the server is ICE lite with one host candidate, the `--listen` IP on UDP port `--webrtc-udp` (default the TCP port number of `--listen`), shared by all sessions. the browser must be able to reach it. there is no STUN or TURN.

the codec is H.264 at 90000Hz, `level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f`, with the default pion interceptors (NACK, RTCP reports). the stream may exceed level 3.1 at 1080p, and browsers decode it. packets to a viewer that accepted the playout-delay header extension carry a delay of 0, so each picture shows at once.

## encoder

the encoder starts once the first viewer has connected (a keyframe at the offer would reach no one) and stops with its process group when the last one leaves. if it exits while viewers remain, for example on a ustreamer restart for a new video mode, it restarts after 1s. rewritten sequence numbers and timestamps keep one continuous stream across runs.

there are no keyframes on request. one comes at the first picture at or after each whole second, with SPS and PPS in band, so a new viewer or a loss recovers within 1s. pictures carry wall clock stamps and are never repeated, so a still screen (no identical pictures from ustreamer for up to 30 frames) costs nothing.

`--h264` picks a built-in argument list, and `--h264-args` replaces it with a complete one split on spaces, for tuning without a rebuild. placeholders are `{src}` (MJPEG URL), `{out}` (datagram socket, `unix:<path>`), `{kbps}` (`--h264-kbps`) and `{fps}` (frame rate asked of the card).

x264.

```
-hide_banner -loglevel error -nostdin -flags low_delay -probesize 32 -analyzeduration 0 -use_wallclock_as_timestamps 1 -f mpjpeg -i {src} -an -vf settb=1/90000,setpts=(RTCTIME-RTCSTART)*0.09 -pix_fmt yuv420p -c:v libx264 -preset ultrafast -tune zerolatency -profile:v baseline -forced-idr 1 -enc_time_base:v 1/90000 -fps_mode passthrough -g 600 -bf 0 -force_key_frames expr:gte(t,n_forced) -b:v {kbps}k -maxrate {kbps}k -bufsize {kbps}k -f rtp -rtpflags skip_rtcp -packetsize 1200 -type datagram {out}
```

vaapi (JPEG decode, scaling and encoding on the GPU).

```
-hide_banner -loglevel error -nostdin -flags low_delay -probesize 32 -analyzeduration 0 -use_wallclock_as_timestamps 1 -hwaccel vaapi -hwaccel_device /dev/dri/renderD128 -hwaccel_output_format vaapi -f mpjpeg -i {src} -an -vf scale_vaapi=format=nv12,settb=1/90000,setpts=(RTCTIME-RTCSTART)*0.09 -c:v h264_vaapi -low_power 1 -profile:v constrained_baseline -async_depth 1 -sei 0 -rc_mode CQP -qp 26 -enc_time_base:v 1/90000 -fps_mode passthrough -g 600 -bf 0 -force_key_frames expr:gte(t,n_forced) -f rtp -rtpflags skip_rtcp -packetsize 1200 -type datagram {out}
```

vaapi-swdec (JPEG decode in software, encoding on the GPU).

```
-hide_banner -loglevel error -nostdin -flags low_delay -probesize 32 -analyzeduration 0 -use_wallclock_as_timestamps 1 -init_hw_device vaapi=va:/dev/dri/renderD128 -filter_hw_device va -f mpjpeg -i {src} -an -vf format=nv12,hwupload,settb=1/90000,setpts=(RTCTIME-RTCSTART)*0.09 -c:v h264_vaapi -low_power 1 -profile:v constrained_baseline -async_depth 1 -sei 0 -rc_mode CQP -qp 26 -enc_time_base:v 1/90000 -fps_mode passthrough -g 600 -bf 0 -force_key_frames expr:gte(t,n_forced) -f rtp -rtpflags skip_rtcp -packetsize 1200 -type datagram {out}
```

both vaapi lists are untested. they target the free Intel driver, whose low power encoder has no bitrate control without extra firmware, hence a fixed quality (`-rc_mode CQP -qp 26`) and `--h264-kbps` for x264 only. `h264-check.sh` under `deploy/` measures which paths work on the server and how fast.

## measured

libx264 and ffmpeg 9.1, fed by a stub serving 1280x720 MJPEG with `Content-Length` on every part, like ustreamer.

- picture in to RTP out took 7ms to 12ms in steady state, with no picture held back.
- the peer connected about 205ms after the POST (pion test client), the first keyframe came 55ms to 85ms later, later ones 1.00s to 1.01s apart.
- the encoder was gone about 0.5s after the peer closed.
- `-fflags nobuffer` dropped the first picture and saved no time, so it is left out.
- mpjpeg stamps in 1/25s steps, so pictures 10ms apart shared a timestamp. `setpts` with `RTCTIME` restamps in 1/90000s and `-enc_time_base:v 1/90000` keeps that.
- a keyframe burst overflowed a loopback UDP receive buffer and lost its middle. on the unix datagram socket a full queue makes the encoder wait, and 7185 packets through a deliberately slow reader arrived with no gap.
