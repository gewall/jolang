package auth

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/meta"
)

// The "Transferring Payload in Multiple Chunks" example of the AWS S3
// SigV4 documentation, with its published seed and chunk signatures.
func TestChunked_AWSDocumentationExample(t *testing.T) {
	const docKey = "AKIAIOSFODNN7EXAMPLE"
	keys := fakeKeys{
		keys: map[string]meta.AccessKey{docKey: {ID: docKey}},
		sec:  map[string]string{docKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"},
	}
	v := NewVerifier(keys, "us-east-1", func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) })

	var body bytes.Buffer
	body.WriteString("10000;chunk-signature=ad80c730a21e5b8d04586a2213dd63b9a0e99e0e2307b0ade35a65485a288648\r\n")
	body.Write(bytes.Repeat([]byte("a"), 65536))
	body.WriteString("\r\n400;chunk-signature=0055627c9e194cb4542bae2aa5492e3c1575bbb81b612b7d234b86a503ef5497\r\n")
	body.Write(bytes.Repeat([]byte("a"), 1024))
	body.WriteString("\r\n0;chunk-signature=b6c6ea8a5354eaf15b3cb7646744f4275b71ea724fed81ceb9323e279d449df9\r\n\r\n")
	if body.Len() != 66824 {
		t.Fatalf("encoded body is %d bytes, the example says 66824", body.Len())
	}

	r := httptest.NewRequest("PUT", "http://s3.amazonaws.com/examplebucket/chunkObject.txt", bytes.NewReader(body.Bytes()))
	r.Header.Set("X-Amz-Date", "20130524T000000Z")
	r.Header.Set("X-Amz-Storage-Class", "REDUCED_REDUNDANCY")
	r.Header.Set("X-Amz-Content-Sha256", StreamingSigned)
	r.Header.Set("Content-Encoding", "aws-chunked")
	r.Header.Set("X-Amz-Decoded-Content-Length", "66560")
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,"+
		"SignedHeaders=content-encoding;content-length;host;x-amz-content-sha256;x-amz-date;x-amz-decoded-content-length;x-amz-storage-class,"+
		"Signature=4f232c4386841ef735655705268965c44a0e4690baa4adea153f7db9fa80a0a9")

	id, err := v.Verify(r)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !id.Streaming() {
		t.Fatal("identity not marked as streaming")
	}
	got, err := io.ReadAll(id.VerifyBody(r.Body))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !bytes.Equal(got, bytes.Repeat([]byte("a"), 66560)) {
		t.Fatalf("decoded %d bytes, want 66560 'a'", len(got))
	}
}

// encoder builds aws-chunked bodies the way a client does, chaining chunk
// signatures from a seed.
type encoder struct {
	st      *stream
	prevSig string
	buf     bytes.Buffer
}

func newEncoder(mode, trailer string) *encoder {
	cred := credential{date: "20261216", region: testRegion, service: "s3"}
	st := &stream{
		mode: mode, key: signingKey(testSecret, cred), amzDate: "20261216T090000Z",
		scope: cred.scope(), seed: strings.Repeat("ab", 32), trailer: trailer,
	}
	return &encoder{st: st, prevSig: st.seed}
}

func (e *encoder) sign(data []byte) string {
	sts := "AWS4-HMAC-SHA256-PAYLOAD\n" + e.st.amzDate + "\n" + e.st.scope + "\n" + e.prevSig + "\n" +
		emptySHA256 + "\n" + hexSHA256(data)
	e.prevSig = hex.EncodeToString(hmacSHA256(e.st.key, sts))
	return e.prevSig
}

func (e *encoder) chunk(data []byte) *encoder {
	if e.st.signed() {
		fmt.Fprintf(&e.buf, "%x;chunk-signature=%s\r\n", len(data), e.sign(data))
	} else {
		fmt.Fprintf(&e.buf, "%x\r\n", len(data))
	}
	if len(data) > 0 {
		e.buf.Write(data)
		e.buf.WriteString("\r\n")
	}
	return e
}

// end writes the final chunk and, for trailer modes, the trailer.
func (e *encoder) end(trailerValue string) []byte {
	e.chunk(nil)
	if !e.st.hasTrailer() {
		e.buf.WriteString("\r\n")
		return e.buf.Bytes()
	}
	canonical := ""
	if e.st.trailer != "" {
		canonical = e.st.trailer + ":" + trailerValue + "\n"
		fmt.Fprintf(&e.buf, "%s:%s\r\n", e.st.trailer, trailerValue)
	}
	if e.st.signed() {
		sts := "AWS4-HMAC-SHA256-TRAILER\n" + e.st.amzDate + "\n" + e.st.scope + "\n" + e.prevSig + "\n" + hexSHA256([]byte(canonical))
		fmt.Fprintf(&e.buf, "x-amz-trailer-signature:%s\r\n", hex.EncodeToString(hmacSHA256(e.st.key, sts)))
	}
	e.buf.WriteString("\r\n")
	return e.buf.Bytes()
}

