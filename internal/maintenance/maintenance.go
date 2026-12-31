// Package maintenance keeps a node healthy: it reclaims unreferenced
// blocks, verifies stored data and snapshots the metadata.
package maintenance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gewall/jolang/internal/block"
)

type refStore interface {
	// Collectable reports whether nothing references h, and nothing has
	// since before cutoff.
	Collectable(ctx context.Context, h block.Hash, cutoff time.Time) (bool, error)
	GCQueue(ctx context.Context, cutoff time.Time) ([]block.Hash, error)
	ForgetGC(ctx context.Context, h block.Hash) error
	ScanRefs(ctx context.Context, fn func(h block.Hash, refs uint64) error) error
}

type blockStore interface {
	Get(ctx context.Context, h block.Hash) ([]byte, error)
	Exists(ctx context.Context, h block.Hash) (bool, error)
	Delete(ctx context.Context, h block.Hash, cutoff time.Time) (freed int64, gone bool, err error)
	Walk(ctx context.Context, fn func(block.Info) error) error
}

type snapshotter interface {
	Snapshot(ctx context.Context, w io.Writer) (int64, error)
}

// Config tunes the maintenance jobs.
type Config struct {
	// Grace is how long a block must stay unreferenced and untouched before
	// it is deleted. It covers uploads that wrote or reused a block and
	// have not committed yet.
	Grace time.Duration
	// ScrubBytesPerSecond throttles scrubbing; 0 means unlimited.
	ScrubBytesPerSecond int64
	// SnapshotDir receives metadata snapshots; SnapshotKeep of them are kept.
	SnapshotDir  string
	SnapshotKeep int
}

// Service runs maintenance jobs. Its methods are safe to call concurrently
// with serving, but not with each other: Scheduler runs them one at a time.
type Service struct {
	refs   refStore
	blocks blockStore
	snap   snapshotter
	cfg    Config
	logger *slog.Logger
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
}

