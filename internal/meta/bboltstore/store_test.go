package bboltstore

import (
	"encoding/binary"
	"errors"
	"os"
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

func TestSnapshot_IsAConsistentDatabase(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "meta.db"))
	ctx := t.Context()
	if err := s.CreateBucket(ctx, meta.Bucket{Name: "photos"}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutObject(ctx, meta.Object{Bucket: "photos", Key: "a"}); err != nil {
		t.Fatal(err)
	}

	snap := filepath.Join(t.TempDir(), "snapshot.db")
	f, err := os.Create(snap)
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.Snapshot(ctx, f)
	if cerr := f.Close(); err != nil || cerr != nil || n == 0 {
		t.Fatalf("Snapshot = (%d, %v, %v)", n, err, cerr)
	}

	restored := openStore(t, snap)
	if _, err := restored.GetObject(ctx, "photos", "a"); err != nil {
		t.Fatalf("object missing from the snapshot: %v", err)
	}
}

func TestStats(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "meta.db"))
	ctx := t.Context()
	if err := s.CreateBucket(ctx, meta.Bucket{Name: "photos"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateKey(ctx, meta.AccessKey{ID: "JKA"}); err != nil {
		t.Fatal(err)
	}
	b := block.Ref{Hash: block.Sum([]byte("x")), Size: 1}
	if err := s.PutObject(ctx, meta.Object{Bucket: "photos", Key: "a", Blocks: []block.Ref{b}}); err != nil {
		t.Fatal(err)
	}

	st, err := s.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st != (Stats{Buckets: 1, Keys: 1, Objects: 1, Blocks: 1}) {
		t.Fatalf("Stats = %+v", st)
	}
}

func TestScanRefs(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "meta.db"))
	ctx := t.Context()
	if err := s.CreateBucket(ctx, meta.Bucket{Name: "photos"}); err != nil {
		t.Fatal(err)
	}
	a, b := block.Ref{Hash: block.Sum([]byte("a")), Size: 1}, block.Ref{Hash: block.Sum([]byte("b")), Size: 1}
	if err := s.PutObject(ctx, meta.Object{Bucket: "photos", Key: "k", Blocks: []block.Ref{a, a, b}}); err != nil {
		t.Fatal(err)
	}

	got := map[block.Hash]uint64{}
	if err := s.ScanRefs(ctx, func(h block.Hash, n uint64) error { got[h] = n; return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[a.Hash] != 2 || got[b.Hash] != 1 {
		t.Fatalf("ScanRefs = %v", got)
	}
	stop := errors.New("stop")
	if err := s.ScanRefs(ctx, func(block.Hash, uint64) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("ScanRefs did not stop: %v", err)
	}
}

func TestVerify(t *testing.T) {
	good := filepath.Join(t.TempDir(), "meta.db")
	s, err := Open(good)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Verify(good); err != nil {
		t.Fatalf("Verify(valid) = %v", err)
	}

	write := func(fn func(tx *bbolt.Tx) error) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "other.db")
		db, err := bbolt.Open(p, 0o600, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Update(fn); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		return p
	}
	allBuckets := func(tx *bbolt.Tx) error {
		for _, n := range [][]byte{bktMeta, bktKeys, bktBuckets, bktObjects, bktRefs} {
			if _, err := tx.CreateBucket(n); err != nil {
				return err
			}
		}
		return nil
	}
	tests := []struct {
		name, path, want string
	}{
		{"not a database", func() string {
			p := filepath.Join(t.TempDir(), "junk.db")
			_ = os.WriteFile(p, []byte("not bbolt at all, just text padded out to a page"), 0o600)
			return p
		}(), "open"},
		{"another application's bbolt file", write(func(tx *bbolt.Tx) error { _, err := tx.CreateBucket([]byte("x")); return err }), "not a jolang metadata database"},
		{"no schema version", write(allBuckets), "no schema version"},
		{"newer schema", write(func(tx *bbolt.Tx) error {
			if err := allBuckets(tx); err != nil {
				return err
			}
			return tx.Bucket(bktMeta).Put(keySchema, binary.BigEndian.AppendUint64(nil, SchemaVersion+1))
		}), "newer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Verify(tt.path); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want an error containing %q", err, tt.want)
			}
		})
	}
}
