package object

import (
	"bytes"
	"errors"
	"testing"

	"github.com/gewall/jolang/internal/meta"
)

func TestSpaceCheck_RefusesOnlyNewData(t *testing.T) {
	low := errors.New("low")
	var full error
	m, b := newFakeMeta(), newFakeBlocks()
	s := NewService(m, b, fixedClock, WithSpaceCheck(func() error { return full }))
	ctx := t.Context()
	put := func(key string, n int) error {
		_, err := s.Put(ctx, PutInput{Bucket: "b", Key: key, Body: bytes.NewReader(make([]byte, n)), Size: int64(n)})
		return err
	}
	if err := put("before", 10); err != nil {
		t.Fatal(err)
	}
	upload, err := s.CreateUpload(ctx, CreateUploadInput{Bucket: "b", Key: "mp"})
	if err != nil {
		t.Fatal(err)
	}
	part, err := s.UploadPart(ctx, UploadPartInput{Bucket: "b", Key: "mp", UploadID: upload.ID, PartNumber: 1, Body: bytes.NewReader([]byte("x")), Size: 1})
	if err != nil {
		t.Fatal(err)
	}

	full = low
	refused := map[string]error{"empty object": put("a", 0), "inline object": put("b", 10), "object with blocks": put("c", 5000)}
	_, refused["copy"] = s.Copy(ctx, CopyInput{SrcBucket: "b", SrcKey: "before", DstBucket: "b", DstKey: "copy"})
	_, refused["new upload"] = s.CreateUpload(ctx, CreateUploadInput{Bucket: "b", Key: "mp2"})
	_, refused["part"] = s.UploadPart(ctx, UploadPartInput{Bucket: "b", Key: "mp", UploadID: upload.ID, PartNumber: 2, Body: bytes.NewReader([]byte("x")), Size: 1})
	for name, err := range refused {
		if !errors.Is(err, low) {
			t.Errorf("%s on a full disk = %v, want it refused", name, err)
		}
	}

	if _, err := s.CompleteUpload(ctx, CompleteInput{Bucket: "b", Key: "mp", UploadID: upload.ID, Parts: []CompletedPart{{Number: 1, ETag: part.ETag}}}); err != nil {
		t.Errorf("completing stored parts on a full disk: %v", err)
	}
	if err := s.Delete(ctx, "b", "before"); err != nil {
		t.Errorf("deleting on a full disk: %v", err)
	}
	if _, err := m.GetObject(ctx, "b", "before"); !errors.Is(err, meta.ErrObjectNotFound) {
		t.Errorf("object still there: %v", err)
	}
}

// The disk can fill up in the middle of a large upload.
func TestSpaceCheck_StopsAnUploadMidway(t *testing.T) {
	low := errors.New("low")
	m, b := newFakeMeta(), newFakeBlocks()
	calls := 0
	s := NewService(m, b, fixedClock, WithSpaceCheck(func() error {
		if calls++; calls > 2 {
			return low
		}
		return nil
	}))
	s.blockSize = 4096
	_, err := s.Put(t.Context(), PutInput{Bucket: "b", Key: "big", Body: bytes.NewReader(make([]byte, 5*4096)), Size: 5 * 4096})
	if !errors.Is(err, low) || m.puts != 0 {
		t.Fatalf("Put = %v with %d metadata commits; want it refused and nothing committed", err, m.puts)
	}
}
