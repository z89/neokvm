# keys board serial protocol, version 2

the keys board (an RP2040-Zero) is the target's USB keyboard and mouse. the KVM side (the relay on the Pi 3) drives it over a serial byte stream. this is the contract between `firmware/keys` and the go client `internal/keysproto`, both tested against section 8. version 2 (firmware 0.2) added the event queue and the `queued` reply field, which version 1 (firmware 0.1) lacks.

the carrier is UART0 (GP0 transmit, GP1 receive), 115200 baud, 8 data bits, no parity, 1 stop bit, 3.3V, no flow control. the protocol does not depend on it.

## 1. frames

a frame before encoding.

| offset | size | field |
|---|---|---|
| 0 | 1 | `type` |
| 1 | 1 | `seq` |
| 2 | 0 to 28 | `payload` |
| end | 2 | `crc`, low byte first |

- `crc` is CRC-16/CCITT-FALSE (polynomial 0x1021, start value 0xFFFF, no reflection, no final XOR) over `type`, `seq` and `payload`. the check value for the ASCII text `123456789` is 0x29B1.
- multi-byte fields are little-endian.
- the frame is COBS encoded and ends with one 0x00, which never appears inside it.
- a frame is at most 32 bytes before encoding. a receiver holding more than 40 bytes without a 0x00 drops them and waits for the next 0x00.
- a bad COBS code, length or `crc`, or an unknown `type`, gets no reply.

## 2. exchange

- stop and wait. the KVM side sends one request and waits for its reply. the board sends only replies, exactly one per request (`type` 0x80, same `seq`), within 5ms of the end of the request.
- with no reply within 20ms the KVM side resends the same frame and `seq`, up to 3 more times, then reports a link fault and starts again with HELLO.
- `seq` goes up by 1 (wrapping at 256) for each new request.
- duplicate rule. the board remembers the `seq` and reply of the last request it accepted, whatever the status. a request with that `seq` is not applied again and gets the stored reply, so a repeated MOUSE_REL or WHEEL is safe. HELLO is always applied, whatever its `seq`, and becomes the remembered request.
- heartbeat. the KVM side sends PING after 100ms with nothing sent.
- silence rule (guard rule G-2). after 500ms with no valid frame the board releases every key, mouse button, media key and system key, drops the queued events and sets `TIMED_OUT`. it sends nothing more to the target until a new request asks for it.

## 3. requests

| `type` | name | payload | meaning |
|---|---|---|---|
| 0x01 | PING | none | heartbeat, the reply carries the state |
| 0x02 | HELLO | none | new session. empties the queue, releases everything, sets mouse mode to relative, clears `FRESH` and `TIMED_OUT`. does not change the USB layout |
| 0x10 | KEYBOARD | `mods` (1), `keys` (6) | the full keyboard state. `mods` is the USB HID modifier byte, `keys` holds up to six HID keyboard usage codes, 0x00 for an empty place |
| 0x11 | MOUSE_BUTTONS | `buttons` (1) | the full button state. bit 0 left, 1 right, 2 middle, 3 back, 4 forward. bits 5 to 7 must be 0 |
| 0x12 | MOUSE_ABS | `x` (u16), `y` (u16) | pointer position, each 0 to 32767 across the whole screen |
| 0x13 | MOUSE_REL | `dx` (i16), `dy` (i16) | pointer movement, split by the board into steps of at most 127 per USB report |
| 0x14 | WHEEL | `v` (i8), `h` (i8) | scroll steps, vertical and horizontal |
| 0x15 | CONSUMER | `usage` (u16) | media key held, a Consumer page usage. 0 releases it |
| 0x16 | MOUSE_MODE | `mode` (1) | 0 relative, 1 absolute. releases the mouse buttons first. buttons and wheel go out on the mouse of the active mode |
| 0x20 | GUARDED | `action` (1), `arg` (1), `inv` (1) | a named action from section 5. `inv` must equal `action` XOR 0xFF |
| 0x30 | USB_LAYOUT | `layout` (1) | 0 full, 1 simple (section 6). a change releases everything and makes the board leave the USB bus for 1s and come back |
| 0x31 | USB_RECONNECT | none | releases everything, leaves the USB bus for 1s and comes back |
| 0x3F | UPDATE_MODE | reserved | answered UNSUPPORTED |