// NewService returns a Service.
func NewService(refs refStore, blocks blockStore, snap snapshotter, cfg Config, logger *slog.Logger, now func() time.Time) *Service {
	return &Service{refs: refs, blocks: blocks, snap: snap, cfg: cfg, logger: logger, now: now, sleep: sleepCtx}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// GCReport summarises one garbage collection.
type GCReport struct {
	Started      time.Time `json:"started"`
	Duration     string    `json:"duration"`
	Swept        bool      `json:"swept"`
	Deleted      int       `json:"deleted"`
	FreedBytes   int64     `json:"freed_bytes"`
	Kept         int       `json:"kept"`    // unreferenced, but touched within the grace period
	Orphans      int       `json:"orphans"` // found by the sweep, never queued
	OrphansBytes int64     `json:"orphans_bytes"`
}

// CollectGarbage deletes blocks unreferenced for longer than the grace
// period. With sweep it also walks every block file to find orphans: blocks
// written by uploads that crashed or failed before committing.
func (s *Service) CollectGarbage(ctx context.Context, sweep bool) (GCReport, error) {
	start := s.now()
	r := GCReport{Started: start, Swept: sweep}
	cutoff := start.Add(-s.cfg.Grace)

	queue, err := s.refs.GCQueue(ctx, cutoff)
	if err != nil {
		return r, fmt.Errorf("gc queue: %w", err)
	}
	for _, h := range queue {
		freed, gone, err := s.deleteIfUnreferenced(ctx, h, cutoff)
		if err != nil {
			return r, err
		}
		if !gone {
			r.Kept++
			continue
		}
		if freed > 0 {
			r.Deleted++
			r.FreedBytes += freed
		}
		if err := s.refs.ForgetGC(ctx, h); err != nil {
			return r, fmt.Errorf("forget %s: %w", h, err)
		}
	}

	if sweep {
		err := s.blocks.Walk(ctx, func(b block.Info) error {
			if !b.Modified.Before(cutoff) {
				return nil
			}
			freed, _, err := s.deleteIfUnreferenced(ctx, b.Hash, cutoff)
			if freed > 0 {
				r.Orphans++
				r.OrphansBytes += freed
			}
			return err
		})
		if err != nil {
			return r, fmt.Errorf("sweep: %w", err)
		}
	}
	r.Duration = s.now().Sub(start).String()
	s.logger.Info("garbage collection done",
		"deleted", r.Deleted, "freed_bytes", r.FreedBytes, "kept", r.Kept,
		"swept", sweep, "orphans", r.Orphans, "orphans_bytes", r.OrphansBytes)
	return r, nil
}

// deleteIfUnreferenced deletes h only if it has been unreferenced since
// before cutoff and its file is older than cutoff too. Both matter: a block
// of an object deleted a minute ago is an old file but fresh garbage, and
// readers, copies and backups may still need it. Any other block is reported
// as not gone, so it stays queued until its references settle.
func (s *Service) deleteIfUnreferenced(ctx context.Context, h block.Hash, cutoff time.Time) (int64, bool, error) {
	ok, err := s.refs.Collectable(ctx, h, cutoff)
	if err != nil {
		return 0, false, fmt.Errorf("refs of %s: %w", h, err)
	}
	if !ok {
		return 0, false, nil
	}
	freed, gone, err := s.blocks.Delete(ctx, h, cutoff)
	if err != nil {
		return 0, false, fmt.Errorf("delete %s: %w", h, err)
	}
	return freed, gone, nil
}

// ScrubReport summarises one scrub.
type ScrubReport struct {
	Started  time.Time    `json:"started"`
	Duration string       `json:"duration"`
	Checked  int          `json:"checked"`
	Bytes    int64        `json:"bytes"`
	Corrupt  []block.Hash `json:"corrupt"` // content no longer matches its hash
	Missing  []block.Hash `json:"missing"` // referenced, but no file
}

// Healthy reports whether the scrub found no damage.
func (r ScrubReport) Healthy() bool { return len(r.Corrupt) == 0 && len(r.Missing) == 0 }

// Scrub reads every block and verifies it against its hash, then checks
// that every referenced block exists. A single node cannot repair damage:
// it is logged at error level, to be restored from a backup.
func (s *Service) Scrub(ctx context.Context) (ScrubReport, error) {
	start := s.now()
	r := ScrubReport{Started: start}
	err := s.blocks.Walk(ctx, func(b block.Info) error {
		data, err := s.blocks.Get(ctx, b.Hash)
		switch {
		case errors.Is(err, block.ErrCorrupt):
			r.Corrupt = append(r.Corrupt, b.Hash)
			s.logger.Error("scrub: corrupt block", "block", b.Hash.String())
		case errors.Is(err, block.ErrNotFound):
			return nil // deleted by GC while walking
		case err != nil:
			return err
		}
		r.Checked++
		r.Bytes += int64(len(data))
		return s.throttle(ctx, start, r.Bytes)
	})
	if err != nil {
		return r, fmt.Errorf("scrub blocks: %w", err)
	}
	err = s.refs.ScanRefs(ctx, func(h block.Hash, _ uint64) error {
		ok, err := s.blocks.Exists(ctx, h)
		if err != nil {
			return err
		}
		if !ok {
			r.Missing = append(r.Missing, h)
			s.logger.Error("scrub: referenced block missing", "block", h.String())
		}
		return nil
	})
	if err != nil {
		return r, fmt.Errorf("scrub references: %w", err)
	}
	r.Duration = s.now().Sub(start).String()
	s.logger.Info("scrub done", "checked", r.Checked, "bytes", r.Bytes,
		"corrupt", len(r.Corrupt), "missing", len(r.Missing))
	return r, nil
}

// throttle sleeps so that bytes read since start stay under the rate.
func (s *Service) throttle(ctx context.Context, start time.Time, bytes int64) error {
	rate := s.cfg.ScrubBytesPerSecond
	if rate <= 0 {
		return nil
	}
	due := start.Add(time.Duration(float64(bytes) / float64(rate) * float64(time.Second)))
	if wait := due.Sub(s.now()); wait > 0 {
		return s.sleep(ctx, wait)
	}
	return nil
}

// SnapshotReport describes one metadata snapshot.
type SnapshotReport struct {
	Path    string    `json:"path"`
	Bytes   int64     `json:"bytes"`
	Taken   time.Time `json:"taken"`
	Removed []string  `json:"removed"` // old snapshots pruned
}

const snapshotPrefix, snapshotSuffix = "meta-", ".db"

// Snapshot writes a consistent copy of the metadata to SnapshotDir
// (temporary file, fsync, rename), then keeps only the newest SnapshotKeep.
// To restore one, stop the server and copy it over meta.db.
func (s *Service) Snapshot(ctx context.Context) (SnapshotReport, error) {
	taken := s.now().UTC()
	r := SnapshotReport{Taken: taken}
	if err := os.MkdirAll(s.cfg.SnapshotDir, 0o700); err != nil {
		return r, fmt.Errorf("create snapshot dir: %w", err)
	}
	final := filepath.Join(s.cfg.SnapshotDir, snapshotPrefix+taken.Format("20060102T150405Z")+snapshotSuffix)
	f, err := os.CreateTemp(s.cfg.SnapshotDir, ".snapshot-*")
	if err != nil {
		return r, fmt.Errorf("create snapshot: %w", err)
	}
	defer os.Remove(f.Name()) // no-op once renamed
	n, err := s.snap.Snapshot(ctx, f)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return r, fmt.Errorf("write snapshot: %w", err)
	}
	if err := os.Rename(f.Name(), final); err != nil {
		return r, fmt.Errorf("rename snapshot: %w", err)
	}
	r.Path, r.Bytes = final, n

	if r.Removed, err = s.prune(); err != nil {
		return r, err
	}
	s.logger.Info("metadata snapshot taken", "path", final, "bytes", n, "pruned", len(r.Removed))
	return r, nil
}

// prune removes all but the newest SnapshotKeep snapshots. Their names sort
// by time, so name order is age order.
func (s *Service) prune() ([]string, error) {
	entries, err := os.ReadDir(s.cfg.SnapshotDir)
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	var names []string
	for _, e := range entries {
		if n := e.Name(); strings.HasPrefix(n, snapshotPrefix) && strings.HasSuffix(n, snapshotSuffix) {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	var removed []string
	for len(names) > max(s.cfg.SnapshotKeep, 1) {
		p := filepath.Join(s.cfg.SnapshotDir, names[0])
		if err := os.Remove(p); err != nil {
			return removed, fmt.Errorf("prune snapshot: %w", err)
		}
		removed = append(removed, p)
		names = names[1:]
	}
	return removed, nil
}
