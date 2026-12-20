package integration

import (
	"bytes"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestCopyObject(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	mustCreateBucket(t, e.owner, "photos")
	if _, err := e.owner.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("backup")}); err != nil {
		t.Fatal(err)
	}
	data := payload(3*mib + 5)
	src := mustPut(t, e.owner, "photos", "dir/original.bin", data)

	out, err := e.owner.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: aws.String("backup"), Key: aws.String("copy.bin"), CopySource: aws.String("photos/dir/original.bin"),
	})
	if err != nil {
		t.Fatalf("CopyObject: %v", err)
	}
	if aws.ToString(out.CopyObjectResult.ETag) != aws.ToString(src.ETag) {
		t.Fatalf("copy ETag %s, source %s", aws.ToString(out.CopyObjectResult.ETag), aws.ToString(src.ETag))
	}

	// The copy outlives its source: they share blocks, kept by reference counts.
	if _, err := e.owner.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("dir/original.bin")}); err != nil {
		t.Fatal(err)
	}
	if got := getBody(t, e.owner, &s3.GetObjectInput{Bucket: aws.String("backup"), Key: aws.String("copy.bin")}); !bytes.Equal(got, data) {
		t.Fatal("copy content differs after deleting the source")
	}

	// Replacing metadata in place.
	if _, err := e.owner.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: aws.String("backup"), Key: aws.String("copy.bin"), CopySource: aws.String("backup/copy.bin"),
		MetadataDirective: types.MetadataDirectiveReplace, ContentType: aws.String("application/x-archive"),
		Metadata: map[string]string{"tier": "cold"},
	}); err != nil {
		t.Fatalf("CopyObject REPLACE: %v", err)
	}
	head, err := e.owner.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("backup"), Key: aws.String("copy.bin")})
	if err != nil || aws.ToString(head.ContentType) != "application/x-archive" || head.Metadata["tier"] != "cold" {
		t.Fatalf("after REPLACE: type %q meta %v (%v)", aws.ToString(head.ContentType), head.Metadata, err)
	}

	if _, err := e.owner.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: aws.String("backup"), Key: aws.String("copy.bin"), CopySource: aws.String("backup/copy.bin"),
	}); apiCode(err) != "InvalidRequest" {
		t.Fatalf("copy onto itself without REPLACE: %v", err)
	}
	if _, err := e.owner.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: aws.String("backup"), Key: aws.String("x"), CopySource: aws.String("backup/copy.bin"),
		CopySourceIfMatch: aws.String(`"stale"`),
	}); apiCode(err) != "PreconditionFailed" {
		t.Fatalf("copy with a stale source ETag: %v", err)
	}
	if _, err := e.reader.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: aws.String("backup"), Key: aws.String("stolen"), CopySource: aws.String("backup/copy.bin"),
	}); apiCode(err) != "AccessDenied" {
		t.Fatalf("copy by a key without access: %v", err)
	}
}

func TestUploadPartCopy(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	mustCreateBucket(t, e.owner, "photos")
	src := payload(6*mib + 100)
	mustPut(t, e.owner, "photos", "src.bin", src)
	id := startMultipart(t, e.owner, "joined.bin")

	p1, err := e.owner.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
		Bucket: aws.String("photos"), Key: aws.String("joined.bin"), UploadId: aws.String(id), PartNumber: aws.Int32(1),
		CopySource: aws.String("photos/src.bin"), CopySourceRange: aws.String("bytes=0-5242879"),
	})
	if err != nil {
		t.Fatalf("UploadPartCopy: %v", err)
	}
	tail := []byte("appended tail")
	c2 := putPart(t, e.owner, "joined.bin", id, 2, tail)
	if _, err := e.owner.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String("photos"), Key: aws.String("joined.bin"), UploadId: aws.String(id),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{
			{PartNumber: aws.Int32(1), ETag: p1.CopyPartResult.ETag}, c2,
		}},
	}); err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}

	want := append(bytes.Clone(src[:5*mib]), tail...)
	if got := getBody(t, e.owner, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("joined.bin")}); !bytes.Equal(got, want) {
		t.Fatal("object assembled from a copied part differs")
	}
	if _, err := e.owner.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
		Bucket: aws.String("photos"), Key: aws.String("joined.bin"), UploadId: aws.String(id), PartNumber: aws.Int32(1),
		CopySource: aws.String("photos/src.bin"), CopySourceRange: aws.String("bytes=0-99999999"),
	}); err == nil {
		t.Fatal("copy range past the source succeeded")
	}
}
