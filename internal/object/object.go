// Package object holds the S3 object rules: how uploads are split into
// blocks, when an object becomes visible, and how reads, conditional
// requests, ranges, deletes and listings behave.
package object

import (
	"bytes"
	"context"
	"crypto/md5" // #nosec G501 -- S3 ETags are MD5 by specification, not a security control.
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
	"unicode/utf8"

	"github.com/gewall/jolang/internal/block"
	"github.com/gewall/jolang/internal/meta"
)

// Limits from the S3 specification.
const (
	MaxObjectSize   = 5 << 30 // largest single PUT
	MaxKeyLength    = 1024    // bytes of UTF-8
	MaxUserMetaSize = 2 << 10 // bytes of x-amz-meta-* names and values
	MaxDeleteKeys   = 1000
	DefaultMaxKeys  = 1000
)

// inlineLimit: objects up to this size live inside their metadata record
// instead of as a block file, so tiny objects cost no extra file.
const inlineLimit = 3 << 10

// Errors returned by the service, besides meta.ErrObjectNotFound and
// meta.ErrBucketNotFound from the store.
var (
	ErrInvalidKey         = errors.New("invalid object key")
	ErrKeyTooLong         = errors.New("object key too long")
	ErrEntityTooLarge     = errors.New("object larger than the maximum allowed size")
	ErrSizeMismatch       = errors.New("body size does not match Content-Length")
	ErrBadDigest          = errors.New("content MD5 does not match the body")
	ErrMetadataTooLarge   = errors.New("user metadata too large")
	ErrPreconditionFailed = errors.New("precondition failed")
	ErrNotModified        = errors.New("not modified")
	ErrInvalidRange       = errors.New("range not satisfiable")
	ErrInvalidDelete      = errors.New("a delete request must name 1 to 1000 keys")
	ErrInvalidMaxKeys     = errors.New("max-keys must not be negative")
)

type objectStore interface {
	GetObject(ctx context.Context, bucket, key string) (meta.Object, error)
	PutObject(ctx context.Context, o meta.Object) error
	DeleteObject(ctx context.Context, bucket, key string) error
	ScanObjects(ctx context.Context, bucket, prefix, after string, fn meta.ScanFunc) error
}

type uploadStore interface {
	CreateUpload(ctx context.Context, u meta.Upload) error
	GetUpload(ctx context.Context, bucket, key, id string) (meta.Upload, error)
	PutPart(ctx context.Context, bucket, key, id string, p meta.Part) error
	ListParts(ctx context.Context, bucket, key, id string) ([]meta.Part, error)
	CompleteUpload(ctx context.Context, id string, used []meta.PartRef, o meta.Object) error
	AbortUpload(ctx context.Context, bucket, key, id string) error
	ScanUploads(ctx context.Context, bucket, prefix string, fn func(meta.Upload) bool) error
}

type metaStore interface {
	objectStore
	uploadStore
}

type blockStore interface {
	Put(ctx context.Context, h block.Hash, data []byte) error
	Get(ctx context.Context, h block.Hash) ([]byte, error)
}

// Service implements the object operations.
type Service struct {
	meta        metaStore
	blocks      blockStore
	now         func() time.Time
	rand        io.Reader
	space       func() error // nil when unchecked
	blockSize   int
	minPartSize int64
}

// Option changes a Service.
type Option func(*Service)

// WithSpaceCheck makes operations that store data ask check first, and
// before every block. Its error refuses the operation. Deletes, and
// completing an upload whose parts are already stored, are never refused.
func WithSpaceCheck(check func() error) Option {
	return func(s *Service) { s.space = check }
}

