//go:build !linux

package keysproto

import (
	"errors"
	"io"
)

// ErrPortBusy means another program holds an exclusive lock on the device.
var ErrPortBusy = errors.New("keysproto: serial device in use by another program")

// OpenSerial is only available on linux.
func OpenSerial(path string) (io.ReadWriteCloser, error) {
	return nil, errors.New("keysproto: serial ports are only supported on linux")
}
