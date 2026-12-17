//go:build linux

package capchip

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ioctl request numbers for a 9 byte HID feature report:
// _IOC(_IOC_READ|_IOC_WRITE, 'H', nr, 9).
const (
	hidiocSFeature9 = 0xC0094806 // HIDIOCSFEATURE(9)
	hidiocGFeature9 = 0xC0094807 // HIDIOCGFEATURE(9)
)

// HIDRaw is a Transport on a Linux hidraw device node.
type HIDRaw struct {
	f *os.File
}

// Open opens the hidraw node at path and takes an exclusive lock, so two
// programs cannot mix their commands.
func Open(path string) (*HIDRaw, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("permission denied: no read and write access to %s", path)
		}
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s is in use by another program", path)
	}
	return &HIDRaw{f: f}, nil
}

// Close releases the device.
func (h *HIDRaw) Close() error { return h.f.Close() }

func (h *HIDRaw) ioctl(req uintptr, buf *[9]byte) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, h.f.Fd(), req, uintptr(unsafe.Pointer(buf)))
	if errno != 0 {
		return errno
	}
	return nil
}

// Exchange sends out as feature report 0 and reads feature report 0 back.
// Byte 0 of each buffer is the report number, which the kernel does not put
// on the wire for a device without report numbers.
func (h *HIDRaw) Exchange(out [8]byte) ([8]byte, error) {
	var res [8]byte
	var buf [9]byte
	copy(buf[1:], out[:])
	if err := h.ioctl(hidiocSFeature9, &buf); err != nil {
		return res, fmt.Errorf("send command: %w", err)
	}
	var in [9]byte
	if err := h.ioctl(hidiocGFeature9, &in); err != nil {
		return res, fmt.Errorf("read answer: %w", err)
	}
	copy(res[:], in[1:])
	return res, nil
}
