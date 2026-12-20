package s3api

import (
	"encoding/xml"
	"net/http"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

var copied = meta.Object{ETag: `"etag1"`, Modified: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}

func TestCopyObject(t *testing.T) {
	hs := newHarness()
	hs.buckets.buckets["backup"] = meta.Bucket{Name: "backup", Grants: map[string]meta.Permission{"JKOWNER": meta.PermAll}}
	var got object.CopyInput
	hs.objects.copyObject = func(in object.CopyInput) (meta.Object, error) { got = in; return copied, nil }

	rec := hs.do("PUT", "/backup/copy%20of%20a.txt", "",
		"X-Amz-Copy-Source", "/photos/dir/a%20b.txt",
		"X-Amz-Copy-Source-If-Match", `"etag1"`,
		"X-Amz-Copy-Source-If-Unmodified-Since", "Wed, 16 Dec 2026 09:00:00 GMT")

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if got.SrcBucket != "photos" || got.SrcKey != "dir/a b.txt" || got.DstBucket != "backup" || got.DstKey != "copy of a.txt" ||
		got.ReplaceMetadata || got.Cond.IfMatch != `"etag1"` || got.Cond.IfUnmodifiedSince.IsZero() {
		t.Fatalf("service input = %+v", got)
	}
	var resp copyObjectResult
	if err := xml.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.ETag != `"etag1"` || resp.LastModified != "2026-12-20T09:00:00.000Z" {
		t.Fatalf("response = %+v (%v)", resp, err)
	}
}

func TestCopyObject_ReplaceMetadata(t *testing.T) {
	hs := newHarness()
	var got object.CopyInput
	hs.objects.copyObject = func(in object.CopyInput) (meta.Object, error) { got = in; return copied, nil }

	hs.do("PUT", "/photos/a.txt", "", "X-Amz-Copy-Source", "photos/a.txt?versionId=null",
		"X-Amz-Metadata-Directive", "replace", "Content-Type", "text/markdown", "X-Amz-Meta-V", "2")

	if !got.ReplaceMetadata || got.Headers.ContentType != "text/markdown" || got.UserMeta["v"] != "2" {
		t.Fatalf("service input = %+v", got)
	}
}

func TestCopyObject_Rejections(t *testing.T) {
	tests := []struct {
		name, key string
		headers   []string
		svcErr    error
		status    int
		code      string
	}{
		{"read-only key cannot write the destination", "JKREADER", []string{"X-Amz-Copy-Source", "photos/a.txt"}, nil, http.StatusForbidden, "AccessDenied"},
		{"no read access to the source", "JKOWNER", []string{"X-Amz-Copy-Source", "secret/a.txt"}, nil, http.StatusNotFound, "NoSuchBucket"},
		{"source without a key", "JKOWNER", []string{"X-Amz-Copy-Source", "photos"}, nil, http.StatusBadRequest, "InvalidArgument"},
		{"source with bad escaping", "JKOWNER", []string{"X-Amz-Copy-Source", "photos/%zz"}, nil, http.StatusBadRequest, "InvalidArgument"},
		{"source with bad query", "JKOWNER", []string{"X-Amz-Copy-Source", "photos/a.txt?%zz"}, nil, http.StatusBadRequest, "InvalidArgument"},
		{"a specific version", "JKOWNER", []string{"X-Amz-Copy-Source", "photos/a.txt?versionId=3"}, nil, http.StatusNotImplemented, "NotImplemented"},
		{"unknown directive", "JKOWNER", []string{"X-Amz-Copy-Source", "photos/a.txt", "X-Amz-Metadata-Directive", "MERGE"}, nil, http.StatusBadRequest, "InvalidArgument"},
		{"encryption requested", "JKOWNER", []string{"X-Amz-Copy-Source", "photos/a.txt", "X-Amz-Server-Side-Encryption", "AES256"}, nil, http.StatusNotImplemented, "NotImplemented"},
		{"onto itself", "JKOWNER", []string{"X-Amz-Copy-Source", "photos/a.txt"}, object.ErrCopyToSelf, http.StatusBadRequest, "InvalidRequest"},
		{"source missing", "JKOWNER", []string{"X-Amz-Copy-Source", "photos/a.txt"}, meta.ErrObjectNotFound, http.StatusNotFound, "NoSuchKey"},
		{"precondition", "JKOWNER", []string{"X-Amz-Copy-Source", "photos/a.txt"}, object.ErrPreconditionFailed, http.StatusPreconditionFailed, "PreconditionFailed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hs := newHarness().as(tt.key)
			hs.objects.copyObject = func(object.CopyInput) (meta.Object, error) { return copied, tt.svcErr }
			wantError(t, hs.do("PUT", "/photos/b.txt", "", tt.headers...), tt.status, tt.code)
		})
	}
}

func TestCopyObject_SourceNeedsReadAccess(t *testing.T) {
	hs := newHarness().as("JKWRITER")
	hs.buckets.buckets["drop"] = meta.Bucket{Name: "drop", Grants: map[string]meta.Permission{"JKWRITER": meta.PermWrite}}

	wantError(t, hs.do("PUT", "/drop/x", "", "X-Amz-Copy-Source", "photos/a.txt"), http.StatusForbidden, "AccessDenied")
}

func TestUploadPartCopy(t *testing.T) {
	hs := newHarness()
	var got object.UploadPartCopyInput
	hs.objects.partCopy = func(in object.UploadPartCopyInput) (meta.Part, error) {
		got = in
		return meta.Part{ETag: `"p"`, Modified: copied.Modified}, nil
	}

	rec := hs.do("PUT", "/photos/big.mp4?partNumber=3&uploadId="+testUploadID, "",
		"X-Amz-Copy-Source", "photos/src.bin", "X-Amz-Copy-Source-Range", "bytes=0-99")

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if got.SrcKey != "src.bin" || got.Range != "bytes=0-99" || got.PartNumber != 3 || got.UploadID != testUploadID {
		t.Fatalf("service input = %+v", got)
	}
	var resp copyPartResult
	if err := xml.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.ETag != `"p"` {
		t.Fatalf("response = %+v (%v)", resp, err)
	}

	wantError(t, hs.do("PUT", "/photos/big.mp4?partNumber=0&uploadId=x", "", "X-Amz-Copy-Source", "photos/src.bin"),
		http.StatusBadRequest, "InvalidArgument")
	wantError(t, newHarness().as("JKREADER").do("PUT", "/photos/big.mp4?partNumber=1&uploadId=x", "", "X-Amz-Copy-Source", "photos/src.bin"),
		http.StatusForbidden, "AccessDenied")
	hs.objects.partCopy = func(object.UploadPartCopyInput) (meta.Part, error) { return meta.Part{}, object.ErrInvalidRange }
	wantError(t, hs.do("PUT", "/photos/big.mp4?partNumber=1&uploadId=x", "", "X-Amz-Copy-Source", "photos/src.bin"),
		http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
}
