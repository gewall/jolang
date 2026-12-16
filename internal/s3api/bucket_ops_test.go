package s3api

import (
	"encoding/xml"
	"net/http"
	"testing"

	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/meta"
)

func TestListBuckets(t *testing.T) {
	hs := newHarness()

	rec := hs.do("GET", "/", "")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var got listAllMyBucketsResult
	if err := xml.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("invalid XML: %v", err)
	}
	if got.Owner.ID != "JKOWNER" || len(got.Buckets) != 1 || got.Buckets[0].Name != "photos" ||
		got.Buckets[0].CreationDate != "2026-12-01T08:00:00.000Z" {
		t.Fatalf("unexpected listing %+v", got)
	}
}

func TestListBuckets_StrangerSeesNone(t *testing.T) {
	hs := newHarness().as("JKSTRANGER")

	var got listAllMyBucketsResult
	if err := xml.Unmarshal(hs.do("GET", "/", "").Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Buckets) != 0 {
		t.Fatalf("stranger sees %v", got.Buckets)
	}
}

func TestCreateBucket(t *testing.T) {
	hs := newHarness()

	rec := hs.do("PUT", "/videos", "<CreateBucketConfiguration/>")

	if rec.Code != http.StatusOK || rec.Header().Get("Location") != "/videos" {
		t.Fatalf("got %d, Location %q", rec.Code, rec.Header().Get("Location"))
	}
	if len(hs.buckets.created) != 1 || hs.buckets.created[0] != "videos" {
		t.Fatalf("created = %v", hs.buckets.created)
	}
}

func TestCreateBucket_Errors(t *testing.T) {
	tests := []struct {
		err    error
		status int
		code   string
	}{
		{bucket.ErrInvalidName, http.StatusBadRequest, "InvalidBucketName"},
		{bucket.ErrAccessDenied, http.StatusForbidden, "AccessDenied"},
		{bucket.ErrAlreadyOwnedByYou, http.StatusConflict, "BucketAlreadyOwnedByYou"},
		{bucket.ErrAlreadyExists, http.StatusConflict, "BucketAlreadyExists"},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			hs := newHarness()
			hs.buckets.createErr = tt.err
			wantError(t, hs.do("PUT", "/videos", ""), tt.status, tt.code)
		})
	}
}

func TestHeadBucket(t *testing.T) {
	tests := []struct {
		name, key, bucket string
		status            int
	}{
		{"owner", "JKOWNER", "photos", http.StatusOK},
		{"reader", "JKREADER", "photos", http.StatusOK},
		{"stranger", "JKSTRANGER", "photos", http.StatusForbidden},
		{"missing bucket", "JKOWNER", "missing", http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := newHarness().as(tt.key).do("HEAD", "/"+tt.bucket, "")
			if rec.Code != tt.status || rec.Body.Len() != 0 {
				t.Fatalf("got %d with %d body bytes, want %d and none", rec.Code, rec.Body.Len(), tt.status)
			}
			if tt.status == http.StatusOK && rec.Header().Get("X-Amz-Bucket-Region") != "jolang" {
				t.Fatalf("region header = %q", rec.Header().Get("X-Amz-Bucket-Region"))
			}
		})
	}
}

func TestDeleteBucket(t *testing.T) {
	hs := newHarness()
	if rec := hs.do("DELETE", "/photos", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}

	hs.buckets.deleteErr = meta.ErrBucketNotEmpty
	wantError(t, hs.do("DELETE", "/photos", ""), http.StatusConflict, "BucketNotEmpty")
}

func TestGetBucketLocation(t *testing.T) {
	hs := newHarness()

	rec := hs.do("GET", "/photos?location", "")

	var got locationConstraint
	if err := xml.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Region != "jolang" {
		t.Fatalf("got %+v, %v; want region jolang", got, err)
	}
	wantError(t, newHarness().as("JKSTRANGER").do("GET", "/photos?location", ""), http.StatusForbidden, "AccessDenied")
}
