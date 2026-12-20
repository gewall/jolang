// Package integration runs real S3 clients against a fully wired jolang:
// bbolt metadata, filesystem blocks, SigV4 and the S3 adapter.
package integration

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/gewall/jolang/internal/auth"
	"github.com/gewall/jolang/internal/block/fsstore"
	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/keys"
	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/meta/bboltstore"
	"github.com/gewall/jolang/internal/object"
	"github.com/gewall/jolang/internal/s3api"
	"github.com/gewall/jolang/internal/secret"
)

const region = "jolang"

type env struct {
	url      string
	payloads *payloadLog // x-amz-content-sha256 of every request, in order
	owner    *s3.Client  // may create buckets
	reader   *s3.Client  // a second key, no grants until a test gives some
	readerI  string
	buckets  *bucket.Service
	presign  *s3.PresignClient
	ownerC   keys.Credentials
}

func newClient(url string, c keys.Credentials, httpClient ...*http.Client) *s3.Client {
	return s3.New(s3.Options{
		BaseEndpoint:     aws.String(url),
		Region:           region,
		UsePathStyle:     true,
		Credentials:      credentials.NewStaticCredentialsProvider(c.AccessKeyID, c.SecretAccessKey, ""),
		RetryMaxAttempts: 1,
	}, func(o *s3.Options) {
		if len(httpClient) > 0 {
			o.HTTPClient = httpClient[0]
		}
	})
}

// payloadLog records the payload signing mode of each request.
type payloadLog struct {
	mu    sync.Mutex
	modes []string
}

func (p *payloadLog) add(mode string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.modes = append(p.modes, mode)
}

func (p *payloadLog) seen(mode string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.modes, mode)
}

func setup(t *testing.T) env { return setupServer(t, false) }

// setupTLS serves over HTTPS, where SDKs send aws-chunked bodies with
// trailing checksums instead of signing the payload hash.
func setupTLS(t *testing.T) env { return setupServer(t, true) }

func setupServer(t *testing.T, useTLS bool) env {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	db, err := bboltstore.Open(dir + "/meta.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	blocks, err := fsstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	box, err := secret.NewBox(bytes.Repeat([]byte{1}, secret.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	keySvc := keys.NewService(db, box, time.Now)
	ownerC, err := keySvc.Create(ctx, "owner", true)
	if err != nil {
		t.Fatal(err)
	}
	readerC, err := keySvc.Create(ctx, "reader", false)
	if err != nil {
		t.Fatal(err)
	}
	buckets := bucket.NewService(db, time.Now)
	h := s3api.NewHandler(s3api.Options{
		Region:  region,
		Auth:    auth.NewVerifier(keySvc, region, time.Now),
		Buckets: buckets,
		Objects: object.NewService(db, blocks, time.Now),
	})
	log := &payloadLog{}
	recorder := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(r.Header.Get("X-Amz-Content-Sha256"))
		h.ServeHTTP(w, r)
	})
	var srv *httptest.Server
	if useTLS {
		srv = httptest.NewTLSServer(recorder)
	} else {
		srv = httptest.NewServer(recorder)
	}
	t.Cleanup(srv.Close)

	owner := newClient(srv.URL, ownerC, srv.Client())
	return env{
		url: srv.URL, payloads: log, owner: owner, reader: newClient(srv.URL, readerC, srv.Client()),
		readerI: readerC.AccessKeyID, buckets: buckets, presign: s3.NewPresignClient(owner), ownerC: ownerC,
	}
}

func apiCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return fmt.Sprintf("<not an API error: %v>", err)
}

func httpStatus(err error) int {
	var respErr *awshttp.ResponseError
	if errors.As(err, &respErr) {
		return respErr.HTTPStatusCode()
	}
	return 0
}

func mustCreateBucket(t *testing.T, c *s3.Client, name string) {
	t.Helper()
	if _, err := c.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
		t.Fatalf("CreateBucket(%s): %v", name, err)
	}
}

