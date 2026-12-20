package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/gewall/jolang/internal/meta"
)

const (
	testRegion = "jolang"
	testKeyID  = "JKTESTKEY000000000AA"
	testSecret = "test-secret-0123456789abcdefghijklmnopqrs"
	emptySHA   = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

var signTime = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)

type fakeKeys struct {
	keys map[string]meta.AccessKey
	sec  map[string]string
	err  error
}

func (f fakeKeys) Lookup(_ context.Context, id string) (meta.AccessKey, string, error) {
	if f.err != nil {
		return meta.AccessKey{}, "", f.err
	}
	k, ok := f.keys[id]
	if !ok {
		return meta.AccessKey{}, "", meta.ErrKeyNotFound
	}
	return k, f.sec[id], nil
}

func testKeys() fakeKeys {
	return fakeKeys{
		keys: map[string]meta.AccessKey{testKeyID: {ID: testKeyID, CanCreateBucket: true}},
		sec:  map[string]string{testKeyID: testSecret},
	}
}

func newVerifier(at time.Time) *Verifier {
	return NewVerifier(testKeys(), testRegion, func() time.Time { return at })
}

// newSDKSigner returns a fresh S3 signer. The SDK caches derived signing keys
// by access key ID, date, region and service (not by secret), so a test that
// signs with a wrong secret needs its own signer.
func newSDKSigner() *v4.Signer {
	return v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
}

var sdkSigner = newSDKSigner()

func creds(secret string) aws.Credentials {
	return aws.Credentials{AccessKeyID: testKeyID, SecretAccessKey: secret}
}

// signedRequest returns a server-side request signed in its headers by the
// AWS SDK, as a client would send it.
func signedRequest(t *testing.T, method, target string, body []byte, payloadHash string, headers map[string]string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(method, target, bytes.NewReader(body))
	r.Header.Set("X-Amz-Content-Sha256", payloadHash)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	if err := sdkSigner.SignHTTP(t.Context(), creds(testSecret), r, payloadHash, "s3", testRegion, signTime); err != nil {
		t.Fatalf("SignHTTP: %v", err)
	}
	return r
}

// presignedRequest returns a server-side request for a URL presigned by the SDK.
func presignedRequest(t *testing.T, method, target string, expires time.Duration, secret string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(method, target, http.NoBody)
	q := r.URL.Query()
	q.Set("X-Amz-Expires", strconv.Itoa(int(expires.Seconds())))
	r.URL.RawQuery = q.Encode()
	uri, _, err := newSDKSigner().PresignHTTP(t.Context(), creds(secret), r, UnsignedPayload, "s3", testRegion, signTime)
	if err != nil {
		t.Fatalf("PresignHTTP: %v", err)
	}
	return httptest.NewRequest(method, uri, http.NoBody)
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestVerify_AcceptsRequestsSignedByTheSDK(t *testing.T) {
	body := []byte("hello jolang")
	tests := []struct {
		name    string
		method  string
		target  string
		body    []byte
		payload string
		headers map[string]string
	}{
		{"list with query", "GET", "http://jolang.local/photos?list-type=2&prefix=2026%2F&delimiter=%2F&a-b=1&a=2", nil, emptySHA, nil},
		{"key with spaces and unicode", "GET", "http://jolang.local/photos/hello%20w%C3%B6rld%20%28copy%29.txt", nil, emptySHA, nil},
		{"service root", "GET", "http://jolang.local/", nil, emptySHA, nil},
		{"put with signed payload and metadata", "PUT", "http://jolang.local/photos/a.txt", body, sha(body),
			map[string]string{"X-Amz-Meta-Author": "algi", "Content-Type": "text/plain"}},
		{"put with unsigned payload", "PUT", "http://jolang.local/photos/a.txt", body, UnsignedPayload, nil},
		{"value with repeated spaces", "GET", "http://jolang.local/photos/a.txt", nil, emptySHA,
			map[string]string{"X-Amz-Meta-Note": "a   b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := signedRequest(t, tt.method, tt.target, tt.body, tt.payload, tt.headers)

			id, err := newVerifier(signTime.Add(time.Minute)).Verify(r)
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if id.AccessKeyID != testKeyID || !id.CanCreateBucket || id.PayloadHash != tt.payload {
				t.Fatalf("identity = %+v", id)
			}
		})
	}
}

func TestVerify_AcceptsPresignedURLs(t *testing.T) {
	r := presignedRequest(t, "GET", "http://jolang.local/photos/2026/a%20b.jpg", time.Hour, testSecret)

	id, err := newVerifier(signTime.Add(59 * time.Minute)).Verify(r)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if id.AccessKeyID != testKeyID || id.PayloadHash != UnsignedPayload {
		t.Fatalf("identity = %+v", id)
	}
}

// The GET Object examples of the AWS S3 SigV4 documentation, with their
// published signatures.
func TestVerify_AWSDocumentationExamples(t *testing.T) {
	const (
		docKey    = "AKIAIOSFODNN7EXAMPLE"
		docSecret = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	)
	keys := fakeKeys{keys: map[string]meta.AccessKey{docKey: {ID: docKey}}, sec: map[string]string{docKey: docSecret}}
	v := NewVerifier(keys, "us-east-1", func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) })

	t.Run("Authorization header", func(t *testing.T) {
		r := httptest.NewRequest("GET", "http://examplebucket.s3.amazonaws.com/test.txt", http.NoBody)
		r.Header.Set("Range", "bytes=0-9")
		r.Header.Set("X-Amz-Content-Sha256", emptySHA)
		r.Header.Set("X-Amz-Date", "20130524T000000Z")
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,"+
			"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,"+
			"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41")
		if _, err := v.Verify(r); err != nil {
			t.Fatalf("Verify: %v", err)
		}
	})
	t.Run("presigned URL", func(t *testing.T) {
		r := httptest.NewRequest("GET", "http://examplebucket.s3.amazonaws.com/test.txt"+
			"?X-Amz-Algorithm=AWS4-HMAC-SHA256"+
			"&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request"+
			"&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host"+
			"&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404", http.NoBody)
		if _, err := v.Verify(r); err != nil {
			t.Fatalf("Verify: %v", err)
		}
	})
}

