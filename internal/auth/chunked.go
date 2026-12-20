package auth

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strconv"
	"strings"

	"github.com/gewall/jolang/internal/checksum"
)

// Payload modes of aws-chunked uploads (x-amz-content-sha256 values).
const (
	StreamingSigned          = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	StreamingSignedTrailer   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	StreamingUnsignedTrailer = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
)

// Errors of aws-chunked bodies.
var (
	ErrMalformedChunk   = errors.New("malformed aws-chunked body")
	ErrChecksumMismatch = errors.New("trailing checksum does not match the body")
)

const (
	emptySHA256     = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	maxChunkLine    = 4 << 10  // a chunk header or trailer line
	maxChunkSize    = 64 << 20 // SDKs send 64 KiB; anything far larger is not a client
	maxTrailerLines = 8
)

// stream is what a chunked body needs from the request signature.
type stream struct {
	mode    string
	key     []byte // SigV4 signing key
	amzDate string
	scope   string
	seed    string // the request signature, which the first chunk chains from
	trailer string // lower-case trailer name (x-amz-checksum-*), "" when none
}

func (s *stream) signed() bool     { return s.mode != StreamingUnsignedTrailer }
func (s *stream) hasTrailer() bool { return s.mode != StreamingSigned }

// chunkedReader decodes an aws-chunked body:
//
//	<hex size>[;chunk-signature=<sig>]\r\n<data>\r\n ... 0[;chunk-signature=<sig>]\r\n
//	[<trailer>:<value>\r\n ... [x-amz-trailer-signature:<sig>\r\n]]\r\n
//
// Data is streamed, never buffered whole. Each signed chunk is verified
// before the call that returns its last byte returns, so a tampered chunk
// fails the read well before the caller sees EOF and commits anything.
type chunkedReader struct {
	br        *bufio.Reader
	st        *stream
	prevSig   string
	chunkSig  string
	chunkHash hash.Hash // SHA-256 of the current chunk (signed modes)
	sum       hash.Hash // trailing checksum over all data, nil when none
	left      int64     // bytes left in the current chunk
	done      bool
	err       error // sticky
}

func newChunkedReader(r io.Reader, st *stream) *chunkedReader {
	c := &chunkedReader{br: bufio.NewReaderSize(r, 64<<10), st: st, prevSig: st.seed}
	if st.signed() {
		c.chunkHash = sha256.New()
	}
	if st.trailer != "" {
		c.sum, _ = checksum.New(st.trailer) // validated in Verify
	}
	return c
}

func malformed(why string) error { return fmt.Errorf("%w: %s", ErrMalformedChunk, why) }

func (c *chunkedReader) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	for c.left == 0 {
		if c.done {
			return 0, io.EOF
		}
		if err := c.nextChunk(); err != nil {
			c.err = err
			return 0, err
		}
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.br.Read(p)
	c.left -= int64(n)
	if c.chunkHash != nil {
		c.chunkHash.Write(p[:n])
	}
	if c.sum != nil {
		c.sum.Write(p[:n])
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = malformed("body ends inside a chunk")
		}
		c.err = err
		return n, err
	}
	if c.left == 0 {
		if err := c.endChunk(); err != nil {
			c.err = err
			return n, err
		}
	}
	return n, nil
}

// nextChunk reads a chunk header. A zero-size chunk ends the data.
func (c *chunkedReader) nextChunk() error {
	line, err := c.readLine()
	if errors.Is(err, io.EOF) {
		// Only the final zero-size chunk proves no chunk was cut off.
		return malformed("body ends before the final chunk")
	}
	if err != nil {
		return err
	}
	sizeHex, ext, _ := strings.Cut(line, ";")
	size, err := strconv.ParseInt(sizeHex, 16, 64)
	if err != nil || size < 0 || size > maxChunkSize {
		return malformed(fmt.Sprintf("invalid chunk size %q", sizeHex))
	}
	if c.st.signed() {
		sig, ok := strings.CutPrefix(ext, "chunk-signature=")
		if !ok || len(sig) != 2*sha256.Size {
			return malformed("missing chunk signature")
		}
		c.chunkSig = sig
	} else if ext != "" {
		return malformed("unexpected chunk extension")
	}
	c.left = size
	if size == 0 {
		return c.finish()
	}
	return nil
}

