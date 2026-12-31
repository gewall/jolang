package diskspace

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestCheck(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name    string
		percent int
		usage   Usage
		err     error
		want    error
	}{
		{"plenty free", 5, Usage{Free: 50, Total: 100}, nil, nil},
		{"exactly the reserve", 5, Usage{Free: 5, Total: 100}, nil, nil},
		{"below the reserve", 5, Usage{Free: 4, Total: 100}, nil, ErrLow},
		{"full", 5, Usage{Free: 0, Total: 100}, nil, ErrLow},
		{"huge disk does not overflow", 5, Usage{Free: 1 << 62, Total: 1 << 63}, nil, nil},
		{"turned off", 0, Usage{Free: 0, Total: 100}, boom, nil},
		{"unreadable", 5, Usage{}, boom, boom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGuard("data", tt.percent)
			g.usage = func(string) (Usage, error) { return tt.usage, tt.err }
			if err := g.Check(); !errors.Is(err, tt.want) {
				t.Fatalf("Check = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestUsage_RealDisk(t *testing.T) {
	u, err := NewGuard(t.TempDir(), 5).Usage()
	if err != nil || u.Total == 0 || u.Free > u.Total {
		t.Fatalf("Usage = %+v, %v", u, err)
	}
	if _, err := NewGuard(filepath.Join(t.TempDir(), "missing"), 5).Usage(); err == nil {
		t.Fatal("Usage of a missing directory succeeded")
	}
}
