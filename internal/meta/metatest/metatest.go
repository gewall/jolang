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

	CreateUpload(ctx context.Context, u meta.Upload) error
	GetUpload(ctx context.Context, bucket, key, id string) (meta.Upload, error)
	PutPart(ctx context.Context, bucket, key, id string, p meta.Part) error
	ListParts(ctx context.Context, bucket, key, id string) ([]meta.Part, error)
	CompleteUpload(ctx context.Context, id string, used []meta.PartRef, o meta.Object) error
	AbortUpload(ctx context.Context, bucket, key, id string) error
	ScanUploads(ctx context.Context, bucket, prefix string, fn func(meta.Upload) bool) error

	BlockRefs(ctx context.Context, h block.Hash) (uint64, error)
	PendingGC(ctx context.Context) ([]block.Hash, error)
	GCQueue(ctx context.Context, cutoff time.Time) ([]block.Hash, error)
	Collectable(ctx context.Context, h block.Hash, cutoff time.Time) (bool, error)
	ForgetGC(ctx context.Context, h block.Hash) error
	DeleteKey(ctx context.Context, id string) error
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
	t.Run("uploads", func(t *testing.T) { testUploads(t, newStore(t)) })
	t.Run("complete upload", func(t *testing.T) { testCompleteUpload(t, newStore(t)) })
	t.Run("abort upload", func(t *testing.T) { testAbortUpload(t, newStore(t)) })
	t.Run("scan uploads", func(t *testing.T) { testScanUploads(t, newStore(t)) })
	t.Run("gc queue", func(t *testing.T) { testGCQueue(t, newStore(t)) })
	t.Run("delete key", func(t *testing.T) { testDeleteKey(t, newStore(t)) })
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

func upload(bucket, key, id string) meta.Upload {
	return meta.Upload{
		ID: id, Bucket: bucket, Key: key, Initiated: created,
		Headers: meta.Headers{ContentType: "video/mp4"}, UserMeta: map[string]string{"owner": "algi"},
	}
}

func part(n int, etag string, blocks ...block.Ref) meta.Part {
	var size int64
	for _, b := range blocks {
		size += b.Size
	}
	return meta.Part{Number: n, Size: size, ETag: etag, Modified: created, Blocks: blocks}
}

const uploadID = "0000000000000001aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func mustCreateUpload(t *testing.T, s Store, bucket, key, id string) {
	t.Helper()
	if err := s.CreateUpload(t.Context(), upload(bucket, key, id)); err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
}

