package fsstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/block"
)

// putAged stores data and backdates its file by age.
func putAged(t *testing.T, s *Store, data []byte, age time.Duration) block.Hash {
	t.Helper()
	h := block.Sum(data)
	if err := s.Put(t.Context(), h, data); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age)
	if err := os.Chtimes(s.path(h), old, old); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestDelete_OnlyBlocksOlderThanTheCutoff(t *testing.T) {
	s, _ := newStore(t)
	oldBlock := putAged(t, s, []byte("old block"), 48*time.Hour)
	newBlock := putAged(t, s, []byte("new block"), time.Minute)
	cutoff := time.Now().Add(-24 * time.Hour)

	freed, gone, err := s.Delete(t.Context(), oldBlock, cutoff)
	if err != nil || !gone || freed != int64(len("old block")) {
		t.Fatalf("Delete(old) = (%d, %v, %v), want its size and gone", freed, gone, err)
	}
	if _, err := s.Get(t.Context(), oldBlock); !errors.Is(err, block.ErrNotFound) {
		t.Fatalf("old block still readable: %v", err)
	}
	if freed, gone, err := s.Delete(t.Context(), newBlock, cutoff); err != nil || gone || freed != 0 {
		t.Fatalf("Delete(new) = (%d, %v, %v), want it kept", freed, gone, err)
	}
	if _, err := s.Get(t.Context(), newBlock); err != nil {
		t.Fatalf("recent block deleted: %v", err)
	}
	if freed, gone, err := s.Delete(t.Context(), block.Sum([]byte("never stored")), cutoff); err != nil || !gone || freed != 0 {
		t.Fatalf("Delete(missing) = (%d, %v, %v), want (0, true, nil)", freed, gone, err)
	}
	if ok, err := s.Exists(t.Context(), newBlock); err != nil || !ok {
		t.Fatalf("Exists(new) = %v, %v", ok, err)
	}
	if ok, err := s.Exists(t.Context(), oldBlock); err != nil || ok {
		t.Fatalf("Exists(deleted) = %v, %v", ok, err)
	}
}

// The race the design guards against: a block queued for collection is
// reused by an upload (dedup) that has not committed its metadata yet.
func TestDelete_SparesABlockJustReusedByAnUpload(t *testing.T) {
	s, _ := newStore(t)
	data := []byte("shared content")
	h := putAged(t, s, data, 48*time.Hour) // unreferenced for two days
	cutoff := time.Now().Add(-24 * time.Hour)

	// The new upload finds the block, skips writing it, and touches it.
	if err := s.Put(t.Context(), h, data); err != nil {
		t.Fatal(err)
	}
	// The collector, which saw a reference count of 0, now tries to delete.
	if freed, gone, err := s.Delete(t.Context(), h, cutoff); err != nil || gone || freed != 0 {
		t.Fatalf("Delete = (%d, %v, %v): the reused block must survive", freed, gone, err)
	}
	if _, err := s.Get(t.Context(), h); err != nil {
		t.Fatalf("reused block lost: %v", err)
	}
}

func TestPut_ExistingBlockIsTouched(t *testing.T) {
	s, _ := newStore(t)
	data := []byte("touch me")
	h := putAged(t, s, data, 72*time.Hour)
	fixed := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return fixed }

	if err := s.Put(t.Context(), h, data); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(s.path(h))
	if err != nil || !info.ModTime().Equal(fixed) {
		t.Fatalf("mtime = %v (%v), want %v", info.ModTime(), err, fixed)
	}
}

func TestWalk(t *testing.T) {
	s, dir := newStore(t)
	want := []block.Hash{
		putAged(t, s, []byte("one"), time.Hour),
		putAged(t, s, []byte("two"), time.Hour),
		putAged(t, s, []byte("three"), time.Hour),
	}
	// A stray file is not a block.
	if err := os.WriteFile(filepath.Join(dir, "blocks", "README"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	var got []block.Hash
	var total int64
	err := s.Walk(t.Context(), func(b block.Info) error {
		got = append(got, b.Hash)
		total += b.Size
		if time.Since(b.Modified) < 59*time.Minute {
			t.Errorf("block %s reports mtime %v, want about an hour ago", b.Hash, b.Modified)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	cmp := func(a, b block.Hash) int { return slices.Compare(a[:], b[:]) }
	slices.SortFunc(got, cmp)
	slices.SortFunc(want, cmp)
	if !slices.Equal(got, want) || total != int64(len("one")+len("two")+len("three")) {
		t.Fatalf("Walk visited %v (%d bytes), want %v", got, total, want)
	}
}

func TestWalk_Stops(t *testing.T) {
	s, _ := newStore(t)
	putAged(t, s, []byte("one"), time.Hour)
	putAged(t, s, []byte("two"), time.Hour)

	stop := errors.New("stop")
	calls := 0
	if err := s.Walk(t.Context(), func(block.Info) error { calls++; return stop }); !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("Walk = %v after %d calls, want stop after 1", err, calls)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Walk(ctx, func(block.Info) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("Walk with a cancelled context = %v", err)
	}
	if _, _, err := s.Delete(ctx, block.Sum(nil), time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete with a cancelled context = %v", err)
	}
	if _, err := s.Exists(ctx, block.Sum(nil)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Exists with a cancelled context = %v", err)
	}
}

func TestWalk_MissingRoot(t *testing.T) {
	s, dir := newStore(t)
	if err := os.RemoveAll(filepath.Join(dir, "blocks")); err != nil {
		t.Fatal(err)
	}
	if err := s.Walk(t.Context(), func(block.Info) error { return nil }); err == nil {
		t.Fatal("Walk of a missing directory succeeded")
	}
}
