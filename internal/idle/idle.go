// Package idle cuts HTTP transfers that stop making progress.
package idle

import (
	"io"
	"net/http"
	"time"
)

// Wrap cuts the request when its body stops arriving, or its response stops
// being read, for limit: one stalled client must not hold a connection and
// its buffers forever. The deadline moves forward on every Read and Write,
// so large but steady transfers are never cut.
//
// It replaces r.Body and returns the writer to use, plus a function to call
// when the request is done. A limit of zero or less changes nothing.
func Wrap(w http.ResponseWriter, r *http.Request, limit time.Duration) (http.ResponseWriter, func()) {
	if limit <= 0 {
		return w, func() {}
	}
	rc := http.NewResponseController(w)
	r.Body = &reader{ReadCloser: r.Body, rc: rc, limit: limit}
	return &writer{ResponseWriter: w, rc: rc, limit: limit}, func() {
		// Clear our deadline so it cannot outlive this request on a
		// kept-alive connection (net/http only resets write deadlines
		// itself when WriteTimeout is set, and ours is zero).
		_ = rc.SetWriteDeadline(time.Time{})
	}
}

type reader struct {
	io.ReadCloser
	rc    *http.ResponseController
	limit time.Duration
}

func (r *reader) Read(p []byte) (int, error) {
	_ = r.rc.SetReadDeadline(time.Now().Add(r.limit)) // unsupported only in tests' recorders
	return r.ReadCloser.Read(p)
}

type writer struct {
	http.ResponseWriter
	rc    *http.ResponseController
	limit time.Duration
}

func (w *writer) Write(p []byte) (int, error) {
	_ = w.rc.SetWriteDeadline(time.Now().Add(w.limit))
	return w.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }
