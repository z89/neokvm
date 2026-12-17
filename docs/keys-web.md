# keys and mouse, page to server contract, version 1

the page sends keyboard and mouse input to `neokvmd`, which passes it on through `keysbridge` to the keys board in the serial protocol of `docs/keys-protocol.md`.

## 1. transport

- one websocket at `/keys/ws` (HTTP 404 without `--keys-addr`), one JSON object per text frame, the kind in `t`.
- any request whose `Host` is not an address the server was started for gets HTTP 421 (section 6). the websocket also needs an `Origin` with the same host and port as `Host`.
- a bad message (unknown `t`, missing field, wrong type, value out of range) gets `err` code `BAD_MSG`, and the connection stays open.
- logs hold connects, control changes and guarded action names, never keys, buttons, positions or text.

## 2. control

every connected page gets `state`. at most one page has control, and only it sends input.

- `{"t":"take"}` takes control, also from another page (which gets `control` false, `reason` `"taken"`). `{"t":"drop"}` gives it back.
- the page with control sends `{"t":"hb"}` every 250ms. 1000ms without any message from it ends control with `reason` `"silent"`.
- whenever control ends (drop, taken, websocket closed, silence, link lost), the server stops a text job and releases everything on the board (keyboard all 0, buttons 0, media key 0).
- input from a page without control gets `err` code `NO_CONTROL` and changes nothing.

## 3. page to server

| `t` | fields | meaning |
|---|---|---|
| `take`, `drop`, `hb` | none, `hb` may carry `n` | sections 2 and 7 |
| `kbd` | `mods` 0 to 255, `keys` array of 0 to 6 numbers | full keyboard state, USB HID modifier byte and HID keyboard usage codes |
| `btn` | `b` 0 to 31 | full button state, bit 0 left, 1 right, 2 middle, 3 back, 4 forward |
| `abs` | `x`, `y` each 0 to 32767 | pointer position across the target's whole screen |
| `rel` | `dx`, `dy` each -32768 to 32767 | pointer movement |
| `wheel` | `v`, `h` each -127 to 127 | scroll steps, positive `v` is up |
| `consumer` | `u` 0 to 65535 | media key held, 0 releases it |
| `mode` | `m` 0 relative, 1 absolute | mouse mode, set again after each new board link |
| `release` | none | release everything, stop a text job |
| `text` | `s` string of 1 to 4096 characters, `slow` optional boolean | type on the target, US layout, one job at a time |
| `guarded` | `action` 1 to 6, `arg` number, `word` string | section 5 |
| `layout` | `l` 0 full, 1 simple | board USB layout |
| `reconnect` | none | the board leaves the USB bus for 1s and returns |

- messages from one page apply in order. with nothing else waiting between them, a new `abs` replaces a waiting `abs`, and `rel` and `wheel` add to a waiting one of their kind.
- `kbd`, `btn`, `abs`, `rel`, `wheel` and `consumer` are answered only on refusal, with `err` (with an `id`, see section 8). `mode`, `text`, `guarded`, `layout` and `reconnect` always get `ok` or `err`.
- code `BLOCKED`, and nothing sent, for a `kbd` state the board would block (Control + Alt + Delete, Alt + Print Screen, the power key), a blocked `consumer` usage, or anything off the allow list in `internal/keysproto/allow.go`. `keys` allows 0x04 to 0x65, 0x67 to 0x73, 0x75, 0x77, 0x79 to 0x7E, 0x85, 0x87 to 0x8B, 0x90 to 0x94, 0xB6 and 0xB7. `consumer` allows 0, 0xB5, 0xB6, 0xB7, 0xCD, 0xE2, 0xE9 and 0xEA.
- modifiers go in `mods` only, and `keys` refuses 0xE0 to 0xE7.
- `text` first turns each CR LF pair and each lone CR into one LF. the length limit, `n` and `at` count the result.
- when control ends, unsent requests of that page are dropped, and always answered ones get `err` code `STOPPED`.
- during a text job, input other than `release`, `hb` and `drop` gets `err` code `BUSY`.

## 4. server to page

`state` is sent after connect and on every field change.

| field | type | meaning |
|---|---|---|
| `control` | boolean | this page has control |
| `reason` | string | only when `control` just turned false, `"drop"`, `"taken"`, `"silent"` or `"link"` |
| `bridge` | boolean | the TCP connection to `keysbridge` is up |
| `link` | boolean | the board answers |
| `configured`, `suspended`, `wake_allowed`, `kbd_boot`, `simple`, `busy` | boolean | board flags of the same names |
| `num`, `caps`, `scroll` | boolean | lock lights the target has set |
| `mode` | 0 or 1 | mouse mode the server holds |
| `queued` | number | events waiting in the board |
| `fw` | string | firmware version, empty before the first link |
| `others` | number | other connected pages |