rules for the input requests 0x10 to 0x16.

- BAD_ARG covers a wrong payload length, a `keys` value of 0x01 to 0x03 or 0xE0 and above, a `buttons` bit 5 to 7 set, an `x` or `y` above 32767 and an unknown `mode`.
- MOUSE_ABS, MOUSE_MODE 1 and CONSUMER in the simple layout are answered UNSUPPORTED.
- input is answered NOT_READY while the target has not configured the board or the USB bus is suspended, so it never wakes a sleeping target (guard rule G-1).
- a release request (KEYBOARD with all seven bytes 0, MOUSE_BUTTONS 0, CONSUMER 0) queues like any other event. while a guarded action runs or the target is not ready the queue is empty and it applies at once.
- while a guarded action runs, everything but PING, HELLO and a release request is answered BUSY. HELLO ends the action and releases everything. a release request is answered OK and clears the stored state, and the action releases its own keys at the end of its hold.
- a USB bus reset or reconfiguration by the target empties the queue and releases everything.
- in absolute mode the absolute mouse sends nothing until a MOUSE_ABS has set a position in that mode, so a click never lands at 0,0.

order of checks. the board answers with the first step that applies. any answer from this table other than OK changes nothing.

| step | test | answer |
|---|---|---|
| 1 | wrong payload length or a value outside its range | BAD_ARG |
| 2 | release request (KEYBOARD all 0, MOUSE_BUTTONS 0, CONSUMER 0) | skips steps 3 to 7. OK, or BUSY at step 8 when the queue has no room |
| 3 | blocked by section 4 | BLOCKED |
| 4 | a guarded action is running | BUSY |
| 5 | not available in the simple layout | UNSUPPORTED |
| 6 | MOUSE_ABS in relative mode or MOUSE_REL in absolute mode | BAD_ARG |
| 7 | target not configured or bus suspended | NOT_READY |
| 8 | MOUSE_MODE while `queued` is not 0, or no room in the queue | BUSY |

PING, HELLO, GUARDED, USB_LAYOUT and USB_RECONNECT with a wrong payload length are answered BAD_ARG (such a HELLO is not applied). GUARDED checks BAD_ARG, then BUSY, then UNSUPPORTED, then NOT_READY.

event queue. KEYBOARD, MOUSE_BUTTONS, MOUSE_ABS, MOUSE_REL, WHEEL and CONSUMER are events, kept in a first in, first out queue of 64 places.

- OK means the event has its place in the queue. the oldest event is applied only once the target has collected every report of all earlier events on every interface, so each keyboard, button and media key state reaches the target as its own report, in order, however slowly it collects.
- only movement merges, and only into the newest waiting event. MOUSE_REL adds to a waiting MOUSE_REL, WHEEL to a waiting WHEEL, and MOUSE_ABS replaces a waiting MOUSE_ABS. sums are held within plus and minus 262143. a merge is answered OK and takes no new place. nothing else is merged, reordered or overwritten.
- MOUSE_MODE and GUARDED are not queued. they are answered BUSY until `queued` is 0, so they keep their place in the order.
- HELLO, the silence rule, a USB_LAYOUT change, USB_RECONNECT and a target that is not ready (bus reset, new configuration, not configured, bus suspended) empty the queue and drop its events.
- stall rule. an interface with a report the target has not collected holds the queue back. after 250ms with nothing collected from it, it stops holding the queue and carries only the latest state, until the target collects from it again.
- `queued` in the reply is the number of waiting events, plus 1 while the target has not collected a report the board has for it (an applied event or a release), held at 255. an interface under the stall rule does not count. `queued` 0 means the target has collected everything accepted so far.

## 4. blocked input (guard rule G-1)

a blocked KEYBOARD or CONSUMER request is answered BLOCKED and the state from before stays. KEYBOARD is blocked when the requested state holds any of these.

| case | test |
|---|---|
| Control + Alt + Delete | `mods` has bit 0 or 4 (Control), and bit 2 or 6 (Alt), and `keys` holds 0x4C (Delete) or 0x63 (keypad Delete) |
| SysRq | `mods` has bit 2 or 6 (Alt), and `keys` holds 0x46 (Print Screen) |
| power key | `keys` holds 0x66 (Keyboard Power) |

