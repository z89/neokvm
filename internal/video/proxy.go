package video

import (
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
)

// advanceHeader marks an upstream request whose viewer asked for early
// headers.
const advanceHeader = "X-Neokvm-Advance"

// NewProxy returns a handler that forwards /video/stream and /video/snapshot
// to /stream and /snapshot on the upstream, flushing every write at once so
// the MJPEG stream is never buffered. A viewer that cannot keep up is sent
// the newest picture only, and its connection gets a small send buffer.
// With a meter, the pictures sent on a stream asked for with an id are
// counted. A stream asked for with advance_headers=1 gets the headers of
// the next part right behind every picture.
func NewProxy(upstream *url.URL, m *Meter) http.Handler {
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			switch pr.In.URL.Path {
			case "/video/stream":
				pr.Out.URL.Path = "/stream"
			case "/video/snapshot":
				pr.Out.URL.Path = "/snapshot"
			}
			pr.Out.URL.RawPath = ""
			// The upstream always sends plain parts; early headers are
			// made here, after the newest-only stage.
			if q := pr.Out.URL.Query(); q.Get("advance_headers") == "1" {
				q.Del("advance_headers")
				pr.Out.URL.RawQuery = q.Encode()
				pr.Out.Header.Set(advanceHeader, "1")
			}
			pr.Out.Host = upstream.Host
		},
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if resp.Request.URL.Path != "/stream" || resp.StatusCode != http.StatusOK {
				return nil
			}
			boundary := ""
			if resp.Request.Header.Get(advanceHeader) != "" {
				if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err == nil {
					boundary = params["boundary"]
				}
			}
			resp.Body = newLatest(resp.Body, boundary)
			if m != nil {
				resp.Body = m.wrap(resp.Body, resp.Request.URL.Query().Get("id"), resp.Header.Get("Content-Type"))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "video not available: "+err.Error(), http.StatusBadGateway)
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /video/stream", func(w http.ResponseWriter, r *http.Request) {
		shortQueue(r)
		rp.ServeHTTP(w, r)
	})
	mux.Handle("GET /video/snapshot", rp)
	return mux
}
