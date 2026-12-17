# JetKVM

JetKVM is a small KVM over IP built on a Rockchip RV1106G3, with open source software and a list price of $103 USD. this note covers the 2026 hardware revision with a microSD slot and its PoE variant, on app 0.5.11 and system image 0.2.8, checked 2026-12-07.

| area | what it has |
| --- | --- |
| core hardware | a Rockchip RV1106G3 SoC, single Cortex-A7 (1.2GHz, unverified), 256MB DDR3L, replaceable 32GB microSD (soldered eMMC on the original revision), hardware watchdog, RTC |
| power input and board extras | 5V 1A over USB-C or 5V from an extension, PoE variant powered by Ethernet (class not stated), front touchscreen with IP, MAC, USB and HDMI status, pin-hole reset button, 10 to 35°C operating |
| video capture | one HDMI input, Toshiba TC358743 over 4-lane CSI-2, 1920x1080 at 60fps, 120Hz as a 1280x720 mode, 3840x2160 at 60fps only through OS Services on the host (experimental) |
| encoding and streaming | hardware H.264 and H.265, VBR with a keyframe every 10s, WebRTC to the browser, 30 to 60ms claimed and about 80 to 100ms measured on a LAN (2024 pre-release firmware, unverified) |
| EDID, audio and HDMI out | EDID presets and custom hex EDID, display unplugs from the host when no one is connected, host audio through a UAC1 gadget (experimental, off by default), no HDMI output, browser OCR to copy text |
| keyboard and mouse | USB-C to the host at USB 2.0, keyboard that works in BIOS, absolute and relative mouse, wake from S3, keyboard LED sync, 19 layouts plus 2 in 0.5.11, paste as keystrokes, up to 25 macros, jiggler |
| other USB functions | USB serial and UAC1 audio gadgets, per-function toggles, editable USB IDs, no USB network gadget, clipboard sync and file transfer only with OS Services (experimental) |
| virtual media | ISO and IMG as CD/DVD or USB disk, upload over the local network, mount from a URL with HTTP range requests or download to storage, one image at a time |
| power control | wake-on-LAN built in, ATX Extension Board for power, long press and reset with power and HDD LED state, DC Power Control Extension for switching and metering, MQTT power control for Home Assistant, no free GPIO |
| serial and extension ports | one UART extension port (5-pin, RJ-12 on the original) at 115200 8N1, one extension active at a time, RS-232 Serial Console Extension (discontinued), CDC-ACM serial gadget for the host, debug console on USB-C SBU pins |
| network | one RJ45 port at 100Mbps, no Wi-Fi, PoE on the PoE variant, no mobile modem, IPv4 and IPv6 (SLAAC, DHCPv6 or static), mDNS and DNS-SD, NTP time sync, works offline on a LAN |
| remote access | web UI served by the device, WebRTC for video, input and data, optional JetKVM Cloud with Google sign-in, self-hostable cloud-api, MQTT with Home Assistant, Prometheus metrics, no VNC, IPMI or Redfish |
| VPN and tunnels | Tailscale or Headscale through an SSH install script (not built in), reverse proxy with WebSockets, STUN and a Cloudflare TURN relay for cloud sessions |
| security | one optional password and no user accounts, 7 day session, one browser at a time, IP lockout after 5 wrong passwords, no local 2FA, HTTP by default with optional HTTPS, WebRTC DTLS and SRTP always |
| updates and hardening | OpenPGP signed stable updates checked on the device, SSH off by default and key-only in Developer Mode, no documented secure boot, disk encryption or read-only root, security updates to at least 2032-12-31 |
| software | linux with Buildroot and BusyBox, go controller with a C layer, React web UI, kvm and cloud-api under GPL-2.0, OS Services under MIT, OTA updates on by default, microSD recovery image, custom firmware builds |
| multi-host switching | one host per device, no built-in switch, external KVM switches untested, serial quick buttons can switch one (needs the discontinued Serial Console Extension), cloud dashboard lists several devices |
| hardware openness | no schematics or board files, STEP case models, device tree and extension port pinout published, extension firmware public C on the Pico SDK, Luckfox PicoKVM and LeafKVM run forked software (unverified) |
| internal components | a Rockchip RV1106G3 with built-in USB 2.0 device controller and Ethernet MAC, Toshiba TC358743, Sitronix ST7789V display, FocalTech FT5x06 touch, AT24C02 EEPROM, RP2040 and TI INA219 on the extension boards |