CONSUMER is blocked for the usages 0x30 to 0x34 (Power, Reset, Sleep, Sleep After, Sleep Mode). only GUARDED can set a System Control key (power down, sleep, wake up).

## 5. guarded actions

the KVM side sends GUARDED only after the person confirmed the action on the page. the board presses, holds for 100ms and releases by itself, so nothing can stay held. the reply goes out when the action starts, with `BUSY` set until it ends. the hold counts from when the press report goes out to the target. a press that cannot go out within 100ms is dropped and ends the action. action 2 keeps `BUSY` set for 100ms.

| `action` | name | what the board does | `arg` |
|---|---|---|---|
| 1 | Control + Alt + Delete | left Control, left Alt and Delete together | 0 |
| 2 | USB wake | USB remote wake signal. answered NOT_READY unless the bus is suspended and the target has allowed wake | 0 |
| 3 | system power key | System Control usage 0x81 | 0 |
| 4 | system sleep key | System Control usage 0x82 | 0 |
| 5 | system wake key | System Control usage 0x83 | 0 |
| 6 | SysRq | left Alt, Print Screen and the key in `arg` together | a HID keyboard usage 0x04 to 0x27 |

- the board releases the keyboard before actions 1 and 6.
- an unknown `action`, a wrong `inv` or a wrong `arg` is answered BAD_ARG. actions 3 to 5 are answered UNSUPPORTED in the simple layout. actions 1 and 3 to 6 are answered NOT_READY when the target has not configured the board or the bus is suspended.

## 6. USB side

| layout | interfaces |
|---|---|
| full (0), the default at start | 0 boot keyboard, 1 boot mouse (relative), 2 absolute mouse, 3 extras |
| simple (1) | 0 boot keyboard, 1 boot mouse (relative) |

- keyboard. interface class HID, subclass 1 (boot), protocol 1. an 8 byte input report with no report ID (modifiers, reserved, six keys) and a 1 byte output report for the lock lights. the board honours SET_PROTOCOL, GET_PROTOCOL, SET_IDLE, GET_REPORT and SET_REPORT. polled every 1ms.
- relative mouse. subclass 1 (boot), protocol 2. report with no report ID, buttons (5 bits), x (i8), y (i8), wheel (i8), pan (i8). the first three bytes match the boot mouse format. polled every 1ms.
- absolute mouse. subclass 0. report of buttons (5 bits), x (u16, 0 to 32767), y (u16, 0 to 32767), wheel (i8), pan (i8). usage Generic Desktop Mouse with absolute X and Y. polled every 1ms.
- extras. subclass 0. report ID 1 carries one Consumer usage (u16), report ID 2 carries System Control power down, sleep and wake up as 3 bits. polled every 10ms.
- device. USB 2.0 full speed, self powered, remote wake offered, no serial or storage interface. proof of concept IDs are vendor 0x1209, product 0x0001 for the full layout and 0x0002 for the simple layout. a product needs its own IDs.
- the board draws no power from the target and cannot sense its 5V line. not configured and with no bus reset for 5s, it leaves the bus for 1s, comes back, and repeats (rule K-4).
- a hardware watchdog restarts the board after a 1s hang. after any start the board sends nothing to the target until asked (guard rule G-2) and sets `FRESH`.

## 7. reply

the reply has `type` 0x80, the `seq` of the request, then this payload.

| offset | size | field |
|---|---|---|
| 0 | 1 | `status` |
| 1 | 1 | `flags` |
| 2 | 1 | `leds` |
| 3 | 1 | `sof_age` |
| 4 | 1 | `queued` |
| 5 | 3 | only in the reply to HELLO, protocol version (2), firmware major, firmware minor |

| `status` | name | meaning |
|---|---|---|
| 0 | OK | applied |
| 1 | BLOCKED | refused by section 4, nothing changed |
| 2 | BAD_ARG | malformed or not allowed in this mode, nothing changed |
| 3 | UNSUPPORTED | not available in this layout or version |
| 4 | NOT_READY | target not configured or bus suspended, nothing changed |
| 5 | BUSY | a guarded action is running, the queue has no room, or the request needs `queued` 0. nothing changed, send it again shortly as a new request (a new `seq`) |