func crc32b64(data []byte) string {
	sum := crc32.ChecksumIEEE(data)
	return base64.StdEncoding.EncodeToString([]byte{byte(sum >> 24), byte(sum >> 16), byte(sum >> 8), byte(sum)})
}

func decode(st *stream, body []byte) ([]byte, error) {
	return io.ReadAll(newChunkedReader(bytes.NewReader(body), st))
}

func TestChunked_RoundTrips(t *testing.T) {
	data1, data2 := bytes.Repeat([]byte("x"), 70000), []byte("tail")
	all := append(bytes.Clone(data1), data2...)

	tests := []struct {
		name    string
		mode    string
		trailer string
	}{
		{"signed chunks", StreamingSigned, ""},
		{"signed chunks and trailer", StreamingSignedTrailer, "x-amz-checksum-crc32"},
		{"signed chunks, trailer mode without a checksum", StreamingSignedTrailer, ""},
		{"unsigned chunks and trailer", StreamingUnsignedTrailer, "x-amz-checksum-crc32"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEncoder(tt.mode, tt.trailer)
			body := e.chunk(data1).chunk(data2).end(crc32b64(all))

			got, err := decode(e.st, body)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !bytes.Equal(got, all) {
				t.Fatalf("decoded %d bytes, want %d", len(got), len(all))
			}
		})
	}
}

func TestChunked_EmptyBody(t *testing.T) {
	e := newEncoder(StreamingSigned, "")
	got, err := decode(e.st, e.end(""))
	if err != nil || len(got) != 0 {
		t.Fatalf("decode = (%q, %v), want empty", got, err)
	}
}

