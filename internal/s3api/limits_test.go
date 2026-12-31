package s3api

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/auth"
	"github.com/gewall/jolang/internal/diskspace"
	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

type countingLimiter struct {
	allow int // requests to allow before refusing
	asked []string
}

func (l *countingLimiter) Allow(id string) bool {
	l.asked = append(l.asked, id)
	l.allow--
	return l.allow >= 0
}

func TestRateLimit_SlowDownAfterTheBudget(t *testing.T) {
	limiter := &countingLimiter{allow: 2}
	hs := newHarness()
	hs.h = NewHandler(Options{
		Logger: slog.New(slog.DiscardHandler), Region: "jolang", RateLimit: limiter,
		Auth: hs.auth, Buckets: hs.buckets, Objects: hs.objects,
	})

	for range 2 {
		if rec := hs.do("GET", "/", ""); rec.Code != http.StatusOK {
			t.Fatalf("request within the budget got %d", rec.Code)
		}
	}
	wantError(t, hs.do("GET", "/", ""), http.StatusServiceUnavailable, "SlowDown")

	// Unauthenticated requests never spend a key's budget.
	hs.auth.err = auth.ErrSignatureMismatch
	hs.do("GET", "/", "")
	if len(limiter.asked) != 3 || limiter.asked[0] != "JKOWNER" {
		t.Fatalf("limiter asked %v, want JKOWNER three times", limiter.asked)
	}
}

func TestMaxInFlight_SlowDownWhenBusy(t *testing.T) {
	hs := newHarness()
	entered, release := make(chan struct{}), make(chan struct{})
	hs.objects.del = func(_, _ string) error {
		entered <- struct{}{}
		<-release
		return nil
	}
	hs.h = NewHandler(Options{Region: "jolang", MaxInFlight: 1, Auth: hs.auth, Buckets: hs.buckets, Objects: hs.objects})
	done := make(chan int, 1)
	go func() { done <- hs.do("DELETE", "/photos/slow", "").Code }()
	<-entered

	wantError(t, hs.do("GET", "/", ""), http.StatusServiceUnavailable, "SlowDown")
	close(release)
	if code := <-done; code != http.StatusNoContent {
		t.Fatalf("the running request got %d", code)
	}
	if rec := hs.do("GET", "/", ""); rec.Code != http.StatusOK {
		t.Fatalf("request after the slot was freed got %d", rec.Code)
	}
}

func TestDiskLow_IsInsufficientStorage(t *testing.T) {
	hs := newHarness()
	hs.objects.put = func(object.PutInput) (meta.Object, error) {
		return meta.Object{}, fmt.Errorf("%w: 1 of 100 bytes free", diskspace.ErrLow)
	}
	wantError(t, hs.do("PUT", "/photos/a", "x"), http.StatusInsufficientStorage, "InsufficientStorage")
}

// stallServer serves h through withIdleTimeouts(idle).
func stallServer(t *testing.T, idle time.Duration, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(withIdleTimeouts(idle)(h))
	t.Cleanup(srv.Close)
	return srv
}

func TestIdleTimeout_StalledRequestBody(t *testing.T) {
	result := make(chan error, 1)
	srv := stallServer(t, 100*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		result <- err
	})
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Promise 10 bytes, send 2, then go quiet.
	if _, err := io.WriteString(conn, "PUT /photos/a HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nab"); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-result:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("body read ended with %v, want a deadline error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled body was never cut off")
	}
}

func TestIdleTimeout_StalledResponseReader(t *testing.T) {
	result := make(chan error, 1)
	chunk := make([]byte, 1<<20)
	srv := stallServer(t, 200*time.Millisecond, func(w http.ResponseWriter, _ *http.Request) {
		for range 1024 { // up to 1 GiB: far more than socket buffers hold
			if _, err := w.Write(chunk); err != nil {
				result <- err
				return
			}
		}
		result <- nil
	})
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "GET /photos/big HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	// Never read the response.

	select {
	case err := <-result:
		if err == nil {
			t.Fatal("wrote 1 GiB to a client that reads nothing")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a stalled reader was never cut off")
	}
}

func TestIdleTimeout_KeepAliveIsNotPoisoned(t *testing.T) {
	idle := 100 * time.Millisecond
	srv := stallServer(t, idle, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/empty" {
			w.WriteHeader(http.StatusNoContent) // like DELETE: no Write refreshes the deadline
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	br := bufio.NewReader(conn)
	get := func(path string, wantStatus int) {
		t.Helper()
		if _, err := io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("GET %s on a reused connection: %v", path, err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != wantStatus {
			t.Fatalf("GET %s = %d, want %d", path, resp.StatusCode, wantStatus)
		}
	}

	// Keep-alive must keep working across requests and idle periods longer
	// than the timeout, including for responses without a body.
	get("/", http.StatusOK)
	time.Sleep(3 * idle)
	get("/empty", http.StatusNoContent)
}

func TestIdleTimeout_Disabled(t *testing.T) {
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	if got := withIdleTimeouts(0)(h); got == nil {
		t.Fatal("nil handler")
	}
	rec := httptest.NewRecorder()
	withIdleTimeouts(time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, "recorders do not support deadlines; that must not matter")
	})).ServeHTTP(rec, httptest.NewRequest("PUT", "/", strings.NewReader("x")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
}

type recordedRequest struct {
	op      string
	status  int
	in, out int64
}

type fakeObserver struct{ seen []recordedRequest }

func (o *fakeObserver) ObserveRequest(op string, status int, _ time.Duration, in, out int64) {
	o.seen = append(o.seen, recordedRequest{op, status, in, out})
}

func TestAccessLog_IsAnAuditTrail(t *testing.T) {
	obs := &fakeObserver{}
	hs := newHarness()
	var logs strings.Builder
	hs.h = NewHandler(Options{
		Logger: slog.New(slog.NewTextHandler(&logs, nil)), Region: "jolang", Observer: obs,
		Auth: hs.auth, Buckets: hs.buckets, Objects: hs.objects,
	})
	hs.objects.del = func(string, string) error { return nil }

	hs.do("DELETE", "/photos/a.txt", "")
	hs.as("JKSTRANGER").do("DELETE", "/photos/b.txt", "")

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 2 ||
		!strings.Contains(lines[0], "access_key=JKOWNER") || !strings.Contains(lines[0], "op=DeleteObject") || !strings.Contains(lines[0], "status=204") ||
		!strings.Contains(lines[1], "access_key=JKSTRANGER") || !strings.Contains(lines[1], "status=403") {
		t.Fatalf("audit lines:\n%s", logs.String())
	}
	if len(obs.seen) != 2 || obs.seen[0] != (recordedRequest{"DeleteObject", 204, 0, 0}) || obs.seen[1].status != 403 {
		t.Fatalf("observer saw %+v", obs.seen)
	}
}

func TestAccessLog_UnauthenticatedHasNoKey(t *testing.T) {
	var logs strings.Builder
	hs := newHarness()
	hs.auth.err = auth.ErrMissing
	hs.h = NewHandler(Options{Logger: slog.New(slog.NewTextHandler(&logs, nil)), Auth: hs.auth, Buckets: hs.buckets, Objects: hs.objects})

	hs.do("GET", "/", "")

	if !strings.Contains(logs.String(), "access_key=\"\"") && !strings.Contains(logs.String(), "access_key= ") {
		t.Fatalf("log line %q should record an empty access key", logs.String())
	}
}