`ok` is `{"t":"ok","for":"text"}`, with `for` the request's `t`, plus `n` (characters typed) for `text`.

`err` is `{"t":"err","for":"kbd","code":"BLOCKED","msg":"..."}`, with `msg` one plain sentence for the person.

| code | meaning |
|---|---|
| `BAD_MSG` | invalid message |
| `NO_CONTROL` | this page lacks control |
| `BLOCKED`, `BAD_ARG`, `UNSUPPORTED`, `NOT_READY`, `BUSY` | the board's answer of the same name, or the server's own check |
| `NO_LINK` | no board link, or for `guarded`, `layout` and `reconnect` no reply after sending, so the action may or may not have run (`msg` says which) |
| `CONFIRM` | wrong guarded action word |
| `CHAR` | a character with no key in the US layout, at position `at` counted from 0 |
| `STOPPED` | text job stopped by `release` or end of control, or a waiting request dropped at end of control |

## 5. guarded actions

only the page with control sends these, with the word, which the server checks exactly and in capitals. the page asks the person for the word on every use and never stores or fills it in.

| `action` | name | `word` | `arg` |
|---|---|---|---|
| 1 | Control + Alt + Delete | `RESTART` | 0 |
| 2 | USB wake | `USBWAKE` | 0 |
| 3 | system power key | `POWER` | 0 |
| 4 | system sleep key | `SLEEP` | 0 |
| 5 | system wake key | `WAKE` | 0 |
| 6 | SysRq | `SYSRQ` | a HID keyboard usage 0x04 to 0x27 |

## 6. HTTPS

`--tls-dir DIR` serves HTTPS only, from `DIR/cert.pem` and `DIR/key.pem`. with both missing, the server makes the directory (mode 0700) and a self-signed ECDSA P-256 certificate for 10 years (key mode 0600) naming the `--listen` host and every `--tls-name`. one file alone stops the server with an error, and so does an existing `key.pem` that group or others can read (the message names `chmod 600`). an existing pair is reused as it is, with a warning listing any asked for name it lacks. deleting both makes a new pair. the certificate's SHA-256 fingerprint is logged at start. `--tls-dir` with a `--listen` that has no fixed address needs at least one `--tls-name`. without `--tls-dir` the server speaks plain HTTP.

accepted `Host` names are the `--listen` address with the port, each `--tls-name` with the port, and `localhost`, `127.0.0.1` and `[::1]` on a loopback listen address only. with no fixed `--listen` address, any IP address with the port and each `--tls-name` pass. a name without a port passes only on the scheme's default port. anything else gets HTTP 421.

## 7. delay figures

optional, and a page that ignores it sees no change.

- `{"t":"hb","n":N}` (`n` a whole number from 0 to 1073741824) is echoed at once, so the page can time the round trip. `hb` without `n` gets no answer.
- while a page has control and its last `hb` carried `n`, it gets `stats` at most every 500ms, only when there is something to report. `hb` without `n` stops them and the sampling.

`{"t":"stats","kbd":{"n":2,"avg":3.1,"max":4.0},"mouse":{...},"lock":{...}}` holds the samples since the last `stats`, `n` the count, `avg` and `max` in milliseconds.

| part | one sample is the time from |
|---|---|
| `kbd` | a `kbd` or `consumer` arriving at the server to the board's answer that it took the event |
| `mouse` | the same for `abs`, `rel`, `btn` and `wheel`, a replaced waiting `abs` counting from its replacement |
| `lock` | a `kbd` holding Caps Lock, Num Lock or Scroll Lock arriving to the board reporting changed lock lights. for up to 1s the server asks the board for its state every few milliseconds, sending nothing extra to the target |

the board answers once the event is queued, so `kbd` and `mouse` stop there. one USB poll (1ms on the full layout) takes it on to the target. only `lock` includes the target, whose operating system sets the light.

## 8. delivery answers

optional, and a page that ignores it sees no change.

- `kbd` and `consumer` may carry `id`, a whole number from 0 to 1073741824. it is not checked for uniqueness, so a shortcut may reuse one `id` for all its states.
- after the board takes such a message, the server waits for a board reply showing an empty queue (the target has collected every event taken so far) and answers `{"t":"ok","for":"kbd","id":N,"queued":0}`. after 1s without an empty queue, `queued` holds the count still waiting. the wait runs beside the send queue and holds up no other input.
- every `err` to such a message carries its `id`, except `BAD_MSG` for a bad `id`.
- a version 1 board always reports an empty queue, so there the answer only says the board took the event.
