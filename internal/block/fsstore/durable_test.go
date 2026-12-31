package fsstore

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gewall/jolang/internal/block"
)

// A power loss can drop directory entries that were never fsynced, so every
// new directory on the way to a block must be synced, not only the last one.
func TestPut_SyncsEveryNewDirectory(t *testing.T) {
	s, dir := newStore(t)
	var synced []string
	s.sync = func(d string) error { synced = append(synced, d); return nil }
	data := []byte("durable")
	h := block.Sum(data)
	leaf := filepath.Dir(s.path(h))
	root := filepath.Join(dir, "blocks")

	if err := s.Put(t.Context(), h, data); err != nil {
		t.Fatal(err)
	}
	if want := []string{leaf, filepath.Dir(leaf), root, leaf}; !slices.Equal(synced, want) {
		t.Fatalf("first Put synced %v, want %v", synced, want)
	}

	// Once known to be durable, a deduplicated block costs no fsync.
	synced = nil
	if err := s.Put(t.Context(), h, data); err != nil || len(synced) != 0 {
		t.Fatalf("second Put = %v and synced %v, want nothing", err, synced)
	}

	// A new process cannot know whether the last one synced its rename.
	s2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	s2.sync = s.sync
	if err := s2.Put(t.Context(), h, data); err != nil || !slices.Contains(synced, leaf) {
		t.Fatalf("Put of an existing block after a restart = %v and synced %v, want its directory", err, synced)
	}
}

func TestPut_FailedSyncIsRetried(t *testing.T) {
	s, _ := newStore(t)
	boom := errors.New("boom")
	calls, failAt := 0, 1
	s.sync = func(string) error {
		if calls++; calls == failAt {
			return boom
		}
		return nil
	}
	data := []byte("retry me")
	h := block.Sum(data)
	if err := s.Put(t.Context(), h, data); !errors.Is(err, boom) {
		t.Fatalf("Put with a failing directory sync = %v", err)
	}
	calls, failAt = 0, 4 // the sync after the rename
	if err := s.Put(t.Context(), h, data); !errors.Is(err, boom) {
		t.Fatalf("Put with a failing final sync = %v", err)
	}
	calls, failAt = 0, 0
	if err := s.Put(t.Context(), h, data); err != nil || calls == 0 {
		t.Fatalf("Put after a failed sync = %v with %d syncs; the visible block must be synced again", err, calls)
	}
}
