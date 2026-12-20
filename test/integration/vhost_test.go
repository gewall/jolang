package integration

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/gewall/jolang/internal/auth"
	"github.com/gewall/jolang/internal/block/fsstore"
	"github.com/gewall/jolang/internal/bucket"
	"github.com/gewall/jolang/internal/keys"
	"github.com/gewall/jolang/internal/meta/bboltstore"
	"github.com/gewall/jolang/internal/object"
	"github.com/gewall/jolang/internal/s3api"
	"github.com/gewall/jolang/internal/secret"
)

// An SDK in virtual-host mode addresses photos.s3.jolang.test; the dialer
// sends every host to the test server, so no DNS is involved.
func TestVirtualHostStyle(t *testing.T) {
	const root = "s3.jolang.test"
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
	box, _ := secret.NewBox(bytes.Repeat([]byte{2}, secret.KeySize))
	keySvc := keys.NewService(db, box, time.Now)
	creds, err := keySvc.Create(ctx, "owner", true)
	if err != nil {
		t.Fatal(err)
	}
	var hosts []string
	h := s3api.NewHandler(s3api.Options{
		Region: region, RootDomain: root,
		Auth:    auth.NewVerifier(keySvc, region, time.Now),
		Buckets: bucket.NewService(db, time.Now),
		Objects: object.NewService(db, blocks, time.Now),
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts = append(hosts, r.Host)
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	toServer := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}}
	client := s3.New(s3.Options{
		BaseEndpoint: aws.String("http://" + root + ":" + port), Region: region, UsePathStyle: false,
		Credentials: newClient("", creds).Options().Credentials, HTTPClient: toServer, RetryMaxAttempts: 1,
	})

	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("dir/a b.txt"), Body: strings.NewReader("virtual host"),
	}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if got := getBody(t, client, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("dir/a b.txt")}); string(got) != "virtual host" {
		t.Fatalf("GetObject = %q", got)
	}
	list, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("photos")})
	if err != nil || len(list.Contents) != 1 {
		t.Fatalf("ListObjectsV2 = %v, %v", list, err)
	}

	usedVhost := false
	for _, host := range hosts {
		if strings.HasPrefix(host, "photos."+root) {
			usedVhost = true
		}
	}
	if !usedVhost {
		t.Fatalf("the SDK never addressed photos.%s; hosts: %v", root, hosts)
	}
}
