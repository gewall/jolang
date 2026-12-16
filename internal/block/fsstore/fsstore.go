// Package fsstore stores blocks as files: blocks/ab/cd/<hex hash>.
//
// A block becomes visible only through an atomic rename of a file that was
// fully written and fsynced first, so a crash never leaves a partial block
// under a valid name.
package fsstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/gewall/jolang/internal/block"
)

const dirMode = 0o700

// Store is a block.Store on the local filesystem.
type Store struct {
	blocks string
	tmp    string
}

var _ block.Store = (*Store)(nil)

// New returns a Store rooted at dir, creating dir/blocks and dir/tmp.
func New(dir string) (*Store, error) {
	s := &Store{blocks: filepath.Join(dir, "blocks"), tmp: filepath.Join(dir, "tmp")}
	for _, d := range []string{s.blocks, s.tmp} {
		if err := os.MkdirAll(d, dirMode); err != nil {
			return nil, fmt.Errorf("create %s: %w", d, err)
		}
	}
	return s, nil
}

func (s *Store) path(h block.Hash) string {
	name := h.String()
	return filepath.Join(s.blocks, name[0:2], name[2:4], name)
}

// Put writes data under h unless a block with that hash already exists.
func (s *Store) Put(ctx context.Context, h block.Hash, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	final := s.path(h)
	if _, err := os.Stat(final); err == nil {
		return nil // content-addressed: same hash, same content.
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat block %s: %w", h, err)
	}

	f, err := os.CreateTemp(s.tmp, "block-*")
	if err != nil {
		return fmt.Errorf("create temp block: %w", err)
	}
	tmpName := f.Name()
	committed := false
	defer func() {
		if !committed {
			_ = f.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write block %s: %w", h, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync block %s: %w", h, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close block %s: %w", h, err)
	}

	dir := filepath.Dir(final)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("create block dir: %w", err)
	}
	if err := os.Rename(tmpName, final); err != nil {
		// A concurrent Put of the same block may have won the race (Windows
		// refuses to replace a file being renamed). Same hash, same content:
		// the block is stored, and the deferred cleanup drops our copy.
		if _, statErr := os.Stat(final); statErr == nil {
			return nil
		}
		return fmt.Errorf("rename block %s: %w", h, err)
	}
	committed = true
	// Persist the new directory entry, otherwise a crash can lose the rename.
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("sync block dir: %w", err)
	}
	return nil
}

// RemoveTemp deletes leftovers of writes interrupted by a crash. Call it
// only from the process that owns the data directory (it holds the metadata
// lock), before serving: no write can be in progress then.
func (s *Store) RemoveTemp() (int, error) {
	entries, err := os.ReadDir(s.tmp)
	if err != nil {
		return 0, fmt.Errorf("read temp dir: %w", err)
	}
	for i, e := range entries {
		if err := os.Remove(filepath.Join(s.tmp, e.Name())); err != nil {
			return i, fmt.Errorf("remove temp file: %w", err)
		}
	}
	return len(entries), nil
}

// Get reads h and verifies its content against the hash.
func (s *Store) Get(ctx context.Context, h block.Hash) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(s.path(h))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("block %s: %w", h, block.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("read block %s: %w", h, err)
	}
	if block.Sum(data) != h {
		return nil, fmt.Errorf("block %s: %w", h, block.ErrCorrupt)
	}
	return data, nil
}
