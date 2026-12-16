package meta

import "testing"

func TestPermission_Has(t *testing.T) {
	tests := []struct {
		name string
		p, q Permission
		want bool
	}{
		{"read has read", PermRead, PermRead, true},
		{"read lacks write", PermRead, PermWrite, false},
		{"all has owner", PermAll, PermOwner, true},
		{"read+write lacks owner", PermRead | PermWrite, PermOwner, false},
		{"needs both, has one", PermRead, PermRead | PermWrite, false},
		{"needing nothing is never granted", PermAll, 0, false},
		{"no permission", 0, PermRead, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.p.Has(tt.q); got != tt.want {
				t.Fatalf("%b.Has(%b) = %v, want %v", tt.p, tt.q, got, tt.want)
			}
		})
	}
}

func TestBucket_AllowsDefaultsToDeny(t *testing.T) {
	b := Bucket{Name: "photos", Grants: map[string]Permission{"JKOWNER": PermAll, "JKREADER": PermRead}}

	tests := []struct {
		key  string
		need Permission
		want bool
	}{
		{"JKOWNER", PermOwner, true},
		{"JKREADER", PermRead, true},
		{"JKREADER", PermWrite, false},
		{"JKSTRANGER", PermRead, false},
		{"", PermRead, false},
	}
	for _, tt := range tests {
		if got := b.Allows(tt.key, tt.need); got != tt.want {
			t.Errorf("Allows(%q, %b) = %v, want %v", tt.key, tt.need, got, tt.want)
		}
	}
	if (Bucket{}).Allows("JKOWNER", PermRead) {
		t.Error("a bucket with no grants allowed access")
	}
}
