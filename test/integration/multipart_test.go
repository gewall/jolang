package integration

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"net/http"
	"strconv"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const mib = 1 << 20

func startMultipart(t *testing.T, c *s3.Client, key string) string {
	t.Helper()
	out, err := c.CreateMultipartUpload(t.Context(), &s3.CreateMultipartUploadInput{
		Bucket: aws.String("photos"), Key: aws.String(key), ContentType: aws.String("video/mp4"),
		Metadata: map[string]string{"author": "algi"},
	})
	if err != nil {
		t.Fatalf("CreateMultipartUpload: %v", err)
	}
	return aws.ToString(out.UploadId)
}

func putPart(t *testing.T, c *s3.Client, key, id string, n int32, data []byte) types.CompletedPart {
	t.Helper()
	out, err := c.UploadPart(t.Context(), &s3.UploadPartInput{
		Bucket: aws.String("photos"), Key: aws.String(key), UploadId: aws.String(id),
		PartNumber: aws.Int32(n), Body: bytes.NewReader(data),
	})
	if err != nil {
		t.Fatalf("UploadPart(%d): %v", n, err)
	}
	return types.CompletedPart{PartNumber: aws.Int32(n), ETag: out.ETag}
}

func TestMultipartUpload(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	mustCreateBucket(t, e.owner, "photos")
	p1, p2, p3 := payload(5*mib), payload(5*mib+123), []byte("the tail")
	id := startMultipart(t, e.owner, "video.mp4")

	// Parts out of order, part 2 uploaded twice.
	c3 := putPart(t, e.owner, "video.mp4", id, 3, p3)
	putPart(t, e.owner, "video.mp4", id, 2, []byte("draft"))
	c1 := putPart(t, e.owner, "video.mp4", id, 1, p1)
	c2 := putPart(t, e.owner, "video.mp4", id, 2, p2)

	parts, err := e.owner.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String("photos"), Key: aws.String("video.mp4"), UploadId: aws.String(id)})
	if err != nil || len(parts.Parts) != 3 || aws.ToInt64(parts.Parts[1].Size) != int64(len(p2)) {
		t.Fatalf("ListParts = %+v, %v", parts, err)
	}
	uploads, err := e.owner.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String("photos")})
	if err != nil || len(uploads.Uploads) != 1 || aws.ToString(uploads.Uploads[0].UploadId) != id {
		t.Fatalf("ListMultipartUploads = %+v, %v", uploads, err)
	}
	if _, err := e.owner.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("photos")}); apiCode(err) != "BucketNotEmpty" {
		t.Fatalf("DeleteBucket during an upload: %v", err)
	}

	done, err := e.owner.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String("photos"), Key: aws.String("video.mp4"), UploadId: aws.String(id),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{c1, c2, c3}},
	})
	if err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}

	var sums []byte
	for _, p := range [][]byte{p1, p2, p3} {
		s := md5.Sum(p)
		sums = append(sums, s[:]...)
	}
	all := md5.Sum(sums)
	wantETag := `"` + hex.EncodeToString(all[:]) + `-3"`
	if aws.ToString(done.ETag) != wantETag {
		t.Fatalf("ETag = %s, want %s", aws.ToString(done.ETag), wantETag)
	}

	want := append(append(bytes.Clone(p1), p2...), p3...)
	got := getBody(t, e.owner, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("video.mp4")})
	if !bytes.Equal(got, want) {
		t.Fatalf("assembled object: %d bytes that differ from the %d uploaded", len(got), len(want))
	}
	head, err := e.owner.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("video.mp4"), PartNumber: aws.Int32(2),
	})
	if err != nil || aws.ToInt64(head.ContentLength) != int64(len(p2)) || aws.ToInt32(head.PartsCount) != 3 ||
		aws.ToString(head.ContentType) != "video/mp4" || head.Metadata["author"] != "algi" {
		t.Fatalf("HeadObject part 2 = len %d, parts %d, type %q, meta %v (%v)",
			aws.ToInt64(head.ContentLength), aws.ToInt32(head.PartsCount), aws.ToString(head.ContentType), head.Metadata, err)
	}
	part3 := getBody(t, e.owner, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("video.mp4"), PartNumber: aws.Int32(3)})
	if !bytes.Equal(part3, p3) {
		t.Fatalf("part 3 = %q", part3)
	}

	if _, err := e.owner.UploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String("photos"), Key: aws.String("video.mp4"), UploadId: aws.String(id),
		PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("late")),
	}); apiCode(err) != "NoSuchUpload" {
		t.Fatalf("UploadPart after completion: %v", err)
	}
}

func TestMultipartUpload_Rejections(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	mustCreateBucket(t, e.owner, "photos")
	id := startMultipart(t, e.owner, "video.mp4")
	small := putPart(t, e.owner, "video.mp4", id, 1, []byte("too small to be first"))
	last := putPart(t, e.owner, "video.mp4", id, 2, []byte("last"))
	complete := func(parts ...types.CompletedPart) error {
		_, err := e.owner.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
			Bucket: aws.String("photos"), Key: aws.String("video.mp4"), UploadId: aws.String(id),
			MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
		})
		return err
	}

	if err := complete(small, last); apiCode(err) != "EntityTooSmall" {
		t.Fatalf("small first part: %v", err)
	}
	if err := complete(last, small); apiCode(err) != "InvalidPartOrder" {
		t.Fatalf("descending parts: %v", err)
	}
	if err := complete(types.CompletedPart{PartNumber: aws.Int32(1), ETag: aws.String(`"0000"`)}); apiCode(err) != "InvalidPart" {
		t.Fatalf("wrong ETag: %v", err)
	}

	if _, err := e.owner.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket: aws.String("photos"), Key: aws.String("video.mp4"), UploadId: aws.String(id),
	}); err != nil {
		t.Fatalf("AbortMultipartUpload: %v", err)
	}
	if err := complete(small); apiCode(err) != "NoSuchUpload" {
		t.Fatalf("complete after abort: %v", err)
	}
	_, err := e.owner.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("video.mp4")})
	if httpStatus(err) != http.StatusNotFound {
		t.Fatalf("aborted upload left an object: %v", err)
	}
	if _, err := e.owner.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatalf("DeleteBucket after abort: %v", err)
	}

	// A key that may read the bucket cannot write parts into it.
	mustCreateBucket(t, e.owner, "photos")
	if _, err := e.reader.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String("photos"), Key: aws.String("x"),
	}); apiCode(err) != "AccessDenied" {
		t.Fatalf("reader started an upload: %v", err)
	}
}

func TestListMultipartUploads_Paging(t *testing.T) {
	e := setup(t)
	mustCreateBucket(t, e.owner, "photos")
	var ids []string
	for i := range 5 {
		ids = append(ids, startMultipart(t, e.owner, "k"+strconv.Itoa(i%2)))
	}

	var seen []string
	in := &s3.ListMultipartUploadsInput{Bucket: aws.String("photos"), MaxUploads: aws.Int32(2)}
	for page := 0; page < 5; page++ {
		out, err := e.owner.ListMultipartUploads(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range out.Uploads {
			seen = append(seen, aws.ToString(u.UploadId))
		}
		if !aws.ToBool(out.IsTruncated) {
			break
		}
		in.KeyMarker, in.UploadIdMarker = out.NextKeyMarker, out.NextUploadIdMarker
	}
	if len(seen) != len(ids) {
		t.Fatalf("paging returned %d uploads, want %d", len(seen), len(ids))
	}
}
