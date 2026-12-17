# hardware

neokvm is built from off-the-shelf boards around a small x86 computer. this folder holds the hardware side, a proof of concept on an open bench.

## parts

| part | job | connects to |
| --- | --- | --- |
| KVM host, a fanless x86 mini PC (the drawings call it the zotac, after its maker) | runs `neokvmd` and serves the page | everything below |
| USB HDMI capture card (MS2131 chip) | captures the target's screen | host USB-C, target HDMI output |
| USB to RS232 adapter | serial console to the target | host USB, target serial header |
| Raspberry Pi 3 B | bridge between the host and the small boards | host over one ethernet lead |
| RP2040-Zero, keys board | the target's USB keyboard and mouse | Pi 3 serial pins, target USB through a three-wire lead |
| RP2040-Zero, control board | presses the target's power and reset buttons and reads its power light | Pi 3 USB, target front panel pins through optocouplers |
| Raspberry Pi Zero W | presents a virtual USB drive to the target | Pi 3 over its own Wi-Fi link, target USB through a three-wire lead |
| small OLED display and a temperature sensor | local status | Pi 3 pins, control board |

## state

| function | state |
| --- | --- |
| video capture | working |
| serial console | working |
| keyboard and mouse | working |
| power and reset control | circuit designed, not built |
| virtual drive | boards set up, function not built |
| display and temperature | not built |

## wiring rules

- a board with a USB lead to the target uses a three-wire lead (D-, D+ and ground, no 5V), so it is never powered from two sides.
- the keys board's 5V pin is joined to its USB-C 5V line with no diode. while it is powered from the Pi 3, only a three-wire lead goes into its USB-C socket.
- only the control board drives the power button optocoupler. the target's front panel lines are the only ones that pass through optocouplers. the HDMI, USB and serial leads join the grounds of the KVM and the target.
- the serial link never sends a break.
- two USB host ports are never joined with a plug to plug lead.

## drawings

the drawings are for the planned cased build and were made before the bench build, so some connections differ from the parts table. they still show keyboard and mouse going through the Pi Zero W (the bench build moved that job to the keys board) and the capture card on a USB type A socket. they also refer to a build plan, an enclosure layout sheet and audit notes that are not published.

| sheet | shows |
| --- | --- |
| `drawings/KVM-ELE-001_front-panel-link_revE` | the optocoupler link to the target's front panel pins |
| `drawings/KVM-ELE-002_power-and-serial_revF` | power distribution and the serial link |
| `drawings/KVM-MEC-001_zotac-board_revA` | the host board as measured, for the case cut-outs |
| `drawings/KVM-MEC-003_mounting-plan_revA` | how the boards mount in the case |

each sheet is an SVG with a PNG render beside it.
