package bboltstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"go.etcd.io/bbolt"

	"github.com/gewall/jolang/internal/meta"
)

// Multipart uploads live in two bbolt buckets:
//
//	uploads: bucket \x00 key \x00 uploadID -> meta.Upload
//	parts:   uploadID, part number (uint32) -> meta.Part
//
// Upload IDs have a fixed length, so a parts prefix never spans two uploads.
// Part blocks are referenced like object blocks, so garbage collection never
// removes a block a pending upload still needs.

func uploadKey(bucket, key, id string) []byte {
	return []byte(bucket + "\x00" + key + "\x00" + id)
}

func partKey(id string, n int) []byte {
	return binary.BigEndian.AppendUint32([]byte(id), uint32(n)) // #nosec G115 -- 1..10000, checked by the service.
}

func getUpload(tx *bbolt.Tx, bucket, key, id string) (meta.Upload, error) {
	return get[meta.Upload](tx.Bucket(bktUploads), uploadKey(bucket, key, id), meta.ErrUploadNotFound)
}

// CreateUpload records a new multipart upload in an existing bucket.
func (s *Store) CreateUpload(ctx context.Context, u meta.Upload) error {
	return update(ctx, s.db, func(tx *bbolt.Tx) error {
		if tx.Bucket(bktBuckets).Get([]byte(u.Bucket)) == nil {
			return meta.ErrBucketNotFound
		}
		return put(tx.Bucket(bktUploads), uploadKey(u.Bucket, u.Key, u.ID), u)
	})
}

// GetUpload returns the upload id of bucket/key.
func (s *Store) GetUpload(ctx context.Context, bucket, key, id string) (meta.Upload, error) {
	var u meta.Upload
	err := view(ctx, s.db, func(tx *bbolt.Tx) (err error) {
		u, err = getUpload(tx, bucket, key, id)
		return err
	})
	return u, err
}

// PutPart stores a part, replacing an earlier upload of the same number.
func (s *Store) PutPart(ctx context.Context, bucket, key, id string, p meta.Part) error {
	return update(ctx, s.db, func(tx *bbolt.Tx) error {
		if _, err := getUpload(tx, bucket, key, id); err != nil {
			return err
		}
		parts := tx.Bucket(bktParts)
		k := partKey(id, p.Number)
		old, err := get[meta.Part](parts, k, nil)
		if err != nil {
			return err
		}
		if err := put(parts, k, p); err != nil {
			return err
		}
		if err := s.adjustRefs(tx, p.Blocks, 1); err != nil {
			return err
		}
		return s.adjustRefs(tx, old.Blocks, -1)
	})
}

// ListParts returns the parts of an upload in part-number order.
func (s *Store) ListParts(ctx context.Context, bucket, key, id string) ([]meta.Part, error) {
	var out []meta.Part
	err := view(ctx, s.db, func(tx *bbolt.Tx) error {
		if _, err := getUpload(tx, bucket, key, id); err != nil {
			return err
		}
		var err error
		out, err = partsOf(tx, id)
		return err
	})
	return out, err
}

func partsOf(tx *bbolt.Tx, id string) ([]meta.Part, error) {
	var out []meta.Part
	prefix := []byte(id)
	c := tx.Bucket(bktParts).Cursor()
	for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
		var p meta.Part
		if err := json.Unmarshal(v, &p); err != nil {
			return nil, fmt.Errorf("decode part %q: %w", k, err)
		}
		out = append(out, p)
	}
	return out, nil
}

// CompleteUpload turns an upload into object o in one transaction: it checks
// that every part in used is still the version the caller assembled, writes
// o (replacing any object at its key), then drops the upload and all its
// parts. Blocks of o stay referenced; blocks of unused parts are released.
func (s *Store) CompleteUpload(ctx context.Context, id string, used []meta.PartRef, o meta.Object) error {
	return update(ctx, s.db, func(tx *bbolt.Tx) error {
		if _, err := getUpload(tx, o.Bucket, o.Key, id); err != nil {
			return err
		}
		parts := tx.Bucket(bktParts)
		for _, ref := range used {
			p, err := get[meta.Part](parts, partKey(id, ref.Number), meta.ErrPartChanged)
			if err != nil {
				return err
			}
			if p.ETag != ref.ETag {
				return fmt.Errorf("%w: part %d", meta.ErrPartChanged, ref.Number)
			}
		}
		if err := s.putObjectTx(tx, o); err != nil {
			return err
		}
		return s.dropUpload(tx, o.Bucket, o.Key, id)
	})
}

// AbortUpload drops an upload and releases the blocks of its parts.
func (s *Store) AbortUpload(ctx context.Context, bucket, key, id string) error {
	return update(ctx, s.db, func(tx *bbolt.Tx) error {
		if _, err := getUpload(tx, bucket, key, id); err != nil {
			return err
		}
		return s.dropUpload(tx, bucket, key, id)
	})
}

func (s *Store) dropUpload(tx *bbolt.Tx, bucket, key, id string) error {
	all, err := partsOf(tx, id)
	if err != nil {
		return err
	}
	parts := tx.Bucket(bktParts)
	for _, p := range all {
		if err := parts.Delete(partKey(id, p.Number)); err != nil {
			return err
		}
		if err := s.adjustRefs(tx, p.Blocks, -1); err != nil {
			return err
		}
	}
	return tx.Bucket(bktUploads).Delete(uploadKey(bucket, key, id))
}

// ScanUploads calls fn for the uploads of bucket whose key has prefix, in
// key order and, for one key, in initiation order. fn returns true to stop.
func (s *Store) ScanUploads(ctx context.Context, bucket, prefix string, fn func(meta.Upload) bool) error {
	return view(ctx, s.db, func(tx *bbolt.Tx) error {
		pfx := []byte(bucket + "\x00" + prefix)
		c := tx.Bucket(bktUploads).Cursor()
		for k, v := c.Seek(pfx); k != nil && bytes.HasPrefix(k, pfx); k, v = c.Next() {
			var u meta.Upload
			if err := json.Unmarshal(v, &u); err != nil {
				return fmt.Errorf("decode upload %q: %w", k, err)
			}
			if fn(u) {
				return nil
			}
		}
		return nil
	})
}
