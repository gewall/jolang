// Package metatest is the contract every metadata store must satisfy.
// Each implementation runs Run from its own tests, so they stay
// interchangeable (Liskov substitution).
package metatest

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/gewall/jolang/internal/block"
	"github.com/gewall/jolang/internal/meta"
)

// Store is the full metadata store surface covered by the contract.
type Store interface {
	CreateBucket(ctx context.Context, b meta.Bucket) error
	GetBucket(ctx context.Context, name string) (meta.Bucket, error)
	UpdateBucket(ctx context.Context, name string, fn func(*meta.Bucket) error) error
	DeleteBucket(ctx context.Context, name string) error
	ListBuckets(ctx context.Context) ([]meta.Bucket, error)

	CreateKey(ctx context.Context, k meta.AccessKey) error
	GetKey(ctx context.Context, id string) (meta.AccessKey, error)
	ListKeys(ctx context.Context) ([]meta.AccessKey, error)

	GetObject(ctx context.Context, bucket, key string) (meta.Object, error)
	PutObject(ctx context.Context, o meta.Object) error
	DeleteObject(ctx context.Context, bucket, key string) error
	ScanObjects(ctx context.Context, bucket, prefix, after string, fn meta.ScanFunc) error

	BlockRefs(ctx context.Context, h block.Hash) (uint64, error)
	PendingGC(ctx context.Context) ([]block.Hash, error)
}

// Run runs the contract against stores made by newStore, one per subtest.
func Run(t *testing.T, newStore func(t *testing.T) Store) {
	t.Run("buckets", func(t *testing.T) { testBuckets(t, newStore(t)) })
	t.Run("bucket update", func(t *testing.T) { testBucketUpdate(t, newStore(t)) })
	t.Run("delete bucket", func(t *testing.T) { testDeleteBucket(t, newStore(t)) })
	t.Run("keys", func(t *testing.T) { testKeys(t, newStore(t)) })
	t.Run("objects", func(t *testing.T) { testObjects(t, newStore(t)) })
	t.Run("block refs", func(t *testing.T) { testBlockRefs(t, newStore(t)) })
	t.Run("scan", func(t *testing.T) { testScan(t, newStore(t)) })
	t.Run("cancelled context", func(t *testing.T) { testCancelled(t, newStore(t)) })
}

var created = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)

// equateTime compares instants, ignoring monotonic readings and locations.
var equateTime = cmpopts.EquateApproxTime(0)

func mustCreateBucket(t *testing.T, s Store, name string) meta.Bucket {
	t.Helper()
	b := meta.Bucket{Name: name, CreatedAt: created, Grants: map[string]meta.Permission{"JKOWNER": meta.PermAll}}
	if err := s.CreateBucket(t.Context(), b); err != nil {
		t.Fatalf("CreateBucket(%s): %v", name, err)
	}
	return b
}

func obj(bucket, key string, blocks ...block.Ref) meta.Object {
	return meta.Object{
		Bucket: bucket, Key: key, Size: 3, ETag: `"etag"`, Modified: created,
		Headers:  meta.Headers{ContentType: "text/plain"},
		UserMeta: map[string]string{"owner": "algi"},
		Blocks:   blocks,
	}
}

func ref(content string) block.Ref {
	return block.Ref{Hash: block.Sum([]byte(content)), Size: int64(len(content))}
}

func testBuckets(t *testing.T, s Store) {
	ctx := t.Context()
	want := mustCreateBucket(t, s, "photos")
	mustCreateBucket(t, s, "backups")

	got, err := s.GetBucket(ctx, "photos")
	if err != nil {
		t.Fatalf("GetBucket: %v", err)
	}
	if diff := cmp.Diff(want, got, equateTime); diff != "" {
		t.Errorf("GetBucket mismatch (-want +got):\n%s", diff)
	}
	if err := s.CreateBucket(ctx, meta.Bucket{Name: "photos"}); !errors.Is(err, meta.ErrBucketExists) {
		t.Errorf("duplicate CreateBucket = %v, want ErrBucketExists", err)
	}
	if _, err := s.GetBucket(ctx, "missing"); !errors.Is(err, meta.ErrBucketNotFound) {
		t.Errorf("GetBucket(missing) = %v, want ErrBucketNotFound", err)
	}
	all, err := s.ListBuckets(ctx)
	if err != nil {
		t.Fatalf("ListBuckets: %v", err)
	}
	var names []string
	for _, b := range all {
		names = append(names, b.Name)
	}
	if !slices.Equal(names, []string{"backups", "photos"}) {
		t.Errorf("ListBuckets names = %v, want sorted [backups photos]", names)
	}
}

