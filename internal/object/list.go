package object

import (
	"context"
	"strings"

	"github.com/gewall/jolang/internal/meta"
)

// ListInput is a ListObjects request, already decoded from v1 or v2 form.
type ListInput struct {
	Bucket    string
	Prefix    string
	Delimiter string
	// After is exclusive: the start-after, marker or decoded continuation.
	After   string
	MaxKeys int
}

// ListOutput is one page of a listing.
type ListOutput struct {
	Objects        []meta.Object
	CommonPrefixes []string
	IsTruncated    bool
	// NextAfter resumes the listing when IsTruncated: the last key or
	// common prefix returned.
	NextAfter string
}

// List returns objects in key order, rolling keys that contain Delimiter
// after Prefix up into common prefixes. Objects and common prefixes together
// count toward MaxKeys (capped at DefaultMaxKeys).
func (s *Service) List(ctx context.Context, in ListInput) (ListOutput, error) {
	if in.MaxKeys < 0 {
		return ListOutput{}, ErrInvalidMaxKeys
	}
	limit := min(in.MaxKeys, DefaultMaxKeys)
	var out ListOutput
	if limit == 0 {
		return out, nil
	}

	// When resuming right after a common prefix, its keys were already
	// rolled up: skip them rather than emit the prefix again.
	lastPrefix := ""
	if cp, ok := commonPrefix(in.After, in.Prefix, in.Delimiter); ok && cp == in.After {
		lastPrefix = cp
	}

	count := 0
	err := s.meta.ScanObjects(ctx, in.Bucket, in.Prefix, in.After, func(o meta.Object) (string, bool) {
		cp, isGrouped := commonPrefix(o.Key, in.Prefix, in.Delimiter)
		if isGrouped && cp == lastPrefix {
			return skipPast(cp)
		}
		if count == limit {
			out.IsTruncated = true
			return "", true
		}
		count++
		if isGrouped {
			out.CommonPrefixes = append(out.CommonPrefixes, cp)
			out.NextAfter, lastPrefix = cp, cp
			return skipPast(cp)
		}
		o.Inline = nil // listings carry metadata only
		out.Objects = append(out.Objects, o)
		out.NextAfter = o.Key
		return "", false
	})
	if err != nil {
		return ListOutput{}, err
	}
	if !out.IsTruncated {
		out.NextAfter = ""
	}
	return out, nil
}

// commonPrefix returns the prefix key rolls up into: everything up to and
// including the first delimiter after prefix.
func commonPrefix(key, prefix, delimiter string) (string, bool) {
	if delimiter == "" || !strings.HasPrefix(key, prefix) {
		return "", false
	}
	i := strings.Index(key[len(prefix):], delimiter)
	if i < 0 {
		return "", false
	}
	return key[:len(prefix)+i+len(delimiter)], true
}

// skipPast tells the scan to jump to the first key that does not start with
// p, or to stop if there is none.
func skipPast(p string) (string, bool) {
	next, ok := prefixEnd(p)
	return next, !ok
}

// prefixEnd returns the smallest string greater than every string starting
// with p. It is false when no such string exists (p is all 0xff bytes).
func prefixEnd(p string) (string, bool) {
	b := []byte(p)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1]), true
		}
	}
	return "", false
}