## limits

- hardware capture tops out at 1080p, 4K only through OS Services on the host
- OS Services and audio are experimental, audio is off by default
- linux browsers get no H.265
- 100Mbps Ethernet and no Wi-Fi
- one local password, one browser session, no roles, no local 2FA, no LDAP
- HTTP by default, and behind a port 80 proxy the login cookie lacks the Secure flag
- cloud sign-in with a Google account only
- Tailscale needs SSH and a script and does not update itself
- one virtual media image at a time, uploads over the local network only
- one extension active at a time, no OTA updates for extensions
- the Serial Console Extension is discontinued
- paste types keystrokes and skips characters the layout cannot type
- manual and pre-release installs skip signature checks
- anyone with physical access can flash firmware over USB
- no HDMI loop-out
- no VNC, IPMI or Redfish, a public HTTP API exists on the dev branch only
- about 80 to 100ms latency measured on a LAN (2024 pre-release firmware)
- widths not aligned to 16, such as 1366, can shear
- a WebKit bug in Safari 26 may block the first connection by IP address

## sources

- https://jetkvm.com/jetkvm
- https://jetkvm.com/blog/new-internals-new-ports-price-update
- https://jetkvm.com/docs/devices/jetkvm
- https://www.cnx-software.com/2025/03/21/jetkvm-a-69-kvm-over-ip-solution-with-open-source-software/
- https://raw.githubusercontent.com/jetkvm/rv1106-system/dev/sysdrv/source/kernel/arch/arm/boot/dts/rv1106-jetkvm-v2.dtsi
- https://raw.githubusercontent.com/jetkvm/rv1106-system/dev/project/cfg/BoardConfig_IPC/BoardConfig-EMMC-NONE-RV1106_JETKVM_V2.mk
- https://github.com/jetkvm/kvm
- https://github.com/jetkvm
- https://jetkvm.com/docs/networking/firewall
- https://jetkvm.com/docs/advanced-usage/factory-reset-microsd
- https://jetkvm.com/os-services
- https://jetkvm.com/docs/using-jetkvm/video
- https://jetkvm.com/docs/using-jetkvm/video-troubleshooting
- https://jetkvm.com/changelog/jetkvm-0.3.8
- https://jetkvm.com/changelog/jetkvm-0.5.4
- https://jetkvm.com/changelog/jetkvm-0.5.5
- https://jetkvm.com/changelog/jetkvm-0.5.8
- https://jetkvm.com/changelog/jetkvm-0.5.9
- https://jetkvm.com/changelog/jetkvm-0.5.11
- https://www.jeffgeerling.com/blog/2024/jetkvm-tiny-ip-kvm-thats-not-apple-watch/
- https://www.jeffgeerling.com/blog/2026/i-tested-every-ip-kvm/
- https://jetkvm.com/docs/peripheral-devices/keyboard-and-mouse
- https://jetkvm.com/docs/peripheral-devices/mount-drive
- https://jetkvm.com/docs/using-jetkvm/wake-on-lan
- https://jetkvm.com/docs/extensions/serial-console
- https://github.com/jetkvm/atx-extension-firmware
- https://github.com/jetkvm/dc-extension-firmware
- https://jetkvm.com/docs/networking/home-assistant
- https://jetkvm.com/docs/networking/jetkvm-cloud
- https://jetkvm.com/docs/networking/tailscale
- https://jetkvm.com/docs/networking/reverse-proxy
- https://jetkvm.com/docs/getting-started/faq
- https://jetkvm.com/docs/using-jetkvm/password
- https://jetkvm.com/docs/advanced-usage/security
- https://jetkvm.com/docs/advanced-usage/developing
- https://jetkvm.com/docs/advanced-usage/ota-updates
