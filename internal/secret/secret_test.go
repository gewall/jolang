package secret

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func newBox(t *testing.T) *Box {
	t.Helper()
	b, err := NewBox(bytes.Repeat([]byte{7}, KeySize))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSealOpen_RoundTrip(t *testing.T) {
	b := newBox(t)

	sealed, err := b.Seal([]byte("s3cr3t"), []byte("JKID1"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("s3cr3t")) {
		t.Fatal("sealed value contains the plain text")
	}
	plain, err := b.Open(sealed, []byte("JKID1"))
	if err != nil || string(plain) != "s3cr3t" {
		t.Fatalf("Open = (%q, %v), want (s3cr3t, nil)", plain, err)
	}
}

func TestSeal_UsesFreshNonces(t *testing.T) {
	b := newBox(t)
	s1, _ := b.Seal([]byte("same"), nil)
	s2, _ := b.Seal([]byte("same"), nil)
	if bytes.Equal(s1, s2) {
		t.Fatal("sealing the same value twice gave identical output: nonce reused")
	}
}

func TestOpen_RejectsTampering(t *testing.T) {
	b := newBox(t)
	sealed, _ := b.Seal([]byte("s3cr3t"), []byte("JKID1"))
	other, _ := NewBox(bytes.Repeat([]byte{8}, KeySize))
	flipped := bytes.Clone(sealed)
	flipped[len(flipped)-1] ^= 1

	tests := []struct {
		name   string
		box    *Box
		sealed []byte
		aad    string
	}{
		{"ciphertext modified", b, flipped, "JKID1"},
		{"moved to another key ID", b, sealed, "JKID2"},
		{"wrong master key", other, sealed, "JKID1"},
		{"truncated", b, sealed[:10], "JKID1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := tt.box.Open(tt.sealed, []byte(tt.aad)); !errors.Is(err, ErrOpen) {
				t.Fatalf("got %v, want ErrOpen", err)
			}
		})
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("entropy exhausted") }

func TestSeal_ReportsRandomnessFailure(t *testing.T) {
	b := newBox(t)
	b.rand = failingReader{}
	if _, err := b.Seal([]byte("x"), nil); err == nil {
		t.Fatal("Seal succeeded without randomness")
	}
}

func TestNewBox_RejectsWrongKeySize(t *testing.T) {
	if _, err := NewBox(make([]byte, 16)); err == nil {
		t.Fatal("NewBox accepted a 16-byte key")
	}
}

func TestKeyFile_WriteThenLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "master.key")

	if err := WriteKeyFile(path); err != nil {
		t.Fatalf("WriteKeyFile: %v", err)
	}
	key, err := LoadKeyFile(path)
	if err != nil || len(key) != KeySize {
		t.Fatalf("LoadKeyFile = (%d bytes, %v), want %d bytes", len(key), err, KeySize)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(path)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %04o, want 0600", info.Mode().Perm())
		}
	}
}

func TestWriteKeyFile_NeverOverwrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "master.key")
	if err := WriteKeyFile(path); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)

	if err := WriteKeyFile(path); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second WriteKeyFile = %v, want fs.ErrExist", err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("existing master key was overwritten")
	}
}

func TestLoadKeyFile_Rejects(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	tests := []struct {
		name, path, wantErr string
	}{
		{"missing file", filepath.Join(dir, "missing"), "master key"},
		{"not hex", write("nothex", strings.Repeat("z", 64)), "must hold 64 hex characters"},
		{"too short", write("short", "abcd"), "must hold 64 hex characters"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadKeyFile(tt.path)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadKeyFile_RejectsWorldReadable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode bits do not govern access on Windows")
	}
	path := filepath.Join(t.TempDir(), "master.key")
	if err := WriteKeyFile(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadKeyFile(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("got %v, want a permission error", err)
	}
}

func TestLoadKeyFile_Directory(t *testing.T) {
	dir := t.TempDir()
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := LoadKeyFile(dir); err == nil {
		t.Fatal("LoadKeyFile accepted a directory")
	}
}

func TestWriteKeyFile_MissingDirectory(t *testing.T) {
	if err := WriteKeyFile(filepath.Join(t.TempDir(), "no", "such", "dir", "master.key")); err == nil {
		t.Fatal("WriteKeyFile into a missing directory succeeded")
	}
}
