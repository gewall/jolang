package object

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gewall/jolang/internal/block"
	"github.com/gewall/jolang/internal/meta"
)

// payload returns n deterministic, non-repeating-per-block bytes.
func payload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

func put(t *testing.T, s *Service, key string, data []byte) meta.Object {
	t.Helper()
	o, err := s.Put(t.Context(), PutInput{
		Bucket: "photos", Key: key, Body: bytes.NewReader(data), Size: int64(len(data)),
	})
	if err != nil {
		t.Fatalf("Put(%s): %v", key, err)
	}
	return o
}

func etagOf(data []byte) string {
	sum := md5.Sum(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func TestPut_SmallObjectIsInlined(t *testing.T) {
	s, m, b := newTestService()
	data := []byte("hello jolang")

	o, err := s.Put(t.Context(), PutInput{
		Bucket: "photos", Key: "hello.txt", Body: bytes.NewReader(data), Size: int64(len(data)),
		Headers:  meta.Headers{ContentType: "text/plain"},
		UserMeta: map[string]string{"author": "algi"},
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}

	stored := m.objects[fk("photos", "hello.txt")]
	if !bytes.Equal(stored.Inline, data) || stored.Blocks != nil || len(b.data) != 0 {
		t.Fatalf("small object not inlined: inline=%q blocks=%v block files=%d", stored.Inline, stored.Blocks, len(b.data))
	}
	if o.ETag != etagOf(data) || o.Size != int64(len(data)) {
		t.Errorf("ETag/Size = %s/%d, want %s/%d", o.ETag, o.Size, etagOf(data), len(data))
	}
	if !o.Modified.Equal(testNow.Truncate(time.Millisecond)) {
		t.Errorf("Modified = %v, want the clock truncated to milliseconds", o.Modified)
	}
	if stored.Headers.ContentType != "text/plain" || stored.UserMeta["author"] != "algi" {
		t.Errorf("headers or user metadata lost: %+v", stored)
	}
}

func TestPut_LargeObjectIsSplitIntoBlocks(t *testing.T) {
	s, m, b := newTestService()
	data := payload(5000) // 2048 + 2048 + 904

	put(t, s, "big.bin", data)

	stored := m.objects[fk("photos", "big.bin")]
	if stored.Inline != nil || len(stored.Blocks) != 3 {
		t.Fatalf("got inline=%d bytes, %d blocks; want 0 and 3", len(stored.Inline), len(stored.Blocks))
	}
	offset := 0
	for i, want := range []int{2048, 2048, 904} {
		ref := stored.Blocks[i]
		chunk := data[offset : offset+want]
		if ref.Size != int64(want) || ref.Hash != block.Sum(chunk) || !bytes.Equal(b.data[ref.Hash], chunk) {
			t.Errorf("block %d = %+v, want %d bytes of content at offset %d", i, ref, want, offset)
		}
		offset += want
	}
	if stored.ETag != etagOf(data) {
		t.Errorf("ETag = %s, want MD5 of the whole body %s", stored.ETag, etagOf(data))
	}
}

func TestPut_EmptyObject(t *testing.T) {
	s, m, _ := newTestService()

	o := put(t, s, "empty", nil)

	if o.ETag != `"d41d8cd98f00b204e9800998ecf8427e"` || o.Size != 0 {
		t.Fatalf("empty object = %+v", o)
	}
	if _, ok := m.objects[fk("photos", "empty")]; !ok {
		t.Fatal("empty object not committed")
	}
}

// errReader returns its data, then err instead of io.EOF, the way a
// payload-signature verifier fails at the end of a tampered body.
type errReader struct {
	r   io.Reader
	err error
}

func (e *errReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if errors.Is(err, io.EOF) {
		return n, e.err
	}
	return n, err
}

// zeroThenEOF returns (0, nil) once before io.EOF, which io.Reader allows.
type zeroThenEOF struct {
	r     io.Reader
	zeros int
}

func (z *zeroThenEOF) Read(p []byte) (int, error) {
	n, err := z.r.Read(p)
	if errors.Is(err, io.EOF) && z.zeros > 0 {
		z.zeros--
		return n, nil
	}
	return n, err
}

// Durability invariant: a failed upload never commits metadata, so the
// previous version (or nothing) stays visible.
func TestPut_FailuresCommitNothing(t *testing.T) {
	data := payload(5000)
	errSignature := errors.New("payload signature mismatch")
	errDisk := errors.New("disk full")
	wrongMD5 := md5.Sum([]byte("something else"))

	tests := []struct {
		name   string
		in     PutInput
		blocks func(*fakeBlocks)
		want   error
	}{
		{"body shorter than Content-Length", PutInput{Body: bytes.NewReader(data[:4000]), Size: 5000}, nil, ErrSizeMismatch},
		{"body longer than Content-Length", PutInput{Body: bytes.NewReader(data), Size: 4000}, nil, ErrSizeMismatch},
		{"small body longer than declared", PutInput{Body: strings.NewReader("abcd"), Size: 3}, nil, ErrSizeMismatch},
		{"block write fails", PutInput{Body: bytes.NewReader(data), Size: 5000}, func(b *fakeBlocks) { b.putErr = errDisk }, errDisk},
		{"body fails mid-stream", PutInput{Body: iotest.TimeoutReader(bytes.NewReader(data)), Size: 5000}, nil, iotest.ErrTimeout},
		{"signature check fails at EOF", PutInput{Body: &errReader{bytes.NewReader(data), errSignature}, Size: 5000}, nil, errSignature},
		{"Content-MD5 mismatch", PutInput{Body: bytes.NewReader(data), Size: 5000, ContentMD5: wrongMD5[:]}, nil, ErrBadDigest},
		{"empty key", PutInput{Key: "", Body: bytes.NewReader(nil)}, nil, ErrInvalidKey},
		{"key too long", PutInput{Key: strings.Repeat("k", 1025), Body: bytes.NewReader(nil)}, nil, ErrKeyTooLong},
		{"key not UTF-8", PutInput{Key: "bad\xff", Body: bytes.NewReader(nil)}, nil, ErrInvalidKey},
		{"larger than 5 GiB", PutInput{Body: bytes.NewReader(nil), Size: MaxObjectSize + 1}, nil, ErrEntityTooLarge},
		{"negative size", PutInput{Body: bytes.NewReader(nil), Size: -1}, nil, ErrSizeMismatch},
		{"user metadata over 2 KiB", PutInput{Body: bytes.NewReader(nil), UserMeta: map[string]string{"k": strings.Repeat("v", 2048)}}, nil, ErrMetadataTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, m, b := newTestService()
			if tt.blocks != nil {
				tt.blocks(b)
			}
			in := tt.in
			in.Bucket = "photos"
			if in.Key == "" && !errors.Is(tt.want, ErrInvalidKey) {
				in.Key = "a.bin"
			}

			_, err := s.Put(t.Context(), in)

			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if m.puts != 0 {
				t.Fatalf("metadata committed %d times, want 0", m.puts)
			}
		})
	}
}

func TestPut_AcceptsMatchingContentMD5AndSlowEOF(t *testing.T) {
	s, _, _ := newTestService()
	data := payload(100)
	sum := md5.Sum(data)

	_, err := s.Put(t.Context(), PutInput{
		Bucket: "photos", Key: "a", Size: 100, ContentMD5: sum[:],
		Body: &zeroThenEOF{r: bytes.NewReader(data), zeros: 1},
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
}

func TestPut_StoreFailureIsReturned(t *testing.T) {
	s, m, _ := newTestService()
	m.err = meta.ErrBucketNotFound // bucket deleted during the upload

	_, err := s.Put(t.Context(), PutInput{Bucket: "photos", Key: "a", Body: strings.NewReader("x"), Size: 1})
	if !errors.Is(err, meta.ErrBucketNotFound) {
		t.Fatalf("got %v, want ErrBucketNotFound", err)
	}
}

func readAll(t *testing.T, out GetOutput) []byte {
	t.Helper()
	defer out.Body.Close()
	b, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return b
}

func TestGet_WholeObject(t *testing.T) {
	s, _, _ := newTestService()
	data := payload(5000)
	put(t, s, "big.bin", data)
	small := []byte("tiny")
	put(t, s, "tiny.txt", small)

	tests := []struct {
		key  string
		want []byte
	}{
		{"big.bin", data},
		{"tiny.txt", small},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			out, err := s.Get(t.Context(), GetInput{Bucket: "photos", Key: tt.key})
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if out.Range != nil {
				t.Errorf("Range = %+v, want nil", out.Range)
			}
			if got := readAll(t, out); !bytes.Equal(got, tt.want) {
				t.Fatalf("got %d bytes, want %d matching bytes", len(got), len(tt.want))
			}
		})
	}
}

func TestGet_Ranges(t *testing.T) {
	s, _, _ := newTestService()
	data := payload(5000)
	put(t, s, "big.bin", data)
	small := []byte("0123456789")
	put(t, s, "small.txt", small)

	tests := []struct {
		name, key, rng string
		start, end     int64
		src            []byte
	}{
		{"first bytes", "big.bin", "bytes=0-9", 0, 9, data},
		{"across a block boundary", "big.bin", "bytes=2040-2060", 2040, 2060, data},
		{"spanning all blocks", "big.bin", "bytes=1-4998", 1, 4998, data},
		{"suffix", "big.bin", "bytes=-10", 4990, 4999, data},
		{"open ended", "big.bin", "bytes=4096-", 4096, 4999, data},
		{"end clamped to size", "big.bin", "bytes=4990-99999", 4990, 4999, data},
		{"inline object", "small.txt", "bytes=2-5", 2, 5, small},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := s.Get(t.Context(), GetInput{Bucket: "photos", Key: tt.key, Range: tt.rng})
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if out.Range == nil || *out.Range != (ByteRange{tt.start, tt.end}) {
				t.Fatalf("Range = %+v, want %d-%d", out.Range, tt.start, tt.end)
			}
			if got := readAll(t, out); !bytes.Equal(got, tt.src[tt.start:tt.end+1]) {
				t.Fatalf("got %d bytes that do not match the source range", len(got))
			}
		})
	}
}

