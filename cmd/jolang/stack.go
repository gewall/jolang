package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gewall/jolang/internal/adminapi"
	"github.com/gewall/jolang/internal/auth"
	"github.com/gewall/jolang/internal/block/fsstore"
	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/config"
	"github.com/gewall/jolang/internal/datadir"
	"github.com/gewall/jolang/internal/diskspace"
	"github.com/gewall/jolang/internal/keys"
	"github.com/gewall/jolang/internal/logging"
	"github.com/gewall/jolang/internal/maintenance"
	"github.com/gewall/jolang/internal/meta/bboltstore"
	"github.com/gewall/jolang/internal/metrics"
	"github.com/gewall/jolang/internal/object"
	"github.com/gewall/jolang/internal/ratelimit"
	"github.com/gewall/jolang/internal/s3api"
	"github.com/gewall/jolang/internal/secret"
	"github.com/gewall/jolang/internal/server"
	"github.com/gewall/jolang/internal/webui"
)

// stack is the wired application. This file is the composition root: the
// only place that knows which concrete implementations are used.
type stack struct {
	meta    *bboltstore.Store
	blocks  *fsstore.Store
	keys    *keys.Service
	buckets *bucket.Service
	objects *object.Service
	maint   *maintenance.Scheduler
	metrics *metrics.Metrics
}

func openStack(cfg config.Config, logger *slog.Logger) (*stack, error) {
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
	if err := checkMetadataPresent(cfg.DataDir); err != nil {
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
	m := metrics.New(func(ctx context.Context) (metrics.Counts, error) {
		st, err := db.Stats(ctx)
		return metrics.Counts{
			Buckets: st.Buckets, Keys: st.Keys, Objects: st.Objects,
			Uploads: st.Uploads, Blocks: st.Blocks, GCQueue: st.GCQueue,
		}, err
	})
	disk := diskspace.NewGuard(cfg.DataDir, cfg.Limits.MinFreePercent)
	m.WatchDisk(func() (uint64, uint64, error) {
		u, err := disk.Usage()
		return u.Free, u.Total, err
	})
	mc := cfg.Maintenance
	maint := maintenance.NewService(db, blocks, db, maintenance.Config{
		Grace:               mc.GCGrace.Duration,
		ScrubBytesPerSecond: int64(mc.ScrubRateMiB) << 20,
		SnapshotDir:         filepath.Join(cfg.DataDir, "snapshots"),
		SnapshotKeep:        mc.SnapshotKeep,
	}, logger, now)
	return &stack{
		meta:    db,
		blocks:  blocks,
		keys:    keys.NewService(db, box, now),
		buckets: bucket.NewService(db, now),
		objects: object.NewService(db, blocks, now, object.WithSpaceCheck(disk.Check)),
		maint: maintenance.NewScheduler(maint, maintenance.Schedule{
			GC: mc.GCInterval.Duration, Sweep: mc.SweepInterval.Duration,
			Scrub: mc.ScrubInterval.Duration, Snapshot: mc.SnapshotInterval.Duration,
		}, m),
		metrics: m,
	}, nil
}

// checkMetadataPresent refuses to start on blocks without a meta.db. An empty
// database would be created in its place, and the next sweep would then
// delete every block as an orphan, although a snapshot could bring them back.
func checkMetadataPresent(dataDir string) error {
	if _, err := os.Stat(filepath.Join(dataDir, "meta.db")); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(filepath.Join(dataDir, "blocks"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("%s holds blocks but no meta.db: restore one with `jolang restore-snapshot` (see %s)",
			dataDir, filepath.Join(dataDir, "snapshots"))
	}
	return nil
}

func (s *stack) Close() error { return s.meta.Close() }

func newServerCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "server",
		Short: "Run the S3 API, the Admin API and background maintenance",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runServer(ctx, *configPath, cmd.ErrOrStderr(), nil)
		},
	}
}

func newWebUI(cfg config.Config, st *stack, logger *slog.Logger) http.Handler {
	s3URL := cfg.WebUI.S3URL
	if s3URL == "" {
		s3URL = "http://" + cfg.S3API.Listen
	}
	return webui.NewHandler(webui.Options{
		TokenSHA256:     cfg.AdminAPI.TokenSHA256,
		Keys:            st.keys,
		Buckets:         st.buckets,
		Objects:         st.objects,
		BodyIdleTimeout: cfg.Limits.BodyIdleTimeout.Duration,
		Maintenance:     st.maint,
		Counts: func(ctx context.Context) (webui.Counts, error) {
			c, err := st.meta.Stats(ctx)
			return webui.Counts{
				Buckets: c.Buckets, Keys: c.Keys, Objects: c.Objects,
				Uploads: c.Uploads, Blocks: c.Blocks, GCQueue: c.GCQueue,
			}, err
		},
		S3URL:   s3URL,
		Region:  cfg.Region,
		Version: version,
		Logger:  logger,
	})
}

