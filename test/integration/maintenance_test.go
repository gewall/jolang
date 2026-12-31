package integration

import (
	"bytes"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/gewall/jolang/internal/auth"
	"github.com/gewall/jolang/internal/block"
	"github.com/gewall/jolang/internal/block/fsstore"
	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/keys"
	"github.com/gewall/jolang/internal/maintenance"
	"github.com/gewall/jolang/internal/meta/bboltstore"
	"github.com/gewall/jolang/internal/object"
	"github.com/gewall/jolang/internal/s3api"
	"github.com/gewall/jolang/internal/secret"
)

// maintEnv is a full stack plus direct access to its block store and a
// maintenance service.
type maintEnv struct {
	client *s3.Client
	blocks *fsstore.Store
	maint  *maintenance.Service
	dir    string
}

func setupMaintenance(t *testing.T) maintEnv {
	t.Helper()
	return setupMaintenanceGrace(t, -time.Second) // every block is past its grace period
}

func setupMaintenanceGrace(t *testing.T, grace time.Duration) maintEnv {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	db, err := bboltstore.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	blocks, err := fsstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	box, _ := secret.NewBox(bytes.Repeat([]byte{3}, secret.KeySize))
	keySvc := keys.NewService(db, box, time.Now)
	creds, err := keySvc.Create(ctx, "owner", true)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s3api.NewHandler(s3api.Options{
		Region:  region,
		Auth:    auth.NewVerifier(keySvc, region, time.Now),
		Buckets: bucket.NewService(db, time.Now),
		Objects: object.NewService(db, blocks, time.Now),
	}))
	t.Cleanup(srv.Close)
	maint := maintenance.NewService(db, blocks, db, maintenance.Config{
		Grace:       grace,
		SnapshotDir: filepath.Join(dir, "snapshots"), SnapshotKeep: 2,
	}, slog.New(slog.DiscardHandler), time.Now)
	return maintEnv{client: newClient(srv.URL, creds), blocks: blocks, maint: maint, dir: dir}
}

// ageBlocks backdates every block file.
func (e maintEnv) ageBlocks(t *testing.T, age time.Duration) {
	t.Helper()
	old := time.Now().Add(-age)
	err := filepath.WalkDir(filepath.Join(e.dir, "blocks"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Chtimes(p, old, old)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (e maintEnv) blockFiles(t *testing.T) (int, int64) {
	t.Helper()
	var n int
	var size int64
	if err := e.blocks.Walk(t.Context(), func(b block.Info) error { n++; size += b.Size; return nil }); err != nil {
		t.Fatal(err)
	}
	return n, size
}

func TestGarbageCollection_ReclaimsSpace(t *testing.T) {
	e := setupMaintenance(t)
	ctx := t.Context()
	mustCreateBucket(t, e.client, "photos")

	kept := payload(2*mib + 10)
	mustPut(t, e.client, "photos", "kept.bin", kept)
	mustPut(t, e.client, "photos", "deleted.bin", payload(3*mib + 20)[mib:]) // distinct content
	mustPut(t, e.client, "photos", "overwritten.bin", bytes.Repeat([]byte("v1"), mib))
	mustPut(t, e.client, "photos", "overwritten.bin", []byte("v2 is small"))
	if _, err := e.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("copy.bin"), CopySource: aws.String("photos/kept.bin"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("kept.bin")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("deleted.bin")}); err != nil {
		t.Fatal(err)
	}
	id := startMultipart(t, e.client, "aborted.bin")
	putPart(t, e.client, "aborted.bin", id, 1, payload(5*mib + 30)[7:])
	if _, err := e.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket: aws.String("photos"), Key: aws.String("aborted.bin"), UploadId: aws.String(id),
	}); err != nil {
		t.Fatal(err)
	}
	before, beforeBytes := e.blockFiles(t)

	r, err := e.maint.CollectGarbage(ctx, false)
	if err != nil {
		t.Fatalf("CollectGarbage: %v", err)
	}

	after, afterBytes := e.blockFiles(t)
	// What must remain: the 3 blocks of copy.bin (shared with the deleted
	// kept.bin). Everything else was released and must be gone.
	if after != 3 || afterBytes != int64(len(kept)) {
		t.Fatalf("after GC: %d block files (%d bytes), want the 3 blocks of copy.bin (%d bytes); before: %d (%d bytes); report %+v",
			after, afterBytes, len(kept), before, beforeBytes, r)
	}
	if r.FreedBytes != beforeBytes-afterBytes {
		t.Fatalf("report says %d bytes freed, the disk says %d", r.FreedBytes, beforeBytes-afterBytes)
	}
	if got := getBody(t, e.client, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("copy.bin")}); !bytes.Equal(got, kept) {
		t.Fatal("the copy lost content to garbage collection")
	}
	if got := getBody(t, e.client, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("overwritten.bin")}); string(got) != "v2 is small" {
		t.Fatalf("overwritten.bin = %q", got)
	}

	// A second run has nothing left to do.
	if r2, err := e.maint.CollectGarbage(ctx, true); err != nil || r2.Deleted+r2.Orphans != 0 {
		t.Fatalf("second GC = %+v, %v; want nothing to delete", r2, err)
	}
}

