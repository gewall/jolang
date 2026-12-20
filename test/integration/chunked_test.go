package integration

import (
	"bytes"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// unseekable hides Seek, as a pipe or stdin would.
func unseekable(b []byte) io.Reader { return struct{ io.Reader }{bytes.NewReader(b)} }

// Over HTTPS the SDK sends a seekable body as UNSIGNED-PAYLOAD with a
// checksum header, and a stream with an explicit checksum algorithm as
// aws-chunked with the checksum in a trailer. All must round-trip intact.
func TestHTTPS_AWSChunkedUploads(t *testing.T) {
	e := setupTLS(t)
	ctx := t.Context()
	mustCreateBucket(t, e.owner, "photos")

	small, big := []byte("hello over TLS"), payload(3*mib+777)
	mustPut(t, e.owner, "photos", "small.txt", small)
	if !e.payloads.seen("UNSIGNED-PAYLOAD") {
		t.Fatalf("seekable body: modes seen %v", e.payloads.modes)
	}
	if _, err := e.owner.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("big.bin"),
		Body: unseekable(big), ContentLength: aws.Int64(int64(len(big))),
	}); err != nil {
		t.Fatalf("streamed PutObject: %v", err)
	}
	for key, want := range map[string][]byte{"small.txt": small, "big.bin": big} {
		if got := getBody(t, e.owner, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String(key)}); !bytes.Equal(got, want) {
			t.Fatalf("%s: got %d bytes that differ from the %d uploaded", key, len(got), len(want))
		}
	}

	// An explicit checksum algorithm goes in the trailer too.
	if _, err := e.owner.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("sha.bin"),
		Body: unseekable(big), ContentLength: aws.Int64(int64(len(big))),
		ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
	}); err != nil {
		t.Fatalf("PutObject with a SHA-256 trailer: %v", err)
	}
	if !e.payloads.seen("STREAMING-UNSIGNED-PAYLOAD-TRAILER") {
		t.Fatalf("the SDK did not use aws-chunked; modes seen: %v", e.payloads.modes)
	}
	if _, err := e.owner.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("crc64.bin"),
		Body: unseekable(big), ContentLength: aws.Int64(int64(len(big))),
		ChecksumAlgorithm: types.ChecksumAlgorithmCrc64nvme,
	}); err != nil {
		t.Fatalf("PutObject with a CRC64NVME trailer: %v", err)
	}

	for key, want := range map[string][]byte{"sha.bin": big, "crc64.bin": big} {
		if got := getBody(t, e.owner, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String(key)}); !bytes.Equal(got, want) {
			t.Fatalf("%s differs from the upload", key)
		}
	}

	id := startMultipart(t, e.owner, "video.mp4")
	p1, p2 := payload(5*mib), []byte("end")
	c1 := putPart(t, e.owner, "video.mp4", id, 1, p1)
	out, err := e.owner.UploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String("photos"), Key: aws.String("video.mp4"), UploadId: aws.String(id),
		PartNumber: aws.Int32(2), Body: unseekable(p2), ContentLength: aws.Int64(int64(len(p2))),
		ChecksumAlgorithm: types.ChecksumAlgorithmCrc32c,
	})
	if err != nil {
		t.Fatalf("streamed UploadPart: %v", err)
	}
	c2 := types.CompletedPart{PartNumber: aws.Int32(2), ETag: out.ETag}
	if _, err := e.owner.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String("photos"), Key: aws.String("video.mp4"), UploadId: aws.String(id),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{c1, c2}},
	}); err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}
	want := append(bytes.Clone(p1), p2...)
	if got := getBody(t, e.owner, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("video.mp4")}); !bytes.Equal(got, want) {
		t.Fatal("multipart object over HTTPS differs from its parts")
	}
}
