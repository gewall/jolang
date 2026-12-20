package object

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gewall/jolang/internal/meta"
)

func startUpload(t *testing.T, s *Service, key string) meta.Upload {
	t.Helper()
	u, err := s.CreateUpload(t.Context(), CreateUploadInput{
		Bucket: "photos", Key: key,
		Headers: meta.Headers{ContentType: "video/mp4"}, UserMeta: map[string]string{"author": "algi"},
	})
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	return u
}

func uploadPart(t *testing.T, s *Service, u meta.Upload, n int, data []byte) meta.Part {
	t.Helper()
	p, err := s.UploadPart(t.Context(), UploadPartInput{
		Bucket: u.Bucket, Key: u.Key, UploadID: u.ID, PartNumber: n,
		Body: bytes.NewReader(data), Size: int64(len(data)),
	})
	if err != nil {
		t.Fatalf("UploadPart(%d): %v", n, err)
	}
	return p
}

// multipartETag is the S3 rule: MD5 of the concatenated part MD5s, "-N".
func multipartETag(parts ...[]byte) string {
	var all []byte
	for _, p := range parts {
		sum := md5.Sum(p)
		all = append(all, sum[:]...)
	}
	sum := md5.Sum(all)
	return `"` + hex.EncodeToString(sum[:]) + "-" + string(rune('0'+len(parts))) + `"`
}

func TestCreateUpload(t *testing.T) {
	s, m, _ := newTestService()

	u := startUpload(t, s, "big.mp4")

	if !regexp.MustCompile(`^[0-9a-f]{48}$`).MatchString(u.ID) {
		t.Fatalf("upload ID %q is not 48 hex characters", u.ID)
	}
	if !strings.HasPrefix(u.ID, hex.EncodeToString(binaryNanos(testNow.UnixNano()))) {
		t.Fatalf("upload ID %q does not start with the initiation time", u.ID)
	}
	if other := startUpload(t, s, "big.mp4"); other.ID == u.ID {
		t.Fatal("two uploads got the same ID")
	}
	if m.uploads[u.ID].Headers.ContentType != "video/mp4" || m.uploads[u.ID].UserMeta["author"] != "algi" {
		t.Fatalf("stored upload = %+v", m.uploads[u.ID])
	}
}

func binaryNanos(n int64) []byte {
	b := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		b[i] = byte(n)
		n >>= 8
	}
	return b
}

