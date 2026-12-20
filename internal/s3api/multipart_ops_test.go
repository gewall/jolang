package s3api

import (
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

const testUploadID = "0000000000000001aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

var initiated = time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)

func TestCreateMultipartUpload(t *testing.T) {
	hs := newHarness()
	var got object.CreateUploadInput
	hs.objects.createUpload = func(in object.CreateUploadInput) (meta.Upload, error) {
		got = in
		return meta.Upload{ID: testUploadID, Bucket: in.Bucket, Key: in.Key}, nil
	}

	rec := hs.do("POST", "/photos/big.mp4?uploads", "", "Content-Type", "video/mp4", "X-Amz-Meta-Author", "algi")

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp initiateMultipartUploadResult
	if err := xml.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.UploadID != testUploadID || resp.Bucket != "photos" || resp.Key != "big.mp4" {
		t.Fatalf("response = %+v", resp)
	}
	if got.Headers.ContentType != "video/mp4" || got.UserMeta["author"] != "algi" {
		t.Fatalf("service input = %+v", got)
	}
}

func TestCreateMultipartUpload_Rejections(t *testing.T) {
	hs := newHarness().as("JKREADER")
	wantError(t, hs.do("POST", "/photos/big.mp4?uploads", ""), http.StatusForbidden, "AccessDenied")

	hs = newHarness()
	wantError(t, hs.do("POST", "/photos/big.mp4?uploads", "", "X-Amz-Server-Side-Encryption", "aws:kms"),
		http.StatusNotImplemented, "NotImplemented")

	hs.objects.createUpload = func(object.CreateUploadInput) (meta.Upload, error) { return meta.Upload{}, object.ErrInvalidKey }
	wantError(t, hs.do("POST", "/photos/big.mp4?uploads", ""), http.StatusBadRequest, "InvalidArgument")
}

