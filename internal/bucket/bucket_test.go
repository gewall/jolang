package bucket

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/meta"
)

type fakeStore struct {
	buckets map[string]meta.Bucket
	err     error // returned by every call when set
}

func newFakeStore(bs ...meta.Bucket) *fakeStore {
	f := &fakeStore{buckets: map[string]meta.Bucket{}}
	for _, b := range bs {
		f.buckets[b.Name] = b
	}
	return f
}

func (f *fakeStore) CreateBucket(_ context.Context, b meta.Bucket) error {
	if f.err != nil {
		return f.err
	}
	if _, ok := f.buckets[b.Name]; ok {
		return meta.ErrBucketExists
	}
	f.buckets[b.Name] = b
	return nil
}

func (f *fakeStore) GetBucket(_ context.Context, name string) (meta.Bucket, error) {
	if f.err != nil {
		return meta.Bucket{}, f.err
	}
	b, ok := f.buckets[name]
	if !ok {
		return meta.Bucket{}, meta.ErrBucketNotFound
	}
	return b, nil
}

func (f *fakeStore) UpdateBucket(_ context.Context, name string, fn func(*meta.Bucket) error) error {
	b, ok := f.buckets[name]
	if !ok {
		return meta.ErrBucketNotFound
	}
	if err := fn(&b); err != nil {
		return err
	}
	f.buckets[name] = b
	return nil
}

func (f *fakeStore) DeleteBucket(_ context.Context, name string) error {
	if f.err != nil {
		return f.err
	}
	delete(f.buckets, name)
	return nil
}

func (f *fakeStore) ListBuckets(context.Context) ([]meta.Bucket, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []meta.Bucket
	for _, b := range f.buckets {
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b meta.Bucket) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

var now = func() time.Time { return time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC) }

var (
	creator  = Caller{AccessKeyID: "JKCREATOR", CanCreateBucket: true}
	reader   = Caller{AccessKeyID: "JKREADER"}
	stranger = Caller{AccessKeyID: "JKSTRANGER", CanCreateBucket: true}
)

func ownedBucket(name string) meta.Bucket {
	return meta.Bucket{Name: name, Grants: map[string]meta.Permission{
		creator.AccessKeyID: meta.PermAll,
		reader.AccessKeyID:  meta.PermRead,
	}}
}

func TestCreate_GrantsEverythingToTheCreator(t *testing.T) {
	st := newFakeStore()
	svc := NewService(st, now)

	if err := svc.Create(t.Context(), creator, "photos"); err != nil {
		t.Fatalf("Create: %v", err)
	}

	b := st.buckets["photos"]
	if !b.Allows(creator.AccessKeyID, meta.PermAll) || len(b.Grants) != 1 || !b.CreatedAt.Equal(now()) {
		t.Fatalf("created bucket = %+v", b)
	}
}