func mustPut(t *testing.T, c *s3.Client, bucket, key string, data []byte) *s3.PutObjectOutput {
	t.Helper()
	out, err := c.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(data),
	})
	if err != nil {
		t.Fatalf("PutObject(%s/%s): %v", bucket, key, err)
	}
	return out
}

func getBody(t *testing.T, c *s3.Client, in *s3.GetObjectInput) []byte {
	t.Helper()
	out, err := c.GetObject(t.Context(), in)
	if err != nil {
		t.Fatalf("GetObject(%s): %v", aws.ToString(in.Key), err)
	}
	defer out.Body.Close()
	b, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// payload returns n bytes that differ from block to block.
func payload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + i>>13)
	}
	return b
}

func TestBucketLifecycle(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	mustCreateBucket(t, e.owner, "photos")

	list, err := e.owner.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil || len(list.Buckets) != 1 || aws.ToString(list.Buckets[0].Name) != "photos" {
		t.Fatalf("ListBuckets = %+v, %v", list, err)
	}
	if _, err := e.owner.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatalf("HeadBucket: %v", err)
	}
	loc, err := e.owner.GetBucketLocation(ctx, &s3.GetBucketLocationInput{Bucket: aws.String("photos")})
	if err != nil || string(loc.LocationConstraint) != region {
		t.Fatalf("GetBucketLocation = %v, %v", loc.LocationConstraint, err)
	}

	_, err = e.owner.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("photos")})
	if apiCode(err) != "BucketAlreadyOwnedByYou" {
		t.Fatalf("second CreateBucket: %v", err)
	}
	_, err = e.owner.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("Bad_Name")})
	if apiCode(err) != "InvalidBucketName" {
		t.Fatalf("invalid name: %v", err)
	}

	mustPut(t, e.owner, "photos", "a.jpg", []byte("x"))
	_, err = e.owner.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("photos")})
	if apiCode(err) != "BucketNotEmpty" {
		t.Fatalf("delete non-empty bucket: %v", err)
	}
	if _, err := e.owner.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("a.jpg")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.owner.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatalf("DeleteBucket: %v", err)
	}
	_, err = e.owner.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("photos")})
	if httpStatus(err) != http.StatusNotFound {
		t.Fatalf("HeadBucket after delete: %v", err)
	}
}

func TestObjectRoundTrip(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	mustCreateBucket(t, e.owner, "photos")

	tests := []struct {
		name string
		key  string
		data []byte
	}{
		{"empty", "empty.txt", nil},
		{"small, stored inline", "notes/hello world.txt", []byte("hello jolang")},
		{"3.5 MiB, four blocks", "videos/clip (1).bin", payload(3<<20 + 512<<10)},
		{"unicode key", "foto/ümlaut ✓.jpg", payload(5000)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := e.owner.PutObject(ctx, &s3.PutObjectInput{
				Bucket: aws.String("photos"), Key: aws.String(tt.key), Body: bytes.NewReader(tt.data),
				ContentType: aws.String("application/x-test"),
				Metadata:    map[string]string{"author": "algi"},
			})
			if err != nil {
				t.Fatalf("PutObject: %v", err)
			}
			sum := md5.Sum(tt.data)
			wantETag := `"` + hex.EncodeToString(sum[:]) + `"`
			if aws.ToString(out.ETag) != wantETag {
				t.Errorf("ETag = %s, want %s", aws.ToString(out.ETag), wantETag)
			}

			head, err := e.owner.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String(tt.key)})
			if err != nil {
				t.Fatalf("HeadObject: %v", err)
			}
			if aws.ToInt64(head.ContentLength) != int64(len(tt.data)) || aws.ToString(head.ContentType) != "application/x-test" ||
				head.Metadata["author"] != "algi" || aws.ToString(head.ETag) != wantETag {
				t.Errorf("HeadObject = len %d, type %q, meta %v, etag %s",
					aws.ToInt64(head.ContentLength), aws.ToString(head.ContentType), head.Metadata, aws.ToString(head.ETag))
			}

			got := getBody(t, e.owner, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String(tt.key)})
			if !bytes.Equal(got, tt.data) {
				t.Fatalf("GetObject returned %d bytes that differ from the %d uploaded", len(got), len(tt.data))
			}
		})
	}
}

