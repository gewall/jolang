// Package bucket holds the rules for buckets: who may create, see, use and
// delete them. Access is denied unless a grant says otherwise.
package bucket

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gewall/jolang/internal/meta"
)

// Errors returned by the service, besides meta.ErrBucketNotFound and
// meta.ErrBucketNotEmpty from the store.
var (
	ErrAccessDenied      = errors.New("access denied")
	ErrAlreadyOwnedByYou = errors.New("bucket already owned by you")
	ErrAlreadyExists     = errors.New("bucket name already taken")
	ErrInvalidPermission = errors.New("invalid permission")
)

type store interface {
	CreateBucket(ctx context.Context, b meta.Bucket) error
	GetBucket(ctx context.Context, name string) (meta.Bucket, error)
	UpdateBucket(ctx context.Context, name string, fn func(*meta.Bucket) error) error
	DeleteBucket(ctx context.Context, name string) error
	ListBuckets(ctx context.Context) ([]meta.Bucket, error)
}

// Caller is the authenticated access key making a request.
type Caller struct {
	AccessKeyID     string
	CanCreateBucket bool
}

// Service applies bucket rules on top of a metadata store.
type Service struct {
	store store
	now   func() time.Time
}

// NewService returns a Service backed by s.
func NewService(s store, now func() time.Time) *Service {
	return &Service{store: s, now: now}
}

// Create makes a bucket owned by the caller, who gets every permission on it.
func (s *Service) Create(ctx context.Context, c Caller, name string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if !c.CanCreateBucket || c.AccessKeyID == "" {
		return fmt.Errorf("%w: key may not create buckets", ErrAccessDenied)
	}
	b := meta.Bucket{
		Name:      name,
		CreatedAt: s.now().UTC(),
		Grants:    map[string]meta.Permission{c.AccessKeyID: meta.PermAll},
	}
	err := s.store.CreateBucket(ctx, b)
	if !errors.Is(err, meta.ErrBucketExists) {
		return err
	}
	existing, getErr := s.store.GetBucket(ctx, name)
	if getErr == nil && existing.Allows(c.AccessKeyID, meta.PermOwner) {
		return ErrAlreadyOwnedByYou
	}
	return ErrAlreadyExists
}

// Authorize returns the bucket if the caller holds every permission in need.
func (s *Service) Authorize(ctx context.Context, c Caller, name string, need meta.Permission) (meta.Bucket, error) {
	b, err := s.store.GetBucket(ctx, name)
	if err != nil {
		return meta.Bucket{}, err
	}
	if !b.Allows(c.AccessKeyID, need) {
		return meta.Bucket{}, ErrAccessDenied
	}
	return b, nil
}

// Delete removes an empty bucket. Only an owner may delete it.
func (s *Service) Delete(ctx context.Context, c Caller, name string) error {
	if _, err := s.Authorize(ctx, c, name, meta.PermOwner); err != nil {
		return err
	}
	return s.store.DeleteBucket(ctx, name)
}

// List returns the buckets the caller has any permission on.
func (s *Service) List(ctx context.Context, c Caller) ([]meta.Bucket, error) {
	all, err := s.store.ListBuckets(ctx)
	if err != nil {
		return nil, err
	}
	var visible []meta.Bucket
	for _, b := range all {
		if b.Grants[c.AccessKeyID] != 0 {
			visible = append(visible, b)
		}
	}
	return visible, nil
}

// ListAll returns every bucket, for the operator.
func (s *Service) ListAll(ctx context.Context) ([]meta.Bucket, error) {
	return s.store.ListBuckets(ctx)
}

// Remove deletes an empty bucket. It is an operator action and performs no
// caller check.
func (s *Service) Remove(ctx context.Context, name string) error {
	return s.store.DeleteBucket(ctx, name)
}

// Grant sets what accessKeyID may do on the bucket; 0 revokes all access.
// It is an operator action and performs no caller check.
func (s *Service) Grant(ctx context.Context, name, accessKeyID string, p meta.Permission) error {
	if p&^meta.PermAll != 0 {
		return fmt.Errorf("%w: %b", ErrInvalidPermission, p)
	}
	if accessKeyID == "" {
		return fmt.Errorf("%w: empty access key ID", ErrInvalidPermission)
	}
	return s.store.UpdateBucket(ctx, name, func(b *meta.Bucket) error {
		if b.Grants == nil {
			b.Grants = map[string]meta.Permission{}
		}
		if p == 0 {
			delete(b.Grants, accessKeyID)
		} else {
			b.Grants[accessKeyID] = p
		}
		return nil
	})
}
