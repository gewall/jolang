// Package fsstore stores blocks as files: blocks/ab/cd/<hex hash>.
//
// A block becomes visible only through an atomic rename of a file that was
// fully written and fsynced first, so a crash never leaves a partial block
// under a valid name.
//
// Garbage collection and deduplication meet here. Put of a block that
// already exists refreshes its modification time, and Delete removes a block
// only if it was not touched since a cutoff, both under the same per-hash
// lock. A block that an upload just reused therefore survives a collection
// that raced with it, for as long as the grace period lasts.
package fsstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gewall/jolang/internal/block"
)

const dirMode = 0o700

// Store is a block.Store on the local filesystem.
type Store struct {
	blocks string
	tmp    string
	now    func() time.Time
	sync   func(dir string) error
	locks  [256]sync.Mutex // striped by the first hash byte

	// durable marks the directories blocks/ab and blocks/ab/cd whose own
	// entries this process has fsynced. Each is guarded by the lock of ab.
	durableTop  [1 << 8]bool
	durableLeaf [1 << 16]bool
}

var _ block.Store = (*Store)(nil)

// New returns a Store rooted at dir, creating dir/blocks and dir/tmp.
func New(dir string) (*Store, error) {
	s := &Store{blocks: filepath.Join(dir, "blocks"), tmp: filepath.Join(dir, "tmp"), now: time.Now, sync: syncDir}
	for _, d := range []string{s.blocks, s.tmp} {
		if err := os.MkdirAll(d, dirMode); err != nil {
			return nil, fmt.Errorf("create %s: %w", d, err)
		}
	}
	// Also covers a meta.db that was just created next to blocks/.
	if err := s.sync(dir); err != nil {
		return nil, fmt.Errorf("sync %s: %w", dir, err)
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
	lock := s.lock(h)
	lock.Lock()
	defer lock.Unlock()

	final := s.path(h)
	dir := filepath.Dir(final)
	if err := s.prepareDir(h, dir); err != nil {
		return err
	}
	if _, err := os.Stat(final); err == nil {
		// Content-addressed: same hash, same content. Touch it so a garbage
		// collection in progress leaves it alone until our commit lands.
		now := s.now()
		if err := os.Chtimes(final, now, now); err != nil {
			return fmt.Errorf("touch block %s: %w", h, err)
		}
		return nil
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
	if err := s.sync(dir); err != nil {
		s.durableLeaf[leafIndex(h)] = false // the next Put of h must not trust the entry
		return fmt.Errorf("sync block dir: %w", err)
	}
	return nil
}

func leafIndex(h block.Hash) int { return int(h[0])<<8 | int(h[1]) }

// prepareDir creates the directory of h and, the first time this process
// uses it, fsyncs it and its parents. Syncing only the new file's directory
// is not enough: after a power loss the directory itself could be missing.
// It also makes the entries of a process that crashed before its own sync
// durable, before a Put relies on such a block being there. The caller holds
// h's lock.
func (s *Store) prepareDir(h block.Hash, dir string) error {
	leaf := leafIndex(h)
	if s.durableLeaf[leaf] {
		return nil
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("create block dir: %w", err)
	}
	chain := []string{dir, filepath.Dir(dir)}
	if !s.durableTop[h[0]] {
		chain = append(chain, s.blocks)
	}
	for _, d := range chain {
		if err := s.sync(d); err != nil {
			return fmt.Errorf("sync block dir: %w", err)
		}
	}
	s.durableTop[h[0]], s.durableLeaf[leaf] = true, true
	return nil
}

func (s *Store) lock(h block.Hash) *sync.Mutex { return &s.locks[h[0]] }

// Delete removes block h if its file was last written or touched before
// cutoff. It returns the bytes freed, and gone=true when no file is left
// (deleted now, or already missing); gone=false means the file is too
// recent and was kept. Callers check that nothing references h first.
func (s *Store) Delete(ctx context.Context, h block.Hash, cutoff time.Time) (freed int64, gone bool, err error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	lock := s.lock(h)
	lock.Lock()
	defer lock.Unlock()

	p := s.path(h)
	info, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, true, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("stat block %s: %w", h, err)
	}
	if !info.ModTime().Before(cutoff) {
		return 0, false, nil
	}
	if err := os.Remove(p); err != nil {
		return 0, false, fmt.Errorf("remove block %s: %w", h, err)
	}
	if err := s.sync(filepath.Dir(p)); err != nil {
		return 0, false, fmt.Errorf("sync block dir: %w", err)
	}
	return info.Size(), true, nil
}

// Exists reports whether block h has a file.
func (s *Store) Exists(ctx context.Context, h block.Hash) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, err := os.Stat(s.path(h))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat block %s: %w", h, err)
	}
	return true, nil
}

// Walk calls fn for every block file, in no particular order. Files whose
// names are not block hashes are skipped. A non-nil error from fn stops it.
func (s *Store) Walk(ctx context.Context, fn func(block.Info) error) error {
	return filepath.WalkDir(s.blocks, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		var h block.Hash
		if h.UnmarshalText([]byte(d.Name())) != nil {
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // deleted while walking
		}
		if err != nil {
			return err
		}
		return fn(block.Info{Hash: h, Size: info.Size(), Modified: info.ModTime()})
	})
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
