package serialhub

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

// ServeHTTP upgrades to a websocket. Binary frames carry raw serial bytes in
// both directions. Text frames carry JSON control messages: the client sends
// {"type":"arm"}, {"type":"disarm"} or {"type":"reopen"}, the server sends
// {"type":"state",...}. The library's default same-origin check stays on.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := NewClient()
	if err := h.Join(c); err != nil {
		conn.Close(websocket.StatusGoingAway, "server stopping")
		return
	}
	defer h.Leave(c)

	go func() {
		defer cancel()
		for {
			select {
			case m := <-c.Out():
				typ := websocket.MessageText
				if m.Binary {
					typ = websocket.MessageBinary
				}
				wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
				err := conn.Write(wctx, typ, m.Data)
				wcancel()
				if err != nil {
					conn.CloseNow()
					return
				}
			case <-c.Done():
				conn.Close(websocket.StatusGoingAway, "dropped by server")
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		switch typ {
		case websocket.MessageBinary:
			h.Input(c, data)
		case websocket.MessageText:
			var m struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			switch m.Type {
			case "arm":
				h.SetArmed(c, true)
			case "disarm":
				h.SetArmed(c, false)
			case "reopen":
				h.Reopen(c)
			}
		}
	}
}
