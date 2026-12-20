// Package bboltstore keeps jolang's metadata in a single bbolt file.
//
// Every write is one bbolt transaction, so an object, its block reference
// counts and the garbage-collection queue always change together or not at
// all. bbolt fsyncs on every commit; NoSync is never enabled.
package bboltstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.etcd.io/bbolt"
	bberrors "go.etcd.io/bbolt/errors"

	"github.com/gewall/jolang/internal/block"
	"github.com/gewall/jolang/internal/meta"
)

// SchemaVersion is the on-disk format this binary reads and writes.
const SchemaVersion = 1

// ErrSchemaTooNew means meta.db was written by a newer jolang.
var ErrSchemaTooNew = errors.New("metadata schema is newer than this jolang binary")

var (
	bktMeta    = []byte("meta")
	bktKeys    = []byte("keys")
	bktBuckets = []byte("buckets")
	bktObjects = []byte("objects")
	bktRefs    = []byte("block_refs")
	bktGC      = []byte("gc_queue")
	bktUploads = []byte("uploads")
	bktParts   = []byte("parts")

	keySchema = []byte("schema_version")
)

// Store is a metadata store backed by bbolt.
type Store struct {
	db  *bbolt.DB
	now func() time.Time
}

// Open opens or creates the database at path (mode 0600). It fails fast if
// another process, such as a running server, holds the file.
func Open(path string) (*Store, error) {
	db, err := bbolt.Open(path, 0o600, &bbolt.Options{Timeout: time.Second})
	if errors.Is(err, bberrors.ErrTimeout) {
		return nil, fmt.Errorf("open %s: locked by another process (is jolang server running?)", path)
	}
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	s := &Store{db: db, now: time.Now}
	if err := db.Update(s.initSchema); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) initSchema(tx *bbolt.Tx) error {
	for _, name := range [][]byte{bktMeta, bktKeys, bktBuckets, bktObjects, bktRefs, bktGC, bktUploads, bktParts} {
		if _, err := tx.CreateBucketIfNotExists(name); err != nil {
			return fmt.Errorf("create %s: %w", name, err)
		}
	}
	m := tx.Bucket(bktMeta)
	v := m.Get(keySchema)
	if v == nil {
		return m.Put(keySchema, u64(SchemaVersion))
	}
	if got := binary.BigEndian.Uint64(v); got > SchemaVersion {
		return fmt.Errorf("%w: database has version %d, binary supports %d", ErrSchemaTooNew, got, SchemaVersion)
	}
	return nil // older versions get their migrations here.
}

// Close releases the database file.
func (s *Store) Close() error { return s.db.Close() }

func u64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

func objectKey(bucket, key string) []byte {
	// Bucket names never contain 0x00, so the prefix is unambiguous.
	return []byte(bucket + "\x00" + key)
}

func view(ctx context.Context, db *bbolt.DB, fn func(*bbolt.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return db.View(fn)
}

func update(ctx context.Context, db *bbolt.DB, fn func(*bbolt.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return db.Update(fn)
}

func get[T any](b *bbolt.Bucket, key []byte, notFound error) (T, error) {
	var v T
	raw := b.Get(key)
	if raw == nil {
		return v, notFound
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("decode %q: %w", key, err)
	}
	return v, nil
}

func put(b *bbolt.Bucket, key []byte, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode %q: %w", key, err)
	}
	return b.Put(key, raw)
}

func list[T any](b *bbolt.Bucket) ([]T, error) {
	var out []T
	err := b.ForEach(func(k, raw []byte) error {
		var v T
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("decode %q: %w", k, err)
		}
		out = append(out, v)
		return nil
	})
	return out, err
}

// CreateBucket adds b, failing with meta.ErrBucketExists if the name is taken.
func (s *Store) CreateBucket(ctx context.Context, b meta.Bucket) error {
	return update(ctx, s.db, func(tx *bbolt.Tx) error {
		bk := tx.Bucket(bktBuckets)
		if bk.Get([]byte(b.Name)) != nil {
			return meta.ErrBucketExists
		}
		return put(bk, []byte(b.Name), b)
	})
}

// GetBucket returns the bucket called name.
func (s *Store) GetBucket(ctx context.Context, name string) (meta.Bucket, error) {
	var b meta.Bucket
	err := view(ctx, s.db, func(tx *bbolt.Tx) (err error) {
		b, err = get[meta.Bucket](tx.Bucket(bktBuckets), []byte(name), meta.ErrBucketNotFound)
		return err
	})
	return b, err
}