func refCount(t *testing.T, s Store, r block.Ref) uint64 {
	t.Helper()
	n, err := s.BlockRefs(t.Context(), r.Hash)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func testUploads(t *testing.T, s Store) {
	ctx := t.Context()
	mustCreateBucket(t, s, "photos")
	mustCreateUpload(t, s, "photos", "big.mp4", uploadID)

	got, err := s.GetUpload(ctx, "photos", "big.mp4", uploadID)
	if err != nil {
		t.Fatalf("GetUpload: %v", err)
	}
	if diff := cmp.Diff(upload("photos", "big.mp4", uploadID), got, equateTime); diff != "" {
		t.Errorf("GetUpload mismatch (-want +got):\n%s", diff)
	}
	for _, miss := range []struct{ bucket, key, id string }{
		{"photos", "other.mp4", uploadID}, {"photos", "big.mp4", "nope"}, {"other", "big.mp4", uploadID},
	} {
		if _, err := s.GetUpload(ctx, miss.bucket, miss.key, miss.id); !errors.Is(err, meta.ErrUploadNotFound) {
			t.Errorf("GetUpload(%v) = %v, want ErrUploadNotFound", miss, err)
		}
	}
	if err := s.CreateUpload(ctx, upload("missing", "k", uploadID)); !errors.Is(err, meta.ErrBucketNotFound) {
		t.Errorf("CreateUpload in a missing bucket = %v, want ErrBucketNotFound", err)
	}

	a, b, c := ref("part-a"), ref("part-b"), ref("part-c")
	if err := s.PutPart(ctx, "photos", "big.mp4", uploadID, part(2, `"e2"`, b)); err != nil {
		t.Fatalf("PutPart: %v", err)
	}
	if err := s.PutPart(ctx, "photos", "big.mp4", uploadID, part(1, `"e1"`, a)); err != nil {
		t.Fatal(err)
	}
	// Uploading part 2 again replaces it and releases the old blocks.
	if err := s.PutPart(ctx, "photos", "big.mp4", uploadID, part(2, `"e2b"`, c)); err != nil {
		t.Fatal(err)
	}
	if refCount(t, s, a) != 1 || refCount(t, s, b) != 0 || refCount(t, s, c) != 1 {
		t.Errorf("refs a=%d b=%d c=%d, want 1, 0, 1", refCount(t, s, a), refCount(t, s, b), refCount(t, s, c))
	}
	parts, err := s.ListParts(ctx, "photos", "big.mp4", uploadID)
	if err != nil {
		t.Fatalf("ListParts: %v", err)
	}
	if len(parts) != 2 || parts[0].Number != 1 || parts[1].Number != 2 || parts[1].ETag != `"e2b"` {
		t.Fatalf("ListParts = %+v, want parts 1 and 2 (the new version)", parts)
	}
	if err := s.PutPart(ctx, "photos", "big.mp4", "nope", part(1, `"x"`)); !errors.Is(err, meta.ErrUploadNotFound) {
		t.Errorf("PutPart to a missing upload = %v, want ErrUploadNotFound", err)
	}
	if _, err := s.ListParts(ctx, "photos", "big.mp4", "nope"); !errors.Is(err, meta.ErrUploadNotFound) {
		t.Errorf("ListParts of a missing upload = %v, want ErrUploadNotFound", err)
	}

	// An unfinished upload keeps its bucket alive.
	if err := s.DeleteBucket(ctx, "photos"); !errors.Is(err, meta.ErrBucketNotEmpty) {
		t.Errorf("DeleteBucket with a pending upload = %v, want ErrBucketNotEmpty", err)
	}
}

func testCompleteUpload(t *testing.T, s Store) {
	ctx := t.Context()
	mustCreateBucket(t, s, "photos")
	old := ref("previous version")
	if err := s.PutObject(ctx, obj("photos", "big.mp4", old)); err != nil {
		t.Fatal(err)
	}
	mustCreateUpload(t, s, "photos", "big.mp4", uploadID)
	a, b, unused := ref("part-a"), ref("part-b"), ref("part-unused")
	for _, p := range []meta.Part{part(1, `"e1"`, a), part(2, `"e2"`, b), part(3, `"e3"`, unused)} {
		if err := s.PutPart(ctx, "photos", "big.mp4", uploadID, p); err != nil {
			t.Fatal(err)
		}
	}
	o := obj("photos", "big.mp4", a, b)
	o.PartSizes = []int64{a.Size, b.Size}

	if err := s.CompleteUpload(ctx, uploadID, []meta.PartRef{{Number: 1, ETag: `"e1"`}, {Number: 2, ETag: `"stale"`}}, o); !errors.Is(err, meta.ErrPartChanged) {
		t.Fatalf("Complete with a stale ETag = %v, want ErrPartChanged", err)
	}
	if err := s.CompleteUpload(ctx, uploadID, []meta.PartRef{{Number: 1, ETag: `"e1"`}, {Number: 4, ETag: `"e4"`}}, o); !errors.Is(err, meta.ErrPartChanged) {
		t.Fatalf("Complete with a missing part = %v, want ErrPartChanged", err)
	}
	if err := s.CompleteUpload(ctx, uploadID, []meta.PartRef{{Number: 1, ETag: `"e1"`}, {Number: 2, ETag: `"e2"`}}, o); err != nil {
		t.Fatalf("CompleteUpload: %v", err)
	}

	got, err := s.GetObject(ctx, "photos", "big.mp4")
	if err != nil {
		t.Fatalf("GetObject after complete: %v", err)
	}
	if diff := cmp.Diff(o, got, equateTime); diff != "" {
		t.Errorf("completed object mismatch (-want +got):\n%s", diff)
	}
	if refCount(t, s, a) != 1 || refCount(t, s, b) != 1 || refCount(t, s, unused) != 0 || refCount(t, s, old) != 0 {
		t.Errorf("refs a=%d b=%d unused=%d old=%d, want 1, 1, 0, 0",
			refCount(t, s, a), refCount(t, s, b), refCount(t, s, unused), refCount(t, s, old))
	}
	pending, _ := s.PendingGC(ctx)
	if !slices.Contains(pending, unused.Hash) || !slices.Contains(pending, old.Hash) || slices.Contains(pending, a.Hash) {
		t.Errorf("GC queue = %v, want the unused part and the old version only", pending)
	}
	if _, err := s.GetUpload(ctx, "photos", "big.mp4", uploadID); !errors.Is(err, meta.ErrUploadNotFound) {
		t.Errorf("upload still present after complete: %v", err)
	}
	if err := s.CompleteUpload(ctx, uploadID, nil, o); !errors.Is(err, meta.ErrUploadNotFound) {
		t.Errorf("second CompleteUpload = %v, want ErrUploadNotFound", err)
	}
}

func testAbortUpload(t *testing.T, s Store) {
	ctx := t.Context()
	mustCreateBucket(t, s, "photos")
	mustCreateUpload(t, s, "photos", "big.mp4", uploadID)
	a := ref("part-a")
	if err := s.PutPart(ctx, "photos", "big.mp4", uploadID, part(1, `"e1"`, a)); err != nil {
		t.Fatal(err)
	}

	if err := s.AbortUpload(ctx, "photos", "big.mp4", uploadID); err != nil {
		t.Fatalf("AbortUpload: %v", err)
	}
	if refCount(t, s, a) != 0 {
		t.Errorf("aborted part still referenced %d times", refCount(t, s, a))
	}
	if err := s.AbortUpload(ctx, "photos", "big.mp4", uploadID); !errors.Is(err, meta.ErrUploadNotFound) {
		t.Errorf("second AbortUpload = %v, want ErrUploadNotFound", err)
	}
	if err := s.DeleteBucket(ctx, "photos"); err != nil {
		t.Errorf("DeleteBucket after abort = %v", err)
	}
}

func testScanUploads(t *testing.T, s Store) {
	ctx := t.Context()
	mustCreateBucket(t, s, "photos")
	mustCreateBucket(t, s, "photos2")
	ids := []string{
		"0000000000000001aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"0000000000000002aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	mustCreateUpload(t, s, "photos", "b", ids[1])
	mustCreateUpload(t, s, "photos", "b", ids[0])
	mustCreateUpload(t, s, "photos", "a", ids[1])
	mustCreateUpload(t, s, "photos", "x/1", ids[0])
	mustCreateUpload(t, s, "photos2", "a", ids[0])

	scan := func(prefix string, stopAfter int) []string {
		t.Helper()
		var got []string
		err := s.ScanUploads(ctx, "photos", prefix, func(u meta.Upload) bool {
			got = append(got, u.Key+"@"+u.ID[15:16])
			return len(got) == stopAfter
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := scan("", 0); !slices.Equal(got, []string{"a@2", "b@1", "b@2", "x/1@1"}) {
		t.Errorf("all uploads = %v", got)
	}
	if got := scan("x/", 0); !slices.Equal(got, []string{"x/1@1"}) {
		t.Errorf("prefix x/ = %v", got)
	}
	if got := scan("", 2); !slices.Equal(got, []string{"a@2", "b@1"}) {
		t.Errorf("stopped scan = %v", got)
	}
}

func testGCQueue(t *testing.T, s Store) {
	ctx := t.Context()
	mustCreateBucket(t, s, "photos")
	a, b := ref("gc-a"), ref("gc-b")
	if err := s.PutObject(ctx, obj("photos", "x", a, b)); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteObject(ctx, "photos", "x"); err != nil {
		t.Fatal(err)
	}

	past := time.Now().Add(-time.Hour)
	collectable := func(r block.Ref, cutoff time.Time) bool {
		t.Helper()
		ok, err := s.Collectable(ctx, r.Hash, cutoff)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if collectable(a, past) || !collectable(a, time.Now().Add(time.Hour)) || !collectable(ref("never seen"), past) {
		t.Fatal("Collectable must hold back a block released after the cutoff, and only that one")
	}
	if q, err := s.GCQueue(ctx, past); err != nil || len(q) != 0 {
		t.Fatalf("queue before a cutoff in the past = %v, %v; want nothing yet", q, err)
	}
	future := time.Now().Add(time.Hour)
	q, err := s.GCQueue(ctx, future)
	if err != nil || len(q) != 2 {
		t.Fatalf("queue = %v, %v; want both blocks", q, err)
	}

	// Referenced again: ForgetGC must not drop it, and it is no longer queued.
	if err := s.PutObject(ctx, obj("photos", "y", a)); err != nil {
		t.Fatal(err)
	}
	if err := s.ForgetGC(ctx, a.Hash); err != nil {
		t.Fatal(err)
	}
	if err := s.ForgetGC(ctx, b.Hash); err != nil {
		t.Fatal(err)
	}
	if q, _ := s.GCQueue(ctx, future); len(q) != 0 {
		t.Fatalf("queue after forgetting = %v, want empty", q)
	}
	if collectable(a, future) {
		t.Fatal("a referenced block is collectable")
	}
	if n := refCount(t, s, a); n != 1 {
		t.Fatalf("ForgetGC changed a live block's references to %d", n)
	}
	if err := s.DeleteObject(ctx, "photos", "y"); err != nil {
		t.Fatal(err)
	}
	if q, _ := s.GCQueue(ctx, future); !slices.Equal(q, []block.Hash{a.Hash}) {
		t.Fatalf("queue = %v, want a again once unreferenced", q)
	}
}

func testDeleteKey(t *testing.T, s Store) {
	ctx := t.Context()
	for _, id := range []string{"JKOWNER", "JKOTHER"} {
		if err := s.CreateKey(ctx, meta.AccessKey{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	mustCreateBucket(t, s, "photos")
	mustCreateBucket(t, s, "videos")
	if err := s.UpdateBucket(ctx, "videos", func(b *meta.Bucket) error {
		b.Grants["JKOTHER"] = meta.PermRead
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteKey(ctx, "JKOWNER"); err != nil {
		t.Fatalf("DeleteKey: %v", err)
	}
	if _, err := s.GetKey(ctx, "JKOWNER"); !errors.Is(err, meta.ErrKeyNotFound) {
		t.Fatalf("key still present: %v", err)
	}
	for _, name := range []string{"photos", "videos"} {
		b, _ := s.GetBucket(ctx, name)
		if _, ok := b.Grants["JKOWNER"]; ok {
			t.Errorf("bucket %s still grants the deleted key", name)
		}
	}
	if b, _ := s.GetBucket(ctx, "videos"); !b.Allows("JKOTHER", meta.PermRead) {
		t.Error("another key's grant was removed")
	}
	if err := s.DeleteKey(ctx, "JKOWNER"); !errors.Is(err, meta.ErrKeyNotFound) {
		t.Errorf("second DeleteKey = %v, want ErrKeyNotFound", err)
	}
}
