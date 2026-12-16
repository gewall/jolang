package object

import (
	"errors"
	"slices"
	"testing"
)

func seedListing(t *testing.T) *Service {
	t.Helper()
	s, _, _ := newTestService()
	for _, k := range []string{
		"a.txt",
		"photos/2025/a.jpg",
		"photos/2026/b.jpg",
		"photos/2026/c.jpg",
		"photos/x.jpg",
		"z.txt",
	} {
		put(t, s, k, []byte(k))
	}
	return s
}

func keysOf(out ListOutput) []string {
	var keys []string
	for _, o := range out.Objects {
		keys = append(keys, o.Key)
	}
	return keys
}

func TestList(t *testing.T) {
	s := seedListing(t)

	tests := []struct {
		name          string
		in            ListInput
		wantKeys      []string
		wantPrefixes  []string
		wantTruncated bool
		wantNext      string
	}{
		{"everything", ListInput{MaxKeys: 1000},
			[]string{"a.txt", "photos/2025/a.jpg", "photos/2026/b.jpg", "photos/2026/c.jpg", "photos/x.jpg", "z.txt"}, nil, false, ""},
		{"prefix", ListInput{Prefix: "photos/2026/", MaxKeys: 1000},
			[]string{"photos/2026/b.jpg", "photos/2026/c.jpg"}, nil, false, ""},
		{"delimiter at the root", ListInput{Delimiter: "/", MaxKeys: 1000},
			[]string{"a.txt", "z.txt"}, []string{"photos/"}, false, ""},
		{"prefix and delimiter", ListInput{Prefix: "photos/", Delimiter: "/", MaxKeys: 1000},
			[]string{"photos/x.jpg"}, []string{"photos/2025/", "photos/2026/"}, false, ""},
		{"truncated on objects", ListInput{MaxKeys: 2},
			[]string{"a.txt", "photos/2025/a.jpg"}, nil, true, "photos/2025/a.jpg"},
		{"truncated on a common prefix", ListInput{Prefix: "photos/", Delimiter: "/", MaxKeys: 2},
			nil, []string{"photos/2025/", "photos/2026/"}, true, "photos/2026/"},
		{"resume after a common prefix skips its keys", ListInput{Prefix: "photos/", Delimiter: "/", After: "photos/2026/", MaxKeys: 2},
			[]string{"photos/x.jpg"}, nil, false, ""},
		{"start after a key inside a group", ListInput{Delimiter: "/", After: "photos/2025/a.jpg", MaxKeys: 1000},
			[]string{"z.txt"}, []string{"photos/"}, false, ""},
		{"exact fit is not truncated", ListInput{Prefix: "photos/2026/", MaxKeys: 2},
			[]string{"photos/2026/b.jpg", "photos/2026/c.jpg"}, nil, false, ""},
		{"multi-character delimiter", ListInput{Delimiter: "/20", MaxKeys: 1000},
			[]string{"a.txt", "photos/x.jpg", "z.txt"}, []string{"photos/20"}, false, ""},
		{"max-keys above the cap is capped", ListInput{MaxKeys: 5000},
			[]string{"a.txt", "photos/2025/a.jpg", "photos/2026/b.jpg", "photos/2026/c.jpg", "photos/x.jpg", "z.txt"}, nil, false, ""},
		{"max-keys 0", ListInput{MaxKeys: 0}, nil, nil, false, ""},
		{"no match", ListInput{Prefix: "videos/", MaxKeys: 1000}, nil, nil, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in
			in.Bucket = "photos"
			out, err := s.List(t.Context(), in)
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if got := keysOf(out); !slices.Equal(got, tt.wantKeys) {
				t.Errorf("keys = %v, want %v", got, tt.wantKeys)
			}
			if !slices.Equal(out.CommonPrefixes, tt.wantPrefixes) {
				t.Errorf("common prefixes = %v, want %v", out.CommonPrefixes, tt.wantPrefixes)
			}
			if out.IsTruncated != tt.wantTruncated || out.NextAfter != tt.wantNext {
				t.Errorf("truncated=%v next=%q, want %v %q", out.IsTruncated, out.NextAfter, tt.wantTruncated, tt.wantNext)
			}
		})
	}
}

func TestList_PagingVisitsEveryKeyOnce(t *testing.T) {
	s := seedListing(t)
	var all []string
	in := ListInput{Bucket: "photos", Delimiter: "/", Prefix: "photos/", MaxKeys: 1}
	for page := 0; page < 10; page++ {
		out, err := s.List(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, keysOf(out)...)
		all = append(all, out.CommonPrefixes...)
		if !out.IsTruncated {
			break
		}
		in.After = out.NextAfter
	}
	want := []string{"photos/2025/", "photos/2026/", "photos/x.jpg"}
	if !slices.Equal(all, want) {
		t.Fatalf("paged listing = %v, want %v", all, want)
	}
}

func TestList_StripsInlineContent(t *testing.T) {
	s := seedListing(t)
	out, err := s.List(t.Context(), ListInput{Bucket: "photos", MaxKeys: 1})
	if err != nil {
		t.Fatal(err)
	}
	if out.Objects[0].Inline != nil {
		t.Fatal("listing carried object content")
	}
}

func TestList_Errors(t *testing.T) {
	s, m, _ := newTestService()
	if _, err := s.List(t.Context(), ListInput{MaxKeys: -1}); !errors.Is(err, ErrInvalidMaxKeys) {
		t.Errorf("negative max-keys = %v, want ErrInvalidMaxKeys", err)
	}
	boom := errors.New("boom")
	m.err = boom
	if _, err := s.List(t.Context(), ListInput{MaxKeys: 10}); !errors.Is(err, boom) {
		t.Errorf("store failure = %v, want boom", err)
	}
}

func TestPrefixEnd(t *testing.T) {
	tests := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"photos/", "photos0", true},
		{"a", "b", true},
		{"a\xff", "b", true},
		{"\xff\xff", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		got, ok := prefixEnd(tt.in)
		if got != tt.want || ok != tt.wantOK {
			t.Errorf("prefixEnd(%q) = (%q, %v), want (%q, %v)", tt.in, got, ok, tt.want, tt.wantOK)
		}
	}
}