func TestCreateUpload_Rejections(t *testing.T) {
	tests := []struct {
		name string
		in   CreateUploadInput
		rand []byte
		want error
	}{
		{"invalid key", CreateUploadInput{Bucket: "photos", Key: ""}, nil, ErrInvalidKey},
		{"metadata too large", CreateUploadInput{Bucket: "photos", Key: "k", UserMeta: map[string]string{"k": strings.Repeat("v", 3000)}}, nil, ErrMetadataTooLarge},
		{"no randomness", CreateUploadInput{Bucket: "photos", Key: "k"}, []byte{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _, _ := newTestService()
			if tt.rand != nil {
				s.rand = bytes.NewReader(tt.rand)
			}
			_, err := s.CreateUpload(t.Context(), tt.in)
			if err == nil || (tt.want != nil && !errors.Is(err, tt.want)) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}

	s, m, _ := newTestService()
	m.err = meta.ErrBucketNotFound
	if _, err := s.CreateUpload(t.Context(), CreateUploadInput{Bucket: "missing", Key: "k"}); !errors.Is(err, meta.ErrBucketNotFound) {
		t.Fatalf("missing bucket = %v", err)
	}
}

func TestMultipart_FullRoundTrip(t *testing.T) {
	s, m, _ := newTestService()
	u := startUpload(t, s, "big.mp4")
	p1, p2, p3 := payload(3000), payload(2500), []byte("tail")

	// Parts may arrive in any order and be re-uploaded.
	uploadPart(t, s, u, 2, []byte("first try"))
	uploadPart(t, s, u, 3, p3)
	uploadPart(t, s, u, 1, p1)
	e2 := uploadPart(t, s, u, 2, p2)

	o, err := s.CompleteUpload(t.Context(), CompleteInput{
		Bucket: "photos", Key: "big.mp4", UploadID: u.ID,
		Parts: []CompletedPart{{1, etagOf(p1)}, {2, strings.Trim(e2.ETag, `"`)}, {3, etagOf(p3)}},
	})
	if err != nil {
		t.Fatalf("CompleteUpload: %v", err)
	}

	if o.ETag != multipartETag(p1, p2, p3) || o.Size != int64(len(p1)+len(p2)+len(p3)) {
		t.Fatalf("object ETag %s size %d, want %s %d", o.ETag, o.Size, multipartETag(p1, p2, p3), len(p1)+len(p2)+len(p3))
	}
	if !slices.Equal(o.PartSizes, []int64{3000, 2500, 4}) || o.Headers.ContentType != "video/mp4" || o.UserMeta["author"] != "algi" {
		t.Fatalf("object = %+v", o)
	}
	if _, pending := m.uploads[u.ID]; pending {
		t.Fatal("upload still pending after completion")
	}
	out, err := s.Get(t.Context(), GetInput{Bucket: "photos", Key: "big.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	want := append(append(bytes.Clone(p1), p2...), p3...)
	if got := readAll(t, out); !bytes.Equal(got, want) {
		t.Fatal("assembled content differs from the parts")
	}
	if out.PartsCount != 3 {
		t.Fatalf("PartsCount = %d, want 3", out.PartsCount)
	}
}

func TestGet_PartNumber(t *testing.T) {
	s, _, _ := newTestService()
	u := startUpload(t, s, "big.mp4")
	p1, p2 := payload(3000), []byte("second part")
	uploadPart(t, s, u, 1, p1)
	uploadPart(t, s, u, 2, p2)
	if _, err := s.CompleteUpload(t.Context(), CompleteInput{
		Bucket: "photos", Key: "big.mp4", UploadID: u.ID, Parts: []CompletedPart{{1, etagOf(p1)}, {2, etagOf(p2)}},
	}); err != nil {
		t.Fatal(err)
	}
	put(t, s, "single.txt", []byte("single"))
	put(t, s, "empty.txt", nil)

	tests := []struct {
		name, key string
		part      int
		want      []byte
		wantRange *ByteRange
		wantErr   error
	}{
		{"first part", "big.mp4", 1, p1, &ByteRange{0, 2999}, nil},
		{"second part", "big.mp4", 2, p2, &ByteRange{3000, 3010}, nil},
		{"past the last part", "big.mp4", 3, nil, nil, ErrInvalidPartNumber},
		{"single-part object, part 1", "single.txt", 1, []byte("single"), &ByteRange{0, 5}, nil},
		{"single-part object, part 2", "single.txt", 2, nil, nil, ErrInvalidPartNumber},
		{"empty object, part 1", "empty.txt", 1, []byte{}, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := s.Get(t.Context(), GetInput{Bucket: "photos", Key: tt.key, PartNumber: tt.part})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if (out.Range == nil) != (tt.wantRange == nil) || (out.Range != nil && *out.Range != *tt.wantRange) {
				t.Fatalf("range = %+v, want %+v", out.Range, tt.wantRange)
			}
			if got := readAll(t, out); !bytes.Equal(got, tt.want) {
				t.Fatalf("got %d bytes, want %d", len(got), len(tt.want))
			}
		})
	}

	if _, err := s.Get(t.Context(), GetInput{Bucket: "photos", Key: "big.mp4", PartNumber: 1, Range: "bytes=0-1"}); !errors.Is(err, ErrRangeWithPart) {
		t.Fatalf("range with partNumber = %v, want ErrRangeWithPart", err)
	}
}

func TestUploadPart_Rejections(t *testing.T) {
	data := payload(500)
	wrongMD5 := md5.Sum([]byte("other"))

	tests := []struct {
		name   string
		mutate func(*UploadPartInput)
		want   error
	}{
		{"part number 0", func(in *UploadPartInput) { in.PartNumber = 0 }, ErrInvalidPartNumber},
		{"part number 10001", func(in *UploadPartInput) { in.PartNumber = 10001 }, ErrInvalidPartNumber},
		{"larger than 5 GiB", func(in *UploadPartInput) { in.Size = MaxPartSize + 1 }, ErrEntityTooLarge},
		{"negative size", func(in *UploadPartInput) { in.Size = -1 }, ErrSizeMismatch},
		{"malformed upload ID", func(in *UploadPartInput) { in.UploadID = "../../etc" }, meta.ErrUploadNotFound},
		{"non-hex upload ID", func(in *UploadPartInput) { in.UploadID = strings.Repeat("z", 48) }, meta.ErrUploadNotFound},
		{"unknown upload ID", func(in *UploadPartInput) { in.UploadID = strings.Repeat("a", 48) }, meta.ErrUploadNotFound},
		{"other key's upload", func(in *UploadPartInput) { in.Key = "other.mp4" }, meta.ErrUploadNotFound},
		{"body too short", func(in *UploadPartInput) { in.Size = 600 }, ErrSizeMismatch},
		{"wrong Content-MD5", func(in *UploadPartInput) { in.ContentMD5 = wrongMD5[:] }, ErrBadDigest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, m, _ := newTestService()
			u := startUpload(t, s, "big.mp4")
			in := UploadPartInput{
				Bucket: "photos", Key: "big.mp4", UploadID: u.ID, PartNumber: 1,
				Body: bytes.NewReader(data), Size: int64(len(data)),
			}
			tt.mutate(&in)

			if _, err := s.UploadPart(t.Context(), in); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if len(m.parts[u.ID]) != 0 {
				t.Fatal("a rejected part was recorded")
			}
		})
	}
}

func TestUploadPart_AcceptsMatchingContentMD5(t *testing.T) {
	s, _, _ := newTestService()
	u := startUpload(t, s, "big.mp4")
	data := payload(500)
	sum := md5.Sum(data)

	if _, err := s.UploadPart(t.Context(), UploadPartInput{
		Bucket: "photos", Key: "big.mp4", UploadID: u.ID, PartNumber: 1,
		Body: bytes.NewReader(data), Size: 500, ContentMD5: sum[:],
	}); err != nil {
		t.Fatalf("UploadPart: %v", err)
	}
}

func TestCompleteUpload_Rejections(t *testing.T) {
	small, big := []byte("small"), payload(200)

	tests := []struct {
		name  string
		parts []CompletedPart
		setup func(*fakeMeta)
		id    string
		want  error
	}{
		{"no parts", nil, nil, "", ErrInvalidCompletion},
		{"descending order", []CompletedPart{{2, etagOf(big)}, {1, etagOf(big)}}, nil, "", ErrInvalidPartOrder},
		{"duplicate part", []CompletedPart{{1, etagOf(big)}, {1, etagOf(big)}}, nil, "", ErrInvalidPartOrder},
		{"part never uploaded", []CompletedPart{{1, etagOf(big)}, {9, etagOf(big)}}, nil, "", ErrInvalidPart},
		{"wrong ETag", []CompletedPart{{1, `"0123"`}}, nil, "", ErrInvalidPart},
		{"non-final part below the minimum", []CompletedPart{{3, etagOf(small)}, {4, etagOf(big)}}, nil, "", ErrEntityTooSmall},
		{"part changed during completion", []CompletedPart{{1, etagOf(big)}}, func(m *fakeMeta) { m.completeErr = meta.ErrPartChanged }, "", ErrInvalidPart},
		{"malformed upload ID", []CompletedPart{{1, etagOf(big)}}, nil, "nope", meta.ErrUploadNotFound},
		{"unknown upload", []CompletedPart{{1, etagOf(big)}}, nil, strings.Repeat("b", 48), meta.ErrUploadNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, m, _ := newTestService()
			u := startUpload(t, s, "big.mp4")
			uploadPart(t, s, u, 1, big)
			uploadPart(t, s, u, 3, small)
			uploadPart(t, s, u, 4, big)
			if tt.setup != nil {
				tt.setup(m)
			}
			id := u.ID
			if tt.id != "" {
				id = tt.id
			}

			_, err := s.CompleteUpload(t.Context(), CompleteInput{Bucket: "photos", Key: "big.mp4", UploadID: id, Parts: tt.parts})
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if _, ok := m.objects[fk("photos", "big.mp4")]; ok {
				t.Fatal("a rejected completion created the object")
			}
		})
	}
}

func TestCompleteUpload_LastPartMayBeSmall(t *testing.T) {
	s, _, _ := newTestService()
	u := startUpload(t, s, "big.mp4")
	big, small := payload(200), []byte("x")
	uploadPart(t, s, u, 1, big)
	uploadPart(t, s, u, 2, small)

	if _, err := s.CompleteUpload(t.Context(), CompleteInput{
		Bucket: "photos", Key: "big.mp4", UploadID: u.ID, Parts: []CompletedPart{{1, etagOf(big)}, {2, etagOf(small)}},
	}); err != nil {
		t.Fatalf("CompleteUpload: %v", err)
	}
}

func TestCompleteUpload_CorruptStoredETag(t *testing.T) {
	s, m, _ := newTestService()
	u := startUpload(t, s, "big.mp4")
	m.parts[u.ID][1] = meta.Part{Number: 1, Size: 10, ETag: `"not-hex"`}

	_, err := s.CompleteUpload(t.Context(), CompleteInput{
		Bucket: "photos", Key: "big.mp4", UploadID: u.ID, Parts: []CompletedPart{{1, `"not-hex"`}},
	})
	if err == nil || !strings.Contains(err.Error(), "corrupt ETag") {
		t.Fatalf("got %v, want a corrupt ETag error", err)
	}
}

func TestAbortUpload(t *testing.T) {
	s, m, _ := newTestService()
	u := startUpload(t, s, "big.mp4")
	uploadPart(t, s, u, 1, payload(10))

	if err := s.AbortUpload(t.Context(), "photos", "big.mp4", u.ID); err != nil {
		t.Fatalf("AbortUpload: %v", err)
	}
	if _, ok := m.uploads[u.ID]; ok {
		t.Fatal("upload still present")
	}
	if err := s.AbortUpload(t.Context(), "photos", "big.mp4", u.ID); !errors.Is(err, meta.ErrUploadNotFound) {
		t.Fatalf("second abort = %v", err)
	}
	if err := s.AbortUpload(t.Context(), "photos", "big.mp4", "bad"); !errors.Is(err, meta.ErrUploadNotFound) {
		t.Fatalf("malformed ID = %v", err)
	}
}

func TestListParts(t *testing.T) {
	s, _, _ := newTestService()
	u := startUpload(t, s, "big.mp4")
	for n := 1; n <= 5; n++ {
		uploadPart(t, s, u, n, payload(10*n))
	}
	list := func(after, max int) ListPartsOutput {
		t.Helper()
		out, err := s.ListParts(t.Context(), ListPartsInput{Bucket: "photos", Key: "big.mp4", UploadID: u.ID, After: after, MaxParts: max})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	numbers := func(out ListPartsOutput) []int {
		var n []int
		for _, p := range out.Parts {
			n = append(n, p.Number)
			if p.Blocks != nil {
				t.Error("listing carried block references")
			}
		}
		return n
	}

	first := list(0, 2)
	if !slices.Equal(numbers(first), []int{1, 2}) || !first.IsTruncated || first.NextAfter != 2 || first.Upload.ID != u.ID {
		t.Fatalf("first page = %v truncated=%v next=%d", numbers(first), first.IsTruncated, first.NextAfter)
	}
	rest := list(first.NextAfter, 0)
	if !slices.Equal(numbers(rest), []int{3, 4, 5}) || rest.IsTruncated {
		t.Fatalf("second page = %v truncated=%v", numbers(rest), rest.IsTruncated)
	}
	if _, err := s.ListParts(t.Context(), ListPartsInput{Bucket: "photos", Key: "big.mp4", UploadID: "bad"}); !errors.Is(err, meta.ErrUploadNotFound) {
		t.Fatalf("malformed ID = %v", err)
	}
	if _, err := s.ListParts(t.Context(), ListPartsInput{Bucket: "photos", Key: "big.mp4", UploadID: strings.Repeat("c", 48)}); !errors.Is(err, meta.ErrUploadNotFound) {
		t.Fatalf("unknown ID = %v", err)
	}
}

func TestListUploads(t *testing.T) {
	s, m, _ := newTestService()
	a1 := startUpload(t, s, "a.mp4")
	a2 := startUpload(t, s, "a.mp4")
	b := startUpload(t, s, "videos/b.mp4")
	startUpload(t, s, "videos/c.mp4")

	list := func(in ListUploadsInput) []string {
		t.Helper()
		in.Bucket = "photos"
		out, err := s.ListUploads(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, u := range out.Uploads {
			got = append(got, u.Key)
		}
		if out.IsTruncated {
			got = append(got, "…next:"+out.NextKeyMarker)
		}
		return got
	}

	tests := []struct {
		name string
		in   ListUploadsInput
		want []string
	}{
		{"all", ListUploadsInput{}, []string{"a.mp4", "a.mp4", "videos/b.mp4", "videos/c.mp4"}},
		{"prefix", ListUploadsInput{Prefix: "videos/"}, []string{"videos/b.mp4", "videos/c.mp4"}},
		{"truncated", ListUploadsInput{MaxUploads: 2}, []string{"a.mp4", "a.mp4", "…next:a.mp4"}},
		{"after a key", ListUploadsInput{KeyMarker: "a.mp4"}, []string{"videos/b.mp4", "videos/c.mp4"}},
		{"after one upload of a key", ListUploadsInput{KeyMarker: "a.mp4", UploadIDMarker: a1.ID}, []string{"a.mp4", "videos/b.mp4", "videos/c.mp4"}},
		{"after the last upload of a key", ListUploadsInput{KeyMarker: "a.mp4", UploadIDMarker: a2.ID}, []string{"videos/b.mp4", "videos/c.mp4"}},
		{"after a later key", ListUploadsInput{KeyMarker: b.Key, UploadIDMarker: b.ID}, []string{"videos/c.mp4"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := list(tt.in); !slices.Equal(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}

	m.err = errors.New("boom")
	if _, err := s.ListUploads(t.Context(), ListUploadsInput{Bucket: "photos"}); err == nil {
		t.Fatal("store failure ignored")
	}
}
