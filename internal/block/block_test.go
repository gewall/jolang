package block

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSum_IsBLAKE3(t *testing.T) {
	// Known BLAKE3-256 digest of the empty input.
	const empty = "af1349b9f5f9a1a6a0404dea36dcc9499bcb25c9adc112b7cc9a93cae41f3262"
	if got := Sum(nil).String(); got != empty {
		t.Fatalf("Sum(nil) = %s, want %s", got, empty)
	}
	if Sum([]byte("a")) == Sum([]byte("b")) {
		t.Fatal("different content produced the same hash")
	}
}

func TestHash_JSONRoundTrip(t *testing.T) {
	ref := Ref{Hash: Sum([]byte("block")), Size: 5}

	b, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	var got Ref
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("Unmarshal(%s): %v", b, err)
	}
	if got != ref {
		t.Fatalf("got %+v, want %+v", got, ref)
	}
}

func TestHash_UnmarshalTextRejectsBadInput(t *testing.T) {
	tests := []struct {
		name, in, wantErr string
	}{
		{"too short", "abcd", "must be 64 hex characters"},
		{"not hex", strings.Repeat("z", 64), "block hash"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var h Hash
			err := h.UnmarshalText([]byte(tt.in))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}