func TestUploadPart(t *testing.T) {
	hs := newHarness()
	var got object.UploadPartInput
	var body string
	hs.objects.uploadPart = func(in object.UploadPartInput) (meta.Part, error) {
		got = in
		b, err := io.ReadAll(in.Body)
		body = string(b)
		return meta.Part{ETag: `"p1"`}, err
	}

	rec := hs.do("PUT", "/photos/big.mp4?partNumber=7&uploadId="+testUploadID, "part data",
		"Content-Md5", b64md5("part data"))

	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"p1"` {
		t.Fatalf("got %d, ETag %q", rec.Code, rec.Header().Get("ETag"))
	}
	if got.PartNumber != 7 || got.UploadID != testUploadID || got.Size != 9 || body != "part data" || len(got.ContentMD5) != 16 {
		t.Fatalf("service input = %+v, body %q", got, body)
	}
}

func TestUploadPart_Rejections(t *testing.T) {
	tests := []struct {
		name, key, query string
		headers          []string
		svcErr           error
		status           int
		code             string
	}{
		{"read-only key", "JKREADER", "partNumber=1&uploadId=" + testUploadID, nil, nil, http.StatusForbidden, "AccessDenied"},
		{"part number 0", "JKOWNER", "partNumber=0&uploadId=" + testUploadID, nil, nil, http.StatusBadRequest, "InvalidArgument"},
		{"part number 10001", "JKOWNER", "partNumber=10001&uploadId=" + testUploadID, nil, nil, http.StatusBadRequest, "InvalidArgument"},
		{"part number not a number", "JKOWNER", "partNumber=one&uploadId=" + testUploadID, nil, nil, http.StatusBadRequest, "InvalidArgument"},
		{"SSE-C requested", "JKOWNER", "partNumber=1&uploadId=" + testUploadID,
			[]string{"X-Amz-Server-Side-Encryption-Customer-Algorithm", "AES256"}, nil, http.StatusNotImplemented, "NotImplemented"},
		{"unknown upload", "JKOWNER", "partNumber=1&uploadId=" + testUploadID, nil, meta.ErrUploadNotFound, http.StatusNotFound, "NoSuchUpload"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hs := newHarness().as(tt.key)
			hs.objects.uploadPart = func(object.UploadPartInput) (meta.Part, error) { return meta.Part{}, tt.svcErr }
			wantError(t, hs.do("PUT", "/photos/big.mp4?"+tt.query, "x", tt.headers...), tt.status, tt.code)
		})
	}
}

const completeBody = `<CompleteMultipartUpload>
  <Part><PartNumber>1</PartNumber><ETag>"e1"</ETag></Part>
  <Part><PartNumber>2</PartNumber><ETag>"e2"</ETag></Part>
</CompleteMultipartUpload>`

func TestCompleteMultipartUpload(t *testing.T) {
	hs := newHarness()
	var got object.CompleteInput
	hs.objects.complete = func(in object.CompleteInput) (meta.Object, error) {
		got = in
		return meta.Object{ETag: `"abc-2"`}, nil
	}

	rec := hs.do("POST", "/photos/videos/big.mp4?uploadId="+testUploadID, completeBody)

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp completeMultipartUploadResult
	if err := xml.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ETag != `"abc-2"` || resp.Key != "videos/big.mp4" || resp.Location != "/photos/videos/big.mp4" {
		t.Fatalf("response = %+v", resp)
	}
	if got.UploadID != testUploadID || len(got.Parts) != 2 || got.Parts[1] != (object.CompletedPart{Number: 2, ETag: `"e2"`}) {
		t.Fatalf("service input = %+v", got)
	}
}

func TestCompleteMultipartUpload_Rejections(t *testing.T) {
	tests := []struct {
		name, key, body string
		svcErr          error
		status          int
		code            string
	}{
		{"read-only key", "JKREADER", completeBody, nil, http.StatusForbidden, "AccessDenied"},
		{"not XML", "JKOWNER", "parts please", nil, http.StatusBadRequest, "MalformedXML"},
		{"too large", "JKOWNER", strings.Repeat(" ", maxCompleteBody+1), nil, http.StatusBadRequest, "MalformedXML"},
		{"no parts", "JKOWNER", completeBody, object.ErrInvalidCompletion, http.StatusBadRequest, "MalformedXML"},
		{"wrong order", "JKOWNER", completeBody, object.ErrInvalidPartOrder, http.StatusBadRequest, "InvalidPartOrder"},
		{"unknown part", "JKOWNER", completeBody, object.ErrInvalidPart, http.StatusBadRequest, "InvalidPart"},
		{"part too small", "JKOWNER", completeBody, object.ErrEntityTooSmall, http.StatusBadRequest, "EntityTooSmall"},
		{"unknown upload", "JKOWNER", completeBody, meta.ErrUploadNotFound, http.StatusNotFound, "NoSuchUpload"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hs := newHarness().as(tt.key)
			hs.objects.complete = func(object.CompleteInput) (meta.Object, error) { return meta.Object{}, tt.svcErr }
			wantError(t, hs.do("POST", "/photos/big.mp4?uploadId="+testUploadID, tt.body), tt.status, tt.code)
		})
	}
}

func TestAbortMultipartUpload(t *testing.T) {
	hs := newHarness()
	var aborted string
	hs.objects.abort = func(b, k, id string) error { aborted = b + "/" + k + "@" + id; return nil }

	if rec := hs.do("DELETE", "/photos/big.mp4?uploadId="+testUploadID, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if aborted != "photos/big.mp4@"+testUploadID {
		t.Fatalf("aborted %q", aborted)
	}

	hs.objects.abort = func(string, string, string) error { return meta.ErrUploadNotFound }
	wantError(t, hs.do("DELETE", "/photos/big.mp4?uploadId="+testUploadID, ""), http.StatusNotFound, "NoSuchUpload")
	wantError(t, newHarness().as("JKREADER").do("DELETE", "/photos/big.mp4?uploadId=x", ""), http.StatusForbidden, "AccessDenied")
}

func TestListParts(t *testing.T) {
	hs := newHarness()
	var got object.ListPartsInput
	hs.objects.listParts = func(in object.ListPartsInput) (object.ListPartsOutput, error) {
		got = in
		return object.ListPartsOutput{
			Upload:      meta.Upload{ID: testUploadID},
			Parts:       []meta.Part{{Number: 3, Size: 10, ETag: `"e3"`, Modified: initiated}},
			IsTruncated: true, NextAfter: 3,
		}, nil
	}

	rec := hs.do("GET", "/photos/big.mp4?uploadId="+testUploadID+"&max-parts=1&part-number-marker=2", "")

	if got.After != 2 || got.MaxParts != 1 || got.UploadID != testUploadID {
		t.Fatalf("service input = %+v", got)
	}
	var resp listPartsResult
	if err := xml.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.UploadID != testUploadID || !resp.IsTruncated || resp.NextPartNumberMarker != 3 || resp.MaxParts != 1 ||
		len(resp.Parts) != 1 || resp.Parts[0].ETag != `"e3"` || resp.Parts[0].LastModified != "2026-12-20T08:00:00.000Z" {
		t.Fatalf("response = %+v", resp)
	}
}

func TestListParts_Rejections(t *testing.T) {
	tests := []struct {
		name, query string
		svcErr      error
		status      int
		code        string
	}{
		{"bad max-parts", "uploadId=x&max-parts=-1", nil, http.StatusBadRequest, "InvalidArgument"},
		{"bad marker", "uploadId=x&part-number-marker=z", nil, http.StatusBadRequest, "InvalidArgument"},
		{"unknown upload", "uploadId=x", meta.ErrUploadNotFound, http.StatusNotFound, "NoSuchUpload"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hs := newHarness()
			hs.objects.listParts = func(object.ListPartsInput) (object.ListPartsOutput, error) {
				return object.ListPartsOutput{}, tt.svcErr
			}
			wantError(t, hs.do("GET", "/photos/big.mp4?"+tt.query, ""), tt.status, tt.code)
		})
	}
	wantError(t, newHarness().as("JKSTRANGER").do("GET", "/photos/big.mp4?uploadId=x", ""), http.StatusForbidden, "AccessDenied")
}

func TestListMultipartUploads(t *testing.T) {
	hs := newHarness()
	var got object.ListUploadsInput
	hs.objects.listUploads = func(in object.ListUploadsInput) (object.ListUploadsOutput, error) {
		got = in
		return object.ListUploadsOutput{
			Uploads:     []meta.Upload{{ID: testUploadID, Key: "videos/a b.mp4", Initiated: initiated}},
			IsTruncated: true, NextKeyMarker: "videos/a b.mp4", NextUploadIDMarker: testUploadID,
		}, nil
	}

	rec := hs.do("GET", "/photos?uploads&prefix=videos%2F&key-marker=a&upload-id-marker=b&max-uploads=1&encoding-type=url", "")

	if got != (object.ListUploadsInput{Bucket: "photos", Prefix: "videos/", KeyMarker: "a", UploadIDMarker: "b", MaxUploads: 1}) {
		t.Fatalf("service input = %+v", got)
	}
	var resp listMultipartUploadsResult
	if err := xml.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Uploads) != 1 || resp.Uploads[0].Key != "videos%2Fa+b.mp4" || resp.Uploads[0].Initiated != "2026-12-20T08:00:00.000Z" ||
		!resp.IsTruncated || resp.NextUploadIDMarker != testUploadID || resp.MaxUploads != 1 || resp.EncodingType != "url" {
		t.Fatalf("response = %+v", resp)
	}
}

func TestListMultipartUploads_Rejections(t *testing.T) {
	tests := []struct {
		name, key, query string
		svcErr           error
		status           int
		code             string
	}{
		{"stranger", "JKSTRANGER", "uploads", nil, http.StatusForbidden, "AccessDenied"},
		{"delimiter", "JKOWNER", "uploads&delimiter=%2F", nil, http.StatusNotImplemented, "NotImplemented"},
		{"bad max-uploads", "JKOWNER", "uploads&max-uploads=lots", nil, http.StatusBadRequest, "InvalidArgument"},
		{"bad encoding-type", "JKOWNER", "uploads&encoding-type=hex", nil, http.StatusBadRequest, "InvalidArgument"},
		{"service failure", "JKOWNER", "uploads", errors.New("boom"), http.StatusInternalServerError, "InternalError"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hs := newHarness().as(tt.key)
			hs.objects.listUploads = func(object.ListUploadsInput) (object.ListUploadsOutput, error) {
				return object.ListUploadsOutput{}, tt.svcErr
			}
			wantError(t, hs.do("GET", "/photos?"+tt.query, ""), tt.status, tt.code)
		})
	}
}

func TestGetObject_PartNumber(t *testing.T) {
	hs := newHarness()
	var got object.GetInput
	hs.objects.get = func(in object.GetInput) (object.GetOutput, error) {
		got = in
		return object.GetOutput{
			Object: storedObject, Range: &object.ByteRange{Start: 0, End: 4},
			Body: io.NopCloser(strings.NewReader("01234")), PartsCount: 2,
		}, nil
	}

	rec := hs.do("GET", "/photos/a.txt?partNumber=1", "")

	if got.PartNumber != 1 || rec.Code != http.StatusPartialContent || rec.Header().Get("X-Amz-Mp-Parts-Count") != "2" {
		t.Fatalf("part %d, status %d, parts count %q", got.PartNumber, rec.Code, rec.Header().Get("X-Amz-Mp-Parts-Count"))
	}
	wantError(t, hs.do("GET", "/photos/a.txt?partNumber=0", ""), http.StatusBadRequest, "InvalidArgument")

	hs.objects.get = getFake("", nil, object.ErrInvalidPartNumber)
	wantError(t, hs.do("GET", "/photos/a.txt?partNumber=9", ""), http.StatusRequestedRangeNotSatisfiable, "InvalidPartNumber")
	hs.objects.get = getFake("", nil, object.ErrRangeWithPart)
	wantError(t, hs.do("GET", "/photos/a.txt?partNumber=1", "", "Range", "bytes=0-1"), http.StatusBadRequest, "InvalidRequest")
}
