# status events, version 1

the server pushes feature status to the page, which never polls for it.

## route

`GET /api/events` answers `200` with `Content-Type: text/event-stream` and `Cache-Control: no-store` and stays open. other methods get `405`. the usual Host and origin checks apply.

## wire format

server-sent events, unnamed only (the browser's `message` event).

1. `retry: 1000` and a blank line.
2. `data: <JSON>` with every key, and a blank line.
3. one message per change, with only the changed keys.
4. `: keep` and a blank line every 15s while nothing changes.

`<JSON>` is one line mapping key to feature, `{"state": string, "detail": string}`. the page merges each message into what it holds.

```json
{"video":{"state":"running","detail":"..."},"replug":{"state":"ok","detail":"..."}}
```

## keys

| key | state values | source |
|---|---|---|
| `video` | as `video.Supervisor.Status`, or `disabled` | supervisor |
| `serial` | as `serialhub.Hub.Status`, or `disabled`, detail also holds the log state and line state | serial hub |
| `keyboard` | as `keysweb.Hub.Status`, or `off` | keys hub |
| `power` | `placeholder` | fixed |
| `drive` | `placeholder` | fixed |
| `capture-port` | `ok`, `unavailable` | `ok` and `detail` of `GET /api/video/capture-port` |
| `replug` | `ok`, `unavailable` | `ok` and `detail` of `GET /api/video/replug` |

with `--no-video`, `capture-port` and `replug` are `unavailable` with the GET routes' detail. `GET /api/status` answers with the same object as the first message.

## when a message is sent

- each part of the server calls its non-blocking `OnStatus` hook as soon as its `Status` may have changed. a feature is sent only when its state or detail differs from the last one sent, and bursts are merged.
- every key is resampled every `--status-resample` (default `1s`, `0` turns it off) for sources with no event, such as a device file appearing.
- `capture-port` and `replug` are recomputed on every `video` change, just before the streamer starts, and after a replug or socket restart.

## slow or lost pages

each connection has a small queue. a page that stops reading is disconnected, and the browser reconnects and gets the full state. stopping the server ends every connection.

## page rules

- one `EventSource("api/events")` for the page's life, no `setInterval` for status, and no GET of `api/status`, `api/video/capture-port` or `api/video/replug`.
- the note reads `server not reachable, reconnecting` on error, `live` on open and `live, last change HH:MM:SS` after a message.
- the replug button is enabled only when `replug` is `ok` and no card action runs, with the `replug` detail as title. the restart button's title is the `capture-port` detail.
