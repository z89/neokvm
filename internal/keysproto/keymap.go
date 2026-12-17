package keysproto

import (
	"context"
	"log"
	"net"
	"sync"
	"time"
)

// TextMaps maps a layout name to the strokes that type each character on a
// target set to that keyboard layout. Another layout is one more entry.
var TextMaps = map[string]map[rune]Stroke{
	"us": usMap(),
}

func usMap() map[rune]Stroke {
	m := map[rune]Stroke{}
	for i := range 26 {
		m[rune('a'+i)] = Stroke{0, byte(0x04 + i)}
		m[rune('A'+i)] = Stroke{ModLeftShift, byte(0x04 + i)}
	}
	for i, r := range "1234567890" {
		m[r] = Stroke{0, byte(0x1E + i)}
	}
	for i, r := range "!@#$%^&*()" {
		m[r] = Stroke{ModLeftShift, byte(0x1E + i)}
	}
	pairs := []struct {
		plain, shifted rune
		usage          byte
	}{
		{'-', '_', 0x2D}, {'=', '+', 0x2E}, {'[', '{', 0x2F}, {']', '}', 0x30},
		{'\\', '|', 0x31}, {';', ':', 0x33}, {'\'', '"', 0x34}, {'`', '~', 0x35},
		{',', '<', 0x36}, {'.', '>', 0x37}, {'/', '?', 0x38},
	}
	for _, p := range pairs {
		m[p.plain] = Stroke{0, p.usage}
		m[p.shifted] = Stroke{ModLeftShift, p.usage}
	}
	m[' '] = Stroke{0, 0x2C}
	m['\n'] = Stroke{0, 0x28}
	m['\t'] = Stroke{0, 0x2B}
	return m
}

// TextStrokes returns the strokes that type text with the key map m. When a
// character has no key in m it returns nil and the position of that
// character, counted in characters from 0. Otherwise bad is -1.
func TextStrokes(m map[rune]Stroke, text string) (strokes []Stroke, bad int) {
	i := 0
	for _, r := range text {
		st, ok := m[r]
		if !ok {
			return nil, i
		}
		strokes = append(strokes, st)
		i++
	}
	return strokes, -1
}

// BridgeUserTimeout bounds how long data sent to keysbridge may stay
// unacknowledged before the connection is dropped.
const BridgeUserTimeout = 3 * time.Second

var userTimeoutOnce sync.Once

// DialBridge connects to keysbridge at addr, which joins the connection to
// the board's serial port unchanged. NoDelay keeps each frame from waiting.
//
// A dead peer is found through TCP_USER_TIMEOUT (linux only): once sent
// data has gone unacknowledged for BridgeUserTimeout the kernel drops the
// connection and the next read fails. The client sends a PING every 100ms,
// so data is nearly always in flight on this link, and in that state
// keepalive probes are not sent at all; without the user timeout the
// kernel would keep retransmitting for many minutes. Keepalive stays on
// for the rare idle moment. A failed setsockopt is logged once and the
// connection is used anyway.
func DialBridge(ctx context.Context, addr string, timeout time.Duration) (net.Conn, error) {
	d := net.Dialer{
		Timeout:         timeout,
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: 2 * time.Second, Count: 3},
	}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		tc.SetNoDelay(true)
		if err := setUserTimeout(tc, BridgeUserTimeout); err != nil {
			userTimeoutOnce.Do(func() { log.Printf("keysproto: TCP_USER_TIMEOUT not set on the keysbridge connection: %v", err) })
		}
	}
	return conn, nil
}
