//go:build !linux

package capchip

import "errors"

// HIDRaw is only available on Linux.
type HIDRaw struct{}

// Open always fails outside Linux.
func Open(path string) (*HIDRaw, error) {
	return nil, errors.New("capchip: hidraw access needs Linux")
}

// Close does nothing.
func (h *HIDRaw) Close() error { return nil }

// Exchange always fails outside Linux.
func (h *HIDRaw) Exchange(out [8]byte) ([8]byte, error) {
	return [8]byte{}, errors.New("capchip: hidraw access needs Linux")
}
