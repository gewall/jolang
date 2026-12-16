package object

import (
	"errors"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/meta"
)

func TestConditions_Evaluate(t *testing.T) {
	mod := time.Date(2026, 12, 1, 10, 0, 0, 500_000_000, time.UTC) // sub-second part must not matter
	obj := meta.Object{ETag: `"abc"`, Modified: mod}
	before, same, after := mod.Add(-time.Hour), mod.Truncate(time.Second), mod.Add(time.Hour)

	tests := []struct {
		name string
		cond Conditions
		want error
	}{
		{"no headers", Conditions{}, nil},

		{"If-Match equal", Conditions{IfMatch: `"abc"`}, nil},
		{"If-Match without quotes", Conditions{IfMatch: `abc`}, nil},
		{"If-Match in a list", Conditions{IfMatch: `"x", "abc"`}, nil},
		{"If-Match star", Conditions{IfMatch: `*`}, nil},
		{"If-Match different -> 412", Conditions{IfMatch: `"xyz"`}, ErrPreconditionFailed},

		{"If-Unmodified-Since later", Conditions{IfUnmodifiedSince: after}, nil},
		{"If-Unmodified-Since same second", Conditions{IfUnmodifiedSince: same}, nil},
		{"If-Unmodified-Since earlier -> 412", Conditions{IfUnmodifiedSince: before}, ErrPreconditionFailed},
		{"If-Match wins over If-Unmodified-Since", Conditions{IfMatch: `"abc"`, IfUnmodifiedSince: before}, nil},

		{"If-None-Match equal -> 304", Conditions{IfNoneMatch: `"abc"`}, ErrNotModified},
		{"If-None-Match weak equal -> 304", Conditions{IfNoneMatch: `W/"abc"`}, ErrNotModified},
		{"If-None-Match star -> 304", Conditions{IfNoneMatch: `*`}, ErrNotModified},
		{"If-None-Match different", Conditions{IfNoneMatch: `"xyz"`}, nil},

		{"If-Modified-Since earlier", Conditions{IfModifiedSince: before}, nil},
		{"If-Modified-Since same second -> 304", Conditions{IfModifiedSince: same}, ErrNotModified},
		{"If-Modified-Since later -> 304", Conditions{IfModifiedSince: after}, ErrNotModified},
		{"If-None-Match wins over If-Modified-Since", Conditions{IfNoneMatch: `"xyz"`, IfModifiedSince: after}, nil},

		{"412 wins over 304", Conditions{IfMatch: `"xyz"`, IfNoneMatch: `"abc"`}, ErrPreconditionFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cond.evaluate(obj); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestHead_NotModifiedStillReturnsObject(t *testing.T) {
	s, _, _ := newTestService()
	o := put(t, s, "a.txt", []byte("abc"))

	out, err := s.Head(t.Context(), GetInput{Bucket: "photos", Key: "a.txt", Cond: Conditions{IfNoneMatch: o.ETag}})

	if !errors.Is(err, ErrNotModified) {
		t.Fatalf("got %v, want ErrNotModified", err)
	}
	if out.Object.ETag != o.ETag {
		t.Fatal("a 304 needs the object's ETag and Last-Modified")
	}
}
