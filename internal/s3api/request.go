package s3api

import (
	"crypto/md5" // #nosec G501 -- Content-MD5 is an integrity check defined by S3.
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"

	"github.com/gewall/jolang/internal/meta"
	"github.com/gewall/jolang/internal/object"
)

const userMetaPrefix = "x-amz-meta-"

// unsupportedHeaders change what a request means. Ignoring them would make a
// client believe, say, that its object is encrypted, so they are refused.
var unsupportedHeaders = []string{
	"x-amz-server-side-encryption",
	"x-amz-object-lock-",
	"x-amz-tagging",
	"x-amz-website-redirect-location",
	"x-amz-grant-",
}

func rejectUnsupportedHeaders(h http.Header) error {
	for name := range h {
		lower := strings.ToLower(name)
		for _, p := range unsupportedHeaders {
			if strings.HasPrefix(lower, p) {
				return ErrNotImplemented.WithMessage("The " + lower + " header is not supported by jolang.")
			}
		}
	}
	return nil
}

// isStreaming reports an aws-chunked body; its framing was already
// validated and is decoded by the authentication layer.
func isStreaming(h http.Header) bool {
	return strings.HasPrefix(h.Get("X-Amz-Content-Sha256"), "STREAMING-")
}

// storedEncoding drops aws-chunked, a transfer detail, from Content-Encoding.
func storedEncoding(v string) string {
	var kept []string
	for _, e := range strings.Split(v, ",") {
		if e = strings.TrimSpace(e); e != "" && !strings.EqualFold(e, "aws-chunked") {
			kept = append(kept, e)
		}
	}
	return strings.Join(kept, ", ")
}

func headersFrom(h http.Header) meta.Headers {
	return meta.Headers{
		ContentType:        h.Get("Content-Type"),
		ContentEncoding:    storedEncoding(h.Get("Content-Encoding")),
		ContentDisposition: h.Get("Content-Disposition"),
		ContentLanguage:    h.Get("Content-Language"),
		CacheControl:       h.Get("Cache-Control"),
		Expires:            h.Get("Expires"),
	}
}

// userMetaFrom collects x-amz-meta-* headers, with lower-case names as S3
// stores them.
func userMetaFrom(h http.Header) map[string]string {
	var m map[string]string
	for name, vals := range h {
		lower := strings.ToLower(name)
		if suffix, ok := strings.CutPrefix(lower, userMetaPrefix); ok && suffix != "" {
			if m == nil {
				m = map[string]string{}
			}
			m[suffix] = strings.Join(vals, ",")
		}
	}
	return m
}

// contentMD5 decodes the Content-MD5 header; nil when absent.
func contentMD5(h http.Header) ([]byte, error) {
	v := h.Get("Content-Md5")
	if v == "" {
		return nil, nil
	}
	sum, err := base64.StdEncoding.DecodeString(v)
	if err != nil || len(sum) != md5.Size {
		return nil, ErrInvalidDigest
	}
	return sum, nil
}

func conditionsFrom(h http.Header) object.Conditions {
	// An unparsable date makes the condition absent, as RFC 9110 requires.
	ims, _ := http.ParseTime(h.Get("If-Modified-Since"))
	ius, _ := http.ParseTime(h.Get("If-Unmodified-Since"))
	return object.Conditions{
		IfMatch:           h.Get("If-Match"),
		IfNoneMatch:       h.Get("If-None-Match"),
		IfModifiedSince:   ims,
		IfUnmodifiedSince: ius,
	}
}

// setObjectHeaders writes the stored headers of o onto a GET or HEAD response.
func setObjectHeaders(h http.Header, o meta.Object) {
	setValidators(h, o)
	contentType := o.Headers.ContentType
	if contentType == "" {
		contentType = "binary/octet-stream" // S3's default
	}
	h.Set("Content-Type", contentType)
	h.Set("Accept-Ranges", "bytes")
	for name, v := range map[string]string{
		"Content-Encoding":    o.Headers.ContentEncoding,
		"Content-Disposition": o.Headers.ContentDisposition,
		"Content-Language":    o.Headers.ContentLanguage,
		"Cache-Control":       o.Headers.CacheControl,
		"Expires":             o.Headers.Expires,
	} {
		if v != "" {
			h.Set(name, v)
		}
	}
	for k, v := range o.UserMeta {
		h[http.CanonicalHeaderKey(userMetaPrefix+k)] = []string{v}
	}
}

// setValidators writes the headers a 304 response must still carry.
func setValidators(h http.Header, o meta.Object) {
	h.Set("ETag", o.ETag)
	h.Set("Last-Modified", o.Modified.UTC().Format(http.TimeFormat))
}

func parseMaxKeys(v string) (int, error) {
	if v == "" {
		return object.DefaultMaxKeys, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, ErrInvalidArgument.WithMessage("max-keys must be a non-negative integer.")
	}
	return n, nil
}
