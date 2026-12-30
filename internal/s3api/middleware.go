package s3api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
)

type middleware func(http.Handler) http.Handler

// chain wraps h so that mws[0] runs first.
func chain(h http.Handler, mws ...middleware) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

type requestIDKey struct{}

// RequestID returns the request ID stored in ctx, or "" if there is none.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// newRequestID returns 16 upper-case hex characters, the shape of AWS IDs.
func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error since Go 1.24.
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

// withRequestID tags each request with an ID, in its context and response.
func withRequestID(newID func() string) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := newID()
			h := w.Header()
			h.Set("X-Amz-Request-Id", id)
			h.Set("Server", "jolang") // no version: it only helps an attacker.
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
		})
	}
}

// statusWriter records the status code and body size written through it.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// requestObserver receives one observation per request, for metrics.
type requestObserver interface {
	ObserveRequest(op string, status int, d time.Duration, bytesIn, bytesOut int64)
}

// requestInfo collects what inner layers learn about a request, for the
// access log written by the outer layer.
type requestInfo struct {
	accessKey string
}

type requestInfoKey struct{}

// setAccessKey records the authenticated access key for the access log.
func setAccessKey(ctx context.Context, id string) {
	if info, ok := ctx.Value(requestInfoKey{}).(*requestInfo); ok {
		info.accessKey = id
	}
}

// withAccessLog logs one line per request, which doubles as the audit log:
// who (access key), what (operation, bucket and key), outcome (status).
// It logs the path but never the query string or headers: presigned URLs
// and Authorization carry signatures.
func withAccessLog(logger *slog.Logger, now func() time.Time, resolve func(*http.Request) Route, observer requestObserver) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := now()
			info := &requestInfo{}
			ctx := context.WithValue(r.Context(), requestInfoKey{}, info)
			sw := &statusWriter{ResponseWriter: w}
			next.ServeHTTP(sw, r.WithContext(ctx))
			status := sw.status
			if status == 0 {
				status = http.StatusOK
			}
			op := string(resolve(r).Op)
			elapsed := now().Sub(start)
			logger.LogAttrs(ctx, slog.LevelInfo, "request",
				slog.String("request_id", RequestID(ctx)),
				slog.String("access_key", info.accessKey),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.String("op", op),
				slog.Int("status", status),
				slog.Int64("bytes", sw.bytes),
				slog.Duration("duration", elapsed),
				slog.String("remote", r.RemoteAddr),
			)
			if observer != nil {
				observer.ObserveRequest(op, status, elapsed, max(r.ContentLength, 0), sw.bytes)
			}
		})
	}
}

// withRecover turns a panic into an InternalError response and a log entry,
// so one bad request cannot take the server down.
func withRecover(logger *slog.Logger) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sw := &statusWriter{ResponseWriter: w}
			defer recoverPanic(logger, sw, r)
			next.ServeHTTP(sw, r)
		})
	}
}

// recoverPanic must be deferred directly: recover only works there.
func recoverPanic(logger *slog.Logger, sw *statusWriter, r *http.Request) {
	rec := recover()
	if rec == nil {
		return
	}
	if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
		panic(rec) // the standard way to abort a response; let net/http handle it.
	}
	logger.LogAttrs(r.Context(), slog.LevelError, "panic while serving request",
		slog.String("request_id", RequestID(r.Context())),
		slog.Any("panic", rec),
		slog.String("stack", string(debug.Stack())),
	)
	if sw.status == 0 {
		writeError(sw, r, ErrInternalError)
	}
}

// withIdleTimeouts cuts a request whose body stops arriving, or whose
// response stops being read, for idle: one stalled client must not hold a
// connection and its buffers forever. The deadline moves forward on every
// Read and Write, so large but steady transfers are never cut.
func withIdleTimeouts(idle time.Duration) middleware {
	return func(next http.Handler) http.Handler {
		if idle <= 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			r.Body = &idleReader{ReadCloser: r.Body, rc: rc, idle: idle}
			next.ServeHTTP(&idleWriter{ResponseWriter: w, rc: rc, idle: idle}, r)
			// Clear our deadline so it cannot outlive this request on a
			// kept-alive connection (net/http only resets write deadlines
			// itself when WriteTimeout is set, and ours is zero).
			_ = rc.SetWriteDeadline(time.Time{})
		})
	}
}

type idleReader struct {
	io.ReadCloser
	rc   *http.ResponseController
	idle time.Duration
}

func (r *idleReader) Read(p []byte) (int, error) {
	_ = r.rc.SetReadDeadline(time.Now().Add(r.idle)) // unsupported only in tests' recorders
	return r.ReadCloser.Read(p)
}

type idleWriter struct {
	http.ResponseWriter
	rc   *http.ResponseController
	idle time.Duration
}

func (w *idleWriter) Write(p []byte) (int, error) {
	_ = w.rc.SetWriteDeadline(time.Now().Add(w.idle))
	return w.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *idleWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// withSandbox, when on, isolates every response shown in a browser: no
// scripts, and an origin of its own.
func withSandbox(on bool) middleware {
	return func(next http.Handler) http.Handler {
		if !on {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Security-Policy", "sandbox")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			next.ServeHTTP(w, r)
		})
	}
}
