// Package keys manages S3 access keys: it generates them, seals their secrets
// at rest, and hands secrets to request authentication.
package keys

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"time"
	"unicode"

	"github.com/gewall/jolang/internal/meta"
)

// IDPrefix starts every access key ID, the way AWS IDs start with AKIA.
const IDPrefix = "JK"

const (
	idLength      = 20 // IDPrefix + 18 base32 characters (90 random bits)
	secretBytes   = 30 // 240 random bits, 40 base64 characters
	maxNameLen    = 64
	createRetries = 3
)

// ErrInvalidName means a key name is empty, too long or not printable.
var ErrInvalidName = errors.New("invalid key name")

type store interface {
	CreateKey(ctx context.Context, k meta.AccessKey) error
	GetKey(ctx context.Context, id string) (meta.AccessKey, error)
	ListKeys(ctx context.Context) ([]meta.AccessKey, error)
	DeleteKey(ctx context.Context, id string) error
}

type sealer interface {
	Seal(plain, aad []byte) ([]byte, error)
	Open(sealed, aad []byte) ([]byte, error)
}

// Credentials are shown to the operator once, at creation.
type Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
}

// Service manages access keys.
type Service struct {
	store store
	box   sealer
	now   func() time.Time
	rand  io.Reader
}

// NewService returns a Service storing keys in s and sealing secrets with box.
func NewService(s store, box sealer, now func() time.Time) *Service {
	return &Service{store: s, box: box, now: now, rand: rand.Reader}
}

// Create generates a new access key. The returned secret is not stored in
// plain text anywhere and cannot be shown again.
func (s *Service) Create(ctx context.Context, name string, canCreateBucket bool) (Credentials, error) {
	if err := validateName(name); err != nil {
		return Credentials{}, err
	}
	secret, err := s.randomString(secretBytes, base64.RawStdEncoding.EncodeToString)
	if err != nil {
		return Credentials{}, err
	}
	for range createRetries {
		id, err := s.newID()
		if err != nil {
			return Credentials{}, err
		}
		sealed, err := s.box.Seal([]byte(secret), []byte(id))
		if err != nil {
			return Credentials{}, fmt.Errorf("seal secret: %w", err)
		}
		k := meta.AccessKey{
			ID: id, Name: name, SealedSecret: sealed,
			CanCreateBucket: canCreateBucket, CreatedAt: s.now().UTC(),
		}
		err = s.store.CreateKey(ctx, k)
		if errors.Is(err, meta.ErrKeyExists) {
			continue // a 90-bit collision; draw again.
		}
		if err != nil {
			return Credentials{}, err
		}
		return Credentials{AccessKeyID: id, SecretAccessKey: secret}, nil
	}
	return Credentials{}, fmt.Errorf("could not find a free access key ID after %d attempts", createRetries)
}

// Lookup returns an access key with its secret opened, for authentication.
func (s *Service) Lookup(ctx context.Context, id string) (meta.AccessKey, string, error) {
	k, err := s.store.GetKey(ctx, id)
	if err != nil {
		return meta.AccessKey{}, "", err
	}
	secret, err := s.box.Open(k.SealedSecret, []byte(k.ID))
	if err != nil {
		return meta.AccessKey{}, "", fmt.Errorf("open secret of %s: %w", id, err)
	}
	return k, string(secret), nil
}

// Get returns an access key, without opening its secret.
func (s *Service) Get(ctx context.Context, id string) (meta.AccessKey, error) {
	return s.store.GetKey(ctx, id)
}

// Delete removes an access key and every grant it holds. Requests signed
// with it fail from then on.
func (s *Service) Delete(ctx context.Context, id string) error {
	return s.store.DeleteKey(ctx, id)
}

// List returns every access key, without secrets.
func (s *Service) List(ctx context.Context) ([]meta.AccessKey, error) {
	return s.store.ListKeys(ctx)
}

func (s *Service) newID() (string, error) {
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	id, err := s.randomString(12, enc.EncodeToString)
	if err != nil {
		return "", err
	}
	return IDPrefix + id[:idLength-len(IDPrefix)], nil
}

func (s *Service) randomString(n int, encode func([]byte) string) (string, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(s.rand, b); err != nil {
		return "", fmt.Errorf("generate random bytes: %w", err)
	}
	return encode(b), nil
}

func validateName(name string) error {
	if name == "" || len(name) > maxNameLen {
		return fmt.Errorf("%w: must be 1-%d characters", ErrInvalidName, maxNameLen)
	}
	for _, r := range name {
		if !unicode.IsPrint(r) {
			return fmt.Errorf("%w: contains a non-printable character", ErrInvalidName)
		}
	}
	return nil
}