func TestCreate_Rejections(t *testing.T) {
	storeErr := errors.New("disk full")
	tests := []struct {
		name   string
		store  *fakeStore
		caller Caller
		bucket string
		want   error
	}{
		{"invalid name", newFakeStore(), creator, "Photos", ErrInvalidName},
		{"key may not create buckets", newFakeStore(), reader, "photos", ErrAccessDenied},
		{"anonymous", newFakeStore(), Caller{CanCreateBucket: true}, "photos", ErrAccessDenied},
		{"already mine", newFakeStore(ownedBucket("photos")), creator, "photos", ErrAlreadyOwnedByYou},
		{"taken by someone else", newFakeStore(ownedBucket("photos")), stranger, "photos", ErrAlreadyExists},
		{"store failure", &fakeStore{buckets: map[string]meta.Bucket{}, err: storeErr}, creator, "photos", storeErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := NewService(tt.store, now).Create(t.Context(), tt.caller, tt.bucket)
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestAuthorize(t *testing.T) {
	svc := NewService(newFakeStore(ownedBucket("photos")), now)

	tests := []struct {
		name   string
		caller Caller
		bucket string
		need   meta.Permission
		want   error
	}{
		{"owner reads", creator, "photos", meta.PermRead, nil},
		{"owner writes", creator, "photos", meta.PermWrite, nil},
		{"reader reads", reader, "photos", meta.PermRead, nil},
		{"reader cannot write", reader, "photos", meta.PermWrite, ErrAccessDenied},
		{"stranger cannot read", stranger, "photos", meta.PermRead, ErrAccessDenied},
		{"anonymous cannot read", Caller{}, "photos", meta.PermRead, ErrAccessDenied},
		{"missing bucket", creator, "missing", meta.PermRead, meta.ErrBucketNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := svc.Authorize(t.Context(), tt.caller, tt.bucket, tt.need)
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if err == nil && b.Name != tt.bucket {
				t.Fatalf("returned bucket %q", b.Name)
			}
		})
	}
}

func TestDelete(t *testing.T) {
	tests := []struct {
		name   string
		caller Caller
		want   error
	}{
		{"owner deletes", creator, nil},
		{"reader may not delete", reader, ErrAccessDenied},
		{"stranger may not delete", stranger, ErrAccessDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newFakeStore(ownedBucket("photos"))
			err := NewService(st, now).Delete(t.Context(), tt.caller, "photos")
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if _, stillThere := st.buckets["photos"]; stillThere != (tt.want != nil) {
				t.Fatalf("bucket present = %v after Delete returned %v", stillThere, err)
			}
		})
	}
}

func TestList_ShowsOnlyBucketsTheCallerCanAccess(t *testing.T) {
	other := meta.Bucket{Name: "private", Grants: map[string]meta.Permission{stranger.AccessKeyID: meta.PermAll}}
	svc := NewService(newFakeStore(ownedBucket("photos"), ownedBucket("backups"), other), now)

	tests := []struct {
		caller Caller
		want   []string
	}{
		{creator, []string{"backups", "photos"}},
		{reader, []string{"backups", "photos"}},
		{stranger, []string{"private"}},
		{Caller{AccessKeyID: "JKNOBODY"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.caller.AccessKeyID, func(t *testing.T) {
			got, err := svc.List(t.Context(), tt.caller)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, b := range got {
				names = append(names, b.Name)
			}
			if !slices.Equal(names, tt.want) {
				t.Fatalf("got %v, want %v", names, tt.want)
			}
		})
	}
}

func TestList_StoreFailure(t *testing.T) {
	boom := errors.New("boom")
	if _, err := NewService(&fakeStore{err: boom}, now).List(t.Context(), creator); !errors.Is(err, boom) {
		t.Fatalf("got %v, want boom", err)
	}
}

func TestGrant(t *testing.T) {
	st := newFakeStore(ownedBucket("photos"), meta.Bucket{Name: "nogrants"})
	svc := NewService(st, now)
	ctx := t.Context()

	if err := svc.Grant(ctx, "photos", "JKNEW", meta.PermRead|meta.PermWrite); err != nil {
		t.Fatalf("Grant: %v", err)
	}
	if !st.buckets["photos"].Allows("JKNEW", meta.PermWrite) {
		t.Error("grant not applied")
	}
	if err := svc.Grant(ctx, "photos", reader.AccessKeyID, 0); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, ok := st.buckets["photos"].Grants[reader.AccessKeyID]; ok {
		t.Error("revoked key still has an entry")
	}
	if err := svc.Grant(ctx, "nogrants", "JKNEW", meta.PermRead); err != nil || !st.buckets["nogrants"].Allows("JKNEW", meta.PermRead) {
		t.Errorf("Grant on a bucket without grants: %v", err)
	}
	if err := svc.Grant(ctx, "photos", "JKNEW", 1<<5); !errors.Is(err, ErrInvalidPermission) {
		t.Errorf("unknown permission bit = %v, want ErrInvalidPermission", err)
	}
	if err := svc.Grant(ctx, "photos", "", meta.PermRead); !errors.Is(err, ErrInvalidPermission) {
		t.Errorf("empty key ID = %v, want ErrInvalidPermission", err)
	}
	if err := svc.Grant(ctx, "missing", "JKNEW", meta.PermRead); !errors.Is(err, meta.ErrBucketNotFound) {
		t.Errorf("missing bucket = %v, want ErrBucketNotFound", err)
	}
}

func TestValidateName(t *testing.T) {
	valid := []string{"abc", "photos", "my-bucket.2026", "a1b", strings.Repeat("a", 63)}
	for _, name := range valid {
		if err := ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q) = %v, want nil", name, err)
		}
	}

	invalid := []string{
		"", "ab", strings.Repeat("a", 64), // length
		"Photos", "my_bucket", "photo s", "fotó", // characters
		"-photos", "photos-", ".photos", "photos.", // start and end
		"my..bucket", "my.-bucket", "my-.bucket", // adjacent punctuation
		"192.168.1.1",                                   // IP address
		"xn--photos", "sthree-photos", "amzn-s3-demo-x", // reserved prefixes
		"photos-s3alias", "photos--ol-s3", "photos.mrap", "photos--x-s3", "photos--table-s3", // reserved suffixes
	}
	for _, name := range invalid {
		if err := ValidateName(name); !errors.Is(err, ErrInvalidName) {
			t.Errorf("ValidateName(%q) = %v, want ErrInvalidName", name, err)
		}
	}
}

func TestListAll(t *testing.T) {
	svc := NewService(newFakeStore(ownedBucket("photos"), meta.Bucket{Name: "private"}), now)
	all, err := svc.ListAll(t.Context())
	if err != nil || len(all) != 2 {
		t.Fatalf("ListAll = %v, %v", all, err)
	}
}

func TestRemove_NeedsNoGrant(t *testing.T) {
	st := newFakeStore(ownedBucket("photos"))
	svc := NewService(st, now)
	if err := svc.Remove(t.Context(), "photos"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, ok := st.buckets["photos"]; ok {
		t.Fatal("bucket still there")
	}
}
