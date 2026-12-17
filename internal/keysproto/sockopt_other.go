//go:build !linux

package keysproto

import (
	"net"
	"time"
)

// setUserTimeout does nothing where TCP_USER_TIMEOUT does not exist.
func setUserTimeout(c *net.TCPConn, d time.Duration) error { return nil }
