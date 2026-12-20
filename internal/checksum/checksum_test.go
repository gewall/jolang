package checksum

import (
	"encoding/hex"
	"testing"
)

// Check values of each algorithm for the ASCII string "123456789".
func TestNew_KnownCheckValues(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"x-amz-checksum-crc32", "cbf43926"},
		{"x-amz-checksum-crc32c", "e3069283"},
		{"x-amz-checksum-crc64nvme", "ae8b14860a799888"},
		{"X-Amz-Checksum-Sha1", "f7c3bc1d808e04732adf679965ccc34ca7ae3441"},
		{"x-amz-checksum-sha256", "15e2b0d3c33891ebb0f1ef609ec419420c20e320ce94c65fbc8c3312448eb225"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, ok := New(tt.name)
			if !ok {
				t.Fatalf("New(%q) not found", tt.name)
			}
			h.Write([]byte("123456789"))
			if got := hex.EncodeToString(h.Sum(nil)); got != tt.want {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestNew_Unknown(t *testing.T) {
	for _, name := range []string{"x-amz-checksum-md5", "x-amz-checksum-", "content-md5", "crc32"} {
		if _, ok := New(name); ok {
			t.Errorf("New(%q) found an algorithm", name)
		}
	}
}

func TestIsValueHeader(t *testing.T) {
	tests := map[string]bool{
		"X-Amz-Checksum-Crc32":         true,
		"x-amz-checksum-sha256":        true,
		"x-amz-checksum-type":          false,
		"X-Amz-Checksum-Algorithm":     false,
		"x-amz-sdk-checksum-algorithm": false,
		"content-md5":                  false,
	}
	for name, want := range tests {
		if got := IsValueHeader(name); got != want {
			t.Errorf("IsValueHeader(%q) = %v, want %v", name, got, want)
		}
	}
}
