package object

import (
	"strconv"
	"strings"
	"time"

	"github.com/gewall/jolang/internal/meta"
)

// Conditions are the HTTP preconditions of a GET or HEAD. Zero fields are
// absent headers.
type Conditions struct {
	IfMatch           string
	IfNoneMatch       string
	IfModifiedSince   time.Time
	IfUnmodifiedSince time.Time
}

// evaluate applies the precedence of RFC 9110 section 13.2.2: If-Match, else
// If-Unmodified-Since; then If-None-Match, else If-Modified-Since.
func (c Conditions) evaluate(o meta.Object) error {
	// HTTP dates have one-second resolution.
	modified := o.Modified.Truncate(time.Second)

	switch {
	case c.IfMatch != "":
		if !etagListMatches(c.IfMatch, o.ETag) {
			return ErrPreconditionFailed
		}
	case !c.IfUnmodifiedSince.IsZero():
		if modified.After(c.IfUnmodifiedSince) {
			return ErrPreconditionFailed
		}
	}

	switch {
	case c.IfNoneMatch != "":
		if etagListMatches(c.IfNoneMatch, o.ETag) {
			return ErrNotModified
		}
	case !c.IfModifiedSince.IsZero():
		if !modified.After(c.IfModifiedSince) {
			return ErrNotModified
		}
	}
	return nil
}

// etagListMatches reports whether a header such as `"a", W/"b"` or `*`
// names etag. Quotes are optional: some clients leave them out.
func etagListMatches(header, etag string) bool {
	want := unquote(etag)
	for _, candidate := range strings.Split(header, ",") {
		c := strings.TrimSpace(candidate)
		if c == "*" || unquote(strings.TrimPrefix(c, "W/")) == want {
			return true
		}
	}
	return false
}

func unquote(s string) string {
	if u, err := strconv.Unquote(s); err == nil {
		return u
	}
	return s
}