| `flags` bit | name | set when |
|---|---|---|
| 0 | CONFIGURED | the target has configured the board |
| 1 | SUSPENDED | the USB bus is suspended |
| 2 | WAKE_ALLOWED | the target has allowed remote wake |
| 3 | KBD_BOOT | the target put the keyboard in boot protocol |
| 4 | FRESH | no HELLO since the board started |
| 5 | SIMPLE | the simple layout is active |
| 6 | TIMED_OUT | the silence rule fired since the last HELLO |
| 7 | BUSY | a guarded action is running |

- `leds` is the last lock light report from the target. bit 0 Num Lock, 1 Caps Lock, 2 Scroll Lock, 3 Compose, 4 Kana.
- `sof_age` is the time since the board last saw the USB frame counter change, in units of 10ms, held at 255. a running target keeps it at 0 or 1 (rule K-5).
- `queued` is described in section 3 (event queue). flags and fields describe the state after the request was handled.
- a version 1 board sends a reply of 4 bytes (7 for HELLO) without `queued`.

## 8. test frames

each row gives the frame before encoding and the bytes on the wire. both sides must produce and accept exactly these.

| frame | before encoding | on the wire |
|---|---|---|
| HELLO seq 0 | `02 00 6d 7b` | `02 02 03 6d 7b 00` |
| PING seq 1 | `01 01 1f 3e` | `05 01 01 1f 3e 00` |
| KEYBOARD seq 2, left Shift + usage 0x04 | `10 02 02 04 00 00 00 00 00 68 a2` | `05 10 02 02 04 01 01 01 01 03 68 a2 00` |
| KEYBOARD seq 3, left Control + left Alt + Delete (must be answered BLOCKED) | `10 03 05 4c 00 00 00 00 00 ad 9b` | `05 10 03 05 4c 01 01 01 01 03 ad 9b 00` |
| MOUSE_ABS seq 4, x 16384 y 8192 | `12 04 00 40 00 20 1d 2f` | `03 12 04 02 40 04 20 1d 2f 00` |
| MOUSE_REL seq 5, dx -300 dy 5 | `13 05 d4 fe 05 00 77 9c` | `06 13 05 d4 fe 05 03 77 9c 00` |
| GUARDED seq 6, action 1, arg 0 | `20 06 01 00 fe c0 07` | `04 20 06 01 04 fe c0 07 00` |
| REPLY to seq 2, OK, CONFIGURED, Caps Lock, sof_age 0, queued 1 | `80 02 00 01 02 00 01 82 d9` | `03 80 02 03 01 02 04 01 82 d9 00` |
| REPLY to seq 3, BLOCKED, CONFIGURED, leds 0, sof_age 0, queued 0 | `80 03 01 01 00 00 00 32 48` | `05 80 03 01 01 01 01 03 32 48 00` |
| REPLY to HELLO seq 0, OK, CONFIGURED, leds 0, sof_age 0, queued 0, protocol 2, firmware 0.2 | `80 00 00 01 00 00 00 02 00 02 4e f3` | `02 80 01 02 01 01 01 02 02 04 02 4e f3 00` |

## 9. key event order and timing (sender side)

the board takes full keyboard states. the sender orders and paces them, in `internal/keysproto/sequence.go`. the model and the three timings follow PiKVM.

- one key event per state. two neighbouring states differ by one key or one modifier bit.
- typed and pasted text. a modifier such as Shift goes down as its own event before the key that needs it, stays down while following characters need it, and comes up as its own event when one does not. each character is key down, then key up, and the last state has every key up.
- shortcuts. modifiers then keys go down in the order written, one event each, and come up in reverse order.
- the guard check runs over every state of a sequence before the first is sent, and a sequence with one blocked state sends nothing.
- live typing from a page adds no pause and forwards each press and release as it arrives.

| case | pause before every key event | in `keysctl` |
|---|---|---|
| typed and pasted text, default | 0 | `type` |
| typed and pasted text, slow option | 20ms | `type --slow` |
| shortcut | 50ms | `key` |
| custom | 0 to 5s | `--key-delay` |

- flow control. on BUSY the sender resends the request as a new request after 2ms, for up to 2s, then reports the failure. a sender that keeps running starts again with HELLO.
- end of a sequence. the sender keeps the heartbeat going until a reply shows `queued` 0, for up to 5s. only then has the target collected the whole sequence. a sender that stops earlier loses what is still waiting when the silence rule fires.
- every state reaches the target at any pause, including 0. the slow option is for a target whose own software misses keys that follow too quickly.