// NewService returns a Service storing metadata in m and content in b.
func NewService(m metaStore, b blockStore, now func() time.Time, opts ...Option) *Service {
	s := &Service{
		meta: m, blocks: b, now: now, rand: rand.Reader,
		blockSize: block.DefaultSize, minPartSize: MinPartSize,
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Service) checkSpace() error {
	if s.space == nil {
		return nil
	}
	return s.space()
}

// PutInput describes an upload.
type PutInput struct {
	Bucket, Key string
	Body        io.Reader
	Size        int64  // the declared Content-Length
	ContentMD5  []byte // nil when the client sent none
	Headers     meta.Headers
	UserMeta    map[string]string
}

// Put stores an object. Its blocks are written and synced first and its
// metadata committed last, so a failed or interrupted upload never becomes
// visible and never replaces the previous version.
func (s *Service) Put(ctx context.Context, in PutInput) (meta.Object, error) {
	if err := ValidateKey(in.Key); err != nil {
		return meta.Object{}, err
	}
	if in.Size > MaxObjectSize {
		return meta.Object{}, ErrEntityTooLarge
	}
	if in.Size < 0 {
		return meta.Object{}, ErrSizeMismatch
	}
	if userMetaSize(in.UserMeta) > MaxUserMetaSize {
		return meta.Object{}, ErrMetadataTooLarge
	}

	obj := meta.Object{
		Bucket: in.Bucket, Key: in.Key, Size: in.Size,
		Headers: in.Headers, UserMeta: in.UserMeta,
	}
	c, err := s.writeContent(ctx, in.Body, in.Size, in.Size <= inlineLimit)
	if err != nil {
		return meta.Object{}, err
	}
	obj.Inline, obj.Blocks = c.inline, c.blocks
	digest := c.md5
	if in.ContentMD5 != nil && !bytes.Equal(in.ContentMD5, digest) {
		return meta.Object{}, ErrBadDigest
	}
	obj.ETag = `"` + hex.EncodeToString(digest) + `"`
	obj.Modified = s.now().UTC().Truncate(time.Millisecond)
	if err := s.meta.PutObject(ctx, obj); err != nil {
		return meta.Object{}, err
	}
	return obj, nil
}

// content is what writeContent stored for a body.
type content struct {
	inline []byte      // the whole body, when inlined
	blocks []block.Ref // otherwise, its blocks in order
	md5    []byte
}

// writeContent reads exactly size bytes from body, stores them as blocks (or
// keeps them inline when inline is true) and checks the body ends there.
// Blocks are written and synced before this returns; the caller commits
// metadata last.
func (s *Service) writeContent(ctx context.Context, body io.Reader, size int64, inline bool) (content, error) {
	var c content
	if err := s.checkSpace(); err != nil { // also covers empty bodies
		return content{}, err
	}
	sum := md5.New() // #nosec G401 -- ETag, see import.
	buf := make([]byte, min(int64(s.blockSize), max(size, 1)))
	for remaining := size; remaining > 0; {
		chunk := buf[:min(int64(len(buf)), remaining)]
		if _, err := io.ReadFull(body, chunk); err != nil {
			return content{}, readError(err)
		}
		remaining -= int64(len(chunk))
		sum.Write(chunk)
		if inline {
			c.inline = bytes.Clone(chunk)
			continue
		}
		if err := s.checkSpace(); err != nil {
			return content{}, err
		}
		h := block.Sum(chunk)
		if err := s.blocks.Put(ctx, h, chunk); err != nil {
			return content{}, fmt.Errorf("store block: %w", err)
		}
		c.blocks = append(c.blocks, block.Ref{Hash: h, Size: int64(len(chunk))})
	}
	// Read to EOF: it proves the body is no longer than declared, and lets a
	// verifying reader (payload signature, checksum) check the whole body.
	if err := expectEOF(body); err != nil {
		return content{}, err
	}
	c.md5 = sum.Sum(nil)
	return c, nil
}

func readError(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: body ended early", ErrSizeMismatch)
	}
	return err
}

