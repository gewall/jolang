package auth

import (
	"bytes"
	"io"
	"net/http/httptest"
	"testing"
	"time"
)

// FuzzChunkedReader feeds arbitrary bytes to the aws-chunked decoder. It must
// never panic, never return more data than it was given, and once it fails it
// must keep failing.
func FuzzChunkedReader(f *testing.F) {
	f.Add([]byte("3\r\nabc\r\n0\r\nx-amz-checksum-crc32:NSRBwg==\r\n\r\n"), false)
	f.Add([]byte("0;chunk-signature="+string(bytes.Repeat([]byte("a"), 64))+"\r\n\r\n"), true)
	f.Add([]byte("ffffffffffffffff\r\n"), false)
	f.Add([]byte("1\r\n"), true)
	f.Fuzz(func(t *testing.T, body []byte, signed bool) {
		mode, trailer := StreamingUnsignedTrailer, "x-amz-checksum-crc32"
		if signed {
			mode, trailer = StreamingSigned, ""
		}
		e := newEncoder(mode, trailer)
		r := newChunkedReader(bytes.NewReader(body), e.st)
		out, err := io.ReadAll(r)
		if len(out) > len(body) {
			t.Fatalf("decoded %d bytes from %d input bytes", len(out), len(body))
		}
		if err != nil {
			if _, again := r.Read(make([]byte, 8)); again == nil {
				t.Fatal("reader recovered after an error")
			}
		}
	})
}

// FuzzVerifyAuthorization sends arbitrary Authorization headers and query
// strings through the verifier. Nothing but a valid signature may pass.
func FuzzVerifyAuthorization(f *testing.F) {
	f.Add("AWS4-HMAC-SHA256 Credential=JKTESTKEY000000000AA/20261216/jolang/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=00", "")
	f.Add("", "X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=JKTESTKEY000000000AA%2F20261216%2Fjolang%2Fs3%2Faws4_request&X-Amz-Date=20261216T090000Z&X-Amz-Expires=60&X-Amz-SignedHeaders=host&X-Amz-Signature=00")
	f.Add("AWS4-HMAC-SHA256 ,,,=,=", "X-Amz-Signature")
	f.Fuzz(func(t *testing.T, authz, query string) {
		r := httptest.NewRequest("GET", "http://jolang.local/photos/a.txt", nil)
		r.URL.RawQuery = query
		if authz != "" {
			r.Header.Set("Authorization", authz)
		}
		r.Header.Set("X-Amz-Date", "20261216T090000Z")
		r.Header.Set("X-Amz-Content-Sha256", emptySHA)
		if _, err := newVerifier(signTime.Add(time.Minute)).Verify(r); err == nil {
			t.Fatalf("accepted a request with Authorization %q and query %q", authz, query)
		}
	})
}