func TestGet_UnsatisfiableRange(t *testing.T) {
	s, _, _ := newTestService()
	put(t, s, "small.txt", []byte("0123456789"))

	_, err := s.Get(t.Context(), GetInput{Bucket: "photos", Key: "small.txt", Range: "bytes=10-"})
	if !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("got %v, want ErrInvalidRange", err)
	}
}

func TestGet_MissingObject(t *testing.T) {
	s, _, _ := newTestService()
	if _, err := s.Get(t.Context(), GetInput{Bucket: "photos", Key: "nope"}); !errors.Is(err, meta.ErrObjectNotFound) {
		t.Fatalf("got %v, want ErrObjectNotFound", err)
	}
}

// Durability invariant: damaged content fails the read, it is never served.
func TestGet_DamagedBlocksFailTheRead(t *testing.T) {
	tests := []struct {
		name   string
		damage func(*fakeBlocks)
		want   error
	}{
		{"block missing", func(b *fakeBlocks) { b.data = map[block.Hash][]byte{} }, block.ErrNotFound},
		{"block corrupt", func(b *fakeBlocks) { b.getErr = block.ErrCorrupt }, block.ErrCorrupt},
		{"block truncated", func(b *fakeBlocks) { b.short = true }, block.ErrCorrupt},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _, b := newTestService()
			put(t, s, "big.bin", payload(5000))
			tt.damage(b)

			out, err := s.Get(t.Context(), GetInput{Bucket: "photos", Key: "big.bin"})
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if _, err := io.ReadAll(out.Body); !errors.Is(err, tt.want) {
				t.Fatalf("read error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestReader_BlocksShorterThanSize(t *testing.T) {
	_, _, b := newTestService()
	chunk := []byte("abc")
	h := block.Sum(chunk)
	b.data[h] = chunk
	obj := meta.Object{Bucket: "photos", Key: "lying", Size: 10, Blocks: []block.Ref{{Hash: h, Size: 3}}}

	_, err := io.ReadAll(newReader(t.Context(), b, obj, 0, 10))
	if err == nil || !strings.Contains(err.Error(), "blocks end before byte 3") {
		t.Fatalf("got %v, want an error about missing blocks", err)
	}
}

func TestHead_HasNoBody(t *testing.T) {
	s, _, _ := newTestService()
	put(t, s, "a.txt", []byte("abc"))

	out, err := s.Head(t.Context(), GetInput{Bucket: "photos", Key: "a.txt", Range: "bytes=0-0"})
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if out.Body != nil || out.Object.Size != 3 || out.Range == nil {
		t.Fatalf("Head = %+v", out)
	}
}

func TestDelete(t *testing.T) {
	s, m, _ := newTestService()
	put(t, s, "a.txt", []byte("abc"))

	if err := s.Delete(t.Context(), "photos", "a.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := m.objects[fk("photos", "a.txt")]; ok {
		t.Fatal("object still present")
	}
	if err := s.Delete(t.Context(), "photos", "a.txt"); err != nil {
		t.Fatalf("deleting a missing key = %v, want nil as in S3", err)
	}
	if err := s.Delete(t.Context(), "photos", ""); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("empty key = %v, want ErrInvalidKey", err)
	}
	boom := errors.New("boom")
	m.err = boom
	if err := s.Delete(t.Context(), "photos", "b"); !errors.Is(err, boom) {
		t.Fatalf("store failure = %v, want boom", err)
	}
}

func TestDeleteMany(t *testing.T) {
	s, m, _ := newTestService()
	put(t, s, "a", []byte("1"))
	put(t, s, "b", []byte("2"))

	results, err := s.DeleteMany(t.Context(), "photos", []string{"a", "missing", ""})
	if err != nil {
		t.Fatalf("DeleteMany: %v", err)
	}
	if len(results) != 3 || results[0].Err != nil || results[1].Err != nil || !errors.Is(results[2].Err, ErrInvalidKey) {
		t.Fatalf("results = %+v", results)
	}
	if _, ok := m.objects[fk("photos", "b")]; !ok {
		t.Fatal("an unlisted key was deleted")
	}

	for _, n := range []int{0, MaxDeleteKeys + 1} {
		if _, err := s.DeleteMany(t.Context(), "photos", make([]string, n)); !errors.Is(err, ErrInvalidDelete) {
			t.Errorf("%d keys = %v, want ErrInvalidDelete", n, err)
		}
	}
}