func expectEOF(r io.Reader) error {
	var one [1]byte
	n, err := r.Read(one[:])
	switch {
	case n > 0:
		return fmt.Errorf("%w: body is longer than declared", ErrSizeMismatch)
	case errors.Is(err, io.EOF):
		return nil
	case err != nil:
		return err
	default: // (0, nil): a legal but unhelpful reader; ask once more.
		return expectEOF(r)
	}
}

// ValidateKey checks an object key: 1-1024 bytes of valid UTF-8.
func ValidateKey(key string) error {
	switch {
	case key == "":
		return fmt.Errorf("%w: empty", ErrInvalidKey)
	case len(key) > MaxKeyLength:
		return ErrKeyTooLong
	case !utf8.ValidString(key):
		return fmt.Errorf("%w: not valid UTF-8", ErrInvalidKey)
	}
	return nil
}

func userMetaSize(m map[string]string) int {
	n := 0
	for k, v := range m {
		n += len(k) + len(v)
	}
	return n
}

// GetInput selects an object and, optionally, a range and preconditions.
type GetInput struct {
	Bucket, Key string
	Range       string // the raw Range header
	PartNumber  int    // ?partNumber=N; 0 when absent
	Cond        Conditions
}

// GetOutput is an object's metadata and, for Get, its content.
type GetOutput struct {
	Object meta.Object
	Range  *ByteRange    // nil when the whole object is returned
	Body   io.ReadCloser // nil for Head
	// PartsCount is the number of parts of a multipart object, 0 otherwise.
	PartsCount int
}

// Head returns an object's metadata after evaluating preconditions and the
// range. On ErrNotModified the output still carries the object, whose ETag
// and Last-Modified go in the 304 response.
func (s *Service) Head(ctx context.Context, in GetInput) (GetOutput, error) {
	obj, err := s.meta.GetObject(ctx, in.Bucket, in.Key)
	if err != nil {
		return GetOutput{}, err
	}
	out := GetOutput{Object: obj, PartsCount: partsCount(obj)}
	if err := in.Cond.evaluate(obj); err != nil {
		return out, err
	}
	var rng *ByteRange
	switch {
	case in.PartNumber != 0 && in.Range != "":
		return out, ErrRangeWithPart
	case in.PartNumber != 0:
		rng, err = partRange(obj, in.PartNumber)
	default:
		rng, err = parseRange(in.Range, obj.Size)
	}
	if err != nil {
		return out, err
	}
	out.Range = rng
	return out, nil
}

// Get is Head plus a reader over the requested bytes. Blocks are read one at
// a time and verified against their hash, so memory stays bounded and a
// corrupt block fails the read instead of returning wrong data.
func (s *Service) Get(ctx context.Context, in GetInput) (GetOutput, error) {
	out, err := s.Head(ctx, in)
	if err != nil {
		return out, err
	}
	start, end := int64(0), out.Object.Size-1
	if out.Range != nil {
		start, end = out.Range.Start, out.Range.End
	}
	out.Body = newReader(ctx, s.blocks, out.Object, start, end+1)
	return out, nil
}

// Delete removes an object. Deleting a missing key succeeds, as in S3.
func (s *Service) Delete(ctx context.Context, bucket, key string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	err := s.meta.DeleteObject(ctx, bucket, key)
	if errors.Is(err, meta.ErrObjectNotFound) {
		return nil
	}
	return err
}

// DeleteResult is the outcome for one key of DeleteMany.
type DeleteResult struct {
	Key string
	Err error
}

// DeleteMany deletes up to MaxDeleteKeys keys, reporting each outcome.
func (s *Service) DeleteMany(ctx context.Context, bucket string, keys []string) ([]DeleteResult, error) {
	if len(keys) == 0 || len(keys) > MaxDeleteKeys {
		return nil, ErrInvalidDelete
	}
	results := make([]DeleteResult, len(keys))
	for i, k := range keys {
		results[i] = DeleteResult{Key: k, Err: s.Delete(ctx, bucket, k)}
	}
	return results, nil
}
