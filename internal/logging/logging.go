// Package logging builds the structured logger used across jolang.
package logging

import (
	"fmt"
	"io"
	"log/slog"

	"github.com/gewall/jolang/internal/config"
)

// New returns a logger writing to w in the configured format and level.
func New(w io.Writer, cfg config.Log) (*slog.Logger, error) {
	level, err := cfg.SlogLevel()
	if err != nil {
		return nil, err
	}
	opts := &slog.HandlerOptions{Level: level}
	switch cfg.Format {
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	default:
		return nil, fmt.Errorf("log.format must be text or json, got %q", cfg.Format)
	}
}
