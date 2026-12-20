package s3api

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/auth"
	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

type fakeAuth struct {
	id  auth.Identity
	err error
}

func (f *fakeAuth) Verify(*http.Request) (auth.Identity, error) { return f.id, f.err }

// fakeBuckets authorizes against in-memory grants, like the real service.
type fakeBuckets struct {
	buckets   map[string]meta.Bucket
	createErr error
	deleteErr error
	listErr   error
	created   []string
	deleted   []string
}

func newFakeBuckets() *fakeBuckets {
	return &fakeBuckets{buckets: map[string]meta.Bucket{
		"photos": {
			Name:      "photos",
			CreatedAt: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC),
			Grants:    map[string]meta.Permission{"JKOWNER": meta.PermAll, "JKREADER": meta.PermRead},
		},
	}}
}

func (f *fakeBuckets) Create(_ context.Context, _ bucket.Caller, name string) error {
	if f.createErr != nil {
		return f.createErr
	}
	f.created = append(f.created, name)
	return nil
}

func (f *fakeBuckets) Delete(_ context.Context, _ bucket.Caller, name string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, name)
	return nil
}

func (f *fakeBuckets) Authorize(_ context.Context, c bucket.Caller, name string, need meta.Permission) (meta.Bucket, error) {
	b, ok := f.buckets[name]
	if !ok {
		return meta.Bucket{}, meta.ErrBucketNotFound
	}
	if !b.Allows(c.AccessKeyID, need) {
		return meta.Bucket{}, bucket.ErrAccessDenied
	}
	return b, nil
}

func (f *fakeBuckets) List(_ context.Context, c bucket.Caller) ([]meta.Bucket, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []meta.Bucket
	for _, b := range f.buckets {
		if b.Grants[c.AccessKeyID] != 0 {
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b meta.Bucket) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// fakeObjects lets each test script the object service.
type fakeObjects struct {
	put        func(object.PutInput) (meta.Object, error)
	get        func(object.GetInput) (object.GetOutput, error)
	del        func(bucket, key string) error
	deleteMany func(bucket string, keys []string) ([]object.DeleteResult, error)
	list       func(object.ListInput) (object.ListOutput, error)

	createUpload func(object.CreateUploadInput) (meta.Upload, error)
	uploadPart   func(object.UploadPartInput) (meta.Part, error)
	complete     func(object.CompleteInput) (meta.Object, error)
	abort        func(bucket, key, id string) error
	listParts    func(object.ListPartsInput) (object.ListPartsOutput, error)
	listUploads  func(object.ListUploadsInput) (object.ListUploadsOutput, error)
	copyObject   func(object.CopyInput) (meta.Object, error)
	partCopy     func(object.UploadPartCopyInput) (meta.Part, error)
}

func (f *fakeObjects) Copy(_ context.Context, in object.CopyInput) (meta.Object, error) {
	return f.copyObject(in)
}

func (f *fakeObjects) UploadPartCopy(_ context.Context, in object.UploadPartCopyInput) (meta.Part, error) {
	return f.partCopy(in)
}

func (f *fakeObjects) CreateUpload(_ context.Context, in object.CreateUploadInput) (meta.Upload, error) {
	return f.createUpload(in)
}

func (f *fakeObjects) UploadPart(_ context.Context, in object.UploadPartInput) (meta.Part, error) {
	return f.uploadPart(in)
}

func (f *fakeObjects) CompleteUpload(_ context.Context, in object.CompleteInput) (meta.Object, error) {
	return f.complete(in)
}

func (f *fakeObjects) AbortUpload(_ context.Context, bucket, key, id string) error {
	return f.abort(bucket, key, id)
}

func (f *fakeObjects) ListParts(_ context.Context, in object.ListPartsInput) (object.ListPartsOutput, error) {
	return f.listParts(in)
}

func (f *fakeObjects) ListUploads(_ context.Context, in object.ListUploadsInput) (object.ListUploadsOutput, error) {
	return f.listUploads(in)
}

func (f *fakeObjects) Put(_ context.Context, in object.PutInput) (meta.Object, error) {
	return f.put(in)
}

func (f *fakeObjects) Get(_ context.Context, in object.GetInput) (object.GetOutput, error) {
	return f.get(in)
}

func (f *fakeObjects) Head(_ context.Context, in object.GetInput) (object.GetOutput, error) {
	out, err := f.get(in)
	out.Body = nil
	return out, err
}

func (f *fakeObjects) Delete(_ context.Context, bucket, key string) error { return f.del(bucket, key) }

func (f *fakeObjects) DeleteMany(_ context.Context, bucket string, keys []string) ([]object.DeleteResult, error) {
	return f.deleteMany(bucket, keys)
}

func (f *fakeObjects) List(_ context.Context, in object.ListInput) (object.ListOutput, error) {
	return f.list(in)
}

// harness wires a handler to fakes; tests change the fakes, then send requests.
type harness struct {
	auth    *fakeAuth
	buckets *fakeBuckets
	objects *fakeObjects
	logs    bytes.Buffer
	h       http.Handler
}

func newHarness() *harness {
	hs := &harness{
		auth:    &fakeAuth{id: auth.Identity{AccessKeyID: "JKOWNER", CanCreateBucket: true, PayloadHash: auth.UnsignedPayload}},
		buckets: newFakeBuckets(),
		objects: &fakeObjects{},
	}
	hs.h = NewHandler(Options{
		Logger:       slog.New(slog.NewTextHandler(&hs.logs, nil)),
		NewRequestID: func() string { return "REQ1" },
		Now:          fixedClock(25 * time.Millisecond),
		Region:       "jolang",
		Auth:         hs.auth,
		Buckets:      hs.buckets,
		Objects:      hs.objects,
	})
	return hs
}

// as makes the next requests come from accessKeyID.
func (hs *harness) as(accessKeyID string) *harness {
	hs.auth.id.AccessKeyID = accessKeyID
	return hs
}

func (hs *harness) do(method, target, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	return hs.send(r)
}

func (hs *harness) send(r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	hs.h.ServeHTTP(rec, r)
	return rec
}

// wantError asserts an S3 error response with the given status and code.
func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d (body %q)", rec.Code, status, rec.Body.String())
	}
	if rec.Body.Len() == 0 { // HEAD
		return
	}
	if got := decodeError(t, rec.Body.String()); got.Code != code {
		t.Fatalf("code = %q, want %q (message %q)", got.Code, code, got.Message)
	}
}

// readAllBody drains a request body the way the object service does.
func readAllBody(r io.Reader) error {
	_, err := io.Copy(io.Discard, r)
	return err
}
