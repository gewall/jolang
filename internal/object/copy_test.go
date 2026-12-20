package object

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/gewall/jolang/internal/meta"
)

func TestCopy_SharesBlocksAndKeepsMetadata(t *testing.T) {
	s, m, b := newTestService()
	data := payload(5000)
	src, err := s.Put(t.Context(), PutInput{
		Bucket: "photos", Key: "a.bin", Body: bytes.NewReader(data), Size: 5000,
		Headers: meta.Headers{ContentType: "image/png"}, UserMeta: map[string]string{"author": "algi"},
	})
	if err != nil {
		t.Fatal(err)
	}
	blockFiles := len(b.data)

	dst, err := s.Copy(t.Context(), CopyInput{SrcBucket: "photos", SrcKey: "a.bin", DstBucket: "backup", DstKey: "copy.bin"})
	if err != nil {
		t.Fatalf("Copy: %v", err)
	}

	if len(b.data) != blockFiles {
		t.Fatalf("copy wrote %d new blocks, want none", len(b.data)-blockFiles)
	}
	stored := m.objects[fk("backup", "copy.bin")]
	if stored.ETag != src.ETag || stored.Size != 5000 || stored.Headers.ContentType != "image/png" ||
		stored.UserMeta["author"] != "algi" || len(stored.Blocks) != len(src.Blocks) {
		t.Fatalf("copy = %+v", stored)
	}
	if !dst.Modified.Equal(stored.Modified) {
		t.Fatal("returned and stored copies differ")
	}
	out, err := s.Get(t.Context(), GetInput{Bucket: "backup", Key: "copy.bin"})
	if err != nil || !bytes.Equal(readAll(t, out), data) {
		t.Fatalf("copy content differs (%v)", err)
	}
}

func TestCopy_ReplaceMetadata(t *testing.T) {
	s, m, _ := newTestService()
	put(t, s, "a.txt", []byte("same bytes"))

	_, err := s.Copy(t.Context(), CopyInput{
		SrcBucket: "photos", SrcKey: "a.txt", DstBucket: "photos", DstKey: "a.txt",
		ReplaceMetadata: true, Headers: meta.Headers{ContentType: "text/markdown"}, UserMeta: map[string]string{"v": "2"},
	})
	if err != nil {
		t.Fatalf("Copy onto itself with new metadata: %v", err)
	}
	if o := m.objects[fk("photos", "a.txt")]; o.Headers.ContentType != "text/markdown" || o.UserMeta["v"] != "2" {
		t.Fatalf("metadata not replaced: %+v", o)
	}
}

func TestCopy_Rejections(t *testing.T) {
	tests := []struct {
		name string
		in   CopyInput
		want error
	}{
		{"onto itself without new metadata", CopyInput{SrcBucket: "photos", SrcKey: "a.txt", DstBucket: "photos", DstKey: "a.txt"}, ErrCopyToSelf},
		{"missing source", CopyInput{SrcBucket: "photos", SrcKey: "nope", DstBucket: "photos", DstKey: "b"}, meta.ErrObjectNotFound},
		{"invalid destination key", CopyInput{SrcBucket: "photos", SrcKey: "a.txt", DstBucket: "photos", DstKey: ""}, ErrInvalidKey},
		{"source ETag changed", CopyInput{SrcBucket: "photos", SrcKey: "a.txt", DstBucket: "photos", DstKey: "b",
			Cond: Conditions{IfMatch: `"stale"`}}, ErrPreconditionFailed},
		{"source not modified is a failure for copies", CopyInput{SrcBucket: "photos", SrcKey: "a.txt", DstBucket: "photos", DstKey: "b",
			Cond: Conditions{IfNoneMatch: "*"}}, ErrPreconditionFailed},
		{"new metadata too large", CopyInput{SrcBucket: "photos", SrcKey: "a.txt", DstBucket: "photos", DstKey: "b",
			ReplaceMetadata: true, UserMeta: map[string]string{"k": strings.Repeat("v", 3000)}}, ErrMetadataTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, m, _ := newTestService()
			put(t, s, "a.txt", []byte("source"))
			puts := m.puts

			if _, err := s.Copy(t.Context(), tt.in); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if m.puts != puts {
				t.Fatal("a rejected copy wrote an object")
			}
		})
	}

	s, m, _ := newTestService()
	put(t, s, "a.txt", []byte("source"))
	m.err = meta.ErrBucketNotFound
	if _, err := s.Copy(t.Context(), CopyInput{SrcBucket: "photos", SrcKey: "a.txt", DstBucket: "gone", DstKey: "b"}); !errors.Is(err, meta.ErrBucketNotFound) {
		t.Fatalf("missing destination bucket = %v", err)
	}
}

