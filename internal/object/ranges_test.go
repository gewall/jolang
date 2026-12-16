package object

import (
	"errors"
	"testing"
)

func TestParseRange(t *testing.T) {
	tests := []struct {
		name    string
		header  string
		size    int64
		want    *ByteRange
		wantErr error
	}{
		{"absent", "", 100, nil, nil},
		{"closed", "bytes=0-9", 100, &ByteRange{0, 9}, nil},
		{"single byte", "bytes=5-5", 100, &ByteRange{5, 5}, nil},
		{"open ended", "bytes=90-", 100, &ByteRange{90, 99}, nil},
		{"end past size is clamped", "bytes=90-500", 100, &ByteRange{90, 99}, nil},
		{"suffix", "bytes=-10", 100, &ByteRange{90, 99}, nil},
		{"suffix longer than object", "bytes=-500", 100, &ByteRange{0, 99}, nil},
		{"spaces around spec", "bytes= 1-2 ", 100, &ByteRange{1, 2}, nil},

		{"start past end -> 416", "bytes=100-", 100, nil, ErrInvalidRange},
		{"zero-length suffix -> 416", "bytes=-0", 100, nil, ErrInvalidRange},
		{"empty object -> 416", "bytes=0-0", 0, nil, ErrInvalidRange},
		{"suffix of empty object -> 416", "bytes=-5", 0, nil, ErrInvalidRange},

		// Malformed or unsupported headers are ignored: the whole object is sent.
		{"other unit", "items=0-9", 100, nil, nil},
		{"multiple ranges", "bytes=0-1,5-6", 100, nil, nil},
		{"no dash", "bytes=5", 100, nil, nil},
		{"end before start", "bytes=9-0", 100, nil, nil},
		{"not a number", "bytes=a-9", 100, nil, nil},
		{"end not a number", "bytes=0-z", 100, nil, nil},
		{"negative suffix", "bytes=--5", 100, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseRange(tt.header, tt.size)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestByteRange_Length(t *testing.T) {
	if got := (ByteRange{Start: 10, End: 19}).Length(); got != 10 {
		t.Fatalf("Length = %d, want 10", got)
	}
}