// endChunk consumes the CRLF after a chunk's data and checks its signature.
func (c *chunkedReader) endChunk() error {
	if err := c.expectCRLF(); err != nil {
		return err
	}
	return c.verifyChunk()
}

func (c *chunkedReader) verifyChunk() error {
	if !c.st.signed() {
		return nil
	}
	stringToSign := "AWS4-HMAC-SHA256-PAYLOAD\n" + c.st.amzDate + "\n" + c.st.scope + "\n" +
		c.prevSig + "\n" + emptySHA256 + "\n" + hex.EncodeToString(c.chunkHash.Sum(nil))
	if err := checkSignature(c.st.key, stringToSign, c.chunkSig); err != nil {
		return err
	}
	c.prevSig = c.chunkSig
	c.chunkHash.Reset()
	return nil
}

// finish handles the final (empty) chunk and whatever follows it.
func (c *chunkedReader) finish() error {
	c.done = true
	if err := c.verifyChunk(); err != nil { // the final chunk is signed too
		return err
	}
	if !c.st.hasTrailer() {
		return c.expectCRLF()
	}
	return c.readTrailer()
}

func (c *chunkedReader) readTrailer() error {
	values := map[string]string{}
	var canonical strings.Builder
	var signature string
	for i := 0; ; i++ {
		if i > maxTrailerLines {
			return malformed("too many trailer lines")
		}
		line, err := c.readLine()
		if errors.Is(err, io.EOF) && line == "" {
			break // tolerate a missing final empty line
		}
		if err != nil {
			return err
		}
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return malformed("trailer line without ':'")
		}
		name, value = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)
		if name == "x-amz-trailer-signature" {
			signature = value
			continue
		}
		values[name] = value
		canonical.WriteString(name + ":" + value + "\n")
	}

	if c.st.signed() {
		stringToSign := "AWS4-HMAC-SHA256-TRAILER\n" + c.st.amzDate + "\n" + c.st.scope + "\n" +
			c.prevSig + "\n" + hexSHA256([]byte(canonical.String()))
		if err := checkSignature(c.st.key, stringToSign, signature); err != nil {
			return err
		}
	}
	if c.st.trailer == "" {
		return nil
	}
	encoded, ok := values[c.st.trailer]
	if !ok {
		return malformed("missing trailer " + c.st.trailer)
	}
	want, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return malformed("trailer " + c.st.trailer + " is not base64")
	}
	if !bytes.Equal(c.sum.Sum(nil), want) {
		return ErrChecksumMismatch
	}
	return nil
}

func checkSignature(key []byte, stringToSign, signature string) error {
	got, err := hex.DecodeString(signature)
	if err != nil || !hmac.Equal(got, hmacSHA256(key, stringToSign)) {
		return ErrSignatureMismatch
	}
	return nil
}

// readLine returns one CRLF-terminated line without its terminator.
func (c *chunkedReader) readLine() (string, error) {
	line, err := c.br.ReadSlice('\n')
	if len(line) > maxChunkLine || errors.Is(err, bufio.ErrBufferFull) {
		return "", malformed("line too long")
	}
	if errors.Is(err, io.EOF) && len(line) == 0 {
		return "", io.EOF
	}
	if err != nil {
		return "", malformed("body ends inside a chunk header")
	}
	s, ok := strings.CutSuffix(string(line), "\r\n")
	if !ok {
		return "", malformed("line not terminated by CRLF")
	}
	return s, nil
}

func (c *chunkedReader) expectCRLF() error {
	var crlf [2]byte
	if _, err := io.ReadFull(c.br, crlf[:]); err != nil || crlf != [2]byte{'\r', '\n'} {
		return malformed("chunk data not followed by CRLF")
	}
	return nil
}
