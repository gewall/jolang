package keys

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gewall/jolang/internal/meta"
)

// fakeStore is an in-memory key store.
type fakeStore struct {
	keys      map[string]meta.AccessKey
	createErr error
	clashes   int // number of CreateKey calls that report ErrKeyExists first
}

func newFakeStore() *fakeStore { return &fakeStore{keys: map[string]meta.AccessKey{}} }

func (f *fakeStore) CreateKey(_ context.Context, k meta.AccessKey) error {
	if f.createErr != nil {
		return f.createErr
	}
	if f.clashes > 0 {
		f.clashes--
		return meta.ErrKeyExists
	}
	f.keys[k.ID] = k
	return nil
}

func (f *fakeStore) GetKey(_ context.Context, id string) (meta.AccessKey, error) {
	k, ok := f.keys[id]
	if !ok {
		return meta.AccessKey{}, meta.ErrKeyNotFound
	}
	return k, nil
}

func (f *fakeStore) DeleteKey(_ context.Context, id string) error {
	if _, ok := f.keys[id]; !ok {
		return meta.ErrKeyNotFound
	}
	delete(f.keys, id)
	return nil
}

func (f *fakeStore) ListKeys(context.Context) ([]meta.AccessKey, error) {
	var out []meta.AccessKey
	for _, k := range f.keys {
		out = append(out, k)
	}
	return out, nil
}

// fakeBox "seals" by prefixing the associated data, enough to check wiring.
type fakeBox struct{ sealErr error }

func (b fakeBox) Seal(plain, aad []byte) ([]byte, error) {
	if b.sealErr != nil {
		return nil, b.sealErr
	}
	return append(append(bytes.Clone(aad), ':'), plain...), nil
}

func (fakeBox) Open(sealed, aad []byte) ([]byte, error) {
	prefix := append(bytes.Clone(aad), ':')
	if !bytes.HasPrefix(sealed, prefix) {
		return nil, errors.New("cannot open")
	}
	return sealed[len(prefix):], nil
}

var fixedNow = func() time.Time { return time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC) }

func newService(s *fakeStore, box sealer) *Service {
	svc := NewService(s, box, fixedNow)
	svc.rand = bytes.NewReader(bytes.Repeat([]byte{0xA5, 0x3C, 0x0F}, 1000)) // deterministic
	return svc
}

func TestCreate_GeneratesSealedCredentials(t *testing.T) {
	st := newFakeStore()
	svc := newService(st, fakeBox{})

	creds, err := svc.Create(t.Context(), "laptop backup", true)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if !regexp.MustCompile(`^JK[A-Z2-7]{18}$`).MatchString(creds.AccessKeyID) {
		t.Errorf("access key ID %q does not match JK + 18 base32 characters", creds.AccessKeyID)
	}
	if len(creds.SecretAccessKey) != 40 {
		t.Errorf("secret has %d characters, want 40", len(creds.SecretAccessKey))
	}
	stored := st.keys[creds.AccessKeyID]
	if stored.Name != "laptop backup" || !stored.CanCreateBucket || !stored.CreatedAt.Equal(fixedNow()) {
		t.Errorf("stored key = %+v", stored)
	}
	if string(stored.SealedSecret) == creds.SecretAccessKey {
		t.Error("secret stored in plain text")
	}
}

func TestCreate_RetriesOnIDCollision(t *testing.T) {
	st := newFakeStore()
	st.clashes = 2
	svc := newService(st, fakeBox{})

	if _, err := svc.Create(t.Context(), "k", false); err != nil {
		t.Fatalf("Create after 2 collisions: %v", err)
	}

	st.clashes = createRetries
	if _, err := svc.Create(t.Context(), "k", false); err == nil {
		t.Fatal("Create succeeded although every ID collided")
	}
}

func TestCreate_Failures(t *testing.T) {
	storeErr := errors.New("disk full")
	tests := []struct {
		name    string
		keyName string
		store   *fakeStore
		box     sealer
		rand    *bytes.Reader
		want    error
	}{
		{"empty name", "", newFakeStore(), fakeBox{}, nil, ErrInvalidName},
		{"name too long", strings.Repeat("a", 65), newFakeStore(), fakeBox{}, nil, ErrInvalidName},
		{"control character in name", "bad\nname", newFakeStore(), fakeBox{}, nil, ErrInvalidName},
		{"store fails", "k", &fakeStore{keys: map[string]meta.AccessKey{}, createErr: storeErr}, fakeBox{}, nil, storeErr},
		{"seal fails", "k", newFakeStore(), fakeBox{sealErr: storeErr}, nil, storeErr},
		{"no randomness for the secret", "k", newFakeStore(), fakeBox{}, bytes.NewReader(nil), nil},
		{"no randomness for the ID", "k", newFakeStore(), fakeBox{}, bytes.NewReader(make([]byte, secretBytes)), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := newService(tt.store, tt.box)
			if tt.rand != nil {
				svc.rand = tt.rand
			}
			_, err := svc.Create(t.Context(), tt.keyName, false)
			if err == nil {
				t.Fatal("Create succeeded, want error")
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestLookup_OpensSecret(t *testing.T) {
	st := newFakeStore()
	svc := newService(st, fakeBox{})
	creds, err := svc.Create(t.Context(), "k", true)
	if err != nil {
		t.Fatal(err)
	}

	k, secret, err := svc.Lookup(t.Context(), creds.AccessKeyID)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if secret != creds.SecretAccessKey || k.ID != creds.AccessKeyID || !k.CanCreateBucket {
		t.Fatalf("Lookup = (%+v, %q)", k, secret)
	}
}

func TestLookup_Failures(t *testing.T) {
	st := newFakeStore()
	// A sealed secret moved from another key must not open.
	st.keys["JKVICTIM"] = meta.AccessKey{ID: "JKVICTIM", SealedSecret: []byte("JKOTHER:secret")}
	svc := newService(st, fakeBox{})

	if _, _, err := svc.Lookup(t.Context(), "JKMISSING"); !errors.Is(err, meta.ErrKeyNotFound) {
		t.Errorf("Lookup(missing) = %v, want ErrKeyNotFound", err)
	}
	if _, _, err := svc.Lookup(t.Context(), "JKVICTIM"); err == nil {
		t.Error("Lookup opened a secret sealed for another key")
	}
}

func TestList(t *testing.T) {
	st := newFakeStore()
	svc := newService(st, fakeBox{})
	if _, err := svc.Create(t.Context(), "a", false); err != nil {
		t.Fatal(err)
	}

	all, err := svc.List(t.Context())
	if err != nil || len(all) != 1 {
		t.Fatalf("List = %v, %v; want one key", all, err)
	}
}

func TestGetAndDelete(t *testing.T) {
	st := newFakeStore()
	svc := newService(st, fakeBox{})
	creds, err := svc.Create(t.Context(), "laptop", false)
	if err != nil {
		t.Fatal(err)
	}

	k, err := svc.Get(t.Context(), creds.AccessKeyID)
	if err != nil || k.Name != "laptop" {
		t.Fatalf("Get = %+v, %v", k, err)
	}
	if err := svc.Delete(t.Context(), creds.AccessKeyID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := svc.Lookup(t.Context(), creds.AccessKeyID); !errors.Is(err, meta.ErrKeyNotFound) {
		t.Fatalf("deleted key still authenticates: %v", err)
	}
	if err := svc.Delete(t.Context(), creds.AccessKeyID); !errors.Is(err, meta.ErrKeyNotFound) {
		t.Fatalf("second Delete = %v", err)
	}
}
