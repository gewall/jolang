package bboltstore

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"time"

	"go.etcd.io/bbolt"

	"github.com/gewall/jolang/internal/block"
	"github.com/gewall/jolang/internal/meta"
)

// GCQueue returns the blocks that nothing has referenced since before
// cutoff, in hash order.
func (s *Store) GCQueue(ctx context.Context, cutoff time.Time) ([]block.Hash, error) {
	var out []block.Hash
	limit := uint64(cutoff.UnixNano()) // #nosec G115 -- times after 1970.
	err := view(ctx, s.db, func(tx *bbolt.Tx) error {
		return tx.Bucket(bktGC).ForEach(func(k, v []byte) error {
			if binary.BigEndian.Uint64(v) < limit {
				var h block.Hash
				copy(h[:], k)
				out = append(out, h)
			}
			return nil
		})
	})
	return out, err
}

// Collectable reports whether h has no references and, if it is queued, was
// queued before cutoff. A block that is neither referenced nor queued never
// had a reference: an upload wrote it and did not commit.
func (s *Store) Collectable(ctx context.Context, h block.Hash, cutoff time.Time) (bool, error) {
	var ok bool
	err := view(ctx, s.db, func(tx *bbolt.Tx) error {
		if tx.Bucket(bktRefs).Get(h[:]) != nil {
			return nil
		}
		since := tx.Bucket(bktGC).Get(h[:])
		ok = since == nil || binary.BigEndian.Uint64(since) < uint64(cutoff.UnixNano()) // #nosec G115 -- times after 1970.
		return nil
	})
	return ok, err
}

// ForgetGC drops h from the garbage-collection queue once its file is gone.
// It keeps the entry if h is referenced again: then it is not garbage.
func (s *Store) ForgetGC(ctx context.Context, h block.Hash) error {
	return update(ctx, s.db, func(tx *bbolt.Tx) error {
		if tx.Bucket(bktRefs).Get(h[:]) != nil {
			return nil
		}
		return tx.Bucket(bktGC).Delete(h[:])
	})
}

// DeleteKey removes an access key and, in the same transaction, every grant
// it holds, so a revoked key keeps no access anywhere.
func (s *Store) DeleteKey(ctx context.Context, id string) error {
	return update(ctx, s.db, func(tx *bbolt.Tx) error {
		keys := tx.Bucket(bktKeys)
		if keys.Get([]byte(id)) == nil {
			return meta.ErrKeyNotFound
		}
		if err := keys.Delete([]byte(id)); err != nil {
			return err
		}
		buckets := tx.Bucket(bktBuckets)
		all, err := list[meta.Bucket](buckets)
		if err != nil {
			return err
		}
		for _, b := range all {
			if _, ok := b.Grants[id]; !ok {
				continue
			}
			delete(b.Grants, id)
			if err := put(buckets, []byte(b.Name), b); err != nil {
				return err
			}
		}
		return nil
	})
}

// Snapshot writes a consistent copy of the whole database to w while the
// store keeps serving. The copy is itself a bbolt file.
func (s *Store) Snapshot(ctx context.Context, w io.Writer) (int64, error) {
	var n int64
	err := view(ctx, s.db, func(tx *bbolt.Tx) (err error) {
		n, err = tx.WriteTo(w)
		return err
	})
	return n, err
}

// Stats are record counts, for metrics.
type Stats struct {
	Buckets, Keys, Objects, Uploads, Parts, Blocks, GCQueue int
}

// Stats counts the records of each kind.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	err := view(ctx, s.db, func(tx *bbolt.Tx) error {
		n := func(name []byte) int { return tx.Bucket(name).Stats().KeyN }
		st = Stats{
			Buckets: n(bktBuckets), Keys: n(bktKeys), Objects: n(bktObjects),
			Uploads: n(bktUploads), Parts: n(bktParts), Blocks: n(bktRefs), GCQueue: n(bktGC),
		}
		return nil
	})
	return st, err
}

// ScanRefs calls fn for every referenced block with its reference count.
func (s *Store) ScanRefs(ctx context.Context, fn func(h block.Hash, refs uint64) error) error {
	return view(ctx, s.db, func(tx *bbolt.Tx) error {
		return tx.Bucket(bktRefs).ForEach(func(k, v []byte) error {
			var h block.Hash
			copy(h[:], k)
			return fn(h, binary.BigEndian.Uint64(v))
		})
	})
}

// Verify opens the database at path read-only and checks that this binary
// can use it, without changing it. It is used before restoring a snapshot.
func Verify(path string) error {
	db, err := bbolt.Open(path, 0o600, &bbolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer db.Close()
	return db.View(func(tx *bbolt.Tx) error {
		for _, name := range [][]byte{bktMeta, bktKeys, bktBuckets, bktObjects, bktRefs} {
			if tx.Bucket(name) == nil {
				return fmt.Errorf("%s is not a jolang metadata database: no %q bucket", path, name)
			}
		}
		v := tx.Bucket(bktMeta).Get(keySchema)
		if v == nil {
			return fmt.Errorf("%s has no schema version", path)
		}
		if got := binary.BigEndian.Uint64(v); got > SchemaVersion {
			return fmt.Errorf("%w: %s has version %d, binary supports %d", ErrSchemaTooNew, path, got, SchemaVersion)
		}
		return nil
	})
}
