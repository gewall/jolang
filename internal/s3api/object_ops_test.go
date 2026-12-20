package s3api

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

var storedObject = meta.Object{
	Bucket: "photos", Key: "a.txt", Size: 10, ETag: `"etag1"`,
	Modified: time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC),
	Headers:  meta.Headers{ContentType: "text/plain", CacheControl: "max-age=60"},
	UserMeta: map[string]string{"author": "algi"},
}

func b64md5(s string) string {
	sum := md5.Sum([]byte(s))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func b64crc32(s string) string {
	return base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, crc32.ChecksumIEEE([]byte(s))))
}

func TestPutObject_PassesRequestToService(t *testing.T) {
	hs := newHarness()
	var got object.PutInput
	var body string
	hs.objects.put = func(in object.PutInput) (meta.Object, error) {
		got = in
		b, err := io.ReadAll(in.Body)
		body = string(b)
		return meta.Object{ETag: `"abc"`}, err
	}

	rec := hs.do("PUT", "/photos/2026/a%20b.txt", "hello",
		"Content-Type", "text/plain",
		"Content-Md5", b64md5("hello"),
		"X-Amz-Meta-Author", "algi",
		"X-Amz-Checksum-Crc32", b64crc32("hello"),
	)

	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"abc"` {
		t.Fatalf("got %d, ETag %q", rec.Code, rec.Header().Get("ETag"))
	}
	if got.Bucket != "photos" || got.Key != "2026/a b.txt" || got.Size != 5 || body != "hello" {
		t.Fatalf("input = %+v, body %q", got, body)
	}
	if got.Headers.ContentType != "text/plain" || got.UserMeta["author"] != "algi" || len(got.ContentMD5) != 16 {
		t.Fatalf("headers not passed: %+v", got)
	}
}

func TestPutObject_Rejections(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		headers []string
		status  int
		code    string
	}{
		{"read-only key", "JKREADER", nil, http.StatusForbidden, "AccessDenied"},
		{"server-side encryption requested", "JKOWNER", []string{"X-Amz-Server-Side-Encryption", "AES256"}, http.StatusNotImplemented, "NotImplemented"},
		{"object lock requested", "JKOWNER", []string{"X-Amz-Object-Lock-Mode", "GOVERNANCE"}, http.StatusNotImplemented, "NotImplemented"},
		{"malformed Content-MD5", "JKOWNER", []string{"Content-Md5", "not base64!"}, http.StatusBadRequest, "InvalidDigest"},
		{"Content-MD5 of the wrong length", "JKOWNER", []string{"Content-Md5", base64.StdEncoding.EncodeToString([]byte("short"))}, http.StatusBadRequest, "InvalidDigest"},
		{"unknown checksum algorithm", "JKOWNER", []string{"X-Amz-Checksum-Md5", "AAAAAAAAAAA="}, http.StatusNotImplemented, "NotImplemented"},
		{"malformed checksum", "JKOWNER", []string{"X-Amz-Checksum-Crc32", "%%%"}, http.StatusBadRequest, "InvalidDigest"},
		{"wrong checksum", "JKOWNER", []string{"X-Amz-Checksum-Crc32", b64crc32("other")}, http.StatusBadRequest, "BadDigest"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hs := newHarness().as(tt.key)
			hs.objects.put = func(in object.PutInput) (meta.Object, error) {
				return meta.Object{}, readAllBody(in.Body)
			}
			wantError(t, hs.do("PUT", "/photos/a.txt", "hello", tt.headers...), tt.status, tt.code)
		})
	}
}

func TestPutObject_AWSChunkedUsesDecodedLength(t *testing.T) {
	hs := newHarness()
	var got object.PutInput
	hs.objects.put = func(in object.PutInput) (meta.Object, error) {
		got = in
		return meta.Object{ETag: `"e"`}, nil
	}

	rec := hs.do("PUT", "/photos/a.txt", "encoded framing that is longer than the object",
		"X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER",
		"X-Amz-Decoded-Content-Length", "5",
		"Content-Encoding", "aws-chunked, gzip")

	if rec.Code != http.StatusOK || got.Size != 5 || got.Headers.ContentEncoding != "gzip" {
		t.Fatalf("status %d, size %d, stored encoding %q", rec.Code, got.Size, got.Headers.ContentEncoding)
	}

	for _, decoded := range []string{"", "-1", "five"} {
		rec := hs.do("PUT", "/photos/a.txt", "x",
			"X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER", "X-Amz-Decoded-Content-Length", decoded)
		wantError(t, rec, http.StatusLengthRequired, "MissingContentLength")
	}
}

func TestStoredEncoding(t *testing.T) {
	tests := map[string]string{
		"":                  "",
		"aws-chunked":       "",
		"AWS-Chunked,gzip":  "gzip",
		"gzip, aws-chunked": "gzip",
		"br, gzip":          "br, gzip",
	}
	for in, want := range tests {
		if got := storedEncoding(in); got != want {
			t.Errorf("storedEncoding(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPutObject_MissingContentLength(t *testing.T) {
	hs := newHarness()
	r := httptest.NewRequest("PUT", "/photos/a.txt", strings.NewReader("hello"))
	r.ContentLength = -1

	wantError(t, hs.send(r), http.StatusLengthRequired, "MissingContentLength")
}

func TestPutObject_ServiceErrors(t *testing.T) {
	tests := []struct {
		err    error
		status int
		code   string
	}{
		{object.ErrEntityTooLarge, http.StatusBadRequest, "EntityTooLarge"},
		{object.ErrSizeMismatch, http.StatusBadRequest, "IncompleteBody"},
		{object.ErrBadDigest, http.StatusBadRequest, "BadDigest"},
		{object.ErrKeyTooLong, http.StatusBadRequest, "KeyTooLongError"},
		{object.ErrMetadataTooLarge, http.StatusBadRequest, "MetadataTooLarge"},
		{meta.ErrBucketNotFound, http.StatusNotFound, "NoSuchBucket"},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			hs := newHarness()
			hs.objects.put = func(object.PutInput) (meta.Object, error) { return meta.Object{}, tt.err }
			wantError(t, hs.do("PUT", "/photos/a.txt", "x"), tt.status, tt.code)
		})
	}
}

func getFake(body string, rng *object.ByteRange, err error) func(object.GetInput) (object.GetOutput, error) {
	return func(object.GetInput) (object.GetOutput, error) {
		out := object.GetOutput{Object: storedObject, Range: rng}
		if body != "" {
			out.Body = io.NopCloser(strings.NewReader(body))
		}
		return out, err
	}
}

func TestGetObject_WholeObject(t *testing.T) {
	hs := newHarness()
	var got object.GetInput
	hs.objects.get = func(in object.GetInput) (object.GetOutput, error) {
		got = in
		return getFake("0123456789", nil, nil)(in)
	}

	rec := hs.do("GET", "/photos/a.txt", "",
		"If-None-Match", `"other"`, "If-Modified-Since", "Mon, 01 Dec 2025 00:00:00 GMT", "If-Unmodified-Since", "garbage")

	if rec.Code != http.StatusOK || rec.Body.String() != "0123456789" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	h := rec.Header()
	want := map[string]string{
		"Content-Type": "text/plain", "Content-Length": "10", "ETag": `"etag1"`,
		"Last-Modified": "Wed, 16 Dec 2026 09:00:00 GMT", "Accept-Ranges": "bytes",
		"Cache-Control": "max-age=60", "X-Amz-Meta-Author": "algi",
	}
	for k, v := range want {
		if h.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, h.Get(k), v)
		}
	}
	if got.Cond.IfNoneMatch != `"other"` || got.Cond.IfModifiedSince.Year() != 2025 || !got.Cond.IfUnmodifiedSince.IsZero() {
		t.Errorf("conditions = %+v (an unparsable date must be absent)", got.Cond)
	}
}

func TestGetObject_DefaultContentType(t *testing.T) {
	hs := newHarness()
	hs.objects.get = func(object.GetInput) (object.GetOutput, error) {
		o := storedObject
		o.Headers = meta.Headers{}
		return object.GetOutput{Object: o, Body: io.NopCloser(strings.NewReader("0123456789"))}, nil
	}

	if ct := hs.do("GET", "/photos/a.txt", "").Header().Get("Content-Type"); ct != "binary/octet-stream" {
		t.Fatalf("Content-Type = %q, want binary/octet-stream", ct)
	}
}

func TestGetObject_Range(t *testing.T) {
	hs := newHarness()
	var gotRange string
	hs.objects.get = func(in object.GetInput) (object.GetOutput, error) {
		gotRange = in.Range
		return getFake("234", &object.ByteRange{Start: 2, End: 4}, nil)(in)
	}

	rec := hs.do("GET", "/photos/a.txt", "", "Range", "bytes=2-4")

	if rec.Code != http.StatusPartialContent || rec.Body.String() != "234" || gotRange != "bytes=2-4" {
		t.Fatalf("got %d %q (range %q)", rec.Code, rec.Body.String(), gotRange)
	}
	if rec.Header().Get("Content-Range") != "bytes 2-4/10" || rec.Header().Get("Content-Length") != "3" {
		t.Fatalf("Content-Range %q, Content-Length %q", rec.Header().Get("Content-Range"), rec.Header().Get("Content-Length"))
	}
}

func TestGetObject_NotModified(t *testing.T) {
	hs := newHarness()
	hs.objects.get = getFake("", nil, object.ErrNotModified)

	rec := hs.do("GET", "/photos/a.txt", "", "If-None-Match", `"etag1"`)

	if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("ETag") != `"etag1"` {
		t.Fatalf("got %d, %d body bytes, ETag %q", rec.Code, rec.Body.Len(), rec.Header().Get("ETag"))
	}
}

func TestGetObject_Errors(t *testing.T) {
	tests := []struct {
		name   string
		key    string
		err    error
		status int
		code   string
	}{
		{"missing key", "JKOWNER", meta.ErrObjectNotFound, http.StatusNotFound, "NoSuchKey"},
		{"precondition", "JKOWNER", object.ErrPreconditionFailed, http.StatusPreconditionFailed, "PreconditionFailed"},
		{"bad range", "JKOWNER", object.ErrInvalidRange, http.StatusRequestedRangeNotSatisfiable, "InvalidRange"},
		{"stranger", "JKSTRANGER", nil, http.StatusForbidden, "AccessDenied"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hs := newHarness().as(tt.key)
			hs.objects.get = getFake("", nil, tt.err)
			wantError(t, hs.do("GET", "/photos/a.txt", ""), tt.status, tt.code)
		})
	}
}

func TestHeadObject(t *testing.T) {
	hs := newHarness()
	hs.objects.get = getFake("0123456789", nil, nil)

	rec := hs.do("HEAD", "/photos/a.txt", "")

	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "10" {
		t.Fatalf("got %d, %d body bytes, Content-Length %q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Length"))
	}
}

type failingBody struct{ sent bool }

func (f *failingBody) Read(p []byte) (int, error) {
	if !f.sent {
		f.sent = true
		return copy(p, "01234"), nil
	}
	return 0, errors.New("block corrupt")
}

func (f *failingBody) Close() error { return nil }

// Durability invariant at the HTTP edge: a read that fails after the headers
// went out aborts the connection, so the client never takes a short body for
// a complete one.
func TestGetObject_FailureMidStreamAbortsConnection(t *testing.T) {
	hs := newHarness()
	hs.objects.get = func(object.GetInput) (object.GetOutput, error) {
		return object.GetOutput{Object: storedObject, Body: &failingBody{}}, nil
	}

	defer func() {
		rec := recover()
		if err, ok := rec.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
			t.Fatalf("recovered %v, want http.ErrAbortHandler", rec)
		}
		if !strings.Contains(hs.logs.String(), "object read aborted") {
			t.Fatalf("abort not logged: %q", hs.logs.String())
		}
	}()
	hs.do("GET", "/photos/a.txt", "")
	t.Fatal("handler returned normally after a failed read")
}

func TestDeleteObject(t *testing.T) {
	hs := newHarness()
	var deleted string
	hs.objects.del = func(b, k string) error { deleted = b + "/" + k; return nil }

	if rec := hs.do("DELETE", "/photos/a.txt", ""); rec.Code != http.StatusNoContent || deleted != "photos/a.txt" {
		t.Fatalf("got %d, deleted %q", rec.Code, deleted)
	}
	wantError(t, newHarness().as("JKREADER").do("DELETE", "/photos/a.txt", ""), http.StatusForbidden, "AccessDenied")

	hs.objects.del = func(string, string) error { return object.ErrInvalidKey }
	wantError(t, hs.do("DELETE", "/photos/a.txt", ""), http.StatusBadRequest, "InvalidArgument")
}

const deleteBody = `<Delete><Object><Key>a.txt</Key></Object><Object><Key>bad</Key></Object><Object><Key>broken</Key></Object></Delete>`

func TestDeleteObjects(t *testing.T) {
	hs := newHarness()
	var gotKeys []string
	hs.objects.deleteMany = func(_ string, keys []string) ([]object.DeleteResult, error) {
		gotKeys = keys
		return []object.DeleteResult{
			{Key: "a.txt"},
			{Key: "bad", Err: object.ErrInvalidKey},
			{Key: "broken", Err: errors.New("disk on fire")},
		}, nil
	}

	rec := hs.do("POST", "/photos?delete", deleteBody, "Content-Md5", b64md5(deleteBody))

	if rec.Code != http.StatusOK || len(gotKeys) != 3 {
		t.Fatalf("got %d, keys %v", rec.Code, gotKeys)
	}
	var got deleteResultXML
	if err := xml.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Deleted) != 1 || got.Deleted[0].Key != "a.txt" || len(got.Errors) != 2 ||
		got.Errors[0].Code != "InvalidArgument" || got.Errors[1].Code != "InternalError" {
		t.Fatalf("result = %+v", got)
	}
	if strings.Contains(rec.Body.String(), "disk on fire") || !strings.Contains(hs.logs.String(), "disk on fire") {
		t.Fatal("internal error must be logged, not returned")
	}
}

func TestDeleteObjects_QuietOmitsSuccesses(t *testing.T) {
	hs := newHarness()
	hs.objects.deleteMany = func(string, []string) ([]object.DeleteResult, error) {
		return []object.DeleteResult{{Key: "a.txt"}}, nil
	}

	rec := hs.do("POST", "/photos?delete", `<Delete><Quiet>true</Quiet><Object><Key>a.txt</Key></Object></Delete>`)

	var got deleteResultXML
	if err := xml.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Deleted) != 0 {
		t.Fatalf("quiet result = %+v, %v", got, err)
	}
}

func TestDeleteObjects_Rejections(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		body    string
		headers []string
		svcErr  error
		status  int
		code    string
	}{
		{"read-only key", "JKREADER", deleteBody, nil, nil, http.StatusForbidden, "AccessDenied"},
		{"not XML", "JKOWNER", "{json}", nil, nil, http.StatusBadRequest, "MalformedXML"},
		{"wrong Content-MD5", "JKOWNER", deleteBody, []string{"Content-Md5", b64md5("other")}, nil, http.StatusBadRequest, "BadDigest"},
		{"invalid Content-MD5", "JKOWNER", deleteBody, []string{"Content-Md5", "!!"}, nil, http.StatusBadRequest, "InvalidDigest"},
		{"too large", "JKOWNER", strings.Repeat("x", maxDeleteBody+1), nil, nil, http.StatusBadRequest, "MalformedXML"},
		{"too many keys", "JKOWNER", deleteBody, nil, object.ErrInvalidDelete, http.StatusBadRequest, "MalformedXML"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hs := newHarness().as(tt.key)
			hs.objects.deleteMany = func(string, []string) ([]object.DeleteResult, error) { return nil, tt.svcErr }
			wantError(t, hs.do("POST", "/photos?delete", tt.body, tt.headers...), tt.status, tt.code)
		})
	}
}