// UpdateBucket applies fn to the bucket atomically. If fn returns an error,
// nothing changes. fn must not rename the bucket.
func (s *Store) UpdateBucket(ctx context.Context, name string, fn func(*meta.Bucket) error) error {
	return update(ctx, s.db, func(tx *bbolt.Tx) error {
		bk := tx.Bucket(bktBuckets)
		b, err := get[meta.Bucket](bk, []byte(name), meta.ErrBucketNotFound)
		if err != nil {
			return err
		}
		if err := fn(&b); err != nil {
			return err
		}
		if b.Name != name {
			return fmt.Errorf("update bucket %q: renaming is not allowed", name)
		}
		return put(bk, []byte(name), b)
	})
}

// DeleteBucket removes an empty bucket.
func (s *Store) DeleteBucket(ctx context.Context, name string) error {
	return update(ctx, s.db, func(tx *bbolt.Tx) error {
		bk := tx.Bucket(bktBuckets)
		if bk.Get([]byte(name)) == nil {
			return meta.ErrBucketNotFound
		}
		// Objects and unfinished multipart uploads both keep a bucket alive:
		// deleting it under an upload would orphan the upload's blocks.
		prefix := objectKey(name, "")
		for _, b := range [][]byte{bktObjects, bktUploads} {
			if k, _ := tx.Bucket(b).Cursor().Seek(prefix); k != nil && bytes.HasPrefix(k, prefix) {
				return meta.ErrBucketNotEmpty
			}
		}
		return bk.Delete([]byte(name))
	})
}

// ListBuckets returns every bucket, sorted by name.
func (s *Store) ListBuckets(ctx context.Context) ([]meta.Bucket, error) {
	var out []meta.Bucket
	err := view(ctx, s.db, func(tx *bbolt.Tx) (err error) {
		out, err = list[meta.Bucket](tx.Bucket(bktBuckets))
		return err
	})
	return out, err
}

// CreateKey adds an access key, failing with meta.ErrKeyExists on an ID clash.
func (s *Store) CreateKey(ctx context.Context, k meta.AccessKey) error {
	return update(ctx, s.db, func(tx *bbolt.Tx) error {
		bk := tx.Bucket(bktKeys)
		if bk.Get([]byte(k.ID)) != nil {
			return meta.ErrKeyExists
		}
		return put(bk, []byte(k.ID), k)
	})
}

// GetKey returns the access key with the given ID.
func (s *Store) GetKey(ctx context.Context, id string) (meta.AccessKey, error) {
	var k meta.AccessKey
	err := view(ctx, s.db, func(tx *bbolt.Tx) (err error) {
		k, err = get[meta.AccessKey](tx.Bucket(bktKeys), []byte(id), meta.ErrKeyNotFound)
		return err
	})
	return k, err
}

// ListKeys returns every access key, sorted by ID.
func (s *Store) ListKeys(ctx context.Context) ([]meta.AccessKey, error) {
	var out []meta.AccessKey
	err := view(ctx, s.db, func(tx *bbolt.Tx) (err error) {
		out, err = list[meta.AccessKey](tx.Bucket(bktKeys))
		return err
	})
	return out, err
}

// GetObject returns the object at bucket/key.
func (s *Store) GetObject(ctx context.Context, bucket, key string) (meta.Object, error) {
	var o meta.Object
	err := view(ctx, s.db, func(tx *bbolt.Tx) (err error) {
		o, err = get[meta.Object](tx.Bucket(bktObjects), objectKey(bucket, key), meta.ErrObjectNotFound)
		return err
	})
	return o, err
}

// PutObject stores o, replacing any object at the same key. In the same
// transaction it references o's blocks and releases the replaced object's.
func (s *Store) PutObject(ctx context.Context, o meta.Object) error {
	return update(ctx, s.db, func(tx *bbolt.Tx) error { return s.putObjectTx(tx, o) })
}