func TestRangeAndConditionalGets(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	mustCreateBucket(t, e.owner, "photos")
	data := payload(2<<20 + 100) // three blocks
	put := mustPut(t, e.owner, "photos", "big.bin", data)

	// A range that crosses the first block boundary.
	got := getBody(t, e.owner, &s3.GetObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("big.bin"), Range: aws.String("bytes=1048570-1048585"),
	})
	if !bytes.Equal(got, data[1048570:1048586]) {
		t.Fatalf("range returned %x", got)
	}

	_, err := e.owner.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("big.bin"), IfNoneMatch: put.ETag,
	})
	if httpStatus(err) != http.StatusNotModified {
		t.Fatalf("If-None-Match with the current ETag: %v, want 304", err)
	}
	_, err = e.owner.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("big.bin"), IfMatch: aws.String(`"stale"`),
	})
	if apiCode(err) != "PreconditionFailed" {
		t.Fatalf("If-Match with a stale ETag: %v", err)
	}
	_, err = e.owner.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("big.bin"), Range: aws.String("bytes=999999999-"),
	})
	if apiCode(err) != "InvalidRange" {
		t.Fatalf("range past the end: %v", err)
	}
	_, err = e.owner.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("missing")})
	var noKey *types.NoSuchKey
	if !errors.As(err, &noKey) {
		t.Fatalf("missing key: %v, want *types.NoSuchKey", err)
	}
}

func TestOverwriteAndDelete(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	mustCreateBucket(t, e.owner, "photos")
	mustPut(t, e.owner, "photos", "a.txt", payload(4<<10))
	mustPut(t, e.owner, "photos", "a.txt", []byte("v2"))

	if got := getBody(t, e.owner, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("a.txt")}); string(got) != "v2" {
		t.Fatalf("after overwrite got %q", got)
	}
	for range 2 { // deleting twice succeeds, as in S3
		if _, err := e.owner.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("a.txt")}); err != nil {
			t.Fatalf("DeleteObject: %v", err)
		}
	}
	_, err := e.owner.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("a.txt")})
	if httpStatus(err) != http.StatusNotFound {
		t.Fatalf("HeadObject after delete: %v", err)
	}
}

func TestDeleteObjects(t *testing.T) {
	e := setup(t)
	mustCreateBucket(t, e.owner, "photos")
	for _, k := range []string{"a", "b", "c"} {
		mustPut(t, e.owner, "photos", k, []byte(k))
	}

	out, err := e.owner.DeleteObjects(t.Context(), &s3.DeleteObjectsInput{
		Bucket: aws.String("photos"),
		Delete: &types.Delete{Objects: []types.ObjectIdentifier{
			{Key: aws.String("a")}, {Key: aws.String("b")}, {Key: aws.String("never-existed")},
		}},
	})
	if err != nil {
		t.Fatalf("DeleteObjects: %v", err)
	}
	if len(out.Deleted) != 3 || len(out.Errors) != 0 {
		t.Fatalf("deleted %d, errors %v", len(out.Deleted), out.Errors)
	}
	list, err := e.owner.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String("photos")})
	if err != nil || len(list.Contents) != 1 || aws.ToString(list.Contents[0].Key) != "c" {
		t.Fatalf("remaining objects = %v, %v", list.Contents, err)
	}
}

