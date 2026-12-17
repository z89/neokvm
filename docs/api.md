# api

every route is served by `neokvmd` on the `--listen` address. with `--password-file` set, every route except `/login` needs a session.

| route | method | what it does |
| --- | --- | --- |
| `/` | GET | the page |
| `/login` | GET, POST | login page, and the password check |
| `/logout` | POST | ends the session |
| `/api/status` | GET | state and detail of every feature as JSON |
| `/api/events` | GET | status changes as a stream, see [events](events.md) |
| `/api/build` | GET | build id |
| `/video/stream` | GET | MJPEG stream, proxied from ustreamer unbuffered |
| `/video/snapshot` | GET | one JPEG frame |
| `/api/video/webrtc` | GET, POST | says whether H.264 is available, and answers an SDP offer, see [video](video-webrtc.md) |
| `/api/video/mode` | GET, POST | reads or changes the capture mode |
| `/api/video/replug` | GET, POST | says whether a replug is possible, and replugs the screen as the target sees it |
| `/api/video/power-cycle` | POST | restarts the capture card |
| `/api/video/capture-port` | GET | reports the USB socket of the capture card |
| `/api/video/stats` | GET | frame rates |
| `/keys/ws` | websocket | keyboard and mouse, see [keys web](keys-web.md) |
| `/serial/ws` | websocket | the console |
| `/serial/logs` | GET | list of serial history files |
| `/serial/log` | GET | one history file |
| `/serial/events` | GET | history changes as a stream |

on `/serial/ws`, binary frames are raw serial bytes in both directions and text frames are JSON control messages. the page sends `{"type":"arm"}`, `{"type":"disarm"}` and `{"type":"reopen"}`, and the server sends `{"type":"state",...}`.

a request with a `Host` or `Origin` that does not match the server is refused. an HTML navigation without a session goes to `/login` with a 303, and anything else gets a 401.
