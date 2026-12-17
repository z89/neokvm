# PiKVM

PiKVM is a KVM over IP built on a Raspberry Pi compute module, with open source software on Arch Linux ARM. this note covers the PiKVM V4 Plus, listed as the flagship on 2026-12-07, with no newer model announced.

| area | what it has |
| --- | --- |
| core hardware | a Raspberry Pi CM4 Lite with Broadcom BCM2711 (quad-core Cortex-A72 at 1.5GHz), 2GB LPDDR4 with ECC, micro SD for the OS, internal USB 3.0 port for storage, PWM fan |
| power input and board extras | 12V 2A barrel or USB-C 5.1V 3A, peak 24W, idle 3.3W, 128x32 OLED status screen, RTC on a supercapacitor, hardware watchdog, Kensington slot |
| video capture | one HDMI input, Toshiba TC358743 HDMI to CSI-2 bridge, max 1920x1200 at 60Hz, no 2K or 4K, 35 to 50ms end to end at 1080p60 on a LAN |
| encoding and streaming | hardware H.264 and MJPEG, H.264 at 1080p capped at 30fps by default and 60fps with the V4 boost option, WebRTC H.264 by default, Direct H.264 over WebSocket (experimental), legacy MJPEG |
| EDID, audio and HDMI out | editable EDID with presets and display ID import, HDMI audio capture (stereo, up to 48kHz) in WebRTC mode only, two HDMI outputs with passthrough up to 1920x1200 and no scaling, JPEG snapshots, local OCR |
| keyboard and mouse | USB-C OTG port at USB 2.0, keyboard with LED state, absolute and relative mouse (dual mode by default), local keyboard and mouse passthrough, text paste from the web UI, API and VNC, macros, jiggler |
| other USB gadgets | 9 USB endpoints with 5 used by default, optional UAC2 microphone, browser webcam to host up to 1280x720 (early access), USB Ethernet and USB serial gadgets, changeable USB IDs |
| virtual media | virtual CD/DVD or flash drive bootable in BIOS and UEFI, writable flash drive option, remote images over HTTP(S), SMB, NFS, SFTP and NBD, extra drives from the console only, simulated USB replug |
| power control | RJ45 ATX port to an inline ATX board, reads power and HDD LEDs, power, long power and reset presses, wake-on-LAN, GPIO drivers for USB relays, IPMI, Intel AMT, Philips Hue, ANEL and GUDE PDUs |
| serial and extension ports | a Cisco-style RJ45 serial console and a USB-C serial console (one at a time, the device's own login console by default), 2 USB 3.0 ports, internal USB port, mini PCIe with USB lines for LTE or 5G, SIM slot |
| network | one gigabit Ethernet port, CM4 WiFi 802.11ac at 2.4 and 5GHz with Bluetooth 5.0 (external antenna needed), LTE or 5G through mPCIe, all three at once, no PoE (unverified), mDNS off by default |
| remote access | HTML5 web UI over HTTPS, browser terminal, WebRTC through Janus, VNC with TLS and H.264, full HTTP API, IPMI BMC, Redfish, Prometheus metrics, no official cloud service documented (unverified) |
| VPN and tunnels | documented Tailscale, NetBird, port forwarding and reverse proxy setups, Cloudflare Tunnel unofficial |
| security | admin/admin and root/root defaults, several users with no ACL, TOTP 2FA with one shared secret, LDAP, RADIUS, PAM and HTTP auth, self-signed TLS or Let's Encrypt, read-only root, no documented disk encryption |
| software | PiKVM OS on Arch Linux ARM with pacman, kvmd and ustreamer under GPLv3, ucamera webcam component not yet open source, full root and SSH, YAML config, recovery by reflashing the SD card, auth plugins and GPIO drivers |
| multi-host switching | the 4-port PiKVM Switch (V4 Plus only), chains up to 5 units and 20 hosts, one host at a time for video and USB, ATX for all hosts, per-port EDID, 1920x1200 at 60Hz, third-party switches such as ezCoo and TESmart |
| hardware openness | software open source, no V4 Plus schematics or board files found (unverified), DIY builds on Raspberry Pi 2, 3, 4, 5 and Zero 2W, V3 HAT with a published GPIO pinout, STL files for 3D printed cases |
| internal components | a Broadcom BCM2711 on the CM4, Toshiba TC358743 capture chip, VIA VL805 USB 3.0 controller, a USB-PD chip on the OTG port, the RTC chip, ATX switching parts, USB to UART bridge and OLED controller not named |

## limits

- 1920x1200 at 60Hz is the ceiling, no 2K or 4K
- the H.264 stream runs at 30fps until the boost option is on
- direct H.264 is experimental with no audio, MJPEG has no audio and high traffic
- no audio on the HDMI outputs and no passthrough scaling
- no audio and no relative mouse over VNC
- webcam forwarding is early access and may crash the device
- no recording in the web UI
- 9 USB endpoints leave room for 1 to 2 extra devices, and all gadgets share one USB identity
- some Dell OptiPlex and HP EliteDesk UEFI firmware fails with mass storage and HID on one port
- the mPCIe slot is USB only, NVMe will not work
- weak WiFi in the steel case without an external antenna
- immature IPv6 in WebRTC, and the on-boot static IP is IPv4 only
- no per-user permissions, one shared TOTP secret, 2FA does not cover root or SSH
- IPMI keeps passwords in plain text
- no Pi GPIO in the web UI on the V4 Plus
- the ATX board does not work with Apple Macs
- the OS runs from the SD card only
- updates are recommended only with physical access
- the Switch shows one host at a time

## sources

- https://pikvm.org/
- https://pikvm.org/products/
- https://pikvm.org/diy/
- https://docs.pikvm.org/v4/
- https://docs.pikvm.org/v4/v4plus_datasheet.pdf
- https://datasheets.raspberrypi.com/cm4/cm4-product-brief.pdf
- https://docs.pikvm.org/edid/
- https://docs.pikvm.org/faq/
- https://docs.pikvm.org/video/
- https://docs.pikvm.org/latency/
- https://docs.pikvm.org/audio/
- https://docs.pikvm.org/pass/
- https://docs.pikvm.org/auto_snapshots/
- https://docs.pikvm.org/ocr/
- https://docs.pikvm.org/usb/
- https://docs.pikvm.org/mouse/
- https://docs.pikvm.org/usb_pass/
- https://docs.pikvm.org/webui/
- https://docs.pikvm.org/mouse_jiggler/
- https://docs.pikvm.org/camera/
- https://docs.pikvm.org/usb_ethernet/
- https://docs.pikvm.org/usb_serial/
- https://docs.pikvm.org/id/
- https://docs.pikvm.org/msd/
- https://docs.pikvm.org/atx_board/
- https://docs.pikvm.org/wol/
- https://docs.pikvm.org/gpio/
- https://raw.githubusercontent.com/pikvm/kvmd/master/configs/os/boot-config/v4plus-hdmi-rpi4.txt
- https://docs.pikvm.org/modem/
- https://docs.pikvm.org/wifi/
- https://docs.pikvm.org/webrtc_config/
- https://docs.pikvm.org/on_boot_config/
- https://docs.pikvm.org/vnc/
- https://docs.pikvm.org/api/
- https://docs.pikvm.org/ipmi/
- https://docs.pikvm.org/prometheus/
- https://github.com/pikvm/kvmd-cloud
- https://docs.pikvm.org/tailscale/
- https://docs.pikvm.org/netbird/
- https://docs.pikvm.org/port_forwarding/
- https://docs.pikvm.org/reverse_proxy/
- https://docs.pikvm.org/cloudflared/
- https://docs.pikvm.org/auth/
- https://docs.pikvm.org/auth_advanced/
- https://docs.pikvm.org/letsencrypt/
- https://raw.githubusercontent.com/pikvm/kvmd/master/LICENSE
- https://raw.githubusercontent.com/pikvm/ustreamer/master/LICENSE
- https://raw.githubusercontent.com/pikvm/pikvm/master/README.md
- https://docs.pikvm.org/switch/
- https://docs.pikvm.org/switch/switch_datasheet.pdf
- https://docs.pikvm.org/multiport/
- https://github.com/orgs/pikvm/repositories?type=all
- https://docs.pikvm.org/v3/
- https://docs.pikvm.org/3d_printing/
