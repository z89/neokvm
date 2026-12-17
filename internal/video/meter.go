package video

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

// AskHold is how long after the last question the meter keeps counting.
// With no page asking, the stream passes through uncounted.
const AskHold = 3 * time.Second

// Meter counts the pictures sent to each viewer of the stream, so a page
// can show the frames per second it is really sent. A viewer names itself
// with the id query parameter of /video/stream.
type Meter struct {
	mu     sync.Mutex
	counts map[string]*atomic.Int64
	asked  atomic.Int64
	start  time.Time
}

// NewMeter returns an empty meter.
func NewMeter() *Meter {
	return &Meter{counts: map[string]*atomic.Int64{}, start: time.Now()}
}

// Frames returns the pictures counted for id so far and whether a stream
// with that id is open. Asking keeps the count running for AskHold.
func (m *Meter) Frames(id string) (int64, bool) {
	m.asked.Store(time.Now().UnixNano())
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.counts[id]
	if !ok {
		return 0, false
	}
	return c.Load(), true
}

func (m *Meter) wanted() bool {
	return time.Since(time.Unix(0, m.asked.Load())) < AskHold
}

// wrap counts the parts of a multipart stream body for id.
func (m *Meter) wrap(body io.ReadCloser, id, contentType string) io.ReadCloser {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil || params["boundary"] == "" || id == "" || len(id) > 32 {
		return body
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.counts) >= 64 {
		return body
	}
	c := &atomic.Int64{}
	m.counts[id] = c
	return &countBody{ReadCloser: body, m: m, id: id, n: c, mark: []byte("--" + params["boundary"])}
}

type countBody struct {
	io.ReadCloser
	m    *Meter
	id   string
	n    *atomic.Int64
	mark []byte
	tail []byte // end of the data seen so far, shorter than mark
}

func (b *countBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		if b.m.wanted() {
			b.scan(p[:n])
		} else {
			b.tail = b.tail[:0]
		}
	}
	return n, err
}

// scan counts the marks in p, and those that began in an earlier read.
func (b *countBody) scan(p []byte) {
	keep := len(b.mark) - 1
	found := bytes.Count(p, b.mark)
	if len(b.tail) > 0 {
		head := p
		if len(head) > keep {
			head = head[:keep]
		}
		found += bytes.Count(append(append([]byte{}, b.tail...), head...), b.mark)
	}
	if found > 0 {
		b.n.Add(int64(found))
	}
	b.tail = append(b.tail, p...)
	if len(b.tail) > keep {
		b.tail = append(b.tail[:0], b.tail[len(b.tail)-keep:]...)
	}
}

func (b *countBody) Close() error {
	b.m.mu.Lock()
	if b.m.counts[b.id] == b.n {
		delete(b.m.counts, b.id)
	}
	b.m.mu.Unlock()
	return b.ReadCloser.Close()
}

// source is the part of ustreamer's /state answer the page shows.
type source struct {
	CapturedFPS *float64 `json:"captured_fps,omitempty"`
	Width       *int     `json:"width,omitempty"`
	Height      *int     `json:"height,omitempty"`
	Online      *bool    `json:"online,omitempty"`
}

func readSource(c *http.Client, upstream *url.URL) *source {
	resp, err := c.Get(upstream.JoinPath("/state").String())
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var st struct {
		Result struct {
			Source struct {
				Resolution struct {
					Width  *int `json:"width"`
					Height *int `json:"height"`
				} `json:"resolution"`
				Online      *bool    `json:"online"`
				CapturedFPS *float64 `json:"captured_fps"`
			} `json:"source"`
		} `json:"result"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&st) != nil {
		return nil
	}
	s := st.Result.Source
	return &source{CapturedFPS: s.CapturedFPS, Width: s.Resolution.Width, Height: s.Resolution.Height, Online: s.Online}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// StatsHandler answers GET /api/video/stats?id=ID with the pictures sent
// to that viewer so far, the server's clock in milliseconds, the asked
// mode and what ustreamer says the card delivers. The page turns two
// answers into frames per second.
func StatsHandler(sup *Supervisor, m *Meter, upstream *url.URL) http.Handler {
	client := &http.Client{Timeout: 300 * time.Millisecond}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "detail": "use GET"})
			return
		}
		frames, known := m.Frames(r.URL.Query().Get("id"))
		size, fps := sup.Mode()
		writeJSON(w, http.StatusOK, map[string]any{
			"frames": frames, "known": known, "ms": time.Since(m.start).Milliseconds(),
			"size": size, "fps": fps, "source": readSource(client, upstream),
		})
	})
}

// ModeHandler answers GET /api/video/mode with the asked mode and takes a
// new one with POST {"size":"1920x1080","fps":60}.
func ModeHandler(sup *Supervisor) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
		case http.MethodPost:
			var in struct {
				Size string `json:"size"`
				FPS  int    `json:"fps"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 256)).Decode(&in); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "detail": "bad request body"})
				return
			}
			if err := sup.SetMode(in.Size, in.FPS); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "detail": err.Error()})
				return
			}
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "detail": "use GET or POST"})
			return
		}
		size, fps := sup.Mode()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "size": size, "fps": fps})
	})
}