func TestVerify_Rejections(t *testing.T) {
	valid := func(t *testing.T) *http.Request {
		return signedRequest(t, "GET", "http://jolang.local/photos/a.txt", nil, emptySHA, nil)
	}
	lookupErr := errors.New("metadata store unavailable")

	tests := []struct {
		name    string
		request func(t *testing.T) *http.Request
		keys    *fakeKeys
		at      time.Time
		want    error
	}{
		{"unsigned request", func(t *testing.T) *http.Request {
			return httptest.NewRequest("GET", "http://jolang.local/photos/a.txt", http.NoBody)
		}, nil, signTime, ErrMissing},
		{"wrong secret", func(t *testing.T) *http.Request {
			r := httptest.NewRequest("GET", "http://jolang.local/photos/a.txt", http.NoBody)
			r.Header.Set("X-Amz-Content-Sha256", emptySHA)
			_ = newSDKSigner().SignHTTP(t.Context(), creds("not-the-secret"), r, emptySHA, "s3", testRegion, signTime)
			return r
		}, nil, signTime, ErrSignatureMismatch},
		{"path changed after signing", func(t *testing.T) *http.Request {
			r := valid(t)
			r.URL.Path = "/photos/b.txt"
			return r
		}, nil, signTime, ErrSignatureMismatch},
		{"method changed after signing", func(t *testing.T) *http.Request {
			r := valid(t)
			r.Method = "DELETE"
			return r
		}, nil, signTime, ErrSignatureMismatch},
		{"query added after signing", func(t *testing.T) *http.Request {
			r := valid(t)
			r.URL.RawQuery = "versionId=1"
			return r
		}, nil, signTime, ErrSignatureMismatch},
		{"signed header changed", func(t *testing.T) *http.Request {
			r := signedRequest(t, "GET", "http://jolang.local/photos/a.txt", nil, emptySHA, map[string]string{"Range": "bytes=0-1"})
			r.Header.Set("Range", "bytes=0-999")
			return r
		}, nil, signTime, ErrSignatureMismatch},
		{"signature not hex", func(t *testing.T) *http.Request {
			r := valid(t)
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "Signature=", "Signature=zz", 1))
			return r
		}, nil, signTime, ErrSignatureMismatch},
		{"unsigned x-amz header added", func(t *testing.T) *http.Request {
			r := valid(t)
			r.Header.Set("X-Amz-Copy-Source", "/secret/data")
			return r
		}, nil, signTime, ErrMalformed},
		{"host not signed", func(t *testing.T) *http.Request {
			r := valid(t)
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "SignedHeaders=host;", "SignedHeaders=", 1))
			return r
		}, nil, signTime, ErrMalformed},
		{"unknown access key", valid, &fakeKeys{}, signTime, ErrUnknownKey},
		{"key lookup fails", valid, &fakeKeys{err: lookupErr}, signTime, lookupErr},
		{"clock 16 minutes ahead", valid, nil, signTime.Add(16 * time.Minute), ErrTimeSkewed},
		{"clock 16 minutes behind", valid, nil, signTime.Add(-16 * time.Minute), ErrTimeSkewed},
		{"AWS signature version 2", func(t *testing.T) *http.Request {
			r := valid(t)
			r.Header.Set("Authorization", "AWS "+testKeyID+":c2lnbmF0dXJl")
			return r
		}, nil, signTime, ErrMalformed},
		{"missing Signature parameter", func(t *testing.T) *http.Request {
			r := valid(t)
			auth := r.Header.Get("Authorization")
			r.Header.Set("Authorization", auth[:strings.Index(auth, ", Signature=")])
			return r
		}, nil, signTime, ErrMalformed},
		{"malformed credential", func(t *testing.T) *http.Request {
			r := valid(t)
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "/aws4_request", "/aws5", 1))
			return r
		}, nil, signTime, ErrMalformed},
		{"missing X-Amz-Date", func(t *testing.T) *http.Request {
			r := valid(t)
			r.Header.Del("X-Amz-Date")
			return r
		}, nil, signTime, ErrMalformed},
		{"credential date differs from X-Amz-Date", func(t *testing.T) *http.Request {
			r := valid(t)
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "/20261216/", "/20261215/", 1))
			return r
		}, nil, signTime, ErrMalformed},
		{"wrong region", func(t *testing.T) *http.Request {
			r := httptest.NewRequest("GET", "http://jolang.local/photos/a.txt", http.NoBody)
			r.Header.Set("X-Amz-Content-Sha256", emptySHA)
			_ = sdkSigner.SignHTTP(t.Context(), creds(testSecret), r, emptySHA, "s3", "us-east-1", signTime)
			return r
		}, nil, signTime, ErrMalformed},
		{"wrong service", func(t *testing.T) *http.Request {
			r := httptest.NewRequest("GET", "http://jolang.local/photos/a.txt", http.NoBody)
			r.Header.Set("X-Amz-Content-Sha256", emptySHA)
			_ = sdkSigner.SignHTTP(t.Context(), creds(testSecret), r, emptySHA, "iam", testRegion, signTime)
			return r
		}, nil, signTime, ErrMalformed},
		{"missing x-amz-content-sha256", func(t *testing.T) *http.Request {
			r := httptest.NewRequest("GET", "http://jolang.local/photos/a.txt", http.NoBody)
			_ = sdkSigner.SignHTTP(t.Context(), creds(testSecret), r, emptySHA, "s3", testRegion, signTime)
			return r
		}, nil, signTime, ErrMalformed},
		{"payload hash not hex", func(t *testing.T) *http.Request {
			return signedRequest(t, "PUT", "http://jolang.local/photos/a.txt", nil, "not-a-hash", nil)
		}, nil, signTime, ErrMalformed},
		{"SigV4a streaming upload", func(t *testing.T) *http.Request {
			return signedRequest(t, "PUT", "http://jolang.local/photos/a.txt", nil, "STREAMING-AWS4-ECDSA-P256-SHA256-PAYLOAD", nil)
		}, nil, signTime, ErrUnsupported},
		{"header and query signature together", func(t *testing.T) *http.Request {
			r := valid(t)
			r.URL.RawQuery = "X-Amz-Signature=abc"
			return r
		}, nil, signTime, ErrMalformed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keys := testKeys()
			if tt.keys != nil {
				keys = *tt.keys
			}
			v := NewVerifier(keys, testRegion, func() time.Time { return tt.at })

			_, err := v.Verify(tt.request(t))
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestVerify_PresignedRejections(t *testing.T) {
	target := "http://jolang.local/photos/a.txt"
	tests := []struct {
		name    string
		request func(t *testing.T) *http.Request
		at      time.Time
		want    error
	}{
		{"expired", func(t *testing.T) *http.Request {
			return presignedRequest(t, "GET", target, time.Hour, testSecret)
		}, signTime.Add(time.Hour + time.Second), ErrExpired},
		{"signed in the future", func(t *testing.T) *http.Request {
			return presignedRequest(t, "GET", target, time.Hour, testSecret)
		}, signTime.Add(-16 * time.Minute), ErrTimeSkewed},
		{"wrong secret", func(t *testing.T) *http.Request {
			return presignedRequest(t, "GET", target, time.Hour, "other")
		}, signTime, ErrSignatureMismatch},
		{"method changed (GET URL used for DELETE)", func(t *testing.T) *http.Request {
			r := presignedRequest(t, "GET", target, time.Hour, testSecret)
			r.Method = "DELETE"
			return r
		}, signTime, ErrSignatureMismatch},
		{"expiry beyond 7 days", func(t *testing.T) *http.Request {
			return presignedRequest(t, "GET", target, 8*24*time.Hour, testSecret)
		}, signTime, ErrMalformed},
		{"expiry tampered", func(t *testing.T) *http.Request {
			r := presignedRequest(t, "GET", target, time.Hour, testSecret)
			q := r.URL.Query()
			q.Set("X-Amz-Expires", "604800")
			r.URL.RawQuery = q.Encode()
			return r
		}, signTime, ErrSignatureMismatch},
		{"wrong algorithm", func(t *testing.T) *http.Request {
			r := presignedRequest(t, "GET", target, time.Hour, testSecret)
			q := r.URL.Query()
			q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA1")
			r.URL.RawQuery = q.Encode()
			return r
		}, signTime, ErrMalformed},
		{"missing signed headers", func(t *testing.T) *http.Request {
			r := presignedRequest(t, "GET", target, time.Hour, testSecret)
			q := r.URL.Query()
			q.Del("X-Amz-SignedHeaders")
			r.URL.RawQuery = q.Encode()
			return r
		}, signTime, ErrMalformed},
		{"bad credential", func(t *testing.T) *http.Request {
			r := presignedRequest(t, "GET", target, time.Hour, testSecret)
			q := r.URL.Query()
			q.Set("X-Amz-Credential", "nonsense")
			r.URL.RawQuery = q.Encode()
			return r
		}, signTime, ErrMalformed},
		{"bad date", func(t *testing.T) *http.Request {
			r := presignedRequest(t, "GET", target, time.Hour, testSecret)
			q := r.URL.Query()
			q.Set("X-Amz-Date", "yesterday")
			r.URL.RawQuery = q.Encode()
			return r
		}, signTime, ErrMalformed},
		{"streaming payload hash", func(t *testing.T) *http.Request {
			r := presignedRequest(t, "GET", target, time.Hour, testSecret)
			q := r.URL.Query()
			q.Set("X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER")
			r.URL.RawQuery = q.Encode()
			return r
		}, signTime, ErrUnsupported},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := newVerifier(tt.at).Verify(tt.request(t)); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestVerifyBody(t *testing.T) {
	body := []byte("signed content")
	tests := []struct {
		name    string
		payload string
		body    []byte
		want    error
	}{
		{"matching hash", sha(body), body, nil},
		{"tampered body", sha(body), []byte("signed c0ntent"), ErrPayloadMismatch},
		{"unsigned payload passes through", UnsignedPayload, body, nil},
		{"non-hex hash fails closed", "zz", body, ErrPayloadMismatch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Identity{PayloadHash: tt.payload}.VerifyBody(bytes.NewReader(tt.body))
			if _, err := io.ReadAll(r); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestCanonicalQuery_SortsByNameThenValue(t *testing.T) {
	s := signed{query: map[string][]string{"a-b": {"1"}, "a": {"2", "10"}, "z": {""}, "k y": {"a/b"}}}
	want := "a=10&a=2&a-b=1&k%20y=a%2Fb&z="
	if got := canonicalQuery(s); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestCanonicalURI(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", "/"},
		{"/", "/"},
		{"/photos/a b+c(1)~.txt", "/photos/a%20b%2Bc%281%29~.txt"},
		{"/photos/ö", "/photos/%C3%B6"},
	}
	for _, tt := range tests {
		if got := canonicalURI(tt.in); got != tt.want {
			t.Errorf("canonicalURI(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestHeaderValue_RebuildsContentLength(t *testing.T) {
	r := httptest.NewRequest("PUT", "http://jolang.local/a", strings.NewReader("12345"))
	r.Header.Del("Content-Length")
	if got := headerValue(r, "content-length"); got != "5" {
		t.Fatalf("got %q, want 5", got)
	}
}
