package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
)

// VerifyBody wraps body so that reaching its end fails with
// ErrPayloadMismatch if its SHA-256 differs from the signed payload hash.
// Callers must read to EOF before acting on the content: the object service
// commits an upload only after that.
func (id Identity) VerifyBody(body io.Reader) io.Reader {
	if id.stream != nil {
		return newChunkedReader(body, id.stream)
	}
	if id.PayloadHash == UnsignedPayload {
		return body
	}
	want, err := hex.DecodeString(id.PayloadHash)
	if err != nil {
		return errReader{err: ErrPayloadMismatch} // Verify only accepts hex; defensive.
	}
	return &hashingReader{r: body, h: sha256.New(), want: want}
}

type hashingReader struct {
	r    io.Reader
	h    hash.Hash
	want []byte
}

func (v *hashingReader) Read(p []byte) (int, error) {
	n, err := v.r.Read(p)
	v.h.Write(p[:n])
	if errors.Is(err, io.EOF) && !bytes.Equal(v.h.Sum(nil), v.want) {
		return n, ErrPayloadMismatch
	}
	return n, err
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
