package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gewall/jolang/internal/auth"
	"github.com/gewall/jolang/internal/block/fsstore"
	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/config"
	"github.com/gewall/jolang/internal/datadir"
	"github.com/gewall/jolang/internal/keys"
	"github.com/gewall/jolang/internal/logging"
	"github.com/gewall/jolang/internal/meta/bboltstore"
	"github.com/gewall/jolang/internal/object"
	"github.com/gewall/jolang/internal/ratelimit"
	"github.com/gewall/jolang/internal/s3api"
	"github.com/gewall/jolang/internal/secret"
	"github.com/gewall/jolang/internal/server"
)

// stack is the wired application. This file is the composition root: the
// only place that knows which concrete implementations are used.
type stack struct {
	meta    *bboltstore.Store
	blocks  *fsstore.Store
	keys    *keys.Service
	buckets *bucket.Service
	objects *object.Service
}

func openStack(cfg config.Config) (*stack, error) {
	if err := datadir.Prepare(cfg.DataDir); err != nil {
		return nil, err
	}
	masterKey, err := secret.LoadKeyFile(cfg.MasterKeyFile)
	if err != nil {
		return nil, fmt.Errorf("%w (run `jolang init` to create it)", err)
	}
	box, err := secret.NewBox(masterKey)
	if err != nil {
		return nil, err
	}
	db, err := bboltstore.Open(filepath.Join(cfg.DataDir, "meta.db"))
	if err != nil {
		return nil, err
	}
	blocks, err := fsstore.New(cfg.DataDir)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	now := time.Now
	return &stack{
		meta:    db,
		blocks:  blocks,
		keys:    keys.NewService(db, box, now),
		buckets: bucket.NewService(db, now),
		objects: object.NewService(db, blocks, now),
	}, nil
}

func (s *stack) Close() error { return s.meta.Close() }

// withStack loads the configuration, opens the stack and runs fn.
func withStack(configPath string, fn func(cfg config.Config, st *stack) error) (err error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	st, err := openStack(cfg)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, st.Close()) }()
	return fn(cfg, st)
}

func newServerCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "server",
		Short: "Run the S3 API server",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runServer(ctx, *configPath, cmd.ErrOrStderr(), nil)
		},
	}
}

// runServer serves the S3 API until ctx is cancelled. onListen, when not nil,
// is called with the bound address once the server accepts connections.
func runServer(ctx context.Context, configPath string, logOut io.Writer, onListen func(net.Addr)) (err error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	logger, err := logging.New(logOut, cfg.Log)
	if err != nil {
		return err
	}
	st, err := openStack(cfg)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, st.Close()) }()

	// The metadata lock is held: no other process writes blocks now.
	if n, err := st.blocks.RemoveTemp(); err != nil {
		return err
	} else if n > 0 {
		logger.Warn("removed leftovers of interrupted uploads", "files", n)
	}

	handler := s3api.NewHandler(s3api.Options{
		Logger:          logger,
		Region:          cfg.Region,
		RootDomain:      cfg.S3API.RootDomain,
		RateLimit:       ratelimit.New(cfg.Limits.RequestsPerSecond, cfg.Limits.RequestsBurst, time.Now),
		BodyIdleTimeout: cfg.Limits.BodyIdleTimeout.Duration,
		Auth:            auth.NewVerifier(st.keys, cfg.Region, time.Now),
		Buckets:         st.buckets,
		Objects:         st.objects,
	})
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.S3API.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.S3API.Listen, err)
	}
	logger.Info("jolang started",
		"version", version,
		"s3_api", ln.Addr().String(),
		"region", cfg.Region,
		"data_dir", cfg.DataDir,
	)
	if onListen != nil {
		onListen(ln.Addr())
	}
	if err := server.New(handler, cfg.Limits, logger).Serve(ctx, ln); err != nil {
		return err
	}
	logger.Info("jolang stopped")
	return nil
}