func TestListObjectsV2_PaginatorWithDelimiter(t *testing.T) {
	e := setup(t)
	mustCreateBucket(t, e.owner, "photos")
	var wantKeys []string
	for i := range 12 {
		k := fmt.Sprintf("2026/%02d.jpg", i)
		mustPut(t, e.owner, "photos", k, []byte(k))
		wantKeys = append(wantKeys, k)
	}
	for _, k := range []string{"2025/a.jpg", "2025/b.jpg", "2024/x/y.jpg", "readme.txt"} {
		mustPut(t, e.owner, "photos", k, []byte(k))
	}

	// Root level with a delimiter: three folders and one file, two per page.
	var prefixes, files []string
	p := s3.NewListObjectsV2Paginator(e.owner, &s3.ListObjectsV2Input{
		Bucket: aws.String("photos"), Delimiter: aws.String("/"), MaxKeys: aws.Int32(2),
	})
	pages := 0
	for p.HasMorePages() {
		page, err := p.NextPage(t.Context())
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		pages++
		for _, cp := range page.CommonPrefixes {
			prefixes = append(prefixes, aws.ToString(cp.Prefix))
		}
		for _, o := range page.Contents {
			files = append(files, aws.ToString(o.Key))
		}
	}
	if !slices.Equal(prefixes, []string{"2024/", "2025/", "2026/"}) || !slices.Equal(files, []string{"readme.txt"}) || pages != 2 {
		t.Fatalf("prefixes %v, files %v in %d pages", prefixes, files, pages)
	}

	// One folder, five keys per page, every key exactly once.
	var keys []string
	p = s3.NewListObjectsV2Paginator(e.owner, &s3.ListObjectsV2Input{
		Bucket: aws.String("photos"), Prefix: aws.String("2026/"), MaxKeys: aws.Int32(5),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	if !slices.Equal(keys, wantKeys) {
		t.Fatalf("keys = %v, want %v", keys, wantKeys)
	}
}

func TestListObjectsV1(t *testing.T) {
	e := setup(t)
	mustCreateBucket(t, e.owner, "photos")
	for _, k := range []string{"a/1", "a/2", "b"} {
		mustPut(t, e.owner, "photos", k, []byte(k))
	}

	out, err := e.owner.ListObjects(t.Context(), &s3.ListObjectsInput{Bucket: aws.String("photos"), Delimiter: aws.String("/")})
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if len(out.CommonPrefixes) != 1 || aws.ToString(out.CommonPrefixes[0].Prefix) != "a/" || len(out.Contents) != 1 {
		t.Fatalf("ListObjects = prefixes %v, contents %v", out.CommonPrefixes, out.Contents)
	}
}

func TestPresignedURL(t *testing.T) {
	e := setup(t)
	mustCreateBucket(t, e.owner, "photos")
	mustPut(t, e.owner, "photos", "shared/report.pdf", []byte("%PDF-1.7 report"))

	req, err := e.presign.PresignGetObject(t.Context(), &s3.GetObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("shared/report.pdf"),
	}, s3.WithPresignExpires(10*time.Minute))
	if err != nil {
		t.Fatalf("PresignGetObject: %v", err)
	}

	resp, err := http.Get(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "%PDF-1.7 report" {
		t.Fatalf("presigned GET = %d %q", resp.StatusCode, body)
	}

	// The URL grants that one object, not its neighbours.
	tampered := strings.Replace(req.URL, "report.pdf", "other.pdf", 1)
	resp, err = http.Get(tampered)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("tampered presigned URL got %d, want 403", resp.StatusCode)
	}
}

func TestAccessControl(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	mustCreateBucket(t, e.owner, "photos")
	mustPut(t, e.owner, "photos", "a.jpg", []byte("owner data"))
	get := &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("a.jpg")}
	put := func() error {
		_, err := e.reader.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String("photos"), Key: aws.String("b.jpg"), Body: strings.NewReader("x"),
		})
		return err
	}

	// Default deny: a valid key with no grant can do nothing.
	if _, err := e.reader.GetObject(ctx, get); apiCode(err) != "AccessDenied" {
		t.Fatalf("reader GET before grant: %v", err)
	}
	if apiCode(put()) != "AccessDenied" {
		t.Fatal("reader PUT before grant was not denied")
	}
	if _, err := e.reader.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("mine")}); apiCode(err) != "AccessDenied" {
		t.Fatalf("key without create-bucket created a bucket: %v", err)
	}
	if list, err := e.reader.ListBuckets(ctx, &s3.ListBucketsInput{}); err != nil || len(list.Buckets) != 0 {
		t.Fatalf("reader sees buckets %v (%v)", list.Buckets, err)
	}

	// Read-only grant: reading works, writing still does not.
	if err := e.buckets.Grant(ctx, "photos", e.readerI, meta.PermRead); err != nil {
		t.Fatal(err)
	}
	if got := getBody(t, e.reader, get); string(got) != "owner data" {
		t.Fatalf("reader GET after grant = %q", got)
	}
	if apiCode(put()) != "AccessDenied" {
		t.Fatal("read-only key could write")
	}
	if _, err := e.reader.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("photos")}); apiCode(err) != "AccessDenied" {
		t.Fatalf("read-only key could delete the bucket: %v", err)
	}
}

