package s3api

import (
	"bytes"
	"encoding/base64"
	"errors"
	"hash"
	"io"
	"net/http"
	"strings"

	"github.com/gewall/jolang/internal/checksum"
)

// verifyChecksum wraps body so that a client-supplied x-amz-checksum-* header
// is checked when the body reaches EOF. A checksum algorithm jolang does not
// know is refused: silently skipping it would claim a verification that
// never happened. Checksums sent as aws-chunked trailers are verified by the
// chunk decoder instead.
func verifyChecksum(h http.Header, body io.Reader) (io.Reader, error) {
	for name := range h {
		if !checksum.IsValueHeader(name) {
			continue
		}
		lower := strings.ToLower(name)
		sum, ok := checksum.New(lower)
		if !ok {
			return nil, ErrNotImplemented.WithMessage("The " + lower + " checksum is not supported by jolang.")
		}
		want, err := base64.StdEncoding.DecodeString(h.Get(name))
		if err != nil {
			return nil, ErrInvalidDigest
		}
		return &checksumReader{r: body, h: sum, want: want}, nil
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
