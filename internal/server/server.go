// Package server runs an http.Handler with hardened timeouts and a graceful
// shutdown, independent of what the handler serves.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/gewall/jolang/internal/config"
)

// Server is an HTTP server bound to one handler.
type Server struct {
	http            *http.Server
	shutdownTimeout time.Duration
}

// New returns a Server for h with the given limits.
//
// ReadTimeout and WriteTimeout are deliberately unset: object bodies can
// legitimately take hours to stream. Slow clients are bounded by
// ReadHeaderTimeout here and by the handlers' body deadlines (package idle).
func New(h http.Handler, lim config.Limits, logger *slog.Logger) *Server {
	return &Server{
		http: &http.Server{
			Handler:           h,
			ReadHeaderTimeout: lim.ReadHeaderTimeout.Duration,
			IdleTimeout:       lim.IdleTimeout.Duration,
			MaxHeaderBytes:    lim.MaxHeaderBytes,
			ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		},
		shutdownTimeout: lim.ShutdownTimeout.Duration,
	}
}

// Serve accepts connections on ln until ctx is cancelled, then stops taking
// new ones and waits up to the shutdown timeout for in-flight requests.
// Requests still running after that are cut off and an error is returned.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	errc := make(chan error, 1)
	go func() { errc <- s.http.Serve(ln) }()

	select {
	case err := <-errc:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.shutdownTimeout)
	defer cancel()
	if err := s.http.Shutdown(shutdownCtx); err != nil {
		_ = s.http.Close() // force the remaining connections closed.
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}