func TestAuthenticationFailures(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	mustCreateBucket(t, e.owner, "photos")

	wrongSecret := newClient(e.url, keys.Credentials{AccessKeyID: e.ownerC.AccessKeyID, SecretAccessKey: "wrong-secret"})
	if _, err := wrongSecret.ListBuckets(ctx, &s3.ListBucketsInput{}); apiCode(err) != "SignatureDoesNotMatch" {
		t.Fatalf("wrong secret: %v", err)
	}
	unknown := newClient(e.url, keys.Credentials{AccessKeyID: "JKUNKNOWN0000000000A", SecretAccessKey: "x"})
	if _, err := unknown.ListBuckets(ctx, &s3.ListBucketsInput{}); apiCode(err) != "InvalidAccessKeyId" {
		t.Fatalf("unknown key: %v", err)
	}
	wrongRegion := s3.New(e.owner.Options(), func(o *s3.Options) { o.Region = "us-east-1" })
	if _, err := wrongRegion.ListBuckets(ctx, &s3.ListBucketsInput{}); apiCode(err) != "AuthorizationHeaderMalformed" {
		t.Fatalf("wrong region: %v", err)
	}

	resp, err := http.Get(e.url + "/photos/a.jpg")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("anonymous GET got %d, want 403", resp.StatusCode)
	}
}

func TestUnsupportedRequestsAreRefusedHonestly(t *testing.T) {
	e := setup(t)
	mustCreateBucket(t, e.owner, "photos")

	_, err := e.owner.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("secret.txt"), Body: strings.NewReader("x"),
		ServerSideEncryption: types.ServerSideEncryptionAes256,
	})
	if apiCode(err) != "NotImplemented" {
		t.Fatalf("SSE request: %v, want NotImplemented rather than an unencrypted object", err)
	}
	_, err = e.owner.GetObjectAcl(t.Context(), &s3.GetObjectAclInput{Bucket: aws.String("photos"), Key: aws.String("x")})
	if apiCode(err) != "NotImplemented" {
		t.Fatalf("GetObjectAcl: %v", err)
	}
}

// A request whose context is cancelled must not leave a visible object.
func TestCancelledUploadLeavesNothing(t *testing.T) {
	e := setup(t)
	mustCreateBucket(t, e.owner, "photos")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := e.owner.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("partial.bin"), Body: bytes.NewReader(payload(1 << 20)),
	}); err == nil {
		t.Fatal("cancelled PutObject succeeded")
	}
	_, err := e.owner.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("partial.bin")})
	if httpStatus(err) != http.StatusNotFound {
		t.Fatalf("HeadObject after cancelled upload: %v", err)
	}
}
