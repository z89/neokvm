package video

import (
	"errors"
	"sync"
)

// ErrCardBusy is returned while another capture card action holds the gate.
var ErrCardBusy = errors.New("another capture card action is running, wait for it to finish")

// CardGate lets one capture card action run at a time across handlers. A USB
// socket restart during a screen replug would remove the chip's control
// interface between the low and the high write and leave the screen unplugged.
// A nil gate allows everything.
type CardGate struct{ mu sync.Mutex }

func (g *CardGate) enter() bool { return g == nil || g.mu.TryLock() }

func (g *CardGate) leave() {
	if g != nil {
		g.mu.Unlock()
	}
}