func (s *Store) putObjectTx(tx *bbolt.Tx, o meta.Object) error {
	if tx.Bucket(bktBuckets).Get([]byte(o.Bucket)) == nil {
		return meta.ErrBucketNotFound
	}
	objs := tx.Bucket(bktObjects)
	k := objectKey(o.Bucket, o.Key)
	old, err := get[meta.Object](objs, k, nil)
	if err != nil {
		return err
	}
	if err := put(objs, k, o); err != nil {
		return err
	}
	// Reference first, release second: a block shared by both versions
	// never drops to zero.
	if err := s.adjustRefs(tx, o.Blocks, 1); err != nil {
		return err
	}
	return s.adjustRefs(tx, old.Blocks, -1)
}

// DeleteObject removes bucket/key and releases its blocks.
func (s *Store) DeleteObject(ctx context.Context, bucket, key string) error {
	return update(ctx, s.db, func(tx *bbolt.Tx) error {
		objs := tx.Bucket(bktObjects)
		k := objectKey(bucket, key)
		old, err := get[meta.Object](objs, k, meta.ErrObjectNotFound)
		if err != nil {
			return err
		}
		if err := objs.Delete(k); err != nil {
			return err
		}
		return s.adjustRefs(tx, old.Blocks, -1)
	})
}

// adjustRefs changes each block's reference count by delta. A block whose
// count reaches zero is queued for garbage collection; one referenced again
// leaves the queue, so GC never deletes a block in use.
func (s *Store) adjustRefs(tx *bbolt.Tx, refs []block.Ref, delta int) error {
	rb, gc := tx.Bucket(bktRefs), tx.Bucket(bktGC)
	for _, r := range refs {
		h := r.Hash[:]
		var cur uint64
		if v := rb.Get(h); v != nil {
			cur = binary.BigEndian.Uint64(v)
		}
		switch {
		case delta > 0:
			if err := rb.Put(h, u64(cur+1)); err != nil {
				return err
			}
			if cur == 0 {
				if err := gc.Delete(h); err != nil {
					return err
				}
			}
		case cur == 0:
			return fmt.Errorf("block %s: reference count underflow (metadata corrupt)", r.Hash)
		case cur == 1:
			if err := rb.Delete(h); err != nil {
				return err
			}
			if err := gc.Put(h, u64(uint64(s.now().UnixNano()))); err != nil { // #nosec G115 -- times after 1970.
				return err
			}
		default:
			if err := rb.Put(h, u64(cur-1)); err != nil {
				return err
			}
		}
	}
	return nil
}

// ScanObjects calls fn for each object of bucket whose key has prefix and
// sorts after `after`, in key order.
func (s *Store) ScanObjects(ctx context.Context, bucket, prefix, after string, fn meta.ScanFunc) error {
	return view(ctx, s.db, func(tx *bbolt.Tx) error {
		c := tx.Bucket(bktObjects).Cursor()
		base := objectKey(bucket, "")
		pfx := objectKey(bucket, prefix)

		seek, exclusive := pfx, false
		if a := objectKey(bucket, after); after != "" && bytes.Compare(a, pfx) >= 0 {
			seek, exclusive = a, true
		}
		k, v := c.Seek(seek)
		if exclusive && bytes.Equal(k, seek) {
			k, v = c.Next()
		}
		for n := 0; k != nil && bytes.HasPrefix(k, pfx); n++ {
			if n%256 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			var o meta.Object
			if err := json.Unmarshal(v, &o); err != nil {
				return fmt.Errorf("decode %q: %w", k, err)
			}
			skipTo, stop := fn(o)
			if stop {
				return nil
			}
			if target := append(bytes.Clone(base), skipTo...); skipTo != "" && bytes.Compare(target, k) > 0 {
				k, v = c.Seek(target)
				continue
			}
			k, v = c.Next()
		}
		return nil
	})
}

// BlockRefs returns how many objects reference block h.
func (s *Store) BlockRefs(ctx context.Context, h block.Hash) (uint64, error) {
	var n uint64
	err := view(ctx, s.db, func(tx *bbolt.Tx) error {
		if v := tx.Bucket(bktRefs).Get(h[:]); v != nil {
			n = binary.BigEndian.Uint64(v)
		}
		return nil
	})
	return n, err
}

// PendingGC returns the blocks no object references any more, in hash order.
func (s *Store) PendingGC(ctx context.Context) ([]block.Hash, error) {
	var out []block.Hash
	err := view(ctx, s.db, func(tx *bbolt.Tx) error {
		return tx.Bucket(bktGC).ForEach(func(k, _ []byte) error {
			var h block.Hash
			copy(h[:], k)
			out = append(out, h)
			return nil
		})
	})
	return out, err
}
