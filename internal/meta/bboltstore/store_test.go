package bboltstore

import (
	"encoding/binary"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"go.etcd.io/bbolt"

	"github.com/gewall/jolang/internal/block"
	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/meta/metatest"
)

func openStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestContract(t *testing.T) {
	metatest.Run(t, func(t *testing.T) metatest.Store {
		return openStore(t, filepath.Join(t.TempDir(), "meta.db"))
	})
}

func TestOpen_PersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateBucket(t.Context(), meta.Bucket{Name: "photos"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2 := openStore(t, path)
	if _, err := s2.GetBucket(t.Context(), "photos"); err != nil {
		t.Fatalf("bucket lost after reopen: %v", err)
	}
}

func TestOpen_FailsFastWhenLocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	openStore(t, path)

	_, err := Open(path)
	if err == nil || !strings.Contains(err.Error(), "locked by another process") {
		t.Fatalf("got %v, want a lock error", err)
	}
}

func TestOpen_RefusesNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	db, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucket(bktMeta)
		if err != nil {
			return err
		}
		return b.Put(keySchema, binary.BigEndian.AppendUint64(nil, SchemaVersion+1))
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	if _, err := Open(path); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("got %v, want ErrSchemaTooNew", err)
	}
}

func TestOpen_InvalidPath(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "missing-dir", "meta.db")); err == nil {
		t.Fatal("Open in a missing directory succeeded")
	}
}

func TestAdjustRefs_UnderflowAbortsTransaction(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "meta.db"))
	ctx := t.Context()
	if err := s.CreateBucket(ctx, meta.Bucket{Name: "photos"}); err != nil {
		t.Fatal(err)
	}
	// Simulate corruption: an object pointing at a block with no reference.
	ghost := block.Ref{Hash: block.Sum([]byte("ghost")), Size: 5}
	err := s.db.Update(func(tx *bbolt.Tx) error {
		return put(tx.Bucket(bktObjects), objectKey("photos", "a"), meta.Object{Bucket: "photos", Key: "a", Blocks: []block.Ref{ghost}})
	})
	if err != nil {
		t.Fatal(err)
	}

	err = s.DeleteObject(ctx, "photos", "a")
	if err == nil || !strings.Contains(err.Error(), "underflow") {
		t.Fatalf("got %v, want an underflow error", err)
	}
	if _, err := s.GetObject(ctx, "photos", "a"); err != nil {
		t.Fatalf("object deleted despite the aborted transaction: %v", err)
	}
}

func TestCorruptRecordIsReported(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "meta.db"))
	err := s.db.Update(func(tx *bbolt.Tx) error {
		if err := tx.Bucket(bktBuckets).Put([]byte("photos"), []byte("{not json")); err != nil {
			return err
		}
		if err := tx.Bucket(bktKeys).Put([]byte("JKBAD"), []byte("{")); err != nil {
			return err
		}
		return tx.Bucket(bktObjects).Put(objectKey("photos", "a"), []byte("{"))
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	if _, err := s.GetBucket(ctx, "photos"); err == nil {
		t.Error("GetBucket decoded a corrupt record")
	}
	if _, err := s.ListBuckets(ctx); err == nil {
		t.Error("ListBuckets decoded a corrupt record")
	}
	if _, err := s.ListKeys(ctx); err == nil {
		t.Error("ListKeys decoded a corrupt record")
	}
	if err := s.ScanObjects(ctx, "photos", "", "", func(meta.Object) (string, bool) { return "", false }); err == nil {
		t.Error("ScanObjects decoded a corrupt record")
	}
}
