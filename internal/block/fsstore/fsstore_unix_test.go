//go:build !windows

package fsstore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/block"
)

// lockDir makes dir read-only for the test and restores it afterwards so the
// temporary directory can be cleaned up.
func lockDir(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	if entries, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(entries) != 0 {
		t.Fatalf("failed Put left %d temp files", len(entries))
	}
}

func TestPut_CannotCreateBlockDirectory(t *testing.T) {
	s, dir := newStore(t)
	data := []byte("no mkdir")
	h := block.Sum(data)
	lockDir(t, filepath.Join(dir, "blocks", h.String()[:2]))

	err := s.Put(t.Context(), h, data)
	if err == nil || !strings.Contains(err.Error(), "create block dir") {
		t.Fatalf("got %v, want a directory creation error", err)
	}
	assertNoTempFiles(t, dir)
}

func TestPut_CannotRenameIntoBlockDirectory(t *testing.T) {
	s, dir := newStore(t)
	data := []byte("no rename")
	h := block.Sum(data)
	name := h.String()
	lockDir(t, filepath.Join(dir, "blocks", name[:2], name[2:4]))

	err := s.Put(t.Context(), h, data)
	if err == nil || !strings.Contains(err.Error(), "rename block") {
		t.Fatalf("got %v, want a rename error", err)
	}
	assertNoTempFiles(t, dir)
}

func TestSyncDir_MissingDirectory(t *testing.T) {
	if err := syncDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("syncDir of a missing directory succeeded")
	}
}

func TestDelete_RemovalFails(t *testing.T) {
	s, _ := newStore(t)
	h := putAged(t, s, []byte("locked in"), 48*time.Hour)
	lockDir(t, filepath.Dir(s.path(h)))

	if _, _, err := s.Delete(t.Context(), h, time.Now()); err == nil {
		t.Fatal("Delete succeeded in a read-only directory")
	}
}