func testBucketUpdate(t *testing.T, s Store) {
	ctx := t.Context()
	mustCreateBucket(t, s, "photos")

	err := s.UpdateBucket(ctx, "photos", func(b *meta.Bucket) error {
		b.Grants["JKREADER"] = meta.PermRead
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateBucket: %v", err)
	}
	b, _ := s.GetBucket(ctx, "photos")
	if !b.Allows("JKREADER", meta.PermRead) {
		t.Errorf("grant was not persisted: %v", b.Grants)
	}

	boom := errors.New("boom")
	err = s.UpdateBucket(ctx, "photos", func(b *meta.Bucket) error {
		b.Grants["JKEVIL"] = meta.PermAll
		return boom
	})
	if !errors.Is(err, boom) {
		t.Errorf("UpdateBucket with failing fn = %v, want boom", err)
	}
	if b, _ := s.GetBucket(ctx, "photos"); b.Allows("JKEVIL", meta.PermRead) {
		t.Error("a failed update was persisted")
	}

	err = s.UpdateBucket(ctx, "photos", func(b *meta.Bucket) error { b.Name = "stolen"; return nil })
	if err == nil {
		t.Error("UpdateBucket allowed renaming the bucket")
	}
	if err := s.UpdateBucket(ctx, "missing", func(*meta.Bucket) error { return nil }); !errors.Is(err, meta.ErrBucketNotFound) {
		t.Errorf("UpdateBucket(missing) = %v, want ErrBucketNotFound", err)
	}
}

func testDeleteBucket(t *testing.T, s Store) {
	ctx := t.Context()
	mustCreateBucket(t, s, "photos")
	mustCreateBucket(t, s, "photos2") // shares a name prefix; its objects must not count.
	if err := s.PutObject(ctx, obj("photos2", "a")); err != nil {
		t.Fatal(err)
	}
	if err := s.PutObject(ctx, obj("photos", "a")); err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteBucket(ctx, "photos"); !errors.Is(err, meta.ErrBucketNotEmpty) {
		t.Fatalf("DeleteBucket(non-empty) = %v, want ErrBucketNotEmpty", err)
	}
	if err := s.DeleteObject(ctx, "photos", "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteBucket(ctx, "photos"); err != nil {
		t.Fatalf("DeleteBucket(empty) = %v", err)
	}
	if _, err := s.GetBucket(ctx, "photos"); !errors.Is(err, meta.ErrBucketNotFound) {
		t.Errorf("bucket still there after delete: %v", err)
	}
	if err := s.DeleteBucket(ctx, "photos"); !errors.Is(err, meta.ErrBucketNotFound) {
		t.Errorf("DeleteBucket(missing) = %v, want ErrBucketNotFound", err)
	}
}

func testKeys(t *testing.T, s Store) {
	ctx := t.Context()
	k := meta.AccessKey{ID: "JKAAA", Name: "laptop", SealedSecret: []byte{1, 2, 3}, CanCreateBucket: true, CreatedAt: created}
	if err := s.CreateKey(ctx, k); err != nil {
		t.Fatalf("CreateKey: %v", err)
	}
	if err := s.CreateKey(ctx, meta.AccessKey{ID: "JKBBB", Name: "backup"}); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetKey(ctx, "JKAAA")
	if err != nil {
		t.Fatalf("GetKey: %v", err)
	}
	if diff := cmp.Diff(k, got, equateTime); diff != "" {
		t.Errorf("GetKey mismatch (-want +got):\n%s", diff)
	}
	if err := s.CreateKey(ctx, meta.AccessKey{ID: "JKAAA"}); !errors.Is(err, meta.ErrKeyExists) {
		t.Errorf("duplicate CreateKey = %v, want ErrKeyExists", err)
	}
	if _, err := s.GetKey(ctx, "JKMISSING"); !errors.Is(err, meta.ErrKeyNotFound) {
		t.Errorf("GetKey(missing) = %v, want ErrKeyNotFound", err)
	}
	all, err := s.ListKeys(ctx)
	if err != nil || len(all) != 2 || all[0].ID != "JKAAA" || all[1].ID != "JKBBB" {
		t.Errorf("ListKeys = %v, %v; want JKAAA, JKBBB", all, err)
	}
}

func testObjects(t *testing.T, s Store) {
	ctx := t.Context()
	mustCreateBucket(t, s, "photos")
	want := obj("photos", "2026/ä\x00b.jpg", ref("one"))
	want.Inline = []byte{0, 1, 2}

	if err := s.PutObject(ctx, want); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	got, err := s.GetObject(ctx, "photos", want.Key)
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	if diff := cmp.Diff(want, got, equateTime); diff != "" {
		t.Errorf("GetObject mismatch (-want +got):\n%s", diff)
	}

	replacement := obj("photos", want.Key)
	replacement.Size = 99
	if err := s.PutObject(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetObject(ctx, "photos", want.Key); got.Size != 99 {
		t.Errorf("overwrite not visible: size %d", got.Size)
	}

	if err := s.PutObject(ctx, obj("missing", "a")); !errors.Is(err, meta.ErrBucketNotFound) {
		t.Errorf("PutObject into missing bucket = %v, want ErrBucketNotFound", err)
	}
	if _, err := s.GetObject(ctx, "photos", "nope"); !errors.Is(err, meta.ErrObjectNotFound) {
		t.Errorf("GetObject(missing) = %v, want ErrObjectNotFound", err)
	}
	if err := s.DeleteObject(ctx, "photos", want.Key); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	if err := s.DeleteObject(ctx, "photos", want.Key); !errors.Is(err, meta.ErrObjectNotFound) {
		t.Errorf("second DeleteObject = %v, want ErrObjectNotFound", err)
	}
}

func testBlockRefs(t *testing.T, s Store) {
	ctx := t.Context()
	mustCreateBucket(t, s, "photos")
	a, b := ref("aaa"), ref("bbb")
	refs := func(r block.Ref) uint64 {
		t.Helper()
		n, err := s.BlockRefs(ctx, r.Hash)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	pending := func() []block.Hash {
		t.Helper()
		p, err := s.PendingGC(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	// The same block twice in one object counts twice.
	if err := s.PutObject(ctx, obj("photos", "x", a, a, b)); err != nil {
		t.Fatal(err)
	}
	if refs(a) != 2 || refs(b) != 1 || len(pending()) != 0 {
		t.Fatalf("after put: a=%d b=%d pending=%v, want 2, 1, none", refs(a), refs(b), pending())
	}

	// Overwrite with b only: a is released and queued, b keeps one reference.
	if err := s.PutObject(ctx, obj("photos", "x", b)); err != nil {
		t.Fatal(err)
	}
	if refs(a) != 0 || refs(b) != 1 || !slices.Equal(pending(), []block.Hash{a.Hash}) {
		t.Fatalf("after overwrite: a=%d b=%d pending=%v, want 0, 1, [a]", refs(a), refs(b), pending())
	}

	// Referencing a queued block again takes it off the GC queue.
	if err := s.PutObject(ctx, obj("photos", "y", a)); err != nil {
		t.Fatal(err)
	}
	if refs(a) != 1 || len(pending()) != 0 {
		t.Fatalf("after re-reference: a=%d pending=%v, want 1 and none", refs(a), pending())
	}

	// Deleting releases every block of the object.
	if err := s.DeleteObject(ctx, "photos", "x"); err != nil {
		t.Fatal(err)
	}
	if refs(b) != 0 || !slices.Equal(pending(), []block.Hash{b.Hash}) {
		t.Fatalf("after delete: b=%d pending=%v, want 0 and [b]", refs(b), pending())
	}
}

func testScan(t *testing.T, s Store) {
	ctx := t.Context()
	mustCreateBucket(t, s, "a")
	mustCreateBucket(t, s, "ab")
	for _, k := range []string{"x/1", "x/2", "y/1", "y/2", "z"} {
		if err := s.PutObject(ctx, obj("a", k)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutObject(ctx, obj("ab", "x/9")); err != nil { // must not leak into bucket "a".
		t.Fatal(err)
	}

	scan := func(prefix, after string, fn func(meta.Object) (string, bool)) []string {
		t.Helper()
		var keys []string
		err := s.ScanObjects(ctx, "a", prefix, after, func(o meta.Object) (string, bool) {
			keys = append(keys, o.Key)
			if fn != nil {
				return fn(o)
			}
			return "", false
		})
		if err != nil {
			t.Fatalf("ScanObjects: %v", err)
		}
		return keys
	}

	tests := []struct {
		name          string
		prefix, after string
		fn            func(meta.Object) (string, bool)
		want          []string
	}{
		{"everything in order", "", "", nil, []string{"x/1", "x/2", "y/1", "y/2", "z"}},
		{"prefix", "y/", "", nil, []string{"y/1", "y/2"}},
		{"after is exclusive", "", "x/2", nil, []string{"y/1", "y/2", "z"}},
		{"after between keys", "", "x/15", nil, []string{"x/2", "y/1", "y/2", "z"}},
		{"after before prefix", "y/", "a", nil, []string{"y/1", "y/2"}},
		{"after past prefix", "x/", "y", nil, nil},
		{"stop", "", "", func(o meta.Object) (string, bool) { return "", o.Key == "x/2" }, []string{"x/1", "x/2"}},
		{"skip to", "", "", func(o meta.Object) (string, bool) {
			if o.Key == "x/1" {
				return "x0", false // "x0" is the first key past every "x/..." key
			}
			return "", false
		}, []string{"x/1", "y/1", "y/2", "z"}},
		{"skip backwards is ignored", "", "", func(o meta.Object) (string, bool) {
			return "a", false
		}, []string{"x/1", "x/2", "y/1", "y/2", "z"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := scan(tt.prefix, tt.after, tt.fn); !slices.Equal(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func testCancelled(t *testing.T, s Store) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := s.GetBucket(ctx, "photos"); !errors.Is(err, context.Canceled) {
		t.Errorf("GetBucket = %v, want context.Canceled", err)
	}
	if err := s.PutObject(ctx, obj("photos", "a")); !errors.Is(err, context.Canceled) {
		t.Errorf("PutObject = %v, want context.Canceled", err)
	}
	err := s.ScanObjects(ctx, "photos", "", "", func(meta.Object) (string, bool) { return "", false })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("ScanObjects = %v, want context.Canceled", err)
	}
}
