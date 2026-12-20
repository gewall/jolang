package object

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/gewall/jolang/internal/block"
	"github.com/gewall/jolang/internal/meta"
)

// fakeMeta is an in-memory metadata store with the same scan semantics as
// the real one: key order, exclusive after, prefix filter, skipTo and stop.
type fakeMeta struct {
	objects map[string]meta.Object // bucket + "\x00" + key
	puts    int
	err     error // returned by PutObject, DeleteObject and ScanObjects when set

	uploads     map[string]meta.Upload       // by upload ID
	parts       map[string]map[int]meta.Part // by upload ID, then part number
	completeErr error                        // returned by CompleteUpload when set
}

func newFakeMeta() *fakeMeta {
	return &fakeMeta{
		objects: map[string]meta.Object{},
		uploads: map[string]meta.Upload{},
		parts:   map[string]map[int]meta.Part{},
	}
}

func (f *fakeMeta) CreateUpload(_ context.Context, u meta.Upload) error {
	if f.err != nil {
		return f.err
	}
	f.uploads[u.ID] = u
	f.parts[u.ID] = map[int]meta.Part{}
	return nil
}

func (f *fakeMeta) GetUpload(_ context.Context, bucket, key, id string) (meta.Upload, error) {
	u, ok := f.uploads[id]
	if !ok || u.Bucket != bucket || u.Key != key {
		return meta.Upload{}, meta.ErrUploadNotFound
	}
	return u, nil
}

func (f *fakeMeta) PutPart(ctx context.Context, bucket, key, id string, p meta.Part) error {
	if _, err := f.GetUpload(ctx, bucket, key, id); err != nil {
		return err
	}
	f.parts[id][p.Number] = p
	return nil
}

func (f *fakeMeta) ListParts(ctx context.Context, bucket, key, id string) ([]meta.Part, error) {
	if _, err := f.GetUpload(ctx, bucket, key, id); err != nil {
		return nil, err
	}
	var out []meta.Part
	for _, p := range f.parts[id] {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b meta.Part) int { return a.Number - b.Number })
	return out, nil
}

func (f *fakeMeta) CompleteUpload(ctx context.Context, id string, used []meta.PartRef, o meta.Object) error {
	if f.completeErr != nil {
		return f.completeErr
	}
	if _, err := f.GetUpload(ctx, o.Bucket, o.Key, id); err != nil {
		return err
	}
	for _, r := range used {
		if p, ok := f.parts[id][r.Number]; !ok || p.ETag != r.ETag {
			return meta.ErrPartChanged
		}
	}
	f.objects[fk(o.Bucket, o.Key)] = o
	delete(f.uploads, id)
	delete(f.parts, id)
	return nil
}

func (f *fakeMeta) AbortUpload(ctx context.Context, bucket, key, id string) error {
	if _, err := f.GetUpload(ctx, bucket, key, id); err != nil {
		return err
	}
	delete(f.uploads, id)
	delete(f.parts, id)
	return nil
}

func (f *fakeMeta) ScanUploads(_ context.Context, bucket, prefix string, fn func(meta.Upload) bool) error {
	if f.err != nil {
		return f.err
	}
	var all []meta.Upload
	for _, u := range f.uploads {
		if u.Bucket == bucket && strings.HasPrefix(u.Key, prefix) {
			all = append(all, u)
		}
	}
	slices.SortFunc(all, func(a, b meta.Upload) int {
		if c := strings.Compare(a.Key, b.Key); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	for _, u := range all {
		if fn(u) {
			return nil
		}
	}
	return nil
}

func fk(bucket, key string) string { return bucket + "\x00" + key }

func (f *fakeMeta) GetObject(_ context.Context, bucket, key string) (meta.Object, error) {
	o, ok := f.objects[fk(bucket, key)]
	if !ok {
		return meta.Object{}, meta.ErrObjectNotFound
	}
	return o, nil
}

func (f *fakeMeta) PutObject(_ context.Context, o meta.Object) error {
	if f.err != nil {
		return f.err
	}
	f.puts++
	f.objects[fk(o.Bucket, o.Key)] = o
	return nil
}

func (f *fakeMeta) DeleteObject(_ context.Context, bucket, key string) error {
	if f.err != nil {
		return f.err
	}
	if _, ok := f.objects[fk(bucket, key)]; !ok {
		return meta.ErrObjectNotFound
	}
	delete(f.objects, fk(bucket, key))
	return nil
}

func (f *fakeMeta) ScanObjects(_ context.Context, bucket, prefix, after string, fn meta.ScanFunc) error {
	if f.err != nil {
		return f.err
	}
	var keys []string
	for k, o := range f.objects {
		if o.Bucket == bucket && strings.HasPrefix(o.Key, prefix) && o.Key > after {
			keys = append(keys, strings.TrimPrefix(k, bucket+"\x00"))
		}
	}
	slices.Sort(keys)
	for i := 0; i < len(keys); {
		skipTo, stop := fn(f.objects[fk(bucket, keys[i])])
		if stop {
			return nil
		}
		if skipTo > keys[i] {
			i, _ = slices.BinarySearch(keys, skipTo)
			continue
		}
		i++
	}
	return nil
}

// fakeBlocks is an in-memory block store that copies what it is given, as
// the real store must not retain the caller's buffer.
type fakeBlocks struct {
	data   map[block.Hash][]byte
	putErr error
	getErr error
	short  bool // return blocks one byte short, as if truncated on disk
}

func newFakeBlocks() *fakeBlocks { return &fakeBlocks{data: map[block.Hash][]byte{}} }

func (f *fakeBlocks) Put(_ context.Context, h block.Hash, data []byte) error {
	if f.putErr != nil {
		return f.putErr
	}
	f.data[h] = bytes.Clone(data)
	return nil
}

func (f *fakeBlocks) Get(_ context.Context, h block.Hash) ([]byte, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	d, ok := f.data[h]
	if !ok {
		return nil, block.ErrNotFound
	}
	if f.short {
		return d[:len(d)-1], nil
	}
	return d, nil
}

var testNow = time.Date(2026, 12, 16, 9, 30, 15, 123456789, time.UTC)

func fixedClock() time.Time { return testNow }

// newTestService uses 2 KiB blocks so multi-block objects stay small.
func newTestService() (*Service, *fakeMeta, *fakeBlocks) {
	m, b := newFakeMeta(), newFakeBlocks()
	s := NewService(m, b, fixedClock)
	s.blockSize = 2048
	s.minPartSize = 100
	s.rand = bytes.NewReader(counting(4096)) // deterministic, distinct upload IDs
	return s, m, b
}

// counting returns n bytes 0, 1, 2, ... so successive reads differ.
func counting(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}
