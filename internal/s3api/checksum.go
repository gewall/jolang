package s3api

import (
	"bytes"
	"crypto/sha1" // #nosec G505 -- an integrity checksum the client chose, not a security control.
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"hash"
	"hash/crc32"
	"io"
	"net/http"
	"strings"
)

// checksumAlgorithms are the x-amz-checksum-* headers jolang verifies.
var checksumAlgorithms = map[string]func() hash.Hash{
	"x-amz-checksum-crc32":  func() hash.Hash { return crc32.NewIEEE() },
	"x-amz-checksum-crc32c": func() hash.Hash { return crc32.New(crc32.MakeTable(crc32.Castagnoli)) },
	"x-amz-checksum-sha1":   sha1.New,
	"x-amz-checksum-sha256": sha256.New,
}

// verifyChecksum wraps body so that a client-supplied x-amz-checksum-* header
// is checked when the body reaches EOF. A checksum algorithm jolang does not
// know is refused: silently skipping it would claim a verification that
// never happened.
func verifyChecksum(h http.Header, body io.Reader) (io.Reader, error) {
	for name := range h {
		lower := strings.ToLower(name)
		if !strings.HasPrefix(lower, "x-amz-checksum-") || lower == "x-amz-checksum-type" {
			continue
		}
		newHash, ok := checksumAlgorithms[lower]
		if !ok {
			return nil, ErrNotImplemented.WithMessage("The " + lower + " checksum is not supported by jolang.")
		}
		want, err := base64.StdEncoding.DecodeString(h.Get(name))
		if err != nil {
			return nil, ErrInvalidDigest
		}
		return &checksumReader{r: body, h: newHash(), want: want}, nil
	}
	return body, nil
}

type checksumReader struct {
	r    io.Reader
	h    hash.Hash
	want []byte
}

func (c *checksumReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.h.Write(p[:n])
	if errors.Is(err, io.EOF) && !bytes.Equal(c.h.Sum(nil), c.want) {
		return n, ErrBadDigest
	}
	return n, err
}