// listeners are the addresses the server bound, reported to tests.
type listeners struct {
	S3, Admin, UI net.Addr // Admin and UI are nil when disabled
}

// runServer serves until ctx is cancelled. onListen, when not nil, is
// called with the bound addresses once the server accepts connections.
func runServer(ctx context.Context, configPath string, logOut io.Writer, onListen func(listeners)) (err error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	logger, err := logging.New(logOut, cfg.Log)
	if err != nil {
		return err
	}
	st, err := openStack(cfg, logger)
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

	var lc net.ListenConfig
	s3ln, err := lc.Listen(ctx, "tcp", cfg.S3API.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.S3API.Listen, err)
	}
	var adminln net.Listener
	if cfg.AdminAPI.Listen != "" {
		if adminln, err = lc.Listen(ctx, "tcp", cfg.AdminAPI.Listen); err != nil {
			_ = s3ln.Close()
			return fmt.Errorf("listen on %s: %w", cfg.AdminAPI.Listen, err)
		}
	}
	var uiln net.Listener
	if cfg.WebUI.Listen != "" {
		if uiln, err = lc.Listen(ctx, "tcp", cfg.WebUI.Listen); err != nil {
			_ = s3ln.Close()
			if adminln != nil {
				_ = adminln.Close()
			}
			return fmt.Errorf("listen on %s: %w", cfg.WebUI.Listen, err)
		}
	}
	if cfg.AdminAPI.TokenSHA256 == "" {
		logger.Warn("admin API key and bucket management disabled: set admin_api.token_sha256 (see `jolang admin-token`)")
	}

	s3Handler := s3api.NewHandler(s3api.Options{
		Logger:          logger,
		Region:          cfg.Region,
		RootDomain:      cfg.S3API.RootDomain,
		RateLimit:       ratelimit.New(cfg.Limits.RequestsPerSecond, cfg.Limits.RequestsBurst, time.Now),
		MaxInFlight:     cfg.Limits.MaxConcurrentRequests,
		BodyIdleTimeout: cfg.Limits.BodyIdleTimeout.Duration,
		Observer:        st.metrics,
		SandboxObjects:  uiln != nil,
		Auth:            auth.NewVerifier(st.keys, cfg.Region, time.Now),
		Buckets:         st.buckets,
		Objects:         st.objects,
	})
	adminHandler := adminapi.NewHandler(adminapi.Options{
		TokenSHA256: cfg.AdminAPI.TokenSHA256,
		Keys:        st.keys,
		Buckets:     st.buckets,
		Maintenance: st.maint,
		Stats:       func(ctx context.Context) (any, error) { return st.meta.Stats(ctx) },
		Metrics:     st.metrics.Handler(),
		Version:     version,
		Logger:      logger,
	})

	addrs := listeners{S3: s3ln.Addr()}
	attrs := []any{"version", version, "s3_api", s3ln.Addr().String(), "region", cfg.Region, "data_dir", cfg.DataDir}
	if adminln != nil {
		addrs.Admin = adminln.Addr()
		attrs = append(attrs, "admin_api", adminln.Addr().String())
	}
	if uiln != nil {
		addrs.UI = uiln.Addr()
		attrs = append(attrs, "web_ui", uiln.Addr().String())
	}
	logger.Info("jolang started", attrs...)
	if onListen != nil {
		onListen(addrs)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	serve := func(name string, h http.Handler, ln net.Listener) {
		wg.Go(func() {
			if err := server.New(h, cfg.Limits, logger).Serve(ctx, ln); err != nil {
				errs <- fmt.Errorf("%s: %w", name, err)
				cancel() // one listener failing stops the whole server
			}
		})
	}
	serve("s3 api", s3Handler, s3ln)
	if adminln != nil {
		serve("admin api", adminHandler, adminln)
	}
	if uiln != nil {
		serve("web ui", newWebUI(cfg, st, logger), uiln)
	}
	wg.Go(func() { st.maint.Run(ctx) })
	wg.Wait()
	close(errs)
	var all []error
	for e := range errs {
		all = append(all, e)
	}
	if err := errors.Join(all...); err != nil {
		return err
	}
	logger.Info("jolang stopped")
	return nil
}