func TestChunked_Rejections(t *testing.T) {
	data := []byte("hello chunked world")

	tests := []struct {
		name string
		mode string
		body func(e *encoder) []byte
		want error
	}{
		{"tampered data", StreamingSigned, func(e *encoder) []byte {
			return bytes.Replace(e.chunk(data).end(""), []byte("hello"), []byte("HELLO"), 1)
		}, ErrSignatureMismatch},
		{"chunks swapped", StreamingSigned, func(e *encoder) []byte {
			b := e.chunk([]byte("one")).end("")
			e2 := newEncoder(StreamingSigned, "")
			return append(e2.chunk([]byte("two")).buf.Bytes(), b[bytes.Index(b, []byte("0;")):]...)
		}, ErrSignatureMismatch},
		{"final chunk signature wrong", StreamingSigned, func(e *encoder) []byte {
			b := e.chunk(data).end("")
			i := bytes.LastIndex(b, []byte("chunk-signature=")) + len("chunk-signature=")
			b[i] ^= 1
			return b
		}, ErrSignatureMismatch},
		{"signature not hex", StreamingSigned, func(*encoder) []byte {
			return []byte("3;chunk-signature=" + strings.Repeat("z", 64) + "\r\nabc\r\n")
		}, ErrSignatureMismatch},
		{"truncated inside data", StreamingSigned, func(e *encoder) []byte {
			b := e.chunk(data).end("")
			return b[:bytes.Index(b, []byte("world"))]
		}, ErrMalformedChunk},
		{"truncated before the final chunk", StreamingSigned, func(e *encoder) []byte {
			return e.chunk(data).buf.Bytes()
		}, io.ErrUnexpectedEOF},
		{"missing chunk signature", StreamingSigned, func(*encoder) []byte { return []byte("3\r\nabc\r\n") }, ErrMalformedChunk},
		{"invalid size", StreamingUnsignedTrailer, func(*encoder) []byte { return []byte("zz\r\n") }, ErrMalformedChunk},
		{"negative size", StreamingUnsignedTrailer, func(*encoder) []byte { return []byte("-5\r\n") }, ErrMalformedChunk},
		{"oversized chunk", StreamingUnsignedTrailer, func(*encoder) []byte { return []byte("10000000\r\n") }, ErrMalformedChunk},
		{"line without CRLF", StreamingUnsignedTrailer, func(*encoder) []byte { return []byte("3\nabc") }, ErrMalformedChunk},
		{"overlong header line", StreamingUnsignedTrailer, func(*encoder) []byte { return []byte(strings.Repeat("0", 5000) + "\r\n") }, ErrMalformedChunk},
		{"data not followed by CRLF", StreamingUnsignedTrailer, func(*encoder) []byte { return []byte("3\r\nabcXX0\r\n\r\n") }, ErrMalformedChunk},
		{"extension on an unsigned chunk", StreamingUnsignedTrailer, func(*encoder) []byte { return []byte("3;x=y\r\nabc\r\n") }, ErrMalformedChunk},
		{"wrong trailing checksum", StreamingUnsignedTrailer, func(e *encoder) []byte {
			return e.chunk(data).end(crc32b64([]byte("other")))
		}, ErrChecksumMismatch},
		{"trailing checksum not base64", StreamingUnsignedTrailer, func(e *encoder) []byte { return e.chunk(data).end("%%%") }, ErrMalformedChunk},
		{"trailer missing", StreamingUnsignedTrailer, func(*encoder) []byte { return []byte("3\r\nabc\r\n0\r\n\r\n") }, ErrMalformedChunk},
		{"trailer line without colon", StreamingUnsignedTrailer, func(*encoder) []byte {
			return []byte("3\r\nabc\r\n0\r\nnonsense\r\n\r\n")
		}, ErrMalformedChunk},
		{"too many trailer lines", StreamingUnsignedTrailer, func(*encoder) []byte {
			return []byte("0\r\n" + strings.Repeat("x-a:b\r\n", 20) + "\r\n")
		}, ErrMalformedChunk},
		{"trailer signature wrong", StreamingSignedTrailer, func(e *encoder) []byte {
			b := e.chunk(data).end(crc32b64(data))
			i := bytes.Index(b, []byte("x-amz-trailer-signature:")) + len("x-amz-trailer-signature:")
			b[i] ^= 1
			return b
		}, ErrSignatureMismatch},
		{"trailer value changed under its signature", StreamingSignedTrailer, func(e *encoder) []byte {
			// A valid checksum for other data, swapped in after signing.
			return bytes.Replace(e.chunk(data).end(crc32b64(data)), []byte(crc32b64(data)), []byte(crc32b64([]byte("x"))), 1)
		}, ErrSignatureMismatch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			trailer := ""
			if tt.mode != StreamingSigned {
				trailer = "x-amz-checksum-crc32"
			}
			e := newEncoder(tt.mode, trailer)
			got, err := decode(e.st, tt.body(e))
			if err == nil {
				t.Fatalf("decoded %q without error, want %v", got, tt.want)
			}
			// A body cut before the final chunk is reported as a malformed chunk.
			truncation := errors.Is(tt.want, io.ErrUnexpectedEOF) && errors.Is(err, ErrMalformedChunk)
			if !errors.Is(err, tt.want) && !truncation {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

// The error is sticky: a caller retrying Read never gets past a bad chunk.
func TestChunked_ErrorIsSticky(t *testing.T) {
	e := newEncoder(StreamingSigned, "")
	r := newChunkedReader(bytes.NewReader([]byte("zz\r\n")), e.st)
	_, err1 := r.Read(make([]byte, 10))
	_, err2 := r.Read(make([]byte, 10))
	if err1 == nil || !errors.Is(err2, ErrMalformedChunk) {
		t.Fatalf("errors = %v, %v", err1, err2)
	}
}

func TestVerify_StreamingModes(t *testing.T) {
	sign := func(t *testing.T, payload, trailer string) *http.Request {
		h := map[string]string{"Content-Encoding": "aws-chunked", "X-Amz-Decoded-Content-Length": "5"}
		if trailer != "" {
			h["X-Amz-Trailer"] = trailer
		}
		return signedRequest(t, "PUT", "http://jolang.local/photos/a.txt", []byte("body"), payload, h)
	}

	tests := []struct {
		name, payload, trailer string
		want                   error
	}{
		{"signed chunks", StreamingSigned, "", nil},
		{"signed chunks and trailer", StreamingSignedTrailer, "x-amz-checksum-crc32", nil},
		{"unsigned chunks and trailer", StreamingUnsignedTrailer, "x-amz-checksum-crc64nvme", nil},
		{"trailer mode, no trailer announced", StreamingUnsignedTrailer, "", nil},
		{"trailer on a mode without trailers", StreamingSigned, "x-amz-checksum-crc32", ErrMalformed},
		{"unknown trailer", StreamingUnsignedTrailer, "x-amz-checksum-md5", ErrUnsupported},
		{"SigV4a streaming", "STREAMING-AWS4-ECDSA-P256-SHA256-PAYLOAD", "", ErrUnsupported},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, err := newVerifier(signTime).Verify(sign(t, tt.payload, tt.trailer))
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if err == nil && !id.Streaming() {
				t.Fatal("identity not marked as streaming")
			}
		})
	}
}
