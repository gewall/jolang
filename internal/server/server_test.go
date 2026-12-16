package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/config"
)

func testLimits(shutdown time.Duration) config.Limits {
	lim := config.Default().Limits
	lim.ShutdownTimeout = config.Duration{Duration: shutdown}
	return lim
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestNew_AppliesLimits(t *testing.T) {
	lim := config.Limits{
		ReadHeaderTimeout: config.Duration{Duration: 3 * time.Second},
		IdleTimeout:       config.Duration{Duration: 7 * time.Second},
		ShutdownTimeout:   config.Duration{Duration: 11 * time.Second},
		MaxHeaderBytes:    8192,
	}

	s := New(http.NotFoundHandler(), lim, discard())

	if s.http.ReadHeaderTimeout != 3*time.Second || s.http.IdleTimeout != 7*time.Second ||
		s.http.MaxHeaderBytes != 8192 || s.shutdownTimeout != 11*time.Second {
		t.Fatalf("limits not applied: %+v, shutdown %s", s.http, s.shutdownTimeout)
	}
	if s.http.ErrorLog == nil {
		t.Fatal("ErrorLog is nil: net/http errors would bypass the structured logger")
	}
}

func TestServe_ServesUntilCancelledThenShutsDownCleanly(t *testing.T) {
	ln := listen(t)
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	s := New(h, testLimits(time.Second), discard())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()

	resp, err := http.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("body = %q, want ok", body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v, want nil after a clean shutdown", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}

func TestServe_WaitsForInFlightRequest(t *testing.T) {
	ln := listen(t)
	started, release := make(chan struct{}), make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "finished")
	})
	s := New(h, testLimits(5*time.Second), discard())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()

	got := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/")
		if err != nil {
			got <- "error: " + err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		got <- string(b)
	}()
	<-started
	cancel()
	close(release)

	if body := <-got; body != "finished" {
		t.Fatalf("in-flight request got %q, want it to finish during shutdown", body)
	}
	if err := <-done; err != nil {
		t.Fatalf("Serve = %v, want nil", err)
	}
}

func TestServe_ShutdownTimeoutCutsOffStuckRequests(t *testing.T) {
	ln := listen(t)
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	})
	s := New(h, testLimits(50*time.Millisecond), discard())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()

	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/")
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started
	cancel()

	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Serve = %v, want a shutdown deadline error", err)
	}
}

func TestServe_ReturnsListenerErrors(t *testing.T) {
	ln := listen(t)
	ln.Close()
	s := New(http.NotFoundHandler(), testLimits(time.Second), discard())

	if err := s.Serve(t.Context(), ln); err == nil {
		t.Fatal("Serve on a closed listener returned nil")
	}
}
