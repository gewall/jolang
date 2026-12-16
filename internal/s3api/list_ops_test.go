package s3api

import (
	"encoding/base64"
	"encoding/xml"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

func listFake(got *object.ListInput, out object.ListOutput) func(object.ListInput) (object.ListOutput, error) {
	return func(in object.ListInput) (object.ListOutput, error) {
		*got = in
		return out, nil
	}
}

var listed = object.ListOutput{
	Objects: []meta.Object{{
		Key: "photos/a b.jpg", Size: 3, ETag: `"e"`,
		Modified: time.Date(2026, 12, 16, 9, 0, 0, 123_000_000, time.UTC),
	}},
	CommonPrefixes: []string{"photos/2026/"},
	IsTruncated:    true,
	NextAfter:      "photos/2026/",
}

func TestListObjectsV2(t *testing.T) {
	hs := newHarness()
	var in object.ListInput
	hs.objects.list = listFake(&in, listed)

	rec := hs.do("GET", "/photos?list-type=2&prefix=photos%2F&delimiter=%2F&max-keys=2&start-after=photos%2F0", "")

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if in != (object.ListInput{Bucket: "photos", Prefix: "photos/", Delimiter: "/", After: "photos/0", MaxKeys: 2}) {
		t.Fatalf("service input = %+v", in)
	}
	var got listBucketResultV2
	if err := xml.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Name != "photos" || got.KeyCount != 2 || !got.IsTruncated || got.MaxKeys != 2 ||
		len(got.Contents) != 1 || got.Contents[0].Key != "photos/a b.jpg" ||
		got.Contents[0].LastModified != "2026-12-16T09:00:00.123Z" || got.Contents[0].StorageClass != "STANDARD" ||
		len(got.CommonPrefixes) != 1 || got.CommonPrefixes[0].Prefix != "photos/2026/" || got.StartAfter != "photos/0" {
		t.Fatalf("response = %+v", got)
	}

	// The next page resumes exactly where this one ended.
	token := got.NextContinuationToken
	if token == "" {
		t.Fatal("truncated listing without NextContinuationToken")
	}
	hs.do("GET", "/photos?list-type=2&continuation-token="+token, "")
	if in.After != "photos/2026/" {
		t.Fatalf("continuation resumed after %q, want photos/2026/", in.After)
	}
}

func TestListObjectsV2_URLEncoding(t *testing.T) {
	hs := newHarness()
	var in object.ListInput
	hs.objects.list = listFake(&in, listed)

	rec := hs.do("GET", "/photos?list-type=2&encoding-type=url&prefix=photos%2F", "")

	var got listBucketResultV2
	if err := xml.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.EncodingType != "url" || got.Contents[0].Key != "photos%2Fa+b.jpg" || got.Prefix != "photos%2F" {
		t.Fatalf("keys not URL-encoded: %+v", got)
	}
}

func TestListObjectsV1(t *testing.T) {
	hs := newHarness()
	var in object.ListInput
	hs.objects.list = listFake(&in, listed)

	rec := hs.do("GET", "/photos?marker=a&prefix=photos%2F", "")

	if in.After != "a" || in.MaxKeys != object.DefaultMaxKeys {
		t.Fatalf("service input = %+v", in)
	}
	var got listBucketResultV1
	if err := xml.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Marker != "a" || got.NextMarker != "photos/2026/" || !got.IsTruncated {
		t.Fatalf("response = %+v", got)
	}
}

func TestListObjects_Rejections(t *testing.T) {
	tests := []struct {
		name, key, target string
		svcErr            error
		status            int
		code              string
	}{
		{"stranger", "JKSTRANGER", "/photos?list-type=2", nil, http.StatusForbidden, "AccessDenied"},
		{"missing bucket", "JKOWNER", "/missing?list-type=2", nil, http.StatusNotFound, "NoSuchBucket"},
		{"max-keys not a number", "JKOWNER", "/photos?list-type=2&max-keys=lots", nil, http.StatusBadRequest, "InvalidArgument"},
		{"negative max-keys", "JKOWNER", "/photos?max-keys=-1", nil, http.StatusBadRequest, "InvalidArgument"},
		{"unknown encoding-type", "JKOWNER", "/photos?list-type=2&encoding-type=base64", nil, http.StatusBadRequest, "InvalidArgument"},
		{"bad continuation token", "JKOWNER", "/photos?list-type=2&continuation-token=%25%25", nil, http.StatusBadRequest, "InvalidArgument"},
		{"v1 with bad encoding-type", "JKOWNER", "/photos?encoding-type=x", nil, http.StatusBadRequest, "InvalidArgument"},
		{"service failure", "JKOWNER", "/photos?list-type=2", errors.New("boom"), http.StatusInternalServerError, "InternalError"},
		{"v1 service failure", "JKOWNER", "/photos", errors.New("boom"), http.StatusInternalServerError, "InternalError"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hs := newHarness().as(tt.key)
			hs.objects.list = func(object.ListInput) (object.ListOutput, error) { return object.ListOutput{}, tt.svcErr }
			wantError(t, hs.do("GET", tt.target, ""), tt.status, tt.code)
		})
	}
}

func TestContinuationToken_IsOpaqueBase64(t *testing.T) {
	hs := newHarness()
	var in object.ListInput
	hs.objects.list = listFake(&in, listed)
	token := base64.RawURLEncoding.EncodeToString([]byte("photos/z"))

	hs.do("GET", "/photos?list-type=2&continuation-token="+token+"&start-after=ignored", "")

	if in.After != "photos/z" {
		t.Fatalf("After = %q: the token must win over start-after", in.After)
	}
}
