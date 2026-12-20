package object

import "testing"

// FuzzParseRange checks that any accepted Range lies inside the object.
func FuzzParseRange(f *testing.F) {
	for _, h := range []string{"bytes=0-9", "bytes=-5", "bytes=5-", "bytes=9-0", "bytes=--1", "bytes=0-1,2-3", ""} {
		f.Add(h, int64(10))
	}
	f.Add("bytes=9223372036854775807-", int64(1<<62))
	f.Fuzz(func(t *testing.T, header string, size int64) {
		if size < 0 {
			size = -size
		}
		r, err := parseRange(header, size)
		if err != nil || r == nil {
			return
		}
		if r.Start < 0 || r.End < r.Start || r.End >= size {
			t.Fatalf("parseRange(%q, %d) = %+v: outside the object", header, size, r)
		}
	})
}

// FuzzParseCopyRange checks the stricter copy-source range the same way.
func FuzzParseCopyRange(f *testing.F) {
	f.Add("bytes=0-9", int64(10))
	f.Add("bytes=5-4", int64(10))
	f.Fuzz(func(t *testing.T, header string, size int64) {
		start, end, err := parseCopyRange(header, size)
		if err != nil {
			return
		}
		if start < 0 || end < start || end >= size {
			t.Fatalf("parseCopyRange(%q, %d) = %d-%d: outside the object", header, size, start, end)
		}
	})
}