func TestUploadPartCopy(t *testing.T) {
	s, m, _ := newTestService()
	data := payload(5000)
	put(t, s, "src.bin", data)
	u := startUpload(t, s, "dst.bin")

	tests := []struct {
		name  string
		part  int
		rng   string
		start int
		end   int
	}{
		{"whole object", 1, "", 0, 4999},
		{"range across blocks", 2, "bytes=2000-4100", 2000, 4100},
		{"single byte", 3, "bytes=7-7", 7, 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := s.UploadPartCopy(t.Context(), UploadPartCopyInput{
				SrcBucket: "photos", SrcKey: "src.bin", Range: tt.rng,
				Bucket: "photos", Key: "dst.bin", UploadID: u.ID, PartNumber: tt.part,
			})
			if err != nil {
				t.Fatalf("UploadPartCopy: %v", err)
			}
			want := data[tt.start : tt.end+1]
			if p.Size != int64(len(want)) || p.ETag != etagOf(want) {
				t.Fatalf("part = size %d etag %s, want %d %s", p.Size, p.ETag, len(want), etagOf(want))
			}
			if _, ok := m.parts[u.ID][tt.part]; !ok {
				t.Fatal("part not recorded")
			}
		})
	}
}

func TestUploadPartCopy_Rejections(t *testing.T) {
	tests := []struct {
		name string
		in   UploadPartCopyInput
		want error
	}{
		{"missing source", UploadPartCopyInput{SrcKey: "nope"}, meta.ErrObjectNotFound},
		{"precondition", UploadPartCopyInput{Cond: Conditions{IfMatch: `"stale"`}}, ErrPreconditionFailed},
		{"range past the end", UploadPartCopyInput{Range: "bytes=0-5000"}, ErrInvalidRange},
		{"suffix range", UploadPartCopyInput{Range: "bytes=-10"}, ErrInvalidRange},
		{"open range", UploadPartCopyInput{Range: "bytes=10-"}, ErrInvalidRange},
		{"reversed range", UploadPartCopyInput{Range: "bytes=10-5"}, ErrInvalidRange},
		{"other unit", UploadPartCopyInput{Range: "items=0-1"}, ErrInvalidRange},
		{"no dash", UploadPartCopyInput{Range: "bytes=10"}, ErrInvalidRange},
		{"bad part number", UploadPartCopyInput{PartNumber: 99999}, ErrInvalidPartNumber},
		{"unknown upload", UploadPartCopyInput{UploadID: strings.Repeat("d", 48)}, meta.ErrUploadNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _, _ := newTestService()
			put(t, s, "src.bin", payload(5000))
			u := startUpload(t, s, "dst.bin")
			in := tt.in
			in.SrcBucket, in.Bucket, in.Key = "photos", "photos", "dst.bin"
			if in.SrcKey == "" {
				in.SrcKey = "src.bin"
			}
			if in.UploadID == "" {
				in.UploadID = u.ID
			}
			if in.PartNumber == 0 {
				in.PartNumber = 1
			}

			if _, err := s.UploadPartCopy(t.Context(), in); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}
