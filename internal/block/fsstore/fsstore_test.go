package fsstore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/gewall/jolang/internal/block"
)

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, dir
}

func TestPutGet_RoundTrip(t *testing.T) {
	s, _ := newStore(t)
	data := []byte("hello block")
	h := block.Sum(data)

	if err := s.Put(t.Context(), h, data); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := s.Get(t.Context(), h)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get = (%q, %v), want (%q, nil)", got, err, data)
	}
}

func TestPut_LaysOutByHashPrefixAndLeavesNoTempFiles(t *testing.T) {
	s, dir := newStore(t)
	data := []byte("layout")
	h := block.Sum(data)

	if err := s.Put(t.Context(), h, data); err != nil {
		t.Fatal(err)
	}

	name := h.String()
	if _, err := os.Stat(filepath.Join(dir, "blocks", name[:2], name[2:4], name)); err != nil {
		t.Fatalf("block not at blocks/%s/%s/%s: %v", name[:2], name[2:4], name, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(entries) != 0 {
		t.Fatalf("tmp/ still holds %d files", len(entries))
	}
}

func TestPut_ExistingBlockIsNotRewritten(t *testing.T) {
	s, _ := newStore(t)
	data := []byte("dedup")
	h := block.Sum(data)
	if err := s.Put(t.Context(), h, data); err != nil {
		t.Fatal(err)
	}
	info1, _ := os.Stat(s.path(h))

	if err := s.Put(t.Context(), h, data); err != nil {
		t.Fatalf("second Put: %v", err)
	}
	info2, _ := os.Stat(s.path(h))
	if !os.SameFile(info1, info2) {
		t.Fatal("existing block was replaced by a new file")
	}
}

func TestPut_DoesNotRetainCallerBuffer(t *testing.T) {
	s, _ := newStore(t)
	buf := []byte("original")
	h := block.Sum(buf)
	if err := s.Put(t.Context(), h, buf); err != nil {
		t.Fatal(err)
	}

	copy(buf, "XXXXXXXX") // the chunker reuses its buffer for the next block.

	if _, err := s.Get(t.Context(), h); err != nil {
		t.Fatalf("Get after the caller reused its buffer: %v", err)
	}
}

func TestPut_ConcurrentSameBlock(t *testing.T) {
	s, _ := newStore(t)
	data := bytes.Repeat([]byte("x"), 64<<10)
	h := block.Sum(data)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() { errs <- s.Put(t.Context(), h, data) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Put: %v", err)
		}
	}
	if _, err := s.Get(t.Context(), h); err != nil {
		t.Fatalf("Get: %v", err)
	}
}

func TestGet_Missing(t *testing.T) {
	s, _ := newStore(t)

	_, err := s.Get(t.Context(), block.Sum([]byte("never stored")))
	if !errors.Is(err, block.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

func TestGet_DetectsBitRot(t *testing.T) {
	s, _ := newStore(t)
	data := []byte("precious data")
	h := block.Sum(data)
	if err := s.Put(t.Context(), h, data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(h), []byte("precious dat4"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := s.Get(t.Context(), h)
	if !errors.Is(err, block.ErrCorrupt) {
		t.Fatalf("got %v, want ErrCorrupt", err)
	}
}

func TestCancelledContext(t *testing.T) {
	s, _ := newStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	h := block.Sum([]byte("x"))

	if err := s.Put(ctx, h, []byte("x")); !errors.Is(err, context.Canceled) {
		t.Errorf("Put = %v, want context.Canceled", err)
	}
	if _, err := s.Get(ctx, h); !errors.Is(err, context.Canceled) {
		t.Errorf("Get = %v, want context.Canceled", err)
	}
}

func TestPut_FailureLeavesNoTempFiles(t *testing.T) {
	s, dir := newStore(t)
	data := []byte("blocked")
	h := block.Sum(data)
	name := h.String()
	// A regular file where the block's directory must go.
	if err := os.WriteFile(filepath.Join(dir, "blocks", name[:2]), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := s.Put(t.Context(), h, data); err == nil {
		t.Fatal("Put succeeded although its directory cannot be created")
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(entries) != 0 {
		t.Fatalf("failed Put left %d temp files", len(entries))
	}
}

func TestPut_MissingTempDir(t *testing.T) {
	s, dir := newStore(t)
	if err := os.RemoveAll(filepath.Join(dir, "tmp")); err != nil {
		t.Fatal(err)
	}

	if err := s.Put(t.Context(), block.Sum([]byte("x")), []byte("x")); err == nil {
		t.Fatal("Put succeeded without a temp directory")
	}
}

func TestGet_UnreadableBlock(t *testing.T) {
	s, _ := newStore(t)
	h := block.Sum([]byte("dir"))
	if err := os.MkdirAll(s.path(h), 0o700); err != nil { // a directory where the file should be
		t.Fatal(err)
	}

	_, err := s.Get(t.Context(), h)
	if err == nil || errors.Is(err, block.ErrNotFound) || errors.Is(err, block.ErrCorrupt) {
		t.Fatalf("got %v, want a read error", err)
	}
}

func TestRemoveTemp_ClearsCrashLeftovers(t *testing.T) {
	s, dir := newStore(t)
	for _, name := range []string{"block-1", "block-2"} {
		if err := os.WriteFile(filepath.Join(dir, "tmp", name), []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	n, err := s.RemoveTemp()
	if err != nil || n != 2 {
		t.Fatalf("RemoveTemp = (%d, %v), want (2, nil)", n, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(entries) != 0 {
		t.Fatalf("%d files left", len(entries))
	}
}

func TestRemoveTemp_Failures(t *testing.T) {
	s, dir := newStore(t)
	// A non-empty directory inside tmp cannot be removed with os.Remove.
	if err := os.MkdirAll(filepath.Join(dir, "tmp", "sub", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveTemp(); err == nil {
		t.Fatal("RemoveTemp ignored a removal failure")
	}

	if err := os.RemoveAll(filepath.Join(dir, "tmp")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveTemp(); err == nil {
		t.Fatal("RemoveTemp ignored a missing temp dir")
	}
}

func TestNew_FailsWhenDirIsAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(file); err == nil {
		t.Fatal("New on a regular file succeeded")
	}
}