func TestGarbageCollection_SweepRemovesOrphans(t *testing.T) {
	e := setupMaintenance(t)
	mustCreateBucket(t, e.client, "photos")
	mustPut(t, e.client, "photos", "live.bin", payload(mib+1))
	// A block written by an upload that crashed before committing.
	orphan := payload(5000)[3:]
	if err := e.blocks.Put(t.Context(), block.Sum(orphan), orphan); err != nil {
		t.Fatal(err)
	}

	queued, err := e.maint.CollectGarbage(t.Context(), false)
	if err != nil || queued.Deleted != 0 {
		t.Fatalf("queue-only GC = %+v, %v: an orphan is never queued", queued, err)
	}
	swept, err := e.maint.CollectGarbage(t.Context(), true)
	if err != nil || swept.Orphans != 1 || swept.OrphansBytes != int64(len(orphan)) {
		t.Fatalf("sweep = %+v, %v; want exactly the orphan", swept, err)
	}
	if got := getBody(t, e.client, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("live.bin")}); len(got) != mib+1 {
		t.Fatal("the sweep damaged a live object")
	}
}

func TestScrub_DetectsDamageOnDisk(t *testing.T) {
	e := setupMaintenance(t)
	mustCreateBucket(t, e.client, "photos")
	mustPut(t, e.client, "photos", "a.bin", payload(2*mib+5))

	healthy, err := e.maint.Scrub(t.Context())
	if err != nil || !healthy.Healthy() || healthy.Checked != 3 {
		t.Fatalf("scrub of an intact store = %+v, %v", healthy, err)
	}

	var files []string
	_ = filepath.Walk(filepath.Join(e.dir, "blocks"), func(p string, info os.FileInfo, _ error) error {
		if info != nil && !info.IsDir() {
			files = append(files, p)
		}
		return nil
	})
	rotten, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	rotten[len(rotten)/2] ^= 0xff
	if err := os.WriteFile(files[0], rotten, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(files[1]); err != nil {
		t.Fatal(err)
	}

	r, err := e.maint.Scrub(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Corrupt) != 1 || len(r.Missing) != 1 {
		t.Fatalf("scrub = %d corrupt, %d missing; want 1 and 1", len(r.Corrupt), len(r.Missing))
	}
	// And the damage is never served as data: the read fails instead.
	out, err := e.client.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("a.bin")})
	if err == nil {
		_, err = io.ReadAll(out.Body)
		out.Body.Close()
	}
	if err == nil {
		t.Fatal("a damaged object was served completely")
	}
}

func TestSnapshot_CopiesLiveMetadata(t *testing.T) {
	e := setupMaintenance(t)
	mustCreateBucket(t, e.client, "photos")
	mustPut(t, e.client, "photos", "a.txt", []byte("in the snapshot"))

	r, err := e.maint.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := bboltstore.Verify(r.Path); err != nil {
		t.Fatalf("snapshot is not a usable database: %v", err)
	}
	snap, err := bboltstore.Open(r.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if o, err := snap.GetObject(t.Context(), "photos", "a.txt"); err != nil || o.Size != int64(len("in the snapshot")) {
		t.Fatalf("snapshot object = %+v, %v", o, err)
	}
}

// A deleted object's blocks are as old as the object, but became garbage
// only now. A sweep must give them the full grace period all the same:
// backups and restored snapshots rely on it.
func TestGarbageCollection_SweepHonoursGraceOfDeletedObjects(t *testing.T) {
	e := setupMaintenanceGrace(t, time.Hour)
	mustCreateBucket(t, e.client, "photos")
	mustPut(t, e.client, "photos", "old.bin", payload(2*mib))
	e.ageBlocks(t, 72*time.Hour)
	before, _ := e.blockFiles(t)
	if _, err := e.client.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("old.bin")}); err != nil {
		t.Fatal(err)
	}

	r, err := e.maint.CollectGarbage(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	if after, _ := e.blockFiles(t); after != before || r.Orphans != 0 {
		t.Fatalf("%d of %d blocks left right after the delete (%+v); want all kept for the grace period", after, before, r)
	}
}
