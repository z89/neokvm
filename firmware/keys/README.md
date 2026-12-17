# keys board firmware

firmware for the Waveshare RP2040-Zero that acts as the target's USB keyboard and mouse. it implements the board side of `docs/keys-protocol.md` over UART0 (GP0 transmit, GP1 receive, 115200 8N1).

- `core/` holds the portable protocol and state machine, with no SDK code.
- `src/` holds the Pico port (UART, tinyusb descriptors and callbacks, watchdog).
- `test/` holds native tests that run the core against a fake port.

## build

needs `arm-none-eabi-gcc`, cmake and ninja. the Pico SDK is not part of this repository, so fetch release 2.3.1 with its tinyusb submodule first. run everything from the repository root.

```sh
git clone --branch 2.3.1 --depth 1 https://github.com/raspberrypi/pico-sdk firmware/.deps/pico-sdk
git -C firmware/.deps/pico-sdk submodule update --init --depth 1 lib/tinyusb
cmake -S firmware/keys -B firmware/keys/build -G Ninja \
  -DPICO_SDK_PATH="$PWD/firmware/.deps/pico-sdk" -DPICO_BOARD=waveshare_rp2040_zero
ninja -C firmware/keys/build
```

the image is `firmware/keys/build/keys.uf2`. the USB IDs in `src/usb_descriptors.h` (`1209:0001` and `1209:0002`) are pid.codes placeholders for private development. a board built for other people needs its own ID.

## test

`make -C firmware/keys/test` builds the tests with the host `cc` and prints `PASS` when every check holds. `make -C firmware/keys/test sim` builds `out/keys_sim`, the same core behind a pseudo terminal, and `test/interop.py` runs the go tool against it. with `KEYS_SIM_POLL_MS=8` set, the model target collects one report per interface every 8ms, which shows the event queue at work.

`sh firmware/keys/test/viewer.sh` shows every event the board sends to a linux computer and keeps those events away from its desktop. it refuses to start when the board is not plugged in and ends by itself after 10 minutes (or a given time such as `30m`). always start the viewer through this script, since a bare `libinput debug-events --grab` with no `--device` takes every keyboard and mouse of the computer and no key can stop it.

## flash

the board's 5V pin is joined to its USB-C 5V line with no diode. while the wire from Pi 3 pin 4 is on the board, use only a three-wire lead (D-, D+ and GND, no 5V) in the board's USB-C socket. an ordinary USB lead would join the Pi 3 supply and the computer's USB supply.

with the board wired to the Pi 3 (tested with firmware 0.2), flash it this way.

1. leave the Pi 3 on and every wire in place. plug the three-wire lead from the board into the computer.
2. hold BOOT, press and let go of RESET, then let go of BOOT. the board shows up as a drive named `RPI-RP2`.
3. copy `keys.uf2` onto that drive. the board restarts by itself.

with a bare board, or when the drive does not appear.

1. switch the Pi 3 off and remove the wire from Pi 3 pin 4.
2. hold BOOT and plug an ordinary USB lead into the computer. the board shows up as `RPI-RP2`.
3. copy `keys.uf2` onto that drive. the board restarts by itself.
4. unplug the USB lead, put the pin 4 wire back and switch the Pi 3 on.
